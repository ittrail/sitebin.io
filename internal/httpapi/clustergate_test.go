package httpapi

import (
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/auth"
	"github.com/ittrail/sitebin.io/internal/config"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/storetest"
)

// The serving gate of a cluster node, driven by a fake node.

// fakeNode is the cluster node the gate asks: the writer or a follower, in
// rotation or not, and the sites it does not serve. Every answer
// may change while a test runs, as the real node's do.
type fakeNode struct {
	follower, inRotation atomic.Bool
	mu                   sync.Mutex
	notServed            map[string]bool
	servesAsked          atomic.Int32
}

func newFakeNode(follower, inRotation bool) *fakeNode {
	n := &fakeNode{notServed: map[string]bool{}}
	n.follower.Store(follower)
	n.inRotation.Store(inRotation)
	return n
}

func (n *fakeNode) Follower() bool   { return n.follower.Load() }
func (n *fakeNode) InRotation() bool { return n.inRotation.Load() }

func (n *fakeNode) Serves(viewID string) bool {
	n.servesAsked.Add(1)
	n.mu.Lock()
	defer n.mu.Unlock()
	return !n.notServed[viewID]
}

// refuse makes the node serve the site, or not.
func (n *fakeNode) refuse(viewID string, refused bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.notServed[viewID] = refused
}

// isUnavailable fails the test unless w is the gate's refusal: a 503 to
// retry in 30 seconds, never cached, that says nothing about the cluster.
func isUnavailable(t *testing.T, what string, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "30" || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("%s = %d Retry-After %q Cache-Control %q, want the gate's 503", what, w.Code, w.Header().Get("Retry-After"), w.Header().Get("Cache-Control"))
		return
	}
	body := w.Body.String()
	if !strings.Contains(body, "Temporarily unavailable") || !strings.Contains(body, "Try again in a moment.") {
		t.Errorf("%s: not the gate's page:\n%s", what, body)
	}
	for _, word := range []string{"cluster", "follower", "writer", "rotation"} {
		if strings.Contains(strings.ToLower(body), word) {
			t.Errorf("%s: the page names the %s:\n%s", what, word, body)
		}
	}
}

