//go:build !unix

package fsx

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Windows has no FIFOs, so os.Root does the opening here; a link or
// junction on the way is caught by checking every folder to be a real one.

func linkLike(mode fs.FileMode) bool { return mode&(fs.ModeSymlink|fs.ModeIrregular) != 0 }

func realDir(fi fs.FileInfo) bool { return fi.IsDir() && !linkLike(fi.Mode()) }

// OpenRegular: see fsx.go. Every parent folder is opened by itself, one
// component at a time, and must be the real folder its name holds (checked
// again after the open, so a folder swapped for a link in between is
// caught); the file must be regular by Lstat and the very file opened
// (os.SameFile).
func OpenRegular(root *os.Root, rel string) (*os.File, fs.FileInfo, error) {
	if !validRel(rel) {
		return nil, nil, invalid("open", rel)
	}
	notRegular := &fs.PathError{Op: "open", Path: rel, Err: ErrNotRegular}
	parts := strings.Split(rel, "/")
	dir := root
	var opened []*os.Root
	defer func() {
		for _, r := range opened {
			r.Close()
		}
	}()
	for _, name := range parts[:len(parts)-1] {
		fi, err := dir.Lstat(name)
		if err != nil {
			return nil, nil, err
		}
		if !realDir(fi) {
			return nil, nil, notRegular
		}
		sub, err := dir.OpenRoot(name)
		if err != nil {
			return nil, nil, err
		}
		opened = append(opened, sub)
		held, err := sub.Stat(".")
		if err != nil {
			return nil, nil, err
		}
		again, err := dir.Lstat(name)
		if err != nil {
			return nil, nil, err
		}
		if !realDir(again) || !os.SameFile(held, again) {
			return nil, nil, notRegular
		}
		dir = sub
	}
	base := parts[len(parts)-1]
	fi, err := dir.Lstat(base)
	if err != nil {
		return nil, nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, nil, notRegular
	}
	f, err := dir.Open(base)
	if err != nil {
		return nil, nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if !st.Mode().IsRegular() || !os.SameFile(fi, st) {
		f.Close()
		return nil, nil, notRegular
	}
	return f, st, nil
}

// nonblock is Open's flag on unix; here nothing blocks an open.
const nonblock = 0

// noOpen: see fsx_unix.go.
func noOpen(error) bool { return false }

// Rename: see fsx.go. The folders on both ways are looked up through their
// own roots, which refuse a link that leaves them; the move itself is by name.
func Rename(src *os.Root, from string, dst *os.Root, to string) error {
	for _, e := range []struct {
		root *os.Root
		name string
	}{{src, from}, {dst, to}} {
		fi, err := e.root.Stat(filepath.Dir(e.name))
		if err != nil {
			return err
		}
		if !fi.IsDir() {
			return &fs.PathError{Op: "rename", Path: e.name, Err: ErrNotDir}
		}
	}
	return os.Rename(filepath.Join(src.Name(), from), filepath.Join(dst.Name(), to))
}

// Closed: see fsx.go.
func Closed(root *os.Root, rel string) string {
	if !validRel(rel) {
		return ""
	}
	parts := strings.Split(rel, "/")
	for i := range parts {
		p := strings.Join(parts[:i+1], "/")
		fi, err := root.Lstat(p)
		if err != nil || !realDir(fi) {
			return ""
		}
		d, err := root.Open(p)
		if errors.Is(err, fs.ErrPermission) {
			return p
		}
		if err != nil {
			return ""
		}
		d.Close()
	}
	return ""
}

// ClosedIn: see fsx.go. By name, below the folder's own.
func ClosedIn(dir *os.File, name string) bool {
	p := filepath.Join(dir.Name(), name)
	if fi, err := os.Lstat(p); err != nil || !realDir(fi) {
		return false
	}
	d, err := os.Open(p)
	if err != nil {
		return errors.Is(err, fs.ErrPermission)
	}
	d.Close()
	return false
}

func sameEntry(a, b fs.FileInfo) bool { return os.SameFile(a, b) }

// owns and mayWrite: see fsx_unix.go. Permission bits bind no folder here, and
// what an access list refuses is known only once it is tried.
func owns(fs.FileInfo) bool { return true }

func sameFileSystem(a, b fs.FileInfo) bool { return true } // the rename itself says so

func mayWrite(*os.Root, string) bool { return true }

// GiveFolders: see fsx.go.
func GiveFolders(*os.Root, int, int) (int, error) { return 0, errors.ErrUnsupported }

// Walk: see fsx.go. Every folder on the way to rel is checked by Lstat; the
// tree is walked with fs.WalkDir over the root, which lists links without
// following them.
func Walk(root *os.Root, rel string, fn WalkFunc) error {
	if !validRel(rel) {
		return invalid("walk", rel)
	}
	parts := strings.Split(rel, "/")
	for i := 1; i < len(parts); i++ {
		p := strings.Join(parts[:i], "/")
		fi, err := root.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			return absent(err)
		}
		if err != nil {
			return err
		}
		if !fi.IsDir() {
			return &fs.PathError{Op: "walk", Path: p, Err: ErrNotDir}
		}
	}
	fi, err := root.Lstat(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return absent(err)
	}
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		if err := fn(rel, fi, func() (string, error) { return root.Readlink(rel) }); err != fs.SkipDir {
			return err
		}
		return nil
	}
	return walkDir(root, rel, fn, nil)
}

