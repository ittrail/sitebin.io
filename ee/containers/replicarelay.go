//go:build ee

package containers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
)

const (
	// relayConns is how many connections one replica has at most, also those
	// that are not let through. It needs one to replicate, two for the first
	// copy and one or two for questions; the writer allows six.
	relayConns = 16
	// relayBuffer is what a connection holds in each direction.
	relayBuffer = 32 << 10
	// relayStandstill is how long a connection may stand still one side of
	// which ended, as on the writer. With neither ended it may be idle for
	// good: a replica that applies what it got reads nothing meanwhile.
	relayStandstill = 30 * time.Second
	relayLook       = 250 * time.Millisecond
	// relayAsk bounds the Engine's answer to who the replica is, relayDial
	// the way to the writer, and relayTaken the wait for the replica's kernel
	// after both sides ended.
	relayAsk   = 5 * time.Second
	relayDial  = 30 * time.Second
	relayTaken = 5 * time.Second
	// relayPause is the wait after a listener's error.
	relayPause = time.Second
)

// relay is a replica's way to its primary. It listens on Sitebin's address in
// the replica's network and carries each connection to dial.
//
// That address is also within reach of Sitebin's own container, of the Docker
// host with everything that runs in its network, and of other containers where
// the host lets its bridges talk to each other. A database's own password is
// all that would stand between them and it. So a connection has to come from
// the address the Engine names for the replica's container at that moment.
type relay struct {
	ctx     context.Context
	replica func(context.Context) (string, error)
	dial    func(context.Context, dbreplica.StreamUse) (net.Conn, string, error)

	slots    chan struct{} // one for each connection
	wg       sync.WaitGroup
	stranger sync.Once // the warning about the first

	mu      sync.Mutex
	ended   bool
	allowed string            // the server replication may reach
	reason  dbreplica.Reason  // why the last way to the writer failed; "" when it did not
	conns   map[*relayed]bool // all that are open
}

// startRelay listens on this Sitebin's address in the replica's network, ip,
// until ctx ends, on relayPorts: for replication to the server Allow named
// last, and to none before that, and for checks to any.
//
// replica says which address the replica's container has now, "" for none;
// nobody else is let through. dial is the way to the primary and says which
// server it leads to, as cluster.Node.DialDatabase does.
func startRelay(ctx context.Context, ip string, replica func(context.Context) (string, error),
	dial func(context.Context, dbreplica.StreamUse) (net.Conn, string, error)) (*relay, error) {
	lns, err := listenRelay(ctx, ip, relayPorts)
	if err != nil {
		return nil, err
	}
	return newRelay(ctx, lns, replica, dial), nil
}

// listenRelay listens on all ports of the one address ip, or on none.
func listenRelay(ctx context.Context, ip string, ports map[dbreplica.StreamUse]int) (map[dbreplica.StreamUse]net.Listener, error) {
	a, err := netip.ParseAddr(ip)
	if err != nil || a.Unmap().IsUnspecified() {
		// Without an address it would be every one this node has.
		return nil, fmt.Errorf("%q is no address in the replica's network", ip)
	}
	lns := map[dbreplica.StreamUse]net.Listener{}
	for use, p := range ports {
		ln, err := new(net.ListenConfig).Listen(ctx, "tcp", net.JoinHostPort(ip, strconv.Itoa(p)))
		if err != nil {
			for _, ln := range lns {
				ln.Close()
			}
			return nil, err
		}
		lns[use] = ln
	}
	return lns, nil
}

func newRelay(ctx context.Context, lns map[dbreplica.StreamUse]net.Listener, replica func(context.Context) (string, error),
	dial func(context.Context, dbreplica.StreamUse) (net.Conn, string, error)) *relay {
	r := &relay{
		ctx: ctx, replica: replica, dial: dial,
		slots: make(chan struct{}, relayConns), conns: map[*relayed]bool{},
	}
	for use, ln := range lns {
		r.wg.Go(func() { r.accept(ln, use) })
	}
	r.wg.Go(func() {
		<-ctx.Done()
		for _, ln := range lns {
			ln.Close()
		}
		r.cutIf(func() { r.ended = true }, func(*relayed) bool { return true })
	})
	return r
}

// wait returns once the relay's context ended and nothing of it is left.
func (r *relay) wait() { r.wg.Wait() }

// Allow opens the port for replication to one server, by its UUID, or to none with "".
// When it returns, every replication connection to another one is closed.
func (r *relay) Allow(server string) {
	r.cutIf(func() { r.allowed = server }, func(s *relayed) bool {
		return s.use == dbreplica.StreamReplication && s.up != nil && !r.mayLocked(s.use, s.server)
	})
}

