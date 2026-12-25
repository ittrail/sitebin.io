package fsx

import (
	"context"
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/unix"
)

// fsxattr is the kernel's struct fsxattr.
type fsxattr struct {
	xflags, extsize, nextents, projid, cowextsize uint32
	_                                             [8]byte
}

const (
	fsGetXattr   = 0x801c581f // FS_IOC_FSGETXATTR
	fsSetXattr   = 0x401c5820 // FS_IOC_FSSETXATTR
	xflagInherit = 0x200      // FS_XFLAG_PROJINHERIT
)

func attrOf(f *os.File, req uintptr, a *fsxattr) error {
	return ignoringEINTR(func() error {
		if _, _, e := unix.Syscall(unix.SYS_IOCTL, f.Fd(), req, uintptr(unsafe.Pointer(a))); e != 0 {
			return e
		}
		return nil
	})
}

// Project answers the project id of the open file or folder f, and whether
// what is made in the folder gets it too. Where the file system knows no
// projects the id is 0, as is that of a file in none.
func Project(f *os.File) (id uint32, inherit bool) {
	var a fsxattr
	if err := attrOf(f, fsGetXattr, &a); err != nil {
		return 0, false
	}
	return a.projid, a.xflags&xflagInherit != 0
}

// SetProject gives the file or the folder at name, below root, and everything
// in it the project id: the file system counts them together then, and a
// folder's new entries with them. Links and special files keep what they have,
// and so does what is gone meanwhile. What cannot be reached is left out, and
// the first such error is the answer once the rest is done.
//
// It goes through maxNames names at most (then ErrTooMany) and ends with ctx:
// whoever writes to the tree meanwhile could move one folder ahead of the walk
// again and again.
func SetProject(ctx context.Context, root *os.Root, name string, id uint32, maxNames int) error {
	name = filepath.FromSlash(name)
	f, fi, err := Open(root, name)
	if err != nil {
		return err
	}
	err = JoinProject(f, id)
	f.Close()
	if err != nil || !fi.IsDir() {
		return err
	}
	dir, err := root.OpenRoot(name)
	if err != nil {
		return err
	}
	defer dir.Close()
	var first error
	leave := func(_ string, err error) error {
		if first == nil && !errors.Is(err, fs.ErrNotExist) {
			first = err
		}
		return nil
	}
	// Each folder before what it lists: an entry made in between has the
	// project from the folder.
	err = WalkEntries(dir, maxNames, func(e Entry) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var fd int
		var err error
		switch {
		case e.Info.IsDir():
			fd, err = openat(e.in.fd, e.in.name, dirFlags)
		case e.Info.Mode().IsRegular():
			fd, err = openFileAt(e.in.fd, e.in.name, e.Path)
		default:
			return nil
		}
		if err != nil {
			return leave(e.Path, &fs.PathError{Op: "open", Path: e.Path, Err: err})
		}
		f := os.NewFile(uintptr(fd), e.Path)
		defer f.Close()
		if err := JoinProject(f, id); err != nil {
			return leave(e.Path, err)
		}
		return nil
	}, leave)
	if err != nil {
		return err
	}
	return first
}

// JoinProject gives the open file or folder alone the project id, and a folder
// passes it on to what is made in it from now on.
func JoinProject(f *os.File, id uint32) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	var a fsxattr
	if err := attrOf(f, fsGetXattr, &a); err != nil {
		return &fs.PathError{Op: "read project", Path: f.Name(), Err: err}
	}
	want := a
	want.projid = id
	if fi.IsDir() {
		want.xflags |= xflagInherit
	}
	if want == a {
		return nil
	}
	if err := attrOf(f, fsSetXattr, &want); err != nil {
		return &fs.PathError{Op: "set project", Path: f.Name(), Err: err}
	}
	return nil
}

// Into runs rename, which moves from, below src, to the path to, below dst.
//
// A container site's folder can be a project of its own, whose storage the
// file system limits (the host's agent sets it). The kernel moves nothing of
// another project into such a folder: EXDEV. What is moved is then given the
// folder's project, which counts it there from now on, and moved once more. That
// is not for a link itself, which has no project to set.
func Into(src *os.Root, from string, dst *os.Root, to string, rename func() error) error {
	err := rename()
	if !errors.Is(err, unix.EXDEV) {
		return err
	}
	d, fi, derr := Open(dst, filepath.Dir(filepath.FromSlash(to)))
	if derr != nil || !fi.IsDir() {
		return err
	}
	defer d.Close()
	id, inherit := Project(d)
	if !inherit {
		return err // two file systems
	}
	if serr := SetProject(context.Background(), src, from, id, math.MaxInt); serr != nil {
		return errors.Join(err, serr)
	}
	return rename()
}

// Out takes what was moved out of a folder with a project of its own (see
// Into) out of that project: it is counted there until then.
func Out(root *os.Root, name string) error {
	f, _, err := Open(root, name)
	if err != nil {
		return err
	}
	id, _ := Project(f)
	f.Close()
	if id == 0 {
		return nil
	}
	return SetProject(context.Background(), root, name, 0, math.MaxInt)
}

// Room is what still fits into dir where the file system limits the project
// dir is the folder of: its blocks and entries. beside is a folder of the same
// file system in no project; without a limit both have the same size.
func Room(dir, beside string) (bytes, entries int64, limited bool) {
	var in, out unix.Statfs_t
	if unix.Statfs(dir, &in) != nil || unix.Statfs(beside, &out) != nil || in.Blocks == out.Blocks && in.Files == out.Files {
		return 0, 0, false
	}
	return int64(in.Bavail) * int64(in.Bsize), int64(in.Ffree), true
}
