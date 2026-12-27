//go:build ee && unix

package dbreplica

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// The operator's commands may run as root. The server runs as the node's
// user and has to read what they leave.
func TestWhatRootWritesBelongsToTheNode(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	const uid, gid = 1234, 2345
	dir := newNode(t)
	if err := os.Chown(filepath.Join(dir, "cluster", "node"), uid, gid); err != nil {
		t.Fatal(err)
	}
	if err := SetSwitchedOff(dir, siteA, true); err != nil {
		t.Fatal(err)
	}
	save(t, dir, siteB, seeded("db"))
	for _, p := range []string{at(dir), at(dir, siteA), at(dir, siteA, ".off"), at(dir, siteB), at(dir, siteB, "db"), at(dir, siteB, "db", "state.json")} {
		fi, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		if st := fi.Sys().(*syscall.Stat_t); st.Uid != uid || st.Gid != gid {
			t.Errorf("%s belongs to %d:%d", p, st.Uid, st.Gid)
		}
	}
}

// A link out of the data folder leads nowhere: not to a record, and never to
// something this package writes or removes.
func TestALinkOutOfTheDataFolderIsNotFollowed(t *testing.T) {
	outside, dir := newNode(t), newNode(t)
	save(t, outside, siteA, seeded("db"))
	if err := os.MkdirAll(at(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(at(outside, siteA), at(dir, siteA)); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := Load(dir, siteA, "db"); ok || err == nil {
		t.Errorf("Load = %v, %v", ok, err)
	}
	if all, err := List(dir); err == nil {
		t.Errorf("List = %v without an error", all)
	}
	refusedSave(t, dir, siteA, filesOnly("db"))
	if err := SetSwitchedOff(dir, siteA, true); err == nil {
		t.Error("SetSwitchedOff followed the link")
	}
	if err := RemoveFolder(dir, siteA, "db"); err == nil {
		t.Error("RemoveFolder followed the link")
	}
	if err := RemoveRecord(dir, siteA, "db"); err == nil {
		t.Error("RemoveRecord followed the link")
	}
	if _, err := os.Lstat(at(dir, siteA)); err != nil {
		t.Errorf("the link is gone before the site is: %v", err)
	}
	// The site's end takes the link itself, and nothing behind it.
	if err := RemoveSite(dir, siteA); err != nil {
		t.Errorf("RemoveSite: %v", err)
	}
	if _, err := os.Lstat(at(dir, siteA)); !os.IsNotExist(err) {
		t.Errorf("the link is still there: %v", err)
	}
	if r, ok, err := Load(outside, siteA, "db"); !ok || err != nil || r.Use != UseReplica || exists(t, at(outside, siteA, ".off")) {
		t.Errorf("outside: %+v, %v, %v", r, ok, err)
	}
}

// A link that leads nowhere, to a disk that is not mounted for example, hides
// what is behind it. That is not "no record".
func TestALinkThatLeadsNowhereIsAnError(t *testing.T) {
	for name, link := range map[string][]string{
		"the record":       {siteA, "db", "state.json"},
		"the folder":       {siteA, "db"},
		"the site":         {siteA},
		"all the replicas": {},
	} {
		t.Run(name, func(t *testing.T) {
			dir := newNode(t)
			if err := os.MkdirAll(filepath.Dir(at(dir, link...)), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("not-mounted", at(dir, link...)); err != nil {
				t.Fatal(err)
			}
			unknown := func(what string, err error) {
				t.Helper()
				if err == nil || errors.Is(err, fs.ErrNotExist) {
					t.Errorf("%s: %v", what, err)
				}
			}
			_, _, err := Load(dir, siteA, "db")
			unknown("Load", err)
			_, err = Excluded(dir, siteA)
			unknown("Excluded", err)
			all, err := List(dir)
			unknown("List", err)
			if len(link) > 0 {
				unknown("List, of the site", all[siteA].Err)
			}
			if len(link) < 2 {
				_, err = SwitchedOff(dir, siteA)
				unknown("SwitchedOff", err)
			}
			if len(link) < 3 {
				unknown("RemoveRecord", RemoveRecord(dir, siteA, "db"))
			}
		})
	}
}

// watchSyncs calls fn instead of every sync, with the slash path below dir.
func watchSyncs(t *testing.T, dir string, fn func(rel string) error) {
	t.Helper()
	real := fsync
	t.Cleanup(func() { fsync = real })
	fsync = func(f *os.File) error {
		rel, err := filepath.Rel(dir, f.Name())
		if err != nil {
			t.Fatal(err)
		}
		if err := fn(filepath.ToSlash(rel)); err != nil {
			return err
		}
		return real(f)
	}
}

const (
	folderA = Dir + "/" + siteA + "/db"
	recordA = folderA + "/state.json"
)

// Each step is on disk before the next one relies on it.
func TestSaveSyncsEveryStep(t *testing.T) {
	dir := newNode(t)
	there := func(rel string) bool { return exists(t, filepath.Join(dir, filepath.FromSlash(rel))) }
	var synced []string
	first := true
	watchSyncs(t, dir, func(rel string) error {
		if strings.HasPrefix(rel, recordA+".tmp-") {
			if b, err := os.ReadFile(filepath.Join(dir, rel)); err != nil || len(b) == 0 {
				t.Errorf("synced before it was written: %q, %v", b, err)
			}
			if first && there(recordA) {
				t.Error("the record was in its place before it was synced")
			}
			rel = "file"
		}
		if holds := map[string]string{"cluster/node": Dir, Dir: Dir + "/" + siteA, Dir + "/" + siteA: folderA, folderA: recordA}[rel]; !there(holds) {
			t.Errorf("%s was synced before it held %s", rel, holds)
		}
		synced = append(synced, rel)
		return nil
	})
	want := []string{"cluster/node", Dir, Dir + "/" + siteA, "file", folderA}
	save(t, dir, siteA, seeded("db"))
	if !slices.Equal(synced, want) {
		t.Errorf("synced %q\nwant   %q", synced, want)
	}
	// Folders that are there already may be somebody's who did not sync them.
	synced, first = nil, false
	save(t, dir, siteA, seeded("db"))
	if !slices.Equal(synced, want) {
		t.Errorf("the second time: synced %q\nwant   %q", synced, want)
	}
}

func TestSaveSaysWhetherTheRecordWasReplaced(t *testing.T) {
	before, after := seeded("db"), seeded("db")
	after.Data = "d-89abcdef"
	for name, c := range map[string]struct {
		fails    func(rel string) bool
		replaced bool
	}{
		"a folder above":            {func(rel string) bool { return rel == Dir }, false},
		"the new file":              {func(rel string) bool { return strings.Contains(rel, ".tmp-") }, false},
		"the folder, after the new": {func(rel string) bool { return rel == folderA }, true},
	} {
		t.Run(name, func(t *testing.T) {
			dir := newNode(t)
			save(t, dir, siteA, before)
			broken := errors.New("the disk is broken")
			watchSyncs(t, dir, func(rel string) error {
				if c.fails(rel) {
					return broken
				}
				return nil
			})
			replaced, err := Save(dir, siteA, after)
			if replaced != c.replaced || !errors.Is(err, broken) {
				t.Errorf("Save = %v, %v, want %v and the error", replaced, err, c.replaced)
			}
			want := before
			if c.replaced {
				want = after
			}
			if got, ok, err := Load(dir, siteA, "db"); !ok || err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("Load = %+v, %v, %v\nwant %+v", got, ok, err, want)
			}
			if entries, err := os.ReadDir(at(dir, siteA, "db")); err != nil || len(entries) != 1 {
				t.Errorf("left behind: %v, %v", entries, err)
			}
		})
	}
}

// The data goes only once it is certain that the record does not come back,
// also when an earlier try removed it and could not make that certain.
func TestARemovedRecordIsSyncedBeforeTheDataGoes(t *testing.T) {
	for name, remove := range map[string]func(dir string) error{
		"record": func(dir string) error { return RemoveRecord(dir, siteA, "db") },
		"folder": func(dir string) error { return RemoveFolder(dir, siteA, "db") },
		"site":   func(dir string) error { return RemoveSite(dir, siteA) },
	} {
		t.Run(name, func(t *testing.T) {
			dir := newNode(t)
			save(t, dir, siteA, seeded("db"))
			data := at(dir, siteA, "db", "d-0123abcd", "mysql.ibd")
			put(t, data, "x")
			broken, syncs := errors.New("the disk is broken"), 0
			watchSyncs(t, dir, func(rel string) error {
				if rel != folderA {
					return nil
				}
				if syncs++; exists(t, filepath.Join(dir, filepath.FromSlash(recordA))) || !exists(t, data) {
					t.Error("not synced between the record and the data")
				}
				if syncs == 1 {
					return broken
				}
				return nil
			})
			if err := remove(dir); !errors.Is(err, broken) || !exists(t, data) {
				t.Errorf("the first try: %v, the data is there: %v", err, exists(t, data))
			}
			if err := remove(dir); err != nil || syncs != 2 {
				t.Errorf("the second try: %v after %d syncs", err, syncs)
			}
			if exists(t, data) != (name == "record") {
				t.Errorf("the data is there: %v", exists(t, data))
			}
		})
	}
}
