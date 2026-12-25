//go:build ee

package edge

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/forward"
	"github.com/ittrail/sitebin.io/internal/caddygen"
	"github.com/ittrail/sitebin.io/internal/config"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/httpapi"
)

// Edge routes a visitor's request as caddygen's Caddyfile does for one node,
// security headers included.
//
// It is the cluster Caddyfile (caddygen.GenerateWith(Cfg, Extra{Cluster:
// true})) reduced to what cluster serving changes, in the Caddyfile's order:
//
//   - every request loses the headers only authz may set first, whatever
//     its route (caddygen.StrippedBeforeGate);
//   - every answer gets the site block's Strict-Transport-Security (Set, as
//     the site-level header does), and every hop the visitor's address as
//     X-Forwarded-For (the host of RemoteAddr, the client's own copy
//     replaced: Caddy trusts no proxy), X-Forwarded-Host, and the
//     listener's scheme as X-Forwarded-Proto: https on the public port in
//     HTTPS mode, http on the intake, whose proxies to an app say https
//     where the Caddyfile's header_up does;
//   - the base domain: a bare path view 308s to its slash, a path view goes
//     through authz, which refuses with its own answer, an upstream it
//     names is proxied before any other header (without X-Sitebin-Peer),
//     and otherwise the security headers are set by the trust marker (a
//     trusted site's are the file site's) and the file is served below the
//     stripped prefix; everything else is the backend's;
//   - the view apex and its www: the backend's;
//   - a content host (a view subdomain, or the custom-domain catch-all):
//     /_sitebin/* is the backend's; everything else goes through authz,
//     whose answer names the folder on every host;
//     the forward listener's upstream is proxied before any security
//     header (the @forward route); on the catch-all the strip
//     and the backend's upstream come next; then the security headers (by
//     the trust marker, and on a trusted site by whether authz named an
//     app), the cache and type headers (deferred to a 2xx), an app's upstream
//     (without X-Sitebin-Peer, with X-Forwarded-Prefix under a mount, its
//     headers ADDED to those set, as Caddy's reverse_proxy adds them), and
//     otherwise the file server, whose 404 is the block's handle_errors:
//     the site's own page, or the backend's, whose headers replace the ones
//     the route set where the Caddyfile says so.
//
// A backend, an app and authz are called in process; an answer is merged
// into the visitor's as Caddy merges it. The values (header lines, marker
// names, the stripped and copied headers, the intake's https header_up) are
// read from caddygen's output; the structure is hand-coded (see doc.go).
type Edge struct {
	API  *httpapi.API
	Cfg  config.Config           // HTTPS mode, so HSTS is emulated; the edge itself speaks plain HTTP
	Apps map[string]http.Handler // a container upstream ("sb-<id>-app.sb-<id>:3000") → its app

	once                      sync.Once
	public, internal, forward http.Handler
	cf                        caddyfile
}

// caddyAddr is the address the backend and the apps see a request come
// from: Caddy's own end of the loopback hop.
const caddyAddr = "127.0.0.1:1"

// Caddy's path-view matchers (caddygen's @viewbare and @view).
var (
	viewBare = regexp.MustCompile(`^/v/([a-z2-7]{26})$`)
	viewPath = regexp.MustCompile(`^/v/([a-z2-7]{26})/.*$`)
)

// The headers authz and Caddy exchange (internal/httpapi's names).
const (
	upstreamHeader = "X-Sitebin-Upstream"
	siteHeader     = "X-Sitebin-Site"
	stripHeader    = "X-Sitebin-Strip"
	mountHeader    = "X-Sitebin-Mount"
	cacheHeader    = "X-Sitebin-Cache"
	typeHeader     = "X-Sitebin-Type"
	canonHeader    = "X-Sitebin-Canonical"
	notFoundHeader = "X-Sitebin-NotFound"
	viewHeader     = "X-Sitebin-View"
)

func (e *Edge) init() {
	e.once.Do(func() {
		e.public, e.internal, e.forward = e.API.Public(), e.API.Internal(), e.API.ForwardHandler()
		cf, err := parseCaddyfile(caddygen.GenerateWith(e.Cfg, caddygen.Extra{Cluster: true}))
		if err != nil {
			panic("edge: " + err.Error())
		}
		e.cf = cf
	})
}

