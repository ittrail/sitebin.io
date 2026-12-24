//go:build ee

package cluster

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/repl"
)

// The health listener a distributor asks.

func healthAsk(h http.Handler, method, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(method, path, nil))
	return w
}

// isHealth fails the test unless w is a health answer with this status and
// body: plain text, never cached, and no header beyond the answer's own.
func isHealth(t *testing.T, what string, w *httptest.ResponseRecorder, code int, body string) {
	t.Helper()
	if w.Code != code || w.Body.String() != body {
		t.Errorf("%s = %d %q, want %d %q", what, w.Code, w.Body.String(), code, body)
	}
	if ct := w.Header().Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Errorf("%s: Content-Type %q", what, ct)
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("%s: Cache-Control %q", what, cc)
	}
	for k := range w.Header() {
		if !slices.Contains([]string{"Content-Type", "Cache-Control", "Content-Length", "Allow"}, k) {
			t.Errorf("%s: an unexpected header %s: %q", what, k, w.Header().Get(k))
		}
	}
}

// checkHealthRefusals checks the answers to the paths and methods the
// handler does not serve: a 405 naming GET and HEAD for any other method,
// whatever the path (OPTIONS * included), and a 404 for any other path.
func checkHealthRefusals(t *testing.T, h http.Handler) {
	t.Helper()
	for _, p := range []string{"/x", "/", "/serve/", "/SERVE", "/writer/x", "/serve%2F"} {
		isHealth(t, "GET "+p, healthAsk(h, http.MethodGet, p), http.StatusNotFound, "not found\n")
		isHealth(t, "HEAD "+p, healthAsk(h, http.MethodHead, p), http.StatusNotFound, "")
	}
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodOptions, "PATCH"} {
		for _, p := range []string{"/serve", "/writer", "/x", "*"} {
			w := healthAsk(h, m, p)
			isHealth(t, m+" "+p, w, http.StatusMethodNotAllowed, "method not allowed\n")
			if a := w.Header().Get("Allow"); a != "GET, HEAD" {
				t.Errorf("%s %s: Allow %q", m, p, a)
			}
		}
	}
}

func TestHealthServe(t *testing.T) {
	clk := newFakeClock()
	w := openWriter(t, "w", Options{Version: "1.2.3"})
	n := openFollower(t, w, "f", true, Options{Version: "1.2.3", Now: clk.Now})
	fp := &fakeProgress{p: currentProgress(clk.Now())}
	n.progress = fp.get
	h := n.HealthHandler()
	n.EdgeReady()

	if !n.InRotation() {
		t.Fatalf("the follower is not in rotation: %+v", n.Currency())
	}
	isHealth(t, "GET /serve in rotation", healthAsk(h, http.MethodGet, "/serve"), 200, "in rotation\n")
	isHealth(t, "HEAD /serve in rotation", healthAsk(h, http.MethodHead, "/serve"), 200, "")
	isHealth(t, "GET /serve?x=1 in rotation", healthAsk(h, http.MethodGet, "/serve?x=1"), 200, "in rotation\n")
	if cl := healthAsk(h, http.MethodHead, "/serve").Header().Get("Content-Length"); cl != "12" {
		t.Errorf("HEAD /serve: Content-Length %q, want GET's 12", cl)
	}

	// Out of contact for longer than StaleAfter: out of rotation.
	fp.set(func(p *repl.Progress) { p.Contact = clk.Now().Add(-2 * time.Hour) })
	clk.Advance(time.Second)
	if n.InRotation() {
		t.Fatalf("still in rotation: %+v", n.Currency())
	}
	isHealth(t, "GET /serve out of rotation", healthAsk(h, http.MethodGet, "/serve"), 503, "not in rotation\n")
	isHealth(t, "HEAD /serve out of rotation", healthAsk(h, http.MethodHead, "/serve"), 503, "")

	// Back in contact: in rotation again, asked per request.
	fp.set(func(p *repl.Progress) { p.Contact = clk.Now() })
	clk.Advance(time.Second)
	isHealth(t, "GET /serve back in rotation", healthAsk(h, http.MethodGet, "/serve"), 200, "in rotation\n")

	checkHealthRefusals(t, h)
}

