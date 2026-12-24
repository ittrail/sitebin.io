//go:build ee

package eeconfig

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func noFile(string) ([]byte, error) { return nil, errors.New("no file") }

const twoTiers = `[
  {"id":"free","label":"Free","max_site_bytes":104857600,"max_files":100,"max_sites":3,"webdav":false,"custom_domains":0,"max_expiry_days":30},
  {"id":"pro","label":"Pro","max_site_bytes":5368709120,"max_files":5000,"max_sites":100,"webdav":true,"custom_domains":10,"max_expiry_days":0,"price":{"stripe":"price_1","paddle":"pri_1","display":"€9/mo"}}
]`

func TestLoadDefaultsToOpen(t *testing.T) {
	cfg, err := Load(env(map[string]string{}), noFile)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mode != ModeOpen || cfg.Enabled() {
		t.Errorf("default mode = %q, enabled=%v", cfg.Mode, cfg.Enabled())
	}
}

func TestLoadAccountsMode(t *testing.T) {
	cfg, err := Load(env(map[string]string{"SITEBIN_ACCOUNT_MODE": "accounts"}), noFile)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mode != ModeAccounts || !cfg.Enabled() {
		t.Errorf("mode = %q", cfg.Mode)
	}
}

func TestLoadInvalidMode(t *testing.T) {
	_, err := Load(env(map[string]string{"SITEBIN_ACCOUNT_MODE": "wat"}), noFile)
	if err == nil || !strings.Contains(err.Error(), "SITEBIN_ACCOUNT_MODE") {
		t.Fatalf("expected mode error, got %v", err)
	}
}

func TestLoadTiersInline(t *testing.T) {
	cfg, err := Load(env(map[string]string{
		"SITEBIN_ACCOUNT_MODE":     "tiers",
		"SITEBIN_TIERS":            twoTiers,
		"SITEBIN_DEFAULT_TIER":     "free",
		"SITEBIN_ANON_TIER":        "free",
		"SITEBIN_TIER_SELF_SELECT": "true",
	}), noFile)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Tiers) != 2 {
		t.Fatalf("tiers = %d", len(cfg.Tiers))
	}
	pro, ok := cfg.Tier("pro")
	if !ok || !pro.WebDAV || pro.MaxSites != 100 || pro.Price == nil || pro.Price.Stripe != "price_1" {
		t.Errorf("pro tier wrong: %+v", pro)
	}
	if !cfg.SelfSelect {
		t.Error("self-select not parsed")
	}
	if cfg.DefaultTier != "free" || cfg.AnonTier != "free" {
		t.Errorf("default/anon = %q/%q", cfg.DefaultTier, cfg.AnonTier)
	}
}

func TestLoadTiersFromFile(t *testing.T) {
	read := func(p string) ([]byte, error) {
		if p != "/etc/sitebin/tiers.json" {
			return nil, errors.New("unexpected path " + p)
		}
		return []byte(twoTiers), nil
	}
	cfg, err := Load(env(map[string]string{
		"SITEBIN_ACCOUNT_MODE": "tiers",
		"SITEBIN_TIERS_FILE":   "/etc/sitebin/tiers.json",
		"SITEBIN_DEFAULT_TIER": "pro",
	}), read)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, ok := cfg.Tier("free"); !ok {
		t.Error("file tiers not loaded")
	}
}

func TestTiersModeRequiresTiers(t *testing.T) {
	_, err := Load(env(map[string]string{"SITEBIN_ACCOUNT_MODE": "tiers"}), noFile)
	if err == nil || !strings.Contains(err.Error(), "requires") {
		t.Fatalf("expected tiers-required error, got %v", err)
	}
}

func TestTiersModeRequiresValidDefault(t *testing.T) {
	_, err := Load(env(map[string]string{
		"SITEBIN_ACCOUNT_MODE": "tiers",
		"SITEBIN_TIERS":        twoTiers,
		"SITEBIN_DEFAULT_TIER": "enterprise",
	}), noFile)
	if err == nil || !strings.Contains(err.Error(), "DEFAULT_TIER") {
		t.Fatalf("expected default-tier error, got %v", err)
	}
}

func TestAnonTierMustExist(t *testing.T) {
	_, err := Load(env(map[string]string{
		"SITEBIN_ACCOUNT_MODE": "tiers",
		"SITEBIN_TIERS":        twoTiers,
		"SITEBIN_DEFAULT_TIER": "free",
		"SITEBIN_ANON_TIER":    "ghost",
	}), noFile)
	if err == nil || !strings.Contains(err.Error(), "ANON_TIER") {
		t.Fatalf("expected anon-tier error, got %v", err)
	}
}

func TestDuplicateTierRejected(t *testing.T) {
	_, err := Load(env(map[string]string{
		"SITEBIN_ACCOUNT_MODE": "accounts",
		"SITEBIN_TIERS":        `[{"id":"a"},{"id":"a"}]`,
	}), noFile)
	if err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("expected duplicate error, got %v", err)
	}
}

func TestOAuthParsing(t *testing.T) {
	cfg, err := Load(env(map[string]string{
		"SITEBIN_ACCOUNT_MODE":                  "accounts",
		"SITEBIN_OAUTH_GOOGLE_CLIENT_ID":        "gid",
		"SITEBIN_OAUTH_GOOGLE_CLIENT_SECRET":    "gsecret",
		"SITEBIN_OAUTH_MICROSOFT_CLIENT_ID":     "mid",
		"SITEBIN_OAUTH_MICROSOFT_CLIENT_SECRET": "msecret",
		"SITEBIN_OAUTH_MICROSOFT_TENANT":        "my-tenant",
	}), noFile)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.OAuthEnabled() {
		t.Fatal("OAuth should be enabled")
	}
	if cfg.Google == nil || cfg.Google.ClientID != "gid" || cfg.Google.ClientSecret != "gsecret" {
		t.Errorf("google config wrong: %+v", cfg.Google)
	}
	if cfg.Microsoft == nil || cfg.Microsoft.ClientID != "mid" || cfg.Microsoft.Tenant != "my-tenant" {
		t.Errorf("microsoft config wrong: %+v", cfg.Microsoft)
	}
}

