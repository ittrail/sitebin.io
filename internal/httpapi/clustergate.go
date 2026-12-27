package httpapi

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

// The serving gate of a cluster node. The node enforces it itself, whatever
// a distributor or a DNS entry sends here:
//
//   - A node answers the public only while it is in rotation. Out of
//     rotation — switched off, behind the writer, or out of contact too long
//     — every public request and Caddy's authz get unavailable(), and a
//     follower's tls-check refuses issuance. The healthcheck always answers.
//     The writer still answers what a follower forwarded to it (its own
//     intake's peer token, peerForwarded), and its tls-check answers from
//     its indexes, the cluster's truth.
//   - A follower answers itself only what the route table (clusterroutes.go)
//     calls local: a site's static routes, the not-found page, the
//     analytics beacon and opt-out and the view apex.
//     Everything else is the writer's — the base domain, the
//     unlock, forms, reports — and goes there through
//     ext.ClusterRouter. A node without a router refuses all of it.
//     authz names the forward listener, for a path view, a
//     container site and a site this node does not answer (below), only once
//     forwarding is live (a router, and EnableForwarding called because Caddy
//     runs the cluster Caddyfile); until then it refuses them.
//   - A follower answers for no site whose replication keeps failing
//     (ClusterNode.Serves), nor for one the writer has and it does not
//     (store.ErrNotHere, never "not found"). The writer answers at each of the
//     site's addresses: authz names the forward listener, and the local routes
//     that answer for a site (the tracker, the opt-out, going on past the
//     warning page) forward. The beacon, which is never forwarded, gets
//     unavailable(), as everything of the site does while the writer cannot
//     be reached. tls-check knows the site's domains, and the node stays in
//     rotation for the others.
//   - A writer whose node offers the writer gate (ext.ClusterWriter)
//     asks it before it handles what the route table does not call local,
//     and before authz decides a path view or names a container's app: the
//     gate holds the request while this node hands over, and then answers
//     here, forward (this node handed over: the request goes to the writer
//     of the epoch as a follower's would) or refuse (unavailable()). Content
//     never asks, nor do a follower and a writer without the gate.
//
// The store's follower mode (ErrFollower) stays the backstop behind it.
// Without a node, the community build and every single instance, both gates
// are the handler they wrap.

// gateRetryAfter is the Retry-After, in seconds, of the gate's refusals.
const gateRetryAfter = 30

// SetCluster hands the API this process's cluster node, once, before
// Public and Internal build the listeners' handlers. nil, or no call at all,
// is a single instance. A node that is also an ext.ClusterRouter forwards
// the writer's routes, and its peer token is read here, once. A node that
// is also an ext.ClusterStorage gets a new storage token, which Internal's
// storage route requires (storageGate). A follower that is also an
// ext.ClusterHits gets the hits queue (clusterhits.go), which RunHits runs;
// a follower without one drops its views and hits. A node that booted as the
// writer and is also an ext.ClusterWriter gets the writer gate, and one that is
// also an ext.ClusterHolds says which sites must stay in container mode
// (refuseHeld); a process keeps its booted role, so a follower never has either.
func (a *API) SetCluster(n ext.ClusterNode) {
	a.cluster, a.router, a.writerGate, a.peerToken, a.hits, a.storageToken = n, nil, nil, "", nil, ""
	a.holds = nil
	if r, ok := n.(ext.ClusterRouter); ok {
		a.router, a.peerToken = r, r.PeerToken()
	}
	if _, ok := n.(ext.ClusterStorage); ok {
		a.storageToken = newStorageToken()
	}
	if n == nil {
		return
	}
	if !n.Follower() {
		a.writerGate, _ = n.(ext.ClusterWriter)
		a.holds, _ = n.(ext.ClusterHolds)
		return
	}
	if l, ok := n.(ext.ClusterHits); ok {
		a.hits = newHitsQueue(a.analytics, a.analyticsSalts, l, time.Now, a.log)
	} else {
		a.log.Debug("cluster: this follower has no statistics link; its view counts and analytics hits are dropped")
	}
}

// follower reports whether this process serves as a cluster follower.
func (a *API) follower() bool { return a.cluster != nil && a.cluster.Follower() }

// refuseHeld refuses to take a site out of container mode while the writer
// holds it back from the other nodes: its database is not complete in its files
// here, so they would be served without it, and the other nodes would drop
// their copy of it. nil on a single instance.
func (a *API) refuseHeld(site *store.Site) error {
	if a.holds == nil || !a.holds.SiteHeld(site.ViewID) {
		return nil
	}
	return &apiError{http.StatusConflict, "this site has to stay in container mode for now: its database is not complete in its files on this server, " +
		"and another server may have the only complete copy. If its " + store.ComposeFile + " is missing or broken, repair that first. " +
		"Otherwise try again in a few minutes; if it stays like this, ask the operator of this instance: `sitebin cluster status` names the site and the reason"}
}

