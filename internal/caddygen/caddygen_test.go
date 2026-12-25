package caddygen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode"

	"github.com/ittrail/sitebin.io/internal/config"
	"github.com/ittrail/sitebin.io/internal/store"
)

func TestSPAMarkerNameMatchesStore(t *testing.T) {
	if spaMarkerName != store.SPAMarker {
		t.Fatalf("caddygen spaMarkerName %q != store.SPAMarker %q", spaMarkerName, store.SPAMarker)
	}
}

func TestComposeFileMatchesStore(t *testing.T) {
	if composeFile != store.ComposeFile {
		t.Fatalf("caddygen composeFile %q != store.ComposeFile %q", composeFile, store.ComposeFile)
	}
}

func mustLoad(t *testing.T, env map[string]string) config.Config {
	t.Helper()
	cfg, err := config.Load(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestGenerateHTTPS(t *testing.T) {
	cfg := mustLoad(t, map[string]string{
		"SITEBIN_BASE_DOMAIN":  "sitebin.example.com",
		"SITEBIN_DNS_PROVIDER": "cloudflare",
		"SITEBIN_DNS_TOKEN":    "secret-token",
		"SITEBIN_ACME_EMAIL":   "ops@example.com",
	})
	out := Generate(cfg)

	for _, want := range []string{
		"email ops@example.com",
		"storage file_system /data/caddy",
		"ask http://127.0.0.1:9000/internal/tls-check",
		"sitebin.example.com {",
		"*.sitebin.example.com {",
		"dns cloudflare {env.SITEBIN_DNS_TOKEN}",
		"root * /data/sites/{http.request.header.X-Sitebin-Site}/files",
		"forward_auth 127.0.0.1:9000",
		"uri /internal/authz",
		"header_up X-Forwarded-Host {host}",
		"@spa file /.sitebin-spa",
		"try_files {path} /index.html",
		"hide .sitebin-spa",
		"reverse_proxy 127.0.0.1:8080",
		"path /_sitebin/*",
		"on_demand",
		"https:// {",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in generated Caddyfile:\n%s", want, out)
		}
	}
	if strings.Contains(out, "secret-token") {
		t.Error("DNS token written verbatim into Caddyfile (must use env placeholder)")
	}
	if strings.Contains(out, "auto_https") {
		t.Error("auto_https must stay on in HTTPS mode")
	}
}

func TestGenerateHTTPOnly(t *testing.T) {
	cfg := mustLoad(t, map[string]string{
		"SITEBIN_BASE_DOMAIN": "sitebin.localtest.me",
		"SITEBIN_HTTP_ONLY":   "true",
		"SITEBIN_DATA_DIR":    "/data",
	})
	out := Generate(cfg)
	for _, want := range []string{
		"auto_https off",
		"http://sitebin.localtest.me {",
		"http://*.sitebin.localtest.me {",
		"http://:80 {", // custom-domain catch-all
		authzFolder,
		"forward_auth 127.0.0.1:9000",
		"reverse_proxy 127.0.0.1:8080",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in generated Caddyfile:\n%s", want, out)
		}
	}
	if strings.Contains(out, "tls ") || strings.Contains(out, "on_demand_tls") {
		t.Errorf("HTTP-only config must not configure TLS:\n%s", out)
	}
}

func TestGeneratePathMode(t *testing.T) {
	cfg := mustLoad(t, map[string]string{
		"SITEBIN_BASE_DOMAIN": "sitebin.example",
		"SITEBIN_HTTP_ONLY":   "true",
		"SITEBIN_VIEW_ACCESS": "path",
	})
	out := Generate(cfg)
	for _, want := range []string{
		"@view path_regexp view ^/v/([a-z2-7]{26})/.*$",
		"redir @viewbare /v/{re.vb.1}/ 308",
		"header_up X-Sitebin-View {re.view.1}",
		"uri strip_prefix /v/{re.view.1}",
		"root * /data/sites/{re.view.1}/files",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("path mode missing %q:\n%s", want, out)
		}
	}
	// path-only: no wildcard subdomain block
	if strings.Contains(out, "*.sitebin.example") {
		t.Errorf("path-only mode should not emit a wildcard block:\n%s", out)
	}
}

func TestGenerateBothMode(t *testing.T) {
	cfg := mustLoad(t, map[string]string{
		"SITEBIN_BASE_DOMAIN":  "sitebin.example",
		"SITEBIN_DNS_PROVIDER": "cloudflare",
		"SITEBIN_DNS_TOKEN":    "tok",
		"SITEBIN_VIEW_ACCESS":  "both",
	})
	out := Generate(cfg)
	if !strings.Contains(out, "*.sitebin.example {") {
		t.Errorf("both mode should keep the wildcard block:\n%s", out)
	}
	if !strings.Contains(out, "@view path_regexp view ^/v/") {
		t.Errorf("both mode should add path routes:\n%s", out)
	}
}

func TestGenerateSubdomainOnlyHasNoPathRoutes(t *testing.T) {
	cfg := mustLoad(t, map[string]string{
		"SITEBIN_BASE_DOMAIN": "sitebin.example",
		"SITEBIN_HTTP_ONLY":   "true",
	})
	out := Generate(cfg)
	if strings.Contains(out, "/v/") {
		t.Errorf("subdomain-only mode should not emit /v/ routes:\n%s", out)
	}
}

func TestGenerateTLSSnippet(t *testing.T) {
	cfg := mustLoad(t, map[string]string{
		"SITEBIN_BASE_DOMAIN": "sitebin.example",
		"SITEBIN_TLS_SNIPPET": "dns netcup {\n  customer_number 123\n}",
	})
	out := Generate(cfg)
	if !strings.Contains(out, "customer_number 123") {
		t.Errorf("TLS snippet not injected:\n%s", out)
	}
	if strings.Contains(out, "dns cloudflare") {
		t.Error("provider block should be replaced by snippet")
	}
}

