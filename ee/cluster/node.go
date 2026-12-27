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
	"maps"
	"net"
	"net/http"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/certstore"
	"github.com/ittrail/sitebin.io/ee/cluster/forward"
	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/ee/cluster/pki"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/ee/cluster/wire"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/ids"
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
	// leaves the rotation, and so does one that compares its copy with a
	// writer that started again for as long, counted from the last answer
	// before (default DefaultStaleAfter, 1 h). Boot sets it from
	// SITEBIN_CLUSTER_STALE_AFTER when that is set.
	StaleAfter time.Duration
	Now        func() time.Time
	Logger     *slog.Logger // default slog.Default()
	// OnListen is for tests only: called once the cluster listener is
	// bound, before it serves.
	OnListen func(addr net.Addr)
	// OnHealthListen is for tests only: called once the health listener
	// (Config.HealthListen) is bound, before it serves.
	OnHealthListen func(addr net.Addr)
	// OnPending runs when a writer's start has waited in its start check
	// for pendingContainersAfter, and again every minute of the wait
	// until it returns nil: the provider removes the node's containers
	// there, and makes sure they start again once the node is the writer.
	// The wait goes on whatever it returns.
	OnPending func(ctx context.Context) error
	// BeforeSetAside runs on a follower's start right before the set-aside
	// copies what this node wrote as a writer the cluster did not keep,
	// and only when there is something to copy, which a node
	// holds only once it was a writer: the provider removes the node's
	// containers, the unlabelled included, so that no app writes into what
	// is copied. Its error stops Boot with nothing copied and nothing
	// removed. Nil does nothing.
	BeforeSetAside func(ctx context.Context) error

	// AfterHandover runs on a follower's start when the last epoch this node
	// wrote ended in a switchover, so its databases are complete, and before
	// anything is copied. An error is logged and the node copies them again;
	// the sites a dbreplica.SiteErrors in it names are not copied until they
	// are settled. known is DatabasesKnown: a site it has an error for stays as it
	// is. Nil does nothing.
	AfterHandover func(ctx context.Context, known func(site string) error) error

	// ContainersOff says that containers are off on this node
	// (SITEBIN_CONTAINERS). Then nothing moves a database from its replica into
	// its site's files once the node is the writer, and what the node says of
	// the site names the setting.
	ContainersOff bool

	// DatabaseCheck is what a handover to this node asks until SetDatabaseCheck
	// says what: the listener answers before anybody looks after the replicas
	// here, and nobody may take that for databases that are in order. Boot's
	// caller sets it to one that answers ErrDatabasesNotReady. Nil: no database
	// here has a replica that anybody starts.
	DatabaseCheck func(ctx context.Context) error

	// ComposeServices reads a site's compose file, for a site that has run and
	// whose meta.json does not say with what. Nil: nobody knows then which
	// databases it has, and a writer holds the site back.
	ComposeServices ComposeServices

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
	// fingerprint, for this package's tests only, is the configuration
	// fingerprint of a node opened without Boot, which computes its own.
	fingerprint Fingerprint

	// testHold makes a switchover's named steps wait while TestHoldFile
	// names them (testhold.go). Boot turns it on when
	// SITEBIN_CLUSTER_TEST_HOLD is set; it is for testing only.
	testHold bool
	// For this package's tests only (handover_target.go): handoverMax, when
	// it answers more than 0, replaces handoverPrepareMax as the bound of a
	// prepare's catch-up; promote, when set, runs in place of a claimed
	// confirm's Promote and is handed the real call, to delay it or to
	// inject a failure; confirmRead runs once a confirm's first state read
	// found no commit, before it looks at the record; confirmWaits runs when
	// a confirm starts waiting for another confirm's claim; noticeServe,
	// when set, runs first on a writer's notice and answers it itself when
	// it reports true, as a node that does not know the notice, one that
	// fails or one that never answers would.
	// copySize, when set, measures a kept copy instead of dbreplica.CopySize
	// (tests).
	copySize     func(dataDir, site, folder, data string) (int64, error)
	handoverMax  func() time.Duration
	promote      func(real func() (State, error)) (State, error)
	confirmRead  func()
	confirmWaits func()
	noticeServe  func(http.ResponseWriter, *http.Request) bool
	// For this package's tests only (handover.go, admit.go): testHoldMax
	// and testDrainLead, when more than 0, replace the switchover's holdMax
	// and drainLead; testAdmitted runs in AdmitWrite under the switchover's
	// mutex once a request is to be admitted here, before it is counted: a
	// test that blocks in it shows that the turn to holding waits for the
	// count.
	testHoldMax   time.Duration
	testDrainLead time.Duration
	testAdmitted  func()
	// startChecked, for this package's tests only (returning.go), runs once
	// a writer start decided to write, before it reads the state again.
	startChecked func()
	// testTakePending, for this package's tests only (pending.go), replaces
	// takeMarker for the removal of a waiting writer's PendingFile when a
	// resume ends the wait: a test gives it an error takeMarker can answer
	// but no test folder makes (a folder that cannot be synced).
	testTakePending func(dataDir string) (took bool, err error)
	// testMailEvery, for this package's tests only (mail.go), when more
	// than 0, replaces mailEvery as the period of the mail loop.
	testMailEvery time.Duration
	// testHeldEvery, for this package's tests only, when more than 0, replaces
	// heldEvery as the period of the rounds that go over the sites a writer holds
	// back and over the ones this node does not know (held.go, olderversion.go).
	testHeldEvery time.Duration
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
	dir string
	cfg Config
	o   Options
	id  Identity
	ca  atomic.Pointer[nodeCA] // never nil after Open (setCA)
	// telling: this writer tells the members of a removal (PollRequest.Fetch).
	telling atomic.Bool
	store   *StateStore
	mux     *http.ServeMux
	cli     *Client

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
	// run names this Open in peers.json (Peers.Run), and starting is set
	// while a writer start's check runs (Peers.Starting): the CLI tells
	// from them that a process that started again is past its start check.
	run      string
	starting atomic.Bool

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
	// trust is what this process knows of the node's own database replicas
	// (olderversion.go).
	trust *replicaTrust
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
	// streams are the connections to projects' databases over the cluster
	// link, on either side (dbstream.go).
	streams databaseStreams
	// edgeReady: serve() said this node's Caddy listens (EdgeReady). The
	// health listener answers 503 on both paths until then (health.go).
	edgeReady atomic.Bool
	// stopping: this process was asked to stop (Stopping); stopServed, set
	// before it, whether /serve then answered 200 or 404 (stopping.go).
	stopping, stopServed atomic.Bool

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
	// and this writer was demoted; and handoverAnswering, the confirms
	// between their promotion and their answer (handover_target.go), which
	// checkRole waits for.
	roleMu            sync.Mutex
	onDemote          func()
	roleChanged       bool
	demoted           bool
	handoverAnswering int

	// What this node reports about itself in its polls. fp is
	// its configuration fingerprint, set once before Start (Boot computes
	// it); uid and gid are the process's, nil where the platform has none.
	fp       Fingerprint
	uid, gid *int
	report   selfReport
	// formerWriter: this follower was a writer before (FormerWriter). Boot
	// sets it before Start; it is only read after.
	formerWriter bool

	// The target's side of a switchover (handover_target.go): one record
	// per handover W prepared here, by id, tombstones included; whether a
	// prepare is catching up; and the timer that removes what time ends.
	handoverMu    sync.Mutex
	handovers     map[string]*handoverRecord
	preparing     bool
	handoverTimer *time.Timer
	// The target's drain, under handoverMu (handover_target.go): until when
	// the writer's notice holds it, by the node's clock; tookOver once this
	// follower learned it is the writer (a confirm committed here, or the
	// state named it: learnedWriter); draining while a notice holds, a handover
	// runs here or tookOver, which /serve reads; since when, by the node's
	// clock and the process's; drainWaits when /serve answered 200 just
	// before, so that the end waits drainLead; and the timer that checks
	// the role again once it has.
	noticeUntil        time.Time
	tookOver           bool
	draining           atomic.Bool
	drainAt, drainReal time.Time
	drainWaits         bool
	drainTimer         *time.Timer

	// The writer's side of a switchover (handover.go, admit.go): its phase,
	// the requests the writer gate admitted, and the hooks that pause and
	// freeze the process.
	sw switchState

	// mail is the operator's mail (mail.go): the mailer, this process's
	// start, and the episodes mailed.
	mail mailState

	// held is what the writer remembers of the sites it holds back from the
	// followers (held.go).
	held heldBook
	// kept is what this process remembers of the database copies that are out of
	// use here (keptcopies.go).
	kept keptBook
}

