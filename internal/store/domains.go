package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

var domainLabelRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

// normalizeDomain lowercases and validates a hostname (no scheme, no port).
func normalizeDomain(domain string) (string, error) {
	d := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(domain), "."))
	if d == "" || len(d) > 253 {
		return "", ErrBadDomain
	}
	labels := strings.Split(d, ".")
	if len(labels) < 2 {
		return "", ErrBadDomain
	}
	for _, l := range labels {
		if len(l) > 63 || !domainLabelRe.MatchString(l) {
			return "", ErrBadDomain
		}
	}
	return d, nil
}

// AddDomain claims a custom domain for the site and attaches it if its DNS
// proves control (see domainverify.go). Domains on the instance's own domains
// are refused: user content never lives there.
//
// It returns nil when the domain is attached (now, or already), and
// ErrDomainPending when the claim is recorded but the proof is not in place —
// the claim, with the records to create, is then in site.Meta.DomainClaims.
// Calling again re-checks with the same token.
//
// The site's owner is asking; AddDomainAs is for everybody else who may
// manage the site.
func (s *Store) AddDomain(site *Site, domain string) error {
	return s.AddDomainAs(context.Background(), site, domain, true)
}

// AddDomainAs is AddDomain for a request: ctx ends the DNS lookup with it, and
// byOwner says whether the account that owns the site is asking. Someone who
// only manages this one site — an admin, a holder of its edit password — may
// add any address too, but not on the strength of what the owner holds
// elsewhere: such a claim (DomainClaim.OwnProof) waits for a DNS record of its
// own, or for the owner to ask for the same address.
func (s *Store) AddDomainAs(ctx context.Context, site *Site, domain string, byOwner bool) error {
	byOwner = byOwner || site.Meta.OwnerAccountID == "" // nobody's elsewhere to lean on
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	d, err := normalizeAddress(domain)
	if err != nil {
		return err
	}
	host := hostOf(d)
	for _, r := range s.reserved {
		if host == r || strings.HasSuffix(host, "."+r) {
			return fmt.Errorf("%w: %s is reserved by this Sitebin instance", ErrBadDomain, host)
		}
	}
	now := time.Now().UTC()
	viaZone, err := s.refuseForeignZone(site, d, now, byOwner)
	if err != nil {
		return err
	}
	if slices.Contains(site.Meta.CustomDomains, d) {
		if got, err := s.siteAtLink(d); err == nil && got.ViewID == site.ViewID {
			// Already ours, idempotent — and for an address held through the
			// host, the owner's "check now" for a record of its own.
			s.recheckOwnProof(ctx, site, d, now)
			return nil
		}
	}
	// Attached elsewhere: someone else proved control. A pending claim on
	// another site is not that, and is not a reason to refuse.
	if linkExists(s.addrLink(d)) {
		if got, err := s.siteAtLink(d); err == nil && got.ViewID != site.ViewID {
			return ErrDomainTaken
		}
	}
	// Another account holds the host: every address on it belongs to one
	// owner, whatever DNS says about this claim.
	if s.hostForeign(site, host) {
		return ErrDomainTaken
	}
	// The per-site cap counts verified AND pending, so claims cannot be
	// sprayed: the owner's tier value if stamped, else the instance default.
	// Names held through the owner's own zone are exempt: unlimited.
	cap := maxDomainsPerSite
	if site.Meta.QuotaDomains != nil {
		cap = *site.Meta.QuotaDomains
	}
	if !viaZone && claimIndex(&site.Meta, d) < 0 && s.countedClaims(site) >= cap {
		return fmt.Errorf("%w: at most %d custom domain(s) allowed for this site", ErrTooManyDomain, cap)
	}

	var claim DomainClaim
	err = s.Update(site, func(m *Meta) error {
		if i := claimIndex(m, d); i >= 0 {
			if byOwner {
				m.DomainClaims[i].OwnProof = false // the owner wants it too
			}
			claim = m.DomainClaims[i]
			return nil
		}
		claim = DomainClaim{Domain: d, Token: newClaimToken(), RequestedAt: now, OwnProof: !byOwner}
		m.DomainClaims = append(m.DomainClaims, claim)
		return nil
	})
	if err != nil {
		return err
	}
	if claim.Verified() {
		// Verified in meta but not indexed (a lost link): repair the index.
		return o.attach(site, d, now, claim.ViaHost)
	}
	// Another address of the owner holds the host by its own proof: this one
	// attaches through it, with no lookup.
	if !viaZone && s.vouchForClaim(site, claim).Healthy {
		return o.attach(site, d, now, true)
	}
	ok, found, verr := s.verify(ctx, site, claim)
	if verr != nil {
		s.stampCheck(site, d, now, lookupFailed(verr))
		return fmt.Errorf("%w: the DNS lookup failed (%v); try again in a moment", ErrDomainPending, verr)
	}
	if !ok {
		s.stampCheck(site, d, now, found)
		return fmt.Errorf("%w: %s", ErrDomainPending, found)
	}
	return o.attach(site, d, now, false)
}

// recheckOwnProof looks up the own proof of an attached address held through
// the host, and makes it independent when the proof is there. Anything else —
// no proof yet, a failed lookup, an address that is not held through the
// host — leaves it as it is: it stays attached either way.
func (s *Store) recheckOwnProof(ctx context.Context, site *Site, d string, now time.Time) {
	c, ok := claimOf(site.Meta, d)
	if !ok || !c.ViaHost {
		return
	}
	if proven, _, err := s.verify(ctx, site, c); err == nil && proven {
		s.stampOK(site, d, now)
	}
}

