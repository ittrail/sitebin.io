//go:build ee

package containers

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/dbexec"
	"github.com/ittrail/sitebin.io/internal/dbdump"
	"github.com/ittrail/sitebin.io/internal/ext"
)

const (
	viewA = "aaaaaaaaaaaaaaaaaaaaaaaaaa"
	viewB = "bbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// fakeDB is a database container as the Engine shows it: where it says its
// data is, and what its dump tool writes.
type fakeDB struct {
	dataDir string
	dump    string
	exit    int
	stderr  string
	err     error
	// fails is how many dumps fail before one works.
	fails int
	hang  bool
}

// dumpEngine answers the listing and the commands of a dump run.
type dumpEngine struct {
	mu      sync.Mutex
	list    []ContainerSummary
	listErr error
	dbs     map[string]*fakeDB // by container id
	running int
	most    int
	dumps   []string // container ids, in the order their dumps began
}

func (e *dumpEngine) ContainerList(context.Context, ...string) ([]ContainerSummary, error) {
	return e.list, e.listErr
}

func (e *dumpEngine) add(id, site, service, node string, db *fakeDB) {
	labels := map[string]string{labelManaged: "true", labelSite: site, labelService: service}
	if node != "" {
		labels[labelNode] = node
	}
	e.list = append(e.list, ContainerSummary{ID: id, State: "running", Labels: labels})
	if e.dbs == nil {
		e.dbs = map[string]*fakeDB{}
	}
	e.dbs[id] = db
}

func (e *dumpEngine) Exec(ctx context.Context, id string, c dbexec.Cmd) (int, error) {
	e.mu.Lock()
	db := e.dbs[id]
	e.mu.Unlock()
	if db == nil {
		return -1, fmt.Errorf("%w: no such container", dbexec.ErrNotRunning)
	}
	if db.err != nil {
		return -1, db.err
	}
	line := strings.Join(c.Argv, " ")
	if !strings.Contains(line, "mysqldump") && !strings.Contains(line, "pg_dumpall") {
		if strings.Contains(line, "psql") {
			io.WriteString(c.Stdout, `"data_directory"`+"\n")
			io.WriteString(c.Stdout, db.dataDir+"\n")
		} else {
			io.WriteString(c.Stdout, "@@datadir\n"+db.dataDir+"\n")
		}
		return 0, nil
	}
	e.mu.Lock()
	e.dumps = append(e.dumps, id)
	e.running++
	e.most = max(e.most, e.running)
	fail := db.fails > 0
	if fail {
		db.fails--
	}
	e.mu.Unlock()
	defer func() { e.mu.Lock(); e.running--; e.mu.Unlock() }()
	if db.hang {
		<-ctx.Done()
		return -1, context.Cause(ctx)
	}
	time.Sleep(5 * time.Millisecond)
	if fail {
		io.WriteString(c.Stderr, "mysqldump: Error 1412: Table definition has changed")
		return 2, nil
	}
	io.WriteString(c.Stderr, db.stderr)
	if _, err := io.WriteString(c.Stdout, db.dump); err != nil {
		return -1, err
	}
	return db.exit, nil
}

const (
	mysqlDump = "-- MySQL dump\nCREATE DATABASE `app`;\n-- Dump completed\n"
	pgDump    = "-- dump\nCREATE ROLE app;\n--\n-- PostgreSQL database cluster dump complete\n--\n\n"

	mysqlProject = "services:\n  db:\n    image: mysql-8.4\n    environment:\n      MYSQL_ROOT_PASSWORD: secret-one\n    volumes:\n      - data:/var/lib/mysql\n  web:\n    image: alpine-node-22\n    http: [3000]\n"
	pgProject    = "services:\n  db:\n    image: alpine-postgres-18\n    environment:\n      POSTGRES_PASSWORD: secret-two\n    volumes:\n      - data:/var/lib/postgresql\n"
)

func containerSite(id, compose string) ext.ContainerSite {
	return ext.ContainerSite{ViewID: id, Container: true, Enabled: true, Compose: []byte(compose)}
}

type dumpRun struct {
	eng   *dumpEngine
	cfg   DumpConfig
	sites []ext.ContainerSite
	into  string
	log   bytes.Buffer
}

func newDumpRun(t *testing.T) *dumpRun {
	t.Helper()
	data := t.TempDir()
	r := &dumpRun{eng: &dumpEngine{}, into: filepath.Join(t.TempDir(), "dumps")}
	r.cfg = DumpConfig{DataDir: data, Free: func() (uint64, error) { return 100 << 30, nil }}
	return r
}

// folder gives a site's root folder n bytes of files.
func (r *dumpRun) folder(t *testing.T, view, name string, n int) {
	t.Helper()
	d := filepath.Join(r.cfg.DataDir, "sites", view, "files", name)
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "ibdata1"), make([]byte, n), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (r *dumpRun) run(t *testing.T) {
	t.Helper()
	if err := dumpAll(context.Background(), r.eng, r.cfg, r.sites, r.into, &r.log); err != nil {
		t.Fatal(err)
	}
}

// names lists what the run wrote, "<view first letter>/<name>".
func (r *dumpRun) names(t *testing.T) []string {
	t.Helper()
	var out []string
	filepath.WalkDir(r.into, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			out = append(out, filepath.Base(filepath.Dir(p))[:1]+"/"+d.Name())
		}
		return nil
	})
	slices.Sort(out)
	return out
}

