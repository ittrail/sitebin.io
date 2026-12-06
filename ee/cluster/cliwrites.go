//go:build ee

package cluster

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

// The gate's refusals.
var (
	errCLIPending   = errors.New("this node waits to resume as the writer; run sitebin cluster resume first, or wait for it")
	errCLISwitching = errors.New("a switchover is running on this node; try again once it is done")
)

// cliCheckEvery is how often Check reads the cluster files again; cliNow is
// its clock, a variable for the tests.
const cliCheckEvery = time.Second

var cliNow = time.Now

// CLIWrites is the CLI's write gate (ext.CLIWriteGate). `sitebin delete`,
// `lock`, `backup` and the other writing commands run in a process of their
// own, beside the server, and ask it before they open anything. It reads the
// role from the cluster files alone: RoleOf reads the
// left marker, the pending marker, cluster.json and node.json, and the
// writer's name comes from StateStore.Current. It opens no store; on the
// writer it creates the CLI lock file (CLILockFile) and nothing else.
//
//   - No cluster.json, or a folder that left its cluster: no gate (every
//     field nil). The command runs as on a single instance.
//   - A writer that waits to resume (PendingFile): refused.
//   - A follower: an error naming the cluster and its writer. Only the writer
//     changes data; a follower's only writer is the replication applier.
//   - The writer, while a switchover runs (HandoverFile, or the CLI lock
//     held exclusively): refused.
//   - The writer: the command holds the CLI lock shared until Finish.
//     Observe collects the units the command changes, each once, and Finish
//     hands them to the running server as one change note in
//     units.InboxDir (repl.WriteInbox), whose drain journals them, and then
//     releases the lock; it writes no note when nothing was observed. Run as
//     root, the command refuses a node or inbox folder that is a link or not
//     the node's (repl.CheckNodeFolder), and gives the lock file and the note
//     the node's user (repl.GiveNodeOwner).
//     Check, which the command's store asks before every write, refuses
//     once this node is no longer the writer or a switchover began.
//
// An error reading the cluster files is returned: the gate refuses rather
// than guess the role.
func CLIWrites(dataDir string) (ext.CLIWrites, error) {
	role, err := RoleOf(dataDir)
	if err != nil {
		return ext.CLIWrites{}, err
	}
	switch role {
	case "none":
		return ext.CLIWrites{}, nil
	case "pending":
		return ext.CLIWrites{}, errCLIPending
	}
	st, err := NewStateStore(dataDir).Current()
	if errors.Is(err, ErrNoCluster) && role == "writer" {
		return ext.CLIWrites{}, nil // RoleOf's answer for a folder with no cluster.json
	}
	if err != nil {
		return ext.CLIWrites{}, err
	}
	// The role is decided again from this one read of the state, so a
	// cluster.json that appeared after RoleOf's read (an init or a join this
	// very moment) is judged by what it says.
	id, err := LoadIdentity(dataDir)
	if err != nil {
		return ext.CLIWrites{}, err
	}
	if st.Writer != id.NodeID {
		writer := st.Writer
		if e, ok := st.Node(st.Writer); ok {
			writer = e.Name
		}
		return ext.CLIWrites{}, fmt.Errorf("not the writer: this node is a follower of cluster %s; run this on the writer, %s", st.ClusterID, writer)
	}
	if err := refuseSwitching(dataDir); err != nil {
		return ext.CLIWrites{}, err
	}
	if err := repl.CheckNodeFolder(dataDir, abs(dataDir, NodeDir)); err != nil {
		return ext.CLIWrites{}, err
	}
	release, err := holdCLIShared(dataDir)
	if errors.Is(err, ErrCLILocked) {
		return ext.CLIWrites{}, errCLISwitching
	}
	if err != nil {
		return ext.CLIWrites{}, err
	}
	// A command run as root may just have created the lock file; the
	// switchover opens it as the node's user.
	if err := repl.GiveNodeOwner(dataDir, abs(dataDir, CLILockFile)); err != nil {
		release()
		return ext.CLIWrites{}, err
	}
	// Asked again under the lock: a switchover that wrote its handover
	// record and let go of the lock before this hold began is still running.
	if err := refuseSwitching(dataDir); err != nil {
		release()
		return ext.CLIWrites{}, err
	}
	n := &noted{units: map[string]bool{}}
	c := &cliCheck{dataDir: dataDir, clusterID: st.ClusterID}
	var once sync.Once
	finish := func() error {
		err := n.finish(dataDir)
		once.Do(release)
		return err
	}
	return ext.CLIWrites{Observe: n.observe, Finish: finish, Check: c.check}, nil
}

// refuseSwitching is errCLISwitching while the handover record exists.
func refuseSwitching(dataDir string) error {
	if _, err := os.Stat(abs(dataDir, HandoverFile)); err == nil {
		return errCLISwitching
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// cliCheck is a writing command's Check: it reads RoleOf and the handover
// record again at most once per cliCheckEvery, and keeps a refusal for the
// rest of the command. A read error refuses every write until the next read,
// so for up to cliCheckEvery, and is read again then: the cluster files
// cannot say this node is still the writer, so it fails closed. It wraps
// store.ErrFollower, as a refusal does, so the command stops the same way.
type cliCheck struct {
	dataDir   string
	clusterID string

	mu      sync.Mutex
	readAt  time.Time // the last read; zero before the first
	refusal error     // kept once set
	readErr error     // the last read's error, until the next read
}

func (c *cliCheck) check() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.refusal != nil {
		return c.refusal
	}
	now := cliNow()
	if !c.readAt.IsZero() && now.Sub(c.readAt) < cliCheckEvery {
		return c.readErr
	}
	c.readAt = now
	c.readErr = nil
	role, err := RoleOf(c.dataDir)
	switch {
	case err != nil:
		c.readErr = fmt.Errorf("%w: cannot read the cluster files: %w", store.ErrFollower, err)
		return c.readErr
	case role != "writer" && role != "none":
		c.refusal = fmt.Errorf("%w: this node is no longer the writer of cluster %s", store.ErrFollower, c.clusterID)
		return c.refusal
	}
	switch err := refuseSwitching(c.dataDir); {
	case errors.Is(err, errCLISwitching):
		c.refusal = fmt.Errorf("%w: a switchover is running on this node", store.ErrFollower)
		return c.refusal
	case err != nil:
		c.readErr = fmt.Errorf("%w: cannot read the cluster files: %w", store.ErrFollower, err)
	}
	return c.readErr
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
