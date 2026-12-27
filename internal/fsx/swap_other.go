//go:build !linux

package fsx

import (
	"errors"
	"os"
)

func swap(root *os.Root, from, to string) error {
	return &os.LinkError{Op: "swap", Old: from, New: to, Err: errors.ErrUnsupported}
}
