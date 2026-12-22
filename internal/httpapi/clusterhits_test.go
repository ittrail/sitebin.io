package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/analytics"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/storetest"
)

// The hits queue: a follower's view counts and analytics hits reach the
// writer once, without an IP address or a user agent.

// firefoxUA is a desktop Firefox on Linux: none of it may leave the node.
const firefoxUA = "Mozilla/5.0 (X11; Linux x86_64; rv:140.0) Gecko/20100101 Firefox/140.0"

// visitorTraces are the pieces of the visitor's address and browser that a
// batch must never hold. The browser's and the system's names ("Firefox",
// "Linux") are what a record keeps of them, so they are not here.
var visitorTraces = []string{"203.0.113", firefoxUA, "Firefox/140", "x86_64", "rv:140", "Gecko/", navUA, "Chrome/130", "Win64"}

// salt32 is a salt of the one size Encode takes.
var salt32 = bytes.Repeat([]byte{7}, 32)

// sendCall is one SendHits call: the batch, and the context it came with.
type sendCall struct {
	batch    []byte
	at       time.Time
	deadline time.Time // zero: none
	ctxErr   error     // the context's error when the call came
}

// fakeHitsNode is fakeRouterNode with a statistics link. HitsSalt and
// SendHits record their calls, fail on demand, and otherwise hand to the
// writer's API when there is one: HitsSalt to WriterSalt, SendHits to
// AcceptHits as peer "node-b". Without a writer HitsSalt answers salt and
// SendHits keeps the batch.
type fakeHitsNode struct {
	*fakeRouterNode
	writer *API

	mu        sync.Mutex
	salt      []byte  // HitsSalt's answer without a writer
	saltErr   error   // HitsSalt fails with it while it is set
	sendErrs  []error // SendHits's next answers, in order
	sendFail  error   // SendHits fails with it while it is set, after sendErrs
	block     bool    // SendHits waits for its context to end
	release   chan struct{}
	saltCalls []string
	sends     []sendCall
}

func (n *fakeHitsNode) HitsSalt(ctx context.Context, date string) ([]byte, error) {
	n.mu.Lock()
	n.saltCalls = append(n.saltCalls, date)
	salt, err, w := n.salt, n.saltErr, n.writer
	n.mu.Unlock()
	switch {
	case err != nil:
		return nil, err
	case w != nil:
		return w.WriterSalt(date)
	}
	return bytes.Clone(salt), nil
}

func (n *fakeHitsNode) SendHits(ctx context.Context, batch []byte) error {
	dl, _ := ctx.Deadline()
	n.mu.Lock()
	n.sends = append(n.sends, sendCall{batch: bytes.Clone(batch), at: time.Now(), deadline: dl, ctxErr: ctx.Err()})
	var err error
	if len(n.sendErrs) > 0 {
		err, n.sendErrs = n.sendErrs[0], n.sendErrs[1:]
	} else {
		err = n.sendFail
	}
	block, release, w := n.block, n.release, n.writer
	n.mu.Unlock()
	if block {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-release:
			return errors.New("released")
		}
	}
	if err != nil {
		return err
	}
	if w != nil {
		return w.AcceptHits("node-b", batch)
	}
	return nil
}

// set changes the node's answers under its lock.
func (n *fakeHitsNode) set(fn func(n *fakeHitsNode)) {
	n.mu.Lock()
	defer n.mu.Unlock()
	fn(n)
}

// takeSends returns the SendHits calls so far and forgets them.
func (n *fakeHitsNode) takeSends() []sendCall {
	n.mu.Lock()
	defer n.mu.Unlock()
	s := n.sends
	n.sends = nil
	return s
}

// takeSaltCalls returns the dates HitsSalt was asked so far and forgets them.
func (n *fakeHitsNode) takeSaltCalls() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	c := n.saltCalls
	n.saltCalls = nil
	return c
}

// fakeClock is a queue's clock that moves only when a test moves it.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// unitQueue is a hits queue on its own: a recorder that stores nothing, a
// follower's read-only salts with none on disk, the link, a clock that
// moves only when the test moves it, and a log the test reads. It runs, as
// Run starts it, and the test drives its rounds (round).
func unitQueue(t *testing.T, link *fakeHitsNode) (*hitsQueue, *fakeClock, *lockedBuffer) {
	t.Helper()
	clock := &fakeClock{t: time.Now()}
	q, buf := unitQueueAt(t, link, clock.now)
	if !q.start() {
		t.Fatal("a new queue already ran")
	}
	return q, clock, buf
}

// unitQueueAt is unitQueue on the clock now, not running: Run starts it.
func unitQueueAt(t *testing.T, link *fakeHitsNode, now func() time.Time) (*hitsQueue, *lockedBuffer) {
	t.Helper()
	dir := t.TempDir()
	salts := analytics.NewSalts(dir)
	salts.SetReadOnly(func() bool { return true })
	rec := analytics.NewRecorder(analytics.RecorderConfig{
		Salts:    salts,
		WithSite: func(string, func(string) error) (bool, error) { return false, nil },
	})
	buf := &lockedBuffer{}
	q := newHitsQueue(rec, salts, link, now, slog.New(slog.NewTextHandler(buf, nil)))
	t.Cleanup(func() {
		if _, err := os.Stat(filepath.Join(dir, "analytics")); !os.IsNotExist(err) {
			t.Errorf("the queue's node has analytics/: %v", err)
		}
	})
	return q, buf
}

// testHit is a server page view of viewID at at, from 203.0.113.7 in Firefox.
func testHit(viewID string, at time.Time) analytics.Hit {
	return analytics.Hit{
		Time: at, ViewID: viewID, Kind: "p", Source: "srv",
		Address: viewID + ".sitebin.example", RawPath: "/",
		IP: "203.0.113.7", UA: firefoxUA,
	}
}

// decodeBatch parses a batch as the writer would.
func decodeBatch(t *testing.T, b []byte) hitsBatch {
	t.Helper()
	var hb hitsBatch
	if err := json.Unmarshal(b, &hb); err != nil {
		t.Fatalf("batch: %v\n%s", err, b)
	}
	return hb
}

// lineRecord is the record a line carries.
func lineRecord(t *testing.T, l analytics.Line) analytics.Record {
	t.Helper()
	var r analytics.Record
	if err := json.Unmarshal(l.Record, &r); err != nil {
		t.Fatalf("record: %v\n%s", err, l.Record)
	}
	return r
}

// noTraces fails the test when b holds any piece of the visitor's address
// or browser.
func noTraces(t *testing.T, what string, b []byte) {
	t.Helper()
	for _, s := range visitorTraces {
		if bytes.Contains(b, []byte(s)) {
			t.Errorf("%s holds %q:\n%s", what, s, b)
		}
	}
}

