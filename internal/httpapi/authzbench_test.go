package httpapi

import (
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/internal/store"
)

// BenchmarkAuthz is authz's answer for a file site, which every content
// request of every site waits for. reads/op are the process's read calls
// (Linux only): a file read more or less shows there, whatever the page cache
// makes of its time.
func BenchmarkAuthz(b *testing.B) {
	e := newEnv(b, nil)
	site, other := benchSite(b, e), benchSite(b, e)
	uris := []string{"/", "/style.css", "/nothing.html"}
	for _, uri := range uris {
		b.Run("without a test"+uri, func(b *testing.B) { benchAuthz(b, e, viewHost(site), uri) })
	}
	if err := e.st.UpdateObserved(site, func(m *store.Meta) error {
		m.Analytics = &store.Analytics{Enabled: true}
		return nil
	}); err != nil {
		b.Fatal(err)
	}
	if err := e.st.StartTest(site, other, store.Test{
		ID:       "k3x9ab",
		Goal:     store.AnalyticsGoal{Name: "Enquiry sent", Type: "event", Value: "sitebin:form"},
		Versions: []store.TestVersion{{Key: "b", Site: other.ViewID, Share: 50}},
	}, nil); err != nil {
		b.Fatal(err)
	}
	for _, uri := range uris {
		b.Run("with a test"+uri, func(b *testing.B) { benchAuthz(b, e, viewHost(site), uri) })
	}
	for _, uri := range uris {
		b.Run("the other site"+uri, func(b *testing.B) { benchAuthz(b, e, viewHost(other), uri) })
	}
}

func benchSite(b *testing.B, e *env) *store.Site {
	b.Helper()
	site, _, err := e.st.Create()
	if err != nil {
		b.Fatal(err)
	}
	for _, name := range []string{"index.html", "style.css"} {
		if err := e.st.SaveFile(site, name, strings.NewReader("x")); err != nil {
			b.Fatal(err)
		}
	}
	return site
}

func benchAuthz(b *testing.B, e *env, host, uri string) {
	h, req := e.api.Internal(), authzReq(host, uri, "")
	req.Header.Set("X-Forwarded-For", "203.0.113.7")
	b.ReportAllocs()
	before := readCalls()
	for b.Loop() {
		w := httptest.NewRecorder()
		if h.ServeHTTP(w, req); w.Code != 200 {
			b.Fatalf("authz %s = %d", uri, w.Code)
		}
	}
	if n := readCalls() - before; n > 0 {
		b.ReportMetric(float64(n)/float64(b.N), "reads/op")
	}
}

// readCalls is how many read calls this process has made, 0 where the system
// does not say.
func readCalls() int {
	raw, _ := os.ReadFile("/proc/self/io")
	_, rest, _ := strings.Cut(string(raw), "syscr: ")
	n := 0
	fmt.Sscan(rest, &n)
	return n
}
