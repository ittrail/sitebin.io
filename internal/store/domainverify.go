package store

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Custom-domain ownership.
//
// A domain is attached to a site — indexed, served, issued a certificate —
// only once its owner has proven control of it. Before that, first claim won:
// a stranger could add docs.customer.example to their own site today and be
// handed a valid certificate for it the moment the customer pointed DNS this
// way, with the customer told "already in use by another site".
//
// Proof is either of two DNS records, checked at the moment the domain is
// added and re-checked by the cleanup sweep:
//
//   - a TXT record at _sitebin-challenge.<domain> carrying
//     sitebin-verify=<token>, where the token is minted per site and per
//     domain and shown to the owner; or
//   - a CNAME at <domain> pointing at the site's own view host,
//     <view id>.<view domain> — which is also how the domain routes here, so
//     an owner who chose the CNAME route has nothing extra to create.
//
// A claim that has not verified is PENDING: recorded on the site so the
// records can be shown and re-checked, counted against the per-site cap so
// claims cannot be sprayed, but never indexed and never in CustomDomains.
// Nothing reads a pending claim as a reservation — the site that proves
// control gets the domain, whoever asked first.

var (
	// ErrDomainPending reports that the claim was recorded but the domain is
	// not attached yet: the DNS record it needs is not in place (or could not
	// be looked up). The caller shows the record and asks again later; the
	// sweep also asks.
	ErrDomainPending = errors.New("custom domain is pending verification")
)

const (
	// challengeLabel is the TXT record's owner name prefix.
	challengeLabel = "_sitebin-challenge."
	// challengePrefix prefixes the TXT record's value, so an unrelated TXT
	// record at the same name is never mistaken for proof.
	challengePrefix = "sitebin-verify="

	// pendingClaimTTL is how long a claim that never verifies is kept. Past
	// it the sweep drops the claim and the owner starts over: an abandoned
	// claim should not occupy a cap slot for ever.
	pendingClaimTTL = 7 * 24 * time.Hour
	// reverifyEvery is how often a VERIFIED domain's proof is looked up again.
	reverifyEvery = 24 * time.Hour
	// revokeAfter is how long a verified domain's proof has to be
	// definitively absent — not merely unreachable — before the domain is
	// detached. A DNS glitch lasts minutes; three days is a decision.
	revokeAfter = 72 * time.Hour
	// lookupTimeout bounds one DNS query.
	lookupTimeout = 5 * time.Second
)

// DomainClaim is one custom domain a site has asked for, verified or not.
// It lives in meta.json beside CustomDomains, which stays the list of
// VERIFIED domains and is what everything else reads. The invariant: a name in
// CustomDomains has a claim with VerifiedAt set, or predates claims entirely;
// a pending claim is never in CustomDomains.
type DomainClaim struct {
	Domain      string    `json:"domain"`
	Token       string    `json:"token"`
	RequestedAt time.Time `json:"requested_at"`
	// VerifiedAt is when the proof was last seen for the first time — set
	// on promotion, cleared on demotion.
	VerifiedAt *time.Time `json:"verified_at,omitempty"`
	// CheckedAt is the last time a lookup ran to completion, whatever it said.
	CheckedAt *time.Time `json:"checked_at,omitempty"`
	// FailingSince is set when a verified domain's proof is first found
	// definitively absent, and cleared the moment it is seen again.
	FailingSince *time.Time `json:"failing_since,omitempty"`
	// CheckResult is what the last check that did not prove the claim found,
	// in words for its owner: which record is missing and who said so, a
	// value that is not the token, a failed lookup. For a PENDING claim every
	// check records it with CheckedAt, a failed lookup included (a pending
	// claim is checked every sweep whatever it says). Empty once proven.
	CheckResult string `json:"check_result,omitempty"`
	// ViaHost marks a verified claim attached because another address of the
	// same account on the same host holds it by its own proof — not by a
	// record of its own. It never vouches for anything (see hostshare.go);
	// it is cleared the moment its own proof is seen.
	ViaHost bool `json:"via_host,omitempty"`
	// OwnProof marks a claim that someone other than the site's owner asked
	// for. While it is pending it attaches by its own DNS record only: not
	// through another site of the account on the host, nor through a zone. The
	// owner asking for the same address clears it. Once attached it says
	// nothing: the claim is re-checked like any other.
	OwnProof bool `json:"own_proof,omitempty"`
}

