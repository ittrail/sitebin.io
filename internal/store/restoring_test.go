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
)

// named are the databases the site's meta.json says a dump waits for.
func named(t *testing.T, site *Site) map[string]time.Time {
	t.Helper()
	m, err := readMeta(site.dir)
	if err != nil {
		t.Fatal(err)
	}
	if m.Container == nil {
		return nil
	}
	return m.Container.Restoring
}

// restoreWith replaces the site's content and brings a dump of db along.
func restoreWith(t *testing.T, st *Store, site *Site, dump string) {
	t.Helper()
	rep, err := st.BeginReplace(site)
	if err != nil {
		t.Fatal(err)
	}
	defer rep.Abort()
	if err := errors.Join(rep.SaveFile("app.js", strings.NewReader("x")), rep.SaveDump("db.mysql.sql", strings.NewReader(dump))); err != nil {
		t.Fatal(err)
	}
	if err := rep.Commit(); err != nil {
		t.Fatal(err)
	}
}

// The site's settings go to every node, the dump does not: they name it.
func TestARestoreNamesTheDatabasesThatWait(t *testing.T) {
	st, site := dbSite(t)
	restoreWith(t, st, site, "restored")
	got, err := st.PendingDatabases(site)
	if err != nil || len(got) != 1 || got[0].Path == "" || got[0].Note != "" {
		t.Fatalf("waiting: %+v, %v", got, err)
	}
	if n := named(t, site); len(n) != 1 || !n["db"].Truncate(time.Second).Equal(got[0].At.UTC().Truncate(time.Second)) {
		t.Errorf("the settings name %v, the dump is of %v", n, got[0].At)
	}
	if site.Meta.Container == nil || len(site.Meta.Container.Restoring) != 1 {
		t.Errorf("the caller's settings name %+v", site.Meta.Container)
	}

	t.Run("an upload in its place", func(t *testing.T) {
		rep, err := st.BeginReplace(site)
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(rep.SaveFile("app.js", strings.NewReader("y")), rep.Commit()); err != nil {
			t.Fatal(err)
		}
		if n := named(t, site); len(n) != 0 {
			t.Errorf("still named: %v", n)
		}
	})
	t.Run("a clearing", func(t *testing.T) {
		restoreWith(t, st, site, "restored")
		if err := st.ClearFiles(site); err != nil {
			t.Fatal(err)
		}
		if n := named(t, site); len(n) != 0 {
			t.Errorf("still named: %v", n)
		}
	})
	t.Run("the rebuilt database", func(t *testing.T) {
		restoreWith(t, st, site, "restored")
		rel, err := st.NewDatabaseFolder(site, "db", mysqlFolder)
		if err != nil {
			t.Fatal(err)
		}
		put(t, filepath.Join(st.root, filepath.FromSlash(rel)), map[string]string{"ibdata1": "rebuilt"})
		if err := st.SwapDatabaseFolder(site, "db", mysqlFolder); err != nil {
			t.Fatal(err)
		}
		if n := named(t, site); len(n) != 0 {
			t.Errorf("still named: %v", n)
		}
	})
	t.Run("a dump that is given up", func(t *testing.T) {
		restoreWith(t, st, site, "restored")
		if err := st.GiveUpDatabase(site, "db", "it did not fit"); err != nil {
			t.Fatal(err)
		}
		// Until a start has said it, on whichever node.
		if n := named(t, site); len(n) != 1 {
			t.Errorf("named before it was said: %v", n)
		}
		if got, err := st.PendingDatabases(site); err != nil || len(got) != 1 || got[0].Note != "it did not fit" {
			t.Errorf("waiting: %+v, %v", got, err)
		}
		if err := st.ForgetDatabaseNotes(site); err != nil {
			t.Fatal(err)
		}
		if n := named(t, site); len(n) != 0 {
			t.Errorf("still named: %v", n)
		}
	})
}