// routeReq is a request to the public handler on host.
func routeReq(method, host, target, body string, hdr map[string]string) *http.Request {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Host = host
	if method == http.MethodPost {
		req.Header.Set("Content-Type", urlenc)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	return req
}

// unlockAt posts the view-password form on host from ip.
func unlockAt(t *testing.T, e *env, host, password, ip string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := routeReq("POST", host, "/_sitebin/unlock", "password="+password+"&redirect=%2F", hdr)
	req.Header.Set("X-Forwarded-For", ip)
	return e.public(t, req)
}

// clusterEnv is an instance with a view domain of its own (so it has an
// apex) and an abuse contact (so security.txt answers), a protected file
// site attached at m.at/demos/k1 and an open one at m.at.
func clusterEnv(t *testing.T) (e *env, open, prot *store.Site) {
	t.Helper()
	ext.Register(&fakeProvider{domainsOK: true})
	t.Cleanup(ext.Reset)
	e = newEnv(t, map[string]string{
		"SITEBIN_VIEW_DOMAIN":   "sites.example",
		"SITEBIN_ABUSE_CONTACT": "abuse@sitebin.example",
	})
	open = e.ownedSite(t, "", map[string]string{"index.html": "open"}, "m.at")
	prot = e.ownedSite(t, "", map[string]string{"index.html": "secret"}, "m.at/demos/k1")
	if err := e.st.Update(prot, func(m *store.Meta) error {
		m.ViewPasswordProtected, m.ViewPasswordHash = true, auth.HashPassword("sesame")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return e, open, prot
}

// With no node set — the community build, and every single instance — both
// gates hand back the very handler they wrap, and every route answers as it
// always did.
func TestGateSingleInstanceUnchanged(t *testing.T) {
	e, open, prot := clusterEnv(t)
	mux := http.NewServeMux()
	if h := e.api.gatePublic(mux); h != http.Handler(mux) {
		t.Fatalf("gatePublic without a node wrapped the handler: %T", h)
	}
	if h := e.api.gateInternal(mux); h != http.Handler(mux) {
		t.Fatalf("gateInternal without a node wrapped the handler: %T", h)
	}

	openHost := open.ViewID + "." + e.cfg.ViewDomain
	protHost := prot.ViewID + "." + e.cfg.ViewDomain
	for _, c := range []struct {
		name     string
		internal bool
		req      *http.Request
		want     int
	}{
		{"the landing page", false, routeReq("GET", "sitebin.example", "/", "", nil), 200},
		{"a create", false, routeReq("POST", "sitebin.example", "/api/sites", "", nil), 201},
		{"embed.js on a site", false, routeReq("GET", openHost, "/_sitebin/embed.js", "", nil), 200},
		{"a CSP report", false, routeReq("POST", openHost, "/_sitebin/csp-report", "{}", map[string]string{"Content-Type": "application/csp-report"}), 204},
		{"the view apex", false, routeReq("GET", "sites.example", "/", "", nil), 200},
		{"the unlock", false, routeReq("POST", protHost, "/_sitebin/unlock", "password=sesame&redirect=%2F", nil), 303},
		{"authz", true, authzReq(openHost, "/", ""), 200},
		{"tls-check", true, httptest.NewRequest("GET", "/internal/tls-check?domain=m.at", nil), 200},
		{"health", true, httptest.NewRequest("GET", "/internal/health", nil), 200},
	} {
		var w *httptest.ResponseRecorder
		if c.internal {
			w = e.internal(t, c.req)
		} else {
			w = e.public(t, c.req)
		}
		if w.Code != c.want || w.Header().Get("Retry-After") != "" {
			t.Errorf("%s = %d (Retry-After %q), want %d", c.name, w.Code, w.Header().Get("Retry-After"), c.want)
		}
	}
}

// A node out of rotation — the writer or a follower — answers no public
// request: not the base domain, not a site's own routes, not Caddy's authz.
// Only the healthcheck passes, and tls-check refuses issuance.
func TestGateNotInRotation(t *testing.T) {
	// No "=" in a subtest's name: it ends up in t.TempDir(), and the
	// store's junction fallback on Windows (cmd's mklink) splits on it.
	for _, role := range []string{"writer", "follower"} {
		follower := role == "follower"
		t.Run(role, func(t *testing.T) {
			e, open, _ := clusterEnv(t)
			node := newFakeNode(follower, false)
			e.api.SetCluster(node)
			host := open.ViewID + "." + e.cfg.ViewDomain

			isUnavailable(t, "GET /", e.public(t, routeReq("GET", "sitebin.example", "/", "", nil)))
			isUnavailable(t, "POST /api/sites", e.public(t, routeReq("POST", "sitebin.example", "/api/sites", "", nil)))
			isUnavailable(t, "a site's embed.js", e.public(t, routeReq("GET", host, "/_sitebin/embed.js", "", nil)))
			isUnavailable(t, "the view apex", e.public(t, routeReq("GET", "sites.example", "/", "", nil)))
			isUnavailable(t, "authz", e.internal(t, authzReq(host, "/", "")))
			// Every shape the internal mux sends to authz: the gate keys on
			// the decoded path, which is the mux's.
			head := authzReq(host, "/", "")
			head.Method = http.MethodHead
			isUnavailable(t, "HEAD authz", e.internal(t, head))
			enc := authzReq(host, "/", "")
			enc.URL, _ = enc.URL.Parse("/internal/auth%7a")
			isUnavailable(t, "authz with an encoded path", e.internal(t, enc))
			if w := e.internal(t, httptest.NewRequest("GET", "/internal/health", nil)); w.Code != 200 {
				t.Errorf("health = %d, want 200", w.Code)
			}
			if w := e.internal(t, httptest.NewRequest("GET", "/internal/tls-check?domain=m.at", nil)); w.Code != 403 {
				t.Errorf("tls-check = %d, want 403", w.Code)
			}

			// The node's answer is asked per request: back in rotation, the
			// same handlers serve again.
			node.inRotation.Store(true)
			if w := e.internal(t, authzReq(host, "/", "")); w.Code != 200 {
				t.Errorf("authz back in rotation = %d", w.Code)
			}
			if w := e.internal(t, httptest.NewRequest("GET", "/internal/tls-check?domain=m.at", nil)); w.Code != 200 {
				t.Errorf("tls-check back in rotation = %d", w.Code)
			}
			if w := e.public(t, routeReq("GET", host, "/_sitebin/embed.js", "", nil)); w.Code != 200 {
				t.Errorf("embed.js back in rotation = %d", w.Code)
			}
		})
	}
}

// A follower in rotation answers a site's own static routes, its not-found
// page, the view-password unlock and the view apex,
// exactly as a single instance does; everything else is the
// writer's and refused.
func TestFollowerServesOnlyLocalRoutes(t *testing.T) {
	e, open, prot := clusterEnv(t)
	openHost := open.ViewID + "." + e.cfg.ViewDomain
	protHost := prot.ViewID + "." + e.cfg.ViewDomain
	mount := mounted("/demos/k1")

	type route struct {
		name string
		req  func() *http.Request
	}
	get := func(host, target string) func() *http.Request {
		return func() *http.Request { return routeReq("GET", host, target, "", nil) }
	}
	local := []route{
		{"embed.js", get(openHost, "/_sitebin/embed.js")},
		{"HEAD embed.js", func() *http.Request { return routeReq("HEAD", openHost, "/_sitebin/embed.js", "", nil) }},
		{"qrcode.min.js", get(openHost, "/_sitebin/qrcode.min.js")},
		{"altcha.js", get(openHost, "/_sitebin/altcha.js")},
		{"analytics.js", get(openHost, "/_sitebin/analytics.js")},
		{"not-found", get(openHost, "/_sitebin/not-found")},
		{"an asset", get(openHost, "/_sitebin/assets/static/app.css")},
		{"embed.js on a custom domain", get("m.at", "/_sitebin/embed.js")},
		{"the unlock", func() *http.Request {
			return routeReq("POST", protHost, "/_sitebin/unlock", "password=sesame&redirect=%2F", nil)
		}},
		{"a wrong unlock", func() *http.Request {
			return routeReq("POST", protHost, "/_sitebin/unlock", "password=nope&redirect=%2F", nil)
		}},
		// Caddy hands <mount>/_sitebin/* to the backend with the mount
		// stripped and named in X-Sitebin-Mount (authz below), so the
		// backend sees the path a root route has.
		{"the unlock under a path", func() *http.Request {
			return routeReq("POST", "m.at", "/_sitebin/unlock", "password=sesame&redirect=%2Fdemos%2Fk1%2F", mount)
		}},
		// The view apex and its www, any path and any method:
		// viewApexGuard answers them all from configuration, the info page,
		// security.txt or its 404, and none reaches the mux — not even a
		// /_sitebin/ route.
		{"the view apex", get("sites.example", "/")},
		{"the view apex's www", get("www.sites.example", "/")},
		{"the view apex's security.txt", get("sites.example", securityTxtPath)},
		{"HEAD of the view apex", func() *http.Request { return routeReq("HEAD", "sites.example", "/", "", nil) }},
		{"a view apex page", get("sites.example", "/about")},
		{"a POST to the view apex", func() *http.Request { return routeReq("POST", "sites.example", "/", "", nil) }},
		{"the API on the view apex's www", get("www.sites.example", "/api/sites/"+open.EditID)},
		{"a create on the view apex", func() *http.Request { return routeReq("POST", "sites.example", "/api/sites", "", nil) }},
		{"a create on the view apex with a port", func() *http.Request {
			return routeReq("POST", "sites.example:443", "/api/sites", "", nil)
		}},
		{"a form submission on the view apex", func() *http.Request {
			return routeReq("POST", "SITES.example", "/_sitebin/forms/k1", "name=a", nil)
		}},
	}
	notLocal := []route{
		{"a CSP report", func() *http.Request {
			return routeReq("POST", openHost, "/_sitebin/csp-report", "{}", map[string]string{"Content-Type": "application/csp-report"})
		}},
		{"the analytics beacon", func() *http.Request {
			return routeReq("POST", openHost, "/_sitebin/analytics/send", "{}", map[string]string{"Content-Type": "text/plain"})
		}},
		{"the opt-out page", get(openHost, "/_sitebin/analytics/opt-out")},
		{"the opt-out", func() *http.Request {
			return routeReq("POST", openHost, "/_sitebin/analytics/opt-out", "action=out", nil)
		}},
		{"a form submission", func() *http.Request {
			return routeReq("POST", openHost, "/_sitebin/forms/k1", "name=a", nil)
		}},
		{"a form submission under a path", func() *http.Request {
			return routeReq("POST", "m.at", "/_sitebin/forms/k1", "name=a", mount)
		}},
		{"a form's challenge", get(openHost, "/_sitebin/forms/k1/challenge")},
		{"a form's thanks", get(openHost, "/_sitebin/forms/k1/thanks")},
		{"a local route by another method", func() *http.Request {
			return routeReq("POST", openHost, "/_sitebin/embed.js", "", nil)
		}},
		{"an unknown /_sitebin/ route", get(openHost, "/_sitebin/nothing")},
		{"a site host's root", get(openHost, "/")},
		{"the API on a site host", get(openHost, "/api/sites/"+open.EditID)},
		// With a trailing dot the apex is not the guard's (it answers only
		// the exact host), so the request would reach the app's mux: on a
		// single instance this create answers 201.
		{"a create on the view apex with a trailing dot", func() *http.Request {
			return routeReq("POST", "sites.example.", "/api/sites", "", nil)
		}},
		{"the view apex's www with a trailing dot", get("www.sites.example.", "/")},
		{"the landing page", get("sitebin.example", "/")},
		{"the landing page with a port", get("SITEBIN.example:443", "/")},
		{"the landing page with a trailing dot", get("sitebin.example.", "/")},
		{"a create", func() *http.Request { return routeReq("POST", "sitebin.example", "/api/sites", "", nil) }},
		{"the edit page", get("sitebin.example", "/e/"+open.EditID)},
		{"the API", get("sitebin.example", "/api/sites/"+open.EditID)},
		{"WebDAV", func() *http.Request { return routeReq("PROPFIND", "sitebin.example", "/dav/"+open.EditID+"/", "", nil) }},
		{"the account status", get("sitebin.example", "/account/status")},
		{"a recipient's confirmation", get("sitebin.example", "/forms/confirm?t=x")},
		{"the base domain's security.txt", get("sitebin.example", securityTxtPath)},
		{"embed.js on the base domain", get("sitebin.example", "/_sitebin/embed.js")},
		{"a path view's unlock", func() *http.Request {
			return routeReq("POST", "sitebin.example", "/_sitebin/unlock", "password=sesame&redirect=%2F&site="+prot.ViewID, nil)
		}},
	}

	// What a single instance answers, before the node is set.
	type answer struct {
		code    int
		ctype   string
		body    string
		cookies []string
	}
	answerOf := func(w *httptest.ResponseRecorder) answer {
		a := answer{code: w.Code, ctype: w.Header().Get("Content-Type"), body: w.Body.String()}
		for _, c := range w.Result().Cookies() {
			a.cookies = append(a.cookies, c.Name+" "+c.Path)
		}
		return a
	}
	single := make([]answer, len(local))
	for i, r := range local {
		single[i] = answerOf(e.public(t, r.req()))
		if single[i].code == 503 {
			t.Fatalf("%s on a single instance = 503", r.name)
		}
	}

	e.api.SetCluster(newFakeNode(true, true))
	// The store's follower mode stays off, so a write any route made would
	// land and show in the snapshot: a follower's local routes write nothing.
	before := storetest.Take(t, e.st.Root(), storetest.Options{})
	for i, r := range local {
		got := answerOf(e.public(t, r.req()))
		if got.code != single[i].code || got.ctype != single[i].ctype || got.body != single[i].body || !slices.Equal(got.cookies, single[i].cookies) {
			t.Errorf("%s on a follower = %d %q %v, a single instance answers %d %q %v", r.name, got.code, got.ctype, got.cookies, single[i].code, single[i].ctype, single[i].cookies)
		}
	}
	for _, r := range notLocal {
		isUnavailable(t, r.name, e.public(t, r.req()))
	}
	if diff := storetest.Diff(before, storetest.Take(t, e.st.Root(), storetest.Options{})); len(diff) != 0 {
		t.Errorf("a follower's routes changed the data dir:\n%s", strings.Join(diff, "\n"))
	}

	// Caddy's own questions: authz serves content (and sends a mounted
	// /_sitebin/ route to the backend as above), but no path view, which is
	// the base domain's; the operator's import is the writer's.
	if w := e.internal(t, authzReq(openHost, "/", "")); w.Code != 200 {
		t.Errorf("authz on a follower = %d", w.Code)
	}
	pv := authzReq("sitebin.example", "/v/"+open.ViewID+"/", "")
	pv.Header.Set("X-Sitebin-View", open.ViewID)
	isUnavailable(t, "authz of a path view", e.internal(t, pv))
	if w := e.internal(t, authzReq("m.at", "/demos/k1/_sitebin/unlock", "")); w.Code != 200 || hdr(w, upstreamHeader) != publicBackend || hdr(w, stripHeader) != "/demos/k1" || hdr(w, mountHeader) != "/demos/k1" {
		t.Errorf("authz of a mounted unlock = %d upstream=%q strip=%q mount=%q", w.Code, hdr(w, upstreamHeader), hdr(w, stripHeader), hdr(w, mountHeader))
	}
	imp := httptest.NewRequest("POST", "/internal/analytics/import", strings.NewReader(""))
	imp.RemoteAddr = "127.0.0.1:5000"
	isUnavailable(t, "the analytics import", e.internal(t, imp))
}

// On a follower the unlock checks the replicated hash, signs with the
// replicated secret and counts attempts in this node's limiters — and writes
// nothing at all.
func TestFollowerUnlocksLocally(t *testing.T) {
	run := func(t *testing.T, follower bool) []int {
		e := newEnv(t, map[string]string{"SITEBIN_RATE_AUTH_PER_5MIN": "2"})
		c := e.createSite(t, map[string]string{"view_password": "sesame"}, map[string]string{"index.html": "secret"})
		host := c.ID + "." + e.cfg.ViewDomain
		var before storetest.Snapshot
		if follower {
			// The store's own follower mode stays off: a write any of these
			// requests made would land and show in the snapshot, so the
			// proof is the handlers', not the store's backstop.
			e.api.SetCluster(newFakeNode(true, true))
			before = storetest.Take(t, e.st.Root(), storetest.Options{})
		}
		var codes []int
		w := unlockAt(t, e, host, "sesame", "198.51.100.1", nil)
		codes = append(codes, w.Code)
		cookies := w.Result().Cookies()
		if len(cookies) != 1 || cookies[0].Name != viewCookieName {
			t.Fatalf("unlock cookies = %+v", cookies)
		}
		// authz admits the cookie; a page view is not counted on a follower.
		req := authzReq(host, "/", cookies[0].Name+"="+cookies[0].Value)
		req.Header.Set("Accept", "text/html")
		codes = append(codes, e.internal(t, req).Code)
		for range 3 {
			codes = append(codes, unlockAt(t, e, host, "nope", "198.51.100.2", nil).Code)
		}
		if follower {
			if diff := storetest.Diff(before, storetest.Take(t, e.st.Root(), storetest.Options{})); len(diff) != 0 {
				t.Errorf("the follower's unlock changed the data dir:\n%s", strings.Join(diff, "\n"))
			}
		}
		return codes
	}
	single, follower := run(t, false), run(t, true)
	if want := []int{303, 200, 401, 401, 429}; !slices.Equal(single, want) {
		t.Fatalf("single instance = %v, want %v", single, want)
	}
	if !slices.Equal(follower, single) {
		t.Fatalf("follower = %v, single instance = %v", follower, single)
	}
}

// Every /_sitebin/ route server.go registers is classified for a follower:
// answered locally (followerLocalRoutes) or not (this test's notLocal).
func TestFollowerRouteTableComplete(t *testing.T) {
	notLocal := []string{
		"POST /_sitebin/csp-report",
		"POST /_sitebin/forms/{key}",
		"GET /_sitebin/forms/{key}/challenge",
		"GET /_sitebin/forms/{key}/thanks",
		"POST /_sitebin/analytics/send",
		"GET /_sitebin/analytics/opt-out",
		"POST /_sitebin/analytics/opt-out",
	}
	// Patterns server.go computes, each named by its source text: none is
	// under /_sitebin/.
	computed := map[string]string{
		`"GET "+securityTxtPath`: "security.txt: the base domain and the view apex",
		`pattern`:                "the provider's routes, on the base domain",
	}

	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "server.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatal(err)
	}
	var registered []string
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) == 0 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || (sel.Sel.Name != "HandleFunc" && sel.Sel.Name != "Handle") {
			return true
		}
		if x, ok := sel.X.(*ast.Ident); !ok || x.Name != "mux" {
			return true
		}
		arg := call.Args[0]
		lit, ok := arg.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			text := string(src[fset.Position(arg.Pos()).Offset:fset.Position(arg.End()).Offset])
			if _, known := computed[text]; !known {
				t.Errorf("classify %s for a follower: local or not", text)
			}
			return true
		}
		pattern, err := strconv.Unquote(lit.Value)
		if err != nil {
			t.Fatal(err)
		}
		registered = append(registered, pattern)
		return true
	})
	if len(registered) < 50 {
		t.Fatalf("found only %d routes in server.go; the parse is broken", len(registered))
	}
	under := 0
	for _, p := range registered {
		fields := strings.Fields(p)
		if !strings.HasPrefix(fields[len(fields)-1], "/_sitebin/") {
			continue
		}
		under++
		if !slices.Contains(followerLocalRoutes, p) && !slices.Contains(notLocal, p) {
			t.Errorf("classify %s for a follower: local or not", p)
		}
	}
	if under == 0 {
		t.Fatal("no /_sitebin/ route found in server.go")
	}
	// Neither list names a route that is gone.
	for _, p := range append(slices.Clone(followerLocalRoutes), notLocal...) {
		if !slices.Contains(registered, p) {
			t.Errorf("%s is classified but server.go registers no such route", p)
		}
	}
}

