package sitebinstorage

import (
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// plannedEnd yields once the Sitebin process says that its node leaves the
// rotation (SIGUSR2, which Caddy itself only logs), until stop.
func plannedEnd() (planned <-chan os.Signal, stop func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGUSR2)
	return ch, func() { signal.Stop(ch) }
}

// sent returns what the kernel still holds of what was written to c, in
// bytes the other side has not acknowledged (the end of the stream counts as
// one), how many it has acknowledged, and how long ago the kernel last sent
// some.
func sent(c *net.TCPConn) (queued int, acked uint64, quiet time.Duration, err error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0, 0, 0, err
	}
	var info *unix.TCPInfo
	cerr := raw.Control(func(fd uintptr) {
		if queued, err = unix.IoctlGetInt(int(fd), unix.SIOCOUTQ); err == nil {
			info, err = unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO)
		}
	})
	if cerr != nil {
		return 0, 0, 0, cerr
	}
	if err != nil {
		return 0, 0, 0, err
	}
	return queued, info.Bytes_acked, time.Duration(info.Last_data_sent) * time.Millisecond, nil
}
