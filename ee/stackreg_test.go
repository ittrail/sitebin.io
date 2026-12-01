//go:build ee

package ee

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/ee/eeconfig"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/mcp"
)

// The catalogue the hosted instance actually ships: amounts, no provider price
// ids, one featured plan, cheapest first.
const stackTiersJSON = `[
  {"id":"drop","label":"Drop","max_site_bytes":26214400,"max_files":200,"max_expiry_days":1},
  {"id":"free","label":"Free","max_site_bytes":104857600,"max_files":500,"max_sites":10,"webdav":true,"max_expiry_days":7},
  {"id":"pro","label":"Pro","max_sites":100,"webdav":true,"custom_domains":5,"featured":true,
   "price":{"monthly":"6.00","annual":"60.00","currency":"EUR"}},
  {"id":"studio","label":"Studio","max_sites":500,"webdav":true,"custom_domains":25,
   "price":{"monthly":"19.00","annual":"190.00","currency":"EUR"}}
]`

func stackProvider(t *testing.T, licensing string) *provider {
	t.Helper()
	return stackProviderTiers(t, stackTiersJSON, licensing)
}

func stackProviderTiers(t *testing.T, tiers, licensing string) *provider {
	t.Helper()
	t.Setenv("SITEBIN_ACCOUNT_MODE", "tiers")
	t.Setenv("SITEBIN_TIERS", tiers)
	t.Setenv("SITEBIN_DEFAULT_TIER", "free")
	t.Setenv("SITEBIN_STACK_URL", "https://platform.example")
	t.Setenv("SITEBIN_STACK_APP_ID", "sitebin")
	t.Setenv("SITEBIN_STACK_ADMIN_KEY", "padm_test")
	t.Setenv("SITEBIN_STACK_GDPR_SECRET", testGDPRSecret)
	if licensing != "" {
		t.Setenv("SITEBIN_STACK_LICENSING", licensing)
	}
	p := newProvider()
	if err := initT(t, p, &fakeHost{dir: t.TempDir(), sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}); err != nil {
		t.Fatalf("Init: %v", err)
	}
	return p
}

// Tier order on the stack's hosted plan page is the order of this array — the
// stack derives the sort from it and has no sortOrder field — and `featured`
// says which plan the page leads with. Declaring neither left both accidental.
// Every app charges through the stack's one payment account, so the card
// statement would read the operator's name alone; the suffix names Sitebin.
func TestStackDeclarationNamesSitebinOnCardStatements(t *testing.T) {
	reg := stackProvider(t, "").stackDeclaration("sitebin")
	if got := reg.Billing.StatementDescriptorSuffix; got != "SITEBIN" {
		t.Fatalf("statementDescriptorSuffix = %q, want SITEBIN", got)
	}
}

func TestStackDeclarationCarriesOrderAndEmphasis(t *testing.T) {
	reg := stackProvider(t, "").stackDeclaration("sitebin")

	var order []string
	featured := map[string]bool{}
	for _, st := range reg.Billing.Tiers {
		order = append(order, st.Key)
		featured[st.Key] = st.Featured
	}
	want := []string{"drop", "free", "pro", "studio"}
	if len(order) != len(want) {
		t.Fatalf("declared %v, want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("declared order %v, want the catalogue's own order %v", order, want)
		}
	}
	if !featured["pro"] {
		t.Error("pro is the featured plan and must be declared as one")
	}
	for _, k := range []string{"drop", "free", "studio"} {
		if featured[k] {
			t.Errorf("%q was not declared featured; the declaration must not invent emphasis", k)
		}
	}
}

// A priced tier must carry its amount, and a free one must carry none: a tier
// with no amount is how PayGate is told to create no payment product.
func TestStackDeclarationCarriesAmounts(t *testing.T) {
	reg := stackProvider(t, "").stackDeclaration("sitebin")
	byKey := map[string]stackTier{}
	for _, st := range reg.Billing.Tiers {
		byKey[st.Key] = st
	}
	if pro := byKey["pro"]; pro.MonthlyPrice != "6.00" || pro.AnnualPrice != "60.00" || pro.Currency != "EUR" {
		t.Errorf("pro declared %+v", pro)
	}
	if free := byKey["free"]; free.MonthlyPrice != "" || free.Currency != "" {
		t.Errorf("a free tier must declare no amount, got %+v", free)
	}
}

