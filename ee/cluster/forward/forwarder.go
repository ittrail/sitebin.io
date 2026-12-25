//go:build ee

package forward

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/wire"
	"github.com/ittrail/sitebin.io/internal/ext"
)

// Path is the writer's route a follower forwards a visitor's request to.
const Path = "/cluster/v1/forward"

// The headers a forward adds to the request, and the mark of an answer the
// writer's intake relayed.
const (
	ClientIPHeader  = "X-Sitebin-Client-IP"
	HostHeader      = "Sitebin-Forward-Host"
	URIHeader       = "Sitebin-Forward-URI"
	ForwardedHeader = "Sitebin-Forwarded" // on an answer the intake relayed from Caddy
)

// codeNotReady is the cluster's 503 for a route that cannot answer yet.
const codeNotReady = "NOT_READY" // repl.CodeNotReady is not importable here

// writerHost addresses a forward until the Caller readdresses it to the
// writer of the moment: an .invalid name never resolves, so a forward the
// Caller did not readdress reaches nothing.
const writerHost = "writer.invalid"

// Caller sends a request whose URL carries a cluster path to the cluster's
// current writer, over the cluster link, and returns the writer's answer.
type Caller interface {
	DoWriter(req *http.Request) (*http.Response, error)
}

// strippedFromRequest are the headers, lower case, that never reach the
// writer from a visitor: the proxy headers a client can choose, those Caddy
// and authz exchange (at least every one caddygen.StrippedBeforeGate names,
// which a test holds), and the peer token. Every Sitebin-* header goes too
// (sitebinPrefix): the forward's own three are the follower's to set.
var strippedFromRequest = map[string]bool{
	"x-forwarded-for":     true,
	"x-forwarded-proto":   true,
	"x-forwarded-host":    true,
	"x-forwarded-prefix":  true,
	"x-forwarded-method":  true,
	"x-forwarded-uri":     true,
	"forwarded":           true,
	"x-real-ip":           true,
	"x-sitebin-upstream":  true,
	"x-sitebin-site":      true,
	"x-sitebin-strip":     true,
	"x-sitebin-mount":     true,
	"x-sitebin-cache":     true,
	"x-sitebin-notfound":  true,
	"x-sitebin-type":      true,
	"x-sitebin-canonical": true,
	"x-sitebin-view":      true,
	// The writer's peer token, and the address the follower vouches for.
	strings.ToLower(ext.PeerTokenHeader): true,
	strings.ToLower(ClientIPHeader):      true,
}

const sitebinPrefix = "sitebin-"

// strippedFromAnswer are the headers no visitor gets from the writer: the
// intake's mark, the cluster protocol, and the two the follower's own edge
// sets.
var strippedFromAnswer = []string{ForwardedHeader, wire.ProtocolHeader, "Alt-Svc", "Strict-Transport-Security"}

// Forwarder is a follower's ext.ClusterRouter half: it relays a request to
// the writer through its Caller and the writer's answer back.
type Forwarder struct {
	tr     http.RoundTripper
	log    *slog.Logger
	errLog *log.Logger // the proxy's own lines (a body copy that failed), into log

	streams streams
}

// NewForwarder returns a Forwarder that reaches the writer through c. A nil
// log is slog.Default().
func NewForwarder(c Caller, log *slog.Logger) *Forwarder {
	if log == nil {
		log = slog.Default()
	}
	return &Forwarder{tr: callerTransport{c}, log: log, errLog: slog.NewLogLogger(log.Handler(), slog.LevelWarn)}
}

