package caddygen

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/internal/httpapi"
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/web"
)

// headerFields are the "Name value" lines of every header block in lines
// whose directive starts with prefix, by name. A block limited to answers of
// a status (Cache-Control and Content-Type, on a 2xx) is left out: it sets
// nothing on a 404.
func headerFields(lines []string, prefix string) map[string]string {
	out := map[string]string{}
	for i, l := range lines {
		tl := strings.TrimSpace(l)
		if !strings.HasPrefix(tl, prefix) || !strings.HasSuffix(tl, "{") {
			continue
		}
		inner := innerLines(lines, i)
		if hasLine(inner, "match {") {
			continue
		}
		for _, f := range inner {
			name, value, ok := strings.Cut(strings.TrimSpace(f), " ")
			if ok && strings.ToLower(name[:1]) != name[:1] {
				out[name] = value
			}
		}
	}
	return out
}

// Sitebin's not-found page answers a 404 on a site whose security headers
// Caddy has set by then, and Caddy adds the backend's own beside them: the
// page went out with two Referrer-Policy headers that said different things
// and nosniff twice. Every header both of them set is set once more, when
// the answer is written, which replaces both, with the page's own value.
func TestNotFoundPageSendsEachHeaderOnce(t *testing.T) {
	cfg := mustLoad(t, map[string]string{"SITEBIN_BASE_DOMAIN": "sitebin.example", "SITEBIN_HTTP_ONLY": "true", "SITEBIN_VIEW_ACCESS": "both"})
	cfg.DataDir = t.TempDir()
	st, err := store.New(cfg.DataDir, cfg.BaseDomain, cfg.MaxSiteBytes, cfg.MaxFiles)
	if err != nil {
		t.Fatal(err)
	}
	api, err := httpapi.New(cfg, st, []byte("0123456789abcdef0123456789abcdef"), web.Assets)
	if err != nil {
		t.Fatal(err)
	}
	page := httptest.NewRecorder()
	api.Public().ServeHTTP(page, httptest.NewRequest(http.MethodGet, "/_sitebin/not-found", nil))
	if page.Code != http.StatusNotFound || page.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("the backend's page = %d %v", page.Code, page.Header())
	}

	blocks := 0
	for _, sb := range siteBlocks(Generate(cfg)) {
		site := headerFields(sb.lines, "header @")
		if len(site) == 0 {
			continue // no content is served here
		}
		for i, l := range sb.lines {
			if strings.TrimSpace(l) != "rewrite * /_sitebin/not-found" {
				continue
			}
			blocks++
			var fallback []string
			for j := i; j >= 0; j-- {
				if sb.lines[j] == "\t\thandle {" {
					fallback = innerLines(sb.lines, j)
					break
				}
			}
			replaced := headerFields(fallback, "header {")
			if !hasLine(fallback, "defer") {
				t.Errorf("%s: the page's headers are not set as the answer is written, so the backend's come beside them:\n%s", sb.key, strings.Join(fallback, "\n"))
			}
			both := 0
			for name := range page.Header() {
				if _, ok := site[name]; !ok {
					continue
				}
				both++
				if got, want := replaced[name], page.Header().Get(name); got != want {
					t.Errorf("%s: %s comes from the site block and from the backend, and is set to %q for the not-found page, want %q once", sb.key, name, got, want)
				}
			}
			if both == 0 || both != len(replaced) {
				t.Errorf("%s: %d headers come from both, %d are replaced: %v", sb.key, both, len(replaced), replaced)
			}
		}
	}
	// the view wildcard, the custom domains, the path views
	if blocks != 3 {
		t.Fatalf("%d not-found pages, want 3", blocks)
	}
}
