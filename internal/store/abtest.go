package store

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/ittrail/sitebin.io/internal/ids"
)

// A test serves some visitors of a site another site's files, on the same
// address: the site itself is version a, the other one version b. It is
// stored on the site that owns the address, in Meta.Test. The other site
// carries only a hint, Meta.TestOf.
//
// The site's own meta.json is the truth. A hint counts only while the site
// it names runs a test against the hinted one (RunningTestOf), so one left
// behind by a crash, a deletion or a rollback is ignored, and never a reason
// to refuse or to serve anything.
//
// The two sites are written one after the other, each under its own site lock
// and never under both: the hint first, the test second. Whatever both must
// have in common is checked again at the second write. That no other test
// starts or ends on either of them in between is what lockTests is for.
//
// A test binds the sites of one owner. When one of the two goes to another
// owner alone, the test stays on the site it is stored on, for its owner to
// read and to end, and the hint counts for nothing in the new owner's hands:
// their site is free for a test of their own, and nothing has to be asked of,
// or told about, the owner it came from. Should it come back, the old test
// goes on; the site may then be in two at once, its own and the old one, each
// on its own address and with its own counts.
//
// Whether a test is in effect (both sites served as plain websites, the plan
// still allows it) is not stored here: the reader decides it per request.

var (
	// ErrTestRunning refuses a test with a site that is already in one, as
	// either version.
	ErrTestRunning = errors.New("a test is already running with this site")
	// ErrTestChanged refuses to end a test that is not the site's running one:
	// it ended meanwhile, or another one started.
	ErrTestChanged = errors.New("this test is not running any more")
	// ErrTestBusy refuses to start or end a test because a site of it is
	// being written to, or another start or end on it is under way, for longer
	// than testLockWait. Nothing was started or ended.
	ErrTestBusy = errors.New("one of the test's sites is being changed right now")
	// ErrTestEnding refuses to end a test with version a while version b's
	// files replace the site's own (Test.Ending).
	ErrTestEnding = errors.New("version b's files are replacing this site's own")
	// ErrOtherSite comes with an error of StartTest's that is about the test's
	// other site and not about the site the test is to run on.
	ErrOtherSite = errors.New("the other site of the test")
)

// testLockWait is how long a start or an end of a test waits for its locks, all
// of them together, before it answers ErrTestBusy: an upload holds its site's
// lock for as long as its body streams, which can be minutes. testHintWait is
// how long an ended test waits to clear its hint. Variables for the tests.
var (
	testLockWait = 5 * time.Second
	testHintWait = 250 * time.Millisecond
)

// TestVersion is one version of a test besides the site itself: another site
// and the share of the visitors, in percent, who are served its files.
type TestVersion struct {
	Key   string `json:"key"`
	Site  string `json:"site"` // view id
	Share int    `json:"share"`
}

// Test is a site's test. Goal is a copy taken at the start: editing or
// deleting the saved goal later does not change what the test measures.
// Versions is a list so that more can come; exactly one, key "b", is valid.
type Test struct {
	ID        string     `json:"id"`
	StartedAt time.Time  `json:"started_at"`
	EndedAt   *time.Time `json:"ended_at,omitempty"` // nil: running
	Outcome   string     `json:"outcome,omitempty"`  // "" | "a" | "b": the version kept at the end
	// Ending is "b" from the moment the first of the site's files goes for
	// version b's until the test has ended (Replacement.CommitEndingTest). Only
	// a server that stopped or a disk that failed in between leaves it there.
	// Then the site's files are version b's, or a part of them, and version a
	// cannot be kept any more. They can also still be all the site's own: the
	// server stopped before the first one went, or a follower that had heard of
	// the end and had no file yet became the writer. While it stands, everybody is served version b
	// from its own site, unless the test is paused, and nobody is counted for a
	// version. Another replacement of all files removes it.
	//
	// In a test that has ended it says that the end came without the rest of
	// the files (EndTest), and stays: it is about the end, not about the files
	// the site has got since.
	Ending   string        `json:"ending,omitempty"`
	Goal     AnalyticsGoal `json:"goal"`
	Versions []TestVersion `json:"versions"`
}

