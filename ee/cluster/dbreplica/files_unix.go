//go:build ee && unix

package dbreplica

import (
	"os"
	"path"
	"syscall"
)

// retry runs fn; see files_windows.go for why Windows needs more.
func retry(fn func() error) error { return fn() }

// giveParentsOwner gives rel, which this process just made, the owner of the
// folder it is in. It matters only for a command run as root: the server runs
// as the node's user and has to read what the command left.
func giveParentsOwner(root *os.Root, rel string) error {
	if os.Geteuid() != 0 {
		return nil
	}
	dir, err := root.Stat(path.Dir(rel))
	if err != nil {
		return err
	}
	fi, err := root.Lstat(rel)
	if err != nil {
		return err
	}
	want, ok := dir.Sys().(*syscall.Stat_t)
	have, ok2 := fi.Sys().(*syscall.Stat_t)
	if !ok || !ok2 || want.Uid == have.Uid && want.Gid == have.Gid {
		return nil
	}
	return root.Lchown(rel, int(want.Uid), int(want.Gid))
}
