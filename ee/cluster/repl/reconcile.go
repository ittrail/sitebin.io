//go:build ee

package repl

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sort"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
)

// A full reconciliation compares every unit's digest with the writer's and
// queues, at the head H read before it (never below what is applied), every
// unit that differs or exists on one side only. The writer's digests must
// come from walks that began at or past H. A unit the journal already
// named at or below H is expected, not a difference: it joins the run.
// A unit either side could not list is unknown: never "on one
// side only", never queued, and the reconciliation is then not clean. The
// one exception is a site's own unit the writer could not list: it is
// queued all the same, so that its apply meets the writer's WALK_FAILED, a
// persistent cause, and the unit enters the failing state, in which this node does not serve the site. That apply
// deletes nothing (a failed manifest changes nothing), and settles the run
// as unknown. Any error of the writer's digests or this node's walk ends it
// with nothing queued.
//
// Runs: one at the start (from the first accepted answer's head,
// keeping the cursor), one for every reset (410, boot or epoch change: the
// cursor goes to H), one every Reconcile, and ReconcileNow's.

// reconRun is a reconciliation whose units are not all applied yet: those it
// queued, and those pending at or below its head when it started, so that
// once it is done everything up to H is applied.
type reconRun struct {
	h          uint64
	gen        uint64            // resetGen when it started: it counts as Reconciled only if no reset came after
	units      map[string]uint64 // not settled yet -> the unit's version when the run took it
	unexpected int               // differences the journal had not named
	unknown    bool              // a unit either side could not list, or one that keeps failing
	residual   bool              // a difference this node may not apply (an expired salt)
	done       chan struct{}
}

// settledLocked: the unit is applied as of version v (a clean apply started
// at v or later, whatever was heard since), or a container site's meta phase
// was exact at v or later and only its files may be left (they count as
// applied for serving). v is at least 1.
func (f *Follower) settledLocked(name string, v uint64) bool {
	p := f.pending[name]
	return p == nil || p.doneVer >= v || p.metaVer >= v
}

// settleLocked tells the running reconciliations that name may be settled,
// and finishes those it was the last unit of.
func (f *Follower) settleLocked(name string) {
	for run := range f.runs {
		v, ok := run.units[name]
		if !ok || !f.settledLocked(name, v) {
			continue
		}
		delete(run.units, name)
		if len(run.units) == 0 {
			f.finishRunLocked(run)
		}
	}
}

// finishRunLocked records a reconciliation whose units are all applied. It
// counts as Reconciled only when no reset (410, boot or epoch change) came
// after it started. Only the newest run reports LastReconcile and
// ReconcileClean: clean means every difference it found is applied,
// none could not be (an expired salt this node never writes), and no unit
// either side could not list.
func (f *Follower) finishRunLocked(run *reconRun) {
	delete(f.runs, run)
	if run == f.curRun {
		f.lastReconcile = f.now()
		f.reconcileClean = !run.unknown && !run.residual
	}
	if run.gen == f.resetGen {
		f.reconciled = true
		f.dueStored = false
	}
	close(run.done)
}

// pageTries bounds how often one digests page is asked for again when its
// walk began before H.
const pageTries = 3

// allDigests pages through the writer's digests: unit -> digest, and the
// units the writer could not list. Every page must come from a walk that
// began at or past h, in h's epoch: a reset dropped the journal's
// records up to h, so an older walk could hide a change made before it. The
// request carries min=h; a page below it is asked for again, and a page of
// another epoch, or without a head, is a failure.
func (f *Follower) allDigests(ctx context.Context, h journal.Position) (map[string]string, map[string]bool, error) {
	digests, failed := map[string]string{}, map[string]bool{}
	after := ""
	for {
		var a DigestsAnswer
		q := url.Values{"min": {h.String()}}
		if after != "" {
			q.Set("after", after)
		}
		for try := 1; ; try++ {
			cctx, cancel := context.WithTimeout(ctx, callTimeout)
			err := f.getJSON(cctx, DigestsPath, q, maxDigestsAnswer, &a)
			cancel()
			if err != nil {
				return nil, nil, err
			}
			head, err := journal.ParsePosition(a.Head)
			switch {
			case err != nil:
				return nil, nil, errors.New("repl: a digests page without the head of its walk")
			case head.Epoch != h.Epoch:
				return nil, nil, fmt.Errorf("repl: a digests page of epoch %d, not %d", head.Epoch, h.Epoch)
			case head.Seq < h.Seq && try < pageTries:
				continue
			case head.Seq < h.Seq:
				return nil, nil, fmt.Errorf("repl: the writer's digests began at %v, before %v", head, h)
			}
			break
		}
		for _, d := range a.Units {
			digests[d.Unit] = d.Digest
		}
		for _, n := range a.Failed {
			failed[n] = true
		}
		if a.Next == "" {
			return digests, failed, nil
		}
		if a.Next <= after {
			return nil, nil, errors.New("repl: the writer's digest pages do not move on")
		}
		after = a.Next
	}
}

