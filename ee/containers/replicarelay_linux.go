//go:build ee && linux

package containers

import (
	"net"
	"syscall"

	"golang.org/x/sys/unix"
)

// unsentTo is how many bytes, the end of this side included, the kernel holds
// that the other side of c has not taken yet.
func unsentTo(c *net.TCPConn) (n int, err error) {
	return n, onSocket(c, func(fd int) (err error) {
		n, err = unix.IoctlGetInt(fd, unix.SIOCOUTQ)
		return err
	})
}

// pendingError is an error of c that no call has reported, such as a reset
// after the other side's end; reading does not say it any more.
func pendingError(c *net.TCPConn) error {
	return onSocket(c, func(fd int) error {
		code, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ERROR)
		if err == nil && code != 0 {
			err = syscall.Errno(code)
		}
		return err
	})
}

func onSocket(c *net.TCPConn, fn func(fd int) error) error {
	raw, err := c.SyscallConn()
	if err != nil {
		return err
	}
	var ferr error
	if err := raw.Control(func(fd uintptr) { ferr = fn(int(fd)) }); err != nil {
		return err
	}
	return ferr
}
