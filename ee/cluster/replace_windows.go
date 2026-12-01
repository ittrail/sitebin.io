//go:build ee && windows

package cluster

import (
	"errors"
	"os"
	"syscall"
	"time"
)

// replaceFile renames tmp over dst. Copied from ee/account/replace_windows.go
// (sharing it would restructure ee/account): on Windows a rename onto a file
// another handle has open fails with "access denied" or a sharing violation
// for as long as that handle lives. The cluster state is read without the
// node lock, so a reader can be there; it is gone within microseconds, so the
// rename is retried briefly. Any other error, or one that outlasts the window,
// is returned.
func replaceFile(tmp, dst string) error {
	deadline := time.Now().Add(time.Second)
	for wait := time.Millisecond; ; wait *= 2 {
		err := os.Rename(tmp, dst)
		if err == nil || !transientRenameError(err) || time.Now().After(deadline) {
			return err
		}
		if wait > 50*time.Millisecond {
			wait = 50 * time.Millisecond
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

// retryTransient runs fn (a removal), retrying for up to a second while it
// fails with access denied or a sharing violation, as replaceFile does.
func retryTransient(fn func() error) error {
	deadline := time.Now().Add(time.Second)
	for wait := time.Millisecond; ; wait *= 2 {
		err := fn()
		if err == nil || !transientRenameError(err) || time.Now().After(deadline) {
			return err
		}
		if wait > 50*time.Millisecond {
			wait = 50 * time.Millisecond
		}
		time.Sleep(wait)
	}
}
