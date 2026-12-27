//go:build ee

package containers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/dbdump"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

// restoringSites is the fake core with dumps that wait.
type restoringSites struct {
	*fakeSites
	pending map[string][]ext.PendingDatabase
	log     []string // "new db", "swap db", "drop db", "keep db", in order
	folders []ext.DatabaseFolder
	swapErr error
	dropErr error
	newErr  error
	readErr error

	forgetErr error
	onSwap    func() // before a swap, outside the lock
}

func (s *restoringSites) PendingDatabases(id string) ([]ext.PendingDatabase, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.pending[id]), s.readErr
}
func (s *restoringSites) NewDatabaseFolder(id, service string, f ext.DatabaseFolder) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.log = append(s.log, "new "+service)
	return "db-restore/" + id + "/" + service + ".new", s.newErr
}
func (s *restoringSites) SwapDatabaseFolder(id, service string, f ext.DatabaseFolder) error {
	if s.onSwap != nil {
		s.onSwap()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.swapErr != nil {
		return s.swapErr
	}
	s.log = append(s.log, "swap "+service)
	s.folders = append(s.folders, f)
	s.forget(id, service)
	return nil
}
func (s *restoringSites) GiveUpDatabase(id, service, note string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dropErr != nil {
		return s.dropErr
	}
	s.log = append(s.log, "drop "+service)
	s.forget(id, service)
	s.pending[id] = append(s.pending[id], ext.PendingDatabase{Service: service, Note: note, At: time.Now()})
	return nil
}
func (s *restoringSites) SetAsideDatabase(id, service, note string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dropErr != nil {
		return "", s.dropErr
	}
	s.log = append(s.log, "keep "+service)
	s.forget(id, service)
	s.pending[id] = append(s.pending[id], ext.PendingDatabase{Service: service, Note: note, At: time.Now()})
	return "db-restore/" + id + "/" + service + ".unused", nil
}
func (s *restoringSites) ForgetDatabaseNotes(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.forgetErr != nil {
		return s.forgetErr
	}
	s.pending[id] = slices.DeleteFunc(s.pending[id], func(p ext.PendingDatabase) bool { return p.Note != "" })
	return nil
}
func (s *restoringSites) forget(id, service string) {
	s.pending[id] = slices.DeleteFunc(s.pending[id], func(p ext.PendingDatabase) bool { return p.Service == service })
}
func (s *restoringSites) steps() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.log, ", ")
}

type restoreRig struct {
	*rig
	sites   *restoringSites
	imports []CreateBody
	end     ContainerState // how the import ends
	status  []ext.ContainerState
}

// newRestoreRig is a rig whose site siteA waits for the dump of its db.
func newRestoreRig(t *testing.T, compose, kind string) *restoreRig {
	t.Helper()
	saved := importPoll
	importPoll = time.Millisecond
	t.Cleanup(func() { importPoll = saved })
	r := &restoreRig{rig: newRig(t), end: ContainerState{Status: "exited"}}
	r.sites = &restoringSites{fakeSites: r.rig.sites, pending: map[string][]ext.PendingDatabase{
		siteA: {{Service: "db", Kind: kind, Path: "db-restore/" + siteA + "/db." + kind + ".sql", Bytes: 1000, At: time.Now()}},
	}}
	r.m.sites = r.sites
	r.m.dataDir = t.TempDir()
	r.m.dataFree = func() (uint64, error) { return 1 << 40, nil }
	r.dumpFile(t, "db."+kind+".sql", map[string]string{"mysql": mysqlDump, "postgres": pgDump}[kind])
	r.rig.sites.add(siteA, "acct", compose)
	r.rig.sites.onSet = func(_ string, st ext.ContainerState) { r.status = append(r.status, st) }
	r.eng.importHook = func(name string, body CreateBody) ContainerState {
		// Nothing of the project runs beside the import.
		r.eng.mu.Lock()
		for n := range r.eng.containers {
			if n != name {
				t.Errorf("%s exists while the import runs", n)
			}
		}
		r.eng.mu.Unlock()
		r.imports = append(r.imports, body)
		return r.end
	}
	return r
}

// dumpFile writes what waits for siteA below name.
func (r *restoreRig) dumpFile(t *testing.T, name, content string) {
	t.Helper()
	p := filepath.Join(r.m.dataDir, "db-restore", siteA, name)
	if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o700), os.WriteFile(p, []byte(content), 0o600)); err != nil {
		t.Fatal(err)
	}
}

func (r *restoreRig) state() ext.ContainerState { return r.rig.sites.get(siteA).Observed }