// Forward sends r to the writer and relays the writer's answer to w, as
// ext.ClusterRouter says: an error wrapping ext.ErrWriterUnreachable and the
// failure's cause (logFailure's, which names nothing the visitor chose)
// while nothing but an informational 1xx reached w, and a panic with
// http.ErrAbortHandler for a failure after the answer began. The proxy is
// built per call, so its hooks reach w and this call's state.
func (f *Forwarder) Forward(w http.ResponseWriter, r *http.Request, fw ext.Forwarded) error {
	rw := &relayWriter{ResponseWriter: w, strip: strippedFromAnswer}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	st := &stream{end: cancel}
	defer f.streams.drop(st)
	relays := func(k streamKind) {
		st.kind = k
		if f.streams.add(st) {
			var n [streamKinds]int
			n[k] = 1
			f.logEnded(n)
		}
	}
	var (
		failed   error        // what ErrorHandler was handed
		switched io.Closer    // an accepted 101's body: the writer's connection itself
		body     *wholeBody   // the final answer's body, once it is relayed
		in       *visitorBody // the visitor's request body, as the proxy sends it
	)
	p := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			addressWriter(pr.Out, fw)
			if pr.Out.Body != nil {
				in = &visitorBody{ReadCloser: pr.Out.Body}
				pr.Out.Body = in
			}
		},
		Transport:     f.tr,
		FlushInterval: -1,
		ErrorLog:      f.errLog,
		ModifyResponse: func(res *http.Response) error {
			if err := acceptAnswer(res); err != nil {
				return err
			}
			if res.StatusCode == http.StatusSwitchingProtocols {
				switched = res.Body
				clearDeadlines(w)
				relays(switchedStream)
				return nil
			}
			if isEventStream(res.Header) && listens(r) {
				relays(eventStream)
			}
			body = &wholeBody{ReadCloser: res.Body}
			res.Body = body
			return nil
		},
		ErrorHandler: func(_ http.ResponseWriter, _ *http.Request, err error) { failed = err },
	}
	p.ServeHTTP(rw, r.WithContext(ctx))
	switch {
	case failed != nil:
		if switched != nil {
			// A switch Go's proxy refused after it was accepted (another
			// protocol than the one asked for) leaves the writer's connection
			// open: nothing else closes it.
			switched.Close()
		}
		cause := f.logFailure(r, failed, in.failure(), switched != nil, rw.hijacked)
		if rw.hijacked {
			panic(http.ErrAbortHandler)
		}
		return fmt.Errorf("%w: %w", ext.ErrWriterUnreachable, cause)
	case body != nil && (!body.whole || rw.broken):
		// The proxy aborts a failed body copy by itself only under an
		// http.Server, and otherwise returns as if the body were whole. The
		// last bytes come with their EOF, so a whole read is not a whole
		// answer when writing it failed.
		panic(http.ErrAbortHandler)
	}
	return nil
}

// EndStreams ends every answer that has no end of its own and every one that
// begins from now on, and logs how many: a switched protocol's connections,
// and the event streams of clients that listen (listens). Each breaks off,
// as when the writer is lost, and never ends like a finished answer: its
// client connects again by itself, and one that waited for an end can tell
// that it did not come. Every other answer goes on, an event stream too.
func (f *Forwarder) EndStreams() {
	var n [streamKinds]int
	for _, st := range f.streams.endAll() {
		n[st.kind]++
	}
	if n != [streamKinds]int{} {
		f.logEnded(n)
	}
}

// logEnded is the one line a stream EndStreams ended is in.
func (f *Forwarder) logEnded(n [streamKinds]int) {
	f.log.Info("cluster: broke off relayed answers that have no end of their own; their clients connect again",
		"event_streams", n[eventStream], "switched", n[switchedStream])
}

// isEventStream reports whether an answer is a stream of server-sent events.
func isEventStream(h http.Header) bool {
	mt, _, _ := mime.ParseMediaType(h.Get("Content-Type"))
	return mt == "text/event-stream"
}

// listens reports whether r's client asked to be told things for as long as
// it is there, so that an event stream it gets has no end of its own:
//   - a GET that names event streams in its Accept: a browser's EventSource,
//     which opens a stream that ended again whatever way it ended, and an
//     MCP client's listening GET;
//   - MCP's subscriptions/listen, a POST that names its method in a header
//     (the protocol's versions that have the request refuse it without).
//
// Any other event stream may be the answer to something and end with it: an
// MCP tool's answer, a chat completion.
func listens(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet:
		for _, accept := range r.Header.Values("Accept") {
			for _, one := range strings.Split(accept, ",") {
				if mt, _, _ := mime.ParseMediaType(one); mt == "text/event-stream" {
					return true
				}
			}
		}
	case http.MethodPost:
		return r.Header.Get("Mcp-Method") == "subscriptions/listen"
	}
	return false
}

// The kinds of answer EndStreams ends.
type streamKind int

const (
	eventStream    streamKind = iota
	switchedStream            // a switched protocol, such as a WebSocket
	streamKinds
)

