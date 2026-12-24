package auth

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// ClientIP is the address a request comes from; a limit per client counts its
// ClientNet. Behind Caddy every request
// carries X-Forwarded-For, and the LAST entry is the one Caddy itself
// appended — the only one a client cannot choose. Without the header it is
// the connection's own peer.
func ClientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		parts := strings.Split(xff, ",")
		return strings.TrimSpace(parts[len(parts)-1])
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// ClientNet is what a client address counts as in every limit per client: an
// IPv4 address itself, an IPv6 address its /64 (one subscriber's usual
// allocation, so rotating addresses within it buys nothing). Anything that
// does not parse is its own key.
func ClientNet(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	if addr = addr.Unmap(); addr.Is4() {
		return addr.String()
	}
	p, err := addr.Prefix(64)
	if err != nil {
		return ip
	}
	return p.String()
}
