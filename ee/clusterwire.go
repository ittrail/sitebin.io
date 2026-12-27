//go:build ee

package ee

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster"
	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/ee/containers"
	"github.com/ittrail/sitebin.io/ee/eeconfig"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

var (
	_ ext.CommandProvider = (*provider)(nil)
	_ ext.Booter          = (*provider)(nil)
	_ ext.ClusterBooter   = (*provider)(nil)
	_ ext.ClusterProvider = (*provider)(nil)
	_ ext.CLIWriteGate    = (*provider)(nil)
	_ ext.DatabaseDumper  = (*provider)(nil)
	_ ext.ClusterNode     = (*cluster.Node)(nil)
	_ ext.ClusterRouter   = (*cluster.Node)(nil)
	_ ext.ClusterHits     = (*cluster.Node)(nil)
	_ ext.ClusterStorage  = (*cluster.Node)(nil)
	_ ext.ClusterHolds    = (*cluster.Node)(nil)
)

// containerMarkEvery is how often the writer marks every container site's
// unit: the apps' own writes are invisible to the store.
const containerMarkEvery = 15 * time.Minute

// Command adds the `sitebin cluster` group, and `sitebin reclaim`, which the
// container runtime runs in a container (ext.CommandProvider).
func (p *provider) Command(name string) (ext.Command, bool) {
	switch name {
	case "cluster":
		return cluster.Command(Version, cluster.CommandDeps{DatabaseSites: databaseSites, ComposeServices: containers.ComposeServices,
			RemoveReplicas: removeReplicas}), true
	case "reclaim":
		return containers.ReclaimCommand(), true
	}
	return ext.Command{}, false
}

// databaseSites lists the enabled container sites in the data folder whose
// projects run a database (cluster.CommandDeps).
func databaseSites(dataDir string) ([]string, error) {
	list, err := containerSites(dataDir)
	if err != nil {
		return nil, err
	}
	return containers.DatabaseSites(list), nil
}

// removeReplicas removes the containers of the node's database replicas from the
// Engine the server uses (cluster.CommandDeps). With containers off it knows none:
// cluster.ErrContainersOff.
func removeReplicas(ctx context.Context, node string) error {
	cfg, err := eeconfig.Load(os.Getenv, os.ReadFile)
	if err != nil {
		return fmt.Errorf("the enterprise config cannot be read: %w", err)
	}
	if cfg.Containers == nil {
		return cluster.ErrContainersOff
	}
	ctx, cancel := context.WithTimeout(ctx, removeMax)
	defer cancel()
	_, err = containers.RemoveNodeReplicas(ctx, cfg.Containers.DockerHost, node, cfg.Containers.Self)
	return err
}

// containerSites lists the container sites in the data folder. It reads the
// folder through a follower store, which creates and writes nothing, so a
// command may ask it of any node's folder.
func containerSites(dataDir string) ([]ext.ContainerSite, error) {
	st, err := store.NewFollower(dataDir, "", 0, 0)
	if err != nil {
		return nil, err
	}
	sites, err := st.AllSites()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	var list []ext.ContainerSite
	for _, s := range sites {
		if s.Meta.Mode != store.ModeContainer {
			continue
		}
		cs := ext.ContainerSite{
			ViewID:    s.ViewID,
			Container: true,
			Enabled:   s.Meta.Container != nil && s.Meta.Container.Enabled,
			Expired:   s.Meta.Expired(now),
			Locked:    s.Meta.IsLocked(),
			Observed:  observedOf(s.Meta.Container),
		}
		if c := s.Meta.Container; c != nil {
			cs.Restoring = c.Restoring
			if c.AppliedAt != nil {
				cs.Observed.AppliedAt = *c.AppliedAt
			}
		}
		if b, err := st.ReadCompose(s); err != nil {
			cs.ComposeErr = err.Error()
		} else {
			cs.Compose = b
		}
		list = append(list, cs)
	}
	return list, nil
}

