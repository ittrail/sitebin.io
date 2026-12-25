package sitebinstorage

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/caddyconfig/httpcaddyfile"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
)

// The sites of a rig, by view id, and what each is for.
const (
	openSite   = "aaaaaaaaaaaaaaaaaaaaaaaaaa" // served, trusted, with a 404.html
	shopSite   = "bbbbbbbbbbbbbbbbbbbbbbbbbb" // served below www.example.com/shop, untrusted
	closedSite = "cccccccccccccccccccccccccc" // authz refuses it; its folder is there
	trustedApp = "dddddddddddddddddddddddddd" // a trusted container
	freeApp    = "eeeeeeeeeeeeeeeeeeeeeeeeee" // an untrusted container
	// Labels of further addresses: no site's id, and no folder's name.
	appLabel     = "ffffffffffffffffffffffffff"
	freeAppLabel = "gggggggggggggggggggggggggg"
)

// rig is a generated Caddyfile in Caddy's own code: the public port and the
// cluster's intake, in front of an authz, a backend and an app that this
// test plays.
type rig struct {
	servers map[string]string // "public" and "intake" → base URL
	app     string            // the app's address, an upstream authz may name

	mu     sync.Mutex
	answer func(r *http.Request) (int, http.Header) // authz's answer
	hits   []string                                 // what the backend and the app were asked
}

