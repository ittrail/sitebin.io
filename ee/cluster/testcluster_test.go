//go:build ee

package cluster

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/internal/edge"
	"github.com/ittrail/sitebin.io/ee/cluster/pki"
	"github.com/ittrail/sitebin.io/internal/config"
	"github.com/ittrail/sitebin.io/internal/httpapi"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/store"
)

// quietLogger keeps the expected refusals out of the test output.
func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// testNode is a started cluster node on a loopback listener.
type testNode struct {
	dir  string
	addr string
	node *Node
	stop func()

	// Set by bootNode (replication_test.go): the end of the node's run
	// without waiting for it, and the node's log.
	cancel func()
	logs   *syncBuf
	// Set by bootNode too: the health listener's address, the address the
	// cluster listener binds (addr, unless a cutProxy's address stands in
	// front of it), and the options the node booted with.
	health string
	listen string
	opts   Options
	// Set by bootCluster (setAPI): the core's API over the node's store, with
	// the node handed to its serving gate, its config, the API's two
	// handlers, and the Edge in front of them with the apps it reaches.
	st               *store.Store
	api              *httpapi.API
	cfg              config.Config
	public, internal http.Handler
	edge             *edge.Edge
	apps             map[string]http.Handler
	// The writer's (serveWriter): what its intake port serves, and the host
	// its hits routes hand to.
	intake *intakeSwitch
	hits   *hitsTap
	// stopHits ends a follower's hits queue (setAPI); nil on the writer.
	stopHits func()
	// Set in a rig with kits (rig.kits): what carries over the node's
	// restarts, and, on a writer the members wired, its handover hooks.
	kit   *nodeKit
	hooks *hookLog
}