// folderRef is the walk's root: here an entry is found by its path again.
type folderRef = *os.Root

// Readlink: see fsx.go.
func (e Entry) Readlink() (string, error) { return e.in.Readlink(e.Path) }

// Again: see fsx.go.
func (e Entry) Again() (Entry, error) {
	info, err := e.in.Lstat(e.Path)
	if err != nil {
		return Entry{}, err
	}
	e.Info = info
	return e, nil
}

// Lchown: see fsx.go.
func (e Entry) Lchown(int, int) error { return errors.ErrUnsupported }

// Open: see fsx.go.
func (e Entry) Open() (*os.File, fs.FileInfo, error) {
	f, st, err := OpenRegular(e.in, e.Path)
	if err != nil {
		return nil, nil, err
	}
	if !os.SameFile(e.Info, st) {
		f.Close()
		return nil, nil, &fs.PathError{Op: "open", Path: e.Path, Err: ErrChanged}
	}
	return f, st, nil
}

// WalkEntries: see fsx.go.
func WalkEntries(root *os.Root, maxNames int, fn func(e Entry) error, skip func(path string, err error) error) error {
	return WalkAll(root, func(p string, info fs.FileInfo, _ func() (string, error)) error {
		if maxNames--; maxNames < 0 {
			return &fs.PathError{Op: "walk", Path: p, Err: ErrTooMany}
		}
		return fn(Entry{Path: p, Info: info, in: root})
	}, skip)
}

// WalkWithin: see fsx.go.
func WalkWithin(root *os.Root, rel string, b *Budget, fn WalkFunc) error {
	return Walk(root, rel, func(p string, info fs.FileInfo, readlink func() (string, error)) error {
		if err := b.Take(len(p) + EntryCost); err != nil {
			return err
		}
		return fn(p, info, readlink)
	})
}

// WalkAll: see fsx.go.
func WalkAll(root *os.Root, fn WalkFunc, skip func(path string, err error) error) error {
	return walkDir(root, ".", func(p string, info fs.FileInfo, readlink func() (string, error)) error {
		if p == "." {
			return nil
		}
		return fn(p, info, readlink)
	}, skip)
}

// walkDir is the walk itself, from the folder rel. skip is WalkAll's, or nil.
func walkDir(root *os.Root, rel string, fn WalkFunc, skip func(path string, err error) error) error {
	broken := func(p string, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil // vanished: left out
		}
		if skip != nil {
			return skip(p, err)
		}
		return err
	}
	return fs.WalkDir(root.FS(), rel, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return broken(p, err)
		}
		info, err := d.Info()
		if err != nil {
			return broken(p, err)
		}
		err = fn(p, info, func() (string, error) { return root.Readlink(p) })
		if err == fs.SkipDir && !d.IsDir() {
			return nil // as on unix: SkipDir from a file skips nothing
		}
		return err
	})
}