var testIDRE = regexp.MustCompile(`^[a-z0-9]{6}$`)

// Running reports whether the test has not ended. No test (nil) does not run.
func (t *Test) Running() bool { return t != nil && t.EndedAt == nil }

// Other is version b; false when there is no test, or it names none.
func (t *Test) Other() (TestVersion, bool) {
	if t != nil {
		for _, v := range t.Versions {
			if v.Key == "b" {
				return v, true
			}
		}
	}
	return TestVersion{}, false
}

// Validate checks the test by itself. That the other version is not the site
// the test is stored on is StartTest's to check, which knows both.
func (t Test) Validate() error {
	if !testIDRE.MatchString(t.ID) {
		return errors.New("a test id is 6 characters of a-z and 0-9")
	}
	if len(t.Versions) != 1 || t.Versions[0].Key != "b" {
		return errors.New(`a test has exactly one other version, with the key "b"`)
	}
	v := t.Versions[0]
	if !ids.ValidID(v.Site) {
		return errors.New("the other version is not a site")
	}
	switch v.Share {
	case 10, 20, 50:
	default:
		return errors.New("the share of the other version is 10, 20 or 50 percent")
	}
	return ValidTestGoal(t.Goal)
}

// ValidTestGoal checks a test's goal by the rules of a saved one, except that
// it needs no id: a test can measure a goal nobody saved.
func ValidTestGoal(g AnalyticsGoal) error {
	if g.ID != "" && !idRE.MatchString(g.ID) {
		return errors.New("a goal's id is up to 40 characters of a-z, 0-9, _ and -")
	}
	if !nameOK(g.Name) {
		return errors.New("a goal needs a name of 1 to 100 characters")
	}
	if err := analyticsTarget(g.Type, g.Value); err != nil {
		return fmt.Errorf("goal: %w", err)
	}
	return nil
}

// testLock is one site's lock for starting and ending tests.
type testLock struct {
	sync.Mutex
	users int // who hold it or wait for it, guarded by Store.mu; at 0 it goes
}

// lockTests takes the test locks of the two sites of a test until unlock.
// Whatever starts or ends a test holds them for its whole run. They protect
// what one of them reads on one site and then relies on while it writes the
// other: that neither site is in a running test, and that the hint of a running
// test is there. A site lock cannot do that, because it is never held for both.
//
// They come before every site lock, and nothing takes one while it holds a
// site lock: a delete takes none at all. The two are taken in the order of
// the view ids, so no two calls each hold what the other waits for. They are
// per site, not one for the store, because a call may wait for the site lock
// an upload holds, and only tests on the same sites should wait too.
//
// It gives up at deadline (zero: never) and then holds nothing.
func (s *Store) lockTests(x, y string, deadline time.Time) (unlock func(), ok bool) {
	views := []string{x, y}
	slices.Sort(views)
	views = slices.Compact(views)
	held := make([]*testLock, len(views))
	s.mu.Lock()
	for i, v := range views {
		l := s.testLocks[v]
		if l == nil {
			l = &testLock{}
			s.testLocks[v] = l
		}
		l.users++
		held[i] = l
	}
	s.mu.Unlock()
	locked := 0
	unlock = func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		for i, l := range held {
			if i < locked {
				l.Unlock()
			}
			if l.users--; l.users == 0 {
				delete(s.testLocks, views[i])
			}
		}
	}
	for _, l := range held {
		if !lockUntil(&l.Mutex, deadline) {
			unlock()
			return nil, false
		}
		locked++
	}
	return unlock, true
}

// onTestHint, when set, runs in StartTest between its two writes: the moment
// a test waits for.
var onTestHint func()

