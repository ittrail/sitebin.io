//go:build ee

package forward

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/wire"
	"github.com/ittrail/sitebin.io/internal/caddygen"
	"github.com/ittrail/sitebin.io/internal/ext"
)

// fw is what the follower knows of the visitor's request: never the address
// the request itself came from (198.51.100.9 in these tests).
var fw = ext.Forwarded{ClientIP: "203.0.113.7", Host: "example.test", URI: "/_sitebin/forms/contact?token=secret"}

// removedFromRequest is every header the Global Constraints have the
// Forwarder remove, forged by the client. The three it sets itself are
// among them: a forged copy must be replaced, never kept beside.
var removedFromRequest = []string{
	"X-Forwarded-For", "X-Forwarded-Proto", "X-Forwarded-Host", "X-Forwarded-Prefix",
	"X-Forwarded-Method", "X-Forwarded-Uri", "Forwarded", "X-Real-Ip",
	"X-Sitebin-Upstream", "X-Sitebin-Site", "X-Sitebin-Strip", "X-Sitebin-Mount",
	"X-Sitebin-Cache", "X-Sitebin-NotFound", "X-Sitebin-Type", "X-Sitebin-Canonical", "X-Sitebin-View", "X-Sitebin-Peer",
	"X-Sitebin-Client-IP",
	"Sitebin-Forwarded", "Sitebin-Cluster-Protocol", "Sitebin-Forward-Host",
	"Sitebin-Forward-URI", "Sitebin-Anything",
}

// neverAnswered is every header no visitor may get from the writer.
var neverAnswered = []string{"Alt-Svc", "Strict-Transport-Security", ForwardedHeader, wire.ProtocolHeader}

// lockedBuffer is a log sink the proxy's goroutines may write to.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func newLog() (*slog.Logger, *lockedBuffer) {
	b := &lockedBuffer{}
	return slog.New(slog.NewTextHandler(b, nil)), b
}

// intake plays the writer's intake: an httptest.Server running h.
func intake(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

// caller is a Caller over an httptest.Server: it readdresses each request to
// the server, as the node's caller does to the writer of the moment, and
// sends it with a client that follows no redirect.
type caller struct {
	base *url.URL
	cli  *http.Client
	err  error // answered instead of sending, when set

	mu   sync.Mutex
	urls []string // the URL of every request it was handed
}

func newCaller(t *testing.T, srv *httptest.Server) *caller {
	t.Helper()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	tr := &http.Transport{}
	t.Cleanup(tr.CloseIdleConnections)
	return &caller{base: u, cli: &http.Client{
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (c *caller) DoWriter(req *http.Request) (*http.Response, error) {
	c.mu.Lock()
	c.urls = append(c.urls, req.URL.String())
	c.mu.Unlock()
	if c.err != nil {
		return nil, c.err
	}
	req.URL.Scheme, req.URL.Host = c.base.Scheme, c.base.Host
	req.Host = c.base.Host
	return c.cli.Do(req)
}

// front runs Forward behind a server, as the core's gate does: a forward
// that wrote nothing is the gate's 503. wrap, when set, wraps the writer the
// Forwarder gets; tune, when set, configures the server before it starts.
func front(t *testing.T, f *Forwarder, wrap func(http.ResponseWriter) http.ResponseWriter, tune func(*http.Server)) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fwd := w
		if wrap != nil {
			fwd = wrap(w)
		}
		if err := f.Forward(fwd, r, fw); err != nil {
			w.Header().Set("Retry-After", "30")
			http.Error(w, "gate", http.StatusServiceUnavailable)
		}
	}))
	if tune != nil {
		tune(srv.Config)
	}
	srv.Start()
	t.Cleanup(srv.Close)
	return srv
}

// recorder is a ResponseWriter that records every WriteHeader, with the
// header as it stood then, and every Write.
type recorder struct {
	mu      sync.Mutex
	header  http.Header
	codes   []int
	headers []http.Header
	body    bytes.Buffer
	writes  int
}

func newRecorder() *recorder { return &recorder{header: http.Header{}} }

func (r *recorder) Header() http.Header { return r.header }

func (r *recorder) WriteHeader(code int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.codes = append(r.codes, code)
	r.headers = append(r.headers, r.header.Clone())
}

func (r *recorder) Write(b []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.writes++
	return r.body.Write(b)
}

// visitorRequest is a request as the core hands it to Forward, from the
// visitor's own address.
func visitorRequest(method, target string, body io.Reader) *http.Request {
	r := httptest.NewRequest(method, target, body)
	r.RemoteAddr = "198.51.100.9:4711"
	return r
}

// bound is how long any one exchange of these tests may take: a hang fails
// the test in seconds, never at the suite's timeout.
const bound = 10 * time.Second

// newDebugLog is newLog at Debug, so that a check of what the log never
// says covers every line Forward writes.
func newDebugLog() (*slog.Logger, *lockedBuffer) {
	b := &lockedBuffer{}
	return slog.New(slog.NewTextHandler(b, &slog.HandlerOptions{Level: slog.LevelDebug})), b
}

