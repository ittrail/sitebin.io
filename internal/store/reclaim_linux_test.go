package store

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/dbdump"
	"github.com/ittrail/sitebin.io/internal/fsx/fsxtest"
)

// Whatever root's folder refuses in a container site is done after all once
// the reclaimer gave the folder back.
func TestTheReclaimerIsAskedAndTheChangeDone(t *testing.T) {
	asRoot := fsxtest.AsUser(t)
	gone := func(s *Store, site *Site) string {
		if _, err := os.Lstat(site.Dir()); !os.IsNotExist(err) {
			return "the site's folder is still there"
		}
		if _, err := s.ByEditID(site.EditID); !errors.Is(err, ErrNotFound) {
			return "its edit link still leads somewhere"
		}
		return ""
	}
	for name, c := range map[string]struct {
		do    func(s *Store, site *Site) error
		wrong func(s *Store, site *Site) string // "" is right
	}{
		"delete":         {func(s *Store, site *Site) error { return s.Delete(site) }, gone},
		"owner's delete": {func(s *Store, site *Site) error { return s.DeleteIfOwner(site, "acc") }, gone},
		"retention": {func(s *Store, site *Site) error {
			at := time.Now().Add(-48 * time.Hour)
			if _, err := s.SetLock(site, &SiteLock{At: at, By: "operator", Reason: "test"}); err != nil {
				return err
			}
			s.SetLockRetention(time.Hour)
			told := 0
			s.SetPurgeHook(func(p LockPurge) {
				if told++; p.Lock.By != "operator" {
					told = 100
				}
			})
			purged, err := s.PurgeLocked(site, time.Now())
			if !purged || told != 1 {
				return errors.Join(err, errors.New("not purged and told once"))
			}
			return err
		}, gone},
		"replace": {func(s *Store, site *Site) error {
			r, err := s.BeginReplace(site)
			if err != nil {
				return err
			}
			if err := r.SaveFile("new.html", strings.NewReader("new")); err != nil {
				return err
			}
			return r.Commit()
		}, func(_ *Store, site *Site) string {
			if _, err := os.Lstat(filepath.Join(site.ContentDir(), "app")); !os.IsNotExist(err) {
				return "the old files are still there"
			}
			if b, _ := os.ReadFile(filepath.Join(site.ContentDir(), "new.html")); string(b) != "new" {
				return "the new file is not in place"
			}
			return ""
		}},
		// It ends a test, whose locks are free too, and may take longer than
		// the end waits for them.
		"a take-over": {func(s *Store, site *Site) error {
			b := ownSite(t, s, "acc")
			if err := s.Update(site, func(m *Meta) error { m.Mode, m.Container = ModeWebserver, &ContainerMeta{}; return nil }); err != nil {
				return err
			}
			if err := s.StartTest(site, b, aTest(b.ViewID), nil); err != nil {
				return err
			}
			waitForSites(t, 200*time.Millisecond)
			r, err := s.BeginReplace(site)
			if err != nil {
				return err
			}
			if err := r.SaveFile("new.html", strings.NewReader("new")); err != nil {
				return err
			}
			return r.CommitEndingTest("k3x9ab", nil)
		}, func(s *Store, site *Site) string {
			if _, err := os.Lstat(filepath.Join(site.ContentDir(), "app")); !os.IsNotExist(err) {
				return "the old files are still there"
			}
			if b, _ := os.ReadFile(filepath.Join(site.ContentDir(), "new.html")); string(b) != "new" {
				return "the new file is not in place"
			}
			if got := reload(t, s, site).Meta.Test; got.Running() || got.Outcome != "b" {
				return "the test has not ended"
			}
			return ""
		}},
		"an upload into the folder": {func(s *Store, site *Site) error {
			r, err := s.BeginMerge(site)
			if err != nil {
				return err
			}
			if err := r.SaveFile("app/var/new.html", strings.NewReader("new")); err != nil {
				return err
			}
			return r.Commit()
		}, func(_ *Store, site *Site) string {
			if b, _ := os.ReadFile(filepath.Join(site.ContentDir(), "app", "var", "new.html")); string(b) != "new" {
				return "the new file is not in place"
			}
			return ""
		}},
		"a file in the folder": {func(s *Store, site *Site) error { return s.DeleteFile(site, "app/var/f") },
			func(_ *Store, site *Site) string {
				if _, err := os.Lstat(filepath.Join(site.ContentDir(), "app", "var", "f")); !os.IsNotExist(err) {
					return "the file is still there"
				}
				return ""
			}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestStore(t)
			site, _, err := s.Create()
			if err != nil {
				t.Fatal(err)
			}
			write(t, site, "app/index.js", "x")
			if err := s.Update(site, func(m *Meta) error { m.OwnerAccountID, m.Mode = "acc", ModeContainer; return nil }); err != nil {
				t.Fatal(err)
			}
			giveBack := theirFolder(t, asRoot, site, "app/var")
			asked := 0
			s.SetReclaimer(func(viewID, files string) bool {
				if asked++; viewID != site.ViewID || files != "sites/"+viewID+"/files" {
					t.Errorf("asked for %s in %s", viewID, files)
				}
				// It holds up nobody else: the site's locks are free.
				free := make(chan struct{})
				go func() {
					defer close(free)
					if unlock, ok := s.lockTests(viewID, "another", time.Time{}); ok {
						unlock()
					}
					_ = s.Update(&Site{ViewID: site.ViewID, EditID: site.EditID, dir: site.dir}, func(*Meta) error { return errors.New("only a look") })
					_, _ = s.WithStatsLock(site.ViewID, func(string) error { return errors.New("only a look") })
				}()
				select {
				case <-free:
				case <-time.After(10 * time.Second):
					t.Error("the reclaimer runs while the site is locked")
				}
				if testLockWait < time.Second {
					time.Sleep(2 * testLockWait)
				}
				giveBack()
				return true
			})
			if err := c.do(s, site); err != nil {
				t.Fatalf("= %v", err)
			}
			if wrong := c.wrong(s, site); wrong != "" {
				t.Error(wrong)
			}
			if asked != 1 {
				t.Errorf("asked %d times, want once", asked)
			}
		})
	}
}

