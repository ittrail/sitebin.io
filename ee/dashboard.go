//go:build ee

package ee

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/ee/account"
	"github.com/ittrail/sitebin.io/ee/authn"
	"github.com/ittrail/sitebin.io/ee/billing"
	"github.com/ittrail/sitebin.io/ee/eeconfig"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/provenance"
	"github.com/ittrail/sitebin.io/internal/store"
)

// PublicRoutes mounts the account dashboard and auth endpoints on the main
// domain. All handlers are enterprise-only.
func (p *provider) PublicRoutes() map[string]http.Handler {
	if !p.cfg.Enabled() {
		return nil
	}
	routes := map[string]http.Handler{
		"GET /account":                                     http.HandlerFunc(p.handleRoot),
		"GET /account/login":                               http.HandlerFunc(p.handleLoginGet),
		"POST /account/login":                              http.HandlerFunc(p.handleLoginPost),
		"GET /account/signup":                              http.HandlerFunc(p.handleSignupGet),
		"POST /account/signup":                             http.HandlerFunc(p.handleSignupPost),
		"POST /account/logout":                             http.HandlerFunc(p.handleLogout),
		"GET " + signedOutPath:                             http.HandlerFunc(p.handleSignedOut),
		"POST /account/tier":                               http.HandlerFunc(p.handleSelectTier),
		"POST /account/sites/{id}/rotate":                  http.HandlerFunc(p.handleRotate),
		"POST /account/sites/{id}/name":                    http.HandlerFunc(p.handleRenameSite),
		"POST /account/sites/{id}/tags/add":                http.HandlerFunc(p.handleAddSiteTag),
		"POST /account/sites/{id}/tags/remove":             http.HandlerFunc(p.handleRemoveSiteTag),
		"POST /account/sites/{id}/delete":                  http.HandlerFunc(p.handleDeleteSite),
		"GET /account/adopt":                               http.HandlerFunc(p.handleAdoptGet),
		"POST /account/adopt":                              http.HandlerFunc(p.handleAdoptPost),
		"GET /account/tags":                                http.HandlerFunc(p.handleTagsPage),
		"POST /account/tags/groups":                        http.HandlerFunc(p.handleCreateTagGroup),
		"POST /account/tags/groups/{gid}":                  http.HandlerFunc(p.handleUpdateTagGroup),
		"POST /account/tags/groups/{gid}/delete":           http.HandlerFunc(p.handleDeleteTagGroup),
		"POST /account/tags/tag":                           http.HandlerFunc(p.handleTagOp),
		"POST /account/delete":                             http.HandlerFunc(p.handleDeleteAccount),
		"POST /account/delete/confirm":                     http.HandlerFunc(p.handleDeleteAccountConfirm),
		"POST /account/tokens":                             http.HandlerFunc(p.handleCreateToken),
		"POST /account/tokens/{id}/delete":                 http.HandlerFunc(p.handleDeleteToken),
		"GET /account/admin":                               http.HandlerFunc(p.handleAdmin),
		"GET /account/admin/sites/{id}/trail":              http.HandlerFunc(p.handleAdminTrail),
		"GET /account/admin/accounts/{id}":                 http.HandlerFunc(p.handleAdminAccount),
		"POST /account/admin/sites/{id}/delete":            http.HandlerFunc(p.handleAdminDelete),
		"POST /account/admin/sites/{id}/expiry":            http.HandlerFunc(p.handleAdminExpiry),
		"POST /account/admin/sites/{id}/lock":              http.HandlerFunc(p.handleAdminLock),
		"POST /account/admin/sites/{id}/unlock":            http.HandlerFunc(p.handleAdminUnlock),
		"POST /account/admin/sites/{id}/hold":              http.HandlerFunc(p.handleAdminHold),
		"POST /account/admin/sites/{id}/unhold":            http.HandlerFunc(p.handleAdminUnhold),
		"POST /account/admin/sites/{id}/review":            http.HandlerFunc(p.handleAdminReview),
		"GET /account/admin/reports":                       http.HandlerFunc(p.handleAdminReports),
		"GET /account/admin/containers":                    http.HandlerFunc(p.handleAdminContainers),
		"POST /account/admin/containers/defaults":          http.HandlerFunc(p.handleAdminContainerDefaults),
		"POST /account/admin/containers/sites/{id}/limits": http.HandlerFunc(p.handleAdminContainerLimits),
		"POST /account/admin/backups/restore":              http.HandlerFunc(p.handleAdminBackupRestore),
		"POST /account/admin/backups/copies/{name}/delete": http.HandlerFunc(p.handleAdminBackupCopyDelete),
	}
	p.oauthRoutes(routes)
	p.emailRoutes(routes)
	p.billingRoutes(routes)
	p.gdprRoutes(routes)
	p.zoneRoutes(routes)
	p.transferRoutes(routes)
	p.shareRoutes(routes)
	p.clusterRoutes(routes)
	p.confirmRoutes(routes)
	p.workspaceRoutes(routes)
	// Every account route learns which interface the account chose (the
	// workspace frame) and whether the request wants JSON answers. And every
	// one that takes a body takes a bounded one: a form is parsed before
	// anything else is known about a request, so its size is the only limit
	// there is on what a parse holds in memory or puts in /tmp.
	for pat, h := range routes {
		h = p.withUI(h)
		if strings.HasPrefix(pat, "POST ") && !p.boundsItsBody(pat) {
			h = boundForm(h)
		}
		if signedOutForms[pat] {
			h = p.ownPagesOnly(h)
		}
		routes[pat] = h
	}
	return routes
}