// boundedClient is srv's client with a deadline on every exchange.
func boundedClient(srv *httptest.Server) *http.Client {
	c := *srv.Client()
	c.Timeout = bound
	return &c
}

// forwardWithin runs f.Forward(w, r, fw), and fails the test when it has not
// returned within bound. A panic comes back as panicked.
func forwardWithin(t *testing.T, f *Forwarder, w http.ResponseWriter, r *http.Request) (panicked any, err error) {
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
		res.err = f.Forward(w, r, fw)
	}()
	select {
	case res := <-done:
		return res.p, res.err
	case <-time.After(bound):
		t.Fatalf("Forward did not return within %v", bound)
		return nil, nil
	}
}

func TestForwarderRequestShape(t *testing.T) {
	type seen struct {
		method, path, query, body string
		header                    http.Header
	}
	got := make(chan seen, 1)
	in := intake(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- seen{r.Method, r.URL.Path, r.URL.RawQuery, string(b), r.Header.Clone()}
		w.Header().Set(ForwardedHeader, "1")
		w.WriteHeader(http.StatusNoContent)
	})
	c := newCaller(t, in)
	log, _ := newLog()
	f := NewForwarder(c, log)

	r := visitorRequest(http.MethodPost, "http://example.test/_sitebin/forms/contact?token=secret", strings.NewReader("name=Ada&msg=hello"))
	for _, h := range removedFromRequest {
		r.Header.Set(h, "198.51.100.9")
	}
	// A spelling no server would canonicalise still counts as the header.
	r.Header["sitebin-lowercase"] = []string{"forged"}
	r.Header["x-sitebin-site"] = []string{"forged"}
	kept := map[string]string{
		"X-Sitebin-Session": "1",
		"X-Sitebin-Ui":      "1",
		"Cookie":            "sitebin_session=abc; other=1",
		"Authorization":     "Bearer sbp_example",
		"Content-Type":      "application/x-www-form-urlencoded",
		"User-Agent":        "visitor-agent/1.0",
		"Accept-Language":   "de-AT",
		"X-Custom":          "kept",
	}
	for k, v := range kept {
		r.Header.Set(k, v)
	}

	rec := newRecorder()
	if p, err := forwardWithin(t, f, rec, r); p != nil || err != nil {
		t.Fatalf("Forward: %v (panic %v)", err, p)
	}
	if len(rec.codes) != 1 || rec.codes[0] != http.StatusNoContent {
		t.Fatalf("visitor got %v, want the writer's 204", rec.codes)
	}

	var s seen
	select {
	case s = <-got:
	case <-time.After(bound):
		t.Fatal("the intake saw no request")
	}
	if s.method != http.MethodPost || s.path != Path || s.query != "" {
		t.Errorf("intake got %s %s?%s, want POST %s with no query", s.method, s.path, s.query, Path)
	}
	if s.body != "name=Ada&msg=hello" {
		t.Errorf("intake got body %q", s.body)
	}
	if want := "https://writer.invalid" + Path; len(c.urls) != 1 || c.urls[0] != want {
		t.Errorf("Caller handed %v, want [%s]", c.urls, want)
	}
	set := map[string]string{}
	for k, v := range map[string]string{ClientIPHeader: fw.ClientIP, HostHeader: fw.Host, URIHeader: fw.URI} {
		set[http.CanonicalHeaderKey(k)] = v
	}
	for _, h := range removedFromRequest {
		vals := s.header.Values(h)
		if want, ok := set[http.CanonicalHeaderKey(h)]; ok {
			if len(vals) != 1 || vals[0] != want {
				t.Errorf("%s = %q, want exactly [%q]", h, vals, want)
			}
			continue
		}
		if len(vals) != 0 {
			t.Errorf("%s reached the writer: %q", h, vals)
		}
	}
	for _, h := range []string{"Sitebin-Lowercase", "X-Sitebin-Site"} {
		if vals := s.header.Values(h); len(vals) != 0 {
			t.Errorf("%s (written in lower case) reached the writer: %q", h, vals)
		}
	}
	for k, v := range kept {
		if vals := s.header.Values(k); len(vals) != 1 || vals[0] != v {
			t.Errorf("%s = %q, want [%q]", k, vals, v)
		}
	}
	for k, vals := range s.header {
		for _, v := range vals {
			if strings.Contains(v, "198.51.100.9") {
				t.Errorf("the client's own address reached the writer in %s: %q", k, v)
			}
		}
	}
}

