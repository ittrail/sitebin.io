//go:build ee

package ee

import (
	"fmt"
	"net/http/httptest"
	"testing"
)

// Each limit per source counts an IPv6 client by its network.
func TestAuthLimitsCountAnIPv6ClientByItsNetwork(t *testing.T) {
	for name, allow := range map[string]func(l *authLimiters, addr string, i int) bool{
		"sign-in": func(l *authLimiters, addr string, i int) bool {
			r := httptest.NewRequest("POST", "/", nil)
			r.Header.Set("X-Forwarded-For", addr)
			return l.allowLogin(r, fmt.Sprintf("a%d@example.com", i))
		},
		"sign-up": func(l *authLimiters, addr string, _ int) bool {
			r := httptest.NewRequest("POST", "/", nil)
			r.Header.Set("X-Forwarded-For", addr)
			return l.allowSignup(r)
		},
		"reset": func(l *authLimiters, addr string, i int) bool {
			r := httptest.NewRequest("POST", "/", nil)
			r.Header.Set("X-Forwarded-For", addr)
			return l.allowReset(r, fmt.Sprintf("a%d@example.com", i))
		},
		"reset confirmation": func(l *authLimiters, addr string, _ int) bool {
			r := httptest.NewRequest("POST", "/", nil)
			r.Header.Set("X-Forwarded-For", addr)
			return l.allowResetConfirm(r)
		},
		"adopt": func(l *authLimiters, addr string, i int) bool {
			r := httptest.NewRequest("POST", "/", nil)
			r.Header.Set("X-Forwarded-For", addr)
			return l.allowAdopt(r, fmt.Sprint("account", i))
		},
	} {
		l := newAuthLimiters()
		i := 0
		for ; i < 50 && allow(l, fmt.Sprintf("2001:db8:a:b::%x", i+1), i); i++ {
		}
		if i > loginBurst {
			t.Errorf("%s: %d attempts from one network passed", name, i)
		}
		if !allow(l, "2001:db8:a:c::1", 100) {
			t.Errorf("%s: another network is held back", name)
		}
	}
}