func (r *dumpRun) want(t *testing.T, want ...string) {
	t.Helper()
	if got := r.names(t); !slices.Equal(got, want) {
		t.Errorf("the run wrote %q, want %q\n%s", got, want, r.log.String())
	}
}

func TestDumpWritesEachDatabaseWhole(t *testing.T) {
	r := newDumpRun(t)
	r.eng.add("c1", viewA, "db", "", &fakeDB{dataDir: "/var/lib/mysql/", dump: mysqlDump})
	r.eng.add("c2", viewB, "db", "", &fakeDB{dataDir: "/var/lib/postgresql/18/docker", dump: pgDump})
	r.sites = []ext.ContainerSite{containerSite(viewA, mysqlProject), containerSite(viewB, pgProject)}
	r.run(t)
	r.want(t, "a/db.mysql.sql", "b/db.postgres.sql")
	b, _ := os.ReadFile(filepath.Join(r.into, viewA, "db.mysql.sql"))
	if string(b) != mysqlDump {
		t.Errorf("the dump is %q", b)
	}
	if strings.Contains(r.log.String(), "secret-") {
		t.Errorf("a password is in the log:\n%s", r.log.String())
	}
}

func TestDumpFailuresLeaveAMarkerAndNoBytes(t *testing.T) {
	for _, c := range []struct {
		name string
		db   *fakeDB
		want string
	}{
		{"the password is another one", &fakeDB{dataDir: "/var/lib/mysql/", exit: 2, stderr: "mysqldump: Got error: 1045: Access denied for user 'root'@'localhost'"}, "access-denied"},
		{"the dump is cut short", &fakeDB{dataDir: "/var/lib/mysql/", dump: "-- MySQL dump\nCREATE"}, "incomplete"},
		{"the container is gone", nil, "unreachable"},
		{"its data is elsewhere", &fakeDB{dataDir: "/srv/data/", dump: mysqlDump}, "other-folder"},
		{"the engine fails", &fakeDB{err: errors.New("docker: broken pipe")}, "failed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newDumpRun(t)
			r.eng.add("c1", viewA, "db", "", c.db)
			r.sites = []ext.ContainerSite{containerSite(viewA, mysqlProject)}
			r.run(t)
			r.want(t, "a/db.mysql.none-"+c.want)
			if fi, err := os.Stat(filepath.Join(r.into, viewA, "db.mysql.none-"+c.want)); err == nil && fi.Size() != 0 {
				t.Errorf("the marker holds %d bytes", fi.Size())
			}
		})
	}
}

