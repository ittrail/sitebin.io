package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load(env(map[string]string{
		"SITEBIN_BASE_DOMAIN": "sitebin.example",
		"SITEBIN_HTTP_ONLY":   "true",
	}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.BaseDomain != "sitebin.example" {
		t.Errorf("BaseDomain = %q", cfg.BaseDomain)
	}
	if cfg.DataDir != "/data" {
		t.Errorf("DataDir = %q", cfg.DataDir)
	}
	if cfg.MaxSiteBytes != 104857600 {
		t.Errorf("MaxSiteBytes = %d", cfg.MaxSiteBytes)
	}
	if cfg.MaxFiles != 1000 {
		t.Errorf("MaxFiles = %d", cfg.MaxFiles)
	}
	if cfg.MaxExpiryDays != 0 {
		t.Errorf("MaxExpiryDays = %d", cfg.MaxExpiryDays)
	}
	if !cfg.WebDAVAllowed {
		t.Error("WebDAVAllowed should default true")
	}
	if !cfg.MCPEnabled {
		t.Error("MCPEnabled should default true")
	}
	if cfg.ReadOnly {
		t.Error("ReadOnly should default false")
	}
	if cfg.PublicAddr != ":8080" || cfg.InternalAddr != ":9000" {
		t.Errorf("addrs = %q %q", cfg.PublicAddr, cfg.InternalAddr)
	}
	if cfg.RateCreatePerHour != 30 || cfg.RateCreateBurst != 10 || cfg.RateAuthPer5Min != 10 {
		t.Errorf("rates = %d %d %d", cfg.RateCreatePerHour, cfg.RateCreateBurst, cfg.RateAuthPer5Min)
	}
	if cfg.CleanupInterval != 10*time.Minute {
		t.Errorf("CleanupInterval = %v", cfg.CleanupInterval)
	}
}

func TestLoadOverrides(t *testing.T) {
	cfg, err := Load(env(map[string]string{
		"SITEBIN_BASE_DOMAIN":          "Sitebin.Example.COM.",
		"SITEBIN_DATA_DIR":             "/srv/data",
		"SITEBIN_DNS_PROVIDER":         "cloudflare",
		"SITEBIN_DNS_TOKEN":            "tok",
		"SITEBIN_ACME_EMAIL":           "ops@example.com",
		"SITEBIN_MAX_SITE_BYTES":       "1048576",
		"SITEBIN_MAX_FILES":            "5",
		"SITEBIN_MAX_EXPIRY_DAYS":      "30",
		"SITEBIN_WEBDAV_ENABLED":       "false",
		"SITEBIN_MCP_ENABLED":          "false",
		"SITEBIN_READONLY":             "true",
		"SITEBIN_RATE_CREATE_PER_HOUR": "60",
		"SITEBIN_RATE_CREATE_BURST":    "20",
		"SITEBIN_RATE_AUTH_PER_5MIN":   "3",
		"SITEBIN_CLEANUP_INTERVAL":     "1m",
	}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.BaseDomain != "sitebin.example.com" {
		t.Errorf("BaseDomain not normalized: %q", cfg.BaseDomain)
	}
	if cfg.DataDir != "/srv/data" || cfg.DNSProvider != "cloudflare" || cfg.DNSToken != "tok" {
		t.Error("string overrides not applied")
	}
	if cfg.MaxSiteBytes != 1048576 || cfg.MaxFiles != 5 || cfg.MaxExpiryDays != 30 {
		t.Error("numeric overrides not applied")
	}
	if cfg.WebDAVAllowed || !cfg.ReadOnly || cfg.MCPEnabled {
		t.Error("bool overrides not applied")
	}
	if cfg.RateCreatePerHour != 60 || cfg.RateCreateBurst != 20 || cfg.RateAuthPer5Min != 3 {
		t.Error("rate overrides not applied")
	}
	if cfg.CleanupInterval != time.Minute {
		t.Errorf("CleanupInterval = %v", cfg.CleanupInterval)
	}
}

func TestLoadRequiresBaseDomain(t *testing.T) {
	_, err := Load(env(map[string]string{}))
	if err == nil || !strings.Contains(err.Error(), "SITEBIN_BASE_DOMAIN") {
		t.Fatalf("expected base-domain error, got %v", err)
	}
}

func TestLoadRequiresTLSConfigUnlessHTTPOnly(t *testing.T) {
	_, err := Load(env(map[string]string{"SITEBIN_BASE_DOMAIN": "s.example"}))
	if err == nil || !strings.Contains(err.Error(), "SITEBIN_DNS_PROVIDER") {
		t.Fatalf("expected TLS config error, got %v", err)
	}
	// TLS snippet is an accepted alternative.
	if _, err := Load(env(map[string]string{
		"SITEBIN_BASE_DOMAIN": "s.example",
		"SITEBIN_TLS_SNIPPET": "dns netcup { customer_number 1 }",
	})); err != nil {
		t.Fatalf("snippet should satisfy TLS requirement: %v", err)
	}
}

func TestLoadRejectsUnknownProvider(t *testing.T) {
	_, err := Load(env(map[string]string{
		"SITEBIN_BASE_DOMAIN":  "s.example",
		"SITEBIN_DNS_PROVIDER": "route53",
		"SITEBIN_DNS_TOKEN":    "x",
	}))
	if err == nil || !strings.Contains(err.Error(), "route53") {
		t.Fatalf("expected unknown-provider error, got %v", err)
	}
}

func TestLoadRejectsBadInt(t *testing.T) {
	_, err := Load(env(map[string]string{
		"SITEBIN_BASE_DOMAIN":    "s.example",
		"SITEBIN_HTTP_ONLY":      "1",
		"SITEBIN_MAX_SITE_BYTES": "lots",
	}))
	if err == nil || !strings.Contains(err.Error(), "SITEBIN_MAX_SITE_BYTES") {
		t.Fatalf("expected int parse error, got %v", err)
	}
}

func TestViewAccessDefaultSubdomain(t *testing.T) {
	cfg, err := Load(env(map[string]string{"SITEBIN_BASE_DOMAIN": "s.example", "SITEBIN_HTTP_ONLY": "true"}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ViewAccess != ViewSubdomain || !cfg.SubdomainViews() || cfg.PathViews() {
		t.Errorf("default view access = %q", cfg.ViewAccess)
	}
	if got := cfg.ViewURL("aaaaaaaaaaaaaaaaaaaaaaaaaa"); got != "http://aaaaaaaaaaaaaaaaaaaaaaaaaa.s.example" {
		t.Errorf("subdomain view url = %q", got)
	}
}

func TestViewAccessPath(t *testing.T) {
	cfg, err := Load(env(map[string]string{
		"SITEBIN_BASE_DOMAIN": "s.example", "SITEBIN_HTTP_ONLY": "true",
		"SITEBIN_VIEW_ACCESS": "path",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SubdomainViews() || !cfg.PathViews() {
		t.Errorf("path mode flags wrong: sub=%v path=%v", cfg.SubdomainViews(), cfg.PathViews())
	}
	if got := cfg.ViewURL("aaaaaaaaaaaaaaaaaaaaaaaaaa"); got != "http://s.example/v/aaaaaaaaaaaaaaaaaaaaaaaaaa/" {
		t.Errorf("path view url = %q", got)
	}
}

func TestViewAccessBoth(t *testing.T) {
	cfg, err := Load(env(map[string]string{
		"SITEBIN_BASE_DOMAIN": "s.example", "SITEBIN_HTTP_ONLY": "true",
		"SITEBIN_VIEW_ACCESS": "both",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.SubdomainViews() || !cfg.PathViews() {
		t.Error("both mode should enable subdomain and path")
	}
}

func TestViewAccessInvalid(t *testing.T) {
	_, err := Load(env(map[string]string{
		"SITEBIN_BASE_DOMAIN": "s.example", "SITEBIN_HTTP_ONLY": "true",
		"SITEBIN_VIEW_ACCESS": "wat",
	}))
	if err == nil || !strings.Contains(err.Error(), "SITEBIN_VIEW_ACCESS") {
		t.Fatalf("expected view-access error, got %v", err)
	}
}

func TestPathModeNeedsNoDNSChallenge(t *testing.T) {
	// path-only mode over HTTPS needs no wildcard cert, so no DNS provider.
	cfg, err := Load(env(map[string]string{
		"SITEBIN_BASE_DOMAIN": "s.example",
		"SITEBIN_VIEW_ACCESS": "path",
	}))
	if err != nil {
		t.Fatalf("path-only HTTPS should not require DNS provider: %v", err)
	}
	if cfg.SubdomainViews() {
		t.Error("path-only should not enable subdomains")
	}
}

func TestSubdomainModeStillNeedsDNSChallenge(t *testing.T) {
	_, err := Load(env(map[string]string{
		"SITEBIN_BASE_DOMAIN": "s.example",
		"SITEBIN_VIEW_ACCESS": "both",
	}))
	if err == nil || !strings.Contains(err.Error(), "SITEBIN_DNS_PROVIDER") {
		t.Fatalf("both mode still needs the wildcard cert, got %v", err)
	}
}

func TestBaseDomainPortStripped(t *testing.T) {
	cfg, err := Load(env(map[string]string{
		"SITEBIN_BASE_DOMAIN": "sitebin.localtest.me:8085",
		"SITEBIN_HTTP_ONLY":   "yes",
	}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.BaseDomain != "sitebin.localtest.me" {
		t.Errorf("BaseDomain = %q", cfg.BaseDomain)
	}
	if cfg.PublicPort != 8085 {
		t.Errorf("PublicPort = %d", cfg.PublicPort)
	}
}

func TestEmbedOrigins(t *testing.T) {
	cfg, err := Load(env(map[string]string{
		"SITEBIN_BASE_DOMAIN":   "sitebin.example",
		"SITEBIN_HTTP_ONLY":     "true",
		"SITEBIN_EMBED_ORIGINS": " https://Sitebin.io ,https://www.sitebin.io,",
	}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := []string{"https://sitebin.io", "https://www.sitebin.io"}
	if len(cfg.EmbedOrigins) != len(want) {
		t.Fatalf("EmbedOrigins = %v, want %v", cfg.EmbedOrigins, want)
	}
	for i := range want {
		if cfg.EmbedOrigins[i] != want[i] {
			t.Fatalf("EmbedOrigins = %v, want %v", cfg.EmbedOrigins, want)
		}
	}
}

func TestEmbedOriginsWildcard(t *testing.T) {
	cfg, err := Load(env(map[string]string{
		"SITEBIN_BASE_DOMAIN":   "sitebin.example",
		"SITEBIN_HTTP_ONLY":     "true",
		"SITEBIN_EMBED_ORIGINS": "*",
	}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.EmbedOrigins) != 1 || cfg.EmbedOrigins[0] != "*" {
		t.Fatalf("EmbedOrigins = %v, want [*]", cfg.EmbedOrigins)
	}
}

func TestEmbedOriginsInvalid(t *testing.T) {
	for _, bad := range []string{"sitebin.io", "ftp://x.io", "https://x.io/path"} {
		_, err := Load(env(map[string]string{
			"SITEBIN_BASE_DOMAIN":   "sitebin.example",
			"SITEBIN_HTTP_ONLY":     "true",
			"SITEBIN_EMBED_ORIGINS": bad,
		}))
		if err == nil || !strings.Contains(err.Error(), "SITEBIN_EMBED_ORIGINS") {
			t.Errorf("%q: err = %v, want SITEBIN_EMBED_ORIGINS error", bad, err)
		}
	}
}

func TestEmbedOriginsUnset(t *testing.T) {
	cfg, err := Load(env(map[string]string{
		"SITEBIN_BASE_DOMAIN": "sitebin.example",
		"SITEBIN_HTTP_ONLY":   "true",
	}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.EmbedOrigins != nil {
		t.Fatalf("EmbedOrigins = %v, want nil", cfg.EmbedOrigins)
	}
}

func TestViewDomainDefaultsToBaseDomain(t *testing.T) {
	cfg, err := Load(func(k string) string {
		return map[string]string{"SITEBIN_BASE_DOMAIN": "sitebin.example", "SITEBIN_HTTP_ONLY": "true"}[k]
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ViewDomain != cfg.BaseDomain {
		t.Fatalf("ViewDomain = %q, want it to default to BaseDomain %q", cfg.ViewDomain, cfg.BaseDomain)
	}
}

// Path views serve from the main domain; combined with a separate view domain
// that would put uploaded HTML straight back onto the app's origin.
func TestViewDomainRefusesPathViews(t *testing.T) {
	_, err := Load(func(k string) string {
		return map[string]string{
			"SITEBIN_BASE_DOMAIN": "app.sitebin.io",
			"SITEBIN_VIEW_DOMAIN": "sitebin.app",
			"SITEBIN_VIEW_ACCESS": "both",
			"SITEBIN_HTTP_ONLY":   "true",
		}[k]
	})
	if err == nil || !strings.Contains(err.Error(), "pick one") {
		t.Fatalf("expected the contradiction to be refused, got %v", err)
	}
}

func TestViewURLUsesTheViewDomain(t *testing.T) {
	cfg, err := Load(func(k string) string {
		return map[string]string{
			"SITEBIN_BASE_DOMAIN": "app.sitebin.io",
			"SITEBIN_VIEW_DOMAIN": "sitebin.app",
			"SITEBIN_HTTP_ONLY":   "true",
		}[k]
	})
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.ViewURL("abcdefghijklmnopqrstuvwxyz")
	if !strings.Contains(got, "abcdefghijklmnopqrstuvwxyz.sitebin.app") {
		t.Errorf("ViewURL = %q, want it on the view domain", got)
	}
	if !strings.Contains(cfg.EditURL("x"), "app.sitebin.io") {
		t.Error("the edit page is app UI and must stay on the main domain")
	}
}

func TestDomainVerificationSetting(t *testing.T) {
	base := map[string]string{"SITEBIN_BASE_DOMAIN": "sitebin.example", "SITEBIN_HTTP_ONLY": "true"}
	cfg, err := Load(env(base))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DomainVerification != DomainVerifyDNS {
		t.Errorf("default = %q, want dns: ownership is proven unless an operator opts out", cfg.DomainVerification)
	}
	base["SITEBIN_DOMAIN_VERIFICATION"] = "OFF"
	if cfg, err := Load(env(base)); err != nil || cfg.DomainVerification != DomainVerifyOff {
		t.Errorf("off: %q %v", cfg.DomainVerification, err)
	}
	base["SITEBIN_DOMAIN_VERIFICATION"] = "sometimes"
	if _, err := Load(env(base)); err == nil || !strings.Contains(err.Error(), "SITEBIN_DOMAIN_VERIFICATION") {
		t.Errorf("an unknown value must be refused: %v", err)
	}
}

func TestOperatorDomains(t *testing.T) {
	base := map[string]string{"SITEBIN_BASE_DOMAIN": "app.example.com", "SITEBIN_VIEW_DOMAIN": "sites.example", "SITEBIN_HTTP_ONLY": "true"}
	with := func(v string) map[string]string {
		m := map[string]string{"SITEBIN_OPERATOR_DOMAINS": v}
		for k, x := range base {
			m[k] = x
		}
		return m
	}
	cfg, err := Load(env(with(" *.App.Example.net , apps.example.org ,")))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.OperatorDomains) != 2 || cfg.OperatorDomains[0] != "app.example.net" || cfg.OperatorDomains[1] != "apps.example.org" {
		t.Errorf("OperatorDomains = %v", cfg.OperatorDomains)
	}
	for _, bad := range []string{"localhost", "bad_zone.example", "example.com", "sites.example", "x.sites.example"} {
		if _, err := Load(env(with(bad))); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	cfg, _ = Load(env(base))
	if len(cfg.OperatorDomains) != 0 {
		t.Errorf("default = %v", cfg.OperatorDomains)
	}
}

func TestZoneNamesPerHour(t *testing.T) {
	base := map[string]string{"SITEBIN_BASE_DOMAIN": "app.example.com", "SITEBIN_HTTP_ONLY": "true"}
	cfg, err := Load(env(base))
	if err != nil || cfg.ZoneNamesPerHour != 50 {
		t.Errorf("default = %d, %v; want 50", cfg.ZoneNamesPerHour, err)
	}
	for v, want := range map[string]int{"0": 0, "200": 200} {
		m := map[string]string{"SITEBIN_ZONE_NAMES_PER_HOUR": v}
		for k, x := range base {
			m[k] = x
		}
		if cfg, err := Load(env(m)); err != nil || cfg.ZoneNamesPerHour != want {
			t.Errorf("%s = %d, %v", v, cfg.ZoneNamesPerHour, err)
		}
	}
	for _, bad := range []string{"-1", "many"} {
		m := map[string]string{"SITEBIN_ZONE_NAMES_PER_HOUR": bad}
		for k, x := range base {
			m[k] = x
		}
		if _, err := Load(env(m)); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func formsBase() map[string]string {
	return map[string]string{"SITEBIN_BASE_DOMAIN": "sitebin.example", "SITEBIN_HTTP_ONLY": "true"}
}

func TestFormsOffByDefault(t *testing.T) {
	cfg, err := Load(env(formsBase()))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.FormsSMTP != nil {
		t.Errorf("FormsSMTP = %+v, want nil: forms are off until SITEBIN_FORMS_SMTP_HOST is set", cfg.FormsSMTP)
	}
	if cfg.FormsMaxPerSite != nil {
		t.Errorf("FormsMaxPerSite = %d, want unset", *cfg.FormsMaxPerSite)
	}
	if cfg.FormsMaxFiles != 5 || cfg.FormsMaxFileBytes != 2097152 || cfg.FormsPerIPHour != 10 || cfg.FormsPerFormHour != 60 {
		t.Errorf("defaults = files %d, bytes %d, ip %d, form %d", cfg.FormsMaxFiles, cfg.FormsMaxFileBytes, cfg.FormsPerIPHour, cfg.FormsPerFormHour)
	}
}

func TestFormsSMTPFullySet(t *testing.T) {
	vars := formsBase()
	for k, v := range map[string]string{
		"SITEBIN_FORMS_SMTP_HOST":      "smtp.example.com",
		"SITEBIN_FORMS_SMTP_PORT":      "465",
		"SITEBIN_FORMS_SMTP_USER":      "u",
		"SITEBIN_FORMS_SMTP_PASS":      "p",
		"SITEBIN_FORMS_SMTP_FROM":      "forms@example.com",
		"SITEBIN_FORMS_SMTP_TLS":       "true",
		"SITEBIN_FORMS_MAX_PER_SITE":   "0",
		"SITEBIN_FORMS_MAX_FILES":      "0",
		"SITEBIN_FORMS_MAX_FILE_BYTES": "1000",
		"SITEBIN_FORMS_PER_IP_HOUR":    "3",
		"SITEBIN_FORMS_PER_FORM_HOUR":  "4",
	} {
		vars[k] = v
	}
	cfg, err := Load(env(vars))
	if err != nil {
		t.Fatal(err)
	}
	want := FormsSMTP{Host: "smtp.example.com", Port: 465, User: "u", Pass: "p", From: "forms@example.com", TLS: true}
	if cfg.FormsSMTP == nil || *cfg.FormsSMTP != want {
		t.Errorf("FormsSMTP = %+v, want %+v", cfg.FormsSMTP, want)
	}
	// An explicit 0 is a decision ("no forms here"), not "unset".
	if cfg.FormsMaxPerSite == nil || *cfg.FormsMaxPerSite != 0 {
		t.Errorf("FormsMaxPerSite = %v, want an explicit 0", cfg.FormsMaxPerSite)
	}
	if cfg.FormsMaxFiles != 0 || cfg.FormsMaxFileBytes != 1000 || cfg.FormsPerIPHour != 3 || cfg.FormsPerFormHour != 4 {
		t.Errorf("limits = %d %d %d %d", cfg.FormsMaxFiles, cfg.FormsMaxFileBytes, cfg.FormsPerIPHour, cfg.FormsPerFormHour)
	}
}

func TestFormWebhookSettings(t *testing.T) {
	cfg, err := Load(env(formsBase()))
	if err != nil || !cfg.FormsWebhooks || cfg.FormsWebhookBlock != nil {
		t.Errorf("defaults = %v %v, %v; want on, with no extra range", cfg.FormsWebhooks, cfg.FormsWebhookBlock, err)
	}
	vars := formsBase()
	vars["SITEBIN_FORMS_WEBHOOKS"] = "false"
	vars["SITEBIN_FORMS_WEBHOOK_BLOCK"] = " 192.31.196.0/24, 192.52.193.7 ,2620:4f:8000::/48,2620:4f:8000::1,"
	if cfg, err = Load(env(vars)); err != nil || cfg.FormsWebhooks {
		t.Fatalf("webhooks = %v, %v; want off", cfg.FormsWebhooks, err)
	}
	if got := fmt.Sprint(cfg.FormsWebhookBlock); got != "[192.31.196.0/24 192.52.193.7/32 2620:4f:8000::/48 2620:4f:8000::1/128]" {
		t.Errorf("ranges = %s", got)
	}
	// A typo must not leave a network open that the operator meant to close.
	for _, bad := range []string{"192.31.196.0/33", "192.31.196", "intranet", "192.31.196.0-192.31.196.9", "fe80::1%eth0", "::ffff:192.31.196.0/120"} {
		vars["SITEBIN_FORMS_WEBHOOK_BLOCK"] = bad
		if _, err := Load(env(vars)); err == nil || !strings.Contains(err.Error(), "SITEBIN_FORMS_WEBHOOK_BLOCK") {
			t.Errorf("%q: %v, want a refusal naming the variable", bad, err)
		}
	}
	// The address of a network without its size would close one address, which
	// nobody has, and leave the network open.
	for bad, hint := range map[string]string{"192.31.196.0": "192.31.196.0/24", "10.0.0.0": "10.0.0.0/24", "2620:4f:8000::": "2620:4f:8000::/64"} {
		vars["SITEBIN_FORMS_WEBHOOK_BLOCK"] = "192.52.193.0/24," + bad
		if _, err := Load(env(vars)); err == nil || !strings.Contains(err.Error(), hint) {
			t.Errorf("%q: %v, want a refusal that shows %s", bad, err, hint)
		}
	}
	vars["SITEBIN_FORMS_WEBHOOK_BLOCK"] = "192.31.196.0/32"
	if cfg, err = Load(env(vars)); err != nil || len(cfg.FormsWebhookBlock) != 1 {
		t.Errorf("one address written as a range = %v, %v", cfg.FormsWebhookBlock, err)
	}
	vars = formsBase()
	vars["SITEBIN_FORMS_WEBHOOKS"] = "perhaps"
	if _, err := Load(env(vars)); err == nil {
		t.Error("SITEBIN_FORMS_WEBHOOKS=perhaps was accepted")
	}
}

func TestUnknownFormWebhookVars(t *testing.T) {
	got := UnknownFormWebhookVars([]string{"PATH=/bin", "SITEBIN_FORMS_WEBHOOKS=true", "SITEBIN_FORMS_WEBHOOK_BLOCK=192.31.196.0/24", "SITEBIN_FORMS_SMTP_HOST=x",
		"SITEBIN_FORMS_WEBHOOKS_BLOCK=192.31.196.0/24", "SITEBIN_FORMS_WEBHOOK=false"})
	if fmt.Sprint(got) != "[SITEBIN_FORMS_WEBHOOKS_BLOCK SITEBIN_FORMS_WEBHOOK]" {
		t.Errorf("unknown = %v", got)
	}
}

func TestFormsSMTPDefaults(t *testing.T) {
	vars := formsBase()
	vars["SITEBIN_FORMS_SMTP_HOST"] = "smtp.example.com"
	vars["SITEBIN_FORMS_SMTP_FROM"] = "forms@example.com"
	cfg, err := Load(env(vars))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.FormsSMTP.Port != 587 || cfg.FormsSMTP.TLS {
		t.Errorf("port %d tls %v, want 587 and STARTTLS", cfg.FormsSMTP.Port, cfg.FormsSMTP.TLS)
	}
}

func TestFormsConfigRefusals(t *testing.T) {
	withHost := func(extra map[string]string) map[string]string {
		m := map[string]string{"SITEBIN_FORMS_SMTP_HOST": "smtp.example.com", "SITEBIN_FORMS_SMTP_FROM": "forms@example.com"}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	cases := map[string]map[string]string{
		"from missing":           {"SITEBIN_FORMS_SMTP_HOST": "smtp.example.com"},
		"from with display name": withHost(map[string]string{"SITEBIN_FORMS_SMTP_FROM": "Forms <forms@example.com>"}),
		"from in angle brackets": withHost(map[string]string{"SITEBIN_FORMS_SMTP_FROM": "<forms@example.com>"}),
		"from not an address":    withHost(map[string]string{"SITEBIN_FORMS_SMTP_FROM": "forms"}),
		"port out of range":      withHost(map[string]string{"SITEBIN_FORMS_SMTP_PORT": "99999"}),
		"tls not a bool":         withHost(map[string]string{"SITEBIN_FORMS_SMTP_TLS": "maybe"}),
		"negative per-site":      {"SITEBIN_FORMS_MAX_PER_SITE": "-1"},
		"per-site not a number":  {"SITEBIN_FORMS_MAX_PER_SITE": "ten"},
		"negative max files":     {"SITEBIN_FORMS_MAX_FILES": "-1"},
		"zero file bytes":        {"SITEBIN_FORMS_MAX_FILE_BYTES": "0"},
		"zero per-ip":            {"SITEBIN_FORMS_PER_IP_HOUR": "0"},
		"zero per-form":          {"SITEBIN_FORMS_PER_FORM_HOUR": "0"},
	}
	for name, extra := range cases {
		vars := formsBase()
		for k, v := range extra {
			vars[k] = v
		}
		if _, err := Load(env(vars)); err == nil {
			t.Errorf("%s: accepted, want a startup error", name)
		}
	}
}

func TestFilesURLIsTheUploadRouteOnTheMainDomain(t *testing.T) {
	cfg, err := Load(env(map[string]string{
		"SITEBIN_BASE_DOMAIN": "app.sitebin.io",
		"SITEBIN_VIEW_DOMAIN": "sitebin.app",
		"SITEBIN_HTTP_ONLY":   "true",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.FilesURL("e1"); !strings.HasSuffix(got, "://app.sitebin.io/api/sites/e1/files") {
		t.Errorf("FilesURL = %q", got)
	}
}

func TestAbuseAlertsTo(t *testing.T) {
	load := func(vars map[string]string) (Config, error) {
		vars["SITEBIN_BASE_DOMAIN"] = "sitebin.example"
		vars["SITEBIN_HTTP_ONLY"] = "true"
		return Load(func(k string) string { return vars[k] })
	}
	cfg, err := load(map[string]string{"SITEBIN_ABUSE_ALERTS_TO": " Office@IT-Trail.example , abuse@sitebin.example "})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(cfg.AbuseAlertsTo, ",") != "office@it-trail.example,abuse@sitebin.example" {
		t.Errorf("AbuseAlertsTo = %v", cfg.AbuseAlertsTo)
	}
	// unset: the admin accounts, whatever else they hold
	cfg, err = load(map[string]string{"SITEBIN_ADMIN_ACCOUNTS": "owner@example.com, not an address"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(cfg.AbuseAlertsTo, ",") != "owner@example.com" {
		t.Errorf("default = %v", cfg.AbuseAlertsTo)
	}
	if cfg, _ := load(map[string]string{}); len(cfg.AbuseAlertsTo) != 0 {
		t.Errorf("nobody configured: %v", cfg.AbuseAlertsTo)
	}
	for _, bad := range []string{"Office <office@x.example>", "not-an-address", "a@x.example, b"} {
		if _, err := load(map[string]string{"SITEBIN_ABUSE_ALERTS_TO": bad}); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// SITEBIN_LOCK_RETENTION_DAYS: 180 by default, 0 keeps locked sites
// forever, a negative or unparsable value refuses to start.
func TestLockRetention(t *testing.T) {
	base := map[string]string{"SITEBIN_BASE_DOMAIN": "sitebin.example", "SITEBIN_HTTP_ONLY": "true"}
	load := func(v string) (Config, error) {
		m := map[string]string{}
		for k, x := range base {
			m[k] = x
		}
		if v != "" {
			m["SITEBIN_LOCK_RETENTION_DAYS"] = v
		}
		return Load(env(m))
	}
	for v, want := range map[string]time.Duration{"": 180 * 24 * time.Hour, "30": 30 * 24 * time.Hour, "0": 0, " 365 ": 365 * 24 * time.Hour, "36500": 36500 * 24 * time.Hour} {
		cfg, err := load(v)
		if err != nil || cfg.LockRetention != want {
			t.Errorf("%q: %v, %v; want %v", v, cfg.LockRetention, err, want)
		}
	}
	// 213503 days overflows a time.Duration to about 13 minutes: it must be
	// refused, never turned into "purge everything now".
	for _, v := range []string{"-1", "half a year", "1.5", "36501", "213503"} {
		if _, err := load(v); err == nil || !strings.Contains(err.Error(), "SITEBIN_LOCK_RETENTION_DAYS") {
			t.Errorf("%q: err = %v", v, err)
		}
	}
}

func sessEnv(extra map[string]string) func(string) string {
	m := map[string]string{"SITEBIN_BASE_DOMAIN": "sitebin.example", "SITEBIN_HTTP_ONLY": "true"}
	for k, v := range extra {
		m[k] = v
	}
	return env(m)
}

func TestSessionOrigins(t *testing.T) {
	cfg, err := Load(sessEnv(map[string]string{
		"SITEBIN_EMBED_ORIGINS":   "https://sitebin.io,https://www.sitebin.io",
		"SITEBIN_SESSION_ORIGINS": " https://Sitebin.io ,https://www.sitebin.io,",
	}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := strings.Join(cfg.SessionOrigins, " "); got != "https://sitebin.io https://www.sitebin.io" {
		t.Fatalf("SessionOrigins = %v", cfg.SessionOrigins)
	}

	// http:// only with SITEBIN_HTTP_ONLY.
	_, err = Load(env(map[string]string{
		"SITEBIN_BASE_DOMAIN": "sitebin.example", "SITEBIN_HTTP_ONLY": "false",
		"SITEBIN_EMBED_ORIGINS": "*", "SITEBIN_SESSION_ORIGINS": "http://x.example",
	}))
	if err == nil || !strings.Contains(err.Error(), `SITEBIN_SESSION_ORIGINS: "http://x.example" is not an origin (want https://host[:port])`) {
		t.Errorf("http without HTTP_ONLY: err = %v", err)
	}
	cfg, err = Load(sessEnv(map[string]string{"SITEBIN_EMBED_ORIGINS": "*", "SITEBIN_SESSION_ORIGINS": "http://x.example"}))
	if err != nil || len(cfg.SessionOrigins) != 1 {
		t.Errorf("http with HTTP_ONLY: %v %v", cfg.SessionOrigins, err)
	}

	for _, bad := range []string{"*", "https://a.example/path", "ftp://a.example", "a.example", "https://a.example?x=1"} {
		_, err := Load(sessEnv(map[string]string{"SITEBIN_EMBED_ORIGINS": "*", "SITEBIN_SESSION_ORIGINS": bad}))
		if err == nil || !strings.Contains(err.Error(), "SITEBIN_SESSION_ORIGINS: ") || !strings.Contains(err.Error(), "is not an origin (want https://host[:port])") {
			t.Errorf("%q: err = %v", bad, err)
		}
	}

	_, err = Load(sessEnv(map[string]string{
		"SITEBIN_EMBED_ORIGINS":   "https://a.example",
		"SITEBIN_SESSION_ORIGINS": "https://b.example",
	}))
	if err == nil || !strings.Contains(err.Error(), `SITEBIN_SESSION_ORIGINS: "https://b.example" is not in SITEBIN_EMBED_ORIGINS`) {
		t.Errorf("not embedded: err = %v", err)
	}
	_, err = Load(sessEnv(map[string]string{"SITEBIN_SESSION_ORIGINS": "https://b.example"}))
	if err == nil || !strings.Contains(err.Error(), "is not in SITEBIN_EMBED_ORIGINS") {
		t.Errorf("no embed origins: err = %v", err)
	}
	cfg, err = Load(sessEnv(map[string]string{"SITEBIN_EMBED_ORIGINS": "*", "SITEBIN_SESSION_ORIGINS": "https://anything.example"}))
	if err != nil || len(cfg.SessionOrigins) != 1 {
		t.Errorf("wildcard embed: %v %v", cfg.SessionOrigins, err)
	}
}

func TestGitSettings(t *testing.T) {
	base := map[string]string{"SITEBIN_BASE_DOMAIN": "sitebin.example", "SITEBIN_HTTP_ONLY": "true"}
	cfg, err := Load(env(base))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.GitEnabled || cfg.GitMaxPushBytes != 536870912 || cfg.GitMaxProcesses != 4 || cfg.GitOAuthClientID != "" {
		t.Errorf("defaults = %v %d %d %q", cfg.GitEnabled, cfg.GitMaxPushBytes, cfg.GitMaxProcesses, cfg.GitOAuthClientID)
	}
	for _, name := range []string{"SITEBIN_GIT_MAX_PUSH_BYTES", "SITEBIN_GIT_MAX_PROCESSES"} {
		for _, bad := range []string{"0", "-1", "x"} {
			m := map[string]string{name: bad}
			for k, v := range base {
				m[k] = v
			}
			if _, err := Load(env(m)); err == nil {
				t.Errorf("%s=%q should be a startup error", name, bad)
			}
		}
	}
	m := map[string]string{"SITEBIN_GIT_ENABLED": "false", "SITEBIN_GIT_OAUTH_CLIENT_ID": " cli ", "SITEBIN_GIT_MAX_PROCESSES": "2"}
	for k, v := range base {
		m[k] = v
	}
	cfg, err = Load(env(m))
	if err != nil || cfg.GitEnabled || cfg.GitOAuthClientID != "cli" || cfg.GitMaxProcesses != 2 {
		t.Errorf("overrides = %+v, %v", cfg, err)
	}
}

func TestConfigAnalyticsDefaults(t *testing.T) {
	cfg, err := Load(env(map[string]string{
		"SITEBIN_BASE_DOMAIN": "sitebin.example",
		"SITEBIN_HTTP_ONLY":   "true",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.AnalyticsEnabled || cfg.AnalyticsTimezone != "UTC" || cfg.AnalyticsGeoIP != "" ||
		cfg.AnalyticsDailyCap != 50000 || cfg.AnalyticsRetentionDays != 760 {
		t.Errorf("analytics defaults wrong: %+v", cfg)
	}
}

func TestConfigAnalyticsOverridesAndBadZone(t *testing.T) {
	base := map[string]string{"SITEBIN_BASE_DOMAIN": "s.example", "SITEBIN_HTTP_ONLY": "true"}
	with := func(k, v string) map[string]string {
		m := map[string]string{}
		for a, b := range base {
			m[a] = b
		}
		m[k] = v
		return m
	}
	cfg, err := Load(env(with("SITEBIN_ANALYTICS_TIMEZONE", "Europe/Vienna")))
	if err != nil || cfg.AnalyticsTimezone != "Europe/Vienna" {
		t.Fatalf("zone: %v %q", err, cfg.AnalyticsTimezone)
	}
	if _, err := Load(env(with("SITEBIN_ANALYTICS_TIMEZONE", "Mars/Olympus"))); err == nil ||
		!strings.Contains(err.Error(), "SITEBIN_ANALYTICS_TIMEZONE") {
		t.Fatalf("bad zone: %v", err)
	}
	cfg, err = Load(env(with("SITEBIN_ANALYTICS", "false")))
	if err != nil || cfg.AnalyticsEnabled {
		t.Fatalf("switch: %v %v", err, cfg.AnalyticsEnabled)
	}
}

func TestConfigAnalyticsLimits(t *testing.T) {
	load := func(k, v string) (Config, error) {
		return Load(env(map[string]string{"SITEBIN_BASE_DOMAIN": "s.example", "SITEBIN_HTTP_ONLY": "true", k: v}))
	}
	if cfg, err := load("SITEBIN_ANALYTICS_RETENTION_DAYS", "0"); err != nil || cfg.AnalyticsRetentionDays != 0 {
		t.Errorf("retention 0 must be accepted: %v %d", err, cfg.AnalyticsRetentionDays)
	}
	if _, err := load("SITEBIN_ANALYTICS_RETENTION_DAYS", "-1"); err == nil {
		t.Error("retention -1 must be refused")
	}
	if _, err := load("SITEBIN_ANALYTICS_DAILY_CAP", "0"); err == nil {
		t.Error("daily cap 0 must be refused")
	}
	if _, err := load("SITEBIN_ANALYTICS_TIMEZONE", "Local"); err == nil {
		t.Error("zone Local must be refused")
	}
}

// SITEBIN_PROXY_FROM names the operator's proxies whose PROXY header the
// public ports believe: bare addresses become one-address prefixes, every
// prefix is masked, and a range that trusts everyone is refused.
func TestProxyFrom(t *testing.T) {
	load := func(v string) (Config, error) {
		m := map[string]string{"SITEBIN_BASE_DOMAIN": "sitebin.example", "SITEBIN_HTTP_ONLY": "true"}
		if v != "" {
			m["SITEBIN_PROXY_FROM"] = v
		}
		return Load(env(m))
	}
	for in, want := range map[string]string{
		"10.0.0.1":                    "10.0.0.1/32",
		"10.0.0.0/8 , 2001:db8::/32":  "10.0.0.0/8 2001:db8::/32",
		"2001:db8::1\t192.168.1.7/24": "2001:db8::1/128 192.168.1.0/24",
		" 10.0.0.0/8,,":               "10.0.0.0/8",
	} {
		cfg, err := load(in)
		if err != nil {
			t.Errorf("%q: %v", in, err)
			continue
		}
		var got []string
		for _, p := range cfg.ProxyFrom {
			got = append(got, p.String())
		}
		if strings.Join(got, " ") != want {
			t.Errorf("%q: ProxyFrom %q, want %q", in, got, want)
		}
	}
	for _, bad := range []string{"0.0.0.0/0", "::/0", "10.0.0.0/0", "x", "10.0.0.0/33", "fe80::1%eth0"} {
		_, err := load("10.0.0.0/8, " + bad)
		if err == nil || !strings.Contains(err.Error(), "SITEBIN_PROXY_FROM") || !strings.Contains(err.Error(), strconv.Quote(bad)) {
			t.Errorf("%q: err %v, want one naming SITEBIN_PROXY_FROM and the entry", bad, err)
		}
	}
	// An IPv4 peer is matched in its IPv4 form, so a range written as IPv6
	// would never match the proxy it names: every visitor would silently
	// become the proxy.
	for _, mapped := range []string{"::ffff:10.0.0.1", "::ffff:10.0.0.0/104", "::ffff:0.0.0.0/96"} {
		_, err := load(mapped)
		if err == nil || !strings.Contains(err.Error(), "SITEBIN_PROXY_FROM") || !strings.Contains(err.Error(), strconv.Quote(mapped)) || !strings.Contains(err.Error(), "IPv4") {
			t.Errorf("%q: err %v, want one naming SITEBIN_PROXY_FROM and the entry, asking for IPv4", mapped, err)
		}
	}
	cfg, err := load("")
	if err != nil || cfg.ProxyFrom != nil {
		t.Errorf("unset: ProxyFrom %v, err %v, want nil", cfg.ProxyFrom, err)
	}
}

// SITEBIN_PROXY_FROM with HTTP/3 on is said at startup:
// Caddy takes no PROXY header for QUIC, so an h3 visitor arrives with the
// distributor's address unless UDP keeps the visitor's source. Without
// SITEBIN_PROXY_FROM, with HTTP/3 off, and in HTTP-only mode (no TLS port,
// so no HTTP/3) there is nothing to say: a single instance as it was logs
// nothing new.
func TestProxyHTTP3Warning(t *testing.T) {
	for _, c := range []struct {
		name string
		env  map[string]string
		says bool
	}{
		{"a single instance as it was", nil, false},
		{"HTTP/3 off", map[string]string{"SITEBIN_HTTP3": "off"}, false},
		{"proxies, HTTP/3 on by default", map[string]string{"SITEBIN_PROXY_FROM": "10.0.0.0/8"}, true},
		{"proxies, HTTP/3 on", map[string]string{"SITEBIN_PROXY_FROM": "10.0.0.0/8", "SITEBIN_HTTP3": "on"}, true},
		{"proxies, HTTP/3 off", map[string]string{"SITEBIN_PROXY_FROM": "10.0.0.0/8", "SITEBIN_HTTP3": "off"}, false},
		{"proxies, HTTP only", map[string]string{"SITEBIN_PROXY_FROM": "10.0.0.0/8", "SITEBIN_HTTP_ONLY": "true"}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := map[string]string{"SITEBIN_BASE_DOMAIN": "sitebin.example", "SITEBIN_TLS_SNIPPET": "dns netcup { customer_number 1 }"}
			for k, v := range c.env {
				m[k] = v
			}
			cfg, err := Load(env(m))
			if err != nil {
				t.Fatal(err)
			}
			got := cfg.ProxyHTTP3Warning()
			if !c.says {
				if got != "" {
					t.Errorf("warns %q", got)
				}
				return
			}
			for _, want := range []string{"SITEBIN_PROXY_FROM", "HTTP/3", "distributor's address", "UDP", "source address", "SITEBIN_HTTP3=off"} {
				if !strings.Contains(got, want) {
					t.Errorf("the warning %q does not say %q", got, want)
				}
			}
			if strings.Contains(got, "\n") {
				t.Errorf("the warning is more than one line: %q", got)
			}
		})
	}
}

// acmeRoot is the committed stand-in root's absolute path, written with
// forward slashes as SITEBIN_ACME_CA_ROOT wants it, and its folder. ok is
// false when the checkout's own path holds what the variable refuses (white
// space, a brace): a row that needs the real file is skipped then, rather
// than refused for that.
func acmeRoot(t *testing.T) (root, dir string, ok bool) {
	t.Helper()
	abs, err := filepath.Abs(filepath.Join("testdata", "acme-root.pem"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(abs); err != nil {
		t.Fatal(err)
	}
	root = filepath.ToSlash(abs)
	dir = root[:strings.LastIndex(root, "/")]
	return root, dir, !strings.ContainsAny(root, " \t{}\\")
}

// SITEBIN_ACME_CA points Caddy at a private ACME CA, and
// SITEBIN_ACME_CA_ROOT at the root that CA's own endpoint is trusted by. The
// CA is an https:// URL with a host name and no user name or password, the
// root an absolute path to a file this process can read, and a root without
// the CA means nothing. Each is one token of the Caddyfile, so neither holds
// white space, a brace or a backslash. HTTP-only mode gets no certificates,
// so it refuses both. Each refusal names its variable and says why, and none
// repeats a user name or password.
func TestLoadACMECA(t *testing.T) {
	root, dir, usable := acmeRoot(t)
	const ca = "https://ca.example.test/acme/directory"
	const (
		caVar   = "SITEBIN_ACME_CA"
		rootVar = "SITEBIN_ACME_CA_ROOT"
	)
	for _, c := range []struct {
		name     string
		env      map[string]string
		fixture  bool   // needs the committed root at its absolute path
		ca, root string // what Load sets
		refused  string // the variable the error names, or "" for none
		reason   string // what the error says
	}{
		{name: "unset"},
		{name: "a valid URL", env: map[string]string{caVar: ca}, ca: ca},
		{name: "a valid URL and its root", env: map[string]string{caVar: " " + ca + " ", rootVar: root}, fixture: true, ca: ca, root: root},
		{name: "http", env: map[string]string{caVar: "http://ca.example.test/acme/directory"}, refused: caVar, reason: "https:// URL"},
		{name: "no scheme", env: map[string]string{caVar: "ca.example.test/acme/directory"}, refused: caVar, reason: "https:// URL"},
		{name: "no host", env: map[string]string{caVar: "https:///acme/directory"}, refused: caVar, reason: "https:// URL"},
		{name: "a port without a host name", env: map[string]string{caVar: "https://:443/acme/directory"}, refused: caVar, reason: "https:// URL"},
		{name: "a user name and password in the URL", env: map[string]string{caVar: "https://acme-user:pa55word@ca.example.test/acme/directory"}, refused: caVar, reason: "user name or password"},
		{name: "a user name in the URL", env: map[string]string{caVar: "https://acme-user@ca.example.test/acme/directory"}, refused: caVar, reason: "user name or password"},
		{name: "white space in the URL", env: map[string]string{caVar: "https://ca.example.test/acme directory"}, refused: caVar, reason: "must not contain"},
		{name: "an opening brace in the URL", env: map[string]string{caVar: "https://ca.example.test/{$SITEBIN_STORAGE_TOKEN"}, refused: caVar, reason: "must not contain"},
		{name: "a closing brace in the URL", env: map[string]string{caVar: "https://ca.example.test/acme}/directory"}, refused: caVar, reason: "must not contain"},
		{name: "a backslash in the URL", env: map[string]string{caVar: `https://ca.example.test/acme/directory\`}, refused: caVar, reason: "must not contain"},
		{name: "a root without the CA", env: map[string]string{rootVar: root}, refused: rootVar, reason: "needs that CA"},
		{name: "an unreadable root", env: map[string]string{caVar: ca, rootVar: dir + "/acme-missing.pem"}, fixture: true, refused: rootVar, reason: "acme-missing.pem"},
		{name: "a folder as the root", env: map[string]string{caVar: ca, rootVar: dir}, fixture: true, refused: rootVar, reason: "is not a file"},
		{name: "a relative root", env: map[string]string{caVar: ca, rootVar: "testdata/acme-root.pem"}, refused: rootVar, reason: "must be absolute"},
		{name: "white space in the root's path", env: map[string]string{caVar: ca, rootVar: "/srv/acme root.pem"}, refused: rootVar, reason: "must not contain"},
		{name: "an opening brace in the root's path", env: map[string]string{caVar: ca, rootVar: "/srv/{$HOME/root.pem"}, refused: rootVar, reason: "must not contain"},
		{name: "a closing brace in the root's path", env: map[string]string{caVar: ca, rootVar: "/srv/acme}/root.pem"}, refused: rootVar, reason: "must not contain"},
		{name: "a backslash in the root's path", env: map[string]string{caVar: ca, rootVar: `/srv/acme\root.pem`}, refused: rootVar, reason: "must not contain"},
		{name: "HTTP-only with the CA", env: map[string]string{"SITEBIN_HTTP_ONLY": "true", caVar: ca, rootVar: root}, refused: caVar, reason: "HTTP-only"},
		{name: "HTTP-only with the root", env: map[string]string{"SITEBIN_HTTP_ONLY": "true", rootVar: root}, refused: rootVar, reason: "HTTP-only"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.fixture && !usable {
				t.Skipf("the checkout's path %q holds what %s refuses", root, rootVar)
			}
			m := map[string]string{"SITEBIN_BASE_DOMAIN": "sitebin.example", "SITEBIN_VIEW_ACCESS": "path"}
			for k, v := range c.env {
				m[k] = v
			}
			cfg, err := Load(env(m))
			if c.refused != "" {
				if err == nil || !strings.HasPrefix(err.Error(), c.refused+": ") || !strings.Contains(err.Error(), c.reason) {
					t.Fatalf("err %v, want one that starts with %s and says %q", err, c.refused, c.reason)
				}
				if strings.Contains(err.Error(), "acme-user") || strings.Contains(err.Error(), "pa55word") {
					t.Errorf("the error repeats the URL's user name or password: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.ACMECA != c.ca || cfg.ACMECARoot != c.root {
				t.Errorf("ACMECA %q, ACMECARoot %q; want %q, %q", cfg.ACMECA, cfg.ACMECARoot, c.ca, c.root)
			}
		})
	}
}

// SITEBIN_HTTP3 is on unless an operator turns it off.
func TestHTTP3(t *testing.T) {
	load := func(v string) (Config, error) {
		m := map[string]string{"SITEBIN_BASE_DOMAIN": "sitebin.example", "SITEBIN_HTTP_ONLY": "true"}
		if v != "" {
			m["SITEBIN_HTTP3"] = v
		}
		return Load(env(m))
	}
	for in, want := range map[string]bool{"": true, "on": true, "off": false} {
		cfg, err := load(in)
		if err != nil || cfg.HTTP3 != want {
			t.Errorf("%q: HTTP3 %v, err %v, want %v", in, cfg.HTTP3, err, want)
		}
	}
	for _, bad := range []string{"no", "true", "0"} {
		if _, err := load(bad); err == nil || !strings.Contains(err.Error(), "SITEBIN_HTTP3") {
			t.Errorf("%q: err %v, want one naming SITEBIN_HTTP3", bad, err)
		}
	}
}