// mustProve reports whether the claim still waits for a DNS record of its own.
func (c DomainClaim) mustProve() bool { return c.OwnProof && !c.Verified() }

// claimsProveThemselves marks every claim of a site that changes hands: its
// new owner asked for none of them.
func (m *Meta) claimsProveThemselves() {
	for i := range m.DomainClaims {
		m.DomainClaims[i].OwnProof = true
	}
}

// Verified reports whether the claim is attached.
func (c DomainClaim) Verified() bool { return c.VerifiedAt != nil }

// TXTName is the owner name of the TXT record that proves control.
// The proof is about the host: a path plays no part in DNS.
func (c DomainClaim) TXTName() string { return challengeLabel + hostOf(c.Domain) }

// TXTValue is the value that TXT record must carry.
func (c DomainClaim) TXTValue() string { return challengePrefix + c.Token }

// DomainVerifier answers whether domain's DNS currently proves control for
// the site whose claim carries token and whose view host is viewHost (empty
// when the instance serves no view hosts, i.e. path-only). ok=false with a
// nil error is a definitive "the proof is not there"; an error means the
// question could not be answered, and callers must not act on it.
type DomainVerifier interface {
	Verify(ctx context.Context, domain, token, viewHost string) (ok bool, err error)
}

// DomainExplainer is a DomainVerifier that can also say, for a definitive
// "no", what DNS showed instead — which is the owner's next step. The store
// asks it wherever one is installed; found is empty when ok or err is set.
type DomainExplainer interface {
	Explain(ctx context.Context, domain, token, viewHost string) (ok bool, found string, err error)
}

// TrustingVerifier attaches every domain unproven. It is SITEBIN_DOMAIN_VERIFICATION=off,
// for an instance whose every account holder is trusted — a team's own
// install — and for the e2e suite, where no DNS answers.
type TrustingVerifier struct{}

// Verify implements DomainVerifier.
func (TrustingVerifier) Verify(context.Context, string, string, string) (bool, error) {
	return true, nil
}

// DNSVerifier asks the system resolver.
type DNSVerifier struct {
	lookupTXT   func(ctx context.Context, name string) ([]string, error)
	lookupCNAME func(ctx context.Context, name string) (string, error)
}

// NewDNSVerifier builds the production verifier. It asks the domain's
// authoritative nameservers, falling back to net.DefaultResolver only when
// none of them answers (see authdns.go for why a cache in between breaks
// "check now").
func NewDNSVerifier() *DNSVerifier {
	r := net.DefaultResolver
	a := newAuthDNS()
	return &DNSVerifier{
		lookupTXT:   withFallback(a.LookupTXT, r.LookupTXT),
		lookupCNAME: withFallback(a.LookupCNAME, r.LookupCNAME),
	}
}

// Verify implements DomainVerifier.
func (v *DNSVerifier) Verify(ctx context.Context, domain, token, viewHost string) (bool, error) {
	ok, _, err := v.Explain(ctx, domain, token, viewHost)
	return ok, err
}

