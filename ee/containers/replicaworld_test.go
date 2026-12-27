//go:build ee

package containers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/ee/dbexec"
	"github.com/ittrail/sitebin.io/internal/ext"
)

// A follower with everything the replica manager meets, in a synctest bubble:
// an Engine whose containers run and end, a MySQL in each that replicates
// through the manager's own relay, the writer's databases, and what copies the
// sites' files. Making a replica and ending one are doubles, unless a test wants
// the real thing (makes).

const (
	oneDatabase = `services:
  db:
    image: mysql-8.4
    environment:
      MYSQL_ROOT_PASSWORD: rootpassword
      MYSQL_DATABASE: appdb
    volumes:
      - db:/var/lib/mysql
`
	worldSecret = "the secret of this instance"
)

type world struct {
	t      *testing.T
	dir    string
	fake   *fakeEngine
	sites  *fakeSites
	m      *ReplicaManager
	copies *doubleCopies
	stop   func()

	secret string // of the instance; for the next manager

	mu        sync.Mutex
	primaries map[string]*fakePrimary // by site/service
	hosts     map[string]*fakeHost    // by container id
	disks     map[string]*fakeDisk    // by the name of the data folder
	doors     map[string]map[dbreplica.StreamUse]*door
	nets      map[string]int // the number in a network's addresses
	statuses  []dbreplica.Status
	reported  int
	went      []string // every state siteA's db was recorded in, one after the other
	rechecks  []string
	due       map[string]int // copies that are still to come, by site
	noCopies  bool           // nothing copies the files
	pause     time.Duration  // before a copy that was asked for begins
	lost      map[string]bool
	gone      map[string]bool
	goneErr   error
	unknown   map[string]error // why this node may not go by its records of a site
	handover  bool
	epoch     uint64
	engineErr error // the Engine runs no command
	noStart   bool  // and starts no container
	// refuseChannel: a primary lets in whoever checks, and no replication.
	refuseChannel bool
	// receiveEnds is the error with which the thread that receives ends when it
	// has its connection.
	receiveEnds int
	// saving is called before a record of siteA's is saved.
	saving    func(dbreplica.Record)
	noInit    bool  // a server that starts leaves its accounts as they are
	saveErr   error // a record cannot be saved,
	filtered  bool  // a replica leaves something out
	slow      bool  // what arrives is applied later
	halfSaved bool  // or it is in place, and a power loss may undo it
	statement func(remote bool, statement string) (code int)
	asked     []string // every statement, "r " before one for the primary

	// What follows is for the real copies; see replicaseed_test.go.
	makes      bool
	freeDisk   func() (uint64, error)
	freeMemory uint64
	down       error             // the Engine answers nothing
	logs       map[string]string // of a container that ended, by id
	initTakes  time.Duration
	initEnds   func() (code int, memory bool, log string) // nil: well
	cloneTakes time.Duration
	cloneEnds  func(n int, h *fakeHost) (code int) // of the n-th clone, instead of 3707; the caller holds mu
	clones     int
	created    func(*fakeHost) // called with each new container; the caller holds mu
	badStart   string          // a server on a folder without a copy ends right after its start, with this log
	// projects has what the projects' own containers did, once this node runs
	// them; see takeoverworld_test.go.
	projects *projectHosts
	// survivors are the records a power loss could leave, by site and folder, and
	// durable the last of them that one cannot undo.
	survivors map[string][]dbreplica.Record
}

// fakePrimary is a database on the writer.
type fakePrimary struct {
	server string
	set    gtidSet
	log    uint64
	off    [][2]string
	answer dbreplica.Reason // of the writer, in place of a stream
	login  int              // the error of a login
	// account is the password of the replicas' account here, "" without one.
	account string
	busy    bool // it commits something before each question
	bad     map[uint64]badChange

	// Its disk is full: whoever writes to the log waits, in the server, also
	// after his client is gone, and so does whoever asks where the log is.
	full    bool
	waiting []string // the statements that wait
	most    int      // of them at a time
	loses   bool     // a mark gets no answer, and is not committed

	events []fakeEvent // that a copy has

	version string
	others  int    // tables that are not InnoDB
	size    uint64 // of its data, in bytes
}

// room makes room on the primary's disk: what waited goes on.
func (w *world) room(p *fakePrimary) {
	w.mu.Lock()
	defer w.mu.Unlock()
	p.full = false
	for _, s := range p.waiting {
		if m := markRe.FindStringSubmatch(s); m != nil {
			n, _ := strconv.ParseUint(m[2], 10, 64)
			p.set = plus(p.set, m[1], n, n)
		} else if s == "the application's" {
			w.commitLocked(p, 1)
		}
	}
	p.waiting = nil
}

// badChange is a transaction a replica has trouble with.
type badChange struct {
	code   int  // it cannot be applied,
	alone  bool // also by one thread
	ends   bool // it ends the server
	memory bool // because the kernel kills it
	once   bool // and is no trouble the next time
}

// fakeDisk is what a replica's data folder has in it.
type fakeDisk struct {
	name    string
	set     gtidSet
	account string // the password of the replica's account in it, "" without one
	channel bool
	told    string // the password the channel signs in with
	runs    string // the container whose server is on it
	made    bool   // an empty database was made in it, to the end
	events  []fakeEvent
	relay   gtidSet // received by a server that ended, which the next one still has
	slow    bool    // its server applies nothing for now
}

// fakeEvent is an event as information_schema.events has it.
type fakeEvent struct{ schema, name, definer, status string }

