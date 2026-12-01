//go:build ee

package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/account"
	"github.com/ittrail/sitebin.io/ee/cluster/internal/featured"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/internal/analytics"
	"github.com/ittrail/sitebin.io/internal/auth"
	"github.com/ittrail/sitebin.io/internal/config"
	"github.com/ittrail/sitebin.io/internal/httpapi"
	"github.com/ittrail/sitebin.io/internal/provenance"
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/storetest"
	"github.com/ittrail/sitebin.io/web"
)

// In-process clusters: a writer and its followers in one process, each
// through the real Boot on its own loopback port and folder, the real wire
// between them, and the core's API with its serving gate on every node. They
// show, end to end, that a follower ends equal to its writer and is never
// looser than it while it gets there. The applier's own tests prove its
// orders step by step; these are the smoke tests over the real wire.

// The domains of every node's API: a view domain of its own, so the view
// apex exists, as on the hosted instance.
const (
	rigBase = "sitebin.example"
	rigView = "sites.example"
)

// rig tunes bootCluster.
type rig struct {
	writer   func(*repl.WriterOptions)   // the writer's replication options
	follower func(*repl.FollowerOptions) // every follower's
	fnow     func() time.Time            // the followers' clock; time.Now when nil
	version  string                      // every node's release version; "" (unknown, never promotable) when empty
}

func (r rig) writerOptions() Options {
	return Options{PollEvery: 500 * time.Millisecond, tuneWriter: r.writer, Version: r.version}
}

func (r rig) followerOptions() Options {
	return Options{PollEvery: time.Second, Now: r.fnow, tuneFollower: r.follower, Version: r.version}
}

// bootNode starts the node in dir through the real Boot, listening on addr,
// waits until its cluster listener is bound (Boot returns before it is), and
// stops it at cleanup. Its log, debug lines included, is kept.
func bootNode(t *testing.T, dir, addr string, o Options) *testNode {
	t.Helper()
	logs := &syncBuf{}
	o.Logger = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	bound := make(chan struct{})
	var once sync.Once
	o.OnListen = func(net.Addr) { once.Do(func() { close(bound) }) }
	ctx, cancel := context.WithCancel(context.Background())
	n, err := Boot(ctx, dir, envOf(map[string]string{"SITEBIN_CLUSTER_LISTEN": addr, "SITEBIN_CLUSTER_ADDRESS": addr}), o)
	if err != nil || n == nil {
		cancel()
		t.Fatalf("Boot = %v, %v\nlog:\n%s", n, err, tail(logs.String()))
	}
	tn := &testNode{dir: dir, addr: addr, node: n, cancel: cancel, logs: logs}
	tn.stop = func() { cancel(); <-n.Done() }
	t.Cleanup(tn.stop)
	select {
	case <-bound:
	case <-time.After(30 * time.Second):
		t.Fatalf("the cluster listener of %s was never bound", n.Self().Name)
	}
	return tn
}

