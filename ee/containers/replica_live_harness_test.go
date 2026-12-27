//go:build ee

// The harness of the tests against a real Engine and a real MySQL: two or three
// nodes in one process. It runs inside a container that has the Engine's socket
// and one volume for each node's data folder (/sbl/a, /sbl/b, /sbl/c), and in
// the host's process namespace, because one test kills a server.

package containers

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster"
	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/ee/dbexec"
	"github.com/ittrail/sitebin.io/internal/analytics"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

const (
	// lvSite and lvOther are the view ids of the projects; lvOther sorts first.
	lvSite  = "sbliveaaaaaaaaaaaaaaaaaaaa"
	lvOther = "sblive2aaaaaaaaaaaaaaaaaaa"
	lvRoot  = "rootpassword"
	lvWait  = 5 * time.Minute
)

// lvIDs are the nodes' ids, which label what each one makes. They are eight
// bytes, so that the names of two nodes' replicas differ.
var lvIDs = map[string]string{"a": "sblive-a", "b": "sblive-b", "c": "sblive-c"}

func lvOurs(labels map[string]string) bool {
	n := labels[labelNode]
	return n == lvIDs["a"] || n == lvIDs["b"] || n == lvIDs["c"]
}

// lvEngine is the real Engine, which shows these nodes only what they made, and
// counts the clones.
type lvEngine struct {
	*Client
	clones atomic.Int32
	nets   atomic.Uint32
}

// NetworkCreate is the product's with a subnet of the harness's own. An
// Engine's default address pools hold about 30 networks, which other projects
// on the same host use up, and a test needs some of its own at once.
func (e *lvEngine) NetworkCreate(ctx context.Context, name string, internal bool, labels, options map[string]string) error {
	for {
		n := e.nets.Add(1)
		body := map[string]any{"Name": name, "Driver": "bridge", "Internal": internal, "Labels": labels, "Options": options,
			"IPAM": map[string]any{"Config": []map[string]string{{"Subnet": fmt.Sprintf("10.231.%d.0/24", n%256)}}}}
		err := e.do(ctx, "POST", "/networks/create", nil, body, nil)
		if err == nil || n >= 256 || !strings.Contains(err.Error(), "overlaps") {
			return err
		}
	}
}

func (e *lvEngine) ContainerList(ctx context.Context, labels ...string) ([]ContainerSummary, error) {
	l, err := e.Client.ContainerList(ctx, labels...)
	return slices.DeleteFunc(l, func(c ContainerSummary) bool { return !lvOurs(c.Labels) }), err
}

func (e *lvEngine) NetworkList(ctx context.Context, labels ...string) ([]NetworkSummary, error) {
	l, err := e.Client.NetworkList(ctx, labels...)
	return slices.DeleteFunc(l, func(n NetworkSummary) bool { return !lvOurs(n.Labels) }), err
}

func (e *lvEngine) Exec(ctx context.Context, container string, c dbexec.Cmd) (int, error) {
	if bytes.Contains(c.Stdin, []byte("CLONE INSTANCE")) || strings.Contains(strings.Join(c.Argv, " "), "CLONE INSTANCE") {
		e.clones.Add(1)
	}
	return e.Client.Exec(ctx, container, c)
}

// ---- the link between two nodes ----

// lvProxy stands where the writer's cluster address is, so that a test can cut
// the way to it or make it slow.
type lvProxy struct {
	ln     net.Listener
	to     string
	mu     sync.Mutex
	rate   int // bytes a second, 0 for no limit
	cut    bool
	conns  map[net.Conn]bool
	served atomic.Int64
}

func lvListen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

func lvNewProxy(t *testing.T, to string) *lvProxy {
	p := &lvProxy{ln: lvListen(t), to: to, conns: map[net.Conn]bool{}}
	t.Cleanup(func() { p.ln.Close(); p.setCut(true) })
	go func() {
		for {
			c, err := p.ln.Accept()
			if err != nil {
				return
			}
			go p.serve(c)
		}
	}()
	return p
}

