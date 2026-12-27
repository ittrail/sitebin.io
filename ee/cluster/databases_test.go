//go:build ee

package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/containers"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/store"
)

// replicaRig is a follower that is current in every respect.
func replicaRig(t *testing.T, serving bool) (*testNode, *Node, *fakeClock) {
	t.Helper()
	clk := newFakeClock()
	w := openWriter(t, "node-a", Options{Version: "1.2.3", Now: clk.Now})
	f := openFollower(t, w, "node-b", serving, Options{Version: "1.2.3", Now: clk.Now})
	p := &fakeProgress{p: currentProgress(clk.Now())}
	f.progress = p.get
	f.edgeReady.Store(true)
	if c := f.Currency(); !c.Promotable {
		t.Fatalf("the rig is not promotable: %v", c.Reasons)
	}
	return w, f, clk
}

func status(site, service string, state dbreplica.State, reason dbreplica.Reason, since time.Time) dbreplica.Status {
	return dbreplica.Status{Site: site, Service: service, State: state, Reason: reason, Since: since}
}

func TestABrokenReplicaBlocksAPromotion(t *testing.T) {
	t.Parallel()
	_, f, clk := replicaRig(t, true)
	now := clk.Now()
	old := now.Add(-2 * time.Minute)
	behind := status("behind", "db", dbreplica.Replicating, "", old)
	behind.Behind = 90 * time.Second
	for _, c := range []struct {
		st   dbreplica.Status
		want string
	}{
		{status("aaaa", "db", dbreplica.Broken, dbreplica.ReasonDiverged, now), "database replica of aaaa/db: " + dbreplica.ReasonDiverged.Text()},
		{status("aaaa", "db", dbreplica.Waiting, dbreplica.ReasonNoCopy, old), "database replica of aaaa/db: " + dbreplica.ReasonNoCopy.Text()},
		{status("aaaa", "db", dbreplica.Waiting, "writes-hang", old), "database replica of aaaa/db: " + dbreplica.Reason("writes-hang").Text()},
		{status("aaaa", "db", dbreplica.Waiting, "", time.Time{}), "database replica of aaaa/db: waiting"},
		{behind, "database replica of behind/db: it is more than 1m behind"},
	} {
		f.SetDatabases([]dbreplica.Status{c.st})
		got := f.Currency()
		if got.Promotable || !slices.Contains(got.Reasons, c.want) {
			t.Errorf("%+v: promotable %v, reasons %q, want %q", c.st, got.Promotable, got.Reasons, c.want)
		}
		if why := notPromotableWhy(got.Reasons); !strings.Contains(why, "sitebin cluster replica off <site>") {
			t.Errorf("the refusal gives no way out: %q", why)
		}
		if slices.ContainsFunc(got.Reasons, lackReason) {
			t.Errorf("a database reason counts as a lack of the copy: %q", got.Reasons)
		}
	}
	var many []dbreplica.Status
	for i := range 8 {
		many = append(many, status(fmt.Sprintf("s%d", i), "db", dbreplica.Broken, dbreplica.ReasonApplierError, now))
	}
	f.SetDatabases(many)
	got := f.Currency()
	if len(got.Reasons) != maxUnitsNamed+1 || got.Reasons[maxUnitsNamed] != "and 3 more database replicas" {
		t.Errorf("reasons %q", got.Reasons)
	}
}

func TestAShortWaitDoesNot(t *testing.T) {
	t.Parallel()
	_, f, clk := replicaRig(t, true)
	short := status("aaaa", "db", dbreplica.Waiting, dbreplica.ReasonNoConnection, clk.Now().Add(-30*time.Second))
	behind := status("bbbb", "db", dbreplica.Replicating, "", clk.Now())
	behind.Behind = 30 * time.Second
	f.SetDatabases([]dbreplica.Status{short, behind})
	if c := f.Currency(); !c.Promotable || len(c.Reasons) != 0 || len(c.Warnings) != 0 {
		t.Errorf("promotable %v, reasons %q, warnings %q", c.Promotable, c.Reasons, c.Warnings)
	}
	clk.Advance(31 * time.Second)
	if c := f.Currency(); c.Promotable {
		t.Error("a wait of more than a minute does not count")
	}
}

func TestAStoppedProjectDoesNotBlock(t *testing.T) {
	t.Parallel()
	_, f, clk := replicaRig(t, true)
	f.SetDatabases([]dbreplica.Status{status("aaaa", "db", dbreplica.Waiting, dbreplica.ReasonStopped, clk.Now().Add(-time.Hour))})
	if c := f.Currency(); !c.Promotable {
		t.Errorf("reasons %q", c.Reasons)
	}
}

func TestSeedingOnlyWarns(t *testing.T) {
	t.Parallel()
	_, f, clk := replicaRig(t, true)
	old := clk.Now().Add(-time.Hour)
	f.SetDatabases([]dbreplica.Status{
		status("aaaa", "db", dbreplica.Seeding, "", old),
		status("bbbb", "db", dbreplica.None, dbreplica.ReasonPostgres, old),
		status("cccc", "db", dbreplica.None, dbreplica.ReasonNoVolume, old),
	})
	c := f.Currency()
	if !c.Promotable || !slices.Equal(c.Warnings, []string{"database replicas: 1 being made, 2 databases without one"}) {
		t.Errorf("promotable %v, warnings %q", c.Promotable, c.Warnings)
	}
	if c.DatabaseCounts[dbreplica.None] != 2 || c.DatabaseCounts[dbreplica.Seeding] != 1 || len(c.Databases) != 3 {
		t.Errorf("counts %v, %d listed", c.DatabaseCounts, len(c.Databases))
	}
}

