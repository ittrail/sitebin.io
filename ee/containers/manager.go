//go:build ee

package containers

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ittrail/sitebin.io/internal/analytics"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

// Config is the instance's container configuration (SITEBIN_CONTAINERS_*).
type Config struct {
	DockerHost string
	// DataDir is Sitebin's data directory as Sitebin sees it (/data).
	DataDir string
	// DataMount overrides where DataDir lives for Docker: a host path, or
	// "volume:<name>". Empty means: inspect Sitebin's own container.
	DataMount string
	// Self overrides Sitebin's own container id. Empty means: detect it.
	Self     string
	Runtime  string
	MemoryMB int
	CPUs     float64
	Pids     int
	// Node is this cluster node's id; "" on a single instance, which labels
	// nothing, as before. In a cluster every object the manager creates
	// carries it (labelNode), and the manager acts only on its own objects
	// and on those no node labelled.
	Node string
	// Hosts are the hosts this instance reaches by its configuration (the
	// mail server, the payment service, the cluster's nodes), as host names,
	// host:port or URLs; nil for none. No service may have the name of one.
	Hosts func() []string
	// Writer reports whether this node is the cluster's writer now; nil on a
	// single instance, which always is. Only the writer runs projects: Run
	// waits for it, and every apply asks first.
	Writer func() bool
	// Quotas has the file system keep the projects' storage limits, by way of
	// the host's agent; nil: there is none. Without KeepQuotas
	// (SITEBIN_CONTAINER_QUOTA is off) only what an earlier start set is taken
	// away, and Sitebin adds up alone.
	Quotas     Quotas
	KeepQuotas bool
	// Databases is how the projects' databases are started.
	Databases DatabaseConfig
	// Streams is the way from the databases to their replicas, which has to
	// run out before one stops for a change of the writer.
	Streams DatabaseStreams
	// What follows is for the databases of a node that has just become the
	// writer (takeover.go). Without Epoch none is taken over, and no project
	// starts of whose databases a record says anything.
	//
	// Epoch is the cluster's epoch now and how it began, as its history says it
	// ("promote", "switchover", ...); 0 while that is not known.
	Epoch func() (epoch uint64, kind string)
	// MarkReady is called once every database of a site is complete in its files:
	// cluster.Node.MarkSiteReady.
	MarkReady func(site string)
	// Known says whether this node may go by what it has of a site's databases:
	// cluster.Node.DatabasesKnown. After an error none of its projects starts.
	Known func(site string) error
	// SetAside names the sites whose files a set-aside of this node holds:
	// cluster.SetAsideSites. Without it KeepDatabases moves nothing.
	SetAside func() (map[string]bool, error)
}

// engine is the part of the Docker Engine the manager uses; *Client
// implements it, and the tests fake it.
type engine interface {
	Ping(ctx context.Context) error
	ImageExists(ctx context.Context, ref string) (bool, error)
	Pull(ctx context.Context, repo, digest string) error
	ContainerList(ctx context.Context, labels ...string) ([]ContainerSummary, error)
	ContainerCreate(ctx context.Context, name string, body CreateBody) (string, error)
	ContainerStart(ctx context.Context, id string) error
	ContainerWait(ctx context.Context, id string) (int, error)
	ContainerStop(ctx context.Context, id string, grace time.Duration) error
	ContainerRemove(ctx context.Context, id string) error
	ContainerRemoveKeepingVolumes(ctx context.Context, id string) error
	ContainerInspect(ctx context.Context, id string) (Inspect, error)
	ContainerLogs(ctx context.Context, id string, tail int) (string, error)
	ContainerUpdate(ctx context.Context, id string, r Resources) error
	Info(ctx context.Context) (EngineInfo, error)
	NetworkList(ctx context.Context, labels ...string) ([]NetworkSummary, error)
	NetworkExists(ctx context.Context, name string) (bool, error)
	NetworkCreate(ctx context.Context, name string, internal bool, labels, options map[string]string) error
	NetworkRemove(ctx context.Context, name string) error
	NetworkConnect(ctx context.Context, network, container string, ifname string) error
	NetworkConnectAs(ctx context.Context, network, container string, aliases ...string) error
	ContainerStats(ctx context.Context, id string) (Stats, error)
	NetworkDisconnect(ctx context.Context, network, container string) error
}

// Labels every object the manager creates carries. Orphan cleanup finds its
// own objects by them and touches nothing else on the host. labelNode is set
// in a cluster only: it names the node that created the object. labelVolumes
// says that the container's folders were looked at before they were mounted
// (see renew), labelConfined that it has the seccomp profile (see quota.go).
const (
	labelManaged  = "io.sitebin.managed"
	labelSite     = "io.sitebin.site"
	labelService  = "io.sitebin.service"
	labelNode     = "io.sitebin.node"
	labelVolumes  = "io.sitebin.volumes"
	labelConfined = "io.sitebin.confined"
)

// ownObject reports whether one of Sitebin's objects, labelled so, is the
// cluster node `node`'s: it carries node's label, or no node's when
// unlabelled is set. With node "" (a single instance) every one of
// Sitebin's objects is, whatever it carries.
func ownObject(labels map[string]string, node string, unlabelled bool) bool {
	if labels[labelManaged] != "true" {
		return false
	}
	n := labels[labelNode]
	return node == "" || n == node || (unlabelled && n == "")
}

// own reports whether an object is this manager's to act on: its node's, or
// no node's. Another node's objects are never removed, counted or used.
func (m *Manager) own(labels map[string]string) bool { return ownObject(labels, m.cfg.Node, true) }

// objectLabels are the labels of the site's containers and networks: with
// this node's in a cluster.
func (m *Manager) objectLabels(id string) map[string]string {
	l := map[string]string{labelManaged: "true", labelSite: id}
	if m.cfg.Node != "" {
		l[labelNode] = m.cfg.Node
	}
	return l
}

// wanted reports whether a site's project should run: a container site that
// is enabled, not expired and not locked.
func wanted(cs ext.ContainerSite) bool {
	return cs.Container && cs.Enabled && !cs.Expired && !cs.Locked
}

// runs reports whether a project's recorded state is that it runs or is
// starting: the projects Suspend stops, and the ones a plan counts.
func runs(st ext.ContainerState) bool {
	return st.Status == store.ContainerRunning || st.Status == store.ContainerStarting
}

// siteMutex is a site's lock: everything about one site runs under it, one
// at a time. Suspend waits for it with a deadline (lockCtx), which a
// sync.Mutex cannot do.
type siteMutex chan struct{}

func (l siteMutex) Lock() { l <- struct{}{} }

func (l siteMutex) Unlock() {
	select {
	case <-l:
	default:
		panic("containers: unlock of an unlocked site lock")
	}
}

// tryLock takes the lock if it is free.
func (l siteMutex) tryLock() bool {
	select {
	case l <- struct{}{}:
		return true
	default:
		return false
	}
}