func (p *lvProxy) serve(c net.Conn) {
	d, err := net.Dial("tcp", p.to)
	p.mu.Lock()
	if err != nil || p.cut {
		p.mu.Unlock()
		c.Close()
		if d != nil {
			d.Close()
		}
		return
	}
	p.conns[c], p.conns[d] = true, true
	p.mu.Unlock()
	pipe := func(dst, src net.Conn) {
		buf := make([]byte, 16<<10)
		for {
			n, err := src.Read(buf)
			if n > 0 {
				p.mu.Lock()
				rate := p.rate
				p.mu.Unlock()
				if rate > 0 {
					time.Sleep(time.Duration(n) * time.Second / time.Duration(rate))
				}
				if _, werr := dst.Write(buf[:n]); werr != nil {
					break
				}
				p.served.Add(int64(n))
			}
			if err != nil {
				break
			}
		}
		if t, ok := dst.(*net.TCPConn); ok {
			t.CloseWrite()
		}
	}
	go pipe(d, c)
	pipe(c, d)
}

func (p *lvProxy) setRate(bytesPerSecond int) { p.mu.Lock(); p.rate = bytesPerSecond; p.mu.Unlock() }

func (p *lvProxy) setCut(cut bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cut = cut
	if !cut {
		return
	}
	for c := range p.conns {
		c.Close()
	}
	clear(p.conns)
}

// lvLink is a cluster of the product's own nodes in which one node is the writer
// and the two others follow it. It carries the database streams, with the
// product's code; which node runs projects is the test's to say.
type lvLink struct {
	writer    *cluster.Node
	followers map[string]*cluster.Node
	proxy     *lvProxy
}

