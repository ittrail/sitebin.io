package analytics

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"math/rand/v2"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/store"
)

func pathStep(glob string) store.AnalyticsStep {
	return store.AnalyticsStep{Type: "path", Value: glob}
}

func eventStep(name string) store.AnalyticsStep {
	return store.AnalyticsStep{Type: "event", Value: name}
}

func funnel(id string, window int, steps ...store.AnalyticsStep) store.AnalyticsFunnel {
	return store.AnalyticsFunnel{ID: id, Name: "Funnel " + id, Steps: steps, WindowMinutes: window}
}

// funnels answers qu's funnels with an engine whose fixture days are
// closed and with one that never summarises, and requires both to agree:
// a funnel never comes from a day summary.
func funnels(t *testing.T, dir string, qu Query, fs ...store.AnalyticsFunnel) []FunnelResult {
	t.Helper()
	got, err := newTestEngine().Funnels(dir, qu, fs)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := rawEngine(64<<20).Funnels(dir, qu, fs)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, raw) {
		t.Fatalf("closed days answer\n %+v\na raw engine\n %+v", got, raw)
	}
	return got
}

// goals is funnels' twin for goals.
func goals(t *testing.T, dir string, qu Query, gs []store.AnalyticsGoal) []GoalResult {
	t.Helper()
	got, err := newTestEngine().Goals(dir, qu, gs)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := rawEngine(64<<20).Goals(dir, qu, gs)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, raw) {
		t.Fatalf("closed days answer\n %+v\na raw engine\n %+v", got, raw)
	}
	return got
}

// reached is the number of visitors at each step.
func reached(r FunnelResult) []int {
	out := make([]int, len(r.Steps))
	for i, s := range r.Steps {
		out[i] = s.Visitors
	}
	return out
}

func wantReached(t *testing.T, what string, r FunnelResult, want ...int) {
	t.Helper()
	if got := reached(r); !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: visitors per step = %v, want %v", what, got, want)
	}
}

