package httpapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/ittrail/sitebin.io/internal/analytics"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/store"
)

// The hits queue: a cluster follower's view counts and analytics hits on
// their way to the writer, which alone writes stats.json and day files.
//
// A follower decides what counts exactly as a single instance does (authz,
// the beacon), then hands the view or the raw hit to its queue instead of
// the store or the recorder. The queue encodes each hit itself with the
// writer's salt of the day (analytics.Recorder.Encode), so what leaves the
// node is an analytics.Line: never the visitor's address or user agent. A
// raw hit holds them only while it waits in the queue for its salt.
//
// The writer applies a batch once per (peer, boot, seq) and skips what it
// would not record itself now (AcceptHits): the follower's copy may lag.
// Everything here is best effort: a full queue, a refused batch or a
// restart costs statistics, never an answer to a visitor.

const (
	hitsEvery      = time.Second      // a round of the queue
	hitsBatchLines = 256              // a batch's most lines; that many new hits wake a round
	hitsQueueMax   = 8192             // each bound: raw hits, encoded lines, sites with views
	maxHitsBody    = 4 << 20          // a batch's body
	hitsSaltAsk    = 10 * time.Second // the shortest gap between two asks for one date's salt
	hitsLastSend   = 2 * time.Second  // the last send when the queue stops
)

const (
	hitsCallTimeout = 10 * time.Second // each HitsSalt and SendHits
	hitsRetryMin    = time.Second      // the first wait after a failed send
	hitsRetryMax    = time.Minute      // the longest wait between two sends
	hitsLogEvery    = time.Minute      // drops and failures are logged at most this often
	maxBatchViews   = 1 << 20          // a site's views in one batch
	maxHitsBoot     = 64               // a batch's boot, in bytes
	hitsSaltSize    = 32               // analytics' salt size: Encode takes no other
)

// hitsBatch is what a follower sends the writer, as JSON.
type hitsBatch struct {
	Boot  string           `json:"boot"` // random per process
	Seq   uint64           `json:"seq"`  // 1, 2, …; one batch in flight, retried unchanged
	Views map[string]int   `json:"views,omitempty"`
	Lines []analytics.Line `json:"lines,omitempty"`
}

// hitsDrops counts what the queue dropped, by why.
type hitsDrops struct {
	raw     int64 // hits that found the queue full
	views   int64 // views that found the sites full, or their site at maxBatchViews
	lines   int64 // encoded lines that found the lines full
	expired int64 // hits whose date's salt is past its life
	failed  int64 // hits Encode failed on
	refused int64 // lines and views of batches the writer refused
	idle    int64 // hits and views that came while Run was not running
	unsent  int64 // raw hits, lines and views still waiting when Run ended
}

func (d hitsDrops) sum() int64 {
	return d.raw + d.views + d.lines + d.expired + d.failed + d.refused + d.idle + d.unsent
}

// errHitExpired is the queue's salt answer for a date whose salt is past
// its life: the hit can no longer be counted anywhere.
var errHitExpired = errors.New("httpapi: the hit's date is past its salt's life")

// errHitsNotWriter answers AcceptHits and WriterSalt on a follower: not a
// refusal of the batch, so its sender tries again.
var errHitsNotWriter = errors.New("httpapi: this node is not the writer")

