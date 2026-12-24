package httpapi

import (
	"strings"
	"testing"
)

func TestAnalyticsExcluded(t *testing.T) {
	long := "/" + strings.Repeat("a", maxExcludePath)
	for _, c := range []struct {
		patterns, paths []string
		want            bool
	}{
		{nil, []string{"/a"}, false},
		{nil, []string{long}, false},
		{[]string{"/admin/**"}, []string{"/admin/x", "/admin/x"}, true},
		{[]string{"/admin/**"}, []string{"/shop/admin/x", "/admin/x"}, true}, // below a mount
		{[]string{"/shop/admin/**"}, []string{"/shop/admin/x", "/admin/x"}, true},
		{[]string{"/admin/**"}, []string{"/a", "/a"}, false},
		{[]string{"/admin/**"}, nil, false},
		// Too long to be compared: not counted, as the promise is not to count.
		{[]string{"/admin/**"}, []string{long, long}, true},
		{[]string{"/admin/**"}, []string{long[:maxExcludePath], long[:maxExcludePath]}, false},
	} {
		if got := analyticsExcluded(c.patterns, c.paths...); got != c.want {
			t.Errorf("%q, %.40q = %v, want %v", c.patterns, c.paths, got, c.want)
		}
	}
}
