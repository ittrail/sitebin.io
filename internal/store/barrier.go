package store

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// The write barrier: what makes follower mode a cut. When a cluster's writer
// turns follower at a planned switchover, every write the store has in
// flight either finishes, and is marked, before SetFollower(true) returns, or
// is refused quietly: nothing changed and nothing marked. A mark after the
// freeze would be lost to the journal, and a change without one would never
// reach the next writer.
//
// Every write method is an op: it calls begin() first and defers done().
// Each of its disk changes runs inside o.change(...), and its marked locks
// come from the op (o.lockSite, o.lockStats). Lock order: the barrier, then
// the unit locks.
//
//   - begin refuses once follower mode is on or being turned on. The ops
//     already in flight are what SetFollower drains, for at most
//     FollowerDrainMax: a long upload streaming at the moment is not waited
//     for.
//   - change is where follower mode is checked after entry, for every disk
//     change. It holds the barrier's read side for its body; when the op
//     holds a marked lock, the lock keeps the read side from then on until
//     its release has made its mark. So a change that ran is always marked
//     before the freeze completes, and the mark still follows its lock's
//     release (the observer's contract, changes.go).
//   - cutAtFreeze is the one other check: a file streaming into a live site
//     (writeFileIn's cutReader) asks it after each chunk it reads, so an
//     upload whose op has made no change yet stops at the freeze, removes
//     its temp file and releases the site lock, instead of holding the lock
//     for the rest of its body. Nothing it wrote was visible, so nothing is
//     marked.
//   - A refusal, at begin, at change or at the cut, makes the op quiet: its
//     marked locks release without a mark.
//
// The read side is two counters, not a sync.RWMutex: a change may begin
// inside another op's change (a nested Update), and a writer waiting on an
// RWMutex would block that inner reader for good.
//
// On a single instance nothing ever turns follower mode on and the barrier
// never closes; its cost is a few uncontended atomic operations per write,
// and no allocation: an op and its marked locks stay in the write's frame
// (BenchmarkBarrier), and the cut's reader takes the place of the
// io.LimitedReader a file write allocated before it.

// FollowerDrainMax bounds how long SetFollower(true) waits for the ops in
// flight. An op still running after it is cut at its next change.
const FollowerDrainMax = 10 * time.Second

// followerDrainMax and followerGitWait are FollowerDrainMax and the wait for
// the cancelled pushes; freezeWarnAfter is how long the freeze waits for the
// changes running before it logs that it still waits. Variables for the
// tests.
var (
	followerDrainMax = FollowerDrainMax
	followerGitWait  = 10 * time.Second
	freezeWarnAfter  = 10 * time.Second
)

// onFollowerDrain, when set, runs once SetFollower(true) closed the barrier
// to new ops and before it waits for the ones in flight; onFreeze once that
// wait ended, as the freeze begins: the moments a test waits for.
var onFollowerDrain, onFreeze func()

// FollowerHooks are SetFollower(true)'s test hooks, for the tests of other
// packages (UseFollowerHooksForTesting).
type FollowerHooks struct {
	// DrainMax replaces FollowerDrainMax, unless it is 0.
	DrainMax time.Duration
	// OnDrain runs once the barrier closed to new ops, before the wait for
	// the ones in flight.
	OnDrain func()
	// OnFreeze runs once that wait ended, as the freeze begins.
	OnFreeze func()
}

// UseFollowerHooksForTesting sets h until restore is called. The hooks are
// the package's, not a store's: never call it while a SetFollower runs, nor
// from tests that run in parallel.
func UseFollowerHooksForTesting(h FollowerHooks) (restore func()) {
	oldMax, oldDrain, oldFreeze := followerDrainMax, onFollowerDrain, onFreeze
	if h.DrainMax != 0 {
		followerDrainMax = h.DrainMax
	}
	onFollowerDrain, onFreeze = h.OnDrain, h.OnFreeze
	return func() { followerDrainMax, onFollowerDrain, onFreeze = oldMax, oldDrain, oldFreeze }
}

// barrier is the store's write barrier. See the comment above.
type barrier struct {
	turn     sync.Mutex  // one SetFollower at a time
	closing  atomic.Bool // begin refuses: follower mode is being turned on
	freezing atomic.Bool // change refuses: the freeze waits for the read side
	inflight atomic.Int64
	active   atomic.Int64 // changes running, and dirty marked locks not yet released
	idle     atomic.Pointer[chan struct{}]
	still    atomic.Pointer[chan struct{}]
	check    atomic.Pointer[func() error]
}

