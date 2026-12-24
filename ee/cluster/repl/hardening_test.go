//go:build ee

package repl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/ee/cluster/wire"
	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/provenance"
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/storetest"
)

// Names, busy writers, persistent failures and the secret.

// On unix a backslash is an ordinary name byte, as the writer's file
// system holds it: a file named with one replicates like any other, and the
// run ends clean. (Windows holds no such name.)
func TestBackslashNameReplicates(t *testing.T) {
	if isWindows() {
		t.Skip("a backslash is a separator on Windows")
	}
	t.Parallel()
	r := newFrig(t, frigOpts{})
	r.sync()
	plain := r.site("plain")
	mustDo(t, os.WriteFile(filepath.Join(plain.FilesDir(), `a\b.html`), []byte("back"), 0o644))
	r.sync()
	b, err := os.ReadFile(r.fabs("sites/" + plain.ViewID + `/files/a\b.html`))
	if err != nil || string(b) != "back" {
		t.Fatalf("the follower's copy: %q, %v", b, err)
	}
	if p := r.settle(r.f, "after the run"); !p.Reconciled || !p.ReconcileClean || len(p.Pending) != 0 {
		t.Fatalf("progress: %+v", p)
	}
}

// A delta request carries a name that is not valid UTF-8 as its exact
// bytes, and one that is valid as the document it always was.
func TestDeltaRequestNameLossless(t *testing.T) {
	for _, name := range []string{"sites/x/files/caf\xe9.bin", "sites/x/files/ok ü.bin"} {
		b, err := json.Marshal(DeltaRequest{Unit: "site/x", Path: store.RawPath(name), Signature: []byte{1, 2}})
		if err != nil {
			t.Fatal(err)
		}
		if bytes.ContainsRune(b, '�') {
			t.Errorf("%q encodes as %s", name, b)
		}
		var back DeltaRequest
		if err := json.Unmarshal(b, &back); err != nil || string(back.Path) != name || !bytes.Equal(back.Signature, []byte{1, 2}) {
			t.Errorf("%q: round trip %+v, %v", name, back, err)
		}
	}
	b, _ := json.Marshal(DeltaRequest{Unit: "u", Path: "p", Signature: []byte{1}})
	if string(b) != `{"unit":"u","path":"p","signature":"AQ=="}` {
		t.Errorf("a valid name's request: %s", b)
	}
}

// A file whose name is not valid UTF-8 (a legacy zip's, an FTP
// client's, a container's) replicates byte-exactly, whole and as a delta,
// and the run ends clean: the digests of both sides agree. (Windows holds no
// such name, and neither does macOS's APFS.)
func TestNameNotUTF8Replicates(t *testing.T) {
	if isWindows() {
		t.Skip("Windows file names are UTF-16")
	}
	t.Parallel()
	r := newFrig(t, frigOpts{})
	r.sync()
	plain := r.site("plain")
	small, large := "caf\xe9.html", "gro\xdf.bin"
	err := os.WriteFile(filepath.Join(plain.FilesDir(), small), []byte("<h1>caf\xe9</h1>"), 0o644)
	if errors.Is(err, syscall.EILSEQ) {
		t.Skipf("this file system holds no such name: %v", err)
	}
	mustDo(t, err)
	big := randBytes(31, 2<<20)
	mustDo(t, os.WriteFile(filepath.Join(plain.FilesDir(), large), big, 0o644))
	r.sync()
	frel := "sites/" + plain.ViewID + "/files/"
	for name, want := range map[string][]byte{small: []byte("<h1>caf\xe9</h1>"), large: big} {
		if b, err := os.ReadFile(r.fabs(frel + name)); err != nil || !bytes.Equal(b, want) {
			t.Fatalf("%q on the follower: %d bytes, %v", name, len(b), err)
		}
	}
	// The large file changes in one block: it travels as a delta, asked for
	// by its exact name.
	var deltas atomic.Int32
	r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		resp, err := real()
		if err == nil && req.URL.Path == DeltaPath && resp.StatusCode == http.StatusOK {
			deltas.Add(1)
		}
		return resp, err
	})
	copy(big[1<<20:], bytes.Repeat([]byte{'z'}, 4096))
	mustDo(t, os.WriteFile(filepath.Join(plain.FilesDir(), large), big, 0o644))
	r.sync()
	r.caller.setHook(nil)
	if b, err := os.ReadFile(r.fabs(frel + large)); err != nil || !bytes.Equal(b, big) {
		t.Fatalf("after the delta: %d bytes, %v", len(b), err)
	}
	if deltas.Load() == 0 {
		t.Error("the changed file was not fetched as a delta")
	}
	// A second run finds nothing: the digests agree.
	r.mustReconcile(r.f)
	if p := r.settle(r.f, "the second run"); !p.Reconciled || !p.ReconcileClean || len(p.Pending) != 0 || r.f.lastQueued() != 0 {
		t.Fatalf("progress: %+v (queued %d)", p, r.f.lastQueued())
	}
	if strings.Contains(r.flogs.String(), "level=WARN") || strings.Contains(r.flogs.String(), "level=ERROR") {
		t.Errorf("warnings while replicating:\n%s", r.flogs.String())
	}
}

