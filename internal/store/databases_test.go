package store

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/dbdump"
)

// dbSite is a container site with a MySQL data folder and a dump that waits.
func dbSite(t *testing.T) (*Store, *Site) {
	t.Helper()
	st, err := New(t.TempDir(), "sitebin.example", 1<<30, 1000)
	if err != nil {
		t.Fatal(err)
	}
	site, _, err := st.Create()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Update(site, func(m *Meta) error { m.Mode = ModeContainer; return nil }); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(site.FilesDir(), "data"), map[string]string{
		"ibdata1": "copied hot", "auto.cnf": "server-uuid=old", "mysqld-auto.cnf": "persisted", "server-key.pem": "key",
		"app/t.ibd": "rows",
	})
	put(t, filepath.Join(st.root, "db-restore", site.ViewID), map[string]string{"db.mysql.sql": "the dump"})
	record(t, st)
	return st, site
}

// record names what waits in db-restore/ in the sites' settings.
func record(t *testing.T, st *Store) {
	t.Helper()
	if err := RecordRestored(st.root); err != nil {
		t.Fatal(err)
	}
}

func put(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func treeOf(t *testing.T, dir string) string {
	t.Helper()
	var out []string
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		b, _ := os.ReadFile(p)
		out = append(out, filepath.ToSlash(rel)+"="+string(b))
		return nil
	})
	slices.Sort(out)
	return strings.Join(out, " ")
}

var mysqlFolder = DatabaseFolder{Folder: "data", Keep: []string{"mysqld-auto.cnf", "*.pem"}, Drop: []string{"auto.cnf"}}

func TestPendingDatabases(t *testing.T) {
	st, site := dbSite(t)
	put(t, filepath.Join(st.root, "db-restore", site.ViewID), map[string]string{
		"x.mysql.none-timeout": "", "junk": "j", "db.new/ibdata1": "half built",
	})
	got, err := st.PendingDatabases(site)
	if err != nil || len(got) != 1 {
		t.Fatalf("pending = %+v, %v", got, err)
	}
	p := got[0]
	if p.Service != "db" || p.Kind != "mysql" || p.Bytes != 8 || p.Path != "db-restore/"+site.ViewID+"/db.mysql.sql" || time.Since(p.At) > time.Minute {
		t.Errorf("pending = %+v", p)
	}
	other, _, err := st.Create()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := st.PendingDatabases(other); err != nil || len(got) != 0 {
		t.Errorf("a site without any: %+v, %v", got, err)
	}
}

// The rebuilt folder takes the old one's place. It is another server: the
// old one's auto.cnf, which names the server in a replication, must not come
// along, nor one the import made. The old one's own settings and keys do.
func TestSwapDatabaseFolder(t *testing.T) {
	st, site := dbSite(t)
	rel, err := st.NewDatabaseFolder(site, "db", mysqlFolder)
	if err != nil {
		t.Fatal(err)
	}
	if rel != "db-restore/"+site.ViewID+"/db.new" {
		t.Errorf("the new folder is %s", rel)
	}
	put(t, filepath.Join(st.root, filepath.FromSlash(rel)), map[string]string{
		"ibdata1": "rebuilt", "auto.cnf": "server-uuid=of the import", "server-key.pem": "another key", "ca.pem": "its own",
	})
	if err := st.SwapDatabaseFolder(site, "db", mysqlFolder); err != nil {
		t.Fatal(err)
	}
	if got, want := treeOf(t, filepath.Join(site.FilesDir(), "data")), "ca.pem=its own ibdata1=rebuilt mysqld-auto.cnf=persisted server-key.pem=key"; got != want {
		t.Errorf("the data folder holds %q, want %q", got, want)
	}
	if left := treeOf(t, filepath.Join(st.root, "db-restore")); left != "" {
		t.Errorf("left behind: %q", left)
	}
	if got, _ := st.PendingDatabases(site); len(got) != 0 {
		t.Errorf("the dump still waits: %+v", got)
	}
}

// Postgres keeps its data two folders deep in its volume; what else is in
// the volume stays.
func TestSwapDatabaseFolderInASubfolder(t *testing.T) {
	st, site := dbSite(t)
	put(t, filepath.Join(site.FilesDir(), "pg"), map[string]string{"notes.txt": "mine", "18/docker/PG_VERSION": "18", "18/docker/pg_hba.conf": "rules"})
	f := DatabaseFolder{Folder: "pg", Sub: "18/docker", Keep: []string{"pg_hba.conf"}}
	rel, err := st.NewDatabaseFolder(site, "db", f)
	if err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(st.root, filepath.FromSlash(rel)), map[string]string{"PG_VERSION": "new", "pg_hba.conf": "default"})
	if err := st.SwapDatabaseFolder(site, "db", f); err != nil {
		t.Fatal(err)
	}
	if got, want := treeOf(t, filepath.Join(site.FilesDir(), "pg")), "18/docker/PG_VERSION=new 18/docker/pg_hba.conf=rules notes.txt=mine"; got != want {
		t.Errorf("the volume holds %q, want %q", got, want)
	}
	// Its folder can be gone altogether: the dump is all there is then.
	if err := os.RemoveAll(filepath.Join(site.FilesDir(), "pg")); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(st.root, "db-restore", site.ViewID), map[string]string{"db.postgres.sql": "d"})
	if rel, err = st.NewDatabaseFolder(site, "db", f); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(st.root, filepath.FromSlash(rel)), map[string]string{"PG_VERSION": "new"})
	if err := st.SwapDatabaseFolder(site, "db", f); err != nil {
		t.Fatal(err)
	}
	if got := treeOf(t, filepath.Join(site.FilesDir(), "pg")); got != "18/docker/PG_VERSION=new" {
		t.Errorf("the volume holds %q", got)
	}
}

// Sitebin may end between the swap's two renames, or right after them: the
// next attempt finds the site's own folder in its place either way.
func TestNewDatabaseFolderPutsAnInterruptedSwapRight(t *testing.T) {
	st, site := dbSite(t)
	data := filepath.Join(site.FilesDir(), "data")
	pending := filepath.Join(st.root, "db-restore", site.ViewID)
	swap := filepath.Join(site.Dir(), ".replace-db-db")
	between := func() {
		put(t, swap, map[string]string{"target": "files/data\n", "new/ibdata1": "rebuilt"})
		if err := os.Rename(data, filepath.Join(swap, "old")); err != nil {
			t.Fatal(err)
		}
	}
	whole := func(when string) {
		t.Helper()
		if got := treeOf(t, data); !strings.Contains(got, "ibdata1=copied hot") {
			t.Errorf("%s: the data folder holds %q", when, got)
		}
		if _, err := os.Lstat(swap); !os.IsNotExist(err) {
			t.Errorf("%s: the swap's folder is still there: %v", when, err)
		}
	}
	between()
	put(t, filepath.Join(pending, "db.new"), map[string]string{"ibdata1": "half"})
	// An upload into the site clears what other uploads left, never this.
	rep, err := st.BeginMerge(site)
	if err != nil {
		t.Fatal(err)
	}
	rep.Abort()
	if _, err := st.NewDatabaseFolder(site, "db", mysqlFolder); err != nil {
		t.Fatal(err)
	}
	whole("between the renames")
	if got := treeOf(t, filepath.Join(pending, "db.new")); got != "" {
		t.Errorf("the new folder is not empty: %q", got)
	}

	// Between the renames, and then the dump is given up.
	between()
	if err := st.GiveUpDatabase(site, "db", "why"); err != nil {
		t.Fatal(err)
	}
	whole("given up")
	if got := treeOf(t, pending); got != "db.mysql.note=why" {
		t.Errorf("beside the site: %q", got)
	}

	// After both: what took its place stays.
	put(t, swap, map[string]string{"target": "files/data\n", "old/ibdata1": "copied hot"})
	put(t, data, map[string]string{"ibdata1": "rebuilt"})
	if _, err := st.NewDatabaseFolder(site, "db", mysqlFolder); err != nil {
		t.Fatal(err)
	}
	if got := treeOf(t, data); !strings.Contains(got, "ibdata1=rebuilt") {
		t.Errorf("the data folder holds %q", got)
	}
}

