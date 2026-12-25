package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/abtest"
	"github.com/ittrail/sitebin.io/internal/analytics"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/provenance"
	"github.com/ittrail/sitebin.io/internal/store"
)

// The routes of a test: who may start, read and end one, and what it says.

// abPair are two sites that could run a test, as somebody who manages them
// holds them.
type abPair struct {
	*env
	T            *testing.T
	a, b         *store.Site
	editA, editB string
	pwA, pwB     string
}

// abNameB is the other site's name, which an answer must not hold for
// somebody who does not manage that site.
const abNameB = "Shop, new start page"

// newABPair creates the two sites through the API and turns the first one's
// statistics on. A provider with accounts, if any, is registered before.
func newABPair(t *testing.T, vars map[string]string) *abPair {
	t.Helper()
	return newEnv(t, vars).abPair(t)
}

func (e *env) abPair(t *testing.T) *abPair {
	t.Helper()
	p := &abPair{env: e, T: t}
	create := func(name string) (*store.Site, string, string) {
		c := p.createSite(t, nil, abFiles(name))
		site, err := p.st.ByViewID(c.ID)
		if err != nil {
			t.Fatal(err)
		}
		return site, editIDFrom(t, c.EditURL), c.EditPassword
	}
	p.a, p.editA, p.pwA = create("a")
	p.b, p.editB, p.pwB = create("b")
	collecting(t, p.env, p.a, store.Analytics{})
	editMeta(t, p.env, p.b, func(m *store.Meta) { m.Name = abNameB })
	return p
}

// abAccounts is an instance with accounts and two sites of acct-1 whose plan
// has everything a test needs.
func abAccounts(t *testing.T) (*abPair, *sharingFake) {
	t.Helper()
	yes := true
	f := registerSharing(t, ext.CreateGrant{Trusted: true, Analytics: &yes, ABTests: &yes})
	p := newABPair(t, nil)
	f.owned = map[string][]string{"acct-1": {p.a.ViewID, p.b.ViewID}, "acct-2": nil, "acct-3": nil}
	return p, f
}

func (p *abPair) reload(t *testing.T) {
	t.Helper()
	for _, s := range []**store.Site{&p.a, &p.b} {
		fresh, err := p.st.ByViewID((*s).ViewID)
		if err != nil {
			t.Fatal(err)
		}
		*s = fresh
	}
}

// abCaller is how a request says who it comes from.
type abCaller func(*http.Request) *http.Request

// withPassword is the edit page of somebody who is not signed in.
func withPassword(pw string) abCaller {
	return func(r *http.Request) *http.Request {
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		return authed(r, pw)
	}
}

func withToken(tok string) abCaller {
	return func(r *http.Request) *http.Request { return bearer(r, tok) }
}

func withSession(cookie string) abCaller {
	return func(r *http.Request) *http.Request { return editPage(r, cookie, "") }
}

// testCall asks a route of the test of the site edit: "" is the test itself.
func (e *env) testCall(t *testing.T, as abCaller, method, edit, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	return e.public(t, as(bodyReq(method, "/api/sites/"+edit+"/test"+path, body)))
}

// formGoal is a goal every pair of sites can be tested for.
func formGoal() map[string]any {
	return map[string]any{"type": "event", "value": "sitebin:form", "name": "Enquiry sent"}
}

// startBody names the other site; more overwrites or adds fields.
func (p *abPair) startBody(more map[string]any) map[string]any {
	b := map[string]any{"site": p.editB, "goal": formGoal(), "share": 20}
	maps.Copy(b, more)
	return b
}

type abAnswer struct {
	Available  bool   `json:"available"`
	Reason     string `json:"reason"`
	Text       string `json:"text"`
	UpgradeURL string `json:"upgrade_url"`
	Test       *struct {
		ID          string              `json:"id"`
		State       string              `json:"state"`
		PausedBy    string              `json:"paused_by"`
		PausedText  string              `json:"paused_text"`
		Outcome     string              `json:"outcome"`
		Ending      string              `json:"ending"`
		StartedAt   time.Time           `json:"started_at"`
		EndedAt     *time.Time          `json:"ended_at"`
		CountedFrom string              `json:"counted_from"`
		Goal        store.AnalyticsGoal `json:"goal"`
		Versions    []struct {
			Key       string   `json:"key"`
			Share     int      `json:"share"`
			Visits    *int     `json:"visits"`
			Visitors  *int     `json:"visitors"`
			Converted *int     `json:"converted"`
			Rate      *float64 `json:"rate"`
			Name      string   `json:"name"`
			EditID    string   `json:"edit_id"`
			URL       string   `json:"url"`
			Gone      bool     `json:"gone"`
			Password  bool     `json:"view_password"`
		} `json:"versions"`
		Result *struct {
			Verdict    string   `json:"verdict"`
			Difference *float64 `json:"difference"`
			Low        *float64 `json:"low"`
			High       *float64 `json:"high"`
		} `json:"result"`
		Changed []struct {
			Key string    `json:"key"`
			At  time.Time `json:"at"`
		} `json:"changed"`
	} `json:"test"`
	Goals  []store.AnalyticsGoal `json:"goals"`
	PartOf *struct {
		Running bool   `json:"running"`
		Name    string `json:"name"`
		EditID  string `json:"edit_id"`
	} `json:"part_of"`
	Warnings []abNotice `json:"warnings"`
}

// answer asks for the test of the site edit and decodes a 200.
func (e *env) answer(t *testing.T, as abCaller, edit string) abAnswer {
	t.Helper()
	var out abAnswer
	decodeInto(t, e.testCall(t, as, "GET", edit, "", nil), &out)
	return out
}

// keysOf are the object's keys, sorted.
func keysOf(t *testing.T, v any) []string {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("%v is no object", v)
	}
	return slices.Sorted(maps.Keys(m))
}

func wantStatus(t *testing.T, what string, w *httptest.ResponseRecorder, code int) {
	t.Helper()
	if w.Code != code {
		t.Errorf("%s: %d %s, want %d", what, w.Code, w.Body, code)
	}
}

