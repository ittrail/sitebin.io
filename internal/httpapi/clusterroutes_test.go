package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/storetest"
)

// The route table of a cluster node: what a follower answers itself and what
// it forwards to the writer through ext.ClusterRouter.

// forwardCall is one request the router was handed.
type forwardCall struct {
	method string
	fw     ext.Forwarded
	body   string
}

// fakeRouterNode is fakeNode with a router: Forward records the request and
// answers 200 "forwarded", or, when unreachable is set, returns
// ext.ErrWriterUnreachable having written nothing.
type fakeRouterNode struct {
	*fakeNode
	unreachable atomic.Bool
	mu          sync.Mutex
	calls       []forwardCall
}

func newFakeRouterNode(follower, inRotation bool) *fakeRouterNode {
	return &fakeRouterNode{fakeNode: newFakeNode(follower, inRotation)}
}

func (n *fakeRouterNode) Forward(w http.ResponseWriter, r *http.Request, f ext.Forwarded) error {
	body, _ := io.ReadAll(r.Body)
	n.mu.Lock()
	n.calls = append(n.calls, forwardCall{method: r.Method, fw: f, body: string(body)})
	n.mu.Unlock()
	if n.unreachable.Load() {
		return ext.ErrWriterUnreachable
	}
	w.WriteHeader(http.StatusOK)
	io.WriteString(w, "forwarded")
	return nil
}

func (n *fakeRouterNode) PeerToken() string { return "tok-123" }

// take returns the calls recorded so far and forgets them.
func (n *fakeRouterNode) take() []forwardCall {
	n.mu.Lock()
	defer n.mu.Unlock()
	c := n.calls
	n.calls = nil
	return c
}

// isForwarded fails the test unless w is the router's answer and the router
// was handed exactly this one request.
func isForwarded(t *testing.T, what string, w *httptest.ResponseRecorder, n *fakeRouterNode, want forwardCall) {
	t.Helper()
	calls := n.take()
	if w.Code != 200 || w.Body.String() != "forwarded" {
		t.Errorf("%s = %d %q, want the router's answer", what, w.Code, w.Body.String())
	}
	if len(calls) != 1 {
		t.Errorf("%s: the router was called %d times, want once", what, len(calls))
		return
	}
	if calls[0] != want {
		t.Errorf("%s: the router got %+v, want %+v", what, calls[0], want)
	}
}

// tableMux is a mux holding exactly the table's public patterns: it matches a
// request as Public's mux does (the provider's routes aside, which are the
// writer's anyway).
func tableMux() *http.ServeMux {
	m := http.NewServeMux()
	for p := range publicRoutes {
		m.Handle(p, http.NotFoundHandler())
	}
	return m
}

// --- the table ----------------------------------------------------------------------

// routeSource names a function that registers routes, by file, and the
// table its patterns belong to.
type routeSource struct {
	file, fn string
	table    map[string]routeClass
	name     string
}

var routeSources = []routeSource{
	{"server.go", "Public", publicRoutes, "publicRoutes"},
	{"mcpoauth.go", "mcpDiscoveryRoutes", publicRoutes, "publicRoutes"},
	{"server.go", "Internal", internalRoutes, "internalRoutes"},
}

// muxReaders are the functions the mux is handed to that only read it: the
// gates and routeOf match requests against it, the apex guard serves
// through it. The table test follows the mux into each of them, under the
// name it has there, and checks that none registers a route or hands the
// mux on to anything but a route source or another reader.
var muxReaders = map[string]bool{"gatePublic": true, "gateInternal": true, "viewApexGuard": true, "routeOf": true}

// muxArg is the position at which call hands the variable name to its
// callee, -1 when it does not. The variable as the receiver of its own
// methods (mux.Handler, mux.ServeHTTP) is not handed on.
func muxArg(call *ast.CallExpr, name string) int {
	for i, a := range call.Args {
		if id, ok := a.(*ast.Ident); ok && id.Name == name {
			return i
		}
	}
	return -1
}

// paramName is the name of fn's i-th parameter, "" when it has none.
func paramName(fn *ast.FuncDecl, i int) string {
	var names []string
	for _, f := range fn.Type.Params.List {
		for _, n := range f.Names {
			names = append(names, n.Name)
		}
	}
	if i < len(names) {
		return names[i]
	}
	return ""
}

// calleeName is the name a call is made by: the method or function name.
func calleeName(call *ast.CallExpr) string {
	switch f := call.Fun.(type) {
	case *ast.SelectorExpr:
		return f.Sel.Name
	case *ast.Ident:
		return f.Name
	}
	return fmt.Sprintf("%T", call.Fun)
}

