package store

import (
	"math/rand/v2"
	"regexp"
	"strings"
	"testing"
	"time"
)

func validAnalytics() Analytics {
	return Analytics{
		Enabled:   true,
		Mode:      "script",
		Timezone:  "Europe/Vienna",
		Addresses: []string{"a.sitebin.app"},
		Exclude:   []string{"/admin/**"},
		Query:     []string{"utm_source"},
		Funnels: []AnalyticsFunnel{{ID: "f1", Name: "Signup", WindowMinutes: 60,
			Steps: []AnalyticsStep{{"path", "/a"}, {"event", "signup"}}}},
		Goals: []AnalyticsGoal{{ID: "g1", Name: "Signed up", Type: "event", Value: "signup"}},
	}
}

func TestAnalyticsValidate(t *testing.T) {
	addrs := []string{"a.sitebin.app", "b.example"}
	many := func(n int, s string) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = s
		}
		return out
	}
	tests := []struct {
		name  string
		mod   func(a *Analytics)
		field string
	}{
		{"valid", func(a *Analytics) {}, ""},
		{"empty mode ok", func(a *Analytics) { a.Mode = "" }, ""},
		{"bad mode", func(a *Analytics) { a.Mode = "pixel" }, "mode"},
		{"Local zone", func(a *Analytics) { a.Timezone = "Local" }, "timezone"},
		{"bad zone", func(a *Analytics) { a.Timezone = "Mars/Olympus" }, "timezone"},
		{"foreign address", func(a *Analytics) { a.Addresses = []string{"evil.example"} }, "addresses"},
		{"51 excludes", func(a *Analytics) { a.Exclude = many(51, "/x") }, "exclude"},
		{"exclude no slash", func(a *Analytics) { a.Exclude = []string{"admin"} }, "exclude"},
		{"query with space", func(a *Analytics) { a.Query = []string{"a b"} }, "query"},
		{"21 funnels", func(a *Analytics) {
			a.Funnels = nil
			for i := 0; i < 21; i++ {
				a.Funnels = append(a.Funnels, AnalyticsFunnel{ID: string(rune('a' + i)), Name: "n", WindowMinutes: 60,
					Steps: []AnalyticsStep{{"path", "/a"}, {"path", "/b"}}})
			}
		}, "funnels"},
		{"one step", func(a *Analytics) { a.Funnels[0].Steps = a.Funnels[0].Steps[:1] }, "funnels"},
		{"window 0", func(a *Analytics) { a.Funnels[0].WindowMinutes = 0 }, "funnels"},
		{"window 1441", func(a *Analytics) { a.Funnels[0].WindowMinutes = 1441 }, "funnels"},
		{"window 1440", func(a *Analytics) { a.Funnels[0].WindowMinutes = 1440 }, ""},
		{"step type x", func(a *Analytics) { a.Funnels[0].Steps[0].Type = "x" }, "funnels"},
		{"bad glob step", func(a *Analytics) { a.Funnels[0].Steps[0].Value = "nope" }, "funnels"},
		{"31 goals", func(a *Analytics) {
			a.Goals = nil
			for i := 0; i < 31; i++ {
				a.Goals = append(a.Goals, AnalyticsGoal{ID: string(rune('a' + i)), Name: "n", Type: "event", Value: "e"})
			}
		}, "goals"},
		{"goal bad type", func(a *Analytics) { a.Goals[0].Type = "x" }, "goals"},
		{"goal empty name", func(a *Analytics) { a.Goals[0].Name = "" }, "goals"},
		{"funnel id upper", func(a *Analytics) { a.Funnels[0].ID = "F1" }, "funnels"},
		{"funnel id 41", func(a *Analytics) { a.Funnels[0].ID = strings.Repeat("a", 41) }, "funnels"},
		{"funnel name 101", func(a *Analytics) { a.Funnels[0].Name = strings.Repeat("n", 101) }, "funnels"},
		{"funnel name 100", func(a *Analytics) { a.Funnels[0].Name = strings.Repeat("n", 100) }, ""},
		{"goal id space", func(a *Analytics) { a.Goals[0].ID = "a b" }, "goals"},
		{"goal name 101", func(a *Analytics) { a.Goals[0].Name = strings.Repeat("n", 101) }, "goals"},
		// Event names count in characters, as the recorder counts them: a
		// German name of 50 characters (more bytes, for the umlauts) is fine,
		// 51 is not.
		{"goal event of 50 characters with umlauts", func(a *Analytics) {
			a.Goals[0].Value = strings.Repeat("Ä", 10) + strings.Repeat("ü", 10) + strings.Repeat("anfrage-", 3) + "größe!"
		}, ""},
		{"funnel event of 50 characters with umlauts", func(a *Analytics) {
			a.Funnels[0].Steps[1].Value = "Bestellbestätigung für Größenänderung übermittelt!"
		}, ""},
		{"goal event of 51 characters", func(a *Analytics) { a.Goals[0].Value = strings.Repeat("ö", 51) }, "goals"},
		{"dup funnel id", func(a *Analytics) { a.Funnels = append(a.Funnels, a.Funnels[0]) }, "funnels"},
		{"dup goal id", func(a *Analytics) { a.Goals = append(a.Goals, a.Goals[0]) }, "goals"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := validAnalytics()
			tc.mod(&a)
			field, err := a.Validate(addrs)
			if field != tc.field || (field == "") != (err == nil) {
				t.Fatalf("got (%q, %v), want field %q", field, err, tc.field)
			}
		})
	}
}

