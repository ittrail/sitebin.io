//go:build ee && linux

package cluster

import (
	"context"
	"net"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Every connection a node's two clients dial gives up on data the other
// member has not acknowledged after 30 s: a call to a member whose host
// vanished fails within that, not after the kernel's retransmissions.
func TestUserTimeoutSet(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	w, _ := forwardWriter(t, Options{}, false)
	for _, c := range []struct {
		name string
		cli  *Client
	}{{"the node's own client", w.node.cli}, {"the forward client", w.node.fwdCli}} {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			conn, err := c.cli.dialer.DialContext(ctx, "tcp", ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			raw, err := conn.(*net.TCPConn).SyscallConn()
			if err != nil {
				t.Fatal(err)
			}
			var got int
			var gerr error
			if err := raw.Control(func(fd uintptr) {
				got, gerr = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT)
			}); err != nil {
				t.Fatal(err)
			}
			if gerr != nil {
				t.Fatal(gerr)
			}
			if got != 30000 {
				t.Errorf("TCP_USER_TIMEOUT is %d ms, want 30000", got)
			}
		})
	}
}