// copySite copies the site's folder into to's data dir, as replication
// would: the writer and the follower hold the same site.
func copySite(t *testing.T, site *store.Site, to *env) *store.Site {
	t.Helper()
	dst := filepath.Join(to.st.Root(), "sites", site.ViewID)
	err := filepath.WalkDir(site.Dir(), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(site.Dir(), p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := to.st.ByViewID(site.ViewID)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// hitsPair is hitsPairIdle whose follower queue runs, as Run starts it,
// for a test that drives its rounds itself (round), deterministically.
func hitsPair(t *testing.T, s store.Analytics) (f, w *env, site, wsite *store.Site, node *fakeHitsNode) {
	t.Helper()
	f, w, site, wsite, node = hitsPairIdle(t, s)
	if !f.api.hits.start() {
		t.Fatal("the queue already ran")
	}
	return f, w, site, wsite, node
}

// waitRunning waits, at most 5 s, until Run has started q.
func waitRunning(t *testing.T, q *hitsQueue) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		q.mu.Lock()
		r := q.running
		q.mu.Unlock()
		if r {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("Run did not start")
		}
		time.Sleep(time.Millisecond)
	}
}

// hitsPairIdle is a follower and its writer, each with a data dir of its
// own. The follower's site collects with s; the writer holds a copy of it.
// The follower's salts are read-only, as serve() makes them, and its
// statistics link hands to the writer's API. Its queue is not running.
func hitsPairIdle(t *testing.T, s store.Analytics) (f, w *env, site, wsite *store.Site, node *fakeHitsNode) {
	t.Helper()
	f, site = collectSite(t)
	collecting(t, f, site, s)
	site, _ = f.st.ByViewID(site.ViewID)
	w = newEnv(t, nil)
	wsite = copySite(t, site, w)
	f.api.AnalyticsSalts().SetReadOnly(func() bool { return true })
	node = &fakeHitsNode{fakeRouterNode: newFakeRouterNode(true, true), writer: w.api}
	f.api.SetCluster(node)
	if f.api.hits == nil {
		t.Fatal("a follower with a statistics link has no hits queue")
	}
	return f, w, site, wsite, node
}

// oneOf reports whether date is the UTC date of since or of now (a test
// that runs over midnight).
func oneOf(date string, since time.Time) bool {
	return date == analytics.LocalDate(since, time.UTC) || date == analytics.LocalDate(time.Now(), time.UTC)
}

// A page view on a follower: authz answers as ever, the view and the hit go
// into the queue, and one round sends them in one batch. The batch holds
// neither the visitor's address nor the browser's string, the follower
// writes nothing at all, and the writer stores both.
func TestFollowerQueuesPageViews(t *testing.T) {
	since := time.Now()
	f, w, site, wsite, node := hitsPair(t, store.Analytics{})
	before := storetest.Take(t, f.st.Root(), storetest.Options{})

	req := navReq(viewHost(site), "/about.html")
	req.Header.Set("User-Agent", firefoxUA)
	if rec := f.internal(t, req); rec.Code != 200 {
		t.Fatalf("authz on the follower = %d", rec.Code)
	}
	f.api.hits.round(context.Background())

	sends := node.takeSends()
	if len(sends) != 1 {
		t.Fatalf("%d batches sent, want 1", len(sends))
	}
	b := decodeBatch(t, sends[0].batch)
	if b.Boot == "" || b.Seq != 1 {
		t.Errorf("batch boot %q seq %d, want a boot and seq 1", b.Boot, b.Seq)
	}
	if len(b.Views) != 1 || b.Views[site.ViewID] != 1 {
		t.Errorf("batch views = %v, want %s: 1", b.Views, site.ViewID)
	}
	if len(b.Lines) != 1 || b.Lines[0].ViewID != site.ViewID || !oneOf(b.Lines[0].Date, since) {
		t.Fatalf("batch lines = %+v, want one of %s for today", b.Lines, site.ViewID)
	}
	if r := lineRecord(t, b.Lines[0]); r.K != "p" || r.S != "srv" || r.P != "/about.html" || r.B != "Firefox" || r.O != "Linux" || r.V == "" {
		t.Errorf("the line's record = %+v", r)
	}
	noTraces(t, "the batch", sends[0].batch)

	// The follower wrote nothing: no stats.json, no day file, no salt.
	f.api.AnalyticsRecorder().Flush()
	if diff := storetest.Diff(before, storetest.Take(t, f.st.Root(), storetest.Options{})); len(diff) != 0 {
		t.Errorf("the follower changed its data dir:\n%s", strings.Join(diff, "\n"))
	}
	for _, p := range []string{
		filepath.Join(site.Dir(), "stats.json"),
		analytics.DayFile(site.Dir(), b.Lines[0].Date),
		filepath.Join(f.st.Root(), "analytics", "salts"),
	} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s on the follower: %v", p, err)
		}
	}

	// The writer holds them: one view, one record.
	if v := w.st.Stats(wsite).Views; v != 1 {
		t.Errorf("the writer's views = %d, want 1", v)
	}
	if recs := analyticsRecords(t, w, wsite, since); len(recs) != 1 || recs[0].P != "/about.html" {
		t.Errorf("the writer's records = %+v, want the page view", recs)
	}
}

// With no salt of its own, the follower asks the writer once for the day's
// salt, and the visitor id is the writer's: what the writer would have made
// of the request itself. A second hit that day asks nothing.
func TestFollowerAsksTheWriterForTheSalt(t *testing.T) {
	f, w, site, _, node := hitsPair(t, store.Analytics{})
	nav := func() {
		req := navReq(viewHost(site), "/")
		req.Header.Set("User-Agent", firefoxUA)
		if rec := f.internal(t, req); rec.Code != 200 {
			t.Fatalf("authz on the follower = %d", rec.Code)
		}
		f.api.hits.round(context.Background())
	}

	nav()
	calls := node.takeSaltCalls()
	sends := node.takeSends()
	if len(sends) != 1 {
		t.Fatalf("%d batches sent, want 1", len(sends))
	}
	b := decodeBatch(t, sends[0].batch)
	if len(b.Lines) != 1 {
		t.Fatalf("batch lines = %+v", b.Lines)
	}
	date := b.Lines[0].Date
	if len(calls) != 1 || calls[0] != date {
		t.Fatalf("HitsSalt was asked %v, want once for %s", calls, date)
	}
	salt, err := w.api.AnalyticsSalts().For(date)
	if err != nil {
		t.Fatal(err)
	}
	want := analytics.VisitorID(salt, site.ViewID, "203.0.113.7", firefoxUA)
	if v := lineRecord(t, b.Lines[0]).V; v != want {
		t.Errorf("visitor id %q, want %q (the writer's salt)", v, want)
	}

	nav()
	if calls := node.takeSaltCalls(); len(calls) != 0 {
		t.Errorf("the second hit asked for %v", calls)
	}
	sends = node.takeSends()
	if len(sends) != 1 {
		t.Fatalf("%d batches sent for the second hit, want 1", len(sends))
	}
	if b := decodeBatch(t, sends[0].batch); len(b.Lines) != 1 || lineRecord(t, b.Lines[0]).V != want || b.Seq != 2 {
		t.Errorf("the second batch = seq %d %+v, want seq 2 and the same visitor", b.Seq, b.Lines)
	}
}

// While the writer's salt cannot be had, nothing is sent and the hits wait,
// up to hitsQueueMax: the next one is dropped and counted. The salt is asked
// again only after hitsSaltAsk, and once it comes the waiting hits go out,
// a batch a round.
func TestHitsWaitForTheSalt(t *testing.T) {
	link := &fakeHitsNode{saltErr: errors.New("the writer is away")}
	q, clock, _ := unitQueue(t, link)
	ctx := context.Background()
	id := ids.New()
	for range hitsQueueMax + 1 {
		q.Hit(testHit(id, clock.now()))
	}
	q.round(ctx)
	if s := link.takeSends(); len(s) != 0 {
		t.Fatalf("%d batches sent without a salt", len(s))
	}
	if c := link.takeSaltCalls(); len(c) != 1 {
		t.Fatalf("HitsSalt asked %v, want once", c)
	}
	q.mu.Lock()
	held, n, dropped := len(q.raw), q.nraw, q.drops.raw
	q.mu.Unlock()
	if held != hitsQueueMax || n != hitsQueueMax || dropped != 1 {
		t.Fatalf("held %d (counted %d), dropped %d; want %d held and 1 dropped", held, n, dropped, hitsQueueMax)
	}

	// Not asked again before hitsSaltAsk.
	clock.add(hitsSaltAsk - time.Second)
	q.round(ctx)
	if c := link.takeSaltCalls(); len(c) != 0 {
		t.Fatalf("HitsSalt asked again after %s: %v", hitsSaltAsk-time.Second, c)
	}

	link.set(func(n *fakeHitsNode) { n.saltErr, n.salt = nil, salt32 })
	clock.add(time.Second)
	q.round(ctx)
	if c := link.takeSaltCalls(); len(c) != 1 {
		t.Fatalf("HitsSalt asked %v after hitsSaltAsk, want once", c)
	}
	sends := link.takeSends()
	if len(sends) != 1 {
		t.Fatalf("%d batches sent once the salt came, want 1", len(sends))
	}
	total := len(decodeBatch(t, sends[0].batch).Lines)
	if total != hitsBatchLines {
		t.Fatalf("the first batch holds %d lines, want %d", total, hitsBatchLines)
	}
	for i := 0; i < 2*hitsQueueMax/hitsBatchLines && total < hitsQueueMax; i++ {
		q.round(ctx)
		for _, s := range link.takeSends() {
			total += len(decodeBatch(t, s.batch).Lines)
			noTraces(t, "a batch", s.batch)
		}
	}
	if total != hitsQueueMax {
		t.Errorf("%d lines sent, want %d", total, hitsQueueMax)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.raw) != 0 || q.nraw != 0 {
		t.Errorf("%d raw hits left (counted %d)", len(q.raw), q.nraw)
	}
}

