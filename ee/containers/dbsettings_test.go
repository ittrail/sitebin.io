//go:build ee

package containers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/dbexec"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

// ---- an Engine whose databases answer ----

const (
	fakeUUID    = "3e11fa47-71ca-11e1-9e33-c80aa9429562"
	goodAnswer  = fakeUUID + "\t8.4.11\t1\tON\tROW\t1\t1\t/var/lib/mysql/\t3306\tTLSv1.2,TLSv1.3\t0\nbinlog.000003\t157\t\t\t\n"
	noObstacle  = "0\n"
	resetByHand = "SET SESSION lock_wait_timeout=5; RESET BINARY LOGS AND GTIDS;"
)

var testSecret = []byte("the instance secret of a test")

// asked is one question to a database.
type asked struct{ container, password, statements string }

// databaseEngine is the fake Engine with containers that can be inspected and
// databases that answer.
type databaseEngine struct {
	*fakeEngine
	ips      map[string]string // "container name|network" -> address
	started  map[string]time.Time
	restarts map[string]int
	asks     []asked
	argv     [][]string
	until    []time.Time // the deadline of each question
	// answer is what the server in a container says to a line of statements:
	// its output, or "ERROR …" and an exit code of 1.
	answer func(name, statements string) (string, error)
	// startErr is what the Engine says to the start of a container, and
	// inspectErr to a question about one.
	startErr   func(body CreateBody) error
	inspectErr error
}

func (e *databaseEngine) ContainerInspect(ctx context.Context, id string) (Inspect, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.inspectErr != nil {
		return Inspect{}, e.inspectErr
	}
	c := e.byID(id)
	if c == nil {
		return Inspect{}, &engineError{404, "No such container: " + id}
	}
	in := Inspect{ID: c.id, Name: "/" + c.name, RestartCount: e.restarts[c.name]}
	in.State = ContainerState{Status: c.state, Running: c.state != "exited" && c.state != "created", StartedAt: e.started[c.name]}
	in.Config.Entrypoint, in.Config.Cmd = c.body.Entrypoint, c.body.Cmd
	in.NetworkSettings.Networks = map[string]Endpoint{}
	for _, n := range c.nets {
		in.NetworkSettings.Networks[n] = Endpoint{IPAddress: e.ips[c.name+"|"+n]}
	}
	return in, nil
}

func (e *databaseEngine) ContainerStart(ctx context.Context, id string) error {
	e.mu.Lock()
	body := e.byID(id).body
	e.mu.Unlock()
	if e.startErr != nil {
		if err := e.startErr(body); err != nil {
			return err
		}
	}
	return e.fakeEngine.ContainerStart(ctx, id)
}

func (e *databaseEngine) Exec(ctx context.Context, id string, cmd dbexec.Cmd) (int, error) {
	e.mu.Lock()
	c := e.byID(id)
	e.mu.Unlock()
	if c == nil || c.state != "running" {
		return -1, dbexec.ErrNotRunning
	}
	lines := strings.Split(string(cmd.Stdin), "\n")
	if len(lines) != 3 || lines[2] != "" {
		return -1, fmt.Errorf("the script reads two lines, not %d", len(lines)-1)
	}
	e.mu.Lock()
	e.asks = append(e.asks, asked{c.name, lines[0], lines[1]})
	e.argv = append(e.argv, cmd.Argv)
	until, _ := ctx.Deadline()
	e.until = append(e.until, until)
	answer := e.answer
	e.mu.Unlock()
	out, err := answer(c.name, lines[1])
	if err != nil {
		return -1, err
	}
	if strings.HasPrefix(out, "ERROR ") {
		fmt.Fprintf(cmd.Stderr, "mysql: [Warning] something\n%s\n", out)
		return 1, nil
	}
	if _, err := cmd.Stdout.Write([]byte(out)); err != nil {
		return -1, err
	}
	return 0, nil
}

// answerWell is a database that has the settings, and nothing in the way.
func answerWell(_, statements string) (string, error) {
	switch statements {
	case settingsQuery:
		return goodAnswer, nil
	case obstacleQuery, readersQuery:
		return noObstacle, nil
	}
	return "", nil
}

// statements are the lines a database was asked.
func (e *databaseEngine) statements(name string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	for _, a := range e.asks {
		if a.container == name {
			out = append(out, a.statements)
		}
	}
	return out
}

// databaseRig is a cluster's writer with the setting on.
type databaseRig struct {
	*rig
	eng    *databaseEngine
	opened []string
	time   time.Time
}

func newDatabaseRig(t *testing.T) *databaseRig {
	t.Helper()
	r := &databaseRig{time: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	r.rig = newRigCfg(t, func(c *Config) {
		c.Node = "node-a"
		c.Databases = DatabaseConfig{On: true, Secret: testSecret, OpenStreams: func(site, service string) {
			r.opened = append(r.opened, site+"/"+service)
		}}
	})
	r.eng = &databaseEngine{fakeEngine: r.rig.eng, ips: map[string]string{}, started: map[string]time.Time{}, restarts: map[string]int{}}
	r.eng.answer = answerWell
	r.m.eng = r.eng
	r.m.uid, r.m.gid = 1000, 1000
	r.m.now = func() time.Time { return r.time }
	r.m.dataDir = t.TempDir()
	if err := os.MkdirAll(filepath.Join(r.m.dataDir, "cluster", "node"), 0o700); err != nil {
		t.Fatal(err)
	}
	return r
}

// run starts a project and gives its containers an address and a start.
func (r *databaseRig) run(t *testing.T, site, compose string) {
	t.Helper()
	r.sites.add(site, "acct", compose)
	r.again(t, site)
}

// again starts a project again, as its owner does.
func (r *databaseRig) again(t *testing.T, site string) {
	t.Helper()
	r.time = r.time.Add(time.Hour)
	r.sites.update(site, func(cs *ext.ContainerSite) { cs.RestartSeq++ })
	r.reconcile(t, site, true)
	if st := r.sites.get(site).Observed; st.Status != store.ContainerRunning {
		t.Fatalf("not running: %+v", st)
	}
	r.up(site)
}

// scan is a whole pass over the projects, with the look at their databases that
// it leaves running.
func (r *databaseRig) scan() {
	r.m.fullScan(context.Background())
	r.looked()
}

// looked waits for the end of a look.
func (r *databaseRig) looked() {
	for {
		r.m.mu.Lock()
		watching := r.m.watching
		r.m.mu.Unlock()
		if !watching {
			return
		}
		time.Sleep(time.Millisecond)
	}
}

func (r *databaseRig) up(site string) {
	r.eng.mu.Lock()
	defer r.eng.mu.Unlock()
	for name, c := range r.eng.containers {
		if c.body.Labels[labelSite] == site {
			r.eng.started[name] = r.time
			for i, n := range c.nets {
				r.eng.ips[name+"|"+n] = fmt.Sprintf("192.0.2.%d", 10*len(r.eng.ips)+i+1)
			}
		}
	}
}

func (r *databaseRig) body(t *testing.T, site, service string) CreateBody {
	t.Helper()
	r.eng.mu.Lock()
	defer r.eng.mu.Unlock()
	c := r.eng.containers[containerName(site, service)]
	if c == nil {
		t.Fatalf("no container for %s", service)
	}
	return c.body
}

func (r *databaseRig) hasSettings(t *testing.T, site, service string) bool {
	t.Helper()
	b := r.body(t, site, service)
	in := Inspect{}
	in.Config.Entrypoint, in.Config.Cmd = b.Entrypoint, b.Cmd
	with := hasSettings(in)
	mounted := slices.ContainsFunc(b.HostConfig.Mounts, func(m Mount) bool { return m.Target == "/etc/sitebin" })
	if with != mounted || with != (len(b.Entrypoint) > 0) {
		t.Errorf("%s has the settings in part: %+v", service, b)
	}
	return with
}

func (r *databaseRig) file(site, folder, name string) string {
	return filepath.Join(r.m.dataDir, "cluster", "node", "databases", site, folder, name)
}

func (r *databaseRig) note(t *testing.T, n dbreplica.Note) (string, bool) {
	t.Helper()
	text, there, err := dbreplica.ReadNote(r.m.dataDir, siteA, "data", n)
	if err != nil {
		t.Fatal(err)
	}
	return text, there
}

// resets counts how often siteA's database was told to begin its history again.
func (r *databaseRig) resets() (n int) {
	for _, s := range r.eng.statements(containerName(siteA, "db")) {
		if strings.Contains(s, "RESET BINARY LOGS AND GTIDS;") {
			n++
		}
	}
	return n
}

// unbroken is what siteA's record says of its database's history.
func (r *databaseRig) unbroken(t *testing.T) bool {
	t.Helper()
	for _, s := range r.sites.get(siteA).Observed.Services {
		if s.Name == "db" {
			return s.Unbroken
		}
	}
	t.Fatal("no database in the record")
	return false
}

// vouched waits until the record has the word that siteA's database has a
// history without a gap: a scan's look asks the server, the next scan records it.
func (r *databaseRig) vouched(t *testing.T) {
	t.Helper()
	r.scan()
	r.scan()
	if !r.unbroken(t) {
		t.Fatal("no word for a history without a gap")
	}
}

// settings is what every database says of its settings from now on.
func (r *databaseRig) settings(answer string) {
	r.eng.answer = func(name, statements string) (string, error) {
		if statements == settingsQuery {
			return answer, nil
		}
		return answerWell(name, statements)
	}
}

// newWriter is another node that becomes the writer: it has the sites' records
// and files, and nothing that this one noted.
func (r *databaseRig) newWriter(t *testing.T, node string) {
	t.Helper()
	r.m.dataDir, r.m.cfg.Node, r.m.databases = t.TempDir(), node, nil
	if err := os.MkdirAll(filepath.Join(r.m.dataDir, "cluster", "node"), 0o700); err != nil {
		t.Fatal(err)
	}
	r.eng.mu.Lock()
	clear(r.eng.containers)
	r.eng.mu.Unlock()
}

// readOnly makes the node's own files impossible to write, until the function
// it returns is called.
func (r *databaseRig) readOnly(t *testing.T) (writable func()) {
	t.Helper()
	dir := filepath.Join(r.m.dataDir, "cluster", "node")
	if err := os.Rename(dir, dir+".away"); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := os.Rename(dir+".away", dir); err != nil {
			t.Fatal(err)
		}
	}
}

// look is one look at siteA's databases.
func (r *databaseRig) look() {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	r.m.checkDatabases(ctx, siteA)
}

// kicked does what the manager's loop does with the projects a look wants
// started again, and counts them.
func (r *databaseRig) kicked() (n int) {
	for {
		select {
		case id := <-r.m.kick:
			n++
			r.m.reconcileID(context.Background(), id, true)
			r.up(id)
		default:
			return n
		}
	}
}

func (r *databaseRig) ready(t *testing.T, site, service string) (DatabaseSource, dbreplica.Reason) {
	t.Helper()
	src, reason, err := r.m.ReplicationReady(context.Background(), site, service)
	if err != nil {
		t.Fatalf("ReplicationReady: %v", err)
	}
	return src, reason
}

// project is a compose file with one MySQL called db, its data in the folder
// data, and what is added to the service.
func project(more string) string {
	return "services:\n  db:\n    image: mysql-8.4\n    volumes:\n      - data:/var/lib/mysql\n" + more
}

const postgresProject = `services:
  pg:
    image: alpine-postgres-18
    environment:
      POSTGRES_PASSWORD: secret
    volumes:
      - pgdata:/var/lib/postgresql/18/docker
`

// ---- which can have a replica ----

func TestCandidateOf(t *testing.T) {
	command := func(words ...string) string {
		b, _ := json.Marshal(words)
		return project("    command: " + string(b) + "\n")
	}
	cases := []struct {
		name, compose string
		want          candidate
		reason        dbreplica.Reason
	}{
		{"no command", project(""), candidate{"db", "data", 3306}, ""},
		{"mysqld", command("mysqld"), candidate{"db", "data", 3306}, ""},
		{"mysqld and options", command("mysqld", "--character-set-server=utf8mb4", "--sql-mode", "", "--max_connections=200",
			"--lower-case-table-names=1", "--log-bin-trust-function-creators=1", "--skip-name-resolve", "--log-bin=own", "--port-open-timeout=0"),
			candidate{"db", "data", 3306}, ""},
		{"only options", command("--performance-schema=ON"), candidate{"db", "data", 3306}, ""},
		{"options as a string", project("    command: --innodb-buffer-pool-size=64M --skip-log-bin\n"), candidate{"db", "data", 3306}, ""},
		{"a port", command("mysqld", "--port=3307"), candidate{"db", "data", 3307}, ""},
		{"a port apart", command("mysqld", "--port", "3307"), candidate{"db", "data", 3307}, ""},
		{"the last port", command("mysqld", "-P3307", "-P", "3308"), candidate{"db", "data", 3308}, ""},
		{"no port", command("mysqld", "--port=x"), candidate{"db", "data", 3306}, ""},
		{"a port in the environment", project("    environment:\n      MYSQL_TCP_PORT: 3309\n"), candidate{"db", "data", 3309}, ""},
		{"settings mounted", project("      - conf:/etc/mysql/conf.d:ro\n"), candidate{"db", "data", 3306}, ""},

		{"a shell", command("sh", "-c", "exec docker-entrypoint.sh mysqld"), candidate{"db", "data", 3306}, dbreplica.ReasonWrapper},
		{"a path", command("/usr/sbin/mysqld"), candidate{"db", "data", 3306}, dbreplica.ReasonWrapper},
		{"the end of the options", command("mysqld", "--"), candidate{"db", "data", 3306}, dbreplica.ReasonWrapper},

		{"init file", command("mysqld", "--init-file=/x.sql"), candidate{"db", "data", 3306}, dbreplica.ReasonOwnInitFile},
		{"init file apart", command("mysqld", "--init-file", "/x.sql"), candidate{"db", "data", 3306}, dbreplica.ReasonOwnInitFile},
		{"init_file", command("--init_file=/x.sql"), candidate{"db", "data", 3306}, dbreplica.ReasonOwnInitFile},
		{"loose init file", command("--loose-init-file=/x.sql"), candidate{"db", "data", 3306}, dbreplica.ReasonOwnInitFile},
		{"loose_init_file", command("--loose_init_file=/x.sql"), candidate{"db", "data", 3306}, dbreplica.ReasonOwnInitFile},
		{"its beginning", command("--init-f=/x.sql"), candidate{"db", "data", 3306}, dbreplica.ReasonOwnInitFile},
		{"another data folder", command("mysqld", "--datadir=/data"), candidate{"db", "data", 3306}, dbreplica.ReasonOwnDatadir},
		{"its short form", command("mysqld", "-h", "/data"), candidate{"db", "data", 3306}, dbreplica.ReasonOwnDatadir},
		{"behind another letter", command("mysqld", "-vh/data"), candidate{"db", "data", 3306}, dbreplica.ReasonOwnDatadir},
		{"a filtered log", command("mysqld", "--binlog-do-db=a"), candidate{"db", "data", 3306}, dbreplica.ReasonFilteredLog},
		{"the other filter", command("mysqld", "--binlog_ignore_db=a"), candidate{"db", "data", 3306}, dbreplica.ReasonFilteredLog},
		{"a filter of a replica", command("mysqld", "--replicate-wild-ignore-table=a.%"), candidate{"db", "data", 3306}, dbreplica.ReasonFilteredLog},
		{"an id for a replication", command("mysqld", "--server_id=2"), candidate{"db", "data", 3306}, dbreplica.ReasonOwnReplication},
		{"fewer bits for it", command("mysqld", "--server-id-bits=8"), candidate{"db", "data", 3306}, dbreplica.ReasonOwnReplication},
		{"a log of a replica", command("mysqld", "--relay-log=x"), candidate{"db", "data", 3306}, dbreplica.ReasonOwnReplication},
		{"another option of one", command("mysqld", "--relay_log_recovery"), candidate{"db", "data", 3306}, dbreplica.ReasonOwnReplication},
		{"a group", command("mysqld", "--loose-group_replication_start_on_boot=ON"), candidate{"db", "data", 3306}, dbreplica.ReasonOwnReplication},

		{"no folder", "services:\n  db:\n    image: mysql-8.4\n", candidate{"db", "", 3306}, dbreplica.ReasonNoVolume},
		{"a folder above", "services:\n  db:\n    image: mysql-8.4\n    volumes: [\"data:/var/lib\"]\n", candidate{"db", "data", 3306}, dbreplica.ReasonNoVolume},
		{"a folder below", project("      - logs:/var/lib/mysql/logs\n"), candidate{"db", "data", 3306}, dbreplica.ReasonNoVolume},
		{"read-only", "services:\n  db:\n    image: mysql-8.4\n    volumes: [\"data:/var/lib/mysql:ro\"]\n", candidate{"db", "", 3306}, dbreplica.ReasonNoVolume},
		{"two services on one folder", project("  app:\n    image: alpine-node-22\n    volumes: [\"data:/db:ro\"]\n"), candidate{"db", "data", 3306}, dbreplica.ReasonSharedVolume},
		{"a mount at /etc/sitebin", project("      - conf:/etc/sitebin\n"), candidate{"db", "data", 3306}, dbreplica.ReasonMountInTheWay},
		{"in it", project("      - conf:/etc/sitebin/x\n"), candidate{"db", "data", 3306}, dbreplica.ReasonMountInTheWay},
		{"above it", project("      - conf:/etc\n"), candidate{"db", "data", 3306}, dbreplica.ReasonMountInTheWay},

		{"PostgreSQL", postgresProject, candidate{"pg", "pgdata", 0}, dbreplica.ReasonPostgres},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := ReplicaDatabases([]byte(c.compose))
			if err != nil || len(got) != 1 {
				t.Fatalf("%d databases, %v", len(got), err)
			}
			if got[0].candidate != c.want || got[0].Reason != c.reason {
				t.Errorf("%+v (%s), want %+v (%s)", got[0].candidate, got[0].Reason, c.want, c.reason)
			}
		})
	}
	// What one end of a replication says of it counts for the other.
	two, err := ReplicaDatabases([]byte(project("  copy:\n    image: mysql-8.4\n    command: --server-id=2\n    volumes: [\"own:/var/lib/mysql\"]\n" + strings.TrimPrefix(postgresProject, "services:\n"))))
	if err != nil || len(two) != 3 || two[0].Reason != dbreplica.ReasonOwnReplication || two[1].Reason != dbreplica.ReasonOwnReplication || two[2].Reason != dbreplica.ReasonPostgres {
		t.Errorf("two ends of a replication: %+v, %v", two, err)
	}
	if got, err := ReplicaDatabases([]byte(example)); err != nil || len(got) != 1 || got[0].Service != "db" {
		t.Errorf("beside another service: %+v, %v", got, err)
	}
	if _, err := ReplicaDatabases([]byte("services: 7")); err == nil {
		t.Error("a broken file has no databases, and no error")
	}
}