// stream is one relayed answer without an end of its own. end cancels its
// forward, which breaks the answer off.
type stream struct {
	kind streamKind
	end  context.CancelFunc
}

// streams are the streams a Forwarder relays now.
type streams struct {
	mu    sync.Mutex
	over  bool // endAll ran
	alive map[*stream]struct{}
}

// add keeps st until drop, or ends it at once when endAll ran, and reports
// whether it did.
func (s *streams) add(st *stream) (ended bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.over {
		st.end()
		return true
	}
	if s.alive == nil {
		s.alive = map[*stream]struct{}{}
	}
	s.alive[st] = struct{}{}
	return false
}

func (s *streams) drop(st *stream) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.alive, st)
}

// endAll ends every stream kept now, which it returns, and every later one.
func (s *streams) endAll() []*stream {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.over = true
	var ended []*stream
	for st := range s.alive {
		st.end()
		ended = append(ended, st)
	}
	return ended
}

// addressWriter makes the proxy's outgoing request a forward: addressed to
// Path (the Caller readdresses it), with only the headers the writer may
// trust, and the follower's own account of the visitor's request.
func addressWriter(out *http.Request, fw ext.Forwarded) {
	out.URL = &url.URL{Scheme: "https", Host: writerHost, Path: Path}
	out.Host = ""
	out.RequestURI = "" // a client request carries none
	for name := range out.Header {
		l := strings.ToLower(name)
		if strippedFromRequest[l] || strings.HasPrefix(l, sitebinPrefix) {
			delete(out.Header, name)
		}
	}
	out.Header.Set(ClientIPHeader, fw.ClientIP)
	out.Header.Set(HostHeader, fw.Host)
	out.Header.Set(URIHeader, fw.URI)
}

// acceptAnswer takes an answer only from the writer's intake, and strips
// what no visitor gets. Anything else is the writer not answering: a
// refusal, which a protocol switch is never read for.
func acceptAnswer(res *http.Response) error {
	if res.Header.Get(ForwardedHeader) != "1" {
		if res.StatusCode == http.StatusSwitchingProtocols {
			return &refusal{status: res.StatusCode}
		}
		code := fmt.Sprintf("HTTP_%d", res.StatusCode)
		var pe *wire.PeerError
		if errors.As(wire.DecodePeerError(res), &pe) {
			code = pe.Code
		}
		return &refusal{status: res.StatusCode, code: code}
	}
	stripAnswer(res.Header)
	return nil
}

// refusal is an answer that did not come through the writer's intake. It
// keeps the status and the wire code alone: a refusal's message could
// repeat what the request carried.
type refusal struct {
	status int
	code   string // "" for a protocol switch
}

func (e *refusal) Error() string {
	if e.code == "" {
		return "forward: the writer switched protocols outside its intake"
	}
	return fmt.Sprintf("forward: the writer answered %d %s outside its intake", e.status, e.code)
}

// roundTripError is the Caller's failure: the writer was not reached, or
// sent no answer.
type roundTripError struct{ err error }

func (e *roundTripError) Error() string { return e.err.Error() }
func (e *roundTripError) Unwrap() error { return e.err }

// The causes of the classes whose own error could carry what the visitor
// chose (logFailure).
var (
	errSwitchNotRelayed = errors.New("forward: the writer's protocol switch could not be relayed")
	errNotForwardable   = errors.New("forward: the proxy could not forward the request as it was sent")
)

