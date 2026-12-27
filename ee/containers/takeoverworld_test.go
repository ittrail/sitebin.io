//go:build ee

package containers

import (
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

// The follower of replicaworld_test.go once it is the writer: the projects' own
// containers run on it, a manager of projects takes the replicas over, and the
// folders of the sites are moved by a real store. Which database a folder has is
// what its mysql.ibd says.

// projectHosts are the starts of the projects' containers.
type projectHosts struct {
	starts []projectStart
	news   int // databases that were made in an empty folder
	// events is how many statements for an event ran in init files.
	events int
	// channels: a replica may start as a project's database before it forgot its
	// primary.
	channels bool
	// mute: the servers answer nobody.
	mute bool
}

type projectStart struct {
	site, service string
	data          string // the name of the database, "" for a service without one
	set           gtidSet
	at            time.Time
	settings      bool
}

type writerSites struct {
	*restoringSites
	st *store.Store
	// replaceErr is an error of the next ReplaceVolume, before it did anything.
	replaceErr error
	// replaceFails is one of every ReplaceVolume.
	replaceFails error
	mu2          sync.Mutex
	keeps        []string // the names ReplaceVolume was given
	// loaded is called when a database that was made from a dump takes its place.
	loaded func(id string)
}

func (s *writerSites) SwapDatabaseFolder(id, service string, f ext.DatabaseFolder) error {
	err := s.restoringSites.SwapDatabaseFolder(id, service, f)
	if err == nil && s.loaded != nil {
		s.loaded(id)
	}
	return err
}

func (s *writerSites) on(id string, fn func(*store.Site) error) error {
	cs, err := s.ContainerSite(id)
	if err != nil {
		return err
	}
	if !cs.Container {
		return fmt.Errorf("%w: %s", ext.ErrNotContainerSite, id)
	}
	site, err := s.st.ByViewID(id)
	if err != nil {
		return err
	}
	return fn(site)
}

func (s *writerSites) ReplaceVolume(id, name, from, keep string) error {
	s.mu2.Lock()
	err := cmp.Or(s.replaceErr, s.replaceFails)
	s.replaceErr, s.keeps = nil, append(s.keeps, path.Base(keep))
	s.mu2.Unlock()
	if err != nil {
		return err
	}
	return s.on(id, func(site *store.Site) error { return s.st.ReplaceVolume(site, name, from, keep) })
}

func (s *writerSites) PrepareVolume(id, name string) (dir string, err error) {
	return dir, s.on(id, func(site *store.Site) error { dir, err = s.st.PrepareVolume(site, name); return err })
}

func (s *writerSites) CheckVolumeCopy(id, name, from string) error {
	return s.on(id, func(site *store.Site) error { return s.st.CheckVolumeCopy(site, name, from) })
}

func (s *writerSites) ReserveVolume(id, name string) error {
	return s.on(id, func(site *store.Site) error { return s.st.ReserveVolume(site, name) })
}

// writer is this node as the cluster's writer.
type writer struct {
	*world
	core *writerSites
	mgr  *Manager
	kind string
	end  func()
	ran  time.Time // when the manager began to run
	// blind: nobody told the manager the epoch. off: databases get no settings for a
	// replica.
	blind, off bool

	copies int
	wmu    sync.Mutex
	ready  []string // the sites that were marked as ready
	step   func(what string) error
	steps  []string
}

// becomes makes the node the writer, by an epoch of this kind. Its manager does
// not run yet.
func (w *world) becomes(kind string) *writer {
	w.t.Helper()
	if w.stop != nil {
		w.stop()
	}
	st, err := store.New(w.dir, "sitebin.example", 0, 0)
	if err != nil {
		w.t.Fatal(err)
	}
	w.set(func() { w.epoch++; w.projects = &projectHosts{} })
	n := &writer{world: w, kind: kind, core: &writerSites{st: st,
		restoringSites: &restoringSites{fakeSites: w.sites, pending: map[string][]ext.PendingDatabase{}}}}
	w.sites.mu.Lock()
	ids := slices.Sorted(maps.Keys(w.sites.sites))
	w.sites.mu.Unlock()
	for _, id := range ids {
		n.meta(id)
	}
	n.manager()
	return n
}

// writerOf is a writer with sites of its own that was never a follower.
func newWriter(t *testing.T, kind string) *writer {
	t.Helper()
	return newWorld(t).becomes(kind)
}

// meta writes the file of a site that the store reads.
func (n *writer) meta(id string) {
	n.t.Helper()
	b, err := json.Marshal(store.Meta{ID: id, EditID: strings.Repeat("e", 26), Mode: store.ModeContainer, Container: &store.ContainerMeta{}})
	if err != nil {
		n.t.Fatal(err)
	}
	mkdirs(n.t, n.dir, "sites/"+id+"/files")
	if err := os.WriteFile(filepath.Join(n.dir, "sites", id, "meta.json"), b, 0o600); err != nil {
		n.t.Fatal(err)
	}
}

// add is a site on the writer.
func (n *writer) add(id, compose string) {
	n.t.Helper()
	n.world.site(id, compose)
	n.meta(id)
}

// slowList is an Engine that takes a moment for a list, but for those of the
// instant its manager began to run in. Every minute the manager's scan falls on
// the same instant as a tick, whose look at a site is over by the time a real
// Engine has listed the containers. With none of that moment the scan can find
// the site busy every time, on a host with little to spare.
type slowList struct {
	*world
	n *writer
}

func (e slowList) ContainerList(ctx context.Context, labels ...string) ([]ContainerSummary, error) {
	if !e.n.ran.IsZero() && time.Since(e.n.ran) > 0 {
		time.Sleep(time.Millisecond)
	}
	return e.world.ContainerList(ctx, labels...)
}

// manager makes a new manager, as a restarted Sitebin does.
func (n *writer) manager() {
	cfg := Config{DataDir: n.dir, DataMount: "/srv/data", Self: "sitebin", Node: replicaNode, MemoryMB: 512, CPUs: 1, Pids: 256,
		Writer:    func() bool { return true },
		Databases: DatabaseConfig{On: !n.off, Secret: []byte(n.secret)},
		MarkReady: func(site string) {
			n.wmu.Lock()
			defer n.wmu.Unlock()
			if s := dbreplica.ListSite(n.dir, site); len(s.Records) > 0 {
				n.t.Errorf("%s is marked as ready with a record: %+v", site, s.Records)
			}
			n.ready = append(n.ready, site)
		},
		Known: func(site string) error { n.mu.Lock(); defer n.mu.Unlock(); return n.unknown[site] },
	}
	if !n.blind {
		cfg.Epoch = func() (uint64, string) { n.mu.Lock(); defer n.mu.Unlock(); return n.epoch, n.kind }
	}
	n.mgr = newManager(cfg, slowList{n.world, n}, n.core, func(string) (int, error) { return 100, nil })
	n.mgr.dataFree = func() (uint64, error) { return 1 << 40, nil }
	n.mgr.takes.step = func(what string) error {
		n.wmu.Lock()
		defer n.wmu.Unlock()
		n.steps = append(n.steps, what)
		if n.step != nil {
			return n.step(what)
		}
		return nil
	}
}

// run runs the manager until the test's end, or halt.
func (n *writer) run() {
	n.t.Helper()
	m := n.mgr
	n.ran = time.Now()
	ctx, cancel := context.WithCancel(n.t.Context())
	done := make(chan struct{})
	go func() { defer close(done); m.Run(ctx) }()
	n.end = sync.OnceFunc(func() {
		cancel()
		<-done
		time.Sleep(2 * time.Second) // a kick of a busy site waits for one
		synctest.Wait()
	})
	n.t.Cleanup(func() { n.end(); n.world.off() })
}

// restart is Sitebin ending and starting again. The containers go on.
func (n *writer) restart() {
	n.t.Helper()
	n.end()
	n.manager()
	n.run()
}

// waits lets d pass.
func (n *writer) waits(d time.Duration) {
	n.t.Helper()
	time.Sleep(d)
	synctest.Wait()
}

// untilIt waits for cond, a look a second.
func (n *writer) untilIt(what string, within time.Duration, cond func() bool) {
	n.t.Helper()
	for begin := time.Now(); ; time.Sleep(time.Second) {
		synctest.Wait()
		if cond() {
			return
		}
		if time.Since(begin) > within {
			recs := dbreplica.ListSite(n.dir, siteA)
			n.t.Fatalf("%s: not after %v; the records are %+v, %v, the state %+v, the steps %v",
				what, within, recs.Records, recs.Err, n.sites.get(siteA).Observed, n.stepsDone())
		}
	}
}

func (n *writer) stepsDone() []string {
	n.wmu.Lock()
	defer n.wmu.Unlock()
	return slices.Clone(n.steps)
}
func (n *writer) marked() []string { n.wmu.Lock(); defer n.wmu.Unlock(); return slices.Clone(n.ready) }

// startsOf are the starts of a site's service, "" for every one of the site.
func (n *writer) startsOf(id, service string) []projectStart {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(n.projects.starts), func(s projectStart) bool {
		return s.site != id || service != "" && s.service != service
	})
}

