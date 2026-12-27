//go:build ee

package containers

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/ee/dbexec"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/fsx"
)

// ReplicaManager keeps a running replica of each of the writer's MySQL
// databases on this follower, and a record of every database of the container
// projects. The record says which copy a promotion starts from: the replica,
// or the site's files.
//
// It works in rounds, one per database: replicaround.go. What makes a replica
// and what ends one is replicaseed.go's.
//
// Locks, in this order:
//
//   - replicaDB.lock is held for a round of the database, and by a seeding from
//     its beginning to its end. Whoever holds it may change the record, the
//     container and the relay. A round never waits for it.
//   - ReplicaManager.mu guards the maps and what other goroutines read of a
//     database: its status, the newest report. Nothing is called under it.
type ReplicaManager struct {
	cfg      ReplicaConfig
	eng      engine
	exec     dbexec.Engine
	sites    ext.SiteService
	copies   replicaCopies
	uid, gid int    // containerIDs
	secret   []byte // the instance's; the account's passwords come from it
	// listen is startRelay; a test has no network.
	listen func(ctx context.Context, ip string, replica func(context.Context) (string, error),
		dial func(context.Context, dbreplica.StreamUse) (net.Conn, string, error)) (*relay, error)

	// record is dbreplica.Save and rename fsx.CheckRename; a test has them fail.
	record func(dataDir, site string, r dbreplica.Record) (replaced bool, err error)
	rename func(root *os.Root, from, to string) error

	// life ends with Close; the relays live as long as it does.
	life    context.Context
	end     context.CancelFunc
	wg      sync.WaitGroup // every goroutine of the manager's, but Run's own
	slots   chan struct{}  // the databases that are worked on at a time
	seeding chan struct{}  // the one that is seeded
	kick    chan struct{}  // kicked has something
	pubMu   sync.Mutex     // one report at a time

	mu       sync.Mutex
	closed   bool
	self     string    // Sitebin's own container; "" until the Engine named it
	mount    dataMount // the data directory as the Engine knows it
	cpus     int       // the host's size
	mem      int64
	kicked   map[string]bool
	at       map[string]*replicaSite
	first    map[string]bool // the sites of the first full round that are not done; nil before it
	noteSeq  uint64
	sweeping bool
	sweepAt  time.Time         // when the next sweep is due; only the one that runs has it
	retries  map[string]bool   // the sites whose note to try again was acted on, and could not be removed
	said     map[string]string // the last thing logged about something that goes wrong, see warn
}

// ReplicaConfig is what the manager needs besides the project manager's own
// configuration. Every function is needed.
type ReplicaConfig struct {
	Config
	// Secret is the instance's; the passwords of the replicas' accounts are
	// made from it.
	Secret []byte
	// Off is this node's own setting: it keeps no replicas, and gives up the
	// ones it has.
	Off bool
	// Dial is the way to a database on the writer, cluster.Node.DialDatabase.
	Dial func(ctx context.Context, site, service string, use dbreplica.StreamUse) (net.Conn, string, error)
	// Recheck asks for another copy of a site's files, and Queued says whether
	// one is still to come: repl.Follower's.
	Recheck func(site string)
	Queued  func(site string) bool
	// SiteGone says whether a site is deleted, and this node knows it for
	// certain: cluster.Node.SiteGone.
	SiteGone func(site string) (bool, error)
	// Known says whether this node may go by what it has of a site's databases:
	// cluster.Node.DatabasesKnown. After an error nothing of them is changed,
	// started or removed; what an older version left is still to be gone over.
	Known func(site string) error
	// Epoch is the cluster's epoch now.
	Epoch func() uint64
	// Report gets the status of all databases after each round.
	Report func([]dbreplica.Status)
	// Handover says that a switchover to this node is under way: from the
	// writer's first call until this node starts again or the handover has
	// ended.
	Handover func() bool
	// FreeDisk and FreeMemory are what a new replica may use of this host, in
	// bytes: of the file system that dbreplica.Dir is on, and of its memory.
	FreeDisk   func() (uint64, error)
	FreeMemory func() (uint64, error)
}

