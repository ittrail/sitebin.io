//go:build ee

package cluster

import (
	"encoding/json"
	"errors"
	"os"
	"sync"
	"time"
	"unicode/utf8"
)

// PeerStatus is the last contact with one other member.
type PeerStatus struct {
	NodeID       string    `json:"node_id"`
	LastReached  time.Time `json:"last_reached,omitempty"`   // we polled it
	LastPolledUs time.Time `json:"last_polled_us,omitempty"` // it polled us
	LastError    string    `json:"last_error,omitempty"`
	LastErrorAt  time.Time `json:"last_error_at,omitempty"`
	Refused      bool      `json:"refused,omitempty"` // it answered NOT_A_MEMBER
	Version      string    `json:"version,omitempty"`
	Epoch        uint64    `json:"epoch,omitempty"`
	Revision     uint64    `json:"revision,omitempty"`
}

// Peers is what cluster/node/peers.json holds: this node's view of the others.
type Peers struct {
	UpdatedAt   time.Time    `json:"updated_at"`
	Self        string       `json:"self"`
	ListenError string       `json:"listen_error,omitempty"`
	Peers       []PeerStatus `json:"peers"`
}

// LoadPeers reads peers.json. A node that has not written one yet has no
// peers: the result is empty, not an error.
func LoadPeers(dataDir string) (Peers, error) {
	b, err := os.ReadFile(abs(dataDir, PeersFile))
	if errors.Is(err, os.ErrNotExist) {
		return Peers{}, nil
	}
	if err != nil {
		return Peers{}, err
	}
	var p Peers
	if err := json.Unmarshal(b, &p); err != nil {
		return Peers{}, err
	}
	return p, nil
}

// peerBook is the in-memory half of peers.json.
type peerBook struct {
	mu        sync.Mutex
	m         map[string]*PeerStatus
	listenErr string
	logged    map[string]time.Time // last refusal logged, per peer
}

func (b *peerBook) entry(id string) *PeerStatus {
	if b.m == nil {
		b.m = map[string]*PeerStatus{}
	}
	p := b.m[id]
	if p == nil {
		p = &PeerStatus{NodeID: id}
		b.m[id] = p
	}
	return p
}

func (n *Node) setListenError(msg string) {
	n.peers.mu.Lock()
	n.peers.listenErr = msg
	n.peers.mu.Unlock()
}

func (n *Node) notePolledUs(id string, req PollRequest) {
	n.peers.mu.Lock()
	defer n.peers.mu.Unlock()
	p := n.peers.entry(id)
	p.LastPolledUs = n.o.Now()
	p.Version, p.Epoch, p.Revision = req.Version, req.Epoch, req.Revision
}

func (n *Node) noteReached(id string, version string, epoch, revision uint64) {
	n.peers.mu.Lock()
	defer n.peers.mu.Unlock()
	p := n.peers.entry(id)
	p.LastReached = n.o.Now()
	p.LastError, p.LastErrorAt, p.Refused = "", time.Time{}, false
	p.Version, p.Epoch, p.Revision = version, epoch, revision
}

func (n *Node) noteFailed(id, msg string, refused bool) {
	if len(msg) > 200 {
		cut := 200
		for cut > 0 && !utf8.RuneStart(msg[cut]) {
			cut-- // never split a UTF-8 character
		}
		msg = msg[:cut]
	}
	n.peers.mu.Lock()
	defer n.peers.mu.Unlock()
	p := n.peers.entry(id)
	p.LastError, p.LastErrorAt, p.Refused = msg, n.o.Now(), refused
}

// logRefusalOnce logs a state this node refuses at ERROR, at most once an hour
// per peer.
func (n *Node) logRefusalOnce(id, name string, err error) {
	n.peers.mu.Lock()
	now := n.o.Now()
	if last, ok := n.peers.logged[id]; ok && now.Sub(last) < time.Hour {
		n.peers.mu.Unlock()
		return
	}
	if n.peers.logged == nil {
		n.peers.logged = map[string]time.Time{}
	}
	n.peers.logged[id] = now
	n.peers.mu.Unlock()
	n.o.Logger.Error("cluster state refused", "peer", name, "error", err)
}

// writePeers writes peers.json for the members the state lists now. It never
// creates cluster/node/: when the folder is gone the node has left and the
// write is skipped.
func (n *Node) writePeers() error {
	st, err := n.store.Current()
	if err != nil {
		return err
	}
	n.peers.mu.Lock()
	out := Peers{UpdatedAt: n.o.Now(), Self: n.id.NodeID, ListenError: n.peers.listenErr, Peers: []PeerStatus{}}
	for _, e := range st.Nodes {
		if p, ok := n.peers.m[e.ID]; ok && e.ID != n.id.NodeID {
			out.Peers = append(out.Peers, *p)
		}
	}
	n.peers.mu.Unlock()
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	return withNodeLock(n.dir, func() error {
		if fi, err := os.Stat(abs(n.dir, NodeDir)); err != nil || !fi.IsDir() {
			return nil
		}
		return writeDurable(abs(n.dir, PeersFile), append(b, '\n'))
	})
}
