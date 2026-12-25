// Package mcp serves Sitebin's Model Context Protocol endpoint: the tool
// catalog an AI agent uses to publish and manage sites.
//
// It is a second transport onto the authorization the JSON API already has,
// not a second set of rules. This package knows the MCP protocol and the shape
// of the tools; everything else — the store, quotas, accounts, rate limits —
// lives behind the Ops interface, implemented by internal/httpapi. That
// boundary is why this package can be tested without a filesystem, and why the
// adapter can be tested without a fake.
package mcp

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// MaxContentBytes caps the decoded file content one tool call may carry.
//
// This is a protocol sanity limit, not a security limit — the store's quota is
// the security limit, and it still applies. Moving more than this through a
// JSON-RPC body and a model's tool-call serializer is a mistake rather than a
// use case, and the error says which protocol to use instead.
const MaxContentBytes = 8 << 20

// Auth is a session's resolved identity, produced once from the HTTP request
// that opens the MCP session.
//
// It has three states, mirroring the JSON API exactly:
//
//	AccountID != ""                      an account API token was presented
//	AccountID == "", AccountsEnabled     an anonymous caller on a gated instance
//	AccountID == "", !AccountsEnabled    the community build: fully open
type Auth struct {
	// AccountID is the account an Authorization: Bearer token resolved to, or
	// empty when no usable token was presented.
	AccountID string
	// AccountsEnabled reports whether the instance gates on accounts at all.
	// False in the community build, where there is no provider.
	AccountsEnabled bool
	// Scopes are the OAuth scopes the caller was granted.
	//
	// EMPTY MEANS UNRESTRICTED. An account API token grants everything its
	// account can do and carries no scopes, which is what that credential has
	// always meant; the community build has no scopes either. Only an OAuth
	// access token narrows what may be called, so the check is a pure addition
	// rather than a change to anything that worked before.
	Scopes []string
	// OAuth marks a session authenticated by an OAuth access token. Its
	// Scopes then restrict it even when empty — see Allows — so a token whose
	// issuer granted nothing can do nothing.
	OAuth bool
	// ClientIP identifies the caller for rate limiting. It is opaque to this
	// package, which only carries it: the adapter owns the limiters, because
	// an agent must not be able to guess an edit password faster than curl.
	ClientIP string
	// Request is the HTTP request this identity was resolved from. It is
	// carried because the extension seam resolves an account's tier from an
	// *http.Request, so creating a site needs the original request rather than
	// a summary of it. Tool handlers must not read it for authorization —
	// Authenticate has already answered that question, and answering it twice
	// is how the two answers drift apart.
	Request *http.Request
}

// The scopes this server offers. They follow the stack-wide convention
// <appId>:<resource>:<action>, and they are what an MCP client reads from the
// protected-resource metadata and asks its authorization server for.
//
// The split is worth having on its own merits: "this agent may look at my
// sites but may not publish" is a real thing to want when the agent is
// publishing to the open web under your account.
const (
	ScopeRead  = "sitebin:sites:read"
	ScopeWrite = "sitebin:sites:write"
)

// AllScopes is the catalog, for the protected-resource metadata document.
var AllScopes = []string{ScopeRead, ScopeWrite}

// authorize reports whether the session may call a tool needing scope.
//
// The error names both what was needed and what was granted, because an agent
// that only learns "denied" will retry the same call, while one that learns it
// holds read but needs write can say so to its user. Only Sitebin's own
// scopes are named: the rest of a token's scope claim is noise to the agent,
// and the extension's placeholder for "no scope at all" is not text for
// anyone.
func authorize(a Auth, scope string) error {
	if Allows(a.Scopes, a.OAuth, scope) {
		return nil
	}
	held := HeldScopes(a.Scopes)
	if len(held) == 0 {
		return fmt.Errorf("this connection was not granted %s (it holds no Sitebin scopes) — reconnect and approve that permission", scope)
	}
	return fmt.Errorf("this connection was not granted %s (it holds: %s) — reconnect and approve that permission",
		scope, strings.Join(held, " "))
}

// SiteRef addresses one site. EditPassword may be empty when the session's
// token already owns the site — that is the whole point of a token, and the
// adapter decides, not this package.
type SiteRef struct {
	EditID       string
	EditPassword string
}