// A project left links in its files: none is followed, and nothing outside
// the site changes.
func TestSwapDatabaseFolderFollowsNoLink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("links need a privilege here")
	}
	st, site := dbSite(t)
	outside := t.TempDir()
	put(t, outside, map[string]string{"secret": "s"})
	data := filepath.Join(site.FilesDir(), "data")
	os.Remove(filepath.Join(data, "server-key.pem"))
	if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(data, "server-key.pem")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.NewDatabaseFolder(site, "db", mysqlFolder); err != nil {
		t.Fatal(err)
	}
	if err := st.SwapDatabaseFolder(site, "db", mysqlFolder); err != nil {
		t.Fatal(err)
	}
	if got := treeOf(t, data); strings.Contains(got, "secret") || strings.Contains(got, "server-key") {
		t.Errorf("the data folder holds %q", got)
	}

	// The folder itself is a link.
	put(t, filepath.Join(st.root, "db-restore", site.ViewID), map[string]string{"db.mysql.sql": "d"})
	if err := os.RemoveAll(data); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, data); err != nil {
		t.Fatal(err)
	}
	_, err := st.NewDatabaseFolder(site, "db", mysqlFolder)
	if err == nil {
		err = st.SwapDatabaseFolder(site, "db", mysqlFolder)
	}
	if !errors.Is(err, ErrBadPath) {
		t.Errorf("a link in the folder's place: %v", err)
	}
	if got := treeOf(t, outside); got != "secret=s" {
		t.Errorf("outside the site: %q", got)
	}
}

func TestSwapDatabaseFolderRefusals(t *testing.T) {
	st, site := dbSite(t)
	if err := st.SwapDatabaseFolder(site, "db", mysqlFolder); err == nil {
		t.Error("swapped with no rebuilt folder")
	}
	for _, f := range []DatabaseFolder{{Folder: ".."}, {Folder: "a/b"}, {Folder: ""}, {Folder: "data", Sub: "../../x"}, {Folder: "data", Sub: "/etc"}} {
		if _, err := st.NewDatabaseFolder(site, "db", f); !errors.Is(err, ErrBadPath) {
			t.Errorf("NewDatabaseFolder(%+v) = %v", f, err)
		}
	}
	for _, sv := range []string{"", "..", "a/b", "DB"} {
		if _, err := st.NewDatabaseFolder(site, sv, mysqlFolder); !errors.Is(err, ErrBadPath) {
			t.Errorf("service %q: %v", sv, err)
		}
	}
	if _, err := st.NewDatabaseFolder(site, "db", mysqlFolder); err != nil {
		t.Fatal(err)
	}
	if err := st.Update(site, func(m *Meta) error { m.Locked = &SiteLock{At: time.Now()}; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := st.SwapDatabaseFolder(site, "db", mysqlFolder); !errors.Is(err, ErrLocked) {
		t.Errorf("a locked site: %v", err)
	}
	if got := treeOf(t, filepath.Join(site.FilesDir(), "data")); !strings.Contains(got, "ibdata1=copied hot") {
		t.Errorf("a refused swap changed the folder: %q", got)
	}
}

// What a site's dumps hold goes with the site.
func TestDeleteTakesTheDumpsAlong(t *testing.T) {
	st, site := dbSite(t)
	put(t, filepath.Join(st.root, "db-dumps", site.ViewID), map[string]string{"db.mysql.sql": "d"})
	if err := st.Delete(site); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"db-dumps", "db-restore"} {
		if _, err := os.Lstat(filepath.Join(st.root, d, site.ViewID)); !os.IsNotExist(err) {
			t.Errorf("%s/<site> is still there: %v", d, err)
		}
	}
}

// A restore's dumps come with its files, in one commit: what waited before
// belongs to files that are gone.
func TestReplaceBringsItsDumpsAlong(t *testing.T) {
	st, site := dbSite(t)
	pending := filepath.Join(st.root, "db-restore", site.ViewID)
	put(t, pending, map[string]string{"old.mysql.sql": "of the files before", "db.new/ibdata1": "half built"})
	put(t, filepath.Join(site.Dir(), ".replace-db-db"), map[string]string{"target": "files/data\n", "old/ibdata1": "set aside"})
	rep, err := st.BeginReplace(site)
	if err != nil {
		t.Fatal(err)
	}
	defer rep.Abort()
	if err := rep.SaveFile("data/ibdata1", strings.NewReader("restored")); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"../x.mysql.sql", "db.mysql.none-timeout", "db.sql", ""} {
		if err := rep.SaveDump(bad, strings.NewReader("x")); !errors.Is(err, ErrBadPath) {
			t.Errorf("SaveDump(%q) = %v", bad, err)
		}
	}
	if err := rep.SaveDump("db.mysql.sql", strings.NewReader("restored dump")); err != nil {
		t.Fatal(err)
	}
	if got := treeOf(t, pending); !strings.Contains(got, "db.mysql.sql=the dump") {
		t.Errorf("before the commit: %q", got)
	}
	if err := rep.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := treeOf(t, pending); got != "db.mysql.sql=restored dump" {
		t.Errorf("waiting after the commit: %q", got)
	}
	if got := treeOf(t, site.Dir()); strings.Contains(got, "set aside") || !strings.Contains(got, "files/data/ibdata1=restored") {
		t.Errorf("the site holds %q", got)
	}
	if left, _ := filepath.Glob(filepath.Join(st.root, "tmp", "*")); len(left) != 0 {
		t.Errorf("left below tmp/: %v", left)
	}
	if got, err := st.PendingDatabases(site); err != nil || len(got) != 1 || time.Since(got[0].At) > time.Minute {
		t.Errorf("pending = %+v, %v", got, err)
	}
}

