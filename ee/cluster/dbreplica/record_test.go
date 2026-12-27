//go:build ee

package dbreplica

import (
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	siteA = "abcdefghijklmnopqrstuvwx23"
	siteB = "bbcdefghijklmnopqrstuvwx23"
	uuidA = "18e0102e-fdda-11f1-b415-42237c413850"
	uuidB = "1da74307-fdda-11f1-9193-d698d046257b"
)

// seeded is a record of a replica in use.
func seeded(folder string) Record {
	return Record{
		Folder: folder, Service: "db", Data: "d-0123abcd", Use: UseReplica, Exclude: true,
		Mark: uuidA, State: Replicating, Source: uuidB,
	}
}

// filesOnly is a record of a database that is copied as files.
func filesOnly(folder string) Record {
	return Record{Folder: folder, Service: "db", Files: true, State: None, Reason: ReasonNotInnoDB}
}

// newNode is the data folder of a node without a record.
func newNode(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "cluster", "node"), 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func save(t *testing.T, dir, site string, recs ...Record) {
	t.Helper()
	for _, r := range recs {
		if replaced, err := Save(dir, site, r); !replaced || err != nil {
			t.Fatalf("Save = %v, %v", replaced, err)
		}
	}
}

// refusedSave checks that r is not saved and that Save says so.
func refusedSave(t *testing.T, dir, site string, r Record) {
	t.Helper()
	if replaced, err := Save(dir, site, r); replaced || err == nil {
		t.Errorf("Save(%s, %q) = %v, %v", site, r.Folder, replaced, err)
	}
}

// at is a path below the replicas' folder.
func at(dir string, parts ...string) string {
	return filepath.Join(append([]string{dir, filepath.FromSlash(Dir)}, parts...)...)
}

func put(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func exists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return err == nil
}

func TestRecordRoundTrip(t *testing.T) {
	dir := newNode(t)
	want := Record{
		Folder: "db data", Service: "db", Data: "d-0123abcd", Use: UseReplica, Exclude: true,
		Mark: uuidA, MarkNo: 1<<63 + 7, Log: 12, Taking: 4, EventsOff: []string{EventName("app", "nightly"), EventName("a.b`c", "\"odd\"\nname")},
		State: Broken, Reason: ReasonDiverged, Source: uuidB, Seeds: 2, Again: time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC), SeedsOf: "a project 9",
		Since:    time.Date(2026, 3, 1, 12, 0, 0, 5, time.UTC),
		LastSeen: time.Date(2026, 3, 1, 11, 59, 0, 0, time.UTC),
		Old:      "d-00000001", OldSince: time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), Epoch: 9, LimitMB: 512,
	}
	save(t, dir, siteA, filesOnly("db data"), want) // the second replaces the first
	got, ok, err := Load(dir, siteA, "db data")
	if err != nil || !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("Load = %+v, %v, %v\nwant %+v", got, ok, err, want)
	}

	entries, err := os.ReadDir(at(dir, siteA, "db data"))
	if err != nil || len(entries) != 1 || entries[0].Name() != "state.json" {
		t.Fatalf("the record's folder holds %v, %v", entries, err)
	}
	if runtime.GOOS != "windows" {
		for path, mode := range map[string]os.FileMode{
			at(dir): 0o700, at(dir, siteA): 0o700, at(dir, siteA, "db data"): 0o700,
			at(dir, siteA, "db data", "state.json"): 0o600,
		} {
			if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != mode {
				t.Errorf("%s: %v, %v, want %o", path, fi, err, mode)
			}
		}
	}
}

// A field that says nothing is not written, so a record of an older version
// means the same.
func TestRecordLeavesOutWhatIsNotSet(t *testing.T) {
	dir := newNode(t)
	save(t, dir, siteA, Record{Folder: "db", Service: "db", State: Seeding})
	b, err := os.ReadFile(at(dir, siteA, "db", "state.json"))
	if err != nil || strings.TrimSpace(string(b)) != `{"folder":"db","service":"db","state":"seeding"}` {
		t.Fatalf("the record is %s, %v", b, err)
	}
}

