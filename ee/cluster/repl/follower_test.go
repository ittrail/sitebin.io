//go:build ee

package repl

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/internal/featured"
	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/ee/cluster/pki"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/ee/cluster/wire"
	"github.com/ittrail/sitebin.io/internal/analytics"
	"github.com/ittrail/sitebin.io/internal/auth"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/storetest"
)

// --- the rig -----------------------------------------------------------------

// testCaller sends a follower's requests to the writer's test server. A hook
// may answer a request itself (a synthetic failure), gate it, or wrap the real
// answer.
type testCaller struct {
	base   *url.URL
	client *http.Client

	mu    sync.Mutex
	hook  func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error)
	count map[string]int // requests by path
}

func (c *testCaller) DoWriter(req *http.Request) (*http.Response, error) {
	req.URL.Scheme, req.URL.Host = c.base.Scheme, c.base.Host
	req.Host = c.base.Host
	c.mu.Lock()
	c.count[req.URL.Path]++
	// also by unit, and by unit and file: see of
	if qv := req.URL.Query(); qv.Get("unit") != "" {
		c.count[of(req.URL.Path, qv.Get("unit"))]++
		if p := qv.Get("path"); p != "" {
			c.count[of(req.URL.Path, qv.Get("unit"), p)]++
		}
	}
	hook := c.hook
	c.mu.Unlock()
	real := func() (*http.Response, error) { return c.client.Do(req) }
	if hook != nil {
		return hook(req, real)
	}
	return real()
}

// of is the key of a route's requests for one unit (and one file of it), for
// calls and more.
func of(path string, keys ...string) string {
	return strings.Join(append([]string{path}, keys...), " ")
}

func (c *testCaller) setHook(h func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error)) {
	c.mu.Lock()
	c.hook = h
	c.mu.Unlock()
}

func (c *testCaller) calls(path string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.count[path]
}

// synthetic answers a request as the writer's error shape would.
func synthetic(status int, code string) *http.Response {
	body := fmt.Sprintf(`{"error":%q,"message":"test"}`, code)
	return &http.Response{
		StatusCode: status, Status: http.StatusText(status), Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{"Content-Type": {"application/json"}},
		Body:   io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)),
	}
}

// tickClock is a clock that stands still apart from a nanosecond per reading,
// so a cache keyed to it still sees time pass.
type tickClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *tickClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(time.Nanosecond)
	return c.t
}

func (c *tickClock) Set(t time.Time) {
	c.mu.Lock()
	c.t = t
	c.mu.Unlock()
}

type frigOpts struct {
	journal   journal.Options
	wNow      func() time.Time
	fNow      func() time.Time
	reconcile time.Duration
	wEpoch    uint64        // the writer journal's epoch; 1 when zero
	digestTTL time.Duration // the writer's digest cache; a nanosecond (a fresh walk per request) when zero
	folders   *folderRig    // what the follower leaves out of a site's files; nothing when nil
	// recheckPause is the follower's: none when zero, so that a test may ask
	// again at once; below zero its default.
	recheckPause time.Duration
}

// frig is a featured writer, its journal and routes behind a test server, and
// a follower whose root starts with only the writer's cluster id and CA
// certificate.
type frig struct {
	t      *testing.T
	o      frigOpts
	wdir   string
	root   *featured.Root
	j      *journal.Journal
	w      *Writer
	srv    *httptest.Server
	h      atomic.Pointer[http.Handler]
	wlogs  *syncBuffer
	chunk  atomic.Pointer[func(unit, path string, sent int64)]
	fdir   string
	flogs  *syncBuffer
	caller *testCaller
	f      *Follower
	// between is the follower's Between, swappable while it runs.
	between atomic.Pointer[func(unit, step string) error]
	id, fp  string
	fEpoch  atomic.Uint64 // the follower's Epoch()
	// start is the follower's EpochStart, swappable while it runs; nil
	// answers no epoch (setStart, handover_test.go).
	start atomic.Pointer[func(uint64) (journal.Position, bool)]
}