func TestFunnelWindowFromPreviousStep(t *testing.T) {
	dir := t.TempDir()
	writeRecords(t, dir, time.UTC, []Record{
		// A: each step 50 minutes after the one before, the last 100
		// minutes after the first.
		pv("2026-11-02T10:00:00Z", "A", "/a"),
		pv("2026-11-02T10:50:00Z", "A", "/b"),
		ev("2026-11-02T11:40:00Z", "A", "/b", "done"),
		// B: the third step 70 minutes after the second.
		pv("2026-11-02T10:00:00Z", "B", "/a"),
		pv("2026-11-02T10:50:00Z", "B", "/b"),
		ev("2026-11-02T12:00:00Z", "B", "/b", "done"),
		// C: the second step exactly 60 minutes after the first, the third
		// 61 after the second.
		pv("2026-11-02T10:00:00Z", "C", "/a"),
		pv("2026-11-02T11:00:00Z", "C", "/b"),
		ev("2026-11-02T12:01:00Z", "C", "/b", "done"),
		// D: the second step before the first.
		pv("2026-11-02T09:00:00Z", "D", "/b"),
		pv("2026-11-02T09:10:00Z", "D", "/a"),
		// E: one page view matching both steps of the second funnel.
		pv("2026-11-02T14:00:00Z", "E", "/x/y"),
	})
	qu := days(time.UTC, "2026-11-02", "2026-11-02")
	got := funnels(t, dir, qu,
		funnel("f", 60, pathStep("/a"), pathStep("/b"), eventStep("done")),
		funnel("self", 60, pathStep("/x/*"), pathStep("/x/y")),
	)
	want := []FunnelResult{
		{ID: "f", Name: "Funnel f", Steps: []StepResult{
			{Visitors: 4, Conversion: 1},
			{Visitors: 3, DropOff: 1, Conversion: 0.75},
			{Visitors: 1, DropOff: 2, Conversion: 0.25},
		}},
		// A record never follows itself.
		{ID: "self", Name: "Funnel self", Steps: []StepResult{
			{Visitors: 1, Conversion: 1},
			{Visitors: 0, DropOff: 1, Conversion: 0},
		}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("funnels =\n %+v\nwant\n %+v", got, want)
	}
}

func TestFunnelAnyChainCounts(t *testing.T) {
	dir := t.TempDir()
	writeRecords(t, dir, time.UTC, []Record{
		// A: the first landing leads nowhere; one four hours later goes
		// all the way.
		pv("2026-11-02T09:00:00Z", "A", "/a"),
		pv("2026-11-02T13:00:00Z", "A", "/a"),
		pv("2026-11-02T13:05:00Z", "A", "/b"),
		ev("2026-11-02T13:10:00Z", "A", "/b", "done"),
		// B: the first chain stops at the second step, 140 minutes before
		// the third; a later second step leads to it.
		pv("2026-11-02T09:00:00Z", "B", "/a"),
		pv("2026-11-02T09:10:00Z", "B", "/b"),
		pv("2026-11-02T11:00:00Z", "B", "/a"),
		pv("2026-11-02T11:20:00Z", "B", "/b"),
		ev("2026-11-02T11:30:00Z", "B", "/b", "done"),
	})
	got := funnels(t, dir, days(time.UTC, "2026-11-02", "2026-11-02"),
		funnel("f", 60, pathStep("/a"), pathStep("/b"), eventStep("done")))
	wantReached(t, "any chain", got[0], 2, 2, 2)
	if s := got[0].Steps[2]; s.DropOff != 0 || s.Conversion != 1 {
		t.Fatalf("third step = %+v, want no drop-off and a conversion of 1", s)
	}
}

// TestFunnelQuoteRequest is a funnel on a quote-request site,
// "Landing page → quote": a landing page, the form begun, the form sent.
func TestFunnelQuoteRequest(t *testing.T) {
	vienna, err := time.LoadLocation("Europe/Vienna")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writeRecords(t, dir, vienna, []Record{
		// m1, from a Meta ad: lands, begins the form, sends it.
		pv("2026-11-02T09:00:00+01:00", "m1", "/get-a-quote/", q("utm_source", "meta")),
		ev("2026-11-02T09:04:00+01:00", "m1", "/get-a-quote/", "quote-start", data(map[string]any{"quelle": "meta"})),
		ev("2026-11-02T09:09:00+01:00", "m1", "/get-a-quote/", "quote", data(map[string]any{"paket": "start"})),
		// m2, from Meta: lands on another landing page, begins, never sends.
		pv("2026-11-02T10:00:00+01:00", "m2", "/get-a-quote/salzburg", q("utm_source", "meta")),
		ev("2026-11-02T10:02:00+01:00", "m2", "/get-a-quote/salzburg", "quote-start"),
		// g1, from Google: sends 75 minutes after beginning.
		pv("2026-11-02T11:00:00+01:00", "g1", "/get-a-quote/", q("utm_source", "google")),
		ev("2026-11-02T11:30:00+01:00", "g1", "/get-a-quote/", "quote-start"),
		ev("2026-11-02T12:45:00+01:00", "g1", "/get-a-quote/", "quote"),
		// h1 sends the form from the home page, never from a landing page.
		pv("2026-11-02T12:00:00+01:00", "h1", "/"),
		ev("2026-11-02T12:01:00+01:00", "h1", "/", "quote-start"),
		ev("2026-11-02T12:03:00+01:00", "h1", "/", "quote"),
		// b1 lands and rates; bewerten is no step.
		pv("2026-11-02T14:00:00+01:00", "b1", "/get-a-quote/"),
		ev("2026-11-02T14:05:00+01:00", "b1", "/get-a-quote/", "bewerten"),
		// s1 and s2 land below a landing page: "*" crosses "/", as in Umami.
		// s1 begins and sends, s2 only lands.
		pv("2026-11-02T15:00:00+01:00", "s1", "/get-a-quote/x/"),
		ev("2026-11-02T15:03:00+01:00", "s1", "/get-a-quote/x/", "quote-start"),
		ev("2026-11-02T15:06:00+01:00", "s1", "/get-a-quote/x/", "quote"),
		pv("2026-11-02T16:00:00+01:00", "s2", "/get-a-quote/x/y"),
	})
	f := store.AnalyticsFunnel{
		ID: "landing-quote", Name: "Landing page → quote", WindowMinutes: 60,
		Steps: []store.AnalyticsStep{pathStep("/get-a-quote/*"), eventStep("quote-start"), eventStep("quote")},
	}
	day := days(vienna, "2026-11-02", "2026-11-02")

	got := funnels(t, dir, day, f)[0]
	if got.ID != f.ID || got.Name != f.Name {
		t.Fatalf("result names %q %q", got.ID, got.Name)
	}
	// m1, m2, g1, b1, s1 and s2 landed; m1, m2, g1 and s1 began; m1 and
	// s1 sent within the hour.
	want := []StepResult{
		{Visitors: 6, Conversion: 1},
		{Visitors: 4, DropOff: 2, Conversion: 4.0 / 6},
		{Visitors: 2, DropOff: 2, Conversion: 2.0 / 6},
	}
	if !reflect.DeepEqual(got.Steps, want) {
		t.Fatalf("steps = %+v, want %+v", got.Steps, want)
	}

	// The operator's own report: the Meta visits only.
	meta := day
	meta.Filters = []Filter{{Dim: "utm_source", Value: "meta"}}
	wantReached(t, "utm_source=meta", funnels(t, dir, meta, f)[0], 2, 2, 1)

	// A range from 09:05 leaves m1's landing and its begun form out: the
	// form it sent, in range, follows nothing.
	cut := day
	cut.From = tm("2026-11-02T09:05:00+01:00")
	wantReached(t, "from 09:05", funnels(t, dir, cut, f)[0], 5, 3, 1)
}

func TestFunnelDoesNotLinkAcrossDays(t *testing.T) {
	dir := t.TempDir()
	writeRecords(t, dir, time.UTC, []Record{
		// A lands ten minutes before midnight and finishes ten minutes
		// after: two visitor-days, even under the same id.
		pv("2026-11-02T23:50:00Z", "A", "/a"),
		ev("2026-11-03T00:10:00Z", "A", "/a", "done"),
		// B does both within the next day.
		pv("2026-11-03T00:20:00Z", "B", "/a"),
		ev("2026-11-03T00:30:00Z", "B", "/a", "done"),
	})
	got := funnels(t, dir, days(time.UTC, "2026-11-02", "2026-11-03"), funnel("f", 60, pathStep("/a"), eventStep("done")))
	wantReached(t, "across midnight", got[0], 2, 1)
}

func TestGoalsRate(t *testing.T) {
	dir := t.TempDir()
	writeRecords(t, dir, time.UTC, []Record{
		pv("2026-11-02T10:00:00Z", "A", "/pricing", cc("AT")),
		ev("2026-11-02T10:01:00Z", "A", "/pricing", "signup", cc("AT")),
		ev("2026-11-02T10:02:00Z", "A", "/pricing", "signup", cc("AT")),
		pv("2026-11-02T11:00:00Z", "B", "/pricing", cc("AT")),
		pv("2026-11-02T11:01:00Z", "B", "/pricing", cc("AT")),
		pv("2026-11-02T11:02:00Z", "B", "/pricing/team", cc("AT")),
		pv("2026-11-02T12:00:00Z", "C", "/pricing", cc("DE")),
		pv("2026-11-02T12:01:00Z", "C", "/axb", cc("DE")),
		pv("2026-11-02T12:02:00Z", "C", "/x/a.b", cc("DE")),
		pv("2026-11-02T13:00:00Z", "D", "/", cc("DE")),
		pv("2026-11-02T13:01:00Z", "D", "/pricing/a/b", cc("DE")),
		pv("2026-11-02T13:02:00Z", "D", "/pricing/b/x", cc("DE")),
		pv("2026-11-02T13:03:00Z", "D", "/a.b", cc("DE")),
		// The same id the next day is another visitor.
		pv("2026-11-03T10:00:00Z", "A", "/", cc("DE")),
		ev("2026-11-03T10:01:00Z", "A", "/", "signup", cc("DE")),
	})
	gs := []store.AnalyticsGoal{
		{ID: "signup", Name: "Signed up", Type: "event", Value: "signup"},
		{ID: "pricing", Name: "Saw pricing", Type: "path", Value: "/pricing"},
		{ID: "plan", Name: "Saw a plan", Type: "path", Value: "/pricing/*"},
		{ID: "plan-any", Name: "Saw a plan too", Type: "path", Value: "/pricing/**"},
		{ID: "mid", Name: "Star mid-path", Type: "path", Value: "/p*/b"},
		{ID: "dot", Name: "A literal dot", Type: "path", Value: "/a.b"},
		{ID: "dot-star", Name: "A literal dot and a star", Type: "path", Value: "/a.b*"},
		{ID: "never", Name: "Never", Type: "event", Value: "never"},
		// store refuses a path value without a leading "/": it matches
		// nothing, though "*" would match /pricing.
		{ID: "bad", Name: "No leading slash", Type: "path", Value: "*pricing"},
	}
	result := func(id string, completions, visitors int, rate float64) GoalResult {
		for _, g := range gs {
			if g.ID == id {
				return GoalResult{ID: id, Name: g.Name, Completions: completions, Visitors: visitors, Rate: rate}
			}
		}
		panic(id)
	}
	check := func(what string, got, want []GoalResult) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: goals =\n %+v\nwant\n %+v", what, got, want)
		}
	}
	both := days(time.UTC, "2026-11-02", "2026-11-03")

	// Five visitors: A, B, C and D on the 2nd, A again on the 3rd. The
	// signups carry the path /pricing, but a path goal counts page views.
	// Path values match as Umami's do: "*" (and "**") crosses "/", so
	// /pricing/a/b and /pricing/b/x are plans; a value without "*" is
	// exact, so /pricing/team is not /pricing; the rest is literal, so /axb
	// is neither /a.b nor /a.b*; and a value covers the whole path, so
	// /pricing/b/x is not /p*/b, nor /x/a.b /a.b*.
	check("unfiltered", goals(t, dir, both, gs), []GoalResult{
		result("signup", 3, 2, 0.4),
		result("pricing", 4, 3, 0.6),
		result("plan", 3, 2, 0.4),
		result("plan-any", 3, 2, 0.4),
		result("mid", 1, 1, 0.2),
		result("dot", 1, 1, 0.2),
		result("dot-star", 1, 1, 0.2),
		result("never", 0, 0, 0),
		result("bad", 0, 0, 0),
	})

	// A visit-level filter keeps the Austrian visits: A on the 2nd and B.
	at := both
	at.Filters = []Filter{{Dim: "country", Value: "AT"}}
	check("country=AT", goals(t, dir, at, gs), []GoalResult{
		result("signup", 2, 1, 0.5),
		result("pricing", 3, 2, 1),
		result("plan", 1, 1, 0.5),
		result("plan-any", 1, 1, 0.5),
		result("mid", 0, 0, 0),
		result("dot", 0, 0, 0),
		result("dot-star", 0, 0, 0),
		result("never", 0, 0, 0),
		result("bad", 0, 0, 0),
	})

	// A record-level filter keeps the records on /pricing, the signups of
	// the 2nd among them: A, B and C.
	onPricing := both
	onPricing.Filters = []Filter{{Dim: "path", Value: "/pricing"}}
	check("path=/pricing", goals(t, dir, onPricing, gs), []GoalResult{
		result("signup", 2, 1, 1.0/3),
		result("pricing", 4, 3, 1),
		result("plan", 0, 0, 0),
		result("plan-any", 0, 0, 0),
		result("mid", 0, 0, 0),
		result("dot", 0, 0, 0),
		result("dot-star", 0, 0, 0),
		result("never", 0, 0, 0),
		result("bad", 0, 0, 0),
	})

	// No visitors: a rate of 0, never NaN.
	check("empty range", goals(t, dir, days(time.UTC, "2026-11-05", "2026-11-05"), gs[:1]), []GoalResult{
		result("signup", 0, 0, 0),
	})
}