// mysqld takes the words before an option's name off as often as there are any.
func TestServerOptionsWithoutTheWordsBeforeThem(t *testing.T) {
	for given, want := range map[string]serverOption{
		"--init-file=x":                           {"init-file", "x", false},
		"--loose-init_file=x":                     {"init-file", "x", false},
		"--loose-loose-init-file=x":               {"init-file", "x", false},
		"--enable-loose-initialize-insecure":      {"initialize-insecure", "", false},
		"--loose_enable_Initialize_Insecure":      {"initialize-insecure", "", false},
		"--maximum-max-connections=9":             {"max-connections", "9", false},
		"--loose-maximum-loose-max-connections=9": {"max-connections", "9", false},
		"--loose-skip-log-bin":                    {"log-bin", "", true},
		"--skip-loose-log-bin":                    {"log-bin", "", true},
		"--enable-disable-loose-log-bin":          {"log-bin", "", true},
		"--loose":                                 {"loose", "", false},
		"--loosely=1":                             {"loosely", "1", false},
	} {
		if got, whole := serverOptions([]string{"mysqld", given}); !whole || len(got) != 1 || got[0] != want {
			t.Errorf("%s: %+v, want %+v", given, got, want)
		}
	}
}

// ---- the container of a start ----

func TestForcedFlagsComeLast(t *testing.T) {
	r := newDatabaseRig(t)
	own := []string{"mysqld", "--gtid-mode=OFF", "--sync-binlog=0"}
	r.run(t, siteA, project(`    command: ["mysqld", "--gtid-mode=OFF", "--sync-binlog=0"]`+"\n"))
	want := append(slices.Clone(own), dbreplica.PrimaryFlags("node-a", false)...)
	if got := r.body(t, siteA, "db").Cmd; !slices.Equal(got, want) {
		t.Errorf("command = %q, want %q", got, want)
	}
	// Without a command it is the catalogue's, which stays as it is.
	before := slices.Clone(catalog["mysql-8.4"].Cmd)
	r.run(t, siteB, project(""))
	if got := r.body(t, siteB, "db").Cmd; !slices.Equal(got, slices.Concat(before, dbreplica.PrimaryFlags("node-a", false))) {
		t.Errorf("command = %q", got)
	}
	if !slices.Equal(before, catalog["mysql-8.4"].Cmd) {
		t.Error("the catalogue's command changed")
	}
}

func TestTheLogIsForcedOnlyWhenSwitchedOff(t *testing.T) {
	for command, want := range map[string]bool{
		"":                                    false,
		"mysqld --log-bin=own":                false,
		"mysqld --skip-log-bin":               true,
		"mysqld --disable-log-bin":            true,
		"mysqld --skip_log_bin":               true,
		"mysqld --loose-skip-log-bin":         true,
		"mysqld --skip-log-bin --log-bin":     false,
		"mysqld --log-bin=own --skip-log-bin": true,
		"mysqld --skip-log-bin-index":         false,
	} {
		if got := logSwitchedOff(strings.Fields(command)); got != want {
			t.Errorf("%q: %v, want %v", command, got, want)
		}
	}
	r := newDatabaseRig(t)
	r.run(t, siteA, project("    command: mysqld --skip-log-bin\n"))
	if got := r.body(t, siteA, "db").Cmd; !slices.Equal(got, append([]string{"mysqld", "--skip-log-bin"}, dbreplica.PrimaryFlags("node-a", true)...)) {
		t.Errorf("command = %q", got)
	}
}

// A single instance's container is in TestNoNodeLabelOnASingleInstance.
func TestNoFlagsOnASingleInstance(t *testing.T) {
	r := newDatabaseRig(t)
	r.m.cfg.Node = ""
	r.run(t, siteA, example)
	b, _ := json.Marshal(r.body(t, siteA, "db"))
	if string(b) != dbGolden {
		t.Errorf("a single instance's create body changed:\n got %s\nwant %s", b, dbGolden)
	}
	r.scan()
	if left, err := os.ReadDir(filepath.Join(r.m.dataDir, "cluster", "node")); err != nil || len(left) != 0 {
		t.Errorf("files: %v, %v", left, err)
	}
	if len(r.opened)+len(r.eng.asks) != 0 {
		t.Errorf("a single instance opened %v and asked %v", r.opened, r.eng.asks)
	}
}

// nodeGolden is dbGolden on a cluster node: the same but for its label.
var nodeGolden = strings.Replace(dbGolden, `"io.sitebin.managed":"true"`, `"io.sitebin.managed":"true","io.sitebin.node":"node-a"`, 1)

// postgresGolden is postgresProject's container on a cluster node, taken from
// the code before databases got settings, but for labelVolumes.
const postgresGolden = `{"Image":"postgres@sha256:123b17998ccaf47e53b502e8c6a1e79afd8f579c6f3eec83c563da026f957395","Hostname":"pg","User":"1000:1000","Env":["POSTGRES_INITDB_ARGS=--locale-provider=icu --icu-locale=und","POSTGRES_PASSWORD=secret"],"Cmd":["postgres"],"WorkingDir":"/var/lib/postgresql/18/docker","Labels":{"io.sitebin.managed":"true","io.sitebin.node":"node-a","io.sitebin.service":"pg","io.sitebin.site":"aaaaaaaaaaaaaaaaaaaaaaaaaa","io.sitebin.volumes":"checked"},"HostConfig":{"Memory":536870912,"MemorySwap":536870912,"NanoCpus":500000000,"PidsLimit":256,"CapDrop":["ALL"],"SecurityOpt":["no-new-privileges:true"],"ReadonlyRootfs":true,"Tmpfs":{"/tmp":"rw,nosuid,nodev,size=64m,mode=1777","/var/lib/postgresql":"rw,nosuid,nodev,size=256m,mode=1777","/var/run/postgresql":"rw,nosuid,nodev,size=1m,mode=1777"},"Mounts":[{"Type":"bind","Source":"/srv/sitebin/data/sites/aaaaaaaaaaaaaaaaaaaaaaaaaa/files/pgdata","Target":"/var/lib/postgresql/18/docker"}],"RestartPolicy":{"Name":"unless-stopped"},"LogConfig":{"Type":"json-file","Config":{"max-file":"2","max-size":"10m"}},"NetworkMode":"sb-aaaaaaaaaaaaaaaaaaaaaaaaaa","Init":true},"NetworkingConfig":{"EndpointsConfig":{"sb-aaaaaaaaaaaaaaaaaaaaaaaaaa":{"Aliases":["pg"]}}}}`

func TestNoFlagsForAWrapper(t *testing.T) {
	wrapped := func(compose string) string {
		return strings.Replace(compose, "    environment:\n      MYSQL_ROOT", "    command: [\"sh\", \"-c\", \"exec docker-entrypoint.sh mysqld\"]\n    environment:\n      MYSQL_ROOT", 1)
	}
	for _, c := range []struct {
		name, compose, service, want string
		off                          bool
	}{
		{"a wrapper", wrapped(example), "db",
			strings.Replace(nodeGolden, `"Cmd":["mysqld","--performance-schema=OFF","--innodb-buffer-pool-size=128M","--secure-file-priv=NULL"]`,
				`"Cmd":["sh","-c","exec docker-entrypoint.sh mysqld"]`, 1), false},
		{"PostgreSQL", postgresProject, "pg", postgresGolden, false},
		{"the setting off", example, "db", nodeGolden, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newDatabaseRig(t)
			r.m.cfg.Databases.On = !c.off
			r.run(t, siteA, c.compose)
			b, _ := json.Marshal(r.body(t, siteA, c.service))
			if string(b) != c.want {
				t.Errorf("the create body changed:\n got %s\nwant %s", b, c.want)
			}
		})
	}
}

func TestEveryStartIsANewServer(t *testing.T) {
	r := newDatabaseRig(t)
	r.run(t, siteA, example)
	flags, _ := json.Marshal(dbreplica.PrimaryFlags("node-a", false))
	want := strings.Replace(nodeGolden, `"Cmd":["mysqld","--performance-schema=OFF","--innodb-buffer-pool-size=128M","--secure-file-priv=NULL"]`,
		`"Entrypoint":["sh","-c","rm -f /var/lib/mysql/auto.cnf \u0026\u0026 exec docker-entrypoint.sh \"$@\"","sh"],`+
			`"Cmd":["mysqld","--performance-schema=OFF","--innodb-buffer-pool-size=128M","--secure-file-priv=NULL",`+string(flags[1:]), 1)
	want = strings.Replace(want, `"Target":"/var/lib/mysql"}]`, `"Target":"/var/lib/mysql"},`+
		`{"Type":"bind","Source":"/srv/sitebin/data/cluster/node/databases/`+siteA+`/sitebin-rootfolder-2","Target":"/etc/sitebin","ReadOnly":true}]`, 1)
	b, _ := json.Marshal(r.body(t, siteA, "db"))
	if string(b) != want {
		t.Errorf("got  %s\nwant %s", b, want)
	}
	if r.sites.get(siteA).Observed.AppliedHash != composeHash(r.sites.get(siteA)) {
		t.Error("the settings are in the compose file's hash")
	}
}

func TestThePasswordIsNotInTheCreateBody(t *testing.T) {
	r := newDatabaseRig(t)
	pw := dbreplica.Password(testSecret, siteA, "data")
	r.eng.answer = func(_, statements string) (string, error) {
		return "ERROR 1045 (28000): Access denied for '" + pw + "'", nil
	}
	log := logged(func() {
		r.run(t, siteA, project(""))
		r.m.checkDatabases(context.Background(), siteA)
		_, _, err := r.m.ReplicationReady(context.Background(), siteA, "db")
		if err != nil && strings.Contains(err.Error(), pw) {
			t.Error("an error holds the password")
		}
		r.eng.answer = func(_, _ string) (string, error) { return "ERROR 4999 (HY000): " + pw, nil }
		r.eng.started[containerName(siteA, "db")] = r.time.Add(time.Minute)
		if _, _, err := r.m.ReplicationReady(context.Background(), siteA, "db"); err == nil || strings.Contains(err.Error(), pw) {
			t.Errorf("an unknown error: %v", err)
		}
	})
	b, _ := json.Marshal(r.body(t, siteA, "db"))
	st, _ := json.Marshal(r.sites.get(siteA).Observed)
	argv := fmt.Sprint(r.eng.argv)
	for what, s := range map[string]string{"create body": string(b), "state": string(st), "log": log, "arguments": argv} {
		if strings.Contains(s, pw) || strings.Contains(s, string(testSecret)) {
			t.Errorf("the %s holds the password: %s", what, s)
		}
	}
	if len(r.eng.asks) == 0 || r.eng.asks[0].password != pw {
		t.Errorf("asked with %+v", r.eng.asks)
	}
	p := r.file(siteA, "data", "account.sql")
	if b, err := os.ReadFile(p); err != nil || !strings.Contains(string(b), pw) {
		t.Errorf("the account's file: %v", err)
	}
	if fi, err := os.Stat(p); err != nil || runtime.GOOS != "windows" && fi.Mode() != 0o400 {
		t.Errorf("the account's file: %v, %v", fi.Mode(), err)
	}
}

// importGolden is the container that loads the example's dump, without its
// script, taken from the code before databases got settings, but for
// labelVolumes.
const importGolden = `{"Image":"mysql@sha256:0744ee5ef89ce6ccfa13de3e579fe6b9e27f93dd70da9c06d2c908b1b193fb8d","Hostname":"db","User":"1000:1000","Cmd":["mysqld","--performance-schema=OFF","--innodb-buffer-pool-size=128M","--secure-file-priv=NULL"],"WorkingDir":"/tmp","Labels":{"io.sitebin.managed":"true","io.sitebin.site":"aaaaaaaaaaaaaaaaaaaaaaaaaa","io.sitebin.volumes":"checked"},"HostConfig":{"Memory":536870912,"MemorySwap":536870912,"NanoCpus":500000000,"PidsLimit":256,"CapDrop":["ALL"],"SecurityOpt":["no-new-privileges:true"],"ReadonlyRootfs":true,"Tmpfs":{"/tmp":"rw,nosuid,nodev,size=64m,mode=1777","/var/run/mysqld":"rw,nosuid,nodev,size=1m,mode=1777"},"Mounts":[{"Type":"bind","Source":"/srv/sitebin/data/db-restore/aaaaaaaaaaaaaaaaaaaaaaaaaa/db.new","Target":"/var/lib/mysql"},{"Type":"bind","Source":"/srv/sitebin/data/db-restore/aaaaaaaaaaaaaaaaaaaaaaaaaa/db.mysql.sql","Target":"/sitebin/dump.sql","ReadOnly":true}],"RestartPolicy":{"Name":"no"},"LogConfig":{"Type":"none"},"NetworkMode":"none","Init":true}}`

func TestARebuildRunsWithoutTheSettings(t *testing.T) {
	r := newRestoreRig(t, example, "mysql")
	r.m.uid, r.m.gid = 1000, 1000
	r.m.cfg.Node, r.m.cfg.Databases = "node-a", DatabaseConfig{On: true, Secret: testSecret}
	if err := os.MkdirAll(filepath.Join(r.m.dataDir, "cluster", "node"), 0o700); err != nil {
		t.Fatal(err)
	}
	r.reconcile(t, siteA, true)
	if len(r.imports) != 1 {
		t.Fatalf("%d imports, state %+v", len(r.imports), r.state())
	}
	body := r.imports[0]
	if !slices.Equal(body.Entrypoint, []string{"bash", "-c", importers[dbexec.MySQL].script, "bash"}) {
		t.Errorf("entrypoint = %q", body.Entrypoint)
	}
	body.Entrypoint = nil
	delete(body.Labels, labelNode)
	if b, _ := json.Marshal(body); string(b) != importGolden {
		t.Errorf("got  %s\nwant %s", b, importGolden)
	}
	// The project that starts on what it loaded has them.
	if db := r.eng.containers[containerName(siteA, "db")]; db == nil || !slices.Equal(db.body.Entrypoint, databaseEntrypoint) {
		t.Errorf("the project's database = %+v", db)
	}
}