// Every header caddygen's content routes remove from a client's request
// before the gate, a forward removes too (doc.go: no header Caddy and authz
// exchange reaches the writer from a visitor). The list is the one the
// generator writes into the Caddyfile, so a header added there fails here
// until strippedFromRequest removes it as well.
func TestForwarderStripsWhatCaddyStripsBeforeTheGate(t *testing.T) {
	gate := caddygen.StrippedBeforeGate()
	if len(gate) == 0 {
		t.Fatal("caddygen strips nothing before the gate")
	}
	got := make(chan http.Header, 1)
	in := intake(t, func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Clone()
		w.Header().Set(ForwardedHeader, "1")
		w.WriteHeader(http.StatusNoContent)
	})
	log, _ := newLog()
	f := NewForwarder(newCaller(t, in), log)
	r := visitorRequest(http.MethodGet, "http://example.test/", nil)
	for _, h := range gate {
		r.Header.Set(h, "forged")
	}
	if p, err := forwardWithin(t, f, newRecorder(), r); p != nil || err != nil {
		t.Fatalf("Forward: %v (panic %v)", err, p)
	}
	var seen http.Header
	select {
	case seen = <-got:
	case <-time.After(bound):
		t.Fatal("the intake saw no request")
	}
	for _, h := range gate {
		if vals := seen.Values(h); len(vals) != 0 {
			t.Errorf("%s, which Caddy strips before the gate, reached the writer: %q", h, vals)
		}
	}
}

func TestForwarderRelaysAnswer(t *testing.T) {
	in := intake(t, func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set(ForwardedHeader, "1")
		h.Set(wire.ProtocolHeader, "1")
		h.Set("Alt-Svc", `h3=":443"; ma=2592000`)
		h.Set("Strict-Transport-Security", "max-age=31536000")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Content-Security-Policy", "default-src 'self'")
		h.Set("Referrer-Policy", "no-referrer")
		h.Add("Set-Cookie", "a=1; Path=/")
		h.Add("Set-Cookie", "b=2; Path=/")
		h.Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusTeapot)
		io.WriteString(w, "short and stout")
	})
	log, _ := newLog()
	srv := front(t, NewForwarder(newCaller(t, in), log), nil, nil)

	resp, err := boundedClient(srv).Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusTeapot || string(body) != "short and stout" {
		t.Fatalf("visitor got %d %q, want 418 %q", resp.StatusCode, body, "short and stout")
	}
	if got := resp.Header.Values("Set-Cookie"); !slices.Equal(got, []string{"a=1; Path=/", "b=2; Path=/"}) {
		t.Errorf("Set-Cookie = %q, want both", got)
	}
	for _, h := range neverAnswered {
		if vals := resp.Header.Values(h); len(vals) != 0 {
			t.Errorf("%s reached the visitor: %q", h, vals)
		}
	}
	for _, h := range []string{"X-Content-Type-Options", "Content-Security-Policy", "Referrer-Policy"} {
		if vals := resp.Header.Values(h); len(vals) != 1 {
			t.Errorf("%s reached the visitor %d times (%q), want exactly once", h, len(vals), vals)
		}
	}
}

func TestForwarderUnreachable(t *testing.T) {
	in := intake(t, func(w http.ResponseWriter, r *http.Request) { t.Error("the intake was reached") })
	c := newCaller(t, in)
	c.err = errors.New("dial tcp: connection refused")
	log, logs := newLog()
	f := NewForwarder(c, log)

	r := visitorRequest(http.MethodGet, "http://example.test/_sitebin/forms/contact?token=secret", nil)
	r.Header.Set("Cookie", "sitebin_session=abc")
	rec := newRecorder()
	_, err := forwardWithin(t, f, rec, r)
	if !errors.Is(err, ext.ErrWriterUnreachable) {
		t.Fatalf("Forward = %v, want ErrWriterUnreachable", err)
	}
	if len(rec.codes) != 0 || rec.writes != 0 {
		t.Fatalf("the ResponseWriter saw WriteHeader %v and %d writes, want none", rec.codes, rec.writes)
	}
	out := logs.String()
	if !strings.Contains(out, "connection refused") {
		t.Errorf("the log does not carry the error: %q", out)
	}
	for _, leak := range []string{"198.51.100.9", fw.ClientIP, "secret", "sitebin_session", "example.test"} {
		if strings.Contains(out, leak) {
			t.Errorf("the log carries %q: %q", leak, out)
		}
	}
}

func TestForwarderNotForwardedAnswer(t *testing.T) {
	rows := []struct {
		name    string
		upgrade bool
		answer  http.HandlerFunc
		logged  string
	}{
		{"the writer is not ready", false, func(w http.ResponseWriter, r *http.Request) {
			wire.WriteError(w, http.StatusServiceUnavailable, codeNotReady, "the writer is not ready")
		}, codeNotReady},
		{"an answer without the mark", false, func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "hello from elsewhere")
		}, "HTTP_200"},
		{"a protocol switch without the mark", true, func(w http.ResponseWriter, r *http.Request) {
			conn, brw, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
			brw.Flush()
			io.Copy(io.Discard, conn) // held open until the follower lets go
		}, "switch"},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			in := intake(t, row.answer)
			log, logs := newLog()
			f := NewForwarder(newCaller(t, in), log)
			r := visitorRequest(http.MethodGet, "http://example.test/live", nil)
			if row.upgrade {
				r.Header.Set("Connection", "Upgrade")
				r.Header.Set("Upgrade", "echo")
			}
			rec := newRecorder()
			done := make(chan error, 1)
			go func() { done <- f.Forward(rec, r, fw) }()
			select {
			case err := <-done:
				if !errors.Is(err, ext.ErrWriterUnreachable) {
					t.Fatalf("Forward = %v, want ErrWriterUnreachable", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("Forward did not return")
			}
			if len(rec.codes) != 0 || rec.writes != 0 {
				t.Fatalf("the ResponseWriter saw WriteHeader %v and %d writes, want none", rec.codes, rec.writes)
			}
			if out := logs.String(); !strings.Contains(out, row.logged) {
				t.Errorf("the log does not say %q: %q", row.logged, out)
			}
		})
	}
}

