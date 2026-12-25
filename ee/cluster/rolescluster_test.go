//go:build ee

package cluster

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/ee/cluster/pki"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/internal/store"
)

// In-process clusters whose roles change: a writer W, the switchover's
// target T and another follower F, each through the real Boot, the real
// wire between them and the core's API behind an Edge on every node, run by
// members as a process supervisor runs sitebin: a node whose role changed
// boots again in its new role. They show end to end that a planned
// switchover loses no acknowledged write and keeps F in rotation, that a
// crash at any step of one settles to exactly one writer, that an emergency
// promotion works, and that a writer that comes back after one sets aside
// what only it wrote.

// roleRig is every role test's rig: each node at release 1.2.3 (a release
// version, so that a follower is promotable), its switchover test hold on,
// and a mail round every 100 ms.
func roleRig(r *rig) {
	r.version = "1.2.3"
	on := func(o *Options) { o.testHold, o.testMailEvery = true, 100*time.Millisecond }
	r.writerOpts, r.followerOpts = on, on
}

// roles is a members cluster whose followers hold what the writer holds,
// with a site of its own that the tests write into.
type roles struct {
	*members
	site  *store.Site
	pw    string
	epoch uint64 // the writer's epoch at the start
}

// roleSlots caps how many role rigs run at once at three. Each runs two or
// three nodes with their supervisors, replication, mail rounds and a
// switchover, and every role test of the package booted at once loaded the
// host so far that waits bounded for one rig's events ran out. Three keep
// the role tests running beside the package's other tests and leave each
// rig's bounds what they say.
var roleSlots = make(chan struct{}, 3)

// roleSlotMax bounds the wait for a role rig's slot: every role test ahead
// of this one ends within it.
const roleSlotMax = 15 * time.Minute

// bootRoles boots W (node-w) and followers more nodes (node-f1 is T),
// waits until every follower holds what W holds and W holds a fresh,
// promotable report of each, and switches every follower's serving on. It
// first takes one of roleSlots, which it gives back once the rig is down.
func bootRoles(t *testing.T, followers int, tune ...func(*rig)) *roles {
	t.Helper()
	select {
	case roleSlots <- struct{}{}:
	case <-time.After(roleSlotMax):
		t.Fatalf("no role rig slot came free within %s", roleSlotMax)
	}
	t.Cleanup(func() { <-roleSlots })
	c := bootMembers(t, followers, append([]func(*rig){roleRig}, tune...)...)
	w := c.node("node-w")
	site, pw := newSite(t, c.root.Store, "<p>roles</p>")
	var fs []*testNode
	for _, name := range c.names[1:] {
		f := c.node(name)
		waitSynced(t, w, f, 2*time.Minute)
		fs = append(fs, f)
	}
	waitReported(t, w, fs...)
	serveOn(t, w, fs...)
	return &roles{members: c, site: site, pw: pw, epoch: mustState(t, w).Epoch}
}

// kitOf is name's kit.
func (c *roles) kitOf(name string) *nodeKit { return c.byName[name].kit }

// switchTo starts W's switch to target, forced, in the background, asked
// again while it is refused (switchSetup.start). With a write loop, the
// loop pauses until the switch holds and the target first applies every
// record W has: the switch's checks refuse a target with changes still to
// apply, which a steady stream of writes on a loaded host can keep it from
// ever passing. Once the switch holds, the writes go on, and W holds them.
func (c *roles) switchTo(t *testing.T, target string, l *writeLoop) (*switchSetup, <-chan switchOut) {
	t.Helper()
	s := &switchSetup{w: c.node("node-w"), tn: c.node(target), clk: c.kitOf("node-w").clk}
	if l == nil {
		return s, s.start(t, SwitchOptions{Force: true})
	}
	l.pause()
	defer l.resume()
	waitApplied(t, s.w, s.tn)
	ch := s.start(t, SwitchOptions{Force: true})
	waitFor(t, handoverBound, "W's switch holding", func() bool { return s.w.node.HandoverStatus().Step != "" })
	return s, ch
}

// skipDrain moves W's clock past the drain's lead once its switch holds, so
// that the freeze does not wait for it.
func skipDrain(t *testing.T, s *switchSetup) {
	t.Helper()
	waitFor(t, handoverBound, "W's switch holding", func() bool { return s.w.node.HandoverStatus().Step != "" })
	s.clk.off.Add(int64(drainLead))
}

