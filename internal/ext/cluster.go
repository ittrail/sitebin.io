package ext

import (
	"context"
	"errors"
	"net/http"
	"time"
)

// The cluster seams. Every one is OPTIONAL and asserted: the community build
// registers no provider, a single instance's provider started no node, and
// either way the core runs exactly as a single instance. No store type
// crosses them; units are the store's unit names ("site/<id>", "zones", ...).

// ClusterBooter is OPTIONAL on the Provider, asserted right after Boot
// returned nil. The core uses it only when Clustered is true.
type ClusterBooter interface {
	// Clustered reports whether Boot started a cluster node.
	Clustered() bool
	// Follower reports whether this process serves as a follower: the core
	// then opens the store in follower mode, before anything else.
	Follower() bool
	// UnitChanged is the writer's journal hook, set as the store's change
	// observer (store.OnUnitChanged). It must neither block nor call back
	// into the store.
	UnitChanged(unit string, fast bool)
	// Ended yields one error, then closes: the node left, was removed, or
	// its role changed. The core treats it as the end of the run.
	Ended() <-chan error
	// Drain waits up to d for the cluster listener's in-flight requests
	// after the run's context ended.
	Drain(d time.Duration)
}

// ClusterHost is OPTIONAL on Host: the store's side of replication, for the
// provider of a cluster node.
type ClusterHost interface {
	// SetFollower turns the store's follower mode on (every write refused)
	// or off.
	SetFollower(on bool)
	// ReadUnit runs fn holding the lock that guards a core unit, without
	// marking the unit changed. ok is false, and fn does not run, for a name
	// that is not a core unit.
	ReadUnit(unit string, fn func() error) (ok bool, err error)
}

// ClusterProvider is OPTIONAL on the Provider. Cluster returns a nil
// interface (never a typed nil) on a single instance.
type ClusterProvider interface {
	Cluster() ClusterNode
}

// ClusterNode is what the serving gate asks of this node.
type ClusterNode interface {
	// Follower reports whether this node serves as a follower.
	Follower() bool
	// InRotation reports whether this node may answer the public now.
	InRotation() bool
	// Serves reports whether this node may serve the site viewID from its
	// own copy: a follower answers false while the site's unit keeps
	// failing to apply, and the gate then leaves the site's every address
	// to the writer. Asked for a generated address no site here has, false
	// says that the writer has the site, and the gate does the same. O(1),
	// memory only: authz asks it on every request. The core asks it of a
	// follower only.
	Serves(viewID string) bool
}

// ClusterRouter is OPTIONAL on ClusterNode, asserted by API.SetCluster.
// Without it a follower refuses everything that is the writer's.
type ClusterRouter interface {
	// Forward sends r to the writer of the current epoch and relays its answer
	// to w. An error wrapping ErrWriterUnreachable, and with it the failure's
	// cause (which names nothing the visitor chose): nothing final was
	// written, w is the caller's. A failure after the answer began aborts the
	// response (http.ErrAbortHandler).
	Forward(w http.ResponseWriter, r *http.Request, f Forwarded) error
	// PeerToken: what this node's intake sends its own Caddy as PeerTokenHeader.
	PeerToken() string
}

// ClusterWriter is OPTIONAL on ClusterNode: the writer gate.
// API.SetCluster asserts it on a node that booted as the writer, and asks it
// only there: a follower and a single instance never ask. Without it the
// writer answers every request itself.
type ClusterWriter interface {
	// Writer reports whether this node is the writer of the current epoch and
	// takes writes now: false on a follower, and on a writer handing over or
	// handed over.
	Writer() bool
	// AdmitWrite is asked on a node that booted as the writer, before a request
	// the route table gives the writer is handled. It blocks while this node
	// hands over, at most 15 s and until ctx ends. done is never nil; call it
	// once the answer is complete. In authz the answer is authz's decision
	// only: a container site admitted here is proxied to its app by Caddy
	// after done ran, so done does not cover the app's answer.
	AdmitWrite(ctx context.Context) (a Admission, done func())
}

// ClusterHolds is OPTIONAL on ClusterNode, asserted by API.SetCluster on a
// node that booted as the writer. Without it no site is held back.
type ClusterHolds interface {
	// SiteHeld reports whether this writer holds the site back from the other
	// nodes, because a database of it is not complete in its files here, or
	// because that cannot be told. Such a site stays in container mode: as a
	// file site it would be served without the database, of which another node
	// may have the only copy. It reads the disk, and is asked only when a site is
	// to leave container mode.
	SiteHeld(viewID string) bool
}

// Admission is the writer gate's answer to a request (ClusterWriter.AdmitWrite).
type Admission int

const (
	AdmitHere    Admission = iota // handle it here
	AdmitForward                  // this node handed over: forward it to the writer
	AdmitRefuse                   // the hold ran out, ctx ended, or no handover explains why this node is no longer the writer: the gate's 503
)

