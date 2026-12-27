//go:build ee

package cluster

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/internal/ext"
)

// None of these tests runs in parallel: some of them look at every goroutine
// of the process and expect none that carries a stream.

const (
	dbSite    = "abcdefghijklmnopqrstuvwxyz"
	dbService = "db"
	dbServer  = "3e11fa47-71ca-11e1-9e33-c80aa9429562"
)

// testDatabase stands in for a project's database: a listener on loopback
// that hands each connection to serve and closes it afterwards. Its source
// method is what a writer is given to reach it.
type testDatabase struct {
	ln    net.Listener
	asked atomic.Int32 // calls of source
	open  atomic.Int32 // connections being served
	wg    sync.WaitGroup
}

func newTestDatabase(t *testing.T, serve func(c *net.TCPConn)) *testDatabase {
	t.Helper()
	d := &testDatabase{ln: listenLoopback(t)}
	var mu sync.Mutex
	conns := map[net.Conn]bool{}
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		for {
			c, err := d.ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns[c] = true
			mu.Unlock()
			d.open.Add(1)
			d.wg.Add(1)
			go func() {
				defer d.wg.Done()
				defer d.open.Add(-1)
				defer c.Close()
				serve(c.(*net.TCPConn))
			}()
		}
	}()
	t.Cleanup(func() {
		d.ln.Close()
		mu.Lock()
		for c := range conns {
			c.Close()
		}
		mu.Unlock()
		d.wg.Wait()
	})
	return d
}

func (d *testDatabase) source(ctx context.Context, site, service string) (net.Conn, string, error) {
	d.asked.Add(1)
	c, err := (&net.Dialer{}).DialContext(ctx, "tcp", d.ln.Addr().String())
	return c, dbServer, err
}

// echo sends back what it is sent, until the other side ends.
func echo(c *net.TCPConn) { io.Copy(c, c) }

// linkPair is a writer and a follower that joined it.
func linkPair(t *testing.T, o Options) (w, f *testNode) {
	t.Helper()
	w = newWriter(t, "node-w", o)
	return w, joinNode(t, w, "node-f", "auto", o)
}

func dialDatabase(t *testing.T, n *testNode, service string, use StreamUse) (net.Conn, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), forwardBound)
	defer cancel()
	c, server, err := n.node.DialDatabase(ctx, dbSite, service, use)
	if err != nil {
		if c != nil || server != "" {
			t.Errorf("DialDatabase = %v, %q with the error %v", c, server, err)
		}
		return nil, err
	}
	c.SetDeadline(time.Now().Add(time.Minute)) // not for ever; enough for a slow machine
	t.Cleanup(func() { c.Close() })
	return c, nil
}

// mustDial dials the service db.
func mustDial(t *testing.T, n *testNode, use StreamUse) net.Conn {
	t.Helper()
	c, err := dialDatabase(t, n, dbService, use)
	if err != nil {
		t.Fatalf("no stream for %s: %v", use, err)
	}
	return c
}

// wantUnavailable requires err to carry the reason.
func wantUnavailable(t *testing.T, err error, reason dbreplica.Reason) {
	t.Helper()
	var ue *UnavailableError
	if !errors.As(err, &ue) {
		t.Fatalf("the error is %v, want an *UnavailableError", err)
	}
	if ue.Reason != reason {
		t.Fatalf("the reason is %q (%v), want %q", ue.Reason, err, reason)
	}
}

// echoes sends a line and requires it back.
func echoes(t *testing.T, c net.Conn, line string) {
	t.Helper()
	c.SetDeadline(time.Now().Add(forwardBound)) // not from the dial on
	if _, err := io.WriteString(c, line); err != nil {
		t.Fatalf("writing %q: %v", line, err)
	}
	got := make([]byte, len(line))
	if _, err := io.ReadFull(c, got); err != nil || string(got) != line {
		t.Fatalf("%q came back as %q, %v", line, got, err)
	}
}

// ended requires the connection's end.
func ended(t *testing.T, c net.Conn) {
	t.Helper()
	c.SetDeadline(time.Now().Add(forwardBound))
	_, err := io.Copy(io.Discard, c)
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		t.Fatal("the stream is still open")
	}
}

func closeWriteOf(t *testing.T, c net.Conn) {
	t.Helper()
	h, ok := c.(interface{ CloseWrite() error })
	if !ok {
		t.Fatalf("a %T cannot end one side", c)
	}
	if err := h.CloseWrite(); err != nil {
		t.Fatal(err)
	}
}

func streamCount(n *Node) int {
	n.streams.mu.Lock()
	defer n.streams.mu.Unlock()
	return len(n.streams.open)
}

// servedStream is the one stream the writer w serves.
func servedStream(t *testing.T, w *testNode) *databaseStream {
	t.Helper()
	w.node.streams.mu.Lock()
	defer w.node.streams.mu.Unlock()
	if k := len(w.node.streams.open); k != 1 {
		t.Fatalf("the writer serves %d streams, want 1", k)
	}
	for s := range w.node.streams.open {
		return s
	}
	return nil
}