func TestEveryDatabaseLeavesItsStartedMark(t *testing.T) {
	all := project(`  pg:
    image: alpine-postgres-18
    environment:
      POSTGRES_PASSWORD: secret
    volumes: ["pgdata:/var/lib/postgresql/18/docker"]
  wrapped:
    image: mysql-8.4
    command: ["sh", "-c", "x"]
    volumes: ["own:/var/lib/mysql"]
  tables:
    image: mysql-8.4
    volumes: ["myisam:/var/lib/mysql"]
  nowhere:
    image: mysql-8.4
  app:
    image: alpine-node-22
    volumes: ["code:/app"]
`)
	folders := []string{"data", "myisam", "own", "pgdata"}
	r := newDatabaseRig(t)
	if err := dbreplica.SetNote(r.m.dataDir, siteA, "myisam", dbreplica.NoteNoReplica, "not-innodb"); err != nil {
		t.Fatal(err)
	}
	marked := func() (out []string) {
		for _, f := range append([]string{"code"}, folders...) {
			if on, err := dbreplica.Started(r.m.dataDir, siteA, f); err != nil {
				t.Fatal(err)
			} else if on {
				out = append(out, f)
			}
		}
		return out
	}
	before := []string{"not asked"}
	r.eng.startErr = func(b CreateBody) error {
		if b.Labels[labelService] == "db" {
			before = marked()
		}
		return nil
	}
	r.run(t, siteA, all)
	if !slices.Contains(before, "data") {
		t.Errorf("marked when the container starts: %v", before)
	}
	if got := marked(); !slices.Equal(got, folders) {
		t.Errorf("marked %v, want %v", got, folders)
	}
	if slices.Sort(r.opened); !slices.Equal(r.opened, []string{siteA + "/db", siteA + "/nowhere", siteA + "/pg", siteA + "/tables", siteA + "/wrapped"}) {
		t.Errorf("streams opened for %v", r.opened)
	}

	single := newDatabaseRig(t)
	single.m.cfg.Node = ""
	single.run(t, siteA, all)
	if left, err := os.ReadDir(filepath.Join(single.m.dataDir, "cluster", "node")); err != nil || len(left) != 0 {
		t.Errorf("a single instance: %v, %v", left, err)
	}
}

// ---- nothing keeps a database from starting ----

func TestADatabaseStartsWhenItsFilesCannotBeWritten(t *testing.T) {
	r := newDatabaseRig(t)
	if err := os.RemoveAll(filepath.Join(r.m.dataDir, "cluster")); err != nil {
		t.Fatal(err)
	}
	log := logged(func() { r.run(t, siteA, project("")) })
	if r.hasSettings(t, siteA, "db") {
		t.Error("it has the settings without the account's file")
	}
	if !strings.Contains(log, "without the settings") {
		t.Errorf("log = %s", log)
	}
}

// folderMissing is what the Engine says when it does not find Sitebin's folder:
// the node's own files are on a volume of their own.
func folderMissing(b CreateBody) error {
	for _, m := range b.HostConfig.Mounts {
		if m.Target == "/etc/sitebin" {
			return &engineError{400, "invalid mount config for type \"bind\": bind source path does not exist: " + m.Source}
		}
	}
	return nil
}

func TestADatabaseStartsWhenTheEngineRefusesTheSettings(t *testing.T) {
	r := newDatabaseRig(t)
	r.eng.startErr = func(b CreateBody) error {
		err := folderMissing(b)
		if _, there := r.note(t, dbreplica.NoteWithoutSettings); there != (err == nil) {
			t.Errorf("noted %v; the container starts without the settings: %v", there, err == nil)
		}
		return err
	}
	r.sites.add(siteA, "acct", project(""))
	r.reconcile(t, siteA, true)
	r.up(siteA)
	if r.hasSettings(t, siteA, "db") || r.eng.createdCount() != 2 {
		t.Errorf("%d containers made, db = %+v", r.eng.createdCount(), r.body(t, siteA, "db"))
	}
	if _, reason := r.ready(t, siteA, "db"); reason != dbreplica.ReasonRestartNeeded {
		t.Errorf("reason = %q", reason)
	}
	if _, there := r.note(t, dbreplica.NoteWithoutSettings); !there || r.unbroken(t) {
		t.Error("nobody knows that it runs without the settings")
	}

	// An Engine that takes neither is the error it was.
	r.eng.startErr = func(b CreateBody) error { return errors.Join(folderMissing(b), &engineError{500, "no room"}) }
	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.RestartSeq++ })
	r.reconcile(t, siteA, true)
	if st := r.sites.get(siteA).Observed; st.Status != store.ContainerError || !strings.Contains(st.Message, "no room") {
		t.Errorf("state = %+v", st)
	}
}

// Whatever else the Engine says is no reason to do without the settings: the
// project is tried again with them, and its history has no gap.
func TestAnErrorOfTheEnginesCostsNoReplica(t *testing.T) {
	r := newDatabaseRig(t)
	r.run(t, siteA, project(""))
	r.vouched(t)
	was := r.eng.createdCount()
	r.eng.startErr = func(CreateBody) error { return &engineError{500, "the daemon is busy"} }
	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.RestartSeq++ })
	r.reconcile(t, siteA, true)
	if st := r.sites.get(siteA).Observed; st.Status != store.ContainerError || !strings.Contains(st.Message, "the daemon is busy") {
		t.Errorf("state = %+v", st)
	}
	if n := r.eng.createdCount() - was; n != 1 {
		t.Errorf("%d containers made", n)
	}
	r.eng.startErr = nil
	r.again(t, siteA)
	if _, reason := r.ready(t, siteA, "db"); !r.hasSettings(t, siteA, "db") || reason != "" || r.resets() != 0 {
		t.Errorf("after it: settings %v, reason %q, %d resets", r.hasSettings(t, siteA, "db"), reason, r.resets())
	}
	r.vouched(t)
}

// Somebody stops the project between the two tries.
func TestAStoppedProjectIsNotTriedWithoutTheSettings(t *testing.T) {
	r := newDatabaseRig(t)
	r.eng.startErr = func(b CreateBody) error {
		r.m.cancelApply(siteA)
		return folderMissing(b)
	}
	r.sites.add(siteA, "acct", project(""))
	r.reconcile(t, siteA, true)
	if n := r.eng.createdCount(); n != 1 {
		t.Errorf("%d containers made", n)
	}
}

// Somebody stops it while the start looks at the containers it replaces: that
// is no error, and nothing was touched.
func TestAProjectStoppedBeforeItsStartTouchedAnything(t *testing.T) {
	r := newDatabaseRig(t)
	r.run(t, siteA, project(""))
	r.vouched(t)
	was := fmt.Sprint(r.sites.get(siteA).Observed)
	r.eng.listHook = func() { r.m.cancelApply(siteA) }
	r.eng.inspectErr = context.Canceled
	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.RestartSeq++ })
	r.reconcile(t, siteA, true)
	if now := fmt.Sprint(r.sites.get(siteA).Observed); now != was {
		t.Errorf("recorded %s, before it %s", now, was)
	}
}

// ---- a history with a gap ----

// A database that ran without the settings has rows that are in no replica's
// history, and a replica from before would go on behind them without a word.
// Whatever hides that it did, the next start with the settings knows.
func TestAGapIsKnownHoweverItCame(t *testing.T) {
	for _, c := range []struct {
		name string
		gap  func(t *testing.T, r *databaseRig)
	}{
		{"nothing could be written here", func(t *testing.T, r *databaseRig) {
			writable := r.readOnly(t)
			r.again(t, siteA)
			r.m.checkDatabases(context.Background(), siteA)
			writable()
		}},
		{"nor could the project's state", func(t *testing.T, r *databaseRig) {
			writable := r.readOnly(t)
			r.sites.setErr = errors.New("no space left on device")
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.RestartSeq++ })
			r.reconcile(t, siteA, true)
			if r.hasSettings(t, siteA, "db") || !r.unbroken(t) {
				t.Fatal("not the case this is about")
			}
			r.sites.setErr = nil
			writable()
		}},
		{"and Sitebin was updated since", func(t *testing.T, r *databaseRig) {
			writable := r.readOnly(t)
			r.sites.setErr = errors.New("no space left on device")
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.RestartSeq++ })
			r.reconcile(t, siteA, true)
			r.m.databases = nil
			r.sites.setErr = nil
			writable()
			if _, there := r.note(t, dbreplica.NoteWithoutSettings); there || r.hasSettings(t, siteA, "db") || !r.unbroken(t) {
				t.Fatal("not the case this is about")
			}
		}},
		{"another node ran it with the setting off", func(t *testing.T, r *databaseRig) {
			here := r.m.dataDir
			r.m.dataDir = t.TempDir()
			if err := os.MkdirAll(filepath.Join(r.m.dataDir, "cluster", "node"), 0o700); err != nil {
				t.Fatal(err)
			}
			r.m.cfg.Databases.On = false
			r.again(t, siteA)
			r.m.cfg.Databases.On = true
			r.m.dataDir, r.m.databases = here, nil
		}},
		{"a version that knows no settings ran it", func(t *testing.T, r *databaseRig) {
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Observed.Services[0].Unbroken = false })
			r.m.databases = nil
		}},
		{"its project was something else for a while", func(t *testing.T, r *databaseRig) {
			data := filepath.Join(siteFiles(r.m.dataDir, siteA), "data")
			if err := errors.Join(os.MkdirAll(data, 0o700), os.WriteFile(filepath.Join(data, "ibdata1"), nil, 0o600)); err != nil {
				t.Fatal(err)
			}
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Observed = ext.ContainerState{} })
		}},
		{"another folder had the word", func(t *testing.T, r *databaseRig) {
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Observed.Services[0].Volumes = []string{"other:/var/lib/mysql"} })
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newDatabaseRig(t)
			r.run(t, siteA, project(""))
			r.ready(t, siteA, "db")
			r.vouched(t)
			if r.resets() != 0 {
				t.Fatalf("a new database: %d resets", r.resets())
			}
			c.gap(t, r)
			r.sites.onSet = func(_ string, st ext.ContainerState) {
				if st.Status == store.ContainerStarting && slices.ContainsFunc(st.Services, func(s ext.ContainerService) bool { return s.Unbroken }) {
					t.Error("a project that starts has the word")
				}
			}
			r.again(t, siteA)
			if !r.hasSettings(t, siteA, "db") || r.unbroken(t) {
				t.Fatalf("the next start: settings %v, unbroken %v", r.hasSettings(t, siteA, "db"), r.unbroken(t))
			}
			if _, reason := r.ready(t, siteA, "db"); reason != "" || r.resets() != 1 {
				t.Errorf("the first question: %q, %d resets", reason, r.resets())
			}
			r.sites.onSet = nil
			r.vouched(t)
			r.again(t, siteA)
			if _, reason := r.ready(t, siteA, "db"); reason != "" || r.resets() != 1 {
				t.Errorf("the start after: %q, %d resets", reason, r.resets())
			}
		})
	}
}

// The run that nobody could note was under another name of the service than
// the recorded one, or than the one it is started with now.
func TestAGapUnderAnotherName(t *testing.T) {
	renamed := []byte(strings.Replace(project(""), "db:", "store:", 1))
	for _, before := range []bool{true, false} {
		t.Run(fmt.Sprintf("renamed before that run %v", before), func(t *testing.T) {
			r := newDatabaseRig(t)
			r.run(t, siteA, project(""))
			r.vouched(t)
			rename := func(cs *ext.ContainerSite) { cs.Compose = renamed }
			if before {
				r.sites.update(siteA, rename)
			}
			writable := r.readOnly(t)
			r.sites.setErr = errors.New("no space left on device")
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.RestartSeq++ })
			r.reconcile(t, siteA, true)
			r.m.databases = nil
			r.sites.setErr = nil
			writable()
			r.sites.update(siteA, rename)
			if _, there := r.note(t, dbreplica.NoteWithoutSettings); there || !r.unbroken(t) {
				t.Fatal("not the case this is about")
			}
			r.again(t, siteA)
			_, reason := r.ready(t, siteA, "store")
			if asked := r.eng.statements(containerName(siteA, "store")); reason != "" || !slices.Contains(asked, resetByHand) {
				t.Errorf("reason %q, asked %q", reason, asked)
			}
		})
	}
}

// noLog is the answer of a server without a binary log, filtered of one that
// leaves a schema out of it.
var (
	noLog    = strings.SplitAfter(strings.Replace(goodAnswer, "\t8.4.11\t1\t", "\t8.4.11\t0\t", 1), "\n")[0]
	filtered = strings.Replace(goodAnswer, "157\t\t", "157\tshop\t", 1)
)

// A file of the owner's switches the log off, or filters it, although the
// command has the settings. What is written then is in no history, and nothing
// shows it afterwards: only the server can say it, while it runs so.
func TestAServerThatDoesNotLogEverything(t *testing.T) {
	for _, c := range []struct {
		name, answer string
		reason       dbreplica.Reason
	}{
		{"no log", noLog, dbreplica.ReasonNoBinaryLog},
		{"a filter", filtered, dbreplica.ReasonFilteredLog},
		{"a filter, and no TLS", strings.Replace(filtered, "TLSv1.2,TLSv1.3", "", 1), dbreplica.ReasonFilteredLog},
		{"statements", strings.Replace(goodAnswer, "ROW", "STATEMENT", 1), dbreplica.ReasonSettingsOverridden},
	} {
		for _, asked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, a follower asks %v", c.name, asked), func(t *testing.T) {
				r := newDatabaseRig(t)
				r.run(t, siteA, project(""))
				r.vouched(t)
				r.settings(c.answer)
				r.again(t, siteA)
				if asked {
					if _, reason := r.ready(t, siteA, "db"); reason != c.reason {
						t.Errorf("reason = %q", reason)
					}
				} else {
					r.look()
				}
				if _, there := r.note(t, dbreplica.NoteWithoutSettings); !there {
					t.Error("the gap is not noted")
				}
				r.scan()
				r.scan()
				if r.unbroken(t) {
					t.Error("the word stands")
				}
				r.settings(goodAnswer)
				r.again(t, siteA)
				r.scan()
				r.scan()
				if r.unbroken(t) {
					t.Error("the word came back before the history began again")
				}
				r.sites.onSet = func(string, ext.ContainerState) { t.Error("a scan that finds nothing new records something") }
				r.scan()
				r.sites.onSet = nil
				if src, reason := r.ready(t, siteA, "db"); reason != "" || src.Server == "" || r.resets() != 1 {
					t.Errorf("then %+v, %q, %d resets", src, reason, r.resets())
				}
				r.vouched(t)
			})
		}
	}
}

// Docker starts a container again by itself, and its server reads its files
// again: the word it had is not of that server.
func TestAFileThatChangedUnderARunningProject(t *testing.T) {
	for _, c := range []struct {
		name, answer string
		noted        bool
	}{
		{"no log", noLog, true},
		{"no TLS", strings.Replace(goodAnswer, "TLSv1.2,TLSv1.3", "", 1), false},
		{"nobody can sign in", "ERROR 1045 (28000): Access denied", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newDatabaseRig(t)
			r.run(t, siteA, project(""))
			r.vouched(t)
			name := containerName(siteA, "db")
			r.settings("ERROR 2003 (HY000): Can't connect")
			r.eng.started[name] = r.time.Add(time.Minute)
			r.scan()
			r.scan()
			if !r.unbroken(t) {
				t.Error("a server that does not answer yet took the word away")
			}
			r.settings(c.answer)
			r.scan()
			r.scan()
			if _, there := r.note(t, dbreplica.NoteWithoutSettings); r.unbroken(t) || there != c.noted {
				t.Errorf("unbroken %v, noted %v", r.unbroken(t), there)
			}
			r.settings(goodAnswer)
			r.again(t, siteA)
			if _, reason := r.ready(t, siteA, "db"); reason != "" || r.resets() != 1 {
				t.Errorf("the next start: %q, %d resets", reason, r.resets())
			}
		})
	}
}

