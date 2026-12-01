//go:build ee

package cluster

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/certstore"
	"github.com/ittrail/sitebin.io/ee/cluster/forward"
	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/ee/cluster/pki"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/ee/cluster/wire"
)

// Protocol is the cluster wire protocol version; every response carries it in
// ProtocolHeader.
const Protocol = wire.Protocol

// ProtocolHeader names the protocol version header.
const ProtocolHeader = wire.ProtocolHeader

var (
	ErrNoAddress = errors.New("cluster: that node has no cluster address")
	ErrNotListed = errors.New("cluster: the peer's certificate is not the one the cluster state lists")
	// ErrIDMismatch: the node's identity and the instance's id file name
	// different clusters.
	ErrIDMismatch = errors.New("cluster: cluster/node/node.json and cluster/id name different clusters")
)

// Options tune a node; the zero value is usable.
type Options struct {
	Version     string
	PollEvery   time.Duration // default 10 s
	PeerTimeout time.Duration // default 5 s
	// ReadTimeout bounds reading a whole request on the cluster listener
	// (default 30 s). A route may extend it through ResponseController.
	ReadTimeout time.Duration
	// StaleAfter: a follower with no answer from the writer for longer
	// leaves the rotation (default DefaultStaleAfter, 1 h). Boot sets it
	// from SITEBIN_CLUSTER_STALE_AFTER when that is set.
	StaleAfter time.Duration
	Now        func() time.Time
	Logger     *slog.Logger // default slog.Default()
	// OnListen is for tests only: called once the cluster listener is
	// bound, before it serves.
	OnListen func(addr net.Addr)
	// OnHealthListen is for tests only: called once the health listener
	// (Config.HealthListen) is bound, before it serves.
	OnHealthListen func(addr net.Addr)

	// For this package's tests only: they adjust the replication options
	// prepareReplication builds (a writer's stream cap and chunk hook, a
	// follower's reconciliation period and commit hook).
	tuneWriter   func(*repl.WriterOptions)
	tuneFollower func(*repl.FollowerOptions)
	// caddyDial, for this package's tests only, is the intake's dial to this
	// node's own Caddy instead of the loopback intake port.
	caddyDial func(ctx context.Context) (net.Conn, error)
	// healthReturn, for this package's tests only, runs as the health loop
	// returns: a test holds the loop there to see that Done waits for it.
	healthReturn func()
}

// maxHeaderBytes is the cluster listener's header limit: a forward carries
// the visitor's headers, which Caddy takes up to 1 MiB.
const maxHeaderBytes = 1 << 20

// listenerIdleTimeout is how long the cluster listener keeps an idle
// connection open.
const listenerIdleTimeout = 2 * time.Minute

// Role is what a node does in its cluster.
type Role int

const (
	RoleFollower Role = iota
	RoleWriter
)

func (r Role) String() string {
	if r == RoleWriter {
		return "writer"
	}
	return "follower"
}

