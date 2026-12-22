package fsx

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestWalkAll(t *testing.T) {
	_, root := tree(t, map[string]string{"b/x": "1", "a.txt": "22", "b/c/y": "333", "skip/z": "4", "empty/": ""})
	var got []string
	err := WalkAll(root, func(p string, info fs.FileInfo, _ func() (string, error)) error {
		got = append(got, p)
		if p == "skip" {
			return fs.SkipDir
		}
		return nil
	}, nil)
	want := []string{"a.txt", "b", "b/c", "b/c/y", "b/x", "empty", "skip"}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("walked %v, %v; want %v", got, err, want)
	}
	// fn's error ends the walk and is no matter for skip.
	stop := errors.New("stop")
	err = WalkAll(root, func(string, fs.FileInfo, func() (string, error)) error { return stop },
		func(string, error) error { t.Error("skip was asked about fn's own error"); return nil })
	if err != stop {
		t.Errorf("WalkAll = %v, want fn's error", err)
	}
}

func TestOpenAndOpenToRead(t *testing.T) {
	dir, root := tree(t, map[string]string{"a/f": "content"})
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("s"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, fi, err := Open(root, "a")
	if err != nil || !fi.IsDir() {
		t.Fatalf("Open of a folder = %v, %v", fi, err)
	}
	if l, err := f.Readdir(-1); err != nil || len(l) != 1 {
		t.Errorf("its listing = %v, %v", l, err)
	}
	f.Close()
	if _, _, err := OpenToRead(root, "a"); !errors.Is(err, ErrNotRegular) {
		t.Errorf("OpenToRead of a folder = %v, want ErrNotRegular", err)
	}
	name := filepath.Join("a", "f")
	f, fi, err = OpenToRead(root, name)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(f)
	f.Close()
	if string(b) != "content" || fi.Size() != 7 {
		t.Errorf("read %q, info %v", b, fi)
	}
	if _, _, err := Open(root, "missing"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Open of nothing = %v", err)
	}
	if err := os.Symlink("f", filepath.Join(dir, "a", "in")); err != nil {
		t.Skipf("cannot create symlinks here: %v", err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(dir, "a", "out")); err != nil {
		t.Fatal(err)
	}
	// As os.Root follows links: inside the root, never out of it.
	if f, _, err := OpenToRead(root, filepath.Join("a", "in")); err != nil {
		t.Errorf("a link inside = %v", err)
	} else {
		f.Close()
	}
	if f, _, err := OpenToRead(root, filepath.Join("a", "out")); err == nil {
		f.Close()
		t.Error("a link out of the root was followed")
	}
}

func TestRenameBetweenRoots(t *testing.T) {
	sdir, src := tree(t, map[string]string{"new/x": "new", "new/y": "new"})
	ddir, dst := tree(t, map[string]string{"app/x": "old", "app/real/": "", "f": "a file"})
	if err := Rename(src, filepath.Join("new", "x"), dst, filepath.Join("app", "x")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(ddir, "app", "x")); string(b) != "new" {
		t.Errorf("the target holds %q", b)
	}
	if _, err := os.Lstat(filepath.Join(sdir, "new", "x")); !os.IsNotExist(err) {
		t.Errorf("the source is still there: %v", err)
	}
	y := filepath.Join("new", "y")
	for _, to := range []string{filepath.Join("missing", "y"), filepath.Join("f", "y")} {
		if err := Rename(src, y, dst, to); err == nil {
			t.Errorf("renamed to %s", to)
		}
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(ddir, "app", "out")); err != nil {
		t.Skipf("cannot create symlinks here: %v", err)
	}
	if err := Rename(src, y, dst, filepath.Join("app", "out", "y")); err == nil {
		t.Error("renamed through a link out of the root")
	}
	if l, _ := os.ReadDir(outside); len(l) != 0 {
		t.Errorf("a file landed outside: %v", l)
	}
	if err := os.Symlink("real", filepath.Join(ddir, "app", "in")); err != nil {
		t.Fatal(err)
	}
	if err := Rename(src, y, dst, filepath.Join("app", "in", "y")); err != nil {
		t.Errorf("through a link inside the root: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(ddir, "app", "real", "y")); err != nil {
		t.Error(err)
	}
}
