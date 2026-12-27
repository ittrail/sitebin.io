//go:build ee

package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/store"
)

// A node whose state names it the writer asks the cluster before it writes:
// it may have been away while another node was promoted, and
// a writer that wrote on would split the cluster. Only a fresh promotion
// and a cluster of one skip the question.

const (
	// pendingRetry is how often a waiting writer start asks again.
	pendingRetry = 2 * time.Second
	// pendingContainersAfter is how long a writer start waits before its
	// node's containers are removed (OnPending): an app that kept
	// running here could write what a new writer never sees.
	pendingContainersAfter = 30 * time.Second
	// pendingLogEvery is how often a waiting writer says so.
	pendingLogEvery = time.Minute
	// resumeSlack is how much older than the wait a resume marker may be:
	// a file system keeps times to a second or two.
	resumeSlack = 2 * time.Second
)

// startOutcome is how a writer start ended.
type startOutcome int

const (
	startStopped  startOutcome = iota // the context ended: nothing starts
	startWriter                       // this node is the writer
	startFollower                     // the state now names another writer
	// startRefused: the switchover's target refused the confirm. The start
	// check weighs it against its next round.
	startRefused
)

// writerStart is the writer per the state: the start check, a
// switchover's end, the steps before the role (the restore bump,
// an interrupted switchover). It answers the node Boot goes on with, which
// is another Open of the folder when the node now follows, and nil with no
// error when the context ended.
func (n *Node) writerStart(ctx context.Context, reopen func() (*Node, error)) (*Node, error) {
	st, err := n.store.Current()
	if err != nil {
		return nil, err
	}
	var mk handoverMarker
	hasMk, err := readMarker(n.dir, HandoverFile, &mk)
	if err != nil {
		return nil, recordUnreadable(err)
	}
	var sw *handoverMarker
	if hasMk {
		targetDecides, ok := handoverTargetDecides(mk.Step)
		if !ok {
			return nil, fmt.Errorf("cluster: the switchover record names the step %q, which this release never writes; the node does not start", mk.Step)
		}
		if targetDecides {
			sw = &mk
		}
	}
	var pm promotedMarker
	hasPm, err := readMarker(n.dir, PromotedFile, &pm)
	if err != nil {
		n.o.Logger.Warn("cluster: the promotion marker cannot be read; the node asks the cluster before it starts as the writer", "error", err)
	}
	fresh := hasPm && err == nil && pm.Epoch == st.Epoch
	refusedBy := ""
	// A switchover's record always asks; otherwise a cluster of one and a
	// fresh promotion start at once.
	if sw != nil || len(st.Nodes) > 1 && !fresh {
		out, by, err := n.startCheck(ctx, st, sw)
		if err != nil || out == startStopped {
			return nil, err
		}
		if out == startFollower {
			n.cli.CloseIdleConnections() // this node is dropped for the new Open
			return reopen()
		}
		refusedBy = by
	}
	// The state as it is on disk now, before anything opens: another
	// process may have moved it while this node waited (a resume takes
	// E + 2), and the journal opens at the epoch in memory. A state that
	// cannot be read stops the start: what memory holds may be older.
	if n.o.startChecked != nil {
		n.o.startChecked()
	}
	onDisk, err := n.store.Current()
	if err != nil {
		return nil, fmt.Errorf("cluster: the cluster state %s cannot be read before this node starts as the writer: %w; it does not start", StateFile, err)
	}
	n.setCur(onDisk)
	// Before the first write of the new role, and before a follower asks: a
	// writer whose sites are missing would hand on that they are deleted.
	if err := store.CheckSites(n.dir); err != nil {
		return nil, fmt.Errorf("cluster: this node does not start as the writer: %w", err)
	}
	if err := n.takeWriterRole(refusedBy); err != nil {
		return nil, err
	}
	return n, nil
}

