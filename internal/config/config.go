// Package config loads Sitebin configuration from environment variables.
package config

import (
	"fmt"
	"net"
	"net/mail"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // LoadLocation works without system zoneinfo
	"unicode"
)

// Config holds all runtime configuration. The full reference is
// https://sitebin.io/docs/configuration/.
type Config struct {
	BaseDomain string // main domain: UI, API, dashboard, WebDAV
	// ViewDomain is the domain user sites are served from, as
	// <id>.ViewDomain. It defaults to BaseDomain, which keeps single-domain
	// installs unchanged. Pointing it at a SEPARATE registrable domain (and
	// listing that domain in the Public Suffix List) is what stops uploaded
	// content from sharing a browser "site" with the dashboard: no cookie can
	// be written upward onto the app, SameSite stops treating navigations from
	// a user site as same-site, and a phishing takedown against one site does
	// not put the app's own domain at risk.
	ViewDomain string
	PublicPort int // non-standard public port for URL construction (0 = default)
	DataDir    string

	ViewAccess string // how view URLs are served: subdomain (default) | path | both

	DNSProvider string // caddy dns module for the wildcard cert (cloudflare|hetzner|duckdns)
	DNSToken    string
	TLSSnippet  string // raw lines injected into the wildcard tls block (advanced providers)
	ACMEEmail   string
	// ACMECA is the directory URL of a private ACME CA (SITEBIN_ACME_CA,
	// https:// only) that Caddy gets its certificates from instead of the
	// public CAs. ACMECARoot (SITEBIN_ACME_CA_ROOT) is the absolute path of a
	// PEM file with the root that CA's own endpoint is trusted by, when the
	// system's roots do not cover it. Both empty: the public CAs, as always.
	ACMECA     string
	ACMECARoot string
	HTTPOnly   bool // disable TLS entirely (local/testing or behind an external proxy)
	// ProxyFrom are the operator's proxies in front of the public ports
	// (SITEBIN_PROXY_FROM), masked: Caddy takes a PROXY protocol header from
	// these addresses, and from nobody else. Nil: the public ports take no
	// PROXY header at all.
	ProxyFrom []netip.Prefix
	// HTTP3 serves HTTP/3 on the TLS port (SITEBIN_HTTP3: "on" or "off").
	// The zero value is off; Load defaults it to on.
	HTTP3 bool

	MaxSiteBytes  int64
	MaxFiles      int
	MaxExpiryDays int // 0 = unlimited
	WebDAVAllowed bool
	// Git: every site can carry a bare git repository served over smart HTTP.
	GitEnabled      bool
	GitMaxPushBytes int64 // largest push a repository accepts
	// GitMaxProcesses is how many git processes run at once. One account (or
	// one site without an account) may use all of them but one while nobody
	// else waits for one, and at most half of them while somebody does.
	GitMaxProcesses  int
	GitOAuthClientID string // OAuth client id the Git CLI client uses, if any

	// Analytics: privacy-first visit statistics a site opts into.
	AnalyticsEnabled       bool   // instance switch; off collects nothing anywhere
	AnalyticsTimezone      string // default zone for day boundaries (IANA name)
	AnalyticsGeoIP         string // path to a country/region database; empty = no geography
	AnalyticsDailyCap      int    // events one site records per day
	AnalyticsRetentionDays int    // days a day of events is kept; 0 = forever
	// DomainVerification says how a custom domain proves it belongs to the
	// site that claims it: "dns" (the default) requires a TXT record carrying
	// the site's token or a CNAME at the site's view host before the domain is
	// attached; "off" attaches on the owner's word alone, which is only safe
	// on an instance whose every account holder is trusted.
	DomainVerification string
	// OperatorDomains are zones the operator owns and points at the instance
	// (SITEBIN_OPERATOR_DOMAINS). Their subdomains attach to an operator
	// account's site with no DNS proof and are refused to everyone else.
	// Enterprise: who the operator is comes from SITEBIN_ADMIN_ACCOUNTS.
	OperatorDomains []string
	// ZoneNamesPerHour throttles how many NEW names one account attaches
	// through its own account zones per hour (SITEBIN_ZONE_NAMES_PER_HOUR,
	// default 50, 0 = off), and how many certificates are ordered for its names
	// per hour, tries that fail included. It guards the instance's shared ACME
	// order budget; the number of names in a zone stays unlimited.
	ZoneNamesPerHour int
	// MCPOAuthIssuer is the authorization server whose access tokens /mcp
	// accepts. Empty disables OAuth entirely and the endpoint authenticates
	// exactly as it did before. The enterprise extension requires it to be
	// the issuer users sign in through — the same subject then resolves the
	// same account — but it is never inherited, because making /mcp an OAuth
	// resource is a decision an operator has to make rather than acquire.
	MCPOAuthIssuer string
	// MCPResource is this server's OAuth resource identifier, the value that
	// must appear in an access token's audience. It is immutable once
	// published: it is baked into every issued token and every client config
	// people have saved.
	MCPResource string
	// MCPEnabled mounts the Model Context Protocol server on /mcp. Default
	// true: it is a second transport onto the authorization the JSON API
	// already grants the same caller, not a new authority.
	MCPEnabled bool
	TrackViews bool
	ReadOnly   bool

	PublicAddr   string // backend listener proxied by Caddy
	InternalAddr string // authz/tls-check/health listener (never proxied)
	BackendHost  string // host Caddy uses to reach the backend

	RateCreatePerHour int
	RateCreateBurst   int
	RateAuthPer5Min   int
	CleanupInterval   time.Duration
	// LockRetention is how long a lock keeps a site as evidence
	// (SITEBIN_LOCK_RETENTION_DAYS, default 180, 0 = forever): the cleanup
	// sweep purges a locked site whose lock is older, unless the operator
	// placed an evidence hold on it. It also caps how long a suspended
	// account's provenance outlives the 90 days.
	LockRetention time.Duration

	// FTP (optional, off by default). Serves a site's files over FTP; login is
	// the edit UUID + edit password. Plaintext unless FTPS certs are set.
	FTPEnabled    bool
	FTPAddr       string // control-connection listener (default ":21")
	FTPPasvMin    int    // passive data-port range start
	FTPPasvMax    int    // passive data-port range end
	FTPPublicHost string // host advertised for passive mode (default: BaseDomain)
	FTPTLSCert    string // optional PEM cert for explicit FTPS (AUTH TLS)
	FTPTLSKey     string // optional PEM key

	// EmbedOrigins are web origins allowed to create sites cross-origin via
	// the <sitebin-drop> embed component ("*" allows any). Honored only in
	// the enterprise edition; empty means same-origin only.
	EmbedOrigins []string

	// SessionOrigins are the embed origins whose <sitebin-drop> may use the
	// visitor's signed-in session (SITEBIN_SESSION_ORIGINS); each must also be
	// an embed origin. FrontDoor (SITEBIN_FRONT_DOOR) makes GET / on the base
	// host send a signed-in visitor to /account and everyone else to HomeURL.
	// Both are honoured only in the enterprise edition with accounts on.
	SessionOrigins []string
	FrontDoor      bool

	// SnapshotsAgent (SITEBIN_SNAPSHOTS_AGENT) is the unix socket of the
	// `sitebin agent` running on the host beside the backups; set, every site
	// gets a Backups tab to restore its files from. Empty: no backups here.
	SnapshotsAgent string

	// Forms (SITEBIN_FORMS_*): email form submissions for hosted sites.
	// FormsSMTP nil means the instance has no forms at all.
	FormsSMTP *FormsSMTP
	// FormsMaxPerSite is the forms cap for a site with no stamped
	// quota_forms. Nil means unset: httpapi then uses 10 without accounts
	// (no extension, or one in open mode) and 0 with them, so existing sites
	// on a tiers instance do not all gain forms the day this ships.
	FormsMaxPerSite   *int
	FormsMaxFiles     int   // attachments per submission; 0 = none instance-wide
	FormsMaxFileBytes int64 // bytes per attachment
	FormsPerIPHour    int   // submissions per client IP per hour, all forms
	FormsPerFormHour  int   // submissions per form per hour
	// FormsWebhooks lets a form also post its submissions to an https URL its
	// owner chooses; false switches that off for the whole instance.
	FormsWebhooks bool
	// FormsWebhookBlock are ranges a webhook must not reach although they
	// look public: a network that uses them internally, a NAT64 prefix of its
	// own. Private and reserved ranges are always refused (netguard).
	FormsWebhookBlock []netip.Prefix

	// CSP*Hosts are the hosts an UNTRUSTED site may load scripts, styles,
	// fonts and images from (SITEBIN_CSP_{SCRIPT,STYLE,FONT,IMG}_HOSTS).
	// See abuse.go for the defaults.
	CSPScriptHosts []string
	CSPStyleHosts  []string
	CSPFontHosts   []string
	CSPImgHosts    []string

	// AbuseContact is the public abuse mailbox (SITEBIN_ABUSE_CONTACT),
	// AbuseReportURL the report page (SITEBIN_ABUSE_REPORT_URL, default
	// <base>/report, "none" to omit) and HomeURL the operator's main site
	// (SITEBIN_HOME_URL, default the base URL). They reach the view domain's
	// info page, security.txt and the "site suspended" page.
	AbuseContact   string
	AbuseReportURL string
	HomeURL        string
	// AbuseAlertsTo are the addresses the abuse guard, the CSP tripwire and
	// every stored abuse report are mailed to (SITEBIN_ABUSE_ALERTS_TO,
	// comma-separated). Unset, it is the SITEBIN_ADMIN_ACCOUNTS addresses.
	// The mail goes through the forms mailer; without one, alerts are only
	// logged.
	AbuseAlertsTo []string
}

