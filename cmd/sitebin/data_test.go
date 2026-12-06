package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/auth"
	"github.com/ittrail/sitebin.io/internal/caddygen"
	"github.com/ittrail/sitebin.io/internal/config"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/httpapi"
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/storetest"
	"github.com/ittrail/sitebin.io/web"
)

// dataConfig is the configuration config.Load makes for a data dir, with
// env on top. Domain verification is off, so attaching a domain asks no DNS.
func dataConfig(t *testing.T, dir string, env map[string]string) config.Config {
	t.Helper()
	vars := map[string]string{
		"SITEBIN_BASE_DOMAIN":         "sitebin.example",
		"SITEBIN_VIEW_DOMAIN":         "sites.example",
		"SITEBIN_DATA_DIR":            dir,
		"SITEBIN_HTTP_ONLY":           "true",
		"SITEBIN_DOMAIN_VERIFICATION": "off",
		"SITEBIN_LOCK_RETENTION_DAYS": "30",
	}
	maps.Copy(vars, env)
	cfg, err := config.Load(func(k string) string { return vars[k] })
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// fakeBooter is a provider's ext.ClusterBooter: a node of a cluster, as the
// writer or as a follower. It records what the store's hook told it.
type fakeBooter struct {
	clustered, follower bool

	mu    sync.Mutex
	heard []string
}

func (b *fakeBooter) Clustered() bool { return b.clustered }
func (b *fakeBooter) Follower() bool  { return b.follower }
func (b *fakeBooter) UnitChanged(unit string, fast bool) {
	b.mu.Lock()
	b.heard = append(b.heard, unit)
	b.mu.Unlock()
}
func (b *fakeBooter) Ended() <-chan error     { return nil }
func (b *fakeBooter) Drain(time.Duration)     {}
func (b *fakeBooter) units() []string         { b.mu.Lock(); defer b.mu.Unlock(); return slices.Clone(b.heard) }
func (b *fakeBooter) heardUnit(u string) bool { return slices.Contains(b.units(), u) }

// clusterExt is a provider whose Boot started a cluster node.
type clusterExt struct {
	ext.Provider
	*fakeBooter
}

// shapeOf is a data dir's tree without what is random or dated: each path's
// type, size and permission bits.
func shapeOf(t *testing.T, dir string) map[string]storetest.Node {
	t.Helper()
	out := map[string]storetest.Node{}
	for p, n := range storetest.Take(t, dir, storetest.Options{}) {
		out[p] = storetest.Node{Type: n.Type, Size: n.Size, Mode: n.Mode}
	}
	return out
}

// writeSecret writes a 32-byte instance secret, as a writer's first start
// (and then replication) leaves it.
func writeSecret(t *testing.T, dir string) []byte {
	t.Helper()
	b := make([]byte, 32)
	rand.Read(b)
	if err := os.WriteFile(filepath.Join(dir, ".secret"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	return b
}

// checkConfigured fails unless st carries what configureStore sets from cfg:
// the lock retention, the view domain reserved, and the domain verifier.
func checkConfigured(t *testing.T, st *store.Store, cfg config.Config) {
	t.Helper()
	if got := st.LockRetention(); got != cfg.LockRetention {
		t.Errorf("lock retention = %v, want %v", got, cfg.LockRetention)
	}
	if st.Follower() {
		return // a follower's store adds no domain; the rest is the same call
	}
	site, _, err := st.Create()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AddDomain(site, "shop.sites.example"); !errors.Is(err, store.ErrBadDomain) {
		t.Errorf("a name under the view domain: err = %v, want it reserved", err)
	}
	// SITEBIN_DOMAIN_VERIFICATION=off: the trusting verifier attaches at once.
	if err := st.AddDomain(site, "shop.example.org"); err != nil {
		t.Fatal(err)
	}
	got, err := st.ByViewID(site.ViewID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(got.Meta.CustomDomains, "shop.example.org") {
		t.Errorf("custom domains = %v: the verifier is not the trusting one", got.Meta.CustomDomains)
	}
}

// Without a booter, prepareData makes exactly what serve() made before it:
// store.New's folders and .secret, nothing else, and a store configured as
// mustStore configures one.
func TestPrepareDataSingleInstanceUnchanged(t *testing.T) {
	// The reference: the calls serve() made before this change.
	today := t.TempDir()
	if _, err := store.New(today, "sitebin.example", 1<<20, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := auth.LoadOrCreateSecret(filepath.Join(today, ".secret")); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	cfg := dataConfig(t, dir, nil)
	st, secret, err := prepareData(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, want := shapeOf(t, dir), shapeOf(t, today)
	if !maps.Equal(got, want) {
		t.Fatalf("data dir = %v, want %v", got, want)
	}
	for _, p := range []string{".secret", "sites", "edit-index", "domain-index", "path-index", "address-index"} {
		if _, ok := got[p]; !ok {
			t.Errorf("%s is missing", p)
		}
	}
	if len(got) != 6 {
		t.Errorf("data dir holds %d entries, want 6: %v", len(got), got)
	}
	onDisk, err := os.ReadFile(filepath.Join(dir, ".secret"))
	if err != nil || !bytes.Equal(onDisk, secret) || len(secret) != 32 {
		t.Fatalf("secret %x, .secret %x (%v)", secret, onDisk, err)
	}
	// A second start keeps the secret.
	if _, again, err := prepareData(cfg, nil); err != nil || !bytes.Equal(again, secret) {
		t.Fatalf("second start: secret %x, %v; want the first one", again, err)
	}
	if st.Follower() {
		t.Fatal("a single instance's store is in follower mode")
	}
	checkConfigured(t, st, cfg)
}

// A follower's store opens in follower mode and the secret is only read:
// the data dir is not changed by a single byte, and a missing .secret is an
// error that names it.
func TestPrepareDataFollower(t *testing.T) {
	dir := t.TempDir()
	cfg := dataConfig(t, dir, nil)
	// The follower's copy as replication left it: a site and the secret.
	w, err := store.New(dir, cfg.BaseDomain, cfg.MaxSiteBytes, cfg.MaxFiles)
	if err != nil {
		t.Fatal(err)
	}
	site, _, err := w.Create()
	if err != nil {
		t.Fatal(err)
	}
	want := writeSecret(t, dir)
	before := storetest.Take(t, dir, storetest.Options{})

	st, secret, err := prepareData(cfg, &fakeBooter{clustered: true, follower: true})
	if err != nil {
		t.Fatal(err)
	}
	if !st.Follower() {
		t.Fatal("Follower() = false on a follower's store")
	}
	if !bytes.Equal(secret, want) {
		t.Fatalf("secret = %x, want the replicated %x", secret, want)
	}
	if _, _, err := st.Create(); !errors.Is(err, store.ErrFollower) {
		t.Fatalf("Create on a follower: err = %v, want ErrFollower", err)
	}
	if got, err := st.ByViewID(site.ViewID); err != nil || got.ViewID != site.ViewID {
		t.Fatalf("a follower reads its copy: %v, %v", got, err)
	}
	checkConfigured(t, st, cfg)
	if diff := storetest.Diff(before, storetest.Take(t, dir, storetest.Options{})); len(diff) > 0 {
		t.Fatalf("the follower changed its data dir:\n%s", strings.Join(diff, "\n"))
	}

	// Without .secret: an error naming it, and not a folder made.
	empty := t.TempDir()
	_, _, err = prepareData(dataConfig(t, empty, nil), &fakeBooter{clustered: true, follower: true})
	if err == nil || !strings.Contains(err.Error(), ".secret") {
		t.Fatalf("err = %v, want one naming .secret", err)
	}
	if entries, _ := os.ReadDir(empty); len(entries) != 0 {
		t.Fatalf("a follower without .secret made %v", entries)
	}
}

// The writer of a cluster hands every change to the booter (its journal),
// from the first write on; prepareData itself marks nothing.
func TestPrepareDataWriterHooksStore(t *testing.T) {
	dir := t.TempDir()
	b := &fakeBooter{clustered: true}
	st, secret, err := prepareData(dataConfig(t, dir, nil), b)
	if err != nil {
		t.Fatal(err)
	}
	if st.Follower() {
		t.Fatal("the writer's store is in follower mode")
	}
	if onDisk, err := os.ReadFile(filepath.Join(dir, ".secret")); err != nil || !bytes.Equal(onDisk, secret) {
		t.Fatalf(".secret %x (%v), secret %x", onDisk, err, secret)
	}
	if u := b.units(); len(u) != 0 {
		t.Fatalf("prepareData marked %v", u)
	}
	site, _, err := st.Create()
	if err != nil {
		t.Fatal(err)
	}
	if !b.heardUnit(store.SiteUnit(site.ViewID)) {
		t.Fatalf("the booter heard %v, want %s among them", b.units(), store.SiteUnit(site.ViewID))
	}
}

// The writer and a single instance run the three loops serve() has always
// run; a follower runs the salts prune and its hits queue, which must run:
// a follower queues its views and hits only while RunHits runs.
func TestLoopsFor(t *testing.T) {
	for _, c := range []struct {
		name          string
		ftp, follower bool
		want          loops
	}{
		{"writer or single instance, FTP off", false, false, loops{Sweep: true, Recorder: true}},
		{"writer or single instance, FTP on", true, false, loops{Sweep: true, FTP: true, Recorder: true}},
		{"follower, FTP off", false, true, loops{SaltsPrune: true, Hits: true}},
		{"follower, FTP on", true, true, loops{SaltsPrune: true, Hits: true}},
	} {
		if got := loopsFor(config.Config{FTPEnabled: c.ftp}, c.follower); got != c.want {
			t.Errorf("%s: loopsFor = %+v, want %+v", c.name, got, c.want)
		}
	}
}

// extHost is the provider's ext.ClusterHost: it switches the store's
// follower mode and reads a unit under the unit's own lock.
func TestExtHostClusterHost(t *testing.T) {
	st := cliStore(t)
	site, _, err := st.Create()
	if err != nil {
		t.Fatal(err)
	}
	var h ext.Host = extHost{st: st}
	ch, ok := h.(ext.ClusterHost)
	if !ok {
		t.Fatal("extHost is not an ext.ClusterHost")
	}

	// ReadUnit holds the site lock: a write on the site waits for fn.
	unit := store.SiteUnit(site.ViewID)
	wrote := make(chan error, 1)
	ran, err := ch.ReadUnit(unit, func() error {
		go func() { wrote <- st.WithLock(site.ViewID, func() error { return nil }) }()
		select {
		case <-wrote:
			t.Error("a write on the site ran while ReadUnit held its lock")
		case <-time.After(150 * time.Millisecond):
		}
		return nil
	})
	if !ran || err != nil {
		t.Fatalf("ReadUnit(%s) = %v, %v", unit, ran, err)
	}
	select {
	case err := <-wrote:
		if err != nil {
			t.Fatalf("the write after ReadUnit: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the write never ran after ReadUnit returned")
	}
	x := errors.New("x")
	if _, err := ch.ReadUnit(unit, func() error { return x }); !errors.Is(err, x) {
		t.Errorf("ReadUnit's err = %v, want fn's", err)
	}
	if ran, _ := ch.ReadUnit("no-such-unit", func() error { t.Error("fn ran for an unknown unit"); return nil }); ran {
		t.Error("ReadUnit ran an unknown unit")
	}

	// SetFollower(true): the store refuses writes; reads go on.
	ch.SetFollower(true)
	if !st.Follower() {
		t.Fatal("SetFollower(true) left the store a writer")
	}
	if _, _, err := st.Create(); !errors.Is(err, store.ErrFollower) {
		t.Fatalf("Create after SetFollower(true): err = %v, want ErrFollower", err)
	}
	if ran, err := ch.ReadUnit(unit, func() error { return nil }); !ran || err != nil {
		t.Fatalf("ReadUnit on a follower = %v, %v", ran, err)
	}
	// And back (a promotion).
	ch.SetFollower(false)
	if _, _, err := st.Create(); err != nil {
		t.Fatalf("Create after SetFollower(false): %v", err)
	}
}

// clusterBooter answers only for a provider whose Boot started a node.
func TestClusterBooter(t *testing.T) {
	withProvider(t, plainExt{})
	if cb := clusterBooter(); cb != nil {
		t.Fatalf("a provider without the seam: clusterBooter() = %v", cb)
	}
	ext.Reset()
	ext.Register(clusterExt{fakeBooter: &fakeBooter{}})
	if cb := clusterBooter(); cb != nil {
		t.Fatalf("a provider that started no node: clusterBooter() = %v", cb)
	}
	ext.Reset()
	b := &fakeBooter{clustered: true, follower: true}
	ext.Register(clusterExt{fakeBooter: b})
	cb := clusterBooter()
	if cb == nil || !cb.Follower() {
		t.Fatalf("a follower's provider: clusterBooter() = %v", cb)
	}
}

// nodeExt is a provider with the serving gate's seam; its node may be nil
// (Boot started none).
type nodeExt struct {
	ext.Provider
	node ext.ClusterNode
}

func (p nodeExt) Cluster() ext.ClusterNode { return p.node }

type gateNode struct{}

func (gateNode) Follower() bool     { return true }
func (gateNode) InRotation() bool   { return true }
func (gateNode) Serves(string) bool { return true }

// clusterNode hands serve() the provider's node for api.SetCluster, and nil
// whenever there is none, so a single instance never sets one.
func TestClusterNode(t *testing.T) {
	if n := clusterNode(plainExt{}); n != nil {
		t.Fatalf("a provider without the seam: clusterNode() = %v", n)
	}
	if n := clusterNode(nodeExt{}); n != nil {
		t.Fatalf("a provider that started no node: clusterNode() = %v", n)
	}
	if n := clusterNode(nodeExt{node: gateNode{}}); n != (gateNode{}) {
		t.Fatalf("a node's provider: clusterNode() = %v", n)
	}
}

// The community build has no provider, so no booter: prepareData is
// today's path, and serve() runs today's loops on the store it returns.
func TestClusterBooterNilWithoutProvider(t *testing.T) {
	if edition == "community" {
		if p, ok := ext.Get(); ok {
			t.Fatalf("the community build registered a provider: %s", p.Name())
		}
	}
	withProvider(t, nil) // the enterprise test binary registers one
	cb := clusterBooter()
	if cb != nil {
		t.Fatalf("clusterBooter() = %v without a provider", cb)
	}
	for _, ftpOn := range []bool{false, true} {
		cfg := dataConfig(t, t.TempDir(), map[string]string{"SITEBIN_FTP_ENABLED": strconv.FormatBool(ftpOn)})
		st, _, err := prepareData(cfg, cb)
		if err != nil {
			t.Fatal(err)
		}
		if st.Follower() {
			t.Fatal("the store is in follower mode without a booter")
		}
		// serve() starts loopsFor(cfg, st.Follower()): the cleanup sweep, the
		// analytics recorder and FTP when it is on, as it always has.
		if got, want := loopsFor(cfg, st.Follower()), (loops{Sweep: true, FTP: ftpOn, Recorder: true}); got != want {
			t.Errorf("FTP %v: loops = %+v, want %+v", ftpOn, got, want)
		}
	}
}

// The listeners serve() opens: the public and internal ones as it has
// always set them (a default address is loopback's, an operator's own is
// kept), and the forward listener on a cluster node only, at
// httpapi.ForwardBackend.
func TestListenersFor(t *testing.T) {
	cfg := dataConfig(t, t.TempDir(), nil)
	if cfg.PublicAddr != ":8080" || cfg.InternalAddr != ":9000" {
		t.Fatalf("the defaults moved: %q, %q", cfg.PublicAddr, cfg.InternalAddr)
	}
	want := listeners{Public: "127.0.0.1:8080", Internal: "127.0.0.1:9000"}
	if got := listenersFor(cfg, false); got != want {
		t.Errorf("single instance: %+v, want %+v", got, want)
	}
	want.Forward = "127.0.0.1:8081"
	if got := listenersFor(cfg, true); got != want || got.Forward != httpapi.ForwardBackend {
		t.Errorf("cluster node: %+v, want %+v", got, want)
	}
	own := dataConfig(t, t.TempDir(), map[string]string{
		"SITEBIN_PUBLIC_ADDR":   "0.0.0.0:18080",
		"SITEBIN_INTERNAL_ADDR": "127.0.0.2:19000",
	})
	if got := listenersFor(own, false); got != (listeners{Public: "0.0.0.0:18080", Internal: "127.0.0.2:19000"}) {
		t.Errorf("an operator's addresses: %+v", got)
	}
}

// oldGoldens are the six configurations whose Caddyfiles existed before
// cluster mode (internal/caddygen's first six golden rows, restated): a
// single instance's Caddyfile for them is the golden, byte for byte.
var oldGoldens = map[string]map[string]string{
	"https": {
		"SITEBIN_BASE_DOMAIN":  "sitebin.example",
		"SITEBIN_DNS_PROVIDER": "cloudflare",
		"SITEBIN_DNS_TOKEN":    "dns-token",
		"SITEBIN_ACME_EMAIL":   "ops@sitebin.example",
	},
	"httponly": {
		"SITEBIN_BASE_DOMAIN": "sitebin.example",
		"SITEBIN_HTTP_ONLY":   "true",
	},
	"path": {
		"SITEBIN_BASE_DOMAIN": "sitebin.example",
		"SITEBIN_VIEW_ACCESS": "path",
	},
	"both": {
		"SITEBIN_BASE_DOMAIN":  "sitebin.example",
		"SITEBIN_VIEW_ACCESS":  "both",
		"SITEBIN_DNS_PROVIDER": "cloudflare",
		"SITEBIN_DNS_TOKEN":    "dns-token",
	},
	"viewdomain": {
		"SITEBIN_BASE_DOMAIN":  "sitebin.example",
		"SITEBIN_VIEW_DOMAIN":  "sites.example",
		"SITEBIN_DNS_PROVIDER": "cloudflare",
		"SITEBIN_DNS_TOKEN":    "dns-token",
	},
	"tlssnippet": {
		"SITEBIN_BASE_DOMAIN": "sitebin.example",
		"SITEBIN_TLS_SNIPPET": "internal",
	},
}

// loadEnv is config.Load over env alone.
func loadEnv(t *testing.T, env map[string]string) config.Config {
	t.Helper()
	cfg, err := config.Load(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// A single instance's Caddyfile is Generate(cfg), the golden of each old
// configuration, byte for byte.
func TestCaddyfileForSingleInstanceIsGenerate(t *testing.T) {
	for name, env := range oldGoldens {
		cfg := loadEnv(t, env)
		got := caddyfileFor(cfg, false)
		if got != caddygen.Generate(cfg) {
			t.Errorf("%s: caddyfileFor(cfg, false) is not Generate(cfg)", name)
		}
		golden, err := os.ReadFile(filepath.Join("..", "..", "internal", "caddygen", "testdata", name+".caddyfile"))
		if err != nil {
			t.Fatal(err)
		}
		if got != string(golden) {
			t.Errorf("%s: caddyfileFor(cfg, false) differs from the golden", name)
		}
		if strings.Contains(got, "storage sitebin") || strings.Contains(got, ":"+caddygen.IntakePort) {
			t.Errorf("%s: a single instance's Caddyfile carries cluster blocks", name)
		}
	}
}

// A cluster node's Caddyfile is the cluster one: the sitebin storage
// module, with the token as a placeholder only, the intake and the forward
// route.
func TestCaddyfileForCluster(t *testing.T) {
	for name, env := range oldGoldens {
		cfg := loadEnv(t, env)
		got := caddyfileFor(cfg, true)
		if got != caddygen.GenerateWith(cfg, caddygen.Extra{Cluster: true}) {
			t.Errorf("%s: caddyfileFor(cfg, true) is not the cluster Caddyfile", name)
		}
		for _, want := range []string{
			"\tstorage sitebin {\n",
			"\t\ttoken {env.SITEBIN_STORAGE_TOKEN}\n",
			"http://:" + caddygen.IntakePort + " {\n\tbind 127.0.0.1\n",
			"reverse_proxy @forward " + httpapi.ForwardBackend + "\n",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("%s: the cluster Caddyfile lacks %q", name, want)
			}
		}
		if strings.Contains(got, "storage file_system") {
			t.Errorf("%s: the cluster Caddyfile keeps file_system storage", name)
		}
	}
}

// fakeForwarding is the API's side of openEdge: a forward handler that says
// it answered, and EnableForwarding, which runs check when it is called.
type fakeForwarding struct {
	check   func()
	enabled int
}

func (f *fakeForwarding) ForwardHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Test-Forward", "1")
		w.WriteHeader(http.StatusNoContent)
	})
}

func (f *fakeForwarding) EnableForwarding() {
	f.enabled++
	if f.check != nil {
		f.check()
	}
}

// freeLoopbackAddr is a loopback address no listener holds right now.
func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// askForward is a GET to the forward listener at addr, bounded.
func askForward(addr string) (*http.Response, error) {
	c := &http.Client{Timeout: 5 * time.Second}
	resp, err := c.Get("http://" + addr + "/x")
	if err == nil {
		resp.Body.Close()
	}
	return resp, err
}

// What a clustered serve() runs before Caddy writes
// the cluster Caddyfile, never Generate(cfg), opens the forward listener with
// the API's ForwardHandler, and only then turns forwarding on. A single
// instance writes Generate(cfg), opens nothing and never turns it on; a
// node whose Caddyfile or forward listener fails turns nothing on either.
func TestClusteredServeEnablesForwardingAfterTheCaddyfile(t *testing.T) {
	t.Run("cluster node", func(t *testing.T) {
		dir := t.TempDir()
		cfg := dataConfig(t, dir, nil)
		addr := freeLoopbackAddr(t)
		path := filepath.Join(dir, "caddy", "Caddyfile")
		want := caddygen.GenerateWith(cfg, caddygen.Extra{Cluster: true})
		if want == caddygen.Generate(cfg) {
			t.Fatal("the cluster Caddyfile is the single instance's")
		}
		fw := &fakeForwarding{}
		fw.check = func() {
			if got, err := os.ReadFile(path); err != nil || string(got) != want {
				t.Errorf("at EnableForwarding the Caddyfile is not the cluster one (%v)", err)
			}
			resp, err := askForward(addr)
			if err != nil {
				t.Errorf("at EnableForwarding the forward listener does not answer: %v", err)
				return
			}
			if resp.StatusCode != http.StatusNoContent || resp.Header.Get("X-Test-Forward") != "1" {
				t.Errorf("at EnableForwarding the forward listener answered %d, not the API's ForwardHandler", resp.StatusCode)
			}
		}
		errs := make(chan error, 1)
		caddyfile, fwd, err := openEdge(cfg, true, addr, fw, errs)
		if err != nil {
			t.Fatal(err)
		}
		if fwd == nil {
			t.Fatal("a cluster node has no forward server")
		}
		t.Cleanup(func() { fwd.Close() })
		if caddyfile != path {
			t.Errorf("Caddyfile at %s, want %s", caddyfile, path)
		}
		if fw.enabled != 1 {
			t.Errorf("EnableForwarding ran %d times, want once", fw.enabled)
		}
		if fwd.Addr != addr || fwd.ReadTimeout != 0 || fwd.ReadHeaderTimeout != 10*time.Second {
			t.Errorf("the forward server is not newForwardServer at %s: %+v", addr, fwd)
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Errorf("the Caddyfile left is not the cluster one (%v)", err)
		}
		if resp, err := askForward(addr); err != nil || resp.StatusCode != http.StatusNoContent {
			t.Errorf("the forward listener after openEdge: %v", err)
		}
		select {
		case err := <-errs:
			t.Errorf("the forward server ended: %v", err)
		default:
		}
	})

	t.Run("single instance", func(t *testing.T) {
		dir := t.TempDir()
		cfg := dataConfig(t, dir, nil)
		fw := &fakeForwarding{}
		errs := make(chan error, 1)
		caddyfile, fwd, err := openEdge(cfg, false, listenersFor(cfg, false).Forward, fw, errs)
		if err != nil {
			t.Fatal(err)
		}
		if fwd != nil {
			fwd.Close()
			t.Fatal("a single instance opened a forward listener")
		}
		if fw.enabled != 0 {
			t.Errorf("a single instance called EnableForwarding %d times", fw.enabled)
		}
		if got, err := os.ReadFile(caddyfile); err != nil || string(got) != caddygen.Generate(cfg) {
			t.Errorf("a single instance's Caddyfile is not Generate(cfg) (%v)", err)
		}
		if caddyfile != filepath.Join(dir, "caddy", "Caddyfile") {
			t.Errorf("Caddyfile at %s", caddyfile)
		}
	})

	t.Run("forward listener taken", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		fw := &fakeForwarding{}
		_, fwd, err := openEdge(dataConfig(t, t.TempDir(), nil), true, ln.Addr().String(), fw, make(chan error, 1))
		if err == nil || !strings.Contains(err.Error(), "forward listener") {
			t.Errorf("err = %v, want the forward listener's", err)
		}
		if fwd != nil || fw.enabled != 0 {
			t.Errorf("a forward listener that could not open: server %v, EnableForwarding ran %d times", fwd, fw.enabled)
		}
	})

	t.Run("Caddyfile not written", func(t *testing.T) {
		dir := t.TempDir()
		// <data>/caddy is a file: the folder cannot be made.
		if err := os.WriteFile(filepath.Join(dir, "caddy"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		addr := freeLoopbackAddr(t)
		fw := &fakeForwarding{}
		_, fwd, err := openEdge(dataConfig(t, dir, nil), true, addr, fw, make(chan error, 1))
		if err == nil {
			t.Error("openEdge wrote no Caddyfile and returned no error")
		}
		if fwd != nil || fw.enabled != 0 {
			t.Errorf("without a Caddyfile: server %v, EnableForwarding ran %d times", fwd, fw.enabled)
		}
		// Nothing was opened: the address is still free.
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			t.Fatalf("the forward address is held after a failed openEdge: %v", err)
		}
		ln.Close()
	})
}

// openEdge refuses a forward address that does not agree with the node, or
// is not loopback's: the forward listener relays anything to the
// writer under the node's identity, so it never listens on the network, and
// a mismatch is a wiring mistake, never a guess. A refusal writes no
// Caddyfile, opens nothing and never turns forwarding on.
func TestOpenEdgeRefusesAForwardAddress(t *testing.T) {
	port := func(t *testing.T) string {
		_, p, err := net.SplitHostPort(freeLoopbackAddr(t))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, c := range []struct {
		name      string
		clustered bool
		addr      func(t *testing.T) string
	}{
		{"a cluster node without a forward address", true, func(*testing.T) string { return "" }},
		{"a single instance with a forward address", false, func(t *testing.T) string { return freeLoopbackAddr(t) }},
		{"every interface", true, func(t *testing.T) string { return ":" + port(t) }},
		{"every IPv4 interface", true, func(t *testing.T) string { return "0.0.0.0:" + port(t) }},
		{"every IPv6 interface", true, func(t *testing.T) string { return "[::]:" + port(t) }},
		{"another address", true, func(*testing.T) string { return "192.0.2.1:8081" }},
		{"a name", true, func(t *testing.T) string { return "localhost:" + port(t) }},
		{"no port", true, func(*testing.T) string { return "127.0.0.1" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			addr := c.addr(t)
			fw := &fakeForwarding{}
			_, fwd, err := openEdge(dataConfig(t, dir, nil), c.clustered, addr, fw, make(chan error, 1))
			if err == nil || !strings.Contains(err.Error(), "forward listener") {
				t.Errorf("openEdge(%v, %q): err = %v, want the forward listener's refusal", c.clustered, addr, err)
			}
			if fwd != nil {
				fwd.Close()
				t.Errorf("openEdge(%v, %q) opened a forward server", c.clustered, addr)
			}
			if fw.enabled != 0 {
				t.Errorf("openEdge(%v, %q) turned forwarding on", c.clustered, addr)
			}
			if _, err := os.Stat(filepath.Join(dir, "caddy", "Caddyfile")); !os.IsNotExist(err) {
				t.Errorf("openEdge(%v, %q) wrote a Caddyfile (%v)", c.clustered, addr, err)
			}
		})
	}
	// Loopback's own: 127.0.0.1 is what listenersFor gives.
	if err := checkForwardAddr(true, httpapi.ForwardBackend); err != nil {
		t.Errorf("ForwardBackend refused: %v", err)
	}
	if err := checkForwardAddr(true, "[::1]:8081"); err != nil {
		t.Errorf("IPv6 loopback refused: %v", err)
	}
	if err := checkForwardAddr(false, ""); err != nil {
		t.Errorf("a single instance without one refused: %v", err)
	}
}

// edgeNode is a cluster node with the ext.EdgeReady seam: ready receives
// once per call.
type edgeNode struct {
	gateNode
	ready chan struct{}
}

func (n *edgeNode) EdgeReady() { n.ready <- struct{}{} }

// noDial fails the test if anything dialled ln.
func noDial(t *testing.T, ln net.Listener) {
	t.Helper()
	ln.(*net.TCPListener).SetDeadline(time.Now().Add(200 * time.Millisecond))
	if c, err := ln.Accept(); err == nil {
		c.Close()
		t.Error("the wait dialled Caddy's intake port")
	}
}

// lockedBuffer is a log destination a test may read while the logger
// writes to it.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }
func (l *lockedBuffer) Len() int       { l.mu.Lock(); defer l.mu.Unlock(); return l.b.Len() }

// awaitEdge tells a cluster node its edge runs only once a dial to Caddy's
// intake port succeeded: until then the node's health
// listener answers 503. A single instance, and a node without the seam,
// dial nothing and are told nothing. A Caddy that never listens is one
// ERROR naming the address, the node is never told, and the wait goes on
// until the run ends; the run's end stops the wait without a word.
func TestAwaitEdge(t *testing.T) {
	const every, slow = 20 * time.Millisecond, 20 * time.Millisecond
	run := func(ctx context.Context, n ext.ClusterNode, addr string, max time.Duration) (done <-chan struct{}, logs *lockedBuffer) {
		logs = &lockedBuffer{}
		log := slog.New(slog.NewTextHandler(logs, nil))
		d := make(chan struct{})
		go func() { defer close(d); awaitEdge(ctx, n, addr, every, max, slow, log) }()
		return d, logs
	}
	ended := func(t *testing.T, done <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("the wait did not end %s", what)
		}
	}

	t.Run("a cluster node, once Caddy listens", func(t *testing.T) {
		addr := freeLoopbackAddr(t)
		n := &edgeNode{ready: make(chan struct{}, 4)}
		done, logs := run(context.Background(), n, addr, 30*time.Second)
		select {
		case <-n.ready:
			t.Fatal("the node was told its edge runs before anything listened")
		case <-done:
			t.Fatal("the wait ended before anything listened")
		case <-time.After(10 * every):
		}
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		select {
		case <-n.ready:
		case <-time.After(10 * time.Second):
			t.Fatal("the node was never told its edge runs")
		}
		ended(t, done, "once the edge was ready")
		if extra := len(n.ready); extra != 0 {
			t.Errorf("EdgeReady ran %d more times", extra)
		}
		if logs.Len() != 0 {
			t.Errorf("a wait that ended well logged:\n%s", logs)
		}
	})

	for _, c := range []struct {
		name string
		node ext.ClusterNode
	}{{"a single instance", nil}, {"a node without the seam", gateNode{}}} {
		t.Run(c.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			done, logs := run(context.Background(), c.node, ln.Addr().String(), 30*time.Second)
			ended(t, done, "at once")
			noDial(t, ln)
			if logs.Len() != 0 {
				t.Errorf("logged:\n%s", logs)
			}
		})
	}

	t.Run("Caddy never listens", func(t *testing.T) {
		addr := freeLoopbackAddr(t)
		n := &edgeNode{ready: make(chan struct{}, 4)}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		start := time.Now()
		done, logs := run(ctx, n, addr, 10*every)
		for logs.Len() == 0 && time.Since(start) < 30*time.Second {
			time.Sleep(every)
		}
		if el := time.Since(start); el < 10*every {
			t.Errorf("the wait logged after %v, before its bound", el)
		}
		time.Sleep(20 * slow) // the slow pace dials on, and says nothing more
		select {
		case <-done:
			t.Fatal("the wait ended at its bound")
		default:
		}
		cancel()
		ended(t, done, "with the run")
		if len(n.ready) != 0 {
			t.Error("the node was told its edge runs, and nothing listened")
		}
		if s := logs.String(); strings.Count(s, "level=ERROR") != 1 || strings.Count(s, "\n") != 1 ||
			!strings.Contains(s, "address="+addr) || !strings.Contains(s, "health listener answers 503") {
			t.Errorf("the bound is not one ERROR naming the address and its consequence, and nothing else:\n%s", s)
		}
	})

	t.Run("the run ends first", func(t *testing.T) {
		addr := freeLoopbackAddr(t)
		n := &edgeNode{ready: make(chan struct{}, 4)}
		ctx, cancel := context.WithCancel(context.Background())
		done, logs := run(ctx, n, addr, 30*time.Second)
		time.Sleep(3 * every)
		cancel()
		ended(t, done, "with the run")
		if len(n.ready) != 0 || logs.Len() != 0 {
			t.Errorf("a wait the run ended told the node %d times and logged:\n%s", len(n.ready), logs)
		}
	})
}

// Past its bound the wait dials at the slow pace, not the fast one: a Caddy
// that binds the moment the ERROR is out is found only at the next slow
// dial, a slow period later. Only a lower bound is asserted: a wait is never
// shorter than its sleep.
func TestAwaitEdgeKeepsTheSlowPace(t *testing.T) {
	const every, max, slow = 10 * time.Millisecond, 100 * time.Millisecond, 2 * time.Second
	addr := freeLoopbackAddr(t)
	n := &edgeNode{ready: make(chan struct{}, 4)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logs := &lockedBuffer{}
	log := slog.New(slog.NewTextHandler(logs, nil))
	done := make(chan struct{})
	go func() { defer close(done); awaitEdge(ctx, n, addr, every, max, slow, log) }()

	start := time.Now()
	for !strings.Contains(logs.String(), "level=ERROR") {
		if time.Since(start) > 30*time.Second {
			t.Fatalf("no ERROR within 30 s:\n%s", logs)
		}
		time.Sleep(time.Millisecond)
	}
	logged := time.Now()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	select {
	case <-n.ready:
	case <-time.After(30 * time.Second):
		t.Fatal("the node was never told its edge runs")
	}
	if el := time.Since(logged); el < slow/2 {
		t.Errorf("the port was found %v after the ERROR, sooner than %v: the wait kept the fast pace", el, slow/2)
	}
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the wait did not end once the edge was ready")
	}
}

// A Caddy that binds the intake port only after the wait's bound is still
// found: the bound is one ERROR, the wait then dials at the slow pace, and
// when the port answers it says so at INFO and tells the node its edge runs.
func TestAwaitEdgeKeepsDialling(t *testing.T) {
	const every, max, slow = 10 * time.Millisecond, 100 * time.Millisecond, 50 * time.Millisecond
	addr := freeLoopbackAddr(t)
	n := &edgeNode{ready: make(chan struct{}, 4)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logs := &lockedBuffer{}
	log := slog.New(slog.NewTextHandler(logs, nil))
	done := make(chan struct{})
	start := time.Now()
	go func() { defer close(done); awaitEdge(ctx, n, addr, every, max, slow, log) }()

	time.Sleep(time.Until(start.Add(max + 3*time.Second)))
	select {
	case <-done:
		t.Fatal("the wait ended at its bound")
	default:
	}
	if len(n.ready) != 0 {
		t.Fatal("the node was told its edge runs before anything listened")
	}
	if s := logs.String(); strings.Count(s, "level=ERROR") != 1 || strings.Count(s, "\n") != 1 {
		t.Fatalf("past the bound, the log is not one ERROR:\n%s", s)
	}
	// The ERROR tells the operator the wait goes on and ends by itself: no
	// restart is needed, and it names how often it checks.
	if s := logs.String(); !strings.Contains(s, "keeps checking") || !strings.Contains(s, "by itself") ||
		!strings.Contains(s, "every="+slow.String()) || strings.Contains(s, "starts again") {
		t.Errorf("the ERROR does not say the node keeps checking every %v and recovers by itself:\n%s", slow, s)
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	select {
	case <-n.ready:
	case <-time.After(30 * time.Second):
		t.Fatal("the node was never told its edge runs")
	}
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the wait did not end once the edge was ready")
	}
	if extra := len(n.ready); extra != 0 {
		t.Errorf("EdgeReady ran %d more times", extra)
	}
	s := logs.String()
	if strings.Count(s, "level=ERROR") != 1 || strings.Count(s, "level=INFO") != 1 || strings.Count(s, "\n") != 2 {
		t.Errorf("the log is not one ERROR and one INFO:\n%s", s)
	}
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) == 2 && (!strings.Contains(lines[1], "level=INFO") ||
		!strings.Contains(lines[1], `msg="cluster: Caddy listens on the intake port after all"`) ||
		!strings.Contains(lines[1], "address="+addr)) {
		t.Errorf("the second line does not say at INFO that Caddy listens after all, naming the address: %s", lines[1])
	}
}

// Caddy's storage token reaches Caddy only as its environment, and only on
// a node that has one.
func TestCaddyEnv(t *testing.T) {
	if env := caddyEnv(""); env != nil {
		t.Errorf("caddyEnv(\"\") = %q, want nil", env)
	}
	if env := caddyEnv("tok"); !slices.Equal(env, []string{"SITEBIN_STORAGE_TOKEN=tok"}) {
		t.Errorf("caddyEnv(tok) = %q", env)
	}
}

// The community build, and any single instance: no node, no forward
// listener, the Caddyfile of today, no hits queue, and Caddy's environment
// as it has always been.
func TestServeWiringCommunity(t *testing.T) {
	if edition == "community" {
		if p, ok := ext.Get(); ok {
			t.Fatalf("the community build registered a provider: %s", p.Name())
		}
	}
	withProvider(t, nil) // the enterprise test binary registers one
	cb := clusterBooter()
	if cb != nil {
		t.Fatalf("clusterBooter() = %v without a provider", cb)
	}
	clustered := cb != nil
	cfg := dataConfig(t, t.TempDir(), nil)
	if l := listenersFor(cfg, clustered); l.Forward != "" {
		t.Errorf("a forward listener at %q", l.Forward)
	}
	if caddyfileFor(cfg, clustered) != caddygen.Generate(cfg) {
		t.Error("the Caddyfile is not Generate(cfg)")
	}
	st, secret, err := prepareData(cfg, cb)
	if err != nil {
		t.Fatal(err)
	}
	if loopsFor(cfg, st.Follower()).Hits {
		t.Error("a single instance runs a hits queue")
	}
	api, err := httpapi.New(cfg, st, secret, web.Assets)
	if err != nil {
		t.Fatal(err)
	}
	if env := caddyEnv(api.StorageToken()); env != nil {
		t.Errorf("Caddy's extra environment = %q, want none", env)
	}
}

// writerNode is a node with the writer gate (ext.ClusterWriter), whose
// Writer answers what the test sets.
type writerNode struct {
	gateNode
	writer *bool
}

func (n writerNode) Writer() bool { return *n.writer }
func (writerNode) AdmitWrite(context.Context) (ext.Admission, func()) {
	return ext.AdmitHere, func() {}
}

// The sweep's gate is the node's writer gate: none without a node (a single
// instance sweeps as ever) or without the gate, and the node's own Writer
// with it, asked afresh on every tick.
func TestSweepGate(t *testing.T) {
	if g := sweepGate(nil); g != nil {
		t.Fatal("a single instance's sweep has a gate")
	}
	if g := sweepGate(gateNode{}); g != nil {
		t.Fatal("a node without ext.ClusterWriter gave the sweep a gate")
	}
	on := true
	g := sweepGate(writerNode{writer: &on})
	if g == nil || !g() {
		t.Fatal("the writer's gate does not answer true")
	}
	on = false
	if g() {
		t.Fatal("the gate still answers true once the node is no longer the writer")
	}
}

// A role change ends the run on purpose: main logs it at WARN with the line
// that says the restart policy starts the node again, never as "fatal", and
// still exits 1. Any other end is the ERROR "fatal" it always was.
func TestRoleChangeIsAWarnExit(t *testing.T) {
	role := fmt.Errorf("the cluster's writer is now node-b (epoch 3): %w", ext.ErrRoleChanged)
	if lvl, msg := exitLog(role); lvl != slog.LevelWarn ||
		msg != "cluster: this node's role changed; it ends to start again (needs a restart policy such as unless-stopped)" {
		t.Errorf("a role change: %v %q", lvl, msg)
	}
	for _, err := range []error{errors.New("public listener: address in use"), errors.New("this node left cluster x")} {
		if lvl, msg := exitLog(err); lvl != slog.LevelError || msg != "fatal" {
			t.Errorf("%v: %v %q, want ERROR fatal", err, lvl, msg)
		}
	}
}
