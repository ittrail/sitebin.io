package main

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/ittrail/sitebin.io/internal/dbdump"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

const dumpView = "abcdefghijklmnopqrstuvwxyz"

// fakeDumper is a provider that dumps databases: files by their path below
// the folder it is given. gate, when set, is its CLI write gate.
type fakeDumper struct {
	ext.Provider
	files map[string]string
	err   error
	gate  error
	calls int
	into  string
	slow  bool
	// during runs in the middle of a dump.
	during func()
}

func (d *fakeDumper) DumpDatabases(_ context.Context, _, into string, slow bool, log io.Writer) error {
	d.calls++
	d.into, d.slow = into, slow
	if d.during != nil {
		d.during()
	}
	for rel, body := range d.files {
		p := filepath.Join(into, filepath.FromSlash(rel))
		if err := os.Mkdir(filepath.Dir(p), 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			return err
		}
	}
	io.WriteString(log, "databases: a line of the run\n")
	return d.err
}

func (d *fakeDumper) CLIWrites(string) (ext.CLIWrites, error) { return ext.CLIWrites{}, d.gate }

func dumpRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"sites/" + dumpView + "/meta.json":          "{}",
		"sites/" + dumpView + "/files/data/ibdata1": "copied hot",
		"db-dumps/" + dumpView + "/old.mysql.sql":   "another backup's, or left by a crash",
		"db-restore/" + dumpView + "/db.mysql.sql":  "waits for the project",
	})
	t.Setenv("SITEBIN_DATA_DIR", root)
	return root
}

func TestBackupCarriesTheDumps(t *testing.T) {
	d := &fakeDumper{files: map[string]string{dumpView + "/db.mysql.sql": "the dump", dumpView + "/x.mysql.none-timeout": ""}}
	withProvider(t, d)
	root := dumpRoot(t)
	out := filepath.Join(t.TempDir(), "b.tar.gz")
	if err := backup(out); err != nil {
		t.Fatal(err)
	}
	got := below(archiveEntries(t, out), "db-")
	want := []string{"db-dumps", "db-dumps/" + dumpView, "db-dumps/" + dumpView + "/db.mysql.sql", "db-dumps/" + dumpView + "/x.mysql.none-timeout"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("the archive holds %q, want %q", got, want)
	}
	if e := archiveEntries(t, out); !strings.Contains(e["db-dumps/"+dumpView+"/db.mysql.sql"], "the dump") {
		t.Errorf("the dump's entry is %q", e["db-dumps/"+dumpView+"/db.mysql.sql"])
	}
	if !d.slow {
		t.Error("it left out the databases that take long")
	}
	// It built them where no other backup and no one else looks, and left
	// nothing behind.
	if !strings.HasPrefix(d.into, filepath.Join(root, "tmp")) {
		t.Errorf("dumped into %s", d.into)
	}
	if _, err := os.Lstat(d.into); !os.IsNotExist(err) {
		t.Errorf("the dumps are still there: %v", err)
	}
}

// A backup never fails, and never lacks a file, because of a dump.
func TestBackupGoesOnWithoutDumps(t *testing.T) {
	for name, p := range map[string]ext.Provider{
		"no provider":        nil,
		"a build without it": plainExt{},
		"it fails":           &fakeDumper{err: errors.New("no socket"), files: map[string]string{dumpView + "/db.mysql.none-timeout": ""}},
	} {
		t.Run(name, func(t *testing.T) {
			withProvider(t, p)
			dumpRoot(t)
			out := filepath.Join(t.TempDir(), "b.tar.gz")
			if err := backup(out); err != nil {
				t.Fatal(err)
			}
			e := archiveEntries(t, out)
			if _, ok := e["sites/"+dumpView+"/files/data/ibdata1"]; !ok {
				t.Errorf("the database's files are missing: %v", e)
			}
			for n := range e {
				if strings.Contains(n, "old.mysql.sql") || strings.HasPrefix(n, "db-restore") {
					t.Errorf("the archive holds %s", n)
				}
			}
		})
	}
}