// ServeHTTP answers r as this node's Caddy would.
func (e *Edge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e.init()
	r = e.inbound(r)
	for _, h := range caddygen.StrippedBeforeGate() {
		r.Header.Del(h)
	}
	host := hostOf(r.Host)
	switch {
	case host == strings.ToLower(e.Cfg.BaseDomain):
		e.setHSTS(w, e.cf.hstsOwn)
		e.base(w, r)
	case e.viewApex(host):
		e.setHSTS(w, e.cf.hstsOwn)
		e.proxy(w, r, e.public, r.RequestURI)
	case e.Cfg.SubdomainViews() && labelOf(host, e.Cfg.ViewDomain) != "":
		e.setHSTS(w, e.cf.hstsOwn)
		e.content(w, r, false)
	default:
		e.setHSTS(w, e.cf.hstsCustom)
		e.content(w, r, true)
	}
}

// inbound is r as Caddy passes it on: its own copy, with the visitor's
// address and the scheme of the listener it came in on as Caddy states them
// on every hop. Caddy trusts no proxy in front of it, so a client's
// X-Forwarded-* never survive. The public listener is https in HTTPS mode;
// the intake (Listen) is plain HTTP in both modes, so its hops say
// http, except where the Caddyfile states https (toApp).
func (e *Edge) inbound(r *http.Request) *http.Request {
	out := r.Clone(r.Context())
	if out.RequestURI == "" {
		out.RequestURI = out.URL.RequestURI()
	}
	ip := r.RemoteAddr
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		ip = h
	}
	scheme := "https"
	if e.Cfg.HTTPOnly || fromIntake(r) {
		scheme = "http"
	}
	out.Header.Set("X-Forwarded-For", ip)
	out.Header.Set("X-Forwarded-Proto", scheme)
	out.Header.Set("X-Forwarded-Host", r.Host)
	return out
}

// intakeKey marks a request that came in on the intake port (Listen).
type intakeKey struct{}

// fromIntake reports whether r came in on the intake port.
func fromIntake(r *http.Request) bool {
	v, _ := r.Context().Value(intakeKey{}).(bool)
	return v
}

func (e *Edge) setHSTS(w http.ResponseWriter, v string) {
	if v != "" {
		w.Header().Set("Strict-Transport-Security", v)
	}
}

// viewApex reports whether host is the view domain's apex or its www, which
// caddygen hands to the backend when user content has a domain of its own.
func (e *Edge) viewApex(host string) bool {
	c := e.Cfg
	if c.ViewDomain == c.BaseDomain || !c.SubdomainViews() {
		return false
	}
	v := strings.ToLower(c.ViewDomain)
	return host == v || host == "www."+v
}

// labelOf is the one label host has below domain (Caddy's *.domain), or "".
func labelOf(host, domain string) string {
	l, ok := strings.CutSuffix(host, "."+strings.ToLower(domain))
	if !ok || l == "" || strings.Contains(l, ".") {
		return ""
	}
	return l
}

// base is the base domain's block.
func (e *Edge) base(w http.ResponseWriter, r *http.Request) {
	if e.Cfg.PathViews() {
		if m := viewBare.FindStringSubmatch(r.URL.Path); m != nil {
			w.Header().Set("Location", "/v/"+m[1]+"/")
			w.WriteHeader(http.StatusPermanentRedirect)
			return
		}
		if m := viewPath.FindStringSubmatch(r.URL.Path); m != nil {
			e.pathView(w, r, m[1])
			return
		}
	}
	e.proxy(w, r, e.public, r.RequestURI)
}

// pathView is the base domain's /v/<id>/ route.
func (e *Edge) pathView(w http.ResponseWriter, r *http.Request, id string) {
	ah, ok := e.authz(w, r, map[string]string{viewHeader: id})
	if !ok {
		return
	}
	copyFrom(r, ah, e.cf.pathCopy)
	if up := r.Header.Get(upstreamHeader); up != "" {
		out := e.toApp(r)
		e.upstream(w, out, up)
		return
	}
	orig := r.URL.Path
	r = withPath(r, stripPrefix(r.URL.Path, "/v/"+id))
	root := e.siteFiles(id)
	e.securityHeaders(w, root, false)
	e.files(e.deferred(w, r), w, r, root, orig)
}