func TestStartRebuildsTheDatabaseFromItsDumpFirst(t *testing.T) {
	r := newRestoreRig(t, mysqlProject, "mysql")
	// One of the project's containers is left from before the restore.
	if _, err := r.eng.ContainerCreate(context.Background(), "sb-"+siteA+"-db", CreateBody{Labels: map[string]string{labelManaged: "true", labelSite: siteA, labelService: "db"}}); err != nil {
		t.Fatal(err)
	}
	r.reconcile(t, siteA, true)
	if got := r.sites.steps(); got != "new db, swap db" {
		t.Fatalf("steps = %q", got)
	}
	if st := r.state(); st.Status != store.ContainerRunning || st.Message != "" {
		t.Errorf("state = %+v", st)
	}
	if first := r.status[0]; first.Status != store.ContainerStarting || !strings.Contains(first.Message, "db") {
		t.Errorf("while it is rebuilt the site says %+v", first)
	}
	if len(r.imports) != 1 {
		t.Fatalf("%d imports", len(r.imports))
	}
	if _, ok := r.eng.containers["sb-"+siteA+"-db"]; !ok || len(r.eng.containers) != 2 {
		t.Errorf("containers after the start: %v", r.eng.containers)
	}

	b := r.imports[0]
	if b.HostConfig.NetworkMode != "none" || b.NetworkingConfig != nil || b.HostConfig.RestartPolicy.Name != "no" {
		t.Errorf("the import is on a network or restarted: %+v", b)
	}
	if !b.HostConfig.ReadonlyRootfs || !slices.Equal(b.HostConfig.CapDrop, []string{"ALL"}) || b.HostConfig.Memory != 512<<20 || b.HostConfig.NanoCpus != 5e8 {
		t.Errorf("the import is not confined as the service is: %+v", b.HostConfig)
	}
	if b.Labels[labelSite] != siteA || b.Labels[labelManaged] != "true" || b.Labels[labelService] != "" {
		t.Errorf("labels = %v", b.Labels)
	}
	if b.Image != catalog["mysql-8.4"].Ref() || !slices.Equal(b.Entrypoint, []string{"bash", "-c", mysqlImport, "bash"}) || !slices.Equal(b.Cmd, catalog["mysql-8.4"].Cmd) {
		t.Errorf("it runs %q %q", b.Entrypoint, b.Cmd)
	}
	for _, e := range b.Env {
		if strings.Contains(e, "secret") || strings.HasPrefix(e, "MYSQL_") {
			t.Errorf("env holds %q", e)
		}
	}
	data := "/srv/sitebin/data/"
	want := []Mount{
		{Type: "bind", Source: data + "db-restore/" + siteA + "/db.new", Target: "/var/lib/mysql"},
		{Type: "bind", Source: data + "db-restore/" + siteA + "/db.mysql.sql", Target: "/sitebin/dump.sql", ReadOnly: true},
	}
	if !slices.Equal(b.HostConfig.Mounts, want) {
		t.Errorf("mounts = %+v, want %+v", b.HostConfig.Mounts, want)
	}
}

// A rebuilt server is a new server: the file that names it (auto.cnf, its
// UUID) must not outlive the rebuild, or a replica that knows the old one
// takes the new one's transactions for those it already has.
func TestRebuiltMySQLKeepsNoServerIdentity(t *testing.T) {
	r := newRestoreRig(t, mysqlProject, "mysql")
	r.reconcile(t, siteA, true)
	if len(r.sites.folders) != 1 {
		t.Fatal("no swap")
	}
	f := r.sites.folders[0]
	if f.Folder != "data" || f.Sub != "" || !slices.Contains(f.Drop, "auto.cnf") {
		t.Errorf("swapped %+v", f)
	}
	for _, p := range f.Keep {
		if ok, _ := path.Match(p, "auto.cnf"); ok {
			t.Errorf("Keep %q brings the old server's auto.cnf along", p)
		}
	}
}

func TestRebuildPostgres(t *testing.T) {
	compose := strings.Replace(pgProject, "POSTGRES_PASSWORD: secret-two", "POSTGRES_PASSWORD: secret-two\n      POSTGRES_USER: app\n      OTHER: secret-three", 1) + "      - conf:/etc/extra\n"
	r := newRestoreRig(t, compose, "postgres")
	r.reconcile(t, siteA, true)
	if got := r.sites.steps(); got != "new db, swap db" {
		t.Fatalf("steps = %q", got)
	}
	if f := r.sites.folders[0]; f.Folder != "data" || f.Sub != "18/docker" || !slices.Contains(f.Keep, "pg_hba.conf") {
		t.Errorf("swapped %+v", f)
	}
	b := r.imports[0]
	if !slices.Contains(b.Env, "POSTGRES_USER=app") || slices.ContainsFunc(b.Env, func(e string) bool { return strings.Contains(e, "secret") }) {
		t.Errorf("env = %q", b.Env)
	}
	if b.HostConfig.Tmpfs["/var/lib/postgresql"] == "" {
		t.Errorf("the image's own volume is not covered: %v", b.HostConfig.Tmpfs)
	}
	var targets []string
	for _, m := range b.HostConfig.Mounts {
		targets = append(targets, m.Target)
		if m.Target == "/etc/extra" && !m.ReadOnly {
			t.Error("the import may write into another folder of the site")
		}
	}
	slices.Sort(targets)
	if !slices.Equal(targets, []string{"/etc/extra", "/sitebin/dump.sql", "/var/lib/postgresql/18/docker"}) {
		t.Errorf("mounted at %q", targets)
	}
}

