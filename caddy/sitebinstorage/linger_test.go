//go:build linux

package sitebinstorage

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
)

// lingering serves h behind a Linger on loopback, as Caddy does, and returns
// the server with its address.
func lingering(t *testing.T, l *Linger, h http.HandlerFunc) (*http.Server, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h}
	go srv.Serve(l.WrapListener(ln))
	t.Cleanup(func() { srv.Close() })
	return srv, ln.Addr().String()
}

// ask sends one request on a connection of its own.
func ask(t *testing.T, addr string) (*net.TCPConn, *bufio.Reader) {
	t.Helper()
	return askWith(t, addr, net.Dialer{})
}

// askWith is ask through d.
func askWith(t *testing.T, addr string, d net.Dialer) (*net.TCPConn, *bufio.Reader) {
	t.Helper()
	c, err := d.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	io.WriteString(c, "GET / HTTP/1.1\r\nHost: example.test\r\n\r\n")
	return c.(*net.TCPConn), bufio.NewReader(c)
}

// end ends srv as Caddy ends on a signal, its servers first and its modules
// after them, and returns how long that took.
func end(t *testing.T, srv *http.Server, l *Linger) <-chan time.Duration {
	t.Helper()
	done := make(chan time.Duration, 1)
	start := time.Now()
	go func() {
		srv.Shutdown(context.Background())
		l.Cleanup()
		done <- time.Since(start)
	}()
	return done
}

// smallWindow dials with a receive buffer of a few KB, so that nearly all of
// an answer stays with the server's kernel until the client reads.
var smallWindow = net.Dialer{Control: func(_, _ string, c syscall.RawConn) error {
	var err error
	if cerr := c.Control(func(fd uintptr) { err = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 8<<10) }); cerr != nil {
		return cerr
	}
	return err
}}

// endedWithin is how long the end took, and fails the test when it is not
// over after most.
func endedWithin(t *testing.T, done <-chan time.Duration, most time.Duration) time.Duration {
	t.Helper()
	select {
	case took := <-done:
		return took
	case <-time.After(most):
		t.Fatalf("the server did not end within %v", most)
		return 0
	}
}

// taken waits until the kernel took the whole answer from the server.
func taken(t *testing.T, answered <-chan struct{}) {
	t.Helper()
	select {
	case <-answered:
	case <-time.After(10 * time.Second):
		t.Fatal("the kernel did not take the answer")
	}
}

const bigAnswer = 3 << 20 // the kernel takes most of it at once from a server that writes faster than its client reads

// An answer counts as finished for the server as soon as the kernel took its
// last byte. The end of a node waits until the client has it: what the
// kernel still held would go down with the container's network.
func TestLingerWaitsForWhatTheClientHasNotReadYet(t *testing.T) {
	for _, sends := range []bool{false, true} {
		name := "a client that only reads"
		if sends {
			name = "a client that sends while it reads, as HTTP/2 does" // to a closed socket the kernel answers that with a reset
		}
		t.Run(name, func(t *testing.T) {
			l := &Linger{}
			l.begin()
			answered := make(chan struct{})
			srv, addr := lingering(t, l, func(w http.ResponseWriter, _ *http.Request) {
				io.WriteString(w, strings.Repeat("x", bigAnswer))
				close(answered)
			})
			c, br := ask(t, addr)
			res, err := http.ReadResponse(br, nil)
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-answered:
			case <-time.After(10 * time.Second):
				t.Skip("the kernel did not take the whole answer: nothing to wait for")
			}
			done := end(t, srv, l)
			got, buf := 0, make([]byte, 64<<10)
			for {
				n, err := res.Body.Read(buf)
				got += n
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatalf("the answer broke off after %d of %d bytes: %v", got, bigAnswer, err)
				}
				if sends {
					c.Write([]byte("window"))
				}
				select {
				case took := <-done:
					t.Fatalf("the server ended after %v, when the client had read %d of %d bytes", took, got, bigAnswer)
				case <-time.After(10 * time.Millisecond):
				}
			}
			if got != bigAnswer {
				t.Errorf("the client got %d of %d bytes", got, bigAnswer)
			}
			c.Close()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Error("the server did not end once the client had everything and closed")
			}
		})
	}
}

