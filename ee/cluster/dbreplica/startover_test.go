//go:build ee

package dbreplica

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"
)

// siteFile is a path in the files of a site.
func siteFile(dir, site string, parts ...string) string {
	return filepath.Join(append([]string{dir, "sites", site, "files"}, parts...)...)
}

// used is a record of a replica that has been in use for a while, with all that
// a node notes down of one.
func used(folder string) Record {
	r := seeded(folder)
	r.MarkNo, r.Log, r.EventsOff, r.Epoch, r.LimitMB, r.Seeds = 7, 3, []string{"`shop`.`nightly`"}, 4, 512, 1
	r.Again, r.SeedsOf = time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), "a project 4"
	r.Since, r.LastSeen = at0, at0.Add(time.Hour)
	return r
}

var at0 = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

// withReplica saves the record of a replica in use, with its data and the site's
// files as they are named.
func withReplica(t *testing.T, dir, site string, r Record, files ...string) {
	t.Helper()
	save(t, dir, site, r)
	if r.Data != "" {
		put(t, at(dir, site, r.Folder, r.Data, databaseFile), "the replica")
	}
	for _, f := range files {
		put(t, siteFile(dir, site, r.Folder, f), "the site's")
	}
}

func mustLoad(t *testing.T, dir, site, folder string) Record {
	t.Helper()
	r, ok, err := Load(dir, site, folder)
	if !ok || err != nil {
		t.Fatalf("Load = %v, %v", ok, err)
	}
	return r
}

// tree is every file below dir with what is in it, and every folder.
func tree(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if e.IsDir() {
			out[filepath.ToSlash(rel)] = "folder"
			return nil
		}
		b, err := os.ReadFile(p)
		out[filepath.ToSlash(rel)] = "file: " + string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// requireOver checks a record whose replica is out of use: nothing of the
// replica is left in it but its data, as the copy that was replaced.
func requireOver(t *testing.T, got Record, old string, files bool, state State, reason Reason) {
	t.Helper()
	want := Record{Folder: got.Folder, Service: "db", Files: files, State: state, Reason: reason, Old: old, LimitMB: got.LimitMB, Seeds: got.Seeds,
		Again: got.Again, SeedsOf: got.SeedsOf,
		Since: got.Since, OldSince: got.OldSince}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the record is %+v\nwant          %+v", got, want)
	}
	if since := time.Since(got.OldSince); (old != "") != (since < time.Minute) {
		t.Errorf("out of use since %v", got.OldSince)
	}
	if since := time.Since(got.Since); since > time.Minute {
		t.Errorf("so since %v", got.Since)
	}
}

func TestAReplicaFromBeforeIsOutOfUse(t *testing.T) {
	dir := newNode(t)
	withReplica(t, dir, siteA, used("db"), "ibdata1")
	before := tree(t, siteFile(dir, siteA))
	if err := StartOver(dir, false, nil); err != nil {
		t.Fatal(err)
	}
	r := mustLoad(t, dir, siteA, "db")
	requireOver(t, r, "d-0123abcd", false, Seeding, ReasonOlderVersion)
	if out, err := Excluded(dir, siteA); err != nil || len(out) != 0 {
		t.Errorf("left out: %v, %v", out, err)
	}
	if !maps.Equal(tree(t, siteFile(dir, siteA)), before) {
		t.Error("the site's files changed")
	}
	if !exists(t, at(dir, siteA, "db", "d-0123abcd", databaseFile)) {
		t.Error("the replica's data is gone")
	}
	// Again, as after a crash: it went out of use the first time.
	time.Sleep(10 * time.Millisecond)
	if err := StartOver(dir, false, nil); err != nil {
		t.Fatal(err)
	}
	if again := mustLoad(t, dir, siteA, "db"); !reflect.DeepEqual(again, r) {
		t.Errorf("a repeat made it %+v\nfrom            %+v", again, r)
	}
}

// Copies of the files that an older version kept up may be cut in the middle.
func TestFilesFromBeforeAreCopiedAgain(t *testing.T) {
	dir := newNode(t)
	save(t, dir, siteA, filesOnly("db"))
	if err := StartOver(dir, false, nil); err != nil {
		t.Fatal(err)
	}
	r := mustLoad(t, dir, siteA, "db")
	if r.Files || r.State != None || r.Reason != ReasonNotInnoDB || r.Old != "" || !r.OldSince.IsZero() {
		t.Errorf("the record is %+v", r)
	}
}

