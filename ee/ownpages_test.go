//go:build ee

package ee

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// The forms a visitor sends before there is a session are taken from this
// instance's own pages only.
func TestSignedOutFormsComeFromTheInstancesOwnPages(t *testing.T) {
	p, _, mux := setupAccounts(t)
	if _, err := p.local.Signup("user@example.com", "password123", p.tierForNewAccount()); err != nil {
		t.Fatal(err)
	}
	base := p.baseURL()
	post := func(path string, headers map[string]string) *httptest.ResponseRecorder {
		body := url.Values{"email": {"user@example.com"}, "password": {"password123"}}.Encode()
		r := httptest.NewRequest("POST", path, strings.NewReader(body))
		r.Host = "sitebin.example"
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		for k, v := range headers {
			r.Header.Set(k, v)
			if k == "Host" {
				r.Host = v
			}
		}
		return serve(mux, r)
	}
	for _, tc := range []struct {
		name    string
		headers map[string]string
		ok      bool
	}{
		{"own page", map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": "https://sitebin.example"}, true},
		{"own page, no fetch metadata", map[string]string{"Origin": "http://sitebin.example"}, true},
		{"no browser", nil, true},
		{"sent again by its user", map[string]string{"Sec-Fetch-Site": "none", "Origin": "https://sitebin.example"}, true},
		{"own page, behind a proxy that names another host", map[string]string{"Origin": base, "Host": "backend.internal"}, true},
		{"another site", map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://example.org"}, false},
		{"a sibling host", map[string]string{"Sec-Fetch-Site": "same-site", "Origin": "https://a.sitebin.example"}, false},
		{"another site, no fetch metadata", map[string]string{"Origin": "https://example.org"}, false},
		{"an origin kept back", map[string]string{"Origin": "null"}, false},
	} {
		w := post("/account/login", tc.headers)
		if got := len(w.Result().Cookies()) > 0; got != tc.ok || (!tc.ok && w.Code != http.StatusForbidden) {
			t.Errorf("sign-in from %s = %d, signed in %v, want %v", tc.name, w.Code, got, tc.ok)
		}
	}
	withMail := serveMux(setupEmail(t))
	for path := range signedOutForms {
		r := httptest.NewRequest("POST", strings.TrimPrefix(path, "POST "), strings.NewReader("email=new%40example.com&password=password123"))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Sec-Fetch-Site", "cross-site")
		if w := serve(withMail, r); w.Code != http.StatusForbidden || len(w.Result().Cookies()) != 0 {
			t.Errorf("%s from another site = %d, cookies %v", path, w.Code, w.Result().Cookies())
		}
	}
	if got := serve(mux, httptest.NewRequest("GET", "/account/login", nil)).Header().Get("Referrer-Policy"); got != "same-origin" {
		t.Errorf("Referrer-Policy = %q: a browser would keep the origin of the form back", got)
	}
}