func TestOAuthDefaultsTenantCommon(t *testing.T) {
	cfg, _ := Load(env(map[string]string{
		"SITEBIN_ACCOUNT_MODE":              "accounts",
		"SITEBIN_OAUTH_MICROSOFT_CLIENT_ID": "mid",
	}), noFile)
	if cfg.Microsoft == nil || cfg.Microsoft.Tenant != "common" {
		t.Errorf("tenant default = %+v", cfg.Microsoft)
	}
}

func TestOAuthDisabledByDefault(t *testing.T) {
	cfg, _ := Load(env(map[string]string{"SITEBIN_ACCOUNT_MODE": "accounts"}), noFile)
	if cfg.OAuthEnabled() {
		t.Error("OAuth should be off with no config")
	}
}

func TestBadTierJSON(t *testing.T) {
	_, err := Load(env(map[string]string{
		"SITEBIN_ACCOUNT_MODE": "accounts",
		"SITEBIN_TIERS":        `{not json`,
	}), noFile)
	if err == nil {
		t.Fatal("expected json error")
	}
}

func TestLoadGenericOIDC(t *testing.T) {
	cfg, err := Load(env(map[string]string{
		"SITEBIN_ACCOUNT_MODE":             "accounts",
		"SITEBIN_OAUTH_OIDC_ISSUER":        "https://auth.stack.example/api/v1/sitebin",
		"SITEBIN_OAUTH_OIDC_CLIENT_ID":     "sitebin",
		"SITEBIN_OAUTH_OIDC_CLIENT_SECRET": "s3cret",
		"SITEBIN_OAUTH_OIDC_LABEL":         "IT-Trail SSO",
	}), noFile)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.OIDC == nil {
		t.Fatal("OIDC not parsed")
	}
	if cfg.OIDC.Issuer != "https://auth.stack.example/api/v1/sitebin" ||
		cfg.OIDC.ClientID != "sitebin" || cfg.OIDC.ClientSecret != "s3cret" ||
		cfg.OIDC.Label != "IT-Trail SSO" {
		t.Fatalf("OIDC = %+v", cfg.OIDC)
	}
	if !cfg.OAuthEnabled() {
		t.Fatal("OAuthEnabled should include generic OIDC")
	}
}

func TestLoadGenericOIDCDefaultLabel(t *testing.T) {
	cfg, err := Load(env(map[string]string{
		"SITEBIN_OAUTH_OIDC_ISSUER":    "https://idp.example",
		"SITEBIN_OAUTH_OIDC_CLIENT_ID": "cid",
	}), noFile)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.OIDC.Label != "SSO" {
		t.Fatalf("default label = %q, want SSO", cfg.OIDC.Label)
	}
}

func TestLoadGenericOIDCInvalid(t *testing.T) {
	// missing client id
	_, err := Load(env(map[string]string{
		"SITEBIN_OAUTH_OIDC_ISSUER": "https://idp.example",
	}), noFile)
	if err == nil || !strings.Contains(err.Error(), "SITEBIN_OAUTH_OIDC_CLIENT_ID") {
		t.Fatalf("want client-id error, got %v", err)
	}
	// bad issuer
	_, err = Load(env(map[string]string{
		"SITEBIN_OAUTH_OIDC_ISSUER":    "idp.example",
		"SITEBIN_OAUTH_OIDC_CLIENT_ID": "cid",
	}), noFile)
	if err == nil || !strings.Contains(err.Error(), "SITEBIN_OAUTH_OIDC_ISSUER") {
		t.Fatalf("want issuer error, got %v", err)
	}
}

func TestLoadPayGate(t *testing.T) {
	cfg, err := Load(env(map[string]string{
		"SITEBIN_ACCOUNT_MODE":      "tiers",
		"SITEBIN_TIERS":             twoTiers,
		"SITEBIN_DEFAULT_TIER":      "free",
		"SITEBIN_PAYGATE_URL":       "https://paygate.stack.example/",
		"SITEBIN_PAYGATE_APP_ID":    "sitebin",
		"SITEBIN_PAYGATE_API_KEY":   "ssk_live_x",
		"SITEBIN_PAYGATE_CACHE_TTL": "2m",
	}), noFile)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.PayGate == nil {
		t.Fatal("PayGate not parsed")
	}
	if cfg.PayGate.URL != "https://paygate.stack.example" || cfg.PayGate.AppID != "sitebin" ||
		cfg.PayGate.APIKey != "ssk_live_x" || cfg.PayGate.CacheTTL.Minutes() != 2 {
		t.Fatalf("PayGate = %+v", cfg.PayGate)
	}
	// No OIDC issuer, no stack identity, no plan page to send anyone to.
	if cfg.PayGate.PlanURL != "" {
		t.Errorf("PlanURL = %q without an issuer, want empty", cfg.PayGate.PlanURL)
	}
	if cfg.PayGate.CancelURL != "" {
		t.Errorf("CancelURL = %q without an issuer, want empty", cfg.PayGate.CancelURL)
	}
}

// The stack's own deletion page (`deleteAccountUrl()` in its SDK) opens the
// deletion itself, branded for this app — not the console's start page, where
// a user has to find it. Only where the console is where deletion happens.
func TestAccountDeletionURL(t *testing.T) {
	stack := map[string]string{
		"SITEBIN_STACK_URL":            "https://platform.example",
		"SITEBIN_STACK_APP_ID":         "sitebin",
		"SITEBIN_STACK_ADMIN_KEY":      "padm_test",
		"SITEBIN_STACK_GDPR_SECRET":    "0123456789abcdef0123456789abcdef",
		"SITEBIN_OAUTH_OIDC_ISSUER":    "https://auth.example.com/realms/saas-stack",
		"SITEBIN_OAUTH_OIDC_CLIENT_ID": "sitebin-app",
	}
	cfg, err := Load(env(stack), noFile)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := cfg.AccountDeletionURL(), "https://auth.example.com/account/delete?app=sitebin"; got != want {
		t.Errorf("AccountDeletionURL = %q, want %q", got, want)
	}
	// No GDPR secret: the stack could not order the local half deleted, so
	// deletion stays here and there is no link to the stack's page.
	without := map[string]string{"SITEBIN_OAUTH_OIDC_ISSUER": stack["SITEBIN_OAUTH_OIDC_ISSUER"], "SITEBIN_OAUTH_OIDC_CLIENT_ID": "sitebin-app"}
	cfg, err = Load(env(without), noFile)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.AccountDeletionURL(); got != "" {
		t.Errorf("AccountDeletionURL = %q without stack deletion, want empty", got)
	}
}

