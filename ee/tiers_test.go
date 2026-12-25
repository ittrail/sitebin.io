//go:build ee

package ee

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/account"
	"github.com/ittrail/sitebin.io/ee/eeconfig"
	"github.com/ittrail/sitebin.io/internal/cleanup"
	"github.com/ittrail/sitebin.io/internal/config"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/httpapi"
	"github.com/ittrail/sitebin.io/internal/store"
)

const tiersJSON = `[
  {"id":"free","label":"Free","max_site_bytes":1000,"max_files":10,"max_sites":1,"webdav":false,"custom_domains":0,"max_expiry_days":7},
  {"id":"pro","label":"Pro","max_site_bytes":5000000,"max_files":500,"max_sites":50,"webdav":true,"custom_domains":5,"max_expiry_days":0,"price":{"stripe":"price_x"}}
]`

func setupTiers(t *testing.T) *provider {
	t.Helper()
	t.Setenv("SITEBIN_ACCOUNT_MODE", "tiers")
	t.Setenv("SITEBIN_TIERS", tiersJSON)
	t.Setenv("SITEBIN_DEFAULT_TIER", "free")
	p := newProvider()
	host := &fakeHost{dir: t.TempDir(), sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}
	if err := initT(t, p, host); err != nil {
		t.Fatalf("Init: %v", err)
	}
	return p
}

func TestTierGrantCarriesCaps(t *testing.T) {
	p := setupTiers(t)
	acc, err := p.local.Signup("free@example.com", "password123", p.tierForNewAccount())
	if err != nil {
		t.Fatal(err)
	}
	if acc.Tier != "free" {
		t.Fatalf("new account tier = %q, want free", acc.Tier)
	}
	grant, err := p.grantForAccount(acc)
	if err != nil {
		t.Fatalf("grant: %v", err)
	}
	if grant.OwnerAccountID != acc.ID || grant.MaxSiteBytes != 1000 || grant.MaxFiles != 10 ||
		grant.MaxCustomDomain == nil || *grant.MaxCustomDomain != 0 || grant.MaxExpiryDays != 7 ||
		grant.WebDAV == nil || *grant.WebDAV {
		t.Errorf("free tier caps wrong: %+v", grant)
	}
}

func TestTierMaxSitesEnforced(t *testing.T) {
	p := setupTiers(t)
	acc, _ := p.local.Signup("cap@example.com", "password123", p.tierForNewAccount())

	// first site allowed
	if _, err := p.grantForAccount(acc); err != nil {
		t.Fatalf("first grant: %v", err)
	}
	// simulate owning one site (free tier max_sites=1)
	linkOwned(p, acc, "abcdefghijklmnopqrstuvwxyz")
	p.host.Sites().(*fakeSites).site("abcdefghijklmnopqrstuvwxyz")

	_, err := p.grantForAccount(acc)
	var ce *ext.CreateError
	if !errors.As(err, &ce) || ce.Status != 403 {
		t.Fatalf("expected 403 max-sites CreateError, got %v", err)
	}
}

func TestTierAnonymousUsesAnonTier(t *testing.T) {
	t.Setenv("SITEBIN_ACCOUNT_MODE", "tiers")
	t.Setenv("SITEBIN_TIERS", tiersJSON)
	t.Setenv("SITEBIN_DEFAULT_TIER", "free")
	t.Setenv("SITEBIN_ANON_TIER", "free")
	p := newProvider()
	if err := initT(t, p, &fakeHost{dir: t.TempDir(), sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}); err != nil {
		t.Fatal(err)
	}
	grant, err := p.AuthorizeCreate(httptest.NewRequest("POST", "/api/sites", nil))
	if err != nil {
		t.Fatalf("anonymous with anon tier should be allowed: %v", err)
	}
	if grant.OwnerAccountID != "" || grant.MaxSiteBytes != 1000 {
		t.Errorf("anon grant wrong: %+v", grant)
	}
}

func TestTierAnonymousBlockedWithoutAnonTier(t *testing.T) {
	p := setupTiers(t) // no SITEBIN_ANON_TIER
	_, err := p.AuthorizeCreate(httptest.NewRequest("POST", "/api/sites", nil))
	var ce *ext.CreateError
	if !errors.As(err, &ce) || ce.Status != 401 {
		t.Fatalf("expected 401, got %v", err)
	}
}

func TestSelfSelectTier(t *testing.T) {
	t.Setenv("SITEBIN_ACCOUNT_MODE", "tiers")
	t.Setenv("SITEBIN_TIERS", tiersJSON)
	t.Setenv("SITEBIN_DEFAULT_TIER", "free")
	t.Setenv("SITEBIN_TIER_SELF_SELECT", "true")
	p := newProvider()
	if err := initT(t, p, &fakeHost{dir: t.TempDir(), sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	for pat, h := range p.PublicRoutes() {
		mux.Handle(pat, h)
	}
	// signup on free
	req := form(url.Values{"email": {"s@example.com"}, "password": {"password123"}})
	req.URL.Path = "/account/signup"
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	cookie := sessionCookie(t, w)
	acc, _ := p.accounts.ByEmail("s@example.com")

	// switching to the paid tier via self-select is refused (needs checkout)
	pay := form(url.Values{"csrf": {p.csrf(acc)}, "tier": {"pro"}})
	pay.URL.Path = "/account/tier"
	pay.AddCookie(cookie)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, pay)
	if w.Code != http.StatusForbidden {
		t.Fatalf("self-select to paid tier = %d, want 403", w.Code)
	}

	// a self-select that goes through restamps the account's sites directly
	// (handleSelectTier just wrote acc.Tier, so syncTier would be a no-op)
	if err := linkOwned(p, acc, "abcdefghijklmnopqrstuvwxyz"); err != nil {
		t.Fatal(err)
	}
	p.host.Sites().(*fakeSites).site("abcdefghijklmnopqrstuvwxyz")
	free := form(url.Values{"csrf": {p.csrf(acc)}, "tier": {"free"}})
	free.URL.Path = "/account/tier"
	free.AddCookie(cookie)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, free)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("self-select to free tier = %d, want redirect", w.Code)
	}
	sites := p.host.Sites().(*fakeSites)
	g, ok := sites.quotas["abcdefghijklmnopqrstuvwxyz"]
	if !ok || g.MaxSiteBytes != 1000 || g.MaxExpiryDays != 7 {
		t.Fatalf("site not restamped by self-select: %+v", g)
	}
}

