//go:build ee && windows

package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/ittrail/sitebin.io/internal/store"
)

// tryExclusiveCLILock tries once to take dir's CLI lock exclusively, as a
// switchover does (the same byte range), and lets go of it at once. It
// reports whether the hold succeeded: false while anyone holds the lock,
// shared or not.
func tryExclusiveCLILock(t *testing.T, dir string) bool {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(dir, filepath.FromSlash(store.ClusterCLILockFile)), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := windows.Handle(f.Fd())
	ol := new(windows.Overlapped)
	if err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, ol); err != nil {
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return false
		}
		t.Fatal(err)
	}
	windows.UnlockFileEx(h, 0, 1, 0, ol)
	return true
}
