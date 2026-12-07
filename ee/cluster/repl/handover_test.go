//go:build ee

package repl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/storetest"
)

// Replication across a planned handover: a follower at exactly
// the handover position continues into the new writer's epoch, a
// switchover's target catches up exactly, only a reset's run and a
// catch-up ask for a walk past a position, and a new writer finishes a
// staged apply.

// --- the rig's handover ----------------------------------------------------------

// setStart makes the follower's EpochStart answer from for epoch, as the
// state's history does for a switchover's epoch; ok false is another kind's
// epoch (a promotion's).
func (r *frig) setStart(epoch uint64, from journal.Position, ok bool) {
	fn := func(e uint64) (journal.Position, bool) {
		if ok && e == epoch {
			return from, true
		}
		return journal.Position{}, false
	}
	r.start.Store(&fn)
}

// openJournal gives the writer a new journal at epoch in a folder of its
// own, so its first record is seq 1 (the tests here name exact positions),
// and serves it: a new boot. before runs once the stores' changes go to the
// new journal and before the writer answers anyone. The caller closed the
// journal before.
func (r *frig) openJournal(epoch uint64, before func()) (*journal.Journal, error) {
	j, err := journal.Open(filepath.Join(r.t.TempDir(), "journal"), epoch, r.o.journal)
	if err != nil {
		return nil, err
	}
	r.j = j
	r.root.Store.OnUnitChanged(j.Mark)
	r.root.Accounts.OnChange(j.Mark)
	r.root.Owner.OnChange(j.Mark)
	if before != nil {
		before()
	}
	r.startWriter()
	return j, nil
}

// switchover is a planned handover as a follower sees it: the old writer's
// journal closes, this node adopts epoch, and a new writer serves the same
// data with a new journal and boot (openJournal, before as there).
func (r *frig) switchover(epoch uint64, before func()) *journal.Journal {
	r.t.Helper()
	mustDo(r.t, r.j.Close())
	r.fEpoch.Store(epoch)
	j, err := r.openJournal(epoch, before)
	mustDo(r.t, err)
	return j
}

// padTo marks one unit a record until the writer's head is seq. The index
// units it names exist on neither side: applying them changes nothing.
func (r *frig) padTo(seq uint64) {
	r.t.Helper()
	for h := r.flushHead(); h < seq; h = r.flushHead() {
		r.j.Mark(fmt.Sprintf("index/edit-index/pad%04d", h+1), true)
	}
	if h := r.flushHead(); h != seq {
		r.t.Fatalf("the writer's head is %d, not %d", h, seq)
	}
}

// atEpoch3 is a follower, its Run running, that applied every record of
// epoch 3 up to seq, the writer's head, with nothing pending.
func atEpoch3(t *testing.T, seq uint64, hook func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error)) *frig {
	t.Helper()
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour, wEpoch: 3})
	mustDo(t, r.j.Close())
	_, err := r.openJournal(3, nil)
	mustDo(t, err)
	r.caller.setHook(hook)
	r.runSynced()
	r.padTo(seq)
	r.waitApplied("the records of epoch 3")
	if p := r.f.Progress(); p.Applied != (journal.Position{Epoch: 3, Seq: seq}) || len(p.Pending) != 0 || !p.Reconciled {
		t.Fatalf("not at 3.%d with nothing pending: %+v", seq, p)
	}
	return r
}

// book is the follower's own bookkeeping.
type book struct {
	cursor                   journal.Position
	boot                     string
	resetGen                 uint64
	due, dueStored, startDue bool
}

func (f *Follower) book() book {
	f.mu.Lock()
	defer f.mu.Unlock()
	return book{cursor: f.cursor, boot: f.boot, resetGen: f.resetGen, due: f.due, dueStored: f.dueStored, startDue: f.startDue}
}

// record sends the follower's requests through inner (nil: as they are)
// and records, from now on, the min of every digests request the writer
// answered ("" for none; one inner failed is no walk) and the units of the
// first journal answer of each epoch.
type recorder struct {
	mu    sync.Mutex
	mins  []string
	first map[uint64][]string
}

func (r *frig) record(inner func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error)) *recorder {
	rec := &recorder{first: map[uint64][]string{}}
	r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		var resp *http.Response
		var err error
		if inner != nil {
			resp, err = inner(req, real)
		} else {
			resp, err = real()
		}
		if req.URL.Path == DigestsPath && err == nil && resp.StatusCode == http.StatusOK {
			rec.mu.Lock()
			rec.mins = append(rec.mins, req.URL.Query().Get("min"))
			rec.mu.Unlock()
		}
		if err != nil || req.URL.Path != JournalPath || resp.StatusCode != http.StatusOK {
			return resp, err
		}
		return rewriteJSON(resp, func(a *JournalAnswer) {
			rec.mu.Lock()
			defer rec.mu.Unlock()
			if _, seen := rec.first[a.Epoch]; !seen {
				rec.first[a.Epoch] = append([]string{}, unitsOf(a.Records)...)
			}
		}), nil
	})
	return rec
}

func (rec *recorder) digestMins() []string {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return slices.Clone(rec.mins)
}

func (rec *recorder) firstUnits(epoch uint64) ([]string, bool) {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	u, ok := rec.first[epoch]
	return u, ok
}

// watchReconciled samples Reconciled until the test ends, and reports
// whether it was ever false.
func watchReconciled(t *testing.T, f *Follower) (everFalse func() bool) {
	var saw atomic.Bool
	done := make(chan struct{})
	go func() {
		tick := time.NewTicker(2 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				if !f.Progress().Reconciled {
					saw.Store(true)
				}
			}
		}
	}()
	t.Cleanup(func() { close(done) })
	return saw.Load
}

// through makes hook the follower's and returns once a long poll went
// through it: the poll parked before, which the hook cannot see, ends with
// a record (store.UnitReports).
func (r *frig) through(hook func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error)) {
	r.t.Helper()
	var polls atomic.Int32
	r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		if req.URL.Path == JournalPath && req.URL.Query().Get("wait") != "0s" {
			polls.Add(1)
		}
		return hook(req, real)
	})
	r.j.Mark(store.UnitReports, true)
	r.flushHead()
	waitUntil(r.t, 30*time.Second, "a long poll through the hook", func() bool { return polls.Load() > 0 })
}

// names reports whether a journal answer of epoch carries a record of
// unit, and gives the answer back with its body.
func names(resp *http.Response, epoch uint64, unit string) (*http.Response, bool) {
	var hit bool
	resp = rewriteJSON(resp, func(a *JournalAnswer) { hit = a.Epoch == epoch && slices.Contains(unitsOf(a.Records), unit) })
	return resp, hit
}

