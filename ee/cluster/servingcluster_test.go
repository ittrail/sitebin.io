//go:build ee

package cluster

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/internal/edge"
	"github.com/ittrail/sitebin.io/ee/cluster/internal/featured"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/internal/config"
	"github.com/ittrail/sitebin.io/internal/httpapi"
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/storetest"
)

// In-process clusters that serve: a writer and a follower, each behind its
// Edge (Caddy's routing in Go, ee/cluster/internal/edge), the follower
// forwarding to the writer over the real cluster link and the writer's
// intake into the writer's Edge on a PROXY-reading loopback port. They show
// end to end that a follower answers every route class as its writer does,
// that the visitor's address survives a forward, that statistics are counted
// once with no address or user agent on the wire, what a follower does
// while its writer is gone, and that Caddy's storage goes through the
// writer.

// visitorIP is where every visitor's request in these tests comes from.
const visitorIP = "203.0.113.7"

// browserUA is a browser's user agent: analytics counts only a browser.
const browserUA = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Safari/537.36"

// oneDomain is the environment of an instance that serves path views: sites
// on subdomains of the base domain and under /v/<id>/ on it, no view domain
// (SITEBIN_VIEW_ACCESS=both cannot have one).
var oneDomain = map[string]string{"SITEBIN_VIEW_DOMAIN": "", "SITEBIN_VIEW_ACCESS": "both"}

// navigation are a browser's headers for a page it navigates to.
var navigation = map[string]string{"Accept": "text/html,application/xhtml+xml", "Sec-Fetch-Mode": "navigate",
	"Sec-Fetch-Dest": "document", "User-Agent": browserUA}

// securityHeaders are the headers a forwarded answer carries once each,
// counted on every answer of these tests.
var securityHeaders = []string{"Strict-Transport-Security", "X-Content-Type-Options", "Referrer-Policy",
	"Permissions-Policy", "Content-Security-Policy", "Reporting-Endpoints", "X-Frame-Options"}

// visitBound is how long any one visit through an Edge may take.
const visitBound = 30 * time.Second

// visit sends a visitor's request, from visitorIP, to n's Edge, as n's Caddy
// would receive it.
func visit(t *testing.T, n *testNode, method, host, target, body string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	return visitFrom(t, n, visitorIP, method, host, target, body, hdr)
}

// visitFrom is visit for the visitor at the address ip.
func visitFrom(t *testing.T, n *testNode, ip, method, host, target, body string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), visitBound)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, method, target, strings.NewReader(body))
	req.Host = host
	req.RemoteAddr = net.JoinHostPort(ip, "51000")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	n.edge.ServeHTTP(rec, req)
	return rec
}

// viewHost is the generated address of site id on n's configuration.
func viewHost(n *testNode, id string) string { return id + "." + n.cfg.ViewDomain }

// merged is a copy of the maps' entries, the later ones winning.
func merged(ms ...map[string]string) map[string]string {
	out := map[string]string{}
	for _, m := range ms {
		maps.Copy(out, m)
	}
	return out
}

// newSite creates a site with an index page through the writer's store, and
// returns it with its edit password.
func newSite(t *testing.T, st *store.Store, page string) (*store.Site, string) {
	t.Helper()
	s, pw, err := st.Create()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveFile(s, "index.html", strings.NewReader(page)); err != nil {
		t.Fatal(err)
	}
	return s, pw
}

// uploadVia uploads one file, name holding body, into the site editID
// through n's Edge, as a visitor's client would, and answers the status. It
// never fails the test, so a loop in the background may call it.
func uploadVia(n *testNode, editID, pw, name, body string) int {
	ctx, cancel := context.WithTimeout(context.Background(), visitBound)
	defer cancel()
	form := "--b\r\nContent-Disposition: form-data; name=\"files\"; filename=\"" + name + "\"\r\n\r\n" + body + "\r\n--b--\r\n"
	req := httptest.NewRequestWithContext(ctx, "POST", "/api/sites/"+editID+"/files", strings.NewReader(form))
	req.Host = rigBase
	req.RemoteAddr = visitorIP + ":51000"
	req.Header.Set("X-Edit-Password", pw)
	req.Header.Set("Content-Type", "multipart/form-data; boundary=b")
	rec := httptest.NewRecorder()
	n.edge.ServeHTTP(rec, req)
	return rec.Code
}

// siteFile reads the file name of the site viewID from the data folder
// dir; ok is false when the folder holds no such file.
func siteFile(dir, viewID, name string) (body string, ok bool) {
	b, err := os.ReadFile(filepath.Join(dir, "sites", viewID, "files", filepath.FromSlash(name)))
	return string(b), err == nil
}

// echoApp stands in for the container site's app on the writer: it answers
// what it saw, the visitor's address as X-Forwarded-For, the request target
// and the headers, as JSON, with its own X-Content-Type-Options, and records
// every request.
type echoApp struct {
	mu   sync.Mutex
	seen []appSeen
}

type appSeen struct {
	XFF    string      `json:"xff"`
	Target string      `json:"target"`
	Header http.Header `json:"header"`
}

func (a *echoApp) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s := appSeen{XFF: r.Header.Get("X-Forwarded-For"), Target: r.RequestURI, Header: r.Header.Clone()}
	a.mu.Lock()
	a.seen = append(a.seen, s)
	a.mu.Unlock()
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(s)
}

func (a *echoApp) requests() []appSeen {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.seen)
}

