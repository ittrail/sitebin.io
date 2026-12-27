//go:build ee

package cluster

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/ittrail/sitebin.io/internal/ext"
)

// The health listener: the two questions a distributor in
// front of the cluster asks each node, on plain HTTP, off unless
// SITEBIN_CLUSTER_HEALTH_LISTEN names an address. It answers a status code
// and a word, nothing else: no answer names a node, an epoch, a timing or a
// host, should the port be open to more than the distributor. It should not
// be; the operator's firewall sees to that. Every HTTP
// answer carries net/http's Date; the ones net/http writes itself (400, 431,
// 505 for a request it cannot read) are plain text too, without no-store,
// which no distributor needs for a check.
//
//   - /serve: 200 while the node is in rotation (InRotation) and does not
//     drain; 404 while it would answer 200 but drains, for a role change or
//     a planned stop (serveStatus); 503 for every other reason it is out,
//     also while it drains. A distributor that reads 404 as a soft stop
//     (HAProxy's http-check disable-on-404) sends a draining node no new
//     connections and keeps the ones open on it; one that reads it as 503
//     takes the node out as before.
//   - /writer: 200 only on the writer of the current epoch, while its
//     serving switch is on, else 503. Everything that must reach the writer
//     directly (FTP, its passive range) is sent where it answers 200.
//
// Both answer 503 until this node's edge runs (EdgeReady): its Caddy
// listens. Each answer is decided from the node's memory at request time,
// in O(1): no file is read.

const (
	// healthTimeout bounds reading a request's header, the whole request, and
	// writing the answer.
	healthTimeout = 5 * time.Second
	// healthIdleTimeout is how long an idle keep-alive connection stays open.
	healthIdleTimeout = 60 * time.Second
	// healthMaxHeaderBytes bounds a request's header: a health check sends
	// a few hundred bytes.
	healthMaxHeaderBytes = 8 << 10
	// healthMaxConns bounds the health listener's open connections: it runs
	// in the backend's process, beside authz and the store, and a
	// distributor needs a handful. One more closes the one open longest, so
	// connections that are only held never keep a check out.
	healthMaxConns = 64
)

// The answers, word for word.
const (
	healthInRotation    = "in rotation\n"
	healthNotInRotation = "not in rotation\n"
	healthDraining      = "draining for a role change\n"
	healthStopping      = "draining to stop\n"
	healthWriter        = "writer\n"
	healthNotWriter     = "not the writer\n"
	healthNotFound      = "not found\n"
	healthNotAllowed    = "method not allowed\n"
)

var _ ext.EdgeReady = (*Node)(nil)

// EdgeReady says this node's edge runs (ext.EdgeReady): serve() calls it
// once its Caddy listens, with forwarding already on. Until then both paths
// of the health listener answer 503, whatever the node's state, since a
// distributor would send visitors to ports that still refuse them.
// It is for the process: the node starts again in a new role,
// and ready again with it. The serving gate never asks it.
func (n *Node) EdgeReady() {
	if !n.edgeReady.Swap(true) {
		n.o.Logger.Info("cluster: this node's Caddy listens; its health listener answers from this node's state")
	}
}

// HealthHandler answers the health listener's two paths: GET or HEAD /serve
// and /writer. Any other method is 405, whatever the path (OPTIONS * too:
// healthServer hands it here), any other path 404, and every answer is plain
// text, never cached.
func (n *Node) HealthHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			healthAnswer(w, r, http.StatusMethodNotAllowed, healthNotAllowed)
			return
		}
		switch r.URL.Path {
		case "/serve":
			switch code := n.serveStatus(); code {
			case http.StatusOK:
				healthAnswer(w, r, code, healthInRotation)
			case http.StatusNotFound:
				body := healthDraining
				if n.stopping.Load() {
					body = healthStopping
				}
				healthAnswer(w, r, code, body)
			default:
				healthAnswer(w, r, code, healthNotInRotation)
			}
		case "/writer":
			if n.edgeReady.Load() && n.servingWriter() {
				healthAnswer(w, r, http.StatusOK, healthWriter)
			} else {
				healthAnswer(w, r, http.StatusServiceUnavailable, healthNotWriter)
			}
		default:
			healthAnswer(w, r, http.StatusNotFound, healthNotFound)
		}
	})
}

// serveStatus is /serve's status code.
//
//   - 200 while the node serves visitors (servesVisitors).
//   - 404 while it would, but drains for a role change: the writer of a
//     switchover from its holding until it ends or the switch aborts, its
//     target from the writer's notice or its prepare until it ends or the
//     drain lifts, and a follower promoted outside a handover from the
//     moment the state names it the writer until it ends; and any node that
//     was asked to stop while /serve did not answer 503, until it ends
//     (Stopping).
//   - 503 for every other reason it is out: its edge does not run, its
//     serving switch is off, it is stale or not current (one that compares
//     its copy with a writer that started again still serves). A drain at the
//     same time changes nothing: the distributor marks such a node down,
//     and closes what is open on it if it is told to. Nor does a drain
//     that began while /serve did not answer 200 (drainWaits): such a node
//     answers 503 until that drain ends, even once it would serve (the
//     confirm switches its serving on, its edge starts), since the
//     distributor holds it out and nothing on it is to be kept.
//
// The writer of a switchover keeps the rotation it had as the writer until
// it ends: its serving switch. The state it adopts at the confirm names
// the target, and its own rotation decision then says out, but the
// connections still open on it must stay.
func (n *Node) serveStatus() int {
	handing := n.sw.handing.Load()
	var in bool
	if handing {
		in = n.ownServing()
	} else {
		in = n.InRotation()
	}
	switch {
	case !in || !n.edgeReady.Load():
		return http.StatusServiceUnavailable
	case n.stopping.Load() && !n.stopServed.Load():
		return http.StatusServiceUnavailable
	case handing, n.stopping.Load():
		return http.StatusNotFound
	case n.draining.Load():
		if !n.drainWaitsNow() {
			return http.StatusServiceUnavailable
		}
		return http.StatusNotFound
	}
	return http.StatusOK
}