// A dump that does not load is given up: the project starts on the files the
// snapshot copied, as it did before there were dumps, and says so.
func TestRebuildThatFailsStartsOnTheFiles(t *testing.T) {
	for _, end := range []ContainerState{
		{Status: "exited", ExitCode: 93}, {Status: "exited", ExitCode: 90}, {Status: "exited", ExitCode: 1}, {Status: "exited", ExitCode: 137, OOMKilled: true}, {Status: "dead", ExitCode: 0},
	} {
		r := newRestoreRig(t, mysqlProject, "mysql")
		r.end = end
		r.reconcile(t, siteA, true)
		if got := r.sites.steps(); got != "new db, drop db" {
			t.Errorf("%+v: steps = %q", end, got)
		}
		if st := r.state(); st.Status != store.ContainerRunning || !strings.Contains(st.Message, "db") {
			t.Errorf("%+v: state = %+v", end, st)
		}
		if _, ok := r.eng.containers["sb-"+siteA+"-db"]; !ok {
			t.Errorf("%+v: the project does not run", end)
		}
	}
}

// The clients load a dump that lost its end without a word, and an empty one:
// what is missing would be missing in the database. The copied files hold it.
func TestADumpWithoutItsEndIsNotLoaded(t *testing.T) {
	long := strings.Repeat("INSERT INTO `t` VALUES (1);\n", 100)
	for name, c := range map[string]struct{ project, kind, dump string }{
		"an empty MySQL dump":             {mysqlProject, "mysql", ""},
		"an empty Postgres dump":          {pgProject, "postgres", ""},
		"cut after a statement":           {mysqlProject, "mysql", "-- MySQL dump\nCREATE DATABASE `app`;\n"},
		"cut in a long one":               {mysqlProject, "mysql", long},
		"cut in its last line":            {mysqlProject, "mysql", long + "-- Dump comple"},
		"its end is somewhere in between": {mysqlProject, "mysql", mysqlDump + long},
		"zeroes after a power loss":       {pgProject, "postgres", strings.Repeat("\x00", len(pgDump))},
		"another engine's end":            {pgProject, "postgres", mysqlDump},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRestoreRig(t, c.project, c.kind)
			r.dumpFile(t, "db."+c.kind+".sql", c.dump)
			r.reconcile(t, siteA, true)
			if got := r.sites.steps(); got != "drop db" || len(r.imports) != 0 {
				t.Errorf("steps = %q, %d imports: nothing may be built or swapped", got, len(r.imports))
			}
			if st := r.state(); st.Status != store.ContainerRunning || !strings.Contains(st.Message, "database of db runs on the files") || !strings.Contains(st.Message, "not complete") {
				t.Errorf("state = %+v", st)
			}
		})
	}
	t.Run("a long one that is whole", func(t *testing.T) {
		r := newRestoreRig(t, mysqlProject, "mysql")
		r.dumpFile(t, "db.mysql.sql", long+mysqlDump)
		r.reconcile(t, siteA, true)
		if got := r.sites.steps(); got != "new db, swap db" {
			t.Errorf("steps = %q", got)
		}
	})
	t.Run("one that cannot be read is tried again", func(t *testing.T) {
		r := newRestoreRig(t, mysqlProject, "mysql")
		p := filepath.Join(r.m.dataDir, "db-restore", siteA, "db.mysql.sql")
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
		r.reconcile(t, siteA, true)
		if st := r.state(); st.Status != store.ContainerError || r.sites.steps() != "" {
			t.Errorf("steps = %q, state = %+v", r.sites.steps(), st)
		}
	})
}

// What the project did to its folder does not change by trying again: the
// project starts on the files, and says why.
func TestRebuildIntoAFolderThatIsNoneIsGivenUp(t *testing.T) {
	for name, set := range map[string]func(*restoreRig){
		"a link in the way": func(r *restoreRig) { r.sites.newErr = fmt.Errorf("x: %w", store.ErrBadPath) },
		"changed meanwhile": func(r *restoreRig) { r.sites.swapErr = fmt.Errorf("x: %w", store.ErrBadPath) },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRestoreRig(t, mysqlProject, "mysql")
			set(r)
			r.reconcile(t, siteA, true)
			st := r.state()
			if st.Status != store.ContainerRunning || !strings.Contains(st.Message, "not an ordinary folder") {
				t.Errorf("state = %+v", st)
			}
			if !strings.HasSuffix(r.sites.steps(), "drop db") {
				t.Errorf("steps: %s", r.sites.steps())
			}
		})
	}
}

// Nothing starts while the dump still waits: a write to the old files would
// be lost when it is loaded, and a load after that would lose the write.
func TestProjectNeverStartsBesideAWaitingDump(t *testing.T) {
	for name, set := range map[string]func(*restoreRig){
		"no folder for it": func(r *restoreRig) { r.sites.newErr = errors.New("disk") },
		"the swap fails":   func(r *restoreRig) { r.sites.swapErr = errors.New("disk") },
		"it cannot be given up": func(r *restoreRig) {
			r.end = ContainerState{Status: "exited", ExitCode: 93}
			r.sites.dropErr = errors.New("disk")
		},
		"it is killed by a shutdown": func(r *restoreRig) { r.end = ContainerState{Status: "exited", ExitCode: 143} },
		"the Engine refuses":         func(r *restoreRig) { r.eng.createErr = &engineError{500, "no"} },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRestoreRig(t, mysqlProject, "mysql")
			// The state a restored meta.json carries: it ran, on this file.
			r.rig.sites.update(siteA, func(cs *ext.ContainerSite) {
				cs.Observed = ext.ContainerState{Status: store.ContainerRunning, AppliedHash: composeHash(*cs)}
			})
			set(r)
			r.reconcile(t, siteA, false)
			if len(r.eng.containers) != 0 {
				t.Errorf("containers: %v", r.eng.containers)
			}
			if st := r.state(); st.Status != store.ContainerError {
				t.Errorf("state = %+v", st)
			}
			// It is tried again, and then works.
			r.sites.newErr, r.sites.swapErr, r.sites.dropErr, r.eng.createErr = nil, nil, nil, nil
			r.end = ContainerState{Status: "exited"}
			r.m.now = func() time.Time { return time.Now().Add(2 * retryAfter) }
			r.reconcile(t, siteA, false)
			if st := r.state(); st.Status != store.ContainerRunning {
				t.Errorf("after the retry: %+v (%s)", st, r.sites.steps())
			}
		})
	}
}