// noStreamGoroutines requires that nothing of the process carries a stream.
func noStreamGoroutines(t *testing.T) {
	t.Helper()
	var left string
	for range 200 {
		buf := make([]byte, 1<<20)
		for {
			k := runtime.Stack(buf, true)
			if k < len(buf) {
				buf = buf[:k]
				break
			}
			buf = make([]byte, 2*len(buf))
		}
		left = ""
		for _, g := range strings.Split(string(buf), "\n\n") {
			if strings.Contains(g, "(*databaseStream)") || strings.Contains(g, "serveDatabase") {
				left = g
			}
		}
		if left == "" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Errorf("a goroutine of a stream is left:\n%s", left)
}

func randomBytes(t *testing.T, size int) []byte {
	t.Helper()
	b := make([]byte, size)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func TestDatabaseStreamCarriesBytesBothWays(t *testing.T) {
	w, f := linkPair(t, Options{})
	question, answer := randomBytes(t, 3<<20), randomBytes(t, 3<<20)
	got := make(chan []byte, 1)
	db := newTestDatabase(t, func(c *net.TCPConn) {
		b, _ := io.ReadAll(c) // until the follower's side ended
		got <- b
		c.Write(answer)
	})
	w.node.SetDatabaseSource(db.source)
	c := mustDial(t, f, StreamReplication)
	if _, err := c.Write(question); err != nil {
		t.Fatal(err)
	}
	closeWriteOf(t, c)
	b, err := io.ReadAll(c)
	if err != nil {
		t.Fatal(err)
	}
	if q := <-got; !bytes.Equal(q, question) {
		t.Errorf("the database got %d bytes, want the %d sent", len(q), len(question))
	}
	if !bytes.Equal(b, answer) {
		t.Errorf("the follower got %d bytes, want the %d sent", len(b), len(answer))
	}
	c.Close()
	waitUntil(t, "the stream's end on the writer", func() bool { return streamCount(w.node) == 0 })
}

// A database that has nothing more to say still hears what the follower
// sends.
func TestDatabaseStreamGoesOnOnceTheDatabaseEnded(t *testing.T) {
	w, f := linkPair(t, Options{})
	got := make(chan []byte, 1)
	db := newTestDatabase(t, func(c *net.TCPConn) {
		io.WriteString(c, "last words")
		c.CloseWrite()
		b, _ := io.ReadAll(c)
		got <- b
	})
	w.node.SetDatabaseSource(db.source)
	c := mustDial(t, f, StreamChecks)
	if b, err := io.ReadAll(c); err != nil || string(b) != "last words" {
		t.Fatalf("the follower got %q, %v", b, err)
	}
	late := randomBytes(t, 1<<20)
	if _, err := c.Write(late); err != nil {
		t.Fatal(err)
	}
	closeWriteOf(t, c)
	if b := <-got; !bytes.Equal(b, late) {
		t.Errorf("the database got %d bytes after its end, want %d", len(b), len(late))
	}
}

func TestDatabaseStreamNamesTheServer(t *testing.T) {
	w, f := linkPair(t, Options{})
	type asked struct{ site, service string }
	ask := make(chan asked, 1)
	db := newTestDatabase(t, echo)
	w.node.SetDatabaseSource(func(ctx context.Context, site, service string) (net.Conn, string, error) {
		ask <- asked{site, service}
		return db.source(ctx, site, service)
	})
	c, server, err := f.node.DialDatabase(context.Background(), dbSite, dbService, StreamChecks)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if server != dbServer {
		t.Errorf("the stream leads to %q, want %q", server, dbServer)
	}
	if a := <-ask; a != (asked{dbSite, dbService}) {
		t.Errorf("the source was asked for %v", a)
	}
}

// memberConn is a TLS connection to w's cluster listener with f's
// certificate, or with none.
func memberConn(t *testing.T, w *testNode, cert *tls.Certificate) *tls.Conn {
	t.Helper()
	c, err := tls.Dial("tcp", w.addr, tlsFor(t, w, cert))
	if err != nil {
		t.Fatal(err)
	}
	c.SetDeadline(time.Now().Add(forwardBound))
	t.Cleanup(func() { c.Close() })
	return c
}

func certOf(n *testNode) *tls.Certificate {
	c := n.node.Self().TLSCertificate(nil)
	return &c
}

const upgradeHeaders = "Host: node.test\r\nConnection: Upgrade\r\nUpgrade: sitebin-database\r\n"

func streamPath(site, service, use string) string {
	return "/cluster/v1/database/" + site + "/" + service + "/" + use
}

// What either side sends right behind the upgrade arrives, before anything
// that follows it.
func TestDatabaseStreamPassesEarlyBytes(t *testing.T) {
	t.Run("the follower's", func(t *testing.T) {
		w, f := linkPair(t, Options{})
		db := newTestDatabase(t, echo)
		w.node.SetDatabaseSource(db.source)
		c := memberConn(t, w, certOf(f))
		// One record, so that the server's reader holds the early bytes.
		fmt.Fprintf(c, "GET %s HTTP/1.1\r\n%s\r\nearly ", streamPath(dbSite, dbService, "checks"), upgradeHeaders)
		br := bufio.NewReader(c)
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusSwitchingProtocols || resp.Header.Get("Sitebin-Database-Server") != dbServer {
			t.Fatalf("the answer is %d, %v", resp.StatusCode, resp.Header)
		}
		io.WriteString(c, "late")
		got := make([]byte, len("early late"))
		if _, err := io.ReadFull(br, got); err != nil || string(got) != "early late" {
			t.Fatalf("came back as %q, %v", got, err)
		}
	})
	t.Run("the database's", func(t *testing.T) {
		w, f := linkPair(t, Options{})
		answeringWriter(t, w, f, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			c, _, err := http.NewResponseController(rw).Hijack()
			if err != nil {
				return
			}
			defer c.Close()
			io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: sitebin-database\r\n"+
				"Sitebin-Cluster-Protocol: 1\r\nSitebin-Database-Server: "+dbServer+"\r\n\r\nearly ")
			io.WriteString(c, "late")
		}))
		b, err := io.ReadAll(mustDial(t, f, StreamChecks))
		if err != nil || string(b) != "early late" {
			t.Fatalf("the follower got %q, %v", b, err)
		}
	})
}

// answeringWriter has f reach, under w's name and with w's certificate, a
// listener that answers with h, as a writer of another version would.
func answeringWriter(t *testing.T, w, f *testNode, h http.Handler) {
	t.Helper()
	ln := listenLoopback(t)
	srv := &http.Server{Handler: w.node.withProtocolHeader(h), TLSConfig: w.node.tlsConfig(),
		TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){},
		ErrorLog:     slog.NewLogLogger(quietLogger().Handler(), slog.LevelWarn)}
	done := make(chan struct{})
	go func() { defer close(done); srv.ServeTLS(ln, "", "") }()
	t.Cleanup(func() { srv.Close(); <-done })
	rewriteState(t, f.dir, func(s *State) {
		for i := range s.Nodes {
			if s.Nodes[i].ID == w.node.Self().NodeID {
				s.Nodes[i].Address = ln.Addr().String()
			}
		}
	})
	f.node.refreshCur()
}