// lockCtx takes the lock, or returns ctx's error once ctx ends first. An
// ended ctx never takes it.
func (l siteMutex) lockCtx(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case l <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Timings. Vars so the tests can shorten them.
var (
	tickEvery      = 5 * time.Second
	scanEvery      = 60 * time.Second
	quotaEvery     = 5 * time.Minute
	retryAfter     = 60 * time.Second
	setupRetry     = 30 * time.Second
	applyTimeout   = 10 * time.Minute
	stopTimeout    = 5 * time.Minute // a database may take dbGrace
	maxLogTailSize = 1000
)

// ownPrefix starts the name of every container and network the manager
// makes. No service name may start with it (Spec.checkNames).
const ownPrefix = "sb-"

func containerName(site, service string) string { return ownPrefix + site + "-" + service }
func networkName(site string) string            { return ownPrefix + site }
func egressName(site string) string             { return ownPrefix + site + "-egress" }

// serviceHost is where Caddy reaches a service: its container on the
// project's network net, as "container.network". Sitebin is on every
// project's network, and Docker answers a name with a network from that one
// or not at all. It is looked up at every new connection, so a container
// that comes back with another address is found again.
func serviceHost(site, service, net string) string { return containerName(site, service) + "." + net }

// egressBridge is the host interface of a project's egress network. Every
// one starts with "sbe", so an operator can hold ALL customer egress to a
// firewall rule without knowing the projects: `iptables -I DOCKER-USER -i
// sbe+ -d 10.0.0.0/8 -j DROP` keeps customer code off private networks and
// the cloud metadata address — and the host's own LAN needs its rule too when
// it is not an RFC 1918 range (the docs say how:
// https://sitebin.io/docs/containers/#host-firewall). Linux caps interface
// names at 15 characters.
func egressBridge(site string) string { return "sbe" + site[:min(12, len(site))] }

// nodeNetName is a cluster node's own name for one of the site's networks
// (networkName or egressName), for when another node holds that name on a
// shared Docker Engine: the name, a dot, the node. A site id has no dot, so
// the site is still what comes before it.
func nodeNetName(name, node string) string { return name + "." + node }

// egressBridgeOf is the host interface of the site's egress network called
// name: egressBridge for the site's own name, as ever, and for a node's own
// name one derived from it, since the site's may be another node's on the
// same host. Both start with "sbe".
func egressBridgeOf(site, name string) string {
	if name == egressName(site) {
		return egressBridge(site)
	}
	sum := sha256.Sum256([]byte(name))
	return "sbe" + hex.EncodeToString(sum[:6])
}

// egressIf is a service's interface on its project's egress network, named
// so its counters are the service's internet traffic. A container created
// before it was named has it as legacyEgressIf: the egress network is
// connected after the container is created on its project network.
const (
	egressIf       = "egress0"
	legacyEgressIf = "eth1"
)

// Manager runs container sites: a reconciler that converges the Docker
// Engine to the desired state the core records, and reports what it saw.
// It is the only writer of a site's observed container state.
type Manager struct {
	cfg    Config
	eng    engine
	sites  ext.SiteService
	capFor func(owner string) (int, error)
	kept   func(owner string) (site, account int64, ok bool) // see KeepStorage
	limits *LimitBook
	ifaces ifaceReader // Sitebin's own interfaces, for web traffic
	usage  *usageBook
	// dataDir is cfg.DataDir (a test's own folder).
	dataDir string
	// dumpsWarn is when an unreadable db-restore was last logged; under mu.
	dumpsWarn time.Time
	// dataFree answers the bytes free on the data volume.
	dataFree func() (uint64, error)
	// sizeOf is folderSize: how large the folder name in dir is.
	sizeOf func(dir, name string) int64
	uid    int
	gid    int
	now    func() time.Time

	mu        sync.Mutex
	setupErr  error // nil once Sitebin's own container and data mount are known
	self      string
	selfName  string // Sitebin's own container by name
	mount     dataMount
	known     map[string]bool
	busy      map[string]bool
	retryAt   map[string]time.Time
	locks     map[string]siteMutex
	owners    map[string]*sync.Mutex
	cancels   map[string]context.CancelFunc // the running applies, by site
	helped    map[string]bool               // the sites whose helper container is at work (Reclaim)
	updateErr map[string]string             // the last failed limits update, by site
	lastQuota time.Time
	quotas    map[string]*siteQuota // the limits the file system keeps, by site
	uncounted map[string]bool       // projects the last storage measurement could not count
	kick      chan string
	suspended bool            // Suspend's: nothing applies until Unsuspend
	stopped   map[string]bool // the projects Suspend stopped, until Unsuspend
	importing uint64          // disk space the running rebuilds may still take

	renewals  map[string]renewal // the projects to create again, by site
	renewing  bool               // one is being created again
	nextRenew time.Time          // no other is before this
	databases map[string]*siteDatabases
	watching  bool // watchDatabases runs
	takes     takeOverState
}

// New builds a manager. capFor answers an account's max_containers; an error
// means the plan is unknown right now, and nothing is started or stopped on
// that answer.
func New(cfg Config, sites ext.SiteService, capFor func(owner string) (int, error)) (*Manager, error) {
	c, err := NewClient(cfg.DockerHost)
	if err != nil {
		return nil, err
	}
	return newManager(cfg, c, sites, capFor), nil
}

func newManager(cfg Config, eng engine, sites ext.SiteService, capFor func(string) (int, error)) *Manager {
	uid, gid := containerIDs()
	return &Manager{
		cfg: cfg, eng: eng, sites: sites, capFor: capFor, uid: uid, gid: gid, now: time.Now,
		dataDir:   cfg.DataDir,
		dataFree:  func() (uint64, error) { return analytics.DiskFree(cfg.DataDir) },
		sizeOf:    folderSize,
		limits:    NewLimitBook(cfg.DataDir, ext.ContainerLimits{MemoryMB: cfg.MemoryMB, CPUs: cfg.CPUs, Pids: cfg.Pids}),
		updateErr: map[string]string{},
		ifaces:    sysNet{root: "/sys/class/net"},
		usage:     newUsageBook(),
		setupErr:  errors.New("the container runtime is starting"),
		known:     map[string]bool{}, busy: map[string]bool{}, retryAt: map[string]time.Time{},
		locks: map[string]siteMutex{}, owners: map[string]*sync.Mutex{}, cancels: map[string]context.CancelFunc{},
		stopped: map[string]bool{}, helped: map[string]bool{},
		renewals: map[string]renewal{},
		quotas:   map[string]*siteQuota{},
		kick:     make(chan string, 64),
		takes:    newTakeOverState(),
	}
}

// containerIDs are the user and the group every container runs as: Sitebin's
// own. What a container writes into the data directory is then Sitebin's to
// move and to remove; Linux refuses both for a folder of another user.
func containerIDs() (uid, gid int) {
	if uid = os.Getuid(); uid < 0 { // Windows, where Sitebin is only ever developed
		return 1000, 1000
	}
	return uid, os.Getgid()
}

// KeepStorage sets who may use more storage than the site's own caps say:
// kept answers, for an owner whose plan has ended and whose containers run on
// for a while, that plan's caps for a site and for the account (0: none).
// Call it before Run.
func (m *Manager) KeepStorage(kept func(owner string) (site, account int64, ok bool)) { m.kept = kept }

// Limits is the instance's default container limits, which the admin
// console reads and changes.
func (m *Manager) Limits() *LimitBook { return m.limits }

// UpdateError is why the site's last limits update failed, or "".
func (m *Manager) UpdateError(viewID string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.updateErr[viewID]
}

// ---- ext.ContainerRuntime ----

// Allowed reports whether owner may use container mode.
func (m *Manager) Allowed(owner string) error {
	m.mu.Lock()
	serr := m.setupErr
	m.mu.Unlock()
	if serr != nil {
		return fmt.Errorf("containers are unavailable on this instance right now: %v", serr)
	}
	if owner == "" {
		return errors.New("container sites belong to an account")
	}
	n, err := m.capFor(owner)
	if err != nil {
		return errors.New("your plan could not be checked just now; try again in a moment")
	}
	if n <= 0 {
		return errors.New("your plan does not include containers; upgrade to run them")
	}
	return nil
}

// Kick converges viewID now.
func (m *Manager) Kick(viewID string) {
	m.mu.Lock()
	m.known[viewID] = true
	delete(m.retryAt, viewID)
	m.mu.Unlock()
	select {
	case m.kick <- viewID:
	default: // the next tick picks it up
	}
}

// Stop removes the site's containers and networks and records it stopped.
// An apply in flight for the site is cancelled first, so the caller does not
// wait out an image pull. A project whose data would be lost with it is not
// stopped (ext.StopRefused), but for a site the operator locked or that has
// expired.
func (m *Manager) Stop(viewID string) error {
	m.cancelApply(viewID)
	l := m.siteLock(viewID)
	l.Lock()
	defer l.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), stopTimeout)
	defer cancel()
	if cs, err := m.sites.ContainerSite(viewID); err == nil && cs.Container && !cs.Locked && !cs.Expired {
		only, err := m.dataOnlyInDocker(ctx, viewID)
		if err != nil {
			return err
		}
		if only {
			return &ext.StopRefused{Reason: saveFirst}
		}
	}
	if err := m.teardown(ctx, viewID); err != nil {
		return err
	}
	cs, err := m.sites.ContainerSite(viewID)
	if err != nil {
		return nil // the site is gone; nothing left to record
	}
	obs := cs.Observed
	obs.Services = withoutCheckpoints(stateless(m.upToDate(viewID, obs), ""))
	obs.Status, obs.Message = store.ContainerStopped, ""
	return m.sites.SetContainerState(viewID, m.toRecord(viewID, obs))
}

// cancelApply ends the site's running apply, if there is one: its lock is
// free soon after.
func (m *Manager) cancelApply(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cancel := m.cancels[id]; cancel != nil {
		cancel()
	}
}

// suspendMessage is what a project Suspend stopped says on its edit page.
const suspendMessage = "the cluster's writer is changing"

// suspendParallel is how many sites Suspend stops at once. Each removal of
// a container may wait out its stop grace, and writes are held meanwhile.
// suspendDatabases is how many more, of those with a database that can have
// replicas: such a stop mostly waits for them.
const (
	suspendParallel  = 4
	suspendDatabases = 12
)

// Suspend stops this node's projects for a switchover of the cluster's
// writer: it is the handover's Pause, which runs before the store freezes,
// so the states it records still land. From its call on no apply starts,
// and the running ones are cancelled.
//
// Then, for every site that has objects of this node's, a project that runs
// or is starting, and one whose apply was running, it takes the site's lock
// (which waits for that apply and anything else on the site) and, at most
// suspendParallel and suspendDatabases sites at once:
//   - a database with a connected replica is stopped so that the replica can
//     prove that it has everything (stopDatabases);
//   - a project that should run and runs or is starting is reported stopped
//     with suspendMessage and the checkpoints of its databases (what was
//     applied is kept, so nothing starts again by itself) and is one
//     SuspendedSites names;
//   - every object of the site's that is this node's is torn down. A
//     project in error, held for its plan or storage, or never started
//     keeps its state and its reason; anything of it left on the Engine
//     still goes, since nothing of this node's may run on.
//
// Another node's objects are never touched.
//
// It returns an error only when it could not stop the projects, and names
// what may still run:
//   - a listing (the sites, the Engine's objects) that fails: no running
//     project was stopped;
//   - a site whose lock is not free before ctx ends (an apply deaf to its
//     cancellation, a teardown that hangs): that site is named and keeps the
//     state it had;
//   - a project whose replicas did not get everything, whose checkpoints
//     cannot be recorded, or whose containers cannot be removed: it is named,
//     too. Some of it may be stopped, so SuspendedSites names it as well.
//
// The first project that fails ends the switchover. Those that are being
// stopped by then are stopped; no other one is touched any more.
//
// Every wait honours ctx: a cancelled apply's own cleanup may go on after
// Suspend returned, under the site's lock, but Suspend does not wait for it
// past ctx. The manager stays suspended, error or not, until Unsuspend.
func (m *Manager) Suspend(ctx context.Context) error {
	m.mu.Lock()
	m.suspended = true
	ids := map[string]bool{}
	for id, cancel := range m.cancels {
		cancel()
		ids[id] = true
	}
	m.mu.Unlock()
	all, err := m.sites.ContainerSites()
	if err != nil {
		return fmt.Errorf("the container sites could not be listed, so no running project was stopped: %w", err)
	}
	own, err := m.ownSites(ctx)
	if err != nil {
		return fmt.Errorf("the Docker Engine's projects could not be listed, so no running project was stopped: %w", err)
	}
	maps.Copy(ids, own)
	databases := map[string]bool{}
	for _, cs := range all {
		if wanted(cs) && runs(cs.Observed) {
			ids[cs.ViewID] = true
		}
		databases[cs.ViewID] = m.settingsOn() && UsesDatabase(cs.Compose)
	}

	var (
		mu      sync.Mutex
		stopped []string
		failed  = map[string]error{}
		left    int // not touched, because the switchover was off already
		wg      sync.WaitGroup
		few     = make(chan struct{}, suspendParallel)
		many    = make(chan struct{}, suspendDatabases)
	)
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		turns := few
		if databases[id] {
			turns = many
		}
		wg.Go(func() {
			turns <- struct{}{} // whoever has it ends with ctx, too
			defer func() { <-turns }()
			mu.Lock()
			over := len(failed) > 0
			if over {
				left++
			}
			mu.Unlock()
			if over {
				return
			}
			ran, err := m.suspendSite(ctx, id)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failed[id] = err
			}
			if ran {
				stopped = append(stopped, id)
			}
		})
	}
	wg.Wait()
	m.mu.Lock()
	for _, id := range stopped {
		m.stopped[id] = true
	}
	m.mu.Unlock()
	if len(failed) > 0 {
		names := slices.Sorted(maps.Keys(failed))
		errs := make([]error, 0, len(names))
		for _, id := range names {
			errs = append(errs, failed[id])
		}
		alone := ""
		if left > 0 {
			alone = fmt.Sprintf("%d were left alone after that, ", left)
		}
		return fmt.Errorf("%d project(s) could not be stopped and may still run (%s), %sthe others were stopped: %w",
			len(names), strings.Join(names, ", "), alone, errors.Join(errs...))
	}
	slog.Info("containers: projects stopped for the change of the cluster's writer", "projects", len(stopped))
	return nil
}

// SuspendedSites are the view ids of the projects Suspend stopped, sorted:
// those that ran or were starting, and those it may have stopped in part. They
// are what an aborted switchover starts again (by moving their restart
// sequence), since each kept what it had applied. The list grows with every
// Suspend until Unsuspend clears it.
func (m *Manager) SuspendedSites() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Sorted(maps.Keys(m.stopped))
}

// ownSites are the sites this node has containers or networks of.
func (m *Manager) ownSites(ctx context.Context) (map[string]bool, error) {
	out := map[string]bool{}
	list, err := m.eng.ContainerList(ctx, labelManaged+"=true")
	if err != nil {
		return nil, err
	}
	for _, c := range list {
		if site := c.Labels[labelSite]; site != "" && m.own(c.Labels) {
			out[site] = true
		}
	}
	nets, err := m.eng.NetworkList(ctx, labelManaged+"=true")
	if err != nil {
		return nil, err
	}
	for _, n := range nets {
		if site := n.Labels[labelSite]; site != "" && m.own(n.Labels) {
			out[site] = true
		}
	}
	return out, nil
}