// wake closes the channel p holds, once.
func wake(p *atomic.Pointer[chan struct{}]) {
	if ch := p.Swap(nil); ch != nil {
		close(*ch)
	}
}

// await waits until n reads zero, for at most max (0: no bound), and reports
// whether it did. Whoever brings n to zero while the barrier closes wakes p:
// the channel is armed before n is read, so no wake-up is missed.
func await(n *atomic.Int64, p *atomic.Pointer[chan struct{}], max time.Duration) bool {
	var timeout <-chan time.Time
	if max > 0 {
		t := time.NewTimer(max)
		defer t.Stop()
		timeout = t.C
	}
	defer p.Store(nil)
	for {
		ch := make(chan struct{})
		p.Store(&ch)
		if n.Load() == 0 {
			return true
		}
		select {
		case <-ch:
		case <-timeout:
			return false
		}
	}
}

// askCheck is the write check's answer (SetWriteCheck), nil without one.
func (s *Store) askCheck() error {
	if p := s.bar.check.Load(); p != nil {
		return (*p)()
	}
	return nil
}

// SetWriteCheck sets a check that begin and every change ask after follower
// mode, and refuse with when it answers an error; nil clears it. The CLI sets
// it: a command stops writing as soon as its node is no longer the writer.
func (s *Store) SetWriteCheck(fn func() error) {
	if fn == nil {
		s.bar.check.Store(nil)
		return
	}
	s.bar.check.Store(&fn)
}

// begin enters a write: ErrFollower when follower mode is on or being
// turned on, else the write check's error, else the op the method runs as.
// The caller defers done.
//
// The op is a value: it lives in the caller's frame (its methods take its
// address there), so passing the barrier costs a write no allocation.
func (s *Store) begin() (op, error) {
	b := &s.bar
	b.inflight.Add(1)
	if b.closing.Load() || s.follower.Load() {
		s.leaveOp()
		return op{}, ErrFollower
	}
	if err := s.askCheck(); err != nil {
		s.leaveOp()
		return op{}, err
	}
	return op{s: s}, nil
}

func (s *Store) leaveOp() {
	if s.bar.inflight.Add(-1) == 0 && s.bar.closing.Load() {
		wake(&s.bar.idle)
	}
}

// enterRead takes the barrier's read side, unless the freeze has begun.
func (s *Store) enterRead() bool {
	b := &s.bar
	b.active.Add(1)
	if b.freezing.Load() || s.follower.Load() {
		s.leaveRead()
		return false
	}
	return true
}

func (s *Store) leaveRead() {
	if s.bar.active.Add(-1) == 0 && s.bar.freezing.Load() {
		wake(&s.bar.still)
	}
}

// observe hands a mark to the observer, if there is one.
func (s *Store) observe(unit string, fast bool) {
	if p := s.observer.Load(); p != nil {
		(*p)(unit, fast)
	}
}

// markIfOpen marks unit unless the freeze has begun: a mark that no change
// of an op vouches for (code outside the store, a lock released without a
// change) is never made after the freeze.
func (s *Store) markIfOpen(unit string, fast bool) {
	if s.observer.Load() == nil || !s.enterRead() {
		return
	}
	s.observe(unit, fast)
	s.leaveRead()
}

// SetFollower turns follower mode on or off. Off is a promotion: writes work
// again.
//
// On: begin refuses from now on; the ops in flight are waited for, at most
// FollowerDrainMax; every registered push is cancelled and waited for, at
// most 10 s; then the barrier's write side is taken — every change running
// ends, and every marked lock a change made dirty is released and marked —
// and the flag is set. A write still in flight from then on is refused at
// its next change, quietly, and a file streaming into a live site at its
// next chunk (cutAtFreeze).
func (s *Store) SetFollower(on bool) {
	b := &s.bar
	b.turn.Lock()
	defer b.turn.Unlock()
	if !on {
		s.follower.Store(false)
		s.freezeGitWrites(false)
		b.freezing.Store(false)
		b.closing.Store(false)
		return
	}
	if s.follower.Load() {
		return
	}
	b.closing.Store(true)
	if onFollowerDrain != nil {
		onFollowerDrain()
	}
	if !await(&b.inflight, &b.idle, followerDrainMax) {
		slog.Warn("store: writes still in flight as follower mode comes on; they are refused at their next change",
			"waited", followerDrainMax, "ops", b.inflight.Load())
	}
	s.stopGitWrites(followerGitWait)
	b.freezing.Store(true)
	if onFreeze != nil {
		onFreeze()
	}
	if !await(&b.active, &b.still, freezeWarnAfter) {
		// The freeze has no bound: a change that ran is marked before it
		// completes. Say once that it is still waiting, with the count only.
		slog.Warn("store: the freeze still waits for writes that changed the site to finish",
			"waited", freezeWarnAfter, "changes", b.active.Load())
		await(&b.active, &b.still, 0)
	}
	s.follower.Store(true)
}

