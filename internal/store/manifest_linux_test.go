//go:build linux

package store

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Folders that come and go during a walk (an app's scratch folders, git's
// gc) never truncate a manifest that is answered as complete: every entry
// that exists throughout is in every manifest the walk returns without an
// error. A missing unit root is still absent.
func TestWalkUnitNeverTruncatedByAVanishingFolder(t *testing.T) {
	s := newTestStore(t)
	site, _, err := s.Create()
	if err != nil {
		t.Fatal(err)
	}
	files := site.FilesDir()
	stable := map[string]string{"a.html": "a", "m.html": "m", "z/y/x.html": "zyx"}
	for rel, data := range stable {
		p := filepath.Join(files, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	unit := SiteUnit(site.ViewID)
	roots := unitRoots(t, unit)
	root := openDataRoot(t, s.Root())
	m0, err := WalkUnit(root, unit, roots, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{}
	for _, e := range m0.Entries {
		want[e.Path] = true
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p := filepath.Join(files, "c"+strconv.Itoa(i))
			for {
				select {
				case <-stop:
					os.RemoveAll(p)
					return
				default:
				}
				os.MkdirAll(filepath.Join(p, "inner"), 0o755)
				os.RemoveAll(p)
			}
		}()
	}
	walks, failed, truncated := 0, 0, 0
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); walks++ {
		m, err := WalkUnit(root, unit, roots, nil)
		if err != nil {
			failed++
			continue
		}
		have := map[string]bool{}
		for _, e := range m.Entries {
			have[e.Path] = true
		}
		var missing []string
		for p := range want {
			if !have[p] {
				missing = append(missing, p)
			}
		}
		if len(missing) > 0 || !m.Exists {
			truncated++
			if truncated == 1 {
				t.Errorf("a successful manifest lacks %v (exists %v)", missing, m.Exists)
			}
		}
	}
	close(stop)
	wg.Wait()
	t.Logf("%d walks, %d failed, %d truncated", walks, failed, truncated)
	if truncated > 0 {
		t.Fatalf("%d of %d successful walks were missing entries that existed throughout", truncated, walks-failed)
	}

	// A root that is not there is absent, not an error.
	m, err := WalkUnit(root, "u", []string{"sites/" + site.ViewID + "/nothere", "sites/nosuchsite/files"}, nil)
	if err != nil || m.Exists || len(m.Entries) != 0 {
		t.Fatalf("missing roots = %+v, %v", m, err)
	}
}

// A FIFO a container app exchanges with a subfolder of its files/ never
// blocks WalkUnit, nor with it the site's lock that a manifest is read
// under. RENAME_EXCHANGE flips the name in one step, so a walk that opens a
// listed folder by name lands on the FIFO often.
func TestWalkUnitNeverBlocksOnASwappedFIFO(t *testing.T) {
	s := newTestStore(t)
	site, _, err := s.Create()
	if err != nil {
		t.Fatal(err)
	}
	sub, fifo := filepath.Join(site.FilesDir(), "sub"), filepath.Join(site.FilesDir(), "sub-fifo")
	if err := os.MkdirAll(filepath.Join(sub, "deeper"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "deeper", "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	exchange := func() error {
		return unix.Renameat2(unix.AT_FDCWD, sub, unix.AT_FDCWD, fifo, unix.RENAME_EXCHANGE)
	}
	if err := exchange(); errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) {
		t.Skipf("no RENAME_EXCHANGE on this filesystem: %v", err)
	} else if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			default:
				exchange()
			}
		}
	}()
	var once sync.Once
	stop := func() { once.Do(func() { close(done); wg.Wait() }) }
	t.Cleanup(func() {
		stop()
		for _, p := range []string{sub, fifo} { // let a reader stuck on the FIFO go
			if fi, err := os.Lstat(p); err == nil && fi.Mode()&os.ModeNamedPipe != 0 {
				if fd, err := syscall.Open(p, syscall.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
					syscall.Close(fd)
				}
			}
		}
	})

	root := openDataRoot(t, s.Root())
	unit := SiteUnit(site.ViewID)
	roots := unitRoots(t, unit)
	walks, failed := 0, 0
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); {
		finished := make(chan error, 1)
		go func() {
			_, err := s.ReadUnit(unit, func() error {
				_, err := WalkUnit(root, unit, roots, nil)
				return err
			})
			finished <- err
		}()
		select {
		case err := <-finished:
			walks++
			if err != nil {
				failed++
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("a walk under the site's lock hung (after %d walks)", walks)
		}
	}
	t.Logf("%d walks, %d met a swapped entry", walks, failed)
	stop() // SaveFile's usage count walks by path; only the lock is checked here
	saved := make(chan error, 1)
	go func() { saved <- s.SaveFile(site, "after.txt", strings.NewReader("after")) }()
	select {
	case err := <-saved:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("SaveFile waited: the site's lock is still held")
	}
}
