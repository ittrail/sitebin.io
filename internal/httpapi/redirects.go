package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/ittrail/sitebin.io/internal/store"
)

// Domain redirects and the generated address: authz's answer, the owner's
// routes, and the payload. The rules themselves are the store's
// (store/redirects.go); everything here only asks them.

// addressRule is what the address a content request came in on does: the
// generated address's rule (its subdomain or its /v/<id>/ path view; on a
// container site, the rule of the port's address that label is), or a custom
// domain's redirect. Mode ViewServe: serve the site.
//
// host is the address: a host, or a custom domain's host with the path it
// matched.
func (a *API) addressRule(site *store.Site, host string, pathMode bool) store.ViewAddress {
	if label, ok := a.viewLabel(host); ok && !pathMode && site.Meta.Mode == store.ModeContainer {
		return site.Meta.LabelRule(label)
	}
	if pathMode || a.isViewHost(host) {
		return site.Meta.ViewRule()
	}
	if r, ok := site.Meta.DomainRedirect(strings.ToLower(hostWithoutPort(host))); ok {
		return store.ViewAddress{Mode: store.ViewRedirect, To: r.To, Code: r.Code}
	}
	return store.ViewAddress{Mode: store.ViewServe}
}

// isViewHost reports whether host is a site's generated address — a label of
// the view domain, which is how siteByHost resolves it.
func (a *API) isViewHost(host string) bool {
	_, ok := a.viewLabel(host)
	return ok
}

// viewLabel is host's label under the view domain, when it is a generated
// address.
func (a *API) viewLabel(host string) (string, bool) {
	label, ok := strings.CutSuffix(strings.ToLower(hostWithoutPort(host)), "."+a.cfg.ViewDomain)
	return label, ok && label != "" && !strings.Contains(label, ".")
}

// endpointOf is the HTTP port of a container site that host serves: a
// generated address's own port, or a custom domain's target while the
// compose file declares it. "" serves nothing.
func (a *API) endpointOf(site *store.Site, host string) string {
	if label, ok := a.viewLabel(host); ok {
		if ad, ok := site.Meta.AddressByLabel(label); ok {
			return ad.Endpoint
		}
		return ""
	}
	return site.Meta.DomainEndpoint(strings.ToLower(hostWithoutPort(host)))
}

// redirectAddress answers a redirecting address: the rule's code, and the
// target with the request's own path and query. A permanent redirect is
// cached for an hour, not for ever, so an owner who changes it is not
// overruled by every visitor's cache; a temporary one is not cached.
func (a *API) redirectAddress(w http.ResponseWriter, r *http.Request, site *store.Site, rule store.ViewAddress, pathMode bool, mount string) {
	uri := r.Header.Get("X-Forwarded-Uri")
	if pathMode {
		uri = strings.TrimPrefix(uri, "/v/"+site.ViewID)
	}
	// A custom domain with a path sends what is below it.
	if mount != "" {
		uri = strings.TrimPrefix(uri, mount)
	}
	// The target is fixed; the path only follows it. Anything that is not a
	// plain origin-form path — "@evil", "//evil", an absolute URL, a line
	// break — would let the client move the redirect elsewhere, and becomes
	// the target's root.
	if !strings.HasPrefix(uri, "/") || strings.HasPrefix(uri, "//") || strings.ContainsAny(uri, "\\\r\n") {
		if strings.HasPrefix(uri, "?") {
			uri = "/" + uri
		} else {
			uri = "/"
		}
	}
	if rule.Code == http.StatusMovedPermanently || rule.Code == http.StatusPermanentRedirect {
		w.Header().Set("Cache-Control", "public, max-age=3600")
	} else {
		w.Header().Set("Cache-Control", "no-store")
	}
	w.Header().Set("Location", a.cfg.SiteURL(rule.To)+uri)
	w.WriteHeader(rule.Code)
}