func TestGoalsByVersion(t *testing.T) {
	dir := testedSite(t)
	gs := []store.AnalyticsGoal{
		{ID: "signup", Name: "Signed up", Type: "event", Value: "signup"},
		{ID: "pricing", Name: "Saw pricing", Type: "path", Value: "/pricing"},
	}
	for stamp, want := range map[string][]GoalResult{
		"k3x9ab:b": {{ID: "signup", Name: "Signed up", Completions: 1, Visitors: 1, Rate: 1.0 / 3}, {ID: "pricing", Name: "Saw pricing", Completions: 1, Visitors: 1, Rate: 1.0 / 3}},
		"k3x9ab:a": {{ID: "signup", Name: "Signed up"}, {ID: "pricing", Name: "Saw pricing"}}, // b signed up in the pause
	} {
		qu := days(time.UTC, "2026-11-02", "2026-11-03", Filter{Dim: "variant", Value: stamp})
		if got := goals(t, dir, qu, gs); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: goals =\n %+v\nwant\n %+v", stamp, got, want)
		}
	}
}

// The count of one goal is the overview's visits and visitors and the goals
// tab's visitors, whatever the range and the filters.
func TestCountGoalAgreesWithTheStatistics(t *testing.T) {
	dir := testedSite(t)
	version := func(stamp string) Filter { return Filter{Dim: "variant", Value: stamp} }
	counted := 0
	for name, qu := range map[string]Query{
		"everybody":      days(time.UTC, "2026-11-02", "2026-11-03"),
		"one day":        days(time.UTC, "2026-11-02", "2026-11-02"),
		"another zone":   days(time.FixedZone("elsewhere", 5*3600), "2026-11-02", "2026-11-03"),
		"part of a day":  {From: tm("2026-11-02T10:01:00Z"), To: tm("2026-11-02T12:00:00Z")},
		"nobody":         days(time.UTC, "2026-10-01", "2026-10-03"),
		"version b":      days(time.UTC, "2026-11-02", "2026-11-03", version("k3x9ab:b")),
		"version a":      days(time.UTC, "2026-11-02", "2026-11-03", version("k3x9ab:a")),
		"another test":   days(time.UTC, "2026-11-02", "2026-11-03", version("q7m2zd:b")),
		"a visit filter": days(time.UTC, "2026-11-02", "2026-11-03", Filter{Dim: "exit", Value: "/late"}),
	} {
		for _, goal := range []store.AnalyticsGoal{
			{Name: "x", Type: "event", Value: "signup"}, {Name: "x", Type: "event", Value: "nothing"},
			{Name: "x", Type: "path", Value: "/pricing"}, {Name: "x", Type: "path", Value: "/*"},
		} {
			ov, gs := overview(t, dir, qu, false).Totals, goals(t, dir, qu, []store.AnalyticsGoal{goal})
			want := GoalCount{ov.Visits, ov.Visitors, gs[0].Visitors}
			got, err := newTestEngine().CountGoal(t.Context(), dir, qu, goal)
			if err != nil || got != want {
				t.Errorf("%s, %s %s: %+v, %v, want %+v", name, goal.Type, goal.Value, got, err, want)
			}
			counted += got.Converted
		}
	}
	if counted == 0 {
		t.Error("nobody ever reached a goal: this says little")
	}
	if _, err := newTestEngine().CountGoal(t.Context(), dir, days(time.UTC, "2026-11-02", "2026-11-03", version("")), store.AnalyticsGoal{Type: "event", Value: "signup"}); !errors.Is(err, ErrBadQuery) {
		t.Errorf("a version without a name: %v", err)
	}
}