// The node ran as the writer meanwhile. What the project ran on is the database.
func TestStartOverOnAWriter(t *testing.T) {
	const reserved = "" // an empty file in the folder's place
	for _, c := range []struct {
		name        string
		make        func(dir, folder string)
		ran, static bool
		want        string // "goes on", "files" or "person"
	}{
		{"no folder", func(string, string) {}, true, false, "goes on"},
		{"reserved", func(dir, f string) { put(t, siteFile(dir, siteA, f), reserved) }, false, false, "goes on"},
		{"an empty folder", func(dir, f string) { os.MkdirAll(siteFile(dir, siteA, f), 0o700) }, false, false, "goes on"},
		{"only empty files", func(dir, f string) { put(t, siteFile(dir, siteA, f, "sub", "x"), "") }, true, false, "goes on"},
		{"a database that ran", func(dir, f string) { put(t, siteFile(dir, siteA, f, "sub", "ibdata1"), "x") }, true, false, "files"},
		{"a database that did not", func(dir, f string) { put(t, siteFile(dir, siteA, f, "ibdata1"), "x") }, false, false, "person"},
		{"a file", func(dir, f string) { put(t, siteFile(dir, siteA, f), "x") }, false, false, "person"},
		// No database goes there any more.
		{"no folder, in a site without containers", func(string, string) {}, true, true, "files"},
		{"an empty folder, in a site without containers", func(dir, f string) { os.MkdirAll(siteFile(dir, siteA, f), 0o700) }, true, true, "files"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := newNode(t)
			rec := used("db")
			rec.Taking = 9
			withReplica(t, dir, siteA, rec)
			save(t, dir, siteA, func() Record { r := filesOnly("pg"); r.Files = false; r.Reason = ReasonNoCopy; return r }())
			for _, f := range []string{"db", "pg"} {
				c.make(dir, f)
			}
			before := tree(t, dir)
			asked := 0
			err := StartOver(dir, true, func(site string, r Record) (files, static bool, err error) {
				if asked++; site != siteA || r.Folder != "db" && r.Folder != "pg" {
					t.Errorf("asked for %q, %q", site, r.Folder)
				}
				return c.ran, c.static, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			db, pg := mustLoad(t, dir, siteA, "db"), mustLoad(t, dir, siteA, "pg")
			switch c.want {
			case "goes on":
				if !reflect.DeepEqual(db, rec) || pg.Files || pg.Reason != ReasonNoCopy || !maps.Equal(tree(t, dir), before) {
					t.Errorf("the records are %+v and %+v", db, pg)
				}
			case "files", "person":
				requireOver(t, db, "d-0123abcd", c.want == "files", None, ReasonOlderVersion)
				requireOver(t, pg, "", c.want == "files", None, ReasonOlderVersion)
				held, err := Held(dir, siteA)
				if err != nil || (len(held) == 0) != (c.want == "files") {
					t.Errorf("held: %+v, %v", held, err)
				}
			}
			after := tree(t, dir)
			for p, is := range before {
				if after[p] != is && filepath.Base(p) != recordName {
					t.Errorf("%s was %q and is %q", p, is, after[p])
				}
			}
		})
	}
}

// On a writer the site's files are where they belong, also when a take-over has
// just put them there.
func TestStartOverMovesNothingOnAWriter(t *testing.T) {
	for _, ran := range []bool{true, false} {
		dir := newNode(t)
		r := used("db")
		r.Taking = 5
		save(t, dir, siteA, r)
		put(t, at(dir, siteA, "db", "d-0123abcd"), "")
		put(t, siteFile(dir, siteA, "db", databaseFile), "the replica")
		if err := StartOver(dir, true, func(string, Record) (bool, bool, error) { return ran, false, nil }); err != nil {
			t.Fatal(err)
		}
		requireOver(t, mustLoad(t, dir, siteA, "db"), "", ran, None, ReasonOlderVersion)
		if !exists(t, siteFile(dir, siteA, "db", databaseFile)) {
			t.Errorf("ran = %v: the files are gone", ran)
		}
	}
}

// Not knowing is no reason to give anything up. A site is changed as a whole or
// not at all, and one that cannot be read does not stop the others.
func TestStartOverWithAnErrorTouchesNothing(t *testing.T) {
	siteErrs := func(t *testing.T, err error, want ...string) {
		t.Helper()
		var by SiteErrors
		if !errors.As(err, &by) || !slices.Equal(slices.Sorted(maps.Keys(by)), want) {
			t.Fatalf("the error is %v, want one for %v", err, want)
		}
	}
	unchanged := func(t *testing.T, dir string, before map[string]string, site string) {
		t.Helper()
		if after := tree(t, at(dir, site)); !maps.Equal(before, after) {
			t.Errorf("site %s was %v\nand is %v", site, before, after)
		}
	}
	t.Run("a record that cannot be read", func(t *testing.T) {
		dir := newNode(t)
		withReplica(t, dir, siteA, used("a"), "ibdata1")
		put(t, at(dir, siteA, "b", recordName), `{"folder":"b","service":"db","state":"later"}`)
		withReplica(t, dir, siteB, used("db"), "ibdata1")
		before := tree(t, at(dir, siteA))
		for _, step := range []func() error{
			func() error { return StartOver(dir, false, nil) },
			func() error {
				return StartOver(dir, true, func(string, Record) (bool, bool, error) { return true, false, nil })
			},
			func() error { return Interrupted(dir) },
		} {
			siteErrs(t, step(), siteA)
			unchanged(t, dir, before, siteA)
		}
		if r := mustLoad(t, dir, siteB, "db"); r.Use != UseFiles || r.Old == "" {
			t.Errorf("the other site has %+v", r)
		}
	})
	t.Run("nobody knows whether the project ran", func(t *testing.T) {
		dir := newNode(t)
		withReplica(t, dir, siteA, used("a"))
		withReplica(t, dir, siteA, used("b"), "ibdata1")
		before := tree(t, at(dir, siteA))
		siteErrs(t, StartOver(dir, true, func(string, Record) (bool, bool, error) { return true, false, errors.New("no word") }), siteA)
		unchanged(t, dir, before, siteA)
	})
	t.Run("the sites cannot be listed", func(t *testing.T) {
		dir := newNode(t)
		put(t, at(dir), "a file")
		var by SiteErrors
		for _, err := range []error{StartOver(dir, false, nil), Interrupted(dir)} {
			if err == nil || errors.As(err, &by) {
				t.Errorf("the error is %v", err)
			}
		}
	})
}

// A copy that the lost one had replaced has a name in the record, and the record
// has room for one. It is not lost over that.
func TestAnEarlierCopyIsKeptAsWell(t *testing.T) {
	dir := newNode(t)
	r := used("db")
	r.Old, r.OldSince = "d-89abcdef", at0
	withReplica(t, dir, siteA, r)
	put(t, at(dir, siteA, "db", "d-89abcdef", databaseFile), "before")
	if err := StartOver(dir, false, nil); err != nil {
		t.Fatal(err)
	}
	requireOver(t, mustLoad(t, dir, siteA, "db"), "d-0123abcd", false, Seeding, ReasonOlderVersion)
	kept := kept(t, dir, siteA)
	if len(kept) != 1 || kept[0].Data() != "d-89abcdef" || !kept[0].Waits || kept[0].Why != ReasonReplaced || !kept[0].Since.Equal(at0) {
		t.Errorf("kept: %+v", kept)
	}
	if !exists(t, at(dir, siteA, "db", "d-0123abcd", databaseFile)) {
		t.Error("the replica's data is gone")
	}
}

// Whatever a record says, a copy that is not there is none.
func TestARecordWhoseCopyIsGoneIsNotInUse(t *testing.T) {
	for _, c := range []struct {
		name  string
		data  func(t *testing.T, path string)
		trust bool
	}{
		{"it is there", func(t *testing.T, p string) { put(t, filepath.Join(p, databaseFile), "x") }, true},
		{"it is not", func(*testing.T, string) {}, false},
		{"an empty file is", func(t *testing.T, p string) { put(t, p, "") }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := newNode(t)
			save(t, dir, siteA, used("db"), filesOnly("pg"))
			c.data(t, at(dir, siteA, "db", "d-0123abcd"))
			put(t, siteFile(dir, siteA, "db", databaseFile), "nothing to do with it")
			pg := mustLoad(t, dir, siteA, "pg")
			if err := Interrupted(dir); err != nil {
				t.Fatal(err)
			}
			r := mustLoad(t, dir, siteA, "db")
			if c.trust {
				if !reflect.DeepEqual(r, used("db")) {
					t.Errorf("the record is %+v", r)
				}
			} else {
				requireOver(t, r, "", false, Seeding, ReasonInterrupted)
			}
			if got := mustLoad(t, dir, siteA, "pg"); !reflect.DeepEqual(got, pg) {
				t.Errorf("a record without a replica became %+v", got)
			}
			if !exists(t, siteFile(dir, siteA, "db", databaseFile)) {
				t.Error("the site's files are not in their place any more")
			}
		})
	}
}

