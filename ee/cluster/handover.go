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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/ee/cluster/wire"
	"github.com/ittrail/sitebin.io/internal/ids"
)

// The writer's side of a planned switchover.
// The writer W hands the cluster to a promotable follower T: it holds new
// writes (AdmitWrite), stops its projects, waits for what it admitted,
// takes the CLI lock, freezes every store at (E, N), and asks T to prepare
// there (handover_target.go). T's confirm makes it the writer of E + 1; W
// adopts that state, waits until T answers ready, passes the writes it
// held on to T, and ends, so that its process starts again as a follower.
// Before the confirm, any failure thaws W and changes nothing; once the
// confirm is sent, only T's explicit refusal does, and an outcome W cannot
// learn leaves it frozen until T answers or the operator resumes it.

// HandoverHooks are what the provider does to the rest of the process.
type HandoverHooks struct {
	Pause   func(ctx context.Context) error // stop the projects; an error aborts before anything froze
	Freeze  func()                          // every store of the process refuses writes; the core's through its barrier; running pushes cancelled
	Thaw    func()                          // undoes Freeze (abort only)
	Unpause func()                          // projects start again (abort only)
}

// SetHandoverHooks sets the hooks a switchover runs. A hook left nil does
// nothing. Until it is called once, every switch is refused (switchStarting),
// the request file's too: the watcher starts in Boot, and a switch run
// before the provider set its hooks would pause no project and freeze no
// store. Hooks set with every field nil open the gate all the same: that
// provider has nothing to pause or freeze.
func (n *Node) SetHandoverHooks(h HandoverHooks) {
	n.sw.mu.Lock()
	n.sw.hooks = h
	n.sw.hooksSet = true
	n.sw.mu.Unlock()
}

// switchStarting is the refusal of a switch asked before SetHandoverHooks.
const switchStarting = "this node is still starting; try again in a moment"

// SwitchOptions: Serve puts the target in rotation as it becomes the
// writer; Force switches although no other node would stay in rotation.
type SwitchOptions struct{ Serve, Force bool }

// HandoverStep is one step a switchover reached, at the node's clock.
type HandoverStep struct {
	Step string    `json:"step"`
	At   time.Time `json:"at"`
	Note string    `json:"note,omitempty"`
}

// HandoverStatus is this node's switchover as it stands: its id, the
// target's node id, the step, the outcome ("", done, aborted or unknown)
// and why, T's handover id once prepared, E, N and the frozen revision once
// frozen, the steps so far, and how long writes were held. It is JSON with
// snake_case names; Pause is pause_ms.
type HandoverStatus struct {
	ID, Target, Step, Outcome, Message string
	Handover                           string
	Epoch, Seq, Revision               uint64
	Started                            time.Time
	Steps                              []HandoverStep
	Pause                              time.Duration
}

// handoverStatusJSON is HandoverStatus on the wire.
type handoverStatusJSON struct {
	ID       string         `json:"id,omitempty"`
	Target   string         `json:"target,omitempty"`
	Step     string         `json:"step,omitempty"`
	Outcome  string         `json:"outcome,omitempty"`
	Message  string         `json:"message,omitempty"`
	Handover string         `json:"handover,omitempty"`
	Epoch    uint64         `json:"epoch,omitempty"`
	Seq      uint64         `json:"seq,omitempty"`
	Revision uint64         `json:"revision,omitempty"`
	Started  time.Time      `json:"started,omitzero"`
	Steps    []HandoverStep `json:"steps,omitempty"`
	PauseMS  int64          `json:"pause_ms,omitempty"`
}

// MarshalJSON writes s with snake_case names and Pause as pause_ms.
func (s HandoverStatus) MarshalJSON() ([]byte, error) {
	return json.Marshal(handoverStatusJSON{ID: s.ID, Target: s.Target, Step: s.Step, Outcome: s.Outcome,
		Message: s.Message, Handover: s.Handover, Epoch: s.Epoch, Seq: s.Seq, Revision: s.Revision,
		Started: s.Started, Steps: s.Steps, PauseMS: s.Pause.Milliseconds()})
}

// UnmarshalJSON reads what MarshalJSON writes.
func (s *HandoverStatus) UnmarshalJSON(b []byte) error {
	var w handoverStatusJSON
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	*s = HandoverStatus{ID: w.ID, Target: w.Target, Step: w.Step, Outcome: w.Outcome, Message: w.Message,
		Handover: w.Handover, Epoch: w.Epoch, Seq: w.Seq, Revision: w.Revision, Started: w.Started,
		Steps: w.Steps, Pause: time.Duration(w.PauseMS) * time.Millisecond}
	return nil
}

// SwitchResult is SwitchResultFile's shape: the switch the request
// named, whether it is done, why not, the step it reached, the new epoch
// once done (and only then: an abort, a refusal and a step on the way carry
// none), and how long writes were held.
type SwitchResult struct {
	ID      string `json:"id"`
	OK      bool   `json:"ok"`
	Message string `json:"message,omitempty"`
	Step    string `json:"step"`
	Epoch   uint64 `json:"epoch,omitempty"`
	PauseMS int64  `json:"pause_ms,omitempty"`
}

var (
	ErrSwitchRefused = errors.New("cluster: the switch was refused")
	ErrSwitchAborted = errors.New("cluster: the switch was aborted")
	ErrSwitchUnknown = errors.New("cluster: the switch's outcome is unknown")
	// ErrSwitchNeedsForce is the one refusal that force overrides: every
	// other check passed, but while this node and the target restart no
	// other member would serve visitors. It is an ErrSwitchRefused too.
	ErrSwitchNeedsForce = errors.New("cluster: the switch needs force: no other node would serve visitors")
)

// ReportFresh is how recent a member's report must be to count: a switch
// refuses a target whose report is older, and an older report of another
// member is no evidence of what it reaches.
const ReportFresh = 30 * time.Second

const (
	// holdMax bounds how long AdmitWrite holds one request.
	holdMax = 15 * time.Second
	// drainLead: the freeze comes at least this long after holding, so a
	// distributor has seen /serve answer 404 (serveStatus).
	drainLead = 5 * time.Second
	// drainMax bounds the wait for the admitted requests, and for the CLI
	// lock.
	drainMax = 10 * time.Second
	// readyMax bounds the wait for the target to answer ready.
	readyMax = 60 * time.Second
	// unknownWait: how long the confirm is resent before the outcome is
	// unknown.
	unknownWait = 60 * time.Second
	// switchWatchEvery is how often the writer looks for a switch request.
	switchWatchEvery = time.Second
	// resultCollect bounds the wait at done for the CLI to collect its
	// result.
	resultCollect = 5 * time.Second
	// requestMaxAge: an older switch request is dropped.
	requestMaxAge = 10 * time.Minute

	// handoverCallMax bounds the prepare and each confirm: the target's
	// catch-up may take handoverPrepareMax.
	handoverCallMax = handoverPrepareMax + 10*time.Second
	// noticeMax bounds the notice to the target, which the switch never
	// waits for.
	noticeMax = 2 * time.Second
	// switchTick is how often a step that waits looks again.
	switchTick = 50 * time.Millisecond
	// confirmResend and unknownResend: the shortest gap between two
	// confirms, before and after the outcome turned unknown.
	confirmResend = time.Second
	unknownResend = 10 * time.Second
	// readyPoll is how often the target is polled for ready.
	readyPoll = 250 * time.Millisecond
	// resumeCheckEvery is how often the confirm looks for a resume.
	resumeCheckEvery = time.Second
)

