//go:build ee

package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/store"
)

// The target's side of a planned switchover. The
// writer W, frozen at (E, N), asks this follower T to prepare: T adopts W's
// frozen state, checks that it may take over, catches up exactly to (E, N)
// and keeps a record of the handover. W's confirm then claims that record,
// checks that nothing moved since, and T promotes itself to the writer of
// E + 1 and ends, so that the process starts again as the writer. W's side
// is the switch.
//
// T drains as W does, and at the same time: W's notice at its holding, or
// else the prepare, turns T's /serve from 200 to 404 while its gate still
// serves, so a distributor takes it out of rotation before it ends, and
// one that reads 404 as a soft stop keeps what is open on it. Once it took
// over, it ends no sooner than drainLead after /serve left 200, and at
// once when /serve did not answer 200 as the drain began (its serving
// switch off, its edge not running, its copy stale): a distributor that
// held it out has nothing to drain, and /serve answers 503 for as long as
// that drain runs, even once the node would serve (a confirm that switches
// its serving on, its edge starting), never 404. The notice claims no record and lapses after handoverTTL; the
// prepare uses it up. The handover's end without a commit (a refused
// prepare or confirm, an expiry) gives /serve back its answer; the drain
// never touches the serving switch in the state.
//
// A follower promoted outside a handover (sitebin cluster promote) drains
// the same way from the moment the state names it the writer
// (learnedWriter), by the same rule for its end.

// The handover routes, behind the peer gate, on either role.
const (
	HandoverPath        = "/cluster/v1/handover"
	HandoverConfirmPath = "/cluster/v1/handover/confirm"
	HandoverNoticePath  = "/cluster/v1/handover/notice"
)

const (
	// handoverTTL: how long a prepared handover waits for its confirm, and
	// how long an outcome is kept as a tombstone.
	handoverTTL = 30 * time.Second
	// handoverPrepareMax bounds the prepare's catch-up.
	handoverPrepareMax = 2 * time.Minute
	// handoverPruneSlack: the prune timer fires this long after the
	// earliest record is due, so that it is past due by the node's clock.
	handoverPruneSlack = 100 * time.Millisecond
	// maxConfirmBody bounds a confirm request, which carries no state.
	maxConfirmBody = 4 << 10
	// maxHandoverBody bounds a prepare request: it carries the writer's
	// state, which a poll answer may carry as large.
	maxHandoverBody = maxPollResponse
)

// The handover routes' own answers.
const (
	codeNotFollower     = "NOT_FOLLOWER"     // 409: a handover asked of the writer
	codeWrongEpoch      = "WRONG_EPOCH"      // 409: not the epoch, boot or writer this node follows
	codeNotTheWriter    = "NOT_THE_WRITER"   // 403: the caller is not the writer this node follows
	codeNotPromotable   = "NOT_PROMOTABLE"   // 409: the message lists the reasons
	codeHandoverBusy    = "HANDOVER_BUSY"    // 409: another handover runs here
	codeHandoverExpired = "HANDOVER_EXPIRED" // 409: no such handover is prepared (also for an unknown id)
	codeMoved           = "MOVED"            // 409: this node's position or state is no longer W's
	codeSuperseded      = "SUPERSEDED"       // 409: this node's state is past the confirm's epoch; the answer carries it
	codeTimeout         = "TIMEOUT"          // 504: the catch-up did not reach the position in time
)

// HandoverRequest is W's prepare: the position it froze at, (Epoch, Seq),
// in its journal of boot Boot, its release and configuration, and the
// cluster state it froze.
type HandoverRequest struct {
	Epoch       uint64      `json:"epoch"`
	Boot        string      `json:"boot"`
	Seq         uint64      `json:"seq"`
	Version     string      `json:"version"`
	Fingerprint Fingerprint `json:"fingerprint"`
	State       State       `json:"state"` // W's frozen state
}

// HandoverAnswer is a prepare's 200: the handover's id and the position T
// applied, "E.N".
type HandoverAnswer struct {
	Handover string `json:"handover"`
	Applied  string `json:"applied"`
}

// HandoverNotice is W's notice at its holding that a handover to this node
// begins, at the epoch W writes: this node leaves the rotation now, so that
// its drain runs beside W's.
type HandoverNotice struct {
	Epoch uint64 `json:"epoch"`
}

// ConfirmRequest is W's confirm of a prepared handover, at the position it
// prepared. Serve puts T in rotation as it becomes the writer.
type ConfirmRequest struct {
	Handover string `json:"handover"`
	Epoch    uint64 `json:"epoch"`
	Seq      uint64 `json:"seq"`
	Serve    bool   `json:"serve,omitempty"`
}

// ConfirmAnswer is a confirm's 200: the state of epoch E + 1, naming T.
type ConfirmAnswer struct {
	State State `json:"state"`
}

