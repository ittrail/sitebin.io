//go:build ee

package containers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/internal/porttest"
)

const (
	serverOne = "3e11fa47-71ca-11e1-9e33-c80aa9429562"
	serverTwo = "4c1f6a32-0b5d-11ef-8f43-0242ac120002"

	replicaIP = "172.30.0.2"
)

// unavailable is an error of the cluster's link that has a word.
type unavailable dbreplica.Reason

func (u unavailable) Error() string         { return "refused" }
func (u unavailable) Why() dbreplica.Reason { return dbreplica.Reason(u) }

var errReset = errors.New("connection reset by peer")

// lineEnd is one end of a connection in memory. As with TCP its two directions
// end separately, and Close breaks what has not ended. Nothing is buffered: a
// write returns once the other end has read it.
type lineEnd struct {
	net.Conn // nil: the relay uses none of the rest
	r        *io.PipeReader
	w        *io.PipeWriter
	from     netip.Addr
}

func line(from string) (relayEnd, far *lineEnd) {
	r1, w1 := io.Pipe()
	r2, w2 := io.Pipe()
	a := netip.Addr{}
	if from != "" {
		a = netip.MustParseAddr(from)
	}
	return &lineEnd{r: r1, w: w2, from: a}, &lineEnd{r: r2, w: w1}
}

func (c *lineEnd) Read(p []byte) (int, error)  { return c.r.Read(p) }
func (c *lineEnd) Write(p []byte) (int, error) { return c.w.Write(p) }
func (c *lineEnd) CloseWrite() error           { return c.w.Close() }
func (c *lineEnd) RemoteAddr() net.Addr {
	return net.TCPAddrFromAddrPort(netip.AddrPortFrom(c.from, 40000))
}
func (c *lineEnd) Close() error {
	c.w.CloseWithError(errReset)
	c.r.CloseWithError(errReset)
	return nil
}

// writerConn is what cluster.Node.DialDatabase answers: how it is closed tells
// the writer whether the database's last bytes arrived.
type writerConn struct {
	halfCloser
	readAll, saidEnd, closed, clean atomic.Bool
}

type halfCloser interface {
	net.Conn
	CloseWrite() error
}

func (c *writerConn) Read(p []byte) (int, error) {
	n, err := c.halfCloser.Read(p)
	if err == io.EOF {
		c.readAll.Store(true)
	}
	return n, err
}

func (c *writerConn) CloseWrite() error {
	err := c.halfCloser.CloseWrite()
	if err == nil {
		c.saidEnd.Store(true)
	}
	return err
}

func (c *writerConn) Close() error {
	if c.closed.CompareAndSwap(false, true) {
		c.clean.Store(c.readAll.Load() && c.saidEnd.Load())
	}
	return c.halfCloser.Close()
}

// door is a listener whose connections the test makes.
type door struct {
	in   chan net.Conn
	shut chan struct{}
	once sync.Once
}

func newDoor() *door { return &door{in: make(chan net.Conn), shut: make(chan struct{})} }

func (d *door) Accept() (net.Conn, error) {
	select {
	case c := <-d.in:
		return c, nil
	case <-d.shut:
		return nil, net.ErrClosed
	}
}
func (d *door) Close() error   { d.once.Do(func() { close(d.shut) }); return nil }
func (d *door) Addr() net.Addr { return nil }

// stream is a connection through the relay: the replica's end, the database's,
// and what the relay got for its way to the writer.
type stream struct {
	replica, database *lineEnd
	up                *writerConn
}

func bothUses[T any](replication, checks T) map[dbreplica.StreamUse]T {
	return map[dbreplica.StreamUse]T{dbreplica.StreamReplication: replication, dbreplica.StreamChecks: checks}
}

// relayRig is a relay in memory, in a synctest bubble.
type relayRig struct {
	t                   *testing.T
	r                   *relay
	end                 context.CancelFunc
	replication, checks *door

	mu     sync.Mutex
	server string // behind the writer's line now
	refuse error  // the writer's answer, if it is one
	ip     string // the replica's address, or
	ipErr  error  // that the Engine does not say
	dials  int
	hold   chan struct{} // a dial waits for it
	made   *stream       // by the last dial
}