// The fast lane never waits on a BUSY answer. A tighten whose site read
// the writer answers BUSY with a Retry-After of 30 s goes back on a timer of
// that long, uncounted as a failure, and a lock on another site lands
// meanwhile: its tighten, which its site apply waits for, is not held up.
func TestFastLaneBusyRequeues(t *testing.T) {
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
	r.runSynced()
	a, b := r.site("spa"), r.site("viewer")
	var asked atomic.Int32
	r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		if req.URL.Path == SitePath && req.URL.Query().Get("id") == a.ViewID {
			asked.Add(1)
			resp := synthetic(503, CodeBusy)
			resp.Header.Set("Retry-After", "30")
			return resp, nil
		}
		return real()
	})
	mustDo(t, r.root.Store.Update(a, func(m *store.Meta) error { m.Name = "busy"; return nil }))
	r.flushHead()
	waitUntil(t, 10*time.Second, "A's tighten asked", func() bool { return asked.Load() >= 1 })
	_, err := r.root.Store.SetLock(b, &store.SiteLock{At: time.Now().UTC(), By: store.LockByAdmin, Reason: "while A is busy"})
	mustDo(t, err)
	r.flushHead()
	waitUntil(t, 5*time.Second, "B's lock while A's site read is answered BUSY", func() bool {
		m, ok := r.fmeta(b.ViewID)
		return ok && m.Locked != nil
	})
	if n := asked.Load(); n != 1 {
		t.Fatalf("A's site read was asked %d times within its Retry-After", n)
	}
	requeued(t, r.f, store.SiteUnit(a.ViewID), 20*time.Second)
	r.caller.setHook(nil)
	// A new record of A is tried at once.
	mustDo(t, r.root.Store.Update(a, func(m *store.Meta) error { m.Name = "free"; return nil }))
	r.waitApplied("A after the BUSY answer")
}

// requeued fails the test unless unit is pending, uncounted as a failure,
// and waits at least wait more before it is tried again.
func requeued(t *testing.T, f *Follower, unit string, wait time.Duration) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.pending[unit]
	if p == nil {
		t.Fatalf("%s is not pending", unit)
	}
	if p.failures != 0 || time.Until(p.notBefore) < wait {
		t.Fatalf("%s: %d failures, tried again in %v; want none, and at least %v", unit, p.failures, time.Until(p.notBefore), wait)
	}
}