// SupersededAnswer is a confirm's 409 SUPERSEDED: the cluster's error
// shape, and this node's state, whose epoch is past the confirm's. The
// writer offers that state as a poll's answer (swConfirm).
type SupersededAnswer struct {
	Error   string `json:"error"`
	Message string `json:"message"`
	State   State  `json:"state"`
}

// The phases of a handover record: prepared until a confirm claims it,
// claimed while that confirm runs, then a tombstone of its outcome,
// committed or expired.
const (
	phasePrepared  = "prepared"
	phaseClaimed   = "claimed"
	phaseCommitted = "committed"
	phaseExpired   = "expired"
)

// handoverRecord is one handover W prepared on this node, under
// n.handoverMu. Time removes a prepared record past expires and a tombstone
// at expires (handoverTTL after it was made); a claimed record never, and
// every claim ends in a tombstone (committed or expired) on every path.
type handoverRecord struct {
	id         string
	epoch, seq uint64
	rev        uint64 // the revision of W's frozen state
	from       string // W's node id
	fromName   string // W's name, for the log
	expires    time.Time
	phase      string
	// done is closed once a claim has its outcome, out; a confirm that
	// found the record claimed waits for it.
	done chan struct{}
	out  handoverOutcome
}

// handoverOutcome is how a claim ended: the committed state, or the answer
// that refused it (status not 0). unknown marks the end of a promotion that
// failed and could not tell whether it committed (its re-read failed): a
// confirm that meets it answers from a state read of its own (refuseConfirm),
// never from the stored refusal.
type handoverOutcome struct {
	state     State
	status    int
	code, msg string
	unknown   bool
}

// decodeHandover reads a handover route's JSON body, at most max bytes, to
// its end: a confirm that waits on another's claim then sees its caller
// hang up.
func decodeHandover(w http.ResponseWriter, r *http.Request, max int64, v any) bool {
	body := http.MaxBytesReader(w, r.Body, max)
	if json.NewDecoder(body).Decode(v) != nil {
		return false
	}
	_, err := io.Copy(io.Discard, body)
	return err == nil
}

// answerHandover answers v, flushed.
func answerHandover(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(v)
	_ = http.NewResponseController(w).Flush() // an error: the connection is gone
}

// prepareMax is the bound of a prepare's catch-up.
func (n *Node) prepareMax() time.Duration {
	if n.o.handoverMax != nil {
		if d := n.o.handoverMax(); d > 0 {
			return d
		}
	}
	return handoverPrepareMax
}

