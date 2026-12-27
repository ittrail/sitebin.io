//go:build ee

package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/store"
)

// --- the rig -----------------------------------------------------------------

// fakeClock moves only when a test moves it. It starts at the real time, so
// the certificates the nodes were issued are valid on it.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Now().Round(0)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// fakeProgress is a follower's progress a test sets, counting the calls. With
// a gate set, a call waits for the gate to close.
type fakeProgress struct {
	mu    sync.Mutex
	p     repl.Progress
	gate  chan struct{}
	calls atomic.Int64
}

func (f *fakeProgress) get() repl.Progress {
	f.calls.Add(1)
	f.mu.Lock()
	p, gate := f.p, f.gate
	f.mu.Unlock()
	if gate != nil {
		<-gate
	}
	return p
}

func (f *fakeProgress) set(fn func(p *repl.Progress)) {
	f.mu.Lock()
	fn(&f.p)
	f.mu.Unlock()
}

// currentProgress is a follower that is current in every respect at now.
func currentProgress(now time.Time) repl.Progress {
	return repl.Progress{
		Contact:        now.Add(-time.Second),
		Head:           journal.Position{Epoch: 1, Seq: 10},
		Applied:        journal.Position{Epoch: 1, Seq: 10},
		WriterBoot:     "boot",
		WriterFormat:   store.ServingFormat,
		Reconciled:     true,
		LastReconcile:  now.Add(-time.Minute),
		ReconcileClean: true,
	}
}