// lost answers a journal answer as a journal that pruned its records does:
// a 410 with the answer's head and boot, and no records.
func lost(resp *http.Response) *http.Response {
	resp.StatusCode = http.StatusGone
	return rewriteJSON(resp, func(g *goneAnswer) { g.Error, g.Records, g.Next = CodeReconcile, nil, 0 })
}

// errNoDigests is a hook's failure of a digests request, as a writer out
// of reach gives.
var errNoDigests = errors.New("the writer's digests are out of reach")

// digestsAsked reports whether req asks for digests with a min that starts
// with prefix ("" for none, asked exactly).
func digestsAsked(req *http.Request, prefix string) bool {
	if req.URL.Path != DigestsPath {
		return false
	}
	min := req.URL.Query().Get("min")
	if prefix == "" {
		return min == ""
	}
	return strings.HasPrefix(min, prefix)
}

// waiting is a context that says when it is first waited on: CatchUp has
// then taken the reset generation it works in and looked at the cursor.
type waiting struct {
	context.Context
	once    sync.Once
	waiting chan struct{}
}

func waitingOn(ctx context.Context) *waiting {
	return &waiting{Context: ctx, waiting: make(chan struct{})}
}

func (w *waiting) Done() <-chan struct{} {
	w.once.Do(func() { close(w.waiting) })
	return w.Context.Done()
}

// waitedOn waits until CatchUp, called with w, waits.
func (w *waiting) waitedOn(t *testing.T) {
	t.Helper()
	select {
	case <-w.waiting:
	case <-time.After(30 * time.Second):
		t.Fatal("CatchUp did not wait")
	}
}

// --- continuity ----------------------------------------------------------

// A follower at exactly the switchover's position, with nothing pending,
// continues into the new writer's epoch: no reset, Reconciled throughout,
// the cursor at the new epoch's start, the new writer's boot taken as it
// is, and one reconciliation that keeps the cursor (its digests come from
// any walk). The new writer's first record comes from its journal: a
// reset would have skipped it, and its run counted the change as one the
// journal had not named.
func TestContinueAcrossASwitchoverKeepsRotation(t *testing.T) {
	t.Parallel()
	r := atEpoch3(t, 41, nil)
	before := r.f.book()
	everFalse := watchReconciled(t, r.f)
	rec := r.record(nil)
	last := r.f.Progress().LastReconcile
	plain := r.site("plain")
	r.setStart(4, journal.Position{Epoch: 3, Seq: 41}, true)
	j4 := r.switchover(4, func() {
		// The new writer's first change, recorded before it answers anyone.
		mustDo(t, r.root.Store.SaveFile(plain, "after-switch.txt", strings.NewReader("epoch 4")))
		mustDo(t, r.j.Flush())
	})
	head := r.flushHead()
	if head == 0 {
		t.Fatal("the new writer recorded nothing")
	}
	waitUntil(t, 30*time.Second, "the new writer's change applied and one reconciliation run", func() bool {
		p := r.f.Progress()
		return p.WriterBoot == j4.Boot() && p.Applied == (journal.Position{Epoch: 4, Seq: head}) && len(p.Pending) == 0 &&
			p.LastReconcile.After(last) && len(r.diff()) == 0
	})
	after := r.f.book()
	if after.resetGen != before.resetGen {
		t.Errorf("the follower reset: generation %d -> %d", before.resetGen, after.resetGen)
	}
	if p := r.f.Progress(); everFalse() || !p.Reconciled || !p.ReconcileClean {
		t.Errorf("Reconciled did not hold (ever false: %v): %+v", everFalse(), p)
	}
	if after.boot != j4.Boot() || after.due || after.dueStored {
		t.Errorf("after the switch: %+v, the new writer's boot %s", after, j4.Boot())
	}
	if got := rec.digestMins(); len(got) != 1 || got[0] != "" {
		t.Errorf("digests requests since the switch (min): %q; want one, the kept cursor's, without min", got)
	}
	if got, ok := rec.firstUnits(4); !ok || !slices.Contains(got, store.SiteUnit(plain.ViewID)) {
		t.Errorf("the new writer's first answer carried %q (%v); want its record of %s", got, ok, store.SiteUnit(plain.ViewID))
	}
	if q := r.f.lastQueued(); q != 0 {
		t.Errorf("the reconciliation queued %d units the journal had not named", q)
	}
	if s, ok := readApplied(r.fdir); !ok || s.Epoch != 4 || s.ReconcileDue {
		t.Errorf("applied.json after the switch: %+v (read: %v)", s, ok)
	}
}

// The epoch moves on between the cursor's read and the journal call: the new
// writer answers the old epoch's position with a 410. The follower still
// continues, from that answer's boot and head, without a reset.
func TestContinueWhenTheEpochMovesDuringAPoll(t *testing.T) {
	t.Parallel()
	r := atEpoch3(t, 41, nil)
	before := r.f.book()
	last := r.f.Progress().LastReconcile
	var armed atomic.Bool
	j4c := make(chan *journal.Journal, 1)
	r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		if req.URL.Path == JournalPath && req.URL.Query().Get("after") == "3.41" && armed.CompareAndSwap(true, false) {
			r.setStart(4, journal.Position{Epoch: 3, Seq: 41}, true)
			r.fEpoch.Store(4)
			j, err := r.openJournal(4, nil)
			if err != nil {
				t.Error(err)
				return nil, err
			}
			j4c <- j
		}
		return real()
	})
	armed.Store(true)
	mustDo(t, r.j.Close()) // the parked poll ends; the next one, after 3.41, meets the hook
	var j4 *journal.Journal
	select {
	case j4 = <-j4c:
	case <-time.After(30 * time.Second):
		t.Fatal("no poll after 3.41 reached the hook")
	}
	waitUntil(t, 30*time.Second, "the new writer's boot and a reconciliation", func() bool {
		p := r.f.Progress()
		return p.WriterBoot == j4.Boot() && p.Applied.Epoch == 4 && p.LastReconcile.After(last) && p.Reconciled
	})
	if after := r.f.book(); after.resetGen != before.resetGen || after.boot != j4.Boot() || after.cursor.Epoch != 4 {
		t.Fatalf("before %+v, after %+v, the new writer's boot %s", before, after, j4.Boot())
	}
}

