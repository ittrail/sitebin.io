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

// readFile reads path, retrying for up to a second while the read fails
// with access denied or a sharing violation: the state is read without the
// node lock, and a read that meets a writer's rename onto the file fails
// so for a moment (the other half of replaceFile's window). Any other
// error, or one that outlasts the window, is returned.
func readFile(path string) ([]byte, error) {
	var b []byte
	err := retryTransient(func() error {
		var err error
		b, err = os.ReadFile(path)
		return err
	})
	return b, err
}

// retryTransient runs fn (a removal or a read), retrying for up to a second
// while it fails with access denied or a sharing violation, as replaceFile
// does.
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