// LastError is why the last connection to the writer that was asked for did not
// come about, and false when it did. A connection that this side refused does
// not count.
func (r *relay) LastError() (dbreplica.Reason, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reason, r.reason != ""
}

// mayLocked reports whether a connection for use may lead to server.
func (r *relay) mayLocked(use dbreplica.StreamUse, server string) bool {
	return use != dbreplica.StreamReplication || r.allowed != "" && strings.EqualFold(server, r.allowed)
}

// cutIf makes a change and cuts the connections that it ends.
func (r *relay) cutIf(change func(), which func(*relayed) bool) {
	r.mu.Lock()
	change()
	var cut []*relayed
	for s := range r.conns {
		if which(s) {
			cut = append(cut, s)
		}
	}
	r.mu.Unlock()
	for _, s := range cut { // closing may take a moment
		s.cut()
	}
}

func (r *relay) accept(ln net.Listener, use dbreplica.StreamUse) {
	for {
		c, err := ln.Accept()
		switch {
		case errors.Is(err, net.ErrClosed):
			return
		case err != nil: // no descriptor is left, for example
			select {
			case <-r.ctx.Done():
				return
			case <-time.After(relayPause):
			}
			continue
		}
		s := &relayed{use: use, client: c}
		select {
		case r.slots <- struct{}{}:
			r.wg.Go(func() {
				defer func() { <-r.slots }()
				r.serve(s)
			})
		default:
			s.cut()
		}
	}
}

// serve is one connection from its beginning to its end.
func (r *relay) serve(s *relayed) {
	defer func() {
		s.cut()
		r.mu.Lock()
		delete(r.conns, s)
		r.mu.Unlock()
	}()
	r.mu.Lock()
	ended, open := r.ended, s.use != dbreplica.StreamReplication || r.allowed != ""
	if !ended {
		r.conns[s] = true // from now on the end of ctx cuts it
	}
	r.mu.Unlock()
	if ended || !open || !r.isReplica(s.client) {
		return
	}
	ctx, cancel := context.WithTimeout(r.ctx, relayDial)
	defer cancel()
	up, server, err := r.dial(ctx, s.use)
	if err != nil {
		r.note(dbreplica.ReasonOf(err))
		return
	}
	r.note("")
	r.mu.Lock()
	may := !r.ended && r.mayLocked(s.use, server) // it may have changed meanwhile
	if may {
		s.up, s.server = up, server
	}
	r.mu.Unlock()
	if !may {
		up.Close()
		return
	}
	s.carry()
}

// isReplica reports whether c comes from the replica's container.
func (r *relay) isReplica(c net.Conn) bool {
	ctx, cancel := context.WithTimeout(r.ctx, relayAsk)
	defer cancel()
	ip, err := r.replica(ctx)
	if err != nil {
		r.note(dbreplica.ReasonEngine)
		return false
	}
	is, err := netip.ParseAddr(ip)
	from, ok := c.RemoteAddr().(*net.TCPAddr)
	if err == nil && ok && from.AddrPort().Addr().Unmap() == is.Unmap() {
		return true
	}
	r.stranger.Do(func() {
		slog.Warn("containers: a connection for a database's replica did not come from it and is refused; so are others like it",
			"from", c.RemoteAddr().String(), "replica", ip)
	})
	return false
}

// note keeps why the way to the writer failed, or with "" that it did not.
// What fails because the relay ends says nothing about it.
func (r *relay) note(reason dbreplica.Reason) {
	if reason != "" && r.ctx.Err() != nil {
		return
	}
	r.mu.Lock()
	r.reason = reason
	r.mu.Unlock()
}

// relayed is one connection from the replica, client, and its way to the
// database, up.
type relayed struct {
	use    dbreplica.StreamUse
	client net.Conn
	up     net.Conn // nil until there is one; written under relay.mu
	server string   // the one up leads to
	moved  atomic.Int64
}

// cut closes both at once, whatever is under way.
func (s *relayed) cut() {
	if s.up != nil {
		s.up.Close()
	}
	if c, ok := s.client.(*net.TCPConn); ok {
		c.SetLinger(0) // the kernel would go on for a peer that reads nothing
	}
	s.client.Close()
}

// databaseEnd is how the database's side of a connection came to its end.
type databaseEnd int

const (
	databaseEnded databaseEnd = iota // in order, and all of it was passed on
	databaseBroke                    // what came before was passed on
	replicaRefused
)

