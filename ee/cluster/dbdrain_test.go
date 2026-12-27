//go:build ee

package cluster

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
)

// A close reaches a stream that is only beginning, too.
func TestClosingStopsAStreamThatBegins(t *testing.T) {
	w, f := linkPair(t, Options{})
	db := newTestDatabase(t, echo)
	asked, goOn := make(chan struct{}, 2), make(chan struct{})
	w.node.SetDatabaseSource(func(ctx context.Context, site, service string) (net.Conn, string, error) {
		asked <- struct{}{}
		<-goOn // whatever ctx says
		return db.source(context.Background(), site, service)
	})
	failed := make(chan error, 2)
	for _, use := range []StreamUse{StreamChecks, StreamReplication} {
		go func() {
			_, _, err := f.node.DialDatabase(context.Background(), dbSite, dbService, use)
			failed <- err
		}()
	}
	<-asked
	<-asked
	w.node.CloseDatabaseStreams(dbSite, dbService, StreamChecks)
	wait := w.node.DrainDatabaseStreams(dbSite, dbService)
	w.node.OpenDatabaseStreams(dbSite, dbService)
	close(goOn)
	if err := wait(context.Background()); err != nil {
		t.Errorf("a drain of what never began = %v", err)
	}
	for range 2 {
		wantUnavailable(t, <-failed, dbreplica.ReasonStopped)
	}
	waitUntil(t, "nothing to be left", func() bool { return streamCount(w.node) == 0 && db.open.Load() == 0 })
}

// A refusal ends by itself, so that a start of a database that forgot to say
// so does not leave its replicas without a connection for good. Whoever
// still stops the database renews it.
func TestARefusalEndsByItself(t *testing.T) {
	w, f := linkPair(t, Options{})
	clock := stopClock(w)
	w.node.SetDatabaseSource(newTestDatabase(t, echo).source)
	refuse := func() {
		w.node.CloseDatabaseStreams(dbSite, dbService, StreamChecks)
		w.node.DrainDatabaseStreams(dbSite, dbService)
	}
	refused := func() {
		t.Helper()
		for _, use := range []StreamUse{StreamChecks, StreamReplication} {
			_, err := dialDatabase(t, f, dbService, use)
			wantUnavailable(t, err, dbreplica.ReasonStopped)
		}
	}
	refuse()
	clock.advance(DatabaseRefusal - time.Second)
	refused()
	refuse()
	clock.advance(DatabaseRefusal - time.Second)
	refused()
	clock.advance(time.Second)
	echoes(t, mustDial(t, f, StreamChecks), "checks again")
	echoes(t, mustDial(t, f, StreamReplication), "replication again")

	// Nor do the refusals of databases nobody asks for any more stay.
	refuse()
	clock.advance(DatabaseRefusal)
	w.node.CloseDatabaseStreams(dbSite, "db2", StreamChecks)
	scaled(w, func(s *databaseStreams) {
		if k := len(s.shut); k != 1 {
			t.Errorf("%d refusals are kept, want 1", k)
		}
	})
}

// A connection that comes to a stream that was just ended is closed, not kept.
func TestClosingClosesWhatComesLate(t *testing.T) {
	w, f := linkPair(t, Options{})
	w.node.SetDatabaseSource(newTestDatabase(t, echo).source)
	peer, _ := w.node.cur.Load().Node(f.node.Self().NodeID)
	s := &databaseStream{streamKey: streamKey{dbSite, dbService, StreamChecks}, peer: peer, cancel: func() {}}
	if _, refused := w.node.addStream(s); refused != nil {
		t.Fatalf("refused: %+v", *refused)
	}
	w.node.CloseDatabaseStreams(dbSite, dbService, StreamChecks)
	c, there := net.Pipe()
	defer there.Close()
	if r := w.node.streams.attach(s, c, true); r == nil || *r != refusedStopped {
		t.Errorf("attach = %+v, want the reason it was ended for", r)
	}
	there.SetReadDeadline(time.Now().Add(forwardBound))
	if _, err := there.Read(make([]byte, 1)); err != io.EOF {
		t.Errorf("the late connection reads %v, want its end", err)
	}
	w.node.streams.remove(s)
}