func TestATestIsStartedReadAndEnded(t *testing.T) {
	p := newABPair(t, nil)
	as := withPassword(p.pwA)
	collecting(t, p.env, p.a, store.Analytics{Goals: []store.AnalyticsGoal{{ID: "g1", Name: "Signed up", Type: "event", Value: "signup"}}})

	none := p.answer(t, as, p.editA)
	if !none.Available || none.Reason != "" || none.Test != nil || none.PartOf != nil || len(none.Goals) != 1 || none.Goals[0].ID != "g1" {
		t.Fatalf("before a test: %+v", none)
	}

	before := time.Now().Add(-time.Second)
	w := p.testCall(t, as, "POST", p.editA, "", p.startBody(map[string]any{"password": p.pwB}))
	var started abAnswer
	decodeInto(t, w, &started)
	if started.Warnings == nil {
		t.Errorf("a start says nothing about warnings: %s", w.Body)
	}
	tt := started.Test
	if tt == nil || !abtest.ValidStamp(abtest.Stamp(tt.ID, "a")) || tt.State != "running" || tt.PausedBy != "" || tt.Outcome != "" || tt.EndedAt != nil ||
		tt.StartedAt.Before(before) || tt.CountedFrom != analytics.LocalDate(tt.StartedAt, time.UTC) {
		t.Fatalf("started: %s", w.Body)
	}
	if want := (store.AnalyticsGoal{Name: "Enquiry sent", Type: "event", Value: "sitebin:form"}); tt.Goal != want {
		t.Errorf("goal %+v, want %+v", tt.Goal, want)
	}
	if len(tt.Versions) != 2 || tt.Versions[0].Key != "a" || tt.Versions[0].Share != 80 || tt.Versions[1].Key != "b" || tt.Versions[1].Share != 20 {
		t.Errorf("versions %+v", tt.Versions)
	}
	if v := tt.Versions[1]; v.Name != abNameB || v.EditID != p.editB || v.URL != p.cfg.ViewURL(p.b.ViewID) {
		t.Errorf("who gave both passwords is told version B is %+v", v)
	}
	if e := lastEntry(t, p.trail(t, p.a.ViewID)); e.Action != provenance.ActionTestStart || strings.Contains(e.Detail, p.b.ViewID) || strings.Contains(e.Detail, abNameB) || !strings.Contains(e.Detail, "20") {
		t.Errorf("the log says %+v", e)
	}

	// The answer's shape is a contract with the page.
	var raw map[string]any
	if err := json.Unmarshal(p.testCall(t, as, "GET", p.editA, "", nil).Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if got, want := keysOf(t, raw), []string{"available", "goals", "part_of", "reason", "test", "upgrade_url"}; !slices.Equal(got, want) {
		t.Errorf("keys %v, want %v", got, want)
	}
	test := raw["test"].(map[string]any)
	if got, want := keysOf(t, test), []string{"changed", "counted_from", "ended_at", "ending", "goal", "id", "outcome", "paused_by", "result", "started_at", "state", "versions"}; !slices.Equal(got, want) {
		t.Errorf("keys of the test %v, want %v", got, want)
	}
	if got, want := keysOf(t, test["goal"]), []string{"id", "name", "type", "value"}; !slices.Equal(got, want) {
		t.Errorf("keys of the goal %v, want %v", got, want)
	}
	if got, want := keysOf(t, test["versions"].([]any)[0]), []string{"converted", "key", "rate", "share", "visitors", "visits"}; !slices.Equal(got, want) {
		t.Errorf("keys of a version %v, want %v", got, want)
	}

	// Ended: it stays to be read.
	w = p.testCall(t, as, "POST", p.editA, "/end", map[string]any{"use": "a"})
	var ended abAnswer
	decodeInto(t, w, &ended)
	if ended.Test == nil || ended.Test.State != "ended" || ended.Test.Outcome != "a" || ended.Test.EndedAt == nil || ended.Test.PausedBy != "" {
		t.Errorf("ended: %s", w.Body)
	}
	if e := lastEntry(t, p.trail(t, p.a.ViewID)); e.Action != provenance.ActionTestEnd || !strings.Contains(e.Detail, "a") {
		t.Errorf("the log says %+v", e)
	}
	p.reload(t)
	if p.b.Meta.TestOf != "" {
		t.Errorf("the other site still carries the hint %q", p.b.Meta.TestOf)
	}
	wantStatus(t, "a second end", p.testCall(t, as, "POST", p.editA, "/end", map[string]any{"use": "a"}), 409)
}

// Who may start a test has to manage both sites: with the account that stands
// on both, or with both edit passwords.
func TestWhoMayStartATest(t *testing.T) {
	both := []string{"a", "b"}
	for name, c := range map[string]struct {
		code   int
		as     func(p *abPair) abCaller
		shared []string // the sites acct-2 is an admin of
		body   func(p *abPair) map[string]any
	}{
		"the owner with a token":      {200, func(*abPair) abCaller { return withToken("sbp_owner") }, nil, nil},
		"the owner, signed in":        {200, func(*abPair) abCaller { return withSession("owner-cookie") }, nil, nil},
		"an admin of both":            {200, func(*abPair) abCaller { return withToken("sbp_admin") }, both, nil},
		"an admin of both, signed in": {200, func(*abPair) abCaller { return withSession("admin-cookie") }, both, nil},
		"an admin of the site alone":  {403, func(*abPair) abCaller { return withToken("sbp_admin") }, both[:1], nil},
		"an admin of the site alone, with the other's password": {403, func(*abPair) abCaller { return withToken("sbp_admin") }, both[:1],
			func(p *abPair) map[string]any { return map[string]any{"password": p.pwB} }},
		"an admin of the other alone":  {401, func(*abPair) abCaller { return withToken("sbp_admin") }, both[1:], nil},
		"a stranger":                   {401, func(*abPair) abCaller { return withToken("sbp_other") }, both, nil},
		"nobody":                       {401, func(*abPair) abCaller { return withPassword("") }, nil, nil},
		"a token for agents":           {401, func(*abPair) abCaller { return withToken(jwtAdmin) }, both, nil},
		"the password alone":           {403, func(p *abPair) abCaller { return withPassword(p.pwA) }, nil, nil},
		"the wrong password":           {401, func(p *abPair) abCaller { return withPassword(p.pwB) }, nil, nil},
		"both passwords":               {200, func(p *abPair) abCaller { return withPassword(p.pwA) }, nil, func(p *abPair) map[string]any { return map[string]any{"password": p.pwB} }},
		"the password and a wrong one": {403, func(p *abPair) abCaller { return withPassword(p.pwA) }, nil, func(p *abPair) map[string]any { return map[string]any{"password": p.pwA} }},
		"the password and an upload token of the other": {403, func(p *abPair) abCaller { return withPassword(p.pwA) }, nil, func(p *abPair) map[string]any {
			return map[string]any{"password": p.uploadToken(p.T, p.b.ViewID)}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			p, _ := abAccounts(t)
			for _, s := range c.shared {
				shareWith(t, p.env, map[string]string{"a": p.a.ViewID, "b": p.b.ViewID}[s], store.SiteAdmin{Account: "acct-2"})
			}
			body := p.startBody(nil)
			if c.body != nil {
				maps.Copy(body, c.body(p))
			}
			// The dry run asks the same.
			dry := maps.Clone(body)
			dry["check"] = true
			wantStatus(t, "check", p.testCall(t, c.as(p), "POST", p.editA, "", dry), c.code)
			w := p.testCall(t, c.as(p), "POST", p.editA, "", body)
			wantStatus(t, "start", w, c.code)
			p.reload(t)
			if got := p.a.Meta.Test.Running(); got != (c.code == 200) {
				t.Errorf("running %v after %d", got, w.Code)
			}
			if c.code != 200 && strings.Contains(w.Body.String(), abNameB) {
				t.Errorf("a refusal names the other site: %s", w.Body)
			}
		})
	}
}

// A site that does not exist and one the caller does not manage get one
// answer, so nobody learns from it which edit ids exist.
func TestAnUnknownOtherSiteIsAnsweredLikeAForeignOne(t *testing.T) {
	p, _ := abAccounts(t)
	foreign := p.ownedSite(t, "acct-3", abFiles("x"))
	for name, as := range map[string]abCaller{"an account": withToken("sbp_owner"), "a password": withPassword(p.pwA)} {
		ask := func(site string) *httptest.ResponseRecorder {
			return p.testCall(t, as, "POST", p.editA, "", p.startBody(map[string]any{"site": site, "password": "wrong", "check": true}))
		}
		unknown, theirs := ask(strings.Repeat("a", 26)), ask(foreign.EditID)
		if unknown.Code != 403 || unknown.Code != theirs.Code || unknown.Body.String() != theirs.Body.String() {
			t.Errorf("%s: unknown %d %s, foreign %d %s", name, unknown.Code, unknown.Body, theirs.Code, theirs.Body)
		}
	}
}

func TestTheOtherSitesPasswordIsRateLimited(t *testing.T) {
	p := newABPair(t, map[string]string{"SITEBIN_RATE_AUTH_PER_5MIN": "3"})
	ask := func(pw string) int {
		return p.testCall(t, withPassword(p.pwA), "POST", p.editA, "", p.startBody(map[string]any{"password": pw, "check": true})).Code
	}
	codes := map[int]int{}
	for i := range 10 {
		codes[ask(fmt.Sprintf("guess %d", i))]++
	}
	if codes[403] == 0 || codes[429] == 0 || codes[403]+codes[429] != 10 {
		t.Errorf("ten guesses: %v, want some 403 and then 429", codes)
	}
	if got := ask(p.pwB); got != 429 {
		t.Errorf("the right password after the guesses: %d, want 429", got)
	}
}

func TestStartTestRefusesAnUnknownField(t *testing.T) {
	p := newABPair(t, nil)
	for name, raw := range map[string]string{
		"a misspelt dry run": `{"site":"` + p.editB + `","password":"` + p.pwB + `","goal":{"type":"event","value":"e","name":"E"},"chek":true}`,
		"no JSON":            `{`,
	} {
		req := authed(httptest.NewRequest("POST", "/api/sites/"+p.editA+"/test", strings.NewReader(raw)), p.pwA)
		if w := p.public(t, req); w.Code != 400 && w.Code != 422 {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	if p.reload(t); p.a.Meta.Test != nil {
		t.Error("a test was started")
	}
}

// The other site belongs to whoever manages it: an answer names it to them
// alone.
func TestOnlyWhoManagesTheOtherSiteIsToldWhichItIs(t *testing.T) {
	p, _ := abAccounts(t)
	shareWith(t, p.env, p.a.ViewID, store.SiteAdmin{Account: "acct-2"})
	wantStatus(t, "start", p.testCall(t, withToken("sbp_owner"), "POST", p.editA, "", p.startBody(nil)), 200)
	secrets := func() []string { return []string{abNameB, p.editB, p.b.ViewID} }
	hides := func(what string, as abCaller) {
		t.Helper()
		for path, method := range map[string]string{"": "GET", "/candidates": "GET"} {
			w := p.testCall(t, as, method, p.editA, path, nil)
			wantStatus(t, what+path, w, 200)
			for _, s := range secrets() {
				if strings.Contains(w.Body.String(), s) {
					t.Errorf("%s%s: the answer holds %q: %s", what, path, s, w.Body)
				}
			}
		}
	}
	if v := p.answer(t, withToken("sbp_owner"), p.editA).Test.Versions[1]; v.Name != abNameB || v.EditID != p.editB || v.URL == "" {
		t.Errorf("the owner of both is told %+v", v)
	}
	hides("an admin of the site alone", withToken("sbp_admin"))
	hides("a holder of the edit password", withPassword(p.pwA))

	// The other way round: the other site's page.
	if part := p.answer(t, withToken("sbp_owner"), p.editB).PartOf; part == nil || !part.Running || part.EditID != p.editA {
		t.Errorf("the owner's version B is part of %+v", part)
	}
	shareWith(t, p.env, p.a.ViewID)
	shareWith(t, p.env, p.b.ViewID, store.SiteAdmin{Account: "acct-2"})
	w := p.testCall(t, withToken("sbp_admin"), "GET", p.editB, "", nil)
	var got abAnswer
	decodeInto(t, w, &got)
	if got.PartOf == nil || !got.PartOf.Running || got.PartOf.EditID != "" || strings.Contains(w.Body.String(), p.editA) || strings.Contains(w.Body.String(), p.a.ViewID) {
		t.Errorf("an admin of version B alone is told %s", w.Body)
	}

	// An admin of both is told, until the share ends.
	shareWith(t, p.env, p.a.ViewID, store.SiteAdmin{Account: "acct-2"})
	if v := p.answer(t, withToken("sbp_admin"), p.editA).Test.Versions[1]; v.EditID != p.editB {
		t.Errorf("an admin of both is told %+v", v)
	}

	// The site goes to another owner with its test; the other one stays.
	p.reload(t)
	if _, err := p.st.TransferOwner(p.a, "acct-1", "acct-3", nil, nil); err != nil {
		t.Fatal(err)
	}
	hides("the site's new owner", withToken("sbp_other"))
	if tt := p.answer(t, withToken("sbp_other"), p.editA).Test; tt.State != "paused" || tt.PausedBy != "owner" {
		t.Errorf("the new owner sees %+v", tt)
	}
}

// The other site goes to another owner alone. The test pauses; its owner can
// read and end it, and the new owner of the other site is out of it at once,
// without hearing where it came from.
func TestTheOtherSiteChangesHands(t *testing.T) {
	p, _ := abAccounts(t)
	owner, stranger := withToken("sbp_owner"), withToken("sbp_other")
	wantStatus(t, "start", p.testCall(t, owner, "POST", p.editA, "", p.startBody(nil)), 200)
	p.reload(t)
	if _, err := p.st.TransferOwner(p.b, "acct-1", "acct-3", nil, nil); err != nil {
		t.Fatal(err)
	}
	third := p.ownedSite(t, "acct-3", abFiles("c"))
	for _, s := range []*store.Site{p.b, third} {
		if err := p.st.SetTrusted(s, true); err != nil {
			t.Fatal(err)
		}
	}
	collecting(t, p.env, p.b, store.Analytics{})
	since := time.Now()

	w := p.testCall(t, stranger, "GET", p.editB, "", nil)
	var theirs abAnswer
	decodeInto(t, w, &theirs)
	if theirs.PartOf != nil || theirs.Test != nil || !theirs.Available {
		t.Errorf("the new owner is told %s", w.Body)
	}
	for _, s := range []string{p.editA, p.a.ViewID} {
		if strings.Contains(w.Body.String(), s) {
			t.Errorf("the new owner learns %q", s)
		}
	}
	// What they do with it is not reported to the owner it came from.
	wantStatus(t, "an upload", p.public(t, bearer(uploadReq(t, p.editB, "new.html", "x"), "sbp_other")), 200)
	wantStatus(t, "the new owner's own test", p.testCall(t, stranger, "POST", p.editB, "", map[string]any{"site": third.EditID, "goal": formGoal()}), 200)

	got := p.answer(t, owner, p.editA)
	if got.Test == nil || got.Test.State != "paused" || got.Test.PausedBy != "owner" || got.Test.Versions[1].EditID != "" || got.Test.Versions[1].Visitors == nil {
		t.Errorf("the owner reads %+v", got.Test)
	}
	for _, c := range got.Test.Changed {
		if c.Key == "b" && !c.At.Before(since) {
			t.Errorf("the owner learns when the other site's new owner changed it: %+v", c)
		}
	}
	wantStatus(t, "taking over a site of somebody else", p.testCall(t, owner, "POST", p.editA, "/end", map[string]any{"use": "b"}), 403)
	wantStatus(t, "the end", p.testCall(t, owner, "POST", p.editA, "/end", map[string]any{"use": "a"}), 200)
	if tt := p.answer(t, stranger, p.editB).Test; tt == nil || tt.State != "running" {
		t.Errorf("the new owner's test: %+v", tt)
	}
}

func TestWhyATestIsPausedIsSaid(t *testing.T) {
	p := newABPair(t, nil)
	as := withPassword(p.pwA)
	wantStatus(t, "start", p.testCall(t, as, "POST", p.editA, "", p.startBody(map[string]any{"password": p.pwB})), 200)
	removeFiles(t, p.b, "index.html")
	if tt := p.answer(t, as, p.editA).Test; tt.State != "paused" || tt.PausedBy != "start" {
		t.Errorf("without a start page: %+v", tt)
	}
	if err := p.st.Delete(p.b); err != nil {
		t.Fatal(err)
	}
	if tt := p.answer(t, as, p.editA).Test; tt.State != "paused" || tt.PausedBy != "missing" || tt.Versions[1].EditID != "" {
		t.Errorf("without the other site: %+v", tt)
	}
	wantStatus(t, "taking over a deleted site", p.testCall(t, as, "POST", p.editA, "/end", map[string]any{"use": "b", "password": p.pwB}), 409)
	wantStatus(t, "the end", p.testCall(t, as, "POST", p.editA, "/end", map[string]any{"use": "a"}), 200)
}

// Whether a site can have a test at all, and why not.
func TestWhetherASiteCanHaveATest(t *testing.T) {
	no := false
	meta := func(fn func(*store.Meta)) func(t *testing.T, p *abPair) {
		return func(t *testing.T, p *abPair) { editMeta(t, p.env, p.a, fn) }
	}
	for name, c := range map[string]struct {
		reason string
		set    func(t *testing.T, p *abPair)
	}{
		"everything is there":       {"", func(*testing.T, *abPair) {}},
		"the plan has no tests":     {"plan", meta(func(m *store.Meta) { m.QuotaABTests = &no })},
		"the plan has no analytics": {"plan", meta(func(m *store.Meta) { m.QuotaAnalytics = &no })},
		"analytics is off":          {"analytics", meta(func(m *store.Meta) { m.Analytics.Enabled = false })},
		"the site is an app":        {"type", meta(func(m *store.Meta) { m.Mode = store.ModeContainer })},
		"the site is protected":     {"password", meta(func(m *store.Meta) { m.ViewPasswordProtected = true })},
		// The one thing that can be turned on right there comes last.
		"no website and no analytics": {"type", meta(func(m *store.Meta) { m.Mode, m.Analytics.Enabled = store.ModeViewer, false })},
		"protected and no analytics":  {"password", meta(func(m *store.Meta) { m.ViewPasswordProtected, m.Analytics.Enabled = true, false })},
		"untrusted and no analytics": {"trust", func(t *testing.T, p *abPair) {
			editMeta(t, p.env, p.a, func(m *store.Meta) { m.Analytics.Enabled = false })
			if err := p.st.SetTrusted(p.a, false); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			p, _ := abAccounts(t)
			c.set(t, p)
			got := p.answer(t, withToken("sbp_owner"), p.editA)
			if got.Available != (c.reason == "") || got.Reason != c.reason || (got.Text == "") != (c.reason == "") {
				t.Errorf("available %v, reason %q, text %q; want %q", got.Available, got.Reason, got.Text, c.reason)
			}
			if (got.UpgradeURL != "") != (c.reason == "plan") {
				t.Errorf("reason %q with the upgrade address %q", got.Reason, got.UpgradeURL)
			}
		})
	}
	t.Run("the instance collects no statistics", func(t *testing.T) {
		p := newABPair(t, map[string]string{"SITEBIN_ANALYTICS": "false"})
		if got := p.answer(t, withPassword(p.pwA), p.editA); got.Available || got.Reason != "instance" {
			t.Errorf("%+v", got)
		}
	})
}

func TestALockedSitesTestIsNotAnswered(t *testing.T) {
	p := newABPair(t, nil)
	wantStatus(t, "start", p.testCall(t, withPassword(p.pwA), "POST", p.editA, "", p.startBody(map[string]any{"password": p.pwB})), 200)
	p.reload(t)
	if _, err := p.st.SetLock(p.a, &store.SiteLock{By: store.LockByAdmin}); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, "read", p.testCall(t, withPassword(p.pwA), "GET", p.editA, "", nil), 403)
	wantStatus(t, "end", p.testCall(t, withPassword(p.pwA), "POST", p.editA, "/end", map[string]any{"use": "a"}), 403)
}

// ---- the end ----

func TestEndingATest(t *testing.T) {
	p, _ := abAccounts(t)
	owner := withToken("sbp_owner")
	end := func(as abCaller, body map[string]any) *httptest.ResponseRecorder {
		return p.testCall(t, as, "POST", p.editA, "/end", body)
	}
	wantStatus(t, "without a test", end(owner, map[string]any{"use": "a"}), 409)
	wantStatus(t, "start", p.testCall(t, owner, "POST", p.editA, "", p.startBody(nil)), 200)
	for _, use := range []any{"", "c", "A", nil} {
		wantStatus(t, fmt.Sprintf("use %v", use), end(owner, map[string]any{"use": use}), 422)
	}
	shareWith(t, p.env, p.a.ViewID, store.SiteAdmin{Account: "acct-2"})
	wantStatus(t, "taking over, without managing the other site", end(withToken("sbp_admin"), map[string]any{"use": "b"}), 403)
	wantStatus(t, "taking over with the password alone", end(withPassword(p.pwA), map[string]any{"use": "b"}), 403)
	if p.reload(t); !p.a.Meta.Test.Running() || p.b.Meta.TestOf != p.a.ViewID {
		t.Fatal("a refused end ended the test")
	}
	wantStatus(t, "keeping the site, as its admin", end(withToken("sbp_admin"), map[string]any{"use": "a"}), 200)
}

// lateBody runs do before it hands out its first byte: once the gate has let
// the request in, and before the handler knows what is asked of it.
type lateBody struct {
	do   func()
	body *strings.Reader
}

func (b *lateBody) Read(p []byte) (int, error) {
	if b.do != nil {
		b.do()
		b.do = nil
	}
	return b.body.Read(p)
}

// lateCall posts body to a route of the site's test, with do between the gate
// and the handler.
func lateCall(p *abPair, as abCaller, path string, body map[string]any, do func()) *httptest.ResponseRecorder {
	b, err := json.Marshal(body)
	if err != nil {
		p.T.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/api/sites/"+p.editA+"/test"+path, &lateBody{do: do, body: strings.NewReader(string(b))})
	req.Header.Set("Content-Type", "application/json")
	return p.public(p.T, as(req))
}

// endAfter ends the test with the site itself, with do between the gate and
// the end.
func endAfter(p *abPair, as abCaller, do func()) *httptest.ResponseRecorder {
	return lateCall(p, as, "/end", map[string]any{"use": "a"}, do)
}

// Between the gate and the end lies time in which the caller can lose the
// site, or the operator lock it.
func TestTheEndAsksAgainUnderTheLock(t *testing.T) {
	give := func(t *testing.T, p *abPair) {
		if _, err := p.st.TransferOwner(p.a, "acct-1", "acct-3", nil, nil); err != nil {
			t.Error(err)
		}
	}
	unshare := func(t *testing.T, p *abPair) { shareWith(t, p.env, p.a.ViewID) }
	lock := func(t *testing.T, p *abPair) {
		if _, err := p.st.SetLock(p.a, &store.SiteLock{By: store.LockByAdmin}); err != nil {
			t.Error(err)
		}
	}
	for name, c := range map[string]struct {
		as   string
		do   func(t *testing.T, p *abPair)
		code int
	}{
		"the site changes hands": {"sbp_owner", give, 403},
		"the share ends":         {"sbp_admin", unshare, 403},
		"the site is locked":     {"sbp_owner", lock, 403},
		"nothing happens":        {"sbp_admin", func(*testing.T, *abPair) {}, 200},
		"the other site is given": {"sbp_owner", func(t *testing.T, p *abPair) {
			if _, err := p.st.TransferOwner(p.b, "acct-1", "acct-3", nil, nil); err != nil {
				t.Error(err)
			}
		}, 200},
	} {
		t.Run(name, func(t *testing.T) {
			p, _ := abAccounts(t)
			shareWith(t, p.env, p.a.ViewID, store.SiteAdmin{Account: "acct-2"})
			wantStatus(t, "start", p.testCall(t, withToken("sbp_owner"), "POST", p.editA, "", p.startBody(nil)), 200)
			p.reload(t)
			wantStatus(t, "end", endAfter(p, withToken(c.as), func() { c.do(t, p) }), c.code)
			site, err := p.st.ByViewID(p.a.ViewID)
			if err != nil {
				t.Fatal(err)
			}
			if got := site.Meta.Test.Running(); got != (c.code != 200) {
				t.Errorf("running %v after a %d", got, c.code)
			}
		})
	}
	// Whoever holds the edit password loses the site with it.
	t.Run("the password changes", func(t *testing.T) {
		p := newABPair(t, nil)
		wantStatus(t, "start", p.testCall(t, withPassword(p.pwA), "POST", p.editA, "", p.startBody(map[string]any{"password": p.pwB})), 200)
		p.reload(t)
		w := endAfter(p, withPassword(p.pwA), func() {
			editMeta(t, p.env, p.a, func(m *store.Meta) { m.EditPasswordHash = "other" })
		})
		wantStatus(t, "end", w, 403)
	})
}

// Until a start is written the caller can lose either of the two sites: they
// choose how long the body takes, and reading the files takes a moment too.
// What is said then is about the right one of the two.
func TestAStartAsksAgainUnderTheLock(t *testing.T) {
	type change = func(t *testing.T, p *abPair, site *store.Site)
	owner := func(*abPair) abCaller { return withToken("sbp_owner") }
	admin := func(*abPair) abCaller { return withToken("sbp_admin") }
	password := func(p *abPair) abCaller { return withPassword(p.pwA) }
	for name, c := range map[string]struct {
		as            func(*abPair) abCaller
		do            change
		site, other   int // the status when it happens to the one or to the other
		text, textOnB string
	}{
		"the share ends": {admin, func(t *testing.T, p *abPair, site *store.Site) {
			shareWith(t, p.env, site.ViewID, store.SiteAdmin{Account: "acct-3"})
		}, 409, 409, "no longer manage this site", "no longer manage the other site"},
		"the edit password changes": {password, func(t *testing.T, p *abPair, site *store.Site) {
			editMeta(t, p.env, site, func(m *store.Meta) { m.EditPasswordHash = "other" })
		}, 409, 409, "no longer manage this site", "no longer manage the other site"},
		"the site changes hands": {owner, func(t *testing.T, p *abPair, site *store.Site) {
			if _, err := p.st.TransferOwner(site, "acct-1", "acct-3", nil, nil); err != nil {
				t.Error(err)
			}
		}, 409, 409, "no longer manage this site", "no longer manage the other site"},
		"the site changes hands, and the password stays": {password, func(t *testing.T, p *abPair, site *store.Site) {
			if _, err := p.st.TransferOwner(site, "acct-1", "acct-3", nil, nil); err != nil {
				t.Error(err)
			}
		}, 409, 409, "", ""},
		"the site is locked": {owner, func(t *testing.T, p *abPair, site *store.Site) {
			if _, err := p.st.SetLock(site, &store.SiteLock{By: store.LockByAdmin}); err != nil {
				t.Error(err)
			}
		}, 403, 409, "", "The other site is locked."},
		"the site is deleted": {owner, func(t *testing.T, p *abPair, site *store.Site) {
			if err := p.st.Delete(site); err != nil {
				t.Error(err)
			}
		}, 404, 409, "", "The other site was deleted."},
		"the site is deleted, not whole": {owner, func(t *testing.T, p *abPair, site *store.Site) {
			unfinished(t, p.env, site.ViewID)
		}, 404, 409, "", "The other site was deleted."},
		"nothing happens": {admin, func(*testing.T, *abPair, *store.Site) {}, 200, 200, "", ""},
	} {
		for _, onB := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, to the other site %v", name, onB), func(t *testing.T) {
				p, f := abAccounts(t)
				for _, site := range []*store.Site{p.a, p.b} {
					shareWith(t, p.env, site.ViewID, store.SiteAdmin{Account: "acct-2"}, store.SiteAdmin{Account: "acct-3"})
				}
				p.reload(t)
				// Only the check of the files asks for acct-3's plan, to name who
				// else can change the other site.
				var once sync.Once
				f.onAllowed = func(id string) {
					if id == "acct-3" {
						once.Do(func() { c.do(t, p, map[bool]*store.Site{false: p.a, true: p.b}[onB]) })
					}
				}
				code, text := c.site, c.text
				if onB {
					code, text = c.other, c.textOnB
				}
				w := p.testCall(t, c.as(p), "POST", p.editA, "", p.startBody(map[string]any{"password": p.pwB}))
				wantStatus(t, "start", w, code)
				once.Do(func() { t.Error("the change never happened") })
				var got struct{ Error string }
				json.Unmarshal(w.Body.Bytes(), &got)
				if !strings.Contains(got.Error, text) || code != 200 && strings.Contains(w.Body.String(), abNameB) {
					t.Errorf("the answer is %s, want %q in it and no name of the other site", w.Body, text)
				}
				a, err := p.st.ByViewID(p.a.ViewID)
				if err != nil && !errors.Is(err, store.ErrNotFound) {
					t.Fatal(err)
				}
				if err == nil && a.Meta.Test.Running() != (code == 200) {
					t.Errorf("running %v after a %d", a.Meta.Test.Running(), code)
				}
			})
		}
	}
	t.Run("the share ends while the body is awaited", func(t *testing.T) {
		p, _ := abAccounts(t)
		for _, site := range []*store.Site{p.a, p.b} {
			shareWith(t, p.env, site.ViewID, store.SiteAdmin{Account: "acct-2"})
		}
		w := lateCall(p, withToken("sbp_admin"), "", p.startBody(nil), func() { shareWith(t, p.env, p.a.ViewID) })
		wantStatus(t, "start", w, 409)
		if p.reload(t); p.a.Meta.Test != nil || p.b.Meta.TestOf != "" {
			t.Error("a removed admin started a test")
		}
	})
}

