//go:build ee

package cluster

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/pki"
)

// Protocol is the cluster wire protocol version; every response carries it in
// ProtocolHeader.
const Protocol = 1

// ProtocolHeader names the protocol version header.
const ProtocolHeader = "Sitebin-Cluster-Protocol"

var (
	ErrNoAddress = errors.New("cluster: that node has no cluster address")
	ErrNotListed = errors.New("cluster: the peer's certificate is not the one the cluster state lists")
)

// Options tune a node; the zero value is usable.
type Options struct {
	Version     string
	PollEvery   time.Duration // default 10 s
	PeerTimeout time.Duration // default 5 s
	// ReadTimeout bounds reading a whole request on the cluster listener
	// (default 30 s). A route may extend it through ResponseController.
	ReadTimeout time.Duration
	Now         func() time.Time
	Logger      *slog.Logger // default slog.Default()
}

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
	store.self = &selfRef{id: id.NodeID, fingerprint: pki.Fingerprint(id.Cert)}
	n := &Node{dir: dataDir, cfg: cfg, o: o, id: id, ca: ca, store: store, mux: http.NewServeMux(),
		done: make(chan struct{}), polled: make(chan struct{})}
	n.cli = n.newClient()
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
		IdleTimeout:    2 * time.Minute,
		MaxHeaderBytes: 64 << 10,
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
// PollEvery until ctx ends.
func (n *Node) Start(ctx context.Context) {
	n.start(ctx, func() (net.Listener, error) { return net.Listen("tcp", n.cfg.Listen) })
}

func (n *Node) start(ctx context.Context, bind func() (net.Listener, error)) {
	ctx, cancel := context.WithCancel(ctx)
	n.mu.Lock()
	n.cancel = cancel
	n.mu.Unlock()
	n.recordSelf()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); n.listenLoop(ctx, bind) }()
	go func() { defer wg.Done(); n.pollLoop(ctx) }()
	go func() { wg.Wait(); cancel(); close(n.done) }()
}

func (n *Node) listenLoop(ctx context.Context, bind func() (net.Listener, error)) {
	for {
		ln, err := bind()
		if err == nil {
			n.setListenError("")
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
		select {
		case <-ctx.Done():
			return
		case <-time.After(n.o.PollEvery):
		}
	}
}
