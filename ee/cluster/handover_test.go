//go:build ee

package cluster

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/forward"
	"github.com/ittrail/sitebin.io/ee/cluster/internal/featured"
	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/store"
)

// The writer's side of a switchover: a writer W and its
// follower T (and, where a test needs one, another follower F) in one
// process (bootCluster), W's switch driven through Switch, StartSwitch or
// the request file, T answering through its own routes. W's clock
// is an offsetClock, so a test moves it past a bound instead of waiting;
// every wait of W's also ends by the process's clock.

// hookLog records the handover hooks W ran, in order, with the time each
// ran. Freeze and Thaw turn W's store's follower mode on and off, as the
// provider's do.
type hookLog struct {
	st *store.Store

	mu       sync.Mutex
	calls    []string
	at       map[string]time.Time
	pauseErr error
	// inFreeze, when set, runs as Freeze begins.
	inFreeze func()
}

func (h *hookLog) add(name string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, name)
	if h.at == nil {
		h.at = map[string]time.Time{}
	}
	h.at[name] = time.Now()
}

func (h *hookLog) hooks() HandoverHooks {
	return HandoverHooks{
		Pause: func(context.Context) error {
			h.add("Pause")
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.pauseErr
		},
		Freeze: func() {
			h.mu.Lock()
			f := h.inFreeze
			h.mu.Unlock()
			if f != nil {
				f()
			}
			h.add("Freeze")
			h.st.SetFollower(true)
		},
		Thaw: func() {
			h.add("Thaw")
			h.st.SetFollower(false)
		},
		Unpause: func() { h.add("Unpause") },
	}
}

// list is the hooks that ran, in order.
func (h *hookLog) list() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.calls)
}

// ranAt is when the hook name ran; ok is false when it did not.
func (h *hookLog) ranAt(name string) (time.Time, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	at, ok := h.at[name]
	return at, ok
}

// switchOpts tune bootSwitch.
type switchOpts struct {
	followers int  // besides T
	quiet     bool // W and every follower poll once at their start, then once an hour
	noForward bool // T never takes forwards, so it never answers ready, nor once it started again
	noHooks   bool // W's hooks are never set, as before the provider's Init wired them
	// follower edits every follower's Options last; writer W's.
	follower func(*Options)
	writer   func(*Options)
}

// switchSetup is a cluster ready for a switch from W to T.
type switchSetup struct {
	w, tn *testNode
	fs    []*testNode // every follower, T first
	root  *featured.Root
	clk   *offsetClock
	hooks *hookLog
}

// bootSwitch boots W and T (and so.followers more), all at release 1.2.3,
// W with the test hold on and its clock an offsetClock, waits until every
// follower holds what W holds, lets each take forwards (T only unless
// noForward), sets W's hooks, and waits until W holds a fresh, promotable
// report of every follower. Once a commit ends T's run, T starts again as
// the writer (targetBack).
func bootSwitch(t *testing.T, so switchOpts) *switchSetup {
	t.Helper()
	clk := &offsetClock{}
	w, fs, root := bootCluster(t, 1+so.followers, func(r *rig) {
		r.version = "1.2.3"
		r.writerOpts = func(o *Options) {
			o.Now, o.testHold = clk.Now, true
			if so.quiet {
				o.PollEvery = time.Hour
			}
			if so.writer != nil {
				so.writer(o)
			}
		}
		r.followerOpts = func(o *Options) {
			if so.quiet {
				o.PollEvery = time.Hour
			}
			if so.follower != nil {
				so.follower(o)
			}
		}
	})
	s := &switchSetup{w: w, tn: fs[0], fs: fs, root: root, clk: clk, hooks: &hookLog{st: root.Store}}
	for i, f := range fs {
		waitSynced(t, w, f, 2*time.Minute)
		if i > 0 || !so.noForward {
			f.node.AttachForward()
		}
	}
	if !so.noHooks {
		w.node.SetHandoverHooks(s.hooks.hooks())
	}
	waitReported(t, w, fs...)
	s.targetBack(t, !so.noForward)
	return s
}

// targetBack starts T again in its folder once its first run ended in its
// role change after a commit, as its restart policy would: the writer of
// the new epoch, its Edge ready and, with forward, its forward attached.
// That is the process W's ready step waits for: T's first run, a follower
// whose state names it the writer, never answers ready. The first node is
// stopped, and its end stays for requireEnded. A first run that ends any
// other way starts nothing; the test's end stops the second run. The
// second run logs into T's log, and it has no Caddy behind its intake: its
// dial refuses (noCaddy), so a write passed on to it is answered 502
// CADDY_UNREACHABLE and never reaches a local Caddy's intake port.
func (s *switchSetup) targetBack(t *testing.T, forward bool) {
	t.Helper()
	first := s.tn
	health := freeAddr(t)
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	t.Cleanup(func() { cancel(); <-ended })
	go func() {
		defer close(ended)
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for !roleChanged(first.node) {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
		first.stop()
		bctx, bcancel := context.WithCancel(ctx)
		watchdog := time.AfterFunc(bootMax, bcancel)
		spec := bootSpec{dir: first.dir, listen: first.listen, address: first.addr, health: health, logs: first.logs}
		o := first.opts
		o.caddyDial = noCaddy
		n, err := bootIn(bctx, bcancel, spec, o, watchdog)
		if err != nil {
			if ctx.Err() == nil {
				t.Errorf("T did not start again: %v", err)
			}
			return
		}
		defer n.stop()
		if n.node.Follower() {
			t.Errorf("T started again as a follower\nlog:\n%s", tail(n.logs.String()))
			return
		}
		if forward {
			n.node.AttachForward()
		}
		n.node.EdgeReady()
		<-ctx.Done()
	}()
}

// noCaddy is the intake dial of a node that runs without a Caddy: it
// refuses at once.
func noCaddy(context.Context) (net.Conn, error) {
	return nil, errors.New("this node runs without a Caddy")
}

// roleChanged reports whether n's run ended in a role change.
func roleChanged(n *Node) bool {
	n.roleMu.Lock()
	defer n.roleMu.Unlock()
	return n.roleChanged
}

// heardOf is what w last heard from the member id.
func heardOf(w *Node, id string) (PeerStatus, bool) {
	for _, p := range w.Reports() {
		if p.NodeID == id {
			return p, true
		}
	}
	return PeerStatus{}, false
}

// notPromotable is a copy of c, not promotable for reasons: a report's
// currency is shared with what Reports handed out, so an edit replaces it.
func notPromotable(c *Currency, reasons ...string) *Currency {
	cp := *c
	cp.Promotable, cp.Reasons = false, reasons
	return &cp
}

// editReport changes w's record of the member id in place.
func editReport(w *Node, id string, fn func(*PeerStatus)) {
	w.peers.mu.Lock()
	defer w.peers.mu.Unlock()
	fn(w.peers.entry(id))
}

// waitReported has each node poll w until w holds a fresh, promotable
// report of it, with its configuration, that lists no member unreachable. A
// poll carries the members the node's previous round failed to reach, so a
// follower whose first round ran before another follower listened reports
// it unreachable once more: the switch's checks would refuse on that.
func waitReported(t *testing.T, w *testNode, nodes ...*testNode) {
	t.Helper()
	for _, n := range nodes {
		id := n.node.Self().NodeID
		waitFor(t, time.Minute, n.node.Self().Name+"'s promotable report on the writer", func() bool {
			pollOnce(t, n.node)
			p, ok := heardOf(w.node, id)
			return ok && p.Currency != nil && p.Currency.Promotable && len(p.Fingerprint) > 0 && len(p.Unreachable) == 0
		})
	}
}

// switchOut is a Switch's outcome.
type switchOut struct {
	st  HandoverStatus
	err error
}

// refusalRetry is how long a test that needs its switch to run asks again
// after a refusal: under a loaded test run, W's last poll of T can time out,
// or T's last report lag behind, for a moment, and the checks refuse on what
// W last heard. The table of refusals calls Switch itself, once per row.
const refusalRetry = 30 * time.Second

// start runs W's switch to T in the background, asked again for at most
// refusalRetry while the checks refuse it; each refusal asked again is
// logged with its reason, so that an intermittent false refusal shows. The
// test's cleanup stops the wait and waits for the goroutine, which never
// logs after the test.
func (s *switchSetup) start(t *testing.T, o SwitchOptions) <-chan switchOut {
	ch := make(chan switchOut, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	exited := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-exited
	})
	go func() {
		defer close(exited)
		began := time.Now()
		for {
			st, err := s.w.node.Switch(ctx, s.tn.node.Self().Name, o)
			if errors.Is(err, ErrSwitchRefused) && time.Since(began) < refusalRetry {
				t.Logf("the switch was refused after %v; asked again: %v", time.Since(began).Round(time.Millisecond), err)
				select {
				case <-ctx.Done():
				case <-time.After(200 * time.Millisecond):
				}
				continue
			}
			ch <- switchOut{st, err}
			return
		}
	}()
	return ch
}

// startID is StartSwitch to T, asked again as start does, and logged as
// start logs; it answers the switch's id.
func (s *switchSetup) startID(t *testing.T, o SwitchOptions) string {
	t.Helper()
	began := time.Now()
	for {
		id, err := s.w.node.StartSwitch(s.tn.node.Self().Name, o)
		if err == nil {
			return id
		}
		if !errors.Is(err, ErrSwitchRefused) || time.Since(began) >= refusalRetry {
			t.Fatalf("StartSwitch: %v", err)
		}
		t.Logf("the switch was refused after %v; asked again: %v", time.Since(began).Round(time.Millisecond), err)
		time.Sleep(200 * time.Millisecond)
	}
}

// outcome waits for a switch's outcome.
func (s *switchSetup) outcome(t *testing.T, ch <-chan switchOut) switchOut {
	t.Helper()
	select {
	case out := <-ch:
		return out
	case <-time.After(3 * time.Minute):
		t.Fatalf("the switch never ended; it stands at %+v\nW's log:\n%s", s.w.node.HandoverStatus(), tail(s.w.logs.String()))
	}
	return switchOut{}
}

// done waits for a switch that must end done.
func (s *switchSetup) done(t *testing.T, ch <-chan switchOut) HandoverStatus {
	t.Helper()
	out := s.outcome(t, ch)
	if out.err != nil || out.st.Outcome != "done" {
		t.Fatalf("the switch = %+v, %v\nW's log:\n%s\nT's log:\n%s", out.st, out.err, tail(s.w.logs.String()), tail(s.tn.logs.String()))
	}
	return out.st
}

// waitHeld waits until n holds at step (the test hold).
func waitHeld(t *testing.T, n *testNode, step string) {
	t.Helper()
	waitFor(t, handoverBound, n.node.Self().Name+" held at "+step, func() bool {
		return strings.Contains(n.logs.String(), "cluster: test hold at "+step)
	})
}