// Node is one member of a cluster: its identity, its state and its listener.
type Node struct {
	dir   string
	cfg   Config
	o     Options
	id    Identity
	ca    *pki.CA
	store *StateStore
	mux   *http.ServeMux
	cli   *Client

	peers peerBook
	done  chan struct{} // closed once Start's listener and poll loop have ended
	// polled is closed after the first poll of the loop, so a caller can wait
	// for a started node to have settled.
	polled     chan struct{}
	polledOnce sync.Once

	mu         sync.Mutex
	cancel     context.CancelFunc // ends the loops Start runs
	removeOnce sync.Once
	refusals   int // consecutive rounds the writer refused this node
	wasWriter  atomic.Bool

	// cur is the cluster state the hot paths read (InRotation): set at
	// Open, by every write of this node's StateStore, and from the file
	// after every poll round (a change by the CLI, another process).
	cur atomic.Pointer[State]
	// progress is the follower's replication progress; prepareReplication
	// sets it on a follower before Start. Nil reads as no progress at all.
	progress func() repl.Progress
	// decided is the hot paths' Currency, decided at most decideEvery ago
	// against the cur it holds; decideMu lets one caller decide afresh.
	decided  atomic.Pointer[decision]
	decideMu sync.Mutex

	// follower is the role at Open, fixed for the process: a role change
	// ends the node (Ended) and the process starts again in its new role.
	follower bool
	// The replication side, set by prepareReplication before Start: the
	// writer's journal and routes, or a follower's replicator. Closed once
	// everything Start and spawn ran has ended.
	journal    *journal.Journal
	replWriter *repl.Writer
	replica    *repl.Follower
	prepared   bool
	// replStarted: startReplication ran, so the core has (or is about to
	// have) read .secret; a replaced one then ends the node.
	replStarted atomic.Bool
	// secretAtStart is a follower's .secret as startReplication read it,
	// before replStarted: what the core loads (loadedSecret).
	secretAtStart atomic.Pointer[[]byte]

	// The serving side, set by prepareServing before Start: the forward
	// client and the Forwarder over it, and the intake, which answers only
	// once forwardAttached (AttachForward). peerToken is made at Open, per
	// process; it is never logged or written to disk.
	peerToken       string
	fwdCli          *Client
	forwarder       *forward.Forwarder
	intake          *forward.Intake
	forwardAttached atomic.Bool
	// hits is the host the writer's hits and salt routes hand to, nil until
	// AttachHits (hits.go).
	hits atomic.Pointer[hitsHost]
	// certs is the writer's side of Caddy's storage, set by prepareServing
	// on the writer; nil on a follower, which relays (serving.go).
	certs *certstore.Writer
	// storage is what StorageHandler hands each request to: the writer's
	// local protocol or a follower's relay, set at the end of
	// prepareServing; nil before (serving.go).
	storage atomic.Pointer[storageSide]
	// edgeReady: serve() said this node's Caddy listens (EdgeReady). The
	// health listener answers 503 on both paths until then (health.go).
	edgeReady atomic.Bool

	// runCtx is Start's context (under mu); spawn runs tasks on it, counted
	// in bg, and Done waits for them. bgClosed (under mu) refuses new ones
	// once the node is ending.
	runCtx   context.Context
	bg       sync.WaitGroup
	bgClosed bool

	// ended yields why this node ended in its role, once, then closes.
	ended   chan error
	endOnce sync.Once
	// roleMu guards the demotion: onDemote, and whether the role changed
	// and this writer was demoted.
	roleMu      sync.Mutex
	onDemote    func()
	roleChanged bool
	demoted     bool
}

