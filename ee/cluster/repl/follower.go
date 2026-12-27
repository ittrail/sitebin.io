//go:build ee

package repl

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/ee/cluster/wire"
	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/store"
)

// The follower's replicator. It pulls the writer's changes unit
// by unit and decides what this node writes. Its two absolute rules:
//
//   - Never looser than the writer, at any instant: a lock, a view password,
//     an expiry, the trust marker, a removed domain. A site's meta moves only
//     through the applier's strict and final steps, every meta it writes is
//     the strictest of what it read with the writer's newest meta as the last
//     "new" argument, and the writer's bytes are
//     written verbatim only when nothing moved while the files were fetched.
//   - Nothing is deleted or loosened on an error or an unknown. A local path
//     is removed only because a 200 manifest omits it; a failed request, an
//     unreadable writer meta, a unit either side could not list, or a
//     writer without its sites/ folder changes nothing, and the unit is
//     tried again.
//
// The loop: a long poll of the journal queues the changed units; three lanes
// apply them (fast: the bootstrap and serving units, and a site's tighten;
// site: sites; bulk: the rest); a full reconciliation compares every unit's
// digest at start, after a 410, a writer restart or an epoch change, and
// every Reconcile.

// Caller sends a request to the writer the node follows now. The request's
// path and query are a cluster path; the Caller supplies the rest.
type Caller interface {
	DoWriter(req *http.Request) (*http.Response, error)
}

// FollowerOptions configure a Follower; a zero field takes the default shown.
type FollowerOptions struct {
	DataDir string
	Deny    []string      // units.NodeLocal()
	Epoch   func() uint64 // the cluster state's epoch, as this node knows it
	// EpochStart answers where a switchover epoch began: the last position
	// of the epoch before it, when the epoch is a switchover's (the state's
	// history); ok false for any other epoch. Nil: never, so every
	// epoch change resets.
	EpochStart    func(epoch uint64) (journal.Position, bool)
	Caller        Caller
	ClusterID     string        // a cluster-id unit naming another id is refused
	CAFingerprint string        // a cluster-ca unit with another certificate is refused
	Reconcile     time.Duration // 10 min
	// NewCA, when set, says of another certificate in a cluster-ca unit whether the
	// cluster has replaced its CA with it.
	NewCA       func(*x509.Certificate) bool
	Now         func() time.Time
	Logger      *slog.Logger
	SiteWorkers int                           // 2
	BulkWorkers int                           // 1
	Between     func(unit, step string) error // tests only: passed to every Commit
	// SecretChanged, when set, is called after a round of the secret unit
	// that leaves this node's .secret other than LoadedSecret's:
	// the core read it at its start, so the node ends to start
	// again with the new one. LoadedSecret is the secret the process loaded;
	// ok is false before it loaded one (the initial sync). Without either,
	// nothing is compared.
	SecretChanged func()
	LoadedSecret  func() (secret []byte, ok bool)
	// ExcludeFolders names the root folders of a site's files this node does
	// not copy; asked at every apply and digest comparison, also for a site
	// that is not in container mode, where the answer does not count. An
	// error leaves the unit of a container site for a retry and changes
	// nothing. Nil: nothing is left out. It must be quick and must not wait
	// for the follower: it is asked under the site's mutex too, where it
	// keeps a lock or a password change of the site waiting.
	ExcludeFolders func(site string) ([]string, error)
	// SiteApplied is called after all of a site's files were applied once,
	// also when none differed. An apply that failed, one that had to leave a
	// file for the next round, one during which the writer changed (it applies
	// nothing), and one of a site that is gone call nothing.
	//
	// It runs outside every lock of the follower, so it may call it, in the
	// goroutine that made the copy: a lane's worker, or whoever waits in
	// CatchUp, ReconcileNow or SyncUnits; for several sites at once. So it
	// must return quickly: a slow one holds up the lane's other sites, a
	// switchover that waits for this node, and the stop.
	//
	// With it set, a container site's file that grew since the manifest is
	// taken as it is, not left for the next round.
	SiteApplied func(site string, c SiteCopy)
}

const (
	defaultReconcile = 10 * time.Minute
	minBackoff       = time.Second
	maxBackoff       = 60 * time.Second
	persistEvery     = time.Second
	// The bounds of what a follower reads of an answer.
	maxJournalAnswer = 64 << 20
	maxDigestsAnswer = 64 << 20
	maxSiteAnswer    = 4*maxMeta/3 + 1<<20
	// siteTimeout bounds a site read, which a site apply makes under the
	// site's meta mutex; callTimeout bounds every other JSON call.
	siteTimeout = 30 * time.Second
	callTimeout = 5 * time.Minute
	// fastSiteRead bounds a site read of the fast lane (a tighten, a
	// container's meta phase): the writer answers it under the site's lock,
	// which a streamed upload holds for as long as it streams, and the fast
	// lane never waits on one site. Past it the work goes back on
	// a timer of fastSiteRetry, as after a BUSY answer.
	fastSiteRead  = 2 * time.Second
	fastSiteRetry = time.Second
	// syncRetry is how soon SyncUnits tries a unit again.
	syncRetry = time.Second
	// busyRetry is how soon a tighten whose site was busy is tried again:
	// short, and never growing.
	busyRetry = 100 * time.Millisecond
	// defaultBusyWarn: a unit the writer has answered BUSY for this long
	// without a break is logged at WARN; a writer that keeps refusing
	// is a writer to look at.
	defaultBusyWarn = time.Minute
	// tightenRetry is how soon a tighten that failed for a transient cause
	// is tried again: fixed, as after a BUSY answer, for up to
	// defaultTightenRetryFor of failures without a break; the unit's
	// backoff after that.
	tightenRetry           = time.Second
	defaultTightenRetryFor = time.Minute
	// defaultRecheckPause is how long after a report of a site's copy a
	// Recheck of that site waits.
	defaultRecheckPause = 10 * time.Second
)

var (
	levelWarn  = slog.LevelWarn
	levelError = slog.LevelError
)

// The lanes.
const (
	laneFast = iota
	laneSite
	laneBulk
	laneCount
)

// item is one piece of work in a lane: a unit's apply, or a site's tighten.
type item struct {
	unit    string
	tighten bool
}

func (it item) key() string {
	if it.tighten {
		return "t:" + it.unit
	}
	return "a:" + it.unit
}

type lane struct {
	q      []item
	queued map[item]bool
	wake   chan struct{}
}

// siteState is shared by a site's tighten, meta phase and apply: every
// commit of the site's unit is made under mu (the applier stages one unit at
// a time), and gen moves with every tighten and every meta write.
type siteState struct {
	mu  sync.Mutex
	gen uint64
	// told is when SiteApplied was last told of a copy of the site, by the
	// real clock; under the follower's mu.
	told time.Time
	// recheck asks for the site again once the pause after that report is
	// over (Recheck); nil while nobody did. asked is when somebody last did, by
	// the follower's clock. Both under the follower's mu.
	recheck *time.Timer
	asked   time.Time
}

