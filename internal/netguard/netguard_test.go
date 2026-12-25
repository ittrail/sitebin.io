package netguard

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"
)

func TestAllowsOnlyPublicAddresses(t *testing.T) {
	g := New(nil)
	for _, tc := range []struct {
		addr string
		want bool
	}{
		// Special-purpose ranges that are globally reachable, so nobody's
		// real server is named here.
		{"192.31.196.1", true},
		{"192.52.193.1", true},
		{"2620:4f:8000::1", true},

		{"0.0.0.0", false},
		{"0.1.2.3", false},
		{"10.0.0.1", false},
		{"100.64.0.1", false},
		{"100.127.255.254", false},
		{"127.0.0.1", false},
		{"127.8.9.10", false},
		{"169.254.169.254", false}, // cloud metadata
		{"172.16.0.1", false},
		{"172.31.255.255", false},
		{"192.0.0.8", false},
		{"192.0.2.1", false},
		{"192.88.99.1", false},
		{"192.168.1.1", false},
		{"198.18.0.1", false},
		{"198.19.255.255", false},
		{"198.51.100.1", false},
		{"203.0.113.1", false},
		{"224.0.0.1", false},
		{"239.255.255.255", false},
		{"240.0.0.1", false},
		{"255.255.255.255", false},

		{"::", false},
		{"::1", false},
		{"fe80::1", false},
		{"fe80::1%eth0", false},
		{"fc00::1", false},
		{"fd12:3456::1", false},
		{"ff02::1", false},
		{"fec0::1", false},
		{"100::1", false},
		{"2001::1", false},     // Teredo
		{"2001:2::1", false},   // benchmarking
		{"2001:20::1", false},  // ORCHIDv2
		{"2001:db8::1", false}, // documentation
		{"3fff::1", false},     // documentation
		{"5f00::1", false},     // segment routing

		// An IPv4 address in IPv6 clothes.
		{"::ffff:127.0.0.1", false},
		{"::ffff:10.0.0.1", false},
		{"::ffff:192.31.196.1", true}, // the socket reaches the IPv4 address
		{"::127.0.0.1", false},        // IPv4-compatible
		{"64:ff9b::7f00:1", false},    // NAT64
		{"64:ff9b::a00:1", false},
		{"64:ff9b::c01f:c401", false}, // NAT64 is refused whatever it holds
		{"64:ff9b:1::a00:1", false},
		{"2002:7f00:1::1", false}, // 6to4
		{"2002:a00:1::1", false},
	} {
		if got := g.Allows(netip.MustParseAddr(tc.addr)); got != tc.want {
			t.Errorf("Allows(%s) = %v, want %v", tc.addr, got, tc.want)
		}
	}
	if g.Allows(netip.Addr{}) {
		t.Error("the zero address is allowed")
	}
}

func TestExtraRangesAreBlocked(t *testing.T) {
	g := New([]netip.Prefix{netip.MustParsePrefix("192.31.196.0/24"), netip.MustParsePrefix("2620:4f:8000:1::/64")})
	for addr, want := range map[string]bool{
		"192.31.196.9":        false,
		"::ffff:192.31.196.9": false,
		"192.52.193.1":        true,
		"2620:4f:8000:1::5":   false,
		"2620:4f:8000:2::5":   true,
	} {
		if got := g.Allows(netip.MustParseAddr(addr)); got != want {
			t.Errorf("Allows(%s) = %v, want %v", addr, got, want)
		}
	}
	// A range written in its IPv4-mapped form means the IPv4 range.
	g = New([]netip.Prefix{netip.MustParsePrefix("::ffff:192.31.196.0/120")})
	if g.Allows(netip.MustParseAddr("192.31.196.9")) {
		t.Error("an IPv4-mapped range does not cover its IPv4 addresses")
	}
}

func TestControlChecksTheAddressBeingDialled(t *testing.T) {
	g := New(nil)
	for addr, blocked := range map[string]bool{
		"192.31.196.1:443":      false,
		"[2620:4f:8000::1]:443": false,
		"127.0.0.1:443":         true,
		"[::1]:443":             true,
		"[::ffff:10.0.0.1]:443": true,
		"[fe80::1%eth0]:443":    true,
		"example.com:443":       true, // never a name here; refuse what cannot be read
		"":                      true,
	} {
		err := g.Control("tcp", addr, nil)
		if errors.Is(err, ErrBlocked) != blocked {
			t.Errorf("Control(%q) = %v, want blocked=%v", addr, err, blocked)
		}
	}
}

// The check sits in the dialer: a name that resolves to a private address,
// however it does, opens no connection.
func TestDialerRefusesALocalListener(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	accepted := make(chan struct{}, 1)
	go func() {
		if c, err := l.Accept(); err == nil {
			c.Close()
			accepted <- struct{}{}
		}
	}()
	_, port, _ := net.SplitHostPort(l.Addr().String())
	d := New(nil).Dialer(2 * time.Second)
	for _, host := range []string{"127.0.0.1", "localhost", "::ffff:127.0.0.1"} {
		c, err := d.DialContext(context.Background(), "tcp", net.JoinHostPort(host, port))
		if err == nil {
			c.Close()
			t.Fatalf("dialled %s", host)
		}
		if !errors.Is(err, ErrBlocked) {
			t.Errorf("dial %s: %v, want ErrBlocked", host, err)
		}
	}
	select {
	case <-accepted:
		t.Error("a connection was opened")
	case <-time.After(50 * time.Millisecond):
	}
}