// A writer that has no such route answers as net/http's mux does.
func TestDatabaseStreamAgainstAnOlderWriter(t *testing.T) {
	w, f := linkPair(t, Options{})
	mux := http.NewServeMux()
	mux.Handle("POST "+PollPath, http.HandlerFunc(w.node.handlePoll))
	answeringWriter(t, w, f, mux)
	_, err := dialDatabase(t, f, dbService, StreamReplication)
	wantUnavailable(t, err, dbreplica.ReasonWriterTooOld)
}

// Whatever a writer answers, the follower gets a reason, and never a
// connection it does not know the server of.
func TestDatabaseStreamAnswersItDoesNotKnow(t *testing.T) {
	w, f := linkPair(t, Options{})
	switched := func(headers string) http.HandlerFunc {
		return func(rw http.ResponseWriter, r *http.Request) {
			c, _, err := http.NewResponseController(rw).Hijack()
			if err != nil {
				return
			}
			defer c.Close()
			io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\n"+headers+"\r\n")
		}
	}
	refused := func(status int, body string) http.HandlerFunc {
		return func(rw http.ResponseWriter, r *http.Request) {
			rw.WriteHeader(status)
			io.WriteString(rw, body)
		}
	}
	const proto, up = "Sitebin-Cluster-Protocol: 1\r\n", "Upgrade: sitebin-database\r\n"
	for _, c := range []struct {
		name string
		h    http.Handler
		want dbreplica.Reason
	}{
		{"a switch without a server's name", switched(proto + up), dbreplica.ReasonNoConnection},
		{"a switch with a name that is none", switched(proto + up + "Sitebin-Database-Server: db\r\n"), dbreplica.ReasonNoConnection},
		{"a switch to something else", switched(proto + "Upgrade: echo\r\nSitebin-Database-Server: " + dbServer + "\r\n"), dbreplica.ReasonNoConnection},
		{"a switch in another protocol", switched("Sitebin-Cluster-Protocol: 2\r\n" + up + "Sitebin-Database-Server: " + dbServer + "\r\n"), dbreplica.ReasonNoConnection},
		{"a plain answer", refused(200, "ok"), dbreplica.ReasonNoConnection},
		{"a refusal without a reason", refused(503, `{"error":"BUSY","message":"no"}`), dbreplica.ReasonNoConnection},
		{"a reason of a later version", refused(409, `{"error":"UNAVAILABLE","reason":"some-new-word"}`), "some-new-word"},
		{"a reason that is no word", refused(409, `{"error":"UNAVAILABLE","reason":"Oh\nno"}`), dbreplica.ReasonNoConnection},
		{"a site the writer does not have", refused(404, `{"error":"NO_SITE","reason":"stopped"}`), dbreplica.ReasonStopped},
		{"endless headers", http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			rw.Header().Set("X-Long", strings.Repeat("a", 1<<20))
			rw.WriteHeader(409)
		}), dbreplica.ReasonNoConnection},
	} {
		t.Run(c.name, func(t *testing.T) {
			answeringWriter(t, w, f, c.h)
			_, err := dialDatabase(t, f, dbService, StreamChecks)
			wantUnavailable(t, err, c.want)
			if n := streamCount(f.node); n != 0 {
				t.Errorf("%d streams are left on the follower", n)
			}
		})
	}
}

// rawAnswer sends one request on a connection of its own and returns the
// answer with its body.
func rawAnswer(t *testing.T, w *testNode, cert *tls.Certificate, request string) (*http.Response, string) {
	t.Helper()
	c := memberConn(t, w, cert)
	defer c.Close()
	io.WriteString(c, request)
	method, _, _ := strings.Cut(request, " ")
	resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: method})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode == http.StatusSwitchingProtocols {
		return resp, ""
	}
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func TestDatabaseStreamNeedsAMember(t *testing.T) {
	w, _ := linkPair(t, Options{})
	db := newTestDatabase(t, echo)
	w.node.SetDatabaseSource(db.source)
	_, id := provision(t, w, "node-x")
	unlisted := id.TLSCertificate(nil)
	for _, c := range []struct {
		name string
		cert *tls.Certificate
		want int
	}{
		{"no certificate", nil, http.StatusUnauthorized},
		{"a certificate the state does not list", &unlisted, http.StatusForbidden},
	} {
		t.Run(c.name, func(t *testing.T) {
			resp, _ := rawAnswer(t, w, c.cert, "GET "+streamPath(dbSite, dbService, "checks")+" HTTP/1.1\r\n"+upgradeHeaders+"\r\n")
			if resp.StatusCode != c.want {
				t.Errorf("the answer is %d, want %d", resp.StatusCode, c.want)
			}
		})
	}
	if k := db.asked.Load(); k != 0 {
		t.Errorf("the source was asked %d times", k)
	}
}