// Until this node's edge runs (EdgeReady: its Caddy listens, forwarding is
// on), the health listener answers 503 on both paths, whatever the node's
// state: a distributor would otherwise send visitors to ports that refuse
// them. The serving gate is not the health listener's:
// InRotation answers as before. From EdgeReady on, today's answers.
func TestHealthWaitsForTheEdge(t *testing.T) {
	logs := &syncBuf{}
	w := openWriter(t, "w", Options{Version: "1.2.3", Logger: slog.New(slog.NewTextHandler(logs, nil))})
	h := w.node.HealthHandler()
	clk := newFakeClock()
	f := openFollower(t, w, "f", true, Options{Version: "1.2.3", Now: clk.Now})
	fp := &fakeProgress{p: currentProgress(clk.Now())}
	f.progress = fp.get
	fh := f.HealthHandler()
	if !w.node.InRotation() || !w.node.servingWriter() || !f.InRotation() {
		t.Fatalf("the nodes are not in rotation: writer %+v, follower %+v", w.node.Currency(), f.Currency())
	}

	for _, m := range []string{http.MethodGet, http.MethodHead} {
		body := func(s string) string {
			if m == http.MethodHead {
				return ""
			}
			return s
		}
		isHealth(t, m+" /serve on the writer before its edge", healthAsk(h, m, "/serve"), 503, body("not in rotation\n"))
		isHealth(t, m+" /writer on the writer before its edge", healthAsk(h, m, "/writer"), 503, body("not the writer\n"))
		isHealth(t, m+" /serve on a follower before its edge", healthAsk(fh, m, "/serve"), 503, body("not in rotation\n"))
		isHealth(t, m+" /writer on a follower before its edge", healthAsk(fh, m, "/writer"), 503, body("not the writer\n"))
	}
	checkHealthRefusals(t, h)
	if !w.node.InRotation() || !f.InRotation() {
		t.Error("the edge's wait took a node out of rotation for the serving gate")
	}
	// What the nodes report follows their /serve: out, with the reason.
	for _, c := range []Currency{w.node.Currency(), f.Currency()} {
		if c.InRotation || !slices.Contains(c.Reasons, edgeNotReady) {
			t.Errorf("before its edge a node reports in rotation %v, reasons %q; want out, because %q", c.InRotation, c.Reasons, edgeNotReady)
		}
	}

	// The writer's edge runs; the follower's does not yet.
	w.node.EdgeReady()
	isHealth(t, "GET /serve on the writer", healthAsk(h, http.MethodGet, "/serve"), 200, "in rotation\n")
	isHealth(t, "GET /writer on the writer", healthAsk(h, http.MethodGet, "/writer"), 200, "writer\n")
	isHealth(t, "HEAD /writer on the writer", healthAsk(h, http.MethodHead, "/writer"), 200, "")
	isHealth(t, "GET /serve on a follower before its edge", healthAsk(fh, http.MethodGet, "/serve"), 503, "not in rotation\n")
	f.EdgeReady()
	isHealth(t, "GET /serve on a follower", healthAsk(fh, http.MethodGet, "/serve"), 200, "in rotation\n")
	isHealth(t, "GET /writer on a follower", healthAsk(fh, http.MethodGet, "/writer"), 503, "not the writer\n")

	// Ready is for the process: a second call changes nothing and says
	// nothing again, and the node's state decides from then on.
	w.node.EdgeReady()
	if n := strings.Count(logs.String(), "health listener answers from this node's state"); n != 1 {
		t.Errorf("the edge was said ready %d times, want once:\n%s", n, logs)
	}
	fp.set(func(p *repl.Progress) { p.Contact = clk.Now().Add(-2 * time.Hour) })
	clk.Advance(time.Second)
	isHealth(t, "GET /serve on a follower out of rotation", healthAsk(fh, http.MethodGet, "/serve"), 503, "not in rotation\n")
}

