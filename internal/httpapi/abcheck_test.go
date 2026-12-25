package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/abtest"
	"github.com/ittrail/sitebin.io/internal/analytics"
	"github.com/ittrail/sitebin.io/internal/provenance"
	"github.com/ittrail/sitebin.io/internal/store"
)

// What a start is refused for, warned about and promised.

type abCheckAnswer struct {
	OK       bool       `json:"ok"`
	Refusals []abNotice `json:"refusals"`
	Warnings []abNotice `json:"warnings"`
	Forecast *struct {
		VisitorsPerDay float64  `json:"visitors_per_day"`
		Rate           float64  `json:"rate"`
		Weeks          int      `json:"weeks"`
		Detectable     *float64 `json:"detectable"`
	} `json:"forecast"`
}

func codesOf(ns []abNotice) []string {
	out := []string{}
	for _, n := range ns {
		out = append(out, n.Code)
	}
	return out
}

// textOf is the text beside code, "" when there is none.
func textOf(ns []abNotice, code string) string {
	for _, n := range ns {
		if n.Code == code {
			return n.Text
		}
	}
	return ""
}

// check asks what a start would say. Both passwords go along, for an instance
// without accounts.
func (p *abPair) check(t *testing.T, as abCaller, more map[string]any) abCheckAnswer {
	t.Helper()
	body := p.startBody(map[string]any{"password": p.pwB, "check": true})
	maps.Copy(body, more)
	w := p.testCall(t, as, "POST", p.editA, "", body)
	var out abCheckAnswer
	decodeInto(t, w, &out)
	if out.Refusals == nil || out.Warnings == nil || out.OK != (len(out.Refusals) == 0) {
		t.Errorf("the answer contradicts itself: %s", w.Body)
	}
	for _, n := range slices.Concat(out.Refusals, out.Warnings) {
		if n.Text == "" || strings.Contains(n.Text, "%!") {
			t.Errorf("no text for %q: %q", n.Code, n.Text)
		}
	}
	return out
}