// suspendSite stops one site for Suspend, under its lock, taken with ctx: its
// databases first (stopDatabases), and then a project that should run and runs
// or is starting is reported stopped, with their checkpoints, before everything
// of the site's that is this node's is torn down. A project in error stays in
// error. A lock not taken in time changes nothing.
//
// stopped is that the project has to be started again if the writer stays, also
// after an error: some of it may be stopped by then, or read-only. Containers
// that cannot be removed put the state the project had back, because it may
// still run; a network that cannot be removed is only logged, since no app runs
// on it any more.
func (m *Manager) suspendSite(ctx context.Context, id string) (stopped bool, err error) {
	l := m.siteLock(id)
	if err := l.lockCtx(ctx); err != nil {
		slog.Error("containers: a project was still busy when the change of the cluster's writer stopped waiting", "site", id, "err", err)
		return false, fmt.Errorf("%s: still busy when the wait ended: %w", id, err)
	}
	defer l.Unlock()
	cs, err := m.sites.ContainerSite(id)
	if err != nil && !errors.Is(err, ext.ErrSiteGone) {
		slog.Error("containers: read site", "site", id, "err", err)
	}
	if err == nil && wanted(cs) && (runs(cs.Observed) || cs.Observed.Status == store.ContainerError) {
		cs.Observed.Services = m.upToDate(id, cs.Observed) // for the next writer
		spec, _ := Parse(cs.Compose)                       // nil when it does not parse
		points, err := m.stopDatabases(ctx, cs, spec)
		if err != nil {
			slog.Error("containers: stop the databases for the change of the cluster's writer", "site", id, "err", err)
			return true, fmt.Errorf("%s: %w", id, err)
		}
		if stopped, err = m.reportSuspended(id, cs.Observed, points); err != nil {
			return stopped, fmt.Errorf("%s: %w", id, err) // logged by record
		}
	}
	if err := m.removeContainers(ctx, id); err != nil {
		if stopped {
			m.report(id, cs.Observed)
		}
		slog.Error("containers: stop for the change of the cluster's writer", "site", id, "err", err)
		return stopped, fmt.Errorf("%s: %w", id, err)
	}
	if err := m.removeNetworks(ctx, id); err != nil {
		slog.Warn("containers: a stopped project's network is left", "site", id, "err", err)
	}
	return stopped, nil
}

// reportSuspended records a project that Suspend stops, with the checkpoints of
// its databases (points), and reports whether there was anything to record. An
// error says that a checkpoint is lost which a follower could need.
//
// A follower takes a project that is stopped without a checkpoint for one that
// its owner stopped, and copies the database's files. So every database of a
// project that ran has one. A project in error stays in error, and only a
// database whose replicas have everything has one: of any other the files are
// what a follower needs.
func (m *Manager) reportSuspended(id string, obs ext.ContainerState, points map[string]string) (bool, error) {
	ran := runs(obs)
	if ran {
		obs.Status, obs.Message = store.ContainerStopped, suspendMessage
		obs.Services = stateless(obs.Services, "")
	}
	obs.Services = withoutCheckpoints(obs.Services)
	given := false
	for i, s := range obs.Services {
		img, _ := Lookup(s.Image)
		switch p := points[s.Name]; {
		case p != "" && p != Unproven:
			obs.Services[i].Checkpoint, given = p, true
		case ran && img.Database != "":
			obs.Services[i].Checkpoint, given = Unproven, true
		}
	}
	if !ran && !given {
		return false, nil
	}
	if err := m.record(id, obs); err != nil && given && m.settingsOn() {
		return true, err
	}
	return true, nil
}

// Unsuspend ends Suspend, after an aborted switchover: applies may start
// again, and SuspendedSites is empty. A project Suspend stopped kept what it
// had applied, so it starts again once its restart sequence moves, which
// the abort asks the core for (for SuspendedSites, read before this call).
func (m *Manager) Unsuspend() {
	m.mu.Lock()
	m.suspended = false
	clear(m.stopped)
	m.mu.Unlock()
	slog.Info("containers: projects may start again")
}

var serviceRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

// Logs returns the recent output of one service.
func (m *Manager) Logs(ctx context.Context, viewID, service string, tail int) (string, error) {
	if !serviceRe.MatchString(service) {
		return "", fmt.Errorf("no service %q", service)
	}
	if tail < 1 || tail > maxLogTailSize {
		tail = maxLogTailSize
	}
	out, err := m.eng.ContainerLogs(ctx, containerName(viewID, service), tail)
	if errors.Is(err, errNotFound) {
		return "", fmt.Errorf("service %q is not running", service)
	}
	return out, err
}

// ---- the loop ----

// Run reconciles until ctx ends. In a cluster it first waits until this
// node is the writer, and it leaves every project alone while the node is
// not the writer or Suspend holds it.
func (m *Manager) Run(ctx context.Context) {
	// The Engine may not be there for long, and no version of Sitebin may make an
	// empty database meanwhile.
	reserved := m.reservePlaces()
	for !m.setup(ctx) {
		reserved = reserved || m.reservePlaces()
		select {
		case <-ctx.Done():
			return
		case <-time.After(setupRetry):
		}
	}
	go m.quotaLoop(ctx)
	if !m.awaitWriter(ctx) {
		return
	}
	m.warnNames()
	m.takeOvers(ctx)
	m.fullScan(ctx)
	go m.sampleLoop(ctx)
	tick := time.NewTicker(tickEvery)
	scan := time.NewTicker(scanEvery)
	var scanning atomic.Bool
	defer tick.Stop()
	defer scan.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case id := <-m.kick:
			if !m.halted() { // a kicked site is known: the tick takes it up later
				m.spawn(ctx, id, true)
			}
		case <-tick.C:
			if m.halted() {
				continue
			}
			m.mu.Lock()
			ids := make([]string, 0, len(m.known))
			for id := range m.known {
				ids = append(ids, id)
			}
			m.mu.Unlock()
			for _, id := range ids {
				m.spawn(ctx, id, false)
			}
		case <-scan.C:
			// Beside the loop, one at a time: a scan waits for every app it
			// stops to end, and nobody else's project waits with it.
			if scanning.CompareAndSwap(false, true) {
				go func() {
					defer scanning.Store(false)
					m.takeOvers(ctx)
					m.fullScan(ctx)
				}()
			}
		}
	}
}

// writer reports whether this node runs projects now: the cluster's writer,
// or a single instance.
func (m *Manager) writer() bool { return m.cfg.Writer == nil || m.cfg.Writer() }

// halted reports whether the manager leaves every project alone now:
// suspended for a switchover, or not the cluster's writer.
func (m *Manager) halted() bool {
	m.mu.Lock()
	s := m.suspended
	m.mu.Unlock()
	return s || !m.writer()
}

// awaitWriter waits until this node is the cluster's writer, and reports
// false when ctx ends first. A single instance is at once.
func (m *Manager) awaitWriter(ctx context.Context) bool {
	if m.writer() {
		return true
	}
	slog.Info("containers: this node is not the cluster's writer; projects run on the writer")
	t := time.NewTicker(tickEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-t.C:
			if m.writer() {
				slog.Info("containers: this node is the cluster's writer; starting its projects")
				return true
			}
		}
	}
}

// spawn reconciles one site in its own goroutine, unless one already runs.
// An apply can pull an image for minutes; no other site waits for it.
func (m *Manager) spawn(ctx context.Context, id string, kicked bool) {
	m.mu.Lock()
	if m.busy[id] || m.takes.at[id] {
		m.mu.Unlock()
		if kicked { // try again once the running pass is done
			go func() { time.Sleep(time.Second); m.Kick(id) }()
		}
		return
	}
	m.busy[id] = true
	m.mu.Unlock()
	go func() {
		defer func() {
			m.mu.Lock()
			delete(m.busy, id)
			m.mu.Unlock()
		}()
		m.reconcileID(ctx, id, kicked)
	}()
}

// takenNames are the names a service cannot have on this instance, beside
// Sitebin's own prefix: the Docker Engine's host, the hosts the instance is
// configured with, and Sitebin's own container, for whose name Docker would
// give the project two addresses.
func (m *Manager) takenNames() map[string]bool {
	hosts := []string{m.cfg.DockerHost}
	if m.cfg.Hosts != nil {
		hosts = append(hosts, m.cfg.Hosts()...)
	}
	out := map[string]bool{}
	for _, h := range hosts {
		out[hostOf(h)] = true
	}
	m.mu.Lock()
	out[m.selfName] = true
	m.mu.Unlock()
	delete(out, "")
	return out
}

// hostOf is the host of a URL, a host:port or a host, in lower case; ""
// when there is none.
func hostOf(s string) string {
	if !strings.Contains(s, "://") {
		s = "//" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
}

// warnNames tells the operator which projects keep a service name that a new
// file would be refused for: those that should run, with the file they ran
// with before (see apply). Run asks it once, at the start of this process,
// which in a cluster is also a change of the writer.
func (m *Manager) warnNames() {
	all, err := m.sites.ContainerSites()
	if err != nil {
		return // the full scan reports it
	}
	taken := m.takenNames()
	for _, cs := range all {
		if !wanted(cs) || !ranBefore(cs) {
			continue
		}
		spec, err := Parse(cs.Compose)
		if err != nil {
			continue
		}
		if err := spec.checkNames(taken); err != nil {
			slog.Warn("containers: a project keeps a service name that is refused in a new or changed compose file", "site", cs.ViewID, "owner", cs.Owner, "reason", err)
		}
	}
}

// setup finds Sitebin's own container and where its data directory lives on
// the Docker host. Neither failing stops Sitebin: the mode reports it.
func (m *Manager) setup(ctx context.Context) bool {
	err := m.resolveSetup(ctx)
	m.mu.Lock()
	m.setupErr = err
	m.mu.Unlock()
	if err != nil {
		slog.Warn("containers: runtime not ready", "err", err)
		return false
	}
	slog.Info("containers: runtime ready", "self", m.self, "data", m.mount.describe())
	return true
}

func (m *Manager) resolveSetup(ctx context.Context) error {
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := m.eng.Ping(cctx); err != nil {
		return fmt.Errorf("the Docker Engine does not answer at %s: %v", m.cfg.DockerHost, err)
	}
	// The host's size bounds what a limit may be. Not knowing it only
	// leaves the static bounds.
	if info, err := m.eng.Info(cctx); err == nil {
		m.limits.SetCapacity(info.NCPU, info.MemTotal)
	} else {
		slog.Warn("containers: the Docker Engine did not say how large its host is", "err", err)
	}
	self := selfOrDetect(m.cfg.Self)
	if self == "" {
		return errors.New("Sitebin is not running in a container on this Docker Engine (set SITEBIN_CONTAINERS_SELF)")
	}
	in, err := m.eng.ContainerInspect(cctx, self)
	if err != nil {
		return fmt.Errorf("cannot inspect Sitebin's own container %q: %v", self, err)
	}
	mount, err := parseDataMount(m.cfg.DataMount)
	if err != nil {
		return err
	}
	if mount.kind == "" {
		for _, mt := range in.Mounts {
			if path.Clean(mt.Destination) == path.Clean(m.cfg.DataDir) {
				switch mt.Type {
				case "bind":
					mount = dataMount{kind: "bind", source: mt.Source}
				case "volume":
					mount = dataMount{kind: "volume", source: mt.Name, subpath: volumeSubpath(in, mt.Name, m.cfg.DataDir)}
				}
			}
		}
	}
	if mount.kind == "" {
		return fmt.Errorf("%s is not a bind mount or a named volume of Sitebin's container (set SITEBIN_CONTAINERS_DATA_MOUNT)", m.cfg.DataDir)
	}
	m.mu.Lock()
	m.self, m.selfName, m.mount = in.ID, strings.TrimPrefix(in.Name, "/"), mount
	m.mu.Unlock()
	return nil
}

// selfOrDetect is Sitebin's own container: the one configured
// (SITEBIN_CONTAINERS_SELF), else the one detectSelf finds ("" when none).
func selfOrDetect(configured string) string {
	if configured != "" {
		return configured
	}
	return detectSelf()
}

// detectSelf finds this process's container id: /proc/self/mountinfo names
// it in the path of the /etc/hostname bind; the hostname is Docker's default
// otherwise.
func detectSelf() string {
	if f, err := os.Open("/proc/self/mountinfo"); err == nil {
		defer f.Close()
		re := regexp.MustCompile(`/containers/([0-9a-f]{64})/`)
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			if mm := re.FindStringSubmatch(sc.Text()); mm != nil {
				return mm[1]
			}
		}
	}
	h, _ := os.Hostname()
	return h
}