// A table another connection changed while it was read fails a dump at once;
// the next one works.
func TestDumpTriesAQuickFailureOnceMore(t *testing.T) {
	r := newDumpRun(t)
	r.eng.add("c1", viewA, "db", "", &fakeDB{dataDir: "/var/lib/mysql/", dump: mysqlDump, fails: 1})
	r.eng.add("c2", viewB, "db", "", &fakeDB{dataDir: "/var/lib/mysql/", dump: mysqlDump, fails: 2})
	r.sites = []ext.ContainerSite{containerSite(viewA, mysqlProject), containerSite(viewB, mysqlProject)}
	r.run(t)
	r.want(t, "a/db.mysql.sql", "b/db.mysql.none-failed")
}

func TestDumpSaysWhyAProjectThatDoesNotRunHasNone(t *testing.T) {
	r := newDumpRun(t)
	stopped := containerSite(viewA, mysqlProject)
	stopped.Enabled = false
	r.sites = []ext.ContainerSite{stopped, containerSite(viewB, mysqlProject)}
	r.run(t)
	// viewB should run, but has no container.
	r.want(t, "a/db.mysql.none-stopped", "b/db.mysql.none-unreachable")
}

// A node of a cluster may not have all of a database in the site's files: it is in a
// replica here, or was never copied. The backup says so of that database, also when
// its project is meant to rest and with containers off, and not that its files were
// copied as they are.
func TestDumpNamesADatabaseThatIsNotInTheFiles(t *testing.T) {
	for _, off := range []bool{false, true} {
		r := newDumpRun(t)
		r.eng.add("c2", viewB, "db", "", &fakeDB{dataDir: "/var/lib/mysql/", dump: mysqlDump})
		rests := containerSite(viewA, mysqlProject)
		rests.Enabled = false
		r.sites = []ext.ContainerSite{rests, containerSite(viewB, mysqlProject)}
		record := func(site string, rec dbreplica.Record) {
			t.Helper()
			rec.Folder, rec.Service = "data", "db"
			if err := os.MkdirAll(filepath.Join(r.cfg.DataDir, "cluster", "node"), 0o700); err != nil {
				t.Fatal(err)
			}
			if _, err := dbreplica.Save(r.cfg.DataDir, site, rec); err != nil {
				t.Fatal(err)
			}
		}
		record(viewA, dbreplica.Record{Use: dbreplica.UseReplica, Data: "d-0123abcd", Exclude: true, State: dbreplica.Broken, Reason: dbreplica.ReasonDiverged})
		record(viewB, dbreplica.Record{Files: true, State: dbreplica.None})
		want := []string{"a/db.mysql.none-not-here", "b/db.mysql.sql"}
		if off {
			want = want[:1]
			if err := DumpDatabases(t.Context(), r.cfg, r.sites, r.into, &r.log); err != nil {
				t.Fatal(err)
			}
		} else {
			r.run(t)
		}
		r.want(t, want...)
		if l := r.log.String(); !strings.Contains(l, viewA+"/db: not complete in this backup: ") || strings.Contains(l, "copied as they are") {
			t.Errorf("the log says\n%s", l)
		}
		record(viewA, dbreplica.Record{Files: true, State: dbreplica.None})
		r.again(t)
		if off {
			os.RemoveAll(r.into)
			if err := DumpDatabases(t.Context(), r.cfg, r.sites, r.into, &r.log); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(r.into); !os.IsNotExist(err) {
				t.Errorf("a folder for nothing: %v", err)
			}
		} else {
			r.want(t, "a/db.mysql.none-stopped", "b/db.mysql.sql")
		}
	}
}