func TestWhatRefusesAStart(t *testing.T) {
	no := false
	onA := func(fn func(*store.Meta)) func(*testing.T, *abPair) {
		return func(t *testing.T, p *abPair) { editMeta(t, p.env, p.a, fn) }
	}
	onB := func(fn func(*store.Meta)) func(*testing.T, *abPair) {
		return func(t *testing.T, p *abPair) { editMeta(t, p.env, p.b, fn) }
	}
	past := time.Now().Add(-time.Hour)
	for name, c := range map[string]struct {
		accounts bool
		set      func(t *testing.T, p *abPair)
		more     map[string]any
		want     []string
	}{
		"nothing":                            {false, nil, nil, nil},
		"nothing, with accounts":             {true, nil, nil, nil},
		"the plan has no tests":              {true, onA(func(m *store.Meta) { m.QuotaABTests = &no }), nil, []string{"plan"}},
		"the plan has no analytics":          {true, onA(func(m *store.Meta) { m.QuotaAnalytics = &no }), nil, []string{"plan"}},
		"the plan has neither":               {true, onA(func(m *store.Meta) { m.QuotaABTests, m.QuotaAnalytics = &no, &no }), nil, []string{"plan"}},
		"the other site's plan has no tests": {true, onB(func(m *store.Meta) { m.QuotaABTests = &no }), nil, nil},
		"analytics is off":                   {false, onA(func(m *store.Meta) { m.Analytics = nil }), nil, []string{"analytics"}},
		"the site is protected":              {false, onA(func(m *store.Meta) { m.ViewPasswordProtected = true }), nil, []string{"password"}},
		"the other site is protected":        {false, onB(func(m *store.Meta) { m.ViewPasswordProtected = true }), nil, []string{"password"}},
		"the site is an app":                 {false, onA(func(m *store.Meta) { m.Mode = store.ModeContainer }), nil, []string{"type"}},
		"the other site shows files":         {false, onB(func(m *store.Meta) { m.Mode = store.ModeViewer }), nil, []string{"type"}},
		"the other site is locked":           {false, onB(func(m *store.Meta) { m.Locked = &store.SiteLock{By: store.LockByAdmin} }), nil, []string{"locked"}},
		"the other site has expired":         {false, onB(func(m *store.Meta) { m.ExpiresAt = &past }), nil, []string{"expired"}},
		"the site is closed to visitors":     {false, onA(func(m *store.Meta) { m.Closed = &past }), nil, []string{"closed"}},
		"the other site is closed":           {false, onB(func(m *store.Meta) { m.Closed = &past }), nil, []string{"closed"}},
		"the other site is a closed app": {false, onB(func(m *store.Meta) { m.Closed, m.Mode = &past, store.ModeContainer }), nil,
			[]string{"type"}},
		"the other site's visitors are warned": {false, func(t *testing.T, p *abPair) {
			onB(func(m *store.Meta) { m.VisitorWarning = &past })(t, p)
			if err := p.st.SetTrusted(p.b, false); err != nil {
				t.Fatal(err)
			}
		}, nil, []string{"warning"}},
		"the other site is trusted, so nobody is warned": {false, onB(func(m *store.Meta) { m.VisitorWarning = &past }), nil, nil},
		"the owners differ": {true, onB(func(m *store.Meta) { m.OwnerAccountID = "acct-3" }), nil, []string{"owner"}},
		"nobody owns the two": {true, func(t *testing.T, p *abPair) {
			onA(func(m *store.Meta) { m.OwnerAccountID = "" })(t, p)
			onB(func(m *store.Meta) { m.OwnerAccountID = "" })(t, p)
		}, nil, []string{"owner"}},
		"the site is not trusted": {true, func(t *testing.T, p *abPair) {
			if err := p.st.SetTrusted(p.a, false); err != nil {
				t.Fatal(err)
			}
		}, nil, []string{"trust"}},
		"the other site is not trusted": {true, func(t *testing.T, p *abPair) {
			if err := p.st.SetTrusted(p.b, false); err != nil {
				t.Fatal(err)
			}
		}, nil, []string{"trust"}},
		"the other site has no start page": {false, func(t *testing.T, p *abPair) { removeFiles(t, p.b, "index.html") }, nil, []string{"start"}},
		"the other site is empty":          {false, func(t *testing.T, p *abPair) { removeFiles(t, p.b, ".") }, nil, []string{"start"}},
		"the site runs a test":             {false, func(t *testing.T, p *abPair) { startAB(t, p.env, p.a, p.ownedSite(t, "", abFiles("c"))) }, nil, []string{"running"}},
		"the site is in another's test": {false, func(t *testing.T, p *abPair) { startAB(t, p.env, p.ownedSite(t, "", abFiles("c")), p.a) }, nil,
			[]string{"running"}},
		"the other site runs a test": {false, func(t *testing.T, p *abPair) { startAB(t, p.env, p.b, p.ownedSite(t, "", abFiles("c"))) }, nil, []string{"running"}},
		"the other site is in another's test": {false, func(t *testing.T, p *abPair) { startAB(t, p.env, p.ownedSite(t, "", abFiles("c")), p.b) }, nil,
			[]string{"running"}},
		"a goal without a value": {false, nil, map[string]any{"goal": map[string]any{"type": "event", "name": "x"}}, []string{"goal"}},
		"a goal without a name":  {false, nil, map[string]any{"goal": map[string]any{"type": "event", "value": "x"}}, []string{"goal"}},
		"a goal of another type": {false, nil, map[string]any{"goal": map[string]any{"type": "click", "value": "x", "name": "x"}}, []string{"goal"}},
		"a path that is none":    {false, nil, map[string]any{"goal": map[string]any{"type": "path", "value": "thanks", "name": "x"}}, []string{"goal"}},
		"no goal":                {false, nil, map[string]any{"goal": nil}, []string{"goal"}},
		"a goal nobody saved":    {false, nil, map[string]any{"goal": map[string]any{"id": "gone"}}, []string{"goal"}},
		"a share of 30":          {false, nil, map[string]any{"share": 30}, []string{"share"}},
		"a share of nothing":     {false, nil, map[string]any{"share": 0}, []string{"share"}},
		"a share of everybody":   {false, nil, map[string]any{"share": 100}, []string{"share"}},
		"several things, and each": {false, func(t *testing.T, p *abPair) {
			onA(func(m *store.Meta) { m.Analytics, m.ViewPasswordProtected = nil, true })(t, p)
			onB(func(m *store.Meta) { m.ExpiresAt = &past })(t, p)
			removeFiles(t, p.b, "index.html")
		}, map[string]any{"share": 5}, []string{"password", "analytics", "expired", "start", "share"}},
	} {
		t.Run(name, func(t *testing.T) {
			var p *abPair
			if c.accounts {
				p, _ = abAccounts(t)
			} else {
				p = newABPair(t, nil)
			}
			as := withPassword(p.pwA)
			if c.set != nil {
				c.set(t, p)
			}
			p.reload(t)
			before := p.a.Meta.Test
			got := p.check(t, as, c.more)
			if !slices.Equal(codesOf(got.Refusals), slices.Concat([]string{}, c.want)) {
				t.Errorf("refused for %v, want %v", got.Refusals, c.want)
			}
			if len(c.want) > 0 && (len(got.Warnings) > 0 || got.Forecast != nil) {
				t.Errorf("a start that is refused has warnings or a forecast: %+v", got)
			}

			body := p.startBody(map[string]any{"password": p.pwB})
			maps.Copy(body, c.more)
			w := p.testCall(t, as, "POST", p.editA, "", body)
			if len(c.want) == 0 {
				wantStatus(t, "the start", w, 200)
				return
			}
			wantStatus(t, "the start", w, 409)
			var refused struct {
				Error    string     `json:"error"`
				Refusals []abNotice `json:"refusals"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &refused); err != nil || refused.Error == "" || !slices.Equal(refused.Refusals, got.Refusals) {
				t.Errorf("the start says %s, the check %v", w.Body, got.Refusals)
			}
			if p.reload(t); !samePointee(before, p.a.Meta.Test) {
				t.Errorf("a refused start wrote %+v", p.a.Meta.Test)
			}
		})
	}
}

func samePointee(a, b *store.Test) bool {
	return a == nil && b == nil || a != nil && b != nil && a.ID == b.ID
}

func TestASiteIsNotTestedAgainstItself(t *testing.T) {
	p := newABPair(t, nil)
	got := p.check(t, withPassword(p.pwA), map[string]any{"site": p.editA, "password": p.pwA})
	if want := []string{"same"}; !slices.Equal(codesOf(got.Refusals), want) {
		t.Errorf("%v, want %v", got.Refusals, want)
	}
}

// Where sites are served below the server's own address, only a domain is an
// address a test can run at.
func TestATestNeedsAnAddress(t *testing.T) {
	p := newABPair(t, map[string]string{"SITEBIN_VIEW_ACCESS": "path"})
	as := withPassword(p.pwA)
	if got := codesOf(p.check(t, as, nil).Refusals); !slices.Equal(got, []string{"address"}) {
		t.Errorf("%v, want address", got)
	}
	if got := p.answer(t, as, p.editA); got.Available || got.Reason != "address" {
		t.Errorf("%+v", got)
	}
	editMeta(t, p.env, p.a, func(m *store.Meta) { m.CustomDomains = []string{"example.com"} })
	if got := p.check(t, as, nil); !got.OK {
		t.Errorf("with a domain: %v", got.Refusals)
	}
}

func TestTheInstanceCollectsNoStatistics(t *testing.T) {
	p := newABPair(t, map[string]string{"SITEBIN_ANALYTICS": "false"})
	if got := codesOf(p.check(t, withPassword(p.pwA), nil).Refusals); !slices.Equal(got, []string{"instance"}) {
		t.Errorf("%v, want instance", got)
	}
}

// A saved goal is named by its id; what is stored is the goal, so that it can
// be deleted during the test. Without a share both versions get half.
func TestStartWithASavedGoal(t *testing.T) {
	p := newABPair(t, nil)
	saved := store.AnalyticsGoal{ID: "g1", Name: "Signed up", Type: "event", Value: "signup"}
	collecting(t, p.env, p.a, store.Analytics{Goals: []store.AnalyticsGoal{saved}})
	body := p.startBody(map[string]any{"password": p.pwB, "goal": map[string]any{"id": "g1"}})
	delete(body, "share")
	var got abAnswer
	decodeInto(t, p.testCall(t, withPassword(p.pwA), "POST", p.editA, "", body), &got)
	if got.Test.Goal != saved || got.Test.Versions[0].Share != 50 || got.Test.Versions[1].Share != 50 {
		t.Errorf("started %+v", got.Test)
	}
}

const formKeyA, formKeyB = "aaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbb"

func TestWhatAStartWarnsAbout(t *testing.T) {
	page := func(head, body string) string {
		return "<!doctype html><html><head><title>x</title>" + head + "</head><body>" + body + "</body></html>"
	}
	form := func(key string) string {
		return `<form method="post" action="/_sitebin/forms/` + key + `"></form>`
	}
	files := func(b bool, fs map[string]string) func(*testing.T, *abPair) {
		return func(t *testing.T, p *abPair) {
			site := p.a
			if b {
				site = p.b
			}
			saveFiles(t, p.env, site, fs)
		}
	}
	inB := func(fs map[string]string) func(*testing.T, *abPair) { return files(true, fs) }
	metaA := func(fn func(*store.Meta)) func(*testing.T, *abPair) {
		return func(t *testing.T, p *abPair) { editMeta(t, p.env, p.a, fn) }
	}
	domain := func(host string) func(*testing.T, *abPair) {
		return func(t *testing.T, p *abPair) {
			editMeta(t, p.env, p.a, func(m *store.Meta) { m.CustomDomains = append(m.CustomDomains, host) })
		}
	}
	both := func(fns ...func(*testing.T, *abPair)) func(*testing.T, *abPair) {
		return func(t *testing.T, p *abPair) {
			for _, fn := range fns {
				fn(t, p)
			}
		}
	}
	path := func(v string) map[string]any {
		return map[string]any{"goal": map[string]any{"type": "path", "value": v, "name": "Thank-you page"}}
	}
	const worker = `if ("serviceWorker" in navigator) { navigator.serviceWorker.register("/sw.js"); }`
	for name, c := range map[string]struct {
		set  func(*testing.T, *abPair)
		more map[string]any
		want string // "" for no warning
		says string // part of its text
	}{
		"nothing": {},

		"the goal's page is nowhere": {nil, path("/thanks.html"), "goal_page_missing", "Neither of the two sites has a page /thanks.html"},
		"the goal's page is on the site alone": {files(false, map[string]string{"thanks.html": "x"}), path("/thanks.html"),
			"goal_page_missing", "The other site has no page /thanks.html"},
		"the goal's page is on the site alone, below its mount": {both(domain("example.org/shop"), files(false, map[string]string{"thanks.html": "x"})), path("/shop/thanks.html"),
			"goal_page_missing", "The other site has no page /shop/thanks.html"},
		"the site is a single-page app and has every page": {func(t *testing.T, p *abPair) { singlePage(t, p.env, p.a) }, path("/thanks"),
			"goal_page_missing", "The other site has no page /thanks"},
		"a pattern matches a file of the site alone": {files(false, map[string]string{"order/done.html": "x"}), path("/order/*"),
			"goal_page_missing", "The other site has no page /order/*"},
		"the goal's page is there":               {nil, path("/about.html"), "", ""},
		"the goal's folder is there":             {nil, path("/docs/"), "", ""},
		"the goal's page is the start page":      {nil, path("/"), "", ""},
		"a pattern matches nothing":              {nil, path("/order/*"), "goal_page_missing", "Neither of the two sites has a page /order/*"},
		"a pattern matches a file":               {nil, path("/ab*"), "", ""},
		"a pattern matches a folder":             {nil, path("/d*s/"), "", ""},
		"the goal's page of a single-page app":   {func(t *testing.T, p *abPair) { singlePage(t, p.env, p.b) }, path("/thanks"), "", ""},
		"the goal's page below the site's mount": {domain("example.org/shop"), path("/shop/about.html"), "", ""},
		"a goal that is an event":                {nil, nil, "", ""},

		"a form the site does not have": {inB(map[string]string{"contact.html": page("", form(formKeyB))}), nil, "form_key", "contact.html"},
		"a form in a script":            {inB(map[string]string{"js/app.js": `fetch("/_sitebin/forms/` + formKeyB + `",{method:"POST"})`}), nil, "form_key", "js/app.js"},
		"a form both have": {both(metaA(func(m *store.Meta) { m.Forms = []store.Form{{Key: formKeyA}} }), inB(map[string]string{"contact.html": page("", form(formKeyA))})),
			nil, "", ""},
		"a form's key in a text file": {inB(map[string]string{"notes.txt": form(formKeyB)}), nil, "", ""},

		"no script where the site counts by script": {metaA(func(m *store.Meta) { m.Analytics.Mode = "script" }), nil, "script_missing", ""},
		"the script is there": {both(metaA(func(m *store.Meta) { m.Analytics.Mode = "script" }),
			inB(map[string]string{"index.html": page(`<script defer src="/_sitebin/analytics.js"></script>`, "")})), nil, "", ""},
		"the script is there, below a mount": {both(metaA(func(m *store.Meta) { m.Analytics.Mode = "script" }),
			inB(map[string]string{"index.html": page(`<script defer src="/shop/_sitebin/analytics.js"></script>`, "")})), nil, "", ""},
		"the script is commented out": {both(metaA(func(m *store.Meta) { m.Analytics.Mode = "script" }),
			inB(map[string]string{"index.html": page(`<!-- <script defer src="/_sitebin/analytics.js"></script> -->`, "")})), nil, "script_missing", ""},

		"the draft asks not to be listed":       {inB(map[string]string{"index.html": page(`<META NAME="Robots" content="NoIndex, follow">`, "")}), nil, "noindex", ""},
		"a robot is asked not to list it":       {inB(map[string]string{"index.html": page(`<meta name="googlebot" content="none">`, "")}), nil, "noindex", ""},
		"the draft may be listed":               {inB(map[string]string{"index.html": page(`<meta name="robots" content="index, follow">`, "")}), nil, "", ""},
		"noindex on another page":               {inB(map[string]string{"about.html": page(`<meta name="robots" content="noindex">`, "")}), nil, "", ""},
		"canonical to another site":             {inB(map[string]string{"index.html": page(`<link rel="canonical" href="https://other.test/">`, "")}), nil, "canonical", "https://other.test/"},
		"canonical to the site":                 {both(domain("example.com"), inB(map[string]string{"index.html": page(`<link rel="canonical" href="https://Example.com/">`, "")})), nil, "", ""},
		"canonical within the site":             {inB(map[string]string{"index.html": page(`<link rel="canonical" href="/">`, "")}), nil, "", ""},
		"canonical to the site below its mount": {both(domain("example.org/shop"), inB(map[string]string{"index.html": page(`<link rel="canonical" href="https://example.org/shop">`, "")})), nil, "", ""},
		"canonical to a neighbour of the mount": {both(domain("example.org/shop"), inB(map[string]string{"index.html": page(`<link rel="canonical" href="https://example.org/shopping/">`, "")})), nil, "canonical", "shopping"},
		"another link that names another site":  {inB(map[string]string{"index.html": page(`<link rel="icon" href="https://other.test/x.png">`, "")}), nil, "", ""},

		"the other site has a service worker": {inB(map[string]string{"js/main.js": worker}), nil, "service_worker", "js/main.js"},
		"the site has a service worker":       {files(false, map[string]string{"index.html": page("<script>"+worker+"</script>", "")}), nil, "service_worker", "index.html"},
		"a service worker is only spoken of":  {inB(map[string]string{"about.html": page("", "Your browser's serviceWorker is not used here.")}), nil, "", ""},

		"browsers keep files for a day":  {metaA(func(m *store.Meta) { m.Cache = store.CacheDay }), nil, "cache", "a day"},
		"browsers keep files for a week": {metaA(func(m *store.Meta) { m.Cache = store.CacheWeek }), nil, "cache", "a week"},
		"browsers keep some files for a year": {metaA(func(m *store.Meta) {
			m.CacheRules = []store.CacheRule{{Pattern: "*.html", Cache: store.CacheImmutable}}
		}), nil, "cache", "a year"},
		"browsers decide themselves":      {metaA(func(m *store.Meta) { m.Cache = store.CacheOff }), nil, "cache", ""},
		"browsers keep files for an hour": {metaA(func(m *store.Meta) { m.Cache = store.CacheHour }), nil, "", ""},
		"browsers always ask":             {metaA(func(m *store.Meta) { m.Cache = store.CacheRevalidate }), nil, "", ""},
		"the other site's files may be kept": {func(t *testing.T, p *abPair) {
			editMeta(t, p.env, p.b, func(m *store.Meta) { m.Cache = store.CacheYear })
		}, nil, "", ""},

		"the other site has a domain": {func(t *testing.T, p *abPair) {
			editMeta(t, p.env, p.b, func(m *store.Meta) { m.CustomDomains = []string{"draft.test"} })
		}, nil, "own_domain", "draft.test"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newABPair(t, nil)
			if c.set != nil {
				c.set(t, p)
			}
			want := []string{}
			if c.want != "" {
				want = append(want, c.want)
			}
			got := p.check(t, withPassword(p.pwA), c.more)
			if !got.OK || !slices.Equal(codesOf(got.Warnings), want) {
				t.Fatalf("got %+v, want the warnings %v", got, want)
			}
			if text := textOf(got.Warnings, c.want); !strings.Contains(text, c.says) {
				t.Errorf("the text %q does not say %q", text, c.says)
			}
			// A warning never stands in the way, and the start repeats it.
			body := p.startBody(map[string]any{"password": p.pwB})
			maps.Copy(body, c.more)
			var started abAnswer
			decodeInto(t, p.testCall(t, withPassword(p.pwA), "POST", p.editA, "", body), &started)
			if started.Test == nil || !slices.Equal(started.Warnings, got.Warnings) {
				t.Errorf("the start warns %v, the check %v", started.Warnings, got.Warnings)
			}
		})
	}
}

// Whoever can change the other site changes what this site's visitors see.
// Its owner is told who that is; who else may start a test, that there is
// somebody.
func TestAStartNamesWhoElseCanChangeTheOtherSite(t *testing.T) {
	p, _ := abAccounts(t)
	past := time.Now().Add(-time.Hour)
	shareWith(t, p.env, p.a.ViewID, store.SiteAdmin{Account: "acct-2"})
	if got := p.check(t, withToken("sbp_owner"), nil); len(got.Warnings) != 0 {
		t.Errorf("nobody else can change it: %v", got.Warnings)
	}
	shareWith(t, p.env, p.b.ViewID, store.SiteAdmin{Account: "acct-2"}, store.SiteAdmin{Account: "acct-3", Until: &past})
	owner := p.check(t, withToken("sbp_owner"), nil)
	if text := textOf(owner.Warnings, "shared"); !strings.Contains(text, "admin@example.com") || strings.Contains(text, "acct-") {
		t.Errorf("the owner is told %q", text)
	}
	if got := p.check(t, withToken("sbp_admin"), nil); len(got.Warnings) != 0 {
		t.Errorf("the one admin there is was told of themselves: %v", got.Warnings)
	}
	if text := textOf(p.check(t, withPassword(p.pwA), nil).Warnings, "shared"); text == "" || strings.Contains(text, "@") {
		t.Errorf("a holder of the passwords is told %q", text)
	}
}

func TestAStartCheckChangesNothing(t *testing.T) {
	p := newABPair(t, nil)
	saveFiles(t, p.env, p.b, map[string]string{"contact.html": `<form action="/_sitebin/forms/` + formKeyB + `">`})
	state := func() (out []string) {
		for _, site := range []*store.Site{p.a, p.b} {
			for _, name := range []string{"meta.json", provenance.FileName} {
				b, err := os.ReadFile(filepath.Join(site.Dir(), name))
				if err != nil {
					t.Fatal(err)
				}
				out = append(out, string(b))
			}
		}
		return out
	}
	before := state()
	if got := p.check(t, withPassword(p.pwA), nil); !got.OK || len(got.Warnings) == 0 {
		t.Fatalf("%+v", got)
	}
	if got := p.check(t, withPassword(p.pwA), map[string]any{"share": 1}); got.OK {
		t.Fatalf("%+v", got)
	}
	if after := state(); !slices.Equal(before, after) {
		t.Errorf("a check wrote:\n%s\nwas:\n%s", after, before)
	}
}

// The check reads the other site's own files only. A link, which a project
// that once ran there can leave behind, leads nowhere.
func TestAStartCheckFollowsNoLink(t *testing.T) {
	p := newABPair(t, nil)
	outside := t.TempDir()
	const telling = `<form action="/_sitebin/forms/` + formKeyB + `"></form><script>navigator.serviceWorker.register("/sw.js")</script>`
	if err := os.WriteFile(filepath.Join(outside, "secret.html"), []byte(telling), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := p.b.FilesDir()
	saveFiles(t, p.env, p.b, map[string]string{"notes.txt": telling}) // not a page, and a link does not make it one
	for link, to := range map[string]string{"page.html": filepath.Join(outside, "secret.html"), "pages": outside, "up": "../../..", "notes.html": "notes.txt"} {
		if err := os.Symlink(to, filepath.Join(dir, link)); err != nil {
			t.Skip("no links here:", err)
		}
	}
	if got := p.check(t, withPassword(p.pwA), nil); !got.OK || len(got.Warnings) != 0 {
		t.Errorf("a linked file was read: %+v", got)
	}
	// A start page that is a link out of the site is none.
	removeFiles(t, p.b, "index.html")
	if err := os.Symlink(filepath.Join(outside, "secret.html"), filepath.Join(dir, "index.html")); err != nil {
		t.Fatal(err)
	}
	if got := p.check(t, withPassword(p.pwA), nil); got.OK || len(got.Warnings) != 0 {
		t.Errorf("a start page outside the site: %+v", got)
	}
}

// However large the other site is, the check reads a part of it: the first
// megabyte of a file, and 200 pages and scripts, the start page first.
func TestAStartCheckReadsAPartOfALargeSite(t *testing.T) {
	const worker = `navigator.serviceWorker.register("/sw.js")`
	form := `<form action="/_sitebin/forms/` + formKeyB + `"></form>`
	t.Run("the start page of many", func(t *testing.T) {
		p := newABPair(t, nil)
		many := map[string]string{"index.html": form, "zz.js": worker}
		for i := range 220 {
			many[fmt.Sprintf("a/%03d.js", i)] = "x"
		}
		saveFiles(t, p.env, p.b, many)
		if got := codesOf(p.check(t, withPassword(p.pwA), nil).Warnings); !slices.Equal(got, []string{"form_key"}) {
			t.Errorf("%v; want the start page's form, and nothing of the 222nd file", got)
		}
	})
	t.Run("a large file", func(t *testing.T) {
		p := newABPair(t, nil)
		pad := strings.Repeat("/", 1<<20)
		saveFiles(t, p.env, p.b, map[string]string{"big.js": pad + worker, "small.js": form + pad})
		if got := codesOf(p.check(t, withPassword(p.pwA), nil).Warnings); !slices.Equal(got, []string{"form_key"}) {
			t.Errorf("%v; want what the first megabyte holds", got)
		}
	})
}

// setting gives a limit another value until the test ends.
func setting[T any](t *testing.T, limit *T, to T) {
	t.Helper()
	was := *limit
	*limit = to
	t.Cleanup(func() { *limit = was })
}

func TestAStartCheckStopsAtItsLimits(t *testing.T) {
	t.Run("bytes of all files", func(t *testing.T) {
		p := newABPair(t, nil)
		saveFiles(t, p.env, p.b, map[string]string{"zz.js": `navigator.serviceWorker.register("/sw.js")`})
		var all int64
		for _, name := range []string{"index.html", "about.html", "docs/index.html", "zz.js"} {
			fi, err := os.Stat(filepath.Join(p.b.FilesDir(), name))
			if err != nil {
				t.Fatal(err)
			}
			all += fi.Size()
		}
		end := int64(len(`("/sw.js")`)) // what the check looks for ends before it
		setting(t, &checkBytes, all-end)
		if got := codesOf(p.check(t, withPassword(p.pwA), nil).Warnings); !slices.Equal(got, []string{"service_worker"}) {
			t.Errorf("%v; want what the last file says", got)
		}
		checkBytes--
		if got := codesOf(p.check(t, withPassword(p.pwA), nil).Warnings); len(got) != 0 {
			t.Errorf("%v; the last file was read past the limit", got)
		}
	})
	t.Run("files and folders", func(t *testing.T) {
		p := newABPair(t, nil)
		entries := -1 // the site's folder is none of them
		if err := fs.WalkDir(os.DirFS(p.b.FilesDir()), ".", func(string, fs.DirEntry, error) error { entries++; return nil }); err != nil {
			t.Fatal(err)
		}
		goal := map[string]any{"goal": map[string]any{"type": "path", "value": "/order/*", "name": "Order"}}
		setting(t, &checkEntries, entries)
		if got := codesOf(p.check(t, withPassword(p.pwA), goal).Warnings); !slices.Equal(got, []string{"goal_page_missing"}) {
			t.Errorf("%v; every file was looked at, and none is the goal's page", got)
		}
		checkEntries--
		if got := codesOf(p.check(t, withPassword(p.pwA), goal).Warnings); len(got) != 0 {
			t.Errorf("%v; the goal's page may be the file nobody looked at", got)
		}
	})
}

// A check that has no time left says what it knows, and stands in nobody's
// way. The start page is read whatever happens.
func TestAStartCheckRunsOutOfTime(t *testing.T) {
	p := newABPair(t, nil)
	saveFiles(t, p.env, p.b, map[string]string{
		"index.html": `<meta name="robots" content="noindex">`,
		"zz.js":      `navigator.serviceWorker.register("/sw.js")`,
	})
	goal := map[string]any{"goal": map[string]any{"type": "path", "value": "/order/*", "name": "Order"}}
	setting(t, &checkTime, 0)
	if got := p.check(t, withPassword(p.pwA), goal); !got.OK || !slices.Equal(codesOf(got.Warnings), []string{"noindex"}) {
		t.Errorf("%+v; want what the start page says", got)
	}
	body := p.startBody(map[string]any{"password": p.pwB})
	maps.Copy(body, goal)
	wantStatus(t, "start", p.testCall(t, withPassword(p.pwA), "POST", p.editA, "", body), 200)

	ended, end := context.WithCancel(t.Context())
	end()
	if !hasGoalPage(ended, []string{""}, p.b, siteFacts{names: []string{"a.html"}, whole: true}, "/order/*") {
		t.Error("a page nobody had the time to look for is said to be missing")
	}
}

// A site can name more forms than anybody has. Each is looked up once.
func TestManyFormAddressesCostOneLookEach(t *testing.T) {
	const letters, files = "abcdefghijklmnopqrstuvwxyz234567", 4
	p := newABPair(t, nil)
	keys := 0
	for i := range files {
		var b strings.Builder
		for b.Len() < 1<<20-40 {
			b.WriteString("/_sitebin/forms/")
			for n, at := keys, 0; at < store.FormKeyLen; at++ {
				b.WriteByte(letters[n%len(letters)])
				n /= len(letters)
			}
			b.WriteByte('\n')
			keys++
		}
		saveFiles(t, p.env, p.b, map[string]string{fmt.Sprintf("%d.js", i): b.String()})
	}
	asked, began := 0, time.Now()
	f, err := readFacts(t.Context(), p.b, func(string) bool { asked++; return true })
	took := time.Since(began)
	if err != nil || f.form != "" || asked != keys {
		t.Errorf("asked %d times about %d keys, form %q, %v", asked, keys, f.form, err)
	}
	if took > 5*time.Second {
		t.Errorf("%d keys took %v", keys, took)
	}
}

func TestAPathOfManyDomainsIsOneMount(t *testing.T) {
	site := &store.Site{Meta: store.Meta{CustomDomains: []string{"a.test/shop", "example.com", "b.test/shop", "b.test/blog", "c.test/shop"}}}
	if got := mounts(site); !slices.Equal(got, []string{"", "/shop", "/blog"}) {
		t.Errorf("%q", got)
	}
}

// Whoever leaves gets no test started behind their back, and no server that
// goes on reading for them.
func TestAStartEndsWithItsRequest(t *testing.T) {
	for name, at := range map[string]func(f *sharingFake, leave func()) (body func()){
		"before the files are read": func(_ *sharingFake, leave func()) func() { return leave },
		"after the files were read": func(f *sharingFake, leave func()) func() {
			f.onAllowed = func(id string) {
				if id == "acct-3" {
					leave()
				}
			}
			return func() {}
		},
	} {
		t.Run(name, func(t *testing.T) {
			p, f := abAccounts(t)
			shareWith(t, p.env, p.b.ViewID, store.SiteAdmin{Account: "acct-3"})
			ctx, leave := context.WithCancel(t.Context())
			w := lateCall(p, func(r *http.Request) *http.Request { return bearer(r, "sbp_owner").WithContext(ctx) }, "", p.startBody(nil), at(f, leave))
			if ctx.Err() == nil {
				t.Fatal("the caller never left")
			}
			if p.reload(t); p.a.Meta.Test != nil || p.b.Meta.TestOf != "" {
				t.Errorf("%d, and a test was started for nobody", w.Code)
			}
		})
	}
	p := newABPair(t, nil)
	ended, end := context.WithCancel(t.Context())
	end()
	if f, err := readFacts(ended, p.b, nil); err == nil || len(f.names) != 0 {
		t.Errorf("read on after the end: %+v, %v", f.names, err)
	}
}

// wantNoTurn asks for a check and for a start: both are told to come back, and
// nothing starts.
func (p *abPair) wantNoTurn(t *testing.T, what string, as abCaller, more map[string]any) {
	t.Helper()
	for _, check := range []bool{true, false} {
		body := p.startBody(map[string]any{"password": p.pwB, "check": check})
		maps.Copy(body, more)
		w := p.testCall(t, as, "POST", p.editA, "", body)
		var got struct {
			Error    string
			Refusals []abNotice
		}
		json.Unmarshal(w.Body.Bytes(), &got)
		if w.Code != 409 || w.Header().Get("Retry-After") == "" || got.Error == "" || got.Refusals != nil {
			t.Errorf("%s, check %v: %d %v %s", what, check, w.Code, w.Header(), w.Body)
		}
	}
	if p.reload(t); p.a.Meta.Test != nil || p.b.Meta.TestOf != "" {
		t.Errorf("%s: a test was started", what)
	}
}

// takeTurn takes a turn as somebody else's check would.
func (p *abPair) takeTurn(t *testing.T, keys ...string) (leave func()) {
	t.Helper()
	ctx, stop := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer stop()
	leave, ok := p.api.checks.take(ctx, keys...)
	if !ok {
		t.Fatal("no turn for", keys)
	}
	return leave
}

// A check reads megabytes, so few run at once. Whoever gets no turn is told
// to come back.
func TestFewStartChecksRunAtOnce(t *testing.T) {
	setting(t, &checkWait, 50*time.Millisecond)
	p := newABPair(t, nil)
	ask := func(check bool) *httptest.ResponseRecorder {
		return p.testCall(t, withPassword(p.pwA), "POST", p.editA, "", p.startBody(map[string]any{"password": p.pwB, "check": check}))
	}
	var others []func()
	for i := range checkSlots {
		others = append(others, p.takeTurn(t, fmt.Sprint("somebody else ", i)))
	}
	p.wantNoTurn(t, "while other sites are being checked", withPassword(p.pwA), nil)
	others[0]()
	for range 3 { // each gives its turn back
		wantStatus(t, "a check with one turn free", ask(true), 200)
	}
	wantStatus(t, "a start with one turn free", ask(false), 200)
}

func TestAStartCheckWaitsForItsTurn(t *testing.T) {
	p := newABPair(t, nil)
	var leave func()
	for i := range checkSlots {
		leave = p.takeTurn(t, fmt.Sprint("somebody else ", i))
	}
	time.AfterFunc(100*time.Millisecond, leave)
	if got := p.check(t, withPassword(p.pwA), nil); !got.OK {
		t.Errorf("%+v", got)
	}
}

// One owner has one turn, however many sites they have and whoever asks for
// them. A second request is refused at once: waiting, it would take a place
// in the line from somebody else.
func TestOneOwnerTakesOneTurn(t *testing.T) {
	setting(t, &checkWait, time.Minute)
	at := func(as abCaller, address string) abCaller {
		return func(r *http.Request) *http.Request {
			r.Header.Set("X-Forwarded-For", address)
			return as(r)
		}
	}
	atOnce := func(t *testing.T, what string, do func()) {
		t.Helper()
		began := time.Now()
		if do(); time.Since(began) > 20*time.Second {
			t.Errorf("%s: answered after %v", what, time.Since(began))
		}
	}
	t.Run("with accounts", func(t *testing.T) {
		p, f := abAccounts(t)
		for _, site := range []*store.Site{p.a, p.b} {
			shareWith(t, p.env, site.ViewID, store.SiteAdmin{Account: "acct-2"})
		}
		theirs := p.abPair(t)
		for _, site := range []*store.Site{theirs.a, theirs.b} {
			editMeta(t, p.env, site, func(m *store.Meta) { m.OwnerAccountID = "acct-3" })
			f.owned["acct-3"] = append(f.owned["acct-3"], site.ViewID)
		}
		third := p.ownedSite(t, "acct-1", abFiles("z")) // acct-1's own check, of another site
		leave := p.takeTurn(t, checkKeys(httptest.NewRequest("POST", "/", nil), third)...)
		atOnce(t, "acct-1", func() {
			p.wantNoTurn(t, "the owner's second", at(withToken("sbp_owner"), "192.0.2.10"), nil)
			p.wantNoTurn(t, "an admin's, of the same owner's site", at(withToken("sbp_admin"), "192.0.2.11"), nil)
		})
		if got := theirs.check(t, withToken("sbp_other"), nil); !got.OK {
			t.Errorf("another owner: %+v", got)
		}
		leave()
		if got := p.check(t, withToken("sbp_owner"), nil); !got.OK {
			t.Errorf("once the first is done: %+v", got)
		}
	})
	t.Run("without accounts", func(t *testing.T) {
		p := newABPair(t, nil)
		third := p.ownedSite(t, "", abFiles("z"))
		from := httptest.NewRequest("POST", "/", nil)
		from.Header.Set("X-Forwarded-For", "2001:db8:1:2::10")
		leave := p.takeTurn(t, checkKeys(from, third)...)
		atOnce(t, "the same network", func() {
			p.wantNoTurn(t, "a second from the same network", at(withPassword(p.pwA), "2001:db8:1:2::99"), nil)
		})
		if got := p.check(t, at(withPassword(p.pwA), "2001:db8:1:3::10"), nil); !got.OK {
			t.Errorf("another network: %+v", got)
		}
		leave()
		leave = p.takeTurn(t, checkKeys(from, p.a)...)
		atOnce(t, "the same site", func() {
			p.wantNoTurn(t, "a second for the same site", at(withPassword(p.pwA), "2001:db8:1:3::10"), nil)
		})
		leave()
	})
}

// Whoever waits is served in the order they came, also before somebody who
// comes at the very moment a turn is free. Who gives up loses the place.
func TestStartChecksTakeTheirTurnsInOrder(t *testing.T) {
	c := newCheckTurns()
	inLine := func() int {
		c.mu.Lock()
		defer c.mu.Unlock()
		return len(c.waiting)
	}
	got := make(chan string, 10)
	turns := map[string]func(){}
	var mu sync.Mutex
	wait := func(ctx context.Context, who string) {
		t.Helper()
		before := inLine()
		go func() {
			leave, ok := c.take(ctx, who)
			if !ok {
				got <- who + " gave up"
				return
			}
			mu.Lock()
			turns[who] = leave
			mu.Unlock()
			got <- who
		}()
		for deadline := time.Now().Add(10 * time.Second); inLine() == before && len(got) == 0; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal(who, "never came")
			}
		}
	}
	next := func(want string) {
		t.Helper()
		select {
		case who := <-got:
			if who != want {
				t.Fatalf("%s, want %s", who, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("nobody, want %s", want)
		}
	}
	done := func(who string) {
		mu.Lock()
		defer mu.Unlock()
		turns[who]()
	}
	for i := range checkSlots {
		wait(t.Context(), fmt.Sprint("first ", i))
		next(fmt.Sprint("first ", i))
	}
	if checkWait <= checkTime {
		t.Errorf("the next in line waits %v and a check may take %v: it can miss its turn", checkWait, checkTime)
	}
	impatient, giveUp := context.WithCancel(t.Context())
	wait(t.Context(), "second")
	wait(impatient, "third")
	wait(t.Context(), "fourth")
	giveUp()
	next("third gave up")
	wait(t.Context(), "third") // back, and last now
	done("first 0")
	if _, ok := c.take(impatient, "first 0"); ok { // the turn is second's already
		t.Fatal("somebody who came later went first")
	}
	next("second")
	done("second")
	next("fourth")
	done("first 1")
	next("third")
	done("third")
	done("fourth")
	if len(c.waiting) != 0 || c.running != 0 || len(c.in) != 0 {
		t.Errorf("left behind: %d waiting, %d running, %v", len(c.waiting), c.running, c.in)
	}
}

// onLog runs do for every line that is logged.
type onLog func(line string)

func (f onLog) Write(b []byte) (int, error) { f(string(b)); return len(b), nil }

// The forecast reads the site's own statistics, which can take longer than all
// files. Nobody has to wait for that.
func TestTheForecastTakesNoTurn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a folder in a file's place has the size 0 there, and reads as an empty file")
	}
	now := time.Now()
	p := newABPair(t, nil)
	seedAnalytics(t, p.a, dateOf(daysAgo(now, 20, 0, 0)), pageView(daysAgo(now, 20, 8, 0), "x", "/"))
	if err := os.MkdirAll(analytics.DayFile(p.a.Dir(), dateOf(daysAgo(now, 2, 0, 0))), 0o755); err != nil { // a folder in a day's place
		t.Fatal(err)
	}
	asked := 0
	p.api.log = slog.New(slog.NewTextHandler(onLog(func(line string) {
		if !strings.Contains(line, "forecast") {
			return
		}
		asked++
		if c := p.api.checks; c.running != 0 || len(c.in) != 0 {
			t.Errorf("while the statistics are read: %d turns taken, by %v", c.running, c.in)
		}
	}), nil))
	if got := p.check(t, withPassword(p.pwA), nil); !got.OK || got.Forecast != nil {
		t.Errorf("%+v", got)
	}
	if asked != 1 {
		t.Errorf("the statistics were found broken %d times, want once", asked)
	}
}

// ---- the forecast ----

// The statistics of a busy site take a while to read. The answer comes without
// a forecast then, and nobody goes on reading for a client that has left.
func TestTheForecastEnds(t *testing.T) {
	now := time.Now()
	statistics := func(t *testing.T, p *abPair) {
		t.Helper()
		for d := 1; d <= 28; d++ {
			at := daysAgo(now, d, 8, 0)
			seedAnalytics(t, p.a, dateOf(at), pageView(at, "x", "/"), event(at, "x", "sitebin:form", nil))
		}
	}
	t.Run("after its time", func(t *testing.T) {
		p := newABPair(t, nil)
		statistics(t, p)
		saveFiles(t, p.env, p.b, map[string]string{"index.html": `<meta name="robots" content="noindex">`})
		if got := p.check(t, withPassword(p.pwA), nil); got.Forecast == nil {
			t.Fatal("no forecast with time enough")
		}
		setting(t, &forecastTime, 0)
		logs := captureLog(p.env)
		if got := p.check(t, withPassword(p.pwA), nil); !got.OK || got.Forecast != nil || !slices.Equal(codesOf(got.Warnings), []string{"noindex"}) {
			t.Errorf("%+v; want the warnings and no forecast", got)
		}
		if text := logs.String(); strings.Contains(text, "level=ERROR") || !strings.Contains(text, "no forecast") {
			t.Errorf("the log: %s", text)
		}
	})
	// Whoever reads the 28 days begins with the day before them, and leaves a
	// summary of it behind.
	for _, stays := range []bool{true, false} {
		t.Run(fmt.Sprint("with its request, client stays ", stays), func(t *testing.T) {
			p, f := abAccounts(t)
			statistics(t, p)
			before := daysAgo(now, 29, 8, 0)
			seedAnalytics(t, p.a, dateOf(before), pageView(before, "x", "/"))
			shareWith(t, p.env, p.b.ViewID, store.SiteAdmin{Account: "acct-3"})
			ctx, leave := context.WithCancel(t.Context())
			defer leave()
			f.onAllowed = func(id string) { // asked for the last warning
				if id == "acct-3" && !stays {
					leave()
				}
			}
			as := func(r *http.Request) *http.Request { return bearer(r, "sbp_owner").WithContext(ctx) }
			p.testCall(t, as, "POST", p.editA, "", p.startBody(map[string]any{"check": true}))
			left, err := filepath.Glob(filepath.Join(filepath.Dir(analytics.DayFile(p.a.Dir(), dateOf(before))), "*.sum.json"))
			if read := len(left) != 0; err != nil || read != stays {
				t.Errorf("the statistics were read: %v (%v, %v)", read, left, err)
			}
		})
	}
}

func TestTheForecast(t *testing.T) {
	now := time.Now()
	// visitors seeds n visitors on each of the days 1 to days, converted of
	// them with the goal.
	visitors := func(t *testing.T, p *abPair, days, n, converted int) {
		for d := 1; d <= days; d++ {
			var recs []analytics.Record
			for i := range n {
				at := daysAgo(now, d, 8, 0).Add(time.Duration(i) * time.Second)
				id := fmt.Sprintf("%d-%d", d, i)
				recs = append(recs, pageView(at, id, "/"))
				if i < converted {
					recs = append(recs, event(at, id, "sitebin:form", nil))
				}
			}
			seedAnalytics(t, p.a, dateOf(daysAgo(now, d, 0, 0)), recs...)
		}
	}
	forecast := func(t *testing.T, p *abPair, share int) abCheckAnswer {
		return p.check(t, withPassword(p.pwA), map[string]any{"share": share})
	}
	t.Run("28 days", func(t *testing.T) {
		p := newABPair(t, nil)
		visitors(t, p, 35, 50, 5) // the oldest week is not looked at
		seedAnalytics(t, p.a, dateOf(now), pageView(now, "today", "/"))
		editMeta(t, p.env, p.a, func(m *store.Meta) {}) // no change
		f := forecast(t, p, 20).Forecast
		want, ok := abtest.Detectable(0.1, 50*56-50*56/5, 50*56/5)
		if f == nil || !ok || !close64(f.VisitorsPerDay, 50) || !close64(f.Rate, 0.1) || f.Weeks != 8 || f.Detectable == nil || !close64(*f.Detectable, want) {
			t.Fatalf("%+v, want 50 a day at 0.1 and %v", f, want)
		}
	})
	t.Run("a site that is ten days old", func(t *testing.T) {
		p := newABPair(t, nil)
		visitors(t, p, 10, 20, 2)
		if f := forecast(t, p, 50).Forecast; f == nil || !close64(f.VisitorsPerDay, 20) || !close64(f.Rate, 0.1) {
			t.Errorf("%+v, want 20 visitors a day over the ten days there are", f)
		}
	})
	t.Run("six days say nothing", func(t *testing.T) {
		p := newABPair(t, nil)
		visitors(t, p, 6, 20, 2)
		if f := forecast(t, p, 50).Forecast; f != nil {
			t.Errorf("%+v", f)
		}
	})
	t.Run("no visitors", func(t *testing.T) {
		if f := forecast(t, newABPair(t, nil), 50).Forecast; f != nil {
			t.Errorf("%+v", f)
		}
	})
	// 8 weeks at 5 a day are 280 visitors, 28 of them for version B at 10
	// percent: fewer than a comparison needs, whatever the versions do.
	t.Run("too few for one version", func(t *testing.T) {
		p := newABPair(t, nil)
		visitors(t, p, 28, 5, 1)
		f := forecast(t, p, 10).Forecast
		if f == nil || f.Detectable != nil || !close64(f.VisitorsPerDay, 5) {
			t.Errorf("%+v, want the visitors and no promise", f)
		}
		if f := forecast(t, p, 50).Forecast; f == nil || f.Detectable == nil {
			t.Errorf("half of them are enough: %+v", f)
		}
	})
}