// Before the replica manager's first report, a node whose records name a
// database that needs its replica is not promotable; one without says nothing.
func TestNoListOfDatabasesIsNotKnown(t *testing.T) {
	t.Parallel()
	_, f, clk := replicaRig(t, true)
	f.SetDatabaseCheck(func(context.Context) error { return nil })
	if c := f.Currency(); !c.Promotable || c.DatabasesUnknown || len(c.Warnings) != 0 {
		t.Errorf("without a record: promotable %v, unknown %v, warnings %q", c.Promotable, c.DatabasesUnknown, c.Warnings)
	}
	r := aReplica("db", clk.Now())
	r.State, r.Reason = dbreplica.Broken, dbreplica.ReasonDiverged
	saveRecord(t, f.dir, mysqlSite(t, f.dir), r)
	c := f.Currency()
	if c.Promotable || !c.DatabasesUnknown || !slices.Contains(c.Reasons, databasesNotKnown) || f.Promotable() && c.Promotable {
		t.Errorf("promotable %v, unknown %v, reasons %q", c.Promotable, c.DatabasesUnknown, c.Reasons)
	}
	f.SetDatabases(nil)
	if c := f.Currency(); !c.Promotable || c.DatabasesUnknown {
		t.Errorf("after the report: unknown %v, reasons %q", c.DatabasesUnknown, c.Reasons)
	}
	// A manager that stopped reporting: its last list does not count for ever.
	clk.Advance(replicaReportMax + time.Second)
	f.progress = (&fakeProgress{p: currentProgress(clk.Now())}).get
	if c := f.Currency(); c.Promotable || !c.DatabasesUnknown || !slices.Contains(c.Reasons, databasesNotKnown) {
		t.Errorf("with an old list: promotable %v, reasons %q", c.Promotable, c.Reasons)
	}
}

// Without a check nothing compares the replicas, so a database that needs one
// keeps the node from taking over.
func TestNoDatabaseCheckRefusesWhereAReplicaIsNeeded(t *testing.T) {
	t.Parallel()
	w, tn, _ := targetPair(t, nil)
	r := aReplica("db", time.Now())
	r.State, r.Reason = dbreplica.Broken, dbreplica.ReasonDiverged
	saveRecord(t, tn.dir, ids.New(), r)
	if c := tn.node.Currency(); c.Promotable || !slices.Contains(c.Reasons, noDatabaseCheck) {
		t.Errorf("promotable %v, reasons %q", c.Promotable, c.Reasons)
	}
	a := mustPost(t, w, tn, HandoverPath, prepareAt(t, w, headOf(t, w).Seq))
	requireAnswer(t, "a prepare without a check", a, http.StatusConflict, codeNotPromotable)
	if !strings.Contains(a.msg, noDatabaseCheck) || strings.Contains(a.msg, "replica off") {
		t.Errorf("the refusal says %q", a.msg)
	}
	if n := recordCount(tn.node); n != 0 {
		t.Errorf("%d records kept", n)
	}
}

func TestAHandoverThatDoesNotCatchUpChecksNothing(t *testing.T) {
	t.Parallel()
	w, tn, _ := targetPair(t, func(o *Options) { o.handoverMax = func() time.Duration { return time.Second } })
	calls := 0
	tn.node.SetDatabaseCheck(func(context.Context) error { calls++; return nil })
	a := mustPost(t, w, tn, HandoverPath, prepareAt(t, w, headOf(t, w).Seq+1)) // never comes
	requireAnswer(t, "a position that never comes", a, http.StatusGatewayTimeout, codeTimeout)
	if calls != 0 {
		t.Errorf("%d checks before the catch-up ended", calls)
	}
}

func TestAWaitFromTheFutureAndAnUnreadableRecord(t *testing.T) {
	t.Parallel()
	_, f, clk := replicaRig(t, true)
	f.SetDatabases([]dbreplica.Status{status("aaaa", "db", dbreplica.Waiting, dbreplica.ReasonUnreadable, clk.Now().Add(24*time.Hour))})
	c := f.Currency()
	want := "database replica of aaaa/db: " + dbreplica.ReasonUnreadable.Text() +
		"; `sitebin cluster replica off aaaa` on that node takes effect with the replica manager's next round"
	if c.Promotable || !slices.Contains(c.Reasons, want) {
		t.Errorf("promotable %v, reasons %q", c.Promotable, c.Reasons)
	}
}

// The poll loop must not wait for the walk through the copies.
func TestKeptSizesAreMeasuredAside(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	var measured atomic.Int32
	w := openWriter(t, "node-w", Options{Version: "1.2.3", copySize: func(string, string, string, string) (int64, error) {
		<-release
		measured.Add(1)
		return 42, nil
	}})
	site := mysqlSite(t, w.dir)
	putFile(t, filepath.Join(copyPath(w.dir, site, "d-0123abcd"), "ibdata1"), "x")
	if err := dbreplica.Keep(w.dir, site, "db", "d-0123abcd", dbreplica.Kept{Why: dbreplica.ReasonReplaced, Since: time.Now()}); err != nil {
		t.Fatal(err)
	}
	c := w.node.Currency()
	if len(c.KeptCopies) != 1 || !c.KeptCopies[0].SizeUnknown || !strings.Contains(c.KeptCopies[0].line(time.Now()), "size not known yet") {
		t.Fatalf("%+v", c.KeptCopies)
	}
	close(release)
	waitUntil(t, "the size", func() bool {
		c := w.node.Currency()
		return !c.KeptCopies[0].SizeUnknown && c.KeptCopies[0].Bytes == 42
	})
	w.node.Currency()
	if n := measured.Load(); n != 1 {
		t.Errorf("measured %d times", n)
	}
}