// Absent entitlements mean UNLIMITED, so an instance that declares no licensing
// block sells a custom-domain-capped licence tier that caps nothing.
func TestStackDeclarationCarriesLicensing(t *testing.T) {
	t.Run("declared when configured", func(t *testing.T) {
		reg := stackProvider(t, `{"graceMonths":3,"plans":{"team":{"max_custom_domains":25},"platform":{}}}`).
			stackDeclaration("sitebin")
		if reg.Licensing == nil {
			t.Fatal("configured licensing was not declared")
		}
		if reg.Licensing.GraceMonths != 3 {
			t.Errorf("graceMonths = %d", reg.Licensing.GraceMonths)
		}
		if got := reg.Licensing.Plans["team"]["max_custom_domains"]; got != 25 {
			t.Errorf("team max_custom_domains = %d, want 25", got)
		}

		// The wire shape is the stack's, verbatim.
		b, err := json.Marshal(reg)
		if err != nil {
			t.Fatal(err)
		}
		var wire struct {
			Licensing *struct {
				GraceMonths int                       `json:"graceMonths"`
				Plans       map[string]map[string]int `json:"plans"`
			} `json:"licensing"`
		}
		if err := json.Unmarshal(b, &wire); err != nil {
			t.Fatal(err)
		}
		if wire.Licensing == nil || wire.Licensing.GraceMonths != 3 ||
			wire.Licensing.Plans["team"]["max_custom_domains"] != 25 {
			t.Fatalf("licensing did not survive the wire: %s", b)
		}
		if _, ok := wire.Licensing.Plans["platform"]; !ok {
			t.Error("a plan with no entitlements is unlimited, not absent; it must still be sent")
		}
	})

	// Registration is convergent and the stack MERGES: a block that is absent
	// keeps what the app already has, an empty one would erase it.
	t.Run("omitted entirely when unconfigured", func(t *testing.T) {
		reg := stackProvider(t, "").stackDeclaration("sitebin")
		if reg.Licensing != nil {
			t.Fatal("an unconfigured licensing block must not be declared")
		}
		b, err := json.Marshal(reg)
		if err != nil {
			t.Fatal(err)
		}
		var wire map[string]json.RawMessage
		if err := json.Unmarshal(b, &wire); err != nil {
			t.Fatal(err)
		}
		if _, present := wire["licensing"]; present {
			t.Errorf("licensing must be absent from the payload, not empty: %s", b)
		}
	})
}

// The defect this proves against: the dashboard printed Price.Display, which a
// PayGate catalogue does not carry, so every paid plan was offered at a blank
// price. Self-select is on so the plan cards render without a live backend.
func TestDashboardShowsThePriceOfAPayGateTier(t *testing.T) {
	t.Setenv("SITEBIN_ACCOUNT_MODE", "tiers")
	t.Setenv("SITEBIN_TIERS", stackTiersJSON)
	t.Setenv("SITEBIN_DEFAULT_TIER", "free")
	t.Setenv("SITEBIN_TIER_SELF_SELECT", "true")
	p := newProvider()
	if err := initT(t, p, &fakeHost{dir: t.TempDir(), sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}); err != nil {
		t.Fatalf("Init: %v", err)
	}
	mux := http.NewServeMux()
	for pat, h := range p.PublicRoutes() {
		mux.Handle(pat, h)
	}
	cookie, _ := adminUser(t, p, mux, "buyer@example.com", "free")

	body := getAs(mux, "/account", cookie).Body.String()
	for _, want := range []string{"€6.00/mo", "€19.00/mo"} {
		if !strings.Contains(body, want) {
			t.Errorf("the dashboard does not show %q; a paid plan must never be offered at a blank price", want)
		}
	}
}