func TestHealthWriter(t *testing.T) {
	w := openWriter(t, "w", Options{Version: "1.2.3"})
	h := w.node.HealthHandler()
	w.node.EdgeReady()
	isHealth(t, "GET /writer", healthAsk(h, http.MethodGet, "/writer"), 200, "writer\n")
	isHealth(t, "HEAD /writer", healthAsk(h, http.MethodHead, "/writer"), 200, "")
	isHealth(t, "GET /serve on the writer", healthAsk(h, http.MethodGet, "/serve"), 200, "in rotation\n")
	checkHealthRefusals(t, h)

	// `sitebin cluster serve off` runs in another process: the writer's
	// state in memory learns it at the next poll round.
	if err := cliServe(w.dir, io.Discard, []string{"off", "w"}); err != nil {
		t.Fatal(err)
	}
	pollOnce(t, w.node)
	isHealth(t, "GET /writer switched off", healthAsk(h, http.MethodGet, "/writer"), 503, "not the writer\n")
	isHealth(t, "HEAD /writer switched off", healthAsk(h, http.MethodHead, "/writer"), 503, "")
	isHealth(t, "GET /serve switched off", healthAsk(h, http.MethodGet, "/serve"), 503, "not in rotation\n")
	if err := cliServe(w.dir, io.Discard, []string{"on", "w"}); err != nil {
		t.Fatal(err)
	}
	pollOnce(t, w.node)
	isHealth(t, "GET /writer switched on again", healthAsk(h, http.MethodGet, "/writer"), 200, "writer\n")

	// A follower is never the writer: not in rotation, and not when its state
	// in memory already names it (a promotion its process has not restarted
	// for).
	clk := newFakeClock()
	f := openFollower(t, w, "f", true, Options{Version: "1.2.3", Now: clk.Now})
	fp := &fakeProgress{p: currentProgress(clk.Now())}
	f.progress = fp.get
	fh := f.HealthHandler()
	f.EdgeReady()
	isHealth(t, "GET /serve on a follower", healthAsk(fh, http.MethodGet, "/serve"), 200, "in rotation\n")
	isHealth(t, "GET /writer on a follower", healthAsk(fh, http.MethodGet, "/writer"), 503, "not the writer\n")
	isHealth(t, "HEAD /writer on a follower", healthAsk(fh, http.MethodHead, "/writer"), 503, "")
	promoted := *f.cur.Load()
	promoted.Writer, promoted.Revision = f.Self().NodeID, promoted.Revision+1
	f.setCur(promoted)
	isHealth(t, "GET /writer on a follower named the writer", healthAsk(fh, http.MethodGet, "/writer"), 503, "not the writer\n")

	// A writer whose state in memory names another writer (it was demoted
	// and its node ends) stops answering at once.
	demoted := *w.node.cur.Load()
	demoted.Writer, demoted.Revision = f.Self().NodeID, demoted.Revision+1
	w.node.setCur(demoted)
	isHealth(t, "GET /writer on a demoted writer", healthAsk(h, http.MethodGet, "/writer"), 503, "not the writer\n")
}

func TestHealthServerSettings(t *testing.T) {
	w := openWriter(t, "w", Options{})
	srv := w.node.healthServer()
	if srv.ReadHeaderTimeout != 5*time.Second || srv.ReadTimeout != 5*time.Second || srv.WriteTimeout != 5*time.Second {
		t.Errorf("timeouts: header %v read %v write %v, want 5 s each", srv.ReadHeaderTimeout, srv.ReadTimeout, srv.WriteTimeout)
	}
	if srv.IdleTimeout != 60*time.Second || srv.MaxHeaderBytes != 8<<10 {
		t.Errorf("idle %v, header bytes %d, want 60 s and 8 KiB", srv.IdleTimeout, srv.MaxHeaderBytes)
	}
	if srv.TLSConfig != nil {
		t.Error("the health listener is plain HTTP")
	}
	if !srv.DisableGeneralOptionsHandler {
		t.Error("net/http answers OPTIONS * itself")
	}
}