// observedOf is of a project's recorded state what says which databases ran, and
// how they stopped. The runtime gets the whole of it, from the core.
func observedOf(c *store.ContainerMeta) (st ext.ContainerState) {
	if c == nil {
		return st
	}
	if st.Status = c.Status; c.AppliedAt != nil {
		st.AppliedAt = *c.AppliedAt
	}
	for _, s := range c.Services {
		st.Services = append(st.Services, ext.ContainerService{Name: s.Name, Image: s.Image, Volumes: s.Volumes, State: s.State,
			Unbroken: s.Unbroken, NoReplica: s.NoReplica, Checkpoint: s.Checkpoint})
	}
	return st
}

// DumpDatabases dumps the databases this node's projects run, for a backup
// (ext.DatabaseDumper). It runs in the backup's own process: the settings
// come from its environment, which is the server's. With containers off
// there is nothing to dump; a cluster's node then only names the databases that it
// does not have in the sites' files, and the backup neither.
func (p *provider) DumpDatabases(ctx context.Context, dataDir, into string, slow bool, log io.Writer) error {
	cfg, err := eeconfig.Load(os.Getenv, os.ReadFile)
	if err != nil {
		return fmt.Errorf("the enterprise config cannot be read: %w", err)
	}
	id, err := cluster.LoadIdentity(dataDir)
	switch {
	case errors.Is(err, cluster.ErrNoCluster):
		if cfg.Containers == nil {
			return nil
		}
	case err != nil:
		return fmt.Errorf("this node's identity cannot be read: %w", err)
	}
	dockerHost := ""
	if cfg.Containers != nil {
		dockerHost = cfg.Containers.DockerHost
	}
	sites, err := containerSites(dataDir)
	if err != nil {
		return err
	}
	// A site that runs no containers any more may have had a database that is not
	// in its files here either.
	recs, _ := dbreplica.List(dataDir)
	for _, id := range slices.Sorted(maps.Keys(recs)) {
		if _, err := os.Stat(filepath.Join(dataDir, "sites", id)); err == nil && !slices.ContainsFunc(sites, func(cs ext.ContainerSite) bool { return cs.ViewID == id }) {
			sites = append(sites, ext.ContainerSite{ViewID: id})
		}
	}
	return containers.DumpDatabases(ctx, containers.DumpConfig{DockerHost: dockerHost, DataDir: dataDir, Node: id.NodeID, Slow: slow}, sites, into, log)
}

// containersBeforeInit reads what a container step of Boot needs, which
// runs before Init: the containers' settings (nil with containers off)
// and this node's identity.
func containersBeforeInit(dataDir string) (*eeconfig.ContainersConfig, cluster.Identity, error) {
	cfg, err := eeconfig.Load(os.Getenv, os.ReadFile)
	if err != nil {
		return nil, cluster.Identity{}, fmt.Errorf("the enterprise config cannot be read: %w", err)
	}
	if cfg.Containers == nil {
		return nil, cluster.Identity{}, nil
	}
	id, err := cluster.LoadIdentity(dataDir)
	if err != nil {
		return nil, cluster.Identity{}, fmt.Errorf("this node's identity cannot be read: %w", err)
	}
	return cfg.Containers, id, nil
}

// removeBeforeInit removes what this node's Engine runs of this node, the
// containers no node labelled included, within removeMax.
func removeBeforeInit(ctx context.Context, c *eeconfig.ContainersConfig, id cluster.Identity) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, removeMax)
	defer cancel()
	n, err := containers.RemoveNodeContainers(ctx, c.DockerHost, id.NodeID, true, c.Self)
	if err != nil {
		return n, fmt.Errorf("%d container(s) removed, then: %w", n, err)
	}
	return n, nil
}

// pendingContainers is a waiting writer start's container step
// (Options.OnPending). With containers on, the next writer start is told to
// start every enabled project again, and then what this node's Engine runs
// is removed, the containers no node labelled included: an app that kept
// running on a writer that may no longer be one could write what the
// cluster never sees. An error is the wait's to log; it tries again.
func pendingContainers(ctx context.Context, dataDir string) error {
	c, id, err := containersBeforeInit(dataDir)
	if err != nil || c == nil {
		return err
	}
	if err := cluster.MarkStartContainers(dataDir); err != nil {
		return fmt.Errorf("the container start marker cannot be written: %w", err)
	}
	n, err := removeBeforeInit(ctx, c, id)
	if err != nil {
		return err
	}
	slog.Warn(fmt.Sprintf("cluster: this writer still waits in its start check: %d container(s) of this node removed; its projects start again once it is the writer", n))
	return nil
}