// A dump that cannot be read costs the backup that dump, never the backup.
func TestBackupGoesOnWithoutADumpItCannotRead(t *testing.T) {
	const other = "bcdefghijklmnopqrstuvwxyza"
	setup := func(t *testing.T) (root, dumps string) {
		root, dumps = dumpRoot(t), t.TempDir()
		writeTree(t, dumps, map[string]string{
			dumpView + "/db.mysql.sql": "the dump",
			other + "/db.mysql.sql":    "the other's",
		})
		return root, dumps
	}
	run := func(t *testing.T, root, dumps string) map[string]string {
		t.Helper()
		out := filepath.Join(t.TempDir(), "b.tar.gz")
		if err := backupWith(root, out, dumps); err != nil {
			t.Fatalf("the backup ended: %v", err)
		}
		e := archiveEntries(t, out)
		if _, ok := e["sites/"+dumpView+"/files/data/ibdata1"]; !ok {
			t.Error("the site's files are missing")
		}
		return e
	}
	holds := func(t *testing.T, e map[string]string, want ...string) {
		t.Helper()
		if got := below(e, "db-dumps"); strings.Join(got, " ") != strings.Join(want, " ") {
			t.Errorf("the archive holds %q, want %q", got, want)
		}
	}
	locked := func(t *testing.T, p string) {
		t.Helper()
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("needs a user whom permissions stop")
		}
		if err := os.Chmod(p, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(p, 0o700) })
	}
	t.Run("a dump", func(t *testing.T) {
		root, dumps := setup(t)
		locked(t, filepath.Join(dumps, dumpView, "db.mysql.sql"))
		e := run(t, root, dumps)
		holds(t, e, "db-dumps", "db-dumps/"+dumpView, "db-dumps/"+dumpView+"/db.mysql.none-failed",
			"db-dumps/"+other, "db-dumps/"+other+"/db.mysql.sql")
		if got := e["db-dumps/"+other+"/db.mysql.sql"]; !strings.Contains(got, "the other's") {
			t.Errorf("the other site's dump is %q", got)
		}
	})
	t.Run("a folder in its place", func(t *testing.T) {
		root, dumps := setup(t)
		p := filepath.Join(dumps, dumpView, "db.mysql.sql")
		if err := errors.Join(os.Remove(p), os.Mkdir(p, 0o700)); err != nil {
			t.Fatal(err)
		}
		holds(t, run(t, root, dumps), "db-dumps", "db-dumps/"+dumpView, "db-dumps/"+dumpView+"/db.mysql.none-failed",
			"db-dumps/"+other, "db-dumps/"+other+"/db.mysql.sql")
	})
	t.Run("a marker", func(t *testing.T) {
		root, dumps := setup(t)
		writeTree(t, dumps, map[string]string{dumpView + "/x.mysql.none-timeout": ""})
		locked(t, filepath.Join(dumps, dumpView, "x.mysql.none-timeout"))
		holds(t, run(t, root, dumps), "db-dumps", "db-dumps/"+dumpView, "db-dumps/"+dumpView+"/db.mysql.sql",
			"db-dumps/"+dumpView+"/x.mysql.none-timeout", "db-dumps/"+other, "db-dumps/"+other+"/db.mysql.sql")
	})
	t.Run("a site's folder", func(t *testing.T) {
		root, dumps := setup(t)
		locked(t, filepath.Join(dumps, dumpView))
		holds(t, run(t, root, dumps), "db-dumps", "db-dumps/"+other, "db-dumps/"+other+"/db.mysql.sql")
	})
	t.Run("all of them", func(t *testing.T) {
		root, dumps := setup(t)
		holds(t, run(t, root, filepath.Join(dumps, "gone")))
	})
}