// A server that does not answer may still be at its recovery. But the same file
// of the owner's can switch the log off and keep the server from the address it
// is asked at, while the app goes on writing. So a server that stays silent for
// too long loses the word, unless the very same start of it speaks after all:
// it read its files once.
func TestAServerThatNeverAnswers(t *testing.T) {
	const refused = "ERROR 2003 (HY000): Can't connect"
	name := containerName(siteA, "db")
	byDocker := func(r *databaseRig) {
		r.settings(goodAnswer)
		r.time = r.time.Add(time.Minute)
		r.eng.started[name] = r.time
	}
	for _, c := range []struct {
		name, answer string
		then         func(t *testing.T, r *databaseRig)
		resets       int
	}{
		{"its owner mends the file and presses Start", refused, func(t *testing.T, r *databaseRig) {
			r.settings(goodAnswer)
			r.again(t, siteA)
		}, 1},
		{"the file is mended, and Docker starts it again", refused, func(_ *testing.T, r *databaseRig) { byDocker(r) }, 1},
		{"with a new Sitebin, too", refused, func(_ *testing.T, r *databaseRig) {
			byDocker(r)
			r.m.databases = nil
		}, 1},
		{"another node becomes the writer", refused, func(t *testing.T, r *databaseRig) {
			r.newWriter(t, "node-b")
			r.settings(goodAnswer)
			r.again(t, siteA)
		}, 1},
		{"it says at last that it has no log", refused, func(_ *testing.T, r *databaseRig) {
			r.settings(noLog)
			r.look()
			byDocker(r)
		}, 1},
		{"it says so to a follower", refused, func(t *testing.T, r *databaseRig) {
			r.settings(noLog)
			r.ready(t, siteA, "db")
			byDocker(r)
		}, 1},
		{"it logs statements, until its owner sets that right while it runs", refused, func(_ *testing.T, r *databaseRig) {
			r.settings(strings.Replace(goodAnswer, "ROW", "STATEMENT", 1))
			r.look()
			r.settings(goodAnswer)
			r.m.databases = nil // the next Sitebin asks the same start again
		}, 1},
		{"it had no log at the start before", refused, func(t *testing.T, r *databaseRig) {
			// That was for sure, and its silence since is no news.
			if err := dbreplica.SetNote(r.m.dataDir, siteA, "data", dbreplica.NoteWithoutSettings, ""); err != nil {
				t.Fatal(err)
			}
			r.look()
			r.settings(goodAnswer)
		}, 1},
		{"it was silent at the start before, too", refused, func(_ *testing.T, r *databaseRig) {
			r.time = r.time.Add(time.Minute)
			r.eng.started[name] = r.time
			r.time = r.time.Add(refusedWithin)
			r.look()
			r.settings(goodAnswer)
		}, 1},
		{"it was a long recovery", refused, func(_ *testing.T, r *databaseRig) { r.settings(goodAnswer) }, 0},
		{"a long recovery that a new Sitebin sees the end of", refused, func(_ *testing.T, r *databaseRig) {
			r.settings(goodAnswer)
			r.m.databases = nil
		}, 0},
		{"it answers, but not the question", "ERROR 3032 (HY000): The server is currently in offline mode", func(t *testing.T, r *databaseRig) {
			r.settings(goodAnswer)
			r.again(t, siteA)
		}, 1},
	} {
		for _, asked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, a follower asks %v", c.name, asked), func(t *testing.T) {
				r := newDatabaseRig(t)
				r.run(t, siteA, project(""))
				r.vouched(t)
				ask := func() {
					if asked {
						_, _, _ = r.m.ReplicationReady(context.Background(), siteA, "db")
					} else {
						r.look()
					}
					r.scan()
				}
				r.settings(c.answer)
				r.time = r.time.Add(time.Hour)
				r.eng.started[name] = r.time
				r.time = r.time.Add(refusedWithin - time.Second)
				ask()
				if _, there := r.note(t, dbreplica.NoteWithoutSettings); there || !r.unbroken(t) {
					t.Fatalf("while it may be at its recovery: noted %v, unbroken %v", there, r.unbroken(t))
				}
				r.time = r.time.Add(time.Second)
				ask()
				if r.unbroken(t) {
					t.Fatal("the word stands")
				}
				c.then(t, r)
				if _, reason := r.ready(t, siteA, "db"); reason != "" || r.resets() != c.resets {
					t.Errorf("then %q, %d resets, want %d", reason, r.resets(), c.resets)
				}
				r.vouched(t)
			})
		}
	}
}

// A look alone gives the word back after a long recovery: there need not be a
// follower that asks.
func TestALookSeesTheEndOfALongRecovery(t *testing.T) {
	r := newDatabaseRig(t)
	r.run(t, siteA, project(""))
	r.vouched(t)
	r.settings("ERROR 2003 (HY000): Can't connect")
	r.time = r.time.Add(time.Hour)
	r.eng.started[containerName(siteA, "db")] = r.time
	r.time = r.time.Add(refusedWithin)
	r.scan()
	r.scan()
	if _, there := r.note(t, dbreplica.NoteWithoutSettings); !there || r.unbroken(t) {
		t.Fatalf("noted %v, unbroken %v", there, r.unbroken(t))
	}
	r.settings(goodAnswer)
	r.vouched(t)
	if _, there := r.note(t, dbreplica.NoteWithoutSettings); there || r.resets() != 0 {
		t.Errorf("noted %v, %d resets", there, r.resets())
	}
}

// A server that ends without an answer, and is started again by the Engine, has
// been silent since its first such start: none of them may have had a log.
func TestASilenceGoesOnOverRestarts(t *testing.T) {
	const refused = "ERROR 2003 (HY000): Can't connect"
	name := containerName(siteA, "db")
	type step struct {
		after  time.Duration
		start  bool // the Engine starts it again then
		answer string
	}
	again := func(every time.Duration, times int) (steps []step) {
		for range times {
			steps = append(steps, step{every - time.Second, false, refused}, step{time.Second, true, refused})
		}
		return steps
	}
	silent := step{0, true, refused}
	for _, c := range []struct {
		name   string
		steps  []step
		word   bool // what is left of it after them
		resets int  // once the server answers
	}{
		{"every five minutes for twelve hours", again(5*time.Minute, 144), false, 1},
		{"every 25 minutes for twelve hours", again(25*time.Minute, 28), false, 1},
		{"right before the half hour is over", []step{silent, {20 * time.Minute, true, refused}, {10*time.Minute - time.Second, false, refused}}, true, 0},
		{"once it is over", []step{silent, {20 * time.Minute, true, refused}, {10 * time.Minute, false, refused}}, false, 1},
		{"it answers in between", []step{silent, {10 * time.Minute, true, refused}, {time.Minute, false, goodAnswer},
			{9 * time.Minute, true, refused}, {refusedWithin - time.Second, false, refused}}, true, 0},
		{"it crashes twenty times, and answers each time", slices.Concat(slices.Repeat([]step{{10 * time.Minute, true, refused}, {time.Minute, false, goodAnswer}}, 20),
			[]step{silent}), true, 0},
		{"it answers, but not the question", []step{{0, true, "ERROR 3032 (HY000): The server is currently in offline mode"}, {20 * time.Minute, true, refused},
			{10 * time.Minute, false, refused}}, false, 1},
		{"what came back first is nothing that a client says", []step{{0, true, ""}, {20 * time.Minute, true, refused},
			{refusedWithin - time.Second, false, refused}}, true, 0},
	} {
		for _, asked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, a follower asks %v", c.name, asked), func(t *testing.T) {
				r := newDatabaseRig(t)
				r.run(t, siteA, project(""))
				r.vouched(t)
				r.time = r.time.Add(time.Hour)
				for _, s := range c.steps {
					r.time = r.time.Add(s.after)
					if s.start {
						r.eng.started[name] = r.time
					}
					r.settings(s.answer)
					if asked {
						_, _, _ = r.m.ReplicationReady(context.Background(), siteA, "db")
					} else {
						r.look()
					}
				}
				if word := r.m.upToDate(siteA, r.sites.get(siteA).Observed)[0].Unbroken; word != c.word {
					t.Errorf("the word stands: %v", word)
				}
				r.settings(goodAnswer)
				if _, reason := r.ready(t, siteA, "db"); reason != "" || r.resets() != c.resets {
					t.Errorf("then %q, %d resets, want %d", reason, r.resets(), c.resets)
				}
				r.vouched(t)
			})
		}
	}
}

// The owner's own start is another container: what the one before did not say
// is no silence of its server.
func TestASilenceEndsWithTheContainer(t *testing.T) {
	r := newDatabaseRig(t)
	r.run(t, siteA, project(""))
	r.vouched(t)
	r.settings("ERROR 2003 (HY000): Can't connect")
	r.time = r.time.Add(time.Minute)
	r.eng.started[containerName(siteA, "db")] = r.time
	r.look()
	r.again(t, siteA)
	r.look()
	r.settings(goodAnswer)
	if _, reason := r.ready(t, siteA, "db"); reason != "" || r.resets() != 0 {
		t.Errorf("then %q, %d resets", reason, r.resets())
	}
}

// A container that Docker is about to start again writes nothing, however long
// ago its last start was: that says nothing about its history. A Sitebin that
// was started anew, with the whole host perhaps, sees it like that.
func TestAContainerThatDoesNotRunKeepsTheWord(t *testing.T) {
	for _, state := range []string{"restarting", "exited"} {
		t.Run(state, func(t *testing.T) {
			r := newDatabaseRig(t)
			r.run(t, siteA, project(""))
			r.vouched(t)
			name := containerName(siteA, "db")
			r.time = r.time.Add(refusalLasts)
			r.m.databases = nil
			r.eng.setState(name, state)
			r.look()
			if _, reason, err := r.m.ReplicationReady(context.Background(), siteA, "db"); reason != dbreplica.ReasonStopped || err != nil {
				t.Errorf("reason %q, %v", reason, err)
			}
			if _, there := r.note(t, dbreplica.NoteWithoutSettings); there || !r.m.upToDate(siteA, r.sites.get(siteA).Observed)[0].Unbroken {
				t.Errorf("noted %v, or the word is gone", there)
			}
			r.eng.setState(name, "running")
			r.eng.started[name] = r.time
			r.settings("ERROR 2003 (HY000): Can't connect") // it is at its recovery
			r.look()
			r.settings(goodAnswer)
			r.vouched(t)
			if _, reason := r.ready(t, siteA, "db"); reason != "" || r.resets() != 0 {
				t.Errorf("then %q, %d resets", reason, r.resets())
			}
		})
	}
}

// The Engine that answers with an error says nothing about the server, however
// long that runs.
func TestAnErrorOfTheEnginesIsNoSilence(t *testing.T) {
	r := newDatabaseRig(t)
	r.run(t, siteA, project(""))
	r.vouched(t)
	r.time = r.time.Add(refusalLasts)
	r.m.databases = nil
	r.eng.answer = func(string, string) (string, error) { return "", &engineError{500, "the daemon is busy"} }
	r.look()
	if _, _, err := r.m.ReplicationReady(context.Background(), siteA, "db"); err == nil {
		t.Error("no error")
	}
	if _, there := r.note(t, dbreplica.NoteWithoutSettings); there || !r.m.upToDate(siteA, r.sites.get(siteA).Observed)[0].Unbroken {
		t.Errorf("noted %v, or the word is gone", there)
	}
}

// The gap could not be noted while the server had it, and it has none now.
func TestAGapThatCouldNotBeNotedOfARunningServer(t *testing.T) {
	r := newDatabaseRig(t)
	r.run(t, siteA, project(""))
	r.vouched(t)
	name := containerName(siteA, "db")
	writable := r.readOnly(t)
	r.settings(noLog)
	r.eng.started[name] = r.time.Add(time.Minute)
	r.look()
	r.settings(goodAnswer)
	r.eng.started[name] = r.time.Add(2 * time.Minute)
	r.scan()
	r.scan()
	if r.unbroken(t) {
		t.Error("it has the word again")
	}
	if src, _, err := r.m.ReplicationReady(context.Background(), siteA, "db"); err == nil || src != (DatabaseSource{}) {
		t.Errorf("while nothing can be written: %+v, %v", src, err)
	}
	writable()
	if _, reason := r.ready(t, siteA, "db"); reason != "" || r.resets() != 1 {
		t.Errorf("then %q, %d resets", reason, r.resets())
	}
	r.vouched(t)
}

// Nor is it a silence that the server can explain later: its next start is slow
// to answer, and by then the note can be written.
func TestAGapThatCouldNotBeNotedOutlastsASilence(t *testing.T) {
	for _, anew := range []bool{false, true} {
		t.Run(fmt.Sprintf("a new Sitebin %v", anew), func(t *testing.T) {
			r := newDatabaseRig(t)
			r.run(t, siteA, project(""))
			r.vouched(t)
			start := func() {
				r.time = r.time.Add(time.Minute)
				r.eng.started[containerName(siteA, "db")] = r.time
			}
			writable := r.readOnly(t)
			r.settings(noLog)
			start()
			r.look()
			r.settings("ERROR 2003 (HY000): Can't connect")
			start()
			r.look()
			writable()
			r.time = r.time.Add(refusedWithin)
			r.look()
			if word, there := r.note(t, dbreplica.NoteWithoutSettings); !there || word != "" {
				t.Errorf("noted %v, %q", there, word)
			}
			if anew {
				r.m.databases = nil
			}
			r.settings(goodAnswer)
			if _, reason := r.ready(t, siteA, "db"); reason != "" || r.resets() != 1 {
				t.Errorf("then %q, %d resets", reason, r.resets())
			}
			r.vouched(t)
		})
	}
}

// Without the note nobody would ever begin the history again, so there is no
// start with the settings before it is written.
func TestNoSettingsWhileAGapCannotBeNoted(t *testing.T) {
	r := newDatabaseRig(t)
	r.run(t, siteA, project(""))
	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Observed.Services[0].Unbroken = false })
	in := r.file(siteA, "data", string(dbreplica.NoteWithoutSettings))
	if err := os.MkdirAll(filepath.Join(in, "in the way"), 0o700); err != nil {
		t.Fatal(err)
	}
	r.again(t, siteA)
	if r.hasSettings(t, siteA, "db") || r.unbroken(t) {
		t.Errorf("settings %v, unbroken %v", r.hasSettings(t, siteA, "db"), r.unbroken(t))
	}
	if err := os.RemoveAll(in); err != nil {
		t.Fatal(err)
	}
	r.again(t, siteA)
	if _, reason := r.ready(t, siteA, "db"); !r.hasSettings(t, siteA, "db") || reason != "" || r.resets() != 1 {
		t.Errorf("after it: settings %v, reason %q, %d resets", r.hasSettings(t, siteA, "db"), reason, r.resets())
	}
}

// A start that fails says nothing about a history it did not touch. One that
// ran the database takes the word away, with the settings or without: nobody
// asked that server.
func TestAFailedStartAndTheHistory(t *testing.T) {
	answers := func(service string, err error) func(r *databaseRig) {
		return func(r *databaseRig) {
			r.eng.startErr = func(b CreateBody) error {
				if b.Labels[labelService] == service {
					return err
				}
				return nil
			}
		}
	}
	refuses := func(service string) func(r *databaseRig) { return answers(service, &engineError{500, "no room"}) }
	for _, c := range []struct {
		name  string
		fails func(r *databaseRig)
		word  bool
	}{
		{"the plan is unknown", func(r *databaseRig) {
			r.m.capFor = func(string) (int, error) { return 0, errors.New("the plan is unknown") }
		}, true},
		{"its image is gone", func(r *databaseRig) {
			r.eng.existsHook = func(context.Context, string) error { return errors.New("no such image") }
		}, true},
		{"the Engine does not say what runs", func(r *databaseRig) { r.eng.inspectErr = &engineError{500, "busy"} }, true},
		{"a service before it fails", refuses("app"), true},
		{"the Engine does not start it", refuses("db"), true},
		{"a port or a name of it is taken", answers("db", &engineError{409, "in use"}), true},
		{"a file of it is not there", answers("db", &engineError{400, "no such file"}), true},
		{"nobody knows whether the Engine started it", answers("db", context.DeadlineExceeded), false},
		// The proxy in front of the Engine says that, and not the Engine.
		{"a proxy gets no answer it knows", answers("db", &engineError{502, "Bad Gateway"}), false},
		{"a proxy does not reach the Engine", answers("db", &engineError{503, "Service Unavailable"}), false},
		{"a proxy waits no longer", answers("db", &engineError{504, "Gateway Timeout"}), false},
		{"a service after it fails", refuses("zz"), false},
		{"and it has another name now", func(r *databaseRig) {
			refuses("zz")(r)
			r.sites.update(siteA, func(cs *ext.ContainerSite) {
				cs.Compose = []byte(strings.Replace(string(cs.Compose), "  db:", "  dc:", 1))
			})
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newDatabaseRig(t)
			const app = ":\n    image: alpine-node-22\n    command: [\"node\", \"x\"]\n"
			r.run(t, siteA, "services:\n  app"+app+strings.TrimPrefix(project(""), "services:\n")+"  zz"+app)
			r.vouched(t)
			capFor, compose := r.m.capFor, r.sites.get(siteA).Compose
			c.fails(r)
			for range 2 {
				r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.RestartSeq++ })
				r.reconcile(t, siteA, true)
				if st := r.sites.get(siteA).Observed; st.Status != store.ContainerError {
					t.Fatalf("state = %+v", st)
				}
			}
			if r.unbroken(t) != c.word {
				t.Errorf("the word stands: %v", r.unbroken(t))
			}
			r.m.capFor, r.eng.existsHook, r.eng.inspectErr, r.eng.startErr = capFor, nil, nil, nil
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Compose = compose })
			r.again(t, siteA)
			want := 1
			if c.word {
				want = 0
			}
			if _, reason := r.ready(t, siteA, "db"); reason != "" || r.resets() != want {
				t.Errorf("after it: %q, %d resets, want %d", reason, r.resets(), want)
			}
		})
	}
}