func newRelayRig(t *testing.T) *relayRig {
	g := &relayRig{t: t, replication: newDoor(), checks: newDoor(), server: serverOne, ip: replicaIP}
	ctx, end := context.WithCancel(t.Context())
	g.end = end
	g.r = newRelay(ctx, bothUses[net.Listener](g.replication, g.checks), g.address, g.dial)
	t.Cleanup(func() { end(); g.r.wait() })
	return g
}

func (g *relayRig) set(fn func()) { g.mu.Lock(); defer g.mu.Unlock(); fn() }

func (g *relayRig) address(context.Context) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.ip, g.ipErr
}

func (g *relayRig) dial(ctx context.Context, use dbreplica.StreamUse) (net.Conn, string, error) {
	g.mu.Lock()
	g.dials++
	hold, server, refuse := g.hold, g.server, g.refuse
	g.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return nil, "", ctx.Err()
		}
	}
	if refuse != nil {
		return nil, "", refuse
	}
	near, far := line("")
	up := &writerConn{halfCloser: near}
	g.set(func() { g.made = &stream{database: far, up: up} })
	return up, server, nil
}

// connect connects from an address to a port, and waits until the relay has
// done with it all it can do now.
func (g *relayRig) connect(from string, use dbreplica.StreamUse) *stream {
	g.t.Helper()
	d := g.checks
	if use == dbreplica.StreamReplication {
		d = g.replication
	}
	g.set(func() { g.made = nil })
	near, far := line(from)
	d.in <- near
	synctest.Wait()
	s := &stream{}
	g.set(func() {
		if g.made != nil {
			s = g.made
		}
	})
	s.replica = far
	return s
}

// open is a connection of the replica's that has to lead to the database.
func (g *relayRig) open(use dbreplica.StreamUse) *stream {
	g.t.Helper()
	s := g.connect(replicaIP, use)
	if s.up == nil || s.up.closed.Load() {
		g.t.Fatalf("no line for %s", use)
	}
	return s
}

// pass sends text from one end, which has to arrive at the other.
func (g *relayRig) pass(from, to *lineEnd, text string) {
	g.t.Helper()
	go from.Write([]byte(text))
	b := make([]byte, len(text))
	if _, err := io.ReadFull(to, b); err != nil || string(b) != text {
		g.t.Fatalf("%q arrived as %q, %v", text, b, err)
	}
}

// isBroken says that both ends of a refused or cut connection know it.
func (g *relayRig) isBroken(what string, s *stream) {
	g.t.Helper()
	synctest.Wait()
	if _, err := s.replica.Write([]byte("x")); err == nil {
		g.t.Errorf("%s: the replica can still write", what)
	}
	if s.up == nil {
		return
	}
	if !s.up.closed.Load() || s.up.clean.Load() {
		g.t.Errorf("%s: the writer's connection is closed: %v, as an end in order: %v", what, s.up.closed.Load(), s.up.clean.Load())
	}
}

