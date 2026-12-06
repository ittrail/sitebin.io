//go:build ee

package forward

import (
	"context"
	"errors"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/wire"
	"github.com/ittrail/sitebin.io/internal/ext"
)

// The Intake's own answers, in the cluster's wire error format.
const (
	codeNotWriter        = "NOT_WRITER"        // the cluster's code, status 409
	codeBadRequest       = "BAD_REQUEST"       // status 400
	codeCaddyUnreachable = "CADDY_UNREACHABLE" // status 502
)

const (
	// maxForwardHost bounds a forward's host, without its port: DNS's 255.
	maxForwardHost = 255
	// maxForwardURI bounds a forward's request target at the cluster
	// listener's header budget (1 MiB, Caddy's default for a public request),
	// which the URI header already counts against: a forward meets no cap a
	// direct request does not.
	maxForwardURI = 1 << 20
	// refusalDrain is how long net/http may keep reading the body of a
	// forward the Intake refused before it closes the connection, as for
	// the peer gate's own refusals.
	refusalDrain = time.Second
)

// intakeMarks are the headers no informational answer the Intake relays
// carries: the final answer's mark and the cluster protocol. The Forwarder
// strips them again with its own.
var intakeMarks = []string{ForwardedHeader, wire.ProtocolHeader}

// fromFollower are the headers, lower case, that never reach Caddy beyond
// what the follower sent them for: the forward's own three, which the
// Intake turns into the request and its PROXY header, and Forwarded, which
// Go's proxy already removes. Every X-Forwarded-* header goes too
// (forwardedPrefix): Caddy sets its own from the PROXY header.
var fromFollower = map[string]bool{
	strings.ToLower(ClientIPHeader): true,
	strings.ToLower(HostHeader):     true,
	strings.ToLower(URIHeader):      true,
	"forwarded":                     true,
}

const forwardedPrefix = "x-forwarded-"

var errNoDial = errors.New("forward: the intake has no way to dial its Caddy")

// IntakeOptions configure an Intake.
type IntakeOptions struct {
	// Dial reaches this node's own Caddy on its loopback intake port, and
	// applies the 5 s dial timeout itself.
	Dial func(ctx context.Context) (net.Conn, error)
	// Port is the intake port, the PROXY header's destination
	// (caddygen.IntakePort, 8480; plain HTTP).
	Port uint16
	// Token is sent to Caddy as ext.PeerTokenHeader.
	Token string
	// Writer reports whether this node takes forwards now: the writer of
	// the current epoch, or one handing over to the next (the node's rule).
	// Nil is never.
	Writer func() bool
	// Logger is slog.Default() when nil.
	Logger *slog.Logger
}

// Intake is the writer's half of a forward: behind the cluster's peer gate,
// it hands a request a follower forwarded to this node's own Caddy, on its
// loopback intake port, with a PROXY v2 header naming the visitor, and
// relays Caddy's answer back marked as the intake's.
type Intake struct {
	o      IntakeOptions
	log    *slog.Logger
	errLog *log.Logger // the proxy's own lines (a body copy that failed), into log
}

// NewIntake returns an Intake for o.
func NewIntake(o IntakeOptions) *Intake {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return &Intake{o: o, log: o.Logger, errLog: slog.NewLogLogger(o.Logger.Handler(), slog.LevelWarn)}
}

// forward is what a valid forward names: the visitor's address (unmapped,
// without a zone), the Host and the request target it sent.
type forward struct {
	client    netip.Addr
	host, uri string
}

// ServeHTTP answers a forward, in order: 409 NOT_WRITER on a node that takes
// no forwards now (Writer), 400 BAD_REQUEST for a forward that is not valid or is
// a CONNECT, both without a dial; otherwise Caddy's answer, or 502
// CADDY_UNREACHABLE when Caddy did not answer.
func (in *Intake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if in.o.Writer == nil || !in.o.Writer() {
		in.log.Warn("cluster: a forward reached a node that is not the writer")
		refuse(w, http.StatusConflict, codeNotWriter, "only the writer answers a forward")
		return
	}
	// No site route takes a CONNECT, and Go's transport would write its
	// target without the query.
	if r.Method == http.MethodConnect {
		in.log.Warn("cluster: a forward was refused as malformed", "method", http.MethodConnect)
		refuse(w, http.StatusBadRequest, codeBadRequest, "the forward is not valid")
		return
	}
	f, bad := parseForward(r.Header)
	if bad != "" {
		in.log.Warn("cluster: a forward was refused as malformed", "header", bad)
		refuse(w, http.StatusBadRequest, codeBadRequest, "the forward is not valid")
		return
	}
	// A forward is a visitor's request, as long as the visitor takes: the
	// cluster listener's whole-request ReadTimeout does not apply to it; its
	// ReadHeaderTimeout and IdleTimeout stay. An
	// error means the connection cannot set one; harmless.
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	in.relay(w, r, f)
}