// Follower applies the writer's units to this node's data folder.
type Follower struct {
	o   FollowerOptions
	log *slog.Logger
	dir string // the data folder, absolute
	app *store.Applier

	mu             sync.Mutex
	cursor         journal.Position // the last record received
	boot           string           // the writer boot the cursor belongs to
	due            bool             // a reset (full reconciliation from the head) is due at the next accepted answer
	dueStored      bool             // a reset's reconciliation is owed (persisted)
	resetGen       uint64           // moves with every reset: 410, boot change, epoch change, start
	resetH         journal.Position // the newest reset's H: only a walk at or past it settles that reset
	hold           bool             // the last journal answer may not be applied from
	contact        time.Time
	heard          time.Time // the last answer whose records were taken, of the boot the cursor belongs to
	knownTo        time.Time // heard as it was when the writer started again since the last reconciliation (Progress.KnownTo)
	head           journal.Position
	writerBoot     string
	writerFormat   int
	reconciled     bool
	lastReconcile  time.Time
	reconcileClean bool
	pending        map[string]*pend
	held           map[string]uint64 // item key -> the unit's ver when the item started
	lanes          [laneCount]*lane
	runs           map[*reconRun]bool
	curRun         *reconRun     // the newest reconciliation: only it reports LastReconcile and ReconcileClean
	lastRunQueued  int           // units the newest reconciliation queued that the journal had not named
	startDue       bool          // A start reconciliation (not a reset) is due at the next accepted answer
	changed        chan struct{} // closed and replaced on every change of pending
	sites          map[string]*siteState
	// notServed is the set of sites whose unit keeps failing, copied
	// on write under mu; Serves reads it without a lock.
	notServed atomic.Pointer[map[string]struct{}]
	// folders is ExcludeFolders and SiteApplied; never nil (SetFolders).
	folders atomic.Pointer[folderHooks]

	reconMu sync.Mutex // one reconciliation at a time
	running atomic.Bool

	// The bounds of one file or delta stream, which also bound the
	// waiting out of BUSY answers for one request, and how long a unit is
	// answered BUSY before it is logged at WARN; tests shrink them.
	streamIdle, streamMax, busyWarn time.Duration
	// tightenRetryFor bounds the fixed retries of a tighten that keeps
	// failing for a transient cause (tightenFailedLocked); tests shrink it.
	tightenRetryFor time.Duration
	recheckPause    time.Duration // defaultRecheckPause; under mu
	// testBeforeSiteLock runs in a site apply right before it takes the
	// site's meta mutex. Tests only.
	testBeforeSiteLock func(id string)

	persistMu   sync.Mutex
	persisted   appliedState
	persistedOK bool

	logMu  sync.Mutex
	logged map[string]time.Time
}