// FormsSMTP is the forms mailer's server (SITEBIN_FORMS_SMTP_*). It is
// deliberately separate from the enterprise account mailer (SITEBIN_SMTP_*):
// the two send different mail to different people and may use different
// accounts.
type FormsSMTP struct {
	Host string
	Port int
	User string
	Pass string
	From string // a bare address; each form supplies the display name
	TLS  bool   // implicit TLS (port 465); otherwise STARTTLS when offered
}

// DefaultLockRetentionDays is the lock retention when none is configured:
// what the hosted instance's privacy policy promises ("at most 180 days after
// the lock unless a case is still open").
const DefaultLockRetentionDays = 180

// MaxLockRetentionDays bounds SITEBIN_LOCK_RETENTION_DAYS at a century, well
// inside what a time.Duration can hold; 0 is the way to say "forever".
const MaxLockRetentionDays = 36500

// Custom-domain verification modes.
const (
	DomainVerifyDNS = "dns" // prove control with a TXT record or a CNAME (default)
	DomainVerifyOff = "off" // attach on the owner's word alone
)

// View-access modes for serving site content.
const (
	ViewSubdomain = "subdomain" // <view-id>.base (default; needs a wildcard cert)
	ViewPath      = "path"      // base/v/<view-id> (no wildcard needed)
	ViewBoth      = "both"      // served on both
)

// SubdomainViews reports whether sites are served on random subdomains.
func (c Config) SubdomainViews() bool {
	return c.ViewAccess == ViewSubdomain || c.ViewAccess == ViewBoth
}