// recordUnreadable is the start's error for a switchover record it cannot
// read, with what the operator does.
func recordUnreadable(err error) error {
	return fmt.Errorf("cluster: the switchover record %s cannot be read: %w; the node does not start. "+
		"Find out with sitebin cluster status on the other members whether another node took over, then remove the file and start it again",
		HandoverFile, err)
}

// confirmReply is a resent confirm's answer.
type confirmReply struct{ peerReply }

// startEvidence is what a start check knows besides its latest round: what
// the polls it was sent while it waited said.
type startEvidence struct {
	last roundResult // the latest round's counts
	// splitHeard: a member at this epoch named another writer in a poll it
	// sent; higherHeard: one at a higher epoch polled this node. Either
	// keeps this node from starting as the writer on its own for the rest
	// of the wait.
	splitHeard, higherHeard bool
	// badWriterHeard: a poll named a writer that is no node id (said once).
	badWriterHeard bool
}

// clear reports whether nothing the check knows speaks against this node
// being the writer of its epoch: no split and no higher state it could not
// take in the latest round, and no poll that named either.
func (ev *startEvidence) clear() bool {
	return ev.last.Split == 0 && ev.last.blocked == 0 && !ev.splitHeard && !ev.higherHeard
}

// startCheck asks the cluster until this node may start as the writer of
// st, or follows, and waits meanwhile (pending.go):
//   - a round that took a higher state that names another writer: it
//     follows;
//   - with sw (a switchover's record from confirming on) only the
//     target decides. Its confirm, resent while none is in flight,
//     answered 200 with E + 1 naming it makes this node follow. Its
//     explicit refusal (nothing committed) makes this node the writer, and
//     by names the target, only once the round after it found the target at
//     E and nothing higher or split anywhere: a target the cluster has
//     since moved past refuses too, and must not make a second writer. No
//     other answer decides;
//   - without sw: a round that reached a member, none of them naming
//     another writer at this epoch or holding a higher state this node
//     cannot take, makes this node the writer. So does a poll a member
//     sent at this epoch naming this node the writer: a member without an
//     address is never polled, and is heard only so;
//   - a poll a member sent at a higher epoch: this node no longer starts
//     as the writer on its own (a round that reaches a member at that
//     epoch takes its state and follows);
//   - a resume the operator wrote after the wait began makes it the
//     writer, whatever the cluster answers.
func (n *Node) startCheck(ctx context.Context, st State, sw *handoverMarker) (out startOutcome, by string, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	n.starting.Store(true)
	defer n.starting.Store(false)
	target := ""
	if sw != nil {
		target = sw.Target
		if e, ok := st.Node(sw.Target); ok {
			target = e.Name
		}
	}
	replies := make(chan confirmReply, 1)
	inFlight := false
	resend := func() {
		if sw == nil || inFlight {
			return
		}
		inFlight = true
		req := ConfirmRequest{Handover: sw.Handover, Epoch: sw.Epoch, Seq: sw.Seq, Serve: sw.Serve}
		go func() { replies <- confirmReply{n.callPeer(ctx, sw.Target, HandoverConfirmPath, req)} }()
	}
	var w *pendingWait
	defer func() {
		if w != nil {
			if lerr := w.leave(); lerr != nil && err == nil {
				out, err = startStopped, lerr
			}
		}
	}()
	var ev startEvidence
	// refused: the target refused the confirm, and the next round weighs
	// it; refusalSaid: the log said once that a round did not take one.
	refused, refusalSaid := false, false
	// answer handles a confirm's reply: startFollower to follow,
	// startStopped to go on.
	answer := func(rep confirmReply) (startOutcome, error) {
		inFlight = false
		out, err := n.confirmAnswered(sw, target, rep.peerReply)
		if out == startRefused {
			refused = true
			return startStopped, err
		}
		return out, err
	}
	for {
		resend()
		weigh := refused
		refused = false
		res, rerr := n.pollRound(ctx)
		if ctx.Err() != nil {
			return startStopped, "", nil
		}
		if errors.Is(rerr, ErrLeft) || errors.Is(rerr, ErrNotMember) {
			return startStopped, "", rerr
		}
		if follows, err := n.followsAnother(); err != nil {
			return startStopped, "", err
		} else if follows {
			return startFollower, "", nil
		}
		ev.last = res
		if weigh {
			if res.foundAt(sw.Target, sw.Epoch) && ev.clear() {
				return startWriter, target, nil
			}
			if !refusalSaid {
				refusalSaid = true
				n.o.Logger.Info(fmt.Sprintf("cluster: %s refused the switchover's confirm, but the round after it did not find %s at epoch %d with nothing higher or split; this node waits",
					target, target, sw.Epoch))
			}
		}
		if sw == nil && res.Reached > 0 && ev.clear() {
			return startWriter, "", nil
		}
		// A confirm answered during the round: a commit decides now, a
		// refusal is weighed by the next round.
		select {
		case rep := <-replies:
			if out, err := answer(rep); err != nil || out != startStopped {
				return out, "", err
			}
		default:
		}
		if why := pendingWhy(st, target, &ev); w == nil {
			w = n.enterPending(ctx, st, target, why)
		} else {
			w.setWhy(why)
		}
		timer := time.NewTimer(pendingRetry)
	wait:
		for {
			select {
			case <-ctx.Done():
				timer.Stop()
				return startStopped, "", nil
			case rep := <-replies:
				if out, err := answer(rep); err != nil || out != startStopped {
					timer.Stop()
					return out, "", err
				}
			case <-w.heard.ready:
				if out, err := n.heardFrom(sw, w.heard.take(), &ev); err != nil || out != startStopped {
					timer.Stop()
					return out, "", err
				}
			case <-timer.C:
				break wait
			}
		}
		if w.tick() {
			// resumed: the state is read again, and a resume that bumped
			// it names this node
			if follows, err := n.followsAnother(); err != nil {
				return startStopped, "", err
			} else if follows {
				return startFollower, "", nil
			}
			return startWriter, "", nil
		}
	}
}

