//go:build ee && unix

package repl

import (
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
	ref, err := os.Stat(filepath.Join(dataDir, "cluster"))
	if err != nil {
		return err
	}
	want, ok := ref.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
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
