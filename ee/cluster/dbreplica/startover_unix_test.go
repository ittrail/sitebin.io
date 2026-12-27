//go:build ee && unix

package dbreplica

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// Whatever step a crash or a full disk cuts, the copy is where the record or a
// note leads, nothing is in use that was not before, and the next start does the
// rest.
func TestStartOverIsCutSafely(t *testing.T) {
	cut := errors.New("test: the disk is gone")
	for _, c := range []struct {
		name string
		do   func(dir string) error
	}{
		{"an older version", func(dir string) error { return StartOver(dir, false, nil) }},
		{"a cut take-over", Interrupted},
	} {
		t.Run(c.name, func(t *testing.T) {
			for step := 0; ; step++ {
				dir := newNode(t)
				r := used("db")
				r.Taking, r.Old, r.OldSince = 5, "d-89abcdef", at0
				save(t, dir, siteA, r)
				data, inSite := at(dir, siteA, "db", "d-0123abcd"), siteFile(dir, siteA, "db")
				put(t, data, "")
				put(t, filepath.Join(inSite, databaseFile), "the replica")
				put(t, at(dir, siteA, "db", "d-89abcdef", databaseFile), "before")

				restore := cutSyncsAfter(step, cut)
				err := c.do(dir)
				restore()
				done := err == nil
				if done && step < 5 {
					t.Fatalf("only %d steps are synced", step)
				}
				if !done && !errors.Is(err, cut) {
					t.Fatalf("cut at %d: %v", step, err)
				}
				read := func(path string) string {
					b, _ := os.ReadFile(filepath.Join(path, databaseFile))
					return string(b)
				}
				got := mustLoad(t, dir, siteA, "db")
				switch {
				case got.Use == UseReplica: // nothing is written yet, and all of it still leads here
					if got.Taking != 5 || got.Data != "d-0123abcd" || got.Old != "d-89abcdef" {
						t.Errorf("cut at %d: the record is %+v", step, got)
					}
				case got.Old != "d-0123abcd" || got.State != Seeding:
					t.Errorf("cut at %d: the record is %+v", step, got)
				}
				if here, there := read(data), read(inSite); here+there != "the replica" {
					t.Errorf("cut at %d: %q is in its place and %q in the site's files", step, here, there)
				}

				if err := c.do(dir); err != nil {
					t.Fatalf("again after a cut at %d: %v", step, err)
				}
				if got = mustLoad(t, dir, siteA, "db"); got.Use != UseFiles || got.Data != "" || got.Old != "d-0123abcd" || got.Taking != 0 || got.State != Seeding {
					t.Errorf("again after a cut at %d: the record is %+v", step, got)
				}
				if read(data) != "the replica" {
					t.Errorf("again after a cut at %d: the replica is not back in its place", step)
				}
				if list := kept(t, dir, siteA); len(list) != 1 || !list[0].Waits || read(at(dir, siteA, "db", list[0].Name)) != "before" {
					t.Errorf("again after a cut at %d: kept %+v", step, list)
				}
				if done {
					return
				}
			}
		})
	}
}

// A site's files are the site's: a link in them leads nowhere.
func TestStartOverFollowsNoLink(t *testing.T) {
	outside, dir := newNode(t), newNode(t)
	put(t, filepath.Join(outside, databaseFile), "not ours")
	r := used("db")
	r.Taking = 5
	save(t, dir, siteA, r)
	if err := os.MkdirAll(siteFile(dir, siteA), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, siteFile(dir, siteA, "db")); err != nil {
		t.Fatal(err)
	}
	if err := Interrupted(dir); err != nil {
		t.Fatal(err)
	}
	requireOver(t, mustLoad(t, dir, siteA, "db"), "", false, Seeding, ReasonInterrupted)
	if !exists(t, filepath.Join(outside, databaseFile)) || !exists(t, siteFile(dir, siteA, "db")) {
		t.Error("something was moved")
	}
}

// Another site's database is not this one's.
func TestHasDatabaseFollowsNoLink(t *testing.T) {
	dir := t.TempDir()
	put(t, filepath.Join(dir, "other", "PG_VERSION"), "18")
	if err := errors.Join(os.MkdirAll(filepath.Join(dir, "pg"), 0o755), os.Symlink("../other", filepath.Join(dir, "pg", "data")), os.Symlink("../other/PG_VERSION", filepath.Join(dir, "pg", "PG_VERSION"))); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if is, err := HasDatabase(root, "pg"); is || err != nil {
		t.Errorf("HasDatabase = %v, %v", is, err)
	}
}
