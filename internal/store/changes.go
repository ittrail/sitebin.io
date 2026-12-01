package store

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// The change observer: the store tells whoever listens (the cluster's
// journal, on a writer) which unit each write touched, so a follower knows
// what to fetch. One observer at most, set before the first write.
//
// The contract an observer keeps: each mark is made right after the release
// of its own lock - the site lock for a site unit, the stats lock for a stats
// unit - so an observer that looks the unit up finds it consistent. Inside
// Delete the stats mark therefore comes while the site lock is still held.
// An observer must neither block nor take a store lock: it is called on the
// write path.
//
// A failed write marks too, which costs a follower one needless fetch.
// Reads mark nothing: they take the quiet lock variants.

// OnUnitChanged sets the observer, or none with nil. Call it before the
// first write.
func (s *Store) OnUnitChanged(fn func(unit string, fast bool)) {
	if fn == nil {
		s.observer.Store(nil)
		return
	}
	s.observer.Store(&fn)
}

// MarkChanged reports a change to unit for code outside the store (the
// salts, the viewer layout). It does nothing without an observer.
func (s *Store) MarkChanged(unit string, fast bool) {
	if p := s.observer.Load(); p != nil {
		(*p)(unit, fast)
	}
}

// markedLock is a unit's lock whose release marks the unit. It has the
// methods of a mutex that callers use.
type markedLock struct {
	s    *Store
	mu   *sync.Mutex
	unit string
	fast bool
}

func (l *markedLock) Lock() { l.mu.Lock() }

// Unlock releases the lock, and then marks the unit.
func (l *markedLock) Unlock() {
	l.mu.Unlock()
	l.s.MarkChanged(l.unit, l.fast)
}

// lockSite is the site's exclusive lock; releasing it marks site/<id>.
func (s *Store) lockSite(viewID string) *markedLock {
	return &markedLock{s: s, mu: s.lockSiteQuiet(viewID), unit: SiteUnit(viewID), fast: true}
}

// lockStats is the stats lock; releasing it marks site/<id>/stats, not fast
// (a page view must not queue a fetch of its own).
func (s *Store) lockStats(viewID string) *markedLock {
	return &markedLock{s: s, mu: s.lockStatsQuiet(viewID), unit: SiteStatsUnit(viewID), fast: false}
}

// lockSiteQuiet is the site lock for a read: its release marks nothing.
func (s *Store) lockSiteQuiet(viewID string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.locks[viewID]
	if !ok {
		l = &sync.Mutex{}
		s.locks[viewID] = l
	}
	return l
}

// lockStatsQuiet is the stats lock for a read: its release marks nothing.
func (s *Store) lockStatsQuiet(viewID string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.statsLocks[viewID]
	if !ok {
		l = &sync.Mutex{}
		s.statsLocks[viewID] = l
	}
	return l
}

// relOf is an absolute path under the data dir as the slash path the unit
// names use. A path outside the data dir is an error.
func (s *Store) relOf(abs string) (string, error) {
	rel, err := filepath.Rel(s.root, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("store: %s is outside the data directory", abs)
	}
	return filepath.ToSlash(rel), nil
}

// link creates the index link rel (slash path below the data dir) to the
// site's folder, and marks the link's unit.
func (s *Store) link(rel, viewID string) error {
	err := makeLink(filepath.Join(s.root, filepath.FromSlash(rel)), indexLinkTarget(rel, viewID), filepath.Join(s.sitesDir(), viewID))
	s.MarkChanged(IndexUnit(rel), true)
	return err
}

// indexLinkTarget is the relative target of the index link rel to a site's
// folder: one ".." for every folder level the link sits below the data dir.
// The store and the replication applier both make index links with it.
func indexLinkTarget(rel, viewID string) string {
	return filepath.Join(strings.Repeat("../", strings.Count(rel, "/"))+sitesDirName, viewID)
}

// unlink removes the index link rel, tolerating its absence, and marks its
// unit.
func (s *Store) unlink(rel string) error {
	err := os.Remove(filepath.Join(s.root, filepath.FromSlash(rel)))
	if os.IsNotExist(err) {
		err = nil
	}
	s.MarkChanged(IndexUnit(rel), true)
	return err
}

// removeZoneFile removes one zone file and marks the zones unit, whatever
// came of it. The caller reads the error.
func (s *Store) removeZoneFile(path string) error {
	err := os.Remove(path)
	s.MarkChanged(UnitZones, true)
	return err
}
