package httpapi

import (
	"errors"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/store"
)

// authz answers Caddy's forward_auth subrequest for every content request on
// view subdomains, custom domains, and /v/<id> path views: 200 serve, 401 gate
// (body relayed to the client), 403 the warning page, 410 expired or locked, 404 unknown, 503 a site
// that is attached but could not be read.
func (a *API) authz(w http.ResponseWriter, r *http.Request) {
	var site *store.Site
	var err error
	pathMode := false
	host := r.Header.Get("X-Forwarded-Host")
	if host == "" {
		host = r.Host
	}
	// addr is the address the request came in on — the host, or on a custom
	// domain the host with the path it matched — and mount that path.
	addr, mount, reqPath := host, "", "/"
	if viewID := r.Header.Get("X-Sitebin-View"); viewID != "" {
		// /v/<id> path view — Caddy passes the id explicitly. It is the base
		// domain's, and so the writer's: a follower looks
		// nothing up and counts nothing, it names its forward listener
		// (forwardListener). The writer asks its gate first, before the
		// lookup, and a writer that handed over does the same.
		if a.follower() {
			a.forwardListener(w, nil, "")
			return
		}
		if g := a.writerGate; g != nil {
			adm, done := g.AdmitWrite(r.Context())
			defer done()
			if !a.authzAdmitted(w, adm, nil, "") {
				return
			}
		}
		pathMode = true
		site, err = a.st.ByViewID(viewID)
	} else {
		reqPath = requestPath(r.Header.Get("X-Forwarded-Uri"))
		site, addr, mount, err = a.siteByRequest(host, reqPath)
	}
	if errors.Is(err, store.ErrNotHere) {
		a.leaveToWriter(w, reqPath) // never "not found": the writer has the site
		return
	}
	if err != nil {
		a.authzLookupFailed(w, host, pathMode || a.onViewDomain(host), err)
		return
	}
	// A follower answers no site its replication cannot apply: its copy may
	// be looser than the writer's, or older, so nothing in it decides anything
	// here, neither the site's rules nor its addresses, routes or files.
	if !a.followerServes(site.ViewID) {
		a.leaveToWriter(w, reqPath)
		return
	}
	// <mount>/_sitebin/* is Sitebin's own, as /_sitebin/* is at the root,
	// where Caddy hands it to the backend before this gate: the backend's
	// routes apply each site's rules (lock, serving address, password).
	if mount != "" && strings.HasPrefix(underMount(reqPath, mount), "/_sitebin/") {
		w.Header().Set(upstreamHeader, publicBackend)
		w.Header().Set(stripHeader, mount)
		w.Header().Set(mountHeader, mount)
		w.WriteHeader(200)
		return
	}
	// A locked site is served to nobody, before any other rule: not after a
	// view password, not on a custom domain, not as a container's upstream.
	// This is the one place every content request passes through, so it is
	// the whole of "not served". The reason stays between the operator and
	// the owner; a visitor gets the generic sentence.
	if site.Meta.Deleting() {
		a.msgPage(w, 404, msgNoSiteTitle, msgNoSiteBody)
		return
	}
	if site.Meta.IsLocked() {
		// With where to report it: a visitor who came here from a phishing
		// mail may have more to tell.
		a.renderPage(w, 410, pageData{Title: msgSuspendedTitle, Message: msgSuspendedBody, Code: "410", Abuse: a.abuse()})
		return
	}
	if site.Meta.Expired(time.Now()) {
		a.msgPage(w, 410, "Site expired", "This site has reached its expiry date and is no longer available.")
		return
	}
	// The address may not serve the site at all: a custom domain that
	// redirects, or a generated address its owner switched off or redirected.
	// Caddy relays this answer to the client as it is, so the redirect leaves
	// without the file server, a container or the gate page being asked.
	switch rule := a.addressRule(site, addr, pathMode); rule.Mode {
	case store.ViewOff:
		a.msgPage(w, 404, msgNoSiteTitle, msgNoSiteBody)
		return
	case store.ViewRedirect:
		a.redirectAddress(w, r, site, rule, pathMode, mount)
		return
	}
	// A file site under a path is a directory: its relative links need the
	// slash. A container gets its path as it came.
	if mount != "" && reqPath == mount && site.Meta.Mode != store.ModeContainer {
		loc := mount + "/"
		if q := forwardedQuery(r.Header.Get("X-Forwarded-Uri")); q != "" {
			loc += "?" + q
		}
		w.Header().Set("Location", loc)
		w.WriteHeader(http.StatusPermanentRedirect)
		return
	}
	// A form on Sitebin's own pages needs the site id in path mode (Host is
	// the main domain).
	gateSite := ""
	if pathMode {
		gateSite = site.ViewID
	}
	if !site.Meta.ViewPasswordProtected || a.hasViewAccess(r, site) {
		if a.warnsFirst(r, site) {
			a.warningPage(w, sanitizeRedirect(r.Header.Get("X-Forwarded-Uri")), gateSite, mount)
			return
		}
		a.admit(w, r, site, pathMode, addr, mount)
		return
	}
	a.gatePage(w, 401, sanitizeRedirect(r.Header.Get("X-Forwarded-Uri")), "", gateSite, mount)
}