// unknownMessage is the line an unknown outcome logs, with the target's name.
func unknownMessage(target string) string {
	return "cluster: the switchover to " + target + " may have finished; this node refuses writes until " +
		target + " answers, or until you run sitebin cluster resume on it"
}

// handoverMarker is HandoverFile's content: the switch, its target's node
// id and the step, written durably before each step's action, with E, N,
// the frozen revision and T's handover id once known. A writer start reads
// it: from confirming on, the target alone decides, and the confirm
// it records is resent.
type handoverMarker struct {
	ID       string    `json:"id"`
	Target   string    `json:"target"`
	Step     string    `json:"step"`
	Epoch    uint64    `json:"epoch,omitempty"`
	Seq      uint64    `json:"seq,omitempty"`
	Revision uint64    `json:"revision,omitempty"`
	Handover string    `json:"handover,omitempty"`
	Serve    bool      `json:"serve,omitempty"`
	Started  time.Time `json:"started"`
}

// handoverSteps is the closed set of steps HandoverFile records, each with
// the side that decides when a writer starts on it: false, the node
// carries on as the writer; true, the target decides. Every step the
// switchover writes (swHolding, swEnter, swEnterAfterConfirm, swDone) is in
// it, and TestHandoverStepsAreClosed pins it: a new step joins it, with its
// side, before it is ever written.
var handoverSteps = map[string]bool{
	swHolding.String():    false,
	swPaused.String():     false,
	swFrozen.String():     false,
	swPreparing.String():  false,
	swPrepared.String():   false,
	swConfirming.String(): true,
	swConfirmed.String():  true,
	swUnknown.String():    true,
	swReady.String():      true,
	swDone.String():       true,
}

// handoverTargetDecides says which side decides when a writer starts and
// finds HandoverFile at step. Its consumer is the writer's start, whose
// rule covers the whole set, ready and done included.
//   - Before confirming (holding, paused, frozen, preparing, prepared) the
//     target has been asked to commit nothing: targetDecides is false, and
//     the node carries on as the writer with an abort's semantics (thaw,
//     unpause, the record removed).
//   - From confirming on (confirming, confirmed, unknown, ready, done) the
//     target may already be the writer of E + 1, while this node's disk can
//     still name it the writer of E (an Offer that failed after the
//     confirm): targetDecides is true, and only the target's answer or a
//     resume ends the hold.
//
// ok is false for a step outside the set (idle, aborted, anything else),
// which this build never writes: the caller must not carry on as the writer
// on it.
func handoverTargetDecides(step string) (targetDecides, ok bool) {
	targetDecides, ok = handoverSteps[step]
	return targetDecides, ok
}

// switchRefusal is a switch its checks refused: nothing ran, nothing
// changed. reason is what the operator reads; needsForce marks the refusal
// that force overrides (ErrSwitchNeedsForce).
type switchRefusal struct {
	reason     string
	needsForce bool
}

func (e *switchRefusal) Error() string { return ErrSwitchRefused.Error() + ": " + e.reason }
func (e *switchRefusal) Unwrap() error { return ErrSwitchRefused }
func (e *switchRefusal) Is(target error) bool {
	return e.needsForce && target == ErrSwitchNeedsForce
}

func refuseSwitch(format string, a ...any) error {
	return &switchRefusal{reason: fmt.Sprintf(format, a...)}
}

// notPromotableWhy is why a target that is not promotable is refused: the
// reasons it reported and, when each is changes it has still to apply
// (pendingReason) or what keeps it out of rotation, which never costs
// promotability, the hint to try again once writes calm down. The check
// runs before the switch pauses any write, so a stream of writes that
// keeps the target behind keeps it refused until the stream calms down.
func notPromotableWhy(reasons []string) string {
	why := strings.Join(reasons, "; ")
	if why == "" {
		return "no reason given"
	}
	pending := false
	for _, r := range reasons {
		switch {
		case pendingReason(r):
			pending = true
		case r == servingOff || r == edgeNotReady || r == switchoverOut:
		default:
			if slices.ContainsFunc(reasons, func(r string) bool { return strings.HasPrefix(r, replicaReason) }) {
				why += "; on that node, " + replicaWayOut
			}
			return why
		}
	}
	if pending {
		why += "; try again once writes calm down"
	}
	return why
}

// unitOfSite finds the site units a follower's reasons name.
var unitOfSite = regexp.MustCompile(`site/[a-z0-9]+`)

// pastHeldSites is what the refusal of a switch adds when a site that the
// target's reasons name is one this node holds back (SetSiteReady): that lasts
// until the site is ready, which may need an operator, and no force changes it.
func (n *Node) pastHeldSites(reasons []string) string {
	if n.replWriter == nil {
		return ""
	}
	var held []string
	for _, r := range reasons {
		for _, unit := range unitOfSite.FindAllString(r, -1) {
			id := strings.TrimPrefix(unit, "site/")
			if ids.ValidID(id) && !slices.Contains(held, unit) && n.replWriter.HeldBack(id) {
				held = append(held, unit)
			}
		}
	}
	return heldSitesWay(held)
}

// heldSitesWay is what an operator can do about the sites held back here. Their
// databases are not complete on this node, so another node may have the last
// good copy: what takes it from there is named last, for the case that no node
// has one, and with what it loses. Deleting the site takes it, too, and so
// does leaving container mode, which is refused for these sites. The target is
// not named as the node to promote: it may lack the site.
func heldSitesWay(held []string) string {
	if len(held) == 0 {
		return ""
	}
	return fmt.Sprintf("; this node holds %s back because the database is not known to be complete here, and --force does not change that: "+
		"wait for it, or do what `sitebin cluster status` on this node says ends it. "+
		"Only if it cannot be completed here, and another node still has it: "+
		"stop this node and run `sitebin cluster promote --accept-loss` on the node that has it. "+
		"Everything written here since that node's last copy is then lost, on every site. "+
		"Only if no node has it any more: `sitebin cluster replica forget <site>` on this node. "+
		"The site's project then starts without its data, and the other nodes then copy that", strings.Join(held, ", "))
}

// switchRun is one switchover, owned by its goroutine.
type switchRun struct {
	id          string
	target      NodeEntry
	o           SwitchOptions
	fromRequest bool
	hooks       HandoverHooks

	marker   handoverMarker
	s        State // the frozen state, read with the holding write
	e, seq   uint64
	handover string
	release  func() // the CLI lock, once held

	holdAt, holdReal time.Time // holding, by the node's clock and the process's
	readyAt          time.Time // ready, by the process's clock
	// resumeSaid: the log said that an operator's resume won the record
	// after T had answered (recordAfterConfirm).
	resumeSaid bool
}

// since reports whether d has passed since at (the node's clock) or real
// (the process's): every wait of a switchover ends by either.
func (n *Node) since(at, real time.Time, d time.Duration) bool {
	return n.o.Now().Sub(at) >= d || time.Since(real) >= d
}