// The writer reads the way its connection ends: an orderly one means that the
// replica has taken all the database had to say.
func TestRelayCarriesAndEnds(t *testing.T) {
	uses := []dbreplica.StreamUse{dbreplica.StreamReplication, dbreplica.StreamChecks}
	run := func(name string, uses []dbreplica.StreamUse, fn func(*testing.T, *relayRig, *stream)) {
		for _, use := range uses {
			t.Run(name+", "+string(use), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					g := newRelayRig(t)
					g.r.Allow(serverOne)
					s := g.open(use)
					g.pass(s.database, s.replica, "the server speaks first")
					g.pass(s.replica, s.database, "an answer")
					fn(t, g, s)
					if t.Failed() {
						return
					}
					synctest.Wait()
					g.r.mu.Lock()
					defer g.r.mu.Unlock()
					if len(g.r.conns) != 0 || len(g.r.slots) != 0 {
						t.Errorf("%d connections are left, and %d places taken", len(g.r.conns), len(g.r.slots))
					}
				})
			})
		}
	}
	ended := func(t *testing.T, what string, c *lineEnd) {
		t.Helper()
		if _, err := c.Read(make([]byte, 1)); err != io.EOF {
			t.Errorf("%s reads %v, not the end", what, err)
		}
	}

	run("the database ends", uses, func(t *testing.T, g *relayRig, s *stream) {
		go func() {
			s.database.Write([]byte("last words"))
			s.database.CloseWrite()
		}()
		b := make([]byte, len("last words"))
		if _, err := io.ReadFull(s.replica, b); err != nil || string(b) != "last words" {
			t.Fatalf("the replica reads %q, %v", b, err)
		}
		ended(t, "the replica", s.replica)
		// It has all of it, and may still have something to do.
		time.Sleep(time.Second)
		synctest.Wait()
		if s.up.closed.Load() || s.up.saidEnd.Load() {
			t.Fatal("the writer hears of an end before the replica ended its side")
		}
		g.pass(s.replica, s.database, "goodbye")
		s.replica.CloseWrite()
		synctest.Wait()
		if !s.up.clean.Load() {
			t.Error("the writer's connection does not end in order")
		}
	})
	run("the replica ends", uses[1:], func(t *testing.T, g *relayRig, s *stream) {
		s.replica.CloseWrite()
		ended(t, "the database", s.database)
		if s.up.closed.Load() {
			t.Fatal("the writer's connection is closed before the database ended")
		}
		g.pass(s.database, s.replica, "goodbye")
		s.database.CloseWrite()
		ended(t, "the replica", s.replica)
		synctest.Wait()
		if !s.up.clean.Load() {
			t.Error("the writer's connection does not end in order")
		}
	})
	// A server that sends its log would not notice for a while that nobody
	// reads it, and what it sends then is lost.
	run("the replica ends before the database did", uses[:1], func(t *testing.T, g *relayRig, s *stream) {
		s.replica.CloseWrite()
		g.isBroken("a replica that stopped", s)
	})
	run("the replica breaks", uses, func(t *testing.T, g *relayRig, s *stream) {
		s.replica.Close()
		g.isBroken("a replica that is gone", s)
	})
	run("the replica breaks after the database ended", uses, func(t *testing.T, g *relayRig, s *stream) {
		s.database.CloseWrite()
		ended(t, "the replica", s.replica)
		s.replica.Close()
		g.isBroken("a replica that is gone", s)
	})
	run("the replica is gone before it read all", uses, func(t *testing.T, g *relayRig, s *stream) {
		go func() {
			s.database.Write([]byte("last words"))
			s.database.CloseWrite()
		}()
		s.replica.Read(make([]byte, 1))
		s.replica.Close()
		g.isBroken("a replica that is gone", s)
	})
	run("the database breaks", uses, func(t *testing.T, g *relayRig, s *stream) {
		g.pass(s.database, s.replica, "worth having")
		s.database.Close()
		ended(t, "the replica", s.replica)
		s.replica.CloseWrite()
		g.isBroken("a database that is gone", s)
	})
}

func TestReplicationReachesOnlyTheAllowedServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newRelayRig(t)
		// Before the first check nothing is dialled for it, and the check's own
		// port is open.
		g.isBroken("replication before the check", g.connect(replicaIP, dbreplica.StreamReplication))
		if g.dials != 0 {
			t.Errorf("%d connections to the writer for nothing", g.dials)
		}
		s := g.open(dbreplica.StreamChecks)
		g.pass(s.database, s.replica, "a check")

		g.r.Allow(serverOne)
		s = g.open(dbreplica.StreamReplication)
		g.pass(s.database, s.replica, "events")

		// The primary started again, or it is another node's.
		g.set(func() { g.server = serverTwo })
		s = g.connect(replicaIP, dbreplica.StreamReplication)
		if s.up == nil {
			t.Fatal("the server was not asked for")
		}
		g.isBroken("replication from another server", s)
		s = g.open(dbreplica.StreamChecks)
		g.pass(s.database, s.replica, "a check of the other")

		g.r.Allow(strings.ToUpper(serverTwo))
		s = g.open(dbreplica.StreamReplication)
		g.pass(s.database, s.replica, "its events")
	})
}