// selfReport is the changing part of this node's report, and what it heard
// of the writer's configuration.
type selfReport struct {
	mu           sync.Mutex
	imageWarning string
	setAside     []SetAsideSummary
	// writerFP is the fingerprint the writer writerFrom answered with.
	writerFP   Fingerprint
	writerFrom string
	db         databaseBook
	// pollBack is when this node last polled each member back at once.
	pollBack map[string]time.Time
}

// Fingerprint is this node's configuration fingerprint (fingerprint.go), a
// copy: Boot computes it once, before the provider's Init unsets anything.
// A node opened otherwise, as the CLI opens one, has none.
func (n *Node) Fingerprint() Fingerprint { return maps.Clone(n.fp) }

// WriterFingerprint is the fingerprint the writer the state in memory names
// answered this node's last poll of it with. ok is false while none is
// known: no answer yet, an answer without one, or one from a writer the
// state no longer names. On the writer it is its own.
func (n *Node) WriterFingerprint() (Fingerprint, bool) { return n.writerFingerprint(n.cur.Load()) }

// writerFingerprint is WriterFingerprint for the writer st names.
func (n *Node) writerFingerprint(st *State) (Fingerprint, bool) {
	if st == nil {
		return nil, false
	}
	if st.Writer == n.id.NodeID {
		return maps.Clone(n.fp), len(n.fp) > 0
	}
	n.report.mu.Lock()
	defer n.report.mu.Unlock()
	if n.report.writerFrom != st.Writer || len(n.report.writerFP) == 0 {
		return nil, false
	}
	return maps.Clone(n.report.writerFP), true
}