// What the project says of its services may be broken, or be about others: the
// folders whose database is not here are named all the same.
func TestDumpNamesADatabaseThatNoServiceHasAnyMore(t *testing.T) {
	r := newDumpRun(t)
	r.eng.add("c1", viewA, "db", "", &fakeDB{dataDir: "/var/lib/mysql/", dump: mysqlDump})
	if err := os.MkdirAll(filepath.Join(r.cfg.DataDir, "cluster", "node"), 0o700); err != nil {
		t.Fatal(err)
	}
	for site, rec := range map[string]dbreplica.Record{
		viewA: {Folder: "data", Service: "db", Use: dbreplica.UseReplica, Data: "d-0123abcd", Exclude: true, State: dbreplica.Waiting},
		viewB: {Folder: "data", Service: "db", Files: true, State: dbreplica.None},
	} {
		if _, err := dbreplica.Save(r.cfg.DataDir, site, rec); err != nil {
			t.Fatal(err)
		}
	}
	moved := strings.ReplaceAll(mysqlProject, "data:/", "data2:/")
	ran := containerSite(viewA, "services: [")
	ran.Observed.Services = []ext.ContainerService{{Name: "db", Image: "alpine-postgres-18", Volumes: []string{"data:/var/lib/postgresql"}}}
	static := ext.ContainerSite{ViewID: viewA}
	unreadable := containerSite(viewA, "")
	unreadable.ComposeErr = "permission denied"
	for name, c := range map[string]struct {
		site ext.ContainerSite
		want []string
	}{
		"one that cannot be parsed":   {containerSite(viewA, "services: ["), []string{"a/db.mysql.none-not-here"}},
		"one that cannot be read":     {unreadable, []string{"a/db.mysql.none-not-here"}},
		"one that ran PostgreSQL":     {ran, []string{"a/db.postgres.none-not-here"}},
		"the service has another one": {containerSite(viewA, moved), []string{"a/data.mysql.none-not-here", "a/db.mysql.sql"}},
		"no containers any more":      {static, []string{"a/db.mysql.none-not-here"}},
		"as it was":                   {containerSite(viewA, mysqlProject), []string{"a/db.mysql.none-not-here"}},
		"its files are here":          {containerSite(viewB, "services: ["), nil},
	} {
		t.Run(name, func(t *testing.T) {
			r.sites = []ext.ContainerSite{c.site}
			r.again(t)
			r.want(t, c.want...)
		})
	}
}

// A database that keeps its data in no folder of the site is in no backup at
// all; nothing is said about it, as there is nothing it is a copy of.
func TestDumpLeavesADatabaseWithoutAFolderAlone(t *testing.T) {
	r := newDumpRun(t)
	r.eng.add("c1", viewA, "db", "", &fakeDB{dataDir: "/var/lib/mysql/", dump: mysqlDump})
	r.sites = []ext.ContainerSite{
		containerSite(viewA, strings.Replace(mysqlProject, "    volumes:\n      - data:/var/lib/mysql\n", "", 1)),
		{ViewID: viewB, Container: true, Enabled: true, ComposeErr: "gone"},
	}
	r.run(t)
	r.want(t)
}

// In a cluster whose nodes share an Engine, another node's container of the
// same site is not this node's database.
func TestDumpAsksThisNodesContainerOnly(t *testing.T) {
	r := newDumpRun(t)
	r.cfg.Node = "n1"
	r.eng.add("other", viewA, "db", "n2", &fakeDB{dataDir: "/var/lib/mysql/", dump: "-- other\n-- Dump completed\n"})
	r.eng.add("mine", viewA, "db", "n1", &fakeDB{dataDir: "/var/lib/mysql/", dump: mysqlDump})
	r.eng.add("another", viewA, "db", "n3", &fakeDB{dataDir: "/var/lib/mysql/", dump: "-- other\n-- Dump completed\n"})
	r.sites = []ext.ContainerSite{containerSite(viewA, mysqlProject)}
	r.run(t)
	r.want(t, "a/db.mysql.sql")
	if !slices.Equal(r.eng.dumps, []string{"mine"}) {
		t.Errorf("dumped %v", r.eng.dumps)
	}
}

func TestDumpKeepsTheDiskFree(t *testing.T) {
	r := newDumpRun(t)
	r.cfg.Free = func() (uint64, error) { return dumpReserve + 10, nil }
	r.eng.add("c1", viewA, "db", "", &fakeDB{dataDir: "/var/lib/mysql/", dump: mysqlDump})
	r.sites = []ext.ContainerSite{containerSite(viewA, mysqlProject)}
	r.run(t)
	r.want(t, "a/db.mysql.none-no-room")
	if len(r.eng.dumps) != 0 {
		t.Error("a dump began without room for it")
	}
}

