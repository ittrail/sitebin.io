//go:build ee

package cluster

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

// A writer start that cannot decide waits: pending. Its marker tells the
// CLI and the status (RoleOf), and its listener answers the cluster's polls
// read-only, so that two waiting writers learn each other's epochs and the
// lower one follows, and a member the node cannot poll (one without an
// address) is still heard. Only a peer's answer, a poll the node is sent,
// or the operator's resume ends the wait; the operator is told every
// minute.

// pendingMarker is the content of PendingFile: since when, and why, the
// writer start waits (pendingWhy), for the CLI.
type pendingMarker struct {
	Since time.Time `json:"since"`
	Why   string    `json:"why,omitempty"`
}

// heardPoll is a poll the pending listener was sent: the member and its
// request.
type heardPoll struct {
	peer string
	req  PollRequest
}

// heardPolls keeps the latest poll each member sent the pending listener,
// until the wait takes them: a member's older poll is never weighed once a
// newer one came, however long the wait was busy (a round, OnPending).
type heardPolls struct {
	mu     sync.Mutex
	latest map[string]PollRequest
	// ready has a value while latest holds a poll the wait has not taken.
	ready chan struct{}
}

func newHeardPolls() *heardPolls {
	return &heardPolls{latest: map[string]PollRequest{}, ready: make(chan struct{}, 1)}
}

// put keeps req as peer's latest poll.
func (h *heardPolls) put(peer string, req PollRequest) {
	h.mu.Lock()
	h.latest[peer] = req
	h.mu.Unlock()
	select {
	case h.ready <- struct{}{}:
	default: // the wait is told already
	}
}

// take answers the latest poll of every member that sent one since the
// last take, by node id, and forgets them.
func (h *heardPolls) take() []heardPoll {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]heardPoll, 0, len(h.latest))
	for peer, req := range h.latest {
		out = append(out, heardPoll{peer, req})
	}
	clear(h.latest)
	slices.SortFunc(out, func(a, b heardPoll) int { return strings.Compare(a.peer, b.peer) })
	return out
}

// pendingWait is one writer start's wait.
type pendingWait struct {
	n      *Node
	ctx    context.Context
	epoch  uint64
	target string // the switchover's target, "" for the start check
	why    string // why it waits, in the marker (pendingWhy)
	since  time.Time
	// realSince is the wall clock at the start: a resume marker's time is
	// the file system's, never a test's clock.
	realSince time.Time
	lastLog   time.Time
	// marked: PendingFile is written. A failed write is tried again every
	// round, and said once (markWarned).
	marked, markWarned bool
	// leaveWarned: a resume found the marker that cannot be removed (said
	// once).
	leaveWarned bool
	// pendingDone: OnPending succeeded; pendingNext is when a failed one is
	// tried again.
	pendingDone bool
	pendingNext time.Time

	// heard holds the polls the listener was sent (pendingPoll).
	heard  *heardPolls
	cancel func()
	served chan struct{}
}

// enterPending starts the wait for a writer start of st: the marker, the
// read-only listener, the first line of the log.
func (n *Node) enterPending(ctx context.Context, st State, target, why string) *pendingWait {
	w := &pendingWait{n: n, ctx: ctx, epoch: st.Epoch, target: target, why: why, since: n.o.Now(), realSince: time.Now(),
		heard: newHeardPolls(), served: make(chan struct{})}
	w.mark()
	lctx, cancel := context.WithCancel(ctx)
	w.cancel = cancel
	go func() {
		defer close(w.served)
		n.servePending(lctx, w.heard.put)
	}()
	w.say()
	return w
}

// mark writes PendingFile, unless it is written. A failure is said once,
// at ERROR: until the marker is there the CLI takes this node for the
// writer.
func (w *pendingWait) mark() {
	if w.marked {
		return
	}
	if err := writeMarker(w.n.dir, PendingFile, pendingMarker{Since: w.since.UTC(), Why: w.why}); err != nil {
		if !w.markWarned {
			w.markWarned = true
			w.n.o.Logger.Error("cluster: the pending marker cannot be written; it is tried again every "+shortDuration(pendingRetry), "error", err)
		}
		return
	}
	w.marked = true
}

// setWhy records a new reason for the wait in its marker.
func (w *pendingWait) setWhy(why string) {
	if why == w.why {
		return
	}
	w.why = why
	if w.marked {
		w.marked = false
		w.mark()
	}
}

// pendingWhy says why a writer start of st waits, as the marker records
// it: the switchover's target that has not answered, a member naming
// another writer, a higher epoch this node cannot take, or nobody reached.
func pendingWhy(st State, target string, ev *startEvidence) string {
	switch {
	case target != "":
		return "it was handing over to " + target + ", which has not answered whether it took over"
	case ev.last.Split > 0 || ev.splitHeard:
		return fmt.Sprintf("a member names another writer of epoch %d", st.Epoch)
	case ev.last.blocked > 0 || ev.higherHeard:
		return fmt.Sprintf("a member holds an epoch higher than %d that this node cannot take", st.Epoch)
	}
	return "it reaches no other member"
}