// An informational answer the writer relayed is not the answer: when the
// writer drops after it, the gate's 503 may still follow. The 1xx reaches the
// visitor without the headers no answer may carry.
func TestForwarderUnreachableAfterInformational(t *testing.T) {
	in := intake(t, func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Link", "</style.css>; rel=preload; as=style")
		for _, s := range neverAnswered {
			h.Set(s, "1")
		}
		w.WriteHeader(http.StatusEarlyHints)
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		conn.Close()
	})
	log, _ := newLog()
	f := NewForwarder(newCaller(t, in), log)
	rec := newRecorder()
	_, err := forwardWithin(t, f, rec, visitorRequest(http.MethodGet, "http://example.test/", nil))
	if !errors.Is(err, ext.ErrWriterUnreachable) {
		t.Fatalf("Forward = %v, want ErrWriterUnreachable", err)
	}
	if !slices.Equal(rec.codes, []int{http.StatusEarlyHints}) || rec.writes != 0 {
		t.Fatalf("the ResponseWriter saw WriteHeader %v and %d writes, want only the 103", rec.codes, rec.writes)
	}
	h := rec.headers[0]
	if h.Get("Link") == "" {
		t.Errorf("the 103 lost its Link header: %v", h)
	}
	for _, s := range neverAnswered {
		if vals := h.Values(s); len(vals) != 0 {
			t.Errorf("%s reached the visitor on the 103: %q", s, vals)
		}
	}
}

// A chunked answer streams by the proxy's own rule; one with a length only
// because the Forwarder flushes every write (FlushInterval -1).
func TestForwarderStreams(t *testing.T) {
	for _, row := range []struct {
		name   string
		length bool
	}{{"chunked", false}, {"with a Content-Length", true}} {
		t.Run(row.name, func(t *testing.T) {
			readA := make(chan struct{})
			var heldOut atomic.Bool
			in := intake(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(ForwardedHeader, "1")
				w.Header().Set("Content-Type", "text/plain")
				if row.length {
					w.Header().Set("Content-Length", "2")
				}
				io.WriteString(w, "a")
				http.NewResponseController(w).Flush()
				select {
				case <-readA:
				case <-time.After(5 * time.Second):
					heldOut.Store(true)
				}
				io.WriteString(w, "b")
			})
			log, _ := newLog()
			srv := front(t, NewForwarder(newCaller(t, in), log), nil, nil)

			resp, err := boundedClient(srv).Get(srv.URL + "/")
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			first := make([]byte, 1)
			if _, err := io.ReadFull(resp.Body, first); err != nil {
				t.Fatal(err)
			}
			close(readA)
			rest, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if string(first) != "a" || string(rest) != "b" {
				t.Fatalf("visitor read %q then %q, want a then b", first, rest)
			}
			if heldOut.Load() {
				t.Fatal("the visitor got a only after the writer gave up waiting: the answer was not streamed")
			}
		})
	}
}