// NewFollower opens the applier over the data folder (staging
// units.StagingDir), finishes every plan a killed commit left staged, and
// reads the applied position (units.AppliedFile). With none, another epoch,
// or a reconciliation still owed, a full reconciliation is due; a position
// at exactly where this node's switchover epoch began continues into it
// (crossLocked).
func NewFollower(o FollowerOptions) (*Follower, error) {
	switch {
	case o.DataDir == "":
		return nil, errors.New("repl: the follower needs a data folder")
	case o.Caller == nil:
		return nil, errors.New("repl: the follower needs a caller")
	case o.Epoch == nil:
		return nil, errors.New("repl: the follower needs the cluster epoch")
	}
	if o.Deny == nil {
		o.Deny = units.NodeLocal()
	}
	if o.Reconcile <= 0 {
		o.Reconcile = defaultReconcile
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.SiteWorkers <= 0 {
		o.SiteWorkers = 2
	}
	if o.BulkWorkers <= 0 {
		o.BulkWorkers = 1
	}
	dir, err := filepath.Abs(o.DataDir)
	if err != nil {
		return nil, err
	}
	f := &Follower{
		o: o, log: o.Logger, dir: dir,
		pending: map[string]*pend{}, held: map[string]uint64{}, runs: map[*reconRun]bool{},
		changed: make(chan struct{}), sites: map[string]*siteState{}, logged: map[string]time.Time{},
		streamIdle: defaultStreamIdle, streamMax: defaultStreamMax, busyWarn: defaultBusyWarn,
		tightenRetryFor: defaultTightenRetryFor, recheckPause: defaultRecheckPause,
	}
	f.SetFolders(o.ExcludeFolders, o.SiteApplied)
	for i := range f.lanes {
		f.lanes[i] = &lane{queued: map[item]bool{}, wake: make(chan struct{}, 1)}
	}
	// The same options as ResumeStaged's.
	app, err := store.OpenApplier(dir, applierOptions(o.Deny, f.now))
	if err != nil {
		return nil, fmt.Errorf("repl: %w", err)
	}
	f.app = app
	done, err := app.Resume()
	logResumed(f.log, done)
	if err != nil {
		// What could not be finished stays staged; the next apply of the unit
		// starts over from the tree, which is as strict as its step 1 left it.
		f.log.Warn("repl: an interrupted commit could not be finished; its unit is applied again", "err", err)
	}
	epoch := o.Epoch()
	f.cursor = journal.Position{Epoch: epoch}
	f.due, f.dueStored = true, true
	if s, ok := readApplied(dir); ok {
		f.cursor = journal.Position{Epoch: s.Epoch, Seq: s.Seq}
		f.boot = s.Boot
		f.due = s.ReconcileDue || s.Epoch != epoch
		// A position at exactly where this node's switchover epoch
		// began, with nothing owed, goes on into it without a reset.
		if !s.ReconcileDue && s.Epoch < epoch && f.continuesInto(f.cursor, epoch) {
			f.log.Info("repl: this node's epoch began where its applied records end; replication continues without a reset",
				"applied", f.cursor, "epoch", epoch)
			f.cursor, f.boot, f.due = journal.Position{Epoch: epoch}, "", false
		}
		f.dueStored = f.due
		// A good position is kept, and a start reconciliation (no
		// reset) runs from the first accepted answer's head.
		f.startDue = !f.due
		f.persisted, f.persistedOK = s, true
	}
	return f, nil
}

// continuesInto reports whether epoch is a switchover's that began exactly
// at from: a node that holds every record up to from holds the
// state the new writer started from.
func (f *Follower) continuesInto(from journal.Position, epoch uint64) bool {
	if f.o.EpochStart == nil {
		return false
	}
	start, ok := f.o.EpochStart(epoch)
	return ok && start == from
}

// crossLocked takes this node's epoch into account once it passed the
// cursor's. When the follower holds exactly the records the switchover
// epoch began at, has nothing pending, owes no reset and has reconciled,
// it continues: the cursor goes to the new epoch's start, the
// writer's boot is cleared (the first boot that answers in that epoch is
// taken as it is, without a reset), Reconciled stays, and one start
// reconciliation (it keeps the cursor) is owed. Anything else owes the
// reset an epoch change always owed. changed says the persisted state moved.
func (f *Follower) crossLocked(epoch uint64) (continued, changed bool) {
	if f.cursor.Epoch >= epoch {
		return false, false
	}
	if len(f.pending) == 0 && !f.due && !f.dueStored && f.reconciled && f.continuesInto(f.cursor, epoch) {
		f.log.Info("repl: the writer's epoch begins where this node's records end; replication continues without a reset",
			"applied", f.cursor, "epoch", epoch)
		f.cursor, f.boot = journal.Position{Epoch: epoch}, ""
		f.startDue = true
		return true, true
	}
	f.knownTo = time.Time{} // the new epoch may be another history
	if f.due && f.dueStored {
		return false, false
	}
	f.due, f.dueStored = true, true
	return false, true
}

// pollFrom is the position the next journal call asks after: the cursor,
// once this node's epoch is taken into account (crossLocked).
func (f *Follower) pollFrom() journal.Position {
	epoch := f.o.Epoch()
	f.mu.Lock()
	_, changed := f.crossLocked(epoch)
	after := f.cursor
	f.mu.Unlock()
	if changed {
		f.persist()
	}
	return after
}

// Close releases the data folder. Call it once Run and every other call
// returned.
func (f *Follower) Close() error { return f.app.Close() }

func (f *Follower) now() time.Time { return f.o.Now() }

// logEvery logs at most once per every for a key.
func (f *Follower) logEvery(key string, every time.Duration, level slog.Level, msg string, args ...any) {
	f.logMu.Lock()
	now := time.Now()
	if last, ok := f.logged[key]; ok && now.Sub(last) < every {
		f.logMu.Unlock()
		return
	}
	if len(f.logged) > 10000 {
		clear(f.logged)
	}
	f.logged[key] = now
	f.logMu.Unlock()
	f.log.Log(context.Background(), level, msg, args...)
}

// printable strips control characters from peer-supplied text before it is
// logged, and bounds it.
func printable(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

// errText is an error for a log line, with peer text made printable.
func errText(err error) string { return printable(err.Error()) }

// --- the wire ------------------------------------------------------------------

// errHold refuses to apply while the writer's last answer may not be applied
// from: a newer serving format, or another epoch.
var errHold = errors.New("repl: the writer's answers are not applied from now")

// do sends a request to the writer and returns its answer. A 503 BUSY is
// the writer's "not now", never a failure: it serves only
// so many streams and polls at once, so the request is asked again after the
// answer's Retry-After, until ctx ends. In the fast lane (noBusyWait) it is
// handed back as a *busyError instead, and the work goes back on a timer.
func (f *Follower) do(ctx context.Context, method, path string, q url.Values, body []byte) (*http.Response, error) {
	bw := f.busyWaiter(path, labelOf(path, q))
	for {
		resp, err := f.send(ctx, method, path, q, body)
		if err != nil {
			return nil, err
		}
		wait, busy := busyAnswer(resp)
		if !busy {
			return resp, nil
		}
		if err := bw.wait(ctx, wait); err != nil {
			return nil, err
		}
	}
}

// labelOf names what a request is about in a log line: its unit, or its
// site's, else its route.
func labelOf(path string, q url.Values) string {
	switch {
	case q.Get("unit") != "":
		return q.Get("unit")
	case q.Get("id") != "":
		return store.SiteUnit(q.Get("id"))
	}
	return path
}

// busyError is a BUSY answer handed back rather than waited out: in the fast
// lane the work goes back on a timer of after.
type busyError struct{ after time.Duration }

func (e *busyError) Error() string { return "repl: the writer answered " + CodeBusy }

// noBusyWait marks the fast lane's work: a BUSY answer to it is a
// *busyError, never a wait.
type noBusyWaitKey struct{}

func noBusyWait(ctx context.Context) context.Context {
	return context.WithValue(ctx, noBusyWaitKey{}, true)
}

func busyWaits(ctx context.Context) bool {
	no, _ := ctx.Value(noBusyWaitKey{}).(bool)
	return !no
}

// busyWait waits out the BUSY answers to one request: it logs at WARN
// once they have gone on for busyWarn without a break, and gives up once
// they have for streamMax, the bound of a stream, so waiting never outlasts
// what a stream may take.
type busyWait struct {
	f           *Follower
	path, label string
	since       time.Time
}

func (f *Follower) busyWaiter(path, label string) *busyWait {
	return &busyWait{f: f, path: path, label: label}
}

// errBusyTooLong ends a request the writer kept answering BUSY.
var errBusyTooLong = errors.New("repl: the writer has answered " + CodeBusy + " for longer than a stream may take")

// wait waits d before the request is asked again; only the end of ctx ends
// it early. In the fast lane it waits nothing and hands back a *busyError.
func (b *busyWait) wait(ctx context.Context, d time.Duration) error {
	f := b.f
	if !busyWaits(ctx) {
		f.log.Debug("repl: the writer answered "+CodeBusy+"; the work goes back on a timer", "unit", printable(b.label), "after", d)
		return &busyError{after: d}
	}
	now := time.Now()
	if b.since.IsZero() {
		b.since = now
	}
	busyFor := now.Sub(b.since)
	if busyFor >= f.busyWarn {
		f.logEvery("busy:"+b.label, time.Minute, levelWarn, "repl: the writer has kept answering "+CodeBusy+"; still asking", "unit", printable(b.label), "for", busyFor.Round(time.Second))
	}
	if busyFor+d > f.streamMax {
		return errBusyTooLong
	}
	f.log.Debug("repl: the writer answered "+CodeBusy+"; the request is asked again", "path", b.path, "after", d)
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// send sends one request to the writer, once.
func (f *Follower) send(ctx context.Context, method, path string, q url.Values, body []byte) (*http.Response, error) {
	u := path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return f.o.Caller.DoWriter(req)
}

// The bounds of a BUSY answer: the most of its body read to tell it from
// another 503, and the longest Retry-After honoured.
const (
	maxBusyBody  = 4 << 10
	maxBusyAfter = 30 * time.Second
)

// busyAnswer reports whether resp is a 503 BUSY, and how long it asks the
// follower to wait: its Retry-After, a second when it names none. A BUSY
// answer is closed. Any other answer is handed back to be read as it came.
func busyAnswer(resp *http.Response) (time.Duration, bool) {
	if resp.StatusCode != http.StatusServiceUnavailable {
		return 0, false
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBusyBody))
	var e struct {
		Error string `json:"error"`
	}
	if err != nil || json.Unmarshal(b, &e) != nil || e.Error != CodeBusy {
		resp.Body = replayBody{Reader: io.MultiReader(bytes.NewReader(b), resp.Body), Closer: resp.Body}
		return 0, false
	}
	resp.Body.Close()
	wait := time.Second
	if s, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); err == nil && s > 0 {
		wait = min(time.Duration(s)*time.Second, maxBusyAfter)
	}
	return wait, true
}

// replayBody is a body whose first bytes were read already.
type replayBody struct {
	io.Reader
	io.Closer
}

// errTooLargeAnswer is an answer larger than what the follower reads.
var errTooLargeAnswer = errors.New("repl: the writer's answer is larger than its bound")

// decodeBounded decodes a JSON body of at most max bytes into v. A body
// that was read whole and does not decode is errBadAnswer; a body cut off
// on the way is the read's own error.
func decodeBounded(r io.Reader, max int64, v any) error {
	b, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return err
	}
	if int64(len(b)) > max {
		return errTooLargeAnswer
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%w: %w", errBadAnswer, err)
	}
	return nil
}

// The failures retrying cannot fix without a change on one side. Each is
// persistent; persistentCause names them.
var (
	errBadAnswer   = errors.New("repl: the writer's answer cannot be read")
	errBadManifest = errors.New("repl: the writer's manifest is refused")
	errUnknownMeta = errors.New("repl: the writer's meta of the site cannot be read")
	errForeign     = errors.New("repl: the writer's copy of a cluster unit is not this cluster's")
)

