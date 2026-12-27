//go:build ee

package dbreplica

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// A record says that a database is not completely in the site's files, except
// one that says that the files are complete and in use.
func TestHeldNamesWhatIsNotInTheFiles(t *testing.T) {
	dir := newNode(t)
	if held, err := Held(dir, siteA); err != nil || len(held) != 0 {
		t.Fatalf("without a record: %v, %v", held, err)
	}
	since := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	replica, broken, files, neither, empty := seeded("a"), seeded("b"), filesOnly("c"), filesOnly("d"), filesOnly("e")
	replica.Since = since
	broken.State, broken.Reason, broken.Exclude = Broken, ReasonDiverged, false
	neither.Files, neither.State, neither.Since = false, Seeding, since.Add(time.Hour)
	empty.Files, empty.Reason = false, ReasonEmpty
	older, cut := filesOnly("h"), filesOnly("i")
	older.Files, older.Reason, older.Since = false, ReasonOlderVersion, since
	cut.Files, cut.State, cut.Reason = false, Seeding, ReasonInterrupted
	save(t, dir, siteA, replica, broken, files, neither, empty, older, cut)
	aCopy(t, dir, siteA, "a", replica.Data)
	aCopy(t, dir, siteA, "b", broken.Data)
	save(t, dir, siteB, filesOnly("db"))
	put(t, at(dir, siteA, "f", "state.json"), "{")
	if err := os.Chtimes(at(dir, siteA, "f", "state.json"), since, since); err != nil {
		t.Fatal(err)
	}
	put(t, at(dir, siteA, "g", "d-0123abcd", "ibdata1"), "a first copy under way, and no record yet")

	want := []HeldFolder{
		{Folder: "a", Reason: ReasonTakingOver, Since: since},
		{Folder: "b", Reason: ReasonTakingOver},
		{Folder: "d", Reason: ReasonNoCopy, Since: since.Add(time.Hour)},
		{Folder: "e", Reason: ReasonNoCopy},
		{Folder: "f", Reason: ReasonUnreadable, Since: since},
		{Folder: "h", Reason: ReasonOlderVersion, Since: since}, // which a person has to know, to decide
		{Folder: "i", Reason: ReasonInterrupted},
	}
	got, err := Held(dir, siteA)
	for i := range got {
		got[i].Since = got[i].Since.UTC()
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("Held = %+v, %v\nwant   %+v", got, err, want)
	}
	if held, err := Held(dir, siteB); err != nil || len(held) != 0 {
		t.Errorf("a site that is copied as files: %v, %v", held, err)
	}
}

// A replica that its record names, and that is not there, is no copy: nothing
// can be taken over from it.
func TestAReplicaThatIsNotThereIsNoCopy(t *testing.T) {
	dir := newNode(t)
	since := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	r := seeded("db")
	r.Since = since
	save(t, dir, siteA, r)
	for what, prepare := range map[string]func(){
		"nothing": func() {},
		"a file":  func() { put(t, at(dir, siteA, "db", r.Data), "no folder") },
	} {
		prepare()
		held, err := Held(dir, siteA)
		if err != nil || len(held) != 1 || held[0].Folder != "db" || held[0].Reason != ReasonNoCopy || !held[0].Since.Equal(since) {
			t.Errorf("%s in its place: %+v, %v", what, held, err)
		}
	}
	if err := os.Remove(at(dir, siteA, "db", r.Data)); err != nil {
		t.Fatal(err)
	}
	aCopy(t, dir, siteA, "db", r.Data)
	if held, err := Held(dir, siteA); err != nil || len(held) != 1 || held[0].Reason != ReasonTakingOver {
		t.Errorf("with the replica: %+v, %v", held, err)
	}
}

// A server's data is known by its files where the image has them below any folder
// that a project can mount.
func TestHasDatabase(t *testing.T) {
	for file, want := range map[string]bool{
		"ibdata1": true, "mysql.ibd": true, "mysql/ibdata1": true, "lib/mysql/mysql.ibd": true, "var/lib/mysql/ibdata1": false,
		"PG_VERSION": true, "docker/PG_VERSION": true, "18/docker/PG_VERSION": true, "data/PG_VERSION": true, "postgresql/18/docker/PG_VERSION": true, "lib/postgresql/data/PG_VERSION": true,
		"base/1/PG_VERSION": false, "data/ibdata1": false, "mysql/PG_VERSION": false, "ibdata1/x": false, "docker": false, "dump.sql": false,
	} {
		dir := t.TempDir()
		put(t, filepath.Join(dir, "a", "db", filepath.FromSlash(file)), "x")
		put(t, filepath.Join(dir, "a", "empty", filepath.FromSlash(file)), "")
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		if is, err := HasDatabase(root, "a/db"); is != want || err != nil {
			t.Errorf("%s: %v, %v; want %v", file, is, err, want)
		}
		if is, err := HasDatabase(root, "a/empty"); is || err != nil {
			t.Errorf("%s without a byte in it: %v, %v", file, is, err)
		}
	}
}

// "Unknown" is never "not held".
func TestHeldIsAnErrorWhenTheSiteCannotBeListed(t *testing.T) {
	dir := newNode(t)
	put(t, at(dir, siteA), "no folder")
	if held, err := Held(dir, siteA); err == nil {
		t.Errorf("Held = %v without an error", held)
	}
	if held, err := Held(dir, "../"+siteA); err == nil {
		t.Errorf("Held of a bad name = %v without an error", held)
	}
}

func TestDataFolder(t *testing.T) {
	for _, tc := range []struct {
		image   string
		volumes []string
		want    string
	}{
		{"mysql-8.4", []string{"db:/var/lib/mysql"}, "db"},
		{"mysql-8.4", []string{"./db:/var/lib/mysql"}, "db"},
		{"mysql-8.4", []string{"conf:/etc/mysql/conf.d:ro", "db data:/var/lib/mysql:rw"}, "db data"},
		{"mysql-8.4", []string{"lib:/var/lib", "db:/var/lib/mysql"}, "db"}, // the inner mount covers the outer one
		{"mysql-8.4", []string{"lib:/var/lib"}, "lib"},
		{"mysql-8.4", []string{"one:/var/lib/mysql/one"}, ""}, // one schema of it, and the rest is lost at every start
		{"mysql-8.4", []string{"db:/var/lib/mysql2", "conf:/etc/mysql/conf.d"}, ""},
		{"mysql-8.4", nil, ""},
		{"mysql-8.4", []string{"db", "", ":", "db:", ":/var/lib/mysql", "../db:/var/lib/mysql"}, ""},
		{"alpine-postgres-18", []string{"db:/var/lib/postgresql"}, "db"},
		{"alpine-postgres-18", []string{"db:/var/lib/postgresql/18/docker"}, "db"},
		{"alpine-postgres-18", []string{"db:/var/lib/postgresql/data"}, "db"}, // only with PGDATA set, or it does not start
		{"alpine-postgres-18", []string{"run:/var/lib/postgresql", "db:/var/lib/postgresql/data"}, "db"},
		{"alpine-postgres-18", []string{"db:/var/lib/mysql"}, ""},
		{"alpine-node-22", []string{"db:/var/lib/mysql"}, ""},
		{"", []string{"db:/var/lib/mysql"}, ""},
	} {
		if got, ok := DataFolder(tc.image, tc.volumes); got != tc.want || ok != (tc.want != "") {
			t.Errorf("DataFolder(%s, %q) = %q, %v; want %q", tc.image, tc.volumes, got, ok, tc.want)
		}
	}
}
