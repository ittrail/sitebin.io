//go:build ee

package repl

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
)

// A full reconciliation compares every unit's digest with the writer's and
// queues, at the head H read before it (never below what is applied), every
// unit that differs or exists on one side only. A reset's and a catch-up's
// digests must come from walks that began at or past H; every other
// run takes the writer's cached walk, whatever its head: what changed
// since is in the journal, and the next run sees what it missed. So only a
// run whose walk began at or past a reset's H settles that reset: a
// run without min, from an older walk, can miss what the reset dropped. A
// unit the journal already named at or below H is expected, not a
// difference: it joins the run.
// A unit either side could not list is unknown: never "on one
// side only", never queued, and the reconciliation is then not clean. The
// one exception is a site's own unit the writer could not list: it is
// queued all the same, so that its apply meets the writer's WALK_FAILED, a
// persistent cause, and the unit enters the failing state, in which this node
// leaves the site's visitors to the writer. That apply
// deletes nothing (a failed manifest changes nothing), and settles the run
// as unknown. Any error of the writer's digests or this node's walk ends it
// with nothing queued. A site with folders left out is compared with
// the writer's manifest without them (sameUnit).
//
// Runs: one at the start (from the first accepted answer's head,
// keeping the cursor) and after a continuity into a switchover's epoch,
// one for every reset (410, boot or epoch change: the cursor goes
// to H), one every Reconcile, ReconcileNow's, and CatchUp's.

// runKind is what a reconciliation is for.
type runKind int

const (
	// runKeep keeps the cursor and takes any walk: the start run, the
	// periodic one and ReconcileNow's.
	runKeep runKind = iota
	// runReset is a reset's: its repairs are queued at H, and its digests
	// come from walks at or past H.
	runReset
	// runCatchUp is CatchUp's: it keeps the cursor, and its digests come
	// from walks at or past its position.
	runCatchUp
)

// kindOf is the kind of a run started from an accepted answer.
func kindOf(reset bool) runKind {
	if reset {
		return runReset
	}
	return runKeep
}