// EndStreams ends the answers that have no end of their own, and only them:
// a browser's EventSource, an MCP client's listening requests, a switched
// connection, open now or begun later. An event stream that is the answer to
// something (an MCP tool's, a chat completion) and a download go on. What is
// ended breaks off, so that no client takes a part for the whole, and each
// is in one line of the log.
func TestForwarderEndStreams(t *testing.T) {
	const (
		first = "data: 1\n\n"
		rest  = "data: 2\n\n"
	)
	large := strings.Repeat("data: 0123456789\n\n", 100_000)
	finish := make(chan struct{})
	in := intake(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(ForwardedHeader, "1")
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		switch r.Header.Get("X-Kind") {
		case "endless":
			io.WriteString(w, first)
			http.NewResponseController(w).Flush()
			<-r.Context().Done()
		case "socket":
			conn, brw, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n" + ForwardedHeader + ": 1\r\n\r\n")
			brw.Flush()
			io.Copy(conn, brw.Reader)
		case "large":
			io.WriteString(w, large)
		case "download":
			w.Header().Set("Content-Type", "application/zip")
			fallthrough
		default:
			io.WriteString(w, first)
			http.NewResponseController(w).Flush()
			<-finish
			io.WriteString(w, rest)
		}
	})
	log, logs := newLog()
	f := NewForwarder(newCaller(t, in), log)
	srv := front(t, f, nil, nil)
	ask := func(method, kind string, header ...string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Kind", kind)
		for i := 0; i < len(header); i += 2 {
			req.Header.Set(header[i], header[i+1])
		}
		resp, err := boundedClient(srv).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp
	}
	begun := func(resp *http.Response) *http.Response {
		t.Helper()
		b := make([]byte, len(first))
		if _, err := io.ReadFull(resp.Body, b); err != nil || string(b) != first {
			t.Fatalf("the answer began with %q, %v", b, err)
		}
		return resp
	}

	const listen = "subscriptions/listen"
	endless := map[string]*http.Response{
		"an EventSource":             begun(ask(http.MethodGet, "endless", "Accept", "text/event-stream")),
		"an MCP client's GET":        begun(ask(http.MethodGet, "endless", "Accept", "application/json, text/event-stream;q=0.9")),
		"an MCP client that listens": begun(ask(http.MethodPost, "endless", "Accept", "application/json, text/event-stream", "Mcp-Method", listen)),
	}
	finite := map[string]*http.Response{
		"an MCP tool's answer": begun(ask(http.MethodPost, "answer", "Accept", "application/json, text/event-stream", "Mcp-Method", "tools/call")),
		"a chat completion":    begun(ask(http.MethodPost, "answer", "Accept", "text/event-stream")),
		"a script's GET":       begun(ask(http.MethodGet, "answer", "Accept", "*/*")),
		"a download":           begun(ask(http.MethodGet, "download", "Accept", "text/event-stream")),
	}
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(bound))
	io.WriteString(conn, "GET /live HTTP/1.1\r\nHost: example.test\r\nX-Kind: socket\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
	br := bufio.NewReader(conn)
	if resp, err := http.ReadResponse(br, nil); err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("the switch answered %v, %v", resp, err)
	}

	f.EndStreams()
	for what, resp := range endless {
		if got, err := io.ReadAll(resp.Body); err == nil || errors.Is(err, context.DeadlineExceeded) || len(got) != 0 {
			t.Errorf("%s went on with %q and ended with %v; want it broken off", what, got, err)
		}
	}
	if _, err := br.ReadByte(); err == nil {
		t.Error("the switched connection still carries bytes")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Error("the switched connection is still open")
	}
	lines := func() []string { return strings.Split(strings.TrimSpace(logs.String()), "\n") }
	if l := lines(); len(l) != 1 || !strings.Contains(l[0], "event_streams=3") || !strings.Contains(l[0], "switched=1") {
		t.Errorf("ending the streams logged\n%s\nwant one line that counts them", logs)
	}

	// Later ones: an answer still comes whole, and a stream is broken off as
	// it begins, with a line of its own.
	if got, err := io.ReadAll(ask(http.MethodPost, "large", "Accept", "application/json, text/event-stream").Body); err != nil || string(got) != large {
		t.Errorf("an answer that began later: %d of %d bytes, %v", len(got), len(large), err)
	}
	if _, err := io.ReadAll(ask(http.MethodGet, "endless", "Accept", "text/event-stream").Body); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("an EventSource that began later ended with %v; want it broken off", err)
	}
	if l := lines(); len(l) != 2 || !strings.Contains(l[1], "event_streams=1") {
		t.Errorf("a stream ended later: the log is\n%s\nwant one more line", logs)
	}
	close(finish)
	for what, resp := range finite {
		if got, err := io.ReadAll(resp.Body); err != nil || string(got) != rest {
			t.Errorf("%s went on with %q, %v; want its last bytes", what, got, err)
		}
	}
	if n := len(f.streams.alive); n != 0 {
		t.Errorf("%d streams are kept after they ended", n)
	}
	if strings.Contains(logs.String(), "level=WARN") {
		t.Errorf("ending the streams logged a failure:\n%s", logs)
	}
}

// Informational answers the writer relays before its answer (a 100 Continue
// on every upload that asks for one) reach the visitor, and so does the
// answer after them: none carries the headers no answer may carry.
func TestForwarderRelaysContinueThenTheAnswer(t *testing.T) {
	in := intake(t, func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		for _, s := range neverAnswered {
			h.Set(s, "1") // the mark included: the final answer is the intake's
		}
		h.Set("X-Kept", "kept")
		w.WriteHeader(http.StatusContinue)
		h.Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, "the answer")
	})
	log, _ := newLog()
	srv := front(t, NewForwarder(newCaller(t, in), log), nil, nil)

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
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(context.Background(), trace), http.MethodGet, srv.URL+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := boundedClient(srv).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || string(body) != "the answer" {
		t.Fatalf("visitor got %d %q, want the writer's 200 %q", resp.StatusCode, body, "the answer")
	}
	if resp.Header.Get("X-Kept") != "kept" {
		t.Errorf("the answer lost X-Kept: %v", resp.Header)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(codes, []int{http.StatusContinue}) {
		t.Fatalf("visitor got informational answers %v, want the writer's 100", codes)
	}
	for _, s := range neverAnswered {
		if vals := infos[0].Values(s); len(vals) != 0 {
			t.Errorf("%s reached the visitor on the 100: %q", s, vals)
		}
		if vals := resp.Header.Values(s); len(vals) != 0 {
			t.Errorf("%s reached the visitor on the answer: %q", s, vals)
		}
	}
}

