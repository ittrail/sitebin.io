//go:build ee

package cluster

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ittrail/sitebin.io/ee/cluster/pki"
	"github.com/ittrail/sitebin.io/internal/ids"
)

func mustState(t *testing.T, n *testNode) State {
	t.Helper()
	st, err := n.node.State()
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func pollOnce(t *testing.T, n *Node) {
	t.Helper()
	if err := n.PollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func peerOf(t *testing.T, n *testNode, other *testNode) (PeerStatus, bool) {
	t.Helper()
	p, err := LoadPeers(n.dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range p.Peers {
		if s.NodeID == other.node.Self().NodeID {
			return s, true
		}
	}
	return PeerStatus{}, false
}

// syncStates gives every node the writer's current state, so that all of them
// list each other (a member added earlier holds a state from before the later
// ones joined).
func syncStates(t *testing.T, w *testNode, others ...*testNode) {
	t.Helper()
	wst := mustState(t, w)
	for _, o := range others {
		rewriteState(t, o.dir, func(s *State) { *s = wst })
	}
}

func TestFollowerAdoptsWriterRevision(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	b := addMember(t, w, "node-b", "auto", Options{})
	bid := b.node.Self().NodeID
	if _, err := w.node.store.Update(w.node.Self().NodeID, func(s *State) error {
		for i := range s.Nodes {
			if s.Nodes[i].ID == bid {
				s.Nodes[i].Serving = true
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	pollOnce(t, b.node)
	got, want := mustState(t, b), mustState(t, w)
	if got.Revision != want.Revision {
		t.Fatalf("revision %d, writer has %d", got.Revision, want.Revision)
	}
	if e, _ := got.Node(bid); !e.Serving {
		t.Fatal("B does not serve after adopting the writer's state")
	}
}

func TestFollowerIgnoresSameEpochFromFollower(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	b := addMember(t, w, "node-b", "auto", Options{})
	c := addMember(t, w, "node-c", "auto", Options{})
	syncStates(t, w, b, c)
	// The writer moves ahead of C; B claims to be far ahead of both.
	if _, err := w.node.store.Update(w.node.Self().NodeID, func(s *State) error { s.Nodes[0].Version = "1.1.1"; return nil }); err != nil {
		t.Fatal(err)
	}
	rewriteState(t, b.dir, func(s *State) { s.Revision += 10 })
	pollOnce(t, c.node)
	if got, want := mustState(t, c).Revision, mustState(t, w).Revision; got != want {
		t.Fatalf("C holds revision %d, the writer's is %d (B's is %d)", got, want, mustState(t, b).Revision)
	}
}

func TestHigherEpochAdoptedFromAnyMember(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	b := addMember(t, w, "node-b", "auto", Options{})
	c := addMember(t, w, "node-c", "auto", Options{})
	bid := b.node.Self().NodeID
	syncStates(t, w, b, c)
	rewriteState(t, b.dir, func(s *State) { s.Epoch, s.Writer = 2, bid })
	pollOnce(t, c.node)
	if st := mustState(t, c); st.Epoch != 2 || st.Writer != bid {
		t.Fatalf("C holds epoch %d writer %s", st.Epoch, st.Writer)
	}
	// B, the epoch's writer, goes away: w can only adopt from C.
	b.stop()
	w.node.cli.http.CloseIdleConnections()
	pollOnce(t, w.node)
	if st := mustState(t, w); st.Epoch != 2 || st.Writer != bid {
		t.Fatalf("w holds epoch %d writer %s", st.Epoch, st.Writer)
	}
	if r, err := w.node.Role(); err != nil || r != RoleFollower {
		t.Fatalf("role %v, %v", r, err)
	}
}

func TestWriterRecordsReportedVersionAndAddress(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	dir, id := listMember(t, w, "node-b", "127.0.0.1:2000")
	b, err := Open(dir, Config{Listen: "127.0.0.1:0", Address: "127.0.0.1:2001"}, Options{Version: "2.0.0", Logger: quietLogger()})
	if err != nil {
		t.Fatal(err)
	}
	before := mustState(t, w).Revision
	pollOnce(t, b)
	st := mustState(t, w)
	e, _ := st.Node(id.NodeID)
	if e.Version != "2.0.0" || e.Address != "127.0.0.1:2001" || st.Revision != before+1 {
		t.Fatalf("entry %+v at revision %d (was %d)", e, st.Revision, before)
	}
	pollOnce(t, b)
	if got := mustState(t, w).Revision; got != before+1 {
		t.Fatalf("an identical poll moved the revision to %d", got)
	}
}

func TestPollRefusesBadReport(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	b := addMember(t, w, "node-b", "auto", Options{})
	before := mustState(t, w).Revision
	req, _ := http.NewRequest("POST", NodeURL(w.node.Self().NodeID, PollPath),
		strings.NewReader(`{"protocol":1,"address":"not an address"}`))
	resp, err := b.node.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 400 || errCode(t, resp) != "BAD_REQUEST" {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if got := mustState(t, w).Revision; got != before {
		t.Fatalf("revision moved to %d", got)
	}
}

func TestWriterRecordsOwnVersionAtStart(t *testing.T) {
	dir := t.TempDir()
	ln := listenLoopback(t)
	if _, err := Init(dir, InitOptions{Name: "node-w", Address: ln.Addr().String(), Version: "1.0.0", Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	w := startNode(t, dir, ln, Options{Version: "9.9.9"})
	st := mustState(t, w)
	if e, _ := st.Node(w.node.Self().NodeID); e.Version != "9.9.9" {
		t.Fatalf("version %q", e.Version)
	}
}

func TestUnreachablePeerRecorded(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	b := addMember(t, w, "node-b", "auto", Options{})
	pollOnce(t, w.node)
	first, ok := peerOf(t, w, b)
	if !ok || first.LastReached.IsZero() || first.LastError != "" {
		t.Fatalf("after a good poll: %+v", first)
	}
	b.stop()
	w.node.cli.http.CloseIdleConnections()
	pollOnce(t, w.node)
	second, _ := peerOf(t, w, b)
	if second.LastError == "" || second.LastErrorAt.IsZero() || !second.LastReached.Equal(first.LastReached) {
		t.Fatalf("after the listener closed: %+v (was %+v)", second, first)
	}
}

func TestNodeWithoutAddressIsNotPolled(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	dir, id := listMember(t, w, "node-b", "")
	b, err := Open(dir, Config{Listen: "127.0.0.1:0"}, Options{Logger: quietLogger()})
	if err != nil {
		t.Fatal(err)
	}
	pollOnce(t, w.node)
	p, err := LoadPeers(w.dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range p.Peers {
		if s.NodeID == id.NodeID {
			t.Fatalf("a node without an address has an entry: %+v", s)
		}
	}
	pollOnce(t, b)
	pollOnce(t, w.node)
	p, _ = LoadPeers(w.dir)
	var found bool
	for _, s := range p.Peers {
		if s.NodeID == id.NodeID {
			found = true
			if s.LastPolledUs.IsZero() || !s.LastReached.IsZero() {
				t.Fatalf("entry %+v", s)
			}
		}
	}
	if !found {
		t.Fatal("the node that polled us has no entry")
	}
}

func TestRemovedNodeIsRefused(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	b := addMember(t, w, "node-b", "auto", Options{})
	bid := b.node.Self().NodeID
	if _, err := w.node.store.Update(w.node.Self().NodeID, func(s *State) error {
		var keep []NodeEntry
		for _, e := range s.Nodes {
			if e.ID != bid {
				keep = append(keep, e)
			}
		}
		s.Nodes = keep
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	pollOnce(t, b.node)
	if s, ok := peerOf(t, b, w); !ok || !s.Refused || s.LastError == "" {
		t.Fatalf("peer entry for the writer: %+v (found %v)", s, ok)
	}
}

func TestForeignStateLoggedOnce(t *testing.T) {
	buf := &syncBuf{}
	w := newWriter(t, "node-w", Options{Logger: slog.New(slog.NewTextHandler(buf, nil))})
	b := addMember(t, w, "node-b", "auto", Options{})
	rewriteState(t, b.dir, func(s *State) { s.ClusterID = ids.New() })
	before := mustState(t, w)
	pollOnce(t, w.node)
	pollOnce(t, w.node)
	n := 0
	for _, l := range strings.Split(buf.String(), "\n") {
		if strings.Contains(l, "level=ERROR") && strings.Contains(l, "another cluster") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d error lines about another cluster:\n%s", n, buf.String())
	}
	after := mustState(t, w)
	if after.Revision != before.Revision || after.ClusterID != before.ClusterID {
		t.Fatal("the writer's state changed")
	}
}

func TestPollAfterLeaveDoesNotRecreateState(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	b := addMember(t, w, "node-b", "auto", Options{})
	if _, err := w.node.store.Update(w.node.Self().NodeID, func(s *State) error { s.Nodes[0].Version = "3"; return nil }); err != nil {
		t.Fatal(err)
	}
	// Left: the marker stops the adoption of a newer state.
	if err := writeDurable(abs(b.dir, LeftFile), []byte("left\n")); err != nil {
		t.Fatal(err)
	}
	stateBefore, _ := os.ReadFile(abs(b.dir, StateFile))
	if err := b.node.PollOnce(context.Background()); !errors.Is(err, ErrLeft) {
		t.Fatalf("PollOnce after leave: %v", err)
	}
	if got, _ := os.ReadFile(abs(b.dir, StateFile)); !bytes.Equal(got, stateBefore) {
		t.Fatal("a poll after the node left changed its state")
	}
	// Gone: a state file that was removed is not written again.
	if err := os.Remove(abs(b.dir, StateFile)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(abs(b.dir, LeftFile)); err != nil {
		t.Fatal(err)
	}
	if err := b.node.PollOnce(context.Background()); err == nil {
		t.Fatal("PollOnce without a state succeeded")
	}
	if _, err := os.Stat(abs(b.dir, StateFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the state file is back: %v", err)
	}
}

func TestPeersFileNeverRecreatesNodeFolder(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	b := addMember(t, w, "node-b", "auto", Options{})
	pollOnce(t, w.node)
	if err := os.RemoveAll(abs(w.dir, NodeDir)); err != nil {
		t.Fatal(err)
	}
	if err := w.node.writePeers(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(abs(w.dir, NodeDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cluster/node was recreated: %v", err)
	}
	_ = b
}

func TestListenErrorShownInPeers(t *testing.T) {
	dir := t.TempDir()
	blocker := listenLoopback(t)
	defer blocker.Close()
	addr := blocker.Addr().String()
	if _, err := Init(dir, InitOptions{Name: "node-w", Address: addr, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	n, err := Open(dir, Config{Listen: addr, Address: addr}, Options{PollEvery: time.Hour, Logger: quietLogger()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer func() { cancel(); <-n.Done() }()
	n.Start(ctx)
	<-n.polled
	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := n.writePeers(); err != nil {
			t.Fatal(err)
		}
		if p, _ := LoadPeers(dir); p.ListenError != "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no listen error in peers.json")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// fakeMember lists a fake node D in b's state (only b's) whose poll answer is
// respond(D's entry); it returns D's entry.
func fakeMember(t *testing.T, w, b *testNode, respond func(NodeEntry) PollResponse) NodeEntry {
	t.Helper()
	_, did := provision(t, w, "node-d")
	ca, _ := LoadCA(w.dir)
	d := NodeEntry{ID: did.NodeID, Name: "node-d", Fingerprint: pki.Fingerprint(did.Cert), JoinedAt: time.Now()}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		json.NewEncoder(rw).Encode(respond(d))
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{did.TLSCertificate(ca.Cert)}, MinVersion: tls.VersionTLS13}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	d.Address = srv.Listener.Addr().String()
	rewriteState(t, b.dir, func(s *State) { s.Nodes = append(s.Nodes, d) })
	return d
}

func TestUnprintablePeerVersionIsNotStored(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	b := addMember(t, w, "node-b", "auto", Options{})
	d := fakeMember(t, w, b, func(d NodeEntry) PollResponse {
		st := mustState(t, b) // the same state B holds: nothing to adopt
		return PollResponse{Protocol: Protocol, NodeID: d.ID, Version: "1.0\x1b[31m", State: st}
	})
	pollOnce(t, b.node)
	p, _ := LoadPeers(b.dir)
	for _, s := range p.Peers {
		if s.NodeID == d.ID && (s.Version != "" || s.LastReached.IsZero()) {
			t.Fatalf("entry %+v", s)
		}
	}
}

func TestFailureMessageIsCutOnACharacterBoundary(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	w.node.noteFailed("x", strings.Repeat("a", 199)+"é"+"tail", false)
	got := w.node.peers.m["x"].LastError
	if !utf8.ValidString(got) || len(got) > 200 {
		t.Fatalf("%q", got)
	}
}

// A node that adopts a state which no longer lists it acts as removed.
func TestAdoptedStateWithoutSelfActsAsRemoved(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	b := addMember(t, w, "node-b", "auto", Options{})
	bid := b.node.Self().NodeID

	// D is a fake member whose answer lists neither B nor w: a real member
	// would refuse B at its gate once its own state dropped B.
	fakeMember(t, w, b, func(d NodeEntry) PollResponse {
		return PollResponse{Protocol: Protocol, NodeID: d.ID, State: State{Format: StateFormat,
			ClusterID: mustState(t, w).ClusterID, Epoch: 2, Revision: 1, Writer: d.ID,
			Nodes: []NodeEntry{d}, UpdatedAt: time.Now()}}
	})

	b.node.PollOnce(context.Background())

	select {
	case <-b.node.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("Done never closed")
	}
	if _, err := os.Stat(abs(b.dir, LeftFile)); err != nil {
		t.Fatalf("no left marker: %v", err)
	}
	if c, err := net.DialTimeout("tcp", b.addr, time.Second); err == nil {
		c.Close()
		t.Fatal("the listener is still open")
	}
	st := mustState(t, b)
	if _, listed := st.Node(bid); listed || st.Epoch != 2 {
		t.Fatalf("state %+v", st)
	}
	if _, err := Open(b.dir, Config{}, Options{Logger: quietLogger()}); !errors.Is(err, ErrLeft) {
		t.Fatalf("Open after removal: %v", err)
	}
}
