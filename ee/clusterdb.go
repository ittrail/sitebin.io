//go:build ee

package ee

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster"
	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/ee/containers"
	"github.com/ittrail/sitebin.io/internal/analytics"
	"github.com/ittrail/sitebin.io/internal/auth"
)

// The databases of the container projects on a cluster's nodes: the writer lets
// the followers reach its MySQL databases, and each follower keeps a running
// replica of them, unless SITEBIN_CLUSTER_DATABASE_REPLICAS turns that off there.

// wireDatabases gives the runtime of a cluster's node what it needs for the
// projects' databases. The secret is there also with replicas turned off: a new
// writer signs in with it to the replica it takes a database over from.
func (p *provider) wireDatabases(cfg *containers.Config) {
	n, dir := p.cluster, p.host.DataDir()
	cfg.Databases = containers.DatabaseConfig{On: !n.ReplicasOff(), Secret: p.host.Secret(), OpenStreams: n.OpenDatabaseStreams}
	cfg.Streams = containers.DatabaseStreams{Close: n.CloseDatabaseStreams, Drain: n.DrainDatabaseStreams, Connected: n.HasDatabaseStream}
	cfg.Epoch = n.EpochNow
	cfg.MarkReady = n.MarkSiteReady
	cfg.Known = n.DatabasesKnown
	cfg.SetAside = func() (map[string]bool, error) { return cluster.SetAsideSites(dir) }
}

// askDatabase asks whether a replica can follow a project's database, and where
// it is (containers.Manager.ReplicationReady).
type askDatabase func(ctx context.Context, site, service string) (containers.DatabaseSource, dbreplica.Reason, error)

// databaseReady is the runtime's answer. With containers off no project runs.
func (p *provider) databaseReady(ctx context.Context, site, service string) (containers.DatabaseSource, dbreplica.Reason, error) {
	if p.containers == nil {
		return containers.DatabaseSource{}, dbreplica.ReasonStopped, nil
	}
	return p.containers.ReplicationReady(ctx, site, service)
}

// databaseSource is a writer's way to its projects' databases
// (cluster.Node.SetDatabaseSource): over the project's network, which Sitebin is
// in. It asks a second time once the connection stands, because the server may
// have started again since the first answer. That is another server, and the
// address may even be another container's by then.
func databaseSource(ask askDatabase) func(ctx context.Context, site, service string) (net.Conn, string, error) {
	where := func(ctx context.Context, site, service string) (containers.DatabaseSource, error) {
		src, why, err := ask(ctx, site, service)
		if err == nil && why != "" {
			err = &cluster.UnavailableError{Reason: why}
		}
		return src, err
	}
	return func(ctx context.Context, site, service string) (net.Conn, string, error) {
		src, err := where(ctx, site, service)
		if err != nil {
			return nil, "", err
		}
		var d net.Dialer
		c, err := d.DialContext(ctx, "tcp", src.Addr)
		if err != nil {
			return nil, "", err
		}
		now, err := where(ctx, site, service)
		if err == nil && (now.Addr != src.Addr || now.Server != src.Server || !now.Started.Equal(src.Started)) {
			err = &cluster.UnavailableError{Reason: dbreplica.ReasonNoConnection}
		}
		if err != nil {
			c.Close()
			return nil, "", err
		}
		return c, src.Server, nil
	}
}

// keepDatabases makes a replica of each database this node ran as the writer, once
// it handed over (Options.AfterHandover): the primary goes on from what is here, so
// nothing has to be copied. It runs before Init, so the sites are read from the
// folder. Without the instance's secret nobody could sign in to a replica.
func keepDatabases(ctx context.Context, dataDir string, known func(site string) error) error {
	c, id, err := containersBeforeInit(dataDir)
	if err != nil || c == nil {
		return err
	}
	secret, err := auth.LoadSecret(filepath.Join(dataDir, cluster.SecretFile))
	if err != nil {
		return err
	}
	sites, err := containerSites(dataDir)
	if err != nil {
		return fmt.Errorf("the sites cannot be listed: %w", err)
	}
	return containers.KeepDatabases(ctx, containers.Config{
		DockerHost: c.DockerHost, DataDir: dataDir, DataMount: c.DataMount, Self: c.Self, Node: id.NodeID,
		Databases: containers.DatabaseConfig{On: true, Secret: secret},
		Known:     known,
		SetAside:  func() (map[string]bool, error) { return cluster.SetAsideSites(dataDir) },
	}, sites)
}

// replicasEnd bounds the end of the replica manager once the run is over. What it
// may be in the middle of goes on at the next start.
const replicasEnd = 5 * time.Second