// fakeHost is a container, and the server in it.
type fakeHost struct {
	id      string
	name    string
	body    CreateBody
	state   ContainerState
	disk    *fakeDisk
	starts  int
	workers int // that apply
	setting int // the number at the next start of the threads

	// Its disk is full: what asks its server waits there, also after the client
	// is gone. waiting is how many do, and most of them at a time.
	full          bool
	waiting, most int

	receive, apply       bool    // the threads were started
	received             gtidSet // since the server's start, which drops what was not applied
	receiveErr, applyErr int
	line                 net.Conn // the replication connection, once it stands
	end                  context.CancelFunc
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{
		t: t, dir: t.TempDir(), secret: worldSecret, fake: newFakeEngine(), sites: newFakeSites(),
		primaries: map[string]*fakePrimary{}, hosts: map[string]*fakeHost{}, disks: map[string]*fakeDisk{},
		doors: map[string]map[dbreplica.StreamUse]*door{}, nets: map[string]int{},
		due: map[string]int{}, lost: map[string]bool{}, gone: map[string]bool{}, unknown: map[string]error{}, epoch: 5,
		freeDisk: func() (uint64, error) { return 1 << 40, nil }, freeMemory: 1 << 36, logs: map[string]string{},
		initTakes: 3 * time.Second, cloneTakes: 10 * time.Second, survivors: map[string][]dbreplica.Record{},
	}
	mkdirs(t, w.dir, "cluster/node", "sites")
	w.fake.selfName = "/sitebin"
	w.manager()
	return w
}

// manager makes a new manager, as a restarted Sitebin does.
func (w *world) manager() {
	w.t.Helper()
	cfg := ReplicaConfig{
		Config: Config{DataDir: w.dir, DataMount: "/srv/data", Self: "sitebin", Node: replicaNode, MemoryMB: 512, CPUs: 1, Pids: 256},
		Secret: []byte(w.secret),
		Dial:   w.dial,
		Recheck: func(site string) {
			w.mu.Lock()
			w.rechecks = append(w.rechecks, site)
			w.mu.Unlock()
			w.copyLater(site)
		},
		Queued: func(site string) bool { w.mu.Lock(); defer w.mu.Unlock(); return w.due[site] > 0 },
		SiteGone: func(site string) (bool, error) {
			w.mu.Lock()
			defer w.mu.Unlock()
			return w.gone[site], w.goneErr
		},
		Known: func(site string) error { w.mu.Lock(); defer w.mu.Unlock(); return w.unknown[site] },
		Epoch: func() uint64 { w.mu.Lock(); defer w.mu.Unlock(); return w.epoch },
		Report: func(s []dbreplica.Status) {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.statuses, w.reported = s, w.reported+1
		},
		Handover:   func() bool { w.mu.Lock(); defer w.mu.Unlock(); return w.handover },
		FreeDisk:   func() (uint64, error) { w.mu.Lock(); defer w.mu.Unlock(); return w.freeDisk() },
		FreeMemory: func() (uint64, error) { w.mu.Lock(); defer w.mu.Unlock(); return w.freeMemory, nil },
	}
	m, err := newReplicas(cfg, w, w.sites)
	if err != nil {
		w.t.Fatal(err)
	}
	m.listen = w.listen
	m.record = func(dir, site string, r dbreplica.Record) (bool, error) {
		w.mu.Lock()
		saving := w.saving
		w.mu.Unlock()
		if saving != nil && site == siteA {
			saving(r)
		}
		w.mu.Lock()
		fails, half := w.saveErr, w.halfSaved
		w.mu.Unlock()
		w.mayBecome(site, r)
		if fails != nil && !half {
			return false, fails
		}
		replaced, err := dbreplica.Save(dir, site, r)
		if replaced {
			w.became(site, r, fails == nil)
		}
		if is := strings.TrimSpace(string(r.State) + " " + string(r.Reason)); replaced && site == siteA && r.Folder == "db" {
			w.mu.Lock()
			if len(w.went) == 0 || w.went[len(w.went)-1] != is {
				w.went = append(w.went, is)
			}
			w.mu.Unlock()
		}
		return replaced, errors.Join(err, fails)
	}
	w.copies = &doubleCopies{w: w}
	if !w.makes {
		m.copies = w.copies
	}
	w.m = m
}

// start runs the manager until stop, or the test's end.
func (w *world) start() {
	w.t.Helper()
	m := w.m
	ctx, cancel := context.WithCancel(w.t.Context())
	done := make(chan struct{})
	go func() { defer close(done); m.Run(ctx) }()
	w.stop = sync.OnceFunc(func() {
		cancel()
		<-done
		cctx, end := context.WithTimeout(context.Background(), time.Minute)
		defer end()
		if err := m.Close(cctx); err != nil {
			w.t.Error(err)
		}
	})
	w.t.Cleanup(func() { w.stop(); w.off() })
}

// off is the end of the host.
func (w *world) off() {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, h := range w.hosts {
		w.endLocked(h, 0, false)
	}
}

// site adds a container site whose project runs and whose files are here.
func (w *world) site(id, compose string) *fakePrimary {
	w.t.Helper()
	w.sites.add(id, "owner", compose)
	spec, err := Parse([]byte(compose))
	if err != nil {
		w.t.Fatal(err)
	}
	st := ext.ContainerState{Status: "running", AppliedAt: time.Now()}
	var first *fakePrimary
	for _, sv := range spec.Services {
		s := ext.ContainerService{Name: sv.Name, Image: sv.Image.Name}
		for _, v := range sv.Volumes {
			s.Volumes = append(s.Volumes, v.String())
			mkdirs(w.t, w.dir, "sites/"+id+"/files/"+v.Folder)
		}
		st.Services = append(st.Services, s)
		if sv.Image.Database == dbexec.MySQL {
			p := &fakePrimary{version: "8.4.11", size: 1 << 20, server: uuidOne, set: mustSet(w.t, uuidOne+":1-20"), log: 2, bad: map[uint64]badChange{},
				account: dbreplica.Password([]byte(w.secret), id, dataVolume(sv).Folder)}
			w.mu.Lock()
			w.primaries[id+"/"+sv.Name] = p
			w.mu.Unlock()
			if first == nil {
				first = p
			}
		}
	}
	w.sites.update(id, func(cs *ext.ContainerSite) { cs.Observed = st })
	return first
}