func newFrig(t *testing.T, o frigOpts) *frig {
	t.Helper()
	r := &frig{t: t, o: o, wdir: t.TempDir(), fdir: t.TempDir(), wlogs: &syncBuffer{}, flogs: &syncBuffer{}}
	jo := o.journal
	if jo.FlushEvery == 0 {
		jo.FlushEvery = 10 * time.Millisecond
	}
	if jo.CoalesceSlow == 0 {
		jo.CoalesceSlow = 30 * time.Millisecond
	}
	jo.Logger = slog.New(slog.NewTextHandler(r.wlogs, nil))
	r.o.journal = jo
	if r.o.wEpoch == 0 {
		r.o.wEpoch = 1
	}
	r.fEpoch.Store(r.o.wEpoch)
	j, err := journal.Open(filepath.Join(r.wdir, filepath.FromSlash(units.JournalDir)), r.o.wEpoch, jo)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.j.Close() })
	r.j = j
	r.root = featured.Build(t, r.wdir, featured.Options{Observe: j.Mark})
	// Everything the fixture marked is in the journal before a test begins. On
	// a loaded host the rest came after the first reconciliation, and what
	// the journal names is no difference that the next one finds.
	if err := j.Flush(); err != nil {
		t.Fatal(err)
	}
	r.startWriter()
	r.srv = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		(*r.h.Load()).ServeHTTP(rw, req)
	}))
	t.Cleanup(r.srv.Close)

	// The follower holds the writer's cluster id and CA certificate, as a
	// joined node does.
	for _, rel := range []string{"cluster/id", "cluster/ca/ca.crt"} {
		b, err := os.ReadFile(r.wabs(rel))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(r.fabs(rel)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(r.fabs(rel), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	idb, _ := os.ReadFile(r.wabs("cluster/id"))
	r.id = strings.TrimSpace(string(idb))
	crt, _ := os.ReadFile(r.wabs("cluster/ca/ca.crt"))
	cert, err := pki.ParseCert(crt)
	if err != nil {
		t.Fatal(err)
	}
	r.fp = pki.Fingerprint(cert)
	base, _ := url.Parse(r.srv.URL)
	r.caller = &testCaller{base: base, client: &http.Client{}, count: map[string]int{}}
	r.f = r.newFollower()
	return r
}

// startWriter makes a Writer over the current journal and serves it.
func (r *frig) startWriter() {
	t := r.t
	w, err := NewWriter(WriterOptions{
		DataDir:   r.wdir,
		Journal:   r.j,
		Now:       r.o.wNow,
		Logger:    slog.New(slog.NewTextHandler(r.wlogs, nil)),
		DigestTTL: cmp.Or(r.o.digestTTL, time.Nanosecond),
		OnChunk: func(unit, path string, sent int64) {
			if fn := r.chunk.Load(); fn != nil {
				(*fn)(unit, path, sent)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	w.Attach(NewLocks(r.root.Store.ReadUnit, r.root.Accounts.WithLock, r.root.Owner.WithLock))
	mux := http.NewServeMux()
	w.Register(mux.Handle)
	var h http.Handler = mux
	r.h.Store(&h)
	r.w = w
}

func (r *frig) newFollower() *Follower {
	r.t.Helper()
	fo := FollowerOptions{
		DataDir: r.fdir,
		Deny:    units.NodeLocal(),
		Epoch:   r.fEpoch.Load,
		EpochStart: func(epoch uint64) (journal.Position, bool) {
			if fn := r.start.Load(); fn != nil {
				return (*fn)(epoch)
			}
			return journal.Position{}, false
		},
		Caller:        r.caller,
		ClusterID:     r.id,
		CAFingerprint: r.fp,
		Reconcile:     r.o.reconcile,
		Now:           r.o.fNow,
		Logger:        slog.New(slog.NewTextHandler(r.flogs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Between: func(unit, step string) error {
			if fn := r.between.Load(); fn != nil {
				return (*fn)(unit, step)
			}
			return nil
		},
	}
	if r.o.folders != nil {
		fo.ExcludeFolders, fo.SiteApplied = r.o.folders.exclude, r.o.folders.applied
	}
	f, err := NewFollower(fo)
	if err != nil {
		r.t.Fatal(err)
	}
	if r.o.recheckPause >= 0 {
		f.recheckPause = r.o.recheckPause
	}
	r.t.Cleanup(func() { f.Close() })
	return f
}

func (r *frig) setBetween(fn func(unit, step string) error) {
	if fn == nil {
		r.between.Store(nil)
		return
	}
	r.between.Store(&fn)
}

func (r *frig) setChunk(fn func(unit, path string, sent int64)) {
	if fn == nil {
		r.chunk.Store(nil)
		return
	}
	r.chunk.Store(&fn)
}

func (r *frig) wabs(rel string) string { return filepath.Join(r.wdir, filepath.FromSlash(rel)) }
func (r *frig) fabs(rel string) string { return filepath.Join(r.fdir, filepath.FromSlash(rel)) }

// snap records a folder as replication compares it. A structural folder
// (sites/, analytics/, cluster/, ...) is no unit's: its mode is the local
// writer's, so it is left out of the comparison of modes.
func snap(t *testing.T, dir string) storetest.Snapshot {
	t.Helper()
	s := storetest.Take(t, dir, featured.SnapshotOptions())
	for p, n := range s {
		if _, class, err := units.Of(p, n.Type == "dir"); err == nil && class == units.Structural {
			n.Mode = 0
			s[p] = n
		}
	}
	return s
}

func (r *frig) diff() []string {
	r.t.Helper()
	return storetest.Diff(snap(r.t, r.wdir), snap(r.t, r.fdir))
}

func (r *frig) requireEqual() {
	r.t.Helper()
	if d := r.diff(); len(d) > 0 {
		r.t.Fatalf("the follower differs from the writer:\n%s", strings.Join(d, "\n"))
	}
}

// waitUntil polls cond for up to d.
func waitUntil(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting: %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// waitEqual waits until the trees are equal.
func (r *frig) waitEqual(d time.Duration) {
	r.t.Helper()
	var last []string
	deadline := time.Now().Add(d)
	for {
		if last = r.diff(); len(last) == 0 {
			return
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("the follower never caught up:\n%s\nprogress: %+v", strings.Join(last, "\n"), r.f.Progress())
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// flushHead makes every mark durable and returns the writer's head.
func (r *frig) flushHead() uint64 {
	r.t.Helper()
	if err := r.j.Flush(); err != nil {
		r.t.Fatal(err)
	}
	h, err := r.j.Head()
	if err != nil {
		r.t.Fatal(err)
	}
	return h.Seq
}

// run starts f.Run and returns its stop, which waits for Run to return.
func (r *frig) run(f *Follower) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.Run(ctx) }()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(20 * time.Second):
				r.t.Error("Run did not return after its context ended")
			}
		})
	}
	r.t.Cleanup(stop)
	return stop
}

// reconcile runs ReconcileNow with a deadline.
func (r *frig) reconcile(f *Follower, d time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	return f.ReconcileNow(ctx)
}

// more reports, from now on, whether the follower has made at least n more
// requests of key: a route, or of(route, unit[, file]) for one unit's (other
// units the journal named may be applied in the same run).
func (r *frig) more(key string, n int) func() bool {
	base := r.caller.calls(key)
	return func() bool { return r.caller.calls(key) >= base+n }
}

// untilReached runs call, a case that must not succeed, under a long
// deadline until reached says the follower got to the step under test; then
// it ends call and returns its error. A negative test so never passes
// because a short window ran out before the follower got there, however
// loaded the host is.
func untilReached(t *testing.T, what string, call func(ctx context.Context) error, reached func() bool) error {
	t.Helper()
	return untilReachedWithin(t, time.Minute, what, call, reached)
}

// untilReachedWithin is untilReached with its deadline d.
func untilReachedWithin(t *testing.T, d time.Duration, what string, call func(ctx context.Context) error, reached func() bool) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	errc := make(chan error, 1)
	go func() { errc <- call(ctx) }()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-errc:
			if !reached() {
				t.Fatalf("%s: ended (%v) before the step under test was reached", what, err)
			}
			return err
		case <-tick.C:
			if reached() {
				cancel()
				return <-errc
			}
		}
	}
}

func (r *frig) mustReconcile(f *Follower) {
	r.t.Helper()
	if err := r.reconcile(f, 60*time.Second); err != nil {
		r.t.Fatalf("ReconcileNow: %v\nlogs:\n%s", err, r.flogs.String())
	}
}

// sync brings the follower level with the writer, by ReconcileNow.
func (r *frig) sync() {
	r.t.Helper()
	r.mustReconcile(r.f)
	r.requireEqual()
}

// settleWait bounds settle, as long as mustReconcile gives a run.
const settleWait = 60 * time.Second

// settle waits, bounded, until f has nothing pending, and returns where it
// then stands. ReconcileNow returns once every unit its run queued is
// applied, but a container site's files may still follow: a record of a
// container site this node already holds settles the run at the site's meta
// phase and leaves its files pending. featured.Build's own record of it is
// one, when a loaded host flushes it to the journal only after the run
// before had read the journal.
// Without Run nothing else applies them, so settle drives the pending units
// inline, as ReconcileNow does, beside Run's workers when they run.
//
// Called right after ReconcileNow on a follower whose Run is not running,
// it first requires that a container site's files are all that is left:
// anything else pending is a run that returned before it applied what it
// queued.
func (r *frig) settle(f *Follower, what string) Progress {
	r.t.Helper()
	p := f.Progress()
	if !f.running.Load() {
		for _, u := range p.Pending {
			if !u.ContainerFiles {
				r.t.Fatalf("%s: %s is pending right after ReconcileNow, which leaves at most a container site's files: %+v", what, u.Unit, p)
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), settleWait)
	defer cancel()
	for len(p.Pending) > 0 {
		if ctx.Err() != nil {
			r.t.Fatalf("%s: still pending after %v: %+v\nlogs:\n%s", what, settleWait, p, r.flogs.String())
		}
		worked := false
		for _, u := range p.Pending {
			worked = f.attempt(ctx, u.Unit) || worked
		}
		if !worked {
			time.Sleep(20 * time.Millisecond)
		}
		p = f.Progress()
	}
	return p
}

// runSynced starts Run and waits for the first reconciliation, each wait
// bounded at loadedWait: the package's tests run in parallel, and on a
// loaded host a first reconciliation took longer than 30 s. Each wait
// returns once its event happened, so a passing run is no slower.
func (r *frig) runSynced() (stop func()) {
	r.t.Helper()
	return r.runSyncedWithin(loadedWait)
}

// runSyncedWithin is runSynced with each wait bounded at d.
func (r *frig) runSyncedWithin(d time.Duration) (stop func()) {
	r.t.Helper()
	stop = r.run(r.f)
	waitUntil(r.t, d, "the first reconciliation", func() bool { return r.f.Progress().Reconciled })
	r.waitEqual(d)
	return stop
}

// loadedWait bounds each wait for an event that a loaded host delayed
// past its first bound: the first reconciliation (runSynced), and the two
// tests a loaded host tripped at about 55 s. Each waits for its event, and
// only a stall of minutes fails it.
const loadedWait = 3 * time.Minute

// waitApplied waits until the follower applied everything up to the
// writer's head and the trees are equal.
func (r *frig) waitApplied(what string) {
	r.t.Helper()
	head := r.flushHead()
	deadline := time.Now().Add(30 * time.Second)
	for {
		p := r.f.Progress()
		if p.Applied.Seq >= head {
			if d := r.diff(); len(d) == 0 {
				return
			} else if time.Now().After(deadline) {
				r.t.Fatalf("%s: applied %d >= head %d, but:\n%s", what, p.Applied.Seq, head, strings.Join(d, "\n"))
			}
		} else if time.Now().After(deadline) {
			r.t.Fatalf("%s: applied %d < head %d; pending %+v", what, p.Applied.Seq, head, p.Pending)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (r *frig) site(role string) *store.Site { return r.root.Sites[role] }

// fmeta reads the follower's meta of a site; ok is false when there is none
// that parses.
func (r *frig) fmeta(id string) (store.Meta, bool) {
	b, err := os.ReadFile(r.fabs("sites/" + id + "/meta.json"))
	if err != nil {
		return store.Meta{}, false
	}
	m, err := store.DecodeMeta(b)
	return m, err == nil
}

func fexists(p string) bool { _, err := os.Lstat(p); return err == nil }

func randBytes(seed byte, n int) []byte {
	var s [32]byte
	s[0] = seed
	b := make([]byte, n)
	rand.NewChaCha8(s).Read(b)
	return b
}

func mustDo(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// --- catching up and the journal --------------------------------------------------

func TestFollowerCatchesUpFromEmpty(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	r.mustReconcile(r.f)
	r.requireEqual()
	// Every difference the run found is applied, so it is clean.
	if p := r.f.Progress(); !p.Reconciled || !p.ReconcileClean || p.LastReconcile.IsZero() {
		t.Fatalf("after the first reconciliation: %+v", p)
	}
	// A second one finds nothing left to apply.
	r.mustReconcile(r.f)
	if p := r.settle(r.f, "the second reconciliation"); !p.Reconciled || !p.ReconcileClean || len(p.Pending) != 0 {
		t.Fatalf("after the second reconciliation: %+v", p)
	}
	if strings.Contains(r.flogs.String(), "level=ERROR") {
		t.Errorf("errors while catching up:\n%s", r.flogs.String())
	}
	// Nothing of the follower's own is outside cluster/node.
	if _, err := os.Stat(r.fabs(units.StagingDir)); err == nil {
		ents, _ := os.ReadDir(r.fabs(units.StagingDir))
		if len(ents) != 0 {
			t.Errorf("staging left behind: %v", ents)
		}
	}
}

func TestJournalCarriesEachChange(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
	r.runSynced()
	st, acc := r.root.Store, r.root.Accounts
	var s *store.Site
	salts := analytics.NewSalts(r.wdir)
	salts.OnChange(func() { r.j.Mark(store.UnitSalts, true) })
	steps := []struct {
		name string
		do   func() error
	}{
		{"site creation", func() (err error) { s, _, err = st.Create(); return err }},
		{"upload", func() error {
			return st.SaveFile(s, "index.html", strings.NewReader("<!doctype html><title>new</title>"))
		}},
		{"replace upload", func() error {
			rp, err := st.BeginReplace(s)
			if err != nil {
				return err
			}
			if err := rp.SaveFile("index.html", strings.NewReader("<!doctype html><title>replaced</title>")); err != nil {
				return err
			}
			if err := rp.SaveFile("page.html", strings.NewReader("<p>page</p>")); err != nil {
				return err
			}
			return rp.Commit()
		}},
		{"rename", func() error { return st.RenameChecked(s, "page.html", "renamed.html", false) }},
		{"file delete", func() error { return st.DeleteFile(s, "renamed.html") }},
		{"domain add", func() error { return st.AddDomain(s, "carry.example.test") }},
		{"domain remove", func() error { return st.RemoveDomain(s, "carry.example.test") }},
		{"path domain add", func() error { return st.AddDomain(s, "paths.example.test/docs") }},
		{"redirect", func() error {
			if err := st.AddDomain(s, "a.example.test"); err != nil {
				return err
			}
			if err := st.AddDomain(s, "b.example.test"); err != nil {
				return err
			}
			return st.SetDomainRedirect(s, "b.example.test", "a.example.test", 301)
		}},
		{"lock", func() error {
			_, err := st.SetLock(s, &store.SiteLock{At: time.Now().UTC(), By: store.LockByAdmin, Reason: "test"})
			return err
		}},
		{"unlock", func() error { _, err := st.SetLock(s, nil); return err }},
		{"password on", func() error {
			return st.Update(s, func(m *store.Meta) error {
				m.ViewPasswordProtected, m.ViewPasswordHash = true, auth.HashPassword("pw-test")
				return nil
			})
		}},
		{"password off", func() error {
			return st.Update(s, func(m *store.Meta) error {
				m.ViewPasswordProtected, m.ViewPasswordHash = false, ""
				return nil
			})
		}},
		{"site delete", func() error { return st.Delete(s) }},
		{"account create and delete", func() error {
			a, err := acc.CreateLocal("carol@example.test", "hash-not-real", "free")
			if err != nil {
				return err
			}
			if err := r.waitStep("account create"); err != nil {
				return err
			}
			return acc.Delete(a, func(string) error { return nil })
		}},
		{"git", func() error {
			g := r.site("git")
			end, err := st.BeginGitWrite(g, nil)
			if err != nil {
				return err
			}
			defer end()
			return os.WriteFile(filepath.Join(g.Dir(), "git", "refs", "heads", "next"), []byte(strings.Repeat("d", 40)+"\n"), 0o644)
		}},
		{"view", func() error { st.RecordView(r.site("plain")); return nil }},
		{"salt", func() error { _, err := salts.For(time.Now().UTC().AddDate(0, 0, 1).Format("2006-01-02")); return err }},
	}
	for _, step := range steps {
		if err := step.do(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		r.waitApplied(step.name)
	}
	if n := r.caller.calls(DigestsPath); n != 1 {
		t.Errorf("the journal alone was to carry the changes, but the digests were asked %d times", n)
	}
}

// waitStep is waitApplied as an error, for a step of several changes.
func (r *frig) waitStep(what string) error {
	head := r.flushHead()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if r.f.Progress().Applied.Seq >= head && len(r.diff()) == 0 {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return fmt.Errorf("%s: the follower did not catch up: %v", what, r.diff())
}

// A reconciliation is done only once everything the journal named up to its
// head is applied too, even a unit whose digest does not differ: then
// Applied is at least the head.
func TestReconcileAppliesWhatTheJournalNamed(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	r.sync()
	r.j.Mark(store.UnitReports, true) // a record, and no difference
	head := r.flushHead()
	r.mustReconcile(r.f)
	p := r.settle(r.f, "the record applied")
	if len(p.Pending) != 0 || p.Applied.Seq < head || !p.ReconcileClean {
		t.Fatalf("head %d: %+v", head, p)
	}
}

// ReconcileNow may return before a container site's files are applied: a
// record of a container site this node already holds settles the run at the
// site's meta phase (featured.Build's own record, flushed late under an image
// build's load, once failed TestBackslashNameReplicates that way). Only those
// files are left, and they follow: settle, which every test that wants
// nothing pending after a run waits with, applies them.
func TestContainerFilesFollowReconcileNow(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	r.sync()
	r.j.Mark(store.SiteUnit(r.site("container").ViewID), true)
	r.flushHead()
	r.sync()
	if p := r.settle(r.f, "the container site's files"); !p.Reconciled || !p.ReconcileClean || len(p.Pending) != 0 {
		t.Fatalf("progress: %+v", p)
	}
	r.requireEqual()
}

func TestReconcileRepairsMissedChanges(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	r.sync()
	plain := r.site("plain")
	// written on the writer's disk, with no store and no mark
	mustDo(t, os.WriteFile(filepath.Join(plain.FilesDir(), "missed.txt"), []byte("no hook saw this"), 0o644))
	mustDo(t, os.Remove(filepath.Join(plain.FilesDir(), "a", "b", "c.txt")))
	r.mustReconcile(r.f)
	r.requireEqual()
}

// gap holds the follower's journal requests while change runs on the writer
// and the writer's journal moves past the follower and prunes what it would
// read (the rig needs SegmentBytes 512, MaxBytes 2048). The returned release
// lets the held poll go on: it gets a 410.
func (r *frig) gap(change func()) (release func()) {
	r.t.Helper()
	return r.gapWithin(10*time.Second, change)
}

// gapWithin is gap with its wait for the held poll bounded at d.
func (r *frig) gapWithin(d time.Duration, change func()) (release func()) {
	t := r.t
	t.Helper()
	gate := make(chan struct{})
	var held atomic.Int32
	r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		if req.URL.Path == JournalPath {
			held.Add(1)
			<-gate
		}
		return real()
	})
	// A record ends the poll that is parked now; the next one is held.
	r.j.Mark(store.UnitReports, true)
	r.flushHead()
	waitUntil(t, d, "a held poll", func() bool { return held.Load() > 0 })
	change()
	for i := range 300 {
		r.j.Mark(fmt.Sprintf("index/edit-index/k%04d", i), true)
		if i%10 == 0 {
			r.flushHead()
		}
	}
	r.flushHead()
	return func() {
		close(gate)
		r.caller.setHook(nil)
	}
}

// Every wait for an event here is bounded at loadedWait.
func Test410LeadsToFullReconcile(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour, journal: journal.Options{SegmentBytes: 512, MaxBytes: 2048}})
	r.runSyncedWithin(loadedWait)
	plain := r.site("plain")
	release := r.gapWithin(loadedWait, func() {
		mustDo(t, os.WriteFile(filepath.Join(plain.FilesDir(), "missed.txt"), []byte("only a reconciliation brings this"), 0o644))
	})
	var sawFalse atomic.Bool
	r.setBetween(func(unit, step string) error {
		if p := r.f.Progress(); !p.Reconciled {
			sawFalse.Store(true)
			if !p.KnownTo.IsZero() {
				t.Errorf("KnownTo %v after a gap in a running writer's journal", p.KnownTo)
			}
		}
		return nil
	})
	release()
	waitUntil(t, loadedWait, "a reconciliation after the 410", func() bool {
		p := r.f.Progress()
		return sawFalse.Load() && p.Reconciled && len(r.diff()) == 0
	})
	// The reconciliation went on from the head the 410 carried.
	head := r.flushHead()
	waitUntil(t, loadedWait, "applied at the head", func() bool { return r.f.Progress().Applied.Seq >= head })
}

// A reset drops the journal's records up to H, so its reconciliation
// must never trust digests walked before H. With the writer's digest cache
// at a real minute, a lock made in the gap is still found.
func TestStaleDigestsNeverCoverAReset(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour, digestTTL: time.Minute,
		journal: journal.Options{SegmentBytes: 512, MaxBytes: 2048}})
	r.runSynced() // its start reconciliation fills the writer's digest cache
	plain := r.site("plain")
	release := r.gap(func() {
		_, err := r.root.Store.SetLock(plain, &store.SiteLock{At: time.Now().UTC(), By: store.LockByAdmin, Reason: "in the gap"})
		mustDo(t, err)
	})
	release()
	waitUntil(t, 30*time.Second, "the lock on the follower", func() bool {
		m, ok := r.fmeta(plain.ViewID)
		return ok && m.Locked != nil
	})
	waitUntil(t, 30*time.Second, "a reconciliation after the 410", func() bool {
		return r.f.Progress().Reconciled && len(r.diff()) == 0
	})
}

func TestWriterRestartMakesFollowerReconcile(t *testing.T) {
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
	r.runSynced()
	firstBoot := r.f.Progress().WriterBoot
	if firstBoot != r.j.Boot() {
		t.Fatalf("writer boot %q, journal boot %q", firstBoot, r.j.Boot())
	}
	// A change the old journal never recorded, as a crash before the flush
	// would lose it.
	plain := r.site("plain")
	mustDo(t, os.WriteFile(filepath.Join(plain.FilesDir(), "lost-mark.txt"), []byte("marked, never flushed"), 0o644))

	// While it compares, the copy counts as known up to the last answer of
	// the writer that ended, never up to one of the new writer.
	if p := r.f.Progress(); !p.KnownTo.IsZero() {
		t.Errorf("a reconciled follower reports KnownTo %v", p.KnownTo)
	}
	var sawFalse atomic.Bool
	var started atomic.Pointer[time.Time]
	r.setBetween(func(unit, step string) error {
		if p := r.f.Progress(); !p.Reconciled {
			sawFalse.Store(true)
			if at := started.Load(); p.KnownTo.IsZero() || at == nil || p.KnownTo.After(*at) {
				t.Errorf("KnownTo %v while it compares with a writer started at %v", p.KnownTo, at)
			}
		}
		return nil
	})
	// The writer starts again: same journal folder, a new boot.
	mustDo(t, r.j.Close())
	now := time.Now()
	started.Store(&now)
	j2, err := journal.Open(filepath.Join(r.wdir, filepath.FromSlash(units.JournalDir)), r.o.wEpoch, r.o.journal)
	mustDo(t, err)
	r.j = j2
	r.root.Store.OnUnitChanged(j2.Mark)
	r.startWriter()

	// Within a few seconds: the first poll after the old journal closed does
	// not wait for news.
	waitUntil(t, 10*time.Second, "a reconciliation after the restart", func() bool {
		p := r.f.Progress()
		return p.WriterBoot == j2.Boot() && sawFalse.Load() && p.Reconciled && len(r.diff()) == 0
	})
}

func TestKilledApplyResumes(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	plain := r.site("plain")
	unit := store.SiteUnit(plain.ViewID)
	// A bound a loaded host never reaches before the commit does (a from-empty
	// reconciliation under -race); the hook ends it there.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	var killed atomic.Bool
	r.setBetween(func(u, step string) error {
		if u == unit && step == "files" {
			killed.Store(true)
			cancel()
			return errors.New("killed at files")
		}
		return nil
	})
	if err := r.f.ReconcileNow(ctx); err == nil {
		t.Fatal("ReconcileNow succeeded through a killed commit")
	} else if !killed.Load() {
		t.Fatalf("ReconcileNow ended (%v) before the site's commit reached its files step", err)
	}
	if fexists(r.fabs("sites/" + plain.ViewID + "/meta.json")) {
		t.Fatal("the final meta landed in a commit killed at files")
	}
	mustDo(t, r.f.Close())

	// A new process on the same folder finishes the plan before anything else.
	r.setBetween(nil)
	f2 := r.newFollower()
	if !fexists(r.fabs("sites/"+plain.ViewID+"/meta.json")) || !fexists(r.fabs("sites/"+plain.ViewID+"/files/a/b/c.txt")) {
		t.Fatal("NewFollower did not resume the staged plan")
	}
	r.f = f2
	r.run(f2)
	waitUntil(t, 30*time.Second, "a settled follower", func() bool { return f2.Progress().Reconciled && len(r.diff()) == 0 })
}

// --- never destructive on an error -------------------------------------------------

func TestReplicationErrorsDeleteNothing(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	r.sync()
	plain := r.site("plain")
	// What a successful apply would change: a deletion, a new file, a changed
	// file.
	mustDo(t, os.Remove(filepath.Join(plain.FilesDir(), "notes.tmp")))
	mustDo(t, os.WriteFile(filepath.Join(plain.FilesDir(), "added.txt"), []byte("new"), 0o644))
	mustDo(t, os.WriteFile(filepath.Join(plain.FilesDir(), "a", "b", "c.txt"), bytes.Repeat([]byte("changed "), 4096), 0o644))
	before := snap(t, r.fdir)

	cases := map[string]func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error){
		"manifest 500": func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
			if req.URL.Path == ManifestPath {
				return synthetic(500, CodeWalkFailed), nil
			}
			return real()
		},
		"digests 500": func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
			if req.URL.Path == DigestsPath {
				return synthetic(500, CodeWalkFailed), nil
			}
			return real()
		},
		"cut mid-file": func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
			resp, err := real()
			if err == nil && (req.URL.Path == FilePath || req.URL.Path == DeltaPath) {
				resp.Body = &cutBody{rc: resp.Body, left: 1000}
			}
			return resp, err
		},
	}
	for name, hook := range cases {
		r.caller.setHook(hook)
		var reached func() bool
		switch name {
		case "manifest 500":
			// WALK_FAILED is persistent: the run settles with plain as
			// unknown, so it ends unclean rather than waiting for ever.
			if err := r.reconcile(r.f, time.Minute); err != nil {
				t.Errorf("%s: the run did not settle: %v", name, err)
			}
			if p := r.f.Progress(); p.ReconcileClean || failingCause(r.f, store.SiteUnit(plain.ViewID)) == "" {
				t.Errorf("%s: progress %+v", name, p)
			}
		case "digests 500":
			reached = r.more(DigestsPath, 1)
		case "cut mid-file":
			reached = r.more(of(FilePath, store.SiteUnit(plain.ViewID), "sites/"+plain.ViewID+"/files/a/b/c.txt"), 2) // c.txt cut, and asked again
		}
		if reached != nil {
			if err := untilReached(t, name, r.f.ReconcileNow, reached); err == nil {
				t.Errorf("%s: ReconcileNow succeeded", name)
			}
		}
		if d := storetest.Diff(before, snap(t, r.fdir)); len(d) > 0 {
			t.Errorf("%s changed the follower:\n%s", name, strings.Join(d, "\n"))
		}
	}
	r.caller.setHook(nil)
	r.mustReconcile(r.f)
	r.requireEqual()
}