// signedOutForms are the forms a visitor sends before there is a session, so
// with no CSRF token to carry. Several of them end in one.
var signedOutForms = map[string]bool{
	"POST /account/login":         true,
	"POST /account/signup":        true,
	"POST /account/verify":        true,
	"POST /account/reset":         true,
	"POST /account/reset/confirm": true,
}

// ownPagesOnly refuses a POST a browser sends for a page of another address:
// Sec-Fetch-Site says so ("none" is the person at the keyboard: a form sent
// again on a reload), or, from a browser that sends none (Safari before 16.4,
// any browser on a plain-HTTP instance), Origin names another host than the
// request and the instance's own address, which a proxy may tell apart. The
// account pages' Referrer-Policy lets a browser name this one. A client that
// sends neither is no browser, and nobody's browser is signed in by it.
func (p *provider) ownPagesOnly(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		foreign := false
		if s := r.Header.Get("Sec-Fetch-Site"); s != "" {
			foreign = s != "same-origin" && s != "none"
		} else if o := r.Header.Get("Origin"); o != "" {
			u, err := url.Parse(o)
			own, _ := url.Parse(p.baseURL())
			foreign = err != nil || u.Host == "" || !strings.EqualFold(u.Host, r.Host) && (own == nil || !strings.EqualFold(u.Host, own.Host))
		}
		if foreign {
			p.securityHeaders(w)
			w.WriteHeader(http.StatusForbidden)
			msgTmpl.Execute(w, msgView{Title: "Please use the form on this page", Body: "That form was sent from another website, so nothing was done. Open the sign-in page here and send it again.", Back: "/account/login?stay=1"})
			return
		}
		h.ServeHTTP(w, r)
	})
}

// accountFormLimit bounds the body of an account form. The largest real one
// names a few hundred sites.
const accountFormLimit = 256 << 10

func boundForm(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, accountFormLimit)
		h.ServeHTTP(w, r)
	})
}

// boundsItsBody names the routes that are no form: orders and events of other
// servers, whose handlers read the raw body, up to a limit of their own.
func (p *provider) boundsItsBody(pat string) bool {
	switch pat {
	case "POST " + gdprDeletePath, "POST " + gdprExportPath, "POST " + gdprSuspendPath:
		return true
	}
	wr, ok := p.billing.(billing.WebhookReceiver)
	return ok && pat == "POST /account/billing/"+wr.WebhookPath()+"/webhook"
}

// canCheckout reports whether a backend is active and can sell a plan. It
// deliberately does not say WHICH: the dashboard posts to one neutral route,
// so the page cannot leak the processor — and there is no longer a preference
// to express, because eeconfig refuses to start with an ambiguous choice.
func (p *provider) canCheckout() bool { return p.billing != nil }

// providerButton is one sign-in option on the login/signup page.
type providerButton struct {
	ID    string // path segment: /account/auth/<id>
	Label string // button text
}

// oauthButtons returns the configured providers for the login/signup page,
// in a stable order with display labels (the generic issuer's label is
// operator-configured, e.g. the SSO product's name).
func (p *provider) oauthButtons() []providerButton {
	labels := map[account.Provider]string{
		account.Google:    "Google",
		account.Microsoft: "Microsoft",
	}
	if p.cfg.OIDC != nil {
		labels[account.OIDCProv] = p.cfg.OIDC.Label
	}
	var out []providerButton
	for _, prov := range []account.Provider{account.OIDCProv, account.Google, account.Microsoft} {
		if p.oidc.Configured(prov) {
			out = append(out, providerButton{ID: string(prov), Label: labels[prov]})
		}
	}
	return out
}

func (p *provider) handleRoot(w http.ResponseWriter, r *http.Request) {
	acc, ok := p.currentAccount(r)
	if !ok {
		p.redirect(w, r, "/account/login")
		return
	}
	// Sliding lifetime: a render re-issues the cookie for a full term.
	http.SetCookie(w, p.sessions.Cookie(acc.ID, acc.TokenVersion))
	if p.uiOf(acc) == uiWorkspace {
		p.renderWorkspace(w, r, acc)
		return
	}
	p.renderDashboard(w, r, acc, p.takeNotice(w, r, acc))
}

// ssoRedirect sends the visitor straight to the identity provider when local
// auth is off and exactly one provider is configured — no login mask at all.
// ?stay=1 renders the page instead (used by OAuth error pages to avoid a
// redirect loop).
func (p *provider) ssoRedirect(w http.ResponseWriter, r *http.Request) bool {
	if p.cfg.LocalAuth || r.URL.Query().Get("stay") == "1" {
		return false
	}
	if btns := p.oauthButtons(); len(btns) == 1 {
		p.redirect(w, r, "/account/auth/"+btns[0].ID)
		return true
	}
	return false
}

func (p *provider) handleLoginGet(w http.ResponseWriter, r *http.Request) {
	if _, ok := p.currentAccount(r); ok {
		p.redirect(w, r, "/account")
		return
	}
	if p.ssoRedirect(w, r) {
		return
	}
	p.renderAuth(w, "login", "", "")
}

func (p *provider) handleLoginPost(w http.ResponseWriter, r *http.Request) {
	if !p.cfg.LocalAuth {
		http.NotFound(w, r)
		return
	}
	email := r.PostFormValue("email")
	// Consulted BEFORE the password is looked at: the limiter is what keeps a
	// guess from costing a 64 MiB hash, so it has to answer first.
	if !p.limits.allowLogin(r, email) {
		p.renderThrottled(w, "login", email)
		return
	}
	acc, err := p.local.Login(email, r.PostFormValue("password"))
	if err != nil {
		p.renderAuth(w, "login", email, "Incorrect email or password.")
		return
	}
	if acc.Suspended() {
		p.renderAuth(w, "login", email, msgSuspendedAccount)
		return
	}
	p.recordAccount(r, acc.ID, provenance.ActionSignin, provenance.SurfaceLocal, provenance.AuthPassword, "")
	http.SetCookie(w, p.sessions.Cookie(acc.ID, acc.TokenVersion))
	// A password sign-in has no provider session to end: a hint an earlier
	// SSO sign-in left in this browser is not this session's.
	http.SetCookie(w, p.sessions.ClearHint())
	p.landing(w, r)
}