// noteWriterFingerprint records the fingerprint the writer answered a poll
// with. One that is not a fingerprint's shape is none.
func (n *Node) noteWriterFingerprint(writer string, fp Fingerprint) {
	if !validFingerprint(fp) {
		fp = nil
	}
	n.report.mu.Lock()
	n.report.writerFP, n.report.writerFrom = maps.Clone(fp), writer
	n.report.mu.Unlock()
}

// SetImageWarning sets what the image pre-pull found missing: it is in this
// node's Currency as a warning, and never costs promotability or rotation.
// "" clears it.
func (n *Node) SetImageWarning(msg string) {
	n.report.mu.Lock()
	n.report.imageWarning = msg
	n.report.mu.Unlock()
}

// StartContainersDue reports whether this writer's start owes the
// cluster's container projects a restart: StartContainersFile, which
// Promote writes with the epoch that made this node the writer, is there.
// A marker that cannot be read is logged and reads as not due; it stays,
// and the next start asks again.
func (n *Node) StartContainersDue() bool {
	ok, err := readMarker(n.dir, StartContainersFile, nil)
	if err != nil {
		n.o.Logger.Error("cluster: the container start marker cannot be read; the projects are not started again on this start", "error", err)
		return false
	}
	return ok
}

// StartContainersDone removes StartContainersFile, under the node lock, once
// the restart it asked for was made, never before: a start that failed
// leaves it for the next one. A marker already gone is no error.
func (n *Node) StartContainersDone() error {
	return withNodeLock(n.dir, func() error {
		_, err := takeMarker(n.dir, StartContainersFile)
		return err
	})
}

// MarkStartContainers writes StartContainersFile below dataDir, under the
// node lock: the next writer start of the node asks every enabled project
// to start again. OnPending calls it before it removes the node's
// containers.
func MarkStartContainers(dataDir string) error {
	return withNodeLock(dataDir, func() error { return writeMarker(dataDir, StartContainersFile, nil) })
}