// cutBody fails after left bytes, as a connection cut mid-file does.
type cutBody struct {
	rc   io.ReadCloser
	left int
}

func (c *cutBody) Read(p []byte) (int, error) {
	if c.left <= 0 {
		return 0, io.ErrUnexpectedEOF
	}
	if len(p) > c.left {
		p = p[:c.left]
	}
	n, err := c.rc.Read(p)
	c.left -= n
	return n, err
}

func (c *cutBody) Close() error { return c.rc.Close() }

func TestUnknownWriterMetaKeepsLocal(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	r.sync()
	plain := r.site("plain")
	unit := store.SiteUnit(plain.ViewID)
	metaPath := filepath.Join(plain.Dir(), "meta.json")
	good, err := os.ReadFile(metaPath)
	mustDo(t, err)
	mustDo(t, os.WriteFile(metaPath, []byte(`{"id":`), 0o644))
	mustDo(t, os.WriteFile(filepath.Join(plain.FilesDir(), "while-unknown.txt"), []byte("x"), 0o644))
	mustDo(t, os.Remove(filepath.Join(plain.FilesDir(), "notes.tmp")))
	siteDir := r.fabs("sites/" + plain.ViewID)
	before := storetest.Take(t, siteDir, storetest.Options{})

	// An unknown writer meta is persistent. The run settles with the
	// unit as unknown (unclean), the unit stays pending and failing, and
	// this node serves the site no more; nothing of it changed.
	if err := r.reconcile(r.f, time.Minute); err != nil {
		t.Fatalf("the run did not settle: %v", err)
	}
	if d := storetest.Diff(before, storetest.Take(t, siteDir, storetest.Options{})); len(d) > 0 {
		t.Fatalf("an unknown writer meta changed the follower's site:\n%s", strings.Join(d, "\n"))
	}
	if c := failingCause(r.f, unit); c == "" || r.f.Progress().ReconcileClean || r.f.Serves(plain.ViewID) {
		t.Fatalf("the unit is not failing (%q), or the run clean, or the site served: %+v", c, r.f.Progress())
	}
	if !strings.Contains(r.flogs.String(), "level=WARN") {
		t.Errorf("an unknown meta was not logged:\n%s", r.flogs.String())
	}

	mustDo(t, os.WriteFile(metaPath, good, 0o644))
	r.mustReconcile(r.f)
	r.requireEqual()
}

func TestGoneSiteRemovesMetaFirst(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	r.sync()
	spa := r.site("spa")
	unit := store.SiteUnit(spa.ViewID)
	var mu sync.Mutex
	var sawStrictWithFiles bool
	r.setBetween(func(u, step string) error {
		if u != unit || step != "strict" {
			return nil
		}
		meta := fexists(r.fabs("sites/" + spa.ViewID + "/meta.json"))
		files := fexists(r.fabs("sites/" + spa.ViewID + "/files/index.html"))
		if meta {
			t.Errorf("after strict the gone site still has its meta")
		}
		mu.Lock()
		sawStrictWithFiles = sawStrictWithFiles || (!meta && files)
		mu.Unlock()
		return nil
	})
	mustDo(t, r.root.Store.Delete(spa))
	r.mustReconcile(r.f)
	r.requireEqual()
	mu.Lock()
	defer mu.Unlock()
	if !sawStrictWithFiles {
		t.Fatal("no strict step saw the meta gone while the files were still there")
	}
	if fexists(r.fabs("sites/" + spa.ViewID)) {
		t.Fatal("the site folder is still there")
	}
}

func TestWriterWithoutSitesDeletesNothing(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	r.sync()
	before := snap(t, r.fdir)
	mustDo(t, os.Rename(r.wabs("sites"), r.wabs("sites-unmounted")))
	if err := untilReached(t, "reconcile", r.f.ReconcileNow, r.more(DigestsPath, 1)); err == nil {
		t.Fatal("ReconcileNow succeeded against a writer without sites/")
	}
	// A site's units on their own, too: two rounds of each refused (a site
	// round starts with its tighten's site read; a stats round with its
	// manifest).
	for _, role := range []string{"plain", "private"} {
		s := r.site(role)
		// (SyncUnits runs only the unit named, so a site read is that unit's.)
		stats := store.SiteStatsUnit(s.ViewID)
		for unit, key := range map[string]string{store.SiteUnit(s.ViewID): SitePath, stats: of(ManifestPath, stats)} {
			err := untilReached(t, unit, func(ctx context.Context) error { return r.f.SyncUnits(ctx, unit) }, r.more(key, 2))
			if err == nil {
				t.Fatalf("SyncUnits succeeded for %s without sites/", unit)
			}
		}
	}
	if d := storetest.Diff(before, snap(t, r.fdir)); len(d) > 0 {
		t.Fatalf("the follower changed:\n%s", strings.Join(d, "\n"))
	}
}

