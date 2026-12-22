package main

import (
	"time"

	"github.com/ittrail/sitebin.io/internal/config"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/httpapi"
	"github.com/ittrail/sitebin.io/internal/store"
)

// extHost adapts the running instance to the ext.Host interface handed to the
// enterprise extension at startup.
type extHost struct {
	cfg    config.Config
	secret []byte
	sites  ext.SiteService
	st     *store.Store // the store serve() opened; ext.ClusterHost acts on it
	api    *httpapi.API // the API serve() built; ext.HitsHost hands to it
}

// newExtHost is the host serve() hands the provider's Init: the API exists
// before it, so a cluster writer's provider finds the statistics side
// (ext.HitsHost) at Init, when it attaches it.
func newExtHost(cfg config.Config, secret []byte, st *store.Store, api *httpapi.API) extHost {
	return extHost{cfg: cfg, secret: secret, sites: api.SiteService(), st: st, api: api}
}

// HitsHost implements ext.HitsHost: the writer's side of followers'
// statistics, which the provider of a cluster writer attaches at Init. A
// single instance's provider never asks for it.
var _ ext.HitsHost = extHost{}

// AcceptHits applies a follower's batch as the API decides (API.AcceptHits).
func (h extHost) AcceptHits(peer string, b []byte) error { return h.api.AcceptHits(peer, b) }

// Salt is the writer's salt of date for a follower: API.WriterSalt, which
// makes one only for UTC yesterday, today and tomorrow (never Salts.For,
// which would make one for any date still in its life).
func (h extHost) Salt(date string) ([]byte, error) { return h.api.WriterSalt(date) }

// ClusterHost implements ext.ClusterHost: the store's follower mode and
// unit locks, for the provider of a cluster node.
var _ ext.ClusterHost = extHost{}

func (h extHost) SetFollower(on bool) { h.st.SetFollower(on) }

func (h extHost) ReadUnit(unit string, fn func() error) (bool, error) {
	return h.st.ReadUnit(unit, fn)
}

func (h extHost) DataDir() string        { return h.cfg.DataDir }
func (h extHost) BaseDomain() string     { return h.cfg.BaseDomain }
func (h extHost) HTTPOnly() bool         { return h.cfg.HTTPOnly }
func (h extHost) Secret() []byte         { return h.secret }
func (h extHost) PathViews() bool        { return h.cfg.PathViews() }
func (h extHost) Sites() ext.SiteService { return h.sites }

func (h extHost) LockRetention() time.Duration { return h.cfg.LockRetention }

// FormsMailConfigured implements ext.FormsMailHost.
var _ ext.FormsMailHost = extHost{}

func (h extHost) FormsMailConfigured() bool { return h.cfg.FormsSMTP != nil }

// OutboundHosts implements ext.OutboundHosts.
var _ ext.OutboundHosts = extHost{}

func (h extHost) OutboundHosts() []string {
	var out []string
	if h.cfg.ACMECA != "" {
		out = append(out, h.cfg.ACMECA)
	}
	if h.cfg.FormsSMTP != nil {
		out = append(out, h.cfg.FormsSMTP.Host)
	}
	return out
}

// SnapshotsAgent implements ext.SnapshotsHost.
var _ ext.SnapshotsHost = extHost{}

func (h extHost) SnapshotsAgent() string { return h.cfg.SnapshotsAgent }

// MailOperator implements ext.OperatorMailHost: the cluster's mail to the
// operator goes through the API's cluster alerter (API.MailOperator).
var _ ext.OperatorMailHost = extHost{}

func (h extHost) MailOperator(key, subject, body string) bool {
	return h.api.MailOperator(key, subject, body)
}

func (h extHost) BaseURL() string        { return h.cfg.SiteURL(h.cfg.BaseDomain) }
func (h extHost) MCPOAuthIssuer() string { return h.cfg.MCPOAuthIssuer }

func (h extHost) GitOAuthClientID() string { return h.cfg.GitOAuthClientID }

// MCPResource falls back to the endpoint's own URL, which is what it is. An
// operator only needs to set it when the instance is reached under a different
// name than it generates for itself.
func (h extHost) MCPResource() string {
	if h.cfg.MCPResource != "" {
		return h.cfg.MCPResource
	}
	return h.cfg.SiteURL(h.cfg.BaseDomain) + "/mcp"
}

// PublishURL is the front door when there is one, else this instance's root.
func (h extHost) PublishURL() string {
	if h.cfg.FrontDoor && h.cfg.HomeURL != "" {
		return h.cfg.HomeURL
	}
	return "/"
}

var _ ext.Host = extHost{}