// A follower runs no container: authz refuses a container site rather than
// name an upstream, while the writer goes on routing it.
func TestFollowerAuthzContainerNoUpstream(t *testing.T) {
	withContainers(t, &fakeRuntime{})
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"mode": "container"}, nil)
	running(t, e, c.ID, ext.ContainerService{Name: "app", Host: "sb-" + c.ID + "-app", Ports: []int{3000}})
	if err := e.api.SiteService().SyncContainerEndpoints(c.ID, []string{"app:3000"}); err != nil {
		t.Fatal(err)
	}
	host := c.ID + "." + e.cfg.ViewDomain
	want := "sb-" + c.ID + "-app:3000"
	if w := e.internal(t, authzReq(host, "/", "")); w.Code != 200 || hdr(w, upstreamHeader) != want {
		t.Fatalf("single instance: authz = %d upstream %q", w.Code, hdr(w, upstreamHeader))
	}

	node := newFakeNode(true, true)
	e.api.SetCluster(node)
	w := e.internal(t, authzReq(host, "/", ""))
	isUnavailable(t, "a container site on a follower", w)
	if v, ok := w.Header()[upstreamHeader]; ok {
		t.Errorf("a follower named an upstream: %q", v)
	}

	node.follower.Store(false)
	if w := e.internal(t, authzReq(host, "/", "")); w.Code != 200 || hdr(w, upstreamHeader) != want {
		t.Fatalf("the writer: authz = %d upstream %q", w.Code, hdr(w, upstreamHeader))
	}
}

