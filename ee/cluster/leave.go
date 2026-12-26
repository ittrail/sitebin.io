//go:build ee

package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"time"
)

// LeavePath is the route a follower asks the writer to remove it on, behind
// the peer gate.
const LeavePath = "/cluster/v1/leave"

// maxLeaveBody caps the leave request body; the request carries none.
const maxLeaveBody = 16 << 10

var (
	ErrWriterCannotLeave = errors.New("cluster: the writer cannot leave while other nodes are members; remove them first (sitebin cluster remove <node>)")
	ErrIsWriter          = errors.New("cluster: that node is the writer")
	ErrUnknownNode       = errors.New("cluster: no such node")
)

// LeaveOptions tune Leave.
type LeaveOptions struct {
	// Force leaves without asking the writer (it is gone); the writer keeps
	// listing the node until it is removed there.
	Force bool
}

// LeaveResult says what a leave did.
type LeaveResult struct {
	ClusterOff bool // a one-node writer turned cluster mode off
}

// LeftMarker is what cluster/left holds: the folder left its cluster (or was
// removed from it) and never runs as a node again.
type LeftMarker struct {
	ClusterID string    `json:"cluster_id"`
	NodeID    string    `json:"node_id"`
	Name      string    `json:"name"`
	LeftAt    time.Time `json:"left_at"`
}