func TestExpiredSaltNotReapplied(t *testing.T) {
	t.Parallel()
	// The salts' dates are the writer's real today and yesterday.
	r0 := newFrig(t, frigOpts{})
	ents, err := os.ReadDir(r0.wabs(analytics.SaltsDir))
	mustDo(t, err)
	var dates []string
	for _, e := range ents {
		if !strings.HasPrefix(e.Name(), ".") {
			dates = append(dates, e.Name())
		}
	}
	slices.Sort(dates)
	if len(dates) < 2 {
		t.Fatalf("salts: %v", dates)
	}
	old := dates[0]
	day, err := time.Parse("2006-01-02", old)
	mustDo(t, err)
	wclock := &tickClock{t: day.Add(36 * time.Hour)} // old is yesterday: kept
	fclock := &tickClock{t: day.Add(60 * time.Hour)} // a day ahead: old is expired
	r := newFrig(t, frigOpts{wNow: wclock.Now, fNow: fclock.Now})
	ents, _ = os.ReadDir(r.wabs(analytics.SaltsDir))
	found := false
	for _, e := range ents {
		found = found || e.Name() == old
	}
	if !found {
		t.Skipf("the writer's salts changed date while the test set up (midnight UTC)")
	}
	saltRel := analytics.SaltsDir + "/" + old
	// No byte of an expired salt is fetched.
	var fetched atomic.Int64
	r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		if req.URL.Path == FilePath && req.URL.Query().Get("path") == saltRel {
			fetched.Add(1)
		}
		return real()
	})
	defer func() {
		if n := fetched.Load(); n != 0 {
			t.Errorf("the expired salt was fetched %d times", n)
		}
	}()
	var steps atomic.Int64
	r.setBetween(func(unit, step string) error {
		steps.Add(1)
		if fexists(r.fabs(saltRel)) {
			t.Errorf("the expired salt is in the follower's tree at %s/%s", unit, step)
		}
		return nil
	})
	for i := range 3 {
		r.mustReconcile(r.f)
		if fexists(r.fabs(saltRel)) {
			t.Fatalf("round %d wrote the expired salt", i)
		}
		if r.f.Progress().ReconcileClean {
			t.Fatalf("round %d is clean while the writer still lists the salt", i)
		}
	}
	if steps.Load() == 0 {
		t.Fatal("no commit ran: the probe proved nothing")
	}
	wclock.Set(day.Add(60 * time.Hour))
	r.mustReconcile(r.f)
	if p := r.f.Progress(); !p.ReconcileClean {
		t.Fatalf("with both clocks on the same day the reconciliation is not clean: %+v", p)
	}
}

func TestFollowerHandEditIsReplaced(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	r.sync()
	plain := r.site("plain")
	rel := "sites/" + plain.ViewID + "/files/a/b/c.txt"
	wbefore := snap(t, r.wdir)
	mustDo(t, os.WriteFile(r.fabs(rel), []byte("edited by hand on the wrong node"), 0o644))
	later := time.Now().Add(time.Hour)
	mustDo(t, os.Chtimes(r.fabs(rel), later, later))
	r.mustReconcile(r.f)
	r.requireEqual()
	if d := storetest.Diff(wbefore, snap(t, r.wdir)); len(d) > 0 {
		t.Fatalf("the hand edit travelled to the writer:\n%s", strings.Join(d, "\n"))
	}
}

// --- never looser ------------------------------------------------------------------

// A lock set while a site's apply is in flight reaches the follower by the
// fast lane's tighten, before that apply commits, and the apply's commit
// then keeps it. The apply is held in flight, its file's stream stopped
// after the first chunk, until the tightened meta is on the follower's
// disk: the tighten must land while the apply cannot have committed,
// however loaded the host is.
//
// The test looks at the follower's tree only from its commit hook, between
// two steps of a commit of the site: a read of meta.json polled from
// outside could meet a step's rename of it, which Windows refuses (the
// commit then fails and is tried again later, which is not the race under
// test).
func TestTightenBeatsInFlightApply(t *testing.T) {
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
	r.runSynced()
	spa := r.site("spa")
	unit := store.SiteUnit(spa.ViewID)
	big := "sites/" + spa.ViewID + "/files/big.bin"
	started, release := make(chan struct{}), make(chan struct{})
	var once, released sync.Once
	letGo := func() { released.Do(func() { close(release) }) }
	defer letGo()
	r.setChunk(func(unit, path string, sent int64) {
		if path == big {
			once.Do(func() { close(started) })
			<-release
		}
	})
	// What the commits of the site leave on disk, after each step: whether
	// the lock was there (landed), whether the slow file was (committed),
	// and every step that found the site unlocked once the lock had landed.
	var mu sync.Mutex
	var landed, committed bool
	var steps int
	var loose []string
	r.setBetween(func(u, step string) error {
		if u != unit {
			return nil
		}
		m, ok := r.fmeta(spa.ViewID)
		locked := ok && m.Locked != nil
		file := fexists(r.fabs(big))
		mu.Lock()
		defer mu.Unlock()
		if landed {
			steps++
			if !locked {
				loose = append(loose, fmt.Sprintf("%s (meta read %v)", step, ok))
			}
		}
		landed = landed || locked
		committed = committed || file
		if file && !landed {
			loose = append(loose, step+": the slow file before the lock")
		}
		return nil
	})
	seen := func(what *bool) func() bool {
		return func() bool {
			mu.Lock()
			defer mu.Unlock()
			return *what
		}
	}
	mustDo(t, r.root.Store.SaveFile(spa, "big.bin", bytes.NewReader(randBytes(7, 4<<20))))
	select {
	case <-started:
	case <-time.After(20 * time.Second):
		t.Fatal("the upload never streamed")
	}
	_, err := r.root.Store.SetLock(spa, &store.SiteLock{At: time.Now().UTC(), By: store.LockByAdmin, Reason: "while in flight"})
	mustDo(t, err)
	r.flushHead()
	waitUntil(t, 20*time.Second, "the tightened meta on the follower's disk while the apply is held in flight", seen(&landed))
	if seen(&committed)() {
		t.Fatal("the held apply committed its file before the lock landed")
	}
	letGo()
	waitUntil(t, 30*time.Second, "the slow commit", seen(&committed))
	r.setChunk(nil)
	r.waitApplied("the lock")
	r.setBetween(nil)
	mu.Lock()
	defer mu.Unlock()
	if steps == 0 || len(loose) > 0 {
		t.Fatalf("the slow commit loosened the site: %d steps checked after the lock landed; %q", steps, loose)
	}
	if m, ok := r.fmeta(spa.ViewID); !ok || m.Locked == nil {
		t.Fatal("the follower ended unlocked")
	}
}

// probe is a follower-side check run after every step of every commit.
type probe struct {
	mu     sync.Mutex
	checks map[string]func() error
	ran    map[string]int
	errs   []string
}

func (p *probe) set(name string, fn func() error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if fn == nil {
		delete(p.checks, name)
		return
	}
	p.checks[name] = fn
}

func (p *probe) run(unit, step string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for name, fn := range p.checks {
		p.ran[name]++
		if err := fn(); err != nil {
			p.errs = append(p.errs, fmt.Sprintf("%s at %s/%s: %v", name, unit, step, err))
		}
	}
	return nil
}

func TestSiteApplyNeverLooser(t *testing.T) {
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
	pr := &probe{checks: map[string]func() error{}, ran: map[string]int{}}
	r.setBetween(pr.run)
	r.runSynced()
	st := r.root.Store
	// sub runs a scenario with the rig failing the scenario, and reports
	// what its probe found when it ends, however it ends.
	sub := func(name string, fn func(t *testing.T)) {
		t.Run(name, func(t *testing.T) {
			parent := r.t
			r.t = t
			defer func() {
				r.t = parent
				pr.mu.Lock()
				defer pr.mu.Unlock()
				for _, e := range pr.errs {
					t.Error(e)
				}
				pr.errs = nil
				clear(pr.checks)
			}()
			fn(t)
		})
	}
	newSite := func(files ...string) *store.Site {
		s, _, err := st.Create()
		mustDo(r.t, err)
		for _, f := range files {
			mustDo(r.t, st.SaveFile(s, f, strings.NewReader("<!doctype html><title>"+f+"</title>")))
		}
		r.waitApplied("a new site")
		return s
	}
	// protected: the file is never there while the meta lets visitors in.
	protectedOrClosed := func(id, rel string) func() error {
		return func() error {
			if !fexists(r.fabs("sites/" + id + "/files/" + rel)) {
				return nil
			}
			m, ok := r.fmeta(id)
			if ok && !m.ViewPasswordProtected && m.Locked == nil {
				return fmt.Errorf("%s is there and the meta is open", rel)
			}
			return nil
		}
	}

	sub("password on with a private upload", func(t *testing.T) {
		s := newSite("index.html")
		pr.set("private", protectedOrClosed(s.ViewID, "private.html"))
		mustDo(t, st.Update(s, func(m *store.Meta) error {
			m.ViewPasswordProtected, m.ViewPasswordHash = true, auth.HashPassword("pw-1")
			return nil
		}))
		mustDo(t, st.SaveFile(s, "private.html", strings.NewReader("<p>private</p>")))
		r.waitApplied("password on")

		// password off with the private file deleted
		mustDo(t, st.DeleteFile(s, "private.html"))
		mustDo(t, st.Update(s, func(m *store.Meta) error {
			m.ViewPasswordProtected, m.ViewPasswordHash = false, ""
			return nil
		}))
		r.waitApplied("password off")
		pr.set("private", nil)
	})

	sub("a scanner lock arriving during the fetch", func(t *testing.T) {
		s := newSite("index.html")
		kit := "sites/" + s.ViewID + "/files/kit.html"
		var once sync.Once
		r.setChunk(func(unit, path string, sent int64) {
			if path == kit {
				once.Do(func() {
					if _, err := st.SetLock(s, &store.SiteLock{At: time.Now().UTC(), By: store.LockByScanner, Reason: "kit"}); err != nil {
						t.Errorf("lock: %v", err)
					}
				})
			}
		})
		defer r.setChunk(nil)
		pr.set("kit", func() error {
			if !fexists(r.fabs(kit)) {
				return nil
			}
			if m, ok := r.fmeta(s.ViewID); ok && m.Locked == nil {
				return errors.New("the kit is there and the site is not locked")
			}
			return nil
		})
		mustDo(t, st.SaveFile(s, "kit.html", bytes.NewReader(bytes.Repeat([]byte("<p>kit</p>"), 20000))))
		r.waitApplied("the kit")
		if m, ok := r.fmeta(s.ViewID); !ok || m.Locked == nil {
			t.Fatal("the follower ended unlocked")
		}
		pr.set("kit", nil)
	})

	sub("untrust with a new page", func(t *testing.T) {
		s := newSite("index.html")
		mustDo(t, st.SetTrusted(s, true))
		r.waitApplied("trusted")
		page := "sites/" + s.ViewID + "/files/new.html"
		pr.set("untrust", func() error {
			if fexists(r.fabs(page)) && fexists(r.fabs("sites/"+s.ViewID+"/files/"+store.TrustedMarker)) {
				return errors.New("the new page is there with the trust marker")
			}
			return nil
		})
		mustDo(t, st.SetTrusted(s, false))
		mustDo(t, st.SaveFile(s, "new.html", strings.NewReader("<p>new</p>")))
		r.waitApplied("untrusted")
		pr.set("untrust", nil)
	})

	sub("a domain removed", func(t *testing.T) {
		s := newSite("index.html")
		const d = "gone.example.test"
		mustDo(t, st.AddDomain(s, d))
		r.waitApplied("the domain")
		fst, err := store.NewFollower(r.fdir, "sitebin.example", 64<<20, 1000)
		mustDo(t, err)
		if got, err := fst.ByDomain(d); err != nil || got.ViewID != s.ViewID {
			t.Fatalf("the follower does not serve the domain before its removal: %v", err)
		}
		var gone atomic.Bool
		pr.set("domain", func() error {
			if _, err := fst.ByDomain(d); err == nil {
				if gone.Load() {
					return errors.New("the removed domain is served again")
				}
			} else {
				gone.Store(true)
			}
			return nil
		})
		mustDo(t, st.RemoveDomain(s, d))
		r.waitApplied("the removal")
		if _, err := fst.ByDomain(d); err == nil {
			t.Fatal("the follower still serves the removed domain")
		}
		pr.set("domain", nil)
	})

	pr.mu.Lock()
	defer pr.mu.Unlock()
	for _, name := range []string{"private", "kit", "untrust", "domain"} {
		if pr.ran[name] == 0 {
			t.Errorf("probe %s never ran", name)
		}
	}
}