// NewFollower continues from units.AppliedFile the same way: at exactly the
// switchover's position the follower starts at the new epoch's start, with
// nothing due, and takes the new writer's boot as it is.
func TestContinueFromAppliedFile(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour, wEpoch: 4})
	mustDo(t, r.f.Close())
	mustDo(t, writeApplied(r.fdir, appliedState{Epoch: 3, Seq: 41, Boot: "boot-of-epoch-3"}))
	r.setStart(4, journal.Position{Epoch: 3, Seq: 41}, true)
	f := r.newFollower()
	r.f = f
	if b := f.book(); b.cursor != (journal.Position{Epoch: 4}) || b.boot != "" || b.due || b.dueStored || !b.startDue {
		t.Fatalf("NewFollower: %+v; want the cursor at 4.0, no boot, nothing due, a start run owed", b)
	}
	if p := f.Progress(); p.Applied != (journal.Position{Epoch: 4}) {
		t.Fatalf("applied %v, want 4.0", p.Applied)
	}
	// The new writer's first answer is taken as it is, and the start run
	// brings the rest (this follower's folder holds nothing yet).
	r.run(f)
	waitUntil(t, 30*time.Second, "the start reconciliation", func() bool { return f.Progress().Reconciled && len(r.diff()) == 0 })
	if b := f.book(); b.resetGen != 0 || b.boot != r.j.Boot() {
		t.Fatalf("after the first answers: %+v; want no reset and the writer's boot %s", b, r.j.Boot())
	}
}

// requireReset moves the epoch to 4, with its start as given, and requires
// the follower to reset: a new reset generation, the cursor at the new
// writer's head, and that reset's digests walked at or past it.
func requireReset(t *testing.T, r *frig, from journal.Position, ok bool, inner func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error)) {
	t.Helper()
	before := r.f.book()
	rec := r.record(inner)
	r.setStart(4, from, ok)
	r.switchover(4, nil)
	waitUntil(t, 30*time.Second, "a reset into epoch 4", func() bool {
		b := r.f.book()
		return b.resetGen > before.resetGen && b.cursor == (journal.Position{Epoch: 4})
	})
	waitUntil(t, 30*time.Second, "the reset's digests", func() bool { return len(rec.digestMins()) > 0 })
	if got := rec.digestMins(); got[0] != "4.0" {
		t.Fatalf("the reset's digests asked with min %q, want 4.0", got[0])
	}
}

// requireDueFromFile writes units.AppliedFile at applied, with its
// ReconcileDue as given, makes epoch 4's start as given, and requires
// NewFollower to owe a reset.
func requireDueFromFile(t *testing.T, applied journal.Position, reconcileDue bool, from journal.Position, ok bool) {
	t.Helper()
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour, wEpoch: 4})
	mustDo(t, r.f.Close())
	mustDo(t, writeApplied(r.fdir, appliedState{Epoch: applied.Epoch, Seq: applied.Seq, Boot: "boot-of-epoch-3", ReconcileDue: reconcileDue}))
	r.setStart(4, from, ok)
	if b := r.newFollower().book(); !b.due || !b.dueStored || b.startDue || b.cursor != applied {
		t.Fatalf("NewFollower at %v, epoch 4 begun at %v (%v): %+v; want a reset due", applied, from, ok, b)
	}
}

// Behind the switchover's position: a reset, at run time and from the file.
func TestContinueRefusedWhenBehind(t *testing.T) {
	t.Parallel()
	t.Run("running", func(t *testing.T) {
		t.Parallel()
		requireReset(t, atEpoch3(t, 40, nil), journal.Position{Epoch: 3, Seq: 41}, true, nil)
	})
	t.Run("from the applied file", func(t *testing.T) {
		t.Parallel()
		requireDueFromFile(t, journal.Position{Epoch: 3, Seq: 40}, false, journal.Position{Epoch: 3, Seq: 41}, true)
	})
}

// An epoch that is no switchover's (a promotion: EpochStart answers false):
// a reset, at run time and from the file.
func TestContinueRefusedForAPromotion(t *testing.T) {
	t.Parallel()
	t.Run("running", func(t *testing.T) {
		t.Parallel()
		requireReset(t, atEpoch3(t, 41, nil), journal.Position{Epoch: 3, Seq: 41}, false, nil)
	})
	t.Run("from the applied file", func(t *testing.T) {
		t.Parallel()
		requireDueFromFile(t, journal.Position{Epoch: 3, Seq: 41}, false, journal.Position{Epoch: 3, Seq: 41}, false)
	})
}

// The cursor at the switchover's position, but a unit of seq 39 still
// pending: a reset.
func TestContinueRefusedWithPending(t *testing.T) {
	t.Parallel()
	const stuck = "index/edit-index/stuck"
	failStuck := func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		if req.URL.Path == ManifestPath && req.URL.Query().Get("unit") == stuck {
			return synthetic(http.StatusServiceUnavailable, CodeNotReady), nil
		}
		return real()
	}
	r := atEpoch3(t, 38, failStuck)
	r.j.Mark(stuck, true)
	if h := r.flushHead(); h != 39 {
		t.Fatalf("the stuck unit's record is %d, not 39", h)
	}
	r.padTo(41)
	waitUntil(t, 30*time.Second, "the cursor at 3.41, the unit of 39 pending", func() bool {
		u, ok := pendingOf(r.f, stuck)
		return ok && u.Seq == 39 && r.f.book().cursor == (journal.Position{Epoch: 3, Seq: 41})
	})
	requireReset(t, r, journal.Position{Epoch: 3, Seq: 41}, true, failStuck)
}

// A reconciliation still owed: a reset, though the position is exactly the
// switchover's and nothing is pending. From the file it is ReconcileDue; at
// run time a reset's run that has not finished (Reconciled false,
// ReconcileDue set) or a start run that has not (Reconciled false alone).
func TestContinueRefusedWhileAReconciliationIsOwed(t *testing.T) {
	t.Parallel()
	n := journal.Position{Epoch: 3, Seq: 41}
	t.Run("from the applied file", func(t *testing.T) {
		t.Parallel()
		requireDueFromFile(t, n, true, n, true)
	})
	t.Run("a reset's run", func(t *testing.T) {
		t.Parallel()
		r := atEpoch3(t, 41, nil)
		var lose atomic.Bool
		// The reset's run asks with a min of epoch 3 (the new writer's
		// asks with 4.0).
		hook := func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
			if digestsAsked(req, "3.") {
				return nil, errNoDigests
			}
			resp, err := real()
			if err == nil && resp.StatusCode == http.StatusOK && req.URL.Path == JournalPath && lose.CompareAndSwap(true, false) {
				return lost(resp), nil
			}
			return resp, err
		}
		r.through(hook)
		before := r.f.book()
		lose.Store(true)
		r.j.Mark("index/edit-index/lost", true)
		head := r.flushHead()
		at := journal.Position{Epoch: 3, Seq: head}
		waitUntil(t, 30*time.Second, "a reset whose run cannot get its digests", func() bool {
			b := r.f.book()
			return b.resetGen > before.resetGen && b.cursor == at && b.dueStored && !r.f.Progress().Reconciled
		})
		requireReset(t, r, at, true, hook)
	})
	t.Run("the start run", func(t *testing.T) {
		t.Parallel()
		r := newFrig(t, frigOpts{reconcile: 24 * time.Hour, wEpoch: 3})
		mustDo(t, r.f.Close())
		at := journal.Position{Epoch: 3, Seq: r.flushHead()}
		mustDo(t, writeApplied(r.fdir, appliedState{Epoch: at.Epoch, Seq: at.Seq, Boot: r.j.Boot()}))
		// The start run asks without min (the new writer's reset asks with
		// 4.0).
		hook := func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
			if digestsAsked(req, "") {
				return nil, errNoDigests
			}
			return real()
		}
		r.caller.setHook(hook)
		f := r.newFollower()
		r.f = f
		if b := f.book(); b.cursor != at || b.due || b.dueStored || !b.startDue {
			t.Fatalf("NewFollower: %+v; want the cursor at %v, nothing owed but a start run", b, at)
		}
		r.run(f)
		waitUntil(t, 30*time.Second, "the start run trying its digests", func() bool { return r.caller.calls(DigestsPath) > 0 })
		if p := f.Progress(); p.Reconciled {
			t.Fatalf("reconciled without digests: %+v", p)
		}
		requireReset(t, r, at, true, hook)
	})
}

