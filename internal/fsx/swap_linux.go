package fsx

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// swap: see SwapUnlocked. A file system that does not know RENAME_EXCHANGE
// says that the call is not valid.
func swap(root *os.Root, from, to string) error {
	return renameIn(root, from, root, to, func(sd int, name string, dd int, newName string) error {
		err := unix.Renameat2(sd, name, dd, newName, unix.RENAME_EXCHANGE)
		if err == unix.EINVAL {
			return errors.ErrUnsupported
		}
		return err // ENOSYS and ENOTSUP are errors.ErrUnsupported by themselves
	})
}