// followsAnother reports whether the state on disk now names another
// writer: a round adopted it.
func (n *Node) followsAnother() (bool, error) {
	cur, err := n.store.Current()
	if err != nil {
		return false, err
	}
	return cur.Writer != n.id.NodeID, nil
}

// heardFrom counts the polls the pending listener was sent, each member's
// latest (heardPolls), as a round counts its answers (startCheck): every
// one is weighed before anything is decided. The request carries the
// member's epoch and the writer its state names (PollRequest.Writer),
// never its state:
//   - a higher epoch: no writer start on its own any more. Its state is not
//     in the request, and a member the state lists without an address
//     cannot be polled back (the client dials only listed addresses, and a
//     pending node records none); one with an address is polled by the
//     next round, which takes its state and follows;
//   - this epoch naming another writer: a split, which keeps this node
//     waiting;
//   - this epoch naming this node: a member reached, which makes it the
//     writer when nothing else speaks against it (without a switchover's
//     record only: there the target alone decides);
//   - a lower epoch, or a request that names no writer (an older node):
//     nothing;
//   - a writer that is no node id: nothing, said once with the value
//     quoted.
func (n *Node) heardFrom(sw *handoverMarker, polls []heardPoll, ev *startEvidence) (startOutcome, error) {
	if len(polls) == 0 {
		return startStopped, nil
	}
	st, err := n.store.Current()
	if err != nil {
		return startStopped, err
	}
	reached := ""
	for _, h := range polls {
		e, ok := st.Node(h.peer)
		if !ok {
			continue
		}
		req := h.req
		if req.Writer != "" && !ids.ValidID(req.Writer) {
			if !ev.badWriterHeard {
				ev.badWriterHeard = true
				n.o.Logger.Warn(fmt.Sprintf("cluster: %s polled this node naming a writer that is no node id, %s; the poll counts as nothing", e.Name, quoteBounded(req.Writer)))
			}
			continue
		}
		switch {
		case req.Epoch > st.Epoch:
			if !ev.higherHeard {
				ev.higherHeard = true
				n.o.Logger.Info(fmt.Sprintf("cluster: %s polled this node at epoch %d, past this node's %d; this node no longer starts as the writer on its own", e.Name, req.Epoch, st.Epoch))
			}
		case req.Epoch != st.Epoch || req.Writer == "":
		case req.Writer != st.Writer:
			if !ev.splitHeard {
				ev.splitHeard = true
				other := req.Writer
				if o, ok := st.Node(req.Writer); ok {
					other = o.Name
				}
				n.o.Logger.Warn(fmt.Sprintf("cluster: %s polled this node at epoch %d naming another writer, %s; this node waits", e.Name, req.Epoch, other))
			}
		case reached == "":
			reached = e.Name
		}
	}
	if reached != "" && sw == nil && ev.clear() {
		n.o.Logger.Info(fmt.Sprintf("cluster: %s polled this node at epoch %d naming it the writer; this node starts as the writer", reached, st.Epoch))
		return startWriter, nil
	}
	return startStopped, nil
}

