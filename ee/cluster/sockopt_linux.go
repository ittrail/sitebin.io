//go:build ee && linux

package cluster

import (
	"log/slog"
	"strings"
	"sync"
	"syscall"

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
	var serr error
	if err := c.Control(func(fd uintptr) {
		serr = s.set(int(fd), int(tcpUserTimeout.Milliseconds()))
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