// PathViews reports whether sites are served under /v/<id> on the main domain.
func (c Config) PathViews() bool { return c.ViewAccess == ViewPath || c.ViewAccess == ViewBoth }

// singleTokenProviders are DNS modules configurable via SITEBIN_DNS_TOKEN alone.
var singleTokenProviders = map[string]bool{
	"cloudflare": true,
	"hetzner":    true,
	"duckdns":    true,
}

// overlaps reports whether zone a and domain b are the same, or one lies
// under the other.
func overlaps(a, b string) bool {
	if b == "" {
		return false
	}
	return a == b || strings.HasSuffix(a, "."+b) || strings.HasSuffix(b, "."+a)
}

// operatorZoneRe is a bare domain name of at least two labels.
var operatorZoneRe = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Load reads configuration using getenv (os.Getenv in production).
func Load(getenv func(string) string) (Config, error) {
	cfg := Config{
		DataDir:            "/data",
		ViewAccess:         ViewSubdomain,
		MaxSiteBytes:       104857600,
		MaxFiles:           1000,
		WebDAVAllowed:      true,
		GitEnabled:         true,
		GitMaxPushBytes:    536870912,
		GitMaxProcesses:    4,
		AnalyticsEnabled:   true,
		AnalyticsTimezone:  "UTC",
		DomainVerification: DomainVerifyDNS,
		MCPEnabled:         true,
		PublicAddr:         ":8080",
		InternalAddr:       ":9000",
		BackendHost:        "127.0.0.1",
		RateCreatePerHour:  30,
		RateCreateBurst:    10,
		RateAuthPer5Min:    10,
		CleanupInterval:    10 * time.Minute,
		FTPAddr:            ":21",
		FTPPasvMin:         21000,
		FTPPasvMax:         21010,
	}

	base := strings.ToLower(strings.TrimSpace(getenv("SITEBIN_BASE_DOMAIN")))
	base = strings.TrimSuffix(base, ".")
	if host, port, ok := strings.Cut(base, ":"); ok {
		p, err := strconv.Atoi(port)
		if err != nil {
			return cfg, fmt.Errorf("SITEBIN_BASE_DOMAIN: invalid port %q", port)
		}
		base, cfg.PublicPort = host, p
	}
	if base == "" {
		return cfg, fmt.Errorf("SITEBIN_BASE_DOMAIN is required (e.g. sitebin.example.com)")
	}
	cfg.BaseDomain = base

	// Serving user content from its own registrable domain is the point of this
	// setting, so it defaults to BaseDomain and only differs when an operator
	// says so.
	cfg.ViewDomain = base
	if v := strings.ToLower(strings.TrimSpace(getenv("SITEBIN_VIEW_DOMAIN"))); v != "" {
		cfg.ViewDomain = strings.TrimSuffix(v, ".")
	}

	if v := getenv("SITEBIN_DATA_DIR"); v != "" {
		cfg.DataDir = v
	}
	cfg.DNSProvider = strings.ToLower(getenv("SITEBIN_DNS_PROVIDER"))
	cfg.DNSToken = getenv("SITEBIN_DNS_TOKEN")
	cfg.TLSSnippet = getenv("SITEBIN_TLS_SNIPPET")
	cfg.ACMEEmail = getenv("SITEBIN_ACME_EMAIL")
	if v := getenv("SITEBIN_PUBLIC_ADDR"); v != "" {
		cfg.PublicAddr = v
	}
	if v := getenv("SITEBIN_INTERNAL_ADDR"); v != "" {
		cfg.InternalAddr = v
	}
	if v := strings.ToLower(strings.TrimSpace(getenv("SITEBIN_VIEW_ACCESS"))); v != "" {
		switch v {
		case ViewSubdomain, ViewPath, ViewBoth:
			cfg.ViewAccess = v
		default:
			return cfg, fmt.Errorf("SITEBIN_VIEW_ACCESS %q is invalid (want subdomain|path|both)", v)
		}
	}

	// Path views serve content from the main domain, which would put uploaded
	// HTML back on the app's own origin and undo the whole point of a separate
	// view domain. Refuse the contradiction rather than half-honour it.
	if cfg.ViewDomain != cfg.BaseDomain && cfg.PathViews() {
		return cfg, fmt.Errorf("SITEBIN_VIEW_DOMAIN separates user content from %s, but SITEBIN_VIEW_ACCESS=%s serves it from that same domain under /v/ — pick one", cfg.BaseDomain, cfg.ViewAccess)
	}

	var err error
	if cfg.HTTPOnly, err = boolVar(getenv, "SITEBIN_HTTP_ONLY", false); err != nil {
		return cfg, err
	}
	if cfg.ProxyFrom, err = proxyFrom(getenv); err != nil {
		return cfg, err
	}
	switch v := strings.ToLower(strings.TrimSpace(getenv("SITEBIN_HTTP3"))); v {
	case "", "on":
		cfg.HTTP3 = true
	case "off":
		cfg.HTTP3 = false
	default:
		return cfg, fmt.Errorf("SITEBIN_HTTP3 %q is invalid (want on|off)", v)
	}
	if cfg.ACMECA, cfg.ACMECARoot, err = acmeCA(getenv, cfg.HTTPOnly); err != nil {
		return cfg, err
	}
	if cfg.WebDAVAllowed, err = boolVar(getenv, "SITEBIN_WEBDAV_ENABLED", true); err != nil {
		return cfg, err
	}
	if cfg.GitEnabled, err = boolVar(getenv, "SITEBIN_GIT_ENABLED", true); err != nil {
		return cfg, err
	}
	if cfg.GitMaxPushBytes, err = int64Var(getenv, "SITEBIN_GIT_MAX_PUSH_BYTES", cfg.GitMaxPushBytes); err != nil {
		return cfg, err
	}
	if cfg.GitMaxPushBytes < 1 {
		return cfg, fmt.Errorf("SITEBIN_GIT_MAX_PUSH_BYTES: must be at least 1")
	}
	if cfg.GitMaxProcesses, err = intVar(getenv, "SITEBIN_GIT_MAX_PROCESSES", cfg.GitMaxProcesses); err != nil {
		return cfg, err
	}
	if cfg.GitMaxProcesses < 1 {
		return cfg, fmt.Errorf("SITEBIN_GIT_MAX_PROCESSES: must be at least 1")
	}
	cfg.GitOAuthClientID = strings.TrimSpace(getenv("SITEBIN_GIT_OAUTH_CLIENT_ID"))
	if cfg.AnalyticsEnabled, err = boolVar(getenv, "SITEBIN_ANALYTICS", true); err != nil {
		return cfg, err
	}
	if v := strings.TrimSpace(getenv("SITEBIN_ANALYTICS_TIMEZONE")); v != "" {
		cfg.AnalyticsTimezone = v
	}
	if cfg.AnalyticsTimezone == "Local" {
		return cfg, fmt.Errorf("SITEBIN_ANALYTICS_TIMEZONE: Local follows the server zone; name an IANA zone")
	}
	if _, zerr := time.LoadLocation(cfg.AnalyticsTimezone); zerr != nil {
		return cfg, fmt.Errorf("SITEBIN_ANALYTICS_TIMEZONE: %w", zerr)
	}
	cfg.AnalyticsGeoIP = strings.TrimSpace(getenv("SITEBIN_ANALYTICS_GEOIP"))
	if cfg.AnalyticsDailyCap, err = intVar(getenv, "SITEBIN_ANALYTICS_DAILY_CAP", 50000); err != nil {
		return cfg, err
	}
	if cfg.AnalyticsDailyCap < 1 {
		return cfg, fmt.Errorf("SITEBIN_ANALYTICS_DAILY_CAP: must be at least 1")
	}
	if cfg.AnalyticsRetentionDays, err = intVar(getenv, "SITEBIN_ANALYTICS_RETENTION_DAYS", 760); err != nil {
		return cfg, err
	}
	if cfg.AnalyticsRetentionDays < 0 {
		return cfg, fmt.Errorf("SITEBIN_ANALYTICS_RETENTION_DAYS: must not be negative (0 keeps raw days forever)")
	}
	if cfg.MCPEnabled, err = boolVar(getenv, "SITEBIN_MCP_ENABLED", true); err != nil {
		return cfg, err
	}
	if v := strings.ToLower(strings.TrimSpace(getenv("SITEBIN_DOMAIN_VERIFICATION"))); v != "" {
		switch v {
		case DomainVerifyDNS, DomainVerifyOff:
			cfg.DomainVerification = v
		default:
			return cfg, fmt.Errorf("SITEBIN_DOMAIN_VERIFICATION %q is invalid (want dns|off)", v)
		}
	}
	for _, z := range strings.Split(getenv("SITEBIN_OPERATOR_DOMAINS"), ",") {
		z = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(z)), "*.")
		if z == "" {
			continue
		}
		if !operatorZoneRe.MatchString(z) {
			return cfg, fmt.Errorf("SITEBIN_OPERATOR_DOMAINS: %q is not a domain name", z)
		}
		if overlaps(z, cfg.BaseDomain) || overlaps(z, cfg.ViewDomain) {
			return cfg, fmt.Errorf("SITEBIN_OPERATOR_DOMAINS: %q contains the instance's own domain", z)
		}
		cfg.OperatorDomains = append(cfg.OperatorDomains, z)
	}
	if cfg.ZoneNamesPerHour, err = intVar(getenv, "SITEBIN_ZONE_NAMES_PER_HOUR", 50); err != nil {
		return cfg, err
	}
	if cfg.ZoneNamesPerHour < 0 {
		return cfg, fmt.Errorf("SITEBIN_ZONE_NAMES_PER_HOUR must not be negative")
	}
	if cfg.FormsSMTP, err = formsSMTP(getenv); err != nil {
		return cfg, err
	}
	if v := strings.TrimSpace(getenv("SITEBIN_FORMS_MAX_PER_SITE")); v != "" {
		n, perr := strconv.Atoi(v)
		if perr != nil || n < 0 {
			return cfg, fmt.Errorf("SITEBIN_FORMS_MAX_PER_SITE: %q is not a non-negative integer", v)
		}
		cfg.FormsMaxPerSite = &n
	}
	if cfg.FormsMaxFiles, err = intVar(getenv, "SITEBIN_FORMS_MAX_FILES", 5); err != nil {
		return cfg, err
	}
	if cfg.FormsMaxFiles < 0 {
		return cfg, fmt.Errorf("SITEBIN_FORMS_MAX_FILES must not be negative")
	}
	if cfg.FormsMaxFileBytes, err = int64Var(getenv, "SITEBIN_FORMS_MAX_FILE_BYTES", 2<<20); err != nil {
		return cfg, err
	}
	if cfg.FormsMaxFileBytes <= 0 {
		return cfg, fmt.Errorf("SITEBIN_FORMS_MAX_FILE_BYTES must be positive")
	}
	if cfg.FormsPerIPHour, err = intVar(getenv, "SITEBIN_FORMS_PER_IP_HOUR", 10); err != nil {
		return cfg, err
	}
	if cfg.FormsPerFormHour, err = intVar(getenv, "SITEBIN_FORMS_PER_FORM_HOUR", 60); err != nil {
		return cfg, err
	}
	if cfg.FormsPerIPHour < 1 || cfg.FormsPerFormHour < 1 {
		return cfg, fmt.Errorf("SITEBIN_FORMS_PER_IP_HOUR and SITEBIN_FORMS_PER_FORM_HOUR must be at least 1")
	}
	if cfg.FormsWebhooks, err = boolVar(getenv, "SITEBIN_FORMS_WEBHOOKS", true); err != nil {
		return cfg, err
	}
	if cfg.FormsWebhookBlock, err = prefixList(getenv, "SITEBIN_FORMS_WEBHOOK_BLOCK"); err != nil {
		return cfg, err
	}
	if cfg.AbuseAlertsTo, err = abuseAlertsTo(getenv); err != nil {
		return cfg, err
	}
	// No fallback to the sign-in issuer. Inheriting it would make every
	// instance that merely configured SSO an OAuth resource — publishing
	// metadata, answering account calls with sign-in challenges, and on a
	// stack instance asking the stack about consent — through an upgrade
	// nobody opted into. OAuth is opt-in, so the variable is opt-in.
	cfg.MCPOAuthIssuer = strings.TrimSpace(getenv("SITEBIN_MCP_OAUTH_ISSUER"))
	cfg.MCPResource = strings.TrimSpace(getenv("SITEBIN_MCP_OAUTH_RESOURCE"))
	if cfg.TrackViews, err = boolVar(getenv, "SITEBIN_TRACK_VIEWS", true); err != nil {
		return cfg, err
	}
	if cfg.ReadOnly, err = boolVar(getenv, "SITEBIN_READONLY", false); err != nil {
		return cfg, err
	}
	if cfg.MaxSiteBytes, err = int64Var(getenv, "SITEBIN_MAX_SITE_BYTES", cfg.MaxSiteBytes); err != nil {
		return cfg, err
	}
	if cfg.MaxFiles, err = intVar(getenv, "SITEBIN_MAX_FILES", cfg.MaxFiles); err != nil {
		return cfg, err
	}
	if cfg.MaxExpiryDays, err = intVar(getenv, "SITEBIN_MAX_EXPIRY_DAYS", 0); err != nil {
		return cfg, err
	}
	if cfg.RateCreatePerHour, err = intVar(getenv, "SITEBIN_RATE_CREATE_PER_HOUR", cfg.RateCreatePerHour); err != nil {
		return cfg, err
	}
	if cfg.RateCreateBurst, err = intVar(getenv, "SITEBIN_RATE_CREATE_BURST", cfg.RateCreateBurst); err != nil {
		return cfg, err
	}
	if cfg.RateAuthPer5Min, err = intVar(getenv, "SITEBIN_RATE_AUTH_PER_5MIN", cfg.RateAuthPer5Min); err != nil {
		return cfg, err
	}
	days, err := intVar(getenv, "SITEBIN_LOCK_RETENTION_DAYS", DefaultLockRetentionDays)
	if err != nil {
		return cfg, err
	}
	if days < 0 {
		return cfg, fmt.Errorf("SITEBIN_LOCK_RETENTION_DAYS must not be negative (0 keeps locked sites forever)")
	}
	// A time.Duration holds about 292 years. Past that the product wraps
	// around — some values to a retention of minutes, which would purge every
	// locked site at the next sweep. "Keep them longer" must never do that.
	if days > MaxLockRetentionDays {
		return cfg, fmt.Errorf("SITEBIN_LOCK_RETENTION_DAYS must be at most %d (0 keeps locked sites forever)", MaxLockRetentionDays)
	}
	cfg.LockRetention = time.Duration(days) * 24 * time.Hour
	if v := getenv("SITEBIN_CLEANUP_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return cfg, fmt.Errorf("SITEBIN_CLEANUP_INTERVAL: %v", err)
		}
		cfg.CleanupInterval = d
	}

	if cfg.FTPEnabled, err = boolVar(getenv, "SITEBIN_FTP_ENABLED", false); err != nil {
		return cfg, err
	}
	if v := strings.TrimSpace(getenv("SITEBIN_FTP_ADDR")); v != "" {
		cfg.FTPAddr = v
	}
	if cfg.FTPPasvMin, err = intVar(getenv, "SITEBIN_FTP_PASV_PORT_MIN", cfg.FTPPasvMin); err != nil {
		return cfg, err
	}
	if cfg.FTPPasvMax, err = intVar(getenv, "SITEBIN_FTP_PASV_PORT_MAX", cfg.FTPPasvMax); err != nil {
		return cfg, err
	}
	cfg.FTPPublicHost = strings.TrimSpace(getenv("SITEBIN_FTP_PUBLIC_HOST"))
	if cfg.FTPPublicHost == "" {
		cfg.FTPPublicHost = cfg.BaseDomain
	}
	cfg.FTPTLSCert = strings.TrimSpace(getenv("SITEBIN_FTP_TLS_CERT"))
	cfg.FTPTLSKey = strings.TrimSpace(getenv("SITEBIN_FTP_TLS_KEY"))
	if cfg.FTPEnabled && cfg.FTPPasvMax < cfg.FTPPasvMin {
		return cfg, fmt.Errorf("SITEBIN_FTP_PASV_PORT_MAX (%d) must be >= MIN (%d)", cfg.FTPPasvMax, cfg.FTPPasvMin)
	}

	if v := strings.TrimSpace(getenv("SITEBIN_EMBED_ORIGINS")); v != "" {
		if v == "*" {
			cfg.EmbedOrigins = []string{"*"}
		} else {
			for _, part := range strings.Split(v, ",") {
				o := strings.ToLower(strings.TrimSpace(part))
				if o == "" {
					continue
				}
				u, err := url.Parse(o)
				if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Path != "" || u.RawQuery != "" {
					return cfg, fmt.Errorf("SITEBIN_EMBED_ORIGINS: %q is not an origin (want https://host[:port], or a single *)", part)
				}
				cfg.EmbedOrigins = append(cfg.EmbedOrigins, o)
			}
		}
	}

	if v := strings.TrimSpace(getenv("SITEBIN_SESSION_ORIGINS")); v != "" {
		for _, part := range strings.Split(v, ",") {
			o := strings.ToLower(strings.TrimSpace(part))
			if o == "" {
				continue
			}
			u, err := url.Parse(o)
			okScheme := u != nil && (u.Scheme == "https" || (u.Scheme == "http" && cfg.HTTPOnly))
			if err != nil || !okScheme || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.User != nil {
				return cfg, fmt.Errorf("SITEBIN_SESSION_ORIGINS: %q is not an origin (want https://host[:port])", part)
			}
			if !cfg.embedsOrigin(o) {
				return cfg, fmt.Errorf("SITEBIN_SESSION_ORIGINS: %q is not in SITEBIN_EMBED_ORIGINS", part)
			}
			cfg.SessionOrigins = append(cfg.SessionOrigins, o)
		}
	}
	cfg.SnapshotsAgent = strings.TrimSpace(getenv("SITEBIN_SNAPSHOTS_AGENT"))
	if cfg.FrontDoor, err = boolVar(getenv, "SITEBIN_FRONT_DOOR", false); err != nil {
		return cfg, err
	}

	if err := loadAbuse(getenv, &cfg); err != nil {
		return cfg, err
	}
	if err := cfg.checkFrontDoorStatic(); err != nil {
		return cfg, err
	}

	// The wildcard cert (and thus a DNS challenge) is only needed when sites are
	// served on random subdomains. Path-only mode works with a normal cert for
	// the single main domain.
	if !cfg.HTTPOnly && cfg.SubdomainViews() {
		switch {
		case cfg.TLSSnippet != "":
			// advanced escape hatch, accepted as-is
		case cfg.DNSProvider == "":
			return cfg, fmt.Errorf("the *.%s wildcard certificate needs a DNS challenge: set SITEBIN_DNS_PROVIDER + SITEBIN_DNS_TOKEN (or SITEBIN_TLS_SNIPPET, or SITEBIN_VIEW_ACCESS=path to serve sites as paths without a wildcard, or SITEBIN_HTTP_ONLY=true behind your own proxy)", cfg.ViewDomain)
		case !singleTokenProviders[cfg.DNSProvider]:
			return cfg, fmt.Errorf("SITEBIN_DNS_PROVIDER %q is not a built-in single-token provider (cloudflare, hetzner, duckdns); use SITEBIN_TLS_SNIPPET for other providers", cfg.DNSProvider)
		case cfg.DNSToken == "":
			return cfg, fmt.Errorf("SITEBIN_DNS_TOKEN is required with SITEBIN_DNS_PROVIDER=%s", cfg.DNSProvider)
		}
	}
	return cfg, nil
}

