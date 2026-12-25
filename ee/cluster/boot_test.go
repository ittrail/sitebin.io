//go:build ee

package cluster

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/pki"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/store"
)

func freeAddr(t *testing.T) string {
	t.Helper()
	freeAddrMu.Lock()
	defer freeAddrMu.Unlock()
	for range freeAddrTries {
		p := freeAddrLow + rand.IntN(freeAddrHigh-freeAddrLow+1)
		if freeAddrUsed[p] {
			continue
		}
		freeAddrUsed[p] = true
		ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(p)))
		if err != nil {
			continue // in use, or reserved (Windows' excluded port ranges)
		}
		a := ln.Addr().String()
		ln.Close()
		return a
	}
	t.Fatalf("no free loopback port in %d-%d after %d tries", freeAddrLow, freeAddrHigh, freeAddrTries)
	return ""
}

// freeAddr picks its ports from freeAddrLow-freeAddrHigh, below every
// ephemeral range (Linux 32768-60999, Windows 49152-65535): a port it found
// free is bound by a node only later, and in between neither a listener on
// :0 nor an outgoing connection's local port may take it (a node of a
// parallel test once could not bind its port for 30 s). It hands out each
// port once per process, so two of its callers never share one.
const (
	freeAddrLow   = 20000
	freeAddrHigh  = 32767
	freeAddrTries = 1000
)

var (
	freeAddrMu   sync.Mutex
	freeAddrUsed = map[int]bool{}
)