// settled answers "" once every node of names (all when none) runs in the
// role it holds (want opened as the writer, every other one as a
// follower), the only one whose Writer() is true is want, and each one's
// state is at epoch naming want; else what is not so yet.
func (c *roles) settled(want string, epoch uint64, names ...string) string {
	if len(names) == 0 {
		names = c.names
	}
	wn := c.node(want)
	if wn == nil {
		return want + " is down"
	}
	wantID := wn.node.Self().NodeID
	var writers []string
	for _, name := range names {
		n := c.node(name)
		if n == nil {
			return name + " is down"
		}
		if n.node.Writer() {
			writers = append(writers, name)
		}
		if n.node.Follower() != (name != want) {
			return name + " still runs in its former role"
		}
		st, err := n.node.State()
		if err != nil {
			return name + "'s state: " + err.Error()
		}
		if st.Epoch != epoch || st.Writer != wantID {
			return fmt.Sprintf("%s holds epoch %d naming %s, want %d naming %s", name, st.Epoch, st.Writer, epoch, want)
		}
	}
	if !slices.Equal(writers, []string{want}) {
		return fmt.Sprintf("the nodes whose Writer() is true are %v, want %s alone", writers, want)
	}
	return ""
}

// writeBody is what the tests' upload name holds.
func writeBody(name string) string { return "the write " + name }

// writeLoop uploads w1.txt, w2.txt, ... into the roles' site through one
// node's Edge, one after another, as a visitor's client would, and records
// each upload the API acknowledged (200). While it is paused it uploads
// nothing.
type writeLoop struct {
	quit  chan struct{}
	ended chan struct{}
	once  sync.Once

	paused atomic.Bool
	busy   sync.Mutex // held for each upload

	mu    sync.Mutex
	acked []string
}

// writeEvery is the loop's pause between two uploads: a steady stream that
// the followers keep up with. A site that changes faster than a follower
// copies it stays pending there, so that follower is neither promotable
// nor, after ServingLag, in rotation, as it should be.
const writeEvery = 200 * time.Millisecond

// writes starts a writeLoop through the node name; it ends at cleanup at
// the latest.
func (c *roles) writes(t *testing.T, name string) *writeLoop {
	t.Helper()
	l := &writeLoop{quit: make(chan struct{}), ended: make(chan struct{})}
	go func() {
		defer close(l.ended)
		for i := 1; ; i++ {
			select {
			case <-l.quit:
				return
			case <-time.After(writeEvery):
			}
			l.busy.Lock()
			n := c.node(name)
			if n == nil || l.paused.Load() {
				l.busy.Unlock()
				continue
			}
			file := fmt.Sprintf("w%d.txt", i)
			if uploadVia(n, c.site.EditID, c.pw, file, writeBody(file)) == http.StatusOK {
				l.mu.Lock()
				l.acked = append(l.acked, file)
				l.mu.Unlock()
			}
			l.busy.Unlock()
		}
	}()
	t.Cleanup(func() {
		l.once.Do(func() { close(l.quit) })
		<-l.ended
	})
	return l
}

// pause stops the loop's uploads once the one in flight has its answer;
// resume lets them go on.
func (l *writeLoop) pause() {
	l.paused.Store(true)
	l.busy.Lock()
	l.busy.Unlock()
}

func (l *writeLoop) resume() { l.paused.Store(false) }

// count is how many uploads were acknowledged so far.
func (l *writeLoop) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.acked)
}

// waitMore waits until n more uploads were acknowledged.
func (l *writeLoop) waitMore(t *testing.T, n int) {
	t.Helper()
	want := l.count() + n
	waitFor(t, time.Minute, fmt.Sprintf("%d acknowledged uploads", want), func() bool { return l.count() >= want })
}

// stop ends the loop once its upload in flight has its answer, and answers
// every upload acknowledged.
func (l *writeLoop) stop(t *testing.T) []string {
	t.Helper()
	l.once.Do(func() { close(l.quit) })
	select {
	case <-l.ended:
	case <-time.After(2 * visitBound):
		t.Fatal("the write loop did not end")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.acked)
}

// requireWrites fails unless n's copy of the roles' site holds every upload
// in names, each with its body.
func (c *roles) requireWrites(t *testing.T, n *testNode, names []string) {
	t.Helper()
	if len(names) == 0 {
		t.Fatal("no upload was acknowledged")
	}
	for _, name := range names {
		if got, ok := siteFile(n.dir, c.site.ViewID, name); !ok || got != writeBody(name) {
			t.Errorf("the acknowledged upload %s is not on %s (%q, %v)", name, n.node.Self().Name, got, ok)
		}
	}
}

// sampleWatch runs a check when it starts, every 50 ms, and once more when
// it stops, and records each answer that was not "" with the time of its
// sample. The first and the last sample make a watch that a cluster
// outruns, settling within one tick, still judge both ends.
type sampleWatch struct {
	quit  chan struct{}
	ended chan struct{}
	once  sync.Once

	mu      sync.Mutex
	samples int
	out     []string
}

func watchSamples(t *testing.T, check func() string) *sampleWatch {
	t.Helper()
	r := &sampleWatch{quit: make(chan struct{}), ended: make(chan struct{})}
	sample := func() {
		why := check()
		r.mu.Lock()
		r.samples++
		if why != "" {
			r.out = append(r.out, time.Now().Format("15:04:05.000")+" "+why)
		}
		r.mu.Unlock()
	}
	sample()
	go func() {
		defer close(r.ended)
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-r.quit:
				sample()
				return
			case <-tick.C:
			}
			sample()
		}
	}()
	t.Cleanup(func() {
		r.once.Do(func() { close(r.quit) })
		<-r.ended
	})
	return r
}

