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
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/delta"
	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/ee/cluster/wire"
	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/store"
)

const (
	// chunkSize is what a file stream reads and writes at a time.
	chunkSize = 64 << 10
	// writeIdle is the rolling write deadline: each write of an answer must
	// finish within it, or the answer is cut off.
	writeIdle = 2 * time.Minute
	// pollsPerPeer bounds one peer's concurrent journal requests: every
	// parked Wait re-checks the journal on a ticker.
	pollsPerPeer = 2
	// maxMeta bounds the meta.json a site answer reads.
	maxMeta = 16 << 20
	// refusalDrain is how long a refused request's unread body may still be
	// read before the connection closes.
	refusalDrain     = time.Second
	defaultDigestTTL = 60 * time.Second
	// DefaultStreamMax bounds one answer's writing as a whole, however
	// steadily it writes (as gitrepo's ResponseMax does).
	DefaultStreamMax = 30 * time.Minute
)

// WriterOptions configure a Writer; a zero field takes the default shown.
type WriterOptions struct {
	DataDir    string
	Journal    *journal.Journal
	Now        func() time.Time
	Logger     *slog.Logger
	DigestTTL  time.Duration                       // 60 s
	MaxStreams int                                 // DefaultMaxStreams; one peer holds at most half (at least 1)
	StreamMax  time.Duration                       // DefaultStreamMax: the longest one answer may take to write
	OnChunk    func(unit, path string, sent int64) // tests only: after each chunk of a file or delta stream
}

// Writer answers the replication routes on the writer: the journal, the
// unit digests and manifests, a site's state, and files whole or as deltas.
type Writer struct {
	o       WriterOptions
	log     *slog.Logger
	locks   atomic.Pointer[lockBox]
	peerOf  func(*http.Request) string // peerKey; tests name peers themselves
	perPeer int                        // stream slots one peer may hold

	// ready is SetSiteReady's question; nil: every site is ready.
	ready atomic.Pointer[func(site string) (bool, error)]

	streamMu    sync.Mutex
	streams     int            // stream slots held, of MaxStreams
	peerStreams map[string]int // stream slots held, by peer

	pollMu sync.Mutex
	polls  map[string]int // concurrent journal requests by peer

	maxManifest int // MaxManifest; tests lower it
	// large is held by the one manifest over smallManifest that is listed and
	// answered at a time.
	large         sync.Mutex
	smallManifest int

	// digestMu is held across a walk: one walk at a time, and a request that
	// waits for it then shares it when it covers the request's min.
	digestMu sync.Mutex
	cache    *digestCache
	walks    atomic.Int64           // walks made, for tests
	walkHook atomic.Pointer[func()] // tests: called inside a walk, after its head was read
	waitHook atomic.Pointer[func()] // tests: called by every digests request right before it takes digestMu

	repoHook atomic.Pointer[func(rel string)] // tests: called as a repository's listing reaches a path
}

type lockBox struct{ l Locks }

// digestCache is one walk of the data folder: units and failed units by name,
// and the journal head read before the walk began.
type digestCache struct {
	at      time.Time
	head    journal.Position
	entries []digestEntry
}

// setWalkHook sets the walk hook (nil: none). Tests only.
func (w *Writer) setWalkHook(fn func()) {
	if fn == nil {
		w.walkHook.Store(nil)
		return
	}
	w.walkHook.Store(&fn)
}

// setDigestWaitHook sets the hook a digests request calls right before it
// waits for digestMu (nil: none). Tests only.
func (w *Writer) setDigestWaitHook(fn func()) {
	if fn == nil {
		w.waitHook.Store(nil)
		return
	}
	w.waitHook.Store(&fn)
}

// setRepoHook sets the hook a repository's listing calls for every path it
// reaches, before it goes on (nil: none). Tests only.
func (w *Writer) setRepoHook(fn func(rel string)) {
	if fn == nil {
		w.repoHook.Store(nil)
		return
	}
	w.repoHook.Store(&fn)
}

// DropDigests forgets the cached walk, so the next digests request walks
// the data folder again whatever its min (at the freeze, so that the
// switchover's target compares against the tree as W left it, including a
// change the journal missed). It waits for a walk that is running (the walk
// holds digestMu) and drops that walk's result too: every walk after it
// began after DropDigests was called.
func (w *Writer) DropDigests() {
	w.digestMu.Lock()
	w.cache = nil
	w.digestMu.Unlock()
}

// covers reports whether a walk that began at head shows every change up to
// min: the same epoch, and not before it. No min is covered by any walk.
func covers(head journal.Position, min *journal.Position) bool {
	return min == nil || head.Epoch == min.Epoch && head.Seq >= min.Seq
}

type digestEntry struct {
	name, digest string
	failed       bool
}