// deadlineSpy records the deadline changes and the hijack that reach the
// visitor's connection through it, in order.
type deadlineSpy struct {
	http.ResponseWriter
	mu     sync.Mutex
	events []string
}

func (s *deadlineSpy) record(e string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, e)
}

func (s *deadlineSpy) SetReadDeadline(t time.Time) error {
	s.record("read " + map[bool]string{true: "cleared", false: "set"}[t.IsZero()])
	return http.NewResponseController(s.ResponseWriter).SetReadDeadline(t)
}

func (s *deadlineSpy) SetWriteDeadline(t time.Time) error {
	s.record("write " + map[bool]string{true: "cleared", false: "set"}[t.IsZero()])
	return http.NewResponseController(s.ResponseWriter).SetWriteDeadline(t)
}

func (s *deadlineSpy) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	s.record("hijack")
	return http.NewResponseController(s.ResponseWriter).Hijack()
}

func (s *deadlineSpy) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// An upgraded connection outlives the
// listener's whole-request timeouts.
func TestForwarderUpgradeOutlivesDeadlines(t *testing.T) {
	in := intake(t, func(w http.ResponseWriter, r *http.Request) {
		conn, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n" +
			ForwardedHeader + ": 1\r\n" + wire.ProtocolHeader + ": 1\r\nStrict-Transport-Security: max-age=1\r\n\r\n")
		brw.Flush()
		io.Copy(conn, brw.Reader) // echo
	})
	log, _ := newLog()
	spies := make(chan *deadlineSpy, 1)
	srv := front(t, NewForwarder(newCaller(t, in), log),
		func(w http.ResponseWriter) http.ResponseWriter {
			spy := &deadlineSpy{ResponseWriter: w}
			spies <- spy
			return spy
		},
		func(s *http.Server) { s.ReadTimeout, s.WriteTimeout = 200*time.Millisecond, 200*time.Millisecond })

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	io.WriteString(conn, "GET /live HTTP/1.1\r\nHost: example.test\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("visitor got %d, want 101", resp.StatusCode)
	}
	for _, h := range neverAnswered {
		if vals := resp.Header.Values(h); len(vals) != 0 {
			t.Errorf("%s reached the visitor on the 101: %q", h, vals)
		}
	}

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

	spy := <-spies
	spy.mu.Lock()
	events := slices.Clone(spy.events)
	spy.mu.Unlock()
	if want := []string{"read cleared", "write cleared", "hijack"}; !slices.Equal(events, want) {
		t.Errorf("the visitor's connection saw %q, want %q: the deadlines lifted before the switch", events, want)
	}
}

// hijackRecorder is a recorder whose connection can be taken over: conn.
type hijackRecorder struct {
	*recorder
	conn net.Conn
}

func (h *hijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return h.conn, bufio.NewReadWriter(bufio.NewReader(h.conn), bufio.NewWriter(h.conn)), nil
}

// Once the proxy took the visitor's connection over for a 101, a failure is
// no longer the writer not answering: w is not the caller's any more.
func TestForwarderSwitchFailingAfterTheHijackAborts(t *testing.T) {
	in := intake(t, func(w http.ResponseWriter, r *http.Request) {
		conn, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n" + ForwardedHeader + ": 1\r\n\r\n")
		brw.Flush()
		io.Copy(io.Discard, conn)
	})
	log, logs := newLog()
	f := NewForwarder(newCaller(t, in), log)
	visitor, gone := net.Pipe()
	gone.Close() // the visitor left: writing the 101 to it fails
	defer visitor.Close()
	rec := &hijackRecorder{recorder: newRecorder(), conn: visitor}
	r := visitorRequest(http.MethodGet, "http://example.test/live", nil)
	r.Header.Set("Connection", "Upgrade")
	r.Header.Set("Upgrade", "echo")

	p, err := forwardWithin(t, f, rec, r)
	if p == nil {
		t.Fatalf("Forward returned %v after the hijack, want an abort", err)
	}
	if p != http.ErrAbortHandler {
		t.Fatalf("Forward panicked with %v, want http.ErrAbortHandler", p)
	}
	if !strings.Contains(logs.String(), "closed pipe") {
		t.Errorf("the log does not carry the error: %q", logs.String())
	}
}

