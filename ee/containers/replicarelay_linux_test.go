//go:build ee && linux

package containers

import (
	"io"
	"net"
	"testing"
	"time"
)

// The end of a connection says that the other side sent all it had, and not
// that it took what was sent to it.
func TestWhatTheReplicaDidNotTakeIsNotDelivered(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	pair := func() (relayEnd, replica *net.TCPConn) {
		t.Helper()
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		s, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s.(*net.TCPConn), c.(*net.TCPConn)
	}
	atEnd := func(c *net.TCPConn) {
		t.Helper()
		if n, err := c.Read(make([]byte, 1)); n != 0 || err != io.EOF {
			t.Fatalf("read %d bytes and %v, want the end", n, err)
		}
	}

	c, replica := pair()
	c.Write([]byte("last words"))
	c.CloseWrite()
	if b, err := io.ReadAll(replica); err != nil || string(b) != "last words" {
		t.Fatalf("%q, %v", b, err)
	}
	replica.Close()
	atEnd(c)
	if !(&relayed{client: c}).delivered() {
		t.Error("a replica that read all of it")
	}

	// It closed first, and what came then met nobody.
	c, replica = pair()
	replica.Close()
	atEnd(c)
	if _, err := c.Write([]byte("last words")); err != nil {
		t.Fatalf("the kernel did not take it: %v", err)
	}
	c.CloseWrite()
	if (&relayed{client: c}).delivered() {
		t.Error("a replica that was gone before the last words")
	}

	// It ended its side and has no room for what is under way.
	c, replica = pair()
	replica.CloseWrite()
	atEnd(c)
	unsent := 0
	for try := 0; unsent == 0; try++ {
		if try == 500 {
			t.Fatal("nothing is ever unsent")
		}
		c.SetWriteDeadline(time.Now().Add(20 * time.Millisecond))
		c.Write(make([]byte, 1<<20))
		var err error
		if unsent, err = unsentTo(c); err != nil {
			t.Fatal(err)
		}
	}
	c.CloseWrite()
	delivered := make(chan bool)
	go func() { delivered <- (&relayed{client: c}).delivered() }()
	if _, err := io.Copy(io.Discard, replica); err != nil {
		t.Fatal(err)
	}
	if !<-delivered {
		t.Error("a replica that took it at last")
	}

	c, _ = pair()
	c.Close()
	if (&relayed{client: c}).delivered() {
		t.Error("a connection that was cut here")
	}
}

// That the replica ended its side is not enough either: its kernel may still
// have no room for what the database said last.
func TestTheWriterHearsOfNoEndBeforeTheReplicaTookAll(t *testing.T) {
	replica, db, up := newTCPRig(t).open(t)
	// More than a socket that nobody reads takes, and less than the relay's
	// own can hold.
	if _, err := db.Write(make([]byte, 256<<10)); err != nil {
		t.Fatal(err)
	}
	db.CloseWrite()
	for i := 0; !up.readAll.Load(); i++ {
		if i == 60_000 {
			t.Fatal("the relay does not get to the end of what the database said")
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond) // until the relay waits for the replica's end, which would otherwise be a break
	replica.CloseWrite()
	for range 100 {
		if up.saidEnd.Load() {
			t.Fatal("the writer is told that the replica has all of it")
		}
		time.Sleep(time.Millisecond)
	}
	replica.Close()
	if gone(t, up); up.clean.Load() {
		t.Error("the writer's connection ends in order")
	}
}
