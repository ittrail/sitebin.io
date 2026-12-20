package httpapi

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

// passwordHTML asks for a password and is neither a kit nor a login page.
const passwordHTML = `<h1>Members</h1><input type="password">`

var navigation = map[string]string{"Accept": "text/html,*/*;q=0.8", "Sec-Fetch-Dest": "document", "Sec-Fetch-Mode": "navigate"}

// askingSite is a site on an untrusted tier whose page asks for a password.
// (Without accounts every site is trusted, so the marker is taken away.)
func askingSite(t *testing.T, e *env, fields map[string]string) createResp {
	t.Helper()
	c := e.createSite(t, fields, map[string]string{"app.css": "a{}"})
	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	untrustedPage(t, e, site)
	return c
}

func untrustedPage(t *testing.T, e *env, site *store.Site) {
	t.Helper()
	if err := e.st.SetTrusted(site, false); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SaveFile(site, "index.html", strings.NewReader(passwordHTML)); err != nil {
		t.Fatal(err)
	}
}

// openPage is authz's answer to a browser opening uri on host.
func openPage(t *testing.T, e *env, host, uri, cookie string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := authzReq(host, uri, cookie)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	return e.internal(t, req)
}

// goOn posts the warning page's form.
func goOn(t *testing.T, e *env, host string, form url.Values, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", "/_sitebin/continue", strings.NewReader(form.Encode()))
	req.Host = host
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	return e.public(t, req)
}

var ownPage = map[string]string{"Sec-Fetch-Site": "same-origin"}

func TestWarningPageComesFirst(t *testing.T) {
	e := newEnv(t, map[string]string{"SITEBIN_HTTP_ONLY": "false", "SITEBIN_DNS_PROVIDER": "hetzner", "SITEBIN_DNS_TOKEN": "x", "SITEBIN_ACME_EMAIL": "ops@sitebin.example"})
	c := askingSite(t, e, nil)
	host := c.ID + ".sitebin.example"

	w := openPage(t, e, host, "/login?next=%2Fa&x=1", "", navigation)
	body := w.Body.String()
	if w.Code != 403 || !strings.Contains(body, "asks for a password") || !strings.Contains(body, `action="/_sitebin/continue"`) {
		t.Fatalf("want the warning page, got %d %s", w.Code, body)
	}
	if !strings.Contains(body, `value="/login?next=%2Fa&amp;x=1"`) {
		t.Errorf("the page does not remember where the visitor was going: %s", body)
	}
	for k, want := range map[string]string{"X-Frame-Options": "DENY", "Cache-Control": "no-store",
		"Content-Security-Policy": "frame-ancestors 'none'", "Referrer-Policy": "same-origin"} {
		if got := w.Header().Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}

	g := goOn(t, e, host, url.Values{"redirect": {"/login?next=%2Fa&x=1"}}, ownPage)
	if g.Code != 303 || g.Header().Get("Location") != "/login?next=%2Fa&x=1" {
		t.Fatalf("continue: %d to %q", g.Code, g.Header().Get("Location"))
	}
	set := g.Header().Get("Set-Cookie")
	for _, want := range []string{"__Host-", "Secure", "HttpOnly", "Path=/", "SameSite=Lax"} {
		if !strings.Contains(set, want) {
			t.Errorf("cookie %q lacks %s", set, want)
		}
	}
	cookie, _, _ := strings.Cut(set, ";")
	if w := openPage(t, e, host, "/login", cookie, navigation); w.Code != 200 {
		t.Errorf("after continuing: %d", w.Code)
	}
}

func TestWarningIsForOpeningPages(t *testing.T) {
	e := newEnv(t, nil)
	c := askingSite(t, e, nil)
	host := c.ID + ".sitebin.example"
	for _, tc := range []struct {
		name string
		hdr  map[string]string
		want int
	}{
		{"an image on the page", map[string]string{"Sec-Fetch-Dest": "image", "Accept": "image/*"}, 200},
		{"a script's request", map[string]string{"Sec-Fetch-Dest": "empty", "Accept": "text/html"}, 200},
		{"a tool", map[string]string{"Accept": "*/*"}, 200},
		{"a browser without Sec-Fetch", map[string]string{"Accept": "text/html,application/xhtml+xml"}, 403},
		{"a frame", map[string]string{"Sec-Fetch-Dest": "iframe"}, 403},
		{"a prerender", map[string]string{"Sec-Fetch-Dest": "document", "Accept": "text/html", "Sec-Purpose": "prefetch;prerender"}, 403},
	} {
		if w := openPage(t, e, host, "/", "", tc.hdr); w.Code != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, w.Code, tc.want)
		}
	}
}

