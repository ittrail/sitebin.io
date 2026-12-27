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
	"slices"
	"sync"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/wire"
	"github.com/ittrail/sitebin.io/internal/ids"
)

// PollPath is the route nodes poll each other on, behind the peer gate.
const PollPath = "/cluster/v1/poll"

const (
	// maxPollBody bounds a poll request, which carries its sender's report
	// (64 KiB; it was 16 KiB before reports).
	maxPollBody     = 64 << 10
	maxPollResponse = 4 << 20
	// pollBackGap is the shortest gap between two immediate polls of one
	// member, by the node's clock.
	pollBackGap = 2 * time.Second
	// maxReportedSetAside bounds the set-asides a report carries: the
	// newest, so that the report stays well inside maxPollBody.
	maxReportedSetAside = 32
	// maxReportText bounds each text of a report a peer sent (a reason, a
	// warning), cut on a character boundary.
	maxReportText = 512
)

// SetAsideSummary is one set-aside this node holds: the units it wrote in
// epoch Epoch after sequence AfterSeq that the cluster did not keep, copied
// to Dir at At, and why (its record's reasons). An older release reports
// no why.
type SetAsideSummary struct {
	Dir      string    `json:"dir"`
	Epoch    uint64    `json:"epoch"`
	AfterSeq uint64    `json:"after_seq"`
	Units    int       `json:"units"`
	Why      []string  `json:"why,omitempty"`
	At       time.Time `json:"at"`
}

// PollRequest is what a node tells the one it polls about itself. It
// carries the node's report: its currency, its configuration
// fingerprint, the members its last round failed to reach, its set-asides,
// the uid and gid it runs as (nil where the platform has none) and whether
// it is ready (Node.Ready). Older nodes ignore the fields. Writer is the
// writer the node's state names at Epoch: a waiting writer start counts a
// poll it is sent by it (pending.go); an older node sends none.
type PollRequest struct {
	Protocol    int               `json:"protocol"`
	Version     string            `json:"version,omitempty"`
	Address     string            `json:"address,omitempty"`
	Epoch       uint64            `json:"epoch"`
	Revision    uint64            `json:"revision"`
	Writer      string            `json:"writer,omitempty"`
	Currency    *Currency         `json:"currency,omitempty"`
	Fingerprint Fingerprint       `json:"fingerprint,omitempty"`
	Unreachable []string          `json:"unreachable,omitempty"`
	SetAside    []SetAsideSummary `json:"set_aside,omitempty"`
	UID         *int              `json:"uid,omitempty"`
	GID         *int              `json:"gid,omitempty"`
	Ready       bool              `json:"ready,omitempty"`
	NewCA       bool              `json:"new_ca,omitempty"` // NodeEntry.NewCA
	// Fetch is the writer's, after a removal: a member with an older revision than
	// this one fetches the state now, and not with its next round.
	Fetch bool `json:"fetch,omitempty"`
}

// PollResponse answers a poll with the answering node's state, its
// configuration fingerprint and whether it is ready in the role that state
// gives it (Node.readyIn).
type PollResponse struct {
	Protocol    int         `json:"protocol"`
	NodeID      string      `json:"node_id"`
	Version     string      `json:"version,omitempty"`
	State       State       `json:"state"`
	Fingerprint Fingerprint `json:"fingerprint,omitempty"`
	Ready       bool        `json:"ready,omitempty"`
}

var errUnchanged = errors.New("cluster: nothing to change")

