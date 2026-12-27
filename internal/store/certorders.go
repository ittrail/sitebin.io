package store

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"golang.org/x/net/publicsuffix"
)

// ErrCertOrders refuses a certificate order that would go over the limit of
// new names per hour.
var ErrCertOrders = errors.New("too many certificate orders")

// certTriesPerName is how often one name without a certificate is tried in an
// hour. The CA refuses a name for the rest of the hour after five failed
// validations, so more would only use up its owner's share.
const certTriesPerName = 5

// certOrders remembers the certificate orders of the last hour, per account.
// In memory only: a restart forgets them, and each cluster node counts its own.
type certOrders struct {
	mu    sync.Mutex
	tries map[string][]certTry // by orderKey, oldest first
	told  map[string]time.Time // by orderKey: when its limit was last logged
}

type certTry struct {
	host string
	at   time.Time
}

// CertificateAllowed answers Caddy's question whether it may load or order a
// certificate for host. Caddy asks for every handshake it has no certificate
// in memory for, so also for a name that has had one for months, after each
// restart. A name with a valid certificate in Caddy's storage is therefore
// always allowed.
//
// Any other name makes Caddy place an order, and all customers share the CA's
// limit on orders. A name that does not point here fails each time, and an
// own TXT proof is enough to attach one. So one account's orders count, failed
// or not, against the same number an hour as its new zone names
// (SetZoneNamesPerHour). Whether the name resolves to this instance is not
// asked: behind a CDN it does not, and works.
//
// On a cluster's follower a name whose site is not here is allowed, too
// (HostKnown). Its order counts for the name's registered domain, because the
// account is in the site's settings.
//
// It returns ErrNotFound for a host no site is served on and ErrCertOrders
// over the limit.
func (s *Store) CertificateAllowed(host string, now time.Time) error {
	h, err := normalizeDomain(host)
	if err != nil {
		return ErrNotFound
	}
	site := s.servedOn(h)
	if site == nil && !s.linkedElsewhere(h) {
		return ErrNotFound
	}
	if s.zones.perHour <= 0 || s.hasCertificate(h, now) {
		return nil
	}
	key := orderKey(site, h)
	err = s.certOrders.take(key, h, now, s.zones.perHour)
	if err != nil && s.certOrders.tell(key, now) {
		slog.Warn("certificates: no more orders for now", "for", key, "host", h, "err", err)
	}
	return err
}

// tell reports whether a refusal for key is to be logged: once an hour, since
// whoever opens the connections decides how many there are.
func (c *certOrders) tell(key string, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	maps.DeleteFunc(c.told, func(_ string, at time.Time) bool { return now.Sub(at) >= time.Hour })
	if _, ok := c.told[key]; ok {
		return false
	}
	if c.told == nil {
		c.told = map[string]time.Time{}
	}
	c.told[key] = now
	return true
}

// orderKey is whose share an order for h is: the site's account, or the
// registered domain where the site has none, or is not here (nil). Sites
// without an account cost nothing to make, so a share for each would be no
// limit.
func orderKey(site *Site, h string) string {
	if site != nil && site.Meta.OwnerAccountID != "" {
		return "account " + site.Meta.OwnerAccountID
	}
	if d, err := publicsuffix.EffectiveTLDPlusOne(h); err == nil {
		return "domain " + d
	}
	return "domain " + h
}

// take records an order for host, or refuses it.
func (c *certOrders) take(key, host string, now time.Time, perHour int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, tries := range c.tries {
		tries = slices.DeleteFunc(tries, func(t certTry) bool { return now.Sub(t.at) >= time.Hour })
		if len(tries) == 0 {
			delete(c.tries, k)
		} else {
			c.tries[k] = tries
		}
	}
	tries := c.tries[key]
	if len(tries) >= perHour {
		return fmt.Errorf("%w: at most %d an hour for %s", ErrCertOrders, perHour, key)
	}
	n := 0
	for _, t := range tries {
		if t.host == host {
			n++
		}
	}
	if n >= certTriesPerName {
		return fmt.Errorf("%w: at most %d an hour for one name", ErrCertOrders, certTriesPerName)
	}
	if c.tries == nil {
		c.tries = map[string][]certTry{}
	}
	c.tries[key] = append(tries, certTry{host, now})
	return nil
}

// hasCertificate reports whether Caddy's storage holds a certificate for h, of
// any issuer, that has not expired. On a cluster node this is the node's own
// copy of the storage.
func (s *Store) hasCertificate(h string, now time.Time) bool {
	dir := filepath.Join(s.root, "caddy", "certificates")
	issuers, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, i := range issuers {
		raw, err := os.ReadFile(filepath.Join(dir, i.Name(), h, h+".crt"))
		if err != nil {
			continue
		}
		block, _ := pem.Decode(raw) // the leaf comes first
		if block == nil {
			continue
		}
		if leaf, err := x509.ParseCertificate(block.Bytes); err == nil && now.Before(leaf.NotAfter) {
			return true
		}
	}
	return false
}