// servingSiteByAddress is the site of the backend's own routes on a site's
// origin (forms, the unlock form): the host's, or — under a custom domain
// with a path, where Caddy passes authz's mount — the site attached at
// exactly host + mount. An address that does not serve the site — a
// redirecting domain, a generated address that is off or redirects —
// answers nothing of it, the same as an address that belongs to no site.
//
// The mount is a header, but one a client gains nothing by forging: it can
// only name an address attached on the very host it asks, which is what
// requesting that path does anyway (Caddy also removes a client's copy).
func (a *API) servingSiteByAddress(r *http.Request) (*store.Site, string, error) {
	site, addr, mount, err := a.siteByAddress(r)
	if err != nil {
		return nil, "", err
	}
	if a.addressRule(site, addr, false).Mode != store.ViewServe {
		return nil, "", store.ErrNotFound
	}
	return site, mount, nil
}

// siteByAddress is servingSiteByAddress before the address's rule: the site
// attached at the request's address, whatever that address does, with the
// address and its mount.
func (a *API) siteByAddress(r *http.Request) (site *store.Site, addr, mount string, err error) {
	host := strings.ToLower(hostWithoutPort(r.Host))
	mount = r.Header.Get(mountHeader)
	addr = host
	if mount == "" {
		site, err = a.siteByHost(host)
	} else {
		if a.isViewHost(host) || !strings.HasPrefix(mount, "/") {
			return nil, "", "", store.ErrNotFound
		}
		addr = host + mount
		if site, err = a.st.ByDomain(addr); err == nil && store.PathOf(addr) != mount {
			err = store.ErrNotFound // not in the one form an address is stored in
		}
	}
	if err != nil {
		return nil, "", "", err
	}
	return site, addr, mount, nil
}

// servesPathView reports whether the site's generated address serves it, for
// the routes a path view addresses by id rather than by host.
func servesPathView(site *store.Site) bool {
	return site.Meta.ViewRule().Mode == store.ViewServe
}

// changeDomainRedirect is the one path an owner's request takes to set or
// clear a custom domain's redirect, from the API and MCP alike. An empty to
// makes the domain serve the site again.
func (a *API) changeDomainRedirect(site *store.Site, domain, to string, code int) error {
	return addressError(a.st.SetDomainRedirect(site, domain, to, code))
}

// changeViewAddress is the one path an owner's request takes to set what a
// generated address does, from the API and MCP alike: a file site's one, or —
// on a container site — the address of endpoint ("" = the site's own).
func (a *API) changeViewAddress(site *store.Site, endpoint, mode, to string, code int) error {
	if site.Meta.Mode == store.ModeContainer {
		return addressError(a.st.SetAddressRule(site, strings.TrimSpace(endpoint), mode, to, code))
	}
	if strings.TrimSpace(endpoint) != "" {
		return &apiError{400, "endpoint names a port of a container site; this site has one generated address"}
	}
	return addressError(a.st.SetViewAddress(site, mode, to, code))
}

// changeDomainTarget is the one path an owner's request takes to point a
// container site's custom domain at another of its HTTP ports.
func (a *API) changeDomainTarget(site *store.Site, domain, endpoint string) error {
	return addressError(a.st.SetDomainTarget(site, domain, strings.TrimSpace(endpoint)))
}

// addressError turns the store's refusals into answers that say why.
func addressError(err error) error {
	answer := func(code int, sentinel error) error {
		ae := &apiError{code, strings.TrimPrefix(err.Error(), sentinel.Error()+": ")}
		if brief, ok := store.Brief(err); ok {
			return &briefedError{ae, brief}
		}
		return ae
	}
	switch {
	case err == nil:
		return nil
	case errors.Is(err, store.ErrBadRedirect):
		return answer(400, store.ErrBadRedirect)
	case errors.Is(err, store.ErrBadTarget):
		return answer(400, store.ErrBadTarget)
	case errors.Is(err, store.ErrNotFound) && err != store.ErrNotFound:
		return answer(404, store.ErrNotFound)
	}
	return err
}

