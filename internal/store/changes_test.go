package store

import (
	"bytes"
	"context"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/provenance"
)

type mark struct {
	Unit string
	Fast bool
}

// recorder is an observer that remembers every mark, and can be given a
// check to run at each one (the lock-order test).
type recorder struct {
	mu    sync.Mutex
	marks []mark
	each  func(unit string, fast bool)
}

func (r *recorder) observe(unit string, fast bool) {
	if r.each != nil {
		r.each(unit, fast)
	}
	r.mu.Lock()
	r.marks = append(r.marks, mark{unit, fast})
	r.mu.Unlock()
}

// take returns the marks since the last call, as a set of "unit" or
// "unit!" (not fast) strings.
func (r *recorder) take() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	seen := map[string]bool{}
	for _, m := range r.marks {
		k := m.Unit
		if !m.Fast {
			k += "!slow"
		}
		seen[k] = true
	}
	r.marks = nil
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func observed(t *testing.T) (*Store, *recorder) {
	t.Helper()
	s := newTestStore(t)
	r := &recorder{}
	s.OnUnitChanged(r.observe)
	return s, r
}

func want(units ...string) []string {
	sort.Strings(units)
	return units
}

func sameSet(t *testing.T, what string, got, wantSet []string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(wantSet, "\n") {
		t.Errorf("%s: marked\n  %s\nwant\n  %s", what, strings.Join(got, "\n  "), strings.Join(wantSet, "\n  "))
	}
}