// File is one file moving in or out of a site. Exactly one of Text or Base64
// is set; see DecodeFiles for why that is checked here rather than in the
// adapter.
type File struct {
	Path   string `json:"path" jsonschema:"relative path inside the site, e.g. index.html or assets/app.js"`
	Text   string `json:"text,omitempty" jsonschema:"UTF-8 contents; use this for HTML, CSS, JS, JSON, SVG and Markdown"`
	Base64 string `json:"base64,omitempty" jsonschema:"base64-encoded contents; use this only for binary files such as PNG or JPEG"`
}

// DecodedFile is a File with its content resolved to bytes.
type DecodedFile struct {
	Path string
	Data []byte
}

// Settings is the subset of a site's configuration a tool may change. Every
// field is optional; a nil pointer means "leave it alone", which is the same
// distinction the JSON API's updateSet draws with the same technique.
type Settings struct {
	Name         *string      `json:"name,omitempty" jsonschema:"a private label for the site, up to 60 characters, shown to its owner in the account's site list and on the edit page, never to visitors; an empty string removes it"`
	Tags         *[]string    `json:"tags,omitempty" jsonschema:"your own private tags for the site (the owner's tags for an owner, your private tags for an admin of a shared site): up to 10, each 1 to 30 characters without commas; case-insensitive, so Demo and demo are one tag; the list replaces the current tags, an empty list removes them all"`
	Mode         *string      `json:"mode,omitempty" jsonschema:"webserver (serve the files as a site), viewer (show the files in the browser: a file list by folder, or the entry_file first), or container (Enterprise: run the services sitebin-container-compose.yaml declares; every change to that file restarts them; the file is never served in any mode, so the services' secrets belong in its environment:; leaving container mode serves the site's other folders, the app's data included)"`
	EntryFile    *string      `json:"entry_file,omitempty" jsonschema:"in viewer mode, the file the File viewer opens first; an empty string opens its file list"`
	ViewPassword *string      `json:"view_password,omitempty" jsonschema:"password visitors must enter; an empty string removes the protection"`
	WebDAV       *bool        `json:"webdav_enabled,omitempty" jsonschema:"expose the site over WebDAV"`
	FTP          *bool        `json:"ftp_enabled,omitempty" jsonschema:"expose the site over FTP"`
	SPA          *bool        `json:"spa_fallback,omitempty" jsonschema:"webserver mode: serve index.html for unknown paths, for single-page apps"`
	Cache        *string      `json:"cache,omitempty" jsonschema:"browser caching: auto (the default — pages and data revalidate, content-hashed build files like index-BqCz7v8e.js are cached for a year), revalidate (every file is re-checked on every visit), hour, day, week or year (every file but pages and data is cached that long — only for files that never change under their name), or off (no Cache-Control header)"`
	CacheRules   *[]CacheRule `json:"cache_rules,omitempty" jsonschema:"per-path exceptions to cache, up to 20, the first that matches decides; the list replaces the current rules, an empty list removes them all. Rules decide only for files that are not pages or data (HTML, JSON, XML, TXT, YAML and names without an extension always revalidate), so stable/* immutable leaves stable/latest.json fresh"`
	NotFoundPage *string      `json:"not_found_page,omitempty" jsonschema:"the page shown, with status 404, for an address that does not exist on a web server site: the path of an .html file inside the site; an empty string returns to the default (404.html when the site has one, otherwise Sitebin's own page)"`
	ExpiresAt    *string      `json:"expires_at,omitempty" jsonschema:"RFC3339 timestamp when the site stops serving; the empty string clears it, where the plan allows"`
}

// CacheRule is one of a site's per-path exceptions to its cache policy.
type CacheRule struct {
	Pattern string `json:"pattern" jsonschema:"a glob over the path inside the site, without a leading slash: stable/*.exe; * never crosses a folder; a pattern without / matches the file name in any folder: *.dmg"`
	Cache   string `json:"cache" jsonschema:"auto, revalidate, hour, day, week, year, immutable (a year, marked immutable: for files that never change under their name, such as versioned installers) or off (no Cache-Control header)"`
}

