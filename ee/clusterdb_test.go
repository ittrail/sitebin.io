//go:build ee

package ee

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster"
	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/cluster/pki"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/ee/containers"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

const (
	dbCompose = "services:\n  db:\n    image: mysql-8.4\n    environment:\n      MYSQL_ROOT_PASSWORD: x\n    volumes: ['db:/var/lib/mysql']\n"
	dbData    = "d-0a1b2c3d"
)

// emptyHost is a cluster's host with no sites, over dir.
func emptyHost(dir string) *clusterHost {
	return &clusterHost{fakeHost: &fakeHost{dir: dir, sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}}
}

// databaseSite makes a container site with a MySQL in its folder db.
func databaseSite(t *testing.T, st *store.Store) *store.Site {
	t.Helper()
	s, _, err := st.Create()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Update(s, func(m *store.Meta) error {
		m.Mode, m.Container = store.ModeContainer, &store.ContainerMeta{Enabled: true}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, s.FilesDir(), map[string]string{store.ComposeFile: dbCompose, "db/ibdata1": "the database", "db/mysql.ibd": "its tables"})
	return s
}

// runningSite is such a site as a store lists it while its project runs, with
// this checkpoint.
func runningSite(id, checkpoint string) ext.ContainerSite {
	return ext.ContainerSite{ViewID: id, Container: true, Enabled: true, Compose: []byte(dbCompose), Observed: ext.ContainerState{
		Status: store.ContainerRunning, AppliedAt: time.Now(),
		Services: []ext.ContainerService{{Name: "db", Image: "mysql-8.4", Volumes: []string{"./db:/var/lib/mysql"}, Checkpoint: checkpoint}},
	}}
}

// writeFiles writes files below dir, by their slash paths.
func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, text := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// saveRecord writes a node's record of the site's database in db, and the
// replica's data when the record names one.
func saveRecord(t *testing.T, dir, site string, r dbreplica.Record) {
	t.Helper()
	r.Folder, r.Service = "db", "db"
	if r.State == "" {
		r.State = dbreplica.None
	}
	if r.Data != "" {
		writeFiles(t, filepath.Join(dir, filepath.FromSlash(dbreplica.DataPath(site, "db", r.Data))), map[string]string{"ibdata1": "the replica"})
	}
	if _, err := dbreplica.Save(dir, site, r); err != nil {
		t.Fatal(err)
	}
}

// unset names the fields of a struct, and of the structs in it, that are zero.
func unset(v any, but ...string) (names []string) {
	var walk func(prefix string, v reflect.Value)
	walk = func(prefix string, v reflect.Value) {
		for i := range v.NumField() {
			name, f := prefix+v.Type().Field(i).Name, v.Field(i)
			switch {
			case f.Kind() == reflect.Struct:
				walk(name+".", f)
			case f.IsZero():
				names = append(names, name)
			}
		}
	}
	walk("", reflect.ValueOf(v))
	out := names[:0]
	for _, n := range names {
		keep := true
		for _, b := range but {
			keep = keep && n != b
		}
		if keep {
			out = append(out, n)
		}
	}
	return out
}

// A cluster's writer hands its runtime everything the projects' databases need:
// a function that is missing there would not say so by itself. With replicas
// turned off only that they are is another, the secret stays: a database is taken
// over from its replica with it.
func TestTheRuntimeOfAWriterIsWiredForDatabases(t *testing.T) {
	for _, off := range []bool{false, true} {
		t.Run(map[bool]string{false: "on", true: "off"}[off], func(t *testing.T) {
			d := newFakeDocker(t)
			withContainersEnv(t, d, "selfcontainer")
			if off {
				t.Setenv("SITEBIN_CLUSTER_DATABASE_REPLICAS", "off")
			}
			dir := writerFolder(t)
			p := bootProvider(t, dir)
			host := emptyHost(dir)
			if err := initT(t, p, host); err != nil {
				t.Fatalf("Init: %v", err)
			}
			stopRuntimeAtEnd(t, p)
			cfg := p.containerConfig()
			but := []string{"DataMount", "Runtime", "Quotas", "KeepQuotas"} // the operator's, and not set here
			if off {
				but = append(but, "Databases.On")
			}
			if names := unset(cfg, but...); len(names) != 0 {
				t.Errorf("the runtime of a writer lacks %v", names)
			}
			if cfg.Databases.On == off || !bytes.Equal(cfg.Databases.Secret, host.Secret()) {
				t.Errorf("replicas on: %v, with the secret: %v", cfg.Databases.On, len(cfg.Databases.Secret) > 0)
			}
			if epoch, kind := cfg.Epoch(); epoch != 1 || kind != cluster.KindInit {
				t.Errorf("the epoch is %d (%q), want the first one", epoch, kind)
			}
			if err := cfg.Known(strings.Repeat("a", 26)); err != nil {
				t.Errorf("a site this node knows everything of: %v", err)
			}
			if m, err := cfg.SetAside(); err != nil || len(m) != 0 {
				t.Errorf("set aside: %v, %v", m, err)
			}
		})
	}
}

// startedServer is what the runtime says of a database, start after start.
type startedServer struct {
	addr   string
	starts []containers.DatabaseSource
	asked  int
	why    dbreplica.Reason
	err    error
}

func (s *startedServer) ready(context.Context, string, string) (containers.DatabaseSource, dbreplica.Reason, error) {
	src := s.starts[min(s.asked, len(s.starts)-1)]
	s.asked++
	src.Addr = s.addr
	return src, s.why, s.err
}

// A follower is told the name of the server its stream leads to. One that started
// again between the question for the name and the connection is another server,
// so there is no stream then, and the connection does not stay.
func TestAStreamOfAServerThatHasJustRestarted(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ended := make(chan struct{}, 8)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				c.Read(make([]byte, 1)) // until the other side ends
				c.Close()
				ended <- struct{}{}
			}()
		}
	}()
	at := time.Now()
	first := containers.DatabaseSource{Server: "3e11fa47-71ca-11e1-9e33-c80aa9429562", Started: at}
	again := containers.DatabaseSource{Server: "4b1f0c52-71ca-11e1-9e33-c80aa9429562", Started: at.Add(time.Second)}
	restarted := first
	restarted.Started = again.Started // its data folder came back with its name

	for name, starts := range map[string][]containers.DatabaseSource{
		"another server": {first, again}, "the same name": {first, restarted},
	} {
		s := &startedServer{addr: ln.Addr().String(), starts: starts}
		c, _, err := databaseSource(s.ready)(t.Context(), "site", "db")
		var ue *cluster.UnavailableError
		if c != nil || !errors.As(err, &ue) || ue.Reason != dbreplica.ReasonNoConnection {
			t.Errorf("%s: %v, %v, want no connection for now", name, c, err)
		}
		select {
		case <-ended:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: the connection stays", name)
		}
		c, server, err := databaseSource(s.ready)(t.Context(), "site", "db")
		if err != nil || server != starts[1].Server {
			t.Fatalf("%s, once it runs: %q, %v, want %q", name, server, err, starts[1].Server)
		}
		c.Close()
		<-ended
	}

	// What the runtime says against it goes to the follower as a reason, and
	// nothing is dialled.
	for _, s := range []*startedServer{
		{addr: "192.0.2.1:1", starts: []containers.DatabaseSource{first}, why: dbreplica.ReasonTLSOff},
		{addr: "192.0.2.1:1", starts: []containers.DatabaseSource{first}, err: ext.ErrSiteGone},
	} {
		c, _, err := databaseSource(s.ready)(t.Context(), "site", "db")
		var ue *cluster.UnavailableError
		if c != nil || s.why != "" && (!errors.As(err, &ue) || ue.Reason != s.why) || s.err != nil && !errors.Is(err, s.err) {
			t.Errorf("%q, %v: %v, %v", s.why, s.err, c, err)
		}
	}
}