// dataMount is where Sitebin's data directory lives for Docker.
type dataMount struct {
	kind   string // bind or volume
	source string // host path, or volume name
	// subpath is the folder of the volume that the data directory is
	// (volume-subpath); "" for the volume's root.
	subpath string
}

// volumeSubpath is the folder of the volume name that in mounts at dataDir:
// Docker names only the volume under Mounts, and the folder under
// HostConfig.Mounts. "" for the volume's root.
func volumeSubpath(in Inspect, name, dataDir string) string {
	for _, hm := range in.HostConfig.Mounts {
		if hm.Type == "volume" && hm.Source == name && path.Clean(hm.Target) == path.Clean(dataDir) && hm.VolumeOptions != nil {
			return strings.Trim(path.Clean("/"+hm.VolumeOptions.Subpath), "/")
		}
	}
	return ""
}

func parseDataMount(s string) (dataMount, error) {
	switch {
	case s == "":
		return dataMount{}, nil
	case strings.HasPrefix(s, "volume:") && len(s) > len("volume:"):
		return dataMount{kind: "volume", source: strings.TrimPrefix(s, "volume:")}, nil
	case strings.HasPrefix(s, "/"):
		return dataMount{kind: "bind", source: s}, nil
	}
	return dataMount{}, fmt.Errorf("SITEBIN_CONTAINERS_DATA_MOUNT %q: use an absolute host path or volume:<name>", s)
}

func (d dataMount) describe() string {
	if d.subpath != "" {
		return d.kind + ":" + d.source + "/" + d.subpath
	}
	return d.kind + ":" + d.source
}

// mountFor mounts rel (a path under the data directory) at target.
func (d dataMount) mountFor(rel, target string, ro bool) Mount {
	if d.kind == "volume" {
		if d.subpath != "" {
			rel = d.subpath + "/" + rel
		}
		return Mount{Type: "volume", Source: d.source, Target: target, ReadOnly: ro,
			VolumeOptions: &VolumeOptions{NoCopy: true, Subpath: rel}}
	}
	return Mount{Type: "bind", Source: strings.TrimSuffix(d.source, "/") + "/" + rel, Target: target, ReadOnly: ro}
}

func (m *Manager) siteLock(id string) siteMutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.locks[id]
	if !ok {
		l = make(siteMutex, 1)
		m.locks[id] = l
	}
	return l
}

// ownerLock is an account's lock, held while one of its projects takes its
// place in the plan. A site's lock is taken before it, never after.
func (m *Manager) ownerLock(owner string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.owners[owner]
	if !ok {
		l = new(sync.Mutex)
		m.owners[owner] = l
	}
	return l
}

// ---- reconciling one site ----

// composeHash is what a compose file is recorded by as applied: the start of
// its fileHash. It only says when to apply again, and it stays as short as it
// is: with any other, an update would restart every project.
func composeHash(cs ext.ContainerSite) string { return fileHash(cs)[:16] }

// fileHash is a compose file's whole SHA-256.
func fileHash(cs ext.ContainerSite) string {
	src := cs.Compose
	if cs.ComposeErr != "" {
		src = []byte("error:" + cs.ComposeErr)
	}
	sum := sha256.Sum256(src)
	return hex.EncodeToString(sum[:])
}

// ranBefore reports whether the compose file is the one the project last ran
// with. The whole hash decides, since the file's owner writes it and the
// answer lets it past checkNames. A record from before the whole one was kept
// has the applied hash instead, until the project's next tick or start.
func ranBefore(cs ext.ContainerSite) bool {
	ran := cs.Observed.RanHash
	return ran != "" && (ran == fileHash(cs) || ran == composeHash(cs))
}

func (m *Manager) reconcileID(ctx context.Context, id string, kicked bool) {
	l := m.siteLock(id)
	l.Lock()
	defer l.Unlock()
	if m.halted() {
		return
	}
	cs, err := m.sites.ContainerSite(id)
	if errors.Is(err, ext.ErrSiteGone) {
		m.siteGone(ctx, id)
		return
	}
	if err != nil {
		slog.Error("containers: read site", "site", id, "err", err)
		return
	}
	m.reconcile(ctx, cs, kicked, nil)
}

// reconcile converges one site. present is the site's containers when the
// caller already listed them (the full scan), or nil. The caller holds the
// site lock, which is also what Suspend takes before it stops the site: a
// halted manager changes nothing here, so nothing it records can land over
// Suspend's.
func (m *Manager) reconcile(ctx context.Context, cs ext.ContainerSite, kicked bool, present []ContainerSummary) {
	if m.halted() {
		return
	}
	id := cs.ViewID
	if !cs.Container {
		m.forget(id)
		m.teardownLogged(ctx, id)
		return
	}
	obs := cs.Observed

	if !cs.Enabled || cs.Expired || cs.Locked {
		// A stopped site leaves the tick: nothing about it changes until
		// someone presses Start, which kicks it back in. The full scan still
		// removes anything left of it. A locked site is stopped the same way;
		// its unlock bumps the restart sequence, which is what starts it again.
		m.forget(id)
		msg := ""
		switch {
		case cs.Enabled && cs.Locked:
			msg = "the site is locked by the operator"
		case cs.Enabled && cs.Expired:
			msg = "the site has expired"
		}
		if obs.Status != store.ContainerStopped || obs.Message != msg || len(present) > 0 {
			m.teardownLogged(ctx, id)
			obs.Services = stateless(m.upToDate(id, obs), "")
			obs.Status, obs.Message = store.ContainerStopped, msg
			m.report(id, obs)
		}
		return
	}
	m.mu.Lock()
	m.known[id] = true
	m.mu.Unlock()

	hash := composeHash(cs)
	if runs(obs) && m.dumpsWait(id) {
		// The state came back with the files, or an apply did not end: the
		// project does not run on them yet.
		obs.AppliedHash, cs.Observed.AppliedHash = "", ""
	}
	if obs.AppliedHash == hash && obs.AppliedSeq == cs.RestartSeq {
		switch {
		case obs.Status != store.ContainerRunning:
			// Refused, or held off: nothing of it may run.
			if len(present) > 0 {
				m.teardownLogged(ctx, id)
			}
		case present != nil:
			m.refresh(ctx, cs, present)
		case obs.RanHash == hash:
			// An older record: it runs unchanged, so this is the file.
			obs.RanHash = fileHash(cs)
			m.report(id, obs)
		case m.claimRenewal(id):
			m.renew(ctx, cs)
			m.renewed()
		case m.limitsStale(cs):
			// Limits are not part of what a project is re-applied on: a
			// running one is updated in place, on the tick.
			m.mu.Lock()
			wait := !kicked && m.now().Before(m.retryAt[id])
			m.mu.Unlock()
			if !wait {
				m.updateLimits(ctx, cs)
			}
		}
		return
	}
	m.mu.Lock()
	wait := !kicked && m.now().Before(m.retryAt[id])
	m.mu.Unlock()
	if wait {
		return
	}
	m.apply(ctx, cs, hash)
}

// beginApply admits one apply of the site: on the cluster's writer only,
// and never while suspended. Refused, nothing starts and nothing is
// recorded, so no back-off is left behind either. Its context ends after
// limit, or when Stop or Suspend cancels it; done ends it. Every
// apply runs under its site's lock, which keeps a site to one apply at a
// time and is what Suspend waits for. The check and the registration are
// one hold of m.mu, as Suspend's flag and its reading of the running
// applies are: an apply is either one Suspend knows of, or refused.
func (m *Manager) beginApply(ctx context.Context, id string, limit time.Duration) (context.Context, func(), bool) {
	writer := m.writer()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.suspended || !writer {
		return nil, nil, false
	}
	actx, cancel := context.WithTimeout(ctx, limit)
	m.cancels[id] = cancel
	return actx, func() {
		cancel()
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.cancels, id)
	}, true
}

func (m *Manager) forget(id string) {
	m.mu.Lock()
	delete(m.known, id)
	delete(m.retryAt, id)
	delete(m.updateErr, id)
	delete(m.renewals, id)
	m.mu.Unlock()
}

// report records a site's observed state. It has no checkpoints: one is true
// of a database from its orderly stop to its next start (reportSuspended). Its
// error is logged; only a change of the writer has to know it.
func (m *Manager) report(id string, st ext.ContainerState) error {
	st.Services = withoutCheckpoints(st.Services)
	return m.record(id, st)
}

func (m *Manager) record(id string, st ext.ContainerState) error {
	if st.RanHash == "" && !st.AppliedAt.IsZero() {
		// A record that says a project ran, but not with which file, is an
		// older one, and the core takes its applied hash for that file
		// (store.ContainerMeta.RanWith). Nothing recorded now may be read so:
		// the applied hash is also a refused file's. That it ran stays known:
		// what a restore and a cluster do with its databases depends on it.
		st.RanHash = store.RanUnknown
	}
	if err := m.sites.SetContainerState(id, m.toRecord(id, st)); err != nil && !errors.Is(err, ext.ErrSiteGone) {
		slog.Error("containers: record state", "site", id, "err", err)
		return fmt.Errorf("its state could not be recorded: %w", err)
	}
	return nil
}

// stateless copies services with State set to s.
func stateless(in []ext.ContainerService, s string) []ext.ContainerService {
	out := slices.Clone(in)
	for i := range out {
		out[i].State = s
	}
	return out
}

// withoutCheckpoints copies services without their checkpoints.
func withoutCheckpoints(in []ext.ContainerService) []ext.ContainerService {
	out := slices.Clone(in)
	for i := range out {
		out[i].Checkpoint = ""
	}
	return out
}