func (l *lv) link(writer string) *lvLink {
	l.t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	if k := l.links[writer]; k != nil {
		return k
	}
	t := l.t
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	opts := cluster.Options{Version: "1.3.0", PollEvery: time.Second, Logger: quiet}
	free := func() string {
		ln := lvListen(t)
		defer ln.Close()
		return ln.Addr().String()
	}
	listen := free()
	k := &lvLink{followers: map[string]*cluster.Node{}, proxy: lvNewProxy(t, listen)}
	dir := t.TempDir()
	address := k.proxy.ln.Addr().String()
	if _, err := cluster.Init(dir, cluster.InitOptions{Name: "node-" + writer, Address: address, Version: opts.Version, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, cluster.SecretFile), l.secret, 0o600); err != nil {
		t.Fatal(err)
	}
	// Boot mounts the routes; it joins by itself where the folder has no state.
	start := func(dir string, env map[string]string) *cluster.Node {
		ctx, cancel := context.WithCancel(context.Background())
		n, err := cluster.Boot(ctx, dir, func(k string) string { return env[k] }, opts)
		if err != nil || n == nil {
			cancel()
			t.Fatalf("a node of the link: %v, %v", n, err)
		}
		t.Cleanup(func() { cancel(); <-n.Done() })
		return n
	}
	k.writer = start(dir, map[string]string{"SITEBIN_CLUSTER_LISTEN": listen})
	k.writer.SetDatabaseSource(l.source(writer))
	for name := range lvIDs {
		if name == writer {
			continue
		}
		tok, _, err := cluster.CreateToken(dir, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		k.followers[name] = start(t.TempDir(), map[string]string{"SITEBIN_CLUSTER_LISTEN": free(),
			"SITEBIN_CLUSTER_JOIN": address, "SITEBIN_CLUSTER_JOIN_TOKEN": tok, "SITEBIN_CLUSTER_NAME": "node-" + name})
	}
	l.links[writer] = k
	return k
}

// source is the writer's way to its projects' databases, as the provider wires
// it.
func (l *lv) source(writer string) func(context.Context, string, string) (net.Conn, string, error) {
	return func(ctx context.Context, site, service string) (net.Conn, string, error) {
		mgr := l.nodes[writer].manager()
		if mgr == nil {
			return nil, "", &cluster.UnavailableError{Reason: dbreplica.ReasonStopped}
		}
		src, why, err := mgr.ReplicationReady(ctx, site, service)
		if err == nil && why != "" {
			err = &cluster.UnavailableError{Reason: why}
		}
		if err != nil {
			return nil, "", err
		}
		var d net.Dialer
		c, err := d.DialContext(ctx, "tcp", src.Addr)
		return c, src.Server, err
	}
}

// ---- the nodes ----

type lv struct {
	t      *testing.T
	eng    *lvEngine
	secret []byte
	sites  *fakeSites // the record of the sites, which a cluster replicates
	nodes  map[string]*lvNode

	mu     sync.Mutex
	links  map[string]*lvLink
	writer string
	epoch  uint64
	kind   string
}

type lvNode struct {
	l    *lv
	name string
	dir  string
	core *writerSites

	mu       sync.Mutex
	mgr      *Manager
	rep      *ReplicaManager
	stop     func()
	handover bool
	noFlags  bool       // databases get no settings for a replica
	copying  sync.Mutex // one copy of files to this node at a time
	memoryMB int        // the services' memory limit as this node's replicas read it, 0 for the project's own
	step     func(what string) error
	statuses []dbreplica.Status
	seen     []string // every state and reason a status had, in order
	ready    []string
}

func (n *lvNode) manager() *Manager {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.mgr
}

func (n *lvNode) replicas() *ReplicaManager {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.rep
}

func newLive(t *testing.T) *lv {
	t.Helper()
	if os.Getenv("CONTAINER_LIVE_TEST") == "" {
		t.Skip("set CONTAINER_LIVE_TEST to run against a real Engine and MySQL")
	}
	client, err := NewClient("unix:///var/run/docker.sock")
	if err != nil {
		t.Fatal(err)
	}
	every, soon, mark, receive := replicaEvery, replicaSoon, markEvery, receiveEvery
	replicaEvery, replicaSoon, markEvery, receiveEvery = 10*time.Second, 2*time.Second, 8*time.Second, 8*time.Second
	t.Cleanup(func() { replicaEvery, replicaSoon, markEvery, receiveEvery = every, soon, mark, receive })
	l := &lv{t: t, eng: &lvEngine{Client: client}, secret: make([]byte, 32), sites: newFakeSites(),
		nodes: map[string]*lvNode{}, links: map[string]*lvLink{}, epoch: 1, kind: "init"}
	rand.Read(l.secret)
	l.removeObjects("")
	for name := range lvIDs {
		dir := "/sbl/" + name
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("the data folder of node %s: %v", name, err)
		}
		for _, e := range entries {
			if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
				t.Fatal(err)
			}
		}
		for _, d := range []string{"cluster/node", "sites"} {
			if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		st, err := store.New(dir, "sitebin.test", 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		l.nodes[name] = &lvNode{l: l, name: name, dir: dir, core: &writerSites{st: st,
			restoringSites: &restoringSites{fakeSites: l.sites, pending: map[string][]ext.PendingDatabase{}}}}
	}
	t.Cleanup(func() {
		if t.Failed() {
			l.dump()
		}
		for _, n := range l.nodes {
			n.halt()
		}
		l.removeObjects("")
	})
	return l
}

// removeObjects takes away the containers and networks of one node, or of all.
func (l *lv) removeObjects(node string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	for name, id := range lvIDs {
		if node != "" && node != name {
			continue
		}
		for _, label := range []string{labelManaged, labelReplica} {
			if _, err := removeLabelled(ctx, l.eng, label, id, false, selfOrDetect("")); err != nil {
				l.t.Logf("clean-up of node %s: %v", name, err)
			}
		}
	}
}

func (l *lv) config(n *lvNode, writer bool) Config {
	return Config{DockerHost: "unix:///var/run/docker.sock", DataDir: n.dir, Node: lvIDs[n.name],
		MemoryMB: 512, CPUs: 2, Pids: 512, Writer: func() bool { return writer }}
}

func (l *lv) epochNow() (uint64, string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.epoch, l.kind
}

// write makes n the writer: its projects run.
func (l *lv) write(n *lvNode, kind string) {
	l.t.Helper()
	n.halt()
	l.mu.Lock()
	if kind != "" {
		l.epoch++
		l.kind = kind
	}
	l.writer = n.name
	l.mu.Unlock()
	link := l.link(n.name)
	cfg := l.config(n, true)
	cfg.Databases = DatabaseConfig{On: !n.noFlags, Secret: l.secret, OpenStreams: link.writer.OpenDatabaseStreams}
	cfg.Streams = DatabaseStreams{Close: link.writer.CloseDatabaseStreams, Drain: link.writer.DrainDatabaseStreams, Connected: link.writer.HasDatabaseStream}
	cfg.Epoch = l.epochNow
	cfg.MarkReady = func(site string) {
		n.mu.Lock()
		defer n.mu.Unlock()
		n.ready = append(n.ready, site)
	}
	cfg.SetAside = func() (map[string]bool, error) { return nil, nil }
	m := newManager(cfg, l.eng, n.core, func(string) (int, error) { return 100, nil })
	m.takes.step = func(what string) error {
		n.mu.Lock()
		step := n.step
		n.mu.Unlock()
		if step != nil {
			return step(what)
		}
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); m.Run(ctx) }()
	// A new writer asks every project that should run to start again, once its
	// runtime runs: the old writer stopped them, each keeping what it had
	// applied.
	if kind != "" {
		l.restartProjects(m)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.mgr = m
	n.stop = func() {
		cancel()
		select {
		case <-done:
		case <-time.After(time.Minute):
			l.t.Errorf("the manager of node %s did not end", n.name)
		}
		for range 100 { // what it had under way ends with ctx
			m.mu.Lock()
			under := len(m.busy)
			m.mu.Unlock()
			if under == 0 {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
}

// restartProjects is what the core does for a new writer
// (ext.SiteService.RestartContainers).
func (l *lv) restartProjects(m *Manager) {
	l.t.Helper()
	all, err := l.sites.ContainerSites()
	if err != nil {
		l.t.Fatal(err)
	}
	for _, cs := range all {
		if !wanted(cs) {
			continue
		}
		l.sites.update(cs.ViewID, func(cs *ext.ContainerSite) {
			cs.RestartSeq++
			cs.Observed.Status, cs.Observed.Message = store.ContainerStarting, ""
		})
		m.Kick(cs.ViewID)
	}
}

// follow makes n a follower of whoever writes; off is its own setting.
func (l *lv) follow(n *lvNode, off bool) {
	l.t.Helper()
	n.halt()
	writer := func() string { l.mu.Lock(); defer l.mu.Unlock(); return l.writer }
	cfg := ReplicaConfig{
		Config: l.config(n, false), Secret: l.secret, Off: off,
		Dial: func(ctx context.Context, site, service string, use dbreplica.StreamUse) (net.Conn, string, error) {
			return l.link(writer()).followers[n.name].DialDatabase(ctx, site, service, use)
		},
		Recheck: func(site string) { time.AfterFunc(time.Second, func() { l.copyFiles(n, site) }) },
		Queued:  func(string) bool { return false },
		SiteGone: func(string) (bool, error) {
			return false, nil
		},
		Known: func(string) error { return nil },
		Epoch: func() uint64 { e, _ := l.epochNow(); return e },
		Report: func(s []dbreplica.Status) {
			n.mu.Lock()
			defer n.mu.Unlock()
			for _, st := range s {
				is := strings.TrimSpace(st.Site + " " + st.Service + " " + string(st.State) + " " + string(st.Reason))
				if !slices.ContainsFunc(n.statuses, func(o dbreplica.Status) bool {
					return o.Site == st.Site && o.Service == st.Service && o.State == st.State && o.Reason == st.Reason
				}) {
					n.seen = append(n.seen, is)
					l.t.Logf("node %s: %s", n.name, is)
				}
			}
			n.statuses = slices.Clone(s)
		},
		Handover:   func() bool { n.mu.Lock(); defer n.mu.Unlock(); return n.handover },
		FreeDisk:   func() (uint64, error) { return analytics.DiskFree(n.dir) },
		FreeMemory: lvFreeMemory,
	}
	m, err := newReplicas(cfg, l.eng, lvSeen{n.core, n})
	if err != nil {
		l.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); m.Run(ctx) }()
	n.mu.Lock()
	defer n.mu.Unlock()
	n.rep, n.statuses = m, nil
	n.stop = func() {
		cancel()
		<-done
		cctx, end := context.WithTimeout(context.Background(), time.Minute)
		defer end()
		if err := m.Close(cctx); err != nil {
			l.t.Error(err)
		}
	}
}

// lvSeen is the sites as a follower's replicas read them: with the memory limit
// a test lowers on that node alone. Lowered for the writer too, it would end the
// database that has to make the load.
type lvSeen struct {
	*writerSites
	n *lvNode
}

func (s lvSeen) ContainerSite(id string) (ext.ContainerSite, error) {
	cs, err := s.writerSites.ContainerSite(id)
	s.n.mu.Lock()
	defer s.n.mu.Unlock()
	if err == nil && s.n.memoryMB > 0 {
		cs.Limits = map[string]ext.ContainerLimits{"db": {MemoryMB: s.n.memoryMB}}
	}
	return cs, err
}

// halt is the end of Sitebin on the node. Its containers go on.
func (n *lvNode) halt() {
	n.mu.Lock()
	stop := n.stop
	n.stop, n.mgr, n.rep = nil, nil, nil
	n.mu.Unlock()
	if stop != nil {
		stop()
	}
}

// die is the node's host going away: Sitebin and every container.
func (l *lv) die(n *lvNode) {
	n.halt()
	l.removeObjects(n.name)
}

func lvFreeMemory() (uint64, error) {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, err
	}
	for line := range strings.Lines(string(b)) {
		if f := strings.Fields(line); len(f) > 1 && f[0] == "MemAvailable:" {
			kb, err := strconv.ParseUint(f[1], 10, 64)
			return kb << 10, err
		}
	}
	return 0, errors.New("no MemAvailable")
}

// copyFiles is the file replication of a site: what the records do not leave out
// is copied from the writer, the rest is deleted.
func (l *lv) copyFiles(n *lvNode, site string) {
	l.mu.Lock()
	from := l.nodes[l.writer]
	l.mu.Unlock()
	if from == nil || from == n || n.replicas() == nil {
		return
	}
	n.copying.Lock()
	defer n.copying.Unlock()
	out, err := dbreplica.Excluded(n.dir, site)
	if err != nil {
		l.t.Logf("node %s: the folders to leave out: %v", n.name, err)
		return
	}
	cs := l.sites.get(site)
	c := repl.SiteCopy{LeftOut: out}
	for _, s := range cs.Observed.Services {
		for _, v := range s.Volumes {
			folder, _, _ := strings.Cut(v, ":")
			dst := filepath.Join(n.dir, "sites", site, "files", folder)
			if slices.Contains(out, folder) {
				os.RemoveAll(dst)
				continue
			}
			if lvCopyDir(filepath.Join(from.dir, "sites", site, "files", folder), dst) == nil {
				c.Folders = append(c.Folders, folder)
			}
		}
	}
	if m := n.replicas(); m != nil {
		m.Applied(site, c)
	}
	// What a record came to leave out while this copy was made is not to stay:
	// the next copy removes it, and one may not be asked for.
	if now, err := dbreplica.Excluded(n.dir, site); err == nil {
		for _, folder := range now {
			if !slices.Contains(out, folder) {
				os.RemoveAll(filepath.Join(n.dir, "sites", site, "files", folder))
			}
		}
	}
}

func lvCopyDir(from, to string) error {
	if err := os.RemoveAll(to); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return err
	}
	out, err := exec.Command("cp", "-a", from, to).CombinedOutput()
	if err != nil {
		return fmt.Errorf("cp %s: %w: %s", from, err, out)
	}
	return nil
}

// ---- sites ----

// add is a new project on the writer, and waits until it runs.
func (l *lv) add(id, compose string) {
	l.t.Helper()
	l.sites.add(id, "owner", compose)
	for _, n := range l.nodes {
		b, err := json.Marshal(store.Meta{ID: id, EditID: strings.Repeat("e", 26), Mode: store.ModeContainer, Container: &store.ContainerMeta{}})
		if err == nil {
			err = os.MkdirAll(filepath.Join(n.dir, "sites", id, "files"), 0o755)
		}
		if err == nil {
			err = os.WriteFile(filepath.Join(n.dir, "sites", id, "meta.json"), b, 0o600)
		}
		if err != nil {
			l.t.Fatal(err)
		}
	}
	l.kick(id)
	l.running(id, "db")
}

func (l *lv) writerNode() *lvNode {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.nodes[l.writer]
}

func (l *lv) kick(id string) {
	if m := l.writerNode().manager(); m != nil {
		m.Kick(id)
	}
}

// running waits until the writer runs the project and its database answers.
func (l *lv) running(id, service string) {
	l.t.Helper()
	l.until("the project "+id, lvWait, func() bool {
		if l.sites.get(id).Observed.Status != "running" {
			return false
		}
		// Over TCP: the server the image's entrypoint starts to set up a new
		// folder answers on the socket only, and ends again.
		_, err := l.trySQL(containerName(id, service), "SELECT 1 FROM information_schema.schemata WHERE schema_name='appdb'",
			"--protocol=TCP", "-h127.0.0.1")
		return err == nil
	})
}

// restart has the writer start the project anew.
func (l *lv) restart(id, service string) {
	l.t.Helper()
	before := l.inspect(containerName(id, service)).State.StartedAt
	l.sites.update(id, func(cs *ext.ContainerSite) { cs.RestartSeq++ })
	l.kick(id)
	l.until("the restart of "+id, lvWait, func() bool {
		in, err := l.eng.ContainerInspect(context.Background(), containerName(id, service))
		return err == nil && in.State.Running && !in.State.StartedAt.Equal(before)
	})
	l.running(id, service)
}

// ---- the servers ----

func (l *lv) trySQL(container, statement string, options ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var out, errs bytes.Buffer
	code, err := l.eng.Client.Exec(ctx, container, dbexec.Cmd{
		Argv:   append([]string{"mysql", "-uroot", "-p" + lvRoot, "--default-character-set=utf8mb4", "-N", "-B", "-e", statement}, options...),
		Stdout: &out, Stderr: &errs,
	})
	if err == nil && code != 0 {
		err = fmt.Errorf("mysql ended with %d: %s", code, errs.String())
	}
	return strings.TrimSpace(out.String()), err
}

func (l *lv) sql(container, statement string) string {
	l.t.Helper()
	out, err := l.trySQL(container, statement)
	if err != nil {
		l.t.Fatalf("%s: %s: %v", container, statement, err)
	}
	return out
}

// db is the writer's container of a site's database.
func (l *lv) db(site string) string { return containerName(site, "db") }

// replica is a node's container of the replica.
func lvReplica(n *lvNode, site, service string) string {
	return replicaName(site, service, lvIDs[n.name])
}

func (l *lv) inspect(name string) Inspect {
	l.t.Helper()
	in, err := l.eng.ContainerInspect(context.Background(), name)
	if err != nil {
		l.t.Fatalf("inspect %s: %v", name, err)
	}
	return in
}

func (l *lv) post(path string) {
	l.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := l.eng.do(ctx, "POST", path, nil, nil, nil); err != nil {
		l.t.Fatalf("POST %s: %v", path, err)
	}
}

// kill ends a container's first process with SIGKILL, as the kernel would: the
// Engine's own kill counts as a stop by hand, after which nothing starts it.
func (l *lv) kill(name string) {
	l.t.Helper()
	var in struct{ State struct{ Pid int } }
	if err := l.eng.do(context.Background(), "GET", "/containers/"+name+"/json", nil, nil, &in); err != nil || in.State.Pid <= 1 {
		l.t.Fatalf("the process of %s: %d, %v", name, in.State.Pid, err)
	}
	p, err := os.FindProcess(in.State.Pid)
	if err == nil {
		err = p.Kill()
	}
	if err != nil {
		l.t.Fatalf("kill %s: %v", name, err)
	}
}

func (l *lv) table(site string) {
	l.t.Helper()
	l.sql(l.db(site), "CREATE TABLE appdb.t (id BIGINT AUTO_INCREMENT PRIMARY KEY, n BIGINT NOT NULL, KEY (n)); CREATE TABLE appdb.big (id BIGINT AUTO_INCREMENT PRIMARY KEY, d LONGBLOB)")
}

// insert commits one transaction for each number.
func (l *lv) insert(container string, from, to int) {
	l.t.Helper()
	var b strings.Builder
	for i := from; i <= to; i++ {
		fmt.Fprintf(&b, "INSERT INTO appdb.t(n) VALUES(%d);", i)
	}
	l.sql(container, b.String())
}

// big commits one transaction of mb MiB.
func (l *lv) big(container string, mb int) error {
	_, err := l.trySQL(container, fmt.Sprintf("INSERT INTO appdb.big(d) WITH RECURSIVE s(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM s WHERE i<%d) SELECT REPEAT('x',1048576) FROM s", mb))
	return err
}

// rows is every n of appdb.t and how often it is there.
func (l *lv) rows(container string) map[int]int {
	l.t.Helper()
	out := map[int]int{}
	for line := range strings.Lines(l.sql(container, "SELECT n, COUNT(*) FROM appdb.t GROUP BY n")) {
		f := strings.Fields(line)
		n, _ := strconv.Atoi(f[0])
		c, _ := strconv.Atoi(f[1])
		out[n] = c
	}
	return out
}

// once fails unless each of these is there exactly once.
func (l *lv) once(container string, want []int) {
	l.t.Helper()
	have := l.rows(container)
	var missing, doubled []int
	for _, n := range want {
		switch {
		case have[n] == 0:
			missing = append(missing, n)
		case have[n] > 1:
			doubled = append(doubled, n)
		}
	}
	if len(missing)+len(doubled) > 0 {
		l.t.Fatalf("%s: %d of %d rows are missing (%v), %d are there twice (%v)", container, len(missing), len(want), head(missing), len(doubled), head(doubled))
	}
}

func head(s []int) []int { return s[:min(len(s), 10)] }

func lvRange(from, to int) []int {
	var out []int
	for i := from; i <= to; i++ {
		out = append(out, i)
	}
	return out
}

// load is a client in the database's container that commits one row after the
// other until stopped or refused, and says which were acknowledged.
type load struct {
	l         *lv
	container string
	mu        sync.Mutex
	got       bytes.Buffer
	done      chan struct{}
}

func (w *load) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.got.Write(p)
}

