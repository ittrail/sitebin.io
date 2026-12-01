//go:build ee

package ee

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/ee/eeconfig"
	"github.com/ittrail/sitebin.io/internal/mcp"
)

// Self-registration against the IT-Trail SaaS Stack.
//
// The point is that deploying Sitebin is enough: it announces itself to the
// stack on every start, and auth, billing and MCP are configured from what it
// declares. Nobody opens the stack's admin portal to wire up a new instance.
//
// Two rules shape what is in the declaration.
//
// **Sitebin declares only what it alone knows**: its identity, the OIDC
// redirect URI it will actually use, its tier catalogue, and its MCP resource
// and scopes. Identity providers, password policy, MFA and realm registration
// are realm-wide settings shared with every other app on the stack — an app
// that declared them would overwrite an operator's choice on each restart, and
// every other app's with it.
//
// **It declares a catalogue, and the money in it is configuration, never
// code.** The declaration carries the tier AMOUNTS, because PayGate's contract
// is that the app states the amount and the stack creates the product in
// whatever processor it uses — there is no field for a price id an operator
// made by hand. What the amounts are is never decided here: they come from the
// instance's tiers.json (the operator's, outside this repo), so
// changing a price is an instance-configuration change, not a release. The
// same holds for the licence entitlements below.

// stackRegistration is the subset of the stack's onboarding contract Sitebin
// fills in. Fields the stack owns are absent by design, not by omission.
type stackRegistration struct {
	AppID       string `json:"app_id"`
	DisplayName string `json:"display_name"`
	Domain      string `json:"domain,omitempty"`
	Auth        struct {
		RedirectURIs []string `json:"redirectUris"`
		WebOrigins   []string `json:"webOrigins,omitempty"`
		// PostLogoutRedirectURIs is where the identity provider may send the
		// browser back after a sign-out (the stack writes it to the Keycloak
		// client's post.logout.redirect.uris); Keycloak shows an error page
		// for any address not registered there. The stack's registration
		// schema is strict: this field may only be declared to a stack that
		// knows it, or the whole registration is refused.
		PostLogoutRedirectURIs []string `json:"postLogoutRedirectUris,omitempty"`
		// InitiateLoginURI is where a sign-in starts (OIDC Core § 4's
		// initiate_login_uri). The stack's consent gate sends the browser
		// here when a login comes back to a flow that expired under the
		// login form, so the sign-in starts again and completes from the
		// session that login created, instead of ending on an error. Strict
		// schema: only to a stack that knows the field.
		InitiateLoginURI string `json:"initiateLoginUri,omitempty"`
	} `json:"auth"`
	Billing *stackBilling `json:"billing,omitempty"`
	MCP     *stackMCP     `json:"mcp,omitempty"`
	// The look of every surface the stack hosts on Sitebin's behalf: the
	// sign-in and registration pages, the consent gate, the account console
	// when it is opened from the dashboard, and the plan page where the card
	// is taken. The stack paints them from this block and renders its own
	// stock grey for an app that declares none -- which a customer reads as
	// somebody else's product asking for their money. It is Sitebin's own
	// palette (web/static/app.css), not a setting: the instance knows what it
	// looks like.
	Theme *stackTheme `json:"theme,omitempty"`
	// Licensing tells the stack what a Sitebin Enterprise licence is WORTH:
	// the entitlements each plan carries and how long a lapsed one stays
	// usable. Sitebin only ever verifies a licence; the stack mints it, so
	// without this block it mints one with no entitlements — and absent
	// entitlements mean UNLIMITED (ee/licensing), which is how the pricing
	// axis the website sells by (custom-domain cap per licence tier) went
	// unenforced. Omitted when unconfigured rather than sent empty, because
	// the stack's convergence MERGES: a block that is absent keeps what the
	// app already had, and an empty one would wipe it.
	Licensing *eeconfig.StackLicensing `json:"licensing,omitempty"`
	// Consents are this deployment's own consent documents — its terms of
	// service and its data processing agreement, on the hosted instance. The
	// stack's consent gate collects the platform's document once per user and
	// then each of these once per app, in this order, inside the sign-in, and
	// this list is the whole of Sitebin's side of it: no page, no endpoint, no
	// callback. Sitebin must never render a consent screen of its own; if it
	// does, this declaration is what is wrong.
	//
	// It is the stack's `consents` block and NEVER its `terms` shorthand:
	// `terms` is exactly one document keyed "terms", a second document has
	// nowhere to go in it, and a payload carrying both is refused outright.
	//
	// Omitted when unconfigured rather than sent empty, for the same reason
	// Licensing is: the stack's convergence MERGES, so an absent list keeps
	// what the app already declared, and an empty one means "this app asks
	// for nothing" — a real state, but one an operator sets on purpose on the
	// stack, not by leaving a variable blank.
	Consents []eeconfig.StackConsent `json:"consents,omitempty"`
	// GDPR is where the stack orders a deletion (Art. 17) or an export
	// (Art. 20) of one user's data, and the secret it signs those orders
	// with. The URLs are built from the same base URL as the OIDC callback,
	// so what is declared and what is served cannot disagree; the secret is
	// SITEBIN_STACK_GDPR_SECRET. Omitted when no secret is configured, in
	// which case the endpoints are not mounted either — a URL the stack can
	// call but nothing can verify would be worse than none.
	GDPR *stackGDPR `json:"gdpr,omitempty"`
}

