package store

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/ids"
)

// unmountSites is what an unmounted disk of sites/ leaves after the next
// start: the folder is away, and New made an empty one. back mounts it again.
func unmountSites(t *testing.T, s *Store) (after *Store, back func()) {
	t.Helper()
	sites, away := s.sitesDir(), filepath.Join(s.root, "sites-away")
	if err := os.Rename(sites, away); err != nil {
		t.Fatal(err)
	}
	after, err := New(s.root, "sitebin.example", 1<<20, 100)
	if err != nil {
		t.Fatal(err)
	}
	return after, func() {
		t.Helper()
		if err := os.RemoveAll(sites); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(away, sites); err != nil {
			t.Fatal(err)
		}
	}
}

// While the sites are missing none of them is a deleted one, no site is made
// beside them, and the links that find them stay. Once they are back,
// everything is as before.
func TestMissingSitesAreNotDeletedSites(t *testing.T) {
	first := newTestStore(t)
	var sites []*Site
	for range 3 {
		site, _, err := first.Create()
		if err != nil {
			t.Fatal(err)
		}
		sites = append(sites, site)
	}
	a := sites[0]
	if err := first.AddDomain(a, "client.example.org"); err != nil {
		t.Fatal(err)
	}
	s, back := unmountSites(t, first)

	check := func(when string) {
		t.Helper()
		for name, call := range map[string]func() error{
			"CheckSites":         func() error { return CheckSites(s.Root()) },
			"ByViewID":           func() error { _, err := s.ByViewID(a.ViewID); return err },
			"ByEditID":           func() error { _, err := s.ByEditID(a.EditID); return err },
			"ByDomain":           func() error { _, err := s.ByDomain("client.example.org"); return err },
			"ResolveAddress":     func() error { _, _, err := s.ResolveAddress("client.example.org", "/"); return err },
			"AllSites":           func() error { _, err := s.AllSites(); return err },
			"SiteOwners":         func() error { _, err := s.SiteOwners(); return err },
			"MeasureAccounts":    s.MeasureAccounts,
			"Create":             func() error { _, _, err := s.Create(); return err },
			"PruneDanglingLinks": func() error { _, err := s.PruneDanglingLinks(); return err },
		} {
			if err := call(); !errors.Is(err, ErrSitesLost) || errors.Is(err, ErrNotFound) {
				t.Errorf("%s: %s = %v, want ErrSitesLost", when, name, err)
			}
		}
	}
	check("an empty sites/")
	if ents, err := os.ReadDir(s.sitesDir()); err != nil || len(ents) != 0 {
		t.Errorf("sites/ holds %v (%v), want nothing", ents, err)
	}
	// What was made below the mount point meanwhile is no site.
	for _, p := range []string{"lost+found", a.ViewID + "/files"} {
		if err := os.MkdirAll(filepath.Join(s.sitesDir(), filepath.FromSlash(p)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	check("folders without a site")
	if err := os.RemoveAll(s.sitesDir()); err != nil {
		t.Fatal(err)
	}
	if err := CheckSites(s.Root()); !errors.Is(err, ErrSitesLost) {
		t.Errorf("no sites/ at all: CheckSites = %v", err)
	}

	back()
	if err := CheckSites(s.Root()); err != nil {
		t.Errorf("with the sites back: CheckSites = %v", err)
	}
	if got, err := s.AllSites(); err != nil || len(got) != len(sites) {
		t.Errorf("with the sites back: %d sites, %v", len(got), err)
	}
	if n, err := s.PruneDanglingLinks(); n != 0 || err != nil {
		t.Errorf("with the sites back: PruneDanglingLinks = %d, %v", n, err)
	}
	for _, site := range sites {
		if _, err := s.ByEditID(site.EditID); err != nil {
			t.Errorf("with the sites back: ByEditID = %v", err)
		}
	}
	if _, err := s.ByDomain("client.example.org"); err != nil {
		t.Errorf("with the sites back: ByDomain = %v", err)
	}
	if _, err := s.ByViewID(ids.NewViewID()); !errors.Is(err, ErrNotFound) {
		t.Errorf("with the sites back, a site nobody made: %v, want ErrNotFound", err)
	}
}

// An instance without a site has lost none: a new one, and one whose last site
// was deleted.
func TestAnInstanceWithoutASiteLostNone(t *testing.T) {
	if err := CheckSites(t.TempDir()); err != nil {
		t.Errorf("an empty data folder: %v", err)
	}
	s := newTestStore(t)
	empty := func(when string) {
		t.Helper()
		if err := CheckSites(s.Root()); err != nil {
			t.Errorf("%s: CheckSites = %v", when, err)
		}
		if sites, err := s.AllSites(); err != nil || len(sites) != 0 {
			t.Errorf("%s: AllSites = %v, %v", when, sites, err)
		}
		if owners, err := s.SiteOwners(); err != nil || len(owners) != 0 {
			t.Errorf("%s: SiteOwners = %v, %v", when, owners, err)
		}
		if _, err := s.PruneDanglingLinks(); err != nil {
			t.Errorf("%s: PruneDanglingLinks = %v", when, err)
		}
	}
	empty("a new instance")
	site, _, err := s.Create()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddDomain(site, "client.example.org"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(site); err != nil {
		t.Fatal(err)
	}
	empty("the last site deleted")
	if _, err := s.ByViewID(site.ViewID); !errors.Is(err, ErrNotFound) {
		t.Errorf("the deleted site: %v, want ErrNotFound", err)
	}
	if _, _, err := s.Create(); err != nil {
		t.Errorf("Create after the last site was deleted: %v", err)
	}
}

// The way out the error names: with the edit index emptied, the sites are gone.
func TestAnEmptiedEditIndexEndsTheLoss(t *testing.T) {
	first := newTestStore(t)
	site, _, err := first.Create()
	if err != nil {
		t.Fatal(err)
	}
	if err := first.AddDomain(site, "client.example.org"); err != nil {
		t.Fatal(err)
	}
	s, _ := unmountSites(t, first)
	if err := os.Remove(filepath.Join(s.editIndexDir(), site.EditID)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ByViewID(site.ViewID); !errors.Is(err, ErrNotFound) {
		t.Errorf("ByViewID = %v, want ErrNotFound", err)
	}
	if n, err := s.PruneDanglingLinks(); n != 1 || err != nil {
		t.Errorf("PruneDanglingLinks = %d, %v; want the domain's link", n, err)
	}
	if _, _, err := s.Create(); err != nil {
		t.Errorf("Create = %v", err)
	}
}

// What cannot be read is its own error: neither a loss nor an empty folder.
func TestSitesThatCannotBeReadAreNotLost(t *testing.T) {
	s := newTestStore(t)
	if _, _, err := s.Create(); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{s.sitesDir(), s.editIndexDir()} {
		away := dir + "-away"
		if err := os.Rename(dir, away); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dir, nil, 0o644); err != nil { // lists for nobody, root included
			t.Fatal(err)
		}
		if err := CheckSites(s.Root()); err == nil || errors.Is(err, ErrSitesLost) {
			t.Errorf("%s cannot be listed: CheckSites = %v", filepath.Base(dir), err)
		}
		if err := os.Remove(dir); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(away, dir); err != nil {
			t.Fatal(err)
		}
	}
}

// A follower's copy may hold the index before the sites, so it answers as ever.
func TestAFollowersCopyIsNotJudged(t *testing.T) {
	first := newTestStore(t)
	site, _, err := first.Create()
	if err != nil {
		t.Fatal(err)
	}
	unmountSites(t, first)
	s, err := NewFollower(first.Root(), "sitebin.example", 1<<20, 100)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ByViewID(site.ViewID); !errors.Is(err, ErrNotFound) {
		t.Errorf("ByViewID = %v, want ErrNotFound", err)
	}
	if sites, err := s.AllSites(); err != nil || len(sites) != 0 {
		t.Errorf("AllSites = %v, %v", sites, err)
	}
}

// The only site comes and goes while the rule is asked: that is never a loss.
func TestCheckSitesWhileTheOnlySiteComesAndGoes(t *testing.T) {
	s := newTestStore(t)
	done := make(chan error, 1)
	go func() {
		for range 20 {
			site, _, err := s.Create()
			if err == nil {
				err = s.Delete(site)
			}
			if err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	for {
		// Windows refuses access to a file for the moment it is being deleted.
		busy := func(err error) bool { return runtime.GOOS == "windows" && errors.Is(err, fs.ErrPermission) }
		if err := CheckSites(s.Root()); err != nil && !busy(err) {
			t.Fatalf("CheckSites = %v", err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			return
		default:
		}
	}
}

// One site is told apart from a deleted one by the edit index, too, also when
// others are there: a follower that copies its sites again has some of them.
func TestASiteThatTheIndexNamesIsNotDeleted(t *testing.T) {
	s := newTestStore(t)
	var sites []*Site
	for range 3 {
		site, _, err := s.Create()
		if err != nil {
			t.Fatal(err)
		}
		sites = append(sites, site)
	}
	lost, gone := sites[0], sites[1]
	if err := s.Delete(gone); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(lost.Dir()); err != nil {
		t.Fatal(err)
	}
	// Neither says anything about a site.
	put(t, s.editIndexDir(), map[string]string{ids.NewEditID(): "", "README": "x"})
	if err := CheckDeleted(s.Root(), gone.ViewID); err != nil {
		t.Errorf("a deleted site: %v", err)
	}
	if err := CheckDeleted(s.Root(), lost.ViewID); err == nil || !strings.Contains(err.Error(), lost.EditID) || !strings.Contains(err.Error(), lost.ViewID) {
		t.Errorf("a site whose folder is missing: %v", err)
	}
	unmountSites(t, s)
	if err := CheckDeleted(s.Root(), gone.ViewID); !errors.Is(err, ErrSitesLost) {
		t.Errorf("while all are missing: %v, want ErrSitesLost", err)
	}
}

// A follower's dumps are whole databases that nobody else has: they stay while
// the disk of its sites is not there.
func TestAFollowersDumpsStayWhileItsSitesAreMissing(t *testing.T) {
	first := newTestStore(t)
	site, _, err := first.Create()
	if err != nil {
		t.Fatal(err)
	}
	dump := filepath.Join(first.root, "db-restore", site.ViewID, "db.mysql.sql")
	put(t, first.root, map[string]string{"db-restore/" + site.ViewID + "/db.mysql.sql": "waits"})
	unmountSites(t, first)
	s, err := NewFollower(first.Root(), "sitebin.example", 1<<20, 100)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PruneFollowerDumps(time.Now()); !errors.Is(err, ErrSitesLost) {
		t.Errorf("PruneFollowerDumps = %v, want ErrSitesLost", err)
	}
	if _, err := os.Lstat(dump); err != nil {
		t.Errorf("the dump: %v", err)
	}
}