func TestKeptCopiesThatCannotBeListedAreNotNone(t *testing.T) {
	t.Parallel()
	w := openWriter(t, "node-w", Options{Version: "1.2.3"})
	putFile(t, filepath.Join(w.dir, filepath.FromSlash(dbreplica.Dir)), "no folder")
	if c := w.node.Currency(); !c.KeptUnknown {
		t.Errorf("%+v", c)
	}
}

func TestStatusNamesAStateItDoesNotKnow(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "node-a", "node-b")
	writePeers(t, f.dir["node-a"], Peers{UpdatedAt: time.Now(), Self: f.id["node-a"], Peers: []PeerStatus{{NodeID: f.id["node-b"],
		ReportedAt: time.Now(), Currency: &Currency{Role: "follower", Databases: []dbreplica.Status{status("aaaa", "db", "newer", "", time.Now())}}}}})
	if out := statusText(t, f.dir["node-a"]); !strings.Contains(out, "aaaa/db: newer") {
		t.Errorf("%s", out)
	}
}

// A record of a site that starts no containers any more starts nothing.
func TestPromoteNamesNoReplicaOfASiteWithoutContainers(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	static := mysqlSite(t, dir, func(m *store.Meta) { m.Mode, m.Container = store.ModeViewer, nil })
	running, gone := mysqlSite(t, dir), ids.New()
	for _, site := range []string{static, running, gone} {
		saveRecord(t, dir, site, aReplica("db", time.Now()))
	}
	plan, _, err := planReplicas(dir, nil)
	if err != nil || len(plan) != 1 || plan[0].Site != running {
		t.Errorf("%v %+v", err, plan)
	}
}

// A note that cannot be written leaves the site switched off.
func TestReplicaOnThatFailsSwitchesNothing(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "node-w", "node-t")
	dir := f.dir["node-t"]
	site := mysqlSite(t, dir)
	if _, err := replicaSwitch(t, dir, "off", site); err != nil {
		t.Fatal(err)
	}
	putFile(t, filepath.Join(dir, filepath.FromSlash(dbreplica.Dir), site, ".retry", "in-the-way"), "x")
	if _, err := replicaSwitch(t, dir, "on", site); err == nil {
		t.Fatal("on did not fail")
	}
	if off, err := dbreplica.SwitchedOff(dir, site); err != nil || !off {
		t.Errorf("off %v, %v", off, err)
	}
}

func TestDatabasesDoNotTouchTheRotation(t *testing.T) {
	t.Parallel()
	_, f, clk := replicaRig(t, true)
	before := f.Currency()
	f.SetDatabases([]dbreplica.Status{status("aaaa", "db", dbreplica.Broken, dbreplica.ReasonDiverged, clk.Now())})
	c := f.Currency()
	if c.ServingCurrent != before.ServingCurrent || c.InRotation != before.InRotation || !c.ServingCurrent || c.Promotable {
		t.Errorf("serving current %v, in rotation %v, promotable %v", c.ServingCurrent, c.InRotation, c.Promotable)
	}
}

// --- the report --------------------------------------------------------------

func TestReportWithDatabasesFromAnOlderNode(t *testing.T) {
	t.Parallel()
	var req PollRequest
	old := `{"protocol":1,"version":"1.2.0","currency":{"role":"follower","promotable":true,"head":3,"applied":3}}`
	if err := json.Unmarshal([]byte(old), &req); err != nil {
		t.Fatal(err)
	}
	if err := checkReport(&req); err != nil {
		t.Fatal(err)
	}
	c := req.Currency
	if !c.Promotable || c.Databases != nil || c.DatabaseCounts != nil || c.Held != nil || c.KeptCopies != nil || c.KeptCount != 0 {
		t.Errorf("%+v", c)
	}
	// and a node without databases sends nothing of them
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"database", "held", "kept"} {
		if strings.Contains(string(b), k) {
			t.Errorf("an empty report names %q: %s", k, b)
		}
	}
}