// What is no request for a database is refused before anything is looked up.
func TestDatabaseStreamRefusesWhatIsMalformed(t *testing.T) {
	w, f := linkPair(t, Options{})
	db := newTestDatabase(t, echo)
	w.node.SetDatabaseSource(db.source)
	path := streamPath(dbSite, dbService, "checks")
	get := func(p string) string { return "GET " + p + " HTTP/1.1\r\n" + upgradeHeaders + "\r\n" }
	for _, c := range []struct {
		name, request string
	}{
		{"a site that is no id", get(streamPath("example", dbService, "checks"))},
		{"a site in capitals", get(streamPath(strings.ToUpper(dbSite), dbService, "checks"))},
		{"a path as the site", get(streamPath("..%2F..%2Fetc", dbService, "checks"))},
		{"an address as the service", get(streamPath(dbSite, "127.0.0.1:3306", "checks"))},
		{"a service with a line break", get(streamPath(dbSite, "db%0d%0aX-Y:%20z", "checks"))},
		{"a service that is too long", get(streamPath(dbSite, strings.Repeat("a", 64), "checks"))},
		{"a use there is not", get(streamPath(dbSite, dbService, "dump"))},
		{"no upgrade", "GET " + path + " HTTP/1.1\r\nHost: node.test\r\n\r\n"},
		{"another upgrade", "GET " + path + " HTTP/1.1\r\nHost: node.test\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n"},
		{"an upgrade nobody asks for", "GET " + path + " HTTP/1.1\r\nHost: node.test\r\nUpgrade: sitebin-database\r\n\r\n"},
		{"a body", "GET " + path + " HTTP/1.1\r\n" + upgradeHeaders + "Content-Length: 4\r\n\r\nbody"},
		{"a body of unknown length", "GET " + path + " HTTP/1.1\r\n" + upgradeHeaders + "Transfer-Encoding: chunked\r\n\r\n4\r\nbody\r\n0\r\n\r\n"},
		{"a HEAD", "HEAD " + path + " HTTP/1.1\r\n" + upgradeHeaders + "\r\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			resp, _ := rawAnswer(t, w, certOf(f), c.request)
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("the answer is %d, want 400", resp.StatusCode)
			}
		})
	}
	if k := db.asked.Load(); k != 0 {
		t.Errorf("the source was asked %d times", k)
	}
	for _, bad := range [][3]string{{"example", dbService, "checks"}, {dbSite, "../x", "checks"}, {dbSite, dbService, "dump"}} {
		c, server, err := f.node.DialDatabase(context.Background(), bad[0], bad[1], StreamUse(bad[2]))
		var ue *UnavailableError
		if err == nil || c != nil || server != "" || errors.As(err, &ue) {
			t.Errorf("DialDatabase(%q) = %v, %q, %v; want an error of its own", bad, c, server, err)
		}
	}
}

