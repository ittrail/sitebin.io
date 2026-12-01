package caddygen

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// update rewrites testdata/<row>.caddyfile from the generator:
//
//	go test ./internal/caddygen -run TestGoldens -update
//
// Narrow -run to the rows meant to change (TestGoldens/<row>): a golden that
// changes by accident is the bug this test exists to catch.
var update = flag.Bool("update", false, "rewrite the golden Caddyfiles in testdata/")

// goldenRow is one configuration whose whole Caddyfile is pinned in
// testdata/<name>.caddyfile.
type goldenRow struct {
	name  string
	env   map[string]string
	extra Extra
}

// goldenRows are the configurations a Caddyfile is generated for. The first
// six are the ones that existed before cluster mode: their files must never
// change while SITEBIN_PROXY_FROM and SITEBIN_HTTP3 are unset.
//
// The rows after them carry no DNS module, only a TLS snippet with an issuer
// (internal, or acme in "cluster-acme") or HTTP-only, so Caddy's own adapter
// checks them: proxyfrom, http3off, cluster-httponly, cluster-tlssnippet,
// cluster-proxyfrom-http3off and cluster-acme. "cluster-acme" catches two
// automation policies for one name, which Caddy refuses only for an ACME
// issuer; "cluster" keeps the DNS provider a hosted install uses. The old
// "tlssnippet" row pins today's pass-through of a raw snippet, not its
// validity.
var goldenRows = []goldenRow{
	{name: "https", env: map[string]string{
		"SITEBIN_BASE_DOMAIN":  "sitebin.example",
		"SITEBIN_DNS_PROVIDER": "cloudflare",
		"SITEBIN_DNS_TOKEN":    "dns-token",
		"SITEBIN_ACME_EMAIL":   "ops@sitebin.example",
	}},
	{name: "httponly", env: map[string]string{
		"SITEBIN_BASE_DOMAIN": "sitebin.example",
		"SITEBIN_HTTP_ONLY":   "true",
	}},
	{name: "path", env: map[string]string{
		"SITEBIN_BASE_DOMAIN": "sitebin.example",
		"SITEBIN_VIEW_ACCESS": "path",
	}},
	{name: "both", env: map[string]string{
		"SITEBIN_BASE_DOMAIN":  "sitebin.example",
		"SITEBIN_VIEW_ACCESS":  "both",
		"SITEBIN_DNS_PROVIDER": "cloudflare",
		"SITEBIN_DNS_TOKEN":    "dns-token",
	}},
	{name: "viewdomain", env: map[string]string{
		"SITEBIN_BASE_DOMAIN":  "sitebin.example",
		"SITEBIN_VIEW_DOMAIN":  "sites.example",
		"SITEBIN_DNS_PROVIDER": "cloudflare",
		"SITEBIN_DNS_TOKEN":    "dns-token",
	}},
	{name: "tlssnippet", env: map[string]string{
		"SITEBIN_BASE_DOMAIN": "sitebin.example",
		"SITEBIN_TLS_SNIPPET": "internal",
	}},

	{name: "proxyfrom", env: map[string]string{
		"SITEBIN_BASE_DOMAIN": "sitebin.example",
		"SITEBIN_TLS_SNIPPET": "issuer internal",
		"SITEBIN_PROXY_FROM":  "10.0.0.0/8, 2001:db8::/32",
	}},
	{name: "http3off", env: map[string]string{
		"SITEBIN_BASE_DOMAIN": "sitebin.example",
		"SITEBIN_TLS_SNIPPET": "issuer internal",
		"SITEBIN_HTTP3":       "off",
	}},
	{name: "cluster", extra: Extra{Cluster: true}, env: map[string]string{
		"SITEBIN_BASE_DOMAIN":  "sitebin.example",
		"SITEBIN_VIEW_ACCESS":  "both",
		"SITEBIN_DNS_PROVIDER": "cloudflare",
		"SITEBIN_DNS_TOKEN":    "dns-token",
	}},
	{name: "cluster-httponly", extra: Extra{Cluster: true}, env: map[string]string{
		"SITEBIN_BASE_DOMAIN": "sitebin.example",
		"SITEBIN_HTTP_ONLY":   "true",
		"SITEBIN_VIEW_ACCESS": "both",
	}},
	{name: "cluster-tlssnippet", extra: Extra{Cluster: true}, env: map[string]string{
		"SITEBIN_BASE_DOMAIN": "sitebin.example",
		"SITEBIN_VIEW_ACCESS": "both",
		"SITEBIN_TLS_SNIPPET": "issuer internal",
	}},
	{name: "cluster-proxyfrom-http3off", extra: Extra{Cluster: true}, env: map[string]string{
		"SITEBIN_BASE_DOMAIN": "sitebin.example",
		"SITEBIN_VIEW_DOMAIN": "sites.example",
		"SITEBIN_TLS_SNIPPET": "issuer internal",
		"SITEBIN_PROXY_FROM":  "10.0.0.0/8",
		"SITEBIN_HTTP3":       "off",
	}},
	{name: "cluster-acme", extra: Extra{Cluster: true}, env: map[string]string{
		"SITEBIN_BASE_DOMAIN": "sitebin.example",
		"SITEBIN_VIEW_ACCESS": "both",
		"SITEBIN_TLS_SNIPPET": "issuer acme",
	}},
}