// serveHandover is the prepare. Its checks, in order: the caller
// is the writer this node follows; this node is a follower; W's frozen
// state is adopted, or already held; the request is at the epoch and the
// writer boot this node follows; this node may take over from W's release
// and configuration; no other handover runs here. Then it holds at
// catching-up, catches up to (E, N) and keeps a prepared record.
func (n *Node) serveHandover(w http.ResponseWriter, r *http.Request) {
	caller, ok := PeerFrom(r.Context())
	if !ok {
		n.refuse(w, r, http.StatusUnauthorized, "CERTIFICATE_REQUIRED", "a cluster member certificate is required")
		return
	}
	var req HandoverRequest
	if !decodeHandover(w, r, maxHandoverBody, &req) || !printable(req.Version, 64) {
		n.refuse(w, r, http.StatusBadRequest, codeBadRequest, "the handover request is not valid")
		return
	}
	cur, err := n.store.Current()
	if err != nil {
		n.refuse(w, r, http.StatusServiceUnavailable, "STATE_UNAVAILABLE", "the cluster state cannot be read")
		return
	}
	// 1. Only the writer this node follows hands the cluster over.
	if caller.ID != cur.Writer {
		n.refuse(w, r, http.StatusForbidden, codeNotTheWriter, "only the writer this node follows hands the cluster over")
		return
	}
	// The writer's notice ends with its prepare: from here the prepare and
	// the record it keeps hold the drain, and a refusal lifts it.
	defer n.endNotice()
	// 2. The target is a follower with a replica.
	if !n.follower || n.replica == nil || cur.Writer == n.id.NodeID {
		n.refuse(w, r, http.StatusConflict, codeNotFollower, "this node is the writer; a handover goes to a follower")
		return
	}
	// 3. W's frozen state, adopted before the checks. Adopt is
	// asked first: it tells a refusal of the state (409) from a failure to
	// write it (500), which Offer answers alike.
	if _, err := Adopt(cur, req.State, caller.ID); err != nil {
		n.refuse(w, r, http.StatusConflict, codeWrongEpoch, "the writer's frozen state is refused: "+err.Error())
		return
	}
	adopted, removed, err := n.store.offer(req.State, caller.ID)
	switch {
	case removed:
		n.removed()
		n.refuse(w, r, http.StatusConflict, codeWrongEpoch, "the writer's frozen state no longer lists this node")
		return
	case err != nil:
		n.o.Logger.Error("cluster: a handover's frozen state cannot be adopted", "from", caller.Name, "error", err)
		writeError(w, http.StatusInternalServerError, codeInternal, "the writer's frozen state could not be adopted")
		return
	}
	if cur, err = n.store.Current(); err != nil {
		n.refuse(w, r, http.StatusServiceUnavailable, "STATE_UNAVAILABLE", "the cluster state cannot be read")
		return
	}
	if !adopted && (cur.Epoch != req.State.Epoch || cur.Revision != req.State.Revision || cur.Writer != req.State.Writer) {
		n.refuse(w, r, http.StatusConflict, codeWrongEpoch, "the writer's frozen state is older than the one this node holds")
		return
	}
	// 4. The epoch and the writer boot this node follows.
	if req.Epoch != cur.Epoch || cur.Writer != caller.ID || req.Boot != n.replica.Progress().WriterBoot {
		n.refuse(w, r, http.StatusConflict, codeWrongEpoch, "the handover is not at the epoch and writer boot this node follows")
		return
	}
	// 5. The version and configuration rules.
	if reasons := n.notPromotableFrom(req); len(reasons) > 0 {
		n.refuse(w, r, http.StatusConflict, codeNotPromotable, strings.Join(reasons, "; "))
		return
	}
	// 6. This node goes on running (asked under the lock Stopping asks for a
	// handover under), and one handover at a time: none prepared or claimed,
	// and no other prepare catching up.
	n.handoverMu.Lock()
	if n.stopping.Load() {
		n.handoverMu.Unlock()
		n.refuse(w, r, http.StatusConflict, codeNotPromotable, nodeStopping)
		return
	}
	if n.preparing || n.liveHandoverLocked(n.o.Now()) {
		n.handoverMu.Unlock()
		n.refuse(w, r, http.StatusConflict, codeHandoverBusy, "another handover is running on this node")
		return
	}
	n.preparing = true
	n.targetDrainLocked(n.o.Now())
	n.handoverMu.Unlock()
	kept := false
	defer func() {
		if !kept {
			n.handoverMu.Lock()
			n.preparing = false
			n.targetDrainLocked(n.o.Now())
			n.handoverMu.Unlock()
		}
	}()

	n.hold("catching-up")
	to := journal.Position{Epoch: req.Epoch, Seq: req.Seq}
	bound := n.prepareMax()
	ctx, cancel := context.WithTimeout(r.Context(), bound)
	defer cancel() // what the catch-up leaves of it is the database check's
	err = n.replica.CatchUp(ctx, to)
	var nc *repl.NotCaughtUpError
	switch {
	case err == nil:
	case errors.Is(err, context.DeadlineExceeded):
		// Only records not received in time (CatchUp's deadline).
		msg := "not caught up to " + to.String() + " within " + shortDuration(bound)
		if errors.As(err, &nc) {
			msg += ": " + strings.Join(nc.Reasons, "; ")
		}
		n.refuse(w, r, http.StatusGatewayTimeout, codeTimeout, msg)
		return
	case errors.As(err, &nc):
		n.refuse(w, r, http.StatusConflict, codeNotPromotable, strings.Join(nc.Reasons, "; "))
		return
	default:
		// CatchUp's own refusal of the position: another epoch, a reset
		// during it, the replicator not running.
		n.o.Logger.Warn("cluster: a handover's catch-up failed", "from", caller.Name, "position", to.String(), "error", err)
		writeError(w, http.StatusInternalServerError, codeInternal, "the catch-up failed: "+err.Error())
		return
	}
	// The primaries are stopped by now: each replica has to hold what its
	// primary had then.
	check := n.databaseCheck()
	if check == nil && n.needsReplicas() {
		n.refuse(w, r, http.StatusConflict, codeNotPromotable, noDatabaseCheck+" (on "+n.id.Name+"; see its log)")
		return
	}
	if check != nil {
		if err := check(ctx); err != nil {
			if errors.Is(err, ErrDatabasesNotReady) {
				n.refuse(w, r, http.StatusServiceUnavailable, codeNotReady, ErrDatabasesNotReady.Error())
				return
			}
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				n.refuse(w, r, http.StatusGatewayTimeout, codeTimeout,
					n.refusedByDatabases("the database replicas were not compared within "+shortDuration(bound), err))
				return
			}
			n.refuse(w, r, http.StatusConflict, codeNotPromotable, n.refusedByDatabases("the database replicas are not ready", err))
			return
		}
	}
	if check == nil {
		missing, err := n.settleWithoutCheck(dbreplica.List)
		if err != nil {
			n.o.Logger.Error("cluster: a handover is refused: whether this node's databases are complete cannot be told or noted", "from", caller.Name, "error", err)
			writeError(w, http.StatusInternalServerError, codeInternal, "whether this node's databases are complete cannot be told or noted: "+err.Error())
			return
		}
		if why := notCopied(missing); why != "" {
			n.refuse(w, r, http.StatusConflict, codeNotPromotable, why+" (on "+n.id.Name+")")
			return
		}
	}
	applied := n.replica.Progress().Applied
	now := n.o.Now()
	rec := &handoverRecord{id: ids.New(), epoch: req.Epoch, seq: req.Seq, rev: req.State.Revision,
		from: caller.ID, fromName: caller.Name, expires: now.Add(handoverTTL), phase: phasePrepared,
		done: make(chan struct{})}
	n.handoverMu.Lock()
	if n.handovers == nil {
		n.handovers = map[string]*handoverRecord{}
	}
	n.handovers[rec.id] = rec
	n.preparing, kept = false, true
	n.targetDrainLocked(now)
	n.armHandoverPruneLocked()
	n.handoverMu.Unlock()
	n.o.Logger.Info("cluster: handover from " + caller.Name + ": prepared at " + to.String())
	answerHandover(w, HandoverAnswer{Handover: rec.id, Applied: applied.String()})
}

