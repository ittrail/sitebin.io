package abtest

import "math"

const (
	// alpha is the chance that the range ever misses the true difference,
	// over the whole life of a test.
	alpha = 0.05
	// mixture tunes for which size of test the range is best. Compared with an
	// ordinary interval it is tightest at about eight times this effective
	// number of visitors (see spread), some 800 visitors in each version.
	mixture = 50
	// MinVisitors in each version and minConverted in both together make a
	// result readable. The range is valid without them.
	MinVisitors  = 100
	minConverted = 10
	// power80 is the normal quantile of an 80 % chance to see a difference
	// that exists.
	power80 = 0.8416
)

// Count is what one version of a test has seen: its visitors, and those of
// them who reached the goal.
type Count struct{ Visitors, Converted int }

// Result compares version B with version A. Diff is the difference of the
// two rates, B minus A, and [Low, High] the range the true difference lies
// in, all as shares (0.02 is 2 points) within [-1, 1].
//
// Verdict is "open" while the range holds 0, "higher" or "lower" when B's
// rate lies above or below A's, and "too_few" when the counts are too small
// to read. Then Enough is false and the numbers are 0.
type Result struct {
	Enough          bool
	Diff, Low, High float64
	Verdict         string
}

// Compare compares the two versions of a test. Its range is a 95 %
// confidence sequence (a normal mixture), not an ordinary 95 % interval: it
// holds at every moment of the test at once, so reading the result every day
// and ending the test when it looks clear does not make it wrong. The price
// is a wider range.
func Compare(a, b Count) Result {
	a, b = a.bounded(), b.bounded()
	if a.Visitors < MinVisitors || b.Visitors < MinVisitors || a.Converted+b.Converted < minConverted {
		return Result{Verdict: "too_few"}
	}
	rateA, rateB := a.rate(), b.rate()
	_, half := spread(rateA, rateB, a.Visitors, b.Visitors)
	diff := rateB - rateA
	r := Result{Enough: true, Diff: diff, Low: max(diff-half, -1), High: min(diff+half, 1), Verdict: "open"}
	switch {
	case r.Low > 0:
		r.Verdict = "higher"
	case r.High < 0:
		r.Verdict = "lower"
	}
	return r
}

// bounded holds the converted visitors within the visitors: the two are
// counted one after the other, and a visitor may arrive in between.
func (c Count) bounded() Count {
	c.Visitors = max(c.Visitors, 0)
	c.Converted = min(max(c.Converted, 0), c.Visitors)
	return c
}

// rate is the share of visitors who converted, drawn slightly towards one
// half, so that 0 of 100 does not claim to be exactly 0.
func (c Count) rate() float64 { return float64(c.Converted+1) / float64(c.Visitors+2) }

// spread is the standard error of the difference between two rates, and half
// the width of its range. Both versions need a visitor.
func spread(rateA, rateB float64, visitorsA, visitorsB int) (se, half float64) {
	nA, nB := float64(visitorsA), float64(visitorsB)
	se = math.Sqrt(rateA*(1-rateA)/(nA+2) + rateB*(1-rateB)/(nB+2))
	n := nA * nB / (nA + nB) // the effective number of visitors
	return se, se * math.Sqrt((1+mixture/n)*(2*math.Log(1/alpha)+math.Log(1+n/mixture)))
}

// Detectable is the forecast before a test: with A at rate and this many
// visitors in each version, the smallest higher rate of B that Compare's
// range would show as higher in 80 % of tests. It is false when no rate up
// to 1 would. It knows the range only: that each version has the MinVisitors
// Compare asks for is the caller's to check.
func Detectable(rate float64, visitorsA, visitorsB int) (float64, bool) {
	if visitorsA <= 0 || visitorsB <= 0 || !(rate >= 0 && rate < 1) { // refuses a NaN too
		return 0, false
	}
	shows := func(q float64) bool {
		se, half := spread(rate, q, visitorsA, visitorsB)
		return q-rate >= half+power80*se
	}
	// The margin q-rate-half-power80*se is a convex function of q that is not
	// positive at rate, so it crosses zero upwards at most once: the first
	// step that shows brackets the smallest rate that does.
	const step = 0.001
	low, high := rate, rate
	for !shows(high) || high == rate {
		if high >= 1 {
			return 0, false
		}
		low, high = high, min(high+step, 1)
	}
	for range 40 {
		if mid := (low + high) / 2; shows(mid) {
			high = mid
		} else {
			low = mid
		}
	}
	return high, true
}