// Timings of the rounds. Vars so that a test can change them.
var (
	replicaEvery = 30 * time.Second // between two full rounds
	replicaSoon  = 5 * time.Second  // after a round in which a replica was not up to date
	// replicaPatience is how long a database whose project should run and does
	// not, or whose account cannot sign in, keeps its replica.
	replicaPatience = 10 * time.Minute
	// markEvery is the least time between two marks of one replica: each is a
	// transaction in the customer's log.
	markEvery = 25 * time.Second // less than replicaEvery, or every second round would be too early
	// replicaHurry is how long after a change of its state a replica that is
	// waiting is looked at every replicaSoon.
	replicaHurry = 2 * time.Minute
	// receiveEvery is the least time between two starts of a thread that
	// receives and ends with an error each time.
	receiveEvery = 25 * time.Second // less than replicaEvery, as markEvery is
	// hangingWait is how long a server that did not answer before may take to
	// say whether anything waits in it.
	hangingWait = 10 * time.Second
	// askAgain is how long a copy of the files may take before another one is
	// asked for.
	askAgain = 10 * time.Minute
	// seenEvery is how old the recorded LastSeen gets at most.
	seenEvery = 5 * time.Minute
	// checkpointEvery is the pause of CheckCheckpoints.
	checkpointEvery = 500 * time.Millisecond
)

const (
	// replicaSlots is how many databases are worked on at a time.
	replicaSlots = 4
	// replicaEnds is how many times a replica's server may end, without having
	// been up to date in between, before it is made anew.
	replicaEnds = 3
	// replicaGrace is what a replica's server gets to end by itself.
	replicaGrace = 60 * time.Second
	// maxMarks is how many marks that did not arrive yet keep their time.
	maxMarks = 512
	// An Engine that does not answer must not hold a database for ever.
	replicaEngineWait = 3 * time.Minute
	replicaPullWait   = 10 * time.Minute
)

// NewReplicaManager makes the manager of a follower. Nothing runs before Run.
func NewReplicaManager(cfg ReplicaConfig, sites ext.SiteService) (*ReplicaManager, error) {
	eng, err := NewClient(cfg.DockerHost)
	if err != nil {
		return nil, err
	}
	return newReplicas(cfg, eng, sites)
}

// replicaEngine is the Docker Engine as the replicas need it.
type replicaEngine interface {
	engine
	dbexec.Engine
}

func newReplicas(cfg ReplicaConfig, eng replicaEngine, sites ext.SiteService) (*ReplicaManager, error) {
	switch {
	case cfg.Node == "" || len(cfg.Secret) == 0 || sites == nil:
		return nil, errors.New("containers: the replicas need the node's id, the instance's secret and its sites")
	case cfg.Dial == nil || cfg.Recheck == nil || cfg.Queued == nil || cfg.SiteGone == nil || cfg.Known == nil || cfg.Epoch == nil ||
		cfg.Report == nil || cfg.Handover == nil || cfg.FreeDisk == nil || cfg.FreeMemory == nil:
		return nil, errors.New("containers: a function the replicas need is missing")
	}
	m := &ReplicaManager{
		cfg: cfg, eng: eng, exec: eng, sites: sites, secret: cfg.Secret, listen: startRelay, record: dbreplica.Save, rename: fsx.CheckRename,
		slots: make(chan struct{}, replicaSlots), seeding: make(chan struct{}, 1), kick: make(chan struct{}, 1),
		kicked: map[string]bool{}, at: map[string]*replicaSite{}, said: map[string]string{}, retries: map[string]bool{},
	}
	m.uid, m.gid = containerIDs()
	m.life, m.end = context.WithCancel(context.Background())
	m.copies = copiesOf{m}
	return m, nil
}

// replicaSite is what the manager remembers of a site, under its mu.
type replicaSite struct {
	running bool        // a round of the site runs
	again   bool        // and another one is wanted after it
	soon    *time.Timer // asks for one
	dbs     map[string]*replicaDB
	note    *copyNote // the newest report of a complete copy
	// bare are the databases without a folder, or without anything known of
	// their records: they have a status and nothing else.
	bare []dbreplica.Status
}

// copyNote is a report of Applied, by the order they came in.
type copyNote struct {
	seq uint64
	repl.SiteCopy
}

// Run works in rounds until ctx ends or Close is called: one at once, one
// every replicaEvery, and one of a site alone on Kick. When it returns none is
// under way, and the replicas go on.
func (m *ReplicaManager) Run(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(m.life, cancel)()
	defer m.wg.Wait()
	tick := time.NewTicker(replicaEvery)
	defer tick.Stop()
	m.fullRound(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			m.fullRound(ctx)
		case <-m.kick:
			m.mu.Lock()
			ids := m.kicked
			m.kicked = map[string]bool{}
			m.mu.Unlock()
			for id := range ids {
				m.siteRound(ctx, id)
			}
		}
	}
}