func TestNoWarningWhereNoneIsDue(t *testing.T) {
	e := newEnv(t, nil)
	plain := e.createSite(t, nil, map[string]string{"index.html": "<p>hello</p>"})
	if w := openPage(t, e, plain.ID+".sitebin.example", "/", "", navigation); w.Code != 200 {
		t.Errorf("a page without a password field: %d", w.Code)
	}
	// The site's owner moved to a trusted tier after the upload.
	c := askingSite(t, e, nil)
	site, _ := e.st.ByViewID(c.ID)
	if site.Meta.VisitorWarning == nil {
		t.Fatal("not warned in the first place")
	}
	if err := e.st.SetTrusted(site, true); err != nil {
		t.Fatal(err)
	}
	if w := openPage(t, e, c.ID+".sitebin.example", "/", "", navigation); w.Code != 200 {
		t.Errorf("a trusted site: %d", w.Code)
	}
}

// A page elsewhere that posts the form for its visitor must not skip the
// warning: the visitor sees it instead, and no cookie is set.
func TestContinueOnlyFromTheWarningPage(t *testing.T) {
	e := newEnv(t, nil)
	c := askingSite(t, e, nil)
	host := c.ID + ".sitebin.example"
	form := url.Values{"redirect": {"/login"}}
	for name, tc := range map[string]struct {
		hdr  map[string]string
		want int
	}{
		"another site":             {map[string]string{"Sec-Fetch-Site": "cross-site"}, 403},
		"another site on the host": {map[string]string{"Sec-Fetch-Site": "same-site"}, 403},
		"old browser, elsewhere":   {map[string]string{"Origin": "https://evil.example"}, 403},
		"old browser, own page":    {map[string]string{"Origin": "http://" + host}, 303},
	} {
		w := goOn(t, e, host, form, tc.hdr)
		if w.Code != tc.want || (w.Header().Get("Set-Cookie") != "") != (tc.want == 303) {
			t.Errorf("%s: %d, cookie %q", name, w.Code, w.Header().Get("Set-Cookie"))
		}
		if tc.want == 403 && !strings.Contains(w.Body.String(), `value="/login"`) {
			t.Errorf("%s: the warning page is not shown", name)
		}
	}
	if w := goOn(t, e, host, url.Values{"redirect": {"https://evil.example/"}}, ownPage); w.Header().Get("Location") != "/" {
		t.Errorf("open redirect to %q", w.Header().Get("Location"))
	}
	if w := goOn(t, e, strings.Repeat("a", 26)+".sitebin.example", form, ownPage); w.Code != 404 {
		t.Errorf("no such site: %d", w.Code)
	}
}

// The answer is for one site: another site's cookie, or its value under this
// site's name, opens nothing.
func TestContinueCookieIsForOneSite(t *testing.T) {
	e := newEnv(t, nil)
	a := askingSite(t, e, nil)
	b := askingSite(t, e, nil)
	set := goOn(t, e, a.ID+".sitebin.example", url.Values{}, ownPage).Header().Get("Set-Cookie")
	cookie, _, _ := strings.Cut(set, ";")
	if w := openPage(t, e, b.ID+".sitebin.example", "/", cookie, navigation); w.Code != 403 {
		t.Errorf("another site's cookie: %d", w.Code)
	}
	if w := openPage(t, e, b.ID+".sitebin.example", "/", strings.ReplaceAll(cookie, a.ID, b.ID), navigation); w.Code != 403 {
		t.Errorf("another site's answer under this site's name: %d", w.Code)
	}
}

