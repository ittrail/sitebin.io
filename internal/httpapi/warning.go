package httpapi

import (
	"net/http"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/internal/store"
)

// The warning page: what a visitor of an untrusted site reads before a page
// that asks for a password (store.Meta.VisitorWarning). A phishing page works
// because its visitor believes the address; this page tells them what it is
// before they see the copy of a login they know.

// continueTTL is how long a visitor who chose to go on is not asked again.
const continueTTL = 12 * time.Hour

const (
	msgWarningTitle = "This page asks for a password"
	msgWarningBody  = "It was published through a hosting service anyone can use, and nobody has checked who made it. It may show the name or the logo of a company it has nothing to do with."
)

var msgWarningMore = []string{
	"Do not enter a password, a PIN or card details that you use anywhere else. No bank, employer or online service signs you in here. If an email or a message sent you to this page, close it.",
	"If you know who made the page and expected it, you can go on.",
}

// warnsFirst reports whether the request opens a page of a site whose
// visitors are warned, by a visitor who has not yet chosen to go on. The
// site's trust is asked now and not when the warning was set: its owner may
// have moved to a trusted tier since.
func (a *API) warnsFirst(r *http.Request, site *store.Site) bool {
	return site.Meta.VisitorWarning != nil && site.Meta.Mode != store.ModeContainer &&
		opensPage(r) && !a.st.Trusted(site) && !a.hasContinued(r, site)
}

// opensPage reports whether the answer would be shown as a document: the
// browser says so, or — from one that sends no Sec-Fetch-Dest (Safari before
// 16.4) — asks for HTML. An image, a script's request and a tool get what
// they ask for; a prerendered page is a page.
func opensPage(r *http.Request) bool {
	switch strings.ToLower(r.Header.Get("Sec-Fetch-Dest")) {
	case "":
		return strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html")
	case "document", "iframe", "frame", "fencedframe", "embed", "object":
		return true
	}
	return false
}

// warningPage answers with the warning. site is the view id for a path view
// ("" elsewhere), as on the password gate.
func (a *API) warningPage(w http.ResponseWriter, redirect, site, mount string) {
	noFraming(w)
	// With no-referrer, a browser that sends no Sec-Fetch-Site would post the
	// form with "Origin: null" and never get past fromAnotherSite.
	w.Header().Set("Referrer-Policy", "same-origin")
	a.renderPage(w, http.StatusForbidden, pageData{
		Title:    msgWarningTitle,
		Message:  msgWarningBody,
		More:     msgWarningMore,
		Abuse:    a.abuse(),
		Continue: true,
		Redirect: redirect,
		Site:     site,
		Mount:    mount,
	})
}

// continueCookie names the cookie of a visitor who went on. The site's id is
// in the name, so sites that share a host keep their own. __Host- is what
// makes it the visitor's answer: every site is a subdomain of one domain, and
// without the prefix one site could set the cookie for all of them — with a
// value its maker got by visiting the other site.
func (a *API) continueCookie(site *store.Site) string {
	name := "sitebin-ok-" + site.ViewID
	if !a.cfg.HTTPOnly {
		name = "__Host-" + name
	}
	return name
}

func continueSubject(site *store.Site) string { return "continue|" + site.ViewID }

func (a *API) hasContinued(r *http.Request, site *store.Site) bool {
	c, err := r.Cookie(a.continueCookie(site))
	return err == nil && a.signer.Verify(c.Value, continueSubject(site), time.Now())
}

// continueToPage handles the warning page's form: it remembers the visitor's
// choice in a signed cookie and sends them where they were going. A post that
// does not come from the warning page itself — another page posting it for
// its visitor — gets the warning page instead. On a follower that does not have
// or does not serve the site, the page came from the writer, and so does this
// answer.
func (a *API) continueToPage(w http.ResponseWriter, r *http.Request) {
	if a.refuseUnserved(w, r, true) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := r.ParseForm(); err != nil {
		writeError(w, 400, "invalid form")
		return
	}
	redirect := sanitizeRedirect(r.PostFormValue("redirect"))
	var site *store.Site
	var err error
	mount, sid := "", r.PostFormValue("site")
	if sid != "" {
		// A path view: Host is the main domain, so the form names the site.
		if site, err = a.st.ByViewID(sid); err == nil && !servesPathView(site) {
			err = store.ErrNotFound
		}
	} else {
		site, mount, err = a.servingSiteByAddress(r)
	}
	if err != nil {
		a.msgPage(w, 404, "Site not found", "There is no site at this address.")
		return
	}
	if a.fromAnotherSite(r) {
		a.warningPage(w, redirect, sid, mount)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     a.continueCookie(site),
		Value:    a.signer.Sign(continueSubject(site), time.Now(), continueTTL),
		Path:     "/", // __Host- wants it; the name tells the sites of a host apart
		MaxAge:   int(continueTTL.Seconds()),
		HttpOnly: true,
		Secure:   !a.cfg.HTTPOnly,
		SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, redirect, http.StatusSeeOther)
}