// The writer answers a site read under the site's lock, which a
// streamed upload holds for as long as it streams. A tighten's site read is
// bounded to fastSiteRead: past it the tighten goes back on a timer,
// uncounted as a failure, and a lock on another site lands meanwhile.
func TestTightenSiteReadBounded(t *testing.T) {
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
	r.runSynced()
	a, b := r.site("spa"), r.site("viewer")
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	var asked atomic.Int32
	r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		if req.URL.Path == SitePath && req.URL.Query().Get("id") == a.ViewID {
			asked.Add(1)
			select {
			case <-release:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		}
		return real()
	})
	mustDo(t, r.root.Store.Update(a, func(m *store.Meta) error { m.Name = "held"; return nil }))
	r.flushHead()
	waitUntil(t, 10*time.Second, "A's tighten asked", func() bool { return asked.Load() >= 1 })
	start := time.Now()
	_, err := r.root.Store.SetLock(b, &store.SiteLock{At: time.Now().UTC(), By: store.LockByAdmin, Reason: "while A's read hangs"})
	mustDo(t, err)
	r.flushHead()
	waitUntil(t, 6*time.Second, "B's lock while A's site read hangs", func() bool {
		m, ok := r.fmeta(b.ViewID)
		return ok && m.Locked != nil
	})
	t.Logf("B's lock landed %v after it was set", time.Since(start).Round(time.Millisecond))
	waitUntil(t, 10*time.Second, "A's tighten back on its timer", func() bool {
		r.f.mu.Lock()
		defer r.f.mu.Unlock()
		p := r.f.pending[store.SiteUnit(a.ViewID)]
		return p != nil && p.failures == 0 && !p.notBefore.IsZero()
	})
	unblock()
	r.caller.setHook(nil)
	r.waitApplied("A once its read answers")
}

// A request the writer keeps answering BUSY is asked again, logged at
// WARN once that has gone on for busyWarn, and given up once it has for
// streamMax, the bound of a stream: a JSON call and a stream alike.
func TestBusyWaitsWarnAndEnd(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	f := r.f
	f.busyWarn, f.streamMax = 200*time.Millisecond, 1500*time.Millisecond
	r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		if req.URL.Path == ManifestPath || req.URL.Path == FilePath {
			resp := synthetic(503, CodeBusy)
			resp.Header.Set("Retry-After", "1")
			return resp, nil
		}
		return real()
	})
	plain := r.site("plain")
	for name, call := range map[string]func() error{
		"a manifest": func() error {
			_, err := f.do(context.Background(), http.MethodGet, ManifestPath, url.Values{"unit": {store.UnitReports}}, nil)
			return err
		},
		"a file": func() error {
			unit := store.SiteUnit(plain.ViewID)
			_, _, err := f.stream(context.Background(), http.MethodGet, FilePath,
				url.Values{"unit": {unit}, "path": {"sites/" + plain.ViewID + "/files/index.html"}}, nil, unit)
			return err
		},
	} {
		start := time.Now()
		err := call()
		took := time.Since(start)
		if err == nil || took < time.Second || took > 10*time.Second {
			t.Errorf("%s: %v after %v, want an end within streamMax", name, err, took)
		}
	}
	for _, unit := range []string{store.UnitReports, store.SiteUnit(plain.ViewID)} {
		if !slices.ContainsFunc(strings.Split(r.flogs.String(), "\n"), func(l string) bool {
			return strings.Contains(l, "level=WARN") && strings.Contains(l, CodeBusy) && strings.Contains(l, "unit="+unit)
		}) {
			t.Errorf("no WARN for %s:\n%s", unit, r.flogs.String())
		}
	}
}

// A fast unit the writer keeps answering BUSY goes back on its timer
// each time, is logged at WARN once that has gone on for busyWarn, and backs
// off as a failure once it has for streamMax.
func TestFastLaneBusyWarnsAndBacksOff(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	f := r.f
	f.busyWarn, f.streamMax = 50*time.Millisecond, 300*time.Millisecond
	u, err := units.Parse(store.UnitSecret)
	mustDo(t, err)
	it := item{unit: u.Name}
	f.mu.Lock()
	f.enqueueLocked(u, 1, f.now())
	p := f.pending[u.Name]
	f.mu.Unlock()
	start := time.Now()
	for {
		f.mu.Lock()
		failed := p.failures > 0
		f.held[it.key()] = p.ver
		ver := p.ver
		f.mu.Unlock()
		if failed {
			break
		}
		if time.Since(start) > 5*time.Second {
			t.Fatal("a unit answered BUSY for 5 s never backed off")
		}
		f.finish(it, ver, outcome{busy: true, busyAfter: time.Millisecond, writerBusy: true})
		time.Sleep(10 * time.Millisecond)
	}
	if took := time.Since(start); took < 300*time.Millisecond {
		t.Fatalf("backed off after %v, before streamMax", took)
	}
	if !strings.Contains(r.flogs.String(), "level=WARN") {
		t.Errorf("no WARN:\n%s", r.flogs.String())
	}
}

