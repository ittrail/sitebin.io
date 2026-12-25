//go:build ee

package repl

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/delta"
	"github.com/ittrail/sitebin.io/ee/cluster/internal/featured"
	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/ee/cluster/wire"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/store"
)

// syncBuffer is a log sink the handlers and the test can share.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type rigOpts struct {
	maxStreams  int
	onChunk     func(unit, path string, sent int64)
	detached    bool
	wrap        func(Locks) Locks
	readTimeout time.Duration
	journal     journal.Options
	noFeatured  bool
	streamMax   time.Duration
	maxManifest int
	// peerHeader names each request's peer by its X-Test-Peer header, so one
	// test can speak as several peers over loopback.
	peerHeader bool
	digestTTL  time.Duration // a nanosecond (a fresh walk per request) when zero
}

const testPeer = "X-Test-Peer"

// rig is a featured writer root, its journal and a Writer served over plain
// HTTP (the peer gate is not under test here).
type rig struct {
	dir  string
	root *featured.Root
	j    *journal.Journal
	w    *Writer
	srv  *httptest.Server
	logs *syncBuffer
}

func newRig(t *testing.T, o rigOpts) *rig {
	t.Helper()
	dir := t.TempDir()
	rg := &rig{dir: dir, logs: &syncBuffer{}}
	if !o.noFeatured {
		rg.root = featured.Build(t, dir, featured.Options{})
	}
	jo := o.journal
	if jo.FlushEvery == 0 {
		jo.FlushEvery = 10 * time.Millisecond
	}
	if jo.Logger == nil {
		jo.Logger = slog.New(slog.NewTextHandler(rg.logs, nil))
	}
	j, err := journal.Open(filepath.Join(dir, filepath.FromSlash(units.JournalDir)), 1, jo)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	rg.j = j
	w, err := NewWriter(WriterOptions{
		DataDir:    dir,
		Journal:    j,
		Logger:     slog.New(slog.NewTextHandler(rg.logs, nil)),
		DigestTTL:  max(o.digestTTL, time.Nanosecond), // by default every test request walks afresh
		MaxStreams: o.maxStreams,
		StreamMax:  o.streamMax,
		OnChunk:    o.onChunk,
	})
	if err != nil {
		t.Fatal(err)
	}
	if o.peerHeader {
		w.peerOf = func(r *http.Request) string { return r.Header.Get(testPeer) }
	}
	if o.maxManifest > 0 {
		w.maxManifest = o.maxManifest
	}
	rg.w = w
	mux := http.NewServeMux()
	w.Register(mux.Handle)
	if !o.detached && rg.root != nil {
		rg.attach(o.wrap)
	}
	srv := httptest.NewUnstartedServer(mux)
	if o.readTimeout > 0 {
		srv.Config.ReadTimeout = o.readTimeout
	}
	srv.Start()
	t.Cleanup(srv.Close)
	rg.srv = srv
	return rg
}

func (rg *rig) attach(wrap func(Locks) Locks) {
	l := NewLocks(rg.root.Store.ReadUnit, rg.root.Accounts.WithLock, rg.root.Owner.WithLock)
	if wrap != nil {
		l = wrap(l)
	}
	rg.w.Attach(l)
}

func (rg *rig) url(path string, q url.Values) string {
	u := rg.srv.URL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u
}

func (rg *rig) get(t *testing.T, path string, q url.Values) *http.Response {
	t.Helper()
	resp, err := http.Get(rg.url(path, q))
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// getAs GETs as the named peer (with peerHeader).
func (rg *rig) getAs(t *testing.T, peer, path string, q url.Values) *http.Response {
	t.Helper()
	req, _ := http.NewRequest("GET", rg.url(path, q), nil)
	req.Header.Set(testPeer, peer)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// getJSON GETs and decodes a 200 into v; it returns the status and, for any
// other status, the error code.
func (rg *rig) getJSON(t *testing.T, path string, q url.Values, v any) (int, string) {
	t.Helper()
	return decodeAnswer(t, rg.get(t, path, q), v)
}

func decodeAnswer(t *testing.T, resp *http.Response, v any) (int, string) {
	t.Helper()
	if resp.StatusCode != http.StatusOK {
		var pe *wire.PeerError
		errors.As(wire.DecodePeerError(resp), &pe)
		return resp.StatusCode, pe.Code
	}
	defer resp.Body.Close()
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("an answer without Cache-Control: no-store")
	}
	if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
		t.Fatalf("decoding the answer: %v", err)
	}
	return resp.StatusCode, ""
}

func q(kv ...string) url.Values {
	v := url.Values{}
	for i := 0; i+1 < len(kv); i += 2 {
		v.Set(kv[i], kv[i+1])
	}
	return v
}

func (rg *rig) journalCall(t *testing.T, after, wait string) (JournalAnswer, int, string) {
	t.Helper()
	var a JournalAnswer
	st, code := rg.getJSON(t, JournalPath, q("after", after, "wait", wait), &a)
	return a, st, code
}

func unitsOf(recs []journal.Record) []string {
	var out []string
	for _, r := range recs {
		out = append(out, r.Unit)
	}
	return out
}

func TestJournalLongPoll(t *testing.T) {
	rg := newRig(t, rigOpts{})
	j := rg.j

	// Records after the position come at once.
	j.Mark(store.UnitZones, true)
	if err := j.Flush(); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	a, st, code := rg.journalCall(t, "1.0", "5s")
	if st != 200 {
		t.Fatalf("journal = %d %s", st, code)
	}
	if time.Since(start) > time.Second {
		t.Errorf("records waited %v", time.Since(start))
	}
	if !slices.Equal(unitsOf(a.Records), []string{store.UnitZones}) || a.Records[0].Seq != 1 {
		t.Fatalf("records = %+v", a.Records)
	}
	if a.Protocol != wire.Protocol || a.Epoch != 1 || a.Head != 1 || a.Next != 1 || a.Boot != j.Boot() || a.Boot == "" || a.ServingFormat != store.ServingFormat {
		t.Fatalf("answer = %+v", a)
	}

	// None after it: a Mark and a Flush from elsewhere wake the request.
	go func() {
		time.Sleep(200 * time.Millisecond)
		j.Mark(store.UnitSecret, true)
		j.Flush()
	}()
	start = time.Now()
	a, st, code = rg.journalCall(t, "1.1", "10s")
	if st != 200 || !slices.Equal(unitsOf(a.Records), []string{store.UnitSecret}) || a.Head != 2 || a.Next != 2 {
		t.Fatalf("woken answer = %d %s %+v", st, code, a)
	}
	if el := time.Since(start); el > 1200*time.Millisecond {
		t.Errorf("the mark woke the request after %v", el)
	}

	// Nothing at all: the answer comes after wait, with no records.
	start = time.Now()
	a, st, code = rg.journalCall(t, "1.2", "1s")
	el := time.Since(start)
	if st != 200 || len(a.Records) != 0 || a.Head != 2 || a.Next != 2 || a.Boot != j.Boot() {
		t.Fatalf("idle answer = %d %s %+v", st, code, a)
	}
	if el < 900*time.Millisecond || el > 3*time.Second {
		t.Errorf("the idle answer came after %v, want about 1s", el)
	}
}

// The cursor is next, the last record answered; head may run ahead of it.
func TestJournalNextNotHead(t *testing.T) {
	rg := newRig(t, rigOpts{noFeatured: true})
	for i := range MaxRecords + 5 {
		rg.j.Mark(fmt.Sprintf("index/edit-index/k%05d", i), true)
	}
	if err := rg.j.Flush(); err != nil {
		t.Fatal(err)
	}
	a, st, code := rg.journalCall(t, "1.0", "0s")
	if st != 200 || len(a.Records) != MaxRecords {
		t.Fatalf("a full page = %d %s, %d records", st, code, len(a.Records))
	}
	if a.Head != MaxRecords+5 || a.Next != MaxRecords || a.Records[len(a.Records)-1].Seq != a.Next {
		t.Fatalf("head %d, next %d, last record %d", a.Head, a.Next, a.Records[len(a.Records)-1].Seq)
	}
	a, st, _ = rg.journalCall(t, "1."+strconv.FormatUint(a.Next, 10), "0s")
	if st != 200 || len(a.Records) != 5 || a.Next != MaxRecords+5 {
		t.Fatalf("the rest = %d, %d records, next %d", st, len(a.Records), a.Next)
	}
}