// setAsideContainers is a former writer's step before its follower start
// copies what it wrote as the writer (Options.BeforeSetAside): with
// containers on, what this node's Engine runs is removed first, so that no
// app writes into what is copied. The unlabelled go too: Boot asks this
// only of a node that holds an older epoch's journal, which was a writer
// (FormerWriter), and ran its projects unlabelled before it was clustered.
// An error stops Boot with nothing set aside.
func setAsideContainers(ctx context.Context, dataDir string) error {
	c, id, err := containersBeforeInit(dataDir)
	if err != nil || c == nil {
		return err
	}
	n, err := removeBeforeInit(ctx, c, id)
	if err != nil {
		return err
	}
	slog.Info(fmt.Sprintf("cluster: %d container(s) of this node removed before what it wrote as the writer is set aside", n))
	return nil
}

// bootOptions are the cluster options Boot starts with: the provider's,
// with the version, whether containers are off, who reads a compose file, and
// where they leave them nil Boot's container steps, what becomes of the databases
// of a node that handed over, and what a handover is told before Init. A configuration that cannot be loaded is refused by Init.
func (p *provider) bootOptions(dataDir string) cluster.Options {
	o := p.clusterOptions
	o.Version, o.ComposeServices = Version, containers.ComposeServices
	if cfg, err := eeconfig.Load(os.Getenv, os.ReadFile); err == nil {
		o.ContainersOff = cfg.Containers == nil
	}
	if !o.ContainersOff && o.DatabaseCheck == nil {
		// Until followDatabases sets the replicas' own.
		o.DatabaseCheck = func(context.Context) error { return cluster.ErrDatabasesNotReady }
	}
	if o.OnPending == nil {
		o.OnPending = func(ctx context.Context) error { return pendingContainers(ctx, dataDir) }
	}
	if o.BeforeSetAside == nil {
		o.BeforeSetAside = func(ctx context.Context) error { return setAsideContainers(ctx, dataDir) }
	}
	if off, err := cluster.DatabaseReplicasOff(os.Getenv); err == nil && !off && !o.ContainersOff && o.AfterHandover == nil {
		o.AfterHandover = func(ctx context.Context, known func(string) error) error { return keepDatabases(ctx, dataDir, known) }
	}
	return o
}

// Boot joins a cluster and opens the cluster listener before the data folder
// opens (ext.Booter). A single instance returns at once. A follower returns
// once it holds the cluster's secret, CA key and id, which its initial sync
// takes from the writer; a signal meanwhile returns nil with no node.
func (p *provider) Boot(ctx context.Context, dataDir string) error {
	node, err := cluster.Boot(ctx, dataDir, os.Getenv, p.bootOptions(dataDir))
	// The token is read; nothing else in this process needs it.
	os.Unsetenv("SITEBIN_CLUSTER_JOIN_TOKEN")
	if err != nil {
		return err
	}
	if node == nil {
		return nil
	}
	p.cluster, p.clusterCtx = node, ctx
	if !node.Follower() {
		return nil
	}
	st, err := node.State()
	if err != nil {
		return err
	}
	writer := st.Writer
	if e, ok := st.Node(st.Writer); ok {
		writer = e.Name
	}
	slog.Info(fmt.Sprintf("this node is a follower of cluster %s (writer %s); it serves content from its own copy while it is in rotation", st.ClusterID, writer))
	return nil
}

// Clustered reports whether Boot started a cluster node (ext.ClusterBooter).
func (p *provider) Clustered() bool { return p.cluster != nil }

// Follower reports whether this process serves as a follower: the role the
// node opened with, fixed for the process.
func (p *provider) Follower() bool { return p.cluster != nil && p.cluster.Follower() }

// UnitChanged is the writer's journal hook, for the core store and the ee
// stores alike. It does nothing on a follower or a single instance.
func (p *provider) UnitChanged(unit string, fast bool) {
	if p.cluster == nil {
		return
	}
	if j := p.cluster.Journal(); j != nil {
		j.Mark(unit, fast)
	}
}

