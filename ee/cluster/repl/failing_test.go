//go:build ee

package repl

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/ee/cluster/wire"
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/storetest"
)

// Replication's late gaps: a site the writer cannot read, a failing unit's
// backoff, and a touched secret. The chmod cases, and these as the node's
// currency sees them, are in ee/cluster.

// unreadableSite answers the follower as the writer answers for a site
// folder it cannot read: its digests leave the site's three
// units out and report them failed, and every route for one of them is a
// 500 WALK_FAILED. A hook, so the case runs on every platform and as root.
func unreadableSite(id string) func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
	names := []string{store.SiteUnit(id), store.SiteGitUnit(id), store.SiteStatsUnit(id)}
	return func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		q := req.URL.Query()
		switch {
		case req.URL.Path == DigestsPath:
			resp, err := real()
			if err != nil || resp.StatusCode != http.StatusOK {
				return resp, err
			}
			return rewriteJSON(resp, func(a *DigestsAnswer) {
				a.Units = slices.DeleteFunc(a.Units, func(d UnitDigest) bool { return slices.Contains(names, d.Unit) })
				a.Failed = append(a.Failed, names...)
			}), nil
		case req.URL.Path == SitePath && q.Get("id") == id, slices.Contains(names, q.Get("unit")):
			return synthetic(http.StatusInternalServerError, CodeWalkFailed), nil
		}
		return real()
	}
}

// pendingOf is the pending unit named unit, ok false when it is not pending.
func pendingOf(f *Follower, unit string) (PendingUnit, bool) {
	for _, p := range f.Progress().Pending {
		if p.Unit == unit {
			return p, true
		}
	}
	return PendingUnit{}, false
}

// A site the writer's digests report it could not list, with no
// journal record naming it, is queued by a reconciliation instead of
// skipped. Its apply meets the writer's WALK_FAILED, a persistent cause, so
// this node stops serving the site and deletes nothing of it, and the run
// settles as unknown: Reconciled, not clean, and the unit pending as failing
// (what the node's currency names). The site's stats and git units, which
// the same folder fails, keep today's skip. Once the writer reads the
// folder again, the unit applies and the site is served again.
func TestWriterUnreadableSiteFailsThroughReconcile(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
	r.runSynced()
	plain, other := r.site("plain"), r.site("spa")
	id := plain.ViewID
	unit := store.SiteUnit(id)
	siteDir := r.fabs("sites/" + id)
	before := storetest.Take(t, siteDir, storetest.Options{})
	r.caller.setHook(unreadableSite(id))
	if err := r.reconcile(r.f, time.Minute); err != nil {
		t.Fatalf("the run did not settle: %v\nlogs:\n%s", err, r.flogs.String())
	}
	if r.f.Serves(id) || !r.f.Serves(other.ViewID) {
		t.Fatalf("serves the unreadable site: %v, another: %v", r.f.Serves(id), r.f.Serves(other.ViewID))
	}
	if d := storetest.Diff(before, storetest.Take(t, siteDir, storetest.Options{})); len(d) > 0 {
		t.Fatalf("the follower's copy of the site changed:\n%s", strings.Join(d, "\n"))
	}
	if p := r.f.Progress(); !p.Reconciled || p.ReconcileClean {
		t.Fatalf("after the run: %+v", p)
	}
	if pu, ok := pendingOf(r.f, unit); !ok || pu.Failing == "" {
		t.Fatalf("the site's unit: %+v (pending %v), want it failing", pu, ok)
	}
	for _, u := range []string{store.SiteStatsUnit(id), store.SiteGitUnit(id)} {
		if _, ok := pendingOf(r.f, u); ok {
			t.Errorf("%s was queued; only a site's own unit is", u)
		}
	}
	if n := entered(r, unit); n != 1 {
		t.Errorf("the failure was logged at ERROR %d times:\n%s", n, r.flogs.String())
	}
	r.caller.setHook(nil)
	waitUntil(t, 30*time.Second, "the site applied once the writer reads it", func() bool {
		_, pending := pendingOf(r.f, unit)
		return r.f.Serves(id) && !pending
	})
	r.mustReconcile(r.f)
	if p := r.settle(r.f, "after the writer reads the site again"); !p.Reconciled || !p.ReconcileClean || len(p.Pending) != 0 {
		t.Fatalf("after the writer reads the site again: %+v", p)
	}
	r.requireEqual()
}