// content is a content host's block: a view subdomain's or the custom-domain
// catch-all's (custom).
func (e *Edge) content(w http.ResponseWriter, r *http.Request, custom bool) {
	if strings.HasPrefix(r.URL.Path, "/_sitebin/") {
		e.proxy(w, r, e.public, r.RequestURI)
		return
	}
	ah, ok := e.authz(w, r, nil)
	if !ok {
		return
	}
	copyFrom(r, ah, e.cf.contentCopy)
	root := e.siteFiles(r.Header.Get(siteHeader))
	up := r.Header.Get(upstreamHeader)
	if up == httpapi.ForwardBackend {
		e.proxy(w, r, e.forward, r.RequestURI)
		return
	}
	orig := r.URL.Path
	if custom {
		if s := r.Header.Get(stripHeader); s != "" {
			r = withPath(r, stripPrefix(r.URL.Path, s))
		}
		if up == e.cf.backendUpstream {
			e.proxy(w, r, e.public, r.RequestURI)
			return
		}
	}
	e.securityHeaders(w, root, up != "")
	dw := e.deferred(w, r)
	if up != "" {
		out := e.toApp(r)
		if m := r.Header.Get(mountHeader); custom && m != "" {
			out.Header.Set("X-Forwarded-Prefix", m)
		}
		e.upstream(dw, out, up)
		return
	}
	e.files(dw, w, r, root, orig)
}

// authz is forward_auth: authz is asked with the visitor's headers, the
// method and URI it came with, and set (the route's header_up lines). Any
// answer but a 2xx goes to the visitor as it is, merged into what is set;
// a 2xx's headers are returned.
func (e *Edge) authz(w http.ResponseWriter, r *http.Request, set map[string]string) (http.Header, bool) {
	req := httptest.NewRequestWithContext(r.Context(), http.MethodGet, "/internal/authz", nil)
	req.Header = r.Header.Clone()
	req.Header.Set("X-Forwarded-Method", r.Method)
	req.Header.Set("X-Forwarded-Uri", r.RequestURI)
	req.Header.Set("X-Forwarded-Host", hostOf(r.Host))
	for k, v := range set {
		req.Header.Set(k, v)
	}
	stripHops(req.Header)
	req.Host = r.Host
	req.RemoteAddr = caddyAddr
	rec := httptest.NewRecorder()
	e.internal.ServeHTTP(rec, req)
	if rec.Code < 200 || rec.Code > 299 {
		addAll(w.Header(), rec.Header())
		w.WriteHeader(rec.Code)
		w.Write(rec.Body.Bytes())
		return nil, false
	}
	return rec.Header(), true
}

// copyFrom is copy_headers: each named header authz answered goes onto the
// request.
func copyFrom(r *http.Request, from http.Header, names []string) {
	for _, k := range names {
		if v := from.Values(k); len(v) > 0 {
			r.Header[http.CanonicalHeaderKey(k)] = v
		}
	}
}

// toApp is r as a route's proxy to authz's upstream sends it (@proxied,
// @proxiedmount): without the peer token, and on the intake with the
// visitor's scheme where the Caddyfile states it (its header_up).
func (e *Edge) toApp(r *http.Request) *http.Request {
	out := r.Clone(r.Context())
	out.Header.Del(ext.PeerTokenHeader)
	if fromIntake(r) && e.cf.intakeAppsHTTPS {
		out.Header.Set("X-Forwarded-Proto", "https")
	}
	return out
}