// A client that has everything and does not close holds the end only as long
// as a load balancer may still pass on what the node sent it: hardly after a
// small answer, longer after a big one, and not at all when that time is
// over already.
func TestLingerLeavesQuietClients(t *testing.T) {
	if testing.Short() {
		t.Skip("holds waits of seconds against the clock")
	}
	defer func(d time.Duration) { lingerMost = d }(lingerMost)
	lingerMost = 3 * time.Second
	for _, c := range []struct {
		name       string
		answer     int
		idle       time.Duration
		least, max time.Duration
	}{
		{"a small answer just now", 100, 0, lingerLeast / 2, 2 * lingerLeast},
		{"a small answer a while ago", 100, lingerLeast + 500*time.Millisecond, 0, lingerLeast / 2},
		{"a big answer just now", bigAnswer, 0, lingerMost - 500*time.Millisecond, 2 * lingerMost},
		{"a big answer a while ago", bigAnswer, lingerMost + 500*time.Millisecond, 0, lingerLeast / 2},
	} {
		l := &Linger{}
		l.begin()
		srv, addr := lingering(t, l, func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, strings.Repeat("x", c.answer)) })
		_, br := ask(t, addr)
		res, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := io.Copy(io.Discard, res.Body); err != nil || n != int64(c.answer) {
			t.Fatalf("%s: read %d bytes, %v", c.name, n, err)
		}
		time.Sleep(c.idle)
		if took := <-end(t, srv, l); took < c.least || took > c.max {
			t.Errorf("%s: the client held the end for %v, want %v to %v", c.name, took, c.least, c.max)
		}
	}
}

// A client that stops reading holds the end for lingerMost, however little it
// took before: the kernel still has most of its answer.
func TestLingerGivesUpAClientThatStopsReading(t *testing.T) {
	if testing.Short() {
		t.Skip("holds waits of seconds against the clock")
	}
	defer func(d time.Duration) { lingerMost = d }(lingerMost)
	lingerMost = 3 * time.Second
	l := &Linger{}
	l.begin()
	answered := make(chan struct{})
	srv, addr := lingering(t, l, func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, strings.Repeat("x", 256<<10))
		close(answered)
	})
	askWith(t, addr, smallWindow)
	taken(t, answered)
	took := endedWithin(t, end(t, srv, l), 4*lingerMost)
	if least, most := lingerMost-500*time.Millisecond, 2*lingerMost; took < least || took > most {
		t.Errorf("the client held the end for %v, want %v to %v", took, least, most)
	}
}

// A client that reads slowly and steadily gets everything, also when that
// takes longer than lingerMost: each part it takes counts.
func TestLingerWaitsForASlowClientThatReadsOn(t *testing.T) {
	if testing.Short() {
		t.Skip("holds waits of seconds against the clock")
	}
	defer func(d time.Duration) { lingerMost = d }(lingerMost)
	lingerMost = 2 * time.Second
	const answer = 512 << 10
	l := &Linger{}
	l.begin()
	answered := make(chan struct{})
	srv, addr := lingering(t, l, func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, strings.Repeat("x", answer))
		close(answered)
	})
	c, br := askWith(t, addr, smallWindow)
	taken(t, answered)
	res, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	start, done := time.Now(), end(t, srv, l)
	for got := int64(0); got < answer; {
		n, err := io.CopyN(io.Discard, res.Body, 8<<10)
		if got += n; err != nil {
			t.Fatalf("the answer broke off after %d of %d bytes: %v", got, answer, err)
		}
		select {
		case took := <-done:
			t.Fatalf("the server ended after %v, when the client had read %d of %d bytes", took, got, answer)
		case <-time.After(60 * time.Millisecond):
		}
	}
	if took := time.Since(start); took < lingerMost+time.Second {
		t.Errorf("the client read for %v, too short to show anything", took)
	}
	c.Close()
	endedWithin(t, done, 5*time.Second)
}

// A client that closed its sending side gets everything too.
func TestLingerWaitsForAClientThatSendsNoMore(t *testing.T) {
	const answer = 256 << 10
	l := &Linger{}
	l.begin()
	answered := make(chan struct{})
	srv, addr := lingering(t, l, func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, strings.Repeat("x", answer))
		close(answered)
	})
	c, br := askWith(t, addr, smallWindow)
	taken(t, answered)
	done := end(t, srv, l)
	c.CloseWrite()
	select {
	case took := <-done:
		t.Fatalf("the server ended after %v, with nearly all of the answer unread", took)
	case <-time.After(3 * lingerPoll):
	}
	res, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := io.Copy(io.Discard, res.Body); err != nil || n != answer {
		t.Errorf("the client got %d of %d bytes, %v", n, answer, err)
	}
	endedWithin(t, done, 5*time.Second)
}

