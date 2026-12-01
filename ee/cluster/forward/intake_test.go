//go:build ee

package forward

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/netip"
	"net/textproto"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/wire"
	"github.com/ittrail/sitebin.io/internal/ext"
)

const (
	intakePort = 8480 // caddygen.IntakePort
	peerToken  = "tok"
)

// forwardHeaders are the three headers a follower's forward carries.
type forwardHeaders struct{ ip, host, uri string }

// goodForward is the visitor of these tests: fw's address and host, and a
// request target that only goes out byte-exact if nothing re-encodes it.
var goodForward = forwardHeaders{fw.ClientIP, fw.Host, "/a%2Fb/c?x=1&y"}

func (f forwardHeaders) set(h http.Header) {
	h.Set(ClientIPHeader, f.ip)
	h.Set(HostHeader, f.host)
	h.Set(URIHeader, f.uri)
}

// caddyConn is a connection the stand-in Caddy accepted, past the PROXY
// header it opened with.
type caddyConn struct {
	net.Conn
	r        *bufio.Reader
	src, dst netip.AddrPort
}

func (c *caddyConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// proxyListener hands out connections past their PROXY header, as Caddy's
// intake listener does. One that does not open with one is closed.
type proxyListener struct{ net.Listener }

func (l proxyListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		c.SetReadDeadline(time.Now().Add(bound))
		r := bufio.NewReader(c)
		src, dst, err := ReadProxyV2(r)
		if err != nil {
			c.Close()
			continue
		}
		c.SetReadDeadline(time.Time{})
		return &caddyConn{Conn: c, r: r, src: src, dst: dst}, nil
	}
}

type connKey struct{}

// seen is a request the stand-in Caddy received, with the PROXY header of
// its connection.
type seen struct {
	src, dst             netip.AddrPort
	method, host, target string
	header               http.Header
	body                 string
	bodyErr              error
	close                bool // the request asked for its connection to close
}

// caddyStub plays the writer's own Caddy on its loopback intake port: it
// reads the PROXY header each connection opens with, records each request
// with its whole body, then answers it with h (204 when h is nil). Every
// dial the Intake makes is counted.
type caddyStub struct {
	addr  string
	dials atomic.Int32
	reqs  chan seen
}

func newCaddy(t *testing.T, h http.HandlerFunc) *caddyStub {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c := &caddyStub{addr: l.Addr().String(), reqs: make(chan seen, 16)}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, err := io.ReadAll(r.Body)
			s := seen{method: r.Method, host: r.Host, target: r.RequestURI, header: r.Header.Clone(),
				body: string(b), bodyErr: err, close: r.Close}
			if pc, ok := r.Context().Value(connKey{}).(*caddyConn); ok {
				s.src, s.dst = pc.src, pc.dst
			}
			select {
			case c.reqs <- s:
			default: // more requests than any test reads
			}
			if h == nil {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			h(w, r)
		}),
		ConnContext: func(ctx context.Context, conn net.Conn) context.Context {
			return context.WithValue(ctx, connKey{}, conn)
		},
		ReadHeaderTimeout: bound,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	go srv.Serve(proxyListener{l})
	t.Cleanup(func() { srv.Close() })
	return c
}

// dial is the Intake's Dial to this Caddy.
func (c *caddyStub) dial(ctx context.Context) (net.Conn, error) {
	c.dials.Add(1)
	d := net.Dialer{Timeout: 5 * time.Second}
	return d.DialContext(ctx, "tcp", c.addr)
}

// next is the next request Caddy saw.
func (c *caddyStub) next(t *testing.T) seen {
	t.Helper()
	select {
	case s := <-c.reqs:
		return s
	case <-time.After(bound):
		t.Fatal("Caddy saw no request")
		return seen{}
	}
}

func newTestIntake(c *caddyStub, log *slog.Logger) *Intake {
	return NewIntake(IntakeOptions{Dial: c.dial, Port: intakePort, Token: peerToken, Writer: func() bool { return true }, Logger: log})
}

// peerGate stands in for the cluster's peer gate, which sets the protocol
// header on every answer before the route's handler runs (ee/cluster's
// withProtocolHeader).
func peerGate(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(wire.ProtocolHeader, strconv.Itoa(wire.Protocol))
		h.ServeHTTP(w, r)
	})
}

// writerNode serves in behind the stand-in peer gate, as the writer's
// cluster listener does. wrap, when set, wraps the writer the Intake gets;
// tune, when set, configures the server before it starts.
func writerNode(t *testing.T, in *Intake, wrap func(http.ResponseWriter) http.ResponseWriter, tune func(*http.Server)) *httptest.Server {
	t.Helper()
	var h http.Handler = in
	if wrap != nil {
		h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { in.ServeHTTP(wrap(w), r) })
	}
	srv := httptest.NewUnstartedServer(peerGate(h))
	if tune != nil {
		tune(srv.Config)
	}
	srv.Start()
	t.Cleanup(srv.Close)
	return srv
}

// peerClient is the follower's end of the cluster link: it asks for no
// compression of its own, and every exchange has a deadline.
func peerClient(t *testing.T) *http.Client {
	t.Helper()
	tr := &http.Transport{DisableCompression: true}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: bound}
}

// forwardRequest is a forward to srv's Path.
func forwardRequest(t *testing.T, srv *httptest.Server, method string, body io.Reader, f forwardHeaders) *http.Request {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+Path, body)
	if err != nil {
		t.Fatal(err)
	}
	f.set(req.Header)
	return req
}

// directRequest is a forward as the peer gate hands it to the Intake.
func directRequest(method string, body io.Reader, f forwardHeaders) *http.Request {
	r := httptest.NewRequest(method, "http://node-a"+Path, body)
	f.set(r.Header)
	return r
}

