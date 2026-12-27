//go:build ee

package ee

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/ee/account"
	"github.com/ittrail/sitebin.io/ee/authn"
	"github.com/ittrail/sitebin.io/internal/auth"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/provenance"
)

const oauthCookie = "sitebin_oauth"

// cookieName is the name one of the account pages' own short-lived cookies
// (the sign-in state, the way back, the notice) has on this instance. Over
// TLS it carries the __Host- prefix, like the session (session.Manager.Name)
// and for the same reason: the signature says that this instance issued the
// value, not to which browser, and without the prefix a site on a sibling
// host could set it.
func (p *provider) cookieName(name string) string {
	if p.host.HTTPOnly() {
		return name
	}
	return "__Host-" + name
}

// setCookie sets one of those cookies, and with ttl 0 clears it. The path is
// always /: the prefix asks for it.
func (p *provider) setCookie(w http.ResponseWriter, name, value string, ttl time.Duration) {
	maxAge := int(ttl / time.Second)
	if ttl == 0 {
		maxAge = -1
	}
	http.SetCookie(w, &http.Cookie{
		Name: p.cookieName(name), Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: !p.host.HTTPOnly(), SameSite: http.SameSiteLaxMode,
	})
}

// takeCookie returns the value of one of those cookies and clears it: each is
// good for one use.
func (p *provider) takeCookie(w http.ResponseWriter, r *http.Request, name string) (string, bool) {
	c, err := r.Cookie(p.cookieName(name))
	if err != nil {
		return "", false
	}
	p.setCookie(w, name, "", 0)
	return c.Value, true
}

// oauthStateTTL is how long a started sign-in may take to come back. It has
// to outlive everything that runs while a person sits on the identity
// provider's login form: the stack's Keycloak keeps that form alive for 30
// minutes, and the stack's consent gate parks the flow for an hour. At ten
// minutes the state was the first thing to die, and a person who took a
// quarter of an hour to find their password was told the sign-in session
// had expired although nothing else had. The cookie is a CSRF binding, not a
// credential; its lifetime adds no reach.
const oauthStateTTL = 2 * time.Hour

// oauthRoutes adds the OAuth start + callback endpoints when any provider is
// configured.
func (p *provider) oauthRoutes(routes map[string]http.Handler) {
	if !p.cfg.OAuthEnabled() {
		return
	}
	routes["GET /account/auth/{provider}"] = http.HandlerFunc(p.handleOAuthStart)
	routes["GET /account/auth/{provider}/callback"] = http.HandlerFunc(p.handleOAuthCallback)
}

// signer returns the instance signer for one purpose. The purpose is part of
// the MAC, so the OAuth state cookie, the e-mail links and the sessions can
// never stand in for one another.
func (p *provider) signer(purpose string) auth.TokenSigner {
	return auth.TokenSigner{Secret: p.secret, Purpose: purpose}
}

func (p *provider) oauthSigner() auth.TokenSigner { return p.signer("oauth") }

func (p *provider) handleOAuthStart(w http.ResponseWriter, r *http.Request) {
	prov := account.Provider(r.PathValue("provider"))
	if !p.oidc.Configured(prov) {
		http.NotFound(w, r)
		return
	}
	state, nonce := ids.New(), ids.New()
	purpose := ""
	if r.URL.Query().Get("again") == "1" {
		purpose = stateAgain // sent back once already, see askConsent
	}
	p.setOAuthState(w, prov, state, nonce, purpose)
	url, err := p.oidc.AuthCodeURL(r.Context(), prov, state, nonce, r.URL.Query().Get("fresh") == "1")
	if err != nil {
		p.renderMessage(w, msgView{Title: "Sign-in unavailable", Body: "This provider is temporarily unavailable. Try again shortly.", Back: "/account/login?stay=1"})
		return
	}
	http.Redirect(w, r, url, http.StatusSeeOther)
}

// What a started sign-in is for, when it is not the ordinary one.
const (
	stateAgain   = "again"   // the second try, after consent was missing
	stateConfirm = "confirm" // a signed-in person confirms who they are
)

// setOAuthState binds state and nonce to this browser in a signed cookie, to
// defeat CSRF and replay.
func (p *provider) setOAuthState(w http.ResponseWriter, prov account.Provider, state, nonce, purpose string) {
	subject := string(prov) + "|" + state + "|" + nonce
	if purpose != "" {
		subject += "|" + purpose
	}
	p.setCookie(w, oauthCookie, p.oauthSigner().Sign(subject, time.Now(), oauthStateTTL), oauthStateTTL)
}