// Kick asks for a round of one site at once.
func (m *ReplicaManager) Kick(site string) {
	m.mu.Lock()
	m.kicked[site] = true
	m.mu.Unlock()
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

// Applied takes the report of a complete copy of a site's files. It only notes
// it: it is called for several sites at a time, from what copies them, and a
// round or a seeding of the site may hold a lock for a long time.
func (m *ReplicaManager) Applied(site string, c repl.SiteCopy) {
	if !dbreplica.ValidSite(site) {
		return
	}
	m.mu.Lock()
	m.noteSeq++
	m.siteLocked(site).note = &copyNote{m.noteSeq, c}
	m.mu.Unlock()
	m.Kick(site)
}

// Close ends the rounds and the relays, and waits for them until ctx ends. The
// replicas' containers go on: the next Sitebin finds them.
func (m *ReplicaManager) Close(ctx context.Context) error {
	m.mu.Lock()
	m.closed = true
	for _, s := range m.at {
		if s.soon != nil {
			s.soon.Stop()
		}
	}
	m.mu.Unlock()
	m.end()
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.wg.Wait()
		for _, db := range m.databases("") {
			db.lock.Lock()
			db.closeRelay()
			db.lock.Unlock()
		}
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("containers: the replicas' rounds did not end: %w", ctx.Err())
	}
}

// siteLocked is what is remembered of a site. The caller holds mu.
func (m *ReplicaManager) siteLocked(site string) *replicaSite {
	s := m.at[site]
	if s == nil {
		s = &replicaSite{dbs: map[string]*replicaDB{}}
		m.at[site] = s
	}
	return s
}

// database is the site's database in folder.
func (m *ReplicaManager) database(site, folder string) *replicaDB {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.siteLocked(site)
	db := s.dbs[folder]
	if db == nil {
		db = &replicaDB{site: site, folder: folder, lock: make(siteMutex, 1), hangs: true}
		s.dbs[folder] = db
	}
	return db
}

// hasLocked reports whether the manager still knows the database by db. The
// caller holds mu.
func (m *ReplicaManager) hasLocked(db *replicaDB) bool {
	s := m.at[db.site]
	return s != nil && s.dbs[db.folder] == db
}

func (m *ReplicaManager) has(db *replicaDB) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.hasLocked(db)
}

// lockDatabase takes the lock of the site's database in folder, or returns
// ctx's error. It is the only way to wait for one: whoever had it may have
// dropped the database, and what comes next has another object with a lock of
// its own.
func (m *ReplicaManager) lockDatabase(ctx context.Context, site, folder string) (*replicaDB, error) {
	for {
		db := m.database(site, folder)
		if err := db.lock.lockCtx(ctx); err != nil {
			return nil, err
		}
		if m.has(db) {
			return db, nil
		}
		db.lock.Unlock()
	}
}

// tryDatabase is lockDatabase for one that is free.
func (m *ReplicaManager) tryDatabase(site, folder string) (db *replicaDB, free bool) {
	for {
		db = m.database(site, folder)
		if !db.lock.tryLock() {
			return db, false
		}
		if m.has(db) {
			return db, true
		}
		db.lock.Unlock()
	}
}

// takeDatabase is lockDatabase that ends the round or the seeding which has it.
func (m *ReplicaManager) takeDatabase(ctx context.Context, site, folder string) (*replicaDB, error) {
	for {
		m.endWork(m.database(site, folder))
		// Another one may have begun meanwhile.
		tctx, cancel := context.WithTimeout(ctx, time.Second)
		db, err := m.lockDatabase(tctx, site, folder)
		cancel()
		if err == nil || ctx.Err() != nil {
			return db, err
		}
	}
}

// databases are the databases of one site, or of all with "", sorted.
func (m *ReplicaManager) databases(site string) []*replicaDB {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*replicaDB
	for id, s := range m.at {
		if site == "" || id == site {
			for _, db := range s.dbs {
				out = append(out, db)
			}
		}
	}
	slices.SortFunc(out, func(a, b *replicaDB) int {
		return cmp.Or(strings.Compare(a.site, b.site), strings.Compare(a.folder, b.folder))
	})
	return out
}

// spawn runs fn unless the manager is closed.
func (m *ReplicaManager) spawn(fn func()) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return false
	}
	m.wg.Go(fn)
	return true
}

// fullRound begins a round of every site this node has a record of, or a
// container project. It does not wait for them: one that takes long must not
// keep the others waiting.
func (m *ReplicaManager) fullRound(ctx context.Context) {
	m.setup(ctx)
	ids := map[string]bool{}
	all, err := dbreplica.List(m.cfg.DataDir) // each site's own error is met in its round
	if all == nil && err != nil {
		m.warn("records", "the records of the database replicas cannot be listed", err)
	} else {
		m.quiet("records")
	}
	for id := range all {
		ids[id] = true
	}
	sites, err := m.sites.ContainerSites()
	if err != nil {
		m.warn("sites", "the sites cannot be listed for their database replicas", err)
	} else {
		m.quiet("sites")
	}
	for _, cs := range sites {
		ids[cs.ViewID] = true
	}
	m.mu.Lock()
	for id := range m.at {
		ids[id] = true
	}
	if m.first == nil {
		m.first = map[string]bool{}
		for id := range ids {
			m.first[id] = true
		}
	}
	m.mu.Unlock()
	for id := range ids {
		m.siteRound(ctx, id)
	}
	m.publish() // there may be no site
	if !m.cfg.Handover() {
		m.sweep(ctx)
	}
}

