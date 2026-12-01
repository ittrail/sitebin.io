//go:build ee

package cluster

import (
	"errors"
	"fmt"
	"sort"
	"sync"

	"github.com/ittrail/sitebin.io/ee/cluster/repl"
)

// CLIWrites is the CLI's write gate (ext.CLIWriteGate). `sitebin delete`,
// `lock`, `backup` and the other writing commands run in a process of their
// own, beside the server, and ask it before they open anything. It reads the
// role from the cluster files alone: RoleOf reads the
// left marker, cluster.json and node.json, and the writer's name comes from
// StateStore.Current. It opens no store and creates nothing.
//
//   - No cluster.json, or a folder that left its cluster: nil, nil, nil. The
//     command runs as on a single instance.
//   - A follower: an error naming the cluster and its writer. Only the writer
//     changes data; a follower's only writer is the replication applier.
//   - The writer: observe collects the units the command changes, each once,
//     and finish hands them to the running server as one change note in
//     units.InboxDir (repl.WriteInbox), whose drain journals them. finish
//     writes nothing when nothing was observed.
//
// An error reading the cluster files is returned: the gate refuses rather
// than guess the role.
func CLIWrites(dataDir string) (observe func(unit string, fast bool), finish func() error, err error) {
	role, err := RoleOf(dataDir)
	if err != nil {
		return nil, nil, err
	}
	if role == "none" {
		return nil, nil, nil
	}
	st, err := NewStateStore(dataDir).Current()
	if errors.Is(err, ErrNoCluster) && role == "writer" {
		return nil, nil, nil // RoleOf's answer for a folder with no cluster.json
	}
	if err != nil {
		return nil, nil, err
	}
	// The role is decided again from this one read of the state, so a
	// cluster.json that appeared after RoleOf's read (an init or a join this
	// very moment) is judged by what it says.
	id, err := LoadIdentity(dataDir)
	if err != nil {
		return nil, nil, err
	}
	if st.Writer != id.NodeID {
		writer := st.Writer
		if e, ok := st.Node(st.Writer); ok {
			writer = e.Name
		}
		return nil, nil, fmt.Errorf("not the writer: this node is a follower of cluster %s; run this on the writer, %s", st.ClusterID, writer)
	}
	n := &noted{units: map[string]bool{}}
	return n.observe, func() error { return n.finish(dataDir) }, nil
}

// noted is what a writing command changed: each unit once, fast when any
// change to it was.
type noted struct {
	mu    sync.Mutex
	units map[string]bool
}

// observe is the store's change observer: it neither blocks nor calls back.
func (n *noted) observe(unit string, fast bool) {
	n.mu.Lock()
	n.units[unit] = n.units[unit] || fast
	n.mu.Unlock()
}

// finish writes one change note with every unit observed, in name order;
// nothing when there is none.
func (n *noted) finish(dataDir string) error {
	n.mu.Lock()
	us := make([]repl.InboxUnit, 0, len(n.units))
	for u, fast := range n.units {
		us = append(us, repl.InboxUnit{Unit: u, Fast: fast})
	}
	n.mu.Unlock()
	sort.Slice(us, func(i, j int) bool { return us[i].Unit < us[j].Unit })
	return repl.WriteInbox(dataDir, us)
}
