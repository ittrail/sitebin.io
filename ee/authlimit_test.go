//go:build ee

package ee

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/auth"
)

// Every login attempt costs a 64 MiB Argon2id derivation, and the routes
// took them without limit: unlimited online guessing against any account,
// and a cheap way to pin the whole box. The local-auth routes now carry the
// same token-bucket limiter the site password gate has had all along.

func postFrom(mux http.Handler, path, ip string, v url.Values) *httptest.ResponseRecorder {
	r := form(v)
	r.URL.Path = path
	r.RemoteAddr = ip + ":12345"
	return serve(mux, r)
}

func TestLoginIsRateLimitedPerIP(t *testing.T) {
	p, _, mux := setupAccounts(t)
	if _, err := p.local.Signup("victim@example.com", "correct horse battery", ""); err != nil {
		t.Fatal(err)
	}
	var last *httptest.ResponseRecorder
	limited := false
	for i := 0; i < loginBurst+2; i++ {
		last = postFrom(mux, "/account/login", "203.0.113.5", url.Values{"email": {"victim@example.com"}, "password": {"wrong"}})
		if last.Code == http.StatusTooManyRequests {
			limited = true
			break
		}
	}
	if !limited {
		t.Fatalf("%d wrong passwords from one IP were all answered with %d; nothing throttled", loginBurst+2, last.Code)
	}
	if !strings.Contains(last.Body.String(), "Too many") {
		t.Errorf("the throttled page does not say so: %q", last.Body)
	}
	// The right password from the throttled IP is refused too: the limiter
	// answers before the hash is even computed, which is the point.
	w := postFrom(mux, "/account/login", "203.0.113.5", url.Values{"email": {"victim@example.com"}, "password": {"correct horse battery"}})
	if w.Code != http.StatusTooManyRequests {
		t.Errorf("throttled IP with the right password = %d, want 429", w.Code)
	}
	// Another IP is unaffected by that one's budget, but the EMAIL has its
	// own: a distributed guess against one account is still throttled.
	w = postFrom(mux, "/account/login", "203.0.113.6", url.Values{"email": {"other@example.com"}, "password": {"wrong"}})
	if w.Code == http.StatusTooManyRequests {
		t.Error("a different IP and a different email were throttled by the first IP's budget")
	}
}

func TestLoginIsRateLimitedPerEmailAcrossIPs(t *testing.T) {
	_, _, mux := setupAccounts(t)
	limited := false
	for i := 0; i < emailBurst+9; i++ {
		ip := "198.51.100." + string(rune('1'+i%9)) // nine distinct sources
		w := postFrom(mux, "/account/login", ip, url.Values{"email": {"target@example.com"}, "password": {"guess"}})
		if w.Code == http.StatusTooManyRequests {
			limited = true
			break
		}
	}
	if !limited {
		t.Fatal("guesses against one email from many IPs were never throttled")
	}
}

// One source must not be able to keep an account's owner from signing in,
// however long it goes on; and many together do not keep out the person who
// gets the account's mail.
func TestOneSourceCannotLockAnAccountOut(t *testing.T) {
	p := setupEmail(t)
	mux := serveMux(p)
	acc, err := p.local.Signup("owner@example.com", "password123", "")
	if err != nil {
		t.Fatal(err)
	}
	// An hour of attempts, at the pace the limiters see.
	now := time.Unix(1_700_000_000, 0)
	for _, l := range []*auth.Limiter{p.limits.loginIP.one, p.limits.loginEmail} {
		l.Now = func() time.Time { return now }
	}
	guess := url.Values{"email": {"owner@example.com"}, "password": {"wrong"}}
	for range 365 {
		p.limits.allowLogin(reqFromIP("203.0.113.5"), "owner@example.com")
		now = now.Add(10 * time.Second)
	}
	if w := postFrom(mux, "/account/login", "203.0.113.5", guess); w.Code != http.StatusTooManyRequests {
		t.Fatalf("the busy source = %d, want 429", w.Code)
	}
	right := url.Values{"email": {"owner@example.com"}, "password": {"password123"}}
	if w := postFrom(mux, "/account/login", "198.51.100.7", right); w.Code != http.StatusSeeOther {
		t.Errorf("the owner, from another address = %d, want 303", w.Code)
	}

	// Many sources do exhaust the address's budget; the reset link opens it.
	for i := range emailBurst + 1 {
		p.limits.allowLogin(reqFromIP(fmt.Sprintf("192.0.2.%d", i+1)), "owner@example.com")
	}
	if w := postFrom(mux, "/account/login", "198.51.100.7", right); w.Code != http.StatusTooManyRequests {
		t.Fatalf("an exhausted address = %d, want 429", w.Code)
	}
	cur, _ := p.accounts.ByID(acc.ID)
	postFrom(mux, "/account/reset/confirm", "198.51.100.7", url.Values{
		"token": {p.makeToken("reset", cur.ID, cur.TokenVersion, time.Hour)}, "password": {"newpassword1"}})
	right.Set("password", "newpassword1")
	if w := postFrom(mux, "/account/login", "198.51.100.7", right); w.Code != http.StatusSeeOther {
		t.Errorf("the owner after a password reset = %d, want 303", w.Code)
	}
}

func reqFromIP(ip string) *http.Request {
	r := httptest.NewRequest("POST", "/", nil)
	r.RemoteAddr = net.JoinHostPort(ip, "12345")
	return r
}