// Every pattern the core registers on Public's and Internal's mux is a key of
// its table, and no key names a route that is gone. The source is parsed, so a
// new mux.Handle needs a table entry before anything else passes.
func TestRouteTableClassifiesEveryRoute(t *testing.T) {
	fset := token.NewFileSet()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	consts := map[string]ast.Expr{}
	funcs := map[string]*ast.FuncDecl{} // "file:fn"
	srcs := map[string][]byte{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.GenDecl:
				if d.Tok != token.CONST {
					continue
				}
				for _, s := range d.Specs {
					vs := s.(*ast.ValueSpec)
					for i, id := range vs.Names {
						if i < len(vs.Values) {
							consts[id.Name] = vs.Values[i]
						}
					}
				}
			case *ast.FuncDecl:
				funcs[name+":"+d.Name.Name] = d
			}
		}
	}
	for _, s := range routeSources {
		b, err := os.ReadFile(s.file)
		if err != nil {
			t.Fatal(err)
		}
		srcs[s.file] = b
	}

	registered := map[string]map[string]bool{"publicRoutes": {}, "internalRoutes": {}}
	providerPatterns := 0
	funcNamed := func(name string) *ast.FuncDecl {
		for key, f := range funcs {
			if strings.HasSuffix(key, ":"+name) {
				return f
			}
		}
		return nil
	}
	// A function handed the mux may register on it: it must be parsed here
	// (routeSources) or be one that only reads it (muxReaders), and a reader
	// is followed in turn, under the name its parameter gives the mux.
	type handoff struct{ fn, param string }
	var readerQueue []handoff
	handed := map[handoff]bool{}
	reached := map[string]bool{}
	handOn := func(owner string, body *ast.BlockStmt, name string) {
		ast.Inspect(body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			i := muxArg(call, name)
			if i < 0 {
				return true
			}
			callee := calleeName(call)
			if slices.ContainsFunc(routeSources, func(r routeSource) bool { return r.fn == callee }) {
				return true
			}
			if !muxReaders[callee] {
				t.Errorf("%s passes the mux to %s: add it to routeSources if it registers routes, or to muxReaders if it only reads the mux", owner, callee)
				return true
			}
			reached[callee] = true
			fn := funcNamed(callee)
			if fn == nil || fn.Body == nil {
				t.Errorf("%s passes the mux to %s, which the test cannot find", owner, callee)
				return true
			}
			if p := paramName(fn, i); p != "" && p != "_" && !handed[handoff{callee, p}] {
				handed[handoff{callee, p}] = true
				readerQueue = append(readerQueue, handoff{callee, p})
			}
			return true
		})
	}
	for _, s := range routeSources {
		fn := funcs[s.file+":"+s.fn]
		if fn == nil || fn.Body == nil {
			t.Fatalf("%s has no func %s: update routeSources", s.file, s.fn)
		}
		// The loops whose variable a pattern may name: for _, v := range
		// []string{...}, with the body the variable is bound in.
		type binding struct {
			name string
			vals []ast.Expr
			body *ast.BlockStmt
		}
		var bindings []binding
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			rs, ok := n.(*ast.RangeStmt)
			if !ok {
				return true
			}
			lit, ok := rs.X.(*ast.CompositeLit)
			if !ok {
				return true
			}
			if v, ok := rs.Value.(*ast.Ident); ok {
				bindings = append(bindings, binding{v.Name, lit.Elts, rs.Body})
			}
			return true
		})
		var resolve func(e ast.Expr) ([]string, bool)
		resolve = func(e ast.Expr) ([]string, bool) {
			switch e := e.(type) {
			case *ast.BasicLit:
				if e.Kind != token.STRING {
					return nil, false
				}
				v, err := strconv.Unquote(e.Value)
				return []string{v}, err == nil
			case *ast.ParenExpr:
				return resolve(e.X)
			case *ast.BinaryExpr:
				if e.Op != token.ADD {
					return nil, false
				}
				xs, ok1 := resolve(e.X)
				ys, ok2 := resolve(e.Y)
				if !ok1 || !ok2 {
					return nil, false
				}
				var out []string
				for _, x := range xs {
					for _, y := range ys {
						out = append(out, x+y)
					}
				}
				return out, true
			case *ast.Ident:
				// The innermost loop that binds the name around this use.
				var best *binding
				for i := range bindings {
					b := &bindings[i]
					if b.name == e.Name && b.body.Pos() <= e.Pos() && e.Pos() < b.body.End() {
						if best == nil || b.body.Pos() > best.body.Pos() {
							best = b
						}
					}
				}
				if best != nil {
					var out []string
					for _, v := range best.vals {
						vs, ok := resolve(v)
						if !ok {
							return nil, false
						}
						out = append(out, vs...)
					}
					return out, true
				}
				if c, ok := consts[e.Name]; ok {
					return resolve(c)
				}
			}
			return nil, false
		}
		src := srcs[s.file]
		handOn(s.fn, fn.Body, "mux")
		ast.Inspect(fn.Body, func(n ast.Node) bool {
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
			text := string(src[fset.Position(arg.Pos()).Offset:fset.Position(arg.End()).Offset])
			pats, ok := resolve(arg)
			if !ok {
				// The provider's routes, on the base domain: the one pattern
				// the core does not know, forwarded as any unknown one.
				if s.fn == "Public" && text == "pattern" {
					providerPatterns++
					return true
				}
				t.Errorf("%s (%s, %s): a pattern the test cannot resolve; classify it in %s and teach the test", text, s.file, s.fn, s.name)
				return true
			}
			for _, p := range pats {
				registered[s.name][p] = true
				if _, ok := s.table[p]; !ok {
					t.Errorf("classify %q (%s, %s) in %s: local, forward or refuse", p, s.file, s.fn, s.name)
				}
			}
			return true
		})
	}
	if providerPatterns != 1 {
		t.Errorf("found the provider's computed pattern %d times, want once", providerPatterns)
	}
	// Each reader hands the mux on only as a route source does.
	for len(readerQueue) > 0 {
		h := readerQueue[0]
		readerQueue = readerQueue[1:]
		handOn(h.fn, funcNamed(h.fn).Body, h.param)
	}
	// The readers register nothing on any mux, and each is one the mux
	// actually reaches.
	for name := range muxReaders {
		fn := funcNamed(name)
		if fn == nil || fn.Body == nil {
			t.Errorf("muxReaders names %s, but no such func exists", name)
			continue
		}
		if !reached[name] {
			t.Errorf("muxReaders names %s, but nothing hands it the mux", name)
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok && (sel.Sel.Name == "Handle" || sel.Sel.Name == "HandleFunc") {
					t.Errorf("%s registers a route (%s): it is not a reader; add it to routeSources", name, sel.Sel.Name)
				}
			}
			return true
		})
	}
	if n := len(registered["publicRoutes"]); n < 50 {
		t.Fatalf("found only %d public patterns; the parse is broken", n)
	}
	if n := len(registered["internalRoutes"]); n < 4 {
		t.Fatalf("found only %d internal patterns; the parse is broken", n)
	}
	for name, table := range map[string]map[string]routeClass{"publicRoutes": publicRoutes, "internalRoutes": internalRoutes} {
		for p := range table {
			if !registered[name][p] {
				t.Errorf("%s classifies %q, but nothing registers it", name, p)
			}
		}
	}
	// Every key is a pattern the mux takes, and none clashes with another.
	tableMux()
}

// --- a follower's routes ------------------------------------------------------------

// tableIP is the visitor's address in every row of the route-table test.
const tableIP = "203.0.113.7"

// tableRoute is a row of the route-table test: its name, and a fresh request
// on each call.
type tableRoute struct {
	name string
	req  func() *http.Request
}

// tableRows are the rows of the route-table test on clusterEnv's e and its
// open site, each from tableIP: what a follower answers itself (local) and
// what it hands to the writer (forward). TestFollowerRoutesEveryClass holds
// every local pattern of the table to a row; the writer gate's tests
// (clustergate_test.go) answer the very same rows.
func tableRows(e *env, open *store.Site) (local, forward []tableRoute) {
	openHost := open.ViewID + "." + e.cfg.ViewDomain
	xff := map[string]string{"X-Forwarded-For": tableIP}
	req := func(method, host, target, body string, hdr map[string]string) func() *http.Request {
		return func() *http.Request {
			r := routeReq(method, host, target, body, xff)
			for k, v := range hdr {
				r.Header.Set(k, v)
			}
			return r
		}
	}
	local = []tableRoute{
		{"an asset", req("GET", openHost, "/_sitebin/assets/static/app.css", "", nil)},
		{"embed.js", req("GET", openHost, "/_sitebin/embed.js", "", nil)},
		{"HEAD embed.js", req("HEAD", openHost, "/_sitebin/embed.js", "", nil)},
		{"qrcode.min.js", req("GET", openHost, "/_sitebin/qrcode.min.js", "", nil)},
		{"altcha.js", req("GET", openHost, "/_sitebin/altcha.js", "", nil)},
		{"analytics.js", req("GET", openHost, "/_sitebin/analytics.js", "", nil)},
		{"not-found", req("GET", openHost, "/_sitebin/not-found", "", nil)},
		// The beacon stays on the node it reached.
		{"the analytics beacon", req("POST", openHost, "/_sitebin/analytics/send", "{}", map[string]string{"Content-Type": "text/plain"})},
		{"the opt-out page", req("GET", openHost, "/_sitebin/analytics/opt-out", "", nil)},
		{"the opt-out", req("POST", openHost, "/_sitebin/analytics/opt-out", "action=out", nil)},
		// Going on past the warning page; posted from another site, so the
		// answer is the warning page again and carries no cookie, whose
		// signature would name the second it was made in.
		{"going on past the warning page", req("POST", openHost, "/_sitebin/continue", "redirect=%2F", map[string]string{"Sec-Fetch-Site": "cross-site"})},
		{"an unknown /_sitebin/ route", req("GET", openHost, "/_sitebin/nope", "", nil)},
		{"a local route by another method", req("POST", openHost, "/_sitebin/embed.js", "", nil)},
		{"embed.js on a custom domain", req("GET", "m.at", "/_sitebin/embed.js", "", nil)},
		// The mux's trailing-slash redirect is classified by the pattern it
		// redirects to: a local route's own redirect.
		{"a local route without its slash", req("GET", openHost, "/_sitebin/assets", "", nil)},
		// The view apex and its www, any path and method: the
		// guard answers them from configuration, writes included.
		{"the view apex", req("GET", "sites.example", "/", "", nil)},
		{"the view apex's security.txt", req("GET", "sites.example", securityTxtPath, "", nil)},
		{"a page on the view apex", req("GET", "sites.example", "/x", "", nil)},
		{"a create on the view apex", req("POST", "sites.example", "/api/sites", "name=x", nil)},
		{"a create on the view apex with a port", req("POST", "sites.example:443", "/api/sites", "name=x", nil)},
		{"a form submission on the view apex", req("POST", "SITES.example", "/_sitebin/forms/k1", "name=a", nil)},
		{"the API on the view apex's www", req("GET", "www.sites.example", "/api/sites/"+open.EditID, "", nil)},
	}
	edit := open.EditID
	forward = []tableRoute{
		{"the landing page", req("GET", "sitebin.example", "/", "", nil)},
		{"a create", req("POST", "sitebin.example", "/api/sites", "name=x", nil)},
		{"WebDAV", req("PROPFIND", "sitebin.example", "/dav/"+edit+"/", "", nil)},
		{"Git", req("GET", "sitebin.example", "/git/"+edit+".git/info/refs?service=git-upload-pack", "", nil)},
		{"MCP", req("POST", "sitebin.example", "/mcp", `{"jsonrpc":"2.0"}`, map[string]string{"Content-Type": "application/json"})},
		{"the account status", req("GET", "sitebin.example", "/account/status", "", nil)},
		{"the report page", req("GET", "sitebin.example", "/report", "", nil)},
		{"a recipient's confirmation", req("GET", "sitebin.example", "/forms/confirm?t=x", "", nil)},
		{"embed.js on the base domain", req("GET", "sitebin.example", "/_sitebin/embed.js", "", nil)},
		{"the unlock", req("POST", openHost, "/_sitebin/unlock", "password=x&redirect=%2F", nil)},
		{"a CSP report", req("POST", openHost, "/_sitebin/csp-report", "{}", map[string]string{"Content-Type": "application/csp-report"})},
		{"a form submission", req("POST", openHost, "/_sitebin/forms/k1", "name=a", nil)},
		{"a form's challenge", req("GET", openHost, "/_sitebin/forms/k1/challenge", "", nil)},
		{"a form's thanks", req("GET", openHost, "/_sitebin/forms/k1/thanks", "", nil)},
		// The mux's trailing-slash redirect names the redirect's path as its
		// pattern: forwarded like any route it does not call local.
		{"a path the mux would redirect", req("GET", openHost, "/dav", "", nil)},
	}
	return local, forward
}