// A client that still sends is there, and what it sends (HTTP/2 window
// updates) says that it reads on.
func TestLingerWaitsWhileTheClientSends(t *testing.T) {
	if testing.Short() {
		t.Skip("holds waits of seconds against the clock")
	}
	l := &Linger{}
	l.begin()
	srv, addr := lingering(t, l, func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "small") })
	c, br := ask(t, addr)
	if _, err := http.ReadResponse(br, nil); err != nil {
		t.Fatal(err)
	}
	done := end(t, srv, l)
	for start := time.Now(); time.Since(start) < 3*lingerLeast; {
		select {
		case took := <-done:
			t.Fatalf("the server ended after %v, while the client still sent", took)
		case <-time.After(300 * time.Millisecond): // longer than lingerPoll: the first must not go to the server's own read
			io.WriteString(c, "w")
		}
	}
	endedWithin(t, done, 5*lingerLeast) // it sends no more
}

// A request that arrives just after the server closed the connection goes to
// the read the server still had open, and the server sets its deadlines for
// it. They must not take the limit off a client that then does nothing more.
func TestLingerKeepsItsLimitWhenARequestComesLate(t *testing.T) {
	l := &Linger{}
	l.begin()
	srv, addr := lingering(t, l, func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "small") })
	c, br := ask(t, addr)
	res, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, res.Body)
	done := end(t, srv, l)
	time.Sleep(lingerPoll / 4)
	io.WriteString(c, "GET / HTTP/1.1\r\nHost: example.test\r\n\r\n")
	endedWithin(t, done, 5*lingerLeast)
}

// Where the kernel does not say what it still holds, a connection closes as
// it always did.
func TestLingerClosesWhatItCannotSeeInto(t *testing.T) {
	defer func(f func(*net.TCPConn) (int, uint64, time.Duration, error)) { inKernel = f }(inKernel)
	inKernel = func(*net.TCPConn) (int, uint64, time.Duration, error) { return 0, 0, 0, errors.ErrUnsupported }
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	client, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	l := &Linger{}
	l.begin()
	c, err := l.WrapListener(ln).Accept()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Errorf("Close = %v", err)
	}
	if _, err := c.Write([]byte("x")); !errors.Is(err, net.ErrClosed) {
		t.Errorf("a write after Close = %v, want the connection closed", err)
	}
}

// The signal of a planned end is SIGUSR2, from the module's provisioning on.
func TestLingerBeginsOnTheSignal(t *testing.T) {
	caught := make(chan os.Signal, 1) // without a receiver the signal would end this process
	signal.Notify(caught, syscall.SIGUSR2)
	defer signal.Stop(caught)
	ctx, cancel := caddy.NewContext(caddy.Context{Context: context.Background()})
	defer cancel()
	l := &Linger{}
	if err := l.Provision(ctx); err != nil {
		t.Fatal(err)
	}
	if l.on.Load() {
		t.Fatal("it lingers before the signal")
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGUSR2); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); !l.on.Load(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("it does not linger after the signal")
		}
	}
}

// Until the node leaves the rotation, and when its run ends in another way
// (a new role), a connection closes as it always did and nothing is waited
// for.
func TestLingerOnlyOnAPlannedEnd(t *testing.T) {
	l := &Linger{}
	srv, addr := lingering(t, l, func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, strings.Repeat("x", bigAnswer)) })
	c, br := ask(t, addr)
	if _, err := http.ReadResponse(br, nil); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	srv.Shutdown(ctx)
	start := time.Now()
	l.Cleanup()
	if took := time.Since(start); took > time.Second {
		t.Errorf("the clean-up waited %v", took)
	}
	c.Write([]byte("to a closed socket"))
	if _, err := io.Copy(io.Discard, br); err == nil && ctx.Err() == nil {
		t.Log("the kernel delivered the answer all the same") // allowed: only the wait must not be there
	} else if err != nil && !errors.Is(err, net.ErrClosed) {
		t.Logf("the answer broke off as before: %v", err)
	}
}

func TestLingerCaddyfile(t *testing.T) {
	mod, err := caddy.GetModule("caddy.listeners.sitebin_linger")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := mod.New().(caddy.ListenerWrapper); !ok {
		t.Error("the module is no listener wrapper")
	}
	if err := new(Linger).UnmarshalCaddyfile(caddyfile.NewTestDispenser("sitebin_linger")); err != nil {
		t.Errorf("sitebin_linger: %v", err)
	}
	for _, bad := range []string{"sitebin_linger 5s", "sitebin_linger {\n\tquiet 5s\n}"} {
		if err := new(Linger).UnmarshalCaddyfile(caddyfile.NewTestDispenser(bad)); err == nil {
			t.Errorf("%q was taken", bad)
		}
	}
}