// Open loads the node's identity and CA and checks that the state lists this
// node with the fingerprint of its certificate.
func Open(dataDir string, cfg Config, o Options) (*Node, error) {
	if o.PollEvery <= 0 {
		o.PollEvery = 10 * time.Second
	}
	if o.PeerTimeout <= 0 {
		o.PeerTimeout = 5 * time.Second
	}
	if o.ReadTimeout <= 0 {
		o.ReadTimeout = 30 * time.Second
	}
	if o.StaleAfter <= 0 {
		o.StaleAfter = DefaultStaleAfter
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	// A folder that left its cluster (or was removed from it) is never a node
	// again, whatever state file it still holds.
	if _, err := os.Stat(abs(dataDir, LeftFile)); err == nil {
		return nil, ErrLeft
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	id, err := LoadIdentity(dataDir)
	if err != nil {
		return nil, err
	}
	// The cluster id names the instance to its licence: an id file of
	// another cluster is foreign data, never overwritten here.
	haveID := false
	switch cid, err := ReadID(dataDir); {
	case err == nil:
		if cid != id.ClusterID {
			return nil, ErrIDMismatch
		}
		haveID = true
	case !errors.Is(err, os.ErrNotExist):
		return nil, err
	}
	ca, err := LoadCA(dataDir)
	if err != nil {
		return nil, err
	}
	store := NewStateStore(dataDir)
	store.Now = o.Now
	st, err := store.Current()
	if errors.Is(err, ErrNoCluster) {
		return nil, ErrNotMember
	}
	if err != nil {
		return nil, err
	}
	if !st.Lists(id.NodeID, pki.Fingerprint(id.Cert)) {
		return nil, ErrNotMember
	}
	follower := st.Writer != id.NodeID
	// A follower gets the id from the writer (SyncUnits). A writer never
	// makes one: a new id would orphan the licence bound to the old one.
	if !follower && !haveID {
		return nil, fmt.Errorf("cluster: %s is missing; restore it from a backup", IDFile)
	}
	tok := make([]byte, 32)
	if _, err := rand.Read(tok); err != nil {
		return nil, err
	}
	store.self = &selfRef{id: id.NodeID, fingerprint: pki.Fingerprint(id.Cert)}
	n := &Node{dir: dataDir, cfg: cfg, o: o, id: id, ca: ca, store: store, mux: http.NewServeMux(),
		done: make(chan struct{}), polled: make(chan struct{}), follower: follower, ended: make(chan error, 1),
		peerToken: hex.EncodeToString(tok)}
	n.setCur(st)
	store.onStored = n.setCur
	n.cli = n.newClient(clientOptions{})
	n.mux.Handle("POST "+PollPath, http.HandlerFunc(n.handlePoll))
	n.mux.Handle("POST "+LeavePath, http.HandlerFunc(n.handleLeave))
	return n, nil
}

// Self returns this node's identity.
func (n *Node) Self() Identity { return n.id }

// State returns the cluster state as it is on disk now.
func (n *Node) State() (State, error) { return n.store.Current() }

// Role is the writer when the state names this node as writer.
func (n *Node) Role() (Role, error) {
	st, err := n.store.Current()
	if err != nil {
		return RoleFollower, err
	}
	if _, ok := st.Node(n.id.NodeID); !ok {
		return RoleFollower, ErrNotMember
	}
	if st.Writer == n.id.NodeID {
		return RoleWriter, nil
	}
	return RoleFollower, nil
}

// Handle registers a handler behind the peer gate.
func (n *Node) Handle(pattern string, h http.Handler) { n.mux.Handle(pattern, h) }

// Client returns the mutual-TLS client for calling other members.
func (n *Node) Client() *Client { return n.cli }

func (n *Node) tlsConfig() *tls.Config {
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{n.id.TLSCertificate(n.ca.Cert)},
		ClientAuth:   tls.VerifyClientCertIfGiven,
		ClientCAs:    n.ca.Pool(),
		Time:         n.o.Now,
	}
}

// Serve serves the cluster protocol on ln until ctx ends.
func (n *Node) Serve(ctx context.Context, ln net.Listener) error {
	srv := &http.Server{
		Handler:           n.handler(),
		TLSConfig:         n.tlsConfig(),
		ReadHeaderTimeout: 10 * time.Second,
		// Without it a client that trickles a body holds the connection for
		// good: net/http reads up to 256 KiB of the body of a request a
		// handler refused. A route may lift it (ResponseController).
		ReadTimeout:    n.o.ReadTimeout,
		IdleTimeout:    listenerIdleTimeout,
		MaxHeaderBytes: maxHeaderBytes,
		// HTTP/1.1 only: an empty map switches HTTP/2 off.
		TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){},
		ErrorLog:     slog.NewLogLogger(n.o.Logger.Handler(), slog.LevelWarn),
	}
	stopped := make(chan struct{})
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		select {
		case <-ctx.Done():
			sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if srv.Shutdown(sctx) != nil {
				srv.Close()
			}
		case <-stopped:
		}
	}()
	err := srv.ServeTLS(ln, "", "")
	// "Serve returned" means stopped: wait for the shutdown to drain.
	close(stopped)
	<-drained
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Done is closed once the node's listener and poll loop, started by Start,
// have both ended: the context ended or the node was removed.
func (n *Node) Done() <-chan struct{} { return n.done }

