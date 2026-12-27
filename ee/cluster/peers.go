//go:build ee

package cluster

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"slices"
	"sync"
	"time"
	"unicode/utf8"
)

// PeerStatus is the last contact with one other member, and what it last
// reported about itself in its poll of this node (from Currency
// to ReportedAt; ReportedAt is zero until it reported). Every node keeps
// them, not only the writer.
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

	Currency    *Currency         `json:"currency,omitempty"`
	Fingerprint Fingerprint       `json:"fingerprint,omitempty"`
	Unreachable []string          `json:"unreachable,omitempty"`
	SetAside    []SetAsideSummary `json:"set_aside,omitempty"`
	UID         *int              `json:"uid,omitempty"`
	GID         *int              `json:"gid,omitempty"`
	Ready       bool              `json:"ready,omitempty"`
	ReportedAt  time.Time         `json:"reported_at,omitzero"`
}

// Peers is what cluster/node/peers.json holds: this node's view of the
// others, with its own currency of the last round and its own fingerprint.
// Self stays the node's id.
type Peers struct {
	UpdatedAt    time.Time    `json:"updated_at"`
	Self         string       `json:"self"`
	SelfCurrency *Currency    `json:"self_currency,omitempty"`
	Fingerprint  Fingerprint  `json:"fingerprint,omitempty"`
	ListenError  string       `json:"listen_error,omitempty"`
	Peers        []PeerStatus `json:"peers"`
	// ContainersOff is Options.ContainersOff of the running node.
	ContainersOff bool `json:"containers_off,omitempty"`

	// Databases says that this version of Sitebin wrote the file, or a newer one,
	// and that it trusts what the node says of its database replicas: an older one
	// does not know them, and writes the file without the field (olderversion.go).
	// Until this one went over them all, the field stays out as well, and
	// DatabasesLeft are the sites it has still to go over: none means every site.
	Databases     bool     `json:"databases,omitempty"`
	DatabasesLeft []string `json:"databases_left,omitempty"`

	// Run names the process run (one Open) that wrote the file, a new one
	// at every start. Starting: a writer start's check wrote it, before it
	// decided. A file without Starting from another Run than the one
	// before a restart was written by a node that has started in its role:
	// `sitebin cluster resume` waits for it.
	Run      string `json:"run,omitempty"`
	Starting bool   `json:"starting,omitempty"`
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
	// self is this node's currency as its last round reported it, and
	// unreachable the members that round failed to reach (sorted).
	self        *Currency
	unreachable []string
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

// notePolledUs records a member's poll of this node and the report it
// carried, which replaces the member's last one whole (checked by
// checkReport first).
func (n *Node) notePolledUs(id string, req PollRequest) {
	n.peers.mu.Lock()
	defer n.peers.mu.Unlock()
	p := n.peers.entry(id)
	now := n.o.Now()
	p.LastPolledUs, p.ReportedAt = now, now
	p.Version, p.Epoch, p.Revision = req.Version, req.Epoch, req.Revision
	p.Currency, p.Fingerprint, p.Unreachable, p.SetAside = req.Currency, req.Fingerprint, req.Unreachable, req.SetAside
	p.UID, p.GID, p.Ready = req.UID, req.GID, req.Ready
}

// failedLast reports whether this node's last attempt to poll the member id
// failed: noteReached clears what noteFailed sets.
func (n *Node) failedLast(id string) bool {
	n.peers.mu.Lock()
	defer n.peers.mu.Unlock()
	p, ok := n.peers.m[id]
	return ok && p.LastError != ""
}

// noteRound records what this node's round found of itself: its currency,
// which peers.json shows, and the members it failed to reach, which its next
// poll requests report.
func (n *Node) noteRound(self Currency, unreachable []string) {
	slices.Sort(unreachable)
	n.peers.mu.Lock()
	n.peers.self, n.peers.unreachable = &self, unreachable
	n.peers.mu.Unlock()
}

// lastUnreachable is what the last round failed to reach, a copy.
func (n *Node) lastUnreachable() []string {
	n.peers.mu.Lock()
	defer n.peers.mu.Unlock()
	return slices.Clone(n.peers.unreachable)
}

// Reports is what every other member the state in memory lists last told
// this node about itself, and this node's contact with it, from memory.
// A member that has not polled this node since its start has a zero
// ReportedAt. Each is a copy.
func (n *Node) Reports() []PeerStatus {
	st := n.cur.Load()
	if st == nil {
		return nil
	}
	n.peers.mu.Lock()
	defer n.peers.mu.Unlock()
	var out []PeerStatus
	for _, e := range st.Nodes {
		if p, ok := n.peers.m[e.ID]; ok && e.ID != n.id.NodeID {
			out = append(out, p.clone())
		}
	}
	return out
}

// clone copies p and everything it points to.
func (p PeerStatus) clone() PeerStatus {
	if p.Currency != nil {
		c := p.Currency.clone()
		p.Currency = &c
	}
	p.Fingerprint = maps.Clone(p.Fingerprint)
	p.Unreachable = slices.Clone(p.Unreachable)
	p.SetAside = slices.Clone(p.SetAside)
	for i := range p.SetAside {
		p.SetAside[i].Why = slices.Clone(p.SetAside[i].Why)
	}
	if p.UID != nil {
		u := *p.UID
		p.UID = &u
	}
	if p.GID != nil {
		g := *p.GID
		p.GID = &g
	}
	return p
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
	databases, left := n.trust.field()
	n.peers.mu.Lock()
	out := Peers{UpdatedAt: n.o.Now(), Self: n.id.NodeID, SelfCurrency: n.peers.self, Fingerprint: n.fp,
		ListenError: n.peers.listenErr, Peers: []PeerStatus{}, Run: n.run, Starting: n.starting.Load(),
		ContainersOff: n.o.ContainersOff, Databases: databases, DatabasesLeft: left}
	for _, e := range st.Nodes {
		if p, ok := n.peers.m[e.ID]; ok && e.ID != n.id.NodeID {
			out.Peers = append(out.Peers, p.clone())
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
