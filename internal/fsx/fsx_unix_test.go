//go:build unix

package fsx

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// unblockFIFO lets a reader stuck opening the FIFO at p go on.
func unblockFIFO(p string) {
	if fi, err := os.Lstat(p); err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
		return
	}
	if fd, err := syscall.Open(p, syscall.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
		syscall.Close(fd)
	}
}

func mkfifo(t *testing.T, p string) {
	t.Helper()
	if err := syscall.Mkfifo(p, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unblockFIFO(p) })
}

func TestNoLinkFollowed(t *testing.T) {
	dir, root := tree(t, map[string]string{"a/real/f": "secret", "a/x": "x"})
	if err := os.Symlink("real", filepath.Join(dir, "a", "dlink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real/f", filepath.Join(dir, "a", "flink")); err != nil {
		t.Fatal(err)
	}
	var paths []string
	targets := map[string]string{}
	err := Walk(root, "a", func(p string, info fs.FileInfo, readlink func() (string, error)) error {
		paths = append(paths, p)
		if info.Mode()&fs.ModeSymlink != 0 {
			tg, err := readlink()
			if err != nil {
				return err
			}
			targets[p] = tg
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range paths {
		if strings.HasPrefix(p, "a/dlink/") {
			t.Errorf("walked into a link: %s", p)
		}
	}
	if targets["a/dlink"] != "real" || targets["a/flink"] != "real/f" {
		t.Fatalf("link targets %v", targets)
	}
	// A link as the walk's start is one visit; a link on the way is ErrNotDir.
	n := 0
	if err := Walk(root, "a/dlink", func(string, fs.FileInfo, func() (string, error)) error { n++; return nil }); err != nil || n != 1 {
		t.Fatalf("a link as the start: %v, %d visits", err, n)
	}
	if err := Walk(root, "a/dlink/f", func(string, fs.FileInfo, func() (string, error)) error { return nil }); !errors.Is(err, ErrNotDir) {
		t.Fatalf("a link on the way: %v", err)
	}
	for _, rel := range []string{"a/flink", "a/dlink/f"} {
		if f, _, err := OpenRegular(root, rel); !errors.Is(err, ErrNotRegular) {
			if f != nil {
				f.Close()
			}
			t.Errorf("OpenRegular(%s) = %v, want ErrNotRegular", rel, err)
		}
	}
}

// A FIFO never blocks: it is an entry (named pipe) to a walk, and neither a
// file nor a folder to anything that opens.
func TestFIFOsNeverBlock(t *testing.T) {
	dir, root := tree(t, map[string]string{"a/x": "x"})
	mkfifo(t, filepath.Join(dir, "a", "pipe"))
	waitOrFail(t, 3*time.Second, "Walk over a FIFO", func() {
		var mode fs.FileMode
		err := Walk(root, "a", func(p string, info fs.FileInfo, _ func() (string, error)) error {
			if p == "a/pipe" {
				mode = info.Mode()
			}
			return nil
		})
		if err != nil || mode&fs.ModeNamedPipe == 0 {
			t.Errorf("Walk = %v, the FIFO's mode %v", err, mode)
		}
	})
	waitOrFail(t, 3*time.Second, "Walk below a FIFO", func() {
		if err := Walk(root, "a/pipe/x", func(string, fs.FileInfo, func() (string, error)) error { return nil }); !errors.Is(err, ErrNotDir) {
			t.Errorf("a FIFO on the way: %v", err)
		}
	})
	for _, rel := range []string{"a/pipe", "a/pipe/x"} {
		waitOrFail(t, 3*time.Second, "OpenRegular("+rel+")", func() {
			if f, _, err := OpenRegular(root, rel); !errors.Is(err, ErrNotRegular) {
				if f != nil {
					f.Close()
				}
				t.Errorf("OpenRegular(%s) = %v", rel, err)
			}
		})
	}
}

// A walk holds one descriptor per level, so a tree deeper than MaxDepth is
// an error, never a descriptor per level without end.
func TestWalkDepthBounded(t *testing.T) {
	deep := "a/" + strings.Repeat("d/", MaxDepth+1)
	_, root := tree(t, map[string]string{deep: ""})
	err := Walk(root, "a", func(string, fs.FileInfo, func() (string, error)) error { return nil })
	if !errors.Is(err, ErrTooDeep) {
		t.Fatalf("a tree deeper than MaxDepth = %v", err)
	}
	_, root = tree(t, map[string]string{"a/" + strings.Repeat("d/", MaxDepth-1): ""})
	if err := Walk(root, "a", func(string, fs.FileInfo, func() (string, error)) error { return nil }); err != nil {
		t.Fatalf("a tree of MaxDepth levels = %v", err)
	}
}

// An unreadable folder fails the walk; it is never a shorter listing. Runs as
// a non-root user.
func TestWalkFailsOnUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("needs a non-root user")
	}
	dir, root := tree(t, map[string]string{"a/locked/f": "1"})
	locked := filepath.Join(dir, "a", "locked")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	if err := Walk(root, "a", func(string, fs.FileInfo, func() (string, error)) error { return nil }); err == nil {
		t.Fatal("an unreadable folder was walked as empty")
	}
}
