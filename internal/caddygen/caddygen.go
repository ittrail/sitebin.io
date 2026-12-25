// Package caddygen renders the Caddyfile that fronts Sitebin. Caddy does all
// TLS, routing, and static serving; the backend only answers proxied app
// routes plus the internal authz/tls-check subrequests. The file is fully
// determined by the environment configuration — operators never edit it.
package caddygen

import (
	"fmt"
	"slices"
	"strings"

	"github.com/ittrail/sitebin.io/internal/config"
)

// Extra is what a Caddyfile needs to know beyond the configuration.
type Extra struct {
	// Cluster: the node started in cluster mode. Never the role.
	Cluster bool
}

const (
	// IntakePort is the cluster intake port: the writer's intake hands a
	// forwarded request to its own Caddy there, with a PROXY v2 header naming
	// the visitor. It is plain HTTP in both modes:
	// an http:// block creates no certificate policy that could
	// collide with the public block's for the same name, and a loopback hop
	// gains nothing from TLS. It is bound to 127.0.0.1 only: the
	// Intake dials 127.0.0.1, and on a host without IPv6 loopback Caddy
	// could not bind [::1] and would refuse its whole configuration.
	IntakePort = "8480"
	// peerHeader mirrors ext.PeerTokenHeader: the peer token the intake sets
	// on a forwarded request, which an app must never see.
	peerHeader = "X-Sitebin-Peer"
)

// forwardBackend is the forward listener a follower's authz names as the
// upstream of a request the writer answers (httpapi.ForwardBackend).
const forwardBackend = "127.0.0.1:8081"

// stopGrace is how long a stopping Caddy waits for open connections before it
// cuts them; without it, it waits without an end. It leaves the rest of the
// shutdown its time within Docker's ten seconds. Only the stop is bounded by
// it in effect: Sitebin never reloads Caddy (admin is off). A cluster node
// has none: its planned end lets Caddy finish what is open, and Sitebin itself
// bounds that (SITEBIN_CLUSTER_STOP_GRACE).
const stopGrace = "5s"

// proxyProtocolTimeout bounds how long a listener waits for a PROXY header.
const proxyProtocolTimeout = "5s"

// Generate renders the complete Caddyfile for cfg: GenerateWith with
// nothing extra.
func Generate(cfg config.Config) string { return GenerateWith(cfg, Extra{}) }

// GenerateWith renders the complete Caddyfile for cfg and x. With x empty,
// SITEBIN_PROXY_FROM and SITEBIN_ACME_CA unset and HTTP/3 on, it is the
// Caddyfile of a single instance, without a trace of the others.
func GenerateWith(cfg config.Config, x Extra) string {
	var b strings.Builder

	// ---- global options ----
	b.WriteString("{\n\tadmin off\n")
	if !x.Cluster {
		fmt.Fprintf(&b, "\tgrace_period %s\n", stopGrace)
	}
	writeLog(&b)
	if cfg.ACMEEmail != "" {
		fmt.Fprintf(&b, "\temail %s\n", cfg.ACMEEmail)
	}
	// A private ACME CA issues the certificates in the public CAs' stead;
	// its endpoint is trusted by the operator's root when one is named.
	if cfg.ACMECA != "" {
		fmt.Fprintf(&b, "\tacme_ca %s\n", cfg.ACMECA)
	}
	if cfg.ACMECARoot != "" {
		fmt.Fprintf(&b, "\tacme_ca_root %s\n", cfg.ACMECARoot)
	}
	if x.Cluster {
		// Certificates live with the writer, and every node reads and writes
		// them through its backend. The token is the
		// backend's per-process secret, handed to Caddy in its environment
		// and never written here.
		fmt.Fprintf(&b, "\tstorage sitebin {\n\t\troot %s/caddy\n\t\tbackend http://%s\n\t\ttoken {env.SITEBIN_STORAGE_TOKEN}\n\t}\n", cfg.DataDir, backend("9000"))
	} else {
		fmt.Fprintf(&b, "\tstorage file_system %s/caddy\n", cfg.DataDir)
	}
	if cfg.HTTPOnly {
		b.WriteString("\tauto_https off\n")
	} else {
		fmt.Fprintf(&b, "\ton_demand_tls {\n\t\task http://%s/internal/tls-check\n\t}\n", backend("9000"))
	}
	writeServers(&b, cfg, x)
	b.WriteString("}\n\n")

	scheme := ""
	if cfg.HTTPOnly {
		scheme = "http://"
	}
	public := siteAddrs{host: func(h string) string { return scheme + h }, catchAll: "https://"}
	if cfg.HTTPOnly {
		public.catchAll = "http://:80"
	}
	writeSites(&b, cfg, x, public)

	if !cfg.HTTPOnly {
		// Redirect plain-HTTP custom-domain hits; ACME HTTP-01 challenges are
		// intercepted by Caddy before this site matches.
		b.WriteString("\nhttp:// {\n\tredir https://{host}{uri} permanent\n}\n")
	}

	if x.Cluster {
		// ---- the cluster intake: every site block again, on 127.0.0.1 ----
		// A forwarded request reaches this Caddy through the intake port,
		// with the visitor's address in a PROXY header. Only this listener
		// accepts one from loopback. It is plain HTTP
		// whatever the mode.
		intake := siteAddrs{
			host:     func(h string) string { return "http://" + h + ":" + IntakePort },
			catchAll: "http://:" + IntakePort,
			intake:   true,
		}
		b.WriteString("\n")
		writeSites(&b, cfg, x, intake)
	}
	return b.String()
}