// reconcileOnce compares and queues, at seq h, what differs. gen is the
// reset generation the run counts for; reset says the run is a reset's
// (410, boot or epoch change, or owed since the start).
func (f *Follower) reconcileOnce(ctx context.Context, h journal.Position, gen uint64, reset bool) (*reconRun, error) {
	f.reconMu.Lock()
	defer f.reconMu.Unlock()
	if f.holding() {
		return nil, errHold
	}
	// What the journal named up to H, taken before this node is walked: a
	// difference in one of these is expected, not a difference.
	named := map[string]bool{}
	f.mu.Lock()
	for name, p := range f.pending {
		if p.seq <= h.Seq {
			named[name] = true
		}
	}
	f.mu.Unlock()
	digests, wfailed, err := f.allDigests(ctx, h)
	if err != nil {
		return nil, fmt.Errorf("repl: the writer's digests: %w", err)
	}
	root, err := os.OpenRoot(f.dir)
	if err != nil {
		return nil, err
	}
	res, err := units.Walk(root, f.now(), f.log)
	root.Close()
	if err != nil {
		return nil, fmt.Errorf("repl: this node's units: %w", err)
	}
	lfailed := map[string]bool{}
	for _, n := range res.Failed {
		lfailed[n] = true
	}
	names := map[string]bool{}
	for n := range digests {
		names[n] = true
	}
	for n := range res.Units {
		names[n] = true
	}
	var differ, unreadable []units.Unit
	unknown := len(wfailed) > 0 || len(lfailed) > 0
	for n := range wfailed {
		// A site's own unit the writer could not list is queued, so
		// its apply puts it in the failing state; every other unit either
		// side could not list is left as it is.
		if u, err := units.Parse(n); err == nil && u.Kind == units.Site {
			unreadable = append(unreadable, u)
		}
	}
	for n := range names {
		if wfailed[n] || lfailed[n] {
			continue
		}
		wd, inW := digests[n]
		lm, inL := res.Units[n]
		if inW && inL && wd == lm.Digest() {
			continue
		}
		u, err := units.Parse(n)
		if err != nil {
			f.logEvery("badunit", time.Hour, levelWarn, "repl: the writer's digests name something that is no unit; it is left alone", "unit", printable(n))
			unknown = true
			continue
		}
		differ = append(differ, u)
	}
	for n := range wfailed {
		f.logEvery("wfailed:"+n, time.Hour, levelWarn, "repl: the writer could not list a unit; it is left as it is here", "unit", printable(n))
	}
	sort.Slice(differ, func(a, b int) bool { return differ[a].Name < differ[b].Name })
	sort.Slice(unreadable, func(a, b int) bool { return unreadable[a].Name < unreadable[b].Name })

	f.mu.Lock()
	defer f.mu.Unlock()
	run := &reconRun{h: h.Seq, gen: gen, units: map[string]uint64{}, unknown: unknown, done: make(chan struct{})}
	now := f.now()
	// A reset's repairs are queued at H, so Applied stays below H until they
	// are applied: the reset dropped the journal's records up to H. Any
	// other run never queues below what is applied: Applied moves back only
	// on a reset.
	seq := h.Seq
	if !reset {
		seq = max(h.Seq, f.appliedLocked().Seq+1)
	}
	for _, u := range differ {
		// Every difference is queued, and joins the run at its new version: an
		// apply that began before H (its manifest older than the walk) must
		// not settle it. One the journal named up to H is expected, not
		// a difference, so it does not make the run unclean.
		f.enqueueLocked(u, seq, now)
		run.units[u.Name] = f.pending[u.Name].ver
		if !named[u.Name] {
			run.unexpected++
		}
	}
	// A site the writer could not list joins the run, unknown rather
	// than a difference: its apply settles it, and the run is unknown
	// already.
	for _, u := range unreadable {
		f.enqueueLocked(u, seq, now)
		run.units[u.Name] = f.pending[u.Name].ver
	}
	// What the journal named up to H counts too: once the run is done,
	// Applied is at least H. One that keeps failing is unknown at
	// once, as a unit either side could not list is: waiting for its
	// backoff would hold the run for nothing. (One this run queued again is
	// tried at once, and settles by that try.)
	for name, p := range f.pending {
		if _, in := run.units[name]; in || p.seq > h.Seq {
			continue
		}
		if p.failing != "" {
			run.unknown = true
			continue
		}
		run.units[name] = p.ver
	}
	for name, v := range run.units {
		if f.settledLocked(name, v) {
			delete(run.units, name)
		}
	}
	f.curRun, f.lastRunQueued = run, run.unexpected
	if run.unexpected > 0 || run.unknown {
		f.reconcileClean = false // Differences found, not applied yet
	}
	if len(run.units) == 0 {
		f.finishRunLocked(run)
	} else {
		f.runs[run] = true
	}
	f.broadcastLocked()
	return run, nil
}