func (p *provider) handleSignupGet(w http.ResponseWriter, r *http.Request) {
	if _, ok := p.currentAccount(r); ok {
		p.redirect(w, r, "/account")
		return
	}
	if p.ssoRedirect(w, r) {
		return
	}
	p.renderAuth(w, "signup", "", "")
}

func (p *provider) handleSignupPost(w http.ResponseWriter, r *http.Request) {
	if !p.cfg.LocalAuth {
		http.NotFound(w, r)
		return
	}
	email := r.PostFormValue("email")
	if !p.limits.allowSignup(r) {
		p.renderThrottled(w, "signup", email)
		return
	}
	acc, err := p.local.Signup(email, r.PostFormValue("password"), p.tierForNewAccount())
	if err != nil {
		msg := "Could not create the account."
		switch err {
		case authn.ErrWeakPassword:
			msg = "Password must be at least 8 characters."
		case authn.ErrPasswordTooLong:
			msg = "Password must be at most 256 characters."
		case account.ErrEmailTaken:
			msg = "That email is already registered."
		case account.ErrBadEmail:
			msg = "Please enter a valid email address."
		}
		p.renderAuth(w, "signup", email, msg)
		return
	}
	p.sendVerification(acc)
	p.recordAccount(r, acc.ID, provenance.ActionSignup, provenance.SurfaceLocal, provenance.AuthPassword, "")
	http.SetCookie(w, p.sessions.Cookie(acc.ID, acc.TokenVersion))
	http.SetCookie(w, p.sessions.ClearHint())
	p.landing(w, r)
}

// signedOutPath is where every sign-out ends, and the address declared to
// the stack as the client's post-logout redirect URI.
const signedOutPath = "/account/signed-out"

// handleLogout ends EVERY session of the account, not just the cookie that
// asked. Sessions are stateless signed cookies, so clearing one changes
// nothing a thief holds; bumping the account's token version — the number
// every cookie is checked against — is the only revocation there is, and
// "sign out everywhere" is what a person clicking Sign out on a shared
// machine means anyway. Behind the CSRF token, because a cross-site form
// signing people out is a nuisance an attacker should not have.
//
// Then it ends the identity provider's session too, for an account signed in
// through the operator's own issuer: otherwise the next sign-in is answered
// silently by the provider with the same person, and no other account can
// ever be chosen. That hop leaves this origin from a form POST, which the
// dashboard's form-action 'self' forbids as a redirect, so it is a handoff
// page.
func (p *provider) handleLogout(w http.ResponseWriter, r *http.Request) {
	acc, ok := p.currentAccount(r)
	if !ok {
		http.SetCookie(w, p.sessions.Clear())
		http.SetCookie(w, p.sessions.ClearHint())
		p.redirect(w, r, signedOutPath)
		return
	}
	if !p.checkCSRF(r, acc) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if err := p.accounts.Update(acc, func(cur *account.Account) error { cur.TokenVersion++; return nil }); err != nil {
		slog.Error("logout: could not revoke sessions", "account", acc.ID, "err", err)
	}
	http.SetCookie(w, p.sessions.Clear())
	http.SetCookie(w, p.sessions.ClearHint())
	if dest := p.providerLogoutURL(r, acc, p.sessions.Hint(r)); dest != "" {
		label := "your identity provider"
		if p.cfg.OIDC != nil && p.cfg.OIDC.Label != "" {
			label = p.cfg.OIDC.Label
		}
		p.leaveTo(w, dest, "Signing you out", "Ending your sign-in at "+label+" as well.")
		return
	}
	p.redirect(w, r, signedOutPath)
}

// providerLogoutURL is the identity provider's end-session URL for acc, or ""
// when there is no provider session to end from here. A failure is logged and
// answered with "": the person is signed out of Sitebin either way, and an
// unreachable provider must not keep them on the dashboard.
func (p *provider) providerLogoutURL(r *http.Request, acc *account.Account, hint string) string {
	dest, err := p.oidc.LogoutURL(r.Context(), acc.Provider, acc.OAuthSubject, hint, p.baseURL()+signedOutPath)
	if err != nil {
		slog.Warn("logout: the identity provider's sign-out is unavailable; signed out of sitebin only",
			"account", acc.ID, "provider", acc.Provider, "err", err)
		return ""
	}
	return dest
}

// handleSignedOut is the page every sign-out ends on. It never redirects —
// the old sign-out went to /account/login, which on an SSO-only instance
// sends the browser straight back into the provider, and the Sign out button
// looked dead. Its sign-in buttons start a FRESH request (fresh=1), which the
// provider answers with its login page or account chooser rather than with
// whichever session it still holds.
func (p *provider) handleSignedOut(w http.ResponseWriter, r *http.Request) {
	p.securityHeaders(w)
	signedOutTmpl.Execute(w, signedOutView{
		Providers: p.oauthButtons(),
		LocalAuth: p.cfg.LocalAuth,
	})
}

type signedOutView struct {
	Providers []providerButton
	LocalAuth bool
}