// serveWithin runs h.ServeHTTP(w, r), and fails the test when it has not
// returned within bound. A panic comes back as panicked.
func serveWithin(t *testing.T, h http.Handler, w http.ResponseWriter, r *http.Request) (panicked any) {
	t.Helper()
	done := make(chan any, 1)
	go func() {
		defer func() { done <- recover() }()
		h.ServeHTTP(w, r)
	}()
	select {
	case p := <-done:
		return p
	case <-time.After(bound):
		t.Fatalf("ServeHTTP did not return within %v", bound)
		return nil
	}
}

// wireCode is the cluster error code of an answer, "" when it has none.
func wireCode(res *http.Response) string {
	var pe *wire.PeerError
	if errors.As(wire.DecodePeerError(res), &pe) {
		return pe.Code
	}
	return ""
}

// checkMarks fails the test unless h carries the protocol header exactly
// once, and the intake's mark exactly once when forwarded, else never.
func checkMarks(t *testing.T, what string, h http.Header, forwarded bool) {
	t.Helper()
	if got := h.Values(wire.ProtocolHeader); !slices.Equal(got, []string{strconv.Itoa(wire.Protocol)}) {
		t.Errorf("%s: %s = %q, want exactly [%d]", what, wire.ProtocolHeader, got, wire.Protocol)
	}
	want := []string(nil)
	if forwarded {
		want = []string{"1"}
	}
	if got := h.Values(ForwardedHeader); !slices.Equal(got, want) {
		t.Errorf("%s: %s = %q, want %q", what, ForwardedHeader, got, want)
	}
}

func TestIntakeRefusesBadForward(t *testing.T) {
	long := func(n int) string { return strings.Repeat("a", n) }
	rows := []struct {
		name   string
		header string   // the forward header the row breaks
		values []string // its values; nil leaves it out
		extra  func(*http.Request)
	}{
		{"no client IP", ClientIPHeader, nil, nil},
		{"an empty client IP", ClientIPHeader, []string{""}, nil},
		{"a client IP that is not one", ClientIPHeader, []string{"x"}, nil},
		{"a list of client IPs", ClientIPHeader, []string{"1.2.3.4, 5.6.7.8"}, nil},
		{"two client IPs", ClientIPHeader, []string{"203.0.113.7", "198.51.100.8"}, nil},
		{"a client IP with a port", ClientIPHeader, []string{"203.0.113.7:80"}, nil},
		{"no host", HostHeader, nil, nil},
		{"an empty host", HostHeader, []string{""}, nil},
		{"a host with a space", HostHeader, []string{"a b"}, nil},
		{"a host of 300 bytes", HostHeader, []string{long(300)}, nil},
		{"a host of 256 bytes", HostHeader, []string{long(256)}, nil},
		{"a host with an underscore", HostHeader, []string{"exa_mple.test"}, nil},
		{"a host with a slash", HostHeader, []string{"example.test/x"}, nil},
		{"a host with an empty port", HostHeader, []string{"example.test:"}, nil},
		{"a host with a port past 65535", HostHeader, []string{"example.test:65536"}, nil},
		{"a host with a port that is not a number", HostHeader, []string{"example.test:8x"}, nil},
		{"a host with two ports", HostHeader, []string{"example.test:80:80"}, nil},
		{"a port alone", HostHeader, []string{":8443"}, nil},
		{"an unclosed IPv6 host", HostHeader, []string{"[2001:db8::1"}, nil},
		{"an IPv4 host in brackets", HostHeader, []string{"[203.0.113.7]"}, nil},
		{"an IPv6 host with a zone", HostHeader, []string{"[fe80::1%25eth0]"}, nil},
		{"an IPv6 host with more after it", HostHeader, []string{"[2001:db8::1]x"}, nil},
		{"two hosts", HostHeader, []string{"example.test", "other.test"}, nil},
		{"no URI", URIHeader, nil, nil},
		{"an empty URI", URIHeader, []string{""}, nil},
		{"an absolute URI", URIHeader, []string{"http://x/"}, nil},
		{"a URI with an authority", URIHeader, []string{"//x"}, nil},
		{"an asterisk", URIHeader, []string{"*"}, nil},
		{"a URI with a space", URIHeader, []string{"/a b"}, nil},
		{"a URI with a NUL", URIHeader, []string{"/a\x00"}, nil},
		{"a URI with a tab", URIHeader, []string{"/a\tb"}, nil},
		{"a URI with DEL", URIHeader, []string{"/a\x7f"}, nil},
		{"a URI past 1 MiB", URIHeader, []string{"/" + long(1<<20)}, nil},
		{"two URIs", URIHeader, []string{"/a", "/b"}, nil},
		// Go's proxy refuses this before it sends anything (a follower's
		// own proxy would have refused it too).
		{"an Upgrade the proxy cannot send", "", nil, func(r *http.Request) {
			r.Header.Set("Connection", "Upgrade")
			r.Header.Set("Upgrade", "\xe9cho")
		}},
		// No site route takes a CONNECT, and Go's transport would write its
		// target without the query.
		{"a CONNECT", "", nil, func(r *http.Request) { r.Method = http.MethodConnect }},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			c := newCaddy(t, nil)
			lg, _ := newLog()
			in := newTestIntake(c, lg)
			r := directRequest(http.MethodPost, strings.NewReader("body"), goodForward)
			if row.header != "" {
				r.Header.Del(row.header)
				for _, v := range row.values {
					r.Header.Add(row.header, v)
				}
			}
			if row.extra != nil {
				row.extra(r)
			}
			rec := httptest.NewRecorder()
			if p := serveWithin(t, in, rec, r); p != nil {
				t.Fatalf("ServeHTTP panicked: %v", p)
			}
			res := rec.Result()
			checkMarks(t, "the refusal", res.Header, false)
			if code := wireCode(res); res.StatusCode != http.StatusBadRequest || code != codeBadRequest {
				t.Errorf("got %d %s, want 400 %s", res.StatusCode, code, codeBadRequest)
			}
			if n := c.dials.Load(); n != 0 {
				t.Errorf("the Intake dialled Caddy %d times, want 0", n)
			}
		})
	}
}

