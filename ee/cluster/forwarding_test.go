//go:build ee

package cluster

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/forward"
	"github.com/ittrail/sitebin.io/internal/ext"
)

// forwardBound is how long any one exchange of these tests may take: a hang
// fails the test in seconds, never at the suite's timeout.
const forwardBound = 10 * time.Second

// visitor is what a follower knows of the request it forwards: never the
// address the request itself came from (198.51.100.9 in these tests).
var visitor = ext.Forwarded{ClientIP: "203.0.113.7", Host: "example.test", URI: "/hello?x=1"}

// echoSeen is a request the stand-in Caddy received, as it answers it.
type echoSeen struct {
	Source  string `json:"source"` // the PROXY header's source address
	Host    string `json:"host"`
	Target  string `json:"target"`
	Peer    string `json:"peer"`   // X-Sitebin-Peer
	Cookie  int    `json:"cookie"` // the Cookie header's length
	Body    int    `json:"body"`
	BodySum string `json:"body_sum"`
}

// caddyEcho stands in for a node's own Caddy on its loopback intake port. It
// reads the PROXY header each connection opens with and answers each request
// 200 with what it saw (echoSeen, as JSON). A request to upgrade to "echo" is
// switched, and every byte sent on it comes back. Every dial is counted.
type caddyEcho struct {
	addr  string
	dials atomic.Int32
	seen  chan echoSeen
}

// proxiedConn is a connection the stand-in Caddy accepted, past its PROXY
// header.
type proxiedConn struct {
	net.Conn
	r   *bufio.Reader
	src netip.AddrPort
}

func (c *proxiedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// proxyAccepting hands out connections past their PROXY header, as Caddy's
// intake listener does; one that does not open with one is closed.
type proxyAccepting struct{ net.Listener }

func (l proxyAccepting) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		c.SetReadDeadline(time.Now().Add(forwardBound))
		r := bufio.NewReader(c)
		src, _, err := forward.ReadProxyV2(r)
		if err != nil {
			c.Close()
			continue
		}
		c.SetReadDeadline(time.Time{})
		return &proxiedConn{Conn: c, r: r, src: src}, nil
	}
}

type echoConnKey struct{}

func newCaddyEcho(t *testing.T) *caddyEcho {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c := &caddyEcho{addr: l.Addr().String(), seen: make(chan echoSeen, 16)}
	record := func(s echoSeen) {
		select {
		case c.seen <- s:
		default: // more requests than any test reads
		}
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s := echoSeen{Host: r.Host, Target: r.RequestURI, Peer: r.Header.Get(ext.PeerTokenHeader), Cookie: len(r.Header.Get("Cookie"))}
			if pc, ok := r.Context().Value(echoConnKey{}).(*proxiedConn); ok {
				s.Source = pc.src.Addr().String()
			}
			if r.Header.Get("Upgrade") == "echo" {
				record(s)
				conn, brw, err := http.NewResponseController(w).Hijack()
				if err != nil {
					return
				}
				defer conn.Close()
				brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
				brw.Flush()
				io.Copy(conn, brw.Reader)
				return
			}
			b, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, "the body did not arrive whole", http.StatusBadRequest)
				return
			}
			sum := sha256.Sum256(b)
			s.Body, s.BodySum = len(b), hex.EncodeToString(sum[:])
			record(s)
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(s)
		}),
		ConnContext: func(ctx context.Context, conn net.Conn) context.Context {
			return context.WithValue(ctx, echoConnKey{}, conn)
		},
		ReadHeaderTimeout: forwardBound,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	go srv.Serve(proxyAccepting{l})
	t.Cleanup(func() { srv.Close() })
	return c
}

// dial is a node's dial to this Caddy (Options.caddyDial).
func (c *caddyEcho) dial(ctx context.Context) (net.Conn, error) {
	c.dials.Add(1)
	d := net.Dialer{Timeout: 5 * time.Second}
	return d.DialContext(ctx, "tcp", c.addr)
}