// SiteResult is what every site-shaped tool returns. It is deliberately the
// same struct for create, get, update and the file tools: an agent that has
// learned to read one has learned to read all of them.
type SiteResult struct {
	ID            string   `json:"id" jsonschema:"the site's view id"`
	EditID        string   `json:"edit_id" jsonschema:"the id that addresses this site in later tool calls"`
	EditPassword  string   `json:"edit_password,omitempty" jsonschema:"returned once, at creation only, and never again — store it or you cannot manage this site without an account token"`
	ViewURL       string   `json:"view_url" jsonschema:"the public URL of the site"`
	EditURL       string   `json:"edit_url" jsonschema:"the human edit page for this site"`
	Name          string   `json:"name,omitempty" jsonschema:"the site's private label, if it has one"`
	Tags          []string `json:"tags,omitempty" jsonschema:"the site's private tags, if it has any"`
	Mode          string   `json:"mode"`
	EntryFile     string   `json:"entry_file,omitempty"`
	SPAFallback   bool     `json:"spa_fallback"`
	ViewProtected bool     `json:"view_password_protected"`
	WebDAVEnabled bool     `json:"webdav_enabled" jsonschema:"whether the site's WebDAV drive opens with its edit password; an open_upload token reaches /dav/ whatever this says"`
	FTPEnabled    bool     `json:"ftp_enabled"`
	CustomDomains []string `json:"custom_domains,omitempty" jsonschema:"custom domains that are verified and serving"`
	// PendingDomains are custom domains claimed but not yet proven. Each
	// carries the DNS record that proves it; add_domain again once it is in
	// place, or wait for the instance to check on its own.
	PendingDomains []PendingDomain `json:"pending_domains,omitempty" jsonschema:"custom domains claimed but not yet verified, with the DNS record to create"`
	ExpiresAt      *time.Time      `json:"expires_at,omitempty"`
	ExpiryCapDays  int             `json:"expiry_cap_days,omitempty" jsonschema:"the maximum lifetime this site's plan allows, in days; 0 means unlimited"`
	Files          []FileInfo      `json:"files"`
	Bytes          int64           `json:"bytes"`
	FileCount      int             `json:"file_count"`
	MaxBytes       int64           `json:"max_bytes,omitempty"`
	MaxFiles       int             `json:"max_files,omitempty"`
	Warnings       []string        `json:"warnings,omitempty"`
	// Locked is present only on a site the operator has locked. omitempty on
	// purpose: every other site's result is exactly what it was before locks
	// existed, so a client that cached this schema earlier never sees it.
	Locked *SiteLock `json:"locked,omitempty" jsonschema:"present only when the operator has locked the site, or when it was deleted and not everything could be removed yet: it is not served to anyone, its files cannot be read, and it cannot be changed"`
	// Closed is present only on a site that is shown to nobody because its
	// own folder was closed, for the same reason.
	Closed bool `json:"closed,omitempty" jsonschema:"present only when visitors see nothing of the site because its own folder was closed; its owner can open it to them again on the edit page"`
	// DomainRedirects and ViewAddress are present only on a site that uses
	// them, for the same reason Locked is omitempty: a result for any other
	// site is exactly what it was before they existed.
	// Cache is present only when the policy is not auto, for the same reason.
	Cache string `json:"cache,omitempty" jsonschema:"the browser-cache policy, when it is not auto"`
	// CacheRules is present only when the site has rules, for the same reason.
	CacheRules []CacheRule `json:"cache_rules,omitempty" jsonschema:"the site's per-path cache rules, when it has any"`
	// NotFoundPage is present only when the owner named one, for the same
	// reason.
	NotFoundPage    string           `json:"not_found_page,omitempty" jsonschema:"the site's own not-found page, when one is set"`
	DomainRedirects []DomainRedirect `json:"domain_redirects,omitempty" jsonschema:"custom domains that redirect to another of this site's custom domains instead of serving it"`
	ViewAddress     *ViewAddress     `json:"view_address,omitempty" jsonschema:"present only when the generated address (view_url) does not serve the site: off, or a redirect to one of its custom domains"`
	// Addresses and DomainTargets are present only on a container site, for
	// the same reason.
	Addresses     []Address      `json:"addresses,omitempty" jsonschema:"container sites only: the generated address of each HTTP port the compose file declares under http:"`
	DomainTargets []DomainTarget `json:"domain_targets,omitempty" jsonschema:"container sites only: the HTTP port each custom domain serves"`
	Own           Own            `json:"-"`
}