// carry passes bytes on in both directions until both sides ended, and closes
// both connections.
//
// The writer takes an orderly end of its connection for proof that the replica
// has everything the database had to say, and a database that stops waits for
// that. So the end of this side is only said once the replica, after the
// database's end was passed on to it, ended its own and its kernel took it
// all. Everything else is a break. What a replica had taken and not read when
// it stopped of its own accord in that very moment cannot be seen from here.
func (s *relayed) carry() {
	var wg sync.WaitGroup
	defer wg.Wait()
	defer s.cut() // which ends the two
	replica, database := make(chan bool, 1), make(chan databaseEnd, 1)
	wg.Go(func() { replica <- s.fromReplica() })
	wg.Go(func() { database <- s.fromDatabase() })

	select {
	case how := <-database:
		if how == replicaRefused {
			return
		}
		if how == databaseBroke {
			s.up.Close()
		}
		if closeWrite(s.client) != nil {
			return
		}
		inOrder, ok := await(s, replica)
		if !ok || !inOrder || how != databaseEnded || !s.delivered() || closeWrite(s.up) != nil {
			return
		}
	case inOrder := <-replica:
		// A server that sends its log does not notice this end for a while,
		// and nobody reads what it sends then.
		if !inOrder || s.use == dbreplica.StreamReplication || closeWrite(s.up) != nil {
			return
		}
		if how, ok := await(s, database); !ok || how != databaseEnded {
			return
		}
		closeWrite(s.client) // it may be gone altogether
	}
	s.up.Close()
	s.client.Close()
}

// fromReplica passes on what the replica sends, and reports whether it ended
// its side in order. A database that takes nothing more is no reason to end:
// what it said last may still be on its way.
func (s *relayed) fromReplica() bool {
	buf := make([]byte, relayBuffer)
	takes := true
	for {
		n, err := s.client.Read(buf)
		if n > 0 && takes {
			_, werr := s.up.Write(buf[:n])
			takes = werr == nil
			s.moved.Add(1)
		}
		if err != nil {
			return err == io.EOF
		}
	}
}

// fromDatabase passes on what the database sends.
func (s *relayed) fromDatabase() databaseEnd {
	buf := make([]byte, relayBuffer)
	for {
		n, err := s.up.Read(buf)
		if n > 0 {
			if _, werr := s.client.Write(buf[:n]); werr != nil {
				return replicaRefused
			}
			s.moved.Add(1)
		}
		if err == io.EOF {
			return databaseEnded
		}
		if err != nil {
			return databaseBroke
		}
	}
}

// await waits for the end of the other side. It gives up when nothing has
// moved for relayStandstill: nothing passed on, and nothing taken of what the
// kernel holds for the replica.
func await[T any](s *relayed, end <-chan T) (how T, ok bool) {
	t := time.NewTicker(relayLook)
	defer t.Stop()
	moved, unsent, since := s.moved.Load(), s.unsent(), time.Now()
	for {
		select {
		case how = <-end:
			return how, true
		case <-t.C:
			if m, u := s.moved.Load(), s.unsent(); m != moved || u != unsent {
				moved, unsent, since = m, u, time.Now()
			} else if time.Since(since) >= relayStandstill {
				return how, false
			}
		}
	}
}

func (s *relayed) unsent() int {
	c, ok := s.client.(*net.TCPConn)
	if !ok {
		return 0
	}
	n, _ := unsentTo(c)
	return n
}

// delivered reports whether the replica's kernel took everything, this side's
// end included, and answered with no reset. A replica that closed before the
// last bytes came looks like one that read them until then.
func (s *relayed) delivered() bool {
	c, ok := s.client.(*net.TCPConn)
	if !ok {
		return true
	}
	for begin := time.Now(); time.Since(begin) < relayTaken; time.Sleep(time.Millisecond) {
		n, err := unsentTo(c)
		if err == nil {
			err = pendingError(c)
		}
		if err != nil {
			return false
		}
		if n == 0 {
			return true
		}
	}
	return false
}

func closeWrite(c net.Conn) error {
	h, ok := c.(interface{ CloseWrite() error })
	if !ok {
		return errors.ErrUnsupported
	}
	return h.CloseWrite()
}

// replicaAddress answers which address the container name has in the network
// name, which a replica's container and network share; "" while it does not run.
func (m *ReplicaManager) replicaAddress(name string) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		in, err := m.eng.ContainerInspect(ctx, name)
		if err != nil {
			return "", err
		}
		return in.NetworkSettings.Networks[name].IPAddress, nil
	}
}