// The hosted plan page is DERIVED from the issuer and the app id, the way the
// stack's own planUrl() derives it, so an operator cannot configure a page
// that disagrees with the stack the instance signs in against. It used to be
// SITEBIN_PAYGATE_MANAGE_URL, which is exactly that disagreement waiting to
// happen.
func TestPayGatePlanURLIsDerivedFromTheIssuer(t *testing.T) {
	cfg, err := Load(env(map[string]string{
		"SITEBIN_ACCOUNT_MODE":         "tiers",
		"SITEBIN_TIERS":                twoTiers,
		"SITEBIN_DEFAULT_TIER":         "free",
		"SITEBIN_PAYGATE_URL":          "https://paygate.saas-stack.example.com",
		"SITEBIN_PAYGATE_APP_ID":       "sitebin",
		"SITEBIN_PAYGATE_API_KEY":      "ssk_live_x",
		"SITEBIN_OAUTH_OIDC_ISSUER":    "https://auth.example.com/realms/saas-stack/",
		"SITEBIN_OAUTH_OIDC_CLIENT_ID": "sitebin-app",
	}), noFile)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got, want := cfg.PayGate.PlanURL, "https://auth.example.com/apps/sitebin/plan"; got != want {
		t.Errorf("PlanURL = %q, want %q", got, want)
	}
	// The cancellation page (§ 312k BGB) is the same portal's, beside the
	// plan page — `cancelUrl()` in the stack's SDK.
	if got, want := cfg.PayGate.CancelURL, "https://auth.example.com/apps/sitebin/cancel"; got != want {
		t.Errorf("CancelURL = %q, want %q", got, want)
	}
	// The origin, not the realm path: the plan page is the portal's, which
	// shares the issuer's host and nothing below it.
	if got, want := stackPlanURL("http://auth.saas.localtest.me:8080/realms/saas-stack", "sitebin"),
		"http://auth.saas.localtest.me:8080/apps/sitebin/plan"; got != want {
		t.Errorf("stackPlanURL = %q, want %q", got, want)
	}
	// encodeURIComponent on the stack's side; an app id with a stray
	// character must not become a second path segment.
	if got := stackPlanURL("https://auth.example.com/realms/x", "a b/c"); got != "https://auth.example.com/apps/a%20b%2Fc/plan" {
		t.Errorf("stackPlanURL escaped = %q", got)
	}
	if stackPlanURL("not a url", "sitebin") != "" {
		t.Error("an unparseable issuer must derive no page rather than a broken link")
	}
}

// The account console is where a stack user manages password, sessions,
// second factors, data export and deletion; Sitebin links it instead of
// building any of it, built as the stack's accountUrl() builds it.
func TestAccountConsoleURL(t *testing.T) {
	cfg, err := Load(env(map[string]string{
		"SITEBIN_ACCOUNT_MODE":         "accounts",
		"SITEBIN_OAUTH_OIDC_ISSUER":    "https://auth.example.com/realms/saas-stack/",
		"SITEBIN_OAUTH_OIDC_CLIENT_ID": "sitebin-app",
	}), noFile)
	if err != nil {
		t.Fatal(err)
	}
	// referrer names the client so the console brands itself; referrer_uri is
	// where its "Back to Sitebin" goes, and Keycloak shows that link only for
	// an address the client registered (stackreg declares /account).
	if got, want := cfg.AccountConsoleURL("https://sitebin.example/account"), "https://auth.example.com/realms/saas-stack/account/?referrer=sitebin-app&referrer_uri=https%3A%2F%2Fsitebin.example%2Faccount"; got != want {
		t.Errorf("AccountConsoleURL = %q, want %q", got, want)
	}
	if cfg.StackDeletion() {
		t.Error("without a GDPR secret nothing will ever order the local deletion, so the console must not be where deletion goes")
	}

	cfg, err = Load(env(map[string]string{"SITEBIN_ACCOUNT_MODE": "accounts"}), noFile)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AccountConsoleURL("") != "" {
		t.Error("no issuer, no console")
	}

	cfg, err = Load(env(map[string]string{
		"SITEBIN_ACCOUNT_MODE":         "accounts",
		"SITEBIN_OAUTH_OIDC_ISSUER":    "https://auth.example.com/realms/saas-stack",
		"SITEBIN_OAUTH_OIDC_CLIENT_ID": "sitebin-app",
		"SITEBIN_STACK_GDPR_SECRET":    strings.Repeat("s", MinGDPRSecretLen),
	}), noFile)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.StackDeletion() {
		t.Error("an issuer plus a GDPR secret is a stack that can order the deletion back: the console is where deletion goes")
	}
}