// briefedError is an apiError that also has the store's brief form
// (store.Brief). Only mcpError reads it: every caller of the JSON API may see
// the site it is refused on.
type briefedError struct {
	*apiError
	brief string
}

func (e *briefedError) Unwrap() error { return e.apiError }

// addressDetail is the provenance detail of an address change.
func addressDetail(from, mode, to string, code int) string {
	switch {
	case mode == store.ViewOff:
		return from + " off"
	case to == "":
		return from + " serves"
	default:
		return fmt.Sprintf("%s → %s %d", from, strings.ToLower(strings.TrimSpace(to)), code)
	}
}

type redirectBody struct {
	Mode     string `json:"mode"`
	To       string `json:"to"`
	Code     int    `json:"code"`
	Endpoint string `json:"endpoint"`
}

func decodeRedirectBody(w http.ResponseWriter, r *http.Request) (redirectBody, bool) {
	var body redirectBody
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		return body, false
	}
	return body, true
}

// putDomainRedirect is PUT /api/sites/{editID}/domains/{domain}/redirect,
// {"to": "example.com", "code": 301}.
func (a *API) putDomainRedirect(w http.ResponseWriter, r *http.Request, site *store.Site) {
	body, ok := decodeRedirectBody(w, r)
	if !ok || strings.TrimSpace(body.To) == "" {
		writeError(w, 400, `body must be {"to": "example.com", "code": 301}; DELETE the redirect to serve the site again`)
		return
	}
	domain := r.PathValue("domain")
	if err := a.changeDomainRedirect(site, domain, body.To, body.Code); err != nil {
		respondErr(w, err)
		return
	}
	code := body.Code
	if code == 0 {
		code = store.DefaultRedirectCode
	}
	noteOf(r).detail = addressDetail(strings.ToLower(domain), "", body.To, code)
	writeJSON(w, 200, a.payloadFor(r, site))
}

// deleteDomainRedirect is DELETE /api/sites/{editID}/domains/{domain}/redirect:
// the domain serves the site again.
func (a *API) deleteDomainRedirect(w http.ResponseWriter, r *http.Request, site *store.Site) {
	domain := r.PathValue("domain")
	if err := a.changeDomainRedirect(site, domain, "", 0); err != nil {
		respondErr(w, err)
		return
	}
	noteOf(r).detail = addressDetail(domain, "", "", 0)
	writeJSON(w, 200, a.payloadFor(r, site))
}

// putViewAddress is PUT /api/sites/{editID}/view-address,
// {"mode": "serve" | "off" | "redirect", "to": "example.com", "code": 301},
// with "endpoint": "app:3000" naming which generated address of a container
// site (default: its own).
func (a *API) putViewAddress(w http.ResponseWriter, r *http.Request, site *store.Site) {
	body, ok := decodeRedirectBody(w, r)
	if !ok || body.Mode == "" {
		writeError(w, 400, `body must be {"mode": "serve"}, {"mode": "off"} or {"mode": "redirect", "to": "example.com", "code": 301}`)
		return
	}
	if err := a.changeViewAddress(site, body.Endpoint, body.Mode, body.To, body.Code); err != nil {
		respondErr(w, err)
		return
	}
	from, stored := viewAddressStored(site.Meta, body.Endpoint)
	noteOf(r).detail = addressDetail(from, body.Mode, stored.To, stored.Code)
	writeJSON(w, 200, a.payloadFor(r, site))
}

// viewAddressStored names a generated address for provenance and returns its
// stored rule: a file site's one, or a container site's for endpoint ("" =
// its own).
func viewAddressStored(m store.Meta, endpoint string) (string, store.ViewAddress) {
	if m.Mode != store.ModeContainer {
		if m.ViewAddress != nil {
			return "generated address", *m.ViewAddress
		}
		return "generated address", store.ViewAddress{}
	}
	for _, ad := range m.Addresses {
		if (endpoint == "" && ad.Label == m.ID) || ad.Endpoint == strings.TrimSpace(endpoint) {
			if ad.Rule != nil {
				return "generated address of " + ad.Endpoint, *ad.Rule
			}
			return "generated address of " + ad.Endpoint, store.ViewAddress{}
		}
	}
	return "generated address", store.ViewAddress{}
}

