// Package netguard keeps a request whose target somebody else chose, such as
// a form's webhook, on the public internet: never to this machine, its
// private networks, the other containers or a cloud's metadata service.
//
// The check runs in the dialer, on the resolved address of every single
// connection. A check of the name before the request would leave a window in
// which its DNS answer changes.
package netguard

import (
	"errors"
	"net"
	"net/netip"
	"slices"
	"syscall"
	"time"
)

// ErrBlocked refuses a connection to an address outside the public internet.
var ErrBlocked = errors.New("the address is not on the public internet")

// blocked4 is what the IANA special-purpose registry lists for IPv4 as not
// globally reachable, with multicast, the reserved block and the retired
// 6to4 relay.
var blocked4 = prefixes(
	"0.0.0.0/8",       // this network
	"10.0.0.0/8",      // private
	"100.64.0.0/10",   // shared (carrier NAT)
	"127.0.0.0/8",     // loopback
	"169.254.0.0/16",  // link-local, cloud metadata
	"172.16.0.0/12",   // private, Docker's networks
	"192.0.0.0/24",    // protocol assignments
	"192.0.2.0/24",    // documentation
	"192.88.99.0/24",  // 6to4 relay
	"192.168.0.0/16",  // private
	"198.18.0.0/15",   // benchmarking
	"198.51.100.0/24", // documentation
	"203.0.113.0/24",  // documentation
	"224.0.0.0/4",     // multicast
	"240.0.0.0/4",     // reserved, broadcast
)

// global6 is the only IPv6 block handed out as global unicast. Everything
// else is refused without being named: loopback, link-local, unique local,
// multicast, IPv4-compatible, and NAT64 (64:ff9b::/96, 64:ff9b:1::/48), which
// would reach any IPv4 address through the translator.
var global6 = netip.MustParsePrefix("2000::/3")

// blocked6 is what global6 still holds that is not a public server.
var blocked6 = prefixes(
	"2001::/23",     // protocol assignments: Teredo, benchmarking, ORCHID
	"2001:db8::/32", // documentation
	"2002::/16",     // 6to4: carries an IPv4 address
	"3fff::/20",     // documentation
)

func prefixes(list ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(list))
	for i, s := range list {
		out[i] = netip.MustParsePrefix(s)
	}
	return out
}

// Guard decides which addresses a request may connect to.
type Guard struct{ extra []netip.Prefix }

// New returns a guard that also refuses extra: ranges that look public and
// are not, on the network this instance runs in.
func New(extra []netip.Prefix) *Guard {
	g := &Guard{}
	for _, p := range extra {
		g.extra = append(g.extra, unmapPrefix(p))
	}
	return g
}

// unmapPrefix turns a range written in IPv4-mapped form into the IPv4 range:
// Allows compares unmapped addresses.
func unmapPrefix(p netip.Prefix) netip.Prefix {
	if p.Addr().Is4In6() && p.Bits() >= 96 {
		return netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96).Masked()
	}
	return p.Masked()
}

// Allows reports whether a is a public address nobody excluded.
func (g *Guard) Allows(a netip.Addr) bool {
	// An IPv4-mapped address reaches the IPv4 one, so it is judged as that.
	a = a.Unmap().WithZone("")
	in := func(p netip.Prefix) bool { return p.Contains(a) }
	switch {
	case !a.IsValid(), slices.ContainsFunc(g.extra, in):
		return false
	case a.Is4():
		return !slices.ContainsFunc(blocked4, in)
	}
	return global6.Contains(a) && !slices.ContainsFunc(blocked6, in)
}

// Control is a net.Dialer's Control: it runs after the name was resolved,
// for each address tried, before the connection is opened.
func (g *Guard) Control(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil || !g.Allows(ap.Addr()) {
		return ErrBlocked
	}
	return nil
}

// Dialer is a dialer that reaches only what g allows.
func (g *Guard) Dialer(timeout time.Duration) *net.Dialer {
	return &net.Dialer{Timeout: timeout, Control: g.Control}
}