// apply (re)starts a project from its compose file.
//
// A failure the customer must fix — the file, the plan — is PERMANENT: it is
// recorded against this file and restart sequence, and not retried until
// one of them changes. Anything else — Docker, the plan lookup — is
// transient and retried after a pause.
//
// A project whose files a restore brought back starts once its databases are
// rebuilt from their dumps (restoreDatabases), never before.
//
// Every apply asks beginApply first, whoever calls it: only the cluster's
// writer starts a project, and none starts while suspended. Then it asks
// mayStart: none starts on a database that is not known to be complete here.
func (m *Manager) apply(ctx context.Context, cs ext.ContainerSite, hash string) {
	dumps, noted, derr := m.waitingDumps(cs.ViewID)
	ctx, done, ok := m.beginApply(ctx, cs.ViewID, applyTimeout+time.Duration(len(dumps))*importTimeout)
	if !ok {
		return
	}
	defer done()
	id := cs.ViewID
	cs.Observed.Services = m.upToDate(id, cs.Observed)
	obs := cs.Observed
	fail := func(msg string, permanent bool) {
		// The services stay as they were last recorded, with what ran in this
		// attempt: they are the only word of what the project keeps in which
		// folder, which a compose file that is broken or gone no longer says.
		st := ext.ContainerState{Status: store.ContainerError, Message: msg, Services: stateless(obs.Services, ""), AppliedHash: obs.AppliedHash, AppliedSeq: obs.AppliedSeq, AppliedAt: obs.AppliedAt, RanHash: obs.RanHash}
		if permanent {
			st.AppliedHash, st.AppliedSeq = hash, cs.RestartSeq
		} else {
			m.mu.Lock()
			m.retryAt[id] = m.now().Add(retryAfter)
			m.mu.Unlock()
		}
		m.report(id, st)
		slog.Info("containers: not started", "site", id, "owner", cs.Owner, "permanent", permanent, "reason", msg)
	}
	if ok, why, err := m.mayStart(cs); err != nil {
		slog.Error("containers: look at what this node has of a project's databases", "site", id, "err", err)
		fail("what this node has of the project's databases could not be read just now; retrying", false)
		return
	} else if !ok {
		m.holdStart(cs, why)
		return
	}
	m.mu.Lock()
	serr := m.setupErr
	m.mu.Unlock()
	if serr != nil {
		fail("containers are unavailable on this instance right now: "+serr.Error(), false)
		return
	}
	if derr != nil {
		slog.Error("containers: read the dumps a restore brought back", "site", id, "err", derr)
		fail("the backup's copies of its databases could not be read just now; retrying", false)
		return
	}
	// refuse ends a project over its file, unless its data would be lost.
	refuse := func(msg string) {
		only, err := m.dataOnlyInDocker(ctx, id)
		if err != nil {
			fail("the project's containers could not be looked at just now; retrying", false)
			return
		}
		if only {
			obs.Status, obs.Message = store.ContainerRunning, msg+". "+saveFirst
			obs.AppliedHash, obs.AppliedSeq = hash, cs.RestartSeq
			m.report(id, obs)
			return
		}
		m.teardownLogged(ctx, id)
		fail(msg, true)
	}
	if cs.ComposeErr != "" {
		refuse(cs.ComposeErr)
		return
	}
	spec, err := Parse(cs.Compose)
	if err == nil && !ranBefore(cs) {
		// Only a new or changed file is asked for its names. One that has run
		// starts again whatever is reserved since: its owner changed nothing,
		// and a change of the cluster's writer starts every project.
		err = spec.checkNames(m.takenNames())
	}
	if err == nil {
		err = spec.checkDataPaths()
	}
	if err != nil {
		refuse(err.Error())
		return
	}
	// The site's addresses follow the file as soon as it parses — before the
	// plan check, so a project the plan refuses still shows them. A file that
	// does not parse changes none of them.
	if err := m.sites.SyncContainerEndpoints(id, spec.Endpoints()); err != nil {
		slog.Error("containers: sync endpoints", "site", id, "err", err)
	}
	limit, err := m.capFor(cs.Owner)
	if err != nil {
		fail("your plan could not be checked just now; retrying", false)
		return
	}
	// A project over its storage would write on until the next measurement,
	// after every start again.
	hasRoom := func() bool {
		capped := m.keptCaps(cs)
		if !storageCapped(capped) {
			return true
		}
		info, ok := m.sites.Info(id)
		if !ok {
			fail("the project's storage could not be measured just now; retrying", false)
			return false
		}
		over := overStorage(capped, info)
		if over != "" {
			m.teardownLogged(ctx, id)
			fail(over+", so it was not started; free some space and press Start", true)
		}
		return over == ""
	}
	if !hasRoom() {
		return
	}

	limits := map[string]ext.ContainerLimits{}
	for _, sv := range spec.Services {
		limits[sv.Name] = m.limits.For(cs.Limits, sv.Name)
	}
	services := describe(spec, limits)
	keepReasons(services, cs)
	if err := m.findGaps(ctx, cs, spec); err != nil {
		if ctx.Err() != nil {
			return // as below; nothing was touched yet
		}
		slog.Error("containers: look at the databases before a start", "site", id, "owner", cs.Owner, "err", err)
		fail("could not start: "+err.Error(), false)
		return
	}
	// Counting the account's other projects and recording whether this one is
	// one of them is one step. So projects started at once each see the others,
	// and none that was refused: the core records a start before it is looked at.
	starting := ext.ContainerState{Status: store.ContainerStarting, Message: restoreMessage(dumps), AppliedHash: obs.AppliedHash, AppliedSeq: obs.AppliedSeq, AppliedAt: obs.AppliedAt, RanHash: obs.RanHash, Services: stateless(services, "created")}
	account := m.ownerLock(cs.Owner)
	account.Lock()
	others, err := m.usedByOthers(cs.Owner, id)
	fits := others+len(spec.Services) <= limit
	switch {
	case err == nil && !fits:
		fail(capMessage(limit, len(spec.Services), others), true)
	case err == nil:
		m.report(id, starting)
	}
	account.Unlock()
	switch {
	case err != nil:
		fail("could not count your other projects; retrying", false)
		return
	case !fits:
		m.teardownLogged(ctx, id)
		return
	}
	if len(dumps) > 0 {
		// A rebuilt database moves in among the files, and what the file system
		// keeps may still be the limit of an earlier plan.
		m.setQuota(ctx, id, false)
	}
	given, err := m.restoreDatabases(ctx, cs, spec, limits, dumps)
	var held heldBack
	if errors.As(err, &held) {
		m.holdStart(cs, string(held))
		return
	}
	if errors.Is(err, store.ErrTooLarge) {
		slog.Warn("containers: a rebuilt database does not fit", "site", id, "owner", cs.Owner, "err", err)
		m.teardownLogged(ctx, id)
		fail("a restored database does not fit into the project's storage, so it was not started; free some space and press Start", true)
		return
	}
	due := notesFor(noted, obs.AppliedAt)
	missing, said := m.missingChanges(id, spec)
	notes := slices.Concat(due, given, missing)
	var did attempt
	if err == nil {
		if len(dumps) > 0 && !hasRoom() {
			return // a rebuilt database is larger than the copied one was
		}
		if m.setQuota(ctx, id, true) != nil {
			m.teardownLogged(ctx, id)
			fail("the project's files cannot all be counted, so it was not started: its folders are nested too deep or hold far too many entries; delete some and press Start", true)
			return
		}
		if starting.Message != "" {
			starting.Message = ""
			m.report(id, starting)
		}
		err = m.deploy(ctx, id, spec, limits, services, m.confined(cs), &did)
	}
	if err != nil {
		m.teardownLogged(context.Background(), id)
		if ctx.Err() != nil || errors.Is(err, errUnwanted) {
			return // stopped or superseded while starting; Stop records the state
		}
		slog.Error("containers: deploy", "site", id, "owner", cs.Owner, "err", err)
		obs.Services = m.afterFailure(id, obs.Services, services, did)
		fail("could not start: "+err.Error(), false)
		return
	}
	m.report(id, ext.ContainerState{
		Status:      store.ContainerRunning,
		Message:     strings.Join(notes, "; "),
		AppliedHash: hash, AppliedSeq: cs.RestartSeq, AppliedAt: m.now().UTC(), RanHash: fileHash(cs),
		Services: stateless(services, "running"),
	})
	for _, note := range due {
		// A dump that was given up just now is in the log already.
		slog.Warn("containers: a restored database runs on the copied files", "site", id, "owner", cs.Owner, "note", note)
	}
	said()
	if len(noted)+len(given) > 0 {
		// The state says them now. Should they stay, the next start finds
		// them older than this one (notesFor).
		if err := m.restores().ForgetDatabaseNotes(id); err != nil {
			slog.Warn("containers: the notes on a restored project's databases stay", "site", id, "err", err)
		}
	}
	m.mu.Lock()
	delete(m.retryAt, id)
	delete(m.updateErr, id)
	delete(m.renewals, id)
	m.mu.Unlock()
	slog.Info("containers: started", "site", id, "owner", cs.Owner, "services", len(spec.Services))
}

// attempt is what a start of a project did with its services' containers.
type attempt struct {
	// ran are the services whose container it was about to start: they may
	// have written into their folders from then on.
	ran []string
	// refused is the one of them that the Engine said it did not start.
	refused string
}

// withRan is before with the services of tried that ran: each takes the place
// of the one with its name, and a new one comes after them.
func withRan(before, tried []ext.ContainerService, ran []string) []ext.ContainerService {
	out := slices.Clone(before)
	for _, s := range tried {
		if !slices.Contains(ran, s.Name) {
			continue
		}
		if i := slices.IndexFunc(out, func(o ext.ContainerService) bool { return o.Name == s.Name }); i >= 0 {
			out[i] = s
		} else {
			out = append(out, s)
		}
	}
	return out
}

func capMessage(limit, need, others int) string {
	if limit <= 0 {
		return "your plan does not include containers"
	}
	return fmt.Sprintf("your plan allows %d container(s) across all your projects; this project needs %d and your other projects use %d", limit, need, others)
}

// usedByOthers counts the services the owner runs in OTHER projects.
func (m *Manager) usedByOthers(owner, except string) (int, error) {
	all, err := m.sites.ContainerSites()
	if err != nil {
		return 0, err
	}
	n := 0
	for _, s := range all {
		if s.ViewID != except && s.Owner == owner && counts(s) {
			n += len(s.Observed.Services)
		}
	}
	return n, nil
}

// ServicesOfErr is how many services owner runs across all of their
// projects: the figure the plan cap counts. A caller that ENFORCES a cap
// uses this one, because an unknown count must not read as zero.
func (m *Manager) ServicesOfErr(owner string) (int, error) { return m.usedByOthers(owner, "") }

// ServicesOf is ServicesOfErr for a display-only count: on an error it
// answers 0 and logs. A caller enforcing a cap must not rely on it.
func (m *Manager) ServicesOf(owner string) int {
	n, err := m.ServicesOfErr(owner)
	if err != nil {
		slog.Warn("containers: could not count an owner's services", "err", err)
		return 0
	}
	return n
}

// counts reports whether a site's services count against its owner's cap.
func counts(s ext.ContainerSite) bool { return wanted(s) && runs(s.Observed) }

// Counts reports whether a site's services count against its owner's cap: the
// rule ServicesOfErr applies, for a caller adding the services of sites that
// are about to change hands.
func Counts(s ext.ContainerSite) bool { return counts(s) }

// describe is the spec as the core records it, with the limits each
// service's container is created with. Where each is reached (Host) is
// deploy's to say, which chooses the project's network.
func describe(spec *Spec, limits map[string]ext.ContainerLimits) []ext.ContainerService {
	out := make([]ext.ContainerService, 0, len(spec.Services))
	for _, sv := range spec.Services {
		d := ext.ContainerService{Name: sv.Name, Image: sv.Image.Name, Egress: sv.Egress, Ports: sv.Ports, Limits: limits[sv.Name]}
		for _, v := range sv.Volumes {
			d.Volumes = append(d.Volumes, v.String())
		}
		out = append(out, d)
	}
	return out
}