func TestLoadPayGateDefaultsAndErrors(t *testing.T) {
	// default TTL 5m
	cfg, err := Load(env(map[string]string{
		"SITEBIN_ACCOUNT_MODE":    "tiers",
		"SITEBIN_TIERS":           twoTiers,
		"SITEBIN_DEFAULT_TIER":    "free",
		"SITEBIN_PAYGATE_URL":     "https://paygate.stack.example",
		"SITEBIN_PAYGATE_APP_ID":  "sitebin",
		"SITEBIN_PAYGATE_API_KEY": "ssk_live_x",
	}), noFile)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PayGate.CacheTTL.Minutes() != 5 {
		t.Fatalf("default TTL = %v", cfg.PayGate.CacheTTL)
	}

	// incomplete trio
	_, err = Load(env(map[string]string{
		"SITEBIN_ACCOUNT_MODE": "tiers",
		"SITEBIN_TIERS":        twoTiers,
		"SITEBIN_DEFAULT_TIER": "free",
		"SITEBIN_PAYGATE_URL":  "https://paygate.stack.example",
	}), noFile)
	if err == nil || !strings.Contains(err.Error(), "SITEBIN_PAYGATE") {
		t.Fatalf("want incomplete-paygate error, got %v", err)
	}

	// paygate requires tiers mode
	_, err = Load(env(map[string]string{
		"SITEBIN_ACCOUNT_MODE":    "accounts",
		"SITEBIN_PAYGATE_URL":     "https://paygate.stack.example",
		"SITEBIN_PAYGATE_APP_ID":  "sitebin",
		"SITEBIN_PAYGATE_API_KEY": "ssk_live_x",
	}), noFile)
	if err == nil || !strings.Contains(err.Error(), "tiers") {
		t.Fatalf("want tiers-mode error, got %v", err)
	}

	// bad URL
	_, err = Load(env(map[string]string{
		"SITEBIN_ACCOUNT_MODE":    "tiers",
		"SITEBIN_TIERS":           twoTiers,
		"SITEBIN_DEFAULT_TIER":    "free",
		"SITEBIN_PAYGATE_URL":     "paygate.stack.example",
		"SITEBIN_PAYGATE_APP_ID":  "sitebin",
		"SITEBIN_PAYGATE_API_KEY": "ssk_live_x",
	}), noFile)
	if err == nil || !strings.Contains(err.Error(), "SITEBIN_PAYGATE_URL") {
		t.Fatalf("want url error, got %v", err)
	}
}

func TestLoadLocalAuthDisabled(t *testing.T) {
	cfg, err := Load(env(map[string]string{
		"SITEBIN_ACCOUNT_MODE":         "accounts",
		"SITEBIN_LOCAL_AUTH":           "false",
		"SITEBIN_OAUTH_OIDC_ISSUER":    "https://idp.example",
		"SITEBIN_OAUTH_OIDC_CLIENT_ID": "cid",
	}), noFile)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LocalAuth {
		t.Fatal("LocalAuth should be disabled")
	}
	// default: enabled
	cfg2, _ := Load(env(map[string]string{"SITEBIN_ACCOUNT_MODE": "accounts"}), noFile)
	if !cfg2.LocalAuth {
		t.Fatal("LocalAuth should default to enabled")
	}
	// disabling without any OAuth provider locks everyone out → error
	_, err = Load(env(map[string]string{
		"SITEBIN_ACCOUNT_MODE": "accounts",
		"SITEBIN_LOCAL_AUTH":   "false",
	}), noFile)
	if err == nil || !strings.Contains(err.Error(), "SITEBIN_LOCAL_AUTH") {
		t.Fatalf("want lockout error, got %v", err)
	}
}

// TestBillingBackendSelection pins the rule that decides who may charge a
// customer. The ambiguous case is the one that matters: two configured
// providers used to mean "prefer Stripe", a silent guess nobody stated.
func TestBillingBackendSelection(t *testing.T) {
	stripe := &BillingConfig{Stripe: &StripeConfig{SecretKey: "sk"}}
	both := &BillingConfig{Stripe: &StripeConfig{SecretKey: "sk"}, Paddle: &PaddleConfig{APIKey: "pk"}}
	pg := &PayGateConfig{URL: "https://pg.example", AppID: "sitebin", APIKey: "ssk"}

	cases := []struct {
		name    string
		billing *BillingConfig
		paygate *PayGateConfig
		want    string
		wantErr bool
	}{
		{name: "nothing configured", want: ""},
		{name: "one provider is inferred", billing: stripe, want: BackendStripe},
		{name: "paygate alone is inferred", paygate: pg, want: BackendPayGate},
		{name: "two providers refuse to guess", billing: both, wantErr: true},
		{name: "provider plus paygate refuses too", billing: stripe, paygate: pg, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{Billing: tc.billing, PayGate: tc.paygate}
			err := resolveBillingBackend(&cfg, "")
			if tc.wantErr {
				if err == nil {
					t.Fatal("ambiguous billing config must not start")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if cfg.BillingBackend != tc.want {
				t.Errorf("backend = %q, want %q", cfg.BillingBackend, tc.want)
			}
		})
	}

	t.Run("explicit choice wins over ambiguity", func(t *testing.T) {
		cfg := Config{Billing: both, PayGate: pg}
		if err := resolveBillingBackend(&cfg, BackendPaddle); err != nil {
			t.Fatal(err)
		}
		if cfg.BillingBackend != BackendPaddle {
			t.Errorf("backend = %q, want paddle", cfg.BillingBackend)
		}
	})

	t.Run("explicit choice must be configured", func(t *testing.T) {
		cfg := Config{Billing: stripe}
		if err := resolveBillingBackend(&cfg, BackendPayGate); err == nil {
			t.Error("selecting an unconfigured backend must fail at startup, not at a customer's click")
		}
	})
}

// A PayGate catalogue carries amounts and no display string. Printing
// Price.Display then showed a blank price on every paid plan's Upgrade button.
func TestPriceLabelPrefersTheAmount(t *testing.T) {
	cases := []struct {
		name  string
		price *Price
		want  string
	}{
		{name: "nil price sells nothing", price: nil, want: ""},
		{name: "amount alone", price: &Price{Monthly: "6.00", Currency: "EUR"}, want: "€6.00/mo"},
		{name: "amount defaults to euro", price: &Price{Monthly: "6.00"}, want: "€6.00/mo"},
		{name: "dollars", price: &Price{Monthly: "7.00", Currency: "usd"}, want: "$7.00/mo"},
		{name: "pounds", price: &Price{Monthly: "5.00", Currency: "GBP"}, want: "£5.00/mo"},
		{name: "an unsold currency keeps its code", price: &Price{Monthly: "9.00", Currency: "CHF"}, want: "9.00 CHF/mo"},
		// The rule: a shown price must never be able to disagree with the
		// charged one.
		{name: "the amount wins over a stale display string", price: &Price{Monthly: "6.00", Currency: "EUR", Display: "€9/mo"}, want: "€6.00/mo"},
		{name: "display is the fallback with no amount", price: &Price{Stripe: "price_1", Display: "€9/mo"}, want: "€9/mo"},
		{name: "a price id is not money", price: &Price{Stripe: "price_1"}, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.price.Label(); got != tc.want {
				t.Errorf("Label() = %q, want %q", got, tc.want)
			}
		})
	}
}