// rowAnswer is what a row was answered: the status, every header and the
// body.
type rowAnswer struct {
	code   int
	header http.Header
	body   string
}

func answerOf(w *httptest.ResponseRecorder) rowAnswer {
	return rowAnswer{code: w.Code, header: w.Header().Clone(), body: w.Body.String()}
}

// answerRows answers each row on e's public handler.
func answerRows(t *testing.T, e *env, rows []tableRoute) []rowAnswer {
	t.Helper()
	out := make([]rowAnswer, len(rows))
	for i, r := range rows {
		out[i] = answerOf(e.public(t, r.req()))
	}
	return out
}

// sameAnswer fails t unless got is want, byte for byte: the status, every
// header and the body.
func sameAnswer(t *testing.T, what string, got, want rowAnswer) {
	t.Helper()
	if got.code != want.code {
		t.Errorf("%s = %d, want %d", what, got.code, want.code)
	}
	if !maps.EqualFunc(got.header, want.header, slices.Equal[[]string]) {
		t.Errorf("%s: headers %v, want %v", what, got.header, want.header)
	}
	if got.body != want.body {
		t.Errorf("%s: body %q, want %q", what, got.body, want.body)
	}
}

// answersLocally fails t unless each row is answered as want holds, byte for
// byte, and none reaches the router n.
func answersLocally(t *testing.T, what string, e *env, n *fakeRouterNode, rows []tableRoute, want []rowAnswer) {
	t.Helper()
	for i, r := range rows {
		sameAnswer(t, what+": "+r.name, answerOf(e.public(t, r.req())), want[i])
		if calls := n.take(); len(calls) != 0 {
			t.Errorf("%s: %s went to the router: %+v", what, r.name, calls)
		}
	}
}

// forwardsRows fails t unless each row is the router n's answer, and n was
// handed exactly the request the row makes, under the URI it sent.
func forwardsRows(t *testing.T, what string, e *env, n *fakeRouterNode, rows []tableRoute) {
	t.Helper()
	for _, r := range rows {
		in := r.req()
		body := ""
		if in.Body != nil {
			b, _ := io.ReadAll(in.Body)
			body = string(b)
			in.Body = io.NopCloser(bytes.NewReader(b))
		}
		isForwarded(t, what+": "+r.name, e.public(t, in), n, forwardCall{
			method: in.Method,
			fw:     ext.Forwarded{ClientIP: tableIP, Host: in.Host, URI: in.RequestURI},
			body:   body,
		})
	}
}

// A follower in rotation answers a site's own routes itself, exactly as a
// single instance does, and hands everything else to the writer: the whole
// base domain, and a content host's unlock, CSP report and forms. The view
// apex is its own.
func TestFollowerRoutesEveryClass(t *testing.T) {
	e, open, _ := clusterEnv(t)
	openHost := open.ViewID + "." + e.cfg.ViewDomain
	xff := map[string]string{"X-Forwarded-For": tableIP}
	local, forward := tableRows(e, open)

	// Every local pattern of the table is exercised by a row.
	m := tableMux()
	covered := map[string]bool{}
	for _, r := range local {
		_, p := m.Handler(r.req())
		covered[p] = true
	}
	for p, c := range publicRoutes {
		if c == routeLocal && !covered[p] {
			t.Errorf("no local row exercises %q", p)
		}
	}

	// What a single instance answers, before the node is set.
	single := answerRows(t, e, local)
	for i, r := range local {
		if single[i].code == 503 {
			t.Fatalf("%s on a single instance = 503", r.name)
		}
	}

	node := newFakeRouterNode(true, true)
	e.api.SetCluster(node)
	// The store's follower mode stays off, so a write any local route made
	// would land and show in the snapshot.
	before := storetest.Take(t, e.st.Root(), storetest.Options{})
	answersLocally(t, "a follower", e, node, local, single)
	forwardsRows(t, "a follower", e, node, forward)
	if diff := storetest.Diff(before, storetest.Take(t, e.st.Root(), storetest.Options{})); len(diff) != 0 {
		t.Errorf("a follower's routes changed the data dir:\n%s", strings.Join(diff, "\n"))
	}
	// The redirect above is the follower's own, never forwarded. Since Go
	// 1.27 the mux answers it 307 (it was 301).
	if w := e.public(t, routeReq("GET", openHost, "/_sitebin/assets", "", xff)); w.Code != http.StatusTemporaryRedirect || w.Header().Get("Location") != "/_sitebin/assets/" {
		t.Errorf("a local route without its slash = %d Location %q, want the mux's 307", w.Code, w.Header().Get("Location"))
	}
	if calls := node.take(); len(calls) != 0 {
		t.Errorf("the redirect went to the router: %+v", calls)
	}

	// Caddy's own questions: authz sends a mounted /_sitebin/ route to the
	// public handler (which forwards or serves it as above); the operator's
	// import is the writer's, and so is a path the internal table does not
	// know (never the permissive class).
	if w := e.internal(t, authzReq("m.at", "/demos/k1/_sitebin/unlock", "")); w.Code != 200 || hdr(w, upstreamHeader) != publicBackend || hdr(w, stripHeader) != "/demos/k1" || hdr(w, mountHeader) != "/demos/k1" {
		t.Errorf("authz of a mounted unlock = %d upstream=%q strip=%q mount=%q", w.Code, hdr(w, upstreamHeader), hdr(w, stripHeader), hdr(w, mountHeader))
	}
	imp := httptest.NewRequest("POST", "/internal/analytics/import", strings.NewReader(""))
	imp.RemoteAddr = "127.0.0.1:5000"
	isUnavailable(t, "the analytics import", e.internal(t, imp))
	isUnavailable(t, "an unknown internal path", e.internal(t, httptest.NewRequest("GET", "/internal/nope", nil)))
	isUnavailable(t, "an internal route by another method", e.internal(t, httptest.NewRequest("POST", "/internal/health", nil)))
	if calls := node.take(); len(calls) != 0 {
		t.Errorf("Caddy's questions went to the router: %+v", calls)
	}
	// The writer answers them as a single instance does.
	node.follower.Store(false)
	if w := e.internal(t, httptest.NewRequest("GET", "/internal/nope", nil)); w.Code != 404 {
		t.Errorf("an unknown internal path on the writer = %d, want 404", w.Code)
	}
}