// The continuity rule at run time, condition by condition (crossLocked): with every one
// holding the follower continues, and any one failing alone owes the
// reset. A reconciliation owed while Reconciled holds does not occur at run
// time (a reset clears Reconciled until the run that settles it clears
// both); its row keeps that guard all the same.
func TestContinuityNeedsEveryCondition(t *testing.T) {
	t.Parallel()
	n := journal.Position{Epoch: 3, Seq: 41}
	rows := []struct {
		name string
		edit func(f *Follower)
		ok   bool // epoch 4 is a switchover's, begun at n
		want bool
	}{
		{"every condition holds", func(*Follower) {}, true, true},
		{"a unit pending", func(f *Follower) { f.pending["index/edit-index/x"] = &pend{} }, true, false},
		{"a reset due", func(f *Follower) { f.due = true }, true, false},
		{"a reconciliation owed", func(f *Follower) { f.dueStored = true }, true, false},
		{"not reconciled", func(f *Follower) { f.reconciled = false }, true, false},
		{"behind the start", func(f *Follower) { f.cursor.Seq-- }, true, false},
		{"ahead of the start", func(f *Follower) { f.cursor.Seq++ }, true, false},
		{"another kind's epoch", func(*Follower) {}, false, false},
	}
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour, wEpoch: 3})
	f := r.f
	for _, row := range rows {
		r.setStart(4, n, row.ok)
		f.mu.Lock()
		f.cursor, f.boot, f.startDue = n, "boot-of-epoch-3", false
		f.due, f.dueStored, f.reconciled = false, false, true
		clear(f.pending)
		row.edit(f)
		continued, _ := f.crossLocked(4)
		b := book{cursor: f.cursor, boot: f.boot, due: f.due, dueStored: f.dueStored, startDue: f.startDue}
		f.mu.Unlock()
		switch {
		case continued != row.want:
			t.Errorf("%s: continued %v, want %v", row.name, continued, row.want)
		case row.want && (b.cursor != journal.Position{Epoch: 4} || b.boot != "" || !b.startDue || b.due || b.dueStored):
			t.Errorf("%s: after continuing %+v", row.name, b)
		case !row.want && (!b.due || !b.dueStored):
			t.Errorf("%s: refused, but no reset owed: %+v", row.name, b)
		}
	}
}

// --- what settles a reset ----------------------------------------------------

// A reset's reconciliation stays owed until a run whose
// digests were walked at or past its H finished. The reset's own run here
// cannot get its digests and backs off; the periodic runs inside that
// backoff take the writer's walk cached before H (the writer walks nothing
// meanwhile, and the lock the lost record named does not arrive), and
// settle nothing: Reconciled stays false and ReconcileDue stays set, in
// applied.json too. A switchover at exactly the cursor then resets instead
// of continuing, and that reset's walk brings the lock.
//
// The setup provokes one interleaving: the follower holds nothing of the
// site at the lock, so only the lost record names it. Under load an apply
// of the site can still be under way then, and it brings the lock with its
// live manifest; nothing is then lost, and the setup runs again, a bounded
// number of times (staleWalkTries). Only the long poll may lose the record:
// a periodic run's call that would carry it fails, as an unreachable writer
// does, so the reset is the long poll's and the periodic runs stay runs
// without min.
func TestAStaleWalkNeverSettlesAReset(t *testing.T) {
	t.Parallel()
	var misses []string
	for range staleWalkTries {
		r, plain, miss := staleWalkSetup(t)
		if miss != "" {
			misses = append(misses, miss)
			t.Logf("setup %d: %s; setting it up again", len(misses), miss)
			continue
		}
		owed := r.f.book()
		r.setStart(2, owed.cursor, true)
		r.switchover(2, nil)
		waitUntil(t, 30*time.Second, "a reset into epoch 2", func() bool {
			b := r.f.book()
			return b.resetGen > owed.resetGen && b.cursor.Epoch == 2
		})
		waitUntil(t, 30*time.Second, "the lock, from that reset's walk", func() bool {
			m, ok := r.fmeta(plain.ViewID)
			return ok && m.Locked != nil && r.f.Progress().Reconciled && len(r.diff()) == 0
		})
		return
	}
	t.Skipf("the interleaving this test provokes did not happen in %d setups: %s", staleWalkTries, strings.Join(misses, "; "))
}

// staleWalkTries bounds TestAStaleWalkNeverSettlesAReset's setups. A setup
// that waits for a quiet follower misses its interleaving rarely, so all of
// them missing is not a thing to expect.
const staleWalkTries = 5

// errNoJournal is a hook's failure of a journal call, as a writer out of
// reach gives.
var errNoJournal = errors.New("the writer's journal is out of reach")

