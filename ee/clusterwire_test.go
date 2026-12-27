//go:build ee

package ee

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster"
	"github.com/ittrail/sitebin.io/ee/cluster/forward"
	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/ee/cluster/pki"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/internal/caddygen"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/porttest"
	"github.com/ittrail/sitebin.io/internal/store"
)

func TestProviderAddsTheClusterCommandGroup(t *testing.T) {
	var cp ext.CommandProvider = newProvider()
	c, ok := cp.Command("cluster")
	if !ok || c.Run == nil || !strings.HasPrefix(c.Usage, "usage: sitebin cluster") {
		t.Fatalf("cluster group = %+v, %v", c, ok)
	}
	if _, ok := cp.Command("frob"); ok {
		t.Fatal("an unknown group was found")
	}
}

func TestProviderBootSingleInstanceReturns(t *testing.T) {
	p := newProvider()
	if err := p.Boot(context.Background(), t.TempDir()); err != nil || p.cluster != nil {
		t.Fatalf("Boot = %v, cluster = %v", err, p.cluster)
	}
}

func TestProviderBootUnsetsJoinToken(t *testing.T) {
	t.Setenv("SITEBIN_CLUSTER_JOIN_TOKEN", "secret-token")
	if err := newProvider().Boot(context.Background(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if v := os.Getenv("SITEBIN_CLUSTER_JOIN_TOKEN"); v != "" {
		t.Fatalf("the token is still in the environment: %q", v)
	}
}

// A project's databases refuse their replicas while a switchover stops them,
// and that refusal ends by itself. It must outlast the stop: a replica that
// comes back in the middle of it would keep the database from ending.
func TestTheRefusalOfReplicasOutlastsThePause(t *testing.T) {
	if cluster.DatabaseRefusal < 2*pauseMax {
		t.Errorf("a refusal lasts %v, too short for a pause of up to %v", cluster.DatabaseRefusal, pauseMax)
	}
}

// A single instance has no cluster node, and its seams are inert: Cluster
// is a nil interface, never a typed nil.
func TestProviderClusterNilOnSingleInstance(t *testing.T) {
	p := newProvider()
	if p.Cluster() != nil {
		t.Fatal("a new provider has a cluster node")
	}
	if err := p.Boot(context.Background(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if p.Cluster() != nil || p.Clustered() || p.Follower() || p.Ended() != nil {
		t.Fatalf("single instance: cluster %v, clustered %v, follower %v", p.Cluster(), p.Clustered(), p.Follower())
	}
	p.UnitChanged("site/x", true) // nothing to mark, and no panic
	p.Drain(time.Second)
}

// The provider is the core's CLI write gate, and on a single instance it is
// inert: no observers, no refusal, nothing created.
func TestProviderCLIWritesSingleInstance(t *testing.T) {
	var g ext.CLIWriteGate = newProvider()
	dir := t.TempDir()
	w, err := g.CLIWrites(dir)
	if w.Observe != nil || w.Finish != nil || w.Check != nil || err != nil {
		t.Fatalf("CLIWrites = %v, %v, %v, %v; want none and no error", w.Observe != nil, w.Finish != nil, w.Check != nil, err)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Fatalf("CLIWrites made %v", ents)
	}
}

func quietSlog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// freeClusterAddr is a loopback address for a node of this test to listen on.
func freeClusterAddr(t *testing.T) string {
	t.Helper()
	p := porttest.Hold(t)
	p.Release()
	return p.Addr()
}

// waitListening waits until addr accepts connections.
func waitListening(t *testing.T, addr string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			c.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no listener at %s: %v", addr, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// writeTestSecret gives dir an instance secret, as a writer's first start
// does.
func writeTestSecret(t *testing.T, dir string) {
	t.Helper()
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".secret"), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// writerFolder makes a one-node cluster with an instance secret, and sets
// the environment for its Boot.
func writerFolder(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	addr := freeClusterAddr(t)
	if _, err := cluster.Init(dir, cluster.InitOptions{Name: "node-a", Address: addr, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	writeTestSecret(t, dir)
	t.Setenv("SITEBIN_CLUSTER_LISTEN", addr)
	return dir
}

// followerFolder runs a writer in-process (with its instance secret) and
// joins a fresh folder to it, without starting the follower. The environment
// is set for Boot. It returns the follower's folder and the writer's.
func followerFolder(t *testing.T) (dir, wdir string) {
	t.Helper()
	dir, w := followerOfNode(t)
	return dir, w.dir
}

// bareWriter is a cluster's writer without a provider.
type bareWriter struct {
	*cluster.Node
	dir string
}

// followerOfNode is followerFolder, with the writer itself.
func followerOfNode(t *testing.T) (dir string, _ bareWriter) {
	t.Helper()
	wdir := t.TempDir()
	waddr := freeClusterAddr(t)
	if _, err := cluster.Init(wdir, cluster.InitOptions{Name: "node-a", Address: waddr, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	writeTestSecret(t, wdir)
	ctx, cancel := context.WithCancel(context.Background())
	w, err := cluster.Boot(ctx, wdir, func(k string) string {
		if k == "SITEBIN_CLUSTER_LISTEN" {
			return waddr
		}
		return ""
	}, cluster.Options{Logger: quietSlog()})
	if err != nil || w == nil {
		cancel()
		t.Fatalf("writer Boot = %v, %v", w, err)
	}
	t.Cleanup(func() { cancel(); <-w.Done() })
	waitListening(t, waddr) // the listener binds in the background after Boot
	tok, _, err := cluster.CreateToken(wdir, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	dir = t.TempDir()
	cfg := cluster.Config{Join: waddr, JoinToken: tok, Name: "node-b"}
	if _, err := cluster.Join(context.Background(), dir, cfg, ""); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SITEBIN_CLUSTER_LISTEN", freeClusterAddr(t))
	return dir, bareWriter{w, wdir}
}

// bootProvider boots a provider on dir with a fast, quiet cluster node, and
// stops the node when the test ends.
func bootProvider(t *testing.T, dir string) *provider {
	t.Helper()
	p := newProvider()
	p.clusterOptions = cluster.Options{PollEvery: 50 * time.Millisecond, Logger: quietSlog()}
	ctx, cancel := context.WithCancel(context.Background())
	if err := p.Boot(ctx, dir); err != nil {
		cancel()
		t.Fatalf("Boot = %v", err)
	}
	if p.cluster == nil {
		cancel()
		t.Fatal("Boot started no cluster node")
	}
	node := p.cluster
	t.Cleanup(func() { cancel(); <-node.Done(); p.Drain(30 * time.Second) })
	return p
}

// clusterHost is the fake host with the store's cluster side (ext.ClusterHost).
type clusterHost struct {
	*fakeHost
	follower atomic.Bool
	reads    atomic.Int32
}

func (h *clusterHost) SetFollower(on bool) { h.follower.Store(on) }

func (h *clusterHost) ReadUnit(_ string, fn func() error) (bool, error) {
	h.reads.Add(1)
	return true, fn()
}

// dirTree is every path below dir with its type, mode and content hash,
// leaving out the node-local paths (units.NodeLocal), which the node itself
// writes: the cluster state, its lock, the replicator's applied position.
func dirTree(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		rel = filepath.ToSlash(rel)
		if slices.Contains(units.NodeLocal(), rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			b.WriteString("d " + rel + " " + fi.Mode().String() + "\n")
			return nil
		}
		if !fi.Mode().IsRegular() {
			// A link (an index entry; a junction on Windows): its target.
			target, _ := os.Readlink(p)
			b.WriteString("l " + rel + " " + fi.Mode().Type().String() + " " + target + "\n")
			return nil
		}
		c, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(c)
		b.WriteString("f " + rel + " " + fi.Mode().String() + " " + hex.EncodeToString(sum[:]) + "\n")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// journalHolds reports whether the writer's journal holds a record of unit.
func journalHolds(t *testing.T, j *journal.Journal, unit string) bool {
	t.Helper()
	if err := j.Flush(); err != nil {
		t.Fatal(err)
	}
	recs, _, err := j.After(journal.Position{Epoch: j.Epoch()}, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		if r.Unit == unit {
			return true
		}
	}
	return false
}

// A follower's Boot returns once the initial sync gave it the cluster's
// secret, CA key and id; the core then opens its store in follower mode.
func TestProviderBootFollowerReturns(t *testing.T) {
	dir, wdir := followerFolder(t)
	p := bootProvider(t, dir)
	if !p.Clustered() || !p.Follower() {
		t.Fatalf("clustered %v, follower %v", p.Clustered(), p.Follower())
	}
	for _, f := range []string{".secret", "cluster/ca/ca.key", "cluster/id"} {
		a, _ := os.ReadFile(filepath.Join(wdir, filepath.FromSlash(f)))
		b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(f)))
		if err != nil || !bytes.Equal(a, b) {
			t.Fatalf("%s is not the writer's: %v", f, err)
		}
	}
	if c := p.Cluster(); c == nil || !c.Follower() {
		t.Fatalf("Cluster() = %v", c)
	}
}

// A node that leaves ends the run through Ended, not through Boot.
func TestProviderEndedWhenNodeLeaves(t *testing.T) {
	dir, _ := followerFolder(t)
	p := bootProvider(t, dir)
	if _, err := cluster.Leave(context.Background(), dir, cluster.Options{Logger: quietSlog()}, cluster.LeaveOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-p.Ended():
		if err == nil || !strings.Contains(err.Error(), "left cluster") {
			t.Fatalf("Ended = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Ended did not yield within 2 s of the leave")
	}
}

// A follower's Init builds its stores read-only and starts nothing: no
// licence manager (it could write cluster/id and license/), no container
// runtime, no stack registration, no ownership loop. With containers on it
// only asks its Docker Engine (its leftovers, the images to pull ahead;
// TestFollowerInitRemovesOwnLeftoversAndPulls), which here answers nothing.
func TestProviderFollowerInitStartsNothing(t *testing.T) {
	var hits atomic.Int64
	stack := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write([]byte(`{}`))
	}))
	t.Cleanup(stack.Close)
	t.Setenv("SITEBIN_ACCOUNT_MODE", "tiers")
	t.Setenv("SITEBIN_TIERS", stackTiersJSON)
	t.Setenv("SITEBIN_DEFAULT_TIER", "free")
	t.Setenv("SITEBIN_STACK_URL", stack.URL)
	t.Setenv("SITEBIN_STACK_APP_ID", "sitebin")
	t.Setenv("SITEBIN_STACK_ADMIN_KEY", "padm_test")
	t.Setenv("SITEBIN_STACK_GDPR_SECRET", testGDPRSecret)
	t.Setenv("SITEBIN_LICENSE_URL", stack.URL+"/api/v1/licenses/renew")
	t.Setenv("SITEBIN_CONTAINERS", "docker")
	t.Setenv("SITEBIN_CONTAINERS_DOCKER_HOST", "tcp://127.0.0.1:1")

	dir, _ := followerFolder(t)
	p := bootProvider(t, dir)
	before := dirTree(t, dir)
	host := &clusterHost{fakeHost: &fakeHost{dir: dir, sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}}
	if err := initT(t, p, host); err != nil {
		t.Fatalf("Init: %v", err)
	}
	time.Sleep(300 * time.Millisecond) // a goroutine Init started would have run by now

	if _, err := os.Stat(filepath.Join(dir, "license")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("license/ on a follower: %v", err)
	}
	if p.license != nil || p.loopStop != nil || p.containers != nil || p.containerLimits != nil {
		t.Fatalf("started: license %v, loop %v, containers %v, limits %v", p.license, p.loopStop, p.containers, p.containerLimits)
	}
	if !p.accounts.Follower() || !p.owner.Follower() || !p.events.follower.Load() {
		t.Fatal("a store of the follower writes")
	}
	if host.follower.Load() || host.reads.Load() != 0 {
		t.Fatal("a follower's Init used the writer's store hooks")
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("the stack saw %d requests from a follower", n)
	}
	if after := dirTree(t, dir); after != before {
		t.Fatalf("Init changed the follower's folder:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	// The licence reads as unknown, which restricts nothing.
	if err := p.licenseGate(); err != nil {
		t.Fatalf("the licence gate on a follower: %v", err)
	}
}

// On the writer every ee store reports its changes to the journal, the
// licence manager from its first write on, and the replication routes
// answer the ee units (the locks are attached).
func TestProviderWriterJournalsEeStores(t *testing.T) {
	t.Setenv("SITEBIN_ACCOUNT_MODE", "accounts")
	dir := writerFolder(t)
	p := bootProvider(t, dir)
	if p.Follower() || p.cluster.Journal() == nil {
		t.Fatal("not the writer")
	}
	host := &clusterHost{fakeHost: &fakeHost{dir: dir, sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}}
	if err := initT(t, p, host); err != nil {
		t.Fatalf("Init: %v", err)
	}
	acc, err := p.accounts.CreateLocal("writer@example.com", "hash", "")
	if err != nil {
		t.Fatal(err)
	}
	j := p.cluster.Journal()
	for _, unit := range []string{units.AccountName(acc.ID), units.NameLicense} {
		if !journalHolds(t, j, unit) {
			t.Errorf("the journal holds no %s", unit)
		}
	}
	waitListening(t, os.Getenv("SITEBIN_CLUSTER_LISTEN"))
	req, _ := http.NewRequest(http.MethodGet, cluster.NodeURL(p.cluster.Self().NodeID, repl.ManifestPath+"?unit="+units.AccountName(acc.ID)), nil)
	resp, err := p.cluster.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the manifest of an account unit: HTTP %d %s", resp.StatusCode, body)
	}
}

// askForward sends a forward to the forward route of p's own node, whose
// folder is dir, on its cluster listener (SITEBIN_CLUSTER_LISTEN), with the
// node's own member certificate: a follower's state need not list its own
// address. set adds the forward's three headers.
func askForward(t *testing.T, p *provider, dir string, set bool) *http.Response {
	t.Helper()
	ca, err := cluster.LoadCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	self := p.cluster.Self()
	tr := &http.Transport{TLSClientConfig: &tls.Config{
		MinVersion:   tls.VersionTLS13,
		RootCAs:      ca.Pool(),
		ServerName:   pki.ServerName(self.NodeID),
		Certificates: []tls.Certificate{self.TLSCertificate(ca.Cert)},
	}}
	t.Cleanup(tr.CloseIdleConnections)
	cli := &http.Client{Transport: tr, Timeout: 10 * time.Second}
	req, err := http.NewRequest(http.MethodGet, "https://"+os.Getenv("SITEBIN_CLUSTER_LISTEN")+forward.Path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if set {
		req.Header.Set(forward.ClientIPHeader, "203.0.113.7")
		req.Header.Set(forward.HostHeader, "example.test")
		req.Header.Set(forward.URIHeader, "/hello?x=1")
	}
	resp, err := cli.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// wireCode is the cluster error code of an answer, "" when it has none.
func wireCode(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	var e struct{ Error string }
	json.NewDecoder(resp.Body).Decode(&e)
	return e.Error
}

// Init attaches the node's intake on either role: the node is the core's
// router, and its forward route, 503 NOT_READY until then, is the intake's
// from then on. The writer's hands a forward to this node's Caddy on the
// loopback intake port; a follower's refuses it as NOT_WRITER. A single
// instance has nothing to attach.
func TestProviderAttachesForward(t *testing.T) {
	t.Run("writer", func(t *testing.T) {
		t.Setenv("SITEBIN_ACCOUNT_MODE", "accounts")
		dir := writerFolder(t)
		p := bootProvider(t, dir)
		router, ok := p.Cluster().(ext.ClusterRouter)
		if !ok {
			t.Fatalf("the cluster node %T is not an ext.ClusterRouter", p.Cluster())
		}
		tok := router.PeerToken()
		if b, err := hex.DecodeString(tok); err != nil || len(b) != 32 {
			t.Fatalf("the peer token %q is not 32 bytes in hex", tok)
		}
		waitListening(t, os.Getenv("SITEBIN_CLUSTER_LISTEN"))
		resp := askForward(t, p, dir, true)
		if code := wireCode(t, resp); resp.StatusCode != http.StatusServiceUnavailable || code != "NOT_READY" {
			t.Fatalf("before Init the intake answered %d %s, want 503 NOT_READY", resp.StatusCode, code)
		}

		host := &clusterHost{fakeHost: &fakeHost{dir: dir, sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}}
		if err := initT(t, p, host); err != nil {
			t.Fatalf("Init: %v", err)
		}
		// A forward without its headers is the intake's own refusal, which
		// needs no Caddy.
		resp = askForward(t, p, dir, false)
		if code := wireCode(t, resp); resp.StatusCode != http.StatusBadRequest || code != "BAD_REQUEST" {
			t.Fatalf("after Init the intake answered %d %s, want its 400 BAD_REQUEST", resp.StatusCode, code)
		}

		// The intake's production dial goes to 127.0.0.1 on the intake port.
		t.Run("the dial reaches 127.0.0.1 on the intake port", func(t *testing.T) {
			ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", caddygen.IntakePort))
			if err != nil {
				t.Skipf("127.0.0.1:%s is taken on this host, so the intake's production dial cannot be checked here: %v", caddygen.IntakePort, err)
			}
			t.Cleanup(func() { ln.Close() })
			seen := make(chan string, 1)
			go func() {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				defer c.Close()
				c.SetDeadline(time.Now().Add(10 * time.Second))
				br := bufio.NewReader(c)
				src, _, err := forward.ReadProxyV2(br)
				if err != nil {
					seen <- "no PROXY header: " + err.Error()
					return
				}
				req, err := http.ReadRequest(br)
				if err != nil {
					seen <- "no request: " + err.Error()
					return
				}
				seen <- strings.Join([]string{src.Addr().String(), req.Host, req.RequestURI, req.Header.Get(ext.PeerTokenHeader)}, " ")
				io.WriteString(c, "HTTP/1.1 204 No Content\r\nConnection: close\r\n\r\n")
			}()
			resp := askForward(t, p, dir, true)
			resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent || resp.Header.Get(forward.ForwardedHeader) != "1" {
				t.Fatalf("a forward got %d (%s %q), want the intake port's 204", resp.StatusCode, forward.ForwardedHeader, resp.Header.Get(forward.ForwardedHeader))
			}
			select {
			case got := <-seen:
				if want := "203.0.113.7 example.test /hello?x=1 " + tok; got != want {
					t.Errorf("the intake port saw %q, want %q", got, want)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the intake port saw nothing")
			}
		})
	})

	t.Run("follower", func(t *testing.T) {
		t.Setenv("SITEBIN_ACCOUNT_MODE", "accounts")
		dir, _ := followerFolder(t)
		p := bootProvider(t, dir)
		if !p.Follower() {
			t.Fatal("not a follower")
		}
		waitListening(t, os.Getenv("SITEBIN_CLUSTER_LISTEN"))
		resp := askForward(t, p, dir, true)
		if code := wireCode(t, resp); resp.StatusCode != http.StatusServiceUnavailable || code != "NOT_READY" {
			t.Fatalf("before Init the follower's intake answered %d %s, want 503 NOT_READY", resp.StatusCode, code)
		}
		host := &clusterHost{fakeHost: &fakeHost{dir: dir, sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}}
		if err := initT(t, p, host); err != nil {
			t.Fatalf("Init: %v", err)
		}
		resp = askForward(t, p, dir, true)
		if code := wireCode(t, resp); resp.StatusCode != http.StatusConflict || code != "NOT_WRITER" {
			t.Fatalf("after Init the follower's intake answered %d %s, want 409 NOT_WRITER", resp.StatusCode, code)
		}
	})

	t.Run("single instance", func(t *testing.T) {
		p := newProvider()
		if err := initT(t, p, &fakeHost{dir: t.TempDir(), sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}); err != nil {
			t.Fatalf("Init: %v", err)
		}
		p.wireClusterServing(nil)
		if p.Cluster() != nil {
			t.Fatalf("a single instance has a cluster node: %v", p.Cluster())
		}
	})
}

// hitsClusterHost is the fake cluster host that also takes followers'
// statistics (ext.HitsHost), recording each batch with its peer.
type hitsClusterHost struct {
	*clusterHost
	got  chan [2]string // (peer, batch)
	salt []byte
}

func (h *hitsClusterHost) AcceptHits(peer string, batch []byte) error {
	h.got <- [2]string{peer, string(batch)}
	return nil
}

func (h *hitsClusterHost) Salt(string) ([]byte, error) { return h.salt, nil }

// bootFollowerOf joins a fresh folder to the writer whose folder is wdir and
// whose cluster listener is waddr, and boots it as a bare cluster node.
func bootFollowerOf(t *testing.T, wdir, waddr string) *cluster.Node {
	t.Helper()
	tok, _, err := cluster.CreateToken(wdir, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if _, err := cluster.Join(context.Background(), dir, cluster.Config{Join: waddr, JoinToken: tok, Name: "node-b"}, ""); err != nil {
		t.Fatal(err)
	}
	faddr := freeClusterAddr(t)
	ctx, cancel := context.WithCancel(context.Background())
	n, err := cluster.Boot(ctx, dir, func(k string) string {
		if k == "SITEBIN_CLUSTER_LISTEN" {
			return faddr
		}
		return ""
	}, cluster.Options{Logger: quietSlog()})
	if err != nil || n == nil {
		cancel()
		t.Fatalf("follower Boot = %v, %v", n, err)
	}
	t.Cleanup(func() { cancel(); <-n.Done() })
	if !n.Follower() {
		t.Fatal("the joined node is not a follower")
	}
	return n
}

// errorLines captures the default logger's ERROR lines until the test ends.
func errorLines(t *testing.T) *syncBuf {
	t.Helper()
	return linesAt(t, slog.LevelError)
}

// linesAt captures the default logger's lines at level and above for the
// rest of the test.
func linesAt(t *testing.T, level slog.Level) *syncBuf {
	t.Helper()
	buf := &syncBuf{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: level})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

// Init on the writer hands the node the host's side of followers'
// statistics: a follower's batch reaches it and the day's salt comes from it.
// A host without one is logged at ERROR once, and the writer answers
// followers NOT_READY, which they retry. A follower's Init attaches nothing.
func TestProviderAttachesHits(t *testing.T) {
	if _, ok := any((*cluster.Node)(nil)).(ext.ClusterHits); !ok {
		t.Fatal("*cluster.Node is not an ext.ClusterHits")
	}
	ctx := func(t *testing.T) context.Context {
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		t.Cleanup(cancel)
		return c
	}

	t.Run("writer", func(t *testing.T) {
		t.Setenv("SITEBIN_ACCOUNT_MODE", "accounts")
		dir := writerFolder(t)
		waddr := os.Getenv("SITEBIN_CLUSTER_LISTEN")
		p := bootProvider(t, dir)
		logs := errorLines(t)
		host := &hitsClusterHost{
			clusterHost: &clusterHost{fakeHost: &fakeHost{dir: dir, sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}},
			got:         make(chan [2]string, 4),
			salt:        bytes.Repeat([]byte{9}, 32),
		}
		if err := initT(t, p, host); err != nil {
			t.Fatalf("Init: %v", err)
		}
		if strings.Contains(logs.String(), "HitsHost") {
			t.Errorf("a host with ext.HitsHost was logged:\n%s", logs)
		}
		waitListening(t, waddr)
		f := bootFollowerOf(t, dir, waddr)
		batch := []byte(`{"boot":"b1","seq":1,"views":{"x":1}}`)
		if err := f.SendHits(ctx(t), batch); err != nil {
			t.Fatalf("SendHits = %v", err)
		}
		select {
		case got := <-host.got:
			if got != [2]string{f.Self().NodeID, string(batch)} {
				t.Errorf("the host got %q, want (%s, %s)", got, f.Self().NodeID, batch)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the host got no batch")
		}
		// Today by the writer's clock (UTC): the salt route answers no date
		// outside yesterday..tomorrow.
		if salt, err := f.HitsSalt(ctx(t), time.Now().UTC().Format("2006-01-02")); err != nil || !bytes.Equal(salt, host.salt) {
			t.Errorf("HitsSalt = %x, %v; want the host's", salt, err)
		}
	})

	t.Run("writer without ext.HitsHost", func(t *testing.T) {
		t.Setenv("SITEBIN_ACCOUNT_MODE", "accounts")
		dir := writerFolder(t)
		waddr := os.Getenv("SITEBIN_CLUSTER_LISTEN")
		p := bootProvider(t, dir)
		logs := errorLines(t)
		host := &clusterHost{fakeHost: &fakeHost{dir: dir, sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}}
		if err := initT(t, p, host); err != nil {
			t.Fatalf("Init: %v", err)
		}
		if n := strings.Count(logs.String(), "ext.HitsHost"); n != 1 || !strings.Contains(logs.String(), "level=ERROR") {
			t.Errorf("a host without ext.HitsHost was logged %d times at ERROR, want once:\n%s", n, logs)
		}
		// What happens is said: followers are answered NOT_READY and retry.
		if l := logs.String(); !strings.Contains(l, "NOT_READY") || !strings.Contains(l, "retry") || strings.Contains(l, "refused") {
			t.Errorf("the ERROR line does not say followers are answered NOT_READY and retry:\n%s", l)
		}
		waitListening(t, waddr)
		f := bootFollowerOf(t, dir, waddr)
		err := f.SendHits(ctx(t), []byte(`{"boot":"b1","seq":1}`))
		var pe *cluster.PeerError
		if !errors.As(err, &pe) || pe.Code != "NOT_READY" || errors.Is(err, ext.ErrBadBatch) {
			t.Errorf("SendHits = %v, want the writer's NOT_READY, which is retried", err)
		}
	})

	t.Run("follower", func(t *testing.T) {
		t.Setenv("SITEBIN_ACCOUNT_MODE", "accounts")
		dir, _ := followerFolder(t)
		p := bootProvider(t, dir)
		logs := errorLines(t)
		host := &clusterHost{fakeHost: &fakeHost{dir: dir, sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}}
		if err := initT(t, p, host); err != nil {
			t.Fatalf("Init: %v", err)
		}
		if strings.Contains(logs.String(), "HitsHost") {
			t.Errorf("a follower's Init asked for ext.HitsHost:\n%s", logs)
		}
	})
}

// A writer that becomes a follower stops every writer it has: the core
// store, the ee stores, the licence manager and the ownership loop.
func TestProviderDemoteStopsEveryWriter(t *testing.T) {
	t.Setenv("SITEBIN_ACCOUNT_MODE", "accounts")
	dir := writerFolder(t)
	p := bootProvider(t, dir)
	host := &clusterHost{fakeHost: &fakeHost{dir: dir, sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}}
	if err := initT(t, p, host); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if p.loopStop == nil || p.license == nil {
		t.Fatal("the writer started no ownership loop or licence manager")
	}
	p.demote(host)

	if !host.follower.Load() {
		t.Fatal("the core store still writes")
	}
	if _, err := p.accounts.CreateLocal("late@example.com", "hash", ""); !errors.Is(err, store.ErrFollower) {
		t.Fatalf("an account write after the demotion: %v", err)
	}
	if !p.owner.Follower() {
		t.Fatal("the ownership store still writes")
	}
	if _, err := p.events.first("stripe", "evt_1"); !errors.Is(err, store.ErrFollower) {
		t.Fatalf("a webhook record after the demotion: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(dir, "license")); err != nil {
		t.Fatal(err)
	}
	p.license.Load("") // would write the trial marker
	if _, err := os.Stat(filepath.Join(dir, "license")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the licence manager wrote after the demotion: %v", err)
	}
	select {
	case <-p.loopStop:
	default:
		t.Fatal("the ownership loop still runs")
	}
}

// ---- the writer gate's wiring ----

// fakeDocker is a Docker Engine endpoint for the provider's container
// wiring, never the host's: it lists the containers and networks a test
// gives it, records what is removed, detached and pulled, and answers
// _ping 404 unless answers says otherwise, so a runtime's setup fails and it stays
// idle (it would retry every 30 s). An image check answers 404 (missing) and a pull 500.
type fakeDocker struct {
	srv        *httptest.Server
	mu         sync.Mutex
	containers []map[string]any
	networks   []map[string]any
	removed    []string // container ids
	netRemoved []string
	detached   []string // "<network> <container>"
	checks     int
	pulls      []string
	up         bool          // _ping is answered
	mounted    string        // set: Sitebin's container has this data folder, so the runtime's setup works
	hang       chan struct{} // set: the container list answers only when its request or the test ends
}

func newFakeDocker(t *testing.T) *fakeDocker {
	t.Helper()
	d := &fakeDocker{}
	d.srv = httptest.NewServer(http.HandlerFunc(d.serve))
	t.Cleanup(d.srv.Close)
	return d
}

// hangContainerList makes the endpoint an Engine that hangs: the container
// list answers nothing until its request's context ends, or the test does.
func (d *fakeDocker) hangContainerList(t *testing.T) {
	d.mu.Lock()
	d.hang = make(chan struct{})
	d.mu.Unlock()
	t.Cleanup(func() { close(d.hang) }) // before the server's Close, which waits for every request
}

// host is the endpoint as SITEBIN_CONTAINERS_DOCKER_HOST names it.
func (d *fakeDocker) host() string { return "tcp://" + strings.TrimPrefix(d.srv.URL, "http://") }

// objectLabels are a managed object's labels, with the node label when
// node is set.
func objectLabels(node string) map[string]string {
	l := map[string]string{"io.sitebin.managed": "true", "io.sitebin.site": "aaaaaaaaaaaaaaaaaaaaaaaaaa"}
	if node != "" {
		l["io.sitebin.node"] = node
	}
	return l
}

// answers has the endpoint answer _ping.
func (d *fakeDocker) answers() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.up = true
}

// replica lists the container and the network of a database's replica on node,
// which have one name.
func (d *fakeDocker) replica(id, node, site string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	l := map[string]string{"io.sitebin.replica": "true", "io.sitebin.site": site, "io.sitebin.node": node,
		"io.sitebin.service": "db", "io.sitebin.folder": "db"}
	d.containers = append(d.containers, map[string]any{"Id": id, "Names": []string{"/" + id}, "State": "running", "Labels": l})
	d.networks = append(d.networks, map[string]any{"Id": "id-net-" + id, "Name": id, "Labels": l})
}

// inspect is what the endpoint knows of a listed replica: that it runs, on the
// copy its record names. Without it a node that looks at its replicas takes the
// container for one that is gone, and removes its network.
func (d *fakeDocker) inspect(path string) map[string]any {
	id, ok := strings.CutSuffix(strings.TrimPrefix(path, "/containers/"), "/json")
	if !ok || slices.Contains(d.removed, id) {
		return nil
	}
	for _, c := range d.containers {
		if labels := c["Labels"].(map[string]string); c["Id"] == id && labels["io.sitebin.replica"] == "true" {
			return map[string]any{"Id": id, "Name": "/" + id, "State": map[string]any{"Status": "running", "Running": true},
				"HostConfig": map[string]any{"Mounts": []map[string]any{{"Type": "bind", "Source": "/srv/data/" + dbData, "Target": "/var/lib/mysql"}}}}
		}
	}
	return nil
}

// container lists a managed container of node ("" = no node's).
func (d *fakeDocker) container(id, node string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.containers = append(d.containers, map[string]any{"Id": id, "Names": []string{"/" + id}, "State": "running", "Labels": objectLabels(node)})
}

// self lists Sitebin's own container, which carries no managed label.
func (d *fakeDocker) self(id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.containers = append(d.containers, map[string]any{"Id": id, "Names": []string{"/sitebin"}, "State": "running", "Labels": map[string]string{}})
}

// network lists a managed network of node ("" = no node's).
func (d *fakeDocker) network(name, node string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.networks = append(d.networks, map[string]any{"Id": "id-" + name, "Name": name, "Labels": objectLabels(node)})
}

// dockerSeen is what the endpoint was asked to do, each list sorted.
type dockerSeen struct {
	removed, netRemoved, detached, pulls []string
	checks                               int
}

func (d *fakeDocker) seen() dockerSeen {
	d.mu.Lock()
	defer d.mu.Unlock()
	return dockerSeen{
		removed: slices.Sorted(slices.Values(d.removed)), netRemoved: slices.Sorted(slices.Values(d.netRemoved)),
		detached: slices.Sorted(slices.Values(d.detached)), pulls: slices.Clone(d.pulls), checks: d.checks,
	}
}

func (d *fakeDocker) serve(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if i := strings.Index(path[1:], "/"); i >= 0 {
		path = path[1+i:] // the API version
	}
	d.mu.Lock()
	hang := d.hang
	d.mu.Unlock()
	if hang != nil && r.Method == http.MethodGet && path == "/containers/json" {
		select {
		case <-r.Context().Done():
		case <-hang:
		}
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	var filters struct{ Label []string }
	json.Unmarshal([]byte(r.URL.Query().Get("filters")), &filters)
	listed := func(all []map[string]any, key string, gone []string) []map[string]any {
		out := []map[string]any{}
		for _, o := range all {
			labels := o["Labels"].(map[string]string)
			if !slices.Contains(gone, o[key].(string)) && !slices.ContainsFunc(filters.Label, func(l string) bool {
				k, v, valued := strings.Cut(l, "=")
				has, ok := labels[k]
				return !ok || valued && has != v
			}) {
				out = append(out, o)
			}
		}
		return out
	}
	switch {
	case path == "/_ping" && d.up:
	case d.mounted != "" && path == "/containers/selfcontainer/json":
		json.NewEncoder(w).Encode(map[string]any{"Id": "selfcontainer", "Name": "/sitebin",
			"Mounts": []map[string]any{{"Type": "bind", "Source": "/srv/data", "Destination": d.mounted}}})
	case r.Method == http.MethodGet && len(d.inspect(path)) > 0:
		json.NewEncoder(w).Encode(d.inspect(path))
	case r.Method == http.MethodGet && path == "/containers/json":
		json.NewEncoder(w).Encode(listed(d.containers, "Id", d.removed))
	case r.Method == http.MethodPost && strings.HasPrefix(path, "/containers/") && strings.HasSuffix(path, "/stop"):
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodDelete && strings.HasPrefix(path, "/containers/"):
		d.removed = append(d.removed, strings.TrimPrefix(path, "/containers/"))
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && path == "/networks":
		json.NewEncoder(w).Encode(listed(d.networks, "Name", d.netRemoved))
	case r.Method == http.MethodPost && strings.HasPrefix(path, "/networks/") && strings.HasSuffix(path, "/disconnect"):
		var body struct{ Container string }
		json.NewDecoder(r.Body).Decode(&body)
		d.detached = append(d.detached, strings.TrimSuffix(strings.TrimPrefix(path, "/networks/"), "/disconnect")+" "+body.Container)
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodDelete && strings.HasPrefix(path, "/networks/"):
		d.netRemoved = append(d.netRemoved, strings.TrimPrefix(path, "/networks/"))
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/images/") && strings.HasSuffix(path, "/json"):
		d.checks++
		http.Error(w, `{"message":"no such image"}`, http.StatusNotFound)
	case r.Method == http.MethodPost && path == "/images/create":
		d.pulls = append(d.pulls, r.URL.Query().Get("fromImage"))
		http.Error(w, `{"message":"no registry in the test"}`, http.StatusInternalServerError)
	default: // _ping among them: the runtime's setup fails and it stays idle
		http.Error(w, `{"message":"not in the fake"}`, http.StatusNotFound)
	}
}

// withContainersEnv turns containers on for the next Init, on the fake
// Docker endpoint d, with self as Sitebin's own container.
func withContainersEnv(t *testing.T, d *fakeDocker, self string) {
	t.Helper()
	t.Setenv("SITEBIN_ACCOUNT_MODE", "tiers")
	t.Setenv("SITEBIN_TIERS", stackTiersJSON)
	t.Setenv("SITEBIN_DEFAULT_TIER", "free")
	t.Setenv("SITEBIN_CONTAINERS", "docker")
	t.Setenv("SITEBIN_CONTAINERS_DOCKER_HOST", d.host())
	t.Setenv("SITEBIN_CONTAINERS_SELF", self)
}

// stopRuntimeAtEnd ends the provider's container runtime when the test
// ends, so its setup does not retry into the next test.
func stopRuntimeAtEnd(t *testing.T, p *provider) {
	t.Cleanup(func() {
		if p.stopContainers != nil {
			p.stopContainers()
		}
	})
}

// within30s waits up to 30 s for cond.
func within30s(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !cond(); {
		if time.Now().After(deadline) {
			t.Fatalf("not within 30 s: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// bootStoppable is bootProvider with a stop that ends the node and waits
// for it, so that another provider may boot on the same folder.
func bootStoppable(t *testing.T, dir string) (*provider, func()) {
	t.Helper()
	p := newProvider()
	p.clusterOptions = cluster.Options{PollEvery: 50 * time.Millisecond, Logger: quietSlog()}
	ctx, cancel := context.WithCancel(context.Background())
	if err := p.Boot(ctx, dir); err != nil || p.cluster == nil {
		cancel()
		t.Fatalf("Boot = %v, node %v", err, p.cluster)
	}
	node := p.cluster
	stop := func() { cancel(); <-node.Done(); p.Drain(30 * time.Second) }
	t.Cleanup(stop)
	return p, stop
}

// coreStoreHost is the cluster host with a real core store behind its
// follower switch, so a test sees the core's barrier refuse a write.
type coreStoreHost struct {
	*clusterHost
	st *store.Store
}

func (h *coreStoreHost) SetFollower(on bool) {
	h.clusterHost.SetFollower(on)
	h.st.SetFollower(on)
}

// The switchover's Freeze turns every writer of the process to follower
// mode: the core store (through its barrier), the account store, the
// ownership store, the webhook record, the limit book and the licence
// files. Thaw gives each its writes back.
func TestHandoverHooksFreezeAndThawEveryStore(t *testing.T) {
	d := newFakeDocker(t)
	withContainersEnv(t, d, "selfcontainer")
	dir := writerFolder(t)
	p := bootProvider(t, dir)
	st, err := store.New(dir, "sitebin.example", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	host := &coreStoreHost{clusterHost: &clusterHost{fakeHost: &fakeHost{dir: dir, sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}}, st: st}
	if err := initT(t, p, host); err != nil {
		t.Fatalf("Init: %v", err)
	}
	stopRuntimeAtEnd(t, p)
	h := p.handover
	if h == nil || h.Pause == nil || h.Freeze == nil || h.Thaw == nil || h.Unpause == nil {
		t.Fatalf("the writer's hooks: %+v", h)
	}
	acc, err := p.accounts.CreateLocal("holder@example.com", "hash", "")
	if err != nil {
		t.Fatal(err)
	}
	writes := func() map[string]error {
		_, _, core := st.Create()
		_, accErr := p.accounts.CreateLocal(ids.New()+"@example.com", "hash", "")
		_, evErr := p.events.first("stripe", "evt_"+ids.New())
		return map[string]error{
			"the core store":      core,
			"the account store":   accErr,
			"the ownership store": p.owner.LinkShare(acc.ID, ids.New()),
			"the webhook record":  evErr,
			"the limit book":      p.containerLimits.SetDefaults(ext.ContainerLimits{MemoryMB: 256}),
		}
	}
	licence := filepath.Join(dir, "license")
	licenceWrites := func() bool {
		if err := os.RemoveAll(licence); err != nil {
			t.Fatal(err)
		}
		p.license.Load("") // writes the trial marker unless read-only
		_, err := os.Stat(licence)
		return err == nil
	}

	h.Freeze()
	if !host.follower.Load() || !st.Follower() {
		t.Fatal("the core store still writes after Freeze")
	}
	for name, err := range writes() {
		if !errors.Is(err, store.ErrFollower) {
			t.Errorf("a write to %s after Freeze: %v, want ErrFollower", name, err)
		}
	}
	if licenceWrites() {
		t.Error("the licence manager wrote after Freeze")
	}

	h.Thaw()
	if host.follower.Load() || st.Follower() {
		t.Fatal("the core store is still frozen after Thaw")
	}
	for name, err := range writes() {
		if err != nil {
			t.Errorf("a write to %s after Thaw: %v", name, err)
		}
	}
	if !licenceWrites() {
		t.Error("the licence manager is still read-only after Thaw")
	}
}

// Pause stops the projects that run, and Unpause asks the core to start
// exactly those again: the ones Suspend stopped, read before Unsuspend.
// Nothing else is restarted, and an Unpause with nothing stopped asks the
// core nothing.
func TestHandoverHooksUnpauseStartsWhatPauseStopped(t *testing.T) {
	d := newFakeDocker(t)
	withContainersEnv(t, d, "selfcontainer")
	dir := writerFolder(t)
	p := bootProvider(t, dir)
	running, stopped, disabled := "aaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbb", "cccccccccccccccccccccccccc"
	sites := &fakeSites{infos: map[string]ext.SiteInfo{}, containers: []ext.ContainerSite{
		{ViewID: running, Container: true, Enabled: true, Observed: ext.ContainerState{Status: store.ContainerRunning}},
		{ViewID: stopped, Container: true, Enabled: true, Observed: ext.ContainerState{Status: store.ContainerStopped}},
		{ViewID: disabled, Container: true, Observed: ext.ContainerState{Status: store.ContainerRunning}},
	}}
	host := &clusterHost{fakeHost: &fakeHost{dir: dir, sites: sites}}
	if err := initT(t, p, host); err != nil {
		t.Fatalf("Init: %v", err)
	}
	stopRuntimeAtEnd(t, p)
	waiting := strings.Repeat("d", 26)
	dumpWaits(t, dir, waiting)
	logs := linesAt(t, slog.LevelWarn)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := p.handover.Pause(ctx); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if got := p.containers.SuspendedSites(); !slices.Equal(got, []string{running}) {
		t.Fatalf("Pause stopped %v, want only the running project", got)
	}
	if !strings.Contains(logs.String(), "Site "+waiting+": ") {
		t.Errorf("the log does not name the restored dump that stays here:\n%s", logs.String())
	}
	p.handover.Unpause()
	if all, lists := sites.restartCalls(); all != 0 || len(lists) != 1 || !slices.Equal(lists[0], []string{running}) {
		t.Fatalf("Unpause restarted all %d times and %v, want exactly [[%s]]", all, lists, running)
	}
	if got := p.containers.SuspendedSites(); len(got) != 0 {
		t.Fatalf("still suspended after Unpause: %v", got)
	}
	p.handover.Unpause()
	if _, lists := sites.restartCalls(); len(lists) != 1 {
		t.Fatalf("an Unpause with nothing stopped asked the core again: %v", lists)
	}
}

// The pause is bounded inside the hook: an Engine that never answers holds
// Pause only that long. Pause then answers the bound's end as its error,
// so the switchover aborts and undoes the pause; the caller's context,
// whose end the switchover reads as the node stopping, does not end.
func TestHandoverPauseBoundedInsideTheHook(t *testing.T) {
	d := newFakeDocker(t)
	d.hangContainerList(t)
	withContainersEnv(t, d, "selfcontainer")
	dir := writerFolder(t)
	p := bootProvider(t, dir)
	host := &clusterHost{fakeHost: &fakeHost{dir: dir, sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}}
	if err := initT(t, p, host); err != nil {
		t.Fatalf("Init: %v", err)
	}
	stopRuntimeAtEnd(t, p)
	if p.handover == nil || p.handover.Pause == nil {
		t.Fatal("the writer's hooks have no Pause")
	}
	const bound = 300 * time.Millisecond
	pause := p.handoverHooks(host, bound).Pause
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	began := time.Now()
	done := make(chan error, 1)
	go func() { done <- pause(ctx) }()
	select {
	case err := <-done:
		if took := time.Since(began); took < bound {
			t.Errorf("Pause answered after %v, before its bound: the Engine did not hang", took)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Pause = %v, want the bound's end", err)
		}
	case <-time.After(bound + 10*time.Second):
		t.Fatal("Pause did not end within its bound")
	}
	if ctx.Err() != nil {
		t.Error("the bound ended the caller's context")
	}
}

// A writer without containers has nothing to pause: its hooks freeze and
// thaw the stores and carry no Pause and no Unpause.
func TestHandoverHooksWithoutContainersPauseNothing(t *testing.T) {
	dir := writerFolder(t)
	p := bootProvider(t, dir)
	host := &clusterHost{fakeHost: &fakeHost{dir: dir, sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}}
	if err := initT(t, p, host); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if p.containers != nil {
		t.Fatal("containers run without SITEBIN_CONTAINERS")
	}
	h := p.handover
	if h == nil {
		t.Fatal("the writer set no hooks")
	}
	if h.Pause != nil || h.Unpause != nil {
		t.Errorf("Pause set %v, Unpause set %v; want neither without containers", h.Pause != nil, h.Unpause != nil)
	}
	if h.Freeze == nil || h.Thaw == nil {
		t.Errorf("Freeze set %v, Thaw set %v; want both", h.Freeze != nil, h.Thaw != nil)
	}
}

// A demotion ends the container runtime: demote calls the cancel of the
// context its Run was started on.
func TestDemoteEndsTheRuntime(t *testing.T) {
	d := newFakeDocker(t)
	withContainersEnv(t, d, "selfcontainer")
	dir := writerFolder(t)
	p := bootProvider(t, dir)
	host := &clusterHost{fakeHost: &fakeHost{dir: dir, sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}}
	if err := initT(t, p, host); err != nil {
		t.Fatalf("Init: %v", err)
	}
	stopRuntimeAtEnd(t, p)
	stop := p.stopContainers
	if stop == nil {
		t.Fatal("the runtime runs on no cancellable context")
	}
	var ended atomic.Int32
	p.stopContainers = func() { ended.Add(1); stop() }
	p.demote(host)
	if n := ended.Load(); n != 1 {
		t.Fatalf("the demotion ended the runtime %d times, want once", n)
	}
}

// A writer that becomes a follower stops its containers at once: the
// runtime ends and this node's containers and networks are removed, and
// with them those no node labelled (what the writer ran before the
// cluster). Another node's stay, and Sitebin's own container, configured
// as SITEBIN_CONTAINERS_SELF, is detached from each network it removes,
// never removed.
func TestDemoteRemovesContainers(t *testing.T) {
	d := newFakeDocker(t)
	withContainersEnv(t, d, "selfcontainer")
	dir := writerFolder(t)
	p := bootProvider(t, dir)
	node := p.cluster.Self().NodeID
	d.container("own1", node)
	d.container("old1", "")
	d.container("other1", "nodeother")
	d.self("selfcontainer")
	d.network("sb-own", node)
	d.network("sb-old", "")
	d.network("sb-other", "nodeother")
	host := &clusterHost{fakeHost: &fakeHost{dir: dir, sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}}
	if err := initT(t, p, host); err != nil {
		t.Fatalf("Init: %v", err)
	}
	stopRuntimeAtEnd(t, p)
	// The writer's runtime labels with this node and asks the writer gate.
	if cfg := p.containerConfig(); cfg.Node != node || cfg.Writer == nil || !cfg.Writer() {
		t.Fatalf("the runtime's node %q, gate %v", cfg.Node, cfg.Writer != nil)
	}
	// The cluster's nodes are among the hosts no service may be named like.
	st, err := p.cluster.State()
	if err != nil {
		t.Fatal(err)
	}
	if e, ok := st.Node(node); !ok || e.Address == "" || !slices.Contains(p.containerConfig().Hosts(), e.Address) {
		t.Errorf("this node's address %q is not among %v", e.Address, p.containerConfig().Hosts())
	}
	if s := d.seen(); len(s.removed) != 0 || len(s.netRemoved) != 0 {
		t.Fatalf("the writer's start removed %v and %v", s.removed, s.netRemoved)
	}

	logs := linesAt(t, slog.LevelWarn)
	p.demote(host)
	// The node's role-change line and main's exit line say it; the
	// demotion adds no WARN of its own.
	if l := logs.String(); strings.Contains(l, "no longer the writer") {
		t.Errorf("the demotion logged a WARN line of its own:\n%s", l)
	}
	s := d.seen()
	if !slices.Equal(s.removed, []string{"old1", "own1"}) {
		t.Errorf("removed %v, want old1 and own1", s.removed)
	}
	if !slices.Equal(s.netRemoved, []string{"sb-old", "sb-own"}) {
		t.Errorf("networks removed %v, want sb-old and sb-own", s.netRemoved)
	}
	if !slices.Equal(s.detached, []string{"sb-old selfcontainer", "sb-own selfcontainer"}) {
		t.Errorf("detached %v, want the configured self container from sb-old and sb-own", s.detached)
	}
	if slices.Contains(s.removed, "selfcontainer") || slices.Contains(s.removed, "other1") {
		t.Errorf("removed Sitebin's own or another node's container: %v", s.removed)
	}
	if !host.follower.Load() {
		t.Error("the core store still writes after the demotion")
	}
}

// Boot's two container steps (bootOptions), before Init: with containers
// on, the step before a former writer's set-aside removes this node's and
// the unlabelled containers and marks nothing; the waiting writer's step
// removes the same and tells the next writer start to start every project
// again. An Engine that does not answer is an error for both, the wait's
// to retry and the set-aside's to stop on; with containers off both do
// nothing. Steps the provider was given stay.
func TestBootContainerSteps(t *testing.T) {
	d := newFakeDocker(t)
	withContainersEnv(t, d, "selfcontainer")
	dir := writerFolder(t)
	id, err := cluster.LoadIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	o := newProvider().bootOptions(dir)
	if o.Version != Version || o.OnPending == nil || o.BeforeSetAside == nil {
		t.Fatalf("bootOptions: version %q, OnPending %v, BeforeSetAside %v", o.Version, o.OnPending != nil, o.BeforeSetAside != nil)
	}
	marked := func() bool {
		_, err := os.Stat(filepath.Join(dir, filepath.FromSlash(cluster.StartContainersFile)))
		return err == nil
	}
	ctx := context.Background()
	d.container("own1", id.NodeID)
	d.container("old1", "")
	d.container("other1", "nodeother")
	d.self("selfcontainer")
	if err := o.BeforeSetAside(ctx); err != nil {
		t.Fatalf("BeforeSetAside = %v", err)
	}
	if s := d.seen(); !slices.Equal(s.removed, []string{"old1", "own1"}) {
		t.Fatalf("BeforeSetAside removed %v, want old1 and own1", s.removed)
	}
	if marked() {
		t.Fatal("BeforeSetAside told the next writer start to start the projects")
	}
	d.container("own2", id.NodeID)
	if err := o.OnPending(ctx); err != nil {
		t.Fatalf("OnPending = %v", err)
	}
	if s := d.seen(); !slices.Equal(s.removed, []string{"old1", "own1", "own2"}) {
		t.Fatalf("OnPending removed %v, want own2 as well", s.removed)
	}
	if !marked() {
		t.Fatal("OnPending did not tell the next writer start to start the projects")
	}

	t.Setenv("SITEBIN_CONTAINERS_DOCKER_HOST", "tcp://127.0.0.1:1")
	if err := o.OnPending(ctx); err == nil {
		t.Error("OnPending without an Engine = nil, want an error")
	}
	if err := o.BeforeSetAside(ctx); err == nil {
		t.Error("BeforeSetAside without an Engine = nil, want an error")
	}

	if o.ContainersOff {
		t.Error("the node says that containers are off, and they are on")
	}
	t.Setenv("SITEBIN_CONTAINERS", "off")
	if !newProvider().bootOptions(dir).ContainersOff {
		t.Error("the node does not say that containers are off")
	}
	t.Setenv("SITEBIN_CONTAINERS", "podman") // unknown: the start fails for it, and nothing is claimed
	if newProvider().bootOptions(dir).ContainersOff {
		t.Error("a setting that cannot be read counts as off")
	}
	t.Setenv("SITEBIN_CONTAINERS", "off")
	if err := os.Remove(filepath.Join(dir, filepath.FromSlash(cluster.StartContainersFile))); err != nil {
		t.Fatal(err)
	}
	if err := o.OnPending(ctx); err != nil || marked() {
		t.Errorf("OnPending with containers off = %v, marked %v", err, marked())
	}
	if err := o.BeforeSetAside(ctx); err != nil {
		t.Errorf("BeforeSetAside with containers off = %v", err)
	}

	p := newProvider()
	var mine atomic.Int32
	p.clusterOptions.OnPending = func(context.Context) error { mine.Add(1); return nil }
	p.clusterOptions.BeforeSetAside = func(context.Context) error { mine.Add(10); return nil }
	given := p.bootOptions(dir)
	given.OnPending(ctx)
	given.BeforeSetAside(ctx)
	if mine.Load() != 11 {
		t.Errorf("the provider's own steps ran %d, want both", mine.Load())
	}
}

// followerWithDocker boots a follower whose host lists one enabled project
// on alpine-node-22, with containers on the fake endpoint d, which lists
// this node's, an unlabelled and another node's containers and networks,
// and Sitebin's own container. It returns the provider and its folder, not
// yet initialised.
func followerWithDocker(t *testing.T, d *fakeDocker) (*provider, *clusterHost, string) {
	t.Helper()
	withContainersEnv(t, d, "selfcontainer")
	dir, _ := followerFolder(t)
	p := bootProvider(t, dir)
	node := p.cluster.Self().NodeID
	d.container("own1", node)
	d.container("old1", "")
	d.container("other1", "nodeother")
	d.self("selfcontainer")
	d.network("sb-own", node)
	d.network("sb-old", "")
	d.network("sb-other", "nodeother")
	host := &clusterHost{fakeHost: &fakeHost{dir: dir, sites: &fakeSites{infos: map[string]ext.SiteInfo{}, containers: []ext.ContainerSite{
		{ViewID: "aaaaaaaaaaaaaaaaaaaaaaaaaa", Container: true, Enabled: true, Compose: []byte("services:\n  web:\n    image: alpine-node-22\n")},
	}}}}
	return p, host, dir
}

// imageWarning is the node's image warning, "" when it has none.
func imageWarning(p *provider) string {
	for _, w := range p.cluster.Currency().Warnings {
		if strings.Contains(w, "image(s)") {
			return w
		}
	}
	return ""
}

// A follower's start with containers removes what its Engine still runs of
// this node's own, leaves what no node labelled (it was never the writer)
// and another node's, detaches the configured self container, and then
// keeps the enabled projects' images pulled: what is missing is a warning
// in the node's report. Its folder is not changed, and no runtime runs.
func TestFollowerInitRemovesOwnLeftoversAndPulls(t *testing.T) {
	d := newFakeDocker(t)
	p, host, dir := followerWithDocker(t, d)
	before := dirTree(t, dir)
	if err := initT(t, p, host); err != nil {
		t.Fatalf("Init: %v", err)
	}
	within30s(t, "the image warning", func() bool { return imageWarning(p) != "" })
	const prefix = "1 image(s) of enabled projects are not pulled yet: "
	if w := imageWarning(p); !strings.HasPrefix(w, prefix) || !strings.Contains(w, "node:") {
		t.Errorf("warning %q, want %q and the image's name", w, prefix)
	}
	s := d.seen()
	if !slices.Equal(s.removed, []string{"own1"}) || !slices.Equal(s.netRemoved, []string{"sb-own"}) {
		t.Errorf("removed %v and networks %v, want only own1 and sb-own", s.removed, s.netRemoved)
	}
	if !slices.Equal(s.detached, []string{"sb-own selfcontainer"}) {
		t.Errorf("detached %v, want the configured self container from sb-own", s.detached)
	}
	if s.checks == 0 || len(s.pulls) == 0 {
		t.Errorf("the puller asked %d image checks and %v pulls", s.checks, s.pulls)
	}
	if p.puller == nil || p.containers != nil || p.stopContainers != nil {
		t.Fatalf("puller %v, runtime %v", p.puller != nil, p.containers != nil)
	}
	if after := dirTree(t, dir); after != before {
		t.Fatalf("the follower's start changed its folder:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

// A follower that was the writer before removes the containers no
// node labelled too: it ran them before the cluster. Another node's and
// Sitebin's own stay.
func TestFormerWriterFollowerRemovesUnlabelled(t *testing.T) {
	d := newFakeDocker(t)
	p, host, _ := followerWithDocker(t, d)
	p.formerWriter = func() bool { return true }
	if err := initT(t, p, host); err != nil {
		t.Fatalf("Init: %v", err)
	}
	within30s(t, "the image warning", func() bool { return imageWarning(p) != "" })
	s := d.seen()
	if !slices.Equal(s.removed, []string{"old1", "own1"}) || !slices.Equal(s.netRemoved, []string{"sb-old", "sb-own"}) {
		t.Errorf("removed %v and networks %v, want old1, own1, sb-old and sb-own", s.removed, s.netRemoved)
	}
	if !slices.Equal(s.detached, []string{"sb-old selfcontainer", "sb-own selfcontainer"}) {
		t.Errorf("detached %v, want the configured self container from sb-old and sb-own", s.detached)
	}
}

// writeStartMarker leaves the marker a promotion writes for the new
// writer's start.
func writeStartMarker(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(cluster.StartContainersFile))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// writerHost is a writer's host that takes followers' statistics, so its
// Init logs no ERROR of its own.
func writerHost(dir string, sites *fakeSites) ext.Host {
	return &hitsClusterHost{clusterHost: &clusterHost{fakeHost: &fakeHost{dir: dir, sites: sites}}, got: make(chan [2]string, 1)}
}

// A fresh writer's start asks every project to start again once: the
// marker its promotion left makes RestartContainers run, and is gone
// after. The next start finds no marker and restarts nothing.
func TestFreshWriterRestartsContainersOnce(t *testing.T) {
	t.Setenv("SITEBIN_ACCOUNT_MODE", "accounts")
	dir := writerFolder(t)
	marker := writeStartMarker(t, dir)
	p, stop := bootStoppable(t, dir)
	logs := captureLog(t)
	sites := &fakeSites{infos: map[string]ext.SiteInfo{}, containers: []ext.ContainerSite{{ViewID: "aaaaaaaaaaaaaaaaaaaaaaaaaa"}, {ViewID: "bbbbbbbbbbbbbbbbbbbbbbbbbb"}}}
	if err := initT(t, p, writerHost(dir, sites)); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if all, _ := sites.restartCalls(); all != 1 {
		t.Fatalf("RestartContainers ran %d times, want once", all)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the marker is still there: %v", err)
	}
	if !strings.Contains(logs.String(), "cluster: this node starts as the writer; 2 container project(s) start again") {
		t.Errorf("no start line:\n%s", logs)
	}
	p.stopOwnershipLoop()
	stop()

	again, _ := bootStoppable(t, dir)
	sites2 := &fakeSites{infos: map[string]ext.SiteInfo{}}
	if err := initT(t, again, writerHost(dir, sites2)); err != nil {
		t.Fatalf("the second Init: %v", err)
	}
	if all, _ := sites2.restartCalls(); all != 0 {
		t.Fatalf("the second start restarted %d times, want none", all)
	}
}

// A restart that fails leaves the marker for the next start, and says so
// in one ERROR line.
func TestRestartFailureKeepsTheMarker(t *testing.T) {
	t.Setenv("SITEBIN_ACCOUNT_MODE", "accounts")
	dir := writerFolder(t)
	marker := writeStartMarker(t, dir)
	p := bootProvider(t, dir)
	logs := errorLines(t)
	sites := &fakeSites{infos: map[string]ext.SiteInfo{}, restartErr: errors.New("the disk is full")}
	if err := initT(t, p, writerHost(dir, sites)); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if all, _ := sites.restartCalls(); all != 1 {
		t.Fatalf("RestartContainers ran %d times, want once", all)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("the marker is gone after a failed restart: %v", err)
	}
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		if strings.Contains(l, "start again") {
			lines = append(lines, l)
		}
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "level=ERROR") || !strings.Contains(lines[0], "the disk is full") {
		t.Fatalf("want one ERROR line about the restart with its cause, got:\n%s", strings.Join(lines, "\n"))
	}
}

// stackEnv points the provider at a fake stack that counts its requests.
func stackEnv(t *testing.T) *atomic.Int64 {
	t.Helper()
	var hits atomic.Int64
	stack := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write([]byte(`{}`))
	}))
	t.Cleanup(stack.Close)
	t.Setenv("SITEBIN_ACCOUNT_MODE", "tiers")
	t.Setenv("SITEBIN_TIERS", stackTiersJSON)
	t.Setenv("SITEBIN_DEFAULT_TIER", "free")
	t.Setenv("SITEBIN_STACK_URL", stack.URL)
	t.Setenv("SITEBIN_STACK_APP_ID", "sitebin")
	t.Setenv("SITEBIN_STACK_ADMIN_KEY", "padm_test")
	t.Setenv("SITEBIN_STACK_GDPR_SECRET", testGDPRSecret)
	return &hits
}

// Only the writer speaks for the cluster: a node that is not the writer
// posts no registration, even when asked; the writer's start posts it.
func TestStackRegistrationOnlyByTheWriter(t *testing.T) {
	t.Run("follower", func(t *testing.T) {
		hits := stackEnv(t)
		dir, _ := followerFolder(t)
		p := bootProvider(t, dir)
		logs := captureLog(t)
		if err := initT(t, p, &clusterHost{fakeHost: &fakeHost{dir: dir, sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}}); err != nil {
			t.Fatalf("Init: %v", err)
		}
		p.registerWithStack()
		within30s(t, "the skipped registration's line", func() bool {
			return strings.Contains(logs.String(), "stack self-registration skipped: this node is not the cluster's writer")
		})
		if n := hits.Load(); n != 0 {
			t.Fatalf("the stack saw %d requests from a follower", n)
		}
	})
	t.Run("writer", func(t *testing.T) {
		hits := stackEnv(t)
		dir := writerFolder(t)
		p := bootProvider(t, dir)
		if err := initT(t, p, writerHost(dir, &fakeSites{infos: map[string]ext.SiteInfo{}})); err != nil {
			t.Fatalf("Init: %v", err)
		}
		within30s(t, "the writer's registration", func() bool { return hits.Load() > 0 })
	})
}

// The ownership loop's tick does nothing on a node that is not the writer;
// on the writer it runs (its first tick reconciles the markers).
func TestOwnershipTickIdleWhileNotWriter(t *testing.T) {
	t.Setenv("SITEBIN_ACCOUNT_MODE", "accounts")
	dir, _ := followerFolder(t)
	f := bootProvider(t, dir)
	if err := initT(t, f, &clusterHost{fakeHost: &fakeHost{dir: dir, sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}}); err != nil {
		t.Fatalf("Init: %v", err)
	}
	f.ownershipTick(time.Now())
	f.tickMu.Lock()
	idle := f.lastReconcile.IsZero()
	f.tickMu.Unlock()
	if !idle {
		t.Fatal("a follower's tick reconciled the markers")
	}

	wdir := writerFolder(t)
	w := bootProvider(t, wdir)
	if err := initT(t, w, writerHost(wdir, &fakeSites{infos: map[string]ext.SiteInfo{}})); err != nil {
		t.Fatalf("Init: %v", err)
	}
	w.ownershipTick(time.Now())
	w.tickMu.Lock()
	ran := !w.lastReconcile.IsZero()
	w.tickMu.Unlock()
	if !ran {
		t.Fatal("the writer's tick did not run")
	}
}

// A project that has run, and of which meta.json does not say with what, is asked
// by its compose file: by the node, which else holds the site back from the
// others for good, and by the commands, which must see what the node sees.
func TestTheNodeAndTheCommandsReadAComposeFile(t *testing.T) {
	dir := writerFolder(t)
	st, err := store.New(dir, "sitebin.example", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	s, _, err := st.Create()
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-time.Hour).UTC()
	if err := st.Update(s, func(m *store.Meta) error {
		m.Mode, m.Container = store.ModeContainer, &store.ContainerMeta{Enabled: true, Status: store.ContainerError, AppliedAt: &at}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	compose := []byte("services:\n  db:\n    image: mysql-8.4\n    environment:\n      MYSQL_ROOT_PASSWORD: x\n    volumes: ['db:/var/lib/mysql']\n")
	if err := os.WriteFile(filepath.Join(s.FilesDir(), store.ComposeFile), compose, 0o644); err != nil {
		t.Fatal(err)
	}
	status := func() string {
		t.Helper()
		c, ok := newProvider().Command("cluster")
		if !ok {
			t.Fatal("no cluster command")
		}
		var out strings.Builder
		if err := c.Run(context.Background(), ext.CommandEnv{DataDir: dir, Getenv: func(string) string { return "" },
			Stdin: strings.NewReader(""), Stdout: &out, Stderr: io.Discard}, []string{"status"}); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if out := status(); !strings.Contains(out, s.ViewID+"/db: ") {
		t.Errorf("without its database:\n%s", out)
	}
	if err := os.Mkdir(filepath.Join(s.FilesDir(), "db"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.FilesDir(), "db", "ibdata1"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out := status(); strings.Contains(out, s.ViewID) {
		t.Errorf("with its database:\n%s", out)
	}
	read := newProvider().bootOptions(dir).ComposeServices
	if read == nil {
		t.Fatal("the node reads no compose file")
	}
	if got, err := read(compose); err != nil || len(got) != 1 || got[0].Name != "db" || !slices.Equal(got[0].Volumes, []string{"db:/var/lib/mysql"}) {
		t.Errorf("the node reads %+v, %v", got, err)
	}
}

// The cluster commands' database list names the enabled container
// sites whose projects run a database, from any node's folder, and changes
// nothing there.
func TestCommandDatabaseSites(t *testing.T) {
	dir := t.TempDir()
	st, err := store.New(dir, "sitebin.example", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	site := func(enabled bool, compose string) string {
		s, _, err := st.Create()
		if err != nil {
			t.Fatal(err)
		}
		if err := st.Update(s, func(m *store.Meta) error {
			m.Mode = store.ModeContainer
			m.Container = &store.ContainerMeta{Enabled: enabled}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(s.FilesDir(), store.ComposeFile), []byte(compose), 0o644); err != nil {
			t.Fatal(err)
		}
		return s.ViewID
	}
	mysql := site(true, "services:\n  db:\n    image: mysql-8.4\n")
	site(true, "services:\n  web:\n    image: alpine-node-22\n")
	site(false, "services:\n  db:\n    image: mysql-8.4\n")
	if _, _, err := st.Create(); err != nil { // a file site
		t.Fatal(err)
	}
	before := dirTree(t, dir)
	got, err := databaseSites(dir)
	if err != nil || !slices.Equal(got, []string{mysql}) {
		t.Fatalf("databaseSites = %v, %v; want [%s]", got, err, mysql)
	}
	if after := dirTree(t, dir); after != before {
		t.Fatalf("the list changed the folder:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	empty := t.TempDir()
	if got, err := databaseSites(empty); err != nil || len(got) != 0 {
		t.Fatalf("an empty folder: %v, %v", got, err)
	}
	// Nothing is created there either: not even the store's own folders.
	if entries, err := os.ReadDir(empty); err != nil || len(entries) != 0 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("the list created %v in an empty folder (%v)", names, err)
	}
}

// A single instance is as it was: no switchover hooks, a runtime that
// labels nothing and asks no writer gate, a licence without a gate and no
// image puller.
func TestSingleInstanceInitUnchanged(t *testing.T) {
	d := newFakeDocker(t)
	withContainersEnv(t, d, "selfcontainer")
	dir := t.TempDir()
	p := newProvider()
	if err := p.Boot(context.Background(), dir); err != nil || p.cluster != nil {
		t.Fatalf("Boot = %v, node %v", err, p.cluster)
	}
	if err := initT(t, p, &fakeHost{dir: dir, sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}); err != nil {
		t.Fatalf("Init: %v", err)
	}
	stopRuntimeAtEnd(t, p)
	if p.handover != nil {
		t.Errorf("a single instance has switchover hooks: %+v", p.handover)
	}
	if p.containers == nil {
		t.Fatal("a single instance runs no containers")
	}
	if cfg := p.containerConfig(); cfg.Node != "" || cfg.Writer != nil {
		t.Errorf("the runtime's node %q, gate %v", cfg.Node, cfg.Writer != nil)
	}
	if p.license == nil || p.license.Gated() {
		t.Errorf("the licence: %v, gated %v", p.license != nil, p.license != nil && p.license.Gated())
	}
	if p.puller != nil {
		t.Error("a single instance pulls images ahead")
	}
	if !p.writer() {
		t.Error("a single instance is not the writer")
	}
	if s := d.seen(); len(s.removed) != 0 || len(s.netRemoved) != 0 {
		t.Errorf("a single instance's start removed %v and %v", s.removed, s.netRemoved)
	}
}

// A cluster's writer writes down again that a project ran, which an older version
// has lost, before its runtime reads a record: a start that fails writes back what
// it has read. A single instance has nobody who would go by it.
func TestAWriterNotesLostRunsBeforeItsRuntimeStarts(t *testing.T) {
	const site = "aaaaaaaaaaaaaaaaaaaaaaaaaa"
	fill := func(dir string) string {
		files := filepath.Join(dir, "sites", site, "files")
		if err := os.MkdirAll(filepath.Join(files, "data"), 0o755); err != nil {
			t.Fatal(err)
		}
		for name, text := range map[string]string{
			"../meta.json":                   `{"id":"` + site + `","mode":"container","container":{"enabled":true,"status":"error","message":"no space left on device"}}`,
			"sitebin-container-compose.yaml": "services:\n  db:\n    image: mysql-8.4\n    environment:\n      MYSQL_ROOT_PASSWORD: x\n    volumes: ['data:/var/lib/mysql']\n",
			"data/ibdata1":                   "the database",
		} {
			if err := os.WriteFile(filepath.Join(files, filepath.FromSlash(name)), []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	withContainersEnv(t, newFakeDocker(t), "selfcontainer")
	start := func(p *provider, host func(*fakeSites) ext.Host) (told []ext.ContainerState) {
		sites := &fakeSites{infos: map[string]ext.SiteInfo{}, containers: []ext.ContainerSite{{ViewID: site, Container: true}}}
		var mu sync.Mutex
		sites.stateSet = func(id string, st ext.ContainerState) {
			mu.Lock()
			defer mu.Unlock()
			if id == site && st.RanHash != "" {
				if told = append(told, st); p.containers != nil {
					t.Error("the runtime was there already")
				}
			}
		}
		if err := initT(t, p, host(sites)); err != nil {
			t.Fatalf("Init: %v", err)
		}
		p.stopContainers()
		mu.Lock()
		defer mu.Unlock()
		return told
	}

	alone := newProvider()
	dir := fill(t.TempDir())
	if err := alone.Boot(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	if told := start(alone, func(s *fakeSites) ext.Host { return &fakeHost{dir: dir, sites: s} }); len(told) != 0 {
		t.Errorf("a single instance wrote %+v", told)
	}

	dir = fill(writerFolder(t))
	p := bootProvider(t, dir)
	told := start(p, func(s *fakeSites) ext.Host { return writerHost(dir, s) })
	if len(told) != 1 || told[0].AppliedAt.IsZero() || told[0].RanHash != store.RanUnknown {
		t.Errorf("the writer wrote %+v", told)
	}
}

// mailClusterHost is a cluster host with the operator's mailer
// (ext.OperatorMailHost): it records the key of every mail, and says each
// went out.
type mailClusterHost struct {
	*clusterHost
	mu   sync.Mutex
	keys []string
}

func (h *mailClusterHost) MailOperator(key, _, _ string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.keys = append(h.keys, key)
	return true
}

func (h *mailClusterHost) mailed() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.keys)
}

// Init hands the node the host's operator mailer, and the node mails what
// it set aside that was not mailed yet, then marks it mailed. On a host
// without one, Init mails nothing, marks nothing and does not fail.
func TestProviderHandsTheNodeTheOperatorMailer(t *testing.T) {
	setAside := func(t *testing.T, dir, node string) string {
		t.Helper()
		name := "1-" + time.Now().UTC().Format("20060102T150405Z")
		b, err := json.Marshal(cluster.SetAside{Epoch: 1, AfterSeq: 3, Units: []string{"license"}, Why: []string{"journal"},
			At: time.Now(), Node: node})
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, filepath.FromSlash(cluster.DivergedDir), name)
		if err := os.MkdirAll(filepath.Join(p, "units"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, "set-aside.json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
		return name
	}
	mailedAt := func(t *testing.T, dir string) *time.Time {
		t.Helper()
		list, _, err := cluster.ListSetAside(dir)
		if err != nil || len(list) != 1 {
			t.Fatalf("ListSetAside = %+v, %v", list, err)
		}
		return list[0].MailedAt
	}

	t.Run("follower with a mailer", func(t *testing.T) {
		t.Setenv("SITEBIN_ACCOUNT_MODE", "accounts")
		errorLines(t) // the provider's own lines stay out of the test's output
		dir, _ := followerFolder(t)
		p := bootProvider(t, dir)
		self := p.cluster.Self().NodeID
		name := setAside(t, dir, self)
		host := &mailClusterHost{clusterHost: &clusterHost{fakeHost: &fakeHost{dir: dir, sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}}}
		if err := initT(t, p, host); err != nil {
			t.Fatalf("Init: %v", err)
		}
		if got := host.mailed(); !slices.Equal(got, []string{self + ":setaside:" + name}) {
			t.Errorf("mailed %q, want the set-aside once", got)
		}
		if mailedAt(t, dir) == nil {
			t.Error("the set-aside is not marked mailed")
		}
	})

	t.Run("writer without a mailer", func(t *testing.T) {
		t.Setenv("SITEBIN_ACCOUNT_MODE", "accounts")
		errorLines(t) // the provider's own lines stay out of the test's output
		dir := writerFolder(t)
		p := bootProvider(t, dir)
		setAside(t, dir, p.cluster.Self().NodeID)
		host := writerHost(dir, &fakeSites{infos: map[string]ext.SiteInfo{}})
		if _, ok := host.(ext.OperatorMailHost); ok {
			t.Fatal("the writer's host has a mailer")
		}
		if err := initT(t, p, host); err != nil {
			t.Fatalf("Init: %v", err)
		}
		if at := mailedAt(t, dir); at != nil {
			t.Errorf("the set-aside is marked mailed at %v without a mailer", at)
		}
	})
}

// A backup dumps the projects' databases from a process of its own: what it
// needs comes from the environment and the data folder.
func TestDumpDatabasesReadsTheEnvironmentAndTheFolder(t *testing.T) {
	dir := t.TempDir()
	st, err := store.New(dir, "sitebin.example", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	s, _, err := st.Create()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Update(s, func(m *store.Meta) error {
		m.Mode = store.ModeContainer
		m.Container = &store.ContainerMeta{Enabled: true}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	compose := "services:\n  db:\n    image: mysql-8.4\n    environment:\n      MYSQL_ROOT_PASSWORD: x\n    volumes:\n      - data:/var/lib/mysql\n"
	if err := os.WriteFile(filepath.Join(s.FilesDir(), store.ComposeFile), []byte(compose), 0o644); err != nil {
		t.Fatal(err)
	}
	into := filepath.Join(t.TempDir(), "dumps")
	p := newProvider()

	// Containers are off: nothing is asked and nothing written.
	if err := p.DumpDatabases(context.Background(), dir, into, true, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(into); !os.IsNotExist(err) {
		t.Fatalf("containers off: %v", err)
	}

	var asked atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		io.WriteString(w, "[]")
	}))
	defer srv.Close()
	t.Setenv("SITEBIN_ACCOUNT_MODE", "tiers")
	t.Setenv("SITEBIN_TIERS", stackTiersJSON)
	t.Setenv("SITEBIN_DEFAULT_TIER", "free")
	t.Setenv("SITEBIN_CONTAINERS", "docker")
	t.Setenv("SITEBIN_CONTAINERS_DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
	var log bytes.Buffer
	if err := p.DumpDatabases(context.Background(), dir, into, false, &log); err != nil {
		t.Fatalf("%v\n%s", err, log.String())
	}
	if asked.Load() == 0 {
		t.Error("the Engine was not asked")
	}
	if _, err := os.Lstat(filepath.Join(into, s.ViewID, "db.mysql.none-unreachable")); err != nil {
		t.Errorf("no marker: %v\n%s", err, log.String())
	}

	// A restored dump that waits is carried on, until a start has dealt with
	// it: both are in the site's settings.
	dump := filepath.Join(dir, "db-restore", s.ViewID, "db.mysql.sql")
	if err := errors.Join(os.MkdirAll(filepath.Dir(dump), 0o700), os.WriteFile(dump, []byte("-- MySQL dump\n-- Dump completed on 2026-12-20  1:02:03\n"), 0o600)); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordRestored(dir); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		started time.Duration
		want    string
	}{{-time.Hour, "db.mysql.sql"}, {time.Hour, "db.mysql.none-unreachable"}} {
		if err := st.Update(s, func(m *store.Meta) error {
			at := time.Now().Add(c.started)
			m.Container.AppliedAt = &at
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		into := filepath.Join(t.TempDir(), "dumps")
		if err := p.DumpDatabases(context.Background(), dir, into, false, &log); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(filepath.Join(into, s.ViewID, c.want)); err != nil {
			t.Errorf("started %s from the restore: %v\n%s", c.started, err, log.String())
		}
	}
}