// upstream proxies r to the upstream authz named: the forward listener, or
// an app (Caddy answers 502 when it cannot reach one).
func (e *Edge) upstream(w http.ResponseWriter, r *http.Request, up string) {
	if up == httpapi.ForwardBackend {
		e.proxy(w, r, e.forward, r.RequestURI)
		return
	}
	app, ok := e.Apps[up]
	if !ok {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	e.proxy(w, r, app, r.RequestURI)
}

// securityHeaders sets the security headers of the trust state root's
// marker says (absent: untrusted). A trusted site gets the file site's
// block, or the app's when the answer comes from an app (app: authz named
// an upstream, the Caddyfile's @trustedapp).
func (e *Edge) securityHeaders(w http.ResponseWriter, root string, app bool) {
	fields := e.cf.untrusted
	if isFile(filepath.Join(root, e.cf.trustMarker)) {
		fields = e.cf.trusted
		if app {
			fields = e.cf.trustedApp
		}
	}
	for _, f := range fields {
		w.Header().Set(f.name, f.value)
	}
}

// deferred is the route's @cachepolicy, @filetype and @canonical:
// Cache-Control on a 2xx or 304, Content-Type and Link on a 2xx, from the
// request's copies of authz's answer, set when the status is written. A path
// view copies no canonical address (caddyfile.pathCopy), so it sends none.
func (e *Edge) deferred(w http.ResponseWriter, r *http.Request) http.ResponseWriter {
	return &deferredWriter{ResponseWriter: w, cache: r.Header.Get(cacheHeader), ctype: r.Header.Get(typeHeader), canon: r.Header.Get(canonHeader)}
}

func (e *Edge) siteFiles(id string) string {
	return filepath.Join(e.Cfg.DataDir, "sites", id, "files")
}

// files is the route's file serving below root: an SPA falls back to
// /index.html (try_files {path} /index.html), the file server hides the
// markers and lists no folder, and its 404 is the site block's
// handle_errors, which writes to outer: the route's deferred headers never
// reach an error, the ones set before it do. orig is the path before the
// route stripped it, which a folder's redirect to its slash names.
func (e *Edge) files(w, outer http.ResponseWriter, r *http.Request, root, orig string) {
	p := r.URL.Path
	if isFile(filepath.Join(root, e.cf.spaMarker)) && !tryPath(root, p) && tryPath(root, "/index.html") {
		p = "/index.html"
	}
	if !e.serveFile(w, r, root, p, orig) {
		e.notFound(outer, r, root)
	}
}

// tryPath is try_files' file test: a file, or a folder named with its slash.
func tryPath(root, p string) bool {
	fi, err := os.Stat(filepath.Join(root, filepath.FromSlash(path.Clean("/"+p))))
	if err != nil {
		return false
	}
	return !fi.IsDir() || strings.HasSuffix(p, "/")
}

// serveFile is file_server: false for what it answers 404 (nothing there, a
// hidden name, a folder without an index file).
func (e *Edge) serveFile(w http.ResponseWriter, r *http.Request, root, p, orig string) bool {
	clean := path.Clean("/" + p)
	if e.hidden(clean) {
		return false
	}
	full := filepath.Join(root, filepath.FromSlash(clean))
	fi, err := os.Stat(full)
	if err != nil {
		return false
	}
	if fi.IsDir() {
		if !strings.HasSuffix(p, "/") {
			loc := orig + "/"
			if r.URL.RawQuery != "" {
				loc += "?" + r.URL.RawQuery
			}
			w.Header().Set("Location", loc)
			w.WriteHeader(http.StatusPermanentRedirect)
			return true
		}
		for _, idx := range []string{"index.html", "index.txt"} {
			if isFile(filepath.Join(full, idx)) {
				return e.serveFile(w, r, root, path.Join(clean, idx), orig)
			}
		}
		return false
	}
	f, err := os.Open(full)
	if err != nil {
		return false
	}
	defer f.Close()
	setType(w.Header(), full)
	http.ServeContent(w, r, "", fi.ModTime(), f)
	return true
}

// hidden is file_server's hide: a marker's name anywhere in the path.
func (e *Edge) hidden(clean string) bool {
	for _, seg := range strings.Split(clean, "/") {
		for _, h := range e.cf.hidden {
			if seg == h {
				return true
			}
		}
	}
	return false
}

// setType names a file's type by its extension, as Caddy's file server
// does, and otherwise none: Caddy never sniffs one.
func setType(h http.Header, name string) {
	if t := mime.TypeByExtension(filepath.Ext(name)); t != "" {
		h.Set("Content-Type", t)
	} else {
		h["Content-Type"] = nil
	}
}

// notFound is the site block's handle_errors 404: the site's own page authz
// named, whole, with status 404 and no-store, when it is there (Caddy strips
// the conditional and range headers first, so the page is always sent
// whole); else Sitebin's page from the backend, with the headers the
// Caddyfile sets as that answer is written, in place of the route's and the
// backend's copies.
func (e *Edge) notFound(w http.ResponseWriter, r *http.Request, root string) {
	if nf := r.Header.Get(notFoundHeader); strings.HasPrefix(nf, "/") {
		full := filepath.Join(root, filepath.FromSlash(path.Clean(nf)))
		if f, err := os.Open(full); err == nil {
			defer f.Close()
			if fi, err := f.Stat(); err == nil && fi.Mode().IsRegular() {
				w.Header().Set("Cache-Control", "no-store")
				setType(w.Header(), full)
				w.WriteHeader(http.StatusNotFound)
				io.Copy(w, f)
				return
			}
		}
	}
	e.proxy(&finalWriter{ResponseWriter: w, fields: e.cf.notFound}, r, e.public, "/_sitebin/not-found")
}

// proxy hands r to h under uri as Caddy's reverse_proxy does: from Caddy's
// own loopback address, the Host kept, the hop's own headers left behind,
// and h's answer merged into w with Add (Caddy's copyHeader), so what was
// set before stays beside it.
func (e *Edge) proxy(w http.ResponseWriter, r *http.Request, h http.Handler, uri string) {
	out := r.Clone(r.Context())
	if u, err := url.ParseRequestURI(uri); err == nil {
		out.URL.Path, out.URL.RawPath, out.URL.RawQuery = u.Path, u.RawPath, u.RawQuery
	}
	out.RequestURI = uri
	out.RemoteAddr = caddyAddr
	stripHops(out.Header)
	mw := &mergeWriter{w: w, h: http.Header{}}
	h.ServeHTTP(mw, out)
	if !mw.wrote {
		mw.WriteHeader(http.StatusOK)
	}
}

// hopHeaders belong to one connection, and a proxy never passes them on
// (RFC 9110 7.6.1), Caddy's reverse_proxy included.
var hopHeaders = []string{"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
	"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}

// stripHops removes the hop's own headers and those its Connection names,
// as Caddy's reverse_proxy does; an upgrade keeps Connection: Upgrade and
// its Upgrade, which Caddy passes on.
func stripHops(h http.Header) {
	upgrade := ""
	for _, v := range h.Values("Connection") {
		for _, tok := range strings.Split(v, ",") {
			tok = strings.TrimSpace(tok)
			if strings.EqualFold(tok, "upgrade") {
				upgrade = h.Get("Upgrade")
			}
			if tok != "" {
				h.Del(tok)
			}
		}
	}
	for _, k := range hopHeaders {
		h.Del(k)
	}
	if upgrade != "" {
		h.Set("Connection", "Upgrade")
		h.Set("Upgrade", upgrade)
	}
}

// withPath is r with its path replaced, as a rewrite leaves it: the query
// kept.
func withPath(r *http.Request, p string) *http.Request {
	out := r.Clone(r.Context())
	out.URL.Path, out.URL.RawPath = p, ""
	out.RequestURI = out.URL.RequestURI()
	return out
}

// stripPrefix is uri strip_prefix: the path without prefix, still rooted.
func stripPrefix(p, prefix string) string {
	p = strings.TrimPrefix(p, prefix)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return p
}

// hostOf is a Host header without its port, lower case.
func hostOf(h string) string {
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	return strings.ToLower(strings.TrimSuffix(h, "."))
}

func isFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir()
}

func addAll(dst, src http.Header) {
	for k, vv := range src {
		for _, v := range vv {
			dst.Add(k, v)
		}
	}
}

// mergeWriter is an upstream's side of a reverse_proxy: its own header map,
// added to the visitor's answer when the status is written.
type mergeWriter struct {
	w     http.ResponseWriter
	h     http.Header
	wrote bool
}

func (m *mergeWriter) Header() http.Header { return m.h }

func (m *mergeWriter) WriteHeader(code int) {
	if m.wrote {
		return
	}
	if code >= 100 && code <= 199 && code != http.StatusSwitchingProtocols {
		m.w.WriteHeader(code) // informational: the answer is still to come
		return
	}
	m.wrote = true
	addAll(m.w.Header(), m.h)
	m.w.WriteHeader(code)
}

func (m *mergeWriter) Write(b []byte) (int, error) {
	if !m.wrote {
		m.WriteHeader(http.StatusOK)
	}
	return m.w.Write(b)
}

func (m *mergeWriter) Flush() {
	if !m.wrote {
		m.WriteHeader(http.StatusOK)
	}
	http.NewResponseController(m.w).Flush()
}

func (m *mergeWriter) Unwrap() http.ResponseWriter { return m.w }

// finalWriter is a header block with defer: its fields are set when the
// status is written, replacing whatever is there by then.
type finalWriter struct {
	http.ResponseWriter
	fields []field
}

func (f *finalWriter) WriteHeader(code int) {
	for _, h := range f.fields {
		f.Header().Set(h.name, h.value)
	}
	f.ResponseWriter.WriteHeader(code)
}

func (f *finalWriter) Unwrap() http.ResponseWriter { return f.ResponseWriter }

// deferredWriter applies a route's deferred header lines when the status is
// written.
type deferredWriter struct {
	http.ResponseWriter
	cache, ctype, canon string
	done                bool
}

func (d *deferredWriter) WriteHeader(code int) {
	if !d.done && code >= 200 {
		d.done = true
		if d.cache != "" && (code/100 == 2 || code == http.StatusNotModified) {
			d.Header().Set("Cache-Control", d.cache)
		}
		if d.ctype != "" && code/100 == 2 {
			d.Header().Set("Content-Type", d.ctype)
		}
		if d.canon != "" && code/100 == 2 {
			d.Header().Set("Link", "<"+d.canon+`>; rel="canonical"`)
		}
	}
	d.ResponseWriter.WriteHeader(code)
}

func (d *deferredWriter) Write(b []byte) (int, error) {
	if !d.done {
		d.WriteHeader(http.StatusOK)
	}
	return d.ResponseWriter.Write(b)
}

func (d *deferredWriter) Flush() {
	if !d.done {
		d.WriteHeader(http.StatusOK)
	}
	http.NewResponseController(d.ResponseWriter).Flush()
}

func (d *deferredWriter) Unwrap() http.ResponseWriter { return d.ResponseWriter }

// --- what the Caddyfile says --------------------------------------------------------

// caddyfile is what the edge reads from caddygen's cluster Caddyfile.
type caddyfile struct {
	hstsOwn, hstsCustom    string  // the site-level HSTS of Sitebin's own blocks and of the catch-all; "" in HTTP-only mode
	untrusted, trusted     []field // the untrusted and the trusted file site's header blocks
	trustedApp             []field // a trusted app's header block (the content routes' @trustedapp)
	notFound               []field // the deferred header block of Sitebin's not-found page
	trustMarker, spaMarker string  // the @trusted and @spa file matchers' names
	hidden                 []string
	contentCopy, pathCopy  []string // forward_auth's copy_headers: the content routes', the path views'
	backendUpstream        string   // @sitebinroute's upstream: the backend
	intakeAppsHTTPS        bool     // the intake's proxies to an app state X-Forwarded-Proto https
}

type field struct{ name, value string }

func parseCaddyfile(s string) (caddyfile, error) {
	var c caddyfile
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	for i := 0; i < len(lines); i++ {
		l := lines[i]
		switch {
		case strings.HasPrefix(l, "header Strict-Transport-Security "):
			v := unquote(strings.TrimPrefix(l, "header Strict-Transport-Security "))
			if strings.Contains(v, "includeSubDomains") {
				c.hstsOwn = v
			} else {
				c.hstsCustom = v
			}
		case l == "header @untrusted {" && c.untrusted == nil:
			c.untrusted = block(lines[i+1:])
		case l == "header @trusted {" && c.trusted == nil:
			c.trusted = block(lines[i+1:])
		case l == "header @trustedapp {" && c.trustedApp == nil:
			c.trustedApp = block(lines[i+1:])
		case strings.HasPrefix(l, "@trusted file /"):
			c.trustMarker = strings.TrimPrefix(l, "@trusted file /")
		case l == "@trusted {" && i+1 < len(lines) && strings.HasPrefix(lines[i+1], "file /"):
			// The content routes' form: the marker and no app upstream.
			c.trustMarker = strings.TrimPrefix(lines[i+1], "file /")
		case strings.HasPrefix(l, "@spa file /"):
			c.spaMarker = strings.TrimPrefix(l, "@spa file /")
		case strings.HasPrefix(l, "hide ") && c.hidden == nil:
			c.hidden = strings.Fields(strings.TrimPrefix(l, "hide "))
		case strings.HasPrefix(l, "copy_headers "):
			names := strings.Fields(strings.TrimPrefix(l, "copy_headers "))
			if i > 0 && strings.HasPrefix(lines[i-1], "header_up "+viewHeader+" ") {
				if c.pathCopy == nil {
					c.pathCopy = names
				}
			} else if c.contentCopy == nil {
				c.contentCopy = names
			}
		case l == "header {" && c.notFound == nil:
			// The one header block without a matcher, before the rewrite to
			// the backend's page; its last line is defer.
			b := block(lines[i+1:])
			if n := len(b); n > 0 && b[n-1].name == "defer" && i+n+2 < len(lines) && lines[i+n+2] == "rewrite * /_sitebin/not-found" {
				c.notFound = b[:n-1]
			}
		case l == "header_up X-Forwarded-Proto https":
			c.intakeAppsHTTPS = true
		case strings.HasPrefix(l, "@sitebinroute header "+upstreamHeader+" "):
			c.backendUpstream = strings.TrimPrefix(l, "@sitebinroute header "+upstreamHeader+" ")
		case strings.HasPrefix(l, "@forward header "+upstreamHeader+" "):
			if f := strings.TrimPrefix(l, "@forward header "+upstreamHeader+" "); f != httpapi.ForwardBackend {
				return c, fmt.Errorf("the Caddyfile's @forward names %s, httpapi.ForwardBackend is %s", f, httpapi.ForwardBackend)
			}
		}
	}
	switch {
	case len(c.untrusted) == 0 || len(c.trusted) == 0 || len(c.trustedApp) == 0:
		return c, fmt.Errorf("no security header blocks in the Caddyfile")
	case c.trustMarker == "" || c.spaMarker == "" || len(c.hidden) == 0:
		return c, fmt.Errorf("no trust marker, SPA marker or hidden names in the Caddyfile")
	case len(c.contentCopy) == 0 || c.backendUpstream == "":
		return c, fmt.Errorf("no copy_headers or backend route in the Caddyfile")
	case len(c.notFound) == 0:
		return c, fmt.Errorf("no deferred headers for the not-found page in the Caddyfile")
	}
	return c, nil
}

// block reads a header block's "Name value" lines up to its "}".
func block(lines []string) []field {
	var out []field
	for _, l := range lines {
		if l == "}" {
			break
		}
		name, v, _ := strings.Cut(l, " ")
		out = append(out, field{name, unquote(v)})
	}
	return out
}

// unquote reads a value caddygen wrote with %q, or bare.
func unquote(v string) string {
	if u, err := strconv.Unquote(v); err == nil {
		return u
	}
	return v
}

// --- the writer's intake port --------------------------------------------------------

// proxyTimeout bounds the wait for a connection's PROXY header, as Caddy's
// proxy_protocol timeout does.
const proxyTimeout = 5 * time.Second

// Listen serves h on 127.0.0.1:0 behind a PROXY v2 reader (forward.ReadProxyV2), which
// sets RemoteAddr as Caddy's proxy_protocol wrapper does. It closes with t.
// It is a writer's intake port: an Edge it serves answers as the intake's
// plain-HTTP blocks do.
func Listen(t testing.TB, h http.Handler) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	pl := newProxyListener(ln)
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, ErrorLog: log.New(io.Discard, "", 0),
		ConnContext: func(ctx context.Context, _ net.Conn) context.Context {
			return context.WithValue(ctx, intakeKey{}, true)
		}}
	done := make(chan struct{})
	go func() { defer close(done); srv.Serve(pl) }()
	t.Cleanup(func() { srv.Close(); <-done })
	return ln.Addr().String()
}