func boolVar(getenv func(string) string, name string, def bool) (bool, error) {
	v := strings.ToLower(strings.TrimSpace(getenv(name)))
	switch v {
	case "":
		return def, nil
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	}
	return def, fmt.Errorf("%s: cannot parse %q as bool", name, v)
}

// ProxyHTTP3Warning is what startup logs when SITEBIN_PROXY_FROM is set
// while HTTP/3 is served: Caddy takes no PROXY header for
// QUIC, so an HTTP/3 visitor arrives with the distributor's address unless
// UDP reaches the node with the visitor's own source address. "" when there
// is nothing to say: no SITEBIN_PROXY_FROM, HTTP/3 off, or HTTP-only mode,
// which has no TLS port and so no HTTP/3.
func (c Config) ProxyHTTP3Warning() string {
	if len(c.ProxyFrom) == 0 || !c.HTTP3 || c.HTTPOnly {
		return ""
	}
	return "SITEBIN_PROXY_FROM is set while HTTP/3 is on: Caddy takes no PROXY header for QUIC, so HTTP/3 visitors arrive with the distributor's address unless UDP reaches this node with the visitor's source address kept; otherwise set SITEBIN_HTTP3=off"
}

// proxyFrom reads SITEBIN_PROXY_FROM: addresses and prefixes, split on
// commas and white space. A bare address is a prefix of its own length, and
// every prefix is masked. A prefix of length 0 trusts every address on the
// internet to name the visitor's, so it is refused; so is anything that does
// not parse, a zoned address included. So is an IPv4 address written as
// IPv6 (::ffff:10.0.0.1): Caddy matches an IPv4 peer in its IPv4 form, so
// the range would never match the proxy it names, and every visitor would
// silently be the proxy. Unset, it is nil.
func proxyFrom(getenv func(string) string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, e := range strings.FieldsFunc(getenv("SITEBIN_PROXY_FROM"), func(r rune) bool { return r == ',' || unicode.IsSpace(r) }) {
		var p netip.Prefix
		if strings.Contains(e, "/") {
			var err error
			if p, err = netip.ParsePrefix(e); err != nil {
				return nil, fmt.Errorf("SITEBIN_PROXY_FROM: %q is not an address or a prefix", e)
			}
		} else {
			a, err := netip.ParseAddr(e)
			if err != nil || a.Zone() != "" {
				return nil, fmt.Errorf("SITEBIN_PROXY_FROM: %q is not an address or a prefix", e)
			}
			p = netip.PrefixFrom(a, a.BitLen())
		}
		if p.Addr().Is4In6() {
			return nil, fmt.Errorf("SITEBIN_PROXY_FROM: %q is IPv4 written as IPv6; write it as IPv4", e)
		}
		p = p.Masked()
		if p.Bits() == 0 {
			return nil, fmt.Errorf("SITEBIN_PROXY_FROM: %q trusts every address; name the proxies' own", e)
		}
		out = append(out, p)
	}
	return out, nil
}