// stop ends the watch and answers its samples and those that answered.
func (r *sampleWatch) stop() (samples int, out []string) {
	r.once.Do(func() { close(r.quit) })
	<-r.ended
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.samples, slices.Clone(r.out)
}

// watchRotation samples whether name is in rotation.
func (c *roles) watchRotation(t *testing.T, name string) *sampleWatch {
	t.Helper()
	return watchSamples(t, func() string {
		if n := c.node(name); n != nil && n.node.InRotation() {
			return ""
		}
		return name + " out of rotation"
	})
}

// watchWriters samples which running nodes take writes (Writer), and
// records each sample in which more than one did.
func (c *roles) watchWriters(t *testing.T) *sampleWatch {
	t.Helper()
	return watchSamples(t, func() string {
		var writers []string
		for _, name := range c.names {
			if n := c.node(name); n != nil && n.node.Writer() {
				writers = append(writers, name)
			}
		}
		if len(writers) > 1 {
			return "writers " + strings.Join(writers, " and ")
		}
		return ""
	})
}

// firstOf answers at most the first five of out, for a failure message.
func firstOf(out []string) []string {
	return out[:min(len(out), 5)]
}

// journalHead makes every mark of w's journal durable and answers its head.
func journalHead(t *testing.T, w *testNode) journal.Position {
	t.Helper()
	j := w.node.Journal()
	if err := j.Flush(); err != nil {
		t.Fatal(err)
	}
	head, err := j.Head()
	if err != nil {
		t.Fatal(err)
	}
	return head
}

// askDigests asks the writer for its unit digests at min, as a follower's
// reconciliation does, through the follower f: the writer walks its tree
// once and keeps the walk.
func askDigests(t *testing.T, f *testNode, min journal.Position) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), handoverBound)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, repl.DigestsPath+"?min="+min.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := writerCaller{f.node}.DoWriter(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the digests at %v = %d", min, resp.StatusCode)
	}
}

// partitionShift is how far a partitioned node's clock goes back: before
// every node certificate's validity, which begins pki.Backdate before it
// was issued, so that no TLS handshake to or from the node succeeds.
const partitionShift = 2 * pki.Backdate

// partition cuts name off the others, both ways: its proxy refuses every
// connection to its listener, its clock goes back by partitionShift so that
// its own client's handshakes fail, and every connection the others' proxies
// hold, its own client's among them, is cut.
func (c *roles) partition(name string) {
	k := c.kitOf(name)
	k.clk.off.Add(-int64(partitionShift))
	k.proxy.refuse("partition", true)
	for _, other := range c.names {
		if other != name {
			c.kitOf(other).proxy.drop()
		}
	}
}

// heal ends partition.
func (c *roles) heal(name string) {
	k := c.kitOf(name)
	k.clk.off.Add(int64(partitionShift))
	k.proxy.refuse("partition", false)
}

// pastContact moves name's clock on when its last contact with the writer,
// by any of the ways a promotion counts, is not more than d ago, and reports
// whether it moved. An answer the writer gave before it was gone is a
// contact when the node takes it, by the clock of that moment, so a wait
// calls this in every round.
func (c *roles) pastContact(name string, d time.Duration) bool {
	clk, n := c.kitOf(name).clk, c.node(name).node
	last := n.Currency().LastContact
	for _, p := range n.Reports() {
		if p.NodeID != n.cur.Load().Writer {
			continue
		}
		for _, at := range []time.Time{p.LastReached, p.LastPolledUs} {
			if at.After(last) {
				last = at
			}
		}
	}
	if clk.Now().Sub(last) > d {
		return false
	}
	clk.off.Add(int64(d + time.Second))
	return true
}

// promote runs `sitebin cluster promote --accept-loss` on name, whose writer
// is gone: its clock moves past PromotableContact, its server writes
// peers.json again, the plan passes, and the promotion is written. It
// answers the plan. As the command, run that much later, would find it,
// the applied position on disk is the one the node holds in memory (the
// follower writes it down within a second of an apply).
func (c *roles) promote(t *testing.T, name string) PromotePlan {
	t.Helper()
	n, k := c.node(name), c.kitOf(name)
	waitFor(t, time.Minute, name+"'s applied position on disk", func() bool {
		pos, ok, err := readAppliedPosition(n.dir)
		return err == nil && ok && pos == n.node.Replica().Progress().Applied
	})
	moved := k.clk.Now()
	waitFor(t, time.Minute, name+"'s peers.json written after its clock moved", func() bool {
		if c.pastContact(name, PromotableContact) {
			moved = k.clk.Now()
		}
		p, err := LoadPeers(n.dir)
		return err == nil && !p.UpdatedAt.Before(moved)
	})
	plan, err := planPromote(n.dir, CommandDeps{selfVersion: "1.2.3"}, k.clk.Now())
	if err != nil {
		t.Fatalf("the promotion's plan on %s: %v", name, err)
	}
	if _, err := NewStateStore(n.dir).Promote(n.node.Self().NodeID, PromoteOptions{From: plan.Applied, Kind: KindPromote, Checked: plan.checked}); err != nil {
		t.Fatal(err)
	}
	return plan
}