// staleWalkSetup runs TestAStaleWalkNeverSettlesAReset up to the owed
// reset: a lock named only by a lost record, a reset at it, and runs
// without min that settle nothing. It answers why the setup missed its
// interleaving, or "" with the reset owed; a missed setup's follower is
// stopped. A failure that is no missed interleaving fails the test.
func staleWalkSetup(t *testing.T) (r *frig, plain *store.Site, miss string) {
	t.Helper()
	r = newFrig(t, frigOpts{reconcile: 300 * time.Millisecond, digestTTL: time.Hour})
	stop := r.runSynced() // its reset's walk is the writer's cached one from now on
	plain = r.site("plain")
	unit := store.SiteUnit(plain.ViewID)
	var lostOne atomic.Bool
	var stale atomic.Int32 // digests answered without min since a record was lost
	r.through(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		if digestsAsked(req, "1.") {
			return nil, errNoDigests
		}
		resp, err := real()
		if err != nil || resp.StatusCode != http.StatusOK {
			return resp, err
		}
		if digestsAsked(req, "") && lostOne.Load() {
			stale.Add(1)
		}
		if req.URL.Path != JournalPath {
			return resp, nil
		}
		// Every answer of epoch 1 that names the site is lost: only a walk
		// at or past the reset's head shows what it named.
		resp, hit := names(resp, 1, unit)
		if !hit {
			return resp, nil
		}
		if req.URL.Query().Get("wait") == "0s" {
			resp.Body.Close()
			return nil, errNoJournal
		}
		lostOne.Store(true)
		return lost(resp), nil
	})
	missed := func(why string) (*frig, *store.Site, string) {
		stop()
		return nil, nil, why
	}
	if !waitBool(30*time.Second, func() bool { return len(r.f.Progress().Pending) == 0 }) {
		return missed("the follower was still applying before the lock")
	}
	before := r.f.book()
	walks := r.w.walks.Load()
	_, err := r.root.Store.SetLock(plain, &store.SiteLock{At: time.Now().UTC(), By: store.LockByAdmin, Reason: "named only by a lost record"})
	mustDo(t, err)
	r.flushHead()
	if !waitBool(30*time.Second, func() bool {
		return lostOne.Load() && r.f.book().resetGen > before.resetGen && stale.Load() >= 4
	}) {
		return missed(fmt.Sprintf("no reset at the lost record followed by runs without min (lost %v, runs without min %d)", lostOne.Load(), stale.Load()))
	}
	if !waitBool(30*time.Second, func() bool {
		return r.f.book().cursor == journal.Position{Epoch: 1, Seq: r.flushHead()} && len(r.f.Progress().Pending) == 0
	}) {
		return missed("the cursor did not reach the writer's head with nothing pending")
	}
	if w := r.w.walks.Load(); w != walks {
		t.Fatalf("the writer walked %d times: the runs after the reset did not take its walk from before H", w-walks)
	}
	if m, ok := r.fmeta(plain.ViewID); ok && m.Locked != nil {
		return missed("the lock reached the follower by an apply of the site, not by the lost record")
	} else if !ok {
		t.Fatal("the follower's meta of the site cannot be read")
	}
	r.f.persist()
	s, ok := readApplied(r.fdir)
	if p, b := r.f.Progress(), r.f.book(); p.Reconciled || !b.dueStored || !ok || !s.ReconcileDue {
		t.Fatalf("a walk from before the reset's head settled it: Reconciled %v, ReconcileDue %v, applied.json %+v (read: %v)",
			p.Reconciled, b.dueStored, s, ok)
	}
	return r, plain, ""
}

// waitBool polls cond every 20 ms for up to d and reports whether it held.
func waitBool(d time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
	return true
}

// A reset that is due (here an epoch change this node does not continue
// into) has no H yet: a run of the epoch before it, finishing after, leaves
// it owed.
func TestARunBeforeADueResetSettlesNothing(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour, wEpoch: 3})
	f := r.f
	f.mu.Lock()
	defer f.mu.Unlock()
	// At 3.41, reconciled, nothing owed, and a run of this generation open.
	f.cursor, f.due, f.dueStored, f.reconciled = journal.Position{Epoch: 3, Seq: 41}, false, false, true
	run := &reconRun{h: 41, gen: f.resetGen, units: map[string]uint64{}, done: make(chan struct{})}
	f.runs[run] = true
	if continued, _ := f.crossLocked(4); continued {
		t.Fatal("continued into an epoch that is no switchover's")
	}
	f.finishRunLocked(run)
	if !f.due || !f.dueStored {
		t.Fatalf("a run from before the due reset settled it: due %v, ReconcileDue %v", f.due, f.dueStored)
	}
}

// --- the catch-up --------------------------------------------------------

// CatchUp returns only once nothing is pending: statistics and a container
// site's files are part of what it waits for, though neither holds up the
// reconciliation's settling nor the serving lag. Each holds CatchUp back
// alone: the other is released first.
func TestCatchUpWaitsForStatsAndContainerFiles(t *testing.T) {
	t.Parallel()
	t.Run("statistics last", func(t *testing.T) {
		t.Parallel()
		catchUpWaitsFor(t, true)
	})
	t.Run("container files last", func(t *testing.T) {
		t.Parallel()
		catchUpWaitsFor(t, false)
	})
}

// catchUpWaitsFor holds a site's statistics and a container site's files,
// releases one of them, and requires CatchUp to wait for the other: the
// statistics with statsLast, else the container's files.
func catchUpWaitsFor(t *testing.T, statsLast bool) {
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
	r.runSynced()
	plain, ctr := r.site("plain"), r.site("container")
	stats, cunit := store.SiteStatsUnit(plain.ViewID), store.SiteUnit(ctr.ViewID)
	holdStats, holdFiles := make(chan struct{}), make(chan struct{})
	var statsHeld, filesHeld atomic.Bool
	r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		q := req.URL.Query()
		switch {
		case req.URL.Path == ManifestPath && q.Get("unit") == stats && statsHeld.CompareAndSwap(false, true):
			<-holdStats
		case req.URL.Path == FilePath && q.Get("unit") == cunit && filesHeld.CompareAndSwap(false, true):
			<-holdFiles
		}
		return real()
	})
	releaseStats := sync.OnceFunc(func() { close(holdStats) })
	releaseFiles := sync.OnceFunc(func() { close(holdFiles) })
	t.Cleanup(releaseStats)
	t.Cleanup(releaseFiles)

	r.root.Store.RecordView(plain)
	mustDo(t, os.WriteFile(filepath.Join(ctr.FilesDir(), "db", "new.bin"), randBytes(9, 4096), 0o600))
	r.j.Mark(cunit, true)
	to := journal.Position{Epoch: 1, Seq: r.flushHead()}
	waitUntil(t, 30*time.Second, "the stats unit and the container's files held", func() bool { return statsHeld.Load() && filesHeld.Load() })

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	errc := make(chan error, 1)
	go func() { errc <- r.f.CatchUp(ctx, to) }()
	waitUntil(t, 30*time.Second, "statistics and container files pending", func() bool {
		s, sok := pendingOf(r.f, stats)
		c, cok := pendingOf(r.f, cunit)
		return sok && s.Stats && cok && c.ContainerFiles
	})
	first, firstUnit, last, lastUnit := releaseFiles, cunit, releaseStats, stats
	if !statsLast {
		first, firstUnit, last, lastUnit = releaseStats, stats, releaseFiles, cunit
	}
	first()
	waitUntil(t, 30*time.Second, firstUnit+" applied", func() bool { _, ok := pendingOf(r.f, firstUnit); return !ok })
	select {
	case err := <-errc:
		t.Fatalf("CatchUp returned (%v) while %s was pending: %+v", err, lastUnit, r.f.Progress())
	case <-time.After(time.Second):
	}
	last()
	select {
	case err := <-errc:
		if err != nil {
			t.Fatalf("CatchUp: %v", err)
		}
	case <-time.After(3 * time.Minute):
		t.Fatal("CatchUp did not return")
	}
	if p := r.f.Progress(); len(p.Pending) != 0 || !p.ReconcileClean {
		t.Fatalf("after CatchUp: %+v", p)
	}
	r.requireEqual()
}