// NewWriter makes a Writer over the data folder and its journal.
func NewWriter(o WriterOptions) (*Writer, error) {
	if o.DataDir == "" {
		return nil, errors.New("repl: the writer needs a data folder")
	}
	if o.Journal == nil {
		return nil, errors.New("repl: the writer needs a journal")
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.DigestTTL <= 0 {
		o.DigestTTL = defaultDigestTTL
	}
	if o.MaxStreams <= 0 {
		o.MaxStreams = DefaultMaxStreams
	}
	if o.StreamMax <= 0 {
		o.StreamMax = DefaultStreamMax
	}
	r, err := os.OpenRoot(o.DataDir)
	if err != nil {
		return nil, fmt.Errorf("repl: %w", err)
	}
	r.Close()
	return &Writer{
		o: o, log: o.Logger, peerOf: peerKey,
		perPeer: max(o.MaxStreams/2, 1), peerStreams: map[string]int{},
		polls: map[string]int{}, maxManifest: MaxManifest, smallManifest: smallManifest,
	}, nil
}

// Register adds the routes; call it before the node starts.
func (w *Writer) Register(handle func(pattern string, h http.Handler)) {
	handle("GET "+JournalPath, http.HandlerFunc(w.handleJournal))
	handle("GET "+DigestsPath, http.HandlerFunc(w.handleDigests))
	handle("GET "+ManifestPath, http.HandlerFunc(w.handleManifest))
	handle("GET "+SitePath, http.HandlerFunc(w.handleSite))
	handle("GET "+FilePath, http.HandlerFunc(w.handleFile))
	handle("POST "+DeltaPath, http.HandlerFunc(w.handleDelta))
}

// Attach hands the Writer the stores' locks. Before it, only the bootstrap
// units (secret, cluster-ca, cluster-id), which no store lock guards, are
// answered; everything else is 503 NOT_READY. A nil l changes nothing.
func (w *Writer) Attach(l Locks) {
	if l != nil {
		w.locks.Store(&lockBox{l})
	}
}

// SetSiteReady sets the question whether a container site is ready to be
// copied; nil: every site is. A new writer needs it while it still has to
// move a site's database in from its own replica: its files lack the
// database until then, and a follower that copied them would delete its own.
//
// While the answer is no, or an error, the site's manifest is 503
// SITE_NOT_READY, which a follower tries again and changes no file for, and its
// digest is NotReadyDigest, so no follower takes itself for equal. The site's
// state (its lock, its passwords) is answered as ever. A follower that does not
// have the site serves the others meanwhile, names this one in its currency and
// is not promotable. The answer does not count for a site that is gone, or that
// never was in container mode: it has no database to wait for. It does for one
// that has left the mode: its files here lack the database all the same, and
// the last copy may be a follower's. That one keeps its copy and leaves the
// site's visitors to this node until the answer is yes, so whoever answers must
// come to a yes for such a site too.
//
// Set it before Attach: until then no site is answered, so none slips
// through. The answer must be quick, and a site that was ready must stay so.
// Mark the site's unit in the journal once it is ready: the followers then
// ask at once, and not only when their retry (up to maxBackoff) is due.
func (w *Writer) SetSiteReady(ready func(site string) (bool, error)) {
	if ready == nil {
		w.ready.Store(nil)
		return
	}
	w.ready.Store(&ready)
}

// errSiteNotReady: the site is not ready to be copied (SetSiteReady).
var errSiteNotReady = errors.New("repl: the site is not ready to be copied")

// siteReady asks SetSiteReady's question: nil, or why the site is not ready,
// an errSiteNotReady.
func (w *Writer) siteReady(id string) error {
	ready := w.ready.Load()
	if ready == nil {
		return nil
	}
	switch ok, err := (*ready)(id); {
	case err != nil:
		return fmt.Errorf("%w, because nobody knows whether it is: %w", errSiteNotReady, err)
	case !ok:
		return errSiteNotReady
	}
	return nil
}

// heldBack reads whether the site, which is not ready for the reason why, is
// held back for that: only one that is, or was, in container mode has a
// database to wait for. Meta.Container stays when a site leaves the mode.
func (w *Writer) heldBack(root *os.Root, id string, why error) (bool, error) {
	s, err := readSite(root, id)
	if err != nil {
		return false, err
	}
	if kind, m := classify(&s, id); kind != metaKnown || m.Mode != store.ModeContainer && m.Container == nil {
		return false, nil
	}
	if why != errSiteNotReady { // a plain no is what a take-over looks like
		w.log.Warn("repl: a site is held back from the followers", "unit", store.SiteUnit(id), "err", why)
	}
	return true, nil
}

// HeldBack reports whether the site is held back from the followers now: a
// site that is, or was, in container mode and is not ready to be copied, or one
// whose state cannot be read meanwhile.
func (w *Writer) HeldBack(site string) bool {
	why := w.siteReady(site)
	if why == nil {
		return false
	}
	root, err := os.OpenRoot(w.o.DataDir)
	if err != nil {
		return true
	}
	defer root.Close()
	held, err := w.heldBack(root, site, why)
	return held || err != nil
}

// digestNow is the digest of the unit name as it is answered: the walk's, or
// NotReadyDigest. It is asked now and not in the walk, which may be older than
// the answer. A site that is not ready and whose state cannot be read is no
// follower's equal either: its manifest says what is wrong.
func (w *Writer) digestNow(name, digest string) string {
	if w.ready.Load() == nil {
		return digest
	}
	u, err := units.Parse(name)
	if err != nil || u.Kind != units.Site {
		return digest
	}
	if !w.HeldBack(u.Key) {
		return digest
	}
	return NotReadyDigest
}

// locksFor returns the locks to read u under, or false while the Writer is
// not attached and u is not a bootstrap unit.
func (w *Writer) locksFor(u units.Unit) (Locks, bool) {
	if b := w.locks.Load(); b != nil {
		return b.l, true
	}
	switch u.Kind {
	case units.Secret, units.ClusterCA, units.ClusterID:
		return plainLocks{}, true
	}
	return nil, false
}

// --- answers -----------------------------------------------------------------

func fail(rw http.ResponseWriter, status int, code, msg string) {
	wire.WriteError(rw, status, code, msg)
}

// refuseUnread answers a request whose body was not read: the drain that
// net/http does afterwards gets a short deadline, and the connection closes.
func refuseUnread(rw http.ResponseWriter, status int, code, msg string) {
	_ = http.NewResponseController(rw).SetReadDeadline(time.Now().Add(refusalDrain))
	rw.Header().Set("Connection", "close")
	fail(rw, status, code, msg)
}

func busy(rw http.ResponseWriter, unread bool) {
	rw.Header().Set("Retry-After", "1")
	if unread {
		refuseUnread(rw, http.StatusServiceUnavailable, CodeBusy, "too many replication requests; try again")
		return
	}
	fail(rw, http.StatusServiceUnavailable, CodeBusy, "too many replication requests; try again")
}

func notReady(rw http.ResponseWriter) {
	fail(rw, http.StatusServiceUnavailable, CodeNotReady, "the writer's stores are not ready yet")
}

func walkFailed(rw http.ResponseWriter) {
	fail(rw, http.StatusInternalServerError, CodeWalkFailed, "the writer could not read what was asked for")
}

// getOnly refuses a GET that carries a body. These routes lift the read
// deadline, and net/http would then drain an unread body with none.
func getOnly(rw http.ResponseWriter, r *http.Request) bool {
	if r.ContentLength != 0 {
		refuseUnread(rw, http.StatusBadRequest, CodeBadRequest, "this request carries no body")
		return false
	}
	return true
}

// liftRead lifts the listener's read deadline for a request that is read:
// a handler that outlives it would otherwise see its context cancelled.
func liftRead(rw http.ResponseWriter) {
	_ = http.NewResponseController(rw).SetReadDeadline(time.Time{})
}

// streamWriter writes an answer with a rolling write deadline (writeIdle per
// write) that never runs past the answer's absolute one (StreamMax from its
// start), counting what it sent.
type streamWriter struct {
	rw      http.ResponseWriter
	rc      *http.ResponseController
	end     time.Time
	sent    int64
	onChunk func(sent int64)
}

func (w *Writer) newStreamWriter(rw http.ResponseWriter, onChunk func(int64)) *streamWriter {
	return &streamWriter{rw: rw, rc: http.NewResponseController(rw), end: time.Now().Add(w.o.StreamMax), onChunk: onChunk}
}

// deadline is the next write's: writeIdle from now, never past end. Past
// end it lies in the past, so the write fails at once.
func (s *streamWriter) deadline() time.Time {
	d := time.Now().Add(writeIdle)
	if s.end.Before(d) {
		return s.end
	}
	return d
}

func (s *streamWriter) Write(p []byte) (int, error) {
	_ = s.rc.SetWriteDeadline(s.deadline())
	n, err := s.rw.Write(p)
	s.sent += int64(n)
	if n > 0 && s.onChunk != nil {
		s.onChunk(s.sent)
	}
	return n, err
}

// done flushes the answer within the deadline and lifts it: the connection
// outlives this answer. A flush that fails is returned; the caller then cuts
// the answer rather than finish it.
func (s *streamWriter) done() error {
	_ = s.rc.SetWriteDeadline(s.deadline())
	err := s.rc.Flush()
	if errors.Is(err, http.ErrNotSupported) {
		err = nil
	}
	if err != nil {
		return err
	}
	_ = s.rc.SetWriteDeadline(time.Time{})
	return nil
}

func encodeJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// writeJSON answers v, written in chunks under the rolling deadline.
func (w *Writer) writeJSON(rw http.ResponseWriter, status int, v any) {
	b, err := encodeJSON(v)
	if err != nil {
		w.log.Error("repl: an answer cannot be encoded", "err", err)
		fail(rw, http.StatusInternalServerError, CodeWalkFailed, "the answer could not be encoded")
		return
	}
	w.writeBody(rw, status, b)
}

func (w *Writer) writeBody(rw http.ResponseWriter, status int, b []byte) {
	h := rw.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", strconv.Itoa(len(b)))
	rw.WriteHeader(status)
	sw := w.newStreamWriter(rw, nil)
	for len(b) > 0 {
		n := min(len(b), chunkSize)
		if _, err := sw.Write(b[:n]); err != nil {
			panic(http.ErrAbortHandler)
		}
		b = b[n:]
	}
	if sw.done() != nil {
		panic(http.ErrAbortHandler)
	}
}

// errTooLarge is an answer over its bound.
var errTooLarge = errors.New("repl: the answer is larger than its bound")

// boundedBuffer is a buffer that refuses to grow past max.
type boundedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.max {
		return 0, errTooLarge
	}
	return b.buf.Write(p)
}