// A writer's databases can be reached from its Init on, also with containers off:
// a follower is told then that they do not run, not to try again.
func TestAWriterAnswersForItsDatabases(t *testing.T) {
	for _, on := range []bool{true, false} {
		t.Run(map[bool]string{true: "containers on", false: "containers off"}[on], func(t *testing.T) {
			t.Setenv("SITEBIN_ACCOUNT_MODE", "accounts")
			if on {
				withContainersEnv(t, newFakeDocker(t), "selfcontainer")
			}
			dir := writerFolder(t)
			waddr := os.Getenv("SITEBIN_CLUSTER_LISTEN")
			p := bootProvider(t, dir)
			waitListening(t, waddr)
			f := bootFollowerOf(t, dir, waddr)
			site := strings.Repeat("a", 26)
			host := emptyHost(dir)
			host.sites.containers = []ext.ContainerSite{{ViewID: site, Container: true, Enabled: false, Compose: []byte(dbCompose)}}
			reason := func() dbreplica.Reason {
				c, _, err := f.DialDatabase(t.Context(), site, "db", cluster.StreamReplication)
				var ue *cluster.UnavailableError
				if c != nil || !errors.As(err, &ue) {
					t.Fatalf("a stream: %v, %v", c, err)
				}
				return ue.Reason
			}
			if why := reason(); why != dbreplica.ReasonNoConnection {
				t.Errorf("before the start is over: %q, want to be asked again", why)
			}
			if err := initT(t, p, host); err != nil {
				t.Fatalf("Init: %v", err)
			}
			stopRuntimeAtEnd(t, p)
			if why := reason(); why != dbreplica.ReasonStopped {
				t.Errorf("after it: %q, want %q", why, dbreplica.ReasonStopped)
			}
		})
	}
}

