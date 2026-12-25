package sitebinstorage

import (
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
)

// How long a connection the server closed may move no byte before it counts
// as over: lingerMost while the kernel still holds some of an answer. Once
// the other side has all of it, a client reads that whatever happens here,
// but a load balancer may still be passing it on, unseen from here, and
// drops it when this node is gone: so it gets the time its client needs at
// lingerRate for what the connection carried, within lingerLeast and
// lingerMost. (What a balancer holds of one connection is its receive
// buffer, about 4 MB at Linux's defaults: 30 s.) One that has everything
// closes at once, unless it is gone or never looks at an idle connection.
var lingerMost = 30 * time.Second

const (
	lingerLeast = time.Second
	lingerRate  = 128 << 10 // bytes a second
)

// patience is how long a connection may be quiet whose kernel still holds
// queued bytes, after the other side took acked.
func patience(queued int, acked uint64) time.Duration {
	if queued > 1 || acked >= uint64(lingerMost/time.Second)*lingerRate { // 1 is the end of the stream itself
		return lingerMost
	}
	return max(lingerLeast, time.Duration(acked)*time.Second/lingerRate)
}

// inKernel is sent, but for the tests.
var inKernel = sent

// lingerPoll is how often a lingering connection's progress is looked at.
const lingerPoll = 200 * time.Millisecond

func init() { caddy.RegisterModule(new(Linger)) }

var (
	_ caddy.Provisioner     = (*Linger)(nil)
	_ caddy.ListenerWrapper = (*Linger)(nil)
	_ caddy.CleanerUpper    = (*Linger)(nil)
	_ caddyfile.Unmarshaler = (*Linger)(nil)
)

// Linger is the listener wrapper caddy.listeners.sitebin_linger of a Sitebin
// cluster node's public ports: it lets the last bytes of an answer reach the
// client before a node that leaves the rotation ends.
//
// A server is done with an answer once the kernel took its last byte. What a
// slow client has not read by then, up to some megabytes, sits in the
// kernel, and a container that ends takes its network and all of that with
// it. Over HTTP/2 it is lost even sooner: the client still sends (window
// updates), and to a closed socket the kernel answers that with a reset.
//
// So from the signal of a planned end on (SIGUSR2, which the Sitebin process
// sends as its node leaves the rotation), a connection the server closes is
// only shut for writing. What the client sends is read and dropped until it
// closes too, which it does once it has everything, or until nothing moved
// for a while (patience). Caddy, which cleans up its modules last, ends
// after that. Before the signal, and without it, as when a node restarts in
// a new role, a connection closes as it always does and nothing is waited
// for.
type Linger struct {
	on atomic.Bool

	mu   sync.Mutex
	open map[*net.TCPConn]chan struct{} // the lingering connections, each closed when it is over
}

// CaddyModule names the module.
func (*Linger) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{ID: "caddy.listeners.sitebin_linger", New: func() caddy.Module { return new(Linger) }}
}

// UnmarshalCaddyfile reads the listener wrapper sitebin_linger, which takes
// nothing.
func (l *Linger) UnmarshalCaddyfile(d *caddyfile.Dispenser) error {
	d.Next() // the module's name
	if d.NextArg() || d.NextBlock(0) {
		return d.ArgErr()
	}
	return nil
}

// Provision waits for the signal of a planned end.
func (l *Linger) Provision(ctx caddy.Context) error {
	planned, stop := plannedEnd()
	go func() {
		defer stop()
		select {
		case <-planned:
			l.begin()
		case <-ctx.Done():
		}
	}()
	return nil
}

func (l *Linger) begin() { l.on.Store(true) }

// WrapListener has every TCP connection of ln close through l.
func (l *Linger) WrapListener(ln net.Listener) net.Listener { return &lingerListener{ln, l} }

// Cleanup waits until every lingering connection is over. It has no limit of
// its own: the Sitebin process ends Caddy at once when the stop grace runs
// out.
func (l *Linger) Cleanup() error {
	for {
		l.mu.Lock()
		var over chan struct{}
		for _, over = range l.open {
			break
		}
		l.mu.Unlock()
		if over == nil {
			return nil
		}
		<-over
	}
}

// close closes c, now or once its client has everything.
func (l *Linger) close(c *net.TCPConn) error {
	if !l.on.Load() {
		return c.Close()
	}
	queued, acked, quiet, err := inKernel(c)
	if err != nil || queued == 0 && quiet >= patience(queued, acked) {
		return c.Close()
	}
	over := make(chan struct{})
	l.mu.Lock()
	if l.open == nil {
		l.open = map[*net.TCPConn]chan struct{}{}
	}
	l.open[c] = over
	l.mu.Unlock()
	go func() {
		defer func() {
			c.Close()
			l.mu.Lock()
			delete(l.open, c)
			l.mu.Unlock()
			close(over)
		}()
		linger(c, queued, acked, time.Now().Add(-quiet))
	}()
	return nil
}

// linger shuts c for writing, behind what the kernel still holds for the
// client, and reads until the client closes, breaks off, or nothing moved
// for its patience; moved is when something last did. A read of the server's
// own that still waits on c ends with the first deadline.
func linger(c *net.TCPConn, queued int, acked uint64, moved time.Time) {
	if c.CloseWrite() != nil {
		return
	}
	buf := make([]byte, 4<<10)
	for time.Since(moved) < patience(queued, acked) {
		if c.SetReadDeadline(time.Now().Add(lingerPoll)) != nil {
			return
		}
		n, rerr := c.Read(buf)
		now, took, _, err := inKernel(c)
		if err != nil {
			return
		}
		if n > 0 || now != queued {
			moved = time.Now()
		}
		queued, acked = now, took
		switch {
		case rerr == nil, errors.Is(rerr, os.ErrDeadlineExceeded):
		case rerr == io.EOF && queued > 1: // the client sends no more and still reads
			time.Sleep(lingerPoll)
		default:
			return
		}
	}
}

type lingerListener struct {
	net.Listener
	l *Linger
}

func (ln *lingerListener) Accept() (net.Conn, error) {
	c, err := ln.Listener.Accept()
	if tc, ok := c.(*net.TCPConn); ok && err == nil {
		return &lingerConn{TCPConn: tc, l: ln.l}, nil
	}
	return c, err
}

// lingerConn is a connection that closes through its Linger. All else is the
// TCP connection's own, the kernel's file copy included.
type lingerConn struct {
	*net.TCPConn
	l    *Linger
	once sync.Once
	err  error

	mu     sync.Mutex
	closed bool
}

func (c *lingerConn) Close() error {
	c.once.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.mu.Unlock()
		c.err = c.l.close(c.TCPConn)
	})
	return c.err
}

// SetReadDeadline and SetDeadline fail once the connection is closed, as on
// any other: the deadlines are linger's from then on. The server may still
// hold a read, get a request with it, and set its own.
func (c *lingerConn) SetReadDeadline(t time.Time) error {
	return c.whileOpen(func() error { return c.TCPConn.SetReadDeadline(t) })
}

func (c *lingerConn) SetDeadline(t time.Time) error {
	return c.whileOpen(func() error { return c.TCPConn.SetDeadline(t) })
}

func (c *lingerConn) whileOpen(f func() error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return net.ErrClosed
	}
	return f()
}