// hitsQueue is a follower's queue (see the top of the file). View and Hit
// never block beyond a short lock; one goroutine, Run, does everything
// else. They queue only while Run runs: before it starts and once it
// ended they drop and count, so a raw hit, which holds a visitor's address
// and user agent, never waits in memory with nothing to send it.
type hitsQueue struct {
	rec   *analytics.Recorder // encodes; on a follower it never stores
	salts *analytics.Salts    // the node's own, read-only: a replicated salt
	link  ext.ClusterHits
	now   func() time.Time
	log   *slog.Logger
	boot  string
	wake  chan struct{}

	mu      sync.Mutex
	running bool            // Run runs: View and Hit queue (start, stop)
	raw     []analytics.Hit // waiting to be encoded: new, and held for their salt
	nraw    int             // raw hits in the queue, those Run is encoding included
	fresh   int             // raw hits added since Run last took them
	views   map[string]int
	drops   hitsDrops
	// The idle WARN (dropIdle): when it was last logged, and the idle drops
	// since then.
	idleLogged   time.Time
	idleUnlogged int64

	// Run's own, one goroutine.
	lines   []analytics.Line
	known   map[string][]byte    // date → the writer's salt, asked for
	wanted  map[string]struct{}  // dates a hit waits for
	asked   map[string]time.Time // date → the last ask
	seq     uint64               // the last seq given to a batch
	flight  []byte               // the batch being sent, unchanged until it is held or refused
	fLines  int                  // the lines and views in flight, for the counts
	fViews  int64
	retry   time.Duration // the last wait after a failed send
	nextTry time.Time     // no send before this
	logged  hitsDrops     // the drops already logged
	lastLog map[string]time.Time
}

// newHitsQueue is a follower's queue. rec encodes and salts is the node's
// own salt store, read-only on a follower, where a replicated salt is found
// first. now is the queue's clock.
func newHitsQueue(rec *analytics.Recorder, salts *analytics.Salts, link ext.ClusterHits, now func() time.Time, log *slog.Logger) *hitsQueue {
	b := make([]byte, 16)
	rand.Read(b) // never fails (crypto/rand)
	return &hitsQueue{
		rec: rec, salts: salts, link: link, now: now, log: log,
		boot:    hex.EncodeToString(b),
		wake:    make(chan struct{}, 1),
		views:   map[string]int{},
		known:   map[string][]byte{},
		wanted:  map[string]struct{}{},
		asked:   map[string]time.Time{},
		lastLog: map[string]time.Time{},
	}
}

// View counts one view of the site viewID. It never blocks; a view that
// comes while Run is not running, finds hitsQueueMax sites waiting, or its
// site at maxBatchViews, is dropped and counted; one while Run is not
// running is also logged (dropIdle).
func (q *hitsQueue) View(viewID string) {
	q.mu.Lock()
	if !q.running {
		n, due := q.dropIdle()
		q.mu.Unlock()
		q.warnIdle(n, due)
		return
	}
	defer q.mu.Unlock()
	n, ok := q.views[viewID]
	if (!ok && len(q.views) >= hitsQueueMax) || n >= maxBatchViews {
		q.drops.views++
		return
	}
	q.views[viewID] = n + 1
}

// Hit queues a raw hit. It never blocks; a hit that comes while Run is not
// running, or finds hitsQueueMax raw hits waiting, is dropped and counted;
// one while Run is not running is also logged (dropIdle). A hit without a
// time gets the queue's now. Its page check runs once, at
// the first encode, however long the hit then waits for its salt.
func (q *hitsQueue) Hit(h analytics.Hit) {
	if h.Time.IsZero() {
		h.Time = q.now()
	}
	if pc := h.PageCheck; pc != nil {
		var done, ok bool
		h.PageCheck = func() bool { // only Run calls it
			if !done {
				ok, done = pc(), true
			}
			return ok
		}
	}
	q.mu.Lock()
	if !q.running {
		n, due := q.dropIdle()
		q.mu.Unlock()
		q.warnIdle(n, due)
		return
	}
	if q.nraw >= hitsQueueMax {
		q.drops.raw++
		q.mu.Unlock()
		return
	}
	q.raw = append(q.raw, h)
	q.nraw++
	q.fresh++
	wake := q.fresh == hitsBatchLines
	q.mu.Unlock()
	if wake {
		q.poke()
	}
}