// writeLog emits Caddy's one log, the default one every logger of Caddy
// writes to: errors, and access and debug lines if anyone turns them on.
//
// Caddy logs a request with all its headers when something goes wrong with
// it — a warning for every answer a visitor aborts — and hides four of them
// only (Cookie, Set-Cookie, Authorization, Proxy-Authorization). The edit
// password travels in X-Edit-Password, a payment webhook's signature and a
// container app's own API key in headers of their own, and a query carries
// download tickets, confirmation links and sign-in codes. Which header holds
// a secret is not Caddy's to know, nor for a container's app Sitebin's, so
// none is logged: every object of headers goes, the visitor's, the
// upstream's and the answer's, and every query is replaced. What stays tells
// a request apart: method, host, path, address, upstream, status, duration
// and error. The path holds a site's edit id, as Sitebin's own request log
// does; it opens nothing without the password.
//
// Not covered, because a filter reads fields and never the message: Go's own
// line about bytes an upstream sends on an idle connection.
func writeLog(b *strings.Builder) {
	b.WriteString("\tlog {\n\t\tformat filter {\n")
	for _, uri := range []string{"request>uri", "uri"} {
		fmt.Fprintf(b, "\t\t\t%s regexp [?].* ?REDACTED\n", uri)
	}
	for _, headers := range []string{"request>headers", "resp_headers", "headers"} {
		fmt.Fprintf(b, "\t\t\t%s delete\n", headers)
	}
	b.WriteString("\t\t}\n\t}\n")
}

// backend is the address of one of the backend's listeners. Caddy and the
// backend share the container; the backend listens on loopback and nothing
// else may reach it.
func backend(port string) string { return "127.0.0.1:" + port }

// siteAddrs says where a set of site blocks listens.
type siteAddrs struct {
	host     func(string) string // a named host's address, the wildcard's too
	catchAll string              // the custom-domain catch-all's address
	// intake: the cluster intake's blocks, which listen on 127.0.0.1 only and
	// carry no tls lines.
	intake bool
}

// open starts a site block at addr.
func (a siteAddrs) open(b *strings.Builder, addr string) {
	fmt.Fprintf(b, "%s {\n", addr)
	if a.intake {
		b.WriteString("\tbind 127.0.0.1\n")
	}
}

// routeOpts says how a site block's routes differ from a single instance's.
type routeOpts struct {
	// cluster: a request authz sends to the forward listener goes there, and
	// an app never sees the peer token.
	cluster bool
	// httpsApps: an app behind the plain-HTTP intake of an HTTPS node is told
	// that the visitor came over HTTPS, as it is on the public port. Caddy
	// would tell it "http", the scheme of the loopback hop.
	httpsApps bool
}

// writeServers emits the servers options, each keyed by its listener
// address (a keyless block would apply to every listener and shadow the
// keyed ones), and each only when it carries something. A public port takes
// a PROXY header from the operator's SITEBIN_PROXY_FROM only; the intake's
// one listener takes one from 127.0.0.1 only.
func writeServers(b *strings.Builder, cfg config.Config, x Extra) {
	var allow []string
	for _, p := range cfg.ProxyFrom {
		allow = append(allow, p.String())
	}
	ports := []string{":443", ":80"}
	if cfg.HTTPOnly {
		ports = []string{":80"}
	}
	for _, port := range ports {
		h1h2 := port == ":443" && !cfg.HTTP3
		if len(allow) == 0 && !h1h2 && !x.Cluster {
			continue
		}
		fmt.Fprintf(b, "\tservers %s {\n", port)
		writeWrappers(b, x.Cluster, allow)
		if h1h2 {
			b.WriteString("\t\tprotocols h1 h2\n")
		}
		b.WriteString("\t}\n")
	}
	if !x.Cluster {
		return
	}
	fmt.Fprintf(b, "\tservers 127.0.0.1:%s {\n", IntakePort)
	writeWrappers(b, false, []string{"127.0.0.1/32"})
	b.WriteString("\t}\n")
}