func TestReportIsBounded(t *testing.T) {
	t.Parallel()
	w, f, clk := replicaRig(t, true)
	long := strings.Repeat("s", 60)
	var all []dbreplica.Status
	for i := range 5000 {
		state := dbreplica.Replicating
		if i%1000 == 999 {
			state = dbreplica.Broken
		}
		st := status(ids.New(), long, state, dbreplica.ReasonSettingsOverridden, clk.Now())
		st.Behind = time.Hour
		all = append(all, st)
	}
	f.SetDatabases(all)
	for range 100 {
		w.node.held.list = append(w.node.held.list, HeldSite{Site: ids.New(), Folder: strings.Repeat("f", 200),
			Reason: dbreplica.ReasonUnreadable, Error: strings.Repeat("<", 2000)})
	}
	for _, n := range []*Node{f, w.node} {
		n.SetImageWarning("x")
		st, err := n.store.Current()
		if err != nil {
			t.Fatal(err)
		}
		body, err := json.Marshal(n.pollRequest(st, n.Currency()))
		if err != nil {
			t.Fatal(err)
		}
		if len(body) > maxPollBody {
			t.Fatalf("the report has %d bytes", len(body))
		}
		var req PollRequest
		if err := json.Unmarshal(body, &req); err != nil {
			t.Fatal(err)
		}
		if err := checkReport(&req); err != nil {
			t.Fatal(err)
		}
		c := req.Currency
		if n == f {
			if len(c.Databases) == 0 || len(c.Databases) > dbreplica.MaxStatuses || c.Databases[0].State != dbreplica.Broken ||
				c.DatabaseCounts[dbreplica.Broken] != 5 || c.DatabaseCounts[dbreplica.Replicating] != 4995 {
				t.Errorf("%d databases, counts %v", len(c.Databases), c.DatabaseCounts)
			}
		} else if len(c.Held) == 0 || len(c.Held) > maxReportedHeld {
			t.Errorf("%d held sites", len(c.Held))
		}
	}

	// What a peer sends beyond the bounds is cut.
	req := PollRequest{Currency: &Currency{
		Databases:      make([]dbreplica.Status, 500),
		DatabaseCounts: map[dbreplica.State]int{dbreplica.Broken: 2, "nonsense": 3, dbreplica.None: -1},
		Held:           make([]HeldSite, 500), KeptCopies: make([]KeptCopy, 500), KeptCount: -4,
	}}
	req.Currency.Databases[0] = dbreplica.Status{Site: "a\x1b[31m", Reason: "b\x07"}
	req.Currency.Held[0] = HeldSite{Error: "c\x1b", Copies: make([]HeldCopy, 9)}
	if err := checkReport(&req); err != nil {
		t.Fatal(err)
	}
	c := req.Currency
	if len(c.Databases) != dbreplica.MaxStatuses || len(c.Held) != maxReportedHeld || len(c.KeptCopies) != maxReportedKept ||
		c.KeptCount != 0 || len(c.DatabaseCounts) != 1 || c.Held[0].Copies != nil {
		t.Errorf("%d %d %d %d %v", len(c.Databases), len(c.Held), len(c.KeptCopies), c.KeptCount, c.DatabaseCounts)
	}
	if s := c.Databases[0].Site + string(c.Databases[0].Reason) + c.Held[0].Error; strings.ContainsAny(s, "\x1b\x07") {
		t.Errorf("control characters left: %q", s)
	}
}

func TestPeerCloneCopiesDatabases(t *testing.T) {
	t.Parallel()
	p := PeerStatus{Currency: &Currency{
		Databases:      []dbreplica.Status{{Site: "a"}},
		DatabaseCounts: map[dbreplica.State]int{dbreplica.None: 1},
		Held:           []HeldSite{{Site: "a"}},
		KeptCopies:     []KeptCopy{{Site: "a"}},
	}}
	c := p.clone()
	c.Currency.Databases[0].Site = "b"
	c.Currency.DatabaseCounts[dbreplica.None] = 2
	c.Currency.Held[0].Site = "b"
	c.Currency.KeptCopies[0].Site = "b"
	o := p.Currency
	if o.Databases[0].Site != "a" || o.DatabaseCounts[dbreplica.None] != 1 || o.Held[0].Site != "a" || o.KeptCopies[0].Site != "a" {
		t.Errorf("the clone shares: %+v", o)
	}
}

// --- the handover ------------------------------------------------------------

func TestAHandoverChecksTheDatabasesAfterTheCatchUp(t *testing.T) {
	t.Parallel()
	w, tn, _ := targetPair(t, nil)
	req := prepareAt(t, w, headOf(t, w).Seq)
	calls := 0
	tn.node.SetDatabaseCheck(func(ctx context.Context) error {
		calls++
		if !tn.node.HandingOver() {
			t.Error("the check runs before this node says that a switchover is under way")
		}
		if _, ok := ctx.Deadline(); !ok {
			t.Error("the check has no bound")
		}
		if ctx.Err() != nil {
			t.Error("the check's time is over before it began")
		}
		if a := tn.node.Replica().Progress().Applied; a.Seq < req.Seq {
			t.Errorf("checked before the catch-up: applied %v", a)
		}
		if n := recordCount(tn.node); n != 0 {
			t.Errorf("%d records prepared before the check", n)
		}
		return nil
	})
	if tn.node.HandingOver() {
		t.Fatal("a switchover is under way before the writer called")
	}
	prepareOK(t, w, tn, req)
	if calls != 1 || !tn.node.HandingOver() {
		t.Errorf("%d checks, handing over %v", calls, tn.node.HandingOver())
	}
}

func TestStoppedPrimariesDoNotRefuseAHandover(t *testing.T) {
	t.Parallel()
	w, tn, _ := targetPair(t, nil)
	tn.node.SetDatabases([]dbreplica.Status{
		status("aaaa", "db", dbreplica.Waiting, dbreplica.ReasonNoConnection, time.Now().Add(-time.Hour)),
		status("bbbb", "db", dbreplica.Broken, dbreplica.ReasonApplierError, time.Now()),
	})
	tn.node.SetDatabaseCheck(func(context.Context) error { return nil })
	prepareOK(t, w, tn, prepareAt(t, w, headOf(t, w).Seq))
}

func TestADatabaseCheckOutOfTimeEndsTheHandover(t *testing.T) {
	t.Parallel()
	w, tn, _ := targetPair(t, func(o *Options) { o.handoverMax = func() time.Duration { return 2 * time.Second } })
	tn.node.SetDatabaseCheck(func(ctx context.Context) error {
		<-ctx.Done()
		return errors.New("aaaa/db is not equal yet")
	})
	a := mustPost(t, w, tn, HandoverPath, prepareAt(t, w, headOf(t, w).Seq))
	requireAnswer(t, "a check out of time", a, http.StatusGatewayTimeout, codeTimeout)
	if !strings.Contains(a.msg, "aaaa/db is not equal yet") || !strings.Contains(a.msg, "sitebin cluster replica off <site>") {
		t.Errorf("the refusal says %q", a.msg)
	}
	if n := recordCount(tn.node); n != 0 || tn.node.HandingOver() {
		t.Errorf("%d records, handing over %v", n, tn.node.HandingOver())
	}
}

