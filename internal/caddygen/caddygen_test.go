package caddygen

import (
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/internal/config"
	"github.com/ittrail/sitebin.io/internal/store"
)

func TestSPAMarkerNameMatchesStore(t *testing.T) {
	if spaMarkerName != store.SPAMarker {
		t.Fatalf("caddygen spaMarkerName %q != store.SPAMarker %q", spaMarkerName, store.SPAMarker)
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
		"root * /data/sites/{labels.3}/files",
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

func TestGenerateHTTPSDeepBaseDomainLabelIndex(t *testing.T) {
	cfg := mustLoad(t, map[string]string{
		"SITEBIN_BASE_DOMAIN": "bin.apps.internal.example.com",
		"SITEBIN_HTTP_ONLY":   "true",
	})
	out := Generate(cfg)
	if !strings.Contains(out, "{labels.5}") {
		t.Errorf("expected labels.5 for 5-label base domain:\n%s", out)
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
		"root * /data/sites/{labels.3}/files",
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
	// {labels.N} counts from the right: sitebin.app has two labels, so the view
	// id sits at labels.2 — taking it from the main domain would index the
	// wrong label and every site would 404.
	if !strings.Contains(out, "root * /data/sites/{labels.2}/files") {
		t.Errorf("label index not derived from the view domain:\n%s", out)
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
	if !strings.Contains(out, "{labels.2}") {
		t.Errorf("label index changed for a single-domain install:\n%s", out)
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