// next is the next request this Caddy saw.
func (c *caddyEcho) next(t *testing.T) echoSeen {
	t.Helper()
	select {
	case s := <-c.seen:
		return s
	case <-time.After(forwardBound):
		t.Fatal("the writer's Caddy saw no request")
		return echoSeen{}
	}
}

// forwardWriter is a writer whose intake reaches a stand-in Caddy; attach
// attaches the intake, as the provider's Init does.
func forwardWriter(t *testing.T, o Options, attach bool) (*testNode, *caddyEcho) {
	t.Helper()
	c := newCaddyEcho(t)
	o.caddyDial = c.dial
	w := newWriter(t, "node-a", o)
	if attach {
		w.node.AttachForward()
	}
	return w, c
}

// visitorRequest is a request as the core hands it to Forward, from the
// visitor's own address, with a deadline.
func visitorRequest(t *testing.T, method string, body io.Reader) *http.Request {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), forwardBound)
	t.Cleanup(cancel)
	r := httptest.NewRequestWithContext(ctx, method, "http://"+visitor.Host+visitor.URI, body)
	r.RemoteAddr = "198.51.100.9:4711"
	return r
}

// forwardWithin runs n.Forward(w, r, visitor), and fails the test when it has
// not returned within forwardBound. A panic comes back as panicked.
func forwardWithin(t *testing.T, n *Node, w http.ResponseWriter, r *http.Request) (panicked any, err error) {
	t.Helper()
	type result struct {
		p   any
		err error
	}
	done := make(chan result, 1)
	go func() {
		var res result
		defer func() {
			res.p = recover()
			done <- res
		}()
		res.err = n.Forward(w, r, visitor)
	}()
	select {
	case res := <-done:
		return res.p, res.err
	case <-time.After(forwardBound):
		t.Fatalf("Forward did not return within %v", forwardBound)
		return nil, nil
	}
}

// forwardOK forwards a GET from n and returns what the writer's Caddy saw.
func forwardOK(t *testing.T, n *Node, r *http.Request) echoSeen {
	t.Helper()
	rec := httptest.NewRecorder()
	if p, err := forwardWithin(t, n, rec, r); p != nil || err != nil {
		t.Fatalf("Forward = %v (panic %v)", err, p)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("the visitor got %d %s, want the writer's Caddy's 200", rec.Code, rec.Body)
	}
	var s echoSeen
	if err := json.Unmarshal(rec.Body.Bytes(), &s); err != nil {
		t.Fatalf("the answer is not the echo's: %v: %s", err, rec.Body)
	}
	return s
}

// askIntake sends a forward with its three headers to the forward route of
// the node to, from the node from, over the cluster link.
func askIntake(t *testing.T, from *Node, to string) *http.Response {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), forwardBound)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, NodeURL(to, forward.Path), nil)
	if err != nil {
		t.Fatal(err)
	}
	setForwardHeaders(req.Header)
	resp, err := from.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func setForwardHeaders(h http.Header) {
	h.Set(forward.ClientIPHeader, visitor.ClientIP)
	h.Set(forward.HostHeader, visitor.Host)
	h.Set(forward.URIHeader, visitor.URI)
}

// countDials counts every dial n's forward client makes from now on.
func countDials(n *Node) *atomic.Int32 {
	var dials atomic.Int32
	tr := n.fwdCli.http.Transport.(*http.Transport)
	inner := tr.DialContext
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		dials.Add(1)
		return inner(ctx, network, addr)
	}
	return &dials
}

// nameWriter makes the state in n's memory name writer as the writer, newer
// than anything on disk, so a poll round does not take it back.
func nameWriter(t *testing.T, n *Node, writer string) {
	t.Helper()
	st := *n.cur.Load()
	st.Writer, st.Revision = writer, st.Revision+1<<20
	n.setCur(st)
	if got := n.cur.Load().Writer; got != writer {
		t.Fatalf("the state in memory names %q as writer, want %q", got, writer)
	}
}