func (w *load) acked() []int {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []int
	for line := range strings.Lines(w.got.String()) {
		if strings.HasSuffix(line, "\n") {
			if n, err := strconv.Atoi(strings.TrimSpace(line)); err == nil {
				out = append(out, n)
			}
		}
	}
	return out
}

func (l *lv) load(container string, from int) *load {
	l.t.Helper()
	w := &load{l: l, container: container, done: make(chan struct{})}
	l.sql(container, "SELECT 1")
	script := `i=$1; rm -f /tmp/sblive-stop; while [ ! -e /tmp/sblive-stop ]; do mysql -uroot -p` + lvRoot +
		` -e "INSERT INTO appdb.t(n) VALUES($i)" 2>/dev/null || exit 0; echo $i; i=$((i+1)); done`
	go func() {
		defer close(w.done)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		// The end of the container ends it with an error.
		l.eng.Client.Exec(ctx, container, dbexec.Cmd{Argv: []string{"sh", "-c", script, "sh", strconv.Itoa(from)}, Stdout: w, Stderr: io.Discard})
	}()
	l.until("the load", time.Minute, func() bool { return len(w.acked()) > 5 })
	return w
}

// end stops the load, if it still runs, and returns what was acknowledged.
func (w *load) end() []int {
	w.l.t.Helper()
	w.l.trySQL(w.container, "SELECT 1")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	w.l.eng.Client.Exec(ctx, w.container, dbexec.Cmd{Argv: []string{"touch", "/tmp/sblive-stop"}, Stdout: io.Discard, Stderr: io.Discard})
	select {
	case <-w.done:
	case <-time.After(time.Minute):
		w.l.t.Fatal("the load did not end")
	}
	return w.acked()
}