func TestChangesNamed(t *testing.T) {
	s, r := observed(t)

	site, _, err := s.Create()
	if err != nil {
		t.Fatal(err)
	}
	id := site.ViewID
	sameSet(t, "Create", r.take(), want(SiteUnit(id), IndexUnit("edit-index/"+site.EditID)))

	if err := s.SaveFile(site, "index.html", strings.NewReader("hi")); err != nil {
		t.Fatal(err)
	}
	sameSet(t, "SaveFile", r.take(), want(SiteUnit(id)))

	// An atomic upload: staging below tmp/ is node-local and marks nothing;
	// the commit marks the site.
	rep, err := s.BeginMerge(site)
	if err != nil {
		t.Fatal(err)
	}
	if err := rep.SaveFile("release/latest.yml", strings.NewReader("version: 1")); err != nil {
		t.Fatal(err)
	}
	sameSet(t, "BeginMerge staging", r.take(), want())
	if err := rep.Commit(); err != nil {
		t.Fatal(err)
	}
	sameSet(t, "BeginMerge commit", r.take(), want(SiteUnit(id)))

	if err := s.SetQuotaAccountBytes(site, 1<<20); err != nil {
		t.Fatal(err)
	}
	sameSet(t, "SetQuotaAccountBytes", r.take(), want(SiteUnit(id)))
	if _, err := s.AddFormKnown(site, Form{Name: "n", Recipient: "r@example.org"}, 5, &FormShortcut{Owner: "acct", Via: FormViaSignIn}); err != nil {
		t.Fatal(err)
	}
	sameSet(t, "AddFormKnown", r.take(), want(SiteUnit(id)))

	s.RecordView(site)
	sameSet(t, "RecordView", r.take(), want(SiteStatsUnit(id)+"!slow"))

	if err := s.RecordProvenance(site, provenance.Entry{Action: "x"}); err != nil {
		t.Fatal(err)
	}
	sameSet(t, "RecordProvenance", r.take(), want(SiteStatsUnit(id), SiteStatsUnit(id)+"!slow"))

	if err := s.AddDomain(site, "example.test"); err != nil {
		t.Fatal(err)
	}
	sameSet(t, "AddDomain host", r.take(), want(IndexUnit("domain-index/example.test"), SiteUnit(id)))

	if err := s.AddDomain(site, "example.test/docs"); err != nil {
		t.Fatal(err)
	}
	sameSet(t, "AddDomain path", r.take(), want(IndexUnit("path-index/example.test/docs"), SiteUnit(id)))

	if err := s.RemoveDomain(site, "example.test/docs"); err != nil {
		t.Fatal(err)
	}
	sameSet(t, "RemoveDomain path", r.take(), want(IndexUnit("path-index/example.test/docs"), SiteUnit(id)))
	if err := s.RemoveDomain(site, "example.test"); err != nil {
		t.Fatal(err)
	}
	sameSet(t, "RemoveDomain host", r.take(), want(IndexUnit("domain-index/example.test"), SiteUnit(id)))

	if err := s.SetTrusted(site, true); err != nil {
		t.Fatal(err)
	}
	sameSet(t, "SetTrusted", r.take(), want(SiteUnit(id)))

	end, err := s.BeginGitWrite(site, func() {})
	if err != nil {
		t.Fatal(err)
	}
	r.take()
	end()
	sameSet(t, "BeginGitWrite end", r.take(), want(SiteGitUnit(id)))

	// Two ports: the first takes the site's own address, the second a label.
	csite, _, _ := s.Create()
	r.take()
	if err := s.Update(csite, func(m *Meta) error { m.Mode = ModeContainer; return nil }); err != nil {
		t.Fatal(err)
	}
	r.take()
	if err := s.SyncAddresses(csite, []string{"web:80", "api:81"}); err != nil {
		t.Fatal(err)
	}
	if len(csite.Meta.Addresses) != 2 {
		t.Fatalf("addresses: %+v", csite.Meta.Addresses)
	}
	label := csite.Meta.Addresses[1].Label
	sameSet(t, "SyncAddresses", r.take(), want(SiteUnit(csite.ViewID), IndexUnit("address-index/"+label)))

	// ClaimZone and AddReport.
	s.SetDomainVerifier(noProof{}, "sitebin.example")
	s.SetZoneCheck(func(string) (int, error) { return 5, nil })
	if _, err := s.ClaimZone(context.Background(), "acct", "zone.example.net"); err == nil {
		t.Fatal("zone should stay pending")
	}
	sameSet(t, "ClaimZone", r.take(), want(UnitZones))
	if err := s.AddReport(Report{Time: time.Now(), Target: "t", Reason: "r"}); err != nil {
		t.Fatal(err)
	}
	sameSet(t, "AddReport", r.take(), want(UnitReports))
	if _, err := s.PurgeReports(time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	sameSet(t, "PurgeReports", r.take(), want(UnitReports))

	// Delete: the folder, its stats and git, the edit link and every domain.
	s.SetDomainVerifier(TrustingVerifier{}, "sitebin.example")
	if err := s.AddDomain(site, "gone.example.test"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddDomain(site, "gone.example.test/p"); err != nil {
		t.Fatal(err)
	}
	r.take()
	if err := s.Delete(site); err != nil {
		t.Fatal(err)
	}
	sameSet(t, "Delete", r.take(), want(
		SiteUnit(id), SiteStatsUnit(id)+"!slow", SiteGitUnit(id),
		IndexUnit("edit-index/"+site.EditID),
		IndexUnit("domain-index/gone.example.test"),
		IndexUnit("path-index/gone.example.test/p"),
	))

	// Deleting the container site removes its address link.
	if err := s.Delete(csite); err != nil {
		t.Fatal(err)
	}
	got := r.take()
	if !contains(got, IndexUnit("address-index/"+label)) {
		t.Errorf("Delete of a container site did not mark its address link: %v", got)
	}
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// TestReadsMarkNothing calls every method of notWriting with valid
// arguments on a populated store and demands silence.
func TestReadsMarkNothing(t *testing.T) {
	s, r := observed(t)
	site, _, _ := s.Create()
	s.SaveFile(site, "index.html", strings.NewReader("hi"))
	s.SaveFile(site, "sub/a.txt", strings.NewReader("a"))
	s.AddDomain(site, "client.example.org")
	s.RecordView(site)
	s.RecordProvenance(site, provenance.Entry{Action: "x"})
	s.AddReport(Report{Time: time.Now(), Target: "t", Reason: "r"})
	// An owned site whose account cap binds, and a second site of the same
	// owner: the account storage reads walk the owner's other sites.
	owned := func(m *Meta) error { m.OwnerAccountID, m.QuotaAccountBytes = "acct", 1<<19; return nil }
	s.Update(site, owned)
	other, _, _ := s.Create()
	s.SaveFile(other, "o.txt", strings.NewReader("o"))
	s.Update(other, owned)
	// The first site tests the second.
	if err := s.StartTest(site, other, Test{
		ID:       "k3x9ab",
		Goal:     AnalyticsGoal{Name: "Enquiry", Type: "event", Value: "sitebin:form"},
		Versions: []TestVersion{{Key: "b", Site: other.ViewID, Share: 50}},
	}, nil); err != nil {
		t.Fatal(err)
	}
	volume := newVolumeSite(t, s)
	r.take()

	calls := map[string]func(){
		"AbuseRules":            func() { s.AbuseRules() },
		"AccountBoundAddresses": func() { s.AccountBoundAddresses(&site.Meta, "acct") },
		"AccountUsage":          func() { s.AccountUsage(site) },
		"AllSites":              func() { s.AllSites() },
		"ByteCap":               func() { s.ByteCap(site) },
		"MeasureAccounts":       func() { s.MeasureAccounts() },
		"BasePathWarning":       func() { s.BasePathWarning(site, "client.example.org") },
		"ByAddress":             func() { s.ByAddress(site.ViewID) },
		"ByDomain":              func() { s.ByDomain("client.example.org") },
		"ByEditID":              func() { s.ByEditID(site.EditID) },
		"ByViewID":              func() { s.ByViewID(site.ViewID) },
		"CheckCopy":             func() { s.CheckCopy(site, "index.html", "copy.html", false) },
		"CheckMove":             func() { s.CheckMove(site, "index.html", "sub/moved.html", true) },
		"CheckUnlocked":         func() { s.CheckUnlocked(site) },
		"CountDomains":          func() { s.CountDomains() },
		"DanglingIndexLinks":    func() { s.DanglingIndexLinks() },
		"Dependents":            func() { s.Dependents(site, "client.example.org") },
		"EffMaxBytes":           func() { s.EffMaxBytes(site) },
		"EffMaxFiles":           func() { s.EffMaxFiles(site) },
		"Follower":              func() { s.Follower() },
		"GitWriteRunning":       func() { s.GitWriteRunning(site) },
		"HoldStill":             func() { s.HoldStill(other, func(Meta) error { return nil }) },
		"HostAddresses":         func() { s.HostAddresses("client.example.org") },
		"HostAddressesStrict":   func() { s.HostAddressesStrict("client.example.org") },
		"HostKnown":             func() { s.HostKnown("client.example.org") },
		"CertificateAllowed":    func() { s.CertificateAllowed("client.example.org", time.Now()) },
		"InOperatorZone":        func() { s.InOperatorZone("client.example.org") },
		"InRunningTest":         func() { s.InRunningTest(other) },
		"ListDir":               func() { s.ListDir(site, "") },
		"ListFiles":             func() { s.ListFiles(site) },
		"ListReports":           func() { s.ListReports() },
		"LockPurgeAt":           func() { s.LockPurgeAt(&SiteLock{At: time.Now()}) },
		"LockPurgeDue":          func() { s.LockPurgeDue(site.Meta, time.Now()) },
		"LockRetention":         func() { s.LockRetention() },
		"LockRetentionEnds":     func() { s.LockRetentionEnds(&SiteLock{At: time.Now()}) },
		"OpenContentRoot": func() {
			if root, err := s.OpenContentRoot(site); err == nil {
				root.Close()
			}
		},
		"OperatorOwns": func() { s.OperatorOwns("acct") },
		"Preview":      func() { s.Preview(site, nil) },
		"CheckVolumeCopy": func() {
			if err := s.CheckVolumeCopy(volume.Site, "db", volume.from); err != nil {
				t.Error(err)
			}
		},
		"PendingDatabases": func() { s.PendingDatabases(site) },
		"Provenance":       func() { s.Provenance(site) },
		"ReadCompose":      func() { s.ReadCompose(site) },
		"ReadContentFile": func() {
			s.ReadContentFile(site, "index.html")
		},
		"ReadUnit":       func() { s.ReadUnit(SiteUnit(site.ViewID), func() error { return nil }) },
		"ResolveAddress": func() { s.ResolveAddress("client.example.org", "/") },
		"Root":           func() { s.Root() },
		"Arriving":       func() { s.Arriving(site.ViewID) },
		"HasFolder":      func() { s.HasFolder(site.ViewID) },
		"Leftovers":      func() { s.Leftovers(time.Now()) },
		"RunningTestOf":  func() { s.RunningTestOf(other.ViewID, site.ViewID) },
		"ScanSite":       func() { s.ScanSite(site) },
		"SiteOwners":     func() { s.SiteOwners() },
		"SiteUsage":      func() { s.SiteUsage(site) },
		"Stats":          func() { s.Stats(site) },
		"Trusted":        func() { s.Trusted(site) },
		"Usage":          func() { s.Usage(site) },
		"ZipContent":     func() { s.ZipContent(site, &bytes.Buffer{}) },
		"ZoneDomains":    func() { s.ZoneDomains("example.org") },
		"ZoneOf":         func() { s.ZoneOf("client.example.org", "acct") },
		"Zones":          func() { s.Zones("acct") },
		// In-memory configuration: no data to touch, so there is nothing to
		// call but the setter itself.
		"MarkChanged":         func() {}, // marks by definition; see TestNoObserverIsFine
		"OnUnitChanged":       func() {}, // sets the observer under test
		"ReserveDomains":      func() { s.ReserveDomains("reserved.example") },
		"SetDomainVerifier":   func() { s.SetDomainVerifier(TrustingVerifier{}, "sitebin.example") },
		"SetFollower":         func() { s.SetFollower(false) },
		"SetLockRetention":    func() { s.SetLockRetention(time.Hour) },
		"SetOperatorCheck":    func() { s.SetOperatorCheck(nil) },
		"SetOperatorZones":    func() { s.SetOperatorZones(nil) },
		"SetPurgeHook":        func() { s.SetPurgeHook(nil) },
		"SetScanHook":         func() { s.SetScanHook(nil) },
		"SetScanner":          func() { s.SetScanner(nil) },
		"SetReclaimer":        func() { s.SetReclaimer(nil) },
		"SetWriteCheck":       func() { s.SetWriteCheck(nil) },
		"SetZoneCheck":        func() { s.SetZoneCheck(nil) },
		"SetZoneNamesPerHour": func() { s.SetZoneNamesPerHour(1) },
	}
	for _, n := range notWriting {
		fn, ok := calls[n]
		if !ok {
			t.Errorf("notWriting lists %s but TestReadsMarkNothing has no call for it", n)
			continue
		}
		fn()
		if got := r.take(); len(got) != 0 {
			t.Errorf("%s marked %v", n, got)
		}
	}
}

// TestMarkFollowsItsOwnRelease: at every mark, the unit's own lock is free
// (an observer may be called from a goroutine that needs it), through the
// writes that take it, including Delete's nested locks.
func TestMarkFollowsItsOwnRelease(t *testing.T) {
	s, r := observed(t)
	var fails []string
	var fmu sync.Mutex
	site, _, _ := s.Create()
	// The mutexes are fetched now: Delete drops them from the store's maps
	// before it releases them, and a lookup at mark time would make a new one.
	siteMu, statsMu := s.lockSiteQuiet(site.ViewID), s.lockStatsQuiet(site.ViewID)
	r.each = func(unit string, fast bool) {
		var mu *sync.Mutex
		switch unit {
		case SiteStatsUnit(site.ViewID):
			mu = statsMu
		case SiteUnit(site.ViewID):
			mu = siteMu
		default:
			return
		}
		if !mu.TryLock() {
			fmu.Lock()
			fails = append(fails, unit)
			fmu.Unlock()
			return
		}
		mu.Unlock()
	}
	if err := s.SaveFile(site, "a.txt", strings.NewReader("a")); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordProvenance(site, provenance.Entry{Action: "x"}); err != nil {
		t.Fatal(err)
	}
	s.RecordView(site)
	if err := s.Delete(site); err != nil {
		t.Fatal(err)
	}
	if len(fails) != 0 {
		t.Errorf("an observer found its own lock held at: %v", fails)
	}
}

// TestMarkFollowsItsOwnReleaseSeesSiteHeldDuringDelete: inside Delete the
// stats mark comes with the stats lock free and the site lock still held (the
// observer contract's stated consequence of nested locks).
func TestMarkFollowsItsOwnReleaseSeesSiteHeldDuringDelete(t *testing.T) {
	s, r := observed(t)
	site, _, _ := s.Create()
	siteMu, statsMu := s.lockSiteQuiet(site.ViewID), s.lockStatsQuiet(site.ViewID)
	var statsFree, siteFree, seen bool
	r.each = func(unit string, fast bool) {
		if unit == SiteStatsUnit(site.ViewID) {
			seen = true
			if statsFree = statsMu.TryLock(); statsFree {
				statsMu.Unlock()
			}
			if siteFree = siteMu.TryLock(); siteFree {
				siteMu.Unlock()
			}
		}
	}
	if err := s.Delete(site); err != nil {
		t.Fatal(err)
	}
	if !seen {
		t.Fatal("Delete did not mark the stats unit")
	}
	if !statsFree {
		t.Error("the stats mark came with the stats lock still held")
	}
	if siteFree {
		t.Error("the site lock was already free at the stats mark: the nesting this test documents changed")
	}
}

func TestNoObserverIsFine(t *testing.T) {
	s := newTestStore(t) // no OnUnitChanged
	site, _, err := s.Create()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveFile(site, "a.txt", strings.NewReader("a")); err != nil {
		t.Fatal(err)
	}
	s.MarkChanged(UnitSalts, true) // a no-op
	s.OnUnitChanged(func(string, bool) {})
	s.OnUnitChanged(nil)
	if err := s.SaveFile(site, "b.txt", strings.NewReader("b")); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(site); err != nil {
		t.Fatal(err)
	}
}

func TestUnitNames(t *testing.T) {
	if SiteUnit("abc") != "site/abc" || SiteStatsUnit("abc") != "site/abc/stats" || SiteGitUnit("abc") != "site/abc/git" {
		t.Fatal("site unit names")
	}
	if IndexUnit("edit-index/x") != "index/edit-index/x" {
		t.Fatal("index unit name")
	}
}