// openWriter makes a one-node cluster and opens it WITHOUT starting it: no
// listener and no poll loop, so nothing but the test touches it.
func openWriter(t *testing.T, name string, o Options) *testNode {
	t.Helper()
	dir := t.TempDir()
	if _, err := Init(dir, InitOptions{Name: name, Address: "127.0.0.1:7946", Version: o.Version, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if o.Logger == nil {
		o.Logger = quietLogger()
	}
	if o.fingerprint == nil {
		o.fingerprint = testFingerprint()
	}
	n, err := Open(dir, Config{}, o)
	if err != nil {
		t.Fatal(err)
	}
	return &testNode{dir: dir, node: n, stop: func() {}}
}

// openFollower lists a member on w, sets its serving switch in its own copy
// of the state, and opens it without starting it. Its configuration
// fingerprint is testFingerprint unless o names one, and it knows the
// writer's to be its own, as if it had polled the writer once.
func openFollower(t *testing.T, w *testNode, name string, serving bool, o Options) *Node {
	t.Helper()
	dir, id := listMember(t, w, name, "")
	rewriteState(t, dir, func(s *State) {
		for i := range s.Nodes {
			if s.Nodes[i].ID == id.NodeID {
				s.Nodes[i].Serving = serving
			}
		}
	})
	if o.Logger == nil {
		o.Logger = quietLogger()
	}
	if o.fingerprint == nil {
		o.fingerprint = testFingerprint()
	}
	n, err := Open(dir, Config{}, o)
	if err != nil {
		t.Fatal(err)
	}
	n.noteWriterFingerprint(w.node.Self().NodeID, n.Fingerprint())
	return n
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// checkCached: the hot path's answers agree with the fresh Currency.
func checkCached(t *testing.T, n *Node, c Currency) {
	t.Helper()
	if got := n.ServingCurrent(); got != c.ServingCurrent {
		t.Errorf("ServingCurrent() = %v, Currency says %v", got, c.ServingCurrent)
	}
	if got := n.Promotable(); got != c.Promotable {
		t.Errorf("Promotable() = %v, Currency says %v", got, c.Promotable)
	}
	if got := n.InRotation(); got != c.InRotation {
		t.Errorf("InRotation() = %v, Currency says %v", got, c.InRotation)
	}
}

// --- the rules ---------------------------------------------------------------

func TestFollowerCurrencyRules(t *testing.T) {
	site, site2, site3 := "site/"+ids.New(), "site/"+ids.New(), "site/"+ids.New()
	stats := site + "/stats"
	index := "index/domain-index/a.example"
	account := "account/" + ids.New()
	const none = "<none>" // a version the state does not hold
	newer := fmt.Sprintf("serving format %d is older than the writer's %d; update this node", store.ServingFormat, store.ServingFormat+1)
	type row struct {
		name         string
		mut          func(p *repl.Progress, now time.Time)
		self, writer string // versions; "" is 1.2.3
		off          bool   // the serving switch is off
		sc, pr, ir   bool
		reasons      []string
	}
	pend := func(unit string, age time.Duration, kind string) func(now time.Time) repl.PendingUnit {
		return func(now time.Time) repl.PendingUnit {
			u := repl.PendingUnit{Unit: unit, Seq: 11, Received: now.Add(-age)}
			switch kind {
			case "serving":
				u.Serving = true
			case "container":
				u.Serving, u.ContainerFiles = true, true
			case "stats":
				u.Stats = true
			case "failing", "failing missing":
				u.Serving, u.Failing, u.Missing = true, "WALK_FAILED", kind != "failing"
			case "missing":
				u.Serving, u.Missing = true, true
			}
			return u
		}
	}
	pending := func(us ...func(time.Time) repl.PendingUnit) func(p *repl.Progress, now time.Time) {
		return func(p *repl.Progress, now time.Time) {
			for _, u := range us {
				p.Pending = append(p.Pending, u(now))
			}
		}
	}
	rows := []row{
		{name: "current", sc: true, pr: true, ir: true},
		// With nothing pending, an applied position short of the head
		// is records not received yet (a second page, a head read after the
		// records): not promotable. With a unit pending, applied is only a
		// resume point.
		{name: "records not received yet", mut: func(p *repl.Progress, _ time.Time) {
			p.Head, p.Applied = journal.Position{Epoch: 1, Seq: 100}, journal.Position{Epoch: 1, Seq: 3}
		}, sc: true, ir: true, reasons: []string{"records not received yet"}},
		{name: "applied is only a resume point", mut: func(p *repl.Progress, now time.Time) {
			p.Head, p.Applied = journal.Position{Epoch: 1, Seq: 100}, journal.Position{Epoch: 1, Seq: 3}
			pending(pend(account, time.Second, ""))(p, now)
		}, sc: true, ir: true, reasons: []string{"1 changes not applied"}},
		{name: "applied at the head", mut: func(p *repl.Progress, _ time.Time) {
			p.Head, p.Applied = journal.Position{Epoch: 1, Seq: 100}, journal.Position{Epoch: 1, Seq: 100}
		}, sc: true, pr: true, ir: true},
		{name: "not reconciled", mut: func(p *repl.Progress, _ time.Time) { p.Reconciled = false },
			reasons: []string{"not reconciled since the start"}},
		// The writer started again, and the comparison with it still runs:
		// the node goes on serving what it served while the writer was away.
		{name: "compared again after the writer's restart", mut: func(p *repl.Progress, now time.Time) {
			p.Reconciled, p.KnownTo = false, now.Add(-20*time.Second)
		}, ir: true, reasons: []string{"not reconciled since the start"}},
		{name: "compared again, known to an hour ago", mut: func(p *repl.Progress, now time.Time) {
			p.Reconciled, p.KnownTo = false, now.Add(-time.Hour)
		}, ir: true, reasons: []string{"not reconciled since the start"}},
		{name: "compared again, known to more than an hour ago", mut: func(p *repl.Progress, now time.Time) {
			p.Reconciled, p.KnownTo = false, now.Add(-time.Hour-time.Second)
		}, reasons: []string{"not reconciled since the start"}},
		{name: "compared again, a difference late", mut: func(p *repl.Progress, now time.Time) {
			p.Reconciled, p.KnownTo = false, now.Add(-20*time.Second)
			pending(pend(site, 6*time.Second, "serving"))(p, now)
		}, reasons: []string{"not reconciled since the start", "1 changes not applied for more than 5 s", "1 changes not applied"}},
		{name: "compared again, switched off", off: true, mut: func(p *repl.Progress, now time.Time) {
			p.Reconciled, p.KnownTo = false, now.Add(-20*time.Second)
		}, reasons: []string{"not reconciled since the start", "serving switch is off"}},
		{name: "no answer yet", mut: func(p *repl.Progress, _ time.Time) { p.Contact = time.Time{} },
			reasons: []string{"no answer from the writer yet"}},
		{name: "a serving unit late", mut: pending(pend(index, 6*time.Second, "serving")),
			reasons: []string{"1 changes not applied for more than 5 s", "1 changes not applied"}},
		// A busy site's tighten waits as a pending serving unit; the
		// serving lag takes the node out of rotation.
		{name: "a busy site's tighten", mut: pending(pend(site, 6*time.Second, "serving")),
			reasons: []string{"1 changes not applied for more than 5 s", "1 changes not applied"}},
		{name: "a serving unit at exactly 5 s", mut: pending(pend(site, 5*time.Second, "serving")),
			reasons: []string{"1 changes not applied for more than 5 s", "1 changes not applied"}},
		{name: "a young serving unit", mut: pending(pend(site, 4*time.Second, "serving")),
			sc: true, ir: true, reasons: []string{"1 changes not applied"}},
		{name: "each rule counts its own units", mut: pending(
			pend(site, 6*time.Second, "serving"), pend(site2, 10*time.Second, "serving"), pend(site3, time.Second, "serving"),
			pend(stats, time.Minute, "stats"), pend("site/"+ids.New(), time.Minute, "container")),
			reasons: []string{"2 changes not applied for more than 5 s", "3 changes not applied"}},
		{name: "container files count as applied for serving", mut: pending(pend(site, 10*time.Minute, "container")),
			sc: true, pr: true, ir: true},
		// m3: a secret this node cannot get stays late, failing or not: with
		// the old secret it would accept view cookies the writer no longer
		// signs.
		{name: "a failing secret stays late", mut: pending(pend(store.UnitSecret, 6*time.Second, "failing")),
			reasons: []string{"1 changes not applied for more than 5 s", "secret cannot be applied: WALK_FAILED"}},
		// Unchanged: a failing site costs the site and promotability,
		// never the rotation.
		{name: "a failing site stays in rotation", mut: pending(pend(site, 6*time.Second, "failing")),
			sc: true, ir: true, reasons: []string{site + " cannot be applied: WALK_FAILED"}},
		{name: "container data late", mut: pending(pend(site, 15*time.Minute, "container")),
			sc: true, ir: true, reasons: []string{"container data more than 15 minutes behind: " + site}},
		{name: "a first copy on its way", mut: pending(pend(site, 4*time.Second, "missing"), pend(site2, time.Second, "serving")),
			sc: true, ir: true, reasons: []string{"2 changes not applied", site + " is not here yet"}},
		{name: "a first copy that is late", mut: pending(pend(site, 6*time.Second, "missing")),
			reasons: []string{"1 changes not applied for more than 5 s", "1 changes not applied", site + " is not here yet"}},
		{name: "a first copy that keeps failing is named once", mut: pending(pend(site, 6*time.Second, "failing missing")),
			sc: true, ir: true, reasons: []string{site + " cannot be applied: WALK_FAILED"}},
		{name: "young statistics", mut: pending(pend(stats, 4*time.Minute, "stats")),
			sc: true, pr: true, ir: true},
		{name: "statistics late", mut: pending(pend(stats, 5*time.Minute, "stats")),
			sc: true, ir: true, reasons: []string{"statistics more than 5 minutes behind"}},
		{name: "a bulk unit", mut: pending(pend(account, time.Second, "")),
			sc: true, ir: true, reasons: []string{"1 changes not applied"}},
		{name: "not clean", mut: func(p *repl.Progress, _ time.Time) { p.ReconcileClean = false },
			sc: true, ir: true, reasons: []string{"the last reconciliation is not clean"}},
		{name: "the writer's serving format is newer", mut: func(p *repl.Progress, _ time.Time) { p.WriterFormat = store.ServingFormat + 1 },
			reasons: []string{newer}},
		{name: "an older version", self: "1.2.3", writer: "1.10.0",
			sc: true, ir: true, reasons: []string{"version 1.2.3 is older than the writer's 1.10.0"}},
		{name: "a newer version", self: "1.10.0", writer: "1.2.3", sc: true, pr: true, ir: true},
		{name: "the same version, one with v", self: "v1.2.3", writer: "1.2.3", sc: true, pr: true, ir: true},
		{name: "own version unknown", self: "dev",
			sc: true, ir: true, reasons: []string{"version unknown"}},
		{name: "the writer's version unknown", writer: none,
			sc: true, ir: true, reasons: []string{"version unknown"}},
		{name: "serving switch off", off: true,
			sc: true, pr: true, reasons: []string{"serving switch is off"}},
		// Promotable needs a contact at most a minute old; rotation
		// keeps StaleAfter.
		{name: "a contact 59 s ago", mut: func(p *repl.Progress, now time.Time) { p.Contact = now.Add(-59 * time.Second) },
			sc: true, pr: true, ir: true},
		{name: "a contact exactly 60 s ago", mut: func(p *repl.Progress, now time.Time) { p.Contact = now.Add(-60 * time.Second) },
			sc: true, pr: true, ir: true},
		{name: "a contact 61 s ago: serving and in rotation, not promotable", mut: func(p *repl.Progress, now time.Time) { p.Contact = now.Add(-61 * time.Second) },
			sc: true, ir: true, reasons: []string{"no contact with the writer for 1m1s; promotable cannot be known"}},
		{name: "no contact for an hour and a minute", mut: func(p *repl.Progress, now time.Time) { p.Contact = now.Add(-61 * time.Minute) },
			sc: true, reasons: []string{"no contact with the writer for 1h1m0s; promotable cannot be known", "no contact with the writer for 1h1m0s"}},
		{name: "a contact exactly an hour ago", mut: func(p *repl.Progress, now time.Time) { p.Contact = now.Add(-time.Hour) },
			sc: true, ir: true, reasons: []string{"no contact with the writer for 1h0m0s; promotable cannot be known"}},
		{name: "rotation's reasons in order", off: true, mut: func(p *repl.Progress, now time.Time) { p.Contact = now.Add(-2 * time.Hour) },
			sc: true, reasons: []string{"no contact with the writer for 2h0m0s; promotable cannot be known", "serving switch is off", "no contact with the writer for 2h0m0s"}},
		{name: "the out-of-contact reason comes right after serving's", self: "1.2.3", writer: "1.10.0",
			mut: func(p *repl.Progress, now time.Time) {
				p.Reconciled, p.ReconcileClean, p.Contact = false, false, now.Add(-61*time.Second)
				pending(pend(site, 6*time.Second, "serving"), pend(stats, 6*time.Minute, "stats"), pend(account, time.Second, ""))(p, now)
			},
			reasons: []string{
				"not reconciled since the start",
				"1 changes not applied for more than 5 s",
				"no contact with the writer for 1m1s; promotable cannot be known",
				"statistics more than 5 minutes behind",
				"2 changes not applied",
				"the last reconciliation is not clean",
				"version 1.2.3 is older than the writer's 1.10.0",
			}},
		{name: "every reason in order", self: "1.2.3", writer: "1.10.0", off: true,
			mut: func(p *repl.Progress, now time.Time) {
				p.Reconciled, p.ReconcileClean, p.Contact = false, false, time.Time{}
				p.WriterFormat = store.ServingFormat + 1
				pending(pend(site, 6*time.Second, "serving"), pend(stats, 6*time.Minute, "stats"),
					pend(site2, 16*time.Minute, "container"), pend(account, time.Second, ""))(p, now)
			},
			reasons: []string{
				"not reconciled since the start",
				"no answer from the writer yet",
				"1 changes not applied for more than 5 s",
				newer,
				"statistics more than 5 minutes behind",
				"container data more than 15 minutes behind: " + site2,
				"2 changes not applied",
				"the last reconciliation is not clean",
				"version 1.2.3 is older than the writer's 1.10.0",
				"serving switch is off",
			}},
	}
	version := func(v string) string {
		switch v {
		case "":
			return "1.2.3"
		case none:
			return ""
		}
		return v
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			clk := newFakeClock()
			w := openWriter(t, "w", Options{Version: version(r.writer)})
			n := openFollower(t, w, "f", !r.off, Options{Version: version(r.self), Now: clk.Now})
			// Its Caddy listens, as a running node's does: the rotation it
			// reports follows its /serve, which answers 503 until then.
			n.EdgeReady()
			fp := &fakeProgress{p: currentProgress(clk.Now())}
			if r.mut != nil {
				fp.set(func(p *repl.Progress) { r.mut(p, clk.Now()) })
			}
			n.progress = fp.get
			c := n.Currency()
			if c.Role != "follower" || c.ServingCurrent != r.sc || c.Promotable != r.pr || c.InRotation != r.ir {
				t.Errorf("role %q serving-current %v promotable %v in rotation %v, want follower %v %v %v",
					c.Role, c.ServingCurrent, c.Promotable, c.InRotation, r.sc, r.pr, r.ir)
			}
			if !slices.Equal(c.Reasons, r.reasons) {
				t.Errorf("reasons\n got %q\nwant %q", c.Reasons, r.reasons)
			}
			checkCached(t, n, c)
		})
	}
}

// A unit that keeps failing costs promotability, named, never the
// serving lag: the node stays serving-current and in rotation however long
// it has failed (its site is refused per site, by Serves). Past five, the
// rest are counted.
func TestFailingUnitsCostPromotabilityOnly(t *testing.T) {
	clk := newFakeClock()
	w := openWriter(t, "w", Options{Version: "1.2.3"})
	n := openFollower(t, w, "f", true, Options{Version: "1.2.3", Now: clk.Now})
	// Its Caddy listens, as a running node's does: the rotation it
	// reports follows its /serve, which answers 503 until then.
	n.EdgeReady()
	fp := &fakeProgress{p: currentProgress(clk.Now())}
	n.progress = fp.get
	failing := func(names ...string) {
		fp.set(func(p *repl.Progress) {
			p.Pending = nil
			for i, name := range names {
				p.Pending = append(p.Pending, repl.PendingUnit{Unit: name, Seq: 11, Received: clk.Now().Add(-time.Hour),
					Serving: !strings.HasSuffix(name, "/stats"), Stats: strings.HasSuffix(name, "/stats"),
					Failing: []string{"the writer cannot read it", "the applier refuses it"}[i%2]})
			}
		})
	}
	site, stats := "site/aaaaaaaaaaaaaaaaaaaaaaaaaa", "site/bbbbbbbbbbbbbbbbbbbbbbbbbb/stats"
	failing(site, stats)
	c := n.Currency()
	want := []string{site + " cannot be applied: the writer cannot read it", stats + " cannot be applied: the applier refuses it"}
	if !c.ServingCurrent || !c.InRotation || c.Promotable || !slices.Equal(c.Reasons, want) {
		t.Fatalf("two failing units: serving-current %v in rotation %v promotable %v reasons %q", c.ServingCurrent, c.InRotation, c.Promotable, c.Reasons)
	}
	var many []string
	for i := range 7 {
		many = append(many, fmt.Sprintf("site/%c%s", 'a'+i, strings.Repeat("a", 25)))
	}
	failing(many...)
	c = n.Currency()
	if !c.InRotation || c.Promotable || len(c.Reasons) != 6 || c.Reasons[5] != "2 more units cannot be applied" ||
		!strings.HasPrefix(c.Reasons[0], many[0]+" cannot be applied: ") {
		t.Fatalf("seven failing units: in rotation %v promotable %v reasons %q", c.InRotation, c.Promotable, c.Reasons)
	}
}

// The sites a node lacks, and those whose container data is late, are named as
// the units that keep failing are: five, and how many more. An emergency
// promotion lists what is missing (lackReason), a refused switch asks to try
// again (pendingReason).
func TestSitesAreNamedUpToABound(t *testing.T) {
	clk := newFakeClock()
	w := openWriter(t, "w", Options{Version: "1.2.3"})
	n := openFollower(t, w, "f", true, Options{Version: "1.2.3", Now: clk.Now})
	n.EdgeReady()
	fp := &fakeProgress{p: currentProgress(clk.Now())}
	n.progress = fp.get
	var many []string
	for i := range 7 {
		many = append(many, fmt.Sprintf("site/%c%s", 'g'-i, strings.Repeat("a", 25)))
	}
	reasons := func(u repl.PendingUnit) []string {
		fp.set(func(p *repl.Progress) {
			p.Pending = nil
			for _, name := range many {
				u.Unit, u.Seq, u.Serving = name, 11, true
				p.Pending = append(p.Pending, u)
			}
		})
		return n.Currency().Reasons
	}
	slices.Sort(many)
	want := []string{"7 changes not applied"}
	for _, name := range many[:5] {
		want = append(want, name+" is not here yet")
	}
	want = append(want, "2 more not here yet")
	got := reasons(repl.PendingUnit{Received: clk.Now(), Missing: true})
	if !slices.Equal(got, want) {
		t.Errorf("seven sites that are not here:\n got %q\nwant %q", got, want)
	}
	for i, r := range got {
		if lackReason(r) != (i > 0) || !pendingReason(r) {
			t.Errorf("%q: lacks %v, pending %v", r, lackReason(r), pendingReason(r))
		}
	}
	got = reasons(repl.PendingUnit{Received: clk.Now().Add(-time.Hour), ContainerFiles: true})
	if want := []string{"container data more than 15 minutes behind: " + strings.Join(many[:5], ", ") + ", 2 more"}; !slices.Equal(got, want) {
		t.Errorf("seven late containers:\n got %q\nwant %q", got, want)
	}
	if lackReason(got[0]) || pendingReason(got[0]) {
		t.Errorf("%q: lacks %v, pending %v", got[0], lackReason(got[0]), pendingReason(got[0]))
	}
}

// Head and Applied are informational; Behind counts the pending units and
// Lag is the age of the oldest of them by receipt.
func TestFollowerCurrencyFigures(t *testing.T) {
	clk := newFakeClock()
	w := openWriter(t, "w", Options{Version: "1.2.3"})
	n := openFollower(t, w, "f", true, Options{Version: "1.2.3", Now: clk.Now})
	fp := &fakeProgress{p: currentProgress(clk.Now())}
	n.progress = fp.get

	c := n.Currency()
	if c.Behind != 0 || c.Lag != 0 || c.Head != 10 || c.Applied != 10 || !c.LastContact.Equal(clk.Now().Add(-time.Second)) {
		t.Errorf("nothing pending: %+v", c)
	}
	now := clk.Now()
	fp.set(func(p *repl.Progress) {
		p.Head, p.Applied = journal.Position{Epoch: 1, Seq: 12}, journal.Position{Epoch: 1, Seq: 9}
		p.Pending = []repl.PendingUnit{
			{Unit: "account/" + ids.New(), Seq: 10, Received: now.Add(-2 * time.Second)},
			{Unit: "site/" + ids.New() + "/stats", Seq: 11, Received: now.Add(-7 * time.Second), Stats: true},
			{Unit: "zones", Seq: 12, Received: now.Add(-time.Second), Serving: true},
		}
	})
	c = n.Currency()
	if c.Behind != 3 || c.Lag != 7*time.Second || c.Head != 12 || c.Applied != 9 {
		t.Errorf("three pending: behind %d lag %v head %d applied %d, want 3 7s 12 9", c.Behind, c.Lag, c.Head, c.Applied)
	}

	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"role", "serving_current", "promotable", "in_rotation", "reasons", "head", "applied", "behind", "lag", "last_contact"} {
		if _, ok := m[k]; !ok {
			t.Errorf("the JSON has no %q: %s", k, b)
		}
	}
	b, _ = json.Marshal(Currency{Role: "follower"})
	if strings.Contains(string(b), "last_contact") || strings.Contains(string(b), "reasons") {
		t.Errorf("a zero contact and no reasons are left out: %s", b)
	}
}

