//go:build ee && !linux

package cluster

import (
	"net"
	"syscall"
	"time"
)

// dialControl sets nothing here: TCP_USER_TIMEOUT is Linux's. A call to a
// member whose host vanished is bounded by TCP keep-alive and the caller's
// deadline alone.
func dialControl(network, address string, c syscall.RawConn) error { return nil }

// setUserTimeout sets nothing here, either.
func setUserTimeout(c *net.TCPConn, d time.Duration) {}

// unsentBytes is not known here: a drained stream then moves only as long as
// this process hands bytes to the kernel.
func unsentBytes(c *net.TCPConn) int { return 0 }