// m1: a unit that leaves the failing state while it stays pending (applied,
// but not exactly) is due again at once, with its backoff reset, and its
// serving lag starts when it left: while failing it was outside the lag.
// Without that, a long streak's saturated backoff put the next try a
// minute away, and the unit's old receipt time made the node late for it.
// The backoff runs on time.Now and the receipt on the follower's clock:
// the test reads each against its own clock only.
//
// Every apply that leaves the state and stays pending is due now: a dirty
// one, and a container's clean files phase whose meta phase is not exact
// yet. The lanes are emptied before the leaving apply,
// so "queued" is that apply's own doing: a leave that neither queued the
// unit nor set a timer (failingLocked stops the old one) would strand it.
func TestLeavingFailingResetsBackoff(t *testing.T) {
	for _, row := range []struct {
		name, role string
		leave      outcome
	}{
		{"dirty apply", "plain", outcome{dirty: true}},
		{"container files only", "container", outcome{filesOnly: true}},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			clk := &tickClock{}
			clk.Set(time.Date(2026, 11, 11, 9, 0, 0, 0, time.UTC))
			r := newFrig(t, frigOpts{fNow: clk.Now})
			f := r.f
			id := r.site(row.role).ViewID
			u, err := units.Parse(store.SiteUnit(id))
			mustDo(t, err)
			it := item{unit: u.Name}
			next := item{unit: u.Name, tighten: true} // a site's next round starts with its tighten
			f.mu.Lock()
			f.enqueueLocked(u, 1, f.now())
			p := f.pending[u.Name]
			f.mu.Unlock()
			// runOnce holds the unit's apply as a worker's pop does, and
			// finishes it with out.
			runOnce := func(out outcome) {
				f.mu.Lock()
				ver := p.ver
				f.held[it.key()] = ver
				f.mu.Unlock()
				f.finish(it, ver, out)
			}
			walkFailed := &wire.PeerError{Status: http.StatusInternalServerError, Code: CodeWalkFailed}
			for range 7 {
				runOnce(outcome{err: walkFailed, failing: persistentCause(walkFailed)})
			}
			// The last of them saw that no usable copy is here.
			f.finish(next, p.ver, outcome{err: walkFailed, failing: persistentCause(walkFailed), looked: true, missing: true})
			if pu, ok := pendingOf(f, u.Name); !ok || !pu.Missing {
				t.Fatalf("pending: %+v (%v), want the site missing", pu, ok)
			}
			f.mu.Lock()
			failures, failing := p.failures, p.failing
			for _, l := range f.lanes {
				l.q = nil
				clear(l.queued)
			}
			f.mu.Unlock()
			if failures < 6 || failing == "" || f.Serves(id) {
				t.Fatalf("after 7 persistent failures: %d failures, failing %q, served %v", failures, failing, f.Serves(id))
			}
			clk.Set(clk.Now().Add(time.Hour)) // a long streak
			ended := clk.Now()
			runOnce(row.leave) // applied, and still pending
			f.mu.Lock()
			still := f.pending[u.Name] == p
			failures, failing, notBefore, received := p.failures, p.failing, p.notBefore, p.received
			queued := f.lanes[laneFast].queued[next] && slices.Contains(f.lanes[laneFast].q, next)
			runnable := f.runnableLocked(next)
			f.mu.Unlock()
			switch {
			case !still || failing != "":
				t.Fatalf("after the leaving apply: pending %v, failing %q", still, failing)
			case failures != 0:
				t.Errorf("failures = %d after leaving the failing state, want 0", failures)
			case !notBefore.IsZero():
				t.Errorf("the next try waits for its backoff (notBefore set), want it due now")
			case !queued:
				t.Errorf("the leaving apply did not queue the unit's next round (its tighten)")
			case !runnable:
				t.Errorf("the unit's next round is queued but not runnable now")
			case received.Before(ended):
				t.Errorf("received %v, before the state ended at %v (the follower's clock)", received, ended)
			}
			if !f.Serves(id) {
				t.Error("the site is not served after its unit applied")
			}
			// Four seconds later on the same clock, the unit is a change
			// received 4 s ago: inside the serving lag (5 s), as currency
			// judges it.
			clk.Set(clk.Now().Add(4 * time.Second))
			pu, ok := pendingOf(f, u.Name)
			if !ok || !pu.Serving || pu.Failing != "" || pu.Missing {
				t.Fatalf("pending: %+v (%v)", pu, ok)
			}
			if lag := clk.Now().Sub(pu.Received); lag >= 5*time.Second {
				t.Errorf("4 s after the state ended the unit counts %v of lag", lag)
			}
		})
	}
}