func listenLoopback(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

// startNode opens the node in dir, prepares its replication (the writer's
// journal and routes, or a follower's replicator, not started) and its
// serving (the forward route, not attached) and serves it on ln until
// cleanup. Unless o names one, the node's configuration fingerprint is
// testFingerprint, as Boot would compute it for nodes that share their
// configuration. Later tasks extend this helper; nobody writes a
// second one.
func startNode(t *testing.T, dir string, ln net.Listener, o Options) *testNode {
	t.Helper()
	addr := ln.Addr().String()
	if o.Logger == nil {
		o.Logger = quietLogger()
	}
	if o.fingerprint == nil {
		o.fingerprint = testFingerprint()
	}
	n, err := Open(dir, Config{Listen: addr}, o)
	if err != nil {
		ln.Close()
		t.Fatal(err)
	}
	if err := n.prepareReplication(); err != nil {
		ln.Close()
		n.closeReplication()
		t.Fatal(err)
	}
	if err := n.prepareServing(); err != nil {
		ln.Close()
		n.closeReplication()
		t.Fatal(err)
	}
	// The node reports the address the state lists for it ("" for a member
	// that was given none).
	if st, err := n.State(); err == nil {
		if e, ok := st.Node(n.Self().NodeID); ok {
			n.cfg.Address = e.Address
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	n.start(ctx, func() (net.Listener, error) { return ln, nil })
	tn := &testNode{dir: dir, addr: addr, node: n}
	tn.stop = func() { cancel(); <-n.Done() }
	t.Cleanup(tn.stop)
	select {
	case <-n.polled: // the first poll is over; the node has settled
	case <-time.After(10 * time.Second):
		t.Fatal("the first poll never finished")
	}
	return tn
}

// newWriter makes a one-node cluster with an instance secret, as a writer's
// first start leaves it, and serves it.
func newWriter(t *testing.T, name string, o Options) *testNode {
	t.Helper()
	dir := t.TempDir()
	ln := listenLoopback(t)
	if _, err := Init(dir, InitOptions{Name: name, Address: ln.Addr().String(), Version: o.Version, Now: time.Now()}); err != nil {
		ln.Close()
		t.Fatal(err)
	}
	writeSecret(t, dir)
	return startNode(t, dir, ln, o)
}

// writeSecret gives dir a fresh instance secret (.secret, 32 bytes) and
// returns it.
func writeSecret(t *testing.T, dir string) []byte {
	t.Helper()
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs(dir, ".secret"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	return b
}

// provision issues an identity from w's CA and builds a node folder holding
// what a join hands over, without listing the node in the state.
func provision(t *testing.T, w *testNode, name string) (dir string, id Identity) {
	t.Helper()
	ca, err := LoadCA(w.dir)
	if err != nil {
		t.Fatal(err)
	}
	key, _ := pki.NewKey()
	csr, _ := pki.NewCSR(key)
	nodeID := ids.New()
	cert, err := ca.IssueNode(csr, nodeID, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	cid, _ := ReadID(w.dir)
	id = Identity{NodeID: nodeID, ClusterID: cid, Name: name, Cert: cert, Key: key}
	dir = t.TempDir()
	if err := saveIdentity(dir, id); err != nil {
		t.Fatal(err)
	}
	if err := saveCA(dir, &pki.CA{Cert: ca.Cert}); err != nil {
		t.Fatal(err)
	}
	if err := writeDurable(abs(dir, IDFile), []byte(cid+"\n")); err != nil {
		t.Fatal(err)
	}
	return dir, id
}

// addMember lists a new node in w's state (not serving) and starts it with a
// copy of that state. address "auto" lists the node's own listener address,
// "" lists none.
func addMember(t *testing.T, w *testNode, name, address string, o Options) *testNode {
	t.Helper()
	ln := listenLoopback(t)
	if address == "auto" {
		address = ln.Addr().String()
	}
	dir, _ := listMember(t, w, name, address)
	return startNode(t, dir, ln, o)
}

// listMember lists a new node in w's state and builds its folder with a copy
// of that state, without starting it.
func listMember(t *testing.T, w *testNode, name, address string) (dir string, id Identity) {
	t.Helper()
	dir, id = provision(t, w, name)
	wst, err := w.node.State()
	if err != nil {
		t.Fatal(err)
	}
	st, err := w.node.store.Update(wst.Writer, func(s *State) error {
		s.Nodes = append(s.Nodes, NodeEntry{ID: id.NodeID, Name: name, Address: address,
			Fingerprint: pki.Fingerprint(id.Cert), JoinedAt: time.Now(), NewCA: true})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := encodeState(st)
	if err := writeDurable(abs(dir, StateFile), b); err != nil {
		t.Fatal(err)
	}
	return dir, id
}

// rewriteState lets a test edit a node's own cluster.json directly.
func rewriteState(t *testing.T, dir string, fn func(*State)) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(StateFile))
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var st State
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatal(err)
	}
	fn(&st)
	nb, _ := encodeState(st)
	if err := writeDurable(p, nb); err != nil {
		t.Fatal(err)
	}
}

// tlsFor builds a client config trusting w's CA and presenting cert (if any).
func tlsFor(t *testing.T, w *testNode, cert *tls.Certificate) *tls.Config {
	t.Helper()
	ca, err := LoadCA(w.dir)
	if err != nil {
		t.Fatal(err)
	}
	c := &tls.Config{RootCAs: ca.Pool(), ServerName: pki.ServerName(w.node.Self().NodeID), MinVersion: tls.VersionTLS12}
	if cert != nil {
		c.Certificates = []tls.Certificate{*cert}
	}
	return c
}

// joinCfg is the config of a node that joins w with token under name; "" lists
// no address.
func joinCfg(w *testNode, token, name, address string) Config {
	return Config{Join: w.addr, JoinToken: token, Name: name, Address: address}
}

// newToken mints a join token on w.
func newToken(t *testing.T, w *testNode) string {
	t.Helper()
	tok, _, err := CreateToken(w.dir, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// joinNode joins w through the real join and serves the new node. address
// "auto" reports the node's own listener address, "" none. Later tasks extend
// this helper.
func joinNode(t *testing.T, w *testNode, name, address string, o Options) *testNode {
	t.Helper()
	ln := listenLoopback(t)
	if address == "auto" {
		address = ln.Addr().String()
	}
	dir := t.TempDir()
	if _, err := Join(context.Background(), dir, joinCfg(w, newToken(t, w), name, address), o.Version); err != nil {
		ln.Close()
		t.Fatal(err)
	}
	return startNode(t, dir, ln, o)
}