// A dump whose reading breaks off is in the archive in part by then: the rest
// is filled up, so that the archive stays whole, and the end a whole dump has
// is not there. The archive's own error ends the backup.
func TestADumpThatBreaksOffWhileItIsArchived(t *testing.T) {
	p := filepath.Join(t.TempDir(), "db.mysql.sql")
	if err := os.WriteFile(p, []byte("the whole dump"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	a := &archiver{tw: tar.NewWriter(&buf)}
	broken := io.MultiReader(strings.NewReader("the wh"), iotest.ErrReader(errors.New("input/output error")))
	if err := a.writeDump("db-dumps/x/db.mysql.sql", info, broken); err != nil {
		t.Fatalf("the backup ended: %v", err)
	}
	if a.skipped != 1 {
		t.Errorf("%d entries counted as skipped, want 1", a.skipped)
	}
	if err := a.tw.Close(); err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(&buf)
	if _, err := tr.Next(); err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(tr); err != nil || string(b) != "the wh\x00\x00\x00\x00\x00\x00\x00\x00" {
		t.Errorf("the entry is %q, %v", b, err)
	}

	full := &archiver{tw: tar.NewWriter(&fullDisk{})}
	if err := full.writeDump("db-dumps/x/db.mysql.sql", info, strings.NewReader("the whole dump")); !errors.Is(err, errFull) {
		t.Errorf("an archive that cannot be written: %v", err)
	}
}

// On a cluster follower a backup is refused before anything is dumped.
func TestBackupAsksTheGateBeforeItDumps(t *testing.T) {
	d := &fakeDumper{gate: errFollower}
	withProvider(t, d)
	dumpRoot(t)
	if err := backup(filepath.Join(t.TempDir(), "b.tar.gz")); !errors.Is(err, errFollower) {
		t.Fatalf("backup = %v", err)
	}
	if d.calls != 0 {
		t.Error("a follower dumped its databases")
	}
}

func TestDatabasesDumpAndClear(t *testing.T) {
	d := &fakeDumper{files: map[string]string{dumpView + "/db.mysql.sql": "new"}}
	withProvider(t, d)
	root := dumpRoot(t)
	var log bytes.Buffer
	if err := databases([]string{"dump"}, &log); err != nil {
		t.Fatal(err)
	}
	// The reader is another tool: beside them stands when they were made.
	runs, _ := filepath.Glob(filepath.Join(root, "db-dumps", "run-*"))
	if len(runs) != 1 {
		t.Errorf("the run's time: %v", runs)
	} else if at, ok := dbdump.ParseRun(filepath.Base(runs[0])); !ok || time.Since(at) > time.Minute {
		t.Errorf("the run's time is %v %v", at, ok)
	}
	if d.slow {
		t.Error("every hour it dumps what takes too long")
	}
	entries, _ := os.ReadDir(filepath.Join(root, "db-dumps", dumpView))
	if len(entries) != 1 || entries[0].Name() != "db.mysql.sql" {
		t.Errorf("db-dumps holds %v", entries)
	}
	if left, _ := os.ReadDir(filepath.Join(root, "tmp")); len(left) != 0 {
		t.Errorf("tmp holds %v", left)
	}
	if !strings.Contains(log.String(), "a line of the run") {
		t.Errorf("the log is %q", log.String())
	}
	if err := databases([]string{"clear"}, &log); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(root, "db-dumps")); !os.IsNotExist(err) {
		t.Errorf("db-dumps is still there: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "db-restore", dumpView)); err != nil {
		t.Errorf("clear took a dump that waits for its project: %v", err)
	}
	// Nothing to clear is no error: a script runs it whatever happened.
	if err := databases([]string{"clear"}, &log); err != nil {
		t.Error(err)
	}
}

func TestDatabasesDumpRefusals(t *testing.T) {
	d := &fakeDumper{gate: errFollower}
	withProvider(t, d)
	root := dumpRoot(t)
	if err := databases([]string{"dump"}, io.Discard); !errors.Is(err, errFollower) || d.calls != 0 {
		t.Errorf("dump on a follower = %v, %d run(s)", err, d.calls)
	}
	// A writer that became a follower between the two still clears.
	if err := databases([]string{"clear"}, io.Discard); err != nil {
		t.Errorf("clear on a follower = %v", err)
	}
	for _, args := range [][]string{nil, {"load"}, {"dump", "x"}} {
		if err := databases(args, io.Discard); !errors.Is(err, ext.ErrUsage) {
			t.Errorf("databases %q = %v, want the usage", args, err)
		}
	}
	// A build that runs no projects has nothing to dump. What an earlier
	// one left goes all the same.
	withProvider(t, nil)
	writeTree(t, root, map[string]string{"db-dumps/" + dumpView + "/old.mysql.sql": "old"})
	if err := databases([]string{"dump"}, io.Discard); err != nil {
		t.Error(err)
	}
	if _, err := os.Lstat(filepath.Join(root, "db-dumps")); !os.IsNotExist(err) {
		t.Errorf("old dumps are still there: %v", err)
	}
}

// Whatever becomes of a dump run, the dumps of an earlier one are gone: a
// reader of the folder must not take them for this backup's.
func TestDatabasesDumpNeverLeavesTheOldOnes(t *testing.T) {
	for name, d := range map[string]*fakeDumper{
		"refused": {gate: errFollower},
		"failed":  {err: errors.New("no socket")},
		"nothing": {},
	} {
		t.Run(name, func(t *testing.T) {
			withProvider(t, d)
			root := dumpRoot(t)
			databases([]string{"dump"}, io.Discard)
			if _, err := os.Lstat(filepath.Join(root, "db-dumps")); !os.IsNotExist(err) {
				t.Errorf("the old dumps are still there: %v", err)
			}
		})
	}
}

// A script that gave up waiting for the dump clears, while the dump itself
// goes on in the container: it must not put its dumps there afterwards.
func TestClearEndsADumpThatStillRuns(t *testing.T) {
	d := &fakeDumper{files: map[string]string{dumpView + "/db.mysql.sql": "late"}}
	withProvider(t, d)
	root := dumpRoot(t)
	d.during = func() {
		if err := databases([]string{"clear"}, io.Discard); err != nil {
			t.Error(err)
		}
	}
	databases([]string{"dump"}, io.Discard)
	for _, p := range []string{"db-dumps", "tmp/*"} {
		if left, _ := filepath.Glob(filepath.Join(root, p)); len(left) != 0 {
			t.Errorf("left: %v", left)
		}
	}
}

// What a restore brings back waits for the projects' next start.
func TestRestoreHandsTheDumpsOver(t *testing.T) {
	d := &fakeDumper{files: map[string]string{dumpView + "/db.mysql.sql": "the dump"}}
	withProvider(t, d)
	dumpRoot(t)
	out := filepath.Join(t.TempDir(), "b.tar.gz")
	if err := backup(out); err != nil {
		t.Fatal(err)
	}
	to := t.TempDir()
	if err := restoreData(to, out); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(to, "db-restore", dumpView, "db.mysql.sql"))
	if err != nil || string(b) != "the dump" {
		t.Errorf("the dump that waits is %q, %v", b, err)
	}
	if _, err := os.Lstat(filepath.Join(to, "db-dumps")); !os.IsNotExist(err) {
		t.Errorf("db-dumps is still there: %v", err)
	}
}

// A restored dump is named in its site's settings, which go to every node of a
// cluster while the dump stays. Without the name no start would load it, so a
// site it could not be written for is reported.
func TestRestoreNamesTheDumpsInTheSettings(t *testing.T) {
	const broken = "bcdefghijklmnopqrstuvwxyza"
	withProvider(t, &fakeDumper{files: map[string]string{
		dumpView + "/db.mysql.sql": "the dump",
		broken + "/db.mysql.sql":   "of a site whose settings cannot be read",
	}})
	root := dumpRoot(t)
	writeTree(t, root, map[string]string{
		"sites/" + dumpView + "/meta.json": `{"mode":"container"}`,
		"sites/" + broken + "/meta.json":   "{",
	})
	out := filepath.Join(t.TempDir(), "b.tar.gz")
	if err := backup(out); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	to := t.TempDir()
	var warned []string
	if _, err := restoreFrom(to, f, restoreOpts{Warn: func(m string) { warned = append(warned, m) }}); err != nil {
		t.Fatal(err)
	}
	waiting, err := store.WaitingRestores(to)
	if len(waiting) != 1 || waiting[0].Site != dumpView || strings.Join(waiting[0].Services, " ") != "db" {
		t.Errorf("waiting: %+v, %v", waiting, err)
	}
	if all := strings.Join(warned, "\n"); strings.Count(all, "consistent copy") != 1 || !strings.Contains(all, broken) || strings.Contains(all, dumpView) {
		t.Errorf("it said %q", all)
	}
}

// Dumps that lie in the folder a restore goes to are another backup's.
func TestRestoreTakesOnlyItsArchivesDumps(t *testing.T) {
	for name, c := range map[string]struct {
		d    *fakeDumper
		want string
	}{
		"an archive without dumps":         {&fakeDumper{}, ""},
		"an archive with a marker":         {&fakeDumper{files: map[string]string{dumpView + "/db.mysql.none-timeout": ""}}, "db.mysql.note"},
		"an archive of a stopped database": {&fakeDumper{files: map[string]string{dumpView + "/db.mysql.none-stopped": ""}}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			withProvider(t, c.d)
			dumpRoot(t)
			out := filepath.Join(t.TempDir(), "b.tar.gz")
			if err := backup(out); err != nil {
				t.Fatal(err)
			}
			to := t.TempDir()
			writeTree(t, to, map[string]string{"db-dumps/" + dumpView + "/db.mysql.sql": "what the operator goes back from"})
			if err := restoreData(to, out); err != nil {
				t.Fatal(err)
			}
			waits, _ := filepath.Glob(filepath.Join(to, "db-restore", "*", "*"))
			var names []string
			for _, p := range waits {
				names = append(names, filepath.Base(p))
			}
			if got := strings.Join(names, " "); got != c.want {
				t.Errorf("waiting: %q, want %q", got, c.want)
			}
			if _, err := os.Lstat(filepath.Join(to, "db-dumps")); !os.IsNotExist(err) {
				t.Errorf("db-dumps is there: %v", err)
			}
		})
	}
}