func TestIntakeNotWriter(t *testing.T) {
	rows := []struct {
		name   string
		writer func() bool
		f      forwardHeaders
	}{
		{"another node is the writer", func() bool { return false }, goodForward},
		{"no Writer", nil, goodForward},
		// The writer check comes first: a node that is not the writer does
		// not judge the forward.
		{"a bad forward to a node that is not the writer", func() bool { return false }, forwardHeaders{"x", "a b", "//x"}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			c := newCaddy(t, nil)
			lg, _ := newLog()
			in := NewIntake(IntakeOptions{Dial: c.dial, Port: intakePort, Token: peerToken, Writer: row.writer, Logger: lg})
			rec := httptest.NewRecorder()
			if p := serveWithin(t, in, rec, directRequest(http.MethodGet, nil, row.f)); p != nil {
				t.Fatalf("ServeHTTP panicked: %v", p)
			}
			res := rec.Result()
			checkMarks(t, "the refusal", res.Header, false)
			if code := wireCode(res); res.StatusCode != http.StatusConflict || code != codeNotWriter {
				t.Errorf("got %d %s, want 409 %s", res.StatusCode, code, codeNotWriter)
			}
			if n := c.dials.Load(); n != 0 {
				t.Errorf("the Intake dialled Caddy %d times, want 0", n)
			}
		})
	}
}

// What the validation lets through reaches Caddy as it was sent, in the
// family the visitor's address has.
func TestIntakeAcceptsWellFormedForwards(t *testing.T) {
	host255 := strings.Repeat("a", 250) + ".test"
	uri16k := "/" + strings.Repeat("b", 16<<10-1)
	uri64k := "/?q=" + strings.Repeat("b", 64<<10)
	uri1m := "/" + strings.Repeat("b", 1<<20-1)
	rows := []struct {
		name     string
		f        forwardHeaders
		src, dst string
	}{
		{"an IPv6 visitor", forwardHeaders{"2001:db8::7", "example.test", "/"}, "[2001:db8::7]:0", "[::1]:8480"},
		{"a 4-in-6 visitor is IPv4", forwardHeaders{"::ffff:203.0.113.7", "example.test", "/"}, "203.0.113.7:0", "127.0.0.1:8480"},
		{"a zone is not carried", forwardHeaders{"fe80::1%eth0", "example.test", "/"}, "[fe80::1]:0", "[::1]:8480"},
		{"an IPv6 host with a port", forwardHeaders{"203.0.113.7", "[2001:db8::1]:8443", "/"}, "203.0.113.7:0", "127.0.0.1:8480"},
		{"an IPv6 host", forwardHeaders{"203.0.113.7", "[2001:db8::1]", "/"}, "203.0.113.7:0", "127.0.0.1:8480"},
		{"a host of 255 bytes", forwardHeaders{"203.0.113.7", host255, "/"}, "203.0.113.7:0", "127.0.0.1:8480"},
		{"a host of 255 bytes with a port", forwardHeaders{"203.0.113.7", host255 + ":65535", "/"}, "203.0.113.7:0", "127.0.0.1:8480"},
		{"a URI of 16 KiB", forwardHeaders{"203.0.113.7", "example.test", uri16k}, "203.0.113.7:0", "127.0.0.1:8480"},
		// No cap a direct request does not meet: up to
		// the cluster listener's 1 MiB header budget.
		{"a URI of 64 KiB", forwardHeaders{"203.0.113.7", "example.test", uri64k}, "203.0.113.7:0", "127.0.0.1:8480"},
		{"a URI of 1 MiB", forwardHeaders{"203.0.113.7", "example.test", uri1m}, "203.0.113.7:0", "127.0.0.1:8480"},
		{"an empty query", forwardHeaders{"203.0.113.7", "example.test", "/a?"}, "203.0.113.7:0", "127.0.0.1:8480"},
		{"a second question mark", forwardHeaders{"203.0.113.7", "example.test", "/a?b?c=//d"}, "203.0.113.7:0", "127.0.0.1:8480"},
		{"bytes past ASCII", forwardHeaders{"203.0.113.7", "example.test", "/caf\xc3\xa9?q=\xff"}, "203.0.113.7:0", "127.0.0.1:8480"},
		{"a colon first", forwardHeaders{"203.0.113.7", "example.test", "/:x"}, "203.0.113.7:0", "127.0.0.1:8480"},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			c := newCaddy(t, nil)
			lg, _ := newLog()
			rec := httptest.NewRecorder()
			if p := serveWithin(t, newTestIntake(c, lg), rec, directRequest(http.MethodGet, nil, row.f)); p != nil {
				t.Fatalf("ServeHTTP panicked: %v", p)
			}
			if rec.Code != http.StatusNoContent {
				t.Fatalf("got %d %q, want Caddy's 204", rec.Code, rec.Body.String())
			}
			s := c.next(t)
			if s.src.String() != row.src || s.dst.String() != row.dst {
				t.Errorf("PROXY %v → %v, want %s → %s", s.src, s.dst, row.src, row.dst)
			}
			if s.host != row.f.host || s.target != row.f.uri {
				t.Errorf("Caddy got Host %q and target %q, want %q and %q", s.host, s.target, row.f.host, row.f.uri)
			}
		})
	}
}