func TestDatabaseStreamRefusals(t *testing.T) {
	logs := &syncBuf{}
	w := newWriter(t, "node-w", Options{Logger: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	f := joinNode(t, w, "node-f", "auto", Options{})
	db := newTestDatabase(t, echo)
	const secret = "Sb1-do-not-tell"
	fails := func(err error) func(context.Context, string, string) (net.Conn, string, error) {
		return func(context.Context, string, string) (net.Conn, string, error) { return nil, "", err }
	}
	for _, c := range []struct {
		name   string
		source func(context.Context, string, string) (net.Conn, string, error)
		status int
		reason dbreplica.Reason
	}{
		{"no source yet", nil, http.StatusServiceUnavailable, dbreplica.ReasonNoConnection},
		{"a database without the settings", fails(&UnavailableError{dbreplica.ReasonRestartNeeded}), http.StatusConflict, dbreplica.ReasonRestartNeeded},
		{"a reason further down", fails(fmt.Errorf("%s: %w", secret, &UnavailableError{dbreplica.ReasonTLSOff})), http.StatusConflict, dbreplica.ReasonTLSOff},
		{"a site that is gone", fails(fmt.Errorf("%s: %w", secret, ext.ErrSiteGone)), http.StatusNotFound, dbreplica.ReasonStopped},
		{"a database that does not answer", fails(errors.New(secret)), http.StatusBadGateway, dbreplica.ReasonNoConnection},
		{"no connection and no error", fails(nil), http.StatusBadGateway, dbreplica.ReasonNoConnection},
		{"a server without a name", func(ctx context.Context, site, service string) (net.Conn, string, error) {
			c, _, err := db.source(ctx, site, service)
			return c, "", err
		}, http.StatusBadGateway, dbreplica.ReasonNoConnection},
		{"a server whose name breaks the line", func(ctx context.Context, site, service string) (net.Conn, string, error) {
			c, _, err := db.source(ctx, site, service)
			return c, dbServer + "\r\nX-More: 1", err
		}, http.StatusBadGateway, dbreplica.ReasonNoConnection},
		{"a connection and an error", func(ctx context.Context, site, service string) (net.Conn, string, error) {
			c, server, _ := db.source(ctx, site, service)
			return c, server, errors.New(secret)
		}, http.StatusBadGateway, dbreplica.ReasonNoConnection},
	} {
		t.Run(c.name, func(t *testing.T) {
			w.node.SetDatabaseSource(c.source)
			resp, body := rawAnswer(t, w, certOf(f), "GET "+streamPath(dbSite, dbService, "checks")+" HTTP/1.1\r\n"+upgradeHeaders+"\r\n")
			var a struct{ Error, Reason string }
			if err := json.Unmarshal([]byte(body), &a); err != nil {
				t.Fatalf("the answer %d is not JSON: %q", resp.StatusCode, body)
			}
			if resp.StatusCode != c.status || a.Reason != string(c.reason) || a.Error == "" {
				t.Errorf("the answer is %d %q, want %d with the reason %q", resp.StatusCode, body, c.status, c.reason)
			}
			if resp.Header.Get("Sitebin-Database-Server") != "" || resp.Header.Get("X-More") != "" {
				t.Errorf("a refusal has the headers %v", resp.Header)
			}
			for _, word := range []string{dbSite, dbService + `"`, secret, "127.0.0.1"} {
				if strings.Contains(body, word) {
					t.Errorf("the refusal %q names %q", body, word)
				}
			}
			_, err := dialDatabase(t, f, dbService, StreamChecks)
			wantUnavailable(t, err, c.reason)
			waitUntil(t, "the database's connections to close", func() bool { return db.open.Load() == 0 })
			if k := streamCount(w.node) + streamCount(f.node); k != 0 {
				t.Errorf("%d streams are left", k)
			}
		})
	}
	if strings.Contains(logs.String(), secret) {
		t.Error("the log has the text of a source's error")
	}
	t.Run("not the writer", func(t *testing.T) {
		g := joinNode(t, w, "node-g", "auto", Options{})
		g.node.SetDatabaseSource(db.source)
		before := db.asked.Load()
		resp, body := rawAnswer(t, g, certOf(f), "GET "+streamPath(dbSite, dbService, "checks")+" HTTP/1.1\r\n"+upgradeHeaders+"\r\n")
		if resp.StatusCode != http.StatusConflict || !strings.Contains(body, codeNotWriter) {
			t.Errorf("a follower answers %d %q, want 409 %s", resp.StatusCode, body, codeNotWriter)
		}
		if db.asked.Load() != before {
			t.Error("a follower asked its source")
		}
	})
	t.Run("the writer itself", func(t *testing.T) {
		_, err := dialDatabase(t, w, dbService, StreamChecks)
		wantUnavailable(t, err, dbreplica.ReasonNoConnection)
	})
	t.Run("a writer that does not listen", func(t *testing.T) {
		w.stop()
		_, err := dialDatabase(t, f, dbService, StreamChecks)
		wantUnavailable(t, err, dbreplica.ReasonNoConnection)
	})
}

// A server that starts again between the question for its name and the dial
// would be named wrongly. The source sees that and refuses; the stream after
// that names the new server.
func TestDatabaseStreamOfAServerThatJustRestarted(t *testing.T) {
	w, f := linkPair(t, Options{})
	db := newTestDatabase(t, echo)
	const after = "4b1f0c52-71ca-11e1-9e33-c80aa9429562"
	started, server, restarts := 1, dbServer, true
	w.node.SetDatabaseSource(func(ctx context.Context, site, service string) (net.Conn, string, error) {
		begun, name := started, server
		if restarts {
			started, server, restarts = 2, after, false
		}
		c, _, err := db.source(ctx, site, service)
		if err == nil && started != begun {
			return c, name, &UnavailableError{dbreplica.ReasonNoConnection}
		}
		return c, name, err
	})
	_, err := dialDatabase(t, f, dbService, StreamReplication)
	wantUnavailable(t, err, dbreplica.ReasonNoConnection)
	waitUntil(t, "the refused connection to close", func() bool { return db.open.Load() == 0 })
	c, name, err := f.node.DialDatabase(context.Background(), dbSite, dbService, StreamReplication)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if name != after {
		t.Errorf("the stream names %q, want %q", name, after)
	}
}

// The cluster listener bounds how long a request may take to arrive. Neither
// a source that takes longer nor an idle stream is cut by it.
func TestDatabaseStreamOutlivesTheReadTimeout(t *testing.T) {
	const bound = time.Second // of a TLS handshake, too
	w, f := linkPair(t, Options{ReadTimeout: bound})
	db := newTestDatabase(t, echo)
	w.node.SetDatabaseSource(func(ctx context.Context, site, service string) (net.Conn, string, error) {
		select {
		case <-time.After(bound + bound/4):
		case <-ctx.Done():
			return nil, "", ctx.Err()
		}
		return db.source(ctx, site, service)
	})
	c := mustDial(t, f, StreamReplication)
	echoes(t, c, "first")
	time.Sleep(bound + bound/4)
	echoes(t, c, "after a while")
}

func TestDatabaseStreamLimitIsPerNode(t *testing.T) {
	logs := &syncBuf{}
	w := newWriter(t, "node-w", Options{Logger: slog.New(slog.NewTextHandler(logs, nil))})
	f := joinNode(t, w, "node-f", "auto", Options{})
	g := joinNode(t, w, "node-g", "auto", Options{})
	db := newTestDatabase(t, echo)
	w.node.SetDatabaseSource(db.source)
	var held []net.Conn
	for i := range streamsPerNode {
		use := StreamChecks
		if i == 0 {
			use = StreamReplication
		}
		held = append(held, mustDial(t, f, use))
	}
	_, err := dialDatabase(t, f, dbService, StreamChecks)
	wantUnavailable(t, err, dbreplica.ReasonNoConnection)
	if k := db.asked.Load(); k != streamsPerNode {
		t.Errorf("the source was asked %d times, want %d", k, streamsPerNode)
	}
	echoes(t, mustDial(t, g, StreamChecks), "another node")
	if c, err := dialDatabase(t, f, "db2", StreamChecks); err != nil {
		t.Errorf("another service is refused: %v", err)
	} else {
		echoes(t, c, "another service")
	}
	held[0].Close()
	waitUntil(t, "room for one more", func() bool {
		c, err := dialDatabase(t, f, dbService, StreamReplication)
		return err == nil && c != nil
	})
	for _, c := range held[1:] {
		echoes(t, c, "still there")
	}

	w.node.streams.mu.Lock()
	w.node.streams.maxAll = len(w.node.streams.open)
	w.node.streams.mu.Unlock()
	_, err = dialDatabase(t, g, "db3", StreamChecks)
	wantUnavailable(t, err, dbreplica.ReasonNoConnection)
	if k := strings.Count(logs.String(), "a limit is reached"); k != 1 {
		t.Errorf("the log says %d times that a limit is reached, want once a minute", k)
	}
	if !strings.Contains(logs.String(), `limit="6 to one database for one node"`) {
		t.Errorf("the log does not name the limit:\n%s", logs)
	}
}

// One follower with many databases leaves the others their share.
func TestDatabaseStreamsOfOneNodeLeaveRoomForTheOthers(t *testing.T) {
	logs := &syncBuf{}
	w := newWriter(t, "node-w", Options{Logger: slog.New(slog.NewTextHandler(logs, nil))})
	f := joinNode(t, w, "node-f", "auto", Options{})
	scaled(w, func(s *databaseStreams) { s.maxAll = 8 })
	clock := stopClock(w)
	w.node.SetDatabaseSource(newTestDatabase(t, echo).source)
	k := 0
	dial := func(n *testNode) error { // each to another database
		k++
		_, err := dialDatabase(t, n, fmt.Sprintf("db%d", k), StreamReplication)
		return err
	}
	refused := func(n *testNode, limit string) {
		t.Helper()
		clock.advance(busyWarnEvery)
		wantUnavailable(t, dial(n), dbreplica.ReasonNoConnection)
		if !strings.Contains(logs.String(), `limit="`+limit+`"`) {
			t.Errorf("the log does not name the limit %q:\n%s", limit, logs)
		}
	}
	granted := func(n *testNode, streams int) {
		t.Helper()
		for range streams {
			if err := dial(n); err != nil {
				t.Fatalf("refused with %d streams in all: %v", streamCount(w.node), err)
			}
		}
	}
	granted(f, 4)
	refused(f, "4 for one node") // the only follower, too
	g := joinNode(t, w, "node-g", "auto", Options{})
	granted(g, 4)
	refused(g, "4 for one node")
	h := joinNode(t, w, "node-h", "auto", Options{})
	refused(h, "8 in all") // theirs were granted before it came
	refused(f, "2 for one node")
}

// Whatever ends a stream before it began, it is not counted any more.
func TestDatabaseStreamThatNeverBeganIsNotCounted(t *testing.T) {
	w, f := linkPair(t, Options{})
	db := newTestDatabase(t, echo)
	w.node.SetDatabaseSource(func(context.Context, string, string) (net.Conn, string, error) {
		return nil, "", errors.New("no route to the database")
	})
	for range 2 * streamsPerNode {
		_, err := dialDatabase(t, f, dbService, StreamChecks)
		wantUnavailable(t, err, dbreplica.ReasonNoConnection)
	}
	asked, gaveUp := make(chan struct{}, 2*streamsPerNode), make(chan struct{}, 2*streamsPerNode)
	w.node.SetDatabaseSource(func(ctx context.Context, site, service string) (net.Conn, string, error) {
		asked <- struct{}{}
		<-ctx.Done() // the follower left
		gaveUp <- struct{}{}
		// A dial that was through just before: its connection must not stay.
		c, server, _ := db.source(context.Background(), site, service)
		return c, server, nil
	})
	for range 2 * streamsPerNode {
		c := memberConn(t, w, certOf(f))
		fmt.Fprintf(c, "GET %s HTTP/1.1\r\n%s\r\n", streamPath(dbSite, dbService, "checks"), upgradeHeaders)
		<-asked
		c.Close()
		select {
		case <-gaveUp:
		case <-time.After(forwardBound / 2):
			t.Fatal("the source's context goes on although the follower left")
		}
		waitUntil(t, "the broken upgrade to be uncounted", func() bool { return streamCount(w.node) == 0 })
	}
	waitUntil(t, "the database's connections to close", func() bool { return db.open.Load() == 0 })
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-asked; cancel() }()
	if _, _, err := f.node.DialDatabase(ctx, dbSite, dbService, StreamChecks); !errors.Is(err, context.Canceled) {
		t.Errorf("a dial that was called off = %v", err)
	} else {
		wantUnavailable(t, err, dbreplica.ReasonNoConnection)
	}
	waitUntil(t, "no stream on either side", func() bool { return streamCount(w.node)+streamCount(f.node) == 0 })
	w.node.SetDatabaseSource(db.source)
	for range streamsPerNode {
		echoes(t, mustDial(t, f, StreamChecks), "all of them are free")
	}
}

// A source that hangs is given up, and its place is free again.
func TestDatabaseStreamOfASourceThatTakesTooLong(t *testing.T) {
	w, f := linkPair(t, Options{})
	scaled(w, func(s *databaseStreams) { s.opening = 200 * time.Millisecond })
	w.node.SetDatabaseSource(func(ctx context.Context, site, service string) (net.Conn, string, error) {
		<-ctx.Done()
		return nil, "", ctx.Err()
	})
	resp, _ := rawAnswer(t, w, certOf(f), "GET "+streamPath(dbSite, dbService, "checks")+" HTTP/1.1\r\n"+upgradeHeaders+"\r\n")
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("the answer is %d, want 502", resp.StatusCode)
	}
	waitUntil(t, "the stream to be uncounted", func() bool { return streamCount(w.node) == 0 })
}