func TestAFailedDatabaseCheckEndsTheHandover(t *testing.T) {
	t.Parallel()
	s := bootSwitch(t, switchOpts{})
	s.tn.node.SetDatabaseCheck(func(context.Context) error {
		return errors.New("aaaa/db is behind\n" + strings.Repeat("x", 2000))
	})
	s.clk.off.Add(int64(drainLead))
	out := s.outcome(t, s.start(t, SwitchOptions{Force: true}))
	if !errors.Is(out.err, ErrSwitchAborted) || !strings.Contains(out.st.Message, codeNotPromotable) ||
		!strings.Contains(out.st.Message, "aaaa/db is behind") || !strings.Contains(out.st.Message, "replica off <site>") {
		t.Fatalf("the switch = %+v, %v", out.st, out.err)
	}
	if got := s.hooks.list(); !slices.Equal(got, []string{"Pause", "Freeze", "Thaw", "Unpause"}) {
		t.Errorf("hooks %v: the writer goes on and starts its projects again", got)
	}
	if s.root.Store.Follower() {
		t.Error("the writer still refuses writes")
	}
}

// --- promote -----------------------------------------------------------------

func TestPromoteNamesTheLists(t *testing.T) {
	t.Parallel()
	now := time.Now()
	f := promoteFixture(t, now, func(p *Peers) { p.Databases = true })
	dir := f.dir["node-t"]
	seen := now.Add(-3 * time.Minute).UTC().Truncate(time.Second)

	replica := mysqlSite(t, dir)
	r := aReplica("db", seen)
	r.LastSeen = seen
	saveRecord(t, dir, replica, r)
	hangs := mysqlSite(t, dir)
	r = aReplica("db", seen)
	r.State, r.Reason, r.LastSeen = dbreplica.Waiting, "writes-hang", seen
	saveRecord(t, dir, hangs, r)
	broken := mysqlSite(t, dir)
	r = aReplica("db", seen)
	r.State, r.Reason = dbreplica.Broken, dbreplica.ReasonDiverged
	saveRecord(t, dir, broken, r)
	hot := mysqlSite(t, dir)
	putFile(t, inSite(dir, hot, "db", "ibdata1"), "x")
	neither := mysqlSite(t, dir)
	saveRecord(t, dir, neither, noCopy(seen, seen))
	unreadable := mysqlSite(t, dir)
	putFile(t, recordPath(dir, unreadable, "db"), "{")
	folderless := mysqlSite(t, dir, func(m *store.Meta) { m.Container.Services[1].Volumes = nil })

	deps := CommandDeps{ComposeServices: containers.ComposeServices, DatabaseSites: func(string) ([]string, error) {
		return []string{replica, hangs, broken, hot, neither, unreadable, folderless}, nil
	}}
	out, err := cliRun{deps: deps}.run(t, dir, "promote", "--accept-loss", "--confirm", "node-w")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	lines := strings.Split(out, "\n")
	line := func(has string) string {
		t.Helper()
		for _, l := range lines {
			if strings.Contains(l, has) {
				return l
			}
		}
		t.Errorf("no line says %q:\n%s", has, out)
		return ""
	}
	from := line("start from this node's replica")
	for _, site := range []string{replica, hangs} {
		if !strings.Contains(from, site+"/db (complete until "+seen.Format(time.RFC3339)+")") {
			t.Errorf("%s is not named with its time: %q", site, from)
		}
	}
	bad := line("broken or has diverged")
	if !strings.Contains(bad, broken+"/db ("+dbreplica.ReasonDiverged.Text()+", since "+seen.Format(time.RFC3339)+")") {
		t.Errorf("the broken replica: %q", bad)
	}
	copies := line("hot copy of their database")
	if !strings.Contains(copies, hot) || strings.Contains(copies, replica) || strings.Contains(copies, folderless) {
		t.Errorf("the hot copies: %q", copies)
	}
	if l := line("do not start here by themselves"); !strings.Contains(l, neither+"/db") {
		t.Errorf("neither: %q", l)
	}
	if l := line("unknown"); !strings.Contains(l, unreadable) {
		t.Errorf("unreadable: %q", l)
	}
	if strings.Contains(out, folderless) {
		t.Errorf("a database without a folder is named:\n%s", out)
	}
}

func TestPromoteSaysWhenItCannotListReplicas(t *testing.T) {
	t.Parallel()
	f := promoteFixture(t, time.Now(), func(p *Peers) { p.Databases = true })
	dir := f.dir["node-t"]
	putFile(t, filepath.Join(dir, filepath.FromSlash(dbreplica.Dir)), "no folder")
	out, err := cliRun{}.run(t, dir, "promote", "--accept-loss", "--confirm", "node-w")
	if err != nil || !strings.Contains(out, "which database replicas this node has is unknown") {
		t.Errorf("%v\n%s", err, out)
	}
}

// --- replica off and on ------------------------------------------------------

func replicaSwitch(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	return cliRun{deps: CommandDeps{ComposeServices: containers.ComposeServices}}.run(t, dir, append([]string{"replica"}, args...)...)
}