// StartTest starts t on a, with b as its other version, and replaces the
// ended test a may still hold. The caller has checked who may do that for
// both sites as it loaded them; so both must still have the owner a was
// loaded with (ErrNotOwner), and neither may be locked (ErrLocked) or in
// another running test (ErrTestRunning).
//
// still, when not nil, is the caller's own check that this has not changed:
// it gets each site's view id and its meta as it is now, before anything else
// is asked of the site, and an error from it refuses the start. It must not
// write, or take a site lock.
//
// b gets its hint first, under b's site lock; then a gets the test, under
// a's, with everything about both sites checked again there: b may have
// changed since its lock was released. A start refused or cut off in between
// leaves at most a hint that a does not confirm. An error about b is an
// ErrOtherSite too.
//
// It waits a moment for a site that is being written to, then answers
// ErrTestBusy.
//
// The caller holds no site lock (see lockTests).
func (s *Store) StartTest(a, b *Site, t Test, still func(viewID string, m *Meta) error) error {
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()

	t.EndedAt, t.Outcome, t.Ending, t.Versions = nil, "", "", slices.Clone(t.Versions)
	if t.StartedAt.IsZero() {
		t.StartedAt = time.Now()
	}
	t.StartedAt = t.StartedAt.UTC()
	if err := t.Validate(); err != nil {
		return err
	}
	if v, _ := t.Other(); v.Site != b.ViewID || b.ViewID == a.ViewID {
		return errors.New("the other version of a test is another site")
	}
	deadline := time.Now().Add(testLockWait)
	unlock, ok := s.lockTests(a.ViewID, b.ViewID, deadline)
	if !ok {
		return ErrTestBusy
	}
	defer unlock()

	owner := a.Meta.OwnerAccountID
	may := func(site *Site, m *Meta) error {
		if still != nil {
			if err := still(site.ViewID, m); err != nil {
				return err
			}
		}
		return s.canTest(m, site.ViewID, owner)
	}
	// Without this look at a first, a start that a refuses anyway would leave
	// its hint on b.
	fresh, err := s.ByViewID(a.ViewID)
	if err != nil {
		return err
	}
	if err := may(a, &fresh.Meta); err != nil {
		return err
	}
	// Without touch: a test on another site is no change of this one's
	// content or settings, so its "last change" stays.
	if err := s.updateUntil(b, func(m *Meta) error {
		if err := may(b, m); err != nil {
			return err
		}
		m.TestOf = a.ViewID
		return nil
	}, false, deadline, nil); err != nil {
		return otherSiteError{busyTest(err)}
	}
	if onTestHint != nil {
		onTestHint()
	}
	return busyTest(s.updateUntil(a, func(m *Meta) error {
		if err := may(a, m); err != nil {
			return err
		}
		other, err := s.ByViewID(b.ViewID)
		if err != nil {
			return otherSiteError{err}
		}
		if err := may(b, &other.Meta); err != nil {
			return otherSiteError{err}
		}
		m.Test = &t
		return nil
	}, true, deadline, nil))
}

// otherSiteError marks an error as one about the test's other site.
type otherSiteError struct{ error }

func (e otherSiteError) Unwrap() error        { return e.error }
func (e otherSiteError) Is(target error) bool { return target == ErrOtherSite }

// busyTest names a write that gave up waiting for its site's lock as the
// callers of this file know it.
func busyTest(err error) error {
	if errors.Is(err, errLockWait) {
		return ErrTestBusy
	}
	return err
}

// canTest refuses a site, given its fresh meta, that cannot enter a test of
// owner's: it is being deleted, belongs to somebody else, is locked, or is in a
// running test.
func (s *Store) canTest(m *Meta, viewID, owner string) error {
	switch {
	case m.Deleting():
		return ErrNotFound
	case m.OwnerAccountID != owner:
		return ErrNotOwner
	case m.Locked != nil:
		return ErrLocked
	}
	in, err := s.inRunningTest(m, viewID)
	if err != nil {
		return err
	}
	if in {
		return ErrTestRunning
	}
	return nil
}

// InRunningTest reports whether the site, as loaded, is in a running test, as
// either version. A test that names it but belongs to another owner does not
// count. A hinted site that cannot be read is an error, never a no.
func (s *Store) InRunningTest(site *Site) (bool, error) {
	return s.inRunningTest(&site.Meta, site.ViewID)
}