// persistentCause says why err, a unit's failure, will not go away by
// trying again, or may last until an operator acts (errNotReadyNotHere,
// errNotReadyLeftMode); "" when it may go away: a network error, a timeout, a
// BUSY answer, another 5xx, a cancelled context, an error of this node's own
// tree (but not one that is too large to list). A persistent failure costs the
// unit's site and promotability, never the node's rotation.
func persistentCause(err error) string {
	var pe *wire.PeerError
	switch {
	case err == nil, errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded), errors.Is(err, errHold):
		return ""
	case errors.Is(err, errUnknownMeta):
		return "the writer's meta cannot be read"
	case errors.Is(err, errBadManifest):
		return "its manifest is refused"
	case errors.Is(err, errBadAnswer), errors.Is(err, errTooLargeAnswer):
		return "the writer's answer cannot be read"
	case errors.Is(err, store.ErrApplyRefused):
		return "the applier refuses it"
	case errors.Is(err, errForeign):
		return "the writer's copy is another cluster's"
	case errors.Is(err, fsx.ErrTooLarge):
		return "this node's copy lists more than a unit may"
	case errors.Is(err, errNotReadyNotHere):
		return "the writer is not ready to have it copied, and this node has no usable copy of it"
	case errors.Is(err, errNotReadyLeftMode):
		return "the writer is not ready to have it copied, and it is no longer in container mode there; this node keeps its copy"
	case errors.As(err, &pe) && pe.Code == CodeWalkFailed:
		return "the writer cannot read it"
	case errors.As(err, &pe) && pe.Status == http.StatusBadRequest:
		return "the writer refuses the request"
	}
	return ""
}

// getJSON GETs path and decodes a 200 into v. Any other status is the
// writer's refusal, as a *wire.PeerError; the status is checked before the
// body is trusted.
func (f *Follower) getJSON(ctx context.Context, path string, q url.Values, max int64, v any) error {
	resp, err := f.do(ctx, http.MethodGet, path, q, nil)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return wire.DecodePeerError(resp)
	}
	defer resp.Body.Close()
	return decodeBounded(resp.Body, max, v)
}

// manifest reads a unit's manifest. A manifest over MaxManifest, or one
// naming another unit or a path that is not the unit's, is refused: a
// persistent failure of the unit.
func (f *Follower) manifest(ctx context.Context, u units.Unit) (ManifestAnswer, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	var a ManifestAnswer
	err := f.getJSON(ctx, ManifestPath, url.Values{"unit": {u.Name}}, MaxManifest, &a)
	if errors.Is(err, errTooLargeAnswer) {
		f.logEvery("large:"+u.Name, time.Hour, levelError, "repl: a unit's manifest is larger than a follower reads; the unit stays pending", "unit", u.Name, "limit", MaxManifest)
	}
	if err != nil {
		return ManifestAnswer{}, err
	}
	if a.Unit != u.Name {
		return ManifestAnswer{}, fmt.Errorf("%w: asked for the manifest of %s, got another unit's", errBadManifest, u.Name)
	}
	for _, e := range a.Entries {
		if !cleanRel(e.Path) || !u.Contains(e.Path) {
			return ManifestAnswer{}, fmt.Errorf("%w: the manifest of %s names a path outside the unit", errBadManifest, u.Name)
		}
	}
	return a, nil
}

// site reads a site's meta and trust marker.
func (f *Follower) site(ctx context.Context, id string) (SiteAnswer, error) {
	ctx, cancel := context.WithTimeout(ctx, siteTimeout)
	defer cancel()
	var a SiteAnswer
	err := f.getJSON(ctx, SitePath, url.Values{"id": {id}}, maxSiteAnswer, &a)
	return a, err
}

// journalCall asks for the records after a position, waiting up to wait.
// A 410 is an answer too: it carries the writer's head, epoch and boot.
func (f *Follower) journalCall(ctx context.Context, after journal.Position, wait time.Duration) (JournalAnswer, int, error) {
	ctx, cancel := context.WithTimeout(ctx, wait+callTimeout)
	defer cancel()
	resp, err := f.do(ctx, http.MethodGet, JournalPath, url.Values{"after": {after.String()}, "wait": {wait.String()}}, nil)
	if err != nil {
		return JournalAnswer{}, 0, err
	}
	switch resp.StatusCode {
	case http.StatusOK:
		defer resp.Body.Close()
		var a JournalAnswer
		if err := decodeBounded(resp.Body, maxJournalAnswer, &a); err != nil {
			return JournalAnswer{}, 0, fmt.Errorf("repl: a journal answer cannot be read: %w", err)
		}
		return a, http.StatusOK, nil
	case http.StatusGone:
		defer resp.Body.Close()
		var a struct {
			Error string `json:"error"`
			JournalAnswer
		}
		if err := decodeBounded(resp.Body, maxJournalAnswer, &a); err != nil || a.Error != CodeReconcile {
			return JournalAnswer{}, 0, errors.New("repl: a 410 that is no reconcile answer")
		}
		return a.JournalAnswer, http.StatusGone, nil
	}
	// A 503 (STALLED, CLOSED, NOT_READY; a BUSY one do asked again) or
	// anything else: a failure, and no contact.
	return JournalAnswer{}, resp.StatusCode, wire.DecodePeerError(resp)
}