// press is Start as the API takes it: the record says that the project starts
// before the manager has seen that it should.
func (r *databaseRig) press(t *testing.T) {
	t.Helper()
	r.pressed()
	r.again(t, siteA)
}

func (r *databaseRig) pressed() {
	r.sites.update(siteA, func(cs *ext.ContainerSite) {
		cs.RestartSeq++
		cs.Observed.Status, cs.Observed.Message = store.ContainerStarting, ""
	})
}

// nothingFound checks that nothing this process found of siteA's databases still
// counts.
func (r *databaseRig) nothingFound(t *testing.T) {
	t.Helper()
	r.m.mu.Lock()
	defer r.m.mu.Unlock()
	if d := r.m.databases[siteA]; len(d.unbroken)+len(d.noReplica) != 0 {
		t.Errorf("still counts: %v, %v", d.unbroken, d.noReplica)
	}
}

// An owner who tries something out starts a project again and again. The server
// said each time that its history has no gap, however soon the next start came.
func TestStartsInARow(t *testing.T) {
	for _, api := range []bool{true, false} {
		for scans := range 3 {
			t.Run(fmt.Sprintf("by the API %v, %d scans between", api, scans), func(t *testing.T) {
				r := newDatabaseRig(t)
				r.run(t, siteA, project(""))
				for range 6 {
					if _, reason := r.ready(t, siteA, "db"); reason != "" {
						t.Fatalf("reason = %q", reason)
					}
					for range scans {
						r.scan()
					}
					if api {
						r.press(t)
					} else {
						r.again(t, siteA)
					}
				}
				if _, reason := r.ready(t, siteA, "db"); reason != "" || r.resets() != 0 {
					t.Errorf("reason %q, %d resets", reason, r.resets())
				}
			})
		}
	}
}

// What was found just before a start is recorded also when that start fails
// before it touches anything: the next one may be another node's.
func TestAStartThatFailsRecordsWhatWasFound(t *testing.T) {
	for _, c := range []struct{ name, answer string }{
		{"no log", noLog},
		{"nobody can sign in", "ERROR 1045 (28000): Access denied"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newDatabaseRig(t)
			r.run(t, siteA, project(""))
			r.vouched(t)
			r.settings(c.answer)
			r.eng.started[containerName(siteA, "db")] = r.time.Add(time.Minute)
			r.look()
			capFor := r.m.capFor
			r.m.capFor = func(string) (int, error) { return 0, errors.New("the plan is unknown") }
			r.pressed()
			r.reconcile(t, siteA, true)
			if st := r.sites.get(siteA).Observed; st.Status != store.ContainerError || r.unbroken(t) {
				t.Errorf("recorded: %+v", st)
			}
			r.m.capFor = capFor
			r.newWriter(t, "node-b")
			r.settings(goodAnswer)
			r.press(t)
			if _, reason := r.ready(t, siteA, "db"); reason != "" || r.resets() != 1 {
				t.Errorf("on the next writer: %q, %d resets", reason, r.resets())
			}
		})
	}
}

// A look that began before a start can end after it. What it found is of the
// container before, and says nothing about the one that ran since.
func TestALookThatEndsAfterTheNextStart(t *testing.T) {
	for _, fails := range []bool{true, false} {
		t.Run(fmt.Sprintf("that start fails %v", fails), func(t *testing.T) {
			r := newDatabaseRig(t)
			r.run(t, siteA, project("  zz:\n    image: alpine-node-22\n    command: [\"node\", \"x\"]\n"))
			r.vouched(t)
			r.m.databases = nil // a new Sitebin asks again
			asked, goOn, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			r.eng.answer = func(name, statements string) (string, error) {
				if statements == settingsQuery {
					close(asked)
					<-goOn
				}
				return answerWell(name, statements)
			}
			was := r.time
			go func() {
				defer close(done)
				r.look()
			}()
			<-asked
			r.eng.startErr = func(b CreateBody) error {
				if fails && b.Labels[labelService] == "zz" {
					return &engineError{500, "no room"}
				}
				return nil
			}
			r.m.now = func() time.Time { return was.Add(time.Minute) }
			r.pressed()
			r.reconcile(t, siteA, true)
			close(goOn)
			<-done
			st := r.sites.get(siteA).Observed
			if failed := st.Status == store.ContainerError; failed != fails || r.m.upToDate(siteA, st)[0].Unbroken {
				t.Fatalf("recorded: %+v", st)
			}
			if fails {
				r.nothingFound(t)
			}
			r.eng.startErr, r.eng.answer = nil, answerWell
			r.m.now = func() time.Time { return r.time }
			r.press(t)
			if _, reason := r.ready(t, siteA, "db"); reason != "" || r.resets() != 1 {
				t.Errorf("reason %q, %d resets", reason, r.resets())
			}
		})
	}
}

// ends are the ways in which Sitebin ends a running project.
var ends = []struct {
	name string
	end  func(r *databaseRig) error
	back func(r *databaseRig)
}{
	{"Stop", func(r *databaseRig) error { return r.m.Stop(siteA) }, func(*databaseRig) {}},
	{"a change of the writer", func(r *databaseRig) error { return r.m.Suspend(context.Background()) }, func(r *databaseRig) { r.m.Unsuspend() }},
	{"the operator's lock", func(r *databaseRig) error {
		r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Locked = true })
		r.scan()
		return nil
	}, func(r *databaseRig) {
		r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Locked = false })
	}},
	{"its plan", func(r *databaseRig) error {
		capFor := r.m.capFor
		r.m.capFor = func(string) (int, error) { return 0, nil }
		r.m.enforcePlans(context.Background())
		r.m.capFor = capFor
		return nil
	}, func(*databaseRig) {}},
}

// Once a project has ended, its record alone says what is known of its
// databases. A restore takes the word from there, and so does a start on
// another node: nothing this process found before may bring it back.
func TestTheRecordHasTheLastWordOnceAProjectEnded(t *testing.T) {
	for _, c := range ends {
		t.Run(c.name, func(t *testing.T) {
			r := newDatabaseRig(t)
			r.run(t, siteA, project(""))
			r.look()
			if err := c.end(r); err != nil {
				t.Fatal(err)
			}
			r.nothingFound(t)
			c.back(r)
			if st := r.sites.get(siteA).Observed; st.Status != store.ContainerStopped || !r.unbroken(t) {
				t.Fatalf("recorded: %+v", st)
			}
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Observed.Services[0].Unbroken = false })
			r.press(t)
			if _, reason := r.ready(t, siteA, "db"); reason != "" || r.resets() != 1 {
				t.Errorf("reason %q, %d resets", reason, r.resets())
			}
		})
	}
}

// A look notes what the start could not.
func TestALookNotesARunWithoutTheSettings(t *testing.T) {
	for _, c := range []struct{ name, command string }{
		{"a database that could have them", ""},
		{"one with a wrapper", "    command: [\"sh\", \"-c\", \"exec docker-entrypoint.sh mysqld\"]\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newDatabaseRig(t)
			writable := r.readOnly(t)
			r.run(t, siteA, project(c.command))
			writable()
			if _, there := r.note(t, dbreplica.NoteWithoutSettings); there || r.hasSettings(t, siteA, "db") {
				t.Fatal("not the case this is about")
			}
			r.m.checkDatabases(context.Background(), siteA)
			if _, there := r.note(t, dbreplica.NoteWithoutSettings); !there {
				t.Error("not noted")
			}
		})
	}
	r := newDatabaseRig(t)
	r.run(t, siteA, project(""))
	r.m.checkDatabases(context.Background(), siteA)
	if _, there := r.note(t, dbreplica.NoteWithoutSettings); there {
		t.Error("noted of a database with the settings")
	}
}

// The account's file goes once the database is started without it.
func TestTheAccountsFileGoesWithTheSettings(t *testing.T) {
	r := newDatabaseRig(t)
	r.run(t, siteA, project(""))
	if _, err := os.Stat(r.file(siteA, "data", "account.sql")); err != nil {
		t.Fatal(err)
	}
	r.m.cfg.Databases.On = false
	r.again(t, siteA)
	if _, err := os.Stat(r.file(siteA, "data", "account.sql")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the account's file: %v", err)
	}
}

// Anybody could compute a password that comes from no secret.
func TestNoSettingsWithoutTheSecret(t *testing.T) {
	r := newDatabaseRig(t)
	r.m.cfg.Databases.Secret = nil
	r.run(t, siteA, project(""))
	r.scan()
	if _, reason := r.ready(t, siteA, "db"); reason != dbreplica.ReasonWriterOff || r.hasSettings(t, siteA, "db") || len(r.eng.asks) != 0 {
		t.Errorf("reason %q, settings %v, asked %v", reason, r.hasSettings(t, siteA, "db"), r.eng.asks)
	}
}

// fails is a database whose server ends as often as it is started: the looks
// find it so within the first minutes after the project's start.
func (r *databaseRig) fails(name string) {
	r.eng.setState(name, "restarting")
	for _, n := range []int{3, 6} {
		r.eng.restarts[name] = n
		r.look()
	}
}

func TestADatabaseThatDoesNotComeUpStartsWithoutTheSettings(t *testing.T) {
	r := newDatabaseRig(t)
	// Refused before, with a command that was another one.
	if err := dbreplica.SetNote(r.m.dataDir, siteA, "data", dbreplica.NoteRefused, "x"); err != nil {
		t.Fatal(err)
	}
	r.run(t, siteA, project(""))
	name := containerName(siteA, "db")
	r.eng.setState(name, "restarting")
	for _, c := range []struct {
		restarts int
		again    bool
		why      string
	}{
		{0, false, "the first start takes its time"},
		{2, false, "it may still come up"},
		{2, false, "nothing failed since"},
		{4, true, ""},
	} {
		r.eng.restarts[name] = c.restarts
		r.look()
		if again := r.kicked() > 0; again != c.again {
			t.Fatalf("after %d restarts, started again: %v; %s", c.restarts, again, c.why)
		}
	}
	if r.hasSettings(t, siteA, "db") {
		t.Fatal("it still has the settings")
	}
	if st := r.sites.get(siteA).Observed; st.Status != store.ContainerRunning {
		t.Errorf("state = %+v", st)
	}
	if _, reason := r.ready(t, siteA, "db"); reason != dbreplica.ReasonSettingsRefused {
		t.Errorf("reason = %q", reason)
	}
	// Its owner's next start does not try again, a change of the command does.
	r.again(t, siteA)
	if r.hasSettings(t, siteA, "db") {
		t.Error("they came back with the next start")
	}
	r.sites.update(siteA, func(cs *ext.ContainerSite) {
		cs.Compose = []byte(project("    command: --performance-schema=ON\n"))
	})
	r.again(t, siteA)
	if !r.hasSettings(t, siteA, "db") {
		t.Error("they do not come back with another command")
	}
}

// What the server did not start with may lie in a file that its owner has
// mended since, or in the memory it had. So the verdict ends by itself, and a
// person can end it.
func TestARefusalEnds(t *testing.T) {
	for _, c := range []struct {
		name string
		end  func(r *databaseRig) error
	}{
		{"after a week", func(r *databaseRig) error { r.time = r.time.Add(7 * 24 * time.Hour); return nil }},
		{"by hand", func(r *databaseRig) error { return dbreplica.ForgetRefusals(r.m.dataDir, siteA) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newDatabaseRig(t)
			r.run(t, siteA, project(""))
			r.fails(containerName(siteA, "db"))
			r.kicked()
			r.time = r.time.Add(5 * 24 * time.Hour)
			r.again(t, siteA)
			if _, reason := r.ready(t, siteA, "db"); r.hasSettings(t, siteA, "db") || reason != dbreplica.ReasonSettingsRefused {
				t.Fatalf("days later: reason %q", reason)
			}
			if err := c.end(r); err != nil {
				t.Fatal(err)
			}
			if _, reason := r.ready(t, siteA, "db"); reason != dbreplica.ReasonRestartNeeded {
				t.Errorf("reason = %q", reason)
			}
			r.again(t, siteA)
			if !r.hasSettings(t, siteA, "db") {
				t.Error("the settings did not come back")
			}
		})
	}
}

// A look never waits for a project's lock: whoever holds it may be at work for
// an hour, and may ask a database under it. The next look comes back to it.
func TestALookWaitsForNoProject(t *testing.T) {
	r := newDatabaseRig(t)
	r.run(t, siteA, project(""))
	l := r.m.siteLock(siteA)
	l.Lock()
	r.fails(containerName(siteA, "db"))
	if _, there := r.note(t, dbreplica.NoteRefused); !there {
		t.Fatal("not noted")
	}
	r.look()
	if n := len(r.m.kick); n != 0 {
		t.Errorf("started again %d times while somebody was at work on it", n)
	}
	l.Unlock()
	r.look()
	if n := r.kicked(); n != 1 || r.hasSettings(t, siteA, "db") {
		t.Errorf("then started again %d times, settings %v", n, r.hasSettings(t, siteA, "db"))
	}
	r.look()
	if n := r.kicked(); n != 0 {
		t.Errorf("and %d times more", n)
	}
}

// Somebody was at work on the project when the server was found not to come up,
// and it has come up since, for its owner mended a file.
func TestAServerThatCameUpMeanwhileIsLeftAlone(t *testing.T) {
	for _, c := range []struct {
		name string
		up   func(r *databaseRig, name string)
	}{
		{"it answers", func(r *databaseRig, name string) { r.eng.setState(name, "running"); r.look() }},
		{"it runs, and nobody can ask it", func(r *databaseRig, name string) {
			r.settings("ERROR 2003 (HY000): Can't connect")
			r.eng.setState(name, "running")
			r.look()
			r.look()
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newDatabaseRig(t)
			r.run(t, siteA, project(""))
			name := containerName(siteA, "db")
			l := r.m.siteLock(siteA)
			l.Lock()
			r.fails(name)
			if _, there := r.note(t, dbreplica.NoteRefused); !there {
				t.Fatal("not noted")
			}
			c.up(r, name)
			l.Unlock()
			r.look()
			if n := r.kicked(); n != 0 {
				t.Errorf("started again %d times", n)
			}
			if _, there := r.note(t, dbreplica.NoteRefused); there {
				t.Error("the refusal is still noted")
			}
			r.again(t, siteA)
			if !r.hasSettings(t, siteA, "db") {
				t.Error("the next start has no settings")
			}
		})
	}
}

// Another process finds the refusal noted. The server may have come up since,
// so that it is looked at anew before the start.
func TestALookSeesARefusalForItself(t *testing.T) {
	r := newDatabaseRig(t)
	r.run(t, siteA, project(""))
	l := r.m.siteLock(siteA)
	l.Lock()
	r.fails(containerName(siteA, "db"))
	l.Unlock()
	r.m.databases = nil
	r.time = r.time.Add(refusedWithin) // no other database is waited for
	r.look()
	if n := r.kicked(); n != 0 {
		t.Errorf("started again %d times at first sight", n)
	}
	r.look()
	if n := r.kicked(); n != 1 || r.hasSettings(t, siteA, "db") {
		t.Errorf("then started again %d times, settings %v", n, r.hasSettings(t, siteA, "db"))
	}
}

// A start at once stops every service of the project. One of its other
// databases may be in its recovery, for half an hour at most.
func TestAStartAtOnceWaitsForTheOtherDatabases(t *testing.T) {
	const silent = "ERROR 2003 (HY000): Can't connect"
	own := "0\n\tdb\trepl\t3306\n"
	db, copied := containerName(siteA, "db"), containerName(siteA, "copy")
	for _, c := range []struct {
		name  string
		finds func(r *databaseRig) // a look that wants a start
		noted dbreplica.Note
	}{
		{"its owner's replication", func(r *databaseRig) { r.look() }, dbreplica.NoteNoReplica},
		{"a server that does not come up", func(r *databaseRig) {
			own = noObstacle
			r.eng.setState(copied, "restarting")
			r.eng.restarts[copied] = loopRestarts
			r.look()
			r.look()
		}, dbreplica.NoteRefused},
	} {
		for _, answers := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, the other answers %v", c.name, answers), func(t *testing.T) {
				own = "0\n\tdb\trepl\t3306\n"
				r := newDatabaseRig(t)
				up := false
				r.eng.answer = func(name, statements string) (string, error) {
					switch {
					case name == db && !up:
						return silent, nil
					case name == copied && statements == obstacleQuery:
						return own, nil
					}
					return answerWell(name, statements)
				}
				r.run(t, siteA, replication)
				c.finds(r)
				if _, there, err := dbreplica.ReadNote(r.m.dataDir, siteA, "own", c.noted); !there || err != nil {
					t.Fatalf("noted %v, %v", there, err)
				}
				if answers {
					r.time = r.time.Add(refusedWithin - time.Minute)
					r.look()
					if n := r.kicked(); n != 0 {
						t.Fatalf("started again %d times while the other one was silent", n)
					}
					up = true
				} else {
					r.m.databases = nil // Sitebin was updated meanwhile
					r.look()
					r.time = r.time.Add(refusedWithin)
				}
				r.look()
				if n := r.kicked(); n != 1 || r.hasSettings(t, siteA, "copy") {
					t.Errorf("then started again %d times, settings %v", n, r.hasSettings(t, siteA, "copy"))
				}
			})
		}
	}
}

