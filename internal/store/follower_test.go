package store

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/abuse"
	"github.com/ittrail/sitebin.io/internal/provenance"
	"github.com/ittrail/sitebin.io/internal/storetest"
)

// followerWrites has one row per exported *Store method that creates,
// changes, renames or removes anything under the data root and has an error
// result. Every row must answer ErrFollower and leave the tree as it was.
var followerWrites = map[string]func(s *Store, site *Site) error{
	"SyncAddresses":       func(s *Store, site *Site) error { return s.SyncAddresses(site, []string{"web:80"}) },
	"ClearAddresses":      func(s *Store, site *Site) error { return s.ClearAddresses(site) },
	"SetDomainTarget":     func(s *Store, site *Site) error { return s.SetDomainTarget(site, "client.example.org", "web:80") },
	"DefaultDomainTarget": func(s *Store, site *Site) error { return s.DefaultDomainTarget(site, "client.example.org") },
	"SetAddressRule":      func(s *Store, site *Site) error { return s.SetAddressRule(site, "web:80", "off", "", 0) },
	"SetAnalytics":        func(s *Store, site *Site) error { return s.SetAnalytics(site, &Analytics{}) },
	"SetQuotaAnalytics":   func(s *Store, site *Site) error { return s.SetQuotaAnalytics(site, nil) },
	"StartTest":           func(s *Store, site *Site) error { return s.StartTest(site, site, aTest(site.ViewID), nil) },
	"EndTest":             func(s *Store, site *Site) error { return s.EndTest(site, "k3x9ab", "a", nil) },
	"SetQuotaABTests":     func(s *Store, site *Site) error { return s.SetQuotaABTests(site, nil) },
	"WithStatsLock": func(s *Store, site *Site) error {
		_, err := s.WithStatsLock(site.ViewID, func(string) error { return errors.New("fn ran") })
		return err
	},
	"WithStatsLockIfChanged": func(s *Store, site *Site) error {
		_, err := s.WithStatsLockIfChanged(site.ViewID, func(string) (bool, error) { return false, errors.New("fn ran") })
		return err
	},
	"PrepareVolume":     func(s *Store, site *Site) error { _, err := s.PrepareVolume(site, "data"); return err },
	"PrepareMountPoint": func(s *Store, site *Site) error { return s.PrepareMountPoint(site, "data", "in") },
	"PurgeSpecials":     func(s *Store, site *Site) error { _, err := s.PurgeSpecials(site); return err },
	"SweepSpecials":     func(s *Store, site *Site) error { _, err := s.SweepSpecials(site); return err },
	"ReopenContent":     func(s *Store, site *Site) error { _, err := s.ReopenContent(site); return err },
	"AddDomain":         func(s *Store, site *Site) error { return s.AddDomain(site, "new.example.org") },
	"RemoveDomain":      func(s *Store, site *Site) error { return s.RemoveDomain(site, "client.example.org") },
	"NewDatabaseFolder": func(s *Store, site *Site) error {
		_, err := s.NewDatabaseFolder(site, "db", DatabaseFolder{Folder: "data"})
		return err
	},
	"SwapDatabaseFolder": func(s *Store, site *Site) error {
		return s.SwapDatabaseFolder(site, "db", DatabaseFolder{Folder: "data"})
	},
	"GiveUpDatabase":      func(s *Store, site *Site) error { return s.GiveUpDatabase(site, "db", "x") },
	"ForgetDatabaseNotes": func(s *Store, site *Site) error { return s.ForgetDatabaseNotes(site) },
	"PruneDatabaseDumps":  func(s *Store, site *Site) error { return s.PruneDatabaseDumps(time.Now()) },
	"AddDomainAs": func(s *Store, site *Site) error {
		return s.AddDomainAs(context.Background(), site, "new.example.org", false)
	},
	"ReconcileDomains": func(s *Store, site *Site) error {
		return s.ReconcileDomains(context.Background(), site, time.Now())
	},
	"RenewExpiry": func(s *Store, site *Site) error { return s.RenewExpiry(site) },
	"ApplyQuota":  func(s *Store, site *Site) error { return s.ApplyQuota(site, Quota{Bytes: 1}, time.Hour) },
	"SaveFile":    func(s *Store, site *Site) error { return s.SaveFile(site, "new.txt", strings.NewReader("x")) },
	"DeleteFile":  func(s *Store, site *Site) error { return s.DeleteFile(site, "index.html") },
	"ClearFiles":  func(s *Store, site *Site) error { return s.ClearFiles(site) },
	"AddForm":     func(s *Store, site *Site) error { _, err := s.AddForm(site, Form{Name: "n"}, 5); return err },
	"AddFormKnown": func(s *Store, site *Site) error {
		_, err := s.AddFormKnown(site, Form{Name: "n"}, 5, &FormShortcut{Owner: site.Meta.OwnerAccountID, Via: FormViaSignIn})
		return err
	},
	"UpdateForm": func(s *Store, site *Site) error {
		_, _, err := s.UpdateForm(site, "k", FormPatch{})
		return err
	},
	"VerifyFormWebhook": func(s *Store, site *Site) error {
		_, err := s.VerifyFormWebhook(site, "k", "https://hooks.example.com/", "x")
		return err
	},
	"RequestFormWebhookCode":  func(s *Store, site *Site) error { _, err := s.RequestFormWebhookCode(site, "k", "x"); return err },
	"RotateFormWebhookSecret": func(s *Store, site *Site) error { _, err := s.RotateFormWebhookSecret(site, "k", "x"); return err },
	"StopFormWebhook": func(s *Store, site *Site) error {
		_, _, err := s.StopFormWebhook(site, "k", "https://hooks.example.com/")
		return err
	},
	"DeleteForm":          func(s *Store, site *Site) error { return s.DeleteForm(site, "k") },
	"ConfirmForm":         func(s *Store, site *Site) error { _, err := s.ConfirmForm(site, "k", "r@example.org", 0); return err },
	"StopForm":            func(s *Store, site *Site) error { _, _, err := s.StopForm(site, "k", "r@example.org"); return err },
	"RequestConfirmation": func(s *Store, site *Site) error { _, err := s.RequestConfirmation(site, "k"); return err },
	"RequestConfirmationKnown": func(s *Store, site *Site) error {
		_, err := s.RequestConfirmationKnown(site, "k", &FormShortcut{Owner: site.Meta.OwnerAccountID, Via: FormViaAccount})
		return err
	},
	"SetQuotaGit":          func(s *Store, site *Site) error { return s.SetQuotaGit(site, nil) },
	"SetQuotaAccountBytes": func(s *Store, site *Site) error { return s.SetQuotaAccountBytes(site, 1) },
	"BeginGitWrite": func(s *Store, site *Site) error {
		_, err := s.BeginGitWrite(site, func() {})
		return err
	},
	"DeleteGitRepo": func(s *Store, site *Site) error { return s.DeleteGitRepo(site) },
	"CheckExfil": func(s *Store, site *Site) error {
		_, err := s.CheckExfil(site, abuse.Destination{ID: "x", URL: "https://evil.example/"}, "https://evil.example/")
		return err
	},
	"ScanBeforeServing": func(s *Store, site *Site) error { return s.ScanBeforeServing(site) },
	"ApplyScan":         func(s *Store, site *Site) error { _, err := s.ApplyScan(site, nil); return err },
	"RecheckWarning":    func(s *Store, site *Site) error { _, err := s.RecheckWarning(site); return err },
	"ClearFindings":     func(s *Store, site *Site) error { _, err := s.ClearFindings(site, ""); return err },
	"SetLock":           func(s *Store, site *Site) error { _, err := s.SetLock(site, nil); return err },
	"ReleaseLock":       func(s *Store, site *Site) error { _, err := s.ReleaseLock(site, "operator"); return err },
	"SetHold":           func(s *Store, site *Site) error { _, err := s.SetHold(site, nil); return err },
	"TransferOwner": func(s *Store, site *Site) error {
		_, err := s.TransferOwner(site, "a", "b", nil, nil)
		return err
	},
	"SetEditPasswordIfOwner": func(s *Store, site *Site) error { _, err := s.SetEditPasswordIfOwner(site, "a"); return err },
	"AdoptOwner":             func(s *Store, site *Site) error { return s.AdoptOwner(site, "b", nil) },
	"UpdateAdmins": func(s *Store, site *Site) error {
		return s.UpdateAdmins(site, "a", func(a []SiteAdmin) ([]SiteAdmin, error) { return a, nil })
	},
	"RecordProvenance": func(s *Store, site *Site) error { return s.RecordProvenance(site, provenance.Entry{}) },
	"PurgeProvenance":  func(s *Store, site *Site) error { _, err := s.PurgeProvenance(site, time.Now()); return err },
	"SetDomainRedirect": func(s *Store, site *Site) error {
		return s.SetDomainRedirect(site, "client.example.org", "x.example.org", 301)
	},
	"SetViewAddress": func(s *Store, site *Site) error { return s.SetViewAddress(site, "off", "", 0) },
	"BeginReplace":   func(s *Store, site *Site) error { _, err := s.BeginReplace(site); return err },
	"BeginMerge":     func(s *Store, site *Site) error { _, err := s.BeginMerge(site); return err },
	"AddReport": func(s *Store, site *Site) error {
		return s.AddReport(Report{Time: time.Now(), Target: "t", Reason: "r"})
	},
	"PurgeReports": func(s *Store, site *Site) error { _, err := s.PurgeReports(time.Now()); return err },
	"PurgeLocked":  func(s *Store, site *Site) error { _, err := s.PurgeLocked(site, time.Now()); return err },
	"OpenStaged": func(s *Store, site *Site) error {
		_, err := s.OpenStaged(site, "staged.txt", os.O_CREATE|os.O_WRONLY, 0o644, false)
		return err
	},
	"RenameChecked":   func(s *Store, site *Site) error { return s.RenameChecked(site, "index.html", "moved.html", false) },
	"WriteSPAMarker":  func(s *Store, site *Site) error { return s.WriteSPAMarker(site) },
	"RemoveSPAMarker": func(s *Store, site *Site) error { return s.RemoveSPAMarker(site) },
	"SetTrusted":      func(s *Store, site *Site) error { return s.SetTrusted(site, true) },
	"SetAsideLinks":   func(s *Store, site *Site) error { _, err := s.SetAsideLinks(site); return err },
	"WithLock": func(s *Store, site *Site) error {
		return s.WithLock(site.ViewID, func() error { return errors.New("fn ran") })
	},
	"MakeFolder": func(s *Store, site *Site) error {
		return s.MakeFolder(site, func() error { return os.Mkdir(filepath.Join(site.ContentDir(), "new"), 0o755) })
	},
	"ChangeContent": func(s *Store, site *Site) error {
		return s.ChangeContent(site, false, func() error { return os.Remove(filepath.Join(site.ContentDir(), "index.html")) })
	},
	"Create":          func(s *Store, site *Site) error { _, _, err := s.Create(); return err },
	"SetEditPassword": func(s *Store, site *Site) error { _, err := s.SetEditPassword(site); return err },
	"Update": func(s *Store, site *Site) error {
		return s.Update(site, func(m *Meta) error { m.Name = "x"; return nil })
	},
	"UpdateMoving": func(s *Store, site *Site) error {
		return s.UpdateMoving(site, func(m *Meta) error { m.Name = "x"; return nil }, func(Meta) error { return nil })
	},
	"FinishMoves": func(s *Store, site *Site) error { return s.FinishMoves(func(*Site) error { return nil }) },
	"UpdateObserved": func(s *Store, site *Site) error {
		return s.UpdateObserved(site, func(m *Meta) error { m.Name = "x"; return nil })
	},
	"Delete":        func(s *Store, site *Site) error { return s.Delete(site) },
	"ForceDelete":   func(s *Store, site *Site) error { return s.ForceDelete(site) },
	"ClearLeftover": func(s *Store, site *Site) error { return s.ClearLeftover(site.ViewID, time.Now(), true) },
	"DeleteIfOwner": func(s *Store, site *Site) error { return s.DeleteIfOwner(site, "a") },
	"ExtractZip": func(s *Store, site *Site) error {
		data := tinyZip()
		return s.ExtractZip(site, bytes.NewReader(data), int64(len(data)))
	},
	"ClaimZone": func(s *Store, site *Site) error {
		_, err := s.ClaimZone(context.Background(), "acct", "example.org")
		return err
	},
	"ReleaseZone":        func(s *Store, site *Site) error { return s.ReleaseZone("acct", "example.org") },
	"ReleaseZones":       func(s *Store, site *Site) error { return s.ReleaseZones("acct") },
	"PruneDanglingLinks": func(s *Store, site *Site) error { _, err := s.PruneDanglingLinks(); return err },
}