// A follower counts nothing: no view count in stats.json, no page view
// for the analytics recorder.
func TestFollowerCountsNothing(t *testing.T) {
	e, site := collectSite(t)
	collecting(t, e, site, store.Analytics{})
	ctrl := e.ownedSite(t, "", map[string]string{"index.html": "<h1>control</h1>"})
	collecting(t, e, ctrl, store.Analytics{})

	// On a single instance the navigation counts both ways.
	since := time.Now()
	if w := e.internal(t, navReq(viewHost(ctrl), "/")); w.Code != 200 {
		t.Fatalf("control authz = %d", w.Code)
	}
	if recs := analyticsRecords(t, e, ctrl, since); len(recs) != 1 {
		t.Fatalf("control records = %+v, want 1", recs)
	}
	if _, err := os.Stat(filepath.Join(ctrl.Dir(), "stats.json")); err != nil {
		t.Fatalf("control stats.json: %v", err)
	}

	e.api.SetCluster(newFakeNode(true, true))
	before := storetest.Take(t, e.st.Root(), storetest.Options{})
	if w := e.internal(t, navReq(viewHost(site), "/about.html")); w.Code != 200 {
		t.Fatalf("authz on a follower = %d", w.Code)
	}
	if recs := analyticsRecords(t, e, site, since); len(recs) != 0 { // flushes the recorder
		t.Errorf("a follower recorded %+v", recs)
	}
	if _, err := os.Stat(filepath.Join(site.Dir(), "stats.json")); !os.IsNotExist(err) {
		t.Errorf("stats.json on a follower: %v", err)
	}
	if diff := storetest.Diff(before, storetest.Take(t, e.st.Root(), storetest.Options{})); len(diff) != 0 {
		t.Errorf("a follower's authz changed the data dir:\n%s", strings.Join(diff, "\n"))
	}
}