// Explain implements DomainExplainer. Each route is tried on its own; a
// lookup error on one does not hide a positive answer from the other, and
// only when neither answered positively does an error surface.
func (v *DNSVerifier) Explain(ctx context.Context, domain, token, viewHost string) (bool, string, error) {
	var lookupErr error
	var found []string

	name, want := challengeLabel+domain, challengePrefix+token
	tctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	txts, err := v.lookupTXT(tctx, name)
	cancel()
	switch {
	case err == nil:
		for _, t := range txts {
			if strings.TrimSpace(t) == want {
				return true, "", nil
			}
		}
		found = append(found, fmt.Sprintf("the TXT record at %s carries %s, not %q", name, quoted(txts), want))
	case isNotFound(err):
		found = append(found, fmt.Sprintf("no TXT record at %s%s", name, answeredBy(err)))
	default:
		lookupErr = err
	}

	if viewHost != "" {
		cctx, cancel := context.WithTimeout(ctx, lookupTimeout)
		cname, err := v.lookupCNAME(cctx, domain)
		cancel()
		cname = strings.TrimSuffix(cname, ".")
		switch {
		case err == nil:
			// LookupCNAME reports the name itself for a name with A records
			// and no CNAME, which is exactly not a CNAME at the view host.
			if strings.EqualFold(cname, viewHost) {
				return true, "", nil
			}
			if !strings.EqualFold(cname, domain) {
				found = append(found, fmt.Sprintf("%s is a CNAME to %s, not to %s", domain, cname, viewHost))
			}
		case !isNotFound(err):
			lookupErr = err
		}
	}
	if lookupErr != nil {
		return false, "", lookupErr
	}
	return false, strings.Join(found, "; "), nil
}

// quoted lists TXT values for a message: at most three, each cut short.
func quoted(vals []string) string {
	const maxVals, maxLen = 3, 80
	var out []string
	for i, v := range vals {
		if i == maxVals {
			out = append(out, fmt.Sprintf("and %d more", len(vals)-maxVals))
			break
		}
		if r := []rune(v); len(r) > maxLen {
			v = string(r[:maxLen]) + "…"
		}
		out = append(out, fmt.Sprintf("%q", v))
	}
	return strings.Join(out, ", ")
}

// answeredBy names who gave a not-found answer: the nameserver, or the
// instance's resolver when no nameserver could be asked — whose answer can be
// an hour old, which the owner should know.
func answeredBy(err error) string {
	var fr fromResolver
	if errors.As(err, &fr) {
		return " (answered by the instance's resolver, which can lag an hour behind; no nameserver of the domain could be asked)"
	}
	var de *net.DNSError
	if errors.As(err, &de) && de.Server != "" {
		return " (answered by " + de.Server + ")"
	}
	return ""
}

// isNotFound tells "there is no such record" — an answer — from "the lookup
// failed" — the absence of one.
func isNotFound(err error) bool {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return dnsErr.IsNotFound
	}
	var nf interface{ NotFound() bool }
	return errors.As(err, &nf) && nf.NotFound()
}

// CountDomains is the number of custom domains attached across the whole
// instance: one ReadDir of the index, with dangling links (a site deleted
// behind them) left out. It is what the licence ceiling reads on every domain
// add, which is why it must not walk the sites.
func (s *Store) CountDomains() (int, error) {
	entries, err := os.ReadDir(s.domainIndexDir())
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range entries {
		if !linkDangling(filepath.Join(s.domainIndexDir(), e.Name())) {
			n++
		}
	}
	// A custom domain with a path counts as a custom domain.
	for _, p := range s.pathLinks() {
		if !linkDangling(p) {
			n++
		}
	}
	return n, nil
}

// SetDomainVerifier installs the verifier and tells the store the view domain,
// from which a site's view host is derived for the CNAME route. viewDomain
// may be empty on a path-only instance. With no verifier installed nothing is
// ever attached, which is the safe default for a store nobody wired.
func (s *Store) SetDomainVerifier(v DomainVerifier, viewDomain string) {
	s.verifier = v
	s.viewDomain = strings.ToLower(strings.TrimSpace(viewDomain))
}