// FormerWriter reports whether this follower was a writer before, so that
// its start removes the containers it ran then, and those it ran before it
// was clustered, which carry no node label: its journal held an epoch
// at Boot, or Boot set something aside. False on a writer, and on a node
// Boot did not start.
func (n *Node) FormerWriter() bool { return n.formerWriter }

// imageWarnings is the image warning as Currency.Warnings holds it.
func (n *Node) imageWarnings() []string {
	n.report.mu.Lock()
	defer n.report.mu.Unlock()
	if n.report.imageWarning == "" {
		return nil
	}
	return []string{n.report.imageWarning}
}

// SetSetAside sets the set-asides this node reports in its polls. One its
// peers would refuse (reportableSetAside) is left out, with one WARN line
// that counts them and never names a folder: it would otherwise cost the
// node every poll, and the node that holds set-asides is the one that must
// catch up.
func (n *Node) SetSetAside(s []SetAsideSummary) {
	keep := make([]SetAsideSummary, 0, len(s))
	for _, a := range s {
		if reportableSetAside(a) {
			keep = append(keep, a)
		}
	}
	if left := len(s) - len(keep); left > 0 {
		n.o.Logger.Warn("cluster: set-asides left out of this node's report: a folder name or unit count its peers refuse",
			"count", left)
	}
	n.report.mu.Lock()
	n.report.setAside = keep
	n.report.mu.Unlock()
}

// Ready reports whether this node takes forwards and its Caddy listens:
// AttachForward ran and EdgeReady was said.
func (n *Node) Ready() bool { return n.forwardAttached.Load() && n.edgeReady.Load() }

// readyIn is the ready a poll answers at the state st: Ready, and only from
// a process that opened in the role st gives this node. A switchover's
// target between its commit and its start as the writer is a follower
// process whose state names it the writer: its intake takes no write, so
// it is not ready, and the old writer keeps the writes it holds for the
// process that starts next.
func (n *Node) readyIn(st State) bool {
	return n.Ready() && (st.Writer == n.id.NodeID) == !n.follower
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
	n := &Node{dir: dataDir, cfg: cfg, o: o, id: id, store: store, mux: http.NewServeMux(),
		done: make(chan struct{}), polled: make(chan struct{}), follower: follower, ended: make(chan error, 1),
		peerToken: hex.EncodeToString(tok), fp: maps.Clone(o.fingerprint), run: ids.New(), trust: readTrust(dataDir)}
	if err := n.setCA(ca); err != nil {
		return nil, err
	}
	n.uid, n.gid = processIDs()
	n.mail.start = o.Now()
	n.setCur(st)
	store.onStored = n.setCur
	n.cli = n.newClient(clientOptions{})
	n.mux.Handle("POST "+PollPath, http.HandlerFunc(n.handlePoll))
	n.mux.Handle("POST "+LeavePath, http.HandlerFunc(n.handleLeave))
	n.report.db.check = o.DatabaseCheck
	n.readReplicaNeed()
	return n, nil
}

// Self returns this node's identity.
func (n *Node) Self() Identity { return n.id }

// ReplicasOff reports whether this node was started without database replicas
// (Config.ReplicasOff).
func (n *Node) ReplicasOff() bool { return n.cfg.ReplicasOff }

// State returns the cluster state as it is on disk now.
func (n *Node) State() (State, error) { return n.store.Current() }

// EpochNow is the cluster's epoch now and how it began (KindPromote, ...), from
// the state on disk; 0 while that cannot be told.
func (n *Node) EpochNow() (epoch uint64, kind string) {
	st, err := n.store.Current()
	if err != nil {
		return 0, ""
	}
	for _, e := range slices.Backward(st.History) {
		if e.Epoch == st.Epoch {
			return e.Epoch, e.Kind
		}
	}
	return 0, ""
}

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