func TestRefusesForeignClusterIDAndCA(t *testing.T) {
	t.Parallel()
	syncFails := func(t *testing.T, r *frig, unit string) {
		t.Helper()
		// Two rounds of the unit: the first fetched it and refused it.
		err := untilReached(t, unit, func(ctx context.Context) error { return r.f.SyncUnits(ctx, unit) }, r.more(of(ManifestPath, unit), 2))
		if err == nil {
			t.Fatalf("%s: a foreign unit was applied", unit)
		}
	}
	// foreign replaces a writer file with a stat of its own: a file of the
	// same size written in the same clock tick as the follower's copy would
	// otherwise look unchanged (no content hashes in manifests), and the
	// follower would check its own copy.
	foreign := func(t *testing.T, r *frig, rel string, b []byte) {
		t.Helper()
		mustDo(t, os.WriteFile(r.wabs(rel), b, 0o600))
		later := time.Now().Add(time.Hour)
		mustDo(t, os.Chtimes(r.wabs(rel), later, later))
	}
	t.Run("cluster id", func(t *testing.T) {
		r := newFrig(t, frigOpts{})
		before := snap(t, r.fdir)
		foreign(t, r, "cluster/id", []byte(ids.New()+"\n"))
		syncFails(t, r, units.NameClusterID)
		if d := storetest.Diff(before, snap(t, r.fdir)); len(d) > 0 {
			t.Fatalf("the follower changed:\n%s", strings.Join(d, "\n"))
		}
		if !strings.Contains(r.flogs.String(), "level=ERROR") {
			t.Errorf("not logged at ERROR:\n%s", r.flogs.String())
		}
	})
	t.Run("another CA", func(t *testing.T) {
		r := newFrig(t, frigOpts{})
		before := snap(t, r.fdir)
		ca, err := pki.NewCA(ids.New(), time.Now())
		mustDo(t, err)
		key, err := pki.EncodeKey(ca.Key)
		mustDo(t, err)
		foreign(t, r, "cluster/ca/ca.crt", pki.EncodeCert(ca.Cert))
		foreign(t, r, "cluster/ca/ca.key", key)
		syncFails(t, r, units.NameClusterCA)
		if d := storetest.Diff(before, snap(t, r.fdir)); len(d) > 0 {
			t.Fatalf("the follower changed:\n%s", strings.Join(d, "\n"))
		}
		if !strings.Contains(r.flogs.String(), "level=ERROR") {
			t.Errorf("not logged at ERROR:\n%s", r.flogs.String())
		}
	})
	t.Run("a key that is not the certificate's", func(t *testing.T) {
		r := newFrig(t, frigOpts{})
		before := snap(t, r.fdir)
		k, err := pki.NewKey()
		mustDo(t, err)
		key, err := pki.EncodeKey(k)
		mustDo(t, err)
		foreign(t, r, "cluster/ca/ca.key", key)
		syncFails(t, r, units.NameClusterCA)
		if d := storetest.Diff(before, snap(t, r.fdir)); len(d) > 0 {
			t.Fatalf("the follower changed:\n%s", strings.Join(d, "\n"))
		}
	})
	t.Run("the cluster's own are applied", func(t *testing.T) {
		r := newFrig(t, frigOpts{})
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		mustDo(t, r.f.SyncUnits(ctx, units.NameClusterID, units.NameClusterCA, store.UnitSecret))
		for _, rel := range []string{"cluster/id", "cluster/ca/ca.crt", "cluster/ca/ca.key", ".secret"} {
			w, _ := os.ReadFile(r.wabs(rel))
			f, err := os.ReadFile(r.fabs(rel))
			if err != nil || !bytes.Equal(w, f) {
				t.Errorf("%s not synced: %v", rel, err)
			}
		}
	})
}

// A container site's meta reaches the follower by the fast lane's meta
// phase, without waiting for its data files: the data's stream is held
// after its first chunk, and the domain added meanwhile must land in the
// follower's meta while the data is still held (and not yet on the
// follower). The follower's tree is read only from the commit hook, between
// two steps of a commit of the site, never polled from outside: on Windows
// a read of meta.json can meet a step's rename of it, which then fails.
func TestContainerMetaDoesNotWaitForData(t *testing.T) {
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
	r.runSynced()
	c := r.site("container")
	unit := store.SiteUnit(c.ViewID)
	data := "sites/" + c.ViewID + "/files/db/ibdata1"
	const d = "app.example.test"
	newData := randBytes(9, 4<<20)
	want := sha256.Sum256(newData)
	started, release := make(chan struct{}), make(chan struct{})
	var once, released sync.Once
	letGo := func() { released.Do(func() { close(release) }) }
	defer letGo()
	r.setChunk(func(unit, path string, sent int64) {
		if path == data {
			once.Do(func() { close(started) })
			<-release
		}
	})
	// What the commits of the site leave on disk, after each step: the
	// domain in the meta, and the new data in place, with the order they
	// came in.
	var mu sync.Mutex
	var metaLanded, dataLanded, dataFirst bool
	r.setBetween(func(u, step string) error {
		if u != unit {
			return nil
		}
		m, ok := r.fmeta(c.ViewID)
		domain := ok && slices.Contains(m.CustomDomains, d)
		b, err := os.ReadFile(r.fabs(data))
		done := err == nil && sha256.Sum256(b) == want
		mu.Lock()
		defer mu.Unlock()
		dataFirst = dataFirst || done && !metaLanded && !domain
		metaLanded = metaLanded || domain
		dataLanded = dataLanded || done
		return nil
	})
	seen := func(what *bool) func() bool {
		return func() bool {
			mu.Lock()
			defer mu.Unlock()
			return *what
		}
	}
	mustDo(t, os.WriteFile(r.wabs(data), newData, 0o600))
	r.j.Mark(unit, true)
	select {
	case <-started:
	case <-time.After(20 * time.Second):
		t.Fatal("the data never streamed")
	}
	mustDo(t, r.root.Store.AddDomain(c, d))
	r.flushHead()
	waitUntil(t, 20*time.Second, "the domain in the follower's meta while the data is held", seen(&metaLanded))
	if seen(&dataLanded)() || seen(&dataFirst)() {
		t.Fatal("the data landed before the meta: the meta waited for it")
	}
	letGo()
	r.setChunk(nil)
	waitUntil(t, 30*time.Second, "the held data's commit", seen(&dataLanded))
	r.waitApplied("the container data")
	r.setBetween(nil)
}

func TestDeltaUsedForLargeFiles(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	r.sync()
	plain := r.site("plain")
	rel := "sites/" + plain.ViewID + "/files/index.html"
	b, err := os.ReadFile(r.wabs(rel))
	mustDo(t, err)
	for k := range 10 {
		off := k * 13 * 16 << 10
		copy(b[off:off+4096], bytes.Repeat([]byte{byte('a' + k)}, 4096))
	}
	mustDo(t, os.WriteFile(r.wabs(rel), b, 0o644))
	var sent atomic.Int64
	r.setChunk(func(unit, path string, n int64) {
		if path == rel && n > sent.Load() {
			sent.Store(n)
		}
	})
	r.mustReconcile(r.f)
	r.requireEqual()
	if s := sent.Load(); s == 0 || s >= int64(len(b))/4 {
		t.Fatalf("the writer sent %d bytes of a %d-byte file", s, len(b))
	}
}

func TestAppliedPositionDurable(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
	stop := r.runSynced()
	plain := r.site("plain")
	mustDo(t, r.root.Store.SaveFile(plain, "before-stop.txt", strings.NewReader("one")))
	r.waitApplied("before the stop")
	head := r.flushHead()
	stop()

	b, err := os.ReadFile(r.fabs(units.AppliedFile))
	mustDo(t, err)
	var a struct {
		Epoch uint64 `json:"epoch"`
		Seq   uint64 `json:"seq"`
		Boot  string `json:"boot"`
	}
	mustDo(t, json.Unmarshal(b, &a))
	if a.Epoch != 1 || a.Seq != head || a.Boot != r.j.Boot() {
		t.Fatalf("applied.json = %s; want seq %d boot %s", b, head, r.j.Boot())
	}
	if fi, err := os.Stat(r.fabs(units.AppliedFile)); err == nil && fi.Mode().Perm()&0o077 != 0 && !isWindows() {
		t.Errorf("applied.json mode %o", fi.Mode().Perm())
	}

	mustDo(t, r.f.Close())
	// While the follower is down the writer goes on: these come from the
	// journal, past the persisted position.
	mustDo(t, r.root.Store.SaveFile(plain, "while-down.txt", strings.NewReader("two")))
	mustDo(t, r.root.Store.SaveFile(r.site("spa"), "while-down.txt", strings.NewReader("three")))
	r.flushHead()
	var mu sync.Mutex
	var firstAfter string
	var firstRecords []string
	r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		resp, err := real()
		if req.URL.Path != JournalPath || err != nil || resp.StatusCode != 200 {
			return resp, err
		}
		mu.Lock()
		defer mu.Unlock()
		if firstAfter != "" {
			return resp, nil
		}
		firstAfter = req.URL.Query().Get("after")
		return rewriteJSON(resp, func(a *JournalAnswer) { firstRecords = unitsOf(a.Records) }), nil
	})
	digests := r.caller.calls(DigestsPath)
	f2 := r.newFollower()
	r.f = f2
	r.run(f2)
	// The same boot keeps the position, and a start reconciliation runs.
	waitUntil(t, 30*time.Second, "the start reconciliation", func() bool {
		return f2.Progress().Reconciled && len(r.diff()) == 0
	})
	mu.Lock()
	if firstAfter != fmt.Sprintf("1.%d", head) {
		t.Errorf("the first poll asked after %q, the persisted position is 1.%d", firstAfter, head)
	}
	for _, u := range []string{store.SiteUnit(plain.ViewID), store.SiteUnit(r.site("spa").ViewID)} {
		if !slices.Contains(firstRecords, u) {
			t.Errorf("%s did not come from the journal: %v", u, firstRecords)
		}
	}
	mu.Unlock()
	p := f2.Progress()
	if !p.ReconcileClean {
		t.Errorf("the start reconciliation is not clean: %+v", p)
	}
	if n := r.caller.calls(DigestsPath) - digests; n != 1 {
		t.Errorf("%d digests calls since the start, want the start run's one", n)
	}
	if q := f2.lastQueued(); q != 0 {
		t.Errorf("the start reconciliation queued %d units the journal had not named", q)
	}
	if p.Applied.Seq < head {
		t.Fatalf("applied %d < persisted %d", p.Applied.Seq, head)
	}
}

// lastQueued is how many units the newest reconciliation queued that the
// journal had not named.
func (f *Follower) lastQueued() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastRunQueued
}

func isWindows() bool { return filepath.Separator == '\\' }

// The follower's own files stay in cluster/node; an applied position that
// does not parse means a full reconciliation.
func TestBadAppliedFileReconciles(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
	mustDo(t, os.MkdirAll(filepath.Dir(r.fabs(units.AppliedFile)), 0o700))
	mustDo(t, os.WriteFile(r.fabs(units.AppliedFile), []byte("{"), 0o600))
	r.f.Close()
	r.f = r.newFollower()
	r.runSynced()
	if r.caller.calls(DigestsPath) == 0 {
		t.Fatal("no full reconciliation")
	}
}

