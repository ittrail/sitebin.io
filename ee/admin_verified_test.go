//go:build ee

package ee

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/ee/account"
	"github.com/ittrail/sitebin.io/ee/authn"
)

// The allowlist names addresses, so the console opens only to an address that
// is proven to be the account's own. What the operator's sites hold (names in
// an operator zone, no scanner lock) rests on the list and the tier, which
// only the operator gives, and does not come and go with the proof. The admin
// tier is given in every case here.
func TestTheConsoleNeedsAProvenAddressAndTheOperatorsSitesDoNot(t *testing.T) {
	const boss = "boss@example.com"
	mail := map[string]string{"SITEBIN_SMTP_HOST": "127.0.0.1", "SITEBIN_SMTP_PORT": "1", "SITEBIN_SMTP_FROM": "no-reply@example.com"}
	anyTenant := map[string]string{"SITEBIN_OAUTH_MICROSOFT_CLIENT_ID": "mid"}
	oneTenant := map[string]string{"SITEBIN_OAUTH_MICROSOFT_CLIENT_ID": "mid", "SITEBIN_OAUTH_MICROSOFT_TENANT": "example.com"}
	cases := []struct {
		name     string
		env      map[string]string
		provider account.Provider
		verified bool
		want     bool
	}{
		{"verified at the provider", nil, account.OIDCProv, true, true},
		{"unverified at the provider", nil, account.OIDCProv, false, false},
		{"unverified at Google", nil, account.Google, false, false},
		{"Microsoft, any tenant", anyTenant, account.Microsoft, false, false},
		{"Microsoft, the operator's tenant", oneTenant, account.Microsoft, false, true},
		{"password, no mail to verify with", nil, account.Local, false, true},
		{"password, not verified yet", mail, account.Local, false, false},
		{"password, verified by mail", mail, account.Local, true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for k, v := range c.env {
				t.Setenv(k, v)
			}
			p, _, _ := setupAdmin(t, boss)
			var acc *account.Account
			var err error
			if c.provider == account.Local {
				if acc, err = p.local.Signup(boss, "password123", "admin"); err == nil && c.verified {
					err = p.accounts.Update(acc, func(cur *account.Account) error { cur.EmailVerified = true; return nil })
				}
			} else {
				acc, err = p.accounts.CreateOAuth(c.provider, "sub-1", boss, c.verified, "admin")
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := p.isAdmin(acc); got != c.want {
				t.Errorf("isAdmin = %v, want %v", got, c.want)
			}
			if !p.IsOperator(acc.ID) {
				t.Error("the listed account on the admin tier is not the operator")
			}
		})
	}
}

// A new address at the sign-in provider takes the account off the list. The
// log says so, and what goes with it.
func TestOperatorsNewAddressIsLogged(t *testing.T) {
	p, _, _ := setupAdmin(t, "boss@example.com")
	acc, err := p.accounts.CreateOAuth(account.OIDCProv, "sub-1", "boss@example.com", true, "admin")
	if err != nil {
		t.Fatal(err)
	}
	logs := captureLog(t)
	signIn := func(email string, verified bool) {
		t.Helper()
		if _, err := p.linkOrCreateOAuth(authn.Identity{Provider: account.OIDCProv, Subject: "sub-1", Email: email, EmailVerified: verified}); err != nil {
			t.Fatal(err)
		}
	}
	signIn("boss@example.com", true)
	if !p.IsOperator(acc.ID) || strings.Contains(logs.String(), "SITEBIN_ADMIN_ACCOUNTS") {
		t.Fatalf("a sign-in that changes nothing: operator %v, log %s", p.IsOperator(acc.ID), logs.String())
	}
	signIn("new@example.com", true)
	if p.IsOperator(acc.ID) {
		t.Error("an address the list does not name is the operator's")
	}
	for _, want := range []string{acc.ID, "SITEBIN_ADMIN_ACCOUNTS", "SITEBIN_OPERATOR_DOMAINS"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("the log does not name %s: %s", want, logs.String())
		}
	}
	if strings.Contains(logs.String(), "new@example.com") {
		t.Error("the log names the address")
	}
}

// A tier with the admin flag is the operator's to give: it is on nobody's
// list of plans and cannot be picked, with or without a "listed": false.
func TestAdminTierCannotBePicked(t *testing.T) {
	t.Setenv("SITEBIN_TIER_SELF_SELECT", "true")
	p, _, mux := setupAdmin(t, "")
	cookie, id := adminUser(t, p, mux, "user@example.com", "free")
	acc, err := p.accounts.ByID(id)
	if err != nil {
		t.Fatal(err)
	}
	pick := func(tier string) int {
		r := form(url.Values{"csrf": {p.csrf(acc)}, "tier": {tier}})
		r.URL.Path = "/account/tier"
		r.AddCookie(cookie)
		return serve(mux, r).Code
	}
	if code := pick("admin"); code != http.StatusForbidden {
		t.Errorf("picking the admin tier = %d, want 403", code)
	}
	if acc, _ = p.accounts.ByID(id); acc.Tier != "free" {
		t.Errorf("tier = %q after a refused change", acc.Tier)
	}
	if code := pick("unlimited"); code != http.StatusSeeOther {
		t.Errorf("picking an ordinary tier = %d, want 303", code)
	}
	free, _ := p.cfg.Tier("free")
	for _, o := range p.planOptions(free) {
		if o.ID == "admin" {
			t.Error("the admin tier is on the list of plans")
		}
	}
	admin, _ := p.cfg.Tier("admin")
	found := false
	for _, o := range p.planOptions(admin) {
		found = found || o.ID == "admin" && o.Current
	}
	if !found {
		t.Error("its holder does not see the admin tier as the current plan")
	}
}
