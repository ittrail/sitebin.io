//go:build ee

package cluster

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// Fingerprint is a node's configuration fingerprint, one digest per group
// of the writer-relevant settings: group -> 32 hex characters.
// Each is HMAC-SHA256 keyed by the cluster id over the sorted lines
// "NAME=sha256(value)\n" of the group's variables that are set, cut to 32
// hex characters.
//
// The cluster id is no secret (it is printed, logged and signed into the
// licence), so a group's digest is an offline verifier for a weak secret in
// it, an SMTP password say. It is therefore only compared: the console,
// `status --json` and mail name the groups that differ, never a digest.
// peers.json, node-local and 0600, keeps the members' digests.
type Fingerprint map[string]string

// fingerprintGroups are the groups of writer-relevant settings.
var fingerprintGroups = []string{"instance", "mail", "accounts", "tiers", "billing", "stack", "tls", "containers"}

// writerVars lists every writer-relevant SITEBIN_* name the code reads, as
// a literal, with its group. What a writer does depends on them: a
// follower that differs in one cannot take over without a change. A name
// in neither table fails TestEveryVariableIsClassified; when in doubt a
// name is writer-relevant, so that a difference shows.
var writerVars = map[string]string{
	// mail: the account mailer, the forms mailer, the abuse alerts.
	"SITEBIN_SMTP_FROM":       "mail",
	"SITEBIN_SMTP_HOST":       "mail",
	"SITEBIN_SMTP_PASS":       "mail",
	"SITEBIN_SMTP_PORT":       "mail",
	"SITEBIN_SMTP_TLS":        "mail",
	"SITEBIN_SMTP_USER":       "mail",
	"SITEBIN_FORMS_SMTP_FROM": "mail",
	"SITEBIN_FORMS_SMTP_HOST": "mail",
	"SITEBIN_FORMS_SMTP_PASS": "mail",
	"SITEBIN_FORMS_SMTP_PORT": "mail",
	"SITEBIN_FORMS_SMTP_TLS":  "mail",
	"SITEBIN_FORMS_SMTP_USER": "mail",
	"SITEBIN_ABUSE_ALERTS_TO": "mail",

	// accounts: who may sign in and create, and how.
	"SITEBIN_ACCOUNT_MODE":                  "accounts",
	"SITEBIN_ADMIN_ACCOUNTS":                "accounts",
	"SITEBIN_ALLOW_ANON_CREATE":             "accounts",
	"SITEBIN_ANON_TIER":                     "accounts",
	"SITEBIN_DEFAULT_TIER":                  "accounts",
	"SITEBIN_TIER_SELF_SELECT":              "accounts",
	"SITEBIN_LOCAL_AUTH":                    "accounts",
	"SITEBIN_OAUTH_GOOGLE_CLIENT_ID":        "accounts",
	"SITEBIN_OAUTH_GOOGLE_CLIENT_SECRET":    "accounts",
	"SITEBIN_OAUTH_MICROSOFT_CLIENT_ID":     "accounts",
	"SITEBIN_OAUTH_MICROSOFT_CLIENT_SECRET": "accounts",
	"SITEBIN_OAUTH_MICROSOFT_TENANT":        "accounts",
	"SITEBIN_OAUTH_OIDC_CLIENT_ID":          "accounts",
	"SITEBIN_OAUTH_OIDC_CLIENT_SECRET":      "accounts",
	"SITEBIN_OAUTH_OIDC_DISCOVERY_URL":      "accounts",
	"SITEBIN_OAUTH_OIDC_ISSUER":             "accounts",
	"SITEBIN_OAUTH_OIDC_LABEL":              "accounts",
	"SITEBIN_SESSION_ORIGINS":               "accounts",
	"SITEBIN_FRONT_DOOR":                    "accounts",
	"SITEBIN_EMBED_ORIGINS":                 "accounts",

	// tiers: inline or as a file, one entry.
	"SITEBIN_TIERS":      "tiers",
	"SITEBIN_TIERS_FILE": "tiers",

	// billing.
	"SITEBIN_BILLING":               "billing",
	"SITEBIN_STRIPE_SECRET_KEY":     "billing",
	"SITEBIN_STRIPE_WEBHOOK_SECRET": "billing",
	"SITEBIN_PADDLE_API_KEY":        "billing",
	"SITEBIN_PADDLE_SANDBOX":        "billing",
	"SITEBIN_PADDLE_WEBHOOK_SECRET": "billing",
	"SITEBIN_PAYGATE_API_KEY":       "billing",
	"SITEBIN_PAYGATE_APP_ID":        "billing",
	"SITEBIN_PAYGATE_CACHE_TTL":     "billing",
	"SITEBIN_PAYGATE_URL":           "billing",

	// stack: the SaaS Stack, the licence, OAuth for MCP and Git.
	"SITEBIN_STACK_ADMIN_KEY":      "stack",
	"SITEBIN_STACK_ADMIN_KEY_FILE": "stack",
	"SITEBIN_STACK_APP_ID":         "stack",
	"SITEBIN_STACK_CONSENTS":       "stack",
	"SITEBIN_STACK_GDPR_SECRET":    "stack",
	"SITEBIN_STACK_LICENSING":      "stack",
	"SITEBIN_STACK_URL":            "stack",
	"SITEBIN_LICENSE_URL":          "stack",
	"SITEBIN_LICENSE_KEY":          "stack",
	"SITEBIN_MCP_OAUTH_ISSUER":     "stack",
	"SITEBIN_MCP_OAUTH_RESOURCE":   "stack",
	"SITEBIN_GIT_OAUTH_CLIENT_ID":  "stack",

	// tls: how certificates are got (SITEBIN_ACME_CA and _CA_ROOT name a
	// private ACME CA and the root its endpoint is trusted by).
	"SITEBIN_DNS_PROVIDER": "tls",
	"SITEBIN_DNS_TOKEN":    "tls",
	"SITEBIN_TLS_SNIPPET":  "tls",
	"SITEBIN_ACME_EMAIL":   "tls",
	"SITEBIN_ACME_CA":      "tls",
	"SITEBIN_ACME_CA_ROOT": "tls",
	"SITEBIN_FTP_TLS_CERT": "tls",
	"SITEBIN_FTP_TLS_KEY":  "tls",

	// containers: the mode and the limits (the engine is node-local).
	"SITEBIN_CONTAINERS":          "containers",
	"SITEBIN_CONTAINERS_RUNTIME":  "containers",
	"SITEBIN_CONTAINER_CPUS":      "containers",
	"SITEBIN_CONTAINER_MEMORY_MB": "containers",
	"SITEBIN_CONTAINER_PIDS":      "containers",
	"SITEBIN_CONTAINER_QUOTA":     "containers",

	// instance: every other writer-relevant name.
	"SITEBIN_ABUSE_CONTACT":            "instance",
	"SITEBIN_ABUSE_REPORT_URL":         "instance",
	"SITEBIN_ANALYTICS":                "instance",
	"SITEBIN_ANALYTICS_DAILY_CAP":      "instance",
	"SITEBIN_ANALYTICS_RETENTION_DAYS": "instance",
	"SITEBIN_ANALYTICS_TIMEZONE":       "instance",
	"SITEBIN_BASE_DOMAIN":              "instance",
	"SITEBIN_CLEANUP_INTERVAL":         "instance",
	"SITEBIN_CSP_FONT_HOSTS":           "instance",
	"SITEBIN_CSP_IMG_HOSTS":            "instance",
	"SITEBIN_CSP_SCRIPT_HOSTS":         "instance",
	"SITEBIN_CSP_STYLE_HOSTS":          "instance",
	"SITEBIN_DEFAULT_UI":               "instance",
	"SITEBIN_DOMAIN_VERIFICATION":      "instance",
	"SITEBIN_FORMS_MAX_FILE_BYTES":     "instance",
	"SITEBIN_FORMS_MAX_FILES":          "instance",
	"SITEBIN_FORMS_MAX_PER_SITE":       "instance",
	"SITEBIN_FORMS_PER_FORM_HOUR":      "instance",
	"SITEBIN_FORMS_PER_IP_HOUR":        "instance",
	"SITEBIN_FORMS_WEBHOOKS":           "instance",
	"SITEBIN_FORMS_WEBHOOK_BLOCK":      "instance",
	"SITEBIN_FTP_ENABLED":              "instance",
	"SITEBIN_GIT_ENABLED":              "instance",
	"SITEBIN_GIT_MAX_PROCESSES":        "instance",
	"SITEBIN_GIT_MAX_PUSH_BYTES":       "instance",
	"SITEBIN_HOME_URL":                 "instance",
	"SITEBIN_HTTP_ONLY":                "instance",
	"SITEBIN_LOCK_RETENTION_DAYS":      "instance",
	"SITEBIN_MAX_EXPIRY_DAYS":          "instance",
	"SITEBIN_MAX_FILES":                "instance",
	"SITEBIN_MAX_SITE_BYTES":           "instance",
	"SITEBIN_MCP_ENABLED":              "instance",
	"SITEBIN_OPERATOR_DOMAINS":         "instance",
	"SITEBIN_RATE_AUTH_PER_5MIN":       "instance",
	"SITEBIN_RATE_CREATE_BURST":        "instance",
	"SITEBIN_RATE_CREATE_PER_HOUR":     "instance",
	"SITEBIN_READONLY":                 "instance",
	"SITEBIN_TRACK_VIEWS":              "instance",
	"SITEBIN_VIEW_ACCESS":              "instance",
	"SITEBIN_VIEW_DOMAIN":              "instance",
	"SITEBIN_WEBDAV_ENABLED":           "instance",
	"SITEBIN_ZONE_NAMES_PER_HOUR":      "instance",
}