func TestGrantFromTierCarriesMaxForms(t *testing.T) {
	g := grantFromTier("acct", eeconfig.Tier{ID: "studio", MaxForms: 10})
	if g.MaxForms == nil || *g.MaxForms != 10 {
		t.Fatalf("MaxForms = %v, want 10", g.MaxForms)
	}
	// A tier without the field stamps an explicit 0 — "none" — never nil,
	// which would fall back to the instance default.
	g = grantFromTier("acct", eeconfig.Tier{ID: "free"})
	if g.MaxForms == nil || *g.MaxForms != 0 {
		t.Fatalf("MaxForms = %v for a tier without max_forms, want an explicit 0", g.MaxForms)
	}
	var tier eeconfig.Tier
	if err := json.Unmarshal([]byte(`{"id":"pro","max_forms":1}`), &tier); err != nil || tier.MaxForms != 1 {
		t.Fatalf("max_forms not parsed: %+v %v", tier, err)
	}
}

// ---- PayGate as tier source ----

func pgStub(t *testing.T, tier, status string, code int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if code != 200 {
			w.WriteHeader(code)
			return
		}
		w.Write([]byte(`{"data":{"tier":"` + tier + `","status":"` + status + `"}}`))
	}))
}

func setupPayGate(t *testing.T, srvURL string) *provider {
	t.Helper()
	t.Setenv("SITEBIN_ACCOUNT_MODE", "tiers")
	t.Setenv("SITEBIN_TIERS", tiersJSON)
	t.Setenv("SITEBIN_DEFAULT_TIER", "free")
	t.Setenv("SITEBIN_PAYGATE_URL", srvURL)
	t.Setenv("SITEBIN_PAYGATE_APP_ID", "sitebin")
	t.Setenv("SITEBIN_PAYGATE_API_KEY", "ssk_test_k")
	t.Setenv("SITEBIN_OAUTH_OIDC_ISSUER", "https://auth.stack.example/api/v1/sitebin")
	t.Setenv("SITEBIN_OAUTH_OIDC_CLIENT_ID", "sitebin")
	p := newProvider()
	host := &fakeHost{dir: t.TempDir(), sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}
	if err := initT(t, p, host); err != nil {
		t.Fatalf("Init: %v", err)
	}
	return p
}

func TestPayGateTierGovernsOIDCAccount(t *testing.T) {
	srv := pgStub(t, "pro", "active", 200)
	defer srv.Close()
	p := setupPayGate(t, srv.URL)
	acc, err := p.accounts.CreateOAuth(account.OIDCProv, "stack-user-1", "u@example.com", true, "free")
	if err != nil {
		t.Fatal(err)
	}
	grant, err := p.grantForAccount(acc)
	if err != nil {
		t.Fatal(err)
	}
	if grant.MaxSiteBytes != 5000000 || grant.MaxCustomDomain == nil || *grant.MaxCustomDomain != 5 {
		t.Errorf("grant should carry pro caps from PayGate, got %+v", grant)
	}
}

func TestPayGateFallsBackToStoredTier(t *testing.T) {
	srv := pgStub(t, "", "", 500)
	defer srv.Close()
	p := setupPayGate(t, srv.URL)
	acc, err := p.accounts.CreateOAuth(account.OIDCProv, "stack-user-2", "u2@example.com", true, "free")
	if err != nil {
		t.Fatal(err)
	}
	grant, err := p.grantForAccount(acc)
	if err != nil {
		t.Fatal(err)
	}
	if grant.MaxSiteBytes != 1000 {
		t.Errorf("PayGate outage should fall back to stored free tier, got %+v", grant)
	}
}

func TestPayGateIgnoresNonOIDCAccounts(t *testing.T) {
	srv := pgStub(t, "pro", "active", 200)
	defer srv.Close()
	p := setupPayGate(t, srv.URL)
	acc, err := p.local.Signup("local@example.com", "password123", p.tierForNewAccount())
	if err != nil {
		t.Fatal(err)
	}
	grant, err := p.grantForAccount(acc)
	if err != nil {
		t.Fatal(err)
	}
	if grant.MaxSiteBytes != 1000 {
		t.Errorf("local account must keep its stored tier, got %+v", grant)
	}
}

func TestPayGateUnknownTierFallsBack(t *testing.T) {
	srv := pgStub(t, "mega", "active", 200)
	defer srv.Close()
	p := setupPayGate(t, srv.URL)
	acc, err := p.accounts.CreateOAuth(account.OIDCProv, "stack-user-3", "u3@example.com", true, "free")
	if err != nil {
		t.Fatal(err)
	}
	grant, err := p.grantForAccount(acc)
	if err != nil {
		t.Fatal(err)
	}
	if grant.MaxSiteBytes != 1000 {
		t.Errorf("unknown stack tier id should fall back to stored tier, got %+v", grant)
	}
}

// A PayGate-resolved account manages its subscription on the stack's hosted
// plan page, which is DERIVED from the issuer and the app id — there is no
// manage URL to configure and so none that can disagree with the stack the
// instance signs in against. The dashboard offers it through the neutral
// portal route, and the account console beside it.
func TestPayGateDashboardOffersTheHostedPlanPage(t *testing.T) {
	srv := pgStub(t, "pro", "active", 200)
	defer srv.Close()
	p := setupPayGate(t, srv.URL)
	acc, err := p.accounts.CreateOAuth(account.OIDCProv, "stack-user-9", "u9@example.com", true, "free")
	if err != nil {
		t.Fatal(err)
	}
	mux := serveMux(p)
	cookie := p.sessions.Cookie(acc.ID, acc.TokenVersion)
	req := httptest.NewRequest("GET", "/account", nil)
	req.AddCookie(cookie)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	body := w.Body.String()
	if !strings.Contains(body, `action="/account/billing/portal"`) || !strings.Contains(body, "Manage subscription") {
		t.Error("manage-subscription form missing from dashboard")
	}
	if !strings.Contains(body, "https://auth.stack.example/api/v1/sitebin/account/?referrer=sitebin&amp;referrer_uri=") {
		t.Error("account console link missing from dashboard")
	}
	if !strings.Contains(body, "Pro tier") {
		t.Errorf("dashboard should show the PayGate-resolved tier; body header: %.200s", body)
	}

	portal := form(url.Values{"csrf": {p.csrf(acc)}})
	portal.URL.Path = "/account/billing/portal"
	portal.AddCookie(cookie)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, portal)
	// Not a redirect: the dashboard's form-action 'self' makes the browser
	// drop a 303 to another origin. See assertHandoff in selfservice_test.go.
	assertHandoff(t, w, "https://auth.stack.example/apps/sitebin/plan")
}