func TestRebuildGivesUpADumpThatFitsNothing(t *testing.T) {
	for name, c := range map[string]struct {
		compose string
		set     func(*restoreRig)
	}{
		"the project has no such database": {compose: "services:\n  web:\n    image: alpine-node-22\n"},
		"it is another engine's":           {compose: pgProject},
		"its data is in no folder":         {compose: "services:\n  db:\n    image: mysql-8.4\n"},
		"there is no room":                 {compose: mysqlProject, set: func(r *restoreRig) { r.m.dataFree = func() (uint64, error) { return 1 << 30, nil } }},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRestoreRig(t, c.compose, "mysql")
			if c.set != nil {
				c.set(r)
			}
			r.reconcile(t, siteA, true)
			if got := r.sites.steps(); got != "drop db" {
				t.Errorf("steps = %q", got)
			}
			if st := r.state(); st.Status != store.ContainerRunning || !strings.Contains(st.Message, "database of db") {
				t.Errorf("state = %+v", st)
			}
			if len(r.imports) != 0 {
				t.Error("it was loaded all the same")
			}
		})
	}
}

// A dump that is older than the database in the folder is not loaded, but it may
// hold what that one lost: it is kept, and the log and the site's owner say so.
func TestADumpThatTheDatabaseOvertookIsKept(t *testing.T) {
	for name, c := range map[string]struct {
		set        func(*testing.T, *restoreRig)
		steps, why string
	}{
		// An older Sitebin ran it, or a run was found by its files.
		"the project ran": {steps: "keep db", why: "has already run on the database that is there", set: func(_ *testing.T, r *restoreRig) {
			r.rig.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Observed.AppliedAt = time.Now().Add(time.Hour) })
		}},
		"its files changed": {steps: "new db, keep db", why: "changed after they were restored", set: func(t *testing.T, r *restoreRig) {
			r.dbFile(t, "t.ibd", 5, time.Now().Add(time.Minute))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRestoreRig(t, mysqlProject, "mysql")
			c.set(t, r)
			restored := time.Now().Add(-3 * 24 * time.Hour)
			r.sites.pending[siteA][0].At = restored
			// What cannot be set aside waits, and the project with it.
			r.sites.dropErr = errors.New("disk")
			r.reconcile(t, siteA, true)
			if st := r.state(); st.Status != store.ContainerError || len(r.eng.containers) != 0 {
				t.Errorf("while it cannot be kept: %+v", st)
			}
			r.sites.dropErr, r.sites.log = nil, nil
			log := logged(func() { r.reconcile(t, siteA, true) })
			if got := r.sites.steps(); got != c.steps || len(r.imports) != 0 {
				t.Errorf("steps = %q, %d imports", got, len(r.imports))
			}
			st := r.state()
			if st.Status != store.ContainerRunning {
				t.Errorf("state = %+v", st)
			}
			day := restored.UTC().Format("2006-01-02")
			for _, want := range []string{"database of db", day, c.why, "30 days"} {
				if !strings.Contains(st.Message, want) {
					t.Errorf("the site does not say %q: %s", want, st.Message)
				}
			}
			lines := warnings(log, siteA)
			if len(lines) != 1 {
				t.Fatalf("logged:\n%s", log)
			}
			for _, want := range []string{"service=db", "restored=" + day, c.why, "kept=db-restore/" + siteA + "/db.unused"} {
				if !strings.Contains(lines[0], want) {
					t.Errorf("the log does not say %q: %s", want, lines[0])
				}
			}
		})
	}
}

// Neither does a start that fails before it comes to the dump change that, where
// nothing says with which file the project ran.
func TestAFailedStartMakesNoOldDumpNew(t *testing.T) {
	r := newRestoreRig(t, mysqlProject, "mysql")
	later := time.Now().Add(time.Hour)
	r.rig.sites.update(siteA, func(cs *ext.ContainerSite) {
		cs.Observed = ext.ContainerState{Status: store.ContainerError, Message: "could not start", AppliedAt: later}
	})
	r.capErr = errors.New("the plans do not answer")
	r.reconcile(t, siteA, true)
	if st := r.state(); st.Status != store.ContainerError || !st.AppliedAt.Equal(later) {
		t.Errorf("after a failed start: %+v", st)
	}
	r.capErr = nil
	r.reconcile(t, siteA, true)
	if got := r.sites.steps(); got != "keep db" || len(r.imports) != 0 {
		t.Errorf("steps = %q, %d imports", got, len(r.imports))
	}
}