// handleSelectTier lets a user switch to a free (non-paid) tier when
// self-select is enabled. Upgrading to a paid tier goes through billing.
func (p *provider) handleSelectTier(w http.ResponseWriter, r *http.Request) {
	acc, ok := p.currentAccount(r)
	if !ok {
		p.redirect(w, r, "/account/login")
		return
	}
	if !p.checkCSRF(r, acc) || !p.cfg.SelfSelect {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	t, ok := p.cfg.Tier(r.PostFormValue("tier"))
	if !ok {
		http.Error(w, "unknown tier", http.StatusBadRequest)
		return
	}
	if t.Paid() {
		http.Error(w, "upgrading to a paid tier requires checkout", http.StatusForbidden)
		return
	}
	// An unlisted tier is the operator's to give, never the customer's to
	// take, and so is one that carries the admin flag.
	if t.Unlisted() || t.Admin {
		http.Error(w, "this plan is not on offer", http.StatusForbidden)
		return
	}
	if err := p.accounts.Update(acc, func(cur *account.Account) error { cur.Tier = t.ID; return nil }); err != nil {
		http.Error(w, "could not change tier", http.StatusInternalServerError)
		return
	}
	// acc.Tier is now t.ID, so syncTier would see no difference; restamp directly.
	p.restampSites(acc, t)
	p.redirect(w, r, "/account")
}

func (p *provider) handleRotate(w http.ResponseWriter, r *http.Request) {
	acc, ok := p.currentAccount(r)
	if !ok {
		p.redirect(w, r, "/account/login")
		return
	}
	viewID := r.PathValue("id")
	if !p.checkCSRF(r, acc) || !p.owns(acc, viewID) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	// The core checks the owner again under the site lock: a transfer that
	// committed after owns() must not hand the sender a password to the
	// recipient's site.
	pw, err := p.rotateIfOwner(viewID, acc.ID)
	if errors.Is(err, ext.ErrSiteLocked) {
		p.renderLocked(w)
		return
	}
	if errors.Is(err, ext.ErrNotOwner) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if err != nil {
		http.Error(w, "could not reset the edit password", http.StatusInternalServerError)
		return
	}
	p.recordSite(r, acc, viewID, provenance.ActionRotatePassword, "")
	p.renderMessage(w, msgView{
		Title:  "New edit password",
		Body:   "This is the only time it is shown — store it now.",
		Detail: pw,
		Back:   "/account",
	})
}

// handleRenameSite sets or clears a site's name from the dashboard. The edit
// page has the same setting, but it needs the site's edit password, and an
// owner who does not have it to hand would otherwise have to RESET it to name
// a site — breaking any deploy that still uses the old one.
func (p *provider) handleRenameSite(w http.ResponseWriter, r *http.Request) {
	acc, ok := p.currentAccount(r)
	if !ok {
		p.redirect(w, r, "/account/login")
		return
	}
	viewID := r.PathValue("id")
	if !p.checkCSRF(r, acc) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	// The owner, or an admin the site is shared with (manages). Rotate and
	// delete stay the owner's alone. The core checks the owner the answer
	// was decided against again under the site lock.
	ownerID, owner, admin := p.managedBy(acc, viewID)
	if !owner && !admin {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	err := p.setNameIfOwner(viewID, ownerID, r.PostFormValue("name"))
	switch {
	case errors.Is(err, ext.ErrNotOwner):
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	case errors.Is(err, store.ErrBadSiteName):
		p.securityHeaders(w)
		w.WriteHeader(http.StatusBadRequest)
		msgTmpl.Execute(w, msgView{Title: "That name was not saved", Body: "Sorry — " + err.Error() + ".", Back: "/account"})
		return
	case errors.Is(err, ext.ErrSiteLocked):
		p.renderLocked(w)
		return
	case err != nil:
		slog.Error("rename site", "account", acc.ID, "site", viewID, "err", err)
		http.Error(w, "could not rename the site", http.StatusInternalServerError)
		return
	}
	p.recordSite(r, acc, viewID, provenance.ActionRename, "")
	p.redirect(w, r, "/account")
}

func (p *provider) handleDeleteSite(w http.ResponseWriter, r *http.Request) {
	acc, ok := p.currentAccount(r)
	if !ok {
		p.redirect(w, r, "/account/login")
		return
	}
	viewID := r.PathValue("id")
	if !p.checkCSRF(r, acc) || !p.owns(acc, viewID) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if r.FormValue("confirm") == "" && p.askVersionB(w, acc, viewID) {
		return
	}
	// The core re-checks the owner under the site lock, so a transfer that
	// committed after owns() cannot cost the new owner their site.
	if _, err := p.deleteOwnedSiteStrict(viewID, acc.ID); err != nil {
		switch {
		case errors.Is(err, ext.ErrNotOwner):
			http.Error(w, "forbidden", http.StatusForbidden)
		case errors.Is(err, ext.ErrSiteLocked):
			p.renderLocked(w)
		case errors.Is(err, ext.ErrSiteRemains):
			// Deleted, and it stays the account's until its last file is gone.
			p.recordSiteDelete(r, acc, viewID)
			p.renderRemains(w, err, "/account")
		default:
			http.Error(w, "could not delete the site", http.StatusInternalServerError)
		}
		return
	}
	p.accounts.UnlinkSite(acc, viewID)
	p.recordSiteDelete(r, acc, viewID)
	p.redirect(w, r, "/account")
}

// The questions before version b of a test is deleted, while the test runs and
// while the tested site's take-over of it is unfinished. The site's own page
// asks them with the same words (web/static/edit.js).
const (
	versionBRuns   = "This site is version B of a running test. Visitors will see version A only."
	versionBNeeded = "Another site is taking over this site's files as version B of its test, and that is not finished. Without this site it cannot be finished, and that site may be left with a mix of both versions' files."
)

// versionBQuestion is what a delete of the site is asked with once more, or "".
func versionBQuestion(site ext.SiteInfo) string {
	switch {
	case site.TestTakenOver:
		return versionBNeeded
	case site.TestVersionB:
		return versionBRuns
	}
	return ""
}

// askVersionB answers a delete of version b of a test with versionBQuestion,
// and reports whether it did: with confirm set the same request deletes. The
// classic page is asked with a page of its own, because the dashboard's CSP
// allows no script; the workspace shows the refusal's text as its question.
func (p *provider) askVersionB(w http.ResponseWriter, acc *account.Account, viewID string) bool {
	info, ok := p.host.Sites().Info(viewID)
	question := versionBQuestion(info)
	if !ok || question == "" {
		return false
	}
	if u, ok := uiJSON(w); ok {
		u.WriteHeader(http.StatusConflict)
		u.answer(uiAnswer{Error: question, Confirm: true})
		return true
	}
	name := info.Name
	if name == "" {
		name = viewID
	}
	p.securityHeaders(w)
	deleteVersionBTmpl.Execute(w, struct{ ID, Name, Question, CSRF string }{viewID, name, question, p.csrf(acc)})
	return true
}

// renderLocked answers an owner's change to a site the operator has locked.
// The dashboard hides those buttons on a locked site; this is the answer for
// a form posted from a page rendered before the lock.
func (p *provider) renderLocked(w http.ResponseWriter) {
	p.securityHeaders(w)
	w.WriteHeader(http.StatusForbidden)
	msgTmpl.Execute(w, msgView{
		Title: "This site is locked by the operator",
		Body:  "It is not served, and it cannot be changed or deleted while the lock is in place.",
		Back:  "/account",
	})
}

// renderRemains answers a delete that could not remove everything: err's text
// says what is in the way.
func (p *provider) renderRemains(w http.ResponseWriter, err error, back string) {
	p.securityHeaders(w)
	w.WriteHeader(http.StatusConflict)
	msgTmpl.Execute(w, msgView{
		Title: "The site is deleted, but not everything is gone",
		Body:  err.Error() + " The site is served to nobody, and its domains are free. If this stays, the operator of this instance can remove the rest.",
		Back:  back,
	})
}

// occupied is how many of the account's sites, named by ids, take a place of
// its plan: all but those that are deleted and not gone yet. It reads every
// site, so it is asked only where the plan's number would refuse something.
func (p *provider) occupied(ids []string) int {
	n := len(ids)
	for _, id := range ids {
		if info, ok := p.host.Sites().Info(id); ok && info.Locked.Deleted() {
			n--
		}
	}
	return n
}

// lockedSites lists the account's sites the operator holds locked. An
// account with one cannot be deleted — by its owner or by the stack's
// erasure order — because deleting it would end the hold. Both deletions ask
// it first, so it first links any marker the account lost for a site
// meta.json gives it (linkOwnedMarkers): the check, and the deletion that
// lists the account's sites by marker after it, then see every site the
// account owns.
func (p *provider) lockedSites(acc *account.Account) ([]string, error) {
	if err := p.linkOwnedMarkers(acc); err != nil {
		return nil, err
	}
	infos, err := p.ownedSiteInfos(acc)
	if err != nil {
		return nil, err
	}
	var locked []string
	for _, info := range infos {
		if info.Locked.Holds() {
			locked = append(locked, info.ViewID)
		}
	}
	return locked, nil
}

// refuseLockedDeletion answers a local account deletion while one of the
// account's sites is locked, and reports whether it did. It runs before
// anything is cancelled or deleted: a subscription ended for an account that
// then stays would be the worst of both.
func (p *provider) refuseLockedDeletion(w http.ResponseWriter, acc *account.Account) bool {
	locked, err := p.lockedSites(acc)
	if err != nil {
		slog.Error("account deletion: could not check the account's sites for locks", "account", acc.ID, "err", err)
		http.Error(w, "could not delete the account", http.StatusInternalServerError)
		return true
	}
	if len(locked) == 0 {
		return false
	}
	slog.Info("account deletion refused: the operator holds sites of the account locked", "account", acc.ID, "sites", locked)
	p.securityHeaders(w)
	w.WriteHeader(http.StatusConflict)
	msgTmpl.Execute(w, msgView{
		Title: "Account not deleted",
		Body:  "The operator has locked one or more of this account's sites, so the account cannot be deleted while the lock is in place. Nothing was deleted or cancelled. Contact the operator of this instance.",
		Back:  "/account",
	})
	return true
}

// deleteConfirmView is the confirmation step of a local account deletion:
// what goes, and whether a subscription has to be ended first.
type deleteConfirmView struct {
	Email        string
	CSRF         string
	Sites        int
	Tokens       int
	Subscription string // the provider's name when a live subscription will be cancelled first
}

// liveSubscription reports whether acc holds a subscription that is still
// charging — one a deletion has to end before the account may go.
func liveSubscription(acc *account.Account) bool {
	return acc.Billing != nil && acc.Billing.Subscription != "" && acc.Billing.Status != "canceled"
}

// handleDeleteAccount is step ONE of a local deletion: it renders the
// confirmation and deletes nothing. The dashboard's CSP has no
// 'unsafe-inline', so a confirm() dialog on the form would silently never
// run — the confirmation has to be a page the server renders, exactly as the
// admin console's is.
func (p *provider) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	acc, ok := p.currentAccount(r)
	if !ok {
		p.redirect(w, r, "/account/login")
		return
	}
	if !p.checkCSRF(r, acc) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	// A stack identity is deleted where it lives. The console erases it and
	// the stack orders this instance to erase its half (handleGDPRDelete);
	// deleting here first would leave the identity behind, still a member of
	// this app, with nothing of its own left to come back to.
	if p.stackDeletion(acc) {
		p.leaveToAccountDeletion(w)
		return
	}
	if p.refuseLockedDeletion(w, acc) {
		return
	}
	ids, _ := p.ownedSiteIDs(acc)
	toks, _ := p.accounts.ListTokens(acc)
	v := deleteConfirmView{Email: acc.Email, CSRF: p.csrf(acc), Sites: len(ids), Tokens: len(toks)}
	if liveSubscription(acc) {
		v.Subscription = acc.Billing.Provider
	}
	p.securityHeaders(w)
	deleteConfirmTmpl.Execute(w, v)
}

// handleDeleteAccountConfirm is step TWO: the subscription is ended first,
// then the account, its sites and its tokens go. It fails closed on the
// subscription — an account that cannot stop being charged is not deleted,
// and the page says so.
func (p *provider) handleDeleteAccountConfirm(w http.ResponseWriter, r *http.Request) {
	acc, ok := p.currentAccount(r)
	if !ok {
		p.redirect(w, r, "/account/login")
		return
	}
	if !p.checkCSRF(r, acc) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if p.stackDeletion(acc) {
		p.leaveToAccountDeletion(w)
		return
	}
	if p.refuseLockedDeletion(w, acc) {
		return
	}
	cancelledNote := ""
	if liveSubscription(acc) {
		cancelledNote = " Your subscription has already been cancelled."
	}
	if liveSubscription(acc) {
		if err := p.cancelSubscription(r, acc); err != nil {
			slog.Error("account deletion: subscription could not be cancelled; keeping the account",
				"account", acc.ID, "provider", acc.Billing.Provider, "err", err)
			p.renderMessage(w, msgView{
				Title: "Account not deleted",
				Body:  "Your subscription could not be cancelled, so your account was kept: deleting it now would leave you paying for nothing. Cancel the subscription under Billing first, or try again in a few minutes.",
				Back:  "/account",
			})
			return
		}
	}
	// Shares, offers and invitations end first; the account is never deleted
	// while a share of it may still grant access.
	if err := p.beforeAccountDelete(acc, changeBy(r, acc)); err != nil {
		slog.Error("account deletion: could not end the account's shares and offers; keeping the account", "account", acc.ID, "err", err)
		p.securityHeaders(w)
		w.WriteHeader(http.StatusInternalServerError)
		msgTmpl.Execute(w, msgView{
			Title: "Account not deleted",
			Body:  "Your shares and transfers could not be ended just now, so your account was kept. Nothing else was deleted." + cancelledNote + " Please try again in a few minutes.",
			Back:  "/account",
		})
		return
	}
	if _, err := p.deleteAccountAndSites(acc); err != nil {
		if remain := new(sitesRemain); errors.As(err, &remain) {
			// The sites are named, and none of the files: the log outlives them.
			slog.Error("account deletion: some files of the account's sites could not be removed; the account is kept", "account", acc.ID, "sites", remain.ids, "err", store.Kinds(err))
		} else {
			slog.Error("account deletion failed", "account", acc.ID, "err", err)
		}
		if errors.Is(err, ext.ErrSiteRemains) {
			p.securityHeaders(w)
			w.WriteHeader(http.StatusConflict)
			msgTmpl.Execute(w, msgView{
				Title: "Account not deleted yet",
				Body:  "Your sites are deleted and served to nobody, but some of their files could not be removed yet, so your account was kept: your list of sites says what is in the way." + cancelledNote + " Sitebin tries again by itself. Delete the account again once the list is empty; if it stays, contact the operator of this instance.",
				Back:  "/account",
			})
			return
		}
		http.Error(w, "could not delete the account", http.StatusInternalServerError)
		return
	}
	p.releaseZones(acc.ID)
	slog.Info("account deleted by its owner", "account", acc.ID)
	http.SetCookie(w, p.sessions.Clear())
	p.renderMessage(w, msgView{
		Title: "Account deleted",
		Body:  "Your account and all its sites have been removed.",
		Back:  "/account/login",
	})
}

// cancelSubscription ends acc's live subscription through the active backend.
// The backend has to be the one that issued the subscription AND able to
// cancel: a subscription with a provider this instance no longer runs cannot
// be ended from here, and saying so beats deleting around it.
func (p *provider) cancelSubscription(r *http.Request, acc *account.Account) error {
	if p.billing == nil || p.billing.Name() != acc.Billing.Provider {
		return fmt.Errorf("subscription belongs to %q, which is not the active billing backend", acc.Billing.Provider)
	}
	c, ok := p.billing.(billing.SubscriptionCanceller)
	if !ok {
		return fmt.Errorf("the %s backend cannot cancel subscriptions from here", p.billing.Name())
	}
	if err := c.CancelSubscription(r.Context(), p.billingCustomer(acc)); err != nil {
		return err
	}
	// Recorded before the deletion, so a failure between the two leaves the
	// account saying what the provider now says.
	return p.accounts.Update(acc, func(cur *account.Account) error {
		if cur.Billing != nil {
			cur.Billing.Status = "canceled"
		}
		return nil
	})
}

// ---- rendering ----

func (p *provider) redirect(w http.ResponseWriter, r *http.Request, path string) {
	if u, ok := uiJSON(w); ok {
		u.answer(uiAnswer{OK: u.status < 400, Redirect: path})
		return
	}
	http.Redirect(w, r, path, http.StatusSeeOther)
}

// leaveTo answers a form submission whose destination is another origin.
// Not a redirect: see handoffTmpl for why the browser would drop one.
func (p *provider) leaveTo(w http.ResponseWriter, url, title, body string) {
	if u, ok := uiJSON(w); ok {
		u.answer(uiAnswer{OK: true, Leave: url})
		return
	}
	p.securityHeaders(w)
	w.WriteHeader(http.StatusOK)
	handoffTmpl.Execute(w, struct{ URL, Title, Body string }{url, title, body})
}

func (p *provider) securityHeaders(w http.ResponseWriter) {
	csp := "default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; " +
		"script-src " + copyScriptCSP + "; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"
	if uiFrame(w) {
		// The workspace frame runs its own scripts (shell.js) as well.
		csp = workspaceCSP()
	}
	w.Header().Set("Content-Security-Policy", csp)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	// same-origin tells no other site anything, and lets a browser name this
	// host in the Origin of a form it posts here (ownPagesOnly).
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
}

type authView struct {
	Mode         string // login | signup
	Email        string
	Error        string
	Providers    []providerButton
	EmailEnabled bool
	LocalAuth    bool
}

func (p *provider) renderAuth(w http.ResponseWriter, mode, email, errMsg string) {
	p.securityHeaders(w)
	authTmpl.Execute(w, authView{
		Mode: mode, Email: email, Error: errMsg,
		Providers: p.oauthButtons(), EmailEnabled: p.mailer != nil,
		LocalAuth: p.cfg.LocalAuth,
	})
}

// accountStorageText is "X of Y" for the plan's account storage cap, over the
// account's own rows (a shared site counts for its owner, a locked one for
// nobody — the store's rule), or "" when the plan caps no account.
func accountStorageText(rows []siteRow, cap int64) string {
	if cap <= 0 {
		return ""
	}
	var held int64
	for _, r := range rows {
		if !r.Shared && r.Locked == nil {
			held += r.Bytes + r.GitBytes
		}
	}
	return humanBytes(held) + " of " + humanBytes(cap)
}

type siteRow struct {
	ext.SiteInfo
	SizeText   string
	ExpiryText string
	CSRF       string
	// GitText is the size of the site's Git repository, "" when it has none;
	// the Delete button names the repository when it is set.
	GitText string
	// LockedText is the lock's date, for the line a locked site shows in
	// place of its actions. Who placed it is not shown to the owner. A
	// deleted site that is not gone yet (Locked.Deleted) has its own line.
	LockedText string
	// Tags are the site's tags as chips, by group then name. They shadow
	// SiteInfo.Tags (the stored spellings) in the template.
	Tags []tagChip

	// The owner's row: whether the share form shows, the admins the site is
	// shared with and the invitations still open.
	CanShare   bool
	AdminRows  []shareAdminRow
	InviteRows []shareInviteRow
	// A shared row: a site another account owns and shares with this one.
	// SharedPaused says the standing does not hold now (no Manage, no tags),
	// and SharedPausedText why, in plain words.
	Shared           bool
	SharedBy         string
	SharedUntil      string
	SharedPaused     bool
	SharedPausedText string
}

// expiryText is the site row's lifetime line. A downgrade puts a 30-day grace
// date on every site the account owns, and this is where the owner reads it —
// the pricing FAQ promises exactly that.
func expiryText(t *time.Time) string {
	if t == nil {
		return "no expiry"
	}
	return "expires " + t.Local().Format("2006-01-02")
}

type tierOption struct {
	ID      string
	Label   string
	Current bool
	Paid    bool
	Price   string
}

// planOptions is the list of plans an account's pages show: every tier in
// catalogue order, minus the unlisted ones and the admin tiers the account is
// not on. Those are the operator's to give; only their holder may see them, as
// the current plan.
func (p *provider) planOptions(current eeconfig.Tier) []tierOption {
	opts := []tierOption{}
	for _, t := range p.cfg.Tiers {
		if (t.Unlisted() || t.Admin) && t.ID != current.ID {
			continue
		}
		label := t.Label
		if label == "" {
			label = t.ID
		}
		// Label formats the amount when there is one and falls back to the
		// display string only when there is not. Reading Display outright
		// printed nothing for every PayGate tier, which carries amounts and
		// no display string: paid plans were offered at a blank price.
		opts = append(opts, tierOption{ID: t.ID, Label: label, Current: t.ID == current.ID, Paid: t.Paid(), Price: t.Price.Label()})
	}
	return opts
}

type dashView struct {
	// Flash is a one-time notice at the top of the page (see takeNotice).
	Flash string
	// Storage is what the account's own sites hold against the plan's
	// account cap ("4.8 MB of 10 GB"), "" when the plan has none.
	Storage string
	// PublishURL is where the dashboard sends a person to publish: the front
	// door when there is one (never "/", which sends a signed-in visitor
	// back here), else the instance root.
	PublishURL string
	// AccountURL is the identity provider's account console — password,
	// sessions, second factors, data export, account deletion — for an
	// account that signed in through the generic OIDC provider. Sitebin links
	// it and builds none of it. Empty for local accounts and for instances
	// with no such issuer.
	AccountURL string
	// StackDeletion says the account is deleted at the account console, not
	// here: the stack erases its identity there and orders this instance to
	// erase its own half through the GDPR webhook. Deleting locally instead
	// would leave a stack identity behind that still names this app.
	StackDeletion bool
	// DeletionURL is the stack's own deletion page for this app, which opens
	// the deletion itself; the console when there is none.
	DeletionURL string
	// CancelURL is the stack's cancellation page (§ 312k BGB): where a
	// customer cancels a contract without signing in. Shown whenever the
	// instance has one, so it is always there to be found.
	CancelURL string
	Email     string
	Tier      string
	// Sites are the rows the tag filter lets through; SitesTotal counts every
	// site of the account.
	Sites      []siteRow
	SitesTotal int
	// Filter is the tag filter above the list, TagOptions the add form's
	// datalist (every tag the account knows), Groups its group select, and
	// Back the current filter as a query string ("" for All), which the tag
	// forms carry so they come back to it.
	Filter     tagFilterView
	TagOptions []string
	Groups     []account.TagGroup
	Back       string
	CSRF       string
	Base       string
	SelfSelect bool
	// Checkout says a backend can sell a plan. It deliberately does not say
	// which: the page posts to one neutral route so a customer never sees the
	// processor's name, which is what lets the stack change providers.
	Checkout bool
	// Portal shows the "manage subscription" form when the active backend can
	// produce a portal link for this account.
	Portal bool
	Tiers  []tierOption
	// IsAdmin adds the one link to the instance register. Without it the
	// console is reachable only by typing the path, which is a poor secret and
	// a worse feature.
	IsAdmin bool
	Tokens  []tokenRow
	// Zones are the account's zones; ZonesMax is what the plan allows. The
	// section shows when either is non-zero, so a downgraded account still
	// sees (and can remove) the zones it holds.
	Zones    []zoneRow
	ZonesMax int
	// License is the permanent, non-dismissable licence notice, or nil when
	// there is nothing to say. It is shown HERE and nowhere else: nothing is
	// ever injected into a served site.
	License *licenseNotice
	// MCPEndpoint is where an agent connects. Shown beside the tokens because
	// that is the credential it needs, and a user should not have to read the
	// README to find the URL.
	MCPEndpoint string
	// Takeovers are the "Ready to take over" cards: transfers offered to the
	// account's verified address that are open or paused and within their
	// dates (transfer_accept.go).
	Takeovers []takeoverCard
	// Invites are the open invitations to be an admin of a site, made to the
	// account's verified address (share.go).
	Invites []inviteCard
}

func (p *provider) renderDashboard(w http.ResponseWriter, r *http.Request, acc *account.Account, flash string) {
	p.securityHeaders(w)
	token := p.csrf(acc)
	// Sync first: this render is the first moment a PayGate tier change becomes
	// visible, and it restamps every site's expiry. Reading the rows before it
	// would show the owner the pre-change dates on the one render that matters.
	p.syncTier(acc)
	rows := p.dashboardRows(acc, token)
	tags := p.applyTags(r, acc, rows)
	current := p.effectiveTierFresh(acc)
	tier := current.Label
	if tier == "" {
		tier = current.ID
	}
	if tier == "" {
		tier = acc.Tier
	}
	checkout := p.canCheckout()
	var opts []tierOption
	// A backend that can sell can also show a portal, so an existing
	// subscriber gets a way back to their subscription. With PayGate that
	// portal is the stack's hosted plan page.
	portal := p.billing != nil
	if p.cfg.SelfSelect || checkout {
		opts = p.planOptions(current)
	}
	var accountURL, deletionURL, cancelURL string
	if acc.Provider == account.OIDCProv {
		accountURL = p.cfg.AccountConsoleURL(p.baseURL() + "/account")
		if deletionURL = p.cfg.AccountDeletionURL(); deletionURL == "" {
			deletionURL = accountURL
		}
	}
	if p.cfg.PayGate != nil {
		cancelURL = p.cfg.PayGate.CancelURL
	}
	dashTmpl.Execute(w, dashView{
		Flash:       flash,
		Storage:     accountStorageText(rows, current.MaxAccountBytes),
		MCPEndpoint: p.host.BaseURL() + "/mcp",
		Email:       acc.Email, Tier: tier, Sites: tags.rows, SitesTotal: len(rows), CSRF: token, Base: p.baseURL(), PublishURL: p.host.PublishURL(),
		Filter: tags.filter, TagOptions: tags.options, Groups: tags.groups, Back: tags.back,
		SelfSelect: p.cfg.SelfSelect, Checkout: checkout, Portal: portal, Tiers: opts,
		AccountURL: accountURL, StackDeletion: p.stackDeletion(acc), DeletionURL: deletionURL, CancelURL: cancelURL,
		IsAdmin:   p.isAdmin(acc),
		Tokens:    p.tokenRows(acc, token),
		Zones:     p.zoneRows(acc, token),
		ZonesMax:  current.MaxZones,
		License:   p.licenseNotice(),
		Takeovers: p.takeoverCards(acc),
		Invites:   p.inviteCards(acc),
	})
}

// leaveToAccountDeletion sends a stack user to where their account is deleted:
// the stack's own deletion page, else the console. A handoff page, not a 303 —
// the redirect of a form POST to another origin is what form-action 'self'
// makes the browser drop.
func (p *provider) leaveToAccountDeletion(w http.ResponseWriter) {
	dest := p.cfg.AccountDeletionURL()
	if dest == "" {
		dest = p.cfg.AccountConsoleURL(p.baseURL() + "/account")
	}
	p.leaveTo(w, dest, "Delete your account", "Your account is deleted where your sign-in lives; your sites and tokens here go with it.")
}

// stackDeletion reports whether acc is deleted at the stack's account console
// rather than here. Only an account the stack issued (OIDC), and only when the
// stack can order the local erasure back — see eeconfig.Config.StackDeletion.
func (p *provider) stackDeletion(acc *account.Account) bool {
	return acc.Provider == account.OIDCProv && p.cfg.StackDeletion()
}

type msgView struct {
	Title  string
	Body   string
	Detail string
	Back   string
}

func (p *provider) renderMessage(w http.ResponseWriter, v msgView) {
	p.securityHeaders(w)
	msgTmpl.Execute(w, v)
}

func humanBytes(n int64) string { return store.HumanBytes(n) }