func TestIntakeHandsToCaddy(t *testing.T) {
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	io.WriteString(zw, "a compressed answer")
	zw.Close()

	c := newCaddy(t, func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Add(ForwardedHeader, "1") // Caddy's own: the intake's mark replaces it
		h.Add(ForwardedHeader, "forged")
		h.Set(wire.ProtocolHeader, "7")
		h.Set("Content-Type", "text/plain")
		h.Set("Content-Encoding", "gzip")
		h.Set("Content-Length", strconv.Itoa(gz.Len()))
		h.Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusCreated)
		w.Write(gz.Bytes())
	})
	lg, _ := newLog()
	in := newTestIntake(c, lg)
	// A header set on the writer before the Intake ran is not part of
	// Caddy's answer.
	srv := writerNode(t, in, func(w http.ResponseWriter) http.ResponseWriter {
		w.Header().Set("X-Set-Before", "1")
		return w
	}, nil)

	req := forwardRequest(t, srv, http.MethodPost, strings.NewReader("name=Ada&msg=hello"), goodForward)
	req.Header.Set(ext.PeerTokenHeader, "forged")
	for _, h := range []string{"X-Forwarded-For", "X-Forwarded-Proto", "X-Forwarded-Host", "X-Forwarded-Prefix", "X-Forwarded-Anything", "Forwarded"} {
		req.Header.Set(h, "198.51.100.9")
	}
	req.Header.Set("Accept-Encoding", "gzip")
	req.Header.Set("X-Custom", "kept")
	req.Header.Set("Cookie", "sitebin_session=abc")
	res, err := peerClient(t).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}

	s := c.next(t)
	if s.src != netip.MustParseAddrPort("203.0.113.7:0") || s.dst != netip.MustParseAddrPort("127.0.0.1:8480") {
		t.Errorf("PROXY %v → %v, want 203.0.113.7:0 → 127.0.0.1:8480", s.src, s.dst)
	}
	if s.method != http.MethodPost || s.host != "example.test" || s.target != "/a%2Fb/c?x=1&y" {
		t.Errorf("Caddy got %s %q, Host %q; want POST %q, Host example.test", s.method, s.target, s.host, "/a%2Fb/c?x=1&y")
	}
	if s.body != "name=Ada&msg=hello" || s.bodyErr != nil {
		t.Errorf("Caddy got the body %q (%v)", s.body, s.bodyErr)
	}
	if got := s.header.Values(ext.PeerTokenHeader); !slices.Equal(got, []string{peerToken}) {
		t.Errorf("%s = %q, want exactly [%q]", ext.PeerTokenHeader, got, peerToken)
	}
	for name, vals := range s.header {
		l := strings.ToLower(name)
		if strings.HasPrefix(l, "x-forwarded-") || strings.HasPrefix(l, "sitebin-") || l == "forwarded" || l == strings.ToLower(ClientIPHeader) {
			t.Errorf("%s reached Caddy: %q", name, vals)
		}
	}
	for k, v := range map[string]string{"Accept-Encoding": "gzip", "X-Custom": "kept", "Cookie": "sitebin_session=abc"} {
		if got := s.header.Values(k); !slices.Equal(got, []string{v}) {
			t.Errorf("%s = %q, want [%q]", k, got, v)
		}
	}

	if res.StatusCode != http.StatusCreated {
		t.Fatalf("the peer got %d, want Caddy's 201", res.StatusCode)
	}
	if !bytes.Equal(body, gz.Bytes()) || res.Header.Get("Content-Encoding") != "gzip" {
		t.Errorf("the peer got %q with Content-Encoding %q, want Caddy's gzip bytes", body, res.Header.Get("Content-Encoding"))
	}
	checkMarks(t, "the answer", res.Header, true)
	if got := res.Header.Values("X-Content-Type-Options"); len(got) != 1 {
		t.Errorf("X-Content-Type-Options = %q, want exactly once", got)
	}
	if got := res.Header.Values("X-Set-Before"); len(got) != 0 {
		t.Errorf("a header set before the Intake ran joined Caddy's answer: %q", got)
	}
}

// The Intake asks Caddy for no compression of its own: without that, its
// transport would ask for gzip and unpack the answer.
func TestIntakeAsksForNoCompression(t *testing.T) {
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	io.WriteString(zw, "compressed anyway")
	zw.Close()
	c := newCaddy(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		w.Write(gz.Bytes())
	})
	lg, _ := newLog()
	srv := writerNode(t, newTestIntake(c, lg), nil, nil)
	res, err := peerClient(t).Do(forwardRequest(t, srv, http.MethodGet, nil, goodForward))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.next(t).header.Values("Accept-Encoding"); len(got) != 0 {
		t.Errorf("Caddy was asked for Accept-Encoding %q, which the peer did not send", got)
	}
	if !bytes.Equal(body, gz.Bytes()) || res.Header.Get("Content-Encoding") != "gzip" {
		t.Errorf("the peer got %q with Content-Encoding %q, want Caddy's gzip bytes", body, res.Header.Get("Content-Encoding"))
	}
}

func TestIntakeKeepsThePort(t *testing.T) {
	c := newCaddy(t, nil)
	lg, _ := newLog()
	srv := writerNode(t, newTestIntake(c, lg), nil, nil)
	f := goodForward
	f.host = "example.test:8443"
	res, err := peerClient(t).Do(forwardRequest(t, srv, http.MethodGet, nil, f))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		t.Fatalf("the peer got %d, want Caddy's 204", res.StatusCode)
	}
	if s := c.next(t); s.host != "example.test:8443" {
		t.Errorf("Caddy got Host %q, want %q", s.host, "example.test:8443")
	}
}

// hijackClose answers nothing: it takes the connection over and closes it.
func hijackClose(t *testing.T, w http.ResponseWriter) {
	conn, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		t.Error(err)
		return
	}
	conn.Close()
}