// generated is the Caddyfile of one golden row, from the generator.
func generated(t *testing.T, row goldenRow) string {
	t.Helper()
	return GenerateWith(mustLoad(t, row.env), row.extra)
}

// goldenNamed is the golden row called name.
func goldenNamed(t *testing.T, name string) goldenRow {
	t.Helper()
	for _, row := range goldenRows {
		if row.name == name {
			return row
		}
	}
	t.Fatalf("no golden row %q", name)
	return goldenRow{}
}

func TestGoldens(t *testing.T) {
	for _, row := range goldenRows {
		t.Run(row.name, func(t *testing.T) {
			got := generated(t, row)
			path := filepath.Join("testdata", row.name+".caddyfile")
			if *update {
				if err := os.MkdirAll("testdata", 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("%v (generate it with -run TestGoldens/%s -update)", err, row.name)
			}
			if got != string(want) {
				t.Errorf("%s differs from the generated Caddyfile: %s", path, firstDiff(string(want), got))
			}
		})
	}
}

// firstDiff names the first line where want and got part.
func firstDiff(want, got string) string {
	w, g := strings.Split(want, "\n"), strings.Split(got, "\n")
	line := func(l []string, i int) string {
		if i < len(l) {
			return fmt.Sprintf("%q", l[i])
		}
		return "(none)"
	}
	for i := 0; i < len(w) || i < len(g); i++ {
		if i >= len(w) || i >= len(g) || w[i] != g[i] {
			return fmt.Sprintf("line %d:\n  golden:    %s\n  generated: %s", i+1, line(w, i), line(g, i))
		}
	}
	return "no line differs"
}

// Every header a generated Caddyfile removes from a request is one of
// strippedBeforeGate, which StrippedBeforeGate hands a cluster's forward, or
// one of the conditional and range headers the 404 page drops
// (notFoundDropped). A new strip joins one of the two lists, so a follower's
// forward never passes the writer a header this Caddy would have removed.
func TestStrippedHeadersAreClassified(t *testing.T) {
	known := map[string]bool{}
	for _, h := range slices.Concat(strippedBeforeGate, notFoundDropped) {
		known[h] = true
	}
	for _, row := range goldenRows {
		for _, line := range strings.Split(generated(t, row), "\n") {
			h, ok := strings.CutPrefix(strings.TrimSpace(line), "request_header -")
			if ok && !known[h] {
				t.Errorf("%s: the Caddyfile strips %s, which is in neither strippedBeforeGate nor notFoundDropped", row.name, h)
			}
		}
	}
	got := StrippedBeforeGate()
	if !slices.Equal(got, strippedBeforeGate) {
		t.Fatalf("StrippedBeforeGate() = %v, want %v", got, strippedBeforeGate)
	}
	got[0] = "X-Changed"
	if strippedBeforeGate[0] == "X-Changed" {
		t.Error("StrippedBeforeGate hands out the generator's own list")
	}
}
