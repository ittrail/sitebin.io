//go:build ee

package ee

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/account"
)

func freshCookieOf(p *provider, w *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range w.Result().Cookies() {
		if c.Name == p.sessions.FreshName() && c.Value != "" {
			return c
		}
	}
	return nil
}

func TestConfirmWithThePassword(t *testing.T) {
	p, _, mux := setupAdmin(t, "boss@example.com")
	cookie, _ := adminUser(t, p, mux, "boss@example.com", "admin")
	acc, err := p.accounts.ByEmail("boss@example.com")
	if err != nil {
		t.Fatal(err)
	}
	confirm := func(csrf, password string) *httptest.ResponseRecorder {
		return postAs(mux, "/account/confirm", cookie, url.Values{"csrf": {csrf}, "password": {password}})
	}

	w := getAs(mux, "/account/confirm", cookie)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `name="password"`) || freshCookieOf(p, w) != nil {
		t.Fatalf("page = %d %s", w.Code, w.Body)
	}
	if w := getAs(mux, "/account/confirm", nil); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/account/login" {
		t.Errorf("signed out = %d %q", w.Code, w.Header().Get("Location"))
	}
	if w := confirm("", "password123"); w.Code != http.StatusForbidden || freshCookieOf(p, w) != nil {
		t.Errorf("without the form's token = %d", w.Code)
	}
	w = confirm(p.csrf(acc), "wrong-password")
	if !strings.Contains(w.Body.String(), "Incorrect password.") || freshCookieOf(p, w) != nil {
		t.Errorf("wrong password = %d %s", w.Code, w.Body)
	}
	w = confirm(p.csrf(acc), "password123")
	c := freshCookieOf(p, w)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/account#/cluster" || c == nil {
		t.Fatalf("right password = %d %q %v", w.Code, w.Header().Get("Location"), c)
	}
	r := httptest.NewRequest("POST", "/account/admin/cluster/token", nil)
	r.AddCookie(c)
	if !p.sessions.Fresh(r, acc.ID, acc.TokenVersion) {
		t.Error("the cookie does not confirm the session")
	}

	// The sign-in's rate limit: the same budget for the same address.
	var throttled *httptest.ResponseRecorder
	for range 200 {
		if w := confirm(p.csrf(acc), "wrong-password"); w.Code == http.StatusTooManyRequests {
			throttled = w
			break
		}
	}
	if throttled == nil || !strings.Contains(throttled.Body.String(), tooManyAttempts) {
		t.Fatal("guessing is not throttled")
	}
	if p.limits.allowLogin(httptest.NewRequest("POST", "/account/login", nil), acc.Email) {
		t.Error("the sign-in has a budget of its own")
	}
}