// acmeCA reads SITEBIN_ACME_CA, the directory URL of a private ACME CA, and
// SITEBIN_ACME_CA_ROOT, the PEM file with the root its endpoint is trusted
// by. The CA must be an https:// URL with a host name; a user name or
// password in it would land in the Caddyfile and Caddy's logs, and ACME
// signs in with its account key anyway. The root must be an absolute path to
// a file this process can read; a root without the CA would trust an
// endpoint nobody asks. An HTTP-only instance gets no certificates, so it
// refuses both rather than ignore them. Each value becomes one token of the
// Caddyfile, so neither may hold what would end the token or change it
// there: white space, a brace (Caddy expands {$NAME} and {env.NAME}) or a
// backslash (an escape). No error repeats the URL. Unset, both are "".
func acmeCA(getenv func(string) string, httpOnly bool) (ca, root string, err error) {
	ca = strings.TrimSpace(getenv("SITEBIN_ACME_CA"))
	root = strings.TrimSpace(getenv("SITEBIN_ACME_CA_ROOT"))
	if ca != "" {
		if httpOnly {
			return "", "", fmt.Errorf("SITEBIN_ACME_CA: an HTTP-only instance gets no certificates (SITEBIN_HTTP_ONLY)")
		}
		if strings.ContainsFunc(ca, notInCaddyToken) {
			return "", "", fmt.Errorf(`SITEBIN_ACME_CA: the URL must not contain white space, "{", "}" or "\"`)
		}
		u, perr := url.Parse(ca)
		if perr != nil || u.Scheme != "https" || u.Hostname() == "" {
			return "", "", fmt.Errorf("SITEBIN_ACME_CA: want the https:// URL of the CA's ACME directory")
		}
		if u.User != nil {
			return "", "", fmt.Errorf("SITEBIN_ACME_CA: the URL must not carry a user name or password; ACME signs in with its account key")
		}
	}
	if root == "" {
		return ca, "", nil
	}
	switch {
	case httpOnly:
		return "", "", fmt.Errorf("SITEBIN_ACME_CA_ROOT: an HTTP-only instance gets no certificates (SITEBIN_HTTP_ONLY)")
	case ca == "":
		return "", "", fmt.Errorf("SITEBIN_ACME_CA_ROOT: the root of a private ACME CA needs that CA in SITEBIN_ACME_CA")
	case strings.ContainsFunc(root, notInCaddyToken):
		return "", "", fmt.Errorf(`SITEBIN_ACME_CA_ROOT: the path must not contain white space, "{", "}" or "\" (write "/" between folders)`)
	case !filepath.IsAbs(root):
		return "", "", fmt.Errorf("SITEBIN_ACME_CA_ROOT: the path must be absolute")
	}
	if err := readableFile(root); err != nil {
		return "", "", fmt.Errorf("SITEBIN_ACME_CA_ROOT: %w", err)
	}
	return ca, root, nil
}

