package httpapi

import (
	"bufio"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/ittrail/sitebin.io/internal/ext"
)

// The route table of a cluster node. Every pattern Public
// and Internal register is classified here, once, and the serving gate
// (clustergate.go) asks nothing else:
//
//   - routeLocal: a follower answers it from its own copy, writing nothing,
//     exactly as a single instance does; for a site it does not serve, or
//     that is not here, it forwards it, or refuses it (refuseUnserved).
//   - routeForward: the writer's. A follower hands it to the writer through
//     ext.ClusterRouter and relays the answer.
//   - routeRefuse: the writer's, and never forwarded: a follower refuses it.
//
// The writer and a single instance answer every route themselves. The
// writer's gate (ext.ClusterWriter) alone reads the table there: what is
// not local, it asks about first. TestRouteTableClassifiesEveryRoute holds
// every pattern the core registers to a key here, and every key to a pattern.

// ForwardBackend is this node's forward listener: authz names it on a
// follower, and on a writer that handed over, as the upstream of a request
// the writer of the epoch answers (a path view, a container site, a site the
// follower does not have or does not serve), and Caddy proxies it there
// unstripped. caddygen's forwardBackend is the same address.
const ForwardBackend = "127.0.0.1:8081" // this node's forward listener; authz names it on a follower and a writer that handed over

// routeClass is what a follower does with a route.
type routeClass int

const (
	routeLocal routeClass = iota
	routeForward
	routeRefuse
)