// serveHandoverNotice is W's notice at its holding: from the writer this
// node follows, at its epoch, to a follower, it turns /serve from 200 to
// 404 for handoverTTL, or until the prepare that follows ends. It claims no
// record, so a prepare is never busy with it.
func (n *Node) serveHandoverNotice(w http.ResponseWriter, r *http.Request) {
	if n.o.noticeServe != nil && n.o.noticeServe(w, r) {
		return
	}
	caller, ok := PeerFrom(r.Context())
	if !ok {
		n.refuse(w, r, http.StatusUnauthorized, "CERTIFICATE_REQUIRED", "a cluster member certificate is required")
		return
	}
	var req HandoverNotice
	if !decodeHandover(w, r, maxConfirmBody, &req) {
		n.refuse(w, r, http.StatusBadRequest, codeBadRequest, "the notice is not valid")
		return
	}
	cur, err := n.store.Current()
	switch {
	case err != nil:
		n.refuse(w, r, http.StatusServiceUnavailable, "STATE_UNAVAILABLE", "the cluster state cannot be read")
		return
	case caller.ID != cur.Writer:
		n.refuse(w, r, http.StatusForbidden, codeNotTheWriter, "only the writer this node follows hands the cluster over")
		return
	case !n.follower || cur.Writer == n.id.NodeID:
		n.refuse(w, r, http.StatusConflict, codeNotFollower, "this node is the writer; a handover goes to a follower")
		return
	case req.Epoch != cur.Epoch:
		n.refuse(w, r, http.StatusConflict, codeWrongEpoch, "the notice is not at the epoch this node follows")
		return
	}
	now := n.o.Now()
	n.handoverMu.Lock()
	n.noticeUntil = now.Add(handoverTTL)
	n.targetDrainLocked(now)
	n.armHandoverPruneLocked()
	n.handoverMu.Unlock()
	n.o.Logger.Info("cluster: handover from " + caller.Name + ": this node leaves the rotation for it")
	answerHandover(w, struct{}{})
}

// endNotice ends the writer's notice, once its prepare has ended.
func (n *Node) endNotice() {
	n.handoverMu.Lock()
	defer n.handoverMu.Unlock()
	n.noticeUntil = time.Time{}
	n.targetDrainLocked(n.o.Now())
}

// notPromotableFrom says why this node cannot take over from a writer of
// the request's release and configuration, or with its own copy; nothing when
// it can.
func (n *Node) notPromotableFrom(req HandoverRequest) []string {
	var reasons []string
	switch cmp, ok := compareVersions(n.o.Version, req.Version); {
	case !ok:
		reasons = append(reasons, fmt.Sprintf("version unknown (this node %q, the writer %q)", n.o.Version, req.Version))
	case cmp < 0:
		reasons = append(reasons, fmt.Sprintf("version %s is older than the writer's %s", n.o.Version, req.Version))
	}
	fp := req.Fingerprint
	if !validFingerprint(fp) {
		fp = nil // another shape is none, as in a poll
	}
	if len(fp) == 0 {
		reasons = append(reasons, "the writer's configuration is not known")
	} else if d := fp.Differs(n.fp); len(d) > 0 {
		reasons = append(reasons, "configuration differs from the writer's: "+strings.Join(d, ", "))
	}
	if err := store.CheckSites(n.dir); err != nil {
		reasons = append(reasons, err.Error())
	}
	return reasons
}

// liveHandoverLocked reports whether a handover runs here: a record claimed,
// or prepared and not past its expiry. Callers hold handoverMu.
func (n *Node) liveHandoverLocked(now time.Time) bool {
	for _, rec := range n.handovers {
		if rec.phase == phaseClaimed || rec.phase == phasePrepared && !now.After(rec.expires) {
			return true
		}
	}
	return false
}