// seeded is a world with one site whose database has a replica that is in
// order, and whose files were let go.
func seeded(t *testing.T) (*world, *fakePrimary) {
	t.Helper()
	w := newWorld(t)
	p := w.site(siteA, oneDatabase)
	w.start()
	w.until("the replica", time.Minute, func() bool {
		r := w.rec()
		return r.Exclude && r.State == dbreplica.Replicating
	})
	w.sleep(replicaEvery)
	return w, p
}

func (w *world) sleep(d time.Duration) {
	w.t.Helper()
	w.order()
	time.Sleep(d)
	w.rest()
	w.sound("after a while")
}

// rest waits until nothing runs.
func (w *world) rest() {
	synctest.Wait()
	w.order()
}

// order tells the race detector what the bubble's clock already sees to. Whatever
// a goroutine of the world does on one side of w.mu comes before or after what the
// test does here, a test's own variables among it.
func (w *world) order() {
	w.mu.Lock()
	defer w.mu.Unlock()
}

// until waits for cond, a look a second.
func (w *world) until(what string, within time.Duration, cond func() bool) {
	w.t.Helper()
	for begin := time.Now(); ; w.sleep(time.Second) {
		w.rest()
		if cond() {
			return
		}
		if time.Since(begin) > within {
			w.t.Fatalf("%s: not after %v; the record is %+v, the status %+v", what, within, w.rec(), w.status("db"))
		}
	}
}

// set changes the world.
func (w *world) set(fn func()) { w.mu.Lock(); defer w.mu.Unlock(); fn() }

func (w *world) recOf(site, folder string) (dbreplica.Record, bool) {
	w.t.Helper()
	r, ok, err := dbreplica.Load(w.dir, site, folder)
	if err != nil {
		w.t.Fatal(err)
	}
	return r, ok
}

func (w *world) rec() dbreplica.Record {
	w.t.Helper()
	r, _ := w.recOf(siteA, "db")
	return r
}

// change writes the record behind the manager's back, while it does not run.
func (w *world) change(fn func(*dbreplica.Record)) {
	w.t.Helper()
	r := w.rec()
	fn(&r)
	if _, err := dbreplica.Save(w.dir, siteA, r); err != nil {
		w.t.Fatal(err)
	}
	w.became(siteA, r, true)
}

func (w *world) statusOf(site, service string) dbreplica.Status {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, s := range w.statuses {
		if s.Site == site && s.Service == service {
			return s
		}
	}
	return dbreplica.Status{}
}

func (w *world) status(service string) dbreplica.Status { return w.statusOf(siteA, service) }

// is requires a status now.
func (w *world) is(what string, state dbreplica.State, reason dbreplica.Reason) {
	w.t.Helper()
	synctest.Wait()
	if s := w.status("db"); s.State != state || s.Reason != reason {
		w.t.Errorf("%s: it is %s (%s), want %s (%s)", what, s.State, s.Reason, state, reason)
	}
}

// inUse requires that a promotion would start from the replica, whose data has
// not changed since.
func (w *world) inUse(what string, since dbreplica.Record) {
	w.t.Helper()
	if r := w.rec(); r.Use != dbreplica.UseReplica || r.Data != since.Data {
		w.t.Errorf("%s: the copy in use is %q, data %q, and was %q", what, r.Use, r.Data, since.Data)
	}
}

// live is the container of the replica of siteA's service, or nil. The caller
// holds mu.
func (w *world) live(service string) *fakeHost {
	_, h := w.find(replicaName(siteA, service, replicaNode))
	return h
}

// host is what live is now.
func (w *world) host(service string) *fakeHost {
	w.mu.Lock()
	defer w.mu.Unlock()
	h := w.live(service)
	if h == nil {
		return nil
	}
	now, disk := *h, *h.disk
	now.disk = &disk
	return &now
}

// caughtUp reports whether the replica of siteA's service has all of p's
// changes.
func (w *world) caughtUp(service string, p *fakePrimary) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	h := w.live(service)
	return h != nil && h.disk.set.has(p.set.changes())
}

// last is the number of the primary's newest own transaction.
func (w *world) last(p *fakePrimary) uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return p.set.highest(p.server)
}

func (w *world) reports() int { w.mu.Lock(); defer w.mu.Unlock(); return w.reported }

// states are those siteA's db was recorded in, and asks how many copies of the
// files were asked for, both since the last hush.
func (w *world) states() []string { w.mu.Lock(); defer w.mu.Unlock(); return slices.Clone(w.went) }
func (w *world) asks() int        { w.mu.Lock(); defer w.mu.Unlock(); return len(w.rechecks) }

// hasNetwork reports whether the replica of siteA's service has its network.
func (w *world) hasNetwork(service string) bool {
	ok, _ := w.fake.NetworkExists(w.t.Context(), replicaName(siteA, service, replicaNode))
	return ok
}

// said counts the statements with part in them.
func (w *world) said(part string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := 0
	for _, s := range w.asked {
		if strings.Contains(s, part) {
			n++
		}
	}
	return n
}

// hush forgets what happened until now.
func (w *world) hush() { w.set(func() { w.asked, w.rechecks, w.went = nil, nil, nil }) }

// commit adds n transactions of the primary's own.
func (w *world) commit(p *fakePrimary, n uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.commitLocked(p, n)
}

func (w *world) commitLocked(p *fakePrimary, n uint64) {
	from := p.set.highest(p.server) + 1
	p.set = plus(p.set, p.server, from, from+n-1)
}

func plus(g gtidSet, uuid string, from, to uint64) gtidSet {
	out := maps.Clone(g)
	at := gtidSource{uuid: uuid}
	out[at] = joinRanges(append(slices.Clone(out[at]), gtidRange{from, to}))
	return out
}