// The keys a limiter keeps have a fixed size, whatever a form submits, and an
// IPv6 network counts as one source.
func TestLimiterKeys(t *testing.T) {
	long := strings.Repeat("a", 1<<20) + "@example.com"
	if n := len(emailKey(long)); n != len(emailKey("a@example.com")) || n > 64 {
		t.Errorf("a long address has a key of %d bytes", n)
	}
	if emailKey(" Me@Example.com ") != emailKey("me@example.com") || emailKey("me@example.com") == emailKey("you@example.com") {
		t.Error("two spellings of one address must share a key, two addresses must not")
	}
	key := func(ip string) string { return sourceKey(reqFromIP(ip)) }
	if key("2001:db8:1:2::1") != key("2001:db8:1:2:ffff::9") {
		t.Error("two addresses of one IPv6 /64 are two sources")
	}
	if key("2001:db8:1:2::1") == key("2001:db8:1:3::1") || key("192.0.2.1") == key("192.0.2.2") {
		t.Error("two networks are one source")
	}
	if key("192.0.2.1") != key("::ffff:192.0.2.1") {
		t.Error("an IPv4 address written as IPv6 is another source")
	}
}

// One IPv6 customer can have many /64 networks, so the /48 they are in has a
// budget too: smaller than an address's, or one customer could use that up.
func TestLimiterCountsTheIPv6SiteToo(t *testing.T) {
	l := newAuthLimiters()
	allowed := 0
	for i := range 3 * emailBurst {
		if l.allowLogin(reqFromIP(fmt.Sprintf("2001:db8:1:%x::1", i)), "owner@example.com") {
			allowed++
		}
	}
	if allowed >= emailBurst || allowed < loginBurst {
		t.Errorf("one /48 had %d attempts at an address, want fewer than its %d and no fewer than one source's %d", allowed, emailBurst, loginBurst)
	}
	if !l.allowLogin(reqFromIP("2001:db8:2::1"), "owner@example.com") || !l.allowLogin(reqFromIP("192.0.2.1"), "owner@example.com") {
		t.Error("the address is closed to others")
	}
	// A throttled network spends nothing of its neighbours' budget.
	l = newAuthLimiters()
	for range 5 * loginBurst {
		l.allowLogin(reqFromIP("2001:db8:1:1::1"), "a@example.com")
	}
	if !l.allowLogin(reqFromIP("2001:db8:1:2::1"), "b@example.com") {
		t.Error("one busy /64 closed its /48")
	}
}

func TestSignupIsRateLimitedPerIP(t *testing.T) {
	_, _, mux := setupAccounts(t)
	limited := false
	for i := 0; i < signupBurst+2; i++ {
		email := "spam" + string(rune('a'+i)) + "@example.com"
		w := postFrom(mux, "/account/signup", "203.0.113.9", url.Values{"email": {email}, "password": {"password123"}})
		if w.Code == http.StatusTooManyRequests {
			limited = true
			break
		}
	}
	if !limited {
		t.Fatal("account creation from one IP was never throttled")
	}
}

func TestPasswordResetIsRateLimited(t *testing.T) {
	p := setupEmail(t)
	mux := serveMux(p)
	if _, err := p.local.Signup("bomb@example.com", "password123", ""); err != nil {
		t.Fatal(err)
	}
	limited := false
	for i := 0; i < resetBurst+2; i++ {
		w := postFrom(mux, "/account/reset", "203.0.113.7", url.Values{"email": {"bomb@example.com"}})
		if w.Code == http.StatusTooManyRequests {
			limited = true
			break
		}
	}
	if !limited {
		t.Fatal("reset mails for one address were never throttled")
	}
}

func TestResetConfirmIsRateLimited(t *testing.T) {
	p := setupEmail(t)
	mux := serveMux(p)
	limited := false
	for i := 0; i < loginBurst+2; i++ {
		w := postFrom(mux, "/account/reset/confirm", "203.0.113.8", url.Values{"token": {"garbage"}, "password": {"newpassword1"}})
		if w.Code == http.StatusTooManyRequests {
			limited = true
			break
		}
	}
	if !limited {
		t.Fatal("reset-token guessing from one IP was never throttled")
	}
}

// countedBody counts what a handler reads of a request's body.
type countedBody struct {
	r io.Reader
	n int64
}

func (c *countedBody) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// No account route reads a body without end, whoever sends it: the form is
// read before the sign-in limits are asked.
func TestAccountBodiesAreBounded(t *testing.T) {
	_, _, mux := setupAccounts(t)
	for _, path := range []string{"/account/login", "/account/signup"} {
		for _, ctype := range []string{"multipart/form-data; boundary=b", "application/x-www-form-urlencoded"} {
			body := &countedBody{r: io.LimitReader(zeros{}, 8<<20)}
			if strings.HasPrefix(ctype, "multipart") {
				body.r = io.MultiReader(strings.NewReader("--b\r\nContent-Disposition: form-data; name=\"email\"\r\n\r\n"), body.r)
			}
			r := httptest.NewRequest("POST", path, body)
			r.Header.Set("Content-Type", ctype)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, r)
			if body.n > accountBodyLimit+64<<10 {
				t.Errorf("%s read %d bytes of a %s body", path, body.n, ctype)
			}
		}
	}
}

// zeros is an endless run of the digit 0.
type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = '0'
	}
	return len(p), nil
}