// say logs the wait.
func (w *pendingWait) say() {
	w.lastLog = w.n.o.Now()
	if w.target != "" {
		w.n.o.Logger.Warn(fmt.Sprintf("cluster: this node was the writer of epoch %d and was handing over to %s, which has not answered whether it took over; it waits. Run sitebin cluster resume on it once you are sure %s did not take over",
			w.epoch, w.target, w.target))
		return
	}
	w.n.o.Logger.Warn(fmt.Sprintf("cluster: this node was the writer of epoch %d and reaches no other member; it waits. Run sitebin cluster resume on it once you are sure no other node was promoted", w.epoch))
}

// tick is one round of the wait: the marker if it is not written yet, the
// log line every minute, OnPending after pendingContainersAfter and
// again every minute until it succeeds, and the resume marker. A marker
// written after the wait began ends it (true); an older one is removed.
func (w *pendingWait) tick() bool {
	n := w.n
	w.mark()
	now := n.o.Now()
	if d := now.Sub(w.lastLog); d >= pendingLogEvery || d < 0 {
		w.say()
	}
	if !w.pendingDone && now.Sub(w.since) >= pendingContainersAfter && !now.Before(w.pendingNext) {
		if n.o.OnPending == nil {
			w.pendingDone = true
		} else if err := n.o.OnPending(w.ctx); err != nil {
			w.pendingNext = now.Add(pendingLogEvery)
			n.o.Logger.Error("cluster: this waiting writer's containers are not removed; it tries again in "+shortDuration(pendingLogEvery), "error", err)
		} else {
			w.pendingDone = true
		}
	}
	fi, err := os.Stat(abs(n.dir, ResumeFile))
	if err != nil {
		return false
	}
	if fi.ModTime().Before(w.realSince.Add(-resumeSlack)) {
		if _, err := takeMarker(n.dir, ResumeFile); err != nil {
			n.o.Logger.Warn("cluster: a resume marker older than this wait cannot be removed", "error", err)
		} else {
			n.o.Logger.Info("cluster: a resume marker older than this wait is removed; it resumes nothing")
		}
		return false
	}
	// The wait's marker goes first: the CLI reads a pending marker without
	// a resume marker as a node that waits on. While it stays, the
	// resume stays for the next round. One that was removed but whose
	// folder could not be synced is gone (takeMarker's (true, err)): the
	// resume goes on, as a wait without its marker is a writer to the gates.
	if took, err := w.takePending(); err != nil && !took {
		if !w.leaveWarned {
			w.leaveWarned = true
			n.o.Logger.Error("cluster: the pending marker cannot be removed, so the resume is not taken yet; it is tried again every "+shortDuration(pendingRetry), "error", err)
		}
		return false
	} else if err != nil {
		n.o.Logger.Warn("cluster: the pending marker is removed, but its folder cannot be synced; the resume goes on", "error", err)
	}
	if _, err := takeMarker(n.dir, ResumeFile); err != nil {
		n.o.Logger.Warn("cluster: the resume marker cannot be removed", "error", err)
	}
	n.o.Logger.Warn(fmt.Sprintf("cluster: resumed by the operator; this node starts as the writer, %s", w.waited()))
	return true
}

// takePending removes the wait's marker for a resume (takeMarker, or the
// test's replacement).
func (w *pendingWait) takePending() (bool, error) {
	if take := w.n.o.testTakePending; take != nil {
		return take(w.n.dir)
	}
	return takeMarker(w.n.dir, PendingFile)
}

// waited says how long the wait was.
func (w *pendingWait) waited() string {
	return "after waiting " + shortDuration(time.Since(w.realSince).Round(time.Second))
}

// leave ends the wait: the listener stops and drains, and the marker
// goes.
func (w *pendingWait) leave() error {
	w.cancel()
	<-w.served
	if _, err := takeMarker(w.n.dir, PendingFile); err != nil {
		return fmt.Errorf("cluster: the pending marker cannot be removed: %w", err)
	}
	return nil
}

// servePending serves the pending node's one route, the read-only poll, on
// the cluster listener until ctx ends, handing every poll it is sent to
// heard. A bind that fails is retried every pendingRetry: the wait does not
// depend on it.
func (n *Node) servePending(ctx context.Context, heard func(peer string, req PollRequest)) {
	mux := http.NewServeMux()
	mux.Handle("POST "+PollPath, n.pendingPoll(heard))
	h := n.withProtocolHeader(n.gate(mux))
	warned := false
	for {
		ln, err := net.Listen("tcp", n.cfg.Listen)
		if err == nil {
			err = n.serveWith(ctx, ln, h)
			if ctx.Err() != nil || err == nil {
				return
			}
		}
		if !warned {
			warned = true
			n.o.Logger.Error("cluster listener of the waiting writer cannot serve; it binds again", "address", n.cfg.Listen, "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pendingRetry):
		}
	}
}