const testGDPRSecret = "gdpr-e2e-secret-0123456789abcdef0123456789"

// The stack gates sign-in on the platform's document and then on each of the
// app's own, and an app that declares no `consents` contributes nothing.
// Sitebin renders no consent screen of its own, so this declaration is the
// only place its terms and its DPA exist as far as the sign-in is concerned.
func TestStackDeclarationCarriesConsents(t *testing.T) {
	t.Run("declared in order when configured", func(t *testing.T) {
		t.Setenv("SITEBIN_STACK_CONSENTS", `[
		  {"key":"terms","version":"2026-09-08","url":"https://sitebin.io/terms/","title":{"en":"Sitebin Terms of Service","de":"Sitebin Nutzungsbedingungen"}},
		  {"key":"dpa","version":"2026-09-08","url":"https://sitebin.io/dpa/","title":{"en":"Data Processing Agreement","de":"Auftragsverarbeitungsvertrag"}}
		]`)
		reg := stackProvider(t, "").stackDeclaration("sitebin")
		if len(reg.Consents) != 2 {
			t.Fatalf("consents = %+v", reg.Consents)
		}

		// The wire shape is the stack's `consents` block, verbatim — and
		// NEVER its `terms` shorthand: a payload carrying both is a 400, and
		// the shorthand has room for one document.
		b, err := json.Marshal(reg)
		if err != nil {
			t.Fatal(err)
		}
		var wire struct {
			Consents []struct {
				Key      string            `json:"key"`
				Version  string            `json:"version"`
				URL      string            `json:"url"`
				Title    map[string]string `json:"title"`
				Required *bool             `json:"required"`
			} `json:"consents"`
			Terms json.RawMessage `json:"terms"`
		}
		if err := json.Unmarshal(b, &wire); err != nil {
			t.Fatal(err)
		}
		if wire.Terms != nil {
			t.Fatalf("the payload must never carry `terms` beside `consents`: %s", b)
		}
		if len(wire.Consents) != 2 || wire.Consents[0].Key != "terms" || wire.Consents[1].Key != "dpa" {
			t.Fatalf("consents did not survive the wire in order: %s", b)
		}
		if wire.Consents[0].Version != "2026-09-08" || wire.Consents[0].URL != "https://sitebin.io/terms/" ||
			wire.Consents[0].Title["de"] != "Sitebin Nutzungsbedingungen" {
			t.Errorf("terms = %+v", wire.Consents[0])
		}
		if wire.Consents[1].URL != "https://sitebin.io/dpa/" || wire.Consents[1].Title["en"] != "Data Processing Agreement" {
			t.Errorf("dpa = %+v", wire.Consents[1])
		}
		// `required` unstated is `required` unsent: the default is the stack's.
		if wire.Consents[0].Required != nil || wire.Consents[1].Required != nil {
			t.Errorf("an unstated required must be absent from the wire: %s", b)
		}
	})

	// Same rule as licensing: the stack MERGES, so an absent list keeps what
	// the app already declared, and an empty one would tell the stack this
	// app asks for nothing.
	t.Run("omitted entirely when unconfigured", func(t *testing.T) {
		reg := stackProvider(t, "").stackDeclaration("sitebin")
		if reg.Consents != nil {
			t.Fatal("unconfigured consents must not be declared")
		}
		b, err := json.Marshal(reg)
		if err != nil {
			t.Fatal(err)
		}
		var wire map[string]json.RawMessage
		if err := json.Unmarshal(b, &wire); err != nil {
			t.Fatal(err)
		}
		for _, k := range []string{"consents", "terms"} {
			if _, present := wire[k]; present {
				t.Errorf("%s must be absent from the payload, not empty: %s", k, b)
			}
		}
	})
}