// newRig runs the golden cluster-httponly: every kind of route (the path
// views, the generated addresses, the custom domains), each on both ports.
// Only the addresses of its neighbours and its data folder are replaced.
func newRig(t *testing.T) *rig {
	t.Helper()
	dir := goldens(t)
	if dir == "" {
		t.Skipf("the module was copied alone: no ../../internal/caddygen and no %s", goldensEnv)
	}
	body, err := os.ReadFile(filepath.Join(dir, "cluster-httponly.caddyfile"))
	if err != nil {
		t.Fatalf("the golden: %v", err)
	}
	r := &rig{servers: map[string]string{}, answer: likeAuthz(nil)}
	addr := func(h http.HandlerFunc) string {
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		return strings.TrimPrefix(srv.URL, "http://")
	}
	authz := addr(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		answer := r.answer
		r.mu.Unlock()
		status, h := answer(req)
		maps.Copy(w.Header(), h)
		w.WriteHeader(status)
		io.WriteString(w, "the gate's page")
	})
	records := func(name string) http.HandlerFunc {
		return func(w http.ResponseWriter, req *http.Request) {
			r.mu.Lock()
			r.hits = append(r.hits, name+" "+req.URL.Path)
			r.mu.Unlock()
			w.Header().Set("Content-Type", "text/plain")
			if req.URL.Path == "/_sitebin/not-found" {
				w.WriteHeader(http.StatusNotFound)
			}
			io.WriteString(w, "the "+name+"'s answer")
		}
	}
	backend := addr(records("backend"))
	r.app = addr(records("app"))

	data := filepath.ToSlash(t.TempDir())
	for name, content := range map[string]string{
		openSite + "/files/index.html":         "open's page",
		openSite + "/files/docs/index.html":    "open's docs",
		openSite + "/files/404.html":           "open's not-found page",
		openSite + "/files/.sitebin-trusted":   "",
		shopSite + "/files/index.html":         "shop's page",
		closedSite + "/files/index.html":       "closed's page",
		closedSite + "/files/404.html":         "closed's not-found page",
		trustedApp + "/files/compose.yaml":     "app's secret",
		trustedApp + "/files/.sitebin-trusted": "",
		freeApp + "/files/compose.yaml":        "free app's secret",
	} {
		p := filepath.Join(data, "sites", filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	t.Setenv("SITEBIN_STORAGE_TOKEN", "a-token")
	text := strings.NewReplacer("127.0.0.1:9000", authz, "127.0.0.1:8080", backend, " /data/", " "+data+"/").Replace(string(body))
	out, _, err := caddyfile.Adapter{ServerType: httpcaddyfile.ServerType{}}.Adapt([]byte(text), map[string]any{"filename": "Caddyfile"})
	if err != nil {
		t.Fatalf("Caddy refuses the Caddyfile: %v", err)
	}
	var cfg caddy.Config
	if err := json.Unmarshal(out, &cfg); err != nil {
		t.Fatal(err)
	}
	ctx, err := caddy.ProvisionContext(&cfg)
	if err != nil {
		t.Fatalf("Caddy cannot load the Caddyfile: %v", err)
	}
	app, err := ctx.App("http")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range app.(*caddyhttp.App).Servers {
		name := map[bool]string{true: "intake", false: "public"}[strings.Contains(strings.Join(s.Listen, " "), ":8480")]
		srv := httptest.NewServer(s)
		t.Cleanup(srv.Close)
		r.servers[name] = srv.URL
	}
	if len(r.servers) != 2 {
		t.Fatalf("servers %v, want the public one and the intake", r.servers)
	}
	return r
}

// likeAuthz answers as Sitebin's authz does for the rig's sites, by the host
// and path Caddy names and, for a path view, by the id Caddy names. extra is
// added to every 200.
func likeAuthz(extra http.Header) func(*http.Request) (int, http.Header) {
	return func(r *http.Request) (int, http.Header) {
		app := http.Header{}
		file := func(id string) (int, http.Header) {
			h := http.Header{"X-Sitebin-Site": {id}, "X-Sitebin-Notfound": {"/404.html"}, "X-Sitebin-Cache": {"no-cache"}}
			maps.Copy(h, extra)
			return 200, h
		}
		if id := r.Header.Get("X-Sitebin-View"); id != "" {
			status, h := file(id)
			h.Del("X-Sitebin-Site") // a path view's folder is the id's
			if id == closedSite {
				return 401, http.Header{}
			}
			return status, h
		}
		label, _ := strings.CutSuffix(r.Header.Get("X-Forwarded-Host"), ".sitebin.example")
		switch label {
		case openSite:
			return file(openSite)
		case trustedApp, appLabel:
			app.Set("X-Sitebin-Site", trustedApp)
		case freeApp, freeAppLabel:
			app.Set("X-Sitebin-Site", freeApp)
		case "www.example.com":
			if strings.HasPrefix(r.Header.Get("X-Forwarded-Uri"), "/shop/") {
				status, h := file(shopSite)
				h.Set("X-Sitebin-Strip", "/shop")
				return status, h
			}
			return file(openSite)
		default:
			return 401, http.Header{"Content-Type": {"text/html"}}
		}
		app.Set("X-Sitebin-Upstream", "") // the test names the app's address
		return 200, app
	}
}

// answers makes authz answer with f, an app's upstream filled in.
func (r *rig) answers(f func(*http.Request) (int, http.Header)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.answer = func(req *http.Request) (int, http.Header) {
		status, h := f(req)
		if _, ok := h["X-Sitebin-Upstream"]; ok {
			h.Set("X-Sitebin-Upstream", r.app)
		}
		return status, h
	}
}

// asked are the requests the backend and the app got since the last call.
func (r *rig) asked() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.hits
	r.hits = nil
	return out
}

type visited struct {
	status int
	header http.Header
	body   string
}

// visit asks a server of the rig as a visitor would, following no redirect.
func (r *rig) visit(t *testing.T, server, host, target string, header http.Header) visited {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, r.servers[server]+target, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = host
	for k, vv := range header {
		req.Header[k] = vv // the client's own spelling
	}
	res, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	res.Header.Del("Date")
	return visited{res.StatusCode, res.Header, string(body)}
}

// contentRoutes is a page of every route that serves a site's content.
var contentRoutes = []struct {
	name, host, target string
	status             int
	body               string
}{
	{"a generated address", openSite + ".sitebin.example", "/", 200, "open's page"},
	{"a folder of a generated address", openSite + ".sitebin.example", "/docs/", 200, "open's docs"},
	{"a folder without its slash", openSite + ".sitebin.example", "/docs", 308, "<a href=\"/docs/\">Permanent Redirect</a>.\n\n"},
	{"a missing file of a generated address", openSite + ".sitebin.example", "/nothing", 404, "open's not-found page"},
	{"an app's own address", trustedApp + ".sitebin.example", "/", 200, "the app's answer"},
	{"an app's further address", appLabel + ".sitebin.example", "/", 200, "the app's answer"},
	{"a custom domain", "www.example.com", "/", 200, "open's page"},
	{"a missing file of a custom domain", "www.example.com", "/nothing", 404, "open's not-found page"},
	{"a custom domain with a path", "www.example.com", "/shop/", 200, "shop's page"},
	{"a path view", "sitebin.example", "/v/" + openSite + "/", 200, "open's page"},
	{"a missing file of a path view", "sitebin.example", "/v/" + openSite + "/nothing", 404, "open's not-found page"},
}

