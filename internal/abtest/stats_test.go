package abtest

import (
	"math"
	"math/rand/v2"
	"testing"
)

func TestCompare(t *testing.T) {
	const tolerance = 0.0001 // points
	for _, tc := range []struct {
		a, b            Count
		diff, low, high float64 // points
		verdict         string
	}{
		{Count{1240, 38}, Count{1198, 60}, 1.9432, -0.5062, 4.3927, "open"},
		{Count{2500, 75}, Count{2500, 150}, 2.9976, 1.1775, 4.8177, "higher"},
		{Count{5000, 150}, Count{5000, 150}, 0, -1.0885, 1.0885, "open"},
		{Count{2500, 150}, Count{2500, 75}, -2.9976, -4.8177, -1.1775, "lower"},
		{Count{900, 27}, Count{100, 9}, 6.6997, -3.2162, 16.6157, "open"},
	} {
		r := Compare(tc.a, tc.b)
		if !r.Enough || r.Verdict != tc.verdict {
			t.Errorf("%v against %v: enough %v, verdict %q, want %q", tc.a, tc.b, r.Enough, r.Verdict, tc.verdict)
		}
		for _, v := range []struct {
			name      string
			got, want float64
		}{{"diff", r.Diff, tc.diff}, {"low", r.Low, tc.low}, {"high", r.High, tc.high}} {
			if !(math.Abs(100*v.got-v.want) <= tolerance) { // a NaN fails too
				t.Errorf("%v against %v: %s = %.5f points, want %.4f", tc.a, tc.b, v.name, 100*v.got, v.want)
			}
		}
	}
}

// Too few visitors, or too few conversions: no numbers, so nobody can show
// them by mistake.
func TestCompareTooFew(t *testing.T) {
	want := Result{Verdict: "too_few"}
	for _, tc := range [][2]Count{
		{{100, 0}, {100, 0}},
		{{99, 20}, {500, 20}},
		{{500, 20}, {99, 20}},
		{{100, 5}, {100, 4}},
		{{0, 0}, {0, 0}},
		{{0, 0}, {5000, 900}},
	} {
		if r := Compare(tc[0], tc[1]); r != want {
			t.Errorf("%v against %v = %+v, want %+v", tc[0], tc[1], r, want)
		}
	}
	if r := Compare(Count{100, 5}, Count{100, 5}); !r.Enough || r.Verdict != "open" {
		t.Errorf("exactly 100 visitors each and 10 conversions = %+v, want enough and open", r)
	}
}

func TestCompareStaysInRange(t *testing.T) {
	if r := Compare(Count{100, 0}, Count{100, 100}); r.High != 1 || r.Verdict != "higher" {
		t.Errorf("nobody against everybody = %+v, want High cut to 1", r)
	}
	if r := Compare(Count{100, 100}, Count{100, 0}); r.Low != -1 || r.Verdict != "lower" {
		t.Errorf("everybody against nobody = %+v, want Low cut to -1", r)
	}
	// The two counts of a version are read one after the other, so a visitor
	// may convert in between: more conversions than visitors are all of them.
	if got, want := Compare(Count{100, 10}, Count{100, 103}), Compare(Count{100, 10}, Count{100, 100}); got != want {
		t.Errorf("103 of 100 = %+v, want the answer for 100 of 100, %+v", got, want)
	}
	counts := []Count{{-1, -1}, {0, 0}, {0, 5}, {1, 1}, {100, -5}, {100, 0}, {100, 50}, {100, 100}, {100, 1000}, {math.MaxInt32, 7}, {math.MaxInt32, math.MaxInt32}}
	for _, a := range counts {
		for _, b := range counts {
			r := Compare(a, b)
			for _, v := range []float64{r.Diff, r.Low, r.High} {
				if !(v >= -1 && v <= 1) {
					t.Errorf("%v against %v = %+v", a, b, r)
				}
			}
			if !(r.Low <= r.Diff && r.Diff <= r.High) {
				t.Errorf("%v against %v: the difference lies outside its range: %+v", a, b, r)
			}
		}
	}
}