func TestIntakeCaddyUnreachable(t *testing.T) {
	rows := []struct {
		name  string
		dial  func(c *caddyStub) func(context.Context) (net.Conn, error)
		caddy func(t *testing.T) http.HandlerFunc
		info  []int  // the informational answers the peer gets first
		log   string // what the log says of the cause
	}{
		{name: "the dial fails", dial: func(*caddyStub) func(context.Context) (net.Conn, error) {
			return func(context.Context) (net.Conn, error) { return nil, errors.New("connect: connection refused") }
		}, log: "connection refused"},
		{name: "the PROXY header cannot be written", dial: func(*caddyStub) func(context.Context) (net.Conn, error) {
			return func(context.Context) (net.Conn, error) {
				conn, gone := net.Pipe()
				gone.Close()
				return conn, nil
			}
		}, log: "closed pipe"},
		{name: "Caddy closes without answering", caddy: func(t *testing.T) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) { hijackClose(t, w) }
		}},
		// The relayed 100 cleared every header the writer had set: the
		// refusal must set the protocol header itself.
		{name: "Caddy drops after a 100 Continue", caddy: func(t *testing.T) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusContinue)
				hijackClose(t, w)
			}
		}, info: []int{http.StatusContinue}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			var h http.HandlerFunc
			if row.caddy != nil {
				h = row.caddy(t)
			}
			c := newCaddy(t, h)
			dial := c.dial
			if row.dial != nil {
				dial = row.dial(c)
			}
			lg, logs := newLog()
			in := NewIntake(IntakeOptions{Dial: dial, Port: intakePort, Token: peerToken, Writer: func() bool { return true }, Logger: lg})
			srv := writerNode(t, in, nil, nil)

			var (
				mu    sync.Mutex
				codes []int
				infos []http.Header
			)
			trace := &httptrace.ClientTrace{Got1xxResponse: func(code int, h textproto.MIMEHeader) error {
				mu.Lock()
				defer mu.Unlock()
				codes = append(codes, code)
				infos = append(infos, http.Header(h).Clone())
				return nil
			}}
			req := forwardRequest(t, srv, http.MethodGet, nil, goodForward)
			req = req.WithContext(httptrace.WithClientTrace(req.Context(), trace))
			res, err := peerClient(t).Do(req)
			if err != nil {
				t.Fatal(err)
			}
			checkMarks(t, "the refusal", res.Header, false)
			if code := wireCode(res); res.StatusCode != http.StatusBadGateway || code != codeCaddyUnreachable {
				t.Errorf("the peer got %d %s, want 502 %s", res.StatusCode, code, codeCaddyUnreachable)
			}
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(codes, row.info) {
				t.Errorf("the peer got informational answers %v, want %v", codes, row.info)
			}
			for _, h := range infos {
				for _, m := range []string{ForwardedHeader, wire.ProtocolHeader} {
					if got := h.Values(m); len(got) != 0 {
						t.Errorf("%s reached the peer on a 1xx: %q", m, got)
					}
				}
			}
			if out := logs.String(); !strings.Contains(out, "level=WARN") || !strings.Contains(out, row.log) {
				t.Errorf("the log says %q, want a Warn naming %q", out, row.log)
			}
		})
	}
}

// After a relayed 100 Continue, Go's proxy has cleared every
// header set on the writer, the peer gate's protocol header among them. The
// answer is still marked, exactly once each.
func TestIntakeContinueThenTheAnswer(t *testing.T) {
	c := newCaddy(t, func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		// Go's server keeps the header from the 100 for the 200 (RFC 8297),
		// so Caddy's own mark is never the intake's, and Caddy sets no
		// protocol header: both marks on the answer are the Intake's.
		h.Set(ForwardedHeader, "forged")
		h.Set("X-Kept", "kept")
		w.WriteHeader(http.StatusContinue)
		h.Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, "the answer")
	})
	lg, _ := newLog()
	srv := writerNode(t, newTestIntake(c, lg), nil, nil)

	var (
		mu    sync.Mutex
		codes []int
		infos []http.Header
	)
	trace := &httptrace.ClientTrace{Got1xxResponse: func(code int, h textproto.MIMEHeader) error {
		mu.Lock()
		defer mu.Unlock()
		codes = append(codes, code)
		infos = append(infos, http.Header(h).Clone())
		return nil
	}}
	req := forwardRequest(t, srv, http.MethodPost, strings.NewReader("upload"), goodForward)
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), trace))
	res, err := peerClient(t).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusOK || string(body) != "the answer" {
		t.Fatalf("the peer got %d %q, want Caddy's 200 %q", res.StatusCode, body, "the answer")
	}
	checkMarks(t, "the answer", res.Header, true)
	if res.Header.Get("X-Kept") != "kept" {
		t.Errorf("the answer lost X-Kept: %v", res.Header)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Contains(codes, http.StatusContinue) {
		t.Fatalf("the peer got informational answers %v, want Caddy's 100", codes)
	}
	for _, h := range infos {
		for _, m := range []string{ForwardedHeader, wire.ProtocolHeader} {
			if got := h.Values(m); len(got) != 0 {
				t.Errorf("%s reached the peer on a 1xx: %q", m, got)
			}
		}
	}
}

// protocolCaller refuses an answer in another cluster protocol, or none, as
// the node's own callers do (ee/cluster's writerCaller).
type protocolCaller struct{ Caller }

func (c protocolCaller) DoWriter(req *http.Request) (*http.Response, error) {
	res, err := c.Caller.DoWriter(req)
	if err != nil {
		return nil, err
	}
	if res.Header.Get(wire.ProtocolHeader) != strconv.Itoa(wire.Protocol) {
		res.Body.Close()
		return nil, errors.New("the writer answered in another cluster protocol")
	}
	return res, nil
}