// The folder a request is served from is authz's answer, and nothing a
// client sends changes it: with a forged X-Sitebin-Site, or a forged copy of
// any other header authz answers with, every content route sends what it
// sends without, to the byte and to the header. Caddy's own code runs the
// generated Caddyfile here, on the public port and on the intake.
func TestAClientCannotNameTheFolder(t *testing.T) {
	r := newRig(t)
	r.answers(likeAuthz(nil))
	forged := map[string]http.Header{
		"another site's folder":         {"X-Sitebin-Site": {closedSite}},
		"it in lower case":              {"x-sitebin-site": {closedSite}},
		"it twice":                      {"X-Sitebin-Site": {closedSite, shopSite}},
		"a folder above the sites":      {"X-Sitebin-Site": {".."}},
		"no folder":                     {"X-Sitebin-Site": {""}},
		"the header dropped by the hop": {"X-Sitebin-Site": {closedSite}, "Connection": {"X-Sitebin-Site"}},
		"every header authz answers with": {
			"X-Sitebin-Site": {closedSite}, "X-Sitebin-View": {closedSite}, "X-Sitebin-Strip": {"/docs"},
			"X-Sitebin-Mount": {"/docs"}, "X-Sitebin-Notfound": {"/index.html"}, "X-Sitebin-Type": {"text/evil"},
			"X-Sitebin-Cache": {"public, max-age=31536000"}, "X-Sitebin-Upstream": {r.app},
			"X-Sitebin-Canonical": {"https://evil.test/"},
		},
	}
	for _, server := range []string{"public", "intake"} {
		for _, route := range contentRoutes {
			want := r.visit(t, server, route.host, route.target, nil)
			wantAsked := r.asked()
			if want.status != route.status || want.body != route.body {
				t.Errorf("%s, %s: %d %q, want %d %q", server, route.name, want.status, want.body, route.status, route.body)
				continue
			}
			for name, h := range forged {
				got := r.visit(t, server, route.host, route.target, h)
				if asked := r.asked(); !slices.Equal(asked, wantAsked) {
					t.Errorf("%s, %s, a client sends %s: %v was asked, without it %v", server, route.name, name, asked, wantAsked)
				}
				if got.status != want.status || got.body != want.body {
					t.Errorf("%s, %s, a client sends %s: %d %q, without it %d %q", server, route.name, name, got.status, got.body, want.status, want.body)
				}
				if !maps.EqualFunc(got.header, want.header, slices.Equal) {
					t.Errorf("%s, %s, a client sends %s: headers\n%v\nwithout it\n%v", server, route.name, name, got.header, want.header)
				}
			}
		}
	}
}

