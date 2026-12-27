//go:build ee

package ee

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/ee/account"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/ee/containers"
	"github.com/ittrail/sitebin.io/internal/ext"
)

// The enterprise extension runs container sites: it implements the optional
// ext.ContainerProvider. See https://sitebin.io/docs/containers/.
var _ ext.ContainerProvider = (*provider)(nil)

// Containers returns the runtime, or nil when SITEBIN_CONTAINERS is off.
func (p *provider) Containers() ext.ContainerRuntime {
	if p.containers == nil {
		return nil // a typed nil would read as "on" across the interface
	}
	return p.containers
}

// initContainers starts the runtime when the instance has it on. A Docker
// Engine that does not answer does not stop the start: the runtime keeps
// trying and the mode says why it is unavailable, like the licence does.
func (p *provider) initContainers() error {
	c := p.cfg.Containers
	if c == nil {
		return nil
	}
	m, err := containers.New(p.containerConfig(), p.host.Sites(), p.containerCap)
	if err != nil {
		return err
	}
	m.KeepStorage(p.keptStorage)
	p.containers = m
	p.containerLimits = m.Limits()
	p.containerUsage = m.Usage
	p.servicesOf = m.ServicesOfErr
	// A cluster writer journals the console's saved defaults.
	if mark := p.markUnit(units.NameContainerLimits); mark != nil {
		m.Limits().OnChange(mark)
	}
	if err := m.Limits().Err(); err != nil {
		slog.Error("containers: the saved default limits could not be read; running containers keep theirs until defaults are saved again", "err", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.stopContainers = cancel
	go m.Run(ctx)
	slog.Info("containers enabled", "docker", c.DockerHost, "memory_mb", c.MemoryMB, "cpus", c.CPUs, "pids", c.Pids)
	return nil
}

// containerConfig is the runtime's configuration. In a cluster it names
// this node, whose label every object it creates carries, the writer
// gate every apply asks, and what the projects' databases need there; a single
// instance has none of it and labels nothing, as before.
func (p *provider) containerConfig() containers.Config {
	c := p.cfg.Containers
	cfg := containers.Config{
		DockerHost: c.DockerHost, DataDir: p.host.DataDir(), DataMount: c.DataMount, Self: c.Self,
		Runtime: c.Runtime, MemoryMB: c.MemoryMB, CPUs: c.CPUs, Pids: c.Pids,
	}
	cfg.Hosts = p.configuredHosts
	if agent := p.snapshotsClient(); agent != nil {
		cfg.Quotas, cfg.KeepQuotas = agent, c.Quota
	}
	if p.cluster != nil {
		cfg.Node = p.cluster.Self().NodeID
		cfg.Writer = p.writer
		p.wireDatabases(&cfg)
	}
	return cfg
}

// configuredHosts are the hosts Sitebin reaches by its configuration, the
// core's (ext.OutboundHosts), an outgoing proxy and in a cluster its nodes
// included, as URLs, host:port or host names. No project's service may have the name of one
// (containers.Config.Hosts), so a new setting that names a host belongs here.
func (p *provider) configuredHosts() []string {
	out := []string{p.host.MCPOAuthIssuer(), os.Getenv("SITEBIN_LICENSE_URL"),
		os.Getenv("HTTP_PROXY"), os.Getenv("HTTPS_PROXY"), os.Getenv("http_proxy"), os.Getenv("https_proxy")}
	if h, ok := p.host.(ext.OutboundHosts); ok {
		out = append(out, h.OutboundHosts()...)
	}
	if c := p.cfg.SMTP; c != nil {
		out = append(out, c.Host)
	}
	if c := p.cfg.PayGate; c != nil {
		out = append(out, c.URL)
	}
	if c := p.cfg.StackRegistration; c != nil {
		out = append(out, c.URL)
	}
	if c := p.cfg.OIDC; c != nil {
		out = append(out, c.Issuer, c.DiscoveryURL)
	}
	if p.cluster != nil {
		if st, err := p.cluster.State(); err == nil {
			for _, n := range st.Nodes {
				out = append(out, n.Address)
			}
		}
	}
	return out
}

// removeMax bounds the removal of this node's containers on a demotion and
// at a follower's start: an Engine that hangs must not hold the node's end
// or the follower's cleanup forever.
const removeMax = 2 * time.Minute

// removeOwnContainers removes this node's containers and networks from its
// Docker Engine, and with unlabelled also those no node labelled (what ran
// before the cluster), within removeMax. Sitebin's own container
// (SITEBIN_CONTAINERS_SELF, "" = detected) is detached from the networks,
// never removed. why names the occasion in the log.
func (p *provider) removeOwnContainers(ctx context.Context, unlabelled bool, why string) {
	c := p.cfg.Containers
	ctx, cancel := context.WithTimeout(ctx, removeMax)
	defer cancel()
	n, err := containers.RemoveNodeContainers(ctx, c.DockerHost, p.cluster.Self().NodeID, unlabelled, c.Self)
	if err != nil {
		slog.Error("cluster: "+why+": this node's containers could not all be removed", "removed", n, "unlabelled", unlabelled, "err", err)
		return
	}
	slog.Info(fmt.Sprintf("cluster: %s: %d container(s) of this node removed", why, n), "unlabelled", unlabelled)
}

// startFollowerContainers is a cluster follower's container start, with
// containers configured: in the background, on the cluster's context, it
// first removes what this node's Engine still runs of its own (and what no
// node labelled, when this node was the writer before), then keeps
// the enabled projects' images pulled, so that a switchover to this node
// starts them without a pull. What is still missing is a warning in the
// node's report, never a cost to its promotability. Beside that it runs the
// projects' database replicas (followDatabases), which that removal leaves
// alone. With containers off only the copies of the sites are arranged for.
func (p *provider) startFollowerContainers() {
	if p.cluster == nil {
		return
	}
	replicas := p.followDatabases()
	if p.cfg.Containers == nil {
		return
	}
	former := p.cluster.FormerWriter()
	if p.formerWriter != nil {
		former = p.formerWriter()
	}
	puller, err := containers.NewPuller(p.containerConfig(), p.host.Sites(), p.reportImages)
	if err != nil {
		slog.Error("cluster: the images of enabled projects are not pulled ahead on this follower", "err", err)
	}
	p.puller = puller
	ctx := p.clusterCtx
	if replicas != nil {
		done := make(chan struct{})
		p.replicasDone = done
		go func() {
			defer close(done)
			runReplicas(ctx, replicas)
		}()
	}
	go func() {
		p.removeOwnContainers(ctx, former, "follower start")
		if puller != nil {
			puller.Run(ctx)
		}
	}()
}

// reportImages puts what the pre-pull found missing into the node's report.
func (p *provider) reportImages(missing []string) {
	msg := ""
	if len(missing) > 0 {
		msg = fmt.Sprintf("%d image(s) of enabled projects are not pulled yet: %s", len(missing), strings.Join(missing, ", "))
	}
	p.cluster.SetImageWarning(msg)
}

// restartContainersIfDue is a fresh writer's start: when its promotion left
// StartContainersFile, every project that should run is asked to start
// again (the old writer stopped them, each keeping what it had applied),
// and only then is the marker removed. A restart that fails leaves
// the marker, so the next start asks again. It runs whether or not this
// node runs containers: the request is the cluster's, and a runtime turned
// on later finds it. Nothing on a single instance or a follower.
func (p *provider) restartContainersIfDue() {
	if !p.clusterWriter() || !p.cluster.StartContainersDue() {
		return
	}
	n, err := p.host.Sites().RestartContainers()
	if err != nil {
		slog.Error("cluster: this node starts as the writer, but its container projects could not all be asked to start again; the next start asks again",
			"started", n, "err", err)
		return
	}
	if err := p.cluster.StartContainersDone(); err != nil {
		slog.Error("cluster: the container start marker could not be removed; the next start asks the projects to start again", "err", err)
	}
	slog.Info(fmt.Sprintf("cluster: this node starts as the writer; %d container project(s) start again", n))
}

// containerCap is an account's max_containers, or for a while after a plan
// ended that plan's (keptPlan). It resolves the tier strictly: the runtime
// starts and stops projects on this answer, so an unknown plan is an error,
// never a guess.
func (p *provider) containerCap(owner string) (int, error) {
	acc, err := p.accounts.ByID(owner)
	if errors.Is(err, account.ErrNotFound) {
		return 0, nil // no account, no containers
	}
	if err != nil {
		return 0, err
	}
	t, end, err := p.strictPlan(acc)
	if err != nil {
		return 0, err
	}
	if err := p.trackPlan(acc, t, end); err != nil {
		return 0, err
	}
	kept, ok, err := p.keptPlan(acc)
	if err != nil {
		return 0, err
	}
	if ok {
		return max(t.MaxContainers, kept.MaxContainers), nil
	}
	return t.MaxContainers, nil
}