// goroutineID is the id of the calling goroutine.
func goroutineID(t *testing.T) int {
	t.Helper()
	buf := make([]byte, 64)
	buf = buf[:runtime.Stack(buf, false)]
	var id int
	if _, err := fmt.Sscanf(string(buf), "goroutine %d ", &id); err != nil {
		t.Fatalf("cannot read the goroutine id from %q: %v", buf, err)
	}
	return id
}

// startedGoroutines returns the stacks of the goroutines that (*Node).start,
// called in this test's goroutine, created and that still run: the node's
// own, whatever other tests left running.
func startedGoroutines(t *testing.T) []string {
	t.Helper()
	marker := fmt.Sprintf("created by github.com/ittrail/sitebin.io/ee/cluster.(*Node).start in goroutine %d\n", goroutineID(t))
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	var out []string
	for _, g := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(g+"\n", marker) {
			out = append(out, g)
		}
	}
	return out
}

// healthLoops counts the stacks running the health loop.
func healthLoops(stacks []string) int {
	n := 0
	for _, g := range stacks {
		if strings.Contains(g, "ee/cluster.(*Node).healthLoop(") {
			n++
		}
	}
	return n
}

// healthClient asks a health listener: one connection per request, so none
// outlives the test.
func healthClient() *http.Client {
	return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
}

func healthGet(t *testing.T, method, url string, hdr map[string]string) (int, string, http.Header) {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := healthClient().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s %s: reading the answer: %v", method, url, err)
	}
	return resp.StatusCode, string(b), resp.Header
}

// rawAsk sends req, a request's text, on a new connection to addr and reads
// one answer: the headers as they came, Date and all.
func rawAsk(t *testing.T, addr, req string) (*http.Response, string) {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(c, req); err != nil {
		t.Fatal(err)
	}
	return readAnswer(t, bufio.NewReader(c))
}

func readAnswer(t *testing.T, br *bufio.Reader) (*http.Response, string) {
	t.Helper()
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("reading the answer: %v", err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading the answer's body: %v", err)
	}
	return resp, string(b)
}

// startHealthNode starts a one-node cluster with a health listener on a
// loopback port, its edge ready, and returns the node, that port's address
// and the end of the run.
func startHealthNode(t *testing.T, o Options) (n *Node, health string, cancel func()) {
	t.Helper()
	dir, addr := initWriterDir(t)
	bound := make(chan net.Addr, 4)
	o.Logger = quietLogger()
	o.OnHealthListen = func(a net.Addr) { bound <- a }
	n, err := Open(dir, Config{Listen: addr, HealthListen: "127.0.0.1:0"}, o)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	n.Start(ctx)
	n.EdgeReady()
	t.Cleanup(func() { cancel(); waitDone(t, n, 30*time.Second) })
	select {
	case a := <-bound:
		return n, a.String(), cancel
	case <-time.After(10 * time.Second):
		t.Fatal("the health listener was never bound")
		return nil, "", nil
	}
}