// Own says which part of a write tool's result the call itself brought about,
// where its arguments cannot tell. It is never sent: a connection that may
// not read is shown this part and not the rest (writeonly.go).
type Own struct {
	// Warnings are the ones of the result's warnings that are about the call
	// — a domain not verified yet, a mail not sent — rather than about what
	// the site holds.
	Warnings []string
	// Domain is the custom domain the call acted on, as the site holds it.
	Domain string
	// Form is the key of the form the call added.
	Form string
}

// Address is a container site's generated address for one HTTP port.
type Address struct {
	Endpoint string `json:"endpoint" jsonschema:"the port, as service:port"`
	URL      string `json:"url" jsonschema:"its generated address"`
	Mode     string `json:"mode,omitempty" jsonschema:"present when it does not serve the port: off, or redirect"`
	To       string `json:"to,omitempty" jsonschema:"with redirect: the custom domain of this site it redirects to"`
	Code     int    `json:"code,omitempty" jsonschema:"with redirect: 301, 302, 307 or 308"`
}

// DomainTarget is the HTTP port a container site's custom domain serves.
type DomainTarget struct {
	Domain   string `json:"domain"`
	Endpoint string `json:"endpoint" jsonschema:"the port it serves, as service:port"`
	Declared bool   `json:"declared" jsonschema:"false when the compose file no longer declares that port: the domain then serves nothing until it is pointed at another"`
}

// DomainRedirect is a custom domain that redirects to another of the site's
// custom domains, keeping the path and query.
type DomainRedirect struct {
	Domain string `json:"domain"`
	To     string `json:"to" jsonschema:"the custom domain of this site it redirects to"`
	Code   int    `json:"code" jsonschema:"301, 302, 307 or 308"`
}

// ViewAddress is what the generated address does instead of serving the site.
type ViewAddress struct {
	Mode string `json:"mode" jsonschema:"off (not served) or redirect"`
	To   string `json:"to,omitempty" jsonschema:"with redirect: the custom domain of this site it redirects to"`
	Code int    `json:"code,omitempty" jsonschema:"with redirect: 301, 302, 307 or 308"`
}

// SiteLock is the operator's lock on a site, as its owner sees it.
type SiteLock struct {
	At     time.Time `json:"at" jsonschema:"when the site was locked"`
	Reason string    `json:"reason,omitempty" jsonschema:"why, when the operator said"`
}

// PendingDomain is a claimed custom domain and the proof it is waiting for:
// EITHER a TXT record at TXTName with value TXTValue, OR a CNAME at the domain
// pointing at CNAMETarget (absent on instances without view hosts).
type PendingDomain struct {
	Domain      string `json:"domain"`
	TXTName     string `json:"txt_name" jsonschema:"owner name of the TXT record that proves control"`
	TXTValue    string `json:"txt_value" jsonschema:"the value that TXT record must carry"`
	CNAMETarget string `json:"cname_target,omitempty" jsonschema:"alternatively, the host a CNAME at the domain must point to"`
}

// FileInfo is one entry in a site's file listing.
type FileInfo struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
}