// endsAfter is a context that ends once it was asked n times.
type endsAfter struct {
	context.Context
	n int
}

func (c *endsAfter) Err() error {
	if c.n--; c.n < 0 {
		return context.Canceled
	}
	return nil
}

// A month of a busy site takes a while to read. The count reads each day once
// and nothing but the day, and it stops between two days when nobody waits for
// it any more.
func TestCountGoalReadsNoMoreThanItNeeds(t *testing.T) {
	dir, dates := t.TempDir(), []string{"2026-11-02", "2026-11-03", "2026-11-04", "2026-11-05"}
	for _, date := range dates {
		writeDay(t, dir, date, []Record{pv(date+"T09:00:00Z", "a", "/")})
	}
	goal, qu := store.AnalyticsGoal{Name: "x", Type: "path", Value: "/"}, days(time.UTC, dates[0], dates[3])
	e := newTestEngine()
	if got, err := e.CountGoal(t.Context(), dir, qu, goal); err != nil || got != (GoalCount{4, 4, 4}) {
		t.Fatalf("%+v, %v", got, err)
	}
	for _, date := range dates {
		if _, err := os.Stat(summaryFile(dir, date)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s was summarised for a count that does not use it (%v)", date, err)
		}
	}
	for left := range 7 { // the four days, and one on each side
		e := newTestEngine()
		got, err := e.CountGoal(&endsAfter{t.Context(), left}, dir, qu, goal)
		if done := left == 6; done != (err == nil) || !done && (!errors.Is(err, context.Canceled) || got != GoalCount{}) {
			t.Errorf("ended after %d days: %+v, %v", left, got, err)
		}
		if read := len(e.items); read != min(max(left-1, 0), len(dates)) {
			t.Errorf("ended after %d days: %d day files read", left, read)
		}
	}
}