// A project held for its storage starts only when its owner presses Start,
// also after a restore.
func TestWaitingDumpDoesNotStartAProjectThatIsHeld(t *testing.T) {
	r := newRestoreRig(t, mysqlProject, "mysql")
	r.rig.sites.update(siteA, func(cs *ext.ContainerSite) {
		cs.Observed = ext.ContainerState{Status: store.ContainerStopped, Message: "over", AppliedHash: composeHash(*cs)}
	})
	r.reconcile(t, siteA, false)
	if got := r.sites.steps(); got != "" || r.state().Message != "over" {
		t.Errorf("steps = %q, state = %+v", got, r.state())
	}
	r.rig.sites.update(siteA, func(cs *ext.ContainerSite) { cs.RestartSeq++ })
	r.reconcile(t, siteA, true)
	if got := r.sites.steps(); got != "new db, swap db" {
		t.Errorf("after Start: %q", got)
	}
}

// holdImport makes every import run until its container is removed, and
// answers when the first began.
func (r *restoreRig) holdImport() (began chan struct{}) {
	began = make(chan struct{})
	var once sync.Once
	r.eng.importHook = func(string, CreateBody) ContainerState {
		once.Do(func() { close(began) })
		return ContainerState{}
	}
	return began
}

// Stop ends a rebuild that runs; the dump waits for the next start.
func TestStopEndsARebuild(t *testing.T) {
	r := newRestoreRig(t, mysqlProject, "mysql")
	began := r.holdImport()
	done := make(chan struct{})
	go func() { r.reconcile(t, siteA, true); close(done) }()
	<-began
	if err := r.m.Stop(siteA); err != nil {
		t.Fatal(err)
	}
	<-done
	if st := r.state(); st.Status != store.ContainerStopped {
		t.Errorf("state = %+v", st)
	}
	if len(r.eng.containers) != 0 {
		t.Errorf("left: %v", r.eng.containers)
	}
	if got := r.sites.steps(); got != "new db" {
		t.Errorf("steps = %q", got)
	}
}

// So does a change of the cluster's writer. While it goes on no scan takes the
// rebuild up again, and when it is called off the project's next start does.
func TestSuspendEndsARebuild(t *testing.T) {
	r := newRestoreRig(t, mysqlProject, "mysql")
	began := r.holdImport()
	done := make(chan struct{})
	go func() { r.reconcile(t, siteA, true); close(done) }()
	<-began
	if err := suspendWithin(t, r.m, waitFor); err != nil {
		t.Fatal(err)
	}
	<-done
	if st := r.state(); st.Status != store.ContainerStopped || st.Message != suspendMessage {
		t.Errorf("state = %+v", st)
	}
	if got := r.eng.siteObjects(siteA); len(got) != 0 {
		t.Errorf("left: %v", got)
	}
	if got := r.m.SuspendedSites(); !slices.Equal(got, []string{siteA}) {
		t.Errorf("SuspendedSites = %v", got)
	}
	r.reconcile(t, siteA, true)
	if got := r.sites.steps(); got != "new db" {
		t.Errorf("steps while suspended = %q", got)
	}
	r.m.Unsuspend()
	r.eng.importHook = func(string, CreateBody) ContainerState { return r.end }
	r.reconcile(t, siteA, true)
	if got := r.sites.steps(); !strings.HasPrefix(got, "new db, new db, swap db") {
		t.Errorf("steps afterwards = %q", got)
	}
	if st := r.state(); st.Status != store.ContainerRunning {
		t.Errorf("state afterwards = %+v", st)
	}
}

func TestRebuildThatNeverEndsIsGivenUp(t *testing.T) {
	saved := importTimeout
	importTimeout = 50 * time.Millisecond
	defer func() { importTimeout = saved }()
	r := newRestoreRig(t, mysqlProject, "mysql")
	r.eng.importHook = nil
	r.reconcile(t, siteA, true)
	if got := r.sites.steps(); got != "new db, drop db" {
		t.Errorf("steps = %q", got)
	}
	if st := r.state(); st.Status != store.ContainerRunning || !strings.Contains(st.Message, "db") {
		t.Errorf("state = %+v", st)
	}
}

// A rebuild can take an hour: the full scan, which every site's state waits
// for, does not wait for it.
func TestFullScanDoesNotWaitForARebuild(t *testing.T) {
	r := newRestoreRig(t, mysqlProject, "mysql")
	release := make(chan struct{})
	r.eng.importHook = func(string, CreateBody) ContainerState {
		<-release
		return ContainerState{Status: "exited"}
	}
	r.rig.sites.onSet = nil
	r.rig.sites.add(siteB, "acct", "services:\n  web:\n    image: alpine-node-22\n")
	scanned := make(chan struct{})
	go func() { r.m.fullScan(context.Background()); close(scanned) }()
	select {
	case <-scanned:
	case <-time.After(10 * time.Second):
		t.Fatal("the scan waits for the rebuild")
	}
	if st := r.rig.sites.get(siteB).Observed; st.Status != store.ContainerRunning {
		t.Errorf("the other site: %+v", st)
	}
	close(release)
	for deadline := time.Now().Add(10 * time.Second); r.state().Status != store.ContainerRunning; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the rebuilt site never ran: %+v", r.state())
		}
	}
}