// Every tier in the shipped PayGate catalogue that is Paid() must show a price.
func TestPayGateCatalogueTiersAllPriced(t *testing.T) {
	const catalogue = `[
  {"id":"free","label":"Free","max_sites":10},
  {"id":"pro","label":"Pro","max_sites":100,"featured":true,"price":{"monthly":"6.00","annual":"60.00","currency":"EUR"}},
  {"id":"studio","label":"Studio","max_sites":500,"price":{"monthly":"19.00","annual":"190.00","currency":"EUR"}}
]`
	cfg, err := Load(env(map[string]string{
		"SITEBIN_ACCOUNT_MODE": "tiers",
		"SITEBIN_TIERS":        catalogue,
		"SITEBIN_DEFAULT_TIER": "free",
	}), noFile)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	for _, tr := range cfg.Tiers {
		if tr.Paid() && tr.Price.Label() == "" {
			t.Errorf("tier %q is sellable but shows no price", tr.ID)
		}
	}
	pro, _ := cfg.Tier("pro")
	if !pro.Featured {
		t.Error("featured must survive the tier catalogue")
	}
	if free, _ := cfg.Tier("free"); free.Featured {
		t.Error("featured must not be invented for a tier that did not declare it")
	}
}

func TestBillingBackendIsCaseInsensitive(t *testing.T) {
	// SITEBIN_ACCOUNT_MODE and SITEBIN_VIEW_ACCESS both lower-case their input;
	// this one used to compare as typed, so "Stripe" was a hard boot failure.
	for _, v := range []string{"stripe", "Stripe", "STRIPE", " stripe "} {
		cfg, err := Load(env(map[string]string{
			"SITEBIN_ACCOUNT_MODE":          "tiers",
			"SITEBIN_TIERS":                 twoTiers,
			"SITEBIN_DEFAULT_TIER":          "free",
			"SITEBIN_BILLING":               v,
			"SITEBIN_STRIPE_SECRET_KEY":     "sk_test",
			"SITEBIN_STRIPE_WEBHOOK_SECRET": "whsec_test",
		}), noFile)
		if err != nil {
			t.Fatalf("SITEBIN_BILLING=%q: %v", v, err)
		}
		if cfg.BillingBackend != BackendStripe {
			t.Errorf("SITEBIN_BILLING=%q gave backend %q", v, cfg.BillingBackend)
		}
	}
}

// The backend that sells must be able to tell its provider's events from
// anybody else's. One that is configured but not selected mounts no webhook
// and needs nothing.
func TestActiveDirectBackendNeedsAWebhookSecret(t *testing.T) {
	load := func(extra map[string]string) error {
		m := map[string]string{
			"SITEBIN_ACCOUNT_MODE": "tiers",
			"SITEBIN_TIERS":        `[{"id":"free"}]`,
			"SITEBIN_DEFAULT_TIER": "free",
		}
		for k, v := range extra {
			m[k] = v
		}
		_, err := Load(env(m), noFile)
		return err
	}
	for _, c := range []struct{ key, secret string }{
		{"SITEBIN_STRIPE_SECRET_KEY", "SITEBIN_STRIPE_WEBHOOK_SECRET"},
		{"SITEBIN_PADDLE_API_KEY", "SITEBIN_PADDLE_WEBHOOK_SECRET"},
	} {
		for _, v := range []string{"", "  "} {
			if err := load(map[string]string{c.key: "k", c.secret: v}); err == nil || !strings.Contains(err.Error(), c.secret) {
				t.Errorf("%s=%q: err = %v, want one that names it", c.secret, v, err)
			}
		}
		if err := load(map[string]string{c.key: "k", c.secret: "s"}); err != nil {
			t.Errorf("%s set: %v", c.secret, err)
		}
	}
	if err := load(map[string]string{
		"SITEBIN_STRIPE_SECRET_KEY": "k", "SITEBIN_BILLING": "paygate",
		"SITEBIN_PAYGATE_URL": "https://pg.example", "SITEBIN_PAYGATE_APP_ID": "a", "SITEBIN_PAYGATE_API_KEY": "k",
	}); err != nil {
		t.Errorf("an unselected backend needs no webhook secret: %v", err)
	}
}

// This check runs at startup so the problem cannot land at a
// customer's click on Upgrade, where the only honest answer is "unavailable".
func TestSellableTierMustCarryTheActiveBackendsPriceID(t *testing.T) {
	const noStripeID = `[
  {"id":"free","label":"Free","max_sites":3},
  {"id":"pro","label":"Pro","max_sites":100,"price":{"monthly":"9.00","currency":"EUR"}}
]`
	base := map[string]string{
		"SITEBIN_ACCOUNT_MODE": "tiers",
		"SITEBIN_DEFAULT_TIER": "free",
	}
	with := func(extra map[string]string) map[string]string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}

	_, err := Load(env(with(map[string]string{
		"SITEBIN_TIERS":                 noStripeID,
		"SITEBIN_STRIPE_SECRET_KEY":     "sk_test",
		"SITEBIN_STRIPE_WEBHOOK_SECRET": "whsec_test",
	})), noFile)
	if err == nil || !strings.Contains(err.Error(), "price.stripe") {
		t.Fatalf("a stripe instance with an unsellable paid tier must refuse to start, got %v", err)
	}

	_, err = Load(env(with(map[string]string{
		"SITEBIN_TIERS":                 noStripeID,
		"SITEBIN_PADDLE_API_KEY":        "pk_test",
		"SITEBIN_PADDLE_WEBHOOK_SECRET": "pdl_test",
	})), noFile)
	if err == nil || !strings.Contains(err.Error(), "price.paddle") {
		t.Fatalf("a paddle instance with an unsellable paid tier must refuse to start, got %v", err)
	}

	// PayGate is handed the AMOUNT and creates the product itself, so the same
	// catalogue is perfectly sellable there.
	if _, err := Load(env(with(map[string]string{
		"SITEBIN_TIERS":           noStripeID,
		"SITEBIN_PAYGATE_URL":     "https://pg.example",
		"SITEBIN_PAYGATE_APP_ID":  "sitebin",
		"SITEBIN_PAYGATE_API_KEY": "ssk_test",
	})), noFile); err != nil {
		t.Fatalf("paygate needs no provider price id: %v", err)
	}

	// And the ids that ARE there still start.
	if _, err := Load(env(with(map[string]string{
		"SITEBIN_TIERS":                 twoTiers,
		"SITEBIN_STRIPE_SECRET_KEY":     "sk_test",
		"SITEBIN_STRIPE_WEBHOOK_SECRET": "whsec_test",
	})), noFile); err != nil {
		t.Fatalf("a fully priced catalogue must start: %v", err)
	}
}