// The writer switched off refuses an FTP login with the instance's "FTP is
// off" answer, before any password work: its attempts never reach the
// limiter, so the right password logs in at once when it is back.
func TestWriterSwitchedOffRefusesFTPLogin(t *testing.T) {
	e := newEnv(t, map[string]string{"SITEBIN_FTP_ENABLED": "true", "SITEBIN_RATE_AUTH_PER_5MIN": "1"})
	c := e.createSite(t, map[string]string{"ftp": "true"}, map[string]string{"index.html": "x"})
	edit := editIDFrom(t, c.EditURL)
	node := newFakeNode(false, false)
	e.api.SetCluster(node)
	for _, pw := range []string{"wrong", "wrong", c.EditPassword} {
		if _, err := e.api.FTPAuth(edit, pw, "1.2.3.4"); err == nil || err.Error() != "ftp is disabled on this instance" {
			t.Fatalf("FTP login on a writer switched off: %v", err)
		}
	}
	node.inRotation.Store(true)
	if _, err := e.api.FTPAuth(edit, c.EditPassword, "1.2.3.4"); err != nil {
		t.Fatalf("FTP login back in rotation: %v", err)
	}
}

// A path view is the base domain's, and so the writer's: a follower
// refuses it in authz, open or protected, where the
// writer and a single instance serve it.
func TestFollowerRefusesPathViews(t *testing.T) {
	e := newEnv(t, map[string]string{"SITEBIN_VIEW_ACCESS": "both"})
	open := e.createSite(t, nil, map[string]string{"index.html": "open"})
	prot := e.createSite(t, map[string]string{"view_password": "sesame"}, map[string]string{"index.html": "secret"})
	pathView := func(id string) *http.Request {
		req := authzReq("sitebin.example", "/v/"+id+"/", "")
		req.Header.Set("X-Sitebin-View", id)
		return req
	}
	if w := e.internal(t, pathView(open.ID)); w.Code != 200 {
		t.Fatalf("an open path view on a single instance = %d", w.Code)
	}
	if w := e.internal(t, pathView(prot.ID)); w.Code != 401 {
		t.Fatalf("a protected path view on a single instance = %d", w.Code)
	}

	node := newFakeNode(true, true)
	e.api.SetCluster(node)
	isUnavailable(t, "an open path view on a follower", e.internal(t, pathView(open.ID)))
	isUnavailable(t, "a protected path view on a follower", e.internal(t, pathView(prot.ID)))
	// The same site at its own address is content, and served.
	if w := e.internal(t, authzReq(open.ID+"."+e.cfg.ViewDomain, "/", "")); w.Code != 200 {
		t.Errorf("the site's own address on a follower = %d", w.Code)
	}

	node.follower.Store(false)
	if w := e.internal(t, pathView(open.ID)); w.Code != 200 {
		t.Errorf("an open path view on the writer = %d", w.Code)
	}
}

