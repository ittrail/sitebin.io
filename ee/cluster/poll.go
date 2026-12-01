//go:build ee

package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
)

// PollPath is the route nodes poll each other on, behind the peer gate.
const PollPath = "/cluster/v1/poll"

const (
	maxPollBody     = 16 << 10
	maxPollResponse = 4 << 20
)

// PollRequest is what a node tells the one it polls about itself.
type PollRequest struct {
	Protocol int    `json:"protocol"`
	Version  string `json:"version,omitempty"`
	Address  string `json:"address,omitempty"`
	Epoch    uint64 `json:"epoch"`
	Revision uint64 `json:"revision"`
}

// PollResponse answers a poll with the answering node's state.
type PollResponse struct {
	Protocol int    `json:"protocol"`
	NodeID   string `json:"node_id"`
	Version  string `json:"version,omitempty"`
	State    State  `json:"state"`
}

var errUnchanged = errors.New("cluster: nothing to change")

// recordReported lets the writer take over the version, and a non-empty
// address, a member reports about itself: one Update, only on a change. On a
// node that is not the writer it does nothing.
func (n *Node) recordReported(id, version, address string) error {
	st, err := n.store.Current()
	if err != nil || st.Writer != n.id.NodeID {
		return err
	}
	e, ok := st.Node(id)
	if !ok || (e.Version == version && (address == "" || e.Address == address)) {
		return nil
	}
	_, err = n.store.Update(n.id.NodeID, func(s *State) error {
		for i := range s.Nodes {
			if s.Nodes[i].ID != id {
				continue
			}
			changed := false
			if s.Nodes[i].Version != version {
				s.Nodes[i].Version, changed = version, true
			}
			if address != "" && s.Nodes[i].Address != address {
				s.Nodes[i].Address, changed = address, true
			}
			if changed {
				return nil
			}
		}
		return errUnchanged
	})
	if errors.Is(err, errUnchanged) || errors.Is(err, ErrNotWriter) {
		return nil
	}
	return err
}

func (n *Node) handlePoll(w http.ResponseWriter, r *http.Request) {
	peer, ok := PeerFrom(r.Context())
	if !ok {
		n.refuse(w, r, http.StatusUnauthorized, "CERTIFICATE_REQUIRED", "a cluster member certificate is required")
		return
	}
	var req PollRequest
	body := http.MaxBytesReader(w, r.Body, maxPollBody)
	if json.NewDecoder(body).Decode(&req) != nil || req.Protocol != Protocol || !printable(req.Version, 64) ||
		(req.Address != "" && ValidAddress(req.Address) != nil) {
		n.refuse(w, r, http.StatusBadRequest, "BAD_REQUEST", "the poll request is not valid")
		return
	}
	n.notePolledUs(peer.ID, req)
	if err := n.recordReported(peer.ID, req.Version, req.Address); err != nil {
		n.o.Logger.Error("cluster poll: cannot record a peer's report", "peer", peer.Name, "error", err)
		writeError(w, http.StatusInternalServerError, "INTERNAL", "the report could not be recorded")
		return
	}
	st, err := n.store.Current()
	if err != nil {
		n.refuse(w, r, http.StatusServiceUnavailable, "STATE_UNAVAILABLE", "the cluster state cannot be read")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(PollResponse{Protocol: Protocol, NodeID: n.id.NodeID, Version: n.o.Version, State: st})
}

// PollOnce polls every other member that has an address, in parallel, and
// adopts a newer state an answer carries. A peer that fails is recorded in
// peers.json, not returned; the error is for a node that cannot poll at all
// (no readable state, or it has left). After every round the state in
// memory (cur) is set from the file, so a change another process made (the
// CLI's serving switch) reaches the hot paths within one round.
func (n *Node) PollOnce(ctx context.Context) error {
	defer n.refreshCur()
	st, err := n.store.Current()
	if err != nil {
		return err
	}
	body, err := json.Marshal(PollRequest{Protocol: Protocol, Version: n.o.Version, Address: n.cfg.Address,
		Epoch: st.Epoch, Revision: st.Revision})
	if err != nil {
		return err
	}
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		blocked error
		// writerRefused: the node the local state names as writer answered
		// 403 NOT_A_MEMBER this round.
		writerRefused bool
	)
	for _, e := range st.Nodes {
		if e.ID == n.id.NodeID || e.Address == "" {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			refused, err := n.pollPeer(ctx, e, body)
			mu.Lock()
			defer mu.Unlock()
			if errors.Is(err, ErrLeft) || errors.Is(err, ErrNotMember) {
				blocked = err
			}
			if refused && e.ID == st.Writer {
				writerRefused = true
			}
		}()
	}
	wg.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if blocked != nil {
		return blocked
	}
	if n.countWriterRefusal(writerRefused) {
		n.removed()
		return ErrLeft
	}
	return n.writePeers()
}

// removedAfterRefusals is how many consecutive poll rounds the writer must
// refuse this node (403 NOT_A_MEMBER) before the node acts as removed.
const removedAfterRefusals = 3

// countWriterRefusal counts consecutive rounds in which the writer refused
// this node; any other round (an answer, an error, the writer not polled)
// resets the count. It reports whether the removal threshold is reached.
func (n *Node) countWriterRefusal(refused bool) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if !refused {
		n.refusals = 0
		return false
	}
	n.refusals++
	return n.refusals >= removedAfterRefusals
}

// pollPeer polls one member. Its identity is the node id the request was
// addressed to (verified against the answering certificate), never a field of
// the answer. The error it returns is only ErrLeft or ErrNotMember; refused
// reports a 403 NOT_A_MEMBER answer from that very node.
func (n *Node) pollPeer(ctx context.Context, e NodeEntry, body []byte) (refused bool, _ error) {
	ctx, cancel := context.WithTimeout(ctx, n.o.PeerTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, NodeURL(e.ID, PollPath), bytes.NewReader(body))
	if err != nil {
		return false, nil
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := n.cli.Do(req)
	if err != nil {
		n.noteFailed(e.ID, err.Error(), false)
		return false, nil
	}
	if resp.StatusCode != http.StatusOK {
		var pe *PeerError
		perr := decodePeerError(resp)
		isRefused := errors.As(perr, &pe) && pe.Status == http.StatusForbidden && pe.Code == "NOT_A_MEMBER"
		n.noteFailed(e.ID, fmt.Sprintf("the peer answered HTTP %d", resp.StatusCode), isRefused)
		return isRefused, nil
	}
	defer resp.Body.Close()
	var pr PollResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxPollResponse)).Decode(&pr); err != nil || pr.Protocol != Protocol {
		n.noteFailed(e.ID, "the peer's answer is not a cluster poll answer", false)
		return false, nil
	}
	version := pr.Version
	if !printable(version, 64) {
		version = ""
	}
	n.noteReached(e.ID, version, pr.State.Epoch, pr.State.Revision)
	adopted, removed, err := n.store.offer(pr.State, e.ID)
	switch {
	case errors.Is(err, ErrLeft), errors.Is(err, ErrNotMember):
		return false, err
	case errors.Is(err, ErrForeignCluster), errors.Is(err, ErrSplitWriter), errors.Is(err, ErrWriterDropped):
		n.logRefusalOnce(e.ID, e.Name, err)
		n.noteFailed(e.ID, err.Error(), false)
	case err != nil:
		n.noteFailed(e.ID, "the peer's state was not adopted: "+err.Error(), false)
	case adopted:
		n.o.Logger.Info("cluster state adopted", "epoch", pr.State.Epoch, "revision", pr.State.Revision, "from", e.Name)
		if removed {
			n.removed()
		}
	}
	return false, nil
}