// parseForward reads the forward's three headers, each exactly once. bad
// names the first that is missing or not valid.
func parseForward(h http.Header) (f forward, bad string) {
	ip, ok := only(h, ClientIPHeader)
	a, err := netip.ParseAddr(ip)
	if !ok || err != nil {
		return f, ClientIPHeader
	}
	host, ok := only(h, HostHeader)
	if !ok || !validHost(host) {
		return f, HostHeader
	}
	uri, ok := only(h, URIHeader)
	if !ok || !validURI(uri) {
		return f, URIHeader
	}
	// The PROXY header carries no zone; a 4-in-6 address is IPv4.
	return forward{client: a.Unmap().WithZone(""), host: host, uri: uri}, ""
}

// only is the single value of h's name, false when there is not exactly one.
func only(h http.Header, name string) (string, bool) {
	v := h.Values(name)
	if len(v) != 1 {
		return "", false
	}
	return v[0], true
}

// validHost: 1–255 bytes of [A-Za-z0-9.-], or a bracketed IPv6 address
// without a zone, then an optional :port.
func validHost(h string) bool {
	name, port, hasPort := h, "", false
	if strings.HasPrefix(h, "[") {
		end := strings.IndexByte(h, ']')
		if end < 0 {
			return false
		}
		a, err := netip.ParseAddr(h[1:end])
		if err != nil || !a.Is6() || a.Zone() != "" {
			return false
		}
		rest := h[end+1:]
		if rest == "" {
			return true
		}
		if rest[0] != ':' {
			return false
		}
		return validPort(rest[1:])
	}
	if i := strings.IndexByte(h, ':'); i >= 0 {
		name, port, hasPort = h[:i], h[i+1:], true
	}
	if len(name) < 1 || len(name) > maxForwardHost {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '.' || c == '-') {
			return false
		}
	}
	return !hasPort || validPort(port)
}

// validPort: 1–5 digits, at most 65535.
func validPort(p string) bool {
	if len(p) < 1 || len(p) > 5 {
		return false
	}
	for i := 0; i < len(p); i++ {
		if p[i] < '0' || p[i] > '9' {
			return false
		}
	}
	n, err := strconv.Atoi(p)
	return err == nil && n <= 65535
}

// validURI: an origin-form request target of at most maxForwardURI, which no
// client could read as an authority ("//"), with no byte ≤ 0x20 or 0x7f.
func validURI(u string) bool {
	if len(u) < 1 || len(u) > maxForwardURI || u[0] != '/' || strings.HasPrefix(u, "//") {
		return false
	}
	for i := 0; i < len(u); i++ {
		if u[i] <= 0x20 || u[i] == 0x7f {
			return false
		}
	}
	return true
}

// relay hands the forward to Caddy through a one-shot proxy, built per
// request so that its PROXY header and hooks are this request's.
func (in *Intake) relay(w http.ResponseWriter, r *http.Request, f forward) {
	src := netip.AddrPortFrom(f.client, 0)
	dst := netip.AddrPortFrom(netip.IPv6Loopback(), in.o.Port)
	if f.client.Is4() {
		dst = netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), in.o.Port)
	}
	rw := &relayWriter{ResponseWriter: w, strip: intakeMarks}
	var (
		sent     bool      // Rewrite ran: the proxy took the request as it came
		answered bool      // Caddy's answer reached ModifyResponse
		failed   error     // what ErrorHandler was handed
		switched io.Closer // the body of a 101: Caddy's connection itself
		body     *wholeBody
	)
	p := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			sent = true
			addressCaddy(pr.Out, f, dst, in.o.Token)
		},
		Transport: &http.Transport{
			DialContext:        func(ctx context.Context, _, _ string) (net.Conn, error) { return in.dial(ctx, src, dst) },
			DisableKeepAlives:  true, // one connection, one PROXY header, per request
			DisableCompression: true, // the follower's Accept-Encoding, or none
		},
		FlushInterval: -1,
		ErrorLog:      in.errLog,
		ModifyResponse: func(res *http.Response) error {
			answered = true
			// The answer is Caddy's, marked as the intake's. Nothing set on w
			// before the proxy ran is part of it: Go's proxy clears w's
			// header after every 1xx it relays, the peer gate's protocol
			// header with it, so both marks are set here, on the answer
			// itself.
			clear(w.Header())
			res.Header.Set(ForwardedHeader, "1")
			res.Header.Set(wire.ProtocolHeader, strconv.Itoa(wire.Protocol))
			if res.StatusCode == http.StatusSwitchingProtocols {
				switched = res.Body
				clearDeadlines(w)
				return nil
			}
			body = &wholeBody{ReadCloser: res.Body}
			res.Body = body
			return nil
		},
		ErrorHandler: func(_ http.ResponseWriter, _ *http.Request, err error) { failed = err },
	}
	p.ServeHTTP(rw, r)
	switch {
	case failed != nil:
		if switched != nil {
			// A switch Go's proxy refused leaves Caddy's connection open.
			switched.Close()
		}
		in.fail(w, r, failed, sent, answered, rw.hijacked)
	case body != nil && (!body.whole || rw.broken):
		// The proxy aborts a failed body copy by itself only under an
		// http.Server; a short answer is never finished as if it were whole.
		panic(http.ErrAbortHandler)
	}
}