// encodeManifest encodes a as JSON (the same document json.Marshal makes of
// a ManifestAnswer), entry by entry into a buffer of at most max bytes, so an
// oversized unit is refused (errTooLarge) without ever being encoded whole.
func encodeManifest(a ManifestAnswer, max int) ([]byte, error) {
	b := &boundedBuffer{max: max}
	enc := json.NewEncoder(b)
	enc.SetEscapeHTML(false)
	head, err := json.Marshal(struct {
		Unit   string `json:"unit"`
		Exists bool   `json:"exists"`
	}{a.Unit, a.Exists})
	if err != nil {
		return nil, err
	}
	write := func(s []byte) error { _, err := b.Write(s); return err }
	if err := write(head[:len(head)-1]); err != nil { // without its "}"
		return nil, err
	}
	if err := write([]byte(`,"entries":[`)); err != nil {
		return nil, err
	}
	for i, e := range a.Entries {
		if i > 0 {
			if err := write([]byte{','}); err != nil {
				return nil, err
			}
		}
		if err := enc.Encode(e); err != nil { // its newline is JSON whitespace
			return nil, err
		}
	}
	if err := write([]byte{']'}); err != nil {
		return nil, err
	}
	if a.Site != nil {
		if err := write([]byte(`,"site":`)); err != nil {
			return nil, err
		}
		if err := enc.Encode(a.Site); err != nil {
			return nil, err
		}
	}
	if err := write([]byte("}\n")); err != nil {
		return nil, err
	}
	return b.buf.Bytes(), nil
}

// --- the journal ---------------------------------------------------------------

// peerKey names the peer a request came from: its certificate (the peer gate
// admitted it), or its address where there is none (tests).
func peerKey(r *http.Request) string {
	if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
		sum := sha256.Sum256(r.TLS.PeerCertificates[0].Raw)
		return "cert:" + hex.EncodeToString(sum[:])
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	return "addr:" + host
}

func (w *Writer) takePoll(key string) (release func(), ok bool) {
	w.pollMu.Lock()
	defer w.pollMu.Unlock()
	if w.polls[key] >= pollsPerPeer {
		return nil, false
	}
	w.polls[key]++
	return func() {
		w.pollMu.Lock()
		defer w.pollMu.Unlock()
		if w.polls[key]--; w.polls[key] <= 0 {
			delete(w.polls, key)
		}
	}, true
}