func TestLoadMissingIsNotAnError(t *testing.T) {
	dir := newNode(t)
	for range 2 {
		if r, ok, err := Load(dir, siteA, "db"); ok || err != nil || !reflect.DeepEqual(r, Record{}) {
			t.Fatalf("Load = %+v, %v, %v", r, ok, err)
		}
		if all, err := List(dir); err != nil || len(all[siteA].Records) != 0 || all[siteA].Err != nil {
			t.Fatalf("List = %v, %v", all, err)
		}
		if ex, err := Excluded(dir, siteA); err != nil || len(ex) != 0 {
			t.Fatalf("Excluded = %v, %v", ex, err)
		}
		// again with the folder there and no record in it, as while a first copy is made
		if err := os.MkdirAll(at(dir, siteA, "db", "d-0123abcd"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

// Without its data folder a node knows nothing, and that is not "no replica".
func TestAMissingDataFolderIsAnError(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "gone")
	if _, ok, err := Load(dir, siteA, "db"); ok || err == nil {
		t.Errorf("Load = %v, %v", ok, err)
	}
	if _, err := List(dir); err == nil {
		t.Error("List found no error")
	}
	if _, err := Excluded(dir, siteA); err == nil {
		t.Error("Excluded found no error")
	}
	if _, err := SwitchedOff(dir, siteA); err == nil {
		t.Error("SwitchedOff found no error")
	}
	refusedSave(t, dir, siteA, filesOnly("db"))
	if exists(t, dir) {
		t.Error("Save made a data folder")
	}
}

func TestLoadBrokenRecordIsAnError(t *testing.T) {
	good := `{"folder":"db","service":"db","data":"d-0123abcd","use":"replica","exclude":true,"state":"replicating"}`
	change := func(old, new string) string {
		t.Helper()
		if !strings.Contains(good, old) {
			t.Fatalf("%s is not in the record", old)
		}
		return strings.Replace(good, old, new, 1)
	}
	broken := map[string]string{
		"empty":                        "",
		"zeroes":                       strings.Repeat("\x00", len(good)),
		"half":                         good[:len(good)/2],
		"cut before its end":           good[:len(good)-1],
		"two records":                  good + good,
		"null":                         "null",
		"no fields":                    "{}",
		"a list":                       "[]",
		"an unknown state":             change("replicating", "sleeping"),
		"an unknown use":               change(`"use":"replica"`, `"use":"mirror"`),
		"another folder's":             change(`"folder":"db"`, `"folder":"db2"`),
		"no service":                   change(`"service":"db"`, `"service":""`),
		"a service that is a path":     change(`"service":"db"`, `"service":"../db"`),
		"data that is a path":          change("d-0123abcd", "../../x"),
		"data that is no copy's name":  change("d-0123abcd", "state.json"),
		"in use without data":          change(`"data":"d-0123abcd",`, ""),
		"left out without a replica":   change(`"use":"replica","exclude":true,"state":"replicating"`, `"exclude":true,"state":"none"`),
		"replicating and not in use":   change(`"use":"replica","exclude":true,`, ""),
		"an event without its schema":  change(`"state"`, `"events_off":["`+"`e`"+`"],"state"`),
		"an event that is not quoted":  change(`"state"`, `"events_off":["app.e"],"state"`),
		"left out with complete files": change(`"exclude":true`, `"exclude":true,"files":true`),
		"a mark that is SQL":           change(`"state"`, `"mark":"x'; DROP","state"`),
		"old data that is a path":      change(`"state"`, `"old":"../../x","state"`),
		"data both in and out of use":  change(`"state"`, `"old":"d-0123abcd","state"`),
		"a source that is no server":   change(`"state"`, `"source":"db.example.com","state"`),
	}
	for name, content := range broken {
		t.Run(name, func(t *testing.T) {
			dir := newNode(t)
			save(t, dir, siteB, seeded("db"))
			path := at(dir, siteA, "db", "state.json")
			put(t, path, good)
			if _, ok, err := Load(dir, siteA, "db"); !ok || err != nil {
				t.Fatalf("the good record: %v, %v", ok, err)
			}
			put(t, path, content)
			wantUnknown(t, dir)
		})
	}
	t.Run("a folder in its place", func(t *testing.T) {
		dir := newNode(t)
		save(t, dir, siteB, seeded("db"))
		if err := os.MkdirAll(at(dir, siteA, "db", "state.json"), 0o700); err != nil {
			t.Fatal(err)
		}
		wantUnknown(t, dir)
	})
}

// wantUnknown checks that siteA's record cannot be read, that everybody who
// asks is told so, and that siteB's is still found.
func wantUnknown(t *testing.T, dir string) {
	t.Helper()
	if r, ok, err := Load(dir, siteA, "db"); err == nil || ok || !reflect.DeepEqual(r, Record{}) {
		t.Errorf("Load = %+v, %v, %v", r, ok, err)
	} else if !strings.Contains(err.Error(), siteA) {
		t.Errorf("the error does not say whose record it is: %v", err)
	}
	all, err := List(dir)
	if err == nil || !strings.Contains(err.Error(), siteA) {
		t.Errorf("List's error: %v", err)
	}
	if s, listed := all[siteA]; !listed || s.Err == nil || len(s.Records) != 0 {
		t.Errorf("List says of the site: %+v, %v", s, listed)
	}
	if s := all[siteB]; len(all) != 2 || s.Err != nil || len(s.Records) != 1 {
		t.Errorf("List = %v, want the other site's record", all)
	}
	if ex, err := Excluded(dir, siteA); err == nil || ex != nil {
		t.Errorf("Excluded = %v, %v", ex, err)
	}
	if ex, err := Excluded(dir, siteB); err != nil || !slices.Equal(ex, []string{"db"}) {
		t.Errorf("the other site: Excluded = %v, %v", ex, err)
	}
}

func TestAFieldOfALaterVersionIsIgnored(t *testing.T) {
	dir := newNode(t)
	put(t, at(dir, siteA, "db", "state.json"), `{"folder":"db","service":"db","state":"none","reason":"new-word","added":{"later":1}}`)
	r, ok, err := Load(dir, siteA, "db")
	if err != nil || !ok || r.State != None || r.Reason != "new-word" {
		t.Fatalf("Load = %+v, %v, %v", r, ok, err)
	}
}

// Save refuses what Load would refuse, and leaves what is there.
func TestSaveRefusesABadRecord(t *testing.T) {
	bad := map[string]func(*Record){
		"no state":                     func(r *Record) { r.State = "" },
		"no service":                   func(r *Record) { r.Service = "" },
		"a use nobody knows":           func(r *Record) { r.Use = "mirror" },
		"in use without data":          func(r *Record) { r.Data = "" },
		"data that is a path":          func(r *Record) { r.Data = "../d-0123abcd" },
		"left out without a replica":   func(r *Record) { r.Use, r.State = UseFiles, None },
		"replicating and not in use":   func(r *Record) { r.Use, r.Exclude = UseFiles, false },
		"the same with all files":      func(r *Record) { r.Use, r.Exclude, r.Files = UseFiles, false, true },
		"an event that is not quoted":  func(r *Record) { r.EventsOff = []string{"app.nightly"} },
		"an event that is not UTF-8":   func(r *Record) { r.EventsOff = []string{EventName("app", "\xff")} },
		"left out with complete files": func(r *Record) { r.Files = true },
		"a mark that is no UUID":       func(r *Record) { r.Mark = "1" },
		"a source that is no UUID":     func(r *Record) { r.Source = "1" },
		"old data that is a path":      func(r *Record) { r.Old = "../d-0123abcd" },
		"data both in and out of use":  func(r *Record) { r.Old = r.Data },
		"too many events":              func(r *Record) { r.EventsOff = slices.Repeat([]string{EventName("app", "e")}, MaxEventsOff+1) },
	}
	for name, change := range bad {
		t.Run(name, func(t *testing.T) {
			dir := newNode(t)
			want := seeded("db")
			save(t, dir, siteA, want)
			r := want
			change(&r)
			refusedSave(t, dir, siteA, r)
			if got, ok, err := Load(dir, siteA, "db"); !ok || err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("the record before it is now %+v, %v, %v", got, ok, err)
			}
		})
	}
	r := seeded("db")
	r.EventsOff = slices.Repeat([]string{EventName("app", "e")}, MaxEventsOff)
	save(t, newNode(t), siteA, r)
}

// What a crash leaves beside the record is never read, and a write that
// fails leaves nothing.
func TestAWriteThatDidNotFinishChangesNothing(t *testing.T) {
	dir := newNode(t)
	want := seeded("db")
	save(t, dir, siteA, want)
	put(t, at(dir, siteA, "db", "state.json.tmp-CUT"), `{"folder":"db","serv`)
	if got, ok, err := Load(dir, siteA, "db"); !ok || err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("Load = %+v, %v, %v", got, ok, err)
	}
	if all, err := List(dir); err != nil || len(all[siteA].Records) != 1 {
		t.Errorf("List = %v, %v", all, err)
	}

	// The rename onto a folder that holds something fails at the last step.
	put(t, at(dir, siteB, "db", "state.json", "x"), "")
	refusedSave(t, dir, siteB, want)
	if entries, err := os.ReadDir(at(dir, siteB, "db")); err != nil || len(entries) != 1 {
		t.Errorf("a failed write left %v, %v", entries, err)
	}
}

func TestAReaderNeverSeesAHalfRecord(t *testing.T) {
	dir := newNode(t)
	short, long := seeded("db"), seeded("db")
	long.EventsOff = slices.Repeat([]string{EventName("app", strings.Repeat("e", 60))}, 500)
	save(t, dir, siteA, short)
	done := make(chan error, 1)
	go func() {
		for i := range 100 {
			r := short
			if i%2 == 0 {
				r = long
			}
			if _, err := Save(dir, siteA, r); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	for {
		r, ok, err := Load(dir, siteA, "db")
		if !ok || err != nil || len(r.EventsOff) != 0 && len(r.EventsOff) != 500 {
			t.Fatalf("Load = %d events, %v, %v", len(r.EventsOff), ok, err)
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

func TestListIgnoresForeignNames(t *testing.T) {
	dir := newNode(t)
	save(t, dir, siteB, seeded("db"), filesOnly("cache"), filesOnly("db2"))
	save(t, dir, siteA, filesOnly("db"))
	record := `{"folder":"db","service":"db","state":"none"}`
	for _, foreign := range [][]string{
		{"lost+found", "db", "state.json"},
		{siteA[1:], "db", "state.json"},
		{siteA[:25] + "1", "db", "state.json"},
		{siteA, ".trash", "state.json"},
		{siteA, "_raw", "state.json"},
		{siteA, "notes.txt"},
		{"ccdefghijklmnopqrstuvwxy23"}, // a file, where a site's folder would be
	} {
		put(t, at(dir, foreign...), record)
	}
	all, err := List(dir)
	if err != nil {
		t.Fatal(err)
	}
	if sites := slices.Sorted(maps.Keys(all)); !slices.Equal(sites, []string{siteA, siteB}) {
		t.Errorf("sites %v", sites)
	}
	var folders []string
	for _, r := range all[siteB].Records {
		folders = append(folders, r.Folder)
	}
	if !slices.Equal(folders, []string{"cache", "db", "db2"}) {
		t.Errorf("folders %v, want them sorted", folders)
	}
}

// Whoever cleans up after a deleted site has to find it also when it has no
// record, and must not take a record that cannot be read for none.
func TestListNamesEverySiteThatHasAFolder(t *testing.T) {
	const siteC, siteD = "ccdefghijklmnopqrstuvwxy23", "dcdefghijklmnopqrstuvwxy23"
	dir := newNode(t)
	if err := SetSwitchedOff(dir, siteA, true); err != nil {
		t.Fatal(err)
	}
	put(t, at(dir, siteB, "db", "d-0123abcd", "mysql.ibd"), "a first copy that was cut")
	save(t, dir, siteC, filesOnly("cache"), seeded("db"))
	if all, err := List(dir); err != nil || len(all) != 3 {
		t.Fatalf("List = %v, %v", all, err)
	}
	put(t, at(dir, siteC, "db", "state.json"), "{")
	put(t, at(dir, siteD, "db", "state.json"), "")
	all, err := List(dir)
	if err == nil {
		t.Error("no error, though two records cannot be read")
	}
	for site, want := range map[string]struct {
		records int
		unknown bool
	}{siteA: {}, siteB: {}, siteC: {1, true}, siteD: {0, true}} {
		s, listed := all[site]
		if !listed || len(s.Records) != want.records || (s.Err != nil) != want.unknown {
			t.Errorf("%s: %+v, listed %v, want %+v", site, s, listed, want)
		}
	}
}

// Which database a record that cannot be read is about is known: a node says so
// of that one, and goes on with the others.
func TestAnUnreadableRecordIsNamed(t *testing.T) {
	dir := newNode(t)
	save(t, dir, siteA, seeded("db"), filesOnly("cache"), seeded("db2"))
	put(t, at(dir, siteA, "db", "state.json"), "{")
	put(t, at(dir, siteA, "db3", "state.json"), "")
	all, _ := List(dir)
	one := ListSite(dir, siteA)
	for name, s := range map[string]SiteRecords{"all": all[siteA], "one": one} {
		if s.Err == nil || !slices.Equal(s.Unreadable, []string{"db", "db3"}) || len(s.Records) != 2 {
			t.Errorf("%s: %+v", name, s)
		}
	}
	if s := ListSite(dir, siteB); s.Err != nil || len(s.Records)+len(s.Unreadable) != 0 {
		t.Errorf("a site this node has nothing of: %+v", s)
	}
	if s := ListSite(dir, "nothing"); s.Err == nil {
		t.Error("a name that is no site's has no records, and no error")
	}
	// Its folder cannot be listed: that is not "no records" either.
	put(t, at(dir, "ccdefghijklmnopqrstuvwxy23"), "a file")
	if s := ListSite(dir, "ccdefghijklmnopqrstuvwxy23"); s.Err == nil || s.Unreadable != nil {
		t.Errorf("a file in place of the site's folder: %+v", s)
	}
}

func TestExcluded(t *testing.T) {
	dir := newNode(t)
	givingUp := seeded("old")
	givingUp.Exclude = false
	save(t, dir, siteA, seeded("db2"), filesOnly("cache"), seeded("db"), givingUp)
	save(t, dir, siteB, filesOnly("db"))
	if got, err := Excluded(dir, siteA); err != nil || !slices.Equal(got, []string{"db", "db2"}) {
		t.Errorf("Excluded = %v, %v", got, err)
	}
	if got, err := Excluded(dir, siteB); err != nil || len(got) != 0 {
		t.Errorf("Excluded = %v, %v", got, err)
	}
}

func TestRemove(t *testing.T) {
	dir := newNode(t)
	save(t, dir, siteA, seeded("db"), seeded("db2"))
	save(t, dir, siteB, seeded("db"))
	for _, p := range [][]string{{siteA, "db"}, {siteA, "db2"}, {siteB, "db"}} {
		put(t, at(dir, p[0], p[1], "d-0123abcd", "mysql.ibd"), "x")
	}
	if err := RemoveFolder(dir, siteA, "db"); err != nil {
		t.Fatal(err)
	}
	if exists(t, at(dir, siteA, "db")) || !exists(t, at(dir, siteA, "db2", "d-0123abcd", "mysql.ibd")) {
		t.Error("RemoveFolder removed the wrong folders")
	}
	if err := RemoveSite(dir, siteA); err != nil {
		t.Fatal(err)
	}
	if exists(t, at(dir, siteA)) || !exists(t, at(dir, siteB, "db", "d-0123abcd", "mysql.ibd")) {
		t.Error("RemoveSite removed the wrong folders")
	}
	// again, with nothing there
	if err := RemoveFolder(dir, siteA, "db"); err != nil {
		t.Error(err)
	}
	if err := RemoveSite(dir, siteA); err != nil {
		t.Error(err)
	}
}

// A take-over needs the record no more, but the copies beside it may hold
// transactions that nobody else has.
func TestRemoveRecordLeavesTheCopies(t *testing.T) {
	dir := newNode(t)
	save(t, dir, siteA, seeded("db"), seeded("db2"))
	kept := at(dir, siteA, "db", "kept-20260301-0123abcd", "mysql.ibd")
	put(t, kept, "x")
	if err := SetSwitchedOff(dir, siteA, true); err != nil {
		t.Fatal(err)
	}
	for range 2 { // the second finds nothing to remove
		if err := RemoveRecord(dir, siteA, "db"); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := Load(dir, siteA, "db"); ok || err != nil {
			t.Errorf("Load = %v, %v", ok, err)
		}
	}
	if !exists(t, kept) {
		t.Error("the kept copy is gone")
	}
	if _, ok, err := Load(dir, siteA, "db2"); !ok || err != nil {
		t.Errorf("the other folder's record: %v, %v", ok, err)
	}
	if off, err := SwitchedOff(dir, siteA); !off || err != nil {
		t.Errorf("SwitchedOff = %v, %v", off, err)
	}
	if err := RemoveRecord(dir, siteB, "db"); err != nil || exists(t, at(dir, siteB)) {
		t.Errorf("a site that has nothing: %v", err)
	}
}

// A node that left its cluster has no cluster/node. A manager that is still
// at work must not make it again.
func TestNothingIsWrittenAfterTheNodeLeft(t *testing.T) {
	dir := newNode(t)
	save(t, dir, siteA, seeded("db"))
	node := filepath.Join(dir, "cluster", "node")
	if err := os.RemoveAll(node); err != nil {
		t.Fatal(err)
	}
	refusedSave(t, dir, siteA, seeded("db"))
	if err := SetSwitchedOff(dir, siteA, true); err == nil {
		t.Error("SetSwitchedOff found no error")
	}
	for name, err := range map[string]error{
		"SetSwitchedOff": SetSwitchedOff(dir, siteA, false),
		"RemoveRecord":   RemoveRecord(dir, siteA, "db"),
		"RemoveFolder":   RemoveFolder(dir, siteA, "db"),
		"RemoveSite":     RemoveSite(dir, siteA),
	} {
		if err != nil {
			t.Errorf("%s has nothing to remove: %v", name, err)
		}
	}
	if exists(t, node) {
		t.Error("cluster/node is back")
	}
}

// Both names may hold dots, and one form has to mean one event.
func TestEventName(t *testing.T) {
	if got := EventName("app", "nightly"); got != "`app`.`nightly`" {
		t.Errorf("EventName = %s", got)
	}
	names := map[string][2]string{}
	for _, e := range [][2]string{{"a.b", "c"}, {"a", "b.c"}, {"a`.`b", "c"}, {"a", "b`.`c"}, {"a`", "b"}, {"a", "`b"}, {"日本", " x"}} {
		n := EventName(e[0], e[1])
		if other, taken := names[n]; taken {
			t.Errorf("%q and %q are both %s", e, other, n)
		}
		names[n] = e
		if !eventRe.MatchString(n) {
			t.Errorf("a record refuses %s", n)
		}
	}
	for _, bad := range []string{"", "a.b", "`a`", "`a`.b", "a.`b`", "``.`b`", "`a`.``", "`a`b`.`c`", "`a`.`b`;", "`a`.`b`.`c`", " `a`.`b`"} {
		if eventRe.MatchString(bad) {
			t.Errorf("a record takes %q", bad)
		}
	}
}

// Every door refuses a name that is not a site's or a folder's before it
// touches anything.
func TestBadNamesAreRefused(t *testing.T) {
	dir := newNode(t)
	save(t, dir, siteA, seeded("db"))
	put(t, filepath.Join(dir, "cluster", "node", "node.json"), "{}")
	refused := func(what, name string, err error) {
		t.Helper()
		if err == nil {
			t.Errorf("%s took %q", what, name)
		}
	}
	for _, site := range []string{"", ".", "..", "../node", siteA + "/db", siteA + "/..", siteA + "\n", strings.ToUpper(siteA), siteA[:25]} {
		_, _, err := Load(dir, site, "db")
		refused("Load", site, err)
		_, err = Excluded(dir, site)
		refused("Excluded", site, err)
		_, err = SwitchedOff(dir, site)
		refused("SwitchedOff", site, err)
		refused("SetSwitchedOff", site, SetSwitchedOff(dir, site, true))
		refused("SetSwitchedOff", site, SetSwitchedOff(dir, site, false))
		refusedSave(t, dir, site, seeded("db"))
		refused("RemoveSite", site, RemoveSite(dir, site))
		refused("RemoveFolder", site, RemoveFolder(dir, site, "db"))
		refused("RemoveRecord", site, RemoveRecord(dir, site, "db"))
	}
	for _, folder := range []string{"", ".", "..", "../db", "db/..", "db/d-0123abcd", `db\x`, "/db", ".off", "db\x00", "d\xffb"} {
		_, _, err := Load(dir, siteA, folder)
		refused("Load", folder, err)
		refusedSave(t, dir, siteA, seeded(folder))
		refused("RemoveFolder", folder, RemoveFolder(dir, siteA, folder))
		refused("RemoveRecord", folder, RemoveRecord(dir, siteA, folder))
	}
	if _, ok, err := Load(dir, siteA, "db"); !ok || err != nil {
		t.Errorf("the record is gone: %v, %v", ok, err)
	}
	if entries, err := os.ReadDir(filepath.Join(dir, "cluster", "node")); err != nil || len(entries) != 2 {
		t.Errorf("cluster/node holds %v, %v", entries, err)
	}
}

func TestSwitchedOff(t *testing.T) {
	dir := newNode(t)
	want := func(site string, on bool) {
		t.Helper()
		if off, err := SwitchedOff(dir, site); err != nil || off != on {
			t.Errorf("SwitchedOff(%s) = %v, %v, want %v", site, off, err, on)
		}
	}
	set := func(off bool) {
		t.Helper()
		if err := SetSwitchedOff(dir, siteA, off); err != nil {
			t.Fatal(err)
		}
	}
	want(siteA, false)
	set(false) // nothing to remove
	want(siteA, false)
	set(true) // the site has no record yet
	set(true)
	want(siteA, true)
	want(siteB, false)
	if all, err := List(dir); err != nil || len(all[siteA].Records) != 0 {
		t.Errorf("the switch shows as a record: %v, %v", all, err)
	}
	set(false)
	want(siteA, false)
	set(true)
	if err := RemoveSite(dir, siteA); err != nil {
		t.Fatal(err)
	}
	want(siteA, false)
}

// A project's folder may be called "off".
func TestADatabaseFolderCalledOffIsNotTheSwitch(t *testing.T) {
	dir := newNode(t)
	save(t, dir, siteA, seeded("off"))
	if off, err := SwitchedOff(dir, siteA); err != nil || off {
		t.Fatalf("SwitchedOff = %v, %v", off, err)
	}
	if err := SetSwitchedOff(dir, siteA, true); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := Load(dir, siteA, "off"); !ok || err != nil {
		t.Errorf("the folder's record: %v, %v", ok, err)
	}
	if got, err := Excluded(dir, siteA); err != nil || !slices.Equal(got, []string{"off"}) {
		t.Errorf("Excluded = %v, %v", got, err)
	}
	if err := RemoveFolder(dir, siteA, "off"); err != nil {
		t.Fatal(err)
	}
	if off, err := SwitchedOff(dir, siteA); err != nil || !off {
		t.Errorf("after the folder went: SwitchedOff = %v, %v", off, err)
	}
	save(t, dir, siteA, seeded("off"))
	if err := SetSwitchedOff(dir, siteA, false); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := Load(dir, siteA, "off"); !ok || err != nil {
		t.Errorf("after the switch went: %v, %v", ok, err)
	}
}

// A record that names data which is half gone would be started from.
func TestTheRecordIsRemovedBeforeTheData(t *testing.T) {
	for name, remove := range map[string]func(dir string) error{
		"record": func(dir string) error { return RemoveRecord(dir, siteA, "db") },
		"folder": func(dir string) error { return RemoveFolder(dir, siteA, "db") },
		"site":   func(dir string) error { return RemoveSite(dir, siteA) },
	} {
		t.Run(name, func(t *testing.T) {
			dir := newNode(t)
			// A record that cannot be removed: a folder that is not empty.
			put(t, at(dir, siteA, "db", "state.json", "x"), "x")
			data := at(dir, siteA, "db", "d-0123abcd", "mysql.ibd")
			put(t, data, "x")
			if err := remove(dir); err == nil {
				t.Error("no error, though the record could not be removed")
			}
			if _, err := os.Stat(data); err != nil {
				t.Errorf("the data went before the record: %v", err)
			}
		})
	}
}