// viewHost is the host the site is served on for the CNAME route, or "".
func (s *Store) viewHost(site *Site) string {
	if s.viewDomain == "" {
		return ""
	}
	return site.ViewID + "." + s.viewDomain
}

// newClaimToken mints the per-claim secret: 20 random bytes, base32, which is
// what a person can type into a DNS console without a transcription error.
func newClaimToken() string {
	var b [20]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("store: crypto/rand failed: " + err.Error())
	}
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b[:]))
}

// verify asks the verifier about one claim. A store with no verifier answers
// "not proven", never an error, so a caller cannot mistake it for an outage.
//
// A name in an operator zone is proven by whose site it is, not by DNS: the
// operator's site holds it, nobody else's can (see operatorzones.go). The
// same answer serves the claim, the sweep's attach and the daily re-check,
// so an account that stops being the operator loses its operator-zone
// domains through the ordinary revocation window.
//
// A name in a verified ACCOUNT zone is proven the same way: the zone owner's
// site holds it, nobody else's can (see zones.go). Once the zone is released
// the name falls through to the ordinary per-name proof below. So does a claim
// that must prove itself (OwnProof), in either kind of zone.
//
// found says, for a definitive "no", what stood in the way (see
// DomainClaim.CheckResult); it is never empty then.
func (s *Store) verify(ctx context.Context, site *Site, c DomainClaim) (ok bool, found string, err error) {
	if s.InOperatorZone(c.Domain) {
		ok, err := s.operatorOwns(site)
		if !ok && err == nil {
			found = c.Domain + " is inside the operator's own zone, which only the operator's sites can use"
		}
		if !ok || !c.mustProve() {
			return ok, found, err
		}
	} else if z, ok := s.accountZoneFor(c.Domain); ok {
		owner := site.Meta.OwnerAccountID
		if owner == "" || owner != z.AccountID {
			return false, c.Domain + " is inside the zone " + z.Zone + ", which another account has proved", nil
		}
		if !c.mustProve() {
			return true, "", nil
		}
	}
	if s.verifier == nil {
		return false, "this instance checks no DNS records, so no domain can be proven", nil
	}
	if ex, explains := s.verifier.(DomainExplainer); explains {
		ok, found, err = ex.Explain(ctx, hostOf(c.Domain), c.Token, s.viewHost(site))
	} else {
		ok, err = s.verifier.Verify(ctx, hostOf(c.Domain), c.Token, s.viewHost(site))
	}
	if !ok && err == nil && found == "" {
		found = "no TXT record " + c.TXTName() + " = " + c.TXTValue() + " is visible yet"
	}
	if !ok && err == nil && c.mustProve() {
		found += "; if the owner of this site uses this host already, the owner can add the address without a record"
	}
	return ok, found, err
}

// lookupFailed is what a pending claim records when its check could not be
// answered.
func lookupFailed(err error) string {
	return "the DNS lookup failed (" + err.Error() + "); it is tried again at the next check"
}

// claimIndex finds the site's claim on d, or -1.
func claimIndex(m *Meta, d string) int {
	return slices.IndexFunc(m.DomainClaims, func(c DomainClaim) bool { return c.Domain == d })
}