// A new writer whose site has its database in a replica still, or not at all,
// hands the site to nobody: not before its stores are attached, and not in the
// moment they are.
func TestAWriterHoldsFromItsFirstAnswer(t *testing.T) {
	withContainersEnv(t, newFakeDocker(t), "selfcontainer")
	dir := writerFolder(t)
	waddr := os.Getenv("SITEBIN_CLUSTER_LISTEN")
	st, err := store.New(dir, "sitebin.example", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	held, whole := databaseSite(t, st), databaseSite(t, st)
	saveRecord(t, dir, held.ViewID, dbreplica.Record{Use: dbreplica.UseReplica, Data: dbData, Exclude: true, State: dbreplica.Waiting})
	p := bootProvider(t, dir)
	waitListening(t, waddr)
	f := bootFollowerOf(t, dir, waddr)

	// A follower asks all the time, from before the stores are there.
	asked, stop := make(chan struct{}), make(chan struct{})
	end := sync.OnceFunc(func() { close(stop); <-asked })
	defer end()
	ask := func() error {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		return f.Replica().SyncUnits(ctx, store.SiteUnit(held.ViewID))
	}
	if err := ask(); err == nil {
		t.Error("the site was handed out before the stores were there")
	}
	go func() {
		defer close(asked)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if err := ask(); err == nil {
				t.Error("the site that is held back was copied")
				return
			}
		}
	}()
	host := &coreStoreHost{clusterHost: emptyHost(dir), st: st}
	if err := initT(t, p, host); err != nil {
		t.Fatalf("Init: %v", err)
	}
	stopRuntimeAtEnd(t, p)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := f.Replica().SyncUnits(ctx, store.SiteUnit(whole.ViewID)); err != nil {
		t.Fatalf("the other site: %v", err)
	}
	end()
	if err := ask(); err == nil {
		t.Error("the site that is held back was copied in the end")
	}
	if !p.cluster.SiteHeld(held.ViewID) || p.cluster.SiteHeld(whole.ViewID) {
		t.Errorf("held back: %v, and the other one: %v", p.cluster.SiteHeld(held.ViewID), p.cluster.SiteHeld(whole.ViewID))
	}
}

// attachStores lets a bare writer hand out the units of its stores.
func (w bareWriter) attachStores() {
	w.AttachLocks(repl.NewLocks(func(_ string, fn func() error) (bool, error) { return true, fn() }, nil, nil))
}

// askHandover asks the follower for a handover, as the writer does once its
// projects are stopped, and returns the answer's status, code and message.
func (w bareWriter) askHandover(t *testing.T, p *provider) (int, string, string) {
	t.Helper()
	st, err := w.State()
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Journal().Flush(); err != nil {
		t.Fatal(err)
	}
	head, err := w.Journal().Head()
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(cluster.HandoverRequest{Epoch: st.Epoch, Boot: w.Journal().Boot(), Seq: head.Seq, Version: Version,
		Fingerprint: p.cluster.Fingerprint(), State: st})
	if err != nil {
		t.Fatal(err)
	}
	ca, err := cluster.LoadCA(w.dir)
	if err != nil {
		t.Fatal(err)
	}
	// Not by the writer's own client: the state names no address of the follower.
	tr := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: ca.Pool(),
		ServerName: pki.ServerName(p.cluster.Self().NodeID), Certificates: []tls.Certificate{w.Self().TLSCertificate(ca.Cert)}}}
	defer tr.CloseIdleConnections()
	resp, err := (&http.Client{Transport: tr}).Post("https://"+os.Getenv("SITEBIN_CLUSTER_LISTEN")+cluster.HandoverPath, "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var e struct{ Error, Message string }
	json.Unmarshal(body, &e)
	return resp.StatusCode, e.Error, e.Message
}