// A request authz refuses is answered with authz's page and nothing else: a
// folder the client names is never opened, whether it is another site's or
// the refused one's own. An authz that breaks off without an answer opens
// none either, nor does one that admits a request and names no folder, which
// Sitebin's never does.
func TestARefusedRequestOpensNoFolder(t *testing.T) {
	r := newRig(t)
	places := []struct{ name, host, target string }{
		{"a generated address", closedSite + ".sitebin.example", "/"},
		{"a missing file", closedSite + ".sitebin.example", "/nothing"},
		{"a further address", appLabel + ".sitebin.example", "/"},
		{"a custom domain", "closed.example.com", "/"},
		{"a custom domain with a path", "closed.example.com", "/shop/"},
		{"a path view", "sitebin.example", "/v/" + closedSite + "/"},
	}
	names := []http.Header{
		{},
		{"X-Sitebin-Site": {openSite}},
		{"X-Sitebin-Site": {closedSite}},
		{"X-Sitebin-Site": {closedSite}, "X-Sitebin-Notfound": {"/index.html"}, "X-Sitebin-Upstream": {r.app}, "X-Sitebin-View": {openSite}},
	}
	for _, server := range []string{"public", "intake"} {
		for _, p := range places {
			for _, h := range names {
				for _, status := range []int{301, 401, 403, 404, 410, 503} {
					r.answers(func(*http.Request) (int, http.Header) { return status, http.Header{} })
					got := r.visit(t, server, p.host, p.target, h)
					if got.status != status || got.body != "the gate's page" {
						t.Errorf("%s, %s, authz says %d, a client sends %v: %d %q", server, p.name, status, h, got.status, got.body)
					}
					if asked := r.asked(); len(asked) != 0 {
						t.Errorf("%s, %s, authz says %d, a client sends %v: %v was asked", server, p.name, status, h, asked)
					}
				}
				r.answers(func(*http.Request) (int, http.Header) { panic(http.ErrAbortHandler) })
				if got := r.visit(t, server, p.host, p.target, h); got.status != 502 || got.body != "" {
					t.Errorf("%s, %s, authz breaks off, a client sends %v: %d %q, want an empty 502", server, p.name, h, got.status, got.body)
				}
				if strings.HasPrefix(p.target, "/v/") {
					continue // its folder is the id both Caddy and authz read
				}
				r.answers(func(*http.Request) (int, http.Header) { return 200, http.Header{} })
				if got := r.visit(t, server, p.host, p.target, h); got.status != 404 || got.body != "the backend's answer" {
					t.Errorf("%s, %s, authz names no folder, a client sends %v: %d %q, want Sitebin's not-found page", server, p.name, h, got.status, got.body)
				}
				r.asked()
			}
		}
	}
}

// Every address of an app gets the security headers of its site's trust
// state. A further address's label is no site's id: when the folder came
// from the label, no trust marker was found there, and a trusted app's
// further addresses sent the untrusted policy, which stops every form and
// every request to another host.
func TestEveryAddressOfAnAppGetsItsTrustState(t *testing.T) {
	r := newRig(t)
	r.answers(likeAuthz(nil))
	const strict = "form-action 'none'"
	for _, server := range []string{"public", "intake"} {
		for _, site := range []struct {
			name, own, further string
			strict             bool
		}{
			{"a trusted app", trustedApp, appLabel, false},
			{"an untrusted app", freeApp, freeAppLabel, true},
		} {
			own := r.visit(t, server, site.own+".sitebin.example", "/", nil)
			further := r.visit(t, server, site.further+".sitebin.example", "/", nil)
			csp := own.header.Get("Content-Security-Policy")
			if own.status != 200 || csp == "" || strings.Contains(csp, strict) != site.strict {
				t.Errorf("%s, %s, its own address: %d, policy %q", server, site.name, own.status, csp)
			}
			if !maps.EqualFunc(own.header, further.header, slices.Equal) {
				t.Errorf("%s, %s: its further address sends\n%v\nits own\n%v", server, site.name, further.header, own.header)
			}
		}
	}
}

// Where authz names the address a page is a version of, the page says so in
// a Link header: on a 2xx alone, never on a not-found page, a redirect or a
// path view, and never because a client sent the name.
func TestACanonicalAddressIsAuthzsToName(t *testing.T) {
	r := newRig(t)
	const canonical = "https://www.example.com/docs/%C3%BCber"
	for _, server := range []string{"public", "intake"} {
		for _, named := range []bool{true, false} {
			var extra http.Header
			if named {
				extra = http.Header{"X-Sitebin-Canonical": {canonical}}
			}
			r.answers(likeAuthz(extra))
			for _, route := range contentRoutes {
				var want []string
				if named && route.status == 200 && !strings.HasPrefix(route.target, "/v/") && !strings.HasPrefix(route.name, "an app") {
					want = []string{"<" + canonical + `>; rel="canonical"`}
				}
				got := r.visit(t, server, route.host, route.target, http.Header{"X-Sitebin-Canonical": {"https://evil.test/"}})
				if got.status != route.status || !slices.Equal(got.header.Values("Link"), want) {
					t.Errorf("%s, %s, named %v: %d with Link %q, want %d with %q", server, route.name, named, got.status, got.header.Values("Link"), route.status, want)
				}
			}
		}
	}
}