// runApp runs the featured container site's two services on the writer:
// its meta names them, and the writer's Edge reaches the echo app at both.
// The change is the writer's, and replicates.
func runApp(t *testing.T, w *testNode, root *featured.Root) (*store.Site, *echoApp) {
	t.Helper()
	c := root.Sites["container"]
	if err := root.Store.Update(c, func(m *store.Meta) error {
		m.Container.Services = []store.ContainerService{
			{Name: "web", Host: "sb-" + c.ViewID + "-web.sb-" + c.ViewID, Ports: []int{8080}},
			{Name: "admin", Host: "sb-" + c.ViewID + "-admin.sb-" + c.ViewID, Ports: []int{9090}},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	app := &echoApp{}
	w.apps["sb-"+c.ViewID+"-web.sb-"+c.ViewID+":8080"] = app
	w.apps["sb-"+c.ViewID+"-admin.sb-"+c.ViewID+":9090"] = app
	return c, app
}

// cookieNames are the names of the cookies an answer sets, sorted.
func cookieNames(rec *httptest.ResponseRecorder) []string {
	var out []string
	for _, c := range rec.Result().Cookies() {
		out = append(out, c.Name)
	}
	slices.Sort(out)
	return out
}

// routeRow is one request both nodes' Edges are asked.
type routeRow struct {
	name, method, host, target, body string
	hdr                              map[string]string
	want                             int
	fwd                              bool                // the follower forwards it to the writer
	read                             bool                // the body is compared
	canon                            func([]byte) string // how a body is compared, when not byte for byte
	twice                            []string            // security headers the answer carries twice on the writer itself (see sameAnswer)
}

// davHrefs is a WebDAV multistatus by the resources it lists, sorted: the
// library writes each resource's properties in map order, so two answers
// of one server differ byte for byte.
func davHrefs(b []byte) string {
	var hrefs []string
	for _, m := range davHref.FindAllSubmatch(b, -1) {
		hrefs = append(hrefs, string(m[1]))
	}
	slices.Sort(hrefs)
	return strings.Join(hrefs, " ")
}

var davHref = regexp.MustCompile(`<D:href>([^<]*)</D:href>`)

// reportTicket is the report form's own time stamp: another second, another one.
var reportTicket = regexp.MustCompile(`(name="t" value=")[^"]+"`)

func withoutTicket(page []byte) string {
	if !reportTicket.Match(page) {
		return ""
	}
	return string(reportTicket.ReplaceAll(page, []byte(`$1"`)))
}

// sameAnswer fails the test unless the follower answered as the writer did:
// status, Location, Content-Type, the cookies' names, the body of a read,
// and every security header with its values. A security header comes at
// most once, unless the row names it in twice: an app's own
// X-Content-Type-Options, which Caddy adds to the one it set, comes twice
// from the writer directly, and the follower must answer exactly that.
func sameAnswer(t *testing.T, r routeRow, wr, fr *httptest.ResponseRecorder) {
	t.Helper()
	if wr.Code != r.want {
		t.Errorf("%s: the writer answers %d, want %d: %.300s", r.name, wr.Code, r.want, wr.Body)
	}
	if fr.Code != wr.Code {
		t.Errorf("%s: the follower answers %d, the writer %d: %.300s", r.name, fr.Code, wr.Code, fr.Body)
	}
	for _, h := range []string{"Location", "Content-Type"} {
		if wv, fv := wr.Header().Get(h), fr.Header().Get(h); wv != fv {
			t.Errorf("%s: %s is %q on the writer, %q on the follower", r.name, h, wv, fv)
		}
	}
	if wc, fc := cookieNames(wr), cookieNames(fr); !slices.Equal(wc, fc) {
		t.Errorf("%s: the writer sets the cookies %q, the follower %q", r.name, wc, fc)
	}
	if r.canon != nil {
		if wc, fc := r.canon(wr.Body.Bytes()), r.canon(fr.Body.Bytes()); wc == "" || wc != fc {
			t.Errorf("%s: the bodies differ:\nthe writer's:   %.600s\nthe follower's: %.600s", r.name, wc, fc)
		}
	} else if r.read && !bytes.Equal(wr.Body.Bytes(), fr.Body.Bytes()) {
		t.Errorf("%s: the bodies differ:\nthe writer's:   %.600s\nthe follower's: %.600s", r.name, wr.Body, fr.Body)
	}
	for _, k := range securityHeaders {
		wv, fv := wr.Header().Values(k), fr.Header().Values(k)
		if !slices.Equal(wv, fv) {
			t.Errorf("%s: %s is %q on the writer, %q on the follower", r.name, k, wv, fv)
		}
		switch twice := slices.Contains(r.twice, k); {
		case twice && len(fv) != 2:
			t.Errorf("%s: the follower's answer carries %s %d times, want twice as on the writer: %q", r.name, k, len(fv), fv)
		case !twice && len(fv) > 1:
			t.Errorf("%s: the follower's answer carries %s %d times: %q", r.name, k, len(fv), fv)
		}
	}
}

// A follower in rotation answers every route class as its writer does,
// through each node's Edge, on an instance with a view domain and on one
// that serves path views on one domain: the base domain's (forwarded), a
// site's content (local), its /_sitebin/ routes (local or forwarded, by the
// route table), a container's app and a path view (forwarded), the view
// apex (local). Each security header comes at most once, as on the writer.
// Then the writes: a create through the
// follower lands in the writer's store, and an unlock through it sets the
// writer's cookie, which opens the site on the follower.
func TestFollowerAnswersEveryRouteClassAsTheWriter(t *testing.T) {
	t.Parallel()
	gitOn := map[string]string{"SITEBIN_GIT_ENABLED": "false"}
	_, gitErr := exec.LookPath("git")
	if gitErr == nil {
		gitOn["SITEBIN_GIT_ENABLED"] = "true"
	}
	w, fs, root := bootCluster(t, 1, func(r *rig) { r.over = gitOn })
	f := fs[0]
	_, app := runApp(t, w, root)
	s, pw := newSite(t, root.Store, "<!doctype html><title>settings</title>")
	if err := root.Store.Update(s, func(m *store.Meta) error { m.WebDAVEnabled = true; return nil }); err != nil {
		t.Fatal(err)
	}
	waitSynced(t, w, f, 2*time.Minute)
	serveOn(t, w, w, f)

	id := func(role string) string { return root.Sites[role].ViewID }
	for _, cf := range []struct {
		name string
		over map[string]string
	}{
		{"a view domain", gitOn},
		{"one domain with path views", merged(oneDomain, gitOn)},
	} {
		t.Run(cf.name, func(t *testing.T) {
			setAPI(t, w, w.st, cf.over)
			setAPI(t, f, f.st, cf.over)
			site := func(role string) string { return viewHost(w, id(role)) }
			base := rigBase
			basic := map[string]string{"Authorization": "Basic " + basicAuth("u", pw)}
			mcpInit := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`
			cspReport := `{"csp-report":{"document-uri":"https://` + site("plain") + `/","blocked-uri":"https://x.example/a","violated-directive":"img-src"}}`
			rows := []routeRow{
				// The base domain: the writer's, forwarded.
				{name: "the landing page", method: "GET", host: base, target: "/", want: 200, fwd: true, read: true},
				{name: "a site's settings", method: "GET", host: base, target: "/api/sites/" + s.EditID,
					hdr: map[string]string{"X-Edit-Password": pw}, want: 200, fwd: true, read: true},
				{name: "WebDAV", method: "PROPFIND", host: base, target: "/dav/" + s.EditID + "/",
					hdr: merged(basic, map[string]string{"Depth": "1"}), want: 207, fwd: true, canon: davHrefs},
				{name: "an MCP initialize", method: "POST", host: base, target: "/mcp", body: mcpInit,
					hdr: map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}, want: 200, fwd: true, read: true},
				{name: "the account status", method: "GET", host: base, target: "/account/status", want: 404, fwd: true, read: true},
				{name: "the report page", method: "GET", host: base, target: "/report", want: 200, fwd: true, canon: withoutTicket},
				{name: "a form confirmation link", method: "GET", host: base, target: "/forms/confirm?t=x", want: 404, fwd: true, read: true},
				// A site's content: the follower's own copy.
				{name: "a subdomain", method: "GET", host: site("plain"), target: "/", want: 200, read: true},
				{name: "a custom domain", method: "GET", host: "example.test", target: "/", want: 200, read: true},
				{name: "a path domain", method: "GET", host: "example.test", target: "/docs/", want: 200, read: true},
				{name: "a redirect", method: "GET", host: "www.example.test", target: "/page?x=1", want: 301, read: true},
				{name: "an address switched off", method: "GET", host: site("domains"), target: "/", want: 404, read: true},
				{name: "a locked site", method: "GET", host: site("locked"), target: "/", want: 410, read: true},
				{name: "an expired site", method: "GET", host: site("expired"), target: "/", want: 410, read: true},
				{name: "the password gate", method: "GET", host: site("private"), target: "/", want: 401, read: true},
				{name: "a missing file's not-found page", method: "GET", host: site("plain"), target: "/missing.html", want: 404, read: true},
				// A site's /_sitebin/ routes, by the route table.
				{name: "embed.js", method: "GET", host: site("plain"), target: "/_sitebin/embed.js", want: 200, read: true},
				{name: "analytics.js", method: "GET", host: site("plain"), target: "/_sitebin/analytics.js", want: 200, read: true},
				{name: "the opt-out page", method: "GET", host: site("plain"), target: "/_sitebin/analytics/opt-out", want: 200, read: true},
				{name: "a CSP report", method: "POST", host: site("plain"), target: "/_sitebin/csp-report", body: cspReport,
					hdr: map[string]string{"Content-Type": "application/csp-report"}, want: 204, fwd: true, read: true},
				// A container's app: on the writer.
				{name: "a container site", method: "GET", host: site("container"), target: "/", want: 200, fwd: true, read: true,
					twice: []string{"X-Content-Type-Options"}},
			}
			if gitErr == nil {
				rows = append(rows, routeRow{name: "a Git read", method: "GET", host: base,
					target: "/git/" + s.EditID + ".git/info/refs?service=git-upload-pack", hdr: basic, want: 200, fwd: true, read: true})
			} else {
				t.Log("no git on this host: the Git row is skipped")
			}
			if w.cfg.PathViews() {
				rows = append(rows,
					routeRow{name: "a path view", method: "GET", host: base, target: "/v/" + id("plain") + "/", want: 200, fwd: true, read: true},
					routeRow{name: "a path view's missing file", method: "GET", host: base, target: "/v/" + id("plain") + "/missing.html",
						want: 404, fwd: true, read: true})
			} else {
				rows = append(rows, routeRow{name: "the view apex", method: "GET", host: rigView, target: "/", want: 200, read: true})
			}
			before := len(app.requests())
			for _, r := range rows {
				wr := visit(t, w, r.method, r.host, r.target, r.body, r.hdr)
				served := w.intake.served.Load()
				fr := visit(t, f, r.method, r.host, r.target, r.body, r.hdr)
				if fwd := w.intake.served.Load() > served; fwd != r.fwd {
					t.Errorf("%s: forwarded to the writer %v, want %v", r.name, fwd, r.fwd)
				}
				sameAnswer(t, r, wr, fr)
			}
			// The app saw the visitor's address both times.
			var xffs []string
			for _, s := range app.requests()[before:] {
				xffs = append(xffs, s.XFF)
			}
			if !slices.Equal(xffs, []string{visitorIP, visitorIP}) {
				t.Errorf("the app saw requests from %q, want two from %s", xffs, visitorIP)
			}

			// The writes. A create through the follower is the writer's.
			rec := visit(t, f, "POST", base, "/api/sites", "", nil)
			var made struct {
				ID string `json:"id"`
			}
			if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &made) != nil || made.ID == "" {
				t.Fatalf("a create through the follower = %d %s", rec.Code, rec.Body)
			}
			if _, err := root.Store.ByViewID(made.ID); err != nil {
				t.Errorf("the site created through the follower is not in the writer's store: %v", err)
			}
			// An unlock through the follower sets the writer's cookie, which
			// opens the site on the follower's Edge.
			form := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
			rec = visit(t, f, "POST", site("private"), "/_sitebin/unlock", "password=view-secret&redirect=%2F", form)
			cookies := rec.Result().Cookies()
			if rec.Code != http.StatusSeeOther || len(cookies) != 1 {
				t.Fatalf("the unlock through the follower = %d, cookies %v: %s", rec.Code, cookies, rec.Body)
			}
			rec = visit(t, f, "GET", site("private"), "/", "", map[string]string{"Cookie": cookies[0].Name + "=" + cookies[0].Value})
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "<title>private</title>") {
				t.Errorf("the private site with the cookie on the follower = %d %.200s", rec.Code, rec.Body)
			}
		})
	}
}

// basicAuth is a Basic credential's value.
func basicAuth(user, pw string) string {
	return base64.StdEncoding.EncodeToString([]byte(user + ":" + pw))
}

// What a visitor or an app sends never sets the visitor's
// address. A create through the follower, with a forged X-Sitebin-Client-IP,
// X-Forwarded-For and X-Sitebin-Peer, is recorded in the writer's
// provenance with the visitor's own address; the container app on the
// writer never sees X-Sitebin-Peer, through the follower or not; and the
// unlock's attempt limit counts across the cluster, by that address.
func TestVisitorAddressSurvivesAForward(t *testing.T) {
	t.Parallel()
	w, fs, root := bootCluster(t, 1, func(r *rig) { r.over = map[string]string{"SITEBIN_RATE_AUTH_PER_5MIN": "2"} })
	f := fs[0]
	c, app := runApp(t, w, root)
	waitSynced(t, w, f, 2*time.Minute)
	serveOn(t, w, w, f)
	forged := map[string]string{"X-Sitebin-Client-IP": "198.51.100.9", "X-Forwarded-For": "198.51.100.10", "X-Sitebin-Peer": "forged"}

	// 1. A create through the follower: the writer records the visitor.
	rec := visit(t, f, "POST", rigBase, "/api/sites", "", forged)
	var made struct {
		ID string `json:"id"`
	}
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &made) != nil {
		t.Fatalf("a create through the follower = %d %s", rec.Code, rec.Body)
	}
	s, err := root.Store.ByViewID(made.ID)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := root.Store.Provenance(s)
	if err != nil || len(entries) == 0 {
		t.Fatalf("the writer's provenance of the new site: %v, %v", entries, err)
	}
	for _, e := range entries {
		if e.IP != visitorIP {
			t.Errorf("the writer recorded %s from %q, want %s", e.Action, e.IP, visitorIP)
		}
	}

	// 2. The app sees the visitor's address and never the peer token.
	before := len(app.requests())
	for _, n := range []*testNode{f, w} {
		if rec := visit(t, n, "GET", viewHost(w, c.ViewID), "/", "", forged); rec.Code != http.StatusOK {
			t.Fatalf("the container through %s = %d %s", n.node.Self().Name, rec.Code, rec.Body)
		}
	}
	seen := app.requests()[before:]
	if len(seen) != 2 {
		t.Fatalf("the app saw %d requests, want 2", len(seen))
	}
	for i, s := range seen {
		if v, ok := s.Header["X-Sitebin-Peer"]; ok {
			t.Errorf("request %d: the app saw X-Sitebin-Peer %q", i+1, v)
		}
		if s.XFF != visitorIP {
			t.Errorf("request %d: the app saw X-Forwarded-For %q, want %s", i+1, s.XFF, visitorIP)
		}
	}

	// 3. The unlock's limit (2 attempts) counts across the cluster: two
	// wrong passwords through the follower, then the third at the writer
	// directly, all from the visitor's address, is refused.
	form := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
	private := viewHost(w, root.Sites["private"].ViewID)
	for i := range 2 {
		if rec := visit(t, f, "POST", private, "/_sitebin/unlock", "password=wrong&redirect=%2F", merged(form, forged)); rec.Code != http.StatusUnauthorized {
			t.Fatalf("wrong password %d through the follower = %d, want 401", i+1, rec.Code)
		}
	}
	if rec := visit(t, w, "POST", private, "/_sitebin/unlock", "password=wrong&redirect=%2F", form); rec.Code != http.StatusTooManyRequests {
		t.Errorf("the third wrong password, at the writer = %d, want 429: the forwarded attempts did not count", rec.Code)
	}
}

// A forward meets no cap a direct request does not: a 64 KiB request target, past the Intake's old 16 KiB
// bound and well inside Caddy's 1 MiB, reaches the container app through
// the follower as it does at the writer.
func TestLongTargetForwards(t *testing.T) {
	t.Parallel()
	w, fs, root := bootCluster(t, 1)
	f := fs[0]
	c, app := runApp(t, w, root)
	waitSynced(t, w, f, 2*time.Minute)
	serveOn(t, w, w, f)
	target := "/search?q=" + strings.Repeat("a", 64<<10)
	for _, n := range []*testNode{w, f} {
		before := len(app.requests())
		rec := visit(t, n, "GET", viewHost(w, c.ViewID), target, "", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("a 64 KiB target through %s = %d %.300s", n.node.Self().Name, rec.Code, rec.Body)
		}
		seen := app.requests()[before:]
		if len(seen) != 1 || seen[0].Target != target {
			t.Errorf("through %s the app saw %d requests, the target intact: %v", n.node.Self().Name, len(seen), len(seen) == 1 && seen[0].Target == target)
		}
	}
}

// publicListener serves n's public handler as serve() does (newPublicServer),
// with a read timeout of d instead of httpapi.UploadReadTimeout, and
// returns its address.
func publicListener(t *testing.T, n *testNode, d time.Duration) string {
	t.Helper()
	srv := httptest.NewUnstartedServer(n.public)
	srv.Config.ReadHeaderTimeout = 10 * time.Second
	srv.Config.ReadTimeout = d
	srv.Config.IdleTimeout = 2 * time.Minute
	srv.Start()
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String()
}

// trickleUpload uploads a file to the site editID on the base domain at
// addr, promising 1 MiB and sending a byte every 50 ms until the answer
// comes, and returns that answer's status and body.
func trickleUpload(t *testing.T, addr, editID, pw string) (int, string) {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(30 * time.Second))
	head := "POST /api/sites/" + editID + "/files HTTP/1.1\r\nHost: " + rigBase + "\r\nX-Edit-Password: " + pw +
		"\r\nContent-Type: multipart/form-data; boundary=b\r\nContent-Length: 1048576\r\n\r\n" +
		"--b\r\nContent-Disposition: form-data; name=\"files\"; filename=\"slow.txt\"\r\nContent-Type: text/plain\r\n\r\n"
	if _, err := io.WriteString(c, head); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				if _, err := c.Write([]byte("x")); err != nil {
					return
				}
			}
		}
	}()
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("no answer to a trickled upload: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// A forwarded upload whose body outlasts the follower's own read deadline
// gets what the writer answers an upload that ran out of time (sites.go's
// errUploadTimedOut, 408), never the gate's 503: the
// follower's clock starts first, so it always cuts before the writer's. The
// follower logs it as the visitor's side, at Debug, never as the writer not
// answering. A writer that is gone is still the gate's 503.
func TestForwardedUploadTimesOutAsTheWriterWould(t *testing.T) {
	t.Parallel()
	w, fs, root := bootCluster(t, 1)
	f := fs[0]
	waitSynced(t, w, f, 2*time.Minute)
	serveOn(t, w, w, f)
	s, pw := newSite(t, root.Store, "<p>slow</p>")

	const deadline = 500 * time.Millisecond
	wantCode, want := trickleUpload(t, publicListener(t, w, deadline), s.EditID, pw)
	if wantCode != http.StatusRequestTimeout || !strings.Contains(want, "send the files in several requests") {
		t.Fatalf("the writer's own answer to a slow upload = %d %s", wantCode, want)
	}
	code, got := trickleUpload(t, publicListener(t, f, deadline), s.EditID, pw)
	if code != wantCode || got != want {
		t.Errorf("a slow upload through the follower = %d %s, want the writer's %d %s", code, got, wantCode, want)
	}
	logs := f.logs.String()
	if strings.Contains(logs, "the writer did not answer a forward") {
		t.Errorf("the follower blamed the writer for its own read deadline:\n%s", tail(logs))
	}
	if !strings.Contains(logs, "level=DEBUG msg=\"cluster: the visitor's side of a forward ended") {
		t.Errorf("the follower did not log the visitor's side of the forward at Debug:\n%s", tail(logs))
	}

	// The writer stops, and its Caddy with it: a whole upload is the gate's.
	w.intake.e.Store(nil)
	w.stop()
	body := "--b\r\nContent-Disposition: form-data; name=\"files\"; filename=\"a.txt\"\r\n\r\nquick\r\n--b--\r\n"
	rec := visit(t, f, "POST", rigBase, "/api/sites/"+s.EditID+"/files", body,
		map[string]string{"X-Edit-Password": pw, "Content-Type": "multipart/form-data; boundary=b"})
	isGate503(t, "an upload through the follower with the writer gone", rec.Code, rec.Header())
}

// wireBatch is what of a hits batch these tests read.
type wireBatch struct {
	Boot  string         `json:"boot"`
	Seq   uint64         `json:"seq"`
	Views map[string]int `json:"views"`
	Lines []struct {
		ViewID string `json:"v"`
	} `json:"lines"`
}

// tapped sums the views and lines of site id in the batches the tap holds,
// and describes every batch, by counts only. A batch the follower sent again
// counts once, as on the writer (AcceptHits): the follower does that when the
// answer was lost or late, and then sends the same bytes, or the test fails.
func tapped(t *testing.T, tap *hitsTap, id string) (views, lines int, seen string) {
	t.Helper()
	type key struct {
		peer, boot string
		seq        uint64
	}
	first := map[key][]byte{}
	var b strings.Builder
	for i, tb := range tap.recorded() {
		var wb wireBatch
		if err := json.Unmarshal(tb.body, &wb); err != nil {
			t.Fatalf("a batch is not JSON: %v", err)
		}
		v, l := wb.Views[id], 0
		for _, line := range wb.Lines {
			if line.ViewID == id {
				l++
			}
		}
		fmt.Fprintf(&b, "batch %d: boot %s, seq %d, %d views and %d lines of the site", i+1, wb.Boot, wb.Seq, v, l)
		k := key{tb.peer, wb.Boot, wb.Seq}
		if was, ok := first[k]; !ok {
			first[k] = tb.body
			views, lines = views+v, lines+l
		} else if b.WriteString(", sent again"); !bytes.Equal(was, tb.body) {
			t.Fatalf("a batch was sent again with other content:\n%s", b.String())
		}
		b.WriteString("\n")
	}
	if b.Len() == 0 {
		return views, lines, "no batch\n"
	}
	return views, lines, b.String()
}

// waitTapped waits until the batches at the tap hold exactly this many views
// and lines of site id. It fails at once when they hold more, which no later
// batch puts right, and after a minute when they hold less, each time with
// the batches and the follower's log.
func waitTapped(t *testing.T, tap *hitsTap, id string, views, lines int, heard *syncBuf) {
	t.Helper()
	start := time.Now()
	for {
		v, l, seen := tapped(t, tap, id)
		if v == views && l == lines {
			return
		}
		if d := time.Since(start); v > views || l > lines || d > time.Minute {
			t.Fatalf("after %v the writer was handed %d views and %d lines of site %s, want %d and %d\n%sthe follower's log:\n%s",
				d.Round(time.Millisecond), v, l, id, views, lines, seen, tail(heard.String()))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// dayLines counts the records in site id's day files in dir.
func dayLines(t *testing.T, dir, id string) int {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "sites", id, "analytics", "events", "*.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, p := range files {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		n += bytes.Count(b, []byte("\n"))
	}
	return n
}

// views is site id's view count in dir's stats.json; -1 without one.
func views(t *testing.T, dir, id string) int64 {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "sites", id, "stats.json"))
	if errors.Is(err, os.ErrNotExist) {
		return -1
	}
	if err != nil {
		t.Fatal(err)
	}
	var st store.Stats
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatal(err)
	}
	return st.Views
}

// Statistics are counted once, and no visitor's address or user agent is on
// the wire. On a file site A and a container
// site C, both collecting, the follower's Edge takes a navigation to A
// (counted on the follower, queued), a beacon event on A (the same), a
// navigation to C and one to A's path view (both forwarded, counted by the
// writer). While the writer holds the follower's batches, the follower has
// written no day file and no stats.json, and holds only the replicated
// salts; once they are applied, A has three records and two views, C one
// and one; no batch carries the address or the user agent; and the first
// batch, handed over again, changes nothing. A follower whose hits queue is
// not running drops a navigation, counts it and says so, and
// nothing of it reaches the writer: the counts above would show it.
//
// The follower's store refuses every write, so a hit handed to its own
// recorder would never become a day file. The follower's recorder is
// therefore flushed before the check, and its log must not show the write
// the store refused.
//
// Not parallel: slog's default logger is swapped for a moment, to hear the
// follower APIs built then (httpapi.New takes slog.Default()).
func TestHitsCountedOnceWithoutIPOnTheWire(t *testing.T) {
	w, fs, root := bootCluster(t, 1, func(r *rig) { r.over = oneDomain })
	f := fs[0]
	a, _ := newSite(t, root.Store, "<!doctype html><title>a</title>")
	c, _ := runApp(t, w, root)
	for _, s := range []*store.Site{a, c} {
		if err := root.Store.Update(s, func(m *store.Meta) error {
			m.Analytics = &store.Analytics{Enabled: true}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	waitSynced(t, w, f, 2*time.Minute)
	serveOn(t, w, w, f)
	aHost, cHost := viewHost(f, a.ViewID), viewHost(f, c.ViewID)

	// The follower's serving API again, and one whose hits queue never runs,
	// each built while slog's default logger is one of this test's.
	fheard, heard := &syncBuf{}, &syncBuf{}
	withDefaultLogger(fheard, func() { setAPI(t, f, f.st, oneDomain) })
	idle := &testNode{dir: f.dir, node: f.node}
	var idleAPI *httpapi.API
	var idleCfg config.Config
	withDefaultLogger(heard, func() { idleAPI, idleCfg = nodeAPI(t, idle, f.st, oneDomain) })
	idleCfg.HTTPOnly = false
	idle.edge = &edge.Edge{API: idleAPI, Cfg: idleCfg}
	if rec := visit(t, idle, "GET", aHost, "/", "", navigation); rec.Code != http.StatusOK {
		t.Fatalf("a navigation to A on the idle API = %d", rec.Code)
	}
	if s := heard.String(); !strings.Contains(s, "level=WARN") ||
		!strings.Contains(s, "this follower's statistics are dropped because its hits queue is not running") || !strings.Contains(s, "dropped=1") {
		t.Errorf("the idle drop was not said once, with its count:\n%s", s)
	}

	// 1. Counted on the follower, held by the writer.
	w.hits.holdBatches()
	if rec := visit(t, f, "GET", aHost, "/", "", navigation); rec.Code != http.StatusOK {
		t.Fatalf("a navigation to A = %d", rec.Code)
	}
	beacon := `{"type":"event","payload":{"url":"https://` + aHost + `/","name":"signup"}}`
	if rec := visit(t, f, "POST", aHost, "/_sitebin/analytics/send", beacon,
		map[string]string{"Content-Type": "text/plain", "User-Agent": browserUA, "Sec-Fetch-Site": "same-origin"}); rec.Code != http.StatusNoContent {
		t.Fatalf("a beacon on A = %d", rec.Code)
	}
	waitTapped(t, w.hits, a.ViewID, 1, 2, fheard)
	f.api.AnalyticsRecorder().Flush()
	if s := fheard.String(); strings.Contains(s, "analytics: writing records") {
		t.Errorf("the follower's own recorder had records to write:\n%s", s)
	}
	for _, rel := range []string{"stats.json", "analytics"} {
		if _, err := os.Lstat(filepath.Join(f.dir, "sites", a.ViewID, rel)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the follower wrote %s for A: %v", rel, err)
		}
	}
	if fsalts, wsalts := saltDates(t, f.dir), saltDates(t, w.dir); !slices.Equal(fsalts, wsalts) {
		t.Errorf("the follower holds the salts %v, the writer %v", fsalts, wsalts)
	}

	// 2. Forwarded, counted by the writer itself.
	if rec := visit(t, f, "GET", cHost, "/", "", navigation); rec.Code != http.StatusOK {
		t.Fatalf("a navigation to C = %d", rec.Code)
	}
	if rec := visit(t, f, "GET", rigBase, "/v/"+a.ViewID+"/", "", navigation); rec.Code != http.StatusOK {
		t.Fatalf("a navigation to A's path view = %d", rec.Code)
	}

	// 3. Applied: each counted once. The follower's queue ends first, which
	// sends what it still holds: a hit queued beside a forward would show.
	w.hits.release(t)
	f.stopHits()
	rec := w.api.AnalyticsRecorder()
	rec.Flush()
	check := func(when string) {
		t.Helper()
		if n := dayLines(t, w.dir, a.ViewID); n != 3 {
			t.Errorf("%s: A's day file holds %d records, want 3", when, n)
		}
		if n := dayLines(t, w.dir, c.ViewID); n != 1 {
			t.Errorf("%s: C's day file holds %d records, want 1", when, n)
		}
		if v := views(t, w.dir, a.ViewID); v != 2 {
			t.Errorf("%s: A has %d views, want 2", when, v)
		}
		if v := views(t, w.dir, c.ViewID); v != 1 {
			t.Errorf("%s: C has %d views, want 1", when, v)
		}
	}
	check("after the batches")
	batches := w.hits.recorded()
	for i, b := range batches {
		if bytes.Contains(b.body, []byte(visitorIP)) || bytes.Contains(b.body, []byte(browserUA)) || bytes.Contains(b.body, []byte("Chrome/")) {
			t.Errorf("batch %d carries the visitor's address or user agent: %s", i+1, b.body)
		}
	}

	// 4. The first batch again changes nothing.
	if err := w.api.AcceptHits(batches[0].peer, batches[0].body); err != nil {
		t.Fatalf("the first batch again: %v", err)
	}
	rec.Flush()
	check("after the first batch again")
}

// withDefaultLogger runs fn while slog's default logger writes to buf, and
// then restores it and the log package's output, which slog.SetDefault
// redirects and a SetDefault of the default logger does not put back.
func withDefaultLogger(buf *syncBuf, fn func()) {
	oldSlog, oldOut, oldFlags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, nil)))
	defer func() {
		slog.SetDefault(oldSlog)
		log.SetOutput(oldOut)
		log.SetFlags(oldFlags)
	}()
	fn()
}

// The writer's loss, by design. With the writer
// and its intake gone, the follower serves content from its copy and
// answers what is the writer's (the base domain, a container, a path view)
// with the gate's 503, each within the 5 s dial and a margin. Past
// PromotableContact it is not promotable, and says why, while it stays in
// rotation; past the staleness limit (2 min here) it leaves the rotation:
// content is 503 and its health listener says so. Once the writer is back,
// the follower returns to rotation after its catch-up, and forwards answer
// again.
func TestWriterGone(t *testing.T) {
	t.Parallel()
	clock := &offsetClock{}
	w, fs, root := bootCluster(t, 1, func(r *rig) {
		r.over, r.fnow, r.staleAfter = oneDomain, clock.Now, 2*time.Minute
	})
	f := fs[0]
	c, _ := runApp(t, w, root)
	waitSynced(t, w, f, 2*time.Minute)
	serveOn(t, w, w, f)
	plain := viewHost(f, root.Sites["plain"].ViewID)
	if rec := visit(t, f, "GET", rigBase, "/", "", nil); rec.Code != http.StatusOK {
		t.Fatalf("the landing page through the follower before = %d", rec.Code)
	}
	gone := []struct{ name, host, target string }{
		{"the base domain", rigBase, "/"},
		{"a container site", viewHost(f, c.ViewID), "/"},
		{"a path view", rigBase, "/v/" + root.Sites["plain"].ViewID + "/"},
	}

	// The writer stops, and its Caddy with it.
	w.intake.e.Store(nil)
	w.stop()

	// 1. Content from the follower's copy; the writer's routes are the
	// gate's 503, in time.
	if rec := visit(t, f, "GET", plain, "/a/b/c.txt", "", nil); rec.Code != http.StatusOK || rec.Body.String() != "nested" {
		t.Errorf("content on the follower = %d %q", rec.Code, rec.Body)
	}
	for _, g := range gone {
		start := time.Now()
		rec := visit(t, f, "GET", g.host, g.target, "", nil)
		if d := time.Since(start); d > 6*time.Second {
			t.Errorf("%s took %v to answer", g.name, d)
		}
		isGate503(t, g.name, rec.Code, rec.Header())
		if rec.Header().Get("Cache-Control") != "no-store" || !strings.Contains(rec.Body.String(), "Temporarily unavailable") {
			t.Errorf("%s: Cache-Control %q, page %.200s", g.name, rec.Header().Get("Cache-Control"), rec.Body)
		}
	}

	// 2. 61 s after the last contact: not promotable, still in rotation.
	contact := f.node.Replica().Progress().Contact
	if contact.IsZero() {
		t.Fatal("the follower never had contact with the writer")
	}
	at := func(d time.Duration) { clock.off.Store(int64(time.Until(contact.Add(d)))) }
	at(61 * time.Second)
	cur := f.node.Currency()
	const reason = "no contact with the writer for 1m1s; promotable cannot be known"
	if cur.Promotable || !slices.Contains(cur.Reasons, reason) {
		t.Errorf("at +61 s: promotable %v, reasons %q; want not promotable, with %q", cur.Promotable, cur.Reasons, reason)
	}
	if !f.node.InRotation() {
		t.Errorf("at +61 s the follower left the rotation: %q", cur.Reasons)
	}

	// 3. Past the staleness limit: out of rotation, content refused, the
	// health listener says so.
	at(2*time.Minute + time.Second)
	if f.node.InRotation() {
		t.Fatalf("at +2 min 1 s the follower is still in rotation: %q", f.node.Currency().Reasons)
	}
	rec := visit(t, f, "GET", plain, "/a/b/c.txt", "", nil)
	isGate503(t, "content out of rotation", rec.Code, rec.Header())
	if code := healthStatus(t, f, "/serve"); code != http.StatusServiceUnavailable {
		t.Errorf("the follower's health /serve = %d, want 503", code)
	}

	// 4. The writer comes back: after its catch-up the follower is in
	// rotation again, and forwards answer.
	w2 := bootNode(t, w.dir, w.addr, w.opts)
	w2.intake, w2.hits, w2.apps = w.intake, w.hits, w.apps
	rewire(w2, root)
	serveWriter(t, w2, root.Store, oneDomain)
	waitFor(t, 2*time.Minute, "the follower back in rotation", f.node.InRotation)
	waitFor(t, time.Minute, "a forward answered again", func() bool {
		return visit(t, f, "GET", rigBase, "/", "", nil).Code == http.StatusOK
	})
	for _, g := range gone {
		if rec := visit(t, f, "GET", g.host, g.target, "", nil); rec.Code != http.StatusOK {
			t.Errorf("%s once the writer is back = %d %.200s", g.name, rec.Code, rec.Body)
		}
	}
	if code := healthStatus(t, f, "/serve"); code != http.StatusOK {
		t.Errorf("the follower's health /serve once the writer is back = %d, want 200", code)
	}
}

// healthStatus asks n's health listener for path.
func healthStatus(t *testing.T, n *testNode, path string) int {
	t.Helper()
	cli := &http.Client{Timeout: 10 * time.Second}
	resp, err := cli.Get("http://" + n.health + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

// A writer switched off answers only what its followers forward to it,
// end to end: a create through the follower, which
// serves, is the writer's 201; at the writer's own Edge it is the gate's
// 503. The writer's health listener says it is not the writer to send to,
// the follower's that it serves.
func TestSwitchedOffWriterServesForwardsEndToEnd(t *testing.T) {
	t.Parallel()
	w, fs, root := bootCluster(t, 1)
	f := fs[0]
	waitSynced(t, w, f, 2*time.Minute)
	serveOn(t, w, w, f)
	if err := cliServe(w.dir, io.Discard, []string{"off", w.node.Self().Name}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, time.Minute, "the writer out of rotation", func() bool {
		w.node.PollOnce(context.Background())
		return !w.node.InRotation()
	})
	if !f.node.InRotation() {
		t.Fatal("the follower left the rotation with the writer")
	}

	rec := visit(t, f, "POST", rigBase, "/api/sites", "", nil)
	var made struct {
		ID string `json:"id"`
	}
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &made) != nil {
		t.Fatalf("a create through the follower = %d %s", rec.Code, rec.Body)
	}
	if _, err := root.Store.ByViewID(made.ID); err != nil {
		t.Errorf("the site is not in the writer's store: %v", err)
	}
	rec = visit(t, w, "POST", rigBase, "/api/sites", "", nil)
	isGate503(t, "a create at the switched-off writer", rec.Code, rec.Header())

	for _, h := range []struct {
		n    *testNode
		path string
		want int
	}{{w, "/writer", 503}, {f, "/serve", 200}} {
		if code := healthStatus(t, h.n, h.path); code != h.want {
			t.Errorf("%s's health %s = %d, want %d", h.n.node.Self().Name, h.path, code, h.want)
		}
	}
}

// caddyFiles records the files below dir's caddy/ that replicate (node-local
// and temporary ones left out), with their bytes and mtimes: an emptied
// folder is no unit, so folders are not compared.
func caddyFiles(t *testing.T, dir string) map[string]storetest.Node {
	t.Helper()
	out := map[string]storetest.Node{}
	for p, n := range storetest.Take(t, dir, featured.SnapshotOptions()) {
		if strings.HasPrefix(p, "caddy/") && n.Type == "file" {
			out[p] = storetest.Node{Type: n.Type, Size: n.Size, Mtime: n.Mtime, SHA: n.SHA}
		}
	}
	return out
}

// sameCaddyFiles fails the test unless the follower holds the writer's
// Caddy files, bytes and mtimes.
func sameCaddyFiles(t *testing.T, w, f *testNode, when string) {
	t.Helper()
	if d := storetest.Diff(caddyFiles(t, w.dir), caddyFiles(t, f.dir)); len(d) > 0 {
		t.Errorf("%s, the follower's Caddy files differ from the writer's:\n%s", when, strings.Join(d, "\n"))
	}
}

// Caddy's storage goes through the writer: a key
// stored through the follower's own storage route, as its Caddy's module
// asks it, lands on the writer, and the follower's copy arrives with the
// writer's mtime; a lock taken through the follower holds on the writer,
// whose own lock is refused until the unlock. A folder deleted through the
// follower while the writer holds files in it stays whole;
// certmagic's order, its files and then the emptied folder, removes both.
func TestCaddyStorageThroughTheWriter(t *testing.T) {
	t.Parallel()
	w, fs, _ := bootCluster(t, 1)
	f := fs[0]
	waitSynced(t, w, f, 2*time.Minute)

	const folder = "certificates/local/through.test"
	k1, k2 := folder+"/through.test.crt", folder+"/through.test.key"
	for _, k := range []string{k1, k2} {
		if rec := storageAt(t, f, "PUT", "store", url.Values{"key": {k}}, []byte("pem of "+k)); rec.Code != http.StatusNoContent {
			t.Fatalf("store %s through the follower = %d %s", k, rec.Code, rec.Body)
		}
		if b, err := os.ReadFile(filepath.Join(w.dir, "caddy", filepath.FromSlash(k))); err != nil || string(b) != "pem of "+k {
			t.Fatalf("the writer holds %q for %s: %v", b, k, err)
		}
	}
	waitApplied(t, w, f)
	sameCaddyFiles(t, w, f, "after the stores")

	// A lock through the follower is the writer's.
	const name = "issue_cert_through.test"
	tok := lockToken(t, "the lock through the follower", storageAt(t, f, "POST", "lock", url.Values{"name": {name}}, nil))
	if rec := storageAt(t, w, "POST", "lock", url.Values{"name": {name}}, nil); rec.Code != http.StatusConflict {
		t.Errorf("the writer's own lock while the follower holds it = %d %s, want 409", rec.Code, rec.Body)
	}
	if rec := storageAt(t, f, "POST", "unlock", url.Values{"name": {name}, "token": {tok}}, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("the unlock through the follower = %d %s", rec.Code, rec.Body)
	}
	wtok := lockToken(t, "the writer's own lock after the unlock", storageAt(t, w, "POST", "lock", url.Values{"name": {name}}, nil))
	if rec := storageAt(t, w, "POST", "unlock", url.Values{"name": {name}, "token": {wtok}}, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("the writer's unlock = %d %s", rec.Code, rec.Body)
	}

	// A follower's delete of a folder that is not empty on the writer
	// leaves the writer's files whole.
	if rec := storageAt(t, f, "POST", "delete", url.Values{"key": {folder}}, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("delete of the folder through the follower = %d %s", rec.Code, rec.Body)
	}
	for _, k := range []string{k1, k2} {
		if _, err := os.Stat(filepath.Join(w.dir, "caddy", filepath.FromSlash(k))); err != nil {
			t.Errorf("a follower's delete of a non-empty folder removed the writer's %s: %v", k, err)
		}
	}
	// The files first, then the emptied folder: both go.
	for _, k := range []string{k1, k2, folder} {
		if rec := storageAt(t, f, "POST", "delete", url.Values{"key": {k}}, nil); rec.Code != http.StatusNoContent {
			t.Fatalf("delete %s through the follower = %d %s", k, rec.Code, rec.Body)
		}
	}
	if _, err := os.Lstat(filepath.Join(w.dir, "caddy", filepath.FromSlash(folder))); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the writer still holds the deleted folder: %v", err)
	}
	waitApplied(t, w, f)
	sameCaddyFiles(t, w, f, "after the deletes")
	if _, err := os.Lstat(filepath.Join(f.dir, "caddy", filepath.FromSlash(folder))); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the follower still holds the deleted folder: %v", err)
	}
}

// An Edge sets the security headers of the site's trust state, as the
// Caddyfile's matchers split the answers: an untrusted site may be framed by
// no one, a trusted file site only by its own pages, and a trusted container
// is left to its app's own policy, on every address of its ports. A path view
// serves files only, so a trusted site there gets the file site's headers.
func TestEdgeSetsTheHeadersOfTheTrustState(t *testing.T) {
	t.Parallel()
	w, _, root := bootCluster(t, 0)
	c, _ := runApp(t, w, root)
	if err := root.Store.SetTrusted(c, true); err != nil {
		t.Fatal(err)
	}
	serveOn(t, w, w)

	id := func(role string) string { return root.Sites[role].ViewID }
	check := func(name, host, target, framing, referrer string) {
		t.Helper()
		rec := visit(t, w, "GET", host, target, "", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: answered %d, want 200: %.300s", name, rec.Code, rec.Body)
		}
		csp := rec.Header().Get("Content-Security-Policy")
		switch {
		case framing == "" && strings.Contains(csp, "frame-ancestors"):
			t.Errorf("%s: the policy restricts framing, the app's own should decide: %q", name, csp)
		case framing != "" && !strings.Contains(csp, framing):
			t.Errorf("%s: the policy lacks %s: %q", name, framing, csp)
		}
		if got := rec.Header().Get("Referrer-Policy"); got != referrer {
			t.Errorf("%s: Referrer-Policy is %q, want %q", name, got, referrer)
		}
	}
	check("an untrusted site", viewHost(w, id("plain")), "/", "frame-ancestors 'none'", "no-referrer")
	check("a trusted file site", viewHost(w, id("trusted")), "/", "frame-ancestors 'self'", "strict-origin-when-cross-origin")
	check("a trusted container", viewHost(w, id("container")), "/", "", "strict-origin-when-cross-origin")
	addrs := root.Sites["container"].Meta.Addresses
	if len(addrs) != 2 || addrs[1].Label == id("container") {
		t.Fatalf("the container's addresses are %+v, want its own and a further one", addrs)
	}
	check("a trusted container's further address", viewHost(w, addrs[1].Label), "/", "", "strict-origin-when-cross-origin")

	setAPI(t, w, w.st, oneDomain)
	check("a trusted site's path view", rigBase, "/v/"+id("trusted")+"/", "frame-ancestors 'self'", "strict-origin-when-cross-origin")
}

// A follower that lacks a site the writer has, here because the writer is not
// ready to have it copied, stays in rotation for the others. Each address of
// that site is answered by the writer, from the first request until the copy
// is in, and its domains get their certificates here. Never "not found": the
// site is not gone. With the writer out of reach the answer is the gate's 503,
// and a site that is gone is not found.
func TestAnAddressOfASiteThatIsNotHereIsNeverNotFound(t *testing.T) {
	t.Parallel()
	var slow, ready atomic.Bool
	w, fs, root := bootCluster(t, 1, func(r *rig) { r.version = "1.2.3" }, quietRuns, func(r *rig) {
		digests := r.writer
		slowChunks(&slow)(r)
		chunks := r.writer
		r.writer = func(o *repl.WriterOptions) { digests(o); chunks(o) }
	})
	f, st := fs[0], root.Store
	c, app := runApp(t, w, root)
	plain, _ := newSite(t, st, "<!doctype html><title>beside</title>")
	files, _ := newSite(t, st, "<!doctype html><title>files</title>")
	for _, a := range []struct {
		s    *store.Site
		addr string
	}{{c, "app.example"}, {plain, "shared.example"}, {c, "shared.example/app"}, {files, "files.example"}} {
		if err := errors.Join(st.AddDomain(a.s, a.addr), st.DefaultDomainTarget(a.s, a.addr)); err != nil {
			t.Fatal(err)
		}
	}
	c, err := st.ByViewID(c.ViewID)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(c.Meta.Addresses, func(a store.Address) bool { return a.Endpoint == "admin:9090" })
	if i < 0 || c.Meta.Addresses[i].Label == c.ViewID {
		t.Fatalf("no address of its own for the second port: %+v", c.Meta.Addresses)
	}
	waitSynced(t, w, f, 2*time.Minute)
	serveOn(t, w, w, f)

	addresses := []struct{ name, host, target string }{
		{"the generated address", viewHost(w, c.ViewID), "/"},
		{"the second port's address", viewHost(w, c.Meta.Addresses[i].Label), "/"},
		{"the custom domain", "app.example", "/"},
		{"the custom domain with a path", "shared.example", "/app/x"},
	}
	certificate := func(domain string) int {
		rec := httptest.NewRecorder()
		f.internal.ServeHTTP(rec, httptest.NewRequest("GET", "/internal/tls-check?domain="+domain, nil))
		return rec.Code
	}
	certificates := func(when string, want int) {
		t.Helper()
		if code := certificate("app.example"); code != want {
			t.Errorf("%s: a certificate for the custom domain = %d, want %d", when, code, want)
		}
		if code := certificate("shared.example"); code != http.StatusOK { // also another site's
			t.Errorf("%s: a certificate for the shared domain = %d", when, code)
		}
		if code := certificate("unknown.example"); code != http.StatusNotFound {
			t.Errorf("%s: a certificate for a domain nobody attached = %d", when, code)
		}
	}
	byTheWriter := func(when string) {
		t.Helper()
		for _, a := range addresses {
			before := len(app.requests())
			row := routeRow{name: when + ": " + a.name, want: http.StatusOK, read: true, twice: []string{"X-Content-Type-Options"}}
			sameAnswer(t, row, visit(t, w, "GET", a.host, a.target, "", navigation), visit(t, f, "GET", a.host, a.target, "", navigation))
			if n := len(app.requests()) - before; n != 2 {
				t.Errorf("%s: %s: the app saw %d of the two requests", when, a.name, n)
			}
		}
		for _, r := range []routeRow{
			{name: "the opt-out page", method: "GET", target: "/_sitebin/analytics/opt-out", want: http.StatusOK},
			{name: "the opt-out", method: "POST", target: "/_sitebin/analytics/opt-out", body: "action=out", want: http.StatusOK},
			{name: "the tracker", method: "GET", target: "/_sitebin/analytics.js", want: http.StatusOK},
			{name: "going on past the warning page", method: "POST", target: "/_sitebin/continue", body: "redirect=%2Fx", want: http.StatusSeeOther},
		} {
			r.name, r.read = when+": "+r.name, true
			r.hdr = merged(navigation, map[string]string{"Sec-Fetch-Site": "same-origin", "Content-Type": "application/x-www-form-urlencoded"})
			sameAnswer(t, r, visit(t, w, r.method, "app.example", r.target, r.body, r.hdr), visit(t, f, r.method, "app.example", r.target, r.body, r.hdr))
		}
		// What is beside it on the same host is still answered here.
		served := w.intake.served.Load()
		if rec := visit(t, f, "GET", "shared.example", "/", "", navigation); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "beside") {
			t.Errorf("%s: the other site on the shared domain = %d: %.200s", when, rec.Code, rec.Body)
		}
		if w.intake.served.Load() != served {
			t.Errorf("%s: the other site on the shared domain went to the writer", when)
		}
	}
	byTheWriter("the site is here") // the control
	certificates("the site is here", http.StatusOK)

	unit := store.SiteUnit(c.ViewID)
	w.node.SetSiteReady(func(site string) (bool, error) { return site != c.ViewID || ready.Load(), nil })
	lose := func() {
		t.Helper()
		if err := os.RemoveAll(filepath.Join(f.dir, "sites", c.ViewID)); err != nil {
			t.Fatal(err)
		}
		w.node.Journal().Mark(unit, true)
		waitFor(t, time.Minute, "the site being held back", func() bool { return !f.node.Serves(c.ViewID) })
	}
	lose()
	byTheWriter("held back")
	certificates("held back", http.StatusOK)

	// The writer is out of reach.
	e := w.intake.e.Swap(nil)
	for _, a := range addresses {
		rec := visit(t, f, "GET", a.host, a.target, "", navigation)
		isGate503(t, a.name+" without the writer", rec.Code, rec.Header())
	}
	w.intake.e.Store(e)
	certificates("without the writer", http.StatusOK)

	time.Sleep(ServingLag + time.Second) // past it, a change that is not applied makes a node late
	if cur := f.node.Currency(); !cur.InRotation {
		t.Fatalf("the follower left the rotation: %+v", cur)
	}
	byTheWriter("held back for longer")

	// The writer is ready, and the copy takes its time.
	slow.Store(true)
	ready.Store(true)
	w.node.Journal().Mark(unit, true)
	looks := 0
	waitFor(t, 2*time.Minute, "the copy", func() bool {
		here := f.node.Serves(c.ViewID)
		for _, a := range addresses {
			if code := visit(t, f, "GET", a.host, a.target, "", navigation).Code; code != http.StatusOK && code != http.StatusServiceUnavailable {
				t.Fatalf("%s while the copy runs = %d", a.name, code)
			}
		}
		certificates("while the copy runs", http.StatusOK)
		looks++
		return here || t.Failed()
	})
	slow.Store(false)
	if looks < 3 {
		t.Errorf("only %d looks at the running copy", looks)
	}
	waitSynced(t, w, f, 2*time.Minute)
	byTheWriter("the copy is in")

	// A file site this node lost: the writer serves its files.
	if err := os.RemoveAll(filepath.Join(f.dir, "sites", files.ViewID)); err != nil {
		t.Fatal(err)
	}
	served := w.intake.served.Load()
	sameAnswer(t, routeRow{name: "a file site", want: http.StatusOK, read: true},
		visit(t, w, "GET", "files.example", "/", "", navigation), visit(t, f, "GET", "files.example", "/", "", navigation))
	if n := w.intake.served.Load() - served; n != 1 {
		t.Errorf("the file site's page went to the writer %d times, want once", n)
	}
	w.node.Journal().Mark(store.SiteUnit(files.ViewID), true)
	waitSynced(t, w, f, 2*time.Minute)

	// The site is gone, and nobody has it.
	ready.Store(false)
	lose()
	if err := st.Delete(c); err != nil {
		t.Fatal(err)
	}
	waitSynced(t, w, f, 2*time.Minute)
	for _, a := range addresses {
		if a.host == "shared.example" {
			continue // the other site's again
		}
		if rec := visit(t, f, "GET", a.host, a.target, "", navigation); rec.Code != http.StatusNotFound {
			t.Errorf("%s of a deleted site = %d, want 404", a.name, rec.Code)
		}
	}
	certificates("the site is gone", http.StatusNotFound)
	if !f.node.InRotation() {
		t.Error("the follower left the rotation")
	}
}