func TestUploadsAndTheWaitingDump(t *testing.T) {
	st, site := dbSite(t)
	waits := func() bool {
		got, err := st.PendingDatabases(site)
		if err != nil {
			t.Fatal(err)
		}
		return len(got) == 1
	}
	rep, err := st.BeginReplace(site)
	if err != nil {
		t.Fatal(err)
	}
	if err := rep.SaveDump("db.mysql.sql", strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
	rep.Abort()
	if left, _ := filepath.Glob(filepath.Join(st.root, "tmp", "*")); len(left) != 0 || !waits() {
		t.Errorf("after an abort: %v, waits %v", left, waits())
	}
	// An upload that adds files changes nothing about the database.
	if rep, err = st.BeginMerge(site); err != nil {
		t.Fatal(err)
	}
	if err := rep.SaveDump("db.mysql.sql", strings.NewReader("x")); err == nil {
		t.Error("an upload that adds files took a dump")
	}
	if err := rep.SaveFile("app.js", strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
	if err := rep.Commit(); err != nil || !waits() {
		t.Errorf("after an added file: %v, waits %v", err, waits())
	}
	// One that replaces everything replaces the database.
	if rep, err = st.BeginReplace(site); err != nil {
		t.Fatal(err)
	}
	if err := rep.SaveFile("app.js", strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
	if err := rep.Commit(); err != nil || waits() {
		t.Errorf("after a replace: %v, waits %v", err, waits())
	}
	put(t, filepath.Join(st.root, "db-restore", site.ViewID), map[string]string{"db.mysql.sql": "again"})
	if err := st.ClearFiles(site); err != nil || waits() {
		t.Errorf("after clearing the files: %v, waits %v", err, waits())
	}
}

func TestPruneDatabaseDumps(t *testing.T) {
	st, site := dbSite(t)
	other, _, err := st.Create()
	if err != nil {
		t.Fatal(err)
	}
	gone := "gonegonegonegonegonegonego"
	put(t, st.root, map[string]string{
		"db-restore/" + other.ViewID + "/db.mysql.sql": "of a site that runs no containers now",
		"db-restore/" + gone + "/db.mysql.sql":         "of no site",
		"db-dumps/" + site.ViewID + "/db.mysql.sql":    "a backup's",
		"tmp/db-1/a": "a dump that never ended", "tmp/zip-1": "somebody else's",
	})
	put(t, filepath.Join(other.Dir(), ".replace-db-db"), map[string]string{"target": "files/data\n", "old/ibdata1": "set aside"})
	exists := func(rel string) bool {
		_, err := os.Lstat(filepath.Join(st.root, filepath.FromSlash(rel)))
		return err == nil
	}
	now := time.Now()
	if err := st.PruneDatabaseDumps(now); err != nil {
		t.Fatal(err)
	}
	for rel, want := range map[string]bool{
		"db-restore/" + site.ViewID + "/db.mysql.sql": true,
		"db-restore/" + other.ViewID:                  false,
		"db-restore/" + gone:                          false,
		"db-dumps/" + site.ViewID + "/db.mysql.sql":   true, // a backup may read it
		"tmp/db-1/a": true,
		"tmp/zip-1":  true,
	} {
		if exists(rel) != want {
			t.Errorf("%s: there %v, want %v", rel, !want, want)
		}
	}
	if got := treeOf(t, other.Dir()); !strings.Contains(got, "files/data/ibdata1=set aside") {
		t.Errorf("what a swap set aside did not come back: %q", got)
	}
	if err := st.PruneDatabaseDumps(now.Add(25 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if exists("db-dumps") || exists("tmp/db-1") || !exists("tmp/zip-1") || !exists("db-restore/"+site.ViewID+"/db.mysql.sql") {
		t.Errorf("a day later: db-dumps %v, tmp/db-1 %v, tmp/zip-1 %v, waiting %v", exists("db-dumps"), exists("tmp/db-1"), exists("tmp/zip-1"), exists("db-restore/"+site.ViewID+"/db.mysql.sql"))
	}
}

// A project's containers run as Sitebin's own user and can take a folder's
// permissions away. That must not keep the rebuilt database out, nor leave
// anything a later replace of the site trips over.
func TestSwapDatabaseFolderPastLockedFolders(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a user whom permissions stop")
	}
	st, site := dbSite(t)
	data := filepath.Join(site.FilesDir(), "data")
	lock := func(paths ...string) {
		t.Helper()
		for _, p := range paths {
			if err := os.Chmod(p, 0); err != nil {
				t.Fatal(err)
			}
		}
	}
	put(t, data, map[string]string{"deep/er/t.ibd": "rows"})
	lock(filepath.Join(data, "server-key.pem"), filepath.Join(data, "deep/er"), filepath.Join(data, "deep"), data)
	rel, err := st.NewDatabaseFolder(site, "db", mysqlFolder)
	if err != nil {
		t.Fatal(err)
	}
	// The import runs what the dump says, so the same goes for its folder.
	built := filepath.Join(st.root, filepath.FromSlash(rel))
	put(t, built, map[string]string{"ibdata1": "rebuilt", "server-key.pem": "its own", "auto.cnf/x/y": "no file"})
	lock(filepath.Join(built, "auto.cnf/x"), filepath.Join(built, "auto.cnf"), built)
	if err := st.SwapDatabaseFolder(site, "db", mysqlFolder); err != nil {
		t.Fatal(err)
	}
	if got, want := treeOf(t, data), "ibdata1=rebuilt mysqld-auto.cnf=persisted server-key.pem=its own"; got != want {
		t.Errorf("the data folder holds %q, want %q", got, want)
	}
	if _, err := os.Lstat(filepath.Join(site.Dir(), ".replace-db-db")); !os.IsNotExist(err) {
		t.Errorf("the old folder is still there: %v", err)
	}

	// What an interrupted swap set aside goes with the content it belongs to.
	aside := filepath.Join(site.Dir(), ".replace-db-db", "old", "deep")
	put(t, aside, map[string]string{"t.ibd": "rows"})
	lock(aside)
	rep, err := st.BeginReplace(site)
	if err != nil {
		t.Fatal(err)
	}
	if err := rep.SaveFile("a.txt", strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
	if err := rep.Commit(); err != nil {
		t.Errorf("a replace: %v", err)
	}
	if _, err := os.Lstat(filepath.Dir(filepath.Dir(aside))); !os.IsNotExist(err) {
		t.Errorf("what was set aside is still there: %v", err)
	}
}

// A dump that the database overtook goes out of use, and stays for a while: it
// may hold what that database lost.
func TestSetAsideDatabaseKeepsTheDump(t *testing.T) {
	setup := func(t *testing.T) (*Store, *Site, string) {
		st, site := dbSite(t)
		pending := filepath.Join(st.root, "db-restore", site.ViewID)
		put(t, pending, map[string]string{"db.mysql.sql": "the dump", "pg.postgres.sql": "another", "db.new/ibdata1": "half"})
		record(t, st)
		return st, site, pending
	}
	t.Run("in use no more", func(t *testing.T) {
		st, site, pending := setup(t)
		kept, err := st.SetAsideDatabase(site, "db", "it is older")
		if err != nil {
			t.Fatal(err)
		}
		dir, name := path.Split(kept)
		if at, ok := dbdump.ParseUnused(name); !ok || time.Since(at).Abs() > time.Minute || dir != "db-restore/"+site.ViewID+"/" {
			t.Errorf("kept in %q", kept)
		}
		all := "db.mysql.note=it is older " + name + "=the dump pg.postgres.sql=another"
		if got := treeOf(t, pending); got != all {
			t.Errorf("beside the site: %q", got)
		}
		got, err := st.PendingDatabases(site)
		if err != nil || len(got) != 2 {
			t.Fatalf("pending = %+v, %v", got, err)
		}
		for _, p := range got {
			if want := map[string]string{"db": "it is older"}[p.Service]; p.Note != want || (p.Path == "") != (want != "") {
				t.Errorf("pending = %+v", p)
			}
		}
		// Nothing that ends the wait of the others takes it along.
		if err := errors.Join(st.ForgetDatabaseNotes(site), st.GiveUpDatabase(site, "pg", "y"), st.ForgetDatabaseNotes(site), st.GiveUpDatabase(site, "db", "x")); err != nil {
			t.Fatal(err)
		}
		if got := treeOf(t, pending); got != name+"=the dump" {
			t.Errorf("after the notes were said: %q", got)
		}
		// Nothing is left to set aside.
		if kept, err := st.SetAsideDatabase(site, "db", "z"); kept != "" || err != nil {
			t.Errorf("a second time: %q, %v", kept, err)
		}
		if got := treeOf(t, pending); got != name+"=the dump" {
			t.Errorf("after a second time: %q", got)
		}
	})
	t.Run("the note cannot be written", func(t *testing.T) {
		st, site, pending := setup(t)
		put(t, pending, map[string]string{"db.mysql.note.partial/x": "in the way"})
		before := treeOf(t, pending)
		if kept, err := st.SetAsideDatabase(site, "db", "it is older"); err == nil || kept != "" {
			t.Errorf("SetAsideDatabase = %q, %v", kept, err)
		}
		if got := treeOf(t, pending); got != before { // the next try says it
			t.Errorf("beside the site: %q, before %q", got, before)
		}
	})
	t.Run("for 30 days", func(t *testing.T) {
		st, site, pending := setup(t)
		if err := st.GiveUpDatabase(site, "pg", "y"); err != nil {
			t.Fatal(err)
		}
		if _, err := st.SetAsideDatabase(site, "db", "it is older"); err != nil {
			t.Fatal(err)
		}
		if err := st.ForgetDatabaseNotes(site); err != nil {
			t.Fatal(err)
		}
		// Its own time is the restore's, or older; that of the name counts.
		kept := treeOf(t, pending)
		name, _, _ := strings.Cut(kept, "=")
		old := time.Now().Add(-1000 * time.Hour)
		if err := os.Chtimes(filepath.Join(pending, name), old, old); err != nil {
			t.Fatal(err)
		}
		locked := func(on bool) {
			if err := st.Update(site, func(m *Meta) error {
				if m.Locked = nil; on {
					m.Locked = &SiteLock{At: time.Now()}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		const day = 24 * time.Hour
		for _, c := range []struct {
			after  time.Duration
			locked bool
			want   string
		}{{0, false, kept}, {29 * day, false, kept}, {31 * day, true, kept}, {31 * day, false, ""}} {
			locked(c.locked)
			if err := st.PruneDatabaseDumps(time.Now().Add(c.after)); err != nil {
				t.Fatal(err)
			}
			if got := treeOf(t, pending); got != c.want {
				t.Errorf("after %v, locked %v: %q, want %q", c.after, c.locked, got, c.want)
			}
		}
		if _, err := os.Lstat(pending); !os.IsNotExist(err) {
			t.Errorf("the empty folder stays: %v", err)
		}
	})
	// It may be the only copy of what the backup held, whatever becomes of the
	// site's files. What waited beside it belongs to the files that are gone.
	t.Run("also when the files are replaced", func(t *testing.T) {
		replace := func(dumps map[string]string) func(*Store, *Site) error {
			return func(st *Store, site *Site) error {
				rep, err := st.BeginReplace(site)
				if err != nil {
					return err
				}
				errs := []error{rep.SaveFile("a.txt", strings.NewReader("x"))}
				for name, body := range dumps {
					errs = append(errs, rep.SaveDump(name, strings.NewReader(body)))
				}
				return errors.Join(append(errs, rep.Commit())...)
			}
		}
		for name, c := range map[string]struct {
			replace func(*Store, *Site) error
			want    string
		}{
			"by an upload":       {replace(nil), ""},
			"by another restore": {replace(map[string]string{"db.mysql.sql": "newer", "pg.postgres.sql": "newer, too"}), "db.mysql.sql=newer pg.postgres.sql=newer, too"},
			"by nothing":         {func(st *Store, site *Site) error { return st.ClearFiles(site) }, ""},
			"by a restore that ends halfway": {func(st *Store, site *Site) error {
				defer func(f func(string, string) error) { commitRename = f }(commitRename)
				commitRename = func(from, to string) error {
					if filepath.Dir(to) == site.ContentDir() {
						return errors.New("disk")
					}
					return os.Rename(from, to)
				}
				if err := replace(map[string]string{"db.mysql.sql": "newer"})(st, site); err == nil {
					return errors.New("the restore did not fail")
				}
				return nil
			}, ""},
		} {
			st, site, pending := setup(t)
			kept, err := st.SetAsideDatabase(site, "db", "it is older")
			if err != nil {
				t.Fatal(err)
			}
			if err := c.replace(st, site); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if got, want := treeOf(t, pending), strings.TrimSpace(path.Base(kept)+"=the dump "+c.want); sorted(got) != sorted(want) {
				t.Errorf("replaced %s: %q, want %q", name, got, want)
			}
		}
	})
}

// Each restore that a project overtakes sets another dump aside, and nothing
// counts them for the account. So only the newest two of a database stay.
func TestOnlyTheNewestTwoUnusedDumpsStay(t *testing.T) {
	const day = 24 * time.Hour
	now := time.Now()
	unused := func(service, kind string, age time.Duration) string {
		return dbdump.Entry{Service: service, Kind: kind}.UnusedName(now.Add(-age))
	}
	setup := func(t *testing.T, files map[string]string) (st *Store, site *Site, pending string) {
		st, site = dbSite(t)
		pending = filepath.Join(st.root, "db-restore", site.ViewID)
		if err := os.Remove(filepath.Join(pending, "db.mysql.sql")); err != nil {
			t.Fatal(err)
		}
		put(t, pending, files)
		record(t, st)
		return st, site, pending
	}
	logged := func(t *testing.T) *strings.Builder {
		var b strings.Builder
		old := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&b, nil)))
		t.Cleanup(func() { slog.SetDefault(old) })
		return &b
	}
	// bodies are the dumps set aside, by what is in them.
	bodies := func(t *testing.T, pending string) string {
		t.Helper()
		var out []string
		for _, f := range strings.Fields(treeOf(t, pending)) {
			name, body, _ := strings.Cut(f, "=")
			if _, ok := dbdump.ParseUnused(name); ok {
				out = append(out, body)
			}
		}
		slices.Sort(out)
		return strings.Join(out, " ")
	}
	setAside := func(t *testing.T, st *Store, site *Site, pending, service, body string) string {
		t.Helper()
		put(t, pending, map[string]string{service + ".mysql.sql": body})
		kept, err := st.SetAsideDatabase(site, service, "it is older")
		if err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(filepath.Join(st.root, filepath.FromSlash(kept))); err != nil || string(b) != body {
			t.Errorf("the dump just set aside: %q, %v", b, err)
		}
		return kept
	}

	t.Run("restores in a row", func(t *testing.T) {
		st, site, pending := setup(t, nil)
		log := logged(t)
		first := ""
		for i, want := range []string{"r1", "r1 r2", "r2 r3", "r3 r4"} {
			kept := setAside(t, st, site, pending, "db", fmt.Sprintf("r%d", i+1))
			if got := bodies(t, pending); got != want {
				t.Errorf("after restore %d: %q, want %q", i+1, got, want)
			}
			if i == 0 {
				first = path.Base(kept)
			}
		}
		lines := strings.Split(strings.TrimSpace(log.String()), "\n")
		at, _ := dbdump.ParseUnused(first)
		if len(lines) != 2 || !strings.Contains(lines[0], "site="+site.ViewID+" service=db set_aside="+at.UTC().Format(time.RFC3339)) {
			t.Errorf("logged:\n%s", log)
		}
	})
	t.Run("each database has its own two", func(t *testing.T) {
		st, site, pending := setup(t, map[string]string{
			unused("db", "mysql", 3*day): "db3", unused("db", "mysql", 2*day): "db2",
			unused("db2", "mysql", 9*day): "two9", unused("db2", "mysql", 8*day): "two8",
			"pg.postgres.sql": "waits",
		})
		setAside(t, st, site, pending, "db", "db1")
		if got := bodies(t, pending); got != "db1 db2 two8 two9" {
			t.Errorf("set aside: %q", got)
		}
		if got := treeOf(t, pending); !strings.Contains(got, "pg.postgres.sql=waits") {
			t.Errorf("a dump that waits is gone: %q", got)
		}
	})
	// Another kind of database under the same name is still that service's.
	t.Run("whatever kind it is", func(t *testing.T) {
		st, site, pending := setup(t, map[string]string{unused("db", "postgres", 3*day): "pg3", unused("db", "mysql", 2*day): "db2"})
		setAside(t, st, site, pending, "db", "db1")
		if got := bodies(t, pending); got != "db1 db2" {
			t.Errorf("set aside: %q", got)
		}
	})
	// A clock that was ahead once must not cost the dump of this restore.
	t.Run("never the one just set aside", func(t *testing.T) {
		st, site, pending := setup(t, map[string]string{unused("db", "mysql", -300*day): "ahead300", unused("db", "mysql", -200*day): "ahead200"})
		setAside(t, st, site, pending, "db", "now")
		if got := bodies(t, pending); got != "ahead300 now" {
			t.Errorf("set aside: %q", got)
		}
	})
	crashed := map[string]string{
		unused("db", "mysql", 3*day): "db3", unused("db", "mysql", 2*day): "db2", unused("db", "mysql", day): "db1",
		unused("web", "mysql", 20*day): "web20", "pg.postgres.sql": "waits",
	}
	const settled = "db1 db2 web20"
	t.Run("an end between the rename and the removal", func(t *testing.T) {
		st, site, pending := setup(t, crashed)
		log := logged(t)
		if err := st.PruneDatabaseDumps(now); err != nil {
			t.Fatal(err)
		}
		if got := bodies(t, pending); got != settled {
			t.Errorf("after the sweep: %q", got)
		}
		if got := strings.Count(log.String(), "service=db "); got != 1 {
			t.Errorf("%d lines:\n%s", got, log)
		}
		if got := treeOf(t, pending); !strings.Contains(got, "pg.postgres.sql=waits") {
			t.Errorf("a dump that waits is gone: %q", got)
		}
		st, site, pending = setup(t, crashed)
		setAside(t, st, site, pending, "db", "db0")
		if got := bodies(t, pending); got != "db0 db1 web20" {
			t.Errorf("after the next restore: %q", got)
		}
	})
	t.Run("on a follower that has them", func(t *testing.T) {
		st, _, pending := setup(t, crashed)
		f, err := NewFollower(st.root, "sitebin.example", 1<<30, 1000)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.PruneFollowerDumps(now); err != nil {
			t.Fatal(err)
		}
		if got := bodies(t, pending); got != settled {
			t.Errorf("after the sweep: %q", got)
		}
		if got := treeOf(t, pending); !strings.Contains(got, "pg.postgres.sql=waits") {
			t.Errorf("a dump that waits is gone: %q", got)
		}
	})
	t.Run("but not of a locked site", func(t *testing.T) {
		st, site, pending := setup(t, crashed)
		if err := st.Update(site, func(m *Meta) error { m.Locked = &SiteLock{At: now}; return nil }); err != nil {
			t.Fatal(err)
		}
		if err := st.PruneDatabaseDumps(now); err != nil {
			t.Fatal(err)
		}
		if got := bodies(t, pending); got != "db1 db2 db3 web20" {
			t.Errorf("after the sweep: %q", got)
		}
	})
}

func sorted(tree string) string {
	s := strings.Fields(tree)
	slices.Sort(s)
	return strings.Join(s, " ")
}

// Replication brings a follower no dumps and removes none. The ones it has are
// from its time as the writer, and nothing loads them there.
func TestAFollowerRemovesItsOwnDumps(t *testing.T) {
	const day = 24 * time.Hour
	now := time.Now()
	unused := func(age time.Duration) string {
		return dbdump.Entry{Service: "db", Kind: "mysql"}.UnusedName(now.Add(-age))
	}
	setup := func(t *testing.T) (st *Store, site *Site, pending string) {
		st, site = dbSite(t)
		pending = filepath.Join(st.root, "db-restore", site.ViewID)
		aged := func(files map[string]string, ages map[string]time.Duration) {
			t.Helper()
			put(t, pending, files)
			for name, age := range ages {
				at := now.Add(-age)
				if err := os.Chtimes(filepath.Join(pending, name), at, at); err != nil {
					t.Fatal(err)
				}
			}
		}
		// What the site's settings name is the only consistent copy, and this node
		// can load it once it is the writer again.
		aged(map[string]string{"db.mysql.sql": "waits"}, map[string]time.Duration{"db.mysql.sql": 90 * day})
		record(t, st)
		aged(map[string]string{
			unused(29 * day): "in time", unused(31 * day): "too old",
			"pg.postgres.sql": "of an earlier restore", "pg.new/base": "a rebuild that ended",
		}, map[string]time.Duration{unused(29 * day): 90 * day, "pg.new": 2 * day})
		return st, site, pending
	}
	follow := func(t *testing.T, st *Store) *Store {
		f, err := NewFollower(st.root, "sitebin.example", 1<<30, 1000)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	sweep := func(t *testing.T, f *Store, want error) {
		t.Helper()
		if err := f.PruneFollowerDumps(now); (err == nil) != (want == nil) {
			t.Errorf("the sweep: %v", err)
		}
	}
	const all = 5
	t.Run("after their time", func(t *testing.T) {
		st, site, pending := setup(t)
		put(t, st.root, map[string]string{"db-dumps/" + site.ViewID + "/db.mysql.sql": "a backup's", "tmp/db-1/a": "a restore that was cut"})
		files := treeOf(t, site.Dir())
		old := now.Add(-2 * day)
		if err := errors.Join(os.Chtimes(filepath.Join(st.root, "db-dumps"), old, old), os.Chtimes(filepath.Join(st.root, "tmp", "db-1"), old, old)); err != nil {
			t.Fatal(err)
		}
		sweep(t, follow(t, st), nil)
		if got, want := treeOf(t, pending), unused(29*day)+"=in time db.mysql.sql=waits"; sorted(got) != sorted(want) {
			t.Errorf("%q is left, want %q", got, want)
		}
		if got := treeOf(t, filepath.Join(st.root, "db-dumps")) + treeOf(t, filepath.Join(st.root, "tmp")); got != "" {
			t.Errorf("a backup's and a restore's: %q", got)
		}
		if got := treeOf(t, site.Dir()); got != files {
			t.Errorf("the site's folder has %q", got)
		}
	})
	change := func(t *testing.T, st *Store, site *Site, fn func(*Meta)) {
		t.Helper()
		if err := st.Update(site, func(m *Meta) error { fn(m); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	for name, c := range map[string]struct {
		before func(t *testing.T, st *Store, site *Site)
		left   int
		err    error
	}{
		"of a site that is gone": {func(t *testing.T, st *Store, site *Site) {
			if err := errors.Join(os.Remove(filepath.Join(st.editIndexDir(), site.EditID)), os.RemoveAll(site.Dir())); err != nil {
				t.Fatal(err)
			}
		}, 0, nil},
		"of a site that runs no containers now": {func(t *testing.T, st *Store, site *Site) {
			change(t, st, site, func(m *Meta) { m.Mode = ModeViewer })
			put(t, site.Dir(), map[string]string{".replace-db-db/old/ibdata1": "the writer's business"})
		}, 0, nil},
		"but not of a locked one": {func(t *testing.T, st *Store, site *Site) {
			change(t, st, site, func(m *Meta) { m.Locked = &SiteLock{At: now} })
		}, all, nil},
		"nor of one that cannot be read": {func(t *testing.T, st *Store, site *Site) {
			put(t, site.Dir(), map[string]string{"meta.json": "{"})
		}, all, errors.New("not known")},
		"nor of one whose folder is missing beside others": {func(t *testing.T, st *Store, site *Site) {
			if _, _, err := st.Create(); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(site.Dir()); err != nil {
				t.Fatal(err)
			}
		}, all, errors.New("not known")},
		"nor without the folder of all sites": {func(t *testing.T, st *Store, site *Site) {
			if err := os.RemoveAll(st.sitesDir()); err != nil {
				t.Fatal(err)
			}
		}, all, errors.New("not known")},
	} {
		t.Run(name, func(t *testing.T) {
			st, site, pending := setup(t)
			c.before(t, st, site)
			swap := treeOf(t, filepath.Join(site.Dir(), ".replace-db-db"))
			sweep(t, follow(t, st), c.err)
			entries, _ := os.ReadDir(pending)
			if len(entries) != c.left {
				t.Errorf("%d entries are left, want %d", len(entries), c.left)
			}
			if got := treeOf(t, filepath.Join(site.Dir(), ".replace-db-db")); got != swap {
				t.Errorf("the site's folder: %q, want %q", got, swap)
			}
		})
	}
	t.Run("and the writer's are the cleanup's", func(t *testing.T) {
		st, _, pending := setup(t)
		sweep(t, st, nil)
		if entries, err := os.ReadDir(pending); err != nil || len(entries) != all {
			t.Errorf("%d entries, %v", len(entries), err)
		}
	})
}

// A dump that is given up leaves a note in its place, until the site's state
// says it.
func TestGiveUpDatabaseLeavesANote(t *testing.T) {
	st, site := dbSite(t)
	pending := filepath.Join(st.root, "db-restore", site.ViewID)
	put(t, pending, map[string]string{"pg.postgres.sql": "another", "db.new/ibdata1": "half"})
	record(t, st)
	if err := st.GiveUpDatabase(site, "db", "it did not fit"); err != nil {
		t.Fatal(err)
	}
	if got := treeOf(t, pending); got != "db.mysql.note=it did not fit pg.postgres.sql=another" {
		t.Errorf("beside the site: %q", got)
	}
	// Sitebin ended before the dump was gone: the note counts all the same.
	put(t, pending, map[string]string{"db.mysql.sql": "the dump"})
	got, err := st.PendingDatabases(site)
	if err != nil || len(got) != 2 {
		t.Fatalf("pending = %+v, %v", got, err)
	}
	for _, p := range got {
		if want := map[string]string{"db": "it did not fit"}[p.Service]; p.Note != want || (p.Path == "") != (want != "") || p.At.IsZero() {
			t.Errorf("pending = %+v", p)
		}
	}
	if err := st.ForgetDatabaseNotes(site); err != nil {
		t.Fatal(err)
	}
	if got := treeOf(t, pending); got != "pg.postgres.sql=another" {
		t.Errorf("after the notes were said: %q", got)
	}
	// What was no dump leaves none.
	if err := st.GiveUpDatabase(site, "web", "x"); err != nil {
		t.Fatal(err)
	}
	if err := st.GiveUpDatabase(site, "pg", "y"); err != nil {
		t.Fatal(err)
	}
	if err := st.ForgetDatabaseNotes(site); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(pending); !os.IsNotExist(err) {
		t.Errorf("the empty folder stays: %v", err)
	}
	if err := st.ForgetDatabaseNotes(site); err != nil {
		t.Errorf("nothing to forget: %v", err)
	}
}

// The runtime loads no dump that is older than the project's last start. One
// that was still being read when the project started is of the commit.
func TestReplaceDatesItsDumps(t *testing.T) {
	st, site := dbSite(t)
	rep, err := st.BeginReplace(site)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(
		rep.SaveFile("data/ibdata1", strings.NewReader("restored")),
		rep.SaveDump("db.mysql.sql", strings.NewReader("restored dump"))); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	started := time.Now()
	time.Sleep(50 * time.Millisecond)
	if err := rep.Commit(); err != nil {
		t.Fatal(err)
	}
	p, err := st.PendingDatabases(site)
	if err != nil || len(p) != 1 {
		t.Fatalf("pending = %+v, %v", p, err)
	}
	if !p[0].At.After(started) {
		t.Errorf("the dump is from %v, before the start at %v", p[0].At, started)
	}
}

// A folder a swap set aside may be the last copy of the database. It is
// removed only when the rebuilt one has surely taken its place.
func TestAnUncertainSwapRemovesNothing(t *testing.T) {
	for name, c := range map[string]struct {
		note string
		live bool
	}{
		"an empty note":                   {note: ""},
		"a note cut short":                {note: "files/da"},
		"a note that names no folder":     {note: "\x00\x00\x00\n"},
		"a note that names another place": {note: "files/../meta.json\n"},
		"something else is in its place":  {note: "files/data\n", live: true},
	} {
		t.Run(name, func(t *testing.T) {
			st, site := dbSite(t)
			data, swap := filepath.Join(site.FilesDir(), "data"), filepath.Join(site.Dir(), ".replace-db-db")
			put(t, swap, map[string]string{"target": c.note, "new/ibdata1": "rebuilt"})
			if err := os.Rename(data, filepath.Join(swap, "old")); err != nil {
				t.Fatal(err)
			}
			if c.live {
				put(t, data, map[string]string{"upload.txt": "x"})
			}
			before := treeOf(t, site.Dir())
			if _, err := st.NewDatabaseFolder(site, "db", mysqlFolder); err == nil {
				t.Error("NewDatabaseFolder went on")
			}
			if err := st.GiveUpDatabase(site, "db", "why"); err == nil {
				t.Error("GiveUpDatabase went on")
			}
			if kept, err := st.SetAsideDatabase(site, "db", "why"); err == nil || kept != "" {
				t.Errorf("SetAsideDatabase went on: %q", kept)
			}
			if got := treeOf(t, site.Dir()); got != before {
				t.Errorf("the site holds %q, before %q", got, before)
			}
		})
	}
	t.Run("nothing was set aside yet", func(t *testing.T) {
		st, site := dbSite(t)
		swap := filepath.Join(site.Dir(), ".replace-db-db")
		put(t, swap, map[string]string{"target": "", "new/ibdata1": "rebuilt"})
		if _, err := st.NewDatabaseFolder(site, "db", mysqlFolder); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(swap); !os.IsNotExist(err) {
			t.Errorf("the swap's folder is still there: %v", err)
		}
	})
}

// A locked site is held as evidence: nothing in it changes, nor in what
// belongs to it.
func TestALockedSitesDatabasesStay(t *testing.T) {
	st, site := dbSite(t)
	pending := filepath.Join(st.root, "db-restore", site.ViewID)
	put(t, pending, map[string]string{"pg.postgres.note": "n"})
	put(t, filepath.Join(site.Dir(), ".replace-db-db"), map[string]string{"target": "files/x\n", "old/ibdata1": "set aside"})
	if err := st.Update(site, func(m *Meta) error { m.Locked = &SiteLock{At: time.Now()}; return nil }); err != nil {
		t.Fatal(err)
	}
	before := treeOf(t, site.Dir()) + treeOf(t, pending)
	for name, change := range map[string]func() error{
		"NewDatabaseFolder":   func() error { _, err := st.NewDatabaseFolder(site, "db", mysqlFolder); return err },
		"SwapDatabaseFolder":  func() error { return st.SwapDatabaseFolder(site, "db", mysqlFolder) },
		"GiveUpDatabase":      func() error { return st.GiveUpDatabase(site, "db", "x") },
		"SetAsideDatabase":    func() error { _, err := st.SetAsideDatabase(site, "db", "x"); return err },
		"ForgetDatabaseNotes": func() error { return st.ForgetDatabaseNotes(site) },
	} {
		if err := change(); !errors.Is(err, ErrLocked) {
			t.Errorf("%s: %v, want ErrLocked", name, err)
		}
	}
	// The sweep removes what waits for a site that runs no containers.
	b, err := os.ReadFile(filepath.Join(site.Dir(), "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	viewer := strings.Replace(string(b), `"mode": "container"`, `"mode": "viewer"`, 1)
	if viewer == string(b) {
		t.Fatal("meta.json names no container mode")
	}
	if err := os.WriteFile(filepath.Join(site.Dir(), "meta.json"), []byte(viewer), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.PruneDatabaseDumps(time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := strings.Replace(treeOf(t, site.Dir())+treeOf(t, pending), `"mode": "viewer"`, `"mode": "container"`, 1); got != before {
		t.Errorf("the site holds\n%s\nbefore\n%s", got, before)
	}
}

// A replacement that ends halfway leaves files of two states: the dump that
// waited belongs to neither, and the project's next start says that the
// database has none.
func TestAReplaceThatFailsLeavesNoDump(t *testing.T) {
	for name, dump := range map[string]string{"a restore": "restored dump", "an upload without a dump": ""} {
		t.Run(name, func(t *testing.T) {
			st, site := dbSite(t)
			rep, err := st.BeginReplace(site)
			if err != nil {
				t.Fatal(err)
			}
			if err := rep.SaveFile("data/ibdata1", strings.NewReader("restored")); err != nil {
				t.Fatal(err)
			}
			if dump != "" {
				if err := rep.SaveDump("db.mysql.sql", strings.NewReader(dump)); err != nil {
					t.Fatal(err)
				}
			}
			defer func(f func(string, string) error) { commitRename = f }(commitRename)
			commitRename = func(from, to string) error {
				if filepath.Dir(to) == site.ContentDir() {
					return errors.New("disk")
				}
				return os.Rename(from, to)
			}
			if err := rep.Commit(); err == nil {
				t.Fatal("the commit did not fail")
			}
			if got, err := st.PendingDatabases(site); err != nil || len(got) != 1 || got[0].Path != "" || got[0].Note == "" {
				t.Errorf("waiting for the rest of the files: %+v, %v; want a note and no dump", got, err)
			}
		})
	}
}

// A restore's dump is on the disk before it waits: the swap of the files that
// goes with it is not undone by a power loss either.
func TestARestoredDumpIsOnTheDiskBeforeItWaits(t *testing.T) {
	t.Run("alone", func(t *testing.T) { restoredDumpIsOnTheDisk(t, "", "db-restore (waiting), . (waiting)") })
	t.Run("beside one that was set aside", func(t *testing.T) {
		kept := dbdump.Entry{Service: "db", Kind: "mysql"}.UnusedName(time.Now())
		restoredDumpIsOnTheDisk(t, kept, "the site's (waiting), db-restore (waiting), . (waiting)")
	})
}

func restoredDumpIsOnTheDisk(t *testing.T, kept, want string) {
	st, site := dbSite(t)
	pending := filepath.Join(st.root, "db-restore", site.ViewID)
	if err := os.RemoveAll(filepath.Dir(pending)); err != nil {
		t.Fatal(err)
	}
	if kept != "" {
		put(t, pending, map[string]string{kept: "set aside"})
	}
	var got []string
	defer func(f func(string) error) { dbdump.Sync = f }(dbdump.Sync)
	dbdump.Sync = func(p string) error {
		rel, _ := filepath.Rel(st.root, p)
		rel = filepath.ToSlash(rel)
		if strings.HasPrefix(rel, "tmp/db-") {
			if rel = "its folder"; strings.HasSuffix(p, ".sql") {
				rel = "dump"
			}
		} else if p == pending {
			rel = "the site's"
		}
		if _, err := os.Stat(filepath.Join(pending, "db.mysql.sql")); err == nil {
			rel += " (waiting)"
		}
		got = append(got, rel)
		return nil
	}
	rep, err := st.BeginReplace(site)
	if err != nil {
		t.Fatal(err)
	}
	defer rep.Abort()
	if err := rep.SaveDump("db.mysql.sql", strings.NewReader("restored dump")); err != nil {
		t.Fatal(err)
	}
	if err := rep.Commit(); err != nil {
		t.Fatal(err)
	}
	// Once with its bytes, outside the site's lock, and once with its time.
	if s := strings.Join(got, ", "); s != "dump, dump, its folder, "+want {
		t.Errorf("synced: %s", s)
	}
}

// A rebuild that ended without a swap leaves a folder as large as the
// database. The next start would remove it, but a stopped project has none.
func TestPruneDatabaseDumpsTakesTheFolderOfARebuildThatEnded(t *testing.T) {
	st, site := dbSite(t)
	pending := filepath.Join(st.root, "db-restore", site.ViewID)
	put(t, pending, map[string]string{"db.mysql.sql": "waits", "db.new/ibdata1": "half built", "db2.new/ibdata1": "being built", "db.note.new": "a file"})
	old := time.Now().Add(-30 * time.Hour)
	for _, n := range []string{"db.new", "db.note.new", "db.mysql.sql"} {
		if err := os.Chtimes(filepath.Join(pending, n), old, old); err != nil {
			t.Fatal(err)
		}
	}
	record(t, st)
	locked := func(on bool) {
		if err := st.Update(site, func(m *Meta) error {
			if m.Locked = nil; on {
				m.Locked = &SiteLock{At: time.Now()}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	names := func() string {
		var out []string
		entries, _ := os.ReadDir(pending)
		for _, e := range entries {
			out = append(out, e.Name())
		}
		return strings.Join(out, " ")
	}
	for _, c := range []struct {
		locked bool
		want   string
	}{{true, "db.mysql.sql db.new db.note.new db2.new"}, {false, "db.mysql.sql db.note.new db2.new"}} {
		locked(c.locked)
		if err := st.PruneDatabaseDumps(time.Now()); err != nil {
			t.Fatal(err)
		}
		if got := names(); got != c.want {
			t.Errorf("locked %v: there is %q, want %q", c.locked, got, c.want)
		}
	}
}

// The database's folder is opened for the rebuild where the project closed
// it. When nothing takes its place, it is closed again.
func TestAFolderOpenedForARebuildIsClosedAgain(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a user whom permissions stop")
	}
	f := DatabaseFolder{Folder: "pg", Sub: "18/docker"}
	setup := func(t *testing.T) (*Store, *Site, func() string) {
		st, site := dbSite(t)
		put(t, filepath.Join(site.FilesDir(), "pg", "18"), map[string]string{"docker/PG_VERSION": "18", "other/x": "x"})
		dirs := []string{"pg/18/docker", "pg/18/other", "pg/18", "pg"}
		for i, d := range dirs {
			if err := os.Chmod(filepath.Join(site.FilesDir(), d), os.FileMode(0o050+i)); err != nil {
				t.Fatal(err)
			}
		}
		t.Cleanup(func() {
			for i := range dirs {
				os.Chmod(filepath.Join(site.FilesDir(), dirs[len(dirs)-1-i]), 0o700)
			}
		})
		// modes looks at each folder's permissions through its parent's.
		return st, site, func() string {
			var out []string
			for i := range dirs {
				p := filepath.Join(site.FilesDir(), dirs[len(dirs)-1-i])
				fi, err := os.Lstat(p)
				if err != nil {
					out = append(out, "?")
					continue
				}
				out = append(out, fmt.Sprintf("%03o", fi.Mode().Perm()))
				defer os.Chmod(p, fi.Mode().Perm())
				os.Chmod(p, 0o700)
			}
			return strings.Join(out, " ")
		}
	}
	const closed = "053 052 051 050"
	t.Run("given up", func(t *testing.T) {
		st, site, modes := setup(t)
		if got := modes(); got != closed {
			t.Fatalf("before: %s", got)
		}
		for range 2 { // the second is another try
			if _, err := st.NewDatabaseFolder(site, "db", f); err != nil {
				t.Fatal(err)
			}
		}
		if got := modes(); got != "753 752 051 750" {
			t.Errorf("while it is rebuilt: %s", got)
		}
		if err := st.GiveUpDatabase(site, "db", "it did not fit"); err != nil {
			t.Fatal(err)
		}
		if got := modes(); got != closed {
			t.Errorf("given up: %s, want %s", got, closed)
		}
	})
	t.Run("swapped", func(t *testing.T) {
		st, site, modes := setup(t)
		rel, err := st.NewDatabaseFolder(site, "db", f)
		if err != nil {
			t.Fatal(err)
		}
		put(t, filepath.Join(st.root, filepath.FromSlash(rel)), map[string]string{"PG_VERSION": "rebuilt"})
		if err := st.SwapDatabaseFolder(site, "db", f); err != nil {
			t.Fatal(err)
		}
		// The rebuilt folder is the server's own; those above are as before.
		if got := modes(); got != "053 052 051 700" {
			t.Errorf("swapped: %s", got)
		}
	})
	t.Run("with a setgid and a sticky bit", func(t *testing.T) {
		st, site, _ := setup(t)
		pg := filepath.Join(site.FilesDir(), "pg")
		const was = fs.ModeSetgid | fs.ModeSticky | 0o050
		if err := os.Chmod(pg, was); err != nil {
			t.Fatal(err)
		}
		bits := func() fs.FileMode {
			fi, err := os.Lstat(pg)
			if err != nil {
				t.Fatal(err)
			}
			return fi.Mode() &^ fs.ModeDir
		}
		if _, err := st.NewDatabaseFolder(site, "db", f); err != nil {
			t.Fatal(err)
		}
		if got := bits(); got != was|0o700 {
			t.Errorf("while it is rebuilt: %v, want %v", got, was|0o700)
		}
		if err := st.GiveUpDatabase(site, "db", "it did not fit"); err != nil {
			t.Fatal(err)
		}
		if got := bits(); got != was {
			t.Errorf("given up: %v, want %v", got, was)
		}
	})
	t.Run("something else took its place", func(t *testing.T) {
		st, site, _ := setup(t)
		if _, err := st.NewDatabaseFolder(site, "db", f); err != nil {
			t.Fatal(err)
		}
		pg := filepath.Join(site.FilesDir(), "pg")
		if err := errors.Join(os.Rename(pg, pg+"-old"), os.Mkdir(pg, 0o755)); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(pg+"-old/18/other", 0o700)
		if err := st.GiveUpDatabase(site, "db", "it did not fit"); err != nil {
			t.Fatal(err)
		}
		if fi, err := os.Lstat(pg); err != nil || fi.Mode().Perm() != 0o755 {
			t.Errorf("the new folder: %v %v", fi, err)
		}
	})
}