// A follower whose copy of a site keeps failing to apply serves
// that site at no address, and refuses its unlock, with the gate's 503;
// every other site serves on. The writer, which serves its own data, never
// asks; nor does a single instance, which has no node.
func TestFollowerRefusesASiteItCannotApply(t *testing.T) {
	e, open, prot := clusterEnv(t)
	openHost := open.ViewID + "." + e.cfg.ViewDomain
	protHost := prot.ViewID + "." + e.cfg.ViewDomain
	node := newFakeNode(true, true)
	e.api.SetCluster(node)
	node.refuse(prot.ViewID, true)

	isUnavailable(t, "authz of the site's own address", e.internal(t, authzReq(protHost, "/", "")))
	isUnavailable(t, "authz of the site's custom domain", e.internal(t, authzReq("m.at", "/demos/k1/", "")))
	isUnavailable(t, "authz of a mounted route of the site", e.internal(t, authzReq("m.at", "/demos/k1/_sitebin/unlock", "")))
	isUnavailable(t, "the site's unlock", e.public(t, routeReq("POST", protHost, "/_sitebin/unlock", "password=sesame&redirect=%2F", nil)))
	isUnavailable(t, "the site's unlock under its path", e.public(t, routeReq("POST", "m.at", "/_sitebin/unlock", "password=sesame&redirect=%2Fdemos%2Fk1%2F", mounted("/demos/k1"))))
	for _, req := range []*http.Request{authzReq(openHost, "/", ""), authzReq("m.at", "/", "")} {
		if w := e.internal(t, req); w.Code != 200 {
			t.Errorf("another site on the follower = %d", w.Code)
		}
	}

	// Once its unit applies, the site serves again.
	node.refuse(prot.ViewID, false)
	if w := e.internal(t, authzReq(protHost, "/", "")); w.Code != 401 {
		t.Errorf("the site applied again = %d, want its gate's 401", w.Code)
	}
	if w := e.public(t, routeReq("POST", protHost, "/_sitebin/unlock", "password=sesame&redirect=%2F", nil)); w.Code != 303 {
		t.Errorf("its unlock = %d", w.Code)
	}

	// The writer never asks.
	writer := newFakeNode(false, true)
	writer.refuse(prot.ViewID, true)
	e.api.SetCluster(writer)
	if w := e.internal(t, authzReq(protHost, "/", "")); w.Code != 401 {
		t.Errorf("the writer = %d", w.Code)
	}
	if w := e.public(t, routeReq("POST", protHost, "/_sitebin/unlock", "password=sesame&redirect=%2F", nil)); w.Code != 303 {
		t.Errorf("the writer's unlock = %d", w.Code)
	}
	if n := writer.servesAsked.Load(); n != 0 {
		t.Errorf("the writer was asked Serves %d times", n)
	}
}