func TestFunnelAndGoalJSON(t *testing.T) {
	b, err := json.Marshal([]FunnelResult{{ID: "f", Name: "F", Steps: []StepResult{{Visitors: 2, Conversion: 1}, {Visitors: 1, DropOff: 1, Conversion: 0.5}}}})
	if err != nil {
		t.Fatal(err)
	}
	if want := `[{"id":"f","name":"F","steps":[{"visitors":2,"drop_off":0,"conversion":1},{"visitors":1,"drop_off":1,"conversion":0.5}]}]`; string(b) != want {
		t.Fatalf("funnel JSON:\n got %s\nwant %s", b, want)
	}
	b, _ = json.Marshal([]GoalResult{{ID: "g", Name: "G", Completions: 3, Visitors: 2, Rate: 0.4}})
	if want := `[{"id":"g","name":"G","completions":3,"visitors":2,"rate":0.4}]`; string(b) != want {
		t.Fatalf("goal JSON:\n got %s\nwant %s", b, want)
	}

	// No definitions answer an empty list, not null.
	dir := t.TempDir()
	qu := days(time.UTC, "2026-11-02", "2026-11-02")
	fs, err := newTestEngine().Funnels(dir, qu, nil)
	if err != nil {
		t.Fatal(err)
	}
	gs, err := newTestEngine().Goals(dir, qu, nil)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(fs); string(b) != "[]" {
		t.Fatalf("no funnels = %s", b)
	}
	if b, _ := json.Marshal(gs); string(b) != "[]" {
		t.Fatalf("no goals = %s", b)
	}
}

