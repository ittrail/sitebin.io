//go:build ee

package ee

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/ee/account"
	"github.com/ittrail/sitebin.io/ee/authn"
)

// emailRoutes adds verification + password-reset endpoints when SMTP is on.
// Both concern local email+password accounts only, so SSO-only instances
// (SITEBIN_LOCAL_AUTH=false) don't mount them.
func (p *provider) emailRoutes(routes map[string]http.Handler) {
	if p.mailer == nil || !p.cfg.LocalAuth {
		return
	}
	routes["GET /account/verify"] = http.HandlerFunc(p.handleVerify)
	routes["POST /account/verify"] = http.HandlerFunc(p.handleVerifyPost)
	routes["GET /account/reset"] = http.HandlerFunc(p.handleResetGet)
	routes["POST /account/reset"] = http.HandlerFunc(p.handleResetPost)
	routes["GET /account/reset/confirm"] = http.HandlerFunc(p.handleResetConfirmGet)
	routes["POST /account/reset/confirm"] = http.HandlerFunc(p.handleResetConfirmPost)
}

// makeToken signs a time-limited token bound to an account + version, under
// a signer keyed by purpose ("verify", "reset"), so one can never be
// presented as the other. parseToken reverses it.
func (p *provider) makeToken(purpose, accountID string, ver int, ttl time.Duration) string {
	return p.signer("email:"+purpose).Sign(accountID+"|"+strconv.Itoa(ver), time.Now(), ttl)
}

func (p *provider) parseToken(purpose, token string) (accountID string, ver int, ok bool) {
	subj, ok := p.signer("email:"+purpose).Parse(token, time.Now())
	if !ok {
		return "", 0, false
	}
	parts := strings.SplitN(subj, "|", 2)
	if len(parts) != 2 {
		return "", 0, false
	}
	v, err := strconv.Atoi(parts[1])
	if err != nil {
		return "", 0, false
	}
	return parts[0], v, true
}

// sendVerification emails a verification link (best-effort; logs on failure).
func (p *provider) sendVerification(acc *account.Account) {
	if p.mailer == nil || acc.Email == "" {
		return
	}
	link := p.baseURL() + "/account/verify?token=" + p.makeToken("verify", acc.ID, 0, 24*time.Hour)
	if err := p.mailer.SendVerification(acc.Email, link); err != nil {
		slog.Error("send verification email", "account", acc.ID, "err", err)
	}
}

// verifyAccount is the account a verification token names. ok=false means the
// answer is already written.
func (p *provider) verifyAccount(w http.ResponseWriter, token string) (acc *account.Account, ok bool) {
	id, _, ok := p.parseToken("verify", token)
	if !ok {
		p.renderMessage(w, msgView{Title: "Verification failed", Body: "This link is invalid or has expired.", Back: "/account"})
		return nil, false
	}
	acc, err := p.accounts.ByID(id)
	if err != nil {
		p.renderMessage(w, msgView{Title: "Verification failed", Body: "Account not found.", Back: "/account"})
		return nil, false
	}
	return acc, true
}

// markVerified records that acc's address is the account holder's own, and
// answers the request.
func (p *provider) markVerified(w http.ResponseWriter, acc *account.Account) {
	if !acc.EmailVerified {
		if err := p.accounts.Update(acc, func(cur *account.Account) error { cur.EmailVerified = true; return nil }); err != nil {
			slog.Error("verify email", "account", acc.ID, "err", err)
			p.renderMessage(w, msgView{Title: "Verification failed", Body: "Your address could not be confirmed. Please open the link again.", Back: "/account"})
			return
		}
	}
	p.renderMessage(w, msgView{Title: "Email verified", Body: "Your email address is confirmed.", Back: "/account"})
}

// handleVerify opens the mailed link. The link proves that its reader gets
// the address's mail, not that the account is theirs: anybody can sign up
// with an address. So the address is confirmed at once only for the browser
// that is signed in to this account; everybody else -- a mail scanner that
// follows links included -- is asked for the account's password.
func (p *provider) handleVerify(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")
	acc, ok := p.verifyAccount(w, token)
	if !ok {
		return
	}
	if cur, in := p.currentAccount(r); acc.EmailVerified || in && cur.ID == acc.ID {
		p.markVerified(w, acc)
		return
	}
	p.renderVerify(w, http.StatusOK, token, acc.Email, "")
}

func (p *provider) handleVerifyPost(w http.ResponseWriter, r *http.Request) {
	token := r.PostFormValue("token")
	acc, ok := p.verifyAccount(w, token)
	if !ok {
		return
	}
	// The same budget as a sign-in: it is the same guess at the same password.
	if !p.limits.allowLogin(r, acc.Email) {
		w.Header().Set("Retry-After", "60")
		p.renderVerify(w, http.StatusTooManyRequests, token, acc.Email, tooManyAttempts)
		return
	}
	if in, err := p.local.Login(acc.Email, r.PostFormValue("password")); err != nil || in.ID != acc.ID {
		p.renderVerify(w, http.StatusOK, token, acc.Email, "Incorrect password.")
		return
	}
	p.markVerified(w, acc)
}