// accept takes a journal answer (a 200 or a 410). It refuses another
// protocol, a lower epoch and a higher one (until this node adopted it), and
// applies nothing from a newer serving format: each refusal holds the
// workers until an answer is accepted. With consume false (SyncUnits) that
// is all; otherwise:
//
//   - an answer to a call that asked after an older epoch's position, when
//     the follower continues into this epoch (crossLocked), gives
//     its boot and, as start, its head, and no records;
//   - a 410, a new writer boot, or a reset owed (a missing or bad applied
//     position, ReconcileDue, an epoch change this node does not continue
//     into) resets the cursor to the answer's head: reset is true, and the
//     full reconciliation from h is the caller's to start. The first boot
//     that answers at an epoch's start with none recorded is no new boot;
//   - else the records past the cursor are queued (one an overlapping call
//     already received is not queued again), and the cursor moves to the
//     answer's next. start is true once per process: the start
//     reconciliation from h, the answer's head, is the caller's to start; it
//     keeps the cursor.
func (f *Follower) accept(a JournalAnswer, status int, consume bool) (reset, start bool, h journal.Position, err error) {
	if a.Protocol != wire.Protocol {
		f.mu.Lock()
		f.hold = true
		f.mu.Unlock()
		f.logEvery("protocol", time.Hour, levelError, "repl: the writer speaks another replication protocol; nothing is applied", "theirs", a.Protocol, "ours", wire.Protocol)
		return false, false, h, fmt.Errorf("repl: the writer's protocol is %d, not %d", a.Protocol, wire.Protocol)
	}
	epoch := f.o.Epoch()
	f.mu.Lock()
	switch {
	case a.Epoch < epoch:
		f.hold = true
		f.mu.Unlock()
		f.logEvery("epoch-low", time.Hour, levelWarn, "repl: an answer from an older epoch is refused", "theirs", a.Epoch, "ours", epoch)
		return false, false, h, fmt.Errorf("repl: the answer is from epoch %d, this node is at %d", a.Epoch, epoch)
	case a.Epoch > epoch:
		// Nothing is applied until this node adopted that state; then a full
		// reconciliation runs.
		f.hold, f.due = true, true
		f.dueStored = true
		f.knownTo = time.Time{}
		f.mu.Unlock()
		f.persist()
		return false, false, h, fmt.Errorf("repl: the writer is at epoch %d, this node at %d", a.Epoch, epoch)
	}
	f.contact = f.now()
	f.head = journal.Position{Epoch: a.Epoch, Seq: a.Head}
	f.writerBoot, f.writerFormat = a.Boot, a.ServingFormat
	if a.ServingFormat > store.ServingFormat {
		f.hold = true
		f.mu.Unlock()
		f.logEvery("format", time.Hour, levelError, "repl: the writer's serving format is newer than this binary's; nothing is applied until this node is updated", "theirs", a.ServingFormat, "ours", store.ServingFormat)
		return false, false, h, fmt.Errorf("repl: the writer's serving format %d is newer than %d", a.ServingFormat, store.ServingFormat)
	}
	wasHeld := f.hold
	f.hold = false
	if wasHeld {
		f.wakeAllLocked()
	}
	if !consume {
		f.mu.Unlock()
		return false, false, h, nil
	}
	if f.cursor.Epoch < a.Epoch {
		// The call asked after a position of an older epoch: this node's
		// epoch moved on after the cursor was read. When the follower
		// continues into it, the answer (the new writer's 410 for
		// a position outside its journal) gives no records: the next call
		// asks from the new epoch's start. Its boot is the first to answer
		// in the epoch, taken as it is, and its head is the start run's,
		// as with any first answer.
		//
		// That run is computed before any record of the new epoch is
		// queued (the 410 carries none), so every unit the new writer
		// changed up to its head counts as a difference the journal had not
		// named: ReconcileClean is false, and the run's queued count
		// high, until those units apply. That is safe (they are queued, at
		// that head), and brief: the node is not promotable meanwhile.
		if continued, _ := f.crossLocked(a.Epoch); continued {
			f.boot, f.startDue, f.heard = a.Boot, false, f.contact
			h = journal.Position{Epoch: a.Epoch, Seq: a.Head}
			f.broadcastLocked()
			f.mu.Unlock()
			f.persist()
			return false, true, h, nil
		}
	}
	// The first boot that answers at the very start of an epoch, with none
	// recorded (a continuity, or units.AppliedFile at an epoch's
	// start), is taken as it is: no record of the epoch was received from
	// any other.
	take := f.boot == "" && f.cursor == journal.Position{Epoch: a.Epoch}
	if take && status != http.StatusGone {
		f.boot = a.Boot
	}
	if status == http.StatusGone || a.Boot != f.boot || f.due {
		f.due, f.startDue = false, false
		f.dueStored = true
		f.resetGen++
		switch {
		case f.cursor.Epoch != a.Epoch, a.Boot == f.boot && status == http.StatusGone:
			// Another history, or changes the running writer made and this
			// node will never hear of one by one: a lock may be among them.
			f.knownTo = time.Time{}
		case f.reconciled:
			f.knownTo = f.heard
		}
		f.reconciled = false
		f.boot, f.heard = a.Boot, f.contact
		f.cursor = journal.Position{Epoch: a.Epoch, Seq: a.Head}
		f.resetH = f.cursor
		// What was pending is part of the state at the head now; the
		// reconciliation from it covers the rest.
		for _, p := range f.pending {
			p.seq = a.Head
		}
		h = f.cursor
		f.wakeAllLocked()
		f.mu.Unlock()
		f.persist()
		return true, false, h, nil
	}
	f.heard = f.contact
	now := f.now()
	var bad []string
	for _, r := range a.Records {
		if r.Seq <= f.cursor.Seq {
			continue // received already, by a call that asked after the same cursor
		}
		u, err := units.Parse(r.Unit)
		if err != nil {
			bad = append(bad, r.Unit)
			continue
		}
		f.enqueueLocked(u, r.Seq, now)
	}
	if a.Next > f.cursor.Seq {
		f.cursor.Seq = a.Next
	}
	if f.startDue {
		f.startDue = false
		start, h = true, journal.Position{Epoch: a.Epoch, Seq: a.Head}
	}
	f.broadcastLocked()
	f.mu.Unlock()
	for _, name := range bad {
		f.logEvery("badunit", time.Hour, levelWarn, "repl: the journal names something that is no unit; it is left to reconciliation", "unit", printable(name))
	}
	return false, start, h, nil
}

// --- the queue -----------------------------------------------------------------

// enqueueLocked queues u at seq: deduplicated by unit, keeping the highest
// seq and the receipt time of the oldest record not applied yet.
func (f *Follower) enqueueLocked(u units.Unit, seq uint64, now time.Time) {
	p := f.pending[u.Name]
	if p == nil {
		p = &pend{u: u, seq: seq, received: now, ver: 1}
		f.pending[u.Name] = p
	} else {
		p.seq = max(p.seq, seq)
		p.ver++
		if _, running := f.held[item{unit: u.Name}.key()]; running && p.nextRecv.IsZero() {
			p.nextRecv = now
		}
		// Something changed: try at once.
		p.failures = 0
		p.notBefore = time.Time{}
		if p.timer != nil {
			p.timer.Stop()
			p.timer = nil
		}
	}
	f.pushUnitLocked(p)
}

// pushUnitLocked puts the unit's next piece of work into its lane.
func (f *Follower) pushUnitLocked(p *pend) {
	if p.u.Kind == units.Site {
		p.tighten = true
		f.pushLocked(laneFast, item{unit: p.u.Name, tighten: true})
		return
	}
	f.pushLocked(laneOf(p.u), item{unit: p.u.Name})
}

func laneOf(u units.Unit) int {
	switch u.Lane() {
	case units.LaneFast:
		return laneFast
	case units.LaneSite:
		return laneSite
	}
	return laneBulk
}

