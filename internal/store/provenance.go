package store

import (
	"os"
	"path/filepath"
	"time"

	"github.com/ittrail/sitebin.io/internal/provenance"
)

// The site's provenance log (see internal/provenance) lives beside meta.json,
// outside files/: it is the site's record, not its content, so it is never
// served, listed, zipped, counted against a quota or reachable from a
// container's bind mounts — and the site's folder going takes it along.

func provenancePath(siteDir string) string { return filepath.Join(siteDir, provenance.FileName) }

// RecordProvenance adds an entry to the site's log.
//
// It takes the site's stats lock, not the site lock: a record follows every
// write, and a streaming upload can hold the site lock for minutes. Delete
// takes the stats lock too, and the record refuses a site whose meta.json is
// gone, so a record racing a delete cannot recreate the deleted folder.
func (s *Store) RecordProvenance(site *Site, e provenance.Entry) error {
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	l := o.lockStats(site.ViewID)
	// Made after the lock's own mark, at its release: the entry is also a
	// fast mark, since a follower shows it without waiting.
	l.markFastToo()
	l.Lock()
	defer l.Unlock()
	if _, err := os.Stat(metaPath(site.dir)); err != nil {
		if os.IsNotExist(err) {
			return ErrNotFound
		}
		return err
	}
	return o.change(func() error { return provenance.Record(provenancePath(site.dir), e) })
}

// Provenance returns the site's log, oldest first.
func (s *Store) Provenance(site *Site) ([]provenance.Entry, error) {
	l := s.lockStatsQuiet(site.ViewID) // a read: its release marks nothing
	l.Lock()
	defer l.Unlock()
	return provenance.Read(provenancePath(site.dir))
}

// PurgeProvenance drops the site's entries older than before (the cleanup
// sweep passes now - provenance.Retention) and reports how many went.
//
// The sweep calls it for every site every round, so it marks site/<id>/stats
// only when it removed something (or failed, which may have): a follower
// fetches every unit marked. The mark follows the lock's release, as every
// mark does.
func (s *Store) PurgeProvenance(site *Site, before time.Time) (int, error) {
	o, err := s.begin()
	if err != nil {
		return 0, err
	}
	defer o.done()
	l := o.lockStatsIfChanged(site.ViewID)
	l.Lock()
	n := 0
	err = o.changeIf(func() (bool, error) {
		var err error
		n, err = provenance.Purge(provenancePath(site.dir), before)
		return n > 0, err
	})
	l.Unlock()
	return n, err
}