// secretWatch counts what the follower reports about its .secret, against
// a loaded secret the test sets with load: none until then, as during the
// initial sync, before the core read one.
type secretWatch struct {
	changed atomic.Int32
	loaded  atomic.Pointer[[]byte]
}

func watchSecret(f *Follower) *secretWatch {
	w := &secretWatch{}
	f.o.SecretChanged = func() { w.changed.Add(1) }
	f.o.LoadedSecret = func() ([]byte, bool) {
		if b := w.loaded.Load(); b != nil {
			return *b, true
		}
		return nil, false
	}
	return w
}

// load makes the file at path the secret the process loaded, as the core
// does at its start.
func (w *secretWatch) load(t *testing.T, path string) {
	t.Helper()
	b, err := os.ReadFile(path)
	mustDo(t, err)
	w.loaded.Store(&b)
}

// m2: a follower ends for new bytes in .secret, never for a touch. A
// changed mtime (a touch, a restore) refetches the file and applies it,
// mtime and all, and ends nothing; new bytes end the node once.
func TestSecretTouchEndsNothing(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
	w := watchSecret(r.f)
	r.sync() // the first copy of .secret
	w.load(t, r.fabs(".secret"))
	changed := &w.changed
	r.runSynced()

	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	mustDo(t, os.Chtimes(r.wabs(".secret"), at, at))
	r.j.Mark(store.UnitSecret, true)
	r.waitApplied("the touched secret")
	wfi, err1 := os.Stat(r.wabs(".secret"))
	ffi, err2 := os.Stat(r.fabs(".secret"))
	if err1 != nil || err2 != nil || !ffi.ModTime().Equal(wfi.ModTime()) || !ffi.ModTime().Equal(at) {
		t.Fatalf("the follower's .secret: %v %v, mtime %v, want %v", err1, err2, ffi.ModTime(), at)
	}
	if n := changed.Load(); n != 0 {
		t.Fatalf("a touch of the secret was reported %d times", n)
	}

	mustDo(t, os.WriteFile(r.wabs(".secret"), bytes.Repeat([]byte{7}, 32), 0o600))
	r.j.Mark(store.UnitSecret, true)
	r.waitApplied("the new secret")
	if n := changed.Load(); n != 1 {
		t.Fatalf("new bytes in the secret were reported %d times, want 1", n)
	}
}

// --- failing tightens and the secret's commit ---------------------------------