// Caddy strips a custom domain's mount before it proxies <mount>/_sitebin/*
// to the backend, and names it twice (authz's X-Sitebin-Strip and
// X-Sitebin-Mount). The writer must see the path the visitor sent, so the
// forward puts the mount back — only when both name the same mount, and never
// on the base domain, where Caddy strips nothing.
func TestForwardKeepsTheMount(t *testing.T) {
	e, _, _ := clusterEnv(t)
	node := newFakeRouterNode(true, true)
	e.api.SetCluster(node)
	for _, c := range []struct {
		name, host, target string
		hdr                map[string]string
		want               string
	}{
		{"both", "m.at", "/_sitebin/forms/k", map[string]string{stripHeader: "/demos/k1", mountHeader: "/demos/k1"}, "/demos/k1/_sitebin/forms/k"},
		{"both, with a query", "m.at", "/_sitebin/forms/k?x=1", map[string]string{stripHeader: "/demos/k1", mountHeader: "/demos/k1"}, "/demos/k1/_sitebin/forms/k?x=1"},
		{"the strip alone", "m.at", "/_sitebin/forms/k", map[string]string{stripHeader: "/demos/k1"}, "/_sitebin/forms/k"},
		{"the mount alone", "m.at", "/_sitebin/forms/k", map[string]string{mountHeader: "/demos/k1"}, "/_sitebin/forms/k"},
		{"unequal", "m.at", "/_sitebin/forms/k", map[string]string{stripHeader: "/demos", mountHeader: "/demos/k1"}, "/_sitebin/forms/k"},
		{"the base domain", "sitebin.example", "/_sitebin/forms/k", map[string]string{stripHeader: "/demos/k1", mountHeader: "/demos/k1"}, "/_sitebin/forms/k"},
		{"the base domain with a port", "SITEBIN.example.:443", "/_sitebin/forms/k", map[string]string{stripHeader: "/demos/k1", mountHeader: "/demos/k1"}, "/_sitebin/forms/k"},
	} {
		in := routeReq("POST", c.host, c.target, "name=a", c.hdr)
		in.Header.Set("X-Forwarded-For", "203.0.113.7")
		isForwarded(t, c.name, e.public(t, in), node, forwardCall{
			method: "POST",
			fw:     ext.Forwarded{ClientIP: "203.0.113.7", Host: c.host, URI: c.want},
			body:   "name=a",
		})
	}
}

// A writer that does not answer is the gate's 503: nothing was written, so
// the follower answers it as it answers any refusal.
func TestForwardWriterUnreachable(t *testing.T) {
	e, open, _ := clusterEnv(t)
	node := newFakeRouterNode(true, true)
	node.unreachable.Store(true)
	e.api.SetCluster(node)
	isUnavailable(t, "the landing page", e.public(t, routeReq("GET", "sitebin.example", "/", "", nil)))
	isUnavailable(t, "a site's unlock", e.public(t, routeReq("POST", open.ViewID+"."+e.cfg.ViewDomain, "/_sitebin/unlock", "password=x", nil)))
	fw := httptest.NewRequest("GET", "/v/"+open.ViewID+"/", nil)
	fw.Host = "sitebin.example"
	rec := httptest.NewRecorder()
	e.api.ForwardHandler().ServeHTTP(rec, fw)
	isUnavailable(t, "the forward listener", rec)
	if n := len(node.take()); n != 3 {
		t.Errorf("the router was asked %d times, want 3", n)
	}
}

// oddRouter breaks the router's contract: Forward returns err, after part of
// an answer when write is set, before anything otherwise. act, when set,
// runs first, on the writer forward handed it.
type oddRouter struct {
	*fakeNode
	write bool
	err   error
	act   func(w http.ResponseWriter)
}

func (o oddRouter) Forward(w http.ResponseWriter, r *http.Request, f ext.Forwarded) error {
	if o.act != nil {
		o.act(w)
	}
	if o.write {
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, "par")
	}
	return o.err
}

func (oddRouter) PeerToken() string { return "" }

// bodyRouter forwards as the Forwarder does over Go's transport: it reads
// the visitor's body on a goroutine of its own, and the forward ends with
// ext.ErrWriterUnreachable wrapping the cause, having written nothing, at
// whichever it sees first: that read's end, or the request's context
// ending (net/http ends it when a read of the body fails). ctxOnly waits
// for the context alone, as a transport does that sees it first. A body
// read whole is a writer that hung up.
type bodyRouter struct {
	*fakeNode
	ctxOnly bool
}

func (b bodyRouter) Forward(w http.ResponseWriter, r *http.Request, f ext.Forwarded) error {
	read := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, r.Body)
		read <- err
	}()
	if b.ctxOnly {
		<-r.Context().Done()
		return fmt.Errorf("%w: %w", ext.ErrWriterUnreachable, r.Context().Err())
	}
	select {
	case err := <-read:
		if err == nil {
			err = errors.New("the writer hung up")
		}
		return fmt.Errorf("%w: %w", ext.ErrWriterUnreachable, err)
	case <-r.Context().Done():
		return fmt.Errorf("%w: %w", ext.ErrWriterUnreachable, r.Context().Err())
	}
}

func (bodyRouter) PeerToken() string { return "" }

// lateFailure makes a failing Read of the request's body return only after
// d: net/http has ended the request's context by then, so a forward that
// waits for the context ends before the error is in anyone's hands.
func lateFailure(h http.Handler, d time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = lateFailBody{r.Body, d}
		h.ServeHTTP(w, r)
	})
}

type lateFailBody struct {
	io.ReadCloser
	d time.Duration
}

func (b lateFailBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF {
		time.Sleep(b.d)
	}
	return n, err
}