// quoteBounded quotes s for a log line, cut to 64 bytes first.
func quoteBounded(s string) string {
	const most = 64
	if len(s) > most {
		return strconv.Quote(s[:most]) + "..."
	}
	return strconv.Quote(s)
}

// confirmAnswered decides on a resent confirm's answer rep: the
// commit is offered and makes this node follow, and so does the state a
// 409 SUPERSEDED carries (the target's state is past the switchover's
// epoch) once it names another writer; an explicit refusal (nothing
// committed) is startRefused, which the start check weighs against its
// next round; anything else (no answer, 500, 503, an answer that is not
// the commit, a SUPERSEDED state not taken) decides nothing (startStopped,
// no error).
func (n *Node) confirmAnswered(sw *handoverMarker, target string, rep peerReply) (startOutcome, error) {
	var ans ConfirmAnswer
	switch {
	case rep.err == nil && rep.status == http.StatusOK && json.Unmarshal(rep.body, &ans) == nil &&
		ans.State.Epoch == sw.Epoch+1 && ans.State.Writer == sw.Target:
		adopted, _, err := n.store.offer(ans.State, sw.Target)
		if err != nil {
			n.o.Logger.Warn("cluster: "+target+" answered the switchover's confirm, but its state is not taken; this node waits", "error", err)
			return startStopped, nil
		}
		if follows, err := n.followsAnother(); err != nil || follows {
			if adopted {
				n.o.Logger.Info("cluster: "+target+" took over in the switchover; this node starts as a follower", "epoch", ans.State.Epoch)
			}
			return startFollower, err
		}
		return startStopped, nil
	case rep.err == nil && rep.status == http.StatusConflict && rep.code == codeSuperseded && n.takeSuperseded(sw.Target, target, rep):
		follows, err := n.followsAnother()
		if err != nil || !follows {
			return startStopped, err
		}
		n.o.Logger.Info("cluster: "+target+" answered the switchover's confirm with a newer state; this node starts as a follower", "epoch", rep.state.Epoch)
		return startFollower, nil
	case rep.err == nil && rep.status == http.StatusConflict &&
		(rep.code == codeHandoverExpired || rep.code == codeWrongEpoch || rep.code == codeMoved):
		return startRefused, nil
	}
	n.o.Logger.Debug("cluster: the switchover's confirm got no answer that decides; it is sent again", "target", target, "answer", rep.describe())
	return startStopped, nil
}

