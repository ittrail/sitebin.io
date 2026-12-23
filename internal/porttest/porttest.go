// Package porttest gives a test a loopback port of its own.
//
// A port found by listening on 127.0.0.1:0 and closing again belongs to
// nobody: go test runs the tests of several packages at once, and the next
// listener of any of them may get it. A test that expects nobody to answer
// there, or wants to listen there later, then fails now and then.
package porttest

import (
	"net"
	"runtime"
	"sync"
	"testing"
)

// Port is a loopback port held by a socket that is bound and does not
// listen: a dial of it is refused, and the system gives it neither to a
// listener on port 0 nor to an outgoing connection.
type Port struct {
	addr string
	free func()
}

// Hold takes a free loopback port and keeps it until the test ends.
func Hold(t testing.TB) *Port {
	t.Helper()
	addr, free, err := bind("127.0.0.1:0")
	if err != nil {
		t.Fatalf("no loopback port: %v", err)
	}
	p := &Port{addr: addr, free: sync.OnceFunc(free)}
	t.Cleanup(p.free)
	return p
}

// Addr is the port's address, 127.0.0.1:port.
func (p *Port) Addr() string { return p.addr }

// Release lets the code under test listen on the port. Call it right before
// that code runs. On Linux the port stays held: a listener that names it
// gets it beside the held socket, and nobody else does. Elsewhere it is free
// from here on.
func (p *Port) Release() {
	if runtime.GOOS != "linux" {
		p.free()
	}
}

// Listen listens on the port until the test ends.
func (p *Port) Listen(t testing.TB) net.Listener {
	t.Helper()
	p.Release()
	ln, err := net.Listen("tcp", p.addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln
}
