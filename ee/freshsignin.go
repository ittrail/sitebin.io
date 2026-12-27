//go:build ee

package ee

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/ittrail/sitebin.io/ee/account"
	"github.com/ittrail/sitebin.io/ee/authn"
	"github.com/ittrail/sitebin.io/ee/session"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/provenance"
)

// Signing in again before an action that hands over or gives up everything: a
// join token gives a new machine a copy of all data, and removing a node or
// switching the writer decides where that data lives. A session that has been
// open for weeks is not enough for these. The person proves who they are
// once more, with their password or at their sign-in provider, and the
// session then counts as confirmed for session.FreshTTL.
//
// The command line on the server has no such step: who has a shell there has
// the data already.

const (
	confirmPath = "/account/confirm"
	// confirmedPath is where a confirmation ends: the console's page that
	// asked for it. The action itself is never repeated by itself.
	confirmedPath = "/account#/cluster"
	// reasonFreshSignIn tells the console why an action was refused.
	reasonFreshSignIn = "fresh_sign_in_required"
)

// confirmRoutes registers the page that confirms a session.
func (p *provider) confirmRoutes(routes map[string]http.Handler) {
	routes["GET "+confirmPath] = http.HandlerFunc(p.handleConfirmGet)
	routes["POST "+confirmPath] = http.HandlerFunc(p.handleConfirmPost)
}

// requireFresh reports whether the session was confirmed lately. When it was
// not, the answer is written.
func (p *provider) requireFresh(w http.ResponseWriter, r *http.Request, acc *account.Account) bool {
	if p.sessions.Fresh(r, acc.ID, acc.TokenVersion) {
		return true
	}
	writeJSONStatus(w, http.StatusForbidden, map[string]string{
		"error":  "This action needs a fresh sign-in. Sign in again, then repeat it within ten minutes.",
		"reason": reasonFreshSignIn,
	})
	return false
}

// confirmView is the page that asks for the password.
type confirmView struct {
	Email, CSRF, Error, Back string
}

func (p *provider) renderFreshPassword(w http.ResponseWriter, acc *account.Account, status int, errMsg string) {
	p.securityHeaders(w)
	if status == http.StatusTooManyRequests {
		w.Header().Set("Retry-After", "60")
	}
	w.WriteHeader(status)
	confirmTmpl.Execute(w, confirmView{Email: acc.Email, CSRF: p.csrf(acc), Error: errMsg, Back: confirmedPath})
}

// passwordAccount reports whether acc signs in with a password here.
func (p *provider) passwordAccount(acc *account.Account) bool {
	return p.cfg.LocalAuth && acc.Provider == account.Local
}

// handleConfirmGet asks for the password, or sends the person to their sign-in
// provider and back. A GET confirms nothing by itself.
func (p *provider) handleConfirmGet(w http.ResponseWriter, r *http.Request) {
	acc, ok := p.currentAccount(r)
	if !ok {
		p.redirect(w, r, "/account/login")
		return
	}
	if p.passwordAccount(acc) {
		p.renderFreshPassword(w, acc, http.StatusOK, "")
		return
	}
	if !p.oidc.Configured(acc.Provider) {
		p.notConfirmed(w, "This instance has no way to sign you in again. Turn its sign-in method back on, or use the sitebin command on the server.")
		return
	}
	state, nonce := ids.New(), ids.New()
	p.setOAuthState(w, acc.Provider, state, nonce, stateConfirm)
	to, err := p.oidc.ConfirmURL(r.Context(), acc.Provider, state, nonce)
	if err != nil {
		p.notConfirmed(w, "Your sign-in provider is temporarily unavailable. Try again shortly.")
		return
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

// handleConfirmPost checks the password, under the sign-in's rate limit.
func (p *provider) handleConfirmPost(w http.ResponseWriter, r *http.Request) {
	acc, ok := p.currentAccount(r)
	if !ok {
		p.redirect(w, r, "/account/login")
		return
	}
	if !p.checkCSRF(r, acc) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if !p.passwordAccount(acc) {
		http.NotFound(w, r)
		return
	}
	if !p.limits.allowLogin(r, acc.Email) {
		p.renderFreshPassword(w, acc, http.StatusTooManyRequests, tooManyAttempts)
		return
	}
	got, err := p.local.Login(acc.Email, r.PostFormValue("password"))
	if err != nil || got.ID != acc.ID {
		p.renderFreshPassword(w, acc, http.StatusOK, "Incorrect password.")
		return
	}
	p.recordAccount(r, acc.ID, provenance.ActionSignin, provenance.SurfaceLocal, provenance.AuthPassword, "")
	p.confirmed(w, r, acc, time.Now())
}

// finishConfirm ends the round trip to the sign-in provider: the identity
// that came back must be the session's own, and its sign-in, where the
// provider says when it was, a recent one. It neither creates nor changes an
// account and leaves the session as it is.
func (p *provider) finishConfirm(w http.ResponseWriter, r *http.Request, id authn.Identity) {
	acc, ok := p.currentAccount(r)
	if !ok {
		p.redirect(w, r, "/account/login")
		return
	}
	if id.Provider != acc.Provider || id.Subject != acc.OAuthSubject {
		slog.Warn("confirm: another account came back from the sign-in provider", "account", acc.ID, "provider", id.Provider)
		p.notConfirmed(w, "You signed in with another account than the one you use here, so nothing was changed. Try again with the account "+acc.Email+".")
		return
	}
	at := time.Now()
	if !id.AuthTime.IsZero() {
		if at.Sub(id.AuthTime) > session.FreshTTL {
			p.notConfirmed(w, "Your sign-in provider did not ask you to sign in again, so nothing was changed. Sign out there, then try again.")
			return
		}
		if id.AuthTime.Before(at) {
			at = id.AuthTime
		}
	}
	p.recordAccount(r, acc.ID, provenance.ActionSignin, provenance.SurfaceOIDC, provenance.AuthNone, string(id.Provider))
	if id.LogoutHint != "" {
		http.SetCookie(w, p.sessions.HintCookie(id.LogoutHint))
	}
	p.confirmed(w, r, acc, at)
}

func (p *provider) confirmed(w http.ResponseWriter, r *http.Request, acc *account.Account, at time.Time) {
	http.SetCookie(w, p.sessions.FreshCookie(acc.ID, acc.TokenVersion, at))
	p.redirect(w, r, confirmedPath)
}

func (p *provider) notConfirmed(w http.ResponseWriter, msg string) {
	p.renderMessage(w, msgView{Title: "Sign-in not confirmed", Body: msg, Back: confirmedPath})
}