// A writer whose journal answers 503 STALLED or CLOSED says it is
// broken; that is no contact. Contact stays where the last accepted answer
// left it, so promotable falls after 60 s and the rotation after StaleAfter,
// as for a writer that cannot be reached.
func TestStalledWriterIsNoContact(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	r.sync()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	mustDo(t, r.f.checkWriter(ctx))
	before := r.f.Progress().Contact
	if before.IsZero() {
		t.Fatal("no contact after an accepted answer")
	}
	for _, code := range []string{CodeStalled, CodeClosed} {
		r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
			if req.URL.Path == JournalPath {
				resp := synthetic(503, code)
				resp.Header.Set("Retry-After", "1")
				return resp, nil
			}
			return real()
		})
		time.Sleep(10 * time.Millisecond)
		if err := r.f.checkWriter(ctx); err == nil {
			t.Fatalf("%s: the check of the writer succeeded", code)
		}
		var wg sync.WaitGroup
		if err := r.f.pollOnce(ctx, &wg, 0); err == nil {
			t.Fatalf("%s: a poll succeeded", code)
		}
		wg.Wait()
		if _, err := r.f.startReconcile(ctx); err == nil {
			t.Fatalf("%s: a reconciliation started", code)
		}
		if got := r.f.Progress().Contact; !got.Equal(before) {
			t.Fatalf("%s moved the contact from %v to %v", code, before, got)
		}
	}
	r.caller.setHook(nil)
	mustDo(t, r.f.checkWriter(ctx))
	if got := r.f.Progress().Contact; !got.After(before) {
		t.Fatalf("an accepted answer did not move the contact: %v", got)
	}
}