func TestDatabaseStreamsEndWithTheNode(t *testing.T) {
	t.Run("the writer", func(t *testing.T) {
		w, f := linkPair(t, Options{})
		db := newTestDatabase(t, echo)
		w.node.SetDatabaseSource(db.source)
		a, b := mustDial(t, f, StreamReplication), mustDial(t, f, StreamChecks)
		echoes(t, a, "a")
		echoes(t, b, "b")
		w.stop()
		noStreamGoroutines(t)
		if k := streamCount(w.node); k != 0 {
			t.Errorf("%d streams are left", k)
		}
		ended(t, a)
		ended(t, b)
		waitUntil(t, "the database's connections to close", func() bool { return db.open.Load() == 0 })
	})
	t.Run("the writer, while a stream begins", func(t *testing.T) {
		w, f := linkPair(t, Options{})
		asked := make(chan struct{})
		w.node.SetDatabaseSource(func(ctx context.Context, site, service string) (net.Conn, string, error) {
			close(asked)
			<-ctx.Done()
			return nil, "", ctx.Err()
		})
		failed := make(chan error, 1)
		go func() {
			_, _, err := f.node.DialDatabase(context.Background(), dbSite, dbService, StreamChecks)
			failed <- err
		}()
		<-asked
		w.stop()
		err := within(t, "the dial's end", failed)
		wantUnavailable(t, err, dbreplica.ReasonNoConnection)
		// An answer, and no connection that broke: the listener's end waits
		// for a request that does not end, and then closes its connection.
		if _, answered := err.(*UnavailableError); !answered {
			t.Errorf("the writer ended without an answer: %v", err)
		}
		waitUntil(t, "no stream on either side", func() bool { return streamCount(w.node)+streamCount(f.node) == 0 })
		noStreamGoroutines(t)
	})
	t.Run("the follower", func(t *testing.T) {
		w, f := linkPair(t, Options{})
		db := newTestDatabase(t, echo)
		w.node.SetDatabaseSource(db.source)
		c := mustDial(t, f, StreamReplication)
		echoes(t, c, "a")
		f.stop()
		if k := streamCount(f.node); k != 0 {
			t.Errorf("%d streams are left on the follower", k)
		}
		if _, err := c.Read(make([]byte, 1)); err == nil {
			t.Error("the connection still reads")
		}
		if _, _, err := f.node.DialDatabase(context.Background(), dbSite, dbService, StreamChecks); err == nil {
			t.Error("a node that ended still dials")
		}
		waitUntil(t, "the stream's end on the writer", func() bool { return streamCount(w.node) == 0 })
		waitUntil(t, "the database's connections to close", func() bool { return db.open.Load() == 0 })
		noStreamGoroutines(t)
	})
}

