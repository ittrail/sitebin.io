//go:build ee

package cluster

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/internal/ext"
)

// A planned end: the process was asked to stop, by a container restart, an
// upgrade, a host that goes down. The core asks Stopping, and from then on
// /serve answers 404 while everything here runs on: the health listener ends
// last, with the run's context, since a distributor that cuts a node it
// marks down would cut what is still open. The core waits the lead, so that
// new visitors go to another node, lets Caddy finish what is open for at
// most the grace, and ends the run.
//
// A role change, a removal and a failure never come here: they end the run
// at once, as before. So does a planned end of which this node knows that no
// other node covers it: waiting would only lengthen the time nobody is
// served.

// The bounds of SITEBIN_CLUSTER_STOP_GRACE, and its default. Caddy closes a
// connection that moves no byte for a minute, so what is open for longer
// than the default is a transfer still running, or a stream that never ends.
const (
	DefaultStopGrace = 2 * time.Minute
	MinStopGrace     = time.Second
	MaxStopGrace     = time.Hour
)

const (
	// writerStopGrace is the most a writer lets what is open take: once its
	// Caddy takes no new connection, no write reaches it and no app of the
	// cluster answers, from any node, until it is back.
	writerStopGrace = 10 * time.Second
	// streamStopGrace is how long after the lead a follower still relays the
	// writer's answers that have no end of their own (WebSockets, the event
	// streams of clients that listen: forward.EndStreams). They break off
	// then, and their clients come back by themselves, on another node; else
	// one of them would hold every stop for the whole grace. An answer that
	// ends by itself has the grace, an event stream too.
	streamStopGrace = 10 * time.Second
)

var _ ext.ClusterStopping = (*Node)(nil)

// Stopping takes this node out of the rotation for its planned end and
// answers how long that may take (ext.ClusterStopping).
//
//   - lead is drainLead when a distributor may be sending visitors here: the
//     health listener is on, and /serve did not answer 503. Else 0.
//   - grace is the stop grace; on the writer at most writerStopGrace.
//   - Both are 0, and the node ends at once, when the grace is 0, when this
//     node's edge does not run, while a switchover runs here on either side
//     (each second of it is one nobody can write in), and when it is known
//     that no other member serves (nobodyElse).
//
// From here on a follower is not promotable and takes no handover, and a
// writer starts no switchover.
func (n *Node) Stopping() (lead, grace time.Duration) {
	n.stopServed.Store(n.serveStatus() != http.StatusServiceUnavailable)
	n.stopping.Store(true)
	grace = n.cfg.StopGrace
	if grace <= 0 || !n.edgeReady.Load() || n.switching() {
		return 0, 0
	}
	if why := n.nobodyElse(); why != "" {
		n.o.Logger.Warn("cluster: no other node can take this node's visitors, so it stops at once, and what is open on it is cut", "reason", why)
		return 0, 0
	}
	if n.cfg.HealthListen != "" && n.stopServed.Load() {
		lead = n.switchDrainLead()
	}
	if !n.follower {
		grace = min(grace, writerStopGrace)
		n.o.Logger.Warn(fmt.Sprintf("cluster: this node is the writer: until it is back nobody can write and no app answers, so what is open has %s to finish. "+
			"Make another node the writer first (sitebin cluster switch) to stop this one without that", shortDuration(grace)))
		return lead, grace
	}
	if n.forwarder != nil {
		n.spawn(func(ctx context.Context) {
			t := time.NewTimer(lead + streamStopGrace)
			defer t.Stop()
			select {
			case <-ctx.Done():
			case <-t.C:
				n.forwarder.EndStreams()
			}
		})
	}
	return lead, grace
}

// switching reports whether a switchover runs on this node: as its writer,
// or as its target from the notice on until it ended in its new role. A
// switch or a prepare that starts later sees n.stopping, set before this,
// under the same locks.
func (n *Node) switching() bool {
	n.sw.mu.Lock()
	claimed := n.sw.claimed
	n.sw.mu.Unlock()
	if claimed || n.sw.handing.Load() {
		return true
	}
	n.handoverMu.Lock()
	defer n.handoverMu.Unlock()
	return n.draining.Load()
}

// nobodyElse says why no other member serves visitors, and is "" unless that
// is known. Memory only. It is known of a member
//   - whose serving switch is off in the cluster's state; and
//   - that did not answer this node's last poll and has not polled this node
//     for longer than a round of its own takes. One missed answer says
//     little: a node that runs still polls.
//
// What a member last reported of its own rotation decides nothing. It
// reports once a poll round, first as it starts, before its Caddy listens:
// one that has just come back into rotation still looks out of it here, and
// the next node of a rolling restart would cut what is open on it. Draining
// for a member that is out after all costs the lead, and what is open its
// time to finish.
func (n *Node) nobodyElse() string {
	st := n.cur.Load()
	if st == nil {
		return ""
	}
	silent := n.o.Now().Add(-n.o.PollEvery - n.o.PeerTimeout)
	n.peers.mu.Lock()
	defer n.peers.mu.Unlock()
	var why []string
	for _, e := range st.Nodes {
		if e.ID == n.id.NodeID {
			continue
		}
		var p PeerStatus
		if known := n.peers.m[e.ID]; known != nil {
			p = *known
		}
		switch {
		case !e.Serving:
			why = append(why, e.Name+"'s serving switch is off")
		case p.LastError != "" && p.ReportedAt.Before(silent):
			why = append(why, e.Name+" does not answer")
		case e.Address == "" && p.ReportedAt.IsZero(): // never polled either
			why = append(why, e.Name+" has no address and never reported")
		default:
			return ""
		}
	}
	if why == nil {
		return "it is the only member"
	}
	return strings.Join(why, "; ")
}