// An apply whose diff is empty commits nothing: no plan is staged,
// written or synced. The sweep marks a site's statistics only when it purged
// something, but a reconciliation or a stray mark still names unchanged
// units. A unit that differs still commits.
func TestEmptyDiffCommitsNothing(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	r.sync()
	plain := r.site("plain")
	var mu sync.Mutex
	committed := map[string]bool{}
	r.setBetween(func(unit, step string) error {
		mu.Lock()
		committed[unit] = true
		mu.Unlock()
		return nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	stats := store.SiteStatsUnit(plain.ViewID)
	unchanged := []string{stats, store.UnitZones, store.UnitSecret, store.UnitSalts, units.NameClusterCA, store.SiteGitUnit(r.site("git").ViewID)}
	for _, unit := range unchanged {
		mustDo(t, r.f.SyncUnits(ctx, unit))
	}
	mu.Lock()
	for _, unit := range unchanged {
		if committed[unit] {
			t.Errorf("%s committed with nothing to apply", unit)
		}
	}
	mu.Unlock()
	if ents, _ := os.ReadDir(r.fabs(units.StagingDir)); len(ents) != 0 {
		t.Errorf("staging holds %d entries", len(ents))
	}
	mustDo(t, r.root.Store.RecordProvenance(plain, provenance.Entry{Action: provenance.ActionUpload, IP: "198.51.100.1"}))
	mustDo(t, r.f.SyncUnits(ctx, stats))
	mu.Lock()
	if !committed[stats] {
		t.Error("a changed unit did not commit")
	}
	mu.Unlock()
	r.requireEqual()
}

// failingCause is the cause the follower records for a pending unit that
// keeps failing, "" when it is not pending or not failing.
func failingCause(f *Follower, unit string) string {
	for _, p := range f.Progress().Pending {
		if p.Unit == unit {
			return p.Failing
		}
	}
	return ""
}

// entered counts the ERROR lines that say unit entered the failing state.
func entered(r *frig, unit string) int {
	n := 0
	for _, l := range strings.Split(r.flogs.String(), "\n") {
		if strings.Contains(l, "level=ERROR") && strings.Contains(l, "keeps failing") && strings.Contains(l, "unit="+unit) {
			n++
		}
	}
	return n
}

// A unit that keeps failing for a cause retrying cannot fix costs its
// site and promotability, never the node's rotation. Each cause, on the
// site's own unit:
//
//   - the follower stops serving that site (Serves), and serves the others;
//   - the unit leaves the serving count (Failing) and stays pending;
//   - a reconciliation settles it as unknown: the run ends, Reconciled
//     becomes true, ReconcileClean stays false;
//   - it is logged at ERROR once, however often it is tried again;
//   - nothing of the site changes here meanwhile;
//   - once the cause is gone, it applies, the site serves again and the next
//     run is clean.
func TestPersistentFailureCostsTheSite(t *testing.T) {
	type cause struct {
		name string
		set  func(r *frig, s *store.Site) (undo func())
	}
	hook := func(r *frig, unit string, answer func(resp *http.Response) *http.Response) {
		r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
			if req.URL.Path != ManifestPath || req.URL.Query().Get("unit") != unit {
				return real()
			}
			resp, err := real()
			if err != nil || resp.StatusCode != http.StatusOK {
				return resp, err
			}
			return answer(resp), nil
		})
	}
	addEntry := func(r *frig, unit string, e store.Entry) {
		hook(r, unit, func(resp *http.Response) *http.Response {
			return rewriteJSON(resp, func(a *ManifestAnswer) { a.Entries = append(a.Entries, e) })
		})
	}
	causes := []cause{
		{"the writer's meta does not parse", func(r *frig, s *store.Site) func() {
			p := filepath.Join(s.Dir(), "meta.json")
			good, err := os.ReadFile(p)
			mustDo(r.t, err)
			mustDo(r.t, os.WriteFile(p, []byte(`{"id":`), 0o644))
			r.j.Mark(store.SiteUnit(s.ViewID), true)
			return func() { mustDo(r.t, os.WriteFile(p, good, 0o644)) }
		}},
		// What a folder the writer cannot read answers (unix, as root it
		// can read it: the answer is the writer's own, by a hook).
		{"the writer cannot read the unit", func(r *frig, s *store.Site) func() {
			hook(r, store.SiteUnit(s.ViewID), func(resp *http.Response) *http.Response {
				resp.Body.Close()
				return synthetic(500, CodeWalkFailed)
			})
			r.j.Mark(store.SiteUnit(s.ViewID), true)
			return func() { r.caller.setHook(nil) }
		}},
		{"a manifest the follower refuses", func(r *frig, s *store.Site) func() {
			addEntry(r, store.SiteUnit(s.ViewID), store.Entry{Path: "sites/" + s.ViewID + "/files/a\x00b", Type: store.EntryDir, Mode: 0o755})
			r.j.Mark(store.SiteUnit(s.ViewID), true)
			return func() { r.caller.setHook(nil) }
		}},
		{"a plan the applier refuses", func(r *frig, s *store.Site) func() {
			addEntry(r, store.SiteUnit(s.ViewID), store.Entry{Path: "sites/" + s.ViewID + "/files/idx", Type: store.EntryIndex, Site: s.ViewID})
			r.j.Mark(store.SiteUnit(s.ViewID), true)
			return func() { r.caller.setHook(nil) }
		}},
	}
	if isWindows() {
		// Windows takes a backslash for a separator; there it stays a
		// path the follower refuses.
		causes = append(causes, cause{"a backslash on Windows", func(r *frig, s *store.Site) func() {
			addEntry(r, store.SiteUnit(s.ViewID), store.Entry{Path: "sites/" + s.ViewID + `/files/a\b`, Type: store.EntryDir, Mode: 0o755})
			r.j.Mark(store.SiteUnit(s.ViewID), true)
			return func() { r.caller.setHook(nil) }
		}})
	}
	for _, c := range causes {
		t.Run(strings.ReplaceAll(c.name, "'", ""), func(t *testing.T) {
			t.Parallel()
			r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
			r.runSynced()
			plain, other := r.site("plain"), r.site("spa")
			unit := store.SiteUnit(plain.ViewID)
			siteDir := r.fabs("sites/" + plain.ViewID)
			before := storetest.Take(t, siteDir, storetest.Options{})
			undo := c.set(r, plain)
			waitUntil(t, 30*time.Second, "the unit failing", func() bool { return failingCause(r.f, unit) != "" })
			if r.f.Serves(plain.ViewID) || !r.f.Serves(other.ViewID) {
				t.Fatalf("serves the failing site: %v, another: %v", r.f.Serves(plain.ViewID), r.f.Serves(other.ViewID))
			}
			// Tried again (and failing again) without a second ERROR.
			waitUntil(t, 30*time.Second, "a retry", r.more(of(ManifestPath, unit), 2))
			if err := r.reconcile(r.f, time.Minute); err != nil {
				t.Fatalf("the run did not settle: %v", err)
			}
			if p := r.f.Progress(); !p.Reconciled || p.ReconcileClean || failingCause(r.f, unit) == "" {
				t.Fatalf("after the run: %+v", p)
			}
			if n := entered(r, unit); n != 1 {
				t.Errorf("the failure was logged at ERROR %d times:\n%s", n, r.flogs.String())
			}
			if d := storetest.Diff(before, storetest.Take(t, siteDir, storetest.Options{})); len(d) > 0 {
				t.Fatalf("the failing unit changed the site:\n%s", strings.Join(d, "\n"))
			}
			undo()
			r.j.Mark(unit, true)
			r.flushHead()
			waitUntil(t, 30*time.Second, "the unit applied", func() bool {
				return r.f.Serves(plain.ViewID) && !slices.ContainsFunc(r.f.Progress().Pending, func(p PendingUnit) bool { return p.Unit == unit })
			})
			r.mustReconcile(r.f)
			if p := r.settle(r.f, "after the cause went"); !p.Reconciled || !p.ReconcileClean || len(p.Pending) != 0 {
				t.Fatalf("after the cause went: %+v", p)
			}
			r.requireEqual()
		})
	}
}

