//go:build ee

package cluster

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ittrail/sitebin.io/internal/ext"
)

// The writer gate (ext.ClusterWriter): the core asks
// AdmitWrite before every request the route table gives the writer, and
// this node's switchover (handover.go) decides the answer. The phase of the
// switchover and the count of the requests admitted here change under one
// mutex, so a request admitted just as the switchover turns to
// holding is counted, and the drain waits for it, or it is held: never
// both, never neither.

// *Node is the writer gate the core asks (internal/httpapi's clustergate.go
// finds it by assertion).
var _ ext.ClusterWriter = (*Node)(nil)

// swPhase is where this node's switchover stands.
type swPhase int

const (
	swIdle swPhase = iota
	swHolding
	swPaused
	swFrozen
	swPreparing
	swPrepared
	swConfirming
	swConfirmed
	swReady
	swDone
	swUnknown
	swAborted
)

// String is the step's name, as the log, HandoverFile and the status say it.
func (p swPhase) String() string {
	switch p {
	case swHolding:
		return "holding"
	case swPaused:
		return "paused"
	case swFrozen:
		return "frozen"
	case swPreparing:
		return "preparing"
	case swPrepared:
		return "prepared"
	case swConfirming:
		return "confirming"
	case swConfirmed:
		return "confirmed"
	case swReady:
		return "ready"
	case swDone:
		return "done"
	case swUnknown:
		return "unknown"
	case swAborted:
		return "aborted"
	}
	return "idle"
}

// holds reports whether AdmitWrite holds a request in this phase: from
// holding to confirmed, and while the outcome is unknown.
func (p swPhase) holds() bool {
	return p >= swHolding && p <= swConfirmed || p == swUnknown
}

// defersRole reports whether checkRole leaves the node running in this
// phase: from frozen to ready, and while the outcome is unknown. The
// Offer, or a poll-back that adopted E + 1, must not end the node before
// done.
func (p swPhase) defersRole() bool {
	return p >= swFrozen && p <= swReady || p == swUnknown
}

// switchState is this node's switchover, on the writer. Under mu: the
// phase, the requests AdmitWrite admitted whose done has not run, whether a
// switch runs (from its checks to its end; done keeps it) and how many were
// claimed in this process, the hooks, the status, and changed, which is
// closed and replaced on every change of the phase or the count. handing is
// true from holding until an abort (Writer, /serve, the Intake),
// reachedReady once the target answered ready (AdmitForward).
type switchState struct {
	mu       sync.Mutex
	phase    swPhase
	admitted int
	claimed  bool
	claims   uint64
	hooks    HandoverHooks
	hooksSet bool // SetHandoverHooks ran; until then every switch is refused
	status   HandoverStatus
	changed  chan struct{}

	handing      atomic.Bool
	reachedReady atomic.Bool
}

// notifyLocked wakes everyone waiting for a change. Callers hold mu.
func (s *switchState) notifyLocked() {
	if s.changed != nil {
		close(s.changed)
	}
	s.changed = make(chan struct{})
}

// changedLocked is the channel the next change closes. Callers hold mu.
func (s *switchState) changedLocked() <-chan struct{} {
	if s.changed == nil {
		s.changed = make(chan struct{})
	}
	return s.changed
}

// switchDefersRole reports whether this node's switchover keeps checkRole
// from acting now. checkRole asks it under roleMu: the lock order is
// roleMu, then the switchover's mu.
func (n *Node) switchDefersRole() bool {
	n.sw.mu.Lock()
	defer n.sw.mu.Unlock()
	return n.sw.phase.defersRole()
}

// holdingFor reports whether this node's running switchover holds writes
// and goes to the node id.
func (n *Node) holdingFor(id string) bool {
	n.sw.mu.Lock()
	defer n.sw.mu.Unlock()
	return n.sw.phase.holds() && n.sw.status.Target == id
}

// handingTo reports whether this node's switchover goes to the node id, from
// its holding until this node ends, or the switchover aborts.
func (n *Node) handingTo(id string) bool {
	n.sw.mu.Lock()
	defer n.sw.mu.Unlock()
	return n.sw.phase >= swHolding && n.sw.phase != swAborted && n.sw.status.Target == id
}

// Writer reports whether this node is the writer of the current epoch and
// takes writes now (ext.ClusterWriter): the writer the state in memory
// names, unless a switchover of its own is past holding and not aborted.
// So the hits, salt and storage routes answer 503 NOT_READY from holding
// on, and the certstore fence and the gated loops stop.
func (n *Node) Writer() bool { return n.writerNow() && !n.sw.handing.Load() }

// admitTick is how often a held request looks again, besides a change.
const admitTick = 50 * time.Millisecond

// AdmitWrite is the writer gate (ext.ClusterWriter):
//   - no switchover (or an aborted one) on the writer: the request is
//     counted and handled here, and done uncounts it;
//   - no switchover on a node the state no longer names (a demotion
//     without a handover): refused;
//   - from holding to confirmed, and while the outcome is unknown: held
//     until the phase changes, then decided again, for at most holdMax from
//     arrival by the node's clock or the process's, and until ctx ends;
//     then refused;
//   - ready, or done once ready was reached: forwarded to the new writer;
//   - anything else (done without ready): refused.
//
// done is never nil and may be called more than once.
func (n *Node) AdmitWrite(ctx context.Context) (ext.Admission, func()) {
	nop := func() {}
	start, began := n.o.Now(), time.Now()
	var tick *time.Ticker
	defer func() {
		if tick != nil {
			tick.Stop()
		}
	}()
	for {
		n.sw.mu.Lock()
		ph := n.sw.phase
		switch {
		case ph == swIdle || ph == swAborted:
			if !n.writerNow() {
				n.sw.mu.Unlock()
				return ext.AdmitRefuse, nop
			}
			if n.o.testAdmitted != nil {
				n.o.testAdmitted() // under mu, before the count
			}
			n.sw.admitted++
			n.sw.mu.Unlock()
			var once sync.Once
			return ext.AdmitHere, func() {
				once.Do(func() {
					n.sw.mu.Lock()
					n.sw.admitted--
					if n.sw.phase.holds() {
						n.sw.notifyLocked() // a drain waits for the count
					}
					n.sw.mu.Unlock()
				})
			}
		case ph == swReady || (ph == swDone && n.sw.reachedReady.Load()):
			n.sw.mu.Unlock()
			return ext.AdmitForward, nop
		case !ph.holds():
			n.sw.mu.Unlock()
			return ext.AdmitRefuse, nop
		}
		changed := n.sw.changedLocked()
		n.sw.mu.Unlock()
		if n.since(start, began, n.switchHoldMax()) {
			return ext.AdmitRefuse, nop
		}
		if tick == nil {
			tick = time.NewTicker(admitTick)
		}
		select {
		case <-ctx.Done():
			return ext.AdmitRefuse, nop
		case <-changed:
		case <-tick.C:
		}
	}
}