// followerSilent are the writing methods with no error result: on a
// follower they do nothing.
var followerSilent = map[string]func(s *Store, site *Site){
	"RecordView":         func(s *Store, site *Site) { s.RecordView(site) },
	"RecordViews":        func(s *Store, site *Site) { s.RecordViews(site, 3) },
	"RecordCSPViolation": func(s *Store, site *Site) { s.RecordCSPViolation(site, 1, []string{"x"}, 1) },
	"SweepTmp":           func(s *Store, site *Site) { s.SweepTmp(time.Now().AddDate(1, 0, 0)) },
	"ReconcileZones":     func(s *Store, site *Site) { s.ReconcileZones(context.Background(), time.Now().AddDate(1, 0, 0)) },
	// It removes this node's own dumps, which are not here.
	"PruneLocalDumps": func(s *Store, site *Site) { s.PruneLocalDumps(time.Now()) },
}

// notWriting are the exported *Store methods that write nothing under the
// data root: reads, and setters of in-memory configuration. A new exported
// method is in one of these three lists or TestFollowerTableCoversEveryMethod
// fails. The applier and the cluster tests reuse the list.
var notWriting = []string{
	"AbuseRules", "AccountBoundAddresses", "AccountUsage", "AllSites", "Arriving", "BasePathWarning", "ByAddress", "ByDomain",
	"ByEditID", "ByteCap", "ByViewID", "CertificateAllowed", "CheckCopy", "CheckMove", "CheckUnlocked", "CountDomains", "DanglingIndexLinks", "Dependents",
	"HasFolder", "Leftovers",
	"EffMaxBytes", "EffMaxFiles", "Follower", "GitWriteRunning", "HostAddresses",
	"HoldStill", "HostAddressesStrict", "HostKnown", "InOperatorZone", "InRunningTest", "ListDir", "ListFiles", "ListReports",
	"LockPurgeAt", "LockPurgeDue", "LockRetention", "LockRetentionEnds", "MarkChanged", "MeasureAccounts",
	"OnUnitChanged", "OpenContentRoot", "OperatorOwns", "PendingDatabases", "Preview", "Provenance", "ReadCompose", "ReadContentFile", "ReadUnit", "ReserveDomains",
	"ResolveAddress", "Root", "RunningTestOf", "ScanSite", "SetDomainVerifier", "SetFollower", "SetLockRetention",
	"SetOperatorCheck", "SetOperatorZones", "SetPurgeHook", "SetScanHook", "SetScanner",
	"SetReclaimer", "SetWriteCheck", "SetZoneCheck", "SetZoneNamesPerHour", "SiteOwners", "SiteUsage", "Stats", "Trusted", "Usage",
	"ZipContent", "ZoneDomains", "ZoneOf", "Zones",
}