// opHeld is how many unit locks an op holds at once without an allocation:
// Delete holds the site lock and the stats lock, and a borrow adds the
// caller's.
const opHeld = 4

// op is one write method's passage through the barrier. It is used by one
// goroutine at a time: the method's, or the one a Replacement or a
// StagedFile is driven from.
//
// No other object keeps a pointer to an op: the locks it holds point back
// to it only from the caller's frame. That keeps a write's op on its stack.
type op struct {
	s *Store
	// refused is the barrier's refusal; from then on the op is quiet.
	refused error
	// depth > 0 inside a change: a nested change of the same op runs as
	// part of it.
	depth int
	// held are the unit locks the op holds now, and a caller's lock it
	// borrowed (borrowSite), each in a slot that stays its own until it is
	// released (nil: free); more holds the slots past opHeld.
	held [opHeld]*unitLock
	more []*unitLock
	// unheldSite is a site whose lock the caller holds without a marked
	// lock to borrow: each change of the op marks it itself.
	unheldSite string
	ended      bool
}

// done leaves the barrier. It is deferred right after begin, and safe to
// call twice.
func (o *op) done() {
	if o == nil || o.ended {
		return
	}
	o.ended = true
	o.s.leaveOp()
}

// refuse makes the op quiet and answers err.
func (o *op) refuse(err error) error {
	o.refused = err
	return err
}

// change runs fn, one disk change, under the barrier's read side, after
// checking follower mode and the write check again. A refusal makes the op
// quiet and answers the refusal without running fn. Each marked lock the op
// holds is dirty afterwards: its release marks its unit, and it keeps the
// read side until then.
func (o *op) change(fn func() error) error {
	return o.changeIf(func() (bool, error) { return true, noRoom(fn()) })
}

// noRoom is err, as ErrTooLarge too when the file system refused a write
// because the site's folder is at its own limit there (the host's agent sets
// one for a container site): to the one who uploads it is the same thing.
func noRoom(err error) error {
	if errors.Is(err, syscall.EDQUOT) {
		return fmt.Errorf("%w: %w", ErrTooLarge, err)
	}
	return err
}

// changeIf is change for a write that may find nothing to do: the op's
// locks are dirty only when fn reports a change, or fails.
func (o *op) changeIf(fn func() (bool, error)) error {
	if o.depth > 0 {
		changed, err := fn()
		if changed || err != nil {
			o.dirty()
		}
		return err
	}
	if o.refused != nil {
		return o.refused
	}
	if o.pinned() {
		// A change of this op already ran and is not marked yet: the freeze
		// cannot complete before this op's locks are released, so the op
		// finishes what it began (a saved file's expiry renewal, say)
		// rather than end half done.
		o.s.bar.active.Add(1)
	} else {
		if !o.s.enterRead() {
			return o.refuse(ErrFollower)
		}
		if err := o.s.askCheck(); err != nil {
			o.s.leaveRead()
			return o.refuse(err)
		}
	}
	o.depth++
	changed, err := fn()
	o.depth--
	if changed || err != nil {
		o.dirty()
		if o.unheldSite != "" {
			o.s.observeSite(o.unheldSite)
		}
	}
	o.s.leaveRead()
	return err
}

// cutAtFreeze is the barrier's check between two chunks of a file that
// streams into a live site under its lock (writeFileIn): once the freeze
// has begun, an op none of whose changes ran is refused, quietly, as its
// next change would be. A long upload must not keep the site lock, and with
// it the site's manifest, for the rest of its body: a switchover's target
// waits for that manifest. An op inside a change, or one whose change ran
// (pinned), finishes, as change lets it.
func (o *op) cutAtFreeze() error {
	if o.refused != nil {
		return o.refused
	}
	if o.depth > 0 || !(o.s.bar.freezing.Load() || o.s.follower.Load()) || o.pinned() {
		return nil
	}
	return o.refuse(ErrFollower)
}