// handedTo is the state st with another writer, one epoch on.
func handedTo(st State, writer string) State {
	st.Epoch++
	st.Revision++
	st.Writer = writer
	return st
}

func TestDatabaseStreamsEndOnADemotion(t *testing.T) {
	t.Run("the writer learns of it", func(t *testing.T) {
		w, f := linkPair(t, Options{})
		db := newTestDatabase(t, echo)
		w.node.SetDatabaseSource(db.source)
		c := mustDial(t, f, StreamReplication)
		echoes(t, c, "a")
		w.node.setCur(handedTo(*w.node.cur.Load(), f.node.Self().NodeID))
		ended(t, c)
		waitUntil(t, "no stream at the former writer", func() bool { return streamCount(w.node) == 0 && db.open.Load() == 0 })
		noStreamGoroutines(t)
		_, err := dialDatabase(t, f, dbService, StreamReplication)
		wantUnavailable(t, err, dbreplica.ReasonNoConnection)
		if k := db.asked.Load(); k != 1 {
			t.Errorf("the source was asked %d times", k)
		}
	})
	// The former writer may be cut off from everybody but this follower.
	t.Run("only the follower learns of it", func(t *testing.T) {
		w, f := linkPair(t, Options{})
		g := joinNode(t, w, "node-g", "auto", Options{})
		db := newTestDatabase(t, echo)
		w.node.SetDatabaseSource(db.source)
		c := mustDial(t, f, StreamReplication)
		echoes(t, c, "a")
		f.node.setCur(handedTo(*w.node.cur.Load(), g.node.Self().NodeID))
		if _, err := c.Read(make([]byte, 1)); err == nil {
			t.Error("the connection still reads")
		}
		if k := streamCount(f.node); k != 0 {
			t.Errorf("%d streams are left on the follower", k)
		}
		waitUntil(t, "the stream's end on the writer", func() bool { return streamCount(w.node) == 0 })
	})
}

// A follower that follows another writer, or ends, while it connects does
// not wait for the former one, and its caller is not told that the caller's
// own context ended.
func TestDatabaseDialEndsWithWhatItWasFor(t *testing.T) {
	for _, c := range []struct {
		name string
		do   func(w, f *testNode)
	}{
		{"another writer", func(w, f *testNode) { f.node.setCur(handedTo(*f.node.cur.Load(), f.node.Self().NodeID)) }},
		{"the node's end", func(w, f *testNode) { f.stop() }},
	} {
		t.Run(c.name, func(t *testing.T) {
			w, f := linkPair(t, Options{})
			for _, n := range []*testNode{w, f} { // nothing but c.do ends the dial
				scaled(n, func(s *databaseStreams) { s.opening = time.Hour })
			}
			asked := make(chan struct{})
			w.node.SetDatabaseSource(func(ctx context.Context, site, service string) (net.Conn, string, error) {
				close(asked)
				<-ctx.Done()
				return nil, "", ctx.Err()
			})
			failed := make(chan error, 1)
			go func() {
				_, _, err := f.node.DialDatabase(context.Background(), dbSite, dbService, StreamReplication)
				failed <- err
			}()
			<-asked
			c.do(w, f)
			err := within(t, "the dial's end", failed)
			wantUnavailable(t, err, dbreplica.ReasonNoConnection)
			if errors.Is(err, context.Canceled) {
				t.Errorf("the error is %v", err)
			}
			waitUntil(t, "no stream on either side", func() bool { return streamCount(w.node)+streamCount(f.node) == 0 })
		})
	}
}