// dropIdle counts a view or hit that came while Run was not running, under
// q.mu, and says when the idle WARN is due: at its first drop and then at
// most once a minute (hitsLogEvery), with n the drops since the last one.
// Run's own drop log only runs while Run does, so without this a queue that
// never started — serve() not running RunHits — would lose every view and
// hit of the follower without a word.
func (q *hitsQueue) dropIdle() (n int64, due bool) {
	q.drops.idle++
	q.idleUnlogged++
	now := q.now()
	if t := q.idleLogged; !t.IsZero() && !now.Before(t) && now.Sub(t) < hitsLogEvery {
		return 0, false
	}
	n, q.idleUnlogged, q.idleLogged = q.idleUnlogged, 0, now
	return n, true
}

// warnIdle logs dropIdle's WARN, after q.mu is released: counts only, never
// a site, an address or a user agent.
func (q *hitsQueue) warnIdle(n int64, due bool) {
	if due {
		q.log.Warn("analytics: this follower's statistics are dropped because its hits queue is not running", "dropped", n)
	}
}

// poke wakes Run for a round now.
func (q *hitsQueue) poke() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// Run sends the queue to the writer: a round every hitsEvery, or as soon as
// hitsBatchLines new hits wait. View and Hit queue only while it runs. When
// ctx ends it stops them queueing, sends once more, for at most
// hitsLastSend, drops what is still waiting, and returns. A second Run
// while one runs returns at once.
func (q *hitsQueue) Run(ctx context.Context) {
	if !q.start() {
		return
	}
	tick := time.NewTicker(hitsEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			q.stop()
			q.last()
			return
		case <-tick.C:
		case <-q.wake:
		}
		q.round(ctx)
	}
}

// start lets View and Hit queue, as Run does first; it reports false when
// the queue already runs.
func (q *hitsQueue) start() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.running {
		return false
	}
	q.running = true
	return true
}

// stop makes View and Hit drop and count from now on. Under the same lock
// they queue under, so every hit is either in the queue the last round
// takes, or dropped.
func (q *hitsQueue) stop() {
	q.mu.Lock()
	q.running = false
	q.mu.Unlock()
}

// round is one round of Run: encode what has a salt, ask for the salts
// hits wait for (and encode again when one came), send one batch, and log
// the drops.
func (q *hitsQueue) round(ctx context.Context) {
	q.pruneSalts()
	q.encode()
	if q.askSalts(ctx) {
		q.encode()
	}
	q.send(ctx, false)
	q.logDrops()
}

// last is the round when Run's context ended, after stop, within
// hitsLastSend all told: a round whose one send goes out whatever the
// retry wait. What is still waiting then is dropped — the raw hits with
// their addresses and user agents, the lines, the views, the batch in
// flight — and counted (unsent) and logged by counts.
func (q *hitsQueue) last() {
	ctx, cancel := context.WithTimeout(context.Background(), hitsLastSend)
	defer cancel()
	q.encode()
	if q.askSalts(ctx) {
		q.encode()
	}
	q.send(ctx, true)
	lines := int64(len(q.lines) + q.fLines)
	clear(q.lines)
	q.lines, q.flight, q.fLines = nil, nil, 0
	q.mu.Lock()
	raw, views := int64(q.nraw), q.fViews
	for _, v := range q.views {
		views += int64(v)
	}
	clear(q.raw)
	q.raw, q.nraw, q.fresh, q.fViews = nil, 0, 0, 0
	q.views = map[string]int{}
	q.drops.unsent += raw + lines + views
	q.mu.Unlock()
	q.logDrops()
	if raw+lines+views > 0 {
		q.log.Warn("analytics: statistics not sent to the writer at shutdown, dropped", "raw", raw, "lines", lines, "views", views)
	}
}