// What a load of a dump set aside is beside the site's files, and can hold
// root's folders too. The reclaimer gets each such folder by itself, and never
// the site's own with its settings.
func TestTheReclaimerIsAskedForASetAsideDatabase(t *testing.T) {
	asRoot := fsxtest.AsUser(t)
	for name, c := range map[string]struct {
		do   func(s *Store, site *Site) error
		gone bool // files/ went in the first try
	}{
		"replace": {do: func(s *Store, site *Site) error {
			r, err := s.BeginReplace(site)
			if err != nil {
				return err
			}
			return errors.Join(r.SaveFile("new.html", strings.NewReader("new")), r.Commit())
		}},
		"delete": {do: func(s *Store, site *Site) error { return s.Delete(site) }, gone: true},
	} {
		t.Run(name, func(t *testing.T) {
			s, site := dbSite(t)
			write(t, site, "app/index.js", "x")
			uid, swap := os.Geteuid(), DatabaseSwapPrefix+"db"
			put(t, site.Dir(), map[string]string{swap + "/old/ibdata1": "the old one's", DatabaseSwapPrefix + "note": "no folder"})
			theirs := filepath.Join(site.Dir(), swap, "old", "nested")
			asRoot(func() { put(t, theirs, map[string]string{"f": "x"}) })
			t.Cleanup(func() { asRoot(func() { os.RemoveAll(theirs) }) })
			want := []string{"sites/" + site.ViewID + "/files", "sites/" + site.ViewID + "/" + swap}
			if c.gone {
				want = want[1:]
			}
			var asked []string
			s.SetReclaimer(func(viewID, files string) bool {
				if asked = append(asked, files); viewID == site.ViewID && files == want[len(want)-1] {
					asRoot(func() {
						if err := os.Chown(theirs, uid, uid); err != nil {
							t.Error(err)
						}
					})
				}
				return true
			})
			if err := c.do(s, site); err != nil {
				t.Errorf("= %v", err)
			}
			if !slices.Equal(asked, want) {
				t.Errorf("asked for %q, want %q", asked, want)
			}
			if _, err := os.Lstat(filepath.Join(site.Dir(), swap)); !os.IsNotExist(err) {
				t.Errorf("what was set aside is still there: %v", err)
			}
		})
	}
}

