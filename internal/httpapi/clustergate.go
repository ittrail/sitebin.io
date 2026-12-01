package httpapi

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/ittrail/sitebin.io/internal/ext"
)

// The serving gate of a cluster node. The node enforces it itself, whatever
// a distributor or a DNS entry sends here:
//
//   - A node answers the public only while it is in rotation. Out of
//     rotation — switched off, behind the writer, or out of contact too long
//     — every public request and Caddy's authz get unavailable(), and
//     tls-check refuses issuance. The healthcheck always answers.
//   - A follower answers on a content host only what it can answer from its
//     own copy: a site's static routes, the not-found page, the view-password
//     unlock and the view apex. Everything
//     else is the writer's — the base domain with its /v/<id> path views
//     (authz refuses those), forms, reports, the beacon — and a
//     follower refuses it.
//   - A follower serves no site whose replication keeps failing
//     (ClusterNode.Serves): authz and the unlock answer unavailable()
//     for that site alone, and the node stays in rotation for the others.
//
// The store's follower mode (ErrFollower) stays the backstop behind it.
// Without a node, the community build and every single instance, both gates
// are the handler they wrap.

// gateRetryAfter is the Retry-After, in seconds, of the gate's refusals.
const gateRetryAfter = 30

// SetCluster hands the API this process's cluster node, once, before
// Public and Internal build the listeners' handlers. nil, or no call at all,
// is a single instance.
func (a *API) SetCluster(n ext.ClusterNode) { a.cluster = n }

// follower reports whether this process serves as a cluster follower.
func (a *API) follower() bool { return a.cluster != nil && a.cluster.Follower() }

// followerServes reports whether this node may serve the site viewID: true
// on a single instance and on the writer, which never ask; on a follower,
// false while the site's unit keeps failing to apply.
func (a *API) followerServes(viewID string) bool {
	return !a.follower() || a.cluster.Serves(viewID)
}

// unavailable is the gate's refusal. It says nothing about the cluster: a
// visitor only needs to know to come back.
func (a *API) unavailable(w http.ResponseWriter) {
	w.Header().Set("Retry-After", strconv.Itoa(gateRetryAfter))
	w.Header().Set("Cache-Control", "no-store")
	a.msgPage(w, http.StatusServiceUnavailable, "Temporarily unavailable", "This server is not answering this request right now. Try again in a moment.")
}

// gatePublic is the gate in front of the public handler.
func (a *API) gatePublic(next http.Handler) http.Handler {
	n := a.cluster
	if n == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !n.InRotation() || n.Follower() && !a.followerLocal(r) {
			a.unavailable(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// gateInternal is the gate in front of the internal handler. Caddy's
// healthcheck (/internal/health) always passes, on every node.
func (a *API) gateInternal(next http.Handler) http.Handler {
	n := a.cluster
	if n == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/authz":
			if !n.InRotation() {
				a.unavailable(w) // Caddy relays it to the visitor
				return
			}
		case "/internal/tls-check":
			// A node out of rotation obtains no certificate.
			if !n.InRotation() {
				http.Error(w, "not serving", http.StatusForbidden)
				return
			}
		case "/internal/analytics/import":
			// An import writes day files: the writer's.
			if n.Follower() {
				a.unavailable(w)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// followerLocalRoutes are the /_sitebin/ routes a follower answers itself,
// exactly as server.go registers them. Each reads only replicated data and
// writes nothing. Every other /_sitebin/ route is the writer's: the CSP
// report, the analytics beacon and opt-out, the forms.
// TestFollowerRouteTableComplete holds every /_sitebin/ route of server.go
// to this list or to its list of the others.
var followerLocalRoutes = []string{
	"GET /_sitebin/assets/{path...}",
	"GET /_sitebin/embed.js",
	"GET /_sitebin/qrcode.min.js",
	"GET /_sitebin/altcha.js",
	"GET /_sitebin/analytics.js",
	"GET /_sitebin/not-found",
	// The unlock is answered here, against the
	// replicated hash and secret, with this node's attempt limiters.
	"POST /_sitebin/unlock",
}

// followerLocalMux matches a request against followerLocalRoutes by the
// rules of Public's own mux, so a pattern means here what it means there
// (GET also matching HEAD, {path...}).
var followerLocalMux = func() *http.ServeMux {
	m := http.NewServeMux()
	for _, p := range followerLocalRoutes {
		m.Handle(p, localRoute{})
	}
	return m
}()

// localRoute marks a match in followerLocalMux; it never serves.
type localRoute struct{}

func (localRoute) ServeHTTP(http.ResponseWriter, *http.Request) {}

// followerLocal reports whether a follower answers r itself: a request on a
// host other than the base domain for one of followerLocalRoutes, or any
// request on the view apex or its www. A route under a custom
// domain's path arrives as at the root: Caddy strips the mount before it
// proxies <mount>/_sitebin/* here and names it in X-Sitebin-Mount (authz's
// answer; caddygen's @strip and @sitebinroute).
func (a *API) followerLocal(r *http.Request) bool {
	// The base domain is the writer's. A trailing dot is stripped for this
	// refusal only, where it can only make the gate stricter: a host
	// classified here as the base domain is refused whatever comes after.
	host := strings.TrimSuffix(strings.ToLower(hostWithoutPort(r.Host)), ".")
	if host == strings.ToLower(a.cfg.BaseDomain) {
		return false
	}
	// The view apex and its www, whatever the path or method: viewApexGuard
	// answers every request there from configuration alone (the info page,
	// security.txt, else its 404), so none reaches the mux. Its own test
	// decides, on the raw Host and never a looser normalisation of it: a host
	// the guard does not take for the apex (sites.example. with its trailing
	// dot, www.<base> on a single-domain install) goes on to the mux, and is
	// local here only as one of the routes below.
	if a.viewApexHost(r.Host) {
		return true
	}
	// A path the mux would first redirect, or a method no local route
	// takes, finds another handler: not local. The patterns name no host:
	// each handler answers whatever host it is asked on, as it does on a
	// single instance.
	h, _ := followerLocalMux.Handler(r)
	_, ok := h.(localRoute)
	return ok
}