func (p *provider) handleOAuthCallback(w http.ResponseWriter, r *http.Request) {
	prov := account.Provider(r.PathValue("provider"))
	if !p.oidc.Configured(prov) {
		http.NotFound(w, r)
		return
	}
	token, ok := p.takeCookie(w, r, oauthCookie)
	if !ok {
		p.oauthError(w, "The sign-in session expired. Please try again.")
		return
	}
	subject, ok := p.oauthSigner().Parse(token, time.Now())
	if !ok {
		p.oauthError(w, "Invalid sign-in session. Please try again.")
		return
	}
	parts := strings.SplitN(subject, "|", 4)
	if len(parts) < 3 || parts[0] != string(prov) || r.URL.Query().Get("state") != parts[1] {
		p.oauthError(w, "Sign-in verification failed. Please try again.")
		return
	}
	confirm := len(parts) == 4 && parts[3] == stateConfirm
	if e := r.URL.Query().Get("error"); e != "" {
		if confirm {
			p.notConfirmed(w, "Your sign-in provider did not sign you in again, so nothing was changed.")
			return
		}
		p.oauthError(w, "The provider reported an error: "+e)
		return
	}
	again := len(parts) == 4 && parts[3] == stateAgain
	id, err := p.oidc.Exchange(r.Context(), prov, r.URL.Query().Get("code"), parts[2])
	switch {
	case confirm && err != nil:
		slog.Warn("confirm: code exchange failed", "provider", prov, "err", err)
		p.notConfirmed(w, "The sign-in could not be completed, so nothing was changed. Please try again.")
		return
	case confirm:
		p.finishConfirm(w, r, id)
		return
	case errors.Is(err, authn.ErrConsentRequired):
		p.askConsent(w, r, prov, again)
		return
	case errors.Is(err, authn.ErrNotAdmitted):
		slog.Info("oauth: the stack refused the sign-in", "provider", prov, "err", err)
		p.oauthError(w, "This account cannot sign in here right now. New sign-ups may be closed.")
		return
	case err != nil:
		// The visitor gets a generic line; the operator needs the reason. An
		// unreachable token endpoint and a failed signature look identical
		// from the browser, and on 2026-09-23 the first was invisible here.
		slog.Warn("oauth: code exchange failed", "provider", prov, "err", err)
		p.oauthError(w, "Could not complete sign-in. Please try again.")
		return
	}
	_, lookupErr := p.accounts.ByOAuth(id.Provider, id.Subject)
	// A new account of the stack's sign-in needs the person's consent, and the
	// stack is asked for it: the sign-in may have come past the consent page.
	// An account that exists does not depend on the stack's answer.
	if lookupErr != nil && prov == account.OIDCProv && p.consent != nil {
		ctx := ext.WithRefusalNote(r.Context())
		if !p.consent.complete(ctx, id.Subject) {
			if ext.RefusalFrom(ctx) == ext.RefusalConsent {
				p.askConsent(w, r, prov, again)
			} else {
				p.oauthError(w, "Your account could not be opened, because the sign-in service did not confirm it. Please try again shortly.")
			}
			return
		}
	}
	acc, err := p.linkOrCreateOAuth(id)
	if err != nil {
		slog.Warn("oauth: could not link or create the account", "provider", prov, "err", err)
		p.oauthError(w, err.Error())
		return
	}
	// The stack disables a suspended user, so this is normally unreachable;
	// it is here for an identity provider that let the sign-in through.
	if acc.Suspended() {
		slog.Warn("oauth: sign-in refused: the account is suspended", "account", acc.ID)
		p.oauthError(w, msgSuspendedAccount)
		return
	}
	// Provenance: a first sign-in is the account's sign-up.
	action := provenance.ActionSignin
	if lookupErr != nil {
		action = provenance.ActionSignup
	}
	p.recordAccount(r, acc.ID, action, provenance.SurfaceOIDC, provenance.AuthNone, string(prov))
	http.SetCookie(w, p.sessions.Cookie(acc.ID, acc.TokenVersion))
	// The ID token, for the sign-out to hand back to the provider as its
	// id_token_hint -- or, for a provider this instance never signs out of,
	// the cookie that clears an earlier sign-in's.
	http.SetCookie(w, p.sessions.HintCookie(id.LogoutHint))
	p.landing(w, r)
}

// askConsent sends a person whose consent is outstanding through the sign-in
// again: the stack's gateway shows the documents on the way. Only once,
// because an instance whose sign-in does not go through the gateway would send
// them round and round.
func (p *provider) askConsent(w http.ResponseWriter, r *http.Request, prov account.Provider, again bool) {
	if !again {
		http.Redirect(w, r, "/account/auth/"+string(prov)+"?again=1", http.StatusSeeOther)
		return
	}
	slog.Warn("oauth: consent is still outstanding after a second sign-in. If this happens to everybody, SITEBIN_OAUTH_OIDC_DISCOVERY_URL is not the stack's gateway, which asks for it", "provider", prov)
	p.oauthError(w, "You have to accept the required documents before you can sign in. Please try again and accept them when you are asked.")
}

func (p *provider) oauthError(w http.ResponseWriter, msg string) {
	p.renderMessage(w, msgView{Title: "Sign-in failed", Body: msg, Back: "/account/login?stay=1"})
}

// linkOrCreateOAuth resolves an OAuth identity to an account: an existing
// linked identity logs in, with the address the provider names now; otherwise
// a new account is created. A collision with an existing email is reported
// rather than silently linked.
func (p *provider) linkOrCreateOAuth(id authn.Identity) (*account.Account, error) {
	if acc, err := p.accounts.ByOAuth(id.Provider, id.Subject); err == nil {
		before := acc.Email
		if err := p.accounts.RefreshEmail(acc, id.Email, id.EmailVerified); err != nil {
			slog.Error("oauth: could not update the account's address", "account", acc.ID, "err", err)
		}
		if p.listedOperator(before) && !p.listedOperator(acc.Email) {
			slog.Warn("the address of an account in SITEBIN_ADMIN_ACCOUNTS changed at its sign-in provider, and the list does not name the new one. Put it there and restart: until then the admin console stays closed to the account, and its names under SITEBIN_OPERATOR_DOMAINS are detached after three days",
				"account", acc.ID, "provider", acc.Provider)
		}
		return acc, nil
	}
	acc, err := p.accounts.CreateOAuth(id.Provider, id.Subject, id.Email, id.EmailVerified, p.tierForNewAccount())
	if err == account.ErrEmailTaken {
		return nil, fmt.Errorf("an account with %s already exists — sign in with your password instead", id.Email)
	}
	return acc, err
}