// Whether a replica is connected is asked right after new streams are refused.
// Only a replica's own connection counts, on the node that serves it, and one
// that ended is none, also while the last of it is still cleared away.
func TestHasDatabaseStream(t *testing.T) {
	w, f := linkPair(t, Options{})
	w.node.SetDatabaseSource(newTestDatabase(t, echo).source)
	has := func(want bool, when string) {
		t.Helper()
		if got := w.node.HasDatabaseStream(dbSite, dbService); got != want {
			t.Errorf("%s: %v", when, got)
		}
	}
	has(false, "at first")
	mustDial(t, f, StreamChecks)
	has(false, "with a connection for checks")
	c := mustDial(t, f, StreamReplication)
	waitUntil(t, "the stream", func() bool { return w.node.HasDatabaseStream(dbSite, dbService) })
	if w.node.HasDatabaseStream(dbSite, "other") || f.node.HasDatabaseStream(dbSite, dbService) {
		t.Error("another service or the follower has it, too")
	}
	wait := w.node.DrainDatabaseStreams(dbSite, dbService)
	has(true, "while it is drained")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := wait(ctx); err == nil {
		t.Error("the cut stream ran out")
	}
	has(false, "after the drain")
	c.Close()

	h := &w.node.streams
	for when, s := range map[string]*databaseStream{
		"with one that did not begin": {streamKey: streamKey{dbSite, dbService, StreamReplication}},
		"with one that was cut":       {streamKey: streamKey{dbSite, dbService, StreamReplication}, begun: true, end: &refusedStopped},
	} {
		h.mu.Lock()
		h.open[s] = struct{}{}
		h.mu.Unlock()
		has(false, when)
		h.mu.Lock()
		delete(h.open, s)
		h.mu.Unlock()
	}
}

// dumping is a database that sends dump in answer to the first byte it
// reads and ends then, as a server does whose dump threads are ended.
func dumping(t *testing.T, w *testNode, dump []byte) *testDatabase {
	t.Helper()
	db := newTestDatabase(t, func(c *net.TCPConn) {
		if _, err := c.Read(make([]byte, 1)); err != nil {
			return
		}
		c.Write(dump)
	})
	w.node.SetDatabaseSource(db.source)
	return db
}

// smallBuffer keeps what the follower's kernel holds of a stream small, so
// that the rest waits on the writer.
func smallBuffer(t *testing.T, c net.Conn) {
	t.Helper()
	tc := c.(*databaseConn).Conn.(*tls.Conn).NetConn().(*net.TCPConn)
	if err := tc.SetReadBuffer(32 << 10); err != nil {
		t.Fatal(err)
	}
}

// A follower that reads slowly, over many times what a stream may stand
// still, gets every byte: also those the database's end left in the kernel,
// which this process no longer moves.
func TestADrainWaitsForTheLastByte(t *testing.T) {
	const bound = 10 * time.Millisecond // how often it is looked at follows from it
	w, f := linkPair(t, Options{})
	scaled(w, func(s *databaseStreams) { s.standstill = bound })
	clock := stopClock(w)
	began := clock.now()
	dump := randomBytes(t, 10<<20)
	dumping(t, w, dump)
	c := mustDial(t, f, StreamReplication)
	smallBuffer(t, c)
	s := servedStream(t, w)
	io.WriteString(c, "x")

	wait := w.node.DrainDatabaseStreams(dbSite, dbService)
	waited := make(chan error, 1)
	go func() { waited <- wait(context.Background()) }()
	_, err := dialDatabase(t, f, dbService, StreamReplication)
	wantUnavailable(t, err, dbreplica.ReasonStopped)

	var got []byte
	for buf := make([]byte, 256<<10); ; {
		c.SetDeadline(time.Now().Add(time.Minute))
		moved, unsent := s.moved.Load(), unsentBytes(s.raw)
		k, err := io.ReadFull(c, buf)
		got = append(got, buf[:k]...)
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			t.Fatalf("after %d bytes: %v", len(got), err)
		}
		// Half the time a stream may stand still passes with each piece, once
		// that moved something on the writer. The last pieces, which only the
		// follower's kernel still has, move nothing there.
		more := func() bool { return s.moved.Load() != moved || unsentBytes(s.raw) != unsent }
		waitUntil(t, "the writer gets rid of more", func() bool { return more() || s.passed.Load() && unsent == 0 })
		if more() {
			clock.advance(bound / 2)
			clock.lookedAt(t)
		}
	}
	if d := clock.now().Sub(began); d < 5*bound {
		t.Errorf("only %v passed while the follower read, too little for this test", d)
	}
	select {
	case err := <-waited:
		t.Fatalf("the drain ended before the follower did: %v", err)
	default:
	}
	closeWriteOf(t, c)
	c.Close()
	if err := within(t, "the drain's end", waited); err != nil {
		t.Errorf("the drain = %v", err)
	}
	if !bytes.Equal(got, dump) {
		t.Errorf("the follower got %d bytes, want the %d sent", len(got), len(dump))
	}
	if k := streamCount(w.node); k != 0 {
		t.Errorf("%d streams are left", k)
	}

	if err := w.node.DrainDatabaseStreams(dbSite, dbService)(context.Background()); err != nil {
		t.Errorf("a drain with nothing to wait for = %v", err)
	}
	_, err = dialDatabase(t, f, dbService, StreamReplication)
	wantUnavailable(t, err, dbreplica.ReasonStopped)
	w.node.OpenDatabaseStreams(dbSite, dbService)
	mustDial(t, f, StreamReplication)
}