// logFailure logs why a forward failed, by its class, and never with text
// the visitor chose: Go's proxy writes the visitor's Upgrade value into its
// own errors, and a *url.Error starts with the visitor's method. It returns
// the class's cause, which Forward wraps in ext.ErrWriterUnreachable and
// which carries no such text either.
//   - After the hijack the error is a write to the visitor's connection
//     (Caddy's, on loopback), which names nothing of the request.
//   - The visitor's side is not the writer's failure: Debug. That is a body
//     the proxy could not read (bodyErr: net/http's own error or the
//     socket's, this node's read deadline among them), or a
//     visitor who left. net/http ends a request's context for both, so a
//     body whose failure the proxy has not recorded yet still lands here.
//   - A round trip's failure is the writer's side of it, inside its
//     *url.Error: the dial, TLS or transport error, or the Caller's own.
//   - A refusal is its status and wire code (refusal).
//   - Anything else is the proxy's own error, with a fixed message: past an
//     accepted 101, relaying the switch failed; before the round trip, the
//     proxy refused the visitor's request as it was sent.
func (f *Forwarder) logFailure(r *http.Request, err, bodyErr error, switching, hijacked bool) error {
	var (
		rt  *roundTripError
		ref *refusal
		ue  *url.Error
	)
	switch {
	case hijacked:
		f.log.Warn("cluster: a forwarded protocol switch failed after it began", "err", err)
		return err
	case bodyErr != nil:
		f.log.Debug("cluster: the visitor's side of a forward ended before the writer answered: its request body could not be read", "err", bodyErr)
		return bodyErr
	case errors.Is(r.Context().Err(), context.Canceled):
		f.log.Debug("cluster: the visitor's side of a forward ended before the writer answered: the visitor left")
		return context.Canceled
	case errors.As(err, &rt):
		cause := rt.err
		if errors.As(cause, &ue) {
			cause = ue.Err
		}
		f.log.Warn("cluster: the writer did not answer a forward", "err", cause)
		return cause
	case errors.As(err, &ref):
		f.log.Warn("cluster: the writer's answer to a forward did not come through its intake", "err", ref)
		return ref
	case switching:
		f.log.Warn("cluster: the writer's protocol switch could not be relayed")
		return errSwitchNotRelayed
	default:
		f.log.Debug("cluster: the proxy refused a request it could not forward as sent")
		return errNotForwardable
	}
}

// visitorBody is the visitor's request body as the proxy sends it. It
// records the first error reading it, other than its end, before the Read
// returns: the transport reads it on a goroutine of its own and fails the
// round trip only once that Read returned.
type visitorBody struct {
	io.ReadCloser
	mu  sync.Mutex
	err error
}

func (b *visitorBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF {
		b.mu.Lock()
		if b.err == nil {
			b.err = err
		}
		b.mu.Unlock()
	}
	return n, err
}

// failure is the first error reading the body; nil without a body.
func (b *visitorBody) failure() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.err
}

func stripAnswer(h http.Header) {
	for _, name := range strippedFromAnswer {
		h.Del(name)
	}
}

// clearDeadlines lifts the read and write deadlines of w's connection,
// through http.ResponseController and so through
// every wrapper that unwraps. A writer without deadlines is left as it is.
func clearDeadlines(w http.ResponseWriter) {
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.SetWriteDeadline(time.Time{})
}

// callerTransport is the proxy's Transport: every round trip goes through
// the Caller, and its failure is marked as the Caller's (roundTripError).
type callerTransport struct{ c Caller }

func (t callerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := t.c.DoWriter(req)
	if err != nil {
		return nil, &roundTripError{err}
	}
	return res, nil
}

// relayWriter is the ResponseWriter the proxy writes to. It strips the
// headers in strip from an informational answer too, which the proxy relays
// past ModifyResponse; records whether the proxy took the connection over
// for a 101 (from then on w is no longer the caller's); and records a write
// or flush that failed, which the proxy only aborts for under an
// http.Server. Unwrap leaves deadlines to the writer underneath.
type relayWriter struct {
	http.ResponseWriter
	strip    []string
	hijacked bool
	broken   bool
}

func (w *relayWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	if err != nil {
		w.broken = true
	}
	return n, err
}

// FlushError flushes the writer underneath; one that cannot flush is not
// broken.
func (w *relayWriter) FlushError() error {
	err := http.NewResponseController(w.ResponseWriter).Flush()
	if err != nil && !errors.Is(err, http.ErrNotSupported) {
		w.broken = true
	}
	return err
}

func (w *relayWriter) WriteHeader(code int) {
	if code >= 100 && code <= 199 && code != http.StatusSwitchingProtocols {
		for _, name := range w.strip {
			w.Header().Del(name)
		}
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *relayWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	c, brw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	w.hijacked = err == nil
	return c, brw, err
}

func (w *relayWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// wholeBody records whether the writer's answer was read to its end.
type wholeBody struct {
	io.ReadCloser
	whole bool
}

func (b *wholeBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		b.whole = true
	}
	return n, err
}