// publicRoutes classifies every pattern Public registers (mcpDiscoveryRoutes
// included). A provider's routes are not here: they serve the base domain,
// which is the writer's whatever the path, and routeOf forwards any pattern
// it does not know.
var publicRoutes = map[string]routeClass{
	// A site's own static routes and its not-found page: replicated data
	// and the embedded assets, nothing written.
	"GET /_sitebin/assets/{path...}": routeLocal,
	"GET /_sitebin/embed.js":         routeLocal,
	"GET /_sitebin/qrcode.min.js":    routeLocal,
	"GET /_sitebin/altcha.js":        routeLocal,
	"GET /_sitebin/analytics.js":     routeLocal,
	"GET /_sitebin/not-found":        routeLocal,
	// The beacon is answered on the node it reached,
	// never forwarded; no address or user agent travels for analytics.
	"POST /_sitebin/analytics/send": routeLocal,
	// The opt-out sets or clears a cookie of the visitor's; it stores
	// nothing.
	"GET /_sitebin/analytics/opt-out":  routeLocal,
	"POST /_sitebin/analytics/opt-out": routeLocal,
	// Going on past the warning page sets a signed cookie of the visitor's,
	// which every node verifies with the shared secret; it stores nothing.
	"POST /_sitebin/continue": routeLocal,
	// The catch-all 404 page.
	"/": routeLocal,

	// A site's routes that write, mail or count against a limit: the
	// writer's. The unlock's attempt limit counts across the cluster there.
	"POST /_sitebin/unlock":               routeForward,
	"POST /_sitebin/csp-report":           routeForward,
	"POST /_sitebin/forms/{key}":          routeForward,
	"GET /_sitebin/forms/{key}/challenge": routeForward,
	"GET /_sitebin/forms/{key}/thanks":    routeForward,

	// The base domain's: the landing page, security.txt, the edit page, the
	// API, reports, WebDAV, Git, MCP and its discovery, the recipients' form
	// links and the account status. routeOf forwards the base domain before
	// it looks a pattern up; the entries say so for any other host too.
	"GET /{$}":                                             routeForward,
	"GET " + securityTxtPath:                               routeForward,
	"GET /e/{editID}":                                      routeForward,
	"POST /api/sites":                                      routeForward,
	"OPTIONS /api/sites":                                   routeForward,
	"POST /api/report":                                     routeForward,
	"GET /report":                                          routeForward,
	"POST /report":                                         routeForward,
	"GET /api/sites/{editID}":                              routeForward,
	"GET /api/sites/{editID}/download":                     routeForward,
	"POST /api/sites/{editID}/download-link":               routeForward, // the link lives in the writer's memory, and the GET it opens is forwarded too
	"GET /api/sites/{editID}/content/{path...}":            routeForward,
	"GET /api/sites/{editID}/dir":                          routeForward,
	"PUT /api/sites/{editID}":                              routeForward,
	"DELETE /api/sites/{editID}":                           routeForward,
	"POST /api/sites/{editID}/files":                       routeForward,
	"DELETE /api/sites/{editID}/files/{path...}":           routeForward,
	"POST /api/sites/{editID}/domains":                     routeForward,
	"DELETE /api/sites/{editID}/domains/{domain}":          routeForward,
	"PUT /api/sites/{editID}/domains/{domain}/redirect":    routeForward,
	"DELETE /api/sites/{editID}/domains/{domain}/redirect": routeForward,
	"PUT /api/sites/{editID}/domains/{domain}/target":      routeForward,
	"PUT /api/sites/{editID}/view-address":                 routeForward,
	"POST /api/sites/{editID}/containers/{action}":         routeForward,
	"GET /api/sites/{editID}/containers/{service}/logs":    routeForward,
	"GET /api/sites/{editID}/containers/stats":             routeForward,
	"GET /api/sites/{editID}/backups":                      routeForward,
	"GET /api/sites/{editID}/backups/{snapshot}/download":  routeForward,
	"POST /api/sites/{editID}/backups/{snapshot}/restore":  routeForward,
	"GET /api/sites/{editID}/forms":                        routeForward,
	"POST /api/sites/{editID}/forms":                       routeForward,
	"PUT /api/sites/{editID}/forms/{key}":                  routeForward,
	"DELETE /api/sites/{editID}/forms/{key}":               routeForward,
	"POST /api/sites/{editID}/forms/{key}/confirmation":    routeForward,
	// The writer mails the submissions, so it also posts them, tests included.
	"POST /api/sites/{editID}/forms/{key}/webhook/{action}": routeForward,
	"GET /api/sites/{editID}/git":                           routeForward,
	"GET /api/sites/{editID}/git/refs":                      routeForward,
	"GET /api/sites/{editID}/git/log":                       routeForward,
	"GET /api/sites/{editID}/git/commit/{sha}":              routeForward,
	"GET /api/sites/{editID}/git/tree":                      routeForward,
	"GET /api/sites/{editID}/git/blob":                      routeForward,
	"GET /api/sites/{editID}/git/archive":                   routeForward,
	"DELETE /api/sites/{editID}/git":                        routeForward,
	"GET /api/sites/{editID}/analytics":                     routeForward,
	"PUT /api/sites/{editID}/analytics":                     routeForward,
	"GET /api/sites/{editID}/analytics/overview":            routeForward,
	"GET /api/sites/{editID}/analytics/table":               routeForward,
	"GET /api/sites/{editID}/analytics/event-data":          routeForward,
	"GET /api/sites/{editID}/analytics/realtime":            routeForward,
	"GET /api/sites/{editID}/analytics/funnels":             routeForward,
	"GET /api/sites/{editID}/analytics/goals":               routeForward,
	"GET /api/sites/{editID}/test":                          routeForward,
	"POST /api/sites/{editID}/test":                         routeForward,
	"POST /api/sites/{editID}/test/end":                     routeForward,
	"GET /api/sites/{editID}/test/candidates":               routeForward,
	"/dav/":                             routeForward,
	"GET /git/{repo}/info/refs":         routeForward,
	"POST /git/{repo}/git-upload-pack":  routeForward,
	"POST /git/{repo}/git-receive-pack": routeForward,
	"/mcp":                              routeForward,
	"GET /.well-known/oauth-protected-resource":         routeForward,
	"OPTIONS /.well-known/oauth-protected-resource":     routeForward,
	"GET /.well-known/oauth-protected-resource/mcp":     routeForward,
	"OPTIONS /.well-known/oauth-protected-resource/mcp": routeForward,
	"GET /forms/confirm":                                routeForward,
	"POST /forms/confirm":                               routeForward,
	"GET /forms/stop":                                   routeForward,
	"POST /forms/stop":                                  routeForward,
	"GET /account/status":                               routeForward,
}

// internalRoutes classifies every pattern Internal registers. Caddy's own
// questions are answered where Caddy asks them; gateInternal adds the
// rotation rules for authz and tls-check.
var internalRoutes = map[string]routeClass{
	"GET /internal/authz":     routeLocal,
	"GET /internal/tls-check": routeLocal,
	"GET /internal/health":    routeLocal,
	// Caddy's storage: the node's own handler answers
	// it, the writer's on its disk and a follower's by relaying to the
	// writer; storageGate admits only this process's Caddy.
	storagePath: routeLocal,
	// An import writes day files: the writer's, and the operator runs it
	// there.
	"POST /internal/analytics/import": routeRefuse,
}

// routeOf classifies a request to Public's mux for a follower; the writer
// gate asks it only whether a request is local. In order: the base domain
// is the writer's whatever the path (a trailing dot and a
// port do not make it another host); the view apex and its www are the apex
// guard's, which answers them from configuration alone (by the
// guard's own test on the raw Host); everything else by the pattern the mux
// would pick. The mux's own redirects come with the pattern they redirect to
// (a missing trailing slash, an unclean path), so they are classified as
// that route: a local one's 301 is answered here, as the writer would. A
// pattern the table does not know is forwarded: a provider's route (the base
// domain's only). Public's method-less "/" takes every method, so the mux
// never answers 405 or "".
func (a *API) routeOf(mux *http.ServeMux, r *http.Request) routeClass {
	if isBaseDomain(r.Host, a.cfg.BaseDomain) {
		return routeForward
	}
	if a.viewApexHost(r.Host) {
		return routeLocal
	}
	_, pattern := mux.Handler(r)
	if c, ok := publicRoutes[pattern]; ok {
		return c
	}
	return routeForward
}

