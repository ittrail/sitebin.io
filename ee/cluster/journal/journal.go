//go:build ee

package journal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ittrail/sitebin.io/internal/ids"
)

// memMax is how many of the newest records After answers from memory.
const memMax = 100000

// ErrReconcile is After's answer for a position this journal cannot continue
// from: the follower must do a full reconcile.
var ErrReconcile = errors.New("journal: position outside this journal; reconcile")

// ErrClosed is returned by Flush, Head, After and Wait on a closed journal:
// marks made after Close are dropped, so it can no longer say "nothing new".
var ErrClosed = errors.New("journal: closed")

// ErrStalled is After's and Wait's answer while the journal cannot make marks
// durable: a flush has failed and none has succeeded since, or the oldest due
// mark has waited longer than stallAfter. The cluster route maps it to 503, so
// the follower's receipt clock stops advancing.
var ErrStalled = errors.New("journal: cannot record changes; stalled")

// stallAfter is how long a due mark may wait before the journal counts as
// stalled.
const stallAfter = 10 * time.Second

// Position is a place in the journal: the writer epoch and the seq within it.
type Position struct{ Epoch, Seq uint64 }

// ParsePosition reads "<epoch>.<seq>", both plain decimal.
func ParsePosition(s string) (Position, error) {
	a, b, ok := strings.Cut(s, ".")
	if !ok || !plainDecimal(a) || !plainDecimal(b) {
		return Position{}, fmt.Errorf("journal: bad position %q", s)
	}
	e, err1 := strconv.ParseUint(a, 10, 64)
	q, err2 := strconv.ParseUint(b, 10, 64)
	if err1 != nil || err2 != nil {
		return Position{}, fmt.Errorf("journal: bad position %q", s)
	}
	return Position{e, q}, nil
}

