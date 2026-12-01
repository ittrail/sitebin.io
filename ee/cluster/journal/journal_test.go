//go:build ee

package journal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testEpoch = 3

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *fakeClock { return &fakeClock{t: time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)} }
func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}
func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func opts(c *fakeClock) Options {
	return Options{FlushEvery: 5 * time.Millisecond, Now: c.Now}
}

func open(t *testing.T, dir string, o Options) *Journal {
	t.Helper()
	j, err := Open(dir, testEpoch, o)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { j.Close() })
	return j
}

func all(t *testing.T, j *Journal) []Record {
	t.Helper()
	recs, _, err := j.After(Position{testEpoch, 0}, 1<<20)
	if err != nil {
		t.Fatalf("After: %v", err)
	}
	return recs
}

func hd(j *Journal) Position {
	p, err := j.Head()
	if err != nil {
		panic(err)
	}
	return p
}

func TestParsePosition(t *testing.T) {
	p, err := ParsePosition("3.17")
	if err != nil || p != (Position{3, 17}) || p.String() != "3.17" {
		t.Fatalf("got %v %v", p, err)
	}
	for _, bad := range []string{"", "3", "3.", ".4", "a.b", "3.4.5", "-1.2", "3.-4", "+3.4", " 3.4"} {
		if _, err := ParsePosition(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

func TestMarkFlushAppends(t *testing.T) {
	c := newClock()
	j := open(t, t.TempDir(), opts(c))
	j.Mark("site/a", true)
	if err := j.Flush(); err != nil {
		t.Fatal(err)
	}
	recs := all(t, j)
	if len(recs) != 1 || recs[0].Seq != 1 || recs[0].Unit != "site/a" || recs[0].Time != c.Now().UnixMilli() {
		t.Fatalf("records %+v", recs)
	}
	if h := hd(j); h != (Position{testEpoch, 1}) || j.Epoch() != testEpoch {
		t.Fatalf("head %v", h)
	}
}

func TestMarksDedupeWithinAFlush(t *testing.T) {
	j := open(t, t.TempDir(), opts(newClock()))
	for i := 0; i < 100; i++ {
		j.Mark("site/a", i%2 == 0)
	}
	j.Flush()
	if recs := all(t, j); len(recs) != 1 {
		t.Fatalf("records %+v", recs)
	}
}

func TestSlowMarksCoalesce(t *testing.T) {
	c := newClock()
	o := opts(c)
	o.CoalesceSlow = 60 * time.Second
	j := open(t, t.TempDir(), o)
	j.Mark("site/a/stats", false)
	c.Add(10 * time.Second)
	j.Mark("site/a/stats", false)
	c.Add(49 * time.Second)
	j.Mark("site/a/stats", false)
	j.Flush()
	if h := hd(j).Seq; h != 0 {
		t.Fatalf("flushed early: head %d", h)
	}
	c.Add(time.Second)
	j.Flush()
	if recs := all(t, j); len(recs) != 1 {
		t.Fatalf("after window: %+v", recs)
	}

	// A fast mark of a unit with a pending slow mark flushes it at once.
	j.Mark("site/b/stats", false)
	c.Add(20 * time.Second)
	j.Mark("site/b/stats", true)
	j.Flush()
	if recs := all(t, j); len(recs) != 2 || recs[1].Unit != "site/b/stats" {
		t.Fatalf("fast mark: %+v", recs)
	}
	// The window restarts after a flush.
	c.Add(30 * time.Second)
	j.Mark("site/b/stats", false)
	c.Add(59 * time.Second)
	j.Flush()
	if len(all(t, j)) != 2 {
		t.Fatal("window did not restart")
	}
}

func TestReopenContinuesSeq(t *testing.T) {
	dir := t.TempDir()
	c := newClock()
	j, err := Open(dir, testEpoch, opts(c))
	if err != nil {
		t.Fatal(err)
	}
	j.Mark("a", true)
	j.Mark("b", true)
	j.Flush()
	head, boot := hd(j), j.Boot()
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	j2 := open(t, dir, opts(c))
	if hd(j2) != head || j2.Boot() == boot || j2.Boot() == "" {
		t.Fatalf("head %v boot %q vs %q", hd(j2), j2.Boot(), boot)
	}
	j2.Mark("c", true)
	j2.Flush()
	recs := all(t, j2)
	if len(recs) != 3 || recs[2].Seq != head.Seq+1 {
		t.Fatalf("records %+v", recs)
	}
}

func TestCloseFlushesEverythingPending(t *testing.T) {
	dir := t.TempDir()
	c := newClock()
	j, _ := Open(dir, testEpoch, opts(c))
	j.Mark("slow", false)
	j.Close()
	j2 := open(t, dir, opts(c))
	if recs := all(t, j2); len(recs) != 1 || recs[0].Unit != "slow" {
		t.Fatalf("records %+v", recs)
	}
}

func lastSegment(t *testing.T, dir string) string {
	t.Helper()
	m, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if len(m) == 0 {
		t.Fatal("no segments")
	}
	return m[len(m)-1]
}

func TestTornLastLineTruncated(t *testing.T) {
	dir := t.TempDir()
	c := newClock()
	j, _ := Open(dir, testEpoch, opts(c))
	j.Mark("a", true)
	j.Mark("b", true)
	j.Flush()
	j.Close()
	f, err := os.OpenFile(lastSegment(t, dir), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(`{"s":3,"u":"tor`)
	f.Close()

	j2 := open(t, dir, opts(c))
	// The next record starts past anything the cut bytes could have held.
	h := hd(j2).Seq
	if h <= 3 {
		t.Fatalf("seq 3 may have been published before the cut; head %d", h)
	}
	if _, _, err := j2.After(Position{testEpoch, 0}, 10); !errors.Is(err, ErrReconcile) {
		t.Fatalf("across the cut: %v", err)
	}
	j2.Mark("c", true)
	j2.Flush()
	j2.Close()
	j3 := open(t, dir, opts(c))
	recs, _, err := j3.After(Position{testEpoch, h}, 10)
	if err != nil || len(recs) != 1 || recs[0].Unit != "c" || recs[0].Seq != h+1 {
		t.Fatalf("records %+v %v", recs, err)
	}
}

// Mark refuses what Open could not read back.
func TestEmptyUnitIsRefused(t *testing.T) {
	dir := t.TempDir()
	c := newClock()
	j, _ := Open(dir, testEpoch, opts(c))
	j.Mark("", true)
	j.Mark("site/a", true)
	j.Mark("site/b", true)
	j.Flush()
	j.Close()
	j2 := open(t, dir, opts(c))
	if hd(j2).Seq != 2 || len(all(t, j2)) != 2 {
		t.Fatalf("head %v", hd(j2))
	}
}

// One corrupted byte in the middle of the newest segment. Nothing is
// destroyed, no seq is reused, and an old cursor is not answered across it.
func TestMidCorruptionNeverReusesSeqs(t *testing.T) {
	dir := t.TempDir()
	c := newClock()
	j, _ := Open(dir, testEpoch, opts(c))
	for i := 0; i < 5; i++ {
		j.Mark(fmt.Sprintf("site/u%d", i), true)
		j.Flush()
	}
	j.Close()
	seg := lastSegment(t, dir)
	b, _ := os.ReadFile(seg)
	idx := 0
	for b[idx] != '\n' {
		idx++
	}
	b[idx+3] = '#'
	os.WriteFile(seg, b, 0o600)
	j2 := open(t, dir, opts(c))
	if after, _ := os.ReadFile(seg); len(after) != len(b) {
		t.Fatalf("Open cut the file: %d -> %d bytes", len(b), len(after))
	}
	if hd(j2).Seq < 5 {
		t.Fatalf("head fell to %v", hd(j2))
	}
	for i := 0; i < 6; i++ {
		j2.Mark(fmt.Sprintf("site/new%d", i), true)
		j2.Flush()
	}
	for _, s := range []uint64{0, 1, 3, 5} {
		if _, _, err := j2.After(Position{testEpoch, s}, 100); !errors.Is(err, ErrReconcile) {
			t.Errorf("After(%d): %v", s, err)
		}
	}
	recs, _, err := j2.After(Position{testEpoch, hd(j2).Seq - 6}, 100)
	if err != nil || len(recs) != 6 {
		t.Fatalf("new records: %v %+v", err, recs)
	}
	for _, r := range recs {
		if r.Seq <= 5 {
			t.Fatalf("reused seq %d", r.Seq)
		}
	}
}

// A leftover file at the next segment's name no longer stalls for ever.
func TestLeftoverSegmentIsReplaced(t *testing.T) {
	dir := t.TempDir()
	o := opts(newClock())
	o.SegmentBytes = 1
	o.FlushEvery = time.Hour
	j := open(t, dir, o)
	j.Mark("site/a", true)
	if err := j.Flush(); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, segName(testEpoch, 2)), []byte(`{"s":2,"u":"x","t":1}`+"\n"), 0o600)
	j.Mark("site/b", true)
	if err := j.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	recs := all(t, j)
	if len(recs) != 2 || recs[1].Unit != "site/b" || recs[1].Seq != 2 {
		t.Fatalf("records %+v", recs)
	}
}

// While marks cannot be made durable, After and Wait say so.
func TestStalledAfterFailedFlush(t *testing.T) {
	o := opts(newClock())
	o.FlushEvery = time.Hour
	j := open(t, t.TempDir(), o)
	j.Mark("a", true)
	j.Flush()
	boom := func() error { return errors.New("disk full") }
	j.fault.Store(&boom)
	j.Mark("b", true)
	if err := j.Flush(); err == nil {
		t.Fatal("want a flush error")
	}
	if _, _, err := j.After(hd(j), 10); !errors.Is(err, ErrStalled) {
		t.Fatalf("After: %v", err)
	}
	if err := j.Wait(context.Background(), hd(j)); !errors.Is(err, ErrStalled) {
		t.Fatalf("Wait: %v", err)
	}
	// A waiter already parked is woken by the failure.
	j.fault.Store(nil)
	if err := j.Flush(); err != nil {
		t.Fatal(err)
	}
	recs, _, err := j.After(Position{testEpoch, 1}, 10)
	if err != nil || len(recs) != 1 || recs[0].Unit != "b" {
		t.Fatalf("after recovery: %v %+v", err, recs)
	}
}

func TestParkedWaitSeesTheStall(t *testing.T) {
	o := opts(newClock())
	o.FlushEvery = time.Hour
	j := open(t, t.TempDir(), o)
	boom := func() error { return errors.New("disk full") }
	j.fault.Store(&boom)
	done := make(chan error, 1)
	go func() { done <- j.Wait(context.Background(), hd(j)) }()
	time.Sleep(30 * time.Millisecond)
	j.Mark("b", true)
	j.Flush()
	select {
	case err := <-done:
		if !errors.Is(err, ErrStalled) {
			t.Fatalf("got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Wait slept through the stall")
	}
}

func TestStalledWhenADueMarkWaitsTooLong(t *testing.T) {
	c := newClock()
	o := opts(c)
	o.FlushEvery = time.Hour // the loop never flushes
	j := open(t, t.TempDir(), o)
	j.Mark("a", true)
	c.Add(stallAfter - time.Second)
	if _, _, err := j.After(hd(j), 10); err != nil {
		t.Fatalf("not yet stalled: %v", err)
	}
	c.Add(2 * time.Second)
	if _, _, err := j.After(hd(j), 10); !errors.Is(err, ErrStalled) {
		t.Fatalf("After: %v", err)
	}
	if err := j.Flush(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := j.After(hd(j), 10); err != nil {
		t.Fatalf("after the flush: %v", err)
	}
	// A slow mark counts from the end of its window.
	j.Mark("s", false)
	c.Add(60*time.Second + stallAfter - time.Second)
	if _, _, err := j.After(hd(j), 10); err != nil {
		t.Fatalf("slow, within bound: %v", err)
	}
	c.Add(2 * time.Second)
	if _, _, err := j.After(hd(j), 10); !errors.Is(err, ErrStalled) {
		t.Fatalf("slow: %v", err)
	}
}

func segFiles(dir string) []string {
	m, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	sort.Strings(m)
	return m
}

// Probe B: a PARKED Wait notices the time-based stall of a hung flush.
func TestParkedWaitSeesAHungFlush(t *testing.T) {
	c := newClock()
	j := open(t, t.TempDir(), opts(c))
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	h := func() {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
	}
	j.hook.Store(&h)
	defer close(release)
	h0 := hd(j)
	done := make(chan error, 1)
	go func() { done <- j.Wait(context.Background(), h0) }()
	time.Sleep(30 * time.Millisecond)
	j.Mark("site/a", true)
	<-entered // the flush is hung inside its I/O, holding site/a
	c.Add(stallAfter + time.Second)
	select {
	case err := <-done:
		if !errors.Is(err, ErrStalled) {
			t.Fatalf("parked Wait returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a parked Wait slept through the stall")
	}
	if _, _, err := j.After(h0, 10); !errors.Is(err, ErrStalled) {
		t.Fatalf("After: %v", err)
	}
}

// Probe F: once a Mark can be dropped by Close, nothing answers "nothing new".
func TestNoNothingNewWhileClosing(t *testing.T) {
	dir := t.TempDir()
	o := opts(newClock())
	o.FlushEvery = time.Hour
	j, _ := Open(dir, testEpoch, o)
	j.Mark("a", true)
	j.Flush()
	h0 := hd(j)
	j.Mark("b", true) // so the final flush has work and runs the hook
	release := make(chan struct{})
	entered := make(chan struct{})
	hk := func() { close(entered); <-release }
	j.hook.Store(&hk)
	closeDone := make(chan error, 1)
	go func() { closeDone <- j.Close() }()
	<-entered
	j.Mark("site/changed-during-close", true) // dropped
	if _, _, err := j.After(h0, 10); !errors.Is(err, ErrClosed) {
		t.Fatalf("After: %v", err)
	}
	if _, err := j.Head(); !errors.Is(err, ErrClosed) {
		t.Fatalf("Head: %v", err)
	}
	if err := j.Wait(context.Background(), h0); !errors.Is(err, ErrClosed) {
		t.Fatalf("Wait: %v", err)
	}
	close(release)
	if err := <-closeDone; err != nil {
		t.Fatal(err)
	}
	// The final flush still made "b" durable.
	j2 := open(t, dir, o)
	if recs := all(t, j2); len(recs) != 2 || recs[1].Unit != "b" {
		t.Fatalf("records %+v", recs)
	}
}

// Probes H and D: Open never cuts a byte. A torn tail, or an eaten newline
// that makes complete records look torn, stays on disk; the new segment is
// there before anything else, so there is no crash window.
func TestOpenNeverCutsBytes(t *testing.T) {
	for _, mode := range []string{"torn", "eaten-newline"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			o := opts(newClock())
			o.FlushEvery = time.Hour
			j, _ := Open(dir, testEpoch, o)
			for i := 1; i <= 5; i++ {
				j.Mark(fmt.Sprintf("site/u%d", i), true)
				j.Flush()
			}
			j.Close()
			seg := segFiles(dir)[0]
			data, _ := os.ReadFile(seg)
			if mode == "torn" {
				data[len(data)-4] = '#'
			} else {
				nl := 0
				for i := range data {
					if data[i] == '\n' {
						if nl++; nl == 4 {
							data[i] = ' '
							break
						}
					}
				}
			}
			os.WriteFile(seg, data, 0o600)
			j2 := open(t, dir, o)
			if got, _ := os.ReadFile(seg); !bytes.Equal(got, data) {
				t.Fatalf("Open changed the segment: %d -> %d bytes", len(data), len(got))
			}
			if len(segFiles(dir)) != 2 {
				t.Fatalf("segments %v", segFiles(dir))
			}
			if hd(j2).Seq <= 5 {
				t.Fatalf("head %v", hd(j2))
			}
			for _, s := range []uint64{0, 3, 4, 5} {
				if _, _, err := j2.After(Position{testEpoch, s}, 100); !errors.Is(err, ErrReconcile) {
					t.Errorf("After(%d): %v", s, err)
				}
			}
		})
	}
}

// Probe E: an older segment's record that Open would reject is never served.
func TestReaderRejectsWhatOpenRejects(t *testing.T) {
	dir := t.TempDir()
	o := opts(newClock())
	o.FlushEvery = time.Hour
	j, _ := Open(dir, testEpoch, o)
	for i := 1; i <= 5; i++ {
		j.Mark(fmt.Sprintf("site/u%d", i), true)
		j.Flush()
	}
	j.Close()
	seg := segFiles(dir)[0]
	data, _ := os.ReadFile(seg)
	data = bytes.Replace(data, []byte(`"u":"site/u3"`), []byte(`"x":"site/u3"`), 1)
	os.WriteFile(seg, data, 0o600)
	j2 := open(t, dir, o)
	pos := Position{testEpoch, 2}
	var last error
	for k := 0; k < 10; k++ {
		recs, p, err := j2.After(pos, 1)
		if err != nil {
			last = err
			break
		}
		for _, r := range recs {
			if r.Unit == "" {
				t.Fatalf("served an empty unit: %+v", r)
			}
		}
		pos = p
	}
	if !errors.Is(last, ErrReconcile) {
		t.Fatalf("ended with %v", last)
	}
}

// Probe A (unix, not root): a read error is never read as "torn".
func TestReadErrorFailsOpenAndReaders(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs unix and a non-root user")
	}
	dir := t.TempDir()
	o := opts(newClock())
	o.SegmentBytes = 200
	j, _ := Open(dir, testEpoch, o)
	for i := 0; i < 20; i++ {
		j.Mark(fmt.Sprintf("u%d", i), true)
		j.Flush()
	}
	head := hd(j)
	j.Close()
	segs := segFiles(dir)
	if len(segs) < 3 {
		t.Fatalf("segments %d", len(segs))
	}
	newest := segs[len(segs)-1]
	before, _ := os.ReadFile(newest)
	if err := os.Chmod(newest, 0); err != nil {
		t.Fatal(err)
	}
	if j2, err := Open(dir, testEpoch, o); err == nil {
		j2.Close()
		t.Fatal("Open did not fail on a read error")
	}
	os.Chmod(newest, 0o600)
	if after, _ := os.ReadFile(newest); !bytes.Equal(before, after) {
		t.Fatal("the newest segment changed")
	}
	if len(segFiles(dir)) != len(segs) {
		t.Fatal("Open made files")
	}
	j3 := open(t, dir, o)
	if hd(j3) != head {
		t.Fatalf("head %v, want %v", hd(j3), head)
	}
	j3.Close()

	// An older segment at 000: Open does not scan it; a reader crossing it
	// gets the error, never the records past it.
	os.Chmod(segs[1], 0)
	defer os.Chmod(segs[1], 0o600)
	j4 := open(t, dir, o)
	if recs, _, err := j4.After(Position{testEpoch, 0}, 1000); err == nil {
		t.Fatalf("After crossed an unreadable segment: %d records", len(recs))
	}
}

// A closed journal never says "nothing new".
func TestClosedJournalRefuses(t *testing.T) {
	j, _ := Open(t.TempDir(), testEpoch, opts(newClock()))
	j.Mark("a", true)
	j.Flush()
	h := hd(j)
	j.Close()
	j.Mark("site/changed-after-close", true)
	if _, _, err := j.After(h, 10); !errors.Is(err, ErrClosed) {
		t.Fatalf("After: %v", err)
	}
	if _, err := j.Head(); !errors.Is(err, ErrClosed) {
		t.Fatalf("Head: %v", err)
	}
}

func TestCorruptMiddleSegmentDegradesToReconcile(t *testing.T) {
	dir := t.TempDir()
	c := newClock()
	o := opts(c)
	o.SegmentBytes = 256
	j, _ := Open(dir, testEpoch, o)
	for i := 0; i < 30; i++ {
		j.Mark(fmt.Sprintf("site/%02d", i), true)
		j.Flush()
	}
	j.Close()
	segs, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if len(segs) < 3 {
		t.Fatalf("want several segments, have %d", len(segs))
	}
	os.WriteFile(segs[1], []byte("garbage\x00\x00not json\n"), 0o600)

	j2 := open(t, dir, o)
	if hd(j2).Seq != 30 {
		t.Fatalf("head %v", hd(j2))
	}
	// The old position is not answered from garbage...
	if _, _, err := j2.After(Position{testEpoch, 0}, 100); !errors.Is(err, ErrReconcile) {
		t.Fatalf("want ErrReconcile, got %v", err)
	}
	// ...and new marks continue the seq.
	j2.Mark("x", true)
	j2.Flush()
	if hd(j2).Seq != 31 {
		t.Fatalf("head %v", hd(j2))
	}
}

func TestJunkNewestSegmentNeverReusesItsSeqs(t *testing.T) {
	dir := t.TempDir()
	c := newClock()
	o := opts(c)
	o.SegmentBytes = 200
	j, _ := Open(dir, testEpoch, o)
	for i := 0; i < 10; i++ {
		j.Mark(fmt.Sprintf("u%d", i), true)
		j.Flush()
	}
	j.Close()
	last := lastSegment(t, dir)
	var ep, first uint64
	if _, err := fmt.Sscanf(filepath.Base(last), "%020d-%020d.jsonl", &ep, &first); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(last, []byte("junk"), 0o600)
	j2 := open(t, dir, o)
	j2.Mark("n", true)
	j2.Flush()
	// The seq is never reused: seq `first` may have been published
	// before the cut.
	if hd(j2).Seq <= first {
		t.Fatalf("head %v, the lost segment started at %d", hd(j2), first)
	}
}

func TestAfterOutsideRetention(t *testing.T) {
	t.Run("age", func(t *testing.T) {
		c := newClock()
		o := opts(c)
		o.SegmentBytes = 200
		o.Retention = time.Hour
		j := open(t, t.TempDir(), o)
		for i := 0; i < 10; i++ {
			j.Mark(fmt.Sprintf("old%d", i), true)
			j.Flush()
		}
		c.Add(2 * time.Hour)
		for i := 0; i < 3; i++ {
			j.Mark(fmt.Sprintf("new%d", i), true)
			j.Flush()
		}
		j.Flush() // retention runs at each flush
		checkPruned(t, j)
	})
	t.Run("bytes", func(t *testing.T) {
		c := newClock()
		o := opts(c)
		o.SegmentBytes = 200
		o.MaxBytes = 600
		j := open(t, t.TempDir(), o)
		for i := 0; i < 30; i++ {
			j.Mark(fmt.Sprintf("u%d", i), true)
			j.Flush()
		}
		checkPruned(t, j)
	})
}

func checkPruned(t *testing.T, j *Journal) {
	t.Helper()
	if _, _, err := j.After(Position{testEpoch, 0}, 10); !errors.Is(err, ErrReconcile) {
		t.Fatalf("old position: %v", err)
	}
	var oldest uint64
	for s := uint64(1); s <= hd(j).Seq; s++ {
		if _, _, err := j.After(Position{testEpoch, s - 1}, 1); err == nil {
			oldest = s
			break
		}
	}
	if oldest <= 1 {
		t.Fatalf("nothing pruned (oldest %d)", oldest)
	}
	recs, pos, err := j.After(Position{testEpoch, oldest - 1}, 1000)
	if err != nil || len(recs) == 0 || recs[0].Seq != oldest {
		t.Fatalf("oldest-1: %v %+v", err, recs)
	}
	if pos.Seq != hd(j).Seq || recs[len(recs)-1].Seq != hd(j).Seq {
		t.Fatalf("pos %v head %v", pos, hd(j))
	}
	if _, _, err := j.After(Position{testEpoch, oldest - 2}, 1000); !errors.Is(err, ErrReconcile) {
		t.Fatalf("oldest-2: %v", err)
	}
}

func TestAfterRefusesOtherEpochAndAhead(t *testing.T) {
	j := open(t, t.TempDir(), opts(newClock()))
	j.Mark("a", true)
	j.Flush()
	for _, p := range []Position{{testEpoch + 1, 0}, {testEpoch - 1, 0}, {testEpoch, 2}} {
		if _, _, err := j.After(p, 10); !errors.Is(err, ErrReconcile) {
			t.Errorf("%v: %v", p, err)
		}
	}
	if recs, pos, err := j.After(Position{testEpoch, 1}, 10); err != nil || len(recs) != 0 || pos != (Position{testEpoch, 1}) {
		t.Errorf("at head: %v %v %v", recs, pos, err)
	}
}

func TestAfterOnlySeesDurable(t *testing.T) {
	c := newClock()
	o := opts(c)
	o.FlushEvery = time.Hour
	j := open(t, t.TempDir(), o)
	j.Mark("a", true)
	if hd(j).Seq != 0 || len(all(t, j)) != 0 {
		t.Fatal("a pending mark is visible")
	}
}

func TestWaitWakesOnFlush(t *testing.T) {
	j := open(t, t.TempDir(), opts(newClock()))
	done := make(chan error, 1)
	go func() { done <- j.Wait(context.Background(), hd(j)) }()
	time.Sleep(20 * time.Millisecond)
	start := time.Now()
	j.Mark("a", true)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("err %v after %v", err, time.Since(start))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not wake")
	}
	// Already behind: returns at once.
	if err := j.Wait(context.Background(), Position{testEpoch, 0}); err != nil {
		t.Fatal(err)
	}
}

func TestWaitHonoursContext(t *testing.T) {
	j := open(t, t.TempDir(), opts(newClock()))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := j.Wait(ctx, hd(j)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
}

func TestWaitWakesOnClose(t *testing.T) {
	j, _ := Open(t.TempDir(), testEpoch, opts(newClock()))
	done := make(chan error, 1)
	go func() { done <- j.Wait(context.Background(), hd(j)) }()
	time.Sleep(20 * time.Millisecond)
	j.Close()
	select {
	case err := <-done:
		if !errors.Is(err, ErrClosed) {
			t.Fatalf("got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Wait stuck after Close")
	}
}

func TestRotateSegments(t *testing.T) {
	dir := t.TempDir()
	o := opts(newClock())
	o.SegmentBytes = 1024
	j := open(t, dir, o)
	for i := 0; i < 200; i++ {
		j.Mark(fmt.Sprintf("site/%03d", i), true)
	}
	j.Flush() // one big batch must still rotate
	segs, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if len(segs) < 3 {
		t.Fatalf("segments %d", len(segs))
	}
	recs, _, err := j.After(Position{testEpoch, 0}, 1000)
	if err != nil || len(recs) != 200 {
		t.Fatalf("%v %d", err, len(recs))
	}
	for i, r := range recs {
		if r.Seq != uint64(i+1) || r.Unit != fmt.Sprintf("site/%03d", i) {
			t.Fatalf("record %d: %+v", i, r)
		}
	}
	// And from the segments after a reopen (memory holds only the last one).
	j.Close()
	j2 := open(t, dir, o)
	recs, _, err = j2.After(Position{testEpoch, 0}, 1000)
	if err != nil || len(recs) != 200 || recs[199].Seq != 200 {
		t.Fatalf("reopen: %v %d", err, len(recs))
	}
	recs, pos, _ := j2.After(Position{testEpoch, 10}, 5)
	if len(recs) != 5 || recs[0].Seq != 11 || pos.Seq != 15 {
		t.Fatalf("page: %+v %v", recs, pos)
	}
}

func TestSegmentNames(t *testing.T) {
	dir := t.TempDir()
	j := open(t, dir, opts(newClock()))
	j.Mark("a", true)
	j.Flush()
	want := filepath.Join(dir, fmt.Sprintf("%020d-%020d.jsonl", testEpoch, 1))
	if _, err := os.Stat(want); err != nil {
		t.Fatal(err)
	}
}

func TestOlderEpochSegmentsAreRemoved(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, fmt.Sprintf("%020d-%020d.jsonl", testEpoch-1, 1))
	os.WriteFile(old, []byte(`{"s":1,"u":"a","t":1}`+"\n"), 0o600)
	j := open(t, dir, opts(newClock()))
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("old epoch kept: %v", err)
	}
	if hd(j).Seq != 0 {
		t.Fatalf("head %v", hd(j))
	}
}

func TestFileModes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix modes")
	}
	dir := filepath.Join(t.TempDir(), "cluster", "node", "journal")
	o := opts(newClock())
	o.SegmentBytes = 200
	j := open(t, dir, o)
	for i := 0; i < 10; i++ {
		j.Mark(fmt.Sprintf("u%d", i), true)
		j.Flush()
	}
	st, err := os.Stat(dir)
	if err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("dir %v %v", st, err)
	}
	segs, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if len(segs) < 2 {
		t.Fatal("no rotation")
	}
	for _, s := range segs {
		if st, _ := os.Stat(s); st.Mode().Perm() != 0o600 {
			t.Errorf("%s %v", s, st.Mode())
		}
	}
}