type stackTheme struct {
	DisplayName     string `json:"displayName"`
	PrimaryColor    string `json:"primaryColor"`
	SecondaryColor  string `json:"secondaryColor,omitempty"`
	BackgroundColor string `json:"backgroundColor"`
	LogoURL         string `json:"logoUrl,omitempty"`
	FaviconURL      string `json:"faviconUrl,omitempty"`
	// CustomCSS is appended after the stack's own sheet on the Keycloak
	// sign-in pages, the stack's account selector and consent pages, its
	// hosted plan and order pages (and in the account console, where it must
	// do nothing). The colours above reach only a few custom properties --
	// the stack's sheet hard-codes the sign-in button white -- so this is
	// what actually makes those pages Sitebin's. See keycloak-theme.css for
	// the rules it has to follow.
	CustomCSS string `json:"customCss,omitempty"`
}

type stackGDPR struct {
	DeleteUserURL     string `json:"deleteUserUrl"`
	ExportUserDataURL string `json:"exportUserDataUrl"`
	// SuspendUserURL is where the stack's "Suspend user" reaches this app
	// (suspend.go), signed with the same secret. The stack's registration
	// schema is strict: this field may only be declared to a stack that
	// knows it, or the whole registration is refused.
	SuspendUserURL string `json:"suspendUserUrl"`
	WebhookSecret  string `json:"webhookSecret"`
}

type stackBilling struct {
	TierAfterRegistration string `json:"tierAfterRegistration,omitempty"`
	// What follows the stack account's prefix on a customer's card
	// statement: "ITTRAIL* SITEBIN" instead of the account's name alone,
	// which every app on the stack shares. The stack accepts 1-10 Latin
	// letters, digits, spaces and . & -.
	StatementDescriptorSuffix string      `json:"statementDescriptorSuffix,omitempty"`
	Tiers                     []stackTier `json:"tiers"`
}

// statementDescriptorSuffix is the product's name on card statements.
const statementDescriptorSuffix = "SITEBIN"