// switchHoldMax and switchDrainLead are holdMax and drainLead, or the
// test's replacements (Options.testHoldMax, testDrainLead).
func (n *Node) switchHoldMax() time.Duration {
	if n.o.testHoldMax > 0 {
		return n.o.testHoldMax
	}
	return holdMax
}

func (n *Node) switchDrainLead() time.Duration {
	if n.o.testDrainLead > 0 {
		return n.o.testDrainLead
	}
	return drainLead
}

// HandoverStatus is this node's switchover as it stands, a copy; the zero
// value before any.
func (n *Node) HandoverStatus() HandoverStatus {
	n.sw.mu.Lock()
	defer n.sw.mu.Unlock()
	s := n.sw.status
	s.Steps = append([]HandoverStep(nil), s.Steps...)
	return s
}

// HandoverLeftAt reports whether a switchover's record (HandoverFile) is
// left in the data folder dataDir with no switch of this process behind it,
// as one a crash or a stopped node leaves. A switch writes its record
// durably before its status names it, so the record of a switch that just
// started is never taken for a left one. An error is not "no record".
func (n *Node) HandoverLeftAt(dataDir string) (bool, error) {
	return n.handoverLeft(func() (bool, error) { return HandoverRecorded(dataDir) })
}

// handoverLeft is HandoverLeftAt with the record read by recorded. The
// claims are read on both sides of it: a switch that runs at either read,
// or claims in between (it may have written its record and ended by the
// second read), is this process's.
func (n *Node) handoverLeft(recorded func() (bool, error)) (bool, error) {
	n.sw.mu.Lock()
	claimed, claims := n.sw.claimed, n.sw.claims
	n.sw.mu.Unlock()
	rec, err := recorded()
	if err != nil || !rec {
		return false, err
	}
	n.sw.mu.Lock()
	defer n.sw.mu.Unlock()
	return !claimed && !n.sw.claimed && n.sw.claims == claims, nil
}

// Switch hands the cluster to target (a member's name or id) and waits for
// the outcome, or for ctx: nil once done, ErrSwitchRefused (nothing ran),
// ErrSwitchAborted (thawed, nothing changed) or ErrSwitchUnknown (frozen
// until the target answers or the operator resumes). An ended ctx stops the
// wait only; the switchover goes on.
func (n *Node) Switch(ctx context.Context, target string, o SwitchOptions) (HandoverStatus, error) {
	id, err := n.startSwitch(ids.New(), target, o, false)
	if err != nil {
		// A refusal ran nothing: the status of an earlier switch is not its
		// answer.
		return HandoverStatus{}, err
	}
	for {
		n.sw.mu.Lock()
		s := n.sw.status
		changed := n.sw.changedLocked()
		n.sw.mu.Unlock()
		if s.ID == id && s.Outcome != "" {
			st := n.HandoverStatus()
			switch s.Outcome {
			case "done":
				return st, nil
			case "aborted":
				return st, fmt.Errorf("%w: %s", ErrSwitchAborted, s.Message)
			default:
				return st, fmt.Errorf("%w: %s", ErrSwitchUnknown, s.Message)
			}
		}
		select {
		case <-ctx.Done():
			return n.HandoverStatus(), ctx.Err()
		case <-changed:
		}
	}
}

// StartSwitch runs the checks of a switch to target synchronously and the
// rest in the background; it answers the switch's id.
func (n *Node) StartSwitch(target string, o SwitchOptions) (id string, err error) {
	return n.startSwitch(ids.New(), target, o, false)
}

// startSwitch runs the checks, then the switch on the node's run. A switch
// from the request file writes its every step to SwitchResultFile.
func (n *Node) startSwitch(id, target string, o SwitchOptions, fromRequest bool) (string, error) {
	r, err := n.beginSwitch(id, target, o, fromRequest)
	if err != nil {
		return "", err
	}
	if !n.spawn(func(ctx context.Context) { n.runSwitch(ctx, r) }) {
		n.sw.mu.Lock()
		n.sw.claimed = false
		n.sw.mu.Unlock()
		return "", refuseSwitch("this node is not running")
	}
	return id, nil
}

// beginSwitch claims the switchover and runs its checks (ErrSwitchRefused
// wrapping the reason; no hook ran and nothing changed).
func (n *Node) beginSwitch(id, target string, o SwitchOptions, fromRequest bool) (*switchRun, error) {
	n.sw.mu.Lock()
	switch {
	case n.sw.claimed:
		n.sw.mu.Unlock()
		return nil, refuseSwitch("a switchover is already running on this node")
	case !n.writerNow():
		n.sw.mu.Unlock()
		return nil, refuseSwitch("this node is not the writer")
	case n.stopping.Load():
		n.sw.mu.Unlock()
		return nil, refuseSwitch("this node was asked to stop")
	case !n.sw.hooksSet:
		n.sw.mu.Unlock()
		return nil, refuseSwitch(switchStarting)
	}
	n.sw.claimed = true
	n.sw.claims++
	hooks := n.sw.hooks
	n.sw.mu.Unlock()
	t, err := n.switchChecks(target, o)
	if err != nil {
		n.sw.mu.Lock()
		n.sw.claimed = false
		n.sw.mu.Unlock()
		return nil, err
	}
	return &switchRun{id: id, target: t, o: o, fromRequest: fromRequest, hooks: hooks}, nil
}