// A planned switchover loses no acknowledged write, and F, which follows
// on from W's last record into T's epoch, never leaves the rotation.
// Before the freeze, W's tree takes a change its journal never marks,
// after a follower asked W's digests at the journal's head: the freeze
// walks the tree again, so T's last reconciliation finds the change.
func TestPlannedSwitchoverLosesNothing(t *testing.T) {
	t.Parallel()
	c := bootRoles(t, 2)
	w, tn, f := c.node("node-w"), c.node("node-f1"), c.node("node-f2")
	e := c.epoch
	watch := c.watchRotation(t, "node-f2")
	loop := c.writes(t, "node-f2")
	loop.waitMore(t, 3)
	writeHold(t, w.dir, "paused")
	s, ch := c.switchTo(t, "node-f1", loop)
	s.held(t, ch, "paused")
	// The switch holds every new write from here on. Once the writes
	// admitted before it are done, the journal's head N is the last mark.
	waitFor(t, handoverBound, "the writes W admitted done", func() bool {
		w.node.sw.mu.Lock()
		defer w.node.sw.mu.Unlock()
		return w.node.sw.admitted == 0
	})
	head := journalHead(t, w)
	// Both followers applied every record up to N first, so that neither
	// fetches the site again from W's tree for a record: only a fresh walk
	// shows the change to T.
	waitApplied(t, w, tn)
	waitApplied(t, w, f)
	askDigests(t, f, head)
	unmarked := filepath.Join(w.dir, "sites", c.site.ViewID, "files", "unmarked.txt")
	if err := os.WriteFile(unmarked, []byte("never marked"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeHold(t, w.dir, "")
	s.clk.off.Add(int64(drainLead))
	st := s.done(t, ch)
	if st.Epoch != e || st.Seq != head.Seq {
		t.Fatalf("W froze at (%d, %d), not at the head %v the digests were asked at", st.Epoch, st.Seq, head)
	}
	c.settle(t, time.Minute, func() string { return c.settled("node-f1", e+1) })
	tn = c.node("node-f1")
	if got, ok := siteFile(tn.dir, c.site.ViewID, "unmarked.txt"); !ok || got != "never marked" {
		t.Errorf("the change W's journal never marked is not on T (%q, %v)", got, ok)
	}
	loop.waitMore(t, 3) // through F to T now
	acked := loop.stop(t)
	c.requireWrites(t, tn, acked)

	tst := mustState(t, tn)
	last := tst.History[len(tst.History)-1]
	if last.Epoch != e+1 || last.Kind != KindSwitchover || last.FromEpoch != e || last.FromSeq != head.Seq {
		t.Errorf("T's history ends with %+v, want epoch %d a switchover from (%d, %d)", last, e+1, e, head.Seq)
	}
	// W follows T with nothing set aside, its container site included: the
	// switchover paused the projects before the freeze, and T caught up on
	// all of it.
	w = c.node("node-w")
	if n := c.bootCount("node-w"); n != 2 {
		t.Errorf("W booted %d times, want twice", n)
	}
	if list, _, err := listSetAside(w.dir, quietLogger()); err != nil || len(list) != 0 {
		t.Errorf("W set aside %+v (%v), want nothing", list, err)
	}
	waitSynced(t, tn, f, 2*time.Minute)
	waitSynced(t, tn, w, 2*time.Minute)
	if samples, out := watch.stop(); len(out) > 0 || samples < minSamples {
		t.Errorf("F left the rotation in %d of %d samples: %v", len(out), samples, firstOf(out))
	}
	wid := w.node.Self().NodeID
	if got := c.kitOf("node-w").mail.kind(wid + ":setaside:"); len(got) != 0 {
		t.Errorf("W mailed %d set-aside(s), want none: %+v", len(got), got)
	}
}

// `serve off` for F on W, and at once a switch: T's epoch E + 1 is
// committed from the state W froze, which holds F's switch off, so F serves
// nothing in it.
func TestServingSwitchSurvivesASwitchover(t *testing.T) {
	t.Parallel()
	c := bootRoles(t, 2)
	w, f := c.node("node-w"), c.node("node-f2")
	if err := cliServe(w.dir, io.Discard, []string{"off", "node-f2"}); err != nil {
		t.Fatal(err)
	}
	s, ch := c.switchTo(t, "node-f1", nil)
	skipDrain(t, s)
	s.done(t, ch)
	c.settle(t, time.Minute, func() string { return c.settled("node-f1", c.epoch+1) })
	fid := f.node.Self().NodeID
	for _, name := range c.names {
		st := mustState(t, c.node(name))
		if e, ok := st.Node(fid); !ok || e.Serving {
			t.Errorf("%s's state of epoch %d lists F serving (%+v, %v)", name, st.Epoch, e, ok)
		}
	}
	waitFor(t, time.Minute, "F out of rotation", func() bool { return !f.node.InRotation() })
	rec := visit(t, f, "GET", viewHost(f, c.site.ViewID), "/", "", nil)
	isGate503(t, "F's answer for a site", rec.Code, rec.Header())
}

// A switchover between W and T alone completes, and both nodes are back,
// each in its new role, within 30 s.
func TestTwoNodeSwitchoverNeedsNoThirdNode(t *testing.T) {
	t.Parallel()
	c := bootRoles(t, 1)
	s, ch := c.switchTo(t, "node-f1", nil)
	skipDrain(t, s)
	s.done(t, ch)
	c.settle(t, 30*time.Second, func() string { return c.settled("node-f1", c.epoch+1) })
	for _, name := range c.names {
		if n := c.bootCount(name); n != 2 {
			t.Errorf("%s booted %d times, want twice", name, n)
		}
	}
}

// A node crashed while it holds at a step of a switchover, the cluster
// settles within 60 s: exactly one writer, every member at its epoch, every
// write acknowledged before the crash on that writer, and the container
// projects run on that writer alone. At no sample every 50 ms from the
// crash until it settled did more than one node take writes. Before T's
// commit W stays the writer; once T committed, T is. W, when it lives,
// ends aborted before T's commit and done after.
func TestSwitchoverKillPoints(t *testing.T) {
	t.Parallel()
	rows := []struct {
		name  string
		crash string // the node crashed
		holds string // the node holding at step
		step  string
		// commits: T committed before the crash, so T is the writer of
		// E + 1 once the cluster settled.
		commits bool
	}{
		{"W at paused", "node-w", "node-w", "paused", false},
		{"W at frozen", "node-w", "node-w", "frozen", false},
		{"W at prepared", "node-w", "node-w", "prepared", false},
		{"W at confirmed", "node-w", "node-w", "confirmed", true},
		{"T at catching-up", "node-f1", "node-f1", "catching-up", false},
		{"T at committed", "node-f1", "node-f1", "committed", true},
		// W crashed after its confirm reached T, before its Offer: its
		// start asks T, which decides.
		{"W while T holds at committed", "node-w", "node-f1", "committed", true},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			c := bootRoles(t, 2)
			e := c.epoch
			loop := c.writes(t, "node-f2")
			loop.waitMore(t, 2)
			holder := c.node(row.holds)
			writeHold(t, holder.dir, row.step)
			s, ch := c.switchTo(t, "node-f1", loop)
			skipDrain(t, s)
			if row.holds == "node-w" {
				s.held(t, ch, row.step)
			} else {
				waitHeld(t, holder, row.step)
			}
			if row.crash != row.holds {
				var mk handoverMarker
				if ok, err := readMarker(s.w.dir, HandoverFile, &mk); !ok || err != nil || mk.Step != "confirming" {
					t.Fatalf("W's switchover record %+v (%v, %v), want confirming", mk, ok, err)
				}
			}
			before := c.bootCount(row.crash)
			writers := c.watchWriters(t)
			c.crash(t, row.crash)
			acked := loop.stop(t)
			writeHold(t, holder.dir, "")
			writer, epoch := "node-w", e
			if row.commits {
				writer, epoch = "node-f1", e+1
			}
			c.settle(t, time.Minute, func() string { return c.settled(writer, epoch) })
			if samples, out := writers.stop(); len(out) > 0 || samples == 0 {
				t.Errorf("more than one node took writes in %d of %d samples: %v", len(out), samples, firstOf(out))
			}
			if n := c.bootCount(row.crash); n <= before {
				t.Errorf("%s did not boot again after its crash", row.crash)
			}
			c.requireWrites(t, c.node(writer), acked)
			if got := c.projects.overlaps(); len(got) > 0 {
				t.Errorf("the projects ran on two nodes: %v", got)
			}
			if got := c.projects.runningOn(); !slices.Equal(got, []string{writer}) {
				t.Errorf("the projects run on %v, want %s alone", got, writer)
			}
			if row.crash == "node-w" {
				return
			}
			out := s.outcome(t, ch)
			want, wantErr := "aborted", ErrSwitchAborted
			if row.commits {
				want, wantErr = "done", nil
			}
			if out.st.Outcome != want || !errors.Is(out.err, wantErr) {
				t.Errorf("W's switch ended %q (%v), want %s", out.st.Outcome, out.err, want)
			}
		})
	}
}