// A container site's meta phase reads the site route alone, never
// the unit's manifest: with every manifest of the site refused, a domain
// added on the writer still reaches the follower's meta at once, while the
// files keep failing and the site is not served from this copy.
func TestContainerMetaPhaseNeedsNoManifest(t *testing.T) {
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
	r.runSynced()
	c := r.site("container")
	unit := store.SiteUnit(c.ViewID)
	r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		if req.URL.Path == ManifestPath && req.URL.Query().Get("unit") == unit {
			return synthetic(500, CodeWalkFailed), nil
		}
		return real()
	})
	const d = "meta-only.example.test"
	mustDo(t, r.root.Store.AddDomain(c, d))
	r.flushHead()
	// The writer's exact meta, which only an exact meta phase writes (a
	// tighten writes the strictest at this node's clock), and the unit left
	// with its files only.
	meta := "sites/" + c.ViewID + "/meta.json"
	waitUntil(t, 10*time.Second, "the writer's meta on the follower by the meta phase", func() bool {
		w, err1 := os.ReadFile(r.wabs(meta))
		f, err2 := os.ReadFile(r.fabs(meta))
		filesOnly := slices.ContainsFunc(r.f.Progress().Pending, func(p PendingUnit) bool { return p.Unit == unit && p.ContainerFiles })
		return err1 == nil && err2 == nil && bytes.Equal(w, f) && filesOnly
	})
	if m, ok := r.fmeta(c.ViewID); !ok || !slices.Contains(m.CustomDomains, d) {
		t.Fatalf("the follower's meta: %+v", m)
	}
	waitUntil(t, 30*time.Second, "the files failing", func() bool { return failingCause(r.f, unit) != "" })
	if r.f.Serves(c.ViewID) {
		t.Error("the container site is served while its unit keeps failing")
	}
	r.caller.setHook(nil)
	r.j.Mark(unit, true)
	r.waitApplied("the container site once its manifest answers")
	if !r.f.Serves(c.ViewID) {
		t.Error("the container site is not served once applied")
	}
}

// Site/<id>/stats and site/<id>/git cost promotability only: a stats
// unit that keeps failing leaves the site served.
func TestPersistentStatsFailureKeepsTheSite(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
	r.runSynced()
	plain := r.site("plain")
	stats := store.SiteStatsUnit(plain.ViewID)
	r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		if req.URL.Path == ManifestPath && req.URL.Query().Get("unit") == stats {
			return synthetic(500, CodeWalkFailed), nil
		}
		return real()
	})
	r.j.Mark(stats, false)
	r.flushHead()
	waitUntil(t, 30*time.Second, "the stats unit failing", func() bool { return failingCause(r.f, stats) != "" })
	if !r.f.Serves(plain.ViewID) {
		t.Fatal("a failing stats unit stopped the site")
	}
	r.caller.setHook(nil)
	r.j.Mark(stats, false)
	r.flushHead()
	waitUntil(t, 30*time.Second, "the stats unit applied", func() bool { return len(r.f.Progress().Pending) == 0 })
}

