package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

// An address that someone other than the site's owner asks for — an admin of
// the site, a holder of its edit password — is not attached on the strength of
// what the owner holds elsewhere: another site on the host, or a zone.

func addAs(s *Store, site *Site, addr string, byOwner bool) error {
	return s.AddDomainAs(context.Background(), site, addr, byOwner)
}

func TestAddressAskedForByAnotherProvesItselfOnASharedHost(t *testing.T) {
	s, v := shareStore(t)
	shop, shared := ownedSite(t, s, "u1"), ownedSite(t, s, "u1")
	prove(t, s, v, shop, "m.test")

	if err := addAs(s, shared, "m.test/assets", false); !errors.Is(err, ErrDomainPending) {
		t.Fatalf("a path on another site's host = %v, want pending", err)
	}
	if c := claimOn(t, shared, "m.test/assets"); !c.OwnProof || c.Verified() || c.CheckResult == "" {
		t.Errorf("claim = %+v, want pending with a proof of its own and what is missing", c)
	}
	reconcile(t, s, time.Now().Add(time.Hour), shared)
	if attached(t, s, shared, "m.test/assets") {
		t.Fatal("the sweep attached it through the other site")
	}
	if got, _, err := s.ResolveAddress("m.test", "/assets/app.js"); err != nil || got.ViewID != shop.ViewID {
		t.Fatalf("/assets is served by %v, %v; want the site that holds the host", got, err)
	}

	// The owner asking for the same address is the owner's word.
	if err := s.AddDomain(shared, "m.test/assets"); err != nil {
		t.Fatalf("the owner = %v, want attached at once", err)
	}
	if c := claimOn(t, shared, "m.test/assets"); c.OwnProof || !c.ViaHost {
		t.Errorf("claim = %+v, want held through the host", c)
	}
}

func TestAddressAskedForByAnotherAttachesByItsOwnRecord(t *testing.T) {
	for _, sweep := range []bool{false, true} {
		s, v := shareStore(t)
		shop, shared := ownedSite(t, s, "u1"), ownedSite(t, s, "u1")
		prove(t, s, v, shop, "m.test")
		addAs(s, shared, "m.test/x", false)
		v.ok["m.test|"+claimOn(t, shared, "m.test/x").Token] = true
		if sweep {
			reconcile(t, s, time.Now().Add(time.Hour), shared)
		} else if err := addAs(s, shared, "m.test/x", false); err != nil {
			t.Fatalf("with its record in place = %v", err)
		}
		if c := claimFor(reload(t, s, shared), "m.test/x"); !c.Verified() || c.ViaHost {
			t.Errorf("sweep=%v: claim = %+v, want attached by its own proof", sweep, c)
		}
	}
}

func TestAnotherAddsPathsOnAHostTheSiteHoldsAlone(t *testing.T) {
	s, v := shareStore(t)
	site, other := ownedSite(t, s, "u1"), ownedSite(t, s, "u1")
	prove(t, s, v, site, "m.test")
	if err := addAs(s, site, "m.test/docs", false); err != nil {
		t.Fatalf("a path on the site's own host = %v, want attached at once", err)
	}
	mustAdd(t, s, other, "m.test/other")
	if err := addAs(s, site, "m.test/other/js", false); !errors.Is(err, ErrDomainPending) {
		t.Fatalf("with another site on the host = %v, want pending", err)
	}
}

func TestZoneNameAskedForByAnotherProvesItself(t *testing.T) {
	s, v := zoneStore(t)
	mustZone(t, s, v, "a", "customer.example")
	site := ownedSite(t, s, "a")
	one := 1
	if err := s.Update(site, func(m *Meta) error { m.QuotaDomains = &one; return nil }); err != nil {
		t.Fatal(err)
	}
	const name = "login.customer.example"
	if err := addAs(s, site, name, false); !errors.Is(err, ErrDomainPending) {
		t.Fatalf("a free name in the owner's zone = %v, want pending", err)
	}
	if err := addAs(s, site, "two.customer.example", false); !errors.Is(err, ErrTooManyDomain) {
		t.Errorf("a second one past the site's cap = %v, want ErrTooManyDomain", err)
	}
	reconcile(t, s, time.Now().Add(time.Hour), site)
	if attached(t, s, site, name) {
		t.Fatal("the sweep attached it through the zone")
	}
	if err := s.AddDomain(reload(t, s, site), name); err != nil {
		t.Fatalf("the owner = %v, want attached through the zone", err)
	}
	if n := s.countedClaims(reload(t, s, site)); n != 0 {
		t.Errorf("countedClaims = %d, want 0 once it is held through the zone", n)
	}

	v.answers["own.customer.example"] = true
	if err := addAs(s, reload(t, s, site), "own.customer.example", false); err != nil {
		t.Errorf("a name with a record of its own = %v, want attached", err)
	}
}

func TestOperatorZoneNameAskedForByAnotherProvesItself(t *testing.T) {
	s, _ := zoneStore(t)
	s.SetOperatorZones([]string{"operator.example"})
	s.SetOperatorCheck(func(id string) bool { return id == "op" })
	site := ownedSite(t, s, "op")
	if err := addAs(s, site, "status.operator.example", false); !errors.Is(err, ErrDomainPending) {
		t.Fatalf("= %v, want pending", err)
	}
	if err := s.AddDomain(site, "status.operator.example"); err != nil {
		t.Fatalf("the operator = %v, want attached", err)
	}
}

func TestClaimsOfASiteThatChangedHandsProveThemselves(t *testing.T) {
	s, v := shareStore(t)
	site, target := ownedSite(t, s, "u1"), ownedSite(t, s, "u2")
	if err := s.AddDomain(site, "m.test/x"); !errors.Is(err, ErrDomainPending) {
		t.Fatalf("= %v, want pending", err)
	}
	if _, err := s.TransferOwner(reload(t, s, site), "u1", "u2", nil, nil); err != nil {
		t.Fatal(err)
	}
	prove(t, s, v, target, "m.test")
	reconcile(t, s, time.Now().Add(time.Hour), site)
	if attached(t, s, site, "m.test/x") {
		t.Fatal("the old owner's claim attached through the new owner's host")
	}
}