// What cannot be read says nothing about a project that runs.
func TestAFailedReadOfTheDumpsLeavesARunningProjectAlone(t *testing.T) {
	r := newRestoreRig(t, mysqlProject, "mysql")
	r.sites.pending = map[string][]ext.PendingDatabase{}
	r.reconcile(t, siteA, true)
	before, made := r.state(), r.eng.created
	r.sites.readErr = errors.New("open db-restore: too many open files")
	r.reconcile(t, siteA, false)
	r.m.fullScan(context.Background())
	if st := r.state(); st.Status != store.ContainerRunning || st.Message != before.Message {
		t.Errorf("one failed read: the project is %q: %s", st.Status, st.Message)
	}
	r.sites.readErr = nil
	r.m.now = func() time.Time { return time.Now().Add(2 * retryAfter) }
	r.reconcile(t, siteA, false)
	if r.eng.created != made {
		t.Errorf("the project's containers were replaced: %d made, %d before", r.eng.created, made)
	}
	// One that has yet to start does not, on files its dump may belong to.
	r.sites.readErr = errors.New("too many open files")
	r.rig.sites.update(siteA, func(cs *ext.ContainerSite) { cs.RestartSeq++ })
	r.reconcile(t, siteA, true)
	if st := r.state(); st.Status != store.ContainerError || r.eng.created != made {
		t.Errorf("started without knowing whether a dump waits: %+v", st)
	}
}

// The cluster's writer changed while a dump waited, which stayed there. The
// new one starts the project on the copied files and says so, once.
func TestANewWriterSaysWhichDumpStayedBehind(t *testing.T) {
	r := newRestoreRig(t, mysqlProject, "mysql")
	restored := time.Now()
	r.sites.pending[siteA] = []ext.PendingDatabase{{Service: "db", Note: dbdump.MissingNote("db"), At: restored}}
	r.rig.sites.update(siteA, func(cs *ext.ContainerSite) {
		cs.Observed = ext.ContainerState{Status: store.ContainerStopped, Message: suspendMessage, AppliedAt: restored.Add(-time.Hour)}
		cs.RestartSeq++
	})
	log := logged(func() { r.reconcile(t, siteA, true) })
	if len(r.imports) != 0 {
		t.Errorf("%d imports of no dump", len(r.imports))
	}
	if got := warnings(log, siteA); len(got) != 1 || !strings.Contains(got[0], "the database of db runs on the files the backup copied") {
		t.Errorf("the operator reads %q", got)
	}
	st := r.state()
	if st.Status != store.ContainerRunning || !strings.Contains(st.Message, "the database of db runs on the files the backup copied") || !strings.Contains(st.Message, "restore the version again") {
		t.Errorf("the site says %s %q", st.Status, st.Message)
	}
	if left := r.sites.pending[siteA]; len(left) != 0 {
		t.Errorf("not forgotten: %+v", left)
	}
	r.m.now = func() time.Time { return time.Now().Add(time.Minute) }
	r.rig.sites.update(siteA, func(cs *ext.ContainerSite) { cs.RestartSeq++ })
	log = logged(func() { r.reconcile(t, siteA, false) })
	if st := r.state(); st.Status != store.ContainerRunning || st.Message != "" || len(warnings(log, siteA)) != 0 {
		t.Errorf("after a restart: %s %q, and the log %q", st.Status, st.Message, warnings(log, siteA))
	}
}

// The owner is told which database runs on the copied files, however many
// tries the start needs, and is told it once.
func TestTheNoteOnAGivenUpDumpOutlivesARetry(t *testing.T) {
	retry := func(r *restoreRig, more time.Duration) {
		r.m.now = func() time.Time { return time.Now().Add(more) }
		r.reconcile(t, siteA, false)
	}
	for name, forget := range map[string]error{"": nil, "and the note cannot be removed": errors.New("disk")} {
		t.Run("the start fails after it"+name, func(t *testing.T) {
			r := newRestoreRig(t, mysqlProject, "mysql")
			r.sites.forgetErr = forget
			r.eng.importHook = func(string, CreateBody) ContainerState {
				r.eng.mu.Lock()
				r.eng.createErr = &engineError{500, "busy"} // for the project's own
				r.eng.mu.Unlock()
				return ContainerState{Status: "exited", ExitCode: 93}
			}
			r.reconcile(t, siteA, true)
			if st := r.state(); st.Status != store.ContainerError {
				t.Fatalf("state = %+v", st)
			}
			r.eng.createErr = nil
			retry(r, 2*retryAfter)
			if st := r.state(); st.Status != store.ContainerRunning || !strings.Contains(st.Message, "database of db") {
				t.Errorf("it runs on the copied files (%s) and says %q", r.sites.steps(), st.Message)
			}
			if left := r.sites.pending[siteA]; (len(left) == 0) != (forget == nil) {
				t.Errorf("the notes after they were said: %+v", left)
			}
			r.rig.sites.update(siteA, func(cs *ext.ContainerSite) { cs.RestartSeq++ })
			retry(r, 3*retryAfter)
			if st := r.state(); st.Status != store.ContainerRunning || st.Message != "" {
				t.Errorf("after a restart: %+v", st)
			}
		})
	}
	t.Run("another database is tried again", func(t *testing.T) {
		r := newRestoreRig(t, mysqlProject+"  db2:\n    image: mysql-8.4\n    volumes:\n      - data2:/var/lib/mysql\n", "mysql")
		r.sites.pending[siteA] = append(r.sites.pending[siteA], ext.PendingDatabase{Service: "db2", Kind: "mysql", Path: "db-restore/" + siteA + "/db2.mysql.sql", Bytes: 1000, At: time.Now()})
		r.dumpFile(t, "db2.mysql.sql", mysqlDump)
		ends := []ContainerState{{Status: "exited", ExitCode: 93}, {Status: "exited", ExitCode: 143}, {Status: "exited"}}
		r.eng.importHook = func(string, CreateBody) ContainerState {
			st := ends[0]
			ends = ends[1:]
			return st
		}
		r.reconcile(t, siteA, true)
		retry(r, 2*retryAfter)
		if st := r.state(); st.Status != store.ContainerRunning || !strings.Contains(st.Message, "database of db runs") || strings.Contains(st.Message, "db2") {
			t.Errorf("steps %s: %+v", r.sites.steps(), st)
		}
	})
}