// Network errors, timeouts and the writer's other 5xx are transient:
// the unit is not failing, so it still counts against the serving lag, and
// the site stays served.
func TestTransientFailureIsNotPersistent(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
	r.runSynced()
	plain := r.site("plain")
	unit := store.SiteUnit(plain.ViewID)
	r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		if req.URL.Path == ManifestPath && req.URL.Query().Get("unit") == unit {
			return synthetic(503, CodeNotReady), nil
		}
		return real()
	})
	r.j.Mark(unit, true)
	r.flushHead()
	waitUntil(t, 30*time.Second, "a failed apply", r.more(of(ManifestPath, unit), 2))
	if c := failingCause(r.f, unit); c != "" || !r.f.Serves(plain.ViewID) {
		t.Fatalf("a transient failure is persistent: %q, serves %v", c, r.f.Serves(plain.ViewID))
	}
	r.caller.setHook(nil)
	r.waitApplied("after the transient failure")
}

// The follower tells its node when a round of the secret unit leaves
// its .secret other than the secret the process loaded, and only then:
// nothing before the process loaded one (the initial sync), and nothing
// for an unchanged secret or another unit.
func TestSecretChangeIsReported(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	w := watchSecret(r.f)
	r.sync() // the first copy of .secret, before the core read one
	if n := w.changed.Load(); n != 0 {
		t.Fatalf("the initial sync's copy of the secret was reported %d times", n)
	}
	w.load(t, r.fabs(".secret"))
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	mustDo(t, r.f.SyncUnits(ctx, store.UnitSecret))
	r.mustReconcile(r.f)
	if n := w.changed.Load(); n != 0 {
		t.Fatalf("an unchanged secret was reported: %d", n)
	}
	mustDo(t, os.WriteFile(r.wabs(".secret"), bytes.Repeat([]byte{7}, 32), 0o600))
	mustDo(t, r.f.SyncUnits(ctx, store.UnitSecret))
	if n := w.changed.Load(); n != 1 {
		t.Fatalf("a rotated secret was reported %d times, want 1", n)
	}
	r.requireEqual()
}

// Which failures are persistent.
func TestPersistentCause(t *testing.T) {
	for _, c := range []struct {
		err        error
		persistent bool
	}{
		{&wire.PeerError{Status: 500, Code: CodeWalkFailed}, true},
		{fmt.Errorf("fetch x: %w", &wire.PeerError{Status: 500, Code: CodeWalkFailed}), true},
		{&wire.PeerError{Status: 400, Code: CodeBadRequest}, true},
		{&wire.PeerError{Status: 400, Code: CodeBadUnit}, true},
		{errUnknownMeta, true},
		{fmt.Errorf("%w: x", errBadManifest), true},
		{errTooLargeAnswer, true},
		{fmt.Errorf("manifest: %w", fsx.ErrTooLarge), true},
		{fmt.Errorf("%w: x", errBadAnswer), true},
		{fmt.Errorf("%w: x", store.ErrApplyRefused), true},
		{fmt.Errorf("%w: x", errForeign), true},
		{&wire.PeerError{Status: 503, Code: CodeNotReady}, false},
		{&wire.PeerError{Status: 500, Code: CodeJournalFailed}, false},
		{&wire.PeerError{Status: 502, Code: "HTTP_502"}, false},
		{context.DeadlineExceeded, false},
		{context.Canceled, false},
		{fmt.Errorf("%w: %w", errBadManifest, context.Canceled), false},
		{io.ErrUnexpectedEOF, false},
		{errHold, false},
		{nil, false},
	} {
		if got := persistentCause(c.err) != ""; got != c.persistent {
			t.Errorf("persistentCause(%v) = %v, want %v", c.err, got, c.persistent)
		}
	}
}