func TestJournalBadRequest(t *testing.T) {
	rg := newRig(t, rigOpts{})
	for _, c := range []struct{ after, wait string }{
		{"", "1s"}, {"1", "1s"}, {"1.x", "1s"}, {"-1.0", "1s"}, {"1.0.0", "1s"}, {"<script>", "1s"},
		{"1.0", "soon"}, {"1.0", "-1s"},
	} {
		resp := rg.get(t, JournalPath, q("after", c.after, "wait", c.wait))
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 400 || !strings.Contains(string(body), `"BAD_REQUEST"`) {
			t.Errorf("after=%q wait=%q: %d %s", c.after, c.wait, resp.StatusCode, body)
		}
		if c.after != "" && strings.Contains(string(body), c.after) || strings.Contains(string(body), "script") {
			t.Errorf("after=%q: the refusal echoes the query: %s", c.after, body)
		}
	}
}

func TestJournal410(t *testing.T) {
	rg := newRig(t, rigOpts{journal: journal.Options{SegmentBytes: 64, MaxBytes: 128}})
	j := rg.j
	for i := 0; i < 20; i++ {
		j.Mark(fmt.Sprintf("index/edit-index/k%02d", i), true)
		if err := j.Flush(); err != nil {
			t.Fatal(err)
		}
	}
	head, err := j.Head()
	if err != nil || head.Seq != 20 {
		t.Fatalf("head = %v, %v", head, err)
	}
	for name, after := range map[string]string{
		"another epoch":     "2.20",
		"an older epoch":    "0.0",
		"outside retention": "1.0",
		"ahead":             "1.25",
	} {
		resp := rg.get(t, JournalPath, q("after", after, "wait", "0s"))
		var body struct {
			Error string `json:"error"`
			JournalAnswer
		}
		json.NewDecoder(resp.Body).Decode(&body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusGone || body.Error != "RECONCILE" {
			t.Errorf("%s: %d %q", name, resp.StatusCode, body.Error)
			continue
		}
		// The refusal says where the writer stands, so the follower can go
		// on from there once it has reconciled.
		if body.Head != 20 || body.Epoch != 1 || body.Boot != j.Boot() || body.Protocol != wire.Protocol || len(body.Records) != 0 {
			t.Errorf("%s: the 410 does not carry the head: %+v", name, body.JournalAnswer)
		}
	}
	// Inside retention it still answers.
	if a, st, code := rg.journalCall(t, "1.19", "0s"); st != 200 || len(a.Records) != 1 || a.Records[0].Seq != 20 {
		t.Fatalf("inside retention = %d %s %+v", st, code, a)
	}
}

// fakeClock is a settable clock for the journal.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// A journal that cannot make marks durable, or that is closed, never answers
// "nothing changed".
func TestJournalStalledAndClosed(t *testing.T) {
	clock := &fakeClock{t: time.Now()}
	rg := newRig(t, rigOpts{noFeatured: true, journal: journal.Options{FlushEvery: time.Hour, Now: clock.Now}})
	if _, st, code := rg.journalCall(t, "1.0", "0s"); st != 200 {
		t.Fatalf("a quiet journal = %d %s", st, code)
	}
	rg.j.Mark(store.UnitZones, true)
	clock.Add(11 * time.Second) // the mark is due and nothing made it durable
	for _, wait := range []string{"0s", "1s"} {
		resp := rg.get(t, JournalPath, q("after", "1.0", "wait", wait))
		var pe *wire.PeerError
		errors.As(wire.DecodePeerError(resp), &pe)
		if resp.StatusCode != 503 || pe.Code != "STALLED" {
			t.Fatalf("stalled journal, wait=%s: %d %+v", wait, resp.StatusCode, pe)
		}
	}
	rg.j.Close()
	resp := rg.get(t, JournalPath, q("after", "1.0", "wait", "1s"))
	var pe *wire.PeerError
	errors.As(wire.DecodePeerError(resp), &pe)
	if resp.StatusCode != 503 || pe.Code != "CLOSED" {
		t.Fatalf("closed journal: %d %+v", resp.StatusCode, pe)
	}
}

// A long poll that is parked when the journal closes answers CLOSED, never an
// empty 200.
func TestParkedPollSeesClose(t *testing.T) {
	rg := newRig(t, rigOpts{noFeatured: true})
	done := make(chan *http.Response, 1)
	go func() {
		resp, err := http.Get(rg.url(JournalPath, q("after", "1.0", "wait", "10s")))
		if err != nil {
			done <- nil
			return
		}
		done <- resp
	}()
	waitFor(t, func() bool { return rg.w.pollsHeld() == 1 })
	time.Sleep(50 * time.Millisecond) // into Wait
	rg.j.Close()
	resp := <-done
	if resp == nil {
		t.Fatal("no answer")
	}
	var pe *wire.PeerError
	errors.As(wire.DecodePeerError(resp), &pe)
	if resp.StatusCode != 503 || pe.Code != "CLOSED" {
		t.Fatalf("parked poll at close: %d %+v", resp.StatusCode, pe)
	}
}

func TestLongPollOutlivesReadTimeout(t *testing.T) {
	rg := newRig(t, rigOpts{noFeatured: true, readTimeout: 500 * time.Millisecond})
	start := time.Now()
	a, st, code := rg.journalCall(t, "1.0", "2s")
	if st != 200 || len(a.Records) != 0 {
		t.Fatalf("long poll = %d %s %+v", st, code, a)
	}
	if el := time.Since(start); el < 1900*time.Millisecond {
		t.Fatalf("the long poll answered after %v, before its wait", el)
	}
}

func TestJournalPollsBoundedPerPeer(t *testing.T) {
	rg := newRig(t, rigOpts{noFeatured: true})
	var wg sync.WaitGroup
	results := make(chan int, pollsPerPeer)
	for range pollsPerPeer {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := http.Get(rg.url(JournalPath, q("after", "1.0", "wait", "10s")))
			if err != nil {
				results <- 0
				return
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			results <- resp.StatusCode
		}()
	}
	waitFor(t, func() bool { return rg.w.pollsHeld() == pollsPerPeer })
	resp := rg.get(t, JournalPath, q("after", "1.0", "wait", "10s"))
	var pe *wire.PeerError
	retry := resp.Header.Get("Retry-After")
	errors.As(wire.DecodePeerError(resp), &pe)
	if resp.StatusCode != 503 || pe.Code != "BUSY" || retry != "1" {
		t.Fatalf("a poll over the per-peer cap: %d %+v Retry-After %q", resp.StatusCode, pe, retry)
	}
	rg.j.Mark(store.UnitZones, true)
	rg.j.Flush()
	wg.Wait()
	close(results)
	for st := range results {
		if st != 200 {
			t.Errorf("a parked poll answered %d", st)
		}
	}
	waitFreed(t, "poll slots", rg.w.pollsHeld)
}

// waitFreed waits, bounded, until held reports no slot taken, and fails
// naming what is still held. A handler frees its slot when it returns,
// which can be after its client has read the answer to its end: writeBody
// flushes the whole answer first.
func waitFreed(t *testing.T, what string, held func() int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		n := held()
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s leaked: %d still held 5 s after every answer was read", what, n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// allDigests pages through the digests at the given page size.
func (rg *rig) allDigests(t *testing.T, limit int) (digests []UnitDigest, failed []string) {
	t.Helper()
	after := ""
	for pages := 0; ; pages++ {
		if pages > 10000 {
			t.Fatal("the digests never end")
		}
		var a DigestsAnswer
		if st, code := rg.getJSON(t, DigestsPath, q("after", after, "limit", strconv.Itoa(limit)), &a); st != 200 {
			t.Fatalf("digests = %d %s", st, code)
		}
		if len(a.Units)+len(a.Failed) > limit {
			t.Fatalf("a page of %d holds %d", limit, len(a.Units)+len(a.Failed))
		}
		digests = append(digests, a.Units...)
		failed = append(failed, a.Failed...)
		if a.Next == "" {
			return digests, failed
		}
		if a.Next <= after {
			t.Fatalf("next %q does not move past %q", a.Next, after)
		}
		after = a.Next
	}
}

func walkDigests(t *testing.T, dir string) ([]UnitDigest, []string) {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	res, err := units.Walk(root, time.Now(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	var out []UnitDigest
	for name, m := range res.Units {
		out = append(out, UnitDigest{Unit: name, Digest: m.Digest()})
	}
	slices.SortFunc(out, func(a, b UnitDigest) int { return strings.Compare(a.Unit, b.Unit) })
	return out, res.Failed
}

func TestDigestsPaged(t *testing.T) {
	rg := newRig(t, rigOpts{})
	got, failed := rg.allDigests(t, 7)
	want, _ := walkDigests(t, rg.dir)
	if len(want) < 30 {
		t.Fatalf("the featured root has only %d units", len(want))
	}
	if !slices.Equal(got, want) {
		t.Fatalf("paged digests differ from units.Walk:\n got %v\nwant %v", got, want)
	}
	if len(failed) != 0 {
		t.Fatalf("failed = %v", failed)
	}
	// One page holds at most MaxDigests; an oversized limit is clamped.
	var a DigestsAnswer
	if st, _ := rg.getJSON(t, DigestsPath, q("limit", strconv.Itoa(10*MaxDigests)), &a); st != 200 || len(a.Units) != len(want) || a.Next != "" {
		t.Fatalf("an oversized limit = %d, %d units, next %q", st, len(a.Units), a.Next)
	}
	for _, bad := range []url.Values{q("limit", "0"), q("limit", "-3"), q("limit", "x"), q("after", "../etc")} {
		if st, code := rg.getJSON(t, DigestsPath, bad, &a); st != 400 || (code != "BAD_REQUEST" && code != "BAD_UNIT") {
			t.Errorf("%v = %d %s", bad, st, code)
		}
	}
}

// digestsAt GETs one digests page with the given query.
func (rg *rig) digestsAt(t *testing.T, v url.Values) DigestsAnswer {
	t.Helper()
	var a DigestsAnswer
	if st, code := rg.getJSON(t, DigestsPath, v, &a); st != 200 {
		t.Fatalf("digests %v = %d %s", v, st, code)
	}
	return a
}

// Every page carries the journal head its walk began at, read before
// the walk.
func TestDigestsCarryHead(t *testing.T) {
	rg := newRig(t, rigOpts{})
	rg.j.Mark(store.UnitZones, true)
	if err := rg.j.Flush(); err != nil {
		t.Fatal(err)
	}
	head, _ := rg.j.Head()
	during := make(chan journal.Position, 1)
	rg.w.setWalkHook(func() {
		// a mark made while the walk runs is past the head it reports
		rg.j.Mark(store.UnitReports, true)
		rg.j.Flush()
		h, _ := rg.j.Head()
		during <- h
	})
	a := rg.digestsAt(t, q("limit", "3"))
	if inside := <-during; a.Head != head.String() || inside.Seq <= head.Seq {
		t.Fatalf("head %q, journal before %v, during %v", a.Head, head, inside)
	}
	rg.w.setWalkHook(nil)
	if b := rg.digestsAt(t, q("after", a.Next)); b.Head == "" {
		t.Fatal("a later page has no head")
	}
}

// A min no walk can ever cover — past the journal's head, or of another
// epoch — is refused with 409 AHEAD, and never forces a walk.
func TestDigestsRefuseUncoverableMin(t *testing.T) {
	rg := newRig(t, rigOpts{digestTTL: time.Hour})
	head, _ := rg.j.Head()
	for _, m := range []journal.Position{
		{Epoch: head.Epoch, Seq: head.Seq + 1},
		{Epoch: head.Epoch + 1, Seq: 0},
		{Epoch: head.Epoch - 1, Seq: head.Seq},
	} {
		var a DigestsAnswer
		if st, code := rg.getJSON(t, DigestsPath, q("min", m.String()), &a); st != http.StatusConflict || code != CodeAhead {
			t.Errorf("min=%v = %d %s", m, st, code)
		}
	}
	if w := rg.w.walks.Load(); w != 0 {
		t.Fatalf("an uncoverable min made %d walks", w)
	}
	if a := rg.digestsAt(t, q("min", head.String())); a.Head != head.String() || rg.w.walks.Load() != 1 {
		t.Fatalf("min at the head: head %q, %d walks", a.Head, rg.w.walks.Load())
	}
}

// A cached walk is served while it began at or past min; one older than
// min is walked afresh. A bad min is refused.
func TestDigestsMinWalksAfresh(t *testing.T) {
	rg := newRig(t, rigOpts{digestTTL: time.Hour})
	first := rg.digestsAt(t, nil)
	if rg.w.walks.Load() != 1 {
		t.Fatalf("walks = %d", rg.w.walks.Load())
	}
	rg.j.Mark(store.UnitZones, true)
	if err := rg.j.Flush(); err != nil {
		t.Fatal(err)
	}
	head, _ := rg.j.Head()
	if a := rg.digestsAt(t, nil); a.Head != first.Head || rg.w.walks.Load() != 1 {
		t.Fatalf("without min: head %q, %d walks", a.Head, rg.w.walks.Load())
	}
	if a := rg.digestsAt(t, q("min", first.Head)); a.Head != first.Head || rg.w.walks.Load() != 1 {
		t.Fatalf("min at the cached head: head %q, %d walks", a.Head, rg.w.walks.Load())
	}
	if a := rg.digestsAt(t, q("min", head.String())); a.Head != head.String() || rg.w.walks.Load() != 2 {
		t.Fatalf("min past the cached head: head %q, %d walks", a.Head, rg.w.walks.Load())
	}
	var a DigestsAnswer
	for _, bad := range []string{"x", "1", "1.x", "-1.0"} {
		if st, code := rg.getJSON(t, DigestsPath, q("min", bad), &a); st != 400 || code != CodeBadRequest {
			t.Errorf("min=%q = %d %s", bad, st, code)
		}
	}
}

// Concurrent requests whose min the walk running covers wait for it and
// share it. Every request is counted as it reaches the walk's mutex, and the
// walk is released only once all of them wait there: the others queued
// behind it, and were not merely served from a cache made before they came.
func TestDigestsMinSharesOneWalk(t *testing.T) {
	rg := newRig(t, rigOpts{digestTTL: time.Hour})
	head, _ := rg.j.Head()
	entered, release := make(chan struct{}), make(chan struct{})
	var once, released sync.Once
	unhold := func() { released.Do(func() { close(release) }) }
	t.Cleanup(unhold) // before the rig's server closes, which waits for its handlers
	rg.w.setWalkHook(func() {
		once.Do(func() { close(entered) })
		<-release
	})
	var waiting atomic.Int32
	rg.w.setDigestWaitHook(func() { waiting.Add(1) })
	const n = 5
	heads := make(chan string, n)
	for range n {
		go func() {
			var a DigestsAnswer
			st, code := rg.getJSON(t, DigestsPath, q("min", head.String()), &a)
			if st != 200 {
				t.Errorf("digests = %d %s", st, code)
			}
			heads <- a.Head
		}()
	}
	<-entered
	waitFor(t, func() bool { return waiting.Load() == n }) // the walker and the n-1 behind it
	if w := rg.w.walks.Load(); w != 1 {
		t.Fatalf("%d walks before the release", w)
	}
	unhold()
	for range n {
		if h := <-heads; h != head.String() {
			t.Errorf("head %q, want %q", h, head)
		}
	}
	if w := rg.w.walks.Load(); w != 1 {
		t.Fatalf("%d concurrent requests made %d walks", n, w)
	}
}

// A writer without its sites/ folder never answers a list
// a follower could delete by.
func TestDigestsRefuseWithoutSitesDir(t *testing.T) {
	rg := newRig(t, rigOpts{})
	id := rg.root.Sites["plain"].ViewID
	rg.allDigests(t, MaxDigests) // a cached walk must not hide it
	if err := os.Rename(filepath.Join(rg.dir, "sites"), filepath.Join(rg.dir, "sites-away")); err != nil {
		t.Fatal(err)
	}
	var a DigestsAnswer
	if st, code := rg.getJSON(t, DigestsPath, nil, &a); st != 500 || code != "WALK_FAILED" {
		t.Fatalf("digests without sites/ = %d %s", st, code)
	}
	for _, unit := range []string{store.SiteUnit(id), store.SiteStatsUnit(id), store.SiteGitUnit(id)} {
		var m ManifestAnswer
		if st, code := rg.getJSON(t, ManifestPath, q("unit", unit), &m); st != 500 || code != "WALK_FAILED" {
			t.Errorf("manifest %s without sites/ = %d %s", unit, st, code)
		}
	}
	var s SiteAnswer
	if st, code := rg.getJSON(t, SitePath, q("id", id), &s); st != 500 || code != "WALK_FAILED" {
		t.Errorf("site without sites/ = %d %s (exists %v)", st, code, s.Exists)
	}
}

// A site folder that cannot be listed is reported as failed, and every
// other unit is still answered. Runs as a non-root unix user.
func TestDigestsNeverPartial(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a non-root unix user")
	}
	rg := newRig(t, rigOpts{})
	id := rg.root.Sites["plain"].ViewID
	before, _ := walkDigests(t, rg.dir)
	folder := filepath.Join(rg.dir, "sites", id)
	if err := os.Chmod(folder, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(folder, 0o755) })
	got, failed := rg.allDigests(t, 7)
	wantFailed := []string{store.SiteUnit(id), store.SiteGitUnit(id), store.SiteStatsUnit(id)}
	if !slices.Equal(failed, wantFailed) {
		t.Fatalf("failed = %v, want %v", failed, wantFailed)
	}
	var want []UnitDigest
	for _, d := range before {
		if !slices.Contains(wantFailed, d.Unit) {
			want = append(want, d)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("the other units are not all present:\n got %v\nwant %v", got, want)
	}
	var m ManifestAnswer
	if st, code := rg.getJSON(t, ManifestPath, q("unit", store.SiteUnit(id)), &m); st != 500 || code != "WALK_FAILED" {
		t.Fatalf("manifest of a failed unit = %d %s", st, code)
	}
}

func TestDigestsIgnoreStrayPaths(t *testing.T) {
	rg := newRig(t, rigOpts{})
	before, _ := rg.allDigests(t, MaxDigests)
	for _, rel := range []string{"lost+found/x", "lost+found/deep/y"} {
		p := filepath.Join(rg.dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("stray"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	after, failed := rg.allDigests(t, MaxDigests)
	if !slices.Equal(before, after) || len(failed) != 0 {
		t.Fatalf("a stray path changed the digests:\nbefore %v\n after %v\nfailed %v", before, after, failed)
	}
}

// hookLocks runs inside before fn, inside the wrapped lock.
type hookLocks struct {
	Locks
	inside func(u units.Unit)
}

func (h hookLocks) ReadUnit(u units.Unit, fn func() error) error {
	return h.Locks.ReadUnit(u, func() error { h.inside(u); return fn() })
}

func TestManifestUnderSiteLock(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	rg := newRig(t, rigOpts{wrap: func(l Locks) Locks {
		return hookLocks{Locks: l, inside: func(u units.Unit) {
			if u.Kind == units.Site {
				once.Do(func() { close(entered); <-release })
			}
		}}
	}})
	site := rg.root.Sites["plain"]
	answered := make(chan ManifestAnswer, 1)
	go func() {
		var m ManifestAnswer
		resp, err := http.Get(rg.url(ManifestPath, q("unit", store.SiteUnit(site.ViewID))))
		if err == nil && resp.StatusCode == 200 {
			json.NewDecoder(resp.Body).Decode(&m)
			resp.Body.Close()
		}
		answered <- m
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the manifest never took its lock")
	}
	saved := make(chan error, 1)
	go func() { saved <- rg.root.Store.SaveFile(site, "late.txt", strings.NewReader("late")) }()
	select {
	case err := <-saved:
		close(release)
		t.Fatalf("SaveFile did not wait for the manifest's lock (err %v)", err)
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	m := <-answered
	if m.Unit != store.SiteUnit(site.ViewID) || !m.Exists || m.Site == nil {
		t.Fatalf("manifest = %+v", m)
	}
	for _, e := range m.Entries {
		if strings.HasSuffix(e.Path, "/late.txt") {
			t.Fatal("the manifest lists a file written after its walk")
		}
	}
	if err := <-saved; err != nil {
		t.Fatal(err)
	}
}

func TestManifestCarriesSiteState(t *testing.T) {
	rg := newRig(t, rigOpts{})
	for role, trusted := range map[string]bool{"private": false, "trusted": true} {
		site := rg.root.Sites[role]
		metaPath := filepath.Join(site.Dir(), "meta.json")
		raw, err := os.ReadFile(metaPath)
		if err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(metaPath)
		if err != nil {
			t.Fatal(err)
		}
		var m ManifestAnswer
		if st, code := rg.getJSON(t, ManifestPath, q("unit", store.SiteUnit(site.ViewID)), &m); st != 200 {
			t.Fatalf("%s: manifest = %d %s", role, st, code)
		}
		var s SiteAnswer
		if st, code := rg.getJSON(t, SitePath, q("id", site.ViewID), &s); st != 200 {
			t.Fatalf("%s: site = %d %s", role, st, code)
		}
		for name, a := range map[string]*SiteAnswer{"manifest": m.Site, "site": &s} {
			if a == nil {
				t.Fatalf("%s %s: no site state", role, name)
			}
			if !a.Exists || !bytes.Equal(a.Meta, raw) || a.Trusted != trusted || a.Mtime != fi.ModTime().UnixNano() || a.Mode != uint32(fi.Mode().Perm()) {
				t.Errorf("%s %s: %+v (meta equal %v), want trusted %v", role, name, a, bytes.Equal(a.Meta, raw), trusted)
			}
		}
		if !m.Exists || len(m.Entries) == 0 {
			t.Errorf("%s: the manifest lists nothing", role)
		}
	}
	// A unit that is no site carries no site state; a site that is gone is a
	// 200 with exists false; a malformed id is refused.
	var m ManifestAnswer
	if st, _ := rg.getJSON(t, ManifestPath, q("unit", store.UnitZones), &m); st != 200 || m.Site != nil {
		t.Errorf("zones manifest = %d, site %+v", st, m.Site)
	}
	var s SiteAnswer
	if st, _ := rg.getJSON(t, SitePath, q("id", ids.New()), &s); st != 200 || s.Exists || s.Meta != nil {
		t.Errorf("a site that is not there = %d %+v", st, s)
	}
	for _, bad := range []string{"", "../x", "ABC", strings.Repeat("a", 26) + "/stats"} {
		if st, code := rg.getJSON(t, SitePath, q("id", bad), &s); st != 400 {
			t.Errorf("site id %q = %d %s", bad, st, code)
		}
	}
	if st, code := rg.getJSON(t, ManifestPath, q("unit", "nope"), &m); st != 400 || code != "BAD_UNIT" {
		t.Errorf("unit nope = %d %s", st, code)
	}
}

// An expired salt is never offered.
func TestExpiredSaltNotOffered(t *testing.T) {
	rg := newRig(t, rigOpts{})
	old := "analytics/salts/2001-01-01"
	if err := os.WriteFile(filepath.Join(rg.dir, filepath.FromSlash(old)), bytes.Repeat([]byte{7}, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	var m ManifestAnswer
	if st, code := rg.getJSON(t, ManifestPath, q("unit", store.UnitSalts), &m); st != 200 {
		t.Fatalf("salts manifest = %d %s", st, code)
	}
	for _, e := range m.Entries {
		if e.Path == old {
			t.Fatal("the manifest offers an expired salt")
		}
	}
	resp := rg.get(t, FilePath, q("unit", store.UnitSalts, "path", old))
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 404 || bytes.Contains(body, bytes.Repeat([]byte{7}, 32)) {
		t.Fatalf("an expired salt's file = %d", resp.StatusCode)
	}
}

func fileURL(unit, path string) url.Values { return q("unit", unit, "path", path) }

func TestFileStreamsWithStat(t *testing.T) {
	rg := newRig(t, rigOpts{})
	site := rg.root.Sites["plain"]
	rel := "sites/" + site.ViewID + "/files/index.html"
	p := filepath.Join(rg.dir, filepath.FromSlash(rel))
	want, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	resp := rg.get(t, FilePath, fileURL(store.SiteUnit(site.ViewID), rel))
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("file = %d", resp.StatusCode)
	}
	if resp.Header.Get(HeaderSize) != strconv.FormatInt(fi.Size(), 10) ||
		resp.Header.Get(HeaderMtime) != strconv.FormatInt(fi.ModTime().UnixNano(), 10) ||
		resp.Header.Get(HeaderMode) != strconv.FormatUint(uint64(fi.Mode().Perm()), 10) {
		t.Fatalf("headers %v, stat size %d mtime %d mode %o", resp.Header, fi.Size(), fi.ModTime().UnixNano(), fi.Mode().Perm())
	}
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("body differs: %d bytes, want %d", len(got), len(want))
	}
	sum := sha256.Sum256(want)
	if resp.Trailer.Get(TrailerSHA) != hex.EncodeToString(sum[:]) || resp.Trailer.Get(TrailerChanged) != "false" {
		t.Fatalf("trailers = %v", resp.Trailer)
	}
}

func TestFileRefusesOutsideUnit(t *testing.T) {
	rg := newRig(t, rigOpts{})
	rg.root.Junk(t)
	plain, other := rg.root.Sites["plain"].ViewID, rg.root.Sites["trusted"].ViewID
	secret, err := os.ReadFile(filepath.Join(rg.dir, "sites", other, "files", "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	sp := "sites/" + plain
	type tc struct{ unit, path string }
	cases := []tc{
		{store.SiteUnit(plain), "sites/" + other + "/files/index.html"},               // another unit's path
		{store.SiteUnit(plain), sp + "/files/../../" + other + "/files/index.html"},   // ..
		{store.SiteUnit(plain), sp + "/files/./index.html"},                           // not clean
		{store.SiteUnit(plain), "/" + sp + "/files/index.html"},                       // absolute
		{store.SiteUnit(plain), strings.ReplaceAll(sp+"/files/index.html", "/", `\`)}, // backslashes
		{store.SiteUnit(plain), ""},                                                   // nothing
		{store.SiteUnit(plain), sp + "/files/x.sbtmp-0123abcd"},                       // temp
		{store.SiteUnit(plain), sp + "/meta.json.tmp"},                                // temp
		{store.SiteUnit(plain), sp + "/.replace-commit-1/files/a"},                    // temp
		{store.SiteUnit(plain), "tmp/replace-" + plain + "-1/f"},                      // node-local
		{store.UnitSecret, "cluster/node/node.json"},                                  // node-local
		{units.NameClusterID, "cluster/cluster.json"},                                 // node-local
		{units.NameClusterCA, units.JournalDir + "/00000001.seg"},                     // node-local
		{store.SiteStatsUnit(plain), sp + "/meta.json"},                               // meta.json under the stats unit
		{store.SiteStatsUnit(plain), sp + "/files/index.html"},                        // a file under the stats unit
		{store.SiteUnit(plain), sp},                                                   // structural
		{store.SiteUnit(plain), "lost+found/x"},                                       // a stray
		{store.SiteUnit(other), "sites/" + other + "/files"},                          // a folder
		{store.SiteUnit(other), "sites/" + other + "/files/missing.html"},             // nothing there
	}
	// Links (unix): a link as the file, and a link as a parent folder.
	if err := os.Symlink("../../"+other+"/files/index.html", filepath.Join(rg.dir, "sites", plain, "files", "flink")); err == nil {
		cases = append(cases, tc{store.SiteUnit(plain), sp + "/files/flink"})
		if err := os.Symlink("../../"+other+"/files", filepath.Join(rg.dir, "sites", plain, "files", "dlink")); err != nil {
			t.Fatal(err)
		}
		cases = append(cases, tc{store.SiteUnit(plain), sp + "/files/dlink/index.html"})
		c := rg.root.Sites["container"].ViewID
		cases = append(cases, tc{store.SiteUnit(c), "sites/" + c + "/files/current/ibdata1"})
	} else {
		t.Logf("no symlinks here, the link cases are left out: %v", err)
	}
	for _, c := range cases {
		resp := rg.get(t, FilePath, fileURL(c.unit, c.path))
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 400 && resp.StatusCode != 404 {
			t.Errorf("unit %s path %q = %d", c.unit, c.path, resp.StatusCode)
		}
		if bytes.Contains(body, secret) || bytes.Contains(body, []byte("junk")) {
			t.Errorf("unit %s path %q: the refusal carries the bytes", c.unit, c.path)
		}
		if c.path != "" && (bytes.Contains(body, []byte(c.path)) || bytes.Contains(body, []byte(plain)) || bytes.Contains(body, []byte(other))) {
			t.Errorf("unit %s path %q: the refusal echoes the request: %s", c.unit, c.path, body)
		}
	}
	// A unit name that is none.
	resp := rg.get(t, FilePath, fileURL("site/../x", sp+"/files/index.html"))
	var pe *wire.PeerError
	errors.As(wire.DecodePeerError(resp), &pe)
	if resp.StatusCode != 400 || pe.Code != "BAD_UNIT" {
		t.Errorf("a bad unit = %d %+v", resp.StatusCode, pe)
	}
}

func TestFileChangedTrailer(t *testing.T) {
	var rewrote atomic.Bool
	var target string
	rg := newRig(t, rigOpts{onChunk: func(unit, path string, sent int64) {
		if path == "" || rewrote.Load() {
			return
		}
		f, err := os.OpenFile(target, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			panic(err)
		}
		f.Write([]byte("grown while it was read"))
		f.Close()
		rewrote.Store(true)
	}})
	site := rg.root.Sites["plain"]
	rel := "sites/" + site.ViewID + "/files/index.html"
	target = filepath.Join(rg.dir, filepath.FromSlash(rel))
	resp := rg.get(t, FilePath, fileURL(store.SiteUnit(site.ViewID), rel))
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("file = %d", resp.StatusCode)
	}
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !rewrote.Load() {
		t.Fatal("OnChunk never ran")
	}
	if resp.Trailer.Get(TrailerChanged) != "true" {
		t.Fatalf("Changed = %q after the file grew mid-stream", resp.Trailer.Get(TrailerChanged))
	}
	sum := sha256.Sum256(got)
	if resp.Trailer.Get(TrailerSHA) != hex.EncodeToString(sum[:]) {
		t.Fatal("the sum is not of the bytes sent")
	}
	if strconv.Itoa(len(got)) != resp.Header.Get(HeaderSize) {
		t.Fatalf("sent %d bytes for a size of %s", len(got), resp.Header.Get(HeaderSize))
	}
}

// A stream that fails once the answer began cuts the connection; the
// follower sees a broken body and no trailer, never one that looks valid.
func TestStreamErrorCutsTheBody(t *testing.T) {
	rg := newRig(t, rigOpts{})
	site := rg.root.Sites["plain"]
	u, _ := units.Parse(store.SiteUnit(site.ViewID))
	rel := "sites/" + site.ViewID + "/files/index.html"
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rg.w.stream(rw, u, rel, func(src io.Reader, out io.Writer) ([32]byte, error) {
			io.CopyN(out, src, 3*chunkSize)
			return sha256.Sum256(nil), errors.New("the disk went away")
		})
	}))
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if _, err := io.ReadAll(resp.Body); err == nil {
		t.Fatal("a failed stream ended like a complete one")
	}
	if resp.Trailer.Get(TrailerSHA) != "" || resp.Trailer.Get(TrailerChanged) != "" {
		t.Fatalf("a failed stream sent trailers: %v", resp.Trailer)
	}
}

// edit changes a copy of b in a few places, inserting and deleting bytes.
func edit(b []byte) []byte {
	out := append([]byte(nil), b[:100_000]...)
	out = append(out, []byte("inserted by the follower's older copy")...)
	out = append(out, b[100_000:700_000]...)
	out = append(out, b[750_000:]...)
	out[1_500_000] ^= 0xff
	return out
}

func postDelta(t *testing.T, rg *rig, req DeltaRequest) *http.Response {
	t.Helper()
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Post(rg.url(DeltaPath, nil), "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestDeltaStreams(t *testing.T) {
	rg := newRig(t, rigOpts{})
	site := rg.root.Sites["plain"]
	rel := "sites/" + site.ViewID + "/files/index.html"
	want, err := os.ReadFile(filepath.Join(rg.dir, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	basis := edit(want)
	sig, err := delta.Sign(bytes.NewReader(basis), delta.BlockSize(int64(len(basis))))
	if err != nil {
		t.Fatal(err)
	}
	sb, err := sig.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	resp := postDelta(t, rg, DeltaRequest{Unit: store.SiteUnit(site.ViewID), Path: store.RawPath(rel), Signature: sb})
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("delta = %d", resp.StatusCode)
	}
	if resp.Header.Get(HeaderSize) != strconv.Itoa(len(want)) {
		t.Fatalf("size header %q", resp.Header.Get(HeaderSize))
	}
	ops, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	sum, _, err := delta.Patch(bytes.NewReader(basis), int64(len(basis)), bytes.NewReader(ops), &out)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Bytes(), want) {
		t.Fatal("Patch(basis, ops) is not the writer's file")
	}
	if resp.Trailer.Get(TrailerSHA) != hex.EncodeToString(sum[:]) || resp.Trailer.Get(TrailerChanged) != "false" {
		t.Fatalf("trailers %v, patched sum %x", resp.Trailer, sum)
	}
	if len(ops) > len(want)/4 {
		t.Errorf("the delta is %d bytes for a %d-byte file", len(ops), len(want))
	}
}

func TestDeltaRefuses(t *testing.T) {
	rg := newRig(t, rigOpts{})
	site := rg.root.Sites["plain"]
	unit, rel := store.SiteUnit(site.ViewID), "sites/"+site.ViewID+"/files/index.html"
	good, _ := delta.Signature{Block: delta.MinBlock}.MarshalBinary()
	for name, req := range map[string]DeltaRequest{
		"a signature it cannot read": {Unit: unit, Path: store.RawPath(rel), Signature: []byte("not a signature")},
		"no signature":               {Unit: unit, Path: store.RawPath(rel)},
		"a path outside the unit":    {Unit: unit, Path: store.RawPath("sites/" + rg.root.Sites["trusted"].ViewID + "/files/index.html"), Signature: good},
		"a bad unit":                 {Unit: "../x", Path: store.RawPath(rel), Signature: good},
	} {
		resp := postDelta(t, rg, req)
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 400 {
			t.Errorf("%s = %d", name, resp.StatusCode)
		}
	}
	// A body that is not JSON, and one over MaxDeltaRequest.
	for name, body := range map[string][]byte{
		"not JSON": []byte("{"),
		"too big":  bytes.Repeat([]byte(" "), MaxDeltaRequest+1),
	} {
		resp, err := http.Post(rg.url(DeltaPath, nil), "application/json", bytes.NewReader(body))
		if err != nil {
			// The writer may close the connection before the client has
			// written all of an oversized body.
			if name == "too big" {
				continue
			}
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 400 {
			t.Errorf("%s = %d", name, resp.StatusCode)
		}
	}
	// A file that is not there.
	resp := postDelta(t, rg, DeltaRequest{Unit: unit, Path: store.RawPath("sites/" + site.ViewID + "/files/missing"), Signature: good})
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("a missing file = %d", resp.StatusCode)
	}
	// An empty signature is a valid one: the whole file as literals.
	resp = postDelta(t, rg, DeltaRequest{Unit: unit, Path: store.RawPath(rel), Signature: good})
	ops, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var out bytes.Buffer
	if _, _, err := delta.Patch(bytes.NewReader(nil), 0, bytes.NewReader(ops), &out); err != nil || resp.StatusCode != 200 {
		t.Fatalf("an empty signature = %d, %v", resp.StatusCode, err)
	}
}

// holder holds file streams open in OnChunk until released.
type holder struct {
	hold    chan struct{}
	once    sync.Once
	started chan string
}

func newHolder() *holder { return &holder{hold: make(chan struct{}), started: make(chan string, 16)} }

func (h *holder) onChunk(unit, path string, sent int64) {
	if sent <= chunkSize {
		h.started <- path
	}
	<-h.hold
}

func (h *holder) release() { h.once.Do(func() { close(h.hold) }) }

// streamAs starts a file stream as peer; its status (or -1 for one with no
// trailer, 0 for a transport error) arrives on the returned channel.
func streamAs(rg *rig, peer string, v url.Values) <-chan int {
	res := make(chan int, 1)
	go func() {
		req, _ := http.NewRequest("GET", rg.url(FilePath, v), nil)
		req.Header.Set(testPeer, peer)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			res <- 0
			return
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode == 200 && resp.Trailer.Get(TrailerSHA) == "" {
			res <- -1
			return
		}
		res <- resp.StatusCode
	}()
	return res
}

func (h *holder) waitStarted(t *testing.T, n int) {
	t.Helper()
	for range n {
		select {
		case <-h.started:
		case <-time.After(5 * time.Second):
			t.Fatal("the streams did not start")
		}
	}
}

// requireBusy checks a 503 BUSY with Retry-After: 1 that names nothing.
func requireBusy(t *testing.T, name string, resp *http.Response, secrets ...string) {
	t.Helper()
	retry := resp.Header.Get("Retry-After")
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 503 || !bytes.Contains(body, []byte(`"BUSY"`)) || retry != "1" {
		t.Errorf("%s = %d %s, Retry-After %q", name, resp.StatusCode, body, retry)
	}
	for _, s := range secrets {
		if bytes.Contains(body, []byte(s)) {
			t.Errorf("%s: the refusal names %q: %s", name, s, body)
		}
	}
}

func deltaAs(t *testing.T, rg *rig, peer string, req DeltaRequest) *http.Response {
	t.Helper()
	body, _ := json.Marshal(req)
	r, _ := http.NewRequest("POST", rg.url(DeltaPath, nil), bytes.NewReader(body))
	r.Header.Set(testPeer, peer)
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestStreamsBounded(t *testing.T) {
	h := newHolder()
	rg := newRig(t, rigOpts{maxStreams: 2, onChunk: h.onChunk, peerHeader: true})
	defer h.release()
	plain, git := rg.root.Sites["plain"].ViewID, rg.root.Sites["git"].ViewID
	streams := []url.Values{
		fileURL(store.SiteUnit(plain), "sites/"+plain+"/files/index.html"),
		fileURL(store.SiteGitUnit(git), "sites/"+git+"/git/objects/pack/pack-1.pack"),
	}
	// Two peers hold one stream each: every slot is taken.
	results := []<-chan int{streamAs(rg, "a", streams[0]), streamAs(rg, "b", streams[1])}
	h.waitStarted(t, 2)
	requireBusy(t, "a manifest over the cap", rg.getAs(t, "c", ManifestPath, q("unit", store.SiteUnit(plain))), plain)
	requireBusy(t, "a file over the cap", rg.getAs(t, "c", FilePath, streams[0]), plain, "index.html")
	requireBusy(t, "a delta over the cap", deltaAs(t, rg, "c", DeltaRequest{Unit: store.SiteUnit(plain), Path: store.RawPath("sites/" + plain + "/files/index.html")}), plain, "index.html")
	h.release()
	for _, r := range results {
		if st := <-r; st != 200 {
			t.Fatalf("a held stream ended with %d", st)
		}
	}
	// The slots are free again.
	var m ManifestAnswer
	if st, code := decodeAnswer(t, rg.getAs(t, "c", ManifestPath, q("unit", store.SiteUnit(plain))), &m); st != 200 {
		t.Fatalf("after the streams = %d %s", st, code)
	}
}

// One peer holds at most half the slots (the follower runs three workers):
// it cannot starve the others.
func TestStreamsBoundedPerPeer(t *testing.T) {
	h := newHolder()
	rg := newRig(t, rigOpts{maxStreams: 4, onChunk: h.onChunk, peerHeader: true})
	defer h.release()
	plain, git := rg.root.Sites["plain"].ViewID, rg.root.Sites["git"].ViewID
	results := []<-chan int{
		streamAs(rg, "a", fileURL(store.SiteUnit(plain), "sites/"+plain+"/files/index.html")),
		streamAs(rg, "a", fileURL(store.SiteGitUnit(git), "sites/"+git+"/git/objects/pack/pack-1.pack")),
	}
	h.waitStarted(t, 2)
	requireBusy(t, "a third stream of one peer", rg.getAs(t, "a", ManifestPath, q("unit", store.SiteUnit(plain))), plain)
	requireBusy(t, "a third delta of one peer", deltaAs(t, rg, "a", DeltaRequest{Unit: store.SiteUnit(plain), Path: store.RawPath("sites/" + plain + "/files/index.html")}), plain)
	var m ManifestAnswer
	if st, code := decodeAnswer(t, rg.getAs(t, "b", ManifestPath, q("unit", store.SiteUnit(plain))), &m); st != 200 {
		t.Fatalf("another peer while one holds its share = %d %s", st, code)
	}
	h.release()
	for _, r := range results {
		if st := <-r; st != 200 {
			t.Fatalf("a held stream ended with %d", st)
		}
	}
	if st, code := decodeAnswer(t, rg.getAs(t, "a", ManifestPath, q("unit", store.SiteUnit(plain))), &m); st != 200 {
		t.Fatalf("the peer after its streams = %d %s", st, code)
	}
}

// A stream is cut at StreamMax, however steadily it writes.
func TestStreamMaxCutsAStream(t *testing.T) {
	rg := newRig(t, rigOpts{streamMax: 300 * time.Millisecond, onChunk: func(unit, path string, sent int64) {
		time.Sleep(50 * time.Millisecond)
	}})
	plain := rg.root.Sites["plain"].ViewID
	start := time.Now()
	resp := rg.get(t, FilePath, fileURL(store.SiteUnit(plain), "sites/"+plain+"/files/index.html"))
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if _, err := io.ReadAll(resp.Body); err == nil {
		t.Fatal("a stream past StreamMax ended like a complete one")
	}
	if resp.Trailer.Get(TrailerSHA) != "" {
		t.Fatal("a cut stream sent its trailer")
	}
	if el := time.Since(start); el > 1500*time.Millisecond {
		t.Fatalf("the cut came after %v", el)
	}
	// The slot is free again: a quick answer goes through.
	var m ManifestAnswer
	if st, code := rg.getJSON(t, ManifestPath, q("unit", store.UnitZones), &m); st != 200 {
		t.Fatalf("after the cut = %d %s", st, code)
	}
}

func TestNotReadyBeforeAttach(t *testing.T) {
	rg := newRig(t, rigOpts{detached: true})
	plain := rg.root.Sites["plain"].ViewID
	notReady := func(name string, resp *http.Response) {
		t.Helper()
		var pe *wire.PeerError
		errors.As(wire.DecodePeerError(resp), &pe)
		if resp.StatusCode != 503 || pe.Code != "NOT_READY" {
			t.Errorf("%s before Attach = %d %+v", name, resp.StatusCode, pe)
		}
	}
	notReady("site manifest", rg.get(t, ManifestPath, q("unit", store.SiteUnit(plain))))
	notReady("zones manifest", rg.get(t, ManifestPath, q("unit", store.UnitZones)))
	notReady("site", rg.get(t, SitePath, q("id", plain)))
	notReady("file", rg.get(t, FilePath, fileURL(store.SiteUnit(plain), "sites/"+plain+"/files/index.html")))
	notReady("digests", rg.get(t, DigestsPath, nil))
	notReady("delta", postDelta(t, rg, DeltaRequest{Unit: store.SiteUnit(plain), Path: store.RawPath("sites/" + plain + "/files/index.html"), Signature: func() []byte {
		b, _ := delta.Signature{Block: delta.MinBlock}.MarshalBinary()
		return b
	}()}))

	// The bootstrap units answer, manifests and files.
	for unit, file := range map[string]string{
		store.UnitSecret:    ".secret",
		units.NameClusterCA: "cluster/ca/ca.crt",
		units.NameClusterID: "cluster/id",
	} {
		var m ManifestAnswer
		if st, code := rg.getJSON(t, ManifestPath, q("unit", unit), &m); st != 200 || !m.Exists || len(m.Entries) == 0 {
			t.Errorf("%s manifest before Attach = %d %s %+v", unit, st, code, m)
		}
		want, err := os.ReadFile(filepath.Join(rg.dir, filepath.FromSlash(file)))
		if err != nil {
			t.Fatal(err)
		}
		resp := rg.get(t, FilePath, fileURL(unit, file))
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || !bytes.Equal(got, want) {
			t.Errorf("%s file before Attach = %d", unit, resp.StatusCode)
		}
	}

	rg.attach(nil)
	var m ManifestAnswer
	if st, code := rg.getJSON(t, ManifestPath, q("unit", store.SiteUnit(plain)), &m); st != 200 {
		t.Fatalf("after Attach = %d %s", st, code)
	}
}

// A GET that carries a body is refused before any work: its read deadline is
// lifted, so a trickled body must never be waited for.
func TestGetWithBodyRefused(t *testing.T) {
	rg := newRig(t, rigOpts{})
	for _, path := range []string{JournalPath + "?after=1.0&wait=0s", DigestsPath, ManifestPath + "?unit=zones", SitePath + "?id=" + rg.root.Sites["plain"].ViewID} {
		req, _ := http.NewRequest("GET", rg.srv.URL+path, strings.NewReader("a body"))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 400 {
			t.Errorf("GET %s with a body = %d", path, resp.StatusCode)
		}
	}
}

func TestLocksRoute(t *testing.T) {
	var calls []string
	l := NewLocks(
		func(unit string, fn func() error) (bool, error) {
			calls = append(calls, "core "+unit)
			return true, fn()
		},
		func(id string, fn func() error) error { calls = append(calls, "account "+id); return fn() },
		func(fn func() error) error { calls = append(calls, "owner"); return fn() },
	)
	acct := ids.New()
	site := ids.New()
	for _, name := range []string{
		store.SiteUnit(site), store.SiteStatsUnit(site), store.UnitZones, store.UnitSecret,
		units.AccountName(acct), units.NameOwnership,
		units.NameLicense, units.NameClusterCA, units.AccountIndexName("email", "abc"),
	} {
		u, err := units.Parse(name)
		if err != nil {
			t.Fatal(err)
		}
		ran := false
		if err := l.ReadUnit(u, func() error { ran = true; return nil }); err != nil || !ran {
			t.Fatalf("%s: ran %v, err %v", name, ran, err)
		}
	}
	want := []string{
		"core " + store.SiteUnit(site), "core " + store.SiteStatsUnit(site), "core zones", "core secret",
		"account " + acct, "owner",
	}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls = %v\nwant %v", calls, want)
	}
	// nil funcs run fn plainly; fn's error comes back.
	plain := NewLocks(nil, nil, nil)
	boom := errors.New("boom")
	for _, name := range []string{store.SiteUnit(site), units.AccountName(acct), units.NameOwnership} {
		u, _ := units.Parse(name)
		if err := plain.ReadUnit(u, func() error { return boom }); !errors.Is(err, boom) {
			t.Fatalf("%s with nil funcs: %v", name, err)
		}
	}
	// A core store that does not know a core unit is an error, never a pass.
	odd := NewLocks(func(string, func() error) (bool, error) { return false, nil }, nil, nil)
	u, _ := units.Parse(store.UnitZones)
	ran := false
	if err := odd.ReadUnit(u, func() error { ran = true; return nil }); err == nil || ran {
		t.Fatalf("an unknown core unit: ran %v, err %v", ran, err)
	}
}

var inboxName = regexp.MustCompile(`^\d+-[0-9a-f]{8}\.json$`)

func TestInboxDrained(t *testing.T) {
	rg := newRig(t, rigOpts{noFeatured: true, journal: journal.Options{CoalesceSlow: 20 * time.Millisecond}})
	site := ids.New()
	if err := WriteInbox(rg.dir, nil); err != nil {
		t.Fatal(err)
	}
	inbox := filepath.Join(rg.dir, filepath.FromSlash(units.InboxDir))
	if ents, _ := os.ReadDir(inbox); len(ents) != 0 {
		t.Fatalf("an empty note wrote %d files", len(ents))
	}
	if err := WriteInbox(rg.dir, []InboxUnit{{Unit: store.SiteUnit(site), Fast: true}, {Unit: store.UnitZones}}); err != nil {
		t.Fatal(err)
	}
	if err := WriteInbox(rg.dir, []InboxUnit{{Unit: "../../etc/passwd", Fast: true}, {Unit: store.UnitSecret, Fast: true}}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inbox, "1-deadbeef.json"), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	ents, err := os.ReadDir(inbox)
	if err != nil || len(ents) != 3 {
		t.Fatalf("inbox holds %d files, %v", len(ents), err)
	}
	for _, e := range ents {
		if !inboxName.MatchString(e.Name()) {
			t.Errorf("inbox file %q", e.Name())
		}
		if fi, _ := e.Info(); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
			t.Errorf("inbox file mode %o", fi.Mode().Perm())
		}
	}
	if fi, _ := os.Stat(inbox); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o700 {
		t.Errorf("inbox folder mode %o", fi.Mode().Perm())
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { rg.w.RunInbox(ctx, 10*time.Millisecond, nil); close(done) }()
	waitFor(t, func() bool { e, _ := os.ReadDir(inbox); return len(e) == 0 })
	cancel()
	<-done

	var got []string
	waitFor(t, func() bool {
		recs, _, err := rg.j.After(journal.Position{Epoch: 1}, 100)
		if err != nil {
			return false
		}
		got = unitsOf(recs)
		return len(got) >= 3
	})
	slices.Sort(got)
	want := []string{store.UnitSecret, store.SiteUnit(site), store.UnitZones}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("journal = %v, want %v", got, want)
	}
	logs := rg.logs.String()
	if !strings.Contains(logs, "level=WARN") || !strings.Contains(logs, "1-deadbeef.json") {
		t.Errorf("no warning for the unreadable note: %s", logs)
	}
}

func TestContainerTimerMarks(t *testing.T) {
	rg := newRig(t, rigOpts{noFeatured: true})
	a, b := ids.New(), ids.New()
	var fail atomic.Bool
	var calls atomic.Int32
	fail.Store(true)
	sites := func() ([]string, error) {
		calls.Add(1)
		if fail.Load() {
			return []string{a}, errors.New("docker is away")
		}
		return []string{a, "not-an-id", b}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { rg.w.RunContainerTimer(ctx, 10*time.Millisecond, sites, nil); close(done) }()
	defer func() { cancel(); <-done }()

	waitFor(t, func() bool { return calls.Load() >= 3 })
	rg.j.Flush()
	if h, _ := rg.j.Head(); h.Seq != 0 {
		t.Fatalf("an error marked %d units", h.Seq)
	}
	fail.Store(false)
	var got []string
	waitFor(t, func() bool {
		recs, _, err := rg.j.After(journal.Position{Epoch: 1}, 100)
		if err != nil {
			return false
		}
		got = unitsOf(recs)
		return len(got) >= 2
	})
	got = slices.Compact(func() []string { slices.Sort(got); return got }())
	want := []string{store.SiteUnit(a), store.SiteUnit(b)}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("journal = %v, want %v", got, want)
	}
	if !strings.Contains(rg.logs.String(), "docker is away") {
		t.Error("the error was not logged")
	}
}

// A switchover's holding: while the gate says no, the inbox and
// the container timer skip their rounds: no note is drained and no site
// marked over three rounds and more. Once the gate says yes, both run, and
// DrainInbox drains at once, whatever the gate.
func TestInboxAndContainerTimerGated(t *testing.T) {
	rg := newRig(t, rigOpts{noFeatured: true})
	site, running := ids.New(), ids.New()
	if err := WriteInbox(rg.dir, []InboxUnit{{Unit: store.SiteUnit(site), Fast: true}}); err != nil {
		t.Fatal(err)
	}
	inbox := filepath.Join(rg.dir, filepath.FromSlash(units.InboxDir))
	var open atomic.Bool
	var inboxAsked, timerAsked, listed atomic.Int32
	inboxGate := func() bool { inboxAsked.Add(1); return open.Load() }
	timerGate := func() bool { timerAsked.Add(1); return open.Load() }
	sites := func() ([]string, error) { listed.Add(1); return []string{running}, nil }
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); rg.w.RunInbox(ctx, 10*time.Millisecond, inboxGate) }()
	go func() { defer wg.Done(); rg.w.RunContainerTimer(ctx, 10*time.Millisecond, sites, timerGate) }()
	defer func() { cancel(); wg.Wait() }()

	waitFor(t, func() bool { return inboxAsked.Load() >= 3 && timerAsked.Load() >= 3 })
	rg.j.Flush()
	if h, _ := rg.j.Head(); h.Seq != 0 {
		t.Fatalf("%d units marked while the gate was shut", h.Seq)
	}
	if ents, _ := os.ReadDir(inbox); len(ents) != 1 {
		t.Fatalf("the inbox holds %d notes while the gate was shut, want 1", len(ents))
	}
	if n := listed.Load(); n != 0 {
		t.Fatalf("the container sites were listed %d times while the gate was shut", n)
	}

	// DrainInbox ignores the gate (the switch's last drain).
	rg.w.DrainInbox()
	if ents, _ := os.ReadDir(inbox); len(ents) != 0 {
		t.Fatalf("DrainInbox left %d notes", len(ents))
	}
	if err := WriteInbox(rg.dir, []InboxUnit{{Unit: store.UnitZones, Fast: true}}); err != nil {
		t.Fatal(err)
	}
	open.Store(true)
	waitFor(t, func() bool { e, _ := os.ReadDir(inbox); return len(e) == 0 && listed.Load() > 0 })
	var got []string
	waitFor(t, func() bool {
		recs, _, err := rg.j.After(journal.Position{Epoch: 1}, 100)
		if err != nil {
			return false
		}
		got = slices.Compact(func() []string { u := unitsOf(recs); slices.Sort(u); return u }())
		return len(got) >= 3
	})
	want := []string{store.SiteUnit(site), store.SiteUnit(running), store.UnitZones}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("journal = %v, want %v", got, want)
	}
}

// countLocks counts the units it was asked to lock.
type countLocks struct {
	Locks
	mu    sync.Mutex
	units map[string]int
}

func (c *countLocks) ReadUnit(u units.Unit, fn func() error) error {
	c.mu.Lock()
	c.units[u.Name]++
	c.mu.Unlock()
	return c.Locks.ReadUnit(u, fn)
}

func (c *countLocks) count(name string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.units[name]
}

// A site id with no folder takes no lock (the store's lock maps would grow
// for every fresh id a peer names) and is answered as not there.
func TestFreshSiteIDTakesNoLock(t *testing.T) {
	var cl *countLocks
	rg := newRig(t, rigOpts{wrap: func(l Locks) Locks {
		cl = &countLocks{Locks: l, units: map[string]int{}}
		return cl
	}})
	fresh := ids.New()
	var m ManifestAnswer
	if st, code := rg.getJSON(t, ManifestPath, q("unit", store.SiteUnit(fresh)), &m); st != 200 || m.Exists || len(m.Entries) != 0 || m.Site == nil || m.Site.Exists || m.Unit != store.SiteUnit(fresh) {
		t.Fatalf("a fresh site manifest = %d %s %+v", st, code, m)
	}
	m = ManifestAnswer{}
	if st, code := rg.getJSON(t, ManifestPath, q("unit", store.SiteStatsUnit(fresh)), &m); st != 200 || m.Exists || m.Site != nil || m.Unit != store.SiteStatsUnit(fresh) {
		t.Fatalf("a fresh stats manifest = %d %s %+v", st, code, m)
	}
	var s SiteAnswer
	if st, code := rg.getJSON(t, SitePath, q("id", fresh), &s); st != 200 || s.Exists {
		t.Fatalf("a fresh site = %d %s %+v", st, code, s)
	}
	for _, u := range []string{store.SiteUnit(fresh), store.SiteStatsUnit(fresh)} {
		if n := cl.count(u); n != 0 {
			t.Errorf("%s took its lock %d times", u, n)
		}
	}
	plain := rg.root.Sites["plain"].ViewID
	if st, _ := rg.getJSON(t, ManifestPath, q("unit", store.SiteUnit(plain)), &m); st != 200 || cl.count(store.SiteUnit(plain)) != 1 {
		t.Fatalf("an existing site = %d, locked %d times", st, cl.count(store.SiteUnit(plain)))
	}
}

// The manifest's encoding stops at its bound instead of being built whole.
func TestManifestEncodingBounded(t *testing.T) {
	rg := newRig(t, rigOpts{})
	plain := rg.root.Sites["plain"].ViewID
	var a ManifestAnswer
	if st, code := rg.getJSON(t, ManifestPath, q("unit", store.SiteUnit(plain)), &a); st != 200 {
		t.Fatalf("manifest = %d %s", st, code)
	}
	b, err := encodeManifest(a, MaxManifest)
	if err != nil {
		t.Fatal(err)
	}
	var back ManifestAnswer
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatalf("the encoding is no JSON: %v\n%s", err, b)
	}
	want, _ := json.Marshal(a)
	got, _ := json.Marshal(back)
	if !bytes.Equal(want, got) {
		t.Fatalf("round trip differs:\n got %s\nwant %s", got, want)
	}
	empty, err := encodeManifest(ManifestAnswer{Manifest: store.Manifest{Unit: "zones"}}, MaxManifest)
	if err != nil || !bytes.Contains(empty, []byte(`"entries":[]`)) {
		t.Fatalf("an empty manifest = %s, %v", empty, err)
	}
	if _, err := encodeManifest(a, len(b)-1); !errors.Is(err, errTooLarge) {
		t.Fatalf("one byte under its size: %v", err)
	}
	if _, err := encodeManifest(a, len(b)); err != nil {
		t.Fatalf("exactly its size: %v", err)
	}
	// The route refuses an oversized unit and answers a small one.
	small := newRig(t, rigOpts{maxManifest: 600})
	plain = small.root.Sites["plain"].ViewID
	if st, code := small.getJSON(t, ManifestPath, q("unit", store.SiteUnit(plain)), &a); st != 500 || code != CodeWalkFailed {
		t.Fatalf("an oversized manifest = %d %s", st, code)
	}
	if st, code := small.getJSON(t, ManifestPath, q("unit", store.UnitSecret), &a); st != 200 {
		t.Fatalf("a small manifest = %d %s", st, code)
	}
	// A repository is listed until it rests, and never for longer than that.
	git, listings := small.root.Sites["git"].ViewID, 0
	small.w.setRepoHook(func(rel string) {
		if rel == "sites/"+git+"/git/HEAD" {
			listings++
		}
	})
	for n := range 40 {
		p := filepath.Join(small.root.Dir, "sites", git, "git", "refs", "heads", fmt.Sprintf("a-branch-with-a-long-name-%d", n))
		if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o755), os.WriteFile(p, []byte("x"), 0o644)); err != nil {
			t.Fatal(err)
		}
	}
	if st, code := small.getJSON(t, ManifestPath, q("unit", store.SiteGitUnit(git)), &a); st != 500 || code != CodeWalkFailed {
		t.Errorf("an oversized repository = %d %s", st, code)
	}
	if listings > 1 {
		t.Errorf("it was listed %d times", listings)
	}
}

// A large manifest is answered one at a time; the others hear BUSY, and small
// ones go on beside it.
func TestLargeManifestsOneAtATime(t *testing.T) {
	rg := newRig(t, rigOpts{})
	rg.w.smallManifest = 600
	unit := store.SiteUnit(rg.root.Sites["plain"].ViewID)
	var a ManifestAnswer
	if st, code := rg.getJSON(t, ManifestPath, q("unit", unit), &a); st != 200 || len(a.Entries) == 0 {
		t.Fatalf("a large manifest = %d %s", st, code)
	}
	rg.w.large.Lock()
	if st, code := rg.getJSON(t, ManifestPath, q("unit", unit), &a); st != http.StatusServiceUnavailable || code != CodeBusy {
		t.Errorf("a second large manifest = %d %s", st, code)
	}
	if st, code := rg.getJSON(t, ManifestPath, q("unit", store.UnitSecret), &a); st != 200 {
		t.Errorf("a small manifest beside a large one = %d %s", st, code)
	}
	rg.w.large.Unlock()
	if st, code := rg.getJSON(t, ManifestPath, q("unit", unit), &a); st != 200 {
		t.Errorf("a large manifest after the other = %d %s", st, code)
	}
}