// recordReported lets the writer take over what a member reports about itself: the
// version, a non-empty address and whether it goes on with another CA. One Update,
// only on a change. On a node that is not the writer it does nothing, and while a
// switchover holds the state frozen (ErrHandover) there is nothing to record: the
// member reports again in its next poll.
func (n *Node) recordReported(id, version, address string, newCA bool) error {
	st, err := n.store.Current()
	if err != nil || st.Writer != n.id.NodeID {
		return err
	}
	e, ok := st.Node(id)
	if !ok || (e.Version == version && e.NewCA == newCA && (address == "" || e.Address == address)) {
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
			if s.Nodes[i].NewCA != newCA {
				s.Nodes[i].NewCA, changed = newCA, true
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
	if errors.Is(err, errUnchanged) || errors.Is(err, ErrNotWriter) || errors.Is(err, ErrHandover) {
		return nil
	}
	return err
}

// maxSetAsideDir bounds a set-aside's folder name in a report.
const maxSetAsideDir = 256

// reportableSetAside reports whether a peer takes s in a report: a folder
// name printable within maxSetAsideDir bytes, and a unit count not below 0.
// SetSetAside keeps only those, so a node's own set-asides never cost it a
// poll (checkReport refuses the others).
func reportableSetAside(s SetAsideSummary) bool {
	return printable(s.Dir, maxSetAsideDir) && s.Units >= 0
}

// checkReport checks the report a peer's poll carries before anything keeps
// it. What has a shape (ids, uids, a set-aside) must have it, or the poll is
// refused; this node never sends one that does not. A fingerprint of
// another shape (another release's, say) is kept as none, as an answer's is:
// unknown, so not promotable, and the rest of the poll is taken. Free text
// (reasons, warnings, group names, a set-aside's why) is cut to
// maxReportText, its control characters replaced, so that nothing a peer
// sends can drive the terminal of `sitebin cluster status`.
func checkReport(req *PollRequest) error {
	bad := errors.New("cluster: the report is not valid")
	if !validFingerprint(req.Fingerprint) {
		req.Fingerprint = nil
	}
	for _, id := range req.Unreachable {
		if !ids.ValidID(id) {
			return bad
		}
	}
	if req.UID != nil && *req.UID < 0 || req.GID != nil && *req.GID < 0 {
		return bad
	}
	for i := range req.SetAside {
		s := &req.SetAside[i]
		if !reportableSetAside(*s) {
			return bad
		}
		for j := range s.Why {
			s.Why[j] = cleanText(s.Why[j])
		}
	}
	if c := req.Currency; c != nil {
		c.Role = cleanText(c.Role)
		checkDatabaseReport(c)
		for _, l := range [][]string{c.Reasons, c.Warnings, c.ConfigDiffers} {
			for i := range l {
				l[i] = cleanText(l[i])
			}
		}
	}
	return nil
}

// cleanText is wire.CleanText for a report's text.
func cleanText(s string) string { return wire.CleanText(s, maxReportText) }

func (n *Node) handlePoll(w http.ResponseWriter, r *http.Request) { n.servePoll(w, r, nil) }

// pendingPoll is the poll route of a writer that waits in its start check
// (pending.go): read-only. It answers the state this node holds and
// keeps the peer's report in memory, as every poll does, but records
// nothing in the state (no version, no address) and polls nobody back: the
// node is no writer yet, and may never be. heard gets every valid request,
// with the member that sent it, for the start check to count.
func (n *Node) pendingPoll(heard func(peer string, req PollRequest)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { n.servePoll(w, r, heard) })
}

// servePoll answers a poll; a non-nil heard makes it pendingPoll's.
func (n *Node) servePoll(w http.ResponseWriter, r *http.Request, heard func(peer string, req PollRequest)) {
	readOnly := heard != nil
	peer, ok := PeerFrom(r.Context())
	if !ok {
		n.refuse(w, r, http.StatusUnauthorized, "CERTIFICATE_REQUIRED", "a cluster member certificate is required")
		return
	}
	var req PollRequest
	body := http.MaxBytesReader(w, r.Body, maxPollBody)
	if json.NewDecoder(body).Decode(&req) != nil || req.Protocol != Protocol || !printable(req.Version, 64) ||
		(req.Address != "" && ValidAddress(req.Address) != nil) || checkReport(&req) != nil {
		n.refuse(w, r, http.StatusBadRequest, "BAD_REQUEST", "the poll request is not valid")
		return
	}
	n.notePolledUs(peer.ID, req)
	if readOnly {
		heard(peer.ID, req) // a pending node records nothing in the state
	} else {
		if err := n.recordReported(peer.ID, req.Version, req.Address, req.NewCA); err != nil {
			n.o.Logger.Error("cluster poll: cannot record a peer's report", "peer", peer.Name, "error", err)
			writeError(w, http.StatusInternalServerError, "INTERNAL", "the report could not be recorded")
			return
		}
	}
	st, err := n.store.Current()
	if err != nil {
		n.refuse(w, r, http.StatusServiceUnavailable, "STATE_UNAVAILABLE", "the cluster state cannot be read")
		return
	}
	fetch := req.Fetch && peer.ID == st.Writer && req.Epoch == st.Epoch && req.Revision > st.Revision
	if (req.Epoch > st.Epoch || fetch) && !readOnly {
		n.pollBack(peer.ID) // in the background: the answer never waits
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(PollResponse{Protocol: Protocol, NodeID: n.id.NodeID, Version: n.o.Version, State: st,
		Fingerprint: n.fp, Ready: n.readyIn(st)})
}

// pollRequest is this node's poll request at state st, with its currency c:
// its report as it stands now, and the members its last round failed to
// reach.
func (n *Node) pollRequest(st State, c Currency) PollRequest {
	n.report.mu.Lock()
	aside := n.report.setAside
	if len(aside) > maxReportedSetAside {
		aside = slices.SortedFunc(slices.Values(aside), func(a, b SetAsideSummary) int { return a.At.Compare(b.At) })
		aside = aside[len(aside)-maxReportedSetAside:]
	}
	aside = slices.Clone(aside)
	n.report.mu.Unlock()
	req := PollRequest{Protocol: Protocol, Version: n.o.Version, Address: n.cfg.Address, Epoch: st.Epoch,
		Revision: st.Revision, Writer: st.Writer, Currency: &c, Fingerprint: n.fp, Unreachable: n.lastUnreachable(),
		SetAside: aside, UID: n.uid, GID: n.gid, Ready: n.Ready(), NewCA: true,
		Fetch: n.telling.Load()}
	fitReport(&req)
	return req
}

// pollBack polls the member id at once, in the background, because its poll
// carried a higher epoch than this node holds, or it is the writer and asked for it
// after a removal (PollRequest.Fetch): a new writer or the new list is learned, and
// a writer the cluster replaced stops, without waiting for this node's next round.
// At most once every pollBackGap per member, by the node's clock (a clock that went
// back allows it); nothing before Start or once the node ends.
func (n *Node) pollBack(id string) {
	now := n.o.Now()
	n.report.mu.Lock()
	if last, ok := n.report.pollBack[id]; ok {
		if d := now.Sub(last); d >= 0 && d < pollBackGap {
			n.report.mu.Unlock()
			return
		}
	}
	if n.report.pollBack == nil {
		n.report.pollBack = map[string]time.Time{}
	}
	n.report.pollBack[id] = now
	n.report.mu.Unlock()
	n.spawn(func(ctx context.Context) {
		st, err := n.store.Current()
		if err != nil {
			return
		}
		e, ok := st.Node(id)
		if !ok || e.Address == "" {
			return
		}
		body, err := json.Marshal(n.pollRequest(st, n.Currency()))
		if err != nil {
			return
		}
		_, err = n.pollPeer(ctx, e, body)
		if errors.Is(err, ErrLeft) || errors.Is(err, ErrNotMember) {
			n.removed() // as the poll loop acts on its round's
			return
		}
		// An ending node checks no role, as the poll loop does not:
		// the end of a switchover's run must not end the node meanwhile.
		if ctx.Err() != nil {
			return
		}
		n.refreshCur()
		n.checkRole()
	})
}

// PollOnce polls every other member that has an address, in parallel, and
// adopts a newer state an answer carries. Each request carries this node's
// report, with the members the previous round failed to reach. A
// peer that fails is recorded in peers.json, not returned; the error is for
// a node that cannot poll at all (no readable state, or it has left). After
// every round the state in memory (cur) is set from the file, so a change
// another process made (the CLI's serving switch) reaches the hot paths
// within one round.
func (n *Node) PollOnce(ctx context.Context) error {
	_, err := n.pollRound(ctx)
	return err
}

// roundResult counts one pollRound's answers, each against the state
// the round began with: Reached the members that answered with a state of
// this cluster, Higher those at a higher epoch whose state was offered and
// taken (adopted, or held already from another answer of the round), Split
// those at the same epoch that name another writer.
type roundResult struct {
	Reached, Higher, Split int
	// blocked counts the answers that keep a writer start from going on
	// and are no split: a higher state that was not taken (one that drops
	// this node, or one that is not valid).
	blocked int
	// adopted: this node took the state of an answer.
	adopted bool
	// epochOf is the epoch each member that answered with a valid state of
	// this cluster gave, by node id.
	epochOf map[string]uint64
}

// foundAt reports whether the round found the member id at epoch, with
// nothing higher or split anywhere. A switchover's target that refuses the
// confirm (nothing committed) lets its writer carry on only with a round
// after the refusal that holds this (startCheck, swConfirm): a target the
// cluster has moved past may refuse too, and must not make a second
// writer.
func (r roundResult) foundAt(id string, epoch uint64) bool {
	e, ok := r.epochOf[id]
	return ok && e == epoch && r.Higher == 0 && r.Split == 0 && r.blocked == 0
}

// classify counts the answer p of the member id against st, the state the
// round began with.
func (r *roundResult) classify(st State, id string, p peerPoll) {
	if !p.answered {
		return
	}
	r.adopted = r.adopted || p.adopted
	rs := p.state
	if rs.Validate() != nil {
		// A higher epoch that is not valid is not taken, and no writer
		// start goes on over it.
		if rs.Epoch > st.Epoch {
			r.Reached++
			r.blocked++
		}
		return
	}
	if rs.ClusterID != st.ClusterID {
		return
	}
	r.Reached++
	if r.epochOf == nil {
		r.epochOf = map[string]uint64{}
	}
	r.epochOf[id] = rs.Epoch
	switch {
	case rs.Epoch > st.Epoch && p.offerErr == nil:
		r.Higher++
	case rs.Epoch > st.Epoch:
		r.blocked++
	case rs.Epoch == st.Epoch && rs.Writer != st.Writer:
		r.Split++
	}
}

// pollRound is PollOnce's round, with its answers counted (roundResult).
// The counts stand even when the round's error is peers.json's.
func (n *Node) pollRound(ctx context.Context) (roundResult, error) {
	defer n.refreshCur()
	var res roundResult
	st, err := n.store.Current()
	if err != nil {
		return res, err
	}
	self := n.Currency()
	body, err := json.Marshal(n.pollRequest(st, self))
	if err != nil {
		return res, err
	}
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		blocked error
		// writerRefused: the node the local state names as writer answered
		// 403 NOT_A_MEMBER this round.
		writerRefused bool
		// unreachable: the members this round failed to reach, refusals
		// included (noteFailed).
		unreachable []string
	)
	for _, e := range st.Nodes {
		if e.ID == n.id.NodeID || e.Address == "" {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			// failed is this very poll's, never the peer book's, which a
			// poll-back may have changed in between.
			p, err := n.pollPeer(ctx, e, body)
			mu.Lock()
			defer mu.Unlock()
			if errors.Is(err, ErrLeft) || errors.Is(err, ErrNotMember) {
				blocked = err
			}
			if p.refused && e.ID == st.Writer {
				writerRefused = true
			}
			if p.failed {
				unreachable = append(unreachable, e.ID)
			}
			res.classify(st, e.ID, p)
		}()
	}
	wg.Wait()
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	n.noteRound(self, unreachable)
	if blocked != nil {
		return res, blocked
	}
	if n.countWriterRefusal(writerRefused) {
		n.removed()
		return res, ErrLeft
	}
	return res, n.writePeers()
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

// peerPoll is what one poll of a member found.
type peerPoll struct {
	// refused: a 403 NOT_A_MEMBER answer from that very node. failed: this
	// poll recorded a failure (noteFailed) rather than a reach.
	refused, failed bool
	// answered: a poll answer of this protocol came back, with state; and
	// offerErr is what offering that state gave (nil: taken, or not newer).
	// adopted: it was taken.
	answered bool
	adopted  bool
	state    State
	offerErr error
}

// pollPeer polls one member. Its identity is the node id the request was
// addressed to (verified against the answering certificate), never a field of
// the answer. The error it returns is only ErrLeft or ErrNotMember.
func (n *Node) pollPeer(ctx context.Context, e NodeEntry, body []byte) (peerPoll, error) {
	ctx, cancel := context.WithTimeout(ctx, n.o.PeerTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, NodeURL(e.ID, PollPath), bytes.NewReader(body))
	if err != nil {
		return peerPoll{}, nil
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := n.cli.Do(req)
	if err != nil {
		n.noteFailed(e.ID, err.Error(), false)
		return peerPoll{failed: true}, nil
	}
	n.noteClockDate(e.ID, resp.Header.Get("Date"))
	if resp.StatusCode != http.StatusOK {
		var pe *PeerError
		perr := decodePeerError(resp)
		isRefused := errors.As(perr, &pe) && pe.Status == http.StatusForbidden && pe.Code == "NOT_A_MEMBER"
		n.noteFailed(e.ID, fmt.Sprintf("the peer answered HTTP %d", resp.StatusCode), isRefused)
		return peerPoll{refused: isRefused, failed: true}, nil
	}
	defer resp.Body.Close()
	var pr PollResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxPollResponse)).Decode(&pr); err != nil || pr.Protocol != Protocol {
		n.noteFailed(e.ID, "the peer's answer is not a cluster poll answer", false)
		return peerPoll{failed: true}, nil
	}
	version := pr.Version
	if !printable(version, 64) {
		version = ""
	}
	n.noteReached(e.ID, version, pr.State.Epoch, pr.State.Revision)
	out := peerPoll{answered: true, state: pr.State}
	adopted, removed, err := n.store.offer(pr.State, e.ID)
	out.adopted, out.offerErr = adopted, err
	switch {
	case errors.Is(err, ErrLeft), errors.Is(err, ErrNotMember):
		return out, err
	case errors.Is(err, ErrForeignCluster), errors.Is(err, ErrSplitWriter), errors.Is(err, ErrWriterDropped), errors.Is(err, ErrRemovedMember):
		n.logRefusalOnce(e.ID, e.Name, err)
		n.noteFailed(e.ID, err.Error(), false)
		out.failed = true
	case err != nil:
		n.noteFailed(e.ID, "the peer's state was not adopted: "+err.Error(), false)
		out.failed = true
	case adopted:
		n.o.Logger.Info("cluster state adopted", "epoch", pr.State.Epoch, "revision", pr.State.Revision, "from", e.Name)
		if removed {
			n.removed()
		}
	}
	// The writer's answer says how it is configured: what decide holds this
	// node's configuration against (WriterFingerprint).
	if cur := n.cur.Load(); err == nil && cur != nil && cur.Writer == e.ID {
		n.noteWriterFingerprint(e.ID, pr.Fingerprint)
	}
	return out, nil
}