// Two that do not come up wait for each other no more than for one that runs
// without the settings: nobody asks that one.
func TestAStartAtOnceWaitsForNobodyWhoNeverAnswers(t *testing.T) {
	r := newDatabaseRig(t)
	r.run(t, siteA, replication)
	for range 2 {
		for _, service := range []string{"db", "copy"} {
			name := containerName(siteA, service)
			r.eng.setState(name, "restarting")
			r.eng.restarts[name] = loopRestarts
		}
		r.look()
	}
	if n := r.kicked(); n != 1 || r.hasSettings(t, siteA, "db") || r.hasSettings(t, siteA, "copy") {
		t.Errorf("both do not come up: started again %d times", n)
	}

	r = newDatabaseRig(t)
	r.m.cfg.Databases.On = false
	r.run(t, siteA, replication)
	r.m.cfg.Databases.On = true
	r.eng.containers[containerName(siteA, "copy")].body.Entrypoint = databaseEntrypoint
	r.eng.containers[containerName(siteA, "copy")].body.Cmd = []string{"--init-file=" + dbreplica.InitFile}
	r.eng.answer = func(name, statements string) (string, error) {
		if statements == obstacleQuery {
			return "0\n\tdb\trepl\t3306\n", nil
		}
		return answerWell(name, statements)
	}
	r.look()
	if n := r.kicked(); n != 1 {
		t.Errorf("beside one without the settings: started again %d times", n)
	}
}

// The project was started again since the look began: what it saw is over.
func TestALookComesTooLate(t *testing.T) {
	r := newDatabaseRig(t)
	r.run(t, siteA, project(""))
	name := containerName(siteA, "db")
	r.eng.setState(name, "restarting")
	r.eng.restarts[name] = 3
	r.look()
	r.eng.restarts[name] = 6
	asked := 0
	r.sites.onGet = func(id string) {
		if asked++; asked == 2 {
			r.sites.update(id, func(cs *ext.ContainerSite) { cs.Observed.AppliedAt = cs.Observed.AppliedAt.Add(time.Second) })
		}
	}
	r.look()
	if n := len(r.m.kick); n != 0 || asked != 2 {
		t.Errorf("started again %d times, asked for the site %d times", n, asked)
	}
}

// The Engine's number never goes down. A server that came up late and lets
// nobody in has not failed again.
func TestOldRestartsAreNoFailure(t *testing.T) {
	r := newDatabaseRig(t)
	r.run(t, siteA, project("    command: --skip-networking\n"))
	r.eng.restarts[containerName(siteA, "db")] = 5
	r.eng.answer = func(_, _ string) (string, error) { return "ERROR 2003 (HY000): Can't connect", nil }
	for range 3 {
		r.look()
	}
	if r.kicked() != 0 {
		t.Error("it was started again")
	}
}

// A server that does not take an option or the init file ends within seconds.
// Whatever ends one later is not the settings.
func TestALaterFaultIsNotTheSettings(t *testing.T) {
	for _, c := range []struct {
		name string
		up   func(r *databaseRig, name string)
	}{
		{"it answered", func(r *databaseRig, _ string) { r.look() }},
		{"it ran from one look to the next, and nobody could ask it", func(r *databaseRig, _ string) {
			r.eng.answer = func(_, _ string) (string, error) { return "ERROR 2003 (HY000): Can't connect", nil }
			r.look()
			r.look()
		}},
		{"its project was started long ago", func(r *databaseRig, _ string) {
			r.look()
			r.m.databases = nil // Sitebin was updated
			r.time = r.time.Add(time.Hour)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newDatabaseRig(t)
			r.run(t, siteA, project(""))
			name := containerName(siteA, "db")
			c.up(r, name)
			r.eng.setState(name, "restarting")
			for n := range 10 {
				r.eng.restarts[name], r.eng.started[name] = n, r.time.Add(time.Duration(n)*time.Minute)
				r.look()
				if _, there := r.note(t, dbreplica.NoteRefused); there || r.kicked() != 0 || !r.hasSettings(t, siteA, "db") {
					t.Fatalf("the settings were blamed after %d restarts", n)
				}
			}
		})
	}
}

// One that does not come up without them either has another fault.
func TestTheSettingsAreNotBlamedForAnotherFault(t *testing.T) {
	r := newDatabaseRig(t)
	r.run(t, siteA, project(""))
	name := containerName(siteA, "db")
	r.fails(name)
	if r.kicked() != 1 || r.hasSettings(t, siteA, "db") {
		t.Fatal("it still has the settings")
	}
	r.fails(name)
	if _, there := r.note(t, dbreplica.NoteRefused); there {
		t.Error("the note stayed")
	}
	if r.kicked() != 0 || r.hasSettings(t, siteA, "db") {
		t.Error("the project was started again by itself")
	}
}

// One that came up without them, and fails later, says nothing for them.
func TestTheRefusalStandsOnceTheServerRanWithoutTheSettings(t *testing.T) {
	r := newDatabaseRig(t)
	r.run(t, siteA, project(""))
	name := containerName(siteA, "db")
	r.fails(name)
	r.kicked()
	r.look() // it answers
	r.eng.started[name] = r.time.Add(time.Minute)
	r.fails(name)
	if _, there := r.note(t, dbreplica.NoteRefused); !there {
		t.Error("the note is gone")
	}
}

// ---- asking a running one ----

func TestReplicationReadyReasons(t *testing.T) {
	server := func(column int, value string) string {
		rows := strings.Split(goodAnswer, "\n")
		r := strings.Split(rows[0], "\t")
		r[column] = value
		return strings.Join(r, "\t") + "\n" + rows[1] + "\n"
	}
	for _, c := range []struct {
		name, answer string
		reason       dbreplica.Reason
		fails        bool
	}{
		{"ready", goodAnswer, "", false},
		{"no log", strings.Split(server(2, "0"), "\n")[0] + "\n", dbreplica.ReasonNoBinaryLog, false},
		{"no GTIDs", server(3, "OFF"), dbreplica.ReasonSettingsOverridden, false},
		{"statements in the log", server(4, "MIXED"), dbreplica.ReasonSettingsOverridden, false},
		{"weak commits", server(5, "0"), dbreplica.ReasonSettingsOverridden, false},
		{"weak commits of InnoDB", server(6, "2"), dbreplica.ReasonSettingsOverridden, false},
		{"another data folder", server(7, "/data/"), dbreplica.ReasonOwnDatadir, false},
		{"another port", server(8, "3310"), dbreplica.ReasonSettingsOverridden, false},
		{"no TLS versions", server(9, ""), dbreplica.ReasonTLSOff, false},
		{"a filter", strings.Replace(goodAnswer, "157\t\t", "157\tshop\t", 1), dbreplica.ReasonFilteredLog, false},
		{"the other filter", strings.Replace(goodAnswer, "157\t\t\t", "157\t\tshop\t", 1), dbreplica.ReasonFilteredLog, false},
		{"no account", "ERROR 1045 (28000): Access denied", dbreplica.ReasonNoAccount, false},
		{"a statement at each login that fails", "ERROR 1184 (08S01) at line 1: Aborted connection 9 to db: 'unconnected' user: 'sitebin_replica' host: '127.0.0.1' (init_connect command failed)", dbreplica.ReasonInitConnect, false},
		{"no TLS", "ERROR 2026 (HY000): SSL connection error", dbreplica.ReasonTLSOff, false},
		{"starting", "ERROR 2003 (HY000): Can't connect", dbreplica.ReasonNoConnection, false},
		{"full", "ERROR 1040 (HY000): Too many connections", dbreplica.ReasonNoConnection, false},
		{"another error", "ERROR 1064 (42000): syntax", "", true},
		{"nothing", "", "", true},
		{"nonsense", "hello\n", "", true},
		{"no server id", server(0, "../x"), "", true},
		{"a version with a line of its own", server(1, "8.4 <b>"), "", true},
		{"too much", strings.Repeat("x", askMax+1), "", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newDatabaseRig(t)
			r.run(t, siteA, project(""))
			r.eng.answer = func(_, _ string) (string, error) { return c.answer, nil }
			src, reason, err := r.m.ReplicationReady(context.Background(), siteA, "db")
			if reason != c.reason || (err != nil) != c.fails {
				t.Fatalf("reason %q, error %v; want %q", reason, err, c.reason)
			}
			if (reason != "" || err != nil) && src != (DatabaseSource{}) {
				t.Errorf("a source with it: %+v", src)
			}
			if reason == "" && err == nil && (src.Server != fakeUUID || src.Version != "8.4.11" || !src.Started.Equal(r.time) || !strings.HasSuffix(src.Addr, ":3306")) {
				t.Errorf("source = %+v", src)
			}
			// What the server said is kept, that it did not answer is not.
			r.eng.answer = func(_, _ string) (string, error) { return goodAnswer, nil }
			again, reason, err := r.m.ReplicationReady(context.Background(), siteA, "db")
			if c.fails || unreachable(c.reason) {
				if reason != "" || err != nil || again.Server != fakeUUID {
					t.Errorf("asked again: %+v, %q, %v", again, reason, err)
				}
			} else if reason != c.reason || err != nil || again != src {
				t.Errorf("again: %+v, %q, %v", again, reason, err)
			}
		})
	}
}

func TestReplicationReadyOfAProjectThatIsNot(t *testing.T) {
	r := newDatabaseRig(t)
	r.run(t, siteA, example)
	name := containerName(siteA, "db")
	want := func(what string, reason dbreplica.Reason) {
		t.Helper()
		if src, got := r.ready(t, siteA, "db"); got != reason || src != (DatabaseSource{}) {
			t.Errorf("%s: %+v, %q; want %q", what, src, got, reason)
		}
	}
	r.eng.setState(name, "exited")
	want("a container that ended", dbreplica.ReasonStopped)
	r.eng.setState(name, "restarting")
	want("one the Engine starts again", dbreplica.ReasonStopped)
	r.eng.setState(name, "running")
	r.eng.ips[name+"|"+networkName(siteA)] = ""
	want("one without an address", dbreplica.ReasonStopped)
	r.eng.ips[name+"|"+networkName(siteA)] = "192.0.2.1"
	r.eng.containers[name].body.Entrypoint = nil
	want("one from before the settings", dbreplica.ReasonRestartNeeded)

	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Observed.Status = store.ContainerError })
	want("a project in error", dbreplica.ReasonStopped)
	r.sites.update(siteA, func(cs *ext.ContainerSite) {
		cs.Observed.Status = store.ContainerRunning
		cs.Compose = []byte(postgresProject)
	})
	want("a service that is gone", dbreplica.ReasonStopped)
	if _, reason := r.ready(t, siteA, "pg"); reason != dbreplica.ReasonPostgres {
		t.Errorf("PostgreSQL: %q", reason)
	}
	r.m.cfg.Databases.On = false
	want("the setting off", dbreplica.ReasonWriterOff)
	r.m.cfg.Databases.On = true
	if _, _, err := r.m.ReplicationReady(context.Background(), siteB, "db"); !errors.Is(err, ext.ErrSiteGone) {
		t.Errorf("a site that is gone: %v", err)
	}
	r.sites.add(siteB, "acct", example)
	r.reconcile(t, siteB, true)
	if _, _, err := r.m.ReplicationReady(context.Background(), siteB, "app"); err == nil {
		t.Error("a service that is no database: no error")
	}
}

func TestTheSourceIsTheLabelledContainersAddress(t *testing.T) {
	r := newDatabaseRig(t)
	r.run(t, siteB, example)
	r.run(t, siteA, example)
	a, b := containerName(siteA, "db"), containerName(siteB, "db")
	// The database is on a second network, too, and another node's container
	// carries the same labels.
	r.eng.containers[a].nets = append(r.eng.containers[a].nets, "elsewhere")
	r.eng.ips[a+"|elsewhere"] = "198.51.100.9"
	r.eng.put("other", objLabels(siteA, "db", "node-b"), "running")
	r.eng.answer = func(name, _ string) (string, error) {
		if name == b {
			return strings.Replace(goodAnswer, "3e11fa47", "bbbbbbbb", 1), nil
		}
		return goodAnswer, nil
	}
	for site, name := range map[string]string{siteA: a, siteB: b} {
		src, reason := r.ready(t, site, "db")
		if want := r.eng.ips[name+"|"+networkName(site)] + ":3306"; reason != "" || src.Addr != want {
			t.Errorf("%s: %+v, %q; want %s", site, src, reason, want)
		}
		if got := strings.HasPrefix(src.Server, "bbbb"); got != (site == siteB) {
			t.Errorf("%s: server %s", site, src.Server)
		}
	}
}

// A container that started again is another server.
func TestAStartEndsAnAnswer(t *testing.T) {
	r := newDatabaseRig(t)
	r.run(t, siteA, project(""))
	name := containerName(siteA, "db")
	first, _ := r.ready(t, siteA, "db")
	r.eng.answer = func(_, _ string) (string, error) { return strings.Replace(goodAnswer, "3e11fa47", "bbbbbbbb", 1), nil }
	if again, _ := r.ready(t, siteA, "db"); again != first {
		t.Errorf("asked twice: %+v", again)
	}
	r.eng.started[name] = r.time.Add(time.Minute)
	src, reason := r.ready(t, siteA, "db")
	if reason != "" || !strings.HasPrefix(src.Server, "bbbbbbbb") || !src.Started.Equal(r.time.Add(time.Minute)) {
		t.Errorf("after a start: %+v, %q", src, reason)
	}
}

// ---- what the database itself says ----

func TestNoSettingsOnceAReplicaIsImpossible(t *testing.T) {
	r := newDatabaseRig(t)
	r.run(t, siteA, project(""))
	tables := noObstacle
	r.eng.answer = func(_, statements string) (string, error) {
		if statements == obstacleQuery {
			return tables, nil
		}
		return goodAnswer, nil
	}
	r.look()
	if _, there := r.note(t, dbreplica.NoteNoReplica); there {
		t.Fatal("noted without a reason")
	}
	tables = "2\n"
	was := r.eng.containerIDs()
	r.look()
	if _, reason := r.ready(t, siteA, "db"); reason != "" {
		t.Errorf("looked again before a day passed: %q", reason)
	}
	r.time = r.time.Add(recheckAfter)
	r.look()
	r.scan()
	if _, reason := r.ready(t, siteA, "db"); reason != dbreplica.ReasonNotInnoDB {
		t.Errorf("reason = %q", reason)
	}
	if !r.hasSettings(t, siteA, "db") || r.kicked() != 0 || r.eng.containerIDs()[containerName(siteA, "db")] != was[containerName(siteA, "db")] {
		t.Error("the running database was touched")
	}
	if got := r.sites.get(siteA).Observed.Notes; !slices.Equal(got, []string{"not-innodb"}) {
		t.Errorf("notes = %q", got)
	}
	// The next start leaves them away, and looks again.
	r.again(t, siteA)
	if r.hasSettings(t, siteA, "db") {
		t.Error("the next start has the settings")
	}
	r.look()
	if _, reason := r.ready(t, siteA, "db"); reason != dbreplica.ReasonNotInnoDB {
		t.Errorf("reason after it = %q", reason)
	}
	// Once nothing is in the way, they come back with the start after.
	tables = noObstacle
	r.time = r.time.Add(recheckAfter)
	r.look()
	if _, reason := r.ready(t, siteA, "db"); reason != dbreplica.ReasonRestartNeeded {
		t.Errorf("reason with the obstacle gone = %q", reason)
	}
	r.again(t, siteA)
	if !r.hasSettings(t, siteA, "db") {
		t.Error("the settings did not come back")
	}
}