func union(a, b gtidSet) gtidSet {
	out := gtidSet{}
	maps.Copy(out, a)
	for at, rs := range b {
		out[at] = joinRanges(append(slices.Clone(out[at]), rs...))
	}
	return out
}

// ---- what copies the files ----

// copyLater is the replicator: a second later it has made a copy, without the
// folders the records leave out.
func (w *world) copyLater(site string) {
	w.mu.Lock()
	off, after := w.noCopies, time.Second+w.pause
	if !off {
		w.due[site]++
	}
	w.mu.Unlock()
	if !off {
		m := w.m
		time.AfterFunc(after, func() { w.copyNow(m, site) })
	}
}

func (w *world) copyNow(m *ReplicaManager, site string) {
	out, err := dbreplica.Excluded(w.dir, site)
	if err != nil {
		w.t.Errorf("the folders to leave out: %v", err)
	}
	cs, err := w.sites.ContainerSite(site)
	var c repl.SiteCopy
	if err == nil {
		for _, s := range cs.Observed.Services {
			for _, v := range s.Volumes {
				folder, _, _ := strings.Cut(v, ":")
				files := filepath.Join(w.dir, "sites", site, "files", folder)
				switch {
				case slices.Contains(out, folder):
					os.RemoveAll(files)
				case !w.lost[site+"/"+folder]:
					os.MkdirAll(files, 0o755)
					c.Folders = append(c.Folders, folder)
				}
			}
		}
	}
	c.LeftOut = out
	w.sound("after a copy of the files")
	m.Applied(site, c)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.due[site] > 0 {
		w.due[site]--
	}
}

func copyOf(folders ...string) repl.SiteCopy { return repl.SiteCopy{Folders: folders} }

// ---- the writer ----

type whyNot dbreplica.Reason

func (e whyNot) Error() string         { return "the writer's answer is " + string(e) }
func (e whyNot) Why() dbreplica.Reason { return dbreplica.Reason(e) }

// dial is the way to the writer. Whoever speaks to a database says a byte and
// gets one back.
func (w *world) dial(_ context.Context, site, service string, use dbreplica.StreamUse) (net.Conn, string, error) {
	w.mu.Lock()
	p := w.primaries[site+"/"+service]
	var answer dbreplica.Reason
	if p == nil {
		answer = dbreplica.ReasonStopped
	} else {
		answer = p.answer
	}
	w.mu.Unlock()
	if answer != "" {
		return nil, "", whyNot(answer)
	}
	here, there := net.Pipe()
	go func() {
		defer there.Close()
		b := make([]byte, 1)
		if _, err := io.ReadFull(there, b); err == nil {
			there.Write(b)
			io.Copy(io.Discard, there)
		}
	}()
	return here, p.server, nil
}

// ---- the relay ----

func (w *world) address(network string, host int) string {
	n, ok := w.nets[network]
	if !ok {
		n = len(w.nets) + 1
		w.nets[network] = n
	}
	return fmt.Sprintf("10.9.%d.%d", n, host)
}

func (w *world) listen(ctx context.Context, ip string, replica func(context.Context) (string, error),
	dial func(context.Context, dbreplica.StreamUse) (net.Conn, string, error)) (*relay, error) {
	doors := map[dbreplica.StreamUse]*door{dbreplica.StreamReplication: newDoor(), dbreplica.StreamChecks: newDoor()}
	w.mu.Lock()
	w.doors[ip] = doors
	w.mu.Unlock()
	return newRelay(ctx, bothUses[net.Listener](doors[dbreplica.StreamReplication], doors[dbreplica.StreamChecks]), replica, dial), nil
}

type addressed struct {
	net.Conn
	from net.Addr
}

func (c addressed) RemoteAddr() net.Addr { return c.from }

// connect is a connection of the replica's to its relay that got as far as the
// database, or nil.
func (w *world) connect(ctx context.Context, network string, use dbreplica.StreamUse) net.Conn {
	w.mu.Lock()
	d := w.doors[w.address(network, 2)][use]
	from := &net.TCPAddr{IP: net.ParseIP(w.address(network, 3)), Port: 40000}
	w.mu.Unlock()
	if d == nil {
		return nil
	}
	mine, theirs := net.Pipe()
	select {
	case d.in <- addressed{theirs, from}:
	case <-d.shut:
		return nil
	case <-ctx.Done():
		return nil
	}
	b := []byte("?")
	if _, err := mine.Write(b); err == nil {
		if _, err = io.ReadFull(mine, b); err == nil {
			return mine
		}
	}
	mine.Close()
	return nil
}

// ---- the Engine ----

func (w *world) Ping(ctx context.Context) error               { return w.fake.Ping(ctx) }
func (w *world) Info(ctx context.Context) (EngineInfo, error) { return w.fake.Info(ctx) }
func (w *world) ImageExists(ctx context.Context, ref string) (bool, error) {
	return w.fake.ImageExists(ctx, ref)
}
func (w *world) Pull(ctx context.Context, repo, digest string) error {
	return w.fake.Pull(ctx, repo, digest)
}
func (w *world) ContainerList(ctx context.Context, labels ...string) ([]ContainerSummary, error) {
	if err := w.isDown(); err != nil {
		return nil, err
	}
	return w.fake.ContainerList(ctx, labels...)
}
func (w *world) ContainerLogs(ctx context.Context, id string, tail int) (string, error) {
	w.mu.Lock()
	log, ok := w.logs[id]
	w.mu.Unlock()
	if ok {
		return log, nil
	}
	return w.fake.ContainerLogs(ctx, id, tail)
}
func (w *world) ContainerWait(ctx context.Context, id string) (int, error) {
	return w.fake.ContainerWait(ctx, id)
}
func (w *world) ContainerUpdate(ctx context.Context, id string, r Resources) error {
	return w.fake.ContainerUpdate(ctx, id, r)
}
func (w *world) ContainerStats(ctx context.Context, id string) (Stats, error) {
	return w.fake.ContainerStats(ctx, id)
}
func (w *world) NetworkList(ctx context.Context, labels ...string) ([]NetworkSummary, error) {
	if err := w.isDown(); err != nil {
		return nil, err
	}
	return w.fake.NetworkList(ctx, labels...)
}
func (w *world) NetworkExists(ctx context.Context, name string) (bool, error) {
	return w.fake.NetworkExists(ctx, name)
}
func (w *world) NetworkCreate(ctx context.Context, name string, internal bool, labels, options map[string]string) error {
	return w.fake.NetworkCreate(ctx, name, internal, labels, options)
}
func (w *world) NetworkRemove(ctx context.Context, name string) error {
	return w.fake.NetworkRemove(ctx, name)
}
func (w *world) NetworkConnect(ctx context.Context, network, container, ifname string) error {
	return w.fake.NetworkConnect(ctx, network, container, ifname)
}
func (w *world) NetworkConnectAs(ctx context.Context, network, container string, aliases ...string) error {
	return w.fake.NetworkConnectAs(ctx, network, container, aliases...)
}
func (w *world) NetworkDisconnect(ctx context.Context, network, container string) error {
	return w.fake.NetworkDisconnect(ctx, network, container)
}