func TestGlobMatch(t *testing.T) {
	tests := []struct {
		pat, path string
		want      bool
	}{
		{"/kinder/**", "/kinder/a/b", true},
		{"/kinder/**", "/kinder/", true},
		{"/kinder/**", "/kinderx", false},
		{"/*/kids/**", "/en/kids/x", true},
		{"/*/kids/**", "/en/x/kids/x", false},
		{"/get-a-quote/*", "/get-a-quote/", true},
		{"/get-a-quote/*", "/get-a-quote/x", true},
		{"/get-a-quote/*", "/get-a-quote/x/y", false},
		{"/kinder/", "/kinder/", true},
		{"/kinder/", "/kinder", false},
		{"/a.b", "/axb", false},
	}
	for _, tc := range tests {
		if got := GlobMatch(tc.pat, tc.path); got != tc.want {
			t.Errorf("GlobMatch(%q, %q) = %v, want %v", tc.pat, tc.path, got, tc.want)
		}
		g, ok := CompileGlob(tc.pat)
		if !ok || g.Match(tc.path) != tc.want {
			t.Errorf("CompileGlob(%q).Match(%q) disagrees (ok=%v)", tc.pat, tc.path, ok)
		}
	}
	if GlobOK("kinder") || GlobOK("") || !GlobOK("/x/**") {
		t.Error("GlobOK wrong")
	}
	if GlobMatch("nope", "nope") {
		t.Error("an invalid pattern must not match")
	}
}

func TestWithStatsLockMissingSite(t *testing.T) {
	st := newTestStore(t)
	called := false
	found, err := st.WithStatsLock("doesnotexist", func(string) error { called = true; return nil })
	if found || err != nil || called {
		t.Fatalf("found=%v err=%v called=%v", found, err, called)
	}
}

func TestWithStatsLockExistingSiteAndSetters(t *testing.T) {
	st := newTestStore(t)
	site, _, err := st.Create()
	if err != nil {
		t.Fatal(err)
	}
	var dir string
	found, err := st.WithStatsLock(site.ViewID, func(d string) error { dir = d; return nil })
	if !found || err != nil || dir != site.Dir() {
		t.Fatalf("found=%v err=%v dir=%q", found, err, dir)
	}
	a := validAnalytics()
	if err := st.SetAnalytics(site, &a); err != nil {
		t.Fatal(err)
	}
	if site.Meta.Analytics == nil || !site.Meta.Analytics.Enabled {
		t.Fatal("analytics not stored")
	}
	if err := st.SetAnalytics(site, nil); err != nil || site.Meta.Analytics != nil {
		t.Fatalf("clear: %v", err)
	}
	v := true
	if err := st.SetQuotaAnalytics(site, &v); err != nil || site.Meta.QuotaAnalytics == nil || !*site.Meta.QuotaAnalytics {
		t.Fatalf("quota set: %v", err)
	}
	if err := st.SetQuotaAnalytics(site, nil); err != nil || site.Meta.QuotaAnalytics != nil {
		t.Fatalf("quota clear: %v", err)
	}
}