type stackTier struct {
	Key         string              `json:"key"`
	DisplayName map[string]string   `json:"displayName"`
	Features    []map[string]string `json:"features,omitempty"`

	// The AMOUNT, never a provider price id. The stack creates the product in
	// whatever processor it uses; a tier with no amount creates none, which is
	// how free tiers and not-yet-priced plans declare themselves.
	MonthlyPrice string `json:"monthlyPrice,omitempty"`
	AnnualPrice  string `json:"annualPrice,omitempty"`
	Currency     string `json:"currency,omitempty"`

	// Featured is the plan the stack's hosted pricing page leads with. The
	// stack takes it per tier and has no field for a sort order: the order of
	// the tiers array IS the order, so declaring the catalogue in tiers.json
	// order is what makes the page's order deliberate rather than accidental.
	Featured bool `json:"featured,omitempty"`

	// Listed is sent only as false. The stack stores `listed !== false` on
	// every registration, so an absent field lists the tier, and a listed
	// tier's declaration stays what it always was.
	Listed *bool `json:"listed,omitempty"`
}

type stackMCP struct {
	ResourceURL string     `json:"resourceUrl"`
	Scopes      []mcpScope `json:"scopes"`
	DCR         *stackDCR  `json:"dcr,omitempty"`

	// CLIClient asks the stack to create a public client for the Git
	// Credential Manager, so the Git tab can offer account sign-in.
	CLIClient *stackCLIClient `json:"cliClient,omitempty"`
}

type stackCLIClient struct {
	ClientID    string `json:"clientId"`
	DisplayName string `json:"displayName"`
}

type mcpScope struct {
	Name        string            `json:"name"`
	DisplayName map[string]string `json:"displayName,omitempty"`
}

type stackDCR struct {
	Enabled         bool `json:"enabled"`
	MaxClients      int  `json:"maxClients,omitempty"`
	ConsentRequired bool `json:"consentRequired"`
}