func TestWriterCurrency(t *testing.T) {
	clk := newFakeClock()
	w := openWriter(t, "w", Options{Version: "1.2.3", Now: clk.Now})
	// Its Caddy listens, as a running node's does: the rotation it
	// reports follows its /serve, which answers 503 until then.
	w.node.EdgeReady()
	// A follower's progress that fails every rule: the writer never asks it.
	fp := &fakeProgress{}
	w.node.progress = fp.get

	c := w.node.Currency()
	want := []string{"this node is the writer"}
	if c.Role != "writer" || !c.ServingCurrent || c.Promotable || !c.InRotation || !slices.Equal(c.Reasons, want) {
		t.Errorf("the writer: %+v", c)
	}
	checkCached(t, w.node, c)

	// `sitebin cluster serve off` runs in another process: the node's state
	// in memory learns it at the next poll round.
	if err := cliServe(w.dir, io.Discard, []string{"off", "w"}); err != nil {
		t.Fatal(err)
	}
	clk.Advance(time.Second)
	if !w.node.InRotation() {
		t.Error("the switch reached the writer's memory before a poll round")
	}
	pollOnce(t, w.node)
	c = w.node.Currency()
	want = []string{"this node is the writer", "serving switch is off"}
	if c.Role != "writer" || !c.ServingCurrent || c.Promotable || c.InRotation || !slices.Equal(c.Reasons, want) {
		t.Errorf("the writer switched off: %+v", c)
	}
	checkCached(t, w.node, c)
	if n := fp.calls.Load(); n != 0 {
		t.Errorf("the writer asked a follower's progress %d times", n)
	}
}