func requireOff(t *testing.T, dir, site string, off, retry bool) {
	t.Helper()
	gotOff, err := dbreplica.SwitchedOff(dir, site)
	if err != nil {
		t.Fatal(err)
	}
	gotRetry, err := dbreplica.RetryAsked(dir, site)
	if err != nil {
		t.Fatal(err)
	}
	if gotOff != off || gotRetry != retry {
		t.Errorf("off %v, retry %v; want %v, %v", gotOff, gotRetry, off, retry)
	}
}

func TestReplicaOffForOneSite(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "node-w", "node-t")
	dir := f.dir["node-t"]
	site, other := mysqlSite(t, dir), mysqlSite(t, dir)
	out, err := replicaSwitch(t, dir, "off", "site/"+site)
	if err != nil || !strings.Contains(out, site) {
		t.Fatalf("%v: %s", err, out)
	}
	requireOff(t, dir, site, true, false)
	requireOff(t, dir, other, false, false)

	for _, args := range [][]string{{"off"}, {"off", "../x"}, {"off", site, other}, {"on"}} {
		if _, err := replicaSwitch(t, dir, args...); err == nil {
			t.Errorf("replica %v is taken", args)
		}
	}
	if _, err := replicaSwitch(t, dir, "off", ids.New()); err == nil {
		t.Error("a site nobody knows is taken")
	}
	if _, err := replicaSwitch(t, f.dir["node-w"], "off", site); err == nil || !strings.Contains(err.Error(), "follower") {
		t.Errorf("on the writer: %v", err)
	}
}

func TestReplicaOnStartsAnew(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "node-w", "node-t")
	dir := f.dir["node-t"]
	site := mysqlSite(t, dir)
	for _, args := range [][]string{{"on", site}, {"off", site}} {
		if _, err := replicaSwitch(t, dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	requireOff(t, dir, site, true, false)
	if _, err := replicaSwitch(t, dir, "on", site); err != nil {
		t.Fatal(err)
	}
	requireOff(t, dir, site, false, true)
	if err := dbreplica.ClearRetry(dir, site); err != nil {
		t.Fatal(err)
	}
	// A site that is not off: try again now.
	if _, err := replicaSwitch(t, dir, "on", site); err != nil {
		t.Fatal(err)
	}
	requireOff(t, dir, site, false, true)
}

func TestABrokenComposeFileDoesNotBlockASwitchover(t *testing.T) {
	t.Parallel()
	_, f, clk := replicaRig(t, true)
	site := mysqlSite(t, f.dir)
	putFile(t, inSite(f.dir, site, store.ComposeFile), "services: [")
	putFile(t, filepath.Join(f.dir, "sites", site, "meta.json"), "{")
	f.SetDatabases([]dbreplica.Status{status(site, "db", dbreplica.Broken, dbreplica.ReasonApplierError, clk.Now())})
	if _, err := replicaSwitch(t, f.dir, "off", site); err != nil {
		t.Fatal(err)
	}
	// What the replica manager then reports of it.
	f.SetDatabases([]dbreplica.Status{status(site, "db", dbreplica.None, dbreplica.ReasonOff, clk.Now())})
	if c := f.Currency(); !c.Promotable {
		t.Errorf("reasons %q", c.Reasons)
	}
}

// --- status ------------------------------------------------------------------

func TestStatusNamesHeldSitesAndKeptCopies(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "node-a", "node-b")
	dir := f.dir["node-a"]
	since := time.Now().Add(-time.Hour)

	// A held database of which an older version's time left a copy that the record
	// names as replaced.
	held := mysqlSite(t, dir)
	r := dbreplica.Record{Folder: "db", Service: "db", State: dbreplica.Waiting, Reason: dbreplica.ReasonOlderVersion,
		Old: "d-89abcdef", OldSince: since}
	saveRecord(t, dir, held, r)
	putFile(t, filepath.Join(copyPath(dir, held, "d-89abcdef"), "ibdata1"), "x")

	// A site that left container mode with a copy beside it.
	left := mysqlSite(t, dir, func(m *store.Meta) { m.Mode, m.Container = "static", nil })
	putFile(t, filepath.Join(copyPath(dir, left, "d-0123abcd"), "ibdata1"), "x")
	err := dbreplica.Keep(dir, left, "db", "d-0123abcd", dbreplica.Kept{Why: dbreplica.ReasonNoContainerSite, Since: since, Waits: true})
	if err != nil {
		t.Fatal(err)
	}

	writePeers(t, dir, Peers{UpdatedAt: time.Now(), Self: f.id["node-a"], SelfCurrency: &Currency{Role: "writer"},
		Peers: []PeerStatus{{NodeID: f.id["node-b"], LastPolledUs: time.Now(), ReportedAt: time.Now(), Currency: &Currency{Role: "follower",
			DatabaseCounts: map[dbreplica.State]int{dbreplica.Replicating: 3, dbreplica.Broken: 1}, KeptCount: 2,
			Databases: []dbreplica.Status{status("aaaa", "db", dbreplica.Broken, dbreplica.ReasonDiverged, since)}}}}})

	out := statusText(t, dir)
	for _, want := range []string{held + "/db: ", "d-89abcdef", left, "kept-", "-0123abcd",
		"node-b: 1 broken, 3 replicating; 2 copies out of use", "aaaa/db: broken, " + dbreplica.ReasonDiverged.Text()} {
		if !strings.Contains(out, want) {
			t.Errorf("status does not say %q:\n%s", want, out)
		}
	}
	js := statusText(t, dir, "--json")
	for _, want := range []string{`"database_counts"`, `"kept_count": 2`, `"databases"`} {
		if !strings.Contains(js, want) {
			t.Errorf("--json lacks %s:\n%s", want, js)
		}
	}

	// A record that cannot be read is unknown, never "no replica".
	bad := mysqlSite(t, f.dir["node-b"])
	putFile(t, recordPath(f.dir["node-b"], bad, "db"), "{")
	if out := statusText(t, f.dir["node-b"]); !strings.Contains(out, "unknown") || !strings.Contains(out, bad) {
		t.Errorf("status does not name %s as unknown:\n%s", bad, out)
	}

	// The writer's own report has what it holds back and keeps.
	w := openWriter(t, "node-w", Options{Version: "1.2.3"})
	w.node.held.list = []HeldSite{{Site: "aaaa", Folder: "db", Reason: dbreplica.ReasonNoCopy}}
	site := mysqlSite(t, w.dir)
	putFile(t, filepath.Join(copyPath(w.dir, site, "d-0123abcd"), "ibdata1"), "x")
	if err := dbreplica.Keep(w.dir, site, "db", "d-0123abcd", dbreplica.Kept{Why: dbreplica.ReasonReplaced, Since: since}); err != nil {
		t.Fatal(err)
	}
	c := w.node.Currency()
	if len(c.Held) != 1 || c.KeptCount != 1 || len(c.KeptCopies) != 1 || c.KeptCopies[0].Site != site {
		t.Errorf("held %v, kept %d %v", c.Held, c.KeptCount, c.KeptCopies)
	}
}

