package store

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/ids"
)

// Versions before a deleted site kept its meta.json until the end
// (remains.go) could leave the folder of a site they had not been able to
// remove whole: without meta.json, so that no list names it. Such a folder is
// told from one that lost its meta.json some other way, whose files may be
// all that is left of somebody's site, by what those versions did: they
// removed the links to the site first, and then everything they could.

// leftoverAge is how long a folder without meta.json must have been left
// alone before it counts as a leftover: a site that is just being made has no
// meta.json yet.
const leftoverAge = 24 * time.Hour

// Leftover is a site's folder that has no meta.json.
type Leftover struct {
	ViewID string
	// Changed is when something in the folder itself was last changed.
	Changed time.Time
	// Sure says that a delete left it: nothing leads to it, and it holds
	// nothing but what that delete could not remove, which Left names as the
	// owner knew it. Without, Why says what speaks against it, and Kind the
	// same without a name in it, for the log.
	Sure            bool
	Left, Why, Kind string
	// Fresh is a folder changed within the last day. It may be a site that is
	// just being made, or restored.
	Fresh bool
}

// Leftovers finds the sites' folders without meta.json, as of now. It changes
// nothing.
func (s *Store) Leftovers(now time.Time) ([]Leftover, error) {
	entries, err := os.ReadDir(s.sitesDir())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []Leftover
	for _, e := range entries {
		if !e.IsDir() || !ids.ValidID(e.Name()) {
			continue
		}
		if l, is := s.leftoverAt(e.Name(), now); is {
			out = append(out, l)
		}
	}
	return out, nil
}

// leftoverAt looks at one site's folder; false when it is none, or has a
// meta.json, or nobody can tell.
func (s *Store) leftoverAt(viewID string, now time.Time) (l Leftover, is bool) {
	if !ids.ValidID(viewID) {
		return l, false
	}
	dir := filepath.Join(s.sitesDir(), viewID)
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return l, false
	}
	if _, err := os.Lstat(metaPath(dir)); !errors.Is(err, fs.ErrNotExist) {
		return l, false
	}
	l = Leftover{ViewID: viewID, Changed: info.ModTime()}
	unsure := func(kind, why string) (Leftover, bool) {
		l.Kind, l.Why = kind, why
		return l, true
	}
	if l.Fresh = now.Sub(l.Changed) < leftoverAge; l.Fresh {
		return unsure("it was changed less than a day ago", "it was changed less than a day ago")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return unsure("it cannot be read: "+Kinds(err), err.Error())
	}
	defer root.Close()
	// A delete that stopped just before its end leaves an empty folder.
	if entries, err := os.ReadDir(dir); err == nil && len(entries) == 0 {
		l.Sure = true
		return l, true
	}
	if link := s.linkTo(info); link != "" {
		return unsure("a link still leads to it", "the link "+link+" still leads to it")
	}
	switch stuck, free, err := fsx.Stuck(root); {
	case err != nil:
		return unsure("it cannot be read: "+Kinds(err), err.Error())
	case free != "":
		return unsure("it holds files that a delete would have removed", "it holds a file that a delete would have removed: "+free)
	default:
		l.Sure, l.Left = true, ownersPath(stuck)
	}
	return l, true
}

// HasFolder reports whether a site's folder is on the disk, whatever is in it.
func (s *Store) HasFolder(viewID string) bool {
	if !ids.ValidID(viewID) {
		return false
	}
	_, err := os.Lstat(filepath.Join(s.sitesDir(), viewID))
	return !errors.Is(err, fs.ErrNotExist)
}

// linkTo names an index link that leads to the folder seen as info, or "".
func (s *Store) linkTo(info fs.FileInfo) string {
	links, err := s.linksIn(s.editIndexDir(), s.domainIndexDir(), s.addressIndexDir())
	if err != nil {
		return "index, which cannot be read,"
	}
	for _, p := range links {
		if leadsTo(p, info) {
			return p
		}
	}
	return ""
}

// linksIn lists the links of path addresses and those in the index folders
// dirs. err is the first of dirs that cannot be read; the links of the others
// are there all the same.
func (s *Store) linksIn(dirs ...string) (links []string, err error) {
	links = s.pathLinks()
	for _, dir := range dirs {
		entries, rerr := os.ReadDir(dir)
		if rerr != nil && !os.IsNotExist(rerr) && err == nil {
			err = rerr
		}
		for _, e := range entries {
			links = append(links, filepath.Join(dir, e.Name()))
		}
	}
	return links, err
}

// leadsTo reports whether the index link leads to the folder seen as info.
func leadsTo(link string, info fs.FileInfo) bool {
	to, err := os.Stat(link)
	return err == nil && os.SameFile(to, info)
}

// ClearLeftover removes the folder of a site that has no meta.json, if it is
// sure that a delete left it (Leftover.Sure) or force says so: the operator,
// who named it. What cannot be removed becomes a deleted site like any other,
// with a meta.json, and the error is ErrRemains; so it is for a folder that
// is kept because it may be something else. nil: there is no such folder.
func (s *Store) ClearLeftover(viewID string, now time.Time, force bool) error {
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	l, is := s.leftoverAt(viewID, now)
	if !is {
		return nil
	}
	if !l.Sure && !force {
		return &RemainsError{
			Lock: &SiteLock{At: l.Changed, By: LockByDelete, Reason: reasonNoSettings},
			Err:  fmt.Errorf("site folder %s without a meta.json: %s", viewID, l.Why),
		}
	}
	mode := ModeWebserver
	if l.Left != "" {
		mode = ModeContainer // nothing else makes a folder Sitebin cannot remove
	}
	site := &Site{ViewID: viewID, EditID: ids.NewEditID(), dir: filepath.Join(s.sitesDir(), viewID)}
	site.Meta = Meta{ID: viewID, EditID: site.EditID, Mode: mode, CustomDomains: []string{}, CreatedAt: l.Changed.UTC(), UpdatedAt: l.Changed.UTC()}
	return s.deleteChecked(site, func(m *Meta) error {
		if m != nil && m.Deleting() {
			return nil // it has been made a deleted site
		}
		if _, err := os.Lstat(metaPath(site.dir)); !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("site folder %s has a meta.json again: it is kept", viewID)
		}
		return nil
	})
}