func (w *world) isDown() error { w.mu.Lock(); defer w.mu.Unlock(); return w.down }

func (w *world) ContainerCreate(ctx context.Context, name string, body CreateBody) (string, error) {
	if err := w.isDown(); err != nil {
		return "", err
	}
	id, err := w.fake.ContainerCreate(ctx, name, body)
	if err != nil {
		return "", err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	data := ""
	for _, mt := range body.HostConfig.Mounts {
		if mt.Target == "/var/lib/mysql" {
			data = path.Base(mt.Source)
		}
	}
	if w.disks[data] == nil {
		w.disks[data] = &fakeDisk{name: data, set: gtidSet{}}
	}
	w.hosts[id] = &fakeHost{id: id, name: name, body: body, disk: w.disks[data], state: ContainerState{Status: "created"}}
	if body.Labels[labelManaged] == "true" {
		w.hosts[id].disk = &fakeDisk{} // which one its start says
	}
	if w.created != nil {
		w.created(w.hosts[id])
	}
	return id, nil
}

// find is a container by its id or name. The caller holds mu.
func (w *world) find(id string) (string, *fakeHost) {
	for i, h := range w.hosts {
		if i == id || h.name == id {
			return i, h
		}
	}
	return "", nil
}

func (w *world) ContainerStart(ctx context.Context, id string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	id, h := w.find(id)
	if w.down != nil {
		return w.down
	}
	if h == nil {
		return &engineError{404, "no such container"}
	}
	if err := w.fake.ContainerStart(ctx, id); err != nil {
		return err
	}
	if h.state.Running {
		return nil
	}
	if w.noStart {
		return &engineError{500, "no more starts"}
	}
	if h.body.Labels[labelManaged] == "true" {
		return w.startProject(h)
	}
	if h.disk.runs != "" {
		w.t.Errorf("%s is started on the data of %s, which runs", h.name, h.disk.runs)
	}
	h.disk.runs = h.name
	if h.body.HostConfig.NetworkMode == "none" {
		w.makeEmpty(h)
		return nil
	}
	if w.makes && !h.disk.made {
		w.t.Errorf("%s is started on the folder %s, which has no database", h.name, h.disk.name)
	}
	if !w.noInit {
		h.disk.account = w.initAccount(h)
	}
	h.state = ContainerState{Status: "running", Running: true, StartedAt: time.Now()}
	h.starts++
	h.workers, h.setting, h.receive, h.apply, h.receiveErr, h.applyErr, h.received = 4, 4, false, false, 0, 0, gtidSet{}
	if h.disk.relay != nil { // as if it had never ended
		h.received, h.disk.relay, h.apply = h.disk.relay, nil, true
	}
	life, end := context.WithCancel(context.Background())
	h.end = end
	if w.badStart != "" && len(h.disk.set) == 0 {
		w.logs[h.id] = w.badStart
		w.endLocked(h, 1, false)
		return nil
	}
	go w.serve(life, h)
	return nil
}

var initRe = regexp.MustCompile(`ALTER USER .* BY '([^']+)'`)

// initAccount is the password that a replica's init file sets at its start.
func (w *world) initAccount(h *fakeHost) string {
	l := h.body.Labels
	b, err := os.ReadFile(filepath.Join(w.dir, dbreplica.Dir, l[labelSite], l[labelFolder], dbreplica.AccountFolder, path.Base(dbreplica.InitFile)))
	m := initRe.FindSubmatch(b)
	if err != nil || m == nil {
		w.t.Errorf("%s starts with the init file %q, %v", h.name, b, err)
		return ""
	}
	return string(m[1])
}

// endLocked ends the server in a container.
func (w *world) endLocked(h *fakeHost, code int, memory bool) {
	if !h.state.Running {
		return
	}
	h.end()
	if h.line != nil {
		h.line.Close()
		h.line = nil
	}
	h.disk.runs = ""
	h.receive, h.apply = false, false
	h.state.Status, h.state.Running, h.state.ExitCode, h.state.OOMKilled = "exited", false, code, memory
	w.fake.setState(h.name, "exited")
}

func (w *world) ContainerStop(ctx context.Context, id string, grace time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.down != nil {
		return w.down
	}
	if _, h := w.find(id); h != nil {
		w.endLocked(h, 0, false)
	}
	return nil
}

func (w *world) ContainerRemove(ctx context.Context, id string) error {
	return w.remove(ctx, id, w.fake.ContainerRemove)
}
func (w *world) ContainerRemoveKeepingVolumes(ctx context.Context, id string) error {
	return w.remove(ctx, id, w.fake.ContainerRemoveKeepingVolumes)
}

func (w *world) remove(ctx context.Context, id string, remove func(ctx context.Context, id string) error) error {
	if err := w.isDown(); err != nil {
		return err
	}
	if err := remove(ctx, id); err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if id, h := w.find(id); h != nil {
		if h.state.Running {
			h.end()
			h.disk.runs = ""
		}
		delete(w.hosts, id)
	}
	return nil
}

func (w *world) ContainerInspect(ctx context.Context, id string) (Inspect, error) {
	if err := ctx.Err(); err != nil {
		return Inspect{}, err
	}
	if err := w.isDown(); err != nil {
		return Inspect{}, err
	}
	var in Inspect
	in.NetworkSettings.Networks = map[string]Endpoint{}
	if id == "sitebin" || id == "self" {
		w.fake.mu.Lock()
		var on []string
		names := map[string][]string{}
		for n, who := range w.fake.attached {
			if slices.Contains(who, "self") {
				on, names[n] = append(on, n), w.fake.aliases[n+"|self"]
			}
		}
		w.fake.mu.Unlock()
		w.mu.Lock()
		defer w.mu.Unlock()
		in.ID, in.Name = "self", "/sitebin"
		for _, n := range on {
			in.NetworkSettings.Networks[n] = Endpoint{IPAddress: w.address(n, 2), Aliases: names[n]}
		}
		return in, nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	id, h := w.find(id)
	if h == nil {
		return Inspect{}, &engineError{404, "no such container"}
	}
	in.ID, in.Name, in.State = id, "/"+h.name, h.state
	in.HostConfig.Mounts, in.HostConfig.Memory = h.body.HostConfig.Mounts, h.body.HostConfig.Memory
	in.Config.Entrypoint, in.Config.Cmd = h.body.Entrypoint, h.body.Cmd
	if h.state.Running {
		in.NetworkSettings.Networks[h.name] = Endpoint{IPAddress: w.address(h.name, 3)}
	}
	return in, nil
}

// ---- the replica's MySQL ----

// serve is the server's threads: the one that receives connects every five
// seconds, as it is told to, and the others apply what is there.
func (w *world) serve(ctx context.Context, h *fakeHost) {
	next := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(250 * time.Millisecond):
		}
		w.mu.Lock()
		if ctx.Err() != nil {
			w.mu.Unlock()
			return
		}
		want := h.receive && h.disk.channel && h.line == nil && !time.Now().Before(next)
		w.stepLocked(h)
		w.mu.Unlock()
		if !want {
			continue
		}
		next = time.Now().Add(5 * time.Second)
		c := w.connect(ctx, h.name, dbreplica.StreamReplication)
		w.mu.Lock()
		switch {
		case c == nil:
			h.receiveErr = 2003
		case ctx.Err() != nil || !h.receive:
			c.Close()
		case w.refuseChannel || h.disk.told != w.primaryOf(h).account:
			h.receiveErr = 1045 // it tries again, as after every other
			c.Close()
		case w.receiveEnds != 0:
			h.receive, h.receiveErr = false, w.receiveEnds
			c.Close()
		default:
			h.line, h.receiveErr = c, 0
			go func() {
				io.Copy(io.Discard, c) // until the relay ends it
				w.mu.Lock()
				defer w.mu.Unlock()
				if h.line == c {
					h.line, h.receiveErr = nil, 2013
				}
			}()
		}
		w.mu.Unlock()
	}
}