// committedFrom reports whether st is the state a confirm of (epoch, seq)
// made: epoch + 1, naming this node, its last history entry a switchover
// from exactly there. A resend, after a lost answer or this node's restart,
// is answered from it.
func (n *Node) committedFrom(st State, epoch, seq uint64) bool {
	if st.Epoch != epoch+1 || st.Writer != n.id.NodeID || len(st.History) == 0 {
		return false
	}
	last := st.History[len(st.History)-1]
	return last.Epoch == st.Epoch && last.Kind == KindSwitchover && last.FromEpoch == epoch && last.FromSeq == seq
}

// serveHandoverConfirm is the confirm: a resend of a committed
// confirm answers the state; otherwise the record is claimed before
// anything is checked, so that expiry cannot take it meanwhile. One claim
// decides; a confirm that finds the record claimed waits for that outcome.
// A confirm that finds the handover ended or gone answers from a state read
// taken after it looked (refuseConfirm), never from its first one.
func (n *Node) serveHandoverConfirm(w http.ResponseWriter, r *http.Request) {
	caller, ok := PeerFrom(r.Context())
	if !ok {
		n.refuse(w, r, http.StatusUnauthorized, "CERTIFICATE_REQUIRED", "a cluster member certificate is required")
		return
	}
	var req ConfirmRequest
	if !decodeHandover(w, r, maxConfirmBody, &req) {
		n.refuse(w, r, http.StatusBadRequest, codeBadRequest, "the confirm request is not valid")
		return
	}
	cur, err := n.store.Current()
	if err != nil {
		n.refuse(w, r, http.StatusServiceUnavailable, "STATE_UNAVAILABLE", "the cluster state cannot be read")
		return
	}
	// 1. Committed already: a resend, or this node started again since.
	if n.committedFrom(cur, req.Epoch, req.Seq) {
		n.answerCommitted(w, cur)
		return
	}
	if n.o.confirmRead != nil {
		n.o.confirmRead()
	}
	// 2. The record, claimed before its checks.
	now := n.o.Now()
	n.handoverMu.Lock()
	rec := n.handovers[req.Handover]
	switch {
	case rec == nil || rec.phase == phaseExpired:
		// Ended, or gone (a tombstone the prune removed is gone too): the
		// read of step 1 may predate a promotion that ended meanwhile.
		n.handoverMu.Unlock()
		n.refuseConfirm(w, r, req, http.StatusConflict, codeHandoverExpired, "no handover with this id is prepared on this node")
		return
	case rec.phase == phaseClaimed || rec.phase == phaseCommitted:
		done := rec.done
		n.handoverMu.Unlock()
		if n.o.confirmWaits != nil {
			n.o.confirmWaits()
		}
		select {
		case <-done:
		case <-r.Context().Done():
			return // the caller hung up
		}
		n.answerOutcome(w, r, rec, caller, req)
		return
	case now.After(rec.expires):
		const msg = "the handover was not confirmed in time"
		n.endHandoverLocked(rec, now, handoverOutcome{status: http.StatusConflict, code: codeHandoverExpired, msg: msg})
		n.handoverMu.Unlock()
		n.refuseConfirm(w, r, req, http.StatusConflict, codeHandoverExpired, msg)
		return
	}
	rec.phase = phaseClaimed
	n.handoverMu.Unlock()
	n.confirmClaimed(w, r, rec, caller, req)
}

// answerOutcome answers a confirm that waited for another's claim of rec:
// that claim's outcome, for a confirm of the same handover by its writer at
// its position. Every 409 goes through refuseConfirm.
func (n *Node) answerOutcome(w http.ResponseWriter, r *http.Request, rec *handoverRecord, caller NodeEntry, req ConfirmRequest) {
	out := rec.out // done is closed: out is set and stays
	switch {
	case out.unknown:
		n.refuseConfirm(w, r, req, http.StatusConflict, codeHandoverExpired, "the handover ended: this node's promotion failed, and its state shows no commit")
	case out.status == http.StatusConflict:
		n.refuseConfirm(w, r, req, out.status, out.code, out.msg)
	case out.status != 0:
		n.refuse(w, r, out.status, out.code, out.msg)
	case caller.ID != rec.from || req.Epoch != rec.epoch:
		n.refuseConfirm(w, r, req, http.StatusConflict, codeWrongEpoch, "the confirm is not the prepared writer's at its epoch")
	case req.Seq != rec.seq:
		n.refuseConfirm(w, r, req, http.StatusConflict, codeMoved, "the confirm names another position than the prepared one")
	default:
		answerHandover(w, ConfirmAnswer{State: out.state})
	}
}

