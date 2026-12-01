//go:build ee && windows

package account

import (
	"errors"
	"os"
	"syscall"
	"time"
)

// replaceFile renames tmp over dst. On Windows a rename onto a file another
// handle has open fails with "access denied" (or a sharing violation) for as
// long as that handle lives -- and ByID reads account.json without the
// account lock, so a concurrent read made an Update fail and its change was
// lost (TestConcurrentUpdate, 2026-10-21). Each reader is gone within
// microseconds, so the rename is retried; any other error, or one that
// outlasts the window, is returned as before. The window is generous and the
// attempts frequent because many readers can take turns holding the file:
// with 30 goroutines reading one account under a full test run's load, a
// one-second window with 50 ms pauses still ran out (2026-12-01). Even a file
// opened with FILE_SHARE_DELETE blocks the rename (MoveFileEx), so the readers
// cannot step aside. Linux replaces an open file without complaint, which is
// why this file is Windows-only.
func replaceFile(tmp, dst string) error {
	deadline := time.Now().Add(5 * time.Second)
	for wait := time.Millisecond; ; wait *= 2 {
		err := os.Rename(tmp, dst)
		if err == nil || !transientRenameError(err) || time.Now().After(deadline) {
			return err
		}
		if wait > 10*time.Millisecond {
			wait = 10 * time.Millisecond
		}
		time.Sleep(wait)
	}
}

// errorSharingViolation is ERROR_SHARING_VIOLATION, which the syscall package
// does not name.
const errorSharingViolation = syscall.Errno(32)

func transientRenameError(err error) bool {
	return errors.Is(err, syscall.ERROR_ACCESS_DENIED) || errors.Is(err, errorSharingViolation)
}

// readFile is os.ReadFile, except that it waits out a replace in progress:
// the rename onto path holds the file without sharing for an instant, and a
// read in that instant fails with a sharing violation (or, while the old
// file is pending delete, access denied). ByID and the ownership store read
// without the writer's lock, so under load a read failed now and then and
// the update that depended on it was lost (TestConcurrentUpdate,
// 2026-12-01). The retry is bounded like replaceFile's; any other error, or
// one that outlasts the window, is returned as before.
func readFile(path string) ([]byte, error) {
	deadline := time.Now().Add(time.Second)
	for wait := time.Millisecond; ; wait *= 2 {
		b, err := os.ReadFile(path)
		if err == nil || !transientRenameError(err) || time.Now().After(deadline) {
			return b, err
		}
		if wait > 50*time.Millisecond {
			wait = 50 * time.Millisecond
		}
		time.Sleep(wait)
	}
}