// The stack can only order a deletion or an export where it has been told to
// send it and what to sign it with. The URLs come from the SAME base URL as
// the OIDC callback, so the declared endpoint is the served one.
func TestStackDeclarationCarriesGDPR(t *testing.T) {
	t.Run("declared with the secret", func(t *testing.T) {
		reg := stackProvider(t, "").stackDeclaration("sitebin")
		if reg.GDPR == nil {
			t.Fatal("the gdpr block was not declared")
		}
		if reg.GDPR.DeleteUserURL != "http://sitebin.example/account/gdpr/delete" ||
			reg.GDPR.ExportUserDataURL != "http://sitebin.example/account/gdpr/export" ||
			reg.GDPR.SuspendUserURL != "http://sitebin.example/account/gdpr/suspend" ||
			reg.GDPR.WebhookSecret != testGDPRSecret {
			t.Errorf("gdpr = %+v", reg.GDPR)
		}
		b, err := json.Marshal(reg)
		if err != nil {
			t.Fatal(err)
		}
		var wire struct {
			GDPR *struct {
				Delete  string `json:"deleteUserUrl"`
				Export  string `json:"exportUserDataUrl"`
				Suspend string `json:"suspendUserUrl"`
				Secret  string `json:"webhookSecret"`
			} `json:"gdpr"`
		}
		if err := json.Unmarshal(b, &wire); err != nil {
			t.Fatal(err)
		}
		if wire.GDPR == nil || wire.GDPR.Delete == "" || wire.GDPR.Export == "" || wire.GDPR.Suspend == "" || wire.GDPR.Secret != testGDPRSecret {
			t.Fatalf("gdpr did not survive the wire in the stack's field names: %s", b)
		}
	})

	// No secret, no block — and no routes either (see gdpr_test.go). An
	// instance the stack could call but that could verify nothing must not
	// advertise itself.
	t.Run("omitted without a secret", func(t *testing.T) {
		t.Setenv("SITEBIN_ACCOUNT_MODE", "tiers")
		t.Setenv("SITEBIN_TIERS", stackTiersJSON)
		t.Setenv("SITEBIN_DEFAULT_TIER", "free")
		p := newProvider()
		if err := initT(t, p, &fakeHost{dir: t.TempDir(), sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}); err != nil {
			t.Fatalf("Init: %v", err)
		}
		reg := p.stackDeclaration("sitebin")
		if reg.GDPR != nil {
			t.Fatal("a gdpr block with no secret must not be declared")
		}
		b, _ := json.Marshal(reg)
		var wire map[string]json.RawMessage
		json.Unmarshal(b, &wire)
		if _, present := wire["gdpr"]; present {
			t.Errorf("gdpr must be absent from the payload: %s", b)
		}
	})
}

// The stack's hosted surfaces -- the consent gate, the account console and
// the plan page -- paint themselves from the app's declared theme. An
// instance that declares none is rendered in the stack's stock grey, which
// a customer reads as somebody else's product asking for their card.
// The account console draws "Back to Sitebin" only when referrer_uri is an
// address the client registered, so the dashboard's address is declared
// beside the callback.
func TestStackDeclarationRegistersTheDashboardAsAReturnAddress(t *testing.T) {
	p := stackProvider(t, "")
	reg := p.stackDeclaration("sitebin")
	want := p.baseURL() + "/account"
	found := false
	for _, u := range reg.Auth.RedirectURIs {
		if u == want {
			found = true
		}
	}
	if !found {
		t.Errorf("redirect URIs %v do not include the dashboard %s, so the console cannot link back", reg.Auth.RedirectURIs, want)
	}
}

// Keycloak sends the browser back after a sign-out only to an address the
// client registered for that (post.logout.redirect.uris), and shows an error
// page for any other. So the signed-out page is declared beside the callback,
// under the exact key the stack's strict schema knows.
func TestStackDeclarationRegistersTheSignedOutPage(t *testing.T) {
	p := stackProvider(t, "")
	b, err := json.Marshal(p.stackDeclaration("sitebin"))
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Auth map[string]json.RawMessage `json:"auth"`
	}
	if err := json.Unmarshal(b, &wire); err != nil {
		t.Fatal(err)
	}
	var got []string
	if err := json.Unmarshal(wire.Auth["postLogoutRedirectUris"], &got); err != nil {
		t.Fatalf("auth.postLogoutRedirectUris missing or not a list: %s", b)
	}
	if want := p.baseURL() + "/account/signed-out"; len(got) != 1 || got[0] != want {
		t.Errorf("postLogoutRedirectUris = %v, want [%s]", got, want)
	}
}

