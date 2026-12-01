//go:build ee

package ee

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster"
	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

func TestProviderAddsTheClusterCommandGroup(t *testing.T) {
	var cp ext.CommandProvider = newProvider()
	c, ok := cp.Command("cluster")
	if !ok || c.Run == nil || !strings.HasPrefix(c.Usage, "usage: sitebin cluster") {
		t.Fatalf("cluster group = %+v, %v", c, ok)
	}
	if _, ok := cp.Command("frob"); ok {
		t.Fatal("an unknown group was found")
	}
}

func TestProviderBootSingleInstanceReturns(t *testing.T) {
	p := newProvider()
	if err := p.Boot(context.Background(), t.TempDir()); err != nil || p.cluster != nil {
		t.Fatalf("Boot = %v, cluster = %v", err, p.cluster)
	}
}

func TestProviderBootUnsetsJoinToken(t *testing.T) {
	t.Setenv("SITEBIN_CLUSTER_JOIN_TOKEN", "secret-token")
	if err := newProvider().Boot(context.Background(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if v := os.Getenv("SITEBIN_CLUSTER_JOIN_TOKEN"); v != "" {
		t.Fatalf("the token is still in the environment: %q", v)
	}
}

// A single instance has no cluster node, and its seams are inert: Cluster
// is a nil interface, never a typed nil.
func TestProviderClusterNilOnSingleInstance(t *testing.T) {
	p := newProvider()
	if p.Cluster() != nil {
		t.Fatal("a new provider has a cluster node")
	}
	if err := p.Boot(context.Background(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if p.Cluster() != nil || p.Clustered() || p.Follower() || p.Ended() != nil {
		t.Fatalf("single instance: cluster %v, clustered %v, follower %v", p.Cluster(), p.Clustered(), p.Follower())
	}
	p.UnitChanged("site/x", true) // nothing to mark, and no panic
	p.Drain(time.Second)
}

// The provider is the core's CLI write gate, and on a single instance it is
// inert: no observers, no refusal, nothing created.
func TestProviderCLIWritesSingleInstance(t *testing.T) {
	var g ext.CLIWriteGate = newProvider()
	dir := t.TempDir()
	observe, finish, err := g.CLIWrites(dir)
	if observe != nil || finish != nil || err != nil {
		t.Fatalf("CLIWrites = %v, %v, %v; want nil, nil, nil", observe != nil, finish != nil, err)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Fatalf("CLIWrites made %v", ents)
	}
}

func quietSlog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func freeClusterAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// waitListening waits until addr accepts connections.
func waitListening(t *testing.T, addr string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			c.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no listener at %s: %v", addr, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// writeTestSecret gives dir an instance secret, as a writer's first start
// does.
func writeTestSecret(t *testing.T, dir string) {
	t.Helper()
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".secret"), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// writerFolder makes a one-node cluster with an instance secret, and sets
// the environment for its Boot.
func writerFolder(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	addr := freeClusterAddr(t)
	if _, err := cluster.Init(dir, cluster.InitOptions{Name: "node-a", Address: addr, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	writeTestSecret(t, dir)
	t.Setenv("SITEBIN_CLUSTER_LISTEN", addr)
	return dir
}

// followerFolder runs a writer in-process (with its instance secret) and
// joins a fresh folder to it, without starting the follower. The environment
// is set for Boot. It returns the follower's folder and the writer's.
func followerFolder(t *testing.T) (dir, wdir string) {
	t.Helper()
	wdir = t.TempDir()
	waddr := freeClusterAddr(t)
	if _, err := cluster.Init(wdir, cluster.InitOptions{Name: "node-a", Address: waddr, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	writeTestSecret(t, wdir)
	ctx, cancel := context.WithCancel(context.Background())
	w, err := cluster.Boot(ctx, wdir, func(k string) string {
		if k == "SITEBIN_CLUSTER_LISTEN" {
			return waddr
		}
		return ""
	}, cluster.Options{Logger: quietSlog()})
	if err != nil || w == nil {
		cancel()
		t.Fatalf("writer Boot = %v, %v", w, err)
	}
	t.Cleanup(func() { cancel(); <-w.Done() })
	waitListening(t, waddr) // the listener binds in the background after Boot
	tok, _, err := cluster.CreateToken(wdir, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	dir = t.TempDir()
	cfg := cluster.Config{Join: waddr, JoinToken: tok, Name: "node-b"}
	if _, err := cluster.Join(context.Background(), dir, cfg, ""); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SITEBIN_CLUSTER_LISTEN", freeClusterAddr(t))
	return dir, wdir
}

// bootProvider boots a provider on dir with a fast, quiet cluster node, and
// stops the node when the test ends.
func bootProvider(t *testing.T, dir string) *provider {
	t.Helper()
	p := newProvider()
	p.clusterOptions = cluster.Options{PollEvery: 50 * time.Millisecond, Logger: quietSlog()}
	ctx, cancel := context.WithCancel(context.Background())
	if err := p.Boot(ctx, dir); err != nil {
		cancel()
		t.Fatalf("Boot = %v", err)
	}
	if p.cluster == nil {
		cancel()
		t.Fatal("Boot started no cluster node")
	}
	node := p.cluster
	t.Cleanup(func() { cancel(); <-node.Done() })
	return p
}

// clusterHost is the fake host with the store's cluster side (ext.ClusterHost).
type clusterHost struct {
	*fakeHost
	follower atomic.Bool
	reads    atomic.Int32
}

func (h *clusterHost) SetFollower(on bool) { h.follower.Store(on) }

func (h *clusterHost) ReadUnit(_ string, fn func() error) (bool, error) {
	h.reads.Add(1)
	return true, fn()
}

// dirTree is every path below dir with its type, mode and content hash,
// leaving out the node-local paths (units.NodeLocal), which the node itself
// writes: the cluster state, its lock, the replicator's applied position.
func dirTree(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		rel = filepath.ToSlash(rel)
		if slices.Contains(units.NodeLocal(), rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			b.WriteString("d " + rel + " " + fi.Mode().String() + "\n")
			return nil
		}
		c, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(c)
		b.WriteString("f " + rel + " " + fi.Mode().String() + " " + hex.EncodeToString(sum[:]) + "\n")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// journalHolds reports whether the writer's journal holds a record of unit.
func journalHolds(t *testing.T, j *journal.Journal, unit string) bool {
	t.Helper()
	if err := j.Flush(); err != nil {
		t.Fatal(err)
	}
	recs, _, err := j.After(journal.Position{Epoch: j.Epoch()}, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		if r.Unit == unit {
			return true
		}
	}
	return false
}

// A follower's Boot returns once the initial sync gave it the cluster's
// secret, CA key and id; the core then opens its store in follower mode.
func TestProviderBootFollowerReturns(t *testing.T) {
	dir, wdir := followerFolder(t)
	p := bootProvider(t, dir)
	if !p.Clustered() || !p.Follower() {
		t.Fatalf("clustered %v, follower %v", p.Clustered(), p.Follower())
	}
	for _, f := range []string{".secret", "cluster/ca/ca.key", "cluster/id"} {
		a, _ := os.ReadFile(filepath.Join(wdir, filepath.FromSlash(f)))
		b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(f)))
		if err != nil || !bytes.Equal(a, b) {
			t.Fatalf("%s is not the writer's: %v", f, err)
		}
	}
	if c := p.Cluster(); c == nil || !c.Follower() {
		t.Fatalf("Cluster() = %v", c)
	}
}

// A node that leaves ends the run through Ended, not through Boot.
func TestProviderEndedWhenNodeLeaves(t *testing.T) {
	dir, _ := followerFolder(t)
	p := bootProvider(t, dir)
	if _, err := cluster.Leave(context.Background(), dir, cluster.Options{Logger: quietSlog()}, cluster.LeaveOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-p.Ended():
		if err == nil || !strings.Contains(err.Error(), "left cluster") {
			t.Fatalf("Ended = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Ended did not yield within 2 s of the leave")
	}
}

// A follower's Init builds its stores read-only and starts nothing: no
// licence manager (it could write cluster/id and license/), no containers,
// no stack registration, no ownership loop.
func TestProviderFollowerInitStartsNothing(t *testing.T) {
	var hits atomic.Int64
	stack := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write([]byte(`{}`))
	}))
	t.Cleanup(stack.Close)
	t.Setenv("SITEBIN_ACCOUNT_MODE", "tiers")
	t.Setenv("SITEBIN_TIERS", stackTiersJSON)
	t.Setenv("SITEBIN_DEFAULT_TIER", "free")
	t.Setenv("SITEBIN_STACK_URL", stack.URL)
	t.Setenv("SITEBIN_STACK_APP_ID", "sitebin")
	t.Setenv("SITEBIN_STACK_ADMIN_KEY", "padm_test")
	t.Setenv("SITEBIN_STACK_GDPR_SECRET", testGDPRSecret)
	t.Setenv("SITEBIN_LICENSE_URL", stack.URL+"/api/v1/licenses/renew")
	t.Setenv("SITEBIN_CONTAINERS", "docker")
	t.Setenv("SITEBIN_CONTAINERS_DOCKER_HOST", "tcp://127.0.0.1:1")

	dir, _ := followerFolder(t)
	p := bootProvider(t, dir)
	before := dirTree(t, dir)
	host := &clusterHost{fakeHost: &fakeHost{dir: dir, sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}}
	if err := initT(t, p, host); err != nil {
		t.Fatalf("Init: %v", err)
	}
	time.Sleep(300 * time.Millisecond) // a goroutine Init started would have run by now

	if _, err := os.Stat(filepath.Join(dir, "license")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("license/ on a follower: %v", err)
	}
	if p.license != nil || p.loopStop != nil || p.containers != nil || p.containerLimits != nil {
		t.Fatalf("started: license %v, loop %v, containers %v, limits %v", p.license, p.loopStop, p.containers, p.containerLimits)
	}
	if !p.accounts.Follower() || !p.owner.Follower() || !p.events.follower.Load() {
		t.Fatal("a store of the follower writes")
	}
	if host.follower.Load() || host.reads.Load() != 0 {
		t.Fatal("a follower's Init used the writer's store hooks")
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("the stack saw %d requests from a follower", n)
	}
	if after := dirTree(t, dir); after != before {
		t.Fatalf("Init changed the follower's folder:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	// The licence reads as unknown, which restricts nothing.
	if err := p.licenseGate(); err != nil {
		t.Fatalf("the licence gate on a follower: %v", err)
	}
}

// On the writer every ee store reports its changes to the journal, the
// licence manager from its first write on, and the replication routes
// answer the ee units (the locks are attached).
func TestProviderWriterJournalsEeStores(t *testing.T) {
	t.Setenv("SITEBIN_ACCOUNT_MODE", "accounts")
	dir := writerFolder(t)
	p := bootProvider(t, dir)
	if p.Follower() || p.cluster.Journal() == nil {
		t.Fatal("not the writer")
	}
	host := &clusterHost{fakeHost: &fakeHost{dir: dir, sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}}
	if err := initT(t, p, host); err != nil {
		t.Fatalf("Init: %v", err)
	}
	acc, err := p.accounts.CreateLocal("writer@example.com", "hash", "")
	if err != nil {
		t.Fatal(err)
	}
	j := p.cluster.Journal()
	for _, unit := range []string{units.AccountName(acc.ID), units.NameLicense} {
		if !journalHolds(t, j, unit) {
			t.Errorf("the journal holds no %s", unit)
		}
	}
	waitListening(t, os.Getenv("SITEBIN_CLUSTER_LISTEN"))
	req, _ := http.NewRequest(http.MethodGet, cluster.NodeURL(p.cluster.Self().NodeID, repl.ManifestPath+"?unit="+units.AccountName(acc.ID)), nil)
	resp, err := p.cluster.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the manifest of an account unit: HTTP %d %s", resp.StatusCode, body)
	}
}

// A writer that becomes a follower stops every writer it has: the core
// store, the ee stores, the licence manager and the ownership loop.
func TestProviderDemoteStopsEveryWriter(t *testing.T) {
	t.Setenv("SITEBIN_ACCOUNT_MODE", "accounts")
	dir := writerFolder(t)
	p := bootProvider(t, dir)
	host := &clusterHost{fakeHost: &fakeHost{dir: dir, sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}}
	if err := initT(t, p, host); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if p.loopStop == nil || p.license == nil {
		t.Fatal("the writer started no ownership loop or licence manager")
	}
	p.demote(host)

	if !host.follower.Load() {
		t.Fatal("the core store still writes")
	}
	if _, err := p.accounts.CreateLocal("late@example.com", "hash", ""); !errors.Is(err, store.ErrFollower) {
		t.Fatalf("an account write after the demotion: %v", err)
	}
	if !p.owner.Follower() {
		t.Fatal("the ownership store still writes")
	}
	if _, err := p.events.first("stripe", "evt_1"); !errors.Is(err, store.ErrFollower) {
		t.Fatalf("a webhook record after the demotion: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(dir, "license")); err != nil {
		t.Fatal(err)
	}
	p.license.Load("") // would write the trial marker
	if _, err := os.Stat(filepath.Join(dir, "license")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the licence manager wrote after the demotion: %v", err)
	}
	select {
	case <-p.loopStop:
	default:
		t.Fatal("the ownership loop still runs")
	}
}
