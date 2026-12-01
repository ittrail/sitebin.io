package main

import (
	"bytes"
	"crypto/rand"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/auth"
	"github.com/ittrail/sitebin.io/internal/config"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/storetest"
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
// run; a follower runs the salts prune and nothing else.
func TestLoopsFor(t *testing.T) {
	for _, c := range []struct {
		name          string
		ftp, follower bool
		want          loops
	}{
		{"writer or single instance, FTP off", false, false, loops{Sweep: true, Recorder: true}},
		{"writer or single instance, FTP on", true, false, loops{Sweep: true, FTP: true, Recorder: true}},
		{"follower, FTP off", false, true, loops{SaltsPrune: true}},
		{"follower, FTP on", true, true, loops{SaltsPrune: true}},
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
