//go:build ee && unix

package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/ittrail/sitebin.io/internal/store"
)

// tryExclusiveCLILock tries once to take dir's CLI lock exclusively, as a
// switchover does, and lets go of it at once. It reports whether the hold
// succeeded: false while anyone holds the lock, shared or not.
func tryExclusiveCLILock(t *testing.T, dir string) bool {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(dir, filepath.FromSlash(store.ClusterCLILockFile)), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if err == syscall.EWOULDBLOCK {
			return false
		}
		t.Fatal(err)
	}
	syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return true
}
