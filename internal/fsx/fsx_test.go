package fsx

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// tree writes files (slash path -> content; a trailing "/" is a folder)
// below a new folder and opens a Root on it.
func tree(t *testing.T, files map[string]string) (string, *os.Root) {
	t.Helper()
	dir := t.TempDir()
	for rel, data := range files {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if rel[len(rel)-1] == '/' {
			if err := os.MkdirAll(p, 0o755); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	return dir, root
}

func TestOpenRegular(t *testing.T) {
	dir, root := tree(t, map[string]string{"a/b/f": "content", "a/e/": ""})
	f, fi, err := OpenRegular(root, "a/b/f")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(f)
	f.Close()
	want, _ := os.Stat(filepath.Join(dir, "a", "b", "f"))
	if string(b) != "content" || fi.Size() != 7 || !fi.Mode().IsRegular() || !os.SameFile(fi, want) || !fi.ModTime().Equal(want.ModTime()) {
		t.Fatalf("read %q, info %v", b, fi)
	}
	for rel, want := range map[string]error{
		"a/b":         ErrNotRegular,  // a folder
		"a/e":         ErrNotRegular,  // an empty folder
		"a/b/f/x":     ErrNotRegular,  // a file where a folder belongs
		"a/b/missing": fs.ErrNotExist, // nothing there
		"missing/f":   fs.ErrNotExist, // no parent
	} {
		f, _, err := OpenRegular(root, rel)
		if f != nil {
			f.Close()
		}
		if !errors.Is(err, want) {
			t.Errorf("OpenRegular(%s) = %v, want %v", rel, err, want)
		}
	}
	for _, bad := range []string{"", ".", "/a/b/f", "a/../a/b/f", "a//b/f"} {
		if f, _, err := OpenRegular(root, bad); err == nil {
			f.Close()
			t.Errorf("OpenRegular(%q) opened something", bad)
		}
	}
}

// The bytes that name a path exactly, by platform: a backslash is a separator on Windows and an ordinary name byte
// elsewhere; bytes that are not valid UTF-8 are a name on unix and another
// file's (UTF-16) on Windows; NUL is nothing anywhere.
func TestNameBytesOK(t *testing.T) {
	for _, c := range []struct {
		p             string
		unix, windows bool
	}{
		{"a/b.html", true, true},
		{"a/ü.html", true, true},
		{`a/b\c`, true, false},
		{"a/caf\xe9.html", true, false},
		{"a/b\x00c", false, false},
	} {
		if got := nameBytesOK(c.p, "linux"); got != c.unix {
			t.Errorf("linux %q = %v", c.p, got)
		}
		if got := nameBytesOK(c.p, "windows"); got != c.windows {
			t.Errorf("windows %q = %v", c.p, got)
		}
	}
	if f, _, err := OpenRegular(nil, "a/b\x00c"); err == nil || f != nil {
		t.Errorf("OpenRegular took a NUL: %v", err)
	}
}

// On unix a file named with a backslash, or with bytes that are not valid
// UTF-8, opens and walks like any other.
func TestUnixNamesAreBytes(t *testing.T) {
	if filepath.Separator == '\\' {
		t.Skip("Windows names are UTF-16, and a backslash is a separator")
	}
	names := []string{`a/b\c`, "a/caf\xe9"}
	_, root := tree(t, map[string]string{names[0]: "back", names[1]: "latin"})
	for i, rel := range names {
		f, _, err := OpenRegular(root, rel)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(f)
		f.Close()
		if string(b) != []string{"back", "latin"}[i] {
			t.Fatalf("%q: read %q", rel, b)
		}
	}
	got, err := walkAll(t, root, "a", "")
	if err != nil || len(got) != 3 {
		t.Fatalf("walk: %v, %v", got, err)
	}
}

type visited struct {
	path string
	dir  bool
	size int64
}

func walkAll(t *testing.T, root *os.Root, rel string, skip string) ([]visited, error) {
	t.Helper()
	var got []visited
	err := Walk(root, rel, func(p string, info fs.FileInfo, readlink func() (string, error)) error {
		got = append(got, visited{p, info.IsDir(), info.Size()})
		if p == skip {
			return fs.SkipDir
		}
		return nil
	})
	return got, err
}

func TestWalk(t *testing.T) {
	dir, root := tree(t, map[string]string{"a/x": "abc", "a/y/z": "12345", "a/y/w/": "", "b": "b"})
	got, err := walkAll(t, root, "a", "")
	if err != nil {
		t.Fatal(err)
	}
	paths := []string{}
	for _, v := range got {
		paths = append(paths, v.path)
	}
	if !slices.Equal(paths, []string{"a", "a/x", "a/y", "a/y/w", "a/y/z"}) {
		t.Fatalf("visited %v", paths)
	}
	// Infos are the paths' own.
	err = Walk(root, "a", func(p string, info fs.FileInfo, _ func() (string, error)) error {
		want, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(p)))
		if err != nil {
			return err
		}
		if info.IsDir() != want.IsDir() || info.Mode().Perm() != want.Mode().Perm() ||
			(!info.IsDir() && (info.Size() != want.Size() || !info.ModTime().Equal(want.ModTime()))) {
			t.Errorf("%s: info %v %v %d %v, want %v %v %d %v", p, info.IsDir(), info.Mode(), info.Size(), info.ModTime(), want.IsDir(), want.Mode(), want.Size(), want.ModTime())
		}
		if info.Name() != filepath.Base(filepath.FromSlash(p)) {
			t.Errorf("%s: name %q", p, info.Name())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// A file is one visit; SkipDir skips a folder's contents.
	if got, err := walkAll(t, root, "b", ""); err != nil || len(got) != 1 || got[0] != (visited{"b", false, 1}) {
		t.Fatalf("a file: %v %v", got, err)
	}
	if got, err := walkAll(t, root, "a", "a/y"); err != nil || len(got) != 3 {
		t.Fatalf("SkipDir: %v %v", got, err)
	}
	if got, err := walkAll(t, root, "a", "a"); err != nil || len(got) != 1 {
		t.Fatalf("SkipDir at the start: %v %v", got, err)
	}
	// A missing start (or a folder on the way to it) is ErrAbsent (and
	// fs.ErrNotExist); a file on the way is ErrNotDir, and never ErrAbsent.
	for rel, want := range map[string]error{"missing": ErrAbsent, "missing/c": ErrAbsent, "a/missing": ErrAbsent, "b/c": ErrNotDir, "a/x/c": ErrNotDir} {
		_, err := walkAll(t, root, rel, "")
		if !errors.Is(err, want) {
			t.Errorf("Walk(%s) = %v, want %v", rel, err, want)
		}
		if want == ErrAbsent && !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Walk(%s) = %v, not fs.ErrNotExist", rel, err)
		}
		if want != ErrAbsent && errors.Is(err, ErrAbsent) {
			t.Errorf("Walk(%s) = %v, says absent", rel, err)
		}
	}
	// fn's error ends the walk and is returned.
	boom := errors.New("boom")
	n := 0
	if err := Walk(root, "a", func(string, fs.FileInfo, func() (string, error)) error { n++; return boom }); !errors.Is(err, boom) || n != 1 {
		t.Fatalf("fn's error: %v after %d visits", err, n)
	}
}

// waitOrFail runs fn and fails the test if it does not return within d: an
// open that blocks in the kernel never returns at all.
func waitOrFail(t *testing.T, d time.Duration, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { fn(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s did not return within %v", what, d)
	}
}

// Two entries change places, whatever they are, or nothing changes.
func TestSwapUnlocked(t *testing.T) {
	dir, root := tree(t, map[string]string{"a/d/f": "folder", "b/f": "file", "b/d/g": "other"})
	holds := func(what string, want map[string]string) {
		t.Helper()
		for p, data := range want {
			if b, err := os.ReadFile(filepath.Join(dir, p)); err != nil || string(b) != data {
				t.Errorf("%s: %s is %q, %v, want %q", what, p, b, err, data)
			}
		}
	}
	before := map[string]string{"a/d/f": "folder", "b/f": "file", "b/d/g": "other"}
	err := SwapUnlocked(root, "a/d", "b/f")
	if errors.Is(err, errors.ErrUnsupported) {
		holds("unsupported", before)
		t.Skip("not on this file system")
	}
	if err != nil {
		t.Fatal(err)
	}
	holds("a folder and a file", map[string]string{"a/d": "file", "b/f/f": "folder"})
	if err := SwapUnlocked(root, "a/d", "b/f"); err != nil {
		t.Fatal(err)
	}
	holds("and back", before)
	if err := SwapUnlocked(root, "b/d", "a/d"); err != nil {
		t.Fatal(err)
	}
	holds("two folders", map[string]string{"a/d/g": "other", "b/d/f": "folder"})
	if err := SwapUnlocked(root, "a/d", "b/d"); err != nil {
		t.Fatal(err)
	}
	for _, c := range [][2]string{{"a/d", "missing"}, {"missing", "a/d"}, {"a/d", "missing/x"}} {
		if err := SwapUnlocked(root, c[0], c[1]); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("SwapUnlocked(%s, %s) = %v, want fs.ErrNotExist", c[0], c[1], err)
		}
	}
	out := t.TempDir()
	if err := errors.Join(os.WriteFile(filepath.Join(out, "f"), []byte("outside"), 0o644), os.Symlink(out, filepath.Join(dir, "out"))); err != nil {
		t.Fatal(err)
	}
	if err := SwapUnlocked(root, "b/f", "out/f"); err == nil {
		t.Error("it swapped with a file outside of the root")
	}
	holds("refused", before)
	if b, err := os.ReadFile(filepath.Join(out, "f")); err != nil || string(b) != "outside" {
		t.Errorf("the file outside is %q, %v", b, err)
	}
}