// A salt the writer sends that is not 32 bytes is not one: it is not kept,
// the hits wait, and the salt is asked again after hitsSaltAsk.
func TestHitsSaltOf32BytesOnly(t *testing.T) {
	link := &fakeHitsNode{salt: bytes.Repeat([]byte{7}, 16)}
	q, clock, _ := unitQueue(t, link)
	ctx := context.Background()
	id := ids.New()
	q.Hit(testHit(id, clock.now()))
	q.round(ctx)
	if c := link.takeSaltCalls(); len(c) != 1 {
		t.Fatalf("HitsSalt asked %v, want once", c)
	}
	if s := link.takeSends(); len(s) != 0 {
		t.Fatalf("%d batches sent with a short salt", len(s))
	}
	if len(q.known) != 0 {
		t.Fatalf("a 16-byte salt was kept: %d", len(q.known))
	}
	q.round(ctx)
	if c := link.takeSaltCalls(); len(c) != 0 {
		t.Fatalf("HitsSalt asked again at once: %v", c)
	}

	link.set(func(n *fakeHitsNode) { n.salt = salt32 })
	clock.add(hitsSaltAsk)
	q.round(ctx)
	if c := link.takeSaltCalls(); len(c) != 1 {
		t.Fatalf("HitsSalt asked %v after hitsSaltAsk, want once", c)
	}
	sends := link.takeSends()
	if len(sends) != 1 {
		t.Fatalf("%d batches sent, want 1", len(sends))
	}
	b := decodeBatch(t, sends[0].batch)
	if len(b.Lines) != 1 || lineRecord(t, b.Lines[0]).V != analytics.VisitorID(salt32, id, "203.0.113.7", firefoxUA) {
		t.Errorf("the line = %+v, want one with the 32-byte salt's visitor id", b.Lines)
	}
}

// A batch that fails is sent again unchanged, after 1 s, then 2 s, ...: the
// writer applies each (boot, seq) once, so a hit or a view that came
// meanwhile waits for the next batch, which takes the next seq.
func TestHitsRetrySameSeq(t *testing.T) {
	down := errors.New("the writer is away")
	link := &fakeHitsNode{salt: salt32, sendErrs: []error{down, down}}
	q, clock, _ := unitQueue(t, link)
	ctx := context.Background()
	id, other := ids.New(), ids.New()
	q.Hit(testHit(id, clock.now()))
	q.View(id)

	q.round(ctx) // fails
	q.Hit(testHit(other, clock.now()))
	q.View(other)
	q.round(ctx) // waits: 1 s
	clock.add(time.Second)
	q.round(ctx) // fails again
	clock.add(time.Second)
	q.round(ctx) // waits: 2 s
	clock.add(time.Second)
	q.round(ctx) // succeeds

	sends := link.takeSends()
	if len(sends) != 3 {
		t.Fatalf("%d sends, want 3", len(sends))
	}
	for i, s := range sends[1:] {
		if !bytes.Equal(s.batch, sends[0].batch) {
			t.Errorf("send %d differs from the first:\n%s\n%s", i+2, s.batch, sends[0].batch)
		}
	}
	first := decodeBatch(t, sends[0].batch)
	if first.Seq != 1 || len(first.Lines) != 1 || first.Lines[0].ViewID != id || len(first.Views) != 1 || first.Views[id] != 1 {
		t.Fatalf("the first batch = %+v, want seq 1 with %s alone", first, id)
	}

	q.round(ctx)
	sends = link.takeSends()
	if len(sends) != 1 {
		t.Fatalf("%d sends for the next batch, want 1", len(sends))
	}
	next := decodeBatch(t, sends[0].batch)
	if next.Boot != first.Boot || next.Seq != first.Seq+1 || len(next.Lines) != 1 || next.Lines[0].ViewID != other || next.Views[other] != 1 || len(next.Views) != 1 {
		t.Errorf("the next batch = %+v, want seq %d with %s alone", next, first.Seq+1, other)
	}
}

// The retry waits double each time, from 1 s to at most 60 s.
func TestHitsBackoff(t *testing.T) {
	link := &fakeHitsNode{salt: salt32, sendFail: errors.New("the writer is away")}
	q, clock, _ := unitQueue(t, link)
	q.View(ids.New())
	start := clock.now()
	var at []time.Duration
	for range 200 {
		q.round(context.Background())
		if s := link.takeSends(); len(s) > 0 {
			at = append(at, clock.now().Sub(start))
		}
		clock.add(time.Second)
	}
	var gaps []time.Duration
	for i := 1; i < len(at); i++ {
		gaps = append(gaps, at[i]-at[i-1])
	}
	want := []time.Duration{1, 2, 4, 8, 16, 32, 60, 60}
	if len(gaps) < len(want) {
		t.Fatalf("gaps %v, want at least %v (seconds)", gaps, want)
	}
	for i, w := range want {
		if gaps[i] != w*time.Second {
			t.Fatalf("gaps %v, want %v (seconds) first", gaps, want)
		}
	}
	for _, g := range gaps[len(want):] {
		if g != time.Minute {
			t.Fatalf("gaps %v: a wait over a minute", gaps)
		}
	}
}

// A batch the writer refuses (ext.ErrBadBatch) is dropped and counted, and
// the next takes the next seq. Refusals are logged at most once a minute,
// however many come (a writer stricter than its followers refuses every
// batch of a busy follower, several a second).
func TestHitsRefusedBatchDropped(t *testing.T) {
	bad := fmt.Errorf("refused: %w", ext.ErrBadBatch)
	link := &fakeHitsNode{salt: salt32, sendErrs: []error{bad, bad, bad}}
	q, clock, log := unitQueue(t, link)
	id := ids.New()
	const refusedLine = "the writer refused a statistics batch"
	q.Hit(testHit(id, clock.now()))
	q.View(id)
	q.round(context.Background()) // refused, logged
	q.View(id)
	clock.add(59 * time.Second)
	q.round(context.Background()) // refused within the minute: not logged
	if n := strings.Count(log.String(), refusedLine); n != 1 {
		t.Fatalf("%d refusal lines within a minute, want 1:\n%s", n, log.String())
	}
	q.View(id)
	clock.add(time.Second)
	q.round(context.Background()) // refused a minute after the first: logged
	if n := strings.Count(log.String(), refusedLine); n != 2 {
		t.Fatalf("%d refusal lines after a minute, want 2:\n%s", n, log.String())
	}
	q.View(id)
	q.round(context.Background()) // held
	sends := link.takeSends()
	if len(sends) != 4 {
		t.Fatalf("%d sends, want 4", len(sends))
	}
	first := decodeBatch(t, sends[0].batch)
	if len(first.Lines) != 1 || first.Views[id] != 1 {
		t.Errorf("the first batch = %+v", first)
	}
	for i, s := range sends[1:] {
		if b := decodeBatch(t, s.batch); b.Seq != first.Seq+uint64(i)+1 || len(b.Lines) != 0 || b.Views[id] != 1 {
			t.Errorf("batch %d after a refused one: %+v", i+2, b)
		}
	}
	q.mu.Lock()
	refused := q.drops.refused
	q.mu.Unlock()
	if refused != 4 { // one line, three views
		t.Errorf("refused counted %d, want 4", refused)
	}
	noTraces(t, "the log", []byte(log.String()))
}