func (f *Follower) pushLocked(ln int, it item) {
	l := f.lanes[ln]
	if l.queued[it] {
		return
	}
	l.queued[it] = true
	l.q = append(l.q, it)
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

func (f *Follower) wakeAllLocked() {
	for _, l := range f.lanes {
		if len(l.q) > 0 {
			select {
			case l.wake <- struct{}{}:
			default:
			}
		}
	}
}

// broadcastLocked wakes whoever waits on f.changed.
func (f *Follower) broadcastLocked() {
	close(f.changed)
	f.changed = make(chan struct{})
}

// runnableLocked reports whether it may start now. The caller checked f.hold.
func (f *Follower) runnableLocked(it item) bool {
	p := f.pending[it.unit]
	if p == nil {
		return false
	}
	if _, busy := f.held[it.key()]; busy {
		return false
	}
	if !p.notBefore.IsZero() && time.Now().Before(p.notBefore) {
		return false // its retry timer pushes it again
	}
	if it.tighten {
		return p.tighten
	}
	return p.u.Kind != units.Site || !p.tighten // the fast lane hands a site over after its tighten
}

// pop takes the lane's next runnable item and holds it. While the writer's
// answers may not be applied from, the queue is left as it is.
func (f *Follower) pop(ln int) (item, uint64, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	l := f.lanes[ln]
	if f.hold {
		return item{}, 0, false
	}
	for len(l.q) > 0 {
		it := l.q[0]
		l.q = l.q[1:]
		delete(l.queued, it)
		if !f.runnableLocked(it) {
			continue // a retry timer, the fast lane or the holder pushes it again
		}
		ver := f.startLocked(it)
		if len(l.q) > 0 {
			select {
			case l.wake <- struct{}{}:
			default:
			}
		}
		return it, ver, true
	}
	return item{}, 0, false
}

// take holds it for an inline driver, when it is runnable.
func (f *Follower) take(it item) (uint64, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.hold || !f.runnableLocked(it) {
		return 0, false
	}
	return f.startLocked(it), true
}

// startLocked holds it, and returns the unit's version it starts at.
func (f *Follower) startLocked(it item) uint64 {
	p := f.pending[it.unit]
	f.held[it.key()] = p.ver
	if !it.tighten {
		p.nextRecv = time.Time{}
	}
	return p.ver
}

// retryLocked tries the unit again after its backoff (1 s, doubling to 60 s).
func (f *Follower) retryLocked(p *pend) {
	p.failures++
	d := min(maxBackoff, minBackoff<<min(p.failures-1, 6))
	p.notBefore = time.Now().Add(d)
	if p.timer != nil {
		p.timer.Stop()
	}
	if p.u.Kind == units.Site {
		p.tighten = true // a site's next round starts with a tighten
	}
	p.timer = time.AfterFunc(d, func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.pending[p.u.Name] == p {
			p.timer = nil
			f.pushUnitLocked(p)
			f.broadcastLocked()
		}
	})
}

// removeLocked: the unit is applied.
func (f *Follower) removeLocked(p *pend) {
	if p.timer != nil {
		p.timer.Stop()
	}
	f.failingLocked(p, "", nil)
	delete(f.pending, p.u.Name)
}

// failingLocked records whether p keeps failing for a cause retrying cannot
// fix (cause, or "" once it applied again). Such a
// unit behaves like a unit either side could not list: it is no
// longer counted against the serving lag, it settles the reconciliations
// that wait for it as unknown, and it is still tried again on its backoff
// and at every record. While a site's own unit is in that state, this node
// does not answer for the site from its copy (Serves), which may be looser than
// the writer's: the writer answers. Entering the state is logged at ERROR, once.
//
// Leaving it (cause "", reported as left) starts the unit afresh, as far as
// it stays pending: its backoff is reset and it is
// due now, and its serving lag starts now. While it failed it was outside
// the lag, so the receipt of a record from before, or during, its streak
// must not make this node late for it.
func (f *Follower) failingLocked(p *pend, cause string, err error) (left bool) {
	was := p.failing
	if was == cause {
		return false
	}
	p.failing = cause
	switch {
	case was == "":
		what := "is not promotable until it applies"
		if p.u.Kind == units.Site {
			what = "leaves the site's visitors to the writer, and is not promotable, until it applies"
		}
		f.log.Error("repl: a unit keeps failing, for a cause retrying cannot fix; it is tried again, and this node "+what,
			"unit", p.u.Name, "cause", cause, "err", errText(err))
	case cause == "":
		f.log.Info("repl: a unit no longer keeps failing", "unit", p.u.Name)
		p.failures, p.notBefore = 0, time.Time{}
		if p.timer != nil {
			p.timer.Stop()
			p.timer = nil
		}
		p.received, p.nextRecv = f.now(), time.Time{}
		left = true
	}
	if p.u.Kind == units.Site && (was == "") != (cause == "") {
		f.setServedLocked(p.u.Key, cause == "")
	}
	return left
}

// setServedLocked makes the site served or not. The set is copied on write:
// Serves reads it on every request, without a lock.
func (f *Follower) setServedLocked(id string, served bool) {
	m := map[string]struct{}{}
	if old := f.notServed.Load(); old != nil {
		maps.Copy(m, *old)
	}
	if served {
		delete(m, id)
	} else {
		m[id] = struct{}{}
	}
	f.notServed.Store(&m)
}

// Serves reports whether this node may serve the site viewID from its own
// copy: false while the site's unit keeps failing to apply. O(1),
// memory only, no lock: the serving gate asks it on every request.
func (f *Follower) Serves(viewID string) bool {
	m := f.notServed.Load()
	if m == nil {
		return true
	}
	_, refused := (*m)[viewID]
	return !refused
}

// unknownLocked settles the reconciliations waiting for name as unknown: it
// failed for a cause retrying cannot fix. Such a run completes, but
// is not clean.
func (f *Follower) unknownLocked(name string) {
	for run := range f.runs {
		if _, ok := run.units[name]; !ok {
			continue
		}
		run.unknown = true
		delete(run.units, name)
		if len(run.units) == 0 {
			f.finishRunLocked(run)
		}
	}
}

// outcome is what one piece of work came to.
type outcome struct {
	err       error // failed: nothing (or only a tightening) was applied
	dirty     bool  // applied, but not exactly the writer's: the unit stays pending
	filesOnly bool  // a container site's files phase
	metaExact bool  // a tighten's container meta phase was exact
	busy      bool  // not now: the site's meta mutex was held, or the writer answered BUSY or its site read ran past fastSiteRead
	// busyAfter is how soon busy work is tried again (0: busyRetry);
	// writerBusy says the writer was the busy one.
	busyAfter  time.Duration
	writerBusy bool
	unequal    bool      // applied as far as this node may, still not the writer's (an expired salt it never writes)
	failing    string    // err is persistent, for this cause
	copied     *siteCopy // a site's files were all applied once; nil when not
	waits      bool      // err is that the writer holds a container site back that is here: only its files wait
	// looked says that a tighten looked at this node's copy of the site, and
	// missing that there is no usable one of a site the writer has.
	looked, missing bool
}