// --- staleness and the writer's clock ---------------------------------------------

func TestStaleAfterEndsRotation(t *testing.T) {
	for _, r := range []struct {
		name       string
		staleAfter time.Duration
		ago        time.Duration
		in         bool
	}{
		{"the default, 61 min", 0, 61 * time.Minute, false},
		{"the default, 59 min", 0, 59 * time.Minute, true},
		{"10 min configured, 11 min", 10 * time.Minute, 11 * time.Minute, false},
		{"10 min configured, 9 min", 10 * time.Minute, 9 * time.Minute, true},
	} {
		t.Run(r.name, func(t *testing.T) {
			clk := newFakeClock()
			w := openWriter(t, "w", Options{Version: "1.2.3"})
			n := openFollower(t, w, "f", true, Options{Version: "1.2.3", Now: clk.Now, StaleAfter: r.staleAfter})
			// Its Caddy listens, as a running node's does: the rotation it
			// reports follows its /serve, which answers 503 until then.
			n.EdgeReady()
			fp := &fakeProgress{p: currentProgress(clk.Now())}
			fp.set(func(p *repl.Progress) { p.Contact = clk.Now().Add(-r.ago) })
			n.progress = fp.get
			c := n.Currency()
			// Every contact here is older than PromotableContact.
			if !c.ServingCurrent || c.Promotable || c.InRotation != r.in {
				t.Errorf("serving-current %v promotable %v in rotation %v, want true false %v", c.ServingCurrent, c.Promotable, c.InRotation, r.in)
			}
			want := []string{"no contact with the writer for " + r.ago.String() + "; promotable cannot be known"}
			if !r.in {
				want = append(want, "no contact with the writer for "+r.ago.String())
			}
			if !slices.Equal(c.Reasons, want) {
				t.Errorf("reasons %q, want %q", c.Reasons, want)
			}
			checkCached(t, n, c)
		})
	}
}

