package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// pathStore is a store with verification off and n fresh sites of one owner.
func pathStore(t *testing.T, n int) (*Store, []*Site) {
	t.Helper()
	s := newTestStore(t)
	s.SetDomainVerifier(TrustingVerifier{}, "sitebin.example")
	var sites []*Site
	for i := 0; i < n; i++ {
		site, _, err := s.Create()
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Update(site, func(m *Meta) error { m.OwnerAccountID = "u1"; return nil }); err != nil {
			t.Fatal(err)
		}
		sites = append(sites, site)
	}
	return s, sites
}

func mustAdd(t *testing.T, s *Store, site *Site, addr string) {
	t.Helper()
	if err := s.AddDomain(site, addr); err != nil {
		t.Fatalf("AddDomain(%s): %v", addr, err)
	}
}

func TestAttachPathAddressIndexes(t *testing.T) {
	s, sites := pathStore(t, 2)
	a, b := sites[0], sites[1]
	mustAdd(t, s, a, "m.at")
	mustAdd(t, s, b, "m.at/demos/k1")
	if got, err := s.ByDomain("m.at/demos/k1"); err != nil || got.ViewID != b.ViewID {
		t.Fatalf("ByDomain(path) = %v, %v; want b", got, err)
	}
	if got, err := s.ByDomain("m.at"); err != nil || got.ViewID != a.ViewID {
		t.Fatalf("ByDomain(host) = %v, %v; want a", got, err)
	}
	if !linkExists(filepath.Join(s.Root(), "path-index", "m.at", "demos+k1")) {
		t.Fatal("the path address has no link in path-index/m.at/demos+k1")
	}
	if !slicesContains(b.Meta.CustomDomains, "m.at/demos/k1") {
		t.Fatalf("CustomDomains = %v", b.Meta.CustomDomains)
	}
}

func slicesContains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

func TestResolveAddressLongestPrefix(t *testing.T) {
	s, sites := pathStore(t, 3)
	a, b, c := sites[0], sites[1], sites[2]
	mustAdd(t, s, a, "m.at")
	mustAdd(t, s, b, "m.at/demos")
	mustAdd(t, s, c, "m.at/demos/k1")
	cases := []struct{ path, want, addr string }{
		{"/demos/k1/x.css", c.ViewID, "m.at/demos/k1"},
		{"/demos/k1/", c.ViewID, "m.at/demos/k1"},
		{"/demos/k1", c.ViewID, "m.at/demos/k1"},
		{"/demos/k10", b.ViewID, "m.at/demos"},
		{"/demos", b.ViewID, "m.at/demos"},
		{"/demosx", a.ViewID, "m.at"},
		{"/", a.ViewID, "m.at"},
		{"", a.ViewID, "m.at"},
	}
	for _, tc := range cases {
		got, addr, err := s.ResolveAddress("m.at", tc.path)
		if err != nil || got.ViewID != tc.want || addr != tc.addr {
			t.Errorf("ResolveAddress(%q) = %v, %q, %v; want %s at %s", tc.path, got, addr, err, tc.want, tc.addr)
		}
	}
	if _, _, err := s.ResolveAddress("M.AT", "/demos/k1/"); err != nil {
		t.Errorf("the host is matched case-insensitively: %v", err)
	}
	s2, only := pathStore(t, 1)
	mustAdd(t, s2, only[0], "n.at/a")
	if _, _, err := s2.ResolveAddress("n.at", "/other"); !errors.Is(err, ErrNotFound) {
		t.Errorf("an empty root must be ErrNotFound, got %v", err)
	}
}

// breakMeta makes a site's meta.json unreadable as a site, as a torn write or
// a disk fault would: the file is there, but no site can be read from it.
func breakMeta(t *testing.T, s *Store, site *Site) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(s.Root(), "sites", site.ViewID, "meta.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A site that is attached but cannot be read is not "no site": authz must be
// able to tell a fault from a deleted site (the 2026-11-14 outage, where both
// looked like "Site not found").
func TestResolveAddressUnreadableSiteIsAnError(t *testing.T) {
	s, sites := pathStore(t, 1)
	mustAdd(t, s, sites[0], "m.at")
	breakMeta(t, s, sites[0])
	_, _, err := s.ResolveAddress("m.at", "/")
	if err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("ResolveAddress on an unreadable site = %v, want an error that is not ErrNotFound", err)
	}
	if !strings.Contains(err.Error(), "m.at") {
		t.Errorf("the error does not name the address: %v", err)
	}
}

// A path address whose site cannot be read must not fall back to the host's
// site: that would serve another site's files at the path.
func TestResolveAddressUnreadablePathDoesNotFallBack(t *testing.T) {
	s, sites := pathStore(t, 2)
	host, path := sites[0], sites[1]
	mustAdd(t, s, host, "m.at")
	mustAdd(t, s, path, "m.at/docs")
	breakMeta(t, s, path)
	got, _, err := s.ResolveAddress("m.at", "/docs/a.html")
	if err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("ResolveAddress = %v, %v; want the path site's read error", got, err)
	}
	if !strings.Contains(err.Error(), "m.at/docs") {
		t.Errorf("the error does not name the path address: %v", err)
	}
	// The host itself still resolves.
	if got, _, err := s.ResolveAddress("m.at", "/other"); err != nil || got.ViewID != host.ViewID {
		t.Fatalf("the host = %v, %v; want its own site", got, err)
	}
}