// deploy replaces the project's containers with ones built from spec, each
// with its service's limits, and writes into services where each is reached,
// and into did what it did.
func (m *Manager) deploy(ctx context.Context, id string, spec *Spec, limits map[string]ext.ContainerLimits, services []ext.ContainerService, confined bool, did *attempt) error {
	if err := m.pullImages(ctx, spec); err != nil {
		return err
	}
	if err := m.endContainers(ctx, id); err != nil {
		return err
	}
	labels := m.objectLabels(id)
	net, err := m.siteNetName(ctx, id, networkName(id))
	if err != nil {
		return err
	}
	for i, sv := range services {
		services[i].Host = serviceHost(id, sv.Name, net)
	}
	if err := m.ensureNetwork(ctx, id, net, true, labels, nil); err != nil {
		return err
	}
	egressNet, err := m.siteNetName(ctx, id, egressName(id))
	if err != nil {
		return err
	}
	egress := slices.ContainsFunc(spec.Services, func(s Service) bool { return s.Egress })
	if egress {
		// No inter-container traffic on it: services talk over the internal
		// network, and this one exists only to reach out.
		if err := m.ensureNetwork(ctx, id, egressNet, false, labels, map[string]string{
			"com.docker.network.bridge.enable_icc": "false",
			"com.docker.network.bridge.name":       egressBridgeOf(id, egressNet),
		}); err != nil {
			return err
		}
	} else if err := m.removeNetwork(ctx, id, egressNet); err != nil {
		return err
	}
	m.mu.Lock()
	self, mount := m.self, m.mount
	m.mu.Unlock()
	if err := m.eng.NetworkConnect(ctx, net, self, ""); err != nil {
		return fmt.Errorf("attach Sitebin to the project network: %w", err)
	}
	for i, sv := range spec.Services {
		body, err := m.createBody(ctx, id, sv, mount, limits[sv.Name], net)
		if err != nil {
			return err
		}
		if confined {
			if err := confine(&body); err != nil {
				return err
			}
		}
		err = m.startOnNode(ctx, id, spec, sv, mount, body, &services[i], func(body CreateBody, before func()) error {
			asked := false
			err := m.startService(ctx, id, sv, body, egressNet, func() {
				asked = true
				did.ran = append(did.ran, sv.Name)
				before()
			})
			// Without an answer of the Engine's it may run all the same. The
			// Engine refuses with 500 or 4xx; 502 to 504 are a proxy's before it,
			// which got no answer either.
			did.refused = ""
			if said := new(engineError); asked && errors.As(err, &said) && (said.Status == http.StatusInternalServerError || said.Status/100 == 4) {
				did.refused = sv.Name
			}
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// startService creates one service's container from body and starts it, right
// after it called before.
func (m *Manager) startService(ctx context.Context, id string, sv Service, body CreateBody, egressNet string, before func()) error {
	cid, err := m.eng.ContainerCreate(ctx, containerName(id, sv.Name), body)
	if err != nil {
		return fmt.Errorf("service %s: %w", sv.Name, err)
	}
	if sv.Egress {
		if err := m.eng.NetworkConnect(ctx, egressNet, cid, egressIf); err != nil {
			return fmt.Errorf("service %s: %w", sv.Name, err)
		}
	}
	before()
	if err := m.eng.ContainerStart(ctx, cid); err != nil {
		return fmt.Errorf("service %s: %w", sv.Name, err)
	}
	return nil
}

// pullImages pulls what the Engine lacks of the project's images.
func (m *Manager) pullImages(ctx context.Context, spec *Spec) error {
	for _, img := range uniqueImages(spec) {
		ok, err := m.eng.ImageExists(ctx, img.Ref())
		if err != nil {
			return err
		}
		if !ok {
			slog.Info("containers: pulling", "image", img.Display)
			if err := m.eng.Pull(ctx, img.Repo, img.Digest); err != nil {
				return err
			}
		}
	}
	return nil
}

func uniqueImages(spec *Spec) []Image {
	var out []Image
	for _, sv := range spec.Services {
		if !slices.ContainsFunc(out, func(i Image) bool { return i.Name == sv.Image.Name }) {
			out = append(out, sv.Image)
		}
	}
	return out
}

// siteNetName is this node's name for the site's network called name
// (networkName or egressName). A single instance's is name, with no
// question asked. A cluster node keeps name while it is free or its own,
// also a network from before the cluster (no node label), so a running
// project keeps its network. Once another node holds it, or anything that
// is not Sitebin's, the node uses its own name (nodeNetName), and keeps that
// one while it has it: a network another node holds on a shared Docker
// Engine is never joined.
func (m *Manager) siteNetName(ctx context.Context, id, name string) (string, error) {
	if m.cfg.Node == "" {
		return name, nil
	}
	nets, err := m.eng.NetworkList(ctx, labelManaged+"=true", labelSite+"="+id)
	if err != nil {
		return "", err
	}
	own, held := nodeNetName(name, m.cfg.Node), false
	for _, n := range nets {
		if n.Labels[labelSite] != id || !m.own(n.Labels) {
			continue
		}
		switch n.Name {
		case own:
			return own, nil
		case name:
			held = true
		}
	}
	if held {
		return name, nil
	}
	taken, err := m.eng.NetworkExists(ctx, name)
	if err != nil {
		return "", err
	}
	if taken {
		return own, nil
	}
	return name, nil
}

// ensureNetwork creates the site's network called name, or takes the one of
// that name there is. A single instance takes it whoever made it, as ever.
// A cluster node takes only its own: one another node created since
// siteNetName chose the name is an error, which the apply retries.
func (m *Manager) ensureNetwork(ctx context.Context, id, name string, internal bool, labels, options map[string]string) error {
	ok, err := m.eng.NetworkExists(ctx, name)
	if err != nil {
		return err
	}
	if !ok {
		return m.eng.NetworkCreate(ctx, name, internal, labels, options)
	}
	if m.cfg.Node == "" {
		return nil
	}
	own, err := m.siteNetworks(ctx, id)
	if err != nil {
		return err
	}
	if !slices.Contains(own, name) {
		return fmt.Errorf("network %s is another node's or not Sitebin's", name)
	}
	return nil
}

// createBody is one service's container: Sitebin's uid, no capabilities, no
// privilege escalation, a read-only root with bounded scratch space, the
// limits it was given (lim), capped logs, and no published port. It runs on
// the project network net.
func (m *Manager) createBody(ctx context.Context, id string, sv Service, mount dataMount, lim ext.ContainerLimits, net string) (CreateBody, error) {
	img := sv.Image
	var mounts []Mount
	files := "" // the site's files, below the data directory
	for _, v := range sv.Volumes {
		rel, err := m.sites.PrepareVolume(id, v.Folder)
		if err != nil {
			return CreateBody{}, fmt.Errorf("service %s: volume %s: %w", sv.Name, v.Folder, err)
		}
		files = path.Dir(rel)
		mounts = append(mounts, mount.mountFor(rel, v.Target, v.ReadOnly))
	}
	tmpfs := map[string]string{}
	for p, o := range img.Tmpfs {
		tmpfs[p] = o
	}
	for _, p := range img.DataPaths {
		tmpfs[p] = img.DataTmpfs // unless a folder is mounted at p itself
	}
	for _, v := range sv.Volumes {
		delete(tmpfs, v.Target) // a folder mounted over a scratch path wins
	}

	asked, failed := false, []error(nil)
	for _, p := range mountPoints(sv.Volumes, tmpfs, workingDir(sv)) {
		err := m.sites.PrepareMountPoint(id, p.volume, p.sub)
		if errors.Is(err, store.ErrReadOnly) && !asked {
			// Root's folder, which the Engine made for an earlier start.
			asked = true
			if err = m.reclaim(ctx, id, files); err == nil {
				err = m.sites.PrepareMountPoint(id, p.volume, p.sub)
			}
		}
		if err != nil {
			failed = append(failed, err)
		}
	}
	if len(failed) > 0 {
		// The Engine finds its own way, through a link of the project's say,
		// or says why it cannot. The folders' names are the customer's and
		// have no place in the log.
		slog.Warn("containers: could not make every mount point in a volume; the Engine makes them, as root",
			"site", id, "service", sv.Name, "mount_points", len(failed), "err", store.Kinds(errors.Join(failed...)))
	}

	keys := make([]string, 0, len(img.Env))
	for k := range img.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	env := make([]string, 0, len(keys)+len(sv.Env))
	for _, k := range keys {
		env = append(env, k+"="+img.Env[k])
	}
	env = append(env, sv.Env...) // the service's own values come last and win

	cmd := sv.Command
	if len(cmd) == 0 {
		cmd = img.Cmd
	}
	labels := m.objectLabels(id)
	labels[labelService] = sv.Name
	labels[labelVolumes] = "checked"
	hc := hostConfig(lim, m.cfg.Runtime, mounts, tmpfs)
	hc.RestartPolicy = RestartPolicy{Name: "unless-stopped"}
	hc.NetworkMode = net
	return CreateBody{
		Image:      img.Ref(),
		Hostname:   sv.Name,
		User:       fmt.Sprintf("%d:%d", m.uid, m.gid),
		Env:        env,
		Cmd:        cmd,
		WorkingDir: workingDir(sv),
		Labels:     labels,
		HostConfig: hc,
		NetworkingConfig: &NetworkingConfig{EndpointsConfig: map[string]EndpointConfig{
			net: {Aliases: []string{sv.Name}},
		}},
	}, nil
}

// mountPoint is a folder in a volume that has to be there for the container to
// start: sub (a slash path) in the volume's folder.
type mountPoint struct{ volume, sub string }

// mountPoints are the folders the Engine would make, as root, in the service's
// volumes: where another volume or a scratch mount lies inside one, and the
// working directory. What lies in a scratch mount needs none.
func mountPoints(volumes []Volume, tmpfs map[string]string, wd string) []mountPoint {
	targets := []string{wd}
	for p := range tmpfs {
		targets = append(targets, p)
	}
	for _, v := range volumes {
		targets = append(targets, v.Target)
	}
	sort.Strings(targets) // an outer one before what lies in it
	inside := func(p, target string) bool { return strings.HasPrefix(p, target+"/") }
	var out []mountPoint
	for _, p := range slices.Compact(targets) {
		in := Volume{} // the innermost mount p lies in
		for _, v := range volumes {
			if inside(p, v.Target) && len(v.Target) > len(in.Target) {
				in = v
			}
		}
		for t := range tmpfs {
			if inside(p, t) && len(t) > len(in.Target) {
				in = Volume{Target: t}
			}
		}
		if in.Folder != "" {
			out = append(out, mountPoint{in.Folder, strings.TrimPrefix(p, in.Target+"/")})
		}
	}
	return out
}

// siteContainers are the site's containers that are this node's.
func (m *Manager) siteContainers(ctx context.Context, id string) ([]ContainerSummary, error) {
	list, err := m.eng.ContainerList(ctx, labelManaged+"=true", labelSite+"="+id)
	return slices.DeleteFunc(list, func(c ContainerSummary) bool { return c.Labels[labelSite] != id || !m.own(c.Labels) }), err
}

// endContainers stops the site's containers (stopContainers) and removes them.
func (m *Manager) endContainers(ctx context.Context, id string) error {
	list, err := m.siteContainers(ctx, id)
	if err != nil {
		return err
	}
	m.stopContainers(ctx, id, list)
	return m.removeContainers(ctx, id)
}

// stopContainers stops the running ones of a project's containers, one after
// another: the databases last, and with time to write out what they hold. One
// that does not stop is removed by force. So is one that is none of the
// project's services, like a rebuild that was cancelled: it holds nothing.
func (m *Manager) stopContainers(ctx context.Context, id string, list []ContainerSummary) {
	// The container says what it is: the project's file may be another by now,
	// or not to be read.
	database := map[string]bool{}
	list = slices.DeleteFunc(slices.Clone(list), func(c ContainerSummary) bool { return c.Labels[labelService] == "" })
	for _, c := range list {
		in, err := m.eng.ContainerInspect(ctx, c.ID)
		img, _ := imageOf(in.Config.Image)
		database[c.ID] = err != nil || img.DataDir != ""
	}
	sort.SliceStable(list, func(i, j int) bool { return !database[list[i].ID] && database[list[j].ID] })
	for _, c := range list {
		if !alive(c) {
			continue
		}
		grace := appGrace
		if database[c.ID] {
			grace = dbGrace
		}
		service := c.Labels[labelService]
		if err := m.eng.ContainerStop(ctx, c.ID, grace); err != nil {
			if ctx.Err() == nil {
				slog.Warn("containers: stop", "site", id, "service", service, "err", err)
			}
			continue
		}
		if in, err := m.eng.ContainerInspect(ctx, c.ID); err == nil && database[c.ID] && in.State.ExitCode == killed {
			slog.Warn("containers: a database did not end in its time and was killed", "site", id, "service", service, "after", grace)
		}
	}
}

// killed is the exit code of a container that the Engine killed.
const killed = 128 + 9

// workingDir is where a service's command starts: its own choice, or the
// first folder it mounts.
func workingDir(sv Service) string {
	switch {
	case sv.WorkingDir != "":
		return sv.WorkingDir
	case len(sv.Volumes) > 0:
		return sv.Volumes[0].Target
	}
	return "/tmp"
}

// hostConfig is what holds every container that runs a customer's settings:
// no capabilities, no privilege escalation, a read-only root, its limits and
// capped logs. The caller adds the network and whether it starts again.
func hostConfig(lim ext.ContainerLimits, runtime string, mounts []Mount, tmpfs map[string]string) HostConfig {
	res := resources(lim)
	return HostConfig{
		Memory:         res.Memory,
		MemorySwap:     res.MemorySwap,
		NanoCpus:       res.NanoCpus,
		PidsLimit:      res.PidsLimit,
		CapDrop:        []string{"ALL"},
		SecurityOpt:    []string{"no-new-privileges:true"},
		ReadonlyRootfs: true,
		Tmpfs:          tmpfs,
		Mounts:         mounts,
		LogConfig:      LogConfig{Type: "json-file", Config: map[string]string{"max-size": "10m", "max-file": "2"}},
		Runtime:        runtime,
		Init:           true,
	}
}

// removeContainers removes the site's containers: this node's, never another
// node's. What is removed is decided here from the labels, not left to the
// Engine's filter alone.
func (m *Manager) removeContainers(ctx context.Context, id string) error {
	list, err := m.siteContainers(ctx, id)
	if err != nil {
		return err
	}
	var errs []error
	for _, c := range list {
		if err := removeContainer(ctx, m.eng, c, func() bool { return m.siteDeleted(id) }); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// siteNetworks are the site's networks this node may remove. On a single
// instance they are its two names, as ever, and the Engine answers whether
// they exist. In a cluster they are the site's networks that are this
// node's: another node's network of the same name is never removed.
func (m *Manager) siteNetworks(ctx context.Context, id string) ([]string, error) {
	if m.cfg.Node == "" {
		return []string{networkName(id), egressName(id)}, nil
	}
	nets, err := m.eng.NetworkList(ctx, labelManaged+"=true", labelSite+"="+id)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, n := range nets {
		if n.Labels[labelSite] == id && m.own(n.Labels) {
			out = append(out, n.Name)
		}
	}
	sort.Strings(out)
	return out, nil
}

// removeNetwork removes one of the site's networks, if it is this node's.
func (m *Manager) removeNetwork(ctx context.Context, id, name string) error {
	if m.cfg.Node != "" {
		nets, err := m.siteNetworks(ctx, id)
		if err != nil {
			return err
		}
		if !slices.Contains(nets, name) {
			return nil
		}
	}
	return m.eng.NetworkRemove(ctx, name)
}

// teardown removes everything of the site's that is this node's:
// containers, Sitebin's attachment, networks. The site's files are never
// touched.
func (m *Manager) teardown(ctx context.Context, id string) error {
	if list, err := m.siteContainers(ctx, id); err == nil {
		m.stopContainers(ctx, id, list)
	}
	if err := m.removeContainers(ctx, id); err != nil {
		return err
	}
	return m.removeNetworks(ctx, id)
}

// removeNetworks detaches Sitebin from the site's networks that are this
// node's and removes them.
func (m *Manager) removeNetworks(ctx context.Context, id string) error {
	nets, err := m.siteNetworks(ctx, id)
	if err != nil {
		return err
	}
	m.mu.Lock()
	self := m.self
	m.mu.Unlock()
	var errs []error
	for _, n := range nets {
		if self != "" {
			if err := m.eng.NetworkDisconnect(ctx, n, self); err != nil {
				errs = append(errs, err)
			}
		}
		if err := m.eng.NetworkRemove(ctx, n); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (m *Manager) teardownLogged(ctx context.Context, id string) {
	if err := m.teardown(ctx, id); err != nil {
		slog.Error("containers: tear down", "site", id, "err", err)
	}
}

// refresh keeps a running project honest: Sitebin attached to its network
// (a redeploy creates a Sitebin container that is on none), each service's
// address and Docker state recorded, and a project whose containers vanished
// re-applied.
func (m *Manager) refresh(ctx context.Context, cs ext.ContainerSite, present []ContainerSummary) {
	id := cs.ViewID
	// A helper that ran while the scan listed them is no service of the
	// project, and says nothing about its containers.
	present = slices.DeleteFunc(slices.Clone(present), func(c ContainerSummary) bool { return c.Labels[labelService] == "" })
	state := map[string]string{}
	for _, c := range present {
		state[c.Labels[labelService]] = c.State
	}
	obs := cs.Observed
	for _, sv := range obs.Services {
		if _, ok := state[sv.Name]; !ok {
			slog.Warn("containers: a service's container is gone, starting the project again", "site", id, "service", sv.Name)
			obs.AppliedHash = ""
			cs.Observed = obs
			m.apply(ctx, cs, composeHash(cs))
			return
		}
	}
	if beforeVolumes(cs, present) || m.beforeConfined(cs, present) {
		m.queueRenewal(id, false)
	}
	m.mu.Lock()
	self := m.self
	m.mu.Unlock()
	changed := false
	net, err := m.siteNetName(ctx, id, networkName(id))
	if err == nil {
		// A project from before a service's address named its network gets
		// it here, without a restart.
		for i, sv := range obs.Services {
			if h := serviceHost(id, sv.Name, net); h != sv.Host {
				obs.Services[i].Host = h
				changed = true
			}
		}
		err = m.eng.NetworkConnect(ctx, net, self, "")
	}
	if err != nil {
		slog.Error("containers: re-attach Sitebin", "site", id, "err", err)
	}
	for i, sv := range obs.Services {
		if s := state[sv.Name]; s != sv.State {
			obs.Services[i].State = s
			changed = true
		}
	}
	now := m.upToDate(id, obs)
	for i, sv := range obs.Services {
		changed = changed || now[i].Unbroken != sv.Unbroken || now[i].NoReplica != sv.NoReplica
	}
	obs.Services = now
	if notes, known := m.databaseNotes(cs); known && !slices.Equal(notes, obs.Notes) {
		obs.Notes = notes
		changed = true
	}
	if changed {
		m.report(id, obs)
	}
}

// resources is l as the Engine takes it: no swap, as at creation.
func resources(l ext.ContainerLimits) Resources {
	mem := int64(l.MemoryMB) << 20
	return Resources{Memory: mem, MemorySwap: mem, NanoCpus: int64(math.Round(l.CPUs * 1e9)), PidsLimit: int64(l.Pids)}
}

// limitsStale reports whether a service of a running project has limits
// other than the ones it should have, or none recorded (a container created
// before they were). While the saved defaults are unknown nothing is stale:
// an error must not change what customers' containers run with.
func (m *Manager) limitsStale(cs ext.ContainerSite) bool {
	if !m.limits.Known() {
		return false
	}
	for _, sv := range cs.Observed.Services {
		if sv.Limits != m.limits.For(cs.Limits, sv.Name) {
			return true
		}
	}
	return false
}

// updateLimits changes the limits of a running project's containers in
// place: the app is not restarted. A failure leaves the project running and
// is retried after a pause; a container that is gone starts the project
// again, as the full scan's refresh does.
func (m *Manager) updateLimits(ctx context.Context, cs ext.ContainerSite) {
	id := cs.ViewID
	obs := cs.Observed
	obs.Services = slices.Clone(obs.Services)
	for i, sv := range obs.Services {
		want := m.limits.For(cs.Limits, sv.Name)
		if sv.Limits == want {
			continue
		}
		err := m.eng.ContainerUpdate(ctx, containerName(id, sv.Name), resources(want))
		if errors.Is(err, errNotFound) {
			slog.Warn("containers: a service's container is gone, starting the project again", "site", id, "service", sv.Name)
			again := cs
			again.Observed.AppliedHash = ""
			m.apply(ctx, again, composeHash(cs))
			return
		}
		if err != nil {
			m.mu.Lock()
			m.updateErr[id] = fmt.Sprintf("could not change the limits of %s: %v", sv.Name, err)
			m.retryAt[id] = m.now().Add(retryAfter)
			m.mu.Unlock()
			slog.Error("containers: change limits", "site", id, "service", sv.Name, "err", err)
			m.report(id, obs) // the services already changed are recorded
			return
		}
		obs.Services[i].Limits = want
		slog.Info("containers: limits changed", "site", id, "service", sv.Name,
			"memory_mb", want.MemoryMB, "cpus", want.CPUs, "pids", want.Pids)
	}
	m.mu.Lock()
	delete(m.updateErr, id)
	delete(m.retryAt, id)
	m.mu.Unlock()
	m.report(id, obs)
}

// fullScan reconciles every container site, removes what belongs to no
// running site, holds each owner to their plan, and now and then measures
// running sites against their storage cap. It sees this node's objects
// only: another node's are neither removed nor counted.
func (m *Manager) fullScan(ctx context.Context) {
	if m.halted() {
		return
	}
	all, err := m.sites.ContainerSites()
	if err != nil {
		slog.Error("containers: list sites", "err", err)
		return
	}
	m.setAsideLinks(all) // before anything starts
	present, err := m.eng.ContainerList(ctx, labelManaged+"=true")
	if err != nil {
		slog.Error("containers: list containers", "err", err)
		return
	}
	bySite := map[string][]ContainerSummary{}
	for _, c := range present {
		if m.own(c.Labels) {
			bySite[c.Labels[labelSite]] = append(bySite[c.Labels[labelSite]], c)
		}
	}
	running := map[string]bool{}
	for _, cs := range all {
		if wanted(cs) {
			running[cs.ViewID] = true
		}
	}

	// What belongs to no wanted site goes: a deleted site, one switched out
	// of container mode, stopped or expired.
	orphans := map[string]bool{}
	for site := range bySite {
		if !running[site] {
			orphans[site] = true
		}
	}
	if nets, err := m.eng.NetworkList(ctx, labelManaged+"=true"); err == nil {
		for _, n := range nets {
			if site := n.Labels[labelSite]; site != "" && !running[site] && m.own(n.Labels) {
				orphans[site] = true
			}
		}
	}
	for site := range orphans {
		m.removeOrphan(ctx, site)
	}

	for _, cs := range all {
		m.mu.Lock()
		busy := m.busy[cs.ViewID] || m.takes.at[cs.ViewID]
		if !busy {
			m.busy[cs.ViewID] = true
		}
		m.mu.Unlock()
		if busy {
			continue
		}
		if wanted(cs) && m.dumpsWait(cs.ViewID) {
			// Rebuilding a database can take an hour.
			m.mu.Lock()
			delete(m.busy, cs.ViewID)
			m.mu.Unlock()
			m.spawn(ctx, cs.ViewID, false)
			continue
		}
		m.scanSite(ctx, cs, nonNil(bySite[cs.ViewID]))
		m.mu.Lock()
		delete(m.busy, cs.ViewID)
		m.mu.Unlock()
	}

	m.enforcePlans(ctx)
	m.mu.Lock()
	measure := m.now().Sub(m.lastQuota) >= quotaEvery
	if measure {
		m.lastQuota = m.now()
	}
	m.mu.Unlock()
	if measure {
		m.enforceStorage(ctx)
	}
	m.dropGone(ctx, all)
	m.watchDatabases(ctx, all)
}

// removeOrphan removes what is left of a project that should not run. The site
// is read again under its lock, since its project may have been started while
// the scan went on. One that cannot be read waits for the next scan.
func (m *Manager) removeOrphan(ctx context.Context, id string) {
	m.mu.Lock()
	helped := m.helped[id]
	m.mu.Unlock()
	if helped {
		return // a site that is being removed; the next scan looks again
	}
	orphan := func() bool {
		cs, err := m.sites.ContainerSite(id)
		if err != nil && !errors.Is(err, ext.ErrSiteGone) {
			slog.Error("containers: read site", "site", id, "err", err)
			return false
		}
		return err != nil || !wanted(cs)
	}
	// Asked before anything is cancelled too: an apply can be an hour into
	// rebuilding a database.
	if !orphan() {
		return
	}
	m.cancelApply(id)
	l := m.siteLock(id)
	l.Lock()
	defer l.Unlock()
	if orphan() {
		m.teardownLogged(ctx, id)
	}
}

// movedOn reports whether a project was stopped, started or changed since it
// was read as was.
func movedOn(was, now ext.ContainerSite) bool {
	return now.Container != was.Container || now.Enabled != was.Enabled || now.RestartSeq != was.RestartSeq ||
		now.Observed.Status != was.Observed.Status || !now.Observed.AppliedAt.Equal(was.Observed.AppliedAt)
}

// scanSite is the full scan's turn at one site, listed as it was in cs with
// the containers present. Both can be old by now: other sites come first,
// and someone may have held this one's lock. So the site is read again under
// the lock, and one that moved on since it was listed is taken as the tick
// takes it, without the list: a project stopped meanwhile has no containers
// any more, and starting it again for that would run it beside the files of
// a site that may have left container mode.
func (m *Manager) scanSite(ctx context.Context, cs ext.ContainerSite, present []ContainerSummary) {
	l := m.siteLock(cs.ViewID)
	l.Lock()
	defer l.Unlock()
	now, err := m.sites.ContainerSite(cs.ViewID)
	if errors.Is(err, ext.ErrSiteGone) {
		m.siteGone(ctx, cs.ViewID)
		return
	}
	if err != nil {
		slog.Error("containers: read site", "site", cs.ViewID, "err", err)
		return
	}
	if movedOn(cs, now) {
		present = nil
	}
	m.reconcile(ctx, now, false, present)
}

func nonNil(s []ContainerSummary) []ContainerSummary {
	if s == nil {
		return []ContainerSummary{}
	}
	return s
}

// holdOff stops a running project for a reason only its owner can fix, and
// records it against the current file and sequence so it is not simply
// started again on the next tick: pressing Start is the way back. One that
// moved on since cs was read, or cannot be read, is left for the next look.
func (m *Manager) holdOff(ctx context.Context, cs ext.ContainerSite, msg string) {
	if now, err := m.sites.ContainerSite(cs.ViewID); err != nil || movedOn(cs, now) {
		return // before its apply is cancelled, which can be an hour into a rebuild
	}
	m.cancelApply(cs.ViewID)
	l := m.siteLock(cs.ViewID)
	l.Lock()
	defer l.Unlock()
	if m.halted() {
		return
	}
	now, err := m.sites.ContainerSite(cs.ViewID)
	if err != nil || movedOn(cs, now) {
		return
	}
	if err := m.teardown(ctx, cs.ViewID); err != nil {
		slog.Error("containers: stop", "site", cs.ViewID, "err", err)
		return
	}
	obs := now.Observed
	obs.Services = stateless(m.upToDate(cs.ViewID, obs), "")
	obs.Status, obs.Message = store.ContainerStopped, msg
	obs.AppliedHash, obs.AppliedSeq = composeHash(cs), cs.RestartSeq
	m.report(cs.ViewID, obs)
	slog.Info("containers: stopped", "site", cs.ViewID, "owner", cs.Owner, "reason", msg)
}

// enforcePlans stops projects of owners who now run more services than their
// plan allows — after a downgrade — newest first. A plan that cannot be
// resolved stops nothing.
func (m *Manager) enforcePlans(ctx context.Context) {
	all, err := m.sites.ContainerSites()
	if err != nil {
		return
	}
	byOwner := map[string][]ext.ContainerSite{}
	for _, cs := range all {
		if counts(cs) {
			byOwner[cs.Owner] = append(byOwner[cs.Owner], cs)
		}
	}
	for owner, sites := range byOwner {
		limit, err := m.capFor(owner)
		if err != nil {
			continue
		}
		total := 0
		for _, s := range sites {
			total += len(s.Observed.Services)
		}
		if total <= limit {
			continue
		}
		sort.Slice(sites, func(i, j int) bool { return sites[i].Observed.AppliedAt.After(sites[j].Observed.AppliedAt) })
		for _, s := range sites {
			if total <= limit {
				break
			}
			m.holdOff(ctx, s, capMessage(limit, len(s.Observed.Services), total-len(s.Observed.Services))+"; it was stopped")
			total -= len(s.Observed.Services)
		}
	}
}

// atLeast is the larger of two caps, where 0 is none.
func atLeast(a, b int64) int64 {
	if a <= 0 || b <= 0 {
		return 0
	}
	return max(a, b)
}

// storageCapped reports whether a project has a storage cap to be held to.
func storageCapped(cs ext.ContainerSite) bool { return cs.MaxBytes > 0 || cs.AccountCap > 0 }

// A project may hold this many files and folders, or one for every entryBytes of
// its storage if that is more. An empty one has no bytes to count, but the file
// system has room for only so many: ext4 for one in 16 KB of disk, unless it was
// made otherwise.
const (
	minEntries = 500_000
	entryBytes = 16 << 10
)

// keptCaps is cs with the storage its owner keeps while an ended plan's grace
// runs (KeepStorage). Whoever measures a project against its storage asks it
// first: at a start and a renewal as at the regular measurement.
func (m *Manager) keptCaps(cs ext.ContainerSite) ext.ContainerSite {
	if m.kept != nil {
		if site, account, ok := m.kept(cs.Owner); ok {
			cs.MaxBytes, cs.AccountCap = atLeast(cs.MaxBytes, site), atLeast(cs.AccountCap, account)
		}
	}
	return cs
}

// maxEntries is how many files and folders a project with a storage cap may
// hold: the smaller of its own cap and the account's decides.
func maxEntries(cs ext.ContainerSite) int {
	storage := cs.MaxBytes
	if storage <= 0 || cs.AccountCap > 0 && cs.AccountCap < storage {
		storage = cs.AccountCap
	}
	return int(max(minEntries, storage/entryBytes))
}

// overStorage says which cap a project's files are over, or "".
func overStorage(cs ext.ContainerSite, info ext.SiteInfo) string {
	switch {
	case cs.MaxBytes > 0 && info.Bytes > cs.MaxBytes:
		return fmt.Sprintf("the project uses %s of its %s storage", store.HumanBytes(info.Bytes), store.HumanBytes(cs.MaxBytes))
	case cs.AccountCap > 0 && info.Bytes+cs.AccountOthers > cs.AccountCap:
		return fmt.Sprintf("your sites use %s of the %s storage your plan allows in total", store.HumanBytes(info.Bytes+cs.AccountOthers), store.HumanBytes(cs.AccountCap))
	case info.Entries > maxEntries(cs):
		return fmt.Sprintf("the project holds %d files and folders, of the %d its storage has room for", info.Entries, maxEntries(cs))
	}
	return ""
}

// enforceStorage stops running projects whose site is over its byte cap, or
// whose files plus the owner's other sites are over the account cap
// (ContainerSite.AccountCap). A container cannot be refused mid-write the way
// an upload is; this is the bound, and apply starts none that is over it.
// Nothing is deleted.
//
// A project under a cap whose files cannot all be counted, because it made a
// folder nobody can read, is stopped too, or the cap would bound nothing
// there. Only the second measurement in a row does that (quotaEvery apart):
// an app may be at work on its permissions. For the same reason it may be
// started again.
//
// overStorage is the ONE place that counts a site's FILES ALONE (info.Bytes, not
// Bytes+GitBytes): a push must never stop a running app. Everywhere else the
// repository shares the byte cap. Pinned by TestEnforceStorageIgnoresRepository.
func (m *Manager) enforceStorage(ctx context.Context) {
	all, err := m.sites.ContainerSites()
	if err != nil {
		return
	}
	m.mu.Lock()
	before, uncounted := m.uncounted, map[string]bool{}
	m.uncounted = uncounted
	m.mu.Unlock()
	for _, cs := range all {
		cs = m.keptCaps(cs)
		if !counts(cs) || !storageCapped(cs) {
			continue
		}
		info, ok := m.sites.Info(cs.ViewID)
		if !ok {
			continue
		}
		over := overStorage(cs, info)
		switch {
		case over != "":
			m.holdOff(ctx, cs, over+", so this project was stopped; free some space and press Start")
		case info.Uncounted != "" && before[cs.ViewID]:
			m.holdOff(ctx, cs, fmt.Sprintf("the project's storage cannot be counted, so it was stopped (%s); let the app repair or remove the folder, or delete it in the file list if it is closed, and press Start", info.Uncounted))
		case info.Uncounted != "":
			uncounted[cs.ViewID] = true
			slog.Warn("containers: a project's storage cannot be counted; it is stopped if that is so at the next measurement", "site", cs.ViewID, "owner", cs.Owner, "reason", info.Uncounted)
		}
	}
}