// A protocol switch the writer made to another protocol than the one asked
// for is not relayed, and the writer's connection is let go at once:
// Go's proxy closes it on no path of its own.
func TestForwarderLetsGoOfARefusedSwitch(t *testing.T) {
	released := make(chan struct{})
	in := intake(t, func(w http.ResponseWriter, r *http.Request) {
		conn, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: other\r\n" + ForwardedHeader + ": 1\r\n\r\n")
		brw.Flush()
		conn.SetReadDeadline(time.Now().Add(bound))
		io.Copy(io.Discard, brw.Reader)
		close(released)
	})
	log, _ := newLog()
	f := NewForwarder(newCaller(t, in), log)
	r := visitorRequest(http.MethodGet, "http://example.test/live", nil)
	r.Header.Set("Connection", "Upgrade")
	r.Header.Set("Upgrade", "echo")
	rec := newRecorder()
	start := time.Now()
	if _, err := forwardWithin(t, f, rec, r); !errors.Is(err, ext.ErrWriterUnreachable) {
		t.Fatalf("Forward = %v, want ErrWriterUnreachable", err)
	}
	if len(rec.codes) != 0 || rec.writes != 0 {
		t.Fatalf("the ResponseWriter saw WriteHeader %v and %d writes, want none", rec.codes, rec.writes)
	}
	select {
	case <-released:
		if time.Since(start) > bound/2 {
			t.Error("the writer's connection was held until its read deadline, not closed")
		}
	case <-time.After(bound + time.Second):
		t.Fatal("the writer's connection was never let go")
	}
}

// A body cut short by the writer is never a clean short body.
func TestForwarderAbortMidBody(t *testing.T) {
	short := func(w http.ResponseWriter, r *http.Request) {
		conn, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		brw.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 1000\r\nContent-Type: text/plain\r\n" + ForwardedHeader + ": 1\r\n\r\n0123456789")
		brw.Flush()
		conn.Close()
	}

	t.Run("behind a server", func(t *testing.T) {
		log, _ := newLog()
		srv := front(t, NewForwarder(newCaller(t, intake(t, short)), log), nil, nil)
		resp, err := boundedClient(srv).Get(srv.URL + "/big")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("visitor got %d, want the writer's 200", resp.StatusCode)
		}
		body, err := io.ReadAll(resp.Body)
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("visitor read %d bytes and %v, want an unexpected EOF", len(body), err)
		}
	})

	// The proxy aborts by itself only under an http.Server; Forward must
	// abort whoever runs it.
	t.Run("called directly", func(t *testing.T) {
		log, _ := newLog()
		f := NewForwarder(newCaller(t, intake(t, short)), log)
		rec := newRecorder()
		p, err := forwardWithin(t, f, rec, visitorRequest(http.MethodGet, "http://example.test/big", nil))
		if p == nil {
			t.Fatalf("Forward returned %v after %d of 1000 bytes, want an abort", err, rec.body.Len())
		}
		if p != http.ErrAbortHandler {
			t.Fatalf("Forward panicked with %v, want http.ErrAbortHandler", p)
		}
	})
}

// failingWriter is a recorder whose every Write fails: the visitor left.
type failingWriter struct{ *recorder }

func (w failingWriter) Write([]byte) (int, error) { return 0, errors.New("the visitor left") }

// The whole answer can arrive with its last read, so a write of those last
// bytes that fails must abort too, whoever runs Forward.
func TestForwarderAbortsWhenTheLastWriteFails(t *testing.T) {
	in := intake(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(ForwardedHeader, "1")
		w.Header().Set("Content-Length", "10")
		io.WriteString(w, "0123456789")
	})
	log, _ := newLog()
	f := NewForwarder(newCaller(t, in), log)
	p, err := forwardWithin(t, f, failingWriter{newRecorder()}, visitorRequest(http.MethodGet, "http://example.test/", nil))
	if p == nil {
		t.Fatalf("Forward returned %v after its write failed, want an abort", err)
	}
	if p != http.ErrAbortHandler {
		t.Fatalf("Forward panicked with %v, want http.ErrAbortHandler", p)
	}
}

// Nothing the visitor chose reaches a log line, at any level: Go's proxy puts
// the visitor's Upgrade value in its own errors, and the client's errors the
// visitor's method.
func TestForwarderLogsNothingTheVisitorChose(t *testing.T) {
	const marker = "visitormarker"
	rows := []struct {
		name    string
		method  string
		upgrade string
		answer  http.HandlerFunc
	}{
		{"an Upgrade value the proxy refuses", http.MethodGet, marker + "-ééé", func(w http.ResponseWriter, r *http.Request) {
			t.Error("the intake was reached")
		}},
		{"an Upgrade value the writer does not switch to", http.MethodGet, marker + "-proto", func(w http.ResponseWriter, r *http.Request) {
			conn, brw, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n" + ForwardedHeader + ": 1\r\n\r\n")
			brw.Flush()
			io.Copy(io.Discard, conn)
		}},
		{"a method in the round trip's error", strings.ToUpper(marker), "", func(w http.ResponseWriter, r *http.Request) {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			conn.Close() // no answer at all
		}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			log, logs := newDebugLog()
			f := NewForwarder(newCaller(t, intake(t, row.answer)), log)
			r := visitorRequest(row.method, "http://example.test/live", nil)
			if row.upgrade != "" {
				r.Header.Set("Connection", "Upgrade")
				r.Header.Set("Upgrade", row.upgrade)
			}
			rec := newRecorder()
			if _, err := forwardWithin(t, f, rec, r); !errors.Is(err, ext.ErrWriterUnreachable) {
				t.Fatalf("Forward = %v, want ErrWriterUnreachable", err)
			}
			out := logs.String()
			if out == "" {
				t.Fatal("nothing was logged")
			}
			if strings.Contains(strings.ToLower(out), marker) {
				t.Errorf("the log carries what the visitor chose: %q", out)
			}
		})
	}
}

