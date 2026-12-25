package cleanup

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/fsx/fsxtest"
	"github.com/ittrail/sitebin.io/internal/store"
)

// The sweep goes on with a delete that could not remove everything, however
// young the site and whatever the lock retention, and with what an earlier
// version left behind without a meta.json. What may be somebody's site it
// leaves alone.
func TestSweepFinishesDeletes(t *testing.T) {
	asRoot := fsxtest.AsUser(t)
	st, err := store.New(t.TempDir(), "sitebin.example", 1<<20, 100)
	if err != nil {
		t.Fatal(err)
	}
	uid := os.Geteuid()
	theirs := func(site *store.Site) (dir string) {
		dir = filepath.Join(site.ContentDir(), "Example case")
		asRoot(func() {
			if err := errors.Join(os.Mkdir(dir, 0o755), os.WriteFile(filepath.Join(dir, "f"), nil, 0o644)); err != nil {
				t.Error(err)
			}
		})
		t.Cleanup(func() { asRoot(func() { os.RemoveAll(dir) }) })
		return dir
	}
	old := time.Now().Add(-72 * time.Hour)
	orphan := func(site *store.Site, files ...string) {
		if err := os.Remove(filepath.Join(filepath.Dir(filepath.Dir(site.Dir())), "edit-index", site.EditID)); err != nil {
			t.Fatal(err)
		}
		os.RemoveAll(site.Dir()) // all but what is root's
		for _, f := range files {
			if err := os.WriteFile(filepath.Join(site.ContentDir(), f), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chtimes(site.Dir(), old, old); err != nil {
			t.Fatal(err)
		}
	}
	st.Create() // stays: with none left, the link of a folder without settings would say that the sites are lost
	deleted, _, _ := st.Create()
	earlier, _, _ := st.Create()
	unsure, _, _ := st.Create()
	dirs := []string{theirs(deleted), theirs(earlier), theirs(unsure)}
	if err := st.Delete(deleted); !errors.Is(err, store.ErrRemains) {
		t.Fatalf("Delete = %v", err)
	}
	orphan(earlier)
	orphan(unsure, "Example letter.pdf")
	// Two whose delete the sweep itself begins, and a folder that a restore
	// may be about to fill.
	expired, purged, fresh := siteWithAFile(t, st), siteWithAFile(t, st), siteWithAFile(t, st)
	dirs = append(dirs, theirs(expired), theirs(purged))
	if err := st.Update(expired, func(m *store.Meta) error { m.ExpiresAt = &old; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := st.Update(purged, func(m *store.Meta) error {
		m.Locked = &store.SiteLock{By: store.LockByAdmin, At: old}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	st.SetLockRetention(24 * time.Hour)
	if err := os.Remove(filepath.Join(fresh.Dir(), "meta.json")); err != nil {
		t.Fatal(err)
	}

	sweep := func(want int) (said string) {
		t.Helper()
		said = logWhile(t, func() {
			if n, err := Sweep(st, time.Now(), Options{}); err != nil || n != want {
				t.Errorf("Sweep = %d, %v; want %d", n, err, want)
			}
		})
		if strings.Contains(said, "Example") {
			t.Errorf("the log names what is in the way:\n%s", said)
		}
		return said
	}
	said := sweep(0)
	for _, site := range []*store.Site{deleted, earlier, unsure, expired, purged} {
		if !strings.Contains(said, site.ViewID) {
			t.Errorf("nothing is said of %s:\n%s", site.ViewID, said)
		}
	}
	if strings.Contains(said, fresh.ViewID) {
		t.Errorf("a folder without meta.json is reported before anybody can know what it is:\n%s", said)
	}
	sweep(0)
	if again := sweep(0); strings.Contains(again, "level=ERROR") || strings.Contains(again, "level=WARN") {
		t.Errorf("said again:\n%s", again)
	}
	for _, site := range []*store.Site{deleted, earlier, expired, purged} {
		if got, err := st.ByViewID(site.ViewID); err != nil || !got.Meta.Deleting() {
			t.Errorf("%s is %+v, %v; want a deleted site", site.ViewID, got, err)
		}
	}
	asRoot(func() {
		for _, d := range dirs {
			if err := os.Chown(d, uid, uid); err != nil {
				t.Error(err)
			}
		}
	})
	sweep(4)
	for site, want := range map[*store.Site]bool{deleted: false, earlier: false, expired: false, purged: false, unsure: true, fresh: true} {
		if _, err := os.Lstat(site.Dir()); (err == nil) != want {
			t.Errorf("%s: there %v, want %v", site.ViewID, err == nil, want)
		}
	}
}
