//go:build unix

package fsx

import (
	"errors"
	"io/fs"
	"os"
	"sort"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const (
	dirFlags  = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC
	fileFlags = unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC
)

// afterOpenDir, when set (tests only), runs after Walk opened a folder and
// before it reads its names: a test removes the folder there.
var afterOpenDir func(path string)

// withRootFD runs fn with the descriptor of root's own folder.
func withRootFD(root *os.Root, fn func(base int)) error {
	d, err := root.Open(".")
	if err != nil {
		return err
	}
	defer d.Close()
	rc, err := d.SyscallConn()
	if err != nil {
		return err
	}
	return rc.Control(func(fd uintptr) { fn(int(fd)) })
}

func ignoringEINTR(fn func() error) error {
	for {
		if err := fn(); err != unix.EINTR {
			return err
		}
	}
}

func openat(dir int, name string, flags int) (fd int, err error) {
	err = ignoringEINTR(func() error {
		var e error
		fd, e = unix.Openat(dir, name, flags, 0)
		return e
	})
	return fd, err
}

// refused reports the errors an open with O_NOFOLLOW (and O_DIRECTORY) gives
// for something that is not what was asked for: a link (ELOOP; EMLINK on
// the BSDs) or a non-folder where a folder belongs (ENOTDIR).
func refused(err error) bool {
	return err == unix.ELOOP || err == unix.EMLINK || err == unix.ENOTDIR
}

// openParents opens the folders on the way to rel's last component from
// base, by descriptor. It returns the last folder's descriptor (base itself
// for a one-component rel; the caller closes it when it is not base) and the
// last component. notDir is the error for something on the way that is no
// real folder.
func openParents(base int, rel string, notDir error) (dir int, leaf string, err error) {
	parts := strings.Split(rel, "/")
	dir = base
	for i, name := range parts[:len(parts)-1] {
		fd, err := openat(dir, name, dirFlags)
		if dir != base {
			unix.Close(dir)
		}
		if err != nil {
			p := strings.Join(parts[:i+1], "/")
			if refused(err) {
				return base, "", &fs.PathError{Op: "open", Path: p, Err: notDir}
			}
			return base, "", &fs.PathError{Op: "open", Path: p, Err: err}
		}
		dir = fd
	}
	return dir, parts[len(parts)-1], nil
}

// OpenRegular: see fsx.go.
func OpenRegular(root *os.Root, rel string) (*os.File, fs.FileInfo, error) {
	if !validRel(rel) {
		return nil, nil, invalid("open", rel)
	}
	fd := -1
	var oerr error
	if err := withRootFD(root, func(base int) { fd, oerr = openRegularAt(base, rel) }); err != nil {
		return nil, nil, err
	}
	if oerr != nil {
		return nil, nil, oerr
	}
	f := os.NewFile(uintptr(fd), rel)
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, st, nil
}

func openRegularAt(base int, rel string) (int, error) {
	dir, leaf, err := openParents(base, rel, ErrNotRegular)
	if err != nil {
		return -1, err
	}
	if dir != base {
		defer unix.Close(dir)
	}
	fd, err := openat(dir, leaf, fileFlags)
	if err != nil {
		if refused(err) {
			return -1, &fs.PathError{Op: "open", Path: rel, Err: ErrNotRegular}
		}
		return -1, &fs.PathError{Op: "open", Path: rel, Err: err}
	}
	var st unix.Stat_t
	if err := ignoringEINTR(func() error { return unix.Fstat(fd, &st) }); err != nil {
		unix.Close(fd)
		return -1, &fs.PathError{Op: "fstat", Path: rel, Err: err}
	}
	if uint32(st.Mode)&unix.S_IFMT != unix.S_IFREG {
		unix.Close(fd)
		return -1, &fs.PathError{Op: "open", Path: rel, Err: ErrNotRegular}
	}
	// O_NONBLOCK means nothing to a regular file's reads; cleared all the same.
	if err := unix.SetNonblock(fd, false); err != nil {
		unix.Close(fd)
		return -1, &fs.PathError{Op: "open", Path: rel, Err: err}
	}
	return fd, nil
}

// Walk: see fsx.go.
func Walk(root *os.Root, rel string, fn WalkFunc) error {
	if !validRel(rel) {
		return invalid("walk", rel)
	}
	var werr error
	if err := withRootFD(root, func(base int) { werr = walkFrom(base, rel, fn) }); err != nil {
		return err
	}
	return werr
}

func walkFrom(base int, rel string, fn WalkFunc) error {
	dir, leaf, err := openParents(base, rel, ErrNotDir)
	if errors.Is(err, fs.ErrNotExist) {
		return absent(err)
	}
	if err != nil {
		return err
	}
	if dir != base {
		defer unix.Close(dir)
	}
	info, err := lstatAt(dir, leaf)
	if errors.Is(err, unix.ENOENT) {
		return absent(&fs.PathError{Op: "lstat", Path: rel, Err: err})
	}
	if err != nil {
		return &fs.PathError{Op: "lstat", Path: rel, Err: err}
	}
	return visit(dir, leaf, rel, info, fn, 0)
}

// visit calls fn for p (the entry name in the open folder parent) and walks
// below it when it is a folder. depth is p's depth below the walk's start.
func visit(parent int, name, p string, info fs.FileInfo, fn WalkFunc, depth int) error {
	err := fn(p, info, func() (string, error) { return readlinkAt(parent, name) })
	if err == fs.SkipDir {
		return nil
	}
	if err != nil || !info.IsDir() {
		return err
	}
	if depth >= MaxDepth {
		return &fs.PathError{Op: "walk", Path: p, Err: ErrTooDeep}
	}
	fd, err := openat(parent, name, dirFlags)
	switch {
	case err == unix.ENOENT:
		return nil // vanished since it was listed
	case refused(err):
		return &fs.PathError{Op: "open", Path: p, Err: ErrNotDir} // no folder any more
	case err != nil:
		return &fs.PathError{Op: "open", Path: p, Err: err}
	}
	if err := unix.SetNonblock(fd, false); err != nil {
		unix.Close(fd)
		return &fs.PathError{Op: "open", Path: p, Err: err}
	}
	d := os.NewFile(uintptr(fd), p)
	defer d.Close()
	if afterOpenDir != nil {
		afterOpenDir(p)
	}
	names, err := d.Readdirnames(-1)
	if errors.Is(err, unix.ENOENT) {
		// Removed after it was opened (Linux's getdents then says ENOENT):
		// it vanished, with everything in it, as fs.WalkDir treats it. Its
		// siblings are walked on. Never return this ENOENT: it would read as
		// "the start is absent" and answer a truncated listing as complete.
		return nil
	}
	if err != nil {
		return &fs.PathError{Op: "readdir", Path: p, Err: err}
	}
	sort.Strings(names)
	dfd := int(d.Fd())
	for _, n := range names {
		child := p + "/" + n
		ci, err := lstatAt(dfd, n)
		if errors.Is(err, unix.ENOENT) {
			continue // vanished
		}
		if err != nil {
			return &fs.PathError{Op: "lstat", Path: child, Err: err}
		}
		if err := visit(dfd, n, child, ci, fn, depth+1); err != nil {
			return err
		}
	}
	return nil
}

// lstatAt is fstatat(dir, name, AT_SYMLINK_NOFOLLOW).
func lstatAt(dir int, name string) (fs.FileInfo, error) {
	s := &statInfo{name: name}
	err := ignoringEINTR(func() error { return unix.Fstatat(dir, name, &s.st, unix.AT_SYMLINK_NOFOLLOW) })
	if err != nil {
		return nil, err
	}
	return s, nil
}

// readlinkAt is readlinkat(dir, name), with a buffer that grows to fit.
func readlinkAt(dir int, name string) (string, error) {
	for n := 256; ; n *= 2 {
		buf := make([]byte, n)
		var k int
		err := ignoringEINTR(func() error {
			var e error
			k, e = unix.Readlinkat(dir, name, buf)
			return e
		})
		if err != nil {
			return "", &fs.PathError{Op: "readlink", Path: name, Err: err}
		}
		if k < n {
			return string(buf[:k]), nil
		}
	}
}

// statInfo is an fs.FileInfo from a stat buffer, as the os package builds
// one.
type statInfo struct {
	name string
	st   unix.Stat_t
}

func (s *statInfo) Name() string       { return s.name }
func (s *statInfo) Size() int64        { return s.st.Size }
func (s *statInfo) IsDir() bool        { return s.Mode().IsDir() }
func (s *statInfo) Sys() any           { return &s.st }
func (s *statInfo) ModTime() time.Time { return time.Unix(s.st.Mtim.Unix()) }

func (s *statInfo) Mode() fs.FileMode {
	raw := uint32(s.st.Mode)
	m := fs.FileMode(raw & 0o777)
	switch raw & unix.S_IFMT {
	case unix.S_IFBLK:
		m |= fs.ModeDevice
	case unix.S_IFCHR:
		m |= fs.ModeDevice | fs.ModeCharDevice
	case unix.S_IFDIR:
		m |= fs.ModeDir
	case unix.S_IFIFO:
		m |= fs.ModeNamedPipe
	case unix.S_IFLNK:
		m |= fs.ModeSymlink
	case unix.S_IFSOCK:
		m |= fs.ModeSocket
	}
	if raw&unix.S_ISGID != 0 {
		m |= fs.ModeSetgid
	}
	if raw&unix.S_ISUID != 0 {
		m |= fs.ModeSetuid
	}
	if raw&unix.S_ISVTX != 0 {
		m |= fs.ModeSticky
	}
	return m
}