// reconcileUntilDone runs the reconciliation a reset (or the start)
// owes, trying again with backoff, until it is queued, ctx ends or a newer
// reset supersedes it. When ctx ended before the run was queued, it is owed
// again, so a Run started later in this process runs it.
func (f *Follower) reconcileUntilDone(ctx context.Context, h journal.Position, gen uint64, reset bool) {
	backoff := minBackoff
	for {
		f.mu.Lock()
		stale := f.resetGen != gen
		f.mu.Unlock()
		if stale {
			return
		}
		if ctx.Err() == nil {
			_, err := f.reconcileOnce(ctx, h, gen, reset)
			if err == nil {
				return
			}
			if ctx.Err() == nil {
				f.logEvery("reconcile", time.Minute, levelWarn, "repl: a full reconciliation could not run; trying again", "err", errText(err))
				sleepCtx(ctx, backoff)
				backoff = min(2*backoff, maxBackoff)
				continue
			}
		}
		f.mu.Lock()
		if f.resetGen == gen {
			if reset {
				f.due = true
			} else {
				f.startDue = true
			}
		}
		f.mu.Unlock()
		return
	}
}

// periodic reconciles every Reconcile, beside the long poll.
func (f *Follower) periodic(ctx context.Context) {
	t := time.NewTicker(f.o.Reconcile)
	defer t.Stop()
	for {
		select {
		case <-t.C:
		case <-ctx.Done():
			return
		}
		f.reconcileRetrying(ctx)
	}
}

// reconcileRetrying starts a reconciliation, trying again with backoff (1 s
// doubling to 60 s) until one is queued or ctx ends.
func (f *Follower) reconcileRetrying(ctx context.Context) error {
	backoff := minBackoff
	for {
		_, err := f.startReconcile(ctx)
		if err == nil || ctx.Err() != nil {
			return err
		}
		f.logEvery("reconcile", time.Minute, levelWarn, "repl: a full reconciliation could not run; trying again", "err", errText(err))
		sleepCtx(ctx, backoff)
		backoff = min(2*backoff, maxBackoff)
	}
}

// startReconcile takes H from one journal call and queues a reconciliation.
// The call is an answer like any other: a 410 or a boot change in it resets
// the cursor, and this run is the reset's.
func (f *Follower) startReconcile(ctx context.Context) (*reconRun, error) {
	f.mu.Lock()
	after := f.cursor
	f.mu.Unlock()
	a, status, err := f.journalCall(ctx, after, 0)
	if err != nil {
		return nil, err
	}
	reset, start, h, err := f.accept(a, status, true)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	gen := f.resetGen
	f.mu.Unlock()
	if !reset && !start {
		h = journal.Position{Epoch: a.Epoch, Seq: a.Head}
	}
	run, err := f.reconcileOnce(ctx, h, gen, reset)
	if err != nil && (reset || start) {
		// The reset's (or the start) reconciliation is still owed: the next
		// answer starts it.
		f.mu.Lock()
		if f.resetGen == gen {
			f.due = f.due || reset
			f.startDue = f.startDue || start
		}
		f.mu.Unlock()
	}
	return run, err
}

// ReconcileNow runs a full reconciliation and applies what it queued, in the
// caller's goroutine beside Run's workers. It returns once every queued unit
// is applied (a container site's files may still follow), or with ctx's
// error.
func (f *Follower) ReconcileNow(ctx context.Context) error {
	run, err := f.startReconcile(ctx)
	if err != nil {
		return err
	}
	err = f.drive(ctx, run)
	f.persist()
	return err
}