// noStarts requires that nothing of the site was started.
func (n *writer) noStarts(id, when string) {
	n.t.Helper()
	if s := n.startsOf(id, ""); len(s) > 0 {
		n.t.Fatalf("%s: %s was started: %+v", when, id, s)
	}
}

func (n *writer) runs(id string) bool {
	return n.sites.get(id).Observed.Status == store.ContainerRunning
}

// database is the name of the database in a site's folder, "" for none.
func (n *writer) databaseIn(id, folder string) string {
	b, err := os.ReadFile(filepath.Join(n.dir, "sites", id, "files", folder, "mysql.ibd"))
	if err != nil && !errors.Is(err, os.ErrNotExist) && !strings.Contains(err.Error(), "not a directory") {
		n.t.Error(err)
	}
	return string(b)
}

// holds puts a database of this name into a folder of the data directory.
func (n *writer) holds(rel, name string) {
	n.t.Helper()
	mkdirs(n.t, n.dir, rel)
	if err := os.WriteFile(filepath.Join(n.dir, filepath.FromSlash(rel), "mysql.ibd"), []byte(name), 0o600); err != nil {
		n.t.Fatal(err)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.disks[name] == nil {
		n.disks[name] = &fakeDisk{name: name, set: gtidSet{}}
	}
}

// restores puts a database of this name, with nothing of the one before it, into the
// site's folder, as a restore does.
func (n *writer) restores(id, name string) {
	n.t.Helper()
	if err := os.RemoveAll(filepath.Join(n.dir, "sites", id, "files", "db")); err != nil {
		n.t.Fatal(err)
	}
	n.holds("sites/"+id+"/files/db", name)
}

// save writes a record of the site.
func (n *writer) save(id string, r dbreplica.Record) {
	n.t.Helper()
	if r.State == "" {
		r.State = dbreplica.None
	}
	if _, err := dbreplica.Save(n.dir, id, r); err != nil {
		n.t.Fatal(err)
	}
}

// replica gives the site a replica as a follower leaves one: the record, the
// folder, and a container that runs and has received the transactions up to the
// number received, of which it has applied has.
func (n *writer) replica(id string, r dbreplica.Record, has, received uint64) string {
	n.t.Helper()
	n.mu.Lock()
	n.copies++
	name := fmt.Sprintf("d-%08x", 0xa0+n.copies)
	n.mu.Unlock()
	r.Folder, r.Service, r.Data, r.Use = "db", cmp.Or(r.Service, "db"), name, dbreplica.UseReplica
	if r.State == "" {
		r.State = dbreplica.Replicating
	}
	n.holds(dbreplica.DataPath(id, "db", name), name)
	n.save(id, r)
	n.set(func() {
		upTo := func(k uint64) gtidSet { return mustSet(n.t, fmt.Sprintf("%s:1-%d", uuidOne, k)) }
		p := n.primaries[id+"/db"]
		p.set = upTo(max(received, 20))
		*n.disks[name] = fakeDisk{name: name, set: upTo(has), channel: true, account: p.account, relay: upTo(received).without(upTo(has - 1)), events: asReplicated(p.events)}
	})
	t := &taking{m: n.mgr, r: n.mgr.replicaTools(), site: id, cs: n.sites.get(id)}
	t.r.mount = dataMount{kind: "bind", source: "/srv/data"}
	t.spec, _ = Parse(t.cs.Compose)
	host, _, body, err := t.body(r)
	if err != nil {
		n.t.Fatal(err)
	}
	ct, err := t.r.makeReplica(n.t.Context(), id, "db", host, body)
	if err == nil {
		err = n.world.ContainerStart(n.t.Context(), ct)
	}
	if err != nil {
		n.t.Fatal(err)
	}
	return name
}

// replicaHosts calls fn with the containers of a site's replica.
func (n *writer) replicaHosts(id string, fn func(h *fakeHost)) (found int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, h := range n.hosts {
		if h.body.Labels[labelReplica] == "true" && h.body.Labels[labelSite] == id {
			found++
			if fn != nil {
				fn(h)
			}
		}
	}
	return found
}

// removeLocked removes a container and its network by hand. The caller holds mu.
func (n *writer) removeLocked(h *fakeHost) {
	delete(n.hosts, h.id)
	if err := errors.Join(n.fake.ContainerRemove(n.t.Context(), h.name), n.fake.NetworkRemove(n.t.Context(), h.name)); err != nil {
		n.t.Error(err)
	}
}

// account changes the password that a database knows. The caller holds mu.
func (n *writer) account(data, password string) {
	n.disks[data].account = password
	n.noInit = true
}

// ends has the replica's server of a site end, by the kernel with memory.
func (n *writer) ends(id string, memory bool) {
	n.replicaHosts(id, func(h *fakeHost) { n.endLocked(h, 137, memory) })
}

// kepts are the kept copies of a site's folder by the database in them.
func (n *writer) kepts(id, folder string) map[string]dbreplica.Kept {
	n.t.Helper()
	all, err := dbreplica.ListKept(n.dir, id)
	if err != nil {
		n.t.Fatal(err)
	}
	out := map[string]dbreplica.Kept{}
	for _, k := range all {
		if k.Folder == folder {
			b, _ := os.ReadFile(filepath.Join(n.dir, filepath.FromSlash(dbreplica.DataPath(id, folder, k.Name)), "mysql.ibd"))
			out[string(b)] = k
		}
	}
	return out
}

// ---- the projects' containers ----

var enableRe = regexp.MustCompile("(?m)^ALTER DEFINER=(`(?:[^`]|``)*`@`(?:[^`]|``)*`) EVENT (`(?:[^`]|``)+`\\.`(?:[^`]|``)+`) ENABLE;$")

// startProject starts a container of a project. The caller holds mu.
func (w *world) startProject(h *fakeHost) error {
	if strings.HasSuffix(h.name, "-restore") { // it loads a dump, and has done so at once
		h.state = ContainerState{Status: "exited", StartedAt: time.Now()}
		w.fake.setState(h.name, "exited")
		return nil
	}
	l := h.body.Labels
	start := projectStart{site: l[labelSite], service: l[labelService], at: time.Now()}
	h.state = ContainerState{Status: "running", Running: true, StartedAt: time.Now()}
	h.starts++
	h.end = func() {}
	for _, mt := range h.body.HostConfig.Mounts {
		dir := filepath.Join(w.dir, filepath.FromSlash(strings.TrimPrefix(mt.Source, "/srv/data/")))
		switch mt.Target {
		case mysqlData:
			if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
				w.t.Errorf("%s is started on %s: %v", h.name, mt.Source, err)
				return nil
			}
			b, err := os.ReadFile(filepath.Join(dir, "mysql.ibd"))
			if errors.Is(err, os.ErrNotExist) {
				w.projects.news++
				b = fmt.Appendf(nil, "new-%d", w.projects.news)
				w.disks[string(b)] = &fakeDisk{name: string(b), set: gtidSet{}}
				err = os.WriteFile(filepath.Join(dir, "mysql.ibd"), b, 0o600)
			}
			if err != nil {
				w.t.Error(err)
			}
			h.disk = w.disks[string(b)]
			if h.disk == nil {
				h.disk = &fakeDisk{name: string(b), set: gtidSet{}}
				w.disks[string(b)] = h.disk
			}
			if h.disk.runs != "" {
				w.t.Errorf("%s is started on the data of %s, which runs", h.name, h.disk.runs)
			}
			h.disk.runs = h.name
			if h.disk.channel && !w.projects.channels {
				w.t.Errorf("%s is started on a replica that still knows its primary", h.name)
			}
			start.data, start.set = h.disk.name, maps.Clone(h.disk.set)
		}
	}
	for _, mt := range h.body.HostConfig.Mounts {
		if mt.Target != path.Dir(dbreplica.InitFile) {
			continue
		}
		start.settings = true
		b, err := os.ReadFile(filepath.Join(w.dir, filepath.FromSlash(strings.TrimPrefix(mt.Source, "/srv/data/")), path.Base(dbreplica.InitFile)))
		if err != nil {
			w.t.Error(err)
		}
		h.disk.account = string(initRe.FindSubmatch(b)[1])
		for _, m := range enableRe.FindAllStringSubmatch(string(b), -1) {
			w.projects.events++
			i := slices.IndexFunc(h.disk.events, func(e fakeEvent) bool { return dbreplica.EventName(e.schema, e.name) == m[2] })
			if i < 0 {
				w.t.Errorf("an init file switches on the event %s, which is not there", m[2])
				continue
			}
			e := &h.disk.events[i]
			if want := quoteAccount(e.definer); want != m[1] {
				w.t.Errorf("the event %s gets the definer %s and had %s", m[2], m[1], want)
			}
			e.status = "ENABLED"
		}
		for line := range strings.Lines(string(b)) {
			if strings.Contains(line, "EVENT ") && !strings.HasPrefix(line, "--") && !strings.HasPrefix(line, "GRANT ") && !enableRe.MatchString(line) {
				w.t.Errorf("an init file has the line %q", line)
			}
		}
	}
	w.projects.starts = append(w.projects.starts, start)
	return nil
}