// What a container sends is bounded by the size of its data folder.
func TestDumpIsBoundedByTheDataFolder(t *testing.T) {
	defer func(n int64) { dumpSlack = n }(dumpSlack)
	dumpSlack = 100
	r := newDumpRun(t)
	r.folder(t, viewA, "data", 100)
	r.eng.add("c1", viewA, "db", "", &fakeDB{dataDir: "/var/lib/mysql/", dump: strings.Repeat("x", 501) + mysqlDump})
	r.sites = []ext.ContainerSite{containerSite(viewA, mysqlProject)}
	r.run(t)
	r.want(t, "a/db.mysql.none-too-large")
}

// One database that never answers costs its own time and the run's end, not
// the others' dumps: the small ones go first.
func TestDumpEndsInTime(t *testing.T) {
	defer func(a, b time.Duration) { dumpTimeout, dumpRunTimeout = a, b }(dumpTimeout, dumpRunTimeout)
	dumpTimeout, dumpRunTimeout = time.Minute, 300*time.Millisecond
	r := newDumpRun(t)
	views := []string{viewA, viewB, strings.Repeat("c", 26), strings.Repeat("d", 26)}
	for i, v := range views {
		db := &fakeDB{dataDir: "/var/lib/mysql/", dump: mysqlDump}
		if i < 2 {
			db.hang = true
			r.folder(t, v, "data", 5000)
		} else {
			r.folder(t, v, "data", 10)
		}
		r.eng.add("c"+v[:1], v, "db", "", db)
		r.sites = append(r.sites, containerSite(v, mysqlProject))
	}
	start := time.Now()
	r.run(t)
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("the run took %v", d)
	}
	r.want(t, "a/db.mysql.none-timeout", "b/db.mysql.none-timeout", "c/db.mysql.sql", "d/db.mysql.sql")
	// The run's end says nothing about these two: the next one tries them.
	r.again(t)
	if n := len(r.eng.dumps); n != 8 {
		t.Errorf("%d dumps in two runs of four databases", n)
	}
	if r.eng.most > dumpParallel {
		t.Errorf("%d dumps ran at once", r.eng.most)
	}
}

// A dump an earlier restore brought back and no start has loaded yet is what
// the database holds, whatever its files say: the backup carries it on.
func TestDumpCarriesOneThatStillWaits(t *testing.T) {
	r := newDumpRun(t)
	d := filepath.Join(r.cfg.DataDir, "db-restore", viewA)
	if err := os.MkdirAll(d, 0o700); err != nil {
		t.Fatal(err)
	}
	restored := "-- the restored one\n" + mysqlDump
	if err := os.WriteFile(filepath.Join(d, "db.mysql.sql"), []byte(restored), 0o600); err != nil {
		t.Fatal(err)
	}
	stopped := containerSite(viewA, mysqlProject)
	stopped.Enabled = false
	stopped.Restoring = map[string]time.Time{"db": modTime(t, filepath.Join(d, "db.mysql.sql"))}
	r.sites = []ext.ContainerSite{stopped}
	r.run(t)
	r.want(t, "a/db.mysql.sql")
	if b, _ := os.ReadFile(filepath.Join(r.into, viewA, "db.mysql.sql")); string(b) != restored {
		t.Errorf("the dump is %q", b)
	}
	if _, err := os.Stat(filepath.Join(d, "db.mysql.sql")); err != nil {
		t.Errorf("it no longer waits: %v", err)
	}
}

func TestDumpWithoutAnEngineStillSaysWhy(t *testing.T) {
	r := newDumpRun(t)
	r.eng.listErr = errors.New("docker: no such socket")
	r.sites = []ext.ContainerSite{containerSite(viewA, mysqlProject)}
	r.run(t)
	r.want(t, "a/db.mysql.none-unreachable")
}