// writeWrappers emits a servers block's listener wrappers, if it needs any:
// the enterprise image's sitebin_linger, which on a planned end keeps a
// connection until its client has everything and wants the TCP connection
// itself, so it comes first; the PROXY header, accepted from allow only; then
// TLS (a no-op on a plain-HTTP listener such as :80 or the intake's).
func writeWrappers(b *strings.Builder, linger bool, allow []string) {
	if !linger && len(allow) == 0 {
		return
	}
	b.WriteString("\t\tlistener_wrappers {\n")
	if linger {
		b.WriteString("\t\t\tsitebin_linger\n")
	}
	if len(allow) > 0 {
		fmt.Fprintf(b, "\t\t\tproxy_protocol {\n\t\t\t\ttimeout %s\n\t\t\t\tallow %s\n\t\t\t}\n", proxyProtocolTimeout, strings.Join(allow, " "))
	}
	b.WriteString("\t\t\ttls\n\t\t}\n")
}

// writeSites emits every site block but the http:// redirect, at a's
// addresses. The last block ends without a blank line after it.
func writeSites(b *strings.Builder, cfg config.Config, x Extra, a siteAddrs) {
	untrusted := untrustedCSP(cfg)
	o := routeOpts{cluster: x.Cluster, httpsApps: a.intake && !cfg.HTTPOnly}
	// The intake carries no tls lines: its blocks are http://, and the
	// certificates belong to the public blocks alone.
	viewTLS := func() {
		if !a.intake {
			writeViewTLS(b, cfg)
		}
	}

	// ---- main domain: UI + API + WebDAV (+ optional /v/<id> path views) ----
	a.open(b, a.host(cfg.BaseDomain))
	b.WriteString("\tencode zstd gzip\n")
	writeHSTS(b, cfg, true)
	if cfg.PathViews() {
		writePathViewRoutes(b, cfg.DataDir, untrusted, o)
		b.WriteString("\thandle {\n")
		writeBackendProxy(b, "\t\t")
		b.WriteString("\t}\n")
		// Only the path views raise a 404 error here: the backend's own 404s
		// are answers, which handle_errors never sees.
		writeNotFound(b)
	} else {
		writeBackendProxy(b, "\t")
	}
	b.WriteString("}\n\n")

	// ---- view subdomains: wildcard cert, pure static serving ----
	if cfg.SubdomainViews() {
		a.open(b, a.host("*."+cfg.ViewDomain))
		viewTLS()
		writeHSTS(b, cfg, true)
		writeContentRoutes(b, cfg.DataDir, untrusted, false, o)
		writeNotFound(b)
		b.WriteString("}\n\n")
	}

	// ---- the view domain's apex and www: who serves this, how to report ----
	// A separate view domain answered nothing at its apex (the custom-domain
	// catch-all asked the backend, which refused, so no certificate existed)
	// and www fell into the wildcard as a site id that cannot exist. Both now
	// go to the backend, which answers them with the info page and
	// security.txt only. A named host sorts before the wildcard in Caddy, and
	// the apex needs a certificate of its own, obtained the way the
	// wildcard's is.
	if hosts := viewApexHosts(cfg); len(hosts) > 0 {
		for i := range hosts {
			hosts[i] = a.host(hosts[i])
		}
		a.open(b, strings.Join(hosts, ", "))
		viewTLS()
		b.WriteString("\tencode zstd gzip\n")
		writeHSTS(b, cfg, true)
		writeBackendProxy(b, "\t")
		b.WriteString("}\n\n")
	}

	// ---- custom domains: catch-all with on-demand TLS ----
	a.open(b, a.catchAll)
	if !cfg.HTTPOnly && !a.intake {
		b.WriteString("\ttls {\n\t\ton_demand\n\t}\n")
	}
	writeHSTS(b, cfg, false)
	writeContentRoutes(b, cfg.DataDir, untrusted, true, o)
	writeNotFound(b)
	b.WriteString("}\n")
}