func TestADrainGivesUpOnAStandstill(t *testing.T) {
	const bound = 100 * time.Millisecond // how often it is looked at follows from it
	// standsStill drains the stream, which nothing moves any more: the drain
	// gives it up when the time is up, and not before.
	standsStill := func(t *testing.T, w *testNode, clock *testClock) {
		t.Helper()
		scaled(w, func(s *databaseStreams) { s.standstill = bound })
		wait := w.node.DrainDatabaseStreams(dbSite, dbService)
		waited := make(chan error, 1)
		go func() { waited <- wait(context.Background()) }()
		select {
		case err := <-waited:
			t.Fatalf("the drain ended before the time was up: %v", err)
		case <-time.After(5 * lookEvery(bound)):
		}
		var err error
		waitUntil(t, "the drain gives up", func() bool {
			clock.advance(bound)
			select {
			case err = <-waited:
				return true
			default:
				return false
			}
		})
		if err == nil {
			t.Error("the drain says that every stream ended")
		}
		if k := streamCount(w.node); k != 0 {
			t.Errorf("%d streams are left", k)
		}
	}
	t.Run("a reader that stopped", func(t *testing.T) {
		w, f := linkPair(t, Options{})
		clock := stopClock(w)
		db := dumping(t, w, randomBytes(t, 32<<20)) // more than both kernels hold
		c := mustDial(t, f, StreamReplication)
		smallBuffer(t, c)
		io.WriteString(c, "x")
		io.CopyN(io.Discard, c, 1<<10)
		standsStill(t, w, clock)
		waitUntil(t, "the database's side to end", func() bool { return db.open.Load() == 0 })
	})
	t.Run("a follower that does nothing at the database's end", func(t *testing.T) {
		w, f := linkPair(t, Options{})
		clock := stopClock(w)
		db := newTestDatabase(t, func(c *net.TCPConn) { c.Read(make([]byte, 1)) })
		w.node.SetDatabaseSource(db.source)
		c := mustDial(t, f, StreamReplication)
		s := servedStream(t, w)
		io.WriteString(c, "x")
		waitUntil(t, "the database's end", s.passed.Load)
		standsStill(t, w, clock)
	})
	t.Run("the caller's time is up", func(t *testing.T) {
		w, f := linkPair(t, Options{})
		stopClock(w)
		db := newTestDatabase(t, echo)
		w.node.SetDatabaseSource(db.source)
		echoes(t, mustDial(t, f, StreamReplication), "a")
		wait := w.node.DrainDatabaseStreams(dbSite, dbService)
		ctx, cancel := context.WithCancel(context.Background())
		waited := make(chan error, 1)
		go func() { waited <- wait(ctx) }()
		cancel()
		if err := within(t, "the drain's end", waited); err == nil {
			t.Error("the drain says that every stream ended")
		}
		if k := streamCount(w.node); k != 0 {
			t.Errorf("%d streams are left", k)
		}
	})
}