// registerWithStack announces this instance to the stack.
//
// It never blocks startup and never fails it. A stack that is briefly
// unreachable must not stop Sitebin from serving sites: the registration is
// convergent, so the next restart makes the same declaration true again.
func (p *provider) registerWithStack() {
	reg := p.cfg.StackRegistration
	if reg == nil {
		return
	}
	body := p.stackDeclaration(reg.AppID)

	go func() {
		// Only the writer of the current epoch speaks for a cluster: a node
		// that is not (or hands over) leaves the declaration to the writer,
		// which makes it on its own start.
		if !p.writer() {
			slog.Info("stack self-registration skipped: this node is not the cluster's writer", "app", reg.AppID)
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := postRegistration(ctx, reg, body); err != nil {
			slog.Error("stack self-registration failed; sitebin is serving anyway",
				"url", reg.URL, "app", reg.AppID, "err", err)
			return
		}
		consents := make([]string, 0, len(body.Consents))
		for _, c := range body.Consents {
			consents = append(consents, c.Key+"@"+c.Version)
		}
		slog.Info("registered with the saas stack", "app", reg.AppID, "url", reg.URL,
			"tiers", len(body.Billing.Tiers), "mcp", body.MCP != nil,
			"consents", strings.Join(consents, ","), "gdpr", body.GDPR != nil)
	}()
}

// stackDeclaration builds what this instance is, from what it is actually
// configured with — so the declaration cannot drift from the running config.
func (p *provider) stackDeclaration(appID string) stackRegistration {
	base := p.host.BaseURL()

	var reg stackRegistration
	reg.AppID = appID
	reg.DisplayName = "Sitebin"
	reg.Domain = p.host.BaseDomain()
	// The generic-OIDC callback, built the same way handleOAuthStart builds it,
	// so a declared URI and a used URI cannot disagree.
	// The dashboard beside the callback: it is the account console's return
	// address (referrer_uri), which Keycloak honours only for a registered one.
	reg.Auth.RedirectURIs = []string{base + "/account/auth/oidc/callback", base + "/account"}
	reg.Auth.WebOrigins = []string{base}
	// The page every sign-out ends on, from the same base as the callback and
	// the same constant the logout builds post_logout_redirect_uri from.
	reg.Auth.PostLogoutRedirectURIs = []string{base + signedOutPath}
	// The start of that same sign-in, beside its callback: a plain GET that
	// goes straight to the issuer, which finds the session the stranded
	// login created and hands the browser back at once.
	reg.Auth.InitiateLoginURI = base + "/account/auth/oidc"
	reg.Theme = sitebinTheme(base)

	// Declared in catalogue order, because that IS the order the stack renders
	// them in — it derives the sort from the array and takes no sortOrder
	// field. tiers.json is written cheapest-first for exactly this reason.
	tiers := make([]stackTier, 0, len(p.cfg.Tiers))
	for _, t := range p.cfg.Tiers {
		st := stackTier{
			Key:         t.ID,
			DisplayName: map[string]string{"en": tierLabel(t)},
			Features:    tierFeatures(t),
			Featured:    t.Featured,
		}
		if t.Unlisted() {
			unlisted := false
			st.Listed = &unlisted
		}
		if amount, currency, ok := t.Price.Amount(); ok {
			st.MonthlyPrice = amount
			st.Currency = currency
			st.AnnualPrice = t.Price.Annual
		}
		tiers = append(tiers, st)
	}
	reg.Billing = &stackBilling{
		TierAfterRegistration:     p.cfg.DefaultTier,
		StatementDescriptorSuffix: statementDescriptorSuffix,
		Tiers:                     tiers,
	}

	// Only when configured. See stackRegistration.Licensing: an empty block is
	// worse than no block, because the stack merges.
	if p.cfg.StackRegistration != nil {
		reg.Licensing = p.cfg.StackRegistration.Licensing
		reg.Consents = p.cfg.StackRegistration.Consents
	}
	// The GDPR endpoints, at the paths gdprRoutes mounts them on and from the
	// same base URL as the callback above, so the stack is told exactly where
	// the running instance answers.
	if p.cfg.GDPRSecret != "" {
		reg.GDPR = &stackGDPR{
			DeleteUserURL:     base + gdprDeletePath,
			ExportUserDataURL: base + gdprExportPath,
			SuspendUserURL:    base + gdprSuspendPath,
			WebhookSecret:     p.cfg.GDPRSecret,
		}
	}

	// MCP is declared only where it is actually served, and the resource comes
	// from the same place the resource server validates against.
	if resource := p.host.MCPResource(); resource != "" && p.host.MCPOAuthIssuer() != "" {
		scopes := make([]mcpScope, 0, len(mcp.AllScopes))
		for _, s := range mcp.AllScopes {
			scopes = append(scopes, mcpScope{Name: s, DisplayName: scopeLabels(s)})
		}
		reg.MCP = &stackMCP{
			ResourceURL: resource,
			Scopes:      scopes,
			DCR:         &stackDCR{Enabled: true, MaxClients: 500, ConsentRequired: true},
		}
		if id := p.host.GitOAuthClientID(); id != "" {
			reg.MCP.CLIClient = &stackCLIClient{ClientID: id, DisplayName: "Sitebin Git"}
		}
	}
	return reg
}

func tierLabel(t eeconfig.Tier) string {
	if strings.TrimSpace(t.Label) != "" {
		return t.Label
	}
	return t.ID
}

// planBytes is a plan's byte figure as a pricing line says it: whole
// gigabytes as GB, else megabytes ("10 GB", "100 MB").
func planBytes(n int64) string {
	if n >= 1<<30 && n%(1<<30) == 0 {
		return fmt.Sprintf("%d GB", n>>30)
	}
	return fmt.Sprintf("%d MB", n>>20)
}

// tierFeatures turns the quota bundle into the human lines a pricing page or a
// consent screen can show. Zero means "inherit the instance global", which is
// not a promise worth printing, so those are skipped.
func tierFeatures(t eeconfig.Tier) []map[string]string {
	var out []map[string]string
	add := func(s string) { out = append(out, map[string]string{"en": s}) }

	if t.MaxSites > 0 {
		add(fmt.Sprintf("Up to %d sites", t.MaxSites))
	}
	if t.MaxAccountBytes > 0 {
		add(planBytes(t.MaxAccountBytes) + " storage in total")
	}
	if t.MaxSiteBytes > 0 {
		add(fmt.Sprintf("%d MB per site", t.MaxSiteBytes/(1<<20)))
	}
	if t.MaxFiles > 0 {
		add(fmt.Sprintf("%d files per site", t.MaxFiles))
	}
	if t.MaxExpiryDays > 0 {
		add(fmt.Sprintf("Sites live %d days", t.MaxExpiryDays))
	}
	if t.CustomDomains > 0 {
		add(fmt.Sprintf("%d custom domains", t.CustomDomains))
	}
	if t.WebDAV {
		add("WebDAV")
	}
	if t.Sharing {
		add("Transfer and share sites")
	}
	return out
}

// scopeLabels is what the consent screen shows for a scope, per locale. The
// stack writes one Keycloak text per locale named here, and Keycloak shows the
// reader's, so a German page is German throughout rather than Keycloak's own
// lines in German beside ours in English.
func scopeLabels(scope string) map[string]string {
	switch scope {
	case mcp.ScopeRead:
		return map[string]string{"en": "View your sites", "de": "Deine Seiten ansehen"}
	case mcp.ScopeWrite:
		return map[string]string{"en": "Create and change sites", "de": "Seiten anlegen und ändern"}
	}
	return map[string]string{"en": scope}
}

func postRegistration(ctx context.Context, reg *eeconfig.StackConfig, body stackRegistration) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(reg.URL, "/")+"/api/v1/apps", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+reg.AdminKey)

	res, err := registrationClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		return nil
	}
	var buf bytes.Buffer
	buf.ReadFrom(io.LimitReader(res.Body, 64<<10))
	return fmt.Errorf("stack returned %d: %s", res.StatusCode, strings.TrimSpace(buf.String()))
}

