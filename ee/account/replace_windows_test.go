//go:build ee && windows

package account

import (
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"
)

// holdExclusive opens path with no sharing, the way a rename onto it holds
// the file for a moment, and closes it after d, or when the test ends.
func holdExclusive(t *testing.T, path string, d time.Duration) {
	t.Helper()
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ, 0, nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	release := func() { once.Do(func() { syscall.CloseHandle(h) }) }
	time.AfterFunc(d, release)
	t.Cleanup(release)
}

// A read that meets account.json in the middle of being replaced (an Update
// renaming its new version over it) waits for the replace instead of failing
// with a sharing violation: ByID reads without the account lock, so under
// load TestConcurrentUpdate lost the update of the goroutine whose read failed.
func TestByIDRidesOutAReplaceInProgress(t *testing.T) {
	s := newStore(t)
	a, err := s.CreateLocal("ivy@example.com", "i", "free")
	if err != nil {
		t.Fatal(err)
	}
	holdExclusive(t, filepath.Join(s.accountDir(a.ID), "account.json"), 50*time.Millisecond)
	got, err := s.ByID(a.ID)
	if err != nil {
		t.Fatalf("ByID during a replace: %v", err)
	}
	if got.ID != a.ID {
		t.Fatalf("ByID = %s, want %s", got.ID, a.ID)
	}
}

// The same for the files WriteFileAtomic replaces (the ownership store's).
func TestReadFileRidesOutAReplaceInProgress(t *testing.T) {
	path := filepath.Join(t.TempDir(), "offer.json")
	if err := WriteFileAtomic(path, []byte("{}\n")); err != nil {
		t.Fatal(err)
	}
	holdExclusive(t, path, 50*time.Millisecond)
	b, err := ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile during a replace: %v", err)
	}
	if string(b) != "{}\n" {
		t.Fatalf("ReadFile = %q", b)
	}
}

// A file that stays locked is still an error, after the bounded wait.
func TestReadFileGivesUpOnALastingLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "offer.json")
	if err := WriteFileAtomic(path, []byte("{}\n")); err != nil {
		t.Fatal(err)
	}
	holdExclusive(t, path, 5*time.Second)
	start := time.Now()
	if _, err := ReadFile(path); err == nil {
		t.Fatal("ReadFile of a file locked for 5 s succeeded")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("ReadFile gave up after %v, want about 1 s", d)
	}
}