// When a login outlives the stack's sign-in flow -- Keycloak restarts a
// timed-out login form with the original state, long after the gate let the
// flow go -- the gate starts the sign-in again at the address the app
// declares here instead of ending on an error. It is the sign-in's own start,
// built from the same base as the callback, under the key the stack's strict
// schema knows.
func TestStackDeclarationDeclaresWhereASignInStarts(t *testing.T) {
	p := stackProvider(t, "")
	b, err := json.Marshal(p.stackDeclaration("sitebin"))
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Auth map[string]json.RawMessage `json:"auth"`
	}
	if err := json.Unmarshal(b, &wire); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := json.Unmarshal(wire.Auth["initiateLoginUri"], &got); err != nil {
		t.Fatalf("auth.initiateLoginUri missing or not a string: %s", b)
	}
	if want := p.baseURL() + "/account/auth/oidc"; got != want {
		t.Errorf("initiateLoginUri = %q, want %q", got, want)
	}
}

func TestStackDeclarationCarriesSitebinsOwnBrand(t *testing.T) {
	p := stackProvider(t, "")
	reg := p.stackDeclaration("sitebin")
	if reg.Theme == nil {
		t.Fatal("the declaration carries no theme; the plan page would not be branded as Sitebin")
	}
	if reg.Theme.DisplayName != "Sitebin" {
		t.Errorf("displayName = %q, want Sitebin", reg.Theme.DisplayName)
	}
	if reg.Theme.PrimaryColor != "#f5b84d" || reg.Theme.BackgroundColor != "#0a0e18" {
		t.Errorf("colours = %q on %q, want the amber claim-ticket accent #f5b84d on #0a0e18",
			reg.Theme.PrimaryColor, reg.Theme.BackgroundColor)
	}
	wantIcon := p.baseURL() + "/_sitebin/assets/static/favicon.svg"
	if reg.Theme.FaviconURL != wantIcon {
		t.Errorf("faviconUrl = %q, want %q (the icon the instance itself serves)", reg.Theme.FaviconURL, wantIcon)
	}
	body, _ := json.Marshal(reg)
	if !strings.Contains(string(body), `"theme":{`) {
		t.Errorf("the theme is not serialised into the registration: %s", body)
	}
}

// Without a logo and a stylesheet of its own, the stack's sign-in page shows
// its operator's mark in a white circle and paints the button white whatever
// primaryColor says -- its sheet hard-codes #kc-login. The logo is the same
// bin mark the dashboard and the tab show; the stylesheet is the claim-ticket
// look, and travels under the keys the stack's strict theme schema knows.
func TestStackThemeCarriesTheLogoAndTheSignInStylesheet(t *testing.T) {
	p := stackProvider(t, "")
	reg := p.stackDeclaration("sitebin")
	if reg.Theme == nil {
		t.Fatal("no theme declared")
	}
	if want := p.baseURL() + "/_sitebin/assets/static/favicon.svg"; reg.Theme.LogoURL != want {
		t.Errorf("logoUrl = %q, want %q", reg.Theme.LogoURL, want)
	}
	if !strings.Contains(reg.Theme.CustomCSS, "html.login-pf") {
		t.Fatalf("customCss does not carry the sign-in stylesheet: %.200q", reg.Theme.CustomCSS)
	}

	b, _ := json.Marshal(reg)
	var wire struct {
		Theme map[string]json.RawMessage `json:"theme"`
	}
	if err := json.Unmarshal(b, &wire); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"logoUrl", "customCss"} {
		if _, ok := wire.Theme[key]; !ok {
			t.Errorf("theme.%s missing from the payload", key)
		}
	}
}