// What a visitor of a site reads that is Closed (store.Meta.Closed).
const (
	msgClosedTitle = "This site is closed"
	msgClosedBody  = "Its owner can open it to visitors again."
)

// upstreamHeader carries a container site's upstream from authz to Caddy,
// which copies it onto the request and proxies to it. Caddy strips any copy a
// client sent before forward_auth runs, so only authz can set it.
const upstreamHeader = "X-Sitebin-Upstream"

// admit answers a request that passed the gate. A file site is served by
// Caddy's file server on a bare 200. A container site is never served from
// its files — its tree holds the database's files and the compose file holds
// its passwords — so it is admitted only WITH an upstream, and otherwise
// answered here with a page saying why.
func (a *API) admit(w http.ResponseWriter, r *http.Request, site *store.Site, pathMode bool, addr, mount string) {
	if site.Meta.Mode == store.ModeContainer {
		if pathMode {
			a.msgPage(w, 404, "Not available here", "This app is served on its own address, not under a path.")
			return
		}
		// A follower runs no container. The request passed this gate as it
		// would the writer's (lock, expiry, address, password), and its
		// forward listener hands it to the writer, whose own authz picks
		// the app (forwardListener). The writer asks its gate first, before
		// it names the app, and a writer that handed over does the same.
		if a.follower() {
			a.forwardListener(w, site, mount)
			return
		}
		if g := a.writerGate; g != nil {
			adm, done := g.AdmitWrite(r.Context())
			defer done()
			if !a.authzAdmitted(w, adm, site, mount) {
				return
			}
		}
		// The address names a port — a generated address its own, a custom
		// domain its target — and the port a running service.
		endpoint := ""
		if a.cfg.SubdomainViews() || !a.isViewHost(addr) {
			endpoint = a.endpointOf(site, addr)
		}
		upstream, ok := site.Meta.Container.Upstream(endpoint)
		if !ok {
			if c := site.Meta.Container; c == nil || !c.Enabled || c.Status != store.ContainerRunning {
				a.msgPage(w, 503, "This app is not running", "Its owner has stopped it, or it is starting. Try again in a moment.")
			} else {
				a.msgPage(w, 404, "Nothing here", "No service of this app is mapped to this address.")
			}
			return
		}
		a.countView(r, site)
		a.recordPageView(r, site, site, "", addr, mount, pathMode)
		w.Header().Set(upstreamHeader, upstream)
		// Its folder too: the file server never sees it, but the trust
		// marker in it decides the security headers. The host does not
		// name it: a further address's label is no site's id.
		w.Header().Set(siteHeader, site.ViewID)
		if mount != "" {
			w.Header().Set(mountHeader, mount)
		}
		w.WriteHeader(200)
		return
	}
	// Its own folder was closed, so the file server showed nothing of it. It
	// is open to Sitebin again, and to visitors once the owner says so.
	if site.Meta.Closed != nil {
		a.msgPage(w, 403, msgClosedTitle, msgClosedBody)
		return
	}
	prefix := mount
	if pathMode {
		prefix = "/v/" + site.ViewID
	}
	// The compose file holds a container project's secrets and stays in the
	// site's root when the site leaves Container mode: no file mode ever
	// serves it, as if it did not exist. A path that Caddy would take for
	// another file than authz does names nothing either.
	uri := r.Header.Get("X-Forwarded-Uri")
	if p, ok := pathInSite(uri, prefix); !ok || namesCompose(p) {
		a.msgPage(w, 404, "Page not found", "There is no page at this address. Check the link for typos.")
		return
	}
	// A running test serves some visitors another site's files here
	// (abserve.go). Everything below about the answer is the served site's;
	// what is counted is this site's. A path view serves the site itself.
	served, version := site, ""
	if !pathMode {
		var b *store.Site
		version, b = a.versionFor(r, site)
		served = a.servedVersion(site, b, version, uri, prefix)
	}
	// Nor is a link, a pipe or a socket a container left behind: the file server
	// would follow the link, or open the pipe, and the request would never end.
	// For a path with no file the SPA fallback opens the start page.
	file := a.servedFile(served, uri, prefix)
	if leadsToSpecial(served, file.path) || served.Meta.SPAFallback && !file.isFile && leadsToSpecial(served, "/") {
		a.msgPage(w, 404, "Page not found", "There is no page at this address. Check the link for typos.")
		return
	}
	a.countView(r, site)
	a.recordPageView(r, site, served, version, addr, mount, pathMode)
	// A file site's Cache-Control, which Caddy sets on a 2xx or 304 only, and
	// the Content-Type of a file the system's table cannot name, set on a 2xx
	// only — both computed on the path the file server will see.
	cache := siteCacheControl(served.Meta, file)
	if !pathMode && site.Meta.Test.Running() { // paused too: see testCacheControl
		if v := testCacheControl(file.path, file.isFile); v != "" {
			cache = v
		}
	}
	if cache != "" {
		w.Header().Set(cacheHeader, cache)
	}
	if t := a.typeValue(served, file.rel, file.isFile); t != "" {
		w.Header().Set(typeHeader, t)
	}
	// The page Caddy shows for a 404 when the site has it.
	if t := served.Meta.NotFoundTarget(); t != "" && !leadsToSpecial(served, t) {
		w.Header().Set(notFoundHeader, t)
	}
	// The folder Caddy serves on every host (a path view's is the id in its
	// path, which Caddy sent here), and the path it strips.
	if !pathMode {
		w.Header().Set(siteHeader, served.ViewID)
		if v := a.canonicalAddress(site, addr, uri); v != "" {
			w.Header().Set(canonicalHeader, v)
		}
	}
	if mount != "" {
		w.Header().Set(stripHeader, mount)
	}
	w.WriteHeader(200)
}