// switchChecks are a switch's checks: the target and its
// latest report as this node holds them.
func (n *Node) switchChecks(target string, o SwitchOptions) (NodeEntry, error) {
	switch running, err := n.store.handoverRunning(); {
	case err != nil:
		return NodeEntry{}, refuseSwitch("%v", err)
	case running:
		return NodeEntry{}, refuseSwitch("a switchover's record (%s) is left on this node", HandoverFile)
	}
	st, err := n.store.Current()
	if err != nil {
		return NodeEntry{}, refuseSwitch("the cluster state cannot be read: %v", err)
	}
	if st.Writer != n.id.NodeID {
		return NodeEntry{}, refuseSwitch("this node is not the writer")
	}
	t, ok := st.Find(target)
	switch {
	case !ok:
		return NodeEntry{}, refuseSwitch("no member is named %q", target)
	case t.ID == n.id.NodeID:
		return NodeEntry{}, refuseSwitch("%s is this node; name the member that takes over", t.Name)
	case t.Address == "":
		return NodeEntry{}, refuseSwitch("%s has no cluster address", t.Name)
	}
	reports := map[string]PeerStatus{}
	for _, p := range n.Reports() {
		reports[p.NodeID] = p
	}
	now := n.o.Now()
	rep, ok := reports[t.ID]
	switch {
	case !ok || rep.ReportedAt.IsZero():
		return NodeEntry{}, refuseSwitch("%s has not reported to this node yet", t.Name)
	case now.Sub(rep.ReportedAt) > ReportFresh:
		return NodeEntry{}, refuseSwitch("%s last reported %s ago; it must have reported within %s",
			t.Name, now.Sub(rep.ReportedAt).Round(time.Second), shortDuration(ReportFresh))
	case rep.Currency == nil:
		return NodeEntry{}, refuseSwitch("%s reported no currency", t.Name)
	case !rep.Currency.Promotable:
		return NodeEntry{}, refuseSwitch("%s is not promotable: %s%s", t.Name, notPromotableWhy(rep.Currency.Reasons), n.pastHeldSites(rep.Currency.Reasons))
	}
	switch cmp, ok := compareVersions(rep.Version, n.o.Version); {
	case !ok:
		return NodeEntry{}, refuseSwitch("%s runs version %q and this node %q; the versions cannot be compared", t.Name, rep.Version, n.o.Version)
	case cmp < 0:
		return NodeEntry{}, refuseSwitch("%s runs version %s, older than this node's %s", t.Name, rep.Version, n.o.Version)
	}
	fp := rep.Fingerprint
	if !validFingerprint(fp) {
		fp = nil
	}
	if len(fp) == 0 {
		return NodeEntry{}, refuseSwitch("%s reported no configuration", t.Name)
	}
	if d := n.Fingerprint().Differs(fp); len(d) > 0 {
		return NodeEntry{}, refuseSwitch("%s's configuration differs from this node's: %s", t.Name, strings.Join(d, ", "))
	}
	if n.failedLast(t.ID) {
		return NodeEntry{}, refuseSwitch("this node's last poll of %s failed: %s", t.Name, rep.LastError)
	}
	for _, p := range reports {
		// A report older than ReportFresh is no evidence: a member that is
		// down keeps its last view of T, and refusing on it would block
		// every switch while any member is down.
		if p.NodeID == t.ID || p.ReportedAt.IsZero() || now.Sub(p.ReportedAt) > ReportFresh {
			continue
		}
		for _, u := range p.Unreachable {
			if u != t.ID {
				continue
			}
			name := p.NodeID
			if e, ok := st.Node(p.NodeID); ok {
				name = e.Name
			}
			return NodeEntry{}, refuseSwitch("%s reports that it cannot reach %s", name, t.Name)
		}
	}
	if !o.Force && NoRotationLeftBySwitch(st, n.Currency(), reports, n.id.NodeID, t.ID) {
		return NodeEntry{}, &switchRefusal{
			reason:     fmt.Sprintf("while %s and %s restart, no other node serves visitors; pass --force", n.id.Name, t.Name),
			needsForce: true,
		}
	}
	return t, nil
}

// NoRotationLeft reports whether no member outside leaving is serving and in
// rotation by its latest report. The state's writer, which reports to
// nobody, is judged by self: only the writer asks, and self is its own
// Currency. A member without a report counts as out of rotation.
func NoRotationLeft(st State, self Currency, reports map[string]PeerStatus, leaving ...string) bool {
	return noneLeft(st, self, reports, leaving, func(c *Currency) bool { return c.InRotation })
}

// NoRotationLeftBySwitch is NoRotationLeft for a change of the writer. A
// member that still compares its copy with the writer is in rotation without
// being serving-current, and does not count: the new epoch takes it out until
// it has compared with the new writer, just as the two others start again.
func NoRotationLeftBySwitch(st State, self Currency, reports map[string]PeerStatus, leaving ...string) bool {
	return noneLeft(st, self, reports, leaving, func(c *Currency) bool { return c.InRotation && c.ServingCurrent })
}

func noneLeft(st State, self Currency, reports map[string]PeerStatus, leaving []string, serves func(*Currency) bool) bool {
	for _, e := range st.Nodes {
		if !e.Serving || containsString(leaving, e.ID) {
			continue
		}
		var c *Currency
		if p, ok := reports[e.ID]; ok && p.Currency != nil {
			c = p.Currency
		} else if e.ID == st.Writer {
			c = &self
		}
		if c != nil && serves(c) {
			return false
		}
	}
	return true
}

