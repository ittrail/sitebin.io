//go:build ee

package cluster

import (
	"errors"
	"os"
	"slices"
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
	// ConfigDiffers names the configuration groups in which the node differs
	// from the writer, never a digest; always present, empty when it
	// does not differ or when that is not known (ConfigKnown false).
	ConfigDiffers []string `json:"config_differs"`
	ConfigKnown   bool     `json:"config_known"`
}

// StatusReport is the cluster as this node sees it. It holds no key,
// certificate, token or configuration digest. Self stays the node's id;
// SelfCurrency is what this node's last round found of itself.
type StatusReport struct {
	ClusterID      string       `json:"cluster_id"`
	Epoch          uint64       `json:"epoch"`
	Revision       uint64       `json:"revision"`
	Self           string       `json:"self"`
	Role           string       `json:"role"`
	PeersUpdatedAt time.Time    `json:"peers_updated_at"`
	ListenError    string       `json:"listen_error,omitempty"`
	Nodes          []NodeStatus `json:"nodes"`

	SelfCurrency *Currency `json:"self_currency,omitempty"`
	// Pending: this node waits in its writer start check (PendingFile),
	// since PendingSince.
	Pending      bool      `json:"pending"`
	PendingSince time.Time `json:"pending_since,omitzero"`
	// Handover is the switchover HandoverFile records, with the message of
	// its last result.
	Handover *HandoverStatus `json:"handover,omitempty"`
	// SetAside are this node's own set-asides.
	SetAside []SetAsideSummary `json:"set_aside"`
	// Held are the databases for which this node, the writer, holds a site back
	// from the followers, and why. HeldError says that they cannot be listed.
	Held      []HeldSite `json:"held,omitempty"`
	HeldError string     `json:"held_error,omitempty"`
	// Copies are the copies of databases on this node that are out of use, and
	// until when they stay. CopiesError says that they cannot all be listed.
	Copies      []KeptCopy `json:"copies,omitempty"`
	CopiesError string     `json:"copies_error,omitempty"`
	// UnknownCopies lie beside them under names that no copy has; nothing
	// deletes one.
	UnknownCopies []string `json:"unknown_copies,omitempty"`
	// Uses are the databases that are to start from such a copy, because somebody
	// asked for it, and those that could not. UsesError says that they cannot all
	// be listed.
	Uses      []DatabaseUse `json:"uses,omitempty"`
	UsesError string        `json:"uses_error,omitempty"`
	// UnknownReplicas are the sites of which this node cannot read a record of
	// a database replica; ReplicasError says that none can be listed.
	UnknownReplicas []string `json:"unknown_replicas,omitempty"`
	ReplicasError   string   `json:"replicas_error,omitempty"`
}