// followDatabases says, at every start of a follower, what its copies of the
// sites leave out, who hears of a complete one, and what a handover to this node
// asks of its databases.
//
// With containers on that is a replica manager, which it returns: Run is the
// caller's to start. With replicas turned off the manager gives up the ones that
// are there, in order, and makes none.
//
// With containers off nothing feeds a replica any more, so every database is copied
// with its site's files again, and each complete copy is noted, which ends the
// replica: a database that is here must not hold the site back once this node is the
// writer. Until then no switchover goes to this node.
//
// A manager that cannot be made is an error, and nothing is given up for it: the
// records decide what is left out as they are. A record that leaves nothing out
// still ends its replica when the site's files have come (dbreplica.NoteCopied),
// and the replica then waits as a copy that is out of use.
func (p *provider) followDatabases() *containers.ReplicaManager {
	n, dir := p.cluster, p.host.DataDir()
	leftOut := func(site string) ([]string, error) { return dbreplica.Excluded(dir, site) }
	if p.cfg.Containers != nil {
		m, err := containers.NewReplicaManager(p.replicaConfig(), p.host.Sites())
		if err == nil {
			n.SetDatabaseFolders(leftOut, m.Applied)
			n.SetDatabaseCheck(m.CheckCheckpoints)
			if n.ReplicasOff() {
				slog.Info("cluster: this node keeps no database replicas (SITEBIN_CLUSTER_DATABASE_REPLICAS=off)")
			}
			return m
		}
		slog.Error("cluster: nobody looks after the database replicas on this follower; while a database needs one, no switchover goes to this node", "err", err)
		n.SetDatabaseCheck(nil) // such a database then speaks against the node by itself
	}
	if p.cfg.Containers == nil {
		if err := dbreplica.LeaveNothingOut(dir); err != nil {
			slog.Error("cluster: containers are off on this node, and not every database that had a replica can be copied with its site's files again", "err", err)
		}
	}
	n.SetDatabaseFolders(leftOut, func(site string, c repl.SiteCopy) {
		if err := dbreplica.NoteCopied(dir, site, c.Folders, c.LeftOut); err != nil {
			slog.Error("cluster: that a site's databases came with its files is not noted, so this node would hold the site back as the writer", "site", site, "err", err)
		}
	})
	// A copy may have been complete before anybody was told of one.
	sites, err := dbreplica.Uncopied(dir)
	if err != nil {
		slog.Warn("cluster: not every record of a database replica can be read", "err", err)
	}
	for _, site := range sites {
		n.RecheckSite(site)
	}
	return nil
}

// replicaConfig is what a follower's replica manager gets.
func (p *provider) replicaConfig() containers.ReplicaConfig {
	n, dir := p.cluster, p.host.DataDir()
	return containers.ReplicaConfig{
		Config: p.containerConfig(), Secret: p.host.Secret(), Off: n.ReplicasOff(),
		Dial: n.DialDatabase, Recheck: n.RecheckSite, Queued: n.Replica().Queued,
		SiteGone: n.SiteGone, Known: n.DatabasesKnown,
		Epoch:  func() uint64 { epoch, _ := n.EpochNow(); return epoch },
		Report: n.SetDatabases, Handover: n.HandingOver,
		FreeDisk: func() (uint64, error) { return replicaDiskFree(dir) }, FreeMemory: hostMemoryFree,
	}
}

// runReplicas runs the manager until ctx ends, and closes it. The replicas'
// containers go on: the next start finds them.
func runReplicas(ctx context.Context, m *containers.ReplicaManager) {
	m.Run(ctx)
	end, cancel := context.WithTimeout(context.Background(), replicasEnd)
	defer cancel()
	if err := m.Close(end); err != nil {
		slog.Warn("cluster: the replica manager did not come to its end", "err", err)
	}
}

// replicaDiskFree is what is free where the replicas are, which may be a file
// system of its own. Before the first one there is no folder yet: it will be made
// in the node's.
func replicaDiskFree(dataDir string) (uint64, error) {
	dir := filepath.Join(dataDir, filepath.FromSlash(dbreplica.Dir))
	free, err := analytics.DiskFree(dir)
	if errors.Is(err, fs.ErrNotExist) {
		free, err = analytics.DiskFree(filepath.Dir(dir))
	}
	return free, err
}

// hostMemoryFree is the memory that a new process on this host can have.
func hostMemoryFree() (uint64, error) {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, err
	}
	return memAvailable(string(b))
}

func memAvailable(meminfo string) (uint64, error) {
	for line := range strings.Lines(meminfo) {
		if f := strings.Fields(line); len(f) == 3 && f[0] == "MemAvailable:" && f[2] == "kB" {
			kb, err := strconv.ParseUint(f[1], 10, 54)
			return kb << 10, err
		}
	}
	return 0, errors.New("the host does not say how much memory is available")
}