func TestAnotherServerClosesRunningReplication(t *testing.T) {
	for name, next := range map[string]string{"another": serverTwo, "none": ""} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := newRelayRig(t)
				g.r.Allow(serverOne)
				one, two := g.open(dbreplica.StreamReplication), g.open(dbreplica.StreamReplication)
				check := g.open(dbreplica.StreamChecks)
				g.r.Allow(serverOne)
				g.pass(one.database, one.replica, "the same server goes on")

				// One is on its way when the answer changes.
				hold := make(chan struct{})
				g.set(func() { g.hold = hold })
				late := g.connect(replicaIP, dbreplica.StreamReplication)

				g.r.Allow(next)
				// At once, and not when their goroutines get to it.
				if !one.up.closed.Load() || !two.up.closed.Load() {
					t.Error("a stream from the server before is open")
				}
				g.isBroken("the first", one)
				g.isBroken("the second", two)
				g.pass(check.database, check.replica, "checks go on")

				close(hold)
				synctest.Wait()
				g.set(func() { late.up = g.made.up })
				g.isBroken("the one on its way", late)
			})
		})
	}
}

func TestRelayKeepsTheReasonOfTheLastRefusal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newRelayRig(t)
		want := func(when string, reason dbreplica.Reason) {
			t.Helper()
			if got, ok := g.r.LastError(); got != reason || ok != (reason != "") {
				t.Errorf("%s: %q, %v, want %q", when, got, ok, reason)
			}
		}
		want("at first", "")
		g.set(func() { g.refuse = fmt.Errorf("the writer: %w", unavailable(dbreplica.ReasonStopped)) })
		g.isBroken("a refused check", g.connect(replicaIP, dbreplica.StreamChecks))
		want("after a refusal", dbreplica.ReasonStopped)
		// That 3306 is closed here says nothing about the writer.
		g.connect(replicaIP, dbreplica.StreamReplication)
		time.Sleep(time.Hour)
		want("an hour later", dbreplica.ReasonStopped)
		g.set(func() { g.refuse = errors.New("no such names") })
		g.connect(replicaIP, dbreplica.StreamChecks)
		want("after an error without a word", dbreplica.ReasonNoConnection)
		g.set(func() { g.refuse = nil })
		s := g.open(dbreplica.StreamChecks)
		want("with a connection", "")
		s.replica.Close()

		// A dial that ends with the relay is no answer of the writer's.
		g.set(func() { g.hold = make(chan struct{}) })
		g.connect(replicaIP, dbreplica.StreamChecks)
		g.end()
		g.r.wait()
		want("at the end", "")
	})
}

// Sitebin's address in the replica's network is within reach of the Docker
// host and of Sitebin's own container, too.
func TestOnlyTheReplicaReachesTheRelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newRelayRig(t)
		g.r.Allow(serverOne)
		for _, use := range []dbreplica.StreamUse{dbreplica.StreamReplication, dbreplica.StreamChecks} {
			for _, from := range []string{"172.30.0.1", "172.30.0.3", "127.0.0.1", "fd00::2"} {
				g.isBroken(from, g.connect(from, use))
			}
		}
		if g.dials != 0 {
			t.Errorf("%d connections to the writer for strangers", g.dials)
		}
		g.open(dbreplica.StreamChecks).replica.Close()
		s := g.connect("::ffff:"+replicaIP, dbreplica.StreamChecks)
		g.pass(s.database, s.replica, "the same address in its other form")

		// A container that starts again may have another address.
		g.set(func() { g.ip = "172.30.0.7" })
		g.isBroken("the address before", g.connect(replicaIP, dbreplica.StreamChecks))
		s = g.connect("172.30.0.7", dbreplica.StreamChecks)
		g.pass(s.database, s.replica, "from the new one")

		// Nobody is the replica while it does not run, or nobody can say.
		dials := g.dials
		g.set(func() { g.ip = "" })
		g.isBroken("a stopped replica's", g.connect(replicaIP, dbreplica.StreamChecks))
		g.set(func() { g.ip, g.ipErr = replicaIP, errors.New("the Engine is gone") })
		g.isBroken("an address nobody can check", g.connect(replicaIP, dbreplica.StreamChecks))
		if g.dials != dials {
			t.Error("a connection to the writer for them")
		}
		if reason, ok := g.r.LastError(); reason != dbreplica.ReasonEngine || !ok {
			t.Errorf("the reason is %q, %v", reason, ok)
		}
	})
}

func TestNothingIsLeftWhenTheRelayEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) { // which fails when a goroutine is left
		g := newRelayRig(t)
		g.r.Allow(serverOne)
		streams := map[string]*stream{
			"an idle stream":                 g.open(dbreplica.StreamReplication),
			"one nobody reads":               g.open(dbreplica.StreamReplication),
			"one the writer does not read":   g.open(dbreplica.StreamChecks),
			"one the database ended":         g.open(dbreplica.StreamChecks),
			"a check that the replica ended": g.open(dbreplica.StreamChecks),
		}
		go io.Copy(streams["one nobody reads"].database, strings.NewReader(strings.Repeat("x", 1<<20)))
		go io.Copy(streams["one the writer does not read"].replica, strings.NewReader(strings.Repeat("x", 1<<20)))
		streams["one the database ended"].database.CloseWrite()
		streams["a check that the replica ended"].replica.CloseWrite()
		g.set(func() { g.hold = make(chan struct{}) })
		streams["one that is still dialled"] = g.connect(replicaIP, dbreplica.StreamChecks)
		synctest.Wait()

		g.end()
		g.r.wait()
		for name, s := range streams {
			g.isBroken(name, s)
		}
		for _, d := range []*door{g.replication, g.checks} {
			select {
			case <-d.shut:
			default:
				t.Error("a port is still open")
			}
		}
		g.r.Allow(serverTwo) // whoever has not heard of it yet
	})
}

// A replica that applies what it got may read nothing for hours, and one that
// is idle hears nothing.
func TestAPeerThatStopsReadingCostsABoundedAmount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newRelayRig(t)
		g.r.Allow(serverOne)
		s := g.open(dbreplica.StreamReplication)
		var taken atomic.Int64
		send := func(c *lineEnd) {
			b := bytes.Repeat([]byte("x"), 4<<10)
			for {
				n, err := c.Write(b)
				taken.Add(int64(n))
				if err != nil {
					return
				}
			}
		}
		go send(s.database)
		time.Sleep(72 * time.Hour)
		synctest.Wait()
		if n := taken.Load(); n > relayBuffer {
			t.Errorf("%d bytes are held for a replica that reads nothing", n)
		}
		if s.up.closed.Load() {
			t.Error("a replica that takes its time lost its stream")
		}
		if _, err := io.CopyN(io.Discard, s.replica, 1<<20); err != nil {
			t.Errorf("and then it reads: %v", err)
		}
		s.replica.Close()
		g.isBroken("then it is gone", s)

		// So many at a time, whoever asks for more.
		var open []*stream
		for range relayConns {
			open = append(open, g.open(dbreplica.StreamChecks))
		}
		dials := g.dials
		g.isBroken("one more", g.connect(replicaIP, dbreplica.StreamChecks))
		if g.dials != dials {
			t.Error("one more got as far as the writer")
		}
		open[0].replica.Close()
		synctest.Wait()
		g.open(dbreplica.StreamChecks)
	})
}

// With one side ended there is nothing to wait for but the other's rest.
func TestAHalfEndedStreamMayNotStandStill(t *testing.T) {
	for _, c := range []struct {
		name  string
		use   dbreplica.StreamUse
		first func(*stream) *lineEnd // ends its side
		then  func(*stream) *lineEnd // goes on for a while
	}{
		{"the database ended", dbreplica.StreamReplication, func(s *stream) *lineEnd { return s.database }, func(s *stream) *lineEnd { return s.replica }},
		{"the replica ended", dbreplica.StreamChecks, func(s *stream) *lineEnd { return s.replica }, func(s *stream) *lineEnd { return s.database }},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := newRelayRig(t)
				g.r.Allow(serverOne)
				s := g.open(c.use)
				first, then := c.first(s), c.then(s)
				time.Sleep(48 * time.Hour)
				g.pass(first, then, "after two days")
				first.CloseWrite()
				for range 20 { // ten minutes in all
					time.Sleep(relayStandstill - 2*relayLook)
					g.pass(then, first, "still at it")
				}
				time.Sleep(relayStandstill - 2*relayLook)
				synctest.Wait()
				if s.up.closed.Load() {
					t.Error("it is cut too early")
				}
				time.Sleep(5 * relayLook)
				g.isBroken("a stream that stands still", s)
			})
		})
	}
}