// leadsToSpecial reports whether Caddy's file server would go through a link
// for p, a decoded path within the site, or open a named pipe, a socket or a
// device: on the way to p, at p itself, or as the index file of the folder p
// names. A link it follows wherever that leads, out of the site too, and opening
// a pipe never ends. Only a container can have made one, so a site that never
// was a container site costs no look at its files. Leaving container mode
// removes them, and so does the sweep; this is for a site that has not been
// through either yet, and for one whose files a former writer of a cluster kept.
//
// What cannot be looked at counts as one, but for what is not there: Caddy may
// open a file in a folder that nobody may list.
func leadsToSpecial(site *store.Site, p string) bool {
	if site.Meta.Container == nil {
		return false
	}
	root, err := store.OpenServedRoot(site)
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	defer root.Close()
	// look is what is at rel, nil when nothing is.
	look := func(rel string) (fi fs.FileInfo, special bool) {
		fi, err := root.Lstat(rel)
		if err != nil {
			return nil, !errors.Is(err, fs.ErrNotExist)
		}
		return fi, fi.Mode()&fs.ModeSymlink != 0 || fsx.Special(fi.Mode())
	}
	rel := "."
	fi, special := look(rel)
	for name := range strings.SplitSeq(path.Clean("/"+p), "/") {
		if name == "" {
			continue
		}
		if special || fi == nil {
			return special
		}
		if !fi.IsDir() {
			return false // a file has nothing below it
		}
		rel = path.Join(rel, name)
		fi, special = look(rel)
	}
	if special || fi == nil || !fi.IsDir() {
		return special
	}
	for _, name := range indexNames {
		if index, special := look(path.Join(rel, name)); special || index != nil {
			return special
		}
	}
	return false
}

// beaconRoute is where the analytics script sends its events, on every address
// that serves a site.
const beaconRoute = "/_sitebin/analytics/send"

// leaveToWriter answers authz on a follower for a site it does not answer
// itself, because the site is not here or its copy keeps failing to apply: the
// visitor gets the writer's answer, by the writer's rules, and the gate's 503
// while the writer cannot be reached. The writer never does the same with the
// site (followerServes), so a request is passed on once. The analytics beacon
// is never forwarded; under a path it comes through authz, too.
func (a *API) leaveToWriter(w http.ResponseWriter, reqPath string) {
	if strings.HasSuffix(reqPath, beaconRoute) {
		a.unavailable(w)
		return
	}
	a.forwardListener(w, nil, "")
}

// forwardListener answers authz for a path view or a site this node does not
// answer (site nil), or a container site, that the writer of the epoch answers,
// not this node: a follower's, or one a writer that handed over forwards. Once
// forwarding is live it names this node's forward listener, which hands the
// request on; until then (no router, or this node's Caddy may not run the
// cluster Caddyfile, which alone proxies on the upstream) it is refused with
// no upstream. A container's folder still decides the security headers here,
// and its mount rides along as for an app. No view is counted and no page view
// recorded: the writer counts the request it answers.
func (a *API) forwardListener(w http.ResponseWriter, site *store.Site, mount string) {
	if !a.forwardingLive() {
		a.unavailable(w)
		return
	}
	w.Header().Set(upstreamHeader, ForwardBackend)
	if site != nil {
		w.Header().Set(siteHeader, site.ViewID)
		if mount != "" {
			w.Header().Set(mountHeader, mount)
		}
	}
	w.WriteHeader(200)
}