// A Forwarder in front of the Intake relays Caddy's
// answer after a 100 Continue, not the gate's 503.
func TestForwarderRelaysTheIntakesAnswerAfterContinue(t *testing.T) {
	c := newCaddy(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusContinue)
		w.Header().Set("Content-Type", "text/plain")
		io.WriteString(w, "the answer")
	})
	lg, _ := newLog()
	writer := writerNode(t, newTestIntake(c, lg), nil, nil)
	follower := front(t, NewForwarder(protocolCaller{newCaller(t, writer)}, lg), nil, nil)

	req, err := http.NewRequest(http.MethodPost, follower.URL+"/_sitebin/forms/contact?token=secret", strings.NewReader("name=Ada"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Expect", "100-continue")
	res, err := boundedClient(follower).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusOK || string(body) != "the answer" {
		t.Fatalf("the visitor got %d %q, want Caddy's 200 %q", res.StatusCode, body, "the answer")
	}
	for _, h := range neverAnswered {
		if got := res.Header.Values(h); len(got) != 0 {
			t.Errorf("%s reached the visitor: %q", h, got)
		}
	}
	s := c.next(t)
	if s.src.Addr().String() != fw.ClientIP || s.host != fw.Host || s.target != fw.URI || s.body != "name=Ada" {
		t.Errorf("Caddy got PROXY %v, Host %q, %q with %q; want %s, %q, %q with %q", s.src, s.host, s.target, s.body, fw.ClientIP, fw.Host, fw.URI, "name=Ada")
	}
}

// infoTrace records the informational answers a client gets, with their
// headers.
type infoTrace struct {
	mu      sync.Mutex
	codes   []int
	headers []http.Header
}

func (it *infoTrace) on(req *http.Request) *http.Request {
	return req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		Got1xxResponse: func(code int, h textproto.MIMEHeader) error {
			it.mu.Lock()
			defer it.mu.Unlock()
			it.codes = append(it.codes, code)
			it.headers = append(it.headers, http.Header(h).Clone())
			return nil
		},
	}))
}

// answerCaller is a protocolCaller that keeps the header of the last answer
// it passed on, as the writer sent it.
type answerCaller struct {
	protocolCaller
	mu     sync.Mutex
	header http.Header
}

func (c *answerCaller) DoWriter(req *http.Request) (*http.Response, error) {
	res, err := c.protocolCaller.DoWriter(req)
	if err == nil {
		c.mu.Lock()
		c.header = res.Header.Clone()
		c.mu.Unlock()
	}
	return res, err
}

// A 103 is the informational answer something must pass
// through. Its Link header reaches the visitor without either mark, through
// the Intake and through a Forwarder in front of it, and the answer after it
// is marked as the Intake's, exactly once each.
func TestIntakeRelaysEarlyHints(t *testing.T) {
	const link = "</style.css>; rel=preload; as=style"
	caddy := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", link)
		w.WriteHeader(http.StatusEarlyHints)
		w.Header().Set("Content-Type", "text/plain")
		io.WriteString(w, "the answer")
	}
	// check reads the answer and the 1xx it came after.
	check := func(t *testing.T, res *http.Response, it *infoTrace) {
		t.Helper()
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != http.StatusOK || string(body) != "the answer" {
			t.Fatalf("got %d %q, want Caddy's 200 %q", res.StatusCode, body, "the answer")
		}
		it.mu.Lock()
		defer it.mu.Unlock()
		if !slices.Equal(it.codes, []int{http.StatusEarlyHints}) {
			t.Fatalf("got informational answers %v, want Caddy's 103", it.codes)
		}
		h := it.headers[0]
		if got := h.Values("Link"); !slices.Equal(got, []string{link}) {
			t.Errorf("the 103 carries Link %q, want [%q]", got, link)
		}
		for _, m := range []string{ForwardedHeader, wire.ProtocolHeader} {
			if got := h.Values(m); len(got) != 0 {
				t.Errorf("%s is on the 103: %q", m, got)
			}
		}
	}

	t.Run("through the Intake", func(t *testing.T) {
		lg, _ := newLog()
		srv := writerNode(t, newTestIntake(newCaddy(t, caddy), lg), nil, nil)
		var it infoTrace
		res, err := peerClient(t).Do(it.on(forwardRequest(t, srv, http.MethodGet, nil, goodForward)))
		if err != nil {
			t.Fatal(err)
		}
		checkMarks(t, "the answer", res.Header, true)
		check(t, res, &it)
	})

	t.Run("through a Forwarder and the Intake", func(t *testing.T) {
		lg, _ := newLog()
		writer := writerNode(t, newTestIntake(newCaddy(t, caddy), lg), nil, nil)
		c := &answerCaller{protocolCaller: protocolCaller{newCaller(t, writer)}}
		follower := front(t, NewForwarder(c, lg), nil, nil)
		req, err := http.NewRequest(http.MethodGet, follower.URL+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		var it infoTrace
		res, err := boundedClient(follower).Do(it.on(req))
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range neverAnswered {
			if got := res.Header.Values(h); len(got) != 0 {
				t.Errorf("%s reached the visitor: %q", h, got)
			}
		}
		check(t, res, &it)
		c.mu.Lock()
		defer c.mu.Unlock()
		checkMarks(t, "the answer the follower got", c.header, true)
	})
}

func TestIntakeOneConnectionPerRequest(t *testing.T) {
	c := newCaddy(t, nil)
	lg, _ := newLog()
	srv := writerNode(t, newTestIntake(c, lg), nil, nil)
	cli := peerClient(t) // one connection to the writer, kept alive
	for _, ip := range []string{"203.0.113.7", "198.51.100.8"} {
		f := goodForward
		f.ip = ip
		res, err := cli.Do(forwardRequest(t, srv, http.MethodGet, nil, f))
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
		s := c.next(t)
		if s.src.Addr().String() != ip {
			t.Errorf("the request from %s reached Caddy as %v", ip, s.src)
		}
		if !s.close {
			t.Errorf("the request from %s did not ask Caddy to close its connection", ip)
		}
	}
	if n := c.dials.Load(); n != 2 {
		t.Errorf("the Intake dialled Caddy %d times for two requests, want 2", n)
	}
}