// replRig is the replication pair the currency is judged on in earnest: a
// writer's journal and routes, on a clock skewed away from the follower's,
// over a data folder with no site; and a running repl.Follower whose Progress
// is the node's.
type replRig struct {
	clk          *fakeClock
	wdata        string // the writer's data folder
	j            *journal.Journal
	f            *repl.Follower
	node         *Node
	failSite     atomic.Bool // the site's own routes fail: a marked site stays pending
	journal503   atomic.Bool // the journal answers 503 STALLED
	journalCalls atomic.Int64
	// hook, when set, answers a request to the writer in place of real, or
	// wraps real's answer.
	hook atomic.Pointer[func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error)]
}

type callerFunc func(*http.Request) (*http.Response, error)

func (c callerFunc) DoWriter(req *http.Request) (*http.Response, error) { return c(req) }

func newReplRig(t *testing.T, skew time.Duration) *replRig {
	t.Helper()
	r := &replRig{clk: newFakeClock()}
	w := openWriter(t, "w", Options{Version: "1.2.3"})
	r.node = openFollower(t, w, "f", true, Options{Version: "1.2.3", Now: r.clk.Now})
	// Its Caddy listens, as a running node's does: the rotation it
	// reports follows its /serve, which answers 503 until then.
	r.node.EdgeReady()

	wdata, fdata := t.TempDir(), t.TempDir()
	r.wdata = wdata
	for _, d := range []string{wdata, fdata} {
		if err := os.MkdirAll(filepath.Join(d, "sites"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	wnow := func() time.Time { return r.clk.Now().Add(skew) }
	j, err := journal.Open(filepath.Join(wdata, filepath.FromSlash(units.JournalDir)), 1,
		journal.Options{FlushEvery: 10 * time.Millisecond, Now: wnow, Logger: quietLogger()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	r.j = j
	rw, err := repl.NewWriter(repl.WriterOptions{DataDir: wdata, Journal: j, Now: wnow, Logger: quietLogger(), DigestTTL: time.Nanosecond})
	if err != nil {
		t.Fatal(err)
	}
	rw.Attach(repl.NewLocks(nil, nil, nil))
	mux := http.NewServeMux()
	rw.Register(mux.Handle)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	base, _ := url.Parse(srv.URL)
	caller := callerFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case repl.JournalPath:
			r.journalCalls.Add(1)
			if r.journal503.Load() {
				body := `{"error":"STALLED","message":"test"}`
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable, Status: "503 Service Unavailable",
					Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
					Header: http.Header{"Content-Type": {"application/json"}},
					Body:   io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)),
				}, nil
			}
		case repl.SitePath, repl.ManifestPath:
			if r.failSite.Load() {
				return nil, errors.New("test: the site cannot be read now")
			}
		}
		req.URL.Scheme, req.URL.Host = base.Scheme, base.Host
		req.Host = base.Host
		real := func() (*http.Response, error) { return http.DefaultClient.Do(req) }
		if h := r.hook.Load(); h != nil {
			return (*h)(req, real)
		}
		return real()
	})
	f, err := repl.NewFollower(repl.FollowerOptions{DataDir: fdata, Epoch: func() uint64 { return 1 },
		Caller: caller, Now: r.clk.Now, Logger: quietLogger()})
	if err != nil {
		t.Fatal(err)
	}
	r.f = f
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); f.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done; f.Close() })
	r.node.progress = f.Progress
	waitUntil(t, "the follower reconciled", func() bool {
		p := f.Progress()
		return p.Reconciled && p.ReconcileClean && !p.Contact.IsZero() && len(p.Pending) == 0
	})
	return r
}

