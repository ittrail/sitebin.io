package analytics

import (
	"context"
	"errors"
	"math/rand/v2"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/store"
)

func pathMatches(value, path string) bool {
	t := newTarget("path", value)
	return t.matches(&Record{K: "p", P: path})
}

// A star of a goal's path is what ".*" is to a regular expression, whatever
// stands around it.
func TestPathValueIsItsRegularExpression(t *testing.T) {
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
		value := "/" + word([]string{"a", "b", "/", ".", "*", "*"}, 8)
		var parts []string
		for _, part := range strings.Split(value, "*") {
			parts = append(parts, regexp.QuoteMeta(part))
		}
		re := regexp.MustCompile(`(?s)^` + strings.Join(parts, ".*") + `$`)
		for range 5 {
			path := "/" + word([]string{"a", "b", "/", ".", "\n"}, 8)
			want := re.MatchString(path)
			if got := pathMatches(value, path); got != want {
				t.Fatalf("%q matches %q: %v, want %v", value, path, got, want)
			}
			if want {
				matched++
			}
		}
	}
	if matched < 500 {
		t.Errorf("only %d matches: the words say little", matched)
	}
}

// Every page view of a query is held against the path of a goal or a step, so
// one full of stars must not cost much more than any other.
func TestPathValueFullOfStarsIsMatchedFast(t *testing.T) {
	value, path := "/"+strings.Repeat("*a", 140)+"*", "/"+strings.Repeat("ab", 100)+".html" // the path has a hundred
	goal, rec := newTarget("path", value), &Record{K: "p", P: path}
	re := regexp.MustCompile(`(?s)^` + strings.ReplaceAll(value, "*", ".*") + `$`)
	// Against a regular expression on the same machine, not against a clock.
	var expression, took time.Duration
	for range 5 {
		began := time.Now()
		for range 200 {
			if re.MatchString(path) {
				t.Fatal("the expression matches")
			}
		}
		expression, began = time.Since(began), time.Now()
		for range 2000 {
			if goal.matches(rec) {
				t.Fatal("it matches")
			}
		}
		if took = time.Since(began); took < expression {
			return
		}
	}
	t.Errorf("2000 paths took %v, 200 with a regular expression %v", took, expression)
}

// A query ends with the request that asked it.
func TestQueriesEndWithTheirContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	e, dir := newTestEngine(), t.TempDir()
	to := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
	q := Query{From: to.AddDate(0, 0, -2), To: to, Loc: time.UTC, Context: ctx}
	_, overview := e.Overview(dir, q, true)
	_, _, table := e.Table(dir, q, "path", 10, 0)
	_, data := e.EventData(dir, q, "x")
	_, funnels := e.Funnels(dir, q, []store.AnalyticsFunnel{{ID: "f", Steps: []store.AnalyticsStep{{Type: "path", Value: "/"}}}})
	_, goals := e.Goals(dir, q, []store.AnalyticsGoal{{ID: "g", Type: "path", Value: "/"}})
	for name, err := range map[string]error{"overview": overview, "table": table, "event data": data, "funnels": funnels, "goals": goals} {
		if !errors.Is(err, context.Canceled) {
			t.Errorf("%s = %v, want the context's error", name, err)
		}
	}
	q.Context = nil
	if _, err := e.Overview(dir, q, false); err != nil {
		t.Errorf("without a context: %v", err)
	}
}