// A follower's forward reaches the writer's own Caddy over the cluster link,
// with the visitor's address in the PROXY header and the writer's peer token.
func TestForwardReachesWritersCaddy(t *testing.T) {
	w, _ := forwardWriter(t, Options{}, true)
	f := joinNode(t, w, "node-b", "auto", Options{})

	rec := httptest.NewRecorder()
	if p, err := forwardWithin(t, f.node, rec, visitorRequest(t, http.MethodGet, nil)); p != nil || err != nil {
		t.Fatalf("Forward = %v (panic %v)", err, p)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("the visitor got %d %s, want the writer's Caddy's 200", rec.Code, rec.Body)
	}
	for _, h := range []string{forward.ForwardedHeader, ProtocolHeader} {
		if v := rec.Header().Values(h); len(v) != 0 {
			t.Errorf("the visitor got %s: %q", h, v)
		}
	}
	var s echoSeen
	if err := json.Unmarshal(rec.Body.Bytes(), &s); err != nil {
		t.Fatalf("the answer is not the echo's: %v: %s", err, rec.Body)
	}
	if s.Source != visitor.ClientIP || s.Host != visitor.Host || s.Target != visitor.URI {
		t.Errorf("the writer's Caddy saw PROXY source %q, Host %q, target %q; want %q, %q, %q",
			s.Source, s.Host, s.Target, visitor.ClientIP, visitor.Host, visitor.URI)
	}
	tok := w.node.PeerToken()
	if b, err := hex.DecodeString(tok); err != nil || len(b) != 32 {
		t.Fatalf("the writer's peer token %q is not 32 bytes in hex", tok)
	}
	if s.Peer != tok {
		t.Errorf("the writer's Caddy saw %s %q, want the writer's peer token", ext.PeerTokenHeader, s.Peer)
	}
	if ft := f.node.PeerToken(); ft == "" || ft == tok {
		t.Errorf("the follower's peer token %q is not its own", ft)
	}
}

// Until the provider attaches it, the intake answers 503 NOT_READY, which a
// follower's forward reports as the writer not answering.
func TestForwardBeforeAttachIsUnreachable(t *testing.T) {
	w, caddy := forwardWriter(t, Options{}, false)
	f := joinNode(t, w, "node-b", "auto", Options{})

	rec := httptest.NewRecorder()
	if p, err := forwardWithin(t, f.node, rec, visitorRequest(t, http.MethodGet, nil)); p != nil || !errors.Is(err, ext.ErrWriterUnreachable) {
		t.Fatalf("Forward = %v (panic %v), want ErrWriterUnreachable", err, p)
	}
	if rec.Body.Len() != 0 || len(rec.Header()) != 0 {
		t.Errorf("Forward wrote to the visitor: %v %q", rec.Header(), rec.Body)
	}
	resp := askIntake(t, f.node, w.node.Self().NodeID)
	if code := errCode(t, resp); resp.StatusCode != http.StatusServiceUnavailable || code != "NOT_READY" {
		t.Errorf("the intake before AttachForward answered %d %s, want 503 NOT_READY", resp.StatusCode, code)
	}
	if n := caddy.dials.Load(); n != 0 {
		t.Errorf("the intake dialed its Caddy %d times before it was attached", n)
	}
}