// The writer's clock never decides currency. Records whose
// writer time is two hours ahead or behind are judged on their receipt.
func TestCurrencyIgnoresWriterClock(t *testing.T) {
	for _, skew := range []time.Duration{2 * time.Hour, -2 * time.Hour} {
		t.Run(skew.String(), func(t *testing.T) {
			r := newReplRig(t, skew)
			if c := r.node.Currency(); !c.ServingCurrent || !c.Promotable || !c.InRotation {
				t.Fatalf("the reconciled follower: %+v", c)
			}
			r.failSite.Store(true)
			unit := "site/" + ids.New()
			r.j.Mark(unit, true)
			waitUntil(t, "the change is pending", func() bool {
				p := r.f.Progress()
				return len(p.Pending) == 1 && p.Pending[0].Unit == unit
			})
			// Just received: current, whatever the writer's clock says.
			c := r.node.Currency()
			if !c.ServingCurrent || !c.InRotation || c.Behind != 1 || c.Lag != 0 {
				t.Errorf("just received: %+v", c)
			}
			// Six seconds later by the follower's clock: late, whatever the
			// writer's clock says.
			r.clk.Advance(6 * time.Second)
			c = r.node.Currency()
			if c.ServingCurrent || c.InRotation || c.Lag != 6*time.Second ||
				len(c.Reasons) == 0 || c.Reasons[0] != "1 changes not applied for more than 5 s" {
				t.Errorf("six seconds later: %+v", c)
			}
		})
	}
}

// peerFailure is a writer's error answer.
func peerFailure(status int, code string) *http.Response {
	body := fmt.Sprintf(`{"error":%q,"message":"test"}`, code)
	return &http.Response{
		StatusCode: status, Status: http.StatusText(status), Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{"Content-Type": {"application/json"}},
		Body:   io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)),
	}
}

// m1: a unit that leaves the failing state starts its serving lag then: the
// time it failed was outside the lag. A site the writer could not read
// for half a minute, then applied but not exactly (it stays pending), leaves
// the node in rotation 4 s later on the same clock, as a change received
// 4 s ago would.
func TestLeavingFailingKeepsRotation(t *testing.T) {
	r := newReplRig(t, 0)
	id := ids.New()
	unit := store.SiteUnit(id)
	files := filepath.Join(r.wdata, "sites", id, "files")
	if err := os.MkdirAll(files, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(files, "index.html"), []byte("<h1>leaving</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}
	meta, err := store.EncodeMeta(store.Meta{ID: id})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.wdata, "sites", id, "meta.json"), meta, 0o644); err != nil {
		t.Fatal(err)
	}
	pendingSite := func() (repl.PendingUnit, bool) {
		for _, u := range r.f.Progress().Pending {
			if u.Unit == unit {
				return u, true
			}
		}
		return repl.PendingUnit{}, false
	}
	set := func(h func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error)) {
		r.hook.Store(&h)
	}
	r.j.Mark(unit, true)
	if err := r.j.Flush(); err != nil {
		t.Fatal(err)
	}
	head, err := r.j.Head()
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the site on the follower", func() bool {
		p := r.f.Progress()
		return p.Applied.Seq >= head.Seq && len(p.Pending) == 0
	})

	// The writer cannot read the site.
	set(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		q := req.URL.Query()
		if req.URL.Path == repl.ManifestPath && q.Get("unit") == unit || req.URL.Path == repl.SitePath && q.Get("id") == id {
			return peerFailure(http.StatusInternalServerError, repl.CodeWalkFailed), nil
		}
		return real()
	})
	r.j.Mark(unit, true)
	waitUntil(t, "the site failing", func() bool {
		u, ok := pendingSite()
		return ok && u.Failing != ""
	})
	r.clk.Advance(30 * time.Second)
	if c := r.node.Currency(); !c.InRotation {
		t.Fatalf("a failing site took the node out of rotation: %+v", c)
	}

	// It reads again, but the writer's answer of its state keeps moving: the
	// site applies, not exactly, and stays pending.
	set(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		resp, err := real()
		if err != nil || req.URL.Path != repl.SitePath || req.URL.Query().Get("id") != id || resp.StatusCode != http.StatusOK {
			return resp, err
		}
		defer resp.Body.Close()
		var a repl.SiteAnswer
		if err := json.NewDecoder(resp.Body).Decode(&a); err != nil {
			return nil, err
		}
		a.Mtime++
		b, err := json.Marshal(a)
		if err != nil {
			return nil, err
		}
		resp.Body, resp.ContentLength = io.NopCloser(strings.NewReader(string(b))), int64(len(b))
		resp.Header.Del("Content-Length")
		return resp, nil
	})
	r.j.Mark(unit, true) // a new record: tried at once
	waitUntil(t, "the site applied, not exactly", func() bool {
		u, ok := pendingSite()
		return ok && u.Failing == "" && r.f.Serves(id)
	})
	r.clk.Advance(4 * time.Second)
	if c := r.node.Currency(); !c.ServingCurrent || !c.InRotation {
		t.Fatalf("4 s after the site left the failing state: %+v", c)
	}
}