// The writer applies a batch once per (peer, boot, seq): the same batch
// again, or an older seq, changes nothing; a new boot, a later seq and
// another peer's equal pair are applied.
func TestAcceptHitsOnce(t *testing.T) {
	since := time.Now()
	w, site := collectSite(t)
	collecting(t, w, site, store.Analytics{})
	date := analytics.LocalDate(time.Now(), time.UTC)
	body := func(boot string, seq uint64) []byte {
		b, err := json.Marshal(hitsBatch{Boot: boot, Seq: seq, Views: map[string]int{site.ViewID: 3},
			Lines: []analytics.Line{testLine(site.ViewID, viewHost(site), date, "p", "srv")}})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for _, c := range []struct {
		peer, boot string
		seq        uint64
		lines      int
	}{
		{"node-b", "b1", 1, 1},
		{"node-b", "b1", 1, 1}, // the same batch again
		{"node-b", "b1", 2, 2},
		{"node-b", "b1", 1, 2}, // an older one
		{"node-b", "b2", 1, 3}, // a new boot
		{"node-c", "b2", 1, 4}, // another peer's equal pair
	} {
		if err := w.api.AcceptHits(c.peer, body(c.boot, c.seq)); err != nil {
			t.Fatalf("%s %s/%d: %v", c.peer, c.boot, c.seq, err)
		}
		if recs := analyticsRecords(t, w, site, since); len(recs) != c.lines {
			t.Errorf("after %s %s/%d: %d records, want %d", c.peer, c.boot, c.seq, len(recs), c.lines)
		}
		if v := w.st.Stats(site).Views; v != int64(3*c.lines) {
			t.Errorf("after %s %s/%d: %d views, want %d", c.peer, c.boot, c.seq, v, 3*c.lines)
		}
	}
}

// testLine is a line another node encoded: kind "p" or "e" (named
// "anfrage"), from source, on addr, for the page "/".
func testLine(viewID, addr, date, kind, source string) analytics.Line {
	return testLineAt(viewID, addr, date, kind, source, "/")
}

// testLineAt is testLine for the page at the raw path p.
func testLineAt(viewID, addr, date, kind, source, p string) analytics.Line {
	ev := ""
	if kind == "e" {
		ev = `,"n":"anfrage"`
	}
	rec := fmt.Sprintf(`{"t":%d,"k":%q,"s":%q,"a":%q,"p":%q%s,"v":"0011223344556677"}`, time.Now().UnixMilli(), kind, source, addr, p, ev)
	return analytics.Line{ViewID: viewID, Date: date, Record: json.RawMessage(rec)}
}

// A batch the writer cannot trust is refused whole (ext.ErrBadBatch): one
// that does not parse, is over a bound, or holds one bad line or one view
// count outside 1..1<<20. Nothing of it is applied, and it leaves no mark:
// the same (boot, seq), good, is applied after it. The bounds themselves
// pass.
func TestAcceptHitsRefusesBadBatch(t *testing.T) {
	since := time.Now()
	w, site := collectSite(t)
	collecting(t, w, site, store.Analytics{})
	date := analytics.LocalDate(time.Now(), time.UTC)
	good := testLine(site.ViewID, viewHost(site), date, "p", "srv")
	bad := testLine(site.ViewID, viewHost(site), "../x", "p", "srv")
	batch := func(b hitsBatch) []byte {
		out, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	lines := func(n int) []analytics.Line {
		out := make([]analytics.Line, n)
		for i := range out {
			out[i] = good
		}
		return out
	}
	tooMany := map[string]int{}
	for len(tooMany) <= hitsQueueMax {
		tooMany[ids.New()] = 1
	}
	one := map[string]int{site.ViewID: 1}
	valid := batch(hitsBatch{Boot: "b1", Seq: 1, Views: one, Lines: lines(1)})
	cases := map[string][]byte{
		"malformed JSON":                  []byte(`{"boot":"b1","seq":1,"lines":[`),
		"null":                            []byte(`null`),
		"two values":                      append(append([]byte{}, valid...), valid...),
		"257 lines":                       batch(hitsBatch{Boot: "b1", Seq: 1, Lines: lines(hitsBatchLines + 1)}),
		"one bad line among good ones":    batch(hitsBatch{Boot: "b1", Seq: 1, Views: one, Lines: []analytics.Line{good, bad, good}}),
		"a view count of 0":               batch(hitsBatch{Boot: "b1", Seq: 1, Views: map[string]int{site.ViewID: 0}, Lines: lines(1)}),
		"a negative view count":           batch(hitsBatch{Boot: "b1", Seq: 1, Views: map[string]int{site.ViewID: -1}, Lines: lines(1)}),
		"a view count over 1<<20":         batch(hitsBatch{Boot: "b1", Seq: 1, Views: map[string]int{site.ViewID: 1<<20 + 1}, Lines: lines(1)}),
		"a view count that is no int":     []byte(`{"boot":"b1","seq":1,"views":{"` + site.ViewID + `":1.5}}`),
		"a view id that is not one":       batch(hitsBatch{Boot: "b1", Seq: 1, Views: map[string]int{"Not-An-ID": 1}, Lines: lines(1)}),
		"more sites with views than 8192": batch(hitsBatch{Boot: "b1", Seq: 1, Views: tooMany, Lines: lines(1)}),
		"no boot":                         batch(hitsBatch{Seq: 1, Views: one, Lines: lines(1)}),
		"seq 0":                           batch(hitsBatch{Boot: "b1", Views: one, Lines: lines(1)}),
		"a boot over 64 bytes":            batch(hitsBatch{Boot: strings.Repeat("b", 65), Seq: 1, Views: one}),
		"a body over 4 MiB":               []byte(`{"boot":"b1","seq":1,"pad":"` + strings.Repeat("x", maxHitsBody) + `"}`),
	}
	for name, body := range cases {
		if err := w.api.AcceptHits("node-b", body); !errors.Is(err, ext.ErrBadBatch) {
			t.Errorf("%s: %v, want ErrBadBatch", name, err)
		}
	}
	if recs := analyticsRecords(t, w, site, since); len(recs) != 0 {
		t.Errorf("a refused batch stored %d records", len(recs))
	}
	if v := w.st.Stats(site).Views; v != 0 {
		t.Errorf("a refused batch counted %d views", v)
	}
	for id := range tooMany {
		if _, err := os.Stat(filepath.Join(w.st.Root(), "sites", id)); !os.IsNotExist(err) {
			t.Fatalf("a refused batch made a folder for %s: %v", id, err)
		}
	}

	if err := w.api.AcceptHits("node-b", valid); err != nil {
		t.Fatalf("the good batch after the refused ones: %v", err)
	}
	full := batch(hitsBatch{Boot: "b1", Seq: 2, Views: map[string]int{site.ViewID: 1 << 20}, Lines: lines(hitsBatchLines)})
	if err := w.api.AcceptHits("node-b", full); err != nil {
		t.Fatalf("a batch at the bounds: %v", err)
	}
	if recs := analyticsRecords(t, w, site, since); len(recs) != 1+hitsBatchLines {
		t.Errorf("%d records, want %d", len(recs), 1+hitsBatchLines)
	}
	if v := w.st.Stats(site).Views; v != 1+1<<20 {
		t.Errorf("%d views, want %d", v, 1+1<<20)
	}
}

// The writer's current answer decides, whatever the follower's copy
// said. Of one batch it applies what it would record itself now, and skips
// the rest without refusing the batch: no line for a site whose analytics is
// off, locked, expired, not on that address or in the other mode, no view
// for a locked or expired site or with TrackViews off, and nothing at all
// for a site it does not have, whose folder it never creates.
func TestAcceptHitsSkipsWhatTheWriterWouldNotRecord(t *testing.T) {
	since := time.Now()
	w, on := collectSite(t)
	collecting(t, w, on, store.Analytics{})
	date := analytics.LocalDate(time.Now(), time.UTC)
	site := func(s *store.Analytics) *store.Site {
		st := w.ownedSite(t, "", map[string]string{"index.html": "x"})
		if s != nil {
			collecting(t, w, st, *s)
		}
		return st
	}
	off := site(nil)
	script := site(&store.Analytics{Mode: "script"})
	elsewhere := site(&store.Analytics{Addresses: []string{"example.net"}})
	locked := site(&store.Analytics{})
	if _, err := w.st.SetLock(locked, &store.SiteLock{At: time.Now().UTC(), By: "operator", Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	expired := site(&store.Analytics{})
	if err := w.st.Update(expired, func(m *store.Meta) error {
		past := time.Now().Add(-time.Hour)
		m.ExpiresAt = &past
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	unknown := ids.New()
	// The owner excluded these paths after the follower counted them:
	// on the site's own address, and within the site below a mount.
	excluding := site(&store.Analytics{Exclude: []string{"/private/**"}})
	mounted := site(&store.Analytics{Exclude: []string{"/drafts/**"}})

	views := map[string]int{}
	var lines []analytics.Line
	for _, s := range []*store.Site{on, off, script, elsewhere, locked, expired, excluding, mounted} {
		views[s.ViewID] = 2
		lines = append(lines, testLine(s.ViewID, viewHost(s), date, "p", "srv"))
	}
	views[unknown] = 2
	lines = append(lines,
		testLine(on.ViewID, viewHost(on), date, "e", "js"),         // an event: either mode
		testLine(script.ViewID, viewHost(script), date, "p", "js"), // the script's page view
		testLine(on.ViewID, viewHost(on), date, "p", "js"),         // a script page view in server mode
		testLine(unknown, unknown+".sitebin.example", date, "p", "srv"),
		testLineAt(excluding.ViewID, viewHost(excluding), date, "p", "srv", "/private/report.html"),
		testLineAt(excluding.ViewID, viewHost(excluding), date, "p", "srv", "/%70rivate/report.html"),
		testLineAt(excluding.ViewID, viewHost(excluding), date, "e", "js", "/private/report.html"),
		testLineAt(mounted.ViewID, "example.org/blog", date, "p", "srv", "/blog/drafts/one.html"),
		testLineAt(mounted.ViewID, "example.org/blog", date, "p", "srv", "/blog/post.html"),
	)
	body, err := json.Marshal(hitsBatch{Boot: "b1", Seq: 1, Views: views, Lines: lines})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.api.AcceptHits("node-b", body); err != nil {
		t.Fatalf("AcceptHits: %v", err)
	}
	for _, c := range []struct {
		name  string
		site  *store.Site
		recs  int
		views int64
	}{
		{"analytics on", on, 2, 2},
		{"analytics off", off, 0, 2},
		{"script mode", script, 1, 2},
		{"counting another address", elsewhere, 0, 2},
		{"locked", locked, 0, 0},
		{"expired", expired, 0, 0},
		{"an excluded path", excluding, 1, 2},
		{"an excluded path below a mount", mounted, 2, 2},
	} {
		recs := analyticsRecords(t, w, c.site, since)
		if len(recs) != c.recs {
			t.Errorf("%s: %d records %+v, want %d", c.name, len(recs), recs, c.recs)
		}
		if v := w.st.Stats(c.site).Views; v != c.views {
			t.Errorf("%s: %d views, want %d", c.name, v, c.views)
		}
	}
	if recs := analyticsRecords(t, w, script, since); len(recs) == 1 && recs[0].S != "js" {
		t.Errorf("script mode kept the server's page view: %+v", recs)
	}
	if recs := analyticsRecords(t, w, excluding, since); len(recs) == 1 && recs[0].P != "/" {
		t.Errorf("the excluded site kept %+v", recs)
	}
	for _, r := range analyticsRecords(t, w, mounted, since) {
		if strings.Contains(r.P, "drafts") {
			t.Errorf("the excluded path below the mount was kept: %+v", r)
		}
	}
	if _, err := os.Stat(filepath.Join(w.st.Root(), "sites", unknown)); !os.IsNotExist(err) {
		t.Errorf("a folder for the unknown site: %v", err)
	}

	// With TrackViews off on the writer, views are skipped and lines kept.
	w.api.cfg.TrackViews = false
	body, err = json.Marshal(hitsBatch{Boot: "b1", Seq: 2, Views: map[string]int{on.ViewID: 5},
		Lines: []analytics.Line{testLine(on.ViewID, viewHost(on), date, "p", "srv")}})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.api.AcceptHits("node-b", body); err != nil {
		t.Fatalf("AcceptHits: %v", err)
	}
	if v := w.st.Stats(on).Views; v != 2 {
		t.Errorf("TrackViews off: %d views, want 2", v)
	}
	if recs := analyticsRecords(t, w, on, since); len(recs) != 3 {
		t.Errorf("TrackViews off: %d records, want 3", len(recs))
	}
}

// The writer's salt for a follower: today's is made there (the file
// exists, and the salts unit is marked changed for replication), yesterday
// and tomorrow answer, any other date or shape wraps analytics.ErrNoSalt
// and makes nothing. The window is asked at one fixed now, so a run across
// UTC midnight decides nothing differently; WriterSalt itself is asked
// for the real today, which is checked only when the date held still.
func TestWriterSalt(t *testing.T) {
	w := newEnv(t, nil)
	var marked atomic.Int32
	w.st.OnUnitChanged(func(unit string, fast bool) {
		if unit == store.UnitSalts {
			marked.Add(1)
		}
	})
	now := time.Now().UTC()
	day := func(d int) string { return now.AddDate(0, 0, d).Format("2006-01-02") }
	saltsDir := filepath.Join(w.st.Root(), "analytics", "salts")

	b, err := w.api.writerSaltAt(day(0), now)
	if err != nil || len(b) != 32 {
		t.Fatalf("today: %d bytes, %v", len(b), err)
	}
	if onDisk, err := os.ReadFile(filepath.Join(saltsDir, day(0))); err != nil || !bytes.Equal(onDisk, b) {
		t.Fatalf("today's salt on disk: %v", err)
	}
	if marked.Load() == 0 {
		t.Error("making today's salt marked no change")
	}
	if again, err := w.api.writerSaltAt(day(0), now); err != nil || !bytes.Equal(again, b) {
		t.Errorf("today again: %v", err)
	}
	for _, d := range []int{-1, 1} {
		if b, err := w.api.writerSaltAt(day(d), now); err != nil || len(b) != 32 {
			t.Errorf("today %+d: %d bytes, %v", d, len(b), err)
		}
	}
	for _, d := range []string{day(-2), day(-3), day(2), "2026-1-1", "2026-02-30", "not-a-date", "../x", ""} {
		if _, err := w.api.writerSaltAt(d, now); !errors.Is(err, analytics.ErrNoSalt) {
			t.Errorf("writerSaltAt(%q) = %v, want ErrNoSalt", d, err)
		}
	}
	// WriterSalt is writerSaltAt at the real now.
	today := time.Now().UTC().Format("2006-01-02")
	got, err := w.api.WriterSalt(today)
	if held := time.Now().UTC().Format("2006-01-02") == today && today == day(0); held && (err != nil || !bytes.Equal(got, b)) {
		t.Errorf("WriterSalt(today) = %d bytes, %v; want today's salt", len(got), err)
	}
	entries, err := os.ReadDir(saltsDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("salts on disk %v, want yesterday, today and tomorrow", names)
	}
}

// A follower answers the beacon itself and queues it
// as a hit; the line is the script's.
func TestBeaconOnFollowerQueued(t *testing.T) {
	since := time.Now()
	f, w, site, wsite, node := hitsPair(t, store.Analytics{Mode: "script"})
	req := sendReq(viewHost(site), beacon("http://"+viewHost(site)+"/about.html", nil))
	req.Header.Set("User-Agent", firefoxUA)
	f.sent(t, req)
	f.api.hits.round(context.Background())
	sends := node.takeSends()
	if len(sends) != 1 {
		t.Fatalf("%d batches sent, want 1", len(sends))
	}
	b := decodeBatch(t, sends[0].batch)
	if len(b.Lines) != 1 || len(b.Views) != 0 {
		t.Fatalf("batch = %+v, want one line and no view", b)
	}
	if r := lineRecord(t, b.Lines[0]); r.S != "js" || r.K != "p" || r.P != "/about.html" {
		t.Errorf("the line's record = %+v, want the script's page view", r)
	}
	noTraces(t, "the batch", sends[0].batch)
	if recs := analyticsRecords(t, w, wsite, since); len(recs) != 1 || recs[0].S != "js" {
		t.Errorf("the writer's records = %+v", recs)
	}
}

// A follower whose node has no statistics link builds no queue and
// drops its views and hits: nothing reaches the recorder or stats.json, and
// RunHits returns at once.
func TestFollowerWithoutHitsLinkDrops(t *testing.T) {
	since := time.Now()
	e, site := collectSite(t)
	collecting(t, e, site, store.Analytics{})
	for name, node := range map[string]ext.ClusterNode{
		"without a router": newFakeNode(true, true),
		"with a router":    newFakeRouterNode(true, true),
	} {
		e.api.SetCluster(node)
		if e.api.hits != nil {
			t.Fatalf("%s: a follower without a statistics link has a hits queue", name)
		}
		before := storetest.Take(t, e.st.Root(), storetest.Options{})
		if rec := e.internal(t, navReq(viewHost(site), "/about.html")); rec.Code != 200 {
			t.Fatalf("%s: authz = %d", name, rec.Code)
		}
		e.sent(t, sendReq(viewHost(site), beacon("http://"+viewHost(site)+"/about.html", map[string]any{"name": "anfrage"})))
		if recs := analyticsRecords(t, e, site, since); len(recs) != 0 { // flushes the recorder
			t.Errorf("%s: the recorder got %+v", name, recs)
		}
		if diff := storetest.Diff(before, storetest.Take(t, e.st.Root(), storetest.Options{})); len(diff) != 0 {
			t.Errorf("%s: the data dir changed:\n%s", name, strings.Join(diff, "\n"))
		}
		runHitsReturns(t, e.api)
	}
}

// runHitsReturns fails the test unless RunHits returns at once.
func runHitsReturns(t *testing.T, a *API) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.RunHits(context.Background())
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("RunHits did not return without a queue")
	}
}

// When Run's context ends it sends once more, with a context of its own
// that ends within hitsLastSend, and returns; a writer that does not answer
// holds it no longer than that.
func TestHitsShutdownLastSend(t *testing.T) {
	for _, block := range []bool{false, true} {
		t.Run(fmt.Sprint("block ", block), func(t *testing.T) {
			link := &fakeHitsNode{salt: salt32, block: block, release: make(chan struct{})}
			defer close(link.release)
			q, _ := unitQueueAt(t, link, time.Now)
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				defer close(done)
				q.Run(ctx)
			}()
			waitRunning(t, q)
			id := ids.New()
			q.Hit(testHit(id, time.Now()))
			q.View(id)
			cancel()
			stopped := time.Now()
			select {
			case <-done:
			case <-time.After(hitsLastSend + 3*time.Second):
				t.Fatal("Run did not return")
			}
			if took := time.Since(stopped); took > hitsLastSend+time.Second {
				t.Errorf("Run took %s to return", took)
			}
			sends := link.takeSends()
			if len(sends) == 0 {
				t.Fatal("no last send")
			}
			last := sends[len(sends)-1]
			if last.ctxErr != nil || last.deadline.IsZero() || last.deadline.After(stopped.Add(hitsLastSend+500*time.Millisecond)) {
				t.Errorf("the last send's context: err %v, deadline %s after the stop", last.ctxErr, last.deadline.Sub(stopped))
			}
			lines, views := 0, 0
			for _, s := range sends {
				b := decodeBatch(t, s.batch)
				lines, views = lines+len(b.Lines), views+b.Views[id]
			}
			if !block && (lines != 1 || views != 1) {
				t.Errorf("sent %d lines and %d views, want 1 and 1", lines, views)
			}
		})
	}
}

// The community path, and every single instance: no queue, a hit reaches
// the recorder and a view stats.json, and RunHits returns at once. A writer
// node, even one with a statistics link, builds no queue either: its hits
// are its own.
func TestHitsSingleInstanceUnchanged(t *testing.T) {
	since := time.Now()
	e, site := collectSite(t)
	collecting(t, e, site, store.Analytics{})
	if e.api.hits != nil {
		t.Fatal("a single instance has a hits queue")
	}
	runHitsReturns(t, e.api)
	if rec := e.internal(t, navReq(viewHost(site), "/about.html")); rec.Code != 200 {
		t.Fatalf("authz = %d", rec.Code)
	}
	if recs := analyticsRecords(t, e, site, since); len(recs) != 1 {
		t.Errorf("records = %+v, want the page view", recs)
	}
	if v := e.st.Stats(site).Views; v != 1 {
		t.Errorf("views = %d, want 1", v)
	}

	writer := &fakeHitsNode{fakeRouterNode: newFakeRouterNode(false, true), salt: salt32}
	e.api.SetCluster(writer)
	if e.api.hits != nil {
		t.Fatal("a writer has a hits queue")
	}
	runHitsReturns(t, e.api)
	if rec := e.internal(t, navReq(viewHost(site), "/about.html")); rec.Code != 200 {
		t.Fatalf("the writer's authz = %d", rec.Code)
	}
	if recs := analyticsRecords(t, e, site, since); len(recs) != 2 {
		t.Errorf("the writer's records = %+v, want two page views", recs)
	}
	if v := e.st.Stats(site).Views; v != 2 {
		t.Errorf("the writer's views = %d, want 2", v)
	}
	if c, s := writer.takeSaltCalls(), writer.takeSends(); len(c)+len(s) != 0 {
		t.Errorf("the writer used its statistics link: %v %d", c, len(s))
	}
}

// Drops are counted by kind and logged by counts only, at most once a
// minute: a full queue of raw hits, a full map of sites with views, a
// site's views at 1<<20.
func TestHitsDropsLoggedOncePerMinute(t *testing.T) {
	link := &fakeHitsNode{saltErr: errors.New("the writer is away")}
	q, clock, log := unitQueue(t, link)
	ctx := context.Background()
	id := ids.New()
	for range hitsQueueMax + 3 {
		q.Hit(testHit(id, clock.now()))
	}
	q.View(id)
	for range hitsQueueMax + 1 { // the first hitsQueueMax-1 fit beside id
		q.View(ids.New())
	}
	q.mu.Lock()
	q.views[id] = maxBatchViews - 1
	q.mu.Unlock()
	q.View(id) // reaches the cap
	q.View(id) // over it
	q.mu.Lock()
	raw, views := q.drops.raw, q.drops.views
	q.mu.Unlock()
	if raw != 3 || views != 3 {
		t.Fatalf("dropped %d raw hits and %d views, want 3 and 3", raw, views)
	}
	link.set(func(n *fakeHitsNode) { n.sendFail = errors.New("away") })
	q.round(ctx)
	first := log.String()
	if strings.Count(first, "dropped") != 1 || !strings.Contains(first, "raw=3") || !strings.Contains(first, "views=3") {
		t.Fatalf("the first log:\n%s", first)
	}
	noTraces(t, "the log", []byte(first))
	if strings.Contains(first, id) {
		t.Errorf("the drop log names a site:\n%s", first)
	}

	q.Hit(testHit(id, clock.now()))
	clock.add(30 * time.Second)
	q.round(ctx)
	if got := log.String(); strings.Count(got, "dropped") != 1 {
		t.Fatalf("logged drops twice within a minute:\n%s", got)
	}
	clock.add(30 * time.Second)
	q.round(ctx)
	got := log.String()
	if strings.Count(got, "dropped") != 2 || !strings.Contains(got[len(first):], "raw=1") {
		t.Fatalf("the drop a minute later:\n%s", got)
	}
}

// idleLine is the WARN a follower's queue logs when it drops because Run is
// not running.
const idleLine = "statistics are dropped because its hits queue is not running"

// A follower whose queue does not run says so, from the
// drop path itself. A burst of views and hits while Run never started gives
// one WARN, by count only; the next one comes only after the minute, with
// the count since the last. A running queue and a single instance log none
// of it.
func TestHitsIdleDropsAreLogged(t *testing.T) {
	clock := &fakeClock{t: time.Now()}
	q, log := unitQueueAt(t, &fakeHitsNode{salt: salt32}, clock.now)
	id := ids.New()
	for range 5 {
		q.Hit(testHit(id, clock.now()))
	}
	q.View(id)
	q.View(id)
	first := log.String()
	if n := strings.Count(first, idleLine); n != 1 || !strings.Contains(first, "level=WARN") || !strings.Contains(first, "dropped=1") {
		t.Fatalf("%d idle lines after a burst, want one WARN with dropped=1:\n%s", n, first)
	}
	noTraces(t, "the idle log", []byte(first))
	if strings.Contains(first, id) {
		t.Errorf("the idle log names a site:\n%s", first)
	}
	clock.add(hitsLogEvery - time.Second)
	q.Hit(testHit(id, clock.now()))
	if n := strings.Count(log.String(), idleLine); n != 1 {
		t.Fatalf("%d idle lines within the minute, want 1:\n%s", n, log.String())
	}
	clock.add(time.Second)
	q.View(id)
	got := log.String()
	if n := strings.Count(got, idleLine); n != 2 || !strings.Contains(got[len(first):], "dropped=8") {
		t.Fatalf("after the minute: %d idle lines, want 2, the second with dropped=8:\n%s", n, got)
	}
	if _, _, _, d := queueState(q); d.idle != 9 {
		t.Errorf("dropped while idle %d, want 9", d.idle)
	}

	// A running queue drops nothing for being idle, and says nothing of it.
	running, _, rlog := unitQueue(t, &fakeHitsNode{salt: salt32})
	running.Hit(testHit(id, time.Now()))
	running.View(id)
	if s := rlog.String(); strings.Contains(s, idleLine) {
		t.Errorf("a running queue logged the idle line:\n%s", s)
	}

	// A single instance has no queue: its hits go to the recorder, silently.
	e, site := collectSite(t)
	collecting(t, e, site, store.Analytics{})
	buf := &lockedBuffer{}
	e.api.log = slog.New(slog.NewTextHandler(buf, nil))
	if rec := e.internal(t, navReq(viewHost(site), "/about.html")); rec.Code != 200 {
		t.Fatalf("authz = %d", rec.Code)
	}
	if s := buf.String(); strings.Contains(s, idleLine) {
		t.Errorf("a single instance logged the idle line:\n%s", s)
	}
}

// A hit that does not count is dropped without a salt being asked for it:
// another kind, a page check that says no, a date whose salt is past its
// life. A page check runs once, however long the hit waits for its salt.
func TestHitsDropWhatNeverCounts(t *testing.T) {
	link := &fakeHitsNode{saltErr: errors.New("the writer is away")}
	q, clock, _ := unitQueue(t, link)
	ctx := context.Background()
	id := ids.New()
	old := testHit(id, clock.now().AddDate(0, 0, -3))
	other := testHit(id, clock.now())
	other.Kind = "x"
	no := testHit(id, clock.now())
	no.PageCheck = func() bool { return false }
	for _, h := range []analytics.Hit{old, other, no} {
		q.Hit(h)
	}
	q.round(ctx)
	if c := link.takeSaltCalls(); len(c) != 0 {
		t.Errorf("a hit that does not count asked for %v", c)
	}
	q.mu.Lock()
	n, expired := q.nraw, q.drops.expired
	q.mu.Unlock()
	if n != 0 || expired != 1 {
		t.Errorf("%d raw hits left, %d expired; want 0 and 1", n, expired)
	}

	var checks atomic.Int32
	yes := testHit(id, clock.now())
	yes.PageCheck = func() bool { checks.Add(1); return true }
	q.Hit(yes)
	for range 3 {
		q.round(ctx)
		clock.add(hitsSaltAsk)
	}
	link.set(func(n *fakeHitsNode) { n.saltErr, n.salt = nil, salt32 })
	q.round(ctx)
	if s := link.takeSends(); len(s) != 1 || len(decodeBatch(t, s[0].batch).Lines) != 1 {
		t.Fatalf("the waiting page view was not sent: %d", len(s))
	}
	if n := checks.Load(); n != 1 {
		t.Errorf("the page check ran %d times, want once", n)
	}
}

// A batch body stays within maxHitsBody, the writer's bound: when the
// waiting lines are large, a batch takes fewer of them, and the rest go in
// the next.
func TestHitsBatchFitsTheBody(t *testing.T) {
	link := &fakeHitsNode{salt: salt32}
	q, clock, _ := unitQueue(t, link)
	id := ids.New()
	date := analytics.LocalDate(clock.now(), time.UTC)
	big := json.RawMessage(`{"k":"p","s":"srv","p":"/` + strings.Repeat("x", 20<<10) + `"}`)
	for range hitsBatchLines {
		q.lines = append(q.lines, analytics.Line{ViewID: id, Date: date, Record: big})
	}
	total := 0
	for range 4 {
		q.round(context.Background())
		for _, s := range link.takeSends() {
			if len(s.batch) > maxHitsBody {
				t.Errorf("a batch of %d bytes", len(s.batch))
			}
			total += len(decodeBatch(t, s.batch).Lines)
		}
	}
	if total != hitsBatchLines {
		t.Errorf("%d lines sent, want %d", total, hitsBatchLines)
	}
}

// analyticsHitCounts states, as one rule, what the collection paths said
// each for themselves before it: for every mode, address list,
// exclude list, address, kind, source and path, it answers what the old
// expressions answered — authz's for a server page view, the beacon's for
// the script's page views and events, the form's for a server event. The
// old expressions are copied here verbatim as the oracle.
func TestAnalyticsHitCountsAsBefore(t *testing.T) {
	oldAuthz := func(s *store.Analytics, addr string, paths ...string) bool {
		return s.Mode != "script" && analyticsCounts(s, addr) && !analyticsExcluded(s.Exclude, paths...)
	}
	oldBeacon := func(s *store.Analytics, addr, kind string, paths ...string) bool {
		// analyticsTarget's address check, then the exclude, then the mode.
		return analyticsCounts(s, addr) && !analyticsExcluded(s.Exclude, paths...) && !(kind == "p" && s.Mode != "script")
	}
	oldForm := func(s *store.Analytics, addr string, paths ...string) bool {
		return analyticsCounts(s, addr) && !analyticsExcluded(s.Exclude, paths...)
	}
	n := 0
	for _, mode := range []string{"", "server", "script"} {
		for _, addrs := range [][]string{nil, {"example.org"}, {"example.org/blog"}} {
			for _, excl := range [][]string{nil, {"/kinder/**"}, {"/about.html"}} {
				s := &store.Analytics{Enabled: true, Mode: mode, Addresses: addrs, Exclude: excl}
				for _, addr := range []string{"a.sitebin.example", "example.org", "example.org/blog"} {
					for _, paths := range [][]string{nil, {"/about.html", "/about.html"}, {"/kinder/spiel.html", "/kinder/spiel.html"}, {"/blog/kinder/x.html", "/kinder/x.html"}, {"/", "/"}} {
						check := func(kind, source string, want bool) {
							n++
							if got := analyticsHitCounts(s, addr, kind, source, paths...); got != want {
								t.Errorf("mode %q addrs %v exclude %v addr %q %s/%s %v: %v, the old rule %v", mode, addrs, excl, addr, kind, source, paths, got, want)
							}
						}
						check("p", "srv", oldAuthz(s, addr, paths...))
						check("p", "js", oldBeacon(s, addr, "p", paths...))
						check("e", "js", oldBeacon(s, addr, "e", paths...))
						check("e", "srv", oldForm(s, addr, paths...))
					}
				}
			}
		}
	}
	if n != 3*3*3*3*5*4 {
		t.Fatalf("%d cases", n)
	}
}

// linePaths gives the writer the spellings of a record's path the follower
// matched: decoded, within the site below the address's mount and below the
// path view, and a path cut inside an escape as what it holds before it.
func TestLinePaths(t *testing.T) {
	id := ids.New()
	for _, c := range []struct {
		p, addr string
		want    []string
	}{
		{"", "a.example", nil},
		{"/about.html", "a.example", []string{"/about.html"}},
		{"/%6Binder/spiel.html", "a.example", []string{"/kinder/spiel.html"}},
		{"/a/../b/", "a.example", []string{"/b/"}},
		{"/blog/drafts/x.html", "example.org/blog", []string{"/blog/drafts/x.html", "/drafts/x.html"}},
		{"/blog", "example.org/blog", []string{"/blog", "/"}},
		{"/v/" + id + "/x.html", "sitebin.example/v/" + id, []string{"/v/" + id + "/x.html", "/x.html", "/x.html"}},
		{"/v/" + id + "/x.html", id + ".sitebin.example", []string{"/v/" + id + "/x.html", "/x.html"}},
		{"/v/" + id + "x/y", "a.example", []string{"/v/" + id + "x/y"}},
		{"/private/a%2", "a.example", []string{"/private/a"}},
		{"/private/a%", "a.example", []string{"/private/a"}},
		{"/private/a%41", "a.example", []string{"/private/aA"}},
	} {
		if got := linePaths(c.p, c.addr, id); !slices.Equal(got, c.want) {
			t.Errorf("linePaths(%q, %q) = %q, want %q", c.p, c.addr, got, c.want)
		}
	}
}

// The queue never makes a salt, whatever the salt store's mode: with
// salts NOT read-only it still makes no analytics/salts and asks the
// writer; a salt that replicated meanwhile is used without asking.
func TestHitsNeverMakeASalt(t *testing.T) {
	dir := t.TempDir()
	salts := analytics.NewSalts(dir) // writable: For would make one
	rec := analytics.NewRecorder(analytics.RecorderConfig{
		Salts:    salts,
		WithSite: func(string, func(string) error) (bool, error) { return false, nil },
	})
	link := &fakeHitsNode{salt: salt32}
	clock := &fakeClock{t: time.Now()}
	q := newHitsQueue(rec, salts, link, clock.now, slog.New(slog.NewTextHandler(&lockedBuffer{}, nil)))
	q.start()
	id := ids.New()
	q.Hit(testHit(id, clock.now()))
	q.round(context.Background())
	date := analytics.LocalDate(clock.now(), time.UTC)
	if c := link.takeSaltCalls(); len(c) != 1 || c[0] != date {
		t.Fatalf("HitsSalt asked %v, want once for %s", c, date)
	}
	sends := link.takeSends()
	if len(sends) != 1 || lineRecord(t, decodeBatch(t, sends[0].batch).Lines[0]).V != analytics.VisitorID(salt32, id, "203.0.113.7", firefoxUA) {
		t.Fatalf("the line is not hashed with the writer's salt: %d sends", len(sends))
	}
	if _, err := os.Stat(filepath.Join(dir, "analytics")); !os.IsNotExist(err) {
		t.Fatalf("the queue made analytics/: %v", err)
	}

	// The next day's salt replicated before its first hit: used, not asked.
	clock.add(24 * time.Hour)
	next := analytics.LocalDate(clock.now(), time.UTC)
	replicated := bytes.Repeat([]byte{9}, 32)
	if err := os.MkdirAll(filepath.Join(dir, "analytics", "salts"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "analytics", "salts", next), replicated, 0o600); err != nil {
		t.Fatal(err)
	}
	q.Hit(testHit(id, clock.now()))
	q.round(context.Background())
	if c := link.takeSaltCalls(); len(c) != 0 {
		t.Errorf("asked %v for a salt the node has", c)
	}
	sends = link.takeSends()
	if len(sends) != 1 || lineRecord(t, decodeBatch(t, sends[0].batch).Lines[0]).V != analytics.VisitorID(replicated, id, "203.0.113.7", firefoxUA) {
		t.Errorf("the line is not hashed with the replicated salt: %d sends", len(sends))
	}
	if entries, _ := os.ReadDir(filepath.Join(dir, "analytics", "salts")); len(entries) != 1 {
		t.Errorf("%d salts on the node, want the replicated one alone", len(entries))
	}
}

// A follower refuses the writer's side of the statistics with an error
// its sender retries, never ext.ErrBadBatch (which drops the batch) nor
// analytics.ErrNoSalt (a date the writer will not make), and applies or
// makes nothing.
func TestHitsRefusedOnAFollower(t *testing.T) {
	since := time.Now()
	e, site := collectSite(t)
	collecting(t, e, site, store.Analytics{})
	e.api.SetCluster(newFakeNode(true, true))
	date := analytics.LocalDate(time.Now(), time.UTC)
	body, err := json.Marshal(hitsBatch{Boot: "b1", Seq: 1, Views: map[string]int{site.ViewID: 1},
		Lines: []analytics.Line{testLine(site.ViewID, viewHost(site), date, "p", "srv")}})
	if err != nil {
		t.Fatal(err)
	}
	before := storetest.Take(t, e.st.Root(), storetest.Options{})
	err = e.api.AcceptHits("node-b", body)
	if !errors.Is(err, errHitsNotWriter) || errors.Is(err, ext.ErrBadBatch) {
		t.Errorf("AcceptHits on a follower = %v, want errHitsNotWriter", err)
	}
	b, err := e.api.WriterSalt(date)
	if !errors.Is(err, errHitsNotWriter) || errors.Is(err, analytics.ErrNoSalt) || b != nil {
		t.Errorf("WriterSalt on a follower = %d bytes, %v; want errHitsNotWriter", len(b), err)
	}
	if recs := analyticsRecords(t, e, site, since); len(recs) != 0 {
		t.Errorf("a follower applied %+v", recs)
	}
	if diff := storetest.Diff(before, storetest.Take(t, e.st.Root(), storetest.Options{})); len(diff) != 0 {
		t.Errorf("a follower changed its data dir:\n%s", strings.Join(diff, "\n"))
	}
	// Its batch is not marked: the writer it reaches later applies it.
	e.api.SetCluster(nil)
	if err := e.api.AcceptHits("node-b", body); err != nil {
		t.Fatalf("AcceptHits on the writer: %v", err)
	}
	if recs := analyticsRecords(t, e, site, since); len(recs) != 1 {
		t.Errorf("the writer applied %d records, want 1", len(recs))
	}
}

// queueState is what q holds and has dropped, read under its lock.
func queueState(q *hitsQueue) (raw, nraw, views int, drops hitsDrops) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.raw), q.nraw, len(q.views), q.drops
}

// navAndBeacon is a counted navigation (a view and a page view) and an
// event beacon (a hit) on the follower f, each answered as ever.
func navAndBeacon(t *testing.T, f *env, site *store.Site) {
	t.Helper()
	req := navReq(viewHost(site), "/about.html")
	req.Header.Set("User-Agent", firefoxUA)
	if rec := f.internal(t, req); rec.Code != 200 {
		t.Fatalf("authz on the follower = %d", rec.Code)
	}
	f.sent(t, sendReq(viewHost(site), beacon("http://"+viewHost(site)+"/about.html", map[string]any{"name": "anfrage"})))
}

// A follower whose RunHits never started queues nothing: a raw hit,
// which holds the visitor's address and user agent, never waits with
// nothing to send it. The view and the hits are dropped and counted.
func TestFollowerQueuesNothingBeforeRunHits(t *testing.T) {
	f, _, site, _, node := hitsPairIdle(t, store.Analytics{})
	before := storetest.Take(t, f.st.Root(), storetest.Options{})
	navAndBeacon(t, f, site)
	raw, nraw, views, d := queueState(f.api.hits)
	if raw != 0 || nraw != 0 || views != 0 {
		t.Errorf("an idle queue holds %d raw hits (%d counted) and %d sites with views", raw, nraw, views)
	}
	if d.idle != 3 { // the view, the page view, the event
		t.Errorf("dropped while idle %d, want 3", d.idle)
	}
	if s, c := node.takeSends(), node.takeSaltCalls(); len(s)+len(c) != 0 {
		t.Errorf("an idle queue used its link: %d sends, salts %v", len(s), c)
	}
	f.api.AnalyticsRecorder().Flush()
	if diff := storetest.Diff(before, storetest.Take(t, f.st.Root(), storetest.Options{})); len(diff) != 0 {
		t.Errorf("the follower changed its data dir:\n%s", strings.Join(diff, "\n"))
	}
}

// Once RunHits returned — its last round sent what was queued — a
// follower queues nothing again: the view and the hits are dropped and
// counted, and nothing is left in memory.
func TestFollowerQueuesNothingAfterRunHits(t *testing.T) {
	since := time.Now()
	f, w, site, wsite, node := hitsPairIdle(t, store.Analytics{})
	q := f.api.hits
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.api.RunHits(ctx)
	}()
	waitRunning(t, q)
	req := navReq(viewHost(site), "/about.html")
	req.Header.Set("User-Agent", firefoxUA)
	if rec := f.internal(t, req); rec.Code != 200 {
		t.Fatalf("authz on the follower = %d", rec.Code)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(hitsLastSend + 3*time.Second):
		t.Fatal("RunHits did not return")
	}
	lines, views := 0, 0
	for _, s := range node.takeSends() {
		b := decodeBatch(t, s.batch)
		lines, views = lines+len(b.Lines), views+b.Views[site.ViewID]
	}
	if lines != 1 || views != 1 {
		t.Fatalf("RunHits sent %d lines and %d views, want the navigation's 1 and 1", lines, views)
	}
	if recs := analyticsRecords(t, w, wsite, since); len(recs) != 1 {
		t.Errorf("the writer holds %d records, want 1", len(recs))
	}

	_, _, _, before := queueState(q)
	navAndBeacon(t, f, site)
	raw, nraw, nviews, d := queueState(q)
	if raw != 0 || nraw != 0 || nviews != 0 {
		t.Errorf("a stopped queue holds %d raw hits (%d counted) and %d sites with views", raw, nraw, nviews)
	}
	if d.idle != before.idle+3 {
		t.Errorf("dropped after RunHits %d, want 3", d.idle-before.idle)
	}
	if s := node.takeSends(); len(s) != 0 {
		t.Errorf("%d sends after RunHits returned", len(s))
	}
}