// ReconcileDomains is the sweep's half of verification, run per site:
// pending claims are re-checked and attached when their proof has appeared,
// or dropped once they are older than pendingClaimTTL; verified claims are
// re-checked every reverifyEvery and detached only after their proof has
// been definitively absent for revokeAfter. A lookup error changes nothing —
// a site kept too long is recoverable, a detached domain is an outage.
//
// A verified domain with no claim record predates verification and is left
// alone: there is no token to check it against.
func (s *Store) ReconcileDomains(ctx context.Context, site *Site, now time.Time) error {
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	// Read the claims under the lock, look them up outside it — DNS is slow
	// and the site lock serializes uploads — then apply each answer through
	// its own locked write.
	meta, err := readMeta(site.dir)
	if err != nil {
		return err
	}
	for _, c := range meta.DomainClaims {
		if !c.Verified() {
			if now.Sub(c.RequestedAt) > pendingClaimTTL {
				s.dropClaim(site, c.Domain)
				slog.Info("custom domain: dropped a claim that never verified", "site", site.ViewID, "domain", c.Domain)
				continue
			}
			if got, err := s.siteAtLink(c.Domain); err == nil && got.ViewID != site.ViewID {
				// Another site proved control; this claim can never verify
				// and only occupies a cap slot.
				s.dropClaim(site, c.Domain)
				slog.Info("custom domain: dropped a claim on a domain another site verified", "site", site.ViewID, "domain", c.Domain)
				continue
			}
			if s.hostForeign(site, hostOf(c.Domain)) {
				// Another account holds the host; this claim can never attach.
				s.dropClaim(site, c.Domain)
				slog.Info("custom domain: dropped a claim on a host another account holds", "site", site.ViewID, "domain", c.Domain)
				continue
			}
			if z, ok := s.accountZoneFor(c.Domain); ok && z.AccountID != site.Meta.OwnerAccountID {
				// Another account proved the zone; this claim can never verify.
				s.dropClaim(site, c.Domain)
				slog.Info("custom domain: dropped a claim inside a zone another account proved", "site", site.ViewID, "domain", c.Domain, "zone", z.Zone)
				continue
			}
			var (
				ok, viaHost bool
				found       string
				err         error
			)
			if s.vouchForClaim(site, c).Healthy {
				// Another address of the owner holds the host by its own
				// proof: no lookup needed.
				ok, viaHost = true, true
			} else {
				ok, found, err = s.verify(ctx, site, c)
			}
			if err != nil {
				slog.Warn("custom domain: verification lookup failed; will retry", "site", site.ViewID, "domain", c.Domain, "err", err)
				s.stampCheck(site, c.Domain, now, lookupFailed(err))
				continue
			}
			if !ok {
				s.stampCheck(site, c.Domain, now, found)
				continue
			}
			switch err := o.attach(site, c.Domain, now, viaHost); {
			case errors.Is(err, ErrDomainTaken):
				// Another site proved control in the meantime; this claim can
				// never verify and only occupies a cap slot.
				s.dropClaim(site, c.Domain)
				slog.Info("custom domain: dropped a claim on a domain another site verified", "site", site.ViewID, "domain", c.Domain)
			case err != nil:
				slog.Error("custom domain: could not attach a verified domain", "site", site.ViewID, "domain", c.Domain, "err", err)
			default:
				slog.Info("custom domain: verified and attached by the sweep", "site", site.ViewID, "domain", c.Domain)
			}
			continue
		}
		if c.CheckedAt != nil && now.Sub(*c.CheckedAt) < reverifyEvery {
			continue
		}
		ok, found, err := s.verify(ctx, site, c)
		if err != nil {
			slog.Warn("custom domain: re-verification lookup failed; leaving the domain attached", "site", site.ViewID, "domain", c.Domain, "err", err)
			continue
		}
		if ok {
			s.stampOK(site, c.Domain, now)
			continue
		}
		// Its own proof is gone. Another address of the owner that holds the
		// host by its own proof keeps it attached, held through the host.
		v := s.vouchFor(site, c.Domain)
		if v.Healthy {
			s.stampViaHost(site, c.Domain, now, found)
			continue
		}
		// Nothing holds the host: one clock for every address on it — from
		// the earliest voucher's window, or from now when there is none.
		clock := earliest(c.FailingSince, v.FailingSince)
		if clock == nil {
			clock = &now
		}
		if now.Sub(*clock) >= revokeAfter {
			if err := o.detach(site, c.Domain, now); err != nil {
				slog.Error("custom domain: could not detach", "site", site.ViewID, "domain", c.Domain, "err", err)
				continue
			}
			slog.Warn("custom domain: detached; its proof of ownership has been gone for longer than the revocation window", "site", site.ViewID, "domain", c.Domain)
			continue
		}
		if c.FailingSince == nil {
			slog.Warn("custom domain: proof of ownership is gone; the domain is detached if it stays gone", "site", site.ViewID, "domain", c.Domain, "after", revokeAfter)
		}
		s.markFailing(site, c.Domain, now, *clock, found)
	}
	return nil
}

