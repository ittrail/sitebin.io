//go:build !unix

package main

import (
	"io/fs"
	"os"
)

// openInRoot is a plain open inside r where the platform has no O_NONBLOCK;
// the SameFile check after the open still catches a swapped file.
func openInRoot(r *os.Root, name string) (*os.File, error) { return r.Open(name) }

// withOwner: see backupopen_unix.go. There are no owners here.
func withOwner(info fs.FileInfo) fs.FileInfo { return info }

// identity and onDisk: see backupopen_unix.go. No container writes here.
func identity(fs.FileInfo) (fileID, uint64) { return fileID{}, 0 }

func onDisk(_ *os.File, info fs.FileInfo) int64 { return info.Size() }