// viewApexHosts are the hosts the view domain's info page answers on: the
// apex and www, when user content lives on a domain of its own and on
// subdomains. None on a single-domain install, where the apex is the app.
// A base domain that happens to be one of them keeps its own block.
func viewApexHosts(cfg config.Config) []string {
	if cfg.ViewDomain == cfg.BaseDomain || !cfg.SubdomainViews() {
		return nil
	}
	var out []string
	for _, h := range []string{cfg.ViewDomain, "www." + cfg.ViewDomain} {
		if h != cfg.BaseDomain {
			out = append(out, h)
		}
	}
	return out
}

// writeViewTLS emits the tls block of the view domain's certificates: the
// operator's snippet, or the DNS challenge the wildcard needs. The apex uses
// the same, so both are issued the same way.
func writeViewTLS(b *strings.Builder, cfg config.Config) {
	if cfg.HTTPOnly {
		return
	}
	b.WriteString("\ttls {\n")
	if cfg.TLSSnippet != "" {
		for _, line := range strings.Split(cfg.TLSSnippet, "\n") {
			fmt.Fprintf(b, "\t\t%s\n", line)
		}
	} else {
		fmt.Fprintf(b, "\t\tdns %s {env.SITEBIN_DNS_TOKEN}\n", cfg.DNSProvider)
		// Managed DNS backends publish zone changes with a delay, and
		// recursive resolvers negative-cache the challenge name; skip
		// the pre-check and give the record a fixed head start instead.
		b.WriteString("\t\tpropagation_delay 60s\n")
	}
	b.WriteString("\t}\n")
}

// hstsMaxAge is one year, the value preload lists and every hardening guide
// ask for.
const hstsMaxAge = "max-age=31536000"

// writeHSTS emits Strict-Transport-Security for a TLS site block. A plain
// `header` directive at site level, so the gate page, the 404 relay and the
// backend-proxied /_sitebin/* routes all carry it — the `header` directive
// sorts before every handler in Caddy's directive order, and upstream headers
// are merged into the response, not substituted for it.
//
// includeSubDomains goes on the domains Sitebin itself owns — the main
// domain and the view wildcard, where everything below is this Caddy over
// TLS — and NOT on the custom-domain catch-all: docs.customer.example is the
// customer's zone, and pinning *.docs.customer.example for a year is not
// Sitebin's decision to make. Nothing is emitted in HTTP-only mode, where a
// browser that once saw the header over TLS would refuse the plain instance.
func writeHSTS(b *strings.Builder, cfg config.Config, subdomains bool) {
	if cfg.HTTPOnly {
		return
	}
	v := hstsMaxAge
	if subdomains {
		v += "; includeSubDomains"
	}
	fmt.Fprintf(b, "\theader Strict-Transport-Security %q\n", v)
}

// writePathViewRoutes emits main-domain routing for /v/<view-id> path views.
// A `route` block preserves directive order so forward_auth sees the full URI
// (for the gate redirect) before it is stripped for the file server.
//
// In a cluster, authz may name an upstream for a path view too (a follower
// forwards what only the writer can answer): the request goes there with
// its full URI, before the prefix is stripped.
func writePathViewRoutes(b *strings.Builder, dataDir, untrusted string, o routeOpts) {
	b.WriteString("\t# --- path-served sites: /v/<view-id>/ (SITEBIN_VIEW_ACCESS=path|both) ---\n")
	b.WriteString("\t@viewbare path_regexp vb ^/v/([a-z2-7]{26})$\n")
	b.WriteString("\tredir @viewbare /v/{re.vb.1}/ 308\n")
	b.WriteString("\t@view path_regexp view ^/v/([a-z2-7]{26})/.*$\n")
	b.WriteString("\thandle @view {\n")
	b.WriteString("\t\troute {\n")
	copied := []string{"Set-Cookie", cacheHeader, notFoundHeader, typeHeader}
	if o.cluster {
		copied = append(copied, upstreamHeader)
	}
	writeStrip(b, "\t\t\t")
	fmt.Fprintf(b, "\t\t\tforward_auth %s {\n\t\t\t\turi /internal/authz\n\t\t\t\theader_up X-Sitebin-View {re.view.1}\n\t\t\t\tcopy_headers %s\n\t\t\t}\n", backend("9000"), strings.Join(copied, " "))
	if o.cluster {
		fmt.Fprintf(b, "\t\t\t@proxied header %s *\n", upstreamHeader)
		writeUpstreamProxy(b, "@proxied", o)
	}
	b.WriteString("\t\t\turi strip_prefix /v/{re.view.1}\n")
	fmt.Fprintf(b, "\t\t\troot * %s/sites/{re.view.1}/files\n", dataDir)
	writeSecurityHeaders(b, "\t\t\t", untrusted, false, true)
	writeCacheHeader(b, "\t\t\t")
	writeTypeHeader(b, "\t\t\t")
	writeFileServing(b, "\t\t\t", dataDir+"/sites/{re.view.1}/files")
	b.WriteString("\t\t}\n")
	b.WriteString("\t}\n")
}