// A tighten that keeps failing for a cause retrying cannot fix is tried
// again on the unit's backoff, and the site's apply waits for it. Before, a
// failed tighten handed the unit to its apply at once; an apply that came
// out dirty left the failing state and queued the unit at once (m1), and
// its tighten failed again: a cycle with no backoff. Here the writer
// answers every tighten's site read WALK_FAILED, and every apply's reads
// normally but never exactly (its site answer moves). Over 2 s only a
// handful of rounds may run; a loaded host runs fewer, never more.
func TestFailingTightenBacksOff(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
	r.runSynced()
	id := r.site("plain").ViewID
	unit := store.SiteUnit(id)
	var applying atomic.Bool
	var tightens, applies atomic.Int32
	r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		q := req.URL.Query()
		switch {
		case req.URL.Path == ManifestPath && q.Get("unit") == unit:
			// An apply reads the manifest, then the site.
			applying.Store(true)
			applies.Add(1)
		case req.URL.Path == SitePath && q.Get("id") == id && applying.Swap(false):
			resp, err := real()
			if err != nil || resp.StatusCode != http.StatusOK {
				return resp, err
			}
			return rewriteJSON(resp, func(a *SiteAnswer) { a.Mtime++ }), nil
		case req.URL.Path == SitePath && q.Get("id") == id:
			tightens.Add(1)
			return synthetic(http.StatusInternalServerError, CodeWalkFailed), nil
		}
		return real()
	})
	r.j.Mark(unit, true)
	r.flushHead()
	waitUntil(t, 20*time.Second, "the first tighten answered WALK_FAILED", func() bool { return tightens.Load() >= 1 })
	t0, a0 := tightens.Load(), applies.Load()
	time.Sleep(2 * time.Second) // the window the rounds are counted in
	rounds, applied := tightens.Load()-t0, applies.Load()-a0
	t.Logf("in 2 s: %d tightens, %d applies", rounds, applied)
	if rounds+applied > 4 {
		t.Fatalf("in 2 s the unit ran %d tightens and %d applies; a failing tighten must back off", rounds, applied)
	}
	if failingCause(r.f, unit) == "" || r.f.Serves(id) {
		t.Fatalf("the failing tighten: cause %q, served %v; want failing and not served", failingCause(r.f, unit), r.f.Serves(id))
	}
	r.caller.setHook(nil)
	waitUntil(t, 30*time.Second, "the site applied once the writer answers", func() bool {
		_, pending := pendingOf(r.f, unit)
		return r.f.Serves(id) && !pending
	})
	r.requireEqual()
}

// commitWatch is what the commits of one site leave on disk, read from the
// commit hook between two steps (never while a step renames a file): when
// the site's meta held a lock (landed), when file was there (committed),
// and every step after the lock landed that found the site unlocked, or
// the file before the lock.
type commitWatch struct {
	mu                sync.Mutex
	landed, committed bool
	loose             []string
}

func watchCommits(r *frig, id, file string) *commitWatch {
	cw := &commitWatch{}
	unit := store.SiteUnit(id)
	r.setBetween(func(u, step string) error {
		if u != unit {
			return nil
		}
		m, ok := r.fmeta(id)
		locked := ok && m.Locked != nil
		there := fexists(r.fabs(file))
		cw.mu.Lock()
		defer cw.mu.Unlock()
		if cw.landed && !locked {
			cw.loose = append(cw.loose, fmt.Sprintf("%s (meta read %v)", step, ok))
		}
		if there && !cw.landed && !locked {
			cw.loose = append(cw.loose, step+": the file before the lock")
		}
		cw.landed = cw.landed || locked
		cw.committed = cw.committed || there
		return nil
	})
	return cw
}

func (cw *commitWatch) seen(what *bool) func() bool {
	return func() bool {
		cw.mu.Lock()
		defer cw.mu.Unlock()
		return *what
	}
}