// TestDashboardShowsSiteExpiry pins the promise the pricing FAQ makes about
// cancelling: "your existing sites get 30 days — the date shows on each one in
// your dashboard". Without it a cancelling customer has 30 days to lose their
// data and no in-product way to learn the deadline.
func TestDashboardShowsSiteExpiry(t *testing.T) {
	p := setupTiers(t)
	acc, err := p.local.Signup("dates@example.com", "password123", p.tierForNewAccount())
	if err != nil {
		t.Fatal(err)
	}
	const expiring, permanent = "abcdefghijklmnopqrstuvwxyz", "bbcdefghijklmnopqrstuvwxyz"
	for _, id := range []string{expiring, permanent} {
		if err := linkOwned(p, acc, id); err != nil {
			t.Fatal(err)
		}
	}
	when := time.Now().Add(30 * 24 * time.Hour)
	sites := p.host.Sites().(*fakeSites)
	sites.infos[expiring] = ext.SiteInfo{ViewID: expiring, Mode: "webserver", ExpiresAt: &when}
	sites.infos[permanent] = ext.SiteInfo{ViewID: permanent, Mode: "webserver"}

	mux := serveMux(p)
	req := httptest.NewRequest("GET", "/account", nil)
	req.AddCookie(p.sessions.Cookie(acc.ID, acc.TokenVersion))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	body := w.Body.String()
	if want := "expires " + when.Local().Format("2006-01-02"); !strings.Contains(body, want) {
		t.Errorf("dashboard does not show the deletion date %q", want)
	}
	if !strings.Contains(body, "no expiry") {
		t.Error("dashboard does not label a site that has no expiry")
	}
}

// TestDashboardRendersSitesAfterTheTierSync guards the order of two statements
// in renderDashboard. This render is the first moment a PayGate tier change is
// noticed, and the sync it triggers rewrites every site's expiry — so building
// the rows first shows the owner the pre-change dates on precisely the render
// where the change is news.
func TestDashboardRendersSitesAfterTheTierSync(t *testing.T) {
	srv := pgStub(t, "pro", "active", 200) // upgraded: Pro sites never expire
	defer srv.Close()
	p := setupPayGate(t, srv.URL)
	acc, err := p.accounts.CreateOAuth(account.OIDCProv, "stack-user-fresh", "fresh@example.com", true, "free")
	if err != nil {
		t.Fatal(err)
	}
	const viewID = "abcdefghijklmnopqrstuvwxyz"
	if err := linkOwned(p, acc, viewID); err != nil {
		t.Fatal(err)
	}
	stale := time.Now().Add(3 * 24 * time.Hour) // the date the old Free cap left behind
	sites := p.host.Sites().(*fakeSites)
	sites.infos[viewID] = ext.SiteInfo{ViewID: viewID, Mode: "webserver", ExpiresAt: &stale}

	mux := serveMux(p)
	req := httptest.NewRequest("GET", "/account", nil)
	req.AddCookie(p.sessions.Cookie(acc.ID, acc.TokenVersion))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	body := w.Body.String()
	if old := "expires " + stale.Local().Format("2006-01-02"); strings.Contains(body, old) {
		t.Errorf("dashboard shows %q — the rows were built before the tier sync lifted it", old)
	}
	if !strings.Contains(body, "no expiry") {
		t.Error("dashboard does not show the upgraded site as permanent")
	}
}

func TestSyncTierRestampsOwnedSitesFromPayGate(t *testing.T) {
	srv := pgStub(t, "pro", "active", 200)
	defer srv.Close()
	p := setupPayGate(t, srv.URL)
	acc, err := p.accounts.CreateOAuth(account.OIDCProv, "stack-user-sync", "sync@example.com", true, "free")
	if err != nil {
		t.Fatal(err)
	}
	if err := linkOwned(p, acc, "abcdefghijklmnopqrstuvwxyz"); err != nil {
		t.Fatal(err)
	}
	p.host.Sites().(*fakeSites).site("abcdefghijklmnopqrstuvwxyz")

	p.syncTier(acc)

	if acc.Tier != "pro" {
		t.Fatalf("stored tier = %q, want pro", acc.Tier)
	}
	sites := p.host.Sites().(*fakeSites)
	g, ok := sites.quotas["abcdefghijklmnopqrstuvwxyz"]
	if !ok {
		t.Fatal("owned site was not restamped")
	}
	if g.MaxSiteBytes != 5000000 || g.MaxExpiryDays != 0 {
		t.Fatalf("restamped with the wrong tier: %+v", g)
	}
}

// TestCreateSyncsStaleTierBeforeGranting covers the population the cleanup
// sweep cannot reach: a customer who downgrades in the billing portal and never
// opens the dashboard again. Their old sites have no expiry, so the sweep skips
// them before it ever asks about the tier. Creating a new site is the one
// moment they always come back for.
func TestCreateSyncsStaleTierBeforeGranting(t *testing.T) {
	srv := pgStub(t, "free", "active", 200) // PayGate says they cancelled
	defer srv.Close()
	p := setupPayGate(t, srv.URL)
	acc, err := p.accounts.CreateOAuth(account.OIDCProv, "stack-user-lapsed", "lapsed@example.com", true, "pro")
	if err != nil {
		t.Fatal(err)
	}
	if err := linkOwned(p, acc, "abcdefghijklmnopqrstuvwxyz"); err != nil {
		t.Fatal(err)
	}
	p.host.Sites().(*fakeSites).site("abcdefghijklmnopqrstuvwxyz")

	// The sync runs before the site-count cap, so the downgrade lands even when
	// the create it arrived on is refused: Free allows one site and they have one.
	_, err = p.grantForAccount(acc)
	var ce *ext.CreateError
	if !errors.As(err, &ce) || ce.Status != 403 {
		t.Fatalf("grant = %v, want a 403 max-sites CreateError on the cancelled plan", err)
	}
	if acc.Tier != "free" {
		t.Errorf("stored tier = %q, want free", acc.Tier)
	}
	sites := p.host.Sites().(*fakeSites)
	g, ok := sites.quotas["abcdefghijklmnopqrstuvwxyz"]
	if !ok {
		t.Fatal("the stale back catalogue was not restamped: one month of Pro still buys permanent hosting")
	}
	if g.MaxSiteBytes != 1000 || g.MaxExpiryDays != 7 {
		t.Fatalf("back catalogue restamped with the wrong tier: %+v", g)
	}
}

