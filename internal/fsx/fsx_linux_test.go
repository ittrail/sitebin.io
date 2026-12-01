//go:build linux

package fsx

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// exchangeLoop exchanges a and b with RENAME_EXCHANGE until the test ends,
// then lets any reader stuck on a FIFO at either name go. It skips the test
// where the filesystem cannot exchange.
func exchangeLoop(t *testing.T, a, b string) {
	t.Helper()
	exchange := func() error {
		return unix.Renameat2(unix.AT_FDCWD, a, unix.AT_FDCWD, b, unix.RENAME_EXCHANGE)
	}
	if err := exchange(); errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) {
		t.Skipf("no RENAME_EXCHANGE on this filesystem: %v", err)
	} else if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				exchange()
			}
		}
	}()
	t.Cleanup(func() {
		close(stop)
		wg.Wait()
		unblockFIFO(a)
		unblockFIFO(b)
	})
}

// A folder removed after the walk opened it (Linux's getdents then says
// ENOENT) is a folder that vanished: it is skipped and the walk goes on with
// its siblings. It is never an error that reads as "the start is absent",
// which would answer a truncated listing as complete.
func TestWalkSkipsAFolderThatVanishesAfterItsOpen(t *testing.T) {
	dir, root := tree(t, map[string]string{"a/b.html": "b", "a/c/x": "x", "a/c/deeper/y": "y", "a/d.html": "d", "a/z/y/x.html": "zyx"})
	afterOpenDir = func(p string) {
		if p == "a/c" {
			if err := os.RemoveAll(filepath.Join(dir, "a", "c")); err != nil {
				t.Error(err)
			}
		}
	}
	t.Cleanup(func() { afterOpenDir = nil })
	var paths []string
	err := Walk(root, "a", func(p string, _ fs.FileInfo, _ func() (string, error)) error {
		paths = append(paths, p)
		return nil
	})
	if err != nil {
		t.Fatalf("Walk = %v (absent: %v), want the siblings walked", err, errors.Is(err, ErrAbsent))
	}
	for _, want := range []string{"a", "a/b.html", "a/c", "a/d.html", "a/z", "a/z/y", "a/z/y/x.html"} {
		if !slices.Contains(paths, want) {
			t.Errorf("%s missing from %v", want, paths)
		}
	}
	for _, p := range paths {
		if strings.HasPrefix(p, "a/c/") {
			t.Errorf("listed %s from a removed folder", p)
		}
	}
}

// A FIFO exchanged with a folder mid-walk never blocks the walk: the folder
// is opened by descriptor, O_DIRECTORY|O_NONBLOCK, never by name after a
// check.
func TestWalkSwapNeverBlocks(t *testing.T) {
	dir, root := tree(t, map[string]string{"a/sub/f": "1", "a/sub/g/h": "2", "a/x": "x"})
	if err := unix.Mkfifo(filepath.Join(dir, "a", "fifo"), 0o644); err != nil {
		t.Fatal(err)
	}
	exchangeLoop(t, filepath.Join(dir, "a", "sub"), filepath.Join(dir, "a", "fifo"))
	walks, failed := 0, 0
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); {
		waitOrFail(t, 3*time.Second, "a walk during the exchanges", func() {
			err := Walk(root, "a", func(string, fs.FileInfo, func() (string, error)) error { return nil })
			walks++
			if err != nil {
				failed++
			}
		})
	}
	t.Logf("%d walks, %d failed on a swapped entry", walks, failed)
	waitOrFail(t, 3*time.Second, "an open during the exchanges", func() {
		for range 1000 {
			if f, _, err := OpenRegular(root, "a/sub/f"); err == nil {
				f.Close()
			}
		}
	})
}
