package store

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/ittrail/sitebin.io/internal/ids"
)

// ErrSitesLost is CheckSites' answer for a data folder whose sites are not
// there although nobody deleted them. Its text is for the operator.
var ErrSitesLost = errors.New("the sites are missing, but nobody deleted them: sites/ in the data folder holds no site, and edit-index/ still names some. " +
	"Mount the disk that holds sites/, or restore the folder from a backup, and start Sitebin again. " +
	"Only if every site is really gone for good, empty the folder edit-index/ instead")

// checkSitesTries bounds how often CheckSites looks again because a site was
// deleted under it.
const checkSitesTries = 100

// CheckSites tells lost sites from deleted ones, for the data folder dataDir.
// It is the only place that does:
//
//	sites/ holds no site, but the edit index has an entry: ErrSitesLost.
//
// The disk of sites/ is not mounted then, or somebody emptied the folder, and
// New made an empty one. Whoever takes a site that is not there for a deleted
// one asks this first: a site's index entry comes after its folder (Create) and
// goes before it (Delete), so neither ever looks like a loss, nor does an
// instance without a site. A folder that cannot be read is its error, never an
// empty one.
//
// A follower's copy is not judged by it while it follows: the applier writes
// index entries and sites in any order.
//
// It reads up to the first site and the first entry only.
func CheckSites(dataDir string) error {
	for range checkSitesTries {
		// The index first: a site made after this look has no entry in it.
		link, err := firstEditLink(dataDir)
		if err != nil || link == "" {
			return err
		}
		if held, err := holdsSite(dataDir); err != nil || held {
			return err
		}
		// An entry that is still there was there all along. One that is gone
		// was the last site's, which was deleted meanwhile.
		_, err = os.Lstat(filepath.Join(dataDir, editIndexName, link))
		if err == nil {
			return ErrSitesLost
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return errors.New("store: the edit index changes too fast to be compared with the sites")
}

// CheckDeleted is for a site that has no folder in sites/: nil when it was
// deleted, as far as the data folder dataDir can tell, and otherwise why nobody
// may take it for that. Beside CheckSites it asks whether the edit index still
// names the site: some of the others may be there again.
//
// A cluster's follower may ask, too. While it applies what the writer has, the
// answer can be an error that ends by itself, and never a wrong nil.
func CheckDeleted(dataDir, viewID string) error {
	if err := CheckSites(dataDir); err != nil {
		return err
	}
	dir := filepath.Join(dataDir, editIndexName)
	var unread error
	link := ""
	err := eachEntry(dir, func(e fs.DirEntry) bool {
		if e.Type().IsRegular() {
			return false
		}
		target, err := os.Readlink(filepath.Join(dir, e.Name()))
		if err != nil && !errors.Is(err, fs.ErrNotExist) && unread == nil {
			unread = err
		}
		if err == nil && filepath.Base(target) == viewID {
			link = e.Name()
		}
		return link != ""
	})
	if err = cmp.Or(err, unread); link == "" {
		return err
	}
	return fmt.Errorf("site %s is missing, but nobody deleted it: %s/%s still names it. Is the disk that holds sites/ mounted?", viewID, editIndexName, link)
}

// checkSites is CheckSites for the store's own folder; nil on a follower.
func (s *Store) checkSites() error {
	if s.Follower() {
		return nil
	}
	return CheckSites(s.root)
}

// notFound is the answer for a site that is not there: ErrNotFound, or why
// that cannot be said.
func (s *Store) notFound() error {
	if err := s.checkSites(); err != nil {
		return err
	}
	return ErrNotFound
}

// firstEditLink is the name of one entry of the edit index, "" for none.
func firstEditLink(dataDir string) (link string, err error) {
	err = eachEntry(filepath.Join(dataDir, editIndexName), func(e fs.DirEntry) bool {
		link = e.Name()
		return true
	})
	return link, err
}

// holdsSite reports whether sites/ holds a site: a folder with a meta.json. A
// folder without one may be what something made below an empty mount point. One
// that cannot be looked into is the error, unless another folder is a site.
func holdsSite(dataDir string) (held bool, err error) {
	dir := filepath.Join(dataDir, sitesDirName)
	var unread error
	err = eachEntry(dir, func(e fs.DirEntry) bool {
		if e.Type().IsRegular() {
			return false
		}
		_, err := os.Stat(metaPath(filepath.Join(dir, e.Name())))
		if err != nil && !errors.Is(err, fs.ErrNotExist) && unread == nil {
			unread = fmt.Errorf("store: a site cannot be looked for: %w", err)
		}
		held = err == nil
		return held
	})
	if err == nil && !held {
		err = unread
	}
	return held, err
}

// eachEntry calls fn for the entries of dir that are named by an id, a few at a
// time, until fn reports true. A missing dir has none.
func eachEntry(dir string, fn func(fs.DirEntry) bool) error {
	f, err := os.Open(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	for {
		ents, err := f.ReadDir(16)
		for _, e := range ents {
			if ids.ValidID(e.Name()) && fn(e) {
				return nil
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