// CatchUp's reconciliation asks for a walk at or past its position: a
// file written on the writer's disk with no mark, after the writer's cached
// walk, is found. An ordinary run, which takes the cached walk, does not.
func TestCatchUpSeesAWriteTheJournalMissed(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour, digestTTL: time.Hour})
	r.runSynced() // its reset's walk is the writer's cached one
	plain := r.site("plain")
	r.j.Mark(store.UnitReports, true) // the head moves past the cached walk
	mustDo(t, os.WriteFile(filepath.Join(plain.FilesDir(), "missed.txt"), []byte("no mark, no record"), 0o644))
	to := journal.Position{Epoch: 1, Seq: r.flushHead()}
	waitUntil(t, 30*time.Second, "the record received", func() bool { return r.f.Progress().Applied.Seq >= to.Seq })
	missed := r.fabs("sites/" + plain.ViewID + "/files/missed.txt")
	r.mustReconcile(r.f)
	if fexists(missed) {
		t.Fatal("an ordinary run walked afresh: the test proves nothing")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if err := r.f.CatchUp(ctx, to); err != nil {
		t.Fatalf("CatchUp: %v", err)
	}
	if !fexists(missed) {
		t.Fatal("CatchUp did not bring the write the journal missed")
	}
	r.requireEqual()
}

// Only records not received by the deadline are a timeout, a
// *NotCaughtUpError that wraps the context's error. A unit still failing
// for a transient cause at the deadline is a refusal: the plain
// *NotCaughtUpError naming the unit. Neither moves a cursor, and once the
// unit applies a CatchUp succeeds.
func TestCatchUpTimesOut(t *testing.T) {
	t.Parallel()
	const deadline = 3 * time.Second
	t.Run("records not received", func(t *testing.T) {
		t.Parallel()
		r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
		r.runSynced()
		to := journal.Position{Epoch: 1, Seq: r.flushHead() + 5} // never written
		ctx, cancel := context.WithTimeout(context.Background(), deadline)
		defer cancel()
		err := r.f.CatchUp(ctx, to)
		var nc *NotCaughtUpError
		if !errors.Is(err, context.DeadlineExceeded) || !errors.As(err, &nc) {
			t.Fatalf("CatchUp = %v, want a *NotCaughtUpError wrapping the deadline", err)
		}
		if want := fmt.Sprintf("records up to %v not received yet", to); !slices.Contains(nc.Reasons, want) {
			t.Errorf("reasons %q, want %q", nc.Reasons, want)
		}
	})
	t.Run("a unit still pending", func(t *testing.T) {
		t.Parallel()
		r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
		r.runSynced()
		plain := r.site("plain")
		unit := store.SiteUnit(plain.ViewID)
		r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
			if req.URL.Path == ManifestPath && req.URL.Query().Get("unit") == unit {
				return synthetic(http.StatusServiceUnavailable, CodeNotReady), nil
			}
			return real()
		})
		mustDo(t, r.root.Store.SaveFile(plain, "late.txt", strings.NewReader("not applied in time")))
		to := journal.Position{Epoch: 1, Seq: r.flushHead()}
		ctx, cancel := context.WithTimeout(context.Background(), deadline)
		defer cancel()
		start := time.Now()
		err := r.f.CatchUp(ctx, to)
		took := time.Since(start)
		var nc *NotCaughtUpError
		if !errors.As(err, &nc) || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("CatchUp = %v, want a plain *NotCaughtUpError, no timeout", err)
		}
		if !slices.ContainsFunc(nc.Reasons, func(s string) bool { return strings.HasPrefix(s, unit+" ") }) {
			t.Errorf("the reasons do not name %s: %q", unit, nc.Reasons)
		}
		if took > deadline+10*time.Second {
			t.Errorf("CatchUp took %v with a deadline of %v", took, deadline)
		}
		r.caller.setHook(nil)
		ctx2, cancel2 := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel2()
		if err := r.f.CatchUp(ctx2, to); err != nil {
			t.Fatalf("CatchUp once the unit applies: %v", err)
		}
		r.requireEqual()
	})
}

// A unit that fails for a cause retrying cannot fix makes the run unclean:
// CatchUp says so at once, naming the unit, long before its deadline.
func TestCatchUpRefusesAnUncleanRun(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
	r.runSynced()
	plain := r.site("plain")
	unit := store.SiteUnit(plain.ViewID)
	r.caller.setHook(unreadableSite(plain.ViewID))
	to := journal.Position{Epoch: 1, Seq: r.flushHead()}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	start := time.Now()
	err := r.f.CatchUp(ctx, to)
	var nc *NotCaughtUpError
	if !errors.As(err, &nc) || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("CatchUp = %v, want a *NotCaughtUpError before the deadline", err)
	}
	if !slices.ContainsFunc(nc.Reasons, func(s string) bool { return strings.HasPrefix(s, unit+" cannot be applied: ") }) {
		t.Errorf("the reasons do not name %s: %q", unit, nc.Reasons)
	}
	if took := time.Since(start); took > time.Minute {
		t.Errorf("CatchUp took %v", took)
	}
}

