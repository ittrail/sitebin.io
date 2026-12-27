//go:build ee

package session

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func withCookie(c *http.Cookie) *http.Request {
	r := httptest.NewRequest("POST", "/account/admin/cluster/token", nil)
	r.AddCookie(c)
	return r
}

func TestFreshCookie(t *testing.T) {
	m := New([]byte("secret"), true, 0)
	now := time.Now()
	m.Now = func() time.Time { return now }
	c := m.FreshCookie("acct", 3, now)
	if c.Name != "__Secure-sitebin_fresh" || c.Path != "/account" || !c.HttpOnly || !c.Secure ||
		c.SameSite != http.SameSiteLaxMode || c.MaxAge != 600 {
		t.Fatalf("cookie = %+v", c)
	}
	if !m.Fresh(withCookie(c), "acct", 3) {
		t.Fatal("a confirmation just made does not count")
	}
	if m.Fresh(withCookie(c), "other", 3) {
		t.Error("it counts for another account")
	}
	if m.Fresh(withCookie(c), "acct", 4) {
		t.Error("it counts for another token version")
	}
	if m.Fresh(httptest.NewRequest("GET", "/", nil), "acct", 3) {
		t.Error("no cookie counts")
	}
	if m.Fresh(withCookie(&http.Cookie{Name: m.FreshName(), Value: m.Cookie("acct", 3).Value}), "acct", 3) {
		t.Error("the session's value counts as a confirmation")
	}
	if _, _, ok := m.Validate(withCookie(&http.Cookie{Name: m.Name(), Value: c.Value})); ok {
		t.Error("the confirmation's value signs in")
	}
	// A provider's sign-in from a while ago: what is left of the ten minutes.
	if old := m.FreshCookie("acct", 3, now.Add(-9*time.Minute)); old.MaxAge != 60 {
		t.Errorf("MaxAge = %d, want 60", old.MaxAge)
	}
	m.Now = func() time.Time { return now.Add(FreshTTL + time.Second) }
	if m.Fresh(withCookie(c), "acct", 3) {
		t.Error("it counts after ten minutes")
	}
	if n := New([]byte("secret"), false, 0).FreshName(); n != "sitebin_fresh" {
		t.Errorf("name over plain HTTP = %q", n)
	}
}