// Only an accepted journal answer is contact. A writer that answers 503
// keeps the follower's contact where it was: after a minute the node is no
// longer promotable but still serves, and StaleAfter ends rotation.
func TestStaleAfterCountsOnlyAcceptedAnswers(t *testing.T) {
	r := newReplRig(t, 0)
	r.journal503.Store(true)
	// The long poll in flight was sent before the 503s; a change ends it,
	// and every poll after it is refused.
	calls := r.journalCalls.Load()
	r.j.Mark("site/"+ids.New(), true) // a site the writer does not hold: applied at once
	waitUntil(t, "a poll was refused", func() bool { return r.journalCalls.Load() > calls })
	waitUntil(t, "the change is applied", func() bool { return len(r.f.Progress().Pending) == 0 })
	contact := r.f.Progress().Contact

	r.clk.Advance(61 * time.Second)
	calls = r.journalCalls.Load()
	waitUntil(t, "a poll was refused after the minute", func() bool { return r.journalCalls.Load() > calls })
	c := r.node.Currency()
	want := []string{"no contact with the writer for 1m1s; promotable cannot be known"}
	if !c.LastContact.Equal(contact) || !c.ServingCurrent || c.Promotable || !c.InRotation || !slices.Equal(c.Reasons, want) {
		t.Errorf("after a minute of 503s: contact moved %v, %+v", !c.LastContact.Equal(contact), c)
	}
	checkCached(t, r.node, c)

	r.clk.Advance(time.Hour)
	calls = r.journalCalls.Load()
	waitUntil(t, "a poll was refused after the hour", func() bool { return r.journalCalls.Load() > calls })
	c = r.node.Currency()
	want = []string{"no contact with the writer for 1h1m1s; promotable cannot be known", "no contact with the writer for 1h1m1s"}
	if !c.LastContact.Equal(contact) || !c.ServingCurrent || c.Promotable || c.InRotation || !slices.Equal(c.Reasons, want) {
		t.Errorf("after an hour of 503s: contact moved %v, %+v", !c.LastContact.Equal(contact), c)
	}
}

// --- the state in memory -------------------------------------------------------

func TestInRotationReadsMemoryOnly(t *testing.T) {
	clk := newFakeClock()
	w := openWriter(t, "w", Options{Version: "1.2.3", Now: clk.Now})
	n := openFollower(t, w, "f", true, Options{Version: "1.2.3", Now: clk.Now})
	fp := &fakeProgress{p: currentProgress(clk.Now())}
	n.progress = fp.get
	for _, c := range []struct {
		name string
		node *Node
		dir  string
	}{{"follower", n, n.dir}, {"writer", w.node, w.dir}} {
		t.Run(c.name, func(t *testing.T) {
			if !c.node.InRotation() {
				t.Fatalf("not in rotation: %+v", c.node.Currency())
			}
			before := c.node.store.reads.Load()
			if _, err := c.node.State(); err != nil {
				t.Fatal(err)
			}
			if c.node.store.reads.Load() == before {
				t.Fatal("a read of cluster.json is not counted: the test would prove nothing")
			}
			if err := os.WriteFile(filepath.Join(c.dir, filepath.FromSlash(StateFile)), []byte("{garbage"), 0o600); err != nil {
				t.Fatal(err)
			}
			calls := fp.calls.Load()
			before = c.node.store.reads.Load()
			for i := 0; i < 100; i++ {
				clk.Advance(300 * time.Millisecond) // every call decides afresh
				if !c.node.InRotation() {
					t.Fatalf("call %d: not in rotation with cluster.json unreadable", i)
				}
			}
			if got := c.node.store.reads.Load(); got != before {
				t.Errorf("100 calls read cluster.json %d times", got-before)
			}
			if c.node == n && fp.calls.Load()-calls < 100 {
				t.Errorf("only %d of 100 calls decided afresh: the test proved nothing", fp.calls.Load()-calls)
			}
		})
	}
}