// Ended yields why the node ended in its role; nil (never ready) on a single
// instance.
func (p *provider) Ended() <-chan error {
	if p.cluster == nil {
		return nil
	}
	return p.cluster.Ended()
}

// Drain waits up to d for the cluster node, and what runs beside it, to be done
// after the run ended.
func (p *provider) Drain(d time.Duration) {
	if p.cluster == nil {
		return
	}
	end := time.Now().Add(d)
	p.cluster.Drain(d)
	if p.replicasDone != nil {
		select {
		case <-p.replicasDone:
		case <-time.After(time.Until(end)):
		}
	}
}

// Cluster is the node the serving gate asks (ext.ClusterProvider): a nil
// interface on a single instance, never a typed nil.
func (p *provider) Cluster() ext.ClusterNode {
	if p.cluster == nil {
		return nil
	}
	return p.cluster
}

// CLIWrites is the CLI's write gate (ext.CLIWriteGate): a writing command in
// a process of its own asks it before it opens anything. It reads the role
// from the data folder's cluster files, never from this process's node, which
// a CLI command never boots.
func (p *provider) CLIWrites(dataDir string) (ext.CLIWrites, error) {
	return cluster.CLIWrites(dataDir)
}

// clusterWriter reports whether this process is a cluster's writer: every
// change its stores make is journaled.
func (p *provider) clusterWriter() bool { return p.cluster != nil && !p.cluster.Follower() }

// markUnit returns the journal hook for a store that reports changes without
// a unit name, or nil when nothing is journaled here.
func (p *provider) markUnit(unit string) func() {
	if !p.clusterWriter() {
		return nil
	}
	return func() { p.UnitChanged(unit, true) }
}

// wireClusterWriter gives the writer's replication routes the stores' locks
// and its followers the way to the projects' databases, makes a demotion stop every writer, and marks the container sites' units
// on a timer, which skips its rounds while a switchover holds the writer
// (Writer false). The ee stores' observers are set where each is built,
// before its first write.
func (p *provider) wireClusterWriter(h ext.Host) error {
	ch, ok := h.(ext.ClusterHost)
	if !ok {
		return errors.New("cluster: the host offers no store locks (ext.ClusterHost); a cluster writer cannot replicate without them")
	}
	p.cluster.AttachLocks(repl.NewLocks(ch.ReadUnit, p.accounts.WithLock, p.owner.WithLock))
	p.cluster.SetDatabaseSource(databaseSource(p.databaseReady))
	p.cluster.SetOnDemote(func() { p.demote(ch) })
	hooks := p.handoverHooks(ch, pauseMax)
	p.handover = &hooks
	p.cluster.SetHandoverHooks(hooks)
	sites := h.Sites()
	go p.cluster.ReplWriter().RunContainerTimer(p.clusterCtx, containerMarkEvery, func() ([]string, error) {
		all, err := sites.ContainerSites()
		if err != nil {
			return nil, err
		}
		ids := make([]string, 0, len(all))
		for _, cs := range all {
			if cs.Container {
				ids = append(ids, cs.ViewID)
			}
		}
		return ids, nil
	}, p.cluster.Writer)
	return nil
}

// wireClusterServing attaches the node's intake, on either role: the
// writer's then hands forwards to its own Caddy on the loopback intake port,
// and a follower's refuses them as NOT_WRITER. On the writer it also hands
// the hits and salt routes the host's side of followers' statistics
// (ext.HitsHost); a host without it is logged once, and the routes answer
// followers NOT_READY, which costs statistics only. Nothing on a single
// instance.
func (p *provider) wireClusterServing(h ext.Host) {
	if p.cluster == nil {
		return
	}
	p.cluster.AttachForward()
	if !p.clusterWriter() {
		return
	}
	if hh, ok := h.(ext.HitsHost); ok {
		p.cluster.AttachHits(hh)
		return
	}
	slog.Error("cluster: the host offers no statistics side (ext.HitsHost); the hits and salt routes answer followers NOT_READY, and they retry")
}