// hold puts a unit lock in a free slot of the op's and answers the slot.
func (o *op) hold(e *unitLock) int {
	for i := range o.held {
		if o.held[i] == nil {
			o.held[i] = e
			return i
		}
	}
	for i := range o.more {
		if o.more[i] == nil {
			o.more[i] = e
			return opHeld + i
		}
	}
	o.more = append(o.more, e)
	return opHeld + len(o.more) - 1
}

// at is the unit lock in slot i.
func (o *op) at(i int) *unitLock {
	if i < opHeld {
		return o.held[i]
	}
	return o.more[i-opHeld]
}

// free empties slot i.
func (o *op) free(i int) {
	if i < opHeld {
		o.held[i] = nil
		return
	}
	o.more[i-opHeld] = nil
}

// drop forgets a unit lock the op no longer holds: a borrow's end.
func (o *op) drop(e *unitLock) {
	for i := range o.held {
		if o.held[i] == e {
			o.held[i] = nil
			return
		}
	}
	for i := range o.more {
		if o.more[i] == e {
			o.more[i] = nil
			return
		}
	}
}

// pinned reports whether a lock the op holds is dirty: it holds a share of
// the read side until its release.
func (o *op) pinned() bool {
	for _, e := range o.held {
		if e != nil && e.dirty {
			return true
		}
	}
	for _, e := range o.more {
		if e != nil && e.dirty {
			return true
		}
	}
	return false
}

// dirty marks each held lock as changed. Called inside a change: the read
// side is held, so each lock may take its own share of it.
func (o *op) dirty() {
	for _, e := range o.held {
		o.dirtyLock(e)
	}
	for _, e := range o.more {
		o.dirtyLock(e)
	}
}

func (o *op) dirtyLock(e *unitLock) {
	if e != nil && !e.dirty {
		e.dirty = true
		o.s.bar.active.Add(1)
	}
}

// mark marks unit for a change that holds no lock of its unit (an index
// link, a zone file, a marker file). Inside a change it is the change's own
// mark; elsewhere it is made only while the barrier is open.
func (o *op) mark(unit string, fast bool) {
	if o.depth > 0 {
		o.s.observe(unit, fast)
		return
	}
	if o.refused == nil {
		o.s.markIfOpen(unit, fast)
	}
}

// observeSite hands a site's fast mark to the observer, if there is one; the
// unit's name is made only then.
func (s *Store) observeSite(viewID string) {
	if p := s.observer.Load(); p != nil {
		(*p)(SiteUnit(viewID), true)
	}
}

// markedLock is a unit's lock whose release marks the unit: always after a
// change ran under it, and, for a lock that is not quiet, also without one
// while the barrier is open and the op was not refused (a failed write marks
// too, which costs a follower one needless fetch). It has the methods of a
// mutex that callers use.
//
// It lives in its caller's frame, beside the op it points to, and nothing
// it holds is handed on: escape analysis does not tell its fields apart, so
// one field that escaped would move the op to the heap too. That is why the
// unit lock is found by its id and kept in the op's slot, not in a field of
// the lock, and why the unit's name is made at mark time.
type markedLock struct {
	o     *op
	slot  int    // the op's slot of the unit lock, while it is held
	id    string // the site's view id: the unit is site/<id> or its stats
	stats bool
	fast  bool
	quiet bool // marks only after a change
	// fastToo: the release marks the unit a second time, fast, after its
	// own mark (markFastToo).
	fastToo bool
}

func (l *markedLock) Lock() { l.lockUntil(time.Time{}) }

// lockUntil is Lock for at most until deadline (zero: no limit), and reports
// whether it holds the lock; without it there is nothing to unlock.
func (l *markedLock) lockUntil(deadline time.Time) bool {
	var e *unitLock
	if l.stats {
		e = l.o.s.statsLock(l.id)
	} else {
		e = l.o.s.siteLock(l.id)
	}
	if !lockUntil(&e.Mutex, deadline) {
		return false
	}
	e.marked = true
	l.slot = l.o.hold(e)
	return true
}

// errLockWait says that a lock was not free in time (lockUntil).
var errLockWait = errors.New("the lock is held")