// quietWriter makes W poll once at its start, then once an hour: during a
// switchover it learns a newer state only from what it is answered.
func quietWriter(r *rig) {
	prev := r.writerOpts
	r.writerOpts = func(o *Options) {
		if prev != nil {
			prev(o)
		}
		o.PollEvery = time.Hour
	}
}

// T commits E + 1, but its answer to W's confirm is lost, and T moves on
// to E + 2 (it starts again from a restore) before W's confirm reaches it
// again. W, cut off from every poll but its own (hourly) meanwhile, never
// thaws on T's answer: T answers with its state, W adopts it, ends the
// switchover without a thaw, and starts again as a follower of E + 2.
func TestResentConfirmToATargetThatMovedOn(t *testing.T) {
	t.Parallel()
	c := bootRoles(t, 1, quietWriter)
	w, e := c.node("node-w"), c.epoch
	wk, tk := c.kitOf("node-w"), c.kitOf("node-f1")
	writeHold(t, wk.dir, "prepared")
	writeHold(t, tk.dir, "committed")
	s, ch := c.switchTo(t, "node-f1", nil)
	skipDrain(t, s)
	// No connection reaches W from before T commits: a poll of T's that
	// carries E + 1 would make W ask T at once. So W hears of T's epochs
	// only through its confirm.
	s.held(t, ch, "prepared")
	wk.proxy.refuse("quiet", true)
	writeHold(t, wk.dir, "")
	waitHeld(t, c.node("node-f1"), "committed")
	// T committed E + 1. Its answer is lost: every connection to T is cut,
	// and none reaches it until it moved on.
	tk.proxy.refuse("lost", true)
	if err := store.WriteClusterRestored(tk.dir, time.Now()); err != nil {
		t.Fatal(err)
	}
	before := c.bootCount("node-f1")
	writeHold(t, tk.dir, "")
	tn := c.up(t, "node-f1", before, time.Minute)
	if st := mustState(t, tn); st.Epoch != e+2 || st.Writer != tn.node.Self().NodeID {
		t.Fatalf("T started again at epoch %d naming %s, want the writer of %d", st.Epoch, st.Writer, e+2)
	}
	if !w.node.writerNow() {
		t.Fatal("W learned T's epoch before its confirm reached T")
	}
	tk.proxy.refuse("lost", false)
	out := s.outcome(t, ch)
	if !errors.Is(out.err, ErrSwitchAborted) || !strings.Contains(out.st.Message, fmt.Sprintf("its state of epoch %d", e+2)) {
		t.Fatalf("the switch = %+v, %v, want aborted on T's state of epoch %d", out.st, out.err, e+2)
	}
	if got := w.hooks.list(); !slices.Equal(got, []string{"Pause", "Freeze"}) {
		t.Errorf("W's hooks %v, want Pause, Freeze: nothing thawed or unpaused", got)
	}
	wk.proxy.refuse("quiet", false)
	c.settle(t, time.Minute, func() string { return c.settled("node-f1", e+2) })
	if n := c.bootCount("node-w"); n != 2 {
		t.Errorf("W booted %d times, want twice", n)
	}
}