// EdgeReady is OPTIONAL on ClusterNode, asserted by serve() once this
// node's edge runs: its Caddy listens, with forwarding already on. Until
// then the node's health listener answers 503 on every path, so that a
// distributor sends no visitor to ports that still refuse connections. It
// changes nothing the serving gate asks (InRotation). A single instance has
// no node, and nothing calls it.
type EdgeReady interface {
	EdgeReady()
}

// ClusterStopping is OPTIONAL on ClusterNode, asserted by serve() when the
// run is asked to end (a signal): a planned end, never a role change, a
// removal or a failure. A single instance has no node, and ends at once.
type ClusterStopping interface {
	// Stopping says this node ends soon and answers how long that may take.
	// From then on its health listener tells the distributor to send it no
	// new visitors, while the serving gate serves on (InRotation). lead is
	// how long everything here keeps running for the distributor to notice;
	// grace is how long after it what is open may take to finish. 0 and 0:
	// waiting serves nobody, so the run ends at once.
	Stopping() (lead, grace time.Duration)
}

// Forwarded is what a follower knows of a request it forwards, beyond the
// request itself.
type Forwarded struct {
	ClientIP string // auth.ClientIP on this node
	Host     string // the Host the visitor sent
	URI      string // the request target the visitor sent (a mount Caddy stripped put back)
}

// ErrWriterUnreachable is what Forward's error wraps when the writer
// answered nothing: the caller still owns the ResponseWriter. The cause it
// wraps too may be the visitor's side, such as a body that could not be
// read; the core tells that from the body itself.
var ErrWriterUnreachable = errors.New("ext: the cluster's writer did not answer")

// ErrRoleChanged is what the run's end (ClusterBooter.Ended) wraps when this
// node's role changed: it ends on purpose, so that its restart policy starts
// it again in the new role. The core logs such an end at WARN, not as a
// failure, and still exits 1. It is the core's own value, so that a
// community build names it too.
var ErrRoleChanged = errors.New("cluster: this node's role changed")

// ClusterHits is OPTIONAL on ClusterNode: a follower's statistics link to the writer.
//
// A follower counts its views and encodes its analytics hits itself, with
// the writer's salt of the day, and sends them in batches of bytes: a batch
// never carries an IP address or a user agent. API.SetCluster asserts it on
// a follower; a follower without it drops its statistics.
type ClusterHits interface {
	HitsSalt(ctx context.Context, date string) ([]byte, error) // the writer's salt of date, made there when missing
	SendHits(ctx context.Context, batch []byte) error          // nil: the writer holds the batch (now or before)
}

// HitsHost is OPTIONAL on Host: the writer's side of followers' statistics.
type HitsHost interface {
	AcceptHits(peer string, batch []byte) error // ErrBadBatch for a batch to drop; applied once per (peer, boot, seq) while the writer runs
	Salt(date string) ([]byte, error)           // an error wrapping analytics' ErrNoSalt (named in a comment only) for a date the writer will not make
}

// ErrBadBatch is AcceptHits's answer for a batch the writer will never
// apply: the sender drops it and goes on with the next one, rather than
// retrying it forever.
var ErrBadBatch = errors.New("ext: not a statistics batch")

// ClusterStorage is OPTIONAL on ClusterNode: Caddy's storage on a cluster
// node, which every node's Caddy reaches through the sitebin storage module.
// Internal mounts StorageHandler at
// /internal/storage/, behind the storage token only this process's Caddy
// holds (API.StorageToken). On the writer it stores,
// deletes and locks on <data>/caddy and journals each key; on a follower it
// hands every request to the writer.
type ClusterStorage interface {
	StorageHandler() http.Handler
}

// PeerTokenHeader carries the writer's peer token from its intake through its
// own Caddy to its backend: a request bearing it was forwarded by a follower,
// and a writer out of rotation still answers it. Caddy removes it before an
// app sees the request.
const PeerTokenHeader = "X-Sitebin-Peer"

// CLIWrites is what the CLI write gate gives a writing command that may
// run. Every field is nil on a single instance.
type CLIWrites struct {
	// Observe hears each unit the command changed.
	Observe func(unit string, fast bool)
	// Finish hands the units to the running writer, then releases the
	// node's CLI lock the gate took. The command calls it once it is done.
	Finish func() error
	// Check is nil while this node is still the writer and no switchover
	// runs, else the refusal; the command's store asks it before every
	// write (store.SetWriteCheck).
	Check func() error
}

// CLIWriteGate is OPTIONAL on the Provider. A writing CLI command asks it
// before it opens the store, and it reads the role from the cluster files
// alone: an error refuses the command (on a follower, a node waiting to
// resume, or during a switchover); else the command runs with what CLIWrites
// gives it.
type CLIWriteGate interface {
	CLIWrites(dataDir string) (CLIWrites, error)
}