// A writer answering another protocol, or from a lower epoch, applies
// nothing; a 503 does not count as contact.
func TestJournalAnswersRefused(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
	var mode atomic.Value
	mode.Store("")
	r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		if req.URL.Path != JournalPath {
			return real()
		}
		switch mode.Load().(string) {
		case "503":
			return synthetic(503, CodeStalled), nil
		case "protocol", "epoch":
			resp, err := real()
			if err != nil || resp.StatusCode != 200 {
				return resp, err
			}
			var a JournalAnswer
			json.NewDecoder(resp.Body).Decode(&a)
			resp.Body.Close()
			if mode.Load().(string) == "protocol" {
				a.Protocol = 99
			} else {
				a.Epoch = 0
			}
			b, _ := json.Marshal(a)
			resp.Body = io.NopCloser(bytes.NewReader(b))
			resp.ContentLength = int64(len(b))
			return resp, nil
		}
		return real()
	})
	for _, m := range []string{"503", "protocol", "epoch"} {
		mode.Store(m)
		before := snap(t, r.fdir)
		if err := untilReached(t, m, r.f.ReconcileNow, r.more(JournalPath, 1)); err == nil {
			t.Errorf("%s: ReconcileNow succeeded", m)
		}
		p := r.f.Progress()
		if !p.Contact.IsZero() && m == "503" {
			t.Errorf("a 503 counted as contact")
		}
		if d := storetest.Diff(before, snap(t, r.fdir)); len(d) > 0 {
			t.Errorf("%s changed the follower:\n%s", m, strings.Join(d, "\n"))
		}
	}
	mode.Store("")
	r.mustReconcile(r.f)
	r.requireEqual()
	if r.f.Progress().Contact.IsZero() {
		t.Fatal("a good answer did not count as contact")
	}
}

// A writer whose serving format is newer than this binary's is not applied
// from. Every wait for an event here is bounded at loadedWait.
func TestNewerServingFormatAppliesNothing(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
	var newer atomic.Int32
	r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		resp, err := real()
		if err != nil || req.URL.Path != JournalPath || resp.StatusCode != 200 {
			return resp, err
		}
		newer.Add(1)
		return rewriteJSON(resp, func(a *JournalAnswer) { a.ServingFormat = store.ServingFormat + 1 }), nil
	})
	before := snap(t, r.fdir)
	if err := untilReachedWithin(t, loadedWait, "newer format", r.f.ReconcileNow, r.more(JournalPath, 1)); err == nil {
		t.Fatal("ReconcileNow succeeded against a newer serving format")
	}
	r.run(r.f)
	// Deterministic: Run has received and refused two answers since.
	n := newer.Load()
	waitUntil(t, loadedWait, "two refused answers", func() bool { return newer.Load() >= n+2 })
	if c := r.caller.calls(DigestsPath) + r.caller.calls(ManifestPath) + r.caller.calls(SitePath) + r.caller.calls(FilePath); c != 0 {
		t.Fatalf("%d calls to apply something from a newer format", c)
	}
	if d := storetest.Diff(before, snap(t, r.fdir)); len(d) > 0 {
		t.Fatalf("the follower applied from a newer format:\n%s", strings.Join(d, "\n"))
	}
	if p := r.f.Progress(); p.WriterFormat != store.ServingFormat+1 || p.Reconciled {
		t.Fatalf("progress: %+v", p)
	}
	if !strings.Contains(r.flogs.String(), "level=ERROR") {
		t.Errorf("not logged at ERROR:\n%s", r.flogs.String())
	}
	// Once the writer's format is this node's again, it catches up.
	r.caller.setHook(nil)
	waitUntil(t, loadedWait, "the catch-up", func() bool { return r.f.Progress().Reconciled && len(r.diff()) == 0 })
}

// goneAnswer is the journal's 410 RECONCILE body.
type goneAnswer struct {
	Error   string `json:"error"`
	Message string `json:"message"`
	JournalAnswer
}

// rewriteJSON replaces an answer's JSON body through edit.
func rewriteJSON[T any](resp *http.Response, edit func(*T)) *http.Response {
	var v T
	json.NewDecoder(resp.Body).Decode(&v)
	resp.Body.Close()
	edit(&v)
	b, _ := json.Marshal(v)
	resp.Body = io.NopCloser(bytes.NewReader(b))
	resp.ContentLength = int64(len(b))
	resp.Header.Set("Content-Length", fmt.Sprint(len(b)))
	return resp
}

// A writer at a higher epoch is not applied from until this node adopted
// that state; then a full reconciliation runs.
func TestHigherEpochWaitsForAdoption(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{wEpoch: 2})
	r.fEpoch.Store(1)
	before := snap(t, r.fdir)
	// The step under test is the answer handled, not the request sent: a
	// cancel while the answer is on its way would skip it under load.
	handled := func() bool { s, ok := readApplied(r.fdir); return ok && s.ReconcileDue }
	if err := untilReached(t, "higher epoch", r.f.ReconcileNow, handled); err == nil {
		t.Fatal("ReconcileNow applied from a higher epoch")
	}
	if d := storetest.Diff(before, snap(t, r.fdir)); len(d) > 0 {
		t.Fatalf("the follower changed:\n%s", strings.Join(d, "\n"))
	}
	if s, ok := readApplied(r.fdir); !ok || !s.ReconcileDue {
		t.Fatalf("applied.json does not owe a reconciliation: %+v %v", s, ok)
	}
	r.fEpoch.Store(2)
	r.mustReconcile(r.f)
	r.requireEqual()
	if p := r.f.Progress(); !p.Reconciled || p.Applied.Epoch != 2 {
		t.Fatalf("after the adoption: %+v", p)
	}
}

// KnownTo is the last answer whose records were taken before the writer
// started again. A second start before the comparison ended does not move it
// on. A gap in a running writer's journal, another epoch as soon as it is
// known, and a process that has not reconciled yet have none.
func TestKnownToSurvivesARestartOfTheWriterOnly(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	take := func(f *Follower, epoch uint64, boot string, status int, wantReset bool) Progress {
		t.Helper()
		time.Sleep(20 * time.Millisecond)
		head := f.Progress().Head.Seq
		reset, _, _, err := f.accept(JournalAnswer{Protocol: wire.Protocol, Epoch: epoch, Boot: boot, Head: head, Next: head,
			ServingFormat: store.ServingFormat}, status, true)
		if err != nil || reset != wantReset {
			t.Fatalf("epoch %d, boot %s, status %d: reset %v, %v", epoch, boot, status, reset, err)
		}
		return f.Progress()
	}
	none := func(what string, p Progress) {
		t.Helper()
		if p.Reconciled || !p.KnownTo.IsZero() {
			t.Errorf("%s: reconciled %v, known to %v", what, p.Reconciled, p.KnownTo)
		}
	}
	none("a new process", take(r.f, 1, r.j.Boot(), http.StatusOK, true))
	compared := func() Progress {
		t.Helper()
		r.sync()
		p := r.f.Progress()
		if !p.Reconciled || !p.KnownTo.IsZero() {
			t.Fatalf("after a reconciliation: reconciled %v, known to %v", p.Reconciled, p.KnownTo)
		}
		return p
	}
	before := compared()
	// An ordinary answer, without news, moves it on.
	last := take(r.f, 1, before.WriterBoot, http.StatusOK, false)
	if !last.Contact.After(before.Contact) {
		t.Fatalf("the second answer came at %v, the first at %v", last.Contact, before.Contact)
	}
	for _, boot := range []string{"second", "third"} {
		if p := take(r.f, 1, boot, http.StatusOK, true); p.Reconciled || !p.KnownTo.Equal(last.Contact) {
			t.Errorf("the writer's %s boot: reconciled %v, known to %v; its last answer before was at %v", boot, p.Reconciled, p.KnownTo, last.Contact)
		}
	}
	none("a gap while it compares", take(r.f, 1, "third", http.StatusGone, true))

	compared()
	none("a gap", take(r.f, 1, r.f.Progress().WriterBoot, http.StatusGone, true))

	// Another epoch, before any answer of its writer was taken.
	comparing := func() {
		t.Helper()
		compared()
		if p := take(r.f, 1, "again", http.StatusOK, true); p.KnownTo.IsZero() {
			t.Fatal("the writer started again: known to no time")
		}
	}
	comparing()
	if _, _, _, err := r.f.accept(JournalAnswer{Protocol: wire.Protocol, Epoch: 2, Boot: "of 2", ServingFormat: store.ServingFormat}, http.StatusOK, true); err == nil {
		t.Fatal("an answer of an epoch this node has not adopted was taken")
	}
	none("an answer of a higher epoch", r.f.Progress())
	comparing()
	r.fEpoch.Store(2)
	r.f.pollFrom()
	none("another epoch adopted", r.f.Progress())
	none("its first answer", take(r.f, 2, "of 2", http.StatusOK, true))
}

// The cursor is an answer's next, never its head: records beyond what
// one answer carries are asked for, not skipped.
func TestCursorIsNext(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
	r.runSynced()
	// The polls are held while the changes are made, so one answer carries
	// them all; each answer is then cut to its first record.
	gate := make(chan struct{})
	var held, trimmed atomic.Int32
	r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		if req.URL.Path != JournalPath {
			return real()
		}
		held.Add(1)
		<-gate
		resp, err := real()
		if err != nil || resp.StatusCode != 200 {
			return resp, err
		}
		return rewriteJSON(resp, func(a *JournalAnswer) {
			if len(a.Records) > 1 {
				a.Records = a.Records[:1]
				a.Next = a.Records[0].Seq
				trimmed.Add(1)
			}
		}), nil
	})
	r.j.Mark(store.UnitReports, true) // ends the parked poll; the next is held
	r.flushHead()
	waitUntil(t, 10*time.Second, "a held poll", func() bool { return held.Load() > 0 })
	st := r.root.Store
	for i, role := range []string{"plain", "viewer", "spa", "private"} {
		mustDo(t, st.SaveFile(r.site(role), "next.txt", strings.NewReader(fmt.Sprint("change ", i))))
	}
	r.flushHead()
	close(gate)
	r.waitApplied("four changes, one record an answer")
	if trimmed.Load() == 0 {
		t.Fatal("no answer carried more than one record: the test proves nothing")
	}
}

// A unit the writer could not list is unknown: never on one side only,
// never deleted, never repaired, and the reconciliation is not clean. (A
// site's own unit is queued all the same: its apply meets the writer's
// WALK_FAILED, which the hook answers as the writer does.)
func TestFailedUnitsAreUnknown(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	r.sync()
	plain := r.site("plain")
	r.caller.setHook(unreadableSite(plain.ViewID))
	// This node's copy differs: a reconciliation that took the unit as
	// absent on the writer would delete it, one that took it as known would
	// repair it.
	mustDo(t, os.WriteFile(r.fabs("sites/"+plain.ViewID+"/files/local-only.txt"), []byte("x"), 0o644))
	before := snap(t, r.fdir)
	r.mustReconcile(r.f)
	if d := storetest.Diff(before, snap(t, r.fdir)); len(d) > 0 {
		t.Fatalf("a failed unit was applied:\n%s", strings.Join(d, "\n"))
	}
	if p := r.f.Progress(); !p.Reconciled || p.ReconcileClean {
		t.Fatalf("progress: %+v", p)
	}
}

// eofHook runs fn when the body reaches its end, after the transport set the
// trailers.
type eofHook struct {
	rc io.ReadCloser
	fn func()
}

func (e *eofHook) Read(p []byte) (int, error) {
	n, err := e.rc.Read(p)
	if err == io.EOF && e.fn != nil {
		e.fn()
		e.fn = nil
	}
	return n, err
}

func (e *eofHook) Close() error { return e.rc.Close() }

