package caddygen

import (
	"slices"
	"strings"
	"testing"
)

// stripsBefore are the headers the request_header lines right above lines[i]
// remove, in order.
func stripsBefore(lines []string, i int) []string {
	var out []string
	for j := i - 1; j >= 0; j-- {
		h, ok := strings.CutPrefix(strings.TrimSpace(lines[j]), "request_header -")
		if !ok {
			break
		}
		out = append(out, h)
	}
	slices.Reverse(out)
	return out
}

// Every way a visitor's request reaches Sitebin removes the same headers
// first, right before the hop: the gate of a view subdomain, of a custom
// domain and of a path view, and each direct proxy to the backend (a site's
// /_sitebin/ routes, the app's own domain, the view domain's apex), public
// and on the intake. The routes once had lists of their own, and the path
// view's lacked most of the headers. What runs after a gate is told apart by
// its matcher or is the 404 page: there the headers are authz's answer.
func TestEveryRouteStripsTheSameHeaders(t *testing.T) {
	for _, row := range goldenRows {
		lines := strings.Split(generated(t, row), "\n")
		gates, direct := 0, 0
		afterGate := false // inside handle_errors, which runs after the gate
		for i, l := range lines {
			switch tl := strings.TrimSpace(l); {
			case l == "\thandle_errors 404 {":
				afterGate = true
			case l == "\t}":
				afterGate = false
			case tl == "forward_auth 127.0.0.1:9000 {":
				gates++
				if got := stripsBefore(lines, i); !slices.Equal(got, strippedBeforeGate) {
					t.Errorf("%s: line %d: the gate is asked after removing %v, want %v", row.name, i+1, got, strippedBeforeGate)
				}
			case tl == "reverse_proxy 127.0.0.1:8080" && !afterGate:
				direct++
				if got := stripsBefore(lines, i); !slices.Equal(got, strippedBeforeGate) {
					t.Errorf("%s: line %d: the backend is asked after removing %v, want %v", row.name, i+1, got, strippedBeforeGate)
				}
			}
		}
		// The custom-domain catch-all's and, in a cluster, the intake's.
		wantGates, wantDirect := 1, 2
		if row.env["SITEBIN_VIEW_ACCESS"] != "path" {
			wantGates, wantDirect = wantGates+1, wantDirect+1 // the view wildcard
		}
		if row.env["SITEBIN_VIEW_ACCESS"] != "" {
			wantGates++ // the path views
		}
		if row.env["SITEBIN_VIEW_DOMAIN"] != "" {
			wantDirect++ // its apex
		}
		if row.extra.Cluster {
			wantGates, wantDirect = 2*wantGates, 2*wantDirect
		}
		if gates != wantGates || direct != wantDirect {
			t.Errorf("%s: %d gates and %d direct proxies to the backend, want %d and %d", row.name, gates, direct, wantGates, wantDirect)
		}
	}
}