// proxyListener hands out connections past their PROXY v2 header, each
// read on a goroutine of its own, so one slow connection holds up no other.
// A connection that does not open with one is closed.
type proxyListener struct {
	net.Listener
	ready chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func newProxyListener(ln net.Listener) *proxyListener {
	l := &proxyListener{Listener: ln, ready: make(chan net.Conn), done: make(chan struct{})}
	go l.acceptLoop()
	return l
}

func (l *proxyListener) acceptLoop() {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			l.once.Do(func() { close(l.done) })
			return
		}
		go l.handshake(c)
	}
}

func (l *proxyListener) handshake(c net.Conn) {
	c.SetReadDeadline(time.Now().Add(proxyTimeout))
	br := bufio.NewReader(c)
	src, _, err := forward.ReadProxyV2(br)
	if err != nil {
		c.Close()
		return
	}
	c.SetReadDeadline(time.Time{})
	pc := &proxiedConn{Conn: c, r: br, remote: net.TCPAddrFromAddrPort(src)}
	select {
	case l.ready <- pc:
	case <-l.done:
		c.Close()
	}
}

func (l *proxyListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ready:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *proxyListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return l.Listener.Close()
}

// proxiedConn is a connection past its PROXY header: its remote address is
// the one the header named.
type proxiedConn struct {
	net.Conn
	r      *bufio.Reader
	remote net.Addr
}

func (c *proxiedConn) Read(p []byte) (int, error) { return c.r.Read(p) }
func (c *proxiedConn) RemoteAddr() net.Addr       { return c.remote }