// held waits until W holds at step, and fails at once with the switch's
// outcome when the switch ended first (refused, say).
func (s *switchSetup) held(t *testing.T, ch <-chan switchOut, step string) {
	t.Helper()
	deadline := time.Now().Add(handoverBound)
	for !strings.Contains(s.w.logs.String(), "cluster: test hold at "+step) {
		select {
		case out := <-ch:
			t.Fatalf("the switch ended before the hold at %s: %+v, %v\nW's log:\n%s", step, out.st, out.err, tail(s.w.logs.String()))
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("W never held at %s: %+v\nW's log:\n%s", step, s.w.node.HandoverStatus(), tail(s.w.logs.String()))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// waitStep waits until n's switchover stands at step.
func waitStep(t *testing.T, n *testNode, step string) {
	t.Helper()
	deadline := time.Now().Add(handoverBound)
	for n.node.HandoverStatus().Step != step {
		if time.Now().After(deadline) {
			t.Fatalf("the switchover never stood at %s: %+v\nlog:\n%s", step, n.node.HandoverStatus(), tail(n.logs.String()))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// advanceUntil moves W's clock on by d every 100 ms until cond holds: a
// step measures its bound from its own start, which a test cannot see, so
// every move after that start passes it.
func (s *switchSetup) advanceUntil(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(handoverBound)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s never came; the switch stands at %+v", what, s.w.node.HandoverStatus())
		}
		s.clk.off.Add(int64(d))
		time.Sleep(100 * time.Millisecond)
	}
}

// advanceUntilFrozen is advanceUntil for the drain: until Freeze ran.
func (s *switchSetup) advanceUntilFrozen(t *testing.T, d time.Duration) {
	t.Helper()
	s.advanceUntil(t, d, "the freeze", func() bool {
		_, ran := s.hooks.ranAt("Freeze")
		return ran
	})
}

// hasHandoverFile reports whether dir holds HandoverFile.
func hasHandoverFile(t *testing.T, dir string) bool {
	t.Helper()
	ok, err := fileExists(abs(dir, HandoverFile))
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

// requireEnded waits for n's run to end in its role, and answers why.
func requireEnded(t *testing.T, n *testNode, d time.Duration) error {
	t.Helper()
	select {
	case err := <-n.node.Ended():
		return err
	case <-time.After(d):
		t.Fatalf("%s did not end within %s\nlog:\n%s", n.node.Self().Name, d, tail(n.logs.String()))
	}
	return nil
}

// requireRunning fails when n's run ends in its role within d.
func requireRunning(t *testing.T, n *testNode, d time.Duration) {
	t.Helper()
	select {
	case err := <-n.node.Ended():
		t.Fatalf("%s ended: %v", n.node.Self().Name, err)
	case <-time.After(d):
	}
}

// admitHere asks n's gate and requires AdmitHere; it answers done.
func admitHere(t *testing.T, n *Node) func() {
	t.Helper()
	a, done := n.AdmitWrite(context.Background())
	if a != ext.AdmitHere {
		done()
		t.Fatalf("AdmitWrite = %v, want AdmitHere", a)
	}
	return done
}

// admitAsync asks n's gate in the background.
func admitAsync(n *Node) <-chan ext.Admission {
	ch := make(chan ext.Admission, 1)
	go func() {
		a, done := n.AdmitWrite(context.Background())
		done()
		ch <- a
	}()
	return ch
}

// TestNoRotationLeft is the rule of the switch's last check.
func TestNoRotationLeft(t *testing.T) {
	t.Parallel()
	in := Currency{InRotation: true}
	out := Currency{}
	st := State{Writer: "w", Nodes: []NodeEntry{{ID: "w", Serving: true}, {ID: "t", Serving: true}, {ID: "f"}}}
	withF := func(serving bool) State {
		s := st
		s.Nodes = []NodeEntry{{ID: "w", Serving: true}, {ID: "t", Serving: true}, {ID: "f", Serving: serving}}
		return s
	}
	for _, c := range []struct {
		name    string
		st      State
		self    Currency
		reports map[string]PeerStatus
		want    bool
	}{
		{"W and T the only serving nodes", st, in, map[string]PeerStatus{"t": {Currency: &in}, "f": {Currency: &in}}, true},
		{"F serving and in rotation", withF(true), in, map[string]PeerStatus{"t": {Currency: &in}, "f": {Currency: &in}}, false},
		{"F serving but not in rotation", withF(true), in, map[string]PeerStatus{"t": {Currency: &in}, "f": {Currency: &out}}, true},
		{"F serving without a report", withF(true), in, map[string]PeerStatus{"t": {Currency: &in}}, true},
	} {
		if got := NoRotationLeft(c.st, c.self, c.reports, "w", "t"); got != c.want {
			t.Errorf("%s: NoRotationLeft = %v, want %v", c.name, got, c.want)
		}
	}
	// Without leaving, the writer is judged by self.
	if NoRotationLeft(st, in, nil) {
		t.Error("the writer in rotation by self: NoRotationLeft = true")
	}
	if !NoRotationLeft(State{Writer: "w", Nodes: []NodeEntry{{ID: "w", Serving: true}}}, out, nil) {
		t.Error("the writer out of rotation by self: NoRotationLeft = false")
	}
	// A member that still compares its copy serves now, but not through a
	// change of the writer.
	current, comparing := Currency{InRotation: true, ServingCurrent: true}, in
	for _, c := range []struct {
		name string
		f    Currency
		want bool
	}{{"F current", current, false}, {"F comparing", comparing, true}, {"F out", out, true}} {
		reports := map[string]PeerStatus{"t": {Currency: &current}, "f": {Currency: &c.f}}
		if got := NoRotationLeftBySwitch(withF(true), current, reports, "w", "t"); got != c.want {
			t.Errorf("%s: NoRotationLeftBySwitch = %v, want %v", c.name, got, c.want)
		}
	}
}

// Every check refuses with its reason, and then nothing ran: no hook, no
// HandoverFile, and the gate still admits here. Most rows
// edit W's record of a member; one is T's own report of a unit it cannot
// apply. No poll-back undoes an edit: one fires only when a member's poll
// carries a higher epoch than W holds, no member's does, and every node
// polls once an hour (quiet). Each row checks that W's record is still the
// one it set up when the refusal came.
func TestSwitchRefusesWithoutAPromotableTarget(t *testing.T) {
	t.Parallel()
	s := bootSwitch(t, switchOpts{followers: 1, quiet: true})
	w, tn, f := s.w, s.tn, s.fs[1]
	tid, fid := tn.node.Self().NodeID, f.node.Self().NodeID
	plain := s.root.Sites["plain"]
	unit := store.SiteUnit(plain.ViewID)
	meta := filepath.Join(plain.Dir(), "meta.json")
	good, err := os.ReadFile(meta)
	if err != nil {
		t.Fatal(err)
	}
	// failing reports whether T's replica reports unit failing.
	failing := func() bool {
		for _, u := range tn.node.Replica().Progress().Pending {
			if u.Unit == unit && u.Failing != "" {
				return true
			}
		}
		return false
	}
	// markMeta writes b as the site's meta.json on W and journals it.
	markMeta := func(b []byte) {
		t.Helper()
		if err := os.WriteFile(meta, b, 0o644); err != nil {
			t.Fatal(err)
		}
		w.node.Journal().Mark(unit, true)
		if err := w.node.Journal().Flush(); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name   string
		target string
		force  bool
		edited string // the member whose record the row sets up
		edit   func()
		undo   func()
		want   string
	}{
		{"an unknown target", "node-x", true, "", nil, nil, `no member is named "node-x"`},
		{"this node", "node-w", true, "", nil, nil, "node-w is this node"},
		{"a stale report", "node-f1", true, tid, func() {
			editReport(w.node, tid, func(p *PeerStatus) { p.ReportedAt = s.clk.Now().Add(-ReportFresh - time.Second) })
		}, nil, "node-f1 last reported"},
		{"pending units on T", "node-f1", true, tid, func() {
			editReport(w.node, tid, func(p *PeerStatus) {
				p.Currency = notPromotable(p.Currency, "2 changes not applied")
			})
		}, nil, "node-f1 is not promotable: 2 changes not applied; try again once writes calm down"},
		{"a failing unit", "node-f1", true, tid, func() {
			editReport(w.node, tid, func(p *PeerStatus) {
				p.Currency = notPromotable(p.Currency, "site/x cannot be applied: no space")
			})
		}, nil, "node-f1 is not promotable: site/x cannot be applied: no space"},
		{"a unit failing on T by its own report", "node-f1", true, tid, func() {
			markMeta([]byte(`{"id":`))
			waitFor(t, time.Minute, "the unit failing on T", failing)
			pollOnce(t, tn.node)
		}, func() {
			markMeta(good)
			waitFor(t, time.Minute, "the unit applied on T again", func() bool { return !failing() })
			waitSynced(t, w, tn, 2*time.Minute)
			pollOnce(t, tn.node)
			// The same checks pass now: the refusal was T's report's.
			if _, err := w.node.switchChecks("node-f1", SwitchOptions{Force: true}); err != nil {
				t.Errorf("the checks once the unit applied: %v", err)
			}
		}, "node-f1 is not promotable: " + unit + " cannot be applied"},
		{"another tiers group", "node-f1", true, tid, func() {
			editReport(w.node, tid, func(p *PeerStatus) {
				fp := maps.Clone(p.Fingerprint)
				fp["tiers"] = strings.Repeat("0", 32)
				p.Fingerprint = fp
			})
		}, nil, "node-f1's configuration differs from this node's: tiers"},
		{"an older version", "node-f1", true, tid, func() {
			editReport(w.node, tid, func(p *PeerStatus) { p.Version = "1.2.2" })
		}, nil, "node-f1 runs version 1.2.2, older than this node's 1.2.3"},
		{"a failed poll of T", "node-f1", true, tid, func() {
			editReport(w.node, tid, func(p *PeerStatus) { p.LastError = "connection refused" })
		}, nil, "this node's last poll of node-f1 failed: connection refused"},
		{"T reported unreachable by F", "node-f1", true, fid, func() {
			editReport(w.node, fid, func(p *PeerStatus) { p.Unreachable = []string{tid} })
		}, nil, "node-f2 reports that it cannot reach node-f1"},
		{"no rotation left without Force", "node-f1", false, "", nil, nil,
			"while node-w and node-f1 restart, no other node serves visitors; pass --force"},
	} {
		// Every row starts from fresh reports of T and F.
		pollOnce(t, tn.node)
		pollOnce(t, f.node)
		editReport(w.node, tid, func(p *PeerStatus) { p.LastError = "" })
		if c.edit != nil {
			c.edit()
		}
		before, _ := heardOf(w.node, c.edited)
		st, err := w.node.Switch(context.Background(), c.target, SwitchOptions{Force: c.force})
		var ref *switchRefusal
		if !errors.Is(err, ErrSwitchRefused) || !errors.As(err, &ref) || !strings.Contains(ref.reason, c.want) {
			t.Errorf("%s: Switch = %v, want a refusal saying %q", c.name, err, c.want)
		}
		// Only the rotation check, the one Force passes, needs force: every
		// row with Force is refused for another reason.
		if needs := errors.Is(err, ErrSwitchNeedsForce); needs == c.force {
			t.Errorf("%s: needs force %v, Force %v: %v", c.name, needs, c.force, err)
		}
		if !c.force && err != nil && err.Error() != "cluster: the switch was refused: while node-w and node-f1 restart, no other node serves visitors; pass --force" {
			t.Errorf("%s: the refusal reads %q", c.name, err)
		}
		if after, _ := heardOf(w.node, c.edited); c.edited != "" && !reflect.DeepEqual(before, after) {
			t.Errorf("%s: W's record of %s changed while the row ran:\n%+v\n%+v", c.name, c.edited, before, after)
		}
		if st.ID != "" {
			t.Errorf("%s: a switch ran: %+v", c.name, st)
		}
		if c.undo != nil {
			c.undo()
		}
		if calls := s.hooks.list(); len(calls) != 0 {
			t.Errorf("%s: hooks ran: %v", c.name, calls)
		}
		if hasHandoverFile(t, w.dir) {
			t.Errorf("%s: HandoverFile written", c.name)
		}
		admitHere(t, w.node)()
		if !w.node.Writer() {
			t.Errorf("%s: Writer() = false", c.name)
		}
	}
}

// A write that arrives while W holds waits, and once T is ready it is
// passed on to T; the hooks ran Pause, then Freeze, and nothing thawed.
// W wrote applied.json at (E, N) and ended in its role. holdMax is replaced
// by 5 minutes (testHoldMax): a loaded run may take longer than 15 s from
// paused to ready, and the forward of the held write must hold whatever
// the run's speed. HandoverFile's step is the writer's at the hold and the
// target's once done (handoverTargetDecides).
func TestSwitchHoldsWritesAndForwardsThemToTheTarget(t *testing.T) {
	t.Parallel()
	s := bootSwitch(t, switchOpts{writer: func(o *Options) { o.testHoldMax = 5 * time.Minute }})
	w, tn := s.w, s.tn
	writeHold(t, w.dir, "paused")
	ch := s.start(t, SwitchOptions{Force: true})
	s.held(t, ch, "paused")
	var m handoverMarker
	if ok, err := readMarker(w.dir, HandoverFile, &m); !ok || err != nil {
		t.Fatalf("HandoverFile at the hold: %v, %v", ok, err)
	}
	if target, ok := handoverTargetDecides(m.Step); m.Step != "paused" || !ok || target {
		t.Errorf("HandoverFile at the hold says %q: the target decides %v (ok %v), want the writer's paused", m.Step, target, ok)
	}
	// drainLead passes on W's clock before the write arrives, so that the
	// drain does not wait for it.
	s.clk.off.Add(int64(drainLead))
	type answer struct {
		a     ext.Admission
		after time.Duration
	}
	held := make(chan answer, 1)
	arrived := time.Now()
	go func() {
		a, done := w.node.AdmitWrite(context.Background())
		after := time.Since(arrived)
		done()
		held <- answer{a, after}
	}()
	select {
	case x := <-held:
		t.Fatalf("AdmitWrite answered %v during the hold", x.a)
	case <-time.After(300 * time.Millisecond):
	}
	writeHold(t, w.dir, "")
	st := s.done(t, ch)
	select {
	case x := <-held:
		if x.a != ext.AdmitForward {
			t.Fatalf("the held write got %v after %v, want AdmitForward", x.a, x.after)
		}
	case <-time.After(handoverBound):
		t.Fatal("the held write never got an answer")
	}
	if a, done := w.node.AdmitWrite(context.Background()); a != ext.AdmitForward {
		t.Errorf("a write after done got %v, want AdmitForward", a)
	} else {
		done()
	}
	if to, ok := w.node.forwardTarget(); !ok || to != tn.node.Self().NodeID {
		t.Errorf("forwardTarget = %q, %v, want T", to, ok)
	}
	if got := s.hooks.list(); !slices.Equal(got, []string{"Pause", "Freeze"}) {
		t.Errorf("hooks %v, want Pause, Freeze", got)
	}
	var steps []string
	for _, x := range st.Steps {
		steps = append(steps, x.Step)
	}
	if want := []string{"holding", "paused", "frozen", "preparing", "prepared", "confirming", "confirmed", "ready", "done"}; !slices.Equal(steps, want) {
		t.Errorf("steps %v, want %v", steps, want)
	}
	if st.Pause <= 0 || st.Handover == "" || st.Epoch == 0 {
		t.Errorf("status %+v", st)
	}
	// The done line is logged just after the status says done, which is
	// what the switch returned on: it may come a moment later.
	for _, step := range []string{"holding", "paused", "frozen", "confirmed", "ready", "done"} {
		want := "cluster: switchover to node-f1: " + step
		waitFor(t, handoverBound, fmt.Sprintf("W's log to show %q", want), func() bool {
			return strings.Contains(w.logs.String(), want)
		})
	}
	if err := requireEnded(t, w, handoverBound); err == nil || !strings.Contains(err.Error(), "node-f1") {
		t.Errorf("W ended with %v", err)
	}
	// T ends too, to start again as the writer, and says so in one line.
	if err := requireEnded(t, tn, handoverBound); !errors.Is(err, ErrRoleChanged) {
		t.Errorf("T ended with %v, want a role change", err)
	}
	if n := strings.Count(tn.logs.String(), "level=WARN msg=\"cluster: this node is the writer now; it ends to start again as the writer\""); n != 1 {
		t.Errorf("T logged its promotion %d times, want once\nT's log:\n%s", n, tail(tn.logs.String()))
	}
	if wst := mustState(t, w); wst.Epoch != st.Epoch+1 || wst.Writer != tn.node.Self().NodeID {
		t.Errorf("W holds epoch %d naming %s", wst.Epoch, wst.Writer)
	}
	m = handoverMarker{}
	if ok, err := readMarker(w.dir, HandoverFile, &m); !ok || err != nil {
		t.Fatalf("HandoverFile once done: %v, %v", ok, err)
	}
	if target, ok := handoverTargetDecides(m.Step); m.Step != "done" || !ok || !target {
		t.Errorf("HandoverFile once done says %q: the target decides %v (ok %v), want the target's done", m.Step, target, ok)
	}
}

// A target that is not promotable only for changes it still has to apply
// (and perhaps its serving switch) is refused with the hint to try again
// once writes calm down; any other reason leaves the hint out. The
// target's reasons stay as it reported them.
func TestSwitchRefusalSaysToTryAgainWhileChangesAreStillToApply(t *testing.T) {
	t.Parallel()
	const hint = "; try again once writes calm down"
	for _, c := range []struct {
		reasons []string
		want    string
	}{
		{[]string{"2 changes not applied"}, "2 changes not applied" + hint},
		{[]string{"1 changes not applied for more than 5 s", "1 changes not applied"},
			"1 changes not applied for more than 5 s; 1 changes not applied" + hint},
		{[]string{"records not received yet"}, "records not received yet" + hint},
		{[]string{"2 changes not applied", "serving switch is off"}, "2 changes not applied; serving switch is off" + hint},
		{[]string{"1 changes not applied", "site/x is not here yet", "2 more not here yet"},
			"1 changes not applied; site/x is not here yet; 2 more not here yet" + hint},
		{[]string{"2 changes not applied", "version unknown"}, "2 changes not applied; version unknown"},
		{[]string{"site/x cannot be applied: no space"}, "site/x cannot be applied: no space"},
		{[]string{"serving switch is off"}, "serving switch is off"},
		{[]string{"x changes not applied"}, "x changes not applied"},
		{nil, "no reason given"},
	} {
		if got := notPromotableWhy(c.reasons); got != c.want {
			t.Errorf("notPromotableWhy(%q) = %q, want %q", c.reasons, got, c.want)
		}
	}
}

// requireTheLosingWayLast: text, what a refused switch to target says of a site
// this node holds back, tells what helps, and nothing that takes the site's
// database from the nodes that still have it. Deleting the site does, and so
// does leaving container mode, which also serves the database's files. The one
// way that can is the last, for the case that no node has it, with what it
// loses. The target may be a node without it, so it is not named as the one to
// promote.
func requireTheLosingWayLast(t *testing.T, text, target string) {
	t.Helper()
	low := strings.ToLower(text)
	keeps, loses, _ := strings.Cut(low, "only if no node has it any more: ")
	for part, wants := range map[string][]string{
		keeps: {"--force does not change that", "wait", "`sitebin cluster status`", "promote --accept-loss` on the node that has it", "is then lost"},
		loses: {"`sitebin cluster replica forget <site>` on this node", "without its data", "the other nodes then copy that"},
	} {
		for _, want := range wants {
			if !strings.Contains(part, want) {
				t.Errorf("%q does not say %q", text, want)
			}
		}
	}
	if strings.Contains(keeps, "forget") {
		t.Errorf("%q names a way that can lose the last copy before the others", text)
	}
	for _, losing := range []string{"delete", "remove", "mode", "empty", "leave the cluster"} {
		if strings.Contains(low, losing) {
			t.Errorf("%q names a way that can lose the last copy: %q", text, losing)
		}
	}
	if target != "" && strings.Contains(text, target) {
		t.Errorf("%q names %s, which may not have the database", text, target)
	}
}

func TestTheRefusalForAHeldSiteNamesTheLosingWayLast(t *testing.T) {
	t.Parallel()
	for _, held := range [][]string{{"site/a"}, {"site/a", "site/b"}} {
		got := heldSitesWay(held)
		if !strings.HasPrefix(got, "; this node holds "+strings.Join(held, ", ")+" back ") {
			t.Errorf("%q does not name %q", got, held)
		}
		requireTheLosingWayLast(t, got, "")
	}
	if got := heldSitesWay(nil); got != "" {
		t.Errorf("nothing is held back: %q", got)
	}
}

// The steps HandoverFile records are a closed set, each with the side that
// decides at a writer start: before confirming the writer carries
// on, from confirming on the target decides, and nothing else is a step.
func TestHandoverStepsAreClosed(t *testing.T) {
	t.Parallel()
	want := map[swPhase]bool{ // the target decides
		swHolding: false, swPaused: false, swFrozen: false, swPreparing: false, swPrepared: false,
		swConfirming: true, swConfirmed: true, swUnknown: true, swReady: true, swDone: true,
	}
	for p := swIdle; p <= swAborted+1; p++ {
		target, ok := handoverTargetDecides(p.String())
		wantTarget, wantOK := want[p]
		if ok != wantOK || target != wantTarget {
			t.Errorf("%s: the target decides %v (ok %v), want %v (ok %v)", p, target, ok, wantTarget, wantOK)
		}
	}
	if len(handoverSteps) != len(want) {
		t.Errorf("handoverSteps has %d steps, want %d", len(handoverSteps), len(want))
	}
	for _, step := range []string{"", "idle", "aborted", "refused", "Confirming", "bogus"} {
		if _, ok := handoverTargetDecides(step); ok {
			t.Errorf("%q is a step", step)
		}
	}
}

// After done, W's folder says it holds everything up to (E, N), so that its
// follower start continues into T's epoch.
func TestSwitchWritesAppliedForItself(t *testing.T) {
	t.Parallel()
	s := bootSwitch(t, switchOpts{})
	st := s.done(t, s.start(t, SwitchOptions{Force: true}))
	b, err := os.ReadFile(abs(s.w.dir, units.AppliedFile))
	if err != nil {
		t.Fatal(err)
	}
	var a struct{ Epoch, Seq uint64 }
	if err := json.Unmarshal(b, &a); err != nil || a.Epoch != st.Epoch || a.Seq != st.Seq {
		t.Errorf("applied.json %s (%v), want (%d, %d)", b, err, st.Epoch, st.Seq)
	}
	if st.Seq == 0 {
		t.Error("N is 0")
	}
}

// From holding on, the health listener's /serve answers 404, while content
// still serves through the gate, and it keeps answering 404 until the
// writer ends, though the state it adopts at the confirm names the target;
// the freeze comes at least drainLead after holding.
func TestServeAnswers404FromHolding(t *testing.T) {
	t.Parallel()
	s := bootSwitch(t, switchOpts{})
	w := s.w
	site, _ := newSite(t, s.root.Store, "<p>held</p>")
	serve := "http://" + w.health + "/serve"
	if code, _, _ := healthGet(t, "GET", serve, nil); code != http.StatusOK {
		t.Fatalf("/serve before the switch = %d", code)
	}
	writeHold(t, w.dir, "paused")
	ch := s.start(t, SwitchOptions{Force: true})
	s.held(t, ch, "paused")
	if code, body, _ := healthGet(t, "GET", serve, nil); code != http.StatusNotFound || body != healthDraining {
		t.Errorf("/serve during the hold = %d %q, want 404 %q", code, body, healthDraining)
	}
	if rec := visit(t, w, "GET", viewHost(w, site.ViewID), "/", "", nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "held") {
		t.Errorf("content during the hold = %d %s", rec.Code, rec.Body)
	}
	stop := watchServe(w.node.HealthHandler(), http.StatusNotFound)
	writeHold(t, w.dir, "")
	st := s.done(t, ch)
	var holding time.Time
	for _, x := range st.Steps {
		if x.Step == "holding" {
			holding = x.At
		}
	}
	frozeAt, ok := s.hooks.ranAt("Freeze")
	if !ok || frozeAt.Sub(holding) < drainLead {
		t.Errorf("Freeze ran %v after holding, want at least %v", frozeAt.Sub(holding), drainLead)
	}
	requireEnded(t, w, handoverBound)
	if code, _, _ := healthGet(t, "GET", serve, nil); code != http.StatusNotFound {
		t.Errorf("/serve once W ended = %d, want 404", code)
	}
	if other := stop(); len(other) > 0 {
		t.Errorf("W's /serve answered %v between its holding and its end, want only 404", other)
	}
}

// A switch that aborts gives the writer's /serve its 200 back at once.
func TestServeAnswers200AfterAnAbort(t *testing.T) {
	t.Parallel()
	s := bootSwitch(t, switchOpts{})
	serve := "http://" + s.w.health + "/serve"
	writeHold(t, s.w.dir, "paused")
	ch := s.start(t, SwitchOptions{Force: true})
	s.held(t, ch, "paused")
	if code, _, _ := healthGet(t, "GET", serve, nil); code != http.StatusNotFound {
		t.Errorf("/serve during the hold = %d, want 404", code)
	}
	// T gone: the prepare fails, and the switch aborts.
	s.tn.stop()
	writeHold(t, s.w.dir, "")
	if out := s.outcome(t, ch); !errors.Is(out.err, ErrSwitchAborted) {
		t.Fatalf("the switch = %+v, %v", out.st, out.err)
	}
	if code, body, _ := healthGet(t, "GET", serve, nil); code != http.StatusOK || body != healthInRotation {
		t.Errorf("/serve after the abort = %d %q, want 200 %q", code, body, healthInRotation)
	}
}

// At its holding, W tells T that a handover to it begins: T's /serve
// answers 404 while W is still held before its drain, before any prepare,
// and T's gate still serves.
func TestSwitchTakesTheTargetOutOfRotationAtHolding(t *testing.T) {
	t.Parallel()
	s := bootSwitch(t, switchOpts{})
	serveOn(t, s.w, s.tn)
	waitReported(t, s.w, s.tn)
	h := s.tn.node.HealthHandler()
	targetServe(t, h, "before the switch", http.StatusOK)
	writeHold(t, s.w.dir, "paused")
	ch := s.start(t, SwitchOptions{Force: true})
	s.held(t, ch, "paused")
	waitFor(t, handoverBound, "T's /serve to answer 404 while W is held at paused", func() bool {
		return healthAsk(h, http.MethodGet, "/serve").Code == http.StatusNotFound
	})
	if n := recordCount(s.tn.node); n != 0 {
		t.Errorf("T holds %d handover records before the prepare", n)
	}
	if !s.tn.node.InRotation() {
		t.Error("T's gate stopped serving at W's holding")
	}
	writeHold(t, s.w.dir, "")
	s.done(t, ch)
}

// The notice is best effort: a target that never answers it, one that
// refuses it and one that does not know it (an older release) neither
// delay the switch nor abort it.
func TestSwitchNeverWaitsForTheNotice(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		serve func(http.ResponseWriter, *http.Request) bool
	}{
		{"never answered", func(_ http.ResponseWriter, r *http.Request) bool { <-r.Context().Done(); return true }},
		{"refused", func(w http.ResponseWriter, _ *http.Request) bool {
			writeError(w, http.StatusInternalServerError, codeInternal, "the notice failed here")
			return true
		}},
		{"unknown", func(w http.ResponseWriter, r *http.Request) bool { http.NotFound(w, r); return true }},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := bootSwitch(t, switchOpts{follower: func(o *Options) { o.noticeServe = c.serve }})
			st := s.done(t, s.start(t, SwitchOptions{Force: true}))
			var holding, paused time.Time
			for _, x := range st.Steps {
				switch x.Step {
				case "holding":
					holding = x.At
				case "paused":
					paused = x.At
				}
			}
			if gap := paused.Sub(holding); holding.IsZero() || paused.IsZero() || gap >= noticeMax/2 {
				t.Errorf("paused came %v after holding, want no wait for the notice; steps %+v", gap, st.Steps)
			}
		})
	}
}

// From holding on, the state is frozen: the serving switch (Update) and a
// join are refused; once the switch aborted, both work again.
func TestStateFrozenDuringAHandover(t *testing.T) {
	t.Parallel()
	s := bootSwitch(t, switchOpts{})
	w, tn := s.w, s.tn
	writeHold(t, w.dir, "paused")
	ch := s.start(t, SwitchOptions{Force: true})
	s.held(t, ch, "paused")
	if err := cliServe(w.dir, io.Discard, []string{"on", "node-f1"}); !errors.Is(err, ErrHandover) {
		t.Errorf("serve on during the hold = %v, want ErrHandover", err)
	}
	var pe *PeerError
	_, err := Join(context.Background(), t.TempDir(), joinCfg(w, newToken(t, w), "node-j", freeAddr(t)), "")
	if !errors.As(err, &pe) || pe.Status != http.StatusConflict || pe.Code != codeSwitching {
		t.Errorf("a join during the hold = %v, want 409 %s", err, codeSwitching)
	}
	// T gone: the prepare fails, and the switch aborts.
	tn.stop()
	writeHold(t, w.dir, "")
	out := s.outcome(t, ch)
	if !errors.Is(out.err, ErrSwitchAborted) || out.st.Outcome != "aborted" {
		t.Fatalf("the switch = %+v, %v", out.st, out.err)
	}
	if err := cliServe(w.dir, io.Discard, []string{"on", "node-f1"}); err != nil {
		t.Errorf("serve on after the abort = %v", err)
	}
	if _, err := Join(context.Background(), t.TempDir(), joinCfg(w, newToken(t, w), "node-j", freeAddr(t)), ""); err != nil {
		t.Errorf("a join after the abort = %v", err)
	}
}

// The drain waits for a request the gate admitted: one done after 2 s
// comes before the freeze; one never done holds the freeze for drainMax,
// by W's clock.
func TestSwitchDrainWaitsForAdmitted(t *testing.T) {
	t.Parallel()
	t.Run("done after 2 s", func(t *testing.T) {
		t.Parallel()
		s := bootSwitch(t, switchOpts{})
		done := admitHere(t, s.w.node)
		writeHold(t, s.w.dir, "paused")
		ch := s.start(t, SwitchOptions{Force: true})
		s.held(t, ch, "paused")
		s.clk.off.Add(int64(drainLead)) // drainLead has passed: only the request holds the freeze
		writeHold(t, s.w.dir, "")
		time.Sleep(2 * time.Second)
		if _, ran := s.hooks.ranAt("Freeze"); ran {
			t.Fatal("Freeze ran while an admitted request was running")
		}
		doneAt := time.Now()
		done()
		s.done(t, ch)
		if at, _ := s.hooks.ranAt("Freeze"); at.Before(doneAt) {
			t.Errorf("Freeze ran %v before the request was done", doneAt.Sub(at))
		}
	})
	t.Run("never done", func(t *testing.T) {
		t.Parallel()
		s := bootSwitch(t, switchOpts{})
		done := admitHere(t, s.w.node)
		defer done()
		writeHold(t, s.w.dir, "paused")
		ch := s.start(t, SwitchOptions{Force: true})
		s.held(t, ch, "paused")
		s.clk.off.Add(int64(drainLead))
		released := time.Now()
		writeHold(t, s.w.dir, "")
		s.advanceUntilFrozen(t, drainMax)
		s.done(t, ch)
		at, ok := s.hooks.ranAt("Freeze")
		if !ok || at.Sub(released) >= drainMax {
			t.Errorf("Freeze ran %v after the hold, want before drainMax by the process's clock", at.Sub(released))
		}
		if !strings.Contains(s.w.logs.String(), "requests still run after the drain") {
			t.Error("W's log does not say that a request still ran")
		}
	})
}

// holdingRequests is the count of admitted requests W's holding line
// logged: the gate's count read under the switchover's mutex at the turn.
func holdingRequests(t *testing.T, w *testNode) int {
	t.Helper()
	m := regexp.MustCompile(`switchover to node-f1: holding" requests=(\d+)`).FindStringSubmatch(w.logs.String())
	if m == nil {
		t.Fatalf("W's log has no holding line with its requests\nW's log:\n%s", tail(w.logs.String()))
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// awaitSwitchEnd waits for the switch id to end, and requires done.
func awaitSwitchEnd(t *testing.T, w *testNode, id string) {
	t.Helper()
	waitFor(t, 3*time.Minute, "the switch's end", func() bool {
		st := w.node.HandoverStatus()
		return st.ID == id && st.Outcome != ""
	})
	if st := w.node.HandoverStatus(); st.Outcome != "done" {
		t.Fatalf("the switch = %+v\nW's log:\n%s", st, tail(w.logs.String()))
	}
}

// Requests racing the turn to holding are each either admitted here
// and counted, so that the drain waits for them, or held; never both,
// never neither. drainLead is a millisecond (testDrainLead), so the drain
// reads the count at once: a request counted late would not be waited for.
func TestAdmitWriteRaceWithHolding(t *testing.T) {
	t.Parallel()
	// Requests arrive from just before the switch starts until well after
	// W holds: some are admitted here, the later ones held. The count the
	// turn logged, the count the drain reads and the requests admitted here
	// are one number.
	t.Run("racing requests", func(t *testing.T) {
		t.Parallel()
		s := bootSwitch(t, switchOpts{writer: func(o *Options) { o.testDrainLead = time.Millisecond }})
		w := s.w
		writeHold(t, w.dir, "paused")
		const maxBefore, after = 5000, 200
		var (
			entered, here atomic.Int64
			release       = make(chan struct{})
			results       = make(chan ext.Admission, maxBefore+after)
			wg            sync.WaitGroup
		)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		launch := func() {
			wg.Add(1)
			go func() {
				defer wg.Done()
				entered.Add(1)
				a, done := w.node.AdmitWrite(ctx)
				if a == ext.AdmitHere {
					here.Add(1)
					<-release
				}
				done()
				results <- a
			}()
		}
		launched := make(chan int, 1)
		go func() {
			n := 0
			for deadline := time.Now().Add(handoverBound); !w.node.sw.handing.Load() && time.Now().Before(deadline); {
				if n < maxBefore {
					launch()
					n++
				}
				time.Sleep(100 * time.Microsecond)
			}
			for range after {
				launch()
				n++
			}
			launched <- n
		}()
		// The switch turns to holding within a millisecond or so. Without this
		// wait a busy machine launches its first request only after that, and
		// nothing races.
		waitFor(t, handoverBound, "a request admitted before the switch", func() bool { return here.Load() > 0 })
		id := s.startID(t, SwitchOptions{Force: true})
		var total int
		select {
		case total = <-launched:
		case <-time.After(2 * handoverBound):
			t.Fatal("the requests were never all launched")
		}
		waitHeld(t, w, "paused")
		waitFor(t, handoverBound, "every request at the gate", func() bool { return entered.Load() == int64(total) })
		// The admitted ones have all returned: the count is settled.
		time.Sleep(500 * time.Millisecond)
		w.node.sw.mu.Lock()
		counted := w.node.sw.admitted
		w.node.sw.mu.Unlock()
		n := here.Load()
		t.Logf("%d requests admitted here, %d held", n, int64(total)-n)
		if n == 0 || n >= int64(total) {
			t.Fatalf("%d of %d requests admitted here: the requests never raced the turn", n, total)
		}
		if int64(counted) != n {
			t.Errorf("the gate counts %d requests, %d were admitted here", counted, n)
		}
		if at := holdingRequests(t, w); int64(at) != n {
			t.Errorf("the turn to holding counted %d requests, %d were admitted here", at, n)
		}
		writeHold(t, w.dir, "")
		time.Sleep(500 * time.Millisecond)
		if _, ran := s.hooks.ranAt("Freeze"); ran {
			t.Fatal("Freeze ran while admitted requests were running")
		}
		releasedAt := time.Now()
		close(release)
		wg.Wait()
		close(results)
		for a := range results {
			if a != ext.AdmitHere && a != ext.AdmitForward && a != ext.AdmitRefuse {
				t.Errorf("an answer %v", a)
			}
		}
		awaitSwitchEnd(t, w, id)
		if at, ok := s.hooks.ranAt("Freeze"); !ok || at.Before(releasedAt) {
			t.Errorf("Freeze ran %v before the admitted requests ended", releasedAt.Sub(at))
		}
	})
	// One request is held between the phase check and its count (the
	// testAdmitted hook, under the mutex) while the switch starts: the turn
	// waits for it, counts it, and the drain waits for it. Were the check
	// and the count two holds of the mutex, the turn would come in between,
	// count none, and freeze while the request ran.
	t.Run("a request at the turn", func(t *testing.T) {
		t.Parallel()
		var armed atomic.Pointer[func()]
		s := bootSwitch(t, switchOpts{writer: func(o *Options) {
			o.testDrainLead = time.Millisecond
			o.testAdmitted = func() {
				if f := armed.Load(); f != nil {
					(*f)()
				}
			}
		}})
		w := s.w
		inHook, leave := make(chan struct{}), make(chan struct{})
		var once sync.Once
		hook := func() { once.Do(func() { close(inHook); <-leave }) }
		armed.Store(&hook)
		release := make(chan struct{})
		admitted := make(chan ext.Admission, 1)
		go func() {
			a, done := w.node.AdmitWrite(context.Background())
			admitted <- a
			if a == ext.AdmitHere {
				<-release
			}
			done()
		}()
		select {
		case <-inHook:
		case <-time.After(handoverBound):
			t.Fatal("the request never reached its count")
		}
		ids := make(chan string, 1)
		go func() {
			id, err := w.node.StartSwitch("node-f1", SwitchOptions{Force: true})
			if err != nil {
				id = ""
			}
			ids <- id
		}()
		// Long enough for the turn to come, were it not waiting for the
		// request.
		time.Sleep(time.Second)
		close(leave)
		if a := <-admitted; a != ext.AdmitHere {
			t.Fatalf("the request at the turn got %v, want AdmitHere", a)
		}
		id := <-ids
		if id == "" {
			// A refusal (a report that lagged on a loaded run) is asked
			// again; the request is counted by then either way.
			t.Log("the switch was refused; asked again")
			id = s.startID(t, SwitchOptions{Force: true})
		}
		waitFor(t, handoverBound, "the turn to holding", func() bool { return w.node.sw.handing.Load() })
		waitFor(t, handoverBound, "the holding line", func() bool {
			return strings.Contains(w.logs.String(), `switchover to node-f1: holding"`)
		})
		if at := holdingRequests(t, w); at != 1 {
			t.Errorf("the turn to holding counted %d requests, want the one at the turn", at)
		}
		time.Sleep(500 * time.Millisecond)
		if _, ran := s.hooks.ranAt("Freeze"); ran {
			t.Fatal("Freeze ran while the request at the turn was running")
		}
		releasedAt := time.Now()
		close(release)
		awaitSwitchEnd(t, w, id)
		if at, ok := s.hooks.ranAt("Freeze"); !ok || at.Before(releasedAt) {
			t.Errorf("Freeze ran %v before the request at the turn ended", releasedAt.Sub(at))
		}
	})
}

// The switch takes the CLI lock exclusively: a command's shared hold
// released after 2 s lets it go on; one held past drainMax aborts it, with
// everything undone.
func TestSwitchWaitsForTheCLILock(t *testing.T) {
	t.Parallel()
	t.Run("released after 2 s", func(t *testing.T) {
		t.Parallel()
		s := bootSwitch(t, switchOpts{})
		release, err := holdCLIShared(s.w.dir)
		if err != nil {
			t.Fatal(err)
		}
		writeHold(t, s.w.dir, "paused")
		ch := s.start(t, SwitchOptions{Force: true})
		s.held(t, ch, "paused")
		s.clk.off.Add(int64(drainLead))
		writeHold(t, s.w.dir, "")
		time.Sleep(2 * time.Second)
		if _, ran := s.hooks.ranAt("Freeze"); ran {
			t.Fatal("Freeze ran while a command held the CLI lock")
		}
		release()
		s.done(t, ch)
	})
	t.Run("held past drainMax", func(t *testing.T) {
		t.Parallel()
		s := bootSwitch(t, switchOpts{})
		release, err := holdCLIShared(s.w.dir)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		out := s.outcome(t, s.start(t, SwitchOptions{Force: true}))
		const want = "a sitebin command is still writing on this node; try the switch again once it is done"
		if !errors.Is(out.err, ErrSwitchAborted) || out.st.Message != want {
			t.Fatalf("the switch = %+v, %v", out.st, out.err)
		}
		if got := s.hooks.list(); !slices.Equal(got, []string{"Pause", "Thaw", "Unpause"}) {
			t.Errorf("hooks %v, want Pause, Thaw, Unpause", got)
		}
		if hasHandoverFile(t, s.w.dir) {
			t.Error("HandoverFile left")
		}
		admitHere(t, s.w.node)()
	})
}

// T answers 409 NOT_PROMOTABLE (a unit it cannot apply): W aborts and
// carries on as the writer, everything undone, the epoch unchanged.
func TestSwitchAbortsAndCarriesOn(t *testing.T) {
	t.Parallel()
	s := bootSwitch(t, switchOpts{})
	w, tn := s.w, s.tn
	before := mustState(t, w)
	writeHold(t, w.dir, "paused")
	claims := switchClaims(w.node)
	ch := s.start(t, SwitchOptions{Force: true})
	s.held(t, ch, "paused")
	// The running switch's record is on disk, and it is not a left one.
	if n := switchClaims(w.node); n != claims+1 {
		t.Errorf("claims after the switch started = %d, want %d", n, claims+1)
	}
	if !hasHandoverFile(t, w.dir) {
		t.Fatal("no HandoverFile while the switch holds")
	}
	if left, err := w.node.HandoverLeftAt(w.dir); left || err != nil {
		t.Errorf("the running switch's record taken for a left one: %v, %v", left, err)
	}
	plain := s.root.Sites["plain"]
	unit := store.SiteUnit(plain.ViewID)
	meta := filepath.Join(plain.Dir(), "meta.json")
	good, err := os.ReadFile(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(meta, []byte(`{"id":`), 0o644); err != nil {
		t.Fatal(err)
	}
	w.node.Journal().Mark(unit, true)
	if err := w.node.Journal().Flush(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, time.Minute, "the unit failing on T", func() bool {
		for _, u := range tn.node.Replica().Progress().Pending {
			if u.Unit == unit && u.Failing != "" {
				return true
			}
		}
		return false
	})
	s.clk.off.Add(int64(drainLead))
	writeHold(t, w.dir, "")
	out := s.outcome(t, ch)
	if !errors.Is(out.err, ErrSwitchAborted) || out.st.Outcome != "aborted" ||
		!strings.Contains(out.st.Message, codeNotPromotable) || !strings.Contains(out.st.Message, unit+" cannot be applied") {
		t.Fatalf("the switch = %+v, %v", out.st, out.err)
	}
	if got := s.hooks.list(); !slices.Equal(got, []string{"Pause", "Freeze", "Thaw", "Unpause"}) {
		t.Errorf("hooks %v", got)
	}
	if s.root.Store.Follower() {
		t.Error("W's store still refuses writes")
	}
	release, err := holdCLIShared(w.dir)
	if err != nil {
		t.Errorf("the CLI lock after the abort: %v", err)
	} else {
		release()
	}
	admitHere(t, w.node)()
	if !w.node.Writer() {
		t.Error("Writer() = false after the abort")
	}
	if hasHandoverFile(t, w.dir) {
		t.Error("HandoverFile left")
	}
	if after := mustState(t, w); after.Epoch != before.Epoch || after.Writer != before.Writer {
		t.Errorf("the state moved: epoch %d writer %s", after.Epoch, after.Writer)
	}
	// A refused switch answers no status of its own, not the abort's.
	if st, err := w.node.Switch(context.Background(), "node-x", SwitchOptions{Force: true}); !errors.Is(err, ErrSwitchRefused) || !reflect.DeepEqual(st, HandoverStatus{}) {
		t.Errorf("a refused switch after the abort = %+v, %v; want the zero status", st, err)
	}
	// Its claim counted too, and nothing runs now.
	if n := switchClaims(w.node); n != claims+2 {
		t.Errorf("claims after the refused switch = %d, want %d", n, claims+2)
	}
	if left, err := w.node.HandoverLeftAt(w.dir); left || err != nil {
		t.Errorf("left after the abort removed the record = %v, %v", left, err)
	}
	// The journal records again: a write after the abort reaches T.
	if err := os.WriteFile(meta, good, 0o644); err != nil {
		t.Fatal(err)
	}
	w.node.Journal().Mark(unit, true)
	waitSynced(t, w, tn, 2*time.Minute)
	if code, _, _ := healthGet(t, "GET", "http://"+w.health+"/serve", nil); code != http.StatusOK {
		t.Errorf("/serve after the abort = %d", code)
	}
}

// An abort on a node the state in memory no longer names the writer (F was
// made the writer of E + 1 while W held, and W learned it) does not thaw or
// unpause: the store stays frozen, the projects paused, and W ends to start
// again in its new role. T refuses the confirm because its handover expired
// (T's clock moved past handoverTTL while W held at prepared). F's new
// state is planted in W's memory in one row; in the other F is really
// promoted (promote --accept-loss: planPromote, then Promote on its folder,
// at a time past PromotableContact), and W learns it by polling F.
func TestSwitchAbortOnANodeNoLongerTheWriterDemotes(t *testing.T) {
	t.Parallel()
	for _, row := range []string{"planted", "promoted"} {
		t.Run(row, func(t *testing.T) {
			t.Parallel()
			abortOnADemotedNode(t, row == "promoted")
		})
	}
}

func abortOnADemotedNode(t *testing.T, promote bool) {
	tclk := &offsetClock{}
	s := bootSwitch(t, switchOpts{followers: 1, quiet: true, follower: func(o *Options) { o.Now = tclk.Now }})
	w, f := s.w, s.fs[1]
	writeHold(t, w.dir, "prepared")
	ch := s.start(t, SwitchOptions{Force: true})
	s.held(t, ch, "prepared")
	if promote {
		// F's last contact with W is older than PromotableContact at this
		// time: W held without a poll of F since waitReported. F's server
		// runs, so its report is as fresh as that time says: F polls
		// hourly here, and nothing else writes the file meanwhile.
		at := time.Now().Add(PromotableContact + time.Minute)
		p, err := LoadPeers(f.dir)
		if err != nil {
			t.Fatal(err)
		}
		p.UpdatedAt = at
		writePeers(t, f.dir, p)
		plan, err := planPromote(f.dir, CommandDeps{selfVersion: "1.2.3"}, at)
		if err != nil {
			t.Fatalf("planPromote on F = %v", err)
		}
		if _, err := NewStateStore(f.dir).Promote(f.node.Self().NodeID, PromoteOptions{From: plan.Applied, Kind: KindPromote, Checked: plan.checked}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, handoverBound, "W polls F's promotion", func() bool {
			w.node.PollOnce(context.Background())
			return !w.node.writerNow()
		})
		if st := mustState(t, w); st.Writer != f.node.Self().NodeID || st.History[len(st.History)-1].Kind != KindPromote {
			t.Fatalf("W adopted epoch %d naming %s, %+v", st.Epoch, st.Writer, st.History[len(st.History)-1])
		}
	} else {
		st := mustState(t, w)
		st.Epoch, st.Revision, st.Writer = st.Epoch+1, 1, f.node.Self().NodeID
		w.node.setCur(st)
	}
	if w.node.writerNow() {
		t.Fatal("W still names itself the writer")
	}
	w.node.checkRole()
	requireRunning(t, w, 500*time.Millisecond) // prepared defers the role check
	tclk.off.Add(int64(handoverTTL + time.Second))
	writeHold(t, w.dir, "")
	out := s.outcome(t, ch)
	if !errors.Is(out.err, ErrSwitchAborted) || !strings.Contains(out.st.Message, codeHandoverExpired) {
		t.Fatalf("the switch = %+v, %v\nW's log:\n%s", out.st, out.err, tail(w.logs.String()))
	}
	if got := s.hooks.list(); !slices.Equal(got, []string{"Pause", "Freeze"}) {
		t.Errorf("hooks %v, want Pause, Freeze: nothing thawed or unpaused", got)
	}
	if !s.root.Store.Follower() {
		t.Error("W's store takes writes again")
	}
	if hasHandoverFile(t, w.dir) {
		t.Error("HandoverFile left")
	}
	if a, done := w.node.AdmitWrite(context.Background()); a != ext.AdmitRefuse {
		t.Errorf("AdmitWrite after the abort = %v, want AdmitRefuse", a)
	} else {
		done()
	}
	if err := requireEnded(t, w, handoverBound); err == nil || !strings.Contains(err.Error(), "node-f2") {
		t.Errorf("W ended with %v, want its role change to node-f2", err)
	}
	if !strings.Contains(w.logs.String(), "this node is no longer the writer; it stays frozen and ends") {
		t.Error("W's log does not say why it stays frozen")
	}
}

// A target that never committed refuses the confirm (its prepared
// handover expired by its clock while W held at prepared), and W undoes
// the switchover and thaws, but only once a poll round after the refusal
// found T at E with nothing higher or split: W polled T after it went on
// to confirm, and before its Thaw.
func TestRefusedConfirmThawsOnlyAfterARound(t *testing.T) {
	t.Parallel()
	tclk := &offsetClock{}
	s := bootSwitch(t, switchOpts{quiet: true, follower: func(o *Options) { o.Now = tclk.Now }})
	w, tid := s.w, s.tn.node.Self().NodeID
	writeHold(t, w.dir, "prepared")
	ch := s.start(t, SwitchOptions{Force: true})
	s.held(t, ch, "prepared")
	tclk.off.Add(int64(handoverTTL + time.Second))
	released := s.clk.Now() // W's clock, which its record of a poll uses
	writeHold(t, w.dir, "")
	out := s.outcome(t, ch)
	if !errors.Is(out.err, ErrSwitchAborted) || !strings.Contains(out.st.Message, codeHandoverExpired) {
		t.Fatalf("the switch = %+v, %v\nW's log:\n%s", out.st, out.err, tail(w.logs.String()))
	}
	if got := s.hooks.list(); !slices.Equal(got, []string{"Pause", "Freeze", "Thaw", "Unpause"}) {
		t.Errorf("hooks %v, want Pause, Freeze, Thaw, Unpause", got)
	}
	p, ok := heardOf(w.node, tid)
	thawed, _ := s.hooks.ranAt("Thaw")
	switch {
	case !ok || !p.LastReached.After(released):
		t.Errorf("W did not poll T after the refusal: last reached %v, the confirm went on at %v", p.LastReached, released)
	case thawed.Before(p.LastReached):
		t.Errorf("W thawed at %v, before its poll of T at %v", thawed, p.LastReached)
	}
	if !w.node.writerNow() || s.root.Store.Follower() {
		t.Errorf("W is not the writer taking writes again: writer %v, store frozen %v", w.node.writerNow(), s.root.Store.Follower())
	}
	if hasHandoverFile(t, w.dir) {
		t.Error("HandoverFile left")
	}
}

// An operator's resume that removed the switchover's record while T's
// answer was on its way wins the record: no step after the confirm writes
// it again (unknown, confirmed, ready, done), and the log says once, at
// ERROR, that T took over as the writer of E + 1 while the resume made
// this node the writer of E + 2. At unknown, where T has not answered,
// nothing is said: the run takes the resume at its next look. Without a
// resume each step is recorded.
func TestResumeThatRemovedTheRecordWinsIt(t *testing.T) {
	t.Parallel()
	logs := &syncBuf{}
	w := openWriter(t, "node-w", Options{Version: "1.2.3", Logger: slog.New(slog.NewTextHandler(logs, nil))})
	e := mustState(t, w).Epoch
	r := &switchRun{id: ids.New(), target: NodeEntry{ID: ids.New(), Name: "node-t"}, e: e, seq: 7}
	r.marker = handoverMarker{ID: r.id, Target: r.target.ID, Epoch: e, Seq: 7, Revision: 1, Handover: ids.New(), Started: time.Now()}
	step := func() (string, bool) {
		t.Helper()
		var mk handoverMarker
		ok, err := readMarker(w.dir, HandoverFile, &mk)
		if err != nil {
			t.Fatal(err)
		}
		return mk.Step, ok
	}
	if err := w.node.swEnterAfterConfirm(r, swConfirming); err != nil {
		t.Fatal(err)
	}
	if s, ok := step(); !ok || s != swConfirming.String() {
		t.Fatalf("the record without a resume: %q %v", s, ok)
	}
	// The resume, as resumeSwitchover writes it in one hold of the node lock.
	if err := withNodeLock(w.dir, func() error {
		if _, err := takeMarker(w.dir, HandoverFile); err != nil {
			return err
		}
		return writeMarker(w.dir, ResumeFile, nil)
	}); err != nil {
		t.Fatal(err)
	}
	const conflict = "sitebin cluster resume made this node the writer of epoch"
	for _, p := range []swPhase{swUnknown, swConfirmed, swReady, swDone} {
		var err error
		if p == swDone {
			err = w.node.recordAfterConfirm(r, p)
		} else {
			err = w.node.swEnterAfterConfirm(r, p)
		}
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		if s, ok := step(); ok {
			t.Fatalf("%s wrote the record again, at %q", p, s)
		}
		if n := strings.Count(logs.String(), conflict); p == swUnknown && n != 0 || p != swUnknown && n != 1 {
			t.Fatalf("after %s the log names the resume over the takeover %d times:\n%s", p, n, logs.String())
		}
	}
	want := fmt.Sprintf("node-t answered that it took over as the writer of epoch %d, but %s %d", e+1, conflict, e+2)
	if line := logs.String(); !strings.Contains(line, "level=ERROR") || !strings.Contains(line, want) {
		t.Errorf("the log does not say, at ERROR, %q:\n%s", want, line)
	}
	if ok, err := fileExists(abs(w.dir, ResumeFile)); err != nil || !ok {
		t.Errorf("the resume marker is gone (%v)", err)
	}
}

// While T's commit is held, its polls answer epoch E, and W never aborts
// on them; W keeps its first confirm open (T never meets a second
// confirm while the first is claimed), and once T commits, W is done.
func TestSwitchNeverAbortsOnAPollAtE(t *testing.T) {
	t.Parallel()
	entered, proceed := make(chan struct{}), make(chan struct{})
	var waits atomic.Int64
	s := bootSwitch(t, switchOpts{follower: func(o *Options) {
		o.promote = func(real func() (State, error)) (State, error) {
			close(entered)
			<-proceed
			return real()
		}
		o.confirmWaits = func() { waits.Add(1) }
	}})
	e := mustState(t, s.w).Epoch
	ch := s.start(t, SwitchOptions{Force: true})
	select {
	case <-entered:
	case <-time.After(3 * time.Minute):
		t.Fatalf("T's promotion never began\nW's log:\n%s", tail(s.w.logs.String()))
	}
	// Several of W's poll rounds see T at E.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if p, ok := heardOf(s.w.node, s.tn.node.Self().NodeID); ok && p.Epoch != e {
			t.Fatalf("W heard epoch %d from T during the hold", p.Epoch)
		}
		if st := s.w.node.HandoverStatus(); st.Outcome != "" {
			t.Fatalf("the switch ended while T's commit was held: %+v", st)
		}
		time.Sleep(100 * time.Millisecond)
	}
	close(proceed)
	s.done(t, ch)
	if n := waits.Load(); n != 0 {
		t.Errorf("T met %d confirms while the first was claimed", n)
	}
}

// unknownSetup runs a switch whose confirm never answers: T's promotion
// (committing first when commit) never returns, and T is stopped. W's clock
// then passes unknownWait, and the outcome is unknown.
func unknownSetup(t *testing.T, commit bool) (*switchSetup, <-chan switchOut, func()) {
	t.Helper()
	return unknownSetupWith(t, commit, nil)
}

// unknownSetupWith is unknownSetup with prep run on the booted cluster
// before the switch starts.
func unknownSetupWith(t *testing.T, commit bool, prep func(*switchSetup)) (*switchSetup, <-chan switchOut, func()) {
	t.Helper()
	entered, forever := make(chan struct{}), make(chan struct{})
	var once sync.Once
	s := bootSwitch(t, switchOpts{follower: func(o *Options) {
		o.promote = func(real func() (State, error)) (State, error) {
			var st State
			var err error
			if commit {
				st, err = real()
			}
			once.Do(func() { close(entered) })
			<-forever
			return st, err
		}
	}})
	t.Cleanup(func() { close(forever) })
	if prep != nil {
		prep(s)
	}
	ch := s.start(t, SwitchOptions{Force: true})
	select {
	case <-entered:
	case <-time.After(3 * time.Minute):
		t.Fatalf("T's promotion never began\nW's log:\n%s", tail(s.w.logs.String()))
	}
	s.tn.stop()
	waitStep(t, s.w, "confirming")
	s.clk.off.Add(int64(unknownWait))
	return s, ch, func() { close(forever) }
}

// The confirm never answers: after unknownWait the outcome is unknown, W
// stays frozen and running, says so, and a held request is refused after
// holdMax.
func TestSwitchUnknownStaysFrozen(t *testing.T) {
	t.Parallel()
	s, ch, _ := unknownSetup(t, true)
	w := s.w
	out := s.outcome(t, ch)
	if !errors.Is(out.err, ErrSwitchUnknown) || out.st.Outcome != "unknown" || out.st.Step != "unknown" {
		t.Fatalf("the switch = %+v, %v", out.st, out.err)
	}
	if want := unknownMessage("node-f1"); !strings.Contains(w.logs.String(), want) {
		t.Errorf("W's log has no %q", want)
	}
	if got := s.hooks.list(); !slices.Equal(got, []string{"Pause", "Freeze"}) {
		t.Errorf("hooks %v", got)
	}
	if !s.root.Store.Follower() {
		t.Error("W's store takes writes")
	}
	if w.node.Writer() {
		t.Error("Writer() = true")
	}
	var m handoverMarker
	if ok, err := readMarker(w.dir, HandoverFile, &m); !ok || err != nil || m.Step != "unknown" || m.Handover == "" || m.Seq == 0 {
		t.Errorf("HandoverFile %+v (%v, %v)", m, ok, err)
	}
	// T committed before it went: W learns T's state at E + 1 (as a
	// poll-back that adopted it would leave it in memory), so the role check
	// sees another writer, and only the deferral in unknown keeps W
	// running.
	tst, err := NewStateStore(s.tn.dir).Current()
	if err != nil || tst.Epoch != m.Epoch+1 || tst.Writer != s.tn.node.Self().NodeID {
		t.Fatalf("T's state %d naming %s (%v), want E + 1 naming T", tst.Epoch, tst.Writer, err)
	}
	w.node.setCur(tst)
	if w.node.writerNow() {
		t.Fatal("W still names itself the writer")
	}
	w.node.checkRole()
	pollOnce(t, w.node)
	w.node.checkRole()
	requireRunning(t, w, time.Second)
	held := admitAsync(w.node)
	time.Sleep(200 * time.Millisecond)
	s.clk.off.Add(int64(holdMax))
	select {
	case a := <-held:
		if a != ext.AdmitRefuse {
			t.Errorf("the held request got %v, want AdmitRefuse", a)
		}
	case <-time.After(handoverBound):
		t.Fatal("the held request was never answered")
	}
}

// T comes back as the writer of E + 1: W's next confirm gets 200, and W
// goes on to confirmed, ready and done, and forwards.
func TestSwitchUnknownResolvesWhenTargetAnswers(t *testing.T) {
	t.Parallel()
	s, ch, _ := unknownSetup(t, true)
	w := s.w
	out := s.outcome(t, ch)
	if !errors.Is(out.err, ErrSwitchUnknown) {
		t.Fatalf("the switch = %+v, %v", out.st, out.err)
	}
	t2 := bootNode(t, s.tn.dir, s.tn.addr, s.tn.opts)
	if t2.node.Follower() {
		t.Fatal("T started again as a follower")
	}
	t2.node.AttachForward()
	t2.node.EdgeReady()
	waitFor(t, 2*time.Minute, "the switch done", func() bool { return w.node.HandoverStatus().Outcome == "done" })
	var steps []string
	for _, x := range w.node.HandoverStatus().Steps {
		steps = append(steps, x.Step)
	}
	if !slices.Equal(steps[len(steps)-4:], []string{"unknown", "confirmed", "ready", "done"}) {
		t.Errorf("steps %v", steps)
	}
	if a, done := w.node.AdmitWrite(context.Background()); a != ext.AdmitForward {
		t.Errorf("AdmitWrite = %v, want AdmitForward", a)
	} else {
		done()
	}
	if got := s.hooks.list(); slices.Contains(got, "Thaw") {
		t.Errorf("hooks %v", got)
	}
	requireEnded(t, w, handoverBound)
}

// In unknown, the operator's resume (the state at E + 2, kind resume,
// from (E, N), HandoverFile removed, ResumeFile written) ends W's run, so
// that the process starts again as the writer of E + 2.
func TestResumeUnknownThaws(t *testing.T) {
	t.Parallel()
	s, ch, _ := unknownSetup(t, false)
	w := s.w
	out := s.outcome(t, ch)
	if !errors.Is(out.err, ErrSwitchUnknown) {
		t.Fatalf("the switch = %+v, %v", out.st, out.err)
	}
	self := w.node.Self().NodeID
	// ResumeFile first: W ends on either sign of the resume (the state at
	// E + 2, or ResumeFile without HandoverFile), and whichever it sees
	// first, ResumeFile is there to be taken. Neither is there before the
	// bump: HandoverFile still stands.
	if err := writeMarker(w.dir, ResumeFile, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStateStore(w.dir).BumpEpoch(self, KindResume, time.Now(), journal.Position{Epoch: out.st.Epoch, Seq: out.st.Seq}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(abs(w.dir, HandoverFile)); err != nil {
		t.Fatal(err)
	}
	// The resume is a role change: the process starts again as the writer of
	// E + 2 through its restart policy, so the core logs the end at WARN,
	// never as a failure.
	if err := requireEnded(t, w, handoverBound); err == nil || err.Error() != "this node resumes as the writer" || !errors.Is(err, ErrRoleChanged) {
		t.Errorf("W ended with %v, want the resume wrapping ErrRoleChanged", err)
	}
	if ok, _ := fileExists(abs(w.dir, ResumeFile)); ok {
		t.Error("ResumeFile left")
	}
	if st := mustState(t, w); st.Epoch != out.st.Epoch+2 || st.Writer != self {
		t.Errorf("W holds epoch %d naming %s", st.Epoch, st.Writer)
	}
}

// After the Offer, W's state names T, and a poll round's role check
// leaves W running until done.
func TestCheckRoleDefersDuringAHandover(t *testing.T) {
	t.Parallel()
	s := bootSwitch(t, switchOpts{})
	w := s.w
	writeHold(t, w.dir, "confirmed")
	ch := s.start(t, SwitchOptions{Force: true})
	s.held(t, ch, "confirmed")
	if to, ok := w.node.forwardTarget(); !ok || to != s.tn.node.Self().NodeID {
		t.Fatalf("W's state does not name T after the Offer: %q %v", to, ok)
	}
	pollOnce(t, w.node)
	w.node.checkRole()
	requireRunning(t, w, time.Second)
	writeHold(t, w.dir, "")
	s.done(t, ch)
	requireEnded(t, w, handoverBound)
}

// T never answers ready: once readyMax ran out (W's clock), W goes on
// to done, the held request gets the gate's 503, and nothing thaws.
func TestReadyMaxRunsOut(t *testing.T) {
	t.Parallel()
	s := bootSwitch(t, switchOpts{noForward: true})
	w := s.w
	site, pw := newSite(t, s.root.Store, "<p>x</p>")
	writeHold(t, w.dir, "confirmed")
	ch := s.start(t, SwitchOptions{Force: true})
	s.held(t, ch, "confirmed")
	held := make(chan int, 1)
	go func() {
		rec := publicAt(w, "PUT", rigBase, "/api/sites/"+site.EditID+"/files/late.txt", "late",
			map[string]string{"X-Edit-Password": pw, "X-Sitebin-Peer": ""})
		held <- rec.Code
	}()
	time.Sleep(200 * time.Millisecond)
	released := time.Now()
	writeHold(t, w.dir, "")
	s.advanceUntil(t, readyMax, "the end of the wait for ready", func() bool { return w.node.HandoverStatus().Outcome != "" })
	st := s.done(t, ch)
	if took := time.Since(released); took >= readyMax {
		t.Errorf("done came %v after the hold, want before readyMax by the process's clock", took)
	}
	if slices.ContainsFunc(st.Steps, func(x HandoverStep) bool { return x.Step == "ready" }) {
		t.Errorf("steps %+v include ready", st.Steps)
	}
	select {
	case code := <-held:
		if code != http.StatusServiceUnavailable {
			t.Errorf("the held write = %d, want 503", code)
		}
	case <-time.After(handoverBound):
		t.Fatal("the held write was never answered")
	}
	if a, done := w.node.AdmitWrite(context.Background()); a != ext.AdmitRefuse {
		t.Errorf("AdmitWrite after done = %v, want AdmitRefuse", a)
	} else {
		done()
	}
	if got := s.hooks.list(); !slices.Equal(got, []string{"Pause", "Freeze"}) {
		t.Errorf("hooks %v", got)
	}
	if !strings.Contains(w.logs.String(), "did not answer ready within 1m") {
		t.Error("W's log does not say that T never answered ready")
	}
}

// pollAnswer is to's answer to a poll from from, as a switchover's ready
// step asks it.
func pollAnswer(t *testing.T, from, to *testNode) PollResponse {
	t.Helper()
	st, err := from.node.State()
	if err != nil {
		t.Fatal(err)
	}
	a := mustPost(t, from, to, PollPath, from.node.pollRequest(st, from.node.Currency()))
	var pr PollResponse
	if a.status != http.StatusOK || json.Unmarshal(a.body, &pr) != nil {
		t.Fatalf("the poll answered %d %s: %s", a.status, a.code, a.msg)
	}
	return pr
}

// While T holds its commit, its process is still the follower it opened
// as, though its state names it the writer: its poll answer says not
// ready. So W keeps the write it holds instead of passing it into that
// process, whose intake would refuse it, and passes it on once T started
// again as the writer.
func TestHeldWriteWaitsForTheTargetToStartAsTheWriter(t *testing.T) {
	t.Parallel()
	c := bootRoles(t, 1, holdLong)
	e := c.epoch
	w, old := c.node("node-w"), c.node("node-f1")
	tid := old.node.Self().NodeID
	writeHold(t, old.dir, "committed")
	s, ch := c.switchTo(t, "node-f1", nil)
	skipDrain(t, s)
	waitHeld(t, old, "committed")
	code := make(chan int, 1)
	go func() { code <- uploadVia(w, c.site.EditID, c.pw, "held.txt", writeBody("held.txt")) }()
	select {
	case got := <-code:
		t.Fatalf("W answered the write %d during its switchover", got)
	case <-time.After(300 * time.Millisecond):
	}
	// W's confirm waits on T's hold. Cut it: W sends it again, T's process
	// answers from the commit it holds, and W makes its Offer and waits for
	// T to answer ready.
	c.kitOf("node-f1").proxy.drop()
	waitFor(t, handoverBound, "W's Offer", func() bool {
		return slices.ContainsFunc(w.node.HandoverStatus().Steps, func(x HandoverStep) bool { return x.Step == "confirmed" })
	})
	if pr := pollAnswer(t, w, old); pr.State.Epoch != e+1 || pr.State.Writer != tid || pr.Ready {
		t.Errorf("T's process that opened as a follower answers epoch %d naming %s and ready %v, want E + 1 naming T and not ready",
			pr.State.Epoch, pr.State.Writer, pr.Ready)
	}
	// The confirmed step is recorded just before the Offer writes W's state.
	// From then on that state names T, and W goes on answering visitors: a
	// page at once, and a write that comes only now is held like the first.
	waitFor(t, handoverBound, "a state on W that names T", func() bool { return !w.node.writerNow() })
	if got := visit(t, w, "GET", viewHost(w, c.site.ViewID), "/", "", nil).Code; got != http.StatusOK {
		t.Errorf("W answered a page %d after its Offer, want 200", got)
	}
	late := make(chan int, 1)
	go func() { late <- uploadVia(w, c.site.EditID, c.pw, "late.txt", writeBody("late.txt")) }()
	select {
	case got := <-code:
		t.Fatalf("W answered the held write %d while T ran as the follower it opened as", got)
	case got := <-late:
		t.Fatalf("W answered a write that came after its Offer %d while T ran as the follower it opened as", got)
	case <-time.After(time.Second):
	}
	writeHold(t, old.dir, "")
	for _, x := range []struct {
		name string
		code chan int
	}{{"the held write", code}, {"the write after the Offer", late}} {
		select {
		case got := <-x.code:
			if got != http.StatusOK {
				t.Fatalf("%s = %d, want 200", x.name, got)
			}
		case <-time.After(visitBound):
			t.Fatal(x.name + " was never answered")
		}
	}
	st := s.done(t, ch)
	if !slices.ContainsFunc(st.Steps, func(x HandoverStep) bool { return x.Step == "ready" }) {
		t.Errorf("W's steps %+v have no ready", st.Steps)
	}
	c.settle(t, time.Minute, func() string { return c.settled("node-f1", e+1) })
	for _, name := range []string{"held.txt", "late.txt"} {
		if got, ok := siteFile(c.node("node-f1").dir, c.site.ViewID, name); !ok || got != writeBody(name) {
			t.Errorf("T holds %s %q (%v), want the held write", name, got, ok)
		}
	}
	if strings.Contains(c.kitOf("node-f1").spec.logs.String(), "a forward reached a node that is not the writer") {
		t.Error("a forward reached T's process that opened as a follower")
	}
}

// holdLong replaces W's holdMax by 5 minutes (testHoldMax): a write W
// holds across T's restart must outlast that restart whatever the run's
// speed.
func holdLong(r *rig) {
	prev := r.writerOpts
	r.writerOpts = func(o *Options) {
		if prev != nil {
			prev(o)
		}
		o.testHoldMax = 5 * time.Minute
	}
}

// forwardUpload sends the forward of an upload of one file, name holding
// body, into the site editID, from the node from to the forward route of
// the node to over the cluster link, as from's forwarder does while its
// state names to the writer. It answers the status and the body; it never
// fails the test, so a goroutine may call it.
func forwardUpload(from, to *testNode, editID, pw, name, body string) (int, string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	form := "--b\r\nContent-Disposition: form-data; name=\"files\"; filename=\"" + name + "\"\r\n\r\n" + body + "\r\n--b--\r\n"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, NodeURL(to.node.Self().NodeID, forward.Path), strings.NewReader(form))
	if err != nil {
		return 0, err.Error()
	}
	req.Header.Set(forward.ClientIPHeader, visitorIP)
	req.Header.Set(forward.HostHeader, rigBase)
	req.Header.Set(forward.URIHeader, "/api/sites/"+editID+"/files")
	req.Header.Set("X-Edit-Password", pw)
	req.Header.Set("Content-Type", "multipart/form-data; boundary=b")
	resp, err := from.node.Client().Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// A follower's forward that reaches W between its Offer and T's ready is
// held by W's writer gate, as a local write is, and answered by T once T
// started again as the writer: not refused at W's intake. F still holds
// epoch E, so its forwarder addresses W.
func TestForwardReachingTheWriterAfterItsOfferWaitsForTheTarget(t *testing.T) {
	t.Parallel()
	c := bootRoles(t, 2, holdLong)
	e := c.epoch
	w, old, f := c.node("node-w"), c.node("node-f1"), c.node("node-f2")
	writeHold(t, old.dir, "committed")
	s, ch := c.switchTo(t, "node-f1", nil)
	skipDrain(t, s)
	waitHeld(t, old, "committed")
	// W's confirm waits on T's hold. Cut it: W sends it again, T's process
	// answers from the commit it holds, and W makes its Offer and waits for
	// T to answer ready.
	c.kitOf("node-f1").proxy.drop()
	// The step is recorded just before the Offer writes W's state, so the
	// wait is for both: confirmed, and a state that no longer names W.
	waitFor(t, handoverBound, "W's Offer", func() bool {
		return slices.ContainsFunc(w.node.HandoverStatus().Steps, func(x HandoverStep) bool { return x.Step == "confirmed" }) &&
			!w.node.writerNow()
	})
	type answer struct {
		code int
		body string
	}
	got := make(chan answer, 1)
	go func() {
		code, body := forwardUpload(f, w, c.site.EditID, c.pw, "forwarded.txt", writeBody("forwarded.txt"))
		got <- answer{code, body}
	}()
	select {
	case a := <-got:
		t.Fatalf("W answered the forward %d while T ran as the follower it opened as: %s", a.code, a.body)
	case <-time.After(time.Second):
	}
	writeHold(t, old.dir, "")
	select {
	case a := <-got:
		if a.code != http.StatusOK {
			t.Fatalf("the forward = %d %s, want 200", a.code, a.body)
		}
	case <-time.After(visitBound):
		t.Fatal("the forward was never answered")
	}
	st := s.done(t, ch)
	if !slices.ContainsFunc(st.Steps, func(x HandoverStep) bool { return x.Step == "ready" }) {
		t.Errorf("W's steps %+v have no ready", st.Steps)
	}
	c.settle(t, time.Minute, func() string { return c.settled("node-f1", e+1) })
	if body, ok := siteFile(c.node("node-f1").dir, c.site.ViewID, "forwarded.txt"); !ok || body != writeBody("forwarded.txt") {
		t.Errorf("T holds forwarded.txt %q (%v), want the forwarded write", body, ok)
	}
	if strings.Contains(c.kitOf("node-w").spec.logs.String(), "a forward reached a node that is not the writer") {
		t.Error("W's intake refused the forward")
	}
}

// forwardSoon is forwardUpload from from to to, failing the test unless it is
// answered within a second.
func forwardSoon(t *testing.T, from, to *testNode, editID, pw, name string) (int, string) {
	t.Helper()
	got := make(chan func() (int, string), 1)
	go func() {
		code, body := forwardUpload(from, to, editID, pw, name, writeBody(name))
		got <- func() (int, string) { return code, body }
	}()
	select {
	case a := <-got:
		return a()
	case <-time.After(time.Second):
		t.Fatalf("%s's forward was held, want it answered at once", from.node.Self().Name)
		return 0, ""
	}
}

// From holding on, W refuses the target's own forwards at once: T's notice
// is lost here, so T does not drain yet and still sends them. T's core
// answers its visitor 503 from that. Another follower's forward is held as
// before and reaches the new writer.
func TestForwardFromTheTargetIsRefusedWhileTheWriterHandsOver(t *testing.T) {
	t.Parallel()
	c := bootRoles(t, 2, holdLong, func(r *rig) {
		on := r.followerOpts
		r.followerOpts = func(o *Options) {
			on(o)
			o.noticeServe = func(w http.ResponseWriter, _ *http.Request) bool {
				writeError(w, http.StatusInternalServerError, codeInternal, "the notice failed here")
				return true
			}
		}
	})
	w, tn, f := c.node("node-w"), c.node("node-f1"), c.node("node-f2")
	writeHold(t, w.dir, "paused")
	s, ch := c.switchTo(t, "node-f1", nil)
	skipDrain(t, s)
	s.held(t, ch, "paused")

	code, body := forwardSoon(t, tn, w, c.site.EditID, c.pw, "from-target.txt")
	if code != http.StatusServiceUnavailable || !strings.Contains(body, codeNotReady) {
		t.Errorf("T's forwarded write = %d %s, want 503 %s", code, body, codeNotReady)
	}
	// What T's core is told, for a write and for a read.
	for _, method := range []string{http.MethodPost, http.MethodGet} {
		uri := "/api/sites/" + c.site.EditID
		req := httptest.NewRequest(method, "http://"+rigBase+uri, strings.NewReader("x"))
		rec := httptest.NewRecorder()
		err := tn.node.Forward(rec, req, ext.Forwarded{ClientIP: visitorIP, Host: rigBase, URI: uri})
		if !errors.Is(err, ext.ErrWriterUnreachable) || errors.Is(err, errDrainingForward) || rec.Body.Len() != 0 {
			t.Errorf("T's Forward of a %s = %v, wrote %q; want ErrWriterUnreachable from W", method, err, rec.Body)
		}
	}

	held := make(chan string, 1)
	go func() {
		code, body := forwardUpload(f, w, c.site.EditID, c.pw, "from-other.txt", writeBody("from-other.txt"))
		held <- fmt.Sprintf("%d %s", code, body)
	}()
	select {
	case a := <-held:
		t.Fatalf("W answered the other follower's forward during the hold: %s", a)
	case <-time.After(time.Second):
	}
	writeHold(t, w.dir, "")
	select {
	case a := <-held:
		if !strings.HasPrefix(a, "200 ") {
			t.Fatalf("the other follower's forward = %s, want 200", a)
		}
	case <-time.After(visitBound):
		t.Fatal("the other follower's forward was never answered")
	}
	s.done(t, ch)
	c.settle(t, time.Minute, func() string { return c.settled("node-f1", c.epoch+1) })
	dir := c.node("node-f1").dir
	if got, ok := siteFile(dir, c.site.ViewID, "from-other.txt"); !ok || got != writeBody("from-other.txt") {
		t.Errorf("T holds from-other.txt %q (%v), want the forwarded write", got, ok)
	}
	if _, ok := siteFile(dir, c.site.ViewID, "from-target.txt"); ok {
		t.Error("the refused write was applied")
	}
}

// Once a switchover aborted, the target's forwards go through again.
func TestForwardFromTheTargetGoesThroughAfterAnAbortedHandover(t *testing.T) {
	t.Parallel()
	c := bootRoles(t, 1, holdLong)
	w, tn := c.node("node-w"), c.node("node-f1")
	paused, fail := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(fail) })
	defer release()
	w.node.SetHandoverHooks(HandoverHooks{Pause: func(context.Context) error {
		close(paused)
		<-fail
		return errors.New("the projects stay up here")
	}})
	s, ch := c.switchTo(t, "node-f1", nil)
	select {
	case <-paused:
	case <-time.After(handoverBound):
		t.Fatal("the switch never paused the projects")
	}
	if code, body := forwardSoon(t, tn, w, c.site.EditID, c.pw, "during.txt"); code != http.StatusServiceUnavailable {
		t.Errorf("T's forward during the hold = %d %s, want 503", code, body)
	}
	release()
	if out := s.outcome(t, ch); !errors.Is(out.err, ErrSwitchAborted) {
		t.Fatalf("the switch = %+v, %v", out.st, out.err)
	}
	code, body := forwardUpload(tn, w, c.site.EditID, c.pw, "after.txt", writeBody("after.txt"))
	if code != http.StatusOK {
		t.Fatalf("T's forward after the abort = %d %s, want 200", code, body)
	}
}

// Writer() is false from holding on, and after done; the hits route
// answers 503 NOT_READY meanwhile, and 409 NOT_WRITER once W handed over.
func TestWriterFalseDuringAndAfterAHandover(t *testing.T) {
	t.Parallel()
	s := bootSwitch(t, switchOpts{})
	w, tn := s.w, s.tn
	if !w.node.Writer() {
		t.Fatal("Writer() = false before the switch")
	}
	writeHold(t, w.dir, "paused")
	ch := s.start(t, SwitchOptions{Force: true})
	s.held(t, ch, "paused")
	if w.node.Writer() {
		t.Error("Writer() = true during the hold")
	}
	requireAnswer(t, "hits during the hold", mustPost(t, tn, w, HitsPath, "{}"), http.StatusServiceUnavailable, codeNotReady)
	writeHold(t, w.dir, "")
	s.done(t, ch)
	if w.node.Writer() {
		t.Error("Writer() = true after done")
	}
	requireAnswer(t, "hits after done", mustPost(t, tn, w, HitsPath, "{}"), http.StatusConflict, codeNotWriter)
}

// Caddy's storage on W answers 503 NOT_READY from holding on.
func TestStorageFencedDuringAHandover(t *testing.T) {
	t.Parallel()
	s := bootSwitch(t, switchOpts{})
	w := s.w
	const k = "certificates/local/fence.test/fence.test.crt"
	writeHold(t, w.dir, "paused")
	ch := s.start(t, SwitchOptions{Force: true})
	s.held(t, ch, "paused")
	if rec := storageAt(t, w, "PUT", "store", url.Values{"key": {k}}, []byte("pem")); rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), codeNotReady) {
		t.Errorf("a store during the hold = %d %s", rec.Code, rec.Body)
	}
	if ok, _ := fileExists(filepath.Join(w.dir, "caddy", filepath.FromSlash(k))); ok {
		t.Error("the key was stored")
	}
	writeHold(t, w.dir, "")
	s.done(t, ch)
	if rec := storageAt(t, w, "PUT", "store", url.Values{"key": {k}}, []byte("pem")); rec.Code != http.StatusConflict {
		t.Errorf("a store after done = %d %s", rec.Code, rec.Body)
	}
}

// A switch request file runs the switch; its result, written to
// SwitchResultFile under the same id, says done with the new epoch and the
// pause, and W ends only once the CLI removed it.
func TestSwitchRequestFileRunsTheSwitch(t *testing.T) {
	t.Parallel()
	s := bootSwitch(t, switchOpts{})
	w := s.w
	e := mustState(t, w).Epoch
	var res SwitchResult
	// A refusal is asked again with a new request, as start does.
	for began := time.Now(); ; {
		id := ids.New()
		req := SwitchRequest{ID: id, Target: "node-f1", Force: true, At: s.clk.Now()}
		if err := withNodeLock(w.dir, func() error { return writeMarker(w.dir, SwitchRequestFile, req) }); err != nil {
			t.Fatal(err)
		}
		waitFor(t, 3*time.Minute, "the switch's result", func() bool {
			ok, err := readMarker(w.dir, SwitchResultFile, &res)
			return err == nil && ok && res.ID == id && (res.OK || res.Step == "aborted" || res.Step == "refused")
		})
		if res.Step != "refused" || time.Since(began) >= refusalRetry {
			break
		}
		t.Logf("the switch request was refused after %v; asked again: %s", time.Since(began).Round(time.Millisecond), res.Message)
		time.Sleep(200 * time.Millisecond)
	}
	if !res.OK || res.Step != "done" || res.Epoch != e+1 || res.PauseMS <= 0 {
		t.Fatalf("the result %+v\nW's log:\n%s", res, tail(w.logs.String()))
	}
	if ok, _ := fileExists(abs(w.dir, SwitchRequestFile)); ok {
		t.Error("the request was not taken")
	}
	requireRunning(t, w, time.Second)
	if _, err := takeMarker(w.dir, SwitchResultFile); err != nil {
		t.Fatal(err)
	}
	removed := time.Now()
	requireEnded(t, w, handoverBound)
	if took := time.Since(removed); took >= resultCollect {
		t.Errorf("W ended %v after the result was collected", took)
	}
}

// A request older than requestMaxAge is removed and never runs.
func TestOldSwitchRequestDropped(t *testing.T) {
	t.Parallel()
	s := bootSwitch(t, switchOpts{})
	w := s.w
	at := s.clk.Now().Add(-11 * time.Minute)
	req := SwitchRequest{ID: ids.New(), Target: "node-f1", Force: true, At: at}
	if err := withNodeLock(w.dir, func() error { return writeMarker(w.dir, SwitchRequestFile, req) }); err != nil {
		t.Fatal(err)
	}
	want := "cluster: a switch request from " + at.UTC().Format(time.RFC3339) + " is older than 10 minutes; dropped"
	waitFor(t, handoverBound, "the old request dropped", func() bool { return strings.Contains(w.logs.String(), want) })
	if ok, _ := fileExists(abs(w.dir, SwitchRequestFile)); ok {
		t.Error("the request is left")
	}
	if st := w.node.HandoverStatus(); st.ID != "" {
		t.Errorf("a switch ran: %+v", st)
	}
	if ok, _ := fileExists(abs(w.dir, SwitchResultFile)); ok {
		t.Error("a result was written")
	}
	if hasHandoverFile(t, w.dir) || !w.node.Writer() {
		t.Error("W is not the writer it was")
	}
}

// A writer whose provider has not set its hooks yet refuses every switch,
// the request file's included: the watcher starts in Boot, and a switch run
// then would pause no project and freeze no store. The request is taken
// and answered as refused, no step runs and no HandoverFile is written.
// Hooks set once, even with every field nil, open the gate.
func TestSwitchRefusedUntilTheHooksAreSet(t *testing.T) {
	t.Parallel()
	s := bootSwitch(t, switchOpts{noHooks: true})
	w := s.w
	const starting = "this node is still starting; try again in a moment"
	id := ids.New()
	req := SwitchRequest{ID: id, Target: "node-f1", Force: true, At: s.clk.Now()}
	if err := withNodeLock(w.dir, func() error { return writeMarker(w.dir, SwitchRequestFile, req) }); err != nil {
		t.Fatal(err)
	}
	var res SwitchResult
	waitFor(t, handoverBound, "the request's result", func() bool {
		ok, err := readMarker(w.dir, SwitchResultFile, &res)
		return err == nil && ok && res.ID == id
	})
	if res.OK || res.Step != "refused" || res.Message != starting {
		t.Fatalf("the result %+v, want refused with %q\nW's log:\n%s", res, starting, tail(w.logs.String()))
	}
	if ok, _ := fileExists(abs(w.dir, SwitchRequestFile)); ok {
		t.Error("the request was not taken")
	}
	if st := w.node.HandoverStatus(); st.ID != "" || len(st.Steps) != 0 {
		t.Errorf("a switch ran: %+v", st)
	}
	if hasHandoverFile(t, w.dir) {
		t.Error("HandoverFile written")
	}
	if !w.node.Writer() || mustState(t, w).Writer != w.node.Self().NodeID {
		t.Error("W is not the writer it was")
	}
	// StartSwitch, the console's way in, refuses the same.
	_, err := w.node.StartSwitch("node-f1", SwitchOptions{Force: true})
	var ref *switchRefusal
	if !errors.Is(err, ErrSwitchRefused) || !errors.As(err, &ref) || ref.reason != starting {
		t.Fatalf("StartSwitch = %v, want the refusal %q", err, starting)
	}
	// Hooks set with every field nil open the gate: the next refusal is the
	// checks'.
	w.node.SetHandoverHooks(HandoverHooks{})
	if _, err := w.node.StartSwitch("node-x", SwitchOptions{Force: true}); !errors.As(err, &ref) || ref.reason != `no member is named "node-x"` {
		t.Fatalf("StartSwitch once the hooks are set = %v, want the checks' refusal", err)
	}
	if st := w.node.HandoverStatus(); st.ID != "" {
		t.Errorf("a switch ran: %+v", st)
	}
}

// A request that does not parse is taken in the same hold of the node lock
// that read it, never runs, and is answered as refused when its id can
// be read; one whose removal may not be durable (takeMarkerInto's (true,
// err)) never runs either and is answered the same way, with a warning.
func TestSwitchRequestThatCannotRun(t *testing.T) {
	t.Parallel()
	s := bootSwitch(t, switchOpts{quiet: true})
	w := s.w
	result := func(id string) (SwitchResult, bool) {
		var res SwitchResult
		ok, err := readMarker(w.dir, SwitchResultFile, &res)
		return res, err == nil && ok && res.ID == id
	}
	requireNoSwitch := func(what string) {
		t.Helper()
		if st := w.node.HandoverStatus(); st.ID != "" {
			t.Errorf("%s: a switch ran: %+v", what, st)
		}
		if hasHandoverFile(t, w.dir) || !w.node.Writer() {
			t.Errorf("%s: W is not the writer it was", what)
		}
	}

	// A bad time: the id is read, the request taken and answered refused.
	id := ids.New()
	if err := withNodeLock(w.dir, func() error {
		return writeDurable(abs(w.dir, SwitchRequestFile), []byte(`{"id":"`+id+`","target":"node-f1","force":true,"at":"yesterday"}`))
	}); err != nil {
		t.Fatal(err)
	}
	var res SwitchResult
	waitFor(t, handoverBound, "the refusal of the request that does not parse", func() bool {
		var ok bool
		res, ok = result(id)
		return ok
	})
	if res.OK || res.Step != "refused" || !strings.Contains(res.Message, "does not parse") || res.Epoch != 0 {
		t.Errorf("the result %+v", res)
	}
	if ok, _ := fileExists(abs(w.dir, SwitchRequestFile)); ok {
		t.Error("the request is left")
	}
	if !strings.Contains(w.logs.String(), "a switch request that does not parse is removed") {
		t.Error("W's log does not warn of the request")
	}
	requireNoSwitch("a bad time")

	// Not JSON at all: removed, and no result, since nothing names the CLI.
	if _, err := takeMarker(w.dir, SwitchResultFile); err != nil {
		t.Fatal(err)
	}
	if err := withNodeLock(w.dir, func() error { return writeDurable(abs(w.dir, SwitchRequestFile), []byte("{not json")) }); err != nil {
		t.Fatal(err)
	}
	waitFor(t, handoverBound, "the request that is not JSON removed", func() bool {
		ok, err := fileExists(abs(w.dir, SwitchRequestFile))
		return err == nil && !ok
	})
	time.Sleep(2 * switchWatchEvery)
	if ok, _ := fileExists(abs(w.dir, SwitchResultFile)); ok {
		t.Error("a result was written for a request without an id")
	}
	requireNoSwitch("not JSON")

	// Taken, but its removal may not be durable.
	id = ids.New()
	w.node.handleSwitchRequest(SwitchRequest{ID: id, Target: "node-f1", Force: true, At: s.clk.Now()}, true, nil, errors.New("sync failed"))
	res, ok := result(id)
	if !ok || res.OK || res.Step != "refused" || !strings.Contains(res.Message, "may not be durable") {
		t.Errorf("the result %+v (%v)", res, ok)
	}
	if !strings.Contains(w.logs.String(), "its removal may not be durable; it does not run") {
		t.Error("W's log does not warn of the removal")
	}
	requireNoSwitch("a removal that may not be durable")

	// Read failed, nothing taken: nothing is answered, and it is read again.
	if _, err := takeMarker(w.dir, SwitchResultFile); err != nil {
		t.Fatal(err)
	}
	w.node.handleSwitchRequest(SwitchRequest{}, false, nil, errors.New("access denied"))
	if ok, _ := fileExists(abs(w.dir, SwitchResultFile)); ok {
		t.Error("a result was written for a request that was not taken")
	}
	requireNoSwitch("a read that failed")
}

// uploadOut is a streamed upload's answer.
type uploadOut struct {
	code int
	body string
	err  error
}

// streamUpload uploads name to the site editID on the base domain at addr,
// sending a byte of the file every 100 ms until finish is closed, then the
// rest at once; it answers the status and body.
func streamUpload(addr, editID, pw, name string, finish <-chan struct{}) <-chan uploadOut {
	out := make(chan uploadOut, 1)
	go func() {
		c, err := net.DialTimeout("tcp", addr, 5*time.Second)
		if err != nil {
			out <- uploadOut{err: err}
			return
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(5 * time.Minute))
		const size = 64 << 10
		pre := "--b\r\nContent-Disposition: form-data; name=\"files\"; filename=\"" + name + "\"\r\nContent-Type: text/plain\r\n\r\n"
		end := "\r\n--b--\r\n"
		head := "POST /api/sites/" + editID + "/files HTTP/1.1\r\nHost: " + rigBase + "\r\nX-Edit-Password: " + pw +
			"\r\nContent-Type: multipart/form-data; boundary=b\r\nContent-Length: " + fmt.Sprint(len(pre)+size+len(end)) + "\r\n\r\n" + pre
		if _, err := io.WriteString(c, head); err != nil {
			out <- uploadOut{err: err}
			return
		}
		sent := 0
		tick := time.NewTicker(100 * time.Millisecond)
	trickle:
		for sent < size-1 {
			select {
			case <-finish:
				break trickle
			case <-tick.C:
				if _, err := c.Write([]byte("x")); err != nil {
					tick.Stop()
					out <- uploadOut{err: err}
					return
				}
				sent++
			}
		}
		tick.Stop()
		if _, err := io.WriteString(c, strings.Repeat("x", size-sent)+end); err != nil {
			out <- uploadOut{err: err}
			return
		}
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			out <- uploadOut{err: err}
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		out <- uploadOut{code: resp.StatusCode, body: string(b)}
	}()
	return out
}

// An upload through W's API that streams for longer than
// drainMax and FollowerDrainMax is cut cleanly. While its body still
// streams, the cut frees the site lock and removes the temp file (without
// it, the upload would hold both until its body ended); the switch is done
// (no MOVED); the upload is answered 5xx; and neither W nor T holds the file
// or a temp of it.
func TestSwitchCutsALongUploadCleanly(t *testing.T) {
	t.Parallel()
	s := bootSwitch(t, switchOpts{})
	w, tn := s.w, s.tn
	site, pw := newSite(t, s.root.Store, "<p>upload</p>")
	waitSynced(t, w, tn, 2*time.Minute)
	finish := make(chan struct{})
	var finished sync.Once
	end := func() { finished.Do(func() { close(finish) }) }
	addr := publicListener(t, w, 5*time.Minute)
	// Runs before the listener's Close (cleanups run last first): a test
	// that failed ends the upload's body rather than wait for the listener's
	// read timeout.
	t.Cleanup(end)
	up := streamUpload(addr, site.EditID, pw, "slow.txt", finish)
	waitFor(t, handoverBound, "the upload admitted", func() bool {
		w.node.sw.mu.Lock()
		defer w.node.sw.mu.Unlock()
		return w.node.sw.admitted == 1
	})
	writeHold(t, w.dir, "paused")
	ch := s.start(t, SwitchOptions{Force: true})
	s.held(t, ch, "paused")
	s.clk.off.Add(int64(drainLead))
	writeHold(t, w.dir, "")
	s.advanceUntilFrozen(t, drainMax)
	// The body still trickles (end has not run): only the cut frees the
	// site lock, once the store's drain (FollowerDrainMax) ended.
	locked := make(chan error, 1)
	go func() {
		_, err := s.root.Store.ReadUnit(store.SiteUnit(site.ViewID), func() error { return nil })
		locked <- err
	}()
	select {
	case err := <-locked:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * handoverBound):
		t.Fatalf("the site lock is still held while the upload's body streams: the freeze did not cut it\nW's log:\n%s", tail(w.logs.String()))
	}
	rel, err := filepath.Rel(w.dir, site.FilesDir())
	if err != nil {
		t.Fatal(err)
	}
	holdsUpload := func(dir string) {
		t.Helper()
		ents, err := os.ReadDir(filepath.Join(dir, rel))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range ents {
			if strings.HasPrefix(e.Name(), "slow.txt") {
				t.Errorf("%s holds %s", dir, e.Name())
			}
		}
	}
	holdsUpload(w.dir) // the temp file went with the cut, while the body streams
	s.done(t, ch)
	// The API drains the part it refused (multipart.Part.Close), so the
	// answer comes once the body ended.
	end()
	var res uploadOut
	select {
	case res = <-up:
	case <-time.After(handoverBound):
		t.Fatal("the upload was never answered")
	}
	if res.err != nil || res.code < 500 {
		t.Errorf("the upload = %d %s (%v), want a 5xx", res.code, res.body, res.err)
	}
	for _, dir := range []string{w.dir, tn.dir} {
		holdsUpload(dir)
	}
	if strings.Contains(w.logs.String(), codeMoved) {
		t.Error("W's log names MOVED")
	}
	// The cut upload left no record after N: W's journal of E ends at the
	// position T took the epoch at. A record after N (the upload's, or any)
	// is what W's follower start sets aside.
	w.stop()
	st := mustState(t, tn)
	e := st.Epoch - 1
	cut, ok := st.TakenAt(e)
	if !ok {
		t.Fatalf("T's state holds no position epoch %d was taken at: %+v", e, st.History)
	}
	jdir := abs(w.dir, units.JournalDir)
	recs, torn, err := journal.ReadEpoch(jdir, e)
	if err != nil || len(recs) == 0 || len(torn) != 0 {
		t.Fatalf("W's journal of epoch %d: %v, torn %v, %v", e, recs, torn, err)
	}
	for _, r := range recs {
		if r.Seq > cut {
			t.Errorf("W's journal holds %s at %d, after the cut at %d", r.Unit, r.Seq, cut)
		}
	}
	f := bootNode(t, w.dir, w.addr, Options{PollEvery: time.Second, Version: "1.2.3"})
	if !f.node.Follower() {
		t.Fatal("W started again as the writer")
	}
	// Nothing is set aside after a planned switch: not the upload's site,
	// and not the enabled container sites either, which the switch paused
	// before the freeze.
	list, _, err := ListSetAside(w.dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 0 {
		t.Errorf("W set aside %+v after a planned switch", list)
	}
	// The set-aside ran: the epoch's segments are gone.
	if ep, err := journal.Epochs(jdir); err != nil || len(ep) != 0 {
		t.Errorf("W's journal holds epochs %v (%v) after its follower start", ep, err)
	}
	if !f.node.FormerWriter() {
		t.Error("W's follower start does not know it was the writer")
	}
}
