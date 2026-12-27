//go:build unix

package fsx

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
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
	return openFileAt(dir, leaf, rel)
}

// openFileAt opens the regular file leaf of the open folder dir; rel is its
// path, for the errors.
func openFileAt(dir int, leaf, rel string) (int, error) {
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

// nonblock is Open's flag: an open of a named pipe then returns at once.
const nonblock = unix.O_NONBLOCK

// noOpen reports an open of something that cannot be opened at all: a
// socket, or a device with no driver.
func noOpen(err error) bool {
	return errors.Is(err, unix.ENXIO) || errors.Is(err, unix.EOPNOTSUPP)
}

// Rename: see fsx.go. Both parent folders are opened through their own
// roots, and the rename is relative to the open folders.
func Rename(src *os.Root, from string, dst *os.Root, to string) error {
	return renameIn(src, from, dst, to, unix.Renameat)
}

// renameIn runs rename with the two folders from and to are in, both open, and
// their names in there.
func renameIn(src *os.Root, from string, dst *os.Root, to string, rename func(from int, name string, to int, newName string) error) error {
	open := func(root *os.Root, name string) (*os.File, error) {
		d, fi, err := Open(root, filepath.Dir(name))
		if err == nil && !fi.IsDir() {
			d.Close()
			return nil, &fs.PathError{Op: "rename", Path: name, Err: ErrNotDir}
		}
		return d, err
	}
	sd, err := open(src, from)
	if err != nil {
		return err
	}
	defer sd.Close()
	dd, err := open(dst, to)
	if err != nil {
		return err
	}
	defer dd.Close()
	err = Into(src, from, dst, to, func() error {
		return ignoringEINTR(func() error {
			return rename(int(sd.Fd()), filepath.Base(from), int(dd.Fd()), filepath.Base(to))
		})
	})
	if err != nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	return nil
}

// Walk: see fsx.go.
func Walk(root *os.Root, rel string, fn WalkFunc) error {
	if !validRel(rel) {
		return invalid("walk", rel)
	}
	var werr error
	if err := withRootFD(root, func(base int) { werr = walker{fn: fn.entries()}.from(base, rel) }); err != nil {
		return err
	}
	return werr
}

// WalkWithin: see fsx.go.
func WalkWithin(root *os.Root, rel string, b *Budget, fn WalkFunc) error {
	if !validRel(rel) {
		return invalid("walk", rel)
	}
	if err := b.Take(len(rel) + EntryCost); err != nil {
		return err
	}
	var werr error
	if err := withRootFD(root, func(base int) { werr = walker{fn: fn.entries(), budget: b}.from(base, rel) }); err != nil {
		return err
	}
	return werr
}

// WalkAll: see fsx.go.
func WalkAll(root *os.Root, fn WalkFunc, skip func(path string, err error) error) error {
	var werr error
	if err := withRootFD(root, func(base int) { werr = walker{fn: fn.entries(), skip: skip}.below(base, ".", ".", 0) }); err != nil {
		return err
	}
	return werr
}

// WalkEntries: see fsx.go.
func WalkEntries(root *os.Root, maxNames int, fn func(e Entry) error, skip func(path string, err error) error) error {
	var werr error
	if err := withRootFD(root, func(base int) {
		werr = walker{fn: fn, skip: skip, left: &maxNames}.below(base, ".", ".", 0)
	}); err != nil {
		return err
	}
	return werr
}

// folderRef is the open folder an entry was listed in, and its name there.
type folderRef struct {
	fd   int
	name string
}

// Readlink: see fsx.go.
func (e Entry) Readlink() (string, error) { return readlinkAt(e.in.fd, e.in.name) }

// Again: see fsx.go.
func (e Entry) Again() (Entry, error) {
	info, err := lstatAt(e.in.fd, e.in.name)
	if err != nil {
		return Entry{}, &fs.PathError{Op: "lstat", Path: e.Path, Err: err}
	}
	e.Info = info
	return e, nil
}

// Lchown: see fsx.go.
func (e Entry) Lchown(uid, gid int) error {
	err := ignoringEINTR(func() error { return unix.Fchownat(e.in.fd, e.in.name, uid, gid, unix.AT_SYMLINK_NOFOLLOW) })
	if err != nil {
		return &fs.PathError{Op: "lchown", Path: e.Path, Err: err}
	}
	return nil
}

// Open: see fsx.go.
func (e Entry) Open() (*os.File, fs.FileInfo, error) {
	fd, err := openFileAt(e.in.fd, e.in.name, e.Path)
	if err != nil {
		return nil, nil, err
	}
	f := os.NewFile(uintptr(fd), e.Path)
	st, err := f.Stat()
	if err == nil && !sameEntry(e.Info, st) {
		err = &fs.PathError{Op: "open", Path: e.Path, Err: ErrChanged}
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, st, nil
}

// walker is one walk: Walk's, whose every error ends it, WalkAll's or
// WalkEntries'.
type walker struct {
	fn     func(e Entry) error
	skip   func(path string, err error) error
	left   *int    // how many more names it goes through; nil: any
	budget *Budget // WalkWithin's
}

// entries is fn for a walker.
func (fn WalkFunc) entries() func(e Entry) error {
	return func(e Entry) error { return fn(e.Path, e.Info, e.Readlink) }
}

// namesAtOnce is how many names of a folder are read before they are counted.
const namesAtOnce = 1024

// names lists the open folder d, at path p, whose entries' paths begin with
// prefix. Where names are counted or have a budget it reads them in parts, so a
// folder of any size takes no more memory than there is room for.
func (w walker) names(d *os.File, p, prefix string) ([]string, error) {
	if w.left == nil && w.budget == nil {
		return d.Readdirnames(-1)
	}
	var all []string
	for {
		some, err := d.Readdirnames(namesAtOnce)
		if w.left != nil {
			if *w.left -= len(some); *w.left < 0 {
				return nil, &fs.PathError{Op: "walk", Path: p, Err: ErrTooMany}
			}
		}
		if w.budget != nil {
			for _, n := range some {
				if err := w.budget.Take(len(prefix) + len(n) + EntryCost); err != nil {
					return nil, err
				}
			}
		}
		all = append(all, some...)
		if err == io.EOF {
			return all, nil
		}
		if err != nil {
			return all, err
		}
	}
}

// broken is the walk's answer to a path it cannot go through.
func (w walker) broken(op, p string, err error) error {
	perr := &fs.PathError{Op: op, Path: p, Err: err}
	if w.skip == nil {
		return perr
	}
	return w.skip(p, perr)
}

// from walks the start rel below the open folder base.
func (w walker) from(base int, rel string) error {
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
	return w.visit(dir, leaf, rel, info, 0)
}

// visit calls fn for p (the entry name in the open folder parent) and walks
// below it when it is a folder. depth is p's depth below the walk's start.
func (w walker) visit(parent int, name, p string, info fs.FileInfo, depth int) error {
	err := w.fn(Entry{Path: p, Info: info, in: folderRef{parent, name}})
	if err == fs.SkipDir {
		return nil
	}
	if err != nil || !info.IsDir() {
		return err
	}
	if depth >= MaxDepth {
		return w.broken("walk", p, ErrTooDeep)
	}
	return w.below(parent, name, p, depth)
}

// below walks everything in the folder name of the open folder parent, whose
// path is p ("." for the walk's own root, which no path names).
func (w walker) below(parent int, name, p string, depth int) error {
	fd, err := openat(parent, name, dirFlags)
	switch {
	case err == unix.ENOENT:
		return nil // vanished since it was listed
	case refused(err):
		return w.broken("open", p, ErrNotDir) // no folder any more
	case err != nil:
		return w.broken("open", p, err)
	}
	if err := unix.SetNonblock(fd, false); err != nil {
		unix.Close(fd)
		return w.broken("open", p, err)
	}
	d := os.NewFile(uintptr(fd), p)
	defer d.Close()
	if afterOpenDir != nil {
		afterOpenDir(p)
	}
	prefix := p + "/"
	if p == "." {
		prefix = ""
	}
	names, err := w.names(d, p, prefix)
	if errors.Is(err, ErrTooMany) {
		return err
	}
	if errors.Is(err, unix.ENOENT) {
		// Removed after it was opened (Linux's getdents then says ENOENT):
		// it vanished, with everything in it, as fs.WalkDir treats it. Its
		// siblings are walked on. Never return this ENOENT: it would read as
		// "the start is absent" and answer a truncated listing as complete.
		return nil
	}
	if err != nil {
		return w.broken("readdir", p, err)
	}
	sort.Strings(names)
	dfd := int(d.Fd())
	for _, n := range names {
		child := prefix + n
		ci, err := lstatAt(dfd, n)
		if errors.Is(err, unix.ENOENT) {
			continue // vanished
		}
		if errors.Is(err, fs.ErrPermission) {
			// The folder may be listed but not searched: it is what cannot
			// be gone through, none of its names more than another.
			return w.broken("search", p, err)
		}
		if err != nil {
			if err := w.broken("lstat", child, err); err != nil {
				return err
			}
			continue
		}
		if err := w.visit(dfd, n, child, ci, depth+1); err != nil {
			return err
		}
	}
	return nil
}

// Closed: see fsx.go.
func Closed(root *os.Root, rel string) (closed string) {
	if !validRel(rel) {
		return ""
	}
	withRootFD(root, func(base int) { closed = closedAt(base, rel) })
	return closed
}

func closedAt(base int, rel string) string {
	parts := strings.Split(rel, "/")
	dir := base
	defer func() {
		if dir != base {
			unix.Close(dir)
		}
	}()
	for i, name := range parts {
		fd, err := openToWalk(dir, name)
		if errors.Is(err, fs.ErrPermission) {
			return strings.Join(parts[:i+1], "/")
		}
		if err != nil {
			return ""
		}
		if dir != base {
			unix.Close(dir)
		}
		dir = fd
	}
	return ""
}

// ClosedIn: see fsx.go.
func ClosedIn(dir *os.File, name string) bool {
	fd, err := openToWalk(int(dir.Fd()), name)
	if err != nil {
		return errors.Is(err, fs.ErrPermission)
	}
	unix.Close(fd)
	return false
}

// openToWalk opens the folder name of the open folder dir, if it may be read
// and searched.
func openToWalk(dir int, name string) (int, error) {
	fd, err := openat(dir, name, dirFlags) // needs read
	if err != nil {
		return -1, err
	}
	if _, err := lstatAt(fd, "."); err != nil { // needs search
		unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

// sameEntry reports whether two infos, the walk's own or os's, are of one
// file.
func sameEntry(a, b fs.FileInfo) bool {
	id := func(fi fs.FileInfo) (dev, ino uint64) {
		switch st := fi.Sys().(type) {
		case *unix.Stat_t:
			return uint64(st.Dev), uint64(st.Ino)
		case *syscall.Stat_t:
			return uint64(st.Dev), uint64(st.Ino)
		}
		return 0, 0
	}
	adev, aino := id(a)
	bdev, bino := id(b)
	return aino != 0 && adev == bdev && aino == bino
}

// sameFileSystem reports whether the folders seen as a and b are on one; also
// when nobody knows.
func sameFileSystem(a, b fs.FileInfo) bool {
	dev := func(fi fs.FileInfo) (uint64, bool) {
		switch st := fi.Sys().(type) {
		case *unix.Stat_t:
			return uint64(st.Dev), true
		case *syscall.Stat_t:
			return uint64(st.Dev), true
		}
		return 0, false
	}
	adev, aok := dev(a)
	bdev, bok := dev(b)
	return !aok || !bok || adev == bdev
}

// owns reports whether the permissions of the entry seen as info are the
// server's to set.
func owns(info fs.FileInfo) bool {
	uid := os.Geteuid()
	switch st := info.Sys().(type) {
	case *unix.Stat_t:
		return uid == 0 || uid == int(st.Uid)
	case *syscall.Stat_t:
		return uid == 0 || uid == int(st.Uid)
	}
	return false
}

// GiveFolders: see fsx.go.
func GiveFolders(root *os.Root, uid, gid int) (n int, err error) {
	g := giver{uid: uid, gid: gid}
	if err := withRootFD(root, func(base int) { g.from(base, ".", ".") }); err != nil {
		return 0, err
	}
	return g.n, g.err
}

type giver struct {
	uid, gid, n int
	err         error // the first
}

// from gives the folder name of the open folder parent, at path p, and those
// below it.
func (g *giver) from(parent int, name, p string) {
	failed := func(op string, err error) {
		if g.err == nil {
			g.err = &fs.PathError{Op: op, Path: p, Err: err}
		}
	}
	fd, err := openat(parent, name, dirFlags)
	if err != nil {
		if err != unix.ENOENT && !refused(err) { // gone, or no folder
			failed("open", err)
		}
		return
	}
	d := os.NewFile(uintptr(fd), p)
	defer d.Close()
	var st unix.Stat_t
	if err := ignoringEINTR(func() error { return unix.Fstat(fd, &st) }); err != nil {
		failed("stat", err)
	} else if st.Uid == 0 {
		if err := ignoringEINTR(func() error { return unix.Fchown(fd, g.uid, g.gid) }); err != nil {
			failed("chown", err)
		} else {
			g.n++
		}
	}
	names, err := d.Readdirnames(-1)
	if err != nil && !errors.Is(err, unix.ENOENT) {
		failed("readdir", err)
	}
	for _, n := range names {
		g.from(fd, n, p+"/"+n)
	}
}

// mayWrite reports whether the folder at dir can be written to as it is. It
// is opened like any other path in root and asked about itself, so that no
// lookup of its path ends outside root.
func mayWrite(root *os.Root, dir string) bool {
	f, _, err := Open(root, dir)
	if err != nil {
		return false
	}
	defer f.Close()
	return ignoringEINTR(func() error { return unix.Faccessat(int(f.Fd()), ".", unix.W_OK|unix.X_OK, 0) }) == nil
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