func (p *provider) renderVerify(w http.ResponseWriter, code int, token, email, msg string) {
	p.securityHeaders(w)
	w.WriteHeader(code)
	verifyTmpl.Execute(w, map[string]string{"Token": token, "Email": email, "Error": msg})
}

func (p *provider) handleResetGet(w http.ResponseWriter, r *http.Request) {
	p.securityHeaders(w)
	resetReqTmpl.Execute(w, nil)
}

func (p *provider) handleResetPost(w http.ResponseWriter, r *http.Request) {
	email := r.PostFormValue("email")
	// Throttled per address and per source, and the throttled answer is the
	// SAME page as the successful one: a limit that only fired for existing
	// accounts would be an enumeration oracle.
	if !p.limits.allowReset(r, email) {
		p.renderThrottledMessage(w, msgView{
			Title: "Check your email",
			Body:  "If an account exists for that address, a password-reset link is on its way.",
			Back:  "/account/login",
		})
		return
	}
	// Best-effort + uniform response: never reveal whether the email exists.
	if acc, err := p.accounts.ByEmail(email); err == nil && acc.PasswordHash != "" {
		link := p.baseURL() + "/account/reset/confirm?token=" + p.makeToken("reset", acc.ID, acc.TokenVersion, time.Hour)
		if err := p.mailer.SendPasswordReset(acc.Email, link); err != nil {
			slog.Error("send reset email", "account", acc.ID, "err", err)
		}
	}
	p.renderMessage(w, msgView{
		Title: "Check your email",
		Body:  "If an account exists for that address, a password-reset link is on its way.",
		Back:  "/account/login",
	})
}

func (p *provider) handleResetConfirmGet(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")
	id, ver, ok := p.parseToken("reset", token)
	if !ok {
		p.renderMessage(w, msgView{Title: "Reset link invalid", Body: "This link is invalid or has expired.", Back: "/account/reset"})
		return
	}
	acc, err := p.accounts.ByID(id)
	if err != nil || acc.TokenVersion != ver {
		p.renderMessage(w, msgView{Title: "Reset link expired", Body: "This link has already been used or has expired.", Back: "/account/reset"})
		return
	}
	p.securityHeaders(w)
	resetConfirmTmpl.Execute(w, map[string]string{"Token": token, "Error": ""})
}

func (p *provider) handleResetConfirmPost(w http.ResponseWriter, r *http.Request) {
	if !p.limits.allowResetConfirm(r) {
		p.renderThrottledMessage(w, msgView{Title: "Too many attempts", Body: "Please wait a few minutes and open your reset link again.", Back: "/account/reset"})
		return
	}
	token := r.PostFormValue("token")
	id, ver, ok := p.parseToken("reset", token)
	if !ok {
		p.renderMessage(w, msgView{Title: "Reset link invalid", Body: "This link is invalid or has expired.", Back: "/account/reset"})
		return
	}
	acc, err := p.accounts.ByID(id)
	if err != nil || acc.TokenVersion != ver {
		p.renderMessage(w, msgView{Title: "Reset link expired", Body: "This link has already been used or has expired.", Back: "/account/reset"})
		return
	}
	// ChangePassword bumps token_version, making this token single-use.
	if err := p.local.ChangePassword(acc, r.PostFormValue("password")); err != nil {
		msg := "Password must be at least 8 characters."
		if errors.Is(err, authn.ErrPasswordTooLong) {
			msg = "Password must be at most 256 characters."
		}
		p.securityHeaders(w)
		resetConfirmTmpl.Execute(w, map[string]string{"Token": token, "Error": msg})
		return
	}
	// The link was mailed to the address, and whoever holds it has just made
	// the account theirs: that proves the address, and it ends every other
	// credential. ChangePassword ended the sessions; the API tokens do not
	// follow the password, and whoever made them may not be this person.
	if err := p.accounts.Update(acc, func(cur *account.Account) error { cur.EmailVerified = true; return nil }); err != nil {
		slog.Error("password reset: could not record the verified address", "account", acc.ID, "err", err)
	}
	p.limits.clearLogin(acc.Email)
	if err := p.revokeTokens(acc); err != nil {
		slog.Error("password reset: could not revoke the API tokens", "account", acc.ID, "err", err)
		p.renderMessage(w, msgView{Title: "Password updated", Body: "You can now sign in with your new password. The account's API tokens could not be revoked: sign in and delete them on your account page.", Back: "/account/login"})
		return
	}
	p.renderMessage(w, msgView{Title: "Password updated", Body: "You can now sign in with your new password. Every session and API token of the account has ended.", Back: "/account/login"})
}

// revokeTokens deletes every API token of acc.
func (p *provider) revokeTokens(acc *account.Account) error {
	toks, err := p.accounts.ListTokens(acc)
	for _, t := range toks {
		err = errors.Join(err, p.accounts.DeleteToken(acc, t.ID))
	}
	return err
}