// writeContentRoutes emits the shared routing shape of every content origin:
// /_sitebin/* goes to the backend (unlock endpoint + shared viewer assets),
// everything else passes the authz gate then hits the file server.
//
// The chain is wrapped in a `route` block, exactly like the path views, and
// that is load-bearing: a plain `handle` block is sorted by Caddy's global
// directive order, in which `header` runs BEFORE `forward_auth`. The header
// handler sets its headers the moment it runs, so the 401 gate page that
// forward_auth relays went out carrying the untrusted policy — including
// `form-action 'none'` — and the browser refused to submit the unlock form on
// every site without the trust marker. Inside `route` the written order
// holds: the gate answers first, and only a request that passed it reaches
// the header directives.
//
// The folder served is authz's answer (siteHeader) on every host, and never a
// part of the host's name. Only authz knows which site answers: a custom
// domain may carry a path, where the site mounted at the longest matching one
// serves, and a generated address may be a further one of an app, whose label
// is no site's id. An answer that names no folder serves no file.
//
// mounts is the custom-domain catch-all, where a custom domain may carry a
// path: a file site under a path has authz's stripHeader stripped, Sitebin's
// own routes under a path go to the backend before the site's security
// headers (a gate page carrying the untrusted policy's form-action 'none'
// could not be submitted again), and a container under a path is told its
// prefix.
//
// In a cluster, a request authz sends to the forward listener goes there
// right after the gate, before this node sets a single header of its own:
// the writer's answer already carries them, and each must arrive exactly
// once.
func writeContentRoutes(b *strings.Builder, dataDir, untrusted string, mounts bool, o routeOpts) {
	b.WriteString("\tencode zstd gzip\n")
	b.WriteString("\t@backend path /_sitebin/*\n\thandle @backend {\n")
	writeBackendProxy(b, "\t\t")
	b.WriteString("\t}\n")
	b.WriteString("\thandle {\n\t\troute {\n")
	writeStrip(b, "\t\t\t")
	// Pin X-Forwarded-Host to Caddy's own {host} placeholder, so authz answers
	// for the host that was asked: its site, that address's own rule and
	// password. A client-supplied X-Forwarded-Host would choose another host's.
	fmt.Fprintf(b, "\t\t\tforward_auth %s {\n\t\t\t\turi /internal/authz\n\t\t\t\theader_up X-Forwarded-Host {host}\n\t\t\t\tcopy_headers Set-Cookie %s %s %s %s %s %s %s %s\n\t\t\t}\n", backend("9000"), upstreamHeader, cacheHeader, siteHeader, stripHeader, mountHeader, notFoundHeader, typeHeader, canonicalHeader)
	root := fmt.Sprintf("%s/sites/{http.request.header.%s}/files", dataDir, siteHeader)
	fmt.Fprintf(b, "\t\t\troot * %s\n", root)
	if o.cluster {
		fmt.Fprintf(b, "\t\t\t@forward header %s %s\n", upstreamHeader, forwardBackend)
		fmt.Fprintf(b, "\t\t\treverse_proxy @forward %s\n", forwardBackend)
	}
	if mounts {
		fmt.Fprintf(b, "\t\t\t@strip header %s *\n", stripHeader)
		fmt.Fprintf(b, "\t\t\turi @strip strip_prefix {http.request.header.%s}\n", stripHeader)
		fmt.Fprintf(b, "\t\t\t@sitebinroute header %s %s\n", upstreamHeader, backend("8080"))
		fmt.Fprintf(b, "\t\t\treverse_proxy @sitebinroute %s\n", backend("8080"))
	}
	writeSecurityHeaders(b, "\t\t\t", untrusted, true, !mounts)
	writeCacheHeader(b, "\t\t\t")
	writeTypeHeader(b, "\t\t\t")
	writeCanonicalHeader(b, "\t\t\t")
	// A container site: authz admitted it WITH an upstream, so it is proxied
	// there and never reaches the file server below. authz never admits a
	// container site without one.
	if mounts {
		// Under a path, with the prefix the app was mounted at.
		fmt.Fprintf(b, "\t\t\t@proxiedmount {\n\t\t\t\theader %s *\n\t\t\t\theader %s *\n\t\t\t}\n", upstreamHeader, mountHeader)
		fmt.Fprintf(b, "\t\t\treverse_proxy @proxiedmount {http.request.header.%s} {\n\t\t\t\theader_up X-Forwarded-Prefix {http.request.header.%s}\n", upstreamHeader, mountHeader)
		writeAppHeaders(b, o)
		writeAppTransport(b)
		b.WriteString("\t\t\t}\n")
	}
	fmt.Fprintf(b, "\t\t\t@proxied header %s *\n", upstreamHeader)
	writeUpstreamProxy(b, "@proxied", o)
	writeFileServing(b, "\t\t\t", root)
	b.WriteString("\t\t}\n\t}\n")
}