// sweep has what is left over cleaned up, one sweep at a time, and none while a
// switchover may still need anything.
func (m *ReplicaManager) sweep(ctx context.Context) {
	m.mu.Lock()
	if m.sweeping || m.closed {
		m.mu.Unlock()
		return
	}
	m.sweeping = true
	m.mu.Unlock()
	m.spawn(func() {
		m.copies.sweep(ctx)
		m.mu.Lock()
		m.sweeping = false
		m.mu.Unlock()
	})
}

// siteRound begins a round of the site, or has the one that runs followed by
// another.
func (m *ReplicaManager) siteRound(ctx context.Context, id string) {
	if !dbreplica.ValidSite(id) {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || ctx.Err() != nil {
		return
	}
	s := m.siteLocked(id)
	if s.running {
		s.again = true
		return
	}
	s.running = true
	m.wg.Go(func() {
		for more := true; more; {
			m.round(ctx, id)
			m.mu.Lock()
			more = s.again && ctx.Err() == nil
			s.again, s.running = false, more
			if m.first != nil && ctx.Err() == nil {
				delete(m.first, id)
			}
			m.mu.Unlock()
			m.publish()
		}
	})
}

// roundSoon asks for another round of the site after replicaSoon.
func (m *ReplicaManager) roundSoon(site string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.siteLocked(site)
	if s.soon != nil || m.closed {
		return
	}
	s.soon = time.AfterFunc(replicaSoon, func() {
		m.mu.Lock()
		s.soon = nil
		m.mu.Unlock()
		m.Kick(site)
	})
}

// publish reports the status of every database, once each site was looked at.
func (m *ReplicaManager) publish() {
	m.pubMu.Lock()
	defer m.pubMu.Unlock()
	m.mu.Lock()
	if m.first == nil || len(m.first) > 0 || m.closed {
		m.mu.Unlock()
		return // what is missing would look like a database that is in order
	}
	all := []dbreplica.Status{}
	for _, s := range m.at {
		all = append(all, s.bare...)
		for _, db := range s.dbs {
			if db.status.State != "" {
				all = append(all, db.status)
			}
		}
	}
	m.mu.Unlock()
	slices.SortFunc(all, func(a, b dbreplica.Status) int {
		return cmp.Or(strings.Compare(a.Site, b.Site), strings.Compare(a.Service, b.Service))
	})
	m.cfg.Report(all)
}

// warn logs what goes wrong with something, about, and is silent while the same
// goes on: a round comes every few seconds. quiet says that it is over.
func (m *ReplicaManager) warn(about, msg string, err error, args ...any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if said := msg + "\n" + err.Error(); m.said[about] != said {
		m.said[about] = said
		slog.Warn("containers: "+msg, append(args, "err", err)...)
	}
}

func (m *ReplicaManager) quiet(about string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.said, about)
}

// setup asks the Engine for Sitebin's own container and for where the data
// directory is, until it has said so once.
func (m *ReplicaManager) setup(ctx context.Context) {
	m.mu.Lock()
	known := m.self != ""
	m.mu.Unlock()
	if known {
		return
	}
	asks := &Manager{cfg: m.cfg.Config, eng: m.eng, limits: NewLimitBook(m.cfg.DataDir, m.envLimits())}
	ectx, cancel := context.WithTimeout(ctx, relayDial)
	defer cancel()
	err := asks.resolveSetup(ectx)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		m.warn("setup", "no database can have a replica here for now", err)
		return
	}
	m.quiet("setup")
	m.mu.Lock()
	defer m.mu.Unlock()
	m.self, m.mount = asks.self, asks.mount
	m.cpus, m.mem = asks.limits.Capacity()
}

func (m *ReplicaManager) envLimits() ext.ContainerLimits {
	return ext.ContainerLimits{MemoryMB: m.cfg.MemoryMB, CPUs: m.cfg.CPUs, Pids: m.cfg.Pids}
}

// mountPoint is the data directory for the Engine.
func (m *ReplicaManager) mountPoint() dataMount {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.mount
}

// limitBook is what a container may use, read anew: the defaults are a file of
// the writer's, which changes without a word.
func (m *ReplicaManager) limitBook() *LimitBook {
	b := NewLimitBook(m.cfg.DataDir, m.envLimits())
	m.mu.Lock()
	defer m.mu.Unlock()
	b.SetCapacity(m.cpus, m.mem)
	return b
}