// pollsHeld is the number of journal requests running, for tests.
func (w *Writer) pollsHeld() int {
	w.pollMu.Lock()
	defer w.pollMu.Unlock()
	n := 0
	for _, c := range w.polls {
		n += c
	}
	return n
}

// answer is the journal's answer: next is After's own position (the cursor),
// read before Head, which may be ahead of it.
func (w *Writer) answer(recs []journal.Record, next uint64) (JournalAnswer, error) {
	j := w.o.Journal
	head, err := j.Head()
	if err != nil {
		return JournalAnswer{}, err
	}
	if recs == nil {
		recs = []journal.Record{}
	}
	return JournalAnswer{Protocol: wire.Protocol, Epoch: j.Epoch(), Boot: j.Boot(), Head: head.Seq, Next: next,
		ServingFormat: store.ServingFormat, Records: recs}, nil
}

// journalError answers an error of After, Wait or Head. None of them is ever
// a 200: a journal that cannot confirm "nothing changed" never says it.
func (w *Writer) journalError(rw http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, journal.ErrReconcile):
		a, herr := w.answer(nil, 0)
		if herr != nil {
			w.journalError(rw, herr)
			return
		}
		w.writeJSON(rw, http.StatusGone, struct {
			Error   string `json:"error"`
			Message string `json:"message"`
			JournalAnswer
		}{CodeReconcile, "this position is outside the writer's journal; reconcile fully", a})
	case errors.Is(err, journal.ErrStalled):
		rw.Header().Set("Retry-After", "1")
		fail(rw, http.StatusServiceUnavailable, CodeStalled, "the writer's journal cannot record changes right now")
	case errors.Is(err, journal.ErrClosed):
		fail(rw, http.StatusServiceUnavailable, CodeClosed, "the writer's journal is closed")
	default:
		w.log.Error("repl: the journal cannot be read", "err", err)
		fail(rw, http.StatusInternalServerError, CodeJournalFailed, "the writer's journal could not be read")
	}
}

// handleJournal: GET journal?after=E.S&wait=D. Records after the position at
// once; with none, a long poll of up to D (default and at most MaxWait).
func (w *Writer) handleJournal(rw http.ResponseWriter, r *http.Request) {
	if !getOnly(rw, r) {
		return
	}
	qv := r.URL.Query()
	after, err := journal.ParsePosition(qv.Get("after"))
	if err != nil {
		fail(rw, http.StatusBadRequest, CodeBadRequest, "after must be <epoch>.<seq>")
		return
	}
	wait := MaxWait
	if s := qv.Get("wait"); s != "" {
		d, err := time.ParseDuration(s)
		if err != nil || d < 0 {
			fail(rw, http.StatusBadRequest, CodeBadRequest, "wait must be a duration such as 25s")
			return
		}
		wait = min(d, MaxWait)
	}
	release, ok := w.takePoll(w.peerOf(r))
	if !ok {
		busy(rw, false)
		return
	}
	defer release()

	j := w.o.Journal
	recs, next, err := j.After(after, MaxRecords)
	if err == nil && len(recs) == 0 && wait > 0 {
		liftRead(rw)
		ctx, cancel := context.WithTimeout(r.Context(), wait)
		werr := j.Wait(ctx, after)
		cancel()
		switch {
		case r.Context().Err() != nil:
			// The follower is gone or the listener is closing: there is
			// nobody to answer, and an empty 200 would read as "nothing new".
			panic(http.ErrAbortHandler)
		case werr == nil, errors.Is(werr, context.DeadlineExceeded):
			// News, or this request's own deadline: After says which, or
			// that the journal stalled meanwhile.
			recs, next, err = j.After(after, MaxRecords)
		default:
			err = werr
		}
	}
	if err != nil {
		w.journalError(rw, err)
		return
	}
	a, err := w.answer(recs, next.Seq)
	if err != nil {
		w.journalError(rw, err)
		return
	}
	w.writeJSON(rw, http.StatusOK, a)
}

// --- digests -------------------------------------------------------------------

// sitesPresent requires the sites/ folder with the sites in it: a writer
// without them has lost its data (store.CheckSites), and must never answer as
// if every site were gone.
func sitesPresent(root *os.Root) error {
	fi, err := root.Lstat("sites")
	if err != nil {
		return fmt.Errorf("repl: the sites folder: %w", err)
	}
	if !realDir(fi) {
		return errors.New("repl: sites is no folder")
	}
	return store.CheckSites(root.Name())
}

// errJournalHead wraps a journal head that cannot be read before a walk.
type errJournalHead struct{ err error }

func (e errJournalHead) Error() string { return "repl: the journal head: " + e.err.Error() }
func (e errJournalHead) Unwrap() error { return e.err }

// walk is the data folder's units with their digests and the failed units,
// one sorted list, from a walk at most DigestTTL old that began at or past
// min, and the journal head read before that walk began.
func (w *Writer) walk(min *journal.Position) ([]digestEntry, journal.Position, error) {
	root, err := os.OpenRoot(w.o.DataDir)
	if err != nil {
		return nil, journal.Position{}, err
	}
	defer root.Close()
	// Checked on every request, so a cached walk never hides a lost folder.
	if err := sitesPresent(root); err != nil {
		return nil, journal.Position{}, err
	}
	if fn := w.waitHook.Load(); fn != nil {
		(*fn)()
	}
	w.digestMu.Lock()
	defer w.digestMu.Unlock()
	now := w.o.Now()
	if c := w.cache; c != nil && !now.Before(c.at) && now.Sub(c.at) < w.o.DigestTTL && covers(c.head, min) {
		return c.entries, c.head, nil
	}
	// The head first: a change is marked only once it is on disk, so a walk
	// that begins after reading head shows every change up to it.
	head, err := w.o.Journal.Head()
	if err != nil {
		return nil, journal.Position{}, errJournalHead{err}
	}
	w.walks.Add(1)
	if fn := w.walkHook.Load(); fn != nil {
		(*fn)()
	}
	res, err := units.Walk(root, now, w.log)
	if err != nil {
		return nil, journal.Position{}, err
	}
	// The folder may have gone while the walk ran (Walk takes a vanished
	// folder for an empty one).
	if err := sitesPresent(root); err != nil {
		return nil, journal.Position{}, err
	}
	entries := make([]digestEntry, 0, len(res.Units)+len(res.Failed))
	for name, m := range res.Units {
		entries = append(entries, digestEntry{name: name, digest: m.Digest()})
	}
	for _, name := range res.Failed {
		entries = append(entries, digestEntry{name: name, failed: true})
	}
	sort.Slice(entries, func(a, b int) bool { return entries[a].name < entries[b].name })
	w.cache = &digestCache{at: now, head: head, entries: entries}
	return entries, head, nil
}

