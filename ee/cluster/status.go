//go:build ee

package cluster

import (
	"errors"
	"os"
	"time"
)

// PeersStaleAfter is how old peers.json may be before the status says the
// running node is not writing it: three poll intervals (10 s each).
const PeersStaleAfter = 30 * time.Second

// NodeStatus is one member as `sitebin cluster status` shows it.
type NodeStatus struct {
	NodeEntry
	Role    string     `json:"role"`
	Contact PeerStatus `json:"contact"`
}

// StatusReport is the cluster as this node sees it. It holds no key,
// certificate or token.
type StatusReport struct {
	ClusterID      string       `json:"cluster_id"`
	Epoch          uint64       `json:"epoch"`
	Revision       uint64       `json:"revision"`
	Self           string       `json:"self"`
	Role           string       `json:"role"`
	PeersUpdatedAt time.Time    `json:"peers_updated_at"`
	ListenError    string       `json:"listen_error,omitempty"`
	Nodes          []NodeStatus `json:"nodes"`
}

// RoleOf says what this data folder is in its cluster: "writer" (also for an
// instance with no cluster.json, which is its own writer), "follower", or
// "none" when the folder left its cluster. It never creates a file.
func RoleOf(dataDir string) (string, error) {
	if _, err := os.Stat(abs(dataDir, LeftFile)); err == nil {
		return "none", nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	st, err := NewStateStore(dataDir).Current()
	if errors.Is(err, ErrNoCluster) {
		return "writer", nil
	}
	if err != nil {
		return "", err
	}
	id, err := LoadIdentity(dataDir)
	if err != nil {
		return "", err
	}
	if st.Writer == id.NodeID {
		return "writer", nil
	}
	return "follower", nil
}

// Status reads the state, this node's identity and peers.json. Contact data is
// whatever the running node last wrote; Status itself contacts nobody.
func Status(dataDir string) (StatusReport, error) {
	if _, err := os.Stat(abs(dataDir, LeftFile)); err == nil {
		return StatusReport{}, ErrLeft
	} else if !errors.Is(err, os.ErrNotExist) {
		return StatusReport{}, err
	}
	st, err := NewStateStore(dataDir).Current()
	if err != nil {
		return StatusReport{}, err
	}
	id, err := LoadIdentity(dataDir)
	if err != nil {
		return StatusReport{}, err
	}
	peers, err := LoadPeers(dataDir)
	if err != nil {
		return StatusReport{}, err
	}
	rep := StatusReport{
		ClusterID: st.ClusterID, Epoch: st.Epoch, Revision: st.Revision, Self: id.NodeID,
		Role: "follower", PeersUpdatedAt: peers.UpdatedAt, ListenError: peers.ListenError,
		Nodes: []NodeStatus{},
	}
	if st.Writer == id.NodeID {
		rep.Role = "writer"
	}
	byID := map[string]PeerStatus{}
	for _, p := range peers.Peers {
		byID[p.NodeID] = p
	}
	for _, e := range st.Nodes {
		ns := NodeStatus{NodeEntry: e, Role: "follower", Contact: PeerStatus{NodeID: e.ID}}
		if e.ID == st.Writer {
			ns.Role = "writer"
		}
		if p, ok := byID[e.ID]; ok && e.ID != id.NodeID {
			ns.Contact = p
		}
		rep.Nodes = append(rep.Nodes, ns)
	}
	return rep, nil
}