// takeWriterRole is what a node does before it starts as the writer:
//   - a resume marker left is removed;
//   - an apply a follower left staged is finished, or the node does
//     not start;
//   - a restored data folder moves the cluster to a new epoch,
//     so that every follower takes this copy again; which databases the
//     node started before is forgotten;
//   - a switchover record left is ended: the projects start again and the
//     record goes (an abort's end), with refusedBy, when set, the target
//     whose refusal decided it.
//
// The promotion marker stays until Boot succeeded (consumePromotion): a
// start that fails after this is still a fresh promotion's.
func (n *Node) takeWriterRole(refusedBy string) error {
	log := n.o.Logger
	if took, err := takeMarker(n.dir, ResumeFile); err != nil {
		return fmt.Errorf("cluster: the resume marker cannot be removed: %w", err)
	} else if took {
		log.Info("cluster: a resume marker this start did not wait for is removed")
	}
	// A wait that ended with the process (a crash, a kill) left its marker.
	if _, err := takeMarker(n.dir, PendingFile); err != nil {
		return fmt.Errorf("cluster: the pending marker cannot be removed: %w", err)
	}
	if done, err := repl.ResumeStaged(n.dir, log); err != nil {
		return fmt.Errorf("cluster: a staged apply could not be finished before this node becomes the writer: %w; it does not start", err)
	} else if len(done) > 0 {
		log.Info(fmt.Sprintf("cluster: %d staged apply(s) finished before this node becomes the writer", len(done)))
	}
	restored, err := fileExists(abs(n.dir, RestoredFile))
	if err != nil {
		return err
	}
	if restored {
		n.trust.restored = true
		// What this node started is not what the backup brought. It is forgotten
		// first: the look for what is missing goes by it, and once the marker is
		// gone nobody would know.
		if err := dbreplica.ClearStarted(n.dir); err != nil {
			return fmt.Errorf("cluster: this data folder was restored from a backup, and which databases this node started before cannot be forgotten: %w; it does not start, because it would take a database the backup does not have for an empty one", err)
		}
		st, err := n.store.BumpEpoch(n.id.NodeID, KindRestore, n.o.Now())
		if err != nil {
			return fmt.Errorf("cluster: this data folder was restored from a backup, and the new epoch cannot be taken: %w; it does not start", err)
		}
		if _, err := takeMarker(n.dir, RestoredFile); err != nil {
			return fmt.Errorf("cluster: the restore marker cannot be removed: %w", err)
		}
		log.Warn(fmt.Sprintf("cluster: this data folder was restored from a backup; this node is the writer of epoch %d now, and every follower takes its copy again", st.Epoch))
	}
	var mk handoverMarker
	has, err := readMarker(n.dir, HandoverFile, &mk)
	if err != nil {
		return recordUnreadable(err)
	}
	if has {
		if err := MarkStartContainers(n.dir); err != nil {
			return fmt.Errorf("cluster: the container start marker cannot be written: %w", err)
		}
		if _, err := takeMarker(n.dir, HandoverFile); err != nil {
			return fmt.Errorf("cluster: the switchover record cannot be removed: %w", err)
		}
		attrs := []any{"step", mk.Step}
		if refusedBy != "" {
			attrs = append(attrs, "target", refusedBy, "why", refusedBy+" refused the confirm: nothing was committed")
		}
		log.Warn("cluster: a switchover was interrupted; this node carries on as the writer", attrs...)
	}
	return nil
}

// consumePromotion removes the promotion marker of a writer whose Boot
// succeeded.
func (n *Node) consumePromotion() {
	if _, err := takeMarker(n.dir, PromotedFile); err != nil {
		n.o.Logger.Warn("cluster: the promotion marker cannot be removed", "error", err)
	}
}

