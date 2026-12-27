//go:build ee && linux

package cluster

import (
	"log/slog"
	"net"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// dialControl sets TCP_USER_TIMEOUT to tcpUserTimeout on a connection to
// another member before it connects (net.Dialer.Control). A kernel that
// refuses the option costs the bound, never the connection: failing the
// dial would cut this node off from every member, which the cluster takes
// for a partition, while without the bound a vanished member is still
// noticed, later, by the calls' own deadlines and TCP keep-alive. The
// refusal is one WARN per process; every socket of the host is refused for
// the same reason.
func dialControl(network, address string, c syscall.RawConn) error {
	return userTimeout.control(network, c)
}

// userTimeoutSetter is what dialControl uses: the kernel call, where a
// refusal is said, and that it was said.
type userTimeoutSetter struct {
	set  func(fd, ms int) error
	log  func() *slog.Logger
	warn sync.Once
}

// userTimeout is dialControl's setter; a test puts its own in place.
var userTimeout = &userTimeoutSetter{
	set: func(fd, ms int) error {
		return unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT, ms)
	},
	log: slog.Default,
}

func (s *userTimeoutSetter) control(network string, c syscall.RawConn) error {
	if !strings.HasPrefix(network, "tcp") {
		return nil
	}
	return s.apply(c, tcpUserTimeout)
}

// setUserTimeout sets TCP_USER_TIMEOUT to d on a connection that is open,
// under dialControl's rule for a kernel that refuses it.
func setUserTimeout(c *net.TCPConn, d time.Duration) {
	if raw, err := c.SyscallConn(); err == nil {
		_ = userTimeout.apply(raw, d) // fails only on a closed connection
	}
}

// unsentBytes is how many bytes the kernel holds for the other side of c that
// the other side has not taken yet.
func unsentBytes(c *net.TCPConn) int {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0
	}
	k := 0
	_ = raw.Control(func(fd uintptr) {
		if v, err := unix.IoctlGetInt(int(fd), unix.SIOCOUTQ); err == nil {
			k = v
		}
	})
	return k
}

func (s *userTimeoutSetter) apply(c syscall.RawConn, d time.Duration) error {
	var serr error
	if err := c.Control(func(fd uintptr) {
		serr = s.set(int(fd), int(d.Milliseconds()))
	}); err != nil {
		return err
	}
	if serr != nil {
		s.warn.Do(func() {
			s.log().Warn("cluster: TCP_USER_TIMEOUT cannot be set on connections to other members; a member whose host vanished is then noticed only by the calls' own deadlines and TCP keep-alive",
				"error", serr)
		})
	}
	return nil
}