// A replica that has everything is silent until its database ends the stream,
// however long that takes: the database is asked one thing after the other
// before. Its time runs from the end on.
func TestADrainDoesNotCutAStreamThatWaitsForItsDatabase(t *testing.T) {
	const bound = 100 * time.Millisecond
	for _, reads := range []bool{true, false} {
		w, f := linkPair(t, Options{})
		scaled(w, func(s *databaseStreams) { s.standstill = bound })
		clock := stopClock(w)
		ends, end := context.WithCancel(context.Background())
		db := newTestDatabase(t, func(c *net.TCPConn) { <-ends.Done() })
		t.Cleanup(end)
		w.node.SetDatabaseSource(db.source)
		c := mustDial(t, f, StreamReplication)
		s := servedStream(t, w)
		wait := w.node.DrainDatabaseStreams(dbSite, dbService)
		waited := make(chan error, 1)
		go func() { waited <- wait(context.Background()) }()
		for range 20 {
			clock.advance(bound)
			select {
			case err := <-waited:
				t.Fatalf("the drain ended before the database did: %v", err)
			case <-time.After(2 * lookEvery(bound)):
			}
			clock.lookedAt(t)
		}
		end()
		waitUntil(t, "the database's end to be passed on", s.passed.Load)
		if !reads {
			var err error
			waitUntil(t, "the drain gives up", func() bool {
				clock.advance(bound)
				select {
				case err = <-waited:
					return true
				default:
					return false
				}
			})
			if err == nil {
				t.Error("the drain says that a stream ended whose follower did nothing")
			}
			continue
		}
		if _, err := io.Copy(io.Discard, c); err != nil {
			t.Fatal(err)
		}
		closeWriteOf(t, c)
		c.Close()
		if err := within(t, "the drain's end", waited); err != nil {
			t.Errorf("the drain = %v", err)
		}
	}
}

// What the kernels hold is not what the follower read. Only a follower that
// read to the end, ended its side and then closed took everything; one that
// goes in any other way did not, however little was left.
func TestADrainKnowsWhatTheFollowerRead(t *testing.T) {
	const little = 100 << 10
	much := 1 << 20
	if runtime.GOOS != "linux" {
		much = little // what other kernels take while nobody reads
	}
	half := func(size int) func(*testing.T, net.Conn) {
		return func(t *testing.T, c net.Conn) {
			t.Helper()
			if _, err := io.CopyN(io.Discard, c, int64(size/2)); err != nil {
				t.Fatal(err)
			}
		}
	}
	all := func(t *testing.T, c net.Conn) {
		t.Helper()
		if _, err := io.Copy(io.Discard, c); err != nil {
			t.Fatal(err)
		}
	}
	steps := func(do ...func(*testing.T, net.Conn)) []func(*testing.T, net.Conn) { return do }
	shut := func(t *testing.T, c net.Conn) { c.Close() }
	for _, c := range []struct {
		name  string
		size  int
		do    []func(*testing.T, net.Conn)
		clean bool
	}{
		{"it read nothing", much, steps(shut), false},
		{"it read nothing of a little", little, steps(shut), false},
		{"it read half", much, steps(half(much), shut), false},
		{"it read all but the end", little, steps(half(2*little), shut), false},
		{"it had nothing more to say, and read nothing", much, steps(closeWriteOf, shut), false},
		{"it had nothing more to say, and read half", little, steps(closeWriteOf, half(little), shut), false},
		// Neither kernel holds anything any more: with its first read this
		// node's TLS took the rest, too.
		{"it read one byte of a few", 10, steps(func(t *testing.T, c net.Conn) {
			t.Helper()
			time.Sleep(50 * time.Millisecond) // for the end to arrive
			if _, err := c.Read(make([]byte, 1)); err != nil {
				t.Fatal(err)
			}
		}, closeWriteOf, shut), false},
		// Such a relay could not hand on what it read.
		{"it read all, and did not end its side", little, steps(all, shut), false},
		// Linux's end for a process that is gone, with bytes on their way.
		{"it ended its side, and its process is gone", much, steps(closeWriteOf, func(t *testing.T, c net.Conn) {
			tcpOf(c.(*databaseConn).Conn).CloseWrite()
		}), false},
		{"it read all, and then ended its side", much, steps(all, closeWriteOf, shut), true},
		{"it ended its side, and then read all", much, steps(closeWriteOf, all, shut), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			if runtime.GOOS != "linux" && strings.HasSuffix(c.name, "its process is gone") {
				t.Skip("what the kernel holds is known on Linux only")
			}
			w, f := linkPair(t, Options{})
			stopClock(w) // so that no standstill ends the stream
			dumping(t, w, randomBytes(t, c.size))
			conn := mustDial(t, f, StreamReplication)
			smallBuffer(t, conn)
			s := servedStream(t, w)
			io.WriteString(conn, "x")
			waitUntil(t, "the kernel to have all the database sent", s.passed.Load)
			wait := w.node.DrainDatabaseStreams(dbSite, dbService)
			waited := make(chan error, 1)
			go func() { waited <- wait(context.Background()) }()
			for _, do := range c.do {
				do(t, conn)
			}
			err := within(t, "the drain's end", waited)
			if (err == nil) != c.clean {
				t.Errorf("the drain = %v", err)
			}
		})
	}
}

