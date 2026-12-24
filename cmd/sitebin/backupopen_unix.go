//go:build unix

package main

import (
	"io/fs"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// openInRoot opens name of r for reading, never blocking on a FIFO
// (O_NONBLOCK, harmless on a regular file). The root keeps the open inside
// it; a file swapped for a link is caught by the SameFile check after it.
func openInRoot(r *os.Root, name string) (*os.File, error) {
	return r.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}

// withOwner is info with its owner where an archive's header looks for it:
// that knows what package os answers, not what a walk of package fsx does.
func withOwner(info fs.FileInfo) fs.FileInfo {
	if st, ok := info.Sys().(*unix.Stat_t); ok {
		return ownedInfo{info, &syscall.Stat_t{Uid: st.Uid, Gid: st.Gid}}
	}
	return info
}

type ownedInfo struct {
	fs.FileInfo
	sys *syscall.Stat_t
}

func (o ownedInfo) Sys() any { return o.sys }

// identity is which file info is of, and how many names it has.
func identity(info fs.FileInfo) (id fileID, names uint64) {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return fileID{uint64(st.Dev), uint64(st.Ino)}, uint64(st.Nlink)
	}
	return fileID{}, 0
}

// onDisk is how much of the open file f, seen as info, is on the disk and no
// hole. A file system that stores less than was written, because it compresses,
// has all of it.
func onDisk(f *os.File, info fs.FileInfo) int64 {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int64(st.Blocks)*512 >= info.Size() {
		return info.Size()
	}
	return dataIn(f, info.Size())
}