// ---- waiting ----

func (l *lv) until(what string, within time.Duration, cond func() bool) {
	l.t.Helper()
	start := time.Now()
	for !cond() {
		if time.Since(start) > within {
			l.t.Fatalf("waited %v for %s", within, what)
		}
		time.Sleep(500 * time.Millisecond)
	}
	if d := time.Since(start); d > 10*time.Second {
		l.t.Logf("%s after %v", what, d.Round(time.Second))
	}
}

func lvRecord(n *lvNode, site string) dbreplica.Record {
	r, _, _ := dbreplica.Load(n.dir, site, "db")
	return r
}

// replicated waits until the node has a replica in order, whose files were let
// go.
func (l *lv) replicated(n *lvNode, site string) {
	l.t.Helper()
	l.until("the replica on node "+n.name, lvWait, func() bool {
		r := lvRecord(n, site)
		// A follower that got its copy before the writer had made the database
		// waits for the next one. The product's file replication sends one with
		// every change; the stand-in only when it is asked.
		if r.Reason == dbreplica.ReasonEmpty {
			l.copyFiles(n, site)
		}
		return r.Use == dbreplica.UseReplica && r.Exclude && r.State == dbreplica.Replicating
	})
}

func (l *lv) executed(container string) (gtidSet, error) {
	out, err := l.trySQL(container, "SELECT REPLACE(@@GLOBAL.gtid_executed, '\\n', '')")
	if err != nil {
		return nil, err
	}
	return parseGTIDs(strings.ReplaceAll(out, `\n`, ""))
}