// finish releases it and records what it came to.
func (f *Follower) finish(it item, ver uint64, out outcome) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.held, it.key())
	defer f.broadcastLocked()
	defer f.settleLocked(it.unit)
	p := f.pending[it.unit]
	if p == nil {
		return
	}
	if out.looked {
		p.missing = out.missing
	}
	if out.unequal && out.err == nil {
		// Applied as far as this node may: the runs that wait for it end
		// unclean.
		for run := range f.runs {
			if _, in := run.units[it.unit]; in {
				run.residual = true
			}
		}
	}
	if out.busy {
		f.busyLocked(it, p, out)
		return
	}
	p.busySince = time.Time{}
	if !it.tighten && out.err == nil {
		p.missing = false // it is here now, or gone on the writer
	}
	if out.filesOnly && out.dirty && out.copied != nil && p.containerFiles() && out.copied.began.After(p.received) {
		// A database that writes all the time changes a file during every
		// copy, and stays pending. All of its files as of the begin of this
		// copy are here: that is how late it is. Only while the site's own
		// state is applied: a lock or a password that is still missing here
		// is as late as its record, whatever the files are.
		p.received = out.copied.began
	}
	left := false
	switch {
	case out.failing != "":
		// It keeps failing; the runs that wait for it settle as
		// unknown, and it is tried again on its backoff.
		f.failingLocked(p, out.failing, out.err)
		f.unknownLocked(it.unit)
	case !it.tighten && out.err == nil:
		left = f.failingLocked(p, "", nil) // it applied
	case out.waits && p.containerFiles():
		// The site's state is applied, and its files wait for the writer, as
		// they may: what kept the unit failing until now is over. Its files
		// are as old as before: none came with this.
		received := p.received
		f.failingLocked(p, "", nil)
		p.received = received
	}
	if it.tighten {
		if out.err != nil {
			// A tighten that failed stays due, so the site's apply waits for
			// it, and goes back on the fast lane itself: after a transient
			// failure on a short fixed timer, as after a BUSY answer,
			// after a persistent one on the unit's backoff. Handed to
			// the site lane instead, it was lost while an apply of the site
			// was in flight, so a lock waited for that apply; and a tighten
			// that kept failing while the apply came out dirty cycled with
			// no backoff at all.
			p.tighten = true
			if out.failing != "" {
				f.retryLocked(p)
			} else {
				f.tightenFailedLocked(it, p)
			}
			return
		}
		p.tightenFailSince = time.Time{}
		if out.metaExact {
			p.metaVer = max(p.metaVer, ver)
		}
		if p.ver == ver {
			p.tighten = false
		}
		switch {
		case p.metaVer == p.ver && p.filesVer == p.ver:
			f.removeLocked(p)
		case p.tighten:
			f.pushLocked(laneFast, it)
		default:
			f.pushLocked(laneSite, item{unit: it.unit})
		}
		return
	}
	switch {
	case out.err != nil || out.dirty && p.ver == ver && !left:
		f.retryLocked(p)
		return
	case out.dirty:
		// Not exact, and a record came meanwhile: the newer state may be;
		// or it just left the failing state, and is due now (m1). At once,
		// and still pending.
		f.pushUnitLocked(p)
		return
	case out.filesOnly && p.ver == ver:
		p.filesVer = ver
		if p.metaVer == ver {
			f.removeLocked(p)
			return
		}
		// The files are done; the meta phase was not exact at this version:
		// the fast lane runs it again, on the unit's backoff, or at once when
		// it just left the failing state (m1).
		if left {
			f.pushUnitLocked(p)
		} else {
			f.retryLocked(p)
		}
		return
	case p.ver == ver:
		f.removeLocked(p)
		return
	}
	// Clean, but a record came meanwhile: that one is what is pending now.
	if !out.filesOnly {
		p.doneVer = max(p.doneVer, ver)
	}
	p.failures = 0
	if !p.nextRecv.IsZero() {
		p.received = p.nextRecv
	}
	p.nextRecv = time.Time{}
	f.pushUnitLocked(p)
}

// busyLocked puts busy work back on a timer: the site's mutex
// was held, the writer answered BUSY, or its site read ran past
// fastSiteRead. The lane goes on with other work meanwhile; there is no
// growing backoff, and it never shortens a failure's backoff. A writer that
// keeps the unit busy for busyWarn is logged at WARN; once it has for
// streamMax (a stream's bound) the unit counts as failed, and backs off.
func (f *Follower) busyLocked(it item, p *pend, out outcome) {
	after := out.busyAfter
	if after <= 0 {
		after = busyRetry
	}
	now := time.Now()
	if out.writerBusy {
		if p.busySince.IsZero() {
			p.busySince = now
		}
		busyFor := now.Sub(p.busySince)
		if busyFor >= f.streamMax {
			p.busySince = time.Time{}
			f.logEvery("busy:"+it.unit, time.Minute, levelWarn, "repl: the writer has kept answering "+CodeBusy+" for longer than a stream may take; the unit backs off", "unit", it.unit, "for", busyFor.Round(time.Second))
			f.retryLocked(p)
			return
		}
		if busyFor >= f.busyWarn {
			f.logEvery("busy:"+it.unit, time.Minute, levelWarn, "repl: the writer has kept answering "+CodeBusy+"; still asking", "unit", it.unit, "for", busyFor.Round(time.Second))
		}
	}
	f.laterLocked(it, p, after)
}

// tightenFailedLocked puts a tighten that failed for a transient cause (a
// network error, a 5xx, a timeout) back on the fast lane after tightenRetry,
// uncounted, as a BUSY answer is: a lock lands ahead of a slow apply as soon
// as the writer answers again. Once the unit's tightens have failed without
// a break for tightenRetryFor, it backs off as any failure does: a writer
// that cannot be reached is not asked every second for every pending site.
func (f *Follower) tightenFailedLocked(it item, p *pend) {
	now := time.Now()
	if p.tightenFailSince.IsZero() {
		p.tightenFailSince = now
	}
	if now.Sub(p.tightenFailSince) >= f.tightenRetryFor {
		f.retryLocked(p)
		return
	}
	f.laterLocked(it, p, tightenRetry)
}

// laterLocked puts it back in its lane after after, never sooner than a
// backoff already set; no failure is counted.
func (f *Follower) laterLocked(it item, p *pend, after time.Duration) {
	if soon := time.Now().Add(after); soon.After(p.notBefore) {
		p.notBefore = soon
	}
	time.AfterFunc(after, func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.pending[it.unit] != p || it.tighten && !p.tighten {
			return
		}
		if it.tighten {
			f.pushLocked(laneFast, it)
		} else {
			f.pushUnitLocked(p)
		}
		f.broadcastLocked()
	})
}

// process runs one piece of work. The fast lane's work (a site's tighten,
// a fast unit) never waits on a BUSY answer: it comes back busy and goes
// back on a timer.
func (f *Follower) process(ctx context.Context, it item, ver uint64) {
	var out outcome
	u, err := units.Parse(it.unit)
	if err == nil && (it.tighten || laneOf(u) == laneFast) {
		ctx = noBusyWait(ctx)
	}
	switch {
	case err != nil:
		out.err = err
	case it.tighten:
		out = f.tightenPhase(ctx, u)
	default:
		out = f.apply(ctx, u)
	}
	var be *busyError
	if errors.As(out.err, &be) {
		out = outcome{busy: true, busyAfter: be.after, writerBusy: true, looked: out.looked, missing: out.missing}
	}
	if out.err != nil && ctx.Err() == nil && !errors.Is(out.err, errHold) {
		// A persistent failure is logged once, at ERROR, as it enters the
		// state (failingLocked); a transient one at WARN each minute.
		if out.failing = persistentCause(out.err); out.failing == "" {
			f.logEvery("unit:"+it.key(), time.Minute, levelWarn, "repl: a unit could not be applied; it is tried again", "unit", it.unit, "err", errText(out.err))
		}
	}
	if out.err == nil && out.dirty && !it.tighten {
		f.log.Debug("repl: a unit was applied but not exactly; it is applied again", "unit", it.unit, "files_only", out.filesOnly)
	}
	f.finish(it, ver, out)
}

// apply applies a unit: a site through the site rules, anything else in full.
func (f *Follower) apply(ctx context.Context, u units.Unit) outcome {
	if u.Kind != units.Site {
		return f.applyUnit(ctx, u)
	}
	out := f.applySite(ctx, u)
	f.tellApplied(u.Key, out.copied) // the site's mutex is released by now
	return out
}

func (f *Follower) holding() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hold
}

func (f *Follower) siteState(id string) *siteState {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.siteStateLocked(id)
}

func (f *Follower) siteStateLocked(id string) *siteState {
	s := f.sites[id]
	if s == nil {
		s = &siteState{}
		f.sites[id] = s
	}
	return s
}