// A replica that finds no room says so of every node, together with the copies there
// that wait for a decision: they take room, and only somebody can let them go. A
// record that was set aside is named, also when the replica runs again.
func TestStatusNamesWhatTakesTheRoomAndTheRecordsSetAside(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "node-a", "node-b")
	dir, since := f.dir["node-a"], time.Now().Add(-26*time.Hour)
	noRoom := func(aside string) *Currency {
		s := status("aaaa", "db", dbreplica.Waiting, dbreplica.ReasonNoRoom, since)
		r := status("bbbb", "db", dbreplica.Replicating, "", since)
		r.Aside = aside
		return &Currency{Role: "follower", Databases: []dbreplica.Status{s, r}, DatabaseCounts: map[dbreplica.State]int{dbreplica.Waiting: 1, dbreplica.Replicating: 1}}
	}
	site := mysqlSite(t, dir)
	putFile(t, filepath.Join(copyPath(dir, site, "d-0123abcd"), "ibdata1"), "x")
	if err := dbreplica.Keep(dir, site, "db", "d-0123abcd", dbreplica.Kept{Why: dbreplica.ReasonDiverged, Since: since, Waits: true}); err != nil {
		t.Fatal(err)
	}
	b := noRoom("state.json.unreadable-0123abcd")
	b.KeptCount = 7
	for i := range 7 {
		b.KeptCopies = append(b.KeptCopies, KeptCopy{Site: "cccc", Folder: "db", Name: fmt.Sprintf("kept-%d", i), Bytes: 1 << 30, Waits: i > 0})
	}
	writePeers(t, dir, Peers{UpdatedAt: time.Now(), Self: f.id["node-a"], SelfCurrency: noRoom(""),
		Peers: []PeerStatus{{NodeID: f.id["node-b"], LastPolledUs: time.Now(), ReportedAt: time.Now(), Currency: b}}})
	out := statusText(t, dir)
	self, other, _ := strings.Cut(out[strings.Index(out, "database replicas:"):], "  node-b: ")
	other, _, _ = strings.Cut(other, "\n\n")
	const take = "wait for a decision and take"
	if !strings.Contains(self, "1 copy that is out of use waits for a decision and takes ") || !strings.Contains(self, site+" kept-") || strings.Contains(self, "set aside") {
		t.Errorf("of this node:\n%s", self)
	}
	if !strings.Contains(other, "6 copies that are out of use "+take+" 6.0 GB") || strings.Contains(other, "kept-0") || !strings.Contains(other, "cccc kept-5, and 1 more") ||
		!strings.Contains(other, "bbbb/db: replicating; a record of it could not be read and was set aside: state.json.unreadable-0123abcd") {
		t.Errorf("of the other node:\n%s", other)
	}
	b.Databases = b.Databases[1:]
	writePeers(t, dir, Peers{UpdatedAt: time.Now(), Self: f.id["node-a"], SelfCurrency: b})
	if out := statusText(t, dir); strings.Contains(out, take) {
		t.Errorf("nothing lacks room:\n%s", out)
	}
}

// Before anybody looks after the replicas, a handover is told that this node is
// not ready. That is never taken for databases that are in order, whatever the
// records say, and it does not send the operator after one of them.
func TestAHandoverThatComesTooEarlyIsNotReady(t *testing.T) {
	t.Parallel()
	w, tn, _ := targetPair(t, func(o *Options) {
		o.DatabaseCheck = func(context.Context) error { return ErrDatabasesNotReady }
	})
	a := mustPost(t, w, tn, HandoverPath, prepareAt(t, w, headOf(t, w).Seq))
	requireAnswer(t, "a prepare that comes too early", a, http.StatusServiceUnavailable, codeNotReady)
	if a.msg != ErrDatabasesNotReady.Error() {
		t.Errorf("the refusal says %q", a.msg)
	}
	if n := recordCount(tn.node); n != 0 {
		t.Errorf("%d records kept", n)
	}
	tn.node.SetDatabaseCheck(func(context.Context) error { return nil })
	a = mustPost(t, w, tn, HandoverPath, prepareAt(t, w, headOf(t, w).Seq))
	requireAnswer(t, "a prepare after that", a, http.StatusOK, "")
}

