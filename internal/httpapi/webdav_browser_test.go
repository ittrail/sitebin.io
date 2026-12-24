package httpapi

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// The network drive answers on the app's own origin, where the account's
// session lives, with files a site's owner wrote. What it answers is never a
// page, an image or a script there: a browser gets a download of no type.
func TestWebDAVAnswersAreNeverActiveContent(t *testing.T) {
	e := newEnv(t, nil)
	files := map[string]string{
		"page.html": "<script>1</script>",
		"logo.svg":  `<svg xmlns="http://www.w3.org/2000/svg"><script>1</script></svg>`,
		"app.js":    "1",
		"plain":     "<html><script>1</script>",
	}
	c := e.createSite(t, map[string]string{"webdav": "true"}, files)
	edit := editIDFrom(t, c.EditURL)
	base := "/dav/" + edit + "/"
	inert := func(t *testing.T, w *httptest.ResponseRecorder) {
		t.Helper()
		h := w.Header()
		if csp := h.Get("Content-Security-Policy"); !strings.Contains(csp, "sandbox") || strings.Contains(csp, "allow-") || !strings.Contains(csp, "default-src 'none'") {
			t.Errorf("Content-Security-Policy = %q, want a bare sandbox and default-src 'none'", csp)
		}
		if got := h.Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("X-Content-Type-Options = %q", got)
		}
		if got := h.Get("Content-Disposition"); got != "attachment" {
			t.Errorf("Content-Disposition = %q, want attachment", got)
		}
	}
	tok := e.uploadToken(t, c.ID)
	for name, body := range files {
		for _, method := range []string{"GET", "HEAD", "POST"} {
			t.Run(method+" "+name, func(t *testing.T) {
				for _, w := range []*httptest.ResponseRecorder{
					davReq(t, e, method, base+name, c.EditPassword, nil),
					e.public(t, bearer(httptest.NewRequest(method, base+name, nil), tok)),
				} {
					if w.Code != 200 || method != "HEAD" && w.Body.String() != body {
						t.Fatalf("%d %q", w.Code, w.Body)
					}
					if got := w.Header().Get("Content-Type"); got != "application/octet-stream" {
						t.Errorf("Content-Type = %q", got)
					}
					inert(t, w)
				}
			})
		}
	}
	for _, r := range []struct{ method, path, pw string }{
		{"PROPFIND", base, c.EditPassword},
		{"GET", base, c.EditPassword},
		{"GET", base + "missing.html", c.EditPassword},
		{"GET", base + "page.html", "wrong"},
		{"PUT", base + "new.html", c.EditPassword},
	} {
		inert(t, davReq(t, e, r.method, r.path, r.pw, strings.NewReader("")))
	}

	// The type a client lists is still the file's own.
	if w := davReq(t, e, "PROPFIND", base+"page.html", c.EditPassword, nil); w.Code != 207 || !strings.Contains(w.Body.String(), "text/html") {
		t.Errorf("PROPFIND: %d %s", w.Code, w.Body)
	}
	// And a part of a file is still that part.
	req := httptest.NewRequest("GET", base+"page.html", nil)
	req.SetBasicAuth("u", c.EditPassword)
	req.Header.Set("Range", "bytes=1-6")
	if w := e.public(t, req); w.Code != 206 || w.Body.String() != "script" {
		t.Errorf("range: %d %q", w.Code, w.Body)
	}
}

// A browser that opens a /dav/ address, as a page or in a frame, is told that
// the address is a network drive's, and never asked for a password. What
// anything else asks for is a client's.
func TestWebDAVIsNoPage(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"webdav": "true"}, map[string]string{"index.html": "x"})
	path := "/dav/" + editIDFrom(t, c.EditURL) + "/index.html"
	for _, dest := range []string{"document", "iframe", "embed", "object"} {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Sec-Fetch-Mode", "navigate")
		req.Header.Set("Sec-Fetch-Dest", dest)
		w := e.public(t, req)
		if w.Code != 403 || w.Header().Get("WWW-Authenticate") != "" || !strings.Contains(w.Body.String(), "network drive") {
			t.Errorf("a %s: %d %q %s", dest, w.Code, w.Header().Get("WWW-Authenticate"), w.Body)
		}
	}
	req := httptest.NewRequest("GET", path, nil)
	req.SetBasicAuth("u", c.EditPassword)
	req.Header.Set("Sec-Fetch-Mode", "cors")
	req.Header.Set("Sec-Fetch-Dest", "empty")
	if w := e.public(t, req); w.Code != 200 {
		t.Errorf("a client's fetch: %d %s", w.Code, w.Body)
	}
}