// What Run could not send by its end — raw hits still waiting for a
// salt, with their addresses and user agents, and a batch the writer did
// not take — is dropped, counted as unsent and logged by counts, never kept.
func TestHitsShutdownDropsWhatWaits(t *testing.T) {
	link := &fakeHitsNode{saltErr: errors.New("the writer is away"), sendFail: errors.New("the writer is away")}
	q, log := unitQueueAt(t, link, time.Now)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		q.Run(ctx)
	}()
	waitRunning(t, q)
	id := ids.New()
	for range 3 {
		q.Hit(testHit(id, time.Now()))
	}
	q.View(id)
	cancel()
	select {
	case <-done:
	case <-time.After(hitsLastSend + 3*time.Second):
		t.Fatal("Run did not return")
	}
	raw, nraw, views, d := queueState(q)
	if raw != 0 || nraw != 0 || views != 0 || len(q.lines) != 0 || q.flight != nil {
		t.Fatalf("left in memory: %d raw (%d counted), %d sites with views, %d lines, flight %v", raw, nraw, views, len(q.lines), q.flight != nil)
	}
	if d.unsent != 4 { // three raw hits, one view in the batch not taken
		t.Errorf("unsent %d, want 4", d.unsent)
	}
	if got := log.String(); !strings.Contains(got, "not sent to the writer at shutdown") || !strings.Contains(got, "raw=3") {
		t.Errorf("the shutdown log:\n%s", got)
	}
	noTraces(t, "the log", []byte(log.String()))
}