// attach indexes a domain for the site and records it as verified — by its
// own proof, or through the host (viaHost; see hostshare.go). It is the ONLY
// place a domain enters the index and CustomDomains.
func (o *op) attach(site *Site, d string, now time.Time, viaHost bool) error {
	s := o.s
	if s.hostForeign(site, hostOf(d)) {
		return ErrDomainTaken
	}
	link := s.addrLink(d)
	rel, err := s.relOf(link)
	if err != nil {
		return fmt.Errorf("index domain: %w", err)
	}
	if linkExists(link) {
		got, err := s.siteAtLink(d)
		if err != nil || got.ViewID != site.ViewID {
			if err == nil {
				return ErrDomainTaken
			}
			// dangling: the sweep would prune it; take it now
			o.unlink(rel)
		}
	}
	if !linkExists(link) {
		if err := o.change(func() error {
			if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
				return fmt.Errorf("index domain: %w", err)
			}
			if err := o.link(rel, site.ViewID); err != nil {
				return fmt.Errorf("index domain: %w", err)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	err = s.Update(site, func(m *Meta) error {
		if !slices.Contains(m.CustomDomains, d) {
			m.CustomDomains = append(m.CustomDomains, d)
		}
		t := now.UTC()
		if i := claimIndex(m, d); i >= 0 {
			c := &m.DomainClaims[i]
			if c.VerifiedAt == nil {
				c.VerifiedAt = &t
			}
			c.CheckedAt = &t
			c.FailingSince = nil
			c.CheckResult = ""
			c.ViaHost = viaHost
		} else {
			m.DomainClaims = append(m.DomainClaims, DomainClaim{Domain: d, Token: newClaimToken(), RequestedAt: t, VerifiedAt: &t, CheckedAt: &t, ViaHost: viaHost})
		}
		return nil
	})
	if err != nil {
		o.removeLink(d)
		return err
	}
	return nil
}

// removeLink drops the index entry for d, tolerating its absence. A path
// address's host folder goes with its last link.
func (o *op) removeLink(d string) error { return o.dropLink(o.s.addrLink(d)) }

// removeLinkOf is removeLink for an address that site gives up. A site can
// name or claim one that another site has by now, and then the link is that
// one's and stays. A link that leads to no site is nobody's and goes. Where
// whose it is cannot be told, that is the error.
func (o *op) removeLinkOf(site *Site, d string) error {
	switch got, err := o.s.siteAtLink(d); {
	case err == nil && got.ViewID != site.ViewID:
		return nil
	case err != nil && !errors.Is(err, ErrNotFound):
		return fmt.Errorf("the site at %s: %w", d, err)
	}
	return o.removeLink(d)
}

// dropLink is removeLink for the link at an absolute path.
func (o *op) dropLink(link string) error {
	rel, err := o.s.relOf(link)
	if err != nil {
		return err
	}
	return o.change(func() error {
		if err := o.unlink(rel); err != nil {
			return err
		}
		if host := filepath.Dir(link); filepath.Dir(host) == o.s.pathIndexDir() {
			os.Remove(host) // only succeeds once it is empty
		}
		return nil
	})
}

// RemoveDomain detaches a verified domain, or forgets a pending claim.
func (s *Store) RemoveDomain(site *Site, domain string) error {
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	d, err := normalizeAddress(domain)
	if err != nil {
		return err
	}
	l := o.lockSite(site.ViewID)
	l.Lock()
	defer l.Unlock()

	meta, err := readMeta(site.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return ErrNotFound
		}
		return err
	}
	if err := site.allows(meta); err != nil {
		return err
	}
	if err := o.removeDomainLocked(site, &meta, d); err != nil {
		return err
	}
	meta.UpdatedAt = time.Now().UTC()
	if err := o.change(func() error { return writeMeta(site.dir, meta) }); err != nil {
		return err
	}
	site.Meta = meta
	return nil
}

// removeDomainLocked detaches the normalized address d from meta, which the
// caller read under the site lock and writes afterwards: the index link goes
// (when it is this site's, or dangling) and the claim, the domain and every
// stored rule that mentions it are pruned. ErrNotFound when the site neither
// holds nor claims d.
func (o *op) removeDomainLocked(site *Site, m *Meta, d string) error {
	if !slices.Contains(m.CustomDomains, d) && claimIndex(m, d) < 0 {
		return ErrNotFound
	}
	if err := o.removeLinkOf(site, d); err != nil {
		return err
	}
	m.CustomDomains = slices.DeleteFunc(m.CustomDomains, func(x string) bool { return x == d })
	m.DomainClaims = slices.DeleteFunc(m.DomainClaims, func(c DomainClaim) bool { return c.Domain == d })
	m.dropAddressRules(d)
	return nil
}

// HasDomainClaim reports whether the site claims domain, verified or not.
func (s *Site) HasDomainClaim(domain string) bool {
	d, err := normalizeAddress(domain)
	if err != nil {
		return false
	}
	return slices.Contains(s.Meta.CustomDomains, d) || claimIndex(&s.Meta, d) >= 0
}

// PendingDomains returns the site's claims that are not attached yet.
func (s *Site) PendingDomains() []DomainClaim {
	var out []DomainClaim
	for _, c := range s.Meta.DomainClaims {
		if !c.Verified() {
			out = append(out, c)
		}
	}
	return out
}

// DanglingIndexLinks returns index entries whose target site no longer
// exists (for the cleanup worker).
func (s *Store) DanglingIndexLinks() ([]string, error) {
	var out []string
	for _, dir := range []string{s.editIndexDir(), s.domainIndexDir(), s.addressIndexDir()} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			p := filepath.Join(dir, e.Name())
			if linkDangling(p) {
				out = append(out, p)
			}
		}
	}
	for _, p := range s.pathLinks() {
		if linkDangling(p) {
			out = append(out, p)
		}
	}
	return out, nil
}