func modTime(t *testing.T, p string) time.Time {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.ModTime()
}

// A dump that waits for a project whose files moved on is no copy of them. As
// long as the project has not started since the restore, its files are no good
// copy either, though it is stopped: they were copied while it was running.
func TestDumpLeavesOutAWaitingDumpThatFitsNoFiles(t *testing.T) {
	old := time.Now().Add(-240 * time.Hour)
	marker := map[string]string{"the project started since": "stopped", "no restore is waited for": "stopped"}
	for name, set := range map[string]func(t *testing.T, r *dumpRun, s *ext.ContainerSite, pending string){
		"no restore is waited for": func(_ *testing.T, _ *dumpRun, s *ext.ContainerSite, _ string) { s.Restoring = nil },
		"it is of an earlier restore": func(_ *testing.T, _ *dumpRun, s *ext.ContainerSite, _ string) {
			s.Restoring = map[string]time.Time{"db": old.Add(time.Hour)}
		},
		"it is on another node": func(t *testing.T, _ *dumpRun, _ *ext.ContainerSite, pending string) {
			if err := os.RemoveAll(pending); err != nil {
				t.Fatal(err)
			}
		},
		"the project started since": func(_ *testing.T, _ *dumpRun, s *ext.ContainerSite, _ string) {
			s.Observed.AppliedAt = old.Add(time.Hour)
		},
		"its files changed since": func(t *testing.T, r *dumpRun, _ *ext.ContainerSite, _ string) { r.folder(t, viewA, "data", 10) },
		"it lost its end": func(t *testing.T, _ *dumpRun, _ *ext.ContainerSite, pending string) {
			p := filepath.Join(pending, "db.mysql.sql")
			if err := errors.Join(os.WriteFile(p, []byte("-- MySQL dump\n"), 0o600), os.Chtimes(p, old, old)); err != nil {
				t.Fatal(err)
			}
		},
		"it was given up": func(t *testing.T, _ *dumpRun, _ *ext.ContainerSite, pending string) {
			writeAt(t, filepath.Join(pending, "db.mysql.note"), 3, old)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newDumpRun(t)
			pending := filepath.Join(r.cfg.DataDir, "db-restore", viewA)
			p := filepath.Join(pending, "db.mysql.sql")
			if err := errors.Join(os.MkdirAll(pending, 0o700), os.WriteFile(p, []byte(mysqlDump), 0o600), os.Chtimes(p, old, old)); err != nil {
				t.Fatal(err)
			}
			s := containerSite(viewA, mysqlProject)
			s.Enabled = false
			s.Restoring = map[string]time.Time{"db": old}
			set(t, r, &s, pending)
			r.sites = []ext.ContainerSite{s}
			r.run(t)
			r.want(t, "a/db.mysql.none-"+cmp.Or(marker[name], "restored"))
		})
	}
}

// The folder of a run was cleared away: the run brings it back for nobody.
func TestDumpRunEndsWithItsFolder(t *testing.T) {
	r := newDumpRun(t)
	for i := range 2 * dumpParallel { // more than run at once
		view := strings.Repeat(string(rune('a'+i)), 26)
		r.eng.add(view, view, "db", "", &fakeDB{dataDir: "/var/lib/mysql/", dump: mysqlDump})
		r.sites = append(r.sites, containerSite(view, mysqlProject))
	}
	var once sync.Once
	r.cfg.Free = func() (uint64, error) {
		once.Do(func() {
			// The dump beside this one may make its folder while the removal
			// goes on, which then leaves the run's folder. That dump comes
			// here next and waits, so a removal soon finds it alone.
			err := os.RemoveAll(r.into)
			for try := 0; err != nil && try < 100; try++ {
				time.Sleep(time.Millisecond)
				err = os.RemoveAll(r.into)
			}
			if err != nil {
				t.Errorf("clear the folder away: %v", err)
			}
		})
		return 100 << 30, nil
	}
	if err := dumpAll(context.Background(), r.eng, r.cfg, r.sites, r.into, &r.log); err == nil {
		t.Error("the run reports no error")
	}
	if _, err := os.Lstat(r.into); !os.IsNotExist(err) {
		t.Errorf("the folder is back: %v", r.names(t))
	}
}