// A cluster's follower looks after replicas of the writer's databases from its
// Init on: it reports every database, and a handover to it is answered by them.
// One that comes before that is told that the node is not ready, never that all
// databases are.
func TestAFollowerStartsReplicas(t *testing.T) {
	withContainersEnv(t, newFakeDocker(t), "selfcontainer")
	was := Version
	t.Cleanup(func() { Version = was })
	Version = "1.4.0" // a handover compares them
	dir, w := followerOfNode(t)
	w.attachStores()
	st, err := store.New(w.dir, "sitebin.example", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	site := databaseSite(t, st).ViewID
	w.Journal().Mark(store.SiteUnit(site), true)
	p := bootProvider(t, dir)
	// A handover catches up before it asks the databases, and a node whose first
	// copy is not in yet refuses for that.
	within30s(t, "the first copy to be in", func() bool {
		at := p.cluster.Replica().Progress()
		_, err := os.Stat(filepath.Join(dir, "sites", site, "meta.json"))
		return err == nil && at.Reconciled && at.ReconcileClean && len(at.Pending) == 0
	})
	if status, code, msg := w.askHandover(t, p); status != http.StatusServiceUnavailable || code != "NOT_READY" {
		t.Errorf("a handover that comes too early: %d %s (%s), want 503 NOT_READY", status, code, msg)
	}

	host := emptyHost(dir)
	host.sites.containers = []ext.ContainerSite{runningSite(site, "")}
	logs := errorLines(t)
	if err := initT(t, p, host); err != nil {
		t.Fatalf("Init: %v", err)
	}
	within30s(t, "the report of the databases", func() bool { return len(p.cluster.Currency().Databases) > 0 })
	if s := p.cluster.Currency().Databases[0]; s.Site != site || s.Service != "db" {
		t.Errorf("reported: %+v", s)
	}
	if status, code, msg := w.askHandover(t, p); status != http.StatusOK {
		t.Errorf("a handover after that: %d %s (%s)", status, code, msg)
	}
	if s := logs.String(); s != "" {
		t.Errorf("the log has\n%s", s)
	}
	if names := unset(p.replicaConfig(), "Off", "Config.DataMount", "Config.Runtime", "Config.Quotas", "Config.KeepQuotas"); len(names) != 0 {
		t.Errorf("the replica manager of a follower lacks %v", names)
	}
}

// replicaEnv is how a follower comes to have replicas, or none.
type replicaEnv struct {
	name   string
	env    func(t *testing.T)
	logged string // at ERROR
}

// withoutReplicas are the ways in which a follower is to have none.
var withoutReplicas = []replicaEnv{
	{"the setting off", func(t *testing.T) {
		withContainersEnv(t, newFakeDocker(t), "selfcontainer")
		t.Setenv("SITEBIN_CLUSTER_DATABASE_REPLICAS", "off")
	}, ""},
	{"containers off", func(t *testing.T) { t.Setenv("SITEBIN_ACCOUNT_MODE", "accounts") }, ""},
}

// noManager is a follower that is to have replicas, and nobody can look after them.
var noManager = replicaEnv{"no manager", func(t *testing.T) {
	withContainersEnv(t, newFakeDocker(t), "selfcontainer")
	t.Setenv("SITEBIN_CONTAINERS_DOCKER_HOST", "tcp://%zz")
}, "nobody looks after the database replicas"}

// A take-over says after a planned switch that nothing is missing, because the
// node was asked. So whatever is off or fails here, a switch to a node with a
// replica that may lack something is refused, or the replica is given up for the
// site's files.
func TestNoTakeOverWithoutTheCheck(t *testing.T) {
	on := replicaEnv{"replicas on", func(t *testing.T) { withContainersEnv(t, newFakeDocker(t), "selfcontainer") }, ""}
	for _, tc := range append([]replicaEnv{on, noManager}, withoutReplicas...) {
		t.Run(tc.name, func(t *testing.T) {
			tc.env(t)
			was := Version
			t.Cleanup(func() { Version = was })
			Version = "1.4.0"
			dir, w := followerOfNode(t)
			w.attachStores()
			_, end := bootStoppable(t, dir)
			end()
			st, err := store.New(w.dir, "sitebin.example", 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			site := databaseSite(t, st).ViewID
			w.Journal().Mark(store.SiteUnit(site), true)
			saveRecord(t, dir, site, dbreplica.Record{Use: dbreplica.UseReplica, Data: dbData, Exclude: true, State: dbreplica.Broken, Reason: dbreplica.ReasonDiverged})
			p := bootProvider(t, dir)
			host := emptyHost(dir)
			host.sites.containers = []ext.ContainerSite{runningSite(site, containers.Unproven)}
			if err := initT(t, p, host); err != nil {
				t.Fatalf("Init: %v", err)
			}
			within30s(t, "the follower to follow", func() bool { return p.cluster.Replica().Progress().WriterBoot != "" })
			// The edit index may come first, and until the site is here too, its
			// absence is the reason that the handover gives.
			within30s(t, "the site to arrive", func() bool {
				_, err := os.Stat(filepath.Join(dir, "sites", site, "meta.json"))
				return err == nil
			})
			status, code, msg := w.askHandover(t, p)
			r, _, err := dbreplica.Load(dir, site, "db")
			if err != nil {
				t.Fatal(err)
			}
			switch {
			case status == http.StatusConflict && code == "NOT_PROMOTABLE" && strings.Contains(msg, "database"):
			case status == http.StatusOK && r.Use == dbreplica.UseFiles && r.Files:
			default:
				t.Errorf("the handover: %d %s (%s); the record is %+v", status, code, msg, r)
			}
		})
	}
}

// Whatever keeps a follower from having replicas, it copies every site, also the
// database that it had a replica for: that one goes out of use once the files are
// here, and is kept beside the record. A file that grows all the time, as a busy
// database's do, does not keep a site's copy from being complete, and that it is
// goes into the record.
func TestAFollowerWithoutReplicasStillCopiesEverySite(t *testing.T) {
	followsWithout(t, withoutReplicas, true)
}

// An error ends no replica: the next start may find it running. The site is copied
// all the same, without the folder that the replica stands for.
func TestAFollowerThatCannotLookAfterItsReplicasKeepsThem(t *testing.T) {
	followsWithout(t, []replicaEnv{noManager}, false)
}

func followsWithout(t *testing.T, envs []replicaEnv, ends bool) {
	for _, tc := range envs {
		t.Run(tc.name, func(t *testing.T) {
			tc.env(t)
			dir, w := followerOfNode(t)
			st, err := store.New(w.dir, "sitebin.example", 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			plain, replica := databaseSite(t, st), databaseSite(t, st)
			for _, s := range []*store.Site{plain, replica} {
				w.Journal().Mark(store.SiteUnit(s.ViewID), true)
			}
			_, end := bootStoppable(t, dir) // a node that never ran takes a record for an older version's
			end()
			saveRecord(t, dir, plain.ViewID, dbreplica.Record{})
			saveRecord(t, dir, replica.ViewID, dbreplica.Record{Use: dbreplica.UseReplica, Data: dbData, Exclude: true, State: dbreplica.Waiting})

			// The writer's database never rests.
			stop, stopped := make(chan struct{}), make(chan struct{})
			f, err := os.OpenFile(filepath.Join(plain.FilesDir(), "db", "ibdata1"), os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			go func() {
				defer close(stopped)
				defer f.Close()
				for {
					select {
					case <-stop:
						return
					case <-time.After(200 * time.Microsecond):
						f.WriteString("more")
					}
				}
			}()
			defer func() { close(stop); <-stopped }()

			w.attachStores()
			p := bootProvider(t, dir)
			host := emptyHost(dir)
			for _, s := range []*store.Site{plain, replica} {
				host.sites.containers = append(host.sites.containers, runningSite(s.ViewID, ""))
			}
			logs := errorLines(t)
			if err := initT(t, p, host); err != nil {
				t.Fatalf("Init: %v", err)
			}
			has := func(s *store.Site, rel string) bool {
				_, err := os.Lstat(filepath.Join(dir, "sites", s.ViewID, "files", filepath.FromSlash(rel)))
				return err == nil
			}
			record := func(s *store.Site) dbreplica.Record {
				r, ok, err := dbreplica.Load(dir, s.ViewID, "db")
				if err != nil || !ok {
					t.Fatalf("the record: %v, %v", ok, err)
				}
				return r
			}
			within30s(t, "the site with a busy database, and that it is complete", func() bool {
				return has(plain, "db/ibdata1") && record(plain).Files
			})
			within30s(t, "the site that has a replica", func() bool { return has(replica, store.ComposeFile) })
			if ends {
				within30s(t, "the replica to be given up", func() bool {
					r := record(replica)
					return has(replica, "db/ibdata1") && r.Files && r.Use == dbreplica.UseFiles && !r.Exclude
				})
				if held, err := dbreplica.Held(dir, replica.ViewID); err != nil || len(held) != 0 {
					t.Errorf("held back once this node is the writer: %+v, %v", held, err)
				}
			} else if r := record(replica); has(replica, "db") || !r.Exclude || r.Use != dbreplica.UseReplica {
				t.Errorf("the folder that a replica stands for is here: %v; the record is %+v", has(replica, "db"), r)
			}
			if tc.logged == "" && strings.Contains(logs.String(), "replica") || !strings.Contains(logs.String(), tc.logged) {
				t.Errorf("the log has\n%s\nwant %q", logs, tc.logged)
			}
		})
	}
}

// Nothing of a cluster's databases comes up on a single instance, with whatever
// value of the setting: no folder, no question, no word.
func TestASingleInstanceWiresNothing(t *testing.T) {
	for _, containersOn := range []bool{true, false} {
		d := newFakeDocker(t)
		if withContainersEnv(t, d, "selfcontainer"); !containersOn {
			t.Setenv("SITEBIN_CONTAINERS", "off")
		}
		t.Setenv("SITEBIN_CLUSTER_DATABASE_REPLICAS", "neither") // read by a node of a cluster only
		logs := linesAt(t, -4)
		dir := t.TempDir()
		p := newProvider()
		if err := p.Boot(t.Context(), dir); err != nil || p.cluster != nil {
			t.Fatalf("Boot = %v, node %v", err, p.cluster)
		}
		host := &fakeHost{dir: dir, sites: &fakeSites{infos: map[string]ext.SiteInfo{}, containers: []ext.ContainerSite{
			runningSite(strings.Repeat("a", 26), ""),
		}}}
		if err := initT(t, p, host); err != nil {
			t.Fatalf("Init: %v", err)
		}
		stopRuntimeAtEnd(t, p)
		if containersOn {
			cfg := p.containerConfig()
			if names := []any{cfg.Databases, cfg.Streams, cfg.Epoch, cfg.MarkReady, cfg.Known, cfg.SetAside}; !allZero(names) {
				t.Errorf("the runtime of a single instance has %+v", names)
			}
		}
		if p.replicasDone != nil {
			t.Error("a single instance runs a replica manager")
		}
		for _, sub := range []string{dbreplica.Dir, dbreplica.DatabasesDir, cluster.NodeDir} {
			if _, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(sub))); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s: %v", sub, err)
			}
		}
		if s := logs.String(); strings.Contains(s, "replica") || strings.Contains(s, "cluster:") {
			t.Errorf("a single instance logs\n%s", s)
		}
	}
}

func allZero(vs []any) bool {
	for _, v := range vs {
		if !reflect.ValueOf(v).IsZero() {
			return false
		}
	}
	return true
}

func TestAvailableMemory(t *testing.T) {
	const info = "MemTotal:       32779396 kB\nMemFree:          812340 kB\nMemAvailable:   20971520 kB\nBuffers:               0 kB\n"
	if got, err := memAvailable(info); err != nil || got != 20<<30 {
		t.Errorf("%d, %v, want 20 GB", got, err)
	}
	for _, s := range []string{"", "MemFree: 812340 kB\n", "MemAvailable: 1\n", "MemAvailable: -1 kB\n", "MemAvailable: 99999999999999999 kB\n"} {
		if got, err := memAvailable(s); err == nil {
			t.Errorf("%q: %d", s, got)
		}
	}
}

// A node that handed the writer over goes on with its databases as replicas: Boot
// has them moved out of the sites' files before it copies anything, unless the
// node keeps none. What was not written down as whole is left to be copied.
func TestAWriterThatHandedOverKeepsItsDatabases(t *testing.T) {
	d := newFakeDocker(t)
	d.answers()
	withContainersEnv(t, d, "selfcontainer")
	dir := writerFolder(t)
	st, err := store.New(dir, "sitebin.example", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	id, err := cluster.LoadIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	stopped := func(checkpoint string) *store.Site {
		s := databaseSite(t, st)
		now := time.Now()
		if err := st.Update(s, func(m *store.Meta) error {
			m.Container.Status, m.Container.AppliedAt = store.ContainerStopped, &now
			m.Container.Services = []store.ContainerService{{Name: "db", Image: "mysql-8.4", Volumes: []string{"./db:/var/lib/mysql"}, Checkpoint: checkpoint}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return s
	}
	whole, unproven, unknown := stopped(strings.Repeat("a", 64)), stopped(containers.Unproven), stopped(strings.Repeat("b", 64))
	d.container("own1", id.NodeID)
	known := func(site string) error {
		if site == unknown.ViewID {
			return errors.New("not known")
		}
		return nil
	}

	o := newProvider().bootOptions(dir)
	if o.AfterHandover == nil {
		t.Fatal("Boot is not told what to do with the databases")
	}
	if err := o.AfterHandover(t.Context(), known); err != nil {
		t.Fatal(err)
	}
	if s := d.seen(); !reflect.DeepEqual(s.removed, []string{"own1"}) {
		t.Errorf("removed %v, want the project's container", s.removed)
	}
	r, ok, err := dbreplica.Load(dir, whole.ViewID, "db")
	if err != nil || !ok || r.Use != dbreplica.UseReplica || !r.Exclude || r.Service != "db" {
		t.Fatalf("the record: %+v, %v, %v", r, ok, err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(dbreplica.DataPath(whole.ViewID, "db", r.Data)), "ibdata1")); err != nil || string(b) != "the database" {
		t.Errorf("the replica's folder: %q, %v", b, err)
	}
	for name, s := range map[string]*store.Site{"no proof": unproven, "not known": unknown} {
		if _, ok, err := dbreplica.Load(dir, s.ViewID, "db"); ok || err != nil {
			t.Errorf("%s: a record, %v", name, err)
		}
		if _, err := os.Stat(filepath.Join(s.FilesDir(), "db", "ibdata1")); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	given := newProvider()
	given.clusterOptions.AfterHandover = func(context.Context, func(string) error) error { return errors.New("the test's") }
	if err := given.bootOptions(dir).AfterHandover(t.Context(), known); err == nil || err.Error() != "the test's" {
		t.Errorf("a step the provider was given: %v", err)
	}
	t.Setenv("SITEBIN_CLUSTER_DATABASE_REPLICAS", "off")
	if newProvider().bootOptions(dir).AfterHandover != nil {
		t.Error("a node without replicas makes some at its start")
	}
	t.Setenv("SITEBIN_CLUSTER_DATABASE_REPLICAS", "on")
	t.Setenv("SITEBIN_CONTAINERS", "off")
	if newProvider().bootOptions(dir).AfterHandover != nil {
		t.Error("a node with containers off makes replicas at its start")
	}
}

// What takes a node's projects off its Engine leaves its replicas there: the start
// as a follower, the end of being the writer, and the wait before a start as one.
func TestAFollowerStartKeepsReplicaContainers(t *testing.T) {
	d := newFakeDocker(t)
	p, host, dir := followerWithDocker(t, d)
	node, site := p.cluster.Self().NodeID, strings.Repeat("a", 26)
	saveRecord(t, dir, site, dbreplica.Record{Use: dbreplica.UseReplica, Data: dbData, Exclude: true, State: dbreplica.Replicating})
	d.replica("replica1", node, site)
	p.formerWriter = func() bool { return true }
	if err := initT(t, p, host); err != nil {
		t.Fatalf("Init: %v", err)
	}
	within30s(t, "the projects' containers to go", func() bool { return len(d.seen().removed) > 0 && len(d.seen().netRemoved) > 0 })
	within30s(t, "the node to have looked at its replicas", func() bool { return len(p.cluster.Currency().Databases) > 0 })
	keptReplica(t, d, dir, site)
}

func TestADemotionKeepsReplicaContainers(t *testing.T) {
	d := newFakeDocker(t)
	withContainersEnv(t, d, "selfcontainer")
	dir := writerFolder(t)
	p := bootProvider(t, dir)
	node, site := p.cluster.Self().NodeID, strings.Repeat("a", 26)
	host := emptyHost(dir)
	if err := initT(t, p, host); err != nil {
		t.Fatalf("Init: %v", err)
	}
	stopRuntimeAtEnd(t, p)
	saveRecord(t, dir, site, dbreplica.Record{Use: dbreplica.UseReplica, Data: dbData, Exclude: true, State: dbreplica.Replicating})
	d.container("own1", node)
	d.replica("replica1", node, site)
	p.demote(host)
	if s := d.seen(); !reflect.DeepEqual(s.removed, []string{"own1"}) {
		t.Errorf("removed %v, want the project's container", s.removed)
	}
	keptReplica(t, d, dir, site)
}

func TestAPendingNodeKeepsItsReplicas(t *testing.T) {
	d := newFakeDocker(t)
	withContainersEnv(t, d, "selfcontainer")
	dir := writerFolder(t)
	id, err := cluster.LoadIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	site := strings.Repeat("a", 26)
	saveRecord(t, dir, site, dbreplica.Record{Use: dbreplica.UseReplica, Data: dbData, Exclude: true, State: dbreplica.Replicating})
	d.container("own1", id.NodeID)
	d.replica("replica1", id.NodeID, site)
	if err := newProvider().bootOptions(dir).OnPending(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s := d.seen(); !reflect.DeepEqual(s.removed, []string{"own1"}) {
		t.Errorf("removed %v, want the project's container", s.removed)
	}
	keptReplica(t, d, dir, site)
}

// keptReplica checks that the container, the network, the record and the copy of
// the site's replica are there.
func keptReplica(t *testing.T, d *fakeDocker, dir, site string) {
	t.Helper()
	s := d.seen()
	if slices.Contains(s.removed, "replica1") || slices.Contains(s.netRemoved, "replica1") {
		t.Errorf("the replica's container or network was removed: %v, %v", s.removed, s.netRemoved)
	}
	if r, ok, err := dbreplica.Load(dir, site, "db"); err != nil || !ok || r.Use != dbreplica.UseReplica || r.Data != dbData {
		t.Errorf("its record: %+v, %v, %v", r, ok, err)
	}
	if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(dbreplica.DataPath(site, "db", dbData)))); err != nil {
		t.Errorf("its copy: %v", err)
	}
}

// `sitebin cluster leave` finds this node's replicas on the Engine by the server's
// own settings.
func TestLeavingTakesTheReplicasOffTheEngine(t *testing.T) {
	d := newFakeDocker(t)
	withContainersEnv(t, d, "selfcontainer")
	dir := writerFolder(t)
	id, err := cluster.LoadIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	d.container("own1", id.NodeID)
	d.replica("replica1", id.NodeID, strings.Repeat("a", 26))
	d.replica("replica2", "nodeother", strings.Repeat("a", 26))
	c, _ := newProvider().Command("cluster")
	var out strings.Builder
	if err := c.Run(t.Context(), ext.CommandEnv{DataDir: dir, Getenv: os.Getenv, Stdin: strings.NewReader(""), Stdout: &out, Stderr: io.Discard},
		[]string{"leave"}); err != nil {
		t.Fatal(err)
	}
	if s := d.seen(); !slices.Equal(s.removed, []string{"replica1"}) || !slices.Equal(s.netRemoved, []string{"replica1"}) ||
		!slices.Equal(s.detached, []string{"replica1 selfcontainer"}) {
		t.Errorf("removed %v and %v, detached %v; want this node's replica alone", s.removed, s.netRemoved, s.detached)
	}
	if strings.Contains(out.String(), "docker") {
		t.Errorf("it says\n%s", out.String())
	}
	t.Setenv("SITEBIN_CONTAINERS", "off")
	if err := removeReplicas(t.Context(), id.NodeID); !errors.Is(err, cluster.ErrContainersOff) {
		t.Errorf("with containers off: %v", err)
	}
}

// A backup of a cluster's node says which databases the node does not have in the
// sites' files, also with containers off.
func TestABackupNamesTheDatabasesThatAreNotInTheFiles(t *testing.T) {
	d := newFakeDocker(t)
	withContainersEnv(t, d, "selfcontainer")
	dir := writerFolder(t)
	st, err := store.New(dir, "sitebin.example", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	site := databaseSite(t, st).ViewID
	static, _, err := st.Create()
	if err != nil {
		t.Fatal(err)
	}
	gone := strings.Repeat("g", 26)
	for _, id := range []string{site, static.ViewID, gone} {
		saveRecord(t, dir, id, dbreplica.Record{Use: dbreplica.UseReplica, Data: dbData, Exclude: true, State: dbreplica.Waiting})
	}
	for _, containersOn := range []string{"docker", "off"} {
		t.Setenv("SITEBIN_CONTAINERS", containersOn)
		into := filepath.Join(t.TempDir(), "dumps")
		var log bytes.Buffer
		if err := newProvider().DumpDatabases(t.Context(), dir, into, false, &log); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{site, static.ViewID} {
			if _, err := os.Lstat(filepath.Join(into, id, "db.mysql.none-not-here")); err != nil || !strings.Contains(log.String(), id+"/db: not complete in this backup") {
				t.Errorf("containers %s: %v\n%s", containersOn, err, log.String())
			}
		}
		if strings.Contains(log.String(), gone) {
			t.Errorf("a site that is gone is in the backup:\n%s", log.String())
		}
	}
}

// A folder that left its cluster and became a new one of its own has only an
// empty file where a replica had the database. Its project does not start with a
// new one there; an empty file that an owner made is no such place.
func TestANewClusterDoesNotStartAProjectWithoutItsDatabase(t *testing.T) {
	d := newFakeDocker(t)
	withContainersEnv(t, d, "selfcontainer")
	dir, _ := followerOfNode(t)
	d.answers()
	d.mounted = dir // the projects are looked at
	st, err := store.New(dir, "sitebin.example", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	ran := func() *store.Site {
		s := databaseSite(t, st)
		if err := st.Update(s, func(m *store.Meta) error {
			at := time.Now().Add(-time.Hour).UTC()
			m.Container.AppliedAt = &at
			m.Container.Services = []store.ContainerService{{Name: "db", Image: "mysql-8.4", Volumes: []string{"db:/var/lib/mysql"}}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(filepath.Join(s.FilesDir(), "db")); err != nil {
			t.Fatal(err)
		}
		return s
	}
	left := ran()
	saveRecord(t, dir, left.ViewID, dbreplica.Record{Use: dbreplica.UseReplica, Data: dbData, Exclude: true, State: dbreplica.Waiting})
	owners := databaseSite(t, st)
	if err := os.RemoveAll(filepath.Join(owners.FilesDir(), "db")); err != nil {
		t.Fatal(err)
	}

	err = cluster.Command("test", cluster.CommandDeps{}).Run(t.Context(),
		ext.CommandEnv{DataDir: dir, Getenv: func(string) string { return "" }, Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard},
		[]string{"leave", "--force", "--delete-copies"})
	if err != nil {
		t.Fatal(err)
	}
	writeFiles(t, owners.FilesDir(), map[string]string{"db": ""})
	if err := os.Remove(filepath.Join(dir, filepath.FromSlash(cluster.LeftFile))); err != nil {
		t.Fatal(err)
	}
	addr := freeClusterAddr(t)
	if _, err := cluster.Init(dir, cluster.InitOptions{Name: "node-new", Address: addr, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	writeTestSecret(t, dir)
	t.Setenv("SITEBIN_CLUSTER_LISTEN", addr)
	p := bootProvider(t, dir)
	host := emptyHost(dir)
	listed := runningSite(left.ViewID, "")
	never := runningSite(owners.ViewID, "")
	never.Observed = ext.ContainerState{}
	host.sites.containers = []ext.ContainerSite{listed, never}
	if err := initT(t, p, &coreStoreHost{clusterHost: host, st: st}); err != nil {
		t.Fatalf("Init: %v", err)
	}
	stopRuntimeAtEnd(t, p)

	place := func(s *store.Site) (empty bool) {
		fi, err := os.Lstat(filepath.Join(s.FilesDir(), "db"))
		return err == nil && fi.Mode().IsRegular() && fi.Size() == 0
	}
	within30s(t, "the project to be held, and the owner's file to be released", func() bool {
		_, held, err := dbreplica.Load(dir, left.ViewID, "db")
		return err == nil && held && !place(owners)
	})
	r, _, err := dbreplica.Load(dir, left.ViewID, "db")
	if err != nil || r.Reason != dbreplica.ReasonNoCopy || !place(left) {
		t.Errorf("the record is %+v, %v; the place is kept: %v", r, err, place(left))
	}
	if started, err := dbreplica.Started(dir, left.ViewID, "db"); err != nil || started {
		t.Errorf("noted as started here: %v, %v", started, err)
	}
	if !p.cluster.SiteHeld(left.ViewID) {
		t.Error("the site is handed out")
	}
}