func containsString(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// runSwitch runs the steps of a switchover the checks passed, on the node's
// run. Each step is recorded in HandoverFile before its action and logged
// as "cluster: switchover to <T>: <step>".
func (n *Node) runSwitch(ctx context.Context, r *switchRun) {
	// 1. holding: HandoverFile written, and the frozen state S read, in one
	// hold of the node lock. From here on the state is frozen (Update
	// and the join refuse), AdmitWrite holds, T's own forwards are refused
	// (serveForward), /serve answers 404 while the serving switch is on,
	// and Writer is false.
	if err := n.swHolding(r); err != nil {
		n.swAbort(r, err.Error())
		return
	}
	// T leaves the rotation now too, so that its drain runs beside this
	// node's (swNotice).
	n.swNotice(r)
	// 2. paused: the projects stop. Pause stays BEFORE the drain:
	// the drain counts the requests the gate admitted, and authz's
	// admission ends before Caddy proxies to a container app, so the drain
	// does not cover an app's own answer. A stopped app gives none.
	if err := n.swEnter(r, swPaused, ""); err != nil {
		n.swAbort(r, err.Error())
		return
	}
	if r.hooks.Pause != nil {
		if err := r.hooks.Pause(ctx); err != nil {
			if ctx.Err() != nil {
				n.swStopped(r)
				return
			}
			n.swAbort(r, "the projects could not be paused: "+err.Error())
			return
		}
	}
	n.hold(swPaused.String())
	// 3. The drain: the admitted requests, for at most drainMax, and at
	// least drainLead since holding.
	if !n.swDrain(ctx, r) {
		n.swStopped(r)
		return
	}
	// 4. The CLI lock: no command writes on this node from here on. Then
	// the last drain of the CLI's notes, ungated.
	release, err := holdCLIExclusive(n.dir, drainMax)
	if err != nil {
		n.o.Logger.Warn("cluster: switchover to "+r.target.Name+": the CLI lock", "error", err)
		n.swAbort(r, "a sitebin command is still writing on this node; try the switch again once it is done")
		return
	}
	r.release = release
	if ctx.Err() != nil {
		n.swStopped(r)
		return
	}
	n.replWriter.DrainInbox()
	// 5. frozen: every store refuses writes, the last Caddy key store has
	// marked, the journal is sealed and flushed whole: N is its head.
	if err := n.swEnter(r, swFrozen, ""); err != nil {
		n.swAbort(r, err.Error())
		return
	}
	if err := n.swFreeze(r); err != nil {
		n.swAbort(r, err.Error())
		return
	}
	n.hold(swFrozen.String())
	if ctx.Err() != nil {
		n.swStopped(r)
		return
	}
	// 6. preparing → prepared.
	if err := n.swEnter(r, swPreparing, ""); err != nil {
		n.swAbort(r, err.Error())
		return
	}
	if err := n.swPrepare(ctx, r); err != nil {
		if ctx.Err() != nil {
			n.swStopped(r)
			return
		}
		n.swAbort(r, err.Error())
		return
	}
	if err := n.swEnter(r, swPrepared, ""); err != nil {
		n.swAbort(r, err.Error())
		return
	}
	n.hold(swPrepared.String())
	if ctx.Err() != nil {
		n.swStopped(r)
		return
	}
	// 7. confirming: from the durable record on, only T decides.
	if err := n.swEnter(r, swConfirming, ""); err != nil {
		n.swAbort(r, err.Error())
		return
	}
	st, ok := n.swConfirm(ctx, r)
	if !ok {
		return // aborted on T's refusal, resumed, or the node stopped
	}
	// 8. confirmed: this node adopts T's state of E + 1.
	if err := n.swEnterAfterConfirm(r, swConfirmed); err != nil {
		n.o.Logger.Error("cluster: switchover to "+r.target.Name+": the step cannot be recorded; the switchover goes on", "error", err)
	}
	if _, err := n.store.Offer(st, r.target.ID); err != nil {
		n.o.Logger.Error("cluster: switchover to "+r.target.Name+": the new writer's state cannot be written; it is held in memory", "error", err)
		n.setCur(st)
	}
	n.hold(swConfirmed.String())
	// 9. ready: T takes forwards. AdmitWrite then forwards.
	n.swReady(ctx, r)
	if ctx.Err() != nil {
		n.swStopped(r)
		return
	}
	// 10. done.
	n.swDone(ctx, r)
}

// swHolding is step 1, holding.
func (n *Node) swHolding(r *switchRun) error {
	now := n.o.Now()
	err := withNodeLock(n.dir, func() error {
		st, err := n.store.readMember()
		if err != nil {
			return fmt.Errorf("the cluster state cannot be read: %w", err)
		}
		if st.Writer != n.id.NodeID {
			return errors.New("this node is no longer the writer")
		}
		if _, ok := st.Node(r.target.ID); !ok {
			return errors.New(r.target.Name + " is no longer a member")
		}
		switch running, err := n.store.handoverRunning(); {
		case err != nil:
			return err
		case running:
			return errors.New("a switchover's record is left on this node")
		}
		r.s, r.e = st, st.Epoch
		r.marker = handoverMarker{ID: r.id, Target: r.target.ID, Step: swHolding.String(), Epoch: st.Epoch,
			Revision: st.Revision, Serve: r.o.Serve, Started: now}
		if err := writeMarker(n.dir, HandoverFile, r.marker); err != nil {
			return fmt.Errorf("the switchover's record cannot be written: %w", err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	r.holdAt, r.holdReal = now, time.Now()
	n.sw.mu.Lock()
	n.sw.phase = swHolding
	n.sw.handing.Store(true)
	n.sw.reachedReady.Store(false)
	n.sw.status = HandoverStatus{ID: r.id, Target: r.target.ID, Step: swHolding.String(), Epoch: r.e,
		Revision: r.s.Revision, Started: now, Steps: []HandoverStep{{Step: swHolding.String(), At: now}}}
	// The requests admitted here at the turn: what the drain waits for, read
	// under the same mutex as the flip.
	inFlight := n.sw.admitted
	n.sw.notifyLocked()
	n.sw.mu.Unlock()
	n.swLogged(r, swHolding, "requests", inFlight)
	return nil
}

// swNotice tells T, beside the switch, that a handover to it begins: T's
// /serve answers 404 from then on, so a distributor drains T while it
// drains this node, and T, in rotation until then, has drained by the time
// it takes over. The switch never waits for it: a notice that fails, or is
// not answered within noticeMax, only leaves T to start its drain at the
// prepare, and a target that does not know the notice (404) is let be.
func (n *Node) swNotice(r *switchRun) {
	id, name, req := r.target.ID, r.target.Name, HandoverNotice{Epoch: r.e}
	n.spawn(func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, noticeMax)
		defer cancel()
		switch rep := n.callPeer(ctx, id, HandoverNoticePath, req); {
		case rep.err == nil && rep.status == http.StatusOK:
		case rep.err == nil && rep.status == http.StatusNotFound:
			n.o.Logger.Debug("cluster: switchover to " + name + ": it does not know the notice; it leaves the rotation at the prepare")
		default:
			n.o.Logger.Info("cluster: switchover to "+name+": the notice did not reach it; it leaves the rotation at the prepare", "answer", rep.describe())
		}
	})
}

// swEnter records step p in HandoverFile, durably, then makes it the phase.
func (n *Node) swEnter(r *switchRun, p swPhase, note string) error {
	r.marker.Step = p.String()
	r.marker.Seq, r.marker.Handover = r.seq, r.handover
	if err := withNodeLock(n.dir, func() error { return writeMarker(n.dir, HandoverFile, r.marker) }); err != nil {
		return fmt.Errorf("the switchover's record cannot be written: %w", err)
	}
	n.swSet(r, p, note)
	return nil
}

// swEnterAfterConfirm is swEnter once the confirm was sent: the phase
// changes whether the record could be written or not, since T decides
// (recordAfterConfirm).
func (n *Node) swEnterAfterConfirm(r *switchRun, p swPhase) error {
	r.marker.Step = p.String()
	err := n.recordAfterConfirm(r, p)
	n.swSet(r, p, "")
	return err
}

// recordAfterConfirm writes r's record at step p once the confirm was
// sent, unless an operator's resume won it: `sitebin cluster resume`
// removes HandoverFile and writes ResumeFile in one hold of the node lock
// (resumeSwitchover), and this write looks for that under the same lock,
// so it never puts back a record the resume removed. At unknown the run
// takes the resume at its next look (swResumed). Past T's answer
// (confirmed, ready, done) the resume and T's takeover are two outcomes of
// one switchover: the log says so once, at ERROR, and the run goes on. The
// restart sorts it out, as for any resume over a takeover: memory holds
// T's state of E + 1, so the node ends, and it starts again on the
// resume's E + 2 on disk; T follows that epoch and sets aside what it
// wrote as the writer.
func (n *Node) recordAfterConfirm(r *switchRun, p swPhase) error {
	won := false
	err := withNodeLock(n.dir, func() error {
		if resumed, err := resumeWon(n.dir); err != nil || resumed {
			won = resumed
			return err
		}
		return writeMarker(n.dir, HandoverFile, r.marker)
	})
	if won && p != swUnknown && !r.resumeSaid {
		r.resumeSaid = true
		n.o.Logger.Error(fmt.Sprintf("cluster: switchover to %s: %s answered that it took over as the writer of epoch %d, but sitebin cluster resume made this node the writer of epoch %d meanwhile; "+
			"the switchover's record is not written again. This node ends and starts again on the resume's epoch, and %s sets aside what it wrote as the writer once it follows",
			r.target.Name, r.target.Name, r.e+1, r.e+2, r.target.Name))
	}
	return err
}

// resumeWon reports whether an operator's resume took this node's
// switchover over: ResumeFile is there and HandoverFile is gone. Callers
// hold the node lock.
func resumeWon(dir string) (bool, error) {
	resume, err := fileExists(abs(dir, ResumeFile))
	if err != nil || !resume {
		return false, err
	}
	handover, err := fileExists(abs(dir, HandoverFile))
	if err != nil {
		return false, err
	}
	return !handover, nil
}

// swSet makes p the phase, notes the step in the status, logs it and, for a
// switch from the request file, writes it to SwitchResultFile.
func (n *Node) swSet(r *switchRun, p swPhase, note string) {
	now := n.o.Now()
	n.sw.mu.Lock()
	n.sw.phase = p
	s := &n.sw.status
	s.Step, s.Epoch, s.Seq, s.Handover = p.String(), r.e, r.seq, r.handover
	s.Steps = append(s.Steps, HandoverStep{Step: p.String(), At: now, Note: note})
	n.sw.notifyLocked()
	n.sw.mu.Unlock()
	n.swLogged(r, p)
}

// swLogged logs step p, with args, and writes it to SwitchResultFile for a
// switch from the request file.
func (n *Node) swLogged(r *switchRun, p swPhase, args ...any) {
	n.o.Logger.Info("cluster: switchover to "+r.target.Name+": "+p.String(), args...)
	n.swResult(r, SwitchResult{ID: r.id, Step: p.String()})
}

// swResult writes res to SwitchResultFile, under the node lock, for a switch
// from the request file.
func (n *Node) swResult(r *switchRun, res SwitchResult) {
	if !r.fromRequest {
		return
	}
	if err := withNodeLock(n.dir, func() error { return writeMarker(n.dir, SwitchResultFile, res) }); err != nil {
		n.o.Logger.Warn("cluster: the switch's result cannot be written", "error", err)
	}
}

// swOutcome sets the outcome and its message, and wakes Switch.
func (n *Node) swOutcome(outcome, msg string) {
	n.sw.mu.Lock()
	n.sw.status.Outcome, n.sw.status.Message = outcome, msg
	n.sw.notifyLocked()
	n.sw.mu.Unlock()
}

// swDrain is step 3: it waits until no admitted request is running, for at
// most drainMax, and until drainLead has passed since holding, by either
// clock. false: the node's run ended.
func (n *Node) swDrain(ctx context.Context, r *switchRun) bool {
	start, began := n.o.Now(), time.Now()
	tick := time.NewTicker(switchTick)
	defer tick.Stop()
	for {
		n.sw.mu.Lock()
		admitted := n.sw.admitted
		changed := n.sw.changedLocked()
		n.sw.mu.Unlock()
		if n.since(r.holdAt, r.holdReal, n.switchDrainLead()) {
			if admitted == 0 {
				return true
			}
			if n.since(start, began, drainMax) {
				n.o.Logger.Warn("cluster: switchover to "+r.target.Name+": requests still run after the drain; the freeze cuts them",
					"requests", admitted)
				return true
			}
		}
		select {
		case <-ctx.Done():
			return false
		case <-changed:
		case <-tick.C:
		}
	}
}

// swFreeze is step 5's action: Freeze, the Caddy key store quiesced, the
// journal sealed and flushed whole; N is its head, in this epoch.
func (n *Node) swFreeze(r *switchRun) error {
	if r.hooks.Freeze != nil {
		r.hooks.Freeze()
	}
	if n.certs != nil {
		n.certs.Quiesce()
	}
	n.journal.Seal()
	if err := n.journal.Flush(); err != nil {
		return fmt.Errorf("the journal cannot be flushed: %w", err)
	}
	head, err := n.journal.Head()
	if err != nil {
		return fmt.Errorf("the journal's head cannot be read: %w", err)
	}
	if head.Epoch != r.e {
		return fmt.Errorf("the journal is at epoch %d, the state at %d", head.Epoch, r.e)
	}
	r.seq = head.Seq
	n.replWriter.DropDigests()
	n.sw.mu.Lock()
	n.sw.status.Seq = r.seq
	n.sw.mu.Unlock()
	return nil
}

// peerReply is what a peer answered a switchover's call: the status, and
// the error's code and message or the body of a 200; err when no answer
// came. state is the state a confirm's 409 SUPERSEDED carries.
type peerReply struct {
	status    int
	code, msg string
	body      []byte
	state     *State
	err       error
}

// describe is the reply for the log.
func (p peerReply) describe() string {
	switch {
	case p.err != nil:
		return p.err.Error()
	case p.status == http.StatusOK:
		return "200 with an answer that is not the commit"
	}
	return strconv.Itoa(p.status) + " " + p.code + ": " + p.msg
}

// callPeer posts v as JSON to path on the member id, bounded by
// handoverCallMax, and reads the answer whole (at most maxPollResponse),
// a refusal too: a 409 SUPERSEDED carries a state as large as a poll's.
func (n *Node) callPeer(ctx context.Context, id, path string, v any) peerReply {
	b, err := json.Marshal(v)
	if err != nil {
		return peerReply{err: err}
	}
	ctx, cancel := context.WithTimeout(ctx, handoverCallMax)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, NodeURL(id, path), bytes.NewReader(b))
	if err != nil {
		return peerReply{err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := n.cli.Do(req)
	if err != nil {
		return peerReply{err: err}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPollResponse))
	if resp.StatusCode != http.StatusOK {
		return refusalReply(resp.StatusCode, body)
	}
	if err != nil {
		return peerReply{err: err}
	}
	return peerReply{status: http.StatusOK, body: body}
}

// refusalReply reads a peer's refusal as decodePeerError does: the
// cluster's error shape, or HTTP_<status> for a body that is not it; and
// the state a 409 SUPERSEDED carries.
func refusalReply(status int, body []byte) peerReply {
	var e SupersededAnswer
	if json.Unmarshal(body, &e) != nil || e.Error == "" {
		return peerReply{status: status, code: fmt.Sprintf("HTTP_%d", status), msg: http.StatusText(status)}
	}
	const most = 1 << 10
	rep := peerReply{status: status, code: wire.CleanText(e.Error, most), msg: wire.CleanText(e.Message, most)}
	if status == http.StatusConflict && e.Error == codeSuperseded && e.State.Epoch > 0 {
		rep.state = &e.State
	}
	return rep
}

// takeSuperseded offers the state a target's 409 SUPERSEDED carries (rep),
// as a poll's answer is offered: a state this node cannot take (one that
// drops it, one of another cluster, one not valid) is logged and left.
// false: the answer carried no state.
func (n *Node) takeSuperseded(id, name string, rep peerReply) bool {
	if rep.state == nil {
		return false
	}
	adopted, _, err := n.store.offer(*rep.state, id)
	switch {
	case err != nil:
		n.o.Logger.Warn("cluster: "+name+" answered the switchover's confirm with a newer state, which this node does not take",
			"epoch", rep.state.Epoch, "error", err)
	case adopted:
		n.o.Logger.Info("cluster state adopted", "epoch", rep.state.Epoch, "revision", rep.state.Revision, "from", name)
	}
	return true
}

// swPrepare is step 6's call: T prepares at (E, N) from W's frozen state S.
func (n *Node) swPrepare(ctx context.Context, r *switchRun) error {
	req := HandoverRequest{Epoch: r.e, Boot: n.journal.Boot(), Seq: r.seq, Version: n.o.Version,
		Fingerprint: n.Fingerprint(), State: r.s}
	rep := n.callPeer(ctx, r.target.ID, HandoverPath, req)
	switch {
	case rep.err != nil:
		return fmt.Errorf("the handover request to %s failed: %w", r.target.Name, rep.err)
	case rep.status != http.StatusOK:
		return fmt.Errorf("%s refused the handover: %s: %s", r.target.Name, rep.code, rep.msg)
	}
	var ans HandoverAnswer
	if json.Unmarshal(rep.body, &ans) != nil || !ids.ValidID(ans.Handover) {
		return fmt.Errorf("%s's answer to the handover request is not valid", r.target.Name)
	}
	r.handover = ans.Handover
	return nil
}

// swConfirm is step 7: the confirm is sent and kept open; it
// is sent again only once the open one failed, at least confirmResend
// after the last, and unknownResend apart once the outcome is unknown,
// which it is unknownWait after the first send by either clock. Only these
// answers decide:
//   - a 200 at E + 1 naming T: the switchover goes on;
//   - T's 409 SUPERSEDED: T's state is past E, and the answer carries it.
//     This node offers it; once the state in memory no longer names this
//     node, the switchover ends without a thaw (swAbort), and the role
//     check demotes it. A state that still names it (an operator's resume)
//     leaves it frozen;
//   - T's explicit refusal (409 HANDOVER_EXPIRED, WRONG_EPOCH or MOVED:
//     nothing committed), weighed as a writer start weighs it: the
//     switchover is undone and the node thaws only once one poll round
//     after the refusal found T at E, with nothing higher or split
//     (roundResult.foundAt). A round that adopted a state naming another
//     writer ends it without a thaw. Any other round leaves it frozen, and
//     the confirm goes on;
//   - a resume by the operator ends the run.
//
// It answers the new state, and false when it did not get one (aborted,
// resumed, or the node's run ended).
func (n *Node) swConfirm(ctx context.Context, r *switchRun) (State, bool) {
	req := ConfirmRequest{Handover: r.handover, Epoch: r.e, Seq: r.seq, Serve: r.o.Serve}
	replies := make(chan peerReply, 1)
	inFlight := false
	var lastSend, lastResume time.Time
	send := func() {
		inFlight, lastSend = true, time.Now()
		go func() { replies <- n.callPeer(ctx, r.target.ID, HandoverConfirmPath, req) }()
	}
	first, firstReal := n.o.Now(), time.Now()
	unknown := false
	// refusalSaid, supersededSaid: the log said once that an answer left
	// this node frozen.
	refusalSaid, supersededSaid := false, false
	tick := time.NewTicker(switchTick)
	defer tick.Stop()
	send()
	for {
		select {
		case <-ctx.Done():
			n.swStopped(r)
			return State{}, false
		case rep := <-replies:
			inFlight = false
			var ans ConfirmAnswer
			switch {
			case rep.err == nil && rep.status == http.StatusOK && json.Unmarshal(rep.body, &ans) == nil &&
				ans.State.Epoch == r.e+1 && ans.State.Writer == r.target.ID:
				if unknown {
					n.o.Logger.Info("cluster: switchover to " + r.target.Name + ": " + r.target.Name + " answered the confirm; the outcome is known")
					n.swOutcome("", "")
				}
				return ans.State, true
			case rep.err == nil && rep.status == http.StatusConflict && rep.code == codeSuperseded && n.takeSuperseded(r.target.ID, r.target.Name, rep):
				if !n.writerNow() {
					n.swAbort(r, fmt.Sprintf("%s answered the confirm with its state of epoch %d, naming %s: the cluster moved past this switchover",
						r.target.Name, rep.state.Epoch, nodeName(*rep.state, rep.state.Writer)))
					return State{}, false
				}
				if !supersededSaid {
					supersededSaid = true
					n.o.Logger.Warn(fmt.Sprintf("cluster: switchover to %s: %s answered the confirm with its state of epoch %d, but this node still names itself the writer; it stays frozen and asks again",
						r.target.Name, r.target.Name, rep.state.Epoch))
				}
			case rep.err == nil && rep.status == http.StatusConflict &&
				(rep.code == codeHandoverExpired || rep.code == codeWrongEpoch || rep.code == codeMoved):
				res, err := n.pollRound(ctx)
				if ctx.Err() != nil {
					n.swStopped(r)
					return State{}, false
				}
				removed := errors.Is(err, ErrLeft) || errors.Is(err, ErrNotMember)
				if !n.writerNow() || !removed && res.foundAt(r.target.ID, r.e) {
					n.swAbort(r, fmt.Sprintf("%s refused the confirm: %s: %s", r.target.Name, rep.code, rep.msg))
					return State{}, false
				}
				if !refusalSaid {
					refusalSaid = true
					n.o.Logger.Warn(fmt.Sprintf("cluster: switchover to %s: %s refused the confirm (%s), but the round after it did not find %s at epoch %d with nothing higher or split; this node stays frozen and asks again",
						r.target.Name, r.target.Name, rep.code, r.target.Name, r.e))
				}
			default:
				n.o.Logger.Warn("cluster: switchover to "+r.target.Name+": the confirm got no answer that decides; it is sent again",
					"answer", rep.describe())
			}
		case <-tick.C:
		}
		if time.Since(lastResume) >= resumeCheckEvery {
			lastResume = time.Now()
			if n.swResumed(r) {
				return State{}, false
			}
		}
		if !unknown && n.since(first, firstReal, unknownWait) {
			unknown = true
			n.swUnknown(r)
		}
		gap := confirmResend
		if unknown {
			gap = unknownResend
		}
		if !inFlight && time.Since(lastSend) >= gap {
			send()
		}
	}
}

// swUnknown makes the outcome unknown: the node stays frozen, held
// requests are refused after holdMax, and the confirm goes on. HandoverFile
// says unknown, which a writer start treats as confirming.
func (n *Node) swUnknown(r *switchRun) {
	if err := n.swEnterAfterConfirm(r, swUnknown); err != nil {
		n.o.Logger.Error("cluster: switchover to "+r.target.Name+": the step cannot be recorded", "error", err)
	}
	msg := unknownMessage(r.target.Name)
	n.o.Logger.Error(msg)
	n.mailUnknown(r)
	n.swOutcome("unknown", msg)
	n.swResult(r, SwitchResult{ID: r.id, Step: swUnknown.String(), Message: msg})
}

// swResumed reports whether the operator resumed this node: `sitebin
// cluster resume` wrote the epoch E + 2 naming it, from (E, N), removed
// HandoverFile and wrote ResumeFile. It then takes ResumeFile and ends the
// node's run, so that the process starts again as the writer of E + 2: the
// running node is frozen, and the state names it, so checkRole would not
// end it. The end wraps ErrRoleChanged: only the restart policy starts the
// process again, as after any role change, and the core logs it at WARN.
func (n *Node) swResumed(r *switchRun) bool {
	resume, err := fileExists(abs(n.dir, ResumeFile))
	if err != nil {
		return false
	}
	handover, err := fileExists(abs(n.dir, HandoverFile))
	if err != nil {
		return false
	}
	resumed := resume && !handover
	if !resumed {
		st, err := n.store.Current()
		if err != nil || st.Writer != n.id.NodeID || st.Epoch != r.e+2 || len(st.History) == 0 {
			return false
		}
		last := st.History[len(st.History)-1]
		if last.Kind != KindResume || last.FromEpoch != r.e || last.FromSeq != r.seq {
			return false
		}
	}
	if _, err := takeMarker(n.dir, ResumeFile); err != nil {
		n.o.Logger.Warn("cluster: the resume marker cannot be removed", "error", err)
	}
	r.releaseLock()
	const msg = "this node resumes as the writer"
	n.o.Logger.Warn("cluster: switchover to " + r.target.Name + ": resumed; " + msg)
	n.swOutcome("unknown", msg)
	n.swResult(r, SwitchResult{ID: r.id, Step: swUnknown.String(), Message: msg})
	n.end(&roleChange{msg: msg})
	return true
}

// swReady is step 9: T is polled until it answers at E + 1, naming itself,
// and ready, for at most readyMax by either clock. Then AdmitWrite forwards.
// When readyMax runs out the switchover goes on to done anyway: the
// held requests get the 503, and nothing thaws.
func (n *Node) swReady(ctx context.Context, r *switchRun) {
	start, began := n.o.Now(), time.Now()
	for {
		if n.targetReady(ctx, r) {
			r.readyAt = time.Now()
			n.sw.reachedReady.Store(true)
			if err := n.swEnterAfterConfirm(r, swReady); err != nil {
				n.o.Logger.Error("cluster: switchover to "+r.target.Name+": the step cannot be recorded", "error", err)
			}
			n.sw.mu.Lock()
			n.sw.status.Pause = r.readyAt.Sub(r.holdReal)
			n.sw.mu.Unlock()
			return
		}
		if n.since(start, began, readyMax) {
			n.o.Logger.Warn("cluster: switchover to " + r.target.Name + ": " + r.target.Name + " did not answer ready within " +
				shortDuration(readyMax) + "; this node ends without passing on the writes it held")
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(readyPoll):
		}
	}
}

// targetReady polls T once: its answer is at E + 1 or later, names T the
// writer, and says ready.
func (n *Node) targetReady(ctx context.Context, r *switchRun) bool {
	st, err := n.store.Current()
	if err != nil {
		return false
	}
	body, err := json.Marshal(n.pollRequest(st, n.Currency()))
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, n.o.PeerTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, NodeURL(r.target.ID, PollPath), bytes.NewReader(body))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := n.cli.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var pr PollResponse
	if json.NewDecoder(io.LimitReader(resp.Body, maxPollResponse)).Decode(&pr) != nil || pr.Protocol != Protocol {
		return false
	}
	return pr.State.Epoch >= r.e+1 && pr.State.Writer == r.target.ID && pr.Ready
}

// swDone is step 10: this node's folder holds everything up to (E, N)
// (WriteApplied), the result is written and, for a switch from the request
// file, collected by the CLI for up to resultCollect; then the role
// check demotes and ends the node. Until then the phase stays where it was,
// so the role check waits. HandoverFile stays for the follower start.
func (n *Node) swDone(ctx context.Context, r *switchRun) {
	r.marker.Step = swDone.String()
	if err := n.recordAfterConfirm(r, swDone); err != nil {
		n.o.Logger.Error("cluster: switchover to "+r.target.Name+": the step cannot be recorded", "error", err)
	}
	if err := repl.WriteApplied(n.dir, journal.Position{Epoch: r.e, Seq: r.seq}); err != nil {
		n.o.Logger.Error("cluster: switchover to "+r.target.Name+": the handover position cannot be recorded; this node resets when it follows", "error", err)
	}
	pause := time.Since(r.holdReal)
	if !r.readyAt.IsZero() {
		pause = r.readyAt.Sub(r.holdReal)
	}
	now := n.o.Now()
	n.sw.mu.Lock()
	s := &n.sw.status
	s.Step, s.Outcome, s.Message, s.Pause = swDone.String(), "done", "", pause
	s.Steps = append(s.Steps, HandoverStep{Step: swDone.String(), At: now})
	n.sw.notifyLocked()
	n.sw.mu.Unlock()
	n.o.Logger.Info("cluster: switchover to " + r.target.Name + ": done; " + r.target.Name + " is the writer of epoch " +
		strconv.FormatUint(r.e+1, 10) + "; writes paused for " + pause.Round(time.Millisecond).String())
	n.swResult(r, SwitchResult{ID: r.id, OK: true, Step: swDone.String(), Epoch: r.e + 1, PauseMS: max(pause.Milliseconds(), 1)})
	if r.fromRequest {
		start, began := n.o.Now(), time.Now()
		for !n.since(start, began, resultCollect) && ctx.Err() == nil {
			if has, err := fileExists(abs(n.dir, SwitchResultFile)); err == nil && !has {
				break
			}
			time.Sleep(switchTick)
		}
	}
	r.releaseLock()
	n.sw.mu.Lock()
	n.sw.phase = swDone
	n.sw.notifyLocked()
	n.sw.mu.Unlock()
	n.checkRole()
}

// releaseLock releases the CLI lock once.
func (r *switchRun) releaseLock() {
	if r.release != nil {
		r.release()
		r.release = nil
	}
}

// swAbort undoes a switchover that did not commit: before the confirm, or
// on T's explicit refusal after it. Every undo runs whatever the step:
// Unseal, Thaw, the CLI lock, Unpause, HandoverFile; then /serve and
// AdmitWrite are back, and a switch may run again. The epoch and the state
// are unchanged.
//
// On a node the state in memory no longer names the writer (an operator
// promoted another member while the outcome was unknown, and the poll
// adopted its epoch) there is nothing to carry on: the journal stays
// sealed, the store frozen and the projects paused, and checkRole demotes
// the node. Thawing first would start the projects on a node that is no
// longer the writer until onDemote stopped them again.
func (n *Node) swAbort(r *switchRun, msg string) {
	demote := !n.writerNow()
	if !demote {
		if n.journal != nil {
			n.journal.Unseal()
		}
		if r.hooks.Thaw != nil {
			r.hooks.Thaw()
		}
	}
	r.releaseLock()
	if !demote && r.hooks.Unpause != nil {
		r.hooks.Unpause()
	}
	if err := withNodeLock(n.dir, func() error {
		_, err := takeMarker(n.dir, HandoverFile)
		return err
	}); err != nil {
		n.o.Logger.Error("cluster: switchover to "+r.target.Name+": its record cannot be removed; the cluster state stays frozen until "+HandoverFile+" is gone", "error", err)
	}
	now := n.o.Now()
	n.sw.mu.Lock()
	n.sw.phase = swAborted
	n.sw.handing.Store(false)
	n.sw.reachedReady.Store(false)
	n.sw.claimed = false
	s := &n.sw.status
	s.Step, s.Outcome, s.Message = swAborted.String(), "aborted", msg
	s.Steps = append(s.Steps, HandoverStep{Step: swAborted.String(), At: now, Note: msg})
	n.sw.notifyLocked()
	n.sw.mu.Unlock()
	n.o.Logger.Warn("cluster: switchover to " + r.target.Name + ": aborted: " + msg)
	if demote {
		n.o.Logger.Warn("cluster: switchover to " + r.target.Name + ": this node is no longer the writer; it stays frozen and ends")
	}
	n.swResult(r, SwitchResult{ID: r.id, Step: swAborted.String(), Message: msg})
	n.checkRole()
}

// swStopped ends a switchover whose node's run ended. Nothing is undone:
// the process stops, and its next start reads HandoverFile (before
// confirming: the start restarts the projects; from confirming on: the
// target decides). Only the CLI lock is released, and an outcome that
// was not known says so.
func (n *Node) swStopped(r *switchRun) {
	r.releaseLock()
	const msg = "the node stopped during the switchover"
	n.sw.mu.Lock()
	if n.sw.status.ID == r.id && n.sw.status.Outcome == "" {
		if n.sw.phase >= swConfirming && n.sw.phase != swAborted {
			n.sw.status.Outcome = "unknown"
		} else {
			n.sw.status.Outcome = "aborted"
		}
		n.sw.status.Message = msg
		n.sw.notifyLocked()
	}
	n.sw.mu.Unlock()
}