// tlsConfig is the cluster listener's. A certificate is not needed to join, so none
// is asked for here (the gate does); one that is presented must pass checkCaller.
func (n *Node) tlsConfig() *tls.Config {
	return &tls.Config{
		MinVersion:     tls.VersionTLS13,
		GetCertificate: n.shownCertificate,
		ClientAuth:     tls.RequestClientCert,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return nil
			}
			return n.checkCaller(cs.PeerCertificates[0])
		},
		Time: n.o.Now,
	}
}

// Serve serves the cluster protocol on ln until ctx ends.
func (n *Node) Serve(ctx context.Context, ln net.Listener) error {
	return n.serveWith(ctx, ln, n.handler())
}

// serveWith serves h on ln over the cluster's TLS until ctx ends, and
// returns once the shutdown drained (at most 5 s; then the connections are
// closed).
func (n *Node) serveWith(ctx context.Context, ln net.Listener, h http.Handler) error {
	srv := &http.Server{
		Handler:           h,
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
	err := srv.ServeTLS(endNoting{ln}, "", "")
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
	if err := n.recordReported(n.id.NodeID, n.o.Version, n.cfg.Address, true); err != nil {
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
	n.spawn(n.endDatabaseStreams)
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
// onDemote first, so nothing writes a replicated unit any more. While a
// handover's confirm promotes this node and answers, it does nothing: the
// confirm checks again once it has answered (handover_target.go). The
// confirm counts itself under roleMu before its promotion, and the count is
// asked under roleMu after the role was read: a role check that read the
// promoted state finds the confirm counted. Nor does it act while this
// node's own switchover is between frozen and ready, or its outcome is
// unknown: the Offer, and a poll-back that adopted the target's epoch,
// leave the writer running until done, which checks again, as an abort does.
// A follower that took over, by a handover or a promotion, and was in
// rotation as its drain began, ends only once the drain has run drainLead:
// the drain's timer checks again then (drainDefersEnd). A writer that
// became a follower ends at once.
func (n *Node) checkRole() {
	st := n.cur.Load()
	if isWriter := st != nil && st.Writer == n.id.NodeID; st == nil || isWriter == !n.follower {
		return // the role it opened with
	}
	if n.drainDefersEnd() {
		return
	}
	n.roleMu.Lock()
	if n.roleChanged || n.handoverAnswering > 0 || n.switchDefersRole() {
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
	// The one line a role change logs here; main's exit line adds the
	// restart policy, and the demotion logs none of its own.
	if !n.follower {
		n.o.Logger.Warn("cluster: this node is no longer the writer; it stops writing and ends to start again as a follower", "writer", name, "epoch", st.Epoch)
	} else {
		n.o.Logger.Warn("cluster: this node is the writer now; it ends to start again as the writer", "epoch", st.Epoch)
	}
	n.end(&roleChange{msg: fmt.Sprintf("the cluster's writer is now %s (epoch %d); this node ends to start again in its new role", name, st.Epoch)})
}

// ErrRoleChanged is what Ended's error wraps when this node's role changed
// (checkRole): the run ends on purpose, for the restart policy to start the
// process again in its new role. It is the core's ext.ErrRoleChanged, so
// that the core, which never imports this package, tells it apart.
var ErrRoleChanged = ext.ErrRoleChanged

// roleChange is checkRole's end: its own text, wrapping ErrRoleChanged.
type roleChange struct{ msg string }

func (e *roleChange) Error() string { return e.msg }
func (e *roleChange) Unwrap() error { return ErrRoleChanged }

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
	pruned := n.o.Now() // Boot pruned the set-asides
	for {
		if now := n.o.Now(); now.Sub(pruned) >= pruneEvery || now.Before(pruned) {
			pruned = now
			if err := pruneDiverged(n.dir, now, n.o.Logger); err != nil {
				n.o.Logger.Warn("cluster: old set-asides could not all be removed", "error", err)
			}
		}
		if r, err := n.Role(); err == nil {
			n.wasWriter.Store(r == RoleWriter)
		}
		res, err := n.pollRound(ctx)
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
		wait := n.o.PollEvery
		if res.adopted && n.cfg.Address == "" {
			wait = 0 // nobody can ask this node what it holds now: it says so at once
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}
