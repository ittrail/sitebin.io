package httpapi

import (
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

// A running test, as authz, the beacon, the forms and the operator's mail
// see it.

const (
	abTestID = "k3x9ab"
	// The two visitors: their places in the test k3x9ab are 0 and 46, so at
	// a share of 20 percent the first gets version b, the second version a.
	visitorB = "203.0.113.7"
	visitorA = "203.0.113.8"

	stampA = abTestID + ":a"
	stampB = abTestID + ":b"

	testRevalidate = "private, max-age=0, must-revalidate"
)

// abFiles are a small site's files; name tells the two versions apart.
func abFiles(name string) map[string]string {
	return map[string]string{"index.html": name, "about.html": name, "style.css": name, "logo.png": name, "docs/index.html": name}
}

// abSites are two sites of one owner that could run a test: both plain
// websites, the first attached at example.com and example.org/shop and
// collecting statistics. No provider with accounts, unless a test adds one.
func abSites(t *testing.T) (e *env, a, b *store.Site) {
	t.Helper()
	e = mountEnv(t)
	a = e.ownedSite(t, "", abFiles("a"), "example.com", "example.org/shop")
	b = e.ownedSite(t, "", abFiles("b"))
	collecting(t, e, a, store.Analytics{})
	return e, a, b
}

// startAB runs the test k3x9ab on a, with b for 20 percent of the visitors.
func startAB(t *testing.T, e *env, a, b *store.Site) {
	t.Helper()
	if err := e.st.StartTest(a, b, store.Test{
		ID:       abTestID,
		Goal:     store.AnalyticsGoal{Name: "Enquiry sent", Type: "event", Value: "sitebin:form"},
		Versions: []store.TestVersion{{Key: "b", Site: b.ViewID, Share: 20}},
	}, nil); err != nil {
		t.Fatal(err)
	}
}

// runningAB is abSites with the test running.
func runningAB(t *testing.T) (e *env, a, b *store.Site) {
	t.Helper()
	e, a, b = abSites(t)
	startAB(t, e, a, b)
	return e, a, b
}

// editMeta changes a site's meta, whatever the setters would say to it.
func editMeta(t *testing.T, e *env, site *store.Site, fn func(*store.Meta)) {
	t.Helper()
	if err := e.st.UpdateObserved(site, func(m *store.Meta) error { fn(m); return nil }); err != nil {
		t.Fatal(err)
	}
}

func saveFiles(t *testing.T, e *env, site *store.Site, files map[string]string) {
	t.Helper()
	for name, body := range files {
		if err := e.st.SaveFile(site, name, strings.NewReader(body)); err != nil {
			t.Fatal(err)
		}
	}
}

// removeFiles takes files or folders out of a site behind the store's back;
// "." is the whole folder.
func removeFiles(t *testing.T, site *store.Site, names ...string) {
	t.Helper()
	for _, name := range names {
		if err := os.RemoveAll(filepath.Join(site.FilesDir(), name)); err != nil {
			t.Fatal(err)
		}
	}
}

// singlePage turns a site into a single-page app.
func singlePage(t *testing.T, e *env, site *store.Site) {
	t.Helper()
	editMeta(t, e, site, func(m *store.Meta) { m.SPAFallback = true })
	if err := e.st.WriteSPAMarker(site); err != nil {
		t.Fatal(err)
	}
}

// visitAs is authz's answer to the visitor at ip.
func visitAs(t *testing.T, e *env, ip, host, uri string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := authzReq(host, uri, "")
	req.Header.Set("X-Forwarded-For", ip)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	return e.internal(t, req)
}

// folderOf is the site whose folder authz names for the visitor at ip.
func folderOf(t *testing.T, e *env, ip, host, uri string) string {
	t.Helper()
	w := visitAs(t, e, ip, host, uri, nil)
	if w.Code != 200 {
		t.Fatalf("authz %s%s = %d %s", host, uri, w.Code, w.Body)
	}
	return hdr(w, siteHeader)
}

func answersAlike(a, b *httptest.ResponseRecorder) bool {
	return a.Code == b.Code && a.Body.String() == b.Body.String() && maps.EqualFunc(a.Header(), b.Header(), slices.Equal)
}

// testAddresses are where the test applies: the generated address, a custom
// domain and one with a path, each with the prefix of its paths.
func testAddresses(a *store.Site) map[string]string {
	return map[string]string{viewHost(a): "", "example.com": "", "example.org": "/shop"}
}

func TestARunningTestServesTwoSitesOnOneAddress(t *testing.T) {
	e, a, b := runningAB(t)
	for host, prefix := range testAddresses(a) {
		for _, uri := range []string{"/", "/about.html", "/style.css", "/logo.png", "/docs/", "/?utm_source=x"} {
			if got := folderOf(t, e, visitorB, host, prefix+uri); got != b.ViewID {
				t.Errorf("%s%s%s: the visitor of version b gets %q, want %q", host, prefix, uri, got, b.ViewID)
			}
			if got := folderOf(t, e, visitorA, host, prefix+uri); got != a.ViewID {
				t.Errorf("%s%s%s: the visitor of version a gets %q, want %q", host, prefix, uri, got, a.ViewID)
			}
		}
		if w := visitAs(t, e, visitorB, host, prefix+"/style.css", nil); hdr(w, stripHeader) != prefix {
			t.Errorf("%s: the prefix to strip is %q, want %q", host, hdr(w, stripHeader), prefix)
		}
	}
	// The other site keeps serving itself, to everybody.
	for _, ip := range []string{visitorA, visitorB} {
		if got := folderOf(t, e, ip, viewHost(b), "/"); got != b.ViewID {
			t.Errorf("the other site's own address serves %q to %s", got, ip)
		}
	}
}

// Every request of a visitor gets one version, whatever sends it: a page's
// images and a media player name other agents than the browser does.
func TestAVisitorKeepsTheVersion(t *testing.T) {
	e, a, b := runningAB(t)
	for ip, want := range map[string]string{visitorB: b.ViewID, visitorA: a.ViewID, "2001:db8:1:2:aaaa::1": b.ViewID, "2001:db8:1:2:bbbb::9": b.ViewID} {
		for _, ua := range []string{"", navUA, "curl/8", "Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)"} {
			for _, uri := range []string{"/", "/style.css", "/logo.png"} {
				if got := hdr(visitAs(t, e, ip, viewHost(a), uri, map[string]string{"User-Agent": ua}), siteHeader); got != want {
					t.Errorf("%s with %q at %s gets %q, want %q", ip, ua, uri, got, want)
				}
			}
		}
	}
}

// Nothing a client sends chooses the version: it gets the answer it would
// have had without.
func TestAClientCannotChooseTheVersion(t *testing.T) {
	e, a, b := runningAB(t)
	for _, ip := range []string{visitorA, visitorB} {
		plain := visitAs(t, e, ip, viewHost(a), "/about.html", nil)
		for what, h := range map[string]map[string]string{
			"the headers that name version a": forgedFolder(a.ViewID),
			"the headers that name version b": forgedFolder(b.ViewID),
			"cookies":                         {"Cookie": "version=b; sitebin_test=" + stampB + "; " + analyticsOptOutCookie + "=0; vr=" + stampA},
			"a stamp in a header":             {"X-Sitebin-Variant": "b", "X-Sitebin-Test": stampB, "Vary": "*"},
			"another address before its own":  {"X-Forwarded-For": visitorA + ", " + visitorB + ", " + ip},
		} {
			if w := visitAs(t, e, ip, viewHost(a), "/about.html", h); !answersAlike(w, plain) {
				t.Errorf("%s, %s: %d %v, without %d %v", ip, what, w.Code, w.Header(), plain.Code, plain.Header())
			}
		}
		for _, q := range []string{"?version=b", "?version=a", "?vr=" + stampB, "?site=" + b.ViewID, "?_site=" + b.ViewID} {
			if w := visitAs(t, e, ip, viewHost(a), "/about.html"+q, nil); !answersAlike(w, plain) {
				t.Errorf("%s, query %s: %v, without %v", ip, q, w.Header(), plain.Header())
			}
		}
	}
}

// Who opted out of the statistics is in no version: the site itself, no
// stamp. Shared caches must still keep off, as for everybody on that address.
func TestAVisitorWhoOptedOutGetsTheSiteItself(t *testing.T) {
	since := time.Now()
	e, a, _ := runningAB(t)
	req := navReq(viewHost(a), "/about.html")
	req.Header.Set("Cookie", analyticsOptOutCookie+"=1")
	w := e.internal(t, req)
	if hdr(w, siteHeader) != a.ViewID {
		t.Errorf("served %q, want the site itself", hdr(w, siteHeader))
	}
	if hdr(w, cacheHeader) != testRevalidate {
		t.Errorf("Cache-Control %q: a shared cache may hand this page to a visitor of the other version", hdr(w, cacheHeader))
	}
	if recs := analyticsRecords(t, e, a, since); len(recs) != 0 {
		t.Errorf("records %+v", recs)
	}
}

// The site's own gate comes first. What it answers itself is byte for byte
// what it answers without a test, for a visitor of either version.
func TestTheGateComesBeforeTheTest(t *testing.T) {
	past := time.Now().Add(-time.Hour)
	for name, c := range map[string]struct {
		code int
		uri  string
		set  func(t *testing.T, e *env, a *store.Site)
	}{
		"locked": {410, "/", func(t *testing.T, e *env, a *store.Site) {
			editMeta(t, e, a, func(m *store.Meta) { m.Locked = &store.SiteLock{At: past, By: store.LockByAdmin} })
		}},
		"expired": {410, "/", func(t *testing.T, e *env, a *store.Site) {
			editMeta(t, e, a, func(m *store.Meta) { m.ExpiresAt = &past })
		}},
		"protected": {401, "/", func(t *testing.T, e *env, a *store.Site) {
			editMeta(t, e, a, func(m *store.Meta) { m.ViewPasswordProtected, m.ViewPasswordHash = true, "x" })
		}},
		"an address that is off": {404, "/", func(t *testing.T, e *env, a *store.Site) {
			if err := e.st.SetViewAddress(a, store.ViewOff, "", 0); err != nil {
				t.Fatal(err)
			}
		}},
		"an address that redirects": {301, "/about.html?x=1", func(t *testing.T, e *env, a *store.Site) {
			if err := e.st.SetViewAddress(a, store.ViewRedirect, "example.com", 301); err != nil {
				t.Fatal(err)
			}
		}},
		"a warning first": {403, "/", func(t *testing.T, e *env, a *store.Site) {
			if err := e.st.SetTrusted(a, false); err != nil {
				t.Fatal(err)
			}
			editMeta(t, e, a, func(m *store.Meta) { m.VisitorWarning = &past })
		}},
		"the compose file":              {404, "/" + store.ComposeFile, func(*testing.T, *env, *store.Site) {}},
		"the compose file, as a viewer": {404, "/_raw/" + store.ComposeFile, func(*testing.T, *env, *store.Site) {}},
	} {
		t.Run(name, func(t *testing.T) {
			e, a, b := abSites(t)
			saveFiles(t, e, a, map[string]string{store.ComposeFile: "secret"})
			saveFiles(t, e, b, map[string]string{store.ComposeFile: "secret"})
			c.set(t, e, a)
			before := visitAs(t, e, visitorB, viewHost(a), c.uri, navigation)
			if before.Code != c.code {
				t.Fatalf("without a test: %d, want %d", before.Code, c.code)
			}
			editMeta(t, e, a, func(m *store.Meta) {
				m.Test = &store.Test{ID: abTestID, StartedAt: past, Versions: []store.TestVersion{{Key: "b", Site: b.ViewID, Share: 20}}}
			})
			for _, ip := range []string{visitorA, visitorB} {
				if w := visitAs(t, e, ip, viewHost(a), c.uri, navigation); !answersAlike(w, before) {
					t.Errorf("%s: %d %v %s\nwithout a test %d %v %s", ip, w.Code, w.Header(), w.Body, before.Code, before.Header(), before.Body)
				}
			}
		})
	}
}

// ---- in effect or not ----

// Whether a test is in effect is asked anew on every request: each reason not
// to serve the other site serves the site itself to everybody, as if there
// were no test, and it resumes by itself.
func TestATestPauses(t *testing.T) {
	past, no := time.Now().Add(-time.Hour), false
	on := func(site func(a, b *store.Site) *store.Site, fn func(*store.Meta)) func(*testing.T, *env, *store.Site, *store.Site) {
		return func(t *testing.T, e *env, a, b *store.Site) { editMeta(t, e, site(a, b), fn) }
	}
	theSite := func(a, _ *store.Site) *store.Site { return a }
	theOther := func(_, b *store.Site) *store.Site { return b }
	lock := func(m *store.Meta) { m.Locked = &store.SiteLock{At: past, By: store.LockByAdmin} }
	expire := func(m *store.Meta) { m.ExpiresAt = &past }
	closed := func(m *store.Meta) { m.Closed = &past }
	protect := func(m *store.Meta) { m.ViewPasswordProtected, m.ViewPasswordHash = true, "x" }
	viewer := func(m *store.Meta) { m.Mode = store.ModeViewer }
	container := func(m *store.Meta) { m.Mode = store.ModeContainer }
	for name, c := range map[string]struct {
		why abPause
		set func(t *testing.T, e *env, a, b *store.Site)
	}{
		"nothing is wrong":                   {"", func(*testing.T, *env, *store.Site, *store.Site) {}},
		"the plan has no tests":              {abPlan, on(theSite, func(m *store.Meta) { m.QuotaABTests = &no })},
		"analytics is off":                   {abAnalytics, on(theSite, func(m *store.Meta) { m.Analytics.Enabled = false })},
		"analytics has no settings":          {abAnalytics, on(theSite, func(m *store.Meta) { m.Analytics = nil })},
		"the plan has no analytics":          {abAnalytics, on(theSite, func(m *store.Meta) { m.QuotaAnalytics = &no })},
		"the site is a File viewer":          {abType, on(theSite, viewer)},
		"the site is an app":                 {abType, on(theSite, container)},
		"the site is protected":              {abPassword, on(theSite, protect)},
		"the site is locked":                 {abLocked, on(theSite, lock)},
		"the site has expired":               {abExpired, on(theSite, expire)},
		"the site is closed to visitors":     {abClosed, on(theSite, closed)},
		"the site has another owner":         {abOwner, on(theSite, func(m *store.Meta) { m.OwnerAccountID = "acct-2" })},
		"the other site has another owner":   {abOwner, on(theOther, func(m *store.Meta) { m.OwnerAccountID = "acct-2" })},
		"the other site is a File viewer":    {abType, on(theOther, viewer)},
		"the other site is an app":           {abType, on(theOther, container)},
		"the other site is protected":        {abPassword, on(theOther, protect)},
		"the other site is locked":           {abLocked, on(theOther, lock)},
		"the other site has expired":         {abExpired, on(theOther, expire)},
		"the other site is closed":           {abClosed, on(theOther, closed)},
		"the other site lost its hint":       {"", on(theOther, func(m *store.Meta) { m.TestOf = "" })},
		"the other site's plan has no tests": {"", on(theOther, func(m *store.Meta) { m.QuotaABTests = &no })},
		"the other site warns its visitors": {abWarning, func(t *testing.T, e *env, _, b *store.Site) {
			if err := e.st.SetTrusted(b, false); err != nil {
				t.Fatal(err)
			}
			editMeta(t, e, b, func(m *store.Meta) { m.VisitorWarning = &past })
		}},
		// Its owner has moved to a trusted tier since: nobody is warned.
		"the other site carries a warning nobody sees": {"", func(t *testing.T, e *env, _, b *store.Site) {
			if err := e.st.SetTrusted(b, true); err != nil {
				t.Fatal(err)
			}
			editMeta(t, e, b, func(m *store.Meta) { m.VisitorWarning = &past })
		}},
		"without accounts nobody needs trust": {"", func(t *testing.T, e *env, a, b *store.Site) {
			for _, s := range []*store.Site{a, b} {
				if err := e.st.SetTrusted(s, false); err != nil {
					t.Fatal(err)
				}
			}
		}},
		"the other site is deleted": {abMissing, func(t *testing.T, e *env, _, b *store.Site) {
			if err := e.st.Delete(b); err != nil {
				t.Fatal(err)
			}
		}},
		"the other site is deleted, not whole": {abMissing, func(t *testing.T, e *env, _, b *store.Site) { unfinished(t, e, b.ViewID) }},
		"the other site cannot be read":        {abUnread, func(t *testing.T, e *env, _, b *store.Site) { breakSiteMeta(t, e, b.ViewID) }},
		"the other site's folder is gone":      {abStart, func(t *testing.T, _ *env, _, b *store.Site) { removeFiles(t, b, ".") }},
		"the other site has no files": {abStart, func(t *testing.T, _ *env, _, b *store.Site) {
			removeFiles(t, b, "index.html", "about.html", "style.css", "logo.png", "docs")
		}},
		"the other site has no start page": {abStart, func(t *testing.T, _ *env, _, b *store.Site) { removeFiles(t, b, "index.html") }},
		"the other site starts with a folder": {abStart, func(t *testing.T, e *env, _, b *store.Site) {
			removeFiles(t, b, "index.html")
			saveFiles(t, e, b, map[string]string{"index.html/x.txt": "b"})
		}},
		"the other site starts with index.txt": {"", func(t *testing.T, e *env, _, b *store.Site) {
			removeFiles(t, b, "index.html")
			saveFiles(t, e, b, map[string]string{"index.txt": "b"})
		}},
		// Its routes are answered with index.html, nothing else.
		"the other site is an app without index.html": {abStart, func(t *testing.T, e *env, _, b *store.Site) {
			removeFiles(t, b, "index.html")
			saveFiles(t, e, b, map[string]string{"index.txt": "b"})
			singlePage(t, e, b)
		}},
		"the other site's folder cannot be opened": {abUnread, func(t *testing.T, _ *env, _, b *store.Site) {
			removeFiles(t, b, ".")
			if err := os.WriteFile(b.FilesDir(), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			since := time.Now()
			e, a, b := runningAB(t)
			c.set(t, e, a, b)
			pausedAs(t, e, a, b, c.why, since)
		})
	}
}

// pausedAs checks why the test on a does not serve b, or (why "") that it
// does, and what follows for a visitor of version b.
func pausedAs(t *testing.T, e *env, a, b *store.Site, why abPause, since time.Time) {
	t.Helper()
	a, err := e.st.ByViewID(a.ViewID)
	if err != nil {
		t.Fatal(err)
	}
	other, got := e.api.testInEffect(a)
	if got != why || (other != nil) != (why == "") {
		t.Fatalf("in effect %v, paused by %q; want paused by %q", other != nil, got, why)
	}
	req := navReq(viewHost(a), "/about.html")
	key, served := e.api.versionFor(req, a)
	if why == "" {
		if key != "b" || served == nil || served.ViewID != b.ViewID {
			t.Errorf("version %q of %v, want b", key, served)
		}
		return
	}
	if key != "" || served != nil {
		t.Errorf("paused, and still version %q of %v", key, served)
	}
	w := e.internal(t, req)
	if w.Code != 200 || a.Meta.Mode == store.ModeContainer {
		return // the gate's own answer, TestTheGateComesBeforeTheTest
	}
	// The pause may end at any moment, so nothing served in it may be kept.
	if hdr(w, siteHeader) != a.ViewID || hdr(w, cacheHeader) != testRevalidate {
		t.Errorf("paused: folder %q, Cache-Control %q; want the site's own, %q", hdr(w, siteHeader), hdr(w, cacheHeader), testRevalidate)
	}
	for _, r := range analyticsRecords(t, e, a, since) {
		if r.Vr != "" {
			t.Errorf("paused, and a record carries the stamp %q", r.Vr)
		}
	}
}

// With accounts a test needs the plan's yes, an owner, and trust on both
// sites: an untrusted page must not hide behind a trusted one's address.
func TestATestWithAccounts(t *testing.T) {
	yes := true
	for name, c := range map[string]struct {
		why abPause
		set func(t *testing.T, e *env, a, b *store.Site)
	}{
		"everything allowed": {"", func(*testing.T, *env, *store.Site, *store.Site) {}},
		"no stamp for tests yet": {abPlan, func(t *testing.T, e *env, a, _ *store.Site) {
			editMeta(t, e, a, func(m *store.Meta) { m.QuotaABTests = nil })
		}},
		"no stamp for analytics yet": {abAnalytics, func(t *testing.T, e *env, a, _ *store.Site) {
			editMeta(t, e, a, func(m *store.Meta) { m.QuotaAnalytics = nil })
		}},
		"no owner": {abOwner, func(t *testing.T, e *env, a, b *store.Site) {
			for _, s := range []*store.Site{a, b} {
				editMeta(t, e, s, func(m *store.Meta) { m.OwnerAccountID = "" })
			}
		}},
		"both with a new owner": {"", func(t *testing.T, e *env, a, b *store.Site) {
			for _, s := range []*store.Site{a, b} {
				editMeta(t, e, s, func(m *store.Meta) { m.OwnerAccountID = "acct-2" })
			}
		}},
		"the site is not trusted": {abTrust, func(t *testing.T, e *env, a, _ *store.Site) {
			if err := e.st.SetTrusted(a, false); err != nil {
				t.Fatal(err)
			}
		}},
		"the other site is not trusted": {abTrust, func(t *testing.T, e *env, _, b *store.Site) {
			if err := e.st.SetTrusted(b, false); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			since := time.Now()
			ext.Register(&fakeProvider{enabled: true, domainsOK: true})
			t.Cleanup(ext.Reset)
			e := newEnv(t, nil)
			a, b := e.ownedSite(t, "acct-1", abFiles("a")), e.ownedSite(t, "acct-1", abFiles("b"))
			for _, s := range []*store.Site{a, b} {
				if err := e.st.SetTrusted(s, true); err != nil {
					t.Fatal(err)
				}
			}
			collecting(t, e, a, store.Analytics{})
			editMeta(t, e, a, func(m *store.Meta) { m.QuotaABTests, m.QuotaAnalytics = &yes, &yes })
			startAB(t, e, a, b)
			c.set(t, e, a, b)
			pausedAs(t, e, a, b, c.why, since)
		})
	}
}

func TestABTestsPlanAllows(t *testing.T) {
	yes, no := true, false
	e := newEnv(t, nil)
	for _, c := range []struct {
		stamp         *bool
		alone, accted bool
	}{{nil, true, false}, {&yes, true, true}, {&no, false, false}} {
		site := &store.Site{Meta: store.Meta{QuotaABTests: c.stamp}}
		if got := e.api.abTestsPlanAllows(site); got != c.alone {
			t.Errorf("without accounts, stamp %v: %v", c.stamp, got)
		}
		ext.Register(&fakeProvider{enabled: true})
		if got := e.api.abTestsPlanAllows(site); got != c.accted {
			t.Errorf("with accounts, stamp %v: %v", c.stamp, got)
		}
		ext.Reset()
	}
}

// The other site is read last, and only when nothing about the site itself
// stands against the test: each of these would be "unread" otherwise.
func TestTheOtherSiteIsReadLast(t *testing.T) {
	no := false
	for name, c := range map[string]struct {
		why abPause
		set func(*store.Meta)
	}{
		"plan":      {abPlan, func(m *store.Meta) { m.QuotaABTests = &no }},
		"analytics": {abAnalytics, func(m *store.Meta) { m.Analytics = nil }},
		"type":      {abType, func(m *store.Meta) { m.Mode = store.ModeViewer }},
		"password":  {abPassword, func(m *store.Meta) { m.ViewPasswordProtected = true }},
		"ended":     {"", func(m *store.Meta) { now := time.Now(); m.Test.EndedAt = &now }},
		"no test":   {"", func(m *store.Meta) { m.Test = nil }},
	} {
		t.Run(name, func(t *testing.T) {
			e, a, b := runningAB(t)
			breakSiteMeta(t, e, b.ViewID)
			logs := captureLog(e)
			editMeta(t, e, a, c.set)
			if other, why := e.api.testInEffect(a); other != nil || why != c.why {
				t.Errorf("in effect with %v, paused by %q; want %q", other, why, c.why)
			}
			if logs.Len() != 0 {
				t.Errorf("the other site was read:\n%s", logs)
			}
		})
	}
}

// An unreadable other site is a fault, not a missing one: everybody gets the
// site itself, and the log says so once a minute, without the visitor.
func TestAnUnreadableOtherVersionIsLoggedOnceAMinute(t *testing.T) {
	e, a, b := runningAB(t)
	breakSiteMeta(t, e, b.ViewID)
	logs := captureLog(e)
	now := time.Now()
	e.api.testWarn.Now = func() time.Time { return now }
	for range 5 {
		if got := folderOf(t, e, visitorB, viewHost(a), "/"); got != a.ViewID {
			t.Fatalf("served %q", got)
		}
	}
	const line = "the other site of a running test cannot be read"
	if n := strings.Count(logs.String(), line); n != 1 {
		t.Fatalf("%d lines within a minute, want 1:\n%s", n, logs)
	}
	now = now.Add(time.Minute)
	folderOf(t, e, visitorB, viewHost(a), "/")
	out := logs.String()
	if n := strings.Count(out, line); n != 2 {
		t.Errorf("%d lines after a minute, want 2:\n%s", n, out)
	}
	if !strings.Contains(out, "level=ERROR") || !strings.Contains(out, a.ViewID) || !strings.Contains(out, b.ViewID) {
		t.Errorf("the line must name both sites:\n%s", out)
	}
	if strings.Contains(out, visitorB) {
		t.Errorf("the log holds a visitor's address:\n%s", out)
	}
}

// The same for a folder that is there and cannot be opened, which is not a
// site without files.
func TestAnUnreadableFolderOfTheOtherVersionIsLogged(t *testing.T) {
	e, a, b := runningAB(t)
	removeFiles(t, b, ".")
	if err := os.WriteFile(b.FilesDir(), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	logs := captureLog(e)
	for range 3 {
		if got := folderOf(t, e, visitorB, viewHost(a), "/"); got != a.ViewID {
			t.Fatalf("served %q", got)
		}
	}
	if n := strings.Count(logs.String(), "the other site of a running test cannot be read"); n != 1 {
		t.Errorf("%d lines, want 1:\n%s", n, logs)
	}
}

// A deleted one is no fault.
func TestADeletedOtherVersionIsNotLogged(t *testing.T) {
	e, a, b := runningAB(t)
	if err := e.st.Delete(b); err != nil {
		t.Fatal(err)
	}
	logs := captureLog(e)
	folderOf(t, e, visitorB, viewHost(a), "/")
	if logs.Len() != 0 {
		t.Errorf("a deleted site is logged:\n%s", logs)
	}
}

// A follower whose copy of the other site may be looser than the writer's
// serves the site itself, and reads that copy not at all.
func TestAFollowerThatMayNotServeTheOtherSitePauses(t *testing.T) {
	since := time.Now()
	e, a, b := runningAB(t)
	n := newFakeNode(true, true)
	e.api.SetCluster(n)
	if got := folderOf(t, e, visitorB, viewHost(a), "/"); got != b.ViewID {
		t.Fatalf("a follower serves %q, want the version the writer would", got)
	}
	n.refuse(b.ViewID, true)
	breakSiteMeta(t, e, b.ViewID)
	logs := captureLog(e)
	pausedAs(t, e, a, b, abNode, since)
	if logs.Len() != 0 {
		t.Errorf("the refused copy was read:\n%s", logs)
	}
}

// ---- whose folder answers ----

func TestAFileOnlyOneVersionHasReachesEverybody(t *testing.T) {
	e, a, b := runningAB(t)
	saveFiles(t, e, a, map[string]string{"old.js": "a", "only-a/index.html": "a", "both/index.html": "a", "bare/x.txt": "a"})
	saveFiles(t, e, b, map[string]string{"new.js": "b", "only-b/index.txt": "b", "both/x.txt": "b", "bare/index.html": "b", "old.js/inner.js": "b"})
	for _, c := range []struct {
		uri                string
		visitorA, visitorB string // whose folder each gets
	}{
		{"/new.js", b.ViewID, b.ViewID},
		{"/new.js?v=2", b.ViewID, b.ViewID},
		{"/%6Eew.js", b.ViewID, b.ViewID},
		{"/x/../new.js", b.ViewID, b.ViewID},
		{"/only-a/", a.ViewID, a.ViewID},
		{"/only-a", a.ViewID, a.ViewID},
		{"/only-b/", b.ViewID, b.ViewID},
		{"/only-b", b.ViewID, b.ViewID},
		{"/bare/x.txt", a.ViewID, a.ViewID},
		// A folder without a start page is not found, like a missing file.
		{"/both/", a.ViewID, a.ViewID},
		{"/bare/", b.ViewID, b.ViewID},
		// A file and a folder of one name are different things.
		{"/old.js", a.ViewID, a.ViewID},
		{"/old.js/inner.js", b.ViewID, b.ViewID},
		// Neither has it: the visitor's own version says so.
		{"/nothing.html", a.ViewID, b.ViewID},
		{"/new.js/", a.ViewID, b.ViewID},
		{"/" + store.TrustedMarker, a.ViewID, b.ViewID},
	} {
		for host, prefix := range testAddresses(a) {
			if got := folderOf(t, e, visitorA, host, prefix+c.uri); got != c.visitorA {
				t.Errorf("%s%s: the visitor of version a gets %q, want %q", host, c.uri, got, c.visitorA)
			}
			if got := folderOf(t, e, visitorB, host, prefix+c.uri); got != c.visitorB {
				t.Errorf("%s%s: the visitor of version b gets %q, want %q", host, c.uri, got, c.visitorB)
			}
		}
	}
}

// Everything about an answer is the served site's: here its not-found page
// and the type of a file without an extension.
func TestTheAnswerIsTheServedSites(t *testing.T) {
	e, a, b := runningAB(t)
	saveFiles(t, e, a, map[string]string{"missing.html": "a", "LICENSE": "plain text"})
	saveFiles(t, e, b, map[string]string{"404.html": "b", "LICENSE": "\x00\x01\x02binary"})
	editMeta(t, e, a, func(m *store.Meta) { m.NotFoundPage = "missing.html" })
	for ip, want := range map[string][2]string{visitorA: {"/missing.html", "text/plain; charset=utf-8"}, visitorB: {"/404.html", "application/octet-stream"}} {
		if got := hdr(visitAs(t, e, ip, viewHost(a), "/nothing.html", nil), notFoundHeader); got != want[0] {
			t.Errorf("%s: not-found page %q, want %q", ip, got, want[0])
		}
		if got := hdr(visitAs(t, e, ip, viewHost(a), "/LICENSE", nil), typeHeader); got != want[1] {
			t.Errorf("%s: type %q, want %q", ip, got, want[1])
		}
	}
}

// So are the lifetime and the type of a file that only one version has, and
// the policy behind them.
func TestAFileKeepsTheLifetimeOfTheSiteItComesFrom(t *testing.T) {
	const hashed = "/assets/index-BqCz7v8e.js"
	e, a, b := runningAB(t)
	saveFiles(t, e, b, map[string]string{hashed[1:]: "b", "LICENSE": "plain text"})
	for _, ip := range []string{visitorA, visitorB} {
		if got := hdr(visitAs(t, e, ip, viewHost(a), hashed, nil), cacheHeader); got != immutable {
			t.Errorf("%s: Cache-Control %q, want %q", ip, got, immutable)
		}
		if got := hdr(visitAs(t, e, ip, viewHost(a), "/LICENSE", nil), typeHeader); got != "text/plain; charset=utf-8" {
			t.Errorf("%s: type %q", ip, got)
		}
	}
	editMeta(t, e, b, func(m *store.Meta) { m.Cache = store.CacheOff })
	if got := hdr(visitAs(t, e, visitorA, viewHost(a), hashed, nil), cacheHeader); got != "" {
		t.Errorf("Cache-Control %q, want none: its site sends none", got)
	}
}

// Views are counted where the address belongs, whichever version answered.
func TestViewsCountOnTheSiteOfTheAddress(t *testing.T) {
	e, a, b := runningAB(t)
	for _, ip := range []string{visitorA, visitorB} {
		visitAs(t, e, ip, viewHost(a), "/", map[string]string{"Accept": "text/html"})
	}
	if got, other := e.st.Stats(a).Views, e.st.Stats(b).Views; got != 2 || other != 0 {
		t.Errorf("views %d and %d, want 2 on the site and none on the other", got, other)
	}
}

// A single-page app answers every path with its start page, so only a path
// that names a file goes to the other version.
func TestASinglePageAppKeepsItsRoutes(t *testing.T) {
	e, a, b := runningAB(t)
	saveFiles(t, e, a, map[string]string{"pricing/index.html": "a", "chunk-a.js": "a", "notes": "a"})
	singlePage(t, e, b)
	for uri, want := range map[string]string{
		"/": b.ViewID, "/dashboard": b.ViewID, "/pricing/": b.ViewID, "/pricing": b.ViewID, "/notes": b.ViewID,
		"/chunk-a.js": a.ViewID, "/pricing/index.html": a.ViewID, "/nothing.js": b.ViewID,
	} {
		if got := folderOf(t, e, visitorB, viewHost(a), uri); got != want {
			t.Errorf("%s: the app's visitor gets %q, want %q", uri, got, want)
		}
	}
	// The other version is no app: its missing pages stay missing.
	if got := folderOf(t, e, visitorA, viewHost(a), "/dashboard"); got != a.ViewID {
		t.Errorf("a missing page of version a is answered by %q", got)
	}
	if w := visitAs(t, e, visitorB, viewHost(a), "/dashboard", nil); hdr(w, notFoundHeader) != "" {
		t.Errorf("an app has the not-found page %q", hdr(w, notFoundHeader))
	}
}

// Without its start page the other site is not there to be compared: its
// visitors get the tested site, home page included, and count for no version.
func TestWithoutItsStartPageTheOtherSiteIsNoVersion(t *testing.T) {
	for name, app := range map[string]bool{"a website": false, "a single-page app": true} {
		t.Run(name, func(t *testing.T) {
			since := time.Now()
			e, a, b := runningAB(t)
			if app {
				singlePage(t, e, b)
			}
			removeFiles(t, b, "index.html")
			// A build uploaded one folder too deep.
			saveFiles(t, e, b, map[string]string{"dist/index.html": "b"})
			host := viewHost(a)
			for _, uri := range []string{"/", "/docs/", "/docs", "/about.html"} {
				w := e.internal(t, navReq(host, uri))
				if w.Code != 200 || hdr(w, siteHeader) != a.ViewID {
					t.Errorf("%s: %d from %q, want the tested site", uri, w.Code, hdr(w, siteHeader))
				}
			}
			e.sent(t, sendReq(host, beacon("http://"+host+"/", map[string]any{"name": "anfrage"})))
			recs := analyticsRecords(t, e, a, since)
			if len(recs) == 0 {
				t.Error("nothing was counted")
			}
			for _, r := range recs {
				if r.Vr != "" {
					t.Errorf("%s %s counts for %q, and the tested site was served", r.K, r.P, r.Vr)
				}
			}
			saveFiles(t, e, b, map[string]string{"index.html": "b"})
			if got := folderOf(t, e, visitorB, host, "/"); got != b.ViewID {
				t.Errorf("with its start page back, %q answers", got)
			}
		})
	}
}

// Nor does the other site stand in for a tested site that has lost its start
// page: its visitors would count for a version they never saw.
func TestTheStartPageIsNeverBorrowed(t *testing.T) {
	e, a, b := runningAB(t)
	removeFiles(t, a, "index.html")
	for host, prefix := range testAddresses(a) {
		if got := folderOf(t, e, visitorA, host, prefix+"/"); got != a.ViewID {
			t.Errorf("%s: the visitor of version a gets the start page of %q", host, got)
		}
		if got := folderOf(t, e, visitorB, host, prefix+"/"); got != b.ViewID {
			t.Errorf("%s: the visitor of version b gets the start page of %q", host, got)
		}
	}
}

// What search engines and services read about the address is the site's own:
// a draft's robots.txt could take the site out of the index.
func TestTheAddressOwnFilesAreAlwaysTheSites(t *testing.T) {
	e, a, b := runningAB(t)
	saveFiles(t, e, b, map[string]string{"robots.txt": "b", "sitemap.xml": "b", "sitemap-1.xml": "b", "sitemaps/x.xml": "b", "sitemap.html": "b", ".well-known/x": "b", "docs/robots.txt": "b"})
	for host, prefix := range testAddresses(a) {
		for _, uri := range []string{"/robots.txt", "/sitemap.xml", "/sitemap-1.xml", "/.well-known/x", "/.well-known/", "/docs/../robots.txt", "/%72obots.txt", "//robots.txt"} {
			if got := folderOf(t, e, visitorB, host, prefix+uri); got != a.ViewID {
				t.Errorf("%s%s%s is served from %q, want the site itself", host, prefix, uri, got)
			}
		}
		for _, uri := range []string{"/sitemaps/x.xml", "/sitemap.html", "/docs/robots.txt"} {
			if got := folderOf(t, e, visitorB, host, prefix+uri); got != b.ViewID {
				t.Errorf("%s%s%s is served from %q, want the visitor's version", host, prefix, uri, got)
			}
		}
	}
}

// endingWith marks the site's test as ending with version b, as from the
// moment its files go for the other site's.
func endingWith(t *testing.T, e *env, site *store.Site) {
	t.Helper()
	editMeta(t, e, site, func(m *store.Meta) { m.Test.Ending = "b" })
}

// While version b's files replace the site's own, and after a take-over that
// broke off, the site's folder holds some of each version. Everybody gets the
// other site's folder then, a visitor who opted out included, and nothing is
// counted for a version. The files about the address stay the site's. A pause
// serves the site's folder as it is, as in any upload
// (TestWhatPausesATestThatEnds).
func TestATestEndingWithTheOtherSiteServesItWhole(t *testing.T) {
	since := time.Now()
	e, a, b := runningAB(t)
	saveFiles(t, e, a, map[string]string{"about.html": "b", "only-a.html": "a", "robots.txt": "a"})
	saveFiles(t, e, b, map[string]string{"only-b.html": "b", "robots.txt": "b"})
	endingWith(t, e, a)
	for _, host := range []string{viewHost(a), "example.com"} {
		for name, v := range map[string]struct {
			ip  string
			hdr map[string]string
		}{
			"a visitor of version a": {visitorA, nil},
			"a visitor of version b": {visitorB, nil},
			"one who opted out":      {visitorA, map[string]string{"Cookie": analyticsOptOutCookie + "=1"}},
		} {
			for uri, want := range map[string]*store.Site{"/": b, "/about.html": b, "/style.css": b, "/only-b.html": b, "/only-a.html": b, "/robots.txt": a} {
				w := visitAs(t, e, v.ip, host, uri, v.hdr)
				if w.Code != 200 || hdr(w, siteHeader) != want.ViewID {
					t.Errorf("%s: %s%s = %d from %s, want %s", name, host, uri, w.Code, hdr(w, siteHeader), want.ViewID)
				}
				if got := hdr(w, cacheHeader); got != testRevalidate {
					t.Errorf("%s: %s%s: Cache-Control %q", name, host, uri, got)
				}
			}
		}
	}
	for _, ip := range []string{visitorA, visitorB} {
		req := navReq(viewHost(a), "/")
		req.Header.Set("X-Forwarded-For", ip)
		e.internal(t, req)
		ev := sendReq(viewHost(a), beacon("http://"+viewHost(a)+"/", map[string]any{"name": "enquiry"}))
		ev.Header.Set("X-Forwarded-For", ip)
		e.sent(t, ev)
	}
	recs := analyticsRecords(t, e, a, since)
	if len(recs) != 4 {
		t.Errorf("%d records, want two page views and two events: %+v", len(recs), recs)
	}
	for _, r := range recs {
		if r.Vr != "" {
			t.Errorf("counted for a version: %+v", r)
		}
	}
}

// The site's folder may hold some of each version while the test is ending with
// b, so it is served only where b cannot or must not be shown. What a test
// needs in order to count is no reason then: nobody is counted anyway, and an
// owner who turns the statistics off would break the site for everybody.
func TestWhatPausesATestThatEnds(t *testing.T) {
	past, yes, no := time.Now().Add(-time.Hour), true, false
	meta := func(ofB bool, fn func(*store.Meta)) func(*testing.T, *env, *store.Site, *store.Site) {
		return func(t *testing.T, e *env, a, b *store.Site) {
			if ofB {
				a = b
			}
			editMeta(t, e, a, fn)
		}
	}
	for name, c := range map[string]struct {
		why abPause
		set func(t *testing.T, e *env, a, b *store.Site)
	}{
		"nothing":                   {"", func(*testing.T, *env, *store.Site, *store.Site) {}},
		"statistics off":            {"", meta(false, func(m *store.Meta) { m.Analytics.Enabled = false })},
		"a plan without statistics": {"", meta(false, func(m *store.Meta) { m.QuotaAnalytics = &no })},
		"a plan without tests":      {"", meta(false, func(m *store.Meta) { m.QuotaABTests = &no })},
		"a plan without either":     {"", meta(false, func(m *store.Meta) { m.QuotaABTests, m.QuotaAnalytics = &no, &no })},
		"statistics off, b is protected": {abPassword, func(t *testing.T, e *env, a, b *store.Site) {
			editMeta(t, e, a, func(m *store.Meta) { m.Analytics.Enabled = false })
			editMeta(t, e, b, func(m *store.Meta) { m.ViewPasswordProtected = true })
		}},
		"b is protected":      {abPassword, meta(true, func(m *store.Meta) { m.ViewPasswordProtected = true })},
		"b has another owner": {abOwner, meta(true, func(m *store.Meta) { m.OwnerAccountID = "acct-2" })},
		"b has no start page": {abStart, func(t *testing.T, _ *env, _, b *store.Site) { removeFiles(t, b, "index.html") }},
		"b is deleted": {abMissing, func(t *testing.T, e *env, _, b *store.Site) {
			if err := e.st.Delete(b); err != nil {
				t.Fatal(err)
			}
		}},
		"b is deleted, not whole": {abMissing, func(t *testing.T, e *env, _, b *store.Site) { unfinished(t, e, b.ViewID) }},
		"b is closed":             {abClosed, meta(true, func(m *store.Meta) { m.Closed = &past })},
		"the site is not trusted": {abTrust, func(t *testing.T, e *env, a, _ *store.Site) {
			if err := e.st.SetTrusted(a, false); err != nil {
				t.Fatal(err)
			}
		}},
		"b is not trusted": {abTrust, func(t *testing.T, e *env, _, b *store.Site) {
			if err := e.st.SetTrusted(b, false); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			ext.Register(&fakeProvider{enabled: true, domainsOK: true})
			t.Cleanup(ext.Reset)
			e := newEnv(t, nil)
			a, b := e.ownedSite(t, "acct-1", abFiles("a")), e.ownedSite(t, "acct-1", abFiles("b"))
			for _, s := range []*store.Site{a, b} {
				if err := e.st.SetTrusted(s, true); err != nil {
					t.Fatal(err)
				}
			}
			collecting(t, e, a, store.Analytics{})
			editMeta(t, e, a, func(m *store.Meta) { m.QuotaABTests, m.QuotaAnalytics = &yes, &yes })
			startAB(t, e, a, b)
			endingWith(t, e, a)
			c.set(t, e, a, b)
			if _, why := e.api.testInEffect(a); why != c.why {
				t.Errorf("paused by %q, want %q", why, c.why)
			}
			want := b
			if c.why != "" {
				want = a
			}
			for _, ip := range []string{visitorA, visitorB} {
				if got := folderOf(t, e, ip, viewHost(a), "/about.html"); got != want.ViewID {
					t.Errorf("%s is served from %s, want %s", ip, got, want.ViewID)
				}
			}
			editMeta(t, e, a, func(m *store.Meta) { m.Test.Ending = "" })
			if name != "nothing" {
				if _, why := e.api.testInEffect(a); why == "" {
					t.Error("a test that is not ending goes on")
				}
			}
		})
	}
}

// A path view is the site's own, for everybody, and never part of the test.
func TestAPathViewIsAlwaysTheSiteItself(t *testing.T) {
	since := time.Now()
	e, a, _ := abSites(t)
	path := "/v/" + a.ViewID
	view := func() *httptest.ResponseRecorder {
		req := navReq("sitebin.example", path+"/about.html")
		req.Header.Set("X-Sitebin-View", a.ViewID)
		return e.internal(t, req)
	}
	before := view()
	if before.Code != 200 {
		t.Fatalf("path view = %d", before.Code)
	}
	b := e.ownedSite(t, "", abFiles("b"))
	startAB(t, e, a, b)
	if w := view(); !answersAlike(w, before) {
		t.Errorf("path view during a test: %d %v, before %d %v", w.Code, w.Header(), before.Code, before.Header())
	}
	recs := analyticsRecords(t, e, a, since)
	if len(recs) != 2 || recs[0].Vr != "" || recs[1].Vr != "" {
		t.Errorf("records %+v, want two without a stamp", recs)
	}
}

// ---- caching ----

func TestTestCacheControl(t *testing.T) {
	for _, c := range []struct {
		p      string
		isFile bool
		want   string
	}{
		{"/assets/index-BqCz7v8e.js", true, ""},
		{"/_astro/index.DfSBlnLq.css", true, ""},
		{"/assets/index-BqCz7v8e.js", false, testRevalidate}, // an app's start page
		{"/_nuxt/builds/latest.json", true, testRevalidate},  // data in a hashed folder
		{"/page-BqCz7v8e.html", true, testRevalidate},
		{"/style.css", true, testRevalidate},
		{"/", false, testRevalidate},
		{"/docs/", false, testRevalidate},
	} {
		if got := testCacheControl(c.p, c.isFile); got != c.want {
			t.Errorf("testCacheControl(%q, %v) = %q, want %q", c.p, c.isFile, got, c.want)
		}
	}
}

// Two sites on one address must not mix in a cache: whatever the owner chose,
// only a file whose name carries its content keeps its lifetime, from the start
// of a test to its end and through every pause.
func TestCachingDuringATest(t *testing.T) {
	const hashed = "/assets/index-BqCz7v8e.js"
	files := map[string]string{"index.html": "x", "style.css": "x", "stable/app.exe": "x", strings.TrimPrefix(hashed, "/"): "x"}
	uris := []string{"/", "/index.html", "/style.css", "/stable/app.exe", "/nothing.html", "/robots.txt", hashed}
	for name, set := range map[string]func(*store.Meta){
		"auto": func(m *store.Meta) {},
		"off":  func(m *store.Meta) { m.Cache = store.CacheOff },
		"year": func(m *store.Meta) { m.Cache = store.CacheYear },
		"rules": func(m *store.Meta) {
			m.CacheRules = []store.CacheRule{{Pattern: "stable/*", Cache: store.CacheImmutable}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := mountEnv(t)
			a, b := e.ownedSite(t, "", files), e.ownedSite(t, "", files)
			collecting(t, e, a, store.Analytics{})
			editMeta(t, e, a, set)
			editMeta(t, e, b, set)
			values := func() map[string]string {
				out := map[string]string{}
				for _, uri := range uris {
					for _, ip := range []string{visitorA, visitorB} {
						out[ip+uri] = hdr(visitAs(t, e, ip, viewHost(a), uri, nil), cacheHeader)
					}
				}
				return out
			}
			before := values()
			startAB(t, e, a, b)
			check := func(when string) {
				t.Helper()
				for k, v := range values() {
					want := testRevalidate
					if strings.HasSuffix(k, hashed) {
						want = before[k]
					}
					if v != want {
						t.Errorf("%s, %s: Cache-Control %q, want %q", when, k, v, want)
					}
				}
			}
			check("in effect")
			// A visitor who may keep this site's stylesheet for a day in a pause
			// would see the other site's page with it afterwards.
			removeFiles(t, b, "index.html")
			if _, why := e.api.testInEffect(a); why != abStart {
				t.Fatalf("paused by %q, want %q", why, abStart)
			}
			check("paused")
			if err := e.st.EndTest(a, abTestID, "a", nil); err != nil {
				t.Fatal(err)
			}
			if after := values(); !maps.Equal(after, before) {
				t.Errorf("after the test %v, before it %v", after, before)
			}
		})
	}
}

// After its end a test leaves no trace in an answer.
func TestAnEndedTestServesTheSiteAsBefore(t *testing.T) {
	e, a, b := abSites(t)
	uris := []string{"/", "/about.html", "/style.css", "/nothing.html"}
	answers := func(host string) (out []*httptest.ResponseRecorder) {
		for _, uri := range uris {
			out = append(out, visitAs(t, e, visitorB, host, uri, nil))
		}
		return out
	}
	hosts := []string{viewHost(a), "example.com", viewHost(b)}
	before := map[string][]*httptest.ResponseRecorder{}
	for _, h := range hosts {
		before[h] = answers(h)
	}
	startAB(t, e, a, b)
	if err := e.st.EndTest(a, abTestID, "b", nil); err != nil {
		t.Fatal(err)
	}
	for _, h := range hosts {
		for i, w := range answers(h) {
			if !answersAlike(w, before[h][i]) {
				t.Errorf("%s%s: %v, before the test %v", h, uris[i], w.Header(), before[h][i].Header())
			}
		}
	}
}

// ---- statistics ----

// Page, script event and form of one visitor carry one stamp, on the site
// the address belongs to, also where the other version's file answered.
func TestRecordsCarryTheVisitorsVersion(t *testing.T) {
	since := time.Now()
	e, rs := formsEnv(t, nil)
	a, f := activeForm(t, e, store.Form{Recipient: "office@example.com"})
	b := e.ownedSite(t, "", map[string]string{"index.html": "b", "only-b.html": "b"})
	collecting(t, e, a, store.Analytics{})
	startAB(t, e, a, b)
	host := viewHost(a)
	for ip, stamp := range map[string]string{visitorA: stampA, visitorB: stampB} {
		had := len(analyticsRecords(t, e, a, since))
		for _, uri := range []string{"/", "/only-b.html", "/nothing.html"} { // the last one is no page of either
			req := navReq(host, uri)
			req.Header.Set("X-Forwarded-For", ip)
			if w := e.internal(t, req); w.Code != 200 {
				t.Fatalf("authz = %d", w.Code)
			}
		}
		ev := sendReq(host, beacon("http://"+host+"/", map[string]any{"name": "anfrage"}))
		ev.Header.Set("X-Forwarded-For", ip)
		e.sent(t, ev)
		if w := submit(t, e, host, f.Key, "message=hi", map[string]string{"User-Agent": navUA, "X-Forwarded-For": ip, "Referer": "http://" + host + "/"}); w.Code != 303 {
			t.Fatalf("submit = %d", w.Code)
		}
		var got []string
		for _, r := range analyticsRecords(t, e, a, since)[had:] {
			got = append(got, r.K+" "+r.P+" "+r.N+" "+r.Vr)
		}
		slices.Sort(got)
		want := []string{"e / anfrage " + stamp, "e / sitebin:form " + stamp, "p /  " + stamp, "p /only-b.html  " + stamp}
		if !slices.Equal(got, want) {
			t.Errorf("%s: records %q, want %q", ip, got, want)
		}
	}
	if rs.count() != 2 {
		t.Errorf("mails = %d", rs.count())
	}
	if recs := analyticsRecords(t, e, b, since); len(recs) != 0 {
		t.Errorf("the other site's own statistics got %+v", recs)
	}
	raw := dayFileText(t, a, since)
	for _, leak := range []string{visitorA, visitorB, "Mozilla"} {
		if strings.Contains(raw, leak) {
			t.Errorf("the day file holds %q:\n%s", leak, raw)
		}
	}
	// Paused: counted as before, without a stamp.
	had := len(analyticsRecords(t, e, a, since))
	editMeta(t, e, b, func(m *store.Meta) { m.ViewPasswordProtected = true })
	e.internal(t, navReq(host, "/"))
	e.sent(t, sendReq(host, beacon("http://"+host+"/", map[string]any{"name": "anfrage"})))
	recs := analyticsRecords(t, e, a, since)[had:]
	if len(recs) != 2 || recs[0].Vr != "" || recs[1].Vr != "" {
		t.Errorf("paused: records %+v, want two without a stamp", recs)
	}
}

// A form posted through a path view comes from a page that was never part of
// the test.
func TestAFormOnAPathViewCarriesNoStamp(t *testing.T) {
	since := time.Now()
	e, _ := formsEnv(t, map[string]string{"SITEBIN_VIEW_ACCESS": "both"})
	a, f := activeForm(t, e, store.Form{Recipient: "office@example.com"})
	b := e.ownedSite(t, "", abFiles("b"))
	collecting(t, e, a, store.Analytics{})
	startAB(t, e, a, b)
	if w := submit(t, e, "sitebin.example", f.Key+"?_site="+a.ViewID, "message=hi", map[string]string{"User-Agent": navUA, "X-Forwarded-For": visitorB}); w.Code != 303 {
		t.Fatalf("submit = %d %s", w.Code, w.Body)
	}
	if recs := analyticsRecords(t, e, a, since); len(recs) != 1 || recs[0].Vr != "" {
		t.Errorf("records %+v, want one without a stamp", recs)
	}
}

// ---- the canonical address ----

func canonicalOf(t *testing.T, e *env, host, uri string) string {
	t.Helper()
	w := visitAs(t, e, visitorA, host, uri, nil)
	if w.Code != 200 {
		t.Fatalf("authz %s%s = %d", host, uri, w.Code)
	}
	return hdr(w, canonicalHeader)
}

func TestTheOtherSiteNamesTheTestedAddressAsCanonical(t *testing.T) {
	e, a, b := runningAB(t)
	if err := e.st.AddDomain(b, "b.example.com"); err != nil {
		t.Fatal(err)
	}
	home := "http://example.com" // the tested site's first domain
	for uri, want := range map[string]string{
		"/":                         home + "/",
		"/about.html":               home + "/about.html",
		"/about.html?utm=1&x=%3E":   home + "/about.html",
		"/a%20b/%C3%BC.html":        home + "/a%20b/%C3%BC.html",
		`/a>;rel="x",<http://evil>`: home + "/a%3E;rel=%22x%22,%3Chttp://evil%3E",
		"/{http.request.host}":      home + "/%7Bhttp.request.host%7D",
		"//evil.example/x":          home + "//evil.example/x",
	} {
		got := canonicalOf(t, e, viewHost(b), uri)
		if got != want {
			t.Errorf("%s: canonical %q, want %q", uri, got, want)
		}
		if strings.ContainsAny(got, "<>\" ?") {
			t.Errorf("%s: %q would not stay one link", uri, got)
		}
	}
	// Its own domain is a real address, and the tested one is the original.
	for _, host := range []string{"b.example.com", viewHost(a), "example.com"} {
		if got := canonicalOf(t, e, host, "/about.html"); got != "" {
			t.Errorf("%s names the canonical address %q", host, got)
		}
	}
	if err := e.st.EndTest(a, abTestID, "a", nil); err != nil {
		t.Fatal(err)
	}
	if got := canonicalOf(t, e, viewHost(b), "/about.html"); got != "" {
		t.Errorf("the test has ended, canonical %q", got)
	}
}

// The canonical address is the one the owner shows the world: the first
// domain that serves the tested site, and its generated address without one.
func TestTheCanonicalAddressIsTheTestedSitesOwnDomain(t *testing.T) {
	e, a, b := runningAB(t)
	want := func(when, base string) {
		t.Helper()
		if got := canonicalOf(t, e, viewHost(b), "/about.html"); got != base+"/about.html" {
			t.Errorf("%s: canonical %q, want %s/about.html", when, got, base)
		}
	}
	want("two domains and a serving generated address", "http://example.com")
	if err := e.st.SetViewAddress(a, store.ViewOff, "", 0); err != nil {
		t.Fatal(err)
	}
	want("the generated address is off", "http://example.com")
	if err := e.st.SetDomainRedirect(a, "example.com", "example.org/shop", 301); err != nil {
		t.Fatal(err)
	}
	want("the first domain redirects", "http://example.org/shop")
	for _, d := range []string{"example.com", "example.org/shop"} {
		if err := e.st.RemoveDomain(a, d); err != nil {
			t.Fatal(err)
		}
	}
	want("no domain", "http://"+viewHost(a))
}

func TestNoCanonicalAddressWithoutTheTestedSitesWord(t *testing.T) {
	const line = "the other site of a running test cannot be read"
	for name, c := range map[string]struct {
		logged bool
		set    func(t *testing.T, e *env, a, b *store.Site)
	}{
		"the tested site runs no test": {false, func(t *testing.T, e *env, a, _ *store.Site) { editMeta(t, e, a, func(m *store.Meta) { m.Test = nil }) }},
		"it tests against another site": {false, func(t *testing.T, e *env, a, _ *store.Site) {
			editMeta(t, e, a, func(m *store.Meta) { m.Test.Versions[0].Site = a.ViewID })
		}},
		"it is gone": {false, func(t *testing.T, e *env, a, _ *store.Site) {
			if err := e.st.Delete(a); err != nil {
				t.Fatal(err)
			}
		}},
		"it cannot be read": {true, func(t *testing.T, e *env, a, _ *store.Site) { breakSiteMeta(t, e, a.ViewID) }},
		"it belongs to someone else": {false, func(t *testing.T, e *env, a, _ *store.Site) {
			editMeta(t, e, a, func(m *store.Meta) { m.OwnerAccountID = "acct-2" })
		}},
		"this site is a File viewer": {false, func(t *testing.T, e *env, _, b *store.Site) {
			editMeta(t, e, b, func(m *store.Meta) { m.Mode = store.ModeViewer })
		}},
		"this follower may not serve it": {false, func(t *testing.T, e *env, a, _ *store.Site) {
			n := newFakeNode(true, true)
			n.refuse(a.ViewID, true)
			e.api.SetCluster(n)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			e, a, b := runningAB(t)
			if got := canonicalOf(t, e, viewHost(b), "/"); got == "" {
				t.Fatal("no canonical address to begin with")
			}
			logs := captureLog(e)
			c.set(t, e, a, b)
			if got := canonicalOf(t, e, viewHost(b), "/"); got != "" {
				t.Errorf("canonical %q", got)
			}
			if got := strings.Contains(logs.String(), line); got != c.logged {
				t.Errorf("logged %v, want %v:\n%s", got, c.logged, logs)
			}
		})
	}
}

// A container site's Link headers are the app's: authz names no canonical
// address there, whatever its meta says.
func TestAContainerSiteNamesNoCanonicalAddress(t *testing.T) {
	withContainers(t, &fakeRuntime{})
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"mode": "container"}, nil)
	running(t, e, c.ID, ext.ContainerService{Name: "app", Host: serviceHost(c.ID, "app"), Ports: []int{3000}})
	if err := e.api.SiteService().SyncContainerEndpoints(c.ID, []string{"app:3000"}); err != nil {
		t.Fatal(err)
	}
	app, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	a := e.ownedSite(t, app.Meta.OwnerAccountID, abFiles("a"))
	editMeta(t, e, app, func(m *store.Meta) { m.TestOf = a.ViewID })
	editMeta(t, e, a, func(m *store.Meta) {
		m.Test = &store.Test{ID: abTestID, StartedAt: time.Now(), Versions: []store.TestVersion{{Key: "b", Site: c.ID, Share: 20}}}
	})
	w := visitAs(t, e, visitorA, viewHost(app), "/", nil)
	if w.Code != 200 || hdr(w, upstreamHeader) == "" || hdr(w, canonicalHeader) != "" {
		t.Errorf("app: %d to %q, canonical %q", w.Code, hdr(w, upstreamHeader), hdr(w, canonicalHeader))
	}
}

// ---- abuse ----

// A violation report is checked against the files of the version its sender
// was served, and a hold is that site's.
func TestTheTripwireChecksTheReportersVersion(t *testing.T) {
	yes := true
	report := func(t *testing.T, e *env, ip, host, doc string) {
		t.Helper()
		body := fmt.Sprintf(`{"csp-report":{"blocked-uri":"https://api.telegram.org/bot1/sendMessage","document-uri":%q}}`, doc)
		req := httptest.NewRequest("POST", "/_sitebin/csp-report", strings.NewReader(body))
		req.Host = host
		req.Header.Set("X-Forwarded-For", ip)
		if w := e.public(t, req); w.Code != http.StatusNoContent {
			t.Fatalf("csp report = %d", w.Code)
		}
	}
	for name, c := range map[string]struct {
		ip, host, page string // host "" is the generated address
		found          bool
		ending         bool // version b's files are replacing the site's own
	}{
		"a visitor of version b":                          {visitorB, "", "/", true, false},
		"a visitor of version b, who names no page":       {visitorB, "", "", true, false},
		"a visitor of version a":                          {visitorA, "", "/", false, false},
		"a visitor of version a on a page only b has":     {visitorA, "", "/bug.html", true, false},
		"a visitor of version b on a page only the site":  {visitorB, "", "/old.html", false, false},
		"a visitor of version a, on a domain with a path": {visitorA, "example.org", "/shop/bug.html", true, false},
		"a visitor of version a, the test ending with b":  {visitorA, "", "/", true, true},
	} {
		t.Run(name, func(t *testing.T) {
			e, _, _ := abuseEnv(t, true)
			e.api.alerts.after = func(time.Duration, func()) {}
			a, b := e.ownedSite(t, "acct-1", abFiles("a"), "example.org/shop"), e.ownedSite(t, "acct-1", abFiles("b"))
			saveFiles(t, e, a, map[string]string{"old.html": "a"})
			preloaded(t, e, b.ViewID, map[string]string{"bug.html": kitHTML})
			for _, s := range []*store.Site{a, b} {
				if err := e.st.SetTrusted(s, true); err != nil {
					t.Fatal(err)
				}
			}
			collecting(t, e, a, store.Analytics{})
			editMeta(t, e, a, func(m *store.Meta) { m.QuotaABTests, m.QuotaAnalytics = &yes, &yes })
			startAB(t, e, a, b)
			if c.ending {
				endingWith(t, e, a)
			}
			host, doc := c.host, ""
			if host == "" {
				host = viewHost(a)
			}
			if c.page != "" {
				doc = "http://" + host + c.page
			}
			report(t, e, c.ip, host, doc)
			a, b = e.siteOf(t, a.ViewID), e.siteOf(t, b.ViewID)
			if a.Meta.Abuse != nil {
				t.Errorf("a finding on the site itself: %+v", a.Meta.Abuse)
			}
			if got := b.Meta.Abuse != nil; got != c.found {
				t.Errorf("a finding on the other site: %v, want %v", got, c.found)
			}
		})
	}
}

// testLines are the lines about a test in the operator's mail about a site.
func testLines(e *env, viewID string) string {
	var s strings.Builder
	e.api.siteLines(&s, viewID)
	var out []string
	for _, l := range strings.Split(s.String(), "\n") {
		if strings.HasPrefix(l, "Test:") || strings.HasPrefix(l, "Seen at:") {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

const mailTime = "2006-01-02 15:04 UTC"

// Whoever looks at one version has to look at both, so the operator's mail
// about either site names the other one, and the addresses where it shows.
func TestOperatorMailNamesTheOtherVersion(t *testing.T) {
	e, a, b := runningAB(t)
	if err := e.st.AddDomain(b, "b.example.com"); err != nil {
		t.Fatal(err)
	}
	since := a.Meta.Test.StartedAt.UTC().Format(mailTime)
	onA := "hxxp://" + a.ViewID + "[.]sitebin[.]example, hxxp://example[.]com, hxxp://example[.]org/shop"
	onB := b.ViewID + " (hxxp://" + b.ViewID + "[.]sitebin[.]example, hxxp://b[.]example[.]com)"
	check := func(when, viewID, want string) {
		t.Helper()
		if got := testLines(e, viewID); got != want {
			t.Errorf("%s:\n%s\nwant\n%s", when, got, want)
		}
	}
	check("the site's mail", a.ViewID, "Test:      version A of a test running since "+since+"; some visitors get version B, "+onB)
	check("the other site's mail", b.ViewID, "Test:      version B of a test running since "+since+" on version A, "+a.ViewID+
		"\nSeen at:   "+onA+" (by some of the visitors)")

	// Only addresses that serve the site show the other version.
	if err := e.st.SetViewAddress(a, store.ViewRedirect, "example.com", 301); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetDomainRedirect(a, "example.org/shop", "example.com", 301); err != nil {
		t.Fatal(err)
	}
	onA = "hxxp://example[.]com"
	check("only one address serves", b.ViewID, "Test:      version B of a test running since "+since+" on version A, "+a.ViewID+
		"\nSeen at:   "+onA+" (by some of the visitors)")

	// While version b's files replace the site's own, everybody gets it.
	endingWith(t, e, a)
	check("the site's mail, ending", a.ViewID, "Test:      version A of a test running since "+since+", ending with version B; everybody gets version B, "+onB)
	check("the other site's mail, ending", b.ViewID, "Test:      version B of a test running since "+since+" on version A, "+a.ViewID+", ending with version B"+
		"\nSeen at:   "+onA+" (by all of the visitors)")
	editMeta(t, e, b, func(m *store.Meta) { m.ViewPasswordProtected = true })
	check("the site's mail, ending and paused", a.ViewID, "Test:      version A of a test running since "+since+", ending with version B, paused now (password); otherwise everybody gets version B, "+onB)
	check("the other site's mail, ending and paused", b.ViewID, "Test:      version B of a test running since "+since+" on version A, "+a.ViewID+", ending with version B, paused now (password)"+
		"\nSeen at:   "+onA+" (by all of the visitors, once the test is no longer paused)")
	editMeta(t, e, b, func(m *store.Meta) { m.ViewPasswordProtected = false })
	editMeta(t, e, a, func(m *store.Meta) { m.Test.Ending = "" })

	// Held a moment ago: shown until then, and again if the lock is lifted.
	editMeta(t, e, b, func(m *store.Meta) { m.Locked = &store.SiteLock{At: time.Now(), By: store.LockByScanner} })
	check("the site's mail, paused", a.ViewID, "Test:      version A of a test running since "+since+", paused now (locked); otherwise some visitors get version B, "+onB)
	check("the other site's mail, paused", b.ViewID, "Test:      version B of a test running since "+since+" on version A, "+a.ViewID+", paused now (locked)"+
		"\nSeen at:   "+onA+" (by some of the visitors, once the test is no longer paused)")

	breakSiteMeta(t, e, b.ViewID)
	if got := testLines(e, a.ViewID); !strings.Contains(got, "paused now (unread)") || !strings.Contains(got, b.ViewID) {
		t.Errorf("the other site cannot be read: %q", got)
	}
}

func TestOperatorMailSaysWhenTheTestedSiteCannotBeRead(t *testing.T) {
	e, a, b := runningAB(t)
	breakSiteMeta(t, e, a.ViewID)
	if got := testLines(e, b.ViewID); !strings.Contains(got, a.ViewID) || !strings.Contains(got, "cannot be read") {
		t.Errorf("%q", got)
	}
}

func TestOperatorMailNamesTheOtherVersionOfAnEndedTest(t *testing.T) {
	e, a, b := runningAB(t)
	if err := e.st.EndTest(a, abTestID, "a", nil); err != nil {
		t.Fatal(err)
	}
	if got := testLines(e, a.ViewID); !strings.Contains(got, b.ViewID) || !strings.Contains(got, "ended "+a.Meta.Test.EndedAt.UTC().Format(mailTime)) {
		t.Errorf("an ended test: %q, want the other site and when it ended", got)
	}
	if got := testLines(e, b.ViewID); got != "" {
		t.Errorf("the other site after the test: %q", got)
	}
}

// A site keeps its own last test when it becomes the other version of
// another one. The operator needs the address where its pages show now.
func TestOperatorMailNamesTheRunningTestBeforeAnEndedOne(t *testing.T) {
	e, x, old := runningAB(t)
	if err := e.st.EndTest(x, abTestID, "a", nil); err != nil {
		t.Fatal(err)
	}
	y := e.ownedSite(t, "", abFiles("y"), "y.example.com")
	collecting(t, e, y, store.Analytics{})
	startAB(t, e, y, x)
	if got := folderOf(t, e, visitorB, "y.example.com", "/"); got != x.ViewID {
		t.Fatalf("y.example.com serves %q", got)
	}
	got := testLines(e, x.ViewID)
	if !strings.Contains(got, "version B of a test") || !strings.Contains(got, y.ViewID) || !strings.Contains(got, "hxxp://y[.]example[.]com") {
		t.Errorf("the mail does not say where the site shows now:\n%s", got)
	}
	if strings.Contains(got, old.ViewID) {
		t.Errorf("the mail names the ended test:\n%s", got)
	}
}

// ---- the hot path ----

// A site without a test pays nothing for the feature: no allocation, so no
// file read either.
func TestASiteWithoutATestCostsNothing(t *testing.T) {
	e, a, _ := abSites(t)
	host := viewHost(a)
	r := navReq(host, "/about.html")
	if n := testing.AllocsPerRun(100, func() {
		key, b := e.api.versionFor(r, a)
		if e.api.servedVersion(a, b, key, "/about.html", "") != a || e.api.canonicalAddress(a, host, "/about.html") != "" {
			t.Fatal("a site without a test got a version")
		}
	}); n != 0 {
		t.Errorf("%v allocations", n)
	}
}