// dbFile writes n bytes into a file of siteA's data folder, at its time.
func (r *restoreRig) dbFile(t *testing.T, name string, n int, at time.Time) {
	t.Helper()
	writeAt(t, filepath.Join(siteFiles(r.m.dataDir, siteA), "data", name), n, at)
}

func writeAt(t *testing.T, p string, n int, at time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.WriteFile(p, make([]byte, n), 0o600), os.Chtimes(p, at, at)); err != nil {
		t.Fatal(err)
	}
}

// An import writes to the disk all sites share. What the database had bounds
// it, and what the disk has left.
func TestAnImportIsBounded(t *testing.T) {
	const gib = 1 << 30
	for name, c := range map[string]struct {
		copied, grows int64
		free          uint64
		says          string
	}{
		"it fills the disk":                      {copied: gib, grows: 2 * gib, free: gib - 1, says: "ran out of disk space"},
		"it outgrows a small database":           {copied: 200 << 20, grows: 5 * gib, free: 100 * gib, says: "far beyond the size"},
		"it outgrows a large one":                {copied: 10 * gib, grows: 35 * gib, free: 100 * gib, says: "far beyond the size"},
		"a small one with large logs":            {copied: 200 << 20, grows: 4 * gib, free: 100 * gib},
		"a large one, packed half as densely":    {copied: 10 * gib, grows: 30 * gib, free: 100 * gib},
		"the disk is as full as it was reserved": {copied: gib, grows: gib, free: gib + 1},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRestoreRig(t, mysqlProject, "mysql")
			// Told, not written: only some file systems store an empty file of
			// this size for nothing.
			sizes := map[string]int64{filepath.Join(siteFiles(r.m.dataDir, siteA), "data"): c.copied}
			r.m.sizeOf = func(dir, name string) int64 { return sizes[filepath.Join(dir, name)] }
			free := uint64(200 * gib)
			r.m.dataFree = func() (uint64, error) { return free, nil }
			polls := 0
			r.eng.importHook = func(string, CreateBody) ContainerState {
				polls++
				free = c.free
				sizes[filepath.Join(r.m.dataDir, "db-restore", siteA, "db.new")] = c.grows
				if polls > 5 {
					return ContainerState{Status: "exited"}
				}
				return ContainerState{}
			}
			r.reconcile(t, siteA, true)
			st := r.state()
			if st.Status != store.ContainerRunning || !strings.Contains(st.Message, c.says) || (st.Message == "") != (c.says == "") {
				t.Errorf("after %d polls: %+v", polls, st)
			}
			if c.says != "" && polls > 2 {
				t.Errorf("it went on for %d polls", polls)
			}
		})
	}
}

// A dump stands for the files a restore brought. Once those have changed, it
// would take the database back behind what happened since.
func TestADumpIsNotLoadedOverFilesThatChanged(t *testing.T) {
	past := time.Now().Add(-48 * time.Hour)
	for name, c := range map[string]struct {
		before, during func(*testing.T, *restoreRig)
		steps          string
		loads          int
	}{
		"they are as restored": {steps: "new db, swap db", loads: 1},
		"a server without a record wrote": {steps: "new db, keep db", before: func(t *testing.T, r *restoreRig) {
			r.dbFile(t, "deep/t.ibd", 5, time.Now().Add(time.Minute))
		}},
		"an upload came while it was loaded": {steps: "new db, keep db", loads: 1, during: func(t *testing.T, r *restoreRig) {
			r.dbFile(t, "t.ibd", 5, time.Now().Add(time.Minute))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRestoreRig(t, mysqlProject, "mysql")
			r.dbFile(t, "ibdata1", 10, past)
			// The site's other files are no part of it.
			writeAt(t, filepath.Join(siteFiles(r.m.dataDir, siteA), "app", "server.js"), 5, time.Now().Add(time.Minute))
			if c.before != nil {
				c.before(t, r)
			}
			loads := 0
			r.eng.importHook = func(string, CreateBody) ContainerState {
				loads++
				if c.during != nil {
					c.during(t, r)
				}
				return ContainerState{Status: "exited"}
			}
			r.reconcile(t, siteA, true)
			if got := r.sites.steps(); got != c.steps || loads != c.loads {
				t.Errorf("steps = %q, want %q; loaded %d times", got, c.steps, loads)
			}
			if st := r.state(); st.Status != store.ContainerRunning || strings.Contains(st.Message, "changed after they were restored") != strings.Contains(c.steps, "keep") {
				t.Errorf("state = %+v", st)
			}
		})
	}
}