// strippedBeforeGate are the headers Caddy removes from a client's request
// before the gate, or before it hands one to the backend directly: the one
// list of every route (writeStrip). The upstream of a container site is
// authz's answer and nobody else's: a client sending the header itself
// would choose where Caddy proxies — any host the instance can reach. So
// is the folder: it is the root of every content route, so a client's copy
// would open any site's folder, a protected or a locked one's included. So
// are the prefix and the mount, and a client's X-Forwarded-Prefix, which an
// app behind a path trusts as its base. So is X-Sitebin-View, which only the
// /v/<id>/ path view sets (from its own path): authz takes it as the site to
// check, whatever the host — a client sending it would have another, open
// site checked in place of the one it asks for. So is the not-found page,
// which names a file the 404 handler serves, the type, which names a file's
// Content-Type, and the canonical address, which goes into a Link header. On
// a route that never passes authz the backend reads the mount itself
// (httpapi/redirects.go), so a client's copy goes there too.
var strippedBeforeGate = []string{upstreamHeader, cacheHeader, siteHeader, stripHeader, mountHeader, notFoundHeader, typeHeader, canonicalHeader, "X-Forwarded-Prefix", "X-Sitebin-View"}

// StrippedBeforeGate returns the headers every route removes from a client's
// request first, in the Caddyfile's order. A cluster follower's forward
// removes each of them too, before a visitor's request reaches the writer
// (ee/cluster/forward, whose test reads this).
func StrippedBeforeGate() []string { return slices.Clone(strippedBeforeGate) }

// writeStrip emits the removal of a client's copies of strippedBeforeGate.
// Every route that asks the gate or proxies a visitor's request to the
// backend starts with it (TestEveryRouteStripsTheSameHeaders).
func writeStrip(b *strings.Builder, ind string) {
	for _, h := range strippedBeforeGate {
		fmt.Fprintf(b, "%srequest_header -%s\n", ind, h)
	}
}

// writeBackendProxy hands a visitor's request to the backend's public
// listener, without passing the gate: Sitebin's own pages and routes.
func writeBackendProxy(b *strings.Builder, ind string) {
	writeStrip(b, ind)
	fmt.Fprintf(b, "%sreverse_proxy %s\n", ind, backend("8080"))
}

// writeUpstreamProxy proxies a request matched by matcher to the upstream
// authz named, inside a route, with the app headers of writeAppHeaders.
func writeUpstreamProxy(b *strings.Builder, matcher string, o routeOpts) {
	fmt.Fprintf(b, "\t\t\treverse_proxy %s {http.request.header.%s} {\n", matcher, upstreamHeader)
	writeAppHeaders(b, o)
	writeAppTransport(b)
	b.WriteString("\t\t\t}\n")
}

// writeAppTransport bounds the headers of an app's answer. Caddy parses some
// of them (the Content-Type of every answer), and what an app sends is its
// owner's choice; one that sends more answers 502.
func writeAppTransport(b *strings.Builder) {
	b.WriteString("\t\t\t\ttransport http {\n\t\t\t\t\tmax_response_header 64KB\n\t\t\t\t}\n")
}

// writeAppHeaders emits what a proxy to an app's upstream changes in a
// cluster: the peer token the writer's intake set is removed (an app must
// never see it), and behind an HTTPS node's intake the app is told the
// visitor's scheme. header_up runs after Caddy sets its own
// X-Forwarded-Proto, so it replaces it.
func writeAppHeaders(b *strings.Builder, o routeOpts) {
	if o.cluster {
		fmt.Fprintf(b, "\t\t\t\theader_up -%s\n", peerHeader)
	}
	if o.httpsApps {
		b.WriteString("\t\t\t\theader_up X-Forwarded-Proto https\n")
	}
}