// throughProxy puts a TCP proxy between f and w that passes ends on as Docker's
// own does: it takes the bytes, and what comes after a reset is an ordinary end.
func throughProxy(t *testing.T, w, f *testNode) {
	t.Helper()
	ln := listenLoopback(t)
	st, err := f.node.State()
	if err != nil {
		t.Fatal(err)
	}
	peer, _ := st.Node(w.node.Self().NodeID)
	var wg sync.WaitGroup
	pass := func(to, from *net.TCPConn) {
		defer wg.Done()
		io.Copy(to, from)
		to.CloseWrite()
		from.CloseRead()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			d, err := net.Dial("tcp", peer.Address)
			if err != nil {
				c.Close()
				continue
			}
			t.Cleanup(func() { c.Close(); d.Close() })
			wg.Add(2)
			go pass(d.(*net.TCPConn), c.(*net.TCPConn))
			go pass(c.(*net.TCPConn), d.(*net.TCPConn))
		}
	}()
	t.Cleanup(func() { ln.Close() })
	rewriteState(t, f.dir, func(s *State) {
		for i := range s.Nodes {
			if s.Nodes[i].ID == peer.ID {
				s.Nodes[i].Address = ln.Addr().String()
			}
		}
	})
	f.node.refreshCur()
}

// Behind a proxy the kernel holds nothing back and a reset arrives as an
// ordinary end. Only the word that TLS has for an end counts there.
func TestADrainBehindAProxy(t *testing.T) {
	const little, much = 100 << 10, 4 << 20
	read := func(t *testing.T, c net.Conn, size int) {
		t.Helper()
		if _, err := io.CopyN(io.Discard, c, int64(size)); err != nil {
			t.Fatal(err)
		}
	}
	readAll := func(t *testing.T, c net.Conn) {
		t.Helper()
		if _, err := io.Copy(io.Discard, c); err != nil {
			t.Fatal(err)
		}
		closeWriteOf(t, c)
		c.Close()
	}
	for _, c := range []struct {
		name  string
		size  int
		do    func(*testing.T, net.Conn)
		clean bool
	}{
		{"it read all", little, readAll, true},
		{"it read all of much", much, readAll, true},
		{"it read nothing", little, func(t *testing.T, c net.Conn) { c.Close() }, false},
		{"it read half", little, func(t *testing.T, c net.Conn) { read(t, c, little/2); c.Close() }, false},
		{"it read nothing, and its process was killed", little, func(t *testing.T, c net.Conn) {
			tcpOf(c.(*databaseConn).Conn).Close()
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			w, f := linkPair(t, Options{})
			stopClock(w) // so that no standstill ends the stream
			dumping(t, w, randomBytes(t, c.size))
			throughProxy(t, w, f)
			conn := mustDial(t, f, StreamReplication)
			s := servedStream(t, w)
			io.WriteString(conn, "x")
			if c.size == little {
				waitUntil(t, "the proxy to have all of it", func() bool { return s.passed.Load() && unsentBytes(s.raw) == 0 })
			}
			wait := w.node.DrainDatabaseStreams(dbSite, dbService)
			waited := make(chan error, 1)
			go func() { waited <- wait(context.Background()) }()
			c.do(t, conn)
			if err := within(t, "the drain's end", waited); (err == nil) != c.clean {
				t.Errorf("the drain = %v", err)
			}
		})
	}
}

