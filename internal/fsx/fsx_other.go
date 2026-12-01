//go:build !unix

package fsx

import (
	"errors"
	"io/fs"
	"os"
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
	readlink := func(p string) func() (string, error) {
		return func() (string, error) { return root.Readlink(p) }
	}
	if !fi.IsDir() {
		if err := fn(rel, fi, readlink(rel)); err != fs.SkipDir {
			return err
		}
		return nil
	}
	return fs.WalkDir(root.FS(), rel, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil // vanished: left out
			}
			return err
		}
		info, err := d.Info()
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		err = fn(p, info, readlink(p))
		if err == fs.SkipDir && !d.IsDir() {
			return nil // as on unix: SkipDir from a file skips nothing
		}
		return err
	})
}