// A forward never comes back to the node that sent it: Forward refuses at
// once when the state in memory names this node as writer, or none, and a
// follower's own intake refuses a forward as NOT_WRITER.
func TestForwardNeverLoops(t *testing.T) {
	w, wcaddy := forwardWriter(t, Options{PollEvery: time.Hour}, true)
	fcaddy := newCaddyEcho(t)
	f := joinNode(t, w, "node-b", "auto", Options{PollEvery: time.Hour, caddyDial: fcaddy.dial})
	f.node.AttachForward()

	t.Run("a follower's intake", func(t *testing.T) {
		resp := askIntake(t, w.node, f.node.Self().NodeID)
		if code := errCode(t, resp); resp.StatusCode != http.StatusConflict || code != "NOT_WRITER" {
			t.Errorf("a follower's intake answered %d %s, want 409 NOT_WRITER", resp.StatusCode, code)
		}
		if n := fcaddy.dials.Load(); n != 0 {
			t.Errorf("the follower's intake dialed its Caddy %d times", n)
		}
	})

	for _, c := range []struct {
		name   string
		node   *testNode
		writer string
	}{
		{"the writer itself", w, w.node.Self().NodeID},
		{"a follower whose state names itself", f, f.node.Self().NodeID},
		{"a follower whose state names no writer", f, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			dials := countDials(c.node.node)
			nameWriter(t, c.node.node, c.writer)
			rec := httptest.NewRecorder()
			if p, err := forwardWithin(t, c.node.node, rec, visitorRequest(t, http.MethodGet, nil)); p != nil || !errors.Is(err, ext.ErrWriterUnreachable) {
				t.Fatalf("Forward = %v (panic %v), want ErrWriterUnreachable", err, p)
			}
			if n := dials.Load(); n != 0 {
				t.Errorf("Forward dialed %d times", n)
			}
			if rec.Body.Len() != 0 || len(rec.Header()) != 0 {
				t.Errorf("Forward wrote to the visitor: %v %q", rec.Header(), rec.Body)
			}
		})
	}
	if n := wcaddy.dials.Load() + fcaddy.dials.Load(); n != 0 {
		t.Errorf("a Caddy was dialed %d times", n)
	}
}

// The forward route sits behind the peer gate: no certificate is 401, a
// removed node's is 403, and neither reaches the intake.
func TestForwardPeerGate(t *testing.T) {
	w, caddy := forwardWriter(t, Options{}, true)
	_, removed := listMember(t, w, "node-x", "")
	if _, err := w.node.store.Update(w.node.Self().NodeID, func(s *State) error {
		for i, e := range s.Nodes {
			if e.ID == removed.NodeID {
				s.Nodes = append(s.Nodes[:i], s.Nodes[i+1:]...)
				return nil
			}
		}
		return errors.New("node-x is not listed")
	}); err != nil {
		t.Fatal(err)
	}
	cert := removed.TLSCertificate(nil)
	for _, c := range []struct {
		name   string
		cert   *tls.Certificate
		status int
		code   string
	}{
		{"no certificate", nil, http.StatusUnauthorized, "CERTIFICATE_REQUIRED"},
		{"a removed node's certificate", &cert, http.StatusForbidden, "NOT_A_MEMBER"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cli := rawClient(w, tlsFor(t, w, c.cert))
			cli.Timeout = forwardBound
			t.Cleanup(cli.CloseIdleConnections)
			req, _ := http.NewRequest(http.MethodGet, "https://x.invalid"+forward.Path, nil)
			setForwardHeaders(req.Header)
			resp, err := cli.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			if code := errCode(t, resp); resp.StatusCode != c.status || code != c.code {
				t.Errorf("answered %d %s, want %d %s", resp.StatusCode, code, c.status, c.code)
			}
		})
	}
	if n := caddy.dials.Load(); n != 0 {
		t.Errorf("the writer's Caddy was dialed %d times", n)
	}
}

// A forward's body is not held to the
// cluster listener's whole-request ReadTimeout.
func TestForwardOutlivesClusterReadTimeout(t *testing.T) {
	w, _ := forwardWriter(t, Options{ReadTimeout: 200 * time.Millisecond}, true)
	f := joinNode(t, w, "node-b", "auto", Options{})

	body := make([]byte, 1<<20)
	rand.Read(body)
	pr, pw := io.Pipe()
	t.Cleanup(func() { pr.Close() })
	const parts = 8
	go func() {
		for i := range parts {
			time.Sleep(100 * time.Millisecond)
			if _, err := pw.Write(body[i*len(body)/parts : (i+1)*len(body)/parts]); err != nil {
				return
			}
		}
		pw.Close()
	}()
	r := visitorRequest(t, http.MethodPost, pr)
	r.ContentLength = int64(len(body))
	start := time.Now()
	s := forwardOK(t, f.node, r)
	sum := sha256.Sum256(body)
	if s.Body != len(body) || s.BodySum != hex.EncodeToString(sum[:]) {
		t.Errorf("the writer's Caddy got %d bytes (%s), want the whole MiB", s.Body, s.BodySum)
	}
	if d := time.Since(start); d < 4*200*time.Millisecond {
		t.Errorf("the body arrived in %v; it was meant to take longer than the read timeout", d)
	}
}