// TestBaselineHeadersOnEveryContentOrigin: the baseline is hygiene that must
// reach every site in both editions, so it belongs on each content origin --
// the wildcard subdomain, the custom-domain listener, and path views.
func TestBaselineHeadersOnEveryContentOrigin(t *testing.T) {
	out := Generate(config.Config{
		BaseDomain: "sitebin.example", DataDir: "/data", HTTPOnly: true,
		ViewAccess: "both",
	})
	for _, want := range []string{
		"X-Content-Type-Options nosniff",
		"Referrer-Policy strict-origin-when-cross-origin",
		"Permissions-Policy",
		`Content-Security-Policy "object-src 'none'; base-uri 'self'"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("baseline header %q missing from the Caddyfile", want)
		}
	}
	// base-uri must not be 'none': Angular and friends ship <base href="/">,
	// and 'none' forbids the element outright.
	if strings.Contains(out, "base-uri 'none'") {
		t.Error("base-uri 'none' breaks frameworks that ship a <base> element; use 'self'")
	}
}

// TestStrictHeadersKeyOffTheAbsenceOfTheTrustMarker is the polarity assertion.
// A `file` matcher would harden only marked sites, leaving every unmarked one
// -- including one whose marker was lost -- served wide open.
func TestStrictHeadersKeyOffTheAbsenceOfTheTrustMarker(t *testing.T) {
	out := Generate(config.Config{
		BaseDomain: "sitebin.example", DataDir: "/data", HTTPOnly: true,
		ViewAccess: "both",
	})
	if !strings.Contains(out, "not file /"+store.TrustedMarker) {
		t.Fatalf("strict block must match on the ABSENCE of %s, so an unmarked site is hardened; got:\n%s", store.TrustedMarker, out)
	}
	for _, want := range []string{
		"form-action 'none'",
		"connect-src 'self'",
		"frame-ancestors 'none'",
		"/_sitebin/csp-report",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("strict policy missing %q", want)
		}
	}
}

// The marker must be hidden like the SPA marker, or file_server serves it and
// the directory listing advertises it.
func TestTrustMarkerIsHidden(t *testing.T) {
	out := Generate(config.Config{BaseDomain: "sitebin.example", DataDir: "/data", HTTPOnly: true})
	var hides int
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "hide ") {
			continue
		}
		hides++
		if !strings.Contains(line, store.TrustedMarker) {
			t.Errorf("hide directive omits the trust marker, so file_server would serve it: %q", line)
		}
	}
	if hides == 0 {
		t.Fatal("no hide directives found at all")
	}
}

func TestTrustedMarkerNameMatchesStore(t *testing.T) {
	if trustedMarkerName != store.TrustedMarker {
		t.Fatalf("caddygen trustedMarkerName %q != store.TrustedMarker %q", trustedMarkerName, store.TrustedMarker)
	}
}

// The two matchers must be exact complements, so every response takes exactly
// one complete policy. An earlier version layered two intersecting CSP headers
// and depended on directive order; the order did not hold on the live instance
// and sites came out half-hardened.
func TestTrustMatchersAreComplements(t *testing.T) {
	out := Generate(config.Config{BaseDomain: "sitebin.example", DataDir: "/data", HTTPOnly: true, ViewAccess: "both"})
	// Each untrusted matcher has its trusted complement: a plain `@trusted`
	// where only files are served (the path view), or, where containers are
	// served too, a `@trusted` file site and a `@trustedapp` container that
	// split the trusted half by the upstream.
	neg := strings.Count(out, "@untrusted not file /"+store.TrustedMarker)
	// "\t@" counts matcher definitions only, never a `header @trusted {` block.
	plain := strings.Count(out, "\t@trusted file /"+store.TrustedMarker+"\n")
	split := strings.Count(out, "\t@trusted {\n")
	apps := strings.Count(out, "\t@trustedapp {\n")
	if neg == 0 || neg != plain+split || split != apps {
		t.Fatalf("matchers are not paired complements: %d untrusted vs %d plain + %d split trusted (%d app)\n%s", neg, plain, split, apps, out)
	}
	if strings.Contains(out, "+Content-Security-Policy") {
		t.Error("no appended CSP: each branch must carry one complete policy")
	}
	// the untrusted policy must contain the baseline too, not only the extras
	if !strings.Contains(out, "object-src 'none'; base-uri 'self'; form-action 'none'") {
		t.Error("the untrusted policy dropped the baseline directives")
	}
}

// A separate view domain is the whole point of the split: user content must
// leave the app's registrable domain entirely, or browsers keep treating the
// two as one site.
func TestSeparateViewDomain(t *testing.T) {
	cfg := mustLoad(t, map[string]string{
		"SITEBIN_BASE_DOMAIN":  "app.sitebin.io",
		"SITEBIN_VIEW_DOMAIN":  "sitebin.app",
		"SITEBIN_DNS_PROVIDER": "hetzner",
		"SITEBIN_DNS_TOKEN":    "tok",
		"SITEBIN_ACME_EMAIL":   "ops@example.com",
	})
	out := Generate(cfg)

	if !strings.Contains(out, "*.sitebin.app {") {
		t.Errorf("no wildcard block for the view domain:\n%s", out)
	}
	if strings.Contains(out, "*.app.sitebin.io {") {
		t.Error("content must no longer be served from the app's own domain")
	}
	if !strings.Contains(siteBlock(t, out, "*.sitebin.app"), authzFolder) {
		t.Errorf("the view domain's sites are not served from the folder authz names:\n%s", out)
	}
	if !strings.Contains(out, "app.sitebin.io {") {
		t.Error("the app domain must still serve the UI and API")
	}
}

func TestSingleDomainInstallIsUnchanged(t *testing.T) {
	cfg := mustLoad(t, map[string]string{
		"SITEBIN_BASE_DOMAIN": "sitebin.example",
		"SITEBIN_HTTP_ONLY":   "true",
	})
	out := Generate(cfg)
	if !strings.Contains(out, "http://*.sitebin.example {") {
		t.Errorf("without SITEBIN_VIEW_DOMAIN the wildcard must stay on the base domain:\n%s", out)
	}
	if !strings.Contains(siteBlock(t, out, "http://*.sitebin.example"), authzFolder) {
		t.Errorf("the generated addresses are not served from the folder authz names:\n%s", out)
	}
}

// The gate page is the one response that MUST NOT carry the untrusted policy.
// Caddy sorts a plain `handle` block's directives by its global order, in which
// `header` runs before `forward_auth`; the header handler sets its headers
// immediately, so the 401 page forward_auth relays arrived with
// `form-action 'none'` on it and the browser refused to submit the unlock
// form. Only a `route` block keeps the written order, and in that order the
// headers are set after the gate has passed.
func TestContentChainRunsInsideARouteBlock(t *testing.T) {
	out := Generate(config.Config{BaseDomain: "sitebin.example", DataDir: "/data", HTTPOnly: true, ViewAccess: "both"})
	blocks := strings.Split(out, "\n\n")
	contentBlocks := 0
	for _, block := range blocks {
		if !strings.Contains(block, "forward_auth") {
			continue
		}
		contentBlocks++
		fa := strings.Index(block, "forward_auth")
		hdr := strings.Index(block, "header @untrusted")
		route := strings.Index(block, "route {")
		if route < 0 || route > fa {
			t.Errorf("forward_auth is not inside a route block, so Caddy reorders it after header:\n%s", block)
		}
		if hdr < 0 || hdr < fa {
			t.Errorf("header @untrusted must be written after forward_auth:\n%s", block)
		}
	}
	// the wildcard block, the custom-domain catch-all, and the path views
	if contentBlocks != 3 {
		t.Fatalf("expected 3 content blocks with forward_auth, found %d:\n%s", contentBlocks, out)
	}
}

// HSTS on every TLS origin. The main domain and the view wildcard carry
// includeSubDomains: both are Sitebin's own registrable domains (or the same
// one), and everything under them is served by this Caddy over TLS. The
// custom-domain catch-all does NOT: docs.customer.example is the customer's
// zone, and pinning *.docs.customer.example for a year is not Sitebin's call.
func TestHSTSOnEveryTLSOrigin(t *testing.T) {
	cfg := mustLoad(t, map[string]string{
		"SITEBIN_BASE_DOMAIN":  "app.sitebin.io",
		"SITEBIN_VIEW_DOMAIN":  "sitebin.app",
		"SITEBIN_DNS_PROVIDER": "hetzner",
		"SITEBIN_DNS_TOKEN":    "tok",
	})
	out := Generate(cfg)
	blocks := strings.Split(out, "\n\n")
	find := func(prefix string) string {
		for _, b := range blocks {
			if strings.HasPrefix(b, prefix) {
				return b
			}
		}
		t.Fatalf("no block starting with %q:\n%s", prefix, out)
		return ""
	}
	full := `Strict-Transport-Security "max-age=31536000; includeSubDomains"`
	bare := `Strict-Transport-Security "max-age=31536000"`
	if b := find("app.sitebin.io {"); !strings.Contains(b, full) {
		t.Errorf("main domain lacks HSTS with includeSubDomains:\n%s", b)
	}
	if b := find("*.sitebin.app {"); !strings.Contains(b, full) {
		t.Errorf("view wildcard lacks HSTS with includeSubDomains:\n%s", b)
	}
	if b := find("https:// {"); !strings.Contains(b, bare) || strings.Contains(b, "includeSubDomains") {
		t.Errorf("custom-domain catch-all must carry HSTS WITHOUT includeSubDomains:\n%s", b)
	}
	// and never on the plain-HTTP redirect block
	if b := find("http:// {"); strings.Contains(b, "Strict-Transport-Security") {
		t.Error("HSTS on the http:// redirect block is meaningless and ignored by browsers")
	}
}

func TestNoHSTSInHTTPOnlyMode(t *testing.T) {
	out := Generate(mustLoad(t, map[string]string{"SITEBIN_BASE_DOMAIN": "sitebin.localtest.me", "SITEBIN_HTTP_ONLY": "true"}))
	if strings.Contains(out, "Strict-Transport-Security") {
		t.Error("HSTS emitted in HTTP-only mode: a browser that ever saw it over TLS would refuse the plain instance")
	}
}

// A container site is proxied to the upstream authz names, and only authz may
// name it: a client-sent header is stripped BEFORE the gate, the gate copies
// its answer onto the request, and the proxy comes before the file server so
// a container site never reaches it.
func TestContentRoutesProxyContainerSites(t *testing.T) {
	cfg := mustLoad(t, map[string]string{"SITEBIN_BASE_DOMAIN": "sitebin.example", "SITEBIN_HTTP_ONLY": "true"})
	out := Generate(cfg)
	for _, block := range []string{"*.sitebin.example {", "http://:80 {"} {
		i := strings.Index(out, block)
		if i < 0 {
			t.Fatalf("no %q block", block)
		}
		body := out[i:]
		body = body[:strings.Index(body, "\n}\n")]
		strip := strings.Index(body, "request_header -X-Sitebin-Upstream")
		gate := strings.Index(body, "forward_auth")
		copyH := strings.Index(body, "copy_headers Set-Cookie X-Sitebin-Upstream")
		proxy := strings.Index(body, "reverse_proxy @proxied {http.request.header.X-Sitebin-Upstream}")
		files := strings.Index(body, "file_server")
		if strip < 0 || gate < 0 || copyH < 0 || proxy < 0 || files < 0 {
			t.Fatalf("%s: missing a directive:\n%s", block, body)
		}
		if !(strip < gate && gate < proxy && proxy < files) {
			t.Errorf("%s: order strip=%d gate=%d proxy=%d files=%d", block, strip, gate, proxy, files)
		}
		if !strings.Contains(body, "@proxied header X-Sitebin-Upstream *") {
			t.Errorf("%s: no @proxied matcher", block)
		}
	}
}

// Cache-Control comes from authz and nowhere else: a client-sent copy of the
// header is stripped before the gate, the gate's answer is copied onto the
// request, and the header is set on a 2xx or 304 only — never on an error
// page, a redirect or the gate. Every content origin does it, path views too.
func TestEveryContentOriginSetsCacheControlFromAuthz(t *testing.T) {
	cfg := mustLoad(t, map[string]string{"SITEBIN_BASE_DOMAIN": "sitebin.example", "SITEBIN_HTTP_ONLY": "true", "SITEBIN_VIEW_ACCESS": "both"})
	out := Generate(cfg)
	for _, block := range []string{"*.sitebin.example {", "http://:80 {", "handle @view {"} {
		i := strings.Index(out, block)
		if i < 0 {
			t.Fatalf("no %q block", block)
		}
		body := out[i:]
		body = body[:strings.Index(body, "\n}\n")]
		strip := strings.Index(body, "request_header -X-Sitebin-Cache")
		gate := strings.Index(body, "forward_auth")
		copied := strings.Contains(body, "X-Sitebin-Cache\n") && strings.Contains(body, "copy_headers Set-Cookie")
		set := strings.Index(body, "Cache-Control {http.request.header.X-Sitebin-Cache}")
		files := strings.Index(body, "file_server")
		if strip < 0 || gate < 0 || !copied || set < 0 || files < 0 {
			t.Fatalf("%s: missing a directive:\n%s", block, body)
		}
		if !(strip < gate && gate < set && set < files) {
			t.Errorf("%s: order strip=%d gate=%d set=%d files=%d", block, strip, gate, set, files)
		}
		if !strings.Contains(body, "status 2xx 304") {
			t.Errorf("%s: Cache-Control is not limited to 2xx and 304", block)
		}
	}
}

// A site never lists a folder: a folder without an index is a 404 like a
// missing file, in every view access mode.
func TestNoDirectoryListings(t *testing.T) {
	for _, access := range []string{"subdomain", "path", "both"} {
		cfg := mustLoad(t, map[string]string{"SITEBIN_BASE_DOMAIN": "sitebin.example", "SITEBIN_HTTP_ONLY": "true", "SITEBIN_VIEW_ACCESS": access})
		if out := Generate(cfg); strings.Contains(out, "browse") {
			t.Errorf("%s: the Caddyfile lists folders:\n%s", access, out)
		}
	}
}

// blockBody is the text of the site block that starts with header, up to its
// closing brace at column 0.
func blockBody(t *testing.T, out, header string) string {
	t.Helper()
	i := strings.Index(out, header)
	if i < 0 {
		t.Fatalf("no %q block in:\n%s", header, out)
	}
	body := out[i:]
	if j := strings.Index(body, "\n}\n"); j >= 0 {
		body = body[:j]
	}
	return body
}

// Every content origin answers a 404 with a page: the site's own when authz
// named one and it exists (served with status 404, never cached, never as a
// 304 or a range), else Sitebin's from the backend.
func TestEveryContentOriginAnswers404WithAPage(t *testing.T) {
	want := []string{
		"handle_errors 404 {",
		"header X-Sitebin-NotFound /*",
		"file {http.request.header.X-Sitebin-NotFound}",
		"request_header -If-None-Match",
		"request_header -If-Modified-Since",
		"request_header -Range",
		"header Cache-Control no-store",
		"rewrite * {http.request.header.X-Sitebin-NotFound}",
		"status 404",
		"rewrite * /_sitebin/not-found",
		"reverse_proxy 127.0.0.1:8080",
	}
	check := func(name, body string) {
		t.Helper()
		for _, w := range want {
			if !strings.Contains(body, w) {
				t.Errorf("%s: missing %q in:\n%s", name, w, body)
			}
		}
	}
	both := Generate(mustLoad(t, map[string]string{"SITEBIN_BASE_DOMAIN": "sitebin.example", "SITEBIN_HTTP_ONLY": "true", "SITEBIN_VIEW_ACCESS": "both"}))
	check("view wildcard", blockBody(t, both, "*.sitebin.example {"))
	check("custom domains (HTTP)", blockBody(t, both, "http://:80 {"))
	check("main domain with path views", blockBody(t, both, "http://sitebin.example {"))

	tls := Generate(mustLoad(t, map[string]string{"SITEBIN_BASE_DOMAIN": "sitebin.example", "SITEBIN_DNS_PROVIDER": "cloudflare", "SITEBIN_DNS_TOKEN": "x"}))
	check("custom domains (TLS)", blockBody(t, tls, "https:// {"))
	if main := blockBody(t, tls, "sitebin.example {"); strings.Contains(main, "handle_errors") {
		t.Errorf("the main domain without path views catches errors it has no site for:\n%s", main)
	}
}

// A client cannot name the not-found page itself: its copy of the header is
// removed before the gate, and only authz's answer is copied.
func TestClientCannotNameTheNotFoundPage(t *testing.T) {
	out := Generate(mustLoad(t, map[string]string{"SITEBIN_BASE_DOMAIN": "sitebin.example", "SITEBIN_HTTP_ONLY": "true", "SITEBIN_VIEW_ACCESS": "both"}))
	for _, block := range []string{"*.sitebin.example {", "http://:80 {", "handle @view {"} {
		body := blockBody(t, out, block)
		strip := strings.Index(body, "request_header -X-Sitebin-NotFound")
		gate := strings.Index(body, "forward_auth")
		if strip < 0 || gate < 0 || strip > gate {
			t.Errorf("%s: strip=%d gate=%d, want the strip before the gate", block, strip, gate)
		}
		copied := false
		for _, line := range strings.Split(body, "\n") {
			if strings.Contains(line, "copy_headers") && strings.Contains(line, "X-Sitebin-NotFound") {
				copied = true
			}
		}
		if !copied {
			t.Errorf("%s: authz's X-Sitebin-NotFound is not copied", block)
		}
	}
}

// ---- GenerateWith: cluster mode, SITEBIN_PROXY_FROM and SITEBIN_HTTP3 ----

// Generate is GenerateWith with nothing extra, so a single instance's
// Caddyfile cannot change through the cluster form.
func TestGenerateIsGenerateWithNothing(t *testing.T) {
	for _, row := range goldenRows {
		cfg := mustLoad(t, row.env)
		if Generate(cfg) != GenerateWith(cfg, Extra{}) {
			t.Errorf("%s: Generate(cfg) differs from GenerateWith(cfg, Extra{})", row.name)
		}
	}
}

// caddyBlock is a block of a Caddyfile: its key (a site block's addresses,
// or a servers block's listener address) and the lines inside it.
type caddyBlock struct {
	key   string
	lines []string
}

// innerLines are the lines inside the block lines[i] opens, up to the "}"
// at its own indentation.
func innerLines(lines []string, i int) []string {
	ind := lines[i][:len(lines[i])-len(strings.TrimLeft(lines[i], "\t"))]
	for j := i + 1; j < len(lines); j++ {
		if lines[j] == ind+"}" {
			return lines[i+1 : j]
		}
	}
	return lines[i+1:]
}

// siteBlocks are the site blocks of out, in order. The global options block
// is not one.
func siteBlocks(out string) []caddyBlock {
	lines := strings.Split(out, "\n")
	var blocks []caddyBlock
	for i, l := range lines {
		if l != "" && l[0] != '\t' && strings.HasSuffix(l, " {") {
			blocks = append(blocks, caddyBlock{strings.TrimSuffix(l, " {"), innerLines(lines, i)})
		}
	}
	return blocks
}

// serversBlocks are the servers blocks of out's global options, in order.
func serversBlocks(out string) []caddyBlock {
	lines := strings.Split(out, "\n")
	var blocks []caddyBlock
	for i, l := range lines {
		if strings.HasPrefix(l, "\tservers ") && strings.HasSuffix(l, " {") {
			blocks = append(blocks, caddyBlock{strings.TrimSuffix(strings.TrimPrefix(l, "\tservers "), " {"), innerLines(lines, i)})
		}
	}
	return blocks
}

// isIntakeListener says whether a servers block is keyed to the intake's
// one listener, on 127.0.0.1.
func isIntakeListener(addr string) bool { return addr == "127.0.0.1:8480" }

// intakeBind is the first line of every intake site block.
const intakeBind = "\tbind 127.0.0.1"

// trimmedWithPrefix are the lines that start with prefix once their
// indentation is trimmed, trimmed.
func trimmedWithPrefix(lines []string, prefix string) []string {
	var out []string
	for _, l := range lines {
		if tl := strings.TrimSpace(l); strings.HasPrefix(tl, prefix) {
			out = append(out, tl)
		}
	}
	return out
}

// hasLine says whether a line is s once its indentation is trimmed.
func hasLine(lines []string, s string) bool {
	for _, l := range lines {
		if strings.TrimSpace(l) == s {
			return true
		}
	}
	return false
}

// isHTTPOnly says whether a golden row is HTTP-only.
func isHTTPOnly(row goldenRow) bool { return row.env["SITEBIN_HTTP_ONLY"] == "true" }

// intakeBlocks are the site blocks of out that bind (the intake's), with
// the bind line left out, and the others (the public ones) but the http://
// redirect.
func intakeBlocks(out string) (intake, public []caddyBlock) {
	for _, sb := range siteBlocks(out) {
		switch {
		case sb.key == "http://":
		case len(sb.lines) > 0 && sb.lines[0] == intakeBind:
			intake = append(intake, caddyBlock{sb.key, sb.lines[1:]})
		default:
			public = append(public, sb)
		}
	}
	return intake, public
}

// withoutTLS is a site block's lines without its tls block.
func withoutTLS(lines []string) []string {
	var out []string
	for i := 0; i < len(lines); i++ {
		if lines[i] == "\ttls {" {
			i += len(innerLines(lines, i)) + 1
			continue
		}
		out = append(out, lines[i])
	}
	return out
}

// forwardedProto is the line that tells an app behind the intake the
// visitor's scheme.
const forwardedProto = "header_up X-Forwarded-Proto https"

// A public port takes a PROXY header from the operator's SITEBIN_PROXY_FROM
// and from nobody else, and from nobody at all when it is unset. Only the
// intake's listener takes one from loopback, and from 127.0.0.1 only.
func TestPublicServersTrustOnlyProxyFrom(t *testing.T) {
	for _, row := range goldenRows {
		out := generated(t, row)
		httpOnly := isHTTPOnly(row)
		from := strings.FieldsFunc(row.env["SITEBIN_PROXY_FROM"], func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
		seen := map[string]bool{}
		for _, s := range serversBlocks(out) {
			seen[s.key] = true
			allows := trimmedWithPrefix(s.lines, "allow ")
			switch {
			case s.key == ":443" || s.key == ":80":
				if s.key == ":443" && httpOnly {
					t.Errorf("%s: an HTTP-only Caddyfile has a servers :443 block", row.name)
				}
				if len(from) == 0 {
					if len(trimmedWithPrefix(s.lines, "proxy_protocol")) > 0 {
						t.Errorf("%s: servers %s accepts PROXY without SITEBIN_PROXY_FROM:\n%s", row.name, s.key, strings.Join(s.lines, "\n"))
					}
					continue
				}
				if want := "allow " + strings.Join(from, " "); len(allows) != 1 || allows[0] != want {
					t.Errorf("%s: servers %s allows %q, want exactly %q", row.name, s.key, allows, want)
				}
			case isIntakeListener(s.key):
				if !row.extra.Cluster {
					t.Errorf("%s: an intake listener without cluster mode: servers %s", row.name, s.key)
				}
				if want := "allow 127.0.0.1/32"; len(allows) != 1 || allows[0] != want {
					t.Errorf("%s: servers %s allows %q, want exactly %q", row.name, s.key, allows, want)
				}
			default:
				t.Errorf("%s: a servers block for an unknown listener %q", row.name, s.key)
			}
		}
		if len(from) > 0 {
			public := []string{":443", ":80"}
			if httpOnly {
				public = []string{":80"}
			}
			for _, p := range public {
				if !seen[p] {
					t.Errorf("%s: SITEBIN_PROXY_FROM is set but there is no servers %s block", row.name, p)
				}
			}
		}
		if row.extra.Cluster && !seen["127.0.0.1:8480"] {
			t.Errorf("%s: no servers 127.0.0.1:8480 block for the intake", row.name)
		}
		// 127.0.0.1/32 is named in the intake's servers block only, and the
		// IPv6 loopback nowhere.
		in := ""
		for _, l := range strings.Split(out, "\n") {
			if strings.HasPrefix(l, "\tservers ") && strings.HasSuffix(l, " {") {
				in = strings.TrimSuffix(strings.TrimPrefix(l, "\tservers "), " {")
				continue
			}
			if l == "\t}" {
				in = ""
			}
			if strings.Contains(l, "127.0.0.1/32") && !isIntakeListener(in) {
				t.Errorf("%s: 127.0.0.1/32 outside the intake's servers block: %q", row.name, l)
			}
			if strings.Contains(l, "::1/128") {
				t.Errorf("%s: names the IPv6 loopback: %q", row.name, l)
			}
		}
	}
}

// On a cluster node every public port closes its connections through
// sitebin_linger, so that a planned end cuts no answer short, and before the
// PROXY header is read: the wrapper wants the TCP connection itself. The
// intake's clients are this node's own backend, and a single instance's
// Caddy need not have the module.
func TestPublicPortsOfAClusterNodeLinger(t *testing.T) {
	for _, row := range goldenRows {
		lingering := map[string]bool{}
		for _, s := range serversBlocks(generated(t, row)) {
			wrappers := trimmedWithPrefix(s.lines, "sitebin_linger")
			lingering[s.key] = len(wrappers) == 1
			if len(wrappers) == 0 {
				continue
			}
			if !row.extra.Cluster || isIntakeListener(s.key) {
				t.Errorf("%s: servers %s names sitebin_linger", row.name, s.key)
			}
			for i, l := range s.lines {
				if strings.TrimSpace(l) == "listener_wrappers {" && strings.TrimSpace(s.lines[i+1]) != "sitebin_linger" {
					t.Errorf("%s: the first listener wrapper of servers %s is %q, want sitebin_linger", row.name, s.key, s.lines[i+1])
				}
			}
			if !hasLine(s.lines, "tls") {
				t.Errorf("%s: servers %s wraps its listener without tls after it", row.name, s.key)
			}
		}
		if row.extra.Cluster && (!lingering[":80"] || lingering[":443"] == isHTTPOnly(row)) {
			t.Errorf("%s: sitebin_linger is on %v, want every public port", row.name, lingering)
		}
	}
}

// The intake's site blocks listen on 127.0.0.1 only; nothing else binds.
func TestIntakeBlocksBindLoopback(t *testing.T) {
	for _, row := range goldenRows {
		intakes := 0
		for _, sb := range siteBlocks(generated(t, row)) {
			addrs := strings.Split(sb.key, ", ")
			n := 0
			for _, a := range addrs {
				if strings.HasSuffix(a, ":8480") {
					n++
				}
			}
			binds := trimmedWithPrefix(sb.lines, "bind ")
			switch {
			case n == 0:
				if len(binds) > 0 {
					t.Errorf("%s: %s is no intake block but binds: %q", row.name, sb.key, binds)
				}
			case n != len(addrs):
				t.Errorf("%s: %s mixes intake and public addresses", row.name, sb.key)
			case len(sb.lines) == 0 || sb.lines[0] != intakeBind || len(binds) != 1:
				t.Errorf("%s: intake block %s does not start with bind 127.0.0.1:\n%s", row.name, sb.key, strings.Join(sb.lines, "\n"))
			default:
				intakes++
			}
		}
		if row.extra.Cluster && intakes == 0 {
			t.Errorf("%s: cluster mode without intake blocks", row.name)
		}
		if !row.extra.Cluster && intakes > 0 {
			t.Errorf("%s: %d intake blocks without cluster mode", row.name, intakes)
		}
	}
}

// The intake never listens on the IPv6 loopback. The writer's Intake dials
// 127.0.0.1, so a [::1] listener buys nothing, and on a host without IPv6
// loopback Caddy could not bind it and would refuse its whole configuration.
func TestIntakeNeverNamesIPv6Loopback(t *testing.T) {
	for _, row := range goldenRows {
		if !row.extra.Cluster {
			continue
		}
		lines := strings.Split(generated(t, row), "\n")
		binds, servers := trimmedWithPrefix(lines, "bind "), trimmedWithPrefix(lines, "servers ")
		if len(binds) == 0 || len(servers) == 0 {
			t.Errorf("%s: %d bind and %d servers lines, want some of each", row.name, len(binds), len(servers))
		}
		for _, l := range append(binds, servers...) {
			if strings.Contains(l, "::1") {
				t.Errorf("%s: %q names the IPv6 loopback", row.name, l)
			}
		}
	}
}

// The intake repeats every public site block but the http:// redirect,
// written by the same writers, on the plain-HTTP intake port: the same lines
// after the bind, without a tls block and, in HTTPS mode, telling apps the
// visitor's scheme.
func TestIntakeRepeatsThePublicSiteBlocks(t *testing.T) {
	for _, row := range goldenRows {
		if !row.extra.Cluster {
			continue
		}
		out := generated(t, row)
		redirects := 0
		for _, sb := range siteBlocks(out) {
			if sb.key == "http://" {
				redirects++
			}
		}
		wantRedirects := 1
		if isHTTPOnly(row) {
			wantRedirects = 0
		}
		if redirects != wantRedirects {
			t.Errorf("%s: %d http:// redirect blocks, want %d", row.name, redirects, wantRedirects)
		}
		intake, public := intakeBlocks(out)
		if len(public) == 0 || len(intake) != len(public) {
			t.Errorf("%s: %d public site blocks, %d intake blocks", row.name, len(public), len(intake))
			continue
		}
		for i := range public {
			var want []string
			for _, a := range strings.Split(public[i].key, ", ") {
				switch a = strings.TrimPrefix(a, "http://"); a {
				case "https://", ":80":
					want = append(want, "http://:8480")
				default:
					want = append(want, "http://"+a+":8480")
				}
			}
			if intake[i].key != strings.Join(want, ", ") {
				t.Errorf("%s: intake block %d is %q, want %q", row.name, i, intake[i].key, strings.Join(want, ", "))
			}
			var lines []string
			for _, l := range intake[i].lines {
				if strings.TrimSpace(l) != forwardedProto {
					lines = append(lines, l)
				}
			}
			if strings.Join(lines, "\n") != strings.Join(withoutTLS(public[i].lines), "\n") {
				t.Errorf("%s: intake block %s is not public block %s again", row.name, intake[i].key, public[i].key)
			}
		}
	}
}

// The intake is plain HTTP on loopback in both modes: an http:// block
// creates no certificate automation policy, so it can never collide with the
// public block's for the same name.
func TestIntakeIsPlainHTTP(t *testing.T) {
	for _, row := range goldenRows {
		out := generated(t, row)
		if strings.Contains(out, ":8443") || strings.Contains(out, "disable_redirects") {
			t.Errorf("%s: a TLS intake, or the redirects it needed switched off", row.name)
		}
		if !row.extra.Cluster {
			continue
		}
		intake, _ := intakeBlocks(out)
		if len(intake) == 0 {
			t.Errorf("%s: no intake blocks", row.name)
		}
		for _, sb := range intake {
			for _, a := range strings.Split(sb.key, ", ") {
				if !strings.HasPrefix(a, "http://") || !strings.HasSuffix(a, ":8480") {
					t.Errorf("%s: intake address %q is not http://…:8480", row.name, a)
				}
			}
			if tls := trimmedWithPrefix(sb.lines, "tls"); len(tls) > 0 {
				t.Errorf("%s: intake block %s carries %q", row.name, sb.key, tls)
			}
		}
	}
}

// An app behind a container site sees the visitor's scheme. The intake is
// plain HTTP, so in HTTPS mode it says https itself; Caddy would otherwise
// tell the app "http". A public block and an HTTP-only Caddyfile never say
// it.
func TestIntakeTellsAppsHTTPS(t *testing.T) {
	for _, row := range goldenRows {
		out := generated(t, row)
		if !row.extra.Cluster || isHTTPOnly(row) {
			if strings.Contains(out, "X-Forwarded-Proto https") {
				t.Errorf("%s: says X-Forwarded-Proto https outside an HTTPS intake", row.name)
			}
			continue
		}
		intake, public := intakeBlocks(out)
		for _, sb := range public {
			if hasLine(sb.lines, forwardedProto) {
				t.Errorf("%s: public block %s says X-Forwarded-Proto https", row.name, sb.key)
			}
		}
		proxies := 0
		for _, sb := range intake {
			for i, l := range sb.lines {
				tl := strings.TrimSpace(l)
				if !strings.HasPrefix(tl, "reverse_proxy ") || !strings.Contains(tl, "{http.request.header.X-Sitebin-Upstream}") {
					continue
				}
				proxies++
				if !strings.HasSuffix(tl, " {") || !hasLine(innerLines(sb.lines, i), forwardedProto) {
					t.Errorf("%s: %s: %q does not tell the app https", row.name, sb.key, tl)
				}
			}
		}
		if proxies == 0 {
			t.Errorf("%s: no intake proxy to an upstream", row.name)
		}
	}
}

// A path view in a cluster is proxied when authz names an upstream: after
// the gate, before the prefix is stripped, and with a client's copy of the
// upstream removed first.
func TestClusterPathViewOrder(t *testing.T) {
	lines := strings.Split(generated(t, goldenNamed(t, "cluster")), "\n")
	views := 0
	for i, l := range lines {
		if strings.TrimSpace(l) != "handle @view {" {
			continue
		}
		views++
		body := innerLines(lines, i)
		at := func(prefix string) int {
			for j, b := range body {
				if strings.HasPrefix(strings.TrimSpace(b), prefix) {
					return j
				}
			}
			return -1
		}
		prev := -1
		for _, step := range []string{"request_header -X-Sitebin-Upstream", "forward_auth", "reverse_proxy @proxied", "uri strip_prefix"} {
			j := at(step)
			if j <= prev {
				t.Errorf("view route %d: %q at line %d, not after line %d:\n%s", views, step, j, prev, strings.Join(body, "\n"))
			}
			prev = j
		}
		if !hasLine(body, "copy_headers Set-Cookie X-Sitebin-Cache X-Sitebin-NotFound X-Sitebin-Type X-Sitebin-Upstream") {
			t.Errorf("view route %d: authz's upstream is not copied:\n%s", views, strings.Join(body, "\n"))
		}
	}
	// the public base domain block's and the intake's
	if views != 2 {
		t.Fatalf("%d path view routes, want 2", views)
	}
}

// A forwarded answer already carries the writer's security headers, so the
// forward route comes before this node sets any of its own, and each header
// is sent once.
func TestClusterForwardRouteBeforeHeaders(t *testing.T) {
	for _, row := range goldenRows {
		out := generated(t, row)
		if !row.extra.Cluster {
			if strings.Contains(out, "@forward") || strings.Contains(out, "127.0.0.1:8081") {
				t.Errorf("%s: a forward route without cluster mode", row.name)
			}
			continue
		}
		lines := strings.Split(out, "\n")
		routes := 0
		for i := 0; i+1 < len(lines); i++ {
			if lines[i] != "\thandle {" || lines[i+1] != "\t\troute {" {
				continue
			}
			routes++
			body := innerLines(lines, i+1)
			root, fwd, firstHeader, untrusted := -1, -1, -1, -1
			for j, l := range body {
				tl := strings.TrimSpace(l)
				if strings.HasPrefix(tl, "root * ") && root < 0 {
					root = j
				}
				if tl == "reverse_proxy @forward 127.0.0.1:8081" && fwd < 0 {
					fwd = j
				}
				if strings.HasPrefix(tl, "header ") && firstHeader < 0 {
					firstHeader = j
				}
				if strings.HasPrefix(tl, "header @untrusted") && untrusted < 0 {
					untrusted = j
				}
			}
			switch {
			case fwd < 0 || untrusted < 0:
				t.Errorf("%s: content route %d: forward at %d, header @untrusted at %d", row.name, routes, fwd, untrusted)
			case fwd > untrusted || (firstHeader >= 0 && firstHeader < fwd):
				t.Errorf("%s: content route %d sets a header before it forwards:\n%s", row.name, routes, strings.Join(body, "\n"))
			case root < 0 || fwd != root+2 || strings.TrimSpace(body[root+1]) != "@forward header X-Sitebin-Upstream 127.0.0.1:8081":
				t.Errorf("%s: content route %d does not forward right after its root:\n%s", row.name, routes, strings.Join(body, "\n"))
			}
		}
		if routes == 0 {
			t.Errorf("%s: no content routes", row.name)
		}
	}
}

// The writer's intake hands its own Caddy the peer token; an app behind a
// container site must never see it.
func TestClusterKeepsThePeerTokenFromApps(t *testing.T) {
	for _, row := range goldenRows {
		out := generated(t, row)
		if !row.extra.Cluster {
			if strings.Contains(out, "X-Sitebin-Peer") {
				t.Errorf("%s: X-Sitebin-Peer without cluster mode", row.name)
			}
			continue
		}
		lines := strings.Split(out, "\n")
		proxies := 0
		for i, l := range lines {
			tl := strings.TrimSpace(l)
			if !strings.HasPrefix(tl, "reverse_proxy ") || !strings.Contains(tl, "{http.request.header.X-Sitebin-Upstream}") {
				continue
			}
			proxies++
			if !strings.HasSuffix(tl, " {") {
				t.Errorf("%s: %q has no block to remove the peer token in", row.name, tl)
				continue
			}
			if !hasLine(innerLines(lines, i), "header_up -X-Sitebin-Peer") {
				t.Errorf("%s: %q passes the peer token on", row.name, tl)
			}
		}
		if proxies == 0 {
			t.Errorf("%s: no proxy to an upstream", row.name)
		}
	}
}

// A servers block is written only when it carries something: the operator's
// PROXY ranges, HTTP/3 turned off, or the intake.
func TestServersBlockOnlyWhenAsked(t *testing.T) {
	for _, row := range goldenRows {
		if row.extra.Cluster || row.env["SITEBIN_PROXY_FROM"] != "" || row.env["SITEBIN_HTTP3"] != "" {
			continue
		}
		if out := generated(t, row); strings.Contains(out, "servers") {
			t.Errorf("%s: a servers block nobody asked for:\n%s", row.name, out)
		}
	}
	blocks := serversBlocks(generated(t, goldenNamed(t, "http3off")))
	if len(blocks) != 1 || blocks[0].key != ":443" {
		t.Fatalf("http3off: servers blocks %v, want only :443", blocks)
	}
	if !hasLine(blocks[0].lines, "protocols h1 h2") || len(trimmedWithPrefix(blocks[0].lines, "proxy_protocol")) > 0 {
		t.Errorf("http3off: servers :443 is\n%s\nwant protocols h1 h2 and no proxy_protocol", strings.Join(blocks[0].lines, "\n"))
	}
	// HTTP-only has no TLS port to turn HTTP/3 off on.
	plain := Generate(mustLoad(t, map[string]string{"SITEBIN_BASE_DOMAIN": "sitebin.example", "SITEBIN_HTTP_ONLY": "true", "SITEBIN_HTTP3": "off"}))
	if strings.Contains(plain, "servers") {
		t.Errorf("HTTP-only with HTTP/3 off has a servers block:\n%s", plain)
	}
	// "on" is the default, and says nothing.
	on := Generate(mustLoad(t, map[string]string{"SITEBIN_BASE_DOMAIN": "sitebin.example", "SITEBIN_TLS_SNIPPET": "internal", "SITEBIN_HTTP3": "on"}))
	if on != Generate(mustLoad(t, map[string]string{"SITEBIN_BASE_DOMAIN": "sitebin.example", "SITEBIN_TLS_SNIPPET": "internal"})) {
		t.Error("SITEBIN_HTTP3=on changes the Caddyfile")
	}
}

// The storage token reaches Caddy through its environment and is never
// written into the Caddyfile.
func TestStorageTokenIsAPlaceholder(t *testing.T) {
	const storage = "\tstorage sitebin {\n\t\troot /data/caddy\n\t\tbackend http://127.0.0.1:9000\n\t\ttoken {env.SITEBIN_STORAGE_TOKEN}\n\t}\n"
	for _, row := range goldenRows {
		out := generated(t, row)
		lines := strings.Split(out, "\n")
		if !row.extra.Cluster {
			if !hasLine(lines, "storage file_system /data/caddy") || strings.Contains(out, "storage sitebin") || strings.Contains(out, "SITEBIN_STORAGE_TOKEN") {
				t.Errorf("%s: a single instance does not keep Caddy's file storage", row.name)
			}
			continue
		}
		if !strings.Contains(out, storage) || strings.Contains(out, "file_system") {
			t.Errorf("%s: no sitebin storage block, or file storage beside it", row.name)
		}
		if tokens := trimmedWithPrefix(lines, "token"); len(tokens) != 1 || tokens[0] != "token {env.SITEBIN_STORAGE_TOKEN}" {
			t.Errorf("%s: token lines %q, want only the placeholder", row.name, tokens)
		}
	}
}

// Content-Type for the files the system's table has no type for comes from
// authz and nowhere else: a client's copy is stripped before the gate, the
// gate's answer is copied, and it is set on a 2xx only — never on an error
// page, a redirect, the gate or a 404. Every content origin does it.
func TestEveryContentOriginSetsTheFileTypeFromAuthz(t *testing.T) {
	out := Generate(mustLoad(t, map[string]string{"SITEBIN_BASE_DOMAIN": "sitebin.example", "SITEBIN_HTTP_ONLY": "true", "SITEBIN_VIEW_ACCESS": "both"}))
	for _, block := range []string{"*.sitebin.example {", "http://:80 {", "handle @view {"} {
		body := blockBody(t, out, block)
		strip := strings.Index(body, "request_header -X-Sitebin-Type")
		gate := strings.Index(body, "forward_auth")
		set := strings.Index(body, "Content-Type {http.request.header.X-Sitebin-Type}")
		files := strings.Index(body, "file_server")
		if strip < 0 || gate < 0 || set < 0 || files < 0 {
			t.Fatalf("%s: missing a directive:\n%s", block, body)
		}
		if !(strip < gate && gate < set && set < files) {
			t.Errorf("%s: order strip=%d gate=%d set=%d files=%d", block, strip, gate, set, files)
		}
		copied := false
		for _, line := range strings.Split(body, "\n") {
			if strings.Contains(line, "copy_headers") && strings.Contains(line, "X-Sitebin-Type") {
				copied = true
			}
		}
		if !copied {
			t.Errorf("%s: authz's X-Sitebin-Type is not copied", block)
		}
		typeBlock := body[set:]
		typeBlock = typeBlock[:strings.Index(typeBlock, "\n"+strings.Repeat("\t", 3)+"}")]
		if !strings.Contains(typeBlock, "status 2xx") || strings.Contains(typeBlock, "304") {
			t.Errorf("%s: Content-Type is not limited to 2xx:\n%s", block, typeBlock)
		}
	}
}

// Whatever an app answers, the headers Caddy reads of it are bounded, under
// every kind of address.
func TestEveryAppProxyBoundsTheAnswersHeaders(t *testing.T) {
	dir := "testdata"
	files, err := filepath.Glob(filepath.Join(dir, "*.caddyfile"))
	if err != nil || len(files) == 0 {
		t.Fatal("no goldens", err)
	}
	proxies := 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(string(b), "\n")
		for i, l := range lines {
			if !strings.Contains(l, "reverse_proxy @proxied") {
				continue
			}
			proxies++
			indent := l[:len(l)-len(strings.TrimLeft(l, "\t"))]
			block := ""
			for _, m := range lines[i+1:] {
				if m == indent+"}" || !strings.HasPrefix(m, indent+"\t") {
					break
				}
				block += m + "\n"
			}
			if !strings.Contains(block, "max_response_header 64KB") {
				t.Errorf("%s:%d: %s has no bound on the answer's headers", filepath.Base(f), i+1, strings.TrimSpace(l))
			}
		}
	}
	if proxies == 0 {
		t.Error("no proxy to an app in the goldens")
	}
}

// Without a grace period Caddy waits for open connections without an end
// when the container stops. The wait must leave room, within Docker's ten
// seconds, for the rest of the shutdown.
func TestStopBoundsCaddysWaitForOpenConnections(t *testing.T) {
	for _, env := range []map[string]string{
		{"SITEBIN_BASE_DOMAIN": "example.com", "SITEBIN_VIEW_ACCESS": "path"},
		{"SITEBIN_BASE_DOMAIN": "example.com", "SITEBIN_HTTP_ONLY": "true"},
	} {
		global, _, _ := strings.Cut(Generate(mustLoad(t, env)), "\n}\n")
		if !strings.Contains(global, "\n\tgrace_period 5s\n") {
			t.Errorf("the global options of %v bound no stop:\n%s", env, global)
		}
		// A cluster node bounds its planned end itself; Caddy must not cut it.
		if strings.Contains(GenerateWith(mustLoad(t, env), Extra{Cluster: true}), "grace_period") {
			t.Errorf("Caddy of a cluster node cuts what is open by itself (%v)", env)
		}
	}
}
