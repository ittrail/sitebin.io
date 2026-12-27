package dbdump

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const view = "abcdefghijklmnopqrstuvwxyz"

func TestNamesRoundTrip(t *testing.T) {
	for _, e := range []Entry{
		{Service: "db", Kind: "mysql"},
		{Service: "my-db-2", Kind: "postgres"},
		{Service: "db", Kind: "mysql", Reason: "access-denied"},
	} {
		got, ok := ParseName(e.Name())
		if !ok || got != e {
			t.Errorf("ParseName(%q) = %+v %v, want %+v", e.Name(), got, ok, e)
		}
	}
	if n := (Entry{Service: "db", Kind: "mysql"}).Name(); n != "db.mysql.sql" {
		t.Errorf("a dump is called %q", n)
	}
	if n := (Entry{Service: "db", Kind: "mysql", Reason: "timeout"}).Name(); n != "db.mysql.none-timeout" {
		t.Errorf("a missing dump is called %q", n)
	}
}

// A name comes back from an archive, so anything but the exact form is
// refused.
func TestParseNameRefusesAnythingElse(t *testing.T) {
	for _, n := range []string{"", "db", "db.sql", "db.mysql", "db.mysql.sql.partial", "../db.mysql.sql", "a/b.mysql.sql",
		"Db.mysql.sql", "db.MYSQL.sql", "db.mysql.none-", "db.mysql.none-Bad Reason", ".mysql.sql", "db.oracle.sql",
		"db.mysql.sql\n", "-db.mysql.sql", "db.mysql.none-../../x"} {
		if e, ok := ParseName(n); ok {
			t.Errorf("ParseName(%q) = %+v, want refused", n, e)
		}
	}
}

func put(t *testing.T, p, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		return "?"
	}
	return string(b)
}

// The dumps a restored tree brings wait for their projects' next start.
func TestHandOver(t *testing.T) {
	root := t.TempDir()
	other, gone := "bbcdefghijklmnopqrstuvwxyz", "cbcdefghijklmnopqrstuvwxyz"
	put(t, filepath.Join(root, "sites", view, "meta.json"), "{}")
	put(t, filepath.Join(root, "sites", other, "meta.json"), "{}")
	put(t, filepath.Join(root, Dir, view, "db.mysql.sql"), "new")
	put(t, filepath.Join(root, Dir, view, "x.mysql.none-timeout"), "")
	put(t, filepath.Join(root, Dir, view, "stray"), "?")
	put(t, filepath.Join(root, Dir, view, "idle.mysql.none-stopped"), "")
	put(t, filepath.Join(root, Dir, other, "db.mysql.none-timeout"), "")
	put(t, filepath.Join(root, Dir, gone, "db.mysql.sql"), "no such site")
	put(t, filepath.Join(root, PendingDir, view, "db.postgres.sql"), "from an earlier restore")
	put(t, filepath.Join(root, PendingDir, other, "db.mysql.sql"), "from an earlier restore")

	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(filepath.Join(root, Dir, view, "db.mysql.sql"), old, old); err != nil {
		t.Fatal(err)
	}

	// Each is on the disk before the next thing says that it waits there.
	var synced []string
	defer func(f func(string) error) { Sync = f }(Sync)
	Sync = func(p string) error {
		rel, _ := filepath.Rel(root, p)
		if fi, err := os.Stat(p); err != nil {
			return err
		} else if !fi.IsDir() && time.Since(fi.ModTime()) > time.Hour {
			rel += " (with its old time)"
		}
		synced = append(synced, filepath.ToSlash(rel))
		return nil
	}
	n, err := HandOver(root, map[string]time.Time{view: time.Now().Add(240 * time.Hour)})
	if err != nil || n != 1 {
		t.Fatalf("HandOver = %d, %v; want 1 site", n, err)
	}
	if got, want := strings.Join(synced, " "), "db-restore/"+view+"/db.mysql.sql db-restore/"+view+" db-restore/"+other+" db-restore ."; got != want {
		t.Errorf("synced %q, want %q", got, want)
	}
	if got := read(t, filepath.Join(root, PendingDir, view, "db.mysql.sql")); got != "new" {
		t.Errorf("the dump did not move: %q", got)
	}
	if fi, err := os.Stat(filepath.Join(root, PendingDir, view, "db.mysql.sql")); err != nil || time.Since(fi.ModTime()) > time.Hour {
		t.Errorf("the dump does not carry the restore's time: %v %v", fi, err)
	}
	// A database without one ran on while its files were copied: the project's
	// next start says so. One that was stopped has a good copy.
	for site, want := range map[string]string{view: "db.mysql.sql x.mysql.note", other: "db.mysql.note"} {
		entries, _ := os.ReadDir(filepath.Join(root, PendingDir, site))
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		if got := strings.Join(names, " "); got != want {
			t.Errorf("%s waits for %q, want %q", site, got, want)
		}
	}
	if note, err := ReadNote(filepath.Join(root, PendingDir, other), Entry{Service: "db", Kind: "mysql"}); note != NoCopyNote("db") {
		t.Errorf("the note says %q, %v", note, err)
	}
	for _, p := range []string{filepath.Join(PendingDir, gone), Dir} {
		if _, err := os.Lstat(filepath.Join(root, p)); !os.IsNotExist(err) {
			t.Errorf("%s is still there (%v)", p, err)
		}
	}
}

func TestHandOverWithoutDumps(t *testing.T) {
	root := t.TempDir()
	put(t, filepath.Join(root, PendingDir, view, "db.mysql.sql"), "waits")
	if n, err := HandOver(root, nil); n != 0 || err != nil {
		t.Fatalf("HandOver = %d, %v", n, err)
	}
	// The files this restore brought are from a snapshot without a dump:
	// one that still waits from an earlier restore belongs to other files.
	if _, err := os.Lstat(filepath.Join(root, PendingDir)); !os.IsNotExist(err) {
		t.Errorf("an earlier restore's dump still waits: %v", err)
	}
}