// A forward carries the visitor's headers as large as Caddy takes them: the
// cluster listener's header limit is 1 MiB.
func TestForwardLargeHeaders(t *testing.T) {
	w, _ := forwardWriter(t, Options{}, true)
	f := joinNode(t, w, "node-b", "auto", Options{})

	r := visitorRequest(t, http.MethodGet, nil)
	cookie := "session=" + strings.Repeat("x", 200<<10)
	r.Header.Set("Cookie", cookie)
	if s := forwardOK(t, f.node, r); s.Cookie != len(cookie) {
		t.Errorf("the writer's Caddy got a Cookie of %d bytes, want %d", s.Cookie, len(cookie))
	}
}

// A protocol switch through follower, writer and the
// writer's Caddy outlives the whole-request timeouts of both hops.
func TestForwardUpgradeEndToEnd(t *testing.T) {
	w, caddy := forwardWriter(t, Options{ReadTimeout: 200 * time.Millisecond}, true)
	f := joinNode(t, w, "node-b", "auto", Options{})

	// The follower's forward listener, as the core's gate runs Forward on it.
	front := httptest.NewUnstartedServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		fw := ext.Forwarded{ClientIP: visitor.ClientIP, Host: r.Host, URI: r.RequestURI}
		if err := f.node.Forward(rw, r, fw); err != nil {
			http.Error(rw, "gate", http.StatusServiceUnavailable)
		}
	}))
	front.Config.ReadTimeout, front.Config.WriteTimeout = 200*time.Millisecond, 200*time.Millisecond
	front.Config.ErrorLog = log.New(io.Discard, "", 0)
	front.Start()
	t.Cleanup(front.Close)

	conn, err := net.DialTimeout("tcp", front.Listener.Addr().String(), forwardBound)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(forwardBound))
	io.WriteString(conn, "GET /live HTTP/1.1\r\nHost: example.test\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
	br := bufio.NewReader(conn)
	res, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("the visitor got %d, want 101", res.StatusCode)
	}
	if s := caddy.next(t); s.Source != visitor.ClientIP || s.Target != "/live" {
		t.Errorf("the writer's Caddy saw PROXY source %q, target %q", s.Source, s.Target)
	}
	start := time.Now()
	for _, at := range []time.Duration{0, 300 * time.Millisecond, 600 * time.Millisecond} {
		time.Sleep(time.Until(start.Add(at)))
		msg := fmt.Sprintf("ping %v", at)
		if _, err := io.WriteString(conn, msg); err != nil {
			t.Fatalf("write at %v: %v", at, err)
		}
		got := make([]byte, len(msg))
		if _, err := io.ReadFull(br, got); err != nil || string(got) != msg {
			t.Fatalf("read at %v: %q, %v", at, got, err)
		}
	}
}

// A stopped writer is the writer not answering, within the 5 s dial and a
// margin, even after a forward left a connection to it open.
func TestForwardWriterDown(t *testing.T) {
	w, _ := forwardWriter(t, Options{}, true)
	f := joinNode(t, w, "node-b", "auto", Options{})
	forwardOK(t, f.node, visitorRequest(t, http.MethodGet, nil))

	w.stop()
	start := time.Now()
	rec := httptest.NewRecorder()
	if p, err := forwardWithin(t, f.node, rec, visitorRequest(t, http.MethodGet, nil)); p != nil || !errors.Is(err, ext.ErrWriterUnreachable) {
		t.Fatalf("Forward = %v (panic %v), want ErrWriterUnreachable", err, p)
	}
	if d := time.Since(start); d > 6*time.Second {
		t.Errorf("Forward took %v to give up on a stopped writer", d)
	}
	if rec.Body.Len() != 0 || len(rec.Header()) != 0 {
		t.Errorf("Forward wrote to the visitor: %v %q", rec.Header(), rec.Body)
	}
}

