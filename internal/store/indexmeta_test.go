package store

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// dropFromMeta removes addr from the site's CustomDomains and claims,
// leaving its index link: the state in the middle of an attach (link made,
// meta not yet written) or after a replication race.
func dropFromMeta(t *testing.T, s *Store, site *Site, addr string) {
	t.Helper()
	if err := s.Update(site, func(m *Meta) error {
		m.CustomDomains = slices.DeleteFunc(m.CustomDomains, func(x string) bool { return x == addr })
		m.DomainClaims = slices.DeleteFunc(m.DomainClaims, func(c DomainClaim) bool { return c.Domain == addr })
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// addToMeta lists addr in the site's CustomDomains with no link.
func addToMeta(t *testing.T, s *Store, site *Site, addr string) {
	t.Helper()
	if err := s.Update(site, func(m *Meta) error {
		m.CustomDomains = append(m.CustomDomains, addr)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// linkOnly makes the index link of addr to site, with no meta behind it.
func linkOnly(t *testing.T, s *Store, addr string, site *Site) {
	t.Helper()
	link := s.addrLink(addr)
	rel, err := s.relOf(link)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := opLink(s, rel, site.ViewID); err != nil {
		t.Fatal(err)
	}
}

// served reports what the three exported serving lookups answer for addr.
func served(s *Store, addr string) (byDomain, resolve, known bool) {
	_, err := s.ByDomain(addr)
	byDomain = err == nil
	host, path := hostOf(addr), pathOf(addr)
	if path == "" {
		path = "/"
	}
	_, got, err := s.ResolveAddress(host, path)
	resolve = err == nil && got == addr
	known = s.HostKnown(host)
	return
}

func TestServedAddressNeedsMetaAndLink(t *testing.T) {
	for _, addr := range []string{"example.test", "example.test/demo"} {
		t.Run(addr, func(t *testing.T) {
			s, sites := pathStore(t, 1)

			// Both: found.
			mustAdd(t, s, sites[0], addr)
			if b, r, k := served(s, addr); !b || !r || !k {
				t.Fatalf("link and meta: ByDomain=%v ResolveAddress=%v HostKnown=%v, want all true", b, r, k)
			}

			// A link whose site's meta does not list the address: not found.
			dropFromMeta(t, s, reload(t, s, sites[0]), addr)
			if !linkExists(s.addrLink(addr)) {
				t.Fatal("the test lost its link")
			}
			if b, r, k := served(s, addr); b || r || k {
				t.Fatalf("link without meta: ByDomain=%v ResolveAddress=%v HostKnown=%v, want all false", b, r, k)
			}

			// The meta listing it with no link: not found.
			s2, sites2 := pathStore(t, 1)
			addToMeta(t, s2, sites2[0], addr)
			if linkExists(s2.addrLink(addr)) {
				t.Fatal("the test made a link")
			}
			if b, r, k := served(s2, addr); b || r || k {
				t.Fatalf("meta without link: ByDomain=%v ResolveAddress=%v HostKnown=%v, want all false", b, r, k)
			}
		})
	}
}

func TestEditIndexNeedsMatchingMeta(t *testing.T) {
	s, sites := pathStore(t, 2)
	a, b := sites[0], sites[1]
	if got, err := s.ByEditID(a.EditID); err != nil || got.ViewID != a.ViewID {
		t.Fatalf("ByEditID = %v, %v", got, err)
	}
	// b's edit id now points at a: the link names a site whose meta has
	// another edit id.
	rel, err := s.relOf(filepath.Join(s.editIndexDir(), b.EditID))
	if err != nil {
		t.Fatal(err)
	}
	if err := opUnlink(s, rel); err != nil {
		t.Fatal(err)
	}
	if err := opLink(s, rel, a.ViewID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ByEditID(b.EditID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ByEditID(b) through a's meta = %v, want ErrNotFound", err)
	}
}

func TestAttachStillRefusesSecondOwner(t *testing.T) {
	s, _ := shareStore(t)
	a, b := ownedSite(t, s, "u1"), ownedSite(t, s, "u2")
	// A holds the link and not yet the meta: the middle of an attach.
	linkOnly(t, s, "example.test", a)
	if err := s.AddDomain(b, "example.test"); !errors.Is(err, ErrDomainTaken) {
		t.Fatalf("second owner's AddDomain = %v, want ErrDomainTaken", err)
	}
	got, err := s.siteAtLink("example.test")
	if err != nil || got.ViewID != a.ViewID {
		t.Fatalf("A's link changed: %v, %v", got, err)
	}
	if claims := reload(t, s, b).Meta.DomainClaims; len(claims) != 0 {
		t.Fatalf("B holds a claim: %+v", claims)
	}
}

func TestHostShareSeesUnfinishedAttach(t *testing.T) {
	s, _ := shareStore(t)
	a, b := ownedSite(t, s, "u1"), ownedSite(t, s, "u2")
	linkOnly(t, s, "example.test", a)
	if err := s.AddDomain(b, "example.test/x"); !errors.Is(err, ErrDomainTaken) {
		t.Fatalf("another owner's path on a host with an unfinished attach = %v, want ErrDomainTaken", err)
	}
}