// SiteSummary is one row of list_sites. It carries EditID because that is the
// handle every other tool takes: an agent should be able to go from "my sites"
// to "change this one" without ever handling a password.
type SiteSummary struct {
	ID        string     `json:"id"`
	EditID    string     `json:"edit_id"`
	ViewURL   string     `json:"view_url"`
	Name      string     `json:"name,omitempty" jsonschema:"the site's private label, if it has one"`
	Tags      []string   `json:"tags,omitempty" jsonschema:"the site's private tags, if it has any"`
	Mode      string     `json:"mode"`
	Bytes     int64      `json:"bytes"`
	FileCount int        `json:"file_count"`
	Domains   []string   `json:"custom_domains,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	Origin    string     `json:"origin,omitempty" jsonschema:"which surface created the site: mcp, or empty for the web UI and the JSON API"`
	Locked    *SiteLock  `json:"locked,omitempty" jsonschema:"present only when the operator has locked the site, or when it was deleted and not everything could be removed yet: it is not served, and no tool but get_site can open it"`
	Closed    bool       `json:"closed,omitempty" jsonschema:"present only when visitors see nothing of the site because its own folder was closed; its owner can open it to them again on the edit page"`
	// Role is "admin" on a site another account shared with the caller, and
	// absent on the caller's own: every row a client saw before sharing
	// existed reads exactly as it did.
	Role string `json:"role,omitempty" jsonschema:"admin when another account shared this site with you: you manage it, but only its owner can delete it or change its expiry; absent on your own sites"`
}

// CreateInput is what create_site hands to Ops. Its files are already decoded
// and validated: a malformed base64 argument must be refused before a site is
// created, not after, so there is nothing to roll back.
type CreateInput struct {
	Files    []DecodedFile
	Settings Settings
	Domains  []string
}

// FormInput is a form's settings as add_form and update_form take them. In
// update_form a field left out is left alone.
type FormInput struct {
	Name      *string `json:"name,omitempty" jsonschema:"the form's name, 1-60 characters; recipients see it as the sender of every message"`
	Recipient *string `json:"recipient,omitempty" jsonschema:"the one email address that receives the submissions; it must confirm by email before the form works, unless the connected account owns the site and already holds it"`
	Captcha   *bool   `json:"captcha,omitempty" jsonschema:"require an ALTCHA proof-of-work captcha; the snippet then includes the widget"`
	Files     *bool   `json:"files,omitempty" jsonschema:"accept file attachments; the snippet then posts multipart/form-data"`
	Redirect  *string `json:"redirect,omitempty" jsonschema:"a path on this site to send visitors to after a successful submission, e.g. /thanks.html; empty for the default page"`
	// WebhookURL sets the webhook; "" removes it.
	WebhookURL *string `json:"webhook_url,omitempty" jsonschema:"an https URL on port 443 or 8443 that also gets every submission, as a signed JSON POST; empty removes it. A new URL starts pending: it receives a verification code, which the user enters with manage_form_webhook"`
}

// FormResult is one form.
type FormResult struct {
	Key         string     `json:"key" jsonschema:"the form's key, part of its action URL"`
	Name        string     `json:"name"`
	Recipient   string     `json:"recipient"`
	Captcha     bool       `json:"captcha"`
	Files       bool       `json:"files"`
	Redirect    string     `json:"redirect,omitempty"`
	Status      string     `json:"status" jsonschema:"pending (the recipient has not confirmed: submissions are refused), active, stopped (the recipient stopped the emails), or paused (beyond the site's plan)"`
	CreatedAt   time.Time  `json:"created_at"`
	ConfirmedAt *time.Time `json:"confirmed_at,omitempty"`
	StoppedAt   *time.Time `json:"stopped_at,omitempty"`
	Snippet     string     `json:"snippet" jsonschema:"the HTML to paste into a page of this site"`
	// Webhook is omitted without one: a client that cached this schema before
	// the field existed refuses a result that carries it.
	Webhook *FormWebhookResult `json:"webhook,omitempty" jsonschema:"where submissions go besides the recipient"`
}

// FormWebhookResult is a form's webhook.
type FormWebhookResult struct {
	URL            string          `json:"url"`
	Status         string          `json:"status" jsonschema:"pending (waiting for its verification code: nothing is posted), active, stopped (see stopped_by; send_code starts it again), or disabled (this instance has webhooks switched off)"`
	StoppedBy      string          `json:"stopped_by,omitempty" jsonschema:"endpoint: it answered HTTP 410"`
	CreatedAt      time.Time       `json:"created_at"`
	VerifiedAt     *time.Time      `json:"verified_at,omitempty"`
	StoppedAt      *time.Time      `json:"stopped_at,omitempty"`
	OldSecretUntil *time.Time      `json:"old_secret_until,omitempty" jsonschema:"until then requests also carry a signature with the secret before the last change"`
	Delivery       *DeliveryResult `json:"delivery,omitempty"`
	Secret         string          `json:"secret,omitempty" jsonschema:"the signing secret, shown only in the answer that made it: give it to the user now, it cannot be read again"`
}

// DeliveryResult is how a webhook's last deliveries went.
type DeliveryResult struct {
	LastSuccessAt *time.Time `json:"last_success_at,omitempty"`
	LastFailureAt *time.Time `json:"last_failure_at,omitempty"`
	LastError     string     `json:"last_error,omitempty"`
	FailedInARow  int        `json:"failed_in_a_row" jsonschema:"submissions in a row that reached the recipient by email only"`
}

// WebhookTestResult is what became of a test.
type WebhookTestResult struct {
	Delivered  bool   `json:"delivered"`
	HTTPStatus int    `json:"http_status,omitempty"`
	Error      string `json:"error,omitempty"`
}

// What manage_form_webhook can do.
const (
	WebhookSendCode  = "send_code"
	WebhookVerify    = "verify"
	WebhookNewSecret = "new_secret"
	WebhookTest      = "test"
)

// FormsResult is what every form tool returns: the site's forms after the call.
type FormsResult struct {
	Enabled  bool         `json:"enabled" jsonschema:"whether this instance sends form mail at all"`
	Limit    int          `json:"limit" jsonschema:"how many forms this site's plan allows"`
	Used     int          `json:"used"`
	Forms    []FormResult `json:"forms"`
	Warnings []string     `json:"warnings,omitempty"`
	// WebhookTest is manage_form_webhook's answer to a test.
	WebhookTest *WebhookTestResult `json:"webhook_test,omitempty"`
	Own         Own                `json:"-"`
}

// UploadResult is what open_upload returns: a short-lived credential for one
// site and where to use it. The examples are the useful part — an agent runs
// a working command more reliably than it assembles one from a schema.
type UploadResult struct {
	EditID             string    `json:"edit_id"`
	ViewURL            string    `json:"view_url" jsonschema:"the public URL of the site"`
	Token              string    `json:"token" jsonschema:"send as Authorization: Bearer <token>, or as the password of HTTP Basic auth; never put it in a URL"`
	UploadURL          string    `json:"upload_url" jsonschema:"POST multipart/form-data here: a zip part is extracted, each files part is stored at the path in its filename; add ?replace=true to make the upload the whole site; once the upload is complete, a replace removes every file and folder the upload does not contain, including a container site's data folders; one request must finish within 10 minutes — split very large uploads"`
	WebDAVURL          string    `json:"webdav_url,omitempty" jsonschema:"the site's WebDAV tree: PUT a file to its path (MKCOL a folder first), PROPFIND to list, DELETE to remove; absent when WebDAV is off on this instance; one request must finish within 10 minutes — split very large uploads"`
	IdleTimeoutSeconds int       `json:"idle_timeout_seconds" jsonschema:"the token expires this many seconds after its last request ends"`
	ExpiresAt          time.Time `json:"expires_at" jsonschema:"the token expires at this time however it is used"`
	Examples           []string  `json:"examples" jsonschema:"ready-to-run curl commands"`
}

// Ops is everything internal/mcp needs from the rest of Sitebin. It is
// implemented by internal/httpapi, which reuses the JSON API's own helpers so
// no rule is stated twice.
//
// A write returns the whole site, whoever asks, and Own beside it: what a
// connection without the read scope is shown of it is decided here, once.
//
// Error contract: a returned error is shown to the agent verbatim, as an MCP
// tool error — or, for a DetailError and a connection that may not read, as
// its Brief. Implementations must therefore return messages that are safe to
// show and that say what to do next — the agent reads nothing else at the
// moment it is stuck. Anything internal must be logged and replaced with a
// generic message by the implementation, not passed through.
type Ops interface {
	// Authenticate resolves the request's credentials. It is called once per
	// MCP session, on the request that opens it, and is the single point at
	// which every kind of credential — edit password, account token, OAuth
	// access token — is resolved.
	Authenticate(r *http.Request) Auth

	CreateSite(ctx context.Context, a Auth, in CreateInput) (*SiteResult, error)
	ListSites(ctx context.Context, a Auth) ([]SiteSummary, error)
	GetSite(ctx context.Context, a Auth, ref SiteRef) (*SiteResult, error)
	UpdateSite(ctx context.Context, a Auth, ref SiteRef, s Settings) (*SiteResult, error)
	ListFiles(ctx context.Context, a Auth, ref SiteRef) ([]FileInfo, error)
	ReadFile(ctx context.Context, a Auth, ref SiteRef, path string) (File, error)
	WriteFiles(ctx context.Context, a Auth, ref SiteRef, files []DecodedFile, replace bool) (*SiteResult, error)
	DeleteFile(ctx context.Context, a Auth, ref SiteRef, path string) (*SiteResult, error)
	DeleteSite(ctx context.Context, a Auth, ref SiteRef) error
	// AddDomain claims a custom domain; on a container site it serves target
	// ("service:port", "" = the port of the site's own address).
	AddDomain(ctx context.Context, a Auth, ref SiteRef, domain, target string) (*SiteResult, error)
	RemoveDomain(ctx context.Context, a Auth, ref SiteRef, domain string) (*SiteResult, error)
	// SetDomainRedirect makes a custom domain redirect to another of the
	// site's custom domains; an empty to makes it serve the site again.
	SetDomainRedirect(ctx context.Context, a Auth, ref SiteRef, domain, to string, code int) (*SiteResult, error)
	// SetDomainTarget points a container site's custom domain at another of
	// its HTTP ports.
	SetDomainTarget(ctx context.Context, a Auth, ref SiteRef, domain, target string) (*SiteResult, error)
	// SetViewAddress sets what a generated address does: serve, off, or
	// redirect to a custom domain. endpoint names which one on a container
	// site ("" = its own).
	SetViewAddress(ctx context.Context, a Auth, ref SiteRef, endpoint, mode, to string, code int) (*SiteResult, error)
	DownloadSite(ctx context.Context, a Auth, ref SiteRef) (zip []byte, err error)
	// OpenUpload issues a short-lived upload token for one site, authorized
	// exactly like WriteFiles.
	OpenUpload(ctx context.Context, a Auth, ref SiteRef) (*UploadResult, error)

	ListForms(ctx context.Context, a Auth, ref SiteRef) (*FormsResult, error)
	AddForm(ctx context.Context, a Auth, ref SiteRef, in FormInput) (*FormsResult, error)
	UpdateForm(ctx context.Context, a Auth, ref SiteRef, key string, in FormInput) (*FormsResult, error)
	RemoveForm(ctx context.Context, a Auth, ref SiteRef, key string) (*FormsResult, error)
	ResendFormConfirmation(ctx context.Context, a Auth, ref SiteRef, key string) (*FormsResult, error)
	// ManageFormWebhook does one of WebhookSendCode … WebhookTest; code is
	// WebhookVerify's.
	ManageFormWebhook(ctx context.Context, a Auth, ref SiteRef, key, action, code string) (*FormsResult, error)
}

// ErrTooLarge reports that a call's content exceeds MaxContentBytes.
var ErrTooLarge = errors.New("too much content for one MCP call")

// DecodeFiles validates and decodes a tool's file arguments.
//
// The checks live here, not in the adapter, because they are protocol rules
// rather than storage rules: "exactly one of text or base64" is a statement
// about how files travel over JSON-RPC, and it must produce the same message
// whichever tool carried them. Path validation is deliberately NOT here — the
// store owns what a legal path is, and duplicating that rule is how the two
// definitions drift apart.
func DecodeFiles(files []File) ([]DecodedFile, error) {
	out := make([]DecodedFile, 0, len(files))
	total := 0
	for i, f := range files {
		where := f.Path
		if where == "" {
			where = fmt.Sprintf("file %d", i+1)
		}
		if f.Path == "" {
			return nil, fmt.Errorf("%s: path is required", where)
		}
		hasText, hasB64 := f.Text != "", f.Base64 != ""
		switch {
		case hasText && hasB64:
			return nil, fmt.Errorf("%s: set either text or base64, not both", where)
		case !hasText && !hasB64:
			// An empty file is a real thing to want, but "I forgot the
			// content" is far more likely, and silently publishing an empty
			// index.html is the worse failure. Say so.
			return nil, fmt.Errorf("%s: no content — set text (for UTF-8) or base64 (for binary); use an explicit empty string in text for a genuinely empty file", where)
		}
		var data []byte
		if hasB64 {
			b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(f.Base64))
			if err != nil {
				return nil, fmt.Errorf("%s: base64 is not valid: %v", where, err)
			}
			data = b
		} else {
			data = []byte(f.Text)
		}
		total += len(data)
		if total > MaxContentBytes {
			return nil, fmt.Errorf("%w: this call carries more than %d MiB of file content. Split it across several write_files calls, or call open_upload and send the files with your own HTTP client — a zip for a whole site", ErrTooLarge, MaxContentBytes>>20)
		}
		out = append(out, DecodedFile{Path: f.Path, Data: data})
	}
	return out, nil
}