// encode turns every raw hit whose salt is known into a line. A hit waiting
// for its salt stays, in its place; one that does not count, or whose date
// is past its salt's life, is dropped. The hits' addresses and user agents
// go with them.
func (q *hitsQueue) encode() {
	clear(q.wanted) // the dates of the hits held below, and only those
	q.mu.Lock()
	hits := q.raw
	q.raw, q.fresh = nil, 0
	q.mu.Unlock()
	if len(hits) == 0 {
		return
	}
	type answer struct {
		salt []byte
		err  error
	}
	got := map[string]answer{} // one lookup per date and round
	salt := func(date string) ([]byte, error) {
		a, ok := got[date]
		if !ok {
			a.salt, a.err = q.salt(date)
			got[date] = a
		}
		return a.salt, a.err
	}
	var held []analytics.Hit
	var d hitsDrops
	for i := range hits {
		l, err := q.rec.Encode(hits[i], salt)
		switch {
		case err == nil:
			if len(q.lines) >= hitsQueueMax {
				d.lines++
			} else {
				q.lines = append(q.lines, l)
			}
		case errors.Is(err, analytics.ErrNoSalt):
			held = append(held, hits[i])
		case errors.Is(err, analytics.ErrNotCounted):
		case errors.Is(err, errHitExpired):
			d.expired++
		default:
			d.failed++
		}
	}
	clear(hits)
	q.mu.Lock()
	q.raw = append(held, q.raw...)
	q.nraw -= len(hits) - len(held)
	q.drops.lines += d.lines
	q.drops.expired += d.expired
	q.drops.failed += d.failed
	q.mu.Unlock()
}

// salt is a hit's salt for Encode: none for a date past its salt's life;
// else the node's own, which only a replicated one can be (Lookup never
// makes a salt, whether or not the store is read-only); else the one the
// writer gave; else the date is wanted and the hit waits (ErrNoSalt).
func (q *hitsQueue) salt(date string) ([]byte, error) {
	if analytics.SaltExpired(date, q.now()) {
		return nil, errHitExpired
	}
	if b, ok := q.salts.Lookup(date); ok {
		return b, nil
	}
	if b, ok := q.known[date]; ok {
		return b, nil
	}
	q.wanted[date] = struct{}{}
	return nil, analytics.ErrNoSalt
}

// askSalts asks the writer for each wanted date's salt, at most once per
// date per hitsSaltAsk, and reports whether one came. An answer that is not
// a 32-byte salt is an error: not kept, asked again later.
func (q *hitsQueue) askSalts(ctx context.Context) bool {
	now := q.now()
	came := false
	for date := range q.wanted {
		if t, ok := q.asked[date]; ok && !now.Before(t) && now.Sub(t) < hitsSaltAsk {
			continue
		}
		q.asked[date] = now
		c, cancel := context.WithTimeout(ctx, hitsCallTimeout)
		b, err := q.link.HitsSalt(c, date)
		cancel()
		if err == nil && len(b) != hitsSaltSize {
			err = fmt.Errorf("the answer is %d bytes, not a salt", len(b))
		}
		if err != nil {
			q.warn("salt", "analytics: the writer's salt could not be had; the day's hits wait", "date", date, "err", err)
			continue
		}
		q.known[date] = bytes.Clone(b)
		delete(q.wanted, date)
		came = true
	}
	return came
}

// pruneSalts forgets the salts, and the asks, of dates past their salt's
// life, as every node prunes its salts (analytics.SaltExpired).
func (q *hitsQueue) pruneSalts() {
	now := q.now()
	for date := range q.known {
		if analytics.SaltExpired(date, now) {
			delete(q.known, date)
		}
	}
	for date := range q.asked {
		if analytics.SaltExpired(date, now) {
			delete(q.asked, date)
		}
	}
}

// send sends the batch in flight, or a new one, unless the retry wait is
// not over (the last send ignores it). Held: the next batch takes the next
// seq. Refused (ext.ErrBadBatch): dropped and counted, and the next batch
// takes the next seq. Any other error: the same bytes again after a wait
// that doubles from 1 s to 60 s.
func (q *hitsQueue) send(ctx context.Context, last bool) {
	if q.flight == nil && !q.build() {
		return
	}
	if !last && q.now().Before(q.nextTry) {
		return
	}
	c, cancel := context.WithTimeout(ctx, hitsCallTimeout)
	err := q.link.SendHits(c, q.flight)
	cancel()
	switch {
	case err == nil:
	case errors.Is(err, ext.ErrBadBatch):
		q.mu.Lock()
		q.drops.refused += int64(q.fLines) + q.fViews
		q.mu.Unlock()
		q.warn("refused", "analytics: the writer refused a statistics batch, dropped", "seq", q.seq, "lines", q.fLines, "views", q.fViews, "err", err)
	default:
		q.retry = min(max(2*q.retry, hitsRetryMin), hitsRetryMax)
		q.nextTry = q.now().Add(q.retry)
		q.warn("send", "analytics: statistics not sent to the writer, retrying", "seq", q.seq, "retry_in", q.retry, "err", err)
		return
	}
	q.flight, q.fLines, q.fViews = nil, 0, 0
	q.retry, q.nextTry = 0, time.Time{}
	if len(q.lines) >= hitsBatchLines {
		q.poke()
	}
}