// removed makes this node act as one the cluster no longer lists: the left
// marker is written when the folder still holds a cluster state and no marker
// yet (so Open refuses the folder from now on), the listener closes and Done
// closes. A folder that already left, whose state is gone (a last writer that
// turned cluster mode off) or whose node.json is gone gets no marker: a
// missing identity is not a removal, and the marker would send the operator
// to empty a folder that may hold the cluster's data.
func (n *Node) removed() {
	n.removeOnce.Do(func() {
		wasWriter := n.wasWriter.Load()
		if st, err := n.store.Current(); err == nil && st.Writer == n.id.NodeID {
			wasWriter = true
		}
		err := withNodeLock(n.dir, func() error {
			if has, err := fileExists(abs(n.dir, LeftFile)); err != nil || has {
				return err
			}
			if has, err := fileExists(abs(n.dir, StateFile)); err != nil || !has {
				return err
			}
			if has, err := fileExists(abs(n.dir, NodeFile)); err != nil {
				return err
			} else if !has {
				n.o.Logger.Error("cluster: this node's identity (cluster/node/node.json) is missing; the node ends, but no left marker is written")
				return nil
			}
			b, err := encodeLeft(LeftMarker{ClusterID: n.id.ClusterID, NodeID: n.id.NodeID, Name: n.id.Name, LeftAt: n.o.Now()})
			if err != nil {
				return err
			}
			return writeDurable(abs(n.dir, LeftFile), b)
		})
		if err != nil {
			n.o.Logger.Error("cluster: cannot write the left marker", "error", err)
		}
		n.mu.Lock()
		cancel := n.cancel
		n.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		if wasWriter {
			n.o.Logger.Error("cluster: this node was the cluster's WRITER and now acts as removed; the operator must check the cluster state before anything else")
		} else {
			n.o.Logger.Info("this node is no longer a member of the cluster; the cluster listener is closing")
		}
		n.end(fmt.Errorf("this node left cluster %s", n.id.ClusterID))
	})
}

func fileExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

// gone reports whether the node's identity or its state was removed from
// disk (a leave): the node ends itself.
func (n *Node) gone() bool {
	for _, f := range []string{NodeFile, StateFile} {
		if has, err := fileExists(abs(n.dir, f)); err == nil && !has {
			return true
		}
	}
	return false
}

// recordSelf lets the writer list this node's own version and address.
func (n *Node) recordSelf() {
	if err := n.recordReported(n.id.NodeID, n.o.Version, n.cfg.Address); err != nil {
		n.o.Logger.Error("cluster: cannot record this node's version and address", "error", err)
	}
}

// Start records the writer's own version and address, then listens on
// cfg.Listen and polls the other members, in the background; it never blocks
// and is called once. A port that cannot be bound is logged and retried every
// PollEvery until ctx ends. With cfg.HealthListen set it also runs the health
// listener (health.go), which ends with ctx and which Done waits for.
func (n *Node) Start(ctx context.Context) {
	n.start(ctx, func() (net.Listener, error) { return net.Listen("tcp", n.cfg.Listen) })
}

func (n *Node) start(ctx context.Context, bind func() (net.Listener, error)) {
	ctx, cancel := context.WithCancel(ctx)
	n.mu.Lock()
	n.cancel = cancel
	n.runCtx = ctx
	n.mu.Unlock()
	n.recordSelf()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); n.listenLoop(ctx, bind) }()
	go func() { defer wg.Done(); n.pollLoop(ctx) }()
	if n.cfg.HealthListen != "" {
		wg.Add(1)
		go func() { defer wg.Done(); n.healthLoop(ctx) }()
	}
	go func() {
		wg.Wait()
		cancel()
		// What spawn started ends with ctx; only then is the replication
		// side closed, and Done closed after it.
		n.mu.Lock()
		n.bgClosed = true
		n.mu.Unlock()
		n.bg.Wait()
		n.closeReplication()
		close(n.done)
	}()
}

// spawn runs fn in the background on Start's context; Done waits for it. It
// reports false, and runs nothing, before Start or once the node is ending.
func (n *Node) spawn(fn func(ctx context.Context)) bool {
	n.mu.Lock()
	ctx := n.runCtx
	if ctx == nil || n.bgClosed {
		n.mu.Unlock()
		return false
	}
	n.bg.Add(1)
	n.mu.Unlock()
	go func() {
		defer n.bg.Done()
		fn(ctx)
	}()
	return true
}