// handleDigests: GET digests?after=<unit>&limit=N&min=E.S, one page of the
// units (and failed units) whose names sort after the cursor, from a walk
// that began at or past min, with that walk's head.
func (w *Writer) handleDigests(rw http.ResponseWriter, r *http.Request) {
	if !getOnly(rw, r) {
		return
	}
	qv := r.URL.Query()
	limit := MaxDigests
	if s := qv.Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 {
			fail(rw, http.StatusBadRequest, CodeBadRequest, "limit must be a positive number")
			return
		}
		limit = min(n, MaxDigests)
	}
	after := qv.Get("after")
	if after != "" {
		if _, err := units.Parse(after); err != nil {
			fail(rw, http.StatusBadRequest, CodeBadUnit, "after must be a unit name")
			return
		}
	}
	var floor *journal.Position
	if s := qv.Get("min"); s != "" {
		p, err := journal.ParsePosition(s)
		if err != nil {
			fail(rw, http.StatusBadRequest, CodeBadRequest, "min must be <epoch>.<seq>")
			return
		}
		floor = &p
	}
	if w.locks.Load() == nil {
		notReady(rw)
		return
	}
	// A min this journal never reaches — past its head, or of another
	// epoch — no walk can cover. It is refused at once (409 AHEAD), so a
	// confused peer can never make the writer walk for nothing while others
	// wait for digestMu. It is no 410: that is the journal route's "reset to
	// my head", and a follower that sent it already holds what it needs to
	// learn the writer's state from its next poll; here it is just a refused
	// reconciliation, tried again.
	if floor != nil {
		head, err := w.o.Journal.Head()
		if err != nil {
			w.journalError(rw, err)
			return
		}
		if floor.Epoch != head.Epoch || floor.Seq > head.Seq {
			fail(rw, http.StatusConflict, CodeAhead, "min is a position this writer's journal does not hold; poll the journal")
			return
		}
	}
	liftRead(rw)
	entries, head, err := w.walk(floor)
	var jerr errJournalHead
	if errors.As(err, &jerr) {
		w.journalError(rw, jerr.err)
		return
	}
	if err != nil {
		w.log.Error("repl: the data folder cannot be walked for digests", "err", err)
		walkFailed(rw)
		return
	}
	i := sort.Search(len(entries), func(i int) bool { return entries[i].name > after })
	end := min(len(entries), i+limit)
	a := DigestsAnswer{Units: []UnitDigest{}, Head: head.String()}
	for _, e := range entries[i:end] {
		if e.failed {
			a.Failed = append(a.Failed, e.name)
		} else {
			a.Units = append(a.Units, UnitDigest{Unit: e.name, Digest: w.digestNow(e.name, e.digest)})
		}
	}
	if end < len(entries) {
		a.Next = entries[end-1].name
	}
	w.writeJSON(rw, http.StatusOK, a)
}

// --- manifests and sites ---------------------------------------------------------

// takeStream takes one of the MaxStreams slots that manifest, file and delta
// answers share, for peer, which may hold at most perPeer of them (the
// follower runs three workers; one peer must never starve the others).
func (w *Writer) takeStream(peer string) (release func(), ok bool) {
	w.streamMu.Lock()
	defer w.streamMu.Unlock()
	if w.streams >= w.o.MaxStreams || w.peerStreams[peer] >= w.perPeer {
		return nil, false
	}
	w.streams++
	w.peerStreams[peer]++
	return func() {
		w.streamMu.Lock()
		defer w.streamMu.Unlock()
		w.streams--
		if w.peerStreams[peer]--; w.peerStreams[peer] <= 0 {
			delete(w.peerStreams, peer)
		}
	}, true
}

// smallManifest is up to where manifests are listed and answered side by side,
// as many as there are streams. Of the larger ones, up to MaxManifest, the
// writer's memory holds one at a time; the others are answered BUSY.
const smallManifest = 8 << 20

var errLargeBusy = errors.New("repl: another large manifest is being answered")

// siteAbsent reports whether sites/<id> is not there. It is asked before
// any lock is taken, because the store's lock maps grow by every id they are
// asked about. sites/ must be present; a read error is an error, never
// "absent".
func siteAbsent(root *os.Root, id string) (bool, error) {
	if err := sitesPresent(root); err != nil {
		return false, err
	}
	_, err := root.Lstat("sites/" + id)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	return false, err
}

func parseUnit(rw http.ResponseWriter, name string) (units.Unit, bool) {
	u, err := units.Parse(name)
	if err != nil {
		fail(rw, http.StatusBadRequest, CodeBadUnit, "not a unit name")
		return units.Unit{}, false
	}
	return u, true
}

func siteKind(u units.Unit) bool {
	return u.Kind == units.Site || u.Kind == units.SiteStats || u.Kind == units.SiteGit
}

// The bounds of a repository's listing: at most repoListings listings with
// repoListPause between them, about a second and the time they take.
const (
	repoListings  = 20
	repoListPause = 50 * time.Millisecond
)

// errUnsettled: a repository changed under every listing of it. The answer
// is BUSY, which a follower of any release asks again after.
var errUnsettled = errors.New("repl: the repository keeps changing while it is listed")

