package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"html/template"
	"net/http"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/internal/auth"
	"github.com/ittrail/sitebin.io/internal/store"
)

// tokenSubject binds view-session tokens to the site AND its current view
// password hash, so changing the password instantly invalidates old cookies.
func tokenSubject(site *store.Site) string {
	sum := sha256.Sum256([]byte(site.Meta.ViewPasswordHash))
	return site.ViewID + "|" + hex.EncodeToString(sum[:8])
}

// sanitizeRedirect keeps post-unlock redirects on the same origin.
func sanitizeRedirect(p string) string {
	if p == "" || !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.ContainsAny(p, "\\\r\n") {
		return "/"
	}
	return p
}

// unlock handles the password-gate form posted on a site's own origin.
func (a *API) unlock(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := r.ParseForm(); err != nil {
		writeError(w, 400, "invalid form")
		return
	}
	redirect := sanitizeRedirect(r.PostFormValue("redirect"))

	// In path mode the form carries the site id (Host is the main domain, so it
	// can't be resolved from the Host header). The cookie is then scoped to the
	// site's /v/<id>/ path so protected path-sites don't share one cookie slot.
	var site *store.Site
	var err error
	cookiePath := "/"
	mount := ""
	if sid := r.PostFormValue("site"); sid != "" {
		site, err = a.st.ByViewID(sid)
		if err == nil && !servesPathView(site) {
			err = store.ErrNotFound
		}
		if err == nil {
			cookiePath = "/v/" + site.ViewID + "/"
		}
	} else {
		// An address that redirects or is off unlocks nothing. Under a
		// custom domain with a path, the cookie is scoped to that path, so
		// two protected sites on one host each keep their own.
		site, mount, err = a.servingSiteByAddress(r)
		if err == nil && mount != "" {
			// No trailing slash: "/account" matches "/account" and
			// "/account/x" but not "/accounts", and a container under a
			// path serves its bare path as it is (no 308 to the slash).
			cookiePath = mount
		}
	}
	if err != nil {
		a.msgPage(w, 404, "Site not found", "There is no site at this address.")
		return
	}
	// Its hash on a follower may be one the writer no longer holds.
	if !a.followerServes(site.ViewID) {
		a.unavailable(w)
		return
	}
	gateSite := r.PostFormValue("site")
	if !site.Meta.ViewPasswordProtected {
		http.Redirect(w, r, redirect, http.StatusSeeOther)
		return
	}
	pw := r.PostFormValue("password")
	if pw == "" {
		// Not an attempt: the site's own budget is every visitor's.
		a.gatePage(w, 401, redirect, "Wrong password, please try again.", gateSite, mount)
		return
	}
	if !a.authLimiter.Allow(clientNet(clientIP(r))+"|view:"+site.ViewID) || !a.targetLimiter.Allow("view:"+site.ViewID) {
		a.gatePage(w, 429, redirect, "Too many attempts — please wait a moment and try again.", gateSite, mount)
		return
	}
	if !auth.VerifyPassword(site.Meta.ViewPasswordHash, pw) {
		a.gatePage(w, 401, redirect, "Wrong password, please try again.", gateSite, mount)
		return
	}
	token := a.signer.Sign(tokenSubject(site), time.Now(), viewCookieTTL)
	http.SetCookie(w, &http.Cookie{
		Name:     viewCookieName,
		Value:    token,
		Path:     cookiePath,
		MaxAge:   int(viewCookieTTL.Seconds()),
		HttpOnly: true,
		Secure:   !a.cfg.HTTPOnly,
		SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, redirect, http.StatusSeeOther)
}

// hasViewAccess reports whether the request carries a valid view-session
// cookie for the site.
//
// One host may carry several sites, each under its own path and each with a
// cookie of the same name scoped to it: any of them may be this site's.
func (a *API) hasViewAccess(r *http.Request, site *store.Site) bool {
	for _, c := range r.CookiesNamed(viewCookieName) {
		if a.signer.Verify(c.Value, tokenSubject(site), time.Now()) {
			return true
		}
	}
	return false
}

// ---- pages (self-contained: served on user-site origins where only
// /_sitebin/* reaches the backend, so no external asset dependencies) ----

var basePageTmpl = template.Must(template.New("page").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex">
<title>{{.Title}}</title>
<style>
  :root { color-scheme: dark; }
  * { box-sizing: border-box; margin: 0; }
  body {
    min-height: 100dvh; display: grid; place-items: center;
    background:
      radial-gradient(900px 620px at 18% -12%, rgba(91,140,255,.15), transparent 60%),
      radial-gradient(820px 620px at 112% 112%, rgba(245,184,77,.09), transparent 55%),
      #0a0e18;
    color: #eceff7; font: 16px/1.6 ui-sans-serif, system-ui, "Segoe UI", Roboto, sans-serif;
    padding: 24px;
  }
  @keyframes rise { from { opacity: 0; transform: translateY(14px); } to { opacity: 1; transform: none; } }
  .card {
    width: min(430px, 100%);
    background: linear-gradient(180deg, rgba(255,255,255,.055), rgba(255,255,255,.018));
    border: 1px solid rgba(255,255,255,.1); border-radius: 18px;
    padding: 38px 34px; backdrop-filter: blur(14px);
    box-shadow: 0 30px 80px rgba(0,0,0,.55);
    animation: rise .45s cubic-bezier(.2,.7,.25,1) both;
  }
  .badge {
    display: inline-flex; align-items: center; gap: 8px;
    font-size: 12.5px; letter-spacing: .12em; text-transform: uppercase;
    color: #8fa3c8; margin-bottom: 20px;
  }
  .badge svg { width: 18px; height: 18px; }
  h1 { font-size: 23px; margin-bottom: 8px; letter-spacing: -.02em; }
  p { color: #9aa5bd; font-size: 15px; }
  form { margin-top: 22px; display: grid; gap: 12px; }
  input[type=password] {
    width: 100%; padding: 12px 14px; border-radius: 10px;
    border: 1px solid rgba(255,255,255,.13); background: rgba(5,8,15,.55);
    color: #eceff7; font-size: 16px; outline: none;
    transition: border-color .15s, box-shadow .15s;
  }
  input[type=password]:focus { border-color: #5b8cff; box-shadow: 0 0 0 3px rgba(91,140,255,.22); }
  button {
    padding: 12px 14px; border: 0; border-radius: 10px; cursor: pointer;
    background: linear-gradient(135deg, #ffd47c, #f5b84d 45%, #d99a26); color: #221902;
    font-size: 15px; font-weight: 650;
    box-shadow: 0 8px 22px rgba(217,154,38,.3), inset 0 1px 0 rgba(255,255,255,.35);
    transition: transform .15s, box-shadow .2s, filter .15s;
  }
  button:hover { transform: translateY(-1px); filter: brightness(1.05); box-shadow: 0 12px 30px rgba(217,154,38,.42), inset 0 1px 0 rgba(255,255,255,.35); }
  button:active { transform: none; box-shadow: 0 8px 22px rgba(217,154,38,.3); }
  button.quiet { background: transparent; color: #eceff7; border: 1px solid rgba(255,255,255,.18); box-shadow: none; font-weight: 600; }
  button.quiet:hover { filter: none; border-color: rgba(255,255,255,.34); box-shadow: none; }
  .err { color: #ff9d9d; font-size: 14px; }
  .code { font: 700 46px/1 ui-monospace, monospace; color: #f5b84d; margin-bottom: 12px; text-shadow: 0 0 32px rgba(245,184,77,.4); }
  .back { display: inline-block; margin-top: 20px; color: #f5b84d; font-size: 14px; text-decoration: none; }
  .back:hover { text-decoration: underline; }
  .more { margin-top: 12px; }
  .abuse { margin-top: 22px; padding: 14px 16px; border: 1px dashed rgba(245,184,77,.45); border-radius: 12px; display: grid; gap: 6px; font-size: 14px; }
  .abuse .k { font: 600 11px ui-monospace, monospace; letter-spacing: .14em; text-transform: uppercase; color: #8fa3c8; }
  .abuse a { color: #f5b84d; text-decoration: none; overflow-wrap: anywhere; }
  .abuse a:hover { text-decoration: underline; }
</style>
</head>
<body>
<main class="card">
  <span class="badge">
    <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M12 3l8 4.5v9L12 21l-8-4.5v-9L12 3z"/></svg>
    Sitebin
  </span>
  {{if .Code}}<div class="code">{{.Code}}</div>{{end}}
  <h1>{{.Title}}</h1>
  <p>{{.Message}}</p>
  {{range .More}}<p class="more">{{.}}</p>{{end}}
  {{with .Abuse}}<div class="abuse"><span class="k">Report abuse</span>{{if .ReportURL}}<a href="{{.ReportURL}}">{{.ReportLabel}}</a>{{end}}{{if .Email}}<a href="mailto:{{.Email}}">{{.Email}}</a>{{end}}</div>{{end}}
  {{if .ShowForm}}
  <form method="post" action="{{.Mount}}/_sitebin/unlock">
    <input type="hidden" name="redirect" value="{{.Redirect}}">
    {{if .Site}}<input type="hidden" name="site" value="{{.Site}}">{{end}}
    <input type="password" name="password" placeholder="Password" autofocus autocomplete="current-password" aria-label="View password">
    {{if .Error}}<div class="err">{{.Error}}</div>{{end}}
    <button type="submit">Unlock site</button>
  </form>
  {{end}}
  {{if .Continue}}
  <form method="post" action="{{.Mount}}/_sitebin/continue">
    <input type="hidden" name="redirect" value="{{.Redirect}}">
    {{if .Site}}<input type="hidden" name="site" value="{{.Site}}">{{end}}
    <button type="submit" class="quiet">Continue to the page</button>
  </form>
  {{end}}
  {{if .Action}}
  <form method="post" action="{{.Action}}">
    <input type="hidden" name="t" value="{{.Token}}">
    <button type="submit">{{.Button}}</button>
  </form>
  {{end}}
  {{if .Choices}}
  <form method="post" action="{{.ChoiceAction}}">
    {{range .Choices}}<button type="submit" name="action" value="{{.Value}}"{{if .Quiet}} class="quiet"{{end}}>{{.Label}}</button>
    {{end}}
  </form>
  {{end}}
  {{if .Back}}<a class="back" href="{{.Back}}">&larr; Back</a>{{end}}
  {{if .Home}}<a class="back" href="{{.Home}}">{{.HomeLabel}} &rarr;</a>{{end}}
</main>
{{if .Script}}<script src="{{.Script}}" data-state="{{.ScriptState}}"></script>{{end}}
</body>
</html>
`))

type pageData struct {
	Title    string
	Message  string
	Code     string
	ShowForm bool
	Redirect string
	Error    string
	Site     string // view id (path mode only; empty on subdomains)
	// Continue shows the warning page's button, with Redirect and Site.
	Continue bool
	// Mount is the path of a custom domain with a path the page is shown
	// under: Sitebin's own routes are below it there.
	Mount string
	// Back links to the page a visitor came from (forms' result pages).
	Back string
	// Action, Token and Button render a one-button form that POSTs t=Token to
	// Action: the recipient's confirm and stop pages.
	Action string
	Token  string
	Button string
	// Choices render one form that POSTs action=<Value> to ChoiceAction, a
	// button each: the analytics opt-out page.
	ChoiceAction string
	Choices      []pageChoice
	// Script is a same-origin script the page loads, with ScriptState as its
	// data-state. Never inline: a site's origin may refuse inline scripts.
	Script      string
	ScriptState string
	// More are further paragraphs, Abuse where to report abuse, Home a link
	// onward to the operator's site: the view domain's info page, and the
	// "site suspended" page.
	More      []string
	Abuse     *abuseLinks
	Home      string
	HomeLabel string
}

// pageChoice is one button of a page's Choices; Quiet is the plainer style,
// for the choice that would change nothing.
type pageChoice struct {
	Value, Label string
	Quiet        bool
}

func (a *API) renderPage(w http.ResponseWriter, status int, d pageData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if w.Header().Get("Referrer-Policy") == "" {
		w.Header().Set("Referrer-Policy", "no-referrer")
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	basePageTmpl.Execute(w, d)
}

// gatePage renders the password prompt (also used as the 401 body relayed by
// Caddy's forward_auth). site is the view id for path-mode gates ("" on
// subdomains, where the site resolves from the Host).
func (a *API) gatePage(w http.ResponseWriter, status int, redirect, errMsg, site, mount string) {
	a.renderPage(w, status, pageData{
		Title:    "This site is protected",
		Message:  "Enter the view password to continue.",
		ShowForm: true,
		Redirect: redirect,
		Error:    errMsg,
		Site:     site,
		Mount:    mount,
	})
}

func (a *API) msgPage(w http.ResponseWriter, status int, title, msg string) {
	code := ""
	switch status {
	case 404:
		code = "404"
	case 410:
		code = "410"
	}
	a.renderPage(w, status, pageData{Title: title, Message: msg, Code: code})
}