func TestLoadStackLicensing(t *testing.T) {
	stack := map[string]string{
		"SITEBIN_STACK_URL":         "https://platform.example/",
		"SITEBIN_STACK_APP_ID":      "sitebin",
		"SITEBIN_STACK_ADMIN_KEY":   "padm_test",
		"SITEBIN_STACK_GDPR_SECRET": "0123456789abcdef0123456789abcdef",
	}
	with := func(v string) func(string) string {
		m := map[string]string{}
		for k, vv := range stack {
			m[k] = vv
		}
		if v != "" {
			m["SITEBIN_STACK_LICENSING"] = v
		}
		return env(m)
	}

	t.Run("absent declares nothing", func(t *testing.T) {
		cfg, err := Load(with(""), noFile)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.StackRegistration.Licensing != nil {
			t.Error("an undeclared block must stay nil: the stack merges, and an empty one erases")
		}
	})

	t.Run("parsed in the stack's own shape", func(t *testing.T) {
		cfg, err := Load(with(`{"graceMonths":3,"plans":{"team":{"max_custom_domains":25},"platform":{}}}`), noFile)
		if err != nil {
			t.Fatal(err)
		}
		lic := cfg.StackRegistration.Licensing
		if lic == nil || lic.GraceMonths != 3 {
			t.Fatalf("licensing = %+v", lic)
		}
		if got := lic.Plans["team"]["max_custom_domains"]; got != 25 {
			t.Errorf("team max_custom_domains = %d, want 25", got)
		}
		// An empty plan is not zero entitlements, it is unlimited; it must
		// survive as an empty map rather than be dropped.
		if _, ok := lic.Plans["platform"]; !ok {
			t.Error("a plan declared with no entitlements must still be declared")
		}
	})

	t.Run("rejects garbage and empty declarations", func(t *testing.T) {
		for _, bad := range []string{`{`, `{}`, `{"plans":{}}`, `{"graceMonths":-1}`} {
			if _, err := Load(with(bad), noFile); err == nil {
				t.Errorf("SITEBIN_STACK_LICENSING=%q must not start", bad)
			}
		}
	})
}

// The discovery URL is where the document is FETCHED; the issuer stays the
// value that must appear in `iss`. Pointing an app at the SaaS Stack's Auth
// Gateway is exactly this split, and it is what puts the app behind the
// stack's consent gate.
func TestLoadGenericOIDCDiscoveryURL(t *testing.T) {
	cfg, err := Load(env(map[string]string{
		"SITEBIN_OAUTH_OIDC_ISSUER":        "https://auth.stack.example/realms/saas-stack",
		"SITEBIN_OAUTH_OIDC_DISCOVERY_URL": "https://auth-gw.saas-stack.example/api/v1/sitebin",
		"SITEBIN_OAUTH_OIDC_CLIENT_ID":     "sitebin-app",
	}), noFile)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.OIDC.Issuer != "https://auth.stack.example/realms/saas-stack" {
		t.Errorf("the discovery URL must not change what the issuer means: %q", cfg.OIDC.Issuer)
	}
	if cfg.OIDC.DiscoveryURL != "https://auth-gw.saas-stack.example/api/v1/sitebin" {
		t.Errorf("DiscoveryURL = %q", cfg.OIDC.DiscoveryURL)
	}
}

// Either form is accepted, because both are what people copy: the base, and
// the full well-known URL a browser was just pointed at.
func TestLoadGenericOIDCDiscoveryURLTrimsWellKnown(t *testing.T) {
	for _, in := range []string{
		"https://gw.example/api/v1/sitebin/.well-known/openid-configuration",
		"https://gw.example/api/v1/sitebin/",
	} {
		cfg, err := Load(env(map[string]string{
			"SITEBIN_OAUTH_OIDC_ISSUER":        "https://idp.example",
			"SITEBIN_OAUTH_OIDC_DISCOVERY_URL": in,
			"SITEBIN_OAUTH_OIDC_CLIENT_ID":     "cid",
		}), noFile)
		if err != nil {
			t.Fatalf("Load(%q): %v", in, err)
		}
		if cfg.OIDC.DiscoveryURL != "https://gw.example/api/v1/sitebin" {
			t.Errorf("Load(%q) -> %q", in, cfg.OIDC.DiscoveryURL)
		}
	}
}

func TestLoadGenericOIDCDiscoveryURLInvalid(t *testing.T) {
	_, err := Load(env(map[string]string{
		"SITEBIN_OAUTH_OIDC_ISSUER":        "https://idp.example",
		"SITEBIN_OAUTH_OIDC_DISCOVERY_URL": "gw.example",
		"SITEBIN_OAUTH_OIDC_CLIENT_ID":     "cid",
	}), noFile)
	if err == nil || !strings.Contains(err.Error(), "SITEBIN_OAUTH_OIDC_DISCOVERY_URL") {
		t.Fatalf("want discovery-url error, got %v", err)
	}
}

// Unset, nothing changes: discovery comes from the issuer, which is what every
// plain OIDC provider wants and what every existing deployment already does.
func TestLoadGenericOIDCDiscoveryURLDefaultsToEmpty(t *testing.T) {
	cfg, err := Load(env(map[string]string{
		"SITEBIN_OAUTH_OIDC_ISSUER":    "https://idp.example",
		"SITEBIN_OAUTH_OIDC_CLIENT_ID": "cid",
	}), noFile)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.OIDC.DiscoveryURL != "" {
		t.Errorf("DiscoveryURL = %q, want empty", cfg.OIDC.DiscoveryURL)
	}
}