// list lists u. Every unit but a repository is listed once, under the lock
// that guards it, if it has one.
//
// Git takes no lock of ours, and no listing may hold up a push or a
// collection, so files move while a repository is listed. One listing can
// then show what never was: it passes packed-refs before git renames the new
// one into place and reaches refs/ after git removed the loose refs, and a
// branch is in neither; it passes objects/ before a push's pack and reaches
// refs/ after the branch moved, and the branch names a commit that is not
// there. Nothing else says so: every file such a listing names is right, and
// the follower that applies it counts the repository as complete.
//
// So a repository is listed until two listings in a row are equal. Two things
// make the equal pair the repository as it was at the moment between them:
//
//   - Each path in them had the same size and time on both sides of that
//     moment, and a file with the same size and time is the same file, here as
//     everywhere in replication. (Git replaces no ref twice within a tick of
//     the clock: writes to one repository come one after another, each by a
//     process of its own.)
//   - No path came and went unseen. A push's pack could: a collection that
//     starts after the push packs the new ref, which both listings then show,
//     and takes the pack away before the second one looks at it. What gives it
//     away is gc.pid, which git keeps in the repository from before it packs
//     the refs until the packs are replaced: the second listing has it, the
//     first does not. So gc.pid is listed, although it is a scratch file.
//
// Git keeps a repository whole at every moment: objects come before the refs
// that need them, and go only once they are elsewhere. That holds in the
// middle of a collection too; its end is reported as any change is, and the
// repository is copied again.
//
// A list whose paths take more than max bytes is fsx.ErrTooLarge.
func (w *Writer) list(ctx context.Context, root *os.Root, u units.Unit, max int64) (store.Manifest, error) {
	skip := units.SkipAt(w.o.Now()) // no temp file, and no salt past its life
	if u.Kind != units.SiteGit {
		return store.WalkUnitWithin(root, u.Name, u.Roots(), skip, max)
	}
	once := func() (store.Manifest, error) {
		return store.WalkUnitWithin(root, u.Name, u.Roots(), func(rel string) bool {
			if fn := w.repoHook.Load(); fn != nil {
				(*fn)(rel)
			}
			return skip(rel)
		}, max)
	}
	last, err := once()
	for n := 1; err == nil && n < repoListings; n++ {
		var m store.Manifest
		if m, err = once(); err != nil {
			break
		}
		if m.Exists == last.Exists && slices.Equal(m.Entries, last.Entries) {
			return m, nil
		}
		last = m
		select {
		case <-ctx.Done():
			return store.Manifest{}, ctx.Err()
		case <-time.After(repoListPause):
		}
	}
	if err != nil {
		return store.Manifest{}, err
	}
	return store.Manifest{}, errUnsettled
}

// handleManifest: GET manifest?unit=U, the unit's manifest read under its
// lock; for a site unit with the site's state from the same hold.
func (w *Writer) handleManifest(rw http.ResponseWriter, r *http.Request) {
	if !getOnly(rw, r) {
		return
	}
	u, ok := parseUnit(rw, r.URL.Query().Get("unit"))
	if !ok {
		return
	}
	locks, ok := w.locksFor(u)
	if !ok {
		notReady(rw)
		return
	}
	release, ok := w.takeStream(w.peerOf(r))
	if !ok {
		busy(rw, false)
		return
	}
	defer release()
	liftRead(rw)
	root, err := os.OpenRoot(w.o.DataDir)
	if err != nil {
		w.log.Error("repl: the data folder cannot be opened", "err", err)
		walkFailed(rw)
		return
	}
	defer root.Close()
	if u.Kind == units.Site || u.Kind == units.SiteStats {
		absent, err := siteAbsent(root, u.Key)
		if err != nil {
			w.log.Warn("repl: a site folder cannot be checked", "unit", u.Name, "err", err)
			walkFailed(rw)
			return
		}
		if absent {
			a := ManifestAnswer{Manifest: store.Manifest{Unit: u.Name, Entries: []store.Entry{}}}
			if u.Kind == units.Site {
				a.Site = &SiteAnswer{}
			}
			w.writeJSON(rw, http.StatusOK, a)
			return
		}
	}
	var why error // why the site is not ready
	if u.Kind == units.Site {
		why = w.siteReady(u.Key)
	}
	var a ManifestAnswer
	large := false
	defer func() {
		if large {
			w.large.Unlock()
		}
	}()
	err = locks.ReadUnit(u, func() error {
		if siteKind(u) {
			if err := sitesPresent(root); err != nil {
				return err
			}
		}
		if why != nil {
			if held, err := w.heldBack(root, u.Key, why); err != nil {
				return err
			} else if held {
				return why
			}
		}
		list := func(max int) (store.Manifest, error) { return w.list(r.Context(), root, u, int64(max)) }
		m, err := list(min(w.smallManifest, w.maxManifest))
		if errors.Is(err, fsx.ErrTooLarge) && w.smallManifest < w.maxManifest {
			if large = w.large.TryLock(); !large {
				return errLargeBusy
			}
			m, err = list(w.maxManifest)
		}
		if err != nil {
			return err
		}
		a.Manifest = m
		if u.Kind == units.Site {
			s, err := readSite(root, u.Key)
			if err != nil {
				return err
			}
			a.Site = &s
		}
		return nil
	})
	if errors.Is(err, errUnsettled) {
		rw.Header().Set("Retry-After", "1")
		fail(rw, http.StatusServiceUnavailable, CodeBusy, "the unit is being written; try again")
		return
	}
	if errors.Is(err, errLargeBusy) {
		busy(rw, false)
		return
	}
	if errors.Is(err, errSiteNotReady) {
		fail(rw, http.StatusServiceUnavailable, CodeSiteNotReady, "the site is not ready to be copied yet")
		return
	}
	if err != nil {
		w.log.Warn("repl: a unit cannot be listed", "unit", u.Name, "err", err)
		walkFailed(rw)
		return
	}
	b, err := encodeManifest(a, w.maxManifest)
	if err != nil {
		if errors.Is(err, errTooLarge) {
			w.log.Error("repl: a unit's manifest is too large to answer", "unit", u.Name, "entries", len(a.Entries), "limit", w.maxManifest)
		} else {
			w.log.Error("repl: a unit's manifest cannot be encoded", "unit", u.Name, "err", err)
		}
		walkFailed(rw)
		return
	}
	w.writeBody(rw, http.StatusOK, b)
}