// askProject is what a project's database answers.
func (w *world) askProject(h *fakeHost, statement string) string {
	w.asked = append(w.asked, "p "+statement)
	switch statement {
	case settingsQuery:
		return "0a000000-0000-1000-8000-00000000000a\t8.4.11\t1\tON\tROW\t1\t1\t/var/lib/mysql/\t3306\tTLSv1.2,TLSv1.3\t0\nbinlog.000001\t157\t\t\t\n"
	case obstacleQuery:
		return "0\n"
	case eventsQuery:
		return eventRows(h.disk.events)
	case executedQuery:
		return strings.ReplaceAll(h.disk.set.String(), ",", `,\n`) + "\n"
	}
	return ""
}

// ---- events ----

func quoteAccount(definer string) string {
	i := strings.LastIndexByte(definer, '@')
	q := func(s string) string { return "`" + strings.ReplaceAll(s, "`", "``") + "`" }
	return q(definer[:i]) + "@" + q(definer[i+1:])
}

// asReplicated is how a replica has the events of its primary.
func asReplicated(in []fakeEvent) []fakeEvent {
	out := slices.Clone(in)
	for i := range out {
		out[i].status = "REPLICA_SIDE_DISABLED"
	}
	return out
}

// eventRows answers eventsQuery.
func eventRows(events []fakeEvent) string {
	var b strings.Builder
	x := func(s string) string { return strings.ToUpper(hex.EncodeToString([]byte(s))) }
	for _, e := range events {
		if e.status == "REPLICA_SIDE_DISABLED" {
			fmt.Fprintf(&b, "%s\t%s\t%s\n", x(e.schema), x(e.name), x(e.definer))
		}
	}
	return b.String()
}
