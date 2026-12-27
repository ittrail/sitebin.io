//go:build ee && linux

package cluster

import (
	"context"
	"log/slog"
	"net"
	"strings"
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

// A kernel that refuses TCP_USER_TIMEOUT costs the bound, never the
// connection: the dial goes on, and the refusal is one WARN for the
// process, however many dials follow, naming the option, the cause and
// what is left to notice a vanished member.
func TestUserTimeoutRefusedStillDials(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	logs := &syncBuf{}
	logger := slog.New(slog.NewTextHandler(logs, nil))
	asked := 0
	old := userTimeout
	userTimeout = &userTimeoutSetter{
		set: func(fd, ms int) error {
			asked++
			return unix.ENOPROTOOPT
		},
		log: func() *slog.Logger { return logger },
	}
	t.Cleanup(func() { userTimeout = old })

	d := &net.Dialer{Timeout: dialTimeout, Control: dialControl}
	for i := range 2 {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		conn, err := d.DialContext(ctx, "tcp", ln.Addr().String())
		cancel()
		if err != nil {
			t.Fatalf("dial %d: %v", i+1, err)
		}
		conn.Close()
	}
	if asked != 2 {
		t.Errorf("the option was asked for %d times in two dials", asked)
	}
	s := logs.String()
	if strings.Count(s, "\n") != 1 || !strings.Contains(s, "level=WARN") {
		t.Fatalf("two refused dials logged, want one WARN:\n%s", s)
	}
	for _, want := range []string{"TCP_USER_TIMEOUT", unix.ENOPROTOOPT.Error(), "only by the calls' own deadlines"} {
		if !strings.Contains(s, want) {
			t.Errorf("the WARN does not say %q: %s", want, s)
		}
	}
}

// A side of a database's stream that is gone without a word is found by
// probes, also on an idle stream: about 30 s after its last sign of life, and
// the writer's two sides after 2 minutes. The writer gives them that much
// longer than a call between members gets, because a server that is busy may
// read nothing for a while, and the kernel has one bound for both.
func TestDatabaseStreamConnectionsAreProbed(t *testing.T) {
	w, f := linkPair(t, Options{})
	db := newTestDatabase(t, echo)
	dialled := make(chan net.Conn, 1)
	w.node.SetDatabaseSource(func(ctx context.Context, site, service string) (net.Conn, string, error) {
		c, server, err := db.source(ctx, site, service)
		dialled <- c
		return c, server, err
	})
	atFollower := mustDial(t, f, StreamReplication).(*databaseConn).Conn
	echoes(t, atFollower, "it runs")
	for _, c := range []struct {
		name        string
		conn        net.Conn
		userTimeout int
	}{
		{"the follower's end", atFollower, 30000},
		{"the writer's end", servedStream(t, w).raw, 120000},
		{"the database's", <-dialled, 120000},
	} {
		t.Run(c.name, func(t *testing.T) {
			raw, err := tcpOf(c.conn).SyscallConn()
			if err != nil {
				t.Fatal(err)
			}
			for _, o := range []struct {
				name              string
				level, opt, value int
			}{
				{"SO_KEEPALIVE", unix.SOL_SOCKET, unix.SO_KEEPALIVE, 1},
				{"TCP_KEEPIDLE", unix.IPPROTO_TCP, unix.TCP_KEEPIDLE, 15},
				{"TCP_KEEPINTVL", unix.IPPROTO_TCP, unix.TCP_KEEPINTVL, 5},
				{"TCP_KEEPCNT", unix.IPPROTO_TCP, unix.TCP_KEEPCNT, 3},
				{"TCP_USER_TIMEOUT", unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT, c.userTimeout},
			} {
				var got int
				var gerr error
				if err := raw.Control(func(fd uintptr) { got, gerr = unix.GetsockoptInt(int(fd), o.level, o.opt) }); err != nil || gerr != nil {
					t.Fatal(err, gerr)
				}
				if got != o.value {
					t.Errorf("%s is %d, want %d", o.name, got, o.value)
				}
			}
		})
	}
}