// build makes the next batch, the one in flight: at most hitsBatchLines of
// the waiting lines, fewer when they would not fit maxHitsBody, and every
// waiting view. It reports false when nothing waits.
func (q *hitsQueue) build() bool {
	q.mu.Lock()
	views := q.views
	if len(views) > 0 {
		q.views = map[string]int{}
	}
	q.mu.Unlock()
	n := min(len(q.lines), hitsBatchLines)
	if n == 0 && len(views) == 0 {
		return false
	}
	var nviews int64
	for _, v := range views {
		nviews += int64(v)
	}
	q.seq++
	b := hitsBatch{Boot: q.boot, Seq: q.seq, Views: views}
	for {
		b.Lines = q.lines[:n]
		body, err := encodeHitsBatch(b)
		if err != nil { // a record that is not JSON, which Encode never makes
			q.mu.Lock()
			q.drops.failed += int64(n) + nviews
			q.mu.Unlock()
			q.lines = append(q.lines[:0], q.lines[n:]...)
			return false
		}
		if len(body) <= maxHitsBody || n <= 1 {
			q.flight = body
			break
		}
		n /= 2
	}
	q.fLines, q.fViews = n, nviews
	q.lines = append(q.lines[:0], q.lines[n:]...)
	return true
}

// encodeHitsBatch is the batch's JSON, with no HTML escaping: a record's
// "<" stays one byte.
func encodeHitsBatch(b hitsBatch) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(b); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// logDrops logs what was dropped since the last time, by counts only, at
// most once a minute.
func (q *hitsQueue) logDrops() {
	q.mu.Lock()
	d := q.drops
	q.mu.Unlock()
	if d.sum() == q.logged.sum() || !q.due("drops") {
		return
	}
	l := q.logged
	q.log.Warn("analytics: statistics for the writer dropped",
		"raw", d.raw-l.raw, "views", d.views-l.views, "lines", d.lines-l.lines,
		"expired", d.expired-l.expired, "failed", d.failed-l.failed, "refused", d.refused-l.refused,
		"idle", d.idle-l.idle, "unsent", d.unsent-l.unsent, "total", d.sum())
	q.logged = d
}

// warn logs msg at most once a minute for each kind.
func (q *hitsQueue) warn(kind, msg string, args ...any) {
	if q.due(kind) {
		q.log.Warn(msg, args...)
	}
}

// due reports whether a log line of kind may be written now, and if so
// takes the minute.
func (q *hitsQueue) due(kind string) bool {
	now := q.now()
	if t, ok := q.lastLog[kind]; ok && !now.Before(t) && now.Sub(t) < hitsLogEvery {
		return false
	}
	q.lastLog[kind] = now
	return true
}

// RunHits runs the follower's hits queue until ctx ends; it returns at once
// on a node without one (a single instance, the writer, a follower without
// a statistics link). Only while it runs does a follower queue its views and
// hits: before it starts and after it returned they are dropped and counted,
// as on a follower without a statistics link.
func (a *API) RunHits(ctx context.Context) {
	if a.hits == nil {
		return
	}
	a.hits.Run(ctx)
}