// Ended yields why this node ended in its role, once, then closes: it left
// the cluster or was removed, or the cluster's writer changed so that this
// node's role is no longer the one it opened with. It yields nothing when
// the run's context ends.
func (n *Node) Ended() <-chan error { return n.ended }

func (n *Node) end(err error) {
	n.endOnce.Do(func() {
		n.ended <- err
		close(n.ended)
	})
}

// Drain waits up to d for the node to be done after the run's context
// ended: the cluster listener's in-flight requests answered, the poll loop
// and the replication stopped, the journal closed.
func (n *Node) Drain(d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-n.done:
	case <-t.C:
	}
}

// Follower reports whether this node opened as a follower: the role at
// Open, fixed for the process. With InRotation, *Node is what the core's
// serving gate asks (ext.ClusterNode).
func (n *Node) Follower() bool { return n.follower }

// Serves reports whether this node may serve the site viewID from its own
// copy (ext.ClusterNode): the writer serves every site, a follower none
// whose unit keeps failing to apply. O(1), memory
// only.
func (n *Node) Serves(viewID string) bool {
	return n.replica == nil || n.replica.Serves(viewID)
}

// SetOnDemote sets what runs when this writer finds itself a follower,
// before Ended yields: it stops every writer of the process. Set after the
// demotion was seen, it runs at once.
func (n *Node) SetOnDemote(fn func()) {
	n.roleMu.Lock()
	n.onDemote = fn
	demoted := n.demoted
	n.roleMu.Unlock()
	if demoted && fn != nil {
		fn()
	}
}

// checkRole ends the node once the state in memory gives it another role
// than the one it opened with. A writer that became a follower runs
// onDemote first, so nothing writes a replicated unit any more.
func (n *Node) checkRole() {
	st := n.cur.Load()
	if isWriter := st != nil && st.Writer == n.id.NodeID; st == nil || isWriter == !n.follower {
		return // the role it opened with
	}
	n.roleMu.Lock()
	if n.roleChanged {
		n.roleMu.Unlock()
		return
	}
	n.roleChanged = true
	n.demoted = !n.follower
	demote := n.onDemote
	n.roleMu.Unlock()
	if !n.follower && demote != nil {
		demote()
	}
	name := st.Writer
	if e, ok := st.Node(st.Writer); ok {
		name = e.Name
	}
	n.o.Logger.Warn("cluster: this node's role changed; it ends to start again", "writer", name, "epoch", st.Epoch)
	n.end(fmt.Errorf("the cluster's writer is now %s (epoch %d); this node ends to start again in its new role", name, st.Epoch))
}

func (n *Node) listenLoop(ctx context.Context, bind func() (net.Listener, error)) {
	for {
		ln, err := bind()
		if err == nil {
			n.setListenError("")
			if n.o.OnListen != nil {
				n.o.OnListen(ln.Addr())
			}
			err = n.Serve(ctx, ln)
			// Serve returns nil only after a shutdown, which only the
			// context starts.
			if ctx.Err() != nil || err == nil {
				return
			}
			// A dead listener must not leave the node half-alive: bind again.
			n.o.Logger.Error("cluster listener stopped; binding again", "address", n.cfg.Listen, "error", err)
		} else {
			n.o.Logger.Error("cluster listener cannot bind", "address", n.cfg.Listen, "error", err)
		}
		n.setListenError(err.Error())
		select {
		case <-ctx.Done():
			return
		case <-time.After(n.o.PollEvery):
		}
	}
}

func (n *Node) pollLoop(ctx context.Context) {
	for {
		if r, err := n.Role(); err == nil {
			n.wasWriter.Store(r == RoleWriter)
		}
		err := n.PollOnce(ctx)
		n.polledOnce.Do(func() { close(n.polled) })
		switch {
		case ctx.Err() != nil:
			return
		case errors.Is(err, ErrLeft), errors.Is(err, ErrNotMember), n.gone():
			n.removed()
			return
		case err != nil:
			n.o.Logger.Warn("cluster poll failed", "error", err)
		}
		// A removal within the round ended the node already.
		if ctx.Err() == nil {
			n.checkRole()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(n.o.PollEvery):
		}
	}
}