// A version that holds a database's files and no dump of it: the database is
// named all the same, with what the owner is told.
func TestARestoreWithoutADumpLeavesANote(t *testing.T) {
	st, site := dbSite(t)
	db := dbdump.Entry{Service: "db", Kind: "mysql", Reason: "timeout"}
	restore := func(dumps ...string) {
		t.Helper()
		rep, err := st.BeginReplace(site)
		if err != nil {
			t.Fatal(err)
		}
		defer rep.Abort()
		if err := errors.Join(rep.SaveFile("app.js", strings.NewReader("x")), rep.SaveNote(db, "copied while it was running")); err != nil {
			t.Fatal(err)
		}
		for _, name := range dumps {
			if err := rep.SaveDump(name, strings.NewReader("restored")); err != nil {
				t.Fatal(err)
			}
		}
		if err := rep.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	began := time.Now().Add(-time.Second)
	restore()
	got, err := st.PendingDatabases(site)
	if err != nil || len(got) != 1 || got[0].Service != "db" || got[0].Path != "" || got[0].Note != "copied while it was running" || got[0].At.Before(began) {
		t.Errorf("waiting: %+v, %v", got, err)
	}
	if n := named(t, site); len(n) != 1 || n["db"].Before(began) {
		t.Errorf("the settings name %v", n)
	}
	restore("web.postgres.sql")
	if got, err := st.PendingDatabases(site); err != nil || len(got) != 2 || got[0].Note == "" || got[1].Service != "web" || got[1].Path == "" {
		t.Errorf("beside a dump: %+v, %v", got, err)
	}
	if err := st.ForgetDatabaseNotes(site); err != nil {
		t.Fatal(err)
	}
	if n := named(t, site); len(n) != 1 || n["web"].IsZero() {
		t.Errorf("once it is said, the settings name %v, want the dump that waits", n)
	}

	rep, err := st.BeginMerge(site)
	if err != nil {
		t.Fatal(err)
	}
	defer rep.Abort()
	if err := rep.SaveNote(db, "x"); err == nil {
		t.Error("an upload that adds files took a note")
	}
}

// On a node that has the settings and not the dump, the next start is told
// what the database runs on, and that is said once.
func TestADumpThatStayedOnAnotherNode(t *testing.T) {
	st, site := dbSite(t)
	restoreWith(t, st, site, "restored")
	at := named(t, site)["db"]
	if err := os.RemoveAll(filepath.Join(st.root, "db-restore")); err != nil {
		t.Fatal(err)
	}
	got, err := st.PendingDatabases(site)
	if err != nil || len(got) != 1 {
		t.Fatalf("waiting: %+v, %v", got, err)
	}
	p := got[0]
	if p.Service != "db" || p.Path != "" || !p.At.Equal(at) ||
		!strings.HasPrefix(p.Note, "the database of db runs on the files the backup copied while it was running") || !strings.Contains(p.Note, "if the version has one, restore the version again") {
		t.Errorf("it says %+v", p)
	}
	if err := st.ForgetDatabaseNotes(site); err != nil {
		t.Fatal(err)
	}
	if got, err := st.PendingDatabases(site); err != nil || len(got) != 0 {
		t.Errorf("afterwards: %+v, %v", got, err)
	}
}

// A node that was the writer before may still have the dump of an earlier
// restore. The files are of a later one, which that dump must not replace.
func TestADumpOfAnEarlierRestoreIsNotTaken(t *testing.T) {
	st, site := dbSite(t)
	restoreWith(t, st, site, "of the later one")
	dump := filepath.Join(st.root, "db-restore", site.ViewID, "db.mysql.sql")
	before := time.Now().Add(-time.Hour)
	if err := errors.Join(os.WriteFile(dump, []byte("of the earlier one"), 0o600), os.Chtimes(dump, before, before)); err != nil {
		t.Fatal(err)
	}
	if got, err := st.PendingDatabases(site); err != nil || len(got) != 1 || got[0].Path != "" || got[0].Note == "" {
		t.Errorf("waiting: %+v, %v", got, err)
	}
	// Nor one the settings do not name at all: the content was replaced since.
	if err := st.ForgetDatabaseNotes(site); err != nil {
		t.Fatal(err)
	}
	if got, err := st.PendingDatabases(site); err != nil || len(got) != 0 {
		t.Errorf("waiting without a name: %+v, %v", got, err)
	}
	if err := st.PruneDatabaseDumps(time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(dump); !os.IsNotExist(err) {
		t.Errorf("the sweep left it there: %v", err)
	}
}

// A whole instance's restore puts the dumps down itself, while no server runs.
func TestRecordRestored(t *testing.T) {
	st, site := dbSite(t)
	static, _, err := st.Create()
	if err != nil {
		t.Fatal(err)
	}
	broken := strings.Repeat("b", 26)
	put(t, st.root, map[string]string{
		"db-restore/" + site.ViewID + "/web.postgres.note":  "not used",
		"db-restore/" + static.ViewID + "/db.mysql.sql":     "of a site that runs no containers",
		"db-restore/" + broken + "/db.mysql.sql":            "of a site whose settings cannot be read",
		"sites/" + broken + "/meta.json":                    "{",
		"db-restore/" + strings.Repeat("g", 26) + "/x.sql":  "of no site",
		"db-restore/" + site.ViewID + "/web.new/PG_VERSION": "18",
	})
	if err := setRestoring(site, nil); err != nil {
		t.Fatal(err)
	}
	if err := RecordRestored(st.root); err == nil || !strings.Contains(err.Error(), broken) || strings.Contains(err.Error(), "ggg") {
		t.Errorf("RecordRestored = %v, want the site whose settings cannot be read and no other", err)
	}
	if n := named(t, site); len(n) != 2 || n["db"].IsZero() || n["web"].IsZero() {
		t.Errorf("the settings name %v, want db and web", n)
	}
	if n := named(t, static); len(n) != 0 {
		t.Errorf("a file site's name %v", n)
	}
	if got, err := st.PendingDatabases(site); err != nil || len(got) != 2 || got[0].Path == "" || got[1].Note != "not used" {
		t.Errorf("waiting: %+v, %v", got, err)
	}
}

// What the operator is told before another node becomes the writer.
func TestWaitingRestores(t *testing.T) {
	st, site := dbSite(t)
	if got, err := WaitingRestores(st.root); err != nil || len(got) != 1 || got[0].Site != site.ViewID || strings.Join(got[0].Services, " ") != "db" {
		t.Errorf("WaitingRestores = %+v, %v", got, err)
	}
	mode := func(to string) {
		t.Helper()
		if err := st.Update(site, func(m *Meta) error { m.Mode = to; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	mode(ModeViewer) // until the sweep the dump is still there
	if got, err := WaitingRestores(st.root); err != nil || len(got) != 0 {
		t.Errorf("of a site that runs no containers: %+v, %v", got, err)
	}
	mode(ModeContainer)
	broken := strings.Repeat("b", 26)
	put(t, st.root, map[string]string{"db-restore/" + broken + "/db.mysql.sql": "x", "sites/" + broken + "/meta.json": "{"})
	if got, err := WaitingRestores(st.root); err == nil || !strings.Contains(err.Error(), broken) || len(got) != 1 {
		t.Errorf("beside a site whose settings cannot be read: %+v, %v", got, err)
	}
	if err := errors.Join(os.RemoveAll(filepath.Join(st.root, "sites", broken)), st.GiveUpDatabase(site, "db", "it did not fit")); err != nil {
		t.Fatal(err)
	}
	if got, err := WaitingRestores(st.root); err != nil || len(got) != 0 {
		t.Errorf("without one: %+v, %v", got, err)
	}
	if got, err := WaitingRestores(t.TempDir()); err != nil || len(got) != 0 {
		t.Errorf("without the folder: %+v, %v", got, err)
	}
}

// Nothing waits for a site that is deleted, although something of it is left.
func TestWaitingRestoresOfADeletedSite(t *testing.T) {
	st, site := dbSite(t)
	if err := st.Update(site, func(m *Meta) error { m.Locked = &SiteLock{By: LockByDelete}; return nil }); err != nil {
		t.Fatal(err)
	}
	if got, err := WaitingRestores(st.root); err != nil || len(got) != 0 {
		t.Errorf("WaitingRestores = %+v, %v", got, err)
	}
}

// A former writer keeps the dumps that can still be used, and no other: each
// is a whole database in plain text.
func TestAFollowerRemovesDumpsNobodyNeeds(t *testing.T) {
	st, site := dbSite(t)
	other, _, err := st.Create()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Update(other, func(m *Meta) error { m.Mode = ModeContainer; return nil }); err != nil {
		t.Fatal(err)
	}
	// Two with a dump that waits, one of them held as evidence and one
	// deleted, with something of it left on the writer.
	names := map[string]string{site.ViewID: "site", other.ViewID: "other"}
	for by, name := range map[string]string{LockByAdmin: "held", LockByDelete: "deleted"} {
		s, _, err := st.Create()
		if err != nil {
			t.Fatal(err)
		}
		names[s.ViewID] = name
		put(t, st.root, map[string]string{"db-restore/" + s.ViewID + "/db.mysql.sql": "waits"})
		if err := st.Update(s, func(m *Meta) error {
			m.Mode, m.Container, m.Locked = ModeContainer, &ContainerMeta{Restoring: map[string]time.Time{"db": time.Now()}}, &SiteLock{By: by}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	gone, unreadable := strings.Repeat("g", 26), strings.Repeat("u", 26)
	names[gone], names[unreadable] = "gone", "unreadable"
	put(t, st.root, map[string]string{
		"db-restore/" + site.ViewID + "/db.new/ibdata1": "half built",
		"db-restore/" + other.ViewID + "/db.mysql.sql":  "of an earlier restore",
		"db-restore/" + gone + "/db.mysql.sql":          "of a site that is gone",
		"db-restore/" + unreadable + "/db.mysql.sql":    "nobody knows",
		"sites/" + unreadable + "/meta.json":            "{",
		"db-dumps/" + site.ViewID + "/db.mysql.sql":     "a backup's",
	})
	st.SetFollower(true)
	left := func() string {
		var out []string
		for _, p := range []string{"db-restore/" + site.ViewID + "/db.new", "db-dumps"} {
			if _, err := os.Lstat(filepath.Join(st.root, filepath.FromSlash(p))); err == nil {
				out = append(out, strings.ReplaceAll(p, site.ViewID, "site"))
			}
		}
		waiting, err := os.ReadDir(filepath.Join(st.root, "db-restore"))
		if err != nil {
			t.Error(err)
		}
		for _, e := range waiting {
			out = append(out, names[e.Name()])
		}
		slices.Sort(out)
		return strings.Join(out, " ")
	}
	if err := st.PruneFollowerDumps(time.Now()); err == nil || !strings.Contains(err.Error(), unreadable) {
		t.Errorf("PruneFollowerDumps = %v, want the site whose settings cannot be read", err)
	}
	if got := left(); got != "db-dumps held site unreadable" {
		t.Errorf("left: %s", got)
	}
	st.PruneFollowerDumps(time.Now().Add(25 * time.Hour))
	if got := left(); got != "held site unreadable" {
		t.Errorf("a day later: %s", got)
	}
}