func plainDecimal(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func (p Position) String() string {
	return strconv.FormatUint(p.Epoch, 10) + "." + strconv.FormatUint(p.Seq, 10)
}

// Record says that a unit changed.
type Record struct {
	Seq  uint64 `json:"s"`
	Unit string `json:"u"`
	Time int64  `json:"t"` // unix ms, when the record became durable
}

// Options tune a journal; a zero field takes the default shown.
type Options struct {
	FlushEvery   time.Duration // 100 ms
	CoalesceSlow time.Duration // 60 s
	Retention    time.Duration // 7 x 24 h
	MaxBytes     int64         // 1 GiB
	SegmentBytes int64         // 64 MiB
	Now          func() time.Time
	Logger       *slog.Logger
}

func (o *Options) defaults() {
	if o.FlushEvery <= 0 {
		o.FlushEvery = 100 * time.Millisecond
	}
	if o.CoalesceSlow <= 0 {
		o.CoalesceSlow = 60 * time.Second
	}
	if o.Retention <= 0 {
		o.Retention = 7 * 24 * time.Hour
	}
	if o.MaxBytes <= 0 {
		o.MaxBytes = 1 << 30
	}
	if o.SegmentBytes <= 0 {
		o.SegmentBytes = 64 << 20
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
}

type pend struct {
	fast bool
	slow time.Time // the unit's first slow mark in this window; zero for none
}

// Journal is the writer's change journal. Lock order, where two are held:
// flushMu, then st. mu is a leaf: nothing else is taken or awaited under it.
type Journal struct {
	dir   string
	epoch uint64
	boot  string
	o     Options
	log   *slog.Logger

	mu      sync.Mutex // pending, closed and sealed; never held across I/O
	pending map[string]*pend
	closed  bool
	// sealed: a switchover froze the writer (Seal), so Marks are dropped
	// and a flush writes every pending mark. sealLogged holds the units a
	// dropped mark was logged for since the seal, at most maxSealLogged.
	sealed     bool
	sealLogged map[string]bool
	// For the stall check: when the oldest unflushed fast mark was made,
	// when the oldest in-flight (taken, not yet durable) mark became due, and
	// the first slow mark still pending.
	fastSince time.Time
	inflight  time.Time
	minSlow   time.Time

	failing atomic.Bool // the last flush failed; cleared by the next success

	flushMu sync.Mutex // serialises flushes; held across I/O
	cur     *os.File   // the last segment, open for append
	nextSeq uint64
	// Pruned segment files that could not be removed yet (Windows sharing).
	// In memory only: one that survives a restart stays on disk until a later
	// retention pass cannot see it either - a known limit; it is never served,
	// because it is not in the published segment list.
	stale    []string
	lastErr  string
	finished bool

	st       sync.RWMutex // the published, durable state
	segs     []segInfo
	mem      []Record // contiguous, ending at head
	head     uint64
	notify   chan struct{}
	stClosed bool

	hook  atomic.Pointer[func()]       // tests: called inside a flush before any write
	fault atomic.Pointer[func() error] // tests: an error for the write

	stop      chan struct{}
	loopDone  chan struct{}
	closeOnce sync.Once
	closeErr  error
}

// Open opens (creating) the journal in dir for a writer epoch and starts its
// flush loop. dir is absolute: filepath.Join(dataDir, units.JournalDir).
//
// The newest segment is read (keeping only its last memMax records in
// memory). A published seq is never reused, and Open
// never destroys a complete record.
//
//   - Nothing is ever cut: not a torn tail, not a defect in the middle. The
//     segment is never appended to again, and cutting would destroy bytes
//     (an eaten newline makes complete records look torn).
//   - Instead the next record goes into a NEW segment, made durable first, at
//     a seq strictly past anything the file could hold (seqPast); readers
//     crossing the gap or the bad bytes get ErrReconcile.
//   - A read error fails Open; it never cuts.
//
// Segments of older epochs are removed; they can answer nobody. Every Open
// has its own Boot id; a follower that sees a new one must reconcile fully
// (and reset its cursor to the head it read before the reconcile).
func Open(dir string, epoch uint64, o Options) (*Journal, error) {
	o.defaults()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil && runtime.GOOS != "windows" {
		return nil, err
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var segs []segInfo
	for _, e := range ents {
		ep, first, ok := parseSegName(e.Name())
		if !ok || e.IsDir() {
			continue
		}
		p := filepath.Join(dir, e.Name())
		switch {
		case ep < epoch:
			_ = os.Remove(p)
		case ep == epoch:
			segs = append(segs, segInfo{path: p, first: first})
		}
	}
	sort.Slice(segs, func(a, b int) bool { return segs[a].first < segs[b].first })

	j := &Journal{
		dir: dir, epoch: epoch, boot: ids.New(), o: o, log: o.Logger,
		pending: map[string]*pend{},
		notify:  make(chan struct{}),
		stop:    make(chan struct{}), loopDone: make(chan struct{}),
		nextSeq: 1,
	}
	if len(segs) > 0 {
		for i := range segs[:len(segs)-1] {
			s := &segs[i]
			s.last = segs[i+1].first - 1
			if st, err := os.Stat(s.path); err == nil {
				s.bytes, s.newest = st.Size(), st.ModTime().UnixMilli()
			}
		}
		last := &segs[len(segs)-1]
		sc, err := scanTail(last.path, last.first)
		if err != nil {
			// A read error says nothing about the records: never cut on it.
			return nil, fmt.Errorf("journal: reading %s: %w", filepath.Base(last.path), err)
		}
		last.last = sc.lastSeq
		last.bytes = sc.good
		last.newest = time.Now().UnixMilli()
		if st, err := os.Stat(last.path); err == nil {
			last.newest = st.ModTime().UnixMilli()
		}
		if sc.n > 0 {
			last.newest = sc.tail[len(sc.tail)-1].Time
		}
		j.nextSeq = sc.lastSeq + 1
		switch {
		case sc.middle:
			// A defect with complete records after it. Keep the file as
			// it is (nothing is destroyed) and start past anything it could
			// hold, in a new segment; readers crossing the defect get
			// ErrReconcile from the gap.
			last.bytes = sc.size
			o.Logger.Error("journal: a defect in the middle of the newest segment; keeping it, continuing in a new one", "segment", filepath.Base(last.path))
			if segs, err = j.startPast(segs, seqPast(last.first, sc.size)); err != nil {
				return nil, err
			}
		case sc.bad:
			// A bad tail. It is NOT cut: the segment is never appended to
			// again (the next record goes into a new one), so cutting would
			// only destroy bytes - a corruption that ate a newline makes two
			// complete records look like one torn line - and open a crash
			// window between the cut and the new segment. The new segment is
			// made durable first; it starts past anything the tail could have
			// held, so a published seq is never reused. A reader that reaches
			// the bad bytes gets ErrReconcile.
			last.bytes = sc.size
			o.Logger.Warn("journal: a torn tail in the newest segment; keeping it, continuing in a new one", "segment", filepath.Base(last.path), "bytes", sc.size-sc.good)
			if segs, err = j.startPast(segs, seqPast(last.first, sc.size)); err != nil {
				return nil, err
			}
		default:
			if sc.needNL {
				if err := appendNewline(last.path); err != nil {
					return nil, err
				}
				last.bytes++
			}
			// Memory holds the newest segment's last records, contiguous to
			// the head.
			j.mem = append([]Record(nil), sc.tail...)
		}
	}
	j.segs = segs
	j.head = j.nextSeq - 1
	go j.loop()
	return j, nil
}

// startPast makes an empty segment at seq, which becomes the next seq.
func (j *Journal) startPast(segs []segInfo, seq uint64) ([]segInfo, error) {
	path := filepath.Join(j.dir, segName(j.epoch, seq))
	f, err := createSegmentReplacing(path)
	if err != nil {
		return nil, err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return nil, err
	}
	f.Close()
	if err := syncDir(j.dir); err != nil {
		return nil, err
	}
	j.nextSeq = seq
	return append(segs, segInfo{path: path, first: seq, last: seq - 1, newest: time.Now().UnixMilli()}), nil
}

// Mark records that a unit changed. It never blocks: it takes only j.mu, which
// is never held across I/O, another lock or a wait, so it is safe to call
// from a store's change observer under that store's own locks, from any
// goroutine, during a flush and after Close (it is then dropped). A fast mark
// is written at the next flush tick; a slow one waits until CoalesceSlow after
// the unit's first slow mark in the window, unless a fast mark of the unit
// comes first.
//
// The empty name is refused: it is not a record scanTail would accept, and a
// record Open cannot read back would cost the records after it.
func (j *Journal) Mark(unit string, fast bool) {
	if unit == "" {
		return
	}
	now := j.o.Now()
	j.mu.Lock()
	if j.closed {
		j.mu.Unlock()
		return
	}
	if j.sealed {
		first := !j.sealLogged[unit] && len(j.sealLogged) < maxSealLogged
		if first {
			if j.sealLogged == nil {
				j.sealLogged = map[string]bool{}
			}
			j.sealLogged[unit] = true
		}
		j.mu.Unlock()
		if first {
			j.log.Debug("journal: a mark after the switchover's seal is dropped", "unit", unit)
		}
		return
	}
	p := j.pending[unit]
	if p == nil {
		p = &pend{}
		j.pending[unit] = p
	}
	if fast {
		p.fast = true
		if j.fastSince.IsZero() {
			j.fastSince = now
		}
	} else if p.slow.IsZero() {
		p.slow = now
		if j.minSlow.IsZero() || now.Before(j.minSlow) {
			j.minSlow = now
		}
	}
	j.mu.Unlock()
}

// maxSealLogged bounds the units a sealed journal logs a dropped mark for.
const maxSealLogged = 4096

// Seal is a switchover's freeze: from now on Marks are dropped,
// with one Debug line per unit, and every flush writes every pending mark,
// slow ones inside their window too. So the head a Flush after Seal leaves
// covers every mark made before Seal, and nothing is written past it, Close
// included, until Unseal. The stores refuse writes before the seal, so a
// mark it drops is a change nothing replicates; reconciliation finds it.
func (j *Journal) Seal() {
	j.mu.Lock()
	j.sealed, j.sealLogged = true, nil
	j.mu.Unlock()
}

// Unseal undoes Seal (an aborted switchover): Marks are recorded again.
func (j *Journal) Unseal() {
	j.mu.Lock()
	j.sealed, j.sealLogged = false, nil
	j.mu.Unlock()
}

// stalled says whether the journal is not keeping up: a flush has
// failed and none has succeeded since, or the oldest due mark has waited
// longer than stallAfter (a flush hung in I/O counts: its marks stay "due"
// until it succeeds). While stalled, After and Wait refuse, so a follower's
// receipt clock stops advancing; they must never say "nothing changed" for a
// journal that cannot record changes.
func (j *Journal) stalled() bool {
	if j.failing.Load() {
		return true
	}
	now := j.o.Now()
	j.mu.Lock()
	oldest := j.fastSince
	consider := func(t time.Time) {
		if !t.IsZero() && (oldest.IsZero() || t.Before(oldest)) {
			oldest = t
		}
	}
	consider(j.inflight)
	if !j.minSlow.IsZero() {
		consider(j.minSlow.Add(j.o.CoalesceSlow))
	}
	j.mu.Unlock()
	return !oldest.IsZero() && now.Sub(oldest) > stallAfter
}

// Flush writes the marks that are due (fast ones, and slow ones whose window
// has passed; every one once sealed), fsyncs, makes them visible and applies
// retention. Close writes every pending mark.
func (j *Journal) Flush() error {
	j.flushMu.Lock()
	defer j.flushMu.Unlock()
	if j.finished {
		return ErrClosed
	}
	return j.flushLocked(false)
}

func (j *Journal) loop() {
	defer close(j.loopDone)
	t := time.NewTicker(j.o.FlushEvery)
	defer t.Stop()
	for {
		select {
		case <-j.stop:
			return
		case <-t.C:
			if err := j.Flush(); err != nil && !errors.Is(err, ErrClosed) {
				j.flushMu.Lock()
				repeat := j.lastErr == err.Error()
				j.lastErr = err.Error()
				j.flushMu.Unlock()
				if !repeat {
					j.log.Error("journal: flush failed; marks are kept and retried", "err", err)
				}
			}
		}
	}
}

// flushLocked runs with flushMu held. A sealed journal flushes all.
func (j *Journal) flushLocked(all bool) error {
	now := j.o.Now()
	var taken []string
	var remSlow time.Time
	j.mu.Lock()
	all = all || j.sealed
	for u, p := range j.pending {
		dueSlow := !p.slow.IsZero() && now.Sub(p.slow) >= j.o.CoalesceSlow
		if all || p.fast || dueSlow {
			taken = append(taken, u)
			delete(j.pending, u)
			if dueSlow && !p.fast {
				if t := p.slow.Add(j.o.CoalesceSlow); j.inflight.IsZero() || t.Before(j.inflight) {
					j.inflight = t
				}
			}
		} else if !p.slow.IsZero() && (remSlow.IsZero() || p.slow.Before(remSlow)) {
			remSlow = p.slow
		}
	}
	if len(taken) > 0 {
		if !j.fastSince.IsZero() && (j.inflight.IsZero() || j.fastSince.Before(j.inflight)) {
			j.inflight = j.fastSince
		}
		j.fastSince = time.Time{}
		j.minSlow = remSlow
	}
	j.mu.Unlock()

	var err error
	if len(taken) > 0 {
		sort.Strings(taken)
		if h := j.hook.Load(); h != nil {
			(*h)()
		}
		if f := j.fault.Load(); f != nil {
			err = (*f)()
		}
		if err == nil {
			err = j.appendRecords(taken, now)
		}
		if err != nil {
			// Put back what was taken; nothing is lost, only late. The
			// journal is stalled until a flush succeeds.
			j.mu.Lock()
			for _, u := range taken {
				p := j.pending[u]
				if p == nil {
					p = &pend{}
					j.pending[u] = p
				}
				p.fast = true
			}
			if !j.inflight.IsZero() && (j.fastSince.IsZero() || j.inflight.Before(j.fastSince)) {
				j.fastSince = j.inflight
			}
			j.inflight = time.Time{}
			j.mu.Unlock()
			j.failing.Store(true)
			j.wake() // a waiting follower must see the stall, not sleep through it
		} else {
			j.mu.Lock()
			j.inflight = time.Time{}
			j.mu.Unlock()
			j.failing.Store(false)
			j.lastErr = ""
		}
	}
	j.retain(now)
	return err
}

// dropStale forgets a pending removal of a name that is being created anew,
// or retention would later delete the new file.
func (j *Journal) dropStale(path string) {
	for i, p := range j.stale {
		if p == path {
			j.stale = append(j.stale[:i:i], j.stale[i+1:]...)
			return
		}
	}
}

// wake releases every Wait so it looks at the journal again.
func (j *Journal) wake() {
	j.st.Lock()
	if !j.stClosed {
		close(j.notify)
		j.notify = make(chan struct{})
	}
	j.st.Unlock()
}

// appendRecords writes one record per unit, rotating segments, fsyncs, and
// only then publishes. On any error everything it created is undone, the
// published state is unchanged and the open segment is dropped so that the
// next flush reopens it cut back to its published size.
func (j *Journal) appendRecords(units []string, now time.Time) (err error) {
	if j.cur == nil && len(j.segs) > 0 {
		last := j.segs[len(j.segs)-1]
		if err := truncateSync(last.path, last.bytes); err != nil {
			return err
		}
		f, err := os.OpenFile(last.path, os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return err
		}
		j.cur = f
	}
	segs := append([]segInfo(nil), j.segs...)
	f := j.cur
	var created []*os.File
	var createdPaths []string
	var finished []*os.File // handles of segments rotated away from, closed after publish
	defer func() {
		if err == nil {
			return
		}
		for _, c := range created {
			c.Close()
		}
		for _, p := range createdPaths {
			if rerr := os.Remove(p); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				j.stale = append(j.stale, p) // remembered, not ignored
			}
		}
		if j.cur != nil {
			j.cur.Close()
			j.cur = nil
		}
	}()

	var buf bytes.Buffer
	write := func() error {
		if buf.Len() == 0 {
			return nil
		}
		_, werr := f.Write(buf.Bytes())
		buf.Reset()
		return werr
	}
	seq := j.nextSeq
	ms := now.UnixMilli()
	recs := make([]Record, 0, len(units))
	for _, u := range units {
		rec := Record{Seq: seq, Unit: u, Time: ms}
		line, merr := json.Marshal(rec)
		if merr != nil {
			return merr
		}
		line = append(line, '\n')
		if len(segs) == 0 || (segs[len(segs)-1].bytes > 0 && segs[len(segs)-1].bytes+int64(len(line)) > j.o.SegmentBytes) {
			if f != nil {
				if err := write(); err != nil {
					return err
				}
				if err := f.Sync(); err != nil {
					return err
				}
				finished = append(finished, f)
			}
			path := filepath.Join(j.dir, segName(j.epoch, seq))
			// seq is past everything published, so a file at this name is
			// an unpublished leftover: replace it.
			nf, err := createSegmentReplacing(path)
			if err != nil {
				return err
			}
			j.dropStale(path)
			created = append(created, nf)
			createdPaths = append(createdPaths, path)
			f = nf
			segs = append(segs, segInfo{path: path, first: seq, last: seq - 1})
		}
		buf.Write(line)
		s := &segs[len(segs)-1]
		s.bytes += int64(len(line))
		s.last = seq
		s.newest = ms
		recs = append(recs, rec)
		seq++
	}
	if err := write(); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if len(created) > 0 {
		if err := syncDir(j.dir); err != nil {
			return err
		}
	}

	// Durable. Publish.
	j.cur = f
	j.nextSeq = seq
	j.st.Lock()
	j.segs = segs
	j.mem = append(j.mem, recs...)
	if len(j.mem) > 2*memMax {
		j.mem = append([]Record(nil), j.mem[len(j.mem)-memMax:]...)
	}
	j.head = seq - 1
	if !j.stClosed { // Close has already closed it for good
		close(j.notify)
		j.notify = make(chan struct{})
	}
	j.st.Unlock()
	for _, h := range finished {
		h.Close()
	}
	return nil
}

// retain drops whole segments, never the current one: first those whose
// newest record is older than Retention, then the oldest while the total
// exceeds MaxBytes. The published state changes before any file is removed.
func (j *Journal) retain(now time.Time) {
	segs := j.segs
	drop := 0
	cutoff := now.Add(-j.o.Retention).UnixMilli()
	for drop < len(segs)-1 && segs[drop].newest < cutoff {
		drop++
	}
	var total int64
	for _, s := range segs[drop:] {
		total += s.bytes
	}
	for drop < len(segs)-1 && total > j.o.MaxBytes {
		total -= segs[drop].bytes
		drop++
	}
	if drop > 0 {
		for _, s := range segs[:drop] {
			j.stale = append(j.stale, s.path)
		}
		keep := append([]segInfo(nil), segs[drop:]...)
		j.st.Lock()
		j.segs = keep
		if n := len(j.mem); n > 0 && j.mem[0].Seq < keep[0].first {
			cut := int(keep[0].first - j.mem[0].Seq)
			if cut > n {
				cut = n
			}
			j.mem = append([]Record(nil), j.mem[cut:]...)
		}
		j.st.Unlock()
	}
	if len(j.stale) == 0 {
		return
	}
	var left []string
	for _, p := range j.stale {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			left = append(left, p)
		}
	}
	j.stale = left
	if drop > 0 {
		_ = syncDir(j.dir)
	}
}

// Head is the newest durable position; ErrClosed once the journal is closed.
func (j *Journal) Head() (Position, error) {
	j.st.RLock()
	defer j.st.RUnlock()
	if j.stClosed {
		return Position{}, ErrClosed
	}
	return Position{j.epoch, j.head}, nil
}

// Epoch is the writer epoch this journal was opened for.
func (j *Journal) Epoch() uint64 { return j.epoch }

// Boot is this Open's id. A follower that sees a new one reconciles fully.
func (j *Journal) Boot() string { return j.boot }

// After returns up to max records with seq > after.Seq, and the position
// after them (after itself when there are none). ErrReconcile says the
// position is not one this journal can continue from: another epoch, past the
// head, or older than the oldest retained record. Only durable records are
// seen. A closed journal answers ErrClosed and a stalled one ErrStalled,
// never "nothing new".
//
// A seq that was published is never issued again, so a cursor from an
// earlier boot cannot silently skip new records. Where Open found a defect
// or a torn tail (it cuts neither), the next records start past anything the
// damaged bytes could have held; the gap is answered ErrReconcile, as is any
// segment whose records are not exactly the next ones.
func (j *Journal) After(after Position, max int) ([]Record, Position, error) {
	j.st.RLock()
	closed := j.stClosed
	j.st.RUnlock()
	if closed {
		return nil, after, ErrClosed
	}
	if j.stalled() {
		return nil, after, ErrStalled
	}
	if after.Epoch != j.epoch {
		return nil, after, ErrReconcile
	}
	j.st.RLock()
	if j.stClosed {
		// Close may have finished, and a Mark been dropped, since the check
		// above: never answer "nothing new" for a closed journal.
		j.st.RUnlock()
		return nil, after, ErrClosed
	}
	head := j.head
	segs := append([]segInfo(nil), j.segs...)
	oldest := head + 1
	if len(segs) > 0 {
		oldest = segs[0].first
	}
	if after.Seq > head || after.Seq+1 < oldest {
		j.st.RUnlock()
		return nil, after, ErrReconcile
	}
	if after.Seq == head || max <= 0 {
		j.st.RUnlock()
		return nil, after, nil
	}
	if len(j.mem) > 0 && after.Seq+1 >= j.mem[0].Seq {
		i := int(after.Seq + 1 - j.mem[0].Seq)
		end := min(len(j.mem), i+max)
		out := append([]Record(nil), j.mem[i:end]...)
		j.st.RUnlock()
		return out, Position{j.epoch, out[len(out)-1].Seq}, nil
	}
	j.st.RUnlock()

	out, err := readFrom(segs, after.Seq, head, max)
	if err != nil {
		return nil, after, err
	}
	return out, Position{j.epoch, out[len(out)-1].Seq}, nil
}

// Wait blocks until the head is beyond after, then returns nil; the caller
// then calls After. It returns at once when after is not at the head (After
// will then answer or say ErrReconcile), ctx's error when ctx ends, and
// ErrClosed when the journal is closed, ErrStalled while it is stalled.
//
// A caller must treat any non-nil error as "not current" - the journal did
// not confirm that nothing changed - except a context timeout, which means
// "no news, call After again" (After then confirms it or says ErrStalled).
// A parked Wait notices a stall of either kind: a failed flush wakes it, and
// a flush that hangs (so nothing wakes it) is caught by a re-check every
// FlushEvery, because the due mark that starts the clock can arrive after
// the Wait parked, and Mark must not signal anybody.
func (j *Journal) Wait(ctx context.Context, after Position) error {
	tick := time.NewTicker(max(j.o.FlushEvery, 10*time.Millisecond))
	defer tick.Stop()
	for {
		j.st.RLock()
		head, ch, closed := j.head, j.notify, j.stClosed
		j.st.RUnlock()
		if closed {
			return ErrClosed
		}
		if j.stalled() {
			return ErrStalled
		}
		if after.Epoch != j.epoch || after.Seq != head {
			return nil
		}
		select {
		case <-ch:
		case <-tick.C: // loop: stalled() is judged again
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Close stops the flush loop, writes every pending mark (slow ones too),
// closes the files and wakes every Wait. Marks made after it are dropped.
func (j *Journal) Close() error {
	j.closeOnce.Do(func() { j.closeErr = j.shutdown() })
	return j.closeErr
}

func (j *Journal) shutdown() error {
	// What After, Head and Wait read is closed, and every Wait woken, BEFORE
	// Marks start being dropped: there is no moment where a mark is lost and
	// the journal still answers "nothing new".
	j.st.Lock()
	j.stClosed = true
	close(j.notify)
	j.st.Unlock()
	j.mu.Lock()
	j.closed = true
	j.mu.Unlock()
	close(j.stop)
	<-j.loopDone

	j.flushMu.Lock()
	err := j.flushLocked(true)
	if j.cur != nil {
		if cerr := j.cur.Close(); err == nil {
			err = cerr
		}
		j.cur = nil
	}
	j.finished = true
	j.flushMu.Unlock()
	return err
}