// wireClusterMail hands the node the host's operator mailer
// (ext.OperatorMailHost), on either role, before anything else can mail:
// the node then mails what it set aside and did not mail yet. A host
// without one leaves the node silent, and nothing is marked mailed.
// Nothing on a single instance.
func (p *provider) wireClusterMail(h ext.Host) {
	if p.cluster == nil {
		return
	}
	if mh, ok := h.(ext.OperatorMailHost); ok {
		p.cluster.SetMailer(mh.MailOperator)
	}
}

// pauseMax bounds a switchover's pause of the projects. It applies inside
// the hook only: the switchover hands Pause the node's run context, which
// has no deadline, and reads that context's end as the node stopping (then
// it undoes nothing), so the bound must never end it.
const pauseMax = 2 * time.Minute

// handoverHooks are what a switchover does to the rest of this process
// (cluster.HandoverHooks): Pause stops the projects within pauseBound
// (pauseMax; a test passes less), Freeze makes every store refuse writes,
// Thaw and Unpause undo them on an abort. Without containers there is
// nothing to pause.
func (p *provider) handoverHooks(ch ext.ClusterHost, pauseBound time.Duration) cluster.HandoverHooks {
	h := cluster.HandoverHooks{
		Freeze: func() { p.setFrozen(ch, true) },
		Thaw:   func() { p.setFrozen(ch, false) },
	}
	if p.containers != nil {
		h.Pause = func(ctx context.Context) error {
			ctx, cancel := context.WithTimeout(ctx, pauseBound)
			defer cancel()
			if err := p.containers.Suspend(ctx); err != nil {
				return err
			}
			// No rebuild runs any more: this is what the next writer lacks.
			for _, w := range cluster.RestoreWarnings(p.host.DataDir()) {
				slog.Warn("cluster: before the change of the writer: " + w)
			}
			return nil
		}
		h.Unpause = p.unpause
	}
	return h
}

// setFrozen turns every writer of this process to follower mode, or back:
// the core store (through its barrier, which waits for the writes in
// flight), the ee stores, the licence manager's files and the limit book.
// The licence refresh and the ownership loop are not stopped: they ask
// writer(), which answers false while the node hands over.
func (p *provider) setFrozen(ch ext.ClusterHost, on bool) {
	ch.SetFollower(on)
	if p.accounts != nil {
		p.accounts.SetFollower(on)
	}
	if p.owner != nil {
		p.owner.SetFollower(on)
	}
	if p.events != nil {
		p.events.SetFollower(on)
	}
	if p.license != nil {
		p.license.SetReadOnly(on)
	}
	if p.containerLimits != nil {
		p.containerLimits.SetReadOnly(on)
	}
}

// unpause ends a pause, on an aborted switchover: the runtime may apply
// again, and exactly the projects the pause stopped are asked to start
// again (their restart sequence moves; each kept what it had applied). The
// list is read before Unsuspend, which clears it.
func (p *provider) unpause() {
	ids := p.containers.SuspendedSites()
	p.containers.Unsuspend()
	if len(ids) == 0 {
		return
	}
	n, err := p.host.Sites().RestartContainerSites(ids)
	if err != nil {
		slog.Error("cluster: the switchover was aborted, but the projects it stopped could not all be asked to start again; start them from their sites",
			"stopped", len(ids), "started", n, "err", err)
		return
	}
	slog.Info(fmt.Sprintf("cluster: the switchover was aborted; %d container project(s) start again", n))
}

// demote runs when this writer finds itself a follower, before the node
// ends the run: from then on nothing in this process writes a replicated
// unit or runs a project. The stores refuse every write, the licence
// manager and the limit book are read-only, the licence refresh and the
// ownership loop stop, and the runtime ends and this node's containers are
// removed at once, within removeMax: another node is the writer, and only
// the writer runs projects.
func (p *provider) demote(ch ext.ClusterHost) {
	p.setFrozen(ch, true)
	if p.license != nil {
		p.license.Stop()
	}
	p.stopOwnershipLoop()
	if p.stopContainers != nil {
		p.stopContainers()
	}
	if p.cfg.Containers != nil {
		p.removeOwnContainers(context.Background(), true, "demotion")
	}
	// No line of its own: the node's role-change line (checkRole) and main's
	// exit line say it.
}