// registrationClient bounds the self-registration call on its own, over and
// above the context: a stack that accepts the connection and never answers
// must not hold the goroutine, and an error body is read to a limit.
var registrationClient = &http.Client{Timeout: 30 * time.Second}

// sitebinTheme is the claim-ticket look -- deep-space ink with the amber
// accent -- as the stack's theme declaration. The values are app.css's
// tokens (--bg, --amber, --amber-deep); the icon is the one the instance
// serves on its own base host, so the sign-in page, the plan page and the
// browser tab show the same bin mark as the dashboard the customer came from.
func sitebinTheme(base string) *stackTheme {
	icon := base + "/_sitebin/assets/static/favicon.svg"
	return &stackTheme{
		DisplayName:     "Sitebin",
		PrimaryColor:    "#f5b84d",
		SecondaryColor:  "#d99a26",
		BackgroundColor: "#0a0e18",
		LogoURL:         icon,
		FaviconURL:      icon,
		CustomCSS:       keycloakThemeCSS,
	}
}

// keycloakThemeSource is the stylesheet for the stack's pages (sign-in,
// account selector, consent, plan, order) as it is kept in this repo,
// comments and all.
//
//go:embed keycloak-theme.css
var keycloakThemeSource string

// keycloakThemeCSS is what is declared: the same rules without the comments,
// which are for whoever edits the file, not for every sign-in page that
// fetches it -- and the stack caps customCss at 50,000 characters.
var keycloakThemeCSS = stripCSSComments(keycloakThemeSource)

var (
	cssComment   = regexp.MustCompile(`(?s)/\*.*?\*/`)
	cssBlankRuns = regexp.MustCompile(`\n[ \t]*(\n[ \t]*)+`)
)

func stripCSSComments(css string) string {
	css = cssComment.ReplaceAllString(css, "")
	return strings.TrimSpace(cssBlankRuns.ReplaceAllString(css, "\n"))
}
