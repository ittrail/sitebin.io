//go:build ee && linux

package cluster

import (
	"fmt"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// dialControl sets TCP_USER_TIMEOUT to tcpUserTimeout on a connection to
// another member before it connects (net.Dialer.Control). A socket the
// option cannot be set on fails the dial: the bound is the point of it.
func dialControl(network, address string, c syscall.RawConn) error {
	if !strings.HasPrefix(network, "tcp") {
		return nil
	}
	var serr error
	if err := c.Control(func(fd uintptr) {
		serr = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT, int(tcpUserTimeout.Milliseconds()))
	}); err != nil {
		return err
	}
	if serr != nil {
		return fmt.Errorf("cluster: TCP_USER_TIMEOUT: %w", serr)
	}
	return nil
}