// A file answer without its checksum trailer is a failure, and one longer
// than its manifest size is never written past it.
func TestFileAnswersVerified(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	r.sync()
	plain := r.site("plain")
	mustDo(t, os.WriteFile(filepath.Join(plain.FilesDir(), "a", "b", "c.txt"), []byte("changed on the writer"), 0o644))
	cases := map[string]func(resp *http.Response){
		"no trailer": func(resp *http.Response) {
			resp.Body = &eofHook{rc: resp.Body, fn: func() { resp.Trailer.Del(TrailerSHA) }}
		},
		"a wrong trailer": func(resp *http.Response) {
			resp.Body = &eofHook{rc: resp.Body, fn: func() { resp.Trailer.Set(TrailerSHA, strings.Repeat("0", 64)) }}
		},
		"longer than the manifest says": func(resp *http.Response) {
			resp.Body = struct {
				io.Reader
				io.Closer
			}{io.MultiReader(resp.Body, strings.NewReader("and more")), resp.Body}
		},
	}
	rel := "sites/" + plain.ViewID + "/files/a/b/c.txt"
	for name, edit := range cases {
		r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
			resp, err := real()
			if err == nil && resp.StatusCode == 200 && (req.URL.Path == FilePath || req.URL.Path == DeltaPath) {
				edit(resp)
			}
			return resp, err
		})
		before := snap(t, r.fdir)
		// Two fetches of the file: the first was refused (or skipped).
		if err := untilReached(t, name, r.f.ReconcileNow, r.more(of(FilePath, store.SiteUnit(plain.ViewID), rel), 2)); err == nil {
			t.Errorf("%s: ReconcileNow succeeded", name)
		}
		after := snap(t, r.fdir)
		if strings.HasPrefix(name, "longer") {
			// The file is skipped and the unit stays dirty; the rest of the
			// unit (a strict meta) may apply.
			if after[rel] != before[rel] {
				t.Errorf("%s: the file was written: %+v", name, after[rel])
			}
			continue
		}
		if d := storetest.Diff(before, after); len(d) > 0 {
			t.Errorf("%s changed the follower:\n%s", name, strings.Join(d, "\n"))
		}
	}
	r.caller.setHook(nil)
	r.mustReconcile(r.f)
	r.requireEqual()
}

// The fast lane never waits on one site. While site A's commit holds
// its mutex, a tighten of A goes back on a short timer, and a lock on site B
// still lands.
func TestFastLaneNeverWaitsOnABusySite(t *testing.T) {
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
	r.runSynced()
	a, b := r.site("spa"), r.site("viewer")
	placed := r.fabs("sites/" + a.ViewID + "/files/held.txt")
	held, release := make(chan struct{}), make(chan struct{})
	var once, rel sync.Once
	unhold := func() { rel.Do(func() { close(release) }) }
	defer unhold()
	r.setBetween(func(unit, step string) error {
		// A's site apply, once its file is in place: its commit holds A's
		// meta mutex until released.
		if unit == store.SiteUnit(a.ViewID) && step == "files" && fexists(placed) {
			once.Do(func() { close(held) })
			<-release
		}
		return nil
	})
	mustDo(t, r.root.Store.SaveFile(a, "held.txt", strings.NewReader("held")))
	select {
	case <-held:
	case <-time.After(20 * time.Second):
		t.Fatal("A's commit never ran")
	}
	// A record of A: its tighten finds A busy and goes back on its timer.
	mustDo(t, r.root.Store.Update(a, func(m *store.Meta) error { m.Name = "busy"; return nil }))
	r.flushHead()
	_, err := r.root.Store.SetLock(b, &store.SiteLock{At: time.Now().UTC(), By: store.LockByAdmin, Reason: "while A is busy"})
	mustDo(t, err)
	r.flushHead()
	waitUntil(t, 5*time.Second, "B's lock on the follower while A's commit is held", func() bool {
		m, ok := r.fmeta(b.ViewID)
		return ok && m.Locked != nil
	})
	unhold()
	r.setBetween(nil)
	r.waitApplied("after A's commit")
}

// trickle is a body that sends a byte every 50 ms for ever, until closed.
type trickle struct{ closed atomic.Bool }

func (b *trickle) Read(p []byte) (int, error) {
	time.Sleep(50 * time.Millisecond)
	if b.closed.Load() {
		return 0, io.ErrClosedPipe
	}
	p[0] = 'x'
	return 1, nil
}

func (b *trickle) Close() error { b.closed.Store(true); return nil }

// The follower bounds its own streams: a body that stalls is cut after
// the idle bound, one that trickles after the total bound, whatever the
// Caller does. The unit is then tried again, and converges once the writer
// answers.
func TestStreamsBoundedByTheFollower(t *testing.T) {
	r := newFrig(t, frigOpts{})
	r.sync()
	plain := r.site("plain")
	rel := "sites/" + plain.ViewID + "/files/a/b/c.txt"
	for i, c := range []struct {
		name      string
		idle, max time.Duration
		body      func() io.ReadCloser
	}{
		{"stalled", 300 * time.Millisecond, time.Hour, func() io.ReadCloser { pr, _ := io.Pipe(); return pr }},
		{"trickling", time.Hour, 700 * time.Millisecond, func() io.ReadCloser { return &trickle{} }},
	} {
		mustDo(t, os.WriteFile(r.wabs(rel), bytes.Repeat([]byte{'a' + byte(i)}, 64<<10), 0o644))
		r.f.streamIdle, r.f.streamMax = c.idle, c.max
		var calls atomic.Int32
		r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
			resp, err := real()
			if err == nil && req.URL.Path == FilePath && req.URL.Query().Get("path") == rel {
				calls.Add(1)
				resp.Body.Close()
				resp.Body = c.body()
			}
			return resp, err
		})
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		errc := make(chan error, 1)
		go func() { errc <- r.f.ReconcileNow(ctx) }()
		waitUntil(t, 20*time.Second, c.name+": a second try after the stream was cut", func() bool { return calls.Load() >= 2 })
		r.caller.setHook(nil)
		if err := <-errc; err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		cancel()
		r.requireEqual()
	}
}

// SyncUnits accepts a journal answer first, with the poll's checks: it
// applies nothing from a writer that speaks another protocol or serves a
// newer format.
func TestSyncUnitsChecksTheWriterFirst(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	for name, edit := range map[string]func(a *JournalAnswer){
		"another protocol":    func(a *JournalAnswer) { a.Protocol = 99 },
		"a newer format":      func(a *JournalAnswer) { a.ServingFormat = store.ServingFormat + 1 },
		"another (old) epoch": func(a *JournalAnswer) { a.Epoch = 0 },
	} {
		r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
			resp, err := real()
			if err != nil || req.URL.Path != JournalPath {
				return resp, err
			}
			switch resp.StatusCode {
			case 200:
				return rewriteJSON(resp, edit), nil
			case 410: // the check asks ahead of the journal: the 410 body carries the fields
				return rewriteJSON(resp, func(g *goneAnswer) { edit(&g.JournalAnswer) }), nil
			}
			return resp, nil
		})
		// Two checks of the writer refused; nothing was asked to apply.
		applied := []func() bool{r.more(ManifestPath, 1), r.more(SitePath, 1), r.more(FilePath, 1)}
		err := untilReached(t, name, func(ctx context.Context) error { return r.f.SyncUnits(ctx, store.UnitSecret) }, r.more(JournalPath, 2))
		if err == nil || fexists(r.fabs(".secret")) {
			t.Fatalf("%s: SyncUnits = %v, .secret there: %v", name, err, fexists(r.fabs(".secret")))
		}
		for _, asked := range applied {
			if asked() {
				t.Fatalf("%s: SyncUnits asked to apply something", name)
			}
		}
	}
	r.caller.setHook(nil)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	mustDo(t, r.f.SyncUnits(ctx, store.UnitSecret))
	if !fexists(r.fabs(".secret")) {
		t.Fatal("no .secret after a good sync")
	}
}

// routedSite is a site with a custom domain, synced; the domain's index link
// is on the follower too.
func routedSite(t *testing.T, r *frig, d string) (*store.Site, units.Unit) {
	t.Helper()
	s := r.site("plain")
	mustDo(t, r.root.Store.AddDomain(s, d))
	r.sync()
	u, err := units.Parse(store.SiteUnit(s.ViewID))
	mustDo(t, err)
	return s, u
}

func (r *frig) lists(id, d string) bool {
	m, ok := r.fmeta(id)
	return ok && slices.Contains(m.CustomDomains, d)
}

// The writer's newest meta is the last "new" of a non-exact final; this
// node's meta never is, so routing the writer dropped never comes back from
// it. (Fails with Strictest(Strictest(m, n), L').)
func TestFinalRoutingIsTheWriters(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	const d = "routed.example.test"
	s, u := routedSite(t, r, d)
	r.f.testBeforeSiteLock = func(id string) {
		// After M, the writer drops the domain; the index unit is not
		// applied, so only the site's meta keeps it from being served.
		mustDo(t, r.root.Store.RemoveDomain(s, d))
	}
	if out := r.f.applySite(context.Background(), u); out.err != nil {
		t.Fatal(out.err)
	}
	if r.lists(s.ViewID, d) {
		t.Fatal("the follower's meta lists a domain the writer removed")
	}
}

// Decision 1: N is read under the site's meta mutex, so a tighten that
// committed a newer writer meta before the apply took the mutex is never
// overtaken by an older one. (Fails with N read before the mutex.)
func TestNewerTightenIsNotOvertaken(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	const d = "routed.example.test"
	s, u := routedSite(t, r, d)
	r.f.testBeforeSiteLock = func(id string) {
		mustDo(t, r.root.Store.RemoveDomain(s, d))
		if out := r.f.tightenPhase(context.Background(), u); out.err != nil || out.busy {
			t.Fatalf("tighten: %+v", out)
		}
		if r.lists(s.ViewID, d) {
			t.Fatal("the tighten did not take the writer's newer routing")
		}
	}
	if out := r.f.applySite(context.Background(), u); out.err != nil {
		t.Fatal(out.err)
	}
	if r.lists(s.ViewID, d) {
		t.Fatal("the apply put back a domain a newer tighten had removed")
	}
}

// A delta that fails is not the end: the file is fetched whole.
func TestFailedDeltaFetchesWhole(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	r.sync()
	plain := r.site("plain")
	rel := "sites/" + plain.ViewID + "/files/index.html"
	b, err := os.ReadFile(r.wabs(rel))
	mustDo(t, err)
	copy(b[1000:], "changed")
	mustDo(t, os.WriteFile(r.wabs(rel), b, 0o644))
	var deltas, wholes atomic.Int32
	r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		resp, err := real()
		switch {
		case err != nil || resp.StatusCode != 200:
		case req.URL.Path == DeltaPath:
			deltas.Add(1)
			resp.Body.Close()
			resp.Body = io.NopCloser(strings.NewReader("\x7fnot ops")) // corrupt: Patch fails
		case req.URL.Path == FilePath && req.URL.Query().Get("path") == rel:
			wholes.Add(1)
		}
		return resp, err
	})
	r.mustReconcile(r.f)
	r.requireEqual()
	if deltas.Load() == 0 || wholes.Load() == 0 {
		t.Fatalf("%d deltas, %d whole fetches", deltas.Load(), wholes.Load())
	}
}

// Applied never moves backwards except on a reset: not when an answer is
// accepted twice (a long poll and a reconciliation's journal call asked
// after the same cursor), and not when a reconciliation queues a missed
// change.
func TestAppliedNeverMovesBack(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	r.sync()
	f := r.f
	r.j.Mark(store.UnitReports, true)
	r.flushHead()
	f.mu.Lock()
	after := f.cursor
	f.mu.Unlock()
	a, status, err := f.journalCall(context.Background(), after, 0)
	mustDo(t, err)
	if _, _, _, err := f.accept(a, status, true); err != nil {
		t.Fatal(err)
	}
	r.mustReconcile(f) // applies it
	before := r.settle(f, "the record applied")
	if len(before.Pending) != 0 {
		t.Fatalf("pending: %+v", before.Pending)
	}
	if _, _, _, err := f.accept(a, status, true); err != nil {
		t.Fatal(err)
	}
	if p := f.Progress(); p.Applied.Seq < before.Applied.Seq || len(p.Pending) != 0 {
		t.Fatalf("the same answer again: applied %v -> %v, pending %+v", before.Applied, p.Applied, p.Pending)
	}
	mustDo(t, os.WriteFile(filepath.Join(r.site("plain").FilesDir(), "missed.txt"), []byte("missed"), 0o644))
	if _, err := f.startReconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p := f.Progress(); p.Applied.Seq < before.Applied.Seq || len(p.Pending) == 0 {
		t.Fatalf("a missed change queued: applied %v -> %v, pending %+v", before.Applied, p.Applied, p.Pending)
	}
}