// A listener that has no descriptor left gets one again.
func TestTheRelayOutlivesAnErrorOfItsListener(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := &relayRig{t: t, replication: newDoor(), checks: newDoor(), server: serverOne, ip: replicaIP}
		ctx, end := context.WithCancel(t.Context())
		g.end = end
		var asked atomic.Int64
		g.r = newRelay(ctx, bothUses[net.Listener](g.replication, tiredListener{g.checks, &asked}), g.address, g.dial)
		defer func() { end(); g.r.wait() }()
		time.Sleep(time.Minute)
		if n := asked.Load(); n < 3 || n > 120 {
			t.Errorf("it was asked %d times in a minute", n)
		}
		s := g.open(dbreplica.StreamChecks)
		g.pass(s.database, s.replica, "and works again")
	})
}

// tiredListener fails three times first.
type tiredListener struct {
	*door
	asked *atomic.Int64
}

func (l tiredListener) Accept() (net.Conn, error) {
	if l.asked.Add(1) <= 3 {
		return nil, errors.New("too many open files")
	}
	return l.door.Accept()
}

func TestTheRelayListensOnTheOneAddress(t *testing.T) {
	// An address the Engine does not know yet would mean all of them.
	for _, ip := range []string{"", "0.0.0.0", "::", "::ffff:0.0.0.0", "sitebin", "127.0.0.1:3306"} {
		if _, err := startRelay(t.Context(), ip, nil, nil); err == nil {
			t.Errorf("%q: it listens", ip)
		}
	}
	lns, err := listenRelay(t.Context(), "127.0.0.1", bothUses(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	for _, ln := range lns {
		if a := ln.Addr().(*net.TCPAddr); !a.IP.Equal(net.IPv4(127, 0, 0, 1)) {
			t.Errorf("it listens on %s", a)
		}
		ln.Close()
	}

	// Both ports or none.
	first, second := porttest.Hold(t), porttest.Hold(t)
	second.Listen(t)
	first.Release()
	if _, err := listenRelay(t.Context(), "127.0.0.1", bothUses(portOf(first), portOf(second))); err == nil {
		t.Fatal("it listens on a port that is taken")
	}
	first.Listen(t)
}

func portOf(p *porttest.Port) int { return int(netip.MustParseAddrPort(p.Addr()).Port()) }

// The port for questions leads to any server. A replica that replicated over
// it could follow another one than the writer's.
func TestEachPortOfTheRelayHasItsUse(t *testing.T) {
	if want := bothUses(3306, 3307); !maps.Equal(relayPorts, want) {
		t.Errorf("the ports are %v, want %v", relayPorts, want)
	}
	for _, c := range []struct{ port, in string }{
		{fmt.Sprintf("SOURCE_PORT=%d,", relayPorts[dbreplica.StreamReplication]), sourceSQL("p")},
		{fmt.Sprintf(":%d'", relayPorts[dbreplica.StreamChecks]), cloneSQL("p")},
		{fmt.Sprintf(":%d IDENTIFIED", relayPorts[dbreplica.StreamChecks]), cloneSQL("p")},
	} {
		if !strings.Contains(c.in, c.port) {
			t.Errorf("no %q in %s", c.port, c.in)
		}
	}

	ports := bothUses(porttest.Hold(t), porttest.Hold(t))
	numbers := map[dbreplica.StreamUse]int{}
	for use, p := range ports {
		p.Release()
		numbers[use] = portOf(p)
	}
	lns, err := listenRelay(t.Context(), "127.0.0.1", numbers)
	if err != nil {
		t.Fatal(err)
	}
	uses := make(chan dbreplica.StreamUse, 1)
	ctx, end := context.WithCancel(t.Context())
	r := newRelay(ctx, lns, func(context.Context) (string, error) { return "127.0.0.1", nil },
		func(ctx context.Context, use dbreplica.StreamUse) (net.Conn, string, error) {
			uses <- use
			<-ctx.Done() // a refusal can be there before the client knows that it is connected
			return nil, "", ctx.Err()
		})
	defer func() { end(); r.wait() }()
	r.Allow(serverOne)
	for use, p := range ports {
		c, err := net.Dial("tcp", p.Addr())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if got := <-uses; got != use {
			t.Errorf("the port for %s is one for %s", use, got)
		}
	}
}

// addressEngine only answers inspections.
type addressEngine struct {
	engine
	got string
	in  Inspect
	err error
}

func (e *addressEngine) ContainerInspect(_ context.Context, id string) (Inspect, error) {
	e.got = id
	return e.in, e.err
}

func TestTheReplicasAddressIsTheOneInItsNetwork(t *testing.T) {
	const name = "sb-x-db-replica-nodeabcd"
	e := &addressEngine{}
	e.in.NetworkSettings.Networks = map[string]Endpoint{"another": {IPAddress: "172.30.9.9"}, name: {IPAddress: replicaIP}}
	ask := (&ReplicaManager{eng: e}).replicaAddress(name)
	if ip, err := ask(t.Context()); ip != replicaIP || err != nil || e.got != name {
		t.Errorf("%s is at %q, %v", e.got, ip, err)
	}
	delete(e.in.NetworkSettings.Networks, name)
	if ip, err := ask(t.Context()); ip != "" || err != nil {
		t.Errorf("without its network it is at %q, %v", ip, err)
	}
	e.err = errors.New("the Engine is gone")
	if ip, err := ask(t.Context()); ip != "" || !errors.Is(err, e.err) {
		t.Errorf("without the Engine it is at %q, %v", ip, err)
	}
}

// tcpRig is a relay over TCP, where the kernels hold what is under way.
type tcpRig struct {
	database net.Listener
	relay    net.Addr // its port for replication
	ups      chan *writerConn
}

func newTCPRig(t *testing.T) *tcpRig {
	t.Helper()
	database, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	lns, err := listenRelay(t.Context(), "127.0.0.1", bothUses(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	ctx, end := context.WithCancel(t.Context())
	g := &tcpRig{database: database, relay: lns[dbreplica.StreamReplication].Addr(), ups: make(chan *writerConn, 1)}
	r := newRelay(ctx, lns,
		func(context.Context) (string, error) { return "127.0.0.1", nil },
		func(ctx context.Context, _ dbreplica.StreamUse) (net.Conn, string, error) {
			c, err := new(net.Dialer).DialContext(ctx, "tcp", database.Addr().String())
			if err != nil {
				return nil, "", err
			}
			up := &writerConn{halfCloser: c.(*net.TCPConn)}
			g.ups <- up
			return up, serverOne, nil
		})
	t.Cleanup(func() { end(); r.wait() })
	r.Allow(serverOne)
	return g
}

// open is a connection of the replica's, and where it ends.
func (g *tcpRig) open(t *testing.T) (replica, db *net.TCPConn, up *writerConn) {
	t.Helper()
	c, err := net.Dial("tcp", g.relay.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	d, err := g.database.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return c.(*net.TCPConn), d.(*net.TCPConn), <-g.ups
}

// gone waits until the relay closes the writer's connection, however slow this
// machine is.
func gone(t *testing.T, up *writerConn) {
	t.Helper()
	for i := 0; !up.closed.Load(); i++ {
		if i == 60_000 {
			t.Fatal("the writer's connection stays open")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestRelayOverTCP(t *testing.T) {
	g := newTCPRig(t)
	log := bytes.Repeat([]byte("an event "), 200_000) // more than the kernels hold

	t.Run("a replica that reads all of it", func(t *testing.T) {
		replica, db, up := g.open(t)
		go func() {
			db.Write(log)
			db.CloseWrite()
		}()
		if got, err := io.ReadAll(replica); err != nil || !bytes.Equal(got, log) {
			t.Fatalf("%d of %d bytes arrive, %v", len(got), len(log), err)
		}
		if up.closed.Load() || up.saidEnd.Load() {
			t.Error("the writer hears of an end before the replica ended its side")
		}
		replica.Close()
		if gone(t, up); !up.clean.Load() {
			t.Error("the writer's connection does not end in order")
		}
	})
	t.Run("one that is killed with some of it unread", func(t *testing.T) {
		replica, db, up := g.open(t)
		db.Write(log[:32<<10])
		db.CloseWrite()
		if _, err := io.ReadFull(replica, make([]byte, 9)); err != nil {
			t.Fatal(err)
		}
		replica.Close()
		if gone(t, up); up.clean.Load() {
			t.Error("the writer is told that all of it arrived")
		}
	})
}