// Of files that cannot be read nobody can say that the dump is their copy.
func TestADumpBesideUnreadableFilesIsNotCarried(t *testing.T) {
	if os.Getuid() <= 0 {
		t.Skip("needs folder modes that bind the user")
	}
	r := newDumpRun(t)
	old := time.Now().Add(-time.Hour)
	pending := filepath.Join(r.cfg.DataDir, "db-restore", viewA)
	if err := errors.Join(os.MkdirAll(pending, 0o700), os.WriteFile(filepath.Join(pending, "db.mysql.sql"), []byte(mysqlDump), 0o600)); err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(siteFiles(r.cfg.DataDir, viewA), "data", "bank")
	writeAt(t, filepath.Join(locked, "t.ibd"), 9, old)
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(locked, 0o700)
	s := containerSite(viewA, mysqlProject)
	s.Enabled = false
	s.Restoring = map[string]time.Time{"db": modTime(t, filepath.Join(pending, "db.mysql.sql"))}
	r.sites = []ext.ContainerSite{s}
	r.run(t)
	r.want(t, "a/db.mysql.none-restored")
}

// A dump counts as there from its name on: whatever takes the disk as it is
// (a power loss, a snapshot of the volume) finds it whole or not at all.
func TestADumpIsOnTheDiskBeforeItHasItsName(t *testing.T) {
	r := newDumpRun(t)
	r.eng.add("c1", viewA, "db", "", &fakeDB{dataDir: "/var/lib/mysql/", dump: mysqlDump})
	other := containerSite(viewB, mysqlProject)
	other.Enabled = false
	r.sites = []ext.ContainerSite{containerSite(viewA, mysqlProject), other}
	var mu sync.Mutex
	last := map[string][]string{} // what of the run was there at a path's last sync
	defer func(f func(string) error) { dbdump.Sync = f }(dbdump.Sync)
	dbdump.Sync = func(p string) error {
		mu.Lock()
		defer mu.Unlock()
		rel, _ := filepath.Rel(r.into, p)
		last[filepath.ToSlash(rel)] = r.names(t)
		return nil
	}
	r.run(t)
	r.want(t, "a/db.mysql.sql", "b/db.mysql.none-stopped")
	partial, ok := last[viewA+"/db.mysql.sql.partial"]
	if !ok || slices.Contains(partial, "a/db.mysql.sql") {
		t.Errorf("the dump was synced: %v, while there was %q", ok, partial)
	}
	for view, name := range map[string]string{viewA: "a/db.mysql.sql", viewB: "b/db.mysql.none-stopped"} {
		if !slices.Contains(last[view], name) {
			t.Errorf("%s was not synced after %s got its name: %q", view, name, last[view])
		}
	}
}

// again is another run, into a new folder.
func (r *dumpRun) again(t *testing.T) {
	t.Helper()
	r.into = filepath.Join(t.TempDir(), "dumps")
	r.log.Reset()
	r.run(t)
}