func (w *world) primaryOf(h *fakeHost) *fakePrimary {
	return w.primaries[h.body.Labels[labelSite]+"/"+h.body.Labels[labelService]]
}

// stepLocked applies what the primary has and the replica has not.
func (w *world) stepLocked(h *fakeHost) {
	p := w.primaryOf(h)
	if h.line != nil && p != nil {
		h.received = union(h.received, p.set.without(h.disk.set))
	}
	if !h.apply || h.applyErr != 0 || p == nil || w.slow || h.disk.slow {
		return
	}
	more := h.received.without(h.disk.set)
	for _, n := range slices.Sorted(maps.Keys(p.bad)) {
		b := p.bad[n]
		if !more.holds(p.server, n) || b.code != 0 && h.workers == 1 && !b.alone {
			continue
		}
		if n > 1 { // what came before it
			h.disk.set = union(h.disk.set, h.received.without(gtidSet{{uuid: p.server}: {{n, 1 << 40}}}))
		}
		if b.once {
			delete(p.bad, n)
		}
		if b.ends || b.memory {
			w.endLocked(h, 137, b.memory)
			return
		}
		h.applyErr, h.apply = b.code, false
		return
	}
	h.disk.set = union(h.disk.set, more)
}

var (
	markRe    = regexp.MustCompile(`gtid_next='([0-9a-f-]+):(\d+)'`)
	workersRe = regexp.MustCompile(`replica_parallel_workers=(\d+)`)
	toldRe    = regexp.MustCompile(`SOURCE_PASSWORD='([^']+)'`)
)