func (f *Follower) worker(ctx context.Context, ln int) {
	for {
		it, ver, ok := f.pop(ln)
		if !ok {
			select {
			case <-f.lanes[ln].wake:
			case <-ctx.Done():
				return
			}
			continue
		}
		f.process(ctx, it, ver)
	}
}

// --- running ---------------------------------------------------------------------

// Run polls the writer's journal and applies what it names until ctx ends,
// with the lanes' workers, a full reconciliation when one is due and every
// Reconcile, and the applied position written at most once a second and at
// the stop. It returns nil once ctx ended and everything it started is done.
func (f *Follower) Run(ctx context.Context) error {
	if !f.running.CompareAndSwap(false, true) {
		return errors.New("repl: the follower is already running")
	}
	defer f.running.Store(false)
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
		f.persist()
	}()
	counts := [laneCount]int{laneFast: 1, laneSite: f.o.SiteWorkers, laneBulk: f.o.BulkWorkers}
	for ln, n := range counts {
		for range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				f.worker(ctx, ln)
			}()
		}
	}
	wg.Add(2)
	go func() {
		defer wg.Done()
		t := time.NewTicker(persistEvery)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				f.persist()
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		f.periodic(ctx)
	}()
	f.mu.Lock()
	f.wakeAllLocked()
	f.mu.Unlock()

	// The first poll, and the first after a failure, does not wait: a writer
	// that started again (a new boot) or moved on (a 410) is seen at once,
	// not when a long poll with nothing new runs out.
	backoff, wait := minBackoff, time.Duration(0)
	for ctx.Err() == nil {
		err := f.pollOnce(ctx, &wg, wait)
		if err == nil {
			backoff, wait = minBackoff, MaxWait
			continue
		}
		wait = 0
		if ctx.Err() != nil {
			break
		}
		f.logEvery("poll", time.Minute, levelWarn, "repl: the writer's journal gave no usable answer; trying again", "err", errText(err))
		sleepCtx(ctx, backoff)
		backoff = min(2*backoff, maxBackoff)
	}
	return nil
}

func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}

// pollOnce is one long poll. A reset starts a full reconciliation in the
// background; the poll goes on from its head meanwhile.
func (f *Follower) pollOnce(ctx context.Context, wg *sync.WaitGroup, wait time.Duration) error {
	after := f.pollFrom()
	a, status, err := f.journalCall(ctx, after, wait)
	if err != nil {
		return err
	}
	reset, start, h, err := f.accept(a, status, true)
	if err != nil {
		return err
	}
	// A reset's reconciliation, or the start reconciliation, from the
	// answer's head; the poll goes on meanwhile.
	if reset || start {
		f.mu.Lock()
		gen := f.resetGen
		f.mu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			f.reconcileUntilDone(ctx, h, gen, reset)
		}()
	}
	return nil
}

// --- driving units inline -----------------------------------------------------------

// attempt runs the next piece of work of a pending unit in the caller's
// goroutine when it is runnable; it reports whether anything ran.
func (f *Follower) attempt(ctx context.Context, name string) bool {
	for _, it := range []item{{unit: name, tighten: true}, {unit: name}} {
		if ver, ok := f.take(it); ok {
			f.process(ctx, it, ver)
			return true
		}
	}
	return false
}

// drive applies the units of run inline until run finished or ctx ends.
func (f *Follower) drive(ctx context.Context, run *reconRun) error {
	for {
		f.mu.Lock()
		names := make([]string, 0, len(run.units))
		for n := range run.units {
			names = append(names, n)
		}
		ch := f.changed
		f.mu.Unlock()
		select {
		case <-run.done:
			return nil
		default:
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		sort.Strings(names)
		worked := false
		for _, n := range names {
			if ctx.Err() != nil {
				break
			}
			worked = f.attempt(ctx, n) || worked
		}
		if worked {
			continue
		}
		t := time.NewTimer(200 * time.Millisecond)
		select {
		case <-run.done:
		case <-ch:
		case <-t.C:
		case <-ctx.Done():
		}
		t.Stop()
	}
}

// SyncUnits applies the named units now, retrying each until it applied
// cleanly or ctx ends. A writer that holds a unit as absent counts as
// applied: the unit is then absent here too.
func (f *Follower) SyncUnits(ctx context.Context, names ...string) error {
	us := make([]units.Unit, 0, len(names))
	for _, n := range names {
		u, err := units.Parse(n)
		if err != nil {
			return err
		}
		us = append(us, u)
	}
	for _, u := range us {
		for {
			// First an answer of the writer's journal, with the poll's
			// checks (protocol, epoch, serving format) and their hold.
			out, ran := outcome{err: f.checkWriter(ctx)}, true
			if out.err == nil {
				out, ran = f.syncOne(ctx, u)
			}
			if ran && out.err == nil && !out.dirty {
				break
			}
			if ran && out.err != nil && !errors.Is(out.err, errHold) {
				f.logEvery("sync:"+u.Name, time.Minute, levelWarn, "repl: a unit could not be synced; trying again", "unit", u.Name, "err", errText(out.err))
			}
			sleepCtx(ctx, syncRetry)
			if err := ctx.Err(); err != nil {
				if out.err != nil {
					return fmt.Errorf("repl: sync %s: %w", u.Name, errors.Join(err, out.err))
				}
				return fmt.Errorf("repl: sync %s: %w", u.Name, err)
			}
		}
	}
	return nil
}

// checkWriter accepts one journal answer (wait=0) with the poll's checks,
// and nothing else: it queues nothing and moves no cursor.
//
// It asks after a position no journal ever reaches (this node's epoch, the
// largest seq), on purpose: the writer answers it with its 410 RECONCILE
// body, which carries the protocol, epoch, boot, head and serving format the
// checks need and no records, where the follower's own cursor (E.0 on a
// fresh node) would pull up to MaxRecords of them just to be looked at. The
// 410 changes nothing on the writer, and a stalled or closed journal still
// answers 503, which is a failure here as in the poll.
func (f *Follower) checkWriter(ctx context.Context) error {
	ahead := journal.Position{Epoch: f.o.Epoch(), Seq: math.MaxUint64}
	a, status, err := f.journalCall(ctx, ahead, 0)
	if err != nil {
		return err
	}
	_, _, _, err = f.accept(a, status, false)
	return err
}

// syncOne is one round of u outside the queue, holding u's apply against
// the workers; ran is false while a worker holds it.
func (f *Follower) syncOne(ctx context.Context, u units.Unit) (outcome, bool) {
	key := item{unit: u.Name}.key()
	f.mu.Lock()
	if _, busy := f.held[key]; busy {
		f.mu.Unlock()
		return outcome{}, false
	}
	f.held[key] = 0
	hold := f.hold
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		delete(f.held, key)
		// A worker that met the unit while it was held here dropped its
		// item: a unit still pending is queued again.
		if p := f.pending[u.Name]; p != nil {
			f.pushUnitLocked(p)
		}
		f.broadcastLocked()
		f.mu.Unlock()
	}()
	if hold {
		return outcome{err: errHold}, true
	}
	if u.Kind == units.Site {
		if out := f.tightenPhase(ctx, u); out.err != nil {
			return out, true
		}
	}
	return f.apply(ctx, u), true
}