// handleSite: GET site?id=V, the site's meta.json and trust marker under its
// lock. A missing meta.json is "exists": false, the one answer that says a
// site is gone; anything unreadable is an error, never that.
func (w *Writer) handleSite(rw http.ResponseWriter, r *http.Request) {
	if !getOnly(rw, r) {
		return
	}
	id := r.URL.Query().Get("id")
	if !ids.ValidID(id) {
		fail(rw, http.StatusBadRequest, CodeBadUnit, "id must be a view id")
		return
	}
	u, ok := parseUnit(rw, store.SiteUnit(id))
	if !ok {
		return
	}
	locks, ok := w.locksFor(u)
	if !ok {
		notReady(rw)
		return
	}
	liftRead(rw) // the site lock may be held by a long upload
	root, err := os.OpenRoot(w.o.DataDir)
	if err != nil {
		w.log.Error("repl: the data folder cannot be opened", "err", err)
		walkFailed(rw)
		return
	}
	defer root.Close()
	absent, err := siteAbsent(root, id)
	if err != nil {
		w.log.Warn("repl: a site folder cannot be checked", "unit", u.Name, "err", err)
		walkFailed(rw)
		return
	}
	if absent {
		w.writeJSON(rw, http.StatusOK, SiteAnswer{})
		return
	}
	var s SiteAnswer
	err = locks.ReadUnit(u, func() error {
		if err := sitesPresent(root); err != nil {
			return err
		}
		var err error
		s, err = readSite(root, id)
		return err
	})
	if err != nil {
		w.log.Warn("repl: a site's state cannot be read", "unit", u.Name, "err", err)
		walkFailed(rw)
		return
	}
	w.writeJSON(rw, http.StatusOK, s)
}

// readSite reads sites/<id>/meta.json and the trust marker. sites/ must have
// been checked. Only a meta.json that is not there is "exists": false; one
// that is no regular file, or below a parent that is no real folder, is an
// error (unknown). The marker counts only as a regular file in a real files/
// folder: anything else is untrusted, the stricter answer.
func readSite(root *os.Root, id string) (SiteAnswer, error) {
	base := "sites/" + id
	f, fi, err := fsx.OpenRegular(root, base+"/meta.json")
	if errors.Is(err, fs.ErrNotExist) {
		return SiteAnswer{}, nil
	}
	if err != nil {
		return SiteAnswer{}, err
	}
	defer f.Close()
	meta, err := io.ReadAll(io.LimitReader(f, maxMeta+1))
	if err != nil {
		return SiteAnswer{}, err
	}
	if len(meta) > maxMeta {
		return SiteAnswer{}, fmt.Errorf("repl: %s/meta.json is larger than %d bytes", base, maxMeta)
	}
	s := SiteAnswer{Exists: true, Meta: meta, Mtime: fi.ModTime().UnixNano(), Mode: uint32(fi.Mode().Perm())}
	mk, err := lstatIn(root, base+"/files/"+store.TrustedMarker)
	switch {
	case err == nil:
		s.Trusted = mk.Mode().IsRegular()
		if s.Trusted {
			s.TrustMtime, s.TrustMode = mk.ModTime().UnixNano(), uint32(mk.Mode().Perm())
		}
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, fsx.ErrNotDir):
	default:
		return SiteAnswer{}, err
	}
	return s, nil
}

// --- files and deltas ------------------------------------------------------------

// linkLike reports modes treated as a link: a symlink, or the irregular entry
// a Windows junction shows up as.
func linkLike(mode fs.FileMode) bool { return mode&(fs.ModeSymlink|fs.ModeIrregular) != 0 }

// realDir is a directory that is no link (nor a junction).
func realDir(fi fs.FileInfo) bool { return fi.IsDir() && !linkLike(fi.Mode()) }

// cleanRel reports whether p is a clean, local slash path: relative, no ".."
// element, bytes that name a path here exactly (fsx.NameBytesOK: no NUL; on
// Windows no backslash and valid UTF-8), nothing path.Clean would
// change.
func cleanRel(p string) bool {
	if p == "" || p == "." || path.Clean(p) != p || path.IsAbs(p) || !fsx.NameBytesOK(p) {
		return false
	}
	for _, s := range strings.Split(p, "/") {
		if s == ".." {
			return false
		}
	}
	return filepath.IsLocal(filepath.FromSlash(p))
}

// lstatIn is Lstat of rel with every parent required to be a real folder
// (fsx.ErrNotDir otherwise). It is not race-free; it serves only answers
// where a wrong "no" is the stricter one (the trust marker, "the file
// changed"). Every byte served is opened by fsx.OpenRegular.
func lstatIn(root *os.Root, rel string) (fs.FileInfo, error) {
	parts := strings.Split(rel, "/")
	for i := 1; i < len(parts); i++ {
		fi, err := root.Lstat(strings.Join(parts[:i], "/"))
		if err != nil {
			return nil, err
		}
		if !realDir(fi) {
			return nil, fsx.ErrNotDir
		}
	}
	return root.Lstat(rel)
}

// pathOK requires rel to be a clean path of u that is neither node-local nor
// temporary, nor a salt past its life.
func (w *Writer) pathOK(rw http.ResponseWriter, u units.Unit, rel string) bool {
	if !cleanRel(rel) {
		fail(rw, http.StatusBadRequest, CodeBadRequest, "the path is not a clean relative path")
		return false
	}
	got, class, err := units.Of(rel, false)
	if err != nil || class != units.InUnit || got.Name != u.Name || !u.Contains(rel) {
		fail(rw, http.StatusBadRequest, CodeBadRequest, "the path is not in the unit")
		return false
	}
	if units.SkipAt(w.o.Now())(rel) {
		fail(rw, http.StatusNotFound, CodeGone, "the file is not offered")
		return false
	}
	return true
}