// A tighten that fails for a transient cause while the site's apply is
// in flight is tried again on its own, after tightenRetry, and lands the
// lock while that apply is still held. Before, it was handed to the site
// lane, whose item the in-flight apply held, and the lock waited for that
// apply. A transient failure never enters the failing state: the site stays
// served. For a container site, whose files never count for serving once
// its meta phase is exact, the node also stays in the rotation: what is
// left pending is the container's files only.
func TestFailedTightenIsTriedAgainWhileTheApplyIsInFlight(t *testing.T) {
	for _, role := range []string{"spa", "container"} {
		t.Run(role, func(t *testing.T) {
			t.Parallel()
			r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
			r.runSynced()
			s := r.site(role)
			id, unit := s.ViewID, store.SiteUnit(s.ViewID)
			big := "sites/" + id + "/files/big.bin"
			started, release := make(chan struct{}), make(chan struct{})
			var once, released sync.Once
			letGo := func() { released.Do(func() { close(release) }) }
			defer letGo()
			r.setChunk(func(unit, path string, sent int64) {
				if path == big {
					once.Do(func() { close(started) })
					<-release
				}
			})
			cw := watchCommits(r, id, big)
			if role == "container" {
				mustDo(t, os.WriteFile(r.wabs(big), randBytes(9, 4<<20), 0o600))
				r.j.Mark(unit, true)
			} else {
				mustDo(t, r.root.Store.SaveFile(s, "big.bin", bytes.NewReader(randBytes(7, 4<<20))))
			}
			select {
			case <-started:
			case <-time.After(20 * time.Second):
				t.Fatal("the file never streamed")
			}
			// The apply is held in flight; the next site read, the lock's
			// tighten, meets a connection that broke.
			var reads, failed atomic.Int32
			r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
				if req.URL.Path == SitePath && req.URL.Query().Get("id") == id && reads.Add(1) == 1 {
					failed.Add(1)
					return nil, errors.New("test: the connection was reset")
				}
				return real()
			})
			_, err := r.root.Store.SetLock(s, &store.SiteLock{At: time.Now().UTC(), By: store.LockByAdmin, Reason: "while in flight"})
			mustDo(t, err)
			r.flushHead()
			waitUntil(t, 20*time.Second, "the lock on the follower's disk while the apply is held in flight", cw.seen(&cw.landed))
			if cw.seen(&cw.committed)() {
				t.Fatal("the held apply committed its file before the lock landed")
			}
			if failed.Load() != 1 {
				t.Fatalf("the lock's tighten never met the broken connection (%d site reads): nothing was tested", reads.Load())
			}
			if !r.f.Serves(id) || failingCause(r.f, unit) != "" {
				t.Fatalf("a transient failure: served %v, cause %q; want served, not failing", r.f.Serves(id), failingCause(r.f, unit))
			}
			if role == "container" {
				waitUntil(t, 20*time.Second, "only the container's files pending (out of the serving lag)", func() bool {
					pu, ok := pendingOf(r.f, unit)
					return ok && pu.ContainerFiles
				})
			}
			letGo()
			waitUntil(t, 30*time.Second, "the held apply's commit", cw.seen(&cw.committed))
			r.setChunk(nil)
			r.caller.setHook(nil)
			r.waitApplied("the lock and the file")
			r.setBetween(nil)
			cw.mu.Lock()
			defer cw.mu.Unlock()
			if len(cw.loose) > 0 {
				t.Fatalf("a commit loosened the site: %q", cw.loose)
			}
			if m, ok := r.fmeta(id); !ok || m.Locked == nil {
				t.Fatal("the follower ended unlocked")
			}
		})
	}
}