func TestCurRefreshedByUpdate(t *testing.T) {
	w := openWriter(t, "w", Options{Version: "1.2.3"})
	self := w.node.Self().NodeID
	next, err := w.node.store.Update(self, func(s *State) error {
		s.Nodes[0].Serving = false
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if cur := w.node.cur.Load(); cur.Revision != next.Revision || cur.Nodes[0].Serving {
		t.Errorf("after Update: cur revision %d serving %v, want %d false", cur.Revision, cur.Nodes[0].Serving, next.Revision)
	}
	// A refused change leaves cur as it was.
	if _, err := w.node.store.Update(self, func(*State) error { return errUnchanged }); !errors.Is(err, errUnchanged) {
		t.Fatal(err)
	}
	if cur := w.node.cur.Load(); cur.Revision != next.Revision {
		t.Errorf("a refused change moved cur to revision %d", cur.Revision)
	}

	// Offer: a follower adopting the writer's newer state.
	f := openFollower(t, w, "f", false, Options{Version: "1.2.3"})
	newer, err := w.node.store.Update(self, func(s *State) error {
		for i := range s.Nodes {
			if s.Nodes[i].Name == "f" {
				s.Nodes[i].Serving = true
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := f.store.Offer(newer, self); err != nil || !ok {
		t.Fatalf("offer: %v %v", ok, err)
	}
	if cur := f.cur.Load(); cur.Revision != newer.Revision {
		t.Errorf("after Offer: cur revision %d, want %d", cur.Revision, newer.Revision)
	}

	// A refresh that read an older state never moves cur back.
	older := next
	f.setCur(older)
	if cur := f.cur.Load(); cur.Revision != newer.Revision {
		t.Errorf("an older state moved cur back to revision %d", cur.Revision)
	}
}

func TestServingSwitchReachesFollower(t *testing.T) {
	clk := newFakeClock()
	w := newWriter(t, "w", Options{Version: "1.2.3"})
	f := addMember(t, w, "f", "", Options{Version: "1.2.3", Now: clk.Now})
	fp := &fakeProgress{p: currentProgress(clk.Now())}
	f.node.progress = fp.get
	if f.node.InRotation() {
		t.Fatal("in rotation with the switch off")
	}
	if c := f.node.Currency(); !slices.Equal(c.Reasons, []string{"serving switch is off"}) {
		t.Fatalf("reasons %q", c.Reasons)
	}
	if err := cliServe(w.dir, io.Discard, []string{"on", "f"}); err != nil {
		t.Fatal(err)
	}
	pollOnce(t, f.node)
	if e, ok := f.node.cur.Load().Node(f.node.Self().NodeID); !ok || !e.Serving {
		t.Fatalf("cur after the poll: %+v", f.node.cur.Load())
	}
	if !f.node.InRotation() {
		t.Fatalf("not in rotation after the switch reached the follower: %+v", f.node.Currency())
	}
}

// --- the hot path's cache ---------------------------------------------------------

func TestInRotationCachesTheDecision(t *testing.T) {
	clk := newFakeClock()
	w := openWriter(t, "w", Options{Version: "1.2.3"})
	n := openFollower(t, w, "f", true, Options{Version: "1.2.3", Now: clk.Now})
	fp := &fakeProgress{p: currentProgress(clk.Now())}
	n.progress = fp.get
	for i := 0; i < 10000; i++ {
		if !n.InRotation() {
			t.Fatalf("call %d: not in rotation", i)
		}
		clk.Advance(20 * time.Microsecond) // 10000 calls within 200 ms
	}
	if calls := fp.calls.Load(); calls > 2 {
		t.Errorf("10000 calls within 250 ms asked the follower's progress %d times", calls)
	}
	fp.set(func(p *repl.Progress) { p.Reconciled = false })
	clk.Advance(250 * time.Millisecond)
	if n.InRotation() || n.ServingCurrent() || n.Promotable() {
		t.Error("250 ms after the progress changed, the decision has not followed")
	}
}

func TestInRotationNeverWaitsOnARecompute(t *testing.T) {
	clk := newFakeClock()
	w := openWriter(t, "w", Options{Version: "1.2.3"})
	n := openFollower(t, w, "f", true, Options{Version: "1.2.3", Now: clk.Now})
	fp := &fakeProgress{p: currentProgress(clk.Now())}
	n.progress = fp.get
	if !n.InRotation() {
		t.Fatal("not in rotation")
	}
	clk.Advance(300 * time.Millisecond)
	gate := make(chan struct{})
	var open sync.Once
	t.Cleanup(func() { open.Do(func() { close(gate) }) })
	fp.mu.Lock()
	fp.gate = gate
	fp.mu.Unlock()

	first := make(chan bool, 1)
	go func() { first <- n.InRotation() }()
	waitUntil(t, "a caller decides afresh", func() bool { return fp.calls.Load() == 2 })
	other := make(chan bool, 1)
	go func() { other <- n.InRotation() }()
	select {
	case v := <-other:
		if !v {
			t.Error("the other caller did not answer from the previous decision")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a caller waited for another caller's recompute")
	}
	if calls := fp.calls.Load(); calls != 2 {
		t.Errorf("the follower's progress was asked %d times, want 2", calls)
	}
	open.Do(func() { close(gate) })
	if !<-first {
		t.Error("the recompute answered not in rotation")
	}
}

func TestInRotationFirstAnswerIsComputed(t *testing.T) {
	clk := newFakeClock()
	w := openWriter(t, "w", Options{Version: "1.2.3"})

	// Without a progress source a follower is neither current nor in
	// rotation.
	bare := openFollower(t, w, "bare", true, Options{Version: "1.2.3", Now: clk.Now})
	if bare.InRotation() || bare.ServingCurrent() || bare.Promotable() {
		t.Error("a follower with no progress is in rotation")
	}
	want := []string{"not reconciled since the start", "no answer from the writer yet", "the last reconciliation is not clean"}
	if c := bare.Currency(); !slices.Equal(c.Reasons, want) {
		t.Errorf("reasons %q, want %q", c.Reasons, want)
	}

	// While the first decision is computed, nobody gets a default: a second
	// caller has the computed answer.
	n := openFollower(t, w, "f", true, Options{Version: "1.2.3", Now: clk.Now})
	gate := make(chan struct{})
	var open sync.Once
	t.Cleanup(func() { open.Do(func() { close(gate) }) })
	fp := &fakeProgress{p: currentProgress(clk.Now()), gate: gate}
	n.progress = fp.get
	first := make(chan bool, 1)
	go func() { first <- n.InRotation() }()
	waitUntil(t, "the first decision is computed", func() bool { return fp.calls.Load() == 1 })
	second := make(chan bool, 1)
	go func() { second <- n.InRotation() }()
	select {
	case v := <-second:
		t.Fatalf("the second caller answered %v before the first decision was computed", v)
	case <-time.After(100 * time.Millisecond):
	}
	open.Do(func() { close(gate) })
	if !<-first || !<-second {
		t.Error("the computed answer is in rotation")
	}
}

// --- versions ----------------------------------------------------------------------

func TestCompareVersions(t *testing.T) {
	for _, c := range []struct {
		a, b string
		cmp  int
		ok   bool
	}{
		{"1.2.3", "1.10.0", -1, true},
		{"1.10.0", "1.2.3", 1, true},
		{"v1.2.3", "1.2.3", 0, true},
		{"1.2.3", "v1.2.3", 0, true},
		{"2.0.0", "1.99.99", 1, true},
		{"1.2.3", "1.2.4", -1, true},
		{"0.0.0", "0.0.0", 0, true},
		{"dev", "1.2.3", 0, false},
		{"1.2.3", "dev", 0, false},
		{"1.2", "1.2.0", 0, false},
		{"1.2.0", "1.2", 0, false},
		{"1.2.3.4", "1.2.3", 0, false},
		{"", "1.2.3", 0, false},
		{"v", "1.2.3", 0, false},
		{"vv1.2.3", "1.2.3", 0, false},
		{"V1.2.3", "1.2.3", 0, false},
		{"1..3", "1.2.3", 0, false},
		{"1.-2.3", "1.2.3", 0, false},
		{"1.+2.3", "1.2.3", 0, false},
		{"1.2.3-rc1", "1.2.3", 0, false},
		{" 1.2.3", "1.2.3", 0, false},
		{"99999999999999999999.0.0", "1.2.3", 0, false},
	} {
		cmp, ok := compareVersions(c.a, c.b)
		if cmp != c.cmp || ok != c.ok {
			t.Errorf("compareVersions(%q, %q) = %d %v, want %d %v", c.a, c.b, cmp, ok, c.cmp, c.ok)
		}
	}
}