// followerLocal takes the view apex and its www whole, any method and any
// path, exactly where viewApexGuard does: its own test, viewApexHost, on the
// raw Host. A host the guard does not take for the apex — with a trailing
// dot, www.<base> on a single-domain install — would reach the app's mux,
// so it is local only for one of the local /_sitebin/ routes.
func TestFollowerLocalViewApex(t *testing.T) {
	sub, path := config.ViewSubdomain, config.ViewPath
	for _, c := range []struct {
		base, view, access, method, host, target string
		want                                     bool
	}{
		// A view domain of its own: the apex and its www, any method and
		// path, with the guard's handling of case and port.
		{"sitebin.example", "sites.example", sub, "DELETE", "sites.example", "/x", true},
		{"sitebin.example", "sites.example", sub, "PUT", "WWW.Sites.Example:8443", "/api/sites", true},
		{"sitebin.example", "sites.example", sub, "POST", "sites.example", "/_sitebin/forms/k", true},
		// A trailing dot: the guard does not take it for the apex, so
		// neither does the gate (a create must never reach the mux).
		{"sitebin.example", "sites.example", sub, "POST", "sites.example.", "/api/sites", false},
		{"sitebin.example", "sites.example", sub, "GET", "www.sites.example.", "/", false},
		{"sitebin.example", "sites.example", sub, "POST", "Sites.Example.", "/_sitebin/forms/k", false},
		// A local route stays local on any host but the base domain: its
		// handler answers every host as on a single instance.
		{"sitebin.example", "sites.example", sub, "GET", "sites.example.", "/_sitebin/embed.js", true},
		{"sitebin.example", "sites.example", sub, "GET", "[::1]", "/_sitebin/embed.js", true},
		// Not the apex.
		{"sitebin.example", "sites.example", sub, "GET", "x.sites.example", "/", false},
		{"sitebin.example", "sites.example", sub, "GET", "www.www.sites.example", "/", false},
		{"sitebin.example", "sites.example", sub, "GET", "[::1]:8080", "/", false},
		{"sitebin.example", "sites.example", sub, "POST", "[::1]", "/api/sites", false},
		// The base domain, with a port, upper case or a trailing dot:
		// refused, even for a local route.
		{"sitebin.example", "sites.example", sub, "GET", "sitebin.example", "/", false},
		{"sitebin.example", "sites.example", sub, "GET", "SITEBIN.example.:443", "/_sitebin/embed.js", false},
		// A single-domain install has no apex: www.<base> is none.
		{"sitebin.example", "sitebin.example", sub, "GET", "www.sitebin.example", "/", false},
		{"sitebin.example", "sitebin.example", sub, "POST", "www.sitebin.example", "/api/sites", false},
		// Path views alone: the guard takes no apex whatever the domains (a
		// combination config.Load refuses), and the gate follows it there too.
		{"sitebin.example", "sites.example", path, "GET", "sites.example", "/", false},
		// A base domain that is the view domain's www is the base domain.
		{"www.sites.example", "sites.example", sub, "GET", "www.sites.example", "/", false},
	} {
		a := &API{cfg: config.Config{BaseDomain: c.base, ViewDomain: c.view, ViewAccess: c.access}}
		r := httptest.NewRequest(c.method, c.target, nil)
		r.Host = c.host
		got := a.followerLocal(r)
		if got != c.want {
			t.Errorf("base %s view %s (%s): %s %s%s local = %v, want %v", c.base, c.view, c.access, c.method, c.host, c.target, got, c.want)
		}
		// Off the /_sitebin/ routes, the gate's answer is the guard's.
		if !strings.HasPrefix(c.target, "/_sitebin/") && got != a.viewApexHost(c.host) {
			t.Errorf("base %s view %s (%s): %s %s%s local = %v, but viewApexHost says %v", c.base, c.view, c.access, c.method, c.host, c.target, got, !got)
		}
	}
}