// trickle posts to addr on host, promising 1 MiB and sending a byte every
// 50 ms until the answer comes, and returns the answer.
func trickle(t *testing.T, addr, host, target string) (int, http.Header, string) {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(20 * time.Second))
	if _, err := io.WriteString(c, "POST "+target+" HTTP/1.1\r\nHost: "+host+
		"\r\nContent-Type: application/octet-stream\r\nContent-Length: 1048576\r\n\r\nthe first bytes"); err != nil {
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
		t.Fatalf("no answer to a trickled body: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(b)
}

// A forwarded body that runs past this node's own read deadline gets what
// the writer answers an upload that ran out of time (errUploadTimedOut's
// 408 and message), not the gate's 503: the node's clock
// started first, so the writer never had the chance. That holds when the
// forward ends on the context before the body's error is recorded. Every
// other failed forward stays the gate's 503: a writer that is gone, and a
// body the visitor cut off.
func TestForwardedBodyPastTheReadDeadline(t *testing.T) {
	e, _, _ := clusterEnv(t)
	host, target := e.cfg.BaseDomain, "/api/sites/x/files"
	listen := func(t *testing.T, h http.Handler) string {
		srv := httptest.NewUnstartedServer(h)
		srv.Config.ReadTimeout = 300 * time.Millisecond
		srv.Start()
		t.Cleanup(srv.Close)
		return srv.Listener.Addr().String()
	}
	wantBody, _ := json.Marshal(map[string]string{"error": errUploadTimedOut.Error()})

	for _, c := range []struct {
		name    string
		ctxOnly bool
		late    time.Duration
	}{
		{"the body's error reaches the router", false, 0},
		{"the router sees the context end first", true, 100 * time.Millisecond},
	} {
		t.Run(c.name, func(t *testing.T) {
			e.api.SetCluster(bodyRouter{fakeNode: newFakeNode(true, true), ctxOnly: c.ctxOnly})
			h := e.api.Public()
			if c.late > 0 {
				h = lateFailure(h, c.late)
			}
			code, hdr, body := trickle(t, listen(t, h), host, target)
			if code != http.StatusRequestTimeout || strings.TrimSpace(body) != string(wantBody) {
				t.Errorf("a body past the read deadline = %d %s, want 408 %s", code, body, wantBody)
			}
			if hdr.Get("Retry-After") != "" {
				t.Errorf("the upload's answer carries the gate's Retry-After %q", hdr.Get("Retry-After"))
			}
		})
	}

	t.Run("the writer is gone", func(t *testing.T) {
		e.api.SetCluster(bodyRouter{fakeNode: newFakeNode(true, true)})
		isUnavailable(t, "a whole body to a writer that hung up", e.public(t, routeReq("POST", host, target, "the whole body", nil)))
	})
	t.Run("the visitor cut the body off", func(t *testing.T) {
		e.api.SetCluster(bodyRouter{fakeNode: newFakeNode(true, true)})
		req := routeReq("POST", host, target, "", nil)
		req.Body = io.NopCloser(io.MultiReader(strings.NewReader("part"), iotest.ErrReader(io.ErrUnexpectedEOF)))
		isUnavailable(t, "a body cut off", e.public(t, req))
	})
}

// A router error outside the contract is logged, never with the request.
// Before anything was written it is the gate's 503, as every failed forward
// is; once the answer began, the response is aborted.
func TestForwardRouterOutOfContract(t *testing.T) {
	e, open, _ := clusterEnv(t)
	host := open.ViewID + "." + e.cfg.ViewDomain
	var logs bytes.Buffer
	e.api.log = slog.New(slog.NewTextHandler(&logs, nil))
	broke := errors.New("the router broke")
	req := func() *http.Request {
		return routeReq("POST", host, "/_sitebin/csp-report?secret-query", "{}",
			map[string]string{"X-Forwarded-For": "203.0.113.9", "Content-Type": "application/csp-report"})
	}
	errLine := func(what string, want error) {
		t.Helper()
		for _, l := range strings.Split(logs.String(), "\n") {
			if !strings.Contains(l, want.Error()) {
				continue
			}
			if !strings.Contains(l, "level=ERROR") {
				t.Errorf("%s: logged as %s", what, l)
			}
			for _, leak := range []string{"secret-query", "203.0.113.9", host, "csp-report"} {
				if strings.Contains(l, leak) {
					t.Errorf("%s: the error line names %q: %s", what, leak, l)
				}
			}
			return
		}
		t.Errorf("%s: the router's error was not logged:\n%s", what, logs.String())
	}
	serve := func() (rec *httptest.ResponseRecorder, recovered any) {
		rec = httptest.NewRecorder()
		defer func() { recovered = recover() }()
		e.api.Public().ServeHTTP(rec, req())
		return rec, nil
	}

	e.api.SetCluster(oddRouter{fakeNode: newFakeNode(true, true), err: broke})
	rec, p := serve()
	if p != nil {
		t.Fatalf("an error before any write panicked: %v", p)
	}
	isUnavailable(t, "an error before any write", rec)
	errLine("an error before any write", broke)

	for _, c := range []struct {
		name string
		err  error
	}{
		{"an error after the answer began", broke},
		{"unreachable after the answer began", ext.ErrWriterUnreachable},
	} {
		logs.Reset()
		e.api.SetCluster(oddRouter{fakeNode: newFakeNode(true, true), write: true, err: c.err})
		rec, p := serve()
		if p != http.ErrAbortHandler {
			t.Errorf("%s: recovered %v, want http.ErrAbortHandler", c.name, p)
		}
		if rec.Code != 200 || rec.Body.String() != "par" || rec.Header().Get("Retry-After") != "" {
			t.Errorf("%s: the client got %d %q Retry-After %q, want the begun answer alone", c.name, rec.Code, rec.Body.String(), rec.Header().Get("Retry-After"))
		}
		errLine(c.name, c.err)
	}

	// A writer that did not answer, within the contract, is no error to log.
	logs.Reset()
	node := newFakeRouterNode(true, true)
	node.unreachable.Store(true)
	e.api.SetCluster(node)
	isUnavailable(t, "the writer unreachable", e.public(t, req()))
	if strings.Contains(logs.String(), "level=ERROR") {
		t.Errorf("an unreachable writer was logged as an error:\n%s", logs.String())
	}
}

// hijackRecorder is a ResponseRecorder whose connection can be taken over.
type hijackRecorder struct {
	*httptest.ResponseRecorder
	conn net.Conn
}

func (h *hijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	c, peer := net.Pipe()
	peer.Close()
	h.conn = c
	return c, bufio.NewReadWriter(bufio.NewReader(c), bufio.NewWriter(c)), nil
}

// What counts as the answer having begun, for forward's choice between the
// gate's 503 and an abort: a flush, a hijack and a 101 do;
// a relayed informational 1xx does not, so a writer that sent 100 Continue
// and then dropped is the gate's 503, logged only when the router broke its
// contract.
func TestForwardAnswerBegun(t *testing.T) {
	e, open, _ := clusterEnv(t)
	host := open.ViewID + "." + e.cfg.ViewDomain
	var logs bytes.Buffer
	e.api.log = slog.New(slog.NewTextHandler(&logs, nil))
	broke := errors.New("the router broke")
	req := func() *http.Request {
		return routeReq("POST", host, "/_sitebin/csp-report", "{}", map[string]string{"Content-Type": "application/csp-report"})
	}
	use := func(act func(http.ResponseWriter), err error) {
		e.api.SetCluster(oddRouter{fakeNode: newFakeNode(true, true), act: act, err: err})
	}
	serveOn := func(w http.ResponseWriter) (recovered any) {
		defer func() { recovered = recover() }()
		e.api.Public().ServeHTTP(w, req())
		return nil
	}

	// Begun: the client may already hold part of the answer, so it is
	// aborted, and the gate's 503 is never written after it.
	flush := func(w http.ResponseWriter) {
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Errorf("flush: %v", err)
		}
	}
	switching := func(w http.ResponseWriter) { w.WriteHeader(http.StatusSwitchingProtocols) }
	for _, c := range []struct {
		name string
		act  func(http.ResponseWriter)
		err  error
	}{
		{"a flush, then an error", flush, broke},
		{"a flush, then unreachable", flush, ext.ErrWriterUnreachable},
		{"a 101, then an error", switching, broke},
		{"a 101, then unreachable", switching, ext.ErrWriterUnreachable},
	} {
		use(c.act, c.err)
		rec := httptest.NewRecorder()
		if p := serveOn(rec); p != http.ErrAbortHandler {
			t.Errorf("%s: recovered %v, want http.ErrAbortHandler", c.name, p)
		}
		if rec.Header().Get("Retry-After") != "" || rec.Body.Len() != 0 {
			t.Errorf("%s: the gate's 503 was written after the answer began", c.name)
		}
	}
	use(func(w http.ResponseWriter) {
		if _, _, err := http.NewResponseController(w).Hijack(); err != nil {
			t.Errorf("hijack: %v", err)
		}
	}, broke)
	hr := &hijackRecorder{ResponseRecorder: httptest.NewRecorder()}
	if p := serveOn(hr); p != http.ErrAbortHandler {
		t.Errorf("a hijack, then an error: recovered %v, want http.ErrAbortHandler", p)
	}
	if hr.conn == nil {
		t.Error("the hijack did not reach the connection")
	} else {
		hr.conn.Close()
	}
	if hr.Header().Get("Retry-After") != "" || hr.Body.Len() != 0 {
		t.Error("a hijack, then an error: the gate's 503 was written on the hijacked connection")
	}

	// Not begun: an informational 1xx, on a real server, where a final status
	// may follow one.
	srv := httptest.NewServer(e.api.Public())
	defer srv.Close()
	post := func() (*http.Response, []int) {
		t.Helper()
		var got []int
		trace := &httptrace.ClientTrace{Got1xxResponse: func(code int, _ textproto.MIMEHeader) error {
			got = append(got, code)
			return nil
		}}
		r, err := http.NewRequestWithContext(httptrace.WithClientTrace(context.Background(), trace), "POST", srv.URL+"/_sitebin/csp-report", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		r.Host = host
		r.Header.Set("Content-Type", "application/csp-report")
		resp, err := srv.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp, got
	}
	for _, c := range []struct {
		name   string
		code   int
		err    error
		logged bool
	}{
		{"a 100 Continue, then unreachable", http.StatusContinue, ext.ErrWriterUnreachable, false},
		{"a 103, then unreachable", http.StatusEarlyHints, ext.ErrWriterUnreachable, false},
		{"a 100 Continue, then an error", http.StatusContinue, broke, true},
	} {
		logs.Reset()
		use(func(w http.ResponseWriter) { w.WriteHeader(c.code) }, c.err)
		resp, got := post()
		if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "30" || resp.Header.Get("Cache-Control") != "no-store" {
			t.Errorf("%s: the client got %d Retry-After %q, want the gate's 503", c.name, resp.StatusCode, resp.Header.Get("Retry-After"))
		}
		if len(got) != 1 || got[0] != c.code {
			t.Errorf("%s: the client saw informational %v, want [%d] (the test's own premise)", c.name, got, c.code)
		}
		if logged := strings.Contains(logs.String(), "outside the router's contract"); logged != c.logged {
			t.Errorf("%s: contract error logged = %v, want %v:\n%s", c.name, logged, c.logged, logs.String())
		}
	}

	// Deadlines set through the wrapped writer reach the connection, by
	// Unwrap; a wrapper without it reaches nothing (the control).
	type deadlines struct{ read, write, hidden error }
	seen := make(chan deadlines, 1)
	use(func(w http.ResponseWriter) {
		rc := http.NewResponseController(w)
		later := time.Now().Add(time.Minute)
		seen <- deadlines{
			read:   rc.SetReadDeadline(later),
			write:  rc.SetWriteDeadline(later),
			hidden: http.NewResponseController(struct{ http.ResponseWriter }{w}).SetReadDeadline(later),
		}
		w.WriteHeader(http.StatusTeapot)
	}, nil)
	if resp, _ := post(); resp.StatusCode != http.StatusTeapot {
		t.Errorf("the deadline row's answer = %d", resp.StatusCode)
	}
	d := <-seen
	if d.read != nil || d.write != nil {
		t.Errorf("deadlines through the wrapped writer: read %v, write %v, want both set on the connection", d.read, d.write)
	}
	if !errors.Is(d.hidden, http.ErrNotSupported) {
		t.Errorf("the control: a wrapper without Unwrap set a deadline (%v); the row proves nothing", d.hidden)
	}
}

// A node that is not a ClusterRouter (the ee node until it forwards) keeps
// the plain behaviour: a follower refuses everything that is the writer's, and
// still answers its own routes.
func TestFollowerWithoutRouterRefusesForwards(t *testing.T) {
	e, open, _ := clusterEnv(t)
	openHost := open.ViewID + "." + e.cfg.ViewDomain
	e.api.SetCluster(newFakeNode(true, true))
	for _, c := range []struct {
		name string
		req  *http.Request
	}{
		{"the landing page", routeReq("GET", "sitebin.example", "/", "", nil)},
		{"a create", routeReq("POST", "sitebin.example", "/api/sites", "", nil)},
		{"WebDAV", routeReq("PROPFIND", "sitebin.example", "/dav/"+open.EditID+"/", "", nil)},
		{"the unlock", routeReq("POST", openHost, "/_sitebin/unlock", "password=x", nil)},
		{"a CSP report", routeReq("POST", openHost, "/_sitebin/csp-report", "{}", map[string]string{"Content-Type": "application/csp-report"})},
		{"a form submission", routeReq("POST", openHost, "/_sitebin/forms/k1", "name=a", nil)},
	} {
		isUnavailable(t, c.name, e.public(t, c.req))
	}
	rec := httptest.NewRecorder()
	e.api.ForwardHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/x", nil))
	isUnavailable(t, "the forward listener", rec)
	if w := e.public(t, routeReq("GET", openHost, "/_sitebin/embed.js", "", nil)); w.Code != 200 {
		t.Errorf("embed.js on a follower without a router = %d", w.Code)
	}
}

// The forward listener is where Caddy sends what authz named
// ForwardBackend for: a path view, a container site. Caddy strips nothing
// before it, so the request goes on as it came. Only a follower in rotation
// forwards; every other node refuses it.
func TestForwardHandler(t *testing.T) {
	e, _, _ := clusterEnv(t)
	var logs bytes.Buffer
	e.api.log = slog.New(slog.NewTextHandler(&logs, nil))
	call := func(target string, hdr map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", target, nil)
		req.Host = "m.at"
		req.Header.Set("X-Forwarded-For", "203.0.113.7")
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		e.api.ForwardHandler().ServeHTTP(rec, req)
		return rec
	}
	mount := map[string]string{stripHeader: "/demos/k1", mountHeader: "/demos/k1"}

	node := newFakeRouterNode(true, true)
	e.api.SetCluster(node)
	isForwarded(t, "a container under a mount", call("/demos/k1/app?x=1", mount), node, forwardCall{
		method: "GET",
		fw:     ext.Forwarded{ClientIP: "203.0.113.7", Host: "m.at", URI: "/demos/k1/app?x=1"},
	})
	if s := logs.String(); !strings.Contains(s, "path=/demos/k1/app") || !strings.Contains(s, "status=200") {
		t.Errorf("the forward listener's answer was not logged:\n%s", s)
	}

	node.inRotation.Store(false)
	isUnavailable(t, "a follower out of rotation", call("/x", mount))
	e.api.SetCluster(newFakeRouterNode(false, true))
	isUnavailable(t, "the writer", call("/x", mount))
	e.api.SetCluster(nil)
	isUnavailable(t, "a single instance", call("/x", mount))
	if n := len(node.take()); n != 0 {
		t.Errorf("the router was asked %d more times", n)
	}
}

// WebDAV and Git write a site's files and repository: a follower never
// answers them, not even the password check. They go to the writer whole.
func TestWebDAVAndGitNeverAnsweredOnAFollower(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"webdav": "true"}, map[string]string{"index.html": "x"})
	edit := editIDFrom(t, c.EditURL)
	site, err := e.st.ByEditID(edit)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(site.Meta.EditPasswordHash + "|" + c.EditPassword))
	cacheKey := site.EditID + ":" + hex.EncodeToString(sum[:])
	reqs := func() []*http.Request {
		mk := func(method, target, body, ctype string) *http.Request {
			r := routeReq(method, "sitebin.example", target, body, map[string]string{"X-Forwarded-For": "203.0.113.7"})
			if ctype != "" {
				r.Header.Set("Content-Type", ctype)
			}
			r.SetBasicAuth("x", c.EditPassword)
			return r
		}
		return []*http.Request{
			mk("PROPFIND", "/dav/"+edit+"/", "", ""),
			mk("PUT", "/dav/"+edit+"/x", "new", ""),
			mk("GET", "/git/"+edit+".git/info/refs?service=git-upload-pack", "", ""),
			mk("POST", "/git/"+edit+".git/git-upload-pack", "0000", "application/x-git-upload-pack-request"),
		}
	}

	// The control: on a single instance, the password check runs and is
	// cached under this key.
	if w := e.public(t, reqs()[0]); w.Code != 207 {
		t.Fatalf("PROPFIND on a single instance = %d %s", w.Code, w.Body)
	}
	if !e.api.verifyCache.Check(cacheKey) {
		t.Fatal("the control: a single instance's WebDAV left no verification in the cache")
	}
	e.api.verifyCache.Drop(site.EditID + ":")

	node := newFakeRouterNode(true, true)
	e.api.SetCluster(node)
	before := storetest.Take(t, e.st.Root(), storetest.Options{})
	for _, r := range reqs() {
		what := r.Method + " " + r.URL.Path
		target := r.RequestURI
		isForwarded(t, what, e.public(t, r), node, forwardCall{
			method: r.Method,
			fw:     ext.Forwarded{ClientIP: "203.0.113.7", Host: "sitebin.example", URI: target},
			body:   map[string]string{"PUT": "new", "POST": "0000"}[r.Method],
		})
	}
	if diff := storetest.Diff(before, storetest.Take(t, e.st.Root(), storetest.Options{})); len(diff) != 0 {
		t.Errorf("WebDAV or Git on a follower changed the data dir:\n%s", strings.Join(diff, "\n"))
	}
	if e.api.verifyCache.Check(cacheKey) {
		t.Error("a follower verified the edit password")
	}
}