// The stack's theme schema refuses a customCss over 50,000 characters, and a
// refused registration converges nothing -- not the redirect URIs, not the
// tiers. The comments are for this repo, not for every sign-in page, so they
// are stripped on the way out.
func TestSignInStylesheetFitsTheStacksLimit(t *testing.T) {
	css := sitebinTheme("https://app.example").CustomCSS
	if n := len([]rune(css)); n == 0 || n > 50_000 {
		t.Fatalf("customCss is %d characters; the stack takes 1..50000", n)
	}
	if strings.Contains(css, "/*") || strings.Contains(css, "*/") {
		t.Error("customCss still carries comments")
	}
	if strings.Count(css, "{") != strings.Count(css, "}") {
		t.Error("customCss braces do not balance after stripping")
	}
}

// Before injecting it, the stack rewrites a custom stylesheet so it cannot
// load or send anything from a password page: url(...) becomes `none`, an
// import rule is cut to the next semicolon, expression(/behavior/-moz-binding
// are defused. Anything here that matches those patterns would silently change
// meaning on the way -- an import rule's cut even runs through a comment's end
// and swallows the rules after it -- so the file must not contain them at
// all, comments included. The gateway's and the portal's pages write the
// sheet into a <style> on the server and escape every `<` on the way, so a
// rule that needed one would not survive either.
func TestSignInStylesheetSurvivesTheStacksFilter(t *testing.T) {
	stack := []*regexp.Regexp{
		regexp.MustCompile(`(?i)@import`),
		regexp.MustCompile(`(?i)url\s*\(`),
		regexp.MustCompile(`(?i)expression\s*\(`),
		regexp.MustCompile(`(?i)-moz-binding\s*:`),
		regexp.MustCompile(`(?i)behavior\s*:`),
		regexp.MustCompile(`<`),
	}
	for _, re := range stack {
		if loc := re.FindStringIndex(keycloakThemeSource); loc != nil {
			t.Errorf("keycloak-theme.css contains %q at byte %d, which the stack rewrites",
				keycloakThemeSource[loc[0]:loc[1]], loc[0])
		}
	}
}

// The stack applies the same customCss to three families of pages, and each
// says which it is: the Keycloak login flow (html.login-pf), the
// auth-gateway's account selector and consent pages (html[data-ss-page]),
// and the portal's plan and order pages (html[data-ss-portal-page]) -- the
// hooks of section 11.5 of docs/auth-gateway-api.md in the saas-stack repo.
// It also injects it into the Keycloak account console (a PatternFly 5 React
// app) when a user arrives there from the dashboard, which carries none of
// them. Every rule is therefore scoped to one of the three, or it would
// restyle the console.
func TestStackStylesheetIsScopedToItsOwnPages(t *testing.T) {
	css := sitebinTheme("https://app.example").CustomCSS
	scopes := []string{
		"html.login-pf",
		"html[data-ss-page]", `html[data-ss-page=`, `html[data-ss-page^=`,
		"html[data-ss-portal-page]", `html[data-ss-portal-page=`,
	}
	for _, sel := range cssSelectors(t, css) {
		scoped := false
		for _, scope := range scopes {
			if strings.HasPrefix(sel, scope) {
				scoped = true
				break
			}
		}
		if !scoped {
			t.Errorf("selector %q is not scoped to the login, gateway or portal pages", sel)
		}
	}
}

// The gateway's and portal's rules are written as one nested block per
// family, which is what keeps the sheet under the stack's cap. Nested rules
// stay one level deep and every nested selector starts with `&`: browsers
// from before relaxed nesting (Chrome 112-119, Safari 16.5-17.1) refuse a
// nested selector that starts with a type such as `body` or `main`.
func TestStackStylesheetNestsOnlyOneLevelBehindAnAmpersand(t *testing.T) {
	css := sitebinTheme("https://app.example").CustomCSS
	nested := cssNestedSelectors(t, css)
	if len(nested) == 0 {
		t.Fatal("no nested rules found; the gateway and portal rules are missing")
	}
	for _, sel := range nested {
		if !strings.HasPrefix(sel, "&") {
			t.Errorf("nested selector %q does not start with &", sel)
		}
	}
}