// A follower that drains for a role change, here from the writer's notice
// of a switchover to it, refuses a forward at once and dials nothing: the
// writer would hold it until the new writer answers, which waits for this
// node's own restart, so the visitor's connection would be cut with nothing
// answered. Once the drain lifts, forwards reach the writer again.
func TestForwardRefusedWhileThisNodeDrains(t *testing.T) {
	var clk offsetClock
	w, caddy := forwardWriter(t, Options{}, true)
	f := joinNode(t, w, "node-b", "auto", Options{PollEvery: time.Hour, Now: clk.Now})
	noticeOK(t, w, f)
	if !f.node.draining.Load() {
		t.Fatal("the notice did not start the follower's drain")
	}
	dials := countDials(f.node)
	start := time.Now()
	rec := httptest.NewRecorder()
	if p, err := forwardWithin(t, f.node, rec, visitorRequest(t, http.MethodPost, strings.NewReader("a write"))); p != nil || !errors.Is(err, ext.ErrWriterUnreachable) {
		t.Fatalf("Forward while draining = %v (panic %v), want ErrWriterUnreachable", err, p)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("Forward while draining took %v to refuse", d)
	}
	if rec.Body.Len() != 0 || len(rec.Header()) != 0 {
		t.Errorf("Forward while draining wrote to the visitor: %v %q", rec.Header(), rec.Body)
	}
	if n, c := dials.Load(), caddy.dials.Load(); n != 0 || c != 0 {
		t.Errorf("Forward while draining dialed the writer %d times, the writer's Caddy %d times", n, c)
	}

	clk.off.Add(int64(handoverTTL + time.Second))
	f.node.pruneHandovers() // what the prune timer runs
	if f.node.draining.Load() {
		t.Fatal("the drain did not lift once the notice lapsed")
	}
	forwardOK(t, f.node, visitorRequest(t, http.MethodGet, nil))
}

// The forward caller sends every forward to the writer's forward route, with
// no path or query of its own, and refuses an answer in another protocol.
func TestForwardCallerAddressesTheWritersForwardRoute(t *testing.T) {
	w, _ := forwardWriter(t, Options{}, true)
	f := joinNode(t, w, "node-b", "auto", Options{})
	got := make(chan string, 4)
	// More specific than the forward route, so it answers every GET of it.
	w.node.Handle("GET "+forward.Path, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		got <- r.URL.RequestURI()
		rw.Header().Set(ProtocolHeader, r.Header.Get("X-Test-Protocol"))
		rw.WriteHeader(http.StatusNoContent)
	}))
	for _, c := range []struct {
		protocol string
		ok       bool
	}{{"1", true}, {"2", false}} {
		t.Run("protocol "+c.protocol, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), forwardBound)
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://writer.invalid/elsewhere?q=1", nil)
			req.Header.Set("X-Test-Protocol", c.protocol)
			resp, err := forwardCaller{f.node}.DoWriter(req)
			if err == nil {
				resp.Body.Close()
			}
			if (err == nil) != c.ok {
				t.Fatalf("DoWriter = %v, want ok %v", err, c.ok)
			}
			select {
			case uri := <-got:
				if uri != forward.Path {
					t.Errorf("the writer was asked %q, want %q", uri, forward.Path)
				}
			case <-time.After(forwardBound):
				t.Fatal("the writer was not asked")
			}
		})
	}
}