func TestDetectable(t *testing.T) {
	for _, tc := range []struct {
		rate   float64
		nA, nB int
		want   float64
	}{
		{0.03, 1000, 1000, 0.0671},
		{0.03, 5000, 5000, 0.0453},
		{0.10, 1000, 250, 0.2068},
		{0.05, 300, 300, 0.1447},
	} {
		got, ok := Detectable(tc.rate, tc.nA, tc.nB)
		if !ok || !(math.Abs(got-tc.want) <= 0.0005) {
			t.Errorf("Detectable(%v, %d, %d) = %.5f, %v, want %.4f", tc.rate, tc.nA, tc.nB, got, ok, tc.want)
		}
	}
}

func TestDetectableNone(t *testing.T) {
	for _, tc := range []struct {
		name   string
		rate   float64
		nA, nB int
	}{
		{"no visitors", 0.05, 0, 0},
		{"no visitors in A", 0.05, 0, 1000},
		{"no visitors in B", 0.05, 1000, 0},
		{"negative visitors", 0.05, -10, 1000},
		{"a handful of visitors", 0.05, 5, 5},
		{"no room above the rate", 0.99, 1000, 1000},
		{"everybody converts already", 1, 5000, 5000},
		{"a rate over 1", 1.2, 5000, 5000},
		{"a negative rate", -0.1, 5000, 5000},
		{"no rate", math.NaN(), 5000, 5000},
	} {
		if got, ok := Detectable(tc.rate, tc.nA, tc.nB); ok || got != 0 {
			t.Errorf("%s: Detectable = %v, %v, want 0, false", tc.name, got, ok)
		}
	}
	// A page nobody converts on yet still has an answer.
	if got, ok := Detectable(0, 1000, 1000); !ok || !(got > 0 && got < 0.05) {
		t.Errorf("Detectable(0, 1000, 1000) = %v, %v", got, ok)
	}
}

// Owners look every day and stop when it looks good. Two identical versions,
// read daily for eight weeks, must almost never show a difference; the
// ordinary 95 % interval on the same visitors does so far more often, which
// proves that the simulation can tell the two apart.
func TestCompareHoldsWhenReadEveryDay(t *testing.T) {
	if testing.Short() {
		t.Skip("simulates two million visitors")
	}
	const (
		tests, days, visitorsPerDay = 400, 56, 100
		rate                        = 0.05
		allowed                     = tests * 5 / 100
	)
	rng := rand.New(rand.NewPCG(1, 2))
	shown, ordinary := 0, 0
	for range tests {
		var a, b Count
		wrong, wrongOrdinary := false, false
		for range days {
			for range visitorsPerDay {
				v := &a
				if rng.IntN(2) == 1 {
					v = &b
				}
				v.Visitors++
				if rng.Float64() < rate {
					v.Converted++
				}
			}
			r := Compare(a, b)
			if r.Verdict != "open" && r.Verdict != "too_few" {
				wrong = true
			}
			if r.Enough {
				pA, pB := float64(a.Converted)/float64(a.Visitors), float64(b.Converted)/float64(b.Visitors)
				se := math.Sqrt(pA*(1-pA)/float64(a.Visitors) + pB*(1-pB)/float64(b.Visitors))
				wrongOrdinary = wrongOrdinary || math.Abs(pB-pA) > 1.96*se
			}
		}
		if wrong {
			shown++
		}
		if wrongOrdinary {
			ordinary++
		}
	}
	t.Logf("of %d tests of identical versions, %d ever showed a difference; an ordinary interval %d", tests, shown, ordinary)
	if shown > allowed {
		t.Errorf("%d of %d tests of identical versions showed a difference, at most %d may", shown, tests, allowed)
	}
	if ordinary <= allowed {
		t.Errorf("the ordinary interval was wrong in only %d of %d tests: the simulation proves nothing", ordinary, tests)
	}
}
