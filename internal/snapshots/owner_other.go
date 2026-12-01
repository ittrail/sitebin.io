//go:build !unix

package snapshots

import "io/fs"

// fileOwner has no owner to answer where there are no uids.
func fileOwner(fs.FileInfo) (uid, gid int, ok bool) { return 0, 0, false }

// fileID tells no file from another here: the names of a hard-linked file
// are copied one by one (the agent runs on unix hosts).
func fileID(fs.FileInfo) (id [2]uint64, shared bool) { return id, false }

// keepOwner has nothing to keep where there are no uids.
func keepOwner(string, fs.FileInfo) error { return nil }