// RoleOf says what this data folder is in its cluster: "writer" (also for an
// instance with no cluster.json, which is its own writer), "follower",
// "pending" while the writer waits in its start check (PendingFile), or
// "none" when the folder left its cluster. It never creates a file.
func RoleOf(dataDir string) (string, error) {
	if _, err := os.Stat(abs(dataDir, LeftFile)); err == nil {
		return "none", nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if _, err := os.Stat(abs(dataDir, PendingFile)); err == nil {
		return "pending", nil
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

// Status reads the state, this node's identity, peers.json, the pending
// and switchover markers and the set-asides. Contact data is whatever the
// running node last wrote; Status itself contacts nobody and writes
// nothing.
func Status(dataDir string, read ComposeServices) (StatusReport, error) {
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
		Nodes: []NodeStatus{}, SelfCurrency: peers.SelfCurrency,
	}
	if st.Writer == id.NodeID {
		rep.Role = "writer"
	}
	byID := map[string]PeerStatus{}
	for _, p := range peers.Peers {
		byID[p.NodeID] = p
	}
	// The writer's fingerprint: this node's own, or the one the writer
	// reported in its polls of this node.
	writerFP := byID[st.Writer].Fingerprint
	if st.Writer == id.NodeID {
		writerFP = peers.Fingerprint
	}
	for _, e := range st.Nodes {
		ns := NodeStatus{NodeEntry: e, Role: "follower", Contact: PeerStatus{NodeID: e.ID}, ConfigDiffers: []string{}}
		if e.ID == st.Writer {
			ns.Role = "writer"
		}
		p, reported := byID[e.ID]
		fp, cur := p.Fingerprint, p.Currency
		if e.ID == id.NodeID {
			fp, cur = peers.Fingerprint, peers.SelfCurrency
		}
		switch {
		case e.ID == st.Writer:
			ns.ConfigKnown = true
		case len(fp) > 0 && len(writerFP) > 0:
			if d := fp.Differs(writerFP); d != nil {
				ns.ConfigDiffers = d
			}
			ns.ConfigKnown = true
		case cur != nil && cur.ConfigDiffers != nil:
			ns.ConfigDiffers, ns.ConfigKnown = slices.Clone(cur.ConfigDiffers), true
		}
		if reported && e.ID != id.NodeID {
			// A digest is an offline verifier for a weak secret: the
			// status names differing groups, never a digest.
			p.Fingerprint = nil
			ns.Contact = p
		}
		rep.Nodes = append(rep.Nodes, ns)
	}

	if rep.Pending, err = fileExists(abs(dataDir, PendingFile)); err != nil {
		return StatusReport{}, err
	}
	if rep.Pending {
		var pm pendingMarker
		if ok, err := readMarker(dataDir, PendingFile, &pm); ok && err == nil {
			rep.PendingSince = pm.Since
		}
	}

	var mk handoverMarker
	if has, err := readMarker(dataDir, HandoverFile, &mk); err != nil {
		rep.Handover = &HandoverStatus{Message: "the switchover record " + HandoverFile + " cannot be read: " + err.Error()}
	} else if has {
		h := &HandoverStatus{ID: mk.ID, Target: mk.Target, Step: mk.Step, Handover: mk.Handover,
			Epoch: mk.Epoch, Seq: mk.Seq, Revision: mk.Revision, Started: mk.Started}
		var res SwitchResult
		if ok, err := readMarker(dataDir, SwitchResultFile, &res); ok && err == nil && res.ID == mk.ID {
			h.Message = res.Message
			switch {
			case res.OK:
				h.Outcome, h.Pause = "done", time.Duration(res.PauseMS)*time.Millisecond
			case res.Step == "aborted":
				h.Outcome = "aborted"
			case res.Step == "unknown":
				h.Outcome = "unknown"
			}
		}
		if h.Outcome == "" && mk.Step == swUnknown.String() {
			h.Outcome = "unknown"
		}
		rep.Handover = h
	}

	list, names, err := listSetAside(dataDir, nil)
	if err != nil {
		return StatusReport{}, err
	}
	rep.SetAside = asideSummaries(list, names)

	if st.Writer == id.NodeID {
		// From the disk, as the writer decides it: the node may not run.
		if rep.Held, err = listHeld(dataDir, read, peers.ContainersOff, writerSince(st, id.NodeID), time.Now()); err != nil {
			rep.HeldError = err.Error()
		}
		for i, h := range rep.Held {
			if h.Folder != "" {
				// What cannot be counted, forget says.
				c, _ := inFolder(dataDir, h.Site, h.Folder)
				rep.Held[i].Files, rep.Held[i].Bytes, rep.Held[i].Written = c.files, c.bytes, c.written
				if h.noCopy() {
					rep.Held[i].Copies = heldCopies(dataDir, h)
				}
			}
		}
	}

	if _, unknown, err := planReplicas(dataDir, nil); err != nil {
		rep.ReplicasError = err.Error()
	} else {
		rep.UnknownReplicas = unknown
	}

	if rep.Copies, err = listKeptCopies(dataDir); err != nil {
		rep.CopiesError = err.Error()
	}
	rep.UnknownCopies, _ = listUnknownCopies(dataDir) // the same errors as above
	if rep.Uses, err = listUses(dataDir, time.Now()); err != nil {
		rep.UsesError = err.Error()
	}
	return rep, nil
}