// addressCaddy makes the proxy's outgoing request the visitor's request
// again: its Host and its request target byte-exact (an opaque path, never
// re-encoded), without the forward's headers or any X-Forwarded-* header,
// and with the peer token Caddy hands to the backend.
func addressCaddy(out *http.Request, f forward, dst netip.AddrPort, token string) {
	path, query, hasQuery := strings.Cut(f.uri, "?")
	// The URL's host only keys the transport's connection; the dial goes
	// through Dial whatever it says.
	out.URL = &url.URL{Scheme: "http", Host: dst.String(), Opaque: path, RawQuery: query, ForceQuery: hasQuery && query == ""}
	out.Host = f.host
	out.RequestURI = "" // a client request carries none
	for name := range out.Header {
		l := strings.ToLower(name)
		if fromFollower[l] || strings.HasPrefix(l, forwardedPrefix) {
			delete(out.Header, name)
		}
	}
	out.Header.Set(ext.PeerTokenHeader, token)
}

// dial opens the connection to Caddy and writes the PROXY header first. A
// failure of either is a dialError.
func (in *Intake) dial(ctx context.Context, src, dst netip.AddrPort) (net.Conn, error) {
	if in.o.Dial == nil {
		return nil, &dialError{errNoDial}
	}
	c, err := in.o.Dial(ctx)
	if err != nil {
		return nil, &dialError{err}
	}
	if err := WriteProxyV2(c, src, dst); err != nil {
		c.Close()
		return nil, &dialError{err}
	}
	return c, nil
}

// dialError is a failure to reach Caddy: the dial, or the PROXY header.
type dialError struct{ err error }

func (e *dialError) Error() string {
	return "forward: the intake did not reach its Caddy: " + e.err.Error()
}
func (e *dialError) Unwrap() error { return e.err }

// fail logs why a forward failed, by its class, and answers the follower
// while w is still the Intake's. Logs never carry text the visitor chose:
// Go's proxy writes the visitor's Upgrade value into its errors, and its
// transport may quote the method or a header name.
//   - After the hijack, the connection is the proxy's: nothing is written.
//   - Refused before the round trip (an Upgrade value Go's proxy cannot
//     send): the forward is malformed, 400.
//   - Everything else is 502 CADDY_UNREACHABLE: a follower that left
//     (Debug), the dial or the PROXY header (their error names only this
//     node's loopback), a switch Go's proxy refused, or a round trip that
//     ended without an answer (only its socket error is logged).
func (in *Intake) fail(w http.ResponseWriter, r *http.Request, err error, sent, answered, hijacked bool) {
	var de *dialError
	switch {
	case hijacked:
		in.log.Warn("cluster: a forwarded protocol switch failed after it began")
		return
	case !sent:
		in.log.Warn("cluster: a forward was refused as malformed", "header", "Upgrade")
		refuse(w, http.StatusBadRequest, codeBadRequest, "the forward is not valid")
		return
	case errors.Is(r.Context().Err(), context.Canceled):
		in.log.Debug("cluster: the follower left before Caddy answered a forward")
	case errors.As(err, &de):
		in.log.Warn("cluster: the intake could not reach its Caddy", "err", de.err)
	case answered:
		in.log.Warn("cluster: Caddy's protocol switch could not be relayed")
	default:
		in.log.Warn("cluster: Caddy did not answer a forward", socketCause(err)...)
	}
	refuse(w, http.StatusBadGateway, codeCaddyUnreachable, "the writer's Caddy did not answer")
}

// socketCause is what of a round trip's error may be logged: the socket's
// own error, which names loopback addresses and the system's words, or the
// connection's end. Anything else is left out.
func socketCause(err error) []any {
	var oe *net.OpError
	switch {
	case errors.As(err, &oe):
		return []any{"err", oe}
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return []any{"err", "the connection closed"}
	}
	return nil
}

// refuse answers one of the Intake's own refusals. It sets the protocol
// header itself: a relayed 1xx cleared what the peer gate had set.
// The body may be unread, and net/http drains up to 256 KiB of it
// before it closes the connection, whatever Connection says, so the drain
// gets a short deadline. An error means the connection cannot set one;
// harmless.
func refuse(w http.ResponseWriter, status int, code, msg string) {
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(refusalDrain))
	h := w.Header()
	h.Del(ForwardedHeader)
	h.Set(wire.ProtocolHeader, strconv.Itoa(wire.Protocol))
	h.Set("Connection", "close")
	wire.WriteError(w, status, code, msg)
}
