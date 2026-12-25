package store

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Meta is the per-site metadata file (meta.json), the single source of truth
// for a site's settings. Plaintext passwords are never stored here.
type Meta struct {
	ID                    string `json:"id"`
	EditID                string `json:"edit_id"`
	EditPasswordHash      string `json:"edit_password_hash"`
	Mode                  string `json:"mode"`
	ViewPasswordProtected bool   `json:"view_password_protected"`
	ViewPasswordHash      string `json:"view_password_hash,omitempty"`
	WebDAVEnabled         bool   `json:"webdav_enabled"`
	FTPEnabled            bool   `json:"ftp_enabled"`
	// CustomDomains are the VERIFIED custom domains: indexed, served, issued
	// certificates. DomainClaims holds every domain the site has asked for,
	// verified or pending, with the token its owner proves control with; a
	// pending claim is never in CustomDomains. See domainverify.go.
	CustomDomains []string      `json:"custom_domains"`
	DomainClaims  []DomainClaim `json:"domain_claims,omitempty"`
	// DomainRedirects are the custom domains that redirect to another of the
	// site's custom domains instead of serving it, keyed by the redirecting
	// domain; ViewAddress is what the generated address does instead of
	// serving it (nil: it serves). Both are the owner's stored choice — what
	// is in effect is DomainRedirect / ViewRule. See redirects.go.
	DomainRedirects map[string]Redirect `json:"domain_redirects,omitempty"`
	ViewAddress     *ViewAddress        `json:"view_address,omitempty"`
	// Addresses and DomainTargets are a container site's: one generated
	// address per HTTP port its compose file declares, each with its own
	// rule, and the port each custom domain serves. A file site has neither
	// (its one generated address's rule is ViewAddress). See addresses.go.
	Addresses     []Address         `json:"addresses,omitempty"`
	DomainTargets map[string]string `json:"domain_targets,omitempty"`
	EntryFile     string            `json:"entry_file"`
	SPAFallback   bool              `json:"spa_fallback"` // webserver mode: serve index.html for unknown paths
	// Cache is the owner's browser-cache policy (CleanCachePolicy); "" is
	// auto, the default. See cache.go.
	Cache string `json:"cache,omitempty"`
	// CacheRules are the owner's per-path exceptions to Cache, first match
	// first (CleanCacheRules, CacheRuleFor). See cache.go.
	CacheRules []CacheRule `json:"cache_rules,omitempty"`
	// NotFoundPage is the owner's page for an address that does not exist
	// (CleanNotFoundPage); "" is the convention, DefaultNotFoundPage. See
	// notfound.go.
	NotFoundPage   string `json:"not_found_page,omitempty"`
	OwnerAccountID string `json:"owner_account_id,omitempty"` // enterprise: owning account (empty = anonymous)
	// OwnerSince is when the current owner got the site, by a transfer or an
	// adoption; nil for a site its creator still owns (and for older sites —
	// their provenance log says). What the backups hold of the site from
	// before is the previous owner's, and is not offered to restore.
	OwnerSince *time.Time `json:"owner_since,omitempty"`

	// Name is the owner's optional label for the site, validated by
	// CleanSiteName. It is private: shown wherever the site is managed and
	// never where it is served. Empty on every site written before names
	// existed, which reads as unnamed.
	Name string `json:"name,omitempty"`

	// Tags are the owner's private labels, validated and ordered by
	// CleanTags. Never read where the site is served. Missing = untagged.
	Tags []string `json:"tags,omitempty"`

	// Admins are other accounts the owner shares the site with. They manage
	// it but do not own it. Missing = none. Cleared on a transfer. See
	// ownership.go.
	Admins []SiteAdmin `json:"admins,omitempty"`

	// Analytics is the site's analytics settings; nil collects nothing.
	Analytics *Analytics `json:"analytics,omitempty"`

	// Test is the site's test against another site of the same owner: the one
	// running, or the last one, kept so its result can still be read. Nil: the
	// site never ran one. See abtest.go.
	Test *Test `json:"test,omitempty"`
	// TestOf is the view id of the site whose test this site is the other
	// version of. It is only a hint: it counts when that site's running test
	// names this one, and is ignored otherwise. See abtest.go.
	TestOf string `json:"test_of,omitempty"`

	// Origin records which surface created the site. Empty — the value every
	// meta.json written before this field has — means the UI or the JSON API,
	// so no migration is needed and no existing site is mislabelled. It is
	// provenance only: nothing in Sitebin gates on it. It exists because
	// "was this made by an agent?" is unanswerable after the fact if it was
	// never written down, and the admin console needs to be able to ask.
	Origin string `json:"origin,omitempty"`

	// Per-site quota caps stamped from the owner's tier (enterprise). Zero /
	// nil means "inherit the instance global".
	QuotaBytes      int64 `json:"quota_bytes,omitempty"`
	QuotaFiles      int   `json:"quota_files,omitempty"`
	QuotaExpiryDays int   `json:"quota_expiry_days,omitempty"`
	QuotaDomains    *int  `json:"quota_domains,omitempty"`   // nil = inherit global; value (incl. 0) = explicit cap
	QuotaWebDAV     *bool `json:"quota_webdav,omitempty"`    // nil = inherit global
	QuotaGit        *bool `json:"quota_git,omitempty"`       // nil or false = no git repository
	QuotaAnalytics  *bool `json:"quota_analytics,omitempty"` // nil or false = no site analytics
	QuotaForms      *int  `json:"quota_forms,omitempty"`     // nil = instance default; value (incl. 0) = explicit cap
	QuotaABTests    *bool `json:"quota_ab_tests,omitempty"`  // nil = off with accounts, on without; value = the plan's answer
	// QuotaAccountBytes is the owner's ACCOUNT cap: what all sites the owner
	// owns may hold together. 0 = none (anonymous sites, community builds,
	// plans without max_account_bytes). See ByteCap and accountusage.go.
	QuotaAccountBytes int64      `json:"quota_account_bytes,omitempty"`
	ExpiresAt         *time.Time `json:"expires_at"`
	// ExpiryFromTier records whether ExpiresAt was imposed by the owner's tier
	// (the creation default, sliding renewal, or a downgrade grace) rather than
	// chosen by a caller. A tier change may lift an imposed expiry; it must
	// never silently discard one the owner asked for.
	ExpiryFromTier bool `json:"expiry_from_tier,omitempty"`
	// Container is the desired and observed state of a container-mode site.
	// Nil on every site that has never been in container mode.
	Container *ContainerMeta `json:"container,omitempty"`
	// Forms are the site's email forms, in creation order: the order decides
	// which forms a smaller plan pauses. See forms.go.
	Forms []Form `json:"forms,omitempty"`
	// Locked is the operator's evidence hold: a locked site is served to
	// nobody, changed by nobody but the operator, and outlives its expiry.
	// Nil on every site written before locks existed, which reads as
	// unlocked. See lock.go.
	Locked *SiteLock `json:"locked,omitempty"`
	// Abuse is what the abuse guard found in the site's content and which
	// contents the operator has since reviewed. Nil on every site that never
	// had a hit. Never shown to the owner. See guard.go.
	Abuse *AbuseState `json:"abuse,omitempty"`
	// VisitorWarning is since when a visitor of this site is shown a warning
	// page first, because a page of it asks for a password. Only an untrusted
	// file site shows it (httpapi's authz asks for both). Nil: no warning.
	// See guard.go.
	VisitorWarning *time.Time `json:"visitor_warning,omitempty"`
	// Closed is since when a file site is shown to nobody because its own
	// content folder was closed and Sitebin opened it for itself
	// (ReopenContent): it cannot be told whether the owner meant to close the
	// site, so only the owner opens it to visitors. Nil: not closed.
	Closed    *time.Time `json:"closed,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
}

// SiteAdmin is one account the site is shared with; Until, when set, is when
// the share ends.
type SiteAdmin struct {
	Account string     `json:"account"`
	Until   *time.Time `json:"until,omitempty"`
}

// OriginMCP marks a site created through the MCP server. See Meta.Origin.
const OriginMCP = "mcp"

// Expired reports whether the site is past its expiry at time now.
func (m Meta) Expired(now time.Time) bool {
	return m.ExpiresAt != nil && now.After(*m.ExpiresAt)
}

func metaPath(siteDir string) string { return filepath.Join(siteDir, "meta.json") }

func readMeta(siteDir string) (Meta, error) {
	b, err := os.ReadFile(metaPath(siteDir))
	if err != nil {
		return Meta{}, err
	}
	m, err := DecodeMeta(b)
	if err != nil {
		return Meta{}, fmt.Errorf("parse %s: %w", metaPath(siteDir), err)
	}
	return m, nil
}

// writeMeta writes meta.json atomically (tmp file + rename).
func writeMeta(siteDir string, m Meta) error {
	b, err := EncodeMeta(m)
	if err != nil {
		return err
	}
	tmp := metaPath(siteDir) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return fmt.Errorf("write meta: %w", err)
	}
	if err := os.Rename(tmp, metaPath(siteDir)); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("commit meta: %w", err)
	}
	return nil
}