// stampCheck records a check that did not prove the claim, and what it
// found: a definitive answer — or, for a pending claim only, a failed lookup
// (a verified claim's CheckedAt schedules its next re-check, so a failure
// there must leave it alone).
func (s *Store) stampCheck(site *Site, d string, now time.Time, found string) {
	s.UpdateObserved(site, func(m *Meta) error {
		if i := claimIndex(m, d); i >= 0 {
			t := now.UTC()
			m.DomainClaims[i].CheckedAt = &t
			m.DomainClaims[i].CheckResult = found
		}
		return nil
	})
}

// stampOK records a definitive positive answer of the claim's own proof,
// which also ends any revocation window that was running and makes an
// address held through the host independent.
func (s *Store) stampOK(site *Site, d string, now time.Time) {
	s.UpdateObserved(site, func(m *Meta) error {
		if i := claimIndex(m, d); i >= 0 {
			t := now.UTC()
			m.DomainClaims[i].CheckedAt = &t
			m.DomainClaims[i].FailingSince = nil
			m.DomainClaims[i].CheckResult = ""
			m.DomainClaims[i].ViaHost = false
		}
		return nil
	})
}

// stampViaHost records that a verified claim's own proof is missing but the
// host holds it: no revocation window, and found says what its own record
// would need.
func (s *Store) stampViaHost(site *Site, d string, now time.Time, found string) {
	s.UpdateObserved(site, func(m *Meta) error {
		if i := claimIndex(m, d); i >= 0 {
			t := now.UTC()
			m.DomainClaims[i].CheckedAt = &t
			m.DomainClaims[i].FailingSince = nil
			m.DomainClaims[i].CheckResult = found
			m.DomainClaims[i].ViaHost = true
		}
		return nil
	})
}

// markFailing runs a verified domain's revocation window from since.
func (s *Store) markFailing(site *Site, d string, now, since time.Time, found string) {
	s.UpdateObserved(site, func(m *Meta) error {
		if i := claimIndex(m, d); i >= 0 {
			t, f := now.UTC(), since.UTC()
			m.DomainClaims[i].CheckedAt = &t
			m.DomainClaims[i].FailingSince = &f
			m.DomainClaims[i].CheckResult = found
		}
		return nil
	})
}

// dropClaim forgets a pending claim.
func (s *Store) dropClaim(site *Site, d string) {
	s.Update(site, func(m *Meta) error {
		m.DomainClaims = slices.DeleteFunc(m.DomainClaims, func(c DomainClaim) bool { return c.Domain == d && !c.Verified() })
		return nil
	})
}

// detach turns a verified domain back into a pending claim: the index link
// goes unless it is another site's, the name leaves CustomDomains, the token
// stays so the record the owner once created is still the one that would prove
// it again.
func (o *op) detach(site *Site, d string, now time.Time) error {
	s := o.s
	if err := o.removeLinkOf(site, d); err != nil {
		return err
	}
	return s.Update(site, func(m *Meta) error {
		m.CustomDomains = slices.DeleteFunc(m.CustomDomains, func(x string) bool { return x == d })
		if i := claimIndex(m, d); i >= 0 {
			t := now.UTC()
			m.DomainClaims[i].VerifiedAt = nil
			m.DomainClaims[i].FailingSince = nil
			m.DomainClaims[i].ViaHost = false
			m.DomainClaims[i].CheckedAt = &t
			m.DomainClaims[i].RequestedAt = t
		}
		return nil
	})
}