func TestRunNames(t *testing.T) {
	at := time.Unix(1766390400, 0)
	if got, ok := ParseRun(RunName(at)); !ok || !got.Equal(at) {
		t.Errorf("ParseRun(%q) = %v %v", RunName(at), got, ok)
	}
	for _, n := range []string{"", "run-", "run-x", "run--5", "run-0", "run-05", "run-1.partial", "x/run-1", "run-99999999999999999999"} {
		if at, ok := ParseRun(n); ok {
			t.Errorf("ParseRun(%q) = %v", n, at)
		}
	}
}

// Another tool's backup copies whatever dumps lie there. Those of an earlier
// run belong to earlier files: they are not used, and the site's owner reads
// why.
func TestHandOverRefusesDumpsOfAnEarlierRun(t *testing.T) {
	run := time.Now().Add(-3 * time.Hour).Truncate(time.Second)
	for name, c := range map[string]struct {
		run    bool
		newest time.Time
		used   bool
	}{
		"the files are older":            {true, run.Add(-time.Hour), true},
		"the copy took a while":          {true, run.Add(30 * time.Minute), true},
		"left by the hour before":        {true, run.Add(59 * time.Minute), false},
		"left days ago":                  {true, run.Add(72 * time.Hour), false},
		"a backup that made them itself": {false, run.Add(72 * time.Hour), true},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			put(t, filepath.Join(root, "sites", view, "meta.json"), "{}")
			put(t, filepath.Join(root, Dir, view, "db.mysql.sql"), "the dump")
			if c.run {
				put(t, filepath.Join(root, Dir, RunName(run)), "")
			}
			n, err := HandOver(root, map[string]time.Time{view: c.newest, strings.Repeat("z", 26): run.Add(99 * time.Hour)})
			if err != nil || (n == 1) != c.used {
				t.Fatalf("HandOver = %d, %v", n, err)
			}
			dir := filepath.Join(root, PendingDir, view)
			note, _ := ReadNote(dir, Entry{Service: "db", Kind: "mysql"})
			if got := read(t, filepath.Join(dir, "db.mysql.sql")); (got == "the dump") != c.used || (note == "") != c.used {
				t.Errorf("waits: %q, note: %q", got, note)
			}
		})
	}
}

// What an owner is told of a database a restored version has no dump of.
func TestNoteOfAReason(t *testing.T) {
	for reason, want := range map[string]string{
		"": "", ReasonStopped: "", // whole, or copied at rest
		ReasonOutdated: OutdatedNote("db"), ReasonIncomplete: NoCopyNote("db"), ReasonRestored: NoCopyNote("db"), "timeout": NoCopyNote("db"),
	} {
		if got := (Entry{Service: "db", Kind: "mysql", Reason: reason}).Note(); got != want {
			t.Errorf("of %q: %q, want %q", reason, got, want)
		}
	}
}

func TestNotes(t *testing.T) {
	dir, e := t.TempDir(), Entry{Service: "my-db", Kind: "postgres"}
	if err := WriteNote(dir, e, strings.Repeat("x", 5000)); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadNote(dir, e); err != nil || len(got) != 2000 {
		t.Errorf("ReadNote = %d bytes, %v", len(got), err)
	}
	if got, ok := ParseNote(e.NoteName()); !ok || got != e {
		t.Errorf("ParseNote(%q) = %+v %v", e.NoteName(), got, ok)
	}
	for _, n := range []string{".note", "db.note", "db.mysql.sql", "db.mysql.none-x.note", "../db.mysql.note", "db.mysql.note.partial"} {
		if e, ok := ParseNote(n); ok {
			t.Errorf("ParseNote(%q) = %+v", n, e)
		}
	}
	if _, ok := ParseName(e.NoteName()); ok {
		t.Error("a note is taken for a dump")
	}
}

func TestSync(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	put(t, p, "x")
	for _, p := range []string{p, filepath.Dir(p)} {
		if err := Sync(p); err != nil {
			t.Errorf("Sync(%s) = %v", p, err)
		}
	}
	if err := Sync(p + "gone"); !os.IsNotExist(err) {
		t.Errorf("Sync of what is not there = %v", err)
	}
}

// The name of a dump that was set aside says since when, and nothing takes it for
// one that waits, or for a note.
func TestUnusedName(t *testing.T) {
	at := time.Unix(1767225600, 5)
	for _, e := range []Entry{{Service: "db", Kind: "mysql"}, {Service: "my-pg", Kind: "postgres"}} {
		name := e.UnusedName(at)
		if got, ok := ParseUnused(name); !ok || !got.Equal(time.Unix(1767225600, 0)) {
			t.Errorf("%s was set aside at %v, %v", name, got, ok)
		}
		if _, ok := ParseName(name); ok {
			t.Errorf("%s is a dump that waits", name)
		}
		if _, ok := ParseNote(name); ok {
			t.Errorf("%s is a note", name)
		}
	}
	good := Entry{Service: "db", Kind: "mysql"}.UnusedName(at)
	for _, name := range []string{"", "db.mysql.sql", "db.mysql.note", "db.new", good + "0x", good + " ", strings.Replace(good, "-1", "-01", 1), strings.Replace(good, "-1", "--1", 1),
		strings.Replace(good, "mysql", "oracle", 1), strings.Replace(good, ".sql", ".none-failed", 1), "x/" + good} {
		if _, ok := ParseUnused(name); ok {
			t.Errorf("%q was taken for one", name)
		}
	}
}