// followerStart is what a node does before it starts as a follower: the
// markers only a writer acts on are removed, and what this node wrote as
// the writer of an epoch the cluster did not keep is set aside,
// with Options.BeforeSetAside first. Then it goes over its database replicas
// (olderversion.go). That it started a database itself counts
// for the epoch it was the writer of only, so it is forgotten. formerWriter is
// set: the journal held an epoch, or something was set aside.
func (n *Node) followerStart(ctx context.Context, st State) error {
	log := n.o.Logger
	epochs, err := journal.Epochs(abs(n.dir, units.JournalDir))
	if err != nil {
		return fmt.Errorf("cluster: what this node wrote as the writer could not be set aside: %w; it does not start, so that nothing is overwritten", err)
	}
	for _, m := range []string{HandoverFile, ResumeFile, PendingFile, PromotedFile} {
		if _, err := takeMarker(n.dir, m); err != nil {
			return fmt.Errorf("cluster: the marker %s cannot be removed: %w", m, err)
		}
	}
	restored, err := takeMarker(n.dir, RestoredFile)
	if err != nil {
		return fmt.Errorf("cluster: the restore marker cannot be removed: %w", err)
	} else if restored {
		log.Warn("cluster: this data folder was restored from a backup, but this node is a follower: it takes the writer's copy, and the restore marker is removed")
	}
	var before func() error
	if n.o.BeforeSetAside != nil {
		before = func() error { return n.o.BeforeSetAside(ctx) }
	}
	// The set-aside removes the journal, which says what this node wrote.
	complete := !restored && handedOver(st, epochs)
	sums, err := setAside(n.dir, st, n.id.NodeID, n.o.Now(), log, before)
	if err != nil {
		return fmt.Errorf("cluster: what this node wrote as the writer could not be set aside: %w; it does not start, so that nothing is overwritten", err)
	}
	// Now nothing of this node's own runs, and nothing is copied yet.
	n.settleDatabases()
	// Before ClearStarted, which removes what this node noted as the writer of
	// the databases it may lack.
	if complete && n.o.AfterHandover != nil && !n.o.ContainersOff {
		n.afterHandover(ctx)
	}
	if err := dbreplica.ClearStarted(n.dir); err != nil {
		return fmt.Errorf("cluster: which databases this node started as the writer cannot be forgotten: %w; it does not start, because the next time it is the writer it would take an empty database for a complete one", err)
	}
	n.formerWriter = len(epochs) > 0 || len(sums) > 0
	return nil
}

// handedOver reports whether the last epoch this node wrote ended in a
// switchover, and no later one began with a promotion or a restore: then what
// the node has of its databases is complete, and the writer's history goes on
// from it.
func handedOver(st State, written []uint64) bool {
	var last uint64
	for _, e := range written {
		// Written in an epoch the state has not passed: how that one ended is
		// not known, and an older one decides nothing.
		if e >= st.Epoch {
			return false
		}
		last = max(last, e)
	}
	ended := false
	for _, h := range st.History {
		switch {
		case last == 0 || h.Epoch <= last:
		case !ended:
			if h.Kind != KindSwitchover || h.FromEpoch != last {
				return false
			}
			ended = true
		case h.Kind == KindPromote || h.Kind == KindRestore:
			return false
		}
	}
	return ended
}

// afterHandover runs Options.AfterHandover.
func (n *Node) afterHandover(ctx context.Context) {
	err := n.o.AfterHandover(ctx, n.DatabasesKnown)
	if err == nil {
		return
	}
	n.o.Logger.Warn("cluster: not every database this node ran as the writer is kept as a replica; those are copied again", "error", err)
	var held dbreplica.SiteErrors
	if errors.As(err, &held) {
		t := n.trust
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.left == nil {
			t.left = map[string]error{}
		}
		maps.Copy(t.left, held)
	}
}

// reportSetAside puts the set-asides this node holds into its report.
func (n *Node) reportSetAside() {
	list, names, err := listSetAside(n.dir, n.o.Logger)
	if err != nil {
		n.o.Logger.Warn("cluster: the set-asides cannot be listed", "error", err)
		return
	}
	n.SetSetAside(asideSummaries(list, names))
}