// The three actions that hand over or give up everything want the sign-in
// confirmed; switching a node's serving does not.
func TestClusterActionsWantAFreshSignIn(t *testing.T) {
	c := setupClusterConsole(t, nil)
	acc, err := c.p.accounts.ByEmail("boss@example.com")
	if err != nil {
		t.Fatal(err)
	}
	with := func(path string, fresh *http.Cookie) *httptest.ResponseRecorder {
		r := form(url.Values{"csrf": {c.csrf}, "node": {"node-a"}, "confirm": {"node-a"}, "on": {"1"}})
		r.URL.Path = "/account/admin/cluster/" + path
		r.AddCookie(c.cookie)
		if fresh != nil {
			r.AddCookie(fresh)
		}
		return serve(c.mux, r)
	}
	refused := func(what string, w *httptest.ResponseRecorder) {
		t.Helper()
		var a map[string]any
		json.Unmarshal(w.Body.Bytes(), &a)
		if w.Code != http.StatusForbidden || a["reason"] != "fresh_sign_in_required" || a["error"] == "" || a["token"] != nil {
			t.Errorf("%s = %d %s", what, w.Code, w.Body)
		}
	}
	old := c.p.sessions.FreshCookie(acc.ID, acc.TokenVersion, time.Now().Add(-11*time.Minute))
	for _, path := range []string{"token", "remove", "switch"} {
		refused(path+" without it", with(path, nil))
		refused(path+" expired", with(path, old))
		refused(path+" of another account", with(path, c.p.sessions.FreshCookie("someone-else", acc.TokenVersion, time.Now())))
		refused(path+" of another token version", with(path, c.p.sessions.FreshCookie(acc.ID, acc.TokenVersion+1, time.Now())))
	}
	if w := with("serve", nil); w.Code == http.StatusForbidden {
		t.Errorf("serve = %d %s", w.Code, w.Body)
	}
	w := with("token", c.p.sessions.FreshCookie(acc.ID, acc.TokenVersion, time.Now()))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"token"`) {
		t.Errorf("confirmed = %d %s", w.Code, w.Body)
	}
}

func TestConfirmAtTheIssuer(t *testing.T) {
	ti := newTestIssuer(t)
	var nonce atomic.Value
	var subject atomic.Value
	var authTime atomic.Value // any: a number, or nil for none
	issuerMux := ti.srv.Config.Handler
	ti.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/token" {
			issuerMux.ServeHTTP(w, r)
			return
		}
		id := idToken(t, ti, func(c map[string]any) {
			c["nonce"], c["sub"] = nonce.Load(), subject.Load()
			if v := authTime.Load().([]any)[0]; v != nil {
				c["auth_time"] = v
			}
		})
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "token_type": "Bearer", "id_token": id})
	})
	p, mux := setupSSO(t, ti, false)
	acc, err := p.accounts.CreateOAuth(account.OIDCProv, testSubject, "boss@example.com", true, "free")
	if err != nil {
		t.Fatal(err)
	}
	session := p.sessions.Cookie(acc.ID, acc.TokenVersion)

	back := func(sub string, at any) *httptest.ResponseRecorder {
		t.Helper()
		w := getAs(mux, "/account/confirm", session)
		to, err := url.Parse(w.Header().Get("Location"))
		if err != nil || w.Code != http.StatusSeeOther || !strings.HasPrefix(w.Header().Get("Location"), ti.URL()+"/auth?") {
			t.Fatalf("start = %d %q %s", w.Code, w.Header().Get("Location"), w.Body)
		}
		if q := to.Query(); q.Get("prompt") != "login" || q.Get("max_age") != "0" {
			t.Errorf("authorization request = %v", q)
		}
		nonce.Store(to.Query().Get("nonce"))
		subject.Store(sub)
		authTime.Store([]any{at})
		r := httptest.NewRequest("GET", "/account/auth/oidc/callback?code=c&state="+to.Query().Get("state"), nil)
		r.AddCookie(session)
		for _, c := range w.Result().Cookies() {
			r.AddCookie(c)
		}
		return serve(mux, r)
	}
	nothing := func(what string, w *httptest.ResponseRecorder, says string) {
		t.Helper()
		if freshCookieOf(p, w) != nil || !strings.Contains(w.Body.String(), says) {
			t.Errorf("%s = %d %q %s", what, w.Code, w.Header().Get("Location"), w.Body)
		}
		for _, c := range w.Result().Cookies() {
			if c.Name == p.sessions.Name() {
				t.Errorf("%s set a session cookie", what)
			}
		}
	}

	for what, at := range map[string]any{"a recent auth_time": time.Now().Unix(), "no auth_time": nil} {
		w := back(testSubject, at)
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/account#/cluster" || freshCookieOf(p, w) == nil {
			t.Errorf("%s = %d %q %s", what, w.Code, w.Header().Get("Location"), w.Body)
		}
	}
	nothing("another account", back("11111111-2222-3333-4444-555555555555", time.Now().Unix()), "another account")
	if _, err := p.accounts.ByOAuth(account.OIDCProv, "11111111-2222-3333-4444-555555555555"); err == nil {
		t.Error("the other account was created")
	}
	nothing("an old auth_time", back(testSubject, time.Now().Add(-time.Hour).Unix()), "did not ask you to sign in again")
	nothing("an auth_time that is no time", back(testSubject, "yesterday"), "did not ask you to sign in again")
}
