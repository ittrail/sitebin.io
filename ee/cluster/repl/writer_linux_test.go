//go:build ee && linux

package repl

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ittrail/sitebin.io/internal/store"
)

// exchangeLoop exchanges a and b with RENAME_EXCHANGE in a loop until the
// test ends: the name flips in one step, so an open that follows a separate
// check lands on the other entry often. Both names stay linked, so cleanup
// can always let a reader stuck on a FIFO go, before the server's Close
// waits for its handlers. It skips the test where the filesystem cannot
// exchange. stop ends the exchanges early (and is safe to call again).
func exchangeLoop(t *testing.T, a, b string) (stop func()) {
	t.Helper()
	exchange := func() error {
		return unix.Renameat2(unix.AT_FDCWD, a, unix.AT_FDCWD, b, unix.RENAME_EXCHANGE)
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
	stop = func() { once.Do(func() { close(done); wg.Wait() }) }
	t.Cleanup(func() {
		stop()
		unblockFIFO(a)
		unblockFIFO(b)
	})
	return stop
}

// A container app that keeps exchanging a FIFO and a file at one name never
// gets a stream stuck: the check and the open are one call.
func TestFIFOSwapNeverBlocks(t *testing.T) {
	rg := newRig(t, rigOpts{maxStreams: 1})
	plain := rg.root.Sites["plain"].ViewID
	files := filepath.Join(rg.dir, "sites", plain, "files")
	target, other := filepath.Join(files, "swap"), filepath.Join(files, "swap-other")
	if err := os.WriteFile(target, []byte("a regular file"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(other, 0o644); err != nil {
		t.Fatal(err)
	}
	exchangeLoop(t, target, other)
	client := &http.Client{Timeout: 3 * time.Second}
	counts := map[int]int{}
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); {
		resp, err := client.Get(rg.url(FilePath, fileURL(store.SiteUnit(plain), "sites/"+plain+"/files/swap")))
		if err != nil {
			t.Fatalf("a request hung: %v (after %v)", err, counts)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		counts[resp.StatusCode]++
		if resp.StatusCode != 200 && resp.StatusCode != 404 {
			t.Fatalf("status %d: a stream is stuck in its slot (after %v)", resp.StatusCode, counts)
		}
	}
	t.Logf("answers: %v", counts)
}

// A FIFO exchanged with a subfolder of a site's files/ never blocks a
// manifest (under the site's lock) or a digests walk, and the site's lock is
// free afterwards: a SaveFile on that site completes.
func TestFIFOSwappedForAFolderNeverBlocks(t *testing.T) {
	rg := newRig(t, rigOpts{maxStreams: 1})
	site := rg.root.Sites["plain"]
	files := site.FilesDir()
	sub, fifo := filepath.Join(files, "sub"), filepath.Join(files, "sub-fifo")
	if err := os.MkdirAll(filepath.Join(sub, "deeper"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "deeper", "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	stop := exchangeLoop(t, sub, fifo)
	client := &http.Client{Timeout: 3 * time.Second}
	counts := map[string]int{}
	get := func(name, url string) {
		t.Helper()
		resp, err := client.Get(url)
		if err != nil {
			t.Fatalf("%s hung: %v (after %v)", name, err, counts)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		counts[name+" "+resp.Status[:3]]++
		switch {
		case resp.StatusCode == 200:
		case name == "manifest" && resp.StatusCode == 500: // the walk met the swapped entry: unknown, retried
		default:
			t.Fatalf("%s = %d (after %v)", name, resp.StatusCode, counts)
		}
	}
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); {
		get("manifest", rg.url(ManifestPath, q("unit", store.SiteUnit(site.ViewID))))
		get("digests", rg.url(DigestsPath, q("limit", "5000")))
	}
	t.Logf("answers: %v", counts)
	// The exchanges stop first: SaveFile's own usage count walks the files
	// by path (a single-instance matter, not this one). What is checked is
	// that no manifest walk still holds the site's lock.
	stop()
	saved := make(chan error, 1)
	go func() { saved <- rg.root.Store.SaveFile(site, "after.txt", strings.NewReader("after")) }()
	select {
	case err := <-saved:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("SaveFile waited: the site's lock is still held")
	}
}