// A stream that broke while it was drained did not end by itself: what the
// follower lacks is not known.
func TestADrainSaysThatAStreamBroke(t *testing.T) {
	t.Run("the follower left", func(t *testing.T) {
		w, f := linkPair(t, Options{})
		dumping(t, w, randomBytes(t, 32<<20))
		c := mustDial(t, f, StreamReplication)
		io.WriteString(c, "x")
		io.CopyN(io.Discard, c, 1<<10)
		wait := w.node.DrainDatabaseStreams(dbSite, dbService)
		c.Close()
		if err := wait(context.Background()); err == nil {
			t.Error("the drain says that every stream ended")
		}
	})
	t.Run("the database broke", func(t *testing.T) {
		w, f := linkPair(t, Options{})
		db := newTestDatabase(t, func(c *net.TCPConn) {
			c.Read(make([]byte, 1))
			c.SetLinger(0)
		})
		w.node.SetDatabaseSource(db.source)
		c := mustDial(t, f, StreamReplication)
		wait := w.node.DrainDatabaseStreams(dbSite, dbService)
		io.WriteString(c, "x")
		ended(t, c)
		closeWriteOf(t, c)
		c.Close()
		if err := wait(context.Background()); err == nil {
			t.Error("the drain says that every stream ended")
		}
	})
	// The kernel tells of a reset once. When the writer of the database's
	// connection heard of it, its reader sees an ordinary end.
	t.Run("the database broke, and only a write says so", func(t *testing.T) {
		w, f := linkPair(t, Options{})
		w.node.SetDatabaseSource(func(context.Context, string, string) (net.Conn, string, error) {
			here, there := net.Pipe()
			t.Cleanup(func() { there.Close() })
			return &resetOnWrite{Conn: here, reset: make(chan struct{})}, dbServer, nil
		})
		c := mustDial(t, f, StreamReplication)
		wait := w.node.DrainDatabaseStreams(dbSite, dbService)
		io.WriteString(c, "x")
		if b, err := io.ReadAll(c); err != nil || string(b) != "the rest" {
			t.Errorf("the follower got %q, %v", b, err)
		}
		closeWriteOf(t, c)
		c.Close()
		if err := wait(context.Background()); err == nil {
			t.Error("the drain says that every stream ended")
		}
	})
}

// Whoever stops the database may care for one follower more than for another.
func TestADrainNamesTheFollowersThatFailed(t *testing.T) {
	w, f := linkPair(t, Options{})
	g, h := joinNode(t, w, "node-g", "auto", Options{}), joinNode(t, w, "node-e", "auto", Options{})
	dumping(t, w, []byte("the last of it"))
	conns := []net.Conn{mustDial(t, f, StreamReplication), mustDial(t, g, StreamReplication),
		mustDial(t, g, StreamReplication), mustDial(t, h, StreamReplication)}
	wait := w.node.DrainDatabaseStreams(dbSite, dbService)
	io.WriteString(conns[0], "x")
	if b, err := io.ReadAll(conns[0]); err != nil || string(b) != "the last of it" {
		t.Fatalf("the first follower got %q, %v", b, err)
	}
	closeWriteOf(t, conns[0])
	for _, c := range conns {
		c.Close()
	}
	err := wait(context.Background())
	var nd *NotDrainedError
	if !errors.As(err, &nd) {
		t.Fatalf("the drain = %v, want a *NotDrainedError", err)
	}
	if len(nd.Nodes) != 2 || nd.Nodes[0].ID != h.node.Self().NodeID || nd.Nodes[1].ID != g.node.Self().NodeID {
		t.Errorf("the drain names %+v, want node-e and node-g, once each", nd.Nodes)
	}
	if !strings.HasSuffix(err.Error(), " to node-e, node-g") {
		t.Errorf("the error is %q", err)
	}
}

// resetOnWrite is a connection whose first write finds it reset; what had
// arrived is still read, and then the end.
type resetOnWrite struct {
	net.Conn
	reset chan struct{}
	read  bool
}

func (c *resetOnWrite) Write([]byte) (int, error) {
	close(c.reset)
	return 0, syscall.ECONNRESET
}

func (c *resetOnWrite) Read(p []byte) (int, error) {
	<-c.reset
	if c.read {
		return 0, io.EOF
	}
	c.read = true
	return copy(p, "the rest"), nil
}