// Not found still means not found, and says which kind.
func TestResolveAddressNotFoundSaysWhy(t *testing.T) {
	s, sites := pathStore(t, 3) // the third stays: without any, the sites would be missing, not gone
	mustAdd(t, s, sites[0], "m.at")
	mustAdd(t, s, sites[1], "n.at/a")
	_, _, err := s.ResolveAddress("x.at", "/")
	if !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "nothing is attached at x.at") {
		t.Errorf("unknown host = %v, want ErrNotFound saying nothing is attached", err)
	}
	// The site's meta.json stops naming the host behind its link (a crash
	// between the link and the meta of a detach): the site is there, only
	// the link is stale, and the reason must not say the site is gone.
	if err := s.Update(sites[0], func(m *Meta) error { m.CustomDomains = nil; return nil }); err != nil {
		t.Fatal(err)
	}
	_, _, err = s.ResolveAddress("m.at", "/")
	if !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "the index link of m.at leads to a site that does not name it") {
		t.Errorf("stale host link = %v, want ErrNotFound saying the link's site does not name the host", err)
	}
	// The site's folder disappears behind its host link (a crash mid-delete).
	if err := os.RemoveAll(filepath.Join(s.Root(), "sites", sites[0].ViewID)); err != nil {
		t.Fatal(err)
	}
	_, _, err = s.ResolveAddress("m.at", "/")
	if !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "leads to no site") {
		t.Errorf("dangling host link = %v, want ErrNotFound saying the link leads to no site", err)
	}
	// A dangling path link still falls back to what the host serves (here:
	// nothing), as before.
	if err := os.RemoveAll(filepath.Join(s.Root(), "sites", sites[1].ViewID)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ResolveAddress("n.at", "/a/x"); !errors.Is(err, ErrNotFound) {
		t.Errorf("dangling path link = %v, want ErrNotFound", err)
	}
}

func TestHostKnownPathOnly(t *testing.T) {
	s, sites := pathStore(t, 1)
	mustAdd(t, s, sites[0], "m.at/a")
	if !s.HostKnown("m.at") {
		t.Error("a host with only a path address must be known (TLS)")
	}
	if s.HostKnown("x.at") {
		t.Error("an unknown host must not be known")
	}
	if got := s.HostAddresses("m.at"); len(got) != 1 || got[0].Addr != "m.at/a" || got[0].Site.ViewID != sites[0].ViewID {
		t.Errorf("HostAddresses = %+v", got)
	}
}

func TestCountDomainsCountsPaths(t *testing.T) {
	s, sites := pathStore(t, 2)
	mustAdd(t, s, sites[0], "m.at")
	mustAdd(t, s, sites[1], "m.at/a")
	mustAdd(t, s, sites[1], "n.at/b")
	if n, err := s.CountDomains(); err != nil || n != 3 {
		t.Fatalf("CountDomains = %d, %v; want 3", n, err)
	}
}

func TestDeleteRemovesPathLinks(t *testing.T) {
	s, sites := pathStore(t, 1)
	mustAdd(t, s, sites[0], "m.at/a")
	if err := s.Delete(sites[0]); err != nil {
		t.Fatal(err)
	}
	if linkExists(filepath.Join(s.Root(), "path-index", "m.at", "a")) {
		t.Fatal("Delete left the path link behind")
	}
	if s.HostKnown("m.at") {
		t.Fatal("the host is still known after its only site was deleted")
	}
}

func TestRemoveDomainPathAddress(t *testing.T) {
	s, sites := pathStore(t, 1)
	mustAdd(t, s, sites[0], "m.at/a")
	if err := s.RemoveDomain(sites[0], "m.at/a"); err != nil {
		t.Fatal(err)
	}
	if s.HostKnown("m.at") || len(sites[0].Meta.CustomDomains) != 0 {
		t.Fatalf("still attached: %v", sites[0].Meta.CustomDomains)
	}
}

func TestDanglingIndexLinksFindsPathLinks(t *testing.T) {
	s, sites := pathStore(t, 1)
	mustAdd(t, s, sites[0], "m.at/a")
	// The site's folder disappears behind the link (a crash mid-delete).
	if err := os.RemoveAll(filepath.Join(s.Root(), "sites", sites[0].ViewID)); err != nil {
		t.Fatal(err)
	}
	links, err := s.DanglingIndexLinks()
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(s.Root(), "path-index", "m.at", "a")
	found := false
	for _, l := range links {
		if l == want {
			found = true
		}
	}
	if !found {
		t.Fatalf("DanglingIndexLinks = %v, want it to include %s", links, want)
	}
}

func TestRedirectAndTargetAcceptPaths(t *testing.T) {
	s, sites := pathStore(t, 1)
	site := sites[0]
	mustAdd(t, s, site, "m.at/old")
	mustAdd(t, s, site, "m.at/new")
	if err := s.SetDomainRedirect(site, "m.at/old", "m.at/new", 301); err != nil {
		t.Fatalf("SetDomainRedirect: %v", err)
	}
	if r, ok := site.Meta.DomainRedirect("m.at/old"); !ok || r.To != "m.at/new" {
		t.Fatalf("DomainRedirect = %+v, %v", r, ok)
	}
	cs, ct := containerSite(t)
	if err := cs.SyncAddresses(ct, []string{"web:3000", "web:4000"}); err != nil {
		t.Fatal(err)
	}
	if err := cs.AddDomain(ct, "c.at/api"); err != nil {
		t.Fatal(err)
	}
	if err := cs.SetDomainTarget(ct, "c.at/api", "web:4000"); err != nil {
		t.Fatalf("SetDomainTarget: %v", err)
	}
	if got := ct.Meta.DomainEndpoint("c.at/api"); got != "web:4000" {
		t.Fatalf("DomainEndpoint = %q", got)
	}
}

func TestTXTNameUsesHost(t *testing.T) {
	if got := (DomainClaim{Domain: "m.at/a"}).TXTName(); got != "_sitebin-challenge.m.at" {
		t.Fatalf("TXTName = %q", got)
	}
}
