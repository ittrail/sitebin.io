//go:build ee

package ee

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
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
	"github.com/ittrail/sitebin.io/ee/cluster/forward"
	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/ee/cluster/pki"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/internal/caddygen"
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

// askForward sends a forward to the forward route of p's own node, whose
// folder is dir, on its cluster listener (SITEBIN_CLUSTER_LISTEN), with the
// node's own member certificate: a follower's state need not list its own
// address. set adds the forward's three headers.
func askForward(t *testing.T, p *provider, dir string, set bool) *http.Response {
	t.Helper()
	ca, err := cluster.LoadCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	self := p.cluster.Self()
	tr := &http.Transport{TLSClientConfig: &tls.Config{
		MinVersion:   tls.VersionTLS13,
		RootCAs:      ca.Pool(),
		ServerName:   pki.ServerName(self.NodeID),
		Certificates: []tls.Certificate{self.TLSCertificate(ca.Cert)},
	}}
	t.Cleanup(tr.CloseIdleConnections)
	cli := &http.Client{Transport: tr, Timeout: 10 * time.Second}
	req, err := http.NewRequest(http.MethodGet, "https://"+os.Getenv("SITEBIN_CLUSTER_LISTEN")+forward.Path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if set {
		req.Header.Set(forward.ClientIPHeader, "203.0.113.7")
		req.Header.Set(forward.HostHeader, "example.test")
		req.Header.Set(forward.URIHeader, "/hello?x=1")
	}
	resp, err := cli.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// wireCode is the cluster error code of an answer, "" when it has none.
func wireCode(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	var e struct{ Error string }
	json.NewDecoder(resp.Body).Decode(&e)
	return e.Error
}

// Init attaches the node's intake on either role: the node is the core's
// router, and its forward route, 503 NOT_READY until then, is the intake's
// from then on. The writer's hands a forward to this node's Caddy on the
// loopback intake port; a follower's refuses it as NOT_WRITER. A single
// instance has nothing to attach.
func TestProviderAttachesForward(t *testing.T) {
	t.Run("writer", func(t *testing.T) {
		t.Setenv("SITEBIN_ACCOUNT_MODE", "accounts")
		dir := writerFolder(t)
		p := bootProvider(t, dir)
		router, ok := p.Cluster().(ext.ClusterRouter)
		if !ok {
			t.Fatalf("the cluster node %T is not an ext.ClusterRouter", p.Cluster())
		}
		tok := router.PeerToken()
		if b, err := hex.DecodeString(tok); err != nil || len(b) != 32 {
			t.Fatalf("the peer token %q is not 32 bytes in hex", tok)
		}
		waitListening(t, os.Getenv("SITEBIN_CLUSTER_LISTEN"))
		resp := askForward(t, p, dir, true)
		if code := wireCode(t, resp); resp.StatusCode != http.StatusServiceUnavailable || code != "NOT_READY" {
			t.Fatalf("before Init the intake answered %d %s, want 503 NOT_READY", resp.StatusCode, code)
		}

		host := &clusterHost{fakeHost: &fakeHost{dir: dir, sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}}
		if err := initT(t, p, host); err != nil {
			t.Fatalf("Init: %v", err)
		}
		// A forward without its headers is the intake's own refusal, which
		// needs no Caddy.
		resp = askForward(t, p, dir, false)
		if code := wireCode(t, resp); resp.StatusCode != http.StatusBadRequest || code != "BAD_REQUEST" {
			t.Fatalf("after Init the intake answered %d %s, want its 400 BAD_REQUEST", resp.StatusCode, code)
		}

		// The intake's production dial goes to 127.0.0.1 on the intake port.
		t.Run("the dial reaches 127.0.0.1 on the intake port", func(t *testing.T) {
			ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", caddygen.IntakePort))
			if err != nil {
				t.Skipf("127.0.0.1:%s is taken on this host, so the intake's production dial cannot be checked here: %v", caddygen.IntakePort, err)
			}
			t.Cleanup(func() { ln.Close() })
			seen := make(chan string, 1)
			go func() {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				defer c.Close()
				c.SetDeadline(time.Now().Add(10 * time.Second))
				br := bufio.NewReader(c)
				src, _, err := forward.ReadProxyV2(br)
				if err != nil {
					seen <- "no PROXY header: " + err.Error()
					return
				}
				req, err := http.ReadRequest(br)
				if err != nil {
					seen <- "no request: " + err.Error()
					return
				}
				seen <- strings.Join([]string{src.Addr().String(), req.Host, req.RequestURI, req.Header.Get(ext.PeerTokenHeader)}, " ")
				io.WriteString(c, "HTTP/1.1 204 No Content\r\nConnection: close\r\n\r\n")
			}()
			resp := askForward(t, p, dir, true)
			resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent || resp.Header.Get(forward.ForwardedHeader) != "1" {
				t.Fatalf("a forward got %d (%s %q), want the intake port's 204", resp.StatusCode, forward.ForwardedHeader, resp.Header.Get(forward.ForwardedHeader))
			}
			select {
			case got := <-seen:
				if want := "203.0.113.7 example.test /hello?x=1 " + tok; got != want {
					t.Errorf("the intake port saw %q, want %q", got, want)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the intake port saw nothing")
			}
		})
	})

	t.Run("follower", func(t *testing.T) {
		t.Setenv("SITEBIN_ACCOUNT_MODE", "accounts")
		dir, _ := followerFolder(t)
		p := bootProvider(t, dir)
		if !p.Follower() {
			t.Fatal("not a follower")
		}
		waitListening(t, os.Getenv("SITEBIN_CLUSTER_LISTEN"))
		resp := askForward(t, p, dir, true)
		if code := wireCode(t, resp); resp.StatusCode != http.StatusServiceUnavailable || code != "NOT_READY" {
			t.Fatalf("before Init the follower's intake answered %d %s, want 503 NOT_READY", resp.StatusCode, code)
		}
		host := &clusterHost{fakeHost: &fakeHost{dir: dir, sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}}
		if err := initT(t, p, host); err != nil {
			t.Fatalf("Init: %v", err)
		}
		resp = askForward(t, p, dir, true)
		if code := wireCode(t, resp); resp.StatusCode != http.StatusConflict || code != "NOT_WRITER" {
			t.Fatalf("after Init the follower's intake answered %d %s, want 409 NOT_WRITER", resp.StatusCode, code)
		}
	})

	t.Run("single instance", func(t *testing.T) {
		p := newProvider()
		if err := initT(t, p, &fakeHost{dir: t.TempDir(), sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}); err != nil {
			t.Fatalf("Init: %v", err)
		}
		p.wireClusterServing(nil)
		if p.Cluster() != nil {
			t.Fatalf("a single instance has a cluster node: %v", p.Cluster())
		}
	})
}

// hitsClusterHost is the fake cluster host that also takes followers'
// statistics (ext.HitsHost), recording each batch with its peer.
type hitsClusterHost struct {
	*clusterHost
	got  chan [2]string // (peer, batch)
	salt []byte
}

func (h *hitsClusterHost) AcceptHits(peer string, batch []byte) error {
	h.got <- [2]string{peer, string(batch)}
	return nil
}

func (h *hitsClusterHost) Salt(string) ([]byte, error) { return h.salt, nil }

// bootFollowerOf joins a fresh folder to the writer whose folder is wdir and
// whose cluster listener is waddr, and boots it as a bare cluster node.
func bootFollowerOf(t *testing.T, wdir, waddr string) *cluster.Node {
	t.Helper()
	tok, _, err := cluster.CreateToken(wdir, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if _, err := cluster.Join(context.Background(), dir, cluster.Config{Join: waddr, JoinToken: tok, Name: "node-b"}, ""); err != nil {
		t.Fatal(err)
	}
	faddr := freeClusterAddr(t)
	ctx, cancel := context.WithCancel(context.Background())
	n, err := cluster.Boot(ctx, dir, func(k string) string {
		if k == "SITEBIN_CLUSTER_LISTEN" {
			return faddr
		}
		return ""
	}, cluster.Options{Logger: quietSlog()})
	if err != nil || n == nil {
		cancel()
		t.Fatalf("follower Boot = %v, %v", n, err)
	}
	t.Cleanup(func() { cancel(); <-n.Done() })
	if !n.Follower() {
		t.Fatal("the joined node is not a follower")
	}
	return n
}

// errorLines captures the default logger's ERROR lines until the test ends.
func errorLines(t *testing.T) *syncBuf {
	t.Helper()
	buf := &syncBuf{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelError})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

// Init on the writer hands the node the host's side of followers'
// statistics: a follower's batch reaches it and the day's salt comes from it.
// A host without one is logged at ERROR once, and the writer answers
// followers NOT_READY, which they retry. A follower's Init attaches nothing.
func TestProviderAttachesHits(t *testing.T) {
	if _, ok := any((*cluster.Node)(nil)).(ext.ClusterHits); !ok {
		t.Fatal("*cluster.Node is not an ext.ClusterHits")
	}
	ctx := func(t *testing.T) context.Context {
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		t.Cleanup(cancel)
		return c
	}

	t.Run("writer", func(t *testing.T) {
		t.Setenv("SITEBIN_ACCOUNT_MODE", "accounts")
		dir := writerFolder(t)
		waddr := os.Getenv("SITEBIN_CLUSTER_LISTEN")
		p := bootProvider(t, dir)
		logs := errorLines(t)
		host := &hitsClusterHost{
			clusterHost: &clusterHost{fakeHost: &fakeHost{dir: dir, sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}},
			got:         make(chan [2]string, 4),
			salt:        bytes.Repeat([]byte{9}, 32),
		}
		if err := initT(t, p, host); err != nil {
			t.Fatalf("Init: %v", err)
		}
		if strings.Contains(logs.String(), "HitsHost") {
			t.Errorf("a host with ext.HitsHost was logged:\n%s", logs)
		}
		waitListening(t, waddr)
		f := bootFollowerOf(t, dir, waddr)
		batch := []byte(`{"boot":"b1","seq":1,"views":{"x":1}}`)
		if err := f.SendHits(ctx(t), batch); err != nil {
			t.Fatalf("SendHits = %v", err)
		}
		select {
		case got := <-host.got:
			if got != [2]string{f.Self().NodeID, string(batch)} {
				t.Errorf("the host got %q, want (%s, %s)", got, f.Self().NodeID, batch)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the host got no batch")
		}
		// Today by the writer's clock (UTC): the salt route answers no date
		// outside yesterday..tomorrow.
		if salt, err := f.HitsSalt(ctx(t), time.Now().UTC().Format("2006-01-02")); err != nil || !bytes.Equal(salt, host.salt) {
			t.Errorf("HitsSalt = %x, %v; want the host's", salt, err)
		}
	})

	t.Run("writer without ext.HitsHost", func(t *testing.T) {
		t.Setenv("SITEBIN_ACCOUNT_MODE", "accounts")
		dir := writerFolder(t)
		waddr := os.Getenv("SITEBIN_CLUSTER_LISTEN")
		p := bootProvider(t, dir)
		logs := errorLines(t)
		host := &clusterHost{fakeHost: &fakeHost{dir: dir, sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}}
		if err := initT(t, p, host); err != nil {
			t.Fatalf("Init: %v", err)
		}
		if n := strings.Count(logs.String(), "ext.HitsHost"); n != 1 || !strings.Contains(logs.String(), "level=ERROR") {
			t.Errorf("a host without ext.HitsHost was logged %d times at ERROR, want once:\n%s", n, logs)
		}
		// What happens is said: followers are answered NOT_READY and retry.
		if l := logs.String(); !strings.Contains(l, "NOT_READY") || !strings.Contains(l, "retry") || strings.Contains(l, "refused") {
			t.Errorf("the ERROR line does not say followers are answered NOT_READY and retry:\n%s", l)
		}
		waitListening(t, waddr)
		f := bootFollowerOf(t, dir, waddr)
		err := f.SendHits(ctx(t), []byte(`{"boot":"b1","seq":1}`))
		var pe *cluster.PeerError
		if !errors.As(err, &pe) || pe.Code != "NOT_READY" || errors.Is(err, ext.ErrBadBatch) {
			t.Errorf("SendHits = %v, want the writer's NOT_READY, which is retried", err)
		}
	})

	t.Run("follower", func(t *testing.T) {
		t.Setenv("SITEBIN_ACCOUNT_MODE", "accounts")
		dir, _ := followerFolder(t)
		p := bootProvider(t, dir)
		logs := errorLines(t)
		host := &clusterHost{fakeHost: &fakeHost{dir: dir, sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}}
		if err := initT(t, p, host); err != nil {
			t.Fatalf("Init: %v", err)
		}
		if strings.Contains(logs.String(), "HitsHost") {
			t.Errorf("a follower's Init asked for ext.HitsHost:\n%s", logs)
		}
	})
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