// reconRun is a reconciliation whose units are not all applied yet: those it
// queued, and those pending at or below its head when it started, so that
// once it is done everything up to H is applied.
type reconRun struct {
	h          uint64
	gen        uint64            // resetGen when it started: it counts as Reconciled only if no reset came after
	walk       journal.Position  // the head of the oldest walk its digests came from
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
// settles the newest reset (Reconciled, and its reconciliation no longer
// owed) only when no reset (410, boot or epoch change) came after it
// started, its digests were walked at or past that reset's H (a
// run without min may take an older walk, which can hide what the
// reset dropped), and no reset is due, which has no H yet. Only the newest
// run reports LastReconcile and ReconcileClean: clean means every
// difference it found is applied, none could not be (an expired salt this
// node never writes), and no unit either side could not list.
func (f *Follower) finishRunLocked(run *reconRun) {
	delete(f.runs, run)
	if run == f.curRun {
		f.lastReconcile = f.now()
		f.reconcileClean = !run.unknown && !run.residual
	}
	if run.gen == f.resetGen && !f.due && atOrPast(run.walk, f.resetH) {
		f.reconciled = true
		f.dueStored = false
	}
	close(run.done)
}

// atOrPast reports whether p is q or a later position.
func atOrPast(p, q journal.Position) bool {
	return p.Epoch > q.Epoch || p.Epoch == q.Epoch && p.Seq >= q.Seq
}

// pageTries bounds how often one digests page is asked for again when its
// walk began before H.
const pageTries = 3

// allDigests pages through the writer's digests: unit -> digest, the units
// the writer could not list, and the head of the oldest walk a page came
// from (pages may come from more than one; a run's settling reads it).
// With min, every
// page must come from a walk that began at or past h, in h's epoch:
// a reset dropped the journal's records up to h, and a catch-up must see
// what the journal missed, so an older walk could hide a change made
// before it. The request then carries min=h, and a page below it is asked
// for again. Without min any walk of h's epoch serves, the writer's
// cached one included. A page of another epoch, or without a head, is a
// failure.
func (f *Follower) allDigests(ctx context.Context, h journal.Position, withMin bool) (map[string]string, map[string]bool, journal.Position, error) {
	digests, failed := map[string]string{}, map[string]bool{}
	var walk journal.Position
	after := ""
	for first := true; ; first = false {
		var a DigestsAnswer
		q := url.Values{}
		if withMin {
			q.Set("min", h.String())
		}
		if after != "" {
			q.Set("after", after)
		}
		var head journal.Position
		for try := 1; ; try++ {
			cctx, cancel := context.WithTimeout(ctx, callTimeout)
			err := f.getJSON(cctx, DigestsPath, q, maxDigestsAnswer, &a)
			cancel()
			if err != nil {
				return nil, nil, walk, err
			}
			head, err = journal.ParsePosition(a.Head)
			switch {
			case err != nil:
				return nil, nil, walk, errors.New("repl: a digests page without the head of its walk")
			case head.Epoch != h.Epoch:
				return nil, nil, walk, fmt.Errorf("repl: a digests page of epoch %d, not %d", head.Epoch, h.Epoch)
			case !withMin:
				// Any walk of h's epoch serves.
			case head.Seq < h.Seq && try < pageTries:
				continue
			case head.Seq < h.Seq:
				return nil, nil, walk, fmt.Errorf("repl: the writer's digests began at %v, before %v", head, h)
			}
			break
		}
		if first || head.Seq < walk.Seq {
			walk = head
		}
		for _, d := range a.Units {
			digests[d.Unit] = d.Digest
		}
		for _, n := range a.Failed {
			failed[n] = true
		}
		if a.Next == "" {
			return digests, failed, walk, nil
		}
		if a.Next <= after {
			return nil, nil, walk, errors.New("repl: the writer's digest pages do not move on")
		}
		after = a.Next
	}
}

// errEpochMoved: the cursor went into another epoch while a reconciliation
// of the one before ran; it queues nothing, and the start run of
// the new epoch is owed already.
var errEpochMoved = errors.New("repl: the follower went on into another epoch during the reconciliation")

// reconcileOnce compares and queues, at seq h, what differs. gen is the
// reset generation the run counts for; kind says what the run is for: a
// reset's (410, boot or epoch change, or owed since the start), CatchUp's,
// or any other.
func (f *Follower) reconcileOnce(ctx context.Context, h journal.Position, gen uint64, kind runKind) (*reconRun, error) {
	reset := kind == runReset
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
	digests, wfailed, walk, err := f.allDigests(ctx, h, kind != runKeep)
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
		if inW && inL {
			same, err := f.sameUnit(ctx, n, wd, lm)
			if err != nil {
				return nil, err
			}
			if same {
				continue
			}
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
	if f.cursor.Epoch != h.Epoch {
		return nil, errEpochMoved
	}
	run := &reconRun{h: h.Seq, gen: gen, walk: walk, units: map[string]uint64{}, unknown: unknown, done: make(chan struct{})}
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
// reset, or a continuity into another epoch, supersedes it. When
// ctx ended before the run was queued, it is owed again, so a Run
// started later in this process runs it.
func (f *Follower) reconcileUntilDone(ctx context.Context, h journal.Position, gen uint64, reset bool) {
	backoff := minBackoff
	for {
		f.mu.Lock()
		stale := f.resetGen != gen || f.cursor.Epoch != h.Epoch
		f.mu.Unlock()
		if stale {
			return
		}
		if ctx.Err() == nil {
			_, err := f.reconcileOnce(ctx, h, gen, kindOf(reset))
			if err == nil {
				return
			}
			if errors.Is(err, errEpochMoved) {
				continue // stale now
			}
			if ctx.Err() == nil {
				f.logEvery("reconcile", time.Minute, levelWarn, "repl: a full reconciliation could not run; trying again", "err", errText(err))
				sleepCtx(ctx, backoff)
				backoff = min(2*backoff, maxBackoff)
				continue
			}
		}
		f.mu.Lock()
		if f.resetGen == gen && f.cursor.Epoch == h.Epoch {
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
	after := f.pollFrom()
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
	run, err := f.reconcileOnce(ctx, h, gen, kindOf(reset))
	if err != nil && (reset || start) && !errors.Is(err, errEpochMoved) {
		// The reset's (or the start) reconciliation is still owed: the next
		// answer starts it.
		f.mu.Lock()
		if f.resetGen == gen && f.cursor.Epoch == h.Epoch {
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

// --- the catch-up ---------------------------------------------------------

// NotCaughtUpError is CatchUp's refusal: the follower could not be shown
// level with the position. Reasons say what was missing, in the words of
// the node's currency. It wraps the context's error only when the records
// up to the position were not received before the context ended (CatchUp's
// step 1): that, and only that, is a timeout. A unit still pending or
// failing, a reconciliation that could not run or is not clean, is a
// refusal whenever it is found, at the deadline too, and wraps nothing.
//
// errors.As finds a *NotCaughtUpError in a timeout too, so a caller asks in
// this order: errors.Is(err, context.DeadlineExceeded) first, a timeout
// (504 TIMEOUT); then errors.As(err, &nc), a refusal with nc.Reasons (409
// NOT_PROMOTABLE). Any other error is neither: CatchUp's own refusal of the
// position (another epoch, a reset, Run not running). A stand-in for
// CatchUp outside this package answers a timeout with the context's error
// itself, which the first question finds the same way.
type NotCaughtUpError struct {
	Reasons []string
	err     error // the context's error, when the records were not received in time
}

func (e *NotCaughtUpError) Error() string {
	return "repl: not caught up: " + strings.Join(e.Reasons, "; ")
}

func (e *NotCaughtUpError) Unwrap() error { return e.err }

const (
	// catchUpPoll bounds each of CatchUp's waits between looks.
	catchUpPoll = 200 * time.Millisecond
	// maxPendingNamed bounds the pending units a NotCaughtUpError names,
	// as the node's currency bounds the failing ones.
	maxPendingNamed = 5
)

// errNotRunning: CatchUp's records come from Run, which is not running.
var errNotRunning = errors.New("repl: the catch-up needs the follower running (Run), which receives the records")

// CatchUp shows that this follower holds everything the writer held at to
// (a switchover's target, at the position W froze at). Run, beside
// it, receives the records; CatchUp
//
//  1. waits until the cursor is at or past to in to's epoch;
//  2. runs a reconciliation that keeps the cursor, from digests the writer
//     walked at or past to, so that a change the journal missed is found;
//  3. waits until that run finished clean, nothing is pending (statistics
//     and a container's files included), and the newest reconciliation is
//     clean. It applies pending units inline meanwhile, beside Run's
//     workers.
//
// A position of another epoch than this node's, a reset while it waits (a
// 410, a new writer boot, an epoch change), or Run not running, is an
// error: the follower is then at another position, not behind this one, or
// cannot be. ctx ending is a *NotCaughtUpError, which wraps ctx's error
// only in step 1. A run that is not clean, CatchUp's own or a newer one, is
// a *NotCaughtUpError at once, without waiting for ctx. CatchUp moves
// no cursor.
func (f *Follower) CatchUp(ctx context.Context, to journal.Position) error {
	f.mu.Lock()
	gen := f.resetGen
	f.mu.Unlock()
	moved := func() error {
		if !f.running.Load() {
			return errNotRunning
		}
		epoch := f.o.Epoch()
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case epoch != to.Epoch:
			return fmt.Errorf("repl: the catch-up's position %v is not of this node's epoch %d", to, epoch)
		case f.resetGen != gen || f.due:
			return errors.New("repl: the follower reset during the catch-up (a 410, a new writer boot or an epoch change), so it is not at the position")
		case f.cursor.Epoch > to.Epoch:
			return fmt.Errorf("repl: the follower went on into epoch %d during the catch-up", f.cursor.Epoch)
		}
		return nil
	}

	// 1. Every record up to to: not received in time is a timeout.
	for {
		if err := moved(); err != nil {
			return err
		}
		f.mu.Lock()
		reached := f.cursor.Epoch == to.Epoch && f.cursor.Seq >= to.Seq
		ch := f.changed
		f.mu.Unlock()
		if reached {
			break
		}
		if !waitChange(ctx, ch) {
			return f.notCaughtUp(to, nil, nil, ctx.Err())
		}
	}

	// 2. The reconciliation from digests walked at or past to.
	var run *reconRun
	for backoff := minBackoff; ; backoff = min(2*backoff, maxBackoff) {
		if err := moved(); err != nil {
			return err
		}
		r, err := f.reconcileOnce(ctx, to, gen, runCatchUp)
		if err == nil {
			run = r
			break
		}
		if errors.Is(err, errEpochMoved) {
			continue // moved says how
		}
		if ctx.Err() != nil {
			return f.notCaughtUp(to, nil, err, nil)
		}
		f.logEvery("catchup", time.Minute, levelWarn, "repl: the catch-up's reconciliation could not run; trying again", "err", errText(err))
		sleepCtx(ctx, backoff)
	}

	// 3. Applied, all of it, and clean.
	for {
		if err := moved(); err != nil {
			return err
		}
		f.mu.Lock()
		done := closed(run.done)
		unclean := run.unknown || run.residual
		// The newest run (CatchUp's, or one that started after it) finished
		// unclean: nothing changes that until another run.
		newest := f.curRun
		newestUnclean := newest != nil && closed(newest.done) && (newest.unknown || newest.residual)
		level := done && !unclean && len(f.pending) == 0 && f.reconcileClean
		names := make([]string, 0, len(f.pending))
		for n := range f.pending {
			names = append(names, n)
		}
		ch := f.changed
		f.mu.Unlock()
		switch {
		case level:
			return nil
		case done && unclean, newestUnclean, ctx.Err() != nil:
			return f.notCaughtUp(to, run, nil, nil)
		}
		sort.Strings(names)
		worked := false
		for _, n := range names {
			if ctx.Err() != nil {
				break
			}
			worked = f.attempt(ctx, n) || worked
		}
		if !worked {
			waitChange(ctx, ch)
		}
	}
}

// waitChange waits for ch, catchUpPoll or ctx; false once ctx ended.
func waitChange(ctx context.Context, ch <-chan struct{}) bool {
	t := time.NewTimer(catchUpPoll)
	defer t.Stop()
	select {
	case <-ch:
	case <-t.C:
	case <-ctx.Done():
	}
	return ctx.Err() == nil
}

// closed reports whether ch is closed.
func closed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// notCaughtUp is the *NotCaughtUpError for where the follower stands now:
// run is CatchUp's reconciliation (nil before it ran), runErr why it could
// not run, and timeout the context's error when the records were not
// received in time (nil for every refusal).
func (f *Follower) notCaughtUp(to journal.Position, run *reconRun, runErr, timeout error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	var reasons []string
	if f.cursor.Epoch != to.Epoch || f.cursor.Seq < to.Seq {
		reasons = append(reasons, fmt.Sprintf("records up to %v not received yet", to))
	}
	if runErr != nil {
		reasons = append(reasons, "the catch-up's reconciliation could not run: "+errText(runErr))
	}
	pending := f.pendingReasonsLocked()
	switch {
	case run == nil:
	case run.unknown || run.residual:
		reasons = append(reasons, "the catch-up's reconciliation is not clean")
	case !closed(run.done) && len(pending) == 0:
		reasons = append(reasons, "the catch-up's reconciliation has not finished")
	}
	reasons = append(reasons, pending...)
	if run != nil && !run.unknown && !run.residual && !f.reconcileClean {
		reasons = append(reasons, "the last reconciliation is not clean")
	}
	if len(reasons) == 0 {
		reasons = append(reasons, "the catch-up ended before it was confirmed")
	}
	return &NotCaughtUpError{Reasons: reasons, err: timeout}
}

// pendingReasonsLocked names what is pending, as the node's currency does:
// each unit that keeps failing with its cause, then the others; at most
// maxPendingNamed, then a count.
func (f *Follower) pendingReasonsLocked() []string {
	names := make([]string, 0, len(f.pending))
	for n := range f.pending {
		names = append(names, n)
	}
	sort.Strings(names)
	var failing, other []string
	for _, n := range names {
		p := f.pending[n]
		switch {
		case p.failing != "":
			failing = append(failing, n+" cannot be applied: "+p.failing)
		case p.u.Kind == units.SiteStats:
			other = append(other, n+" not applied yet (statistics)")
		case p.containerFiles():
			other = append(other, n+" not applied yet (container data)")
		default:
			other = append(other, n+" not applied yet")
		}
	}
	all := append(failing, other...)
	if len(all) > maxPendingNamed {
		all = append(all[:maxPendingNamed], fmt.Sprintf("%d more changes not applied", len(all)-maxPendingNamed))
	}
	return all
}