func TestDatabaseStreamsEndWithTheMembership(t *testing.T) {
	w, f := linkPair(t, Options{})
	g := joinNode(t, w, "node-g", "auto", Options{})
	db := newTestDatabase(t, echo)
	w.node.SetDatabaseSource(db.source)
	c, other := mustDial(t, f, StreamReplication), mustDial(t, g, StreamReplication)
	echoes(t, c, "a")
	id := f.node.Self().NodeID
	if _, err := w.node.store.Update(w.node.Self().NodeID, func(s *State) error {
		s.Nodes = slicesDelete(s.Nodes, id)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ended(t, c)
	echoes(t, other, "the other member's goes on")
	waitUntil(t, "one stream at the writer", func() bool { return streamCount(w.node) == 1 && db.open.Load() == 1 })
}

func slicesDelete(nodes []NodeEntry, id string) []NodeEntry {
	var keep []NodeEntry
	for _, e := range nodes {
		if e.ID != id {
			keep = append(keep, e)
		}
	}
	return keep
}

// The database a stream led to, or the follower, is gone at once: the other
// side hears of it, and nothing stays.
func TestDatabaseStreamEndsWithEitherSide(t *testing.T) {
	w, f := linkPair(t, Options{})
	t.Run("the follower", func(t *testing.T) {
		db := newTestDatabase(t, func(c *net.TCPConn) {
			for { // a server that only ever sends
				if _, err := c.Write(make([]byte, 1<<10)); err != nil {
					return
				}
				time.Sleep(time.Millisecond)
			}
		})
		w.node.SetDatabaseSource(db.source)
		c := mustDial(t, f, StreamReplication)
		io.CopyN(io.Discard, c, 1<<12)
		c.Close()
		waitUntil(t, "the database's side to end", func() bool { return streamCount(w.node) == 0 && db.open.Load() == 0 })
		noStreamGoroutines(t)
	})
	// A server that waits for something to send hears of no end by itself. The
	// stream must not keep its place until then: a replica that comes back
	// every few seconds would soon find none.
	t.Run("the follower, while the database waits", func(t *testing.T) {
		block := make(chan struct{})
		defer close(block)
		db := newTestDatabase(t, func(c *net.TCPConn) {
			io.WriteString(c, "hello")
			<-block
		})
		w.node.SetDatabaseSource(db.source)
		for i := range 2 * streamsPerNode {
			c := mustDial(t, f, StreamReplication)
			io.ReadFull(c, make([]byte, 5))
			if i%2 == 0 { // it hears of no end from the database all the same
				closeWriteOf(t, c)
			}
			c.Close()
			waitUntil(t, "the stream's end on the writer", func() bool { return streamCount(w.node) == 0 })
		}
		noStreamGoroutines(t)
	})
	t.Run("the database", func(t *testing.T) {
		db := newTestDatabase(t, func(c *net.TCPConn) {
			c.Read(make([]byte, 1))
			c.SetLinger(0) // a reset, as a killed container leaves it
		})
		w.node.SetDatabaseSource(db.source)
		c := mustDial(t, f, StreamReplication)
		io.WriteString(c, "x")
		ended(t, c)
		c.Close()
		waitUntil(t, "the stream's end on the writer", func() bool { return streamCount(w.node) == 0 })
		if k := streamCount(f.node); k != 0 {
			t.Errorf("%d streams are left on the follower", k)
		}
		noStreamGoroutines(t)
	})
}

// scaled sets the bounds of the node's streams for one test.
func scaled(n *testNode, set func(s *databaseStreams)) {
	n.node.streams.mu.Lock()
	defer n.node.streams.mu.Unlock()
	set(&n.node.streams)
}

// testClock stands still until a test advances it, so that a bound passes
// when the test says so and not when the process gets no CPU.
type testClock struct {
	mu    sync.Mutex
	at    time.Time
	asked int
}

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.asked++
	return c.at
}

// lookedAt waits until a stream was looked at since the call: a look asks for
// the time once, and again when something moved.
func (c *testClock) lookedAt(t *testing.T) {
	t.Helper()
	count := func() int {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.asked
	}
	before := count()
	waitUntil(t, "the stream is looked at", func() bool { return count() >= before+3 })
}

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

// stopClock has the node's streams go by a clock of the test's.
func stopClock(n *testNode) *testClock {
	c := &testClock{at: time.Now()}
	scaled(n, func(s *databaseStreams) { s.clock = c.now })
	return c
}

// within is what comes from c, which must not take for ever.
func within[T any](t *testing.T, what string, c <-chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(forwardBound):
		t.Fatalf("%s did not come", what)
		panic("unreachable")
	}
}

// A side that ended while the other says nothing any more does not keep the
// stream for good; an idle stream none of whose sides ended stays.
func TestDatabaseStreamHalfOpenAndSilentEnds(t *testing.T) {
	w, f := linkPair(t, Options{})
	const bound = 100 * time.Millisecond
	scaled(w, func(s *databaseStreams) { s.halfOpen = bound })
	clock := stopClock(w)
	// timeIsUp lets the bound pass until the stream is gone: it counts from
	// the writer's first look at it.
	timeIsUp := func(t *testing.T) {
		t.Helper()
		waitUntil(t, "the stream's end on the writer", func() bool {
			clock.advance(bound)
			return streamCount(w.node) == 0
		})
	}
	t.Run("the follower ended", func(t *testing.T) {
		block := make(chan struct{})
		defer close(block)
		var heard atomic.Bool
		db := newTestDatabase(t, func(c *net.TCPConn) {
			io.Copy(io.Discard, c)
			heard.Store(true)
			<-block
		})
		w.node.SetDatabaseSource(db.source)
		c := mustDial(t, f, StreamChecks)
		clock.advance(time.Hour)
		time.Sleep(5 * lookEvery(bound))
		if k := streamCount(w.node); k != 1 {
			t.Fatalf("%d streams while both sides are only idle, want 1", k)
		}
		closeWriteOf(t, c)
		waitUntil(t, "the end to reach the database", heard.Load)
		time.Sleep(5 * lookEvery(bound))
		if k := streamCount(w.node); k != 1 {
			t.Fatalf("%d streams before the time is up, want 1", k)
		}
		timeIsUp(t)
		ended(t, c)
	})
	t.Run("the database ended", func(t *testing.T) {
		db := newTestDatabase(t, func(c *net.TCPConn) {})
		w.node.SetDatabaseSource(db.source)
		mustDial(t, f, StreamChecks) // never reads, never closes
		s := servedStream(t, w)
		waitUntil(t, "the end to be passed on", s.passed.Load)
		timeIsUp(t)
	})
	noStreamGoroutines(t)
}

func TestClosingChecksLeavesReplication(t *testing.T) {
	w, f := linkPair(t, Options{})
	db := newTestDatabase(t, echo)
	w.node.SetDatabaseSource(db.source)
	repl, check := mustDial(t, f, StreamReplication), mustDial(t, f, StreamChecks)
	other, err := dialDatabase(t, f, "db2", StreamChecks)
	if err != nil {
		t.Fatal(err)
	}
	echoes(t, check, "before")

	w.node.CloseDatabaseStreams(dbSite, dbService, StreamChecks)
	ended(t, check)
	echoes(t, repl, "goes on")
	echoes(t, other, "another service")
	asked := db.asked.Load()
	_, err = dialDatabase(t, f, dbService, StreamChecks)
	wantUnavailable(t, err, dbreplica.ReasonStopped)
	if db.asked.Load() != asked {
		t.Error("the source of a closed service was asked")
	}
	echoes(t, mustDial(t, f, StreamReplication), "a new one for replication")

	w.node.OpenDatabaseStreams(dbSite, dbService)
	echoes(t, mustDial(t, f, StreamChecks), "open again")
}