// Only the newest reconciliation reports: an older one that finishes later
// writes neither LastReconcile nor ReconcileClean.
func TestOnlyTheCurrentRunReports(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	f := r.f
	f.mu.Lock()
	old := &reconRun{units: map[string]uint64{"reports": 1}, unknown: true, done: make(chan struct{})}
	cur := &reconRun{units: map[string]uint64{"zones": 1}, done: make(chan struct{})}
	f.runs[old], f.runs[cur] = true, true
	f.curRun = cur
	f.finishRunLocked(cur)
	at, clean := f.lastReconcile, f.reconcileClean
	f.finishRunLocked(old)
	if !clean || f.reconcileClean != clean || !f.lastReconcile.Equal(at) {
		t.Fatalf("an older run overwrote the newer's report: clean %v -> %v", clean, f.reconcileClean)
	}
	f.mu.Unlock()
}

// The periodic reconciliation tries again, with backoff, until one runs.
func TestPeriodicReconciliationRetries(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	var refused atomic.Int32
	r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		if req.URL.Path == DigestsPath && refused.Load() < 2 {
			refused.Add(1)
			return synthetic(500, CodeWalkFailed), nil
		}
		return real()
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := r.f.reconcileRetrying(ctx); err != nil {
		t.Fatal(err)
	}
	if refused.Load() != 2 || r.caller.calls(DigestsPath) < 3 {
		t.Fatalf("%d refused, %d digests calls", refused.Load(), r.caller.calls(DigestsPath))
	}
}

// A reset drops the journal's records up to H, so an apply that began
// before H must not settle the reset's run. Plain's commit is held while a
// 410 is forced over a second change of plain; the commit is released once
// the reset's run is queued; the second change must still arrive.
func TestResetRunNotSettledByAnOlderApply(t *testing.T) {
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour, journal: journal.Options{SegmentBytes: 512, MaxBytes: 2048}})
	r.runSynced()
	f, plain := r.f, r.site("plain")
	unit := store.SiteUnit(plain.ViewID)
	first := r.fabs("sites/" + plain.ViewID + "/files/first.txt")
	second := r.fabs("sites/" + plain.ViewID + "/files/second.txt")
	held, release := make(chan struct{}), make(chan struct{})
	var once, rel sync.Once
	unhold := func() { rel.Do(func() { close(release) }) }
	defer unhold()
	r.setBetween(func(u, step string) error {
		if u == unit && step == "files" && fexists(first) {
			once.Do(func() { close(held) })
			<-release
		}
		return nil
	})
	mustDo(t, r.root.Store.SaveFile(plain, "first.txt", strings.NewReader("first")))
	select {
	case <-held:
	case <-time.After(20 * time.Second):
		t.Fatal("plain's apply never committed")
	}
	f.mu.Lock()
	gen := f.resetGen
	f.mu.Unlock()
	open := r.gap(func() {
		mustDo(t, r.root.Store.SaveFile(plain, "second.txt", strings.NewReader("second")))
	})
	open()
	waitUntil(t, 30*time.Second, "the reset's run queued", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.resetGen > gen && f.curRun != nil && f.curRun.gen == f.resetGen
	})
	unhold() // the apply that began before H finishes now
	r.setBetween(nil)
	waitUntil(t, 30*time.Second, "the second change on the follower", func() bool { return fexists(second) })
	waitUntil(t, 30*time.Second, "reconciled and equal", func() bool {
		return f.Progress().Reconciled && len(r.diff()) == 0
	})
}

// After a reset, Applied never reads H while the reset's repairs are
// pending: they are queued at H (a run that is no reset keeps Applied from
// moving back instead).
func TestResetRepairsKeepAppliedBelowH(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	r.sync()
	f := r.f
	mustDo(t, os.WriteFile(filepath.Join(r.site("plain").FilesDir(), "missed.txt"), []byte("missed"), 0o644))
	head := r.flushHead()
	f.mu.Lock()
	f.due = true // a reset is owed: the next answer resets to its head
	f.mu.Unlock()
	if _, err := f.startReconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	p := f.Progress()
	if len(p.Pending) == 0 {
		t.Fatal("the reset's run queued nothing")
	}
	if p.Applied.Seq >= head {
		t.Fatalf("applied %v reads the head %d while the reset's repairs are pending: %+v", p.Applied, head, p.Pending)
	}
}

// A busy tighten never shortens a failure backoff.
func TestBusyNeverShortensBackoff(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	f := r.f
	u, err := units.Parse(store.SiteUnit(r.site("plain").ViewID))
	mustDo(t, err)
	it := item{unit: u.Name, tighten: true}
	f.mu.Lock()
	f.enqueueLocked(u, 1, f.now())
	p := f.pending[u.Name]
	p.failures = 5
	f.retryLocked(p) // a long backoff
	before := p.notBefore
	f.held[it.key()] = p.ver
	ver := p.ver
	f.mu.Unlock()
	f.finish(it, ver, outcome{busy: true})
	f.mu.Lock()
	after := p.notBefore
	f.mu.Unlock()
	if after.Before(before) {
		t.Fatalf("a busy tighten moved the retry from %v to %v", before, after)
	}
}

// A start reconciliation that Run took but never queued (its context
// ended first) is owed again.
func TestStartRunRearmedWhenRunEnds(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
	r.sync() // a good applied position: the next follower owes a start run
	mustDo(t, r.f.Close())
	f := r.newFollower()
	r.f = f
	r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		if req.URL.Path == DigestsPath {
			return synthetic(500, CodeWalkFailed), nil
		}
		return real()
	})
	digests := r.caller.calls(DigestsPath)
	stop := r.run(f)
	waitUntil(t, 20*time.Second, "the start run tried", func() bool { return r.caller.calls(DigestsPath) > digests })
	stop()
	f.mu.Lock()
	owed := f.startDue
	f.mu.Unlock()
	if !owed {
		t.Fatal("the start reconciliation is not owed after Run ended before it was queued")
	}
	r.caller.setHook(nil)
	r.run(f)
	waitUntil(t, 30*time.Second, "the start reconciliation", func() bool { return f.Progress().Reconciled && len(r.diff()) == 0 })
}

// SyncUnits' check of the writer pulls no records, however far behind
// the follower's position is.
func TestCheckWriterIsCheap(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	var mu sync.Mutex
	var records []int
	r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		resp, err := real()
		if err != nil || req.URL.Path != JournalPath {
			return resp, err
		}
		if resp.StatusCode == 200 {
			return rewriteJSON(resp, func(a *JournalAnswer) {
				mu.Lock()
				records = append(records, len(a.Records))
				mu.Unlock()
			}), nil
		}
		mu.Lock()
		records = append(records, 0)
		mu.Unlock()
		return resp, nil
	})
	if head := r.flushHead(); head < 10 {
		t.Fatalf("the writer's journal holds only %d records", head)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	mustDo(t, r.f.SyncUnits(ctx, store.UnitSecret))
	mu.Lock()
	defer mu.Unlock()
	if len(records) == 0 {
		t.Fatal("SyncUnits asked the journal nothing")
	}
	for _, n := range records {
		if n != 0 {
			t.Fatalf("a check of the writer pulled %d records: %v", n, records)
		}
	}
}

// While the writer's answers may not be applied from, queued work stays
// queued, and runs once the hold lifts.
func TestHoldKeepsQueuedWork(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	f := r.f
	u, err := units.Parse(store.UnitReports)
	mustDo(t, err)
	f.mu.Lock()
	f.enqueueLocked(u, 5, f.now())
	f.hold = true
	f.mu.Unlock()
	if _, _, ok := f.pop(laneBulk); ok {
		t.Fatal("work was taken while held")
	}
	f.mu.Lock()
	f.hold = false
	f.mu.Unlock()
	it, _, ok := f.pop(laneBulk)
	if !ok || it.unit != store.UnitReports {
		t.Fatalf("after the hold: %+v %v", it, ok)
	}
}

// A unit waiting out its backoff is not run early, by a lane or inline.
func TestBackoffHolds(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	f := r.f
	u, err := units.Parse(store.SiteUnit(r.site("plain").ViewID))
	mustDo(t, err)
	f.mu.Lock()
	f.enqueueLocked(u, 1, f.now())
	f.retryLocked(f.pending[u.Name])
	f.mu.Unlock()
	if _, ok := f.take(item{unit: u.Name, tighten: true}); ok {
		t.Fatal("a tighten ran before the unit's retry time")
	}
	if _, ok := f.take(item{unit: u.Name}); ok {
		t.Fatal("an apply ran before the unit's retry time")
	}
	waitUntil(t, 5*time.Second, "the retry", func() bool {
		ver, ok := f.take(item{unit: u.Name, tighten: true})
		if ok {
			f.finish(item{unit: u.Name, tighten: true}, ver, outcome{})
		}
		return ok
	})
}

// A 503 BUSY is the writer's "not now": its streams and
// polls are capped, so one over the cap is asked again after the answer's
// Retry-After, never failed, never backed off and never logged as a failure.
// Here the first journal, manifest and file request each get one.
func TestBusyAnswersAreAskedAgain(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
	var mu sync.Mutex
	busy := map[string]bool{}
	r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		switch req.URL.Path {
		case JournalPath, ManifestPath, FilePath:
			mu.Lock()
			first := !busy[req.URL.Path]
			busy[req.URL.Path] = true
			mu.Unlock()
			if first {
				resp := synthetic(503, CodeBusy)
				resp.Header.Set("Retry-After", "1")
				return resp, nil
			}
		}
		return real()
	})
	r.mustReconcile(r.f)
	r.requireEqual()
	mu.Lock()
	answered := len(busy)
	mu.Unlock()
	if answered != 3 {
		t.Fatalf("BUSY answered on %d routes, want the journal, a manifest and a file", answered)
	}
	if p := r.settle(r.f, "after the busy answers"); !p.ReconcileClean || len(p.Pending) != 0 {
		t.Fatalf("after the busy answers: %+v", p)
	}
	asked := 0
	for _, line := range strings.Split(r.flogs.String(), "\n") {
		switch {
		case !strings.Contains(line, CodeBusy):
		case strings.Contains(line, "level=WARN"), strings.Contains(line, "level=ERROR"):
			t.Errorf("a BUSY answer was logged as a failure: %s", line)
		default:
			asked++
		}
	}
	if asked != 3 {
		t.Errorf("%d BUSY answers asked again, want 3:\n%s", asked, r.flogs.String())
	}
}

// The writer started without the disk of sites/, and store.New made an empty
// folder: no answer of the writer's says that a site is gone, and the follower
// keeps them all. Once the disk is back it goes on by itself, and a site that is
// really deleted goes, the last one too.
func TestWriterWithEmptySitesDeletesNothing(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	r.sync()
	before := snap(t, r.fdir)
	mustDo(t, os.Rename(r.wabs("sites"), r.wabs("sites-unmounted")))
	_, err := store.New(r.wdir, "sitebin.example", 0, 0)
	mustDo(t, err)
	if err := r.reconcile(r.f, 3*time.Second); err == nil {
		t.Error("ReconcileNow succeeded against a writer without its sites")
	}
	kept := func() {
		t.Helper()
		if d := storetest.Diff(before, snap(t, r.fdir)); len(d) > 0 {
			t.Fatalf("the follower changed:\n%s", strings.Join(d, "\n"))
		}
	}
	kept()
	for _, role := range []string{"plain", "private"} {
		s := r.site(role)
		stats := store.SiteStatsUnit(s.ViewID)
		for unit, key := range map[string]string{store.SiteUnit(s.ViewID): SitePath, stats: of(ManifestPath, stats)} {
			if err := untilReached(t, unit, func(ctx context.Context) error { return r.f.SyncUnits(ctx, unit) }, r.more(key, 2)); err == nil {
				t.Errorf("SyncUnits succeeded for %s against a writer without its sites", unit)
			}
		}
	}
	kept()

	mustDo(t, os.Remove(r.wabs("sites")))
	mustDo(t, os.Rename(r.wabs("sites-unmounted"), r.wabs("sites")))
	mustDo(t, r.f.ReconcileNow(t.Context()))
	r.requireEqual()

	sites, err := r.root.Store.AllSites()
	mustDo(t, err)
	for _, s := range sites {
		mustDo(t, r.root.Store.ForceDelete(s))
	}
	mustDo(t, r.f.ReconcileNow(t.Context()))
	ents, err := os.ReadDir(r.fabs("sites"))
	mustDo(t, err)
	if len(sites) == 0 || len(ents) != 0 {
		t.Errorf("%d sites deleted, and the follower still holds %d", len(sites), len(ents))
	}
}