func (s *Store) inRunningTest(m *Meta, viewID string) (bool, error) {
	if m.Test.Running() {
		return true, nil
	}
	tested, err := s.RunningTestOf(viewID, m.TestOf)
	return tested != nil && tested.Meta.OwnerAccountID == m.OwnerAccountID, err
}

// RunningTestOf is the site `of`, which the site viewID names in its hint
// (Meta.TestOf), when it runs a test against viewID, and nil when it does
// not. A site that is gone confirms nothing; one that cannot be read is an
// error, never a no. Whether the test is in effect, or the two still have one
// owner, is the reader's to ask. It reads without a lock, so it may be asked
// under the other site's.
func (s *Store) RunningTestOf(viewID, of string) (*Site, error) {
	if of == "" {
		return nil, nil
	}
	site, err := s.ByViewID(of)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("the test of site %s: %w", of, err)
	}
	if v, ok := site.Meta.Test.Other(); !ok || v.Site != viewID || !site.Meta.Test.Running() {
		return nil, nil
	}
	return site, nil
}

// EndTest ends a's running test testID with the outcome "a" or "b"; when it
// is not a's running test (any more), ErrTestChanged. extra, when not nil,
// edits the same meta in the same write, under a's site lock; an error from it
// refuses the call with nothing written. The test stays on a, so its result
// can still be read. While version b's files are replacing a's own, "a" is
// ErrTestEnding, and "b" ends the test with the files that are there: the
// ended test keeps its Ending.
//
// It waits a moment for a site that is being written to, then answers
// ErrTestBusy with nothing written. The other site is not waited for: the end
// is written on a alone, and it asks nothing of the other site's owner.
//
// The hint on the other site is cleared afterwards, as far as that works at
// once: one that stays is ignored.
//
// The caller holds no site lock, and extra starts and ends no test (see
// lockTests).
func (s *Store) EndTest(a *Site, testID, outcome string, extra func(*Meta) error) error {
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	if outcome != "a" && outcome != "b" {
		return fmt.Errorf(`a test ends with version "a" or "b", not %q`, outcome)
	}
	return s.endingTest(a, testID, func(deadline time.Time) error {
		return s.updateUntil(a, func(m *Meta) error { return m.endTest(testID, outcome, extra) }, true, deadline, nil)
	})
}

// CommitEndingTest is Commit for a test that ends with its other version: r
// replaces the files of the site the test testID runs on, and the test ends
// with the outcome "b", under one hold of the site lock. So nobody writes to
// the site or ends the test in between, and nobody hears that the site keeps
// files that are gone. extra edits the meta in the write that ends the test, as
// EndTest's does; the SPA marker follows the SPAFallback it leaves.
//
// It waits a moment for a site that is being written to, then answers
// ErrTestBusy with nothing changed. What another failure leaves is Cleared's
// and Placed's to say: from Cleared on the test still runs and says that it is
// ending with version b (Test.Ending), and the same replacement again finishes
// it.
//
// A folder that refuses is given back with nothing locked (reclaiming), and the
// second try waits for its locks anew.
//
// The caller holds no site lock, and extra starts and ends no test (see
// lockTests).
func (r *Replacement) CommitEndingTest(testID string, extra func(*Meta) error) error {
	s := r.s
	r.end = func(o *op) error {
		meta, err := readMeta(r.site.dir)
		if err != nil {
			return err
		}
		if err := meta.endTest(testID, "b", extra); err != nil {
			return err
		}
		meta.Test.Ending = "" // all of the files are there
		// Before the end: after it, nobody could ask for a marker that failed.
		if err := o.setSPAMarker(r.site, meta.SPAFallback); err != nil {
			return err
		}
		meta.UpdatedAt = time.Now().UTC()
		if err := o.change(func() error { return writeMeta(r.site.dir, meta) }); err != nil {
			return err
		}
		r.site.Meta = meta
		return nil
	}
	return r.finish(func() error {
		o, err := s.begin()
		if err != nil {
			return err
		}
		defer o.done()
		return s.endingTest(r.site, testID, func(deadline time.Time) error {
			r.until = deadline
			return r.commit()
		})
	})
}