// A backup another tool made holds the time of its dumps. One that lies long
// before the site's files was left by an earlier backup; the times count that
// the archive holds, the restored files are all of now.
func TestRestoreTellsLeftoverDumpsByTheirTime(t *testing.T) {
	run := time.Now().Add(-72 * time.Hour)
	for name, c := range map[string]struct {
		newest time.Time
		want   string
	}{
		"of this backup":      {run.Add(5 * time.Minute), "db.mysql.sql"},
		"of an earlier one":   {run.Add(time.Hour), "db.mysql.note"},
		"of a quiet database": {run.Add(-240 * time.Hour), "db.mysql.sql"},
	} {
		t.Run(name, func(t *testing.T) {
			in := filepath.Join(t.TempDir(), "b.tar")
			f, err := os.Create(in)
			if err != nil {
				t.Fatal(err)
			}
			tw := tar.NewWriter(f)
			for _, e := range []struct {
				name string
				at   time.Time
			}{
				{"db-dumps/" + dbdump.RunName(run), run},
				{"db-dumps/" + dumpView + "/db.mysql.sql", run},
				{"sites/" + dumpView + "/files/data/ibdata1", c.newest},
				{"sites/" + dumpView + "/meta.json", time.Now()},
				{"sites/other/files/index.html", time.Now()},
			} {
				if err := tw.WriteHeader(&tar.Header{Name: "./" + e.name, Mode: 0o600, Typeflag: tar.TypeReg, Size: 1, ModTime: e.at}); err != nil {
					t.Fatal(err)
				}
				tw.Write([]byte("x"))
			}
			if err := errors.Join(tw.Close(), f.Close()); err != nil {
				t.Fatal(err)
			}
			root := t.TempDir()
			if err := restoreData(root, in); err != nil {
				t.Fatal(err)
			}
			got, _ := os.ReadDir(filepath.Join(root, "db-restore", dumpView))
			if len(got) != 1 || got[0].Name() != c.want {
				t.Errorf("waits: %v, want %s", got, c.want)
			}
		})
	}
}