func (w *world) Exec(ctx context.Context, container string, c dbexec.Cmd) (int, error) {
	password, statement, _ := strings.Cut(strings.TrimSuffix(string(c.Stdin), "\n"), "\n")
	remote := slices.Contains(c.Argv, "--host="+relayHost)
	w.mu.Lock()
	_, h := w.find(container)
	if err := w.engineErr; err != nil || h == nil || !h.state.Running {
		w.mu.Unlock()
		return -1, errors.Join(err, dbexec.ErrNotRunning)
	}
	denied := says("", "ERROR 1045 (28000): Access denied for 'somebody'\n", 1)
	if h.body.Labels[labelManaged] == "true" {
		out := denied
		if password == h.disk.account && !w.projects.mute {
			out = says(w.askProject(h, statement), "", 0)
		}
		w.mu.Unlock()
		return out(ctx, c)
	}
	if !remote && password != h.disk.account {
		w.mu.Unlock()
		return denied(ctx, c)
	}
	if hook := w.statement; hook != nil {
		if code := hook(remote, statement); code != 0 {
			w.mu.Unlock()
			return says("", fmt.Sprintf("ERROR %d (HY000): a customer's text\n", code), 1)(ctx, c)
		}
	}
	if !remote {
		w.asked = append(w.asked, statement)
		if h.full && statement != hangingQuestion {
			h.waiting++
			h.most = max(h.most, h.waiting)
			w.mu.Unlock()
			<-ctx.Done()
			return -1, ctx.Err()
		}
		if strings.Contains(statement, "CLONE INSTANCE") {
			w.mu.Unlock()
			return w.clone(ctx, h, password, statement, c)
		}
		rows := w.local(h, statement)
		w.mu.Unlock()
		return answers(rows)(ctx, c)
	}
	w.mu.Unlock()
	line := w.connect(ctx, h.name, dbreplica.StreamChecks)
	if line == nil {
		return says("", "ERROR 2013 (HY000): Lost connection\n", 1)(ctx, c)
	}
	defer line.Close()
	w.mu.Lock()
	p := w.primaryOf(h)
	if password != p.account {
		w.mu.Unlock()
		return denied(ctx, c)
	}
	if p.login != 0 {
		w.mu.Unlock()
		return says("", fmt.Sprintf("ERROR %d (28000): Access denied for 'somebody'\n", p.login), 1)(ctx, c)
	}
	w.asked = append(w.asked, "r "+statement)
	mark := markRe.MatchString(statement) || statement == "FLUSH BINARY LOGS"
	if p.full && (mark || statement == primaryQuestion && len(p.waiting) > 0) || mark && p.loses {
		if p.full {
			p.waiting = append(p.waiting, statement)
			p.most = max(p.most, len(p.waiting))
		}
		w.mu.Unlock()
		<-ctx.Done()
		return -1, ctx.Err()
	}
	rows := w.remote(p, statement)
	w.mu.Unlock()
	return answers(rows)(ctx, c)
}

func (w *world) remote(p *fakePrimary, statement string) string {
	if m := markRe.FindStringSubmatch(statement); m != nil {
		n, _ := strconv.ParseUint(m[2], 10, 64)
		if p.set.holds(m[1], n) {
			w.t.Errorf("mark %d is committed twice", n)
		}
		p.set = plus(p.set, m[1], n, n)
		return ""
	}
	switch statement {
	case hangingQuestion:
		return strconv.Itoa(len(p.waiting)) + "\n"
	case "FLUSH BINARY LOGS":
		p.log++
		return ""
	case primaryFacts:
		return fmt.Sprintf("%s\t%d\t%d\n", p.version, p.others, p.size)
	}
	if statement != primaryQuestion {
		w.t.Errorf("the primary is asked %q", statement)
	}
	if p.busy {
		w.commitLocked(p, 1)
	}
	set := strings.ReplaceAll(p.set.String(), ",", `,\n`)
	out := fmt.Sprintf("%s\t%s\nbinlog.%06d\t157\t\t\t%s\n", p.server, set, p.log, set)
	for _, e := range p.off {
		out += e[0] + "\t" + e[1] + "\n"
	}
	return out
}

func (w *world) local(h *fakeHost, statement string) string {
	w.stepLocked(h)
	list := func(g gtidSet) string { return strings.ReplaceAll(g.String(), ",", `,\n`) }
	set := list(h.disk.set)
	switch statement {
	case replicaQuestion, "SHOW REPLICA STATUS":
		out := strings.Join(replicaValues, "\t") + fmt.Sprintf("\n%s\t%s\tSTRICT\t%d\n", set, map[bool]string{false: "OFF", true: "1062"}[w.filtered], h.setting)
		if statement != replicaQuestion {
			out = ""
		}
		if !h.disk.channel {
			return out
		}
		row := map[string]string{"Retrieved_Gtid_Set": list(h.received), "Replica_IO_Running": "No", "Replica_SQL_Running": "No",
			"Last_IO_Errno": strconv.Itoa(h.receiveErr), "Last_SQL_Errno": strconv.Itoa(h.applyErr)}
		if h.receive {
			row["Replica_IO_Running"] = "Connecting"
			if h.line != nil {
				row["Replica_IO_Running"] = "Yes"
			}
		}
		if h.apply {
			row["Replica_SQL_Running"] = "Yes"
		}
		return out + strings.Join(statusNames, "\t") + "\n" + strings.Join(statusRow(row), "\t") + "\n"
	case "SELECT @@GLOBAL.gtid_executed":
		return set + "\n"
	case "SELECT @@version":
		return "8.4.11\n"
	case hangingQuestion:
		return strconv.Itoa(h.waiting) + "\n"
	case eventsQuery:
		return eventRows(h.disk.events)
	}
	for part := range strings.SplitSeq(statement, "; ") {
		stopReceiving := func() {
			h.receive = false
			if h.line != nil {
				h.line.Close()
				h.line = nil
			}
		}
		switch {
		case strings.HasPrefix(part, "CHANGE REPLICATION SOURCE TO SOURCE_HOST='"+relayHost+"'"):
			if h.receive || h.apply {
				w.t.Errorf("a replica whose threads run is configured")
			}
			h.disk.channel, h.disk.told, h.received = true, toldRe.FindStringSubmatch(part)[1], nil
		case strings.HasPrefix(part, "CHANGE REPLICATION SOURCE TO SOURCE_PASSWORD='"):
			if h.receive || !h.disk.channel {
				w.t.Errorf("a channel that is in use, or none, gets another password")
			}
			h.disk.told = toldRe.FindStringSubmatch(part)[1]
		case part == "STOP REPLICA IO_THREAD":
			stopReceiving()
		case part == "STOP REPLICA":
			stopReceiving()
			h.apply = false
		case part == "STOP REPLICA SQL_THREAD":
			h.apply = false
		case part == "RESET REPLICA ALL":
			if h.receive || h.apply {
				w.t.Errorf("a replica whose threads run forgets its primary")
			}
			h.disk.channel, h.received = false, gtidSet{}
		case part == "START REPLICA SQL_THREAD":
			if !h.disk.channel {
				w.t.Errorf("a replica without a channel is started")
			}
			if !h.apply {
				h.apply, h.applyErr, h.workers = true, 0, h.setting
			}
		case part == "START REPLICA" || part == "START REPLICA IO_THREAD":
			if !h.disk.channel {
				w.t.Errorf("a replica without a channel is started")
			}
			h.receive, h.receiveErr = true, 0
			if part == "START REPLICA" && !h.apply {
				h.apply, h.applyErr, h.workers = true, 0, h.setting
			}
		case workersRe.MatchString(part):
			h.setting, _ = strconv.Atoi(workersRe.FindStringSubmatch(part)[1])
		default:
			w.t.Errorf("the replica is told %q", part)
		}
	}
	return ""
}