// addHit is where a counted analytics hit goes: a follower's queue (which
// drops it unless RunHits runs), nowhere on a follower without a statistics
// link, else the recorder.
func (a *API) addHit(h analytics.Hit) {
	if a.follower() {
		if a.hits != nil {
			a.hits.Hit(h)
		}
		return
	}
	a.analytics.Add(h)
}

// addView is where a view countView decided to count goes: a follower's
// queue (which drops it unless RunHits runs), nowhere on a follower without
// a statistics link, else stats.json.
func (a *API) addView(site *store.Site) {
	if a.follower() {
		if a.hits != nil {
			a.hits.View(site.ViewID)
		}
		return
	}
	a.st.RecordView(site)
}

// hitsMark is the last batch AcceptHits applied of a peer.
type hitsMark struct {
	boot string
	seq  uint64
}

// AcceptHits is the writer's side of a follower's batch (ext.HitsHost). A
// batch it cannot trust is refused whole, before anything is applied,
// with an error wrapping ext.ErrBadBatch: one over maxHitsBody, that does
// not parse, over a bound, with a view count outside 1..maxBatchViews or a
// line analytics.CheckLine refuses. A batch already applied — the same
// boot, a seq not above the last — is nil and applies nothing; the mark is
// in memory, so after a restart one retried batch may count twice:
// statistics only.
//
// The writer's current answer decides what is applied: of each site
// it has, the views when TrackViews is on and the site is neither locked
// nor expired, the lines its own collection would record now (see
// lineCountsNow: its settings, the address, the mode, the excludes). The
// rest is skipped, never refused; a site it does not have is never
// created.
func (a *API) AcceptHits(peer string, body []byte) error {
	if a.follower() {
		return errHitsNotWriter
	}
	b, err := decodeHitsBatch(body)
	if err != nil {
		return err
	}
	if !a.markHits(peer, b.Boot, b.Seq) {
		return nil
	}
	now := time.Now()
	sites := map[string]*store.Site{}
	load := func(viewID string) *store.Site {
		site, ok := sites[viewID]
		if !ok {
			site, _ = a.st.ByViewID(viewID) // nil: not here (or not readable)
			if site != nil && site.Meta.Expired(now) {
				site = nil
			}
			sites[viewID] = site
		}
		return site
	}
	if a.cfg.TrackViews {
		for viewID, n := range b.Views {
			if site := load(viewID); site != nil && !site.Meta.IsLocked() {
				a.st.RecordViews(site, n)
			}
		}
	}
	for _, l := range b.Lines {
		if site := load(l.ViewID); site != nil && a.lineCountsNow(site, l) {
			a.analytics.AddLine(l)
		}
	}
	return nil
}

// badBatch is AcceptHits's refusal, saying why: never a value of the batch.
func badBatch(why string) error {
	return fmt.Errorf("%w: %s", ext.ErrBadBatch, why)
}

