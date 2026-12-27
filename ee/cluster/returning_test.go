//go:build ee

package cluster

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/ee/cluster/pki"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/store"
)

// member is a node's folder, its cluster address and its identity, not
// running.
type member struct {
	dir, addr, name string
	id              Identity
}

// clusterOf makes the folders of a cluster whose writer is names[0], at
// the epoch Init gives it, every node listed with an address freeAddr
// picked, none of them running. Every folder holds the final state, the
// instance secret, the CA key and the cluster id, so that each starts
// without a sync.
func clusterOf(t *testing.T, names ...string) []member {
	t.Helper()
	wdir, waddr := t.TempDir(), freeAddr(t)
	if _, err := Init(wdir, InitOptions{Name: names[0], Address: waddr, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	writeSecret(t, wdir)
	wn, err := Open(wdir, Config{Listen: waddr}, Options{Logger: quietLogger()})
	if err != nil {
		t.Fatal(err)
	}
	w := &testNode{dir: wdir, node: wn}
	ms := []member{{dir: wdir, addr: waddr, name: names[0], id: wn.Self()}}
	for _, name := range names[1:] {
		addr := freeAddr(t)
		dir, id := listMember(t, w, name, addr)
		copyFile(t, wdir, dir, SecretFile)
		copyFile(t, wdir, dir, CAKeyFile)
		ms = append(ms, member{dir: dir, addr: addr, name: name, id: id})
	}
	b, err := encodeState(mustState(t, w))
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range ms[1:] {
		if err := writeDurable(abs(m.dir, StateFile), b); err != nil {
			t.Fatal(err)
		}
	}
	return ms
}

// setEpoch sets the epoch of every folder's state.
func setEpoch(t *testing.T, ms []member, epoch uint64) {
	t.Helper()
	for _, m := range ms {
		rewriteState(t, m.dir, func(s *State) { s.Epoch = epoch })
	}
}

// promoteIn makes m's own state name m the writer of epoch, taken from
// from with kind, as a promotion leaves it; fresh writes PromotedFile too.
func promoteIn(t *testing.T, m member, epoch uint64, from journal.Position, kind string, fresh bool) {
	t.Helper()
	rewriteState(t, m.dir, func(s *State) {
		s.Epoch, s.Writer, s.Revision = epoch, m.id.NodeID, 1
		s.History = append(s.History, EpochEntry{Epoch: epoch, Writer: m.id.NodeID, Kind: kind,
			FromEpoch: from.Epoch, FromSeq: from.Seq, At: time.Now()})
	})
	if fresh {
		if err := writeMarker(m.dir, PromotedFile, promotedMarker{Epoch: epoch}); err != nil {
			t.Fatal(err)
		}
	}
}

// handoverAt leaves a switchover's record on m at step, to target, at
// epoch and seq.
func handoverAt(t *testing.T, m member, step, target string, epoch, seq uint64) {
	t.Helper()
	mk := handoverMarker{ID: ids.New(), Target: target, Step: step, Epoch: epoch, Seq: seq, Revision: 1,
		Handover: ids.New(), Started: time.Now()}
	if err := writeMarker(m.dir, HandoverFile, mk); err != nil {
		t.Fatal(err)
	}
}

// booting is a Boot running in the background.
type booting struct {
	done   chan struct{}
	r      bootResult
	cancel context.CancelFunc
	logs   *syncBuf
}

// bootAsync runs m's Boot in the background, listening on m's address, its
// log kept unless o names a logger. At cleanup its context ends, and the
// node it returned is waited for.
func bootAsync(t *testing.T, m member, o Options) *booting {
	t.Helper()
	b := &booting{done: make(chan struct{}), logs: &syncBuf{}}
	if o.Logger == nil {
		o.Logger = slog.New(slog.NewTextHandler(b.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	ctx, cancel := context.WithCancel(context.Background())
	b.cancel = cancel
	go func() {
		defer close(b.done)
		n, err := Boot(ctx, m.dir, envOf(map[string]string{"SITEBIN_CLUSTER_LISTEN": m.addr, "SITEBIN_CLUSTER_ADDRESS": m.addr}), o)
		b.r = bootResult{n, err}
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-b.done:
			if b.r.n != nil {
				<-b.r.n.Done()
			}
		case <-time.After(bootMax):
			t.Errorf("%s's Boot did not return after its context ended\nlog:\n%s", m.name, tail(b.logs.String()))
		}
	})
	return b
}

// wait waits up to d for Boot to return.
func (b *booting) wait(t *testing.T, d time.Duration) bootResult {
	t.Helper()
	select {
	case <-b.done:
		return b.r
	case <-time.After(d):
		t.Fatalf("Boot did not return within %v\nlog:\n%s", d, tail(b.logs.String()))
	}
	return bootResult{}
}

// returned reports whether Boot has returned.
func (b *booting) returned() bool {
	select {
	case <-b.done:
		return true
	default:
		return false
	}
}

// waitPending waits until m waits in its start check.
func waitPending(t *testing.T, m member, b *booting) {
	t.Helper()
	waitFor(t, handoverBound, m.name+" pending", func() bool {
		if b.returned() {
			t.Fatalf("Boot returned instead of waiting: %v, %v\nlog:\n%s", b.r.n, b.r.err, tail(b.logs.String()))
		}
		ok, _ := fileExists(abs(m.dir, PendingFile))
		return ok
	})
}

// stillPending fails unless b is still in Boot after a few rounds.
func stillPending(t *testing.T, m member, b *booting) {
	t.Helper()
	time.Sleep(2*pendingRetry + time.Second)
	if b.returned() {
		t.Fatalf("%s's Boot returned (%v, %v) while it should wait\nlog:\n%s", m.name, b.r.n, b.r.err, tail(b.logs.String()))
	}
	if ok, _ := fileExists(abs(m.dir, PendingFile)); !ok {
		t.Fatalf("%s does not wait: no %s", m.name, PendingFile)
	}
}

// namedFake is fakeMember with the fake's name: a state lists every name
// once.
func namedFake(t *testing.T, w *testNode, name string, respond func(NodeEntry) PollResponse) NodeEntry {
	t.Helper()
	_, did := provision(t, w, name)
	ca, err := LoadCA(w.dir)
	if err != nil {
		t.Fatal(err)
	}
	d := NodeEntry{ID: did.NodeID, Name: name, Fingerprint: pki.Fingerprint(did.Cert), JoinedAt: time.Now()}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		json.NewEncoder(rw).Encode(respond(d))
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{did.TLSCertificate(ca.Cert)}, MinVersion: tls.VersionTLS13}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	d.Address = srv.Listener.Addr().String()
	rewriteState(t, w.dir, func(s *State) { s.Nodes = append(s.Nodes, d) })
	return d
}

// One round counts the peers that answered, those at a higher epoch whose
// state it adopted, and those at its own epoch that name another writer; a
// peer that is down is none of them.
func TestPollRoundCounts(t *testing.T) {
	t.Parallel()
	// Opened, never started: no poll loop runs a round of its own.
	dir := t.TempDir()
	if _, err := Init(dir, InitOptions{Name: "node-w", Address: freeAddr(t), Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	writeSecret(t, dir)
	wn, err := Open(dir, Config{Listen: freeAddr(t)}, Options{Logger: quietLogger()})
	if err != nil {
		t.Fatal(err)
	}
	w := &testNode{dir: dir, node: wn}
	// The answers are made once every member is listed: base is W's state
	// then.
	var base State
	namedFake(t, w, "node-a", func(d NodeEntry) PollResponse { // W's own state
		return PollResponse{Protocol: Protocol, NodeID: d.ID, State: base}
	})
	namedFake(t, w, "node-b", func(d NodeEntry) PollResponse { // at this epoch, naming itself
		we, _ := base.Node(w.node.Self().NodeID)
		return PollResponse{Protocol: Protocol, NodeID: d.ID, State: State{Format: StateFormat, ClusterID: base.ClusterID,
			Epoch: base.Epoch, Revision: 9, Writer: d.ID, Nodes: []NodeEntry{we, d}, UpdatedAt: time.Now()}}
	})
	higher := namedFake(t, w, "node-c", func(d NodeEntry) PollResponse { // at a higher epoch, listing every member
		cur := base
		cur.Epoch, cur.Revision, cur.Writer = base.Epoch+1, 1, d.ID
		return PollResponse{Protocol: Protocol, NodeID: d.ID, State: cur}
	})
	_, down := provision(t, w, "node-x")
	rewriteState(t, w.dir, func(s *State) {
		s.Nodes = append(s.Nodes, NodeEntry{ID: down.NodeID, Name: "node-x", Address: freeAddr(t),
			Fingerprint: pki.Fingerprint(down.Cert), JoinedAt: time.Now()})
	})
	base = mustState(t, w)
	st := base
	res, err := w.node.pollRound(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Reached != 3 || res.Higher != 1 || res.Split != 1 {
		t.Fatalf("pollRound = %+v, want Reached 3, Higher 1, Split 1", res)
	}
	if cur := mustState(t, w); cur.Epoch != st.Epoch+1 || cur.Writer != higher.ID {
		t.Fatalf("the state after the round is epoch %d naming %s, want the higher one", cur.Epoch, cur.Writer)
	}
}

// A writer that starts again and reaches a follower at its epoch is the
// writer again, at once.
func TestWriterStartReachesAFollowerAndResumes(t *testing.T) {
	t.Parallel()
	ms := clusterOf(t, "node-w", "node-f")
	setEpoch(t, ms, 3)
	bootNode(t, ms[1].dir, ms[1].addr, Options{PollEvery: time.Second})
	start := time.Now()
	w := bootNode(t, ms[0].dir, ms[0].addr, Options{PollEvery: time.Second})
	if d := time.Since(start); d > handoverBound {
		t.Errorf("the writer's start took %v", d)
	}
	if w.node.Follower() {
		t.Fatalf("W started as a follower\nlog:\n%s", tail(w.logs.String()))
	}
	if st := mustState(t, w); st.Epoch != 3 || st.Writer != ms[0].id.NodeID {
		t.Fatalf("W's state is epoch %d naming %s", st.Epoch, st.Writer)
	}
	if ok, _ := fileExists(abs(ms[0].dir, PendingFile)); ok {
		t.Fatal("the pending marker is left")
	}
}

// A writer that starts again while another node was promoted to a higher
// epoch adopts that epoch and starts as a follower.
func TestWriterStartAdoptsAHigherEpochAndFollows(t *testing.T) {
	t.Parallel()
	ms := clusterOf(t, "node-w", "node-t")
	setEpoch(t, ms, 3)
	promoteIn(t, ms[1], 4, journal.Position{Epoch: 3}, KindPromote, true)
	tn := bootNode(t, ms[1].dir, ms[1].addr, Options{PollEvery: time.Second})
	if tn.node.Follower() {
		t.Fatal("T did not start as the writer")
	}
	w := bootNode(t, ms[0].dir, ms[0].addr, Options{PollEvery: time.Second})
	if !w.node.Follower() {
		t.Fatalf("W started as the writer\nlog:\n%s", tail(w.logs.String()))
	}
	if st := mustState(t, w); st.Epoch != 4 || st.Writer != ms[1].id.NodeID {
		t.Fatalf("W's state is epoch %d naming %s, want 4 naming T", st.Epoch, st.Writer)
	}
}

// A writer that reaches nobody waits: pending, with its marker, its
// containers removed once after pendingContainersAfter (never before), and
// a resume written after the wait began ends it as the writer.
func TestWriterStartReachesNobodyWaitsUntilResume(t *testing.T) {
	t.Parallel()
	ms := clusterOf(t, "node-w", "node-f")
	var clk offsetClock
	var pending atomic.Int32
	b := bootAsync(t, ms[0], Options{Now: clk.Now, OnPending: func(context.Context) error { pending.Add(1); return nil }})
	waitPending(t, ms[0], b)
	if role, err := RoleOf(ms[0].dir); err != nil || role != "pending" {
		t.Fatalf("RoleOf = %q, %v, want pending", role, err)
	}
	stillPending(t, ms[0], b)
	if n := pending.Load(); n != 0 {
		t.Fatalf("OnPending ran %d times before pendingContainersAfter", n)
	}
	clk.off.Add(int64(pendingContainersAfter + time.Second))
	waitFor(t, handoverBound, "OnPending", func() bool { return pending.Load() > 0 })
	stillPending(t, ms[0], b)
	if n := pending.Load(); n != 1 {
		t.Fatalf("OnPending ran %d times, want once", n)
	}
	if !strings.Contains(b.logs.String(), "cluster: this node was the writer of epoch 1 and reaches no other member; it waits. Run sitebin cluster resume on it once you are sure no other node was promoted") {
		t.Errorf("no pending line in the log:\n%s", tail(b.logs.String()))
	}
	if err := writeMarker(ms[0].dir, ResumeFile, nil); err != nil {
		t.Fatal(err)
	}
	r := b.wait(t, handoverBound)
	if r.err != nil || r.n == nil || r.n.Follower() {
		t.Fatalf("Boot = %v, %v, want the writer\nlog:\n%s", r.n, r.err, tail(b.logs.String()))
	}
	for _, f := range []string{PendingFile, ResumeFile} {
		if ok, _ := fileExists(abs(ms[0].dir, f)); ok {
			t.Errorf("%s is left", f)
		}
	}
}

// A container step that fails is tried again a minute later and not
// before, until it succeeds, and then never again.
func TestPendingContainersRetriedUntilTheySucceed(t *testing.T) {
	t.Parallel()
	ms := clusterOf(t, "node-w", "node-f")
	var clk offsetClock
	var calls atomic.Int32
	b := bootAsync(t, ms[0], Options{Now: clk.Now, OnPending: func(context.Context) error {
		if calls.Add(1) == 1 {
			return errors.New("the engine does not answer")
		}
		return nil
	}})
	waitPending(t, ms[0], b)
	clk.off.Add(int64(pendingContainersAfter + time.Second))
	waitFor(t, handoverBound, "the first OnPending", func() bool { return calls.Load() >= 1 })
	stillPending(t, ms[0], b)
	if n := calls.Load(); n != 1 {
		t.Fatalf("OnPending ran %d times within the minute after its failure, want once", n)
	}
	if !strings.Contains(b.logs.String(), "cluster: this waiting writer's containers are not removed; it tries again in 1m") {
		t.Errorf("no retry line in the log:\n%s", tail(b.logs.String()))
	}
	clk.off.Add(int64(pendingLogEvery))
	waitFor(t, handoverBound, "the second OnPending", func() bool { return calls.Load() >= 2 })
	clk.off.Add(int64(pendingLogEvery))
	stillPending(t, ms[0], b)
	if n := calls.Load(); n != 2 {
		t.Fatalf("OnPending ran %d times, want twice: it succeeded the second time", n)
	}
}

// A pending marker that cannot be written is tried again every round, with
// one ERROR line, and the wait goes on meanwhile.
func TestPendingMarkerRetriedUntilWritten(t *testing.T) {
	t.Parallel()
	ms := clusterOf(t, "node-w", "node-f")
	// A folder where the marker goes: the rename onto it fails.
	block := abs(ms[0].dir, PendingFile)
	if err := os.MkdirAll(filepath.Join(block, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	b := bootAsync(t, ms[0], Options{})
	const line = "cluster: the pending marker cannot be written; it is tried again every 2s"
	waitFor(t, handoverBound, "the marker's ERROR line", func() bool { return strings.Contains(b.logs.String(), line) })
	if b.returned() {
		t.Fatalf("Boot returned: %v, %v", b.r.n, b.r.err)
	}
	time.Sleep(2*pendingRetry + time.Second)
	if err := os.RemoveAll(block); err != nil {
		t.Fatal(err)
	}
	waitFor(t, handoverBound, "the marker written", func() bool {
		fi, err := os.Stat(block)
		return err == nil && fi.Mode().IsRegular()
	})
	stillPending(t, ms[0], b)
	if n := strings.Count(b.logs.String(), line); n != 1 {
		t.Errorf("the marker's ERROR line %d times, want once", n)
	}
}

// A resume marker older than the wait is no resume: it is removed,
// and the wait goes on; a signal then ends the wait, and Boot answers
// nothing.
func TestStaleResumeFileIgnored(t *testing.T) {
	t.Parallel()
	ms := clusterOf(t, "node-w", "node-f")
	if err := writeMarker(ms[0].dir, ResumeFile, nil); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(abs(ms[0].dir, ResumeFile), old, old); err != nil {
		t.Fatal(err)
	}
	b := bootAsync(t, ms[0], Options{})
	waitPending(t, ms[0], b)
	waitFor(t, handoverBound, "the stale resume marker removed", func() bool {
		ok, _ := fileExists(abs(ms[0].dir, ResumeFile))
		return !ok
	})
	stillPending(t, ms[0], b)
	b.cancel()
	if r := b.wait(t, handoverBound); r.n != nil || r.err != nil {
		t.Fatalf("Boot after a signal = %v, %v, want nothing", r.n, r.err)
	}
	if ok, _ := fileExists(abs(ms[0].dir, PendingFile)); ok {
		t.Error("the pending marker is left after the wait ended")
	}
}

// Two writers that each wait (W at epoch 3, T at 4, neither freshly
// promoted) resolve on their own through the pending nodes' read-only
// polls: W follows T, and T is the writer.
func TestTwoPendingWritersResolveByEpoch(t *testing.T) {
	t.Parallel()
	ms := clusterOf(t, "node-w", "node-t")
	setEpoch(t, ms, 3)
	promoteIn(t, ms[1], 4, journal.Position{Epoch: 3}, KindPromote, false)
	bw := bootAsync(t, ms[0], Options{PollEvery: time.Second})
	bt := bootAsync(t, ms[1], Options{PollEvery: time.Second})
	rw, rt := bw.wait(t, handoverBound), bt.wait(t, handoverBound)
	if rt.err != nil || rt.n == nil || rt.n.Follower() {
		t.Fatalf("T's Boot = %v, %v, want the writer\nlog:\n%s", rt.n, rt.err, tail(bt.logs.String()))
	}
	if rw.err != nil || rw.n == nil || !rw.n.Follower() {
		t.Fatalf("W's Boot = %v, %v, want a follower\nlog:\n%s", rw.n, rw.err, tail(bw.logs.String()))
	}
	if st, err := rw.n.State(); err != nil || st.Epoch != 4 || st.Writer != ms[1].id.NodeID {
		t.Fatalf("W's state %d naming %s (%v), want 4 naming T", st.Epoch, st.Writer, err)
	}
}

// A pending node answers a poll with its state and records nothing of the
// peer's report; it answers no other route.
func TestPendingListenerIsReadOnly(t *testing.T) {
	t.Parallel()
	ms := clusterOf(t, "node-w", "node-b")
	b := bootAsync(t, ms[0], Options{})
	waitPending(t, ms[0], b)
	before, err := os.ReadFile(abs(ms[0].dir, StateFile))
	if err != nil {
		t.Fatal(err)
	}
	bn, err := Open(ms[1].dir, Config{Listen: ms[1].addr}, Options{Logger: quietLogger()})
	if err != nil {
		t.Fatal(err)
	}
	st, err := bn.State()
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(PollRequest{Protocol: Protocol, Version: "9.9.9", Address: "127.0.0.1:29999",
		Epoch: st.Epoch, Revision: st.Revision})
	post := func(path string) (*http.Response, error) {
		req, err := http.NewRequest(http.MethodPost, NodeURL(ms[0].id.NodeID, path), bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		return bn.cli.Do(req)
	}
	var pr PollResponse
	waitFor(t, handoverBound, "the pending node's answer", func() bool {
		resp, err := post(PollPath)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		return resp.StatusCode == http.StatusOK && json.NewDecoder(resp.Body).Decode(&pr) == nil
	})
	if pr.NodeID != ms[0].id.NodeID || pr.State.Epoch != st.Epoch || pr.State.Writer != ms[0].id.NodeID {
		t.Fatalf("the answer names %s at epoch %d naming %s", pr.NodeID, pr.State.Epoch, pr.State.Writer)
	}
	after, err := os.ReadFile(abs(ms[0].dir, StateFile))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("the pending node's state changed:\n%s\nwas\n%s", after, before)
	}
	resp, err := post(LeavePath)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("the leave route on a pending node = %d, want 404", resp.StatusCode)
	}
}

// A cluster of one starts as the writer without a check, and a promotion
// marker it holds is consumed.
func TestWriterStartClusterOfOne(t *testing.T) {
	t.Parallel()
	dir, addr := t.TempDir(), freeAddr(t)
	if _, err := Init(dir, InitOptions{Name: "node-w", Address: addr, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	writeSecret(t, dir)
	if err := writeMarker(dir, PromotedFile, promotedMarker{Epoch: 1}); err != nil {
		t.Fatal(err)
	}
	w := bootNode(t, dir, addr, Options{})
	if w.node.Follower() {
		t.Fatal("a cluster of one started as a follower")
	}
	if ok, _ := fileExists(abs(dir, PromotedFile)); ok {
		t.Fatal("the promotion marker is left")
	}
}

// A wait that ended with its process (a kill) left its pending marker; a
// start that becomes the writer without waiting removes it, or the node
// would read as pending for good.
func TestKilledWaitLeavesNoPendingRole(t *testing.T) {
	t.Parallel()
	dir, addr := t.TempDir(), freeAddr(t)
	if _, err := Init(dir, InitOptions{Name: "node-w", Address: addr, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	writeSecret(t, dir)
	if err := writeMarker(dir, PendingFile, pendingMarker{Since: time.Now().Add(-time.Hour).UTC()}); err != nil {
		t.Fatal(err)
	}
	w := bootNode(t, dir, addr, Options{})
	if w.node.Follower() {
		t.Fatal("a cluster of one started as a follower")
	}
	if ok, _ := fileExists(abs(dir, PendingFile)); ok {
		t.Fatal("the pending marker of the killed wait is left")
	}
	if role, err := RoleOf(dir); err != nil || role != "writer" {
		t.Fatalf("RoleOf = %q, %v, want writer", role, err)
	}
}

// A fresh promotion (the marker names the state's epoch) starts as the
// writer without asking anyone, so with every other member down; the
// marker is consumed. A marker of another epoch is no fresh promotion.
func TestFreshPromotionSkipsTheCheck(t *testing.T) {
	t.Parallel()
	ms := clusterOf(t, "node-w", "node-f")
	st, err := NewStateStore(ms[0].dir).Current()
	if err != nil {
		t.Fatal(err)
	}
	if err := writeMarker(ms[0].dir, PromotedFile, promotedMarker{Epoch: st.Epoch}); err != nil {
		t.Fatal(err)
	}
	w := bootNode(t, ms[0].dir, ms[0].addr, Options{})
	if w.node.Follower() {
		t.Fatal("the promoted node started as a follower")
	}
	if ok, _ := fileExists(abs(ms[0].dir, PromotedFile)); ok {
		t.Fatal("the promotion marker is left")
	}
	w.stop()
	if err := writeMarker(ms[0].dir, PromotedFile, promotedMarker{Epoch: st.Epoch + 5}); err != nil {
		t.Fatal(err)
	}
	b := bootAsync(t, ms[0], Options{})
	waitPending(t, ms[0], b)
}

// A peer at this node's epoch that names another writer keeps it waiting,
// and the refusal is logged once.
func TestSplitWriterStaysPending(t *testing.T) {
	t.Parallel()
	dir, addr := t.TempDir(), freeAddr(t)
	if _, err := Init(dir, InitOptions{Name: "node-w", Address: addr, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	writeSecret(t, dir)
	wt := &testNode{dir: dir}
	st, err := NewStateStore(dir).Current()
	if err != nil {
		t.Fatal(err)
	}
	we := st.Nodes[0]
	fakeMember(t, wt, wt, func(d NodeEntry) PollResponse {
		return PollResponse{Protocol: Protocol, NodeID: d.ID, State: State{Format: StateFormat, ClusterID: st.ClusterID,
			Epoch: st.Epoch, Revision: 7, Writer: d.ID, Nodes: []NodeEntry{we, d}, UpdatedAt: time.Now()}}
	})
	m := member{dir: dir, addr: addr, name: "node-w"}
	b := bootAsync(t, m, Options{})
	waitPending(t, m, b)
	stillPending(t, m, b)
	if n := strings.Count(b.logs.String(), "cluster state refused"); n != 1 {
		t.Fatalf("the refusal is logged %d times, want once\nlog:\n%s", n, tail(b.logs.String()))
	}
}

// From confirming on, the switchover's target decides: a target at
// E + 1 naming itself makes W a follower, which restarts no project.
func TestWriterStartAfterConfirmingFollowsTheTarget(t *testing.T) {
	t.Parallel()
	ms := clusterOf(t, "node-w", "node-t")
	st, err := NewStateStore(ms[0].dir).Current()
	if err != nil {
		t.Fatal(err)
	}
	handoverAt(t, ms[0], "confirming", ms[1].id.NodeID, st.Epoch, 7)
	promoteIn(t, ms[1], st.Epoch+1, journal.Position{Epoch: st.Epoch, Seq: 7}, KindSwitchover, true)
	bootNode(t, ms[1].dir, ms[1].addr, Options{PollEvery: time.Second})
	w := bootNode(t, ms[0].dir, ms[0].addr, Options{PollEvery: time.Second})
	if !w.node.Follower() {
		t.Fatalf("W started as the writer\nlog:\n%s", tail(w.logs.String()))
	}
	if cur := mustState(t, w); cur.Epoch != st.Epoch+1 || cur.Writer != ms[1].id.NodeID {
		t.Fatalf("W's state is epoch %d naming %s", cur.Epoch, cur.Writer)
	}
	for _, f := range []string{StartContainersFile, HandoverFile} {
		if ok, _ := fileExists(abs(ms[0].dir, f)); ok {
			t.Errorf("%s is on W", f)
		}
	}
}

// From confirming on, an explicit refusal of the resent confirm by a target
// still at E makes W carry on as the writer: the projects start again, and
// the target is named.
func TestWriterStartAfterConfirmingCarriesOnAfterARefusal(t *testing.T) {
	t.Parallel()
	ms := clusterOf(t, "node-w", "node-t")
	st, err := NewStateStore(ms[0].dir).Current()
	if err != nil {
		t.Fatal(err)
	}
	handoverAt(t, ms[0], "confirming", ms[1].id.NodeID, st.Epoch, 7)
	bootNode(t, ms[1].dir, ms[1].addr, Options{PollEvery: time.Second})
	w := bootNode(t, ms[0].dir, ms[0].addr, Options{PollEvery: time.Second})
	if w.node.Follower() {
		t.Fatalf("W started as a follower\nlog:\n%s", tail(w.logs.String()))
	}
	if ok, _ := fileExists(abs(ms[0].dir, StartContainersFile)); !ok {
		t.Error("no container start marker on W")
	}
	if ok, _ := fileExists(abs(ms[0].dir, HandoverFile)); ok {
		t.Error("the switchover's record is left on W")
	}
	var line string
	for _, l := range strings.Split(w.logs.String(), "\n") {
		if strings.Contains(l, "cluster: a switchover was interrupted; this node carries on as the writer") {
			line = l
		}
	}
	if !strings.Contains(line, "level=WARN") || !strings.Contains(line, "node-t") {
		t.Fatalf("want a WARN naming node-t, got %q\nlog:\n%s", line, tail(w.logs.String()))
	}
}

// From confirming on, every step through done, a target W cannot reach
// keeps W waiting, even while another member answers at E.
func TestWriterStartAfterConfirmingWaitsWithoutTheTarget(t *testing.T) {
	t.Parallel()
	ms := clusterOf(t, "node-w", "node-t", "node-f")
	bootNode(t, ms[2].dir, ms[2].addr, Options{PollEvery: time.Second})
	st, err := NewStateStore(ms[0].dir).Current()
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []string{"confirming", "confirmed", "unknown", "ready", "done"} {
		t.Run(step, func(t *testing.T) {
			if targetDecides, ok := handoverTargetDecides(step); !ok || !targetDecides {
				t.Fatalf("handoverTargetDecides(%s) = %v, %v", step, targetDecides, ok)
			}
			handoverAt(t, ms[0], step, ms[1].id.NodeID, st.Epoch, 7)
			b := bootAsync(t, ms[0], Options{})
			waitPending(t, ms[0], b)
			stillPending(t, ms[0], b)
			b.cancel()
			if r := b.wait(t, handoverBound); r.n != nil || r.err != nil {
				t.Fatalf("Boot after a signal = %v, %v", r.n, r.err)
			}
			var m handoverMarker
			if ok, err := readMarker(ms[0].dir, HandoverFile, &m); !ok || err != nil || m.Step != step {
				t.Fatalf("the switchover's record %+v (%v, %v)", m, ok, err)
			}
			if ok, _ := fileExists(abs(ms[0].dir, StartContainersFile)); ok {
				t.Fatal("W was told to start its projects again")
			}
		})
	}
}

// The target's explicit refusal (nothing was committed) is a refusal the
// start check weighs against its next round; a 500 or 503 (a promotion
// whose outcome the target could not read back), another conflict, no
// answer, or a 200 that is not E + 1 naming the target decides nothing,
// and nothing is written. A 200 at E + 1 naming the target is taken,
// and W follows.
func TestConfirmAnswersThatDecideNothing(t *testing.T) {
	t.Parallel()
	ms := clusterOf(t, "node-w", "node-t")
	wn, err := Open(ms[0].dir, Config{Listen: ms[0].addr}, Options{Logger: quietLogger()})
	if err != nil {
		t.Fatal(err)
	}
	st, err := NewStateStore(ms[0].dir).Current()
	if err != nil {
		t.Fatal(err)
	}
	sw := &handoverMarker{Handover: "h-1", Step: "confirming", Target: ms[1].id.NodeID, Epoch: st.Epoch, Seq: 7}
	same := st
	same.Revision++
	sameBody, _ := json.Marshal(ConfirmAnswer{State: same})
	foreign := st
	foreign.Epoch, foreign.Revision, foreign.Writer, foreign.ClusterID = st.Epoch+2, 1, ms[1].id.NodeID, ids.New()
	for _, c := range []struct {
		name string
		rep  peerReply
		want startOutcome
	}{
		{"expired", peerReply{status: http.StatusConflict, code: codeHandoverExpired}, startRefused},
		{"wrong epoch", peerReply{status: http.StatusConflict, code: codeWrongEpoch}, startRefused},
		{"moved", peerReply{status: http.StatusConflict, code: codeMoved}, startRefused},
		{"500", peerReply{status: http.StatusInternalServerError, code: "INTERNAL"}, startStopped},
		{"503", peerReply{status: http.StatusServiceUnavailable, code: "STATE_UNAVAILABLE"}, startStopped},
		{"another conflict", peerReply{status: http.StatusConflict, code: "SWITCH_BUSY"}, startStopped},
		{"no answer", peerReply{err: context.DeadlineExceeded}, startStopped},
		{"200 at the same epoch", peerReply{status: http.StatusOK, body: sameBody}, startStopped},
		{"200 not json", peerReply{status: http.StatusOK, body: []byte("{")}, startStopped},
		{"superseded without a state", peerReply{status: http.StatusConflict, code: codeSuperseded}, startStopped},
		{"superseded with a state of another cluster", peerReply{status: http.StatusConflict, code: codeSuperseded, state: &foreign}, startStopped},
	} {
		out, err := wn.confirmAnswered(sw, "node-t", c.rep)
		if err != nil || out != c.want {
			t.Errorf("%s: confirmAnswered = %v, %v, want %v", c.name, out, err, c.want)
		}
		if cur := mustState(t, &testNode{dir: ms[0].dir, node: wn}); cur.Epoch != st.Epoch || cur.Writer != st.Writer || cur.Revision != st.Revision {
			t.Fatalf("%s: the state moved to epoch %d revision %d", c.name, cur.Epoch, cur.Revision)
		}
	}
	promoteIn(t, ms[1], st.Epoch+1, journal.Position{Epoch: st.Epoch, Seq: 7}, KindSwitchover, true)
	took, err := NewStateStore(ms[1].dir).Current()
	if err != nil {
		t.Fatal(err)
	}
	tookBody, _ := json.Marshal(ConfirmAnswer{State: took})
	if out, err := wn.confirmAnswered(sw, "node-t", peerReply{status: http.StatusOK, body: tookBody}); err != nil || out != startFollower {
		t.Fatalf("200 at E + 1: confirmAnswered = %v, %v, want a follower", out, err)
	}
	if cur := mustState(t, &testNode{dir: ms[0].dir, node: wn}); cur.Epoch != st.Epoch+1 || cur.Writer != ms[1].id.NodeID {
		t.Fatalf("200 at E + 1: W's state is epoch %d naming %s", cur.Epoch, cur.Writer)
	}
}

// A resent confirm answered 409 SUPERSEDED with the target's state past
// the switchover's epoch (it took over and moved on to E + 2) makes the
// waiting writer adopt that state and start as a follower.
func TestConfirmAnsweredWithANewerStateFollows(t *testing.T) {
	t.Parallel()
	ms := clusterOf(t, "node-w", "node-t")
	wn, err := Open(ms[0].dir, Config{Listen: ms[0].addr}, Options{Logger: quietLogger()})
	if err != nil {
		t.Fatal(err)
	}
	st, err := NewStateStore(ms[0].dir).Current()
	if err != nil {
		t.Fatal(err)
	}
	sw := &handoverMarker{Handover: "h-1", Step: "confirming", Target: ms[1].id.NodeID, Epoch: st.Epoch, Seq: 7}
	promoteIn(t, ms[1], st.Epoch+1, journal.Position{Epoch: st.Epoch, Seq: 7}, KindSwitchover, false)
	moved, err := NewStateStore(ms[1].dir).BumpEpoch(ms[1].id.NodeID, KindRestore, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(SupersededAnswer{Error: codeSuperseded, Message: "past", State: moved})
	if err != nil {
		t.Fatal(err)
	}
	if out, err := wn.confirmAnswered(sw, "node-t", refusalReply(http.StatusConflict, body)); err != nil || out != startFollower {
		t.Fatalf("confirmAnswered = %v, %v, want a follower", out, err)
	}
	if cur := mustState(t, &testNode{dir: ms[0].dir, node: wn}); cur.Epoch != moved.Epoch || cur.Writer != ms[1].id.NodeID {
		t.Fatalf("W's state is epoch %d naming %s, want %d naming node-t", cur.Epoch, cur.Writer, moved.Epoch)
	}
}

// fakeTarget is namedFake that also answers the switchover's confirm, with
// confirm; it counts the confirms it was sent. A poll respond answers
// false for gets a 503.
func fakeTarget(t *testing.T, w *testNode, name string, respond func(NodeEntry) (PollResponse, bool), confirm func(http.ResponseWriter), confirms *atomic.Int32) NodeEntry {
	t.Helper()
	_, did := provision(t, w, name)
	ca, err := LoadCA(w.dir)
	if err != nil {
		t.Fatal(err)
	}
	d := NodeEntry{ID: did.NodeID, Name: name, Fingerprint: pki.Fingerprint(did.Cert), JoinedAt: time.Now()}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == HandoverConfirmPath {
			confirms.Add(1)
			confirm(rw)
			return
		}
		pr, ok := respond(d)
		if !ok {
			writeError(rw, http.StatusServiceUnavailable, "STATE_UNAVAILABLE", "the state cannot be read")
			return
		}
		json.NewEncoder(rw).Encode(pr)
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{did.TLSCertificate(ca.Cert)}, MinVersion: tls.VersionTLS13}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	d.Address = srv.Listener.Addr().String()
	rewriteState(t, w.dir, func(s *State) { s.Nodes = append(s.Nodes, d) })
	return d
}

// A refusal of the resent confirm makes W the writer only with the round
// after it: the target polled at E, and no member at a higher epoch or
// naming another writer at E. A target past E + 1 that refuses (its state
// not one W can take), a target whose poll fails or answers below E while
// another member answers at E naming W, or a split in the round, keeps W
// waiting, with the record kept.
func TestRefusedConfirmWeighedAgainstTheRound(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		// target is the target's poll answer: past, base, fails or below.
		target string
		// other is a second member's answer: "" (none), split or base.
		other string
	}{
		{"the target past the next epoch", "past", ""},
		{"a split in the round", "base", "split"},
		{"the target's poll failing", "fails", "base"},
		{"the target below the switchover's epoch", "below", "base"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			dir, addr := t.TempDir(), freeAddr(t)
			if _, err := Init(dir, InitOptions{Name: "node-w", Address: addr, Now: time.Now()}); err != nil {
				t.Fatal(err)
			}
			writeSecret(t, dir)
			// E = 3, so that a state below it is valid.
			rewriteState(t, dir, func(s *State) { s.Epoch = 3 })
			wt := &testNode{dir: dir}
			wid, err := LoadIdentity(dir)
			if err != nil {
				t.Fatal(err)
			}
			var base State // W's state once every member is listed
			var confirms atomic.Int32
			target := fakeTarget(t, wt, "node-t", func(d NodeEntry) (PollResponse, bool) {
				switch c.target {
				case "base": // at E, naming W
					return PollResponse{Protocol: Protocol, NodeID: d.ID, State: base}, true
				case "fails":
					return PollResponse{}, false
				case "below": // a valid state of this cluster at E - 1, naming W
					below := base
					below.Epoch, below.Revision = base.Epoch-1, 1
					return PollResponse{Protocol: Protocol, NodeID: d.ID, State: below}, true
				}
				// E + 2 without W: a state W does not take.
				past := base
				past.Epoch, past.Revision, past.Writer = base.Epoch+2, 1, d.ID
				past.Nodes = nil
				for _, e := range base.Nodes {
					if e.ID != wid.NodeID {
						past.Nodes = append(past.Nodes, e)
					}
				}
				return PollResponse{Protocol: Protocol, NodeID: d.ID, State: past}, true
			}, func(rw http.ResponseWriter) {
				writeError(rw, http.StatusConflict, codeMoved, "this node's applied position or cluster state is no longer the writer's")
			}, &confirms)
			var otherPolled atomic.Int32
			switch c.other {
			case "split":
				namedFake(t, wt, "node-d", func(d NodeEntry) PollResponse { // at E, naming itself
					other := base
					other.Revision, other.Writer = base.Revision+5, d.ID
					return PollResponse{Protocol: Protocol, NodeID: d.ID, State: other}
				})
			case "base":
				namedFake(t, wt, "node-d", func(d NodeEntry) PollResponse { // at E, naming W: the round is clear
					otherPolled.Add(1)
					return PollResponse{Protocol: Protocol, NodeID: d.ID, State: base}
				})
			}
			base, err = NewStateStore(dir).Current()
			if err != nil {
				t.Fatal(err)
			}
			m := member{dir: dir, addr: addr, name: "node-w", id: wid}
			handoverAt(t, m, "confirming", target.ID, base.Epoch, 7)
			b := bootAsync(t, m, Options{})
			waitPending(t, m, b)
			waitFor(t, handoverBound, "the confirm refused", func() bool { return confirms.Load() > 0 })
			if c.other == "base" {
				// Two more rounds reached node-d after the refusal: one of
				// them weighed it.
				seen := otherPolled.Load()
				waitFor(t, handoverBound, "node-d polled after the refusal", func() bool { return otherPolled.Load() >= seen+2 })
			}
			stillPending(t, m, b)
			if ok, _ := fileExists(abs(dir, StartContainersFile)); ok {
				t.Fatal("W was told to start its projects again")
			}
			if ok, _ := fileExists(abs(dir, HandoverFile)); !ok {
				t.Fatal("the switchover's record is gone")
			}
			if cur, err := NewStateStore(dir).Current(); err != nil || cur.Epoch != base.Epoch || cur.Writer != wid.NodeID {
				t.Fatalf("W's state is epoch %d naming %s (%v)", cur.Epoch, cur.Writer, err)
			}
		})
	}
}

// A wait the operator resumes after moving the state on (a resume takes
// E + 2) starts the writer at the state on disk: its journal opens at
// E + 2.
func TestResumedWaitOpensTheJournalAtTheStateOnDisk(t *testing.T) {
	t.Parallel()
	ms := clusterOf(t, "node-w", "node-f")
	st, err := NewStateStore(ms[0].dir).Current()
	if err != nil {
		t.Fatal(err)
	}
	b := bootAsync(t, ms[0], Options{})
	waitPending(t, ms[0], b)
	if _, err := NewStateStore(ms[0].dir).BumpEpoch(ms[0].id.NodeID, KindResume, time.Now(), journal.Position{Epoch: st.Epoch}); err != nil {
		t.Fatal(err)
	}
	if err := writeMarker(ms[0].dir, ResumeFile, nil); err != nil {
		t.Fatal(err)
	}
	r := b.wait(t, handoverBound)
	if r.err != nil || r.n == nil || r.n.Follower() {
		t.Fatalf("Boot = %v, %v, want the writer\nlog:\n%s", r.n, r.err, tail(b.logs.String()))
	}
	if e := r.n.Journal().Epoch(); e != st.Epoch+2 {
		t.Fatalf("the journal opened at epoch %d, want %d", e, st.Epoch+2)
	}
	if cur, err := r.n.State(); err != nil || cur.Epoch != st.Epoch+2 {
		t.Fatalf("the state is epoch %d (%v), want %d", cur.Epoch, err, st.Epoch+2)
	}
}

// A resumed wait whose state cannot be read once the check decided fails
// Boot with an error naming the state file: the node never opens its
// journal at the epoch it read before the wait.
func TestResumedWaitWithAnUnreadableStateDoesNotStart(t *testing.T) {
	t.Parallel()
	ms := clusterOf(t, "node-w", "node-f")
	b := bootAsync(t, ms[0], Options{startChecked: func() {
		if err := os.WriteFile(abs(ms[0].dir, StateFile), []byte("{"), 0o600); err != nil {
			t.Error(err)
		}
	}})
	waitPending(t, ms[0], b)
	if err := writeMarker(ms[0].dir, ResumeFile, nil); err != nil {
		t.Fatal(err)
	}
	r := b.wait(t, handoverBound)
	if r.n != nil {
		t.Fatalf("Boot started the writer over a state it cannot read\nlog:\n%s", tail(b.logs.String()))
	}
	want := "cluster: the cluster state " + StateFile + " cannot be read before this node starts as the writer"
	if r.err == nil || !strings.HasPrefix(r.err.Error(), want) {
		t.Fatalf("Boot = %v, want %q", r.err, want)
	}
}

// A follower the waiting writer cannot poll (the state lists no address
// for it) is still heard: its poll at this epoch naming this node makes
// the writer start.
func TestWaitingWriterHeardByAFollowerWithoutAnAddress(t *testing.T) {
	t.Parallel()
	ms := clusterOf(t, "node-w", "node-f")
	rewriteState(t, ms[0].dir, func(s *State) {
		for i := range s.Nodes {
			if s.Nodes[i].ID == ms[1].id.NodeID {
				s.Nodes[i].Address = ""
			}
		}
	})
	b := bootAsync(t, ms[0], Options{})
	waitPending(t, ms[0], b)
	stillPending(t, ms[0], b)
	bootNode(t, ms[1].dir, ms[1].addr, Options{PollEvery: time.Second})
	r := b.wait(t, handoverBound)
	if r.err != nil || r.n == nil || r.n.Follower() {
		t.Fatalf("Boot = %v, %v, want the writer\nlog:\n%s", r.n, r.err, tail(b.logs.String()))
	}
	if !strings.Contains(b.logs.String(), "node-f polled this node at epoch") {
		t.Errorf("no line naming node-f's poll:\n%s", tail(b.logs.String()))
	}
	if ok, _ := fileExists(abs(ms[0].dir, PendingFile)); ok {
		t.Error("the pending marker is left")
	}
}

// dropAddress lists the member id in w's state without an address: w
// never polls it and hears it only when it polls w.
func dropAddress(t *testing.T, w member, id string) {
	t.Helper()
	rewriteState(t, w.dir, func(s *State) {
		for i := range s.Nodes {
			if s.Nodes[i].ID == id {
				s.Nodes[i].Address = ""
			}
		}
	})
}

// pollFrom sends the waiting writer w one poll as fn, at epoch naming
// writer, once its listener answers.
func pollFrom(t *testing.T, fn *Node, w member, epoch uint64, writer string) {
	t.Helper()
	body, err := json.Marshal(PollRequest{Protocol: Protocol, Version: "9.9.9", Address: "127.0.0.1:29999",
		Epoch: epoch, Writer: writer})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, handoverBound, "the waiting writer's answer", func() bool {
		req, err := http.NewRequest(http.MethodPost, NodeURL(w.id.NodeID, PollPath), bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := fn.cli.Do(req)
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})
}

// A waiting writer sent a poll at its epoch naming another writer, or at
// a higher epoch, no longer starts as the writer on its own: a later poll
// at its epoch naming it changes nothing. The line is said once.
func TestWaitingWriterHeardASplitOrAHigherEpoch(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, line string
		higher     bool
	}{
		{"another writer at this epoch", "naming another writer", false},
		{"a higher epoch", "past this node's", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ms := clusterOf(t, "node-w", "node-f")
			dropAddress(t, ms[0], ms[1].id.NodeID)
			st, err := NewStateStore(ms[0].dir).Current()
			if err != nil {
				t.Fatal(err)
			}
			b := bootAsync(t, ms[0], Options{})
			waitPending(t, ms[0], b)
			fn, err := Open(ms[1].dir, Config{Listen: ms[1].addr}, Options{Logger: quietLogger()})
			if err != nil {
				t.Fatal(err)
			}
			first := func() {
				if c.higher {
					pollFrom(t, fn, ms[0], st.Epoch+1, ms[1].id.NodeID)
				} else {
					pollFrom(t, fn, ms[0], st.Epoch, ms[1].id.NodeID)
				}
			}
			first()
			waitFor(t, handoverBound, "the line for the first poll", func() bool { return strings.Contains(b.logs.String(), c.line) })
			pollFrom(t, fn, ms[0], st.Epoch, ms[0].id.NodeID)
			first()
			stillPending(t, ms[0], b)
			if strings.Contains(b.logs.String(), "naming it the writer") {
				t.Fatalf("the poll naming W started it:\n%s", tail(b.logs.String()))
			}
			if n := strings.Count(b.logs.String(), c.line); n != 1 {
				t.Errorf("%q said %d times, want once:\n%s", c.line, n, tail(b.logs.String()))
			}
		})
	}
}

// rawMessages keeps each log record's message as written, unescaped:
// what a terminal following the log would be sent.
type rawMessages struct{ buf *syncBuf }

func (h rawMessages) Enabled(context.Context, slog.Level) bool { return true }
func (h rawMessages) Handle(_ context.Context, r slog.Record) error {
	_, err := h.buf.Write([]byte(r.Message + "\n"))
	return err
}
func (h rawMessages) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h rawMessages) WithGroup(string) slog.Handler      { return h }

// A poll naming a writer that is no node id counts as nothing, neither a
// split nor this node, and the value is said quoted, never as sent.
func TestWaitingWriterHeardAWriterThatIsNoNodeID(t *testing.T) {
	t.Parallel()
	ms := clusterOf(t, "node-w", "node-f")
	dropAddress(t, ms[0], ms[1].id.NodeID)
	st, err := NewStateStore(ms[0].dir).Current()
	if err != nil {
		t.Fatal(err)
	}
	raw := &syncBuf{}
	b := bootAsync(t, ms[0], Options{Logger: slog.New(rawMessages{raw})})
	waitPending(t, ms[0], b)
	fn, err := Open(ms[1].dir, Config{Listen: ms[1].addr}, Options{Logger: quietLogger()})
	if err != nil {
		t.Fatal(err)
	}
	bad := "node\x1b[31m"
	pollFrom(t, fn, ms[0], st.Epoch, bad)
	want := "naming a writer that is no node id, " + strconv.Quote(bad)
	waitFor(t, handoverBound, "the quoted line", func() bool { return strings.Contains(raw.String(), want) })
	if strings.Contains(raw.String(), bad) {
		t.Fatalf("the value reached the log as sent:\n%q", raw.String())
	}
	// Not a split: the member's poll at this epoch naming W starts it.
	pollFrom(t, fn, ms[0], st.Epoch, ms[0].id.NodeID)
	r := b.wait(t, handoverBound)
	if r.err != nil || r.n == nil || r.n.Follower() {
		t.Fatalf("Boot = %v, %v, want the writer\nlog:\n%s", r.n, r.err, tail(raw.String()))
	}
}

// The listener keeps each member's latest poll: an older poll at this
// epoch naming this node, still queued when the same member's poll at a
// higher epoch came, is never weighed. Another member's poll is kept
// beside it.
func TestHeardPollsKeepTheLatestPerMember(t *testing.T) {
	t.Parallel()
	ms := clusterOf(t, "node-w", "node-f", "node-g")
	wn, err := Open(ms[0].dir, Config{Listen: ms[0].addr}, Options{Logger: quietLogger()})
	if err != nil {
		t.Fatal(err)
	}
	st, err := NewStateStore(ms[0].dir).Current()
	if err != nil {
		t.Fatal(err)
	}
	w, f, g := ms[0].id.NodeID, ms[1].id.NodeID, ms[2].id.NodeID
	h := newHeardPolls()
	h.put(f, PollRequest{Epoch: st.Epoch, Writer: w})
	h.put(f, PollRequest{Epoch: st.Epoch + 1, Writer: f})
	polls := h.take()
	var ev startEvidence
	out, err := wn.heardFrom(nil, polls, &ev)
	if err != nil || out != startStopped || !ev.higherHeard {
		t.Fatalf("heardFrom = %v, %v, higher heard %v; want no start and the higher epoch heard", out, err, ev.higherHeard)
	}
	if len(polls) != 1 || polls[0].peer != f || polls[0].req.Epoch != st.Epoch+1 {
		t.Fatalf("taken: %+v, want only node-f's poll at epoch %d", polls, st.Epoch+1)
	}
	if left := h.take(); len(left) != 0 {
		t.Fatalf("a take forgot nothing: %+v", left)
	}
	h.put(f, PollRequest{Epoch: st.Epoch, Writer: w})
	h.put(g, PollRequest{Epoch: st.Epoch, Writer: w})
	if polls := h.take(); len(polls) != 2 {
		t.Fatalf("taken: %+v, want a poll of each member", polls)
	}
}

// A fresh promotion's marker stays until Boot succeeded: a start that
// fails after the writer role was taken does not lose it, and the next
// start does not ask the cluster.
func TestPromotionMarkerKeptWhenBootFails(t *testing.T) {
	t.Parallel()
	ms := clusterOf(t, "node-w", "node-t")
	st, err := NewStateStore(ms[1].dir).Current()
	if err != nil {
		t.Fatal(err)
	}
	promoteIn(t, ms[1], st.Epoch+1, journal.Position{Epoch: st.Epoch}, KindPromote, true)
	// A file where the journal goes: replication cannot be prepared.
	jdir := abs(ms[1].dir, units.JournalDir)
	if err := os.RemoveAll(jdir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(jdir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n, err := Boot(ctx, ms[1].dir, envOf(map[string]string{"SITEBIN_CLUSTER_LISTEN": ms[1].addr}), Options{Logger: quietLogger()})
	if n != nil {
		cancel()
		<-n.Done()
		t.Fatal("Boot started over a journal that cannot open")
	}
	if err == nil || !strings.HasPrefix(err.Error(), "cluster replication: ") {
		t.Fatalf("Boot = %v, want the replication's error", err)
	}
	if ok, _ := fileExists(abs(ms[1].dir, PromotedFile)); !ok {
		t.Fatal("the failed start consumed the promotion marker")
	}
	if err := os.Remove(jdir); err != nil {
		t.Fatal(err)
	}
	b := bootAsync(t, ms[1], Options{})
	r := b.wait(t, handoverBound)
	if r.err != nil || r.n == nil || r.n.Follower() {
		t.Fatalf("Boot = %v, %v, want the writer at once\nlog:\n%s", r.n, r.err, tail(b.logs.String()))
	}
	if strings.Contains(b.logs.String(), "reaches no other member") {
		t.Errorf("the start asked the cluster:\n%s", tail(b.logs.String()))
	}
	if ok, _ := fileExists(abs(ms[1].dir, PromotedFile)); ok {
		t.Error("the promotion marker is left after a good start")
	}
}

// W is killed at confirming while T holds at committed.
// W's start never makes it the writer, and it follows T at E + 1.
func TestWriterKilledAtConfirmingFollowsTheCommittedTarget(t *testing.T) {
	t.Parallel()
	s := bootSwitch(t, switchOpts{follower: func(o *Options) { o.testHold = true }})
	e := mustState(t, s.w).Epoch
	writeHold(t, s.tn.dir, "committed")
	s.start(t, SwitchOptions{Force: true})
	waitHeld(t, s.tn, "committed")
	var mk handoverMarker
	if ok, err := readMarker(s.w.dir, HandoverFile, &mk); !ok || err != nil || mk.Step != "confirming" {
		t.Fatalf("W's switchover record %+v (%v, %v), want confirming", mk, ok, err)
	}
	s.w.stop()
	m := member{dir: s.w.dir, addr: s.w.addr, name: "node-w"}
	b := bootAsync(t, m, Options{PollEvery: time.Second, Version: "1.2.3"})
	deadline := time.Now().Add(3 * pendingRetry)
	for time.Now().Before(deadline) {
		if b.returned() && (b.r.n == nil || !b.r.n.Follower()) {
			t.Fatalf("W's Boot = %v, %v while T holds at committed\nlog:\n%s", b.r.n, b.r.err, tail(b.logs.String()))
		}
		time.Sleep(50 * time.Millisecond)
	}
	writeHold(t, s.tn.dir, "")
	r := b.wait(t, 2*time.Minute)
	if r.err != nil || r.n == nil || !r.n.Follower() {
		t.Fatalf("W's Boot = %v, %v, want a follower\nlog:\n%s", r.n, r.err, tail(b.logs.String()))
	}
	if st, err := r.n.State(); err != nil || st.Epoch != e+1 || st.Writer != s.tn.node.Self().NodeID {
		t.Fatalf("W's state %d naming %s (%v), want E + 1 naming T", st.Epoch, st.Writer, err)
	}
	if ok, _ := fileExists(abs(s.w.dir, StartContainersFile)); ok {
		t.Error("W was told to start its projects again")
	}
}

// Before confirming (holding through prepared), W carries on as the
// writer: its projects start again, the record goes, and it says so. A step
// outside the set stops the start, and the record stays.
func TestInterruptedHandoverAtStart(t *testing.T) {
	t.Parallel()
	dir, addr := t.TempDir(), freeAddr(t)
	if _, err := Init(dir, InitOptions{Name: "node-w", Address: addr, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	writeSecret(t, dir)
	m := member{dir: dir, addr: addr, name: "node-w"}
	st, err := NewStateStore(dir).Current()
	if err != nil {
		t.Fatal(err)
	}
	target := ids.New()
	for _, step := range []string{"holding", "paused", "frozen", "preparing", "prepared"} {
		t.Run(step, func(t *testing.T) {
			if targetDecides, ok := handoverTargetDecides(step); !ok || targetDecides {
				t.Fatalf("handoverTargetDecides(%s) = %v, %v", step, targetDecides, ok)
			}
			if _, err := takeMarker(dir, StartContainersFile); err != nil {
				t.Fatal(err)
			}
			handoverAt(t, m, step, target, st.Epoch, 7)
			w := bootNode(t, dir, addr, Options{})
			defer w.stop()
			if w.node.Follower() {
				t.Fatal("W started as a follower")
			}
			if ok, _ := fileExists(abs(dir, StartContainersFile)); !ok {
				t.Error("no container start marker")
			}
			if ok, _ := fileExists(abs(dir, HandoverFile)); ok {
				t.Error("the switchover's record is left")
			}
			if !strings.Contains(w.logs.String(), "cluster: a switchover was interrupted; this node carries on as the writer") {
				t.Errorf("no WARN in the log:\n%s", tail(w.logs.String()))
			}
		})
	}
	t.Run("a step outside the set", func(t *testing.T) {
		handoverAt(t, m, "idle", target, st.Epoch, 7)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		n, err := Boot(ctx, dir, envOf(map[string]string{"SITEBIN_CLUSTER_LISTEN": addr}), Options{Logger: quietLogger()})
		if err == nil || n != nil {
			if n != nil {
				cancel()
				<-n.Done()
			}
			t.Fatalf("Boot = %v, %v, want an error", n, err)
		}
		if want := `cluster: the switchover record names the step "idle", which this release never writes; the node does not start`; err.Error() != want {
			t.Errorf("Boot = %q, want %q", err, want)
		}
		if ok, _ := fileExists(abs(dir, HandoverFile)); !ok {
			t.Error("the switchover's record was removed")
		}
	})
	t.Run("a record that cannot be read", func(t *testing.T) {
		if err := os.WriteFile(abs(dir, HandoverFile), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		n, err := Boot(ctx, dir, envOf(map[string]string{"SITEBIN_CLUSTER_LISTEN": addr}), Options{Logger: quietLogger()})
		if n != nil {
			cancel()
			<-n.Done()
			t.Fatal("Boot started over an unreadable switchover record")
		}
		if err == nil || !strings.HasPrefix(err.Error(), "cluster: the switchover record cluster/node/handover.json cannot be read: ") ||
			!strings.HasSuffix(err.Error(), "; the node does not start. Find out with sitebin cluster status on the other members whether another node took over, then remove the file and start it again") {
			t.Fatalf("Boot = %v", err)
		}
		if ok, _ := fileExists(abs(dir, HandoverFile)); !ok {
			t.Error("the switchover's record was removed")
		}
	})
}

// A plan a follower's apply left staged is finished before that node takes
// the writer role after a promotion; one that cannot be finished stops
// Boot, and the promotion still counts at the next start.
func TestNewWriterFinishesAStagedApply(t *testing.T) {
	t.Parallel()
	var stopAt atomic.Pointer[string]
	var endF atomic.Pointer[func()]
	w, fs, root := bootCluster(t, 1, func(r *rig) {
		r.follower = func(o *repl.FollowerOptions) {
			o.Reconcile = 24 * time.Hour
			o.Between = func(unit, step string) error {
				if u := stopAt.Load(); u != nil && unit == *u && step == "strict" {
					if end := endF.Load(); end != nil {
						(*end)()
					}
					return errors.New("stopped after step 1")
				}
				return nil
			}
		}
	})
	f := fs[0]
	waitSynced(t, w, f, 2*time.Minute)
	endF.Store(&f.cancel)
	plain := root.Sites["plain"]
	unit := store.SiteUnit(plain.ViewID)
	stopAt.Store(&unit)
	if err := root.Store.SaveFile(plain, "staged.txt", strings.NewReader("placed by the resume")); err != nil {
		t.Fatal(err)
	}
	staged := abs(f.dir, "sites/"+plain.ViewID+"/files/staged.txt")
	staging := abs(f.dir, units.StagingDir)
	// The hook ends F's run at the first stop: a retry would stage the unit
	// again, discarding the interrupted plan.
	select {
	case <-f.node.Done():
	case <-time.After(2 * time.Minute):
		t.Fatalf("the apply never stopped at its step 1\nlog:\n%s", tail(f.logs.String()))
	}
	w.stop()
	if ok, _ := fileExists(staged); ok {
		t.Fatal("the file landed before the stop")
	}
	plans, _ := filepath.Glob(filepath.Join(staging, "*", "plan.json"))
	if len(plans) != 1 {
		t.Fatalf("staged plans %v, want one", plans)
	}
	if b, err := os.ReadFile(plans[0]); err != nil || !strings.Contains(string(b), "files/staged.txt") {
		t.Fatalf("the staged plan does not place the file: %s %v", b, err)
	}
	if _, err := NewStateStore(f.dir).Promote(f.node.Self().NodeID, PromoteOptions{Kind: KindPromote, Checked: checkedOf(t, f.dir)}); err != nil {
		t.Fatal(err)
	}

	// The staging folder is no folder: nothing can be finished.
	aside := staging + ".aside"
	if err := os.Rename(staging, aside); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staging, []byte("not a folder"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n, err := Boot(ctx, f.dir, envOf(map[string]string{"SITEBIN_CLUSTER_LISTEN": f.addr}), Options{Logger: quietLogger()})
	if n != nil {
		cancel()
		<-n.Done()
		t.Fatal("Boot started a node over an unfinishable plan")
	}
	if err == nil || !strings.HasPrefix(err.Error(), "cluster: a staged apply could not be finished before this node becomes the writer: ") ||
		!strings.HasSuffix(err.Error(), "; it does not start") {
		t.Fatalf("Boot = %v", err)
	}
	if ok, _ := fileExists(abs(f.dir, PromotedFile)); !ok {
		t.Fatal("the promotion marker went with the failed start")
	}
	if err := os.Remove(staging); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(aside, staging); err != nil {
		t.Fatal(err)
	}

	t2 := bootNode(t, f.dir, f.addr, Options{})
	if t2.node.Follower() {
		t.Fatal("the promoted node started as a follower")
	}
	if b, err := os.ReadFile(staged); err != nil || string(b) != "placed by the resume" {
		t.Fatalf("the staged file: %q, %v\nlog:\n%s", b, err, tail(t2.logs.String()))
	}
	if ents, err := os.ReadDir(staging); err != nil || len(ents) != 0 {
		t.Fatalf("the staging folder: %v, %v", ents, err)
	}
}

// A writer whose folder was restored from a backup starts in a new epoch
// (restore, epoch + 1), and the marker goes; its follower then resets.
func TestRestoredMarkerBumpsTheEpoch(t *testing.T) {
	t.Parallel()
	w, fs, root := bootCluster(t, 1, quietRuns)
	f := fs[0]
	waitSynced(t, w, f, 2*time.Minute)
	e := mustState(t, w).Epoch
	gen := f.node.Replica().Resets()
	w.stop()
	if err := store.WriteClusterRestored(w.dir, time.Now()); err != nil {
		t.Fatal(err)
	}
	w2 := bootNode(t, w.dir, w.addr, rig{}.writerOptions())
	rewire(w2, root)
	if w2.node.Follower() {
		t.Fatal("the restored writer started as a follower")
	}
	st := mustState(t, w2)
	if last := st.History[len(st.History)-1]; st.Epoch != e+1 || st.Writer != w2.node.Self().NodeID ||
		last.Kind != KindRestore || last.Epoch != e+1 {
		t.Fatalf("the state is epoch %d naming %s, history %+v", st.Epoch, st.Writer, st.History)
	}
	if ok, _ := fileExists(abs(w.dir, RestoredFile)); ok {
		t.Fatal("the restore marker is left")
	}
	if !strings.Contains(w2.logs.String(), "level=WARN") || !strings.Contains(w2.logs.String(), "restored") {
		t.Errorf("no WARN about the restore:\n%s", tail(w2.logs.String()))
	}
	boot := w2.node.Journal().Boot()
	waitFor(t, 2*time.Minute, "the follower's reconciliation in the new epoch", func() bool {
		pollOnce(t, f.node)
		p := f.node.Replica().Progress()
		return p.WriterBoot == boot && p.Applied.Epoch == e+1 && p.Reconciled
	})
	if strings.Contains(f.logs.String(), "continues without a reset") {
		t.Fatalf("the follower continued into a restore epoch:\n%s", tail(f.logs.String()))
	}
	// One reset: the restore epoch's head is the follower's new start.
	if got := f.node.Replica().Resets(); got != gen+1 {
		t.Fatalf("the follower reset %d times, want once", got-gen)
	}
}

// A backup that is put back brings other databases, or none, and keeps the
// node's own notes.
func TestARestoreForgetsWhatWasStarted(t *testing.T) {
	t.Parallel()
	m := aLoneWriter(t, KindInit, true)
	site := mysqlSite(t, m.dir)
	if err := dbreplica.SetStarted(m.dir, site, "db"); err != nil {
		t.Fatal(err)
	}
	ranThis(t, m.dir)
	putFile(t, abs(m.dir, RestoredFile), "")
	comesUp(t, m, Options{}, func(n *Node) {
		if started, err := dbreplica.Started(m.dir, site, "db"); started || err != nil {
			t.Errorf("started: %v, %v", started, err)
		}
		if !notedDown(t, m.dir, site) {
			t.Error("the missing database is not noted down")
		}
		if ready, err := n.siteReady(site); ready || err != nil {
			t.Errorf("ready: %v, %v", ready, err)
		}
	})
}
