package store

import (
	"errors"
	"os"
)

// ErrFollower is what every writing method of a store in follower mode
// answers, before it touches disk: only the cluster's writer changes data,
// and a follower's tree is changed only by the replication applier, which
// does not go through the store.
var ErrFollower = errors.New("store: this node is a cluster follower; only the writer changes data")

// NewFollower opens a store over dataDir for a cluster follower: New without
// creating a single folder, with follower mode on before it returns.
func NewFollower(dataDir, baseDomain string, maxSiteBytes int64, maxFiles int) (*Store, error) {
	s := newStore(dataDir, baseDomain, maxSiteBytes, maxFiles)
	s.follower.Store(true)
	return s, nil
}

// Follower reports whether the store refuses writes. SetFollower, which
// turns it on or off, is the write barrier's (barrier.go).
func (s *Store) Follower() bool { return s.follower.Load() }

// openContent opens the site's content directory as an os.Root, creating it
// if it is missing on a writer; on a follower a missing folder is
// fs.ErrNotExist and nothing is created. Every file operation on a site's
// content goes through one.
//
// The reason is containers: a container site mounts the project's folders
// into code Sitebin does not control, and that code can create a symlink such
// as app/x -> /data. Resolving through an os.Root confines every path to the
// content directory with openat, so a link that leaves it is an error rather
// than a way into the instance's secret or another customer's site - and,
// unlike checking each component with Lstat first, it cannot be raced by a
// container swapping a directory for a link between the check and the use.
// The caller closes it.
func (s *Store) openContent(site *Site) (*os.Root, error) {
	dir := site.ContentDir()
	r, err := openReadable(dir)
	if err != nil && os.IsNotExist(err) && !s.follower.Load() {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
		r, err = openReadable(dir)
	}
	return r, err
}

// OpenContentRoot is openContent for the file surfaces outside the store
// (WebDAV, FTP, restore). The caller closes it.
func (s *Store) OpenContentRoot(site *Site) (*os.Root, error) { return s.openContent(site) }
