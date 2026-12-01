//go:build unix

package snapshots

import (
	"io/fs"
	"os"
	"syscall"
)

// fileOwner answers the uid and gid of an entry fi describes.
func fileOwner(fi fs.FileInfo) (uid, gid int, ok bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return int(st.Uid), int(st.Gid), true
}

// fileID answers what identifies the file fi describes on its file system,
// and whether more names than this one share it: a carry keeps such names
// one file.
func fileID(fi fs.FileInfo) (id [2]uint64, shared bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return id, false
	}
	return [2]uint64{uint64(st.Dev), uint64(st.Ino)}, st.Nlink > 1
}

// keepOwner gives p the owner of fi, the entry it is a copy of: the agent
// runs as root, and what it copies into the instance's data must stay the
// instance's user's.
func keepOwner(p string, fi fs.FileInfo) error {
	uid, gid, ok := fileOwner(fi)
	if !ok {
		return nil
	}
	return os.Lchown(p, uid, gid)
}