// TestEndedPlanLeavesThePaidTier covers what PayGate really answers once a
// plan is over: a status that is not live, with the free tier (cancelled,
// refunded, charged back) or still with the paid one (paused, unpaid). The
// stored tier is the paid one by then, because an earlier sync wrote it.
func TestEndedPlanLeavesThePaidTier(t *testing.T) {
	const site = "abcdefghijklmnopqrstuvwxyz"
	for _, c := range [][2]string{{"free", "cancelled"}, {"pro", "canceled"}, {"pro", "paused"}, {"pro", "unpaid"}} {
		t.Run(c[1]+" "+c[0], func(t *testing.T) {
			srv := pgStub(t, c[0], c[1], 200)
			defer srv.Close()
			p := setupPayGate(t, srv.URL)
			acc, err := p.accounts.CreateOAuth(account.OIDCProv, "stack-user-ended", "ended@example.com", true, "pro")
			if err != nil {
				t.Fatal(err)
			}
			if err := linkOwned(p, acc, site); err != nil {
				t.Fatal(err)
			}
			sites := p.host.Sites().(*fakeSites)
			sites.site(site)

			if g, _, err := p.QuotaFor(acc.ID); err != nil || g.MaxSiteBytes != 1000 {
				t.Errorf("QuotaFor = %+v, %v; want the free caps", g, err)
			}
			if got := p.effectiveTierFresh(acc).ID; got != "free" {
				t.Errorf("the dashboard shows %q, want free", got)
			}
			p.syncTier(acc)
			if reload, _ := p.accounts.ByID(acc.ID); reload.Tier != "free" {
				t.Errorf("stored tier = %q, want free", reload.Tier)
			}
			if g := sites.quotas[site]; g.MaxSiteBytes != 1000 || g.MaxExpiryDays != 7 {
				t.Errorf("the site keeps the paid caps: %+v", g)
			}
		})
	}
}

// TestNoAnswerKeepsThePaidTier: only PayGate's own word ends a plan. Without
// an answer the paying customer keeps what they have.
func TestNoAnswerKeepsThePaidTier(t *testing.T) {
	const site = "abcdefghijklmnopqrstuvwxyz"
	for name, code := range map[string]int{"outage": 500, "refused key": 401, "unknown address": 404, "empty answer": 200} {
		t.Run(name, func(t *testing.T) {
			srv := pgStub(t, "", "", code)
			defer srv.Close()
			p := setupPayGate(t, srv.URL)
			acc, err := p.accounts.CreateOAuth(account.OIDCProv, "stack-user-paying", "paying@example.com", true, "pro")
			if err != nil {
				t.Fatal(err)
			}
			if err := linkOwned(p, acc, site); err != nil {
				t.Fatal(err)
			}
			sites := p.host.Sites().(*fakeSites)
			sites.site(site)

			if got := p.effectiveTierFresh(acc).ID; got != "pro" {
				t.Errorf("effective tier = %q, want pro", got)
			}
			p.syncTier(acc)
			if reload, _ := p.accounts.ByID(acc.ID); reload.Tier != "pro" {
				t.Errorf("stored tier = %q, want pro", reload.Tier)
			}
			if len(sites.quotas) != 0 {
				t.Errorf("sites restamped without an answer: %v", sites.quotas)
			}
		})
	}
}