// A target that adopted a third node's promotion while W held its
// prepared handover answers W's confirm with that state. W, cut off from
// every poll but its own (hourly), never thaws on it: it adopts the
// promotion, ends the switchover without a thaw, and starts again as a
// follower of the promoted node.
func TestConfirmToATargetThatFollowsAPromotion(t *testing.T) {
	t.Parallel()
	c := bootRoles(t, 2, quietWriter)
	w, e := c.node("node-w"), c.epoch
	wk := c.kitOf("node-w")
	writeHold(t, wk.dir, "prepared")
	s, ch := c.switchTo(t, "node-f1", nil)
	skipDrain(t, s)
	s.held(t, ch, "prepared")
	wk.proxy.refuse("quiet", true)
	c.promote(t, "node-f2")
	f, err := LoadIdentity(c.kitOf("node-f2").dir)
	if err != nil {
		t.Fatal(err)
	}
	tn := c.node("node-f1")
	waitFor(t, time.Minute, "T following node-f2's promotion", func() bool {
		st, err := NewStateStore(tn.dir).Current()
		return err == nil && st.Epoch == e+1 && st.Writer == f.NodeID
	})
	if !w.node.writerNow() {
		t.Fatal("W learned node-f2's promotion before its confirm")
	}
	writeHold(t, wk.dir, "")
	out := s.outcome(t, ch)
	if !errors.Is(out.err, ErrSwitchAborted) || !strings.Contains(out.st.Message, fmt.Sprintf("its state of epoch %d, naming node-f2", e+1)) {
		t.Fatalf("the switch = %+v, %v, want aborted on T's state of epoch %d naming node-f2", out.st, out.err, e+1)
	}
	if got := w.hooks.list(); !slices.Equal(got, []string{"Pause", "Freeze"}) {
		t.Errorf("W's hooks %v, want Pause, Freeze: nothing thawed or unpaused", got)
	}
	wk.proxy.refuse("quiet", false)
	c.settle(t, time.Minute, func() string { return c.settled("node-f2", e+1) })
}