// isBaseDomain reports whether host, lowercased and without its port and a
// trailing dot, is the base domain. The normalisation can only widen what
// counts as the base domain, which is forwarded whole: never looser.
func isBaseDomain(host, base string) bool {
	h := strings.TrimSuffix(strings.ToLower(hostWithoutPort(host)), ".")
	return h == strings.ToLower(base)
}

// originalURI is the request target the visitor sent. Caddy strips a custom
// domain's mount before it proxies <mount>/_sitebin/* here, and authz named
// it twice (X-Sitebin-Strip and X-Sitebin-Mount, client copies removed
// before the gate): with both equal and set, the mount goes back in front.
// The base domain is proxied whole and strips nothing. A client that sets
// the two itself can at most name a path it could have requested directly.
func originalURI(r *http.Request, baseDomain string) string {
	strip := r.Header.Get(stripHeader)
	if strip != "" && strip == r.Header.Get(mountHeader) && !isBaseDomain(r.Host, baseDomain) {
		return strip + r.RequestURI
	}
	return r.RequestURI
}

// forward hands r to the writer under uri. A node without a router (the
// node does not forward) and a failed forward that wrote nothing are the
// gate's refusal — except a visitor's body that ran past this node's own
// read deadline, which gets the answer the writer gives an upload that ran
// out of time (errUploadTimedOut): this node's clock started first, so the
// writer never had the chance. A forward that failed
// after its answer began is aborted rather than finished as if it were
// whole. The router's contract says only ErrWriterUnreachable comes back,
// and only with nothing written; any other outcome is logged (the error
// alone, never the request), and the response is decided by what was
// written, not by what the router said.
func (a *API) forward(w http.ResponseWriter, r *http.Request, uri string) {
	if a.router == nil {
		a.unavailable(w)
		return
	}
	var body *bodyWatch
	if r.Body != nil && r.Body != http.NoBody {
		body = &bodyWatch{ReadCloser: r.Body}
		r.Body = body
	}
	tw := &wroteWriter{ResponseWriter: w}
	err := a.router.Forward(tw, r, ext.Forwarded{ClientIP: clientIP(r), Host: r.Host, URI: uri})
	if err == nil {
		return
	}
	if tw.wrote || !errors.Is(err, ext.ErrWriterUnreachable) {
		a.log.Error("cluster: the forward failed outside the router's contract", "err", err, "answer_began", tw.wrote)
	}
	if !tw.wrote {
		if body.timedOut(r) {
			storeError(w, errUploadTimedOut)
			return
		}
		a.unavailable(w)
		return
	}
	panic(http.ErrAbortHandler)
}

// bodySettle bounds how long bodyWatch.timedOut waits for a read of the
// body still returning.
const bodySettle = time.Second

// bodyWatch is a forwarded request's body as the router reads it: it
// records the first error a read returns, other than the body's end. Its
// mutex is held through each read, so that timedOut can wait for one still
// returning.
type bodyWatch struct {
	io.ReadCloser
	mu  sync.Mutex
	err error
}

func (b *bodyWatch) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF && b.err == nil {
		b.err = err
	}
	return n, err
}

// timedOut reports whether a read of the body ran past this node's own read
// deadline (os.ErrDeadlineExceeded, as bodyError tells an upload's). The
// router may read the body on a goroutine of its own, and net/http ends the
// request's context inside a failed read, before it returns: a forward can
// end on that context while the read that failed still returns. So once
// the context ended, timedOut waits, at most bodySettle, for a read in
// flight; with the context alive, no read has failed, and it waits for
// none. Without a body (nil) nothing timed out.
func (b *bodyWatch) timedOut(r *http.Request) bool {
	if b == nil {
		return false
	}
	var settle time.Duration
	if r.Context().Err() != nil {
		settle = bodySettle
	}
	deadline := time.Now().Add(settle)
	for !b.mu.TryLock() {
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(time.Millisecond)
	}
	defer b.mu.Unlock()
	return errors.Is(b.err, os.ErrDeadlineExceeded)
}

// wroteWriter records whether the answer began: a final header (101
// included), a byte of body, a flush or a hijack. An informational 1xx the
// writer relayed (a 100 Continue, a 103) is not the answer: a final status,
// the gate's 503 included, may still follow it. Unwrap keeps
// http.ResponseController reaching the writer underneath, for what is not
// tracked here (deadlines).
type wroteWriter struct {
	http.ResponseWriter
	wrote bool
}