// A node with containers off has nobody who could ask a replica, and nothing feeds
// one. So it takes the writer over only with every database complete in its files:
// it names the sites that are not, in the refusal and before anybody asks. A
// replica that such files stand beside is no longer in use when the answer is yes.
func TestAHandoverWithContainersOffNeedsTheFiles(t *testing.T) {
	t.Parallel()
	w, tn, _ := targetPair(t, func(o *Options) { o.ContainersOff = true })
	dir := tn.node.dir
	old, bare, whole, gone := mysqlSite(t, w.dir), mysqlSite(t, w.dir), mysqlSite(t, w.dir), ids.New()
	for _, site := range []string{old, bare, whole} {
		putFile(t, inSite(w.dir, site, "db/mysql.ibd"), "x")
		w.node.Journal().Mark(store.SiteUnit(site), true)
	}
	headOf(t, w)
	waitSynced(t, w, tn, 2*time.Minute)
	replica := aReplica("db", time.Now().Add(-30*24*time.Hour))
	replica.State, replica.Reason = dbreplica.Broken, dbreplica.ReasonDiverged
	saveRecord(t, dir, old, replica)
	saveRecord(t, dir, bare, dbreplica.Record{Folder: "db", Service: "db", State: dbreplica.Seeding, Reason: dbreplica.ReasonOlderVersion})
	saveRecord(t, dir, bare, dbreplica.Record{Folder: "none", Service: "other", State: dbreplica.None, Reason: dbreplica.ReasonEmpty})
	copied := aReplica("db", time.Now())
	copied.Exclude, copied.Files = false, true
	saveRecord(t, dir, whole, copied)
	saveRecord(t, dir, gone, aReplica("db", time.Now())) // the site was deleted

	c := tn.node.Currency()
	for what, says := range map[string]string{"the reasons": strings.Join(c.Reasons, "\n"), "the refusal": func() string {
		a := mustPost(t, w, tn, HandoverPath, prepareAt(t, w, headOf(t, w).Seq))
		requireAnswer(t, "the prepare", a, http.StatusConflict, codeNotPromotable)
		return a.msg
	}()} {
		if !strings.Contains(says, "SITEBIN_CONTAINERS") || !strings.Contains(says, old) || !strings.Contains(says, bare) || strings.Contains(says, whole) || strings.Contains(says, gone) {
			t.Errorf("%s: %q", what, says)
		}
	}
	if c.Promotable || c.DatabasesUnknown {
		t.Errorf("promotable %v, unknown %v", c.Promotable, c.DatabasesUnknown)
	}
	if n := recordCount(tn.node); n != 0 {
		t.Errorf("%d records kept", n)
	}

	replica.Exclude, replica.Files = false, true
	saveRecord(t, dir, old, replica)
	saveRecord(t, dir, bare, dbreplica.Record{Folder: "db", Service: "db", Files: true, State: dbreplica.None})
	tn.node.readReplicaNeed()
	if c := tn.node.Currency(); !c.Promotable {
		t.Errorf("with every file: %q", c.Reasons)
	}
	a := mustPost(t, w, tn, HandoverPath, prepareAt(t, w, headOf(t, w).Seq))
	requireAnswer(t, "the prepare with every file", a, http.StatusOK, "")
	for _, site := range []string{old, bare, whole} {
		r, _, err := dbreplica.Load(dir, site, "db")
		if err != nil || r.Use != dbreplica.UseFiles || !r.Files || (r.Old == "") != (site == bare) {
			t.Errorf("%s: %+v, %v", site, r, err)
		}
		if held, err := dbreplica.Held(dir, site); err != nil || site != bare && len(held) != 0 {
			t.Errorf("%s is held back: %+v, %v", site, held, err)
		}
		if note, there, err := dbreplica.ReadNote(dir, site, "db", dbreplica.NoteNotApplied); there || err != nil {
			t.Errorf("%s may lack %q, %v", site, note, err)
		}
	}
}

// Of a record that cannot be read nobody can say whether a replica is in use, so a
// take-over must not say later that nothing is missing. A site of which not even
// the records can be listed keeps the node from the handover.
func TestAHandoverNotesWhatItCannotRead(t *testing.T) {
	t.Parallel()
	w, tn, _ := targetPair(t, func(o *Options) { o.ContainersOff = true })
	site, odd, dir := strings.Repeat("a", 26), strings.Repeat("b", 26), tn.node.dir
	putFile(t, recordPath(dir, site, "other"), "{")
	a := mustPost(t, w, tn, HandoverPath, prepareAt(t, w, headOf(t, w).Seq))
	requireAnswer(t, "the prepare", a, http.StatusOK, "")
	if note, _, err := dbreplica.ReadNote(dir, site, "other", dbreplica.NoteNotApplied); err != nil || note != dbreplica.LacksUnknown {
		t.Errorf("%q, %v", note, err)
	}
	_, err := tn.node.settleWithoutCheck(func(string) (map[string]dbreplica.SiteRecords, error) {
		return map[string]dbreplica.SiteRecords{odd: {Err: errors.New("input/output error")}}, errors.New("input/output error")
	})
	if err == nil || !strings.Contains(err.Error(), odd) {
		t.Errorf("a site whose records cannot be listed: %v", err)
	}
}