func TestConcurrentMarks(t *testing.T) {
	dir := t.TempDir()
	j := open(t, dir, Options{FlushEvery: 5 * time.Millisecond})
	var wg sync.WaitGroup
	for g := 0; g < 50; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 1000; i++ {
				j.Mark(fmt.Sprintf("site/%d-%d", g, i), i%2 == 0)
			}
		}(g)
	}
	wg.Wait()
	if err := j.Close(); err != nil { // drains slow marks too
		t.Fatal(err)
	}
	j2 := open(t, dir, Options{})
	recs, _, err := j2.After(Position{testEpoch, 0}, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 50000 {
		t.Fatalf("records %d", len(recs))
	}
	seen := map[string]bool{}
	var prev uint64
	for _, r := range recs {
		if r.Seq <= prev || seen[r.Unit] {
			t.Fatalf("seq %d after %d, or %s twice", r.Seq, prev, r.Unit)
		}
		prev = r.Seq
		seen[r.Unit] = true
	}
}

// Mark must return promptly while a flush is stalled inside its I/O, and
// during and after Close.
func TestMarkNeverBlocks(t *testing.T) {
	dir := t.TempDir()
	j, err := Open(dir, testEpoch, opts(newClock()))
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	hook := func() {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
	}
	j.hook.Store(&hook)
	j.Mark("a", true)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("flush never started")
	}
	// The flush is stalled holding the writer side. Readers do not wait for
	// it either.
	_ = hd(j)
	if _, _, err := j.After(Position{testEpoch, 0}, 10); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		for g := 0; g < 20; g++ {
			wg.Add(1)
			go func(g int) {
				defer wg.Done()
				for i := 0; i < 500; i++ {
					j.Mark(fmt.Sprintf("s%d-%d", g, i), i%2 == 0)
				}
			}(g)
		}
		wg.Wait()
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Mark blocked behind a stalled flush")
	}
	closed := make(chan struct{})
	go func() { j.Close(); close(closed) }()
	time.Sleep(20 * time.Millisecond)
	markDone := make(chan struct{})
	go func() { j.Mark("late", true); close(markDone) }()
	select {
	case <-markDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Mark blocked during Close")
	}
	close(release)
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close stuck")
	}
	j.Mark("after", true) // after Close: a no-op, no panic

	// The 10,000 marks made during the stalled flush are durable.
	j2 := open(t, dir, Options{})
	recs, _, err := j2.After(Position{testEpoch, 0}, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, r := range recs {
		got[r.Unit] = true
	}
	if !got["a"] || len(got) != 10001 {
		t.Fatalf("durable units: %d", len(got))
	}
}