// initWriterDir makes a one-node cluster in a new folder, for a node a test
// opens and starts itself.
func initWriterDir(t *testing.T) (dir, addr string) {
	t.Helper()
	dir, addr = t.TempDir(), freeAddr(t)
	if _, err := Init(dir, InitOptions{Name: "node-a", Address: addr, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	return dir, addr
}

func TestHealthListenerBinds(t *testing.T) {
	dir, addr := initWriterDir(t)
	bound := make(chan net.Addr, 4)
	n, err := Open(dir, Config{Listen: addr, HealthListen: "127.0.0.1:0"}, Options{Logger: quietLogger(),
		OnHealthListen: func(a net.Addr) { bound <- a }})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	n.Start(ctx)
	t.Cleanup(func() { cancel(); waitDone(t, n, 30*time.Second) })
	var ha net.Addr
	select {
	case ha = <-bound:
	case <-time.After(10 * time.Second):
		t.Fatal("the health listener was never bound")
	}
	if a, ok := ha.(*net.TCPAddr); !ok || !a.IP.IsLoopback() || a.Port == 0 {
		t.Fatalf("OnHealthListen reported %v", ha)
	}
	base := "http://" + ha.String()

	// Before the edge runs, both paths are 503 on the wire too.
	for _, c := range []struct{ path, body string }{{"/serve", "not in rotation\n"}, {"/writer", "not the writer\n"}} {
		if code, body, _ := healthGet(t, http.MethodGet, base+c.path, nil); code != 503 || body != c.body {
			t.Errorf("GET %s before the edge = %d %q", c.path, code, body)
		}
	}
	n.EdgeReady()
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, "/serve", "in rotation\n"},
		{http.MethodGet, "/writer", "writer\n"},
		{http.MethodHead, "/serve", ""},
		{http.MethodHead, "/writer", ""},
	} {
		code, body, h := healthGet(t, c.method, base+c.path, nil)
		if code != 200 || body != c.body || h.Get("Content-Type") != "text/plain; charset=utf-8" || h.Get("Cache-Control") != "no-store" {
			t.Errorf("%s %s = %d %q %v", c.method, c.path, code, body, h)
		}
	}
	if code, body, _ := healthGet(t, http.MethodGet, base+"/nodes", nil); code != 404 || body != "not found\n" {
		t.Errorf("GET /nodes = %d %q", code, body)
	}
	// On the wire: the answer's own headers and net/http's Date, nothing
	// else; OPTIONS * is the handler's 405, not net/http's 200.
	for _, c := range []struct {
		req  string
		code int
		body string
	}{
		{"GET /serve HTTP/1.1\r\nHost: h\r\n\r\n", 200, "in rotation\n"},
		{"OPTIONS * HTTP/1.1\r\nHost: h\r\n\r\n", 405, "method not allowed\n"},
	} {
		what := strings.SplitN(c.req, " HTTP", 2)[0]
		resp, body := rawAsk(t, ha.String(), c.req)
		if resp.StatusCode != c.code || body != c.body || resp.Header.Get("Content-Type") != "text/plain; charset=utf-8" || resp.Header.Get("Cache-Control") != "no-store" {
			t.Errorf("%s = %d %q %v", what, resp.StatusCode, body, resp.Header)
		}
		for k := range resp.Header {
			if !slices.Contains([]string{"Content-Type", "Cache-Control", "Content-Length", "Allow", "Date"}, k) {
				t.Errorf("%s: an unexpected header %s: %q", what, k, resp.Header.Get(k))
			}
		}
		if c.code == 405 && resp.Header.Get("Allow") != "GET, HEAD" {
			t.Errorf("%s: Allow %q", what, resp.Header.Get("Allow"))
		}
	}
	// The headers are bounded at 8 KiB (net/http allows 4 KiB of slack).
	if code, _, _ := healthGet(t, http.MethodGet, base+"/serve", map[string]string{"X-Big": strings.Repeat("a", 16<<10)}); code != http.StatusRequestHeaderFieldsTooLarge {
		t.Errorf("a 16 KiB header = %d, want 431", code)
	}

	// The node runs its three goroutines (listener, poll loop, closer) and
	// the health loop.
	if g := startedGoroutines(t); len(g) != 4 || healthLoops(g) != 1 {
		t.Errorf("start runs %d goroutines, %d of them the health loop, want 4 and 1:\n%s", len(g), healthLoops(g), strings.Join(g, "\n\n"))
	}

	cancel()
	waitDone(t, n, 30*time.Second)
	// Done waited for the health loop, and its listener is closed.
	if g := startedGoroutines(t); healthLoops(g) != 0 {
		t.Errorf("the health loop outlived Done:\n%s", strings.Join(g, "\n\n"))
	}
	if c, err := net.DialTimeout("tcp", ha.String(), 5*time.Second); err == nil {
		c.Close()
		t.Fatal("the health port still accepts connections after the run ended")
	}
}

