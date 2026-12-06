//go:build ee && !linux

package cluster

import "syscall"

// dialControl sets nothing here: TCP_USER_TIMEOUT is Linux's. A call to a
// member whose host vanished is bounded by TCP keep-alive and the caller's
// deadline alone.
func dialControl(network, address string, c syscall.RawConn) error { return nil }