// refuseConfirm answers a confirm this node does not take (no record, an
// expired tombstone, a claim that ended unknown, any 409 of the checks)
// from a state read taken now. The confirm's first read is not enough: it
// may predate a promotion that ended in between, unknown whether it
// committed. That read answers:
//   - 503 while the state cannot be read;
//   - the commit, if the state holds it;
//   - 409 SUPERSEDED carrying the state, when its epoch is past the
//     confirm's: this node took over and the cluster moved on since (a
//     later switchover, a restore), or it follows an epoch another node
//     took (a promotion it adopted). Neither is "never committed", which
//     would let the writer carry on at its epoch: the writer offers the
//     state instead;
//   - else the refusal given (status, code, msg), which says nothing was
//     committed: a read at the confirm's epoch taken after a promotion
//     returned proves it never landed, since the state's rename is atomic.
//     The writer still weighs it against a poll round before it carries
//     on.
func (n *Node) refuseConfirm(w http.ResponseWriter, r *http.Request, req ConfirmRequest, status int, code, msg string) {
	cur, err := n.store.Current()
	switch {
	case err != nil:
		n.refuse(w, r, http.StatusServiceUnavailable, "STATE_UNAVAILABLE", "the cluster state cannot be read")
	case n.committedFrom(cur, req.Epoch, req.Seq):
		n.answerCommitted(w, cur)
	case cur.Epoch > req.Epoch:
		n.answerSuperseded(w, r, req, cur)
	default:
		n.refuse(w, r, status, code, msg)
	}
}

// answerSuperseded answers a confirm of an epoch this node's state st is
// past: 409 SUPERSEDED, carrying st.
func (n *Node) answerSuperseded(w http.ResponseWriter, r *http.Request, req ConfirmRequest, st State) {
	writer := nodeName(st, st.Writer)
	n.o.Logger.Info(fmt.Sprintf("cluster: a confirm of epoch %d is answered with this node's state of epoch %d, naming %s: the cluster moved past it",
		req.Epoch, st.Epoch, writer))
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(refusalDrain))
	w.Header().Set("Connection", "close")
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusConflict)
	json.NewEncoder(w).Encode(SupersededAnswer{Error: codeSuperseded, State: st,
		Message: fmt.Sprintf("this node's state is past epoch %d: it is at epoch %d, naming %s", req.Epoch, st.Epoch, writer)})
}

// answerCommitted answers a confirm with st, the commit it names, read from
// the file. Memory then follows (a write that failed after its rename never
// told it), and the role check ends this node unless a confirm is still
// answering, so that the process starts again as the writer. A node that
// opened as a follower took over: it drains until it ends (a promotion
// whose end was unknown lifted the drain, and this starts it again).
func (n *Node) answerCommitted(w http.ResponseWriter, st State) {
	n.setCur(st)
	if n.follower {
		n.handoverMu.Lock()
		n.tookOver = n.namedWriter()
		n.targetDrainLocked(n.o.Now())
		n.handoverMu.Unlock()
	}
	answerHandover(w, ConfirmAnswer{State: st})
	go n.checkRole()
}

// endHandoverLocked makes rec an expired tombstone with the outcome out.
// Callers hold handoverMu.
func (n *Node) endHandoverLocked(rec *handoverRecord, now time.Time, out handoverOutcome) {
	rec.phase, rec.out, rec.expires = phaseExpired, out, now.Add(handoverTTL)
	closeOnce(rec.done)
	n.targetDrainLocked(now)
	n.armHandoverPruneLocked()
}

// targetDrainLocked sets the target's drain from what runs here: on while
// the writer's notice holds, a prepare catches up, a record is prepared and
// not past its expiry, one is claimed, or this node took over; off once
// none of them holds. As it turns on, it notes whether /serve answered 200
// until then, which is what the end waits for; while it stays on, that and
// its start stay. Callers hold handoverMu.
func (n *Node) targetDrainLocked(now time.Time) {
	on := n.preparing || n.tookOver || n.noticeLiveLocked(now) || n.liveHandoverLocked(now)
	if on && !n.draining.Load() {
		n.drainAt, n.drainReal = now, time.Now()
		n.drainWaits = n.servesVisitors(n.InRotation())
	}
	n.draining.Store(on)
}

// learnedWriter raises the drain of a follower the state just named the
// writer (setCur), with served, whether /serve answered 200 until then: a
// promotion drains like a switchover's target, so the node ends no sooner
// than drainLead after /serve left 200, and at once when it did not
// answer 200. A drain that runs already, a handover's, keeps its start and
// what it waits for. It takes handoverMu alone: setCur may run under the
// node lock, which no holder of handoverMu takes. A newer state that named
// another writer before it took handoverMu took it back already
// (lostWriter).
func (n *Node) learnedWriter(served bool) {
	n.handoverMu.Lock()
	defer n.handoverMu.Unlock()
	if !n.namedWriter() {
		return
	}
	if !n.draining.Load() {
		n.drainAt, n.drainReal = n.o.Now(), time.Now()
		n.drainWaits = served
		n.draining.Store(true)
	}
	n.tookOver = true
}