const twoConsents = `[
  {"key":"terms","version":"2026-09-08","url":"https://sitebin.io/terms/","title":{"en":"Sitebin Terms of Service","de":"Sitebin Nutzungsbedingungen"}},
  {"key":"dpa","version":"2026-09-08","url":"https://sitebin.io/dpa/","title":{"en":"Data Processing Agreement","de":"Auftragsverarbeitungsvertrag"}}
]`

func TestLoadStackConsents(t *testing.T) {
	base := func(extra map[string]string) map[string]string {
		m := map[string]string{
			"SITEBIN_STACK_URL":         "https://platform.example/",
			"SITEBIN_STACK_APP_ID":      "sitebin",
			"SITEBIN_STACK_ADMIN_KEY":   "padm_test",
			"SITEBIN_STACK_GDPR_SECRET": "0123456789abcdef0123456789abcdef",
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}

	t.Run("parsed in order", func(t *testing.T) {
		cfg, err := Load(env(base(map[string]string{"SITEBIN_STACK_CONSENTS": twoConsents})), noFile)
		if err != nil {
			t.Fatal(err)
		}
		got := cfg.StackRegistration.Consents
		if len(got) != 2 {
			t.Fatalf("consents = %+v", got)
		}
		// The order is the presentation order on the gate, so it must survive.
		if got[0].Key != "terms" || got[0].Version != "2026-09-08" || got[0].URL != "https://sitebin.io/terms/" ||
			got[0].Title["de"] != "Sitebin Nutzungsbedingungen" {
			t.Errorf("terms = %+v", got[0])
		}
		if got[1].Key != "dpa" || got[1].URL != "https://sitebin.io/dpa/" || got[1].Title["en"] != "Data Processing Agreement" {
			t.Errorf("dpa = %+v", got[1])
		}
		// Not stated means not sent: the stack's default (required) is the
		// stack's to apply.
		if got[0].Required != nil || got[1].Required != nil {
			t.Error("an unstated `required` must stay nil so it is omitted from the wire")
		}
	})

	t.Run("an optional document stays optional", func(t *testing.T) {
		cfg, err := Load(env(base(map[string]string{
			"SITEBIN_STACK_CONSENTS": `[{"key":"terms","version":"1","url":"https://x.example/t"},{"key":"news","version":"1","url":"https://x.example/n","required":false}]`,
		})), noFile)
		if err != nil {
			t.Fatal(err)
		}
		news := cfg.StackRegistration.Consents[1]
		if news.Required == nil || *news.Required {
			t.Errorf("news.Required = %v, want false", news.Required)
		}
	})

	// The file the stack attaches to the contract confirmation (its order
	// S22): the terms on a durable medium, not only a link to a page that
	// can change.
	t.Run("a document for the contract confirmation", func(t *testing.T) {
		cfg, err := Load(env(base(map[string]string{
			"SITEBIN_STACK_CONSENTS": `[{"key":"terms","version":"1","url":"https://sitebin.io/terms/","documentUrl":" https://sitebin.io/terms/ "}]`,
		})), noFile)
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.StackRegistration.Consents[0].DocumentURL; got != "https://sitebin.io/terms/" {
			t.Errorf("DocumentURL = %q", got)
		}
		b, _ := json.Marshal(cfg.StackRegistration.Consents[0])
		if !strings.Contains(string(b), `"documentUrl":"https://sitebin.io/terms/"`) {
			t.Errorf("wire shape = %s", b)
		}
		b, _ = json.Marshal(StackConsent{Key: "dpa", Version: "1", URL: "https://sitebin.io/dpa/"})
		if strings.Contains(string(b), "documentUrl") {
			t.Errorf("an unset documentUrl must not be sent: %s", b)
		}
	})

	t.Run("absent means declare nothing", func(t *testing.T) {
		cfg, err := Load(env(base(nil)), noFile)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.StackRegistration.Consents != nil {
			t.Fatalf("consents = %+v, want nil", cfg.StackRegistration.Consents)
		}
	})

	// A half-filled list would register documents the gate cannot show, and
	// the failure would happen in a background goroutine at boot.
	for name, bad := range map[string]string{
		"no key":              `[{"version":"1","url":"https://sitebin.io/terms/"}]`,
		"bad key":             `[{"key":"Terms Of Service","version":"1","url":"https://sitebin.io/terms/"}]`,
		"duplicate key":       `[{"key":"terms","version":"1","url":"https://a.example"},{"key":"terms","version":"2","url":"https://b.example"}]`,
		"no version":          `[{"key":"terms","url":"https://sitebin.io/terms/"}]`,
		"no url":              `[{"key":"terms","version":"1"}]`,
		"blank url":           `[{"key":"terms","version":"1","url":"   "}]`,
		"not a url":           `[{"key":"terms","version":"1","url":"sitebin.io/terms"}]`,
		"plain http document": `[{"key":"terms","version":"1","url":"https://sitebin.io/terms/","documentUrl":"http://sitebin.io/terms/"}]`,
		"empty list":          `[]`,
		"the old shape":       `{"version":"1","url":"https://sitebin.io/terms/"}`,
		"not json":            `[`,
		"too many":            "[" + strings.TrimSuffix(strings.Repeat(`{"key":"k","version":"1","url":"https://x.example"},`, 21), ",") + "]",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(env(base(map[string]string{"SITEBIN_STACK_CONSENTS": bad})), noFile); err == nil {
				t.Fatalf("SITEBIN_STACK_CONSENTS=%q must not start", bad)
			}
		})
	}
}

