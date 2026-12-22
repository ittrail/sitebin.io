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
// six are the ones that existed before cluster mode: nothing cluster mode,
// SITEBIN_PROXY_FROM or SITEBIN_HTTP3 adds may show in their files.
//
// The rows after them carry no DNS module, only a TLS snippet with an issuer
// (internal, or acme in "cluster-acme") or HTTP-only, so Caddy's own adapter
// checks them: proxyfrom, http3off, cluster-httponly, cluster-tlssnippet,
// cluster-proxyfrom-http3off and cluster-acme. "cluster-acme" catches two
// automation policies for one name, which Caddy refuses only for an ACME
// issuer; "cluster" keeps the DNS provider a hosted install uses. The old
// "tlssnippet" row pins today's pass-through of a raw snippet, not its
// validity. "acme-ca" is a single instance with a private ACME CA, path
// views only, so it needs no DNS module either; its root line is pinned
// against the same file (TestACMECARootFollowsTheCA).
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
	{name: "acme-ca", env: map[string]string{
		"SITEBIN_BASE_DOMAIN": "sitebin.example",
		"SITEBIN_VIEW_ACCESS": "path",
		"SITEBIN_ACME_EMAIL":  "ops@sitebin.example",
		"SITEBIN_ACME_CA":     "https://ca.example.test/acme/directory",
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

// A private ACME CA's root goes into the global options right after the CA,
// and changes nothing else: the acme-ca golden with that one line added. The
// root must be an absolute path to a readable file, testdata/acme-root.pem
// here, which differs between checkouts, so the golden itself is the
// configuration without it.
func TestACMECARootFollowsTheCA(t *testing.T) {
	row := goldenNamed(t, "acme-ca")
	want, err := os.ReadFile(filepath.Join("testdata", row.name+".caddyfile"))
	if err != nil {
		t.Fatal(err)
	}
	abs, err := filepath.Abs(filepath.Join("testdata", "acme-root.pem"))
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.ToSlash(abs) // the variable refuses a backslash
	if strings.ContainsAny(root, " \t{}\\") {
		t.Skipf("the checkout's path %q holds what SITEBIN_ACME_CA_ROOT refuses", root)
	}
	env := map[string]string{"SITEBIN_ACME_CA_ROOT": root}
	for k, v := range row.env {
		env[k] = v
	}
	ca := "\tacme_ca " + row.env["SITEBIN_ACME_CA"] + "\n"
	if !strings.Contains(string(want), "\temail ops@sitebin.example\n"+ca) {
		t.Fatalf("the acme-ca golden has no acme_ca line right after its email:\n%s", want)
	}
	expected := strings.Replace(string(want), ca, ca+"\tacme_ca_root "+root+"\n", 1)
	if got := GenerateWith(mustLoad(t, env), row.extra); got != expected {
		t.Errorf("with a root, the Caddyfile is not the golden with the root line added: %s", firstDiff(expected, got))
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