// What an earlier version left goes the same way.
func TestTheReclaimerHelpsWithLeftovers(t *testing.T) {
	asRoot := fsxtest.AsUser(t)
	s := newTestStore(t)
	site, giveBack := leftover(t, s, asRoot, nil)
	s.SetReclaimer(func(string, string) bool { giveBack(); return true })
	if err := s.ClearLeftover(site.ViewID, time.Now(), false); err != nil {
		t.Fatalf("ClearLeftover = %v", err)
	}
	if s.HasFolder(site.ViewID) {
		t.Error("the folder is still there")
	}
}

// The reclaimer starts a container: it is asked only for a site that had some,
// and not again at once when it did not help.
func TestWhenTheReclaimerIsNotAsked(t *testing.T) {
	asRoot := fsxtest.AsUser(t)
	for name, answer := range map[string]bool{"it fails": false, "it changes nothing": true} {
		t.Run(name, func(t *testing.T) {
			s := newTestStore(t)
			asked := 0
			s.SetReclaimer(func(string, string) bool { asked++; return answer })
			site, _, _ := s.Create()
			write(t, site, "app/index.js", "x")
			theirFolder(t, asRoot, site, "app/var")
			if err := s.DeleteFile(site, "app/var/f"); !errors.Is(err, ErrReadOnly) || asked != 0 {
				t.Errorf("a site that never had containers: %v, asked %d times", err, asked)
			}
			if err := s.Update(site, func(m *Meta) error { m.Container = &ContainerMeta{}; return nil }); err != nil {
				t.Fatal(err)
			}
			if err := s.DeleteFile(site, "nothing"); !errors.Is(err, ErrNotFound) || asked != 0 {
				t.Errorf("a file that is not there: %v, asked %d times", err, asked)
			}
			for range 3 {
				if err := s.DeleteFile(site, "app/var/f"); !errors.Is(err, ErrReadOnly) {
					t.Errorf("= %v, want ErrReadOnly", err)
				}
			}
			if err := s.Delete(site); !errors.Is(err, ErrRemains) {
				t.Errorf("Delete = %v, want ErrRemains", err)
			}
			if asked != 1 {
				t.Errorf("asked %d times, want once", asked)
			}
			s.reclaimPaused[site.ViewID] = time.Now()
			if err := s.Delete(site); !errors.Is(err, ErrRemains) || asked != 2 {
				t.Errorf("after the pause: %v, asked %d times, want 2", err, asked)
			}
			// Something else than its files is in the way: there is nothing
			// to mount in the helper.
			asRoot(func() { os.RemoveAll(site.FilesDir()) })
			dumps := filepath.Join(s.root, dbdump.Dir, site.ViewID)
			asRoot(func() {
				if err := errors.Join(os.MkdirAll(dumps, 0o755), os.WriteFile(filepath.Join(dumps, "f"), nil, 0o644)); err != nil {
					t.Error(err)
				}
			})
			t.Cleanup(func() { asRoot(func() { os.RemoveAll(filepath.Dir(dumps)) }) })
			s.reclaimPaused[site.ViewID] = time.Now()
			if err := s.Delete(site); !errors.Is(err, ErrRemains) || asked != 2 {
				t.Errorf("without files/: %v, asked %d times, want 2", err, asked)
			}
		})
	}
}