// A backup may run as root while the server does not: what it leaves in the
// data directory is the server's, or the server could not stage an upload.
func TestDumpsBelongToTheServer(t *testing.T) {
	if ownerOf(t.TempDir()) == nil || os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	d := &fakeDumper{}
	withProvider(t, d)
	root := dumpRoot(t)
	if err := os.Lchown(root, 4321, 4322); err != nil {
		t.Fatal(err)
	}
	for _, paths := range [][]string{
		{"tmp"}, // with nothing to dump
		{"tmp", "db-dumps", "db-dumps/" + dumpView, "db-dumps/" + dumpView + "/db.mysql.sql"},
	} {
		if err := databases([]string{"dump"}, io.Discard); err != nil {
			t.Fatal(err)
		}
		for _, p := range paths {
			if o := ownerOf(filepath.Join(root, filepath.FromSlash(p))); o == nil || *o != [2]int{4321, 4322} {
				t.Errorf("%s belongs to %v", p, o)
			}
		}
		d.files = map[string]string{dumpView + "/db.mysql.sql": "new"}
	}
}

// The dumps are on the disk before their folder has the name a backup reads,
// and that name is before the command says it is done.
func TestDatabasesDumpIsOnTheDiskWhenItEnds(t *testing.T) {
	withProvider(t, &fakeDumper{files: map[string]string{dumpView + "/db.mysql.sql": "the dump"}})
	root := dumpRoot(t)
	var got []string
	defer func(f func(string) error) { dbdump.Sync = f }(dbdump.Sync)
	dbdump.Sync = func(p string) error {
		_, err := os.Stat(filepath.Join(root, dbdump.Dir))
		runs, _ := filepath.Glob(filepath.Join(p, "run-*"))
		switch {
		case p == root && err == nil:
			got = append(got, "name")
		case strings.HasPrefix(p, filepath.Join(root, "tmp")) && err != nil && len(runs) == 1:
			got = append(got, "dumps with their time")
		default:
			got = append(got, "?"+p)
		}
		return nil
	}
	if err := databases([]string{"dump"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if s := strings.Join(got, ", "); s != "dumps with their time, name" {
		t.Errorf("synced: %s", s)
	}
}