// followerServes reports whether this node may serve the site viewID: true
// on a single instance and on the writer, which never ask; on a follower,
// false while the site's unit keeps failing to apply.
func (a *API) followerServes(viewID string) bool {
	return !a.follower() || a.cluster.Serves(viewID)
}

// refuseUnserved answers r, and reports true, when r is for a site this
// follower does not serve, or that is not here at all: the local routes
// that answer for a site decide nothing from a copy that may be looser than
// the writer's. The writer answers: with onward, r is forwarded; without, it
// gets unavailable(). The site is the one at r's address before any
// address rule, as authz finds it, since the rule is that copy's too. A site
// whose copy cannot be read (any lookup error but ErrNotFound) is refused with
// unavailable(): it is attached, so never "not found" (authz answers it 503
// too), and nothing may be decided or cached from that copy. A single instance
// and the writer never look.
func (a *API) refuseUnserved(w http.ResponseWriter, r *http.Request, onward bool) bool {
	if !a.follower() {
		return false
	}
	site, _, _, err := a.siteByAddress(r)
	switch notHere := errors.Is(err, store.ErrNotHere); {
	case errors.Is(err, store.ErrNotFound) && !notHere:
		return false // nothing is attached there: the route says so itself
	case err == nil && a.cluster.Serves(site.ViewID):
		return false
	case onward && (err == nil || notHere):
		a.forward(w, r, originalURI(r, a.cfg.BaseDomain))
	default:
		a.unavailable(w)
	}
	return true
}

// unavailable is the gate's refusal. It says nothing about the cluster: a
// visitor only needs to know to come back.
func (a *API) unavailable(w http.ResponseWriter) {
	w.Header().Set("Retry-After", strconv.Itoa(gateRetryAfter))
	w.Header().Set("Cache-Control", "no-store")
	a.msgPage(w, http.StatusServiceUnavailable, "Temporarily unavailable", "This server is not answering this request right now. Try again in a moment.")
}

// gatePublic is the gate in front of the public handler next; mux is
// Public's own, which the route table is matched against. On the writer the
// table is matched only with the writer gate, and a local route never asks
// it. done is deferred, so it runs once the answer is complete, also when
// the handler or the forward panics.
func (a *API) gatePublic(mux *http.ServeMux, next http.Handler) http.Handler {
	n, g := a.cluster, a.writerGate
	if n == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !n.InRotation() && !a.peerForwarded(r) {
			a.unavailable(w)
			return
		}
		if !n.Follower() {
			if g == nil || a.routeOf(mux, r) == routeLocal {
				next.ServeHTTP(w, r)
				return
			}
			adm, done := g.AdmitWrite(r.Context())
			defer done()
			switch adm {
			case ext.AdmitHere:
				next.ServeHTTP(w, r)
			case ext.AdmitForward:
				a.forward(w, r, originalURI(r, a.cfg.BaseDomain))
			default: // AdmitRefuse, and anything the core does not know
				a.unavailable(w)
			}
			return
		}
		switch a.routeOf(mux, r) {
		case routeLocal:
			next.ServeHTTP(w, r)
		case routeForward:
			a.forward(w, r, originalURI(r, a.cfg.BaseDomain))
		default:
			a.unavailable(w)
		}
	})
}

// gateInternal is the gate in front of the internal handler, Internal's
// mux. Caddy's healthcheck (/internal/health) always passes, on every node.
// The rules key on the pattern the mux picks, so every spelling of a path
// the mux takes for a route is that route here.
func (a *API) gateInternal(mux *http.ServeMux) http.Handler {
	n := a.cluster
	if n == nil {
		return mux
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, pattern := mux.Handler(r)
		switch pattern {
		case "GET /internal/authz":
			// Caddy relays the refusal to the visitor. A request a follower
			// forwarded reaches the writer's authz with the peer token.
			if !n.InRotation() && !a.peerForwarded(r) {
				a.unavailable(w)
				return
			}
		case "GET /internal/tls-check":
			// A follower out of rotation obtains no certificate. The writer
			// answers from its indexes whatever its switch.
			if n.Follower() && !n.InRotation() {
				http.Error(w, "not serving", http.StatusForbidden)
				return
			}
		}
		// A pattern the table does not know (the mux's 404 or 405) is never
		// the permissive class.
		if c, ok := internalRoutes[pattern]; n.Follower() && (!ok || c == routeRefuse) {
			a.unavailable(w)
			return
		}
		mux.ServeHTTP(w, r)
	})
}