// An upgraded connection outlives the cluster
// listener's whole-request timeouts.
func TestIntakeUpgradeOutlivesDeadlines(t *testing.T) {
	c := newCaddy(t, func(w http.ResponseWriter, r *http.Request) {
		conn, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n" +
			ForwardedHeader + ": forged\r\n" + wire.ProtocolHeader + ": 7\r\n\r\n")
		brw.Flush()
		io.Copy(conn, brw.Reader) // echo
	})
	lg, _ := newLog()
	spies := make(chan *deadlineSpy, 1)
	srv := writerNode(t, newTestIntake(c, lg),
		func(w http.ResponseWriter) http.ResponseWriter {
			spy := &deadlineSpy{ResponseWriter: w}
			spies <- spy
			return spy
		},
		func(s *http.Server) { s.ReadTimeout, s.WriteTimeout = 200*time.Millisecond, 200*time.Millisecond })

	conn, err := net.DialTimeout("tcp", srv.Listener.Addr().String(), bound)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(bound))
	io.WriteString(conn, "GET "+Path+" HTTP/1.1\r\nHost: node-a\r\n"+
		ClientIPHeader+": 203.0.113.7\r\n"+HostHeader+": example.test\r\n"+URIHeader+": /live\r\n"+
		"Connection: Upgrade\r\nUpgrade: echo\r\n\r\n")
	br := bufio.NewReader(conn)
	res, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("the peer got %d, want 101", res.StatusCode)
	}
	checkMarks(t, "the 101", res.Header, true)

	start := time.Now()
	for _, at := range []time.Duration{0, 300 * time.Millisecond, 600 * time.Millisecond} {
		time.Sleep(time.Until(start.Add(at)))
		if _, err := io.WriteString(conn, "ping"); err != nil {
			t.Fatalf("write at %v: %v", at, err)
		}
		got := make([]byte, 4)
		if _, err := io.ReadFull(br, got); err != nil || string(got) != "ping" {
			t.Fatalf("read at %v: %q, %v", at, got, err)
		}
	}

	var spy *deadlineSpy
	select {
	case spy = <-spies:
	case <-time.After(bound):
		t.Fatal("the Intake was not reached")
	}
	spy.mu.Lock()
	events := slices.Clone(spy.events)
	spy.mu.Unlock()
	// The read deadline goes once the forward is accepted, and both go
	// again before the switch.
	if want := []string{"read cleared", "read cleared", "write cleared", "hijack"}; !slices.Equal(events, want) {
		t.Errorf("the peer's connection saw %q, want %q", events, want)
	}
}

// A forward's body is not held to the cluster
// listener's whole-request ReadTimeout.
func TestIntakeBodyOutlivesReadTimeout(t *testing.T) {
	c := newCaddy(t, nil)
	lg, _ := newLog()
	srv := writerNode(t, newTestIntake(c, lg), nil, func(s *http.Server) { s.ReadTimeout = 200 * time.Millisecond })

	pr, pw := io.Pipe()
	defer pr.Close()
	go func() {
		for i := range 4 {
			time.Sleep(200 * time.Millisecond)
			if _, err := io.WriteString(pw, "part"+strconv.Itoa(i)+";"); err != nil {
				return
			}
		}
		pw.Close()
	}()
	res, err := peerClient(t).Do(forwardRequest(t, srv, http.MethodPost, pr, goodForward))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		t.Fatalf("the peer got %d, want Caddy's 204", res.StatusCode)
	}
	if s := c.next(t); s.body != "part0;part1;part2;part3;" || s.bodyErr != nil {
		t.Errorf("Caddy got the body %q (%v), want all four parts", s.body, s.bodyErr)
	}
}

// An answer with a length streams only because the Intake flushes every
// write (FlushInterval -1).
func TestIntakeStreams(t *testing.T) {
	readA := make(chan struct{})
	var heldOut atomic.Bool
	c := newCaddy(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Length", "2")
		io.WriteString(w, "a")
		http.NewResponseController(w).Flush()
		select {
		case <-readA:
		case <-time.After(5 * time.Second):
			heldOut.Store(true)
		}
		io.WriteString(w, "b")
	})
	lg, _ := newLog()
	srv := writerNode(t, newTestIntake(c, lg), nil, nil)
	res, err := peerClient(t).Do(forwardRequest(t, srv, http.MethodGet, nil, goodForward))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	first := make([]byte, 1)
	if _, err := io.ReadFull(res.Body, first); err != nil {
		t.Fatal(err)
	}
	close(readA)
	rest, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(first) != "a" || string(rest) != "b" {
		t.Fatalf("the peer read %q then %q, want a then b", first, rest)
	}
	if heldOut.Load() {
		t.Fatal("the peer got a only after Caddy gave up waiting: the answer was not streamed")
	}
}

// An answer Caddy cut short is never finished as if it were whole.
func TestIntakeAbortsAShortAnswer(t *testing.T) {
	short := func(t *testing.T) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			conn, brw, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			brw.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 1000\r\nContent-Type: text/plain\r\n\r\n0123456789")
			brw.Flush()
			conn.Close()
		}
	}

	t.Run("behind a server", func(t *testing.T) {
		lg, _ := newLog()
		srv := writerNode(t, newTestIntake(newCaddy(t, short(t)), lg), nil, nil)
		res, err := peerClient(t).Do(forwardRequest(t, srv, http.MethodGet, nil, goodForward))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("the peer got %d, want Caddy's 200", res.StatusCode)
		}
		body, err := io.ReadAll(res.Body)
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("the peer read %d bytes and %v, want an unexpected EOF", len(body), err)
		}
	})

	// The proxy aborts by itself only under an http.Server.
	t.Run("called directly", func(t *testing.T) {
		lg, _ := newLog()
		rec := httptest.NewRecorder()
		p := serveWithin(t, newTestIntake(newCaddy(t, short(t)), lg), rec, directRequest(http.MethodGet, nil, goodForward))
		if p != http.ErrAbortHandler {
			t.Fatalf("ServeHTTP gave %v after %d of 1000 bytes, want a panic with http.ErrAbortHandler", p, rec.Body.Len())
		}
	})
}