// A reconciliation newer than CatchUp's that finished unclean (here the
// writer could not list a unit) is the node's last word: CatchUp says so at
// once, with no timeout, while a container's files are still pending.
func TestCatchUpRefusesWhenTheNewestRunIsUnclean(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
	r.runSynced()
	ctr := r.site("container")
	cunit := store.SiteUnit(ctr.ViewID)
	hold := make(chan struct{})
	release := sync.OnceFunc(func() { close(hold) })
	t.Cleanup(release)
	var held, unlisted atomic.Bool
	r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		q := req.URL.Query()
		if req.URL.Path == FilePath && q.Get("unit") == cunit && held.CompareAndSwap(false, true) {
			<-hold
		}
		resp, err := real()
		if err != nil || resp.StatusCode != http.StatusOK || !unlisted.Load() || !digestsAsked(req, "") {
			return resp, err
		}
		return rewriteJSON(resp, func(a *DigestsAnswer) { a.Failed = append(a.Failed, "index/edit-index/unlisted") }), nil
	})
	mustDo(t, os.WriteFile(filepath.Join(ctr.FilesDir(), "db", "new.bin"), randBytes(11, 4096), 0o600))
	r.j.Mark(cunit, true)
	to := journal.Position{Epoch: 1, Seq: r.flushHead()}
	waitUntil(t, 30*time.Second, "the container's files held", held.Load)
	last := r.f.Progress().LastReconcile
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	errc := make(chan error, 1)
	go func() { errc <- r.f.CatchUp(ctx, to) }()
	waitUntil(t, 30*time.Second, "CatchUp's reconciliation done, the container's files pending", func() bool {
		c, ok := pendingOf(r.f, cunit)
		return r.f.Progress().LastReconcile.After(last) && ok && c.ContainerFiles
	})
	select {
	case err := <-errc:
		t.Fatalf("CatchUp returned (%v) while the container's files were pending", err)
	default:
	}
	unlisted.Store(true)
	mustDo(t, r.f.ReconcileNow(ctx))
	if p := r.f.Progress(); p.ReconcileClean {
		t.Fatalf("the newest reconciliation is clean: %+v", p)
	}
	select {
	case err := <-errc:
		var nc *NotCaughtUpError
		if !errors.As(err, &nc) || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("CatchUp = %v, want a plain *NotCaughtUpError", err)
		}
		if !slices.Contains(nc.Reasons, "the last reconciliation is not clean") {
			t.Errorf("reasons %q", nc.Reasons)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("CatchUp waited on after the newest reconciliation finished unclean")
	}
}

// CatchUp needs Run beside it, which receives the records. Without it,
// a plain error at once, even at a position already received.
func TestCatchUpNeedsRun(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
	stop := r.runSynced()
	stop()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	start := time.Now()
	err := r.f.CatchUp(ctx, r.f.book().cursor)
	var nc *NotCaughtUpError
	if err == nil || errors.As(err, &nc) {
		t.Fatalf("CatchUp without Run = %v, want a plain error", err)
	}
	if took := time.Since(start); took > 30*time.Second {
		t.Errorf("CatchUp without Run took %v", took)
	}
}

// A position of another epoch, or a reset while CatchUp waits (a new writer
// boot, a 410), is an error, not a *NotCaughtUpError.
func TestCatchUpRefusesAnotherEpochOrAReset(t *testing.T) {
	t.Parallel()
	// waitsThenResets starts CatchUp to a position not received yet, runs
	// reset once CatchUp waits, and requires the reset and a plain error.
	waitsThenResets := func(t *testing.T, r *frig, to journal.Position, reset func()) {
		t.Helper()
		before := r.f.book()
		ctx := waitingOn(context.Background())
		errc := make(chan error, 1)
		go func() { errc <- r.f.CatchUp(ctx, to) }()
		ctx.waitedOn(t)
		reset()
		select {
		case err := <-errc:
			var nc *NotCaughtUpError
			if err == nil || errors.As(err, &nc) {
				t.Fatalf("CatchUp across the reset = %v", err)
			}
		case <-time.After(time.Minute):
			t.Fatal("CatchUp did not notice the reset")
		}
		if b := r.f.book(); b.resetGen == before.resetGen {
			t.Fatalf("no reset: %+v", b)
		}
	}
	t.Run("another epoch", func(t *testing.T) {
		t.Parallel()
		r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
		r.runSynced()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		var nc *NotCaughtUpError
		if err := r.f.CatchUp(ctx, journal.Position{Epoch: 2, Seq: 1}); err == nil || errors.As(err, &nc) {
			t.Fatalf("CatchUp to another epoch = %v", err)
		}
	})
	t.Run("a new writer boot", func(t *testing.T) {
		t.Parallel()
		r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
		r.runSynced()
		waitsThenResets(t, r, journal.Position{Epoch: 1, Seq: r.flushHead() + 5}, func() {
			// The writer starts again: the same journal folder, a new boot.
			mustDo(t, r.j.Close())
			j2, err := journal.Open(filepath.Join(r.wdir, filepath.FromSlash(units.JournalDir)), r.o.wEpoch, r.o.journal)
			mustDo(t, err)
			r.j = j2
			r.root.Store.OnUnitChanged(j2.Mark)
			r.startWriter()
		})
	})
	t.Run("a 410", func(t *testing.T) {
		t.Parallel()
		r := newFrig(t, frigOpts{reconcile: 24 * time.Hour, journal: journal.Options{SegmentBytes: 512, MaxBytes: 2048}})
		r.runSynced()
		// gap's first record is received; the next is not, until the 410
		// that comes instead moves the cursor past it.
		waitsThenResets(t, r, journal.Position{Epoch: 1, Seq: r.flushHead() + 2}, func() { r.gap(func() {})() })
	})
}

// --- digests asked with min --------------------------------------------------

// A reset's run asks for digests walked at or past its head.
func TestResetRunSendsMin(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
	rec := r.record(nil)
	r.mustReconcile(r.f) // a fresh follower: its first answer resets, and this run is the reset's
	head := r.f.book().cursor
	got := rec.digestMins()
	if len(got) == 0 || slices.ContainsFunc(got, func(m string) bool { return m != head.String() }) {
		t.Fatalf("the reset's digests asked with min %q, want %s", got, head)
	}
}

// Every other run takes any walk: ReconcileNow's, the start run after a
// restart, and the periodic one.
func TestOrdinaryRunSendsNoMin(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
	r.sync()
	rec := r.record(nil)
	r.mustReconcile(r.f)
	mustDo(t, r.f.Close())
	r.o.reconcile = 300 * time.Millisecond
	f := r.newFollower()
	r.f = f
	r.run(f)
	waitUntil(t, 30*time.Second, "the start run and two periodic ones", func() bool { return len(rec.digestMins()) >= 4 })
	if got := rec.digestMins(); slices.ContainsFunc(got, func(m string) bool { return m != "" }) {
		t.Fatalf("ordinary runs asked with min: %q", got)
	}
	if b := f.book(); b.resetGen != 0 {
		t.Fatalf("the restarted follower reset: %+v", b)
	}
}

// --- the writer drops its walk ------------------------------------------------------

// After DropDigests the next digests request walks again, even with a
// cached walk that covers its min (the freeze).
func TestDropDigestsForcesAFreshWalk(t *testing.T) {
	rg := newRig(t, rigOpts{digestTTL: time.Hour})
	head, err := rg.j.Head()
	mustDo(t, err)
	m := q("min", head.String())
	rg.digestsAt(t, m)
	rg.digestsAt(t, m)
	if w := rg.w.walks.Load(); w != 1 {
		t.Fatalf("%d walks before DropDigests, want 1 (the second request shares the cached one)", w)
	}
	rg.w.DropDigests()
	rg.digestsAt(t, m)
	if w := rg.w.walks.Load(); w != 2 {
		t.Fatalf("%d walks after DropDigests, want 2", w)
	}
	rg.digestsAt(t, nil)
	if w := rg.w.walks.Load(); w != 2 {
		t.Fatalf("%d walks: the fresh walk is not cached again", w)
	}
}