// lockUntil takes m, waiting until deadline at most (zero: no limit), and
// reports whether it did. A mutex has no wait with an end, so it tries again
// and again, a little less often each time.
func lockUntil(m *sync.Mutex, deadline time.Time) bool {
	if deadline.IsZero() {
		m.Lock()
		return true
	}
	for pause := time.Millisecond; !m.TryLock(); pause = min(2*pause, 50*time.Millisecond) {
		left := time.Until(deadline)
		if left <= 0 {
			return false
		}
		time.Sleep(min(pause, left))
	}
	return true
}

// Unlock releases the lock, and then marks the unit.
func (l *markedLock) Unlock() {
	e := l.o.at(l.slot)
	l.o.free(l.slot)
	dirty := e.dirty
	e.dirty, e.marked = false, false
	e.Unlock()
	s := l.o.s
	switch {
	case dirty:
		s.observeLock(l)
		s.leaveRead()
	case l.o.depth > 0:
		// Taken and released inside a change: the change holds the read
		// side and vouches for the mark.
		s.observeLock(l)
	case !l.quiet && l.o.refused == nil:
		if s.observer.Load() != nil && s.enterRead() {
			s.observeLock(l)
			s.leaveRead()
		}
	}
}

// markFastToo makes the lock's release mark its unit a second time, fast,
// after its own mark.
func (l *markedLock) markFastToo() { l.fastToo = true }

// observeLock hands the lock's marks to the observer, if there is one; the
// unit's name is made only then.
func (s *Store) observeLock(l *markedLock) {
	p := s.observer.Load()
	if p == nil {
		return
	}
	unit := SiteUnit(l.id)
	if l.stats {
		unit = SiteStatsUnit(l.id)
	}
	(*p)(unit, l.fast)
	if l.fastToo {
		(*p)(unit, true)
	}
}

// lockSite is the site's exclusive lock; its release marks site/<id>.
func (o *op) lockSite(viewID string) *markedLock {
	return &markedLock{o: o, id: viewID, fast: true}
}

// lockSiteIfChanged is lockSite for a write that is often a no-op (the
// sweep's look for pipes): its release marks only after a change.
func (o *op) lockSiteIfChanged(viewID string) *markedLock {
	return &markedLock{o: o, id: viewID, fast: true, quiet: true}
}

// lockStats is the stats lock; its release marks site/<id>/stats, not fast
// (a page view must not queue a fetch of its own).
func (o *op) lockStats(viewID string) *markedLock {
	return &markedLock{o: o, id: viewID, stats: true}
}

// lockStatsIfChanged is lockStats for a write that is often a no-op (the
// sweep's purges): its release marks only after a change.
func (o *op) lockStatsIfChanged(viewID string) *markedLock {
	return &markedLock{o: o, id: viewID, stats: true, quiet: true}
}

// borrowSite is for a write whose caller already holds the site lock (the
// WebDAV handler, through WithLock): the caller's lock becomes this op's
// for its changes, so its release marks them. A caller that holds it
// without a marked lock leaves nothing to borrow; this op's changes then
// mark the site themselves.
func (o *op) borrowSite(viewID string) {
	if e := o.s.siteLock(viewID); e.marked {
		o.hold(e)
		return
	}
	o.unheldSite = viewID
}

// release ends a borrow: the lock is its holder's again.
func (o *op) release(viewID string) {
	o.drop(o.s.siteLock(viewID))
	o.unheldSite = ""
}

// unitLock is a unit's mutex, with what its holder's release must do.
// marked and dirty are set and read only by whoever holds the mutex: its
// marked lock, or a write the holder lets borrow it.
type unitLock struct {
	sync.Mutex
	// marked: a marked lock holds it, so a write that borrows it dirties it.
	marked bool
	// dirty: a change ran under it since it was taken. It then holds a share
	// of the barrier's read side until its release marks it.
	dirty bool
}

// siteLock and statsLock find a site's unit lock, made on first use. The
// map key is a copy, so the caller's id is never kept (see markedLock).
func (s *Store) siteLock(viewID string) *unitLock {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.locks[viewID]
	if !ok {
		l = &unitLock{}
		s.locks[strings.Clone(viewID)] = l
	}
	return l
}

func (s *Store) statsLock(viewID string) *unitLock {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.statsLocks[viewID]
	if !ok {
		l = &unitLock{}
		s.statsLocks[strings.Clone(viewID)] = l
	}
	return l
}
