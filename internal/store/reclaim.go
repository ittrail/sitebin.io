package store

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// reclaimPause is how long the reclaimer is not asked again for a site it
// could not help with: it starts a container each time.
const reclaimPause = time.Minute

// SetReclaimer installs the function that gives Sitebin the folders in a
// container site's files that belong to root, which it cannot remove
// (ext.ContainerReclaimer). files is the folder with them, relative to the
// data root and slash-separated: the site's files/, or one that a load of a
// dump set aside beside it (DatabaseSwapPrefix), each in a call of its own. fn
// is called with none of the store's locks held, from the calls that remove
// files, after they were refused; it may take a while. It reports whether it
// did its work, and says itself why not. Nil, or false, leaves them refused.
func (s *Store) SetReclaimer(fn func(viewID, files string) bool) { s.reclaimer = fn }

// reclaiming runs try, which removes files of the site and takes its locks
// itself, and when a folder refuses it that is not Sitebin's, once more after
// the reclaimer. try must bear running twice, and check anew what it may do.
func (s *Store) reclaiming(site *Site, try func() error) error {
	err := try()
	if !notOurs(err) || !s.reclaim(site) {
		return err
	}
	err = try()
	if notOurs(err) {
		s.pauseReclaim(site.ViewID)
	}
	return err
}

// notOurs reports whether err says that something could not be removed for lack
// of rights, although Sitebin gave itself those it can.
func notOurs(err error) bool {
	return errors.Is(err, ErrReadOnly) || errors.Is(err, ErrRemains) && errors.Is(err, fs.ErrPermission)
}

// reclaim asks the reclaimer for the site and reports whether it did its
// work. Only a site that is or was a container site has folders of root's:
// Docker made them.
func (s *Store) reclaim(site *Site) bool {
	if s.reclaimer == nil || site.Meta.Mode != ModeContainer && site.Meta.Container == nil {
		return false
	}
	s.mu.Lock()
	until, paused := s.reclaimPaused[site.ViewID]
	s.mu.Unlock()
	if paused && time.Now().Before(until) {
		return false
	}
	folders := mayHoldRoots(site)
	if len(folders) == 0 {
		return false // something else of the site's is in the way
	}
	did := false
	for _, dir := range folders {
		files, err := filepath.Rel(s.root, dir)
		did = err == nil && s.reclaimer(site.ViewID, filepath.ToSlash(files)) || did
	}
	if !did {
		s.pauseReclaim(site.ViewID)
	}
	return did
}

// mayHoldRoots are the folders of the site that a container had mounted: its
// files, unless a delete removed them already, and those a load of a dump set
// aside from them.
func mayHoldRoots(site *Site) (dirs []string) {
	if _, err := os.Lstat(site.FilesDir()); err == nil {
		dirs = append(dirs, site.FilesDir())
	}
	entries, _ := os.ReadDir(site.dir)
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), DatabaseSwapPrefix) {
			dirs = append(dirs, filepath.Join(site.dir, e.Name()))
		}
	}
	return dirs
}

func (s *Store) pauseReclaim(viewID string) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, until := range s.reclaimPaused {
		if now.After(until) {
			delete(s.reclaimPaused, id)
		}
	}
	if s.reclaimPaused == nil {
		s.reclaimPaused = map[string]time.Time{}
	}
	s.reclaimPaused[viewID] = now.Add(reclaimPause)
}