// caughtUp waits until the replica has everything the writer has.
func (l *lv) caughtUp(n *lvNode, site, service string) {
	l.t.Helper()
	want, err := l.executed(containerName(site, service))
	if err != nil {
		l.t.Fatal(err)
	}
	l.until("the replica of node "+n.name+" to catch up", lvWait, func() bool {
		has, err := l.executed(lvReplica(n, site, service))
		return err == nil && has.has(want)
	})
}

func (n *lvNode) sawState(part string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.ContainsFunc(n.seen, func(s string) bool { return strings.Contains(s, part) })
}

// ---- a change of the writer ----

// switchover is a planned change from the writer to a follower, in the order of
// the cluster's: the projects stop, the target waits for the last transaction,
// the old writer keeps its databases as replicas.
func (l *lv) switchover(to *lvNode) {
	l.t.Helper()
	from := l.writerNode()
	to.mu.Lock()
	to.handover = true
	to.mu.Unlock()
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	m := from.manager()
	if err := m.Suspend(ctx); err != nil {
		l.t.Fatalf("suspend: %v", err)
	}
	all, err := l.sites.ContainerSites()
	if err != nil {
		l.t.Fatal(err)
	}
	for _, cs := range all {
		l.copyFiles(to, cs.ViewID)
	}
	if err := to.replicas().CheckCheckpoints(ctx); err != nil {
		l.t.Fatalf("the target of the switchover: %v", err)
	}
	to.halt()
	from.halt()
	cfg := l.config(from, false)
	cfg.Databases = DatabaseConfig{On: true, Secret: l.secret}
	cfg.SetAside = func() (map[string]bool, error) { return nil, nil }
	if err := keepDatabases(ctx, cfg, all, l.eng, realKeepOps()); err != nil {
		l.t.Fatalf("the old writer keeps its databases: %v", err)
	}
	to.mu.Lock()
	to.handover = false
	to.mu.Unlock()
	l.write(to, "switchover")
	for _, cs := range all {
		l.running(cs.ViewID, "db")
	}
	l.follow(from, false)
	l.t.Logf("switchover from %s to %s took %v", from.name, to.name, time.Since(start).Round(time.Second))
}