// A database that is not whole after the time a dump has costs that time, and
// its server the work, in every run. Only a nightly backup tries it again, or
// the first run a day later where there is none, and everyone is told.
func TestADatabaseTooSlowToDumpIsTriedOncePerDay(t *testing.T) {
	defer func(a time.Duration) { dumpTimeout = a }(dumpTimeout)
	dumpTimeout = 50 * time.Millisecond
	r := newDumpRun(t)
	slow := &fakeDB{dataDir: "/var/lib/mysql/", dump: mysqlDump, hang: true}
	r.eng.add("slow", viewA, "db", "", slow)
	r.eng.add("quick", viewB, "db", "", &fakeDB{dataDir: "/var/lib/mysql/", dump: mysqlDump})
	r.sites = []ext.ContainerSite{containerSite(viewA, mysqlProject), containerSite(viewB, mysqlProject)}
	now := time.Date(2026, 5, 1, 2, 0, 0, 0, time.UTC)
	r.cfg.Now = func() time.Time { return now }
	run := func(what string, nightly bool, tried int, want string) {
		t.Helper()
		r.cfg.Slow = nightly
		r.eng.dumps = nil
		r.again(t)
		r.want(t, want, "b/db.mysql.sql")
		if n := len(r.eng.dumps) - 1; n != tried {
			t.Errorf("%s: the slow one was dumped %d times, want %d", what, n, tried)
		}
		if strings.HasSuffix(want, "too-slow") {
			if l := r.log.String(); !strings.Contains(l, viewA+"/db: no consistent copy") || !strings.Contains(l, "50ms") || !strings.Contains(l, "sitebin backup") {
				t.Errorf("%s: the log does not say why, and when again:\n%s", what, l)
			}
		}
	}
	const none, there = "a/db.mysql.none-too-slow", "a/db.mysql.sql"
	run("the first hour", false, 1, none)
	now = now.Add(time.Hour)
	run("the next hour", false, 0, none)
	now = now.Add(time.Hour)
	run("the night", true, 1, none)
	now = now.Add(24*time.Hour + 30*time.Minute)
	run("the hour before a late nightly backup", false, 0, none)
	now = now.Add(time.Hour)
	run("no nightly backup came", false, 1, none)
	slow.hang = false
	now = now.Add(time.Hour)
	run("it got quicker, which nobody knows yet", false, 0, none)
	run("the night finds out", true, 1, there)
	run("and the hours after it dump again", false, 1, there)

	// What is not known is tried: a list that cannot be read costs one try.
	slow.hang = true
	run("slow again", false, 1, none)
	for _, list := range []string{"{", "null", ""} {
		if err := os.WriteFile(filepath.Join(r.cfg.DataDir, "tmp", slowDumps), []byte(list), 0o600); err != nil {
			t.Fatal(err)
		}
		run("a broken list, "+list, false, 1, none)
		run("and a new one", false, 0, none)
	}
	now = now.Add(-time.Hour)
	run("the clock was set back", false, 1, none)
}

// A tool that says nothing for a while waits for something, which has passed
// by the next run.
func TestADumpThatWaitedIsTriedAgain(t *testing.T) {
	defer func(a time.Duration) { dumpIdle = a }(dumpIdle)
	dumpIdle = 30 * time.Millisecond
	r := newDumpRun(t)
	r.eng.add("c1", viewA, "db", "", &fakeDB{dataDir: "/var/lib/mysql/", hang: true})
	r.sites = []ext.ContainerSite{containerSite(viewA, mysqlProject)}
	for range 2 {
		r.again(t)
		r.want(t, "a/db.mysql.none-timeout")
	}
	if n := len(r.eng.dumps); n != 2 {
		t.Errorf("%d dumps in two runs", n)
	}
}

// The site's owner and the operator read a reason in words, not as "it did
// not finish".
func TestEveryReasonHasItsWords(t *testing.T) {
	for _, p := range []string{"../../web/static/edit-backups.js", "../ui/app.js"} {
		b, err := os.ReadFile(filepath.FromSlash(p))
		if err != nil {
			t.Fatal(err)
		}
		for _, reason := range []string{string(dbexec.ReasonAccessDenied), string(dbexec.ReasonUnreachable), string(dbexec.ReasonTimeout), string(dbexec.ReasonTooLarge),
			reasonNoRoom, reasonOtherFolder, reasonTooSlow, reasonNotHere, dbdump.ReasonOutdated, dbdump.ReasonIncomplete} {
			if !bytes.Contains(b, []byte(`"`+reason+`": "`)) {
				t.Errorf("%s has no words for %q", p, reason)
			}
		}
		if limit := fmt.Sprintf("longer than %d minutes", int(dumpTimeout.Minutes())); !bytes.Contains(b, []byte(limit)) {
			t.Errorf("%s does not say %q", p, limit)
		}
	}
	if string(dbexec.ReasonIncomplete) != dbdump.ReasonIncomplete {
		t.Error("two words for one reason")
	}
}
