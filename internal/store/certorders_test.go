package store

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// putCertificate stores a certificate for host as Caddy's file storage does.
func putCertificate(t *testing.T, s *Store, host string, notAfter time.Time) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{host}, NotBefore: notAfter.Add(-90 * 24 * time.Hour), NotAfter: notAfter}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(s.root, "caddy", "certificates", "acme-v02.api.letsencrypt.org-directory", host)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, host+".crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
}

// One account's names without a certificate stop being ordered at the hourly
// limit. The orders of other accounts, and names that have a certificate, go on.
func TestCertificateAllowed(t *testing.T) {
	s := newTestStore(t)
	s.SetZoneNamesPerHour(12)
	now := time.Now()
	greedy, other := ownedSite(t, s, "acct-1"), ownedSite(t, s, "acct-2")
	for i := range 4 {
		mustAdd(t, s, greedy, fmt.Sprintf("n%d.greedy.example.org", i))
	}
	mustAdd(t, s, other, "www.other.example.net")
	allowed := func(host string, at time.Time) bool {
		t.Helper()
		err := s.CertificateAllowed(host, at)
		if err != nil && !errors.Is(err, ErrCertOrders) {
			t.Fatalf("%s: %v", host, err)
		}
		return err == nil
	}

	if err := s.CertificateAllowed("nobody.example.org", now); !errors.Is(err, ErrNotFound) {
		t.Errorf("a host no site is served on: %v, want ErrNotFound", err)
	}
	// One name: five tries an hour, as the CA has it.
	for i := range 6 {
		if got, want := allowed("n0.greedy.example.org", now), i < 5; got != want {
			t.Fatalf("try %d of one name allowed = %v, want %v", i+1, got, want)
		}
	}
	// All names of the account together: the limit.
	n := 5
	for i := range 3 {
		for range 5 {
			if allowed(fmt.Sprintf("N%d.greedy.example.org", i+1), now) {
				n++
			}
		}
	}
	if n != 12 {
		t.Errorf("%d orders of one account in an hour, want 12", n)
	}
	if !allowed("www.other.example.net", now) {
		t.Error("another account's name is refused because of the first")
	}
	// A certificate that is there is loaded, however many orders there were.
	putCertificate(t, s, "n0.greedy.example.org", now.Add(24*time.Hour))
	for range 20 {
		if !allowed("n0.greedy.example.org", now) {
			t.Fatal("a name with a valid certificate is refused")
		}
	}
	putCertificate(t, s, "n1.greedy.example.org", now.Add(-time.Minute))
	if allowed("n1.greedy.example.org", now) {
		t.Error("an expired certificate counts as one")
	}
	if !allowed("n1.greedy.example.org", now.Add(time.Hour)) {
		t.Error("still refused an hour later")
	}
	s.SetZoneNamesPerHour(0)
	for range 20 {
		if !allowed("n2.greedy.example.org", now) {
			t.Fatal("refused with the limit off")
		}
	}
}

// Sites without an account share by registered domain: a new site for every
// few names brings no new share.
func TestCertificateOrdersWithoutAnAccount(t *testing.T) {
	s := newTestStore(t)
	s.SetZoneNamesPerHour(3)
	now, n := time.Now(), 0
	for i := range 6 {
		site, _, err := s.Create()
		if err != nil {
			t.Fatal(err)
		}
		host := fmt.Sprintf("n%d.one.co.uk", i)
		mustAdd(t, s, site, host)
		if s.CertificateAllowed(host, now) == nil {
			n++
		}
		if i == 5 {
			mustAdd(t, s, site, "www.two.co.uk")
		}
	}
	if n != 3 {
		t.Errorf("%d orders below one domain, want 3", n)
	}
	if err := s.CertificateAllowed("www.two.co.uk", now); err != nil {
		t.Errorf("another domain: %v", err)
	}
}

// A cluster's follower may have a name's link before its site. The name needs a
// certificate to be answered at all, and shares by registered domain.
func TestCertificateOrdersForASiteThatIsNotHere(t *testing.T) {
	s := newTestStore(t)
	site := ownedSite(t, s, "acct-1")
	for i := range 5 {
		mustAdd(t, s, site, fmt.Sprintf("n%d.example.org", i))
	}
	if err := os.RemoveAll(site.Dir()); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := s.CertificateAllowed("n0.example.org", now); !errors.Is(err, ErrNotFound) {
		t.Errorf("a link that leads nowhere: %v, want ErrNotFound", err)
	}
	f, err := NewFollower(s.root, "sitebin.example", 1<<30, 1000)
	if err != nil {
		t.Fatal(err)
	}
	f.SetZoneNamesPerHour(3)
	n := 0
	for i := range 5 {
		switch err := f.CertificateAllowed(fmt.Sprintf("n%d.example.org", i), now); {
		case err == nil:
			n++
		case !errors.Is(err, ErrCertOrders):
			t.Errorf("a name whose site is not here: %v", err)
		}
	}
	if n != 3 {
		t.Errorf("%d orders below one domain, want 3", n)
	}
	if err := f.CertificateAllowed("nobody.example.org", now); !errors.Is(err, ErrNotFound) {
		t.Errorf("a name without a link: %v, want ErrNotFound", err)
	}
}
