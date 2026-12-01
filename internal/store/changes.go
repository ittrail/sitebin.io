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
// Marks come from the write barrier's ops (barrier.go): a marked lock's
// release marks its unit after a change ran under it, and a change without
// a lock of its unit (an index link, a zone file) marks inside the change.
// A failed write marks too, which costs a follower one needless fetch; a
// write the barrier refused marks nothing, and nothing is marked once the
// freeze of SetFollower(true) began, unless a change made before it vouches
// for the mark. Reads mark nothing: they take the quiet lock variants.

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
// salts, the viewer layout). It does nothing without an observer, and
// nothing once the freeze began: that code is not an op of the barrier.
func (s *Store) MarkChanged(unit string, fast bool) { s.markIfOpen(unit, fast) }

// lockSiteQuiet is the site lock for a read: its release marks nothing.
func (s *Store) lockSiteQuiet(viewID string) *sync.Mutex { return &s.siteLock(viewID).Mutex }

// lockStatsQuiet is the stats lock for a read: its release marks nothing.
func (s *Store) lockStatsQuiet(viewID string) *sync.Mutex { return &s.statsLock(viewID).Mutex }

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
func (o *op) link(rel, viewID string) error {
	s := o.s
	return o.change(func() error {
		err := makeLink(filepath.Join(s.root, filepath.FromSlash(rel)), indexLinkTarget(rel, viewID), filepath.Join(s.sitesDir(), viewID))
		o.mark(IndexUnit(rel), true)
		return err
	})
}

// indexLinkTarget is the relative target of the index link rel to a site's
// folder: one ".." for every folder level the link sits below the data dir.
// The store and the replication applier both make index links with it.
func indexLinkTarget(rel, viewID string) string {
	return filepath.Join(strings.Repeat("../", strings.Count(rel, "/"))+sitesDirName, viewID)
}

// unlink removes the index link rel, tolerating its absence, and marks its
// unit.
func (o *op) unlink(rel string) error {
	s := o.s
	return o.change(func() error {
		err := os.Remove(filepath.Join(s.root, filepath.FromSlash(rel)))
		if os.IsNotExist(err) {
			err = nil
		}
		o.mark(IndexUnit(rel), true)
		return err
	})
}

// removeZoneFile removes one zone file and marks the zones unit, whatever
// came of it. The caller reads the error.
func (o *op) removeZoneFile(path string) error {
	return o.change(func() error {
		err := os.Remove(path)
		o.mark(UnitZones, true)
		return err
	})
}