// putDomainTarget is PUT /api/sites/{editID}/domains/{domain}/target,
// {"endpoint": "app:3000"}: which HTTP port of a container site the domain
// serves.
func (a *API) putDomainTarget(w http.ResponseWriter, r *http.Request, site *store.Site) {
	var body struct {
		Endpoint string `json:"endpoint"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.Endpoint) == "" {
		writeError(w, 400, `body must be {"endpoint": "service:port"}, one of the HTTP ports the compose file declares`)
		return
	}
	domain := r.PathValue("domain")
	if err := a.changeDomainTarget(site, domain, body.Endpoint); err != nil {
		respondErr(w, err)
		return
	}
	noteOf(r).detail = strings.ToLower(domain) + " → " + strings.TrimSpace(body.Endpoint)
	writeJSON(w, 200, a.payloadFor(r, site))
}

// redirectsPayload is the site's stored domain redirects, each with whether it
// is in effect right now.
func redirectsPayload(m store.Meta) map[string]any {
	out := map[string]any{}
	for d, r := range m.DomainRedirects {
		_, inEffect := m.DomainRedirect(d)
		out[d] = map[string]any{"to": r.To, "code": r.Code, "in_effect": inEffect}
	}
	return out
}

// viewAddressPayload is the generated address's stored mode, and whether it
// is in effect right now. On a container site it is the site's own address.
func viewAddressPayload(m store.Meta) map[string]any {
	stored := store.ViewAddress{Mode: store.ViewServe}
	if m.Mode == store.ModeContainer {
		if ad, ok := m.AddressByLabel(m.ID); ok && ad.Rule != nil {
			stored = *ad.Rule
		}
	} else if m.ViewAddress != nil {
		stored = *m.ViewAddress
	}
	return map[string]any{"mode": stored.Mode, "to": stored.To, "code": stored.Code, "in_effect": m.ViewRule().Mode == stored.Mode}
}

// addressesPayload is a container site's generated addresses, one per HTTP
// port in the compose file's order, each with its stored rule and whether
// that is in effect. Empty for a file site.
func (a *API) addressesPayload(m store.Meta) []map[string]any {
	out := make([]map[string]any, 0, len(m.Addresses))
	for _, ad := range m.Addresses {
		stored := store.ViewAddress{Mode: store.ViewServe}
		if ad.Rule != nil {
			stored = *ad.Rule
		}
		out = append(out, map[string]any{
			"endpoint": ad.Endpoint, "url": a.cfg.ViewURL(ad.Label), "own": ad.Label == m.ID,
			"mode": stored.Mode, "to": stored.To, "code": stored.Code,
			"in_effect": m.AddressRule(ad).Mode == stored.Mode,
		})
	}
	return out
}

// domainTargetsPayload is the HTTP port each custom domain of a container
// site is pointed at, and whether the compose file still declares it.
func domainTargetsPayload(m store.Meta) map[string]any {
	out := map[string]any{}
	for d, e := range m.DomainTargets {
		out[d] = map[string]any{"endpoint": e, "declared": m.HasEndpoint(e)}
	}
	return out
}

// primaryURL is where the site is served first: its generated address while
// that serves, else the domain it redirects to, else its first custom domain
// that serves.
func (a *API) primaryURL(site *store.Site) string {
	switch rule := site.Meta.ViewRule(); rule.Mode {
	case store.ViewRedirect:
		return a.cfg.SiteURL(rule.To)
	case store.ViewOff:
		if serving := site.Meta.ServingDomains(); len(serving) > 0 {
			return a.cfg.SiteURL(serving[0])
		}
	}
	return a.cfg.ViewURL(site.ViewID)
}