// --- Caddy's storage ----------------------------------

// storageCall is one request the node's storage handler was handed.
type storageCall struct {
	method, uri string
	token       string // the storage token header as the handler saw it
}

// fakeStorageNode is fakeNode offering Caddy's storage: its handler records
// each request and answers 200 "storage".
type fakeStorageNode struct {
	*fakeNode
	mu    sync.Mutex
	calls []storageCall
}

func newFakeStorageNode(follower bool) *fakeStorageNode {
	return &fakeStorageNode{fakeNode: newFakeNode(follower, true)}
}

func (n *fakeStorageNode) StorageHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.mu.Lock()
		n.calls = append(n.calls, storageCall{r.Method, r.RequestURI, r.Header.Get(storageTokenHeader)})
		n.mu.Unlock()
		io.WriteString(w, "storage")
	})
}

func (n *fakeStorageNode) take() []storageCall {
	n.mu.Lock()
	defer n.mu.Unlock()
	c := n.calls
	n.calls = nil
	return c
}

// storageReq asks h for a storage operation from remote with token ("" sends
// no header).
func storageReq(h http.Handler, remote, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", "/internal/storage/load?key=certificates%2Fa.crt", nil)
	req.RemoteAddr = remote
	if token != "" {
		req.Header.Set(storageTokenHeader, token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// Only this process's Caddy reaches Caddy's storage:
// a loopback peer with the storage token gets the node's handler, on the
// writer and on a follower, in rotation or not; any other peer, no token or
// a wrong one is 403 and the handler sees nothing. Without a node there is
// neither the route nor a token.
func TestStorageGate(t *testing.T) {
	for _, follower := range []bool{false, true} {
		e := newEnv(t, nil)
		e.api.log = slog.New(slog.NewTextHandler(io.Discard, nil)) // the refusals are expected
		n := newFakeStorageNode(follower)
		e.api.SetCluster(n)
		tok := e.api.StorageToken()
		if b, err := hex.DecodeString(tok); err != nil || len(b) != 32 {
			t.Fatalf("StorageToken() = %q: not 32 bytes of hex", tok)
		}
		h := e.api.Internal()
		for _, remote := range []string{"127.0.0.1:41000", "127.0.0.2:41000", "[::1]:41000", "[::ffff:127.0.0.1]:41000"} {
			w := storageReq(h, remote, tok)
			if w.Code != 200 || w.Body.String() != "storage" {
				t.Errorf("follower %v: the right token from %s = %d %q", follower, remote, w.Code, w.Body)
			}
		}
		calls := n.take()
		if len(calls) != 4 {
			t.Fatalf("follower %v: the handler saw %d calls, want 4", follower, len(calls))
		}
		for _, c := range calls {
			if c.method != "GET" || c.uri != "/internal/storage/load?key=certificates%2Fa.crt" {
				t.Errorf("follower %v: the handler got %+v", follower, c)
			}
			if c.token != "" {
				t.Errorf("follower %v: the token reached the handler", follower)
			}
		}
		n.inRotation.Store(false)
		if w := storageReq(h, "127.0.0.1:41000", tok); w.Code != 200 {
			t.Errorf("follower %v out of rotation = %d", follower, w.Code)
		}
		n.take()
		for _, c := range []struct{ name, remote, token string }{
			{"no token", "127.0.0.1:41000", ""},
			{"a wrong token", "127.0.0.1:41000", strings.Repeat("0", 64)},
			{"the token upper case", "127.0.0.1:41000", strings.ToUpper(tok)},
			{"the token and more", "127.0.0.1:41000", tok + "0"},
			{"half the token", "127.0.0.1:41000", tok[:32]},
			{"another host", "192.0.2.1:41000", tok},
			{"another mapped host", "[::ffff:192.0.2.1]:41000", tok},
			{"another v6 host", "[2001:db8::1]:41000", tok},
			{"no address", "", tok},
		} {
			if w := storageReq(h, c.remote, c.token); w.Code != http.StatusForbidden {
				t.Errorf("follower %v, %s = %d, want 403", follower, c.name, w.Code)
			}
		}
		if calls := n.take(); len(calls) != 0 {
			t.Errorf("follower %v: refused requests reached the handler: %+v", follower, calls)
		}
		// A node set again gets a new token; the old one is refused.
		e.api.SetCluster(n)
		if e.api.StorageToken() == tok {
			t.Error("SetCluster kept the token")
		}
		if w := storageReq(e.api.Internal(), "127.0.0.1:41000", tok); w.Code != http.StatusForbidden {
			t.Errorf("the previous token = %d", w.Code)
		}
	}

	// Without a node (the community build, a single instance), and with a
	// node that offers no storage: no token, no route.
	e := newEnv(t, nil)
	if tok := e.api.StorageToken(); tok != "" {
		t.Errorf("a single instance's StorageToken() = %q", tok)
	}
	if w := storageReq(e.api.Internal(), "127.0.0.1:41000", ""); w.Code != http.StatusNotFound {
		t.Errorf("a single instance's /internal/storage/ = %d, want 404", w.Code)
	}
	e.api.SetCluster(newFakeStorageNode(false))
	e.api.SetCluster(nil)
	if tok := e.api.StorageToken(); tok != "" {
		t.Errorf("SetCluster(nil) kept the token %q", tok)
	}
	if w := storageReq(e.api.Internal(), "127.0.0.1:41000", ""); w.Code != http.StatusNotFound {
		t.Errorf("after SetCluster(nil), /internal/storage/ = %d, want 404", w.Code)
	}
	e.api.SetCluster(newFakeNode(false, true))
	if tok := e.api.StorageToken(); tok != "" {
		t.Errorf("a node without storage got the token %q", tok)
	}
	if w := storageReq(e.api.Internal(), "127.0.0.1:41000", ""); w.Code != http.StatusNotFound {
		t.Errorf("a writer without storage: /internal/storage/ = %d, want 404", w.Code)
	}
	// Public never serves it, whatever the token.
	n := newFakeStorageNode(false)
	e.api.SetCluster(n)
	req := httptest.NewRequest("GET", "/internal/storage/load?key=a", nil)
	req.Host = "sitebin.example"
	req.RemoteAddr = "127.0.0.1:41000"
	req.Header.Set(storageTokenHeader, e.api.StorageToken())
	e.public(t, req)
	if calls := n.take(); len(calls) != 0 {
		t.Errorf("the public handler handed Caddy's storage a request: %+v", calls)
	}
}

// The storage token is never written to the log, whether the gate admits a
// request or refuses it, and neither is its header's name.
func TestStorageTokenNeverLogged(t *testing.T) {
	e := newEnv(t, nil)
	var logs syncLog
	e.api.log = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	n := newFakeStorageNode(true)
	e.api.SetCluster(n)
	tok := e.api.StorageToken()
	h := e.api.Internal()
	storageReq(h, "127.0.0.1:41000", tok)
	storageReq(h, "192.0.2.1:41000", tok)
	storageReq(h, "127.0.0.1:41000", tok[:63]+"x")
	storageReq(h, "127.0.0.1:41000", "")
	if len(n.take()) != 1 {
		t.Fatal("the control: the admitted request did not reach the handler")
	}
	s := logs.String()
	if s == "" {
		t.Error("the control: the refusals logged nothing")
	}
	if found := tokenLeaks(s, tok); len(found) > 0 {
		t.Errorf("the log holds the token (%v):\n%s", found, s)
	}
	if strings.Contains(strings.ToLower(s), strings.ToLower(storageTokenHeader)) {
		t.Errorf("the log names the token's header:\n%s", s)
	}
}

// tokenLeaks names every shape of the storage token that log holds: the
// token as it is (any case) and any 8 or more of its
// first or last characters; its text's bytes and its 32 raw bytes as hex,
// base64 (std and url, padded or not), slog's quoted and escaped form and
// fmt's %v decimals.
func tokenLeaks(log, tok string) []string {
	raw, _ := hex.DecodeString(tok)
	shapes := map[string]string{
		"upper": strings.ToUpper(tok),
	}
	for name, b := range map[string][]byte{"text": []byte(tok), "raw": raw} {
		shapes[name+" hex"] = hex.EncodeToString(b)
		shapes[name+" HEX"] = strings.ToUpper(hex.EncodeToString(b))
		shapes[name+" base64"] = base64.StdEncoding.EncodeToString(b)
		shapes[name+" base64url"] = base64.URLEncoding.EncodeToString(b)
		shapes[name+" base64 raw"] = base64.RawStdEncoding.EncodeToString(b)
		shapes[name+" base64url raw"] = base64.RawURLEncoding.EncodeToString(b)
		shapes[name+" quoted"] = strings.Trim(strconv.Quote(string(b)), `"`)
		shapes[name+" decimal"] = strings.Trim(fmt.Sprint(b), "[]")
	}
	for i := 8; i <= len(tok); i++ {
		shapes[fmt.Sprintf("first %d", i)] = tok[:i]
		shapes[fmt.Sprintf("last %d", i)] = tok[len(tok)-i:]
	}
	var found []string
	for name, s := range shapes {
		if s != "" && strings.Contains(log, s) {
			found = append(found, name)
		}
	}
	slices.Sort(found)
	return found
}

// The leak check finds the token logged in each way a log line could carry
// it, and nothing in the gate's own refusal line.
func TestTokenLeaksSeesEveryShape(t *testing.T) {
	tok := newStorageToken()
	raw, _ := hex.DecodeString(tok)
	for name, write := range map[string]func(l *slog.Logger){
		"the token":           func(l *slog.Logger) { l.Info("x", "got", tok) },
		"its bytes":           func(l *slog.Logger) { l.Info("x", "got", []byte(tok)) },
		"its raw bytes":       func(l *slog.Logger) { l.Info("x", "got", raw) },
		"%v of its bytes":     func(l *slog.Logger) { l.Info(fmt.Sprintf("x %v", []byte(tok))) },
		"%v of its raw bytes": func(l *slog.Logger) { l.Info(fmt.Sprintf("x %v", raw)) },
		"%x of the token":     func(l *slog.Logger) { l.Info(fmt.Sprintf("x %x", tok)) },
		"base64 of its bytes": func(l *slog.Logger) { l.Info("x", "got", base64.URLEncoding.EncodeToString([]byte(tok))) },
		"a suffix":            func(l *slog.Logger) { l.Info("x", "got", "…"+tok[50:]) },
		"a prefix":            func(l *slog.Logger) { l.Info("x", "got", tok[:9]+"…") },
		"upper case":          func(l *slog.Logger) { l.Info("x", "got", strings.ToUpper(tok)) },
		"json, raw bytes":     nil,
	} {
		var buf bytes.Buffer
		l := slog.New(slog.NewTextHandler(&buf, nil))
		if write == nil {
			l = slog.New(slog.NewJSONHandler(&buf, nil))
			write = func(l *slog.Logger) { l.Info("x", "got", raw) }
		}
		write(l)
		if found := tokenLeaks(buf.String(), tok); len(found) == 0 {
			t.Errorf("%s: tokenLeaks finds nothing in %q", name, buf.String())
		}
	}
	line := `time=2026-11-12T12:04:52.123+01:00 level=WARN msg="cluster: a request for Caddy's storage was refused" loopback=true token=true`
	if found := tokenLeaks(line, tok); len(found) != 0 {
		t.Errorf("tokenLeaks finds %v in the gate's refusal line", found)
	}
}

// syncLog is a log buffer safe for concurrent writes.
type syncLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *syncLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *syncLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// --- the healthcheck on a node -------------------------------------------

// /internal/health answers 200 on every node, in rotation or not: the
// container healthcheck is a liveness probe, and a restart would not bring a
// node back into rotation. On a node it says the node's role and whether it
// is in rotation, and nothing else of the cluster; a single instance says
// nothing of a cluster at all.
func TestInternalHealthOnFollower(t *testing.T) {
	e := newEnv(t, nil)
	health := func(what string) map[string]json.RawMessage {
		t.Helper()
		w := e.internal(t, httptest.NewRequest("GET", "/internal/health", nil))
		var got map[string]json.RawMessage
		if w.Code != 200 {
			t.Fatalf("%s: health = %d %s", what, w.Code, w.Body)
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatalf("%s: %v in %s", what, err, w.Body)
		}
		if string(got["status"]) != `"ok"` {
			t.Errorf("%s: status %s", what, got["status"])
		}
		return got
	}
	if c, ok := health("a single instance")["cluster"]; ok {
		t.Errorf("a single instance reports a cluster: %s", c)
	}
	e.api.SetCluster(nil)
	if c, ok := health("SetCluster(nil)")["cluster"]; ok {
		t.Errorf("SetCluster(nil) reports a cluster: %s", c)
	}
	for _, c := range []struct {
		name                 string
		follower, inRotation bool
		want                 string
	}{
		{"a follower out of rotation", true, false, `{"role":"follower","in_rotation":false}`},
		{"a follower in rotation", true, true, `{"role":"follower","in_rotation":true}`},
		{"the writer switched off", false, false, `{"role":"writer","in_rotation":false}`},
		{"the writer", false, true, `{"role":"writer","in_rotation":true}`},
	} {
		node := newFakeNode(c.follower, c.inRotation)
		e.api.SetCluster(node)
		if got := string(health(c.name)["cluster"]); got != c.want {
			t.Errorf("%s: cluster %s, want %s", c.name, got, c.want)
		}
		// Asked per request: the answer follows the node.
		node.inRotation.Store(!c.inRotation)
		want := strings.Replace(c.want, strconv.FormatBool(c.inRotation), strconv.FormatBool(!c.inRotation), 1)
		if got := string(health(c.name + ", flipped")["cluster"]); got != want {
			t.Errorf("%s, flipped: cluster %s, want %s", c.name, got, want)
		}
	}
}
