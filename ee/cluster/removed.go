//go:build ee

package cluster

import (
	"slices"
	"time"

	"github.com/ittrail/sitebin.io/internal/ids"
)

// RemovedNode is a node that was taken out of the cluster, or left it. Its
// certificate stays valid to a member that has not heard of it yet, so every
// member keeps the list and takes no state that lists such a node again. A
// node that joins once more has a new id and a new certificate.
type RemovedNode struct {
	ID          string    `json:"id"`
	Fingerprint string    `json:"fingerprint"`
	RemovedAt   time.Time `json:"removed_at"`
	// CA is the fingerprint of the CA whose key the node had a copy of, when it was
	// removed by the command or the console. The writer replaces that CA (ca.go).
	CA string `json:"ca,omitempty"`
}

// maxRemoved bounds the list; the oldest go first.
const maxRemoved = 256

// listsRemoved answers a node that remote lists and s knows as removed.
func (s State) listsRemoved(remote State) (NodeEntry, bool) {
	for _, r := range s.Removed {
		for _, n := range remote.Nodes {
			if n.ID == r.ID || n.Fingerprint == r.Fingerprint {
				return n, true
			}
		}
	}
	return NodeEntry{}, false
}

// gone are the nodes s lists and next, a later version of it, does not.
func (s State) gone(next State, at time.Time) []RemovedNode {
	var out []RemovedNode
	for _, n := range s.Nodes {
		if !next.Lists(n.ID, n.Fingerprint) {
			out = append(out, RemovedNode{ID: n.ID, Fingerprint: n.Fingerprint, RemovedAt: at.UTC()})
		}
	}
	return out
}

// keepRemoved joins lists for the state st: each certificate once, none that
// st lists, nothing that is no node, the newest maxRemoved. The CA a node knew
// counts from whichever list names it: an earlier version keeps none.
func keepRemoved(st State, lists ...[]RemovedNode) []RemovedNode {
	var out []RemovedNode
	at := map[string]int{} // by fingerprint, in out; -1 for one that st lists
	for _, n := range st.Nodes {
		at[n.Fingerprint] = -1
	}
	for _, l := range lists {
		for _, r := range l {
			if i, seen := at[r.Fingerprint]; seen {
				if i >= 0 && out[i].CA == "" {
					out[i].CA = r.CA
				}
				continue
			}
			if !ids.ValidID(r.ID) || !fpPattern.MatchString(r.Fingerprint) {
				continue
			}
			at[r.Fingerprint] = len(out)
			out = append(out, r)
		}
	}
	slices.SortStableFunc(out, func(a, b RemovedNode) int { return a.RemovedAt.Compare(b.RemovedAt) })
	if len(out) > maxRemoved {
		out = out[len(out)-maxRemoved:]
	}
	return out
}