// With W stopped, T's promotion passes once its clock is past
// PromotableContact; T starts again as the writer, F adopts its epoch,
// resets, reconciles and is back in rotation, and F's forwards reach T.
func TestEmergencyPromotion(t *testing.T) {
	t.Parallel()
	c := bootRoles(t, 2)
	f := c.node("node-f2")
	gen := f.node.Replica().Resets()
	c.stop(t, "node-w")
	plan := c.promote(t, "node-f1")
	if plan.Applied.Epoch != c.epoch {
		t.Errorf("T's plan takes over at %v", plan.Applied)
	}
	live := []string{"node-f1", "node-f2"}
	c.settle(t, time.Minute, func() string { return c.settled("node-f1", c.epoch+1, live...) })
	tn := c.node("node-f1")
	if c.bootCount("node-f1") != 2 {
		t.Errorf("T booted %d times, want twice", c.bootCount("node-f1"))
	}
	st := mustState(t, tn)
	if last := st.History[len(st.History)-1]; last.Kind != KindPromote || last.FromEpoch != plan.Applied.Epoch || last.FromSeq != plan.Applied.Seq {
		t.Errorf("T's history ends with %+v, want a promotion from %v", last, plan.Applied)
	}
	c.settle(t, time.Minute, func() string {
		p := f.node.Replica().Progress()
		if p.Applied.Epoch != c.epoch+1 || !p.Reconciled || !f.node.InRotation() {
			return fmt.Sprintf("F applied %v (reconciled %v, in rotation %v)", p.Applied, p.Reconciled, f.node.InRotation())
		}
		return ""
	})
	if got := f.node.Replica().Resets(); got != gen+1 {
		t.Errorf("F reset %d times, want once", got-gen)
	}
	if code := uploadVia(f, c.site.EditID, c.pw, "after.txt", writeBody("after.txt")); code != http.StatusOK {
		t.Fatalf("an upload through F = %d", code)
	}
	c.requireWrites(t, tn, []string{"after.txt"})
}

// A writer cut off from the others takes two writes; T is promoted, and
// once the partition ends W adopts T's epoch, ends, starts again as a
// follower and sets aside exactly the two sites it wrote, besides its
// container site, which a writer replaced by a promotion sets aside. The
// cluster serves T's versions, W reports the set-aside and mails it once,
// and F mailed once that it had no answer from W for mailWriterContact.
func TestReturningWriterSetsAside(t *testing.T) {
	t.Parallel()
	c := bootRoles(t, 2)
	w, f := c.node("node-w"), c.node("node-f2")
	e := c.epoch
	other, otherPW := newSite(t, c.root.Store, "<p>other</p>")
	for _, name := range []string{"node-f1", "node-f2"} {
		waitApplied(t, w, c.node(name))
	}
	c.partition("node-w")
	for _, s := range []struct{ edit, pw string }{{c.site.EditID, c.pw}, {other.EditID, otherPW}} {
		if code := uploadVia(w, s.edit, s.pw, "cut-off.txt", "only on W"); code != http.StatusOK {
			t.Fatalf("an upload on the cut-off W = %d", code)
		}
	}
	fk, contact := c.kitOf("node-f2"), f.node.Self().NodeID+":writer-contact"
	waitFor(t, handoverBound, "F's mail that W does not answer", func() bool {
		c.pastContact("node-f2", mailWriterContact)
		return len(fk.mail.keyed(contact)) > 0
	})
	c.promote(t, "node-f1")
	live := []string{"node-f1", "node-f2"}
	c.settle(t, time.Minute, func() string { return c.settled("node-f1", e+1, live...) })
	c.heal("node-w")
	c.settle(t, time.Minute, func() string { return c.settled("node-f1", e+1) })
	w, tn := c.node("node-w"), c.node("node-f1")
	if c.bootCount("node-w") != 2 || !w.node.Follower() {
		t.Fatalf("W did not start again as a follower (%d boots)", c.bootCount("node-w"))
	}

	list, _, err := listSetAside(w.dir, quietLogger())
	if err != nil || len(list) != 1 {
		t.Fatalf("W's set-asides %+v (%v), want one", list, err)
	}
	sites := map[string]bool{}
	for _, name := range list[0].Units {
		u, err := units.Parse(name)
		if err != nil || u.Kind != units.Site && u.Kind != units.SiteStats && u.Kind != units.SiteGit {
			t.Errorf("W set aside %q, which is no site's (%v)", name, err)
			continue
		}
		sites[u.Key] = true
	}
	app := c.root.Sites["container"].ViewID
	if want := map[string]bool{c.site.ViewID: true, other.ViewID: true, app: true}; !maps.Equal(sites, want) || list[0].Epoch != e ||
		!slices.Equal(list[0].Why, []string{whyJournal, whyContainers}) {
		t.Errorf("W set aside the sites %v of epoch %d for %v, want %v of epoch %d for its journal and containers",
			sites, list[0].Epoch, list[0].Why, want, e)
	}
	waitSynced(t, tn, w, 2*time.Minute)
	waitSynced(t, tn, f, 2*time.Minute)
	for _, name := range c.names {
		n := c.node(name)
		for _, id := range []string{c.site.ViewID, other.ViewID} {
			if _, ok := siteFile(n.dir, id, "cut-off.txt"); ok {
				t.Errorf("%s serves the cut-off W's write to %s", name, id)
			}
			if got, ok := siteFile(n.dir, id, "index.html"); !ok || !strings.HasPrefix(got, "<p>") {
				t.Errorf("%s lost the index of %s (%q, %v)", name, id, got, ok)
			}
		}
	}
	wid := w.node.Self().NodeID
	waitFor(t, time.Minute, "W's report of its set-aside on T", func() bool {
		p, ok := heardOf(tn.node, wid)
		return ok && len(p.SetAside) == 1 && p.SetAside[0].Epoch == e && p.SetAside[0].Units == len(list[0].Units)
	})
	if got := c.kitOf("node-w").mail.kind(wid + ":setaside:"); len(got) != 1 {
		t.Errorf("W mailed %d set-aside(s), want one: %+v", len(got), got)
	}
	if got := fk.mail.keyed(contact); len(got) != 1 {
		t.Errorf("F mailed its lost contact with W %d times, want once", len(got))
	}
}

