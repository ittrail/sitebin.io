package ftp

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ftpserver "github.com/fclairamb/ftpserverlib"

	"github.com/ittrail/sitebin.io/internal/store"
)

// guarded is a session on a new site of a store, whose caps are maxBytes and
// maxFiles, with the site's files.
func guarded(t *testing.T, maxBytes int64, maxFiles int, files map[string]string) (*quotaFs, *store.Store, *store.Site) {
	t.Helper()
	st, err := store.New(t.TempDir(), "sitebin.example", maxBytes, maxFiles)
	if err != nil {
		t.Fatal(err)
	}
	site, _, err := st.Create()
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		if err := st.SaveFile(site, name, strings.NewReader(body)); err != nil {
			t.Fatal(err)
		}
	}
	q := newQuotaFs(site.ContentDir(), maxBytes, maxFiles)
	q.guard = storeGuard{st: st, site: site}
	return q, st, site
}

// onDisk is what lies in the site's folder.
func onDisk(t *testing.T, site *store.Site) (names []string, bytes int64) {
	t.Helper()
	entries, err := os.ReadDir(site.ContentDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, e.Name())
		bytes += fi.Size()
	}
	return names, bytes
}

// A transfer that resumes (REST, then STOR) counts with the size the file has
// at its end, wherever it was told to begin.
func TestAResumedTransferCountsItsWholeSize(t *testing.T) {
	q, _, site := guarded(t, 100, 10, map[string]string{"a.txt": "12345"})
	for _, name := range []string{"/new.bin", "/a.txt"} {
		f, err := q.OpenFile(name, os.O_WRONLY|os.O_CREATE, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Seek(1000, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); !errors.Is(err, store.ErrTooLarge) {
			t.Errorf("%s: a file past the cap: %v, want ErrTooLarge", name, err)
		}
	}
	if names, bytes := onDisk(t, site); len(names) != 1 || bytes != 5 {
		t.Errorf("the site's folder holds %v, %d bytes", names, bytes)
	}
	// A resume where the file ended is one.
	f, err := q.OpenFile("/a.txt", os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	f.Seek(5, io.SeekStart)
	f.Write([]byte("67"))
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(site.ContentDir(), "a.txt")); string(b) != "1234567" {
		t.Errorf("resumed to %q", b)
	}
}

// A site that holds more than its cap (a container wrote it) takes no
// transfer, not even the copy of a file that a resumed one begins with.
func TestNoTransferBeginsPastTheCap(t *testing.T) {
	q, _, site := guarded(t, 100, 10, nil)
	if err := os.WriteFile(filepath.Join(site.ContentDir(), "big.bin"), make([]byte, 101), 0o644); err != nil {
		t.Fatal(err)
	}
	if f, err := q.OpenFile("/big.bin", os.O_WRONLY|os.O_CREATE, 0o644); err == nil {
		f.Seek(1, io.SeekStart)
		_, bytes := onDisk(t, site)
		f.Close()
		t.Errorf("a resume began, and the site's folder grew to %d bytes", bytes)
	} else if !errors.Is(err, errQuota) {
		t.Errorf("%v, want errQuota", err)
	}
	// One that makes the file fit again may.
	f, err := q.Create("/big.bin")
	if err != nil {
		t.Fatal(err)
	}
	f.Write(make([]byte, 100))
	if err := f.Close(); err != nil {
		t.Errorf("a file replaced by one that fits: %v", err)
	}
}

// A transfer that is refused in the middle, or that never began, leaves the
// file it was to replace as it was. One whose connection broke keeps what
// arrived, which its client goes on with.
func TestATransferThatIsRefusedLeavesTheFile(t *testing.T) {
	q, _, site := guarded(t, 100, 10, map[string]string{"a.txt": "as it was"})
	file := func() string {
		b, _ := os.ReadFile(filepath.Join(site.ContentDir(), "a.txt"))
		return string(b)
	}
	transfer := func(body string, broken error) error {
		t.Helper()
		f, err := q.Create("/a.txt")
		if err != nil {
			t.Fatal(err)
		}
		for _, part := range strings.SplitAfter(body, " ") {
			if part == "" {
				continue
			}
			if _, err := f.Write([]byte(part)); err != nil {
				if err2 := f.Close(); !errors.Is(err2, errQuota) {
					t.Errorf("Close after a refused write: %v, want errQuota", err2)
				}
				return err
			}
		}
		if broken != nil {
			f.(ftpserver.FileTransferError).TransferError(broken)
		}
		return f.Close()
	}
	if err := transfer("some of it, and "+strings.Repeat("x", 100), nil); !errors.Is(err, errQuota) {
		t.Errorf("past the cap: %v, want errQuota", err)
	}
	if got := file(); got != "as it was" {
		t.Errorf("after a refused transfer the file is %q", got)
	}
	noConn := errors.New("no data connection")
	if err := transfer("", noConn); !errors.Is(err, noConn) {
		t.Errorf("Close of one that never began: %v", err)
	}
	if got := file(); got != "as it was" {
		t.Errorf("after a transfer that never began the file is %q", got)
	}
	if err := transfer("half ", errors.New("broken")); err != nil {
		t.Errorf("one that broke: %v", err)
	}
	if got := file(); got != "half " {
		t.Errorf("after a transfer that broke the file is %q", got)
	}
	if err := transfer("", nil); err != nil {
		t.Errorf("an empty file: %v", err)
	}
	if got := file(); got != "" {
		t.Errorf("after an empty transfer the file is %q", got)
	}
}
