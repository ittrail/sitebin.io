//go:build ee

package ee

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/internal/ext"
)

var (
	_ ext.CommandProvider = (*provider)(nil)
	_ ext.Booter          = (*provider)(nil)
	_ ext.ClusterBooter   = (*provider)(nil)
	_ ext.ClusterProvider = (*provider)(nil)
	_ ext.CLIWriteGate    = (*provider)(nil)
	_ ext.ClusterNode     = (*cluster.Node)(nil)
	_ ext.ClusterRouter   = (*cluster.Node)(nil)
	_ ext.ClusterHits     = (*cluster.Node)(nil)
	_ ext.ClusterStorage  = (*cluster.Node)(nil)
)

// containerMarkEvery is how often the writer marks every container site's
// unit: the apps' own writes are invisible to the store.
const containerMarkEvery = 15 * time.Minute

// Command adds the `sitebin cluster` group (ext.CommandProvider).
func (p *provider) Command(name string) (ext.Command, bool) {
	if name != "cluster" {
		return ext.Command{}, false
	}
	return cluster.Command(Version), true
}

// Boot joins a cluster and opens the cluster listener before the data folder
// opens (ext.Booter). A single instance returns at once. A follower returns
// once it holds the cluster's secret, CA key and id, which its initial sync
// takes from the writer; a signal meanwhile returns nil with no node.
func (p *provider) Boot(ctx context.Context, dataDir string) error {
	o := p.clusterOptions
	o.Version = Version
	node, err := cluster.Boot(ctx, dataDir, os.Getenv, o)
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

// Drain waits up to d for the cluster node to be done after the run ended.
func (p *provider) Drain(d time.Duration) {
	if p.cluster != nil {
		p.cluster.Drain(d)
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
func (p *provider) CLIWrites(dataDir string) (func(unit string, fast bool), func() error, error) {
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

// wireClusterWriter gives the writer's replication routes the stores' locks,
// makes a demotion stop every writer, and marks the container sites' units
// on a timer. The ee stores' observers are set where each is built, before
// its first write.
func (p *provider) wireClusterWriter(h ext.Host) error {
	ch, ok := h.(ext.ClusterHost)
	if !ok {
		return errors.New("cluster: the host offers no store locks (ext.ClusterHost); a cluster writer cannot replicate without them")
	}
	p.cluster.AttachLocks(repl.NewLocks(ch.ReadUnit, p.accounts.WithLock, p.owner.WithLock))
	p.cluster.SetOnDemote(func() { p.demote(ch) })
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
	})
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

// demote runs when this writer finds itself a follower, before the node
// ends the run: from then on nothing in this process writes a replicated
// unit. The stores refuse every write, the licence manager and the limit
// book are read-only, and the licence refresh and the ownership loop stop.
func (p *provider) demote(ch ext.ClusterHost) {
	ch.SetFollower(true)
	if p.accounts != nil {
		p.accounts.SetFollower(true)
	}
	if p.owner != nil {
		p.owner.SetFollower(true)
	}
	if p.events != nil {
		p.events.SetFollower(true)
	}
	if p.license != nil {
		p.license.SetReadOnly(true)
		p.license.Stop()
	}
	if p.containerLimits != nil {
		p.containerLimits.SetReadOnly(true)
	}
	p.stopOwnershipLoop()
	slog.Warn("cluster: this node is no longer the writer; it stopped writing and ends to start again as a follower")
}