// A plan paid with the direct backend is that backend's to end, also for a
// person whose plan at PayGate is over.
func TestEndedPlanLeavesADirectSubscriptionAlone(t *testing.T) {
	srv := pgStub(t, "free", "cancelled", 200)
	defer srv.Close()
	t.Setenv("SITEBIN_BILLING", "stripe")
	t.Setenv("SITEBIN_STRIPE_SECRET_KEY", "sk_test_x")
	t.Setenv("SITEBIN_STRIPE_WEBHOOK_SECRET", "whsec_test")
	p := setupPayGate(t, srv.URL)
	acc, err := p.accounts.CreateOAuth(account.OIDCProv, "stack-user-direct", "direct@example.com", true, "pro")
	if err != nil {
		t.Fatal(err)
	}
	bill := func(provider, status string) {
		t.Helper()
		if err := p.accounts.Update(acc, func(cur *account.Account) error {
			cur.Billing = &account.Billing{Provider: provider, Subscription: "sub_1", Status: status}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	bill("stripe", "active")
	if got := p.effectiveTier(acc).ID; got != "pro" {
		t.Errorf("a running direct subscription resolves to %q, want pro", got)
	}
	bill("stripe", "canceled")
	if got := p.effectiveTier(acc).ID; got != "free" {
		t.Errorf("a cancelled direct subscription resolves to %q, want free", got)
	}
	bill("paddle", "active") // a backend this instance no longer sells with
	if got := p.effectiveTier(acc).ID; got != "free" {
		t.Errorf("the record of an unused backend resolves to %q, want free", got)
	}
}

func TestSyncTierIsANoOpWhenNothingChanged(t *testing.T) {
	srv := pgStub(t, "free", "active", 200)
	defer srv.Close()
	p := setupPayGate(t, srv.URL)
	acc, err := p.accounts.CreateOAuth(account.OIDCProv, "stack-user-same", "same@example.com", true, "free")
	if err != nil {
		t.Fatal(err)
	}
	if err := linkOwned(p, acc, "abcdefghijklmnopqrstuvwxyz"); err != nil {
		t.Fatal(err)
	}
	p.host.Sites().(*fakeSites).site("abcdefghijklmnopqrstuvwxyz")

	p.syncTier(acc)

	sites := p.host.Sites().(*fakeSites)
	if len(sites.quotas) != 0 {
		t.Fatalf("restamped despite no tier change: %v", sites.quotas)
	}
}

// ---- an account on a tier id the config does not have ----
//
// A renamed tier id, a truncated tiers.json or a half-applied env rollout puts
// accounts on tier ids this instance cannot resolve. The only record of what
// they were on is acc.Tier itself, so nothing may overwrite it, and no site may
// be judged against the guessed default cap.

// unknownTierAccount returns an account whose stored tier id is not configured.
func unknownTierAccount(t *testing.T, p *provider, email string) *account.Account {
	t.Helper()
	acc, err := p.local.Signup(email, "password123", p.tierForNewAccount())
	if err != nil {
		t.Fatal(err)
	}
	// the operator renamed "free" to "starter" without migrating accounts
	if err := p.accounts.Update(acc, func(cur *account.Account) error { cur.Tier = "starter"; return nil }); err != nil {
		t.Fatal(err)
	}
	return acc
}

func TestSyncTierRefusesToActOnAnUnconfiguredTier(t *testing.T) {
	p := setupTiers(t)
	acc := unknownTierAccount(t, p, "renamed@example.com")
	if err := linkOwned(p, acc, "abcdefghijklmnopqrstuvwxyz"); err != nil {
		t.Fatal(err)
	}
	p.host.Sites().(*fakeSites).site("abcdefghijklmnopqrstuvwxyz")

	p.syncTier(acc)

	if acc.Tier != "starter" {
		t.Fatalf("stored tier rewritten to a guess: %q — fixing the config can no longer restore it", acc.Tier)
	}
	reload, _ := p.accounts.ByID(acc.ID)
	if reload.Tier != "starter" {
		t.Fatalf("persisted tier rewritten to a guess: %q", reload.Tier)
	}
	sites := p.host.Sites().(*fakeSites)
	if len(sites.quotas) != 0 {
		t.Fatalf("sites restamped from a guessed tier: %v", sites.quotas)
	}
}

func TestQuotaForRefusesToGuessAnUnconfiguredTier(t *testing.T) {
	p := setupTiers(t)
	acc := unknownTierAccount(t, p, "renamed2@example.com")

	_, _, err := p.QuotaFor(acc.ID)
	if err == nil {
		t.Fatal("QuotaFor answered with the default tier's caps for an unconfigured tier; the sweep would delete against a guess")
	}
	if !errors.Is(err, errUnknownTier) {
		t.Fatalf("QuotaFor error = %v, want errUnknownTier", err)
	}
}

// TestSweepKeepsSiteOfAccountOnUnconfiguredTier runs the real cleanup sweep
// against the real enterprise provider: the seam contract ("a non-nil error
// means keep") is only worth anything if this provider actually produces one.
func TestSweepKeepsSiteOfAccountOnUnconfiguredTier(t *testing.T) {
	p := setupTiers(t)
	acc := unknownTierAccount(t, p, "renamed3@example.com")

	// the package init() registered a bare provider; swap in this configured one
	ext.Reset()
	ext.Register(p)
	defer func() { ext.Reset(); ext.Register(newProvider()) }()

	st, err := store.New(t.TempDir(), "sitebin.example", 1<<20, 100)
	if err != nil {
		t.Fatal(err)
	}
	site, _, err := st.Create()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	when := now.Add(-25 * time.Hour) // expired well past the deletion grace
	if err := st.Update(site, func(m *store.Meta) error {
		m.OwnerAccountID = acc.ID
		m.QuotaExpiryDays = 7
		m.ExpiresAt = &when
		m.ExpiryFromTier = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	removed, err := cleanup.Sweep(st, now, cleanup.Options{})
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if removed != 0 {
		t.Fatalf("removed = %d, want 0 — a config mistake must not delete a customer's sites", removed)
	}
	if _, err := st.ByViewID(site.ViewID); err != nil {
		t.Fatalf("site deleted because its owner's tier id is missing from the config: %v", err)
	}
}

// TestSweepWithAnUninitializedProviderKeepsOwnedSites is `sitebin cleanup`,
// the one-shot command: it sweeps without the server, so the provider the
// package registered is never Init'ed — no config, no account store. An
// owned site's plan is then unknown, and an unknown plan keeps the site; it
// must not dereference the account store that was never opened.
func TestSweepWithAnUninitializedProviderKeepsOwnedSites(t *testing.T) {
	ext.Reset()
	ext.Register(newProvider())
	defer func() { ext.Reset(); ext.Register(newProvider()) }()

	st, err := store.New(t.TempDir(), "sitebin.example", 1<<20, 100)
	if err != nil {
		t.Fatal(err)
	}
	site, _, err := st.Create()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	when := now.Add(-25 * time.Hour)
	if err := st.Update(site, func(m *store.Meta) error {
		m.OwnerAccountID = "abcdefghijklmnopqrstuvwxyz" // a real account id: ByID would read its file
		m.QuotaExpiryDays = 7
		m.ExpiresAt = &when
		m.ExpiryFromTier = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	removed, err := cleanup.Sweep(st, now, cleanup.Options{})
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if removed != 0 {
		t.Fatalf("removed = %d, want 0: without the extension running, the owner's plan is unknown", removed)
	}
	if _, err := st.ByViewID(site.ViewID); err != nil {
		t.Fatalf("owned site deleted by a sweep that could not ask its plan: %v", err)
	}
}

// TestQuotaForUninitializedIsUnknown: an anonymous site has no plan to ask,
// initialized or not; an owned one is unknown until Init opened the accounts.
func TestQuotaForUninitializedIsUnknown(t *testing.T) {
	p := newProvider()
	if _, known, err := p.QuotaFor(""); err != nil || known {
		t.Fatalf("QuotaFor(\"\") = known %v, err %v; want unknown with no error", known, err)
	}
	if _, known, err := p.QuotaFor("abcdefghijklmnopqrstuvwxyz"); err == nil || known {
		t.Fatalf("QuotaFor(owner) = known %v, err %v; want an error: the plan cannot be asked", known, err)
	}
}

// TestSyncTierRetriesAfterAPartialRestamp pins the order of the two writes.
// acc.Tier is the only retry marker there is: once it matches the resolved
// tier, every later syncTier early-returns. Persisting it before the sites are
// restamped would therefore freeze a half-finished downgrade in place forever.
func TestSyncTierRetriesAfterAPartialRestamp(t *testing.T) {
	srv := pgStub(t, "pro", "active", 200)
	defer srv.Close()
	p := setupPayGate(t, srv.URL)
	acc, err := p.accounts.CreateOAuth(account.OIDCProv, "stack-user-partial", "partial@example.com", true, "free")
	if err != nil {
		t.Fatal(err)
	}
	const good, bad = "abcdefghijklmnopqrstuvwxyz", "bbcdefghijklmnopqrstuvwxyz"
	sites := p.host.Sites().(*fakeSites)
	for _, id := range []string{good, bad} {
		if err := linkOwned(p, acc, id); err != nil {
			t.Fatal(err)
		}
		sites.site(id) // both sites exist; only the write to one of them fails
	}
	sites.applyErrs = map[string]error{bad: errors.New("disk full")}

	p.syncTier(acc)

	if acc.Tier != "free" {
		t.Fatalf("stored tier advanced to %q while a site was left on its old caps", acc.Tier)
	}
	if _, ok := sites.quotas[bad]; ok {
		t.Fatal("the failing site was restamped after all; the fixture is wrong")
	}

	// the failure clears (the disk has room again) and the next pass finishes
	sites.applyErrs = nil
	p.syncTier(acc)

	if acc.Tier != "pro" {
		t.Fatalf("stored tier = %q after a clean pass, want pro", acc.Tier)
	}
	for _, id := range []string{good, bad} {
		if g, ok := sites.quotas[id]; !ok || g.MaxSiteBytes != 5000000 {
			t.Fatalf("site %s not restamped on the retry: %+v", id, g)
		}
	}
}

// ---- against the real store, through the shipping SiteService ----
//
// The two questions below cannot be asked of fakeSites: one is about the
// store's expiry transition table, the other about a site that really is gone.
// These wire the provider to httpapi's SiteService over a real store, so the
// whole path (restampSites → siteService.ApplyQuota → store.ApplyQuota) runs.

type storeHost struct {
	dir   string
	sites ext.SiteService
}

func (h *storeHost) DataDir() string              { return h.dir }
func (h *storeHost) BaseDomain() string           { return "sitebin.example" }
func (h *storeHost) HTTPOnly() bool               { return true }
func (h *storeHost) Secret() []byte               { return []byte("0123456789abcdef0123456789abcdef") }
func (h *storeHost) PathViews() bool              { return false }
func (h *storeHost) Sites() ext.SiteService       { return h.sites }
func (h *storeHost) BaseURL() string              { return "http://sitebin.example" }
func (h *storeHost) MCPOAuthIssuer() string       { return "" }
func (h *storeHost) GitOAuthClientID() string     { return "" }
func (h *storeHost) MCPResource() string          { return "https://sitebin.example/mcp" }
func (h *storeHost) PublishURL() string           { return "/" }
func (h *storeHost) LockRetention() time.Duration { return 180 * 24 * time.Hour }

// setupRealSites returns a tiers provider whose SiteService is the shipping one.
// paygateURL may be empty for a provider with no PayGate.
func setupRealSites(t *testing.T, paygateURL string) (*provider, *store.Store) {
	t.Helper()
	t.Setenv("SITEBIN_ACCOUNT_MODE", "tiers")
	t.Setenv("SITEBIN_TIERS", tiersJSON)
	t.Setenv("SITEBIN_DEFAULT_TIER", "free")
	if paygateURL != "" {
		t.Setenv("SITEBIN_PAYGATE_URL", paygateURL)
		t.Setenv("SITEBIN_PAYGATE_APP_ID", "sitebin")
		t.Setenv("SITEBIN_PAYGATE_API_KEY", "ssk_test_k")
		t.Setenv("SITEBIN_OAUTH_OIDC_ISSUER", "https://auth.stack.example/api/v1/sitebin")
		t.Setenv("SITEBIN_OAUTH_OIDC_CLIENT_ID", "sitebin")
	}
	st, err := store.New(t.TempDir(), "sitebin.example", 1<<20, 100)
	if err != nil {
		t.Fatal(err)
	}
	api, err := httpapi.New(config.Config{BaseDomain: "sitebin.example", HTTPOnly: true}, st,
		[]byte("0123456789abcdef0123456789abcdef"), nil)
	if err != nil {
		t.Fatal(err)
	}
	p := newProvider()
	if err := initT(t, p, &storeHost{dir: t.TempDir(), sites: api.SiteService()}); err != nil {
		t.Fatalf("Init: %v", err)
	}
	return p, st
}

// paidSite creates a site stamped like one made on the Pro tier: owned,
// uncapped lifetime, no expiry at all.
func paidSite(t *testing.T, st *store.Store, owner string) *store.Site {
	t.Helper()
	site, _, err := st.Create()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Update(site, func(m *store.Meta) error {
		m.OwnerAccountID = owner
		m.QuotaBytes = 5000000
		m.QuotaFiles = 500
		m.QuotaExpiryDays = 0
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return site
}

// TestSyncTierHealsADanglingMarkerAndKeepsTheGrace is the Critical, end to end.
//
// Ownership markers outlive their sites: the edit page's delete and the cleanup
// sweep both go straight to the store and tell the extension nothing. A marker
// left behind used to make every restamp fail, which meant the stored tier was
// never persisted — so the account re-ran the whole restamp on every dashboard
// render and every create, forever. And because the second pass saw the 30-day
// grace the first one had just stamped sitting beyond the new 7-day cap, it
// clamped it: the customer lost their sites 23 days before the date the pricing
// page promised and their dashboard showed them.
func TestSyncTierHealsADanglingMarkerAndKeepsTheGrace(t *testing.T) {
	srv := pgStub(t, "free", "active", 200) // they cancelled Pro
	defer srv.Close()
	p, st := setupRealSites(t, srv.URL)
	acc, err := p.accounts.CreateOAuth(account.OIDCProv, "stack-user-dangling", "dangling@example.com", true, "pro")
	if err != nil {
		t.Fatal(err)
	}
	live := paidSite(t, st, acc.ID)
	const gone = "zzzzzzzzzzzzzzzzzzzzzzzzzz" // deleted from the edit page; the marker stayed
	for _, id := range []string{live.ViewID, gone} {
		if err := linkOwned(p, acc, id); err != nil {
			t.Fatal(err)
		}
	}

	p.syncTier(acc)

	reload, err := p.accounts.ByID(acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reload.Tier != "free" {
		t.Fatalf("persisted tier = %q, want free — one deleted site blocked the downgrade for good", reload.Tier)
	}
	if p.owns(acc, gone) {
		t.Error("the stale ownership marker survived; the account cannot heal itself")
	}
	ids, _ := p.accounts.ListSiteIDs(acc)
	if len(ids) != 1 || ids[0] != live.ViewID {
		t.Fatalf("owned sites after the sync = %v, want just the live one", ids)
	}

	got, err := st.ByViewID(live.ViewID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Meta.QuotaBytes != 1000 || got.Meta.QuotaExpiryDays != 7 {
		t.Fatalf("live site not restamped with the free caps: %+v", got.Meta)
	}
	if got.Meta.ExpiresAt == nil {
		t.Fatal("the downgrade did not stamp the 30-day grace")
	}
	grace := *got.Meta.ExpiresAt
	if want := time.Now().Add(store.DowngradeGrace); grace.Sub(want) > time.Minute || grace.Sub(want) < -time.Minute {
		t.Fatalf("grace = %v, want ~%v", grace, want)
	}

	// A later pass — another dashboard render, another create — must be a no-op.
	p.syncTier(acc)

	after, err := st.ByViewID(live.ViewID)
	if err != nil {
		t.Fatal(err)
	}
	if !after.Meta.ExpiresAt.Equal(grace) {
		t.Fatalf("a second pass moved the grace: %v -> %v — the customer loses the site early", grace, after.Meta.ExpiresAt)
	}
}

// TestRestampSitesTwiceKeepsTheDowngradeGrace covers the same destruction by its
// other routes: re-selecting the tier already active, or a repeated
// subscription.updated webhook, both call restampSites directly with a tier that
// has not changed.
func TestRestampSitesTwiceKeepsTheDowngradeGrace(t *testing.T) {
	p, st := setupRealSites(t, "")
	acc, err := p.local.Signup("repeat@example.com", "password123", "pro")
	if err != nil {
		t.Fatal(err)
	}
	site := paidSite(t, st, acc.ID)
	if err := linkOwned(p, acc, site.ViewID); err != nil {
		t.Fatal(err)
	}
	free, ok := p.cfg.Tier("free")
	if !ok {
		t.Fatal("free tier missing from the test config")
	}

	if err := p.restampSites(acc, free); err != nil {
		t.Fatalf("first restamp: %v", err)
	}
	first, err := st.ByViewID(site.ViewID)
	if err != nil {
		t.Fatal(err)
	}
	if first.Meta.ExpiresAt == nil {
		t.Fatal("the downgrade did not stamp the grace")
	}
	grace := *first.Meta.ExpiresAt

	if err := p.restampSites(acc, free); err != nil {
		t.Fatalf("second restamp: %v", err)
	}
	got, err := st.ByViewID(site.ViewID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Meta.ExpiresAt.Equal(grace) {
		t.Fatalf("the repeat restamp moved the grace: %v -> %v", grace, got.Meta.ExpiresAt)
	}
	if want := time.Now().Add(store.DowngradeGrace); got.Meta.ExpiresAt.Sub(want) > time.Minute || got.Meta.ExpiresAt.Sub(want) < -time.Minute {
		t.Fatalf("grace = %v, want ~%v (the 30 days the pricing page promises)", got.Meta.ExpiresAt, want)
	}
}

// TestRestampSitesUnlinksOnlyTheVanishedSite keeps the self-heal narrow: a real
// failure (a disk error) must still block the tier persist and must NOT drop the
// marker, or a transient error would silently disown a live site.
func TestRestampSitesUnlinksOnlyTheVanishedSite(t *testing.T) {
	p := setupTiers(t)
	acc, err := p.local.Signup("narrow@example.com", "password123", "pro")
	if err != nil {
		t.Fatal(err)
	}
	const broken, gone = "abcdefghijklmnopqrstuvwxyz", "bbcdefghijklmnopqrstuvwxyz"
	sites := p.host.Sites().(*fakeSites)
	for _, id := range []string{broken, gone} {
		if err := linkOwned(p, acc, id); err != nil {
			t.Fatal(err)
		}
	}
	sites.site(broken) // exists, but the write fails
	sites.applyErrs = map[string]error{broken: errors.New("disk full")}

	free, _ := p.cfg.Tier("free")
	if err := p.restampSites(acc, free); err == nil {
		t.Fatal("restamp reported success while a live site kept its old caps")
	}
	if !p.owns(acc, broken) {
		t.Error("a site that merely failed to be written was disowned")
	}
	if p.owns(acc, gone) {
		t.Error("the marker of a site that no longer exists was kept")
	}
}

func TestSyncTierLeavesEverythingAloneOnLookupFailure(t *testing.T) {
	srv := pgStub(t, "", "", 500)
	defer srv.Close()
	p := setupPayGate(t, srv.URL)
	acc, err := p.accounts.CreateOAuth(account.OIDCProv, "stack-user-down", "down@example.com", true, "free")
	if err != nil {
		t.Fatal(err)
	}
	if err := linkOwned(p, acc, "abcdefghijklmnopqrstuvwxyz"); err != nil {
		t.Fatal(err)
	}
	p.host.Sites().(*fakeSites).site("abcdefghijklmnopqrstuvwxyz")

	p.syncTier(acc)

	if acc.Tier != "free" {
		t.Fatalf("stored tier changed during an outage: %q", acc.Tier)
	}
	sites := p.host.Sites().(*fakeSites)
	if len(sites.quotas) != 0 {
		t.Fatalf("restamped despite a failed lookup: %v", sites.quotas)
	}
}

// A customer who has just paid on the stack's plan page comes back to the
// dashboard and must see the plan they paid for, not the cached answer from
// before the checkout. PayGate has no webhook into Sitebin, and the tier
// cache (default 5m) exists for the hot paths; the dashboard is one page,
// opened rarely, and asks PayGate afresh.
func TestDashboardReadsTheTierFreshAfterAPurchase(t *testing.T) {
	var mu sync.Mutex
	tier := "free"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Write([]byte(`{"data":{"tier":"` + tier + `","status":"active"}}`))
	}))
	defer srv.Close()
	p := setupPayGate(t, srv.URL)
	acc, err := p.accounts.CreateOAuth(account.OIDCProv, "stack-user-fresh", "fresh@example.com", true, "free")
	if err != nil {
		t.Fatal(err)
	}
	mux := serveMux(p)
	cookie := p.sessions.Cookie(acc.ID, acc.TokenVersion)
	dashboard := func() string {
		req := httptest.NewRequest("GET", "/account", nil)
		req.AddCookie(cookie)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		return w.Body.String()
	}
	if body := dashboard(); !strings.Contains(body, "Free tier") {
		t.Fatalf("before the purchase the dashboard should say Free tier; got %.200s", body)
	}
	// The purchase happened on the stack; PayGate now says pro. The cache
	// still holds "free" for minutes.
	mu.Lock()
	tier = "pro"
	mu.Unlock()
	if body := dashboard(); !strings.Contains(body, "Pro tier") {
		t.Errorf("the dashboard served the cached tier after the purchase; got %.200s", body)
	}
	// And the cache learned it: the hot paths now see pro without another call.
	if got := p.effectiveTier(acc).ID; got != "pro" {
		t.Errorf("effectiveTier after the fresh read = %q, want pro", got)
	}
}

func TestGrantFromTierCarriesGit(t *testing.T) {
	var tier eeconfig.Tier
	if err := json.Unmarshal([]byte(`{"id":"pro","git":true}`), &tier); err != nil {
		t.Fatal(err)
	}
	if g := grantFromTier("acct", tier); g.Git == nil || !*g.Git {
		t.Fatalf("Git = %v, want true", g.Git)
	}
	if g := grantFromTier("acct", eeconfig.Tier{ID: "free"}); g.Git == nil || *g.Git {
		t.Fatalf("Git = %v for a tier without git, want an explicit false", g.Git)
	}
}

func TestAccountsModeGrantsGit(t *testing.T) {
	p, _, _ := setupAccounts(t)
	acc, err := p.local.Signup("git@example.com", "password123", "")
	if err != nil {
		t.Fatal(err)
	}
	g, ok, err := p.QuotaFor(acc.ID)
	if err != nil || !ok || g.Git == nil || !*g.Git {
		t.Fatalf("QuotaFor Git = %v ok=%v err=%v, want true", g.Git, ok, err)
	}
	g, err = p.grantForAccount(acc)
	if err != nil || g.Git == nil || !*g.Git {
		t.Fatalf("grantForAccount Git = %v err=%v, want true", g.Git, err)
	}
}

func TestGrantFromTierCopiesAnalytics(t *testing.T) {
	var tier eeconfig.Tier
	if err := json.Unmarshal([]byte(`{"id":"pro","analytics":true}`), &tier); err != nil {
		t.Fatal(err)
	}
	if g := grantFromTier("acct", tier); g.Analytics == nil || !*g.Analytics {
		t.Fatalf("Analytics = %v, want true", g.Analytics)
	}
	if g := grantFromTier("acct", eeconfig.Tier{ID: "free"}); g.Analytics == nil || *g.Analytics {
		t.Fatalf("Analytics = %v for a tier without analytics, want an explicit false", g.Analytics)
	}
}

func TestGrantFromTierCarriesWhetherTestsAreAllowed(t *testing.T) {
	var tier eeconfig.Tier
	if err := json.Unmarshal([]byte(`{"id":"pro","ab_tests":true}`), &tier); err != nil {
		t.Fatal(err)
	}
	if g := grantFromTier("acct", tier); g.ABTests == nil || !*g.ABTests || *g.Analytics {
		t.Fatalf("ABTests = %v, Analytics = %v; want true and false", g.ABTests, *g.Analytics)
	}
	if g := grantFromTier("acct", eeconfig.Tier{ID: "free", Analytics: true}); g.ABTests == nil || *g.ABTests {
		t.Fatalf("ABTests = %v for a tier without ab_tests, want an explicit false", g.ABTests)
	}
}

// Without tiers there is no plan to say no: every way a site gets a grant
// allows tests, as it allows analytics.
func TestAccountsModeAllowsTests(t *testing.T) {
	p, _, _ := setupAccounts(t)
	acc, err := p.local.Signup("tests@example.com", "password123", "")
	if err != nil {
		t.Fatal(err)
	}
	quota, ok, err := p.QuotaFor(acc.ID)
	if err != nil || !ok {
		t.Fatalf("QuotaFor: ok=%v err=%v", ok, err)
	}
	created, err := p.grantForAccount(acc)
	if err != nil {
		t.Fatal(err)
	}
	moved, err := p.transferGrant(acc)
	if err != nil {
		t.Fatal(err)
	}
	for name, g := range map[string]ext.CreateGrant{"QuotaFor": quota, "grantForAccount": created, "transferGrant": moved} {
		if g.ABTests == nil || !*g.ABTests {
			t.Errorf("%s: ABTests = %v, want true", name, g.ABTests)
		}
	}
}

// An edited tier reaches the account's page and, through a restamp, its sites.
func TestThePlanSaysWhetherTestsAreIncluded(t *testing.T) {
	t.Setenv("SITEBIN_ACCOUNT_MODE", "tiers")
	t.Setenv("SITEBIN_TIERS", `[{"id":"free","analytics":true},{"id":"pro","analytics":true,"ab_tests":true}]`)
	t.Setenv("SITEBIN_DEFAULT_TIER", "free")
	p := newProvider()
	sites := &fakeSites{infos: map[string]ext.SiteInfo{}}
	if err := initT(t, p, &fakeHost{dir: t.TempDir(), sites: sites}); err != nil {
		t.Fatalf("Init: %v", err)
	}
	mux := http.NewServeMux()
	for pat, h := range p.PublicRoutes() {
		mux.Handle(pat, h)
	}
	for tier, want := range map[string]bool{"free": false, "pro": true} {
		cookie, id := adminUser(t, p, mux, tier+"@example.com", tier)
		w := getAs(mux, "/account/api/state", cookie)
		var st struct {
			Plan struct {
				Caps map[string]any `json:"caps"`
			} `json:"plan"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
			t.Fatalf("state = %d %s: %v", w.Code, w.Body, err)
		}
		if got := st.Plan.Caps["ab_tests"]; got != want {
			t.Errorf("%s: ab_tests = %v in the plan's caps, want %v", tier, got, want)
		}
		acc, err := p.accounts.ByID(id)
		if err != nil {
			t.Fatal(err)
		}
		sites.infos[ownedSite] = ext.SiteInfo{ViewID: ownedSite, Mode: "webserver"}
		if err := linkOwned(p, acc, ownedSite); err != nil {
			t.Fatal(err)
		}
		current, _ := p.cfg.Tier(tier)
		if err := p.restampSites(acc, current); err != nil {
			t.Fatal(err)
		}
		if g := sites.quotas[ownedSite]; g.ABTests == nil || *g.ABTests != want {
			t.Errorf("%s: the restamp carries ABTests %v, want %v", tier, g.ABTests, want)
		}
	}
}

func TestGrantFromTierCarriesTheAccountCap(t *testing.T) {
	g := grantFromTier("acct", eeconfig.Tier{ID: "pro", MaxAccountBytes: 10 << 30})
	if g.MaxAccountBytes != 10<<30 {
		t.Fatalf("MaxAccountBytes = %d, want 10 GiB", g.MaxAccountBytes)
	}
	// A tier without the field caps no account: the per-site caps alone.
	if g := grantFromTier("acct", eeconfig.Tier{ID: "free"}); g.MaxAccountBytes != 0 {
		t.Fatalf("MaxAccountBytes = %d for a tier without the field, want 0", g.MaxAccountBytes)
	}
	var tier eeconfig.Tier
	if err := json.Unmarshal([]byte(`{"id":"free","max_account_bytes":104857600}`), &tier); err != nil || tier.MaxAccountBytes != 100<<20 {
		t.Fatalf("max_account_bytes not parsed: %+v %v", tier, err)
	}
}

// The dashboards count the account's own sites against the account cap: a
// shared site counts for its owner, a locked one for nobody.
func TestAccountStorageText(t *testing.T) {
	rows := []siteRow{
		{SiteInfo: ext.SiteInfo{Bytes: 1 << 20, GitBytes: 1 << 20}},
		{SiteInfo: ext.SiteInfo{Bytes: 5 << 20}, Shared: true},
		{SiteInfo: ext.SiteInfo{Bytes: 7 << 20, Locked: &ext.SiteLock{Reason: "x"}}},
	}
	if got := accountStorageText(rows, 10<<30); got != "2.0 MB of 10.0 GB" {
		t.Fatalf("accountStorageText = %q, want 2.0 MB of 10.0 GB", got)
	}
	if got := accountStorageText(rows, 0); got != "" {
		t.Fatalf("no account cap: %q, want nothing", got)
	}
}