// The forward client lets go of a connection before the writer would,
// and finds a writer host that died silently within about
// 30 s through TCP keep-alive. Nothing bounds a live answer: no
// response-header timeout and no overall one. The node's own client is
// unchanged.
func TestForwardClientSettings(t *testing.T) {
	w, _ := forwardWriter(t, Options{}, false)
	tr := w.node.fwdCli.http.Transport.(*http.Transport)
	if tr.IdleConnTimeout != 90*time.Second || tr.IdleConnTimeout >= listenerIdleTimeout {
		t.Errorf("the forward client's IdleConnTimeout is %v, want 90 s, below the listener's %v", tr.IdleConnTimeout, listenerIdleTimeout)
	}
	want := net.KeepAliveConfig{Enable: true, Idle: 15 * time.Second, Interval: 5 * time.Second, Count: 3}
	if got := w.node.fwdCli.dialer.KeepAliveConfig; got != want {
		t.Errorf("the forward client's keep-alive is %+v, want %+v", got, want)
	}
	if tr.MaxIdleConnsPerHost != 64 || !tr.DisableCompression {
		t.Errorf("the forward client keeps %d idle connections, compression off %v; want 64, true", tr.MaxIdleConnsPerHost, tr.DisableCompression)
	}
	if tr.ResponseHeaderTimeout != 0 || w.node.fwdCli.http.Timeout != 0 {
		t.Errorf("a forward's answer is bounded: ResponseHeaderTimeout %v, Timeout %v", tr.ResponseHeaderTimeout, w.node.fwdCli.http.Timeout)
	}

	own := w.node.cli.http.Transport.(*http.Transport)
	if own.IdleConnTimeout != 0 || own.MaxIdleConnsPerHost != 0 || own.DisableCompression || own.ResponseHeaderTimeout != 0 {
		t.Errorf("the node's own client changed: idle %v, per host %d, compression off %v, header timeout %v",
			own.IdleConnTimeout, own.MaxIdleConnsPerHost, own.DisableCompression, own.ResponseHeaderTimeout)
	}
	if got := w.node.cli.dialer.KeepAliveConfig; got != (net.KeepAliveConfig{}) {
		t.Errorf("the node's own client's keep-alive is %+v, want Go's default", got)
	}
}

// What the forward caller returns, the Forwarder logs: none of it may carry
// the request's method, a header name or a client's text, only the
// connection's own error.
func TestForwardCallerErrorsCarryNoRequestText(t *testing.T) {
	op := &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 7443}, Err: errors.New("connection refused")}
	for _, c := range []struct {
		name string
		err  error
		want error // nil: the fixed error
	}{
		{"a dial that failed", &url.Error{Op: "PROPFIND-SECRET", URL: "https://x/?secret", Err: op}, op},
		{"a broken connection", &url.Error{Op: "POST", URL: "https://x/", Err: fmt.Errorf("net/http: HTTP/1.x transport connection broken: %w", op)}, op},
		{"no address", &url.Error{Op: "GET", URL: "https://x/", Err: ErrNoAddress}, ErrNoAddress},
		{"an unlisted certificate", ErrNotListed, ErrNotListed},
		{"the visitor left", &url.Error{Op: "GET", URL: "https://x/", Err: context.Canceled}, context.Canceled},
		{"a header name", &url.Error{Op: "GET", URL: "https://x/", Err: errors.New(`net/http: invalid header field name "X-Secret"`)}, nil},
		{"a method", &url.Error{Op: "SECRET", URL: "https://x/", Err: errors.New(`net/http: invalid method "SECRET"`)}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := roundTripCause(c.err)
			if strings.Contains(got.Error(), "SECRET") || strings.Contains(got.Error(), "Secret") || strings.Contains(got.Error(), "secret") {
				t.Errorf("%q names the request", got)
			}
			if c.want == nil {
				if !errors.Is(got, errForwardRoundTrip) {
					t.Errorf("%v, want the fixed error", got)
				}
			} else if !errors.Is(got, c.want) {
				t.Errorf("%v, want %v kept", got, c.want)
			}
		})
	}
}
