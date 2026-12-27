//go:build ee

package containers

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/internal/ext"
)

const (
	replicaNode = "nodeabcdefghijklmnopqrst23"
	replicaData = "d-0a1b2c3d"

	replicaProject = `services:
  db:
    image: mysql-8.4
    environment:
      MYSQL_ROOT_PASSWORD: rootpassword
      MYSQL_DATABASE: appdb
      LD_PRELOAD: /etc/mysql/conf.d/x.so
    command: ["mysqld", "--max-connections=50"]
    volumes:
      - mydata:/var/lib/mysql
      - conf:/etc/mysql/conf.d
`
)

var replicaLimits = ext.ContainerLimits{MemoryMB: 512, CPUs: 0.5, Pids: 256}

// newReplicaManager has a data directory with a site's config folder and an
// empty folder for its replica.
func newReplicaManager(t *testing.T) *ReplicaManager {
	t.Helper()
	dir := t.TempDir()
	for _, d := range []string{
		"sites/" + siteA + "/files/conf",
		dbreplica.DataPath(siteA, "mydata", replicaData),
	} {
		if err := os.MkdirAll(filepath.Join(dir, filepath.FromSlash(d)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return &ReplicaManager{
		cfg:   ReplicaConfig{Config: Config{DataDir: dir, Node: replicaNode}},
		mount: dataMount{kind: "bind", source: "/srv/sitebin/data"},
		uid:   1000, gid: 1000,
		secret: []byte("an instance's secret"),
	}
}

func replicaServiceOf(t *testing.T, compose string) Service {
	t.Helper()
	spec, err := Parse([]byte(compose))
	if err != nil {
		t.Fatal(err)
	}
	for _, sv := range spec.Services {
		if sv.Name == "db" {
			return sv
		}
	}
	t.Fatal("no service db")
	return Service{}
}

func replicaRecord() dbreplica.Record {
	return dbreplica.Record{Folder: "mydata", Service: "db", Data: replicaData}
}

// bothBodies are the two containers of a replica of sv.
func bothBodies(m *ReplicaManager, sv Service) (map[string]CreateBody, error) {
	rep, err := m.replicaBody(siteA, sv, replicaRecord(), replicaLimits)
	ini, ierr := m.initBody(siteA, sv, replicaData, replicaLimits)
	if (err == nil) != (ierr == nil) {
		return nil, errors.New("only one of the two is refused")
	}
	return map[string]CreateBody{"the replica's": rep, "the initializing": ini}, err
}

func bodyJSON(t *testing.T, b CreateBody) string {
	t.Helper()
	j, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	return string(j)
}

const (
	replicaForced = `"--gtid-mode=ON","--enforce-gtid-consistency=ON","--binlog-format=ROW","--log-replica-updates=ON",` +
		`"--binlog-error-action=ABORT_SERVER","--sync-binlog=1",` +
		`"--innodb-flush-log-at-trx-commit=1","--binlog-expire-logs-seconds=86400","--max-binlog-size=64M","--plugin-load-add=mysql_clone.so",` +
		`"--skip-replica-start=ON","--persisted-globals-load=OFF","--init-file=/etc/sitebin/account.sql"`
	replicaHeld = `"Memory":536870912,"MemorySwap":536870912,"NanoCpus":500000000,"PidsLimit":256,"CapDrop":["ALL"],` +
		`"SecurityOpt":["no-new-privileges:true"],"ReadonlyRootfs":true,` +
		`"Tmpfs":{"/tmp":"rw,nosuid,nodev,size=64m,mode=1777","/var/run/mysqld":"rw,nosuid,nodev,size=1m,mode=1777"},` +
		`"Mounts":[{"Type":"bind","Source":"/srv/sitebin/data/cluster/node/replicas/` + siteA + `/mydata/` + replicaData + `","Target":"/var/lib/mysql"},` +
		`{"Type":"bind","Source":"/srv/sitebin/data/sites/` + siteA + `/files/conf","Target":"/etc/mysql/conf.d","ReadOnly":true},` +
		`{"Type":"bind","Source":"/srv/sitebin/data/cluster/node/replicas/` + siteA + `/mydata/account","Target":"/etc/sitebin","ReadOnly":true}],` +
		`"RestartPolicy":{"Name":"no"},"LogConfig":{"Type":"json-file","Config":{"max-file":"2","max-size":"10m"}}`
	replicaBegins = `{"Image":"mysql@sha256:0744ee5ef89ce6ccfa13de3e579fe6b9e27f93dd70da9c06d2c908b1b193fb8d","Hostname":"sitebin-replica",` +
		`"User":"1000:1000","Entrypoint":["/usr/sbin/mysqld"],"Cmd":["--max-connections=50",` + replicaForced
	replicaLabels = `"io.sitebin.folder":"mydata","io.sitebin.node":"` + replicaNode + `","io.sitebin.replica":"true",`
	replicaPlace  = `"io.sitebin.service":"db","io.sitebin.site":"` + siteA + `"}`
)

func TestReplicaBodyGolden(t *testing.T) {
	m := newReplicaManager(t)
	b, err := m.replicaBody(siteA, replicaServiceOf(t, replicaProject), replicaRecord(), replicaLimits)
	if err != nil {
		t.Fatal(err)
	}
	hash := b.Labels[labelReplicaConfig]
	if len(hash) != 64 {
		t.Errorf("the config label is %q", hash)
	}
	want := replicaBegins + `,"--server-id=2033378010","--super-read-only=ON","--event-scheduler=OFF","--skip-networking=ON","--mysqlx=OFF",` +
		`"--default-time-zone=SYSTEM","--relay-log=relay","--relay-log-index=relay.index","--relay-log-purge=ON","--relay-log-recovery=ON",` +
		`"--replica-net-timeout=30","--replica-parallel-workers=4","--replica-parallel-type=LOGICAL_CLOCK","--replica-preserve-commit-order=ON",` +
		`"--replica-skip-errors=OFF","--replica-exec-mode=STRICT","--replica-type-conversions=","--replica-sql-verify-checksum=ON",` +
		`"--replica-transaction-retries=10","--replica-max-allowed-packet=1G","--replica-pending-jobs-size-max=128M","--replica-load-tmpdir=/tmp",` +
		`"--rpl-stop-replica-timeout=31536000","--replicate-same-server-id=OFF","--init-replica=","--init-connect=","--loose-group-replication-start-on-boot=OFF","--socket=/var/run/mysqld/mysqld.sock"],"WorkingDir":"/var/lib/mysql",` +
		`"Labels":{` + replicaLabels + `"io.sitebin.replica-config":"` + hash + `",` + replicaPlace + `,"HostConfig":{` + replicaHeld +
		`,"NetworkMode":"sb-` + siteA + `-db_replica-nodeabcd","Init":true}}`
	if got := bodyJSON(t, b); got != want {
		t.Errorf("the replica's container changed:\n got %s\nwant %s", got, want)
	}
}

func TestInitBodyGolden(t *testing.T) {
	m := newReplicaManager(t)
	b, err := m.initBody(siteA, replicaServiceOf(t, replicaProject), replicaData, replicaLimits)
	if err != nil {
		t.Fatal(err)
	}
	want := replicaBegins + `,"--server-id=338777167","--default-time-zone=SYSTEM","--initialize-insecure"],"WorkingDir":"/var/lib/mysql",` +
		`"Labels":{` + replicaLabels + replicaPlace + `,"HostConfig":{` + replicaHeld + `,"NetworkMode":"none","Init":true}}`
	if got := bodyJSON(t, b); got != want {
		t.Errorf("the initializing container changed:\n got %s\nwant %s", got, want)
	}
	// mysqld ends half-way through on an empty --init-file=.
	for _, a := range b.Cmd {
		if strings.HasSuffix(a, "=") {
			t.Errorf("%s has no value", a)
		}
	}
}

// The environment is the entrypoint's and has the passwords; mysqld reads a
// few variables too, and one of the loader's would run what it names.
func TestReplicaBodyHasNoCustomerEnvironment(t *testing.T) {
	bodies, err := bothBodies(newReplicaManager(t), replicaServiceOf(t, replicaProject))
	if err != nil {
		t.Fatal(err)
	}
	for name, b := range bodies {
		j := bodyJSON(t, b)
		if len(b.Env) != 0 || strings.Contains(j, "rootpassword") || strings.Contains(j, "PRELOAD") {
			t.Errorf("%s container has the project's environment: %v", name, b.Env)
		}
		if strings.Contains(j, dbreplica.Password([]byte("an instance's secret"), siteA, "mydata")) {
			t.Errorf("%s container shows the account's password", name)
		}
	}
}

// The image has a user of its own, mysql, whom the server's files would belong
// to without this one. Nobody but their owner can move them, and it would only
// show when the replica has to take the primary's place.
func TestAReplicasContainersRunAsThePrimarysUser(t *testing.T) {
	m := newReplicaManager(t)
	sv := replicaServiceOf(t, replicaProject)
	uid, gid := containerIDs()
	if own := os.Getuid(); own >= 0 && (uid != own || gid != os.Getgid()) {
		t.Errorf("containers run as %d:%d, not as Sitebin", uid, gid)
	}
	for _, ids := range [][2]int{{uid, gid}, {4711, 4712}} {
		primary := newManager(m.cfg.Config, nil, newFakeSites(), nil)
		if primary.uid != uid || primary.gid != gid {
			t.Fatalf("a project's containers run as %d:%d, and Sitebin as %d:%d", primary.uid, primary.gid, uid, gid)
		}
		primary.uid, primary.gid = ids[0], ids[1]
		m.uid, m.gid = ids[0], ids[1]
		pb, err := primary.createBody(t.Context(), siteA, sv, m.mount, replicaLimits, "none")
		if err != nil {
			t.Fatal(err)
		}
		bodies, err := bothBodies(m, sv)
		if err != nil {
			t.Fatal(err)
		}
		for name, b := range bodies {
			if want := fmt.Sprintf("%d:%d", ids[0], ids[1]); b.User != want || pb.User != want {
				t.Errorf("%s container runs as %q and the primary as %q, want %s", name, b.User, pb.User, want)
			}
			// Without a capability and with nothing but mysqld in it, no
			// container can change that, or the folder's owner.
			if !slices.Equal(b.Entrypoint, []string{"/usr/sbin/mysqld"}) || !slices.Equal(b.HostConfig.CapDrop, []string{"ALL"}) {
				t.Errorf("%s container runs %q without %q", name, b.Entrypoint, b.HostConfig.CapDrop)
			}
		}
	}
}

// Docker answers for a container's hostname as it does for its aliases, and
// Sitebin is in this network as well as in the projects'.
func TestAReplicaDoesNotAnswerToTheServicesName(t *testing.T) {
	bodies, err := bothBodies(newReplicaManager(t), replicaServiceOf(t, replicaProject))
	if err != nil {
		t.Fatal(err)
	}
	for name, b := range bodies {
		if b.Hostname != "sitebin-replica" || b.NetworkingConfig != nil {
			t.Errorf("%s container answers to %q and %+v", name, b.Hostname, b.NetworkingConfig)
		}
		if b.Labels[labelManaged] != "" {
			t.Errorf("%s container is taken for one of the project's", name)
		}
	}
}

// A project may have a service called db-replica-nodeabcd, or one more of it.
func TestAReplicasNamesAreNoServices(t *testing.T) {
	seen := map[string]bool{}
	for _, service := range []string{"db", "db-replica-nodeabcd", "db-replica-nodeabcd-init", "db-init"} {
		if !dbreplica.ValidService(service) {
			t.Fatalf("no service can be called %s", service)
		}
		for _, n := range []string{
			containerName(siteA, service), replicaName(siteA, service, replicaNode), replicaInitName(siteA, service, replicaNode),
		} {
			if seen[n] {
				t.Errorf("%s is the name of two containers", n)
			}
			seen[n] = true
		}
	}
	// Neither can any other service have one of them.
	for _, n := range []string{replicaName(siteA, "db", replicaNode), replicaInitName(siteA, "db", replicaNode)} {
		if service := strings.TrimPrefix(n, containerName(siteA, "")); dbreplica.ValidService(service) {
			t.Errorf("%s is a service's container", n)
		}
	}
}

func TestTheReplicaContainerNeverInitializes(t *testing.T) {
	m := newReplicaManager(t)
	sv := replicaServiceOf(t, replicaProject)
	b, err := m.replicaBody(siteA, sv, replicaRecord(), replicaLimits)
	if err != nil {
		t.Fatal(err)
	}
	// No shell and no entrypoint of the image's, which would make a database
	// in an empty folder.
	if !slices.Equal(b.Entrypoint, []string{"/usr/sbin/mysqld"}) {
		t.Errorf("the entrypoint is %q", b.Entrypoint)
	}
	for _, a := range b.Cmd {
		if strings.Contains(a, "initialize") {
			t.Errorf("the replica would run with %s", a)
		}
	}
	// Whatever makes mysqld do something else than serve: it would end with 0
	// and leave no database, or make one.
	for _, a := range []string{
		"--initialize", "--initialize-insecure", "--initialize_insecure", "--initialize-i", "--loose-initialize", "--loose_initialize", "--enable-initialize", "--initialize=1",
		"-I", "-vI", "--help", "--hel", "-?", "--version", "-V", "--validate-config", "--validate_config=ON", "--daemonize", "-D", "--",
	} {
		for _, cmd := range [][]string{{"mysqld", a}, {"mysqld", "--max-connections=50", a}, {"--max-connections=50", a}} {
			sv.Command = cmd
			_, err := bothBodies(m, sv)
			wantReason(t, strings.Join(cmd, " "), err, dbreplica.ReasonWrapper)
		}
	}
}

func wantReason(t *testing.T, what string, err error, want dbreplica.Reason) {
	t.Helper()
	var nr *noReplicaError
	if !errors.As(err, &nr) || nr.Reason != want {
		t.Errorf("%s: %v, want the reason %s", what, err, want)
	}
}

func TestAReplicaRunsWithTheServicesOwnSettings(t *testing.T) {
	m := newReplicaManager(t)
	sv := replicaServiceOf(t, replicaProject)
	catalogue := []string{"--performance-schema=OFF", "--innodb-buffer-pool-size=128M", "--secure-file-priv=NULL"}
	for _, c := range []struct {
		name    string
		command []string
		own     []string
		logBin  bool // a name for the log is forced
	}{
		{"none", nil, catalogue, false},
		{"mysqld alone", []string{"mysqld"}, nil, false},
		{"only settings", []string{"--sql-mode=ANSI", "-uroot"}, []string{"--sql-mode=ANSI", "-uroot"}, false},
		{"an option file, which has to stay the first", []string{"mysqld", "--defaults-file=my.cnf", "--port=3307"}, []string{"--defaults-file=my.cnf", "--port=3307"}, false},
		{"a log that is off", []string{"mysqld", "--skip-log-bin"}, []string{"--skip-log-bin"}, true},
		{"the same in another spelling", []string{"--disable_log_bin"}, []string{"--disable_log_bin"}, true},
		{"off, and on again", []string{"--skip-log-bin", "--log-bin=mine"}, []string{"--skip-log-bin", "--log-bin=mine"}, false},
		{"a log of its own", []string{"--log_bin=mine"}, []string{"--log_bin=mine"}, false},
	} {
		sv.Command = c.command
		before := slices.Clone(sv.Image.Cmd)
		bodies, err := bothBodies(m, sv)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		for name, forced := range map[string][]string{
			"the replica's":    dbreplica.ReplicaFlags(replicaNode, c.logBin),
			"the initializing": append(dbreplica.PrimaryFlags(replicaNode, c.logBin), "--default-time-zone=SYSTEM", "--initialize-insecure"),
		} {
			if got, want := bodies[name].Cmd, slices.Concat(c.own, forced); !slices.Equal(got, want) {
				t.Errorf("%s: %s command is\n%q, want\n%q", c.name, name, got, want)
			}
		}
		if !slices.Equal(before, sv.Image.Cmd) {
			t.Fatalf("%s: the catalogue changed", c.name)
		}
	}
	for _, cmd := range [][]string{{"sh", "-c", "exec mysqld"}, {"/usr/sbin/mysqld"}, {"docker-entrypoint.sh", "mysqld"}, {""}} {
		sv.Command = cmd
		_, err := bothBodies(m, sv)
		wantReason(t, strings.Join(cmd, " "), err, dbreplica.ReasonWrapper)
	}
}

// What only acts on a replica, or only while a database is made, does nothing
// at the primary. So nobody saw what a value for it does, and it is not taken
// from the service. mysqld takes the last of two.
func TestTheServiceDoesNotDecideWhatOnlyAReplicaDoes(t *testing.T) {
	m := newReplicaManager(t)
	sv := replicaServiceOf(t, replicaProject)
	sv.Command = []string{
		// The names of the zones are in tables that an empty database does not have.
		"--default-time-zone=Europe/Vienna",
		"--relay-log-purge=OFF", "--relay-log-index=/etc/mysql/conf.d/relay", "--init-replica=DROP DATABASE app",
		"--init-connect=INSERT INTO app.logins VALUES (NOW())", // this one does something there, too
		"--replica-type-conversions=ALL_LOSSY", "--replica-sql-verify-checksum=OFF", "--replica-transaction-retries=0",
		"--replica-max-allowed-packet=1M", "--replica-pending-jobs-size-max=1G", "--replica-load-tmpdir=/etc/mysql/conf.d",
		"--rpl-stop-replica-timeout=2", "--replicate-same-server-id=ON",
	}
	bodies, err := bothBodies(m, sv)
	if err != nil {
		t.Fatal(err)
	}
	last := func(b CreateBody) map[string]string {
		of := map[string]string{}
		for _, a := range b.Cmd {
			name, value, _ := strings.Cut(a, "=")
			of[name] = value
		}
		return of
	}
	replica, initial := last(bodies["the replica's"]), last(bodies["the initializing"])
	for _, a := range sv.Command {
		name, value, _ := strings.Cut(a, "=")
		if replica[name] == value {
			t.Errorf("the replica runs with the service's %s", a)
		}
	}
	if z := initial["--default-time-zone"]; z != "SYSTEM" {
		t.Errorf("a database is made in the time zone %s", z)
	}
	for _, a := range dbreplica.PrimaryFlags(replicaNode, true) {
		if strings.Contains(a, "time-zone") {
			t.Errorf("the primary loses its own time zone to %s", a)
		}
	}
}

// Everything of the project is read-only for a replica, and nothing of it lies
// where Sitebin has something of its own.
func TestWhatAReplicaMounts(t *testing.T) {
	m := newReplicaManager(t)
	conf := Mount{Type: "bind", Source: "/srv/sitebin/data/sites/" + siteA + "/files/conf", ReadOnly: true}
	at := func(target string) []Mount { c := conf; c.Target = target; return []Mount{c} }
	data := Volume{Folder: "mydata", Target: "/var/lib/mysql"}
	for _, c := range []struct {
		name    string
		volumes []Volume
		mounts  []Mount // besides the data and the account
		tmpfs   string  // a mount in memory besides the two scratch folders
		reason  dbreplica.Reason
	}{
		{name: "config files", volumes: []Volume{data, {Folder: "conf", Target: "/etc/mysql/conf.d"}}, mounts: at("/etc/mysql/conf.d")},
		{name: "in another order", volumes: []Volume{{Folder: "conf", Target: "/certs", ReadOnly: true}, data}, mounts: at("/certs")},
		{name: "below a scratch folder", volumes: []Volume{data, {Folder: "conf", Target: "/tmp/certs"}}, mounts: at("/tmp/certs")},
		// The writer makes a folder nobody uploaded; a copy has none without a file in it.
		{name: "a folder that is not here", volumes: []Volume{data, {Folder: "empty", Target: "/etc/mysql/conf.d"}}, tmpfs: "/etc/mysql/conf.d"},
		{name: "the data a second time", volumes: []Volume{data, {Folder: "mydata", Target: "/backup"}}, tmpfs: "/backup"},
		// The replica needs scratch space it can write to.
		{name: "over /tmp", volumes: []Volume{data, {Folder: "conf", Target: "/tmp"}}},
		{name: "over the socket's folder", volumes: []Volume{data, {Folder: "conf", Target: "/var/run/mysqld"}}},
		{name: "over the socket's folder by its other name", volumes: []Volume{data, {Folder: "conf", Target: "/run/mysqld"}}},

		{name: "no folder for the data", volumes: []Volume{{Folder: "conf", Target: "/etc/mysql/conf.d"}}, reason: dbreplica.ReasonNoVolume},
		{name: "in the data", volumes: []Volume{data, {Folder: "conf", Target: "/var/lib/mysql/app"}}, reason: dbreplica.ReasonMountInTheWay},
		{name: "above the data", volumes: []Volume{data, {Folder: "conf", Target: "/var/lib"}}, reason: dbreplica.ReasonMountInTheWay},
		{name: "over the account", volumes: []Volume{data, {Folder: "conf", Target: "/etc/sitebin"}}, reason: dbreplica.ReasonMountInTheWay},
		{name: "in the account's folder", volumes: []Volume{data, {Folder: "conf", Target: "/etc/sitebin/account.sql"}}, reason: dbreplica.ReasonMountInTheWay},
		{name: "above the account", volumes: []Volume{data, {Folder: "conf", Target: "/etc"}}, reason: dbreplica.ReasonMountInTheWay},
		{name: "above the socket", volumes: []Volume{data, {Folder: "conf", Target: "/run"}}, reason: dbreplica.ReasonMountInTheWay},
		{name: "in the place of a program", volumes: []Volume{data, {Folder: "conf", Target: "/usr/bin/mysql"}}, reason: dbreplica.ReasonMountInTheWay},
		{name: "over the programs", volumes: []Volume{data, {Folder: "conf", Target: "/usr/sbin"}}, reason: dbreplica.ReasonMountInTheWay},
		{name: "above the programs", volumes: []Volume{data, {Folder: "conf", Target: "/usr"}}, reason: dbreplica.ReasonMountInTheWay},
		{name: "over programs of the image's own", volumes: []Volume{data, {Folder: "conf", Target: "/usr/local/bin"}}, reason: dbreplica.ReasonMountInTheWay},
		{name: "over the programs by their other name", volumes: []Volume{data, {Folder: "conf", Target: "/bin"}}, reason: dbreplica.ReasonMountInTheWay},
		{name: "over the libraries", volumes: []Volume{data, {Folder: "conf", Target: "/lib64"}}, reason: dbreplica.ReasonMountInTheWay},
		{name: "in the server's plugins", volumes: []Volume{data, {Folder: "conf", Target: "/usr/lib64/mysql/plugin"}}, reason: dbreplica.ReasonMountInTheWay},
		{name: "beside the programs", volumes: []Volume{data, {Folder: "conf", Target: "/usr/share/zones"}}, mounts: at("/usr/share/zones")},
		{name: "at the socket", volumes: []Volume{data, {Folder: "conf", Target: "/run/mysqld/mysqld.sock"}}, reason: dbreplica.ReasonMountInTheWay},
	} {
		sv := replicaServiceOf(t, replicaProject)
		sv.Volumes = c.volumes
		bodies, err := bothBodies(m, sv)
		if c.reason != "" {
			wantReason(t, c.name, err, c.reason)
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		own := "/srv/sitebin/data/cluster/node/replicas/" + siteA + "/mydata/"
		want := append([]Mount{{Type: "bind", Source: own + replicaData, Target: "/var/lib/mysql"}}, c.mounts...)
		want = append(want, Mount{Type: "bind", Source: own + "account", Target: "/etc/sitebin", ReadOnly: true})
		for name, b := range bodies {
			if !reflect.DeepEqual(b.HostConfig.Mounts, want) {
				t.Errorf("%s: %s container mounts\n%+v, want\n%+v", c.name, name, b.HostConfig.Mounts, want)
			}
			scratch := map[string]string{"/tmp": sv.Image.Tmpfs["/tmp"], "/var/run/mysqld": sv.Image.Tmpfs["/var/run/mysqld"]}
			if c.tmpfs != "" {
				scratch[c.tmpfs] = emptyFolder
			}
			if !reflect.DeepEqual(b.HostConfig.Tmpfs, scratch) {
				t.Errorf("%s: %s container has in memory %v, want %v", c.name, name, b.HostConfig.Tmpfs, scratch)
			}
		}
	}
	if _, err := os.Lstat(filepath.Join(m.cfg.DataDir, "sites", siteA, "files", "empty")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a folder was made in a site that belongs to the writer: %v", err)
	}
}

// A replica has the project's folders read-only, and its data folder new: a
// server that writes into one of them, or into a folder that somebody made in
// the data, does not start.
func TestAServerThatWritesElsewhereHasNoReplica(t *testing.T) {
	m := newReplicaManager(t)
	sv := replicaServiceOf(t, replicaProject)
	sv.Volumes = append(sv.Volumes, Volume{Folder: "logs", Target: "/logs"}, Volume{Folder: "scratch", Target: "/tmp"}, Volume{Folder: "sock", Target: "/run/mysqld"})
	for _, cmd := range [][]string{
		{"--tmpdir=/logs"}, {"--tmpdir", "/logs/tmp"}, {"-t", "/logs"}, {"-t/logs"}, {"-vt/logs"}, {"--tmpdir=/tmp:/logs"}, {"--tmpdir=/tmp/below"},
		{"--tmpdir=/var/lib/mysql/tmp"}, {"--tmpdir=tmp"}, {"--loose-tmpdir=/logs"}, {"--tmpdi=/logs"}, {"--tmpdir=/var/lib/mysql/../../../logs"},
		{"--log-bin=/logs/bin"}, {"--log_bin=/logs/bin"}, {"--log-bin=/var/lib/mysql/logs/bin"}, {"--log-bin=logs/bin"}, {"--log-bin=/tmp/bin"},
		{"--log-bin-index=/logs/bin.index"}, {"--log-error=/logs/error.log"}, {"--log-err=/logs/error.log"}, {"--log-error=/run/mysqld/error.log"},
		{"--log-error=/var/run/mysqld/error.log"},
		{"--pid-file=/logs/mysqld.pid"}, {"--pid-file", "/logs/mysqld.pid"},
		{"--innodb-tmpdir=/logs"}, {"--innodb-undo-directory=/logs/undo"}, {"--innodb-undo-directory=./undo"}, {"--innodb-log-group-home-dir=/logs"},
		{"--innodb-data-home-dir=/logs"}, {"--innodb-doublewrite-dir=/logs"}, {"--innodb-temp-tablespaces-dir=/logs"},
		{"--innodb-directories=/var/lib/mysql;/logs/tables"},
		{"--innodb-data-file-path=/logs/ibdata1:12M:autoextend"}, {"--innodb-data-file-path=sub/ibdata1:12M"},
		{"--innodb_data_file_path", "ibdata1:12M;/logs/ibdata2:12M:autoextend:max:1G"}, {"--innodb-data-file-path=/tmp/ibdata1:12M"},
		{"--innodb-temp-data-file-path=/logs/ibtmp1:12M:autoextend"},
		{"--tmpdir=/logs", "--tmpdir=/tmp"}, // MySQL takes the last; to say so is not worth a mistake
	} {
		sv.Command = append([]string{"mysqld"}, cmd...)
		_, err := bothBodies(m, sv)
		wantReason(t, strings.Join(cmd, " "), err, dbreplica.ReasonWritesElsewhere)
	}
	for _, cmd := range [][]string{
		{"--tmpdir=/tmp"}, {"--tmpdir=/tmp/"}, {"--tmpdir=/var/lib/mysql"}, {"--tmpdir=/logs2"}, {"--tmpdir="}, {"--tmpdir"},
		{"--log-bin"}, {"--log-bin", "--log-error"}, {"--log-bin=mine"}, {"--log-bin=/var/lib/mysql/mine"}, {"--skip-log-bin", "--log-error=stderr"},
		{"--log-error=/dev/stderr"}, {"--slow-query-log=ON"},
		// Without these two mysqld goes on.
		{"--slow-query-log-file=/logs/slow.log"}, {"--general-log-file", "/logs/general.log"},
		{"--innodb-data-home-dir="}, {"--innodb-undo-directory=./"}, {"--innodb-directories="},
		{"--innodb-data-file-path=ibdata1:12M;/var/lib/mysql/ibdata2:12M:autoextend"}, {"--innodb-temp-data-file-path=/tmp/ibtmp1:12M:autoextend"},
		{"--sql-mode=ANSI", "--character-sets-dir=/logs"}, {"-uroot", "-T1"},
	} {
		sv.Command = append([]string{"mysqld"}, cmd...)
		if _, err := bothBodies(m, sv); err != nil {
			t.Errorf("%s: %v", strings.Join(cmd, " "), err)
		}
	}
}

// A link in a site or among the replicas would lead Docker anywhere on the
// host.
func TestAReplicaMountsNoLink(t *testing.T) {
	m := newReplicaManager(t)
	elsewhere := t.TempDir()
	conf := filepath.Join(m.cfg.DataDir, "sites", siteA, "files", "conf")
	data := filepath.Join(m.cfg.DataDir, filepath.FromSlash(dbreplica.DataPath(siteA, "mydata", replicaData)))
	for _, p := range []string{conf, data} {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(elsewhere, p); err != nil {
			t.Skip("no links here: ", err)
		}
		if _, err := bothBodies(m, replicaServiceOf(t, replicaProject)); err == nil {
			t.Errorf("%s is a link and was mounted", path.Base(filepath.ToSlash(p)))
		}
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := bothBodies(m, replicaServiceOf(t, replicaProject)); err == nil {
			t.Errorf("%s is a file and was mounted as a folder", path.Base(filepath.ToSlash(p)))
		}
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := bothBodies(m, replicaServiceOf(t, replicaProject)); err != nil {
		t.Errorf("with both folders back: %v", err)
	}
}

func TestABodyIsRefusedForWhatIsNoReplica(t *testing.T) {
	m := newReplicaManager(t)
	good := replicaServiceOf(t, replicaProject)
	try := func(what string, site string, sv Service, rec dbreplica.Record, lim ext.ContainerLimits) {
		t.Helper()
		if _, err := m.replicaBody(site, sv, rec, lim); err == nil {
			t.Errorf("a replica %s", what)
		}
	}
	named := func(name string) Service { sv := good; sv.Name = name; return sv }
	with := func(folder, data string) dbreplica.Record {
		r := replicaRecord()
		r.Folder, r.Data = folder, data
		return r
	}
	try("of no site", "../../etc", good, replicaRecord(), replicaLimits)
	try("of a service with a bad name", siteA, named("../db"), replicaRecord(), replicaLimits)
	try("of another folder than the service's", siteA, good, with("conf", replicaData), replicaLimits)
	try("without data", siteA, good, with("mydata", ""), replicaLimits)
	try("in a folder that is not there", siteA, good, with("mydata", "d-ffffffff"), replicaLimits)
	for _, data := range []string{"account", "..", ".", "d-0a1b2c3d/..", "kept-20261223-0a1b2c3d"} {
		try("in "+data, siteA, good, with("mydata", data), replicaLimits)
		if _, err := m.initBody(siteA, good, data, replicaLimits); err == nil {
			t.Errorf("%s would be initialized", data)
		}
	}
	// 0 is no limit to the Engine.
	try("without a memory limit", siteA, good, replicaRecord(), ext.ContainerLimits{CPUs: 0.5, Pids: 256})
	try("without a CPU limit", siteA, good, replicaRecord(), ext.ContainerLimits{MemoryMB: 512, Pids: 256})
	try("without a process limit", siteA, good, replicaRecord(), ext.ContainerLimits{MemoryMB: 512, CPUs: 0.5})

	pg := replicaServiceOf(t, "services:\n  db:\n    image: alpine-postgres-18\n    volumes:\n      - mydata:/var/lib/postgresql\n")
	_, err := bothBodies(m, pg)
	wantReason(t, "PostgreSQL", err, dbreplica.ReasonPostgres)

	m.secret = nil
	try("without an instance secret", siteA, good, replicaRecord(), replicaLimits)
}

func TestReplicaNameDiffersByNode(t *testing.T) {
	a, b := replicaName(siteA, "db", replicaNode), replicaName(siteA, "db", "nodezzcdefghijklmnopqrst23")
	if a != "sb-"+siteA+"-db_replica-nodeabcd" || a == b {
		t.Errorf("the names are %s and %s", a, b)
	}
	// A test's node, and any other with a short name.
	if got := replicaName(siteA, "db", "node-a"); got != "sb-"+siteA+"-db_replica-node-a" {
		t.Errorf("a short node id gives %s", got)
	}
	if got := replicaInitName(siteA, "db", replicaNode); got != a+"_init" {
		t.Errorf("the initializing container is %s", got)
	}
}

func TestTheConfigLabelFollowsLimitsAndCommand(t *testing.T) {
	m := newReplicaManager(t)
	label := func(sv Service, rec dbreplica.Record, lim ext.ContainerLimits) string {
		t.Helper()
		b, err := m.replicaBody(siteA, sv, rec, lim)
		if err != nil {
			t.Fatal(err)
		}
		return b.Labels[labelReplicaConfig]
	}
	sv := replicaServiceOf(t, replicaProject)
	first := label(sv, replicaRecord(), replicaLimits)
	// What the manager learns about a replica while it runs changes nothing.
	rec := replicaRecord()
	rec.State, rec.MarkNo, rec.Source = dbreplica.Waiting, 7, "3e11fa47-71ca-11e1-9e33-c80aa9429562"
	if again := label(sv, rec, replicaLimits); again != first {
		t.Errorf("the same container has the labels %s and %s", first, again)
	}
	seen := map[string]string{first: "as it was"}
	for name, change := range map[string]func(*Service, *dbreplica.Record, *ext.ContainerLimits){
		"memory":  func(_ *Service, _ *dbreplica.Record, l *ext.ContainerLimits) { l.MemoryMB = 1024 },
		"CPUs":    func(_ *Service, _ *dbreplica.Record, l *ext.ContainerLimits) { l.CPUs = 1 },
		"command": func(s *Service, _ *dbreplica.Record, _ *ext.ContainerLimits) { s.Command = []string{"--port=3307"} },
		"image":   func(s *Service, _ *dbreplica.Record, _ *ext.ContainerLimits) { s.Image.Digest = "sha256:00" },
		"name":    func(s *Service, _ *dbreplica.Record, _ *ext.ContainerLimits) { s.Name = "db2" },
		"config": func(s *Service, _ *dbreplica.Record, _ *ext.ContainerLimits) {
			s.Volumes = []Volume{s.Volumes[0], {Folder: "conf", Target: "/certs"}}
		},
	} {
		s, r, l := sv, replicaRecord(), replicaLimits
		change(&s, &r, &l)
		got := label(s, r, l)
		if was, dup := seen[got]; dup {
			t.Errorf("another %s has the label of %q", name, was)
		}
		seen[got] = name
	}
}

// The account's file has the password, so nobody but the server reads it.
func TestAReplicasAccountFile(t *testing.T) {
	m := newReplicaManager(t)
	sv := replicaServiceOf(t, replicaProject)
	file := filepath.Join(m.cfg.DataDir, "cluster", "node", "replicas", siteA, "mydata", "account", path.Base(dbreplica.InitFile))
	want := dbreplica.AccountSQL(dbreplica.Password(m.secret, siteA, "mydata"))
	check := func(when string) {
		t.Helper()
		if _, err := bothBodies(m, sv); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(file)
		if err != nil || string(b) != want {
			t.Errorf("%s the file is not the account's (%v)", when, err)
		}
		if runtime.GOOS == "windows" {
			return
		}
		for p, mode := range map[string]os.FileMode{file: 0o400, filepath.Dir(file): 0o700} {
			if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != mode {
				t.Errorf("%s %s has %v, %v", when, filepath.Base(p), fi.Mode(), err)
			}
		}
	}
	check("at first")
	before, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	check("a second time")
	if after, err := os.Stat(file); err != nil || !os.SameFile(before, after) {
		t.Errorf("a file that was right is written again: %v", err)
	}
	// Cut by a crash, or from a secret that changed.
	if err := os.Chmod(file, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(want[:40]), 0o600); err != nil {
		t.Fatal(err)
	}
	check("after a crash")

	// A folder that has left its cluster gets no node's files again.
	if err := os.RemoveAll(filepath.Join(m.cfg.DataDir, "cluster")); err != nil {
		t.Fatal(err)
	}
	if err := m.writeAccount(siteA, "mydata"); err == nil {
		t.Error("an account for no node")
	}
	if _, err := os.Lstat(filepath.Join(m.cfg.DataDir, "cluster")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the cluster's folder was made: %v", err)
	}
}

// What holds a project's container holds its replica too: they run the same
// customer's settings.
func TestAReplicaIsHeldLikeItsPrimary(t *testing.T) {
	m := newReplicaManager(t)
	m.cfg.Runtime = "runsc"
	sv := replicaServiceOf(t, replicaProject)
	primary, err := (&Manager{cfg: m.cfg.Config, sites: newFakeSites(), uid: m.uid, gid: m.gid}).createBody(t.Context(), siteA, sv, m.mount, replicaLimits, "none")
	if err != nil {
		t.Fatal(err)
	}
	bodies, err := bothBodies(m, sv)
	if err != nil {
		t.Fatal(err)
	}
	for name, b := range bodies {
		got, want := b.HostConfig, primary.HostConfig
		got.Mounts, got.RestartPolicy, got.NetworkMode = want.Mounts, want.RestartPolicy, want.NetworkMode
		if !reflect.DeepEqual(got, want) || b.User != primary.User || b.Image != primary.Image || b.WorkingDir != primary.WorkingDir {
			t.Errorf("%s container is held by\n%+v, the primary by\n%+v", name, got, want)
		}
	}
}