// The stack signs its deletion and export orders with this secret; a stack
// instance without one cannot be erased, so it is required alongside
// SITEBIN_STACK_URL and refused when shorter than the stack's own floor.
func TestLoadGDPRSecret(t *testing.T) {
	stack := map[string]string{
		"SITEBIN_STACK_URL":       "https://platform.example",
		"SITEBIN_STACK_APP_ID":    "sitebin",
		"SITEBIN_STACK_ADMIN_KEY": "padm_test",
	}
	with := func(extra map[string]string) func(string) string {
		m := map[string]string{}
		for k, v := range stack {
			m[k] = v
		}
		for k, v := range extra {
			m[k] = v
		}
		return env(m)
	}

	if _, err := Load(with(nil), noFile); err == nil || !strings.Contains(err.Error(), "SITEBIN_STACK_GDPR_SECRET") {
		t.Fatalf("self-registration without a GDPR secret must not start, got %v", err)
	}
	short := strings.Repeat("x", MinGDPRSecretLen-1)
	if _, err := Load(with(map[string]string{"SITEBIN_STACK_GDPR_SECRET": short}), noFile); err == nil || !strings.Contains(err.Error(), "32") {
		t.Fatalf("a %d-char secret must be refused, got %v", len(short), err)
	}
	ok := strings.Repeat("x", MinGDPRSecretLen)
	cfg, err := Load(with(map[string]string{"SITEBIN_STACK_GDPR_SECRET": " " + ok + " "}), noFile)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GDPRSecret != ok {
		t.Errorf("GDPRSecret = %q", cfg.GDPRSecret)
	}

	// Alone, without self-registration: an operator who registered the app
	// by hand still gets the endpoints.
	cfg, err = Load(env(map[string]string{"SITEBIN_STACK_GDPR_SECRET": ok}), noFile)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GDPRSecret != ok {
		t.Error("the secret must be accepted without SITEBIN_STACK_URL")
	}
	// And a short one alone is still a mistake worth stopping on.
	if _, err := Load(env(map[string]string{"SITEBIN_STACK_GDPR_SECRET": short}), noFile); err == nil {
		t.Error("a short secret must be refused even without self-registration")
	}
}

// The stack's admin key acts on every app on the stack. It can come from a
// file, so it never sits in the container's environment where docker inspect
// and every child process can read it.
func TestStackAdminKeyFromFile(t *testing.T) {
	read := func(p string) ([]byte, error) {
		if p == "/run/secrets/stack_admin_key" {
			return []byte("padm_from_file\n"), nil
		}
		return nil, os.ErrNotExist
	}
	cfg, err := Load(env(map[string]string{
		"SITEBIN_ACCOUNT_MODE":         "accounts",
		"SITEBIN_STACK_URL":            "https://platform.example",
		"SITEBIN_STACK_APP_ID":         "sitebin",
		"SITEBIN_STACK_ADMIN_KEY_FILE": "/run/secrets/stack_admin_key",
		"SITEBIN_STACK_GDPR_SECRET":    strings.Repeat("s", 40),
	}), read)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.StackRegistration == nil || cfg.StackRegistration.AdminKey != "padm_from_file" {
		t.Fatalf("admin key not read from the file: %+v", cfg.StackRegistration)
	}
	// a file that cannot be read is a configuration error, not a silent skip
	if _, err := Load(env(map[string]string{
		"SITEBIN_ACCOUNT_MODE":         "accounts",
		"SITEBIN_STACK_URL":            "https://platform.example",
		"SITEBIN_STACK_APP_ID":         "sitebin",
		"SITEBIN_STACK_ADMIN_KEY_FILE": "/nope",
		"SITEBIN_STACK_GDPR_SECRET":    strings.Repeat("s", 40),
	}), read); err == nil {
		t.Fatal("an unreadable key file was accepted")
	}
}

// MCP access tokens are matched to accounts by the sign-in provider's subject,
// so the MCP issuer has to be the sign-in issuer: a token from another one
// would be looked up in the wrong namespace.
func TestCheckMCPOAuthIssuer(t *testing.T) {
	login := func(issuer string) Config {
		vars := map[string]string{"SITEBIN_ACCOUNT_MODE": "accounts"}
		if issuer != "" {
			vars["SITEBIN_OAUTH_OIDC_ISSUER"] = issuer
			vars["SITEBIN_OAUTH_OIDC_CLIENT_ID"] = "sitebin-app"
		}
		cfg, err := Load(env(vars), noFile)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	const realm = "https://auth.example.com/realms/saas-stack"
	cases := []struct {
		name, login, mcp string
		ok               bool
	}{
		{"MCP OAuth off, no login issuer", "", "", true},
		{"MCP OAuth off, a login issuer", realm, "", true},
		{"the same issuer", realm, realm, true},
		{"trailing slash on the MCP side", realm, realm + "/", true},
		{"trailing slash on the login side", realm + "/", realm, true},
		{"surrounding space", realm, "  " + realm + " ", true},
		{"another realm", realm, "https://auth.example.com/realms/other", false},
		{"another host", realm, "https://login.example.org/realms/saas-stack", false},
		{"no login issuer", "", realm, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := login(c.login).CheckMCPOAuthIssuer(c.mcp)
			if (err == nil) != c.ok {
				t.Fatalf("CheckMCPOAuthIssuer = %v, want ok=%v", err, c.ok)
			}
			if err != nil && (!strings.Contains(err.Error(), "SITEBIN_MCP_OAUTH_ISSUER") || !strings.Contains(err.Error(), "SITEBIN_OAUTH_OIDC_ISSUER")) {
				t.Errorf("the message does not name both variables: %v", err)
			}
		})
	}
}

// The workspace is the interface of an account that never chose one, unless
// the instance keeps the classic pages as its default.
func TestDefaultUI(t *testing.T) {
	for _, c := range []struct{ env, want string }{
		{"", "workspace"},
		{"workspace", "workspace"},
		{"Classic", "classic"},
	} {
		cfg, err := Load(env(map[string]string{"SITEBIN_ACCOUNT_MODE": "accounts", "SITEBIN_DEFAULT_UI": c.env}), noFile)
		if err != nil || cfg.DefaultUI != c.want {
			t.Errorf("SITEBIN_DEFAULT_UI=%q: got %q (%v), want %q", c.env, cfg.DefaultUI, err, c.want)
		}
	}
	if _, err := Load(env(map[string]string{"SITEBIN_ACCOUNT_MODE": "accounts", "SITEBIN_DEFAULT_UI": "modern"}), noFile); err == nil || !strings.Contains(err.Error(), "SITEBIN_DEFAULT_UI") {
		t.Fatalf("an unknown interface must stop the start, got %v", err)
	}
}