// Its owner made the database anew, as one does who was told that its tables
// are in the way. Without the init file nobody can look into the new one.
func TestADatabaseMadeAnewGetsTheSettings(t *testing.T) {
	r := newDatabaseRig(t)
	if err := dbreplica.SetNote(r.m.dataDir, siteA, "data", dbreplica.NoteNoReplica, string(dbreplica.ReasonNotInnoDB)); err != nil {
		t.Fatal(err)
	}
	r.run(t, siteA, project(""))
	for _, c := range []struct {
		answer string
		noted  bool
	}{
		{"ERROR 2003 (HY000): Can't connect", true},
		{"ERROR 2026 (HY000): SSL connection error", true},
		{"ERROR 1045 (28000): Access denied", false},
	} {
		r.eng.answer = func(_, _ string) (string, error) { return c.answer, nil }
		r.time = r.time.Add(recheckAfter)
		r.look()
		if _, there := r.note(t, dbreplica.NoteNoReplica); there != c.noted {
			t.Fatalf("%s: noted %v", c.answer, there)
		}
	}
	r.scan()
	if got := r.sites.get(siteA).Observed.Notes; len(got) != 0 {
		t.Errorf("its owner reads %q", got)
	}
	r.again(t, siteA)
	if !r.hasSettings(t, siteA, "db") {
		t.Error("the next start has no settings")
	}
}

// Nobody asks a database with a wrapper, so nobody can say that what was in the
// way is gone.
func TestAWrapperTakesNoNoteAway(t *testing.T) {
	r := newDatabaseRig(t)
	if err := dbreplica.SetNote(r.m.dataDir, siteA, "data", dbreplica.NoteNoReplica, string(dbreplica.ReasonNotInnoDB)); err != nil {
		t.Fatal(err)
	}
	r.run(t, siteA, project("    command: [\"sh\", \"-c\", \"exec docker-entrypoint.sh mysqld\"]\n"))
	r.look()
	if _, there := r.note(t, dbreplica.NoteNoReplica); !there {
		t.Error("the note is gone")
	}
}

// replication is a project whose owner replicates one database into another,
// which only files of theirs say.
const replication = `services:
  db:
    image: mysql-8.4
    volumes: ["data:/var/lib/mysql", "conf-1:/etc/mysql/conf.d:ro"]
  copy:
    image: mysql-8.4
    volumes: ["own:/var/lib/mysql", "conf-2:/etc/mysql/conf.d:ro"]
  wrapped:
    image: mysql-8.4
    command: ["sh", "-c", "exec docker-entrypoint.sh mysqld"]
    volumes: ["third:/var/lib/mysql"]
`

// The settings stop an owner's replication at both its ends, and only one of
// them says that there is any.
func TestAnOwnersReplicationIsLeftAlone(t *testing.T) {
	r := newDatabaseRig(t)
	status := "0\nWaiting for source to send event\tdb\trepl\t3306\n"
	r.eng.answer = func(name, statements string) (string, error) {
		switch {
		case statements == obstacleQuery && name == containerName(siteA, "copy"):
			return status, nil
		case statements == obstacleQuery:
			return noObstacle, nil
		}
		return goodAnswer, nil
	}
	both := func(want bool) {
		t.Helper()
		for _, service := range []string{"db", "copy"} {
			if got := r.hasSettings(t, siteA, service); got != want {
				t.Errorf("%s has the settings: %v", service, got)
			}
		}
	}
	reasons := func(want dbreplica.Reason) {
		t.Helper()
		for _, service := range []string{"db", "copy"} {
			if _, reason := r.ready(t, siteA, service); reason != want {
				t.Errorf("%s: %q, want %q", service, reason, want)
			}
		}
	}
	r.run(t, siteA, replication)
	both(true)
	r.look()
	reasons(dbreplica.ReasonOwnReplication)
	if n := r.kicked(); n != 1 {
		t.Fatalf("started again %d times", n)
	}
	both(false)
	notes := func(want ...string) {
		t.Helper()
		r.scan()
		r.scan()
		if got := r.sites.get(siteA).Observed.Notes; !slices.Equal(got, want) {
			t.Errorf("its owner reads %q, want %q", got, want)
		}
	}
	notes("own-replication")
	for range 3 {
		r.time = r.time.Add(recheckAfter)
		r.look()
	}
	reasons(dbreplica.ReasonOwnReplication)
	r.again(t, siteA)
	r.look()
	both(false)

	// It ends, but nobody can say so while one of them does not answer.
	status = "ERROR 2003 (HY000): Can't connect"
	r.time = r.time.Add(recheckAfter)
	r.look()
	reasons(dbreplica.ReasonOwnReplication)
	status = "ERROR 2026 (HY000): SSL connection error"
	r.time = r.time.Add(recheckAfter)
	r.look()
	notes("own-replication")
	status = noObstacle
	r.time = r.time.Add(recheckAfter)
	r.look()
	reasons(dbreplica.ReasonRestartNeeded)
	notes()
	if n := r.kicked(); n != 0 {
		t.Errorf("started again %d times for settings that can wait", n)
	}
	r.again(t, siteA)
	both(true)
	if n := r.resets(); n != 0 {
		t.Errorf("%d resets", n)
	}
}

// noReplica is what siteA's record says of why its database has no replica.
func (r *databaseRig) noReplica(t *testing.T) string {
	t.Helper()
	for _, s := range r.sites.get(siteA).Observed.Services {
		if s.Name == "db" {
			return s.NoReplica
		}
	}
	t.Fatal("no database in the record")
	return ""
}

// What one node found out about a database, the next writer knows from the
// record. Else the settings would stop its owner's replication, its app or its
// server once more at each change.
func TestANewWriterKnowsWhatADatabaseCannotHave(t *testing.T) {
	tables := func(r *databaseRig, answer string) {
		r.eng.answer = func(name, statements string) (string, error) {
			if statements == obstacleQuery {
				return answer, nil
			}
			return answerWell(name, statements)
		}
	}
	mended := func(r *databaseRig) {
		tables(r, noObstacle)
		r.time = r.time.Add(recheckAfter)
		r.look()
	}
	for _, c := range []struct {
		name, compose string
		reason        dbreplica.Reason
		finds         func(r *databaseRig)
		gone          func(r *databaseRig) // on the new writer
	}{
		{"its owner's replication", replication, dbreplica.ReasonOwnReplication, func(r *databaseRig) {
			tables(r, "0\n\tdb\trepl\t3306\n")
			r.look()
			r.kicked()
		}, mended},
		{"tables that are not InnoDB's", project(""), dbreplica.ReasonNotInnoDB, func(r *databaseRig) {
			tables(r, "2\n")
			r.scan()
		}, mended},
		{"a server that does not come up with them", project(""), dbreplica.ReasonSettingsRefused, func(r *databaseRig) {
			r.fails(containerName(siteA, "db"))
			r.kicked()
		}, func(r *databaseRig) { r.time = r.time.Add(refusalLasts) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newDatabaseRig(t)
			r.run(t, siteA, c.compose)
			if got := r.noReplica(t); got != "" {
				t.Errorf("before anybody looked: %q", got)
			}
			c.finds(r)
			if err := r.m.Suspend(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := r.noReplica(t); got != string(c.reason) {
				t.Errorf("the writer that hands over says %q", got)
			}
			r.m.Unsuspend()
			for _, node := range []string{"node-b", "node-c"} {
				r.newWriter(t, node)
				r.again(t, siteA)
				if _, reason := r.ready(t, siteA, "db"); r.hasSettings(t, siteA, "db") || reason != c.reason {
					t.Errorf("%s: settings %v, reason %q", node, r.hasSettings(t, siteA, "db"), reason)
				}
				r.look()
				if n := r.kicked(); n != 0 {
					t.Errorf("%s: started again %d times", node, n)
				}
				if got := r.noReplica(t); got != string(c.reason) {
					t.Errorf("%s says %q", node, got)
				}
			}
			// The new writer goes on with it as if it had found it itself.
			c.gone(r)
			r.again(t, siteA)
			if got := r.noReplica(t); !r.hasSettings(t, siteA, "db") || got != "" {
				t.Errorf("once it is over: settings %v, the record says %q", r.hasSettings(t, siteA, "db"), got)
			}
		})
	}
}

// A refusal was the word on one command, and ends when somebody takes it back.
// The record alone does not bring it back.
func TestARecordedRefusalIsNoVerdictForEver(t *testing.T) {
	for _, c := range []struct {
		name string
		then func(t *testing.T, r *databaseRig)
	}{
		{"another command", func(t *testing.T, r *databaseRig) {
			r.sites.update(siteA, func(cs *ext.ContainerSite) {
				cs.Compose = []byte(project("    command: --performance-schema=ON\n"))
			})
		}},
		{"taken back by hand while the project stood still", func(t *testing.T, r *databaseRig) {
			r.again(t, siteA)
			if err := errors.Join(r.m.Stop(siteA), dbreplica.ForgetRefusals(r.m.dataDir, siteA)); err != nil {
				t.Fatal(err)
			}
			r.m.databases = nil
			if got := r.noReplica(t); got != string(dbreplica.ReasonSettingsRefused) {
				t.Fatalf("the record says %q", got)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newDatabaseRig(t)
			r.run(t, siteA, project(""))
			r.fails(containerName(siteA, "db"))
			r.kicked()
			r.newWriter(t, "node-b")
			c.then(t, r)
			r.again(t, siteA)
			if got := r.noReplica(t); !r.hasSettings(t, siteA, "db") || got != "" {
				t.Errorf("settings %v, the record says %q", r.hasSettings(t, siteA, "db"), got)
			}
		})
	}
}

// The reason is a folder's, and the service with it may have another name now.
func TestTheRecordedReasonIsOfItsFolder(t *testing.T) {
	r := newDatabaseRig(t)
	two := project("  other:\n    image: mysql-8.4\n    volumes: [\"own:/var/lib/mysql\"]\n")
	r.run(t, siteA, two)
	r.sites.update(siteA, func(cs *ext.ContainerSite) {
		cs.Observed.Services[0].NoReplica = string(dbreplica.ReasonNotInnoDB)
		cs.Compose = []byte(strings.Replace(two, "db:", "store:", 1))
	})
	r.newWriter(t, "node-b")
	r.again(t, siteA)
	if r.hasSettings(t, siteA, "store") || !r.hasSettings(t, siteA, "other") {
		t.Errorf("settings: store %v, other %v", r.hasSettings(t, siteA, "store"), r.hasSettings(t, siteA, "other"))
	}
}

// What a look found since the last scan is recorded before a project stops:
// another node may start it.
func TestAStopRecordsWhatWasFound(t *testing.T) {
	r := newDatabaseRig(t)
	r.eng.answer = func(name, statements string) (string, error) {
		if statements == obstacleQuery {
			return "2\n", nil
		}
		return answerWell(name, statements)
	}
	r.run(t, siteA, project(""))
	r.look()
	if err := r.m.Stop(siteA); err != nil {
		t.Fatal(err)
	}
	if got := r.noReplica(t); got != string(dbreplica.ReasonNotInnoDB) || !r.unbroken(t) {
		t.Errorf("recorded: %q, unbroken %v", got, r.unbroken(t))
	}
}

// However Sitebin ends a project, its record says what was found since the last
// scan, and never that the history of a database has no gap while this node has
// noted one.
func TestHoweverAProjectEndsItsRecordSaysWhatWasFound(t *testing.T) {
	for _, c := range ends {
		for _, updated := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, a new Sitebin %v", c.name, updated), func(t *testing.T) {
				r := newDatabaseRig(t)
				r.run(t, siteA, project(""))
				r.vouched(t)
				r.eng.answer = func(name, statements string) (string, error) {
					switch statements {
					case settingsQuery:
						return noLog, nil
					case obstacleQuery:
						return "2\n", nil
					}
					return answerWell(name, statements)
				}
				r.eng.started[containerName(siteA, "db")] = r.time.Add(time.Minute)
				r.look()
				if _, there := r.note(t, dbreplica.NoteWithoutSettings); !there || !r.unbroken(t) {
					t.Fatal("not the case this is about")
				}
				if updated {
					r.m.databases = nil
				}
				if err := c.end(r); err != nil {
					t.Fatal(err)
				}
				if st := r.sites.get(siteA).Observed; st.Status != store.ContainerStopped || r.unbroken(t) {
					t.Errorf("recorded: %+v", st)
				}
				if got := r.noReplica(t); !updated && got != string(dbreplica.ReasonNotInnoDB) {
					t.Errorf("why it has no replica: %q", got)
				}
			})
		}
	}
}

// Containers that cannot be stopped for a change of the writer may run on, and
// what was found of their databases stays with them.
func TestAStopThatFailsKeepsWhatWasFound(t *testing.T) {
	r := newDatabaseRig(t)
	r.run(t, siteA, project(""))
	r.look()
	if r.unbroken(t) {
		t.Fatal("not the case this is about")
	}
	r.eng.removeErr[containerName(siteA, "db")] = errors.New("the Engine is busy")
	if err := r.m.Suspend(context.Background()); err == nil {
		t.Fatal("no error")
	}
	if st := r.sites.get(siteA).Observed; st.Status != store.ContainerRunning || !r.unbroken(t) {
		t.Errorf("recorded: %+v", st)
	}
	// It runs on, and what is found of it from now on counts.
	r.m.Unsuspend()
	r.settings("ERROR 1045 (28000): Access denied")
	r.eng.started[containerName(siteA, "db")] = r.time.Add(time.Minute)
	r.scan()
	r.scan()
	if r.unbroken(t) {
		t.Error("the word stands")
	}
}

// What nobody can ask or find out now stays as it is recorded.
func TestWhatIsRecordedStaysWhileNobodyCanLook(t *testing.T) {
	const reason = string(dbreplica.ReasonNotInnoDB)
	for _, c := range []struct {
		name  string
		then  func(r *databaseRig)
		after string // the next start, and a look
	}{
		{"with a wrapper", func(r *databaseRig) {
			r.sites.update(siteA, func(cs *ext.ContainerSite) {
				cs.Compose = []byte(project("    command: [\"sh\", \"-c\", \"exec docker-entrypoint.sh mysqld\"]\n"))
			})
		}, reason},
		{"with the setting off", func(r *databaseRig) { r.m.cfg.Databases.On = false }, reason},
		{"with a start that fails", func(r *databaseRig) {
			r.eng.startErr = func(CreateBody) error { return &engineError{500, "no room"} }
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.RestartSeq++ })
			r.m.reconcileID(context.Background(), siteA, true)
			r.eng.startErr = nil
		}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newDatabaseRig(t)
			r.run(t, siteA, project(""))
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Observed.Services[0].NoReplica = reason })
			r.newWriter(t, "node-b")
			c.then(r)
			if got := r.noReplica(t); got != reason {
				t.Errorf("before the start: %q", got)
			}
			r.again(t, siteA)
			r.scan()
			r.scan()
			if got := r.noReplica(t); r.hasSettings(t, siteA, "db") || got != c.after {
				t.Errorf("settings %v, the record says %q", r.hasSettings(t, siteA, "db"), got)
			}
		})
	}
}

// Without the notes the next start would bring the settings back, and the look
// after it start the project again, and so on.
func TestNoStartForWhatCannotBeNoted(t *testing.T) {
	r := newDatabaseRig(t)
	r.eng.answer = func(name, statements string) (string, error) {
		if statements != obstacleQuery {
			return answerWell(name, statements)
		}
		if name == containerName(siteA, "copy") { // the last one that is asked
			if err := os.MkdirAll(filepath.Join(r.file(siteA, "data", string(dbreplica.NoteNoReplica)), "in the way"), 0o700); err != nil {
				t.Error(err)
			}
		}
		return "0\n\tdb\trepl\t3306\n", nil
	}
	r.run(t, siteA, replication)
	r.look()
	if n := r.kicked(); n != 0 {
		t.Errorf("started again %d times", n)
	}
}

// A database that Sitebin itself made from a replica may still know its source.
func TestAFormerReplicaIsNotItsOwners(t *testing.T) {
	r := newDatabaseRig(t)
	r.run(t, siteA, project(""))
	r.eng.answer = func(_, statements string) (string, error) {
		return "0\n\tsitebin-source\t" + dbreplica.User + "\t3306\n", nil
	}
	r.m.checkDatabases(context.Background(), siteA)
	if text, there := r.note(t, dbreplica.NoteNoReplica); there {
		t.Errorf("noted %q", text)
	}
}