// Where the file system keeps the project's storage limit, a rebuilt database
// moves in under the one of today's plan. All files are gone through after it,
// and what wrote them had the project's profile.
func TestARebuiltDatabaseCountsInTheProjectsLimit(t *testing.T) {
	r := newRestoreRig(t, mysqlProject, "mysql")
	b := &quotaBook{set: map[string]fileQuota{siteA: {1, 1}}}
	r.m.cfg.Quotas, r.m.cfg.KeepQuotas = b, true
	walked := 0
	r.sites.onSwap = func() {
		if q := b.of(siteA); q.bytes <= 1<<30 {
			t.Errorf("it moves in under a limit of %d bytes", q.bytes)
		}
		b.mu.Lock()
		walked = b.walks
		b.mu.Unlock()
	}
	r.reconcile(t, siteA, true)
	if got := r.sites.steps(); got != "new db, swap db" {
		t.Fatalf("steps = %q", got)
	}
	if st := r.state(); st.Status != store.ContainerRunning {
		t.Errorf("state = %+v", st)
	}
	if b.walks <= walked {
		t.Error("the files were not gone through once the database was in place")
	}
	if with, without := r.confinedServices(siteA); with != 2 || without != 0 {
		t.Errorf("%d containers with the profile, %d without", with, without)
	}
	if len(r.imports) != 1 || r.imports[0].Labels[labelConfined] == "" ||
		!slices.ContainsFunc(r.imports[0].HostConfig.SecurityOpt, func(s string) bool { return strings.HasPrefix(s, "seccomp=") }) {
		t.Error("the import ran without the profile")
	}
}

// A database that does not fit into the project's storage starts nothing, and
// waits for the owner to make room.
func TestARebuiltDatabaseThatIsTooLarge(t *testing.T) {
	for name, set := range map[string]func(r *restoreRig){
		"for the file system": func(r *restoreRig) { r.sites.swapErr = fmt.Errorf("x: %w", store.ErrTooLarge) },
		"for the plan": func(r *restoreRig) {
			r.sites.onSwap = func() {
				r.rig.sites.mu.Lock()
				r.rig.sites.bytes[siteA] = 2 << 30
				r.rig.sites.mu.Unlock()
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRestoreRig(t, mysqlProject, "mysql")
			set(r)
			r.reconcile(t, siteA, true)
			st := r.state()
			if st.Status != store.ContainerError || !strings.Contains(st.Message, "free some space and press Start") {
				t.Errorf("state = %+v", st)
			}
			if len(r.eng.containers) != 0 {
				t.Errorf("it runs: %v", r.eng.containers)
			}
			r.reconcile(t, siteA, false)
			if len(r.imports) != 1 {
				t.Errorf("%d imports: it was tried again without a Start", len(r.imports))
			}

			r.sites.swapErr, r.sites.onSwap = nil, nil
			r.rig.sites.mu.Lock()
			delete(r.rig.sites.bytes, siteA)
			r.rig.sites.mu.Unlock()
			r.start(t)
			if st := r.state(); st.Status != store.ContainerRunning {
				t.Errorf("with room and a Start: %+v", st)
			}
		})
	}
}

// The scans look before they end what goes on: a list read before an owner
// pressed Start says nothing about the rebuild that began since.
func TestAnOldListDoesNotEndARebuild(t *testing.T) {
	r := newRestoreRig(t, mysqlProject, "mysql")
	began, release := make(chan struct{}), make(chan struct{})
	r.eng.importHook = func(string, CreateBody) ContainerState {
		select {
		case <-began:
		default:
			close(began)
		}
		select {
		case <-release:
			return ContainerState{Status: "exited"}
		default:
			return ContainerState{Status: "running", Running: true}
		}
	}
	old := asRead(r.rig.sites.get(siteA))
	r.rig.sites.update(siteA, func(cs *ext.ContainerSite) { cs.RestartSeq++ })
	done := make(chan struct{})
	go func() { r.reconcile(t, siteA, true); close(done) }()
	<-began
	r.m.holdOff(context.Background(), old, "full")
	r.m.removeOrphan(context.Background(), siteA)
	close(release)
	<-done
	if got := r.sites.steps(); got != "new db, swap db" {
		t.Errorf("steps = %q", got)
	}
	if st := r.state(); st.Status != store.ContainerRunning {
		t.Errorf("state = %+v", st)
	}
}

// What runs when a rebuild begins ends as it always does: the app first, and
// the database with the time to write out what it holds.
func TestARebuildGivesTheRunningDatabaseItsTime(t *testing.T) {
	r := newRestoreRig(t, mysqlProject, "mysql")
	waiting := r.sites.pending
	r.sites.pending = map[string][]ext.PendingDatabase{}
	r.reconcile(t, siteA, true)
	if st := r.state(); st.Status != store.ContainerRunning {
		t.Fatalf("state = %+v", st)
	}
	r.sites.pending = waiting
	r.sites.pending[siteA][0].At = time.Now().Add(time.Minute)
	r.start(t)
	if got := r.sites.steps(); got != "new db, swap db" {
		t.Fatalf("steps = %q", got)
	}
	want := []stopped{{containerName(siteA, "web"), appGrace}, {containerName(siteA, "db"), dbGrace}}
	if !slices.Equal(r.eng.stops, want) {
		t.Errorf("stops = %v, want %v", r.eng.stops, want)
	}
}
