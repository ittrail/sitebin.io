//go:build ee

package cluster

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/certstore"
	"github.com/ittrail/sitebin.io/ee/cluster/forward"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/internal/caddygen"
	"github.com/ittrail/sitebin.io/internal/ext"
)

var (
	_ ext.ClusterRouter  = (*Node)(nil)
	_ ext.ClusterStorage = (*Node)(nil)
	_ forward.Caller     = forwardCaller{}
	_ certstore.Caller   = writerCaller{}
)

// caddyStorageDir is Caddy's storage below the data folder: the folder of
// units' Caddy key units (units.CaddyName).
const caddyStorageDir = "caddy"

// codeNotReady is the 503 for a route that cannot answer yet; the forward
// route answers it until AttachForward (repl.CodeNotReady's value).
const codeNotReady = "NOT_READY"

// forwardIdlePerHost is how many idle connections to the writer the
// Forwarder's client keeps.
const forwardIdlePerHost = 64

// forwardIdleTimeout closes an idle forward connection before the writer's
// listener would (listenerIdleTimeout), so a forward is never sent on a
// connection the writer is closing.
const forwardIdleTimeout = 90 * time.Second

// forwardKeepAlive probes a forward connection idle for 15 s every 5 s,
// three times: a writer host that died without closing its connections is
// found in about 30 s. Nothing bounds a live writer's answer,
// however slow its app.
var forwardKeepAlive = net.KeepAliveConfig{Enable: true, Idle: 15 * time.Second, Interval: 5 * time.Second, Count: 3}

// intakeAddr is where the intake reaches this node's own Caddy: the loopback
// intake port, plain HTTP.
const intakeAddr = "127.0.0.1:" + caddygen.IntakePort

var (
	errNoForwardTarget = errors.New("cluster: no other node is the writer in the cluster state")
	errDrainingForward = errors.New("cluster: this node drains for a role change")
	// errForwardRoundTrip replaces a round trip's error that is not the
	// connection's own: Go's transport quotes the method or a header name
	// in its errors, and the Forwarder logs what its Caller returns.
	errForwardRoundTrip = errors.New("cluster: the forward's round trip to the writer failed")
)

// prepareServing readies this node's side of serving, between Open and
// Start, so its routes are registered before the listener is bound: the
// Forwarder a follower's core forwards through, and the forward route,
// behind the peer gate on either role, which answers 503 NOT_READY until
// AttachForward and the intake from then on; the hits and salt routes
// (hits.go), the writer's, which answer 503 NOT_READY until AttachHits;
// and Caddy's storage: on the writer, the certstore Writer over its
// caddy/ folder, journalled, whose cluster route answers the followers'
// relays; on a follower, a cluster route that answers 409 NOT_WRITER; the
// handover routes of a switchover's target, on either role; and the streams
// to projects' databases, the writer's too, which answer 503 NOT_READY until
// SetDatabaseSource.
func (n *Node) prepareServing() error {
	if n.intake != nil {
		return errors.New("cluster: serving is already prepared")
	}
	port, err := strconv.ParseUint(caddygen.IntakePort, 10, 16)
	if err != nil {
		return fmt.Errorf("cluster: the intake port %q: %w", caddygen.IntakePort, err)
	}
	if !n.follower {
		cw, err := certstore.NewWriter(certstore.WriterOptions{
			Dir:    abs(n.dir, caddyStorageDir),
			Mark:   n.markCaddyKey,
			Now:    n.o.Now,
			Logger: n.o.Logger,
			// Asked again under the Writer's lock; false
			// from a switchover's holding on.
			Fence: n.Writer,
		})
		if err != nil {
			return fmt.Errorf("cluster: Caddy's storage: %w", err)
		}
		n.certs = cw
	}
	dial := n.o.caddyDial
	if dial == nil {
		d := &net.Dialer{Timeout: dialTimeout}
		dial = func(ctx context.Context) (net.Conn, error) { return d.DialContext(ctx, "tcp", intakeAddr) }
	}
	n.fwdCli = n.newClient(clientOptions{maxIdlePerHost: forwardIdlePerHost, disableCompression: true,
		idleTimeout: forwardIdleTimeout, keepAlive: forwardKeepAlive})
	n.forwarder = forward.NewForwarder(forwardCaller{n}, n.o.Logger)
	n.intake = forward.NewIntake(forward.IntakeOptions{
		Dial:   dial,
		Port:   uint16(port),
		Token:  n.peerToken,
		Writer: n.intakeTakes,
		Logger: n.o.Logger,
	})
	n.Handle(forward.Path, http.HandlerFunc(n.serveForward))
	n.Handle("POST "+HitsPath, http.HandlerFunc(n.serveHits))
	n.Handle("GET "+SaltPath, http.HandlerFunc(n.serveSalt))
	n.Handle(certstore.ClusterPrefix+"/", n.clusterStorage())
	// A switchover's target side (handover_target.go), on either role: a
	// writer refuses the notice and the prepare, and answers a resent
	// confirm once it is the writer the confirm made it.
	n.Handle("POST "+HandoverNoticePath, http.HandlerFunc(n.serveHandoverNotice))
	n.Handle("POST "+HandoverPath, http.HandlerFunc(n.serveHandover))
	n.Handle("POST "+HandoverConfirmPath, http.HandlerFunc(n.serveHandoverConfirm))
	n.Handle("GET "+DatabasePath+"{site}/{service}/{use}", http.HandlerFunc(n.serveDatabase))
	n.storage.Store(&storageSide{n.localStorage()})
	return nil
}