// countReader counts what was read through it.
type countReader struct {
	r io.Reader
	n int64
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// stream answers the regular file rel of u through send, which reads src and
// writes to out, returning the SHA-256 of what it read. The headers are the
// opened file's stat. The trailers follow only when send succeeded; any
// failure once the answer began cuts the connection, so the follower sees a
// broken body and never a trailer that looks valid.
func (w *Writer) stream(rw http.ResponseWriter, u units.Unit, rel string, send func(src io.Reader, out io.Writer) ([32]byte, error)) {
	root, err := os.OpenRoot(w.o.DataDir)
	if err != nil {
		w.log.Error("repl: the data folder cannot be opened", "err", err)
		walkFailed(rw)
		return
	}
	defer root.Close()
	// fsx.OpenRegular: no link followed, and on unix no open that can block
	// (a FIFO swapped in would otherwise hold this stream slot for good).
	f, fi, err := fsx.OpenRegular(root, rel)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fsx.ErrNotRegular) {
		fail(rw, http.StatusNotFound, CodeGone, "the file is not there")
		return
	}
	if err != nil {
		w.log.Warn("repl: a file cannot be opened", "unit", u.Name, "err", err)
		walkFailed(rw)
		return
	}
	defer f.Close()

	h := rw.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Cache-Control", "no-store")
	h.Set(HeaderSize, strconv.FormatInt(fi.Size(), 10))
	h.Set(HeaderMtime, strconv.FormatInt(fi.ModTime().UnixNano(), 10))
	h.Set(HeaderMode, strconv.FormatUint(uint64(fi.Mode().Perm()), 10))
	h.Set("Trailer", TrailerSHA+", "+TrailerChanged)
	rw.WriteHeader(http.StatusOK)

	var onChunk func(int64)
	if w.o.OnChunk != nil {
		onChunk = func(sent int64) { w.o.OnChunk(u.Name, rel, sent) }
	}
	sw := w.newStreamWriter(rw, onChunk)
	src := &countReader{r: io.LimitReader(f, fi.Size())}
	sum, err := send(src, sw)
	if err != nil {
		w.log.Warn("repl: a stream broke off", "unit", u.Name, "err", err)
		panic(http.ErrAbortHandler)
	}
	changed := changedSince(root, rel, f, fi, src.n)
	if err := sw.done(); err != nil {
		w.log.Warn("repl: a stream broke off at its end", "unit", u.Name, "err", err)
		panic(http.ErrAbortHandler)
	}
	h.Set(TrailerSHA, hex.EncodeToString(sum[:]))
	h.Set(TrailerChanged, strconv.FormatBool(changed))
}

// changedSince reports whether the file changed while it was read: fewer
// bytes than its size, another size or mtime on the open file, or a path
// that no longer names it. Anything it cannot tell counts as changed.
func changedSince(root *os.Root, rel string, f *os.File, before fs.FileInfo, read int64) bool {
	if read != before.Size() {
		return true
	}
	now, err := f.Stat()
	if err != nil || now.Size() != before.Size() || !now.ModTime().Equal(before.ModTime()) {
		return true
	}
	again, err := lstatIn(root, rel)
	return err != nil || !again.Mode().IsRegular() || !os.SameFile(again, before) ||
		again.Size() != before.Size() || !again.ModTime().Equal(before.ModTime())
}

// copyFile sends src whole, in chunks, and sums it.
func copyFile(src io.Reader, out io.Writer) (sum [32]byte, err error) {
	h := sha256.New()
	buf := make([]byte, chunkSize)
	for {
		n, rerr := io.ReadFull(src, buf)
		if n > 0 {
			h.Write(buf[:n])
			if _, err := out.Write(buf[:n]); err != nil {
				return sum, err
			}
		}
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			break
		}
		if rerr != nil {
			return sum, rerr
		}
	}
	h.Sum(sum[:0])
	return sum, nil
}

// handleFile: GET file?unit=U&path=P, the file whole.
func (w *Writer) handleFile(rw http.ResponseWriter, r *http.Request) {
	if !getOnly(rw, r) {
		return
	}
	qv := r.URL.Query()
	u, ok := parseUnit(rw, qv.Get("unit"))
	if !ok {
		return
	}
	rel := qv.Get("path")
	if !w.pathOK(rw, u, rel) {
		return
	}
	if _, ok := w.locksFor(u); !ok {
		notReady(rw)
		return
	}
	release, ok := w.takeStream(w.peerOf(r))
	if !ok {
		busy(rw, false)
		return
	}
	defer release()
	liftRead(rw)
	w.stream(rw, u, rel, copyFile)
}

// handleDelta: POST delta with a DeltaRequest, the file as delta ops against
// the follower's signature.
func (w *Writer) handleDelta(rw http.ResponseWriter, r *http.Request) {
	release, ok := w.takeStream(w.peerOf(r))
	if !ok {
		busy(rw, true)
		return
	}
	defer release()
	body, err := io.ReadAll(http.MaxBytesReader(rw, r.Body, MaxDeltaRequest))
	if err != nil {
		fail(rw, http.StatusBadRequest, CodeBadRequest, "the request body is unreadable or too large")
		return
	}
	liftRead(rw)
	var req DeltaRequest
	if err := json.Unmarshal(body, &req); err != nil {
		fail(rw, http.StatusBadRequest, CodeBadRequest, "the request body is no delta request")
		return
	}
	u, ok := parseUnit(rw, req.Unit)
	if !ok {
		return
	}
	rel := string(req.Path)
	if !w.pathOK(rw, u, rel) {
		return
	}
	var sig delta.Signature
	if err := sig.UnmarshalBinary(req.Signature); err != nil {
		fail(rw, http.StatusBadRequest, CodeBadRequest, "the signature cannot be read")
		return
	}
	if _, ok := w.locksFor(u); !ok {
		notReady(rw)
		return
	}
	w.stream(rw, u, rel, func(src io.Reader, out io.Writer) ([32]byte, error) {
		sum, _, err := delta.Diff(sig, src, out)
		return sum, err
	})
}
