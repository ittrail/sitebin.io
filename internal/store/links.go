package store

import (
	"errors"
	"log/slog"
	"os"
)

// linkExists reports whether an index link entry exists (even if dangling).
func linkExists(linkPath string) bool {
	_, err := os.Lstat(linkPath)
	return err == nil
}

// linkDangling reports whether linkPath exists but its target does not.
func linkDangling(linkPath string) bool {
	if _, err := os.Lstat(linkPath); err != nil {
		return false
	}
	_, err := os.Stat(linkPath)
	return err != nil
}

// PruneDanglingLinks removes the index entries DanglingIndexLinks finds,
// each as a change of its own that marks the entry's unit, and reports how
// many it removed. A link it cannot remove is logged, and the rest go on; a
// listing that fails is the error. So is ErrSitesLost, while the sites are
// missing: their links are what finds them once they are back. In follower
// mode it is ErrFollower and removes nothing: the cleanup sweep calls it.
func (s *Store) PruneDanglingLinks() (int, error) {
	o, err := s.begin()
	if err != nil {
		return 0, err
	}
	defer o.done()
	dangling, err := s.DanglingIndexLinks()
	if err != nil {
		return 0, err
	}
	if err := s.checkSites(); err != nil {
		return 0, err
	}
	n := 0
	for _, link := range dangling {
		rel, err := s.relOf(link)
		if err != nil {
			slog.Error("cleanup: prune link", "link", link, "err", err)
			continue
		}
		err = o.change(func() error {
			err := os.Remove(link)
			o.mark(IndexUnit(rel), true)
			return err
		})
		if errors.Is(err, ErrFollower) {
			return n, err
		}
		if err != nil {
			slog.Error("cleanup: prune link", "link", link, "err", err)
			continue
		}
		slog.Info("cleanup: pruned dangling link", "link", link)
		n++
	}
	return n, nil
}