// --- the applied file ------------------------------------------------------------

// WriteApplied writes the file NewFollower reads, at 0600: the position, no
// boot, nothing due.
func TestWriteApplied(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour, wEpoch: 3})
	mustDo(t, r.f.Close())
	mustDo(t, WriteApplied(r.fdir, journal.Position{Epoch: 3, Seq: 41}))
	b, err := os.ReadFile(r.fabs(units.AppliedFile))
	mustDo(t, err)
	var raw map[string]any
	mustDo(t, json.Unmarshal(b, &raw))
	if s, ok := readApplied(r.fdir); !ok || s != (appliedState{Epoch: 3, Seq: 41}) || raw["boot"] != "" {
		t.Fatalf("applied.json = %s", b)
	}
	if fi, err := os.Stat(r.fabs(units.AppliedFile)); err != nil || (!isWindows() && fi.Mode().Perm() != 0o600) {
		t.Fatalf("applied.json: %v %v", fi.Mode(), err)
	}
	f := r.newFollower()
	if p := f.Progress(); p.Applied != (journal.Position{Epoch: 3, Seq: 41}) {
		t.Fatalf("NewFollower applied %v, want 3.41", p.Applied)
	}
	if bk := f.book(); bk.due || bk.dueStored || !bk.startDue || bk.boot != "" {
		t.Fatalf("NewFollower: %+v", bk)
	}
}

// --- a staged apply finished ----------------------------------------------

// stagedAtStep1 leaves the plain site's plan staged at its step 1: the
// writer locked the site and added a file, and the follower's apply stopped
// right after the strictest meta landed, before the files. The follower is
// closed, as at a role change.
func stagedAtStep1(t *testing.T) (r *frig, id, unit string) {
	t.Helper()
	r = newFrig(t, frigOpts{reconcile: 24 * time.Hour})
	r.sync()
	plain := r.site("plain")
	id, unit = plain.ViewID, store.SiteUnit(plain.ViewID)
	st := r.root.Store
	mustDo(t, st.SaveFile(plain, "staged.txt", strings.NewReader("placed by the resume")))
	_, err := st.SetLock(plain, &store.SiteLock{At: time.Now().UTC(), By: store.LockByAdmin, Reason: "staged"})
	mustDo(t, err)
	r.setBetween(func(u, step string) error {
		if u == unit && step == "strict" {
			return errors.New("stopped after step 1")
		}
		return nil
	})
	u, err := units.Parse(unit)
	mustDo(t, err)
	if out := r.f.apply(context.Background(), u); out.err == nil {
		t.Fatal("the apply was not stopped")
	}
	if m, ok := r.fmeta(id); !ok || m.Locked == nil {
		t.Fatal("the strictest meta did not land")
	}
	if fexists(r.fabs("sites/" + id + "/files/staged.txt")) {
		t.Fatal("the files landed")
	}
	mustDo(t, r.f.Close())
	return r, id, unit
}

// siteSnap is the snapshot of the site's folder.
func siteSnap(t *testing.T, dir, id string) storetest.Snapshot {
	t.Helper()
	s := snap(t, dir)
	for p := range s {
		if p != "sites/"+id && !strings.HasPrefix(p, "sites/"+id+"/") {
			delete(s, p)
		}
	}
	return s
}

func TestResumeStagedFinishesAPlan(t *testing.T) {
	t.Parallel()
	r, id, unit := stagedAtStep1(t)
	done, err := ResumeStaged(r.fdir, slog.New(slog.NewTextHandler(r.flogs, nil)))
	if err != nil || !slices.Equal(done, []string{unit}) {
		t.Fatalf("ResumeStaged = %q, %v; want [%s]", done, err, unit)
	}
	// The site is the plan's target, the writer's.
	if d := storetest.Diff(siteSnap(t, r.wdir, id), siteSnap(t, r.fdir, id)); len(d) > 0 {
		t.Fatalf("the site is not the plan's target:\n%s", strings.Join(d, "\n"))
	}
	ents, err := os.ReadDir(r.fabs(units.StagingDir))
	if err != nil || len(ents) != 0 {
		t.Fatalf("the staging folder: %v %v", ents, err)
	}
	// Nothing is left to finish.
	if done, err := ResumeStaged(r.fdir, nil); err != nil || len(done) != 0 {
		t.Fatalf("a second ResumeStaged = %q, %v", done, err)
	}

	t.Run("a staging folder that is no folder", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		mustDo(t, os.MkdirAll(filepath.Join(dir, "sites", "x"), 0o755))
		mustDo(t, os.WriteFile(filepath.Join(dir, "sites", "x", "meta.json"), []byte("{}"), 0o644))
		mustDo(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, filepath.FromSlash(units.StagingDir))), 0o700))
		mustDo(t, os.WriteFile(filepath.Join(dir, filepath.FromSlash(units.StagingDir)), []byte("not a folder"), 0o600))
		before := storetest.Take(t, dir, storetest.Options{})
		if done, err := ResumeStaged(dir, nil); err == nil {
			t.Fatalf("ResumeStaged over a staging that cannot be listed = %q, nil", done)
		}
		if d := storetest.Diff(before, storetest.Take(t, dir, storetest.Options{})); len(d) > 0 {
			t.Fatalf("ResumeStaged changed the folder:\n%s", strings.Join(d, "\n"))
		}
	})
	t.Run("an unreadable staging folder", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("needs a non-root unix user")
		}
		t.Parallel()
		r, id, unit := stagedAtStep1(t)
		staging := r.fabs(units.StagingDir)
		before := siteSnap(t, r.fdir, id)
		mustDo(t, os.Chmod(staging, 0))
		t.Cleanup(func() { os.Chmod(staging, 0o700) })
		if done, err := ResumeStaged(r.fdir, nil); err == nil {
			t.Fatalf("ResumeStaged over an unreadable staging = %q, nil", done)
		}
		if d := storetest.Diff(before, siteSnap(t, r.fdir, id)); len(d) > 0 {
			t.Fatalf("ResumeStaged changed the site:\n%s", strings.Join(d, "\n"))
		}
		mustDo(t, os.Chmod(staging, 0o700))
		if done, err := ResumeStaged(r.fdir, nil); err != nil || !slices.Equal(done, []string{unit}) {
			t.Fatalf("ResumeStaged once readable = %q, %v", done, err)
		}
	})
}