// A site is held for as long as an upload into it streams. The request is
// answered long before.
func TestABusySiteIsAnsweredWithALaterTry(t *testing.T) {
	starting, ending := newABPair(t, nil), newABPair(t, nil)
	wantStatus(t, "start", ending.testCall(t, withPassword(ending.pwA), "POST", ending.editA, "", ending.startBody(map[string]any{"password": ending.pwB})), 200)
	calls := map[string]struct {
		busy *store.Site
		p    *abPair
		do   func() *httptest.ResponseRecorder
	}{
		"a start while the other site is busy": {starting.b, starting, func() *httptest.ResponseRecorder {
			return starting.testCall(t, withPassword(starting.pwA), "POST", starting.editA, "", starting.startBody(map[string]any{"password": starting.pwB}))
		}},
		"an end while the site is busy": {ending.a, ending, func() *httptest.ResponseRecorder {
			return ending.testCall(t, withPassword(ending.pwA), "POST", ending.editA, "/end", map[string]any{"use": "a"})
		}},
	}
	var wg sync.WaitGroup
	for name, c := range calls {
		wg.Go(func() {
			err := c.p.st.WithLock(c.busy.ViewID, func() error {
				began := time.Now()
				w := c.do()
				if took := time.Since(began); took > 20*time.Second {
					t.Errorf("%s: answered after %v", name, took)
				}
				var got struct{ Error string }
				json.Unmarshal(w.Body.Bytes(), &got)
				if w.Code != 409 || w.Header().Get("Retry-After") == "" || got.Error == "" {
					t.Errorf("%s: %d %v %s", name, w.Code, w.Header(), w.Body)
				}
				return nil
			})
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if starting.reload(t); starting.a.Meta.Test != nil || starting.b.Meta.TestOf != "" {
		t.Error("the refused start left something behind")
	}
	for name, c := range calls {
		wantStatus(t, name+", later", c.do(), 200)
	}
}

// ---- the results ----

func stamped(r analytics.Record, key string) analytics.Record {
	r.Vr = abtest.Stamp(abTestID, key)
	return r
}

// startedBefore moves the running test's start back.
func startedBefore(t *testing.T, e *env, site *store.Site, at time.Time) {
	t.Helper()
	editMeta(t, e, site, func(m *store.Meta) {
		tt := *m.Test
		tt.ID, tt.StartedAt = abTestID, at
		m.Test = &tt
	})
}

func close64(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// Fourteen days of a test counted by hand: every day version A has 12
// visitors, 2 of them with an enquiry, version B 10 with 3; and on each of
// them there are visitors who belong to no version or to another test.
func TestTheResultsAreWhatWasCounted(t *testing.T) {
	now := time.Now()
	p := newABPair(t, nil)
	as := withPassword(p.pwA)
	wantStatus(t, "start", p.testCall(t, as, "POST", p.editA, "", p.startBody(map[string]any{"password": p.pwB})), 200)
	start := daysAgo(now, 14, 12, 0)
	startedBefore(t, p.env, p.a, start)
	const days = 14
	for d := 1; d <= days; d++ {
		var recs []analytics.Record
		visitors := func(prefix, key string, n, converted int) {
			for i := range n {
				id := fmt.Sprintf("%s%d-%d", prefix, d, i)
				at := daysAgo(now, d, 13, i)
				rs := []analytics.Record{pageView(at, id, "/"), pageView(at.Add(time.Second), id, "/about.html")}
				if i < converted {
					rs = append(rs, event(at.Add(2*time.Second), id, "sitebin:form", nil), event(at.Add(3*time.Second), id, "sitebin:form", nil))
				}
				for _, r := range rs {
					if key != "" {
						r = stamped(r, key)
					}
					recs = append(recs, r)
				}
			}
		}
		visitors("a", "a", 12, 2)
		visitors("b", "b", 10, 3)
		visitors("none", "", 5, 5)
		other := pageView(daysAgo(now, d, 15, 0), "old", "/")
		other.Vr = "q7m2zd:b"
		recs = append(recs, other, stamped(event(daysAgo(now, d, 13, 59), "a"+fmt.Sprint(d)+"-0", "other", nil), "a"))
		slices.SortStableFunc(recs, func(x, y analytics.Record) int { return int(x.T - y.T) })
		if d == days { // before the start, on its first day
			recs = append([]analytics.Record{stamped(pageView(daysAgo(now, d, 11, 0), "early", "/"), "a")}, recs...)
		}
		seedAnalytics(t, p.a, dateOf(daysAgo(now, d, 0, 0)), recs...)
	}
	got := p.answer(t, as, p.editA).Test
	if got.CountedFrom != dateOf(start) {
		t.Errorf("counted from %s, want %s", got.CountedFrom, dateOf(start))
	}
	// Each day one visitor of version A comes back after an hour: a visit more.
	want := []struct{ visits, visitors, converted int }{{13 * days, 12 * days, 2 * days}, {10 * days, 10 * days, 3 * days}}
	for i, v := range got.Versions {
		if *v.Visitors != want[i].visitors || *v.Visits != want[i].visits || *v.Converted != want[i].converted ||
			!close64(*v.Rate, float64(want[i].converted)/float64(want[i].visitors)) {
			t.Errorf("version %s: %d visits, %d visitors, %d converted, rate %v; want %+v", v.Key, *v.Visits, *v.Visitors, *v.Converted, *v.Rate, want[i])
		}
	}
	cmp := abtest.Compare(abtest.Count{Visitors: 168, Converted: 28}, abtest.Count{Visitors: 140, Converted: 42})
	if r := got.Result; r == nil || r.Verdict != cmp.Verdict || r.Verdict == "too_few" || !close64(*r.Difference, cmp.Diff) || !close64(*r.Low, cmp.Low) || !close64(*r.High, cmp.High) {
		t.Errorf("result %+v, want %+v", r, cmp)
	}

	// Ended a week ago, it counts what came before the end only.
	end := daysAgo(now, 7, 12, 0)
	editMeta(t, p.env, p.a, func(m *store.Meta) { tt := *m.Test; tt.EndedAt, tt.Outcome = &end, "a"; m.Test = &tt })
	if v := p.answer(t, as, p.editA).Test.Versions[0]; *v.Visitors != 12*7 {
		t.Errorf("ended: %d visitors, want %d", *v.Visitors, 12*7)
	}
}

// Too few to compare: the counts, and no number that looks like a result.
func TestTooFewVisitorsGiveNoDifference(t *testing.T) {
	now := time.Now()
	p := newABPair(t, nil)
	as := withPassword(p.pwA)
	wantStatus(t, "start", p.testCall(t, as, "POST", p.editA, "", p.startBody(map[string]any{"password": p.pwB})), 200)
	startedBefore(t, p.env, p.a, daysAgo(now, 3, 0, 0))
	seedAnalytics(t, p.a, dateOf(daysAgo(now, 2, 0, 0)), stamped(pageView(daysAgo(now, 2, 9, 0), "x", "/"), "a"),
		stamped(event(daysAgo(now, 2, 9, 1), "x", "sitebin:form", nil), "a"))
	var raw struct {
		Test struct {
			Result   map[string]any   `json:"result"`
			Versions []map[string]any `json:"versions"`
		} `json:"test"`
	}
	decodeInto(t, p.testCall(t, as, "GET", p.editA, "", nil), &raw)
	if want := map[string]any{"verdict": "too_few"}; !reflect.DeepEqual(raw.Test.Result, want) {
		t.Errorf("result %v, want %v", raw.Test.Result, want)
	}
	if v := raw.Test.Versions; v[0]["visitors"] != 1.0 || v[0]["converted"] != 1.0 || v[0]["rate"] != 1.0 || v[1]["visitors"] != 0.0 || v[1]["rate"] != 0.0 {
		t.Errorf("versions %v", v)
	}
}

// The instance deletes old statistics. The answer says from which day it
// counts, and an ended test whose days are all gone counts nobody.
func TestTheResultsSayFromWhichDayTheyCount(t *testing.T) {
	now := time.Now()
	p := newABPair(t, map[string]string{"SITEBIN_ANALYTICS_RETENTION_DAYS": "5"})
	as := withPassword(p.pwA)
	wantStatus(t, "start", p.testCall(t, as, "POST", p.editA, "", p.startBody(map[string]any{"password": p.pwB})), 200)
	startedBefore(t, p.env, p.a, daysAgo(now, 9, 12, 0))
	for d := 1; d <= 9; d++ { // the sweep has not run yet
		seedAnalytics(t, p.a, dateOf(daysAgo(now, d, 0, 0)), stamped(pageView(daysAgo(now, d, 13, 0), "x", "/"), "a"))
	}
	got := p.answer(t, as, p.editA).Test
	if got.CountedFrom != dateOf(daysAgo(now, 5, 0, 0)) || *got.Versions[0].Visitors != 5 {
		t.Errorf("counted from %s: %d visitors; want from %s: 5", got.CountedFrom, *got.Versions[0].Visitors, dateOf(daysAgo(now, 5, 0, 0)))
	}
	end := daysAgo(now, 7, 12, 0)
	editMeta(t, p.env, p.a, func(m *store.Meta) { tt := *m.Test; tt.EndedAt, tt.Outcome = &end, "a"; m.Test = &tt })
	if got := p.answer(t, as, p.editA).Test; *got.Versions[0].Visitors != 0 || got.Result.Verdict != "too_few" {
		t.Errorf("after everything was deleted: %+v", got)
	}
}

// Statistics that cannot be read are no reason to keep a test running.
func TestUnreadableStatisticsLeaveTheTestToBeEnded(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a folder in a file's place has the size 0 there, and reads as an empty file")
	}
	now := time.Now()
	p := newABPair(t, nil)
	as := withPassword(p.pwA)
	wantStatus(t, "start", p.testCall(t, as, "POST", p.editA, "", p.startBody(map[string]any{"password": p.pwB})), 200)
	startedBefore(t, p.env, p.a, daysAgo(now, 3, 0, 0))
	if err := os.MkdirAll(analytics.DayFile(p.a.Dir(), dateOf(daysAgo(now, 2, 0, 0))), 0o755); err != nil { // a folder in a day's place
		t.Fatal(err)
	}
	logs := captureLog(p.env)
	got := p.answer(t, as, p.editA).Test
	if got.State != "running" || got.Result != nil || got.Versions[0].Visitors != nil || got.Versions[0].Share != 80 {
		t.Errorf("got %+v", got)
	}
	if !strings.Contains(logs.String(), "level=ERROR") {
		t.Errorf("the log: %s", logs)
	}
	wantStatus(t, "the end", p.testCall(t, as, "POST", p.editA, "/end", map[string]any{"use": "a"}), 200)
}

// Counting the visitors of a long test on a busy site takes a while. It ends
// when nobody waits for the numbers any more, and that is no fault to log.
func TestResultsAreNotCountedForNobody(t *testing.T) {
	now := time.Now()
	p := newABPair(t, nil)
	wantStatus(t, "start", p.testCall(t, withPassword(p.pwA), "POST", p.editA, "", p.startBody(map[string]any{"password": p.pwB})), 200)
	startedBefore(t, p.env, p.a, daysAgo(now, 3, 0, 0))
	p.reload(t)
	logs := captureLog(p.env)
	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	for _, gone := range []bool{false, true} {
		if gone {
			leave()
		}
		got := p.api.testState(httptest.NewRequest("GET", "/", nil).WithContext(ctx), p.a, false, now)
		if got == nil || (got.Result == nil) != gone || (got.Versions[0].Visitors == nil) != gone {
			t.Errorf("gone %v: %+v", gone, got)
		}
	}
	if strings.Contains(logs.String(), "level=ERROR") {
		t.Errorf("the log: %s", logs)
	}
}

func TestChangesDuringATestAreNamed(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	p := newABPair(t, nil)
	as := withPassword(p.pwA)
	wantStatus(t, "start", p.testCall(t, as, "POST", p.editA, "", p.startBody(map[string]any{"password": p.pwB})), 200)
	startedBefore(t, p.env, p.a, now.Add(-10*time.Hour))
	ago := func(h int) time.Time { return now.Add(-time.Duration(h) * time.Hour) }
	log := func(site *store.Site, entries ...provenance.Entry) {
		t.Helper()
		var b bytes.Buffer
		for _, e := range entries {
			line, err := json.Marshal(e)
			if err != nil {
				t.Fatal(err)
			}
			b.Write(append(line, '\n'))
		}
		if err := os.WriteFile(filepath.Join(site.Dir(), provenance.FileName), b.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	changed := func() map[string]time.Time {
		out := map[string]time.Time{}
		for _, c := range p.answer(t, as, p.editA).Test.Changed {
			out[c.Key] = c.At
		}
		return out
	}
	entry := func(h int, action string) provenance.Entry { return provenance.Entry{Time: ago(h), Action: action} }

	// Before the start, and what is no change of the files: nothing.
	log(p.a, entry(20, provenance.ActionUpload), entry(5, provenance.ActionSettings), entry(4, provenance.ActionTestStart))
	log(p.b, entry(11, provenance.ActionReplace), entry(3, provenance.ActionTags))
	if got := changed(); len(got) != 0 {
		t.Errorf("no file changed, and the answer says %v", got)
	}
	for _, action := range []string{provenance.ActionUpload, provenance.ActionReplace, provenance.ActionDeleteFile, provenance.ActionMove,
		provenance.ActionCopy, provenance.ActionMkdir, provenance.ActionRestore} {
		log(p.b, entry(8, action), entry(6, action), entry(2, provenance.ActionSettings))
		if got, want := changed(), map[string]time.Time{"b": ago(6)}; !maps.EqualFunc(got, want, time.Time.Equal) {
			t.Errorf("%s: %v, want %v", action, got, want)
		}
	}
	// A burst is one line with the time of its last change.
	last := ago(1)
	log(p.a, provenance.Entry{Time: ago(2), Last: &last, N: 4, Action: provenance.ActionUpload})
	log(p.b)
	if got := changed(); !got["a"].Equal(last) || len(got) != 1 {
		t.Errorf("a burst: %v, want %v", got, last)
	}
	// What came after the end says nothing about the result.
	end := ago(3)
	editMeta(t, p.env, p.a, func(m *store.Meta) { tt := *m.Test; tt.EndedAt, tt.Outcome = &end, "a"; m.Test = &tt })
	log(p.b, entry(5, provenance.ActionUpload), entry(2, provenance.ActionReplace))
	if got, want := changed(), map[string]time.Time{"b": ago(5)}; !maps.EqualFunc(got, want, time.Time.Equal) {
		t.Errorf("after the end: %v, want %v", got, want)
	}
	// A log that cannot be read is left out.
	os.Remove(filepath.Join(p.b.Dir(), provenance.FileName))
	if err := os.Mkdir(filepath.Join(p.b.Dir(), provenance.FileName), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := changed(); len(got) != 0 {
		t.Errorf("an unreadable log: %v", got)
	}
}

// A pause names one reason, and the site's own come first. That nothing can be
// taken over any more is said whatever the first one is.
func TestTheAnswerSaysThatVersionBIsGone(t *testing.T) {
	owner := withToken("sbp_owner")
	for name, c := range map[string]struct {
		do   func(t *testing.T, p *abPair)
		gone bool
	}{
		"there": {func(*testing.T, *abPair) {}, false},
		"locked": {func(t *testing.T, p *abPair) {
			editMeta(t, p.env, p.b, func(m *store.Meta) { m.Locked = &store.SiteLock{By: store.LockByAdmin} })
		}, false},
		"unreadable": {func(t *testing.T, p *abPair) { breakSiteMeta(t, p.env, p.b.ViewID) }, false},
		"deleted": {func(t *testing.T, p *abPair) {
			if err := p.st.Delete(p.b); err != nil {
				t.Fatal(err)
			}
		}, true},
		"deleted, not whole": {func(t *testing.T, p *abPair) { unfinished(t, p.env, p.b.ViewID) }, true},
		"somebody else's": {func(t *testing.T, p *abPair) {
			editMeta(t, p.env, p.b, func(m *store.Meta) { m.OwnerAccountID, m.ViewPasswordProtected = "acct-3", true })
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			p, _ := runningPair(t)
			c.do(t, p)
			for _, reason := range []string{"", "analytics"} {
				if reason != "" {
					editMeta(t, p.env, p.a, func(m *store.Meta) { m.Analytics.Enabled = false })
				}
				got := p.answer(t, owner, p.editA).Test
				if reason != "" && got.PausedBy != reason {
					t.Errorf("paused by %q", got.PausedBy)
				}
				if got.Versions[1].Gone != c.gone || got.Versions[0].Gone || got.Versions[1].Password {
					t.Errorf("paused by %q, the versions are %+v", got.PausedBy, got.Versions)
				}
			}
			// It is about what can still be done, so an ended test does not say it.
			if err := p.st.EndTest(p.a, p.a.Meta.Test.ID, "a", nil); err != nil {
				t.Fatal(err)
			}
			if got := p.answer(t, owner, p.editA).Test; got.Versions[1].Gone {
				t.Errorf("ended, the versions are %+v", got.Versions)
			}
		})
	}
}

// ---- the candidates ----

func TestTheOtherSitesThatCouldBeVersionB(t *testing.T) {
	p, f := abAccounts(t)
	add := func(owner, name string, fn func(*store.Meta)) *store.Site {
		s := p.ownedSite(t, owner, abFiles(name))
		if err := p.st.SetTrusted(s, true); err != nil {
			t.Fatal(err)
		}
		editMeta(t, p.env, s, func(m *store.Meta) {
			m.Name = name
			if fn != nil {
				fn(m)
			}
		})
		return s
	}
	free := add("acct-1", "free", nil)
	closed := add("acct-1", "closed", nil)
	closeSite(t, p.env, closed.ViewID)
	deleted := add("acct-1", "deleted", nil) // the account's list still has it
	unfinished(t, p.env, deleted.ViewID)
	protected := add("acct-1", "protected", func(m *store.Meta) { m.ViewPasswordProtected = true })
	app := add("acct-1", "app", func(m *store.Meta) { m.Mode = store.ModeContainer })
	empty := add("acct-1", "empty", nil)
	removeFiles(t, empty, "index.html", "about.html", "style.css", "logo.png", "docs")
	foreign := add("acct-3", "foreign", nil)
	theirs := add("acct-2", "the admin's own", nil)
	taken := add("acct-1", "taken", nil)
	elsewhere := add("acct-1", "elsewhere", nil)
	if err := p.st.StartTest(elsewhere, taken, store.Test{ID: "q7m2zd", Goal: store.AnalyticsGoal{Name: "x", Type: "event", Value: "x"},
		Versions: []store.TestVersion{{Key: "b", Site: taken.ViewID, Share: 50}}}, nil); err != nil {
		t.Fatal(err)
	}
	f.owned = map[string][]string{
		"acct-1": {p.a.ViewID, p.b.ViewID, free.ViewID, closed.ViewID, deleted.ViewID, protected.ViewID, app.ViewID, empty.ViewID, taken.ViewID, elsewhere.ViewID, strings.Repeat("a", 26)},
		"acct-2": {theirs.ViewID},
		"acct-3": {foreign.ViewID},
	}
	type candidate struct {
		EditID string `json:"edit_id"`
		Name   string `json:"name"`
		URL    string `json:"url"`
		OK     bool   `json:"ok"`
		Reason string `json:"reason"`
		Text   string `json:"text"`
	}
	list := func(as abCaller) (out []candidate) {
		t.Helper()
		var got struct {
			Sites []candidate `json:"sites"`
		}
		w := p.testCall(t, as, "GET", p.editA, "/candidates", nil)
		decodeInto(t, w, &got)
		if got.Sites == nil {
			t.Errorf("no list: %s", w.Body)
		}
		return got.Sites
	}
	reasons := func(cs []candidate) map[string]string {
		out := map[string]string{}
		for _, c := range cs {
			if (c.Reason == "") != c.OK || (c.Text == "") != c.OK || c.EditID == "" || c.URL == "" {
				t.Errorf("%+v", c)
			}
			out[c.Name] = c.Reason
		}
		return out
	}
	want := map[string]string{abNameB: "", "free": "", "closed": "closed", "protected": "password", "app": "type", "empty": "start", "taken": "running", "elsewhere": "running"}
	if got := reasons(list(withToken("sbp_owner"))); !maps.Equal(got, want) {
		t.Errorf("the owner is offered %v, want %v", got, want)
	}
	// An admin: the sites shared with them, of this site's owner only.
	shareWith(t, p.env, p.a.ViewID, store.SiteAdmin{Account: "acct-2"})
	shareWith(t, p.env, free.ViewID, store.SiteAdmin{Account: "acct-2"})
	shareWith(t, p.env, foreign.ViewID, store.SiteAdmin{Account: "acct-2"})
	f.shared["acct-2"] = []string{p.a.ViewID, free.ViewID, foreign.ViewID, protected.ViewID}
	if got, want := reasons(list(withToken("sbp_admin"))), map[string]string{"free": ""}; !maps.Equal(got, want) {
		t.Errorf("an admin is offered %v, want %v", got, want)
	}
	// Whoever holds a password manages this one site.
	if got := list(withPassword(p.pwA)); len(got) != 0 {
		t.Errorf("a holder of the password is offered %v", got)
	}
	f.setPlan("acct-2", false, errors.New("away"))
	wantStatus(t, "an admin whose plan cannot be asked", p.testCall(t, withToken("sbp_admin"), "GET", p.editA, "/candidates", nil), 503)
}

func TestCandidatesWithoutAccounts(t *testing.T) {
	p := newABPair(t, nil)
	w := p.testCall(t, withPassword(p.pwA), "GET", p.editA, "/candidates", nil)
	if strings.TrimSpace(w.Body.String()) != `{"sites":[]}` || w.Code != 200 {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}
