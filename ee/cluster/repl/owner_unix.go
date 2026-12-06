//go:build ee && unix

package repl

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// GiveNodeOwner gives path, which this process just created below dataDir's
// cluster folder, the owner of that folder: the node's user. It matters only
// for a CLI command run as root (a backup hook beside the snapshots agent, or
// docker exec -u 0); the server runs as the node's user and must open what
// the command left there. A process that is not root, or a path that already
// has that owner, changes nothing.
func GiveNodeOwner(dataDir, path string) error {
	if os.Geteuid() != 0 {
		return nil
	}
	want, ok, err := clusterOwner(dataDir)
	if err != nil || !ok {
		return err
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if cur, ok := fi.Sys().(*syscall.Stat_t); ok && cur.Uid == want.Uid && cur.Gid == want.Gid {
		return nil
	}
	return os.Lchown(path, int(want.Uid), int(want.Gid))
}

// CheckNodeFolder is asked by a CLI command run as root before it writes
// into dir, a folder right below dataDir's cluster folder: it refuses a dir
// that is a symbolic link, not a folder, or owned by anyone but the cluster
// folder's owner or root. The node's user could otherwise point root's
// write somewhere else and own what root leaves there (GiveNodeOwner). A
// folder that does not exist yet passes, since root creates it. It changes
// nothing, and a process that is not root passes at once.
func CheckNodeFolder(dataDir, dir string) error {
	if os.Geteuid() != 0 {
		return nil
	}
	fi, err := os.Lstat(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return err
	case fi.Mode()&os.ModeSymlink != 0:
		return fmt.Errorf("%s is a symbolic link; run as root, this command writes only into the node's own folder there: make it a folder of the node's user, or run the command as that user", dir)
	case !fi.IsDir():
		return fmt.Errorf("%s is not a folder; run as root, this command writes only into the node's own folder there", dir)
	}
	want, ok, err := clusterOwner(dataDir)
	if err != nil || !ok {
		return err
	}
	if cur, ok := fi.Sys().(*syscall.Stat_t); ok && cur.Uid != want.Uid && cur.Uid != 0 {
		return fmt.Errorf("%s belongs to uid %d, not to uid %d, the owner of the cluster folder; run as root, this command writes only into the node's own folder there", dir, cur.Uid, want.Uid)
	}
	return nil
}

// clusterOwner is the owner of dataDir's cluster folder; ok is false where
// the platform names none.
func clusterOwner(dataDir string) (*syscall.Stat_t, bool, error) {
	ref, err := os.Stat(filepath.Join(dataDir, "cluster"))
	if err != nil {
		return nil, false, err
	}
	st, ok := ref.Sys().(*syscall.Stat_t)
	return st, ok, nil
}