// nodeLocalVars lists every SITEBIN_* name that may differ between members:
// where this node keeps its data and listens, what it reaches on its own
// host, and its own cluster settings. They never enter a fingerprint.
var nodeLocalVars = []string{
	"SITEBIN_DATA_DIR",
	"SITEBIN_PUBLIC_ADDR",
	"SITEBIN_INTERNAL_ADDR",
	"SITEBIN_CLUSTER_ADDRESS",
	"SITEBIN_CLUSTER_DATABASE_REPLICAS",
	"SITEBIN_CLUSTER_HEALTH_LISTEN",
	"SITEBIN_CLUSTER_JOIN",
	"SITEBIN_CLUSTER_JOIN_TOKEN",
	"SITEBIN_CLUSTER_JOIN_TOKEN_FILE",
	"SITEBIN_CLUSTER_LISTEN",
	"SITEBIN_CLUSTER_NAME",
	"SITEBIN_CLUSTER_STALE_AFTER",
	"SITEBIN_CLUSTER_STOP_GRACE",
	"SITEBIN_CLUSTER_TEST_HOLD",
	"SITEBIN_PROXY_FROM",
	"SITEBIN_HTTP3",
	"SITEBIN_FTP_ADDR",
	"SITEBIN_FTP_PASV_PORT_MIN",
	"SITEBIN_FTP_PASV_PORT_MAX",
	"SITEBIN_FTP_PUBLIC_HOST",
	"SITEBIN_SNAPSHOTS_AGENT",
	"SITEBIN_STORAGE_TOKEN",
	"SITEBIN_CONTAINERS_DOCKER_HOST",
	"SITEBIN_CONTAINERS_DATA_MOUNT",
	"SITEBIN_CONTAINERS_SELF",
	"SITEBIN_ANALYTICS_GEOIP",
	"SITEBIN_LICENSE_REFRESH",
}