// askedCtx calls asked whenever its Done is asked for.
type askedCtx struct {
	context.Context
	asked func()
}

func (c askedCtx) Done() <-chan struct{} {
	c.asked()
	return c.Context.Done()
}

// Run takes hits before it first waits on its context. The cluster tests
// start a follower's queue with a context that tells them when it is waited
// on, and send their first hit only then.
func TestRunTakesHitsBeforeItWaits(t *testing.T) {
	q, _ := unitQueueAt(t, &fakeHitsNode{salt: salt32}, time.Now)
	ctx, cancel := context.WithCancel(context.Background())
	asks, early := 0, 0
	q.Run(askedCtx{ctx, func() {
		q.mu.Lock()
		running := q.running
		q.mu.Unlock()
		if asks++; !running && ctx.Err() == nil {
			early++
		}
		cancel() // Run ends at its first wait
	}})
	if asks == 0 || early != 0 {
		t.Errorf("Run asked for its context's end %d times, %d of them before it took hits", asks, early)
	}
}

// A hit that comes just as Run ends is sent in the last round or
// dropped and counted, never stranded: every hit is accounted for, and
// nothing is left in memory.
func TestHitsRacingTheStopAreSentOrCounted(t *testing.T) {
	const n = 3000
	for i := range 20 {
		link := &fakeHitsNode{salt: salt32}
		q, _ := unitQueueAt(t, link, time.Now)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			q.Run(ctx)
		}()
		waitRunning(t, q)
		id := ids.New()
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range n {
				q.Hit(testHit(id, time.Now()))
				if j == n/2 {
					cancel()
				}
			}
		}()
		wg.Wait()
		select {
		case <-done:
		case <-time.After(hitsLastSend + 3*time.Second):
			t.Fatal("Run did not return")
		}
		sent := 0
		for _, s := range link.takeSends() {
			sent += len(decodeBatch(t, s.batch).Lines)
		}
		raw, nraw, _, d := queueState(q)
		if raw != 0 || nraw != 0 || len(q.lines) != 0 || q.flight != nil {
			t.Fatalf("round %d: left in memory: %d raw (%d counted), %d lines, flight %v", i, raw, nraw, len(q.lines), q.flight != nil)
		}
		if got := int64(sent) + d.idle + d.unsent + d.raw + d.lines; got != n {
			t.Fatalf("round %d: %d sent + %d idle + %d unsent + %d raw + %d lines = %d, want %d", i, sent, d.idle, d.unsent, d.raw, d.lines, got, n)
		}
	}
}