// markCaddyKey is the certstore Writer's journal hook: the key's unit, in
// the fast lane (a Caddy key is a serving unit).
func (n *Node) markCaddyKey(key string) {
	if j := n.journal; j != nil {
		j.Mark(units.CaddyName(key), true)
	}
}

// storageSide holds the handler StorageHandler hands requests to.
type storageSide struct{ http.Handler }

// StorageHandler is what the core mounts at the internal listener's
// /internal/storage/, behind the storage token (ext.ClusterStorage). It
// resolves this node's side per request: until
// prepareServing it answers 503 NOT_READY, and from then on, on the writer,
// the certstore Writer's own protocol while this node is the writer of the
// moment, and on a follower, the relay to the writer's cluster route, over
// the writer caller. So it may be taken in either order.
func (n *Node) StorageHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := n.storage.Load()
		if s == nil {
			writeError(w, http.StatusServiceUnavailable, codeNotReady, "this node does not store Caddy's keys yet")
			return
		}
		s.ServeHTTP(w, r)
	})
}

// localStorage is this node's side of Caddy's storage, made once by
// prepareServing: the Writer's protocol behind writerOnly on the writer,
// the relay on a follower.
func (n *Node) localStorage() http.Handler {
	if n.certs == nil {
		return certstore.NewRelay(writerCaller{n}, n.o.Logger)
	}
	return n.writerOnly(n.certs.Handler(certstore.LocalPrefix), func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusConflict, codeNotWriter, "only the writer stores Caddy's keys")
	})
}

// clusterStorage is the storage route behind the peer gate, where the
// followers' relays reach the writer: the certstore Writer's protocol on
// the writer of the moment, 409 NOT_WRITER on any other node.
func (n *Node) clusterStorage() http.Handler {
	notWriter := func(w http.ResponseWriter, r *http.Request) {
		n.refuse(w, r, http.StatusConflict, codeNotWriter, "only the writer stores Caddy's keys")
	}
	if n.certs == nil {
		return http.HandlerFunc(notWriter)
	}
	return n.writerOnly(n.certs.Handler(certstore.ClusterPrefix), notWriter)
}

// writerOnly hands a request to h only while this node is the writer of the
// moment and takes writes (Writer), and refuses otherwise: a writer the
// cluster state no longer names stops storing before its node ends (refuse),
// and one that hands over answers 503 NOT_READY, which the relay retries.
func (n *Node) writerOnly(h http.Handler, refuse http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case !n.writerNow():
			refuse(w, r)
		case !n.Writer():
			writeError(w, http.StatusServiceUnavailable, codeNotReady, "a switchover is running on this node")
		default:
			h.ServeHTTP(w, r)
		}
	})
}

// intakeTakes is the Intake's writer test: the writer of the moment, and a
// writer whose own switchover runs (from holding until an abort). A forward
// it takes then meets its writer gate as a local write does: held up to
// holdMax, passed on to the new writer once that answers ready, applied
// here after an abort, refused at done without ready. So the forwards
// followers still send it between its Offer and the target's ready wait
// instead of failing; the target's own are refused while it holds
// (serveForward). Never a follower. One window stays: a follower that
// adopted the new epoch forwards to the target, whose old process refuses
// and whose restart takes no connection, so that follower answers 503 with
// Retry-After until the target's new process listens.
func (n *Node) intakeTakes() bool {
	return !n.follower && (n.writerNow() || n.sw.handing.Load())
}

// AttachForward lets the intake hand forwards to this node's own Caddy on
// the loopback intake port; until then the forward route answers 503
// NOT_READY. The provider calls it from Init, on either role: a follower's
// intake then refuses every forward as NOT_WRITER.
func (n *Node) AttachForward() { n.forwardAttached.Store(true) }