// authzAdmitted answers authz on the writer for its gate's admission, and
// reports whether authz goes on to decide the request here (ext.AdmitHere).
// A forward names the forward listener, as on a follower; anything else is
// the gate's refusal.
func (a *API) authzAdmitted(w http.ResponseWriter, adm ext.Admission, site *store.Site, mount string) bool {
	switch adm {
	case ext.AdmitHere:
		return true
	case ext.AdmitForward:
		a.forwardListener(w, site, mount)
	default: // AdmitRefuse, and anything the core does not know
		a.unavailable(w)
	}
	return false
}

// namesCompose reports whether p, a path within a file site (pathInSite), is
// its compose file, or the File viewer's /_raw/ copy of it. Caddy hides both
// too (caddygen).
func namesCompose(p string) bool {
	return p == "/"+store.ComposeFile || p == "/_raw/"+store.ComposeFile
}

// tlsCheck is Caddy's on-demand TLS ask endpoint: 200 only for domains that
// exist in the domain index, on a follower also when their site is not here.
// Mandatory — it prevents certificate-issuance DoS via arbitrary domains
// pointed at this host, and one account from using up the orders of all
// (store.CertificateAllowed). A cluster follower out of rotation is refused
// before it (gateInternal).
func (a *API) tlsCheck(w http.ResponseWriter, r *http.Request) {
	domain := r.URL.Query().Get("domain")
	if domain == "" {
		http.Error(w, "missing domain", 400)
		return
	}
	switch err := a.st.CertificateAllowed(domain, time.Now()); {
	case errors.Is(err, store.ErrCertOrders):
		http.Error(w, "too many certificate orders", 429)
	case err != nil:
		http.Error(w, "unknown domain", 404)
	default:
		w.WriteHeader(200)
	}
}

// health answers the container healthcheck, and reports the capabilities an
// operator would otherwise have to infer from the environment.
//
// MCP and its OAuth mode both change how /mcp answers, and neither was
// visible from outside the process: an instance where OAuth is on answers
// every call that needs an account with a 401, which from outside looks much
// like a broken endpoint. This is the cheapest place to make that answerable.
//
// On a cluster node it adds the node's role and whether it is in rotation,
// asked of the node in memory. It answers 200 either way: the healthcheck
// is a liveness probe, and a restart would not bring a node back into
// rotation. A single instance has no "cluster" key.
func (a *API) health(w http.ResponseWriter, r *http.Request) {
	payload := map[string]any{
		"status":  "ok",
		"version": Version,
		"mcp":     a.cfg.MCPEnabled,
	}
	if a.cfg.MCPEnabled {
		payload["mcp_oauth"] = a.mcpOAuthEnabled()
		if a.mcpOAuthEnabled() {
			payload["mcp_issuer"] = a.cfg.MCPOAuthIssuer
			payload["mcp_resource"] = a.mcpResource()
		}
	}
	if n := a.cluster; n != nil {
		h := clusterHealth{Role: "writer", InRotation: n.InRotation()}
		if n.Follower() {
			h.Role = "follower"
		}
		payload["cluster"] = h
	}
	writeJSON(w, 200, payload)
}

// clusterHealth is the "cluster" part of a node's healthcheck answer.
type clusterHealth struct {
	Role       string `json:"role"` // "writer" or "follower"
	InRotation bool   `json:"in_rotation"`
}

// countView records a page view when tracking is on and the request looks like
// a browser navigation (Accept: text/html), so asset fetches aren't counted.
// On a cluster follower the view goes to the writer (addView).
func (a *API) countView(r *http.Request, site *store.Site) {
	if a.cfg.TrackViews && strings.Contains(r.Header.Get("Accept"), "text/html") {
		a.addView(site)
	}
}

// authzLookupFailed answers a lookup that found no site. ErrNotFound is "Site
// not found" (404), counted for the minute report; anything else is a site
// that is attached but could not be read, and that is "temporarily
// unavailable" (503) and an ERROR line, never a 404: an uptime monitor must
// not be told a site is gone because a read failed. view is a generated
// address or a path view.
func (a *API) authzLookupFailed(w http.ResponseWriter, host string, view bool, err error) {
	if errors.Is(err, store.ErrNotFound) {
		a.authzMisses.miss(host, view, err)
		a.msgPage(w, 404, msgNoSiteTitle, msgNoSiteBody)
		return
	}
	if logNow, suppressed := a.authzMisses.lookupError(); logNow {
		a.log.Error("authz: site lookup failed, answered 503", "host", reportHost(host), "err", err, "suppressed", suppressed)
	}
	w.Header().Set("Retry-After", "10")
	a.msgPage(w, 503, "Temporarily unavailable", "This site cannot be loaded right now. Try again in a moment.")
}