// What a database wrote without the settings is in no replica's history. One
// that was made before would go on behind it and never miss a row.
func TestAHistoryWithAGapBeginsAgain(t *testing.T) {
	r := newDatabaseRig(t)
	name := containerName(siteA, "db")
	resets := func() (n int) {
		for _, s := range r.eng.statements(name) {
			if s == resetByHand {
				n++
			}
		}
		return n
	}
	r.run(t, siteA, project(""))
	r.ready(t, siteA, "db")
	r.again(t, siteA)
	r.ready(t, siteA, "db")
	if resets() != 0 {
		t.Fatal("a history without a gap began again")
	}
	r.m.cfg.Databases.On = false
	r.again(t, siteA)
	r.m.cfg.Databases.On = true
	if _, reason := r.ready(t, siteA, "db"); reason != dbreplica.ReasonRestartNeeded || resets() != 0 {
		t.Fatalf("without the settings: %q, %d resets", reason, resets())
	}
	r.again(t, siteA)
	if resets() != 0 {
		t.Fatal("before anybody asked")
	}
	// Nobody gets a source before it is done.
	r.eng.answer = func(name, statements string) (string, error) {
		if statements == resetByHand {
			return "ERROR 1227 (42000): Access denied", nil
		}
		return answerWell(name, statements)
	}
	if src, _, err := r.m.ReplicationReady(context.Background(), siteA, "db"); err == nil || src != (DatabaseSource{}) {
		t.Errorf("with a history that has a gap: %+v, %v", src, err)
	}
	r.eng.answer = answerWell
	for range 2 {
		if src, reason := r.ready(t, siteA, "db"); reason != "" || src.Server == "" {
			t.Errorf("after it: %+v, %q", src, reason)
		}
	}
	if resets() != 2 { // the one that failed, and the one that did not
		t.Errorf("%d resets", resets())
	}
	r.scan()
	r.scan() // it records what the first one found
	r.again(t, siteA)
	r.ready(t, siteA, "db")
	if resets() != 2 {
		t.Error("it began again a second time")
	}
}

// Somebody of the owner's reads the log, or the database follows another one:
// both would lose their place with it.
func TestNoHistoryBeginsAgainUnderAnOwnersReplication(t *testing.T) {
	r := newDatabaseRig(t)
	if err := dbreplica.SetNote(r.m.dataDir, siteA, "data", dbreplica.NoteWithoutSettings, ""); err != nil {
		t.Fatal(err)
	}
	r.run(t, siteA, project(""))
	answer := ""
	r.eng.answer = func(name, statements string) (string, error) {
		if statements == readersQuery {
			return answer, nil
		}
		return answerWell(name, statements)
	}
	for _, c := range []struct {
		answer string
		reason dbreplica.Reason
		fails  bool
	}{
		{"1\n", dbreplica.ReasonOwnReplication, false},
		{"0\n\tdb\trepl\t3306\n", dbreplica.ReasonOwnReplication, false},
		{"", "", true},
		{"hello\n", "", true},
		{"ERROR 1227 (42000): Access denied", "", true},
	} {
		answer = c.answer
		src, reason, err := r.m.ReplicationReady(context.Background(), siteA, "db")
		if reason != c.reason || (err != nil) != c.fails || src != (DatabaseSource{}) {
			t.Errorf("%q: %+v, %q, %v", c.answer, src, reason, err)
		}
	}
	if _, there := r.note(t, dbreplica.NoteWithoutSettings); r.resets() != 0 || !there {
		t.Fatalf("%d resets, still noted: %v", r.resets(), there)
	}
	// Once they are gone it does, and Sitebin's own reader is none of them.
	answer = "0\n\tsitebin-source\t" + dbreplica.User + "\t3306\n"
	if src, reason := r.ready(t, siteA, "db"); reason != "" || src.Server == "" || r.resets() != 1 {
		t.Errorf("then %+v, %q, %d resets", src, reason, r.resets())
	}
}

// Who asks waits for all of the questions together no longer than for one, and
// so does a look, which has the other databases waiting.
func TestOneDeadlineForAllQuestions(t *testing.T) {
	for _, c := range []struct {
		name string
		ask  func(r *databaseRig)
		want int
	}{
		{"a follower", func(r *databaseRig) { r.ready(t, siteA, "db") }, 3},
		{"a look", func(r *databaseRig) { r.look() }, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newDatabaseRig(t)
			if err := dbreplica.SetNote(r.m.dataDir, siteA, "data", dbreplica.NoteWithoutSettings, ""); err != nil {
				t.Fatal(err)
			}
			r.run(t, siteA, project(""))
			before := time.Now()
			c.ask(r)
			if len(r.eng.until) != c.want {
				t.Fatalf("asked %q", r.eng.statements(containerName(siteA, "db")))
			}
			for _, until := range r.eng.until {
				if !until.Equal(r.eng.until[0]) || until.Before(before) || until.After(time.Now().Add(askTimeout)) {
					t.Errorf("deadlines %v", r.eng.until)
				}
			}
		})
	}
}

// What a look found holds for the start it looked at.
func TestTheWordIsOfTheLastStart(t *testing.T) {
	r := newDatabaseRig(t)
	r.run(t, siteA, project(""))
	r.scan()
	r.scan()
	if !r.unbroken(t) {
		t.Fatal("no word for a history without a gap")
	}
	r.m.cfg.Databases.On = false
	r.again(t, siteA)
	r.scan()
	r.scan()
	if r.unbroken(t) {
		t.Error("the word stands for a run without the settings")
	}
}

func TestSavedVariablesAreToldOncePerStart(t *testing.T) {
	r := newDatabaseRig(t)
	r.run(t, siteA, project(""))
	dir := filepath.Join(siteFiles(r.m.dataDir, siteA), "data")
	put := func(s string) {
		t.Helper()
		if err := errors.Join(os.MkdirAll(dir, 0o700), os.WriteFile(filepath.Join(dir, "mysqld-auto.cnf"), []byte(s), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	put(`{"Version":2,"mysql_static_variables":{"innodb_log_file_size":{"Value":"SECRETVALUE"}},"mysql_dynamic_variables":{"max_connections":{"Value":"9"},"Bad Name\n":{}}}`)
	look := func() []string {
		return warnings(logged(func() { r.m.checkDatabases(context.Background(), siteA) }), siteA)
	}
	got := look()
	if len(got) != 1 || !strings.Contains(got[0], "innodb_log_file_size max_connections") || strings.Contains(got[0], "SECRETVALUE") || strings.Contains(got[0], "Bad") {
		t.Errorf("warnings = %q", got)
	}
	r.time = r.time.Add(recheckAfter)
	if got := look(); len(got) != 0 {
		t.Errorf("a day later: %q", got)
	}
	r.scan()
	if got := r.sites.get(siteA).Observed.Notes; !slices.Equal(got, []string{"persisted-settings"}) {
		t.Errorf("notes = %q", got)
	}
	r.again(t, siteA)
	if got := look(); len(got) != 1 {
		t.Errorf("after a start: %q", got)
	}
	for _, s := range []string{"", "{", "[]", `{"Version":2}`, `{"Version":2,"mysql_dynamic_variables":{}}`, `{"mysql_static_variables":[1]}`} {
		put(s)
		if got := savedVariables(siteFiles(r.m.dataDir, siteA), "data"); len(got) != 0 {
			t.Errorf("%q has %q", s, got)
		}
	}
	put(`{"Version":1,"mysql_server":{"max_connections":{"Value":"9"},"mysql_server_static_options":{"back_log":{"Value":"9"}}}}`)
	if got := savedVariables(siteFiles(r.m.dataDir, siteA), "data"); !slices.Equal(got, []string{"back_log", "max_connections"}) {
		t.Errorf("MySQL 8.0's: %q", got)
	}
}

// A database that runs has the account of the instance secret it was started
// with. With another secret its project is started again, once, and its history
// goes on: no replica has to be made anew.
func TestANewSecretStartsTheProjectsWithAReplicaAgain(t *testing.T) {
	r := newDatabaseRig(t)
	r.run(t, siteA, project(""))
	r.vouched(t)
	inUse := string(r.m.cfg.Databases.Secret)
	answer := r.eng.answer
	r.eng.answer = func(name, statements string) (string, error) {
		if inUse != string(r.m.cfg.Databases.Secret) {
			return "ERROR 1045 (28000): Access denied", nil
		}
		return answer(name, statements)
	}
	r.m.cfg.Databases.Secret = []byte("another secret")
	r.m.databases = nil // another process
	r.time = r.time.Add(48 * time.Hour)
	if _, reason := r.ready(t, siteA, "db"); reason != dbreplica.ReasonNoAccount {
		t.Errorf("reason = %q", reason)
	}
	r.look()
	if notes, _ := r.m.databaseNotes(r.sites.get(siteA)); len(notes) != 0 {
		t.Errorf("the owner is told %q", notes)
	}
	resets := r.resets()
	if n := r.kicked(); n != 1 {
		t.Fatalf("started again %d times", n)
	}
	inUse = "another secret"
	if !r.hasSettings(t, siteA, "db") {
		t.Error("without the settings")
	}
	r.vouched(t)
	if _, there := r.note(t, dbreplica.NoteWithoutSettings); there || r.resets() != resets {
		t.Errorf("a gap is noted: %v; its history began again %d times", there, r.resets()-resets)
	}
	if _, reason := r.ready(t, siteA, "db"); reason != "" {
		t.Errorf("reason = %q", reason)
	}

	// The account was dropped, or never made: a start alone does not help.
	r.again(t, siteA)
	inUse = "none"
	r.look()
	if n := r.kicked(); n != 0 {
		t.Errorf("started again %d times without another secret", n)
	}
}

// A project that is created again takes along what its database has said since
// the state was last recorded: its history has no gap.
func TestAProjectCreatedAgainKeepsItsDatabasesWord(t *testing.T) {
	r := newDatabaseRig(t)
	r.run(t, siteA, project(""))
	r.look()
	if r.unbroken(t) {
		t.Fatal("the word is recorded already")
	}
	resets, before := r.resets(), r.body(t, siteA, "db")
	r.m.queueRenewal(siteA, true)
	r.time = r.time.Add(time.Hour)
	created := r.eng.created
	r.reconcile(t, siteA, false)
	r.up(siteA)
	if r.eng.created == created || !r.hasSettings(t, siteA, "db") {
		t.Fatalf("not created again with the settings: %+v", before)
	}
	r.vouched(t)
	if _, there := r.note(t, dbreplica.NoteWithoutSettings); there || r.resets() != resets {
		t.Errorf("a gap is noted: %v; its history began again %d times", there, r.resets()-resets)
	}
}

func TestTheOwnersNotesFollowTheDatabase(t *testing.T) {
	r := newDatabaseRig(t)
	r.run(t, siteA, project(""))
	r.eng.answer = func(_, _ string) (string, error) { return "ERROR 1045 (28000): Access denied", nil }
	r.m.checkDatabases(context.Background(), siteA)
	r.scan()
	if got := r.sites.get(siteA).Observed.Notes; !slices.Equal(got, []string{"no-account"}) {
		t.Fatalf("notes = %q", got)
	}
	r.time = r.time.Add(recheckAfter)
	r.eng.answer = func(_, _ string) (string, error) { return "ERROR 1184 (08S01) at line 1: Aborted connection", nil }
	r.look()
	r.scan()
	if got := r.sites.get(siteA).Observed.Notes; !slices.Equal(got, []string{"init-connect"}) {
		t.Fatalf("notes with an init_connect that fails = %q", got)
	}
	r.time = r.time.Add(recheckAfter)
	r.eng.answer = func(_, _ string) (string, error) { return "ERROR 1045 (28000): Access denied", nil }
	r.look()
	r.scan()
	// Another process knows nothing yet, and takes nothing away.
	r.m.mu.Lock()
	r.m.databases = nil
	r.m.watching = true // no look of its own
	r.m.mu.Unlock()
	r.m.fullScan(context.Background())
	if got := r.sites.get(siteA).Observed.Notes; !slices.Equal(got, []string{"no-account"}) {
		t.Errorf("notes without a look = %q", got)
	}
	r.m.mu.Lock()
	r.m.watching = false
	r.m.mu.Unlock()
	r.eng.answer = func(_, _ string) (string, error) { return noObstacle, nil }
	r.m.checkDatabases(context.Background(), siteA)
	r.scan()
	if got := r.sites.get(siteA).Observed.Notes; len(got) != 0 {
		t.Errorf("notes of a database that is well = %q", got)
	}
}

// ---- around it ----

// The files a node keeps for a site's databases go with the site, and with
// nothing else.
func TestTheDatabaseFilesGoWithTheSite(t *testing.T) {
	r := newDatabaseRig(t)
	r.run(t, siteA, project(""))
	r.run(t, siteB, project(""))
	kept := func(site string) bool {
		_, err := os.Stat(r.file(site, "data", "account.sql"))
		return err == nil
	}
	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Enabled = false })
	r.reconcile(t, siteA, true)
	if !kept(siteA) {
		t.Error("they went with a stop")
	}
	r.sites.remove(siteA)
	r.reconcile(t, siteA, false)
	if kept(siteA) || !kept(siteB) {
		t.Errorf("after the site is gone: %v, another's %v", kept(siteA), kept(siteB))
	}
}

// Nothing asks for a site that is gone, so the scan looks for what is left of
// it. What it cannot read stays.
func TestTheFilesOfAGoneSiteAreFound(t *testing.T) {
	r := newDatabaseRig(t)
	kept := func(site string) bool {
		_, err := os.Stat(r.file(site, "data", "account.sql"))
		return err == nil
	}
	stop := func(site string) {
		r.sites.update(site, func(cs *ext.ContainerSite) { cs.Enabled = false })
		r.reconcile(t, site, true)
	}
	for _, site := range []string{siteA, siteB} {
		r.run(t, site, project(""))
		stop(site)
	}
	r.scan()
	if !kept(siteA) || !kept(siteB) {
		t.Fatal("the files of a stopped project went")
	}
	r.sites.remove(siteA)
	l := r.m.siteLock(siteA)
	l.Lock()
	r.scan()
	if !kept(siteA) {
		t.Error("removed while somebody was at work on the site")
	}
	l.Unlock()
	r.scan()
	if kept(siteA) || !kept(siteB) {
		t.Errorf("after the site is gone: %v, another's %v", kept(siteA), kept(siteB))
	}

	// A site that left container mode is no container site, and still there.
	r.sites.unlisted = map[string]bool{siteB: true}
	r.scan()
	if !kept(siteB) {
		t.Error("the files of a site that is there went")
	}
	r.sites.getErr = errors.New("a disk that does not answer")
	r.scan()
	if !kept(siteB) {
		t.Error("the files went with a site that could not be read")
	}
}

// The site went between the list of them and its turn.
func TestASiteThatGoesDuringTheScan(t *testing.T) {
	r := newDatabaseRig(t)
	r.run(t, siteA, project(""))
	r.sites.onGet = func(id string) { r.sites.remove(id) }
	r.m.scanSite(context.Background(), r.sites.get(siteA), nil)
	if _, err := os.Stat(r.file(siteA, "data", "account.sql")); err == nil {
		t.Error("its account's file is still there")
	}
}

// An update of Sitebin leaves a running project alone, whatever its databases
// were started with.
func TestARunningProjectIsNotRestartedForTheSettings(t *testing.T) {
	r := newDatabaseRig(t)
	r.m.cfg.Databases.On = false
	r.run(t, siteA, example)
	r.m.cfg.Databases.On = true
	was := r.eng.containerIDs()
	for range 3 {
		r.time = r.time.Add(recheckAfter)
		r.scan()
		r.reconcile(t, siteA, false)
		r.m.checkDatabases(context.Background(), siteA)
	}
	if now := r.eng.containerIDs(); fmt.Sprint(now) != fmt.Sprint(was) {
		t.Errorf("containers %v, then %v", was, now)
	}
	if n := len(r.eng.statements(containerName(siteA, "db"))); n != 0 {
		t.Errorf("a database without the settings was asked %d times", n)
	}
}

// The scan does not wait for a server that takes its time.
func TestTheScanDoesNotWaitForADatabase(t *testing.T) {
	r := newDatabaseRig(t)
	r.run(t, siteA, project(""))
	asked, answer := make(chan struct{}), make(chan struct{})
	var n atomic.Int32
	r.eng.answer = func(_, _ string) (string, error) {
		if n.Add(1) == 1 {
			close(asked)
		}
		<-answer
		return "ERROR 2003 (HY000): Can't connect", nil // the next look asks again
	}
	r.m.fullScan(context.Background())
	<-asked
	r.m.fullScan(context.Background()) // a look is under way: no second one
	time.Sleep(20 * time.Millisecond)  // a second one would wait for the database now
	close(answer)
	r.looked()
	w := r.m.watched(siteA, "db")
	w.lock.Lock() // after everyone who waits for it
	w.lock.Unlock()
	if n.Load() != 1 {
		t.Errorf("asked %d times", n.Load())
	}
}
