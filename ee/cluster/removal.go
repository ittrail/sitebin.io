//go:build ee

package cluster

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/pki"
)

// A removal is complete only once every other member has the new list. One that
// has not still takes the removed node for a member, and would bring it back as the
// next writer. So the running writer tells them at once (watchRemovals), and the
// command waits for them (FinishRemoval) before it asks for the new instance
// secret, for which the writer ends.

const (
	// removalWait is how long a removal waits for the members, and how long the
	// writer asks them again.
	removalWait = 15 * time.Second
	// removalLook is how often the writer looks for a removal and asks again.
	removalLook = time.Second
	// newCAWait is how long a removal then waits for the new CA.
	newCAWait = 5 * time.Second
)

// watchRemovals runs on the writer. The console and the CLI beside it change the
// state on disk: once it says that a node was removed, every member is polled each
// second until it has shown that it has the list. Such a poll says so
// (PollRequest.Fetch), and a member with an older list fetches this one at once.
// Then the CA is replaced, if the node had a copy of its key (renewCA). It looks for
// that every second, so what a crash, a writer change or a member of an earlier
// version kept from being done is done as soon as it can be.
func (n *Node) watchRemovals(ctx context.Context) {
	var seen []RemovedNode
	var until time.Time
	said := ""       // why the CA was not replaced, as logged last
	settled := false // ca.crt was looked at once: renewCA has nothing left to finish
	t := time.NewTicker(removalLook)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		st, err := n.store.Current()
		if err != nil || !n.Writer() {
			continue
		}
		if !slices.EqualFunc(seen, st.Removed, func(a, b RemovedNode) bool { return a.Fingerprint == b.Fingerprint }) {
			seen, until = st.Removed, time.Now().Add(removalWait)
		}
		if time.Now().Before(until) && len(st.unconfirmed(n.id.NodeID, n.Reports())) > 0 {
			n.telling.Store(true)
			_, err := n.pollRound(ctx)
			n.telling.Store(false)
			if err != nil && ctx.Err() == nil {
				n.o.Logger.Warn("cluster: the members could not be told of a removal; they hear of it with their next poll", "error", err)
			}
			if len(st.unconfirmed(n.id.NodeID, n.Reports())) > 0 {
				continue // a member takes no new CA before it knows why
			}
		}
		if settled && !st.knownCA(pki.Fingerprint(n.ca.Load().Cert)) {
			continue // no lock each second for nothing
		}
		why := ""
		if err := n.renewCA(); err != nil {
			why = err.Error()
		}
		settled = why == ""
		if why != said && why != "" {
			n.o.Logger.Error("cluster: the CA key a removed node has a copy of is not replaced yet; this node tries again", "error", why)
		}
		said = why
	}
}

// unconfirmed names the members of st, without self, that have not shown that they
// hold st or a later version of it, by the epoch and revision they last answered or
// sent. Another epoch shows nothing: its list may be another one.
func (s State) unconfirmed(self string, peers []PeerStatus) []string {
	var out []string
	for _, e := range s.Nodes {
		if e.ID != self && !slices.ContainsFunc(peers, func(p PeerStatus) bool {
			return p.NodeID == e.ID && p.Epoch == s.Epoch && p.Revision >= s.Revision
		}) {
			out = append(out, e.Name)
		}
	}
	return out
}

// awaitConfirmed waits until every other member has confirmed the state that is on
// disk now, as the running writer notes it in peers.json, and names those that have
// not after wait. It does not wait while Sitebin does not run here: nobody asks
// them then. A state or an identity that cannot be read confirms nothing.
func awaitConfirmed(ctx context.Context, dataDir string, wait time.Duration) []string {
	id, err := LoadIdentity(dataDir)
	if err != nil {
		return []string{"every other node"}
	}
	st, err := NewStateStore(dataDir).Current()
	if err != nil {
		return []string{"every other node"}
	}
	for deadline := time.Now().Add(wait); ; {
		p, err := LoadPeers(dataDir)
		away := st.unconfirmed(id.NodeID, p.Peers)
		stopped := err == nil && time.Since(p.UpdatedAt) > PeersStaleAfter
		if len(away) == 0 || stopped || ctx.Err() != nil || !time.Now().Before(deadline) {
			return away
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// RemovalRest is what a removal has left open, each a text for the operator that
// says what to do; "" for what is done.
type RemovalRest struct {
	Unconfirmed string // members that may still take the node for one
	CA          string // the CA was not replaced
	Secret      string // the instance secret was not replaced
}

// Text is all of it, "" when nothing is left.
func (r RemovalRest) Text() string {
	return strings.Join(slices.DeleteFunc([]string{r.Unconfirmed, r.CA, r.Secret}, func(s string) bool { return s == "" }), " ")
}

// FinishRemoval does what follows once the node name is off the list: it waits, for
// removalWait at most, until every other member has confirmed the list, and then
// until the running writer has replaced the CA. Only then it asks for a new instance
// secret, for which the writer ends, unless keepSecret says to leave it. The removal
// stands whatever it answers.
func FinishRemoval(ctx context.Context, dataDir, name string, keepSecret bool) RemovalRest {
	return finishRemoval(ctx, dataDir, name, keepSecret, removalWait)
}

func finishRemoval(ctx context.Context, dataDir, name string, keepSecret bool, wait time.Duration) (rest RemovalRest) {
	away := awaitConfirmed(ctx, dataDir, wait)
	if len(away) > 0 {
		rest.Unconfirmed = "These nodes have not confirmed that " + name + " is removed: " + strings.Join(away, ", ") +
			". Until a node has, it takes " + name + " for a member and would bring it back if it became the writer: do not promote it. " +
			"It takes the new list by itself as soon as it runs and reaches this node. " +
			"If a node is gone for good, remove it as well: sitebin cluster remove <node>."
	}
	rest.CA = awaitNewCA(ctx, dataDir, name, min(wait, newCAWait))
	if keepSecret {
		return rest
	}
	var err error
	if len(away) == 0 {
		away, err = AskNewSecret(dataDir)
	}
	if err != nil || len(away) > 0 {
		rest.Secret = SecretNotReplaced(name, away, err)
	}
	return rest
}