// The look reaches every page a Sitebin customer meets on the stack, not
// only the login: the account selector and consent gate, and the plan and
// order pages with their widgets.
func TestStackStylesheetDressesTheGatewayAndPortalPages(t *testing.T) {
	css := sitebinTheme("https://app.example").CustomCSS
	have := map[string]bool{}
	for _, sel := range cssSelectors(t, css) {
		have[sel] = true
	}
	for _, want := range []string{"html[data-ss-page]", "html[data-ss-portal-page]", `html[data-ss-portal-page="order"]`} {
		if !have[want] {
			t.Errorf("no rules for %s", want)
		}
	}
	for _, hook := range []string{"saas-pricing::part(card)", "saas-subscription::part(card)", "::part(button-primary)", "--saas-theme-text"} {
		if !strings.Contains(css, hook) {
			t.Errorf("the widgets are not styled through %s", hook)
		}
	}
}

// cssSelectors returns every top-level selector of every style rule in css,
// descending into @media and @supports and skipping @keyframes, whose steps
// are not selectors. A nested rule is part of its parent's body and is not
// returned (cssNestedSelectors has those). It is only as clever as the
// stylesheet above needs: no strings containing braces.
func cssSelectors(t *testing.T, css string) []string {
	t.Helper()
	sels, _ := cssWalk(t, css)
	return sels
}

// cssNestedSelectors returns the selectors of the rules nested in a style
// rule's body, failing on nesting deeper than one level.
func cssNestedSelectors(t *testing.T, css string) []string {
	t.Helper()
	_, nested := cssWalk(t, css)
	return nested
}

func cssWalk(t *testing.T, css string) (out, nested []string) {
	t.Helper()
	// nestedIn collects the nested rules of one style rule's body: the text
	// before each top-level brace, back to the previous `;` or `}`.
	nestedIn := func(body string) {
		depth, start := 0, 0
		for i := 0; i < len(body); i++ {
			switch body[i] {
			case '{':
				if depth == 0 {
					nested = append(nested, splitSelectors(strings.TrimSpace(body[start:i]))...)
				}
				depth++
				if depth > 1 {
					t.Errorf("rule nested more than one level deep near %.80q", body[start:i])
				}
			case '}':
				depth--
				if depth == 0 {
					start = i + 1
				}
			case ';':
				if depth == 0 {
					start = i + 1
				}
			}
		}
	}
	var walk func(s string)
	walk = func(s string) {
		for {
			open := strings.IndexByte(s, '{')
			if open < 0 {
				if strings.TrimSpace(s) != "" {
					t.Fatalf("trailing text outside a rule: %.80q", s)
				}
				return
			}
			prelude := strings.TrimSpace(s[:open])
			depth, end := 0, -1
			for i := open; i < len(s); i++ {
				switch s[i] {
				case '{':
					depth++
				case '}':
					depth--
				}
				if depth == 0 {
					end = i
					break
				}
			}
			if end < 0 {
				t.Fatalf("unbalanced block after %.80q", prelude)
			}
			body := s[open+1 : end]
			switch {
			case strings.HasPrefix(prelude, "@keyframes"):
			case strings.HasPrefix(prelude, "@media"), strings.HasPrefix(prelude, "@supports"):
				walk(body)
			case strings.HasPrefix(prelude, "@"):
				t.Errorf("unexpected at-rule %q", prelude)
			default:
				out = append(out, splitSelectors(prelude)...)
				nestedIn(body)
			}
			s = s[end+1:]
		}
	}
	walk(css)
	if len(out) == 0 {
		t.Fatal("no selectors found")
	}
	return out, nested
}