func encodeLeft(m LeftMarker) ([]byte, error) {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// ReadLeft reads the folder's left marker.
func ReadLeft(dataDir string) (LeftMarker, error) {
	b, err := os.ReadFile(abs(dataDir, LeftFile))
	if err != nil {
		return LeftMarker{}, err
	}
	var m LeftMarker
	if err := json.Unmarshal(b, &m); err != nil {
		return LeftMarker{}, errors.New("cluster: the left marker is not valid")
	}
	return m, nil
}

// removeClusterFiles deletes cluster.json, the CA and the node folder, and
// keeps cluster/id. Callers hold the node lock.
func removeClusterFiles(dataDir string) error {
	err := retryTransient(func() error {
		if err := os.Remove(abs(dataDir, StateFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, d := range []string{"cluster/ca", NodeDir} {
		if err := removeFolder(abs(dataDir, d)); err != nil {
			return err
		}
	}
	// Make the removals durable: a ClusterOff must not come back after a
	// power loss. cluster.json, ca/ and node/ are all entries of cluster/.
	return syncDir(abs(dataDir, "cluster"))
}

// removeFolder removes a folder with all it holds. A node that runs on it may
// write another file while the folder is emptied, until it has seen that it
// left: the removal is repeated for up to a second.
func removeFolder(path string) error {
	for deadline := time.Now().Add(time.Second); ; time.Sleep(5 * time.Millisecond) {
		err := retryTransient(func() error { return os.RemoveAll(path) })
		if !errors.Is(err, fs.ErrExist) || time.Now().After(deadline) { // ErrExist: it is not empty
			return err
		}
	}
}

// Leave takes this folder out of its cluster. The last node (the writer with
// no other member) turns cluster mode off and keeps its cluster id; a writer
// with members is refused. A follower asks the writer to remove it (unless
// Force) and then writes the left marker BEFORE it removes its cluster files,
// so a crash in between leaves a folder that run refuses.
func Leave(ctx context.Context, dataDir string, o Options, lo LeaveOptions) (LeaveResult, error) {
	store := NewStateStore(dataDir)
	if has, err := fileExists(abs(dataDir, LeftFile)); err != nil {
		return LeaveResult{}, err
	} else if has {
		return LeaveResult{}, ErrLeft
	}
	st, err := store.Current()
	if err != nil {
		return LeaveResult{}, err // ErrNoCluster when there is none
	}
	id, err := LoadIdentity(dataDir)
	if err != nil {
		return LeaveResult{}, err
	}
	if st.Writer == id.NodeID {
		err := withNodeLock(dataDir, func() error {
			cur, err := store.readMember()
			if err != nil {
				return err
			}
			if len(cur.Nodes) > 1 {
				return ErrWriterCannotLeave
			}
			return removeClusterFiles(dataDir)
		})
		if errors.Is(err, ErrNotMember) {
			err = ErrNoCluster
		}
		if err != nil {
			return LeaveResult{}, err
		}
		return LeaveResult{ClusterOff: true}, nil
	}

	if !lo.Force {
		if err := askWriterToRemoveUs(ctx, dataDir, o, st); err != nil {
			return LeaveResult{}, err
		}
	}
	now := time.Now
	if o.Now != nil {
		now = o.Now
	}
	marker, err := encodeLeft(LeftMarker{ClusterID: st.ClusterID, NodeID: id.NodeID, Name: id.Name, LeftAt: now()})
	if err != nil {
		return LeaveResult{}, err
	}
	err = withNodeLock(dataDir, func() error {
		// The marker may exist already (a running node adopted the writer's
		// answer first); writing it again is harmless.
		if err := writeDurable(abs(dataDir, LeftFile), marker); err != nil {
			return err
		}
		return removeClusterFiles(dataDir)
	})
	return LeaveResult{}, err
}

func askWriterToRemoveUs(ctx context.Context, dataDir string, o Options, st State) error {
	n, err := Open(dataDir, Config{}, o)
	if err != nil {
		return err
	}
	w, ok := st.Node(st.Writer)
	if !ok || w.Address == "" {
		return ErrNoAddress
	}
	ctx, cancel := context.WithTimeout(ctx, n.o.PeerTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, NodeURL(w.ID, LeavePath), bytes.NewReader(nil))
	if err != nil {
		return err
	}
	resp, err := n.cli.Do(req)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return decodePeerError(resp)
	}
	resp.Body.Close()
	return nil
}

// handleLeave removes the calling member from the state; only the writer
// answers, and it never removes itself. While a switchover holds the state
// it answers 409 SWITCHING, and the member stays.
func (n *Node) handleLeave(w http.ResponseWriter, r *http.Request) {
	peer, ok := PeerFrom(r.Context())
	if !ok {
		n.refuse(w, r, http.StatusUnauthorized, "CERTIFICATE_REQUIRED", "a cluster member certificate is required")
		return
	}
	if _, err := io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, maxLeaveBody)); err != nil {
		n.refuse(w, r, http.StatusRequestEntityTooLarge, "BAD_REQUEST", "the leave request is too large")
		return
	}
	st, err := n.store.Current()
	if err != nil {
		n.refuse(w, r, http.StatusServiceUnavailable, "STATE_UNAVAILABLE", "the cluster state cannot be read")
		return
	}
	if st.Writer != n.id.NodeID {
		n.refuse(w, r, http.StatusConflict, "NOT_WRITER", "only the writer removes a member")
		return
	}
	if peer.ID == n.id.NodeID {
		n.refuse(w, r, http.StatusConflict, "WRITER_CANNOT_LEAVE", "the writer cannot leave while other nodes are members")
		return
	}
	next, err := n.store.Update(n.id.NodeID, func(s *State) error {
		for i := range s.Nodes {
			if s.Nodes[i].ID == peer.ID {
				s.Nodes = append(s.Nodes[:i:i], s.Nodes[i+1:]...)
				return nil
			}
		}
		return ErrNotMember
	})
	switch {
	case errors.Is(err, ErrNotWriter):
		n.refuse(w, r, http.StatusConflict, "NOT_WRITER", "only the writer removes a member")
		return
	case errors.Is(err, ErrHandover):
		// The state is frozen while a switchover runs.
		n.refuse(w, r, http.StatusConflict, codeSwitching, "a switchover is running on the writer; leave again once it has ended")
		return
	case errors.Is(err, ErrNotMember):
		n.refuse(w, r, http.StatusForbidden, "NOT_A_MEMBER", "this certificate is not listed in the cluster state")
		return
	case err != nil:
		n.o.Logger.Error("cluster leave: cannot remove a member", "peer", peer.Name, "error", err)
		writeError(w, http.StatusInternalServerError, "INTERNAL", "the member could not be removed")
		return
	}
	n.o.Logger.Info("cluster member left", "node", peer.Name)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]State{"state": next})
}

// Remove lets the writer take a member out of the state by name or id. The
// removed node learns of it from the writer's refusals and from the state it
// no longer adopts (see Node.removed).
func Remove(dataDir, nameOrID string) (NodeEntry, error) {
	id, err := LoadIdentity(dataDir)
	if err != nil {
		return NodeEntry{}, err
	}
	var gone NodeEntry
	_, err = NewStateStore(dataDir).Update(id.NodeID, func(s *State) error {
		e, ok := s.Find(nameOrID)
		if !ok {
			return ErrUnknownNode
		}
		if e.ID == id.NodeID {
			return ErrIsWriter
		}
		gone = e
		for i := range s.Nodes {
			if s.Nodes[i].ID == e.ID {
				s.Nodes = append(s.Nodes[:i:i], s.Nodes[i+1:]...)
				break
			}
		}
		return nil
	})
	if errors.Is(err, ErrNotMember) {
		err = ErrNoCluster
	}
	if err != nil {
		return NodeEntry{}, err
	}
	return gone, nil
}