// A protocol switch Caddy made to another protocol than the one asked for
// is not relayed, and Caddy's connection is let go.
func TestIntakeRefusesAnotherSwitch(t *testing.T) {
	released := make(chan struct{})
	c := newCaddy(t, func(w http.ResponseWriter, r *http.Request) {
		conn, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: other\r\n\r\n")
		brw.Flush()
		conn.SetReadDeadline(time.Now().Add(bound))
		io.Copy(io.Discard, brw.Reader)
		close(released)
	})
	lg, _ := newLog()
	r := directRequest(http.MethodGet, nil, goodForward)
	r.Header.Set("Connection", "Upgrade")
	r.Header.Set("Upgrade", "echo")
	rec := httptest.NewRecorder()
	start := time.Now()
	if p := serveWithin(t, newTestIntake(c, lg), rec, r); p != nil {
		t.Fatalf("ServeHTTP panicked: %v", p)
	}
	res := rec.Result()
	checkMarks(t, "the refusal", res.Header, false)
	if code := wireCode(res); res.StatusCode != http.StatusBadGateway || code != codeCaddyUnreachable {
		t.Errorf("got %d %s, want 502 %s", res.StatusCode, code, codeCaddyUnreachable)
	}
	select {
	case <-released:
		if time.Since(start) > bound/2 {
			t.Error("Caddy's connection was held until its read deadline, not closed")
		}
	case <-time.After(bound + time.Second):
		t.Fatal("Caddy's connection was never let go")
	}
}

// Once the proxy took the peer's connection over for a 101, nothing more is
// written to the ResponseWriter: it is not the Intake's any more.
func TestIntakeSwitchFailingAfterTheHijackWritesNothing(t *testing.T) {
	c := newCaddy(t, func(w http.ResponseWriter, r *http.Request) {
		conn, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
		brw.Flush()
		conn.SetReadDeadline(time.Now().Add(bound))
		io.Copy(io.Discard, brw.Reader)
	})
	lg, logs := newLog()
	peer, gone := net.Pipe()
	gone.Close() // the peer left: writing the 101 to it fails
	defer peer.Close()
	rec := &hijackRecorder{recorder: newRecorder(), conn: peer}
	r := directRequest(http.MethodGet, nil, goodForward)
	r.Header.Set("Connection", "Upgrade")
	r.Header.Set("Upgrade", "echo")
	if p := serveWithin(t, newTestIntake(c, lg), rec, r); p != nil {
		t.Fatalf("ServeHTTP panicked: %v", p)
	}
	if len(rec.codes) != 0 || rec.writes != 0 {
		t.Errorf("the hijacked ResponseWriter saw WriteHeader %v and %d writes, want none", rec.codes, rec.writes)
	}
	if out := logs.String(); !strings.Contains(out, "after it began") {
		t.Errorf("the log does not say the switch failed after it began: %q", out)
	}
}

// Nothing the visitor chose reaches a log line, at any level: not the
// forward's headers, not the address, not the method or an Upgrade value
// Go's proxy and transport would quote in their errors.
func TestIntakeLogsNothingTheVisitorChose(t *testing.T) {
	const marker = "visitormarker"
	marked := forwardHeaders{fw.ClientIP, marker + ".test", "/" + marker + "?q=" + marker}
	upgrade := func(v string) func(*http.Request) {
		return func(r *http.Request) {
			r.Header.Set("Connection", "Upgrade")
			r.Header.Set("Upgrade", v)
		}
	}
	rows := []struct {
		name   string
		writer bool
		dial   func(context.Context) (net.Conn, error) // nil dials the stand-in Caddy
		caddy  func(t *testing.T) http.HandlerFunc
		method string
		f      forwardHeaders
		tune   func(*http.Request)
	}{
		{name: "a malformed forward", writer: true, f: forwardHeaders{fw.ClientIP, marker + " x", marked.uri}},
		{name: "a forward to a node that is not the writer", f: marked},
		{name: "Caddy unreachable", writer: true, f: marked, dial: func(context.Context) (net.Conn, error) {
			return nil, errors.New("connect: connection refused")
		}},
		{name: "Caddy closing without an answer", writer: true, method: strings.ToUpper(marker), f: marked,
			caddy: func(t *testing.T) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) { hijackClose(t, w) }
			}},
		// Behind the cluster listener's http.Server neither can arrive, but
		// Go's transport quotes both in its error.
		{name: "a method the transport quotes", writer: true, f: marked,
			tune: func(r *http.Request) { r.Method = strings.ToUpper(marker) + "()" }},
		{name: "a header name the transport quotes", writer: true, f: marked,
			tune: func(r *http.Request) { r.Header[marker+" name"] = []string{"x"} }},
		{name: "an Upgrade value the proxy refuses", writer: true, f: marked, tune: upgrade(marker + "-\xe9")},
		{name: "an Upgrade value Caddy does not switch to", writer: true, f: marked, tune: upgrade(marker + "-proto"),
			caddy: func(t *testing.T) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					conn, brw, err := http.NewResponseController(w).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					defer conn.Close()
					brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
					brw.Flush()
					conn.SetReadDeadline(time.Now().Add(bound))
					io.Copy(io.Discard, brw.Reader)
				}
			}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			var h http.HandlerFunc
			if row.caddy != nil {
				h = row.caddy(t)
			}
			c := newCaddy(t, h)
			dial := c.dial
			if row.dial != nil {
				dial = row.dial
			}
			lg, logs := newDebugLog()
			in := NewIntake(IntakeOptions{Dial: dial, Port: intakePort, Token: peerToken, Writer: func() bool { return row.writer }, Logger: lg})
			method := row.method
			if method == "" {
				method = http.MethodGet
			}
			r := directRequest(method, nil, row.f)
			r.Header.Set("Cookie", "sitebin_session="+marker)
			if row.tune != nil {
				row.tune(r)
			}
			rec := httptest.NewRecorder()
			if p := serveWithin(t, in, rec, r); p != nil {
				t.Fatalf("ServeHTTP panicked: %v", p)
			}
			if rec.Code < 400 {
				t.Fatalf("got %d, want a refusal", rec.Code)
			}
			out := logs.String()
			if out == "" {
				t.Fatal("nothing was logged")
			}
			for _, leak := range []string{marker, fw.ClientIP} {
				if strings.Contains(strings.ToLower(out), leak) {
					t.Errorf("the log carries %q: %q", leak, out)
				}
			}
		})
	}
}