// splitSelectors splits a selector list at its top-level commas, leaving
// the ones inside :is(...) and :not(...) alone.
func splitSelectors(list string) []string {
	var out []string
	depth, start := 0, 0
	for i, c := range list {
		switch c {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, strings.TrimSpace(list[start:i]))
				start = i + 1
			}
		}
	}
	return append(out, strings.TrimSpace(list[start:]))
}

func TestRegistrationCarriesCLIClientOnlyWhenConfigured(t *testing.T) {
	decl := func(clientID string) stackRegistration {
		p := stackProvider(t, "")
		// The declaration only reads the host; a full MCP OAuth Init needs a live issuer.
		p.host = &fakeHost{dir: t.TempDir(), sites: &fakeSites{infos: map[string]ext.SiteInfo{}}, mcpIssuer: "https://auth.example/realms/x", gitClientID: clientID}
		return p.stackDeclaration("sitebin")
	}
	if reg := decl(""); reg.MCP == nil || reg.MCP.CLIClient != nil {
		t.Fatalf("without a client id: MCP=%+v", reg.MCP)
	}
	reg := decl("sitebin-git")
	if reg.MCP == nil || reg.MCP.CLIClient == nil || reg.MCP.CLIClient.ClientID != "sitebin-git" || reg.MCP.CLIClient.DisplayName != "Sitebin Git" {
		t.Fatalf("with a client id: %+v", reg.MCP)
	}
	b, _ := json.Marshal(reg.MCP)
	if !strings.Contains(string(b), `"cliClient":{"clientId":"sitebin-git","displayName":"Sitebin Git"}`) {
		t.Errorf("json = %s", b)
	}
}

// The consent screen reads a scope's text in the reader's language: the
// stack writes one Keycloak text per locale the declaration names, so each
// scope carries English and German (stack spec 2026-11-04-cli-client-consent-screen).
func TestRegistrationScopesCarryEnglishAndGerman(t *testing.T) {
	p := stackProvider(t, "")
	p.host = &fakeHost{dir: t.TempDir(), sites: &fakeSites{infos: map[string]ext.SiteInfo{}}, mcpIssuer: "https://auth.example/realms/x"}
	reg := p.stackDeclaration("sitebin")
	if reg.MCP == nil || len(reg.MCP.Scopes) == 0 {
		t.Fatalf("MCP = %+v", reg.MCP)
	}
	want := map[string]map[string]string{
		mcp.ScopeRead:  {"en": "View your sites", "de": "Deine Seiten ansehen"},
		mcp.ScopeWrite: {"en": "Create and change sites", "de": "Seiten anlegen und ändern"},
	}
	for _, s := range reg.MCP.Scopes {
		w, ok := want[s.Name]
		if !ok {
			t.Errorf("unexpected scope %q", s.Name)
			continue
		}
		for loc, text := range w {
			if s.DisplayName[loc] != text {
				t.Errorf("%s displayName[%s] = %q, want %q", s.Name, loc, s.DisplayName[loc], text)
			}
		}
		delete(want, s.Name)
	}
	if len(want) != 0 {
		t.Errorf("scopes missing: %v", want)
	}
}

func TestTierFeaturesNameTheAccountStorage(t *testing.T) {
	lines := func(tier eeconfig.Tier) []string {
		var out []string
		for _, f := range tierFeatures(tier) {
			out = append(out, f["en"])
		}
		return out
	}
	got := lines(eeconfig.Tier{ID: "pro", MaxSites: 100, MaxAccountBytes: 10 << 30, MaxSiteBytes: 1 << 30})
	want := []string{"Up to 100 sites", "10 GB storage in total", "1024 MB per site"}
	if len(got) < 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("features = %q, want to start with %q", got, want)
	}
	if got := lines(eeconfig.Tier{ID: "free", MaxAccountBytes: 100 << 20}); len(got) == 0 || got[0] != "100 MB storage in total" {
		t.Fatalf("features = %q, want 100 MB storage in total", got)
	}
}