// bootCluster boots a writer and `followers` followers, each through the
// real Boot on a port picked beforehand. The writer is initialised, filled
// by featured.Build with every change marked in its journal, and handed the
// stores' locks; each follower joins with a token and boots, which syncs the
// instance secret, the CA key and the cluster id before it returns. Every
// node gets the core's API over its store (the writer's, or a follower-mode
// store), handed the node for its serving gate. A follower's serving switch
// is off, as a join leaves it.
func bootCluster(t *testing.T, followers int, tune ...func(*rig)) (w *testNode, fs []*testNode, wroot *featured.Root) {
	t.Helper()
	var r rig
	for _, fn := range tune {
		fn(&r)
	}
	wdir, waddr := t.TempDir(), freeAddr(t)
	if _, err := Init(wdir, InitOptions{Name: "node-w", Address: waddr, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	w = bootNode(t, wdir, waddr, r.writerOptions())
	wroot = featured.Build(t, wdir, featured.Options{Observe: w.node.Journal().Mark, NoCluster: true})
	w.node.AttachLocks(repl.NewLocks(wroot.Store.ReadUnit, wroot.Accounts.WithLock, wroot.Owner.WithLock))
	setAPI(t, w, wroot.Store, nil)
	for i := range followers {
		name := fmt.Sprintf("node-f%d", i+1)
		dir, addr := t.TempDir(), freeAddr(t)
		if _, err := Join(context.Background(), dir, joinCfg(w, newToken(t, w), name, addr), ""); err != nil {
			t.Fatalf("join %s: %v", name, err)
		}
		f := bootNode(t, dir, addr, r.followerOptions())
		st, err := store.NewFollower(dir, rigBase, 64<<20, 1000)
		if err != nil {
			t.Fatal(err)
		}
		setAPI(t, f, st, nil)
		fs = append(fs, f)
	}
	return w, fs, wroot
}

// nodeAPI is the core's API as serve() builds it on n: over st, with the
// node's own .secret (a follower's is the writer's, replicated), a
// follower's salts and day summaries read-only, and the node handed to the
// serving gate. over changes the environment.
func nodeAPI(t *testing.T, n *testNode, st *store.Store, over map[string]string) *httpapi.API {
	t.Helper()
	vars := map[string]string{
		"SITEBIN_BASE_DOMAIN":   rigBase,
		"SITEBIN_VIEW_DOMAIN":   rigView,
		"SITEBIN_HTTP_ONLY":     "true",
		"SITEBIN_DATA_DIR":      n.dir,
		"SITEBIN_ABUSE_CONTACT": "abuse@sitebin.example",
		"SITEBIN_GIT_ENABLED":   "false",
	}
	maps.Copy(vars, over)
	cfg, err := config.Load(envOf(vars))
	if err != nil {
		t.Fatal(err)
	}
	secret, err := auth.LoadSecret(filepath.Join(n.dir, SecretFile))
	if err != nil {
		t.Fatal(err)
	}
	api, err := httpapi.New(cfg, st, secret, web.Assets)
	if err != nil {
		t.Fatal(err)
	}
	if st.Follower() {
		api.AnalyticsSalts().SetReadOnly(st.Follower)
		api.AnalyticsEngine().SetReadOnly(st.Follower)
	}
	api.SetCluster(n.node)
	return api
}

// setAPI gives n its API and the API's two handlers.
func setAPI(t *testing.T, n *testNode, st *store.Store, over map[string]string) {
	t.Helper()
	n.api = nodeAPI(t, n, st, over)
	n.public, n.internal = n.api.Public(), n.api.Internal()
}

// rewire points the featured stores' observers at w's journal and hands w
// their locks, as a writer's start does: after a restart, the journal is a
// new one.
func rewire(w *testNode, root *featured.Root) {
	mark := w.node.Journal().Mark
	root.Store.OnUnitChanged(mark)
	root.Accounts.OnChange(mark)
	root.Owner.OnChange(mark)
	w.node.AttachLocks(repl.NewLocks(root.Store.ReadUnit, root.Accounts.WithLock, root.Owner.WithLock))
}

// serveOn switches the serving switch of every node on, as `sitebin
// cluster serve on` does on the writer, and waits until each is in
// rotation: PollOnce reads the writer's state file again, and makes a
// follower adopt the writer's state.
func serveOn(t *testing.T, w *testNode, nodes ...*testNode) {
	t.Helper()
	for _, n := range nodes {
		if err := cliServe(w.dir, io.Discard, []string{"on", n.node.Self().Name}); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range nodes {
		waitFor(t, time.Minute, n.node.Self().Name+" in rotation", func() bool {
			n.node.PollOnce(context.Background())
			return n.node.InRotation()
		})
	}
}

// waitFor polls cond for up to d.
func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", d, what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// tail is the end of a log, for a failure message.
func tail(s string) string {
	const max = 6000
	if len(s) > max {
		return "..." + s[len(s)-max:]
	}
	return s
}

// --- comparing folders --------------------------------------------------------------

// replSnap records a data folder as replication compares it (featured's
// options: node-local and temporary paths left out, index links by the site
// they name). A structural folder (sites/, analytics/, cluster/, ...) is no
// unit's: its mode is the local writer's, and is left out.
func replSnap(t *testing.T, dir string) storetest.Snapshot {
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

func replDiff(t *testing.T, a, b string) []string {
	t.Helper()
	return storetest.Diff(replSnap(t, a), replSnap(t, b))
}

// pendingUnit reports whether unit is pending on the follower f.
func pendingUnit(f *testNode, unit string) bool {
	return slices.ContainsFunc(f.node.Replica().Progress().Pending, func(u repl.PendingUnit) bool { return u.Unit == unit })
}

// waitSynced waits until the follower f has reconciled, has nothing pending,
// and holds what the writer holds.
func waitSynced(t *testing.T, w, f *testNode, d time.Duration) {
	t.Helper()
	var last []string
	var p repl.Progress
	deadline := time.Now().Add(d)
	for {
		p = f.node.Replica().Progress()
		if p.Reconciled && len(p.Pending) == 0 {
			if last = replDiff(t, w.dir, f.dir); len(last) == 0 {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never caught up with the writer in %s:\n%s\nprogress: %+v\nlog:\n%s",
				f.node.Self().Name, d, strings.Join(last, "\n"), p, tail(f.logs.String()))
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// waitApplied makes every mark of the writer's journal durable and waits
// until the follower has applied everything up to the journal's head.
func waitApplied(t *testing.T, w, f *testNode) {
	t.Helper()
	j := w.node.Journal()
	if err := j.Flush(); err != nil {
		t.Fatal(err)
	}
	head, err := j.Head()
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Minute, fmt.Sprintf("the follower to apply up to %v", head), func() bool {
		p := f.node.Replica().Progress()
		return p.Applied.Seq >= head.Seq && len(p.Pending) == 0
	})
}

// --- asking a node ---------------------------------------------------------------

// authzReq is Caddy's forward_auth subrequest for a request on host for uri.
func authzReq(host, uri string, hdr map[string]string) *http.Request {
	req := httptest.NewRequest("GET", "/internal/authz", nil)
	req.Header.Set("X-Forwarded-Host", host)
	req.Header.Set("X-Forwarded-Uri", uri)
	req.Header.Set("X-Forwarded-Method", "GET")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	return req
}

// answer is what authz said: its status, and every X-Sitebin-* header with
// the Location a redirect carries.
type answer struct {
	Status int
	Header map[string]string
}

func authzAt(n *testNode, req *http.Request) answer {
	rec := httptest.NewRecorder()
	n.internal.ServeHTTP(rec, req.Clone(context.Background()))
	a := answer{Status: rec.Code, Header: map[string]string{}}
	for k, v := range rec.Header() {
		if strings.HasPrefix(k, "X-Sitebin-") || k == "Location" {
			a.Header[k] = strings.Join(v, ", ")
		}
	}
	return a
}

// authzBoth sends the same Caddy-style authz request to the writer's API and
// to the follower's.
func authzBoth(t *testing.T, w, f *testNode, req *http.Request) (wa, fa answer) {
	t.Helper()
	return authzAt(w, req), authzAt(f, req)
}

// authzStatus is authz's status alone, for the probes.
func authzStatus(n *testNode, host, uri string) int {
	rec := httptest.NewRecorder()
	n.internal.ServeHTTP(rec, authzReq(host, uri, nil))
	return rec.Code
}

// publicAt sends a request to n's public handler.
func publicAt(n *testNode, method, host, target, body string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Host = host
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	n.public.ServeHTTP(rec, req)
	return rec
}

// isGate503 fails the test unless the answer is the serving gate's refusal.
func isGate503(t *testing.T, what string, code int, h http.Header) {
	t.Helper()
	if code != http.StatusServiceUnavailable || h.Get("Retry-After") != "30" {
		t.Errorf("%s = %d (Retry-After %q), want the serving gate's 503", what, code, h.Get("Retry-After"))
	}
}

// --- the probe ------------------------------------------------------------------

// probe samples a follower over and over while a change replicates to it.
// It counts its samples, those taken while the probed unit was pending on
// the follower, and those the follower served (authz 200): a probe that
// never saw the apply window, or never saw the site served, proves nothing.
type probe struct {
	stop, done               chan struct{}
	samples, pending, served atomic.Int64
	mu                       sync.Mutex
	bad                      string
}

// startProbe runs sample in a loop on the follower f until end. sample
// returns the authz status it saw and, when the sample broke the rule, why.
func startProbe(f *testNode, unit string, sample func() (status int, bad string)) *probe {
	p := &probe{stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(p.done)
		for {
			select {
			case <-p.stop:
				return
			default:
			}
			pending := pendingUnit(f, unit)
			status, bad := sample()
			p.samples.Add(1)
			if pending {
				p.pending.Add(1)
			}
			if status == http.StatusOK {
				p.served.Add(1)
			}
			if bad != "" {
				p.mu.Lock()
				if p.bad == "" {
					p.bad = bad
				}
				p.mu.Unlock()
			}
			// A short pause between samples: on Windows a file a sample
			// holds open cannot be renamed over, and an apply that meets
			// one is retried with its backoff.
			time.Sleep(probePause)
		}
	}()
	return p
}

// probePause is the pause between two samples.
const probePause = 500 * time.Microsecond

// minSamples is the fewest samples a probe takes in a round.
const minSamples = 20

// end stops the probe and fails the test when a sample broke the rule, or
// when the round's samples cannot have shown anything: fewer than
// minSamples, none while the unit was pending, none the follower served.
func (p *probe) end(t *testing.T, round string) (samples, pending int64) {
	t.Helper()
	close(p.stop)
	<-p.done
	if p.bad != "" {
		t.Fatalf("%s: %s", round, p.bad)
	}
	samples, pending = p.samples.Load(), p.pending.Load()
	switch {
	case samples < minSamples:
		t.Fatalf("%s: %d samples, want at least %d", round, samples, minSamples)
	case pending < 1:
		t.Fatalf("%s: no sample was taken while the unit was pending (%d samples)", round, samples)
	case p.served.Load() < 1:
		t.Fatalf("%s: the follower served none of the %d samples", round, samples)
	}
	return samples, pending
}

// holds reports whether the file at p holds exactly want.
func holds(p string, want []byte) bool {
	b, err := os.ReadFile(p)
	return err == nil && bytes.Equal(b, want)
}

// fileMeta reads the meta of site id in dir; ok is false without one that
// parses.
func fileMeta(dir, id string) (store.Meta, bool) {
	b, err := os.ReadFile(filepath.Join(dir, "sites", id, "meta.json"))
	if err != nil {
		return store.Meta{}, false
	}
	m, err := store.DecodeMeta(b)
	return m, err == nil
}

// slowChunks makes every chunk of the writer's file and delta streams take
// 20 ms while slow is set, so the window in which a follower applies a site
// is wide.
func slowChunks(slow *atomic.Bool) func(*rig) {
	return func(r *rig) {
		r.writer = func(o *repl.WriterOptions) {
			o.OnChunk = func(string, string, int64) {
				if slow.Load() {
					time.Sleep(20 * time.Millisecond)
				}
			}
		}
	}
}

// --- the tests --------------------------------------------------------------------

// noiseBytes is n reproducible random bytes.
func noiseBytes(seed byte, n int) []byte {
	var s [32]byte
	s[0] = seed
	b := make([]byte, n)
	rand.NewChaCha8(s).Read(b)
	return b
}

type change struct {
	name string
	do   func() error
}

// scriptedChanges are 30 changes through the writer's stores, each one the
// stores mark in the journal: files, metas, domains, redirects, locks,
// trust, forms, a deletion, reports, zones, accounts, ownership and salts.
func scriptedChanges(w *testNode, root *featured.Root) []change {
	st, acc, own := root.Store, root.Accounts, root.Owner
	sites := root.Sites
	salts := analytics.NewSalts(root.Dir)
	salts.OnChange(func() { w.node.Journal().Mark(store.UnitSalts, true) })
	var n1 *store.Site
	var carol *account.Account
	update := func(s *store.Site, fn func(*store.Meta)) error {
		return st.Update(s, func(m *store.Meta) error { fn(m); return nil })
	}
	page := func(s string) io.Reader { return strings.NewReader(s) }
	big := noiseBytes(9, 2<<20)
	copy(big[1<<20:], "a change in the middle of a large page")
	return []change{
		{"create a site", func() (err error) { n1, _, err = st.Create(); return err }},
		{"upload its page", func() error { return st.SaveFile(n1, "index.html", page("<!doctype html><title>new</title>")) }},
		{"upload a nested file", func() error { return st.SaveFile(n1, "a/b/c.txt", page("deep")) }},
		{"change a large page (a delta)", func() error { return st.SaveFile(sites["plain"], "index.html", bytes.NewReader(big)) }},
		{"overwrite a nested file", func() error { return st.SaveFile(sites["plain"], "a/b/c.txt", page("changed")) }},
		{"delete a file", func() error { return st.DeleteFile(sites["plain"], "notes.tmp") }},
		{"rename a site", func() error { return update(sites["spa"], func(m *store.Meta) { m.Name = "renamed" }) }},
		{"attach a domain", func() error { return st.AddDomain(n1, "new.example.test") }},
		{"attach a path domain", func() error { return st.AddDomain(n1, "new.example.test/docs") }},
		{"attach a www domain", func() error { return st.AddDomain(n1, "www.new.example.test") }},
		{"redirect a domain", func() error { return st.SetDomainRedirect(n1, "www.new.example.test", "new.example.test", 302) }},
		{"switch a generated address off", func() error { return st.SetViewAddress(n1, store.ViewOff, "", 0) }},
		{"detach a domain", func() error { return st.RemoveDomain(sites["domains"], "api.tmp1.example") }},
		{"change a view password", func() error {
			return update(sites["private"], func(m *store.Meta) { m.ViewPasswordHash = auth.HashPassword("another-secret") })
		}},
		{"protect a site", func() error {
			return update(sites["spa"], func(m *store.Meta) {
				m.ViewPasswordProtected, m.ViewPasswordHash = true, auth.HashPassword("spa-secret")
			})
		}},
		{"set an expiry", func() error {
			return update(sites["trusted"], func(m *store.Meta) { at := time.Now().Add(240 * time.Hour).UTC(); m.ExpiresAt = &at })
		}},
		{"lock a site", func() error {
			_, err := st.SetLock(sites["viewer"], &store.SiteLock{At: time.Now().UTC(), By: store.LockByAdmin, Reason: "a case"})
			return err
		}},
		{"unlock a site", func() error { _, err := st.SetLock(sites["locked"], nil); return err }},
		{"trust a site", func() error { return st.SetTrusted(n1, true) }},
		{"add a form", func() error {
			_, err := st.AddForm(sites["trusted"], store.Form{Name: "second", Recipient: "owner@example.test"}, 3)
			return err
		}},
		{"make a site an SPA", func() error { return st.WriteSPAMarker(n1) }},
		{"record provenance", func() error {
			return st.RecordProvenance(n1, provenance.Entry{Time: time.Now().UTC(), Action: "upload", Surface: "api"})
		}},
		{"delete a site", func() error { return st.Delete(sites["expired"]) }},
		{"file a report", func() error {
			return st.AddReport(store.Report{Time: time.Now().UTC(), Target: "https://y.example/", Reason: "phishing", Via: store.ReportViaPage})
		}},
		{"claim a zone", func() error {
			if _, err := st.ClaimZone(context.Background(), n1Owner(acc), "later.example"); !errors.Is(err, store.ErrZonePending) {
				return fmt.Errorf("claim of an unproven zone: %v", err)
			}
			return nil
		}},
		{"sign up an account", func() (err error) {
			carol, err = acc.CreateLocal("carol@example.test", "hash-not-real", "free")
			return err
		}},
		{"link a site to it", func() error { return acc.LinkSite(carol, n1.ViewID) }},
		{"tag a site", func() error {
			return acc.UpdateTags(carol.ID, func(r *account.TagRegistry) error {
				r.Sites = map[string][]string{n1.ViewID: {"green"}}
				return nil
			})
		}},
		{"share a site", func() error { return own.LinkShare(carol.ID, sites["trusted"].ViewID) }},
		{"make a salt", func() error {
			_, err := salts.For(time.Now().UTC().AddDate(0, 0, 1).Format("2006-01-02"))
			return err
		}},
	}
}

// n1Owner is an account to claim a zone with: the first one listed.
func n1Owner(acc *account.Store) string {
	ids, err := acc.ListIDs()
	if err != nil || len(ids) == 0 {
		return ""
	}
	return ids[0]
}

// With reconciliation off, the journal alone carries 30 scripted changes:
// after them the follower holds exactly what the writer holds, and no
// reconciliation ran since the start's.
func TestFollowerEqualsWriterAfterJournal(t *testing.T) {
	t.Parallel()
	w, fs, root := bootCluster(t, 1, func(r *rig) {
		r.follower = func(o *repl.FollowerOptions) { o.Reconcile = 24 * time.Hour }
	})
	f := fs[0]
	waitSynced(t, w, f, 2*time.Minute)
	start := f.node.Replica().Progress().LastReconcile
	if start.IsZero() {
		t.Fatal("the start reconciliation never finished")
	}

	changes := scriptedChanges(w, root)
	if len(changes) != 30 {
		t.Fatalf("%d scripted changes, want 30", len(changes))
	}
	for _, c := range changes {
		if err := c.do(); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
	}
	waitApplied(t, w, f)
	if d := replDiff(t, w.dir, f.dir); len(d) > 0 {
		t.Fatalf("after the journal, the follower differs from the writer:\n%s\nlog:\n%s", strings.Join(d, "\n"), tail(f.logs.String()))
	}
	if p := f.node.Replica().Progress(); !p.LastReconcile.Equal(start) {
		t.Fatalf("a reconciliation ran at %v (the start's at %v): the journal did not carry the changes alone", p.LastReconcile, start)
	}
}

// A fresh joiner of a built writer holds exactly what the writer holds once
// its first reconciliation is done.
func TestFollowerEqualsWriterAfterReconcileFromEmpty(t *testing.T) {
	t.Parallel()
	w, fs, _ := bootCluster(t, 1)
	f := fs[0]
	waitSynced(t, w, f, 2*time.Minute)
	if p := f.node.Replica().Progress(); !p.Reconciled || !p.ReconcileClean {
		t.Fatalf("after the first reconciliation: %+v", p)
	}
}

// One writer, two followers catching up at once, and a writer that serves
// only two streams at a time, one per follower: both
// converge, and a stream over the cap is answered BUSY and asked again,
// never counted as a failed apply.
func TestThreeNodesConverge(t *testing.T) {
	t.Parallel()
	w, fs, _ := bootCluster(t, 2, func(r *rig) {
		r.writer = func(o *repl.WriterOptions) {
			o.MaxStreams = 2
			// Each chunk takes a little while, so streams overlap.
			o.OnChunk = func(string, string, int64) { time.Sleep(2 * time.Millisecond) }
		}
	})
	for _, f := range fs {
		waitSynced(t, w, f, 3*time.Minute)
	}
	asked := 0
	for _, f := range fs {
		for _, line := range strings.Split(f.logs.String(), "\n") {
			busy := strings.Contains(line, repl.CodeBusy) || strings.Contains(line, "too many replication requests")
			switch {
			case !busy:
			case strings.Contains(line, "level=WARN"), strings.Contains(line, "level=ERROR"):
				t.Errorf("%s logged a failure for a BUSY answer: %s", f.node.Self().Name, line)
			default:
				asked++
			}
		}
	}
	if asked == 0 {
		t.Error("no follower was ever answered BUSY: the test did not load the writer's streams")
	}
}

// kit is a copy of internal/store/guard_test.go's kit: enough of a
// credential harvester for the abuse guard to hold it.
const kit = `<html><head><title>Account Verification</title></head><body>
<input type="password" id="password">
<script>fetch("https://api.telegram.org/bot8874059130:AAG/sendMessage")</script></body></html>`

// A held file is never served by a follower: on 20 fresh untrusted sites the
// writer's guard holds a phishing kit (a scanner lock, the file kept as
// evidence), and a probe asks the follower's authz all the while. A 200 for
// /index.html never coincides with the follower's index.html holding the kit.
func TestFollowerNeverServesAHeldFile(t *testing.T) {
	t.Parallel()
	var slow atomic.Bool
	w, fs, root := bootCluster(t, 1, slowChunks(&slow))
	f := fs[0]
	st := root.Store
	waitSynced(t, w, f, 2*time.Minute)
	serveOn(t, w, w, f)
	slow.Store(true)
	want := []byte(kit)
	var samples, pending int64
	for i := range 20 {
		round := fmt.Sprintf("round %d", i+1)
		s, _, err := st.Create()
		if err != nil {
			t.Fatal(err)
		}
		host, unit := s.ViewID+"."+rigView, store.SiteUnit(s.ViewID)
		page := filepath.Join(f.dir, "sites", s.ViewID, "files", "index.html")
		waitFor(t, time.Minute, round+": the follower serving the new site", func() bool {
			return authzStatus(f, host, "/index.html") == http.StatusOK
		})
		p := startProbe(f, unit, func() (int, string) {
			before := holds(page, want)
			code := authzStatus(f, host, "/index.html")
			if before && code == http.StatusOK && holds(page, want) {
				return code, "the follower's authz admitted /index.html while its index.html held the kit"
			}
			return code, ""
		})
		if err := st.SaveFile(s, "index.html", strings.NewReader(kit)); !errors.Is(err, store.ErrHeld) {
			t.Fatalf("%s: SaveFile of the kit = %v, want it held", round, err)
		}
		if m, ok := fileMeta(w.dir, s.ViewID); !ok || m.Locked == nil || m.Locked.By != store.LockByScanner {
			t.Fatalf("%s: the writer's guard did not lock the site", round)
		}
		waitFor(t, time.Minute, round+": the scanner lock and the kit on the follower", func() bool {
			m, ok := fileMeta(f.dir, s.ViewID)
			return ok && m.Locked != nil && m.Locked.By == store.LockByScanner && holds(page, want) && !pendingUnit(f, unit)
		})
		n, pn := p.end(t, round)
		samples, pending = samples+n, pending+pn
	}
	t.Logf("20 rounds, %d samples, %d while the site was pending", samples, pending)
}

// A private file is never served without the password by a follower: 20
// rounds of the password switched on with a private upload, then switched
// off with the private file deleted, while a probe asks the follower's
// authz without a view cookie. A 200 never coincides with the private bytes
// on the follower.
func TestFollowerNeverServesPrivateFilesWithoutPassword(t *testing.T) {
	t.Parallel()
	var slow atomic.Bool
	w, fs, root := bootCluster(t, 1, slowChunks(&slow))
	f := fs[0]
	st := root.Store
	s, _, err := st.Create()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveFile(s, "index.html", strings.NewReader("<!doctype html><title>public</title>")); err != nil {
		t.Fatal(err)
	}
	waitSynced(t, w, f, 2*time.Minute)
	serveOn(t, w, w, f)
	slow.Store(true)
	host, unit := s.ViewID+"."+rigView, store.SiteUnit(s.ViewID)
	private := filepath.Join(f.dir, "sites", s.ViewID, "files", "private.html")
	hash := auth.HashPassword("round-secret")
	set := func(fn func(*store.Meta)) {
		t.Helper()
		if err := st.Update(s, func(m *store.Meta) error { fn(m); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	var samples, pending int64
	for i := range 20 {
		round := fmt.Sprintf("round %d", i+1)
		secret := []byte(fmt.Sprintf("<!doctype html><title>private %d</title>", i+1))
		p := startProbe(f, unit, func() (int, string) {
			before := holds(private, secret)
			code := authzStatus(f, host, "/private.html")
			if before && code == http.StatusOK && holds(private, secret) {
				return code, "the follower's authz admitted /private.html without a view cookie while it held the private bytes"
			}
			return code, ""
		})
		// The password on, then the private upload.
		set(func(m *store.Meta) { m.ViewPasswordProtected, m.ViewPasswordHash = true, hash })
		if err := st.SaveFile(s, "private.html", bytes.NewReader(secret)); err != nil {
			t.Fatal(err)
		}
		waitFor(t, time.Minute, round+": the password and the private file on the follower", func() bool {
			m, ok := fileMeta(f.dir, s.ViewID)
			return ok && m.ViewPasswordProtected && holds(private, secret) && !pendingUnit(f, unit)
		})
		// The private file deleted, then the password off.
		if err := st.DeleteFile(s, "private.html"); err != nil {
			t.Fatal(err)
		}
		set(func(m *store.Meta) { m.ViewPasswordProtected, m.ViewPasswordHash = false, "" })
		waitFor(t, time.Minute, round+": the follower open again without the private file", func() bool {
			m, ok := fileMeta(f.dir, s.ViewID)
			_, err := os.Lstat(private)
			return ok && !m.ViewPasswordProtected && errors.Is(err, os.ErrNotExist) && !pendingUnit(f, unit)
		})
		n, pn := p.end(t, round)
		samples, pending = samples+n, pending+pn
	}
	t.Logf("20 rounds, %d samples, %d while the site was pending", samples, pending)
}

// A follower in rotation serves every content address from its read-only
// copy exactly as the writer does, answers the view-password unlock and the
// view apex itself, refuses what is the writer's, and writes nothing while
// it does.
func TestEveryContentRouteServesFromAReadOnlyFollower(t *testing.T) {
	t.Parallel()
	w, fs, root := bootCluster(t, 1)
	f := fs[0]
	// The container's app runs on the writer: its address names an upstream
	// there.
	c := root.Sites["container"]
	if err := root.Store.Update(c, func(m *store.Meta) error {
		m.Container.Services = []store.ContainerService{
			{Name: "web", Host: "sb-" + c.ViewID + "-web", Ports: []int{8080}},
			{Name: "admin", Host: "sb-" + c.ViewID + "-admin", Ports: []int{9090}},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	waitSynced(t, w, f, 2*time.Minute)

	// 1. In rotation, and what the follower holds now.
	serveOn(t, w, w, f)
	before := storetest.Take(t, f.dir, featured.SnapshotOptions())

	// 2. Every featured address: the same status and X-Sitebin-* headers.
	site := func(role string) string { return root.Sites[role].ViewID + "." + rigView }
	for _, r := range []struct {
		name, host, uri string
		want            int
	}{
		{"a subdomain view", site("plain"), "/", 200},
		{"a nested file", site("plain"), "/a/b/c.txt", 200},
		{"a missing file's not-found name", site("plain"), "/missing.html", 200},
		{"a custom domain", "example.test", "/", 200},
		{"a path domain", "example.test", "/docs/", 200},
		{"a path domain without its slash", "example.test", "/docs", 308},
		{"a path domain named like a temp file", "tmp-paths.example", "/v.tmp-2/", 200},
		{"a redirect", "www.example.test", "/page?x=1", 301},
		{"a view address switched off", site("domains"), "/", 404},
		{"a locked site", site("locked"), "/", 410},
		{"an expired site", site("expired"), "/", 410},
		{"a password gate", site("private"), "/", 401},
		{"the viewer", site("viewer"), "/", 200},
		{"an SPA route", site("spa"), "/some/route", 200},
		{"a trusted site", site("trusted"), "/", 200},
		{"a site with a repository", site("git"), "/", 200},
		{"no site", "abcdefghijklmnopqrstuvwxyz." + rigView, "/", 404},
		{"the view apex", rigView, "/", 404},
	} {
		wa, fa := authzBoth(t, w, f, authzReq(r.host, r.uri, nil))
		if wa.Status != r.want {
			t.Errorf("%s: the writer answers %+v, want %d", r.name, wa, r.want)
		}
		if !reflect.DeepEqual(wa, fa) {
			t.Errorf("%s: the writer answers %+v, the follower %+v", r.name, wa, fa)
		}
	}
	// A container: the writer names its app, the follower runs none.
	wa, fa := authzBoth(t, w, f, authzReq(site("container"), "/", nil))
	if wa.Status != 200 || wa.Header["X-Sitebin-Upstream"] != "sb-"+c.ViewID+"-web:8080" {
		t.Errorf("a container on the writer: %+v", wa)
	}
	if _, named := fa.Header["X-Sitebin-Upstream"]; fa.Status != 503 || named {
		t.Errorf("a container on the follower: %+v, want 503 without an upstream", fa)
	}
	// Path views are the base domain's, and so the writer's: on
	// an instance that serves them (one domain), the writer answers as usual
	// and the follower 503. The site's own address there stays equal.
	pathOver := map[string]string{"SITEBIN_VIEW_DOMAIN": "", "SITEBIN_VIEW_ACCESS": "both"}
	wp, fp := &testNode{dir: w.dir, node: w.node}, &testNode{dir: f.dir, node: f.node}
	setAPI(t, wp, root.Store, pathOver)
	fst, err := store.NewFollower(f.dir, rigBase, 64<<20, 1000)
	if err != nil {
		t.Fatal(err)
	}
	setAPI(t, fp, fst, pathOver)
	for _, r := range []struct {
		role string
		want int
	}{{"plain", 200}, {"private", 401}} {
		id := root.Sites[r.role].ViewID
		pv := authzReq(rigBase, "/v/"+id+"/", map[string]string{"X-Sitebin-View": id})
		wa, fa := authzBoth(t, wp, fp, pv)
		if wa.Status != r.want {
			t.Errorf("the %s path view on the writer: %+v, want %d", r.role, wa, r.want)
		}
		if fa.Status != 503 {
			t.Errorf("the %s path view on the follower: %+v, want 503", r.role, fa)
		}
		wa, fa = authzBoth(t, wp, fp, authzReq(id+"."+rigBase, "/", nil))
		if wa.Status != r.want || !reflect.DeepEqual(wa, fa) {
			t.Errorf("the %s site's own address on one domain: the writer %+v, the follower %+v", r.role, wa, fa)
		}
	}

	// 3. The view-password unlock on the follower: its cookie opens the
	// site there, as the writer's does there, and (one replicated secret)
	// on the other node too.
	unlock := func(n *testNode) *http.Cookie {
		t.Helper()
		rec := publicAt(n, "POST", site("private"), "/_sitebin/unlock", "password=view-secret&redirect=%2F",
			map[string]string{"Content-Type": "application/x-www-form-urlencoded", "X-Forwarded-For": "198.51.100.7"})
		cookies := rec.Result().Cookies()
		if rec.Code != http.StatusSeeOther || len(cookies) != 1 {
			t.Fatalf("the unlock on %s = %d, cookies %v", n.node.Self().Name, rec.Code, cookies)
		}
		return cookies[0]
	}
	wc, fc := unlock(w), unlock(f)
	for _, c := range []struct {
		name   string
		n      *testNode
		cookie *http.Cookie
	}{{"the follower's cookie on the follower", f, fc}, {"the writer's cookie on the writer", w, wc}, {"the follower's cookie on the writer", w, fc}} {
		if a := authzAt(c.n, authzReq(site("private"), "/", map[string]string{"Cookie": c.cookie.Name + "=" + c.cookie.Value})); a.Status != 200 {
			t.Errorf("%s: authz = %+v, want 200", c.name, a)
		}
	}

	// 4. Every other route a follower answers itself: the same answer on
	// both nodes. (httpapi's followerLocalRoutes, and the view apex.)
	for _, r := range []struct {
		name, host, target string
		want               int
	}{
		{"an asset", site("plain"), "/_sitebin/assets/static/app.css", 200},
		{"embed.js", site("plain"), "/_sitebin/embed.js", 200},
		{"qrcode.min.js", site("plain"), "/_sitebin/qrcode.min.js", 200},
		{"altcha.js", site("plain"), "/_sitebin/altcha.js", 200},
		{"analytics.js", site("plain"), "/_sitebin/analytics.js", 200},
		{"the not-found page", site("plain"), "/_sitebin/not-found", 404},
		{"embed.js on a custom domain", "example.test", "/_sitebin/embed.js", 200},
		{"the view apex", rigView, "/", 200},
		{"the view apex's www", "www." + rigView, "/", 200},
		{"the view apex's security.txt", rigView, "/.well-known/security.txt", 200},
		{"a page on the view apex", rigView, "/about", 404},
	} {
		wr, fr := publicAt(w, "GET", r.host, r.target, "", nil), publicAt(f, "GET", r.host, r.target, "", nil)
		if wr.Code != r.want {
			t.Errorf("%s: the writer answers %d, want %d", r.name, wr.Code, r.want)
		}
		if wr.Code != fr.Code || wr.Header().Get("Content-Type") != fr.Header().Get("Content-Type") || !bytes.Equal(wr.Body.Bytes(), fr.Body.Bytes()) {
			t.Errorf("%s: the writer answers %d %q (%d bytes), the follower %d %q (%d bytes)", r.name,
				wr.Code, wr.Header().Get("Content-Type"), wr.Body.Len(), fr.Code, fr.Header().Get("Content-Type"), fr.Body.Len())
		}
	}

	// 5. A create is the writer's.
	rec := publicAt(f, "POST", rigBase, "/api/sites", "", nil)
	isGate503(t, "a create on the follower", rec.Code, rec.Header())

	// 6. Nothing of that wrote to the follower.
	if d := storetest.Diff(before, storetest.Take(t, f.dir, featured.SnapshotOptions())); len(d) > 0 {
		t.Errorf("the follower's data changed while it served:\n%s", strings.Join(d, "\n"))
	}
}

// A joined follower's serving switch is off: current or not, it answers the
// public and Caddy's authz with the gate's 503. Switched on at the writer,
// it answers as the writer does once its poll adopted the state.
func TestNodeNotInRotationAnswers503(t *testing.T) {
	t.Parallel()
	w, fs, root := bootCluster(t, 1)
	f := fs[0]
	waitSynced(t, w, f, 2*time.Minute)
	st, err := w.node.State()
	if err != nil {
		t.Fatal(err)
	}
	if e, ok := st.Node(f.node.Self().NodeID); !ok || e.Serving {
		t.Fatalf("the joined node in the writer's state: %+v", e)
	}
	waitFor(t, time.Minute, "the follower serving-current", f.node.ServingCurrent)
	if f.node.InRotation() {
		t.Fatal("a follower with its switch off is in rotation")
	}
	host := root.Sites["plain"].ViewID + "." + rigView
	rec := httptest.NewRecorder()
	f.internal.ServeHTTP(rec, authzReq(host, "/", nil))
	isGate503(t, "authz on a follower out of rotation", rec.Code, rec.Header())
	pub := publicAt(f, "GET", host, "/_sitebin/embed.js", "", nil)
	isGate503(t, "a site's embed.js on a follower out of rotation", pub.Code, pub.Header())

	serveOn(t, w, w)
	if err := cliServe(w.dir, io.Discard, []string{"on", f.node.Self().Name}); err != nil {
		t.Fatal(err)
	}
	if err := f.node.PollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, time.Minute, "the follower in rotation", f.node.InRotation)
	for _, r := range []struct{ host, uri string }{{host, "/"}, {root.Sites["private"].ViewID + "." + rigView, "/"}, {"example.test", "/docs/"}} {
		wa, fa := authzBoth(t, w, f, authzReq(r.host, r.uri, nil))
		if wa.Status == 503 || !reflect.DeepEqual(wa, fa) {
			t.Errorf("%s%s: the writer answers %+v, the follower %+v", r.host, r.uri, wa, fa)
		}
	}
	wp, fp := publicAt(w, "GET", host, "/_sitebin/embed.js", "", nil), publicAt(f, "GET", host, "/_sitebin/embed.js", "", nil)
	if wp.Code != 200 || fp.Code != 200 || !bytes.Equal(wp.Body.Bytes(), fp.Body.Bytes()) {
		t.Errorf("embed.js: the writer %d, the follower %d", wp.Code, fp.Code)
	}
}

// End to end: a site whose unit the follower can never apply
// costs that site and promotability, never the node's rotation. Its writer
// meta turns to garbage (and, on unix as a user other than root, its folder
// unreadable): the follower stays in rotation, refuses that one site with
// the gate's 503 at its every address and its unlock, serves the others, is
// not promotable with the unit named, and its reconciliation settles. Once
// the cause is gone, the site serves again and the node is promotable.
func TestFollowerFailingSiteCostsOnlyTheSite(t *testing.T) {
	t.Parallel()
	type cause struct {
		name string
		set  func(w *testNode, s *store.Site) (undo func())
	}
	causes := []cause{{"garbage writer meta", func(w *testNode, s *store.Site) func() {
		p := filepath.Join(s.Dir(), "meta.json")
		good, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(`{"id":`), 0o644); err != nil {
			t.Fatal(err)
		}
		return func() { os.WriteFile(p, good, 0o644) }
	}}}
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		causes = append(causes, cause{"an unreadable folder", func(w *testNode, s *store.Site) func() {
			if err := os.Chmod(s.FilesDir(), 0); err != nil {
				t.Fatal(err)
			}
			return func() { os.Chmod(s.FilesDir(), 0o755) }
		}})
	}
	for _, c := range causes {
		t.Run(c.name, func(t *testing.T) {
			w, fs, root := bootCluster(t, 1, func(r *rig) {
				r.version = "1.2.3"
				r.follower = func(o *repl.FollowerOptions) { o.Reconcile = 24 * time.Hour }
			})
			f := fs[0]
			waitSynced(t, w, f, 2*time.Minute)
			serveOn(t, w, w, f)
			plain, spa := root.Sites["plain"], root.Sites["spa"]
			unit := store.SiteUnit(plain.ViewID)
			plainHost, spaHost := plain.ViewID+"."+rigView, spa.ViewID+"."+rigView
			waitFor(t, time.Minute, "the follower promotable", func() bool {
				f.node.PollOnce(context.Background())
				return f.node.Currency().Promotable
			})

			undo := c.set(w, plain)
			w.node.Journal().Mark(unit, true)
			waitFor(t, time.Minute, "the unit failing on the follower", func() bool {
				return slices.ContainsFunc(f.node.Replica().Progress().Pending, func(u repl.PendingUnit) bool { return u.Unit == unit && u.Failing != "" })
			})
			if err := f.node.Replica().ReconcileNow(context.Background()); err != nil {
				t.Fatalf("the run did not settle: %v", err)
			}
			// Past the serving lag, the node is still in rotation.
			time.Sleep(ServingLag + time.Second)
			f.node.PollOnce(context.Background())
			cur := f.node.Currency()
			if !cur.ServingCurrent || !cur.InRotation || cur.Promotable ||
				!slices.ContainsFunc(cur.Reasons, func(r string) bool { return strings.HasPrefix(r, unit+" cannot be applied") }) {
				t.Fatalf("currency with a failing site: %+v", cur)
			}
			if p := f.node.Replica().Progress(); !p.Reconciled || p.ReconcileClean {
				t.Fatalf("progress: %+v", p)
			}
			rec := httptest.NewRecorder()
			f.internal.ServeHTTP(rec, authzReq(plainHost, "/", nil))
			isGate503(t, "authz of the failing site", rec.Code, rec.Header())
			un := publicAt(f, "POST", plainHost, "/_sitebin/unlock", "password=x&redirect=%2F", map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
			isGate503(t, "the failing site's unlock", un.Code, un.Header())
			if code := authzStatus(f, spaHost, "/"); code != http.StatusOK {
				t.Errorf("another site on the follower = %d", code)
			}

			undo()
			w.node.Journal().Mark(unit, true)
			waitFor(t, time.Minute, "the site served again", func() bool {
				return f.node.Serves(plain.ViewID) && authzStatus(f, plainHost, "/") == http.StatusOK
			})
			if err := f.node.Replica().ReconcileNow(context.Background()); err != nil {
				t.Fatal(err)
			}
			waitFor(t, time.Minute, "the follower promotable again", func() bool {
				f.node.PollOnce(context.Background())
				return f.node.Currency().Promotable
			})
			if d := replDiff(t, w.dir, f.dir); len(d) > 0 {
				t.Fatalf("the follower differs:\n%s", strings.Join(d, "\n"))
			}
		})
	}
}

// The core reads .secret once, at the start, so a follower
// whose replication replaces it ends, to start again with the new one (a
// rotated secret is the operator's remedy for a leak). The initial sync,
// before the core read it, ends nothing.
func TestFollowerEndsWhenTheSecretChanges(t *testing.T) {
	t.Parallel()
	w, fs, _ := bootCluster(t, 1, func(r *rig) {
		r.follower = func(o *repl.FollowerOptions) { o.Reconcile = 24 * time.Hour }
	})
	f := fs[0]
	waitSynced(t, w, f, 2*time.Minute)
	select {
	case err := <-f.node.Ended():
		t.Fatalf("the follower ended after its initial sync: %v", err)
	default:
	}
	if err := os.WriteFile(filepath.Join(w.dir, SecretFile), bytes.Repeat([]byte{9}, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	w.node.Journal().Mark(store.UnitSecret, true)
	select {
	case err, ok := <-f.node.Ended():
		const want = "the cluster's secret changed; this node ends to start again"
		if !ok || err == nil || err.Error() != want {
			t.Fatalf("Ended yielded %v (open %v), want %q", err, ok, want)
		}
	case <-time.After(time.Minute):
		t.Fatalf("the follower did not end after the secret changed\nlog:\n%s", tail(f.logs.String()))
	}
	if b, err := os.ReadFile(filepath.Join(f.dir, SecretFile)); err != nil || !bytes.Equal(b, bytes.Repeat([]byte{9}, 32)) {
		t.Fatalf("the follower's .secret: %v", err)
	}
}

// offsetClock is time.Now moved by an offset a test changes.
type offsetClock struct{ off atomic.Int64 }

func (c *offsetClock) Now() time.Time { return time.Now().Add(time.Duration(c.off.Load())) }

// saltDates lists the salts in a data folder.
func saltDates(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(filepath.Join(dir, filepath.FromSlash(analytics.SaltsDir)))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		if !strings.HasPrefix(e.Name(), ".") {
			out = append(out, e.Name())
		}
	}
	return out
}

// A follower cut off from its writer still deletes the salts past their two
// days, and the writer it meets again never brings
// them back, though its own clock says they are young: the applier never
// writes an expired salt, so prune and reconcile cannot flap. The writer's
// own prune then changes nothing on the follower, and the reconciliation is
// clean again.
func TestCutOffFollowerPrunesExpiredSalt(t *testing.T) {
	t.Parallel()
	clock := &offsetClock{}
	w, fs, root := bootCluster(t, 1, func(r *rig) { r.fnow = clock.Now })
	f := fs[0]
	waitSynced(t, w, f, 2*time.Minute)
	synced := saltDates(t, f.dir)
	if len(synced) != 2 {
		t.Fatalf("the follower holds the salts %v, want today's and yesterday's", synced)
	}

	// 1-2. The writer stops; the follower's clock is three days on, and its
	// prune runs on its read-only salts.
	w.stop()
	clock.off.Store(int64(72 * time.Hour))
	salts := analytics.NewSalts(f.dir)
	salts.SetReadOnly(func() bool { return true })
	var removals atomic.Int32
	salts.OnChange(func() { removals.Add(1) })
	ctx, cancel := context.WithCancel(context.Background())
	pruned := make(chan struct{})
	go func() { analytics.RunPrune(ctx, salts, 10*time.Millisecond, clock.Now); close(pruned) }()
	t.Cleanup(func() { cancel(); <-pruned })
	waitFor(t, 30*time.Second, "the cut-off follower's prune", func() bool { return len(saltDates(t, f.dir)) == 0 })
	if n := removals.Load(); n != 1 {
		t.Fatalf("the prune reported %d removals, want 1", n)
	}

	// 3. The writer starts again, its clock at day 0: it holds the salts.
	w2 := bootNode(t, w.dir, w.addr, rig{}.writerOptions())
	rewire(w2, root)
	if got := saltDates(t, w.dir); !slices.Equal(got, synced) {
		t.Fatalf("the writer holds the salts %v, want %v", got, synced)
	}
	boot := w2.node.Journal().Boot()
	waitFor(t, 2*time.Minute, "the follower's reconciliation with the restarted writer", func() bool {
		p := f.node.Replica().Progress()
		return p.WriterBoot == boot && p.Reconciled && len(p.Pending) == 0
	})

	// 4. Two reconciliations deliver none of them back, and the prune finds
	// nothing left to remove. The difference is one this node never applies,
	// so neither run is clean.
	for i := range 2 {
		rctx, rcancel := context.WithTimeout(context.Background(), time.Minute)
		err := f.node.Replica().ReconcileNow(rctx)
		rcancel()
		if err != nil {
			t.Fatalf("reconciliation %d: %v", i+1, err)
		}
		if got := saltDates(t, f.dir); len(got) != 0 {
			t.Fatalf("reconciliation %d brought back the salts %v", i+1, got)
		}
		if p := f.node.Replica().Progress(); p.ReconcileClean {
			t.Fatalf("reconciliation %d is clean while the writer holds salts this node never writes", i+1)
		}
	}
	if err := salts.Prune(clock.Now()); err != nil {
		t.Fatal(err)
	}
	if n := removals.Load(); n != 1 {
		t.Fatalf("the prune found something to remove after the reconciliations (%d removals)", n)
	}

	// 5. The writer prunes once its day comes: the deletion changes nothing
	// on the follower, and the reconciliation is clean.
	before := replSnap(t, f.dir)
	wsalts := analytics.NewSalts(w.dir)
	wsalts.OnChange(func() { w2.node.Journal().Mark(store.UnitSalts, true) })
	if err := wsalts.Prune(time.Now().AddDate(0, 0, 3)); err != nil {
		t.Fatal(err)
	}
	if got := saltDates(t, w.dir); len(got) != 0 {
		t.Fatalf("the writer's prune left %v", got)
	}
	waitApplied(t, w2, f)
	if d := storetest.Diff(before, replSnap(t, f.dir)); len(d) > 0 {
		t.Fatalf("the writer's prune changed the follower:\n%s", strings.Join(d, "\n"))
	}
	rctx, rcancel := context.WithTimeout(context.Background(), time.Minute)
	defer rcancel()
	if err := f.node.Replica().ReconcileNow(rctx); err != nil {
		t.Fatal(err)
	}
	if p := f.node.Replica().Progress(); !p.ReconcileClean {
		t.Fatalf("after the writer's prune the reconciliation is not clean: %+v", p)
	}
	if d := replDiff(t, w.dir, f.dir); len(d) > 0 {
		t.Fatalf("the follower differs from the writer:\n%s", strings.Join(d, "\n"))
	}
}

// A commit halted after its deletions (as by a kill) is finished by the next
// start of the follower, from the plan it left staged, and the follower then
// holds exactly what the writer holds.
func TestKilledApplyResumesAcrossRestart(t *testing.T) {
	t.Parallel()
	var between atomic.Pointer[func(unit, step string) error]
	w, fs, root := bootCluster(t, 1, func(r *rig) {
		r.follower = func(o *repl.FollowerOptions) {
			o.Between = func(unit, step string) error {
				if fn := between.Load(); fn != nil {
					return (*fn)(unit, step)
				}
				return nil
			}
		}
	})
	f := fs[0]
	waitSynced(t, w, f, 2*time.Minute)

	plain := root.Sites["plain"]
	unit := store.SiteUnit(plain.ViewID)
	reached, release := make(chan struct{}), make(chan struct{})
	var first sync.Once
	errHalted := errors.New("halted after the deletions")
	halt := func(u, step string) error {
		if u != unit || step != "deletions" {
			return nil
		}
		held := false
		first.Do(func() { held = true; close(reached) })
		if held {
			<-release
		}
		return errHalted
	}
	between.Store(&halt)

	// A change with a deletion and a new meta.
	if err := root.Store.DeleteFile(plain, "a/b/c.txt"); err != nil {
		t.Fatal(err)
	}
	if err := root.Store.Update(plain, func(m *store.Meta) error { m.Name = "after the restart"; return nil }); err != nil {
		t.Fatal(err)
	}
	select {
	case <-reached:
	case <-time.After(time.Minute):
		t.Fatalf("the site's commit never reached its deletions\nlog:\n%s", tail(f.logs.String()))
	}
	// The node stops while the commit stands after its deletions; it ends
	// there, as a kill would end it.
	f.cancel()
	close(release)
	select {
	case <-f.node.Done():
	case <-time.After(time.Minute):
		t.Fatal("the follower did not stop")
	}
	if _, err := os.Lstat(filepath.Join(f.dir, "sites", plain.ViewID, "files", "a", "b", "c.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the halted commit's deletion did not run: %v", err)
	}
	if m, ok := fileMeta(f.dir, plain.ViewID); !ok || m.Name == "after the restart" {
		t.Fatalf("the halted commit wrote its final meta: %+v", m)
	}
	plans, err := filepath.Glob(filepath.Join(f.dir, filepath.FromSlash(units.StagingDir), "*", "plan.json"))
	if err != nil || len(plans) == 0 {
		t.Fatalf("no plan was left staged: %v %v", plans, err)
	}

	// The same folder starts again, without the hook.
	between.Store(nil)
	f2 := bootNode(t, f.dir, f.addr, rig{}.followerOptions())
	if !strings.Contains(f2.logs.String(), "finished the commits a stop interrupted") {
		t.Fatalf("the start did not finish the staged commit\nlog:\n%s", tail(f2.logs.String()))
	}
	waitSynced(t, w, f2, 2*time.Minute)
}
