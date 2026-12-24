//go:build ee

package ee

import (
	"crypto/sha256"
	"net/http"
	"net/netip"
	"strings"

	"github.com/ittrail/sitebin.io/internal/auth"
)

// Rate limits on the local-auth routes.
//
// Every login attempt costs a 64 MiB Argon2id derivation, by design, and the
// routes took them without limit: unlimited online guessing against any
// account, and twenty concurrent POSTs pinned the whole box. Signup filled
// the data dir with accounts; reset turned the operator's SMTP into a mail
// bomb. The limits are the same token bucket the site password gate has had
// from the start (auth.Limiter), keyed twice where two things need
// protecting: the source, and the account it is aimed at.
//
// They are constants rather than configuration. SITEBIN_RATE_AUTH_PER_5MIN
// governs site passwords, where a legitimate visitor may well try several;
// nobody legitimately signs in ten times in five minutes.
const (
	// loginBurst is how many attempts one source gets in quick succession;
	// loginPerHour is the sustained rate after that.
	loginBurst   = 10
	loginPerHour = 30
	// emailBurst/emailPerHour are the same for one email address, from all
	// sources together. They are several sources' worth, so that no single
	// source can use up an address and keep its owner from signing in.
	emailBurst   = 4 * loginBurst
	emailPerHour = 4 * loginPerHour
	// signupBurst/signupPerHour bound account creation per source.
	signupBurst   = 5
	signupPerHour = 5
	// resetBurst/resetPerHour bound reset mails per address; the per-source
	// bucket has the login rate, since a reset is a sign-in that failed.
	resetBurst   = 3
	resetPerHour = 3
	// adoptPerHour bounds adopt attempts, per source and per account, both as
	// the burst and as the sustained rate: each attempt is a guess at some
	// drop's edit password.
	adoptPerHour = 10
)

// authLimiters is the set the handlers consult.
type authLimiters struct {
	loginIP    sourceLimiter
	loginEmail *auth.Limiter // per target address
	signup     sourceLimiter
	resetEmail *auth.Limiter // per target address
	resetIP    sourceLimiter
	confirmIP  sourceLimiter // guessing a reset token
	adoptIP    sourceLimiter // guessing a drop's edit password
	adoptAcct  *auth.Limiter // per account: the same, from many addresses
}

func newAuthLimiters() *authLimiters {
	return &authLimiters{
		loginIP:    newSourceLimiter(loginPerHour, loginBurst),
		loginEmail: auth.NewLimiter(emailPerHour, emailBurst),
		signup:     newSourceLimiter(signupPerHour, signupBurst),
		resetEmail: auth.NewLimiter(resetPerHour, resetBurst),
		resetIP:    newSourceLimiter(loginPerHour, loginBurst),
		confirmIP:  newSourceLimiter(loginPerHour, loginBurst),
		adoptIP:    newSourceLimiter(adoptPerHour, adoptPerHour),
		adoptAcct:  auth.NewLimiter(adoptPerHour, adoptPerHour),
	}
}

// sourceLimiter limits per source, and an IPv6 source by its /48 as well: a
// customer whose provider gives out a /48 has 65,536 of the /64 networks that
// count as one source. The wider network has twice one source's budget, less
// than an address's, so that one such customer cannot use an address up.
type sourceLimiter struct {
	one  *auth.Limiter
	site *auth.Limiter
}

func newSourceLimiter(perHour float64, burst int) sourceLimiter {
	return sourceLimiter{one: auth.NewLimiter(perHour, burst), site: auth.NewLimiter(2*perHour, 2*burst)}
}

// Allow consumes one attempt of the request's source. A throttled source
// spends nothing of its wider network's budget.
func (l sourceLimiter) Allow(r *http.Request) bool {
	if !l.one.Allow(sourceKey(r)) {
		return false
	}
	site, ok := siteKey(r)
	return !ok || l.site.Allow(site)
}

// siteKey is the /48 an IPv6 request comes from; ok is false for any other.
func siteKey(r *http.Request) (key string, ok bool) {
	addr, err := netip.ParseAddr(auth.ClientIP(r))
	if err != nil || addr.Unmap().Is4() {
		return "", false
	}
	net, err := addr.Prefix(48)
	return net.String(), err == nil
}

// emailKey normalizes an address for keying, so two spellings of one address
// share a bucket. The key is a digest: it is kept in memory, and what a form
// submits as an address can be of any length.
func emailKey(email string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(email))))
	return string(sum[:])
}

// sourceKey is the network a request counts as: an IPv4 address itself, an
// IPv6 address its /64, which is what one subscriber usually has. An address
// that does not parse is its own key.
func sourceKey(r *http.Request) string {
	ip := auth.ClientIP(r)
	if _, err := netip.ParseAddr(ip); err != nil {
		return emailKey(ip)
	}
	return auth.ClientNet(ip)
}

// allowLogin consumes one attempt for the source and then one for the
// address, and reports whether both had one to give. The source is asked
// first: a source that is throttled spends nothing of the address's budget,
// which the address's owner needs too.
func (l *authLimiters) allowLogin(r *http.Request, email string) bool {
	return l.loginIP.Allow(r) && l.loginEmail.Allow(emailKey(email))
}

// clearLogin gives an address its whole budget back. A completed password
// reset does it: whoever gets the address's mail may sign in, however many
// others are guessing at it.
func (l *authLimiters) clearLogin(email string) { l.loginEmail.Reset(emailKey(email)) }

func (l *authLimiters) allowSignup(r *http.Request) bool {
	return l.signup.Allow(r)
}

// allowReset is allowLogin for the reset mail.
func (l *authLimiters) allowReset(r *http.Request, email string) bool {
	return l.resetIP.Allow(r) && l.resetEmail.Allow(emailKey(email))
}

// allowAdopt consumes one adopt attempt for the source and then one for the
// account, and reports whether both had one to give.
func (l *authLimiters) allowAdopt(r *http.Request, accountID string) bool {
	return l.adoptIP.Allow(r) && l.adoptAcct.Allow(accountID)
}

func (l *authLimiters) allowResetConfirm(r *http.Request) bool {
	return l.confirmIP.Allow(r)
}

// tooManyAttempts is the throttled answer for the login and signup forms.
const tooManyAttempts = "Too many attempts. Please wait a few minutes and try again."

// renderThrottled answers a throttled auth form with a 429 and the form
// itself, so the person at the keyboard sees why rather than a blank error.
func (p *provider) renderThrottled(w http.ResponseWriter, mode, email string) {
	p.securityHeaders(w)
	w.Header().Set("Retry-After", "60")
	w.WriteHeader(http.StatusTooManyRequests)
	authTmpl.Execute(w, authView{
		Mode: mode, Email: email, Error: tooManyAttempts,
		Providers: p.oauthButtons(), EmailEnabled: p.mailer != nil,
		LocalAuth: p.cfg.LocalAuth,
	})
}

// renderThrottledMessage answers a throttled message-style route with a 429.
func (p *provider) renderThrottledMessage(w http.ResponseWriter, v msgView) {
	p.securityHeaders(w)
	w.Header().Set("Retry-After", "60")
	w.WriteHeader(http.StatusTooManyRequests)
	msgTmpl.Execute(w, v)
}