// endingTest runs end, which ends a's running test testID and waits for a's
// site lock until deadline at most, under the test locks of both sites, and
// clears the other site's hint afterwards.
func (s *Store) endingTest(a *Site, testID string, end func(deadline time.Time) error) error {
	// Which other site to lock is read before the lock: the versions of a test
	// never change. Whether it still runs is asked again under it.
	fresh, err := s.ByViewID(a.ViewID)
	if err != nil {
		return err
	}
	if !fresh.Meta.Test.Running() || fresh.Meta.Test.ID != testID {
		return ErrTestChanged
	}
	other, _ := fresh.Meta.Test.Other()
	deadline := time.Now().Add(testLockWait)
	unlock, ok := s.lockTests(a.ViewID, other.Site, deadline)
	if !ok {
		return ErrTestBusy
	}
	defer unlock()
	if err := end(deadline); err != nil {
		return busyTest(err)
	}
	if err := s.clearTestOf(other.Site, a.ViewID); err != nil {
		slog.Warn("test: could not clear the hint on the other site; it is ignored", "site", a.ViewID, "other", other.Site, "err", err)
	}
	return nil
}

// endTest ends the running test testID in m, with extra's edits (nil: none).
func (m *Meta) endTest(testID, outcome string, extra func(*Meta) error) error {
	if !m.Test.Running() || m.Test.ID != testID {
		return ErrTestChanged
	}
	ended := *m.Test
	if extra != nil {
		if err := extra(m); err != nil {
			return err
		}
	}
	if outcome == "a" && ended.Ending != "" {
		return ErrTestEnding
	}
	now := time.Now().UTC()
	ended.EndedAt, ended.Outcome = &now, outcome
	m.Test = &ended
	return nil
}

// HoldStill runs fn, with the site's meta as it is now, while nobody writes to
// the site: no upload, settings change or delete is under way or begins until
// it returns. A transfer over FTP holds nothing before its file is complete;
// until then Arriving names it. HoldStill waits a moment for a
// site that is being written to, then answers ErrTestBusy without running fn. A
// deleted site some of which is still there is ErrNotFound.
//
// Every write to the site waits for fn, so fn is short, and it changes nothing
// through the store, which would wait for itself. The caller holds no site
// lock.
func (s *Store) HoldStill(site *Site, fn func(Meta) error) error {
	l := s.lockSiteQuiet(site.ViewID)
	if !lockUntil(l, time.Now().Add(testLockWait)) {
		return ErrTestBusy
	}
	defer l.Unlock()
	meta, err := readMeta(site.dir)
	if errors.Is(err, fs.ErrNotExist) || err == nil && meta.Deleting() {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	return fn(meta)
}

// errKeepHint ends clearTestOf's update without a write.
var errKeepHint = errors.New("the hint stays")

// clearTestOf removes the hint of the ended test on site `of` from the site
// viewID; the caller holds the test locks of both. A hint that names another
// site stays, and so does a locked site's: it is evidence, changed by nobody
// but the operator. So does that of a site that is being written to.
func (s *Store) clearTestOf(viewID, of string) error {
	site, err := s.ByViewID(viewID)
	if err == nil {
		err = s.updateUntil(site, func(m *Meta) error {
			if m.TestOf != of || m.Locked != nil {
				return errKeepHint
			}
			m.TestOf = ""
			return nil
		}, false, time.Now().Add(testHintWait), nil)
	}
	if errors.Is(err, errKeepHint) || errors.Is(err, errLockWait) || errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

// SetQuotaABTests writes the site's stamp for tests and nothing else, not even
// updated_at: the cleanup sweep stamps every site an account already has, and
// what the plan allows is no change its owner made to the site.
func (s *Store) SetQuotaABTests(site *Site, v *bool) error {
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	return s.UpdateObserved(site, func(m *Meta) error {
		if v == nil {
			m.QuotaABTests = nil
		} else {
			b := *v
			m.QuotaABTests = &b
		}
		return nil
	})
}
