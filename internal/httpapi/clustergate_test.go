package httpapi

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
// gates hand back the very handler they wrap, every route answers as it
// always did, a client's X-Sitebin-Peer is just a header, and the forward
// listener (which serve() never starts there) refuses.
func TestGateSingleInstanceUnchanged(t *testing.T) {
	e, open, prot := clusterEnv(t)
	mux := http.NewServeMux()
	next := http.NewServeMux()
	if h := e.api.gatePublic(mux, next); h != http.Handler(next) {
		t.Fatalf("gatePublic without a node wrapped the handler: %T", h)
	}
	if h := e.api.gateInternal(mux); h != http.Handler(mux) {
		t.Fatalf("gateInternal without a node wrapped the handler: %T", h)
	}
	rec := httptest.NewRecorder()
	e.api.ForwardHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	isUnavailable(t, "the forward listener", rec)

	openHost := open.ViewID + "." + e.cfg.ViewDomain
	protHost := prot.ViewID + "." + e.cfg.ViewDomain
	for _, c := range []struct {
		name     string
		internal bool
		req      *http.Request
		want     int
	}{
		{"the landing page", false, routeReq("GET", "sitebin.example", "/", "", nil), 200},
		{"the landing page with a peer token", false, routeReq("GET", "sitebin.example", "/", "", map[string]string{ext.PeerTokenHeader: "tok-123"}), 200},
		{"a create", false, routeReq("POST", "sitebin.example", "/api/sites", "", nil), 201},
		{"a create with an empty peer token", false, routeReq("POST", "sitebin.example", "/api/sites", "", map[string]string{ext.PeerTokenHeader: ""}), 201},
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
// Only the healthcheck passes. A follower's tls-check refuses issuance; the
// writer's still answers from its indexes, the cluster's truth.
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
			wantTLS := 403
			if !follower {
				wantTLS = 200
			}
			if w := e.internal(t, httptest.NewRequest("GET", "/internal/tls-check?domain=m.at", nil)); w.Code != wantTLS {
				t.Errorf("tls-check = %d, want %d", w.Code, wantTLS)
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

// A follower's view counts and analytics hits are clusterhits_test.go's: TestFollowerQueuesPageViews with a statistics
// link, TestFollowerWithoutHitsLinkDrops without one.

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

// A path view is the base domain's, and so the writer's: once forwarding is live, a follower's authz looks nothing up and
// counts nothing, it names its forward listener for every id, open,
// protected or unknown, and the writer's own authz decides there. Until then
// — no router, or EnableForwarding not called, so this node's Caddy may not
// run the cluster Caddyfile — it refuses them. The
// writer still serves a path view itself.
func TestFollowerAuthzForwardsPathViews(t *testing.T) {
	e := newEnv(t, map[string]string{"SITEBIN_VIEW_ACCESS": "both"})
	open := e.createSite(t, nil, map[string]string{"index.html": "open"})
	prot := e.createSite(t, map[string]string{"view_password": "sesame"}, map[string]string{"index.html": "secret"})
	pathView := func(id string) *http.Request {
		req := authzReq("sitebin.example", "/v/"+id+"/", "")
		req.Header.Set("X-Sitebin-View", id)
		req.Header.Set("Accept", "text/html")
		return req
	}
	if w := e.internal(t, pathView(prot.ID)); w.Code != 401 {
		t.Fatalf("a protected path view on a single instance = %d", w.Code)
	}
	ids := []struct{ name, id string }{
		{"an open path view", open.ID},
		{"a protected path view", prot.ID},
		{"an unknown path view", "abcdefghijklmnopqrstuvwxyz"},
	}
	refused := func(what string) {
		t.Helper()
		for _, c := range ids {
			w := e.internal(t, pathView(c.id))
			isUnavailable(t, c.name+" "+what, w)
			if v, ok := w.Header()[upstreamHeader]; ok {
				t.Errorf("%s %s named an upstream: %q", c.name, what, v)
			}
		}
	}

	// Not live: a router, but EnableForwarding not called.
	node := newFakeRouterNode(true, true)
	e.api.SetCluster(node)
	refused("on a follower before forwarding is live")
	// Not live: forwarding enabled, but a node without a router.
	e.api.EnableForwarding()
	e.api.SetCluster(newFakeNode(true, true))
	refused("on a follower without a router")

	e.api.SetCluster(node)
	before := storetest.Take(t, e.st.Root(), storetest.Options{})
	for _, c := range ids {
		w := e.internal(t, pathView(c.id))
		if w.Code != 200 || hdr(w, upstreamHeader) != "127.0.0.1:8081" {
			t.Errorf("%s on a follower = %d upstream %q, want 200 to the forward listener", c.name, w.Code, hdr(w, upstreamHeader))
		}
		for _, h := range []string{siteHeader, stripHeader, mountHeader, cacheHeader, notFoundHeader} {
			if v, ok := w.Header()[h]; ok {
				t.Errorf("%s on a follower names %s %q", c.name, h, v)
			}
		}
	}
	if n := node.servesAsked.Load(); n != 0 {
		t.Errorf("a path view asked Serves %d times", n)
	}
	if calls := node.take(); len(calls) != 0 {
		t.Errorf("authz called the router: %+v", calls)
	}
	if diff := storetest.Diff(before, storetest.Take(t, e.st.Root(), storetest.Options{})); len(diff) != 0 {
		t.Errorf("a follower's path views changed the data dir:\n%s", strings.Join(diff, "\n"))
	}
	// The same site at its own address is content, and served here.
	if w := e.internal(t, authzReq(open.ID+"."+e.cfg.ViewDomain, "/", "")); w.Code != 200 || hdr(w, upstreamHeader) != "" {
		t.Errorf("the site's own address on a follower = %d upstream %q", w.Code, hdr(w, upstreamHeader))
	}

	node.follower.Store(false)
	if w := e.internal(t, pathView(open.ID)); w.Code != 200 || hdr(w, upstreamHeader) != "" {
		t.Errorf("an open path view on the writer = %d upstream %q", w.Code, hdr(w, upstreamHeader))
	}
}

// A follower runs no container: authz decides the request as the writer's
// would — lock, expiry, address, password — and then, once forwarding is
// live, names its forward listener instead of the app, with the site's
// folder (its trust marker picks the security headers) and, under a path,
// the mount. Before that it answers 503 NOT_READY with no upstream.
// It counts no view. The writer goes on routing to the app.
func TestFollowerAuthzForwardsContainer(t *testing.T) {
	withContainers(t, &fakeRuntime{})
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"mode": "container"}, nil)
	running(t, e, c.ID, ext.ContainerService{Name: "app", Host: "sb-" + c.ID + "-app", Ports: []int{3000}})
	if err := e.api.SiteService().SyncContainerEndpoints(c.ID, []string{"app:3000"}); err != nil {
		t.Fatal(err)
	}
	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.AddDomain(site, "example.test/app"); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetDomainTarget(site, "example.test/app", "app:3000"); err != nil {
		t.Fatal(err)
	}
	host := c.ID + "." + e.cfg.ViewDomain
	app := "sb-" + c.ID + "-app:3000"
	nav := func(host, uri string) *http.Request {
		req := authzReq(host, uri, "")
		req.Header.Set("Accept", "text/html")
		return req
	}
	stats := filepath.Join(site.Dir(), "stats.json")
	noUpstream := func(what string, w *httptest.ResponseRecorder) {
		t.Helper()
		if v, ok := w.Header()[upstreamHeader]; ok {
			t.Errorf("%s named an upstream: %q", what, v)
		}
	}

	// Not live: a router, but EnableForwarding not called; then forwarding
	// enabled on a node without a router.
	node := newFakeRouterNode(true, true)
	e.api.SetCluster(node)
	for _, uri := range []struct{ host, uri string }{{host, "/"}, {"example.test", "/app/login"}} {
		w := e.internal(t, nav(uri.host, uri.uri))
		isUnavailable(t, "a container before forwarding is live", w)
		noUpstream("a container before forwarding is live", w)
	}
	e.api.EnableForwarding()
	e.api.SetCluster(newFakeNode(true, true))
	w := e.internal(t, nav(host, "/"))
	isUnavailable(t, "a container on a follower without a router", w)
	noUpstream("a container on a follower without a router", w)

	e.api.SetCluster(node)
	w = e.internal(t, nav(host, "/"))
	if w.Code != 200 || hdr(w, upstreamHeader) != "127.0.0.1:8081" || hdr(w, siteHeader) != c.ID || hdr(w, mountHeader) != "" {
		t.Errorf("a container on a follower = %d upstream %q site %q mount %q", w.Code, hdr(w, upstreamHeader), hdr(w, siteHeader), hdr(w, mountHeader))
	}
	w = e.internal(t, nav("example.test", "/app/login"))
	if w.Code != 200 || hdr(w, upstreamHeader) != ForwardBackend || hdr(w, siteHeader) != c.ID || hdr(w, mountHeader) != "/app" || hdr(w, stripHeader) != "" {
		t.Errorf("a container under a path on a follower = %d upstream %q site %q mount %q strip %q", w.Code, hdr(w, upstreamHeader), hdr(w, siteHeader), hdr(w, mountHeader), hdr(w, stripHeader))
	}
	if _, err := os.Stat(stats); !os.IsNotExist(err) {
		t.Errorf("stats.json after a follower's authz: %v", err)
	}
	if calls := node.take(); len(calls) != 0 {
		t.Errorf("authz called the router: %+v", calls)
	}

	// The writer names the app, and counts the view (the control for the
	// stats.json check above).
	node.follower.Store(false)
	if w := e.internal(t, nav(host, "/")); w.Code != 200 || hdr(w, upstreamHeader) != app {
		t.Fatalf("the writer: authz = %d upstream %q", w.Code, hdr(w, upstreamHeader))
	}
	if _, err := os.Stat(stats); err != nil {
		t.Errorf("the writer counted no view: %v", err)
	}

	// The gate runs first on a follower: an address rule answers its
	// redirect, an expiry 410, a password asks for it, a lock answers 410;
	// none names an upstream.
	node.follower.Store(true)
	if err := e.st.SetAddressRule(site, "", store.ViewRedirect, "example.test/app", 302); err != nil {
		t.Fatal(err)
	}
	w = e.internal(t, nav(host, "/x"))
	if w.Code != 302 || w.Header().Get("Location") == "" {
		t.Errorf("a container's redirected address on a follower = %d Location %q", w.Code, w.Header().Get("Location"))
	}
	noUpstream("a container's redirected address on a follower", w)
	if err := e.st.SetAddressRule(site, "", "", "", 0); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour)
	if err := e.st.Update(site, func(m *store.Meta) error { m.ExpiresAt = &past; return nil }); err != nil {
		t.Fatal(err)
	}
	w = e.internal(t, nav(host, "/"))
	if w.Code != 410 {
		t.Errorf("an expired container on a follower = %d", w.Code)
	}
	noUpstream("an expired container on a follower", w)
	if err := e.st.Update(site, func(m *store.Meta) error {
		m.ExpiresAt = nil
		m.ViewPasswordProtected, m.ViewPasswordHash = true, auth.HashPassword("sesame")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if w := e.internal(t, nav(host, "/")); w.Code != 401 || hdr(w, upstreamHeader) != "" {
		t.Errorf("a protected container on a follower = %d upstream %q", w.Code, hdr(w, upstreamHeader))
	}
	if _, err := e.st.SetLock(site, &store.SiteLock{By: store.LockByAdmin}); err != nil {
		t.Fatal(err)
	}
	w = e.internal(t, nav(host, "/"))
	if w.Code != 410 {
		t.Errorf("a locked container on a follower = %d", w.Code)
	}
	if v, ok := w.Header()[upstreamHeader]; ok {
		t.Errorf("a locked container on a follower named an upstream: %q", v)
	}
}

// The unlock is forwarded: its attempt limit counts
// across the cluster, at the writer. The follower's own limiters count
// nothing, and the follower writes nothing.
func TestFollowerForwardsUnlock(t *testing.T) {
	e := newEnv(t, map[string]string{"SITEBIN_RATE_AUTH_PER_5MIN": "2"})
	c := e.createSite(t, map[string]string{"view_password": "sesame"}, map[string]string{"index.html": "secret"})
	host := c.ID + "." + e.cfg.ViewDomain

	// The control: two attempts spend this address's budget here.
	for _, want := range []int{401, 401, 429} {
		if w := unlockAt(t, e, host, "nope", "198.51.100.1", nil); w.Code != want {
			t.Fatalf("the control on a single instance = %d, want %d", w.Code, want)
		}
	}

	node := newFakeRouterNode(true, true)
	e.api.SetCluster(node)
	before := storetest.Take(t, e.st.Root(), storetest.Options{})
	for range 3 {
		isForwarded(t, "a wrong unlock on a follower", unlockAt(t, e, host, "nope", "198.51.100.2", nil), node, forwardCall{
			method: "POST",
			fw:     ext.Forwarded{ClientIP: "198.51.100.2", Host: host, URI: "/_sitebin/unlock"},
			body:   "password=nope&redirect=%2F",
		})
	}
	if diff := storetest.Diff(before, storetest.Take(t, e.st.Root(), storetest.Options{})); len(diff) != 0 {
		t.Errorf("the follower's unlock changed the data dir:\n%s", strings.Join(diff, "\n"))
	}

	// Had the follower counted those, this address would be throttled now.
	e.api.SetCluster(nil)
	if w := unlockAt(t, e, host, "sesame", "198.51.100.2", nil); w.Code != 303 {
		t.Errorf("the right password after the forwarded attempts = %d, want 303", w.Code)
	}
}

// A writer switched off answers what its own intake hands it: a request
// carrying the peer token, compared in constant time, passes the gate and
// authz; anything else is refused as before. tls-check answers on the writer
// whatever its switch. A writer without a router has
// no token, and the header changes nothing there, nor on a single instance.
func TestSwitchedOffWriterAnswersForwarded(t *testing.T) {
	e, open, _ := clusterEnv(t)
	host := open.ViewID + "." + e.cfg.ViewDomain
	tok := func(s string) *string { return &s }
	check := func(t *testing.T, name string, v *string, want int) {
		t.Helper()
		pub := routeReq("GET", "sitebin.example", "/", "", nil)
		az := authzReq(host, "/", "")
		if v != nil {
			pub.Header.Set(ext.PeerTokenHeader, *v)
			az.Header.Set(ext.PeerTokenHeader, *v)
		}
		for what, w := range map[string]*httptest.ResponseRecorder{"GET /": e.public(t, pub), "authz": e.internal(t, az)} {
			if want == 503 {
				isUnavailable(t, name+": "+what, w)
			} else if w.Code != want {
				t.Errorf("%s: %s = %d, want %d", name, what, w.Code, want)
			}
		}
	}

	node := newFakeRouterNode(false, false)
	e.api.SetCluster(node)
	check(t, "the writer's token", tok("tok-123"), 200)
	check(t, "another token", tok("tok-124"), 503)
	check(t, "a longer token", tok("tok-1234"), 503)
	check(t, "an empty token", tok(""), 503)
	check(t, "no token", nil, 503)
	if w := e.internal(t, httptest.NewRequest("GET", "/internal/tls-check?domain=m.at", nil)); w.Code != 200 {
		t.Errorf("tls-check on a writer switched off = %d, want 200", w.Code)
	}
	if calls := node.take(); len(calls) != 0 {
		t.Errorf("the writer called its router: %+v", calls)
	}

	e.api.SetCluster(newFakeRouterNode(true, false))
	if w := e.internal(t, httptest.NewRequest("GET", "/internal/tls-check?domain=m.at", nil)); w.Code != 403 {
		t.Errorf("tls-check on a follower out of rotation = %d, want 403", w.Code)
	}

	e.api.SetCluster(newFakeNode(false, false))
	check(t, "a writer without a router, a token", tok("tok-123"), 503)
	check(t, "a writer without a router, an empty token", tok(""), 503)

	e.api.SetCluster(nil)
	check(t, "a single instance, a token", tok("tok-123"), 200)
	check(t, "a single instance, another token", tok("tok-124"), 200)
	check(t, "a single instance, none", nil, 200)
}

// A follower whose copy of a site keeps failing to apply serves
// that site at no address, with the gate's 503; every other site serves on.
// Its unlock is the writer's, forwarded whatever the follower's copy holds.
// The writer, which serves its own data, never asks; nor does a single
// instance, which has no node.
func TestFollowerRefusesASiteItCannotApply(t *testing.T) {
	e, open, prot := clusterEnv(t)
	openHost := open.ViewID + "." + e.cfg.ViewDomain
	protHost := prot.ViewID + "." + e.cfg.ViewDomain
	node := newFakeRouterNode(true, true)
	e.api.SetCluster(node)
	node.refuse(prot.ViewID, true)
	unlock := func(host string, hdr map[string]string, body, uri string) {
		t.Helper()
		isForwarded(t, "the site's unlock on "+host, e.public(t, routeReq("POST", host, "/_sitebin/unlock", body, hdr)), node, forwardCall{
			method: "POST",
			fw:     ext.Forwarded{ClientIP: "192.0.2.1", Host: host, URI: uri},
			body:   body,
		})
	}

	isUnavailable(t, "authz of the site's own address", e.internal(t, authzReq(protHost, "/", "")))
	isUnavailable(t, "authz of the site's custom domain", e.internal(t, authzReq("m.at", "/demos/k1/", "")))
	isUnavailable(t, "authz of a mounted route of the site", e.internal(t, authzReq("m.at", "/demos/k1/_sitebin/unlock", "")))
	unlock(protHost, nil, "password=sesame&redirect=%2F", "/_sitebin/unlock")
	unlock("m.at", map[string]string{stripHeader: "/demos/k1", mountHeader: "/demos/k1"}, "password=sesame&redirect=%2Fdemos%2Fk1%2F", "/demos/k1/_sitebin/unlock")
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
	unlock(protHost, nil, "password=sesame&redirect=%2F", "/_sitebin/unlock")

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

// The local routes that answer for a site — the
// tracker, the beacon and the opt-out — answer as authz does for a site this
// follower does not serve: the gate's 503, never cached, at every address
// of the site, whatever this node's copy says about its analytics or its
// addresses. Nothing is recorded and no cookie is set. Every other site
// answers as before; the writer never asks, nor does a single instance.
func TestFollowerAnalyticsHonourServes(t *testing.T) {
	since := time.Now()
	e, site := scriptEnv(t)
	collecting(t, e, site, store.Analytics{Mode: "script"})
	other := e.ownedSite(t, "", map[string]string{"index.html": "other"})
	quiet := e.ownedSite(t, "", map[string]string{"index.html": "quiet"}) // collects nothing
	form := map[string]string{"Sec-Fetch-Site": "same-origin", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"}
	at := func(r *http.Request, mount string) *http.Request {
		if mount != "" {
			r.Header.Set(mountHeader, mount)
		}
		return r
	}
	routes := func(host, mount string) map[string]*http.Request {
		script := httptest.NewRequest("GET", "/_sitebin/analytics.js", nil)
		script.Host = host
		page := httptest.NewRequest("GET", "/_sitebin/analytics/opt-out", nil)
		page.Host = host
		out := routeReq("POST", host, "/_sitebin/analytics/opt-out", "action=out", form)
		return map[string]*http.Request{
			"the tracker":      at(script, mount),
			"the beacon":       at(sendReq(host, beacon("http://"+host+mount+"/about.html", nil)), mount),
			"the opt-out page": at(page, mount),
			"the opt-out":      at(out, mount),
		}
	}

	// A redirecting address: the copy says it serves nothing, but the site
	// it names is not this node's to answer for.
	if err := e.st.SetDomainRedirect(site, "www.example.org", "example.org", 301); err != nil {
		t.Fatal(err)
	}
	node := newFakeRouterNode(true, true)
	e.api.SetCluster(node)
	node.refuse(site.ViewID, true)
	node.refuse(quiet.ViewID, true)
	before := storetest.Take(t, e.st.Root(), storetest.Options{})
	for _, addr := range []struct{ name, host, mount string }{
		{"its own address", viewHost(site), ""},
		{"its custom domain", "example.org", ""},
		{"its custom domain with a path", "example.org", "/blog"},
		{"its redirecting domain", "www.example.org", ""},
		// A site whose copy says it collects nothing gets no stub either.
		{"a site that collects nothing", viewHost(quiet), ""},
	} {
		for what, r := range routes(addr.host, addr.mount) {
			w := e.public(t, r)
			isUnavailable(t, what+" on "+addr.name, w)
			if c := optOutCookieOf(w); c != nil {
				t.Errorf("%s on %s set the opt-out cookie", what, addr.name)
			}
		}
	}
	if recs := analyticsRecords(t, e, site, since); len(recs) != 0 { // flushes the recorder
		t.Errorf("a follower recorded %+v for a site it does not serve", recs)
	}
	if diff := storetest.Diff(before, storetest.Take(t, e.st.Root(), storetest.Options{})); len(diff) != 0 {
		t.Errorf("the refused routes changed the data dir:\n%s", strings.Join(diff, "\n"))
	}
	if calls := node.take(); len(calls) != 0 {
		t.Errorf("the refused routes went to the router: %+v", calls)
	}

	// Another site on the same follower answers as on a single instance.
	if body := getScript(t, e, viewHost(other)); !isStub(body) {
		t.Errorf("another site's tracker on the follower: not the stub:\n%s", body)
	}
	if w := e.public(t, routes(viewHost(other), "")["the opt-out page"]); w.Code != 200 {
		t.Errorf("another site's opt-out page on the follower = %d", w.Code)
	}

	// The writer never asks: it serves the tracker and records the beacon
	// (the control for the record check above).
	writer := newFakeNode(false, true)
	writer.refuse(site.ViewID, true)
	e.api.SetCluster(writer)
	if body := getScript(t, e, viewHost(site)); !isFull(body) {
		t.Errorf("the writer's tracker: not the script:\n%s", body)
	}
	e.sent(t, routes(viewHost(site), "")["the beacon"])
	if w := e.public(t, routes(viewHost(site), "")["the opt-out"]); w.Code != 200 || optOutCookieOf(w) == nil {
		t.Errorf("the writer's opt-out = %d cookie %v", w.Code, optOutCookieOf(w))
	}
	if recs := analyticsRecords(t, e, site, since); len(recs) != 1 {
		t.Errorf("the writer recorded %+v, want the one beacon", recs)
	}
	if n := writer.servesAsked.Load(); n != 0 {
		t.Errorf("the writer was asked Serves %d times", n)
	}
	e.api.SetCluster(nil)
	if body := getScript(t, e, viewHost(site)); !isFull(body) {
		t.Errorf("a single instance's tracker: not the script:\n%s", body)
	}
}

// Main's rule (a site that cannot be read answers 503, never 404) meets
// a follower's failing site. authz answers an unreadable site as a
// single instance does (503, Retry-After 10), and the routes a follower
// answers for a site from its own copy refuse it with the gate's 503, as for
// a site it does not serve: nothing cached, recorded or forwarded, at every
// address. The writer and a single instance keep main's answers there.
func TestFollowerNeverAnswersAnUnreadableSiteNotFound(t *testing.T) {
	e, site := scriptEnv(t)
	collecting(t, e, site, store.Analytics{Mode: "script"})
	node := newFakeRouterNode(true, true)
	e.api.SetCluster(node)
	breakSiteMeta(t, e, site.ViewID)
	form := map[string]string{"Sec-Fetch-Site": "same-origin", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"}
	routes := func(host, mount string) map[string]*http.Request {
		script := httptest.NewRequest("GET", "/_sitebin/analytics.js", nil)
		script.Host = host
		page := httptest.NewRequest("GET", "/_sitebin/analytics/opt-out", nil)
		page.Host = host
		rs := map[string]*http.Request{
			"the tracker":      script,
			"the beacon":       sendReq(host, beacon("http://"+host+mount+"/about.html", nil)),
			"the opt-out page": page,
			"the opt-out":      routeReq("POST", host, "/_sitebin/analytics/opt-out", "action=out", form),
		}
		if mount != "" {
			for _, r := range rs {
				r.Header.Set(mountHeader, mount)
			}
		}
		return rs
	}
	before := storetest.Take(t, e.st.Root(), storetest.Options{})
	for _, addr := range []struct{ name, host, mount string }{
		{"its own address", viewHost(site), ""},
		{"its custom domain", "example.org", ""},
		{"its custom domain with a path", "example.org", "/blog"},
	} {
		uri := addr.mount + "/"
		w := e.internal(t, authzReq(addr.host, uri, ""))
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "10" || strings.Contains(w.Body.String(), "Site not found") {
			t.Errorf("authz on %s = %d Retry-After %q, want main's 503:\n%s", addr.name, w.Code, w.Header().Get("Retry-After"), w.Body)
		}
		for what, r := range routes(addr.host, addr.mount) {
			w := e.public(t, r)
			isUnavailable(t, what+" on "+addr.name, w)
			if c := optOutCookieOf(w); c != nil {
				t.Errorf("%s on %s set the opt-out cookie", what, addr.name)
			}
		}
	}
	if diff := storetest.Diff(before, storetest.Take(t, e.st.Root(), storetest.Options{})); len(diff) != 0 {
		t.Errorf("the refused routes changed the data dir:\n%s", strings.Join(diff, "\n"))
	}
	if calls := node.take(); len(calls) != 0 {
		t.Errorf("the refused routes went to the router: %+v", calls)
	}
	// A host nothing is attached at is still not found on the follower.
	if w := e.public(t, routes("nothing.example", "")["the opt-out page"]); w.Code != http.StatusNotFound {
		t.Errorf("the opt-out page of an unknown host on the follower = %d, want 404", w.Code)
	}

	// The writer and a single instance never ask: the opt-out page answers
	// an unreadable site as main does (servingSiteByAddress's own 404).
	for _, n := range []ext.ClusterNode{newFakeNode(false, true), nil} {
		e.api.SetCluster(n)
		if w := e.public(t, routes(viewHost(site), "")["the opt-out page"]); w.Code != http.StatusNotFound {
			t.Errorf("the opt-out page of an unreadable site, node %v = %d, want main's 404", n, w.Code)
		}
	}
}

// routeOf takes the view apex and its www whole, any method and any path,
// exactly where viewApexGuard does: its own test, viewApexHost, on the raw
// Host. A host the guard does not take for the apex — with a
// trailing dot, www.<base> on a single-domain install — would reach the
// app's mux, so it is local only where the table says so.
func TestFollowerLocalViewApex(t *testing.T) {
	mux := tableMux()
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
		// The catch-all 404 page is local on a content host.
		{"sitebin.example", "sites.example", sub, "GET", "x.sites.example", "/x", true},
		// The base domain, with a port, upper case or a trailing dot:
		// forwarded, even for a local route.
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
		got := a.routeOf(mux, r) == routeLocal
		if got != c.want {
			t.Errorf("base %s view %s (%s): %s %s%s local = %v, want %v", c.base, c.view, c.access, c.method, c.host, c.target, got, c.want)
		}
		// Wherever the guard answers, the gate leaves it to the guard.
		if a.viewApexHost(c.host) && !got {
			t.Errorf("base %s view %s (%s): %s %s%s is the guard's, but not local", c.base, c.view, c.access, c.method, c.host, c.target)
		}
	}
}