// writeFileServing emits SPA-aware static serving: when the site opted into SPA
// fallback (its .sitebin-spa marker exists in the root), unknown paths fall back
// to /index.html; otherwise normal serving. Never a directory listing: a folder
// without an index is a 404 error like a missing file, which writeNotFound
// answers with a page.
//
// root is the folder served. The compose file in it, which holds a container
// project's secrets, is hidden beside the markers, and so is the File viewer's
// copy: authz refuses both, and here the path is the one that is opened.
func writeFileServing(b *strings.Builder, ind, root string) {
	hide := strings.Join([]string{spaMarkerName, trustedMarkerName, root + "/" + composeFile, root + "/_raw/" + composeFile}, " ")
	fmt.Fprintf(b, "%s@spa file /%s\n", ind, spaMarkerName)
	fmt.Fprintf(b, "%shandle @spa {\n", ind)
	fmt.Fprintf(b, "%s\ttry_files {path} /index.html\n", ind)
	fmt.Fprintf(b, "%s\tfile_server {\n%s\t\thide %s\n%s\t}\n", ind, ind, hide, ind)
	fmt.Fprintf(b, "%s}\n", ind)
	fmt.Fprintf(b, "%shandle {\n", ind)
	fmt.Fprintf(b, "%s\tfile_server {\n%s\t\thide %s\n%s\t}\n", ind, ind, hide, ind)
	fmt.Fprintf(b, "%s}\n", ind)
}

// writeNotFound emits the site block's 404 handler. The file server's 404 — a
// missing file, a folder without an index — is answered with the site's own
// page when authz named one (notFoundHeader) and it exists, served with
// status 404; otherwise with Sitebin's page from the backend. Neither is ever
// cached. A container's own 404 is a proxied answer, not an error, and never
// reaches this; neither does a 404 authz itself relays.
//
// The response headers the content route set before the error — the security
// headers by trust marker — stay on the 404, so a site's own 404.html carries
// the same policy as any of its pages (verified against Caddy v2.11.4 and
// v2.11.9). Sitebin's own page keeps the site's policies too, but it brings
// headers the route has set already, and Caddy adds an upstream's to those
// that are there: writeNotFoundHeaders makes them one again.
// Conditional and range headers are dropped before the page is served:
// file_server with a status override answered If-None-Match with an empty
// 404, and Range with part of the page.
func writeNotFound(b *strings.Builder) {
	b.WriteString("\thandle_errors 404 {\n")
	fmt.Fprintf(b, "\t\t@notfoundpage {\n\t\t\theader %s /*\n\t\t\tfile {http.request.header.%s}\n\t\t}\n", notFoundHeader, notFoundHeader)
	b.WriteString("\t\thandle @notfoundpage {\n")
	for _, h := range notFoundDropped {
		fmt.Fprintf(b, "\t\t\trequest_header -%s\n", h)
	}
	b.WriteString("\t\t\theader Cache-Control no-store\n")
	fmt.Fprintf(b, "\t\t\trewrite * {http.request.header.%s}\n", notFoundHeader)
	fmt.Fprintf(b, "\t\t\tfile_server {\n\t\t\t\tstatus 404\n\t\t\t\thide %s %s\n\t\t\t}\n", spaMarkerName, trustedMarkerName)
	b.WriteString("\t\t}\n")
	b.WriteString("\t\thandle {\n")
	writeNotFoundHeaders(b, "\t\t\t")
	fmt.Fprintf(b, "\t\t\trewrite * /_sitebin/not-found\n\t\t\treverse_proxy %s\n\t\t}\n", backend("8080"))
	b.WriteString("\t}\n")
}

// writeNotFoundHeaders sets the headers that both the content route and
// Sitebin's not-found page set, with the page's values. defer sets them when
// the answer is written, after the backend's have been added to the route's,
// so each replaces both copies. The page is Sitebin's, so its Referrer-Policy
// is the one of every page of Sitebin's, not the trusted site's
// (TestNotFoundPageSendsEachHeaderOnce compares them with the backend's).
func writeNotFoundHeaders(b *strings.Builder, ind string) {
	fmt.Fprintf(b, "%sheader {\n", ind)
	fmt.Fprintf(b, "%s\tX-Content-Type-Options nosniff\n", ind)
	fmt.Fprintf(b, "%s\tReferrer-Policy no-referrer\n", ind)
	fmt.Fprintf(b, "%s\tdefer\n%s}\n", ind, ind)
}

