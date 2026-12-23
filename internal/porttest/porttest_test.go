package porttest

import (
	"net"
	"testing"
	"time"
)

// A held port refuses a dial, and nobody else can have it.
func TestHeldPortIsTakenAndSilent(t *testing.T) {
	p := Hold(t)
	if c, err := net.DialTimeout("tcp", p.Addr(), 10*time.Second); err == nil {
		c.Close()
		t.Errorf("somebody answers at %s", p.Addr())
	}
	if _, free, err := bind(p.Addr()); err == nil {
		free()
		t.Errorf("%s is free while it is held", p.Addr())
	}
}

// The test listens on the port it held.
func TestListenOnTheHeldPort(t *testing.T) {
	p := Hold(t)
	ln := p.Listen(t)
	if ln.Addr().String() != p.Addr() {
		t.Fatalf("listens at %s, want %s", ln.Addr(), p.Addr())
	}
	c, err := net.DialTimeout("tcp", p.Addr(), 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
}

// After Release, code that is given only the address listens there, and
// again after it stopped.
func TestReleasedPortTakesAListener(t *testing.T) {
	p := Hold(t)
	p.Release()
	for range 2 {
		ln, err := net.Listen("tcp", p.Addr())
		if err != nil {
			t.Fatal(err)
		}
		ln.Close()
	}
}