// Whoever asks whether a site has the page of a goal gets the answer the
// goal's count gives.
func TestPathMatcher(t *testing.T) {
	for _, tc := range []struct {
		value, path string
		want        bool
	}{
		{"/thanks", "/thanks", true},
		{"/thanks", "/thanks/", false},
		{"/thanks.html", "/thanksXhtml", false},
		{"/order/*", "/order/", true},
		{"/order/*", "/order/a/b.html", true},
		{"/order/*", "/order", false},
		{"/*/done", "/a/b/done", true},
		{"/*/done", "/done", false}, // the two slashes are not one
		{"/a*a", "/a", false},
		{"/a*a", "/aa", true},
		{"/**/x", "//x", true},
		{"/*ab*ab", "/ab", false},
		{"/*ab*b", "/abab", true},
		{"/*.html", "/a\nb.html", true},
		{"/*.html", "/a.html/", false},
		{"thanks", "thanks", false}, // no path
	} {
		if got := PathMatcher(tc.value)(tc.path); got != tc.want {
			t.Errorf("%q matches %q: %v, want %v", tc.value, tc.path, got, tc.want)
		}
	}
}

// A star is what ".*" is to a regular expression, whatever stands around it.
func TestPathMatcherIsTheRegularExpression(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	word := func(abc []string, n int) string {
		var b strings.Builder
		for range rng.IntN(n + 1) {
			b.WriteString(abc[rng.IntN(len(abc))])
		}
		return b.String()
	}
	matched := 0
	for range 20_000 {
		value := "/" + word([]string{"a", "b", "/", ".", "*", "*", "é"}, 8)
		var parts []string
		for _, part := range strings.Split(value, "*") {
			parts = append(parts, regexp.QuoteMeta(part))
		}
		re, matches := regexp.MustCompile(`(?s)^`+strings.Join(parts, ".*")+`$`), PathMatcher(value)
		for range 10 {
			path := "/" + word([]string{"a", "b", "/", ".", "é", "\n", "\xc3"}, 8)
			want := re.MatchString(path)
			if got := matches(path); got != want {
				t.Fatalf("%q matches %q: %v, want %v", value, path, got, want)
			}
			if want {
				matched++
			}
		}
	}
	if matched < 1000 {
		t.Errorf("only %d matches: the words say little", matched)
	}
}

// Every page view of a query is held against a goal's path, so a path full of
// stars must not cost much more than any other.
func TestAPathFullOfStarsIsMatchedFast(t *testing.T) {
	matches := PathMatcher("/" + strings.Repeat("*a", 140) + "*") // the path has a hundred
	path, began := "/"+strings.Repeat("ab", 100)+".html", time.Now()
	for i := range 100_000 {
		if matches(path) {
			t.Fatal("it matches")
		}
		if took := time.Since(began); took > 5*time.Second {
			t.Fatalf("%d paths took %v", i+1, took)
		}
	}
}