func TestBootSingleInstance(t *testing.T) {
	dir := preClusterFolder(t)
	before := treeSnapshot(t, dir)
	// Even a malformed cluster variable is not read without cluster mode.
	n, err := Boot(context.Background(), dir, envOf(map[string]string{"SITEBIN_CLUSTER_LISTEN": "bad", "SITEBIN_CLUSTER_NAME": "!!"}), Options{})
	if n != nil || err != nil {
		t.Fatalf("Boot = %v, %v", n, err)
	}
	if after := treeSnapshot(t, dir); after != before {
		t.Fatalf("Boot changed a single instance's folder:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

func TestBootRefusesLeftFolder(t *testing.T) {
	dir := t.TempDir()
	b, _ := encodeLeft(LeftMarker{ClusterID: "c1", NodeID: "n1", Name: "node-x", LeftAt: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)})
	if err := writeDurable(abs(dir, LeftFile), b); err != nil {
		t.Fatal(err)
	}
	n, err := Boot(context.Background(), dir, envOf(nil), Options{})
	if n != nil || !errors.Is(err, ErrLeft) || !strings.Contains(err.Error(), "node-x") || !strings.Contains(err.Error(), "2026-11-01") {
		t.Fatalf("Boot = %v, %v", n, err)
	}
}

func TestBootStartsWriter(t *testing.T) {
	dir := t.TempDir()
	addr := freeAddr(t)
	if _, err := Init(dir, InitOptions{Name: "node-a", Address: addr, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	n, err := Boot(ctx, dir, envOf(map[string]string{"SITEBIN_CLUSTER_LISTEN": addr}), Options{Logger: quietLogger()})
	if err != nil || n == nil {
		t.Fatalf("Boot = %v, %v", n, err)
	}
	t.Cleanup(func() { cancel(); <-n.Done() })
	if r, err := n.Role(); err != nil || r != RoleWriter {
		t.Fatalf("role = %v, %v", r, err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		c, err := tls.Dial("tcp", addr, &tls.Config{InsecureSkipVerify: true})
		if err == nil {
			c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no TLS listener at %s: %v", addr, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestBootJoinsFromEnvironment(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	dir := t.TempDir()
	addr := freeAddr(t)
	ctx, cancel := context.WithCancel(context.Background())
	n, err := Boot(ctx, dir, envOf(map[string]string{
		"SITEBIN_CLUSTER_JOIN": w.addr, "SITEBIN_CLUSTER_JOIN_TOKEN": newToken(t, w),
		"SITEBIN_CLUSTER_NAME": "node-b", "SITEBIN_CLUSTER_LISTEN": addr, "SITEBIN_CLUSTER_ADDRESS": addr,
	}), Options{Logger: quietLogger()})
	if err != nil || n == nil {
		t.Fatalf("Boot = %v, %v", n, err)
	}
	t.Cleanup(func() { cancel(); <-n.Done() })
	if r, _ := n.Role(); r != RoleFollower {
		t.Fatalf("role = %v", r)
	}
	st, err := w.node.State()
	if err != nil {
		t.Fatal(err)
	}
	if e, ok := st.Find("node-b"); !ok || e.ID != n.Self().NodeID {
		t.Fatalf("the writer does not list the node: %+v", st.Nodes)
	}
	// Boot returned once the bootstrap units were synced from the writer.
	sameFile(t, w.dir, dir, ".secret")
}

func TestBootIgnoresJoinWhenMember(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	dir := t.TempDir()
	if _, err := Join(context.Background(), dir, joinCfg(w, newToken(t, w), "node-b", ""), ""); err != nil {
		t.Fatal(err)
	}
	tok := newToken(t, w)
	var logs syncBuf
	ctx, cancel := context.WithCancel(context.Background())
	n, err := Boot(ctx, dir, envOf(map[string]string{
		"SITEBIN_CLUSTER_JOIN": w.addr, "SITEBIN_CLUSTER_JOIN_TOKEN": tok, "SITEBIN_CLUSTER_LISTEN": freeAddr(t),
	}), Options{Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	if err != nil || n == nil {
		t.Fatalf("Boot = %v, %v", n, err)
	}
	t.Cleanup(func() { cancel(); <-n.Done() })
	if !strings.Contains(logs.String(), "SITEBIN_CLUSTER_JOIN is ignored: this node is already a member of cluster ") {
		t.Fatalf("log = %q", logs.String())
	}
	// The token was never presented, so it still works.
	if _, err := Join(context.Background(), t.TempDir(), joinCfg(w, tok, "node-c", ""), ""); err != nil {
		t.Fatalf("the token was spent: %v", err)
	}
	sameFile(t, w.dir, dir, ".secret")
}

func TestBootJoinFailureAborts(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	tok := newToken(t, w)
	if _, err := Join(context.Background(), t.TempDir(), joinCfg(w, tok, "node-b", ""), ""); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	n, err := Boot(context.Background(), dir, envOf(map[string]string{
		"SITEBIN_CLUSTER_JOIN": w.addr, "SITEBIN_CLUSTER_JOIN_TOKEN": tok, "SITEBIN_CLUSTER_NAME": "node-c",
	}), Options{Logger: quietLogger()})
	if n != nil || err == nil || !strings.Contains(err.Error(), "TOKEN_INVALID") {
		t.Fatalf("Boot = %v, %v", n, err)
	}
	if strings.Contains(err.Error(), tok) {
		t.Fatal("the error carries the token")
	}
	if has, _ := fileExists(abs(dir, StateFile)); has {
		t.Fatal("a failed join left a cluster.json")
	}
}

func TestBootMalformedConfigAborts(t *testing.T) {
	dir := t.TempDir()
	if _, err := Init(dir, InitOptions{Name: "node-a", Address: "127.0.0.1:7443", Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	n, err := Boot(context.Background(), dir, envOf(map[string]string{"SITEBIN_CLUSTER_LISTEN": "bad"}), Options{})
	if n != nil || err == nil || !strings.Contains(err.Error(), "SITEBIN_CLUSTER_LISTEN") {
		t.Fatalf("Boot = %v, %v", n, err)
	}
}

// sameFile requires rel to hold the same bytes below both folders.
func sameFile(t *testing.T, aDir, bDir, rel string) {
	t.Helper()
	a, err := os.ReadFile(abs(aDir, rel))
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(abs(bDir, rel))
	if err != nil {
		t.Fatalf("%s: %v", rel, err)
	}
	if !bytes.Equal(a, b) {
		t.Fatalf("%s differs from the writer's", rel)
	}
}

// copyFile copies rel from one folder to the other.
func copyFile(t *testing.T, fromDir, toDir, rel string) {
	t.Helper()
	b, err := os.ReadFile(abs(fromDir, rel))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(abs(toDir, rel)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs(toDir, rel), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

type bootResult struct {
	n   *Node
	err error
}

// bootJoiner runs the Boot of a fresh node joining w through the
// environment, in the background.
func bootJoiner(ctx context.Context, t *testing.T, w *testNode, name string) (dir, addr string, res <-chan bootResult) {
	t.Helper()
	dir, addr = t.TempDir(), freeAddr(t)
	env := envOf(map[string]string{
		"SITEBIN_CLUSTER_JOIN": w.addr, "SITEBIN_CLUSTER_JOIN_TOKEN": newToken(t, w),
		"SITEBIN_CLUSTER_NAME": name, "SITEBIN_CLUSTER_LISTEN": addr, "SITEBIN_CLUSTER_ADDRESS": addr,
	})
	ch := make(chan bootResult, 1)
	go func() {
		n, err := Boot(ctx, dir, env, Options{Logger: quietLogger(), PollEvery: 100 * time.Millisecond})
		ch <- bootResult{n, err}
	}()
	return dir, addr, ch
}

// A follower holds the cluster's secret, CA key and id before Boot returns:
// the core loads .secret right after, and never makes one on a follower.
func TestBootFollowerSyncsSecretAndCAKeyFirst(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	secret, err := os.ReadFile(abs(w.dir, ".secret"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(abs(w.dir, ".secret")); err != nil {
		t.Fatal(err)
	}

	ctxB, cancelB := context.WithCancel(context.Background())
	defer cancelB()
	dirB, _, resB := bootJoiner(ctxB, t, w, "node-b")
	ctxC, cancelC := context.WithCancel(context.Background())
	defer cancelC()
	dirC, addrC, resC := bootJoiner(ctxC, t, w, "node-c")

	// The writer answers the secret as absent: both keep waiting. Each has
	// been through a whole round of the three units once its CA key is
	// here: the secret comes first, and was answered absent.
	returned := func() {
		t.Helper()
		select {
		case r := <-resB:
			t.Fatalf("Boot returned while the writer has no .secret: %v, %v", r.n, r.err)
		case r := <-resC:
			t.Fatalf("Boot returned while the writer has no .secret: %v, %v", r.n, r.err)
		default:
		}
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		returned()
		hasB, _ := fileExists(abs(dirB, CAKeyFile))
		hasC, _ := fileExists(abs(dirC, CAKeyFile))
		if hasB && hasC {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the joiners never synced a round of the bootstrap units (CA key: %v, %v)", hasB, hasC)
		}
		time.Sleep(20 * time.Millisecond)
	}
	returned()
	if has, _ := fileExists(abs(dirB, ".secret")); has {
		t.Fatal("the follower has a .secret the writer does not")
	}

	// A signal during the initial sync: Boot returns nil, nil once the node
	// is done.
	cancelC()
	select {
	case r := <-resC:
		if r.n != nil || r.err != nil {
			t.Fatalf("Boot after cancel = %v, %v", r.n, r.err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("Boot did not return within 20 s of the cancel")
	}
	if c, err := net.DialTimeout("tcp", addrC, time.Second); err == nil {
		c.Close()
		t.Fatal("the cancelled node's listener is still open")
	}

	// Boot had not returned before the writer's .secret came back, and
	// returns once it is here.
	select {
	case r := <-resB:
		t.Fatalf("Boot returned before the writer's .secret came back: %v, %v", r.n, r.err)
	default:
	}
	if err := os.WriteFile(abs(w.dir, ".secret"), secret, 0o600); err != nil {
		t.Fatal(err)
	}
	var n *Node
	select {
	case r := <-resB:
		if r.err != nil || r.n == nil {
			t.Fatalf("Boot = %v, %v", r.n, r.err)
		}
		n = r.n
	case <-time.After(20 * time.Second):
		t.Fatal("Boot did not return within 20 s of the writer's .secret coming back")
	}
	t.Cleanup(func() { cancelB(); <-n.Done() })
	if !n.Follower() || n.Journal() != nil || n.ReplWriter() != nil || n.Replica() == nil {
		t.Fatalf("follower %v, journal %v, writer %v, replica %v", n.Follower(), n.Journal(), n.ReplWriter(), n.Replica())
	}
	for _, f := range []string{".secret", CAKeyFile, CACertFile, IDFile} {
		sameFile(t, w.dir, dirB, f)
	}
}

// A follower that already holds the three files does not wait for the
// writer.
func TestBootFollowerWithFilesReturnsAtOnce(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	dir := t.TempDir()
	if _, err := Join(context.Background(), dir, joinCfg(w, newToken(t, w), "node-b", ""), ""); err != nil {
		t.Fatal(err)
	}
	copyFile(t, w.dir, dir, ".secret")
	copyFile(t, w.dir, dir, CAKeyFile)
	w.stop()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	start := time.Now()
	n, err := Boot(ctx, dir, envOf(map[string]string{"SITEBIN_CLUSTER_LISTEN": freeAddr(t)}), Options{Logger: quietLogger()})
	if err != nil || n == nil {
		t.Fatalf("Boot = %v, %v", n, err)
	}
	t.Cleanup(func() { cancel(); <-n.Done() })
	if d := time.Since(start); d > time.Second {
		t.Fatalf("Boot took %s with the writer down and the files present", d)
	}
	if !n.Follower() {
		t.Fatal("not a follower")
	}
}

// The writer's replication routes are registered before the listener is
// bound: a request that arrives the moment it is never answers 404.
func TestBootRegistersRoutesBeforeStart(t *testing.T) {
	dir := t.TempDir()
	addr := freeAddr(t)
	if _, err := Init(dir, InitOptions{Name: "node-a", Address: addr, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	writeSecret(t, dir)
	id, err := LoadIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := LoadCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	tr := &http.Transport{TLSClientConfig: &tls.Config{
		RootCAs: ca.Pool(), ServerName: pki.ServerName(id.NodeID), MinVersion: tls.VersionTLS13,
		Certificates: []tls.Certificate{id.TLSCertificate(ca.Cert)},
	}}
	t.Cleanup(tr.CloseIdleConnections)
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	status := make(chan int, 1)
	o := Options{Logger: quietLogger(), OnListen: func(a net.Addr) {
		go func() {
			code := -1
			resp, err := client.Get("https://" + a.String() + repl.JournalPath + "?after=1.0&wait=0s")
			if err == nil {
				code = resp.StatusCode
				resp.Body.Close()
			}
			select {
			case status <- code:
			default:
			}
		}()
	}}
	ctx, cancel := context.WithCancel(context.Background())
	n, err := Boot(ctx, dir, envOf(map[string]string{"SITEBIN_CLUSTER_LISTEN": addr}), o)
	if err != nil || n == nil {
		cancel()
		t.Fatalf("Boot = %v, %v", n, err)
	}
	t.Cleanup(func() { cancel(); <-n.Done() })
	select {
	case code := <-status:
		if code == http.StatusNotFound || code == -1 {
			t.Fatalf("the journal route answered %d at the listener's first moment", code)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("OnListen was never called")
	}
	if n.Follower() || n.Journal() == nil || n.ReplWriter() == nil || n.Replica() != nil {
		t.Fatalf("writer: follower %v, journal %v, writer %v, replica %v", n.Follower(), n.Journal(), n.ReplWriter(), n.Replica())
	}
}

func TestOpenRefusesClusterIDMismatch(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	fdir, _ := listMember(t, w, "node-b", "")
	w.stop()
	for _, dir := range []string{fdir, w.dir} {
		if err := writeDurable(abs(dir, IDFile), []byte(ids.New()+"\n")); err != nil {
			t.Fatal(err)
		}
		if n, err := Open(dir, Config{}, Options{Logger: quietLogger()}); !errors.Is(err, ErrIDMismatch) {
			t.Fatalf("Open = %v, %v", n, err)
		}
	}
}

func TestOpenWriterWithoutID(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	fdir, _ := listMember(t, w, "node-b", "")
	w.stop()
	for _, dir := range []string{fdir, w.dir} {
		if err := os.Remove(abs(dir, IDFile)); err != nil {
			t.Fatal(err)
		}
	}
	_, err := Open(w.dir, Config{}, Options{Logger: quietLogger()})
	if err == nil || !strings.Contains(err.Error(), "cluster/id is missing; restore it from a backup") {
		t.Fatalf("a writer without cluster/id: %v", err)
	}
	// A follower gets it from the writer.
	n, err := Open(fdir, Config{}, Options{Logger: quietLogger()})
	if err != nil || !n.Follower() {
		t.Fatalf("a follower without cluster/id: %v, %v", n, err)
	}
	for _, dir := range []string{fdir, w.dir} {
		if has, _ := fileExists(abs(dir, IDFile)); has {
			t.Fatal("Open wrote a cluster/id")
		}
	}
}

// A writer that adopts a state naming another writer stops its writers
// (onDemote) and then ends, so the process starts again as a follower.
func TestRoleChangeEndsTheNode(t *testing.T) {
	var logs syncBuf
	w := newWriter(t, "node-w", Options{PollEvery: 50 * time.Millisecond,
		Logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))})
	we, _ := mustState(t, w).Node(w.node.Self().NodeID)
	cid := mustState(t, w).ClusterID
	var demotes atomic.Int32
	w.node.SetOnDemote(func() { demotes.Add(1) })
	fakeMember(t, w, w, func(d NodeEntry) PollResponse {
		return PollResponse{Protocol: Protocol, NodeID: d.ID, State: State{Format: StateFormat,
			ClusterID: cid, Epoch: 2, Revision: 1, Writer: d.ID,
			Nodes: []NodeEntry{we, d}, UpdatedAt: time.Now()}}
	})
	select {
	case err := <-w.node.Ended():
		if demotes.Load() != 1 {
			t.Fatalf("onDemote ran %d times before Ended yielded", demotes.Load())
		}
		want := "the cluster's writer is now node-d (epoch 2); this node ends to start again in its new role"
		if err == nil || err.Error() != want {
			t.Fatalf("Ended = %v, want %q", err, want)
		}
		// The core tells a role change from a failure by the sentinel,
		// which is the core's own.
		if !errors.Is(err, ErrRoleChanged) || !errors.Is(err, ext.ErrRoleChanged) {
			t.Fatalf("Ended = %v, which does not wrap ErrRoleChanged", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Ended never yielded")
	}
	select {
	case _, open := <-w.node.Ended():
		if open {
			t.Fatal("Ended yielded twice")
		}
	case <-time.After(time.Second):
		t.Fatal("Ended did not close after its one error")
	}
	if demotes.Load() != 1 {
		t.Fatalf("onDemote ran %d times", demotes.Load())
	}
	// The node says once which way its role went and who writes now; main's
	// exit line adds the restart policy.
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		if strings.Contains(l, "level=WARN") && strings.Contains(l, "start again") {
			lines = append(lines, l)
		}
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "this node is no longer the writer") ||
		!strings.Contains(lines[0], "writer=node-d") || !strings.Contains(lines[0], "epoch=2") {
		t.Fatalf("want one WARN line naming the demotion and the new writer, got:\n%s", strings.Join(lines, "\n"))
	}
}

// Drain waits for a request the cluster listener is still answering.
func TestDrainWaitsForInFlight(t *testing.T) {
	dir := t.TempDir()
	addr := freeAddr(t)
	if _, err := Init(dir, InitOptions{Name: "node-a", Address: addr, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	writeSecret(t, dir)
	ctx, cancel := context.WithCancel(context.Background())
	n, err := Boot(ctx, dir, envOf(map[string]string{"SITEBIN_CLUSTER_LISTEN": addr}), Options{Logger: quietLogger()})
	if err != nil || n == nil {
		cancel()
		t.Fatalf("Boot = %v, %v", n, err)
	}
	t.Cleanup(func() { cancel(); <-n.Done() })
	// The listener binds in the background after Start.
	for deadline := time.Now().Add(5 * time.Second); ; {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no listener at %s: %v", addr, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	started := make(chan struct{})
	var wrote atomic.Bool
	n.Handle("GET /test/slow", http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		close(started)
		time.Sleep(300 * time.Millisecond)
		fmt.Fprint(rw, "ok")
		wrote.Store(true)
	}))
	answered := make(chan string, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodGet, NodeURL(n.Self().NodeID, "/test/slow"), nil)
		resp, err := n.Client().Do(req)
		if err != nil {
			answered <- err.Error()
			return
		}
		defer resp.Body.Close()
		var b bytes.Buffer
		b.ReadFrom(resp.Body)
		answered <- b.String()
	}()
	select {
	case <-started:
	case got := <-answered:
		t.Fatalf("the request never reached the handler: %s", got)
	case <-time.After(5 * time.Second):
		t.Fatal("the request never reached the handler")
	}
	cancel()
	t0 := time.Now()
	n.Drain(2 * time.Second)
	if !wrote.Load() {
		t.Fatal("Drain returned before the handler wrote its answer")
	}
	if d := time.Since(t0); d >= 2*time.Second {
		t.Fatalf("Drain waited its whole bound (%s)", d)
	}
	if got := <-answered; got != "ok" {
		t.Fatalf("the in-flight request got %q", got)
	}
}

// loseSites leaves dir as an unmounted disk of sites/ does: the edit index names
// a site, and sites/ is empty. back puts the site there again.
func loseSites(t *testing.T, dir string) (back func()) {
	t.Helper()
	for _, d := range []string{"sites", "edit-index"} {
		if err := os.MkdirAll(abs(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(abs(dir, "edit-index/"+ids.NewEditID()), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		site := abs(dir, "sites/"+ids.NewViewID())
		if err := os.Mkdir(site, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(site, "meta.json"), []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// A writer whose sites are missing does not start, and nothing is written: its
// followers would delete their copies. With the disk back it starts.
func TestBootRefusesAWriterWithoutItsSites(t *testing.T) {
	dir := t.TempDir()
	addr := freeAddr(t)
	if _, err := Init(dir, InitOptions{Name: "node-a", Address: addr, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	back := loseSites(t, dir)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	boot := func() (*Node, error) {
		return Boot(ctx, dir, envOf(map[string]string{"SITEBIN_CLUSTER_LISTEN": addr}), Options{Logger: quietLogger()})
	}
	before := treeSnapshot(t, dir)
	n, err := boot()
	if n != nil || !errors.Is(err, store.ErrSitesLost) {
		t.Fatalf("Boot = %v, %v; want ErrSitesLost", n, err)
	}
	for _, part := range []string{"sites/", "Mount the disk", "edit-index/"} {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("the refusal does not say %q: %v", part, err)
		}
	}
	if after := treeSnapshot(t, dir); after != before {
		t.Errorf("a refused start changed the folder:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	back()
	if n, err = boot(); err != nil || n == nil {
		t.Fatalf("with the sites back: Boot = %v, %v", n, err)
	}
	cancel()
	<-n.Done()
}