// A take-over moves the replica into the site's files. Cut there, it may hold
// what no other node has, and the next copy of the site would replace it.
func TestACutTakeOverHasItsCopyBack(t *testing.T) {
	for _, c := range []struct {
		name string
		make func(t *testing.T, data, inSite string)
		back bool // it was in the site's files
	}{
		{"not moved", func(t *testing.T, data, inSite string) {
			put(t, filepath.Join(data, databaseFile), "the replica")
			put(t, inSite, "")
		}, false},
		{"moved, with the empty file it changed places with", func(t *testing.T, data, inSite string) {
			put(t, data, "")
			put(t, filepath.Join(inSite, databaseFile), "the replica")
		}, true},
		{"moved", func(t *testing.T, data, inSite string) {
			put(t, filepath.Join(inSite, databaseFile), "the replica")
		}, true},
	} {
		for _, older := range []bool{false, true} {
			t.Run(c.name+map[bool]string{true: ", then an older version ran"}[older], func(t *testing.T) {
				dir := newNode(t)
				r := used("db")
				r.Taking = 5
				save(t, dir, siteA, r)
				data, inSite := at(dir, siteA, "db", "d-0123abcd"), siteFile(dir, siteA, "db")
				c.make(t, data, inSite)
				want := ReasonInterrupted
				if older {
					want = ReasonOlderVersion
					if err := StartOver(dir, false, nil); err != nil {
						t.Fatal(err)
					}
				}
				if err := Interrupted(dir); err != nil {
					t.Fatal(err)
				}
				requireOver(t, mustLoad(t, dir, siteA, "db"), "d-0123abcd", false, Seeding, want)
				if b, err := os.ReadFile(filepath.Join(data, databaseFile)); string(b) != "the replica" {
					t.Errorf("the copy: %q, %v", b, err)
				}
				if c.back && exists(t, inSite) {
					t.Error("it is still in the site's files, too")
				}
			})
		}
	}
}