// notFoundDropped are the conditional and range headers writeNotFound drops
// before it serves a site's own 404 page: a visitor's own, which reach the
// writer through a forward like any other.
var notFoundDropped = []string{"If-None-Match", "If-Modified-Since", "If-Match", "If-Unmodified-Since", "Range", "If-Range"}

// notFoundHeader mirrors httpapi's: authz names a file site's not-found page.
const notFoundHeader = "X-Sitebin-NotFound"

// upstreamHeader mirrors httpapi's: authz sets it for a container site.
const upstreamHeader = "X-Sitebin-Upstream"

// siteHeader, stripHeader and mountHeader mirror httpapi's: the site whose
// folder is served, the prefix stripped before it, and the mount a container
// or the backend is told (httpapi/mount.go).
const (
	siteHeader  = "X-Sitebin-Site"
	stripHeader = "X-Sitebin-Strip"
	mountHeader = "X-Sitebin-Mount"
)

// cacheHeader mirrors httpapi's: authz sets it to a file site's whole
// Cache-Control value for the response, or leaves it out.
const cacheHeader = "X-Sitebin-Cache"

// writeCacheHeader sets Cache-Control from authz's answer, on a 2xx or 304
// only: an error page, a redirect or a 404 is never cached, whatever the
// file's policy. The client's own copy of the header was removed before the
// gate, so only authz can have set it.
func writeCacheHeader(b *strings.Builder, ind string) {
	fmt.Fprintf(b, "%s@cachepolicy header %s *\n", ind, cacheHeader)
	fmt.Fprintf(b, "%sheader @cachepolicy {\n", ind)
	fmt.Fprintf(b, "%s\tCache-Control {http.request.header.%s}\n", ind, cacheHeader)
	fmt.Fprintf(b, "%s\tmatch {\n%s\t\tstatus 2xx 304\n%s\t}\n", ind, ind, ind)
	fmt.Fprintf(b, "%s}\n", ind)
}

// typeHeader mirrors httpapi's: authz names the Content-Type of a file the
// system's table has no type for (httpapi/ctype.go).
const typeHeader = "X-Sitebin-Type"

// writeTypeHeader sets Content-Type from authz's answer, on a 2xx only. The
// file server leaves the header empty for exactly the files authz names, and
// a 404 page, a redirect or the gate keeps its own type. authz never names one
// for a container site, so a proxied answer keeps the app's. The client's own
// copy of the header was removed before the gate.
func writeTypeHeader(b *strings.Builder, ind string) {
	fmt.Fprintf(b, "%s@filetype header %s *\n", ind, typeHeader)
	fmt.Fprintf(b, "%sheader @filetype {\n", ind)
	fmt.Fprintf(b, "%s\tContent-Type {http.request.header.%s}\n", ind, typeHeader)
	fmt.Fprintf(b, "%s\tmatch {\n%s\t\tstatus 2xx\n%s\t}\n", ind, ind, ind)
	fmt.Fprintf(b, "%s}\n", ind)
}

// canonicalHeader is the address authz names for a page that is a version of
// another site's: an absolute URL with an escaped path and no query. It goes
// between "<" and ">" as it is, and url.URL.String leaves a ">" in a query.
const canonicalHeader = "X-Sitebin-Canonical"

// writeCanonicalHeader names authz's canonical address in a Link header, on a
// 2xx only: a redirect or an error page is no version of anything. It
// replaces a Link header that is there, so authz never names one for a
// container site, whose Link headers are the app's. The client's own copy of
// the header was removed before the gate.
func writeCanonicalHeader(b *strings.Builder, ind string) {
	fmt.Fprintf(b, "%s@canonical header %s *\n", ind, canonicalHeader)
	fmt.Fprintf(b, "%sheader @canonical {\n", ind)
	fmt.Fprintf(b, "%s\tLink %q\n", ind, "<{http.request.header."+canonicalHeader+`}>; rel="canonical"`)
	fmt.Fprintf(b, "%s\tmatch {\n%s\t\tstatus 2xx\n%s\t}\n", ind, ind, ind)
	fmt.Fprintf(b, "%s}\n", ind)
}

// spaMarkerName mirrors store.SPAMarker (kept local to avoid an import cycle
// risk; asserted equal by a test).
const spaMarkerName = ".sitebin-spa"

// composeFile mirrors store.ComposeFile, as spaMarkerName does its marker.
const composeFile = "sitebin-container-compose.yaml"