// lostWriter ends what learnedWriter, or a handover's commit, began on a
// follower: a newer state names another writer before this node ended
// (setCur), so it took over no longer. Its drain is set again from what
// still runs here (targetDrainLocked), and /serve answers as a
// follower's again once nothing else holds it, without a restart. It
// takes handoverMu alone, as learnedWriter does.
func (n *Node) lostWriter() {
	n.handoverMu.Lock()
	defer n.handoverMu.Unlock()
	if n.tookOver && !n.namedWriter() {
		n.tookOver = false
		n.targetDrainLocked(n.o.Now())
	}
}

// namedWriter reports whether the state in memory names this node the
// writer. Whoever sets or clears tookOver reads it under handoverMu, after
// its own state reached memory, so the last of them to take the lock sees
// the newest state: a takeover is never left standing by a state that
// named another writer meanwhile.
func (n *Node) namedWriter() bool {
	st := n.cur.Load()
	return st != nil && st.Writer == n.id.NodeID
}

// drainWaitsNow reports whether /serve answered 200 as the running drain
// began (drainWaits): only then has the distributor something to drain.
func (n *Node) drainWaitsNow() bool {
	n.handoverMu.Lock()
	defer n.handoverMu.Unlock()
	return n.drainWaits
}

// noticeLiveLocked reports whether the writer's notice holds: it came, and
// handoverTTL has not passed since. Callers hold handoverMu.
func (n *Node) noticeLiveLocked(now time.Time) bool {
	return !n.noticeUntil.IsZero() && !now.After(n.noticeUntil)
}

// drainDefersEnd reports whether the target's drain still holds this node
// back from its end: /serve answered 200 as the drain began, and drainLead
// has not passed since by both clocks. Then it arms the timer that checks
// the role again once it has.
func (n *Node) drainDefersEnd() bool {
	n.handoverMu.Lock()
	defer n.handoverMu.Unlock()
	if !n.draining.Load() || !n.drainWaits {
		return false
	}
	left := n.switchDrainLead() - max(n.o.Now().Sub(n.drainAt), time.Since(n.drainReal))
	if left <= 0 {
		return false
	}
	if n.drainTimer == nil {
		n.drainTimer = time.AfterFunc(left, func() {
			n.handoverMu.Lock()
			n.drainTimer = nil
			n.handoverMu.Unlock()
			n.checkRole()
		})
	}
	return true
}

// closeOnce closes ch unless it is closed.
func closeOnce(ch chan struct{}) {
	select {
	case <-ch:
	default:
		close(ch)
	}
}