// promote is an emergency: the writer's host is gone, and a follower takes over.
func (l *lv) promote(to *lvNode, service string) {
	l.t.Helper()
	l.die(l.writerNode())
	start := time.Now()
	l.write(to, "promote")
	all, _ := l.sites.ContainerSites()
	for _, cs := range all {
		l.running(cs.ViewID, service)
	}
	l.t.Logf("promotion of %s took %v", to.name, time.Since(start).Round(time.Second))
}

// pair is the start of most tests: node a writes a project with a table and ten
// rows, and node b has its replica.
func pair(t *testing.T) (l *lv, a, b *lvNode) {
	t.Helper()
	l = newLive(t)
	a, b = l.nodes["a"], l.nodes["b"]
	l.write(a, "")
	l.add(lvSite, oneDatabase)
	l.table(lvSite)
	l.insert(l.db(lvSite), 1, 10)
	l.follow(b, false)
	l.replicated(b, lvSite)
	return l, a, b
}

// dump says what there is when a test failed.
func (l *lv) dump() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for name, n := range l.nodes {
		recs := dbreplica.ListSite(n.dir, lvSite)
		l.t.Logf("node %s: records %+v; states %v", name, recs.Records, n.seen)
	}
	all, err := l.sites.ContainerSites()
	for _, cs := range all {
		l.t.Logf("site %s: %+v", cs.ViewID, cs.Observed)
	}
	list, lerr := l.eng.ContainerList(ctx)
	l.t.Log(err, lerr)
	for _, c := range list {
		logs, _ := l.eng.ContainerLogs(ctx, c.ID, 25)
		l.t.Logf("---- %s %s\n%s", summaryName(c), c.State, logs)
	}
}