// noProof proves nothing, so a zone claim made under it stays pending.
type noProof struct{}

func (noProof) Verify(context.Context, string, string, string) (bool, error) { return false, nil }

func tinyZip() []byte {
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	f, _ := w.Create("z.txt")
	f.Write([]byte("z"))
	w.Close()
	return buf.Bytes()
}

// followerFixture prepares a root with a normal store: a site with files, a
// domain, a form and a lock, then returns a follower store over the same
// root and the site as the follower sees it.
func followerFixture(t *testing.T) (root string, writer *Store, follower *Store, site *Site) {
	t.Helper()
	root = t.TempDir()
	var err error
	writer, err = New(root, "sitebin.example", 1<<20, 100)
	if err != nil {
		t.Fatal(err)
	}
	writer.SetDomainVerifier(TrustingVerifier{}, "sitebin.example")
	wsite, _, err := writer.Create()
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.SaveFile(wsite, "index.html", strings.NewReader("<h1>hi</h1>")); err != nil {
		t.Fatal(err)
	}
	if err := writer.SaveFile(wsite, "sub/a.txt", strings.NewReader("a")); err != nil {
		t.Fatal(err)
	}
	if err := writer.AddDomain(wsite, "client.example.org"); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.AddForm(wsite, Form{Name: "contact", Recipient: "r@example.org"}, 5); err != nil {
		t.Fatal(err)
	}
	// An SPA marker for RemoveSPAMarker, and a pending zone that ReconcileZones
	// would drop once it is past its TTL.
	if err := writer.WriteSPAMarker(wsite); err != nil {
		t.Fatal(err)
	}
	writer.SetZoneCheck(func(string) (int, error) { return 5, nil })
	writer.SetDomainVerifier(noProof{}, "sitebin.example") // the claim stays pending
	if _, err := writer.ClaimZone(context.Background(), "acct", "zone.example.net"); !errors.Is(err, ErrZonePending) {
		t.Fatal(err)
	}
	writer.SetDomainVerifier(TrustingVerifier{}, "sitebin.example")
	if _, err := writer.SetLock(wsite, &SiteLock{At: time.Now().UTC(), By: "operator", Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	follower, err = NewFollower(root, "sitebin.example", 1<<20, 100)
	if err != nil {
		t.Fatal(err)
	}
	follower.SetDomainVerifier(TrustingVerifier{}, "sitebin.example")
	site, err = follower.ByViewID(wsite.ViewID)
	if err != nil {
		t.Fatal(err)
	}
	return root, writer, follower, site
}

func TestFollowerRefusesEveryWrite(t *testing.T) {
	root, _, follower, site := followerFixture(t)
	before := storetest.Take(t, root, storetest.Options{})
	for _, p := range []string{"sites/" + site.ViewID + "/files/" + SPAMarker, "zones/pending/zone.example.net~acct.json"} {
		if _, ok := before[p]; !ok {
			t.Fatalf("fixture lacks %s", p)
		}
	}
	if !follower.Follower() {
		t.Fatal("NewFollower is not in follower mode")
	}
	names := make([]string, 0, len(followerWrites))
	for n := range followerWrites {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if err := followerWrites[n](follower, site); !errors.Is(err, ErrFollower) {
			t.Errorf("%s on a follower: want ErrFollower, got %v", n, err)
		}
	}
	for n, fn := range followerSilent {
		fn(follower, site)
		_ = n
	}
	if diff := storetest.Diff(before, storetest.Take(t, root, storetest.Options{})); len(diff) != 0 {
		t.Fatalf("a follower changed the tree:\n%s", strings.Join(diff, "\n"))
	}
}

func TestFollowerTableCoversEveryMethod(t *testing.T) {
	classified := map[string]bool{}
	for n := range followerWrites {
		classified[n] = true
	}
	for n := range followerSilent {
		classified[n] = true
	}
	for _, n := range notWriting {
		classified[n] = true
	}
	typ := reflect.TypeOf(&Store{})
	seen := map[string]bool{}
	for i := 0; i < typ.NumMethod(); i++ {
		name := typ.Method(i).Name
		seen[name] = true
		if !classified[name] {
			t.Errorf("classify %s: does it write?", name)
		}
	}
	for n := range classified {
		if !seen[n] {
			t.Errorf("%s is classified but is not an exported *Store method", n)
		}
	}
}

func TestNewFollowerCreatesNothing(t *testing.T) {
	dir := t.TempDir()
	s, err := NewFollower(dir, "sitebin.example", 1<<20, 100)
	if err != nil {
		t.Fatal(err)
	}
	if !s.Follower() {
		t.Fatal("not a follower")
	}
	if es, _ := os.ReadDir(dir); len(es) != 0 {
		t.Fatalf("NewFollower created %d entries", len(es))
	}
}

func TestFollowerReadsWork(t *testing.T) {
	root, writer, follower, wsite := followerFixture(t)
	fsite, err := follower.ByViewID(wsite.ViewID)
	if err != nil || fsite.EditID != wsite.EditID {
		t.Fatalf("ByViewID: %v", err)
	}
	if s, err := follower.ByDomain("client.example.org"); err != nil || s.ViewID != wsite.ViewID {
		t.Fatalf("ByDomain: %v", err)
	}
	if s, _, err := follower.ResolveAddress("client.example.org", "/"); err != nil || s.ViewID != wsite.ViewID {
		t.Fatalf("ResolveAddress: %v", err)
	}
	wl, err1 := writer.ListFiles(wsite)
	fl, err2 := follower.ListFiles(fsite)
	if err1 != nil || err2 != nil || !reflect.DeepEqual(wl, fl) || len(fl) != 2 {
		t.Fatalf("ListFiles: %v %v %v %v", err1, err2, wl, fl)
	}
	wd, _, err1 := writer.ListDir(wsite, "")
	fd, _, err2 := follower.ListDir(fsite, "")
	if err1 != nil || err2 != nil || !reflect.DeepEqual(wd, fd) {
		t.Fatalf("ListDir: %v %v", err1, err2)
	}
	b, err := follower.ReadContentFile(fsite, "index.html")
	if err != nil || string(b) != "<h1>hi</h1>" {
		t.Fatalf("ReadContentFile: %q %v", b, err)
	}
	if got, want := follower.Stats(fsite), writer.Stats(wsite); !reflect.DeepEqual(got, want) {
		t.Fatalf("Stats: %+v != %+v", got, want)
	}
	follower.RecordView(fsite)
	if _, err := os.Stat(filepath.Join(root, "sites", fsite.ViewID, "stats.json")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("RecordView on a follower wrote stats.json: %v", err)
	}
}

func TestOpenContentRootOnFollower(t *testing.T) {
	root := t.TempDir()
	writer, err := New(root, "sitebin.example", 1<<20, 100)
	if err != nil {
		t.Fatal(err)
	}
	wsite, _, err := writer.Create()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(wsite.FilesDir()); err != nil {
		t.Fatal(err)
	}
	follower, err := NewFollower(root, "sitebin.example", 1<<20, 100)
	if err != nil {
		t.Fatal(err)
	}
	site, err := follower.ByViewID(wsite.ViewID)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := follower.OpenContentRoot(site); !errors.Is(err, fs.ErrNotExist) {
		if r != nil {
			r.Close()
		}
		t.Fatalf("OpenContentRoot: want fs.ErrNotExist, got %v", err)
	}
	if _, _, err := follower.ListDir(site, ""); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("ListDir: want fs.ErrNotExist, got %v", err)
	}
	if _, err := os.Stat(site.FilesDir()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a files folder was created: %v", err)
	}
	// A writer still makes the folder.
	r, err := writer.OpenContentRoot(wsite)
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	if _, err := os.Stat(wsite.FilesDir()); err != nil {
		t.Fatalf("the writer did not create the folder: %v", err)
	}
}

func TestSetFollowerOffWritesAgain(t *testing.T) {
	_, _, follower, site := followerFixture(t)
	if err := follower.SaveFile(site, "again.txt", strings.NewReader("x")); !errors.Is(err, ErrFollower) {
		t.Fatalf("want ErrFollower, got %v", err)
	}
	follower.SetFollower(false)
	if follower.Follower() {
		t.Fatal("still a follower")
	}
	fresh, _, err := follower.Create()
	if err != nil {
		t.Fatalf("Create after promotion: %v", err)
	}
	if err := follower.SaveFile(fresh, "again.txt", strings.NewReader("x")); err != nil {
		t.Fatalf("SaveFile after promotion: %v", err)
	}
}
