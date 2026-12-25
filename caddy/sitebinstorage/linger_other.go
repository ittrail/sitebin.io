//go:build !linux

package sitebinstorage

import (
	"errors"
	"net"
	"os"
	"time"
)

// Elsewhere a connection closes as it always does: the image is Linux.

func plannedEnd() (<-chan os.Signal, func()) { return nil, func() {} }

func sent(*net.TCPConn) (int, uint64, time.Duration, error) {
	return 0, 0, 0, errors.ErrUnsupported
}