// ---- making a replica and giving it up ----

// doubleCopies stands in for what makes the copies. It takes the steps the
// manager relies on, and none of the care.
type doubleCopies struct {
	w *world

	mu     sync.Mutex
	made   int                // copies
	wanted int                // calls of seed
	why    []dbreplica.Reason // of each call of giveUp
	later  bool               // no copy is made: too early, or no room
	hold   chan struct{}      // a seeding waits for it
	begun  int
	sweeps int
	tidied int
}

func (c *doubleCopies) set(fn func()) { c.mu.Lock(); defer c.mu.Unlock(); fn() }

func (c *doubleCopies) counts() (made, wanted, gaveUp int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.made, c.wanted, len(c.why)
}

func (c *doubleCopies) cleaned() (tidied, swept int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tidied, c.sweeps
}

func (c *doubleCopies) ready(context.Context, *replicaWork) bool { return true }

func (c *doubleCopies) begin() int { c.mu.Lock(); defer c.mu.Unlock(); return c.begun }

func (c *doubleCopies) seed(ctx context.Context, w *replicaWork) {
	c.mu.Lock()
	c.wanted++
	later, hold := c.later, c.hold
	c.begun++
	n := c.made + 1
	c.mu.Unlock()
	if later {
		w.set(cmpState(w.rec), dbreplica.ReasonNoRoom)
		return
	}
	if hold != nil {
		for wait := true; wait; {
			if w.stillSeeding() != nil {
				return
			}
			select {
			case <-hold:
				wait = false
			case <-time.After(time.Second):
			case <-ctx.Done():
				return
			}
		}
	}
	world, m := c.w, w.m
	world.mu.Lock()
	p := world.primaries[w.db.site+"/"+w.sv.Name]
	data := fmt.Sprintf("d-%08x", n)
	mkdirs(world.t, world.dir, dbreplica.DataPath(w.db.site, w.db.folder, data))
	// The folder says which database is in it, wherever it is moved.
	if err := os.WriteFile(filepath.Join(world.dir, filepath.FromSlash(dbreplica.DataPath(w.db.site, w.db.folder, data)), "mysql.ibd"), []byte(data), 0o600); err != nil {
		world.t.Error(err)
	}
	world.disks[data] = &fakeDisk{name: data, set: maps.Clone(p.set), account: p.account, events: asReplicated(p.events)}
	server, refused := p.server, p.login != 0
	world.mu.Unlock()
	if refused {
		w.set(cmpState(w.rec), dbreplica.ReasonCloneRefused)
		return
	}
	if err := m.removeContainersOf(ctx, w.db.site, w.db.folder); err != nil {
		world.t.Error(err)
	}
	if w.save(func(r *dbreplica.Record) {
		if r.Data != "" {
			r.Old, r.OldSince = r.Data, time.Now()
		}
		r.Data, r.Use, r.Files, r.Mark, r.MarkNo = data, dbreplica.UseReplica, false, dbreplica.NewMark(), 0
		r.State, r.Reason, r.Source, r.Log = dbreplica.Waiting, "", server, 0
	}) != nil {
		return
	}
	c.set(func() { c.made++ })
	c.leaveOut(ctx, w)
}

// cmpState is the state of a database that is being copied.
func cmpState(r dbreplica.Record) dbreplica.State {
	if r.Use == dbreplica.UseReplica {
		return r.State
	}
	return dbreplica.Seeding
}

func (c *doubleCopies) giveUp(ctx context.Context, w *replicaWork, why dbreplica.Reason) {
	c.set(func() { c.why = append(c.why, why) })
	switch {
	case w.rec.Exclude:
		if w.save(func(r *dbreplica.Record) { r.Exclude = false }) == nil {
			w.recheck()
		}
	case w.rec.Files || w.db.empty:
		if w.db.empty {
			why = dbreplica.ReasonEmpty
		}
		if w.save(func(r *dbreplica.Record) {
			r.Use, r.Data, r.Old, r.OldSince = "", "", r.Data, time.Now()
			r.State, r.Reason = dbreplica.None, why
		}) == nil {
			if err := w.m.removeContainersOf(ctx, w.db.site, w.db.folder); err != nil && ctx.Err() == nil {
				c.w.t.Error(err)
			}
		}
	default:
		w.recheck()
	}
}

func (c *doubleCopies) leaveOut(_ context.Context, w *replicaWork) {
	if w.save(func(r *dbreplica.Record) { r.Files, r.Exclude = false, true }) == nil {
		w.recheck()
	}
}

func (c *doubleCopies) tidy(_ context.Context, w *replicaWork) {
	c.set(func() { c.tidied++ })
	if w.rec.Old != "" {
		w.save(func(r *dbreplica.Record) { r.Old, r.OldSince = "", time.Time{} })
	}
}

func (c *doubleCopies) sweep(context.Context) { c.set(func() { c.sweeps++ }) }

func dbreplicaRemoveData(dir, data string) error {
	return os.RemoveAll(filepath.Join(dir, filepath.FromSlash(dbreplica.DataPath(siteA, "db", data))))
}