func (w *wroteWriter) WriteHeader(code int) {
	if code < 100 || code > 199 || code == http.StatusSwitchingProtocols {
		w.wrote = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *wroteWriter) Write(b []byte) (int, error) {
	w.wrote = true
	return w.ResponseWriter.Write(b)
}

// FlushError flushes the writer underneath: a flush before any header sends
// the implied 200.
func (w *wroteWriter) FlushError() error {
	err := http.NewResponseController(w.ResponseWriter).Flush()
	if err == nil {
		w.wrote = true
	}
	return err
}

// Flush is FlushError for a caller that asserts http.Flusher.
func (w *wroteWriter) Flush() { w.FlushError() }

// Hijack hands the connection over: whatever happens on it next, the
// gate's refusal can no longer be written.
func (w *wroteWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	c, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.wrote = true
	}
	return c, rw, err
}

func (w *wroteWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// EnableForwarding makes a follower's authz name ForwardBackend as the
// upstream of a path view, a container site and a site that is not here, and a
// writer's that handed over. Call only when this node's Caddy runs the cluster
// Caddyfile and the forward listener serves ForwardHandler: the
// single-instance Caddyfile ignores that upstream on a path view and would
// serve the site's files after a 200. Until then — and on a node without a
// router — both refuse them.
func (a *API) EnableForwarding() { a.forwarding.Store(true) }

// forwardingLive reports whether authz may name ForwardBackend: a
// follower's, or a writer's that handed over.
func (a *API) forwardingLive() bool { return a.router != nil && a.forwarding.Load() }

// ForwardHandler is the forward listener's handler (ForwardBackend): Caddy
// sends it what authz named that upstream for — a path view, a container
// site, a site that is not here — after authz decided it. Caddy strips
// nothing on that route, so the request goes on as it came. A follower
// forwards while it is in rotation.
// A writer forwards only with the writer gate, which it asks again:
// a forward goes on whatever the rotation, which authz
// checked already; here or a refusal is the gate's refusal, since authz
// names the listener on the writer only for a forward. Every other node
// refuses.
func (a *API) ForwardHandler() http.Handler {
	return a.logMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := a.cluster
		switch {
		case n != nil && n.Follower():
			if !n.InRotation() {
				a.unavailable(w)
				return
			}
			a.forward(w, r, r.RequestURI)
		case a.writerGate != nil:
			adm, done := a.writerGate.AdmitWrite(r.Context())
			defer done()
			if adm != ext.AdmitForward {
				a.unavailable(w)
				return
			}
			a.forward(w, r, r.RequestURI)
		default:
			a.unavailable(w)
		}
	}))
}

// peerForwarded reports whether r carries this node's peer token: it came
// from a follower through this node's own intake. A node without a router
// has no token, and nothing matches an empty one.
func (a *API) peerForwarded(r *http.Request) bool {
	if a.peerToken == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(r.Header.Get(ext.PeerTokenHeader)), []byte(a.peerToken)) == 1
}

// Caddy's storage on a cluster node. Every
// node's Caddy runs the sitebin storage module, which reads <data>/caddy
// itself and asks the node's ext.ClusterStorage, mounted at storagePath on
// Internal, for every write, delete and lock. Only this process's Caddy may
// ask: storageGate admits a loopback peer that sends the storage token,
// which SetCluster makes for this process alone and which reaches Caddy
// only through its environment. Without a node there is neither
// the route nor a token.
const (
	storagePath        = "/internal/storage/"
	storageTokenHeader = "X-Sitebin-Storage-Token" // the module's header
)

// StorageToken is what this process's Caddy sends as storageTokenHeader:
// 32 random bytes in hex, made at SetCluster when the node offers
// ext.ClusterStorage; "" otherwise. It is never logged and never written
// to disk.
func (a *API) StorageToken() string { return a.storageToken }

// newStorageToken is 32 random bytes in hex.
func newStorageToken() string {
	b := make([]byte, 32)
	rand.Read(b) // never fails (crypto/rand)
	return hex.EncodeToString(b)
}

// storageGate admits only this process's Caddy to h: a request from a
// loopback peer (the TCP peer, never a header) carrying the storage token.
// Anything else is 403 and never reaches h. The token header is removed
// before h runs, so it travels no further. The refusal's log line names
// neither the token nor its header.
func (a *API) storageGate(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get(storageTokenHeader)
		if !fromLoopback(r) || a.storageToken == "" ||
			subtle.ConstantTimeCompare([]byte(got), []byte(a.storageToken)) != 1 {
			a.log.Warn("cluster: a request for Caddy's storage was refused", "loopback", fromLoopback(r), "token", got != "")
			writeError(w, http.StatusForbidden, "forbidden")
			return
		}
		r.Header.Del(storageTokenHeader)
		h.ServeHTTP(w, r)
	})
}