// PeerToken is what this node's intake sends its own Caddy as
// ext.PeerTokenHeader (ext.ClusterRouter): 32 random bytes in hex, made at
// Open, for this process only.
func (n *Node) PeerToken() string { return n.peerToken }

// Forward sends r to the writer the state in memory names and relays its
// answer to w (ext.ClusterRouter). A state that names no writer, or this
// node, is ext.ErrWriterUnreachable before anything is dialed: a forward
// never comes back to the node that sent it. So is a forward while this
// node drains for a role change (a switchover's target from the writer's
// notice, a promoted node), which reaches it only on a connection the
// distributor opened before it took the node out, such as a kept-alive
// one: the writer would hold it until the new writer answers, which waits
// for this node's own restart, so the visitor's connection would be cut
// with nothing answered. The core's 503 with Retry-After asks it to come
// back instead. A target that the notice has not reached yet does not drain
// and sends the forward; the writer refuses it (serveForward), with the
// same answer for the visitor.
func (n *Node) Forward(w http.ResponseWriter, r *http.Request, f ext.Forwarded) error {
	if n.draining.Load() {
		return fmt.Errorf("%w: %w", ext.ErrWriterUnreachable, errDrainingForward)
	}
	if _, ok := n.forwardTarget(); !ok || n.forwarder == nil {
		return ext.ErrWriterUnreachable
	}
	return n.forwarder.Forward(w, r, f)
}

// forwardTarget is the writer a forward goes to: the one the state in memory
// names, unless that is no node or this one.
func (n *Node) forwardTarget() (string, bool) {
	st := n.cur.Load()
	if st == nil || st.Writer == "" || st.Writer == n.id.NodeID {
		return "", false
	}
	return st.Writer, true
}

// writerNow reports whether this node is the writer of the current epoch
// now: it opened as the writer and the state in memory still names it.
func (n *Node) writerNow() bool {
	st := n.cur.Load()
	return !n.follower && st != nil && st.Writer == n.id.NodeID
}

// serveForward is the forward route, behind the peer gate. While a
// switchover holds writes, the target's own forwards are refused at once,
// which the target's Forwarder reports as ext.ErrWriterUnreachable: held
// here, such a request would wait for the target's own restart, which cuts
// the visitor's connection with nothing answered.
func (n *Node) serveForward(w http.ResponseWriter, r *http.Request) {
	if !n.forwardAttached.Load() {
		n.refuse(w, r, http.StatusServiceUnavailable, codeNotReady, "this node does not take forwards yet")
		return
	}
	if p, ok := PeerFrom(r.Context()); ok && n.holdingFor(p.ID) {
		n.refuse(w, r, http.StatusServiceUnavailable, codeNotReady, "this node is handing over to the node that forwards")
		return
	}
	n.intake.ServeHTTP(w, r)
}

// forwardCaller is the Forwarder's forward.Caller: every forward goes to the
// forward route of the writer the state in memory names at the moment it is
// sent, over the node's forward client.
type forwardCaller struct{ n *Node }

// DoWriter sends req to the writer's forward route, whatever path and query
// its URL carries. An answer in another protocol is closed and refused. Its
// errors carry nothing of the request (roundTripCause).
func (c forwardCaller) DoWriter(req *http.Request) (*http.Response, error) {
	writer, ok := c.n.forwardTarget()
	if !ok {
		return nil, errNoForwardTarget
	}
	u, err := url.Parse(NodeURL(writer, forward.Path))
	if err != nil {
		return nil, err
	}
	req.URL, req.Host = u, u.Host
	resp, err := c.n.fwdCli.Do(req)
	if err != nil {
		return nil, roundTripCause(err)
	}
	if err := requireProtocol(resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// roundTripCause is what of a forward's failed round trip may be logged.
// The *url.Error goes (its Op is the visitor's method); what it wraps is
// kept only when it is the connection's own: a socket error, which names
// the writer's address, a TLS refusal, a timeout, the node's own refusals,
// the state file, the request's end. Anything else becomes
// errForwardRoundTrip.
func roundTripCause(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	var (
		oe  *net.OpError
		ve  *tls.CertificateVerificationError
		rhe tls.RecordHeaderError
		pe  *fs.PathError
		ne  net.Error
	)
	switch {
	case errors.As(err, &oe), errors.As(err, &ve), errors.As(err, &rhe), errors.As(err, &pe),
		errors.Is(err, ErrNoAddress), errors.Is(err, ErrNotListed),
		errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF),
		errors.As(err, &ne) && ne.Timeout():
		return err
	}
	return errForwardRoundTrip
}