// contentVars name a file whose content counts, not its path. Every _FILE
// name does too (countsContent).
var contentVars = map[string]bool{
	"SITEBIN_FTP_TLS_CERT": true,
	"SITEBIN_FTP_TLS_KEY":  true,
	"SITEBIN_ACME_CA_ROOT": true,
}

// countsContent reports whether the variable name names a file whose
// content counts.
func countsContent(name string) bool {
	return contentVars[name] || strings.HasSuffix(name, "_FILE")
}

// unreadableDigest stands for a file that cannot be read: never a content.
const unreadableDigest = "unreadable"

// ConfigFingerprint computes the fingerprint of the configuration getenv
// holds, keyed by clusterID. Every group is present, its variables or none.
// A variable counts only when it is set to something but blanks; X and
// X_FILE are one entry, named X; a file counts by its content, read with
// readFile, and one that cannot be read by the word "unreadable". Values
// enter only as their SHA-256, and leave only inside the keyed digest.
func ConfigFingerprint(clusterID string, getenv func(string) string, readFile func(string) ([]byte, error)) Fingerprint {
	lines := map[string][]string{}
	for name, group := range writerVars {
		if base, ok := strings.CutSuffix(name, "_FILE"); ok {
			if _, paired := writerVars[base]; paired {
				continue // counted with its X
			}
		}
		var parts []string
		if d, ok := valueDigest(name, getenv, readFile); ok {
			parts = append(parts, d)
		}
		if _, paired := writerVars[name+"_FILE"]; paired {
			if d, ok := valueDigest(name+"_FILE", getenv, readFile); ok {
				parts = append(parts, d)
			}
		}
		if len(parts) > 0 {
			// Both set is a third value: neither alone, so it shows.
			lines[group] = append(lines[group], name+"="+strings.Join(parts, "+")+"\n")
		}
	}
	f := make(Fingerprint, len(fingerprintGroups))
	for _, group := range fingerprintGroups {
		ls := lines[group]
		sort.Strings(ls)
		mac := hmac.New(sha256.New, []byte(clusterID))
		mac.Write([]byte(strings.Join(ls, "")))
		f[group] = hex.EncodeToString(mac.Sum(nil))[:32]
	}
	return f
}

// valueDigest is the hex SHA-256 of the variable's value, or of the content
// of the file it names; ok is false when it is not set.
func valueDigest(name string, getenv func(string) string, readFile func(string) ([]byte, error)) (string, bool) {
	v := getenv(name)
	if strings.TrimSpace(v) == "" {
		return "", false
	}
	b := []byte(v)
	if countsContent(name) {
		var err error
		if b, err = readFile(strings.TrimSpace(v)); err != nil {
			return unreadableDigest, true
		}
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), true
}

// Differs lists, sorted, the groups whose digest differs between f and g or
// that only one of them holds; nil when they are equal.
func (f Fingerprint) Differs(g Fingerprint) []string {
	var out []string
	for k, v := range f {
		if w, ok := g[k]; !ok || w != v {
			out = append(out, k)
		}
	}
	for k := range g {
		if _, ok := f[k]; !ok {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

var (
	groupPattern  = regexp.MustCompile(`^[a-z]{1,32}$`)
	digestPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// maxGroups bounds the groups a peer's fingerprint may carry: this
// release's, and room for another release's.
const maxGroups = 32

// validFingerprint checks a fingerprint a peer sent by its shape only: group
// names and digests, never a value.
func validFingerprint(f Fingerprint) bool {
	if len(f) > maxGroups {
		return false
	}
	for k, v := range f {
		if !groupPattern.MatchString(k) || !digestPattern.MatchString(v) {
			return false
		}
	}
	return true
}