// decodeHitsBatch parses and checks a batch, whole, before any of it is
// applied.
func decodeHitsBatch(body []byte) (hitsBatch, error) {
	if len(body) > maxHitsBody {
		return hitsBatch{}, badBatch("over 4 MiB")
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	var b hitsBatch
	if err := dec.Decode(&b); err != nil {
		return hitsBatch{}, badBatch("not JSON of a batch")
	}
	if _, err := dec.Token(); err != io.EOF {
		return hitsBatch{}, badBatch("more than one value")
	}
	switch {
	case b.Boot == "" || len(b.Boot) > maxHitsBoot:
		return hitsBatch{}, badBatch("no boot, or one over 64 bytes")
	case b.Seq == 0:
		return hitsBatch{}, badBatch("seq 0")
	case len(b.Lines) > hitsBatchLines:
		return hitsBatch{}, badBatch("over 256 lines")
	case len(b.Views) > hitsQueueMax:
		return hitsBatch{}, badBatch("views of over 8192 sites")
	}
	for viewID, n := range b.Views {
		if !ids.ValidID(viewID) {
			return hitsBatch{}, badBatch("views of a bad view id")
		}
		if n < 1 || n > maxBatchViews {
			return hitsBatch{}, badBatch("a view count outside 1..1<<20")
		}
	}
	for i, l := range b.Lines {
		if err := analytics.CheckLine(l); err != nil {
			return hitsBatch{}, badBatch(fmt.Sprintf("line %d: %v", i, err))
		}
	}
	return b, nil
}

// markHits records (boot, seq) as the peer's last applied batch, and
// reports false when it, or a later one of the same boot, already was.
func (a *API) markHits(peer, boot string, seq uint64) bool {
	a.hitsMu.Lock()
	defer a.hitsMu.Unlock()
	if m, ok := a.hitsSeen[peer]; ok && m.boot == boot && seq <= m.seq {
		return false
	}
	if a.hitsSeen == nil {
		a.hitsSeen = map[string]hitsMark{}
	}
	a.hitsSeen[peer] = hitsMark{boot, seq}
	return true
}

// lineFacts are what of a line's record decides whether the writer counts
// it now.
type lineFacts struct {
	K string `json:"k"`
	S string `json:"s"`
	A string `json:"a"`
	P string `json:"p"`
}

// lineCountsNow reports whether the writer's own collection would record
// the line now: analytics in effect for the site (its settings, the
// instance switch, the plan, not locked), and analyticsHitCounts — the
// mode, the address, the excludes — asked of the record's kind, source,
// address and path (linePaths).
func (a *API) lineCountsNow(site *store.Site, l analytics.Line) bool {
	if !a.analyticsInEffect(site) {
		return false
	}
	var f lineFacts
	if json.Unmarshal(l.Record, &f) != nil {
		return false
	}
	return analyticsHitCounts(site.Meta.Analytics, f.A, f.K, f.S, linePaths(f.P, f.A, l.ViewID)...)
}

// linePaths are the spellings of a record's path the follower matched the
// excludes against: the decoded path (requestPath of the record's raw path,
// which CleanPath only cut at "?" or "#" and at 300 bytes), and within the
// site below the mount the address names (host/path) and below the site's
// path view. A path cut inside a %XX escape is matched as what it holds
// before it. A record without a path (a form event with no page) has none.
func linePaths(p, addr, viewID string) []string {
	if p == "" {
		return nil
	}
	if i := strings.LastIndexByte(p, '%'); i >= 0 && i >= len(p)-2 {
		p = p[:i]
	}
	full := requestPath(p)
	paths := []string{full}
	if _, mount, ok := strings.Cut(addr, "/"); ok {
		paths = append(paths, underMount(full, "/"+mount))
	}
	if pv := "/v/" + viewID; withinMount(full, pv) {
		paths = append(paths, underMount(full, pv))
	}
	return paths
}

// WriterSalt is the writer's salt of date for a follower (ext.HitsHost's
// Salt), made here when missing: only for UTC yesterday, today and
// tomorrow, the dates a site's local day can be now, and never one past
// its life. Any other date, or anything that is not one, is an error
// wrapping analytics.ErrNoSalt.
func (a *API) WriterSalt(date string) ([]byte, error) {
	return a.writerSaltAt(date, time.Now())
}

// writerSaltAt is WriterSalt at now.
func (a *API) writerSaltAt(date string, now time.Time) ([]byte, error) {
	if a.follower() {
		return nil, errHitsNotWriter
	}
	const layout = "2006-01-02"
	if t, err := time.Parse(layout, date); err != nil || t.Format(layout) != date {
		return nil, fmt.Errorf("httpapi: not a date: %w", analytics.ErrNoSalt)
	}
	now = now.UTC()
	switch date {
	case now.AddDate(0, 0, -1).Format(layout), now.Format(layout), now.AddDate(0, 0, 1).Format(layout):
	default:
		return nil, fmt.Errorf("httpapi: no salt is made for %s: %w", date, analytics.ErrNoSalt)
	}
	if analytics.SaltExpired(date, now) {
		return nil, fmt.Errorf("httpapi: the salt of %s is past its life: %w", date, analytics.ErrNoSalt)
	}
	return a.analyticsSalts.For(date)
}