// confirmClaimed runs a claimed confirm: its checks on rec, then the
// promotion. A refusal ends the handover (an expired tombstone); a commit
// is a committed tombstone, then the hold at committed, the answer, flushed,
// and the role check that ends this node, so that the process starts again
// as the writer.
func (n *Node) confirmClaimed(w http.ResponseWriter, r *http.Request, rec *handoverRecord, caller NodeEntry, req ConfirmRequest) {
	end := func(out handoverOutcome) {
		n.handoverMu.Lock()
		n.endHandoverLocked(rec, n.o.Now(), out)
		n.handoverMu.Unlock()
		if out.status == http.StatusConflict {
			n.refuseConfirm(w, r, req, out.status, out.code, out.msg)
			return
		}
		n.refuse(w, r, out.status, out.code, out.msg)
	}
	refuse := func(status int, code, msg string) {
		end(handoverOutcome{status: status, code: code, msg: msg})
	}
	cur, err := n.store.Current()
	if err != nil {
		// Nothing was promoted: the handover ends here.
		refuse(http.StatusServiceUnavailable, "STATE_UNAVAILABLE", "the cluster state cannot be read")
		return
	}
	// 3. The prepared writer, at its epoch, which this node still follows;
	// the frozen revision, and this node's position exactly at (E, N).
	if caller.ID != rec.from || req.Epoch != rec.epoch || cur.Epoch != rec.epoch || cur.Writer != rec.from {
		refuse(http.StatusConflict, codeWrongEpoch, "the confirm is not the prepared writer's, or this node no longer follows it at that epoch")
		return
	}
	at := journal.Position{Epoch: rec.epoch, Seq: rec.seq}
	var p repl.Progress
	if n.replica != nil {
		p = n.replica.Progress()
	}
	if req.Seq != rec.seq || cur.Revision != rec.rev || n.replica == nil || p.Applied != at || len(p.Pending) > 0 {
		refuse(http.StatusConflict, codeMoved, "this node's applied position or cluster state is no longer the writer's at "+at.String())
		return
	}
	// 4. The promotion, from W's frozen state this node holds. Until this
	// confirm has answered, a role check (the poll loop's, after each
	// round) leaves the node running: the hold at committed must last as
	// long as the file says. The count is taken under roleMu BEFORE the
	// promotion, so a role check that sees the promoted state also sees
	// the count (checkRole). 5. Once it has answered, on every path, the
	// confirm checks the role itself, so that the node ends and the process
	// starts again as the writer; the cluster listener's drain completes
	// the answer.
	n.roleMu.Lock()
	n.handoverAnswering++
	n.roleMu.Unlock()
	defer func() {
		n.roleMu.Lock()
		n.handoverAnswering--
		n.roleMu.Unlock()
		go n.checkRole()
	}()
	// The state checked here, which the promotion must still find under
	// the node lock: a state adopted meanwhile (another node's promotion,
	// the writer's restore) is never promoted from.
	checked := StateMark{Epoch: rec.epoch, Writer: rec.from, Revision: rec.rev}
	promote := func() (State, error) {
		return n.store.Promote(n.id.NodeID, PromoteOptions{From: at, Kind: KindSwitchover, Serve: req.Serve, Checked: checked})
	}
	var st State
	if n.o.promote != nil {
		st, err = n.o.promote(promote)
	} else {
		st, err = promote()
	}
	if errors.Is(err, ErrStateMoved) {
		// Refused under the node lock before anything was written: the
		// state moved since the checks above. A refusal, answered from the
		// state as it is now.
		n.o.Logger.Warn("cluster: the handover from " + rec.fromName + " is refused: this node's cluster state moved before it could promote itself")
		refuse(http.StatusConflict, codeMoved, "this node's cluster state moved before it could promote itself; nothing was promoted")
		return
	}
	if err != nil {
		n.o.Logger.Error("cluster: the promotion of a handover failed", "from", rec.fromName, "error", err)
		again, rerr := n.store.Current()
		if rerr != nil || !n.committedFrom(again, rec.epoch, rec.seq) {
			// Not committed (a read at E after the promotion returned proves
			// it: the rename is atomic), or, with the state unreadable,
			// unknown whether. Either way the handover ends with a 5xx, an
			// expired tombstone a prepare is not busy with; an unknown end
			// is marked. A confirm that meets the tombstone in step 2,
			// perhaps with a step-1 read from before this promotion,
			// answers from a state read taken after it met it (refuseConfirm),
			// and so does one that waited on this claim when the end is
			// unknown; a waiter of a known end answers its 500. That read
			// answers the commit if the state holds it, 503 while the state
			// cannot be read, and 409 only at E. So no confirm answers 409
			// from a read older than the tombstone, and none refuses a
			// handover that did commit.
			out := handoverOutcome{status: http.StatusInternalServerError, code: codeInternal,
				msg: "this node could not promote itself; the handover ended"}
			if rerr != nil {
				out.msg, out.unknown = "this node could not promote itself, and cannot tell whether it did", true
			}
			end(out)
			return
		}
		// The state was written after all, but perhaps never reached
		// memory (a write that failed after its rename): take the state
		// just read, so the deferred role check ends this node at once.
		st = again
		n.setCur(again)
	}
	n.handoverMu.Lock()
	rec.phase, rec.out, rec.expires = phaseCommitted, handoverOutcome{state: st}, n.o.Now().Add(handoverTTL)
	closeOnce(rec.done)
	n.tookOver = n.namedWriter()
	n.targetDrainLocked(n.o.Now())
	n.armHandoverPruneLocked()
	n.handoverMu.Unlock()
	n.o.Logger.Info("cluster: handover from " + rec.fromName + ": this node is the writer of epoch " + strconv.FormatUint(st.Epoch, 10))
	n.hold("committed")
	answerHandover(w, ConfirmAnswer{State: st})
}

// armHandoverPruneLocked makes sure the prune timer runs: it removes what
// time ends and arms itself again for the next. Callers hold handoverMu.
func (n *Node) armHandoverPruneLocked() {
	if n.handoverTimer == nil {
		n.handoverTimer = time.AfterFunc(handoverTTL+handoverPruneSlack, n.pruneHandovers)
	}
}

// pruneHandovers is the prune timer: it removes every prepared record past
// its expiry and every tombstone at its end, never a claimed record, ends a
// notice past its time, and arms itself again for the earliest of what is
// left that time ends.
func (n *Node) pruneHandovers() {
	n.handoverMu.Lock()
	defer n.handoverMu.Unlock()
	if n.handoverTimer != nil {
		n.handoverTimer.Stop()
		n.handoverTimer = nil
	}
	now := n.o.Now()
	var next time.Time
	for id, rec := range n.handovers {
		switch {
		case rec.phase == phaseClaimed:
		case now.After(rec.expires):
			delete(n.handovers, id)
		case next.IsZero() || rec.expires.Before(next):
			next = rec.expires
		}
	}
	if !n.noticeUntil.IsZero() {
		switch {
		case now.After(n.noticeUntil):
			n.noticeUntil = time.Time{}
		case next.IsZero() || n.noticeUntil.Before(next):
			next = n.noticeUntil
		}
	}
	if !next.IsZero() {
		n.handoverTimer = time.AfterFunc(next.Sub(now)+handoverPruneSlack, n.pruneHandovers)
	}
	n.targetDrainLocked(now)
}