// notInCaddyToken reports whether r would end or change an unquoted token
// of the Caddyfile: white space ends it, a brace opens a placeholder Caddy
// expands, and a backslash escapes what follows.
func notInCaddyToken(r rune) bool {
	return unicode.IsSpace(r) || r == '{' || r == '}' || r == '\\'
}

// readableFile says why path is not a file this process can read, or nil.
func readableFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a file", path)
	}
	return nil
}

// prefixList reads a comma-separated list of address ranges; a bare address
// is a range of one. Strict: an entry that does not parse refuses startup, and
// so does IPv4 written as IPv6, which would match no address (addresses are
// compared in their IPv4 form), and a bare address whose host part is zero,
// which is a network without its size.
func prefixList(getenv func(string) string, name string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, part := range strings.Split(getenv(name), ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		p, err := netip.ParsePrefix(part)
		if a, aerr := netip.ParseAddr(part); aerr == nil && a.Zone() == "" {
			size := 24
			if a.Is6() {
				size = 64
			}
			if netip.PrefixFrom(a, size).Masked().Addr() == a {
				return nil, fmt.Errorf("%s: %q is a network without its size; write the range, such as %s/%d, or %s/%d for that one address", name, part, a, size, a, a.BitLen())
			}
			p, err = netip.PrefixFrom(a, a.BitLen()), nil
		}
		if err != nil || p.Addr().Is4In6() {
			return nil, fmt.Errorf("%s: %q is not an address range such as 10.0.0.0/8", name, part)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

// UnknownFormWebhookVars names the variables in environ (os.Environ) that look
// like a webhook setting and are none. Such a one leaves a network open that
// the operator believes closed, and nothing else would show it.
func UnknownFormWebhookVars(environ []string) []string {
	var out []string
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		rest, ok := strings.CutPrefix(name, "SITEBIN_")
		if ok && strings.HasPrefix(rest, "FORMS_WEBHOOK") && rest != "FORMS_WEBHOOKS" && rest != "FORMS_WEBHOOK_BLOCK" {
			out = append(out, name)
		}
	}
	return out
}

// formsSMTP reads SITEBIN_FORMS_SMTP_*. It returns nil and no error when the
// host is unset: that is how an instance runs without forms.
func formsSMTP(getenv func(string) string) (*FormsSMTP, error) {
	host := strings.TrimSpace(getenv("SITEBIN_FORMS_SMTP_HOST"))
	if host == "" {
		return nil, nil
	}
	s := &FormsSMTP{Host: host, User: getenv("SITEBIN_FORMS_SMTP_USER"), Pass: getenv("SITEBIN_FORMS_SMTP_PASS")}
	var err error
	if s.Port, err = intVar(getenv, "SITEBIN_FORMS_SMTP_PORT", 587); err != nil {
		return nil, err
	}
	if s.Port < 1 || s.Port > 65535 {
		return nil, fmt.Errorf("SITEBIN_FORMS_SMTP_PORT: %d is not a port", s.Port)
	}
	if s.TLS, err = boolVar(getenv, "SITEBIN_FORMS_SMTP_TLS", false); err != nil {
		return nil, err
	}
	from := strings.TrimSpace(getenv("SITEBIN_FORMS_SMTP_FROM"))
	if from == "" {
		return nil, fmt.Errorf("SITEBIN_FORMS_SMTP_FROM is required when SITEBIN_FORMS_SMTP_HOST is set")
	}
	// A bare address only: the display name is each form's own, and the
	// address must be exactly what SPF/DKIM cover.
	if a, perr := mail.ParseAddress(from); perr != nil || a.Name != "" || a.Address != from {
		return nil, fmt.Errorf("SITEBIN_FORMS_SMTP_FROM: %q must be a bare address such as forms@example.com; each form supplies the display name", from)
	}
	s.From = from
	return s, nil
}

// abuseAlertsTo reads SITEBIN_ABUSE_ALERTS_TO, strictly: a typo there would
// silently send nobody the alarm. Unset, it falls back to the operator's
// SITEBIN_ADMIN_ACCOUNTS, read leniently — the enterprise configuration owns
// and validates that variable; here it is only a default.
func abuseAlertsTo(getenv func(string) string) ([]string, error) {
	var out []string
	if v := strings.TrimSpace(getenv("SITEBIN_ABUSE_ALERTS_TO")); v != "" {
		for _, part := range strings.Split(v, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			a, err := mail.ParseAddress(part)
			if err != nil || a.Name != "" || a.Address != part {
				return nil, fmt.Errorf("SITEBIN_ABUSE_ALERTS_TO: %q is not a bare address such as abuse@example.com", part)
			}
			out = append(out, strings.ToLower(part))
		}
		return out, nil
	}
	for _, part := range strings.Split(getenv("SITEBIN_ADMIN_ACCOUNTS"), ",") {
		part = strings.ToLower(strings.TrimSpace(part))
		if a, err := mail.ParseAddress(part); err == nil && a.Address == part {
			out = append(out, part)
		}
	}
	return out, nil
}

func intVar(getenv func(string) string, name string, def int) (int, error) {
	v := strings.TrimSpace(getenv(name))
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def, fmt.Errorf("%s: cannot parse %q as integer", name, v)
	}
	return n, nil
}

func int64Var(getenv func(string) string, name string, def int64) (int64, error) {
	v := strings.TrimSpace(getenv(name))
	if v == "" {
		return def, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return def, fmt.Errorf("%s: cannot parse %q as integer", name, v)
	}
	return n, nil
}

// SiteURL returns the public URL for a view id or custom domain host.
func (c Config) SiteURL(host string) string {
	return c.scheme() + "://" + host + c.portSuffix()
}

// ViewURL returns the primary public URL for a site's view id. Subdomain form
// is preferred when enabled; otherwise the path form is used.
func (c Config) ViewURL(viewID string) string {
	if c.SubdomainViews() {
		return c.SiteURL(viewID + "." + c.ViewDomain)
	}
	return c.PathViewURL(viewID)
}

// PathViewURL returns the /v/<id> path URL on the main domain.
func (c Config) PathViewURL(viewID string) string {
	return c.scheme() + "://" + c.BaseDomain + c.portSuffix() + "/v/" + viewID + "/"
}

// EditURL returns the public edit-page URL for an edit id.
func (c Config) EditURL(editID string) string {
	return c.scheme() + "://" + c.BaseDomain + c.portSuffix() + "/e/" + editID
}

// DAVURL returns the WebDAV mount URL for an edit id.
func (c Config) DAVURL(editID string) string {
	return c.scheme() + "://" + c.BaseDomain + c.portSuffix() + "/dav/" + editID + "/"
}

// FilesURL returns the JSON API's file-upload URL for an edit id — the route
// an upload token from open_upload may POST to.
func (c Config) FilesURL(editID string) string {
	return c.scheme() + "://" + c.BaseDomain + c.portSuffix() + "/api/sites/" + editID + "/files"
}

// FTPPort returns the numeric FTP control port parsed from FTPAddr.
func (c Config) FTPPort() int {
	_, port, err := net.SplitHostPort(c.FTPAddr)
	if err != nil {
		return 21
	}
	p, err := strconv.Atoi(port)
	if err != nil {
		return 21
	}
	return p
}

// FTPURL returns the FTP connection URL for an edit id (login = edit id).
func (c Config) FTPURL(editID string) string {
	scheme := "ftp"
	if c.FTPTLSCert != "" {
		scheme = "ftps"
	}
	host := c.FTPPublicHost
	if host == "" {
		host = c.BaseDomain
	}
	port := ""
	if p := c.FTPPort(); p != 21 {
		port = ":" + strconv.Itoa(p)
	}
	return scheme + "://" + editID + "@" + host + port + "/"
}

func (c Config) scheme() string {
	if c.HTTPOnly {
		return "http"
	}
	return "https"
}

func (c Config) portSuffix() string {
	if c.PublicPort == 0 {
		return ""
	}
	if c.HTTPOnly && c.PublicPort == 80 || !c.HTTPOnly && c.PublicPort == 443 {
		return ""
	}
	return ":" + strconv.Itoa(c.PublicPort)
}