// AnalyticsZone is the one statement of a site's zone, for collection, the
// API and the sweep's retention alike.
func TestMetaAnalyticsZone(t *testing.T) {
	for _, tc := range []struct {
		name string
		a    *Analytics
		def  string
		want string
	}{
		{"no settings", nil, "Europe/Vienna", "Europe/Vienna"},
		{"no zone of its own", &Analytics{Enabled: true}, "Europe/Vienna", "Europe/Vienna"},
		{"its own zone", &Analytics{Timezone: "America/New_York"}, "Europe/Vienna", "America/New_York"},
		{"no default", nil, "", "UTC"},
		{"never the server's own", &Analytics{Timezone: "Local"}, "Europe/Vienna", "UTC"},
		{"a name that does not load", &Analytics{Timezone: "Mars/Olympus"}, "Europe/Vienna", "UTC"},
	} {
		if got := (Meta{Analytics: tc.a}).AnalyticsZone(tc.def).String(); got != tc.want {
			t.Errorf("%s: zone = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The matcher answers what the pattern's regular expression answers.
func TestGlobIsItsRegularExpression(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	pick := func(from string, n int) string {
		b := make([]byte, n)
		for i := range b {
			b[i] = from[rng.IntN(len(from))]
		}
		return string(b)
	}
	matched := 0
	for range 40_000 {
		pat := "/" + pick("ab/***", rng.IntN(12))
		if rng.IntN(20) == 0 {
			pat = "/" + pick("ab*", 60+rng.IntN(20)) + "**" + pick("ab", 3) // over a word's 64 places
		}
		path := "/" + pick("aab/.\n", rng.IntN(14))
		if rng.IntN(2) == 0 {
			// one that has a chance: the pattern with its stars filled in
			path = regexp.MustCompile(`\*+`).ReplaceAllStringFunc(pat, func(stars string) string {
				if len(stars) > 1 {
					return pick("ab/", rng.IntN(4))
				}
				return pick("ab", rng.IntN(4))
			})
		}
		re := regexp.QuoteMeta(pat)
		re = regexp.MustCompile(`(\\\*){2,}`).ReplaceAllString(re, "\x00")
		re = strings.ReplaceAll(strings.ReplaceAll(re, `\*`, "[^/]*"), "\x00", ".*")
		want := regexp.MustCompile(`(?s)^` + re + `$`).MatchString(path)
		g, ok := CompileGlob(pat)
		if !ok {
			t.Fatalf("CompileGlob(%q) refused", pat)
		}
		if got := g.Match(path); got != want {
			t.Fatalf("%q against %q = %v, want %v", pat, path, got, want)
		}
		if want {
			matched++
		}
	}
	if matched < 5000 {
		t.Errorf("only %d of the pairs match: the test says little", matched)
	}
}

// What a pattern holds does not decide what a page view costs.
func TestGlobCostsTheSameForEveryPattern(t *testing.T) {
	path := "/" + strings.Repeat("a", 1<<14)
	for _, pat := range []string{
		"/" + strings.Repeat("*a", 149) + "b",
		"/" + strings.Repeat("**a", 99) + "b",
	} {
		g, ok := CompileGlob(pat)
		if !ok {
			t.Fatalf("CompileGlob refused a pattern of %d bytes", len(pat))
		}
		re := regexp.MustCompile("^" + strings.NewReplacer("**", ".*", "*", "[^/]*").Replace(pat) + "$")
		// Against a regular expression on the same machine, not against a clock.
		var expression, took time.Duration
		for try := 0; try < 5 && took >= expression; try++ {
			began := time.Now()
			if re.MatchString(path) {
				t.Fatal("the expression matches a path without its last letter")
			}
			expression, began = time.Since(began), time.Now()
			for range 10 {
				if g.Match(path) {
					t.Fatal("matched a path without its last letter")
				}
			}
			took = time.Since(began)
		}
		if took >= expression {
			t.Errorf("%.12q: ten times took %v, a regular expression once %v", pat, took, expression)
		}
	}
}