// A failing write restores what it took: nothing is lost, and the journal
// recovers when the disk does.
func TestFlushFailureLosesNothing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "j")
	o := opts(newClock())
	o.FlushEvery = time.Hour
	j := open(t, dir, o)
	j.Mark("a", true)
	if err := j.Flush(); err != nil {
		t.Fatal(err)
	}
	// Break the open segment's handle.
	j.flushMu.Lock()
	j.cur.Close()
	j.flushMu.Unlock()
	j.Mark("b", true)
	if err := j.Flush(); err == nil {
		t.Fatal("want a write error")
	}
	if hd(j).Seq != 1 {
		t.Fatalf("head %v", hd(j))
	}
	if err := j.Flush(); err != nil {
		t.Fatalf("retry: %v", err)
	}
	recs := all(t, j)
	if len(recs) != 2 || recs[1].Unit != "b" || recs[1].Seq != 2 {
		t.Fatalf("records %+v", recs)
	}
}

// gateClock blocks exactly one Now() call after armed is set, until release.
type gateClock struct {
	*fakeClock
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func newGate() *gateClock {
	return &gateClock{fakeClock: newClock(), entered: make(chan struct{}), release: make(chan struct{})}
}

func (g *gateClock) Now() time.Time {
	if g.armed.CompareAndSwap(true, false) {
		close(g.entered)
		<-g.release
	}
	return g.fakeClock.Now()
}

// An After that started before Close, and reads the head after Close
// finished and a Mark was dropped, must not answer "nothing new". The gate
// stops the call inside stalled()'s clock read, between its two checks.
func TestAfterInFlightDuringCloseNeverSaysNothingNew(t *testing.T) {
	g := newGate()
	j, err := Open(t.TempDir(), testEpoch, Options{FlushEvery: time.Hour, Now: g.Now})
	if err != nil {
		t.Fatal(err)
	}
	j.Mark("a", true)
	if err := j.Flush(); err != nil {
		t.Fatal(err)
	}
	h := hd(j)
	g.armed.Store(true)
	type res struct {
		n   int
		err error
	}
	rc := make(chan res, 1)
	go func() {
		recs, _, err := j.After(h, 10)
		rc <- res{len(recs), err}
	}()
	<-g.entered
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	j.Mark("site/dropped-after-close", true)
	close(g.release)
	r := <-rc
	if !errors.Is(r.err, ErrClosed) {
		t.Fatalf("After during Close: n=%d err=%v, want ErrClosed", r.n, r.err)
	}
}

// A switchover's freeze: a slow mark made before Seal is
// written by the next Flush, inside its window or not, so the head the
// freeze reads covers it and Close writes nothing past it; marks after Seal
// are dropped, one Debug line per unit, and the head stays; after Unseal
// marks are recorded again.
func TestSealDropsLaterMarks(t *testing.T) {
	c := newClock()
	logs := &lockedBuffer{}
	o := opts(c)
	o.FlushEvery = time.Hour // only the test's flushes
	o.Logger = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	dir := t.TempDir()
	j := open(t, dir, o)
	j.Mark("site/a", true)
	j.Mark("site/slow", false)
	j.Seal()
	if err := j.Flush(); err != nil {
		t.Fatal(err)
	}
	if recs := all(t, j); len(recs) != 2 || recs[0].Unit != "site/a" || recs[1].Unit != "site/slow" {
		t.Fatalf("records after the sealed flush: %+v", recs)
	}
	head := hd(j)
	for range 3 {
		j.Mark("site/b", true)
		j.Mark("site/c", false)
	}
	c.Add(2 * time.Minute) // past any slow window
	if err := j.Flush(); err != nil {
		t.Fatal(err)
	}
	if h := hd(j); h != head {
		t.Fatalf("head %v after marks while sealed, want %v", h, head)
	}
	got := logs.String()
	for _, u := range []string{"site/b", "site/c"} {
		if n := strings.Count(got, "unit="+u); n != 1 {
			t.Errorf("%d log lines name %s, want 1:\n%s", n, u, got)
		}
	}
	if !strings.Contains(got, "level=DEBUG") {
		t.Errorf("the dropped marks were not logged at Debug:\n%s", got)
	}
	j.Unseal()
	j.Mark("site/d", true)
	if err := j.Flush(); err != nil {
		t.Fatal(err)
	}
	recs := all(t, j)
	if len(recs) != 3 || recs[2].Unit != "site/d" {
		t.Fatalf("records after Unseal: %+v", recs)
	}

	// Sealed again, nothing pending: Close writes nothing past the head.
	j.Mark("site/e", false)
	j.Seal()
	if err := j.Flush(); err != nil {
		t.Fatal(err)
	}
	head = hd(j)
	j.Mark("site/f", false)
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	j2 := open(t, dir, o)
	if h := hd(j2); h != head {
		t.Fatalf("head %v after Close of a sealed journal, want %v", h, head)
	}
}

// lockedBuffer is a log sink a test may read while the journal writes.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}
