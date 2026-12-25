package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/dbdump"
	"github.com/ittrail/sitebin.io/internal/fsx/fsxtest"
)

// theirFolder makes a folder of root's, with a file in it, at rel in the
// site's content: Sitebin cannot remove it. giveBack hands it to Sitebin.
func theirFolder(t *testing.T, asRoot func(func()), site *Site, rel string) (giveBack func()) {
	t.Helper()
	dir := filepath.Join(site.ContentDir(), filepath.FromSlash(rel))
	uid := os.Geteuid()
	asRoot(func() {
		if err := errors.Join(os.Mkdir(dir, 0o755), os.WriteFile(filepath.Join(dir, "f"), nil, 0o644)); err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(func() { asRoot(func() { os.RemoveAll(dir) }) })
	return func() {
		asRoot(func() {
			if err := os.Chown(dir, uid, uid); err != nil {
				t.Error(err)
			}
		})
	}
}

// A mount point the Engine made as root is said to be there, and not
// Sitebin's: what is mounted there works, but nothing can remove it.
func TestPrepareMountPointInRootsFolder(t *testing.T) {
	asRoot := fsxtest.AsUser(t)
	s := newTestStore(t)
	site, _, _ := s.Create()
	write(t, site, "app/index.js", "x")
	giveBack := theirFolder(t, asRoot, site, "app/var")
	for _, p := range []string{"var", "var/data", "var/data/x"} {
		if err := s.PrepareMountPoint(site, "app", p); !errors.Is(err, ErrReadOnly) || !strings.HasSuffix(err.Error(), ": app/var") {
			t.Errorf("PrepareMountPoint(%q) = %v, want ErrReadOnly and the folder", p, err)
		}
	}
	if err := s.PrepareMountPoint(site, "app", "cache"); err != nil {
		t.Errorf("beside it = %v", err)
	}
	giveBack()
	if err := s.PrepareMountPoint(site, "app", "var/data"); err != nil {
		t.Errorf("once it is Sitebin's = %v", err)
	}
}

// A delete that cannot remove everything never leaves a folder the store does
// not know: the site stays, says so, serves nothing, and goes with the next
// delete that can.
func TestADeleteThatLeavesSomethingKeepsTheSiteKnown(t *testing.T) {
	asRoot := fsxtest.AsUser(t)
	s := newTestStore(t)
	site, _, err := s.Create()
	if err != nil {
		t.Fatal(err)
	}
	write(t, site, "app/index.js", "x")
	write(t, site, "index.html", "x")
	if err := s.AddDomain(site, "www.example.com"); err != nil {
		t.Fatal(err)
	}
	if err := s.Update(site, func(m *Meta) error { m.OwnerAccountID = "acc"; return nil }); err != nil {
		t.Fatal(err)
	}
	giveBack := theirFolder(t, asRoot, site, "app/var")

	for try, del := range []func() error{
		func() error { return s.Delete(site) },
		func() error { return s.Delete(site) },
		func() error { return s.DeleteIfOwner(site, "acc") },
		func() error { return s.ForceDelete(site) },
	} {
		err := del()
		if !errors.Is(err, ErrRemains) || !strings.HasPrefix(err.Error(), "This site was deleted") || !strings.Contains(err.Error(), ": app/var. ") {
			t.Fatalf("delete %d = %v, want what is left and where", try, err)
		}
		got, err := s.ByViewID(site.ViewID)
		if err != nil {
			t.Fatalf("after delete %d the store no longer knows the site: %v", try, err)
		}
		if !got.Meta.Deleting() || !got.Meta.IsLocked() || len(got.Meta.CustomDomains) != 0 {
			t.Fatalf("after delete %d the site is %+v", try, got.Meta)
		}
		if _, err := s.ByEditID(site.EditID); err != nil {
			t.Errorf("after delete %d its owner cannot look it up: %v", try, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(site.ContentDir(), "index.html")); !os.IsNotExist(err) {
		t.Errorf("index.html is still there: %v", err)
	}
	if _, err := s.ByDomain("www.example.com"); !errors.Is(err, ErrNotFound) {
		t.Errorf("the domain is still served: %v", err)
	}
	// The domain is free: a later delete does not take it from its new site.
	other, _, _ := s.Create()
	if err := s.AddDomain(other, "www.example.com"); err != nil {
		t.Errorf("the domain is not free: %v", err)
	}
	// Nothing brings a site back whose files are gone.
	if _, err := s.SetLock(site, nil); !errors.Is(err, ErrRemains) {
		t.Errorf("unlock = %v", err)
	}
	if _, err := s.SetLock(site, &SiteLock{By: LockByAdmin}); !errors.Is(err, ErrRemains) {
		t.Errorf("lock = %v", err)
	}
	if _, err := s.SetHold(site, &LockHold{}); !errors.Is(err, ErrNotLocked) {
		t.Errorf("hold = %v", err)
	}
	if s.SetLockRetention(time.Nanosecond); s.LockPurgeDue(site.Meta, time.Now().Add(time.Hour)) {
		t.Error("the lock retention applies to a deleted site")
	}

	giveBack()
	if err := s.Delete(site); err != nil {
		t.Fatalf("delete with nothing in the way = %v", err)
	}
	if _, err := os.Lstat(site.Dir()); !os.IsNotExist(err) {
		t.Errorf("the folder is still there: %v", err)
	}
	if _, err := s.ByEditID(site.EditID); !errors.Is(err, ErrNotFound) {
		t.Errorf("the edit link still leads to it: %v", err)
	}
	if got, err := s.ByDomain("www.example.com"); err != nil || got.ViewID != other.ViewID {
		t.Errorf("the other site lost its domain: %v", err)
	}
}

// The server's log says which site keeps files, and of what kind the trouble
// is. It names none of them: the log outlives them.
func TestTheLogOfADeleteNamesNoFile(t *testing.T) {
	asRoot := fsxtest.AsUser(t)
	s := newTestStore(t)
	site, _, _ := s.Create()
	theirFolder(t, asRoot, site, "Example case")
	log := captureLog(t)
	if err := s.Delete(site); !errors.Is(err, ErrRemains) || !strings.Contains(err.Error(), "Example case") {
		t.Fatalf("Delete = %v, want what the owner needs to know", err)
	}
	if said := log.String(); !strings.Contains(said, site.ViewID) || !strings.Contains(said, "permission denied") || strings.Contains(said, "Example case") {
		t.Errorf("logged:\n%s", said)
	}
}

// The same for a site whose meta.json is damaged, and for one whose folder an
// earlier version left without any.
func TestADeleteWithoutAReadableMeta(t *testing.T) {
	asRoot := fsxtest.AsUser(t)
	for name, spoil := range map[string]func(p string) error{
		"damaged": func(p string) error { return os.WriteFile(p, []byte("{"), 0o644) },
		"missing": os.Remove,
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestStore(t)
			site, _, _ := s.Create()
			write(t, site, "app/index.js", "x")
			theirFolder(t, asRoot, site, "app/var")
			if err := spoil(filepath.Join(site.Dir(), "meta.json")); err != nil {
				t.Fatal(err)
			}
			if err := s.Delete(site); !errors.Is(err, ErrRemains) {
				t.Fatalf("Delete = %v", err)
			}
			if got, err := s.ByViewID(site.ViewID); err != nil || !got.Meta.Deleting() || got.EditID != site.EditID {
				t.Errorf("the site is %+v, %v", got, err)
			}
		})
	}
}

// leftover leaves of a site what the delete of an earlier version left when a
// folder of root's was in its content: the folders on the way to that one, no
// meta.json and no index link. It was then, three days ago.
func leftover(t *testing.T, s *Store, asRoot func(func()), before func(site *Site)) (site *Site, giveBack func()) {
	t.Helper()
	site, _, err := s.Create()
	if err != nil {
		t.Fatal(err)
	}
	write(t, site, "app/index.js", "x")
	giveBack = theirFolder(t, asRoot, site, "app/var")
	os.Remove(filepath.Join(s.editIndexDir(), site.EditID))
	if before != nil {
		before(site)
	}
	os.RemoveAll(site.Dir())
	old := time.Now().Add(-72 * time.Hour)
	if err := os.Chtimes(site.Dir(), old, old); err != nil {
		t.Fatal(err)
	}
	return site, giveBack
}

// What an earlier version left of a deleted site is found, becomes a deleted
// site like any other, and goes as soon as nothing is in the way.
func TestLeftoversOfAnEarlierVersion(t *testing.T) {
	asRoot := fsxtest.AsUser(t)
	s := newTestStore(t)
	site, giveBack := leftover(t, s, asRoot, nil)
	live, _, _ := s.Create()
	write(t, live, "index.html", "x")

	found, err := s.Leftovers(time.Now())
	if err != nil || len(found) != 1 || found[0].ViewID != site.ViewID || !found[0].Sure || found[0].Left != "app/var" {
		t.Fatalf("Leftovers = %+v, %v", found, err)
	}
	if err := s.ClearLeftover(site.ViewID, time.Now(), false); !errors.Is(err, ErrRemains) || !strings.Contains(err.Error(), "app/var") {
		t.Fatalf("ClearLeftover = %v", err)
	}
	got, err := s.ByViewID(site.ViewID)
	if err != nil || !got.Meta.Deleting() || got.EditID == "" {
		t.Fatalf("the store does not know it: %+v, %v", got, err)
	}
	if found, _ := s.Leftovers(time.Now()); len(found) != 0 {
		t.Errorf("still a leftover: %+v", found)
	}
	giveBack()
	if err := s.Delete(got); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(site.Dir()); !os.IsNotExist(err) {
		t.Errorf("the folder is still there: %v", err)
	}
	if _, err := s.ByViewID(live.ViewID); err != nil {
		t.Errorf("the live site: %v", err)
	}
}

// What may be something else is named and kept: only the operator's word
// removes it.
func TestAFolderThatMayBeNoLeftoverStays(t *testing.T) {
	asRoot := fsxtest.AsUser(t)
	now := time.Now()
	for name, c := range map[string]struct {
		spoil func(t *testing.T, s *Store, site *Site)
		why   string // for the operator who asks; kind, for the log, has no name in it
		kind  string
	}{
		"a file Sitebin could have removed": {func(t *testing.T, _ *Store, site *Site) {
			if err := os.WriteFile(filepath.Join(site.Dir(), "files", "index.html"), nil, 0o644); err != nil {
				t.Error(err)
			}
		}, "files/index.html", "it holds files that a delete would have removed"},
		"an edit link that leads to it": {func(t *testing.T, s *Store, site *Site) {
			if err := makeLink(filepath.Join(s.editIndexDir(), site.EditID), "../sites/"+site.ViewID, site.Dir()); err != nil {
				t.Error(err)
			}
		}, "edit-index", "a link still leads to it"},
		"changed a moment ago": {func(t *testing.T, _ *Store, site *Site) {
			if err := os.Chtimes(site.Dir(), now, now); err != nil {
				t.Error(err)
			}
		}, "changed", "it was changed less than a day ago"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestStore(t)
			s.Create() // without a site, a link would say that the sites are lost
			site, giveBack := leftover(t, s, asRoot, nil)
			c.spoil(t, s, site)
			found, err := s.Leftovers(now)
			if err != nil || len(found) != 1 || found[0].Sure || !strings.Contains(found[0].Why, c.why) {
				t.Fatalf("Leftovers = %+v, %v; want one that is not sure, for %q", found, err, c.why)
			}
			if found[0].Kind != c.kind || found[0].Fresh != (name == "changed a moment ago") {
				t.Errorf("Kind = %q, Fresh = %v", found[0].Kind, found[0].Fresh)
			}
			giveBack()
			if err := s.ClearLeftover(site.ViewID, now, false); !errors.Is(err, ErrRemains) || !strings.Contains(err.Error(), "settings") || strings.Contains(err.Error(), "by itself") {
				t.Errorf("ClearLeftover = %v", err)
			}
			if _, err := os.Lstat(filepath.Join(site.ContentDir(), "app", "var", "f")); err != nil {
				t.Errorf("its files were removed: %v", err)
			}
			if _, err := s.ByViewID(site.ViewID); !errors.Is(err, ErrNotFound) {
				t.Errorf("it became a site: %v", err)
			}
			if err := s.ClearLeftover(site.ViewID, now, true); err != nil {
				t.Errorf("ClearLeftover on the operator's word = %v", err)
			}
			if _, err := os.Lstat(site.Dir()); !os.IsNotExist(err) {
				t.Errorf("the folder is still there: %v", err)
			}
		})
	}
}

// The dumps of a site's databases are the site's. While they cannot go, the
// site is not gone either.
func TestADeleteWhoseDumpsCannotGoKeepsTheSiteKnown(t *testing.T) {
	asRoot := fsxtest.AsUser(t)
	s := newTestStore(t)
	for _, in := range []string{dbdump.Dir, dbdump.PendingDir} {
		site, _, err := s.Create()
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(s.root, in, site.ViewID)
		asRoot(func() {
			if err := errors.Join(os.MkdirAll(dir, 0o755), os.WriteFile(filepath.Join(dir, "db.sql"), []byte("dump"), 0o600)); err != nil {
				t.Error(err)
			}
		})
		if err := s.Delete(site); !errors.Is(err, ErrRemains) {
			t.Errorf("%s: Delete = %v", in, err)
		}
		if got, err := s.ByViewID(site.ViewID); err != nil || !got.Meta.Deleting() {
			t.Errorf("%s: the site is %+v, %v; want one that is being deleted", in, got, err)
		}
		asRoot(func() { os.RemoveAll(dir) })
		if err := s.Delete(site); err != nil {
			t.Errorf("%s: Delete afterwards = %v", in, err)
		}
		if _, err := s.ByViewID(site.ViewID); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: the site is still known: %v", in, err)
		}
	}
}