func TestWarningComesAfterTheViewPassword(t *testing.T) {
	e := newEnv(t, nil)
	c := askingSite(t, e, map[string]string{"view_password": "sesame"})
	host := c.ID + ".sitebin.example"
	if w := openPage(t, e, host, "/", "", navigation); w.Code != 401 {
		t.Fatalf("the gate comes first: %d", w.Code)
	}
	req := httptest.NewRequest("POST", "/_sitebin/unlock", strings.NewReader("password=sesame"))
	req.Host = host
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	cookie, _, _ := strings.Cut(e.public(t, req).Header().Get("Set-Cookie"), ";")
	if w := openPage(t, e, host, "/", cookie, navigation); w.Code != 403 {
		t.Errorf("then the warning: %d", w.Code)
	}
}

func TestWarningOnAPathView(t *testing.T) {
	e := newEnv(t, map[string]string{"SITEBIN_VIEW_ACCESS": "path"})
	c := askingSite(t, e, nil)
	hdr := map[string]string{"X-Sitebin-View": c.ID}
	for k, v := range navigation {
		hdr[k] = v
	}
	uri := "/v/" + c.ID + "/"
	w := openPage(t, e, "sitebin.example", uri, "", hdr)
	if w.Code != 403 || !strings.Contains(w.Body.String(), `name="site" value="`+c.ID+`"`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	g := goOn(t, e, "sitebin.example", url.Values{"redirect": {uri}, "site": {c.ID}}, ownPage)
	cookie, _, _ := strings.Cut(g.Header().Get("Set-Cookie"), ";")
	if g.Code != 303 || g.Header().Get("Location") != uri {
		t.Fatalf("continue: %d %q", g.Code, g.Header().Get("Location"))
	}
	if w := openPage(t, e, "sitebin.example", uri, cookie, hdr); w.Code != 200 {
		t.Errorf("after continuing: %d", w.Code)
	}
}

func TestWarningUnderAMount(t *testing.T) {
	ext.Register(&fakeProvider{domainsOK: true})
	t.Cleanup(ext.Reset)
	e := newEnv(t, nil)
	untrustedPage(t, e, e.ownedSite(t, "u1", nil, "m.at/demos"))
	w := openPage(t, e, "m.at", "/demos/", "", navigation)
	if w.Code != 403 || !strings.Contains(w.Body.String(), `action="/demos/_sitebin/continue"`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	g := goOn(t, e, "m.at", url.Values{"redirect": {"/demos/"}}, map[string]string{mountHeader: "/demos", "Sec-Fetch-Site": "same-origin"})
	cookie, _, _ := strings.Cut(g.Header().Get("Set-Cookie"), ";")
	if w := openPage(t, e, "m.at", "/demos/", cookie, navigation); g.Code != 303 || w.Code != 200 {
		t.Errorf("continue %d, after it %d", g.Code, w.Code)
	}
}

// Without TLS a __Host- cookie would be refused, and with it the page.
func TestContinueWithoutTLS(t *testing.T) {
	e := newEnv(t, nil) // SITEBIN_HTTP_ONLY
	c := askingSite(t, e, nil)
	host := c.ID + ".sitebin.example"
	set := goOn(t, e, host, url.Values{}, ownPage).Header().Get("Set-Cookie")
	if set == "" || strings.Contains(set, "__Host-") || strings.Contains(set, "Secure") {
		t.Fatalf("cookie %q", set)
	}
	cookie, _, _ := strings.Cut(set, ";")
	if w := openPage(t, e, host, "/", cookie, navigation); w.Code != http.StatusOK {
		t.Errorf("after continuing: %d", w.Code)
	}
}

// The operator hears of it in the digest: it is no finding to act on now,
// and anyone can cause one.
func TestWarnedSitesGoToTheDigest(t *testing.T) {
	e, _, rs := abuseEnv(t, false)
	id, _, _ := cleanSite(t, e, nil)
	site, _ := e.st.ByViewID(id)
	if err := e.st.SaveFile(site, "in.html", strings.NewReader(passwordHTML)); err != nil {
		t.Fatal(err)
	}
	e.api.alerts.wg.Wait()
	if n := rs.count(); n != 0 {
		t.Errorf("%d immediate mail(s)", n)
	}
	if q := e.api.alerts.queue; len(q) != 1 || !strings.Contains(q[0].line, store.DecisionWarned) {
		t.Errorf("digest %+v", q)
	}
}
