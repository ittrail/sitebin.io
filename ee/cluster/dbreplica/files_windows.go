//go:build ee && windows

package dbreplica

import (
	"errors"
	"os"
	"syscall"
	"time"
)

// errorSharingViolation is ERROR_SHARING_VIOLATION, which the syscall package
// does not name.
const errorSharingViolation = syscall.Errno(32)

// retry runs fn, again for up to a second while it fails with access denied or
// a sharing violation. Records are read without a lock, and on Windows a
// rename onto a file that somebody has open, or a read that meets the rename,
// fails like that for a moment.
func retry(fn func() error) error {
	deadline := time.Now().Add(time.Second)
	for {
		err := fn()
		busy := errors.Is(err, syscall.ERROR_ACCESS_DENIED) || errors.Is(err, errorSharingViolation)
		if !busy || time.Now().After(deadline) {
			return err
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// giveParentsOwner has no owner to give on Windows.
func giveParentsOwner(root *os.Root, rel string) error { return nil }