// As long as the copy cannot be moved back, the record leads to it.
func TestACopyThatCannotBeMovedBackKeepsItsRecord(t *testing.T) {
	dir := newNode(t)
	r := used("db")
	r.Taking = 5
	save(t, dir, siteA, r)
	withReplica(t, dir, siteA, used("a"), "ibdata1") // comes first, and nothing is wrong with it
	put(t, at(dir, siteA, "db", "d-0123abcd"), "somebody's file")
	put(t, siteFile(dir, siteA, "db", databaseFile), "the replica")
	before := tree(t, dir)
	for _, err := range []error{StartOver(dir, false, nil), Interrupted(dir)} {
		var by SiteErrors
		if !errors.As(err, &by) || by[siteA] == nil {
			t.Errorf("the error is %v", err)
		}
	}
	if after := tree(t, dir); !maps.Equal(after, before) {
		t.Errorf("was %v\nis  %v", before, after)
	}
}

// Most nodes have no replica, and nothing is made for them.
func TestNothingToStartOver(t *testing.T) {
	dir := newNode(t)
	put(t, siteFile(dir, siteA, "db", "ibdata1"), "x")
	before := tree(t, dir)
	for _, err := range []error{
		StartOver(dir, false, nil),
		StartOver(dir, true, func(string, Record) (bool, bool, error) { t.Error("asked"); return false, false, nil }),
		Interrupted(dir),
	} {
		if err != nil {
			t.Error(err)
		}
	}
	if after := tree(t, dir); !maps.Equal(after, before) {
		t.Errorf("was %v\nis  %v", before, after)
	}
}