// A visitor who left before the writer answered is not the writer's failure:
// Debug, where a writer that did not answer stays Warn.
func TestForwarderVisitorWhoLeftIsNotTheWritersFailure(t *testing.T) {
	t.Run("the visitor left", func(t *testing.T) {
		arrived := make(chan struct{})
		in := intake(t, func(w http.ResponseWriter, r *http.Request) {
			close(arrived)
			select {
			case <-r.Context().Done():
			case <-time.After(bound):
			}
		})
		log, logs := newDebugLog()
		f := NewForwarder(newCaller(t, in), log)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			<-arrived
			cancel()
		}()
		r := visitorRequest(http.MethodGet, "http://example.test/", nil).WithContext(ctx)
		if _, err := forwardWithin(t, f, newRecorder(), r); !errors.Is(err, ext.ErrWriterUnreachable) {
			t.Fatalf("Forward = %v, want ErrWriterUnreachable", err)
		}
		out := logs.String()
		if !strings.Contains(out, "level=DEBUG") || strings.Contains(out, "level=WARN") {
			t.Errorf("a visitor who left is logged %q, want one Debug line and no Warn", out)
		}
	})

	t.Run("the writer did not answer", func(t *testing.T) {
		c := newCaller(t, intake(t, func(w http.ResponseWriter, r *http.Request) { t.Error("the intake was reached") }))
		c.err = errors.New("dial tcp: connection refused")
		log, logs := newDebugLog()
		f := NewForwarder(c, log)
		if _, err := forwardWithin(t, f, newRecorder(), visitorRequest(http.MethodGet, "http://example.test/", nil)); !errors.Is(err, ext.ErrWriterUnreachable) {
			t.Fatalf("Forward = %v, want ErrWriterUnreachable", err)
		}
		if out := logs.String(); !strings.Contains(out, "level=WARN") {
			t.Errorf("a writer that did not answer is logged %q, want Warn", out)
		}
	})
}

// A visitor's body that cannot be read ends a forward on the visitor's side,
// never the writer's: one Debug line, never "the writer did
// not answer", and Forward's error wraps both ErrWriterUnreachable and the
// body's own error. The request's context stays alive here: the Forwarder
// knows it from the body, not only from net/http ending the context.
func TestForwarderVisitorBodyIsNotTheWritersFailure(t *testing.T) {
	in := intake(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-time.After(bound):
		}
	})
	log, logs := newDebugLog()
	f := NewForwarder(newCaller(t, in), log)
	timedOut := &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}
	r := visitorRequest(http.MethodPost, "http://example.test/api/sites/x/files",
		io.MultiReader(strings.NewReader("the first bytes"), iotest.ErrReader(timedOut)))
	rec := newRecorder()
	_, err := forwardWithin(t, f, rec, r)
	if !errors.Is(err, ext.ErrWriterUnreachable) || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("Forward = %v, want ErrWriterUnreachable wrapping the body's deadline", err)
	}
	if len(rec.codes) != 0 || rec.writes != 0 {
		t.Errorf("the visitor got %v and %d writes, want nothing written", rec.codes, rec.writes)
	}
	out := logs.String()
	if strings.Count(out, "level=DEBUG") != 1 || !strings.Contains(out, "the visitor's side of a forward ended") ||
		strings.Contains(out, "level=WARN") || strings.Contains(out, "did not answer") {
		t.Errorf("a body that could not be read is logged %q, want one Debug line on the visitor's side", out)
	}
}

// clearDeadlines reaches the connection through every wrapper that unwraps,
// and lifts the server's timeouts for real.
func TestClearDeadlinesLiftsTheServersTimeouts(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clearDeadlines(&deadlineSpy{ResponseWriter: w})
		time.Sleep(400 * time.Millisecond)
		io.WriteString(w, "late")
	}))
	srv.Config.ReadTimeout, srv.Config.WriteTimeout = 100*time.Millisecond, 100*time.Millisecond
	srv.Start()
	defer srv.Close()

	resp, err := boundedClient(srv).Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || string(body) != "late" {
		t.Fatalf("got %q, %v, want %q after the write timeout", body, err, "late")
	}
}