// A tighten that keeps failing for a transient cause is tried again on a
// fixed timer, uncounted, as after a BUSY answer; once that has gone on for
// tightenRetryFor without a break, the unit backs off as any failure does,
// so a writer that cannot be reached is not asked every second for every
// pending site. A tighten that succeeds ends the streak.
func TestTransientTightenFailuresBackOffInTheEnd(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	f := r.f
	f.tightenRetryFor = 300 * time.Millisecond
	u, err := units.Parse(store.SiteUnit(r.site("plain").ViewID))
	mustDo(t, err)
	it := item{unit: u.Name, tighten: true}
	f.mu.Lock()
	f.enqueueLocked(u, 1, f.now())
	p := f.pending[u.Name]
	f.mu.Unlock()
	runOnce := func(out outcome) {
		f.mu.Lock()
		ver := p.ver
		f.held[it.key()] = ver
		f.mu.Unlock()
		f.finish(it, ver, out)
	}
	reset := errors.New("test: the connection was reset")
	runOnce(outcome{err: reset})
	f.mu.Lock()
	failures, tighten, wait := p.failures, p.tighten, time.Until(p.notBefore)
	f.mu.Unlock()
	if failures != 0 || !tighten || wait <= 0 || wait > tightenRetry {
		t.Fatalf("after one transient failure: %d failures, tighten due %v, next try in %v; want 0, true, at most %v", failures, tighten, wait, tightenRetry)
	}
	start := time.Now()
	for {
		f.mu.Lock()
		failures = p.failures
		f.mu.Unlock()
		if failures > 0 {
			break
		}
		if time.Since(start) > 10*time.Second {
			t.Fatal("a tighten failing transiently for 10 s never backed off")
		}
		runOnce(outcome{err: reset})
		time.Sleep(10 * time.Millisecond)
	}
	if took := time.Since(start); took < 250*time.Millisecond {
		t.Fatalf("backed off after %v, before tightenRetryFor", took)
	}
	f.mu.Lock()
	tighten = p.tighten
	f.mu.Unlock()
	if !tighten {
		t.Fatal("the backed-off tighten is no longer due")
	}
	runOnce(outcome{})
	f.mu.Lock()
	since := p.tightenFailSince
	f.mu.Unlock()
	if !since.IsZero() {
		t.Fatal("a tighten that succeeded did not end the streak")
	}
}

// After every round of the secret unit the follower compares its
// .secret with the secret the process loaded. A commit of new bytes that
// fails after it put them in place (here the commit hook fails right after
// the files step) still ends the node; the round after it, whose diff is
// empty, does too. After a restart the process loads what is on disk, and
// nothing ends any more: no restart loop.
func TestSecretCommitFailedAfterItsRenameEnds(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	w := watchSecret(r.f)
	r.sync()
	w.load(t, r.fabs(".secret"))
	newSecret := bytes.Repeat([]byte{5}, 32)
	mustDo(t, os.WriteFile(r.wabs(".secret"), newSecret, 0o600))
	var once sync.Once
	var placed atomic.Bool
	r.setBetween(func(unit, step string) error {
		if unit != store.UnitSecret || step != "files" {
			return nil
		}
		var err error
		once.Do(func() {
			b, _ := os.ReadFile(r.fabs(".secret"))
			placed.Store(bytes.Equal(b, newSecret))
			err = errors.New("test: the commit fails after the rename")
		})
		return err
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	mustDo(t, r.f.SyncUnits(ctx, store.UnitSecret))
	if !placed.Load() {
		t.Fatal("the failed commit had not put the new secret in place: nothing was tested")
	}
	if n := w.changed.Load(); n < 1 {
		t.Fatal("a secret whose commit failed after its rename ended nothing")
	}
	// The round after: nothing to commit, and it still reports.
	before := w.changed.Load()
	mustDo(t, r.f.SyncUnits(ctx, store.UnitSecret))
	if n := w.changed.Load(); n != before+1 {
		t.Fatalf("a round with nothing to commit reported %d times, want 1", n-before)
	}
	// After a restart the process loads the new secret: nothing ends.
	w.load(t, r.fabs(".secret"))
	before = w.changed.Load()
	mustDo(t, r.f.SyncUnits(ctx, store.UnitSecret))
	r.mustReconcile(r.f)
	if n := w.changed.Load(); n != before {
		t.Fatalf("after the restart an unchanged secret was reported %d times", n-before)
	}
}