// ownServing reports whether this node's serving switch is on in the state
// in memory.
func (n *Node) ownServing() bool {
	st := n.cur.Load()
	if st == nil {
		return false
	}
	self, ok := st.Node(n.id.NodeID)
	return ok && self.Serving
}

// servesVisitors reports whether /serve answers 200 for a node whose
// rotation decision is in: its edge runs, it was not asked to stop, and no
// drain for a role change takes it out. From a switchover's holding on, on its target from the
// writer's notice or the prepare on, and on a follower from the moment the
// state names it the writer, the distributor takes this node out before it
// refuses or ends: the gate itself still serves (InRotation) what it holds.
func (n *Node) servesVisitors(in bool) bool {
	return in && n.edgeReady.Load() && !n.stopping.Load() && !n.sw.handing.Load() && !n.draining.Load()
}

// healthAnswer writes one answer; a HEAD gets its headers only.
func healthAnswer(w http.ResponseWriter, r *http.Request, code int, body string) {
	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(code)
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte(body))
	}
}

// servingWriter reports whether this node is the writer of the current epoch
// with its serving switch on, from the state in memory: a node that opened
// as a follower never is, whatever its state names (its process starts
// again in its new role), and a writer the state no longer names stops at
// once.
func (n *Node) servingWriter() bool {
	if n.follower {
		return false
	}
	st := n.cur.Load()
	if st == nil || st.Writer != n.id.NodeID {
		return false
	}
	self, ok := st.Node(n.id.NodeID)
	return ok && self.Serving
}

// healthServer is the health listener's server: plain HTTP, with short
// timeouts, since no health check is slow. net/http's own answer to
// OPTIONS * (a 200 without no-store) is off: the handler answers it 405.
func (n *Node) healthServer() *http.Server {
	return &http.Server{
		Handler:                      n.HealthHandler(),
		DisableGeneralOptionsHandler: true,
		ReadHeaderTimeout:            healthTimeout,
		ReadTimeout:                  healthTimeout,
		WriteTimeout:                 healthTimeout,
		IdleTimeout:                  healthIdleTimeout,
		MaxHeaderBytes:               healthMaxHeaderBytes,
		ErrorLog:                     slog.NewLogLogger(n.o.Logger.Handler(), slog.LevelWarn),
	}
}

// healthLoop binds cfg.HealthListen and serves the health listener on it
// until ctx ends. A port that cannot be bound is logged and tried again
// every PollEvery: the health listener never takes the node down. The
// errors logged are the operating system's about this node's own socket;
// no request reaches them.
func (n *Node) healthLoop(ctx context.Context) {
	if n.o.healthReturn != nil {
		defer n.o.healthReturn()
	}
	addr := n.cfg.HealthListen
	for ctx.Err() == nil {
		ln, err := net.Listen("tcp", addr)
		if err == nil {
			if n.o.OnHealthListen != nil {
				n.o.OnHealthListen(ln.Addr())
			}
			err = n.serveHealth(ctx, ln)
			if ctx.Err() != nil || err == nil {
				return
			}
			n.o.Logger.Error("cluster health listener stopped; binding again", "address", addr, "error", err)
		} else {
			n.o.Logger.Error("cluster health listener cannot bind; trying again", "address", addr, "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(n.o.PollEvery):
		}
	}
}

// serveHealth serves the health listener on ln until ctx ends, then closes
// it and every connection at once: an answer in flight is a probe the
// distributor repeats, and a slow client must not hold the node's end.
func (n *Node) serveHealth(ctx context.Context, ln net.Listener) error {
	srv := n.healthServer()
	stopped := make(chan struct{})
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		select {
		case <-ctx.Done():
			srv.Close()
		case <-stopped:
		}
	}()
	err := srv.Serve(newLimitListener(ln, healthMaxConns))
	close(stopped)
	<-closed
	srv.Close() // a listener that failed leaves no connection behind either
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// limitListener holds at most max connections open: to accept one more it
// closes the one open longest. A check is over in no time, so what it closes
// is a connection somebody holds.
type limitListener struct {
	net.Listener
	max  int
	mu   sync.Mutex
	open []*limitConn // the longest open first
}

func newLimitListener(ln net.Listener, n int) *limitListener {
	return &limitListener{Listener: ln, max: n}
}

func (l *limitListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	c := &limitConn{Conn: conn, l: l}
	var oldest *limitConn
	l.mu.Lock()
	if len(l.open) >= l.max {
		oldest = l.open[0]
	}
	l.open = append(l.open, c)
	l.mu.Unlock()
	if oldest != nil {
		oldest.Close()
	}
	return c, nil
}

// limitConn leaves its listener's list when it is closed.
type limitConn struct {
	net.Conn
	l *limitListener
}

func (c *limitConn) Close() error {
	err := c.Conn.Close()
	c.l.mu.Lock()
	defer c.l.mu.Unlock()
	if i := slices.Index(c.l.open, c); i >= 0 {
		c.l.open = slices.Delete(c.l.open, i, i+1)
	}
	return err
}

// CloseWrite lets net/http half-close the connection after an error answer,
// as it does on a bare TCP connection, so the client reads the answer
// before the close.
func (c *limitConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}