// A writer that starts again and reaches no other member waits in its
// start check: RoleOf says pending, and after pendingContainersAfter its
// projects stop. The operator's resume makes it the writer, and its
// projects run again.
func TestReturningWriterReachesNobody(t *testing.T) {
	t.Parallel()
	c := bootRoles(t, 2)
	c.stop(t, "node-f1")
	c.stop(t, "node-f2")
	before := c.bootCount("node-w")
	c.restart(t, "node-w")
	wk := c.kitOf("node-w")
	waitFor(t, handoverBound, "W pending", func() bool {
		ok, _ := fileExists(abs(wk.dir, PendingFile))
		return ok
	})
	if role, err := RoleOf(wk.dir); err != nil || role != "pending" {
		t.Fatalf("RoleOf = %q, %v, want pending", role, err)
	}
	wk.clk.off.Add(int64(pendingContainersAfter + time.Second))
	waitFor(t, handoverBound, "W's projects stopped while it waits", func() bool { return len(c.projects.runningOn()) == 0 })
	if c.node("node-w") != nil {
		t.Fatal("W started while it should wait")
	}
	if err := writeMarker(wk.dir, ResumeFile, nil); err != nil {
		t.Fatal(err)
	}
	w := c.up(t, "node-w", before, handoverBound)
	if !w.node.Writer() {
		t.Fatal("W did not start as the writer")
	}
	if role, err := RoleOf(w.dir); err != nil || role != "writer" {
		t.Errorf("RoleOf = %q, %v, want writer", role, err)
	}
	for _, name := range []string{PendingFile, ResumeFile, StartContainersFile} {
		if ok, _ := fileExists(abs(w.dir, name)); ok {
			t.Errorf("%s is left", name)
		}
	}
	if got := c.projects.runningOn(); !slices.Equal(got, []string{"node-w"}) {
		t.Errorf("the projects run on %v, want node-w", got)
	}
}

// A writer started again from a restore takes the epoch E + 1 of kind
// restore, and every follower resets once into it and ends equal to it.
func TestRestoreBumpsTheEpochAndFollowersReset(t *testing.T) {
	t.Parallel()
	c := bootRoles(t, 2)
	e := c.epoch
	gens := map[string]uint64{}
	for _, name := range c.names[1:] {
		gens[name] = c.node(name).node.Replica().Resets()
	}
	c.stop(t, "node-w")
	if err := store.WriteClusterRestored(c.kitOf("node-w").dir, time.Now()); err != nil {
		t.Fatal(err)
	}
	c.start(t, "node-w")
	c.settle(t, 2*time.Minute, func() string { return c.settled("node-w", e+1) })
	w := c.node("node-w")
	st := mustState(t, w)
	if last := st.History[len(st.History)-1]; last.Kind != KindRestore || last.Epoch != e+1 {
		t.Errorf("W's history ends with %+v, want a restore of epoch %d", last, e+1)
	}
	boot := w.node.Journal().Boot()
	for _, name := range c.names[1:] {
		f := c.node(name)
		c.settle(t, 2*time.Minute, func() string {
			p := f.node.Replica().Progress()
			if p.WriterBoot != boot || p.Applied.Epoch != e+1 || !p.Reconciled {
				return fmt.Sprintf("%s applied %v (reconciled %v)", name, p.Applied, p.Reconciled)
			}
			return ""
		})
		if got := f.node.Replica().Resets(); got != gens[name]+1 {
			t.Errorf("%s reset %d times, want once", name, got-gens[name])
		}
		waitSynced(t, w, f, 2*time.Minute)
	}
}