// A port that cannot be bound is logged with its address and tried again
// every PollEvery; the node runs on meanwhile, and the listener comes up
// once the port is free.
func TestHealthListenerRetriesBind(t *testing.T) {
	taken := listenLoopback(t)
	defer taken.Close()
	hp := taken.Addr().String()
	dir, addr := initWriterDir(t)
	logs := &syncBuf{}
	bound := make(chan net.Addr, 4)
	n, err := Open(dir, Config{Listen: addr, HealthListen: hp}, Options{
		Logger:         slog.New(slog.NewTextHandler(logs, nil)),
		PollEvery:      50 * time.Millisecond,
		OnHealthListen: func(a net.Addr) { bound <- a },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	n.Start(ctx)
	t.Cleanup(func() { cancel(); waitDone(t, n, 30*time.Second) })

	cannot := func() int { return strings.Count(logs.String(), "cluster health listener cannot bind") }
	waitUntil(t, "the bind failure was tried again", func() bool { return cannot() >= 2 })
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		if !strings.Contains(line, "health listener") {
			continue
		}
		// The address and the operating system's reason.
		if !strings.Contains(line, "level=ERROR") || !strings.Contains(line, "address="+hp) || !strings.Contains(line, "error=") {
			t.Errorf("the bind failure is not an ERROR naming the address and the error: %s", line)
		}
		if id := n.Self().NodeID; strings.Contains(line, id) || strings.Contains(line, "node-a") {
			t.Errorf("the bind failure names the node: %s", line)
		}
	}
	select {
	case <-n.Done():
		t.Fatal("a health port that cannot be bound took the node down")
	case a := <-bound:
		t.Fatalf("OnHealthListen(%v) while the port is taken", a)
	default:
	}
	// The cluster listener serves meanwhile.
	for deadline := time.Now().Add(10 * time.Second); ; {
		c, err := tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp", addr, &tls.Config{InsecureSkipVerify: true})
		if err == nil {
			c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no cluster listener at %s: %v", addr, err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	taken.Close()
	select {
	case a := <-bound:
		if a.String() != hp {
			t.Errorf("bound at %v, want %s", a, hp)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the health listener was not bound once the port was free")
	}
	n.EdgeReady()
	if code, body, _ := healthGet(t, http.MethodGet, "http://"+hp+"/serve", nil); code != 200 || body != "in rotation\n" {
		t.Errorf("GET /serve = %d %q", code, body)
	}
}

// With no SITEBIN_CLUSTER_HEALTH_LISTEN nothing listens for a distributor:
// the node runs its own goroutines and no health loop.
func TestHealthOffByDefault(t *testing.T) {
	dir, addr := initWriterDir(t)
	var once sync.Once
	listened := make(chan struct{})
	var healthCalls atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	n, err := Boot(ctx, dir, envOf(map[string]string{"SITEBIN_CLUSTER_LISTEN": addr}), Options{
		Logger:         quietLogger(),
		OnListen:       func(net.Addr) { once.Do(func() { close(listened) }) },
		OnHealthListen: func(net.Addr) { healthCalls.Add(1) },
	})
	if err != nil || n == nil {
		cancel()
		t.Fatalf("Boot = %v, %v", n, err)
	}
	t.Cleanup(func() { cancel(); waitDone(t, n, 30*time.Second) })
	select {
	case <-listened:
	case <-time.After(10 * time.Second):
		t.Fatal("the cluster listener was never bound")
	}
	select {
	case <-n.polled:
	case <-time.After(10 * time.Second):
		t.Fatal("the first poll never finished")
	}
	if n.cfg.HealthListen != "" {
		t.Errorf("HealthListen = %q with no variable", n.cfg.HealthListen)
	}
	var g []string
	waitUntil(t, "start runs its three goroutines", func() bool {
		g = startedGoroutines(t)
		return len(g) == 3
	})
	if healthLoops(g) != 0 || healthCalls.Load() != 0 {
		t.Errorf("a health loop runs (%d) or was bound (%d times) with no variable", healthLoops(g), healthCalls.Load())
	}
}

// SITEBIN_CLUSTER_STALE_AFTER reaches the currency through Boot, on a
// joining node and on a member's start; unset, the default holds.
func TestStaleAfterFromEnv(t *testing.T) {
	w := newWriter(t, "node-a", Options{Version: "1.2.3"})
	for _, c := range []struct {
		name    string
		joining bool
		stale   string
		limit   time.Duration
	}{
		{"joining", true, "2m", 2 * time.Minute},
		{"member", false, "2m", 2 * time.Minute},
		{"member, unset", false, "", DefaultStaleAfter},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir, addr := t.TempDir(), freeAddr(t)
			name := "node-" + strings.ReplaceAll(c.name, ", ", "-")
			env := map[string]string{"SITEBIN_CLUSTER_LISTEN": addr}
			if c.stale != "" {
				env["SITEBIN_CLUSTER_STALE_AFTER"] = c.stale
			}
			if c.joining {
				env["SITEBIN_CLUSTER_JOIN"], env["SITEBIN_CLUSTER_JOIN_TOKEN"], env["SITEBIN_CLUSTER_NAME"] = w.addr, newToken(t, w), name
			} else if _, err := Join(context.Background(), dir, joinCfg(w, newToken(t, w), name, ""), "1.2.3"); err != nil {
				t.Fatal(err)
			}
			clk := newFakeClock()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			res := make(chan bootResult, 1)
			go func() {
				n, err := Boot(ctx, dir, envOf(env), Options{Version: "1.2.3", Logger: quietLogger(), Now: clk.Now})
				res <- bootResult{n, err}
			}()
			var n *Node
			select {
			case r := <-res:
				if r.err != nil || r.n == nil {
					t.Fatalf("Boot = %v, %v", r.n, r.err)
				}
				n = r.n
			case <-time.After(30 * time.Second):
				t.Fatal("Boot did not return within 30 s")
			}
			// The run ends before the test hands the node a progress of its
			// own: nothing of the node reads it any more.
			cancel()
			waitDone(t, n, 30*time.Second)
			if !n.Follower() {
				t.Fatal("not a follower")
			}
			st := *n.cur.Load()
			st.Nodes = slices.Clone(st.Nodes)
			for i := range st.Nodes {
				if st.Nodes[i].ID == n.Self().NodeID {
					st.Nodes[i].Serving = true
				}
			}
			st.Revision++
			n.setCur(st)
			fp := &fakeProgress{p: currentProgress(clk.Now())}
			n.progress = fp.get
			// Its Caddy listens, as a running node's does: the rotation it
			// reports follows its /serve, which answers 503 until then.
			n.EdgeReady()

			for _, ago := range []time.Duration{c.limit - time.Second, c.limit + time.Second} {
				fp.set(func(p *repl.Progress) { p.Contact = clk.Now().Add(-ago) })
				cur := n.Currency()
				in := ago < c.limit
				gone := "no contact with the writer for " + ago.String()
				if !cur.ServingCurrent || cur.InRotation != in || slices.Contains(cur.Reasons, gone) == in {
					t.Errorf("%v without contact: serving-current %v, in rotation %v, want %v; reasons %q", ago, cur.ServingCurrent, cur.InRotation, in, cur.Reasons)
				}
			}
		})
	}
}

// Done waits for the health loop: while the loop has not
// returned, Done stays open after everything else of the run has ended.
func TestDoneWaitsForTheHealthLoop(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	n, _, cancel := startHealthNode(t, Options{healthReturn: func() {
		enterOnce.Do(func() { close(entered) })
		<-release
	}})
	free := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(free) // runs before the node's own cleanup, which waits for Done

	cancel()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the health loop never returned after the cancel")
	}
	// The cluster listener and the poll loop end; the health loop is held.
	waitUntil(t, "the listener and the poll loop ended", func() bool {
		for _, g := range startedGoroutines(t) {
			if strings.Contains(g, "ee/cluster.(*Node).listenLoop(") || strings.Contains(g, "ee/cluster.(*Node).pollLoop(") {
				return false
			}
		}
		return true
	})
	select {
	case <-n.Done():
		t.Fatal("Done closed while the health loop had not returned")
	case <-time.After(500 * time.Millisecond):
	}
	free()
	waitDone(t, n, 30*time.Second)
	if g := startedGoroutines(t); healthLoops(g) != 0 {
		t.Errorf("the health loop outlived Done:\n%s", strings.Join(g, "\n\n"))
	}
}

// At most healthMaxConns connections are open at once, and those somebody only
// holds keep no check out: the next one is answered, and the one open longest
// is closed for it.
func TestHealthListenerCapsConnections(t *testing.T) {
	_, ha, _ := startHealthNode(t, Options{})
	ask := "GET /serve HTTP/1.1\r\nHost: h\r\n\r\n"
	held := make([]net.Conn, 0, healthMaxConns)
	t.Cleanup(func() {
		for _, c := range held {
			c.Close()
		}
	})
	// Each asks once and stays open, idle on keep-alive.
	for i := range healthMaxConns {
		c, err := net.DialTimeout("tcp", ha, 5*time.Second)
		if err != nil {
			t.Fatalf("connection %d: %v", i+1, err)
		}
		held = append(held, c)
		c.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.WriteString(c, ask); err != nil {
			t.Fatal(err)
		}
		if resp, body := readAnswer(t, bufio.NewReader(c)); resp.StatusCode != 200 || body != "in rotation\n" {
			t.Fatalf("connection %d: %d %q", i+1, resp.StatusCode, body)
		}
	}
	extra, err := net.DialTimeout("tcp", ha, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer extra.Close()
	extra.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(extra, ask); err != nil {
		t.Fatal(err)
	}
	if resp, body := readAnswer(t, bufio.NewReader(extra)); resp.StatusCode != 200 || body != "in rotation\n" {
		t.Fatalf("connection %d: %d %q", healthMaxConns+1, resp.StatusCode, body)
	}
	// held[0] is closed, held[1] still answers.
	held[0].SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := held[0].Read(make([]byte, 1)); err == nil {
		t.Fatal("the connection open longest got more than its answer")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatalf("%d connections are open", healthMaxConns+1)
	}
	if _, err := io.WriteString(held[1], ask); err != nil {
		t.Fatal(err)
	}
	if resp, _ := readAnswer(t, bufio.NewReader(held[1])); resp.StatusCode != 200 {
		t.Fatalf("a held connection within the limit: %d", resp.StatusCode)
	}
}

// A limit above the default is allowed and said once at the start, with what
// it costs; the default and below say nothing.
func TestStaleAfterWarning(t *testing.T) {
	for _, c := range []struct {
		stale string
		says  string // the limit as the warning writes it; "" no warning
	}{
		{"2h", "2h"},
		{"24h", "24h"},
		{"61m", "1h1m"},
		{"1h", ""},
		{"60m", ""},
		{"30m", ""},
		{"", ""},
	} {
		t.Run("stale "+c.stale, func(t *testing.T) {
			dir, addr := initWriterDir(t)
			logs := &syncBuf{}
			env := map[string]string{"SITEBIN_CLUSTER_LISTEN": addr}
			if c.stale != "" {
				env["SITEBIN_CLUSTER_STALE_AFTER"] = c.stale
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			n, err := Boot(ctx, dir, envOf(env), Options{Logger: slog.New(slog.NewTextHandler(logs, nil))})
			if err != nil || n == nil {
				t.Fatalf("Boot = %v, %v", n, err)
			}
			cancel()
			waitDone(t, n, 30*time.Second)
			var lines []string
			for _, l := range strings.Split(logs.String(), "\n") {
				if strings.Contains(l, "SITEBIN_CLUSTER_STALE_AFTER") {
					lines = append(lines, l)
				}
			}
			if c.says == "" {
				if len(lines) != 0 {
					t.Errorf("logged at %q: %q", c.stale, lines)
				}
				return
			}
			want := "a follower cut off from the writer keeps serving locked, deleted or expired sites for up to " + c.says
			if len(lines) != 1 || !strings.Contains(lines[0], "level=WARN") || !strings.Contains(lines[0], want) {
				t.Errorf("logged at %q: %q, want one WARN saying %q", c.stale, lines, want)
			}
		})
	}
}
