//go:build ee

package cluster

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/internal/abtest"
	"github.com/ittrail/sitebin.io/internal/analytics"
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/storetest"
)

// A test between two versions of a site, on an in-process cluster: the site
// an address belongs to (version a) and another site (version b), whose files
// some of the visitors get. They show that a visitor gets the same version
// from every node, that what a follower counts reaches the writer under that
// version, and that no visitor of a follower gets a mix of the two versions,
// in whatever order the two sites arrive there, while a finished test with
// version b replaces version a's files, and on a follower that becomes the
// writer in the middle of that.
//
// No wait in them leans on how long something takes. Each names what ends it,
// and a state that would pass by is held: a commit through
// FollowerOptions.Between (commitHold), a request to the writer through the
// follower's caller (requestHold).

// --- the two sites ------------------------------------------------------------

// abShared are the pages both versions have. Each has one of its own besides,
// only-a.html and only-b.html.
var abShared = []string{"index.html", "p1.html", "p2.html"}

// abPage is a page of a version. Every page is of the same length, so that a
// follower that asked for one version's page and is sent the other's takes it.
func abPage(version, issue string) string {
	return "<!doctype html><title>shop</title><p>version " + version + ", issue " + issue + "</p>"
}

// versionOf is the version a page is of, "" for any other body.
func versionOf(body string) string {
	for _, v := range []string{"a", "b"} {
		if strings.Contains(body, "version "+v+", issue ") {
			return v
		}
	}
	return ""
}

// newVersion creates the site of one version.
func newVersion(t *testing.T, st *store.Store, version string) (*store.Site, string) {
	t.Helper()
	s, pw, err := st.Create()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range append(slices.Clone(abShared), "only-"+version+".html") {
		if err := st.SaveFile(s, name, strings.NewReader(abPage(version, "1"))); err != nil {
			t.Fatal(err)
		}
	}
	return s, pw
}

// abPair is a site and the site a test compares it with, each with its edit
// password. a collects statistics, or there could be no test.
type abPair struct {
	a, b     *store.Site
	apw, bpw string
}

func newPair(t *testing.T, st *store.Store) (p abPair) {
	t.Helper()
	p.a, p.apw = newVersion(t, st, "a")
	p.b, p.bpw = newVersion(t, st, "b")
	if err := st.SetAnalytics(p.a, &store.Analytics{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	return p
}

// call asks n's Edge for a route of the site editID's API, with its edit
// password. A nil body sends none.
func call(t *testing.T, n *testNode, method, editID, route, pw string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw := ""
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		raw = string(b)
	}
	return visit(t, n, method, rigBase, "/api/sites/"+editID+route, raw,
		map[string]string{"X-Edit-Password": pw, "Content-Type": "application/json"})
}

// settings are a start's body: half of the visitors get b.
func (p abPair) settings(check bool) map[string]any {
	return map[string]any{"site": p.b.EditID, "password": p.bpw, "share": 50, "check": check,
		"goal": map[string]string{"name": "Enquiry", "type": "event", "value": "enquiry"}}
}

// start starts the test through n and returns its id.
func (p abPair) start(t *testing.T, n *testNode) string {
	t.Helper()
	rec := call(t, n, "POST", p.a.EditID, "/test", p.apw, p.settings(false))
	var out struct {
		Test struct {
			ID    string `json:"id"`
			State string `json:"state"`
		} `json:"test"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); rec.Code != http.StatusOK || err != nil || out.Test.ID == "" || out.Test.State != "running" {
		t.Fatalf("starting the test through %s = %d %s", n.node.Self().Name, rec.Code, rec.Body)
	}
	return out.Test.ID
}

// end ends the test through n with the version use.
func (p abPair) end(t *testing.T, n *testNode, use string) *httptest.ResponseRecorder {
	t.Helper()
	return call(t, n, "POST", p.a.EditID, "/test/end", p.apw, map[string]string{"use": use, "password": p.bpw})
}

func (p abPair) mustEnd(t *testing.T, n *testNode, use string) {
	t.Helper()
	if rec := p.end(t, n, use); rec.Code != http.StatusOK {
		t.Fatalf("ending the test with version %s through %s = %d %s", use, n.node.Self().Name, rec.Code, rec.Body)
	}
}

// breakOff leaves the test as a take-over does whose server stopped in the
// middle: ending with version b, with some of its files on the site already
// and one of version a's own still there.
func (p abPair) breakOff(t *testing.T, st *store.Store) {
	t.Helper()
	if err := st.Update(p.a, func(m *store.Meta) error {
		test := *m.Test
		test.Ending = "b"
		m.Test = &test
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"p1.html", "only-b.html"} {
		if err := st.SaveFile(p.a, name, strings.NewReader(abPage("b", "1"))); err != nil {
			t.Fatal(err)
		}
	}
}

// --- the visitors -------------------------------------------------------------

// abVisitor is a visitor: their address, and the network the pick counts them
// for.
type abVisitor struct{ ip, network string }

// abVisitors are n visitors, every fourth of them on IPv6, where a visitor is
// their /64.
func abVisitors(n int) []abVisitor {
	out := make([]abVisitor, n)
	for i := range out {
		if i%4 == 3 {
			ip := netip.MustParseAddr(fmt.Sprintf("2001:db8:0:%x::7", i+1))
			out[i] = abVisitor{ip.String(), netip.PrefixFrom(ip, 64).Masked().String()}
			continue
		}
		ip := fmt.Sprintf("198.18.%d.%d", i/250, i%250+1)
		out[i] = abVisitor{ip, ip}
	}
	return out
}

// pick is the version the test id deals v, for half of the visitors each.
func (v abVisitor) pick(id string) string { return abtest.Pick(id, v.network, 50) }

// oneOf is the first of a hundred visitors the test id deals version to.
func oneOf(t *testing.T, id, version string) abVisitor {
	t.Helper()
	for _, v := range abVisitors(100) {
		if v.pick(id) == version {
			return v
		}
	}
	t.Fatalf("no visitor of version %s among a hundred", version)
	return abVisitor{}
}

// contentOf is the version an answer is of, or its status.
func contentOf(rec *httptest.ResponseRecorder) string {
	if v := versionOf(rec.Body.String()); rec.Code == http.StatusOK && v != "" {
		return v
	}
	return strconv.Itoa(rec.Code)
}

// versionAt is the version whose pages n serves the visitor at ip on host:
// "a" or "b" when every page both versions have is of the same one, and
// otherwise what each of them is of.
func versionAt(t *testing.T, n *testNode, ip, host string) string {
	t.Helper()
	var got []string
	for _, name := range abShared {
		target := "/" + name
		if name == "index.html" {
			target = "/"
		}
		got = append(got, contentOf(visitFrom(t, n, ip, "GET", host, target, "", nil)))
	}
	if len(slices.Compact(slices.Clone(got))) == 1 {
		return got[0]
	}
	return "a mix: " + strings.Join(got, " ")
}

// everyoneGets fails the test unless n serves every visitor in who, on host,
// the version want names for them.
func everyoneGets(t *testing.T, when string, n *testNode, host string, who []abVisitor, want func(abVisitor) string) {
	t.Helper()
	wrong := 0
	for _, v := range who {
		if got := versionAt(t, n, v.ip, host); got != want(v) {
			if wrong++; wrong == 1 {
				t.Errorf("%s: %s serves the visitor %s on %s version %s, want %s", when, n.node.Self().Name, v.ip, host, got, want(v))
			}
		}
	}
	if wrong > 1 {
		t.Errorf("%s: %s: %d of %d visitors on %s got another version than they should", when, n.node.Self().Name, wrong, len(who), host)
	}
}

// always is the same version for everybody.
func always(version string) func(abVisitor) string {
	return func(abVisitor) string { return version }
}

// caughtUp waits until each follower has applied everything the writer did
// until now and is in rotation: the apply ends the first wait, and the
// second ends with the next decision after it, since nothing is pending then.
func caughtUp(t *testing.T, w *testNode, fs ...*testNode) {
	t.Helper()
	for _, f := range fs {
		waitApplied(t, w, f)
		waitFor(t, time.Minute, f.node.Self().Name+" in rotation", f.node.InRotation)
	}
}

// sameOnBoth fails the test unless the follower f holds the settings and files
// of the sites as the writer w does. Their statistics and provenance follow in
// their own time.
func sameOnBoth(t *testing.T, when string, w, f *testNode, sites ...*store.Site) {
	t.Helper()
	for _, s := range sites {
		var files [2]storetest.Snapshot
		var settings [2]string
		for i, n := range []*testNode{w, f} {
			dir := filepath.Join(n.dir, "sites", s.ViewID)
			files[i] = storetest.Take(t, filepath.Join(dir, "files"), storetest.Options{})
			b, err := os.ReadFile(filepath.Join(dir, "meta.json"))
			if err != nil {
				t.Fatal(err)
			}
			settings[i] = string(b)
		}
		if settings[0] != settings[1] {
			t.Errorf("%s: the settings of %s on %s are\n%s\nand on the writer\n%s", when, s.ViewID, f.node.Self().Name, settings[1], settings[0])
		}
		if d := storetest.Diff(files[0], files[1]); len(d) > 0 {
			t.Errorf("%s: the files of %s differ on the writer and on %s:\n%s", when, s.ViewID, f.node.Self().Name, strings.Join(d, "\n"))
		}
	}
}

// --- holding a follower --------------------------------------------------------

// followerHold is what a test holds of one follower. It outlives the node's
// restarts.
type followerHold struct {
	commits  *commitHold
	requests *requestHold
}

// followerHolds are a rig's followers, by their data folder.
type followerHolds struct {
	mu sync.Mutex
	by map[string]*followerHold
}

func newHolds() *followerHolds { return &followerHolds{by: map[string]*followerHold{}} }

// tune hands every follower of the rig its hold.
func (h *followerHolds) tune(r *rig) {
	r.follower = func(o *repl.FollowerOptions) {
		f := h.dir(o.DataDir)
		o.Between = f.commits.between
		o.Caller = &heldCaller{o.Caller, f.requests}
	}
}

func (h *followerHolds) dir(dir string) *followerHold {
	h.mu.Lock()
	defer h.mu.Unlock()
	f := h.by[dir]
	if f == nil {
		f = &followerHold{commits: &commitHold{at: make(chan commitStop)}, requests: &requestHold{}}
		h.by[dir] = f
	}
	return f
}

func (h *followerHolds) of(n *testNode) *followerHold { return h.dir(n.dir) }

// commitHold makes a follower's commits stand still: a commit of a unit that hold
// names waits after each of its steps until the test lets it go on.
type commitHold struct {
	at chan commitStop

	mu   sync.Mutex
	want func(unit string) bool
	off  chan struct{}
}

// commitStop is a commit of unit that stands after step.
type commitStop struct {
	unit, step string
	goOn       chan struct{}
}

func (s *commitHold) between(unit, step string) error {
	s.mu.Lock()
	want, off := s.want, s.off
	s.mu.Unlock()
	if want == nil || !want(unit) {
		return nil
	}
	st := commitStop{unit, step, make(chan struct{})}
	select {
	case s.at <- st:
	case <-off:
		return nil
	}
	select {
	case <-st.goOn:
	case <-off:
	}
	return nil
}

// hold makes the commits of the units want names stand still from now on,
// until let, or until the test ends.
func (s *commitHold) hold(t *testing.T, want func(unit string) bool) (let func()) {
	t.Helper()
	off := make(chan struct{})
	s.mu.Lock()
	s.want, s.off = want, off
	s.mu.Unlock()
	var once sync.Once
	let = func() {
		once.Do(func() {
			s.mu.Lock()
			if s.off == off {
				s.want = nil
			}
			s.mu.Unlock()
			close(off)
		})
	}
	t.Cleanup(let)
	return let
}

// unitOf names the unit of the site s, for hold.
func unitOf(s *store.Site) func(string) bool {
	unit := store.SiteUnit(s.ViewID)
	return func(u string) bool { return u == unit }
}

// everythingOf names every unit of the sites, for hold: their files and
// settings, their statistics and provenance, and their Git repositories.
func everythingOf(sites ...*store.Site) func(string) bool {
	return func(u string) bool {
		return slices.ContainsFunc(sites, func(s *store.Site) bool {
			return u == store.SiteUnit(s.ViewID) || strings.HasPrefix(u, store.SiteUnit(s.ViewID)+"/")
		})
	}
}

// next is the next commit that stands still. The follower's next commit of a
// unit held ends the wait, and the caller has made the change it is of.
func (s *commitHold) next(t *testing.T, of string) commitStop {
	t.Helper()
	select {
	case st := <-s.at:
		return st
	case <-time.After(2 * time.Minute):
		t.Fatalf("the follower never committed %s", of)
		return commitStop{}
	}
}

// through lets every commit of the units held go on, step by step, and calls
// check while it stands. It returns once the follower f has applied
// everything the writer w did until now, which needs all of those commits.
func (s *commitHold) through(t *testing.T, w, f *testNode, check func(step string)) {
	t.Helper()
	j := w.node.Journal()
	if err := j.Flush(); err != nil {
		t.Fatal(err)
	}
	head, err := j.Head()
	if err != nil {
		t.Fatal(err)
	}
	applied := func() bool {
		p := f.node.Replica().Progress()
		return p.Applied.Seq >= head.Seq && len(p.Pending) == 0
	}
	deadline := time.Now().Add(2 * time.Minute)
	for !applied() {
		select {
		case st := <-s.at:
			check(st.step)
			close(st.goOn)
		case <-time.After(20 * time.Millisecond):
			if time.Now().After(deadline) {
				t.Fatalf("the follower never applied up to %v: %+v\nlog:\n%s", head, f.node.Replica().Progress(), tail(f.logs.String()))
			}
		}
	}
}

// requestHold passes a follower's requests to its writer. Until a test changes
// it, it does nothing else.
type requestHold struct {
	// before is asked before a request is sent; its error is the answer.
	before atomic.Pointer[func(*http.Request) error]
	// answer may change what the writer answered.
	answer atomic.Pointer[func(*http.Request, *http.Response) (*http.Response, error)]
}

type heldCaller struct {
	repl.Caller
	hold *requestHold
}

func (c *heldCaller) DoWriter(req *http.Request) (*http.Response, error) {
	if before := c.hold.before.Load(); before != nil {
		if err := (*before)(req); err != nil {
			return nil, err
		}
	}
	resp, err := c.Caller.DoWriter(req)
	if answer := c.hold.answer.Load(); answer != nil && err == nil {
		return (*answer)(req, resp)
	}
	return resp, err
}

// hold makes the requests match names wait from now on, before they are sent,
// until open, until the follower gives them up, or until the test ends.
// reached is closed when the first one waits.
func (h *requestHold) hold(t *testing.T, match func(*http.Request) bool) (reached <-chan struct{}, open func()) {
	t.Helper()
	came, gate := make(chan struct{}), make(chan struct{})
	var first, once sync.Once
	before := func(req *http.Request) error {
		if !match(req) {
			return nil
		}
		first.Do(func() { close(came) })
		select {
		case <-gate:
			return nil
		case <-req.Context().Done():
			return req.Context().Err()
		}
	}
	h.before.Store(&before)
	open = func() {
		once.Do(func() {
			h.before.CompareAndSwap(&before, nil)
			close(gate)
		})
	}
	t.Cleanup(open)
	return came, open
}

// asksFor matches the follower's request for a file of the site s.
func asksFor(s *store.Site, name string) func(*http.Request) bool {
	want := url.Values{"unit": {store.SiteUnit(s.ViewID)}, "path": {"sites/" + s.ViewID + "/files/" + name}}
	return func(r *http.Request) bool {
		q := r.URL.Query()
		return r.URL.Path == repl.FilePath && q.Get("unit") == want.Get("unit") && q.Get("path") == want.Get("path")
	}
}

// lists matches the follower's request for the manifest of the site s, the
// first of an apply of it.
func lists(s *store.Site) func(*http.Request) bool {
	unit := store.SiteUnit(s.ViewID)
	return func(r *http.Request) bool {
		return r.URL.Path == repl.ManifestPath && r.URL.Query().Get("unit") == unit
	}
}

// arrives waits for a channel whose event ends the wait.
func arrives(t *testing.T, c <-chan struct{}, what string, f *testNode) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(2 * time.Minute):
		t.Fatalf("%s never came\nlog:\n%s", what, tail(f.logs.String()))
	}
}

// steadyNode is a follower that stays in rotation however long a test holds
// what it applies. The real one leaves the rotation after ServingLag, and its
// visitors would get a 503 there instead of what is to be shown.
type steadyNode struct{ *Node }

func (steadyNode) InRotation() bool { return true }

// keepServing makes f's API take f for a node in rotation from now on.
func keepServing(t *testing.T, f *testNode) {
	t.Helper()
	f.stopHits()
	f.api.SetCluster(steadyNode{f.node})
	stop, err := runHits(f.api)
	if err != nil {
		t.Fatal(err)
	}
	f.stopHits = stop
	t.Cleanup(stop)
}

// --- what was counted ----------------------------------------------------------

// tappedRecords are the records of site id in the batches the tap holds, in
// their order; a batch sent again counts once.
func tappedRecords(t *testing.T, tap *hitsTap, id string) []analytics.Record {
	t.Helper()
	var out []analytics.Record
	had := map[string]bool{}
	for _, tb := range tap.recorded() {
		var b struct {
			Boot  string           `json:"boot"`
			Seq   uint64           `json:"seq"`
			Lines []analytics.Line `json:"lines"`
		}
		if err := json.Unmarshal(tb.body, &b); err != nil {
			t.Fatalf("a batch is not JSON: %v", err)
		}
		k := fmt.Sprintf("%s %s %d", tb.peer, b.Boot, b.Seq)
		if had[k] {
			continue
		}
		had[k] = true
		for _, l := range b.Lines {
			if l.ViewID != id {
				continue
			}
			var r analytics.Record
			if err := json.Unmarshal(l.Record, &r); err != nil {
				t.Fatalf("a line's record is not JSON: %v", err)
			}
			out = append(out, r)
		}
	}
	return out
}

// waitRecords waits until the tap holds n records of site id. The follower's
// queue, which sends what it holds every second, ends the wait; more than n is
// a failure at once, since no later batch puts it right.
func waitRecords(t *testing.T, tap *hitsTap, id string, n int, f *testNode) []analytics.Record {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		recs := tappedRecords(t, tap, id)
		if len(recs) == n {
			return recs
		}
		if len(recs) > n || time.Now().After(deadline) {
			t.Fatalf("the writer was handed %d records of the site, want %d: %+v\nthe follower's log:\n%s", len(recs), n, recs, tail(f.logs.String()))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// dayRecords are the records in site id's day files in dir.
func dayRecords(t *testing.T, dir, id string) []analytics.Record {
	t.Helper()
	days, err := filepath.Glob(filepath.Join(dir, "sites", id, "analytics", "events", "*.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var out []analytics.Record
	for _, day := range days {
		recs, err := analytics.ReadDay(filepath.Join(dir, "sites", id), strings.TrimSuffix(filepath.Base(day), ".jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, recs...)
	}
	return out
}

// looker visits a site on a follower, over and over while something happens to
// it, and remembers what each counted visit was served.
type looker struct {
	n      *testNode
	host   string
	who    []abVisitor
	served []string
}

// look has every visitor open the site: they get the files of one version, and
// one page view of each is counted.
func (l *looker) look(t *testing.T, when string) {
	t.Helper()
	for _, v := range l.who {
		if got := versionAt(t, l.n, v.ip, l.host); got != "a" && got != "b" {
			t.Errorf("%s: the visitor %s gets %s, want the pages of one version", when, v.ip, got)
		}
		rec := visitFrom(t, l.n, v.ip, "GET", l.host, "/p1.html?utm_campaign="+strconv.Itoa(len(l.served)), "", navigation)
		l.served = append(l.served, contentOf(rec))
	}
}

// requireCounted fails the test unless each of the visits was counted for the
// version it was served, or for none.
func (l *looker) requireCounted(t *testing.T, tap *hitsTap, id string) {
	t.Helper()
	stamped := map[string]int{}
	for _, r := range waitRecords(t, tap, id, len(l.served), l.n) {
		i, err := strconv.Atoi(r.Q["utm_campaign"])
		if err != nil || i >= len(l.served) {
			t.Fatalf("a record of no visit of this test: %+v", r)
		}
		if r.Vr == "" {
			continue
		}
		_, version, _ := strings.Cut(r.Vr, ":")
		stamped[version]++
		if version != l.served[i] {
			t.Errorf("visit %d was served version %s and is counted for %s", i, l.served[i], r.Vr)
		}
	}
	if stamped["a"] == 0 || stamped["b"] == 0 {
		t.Errorf("the visits counted by version are %v, want some of both", stamped)
	}
}

// --- the tests -----------------------------------------------------------------

// Two hundred visitors get the same version from the writer and from both of
// its followers, on the site's generated address and on its own domain, and it
// is the version the test deals them. The start and the end, each made through
// a follower, reach every node, and so does a lock on the other version, which
// pauses the test everywhere until it is lifted.
func TestEveryNodeGivesAVisitorTheSameVersion(t *testing.T) {
	t.Parallel()
	w, fs, root := bootCluster(t, 2)
	nodes := append([]*testNode{w}, fs...)
	p := newPair(t, root.Store)
	if err := root.Store.AddDomain(p.a, "www.shop.test"); err != nil {
		t.Fatal(err)
	}
	for _, f := range fs {
		waitSynced(t, w, f, 2*time.Minute)
	}
	serveOn(t, w, nodes...)
	everyone := abVisitors(200)
	check := func(when string, who []abVisitor, want func(abVisitor) string) {
		t.Helper()
		caughtUp(t, w, fs...)
		for _, n := range nodes {
			for _, host := range []string{viewHost(n, p.a.ViewID), "www.shop.test"} {
				everyoneGets(t, when, n, host, who, want)
			}
		}
	}
	check("before the test", everyone[:20], always("a"))

	id := p.start(t, fs[0])
	dealt := func(v abVisitor) string { return v.pick(id) }
	check("while the test runs", everyone, dealt)
	for _, version := range []string{"a", "b"} {
		oneOf(t, id, version)
	}

	if _, err := root.Store.SetLock(p.b, &store.SiteLock{Reason: "a report", By: store.LockByAdmin}); err != nil {
		t.Fatal(err)
	}
	check("while version b is locked", everyone[:20], always("a"))
	if _, err := root.Store.SetLock(p.b, nil); err != nil {
		t.Fatal(err)
	}
	check("after the lock", everyone[:20], dealt)

	p.mustEnd(t, fs[1], "a")
	check("after the end", everyone[:20], always("a"))
	for _, f := range fs {
		sameOnBoth(t, "after the end", w, f, p.a, p.b)
	}
}

// What a follower's visitor does is counted on the writer for the version
// they got: the page views and the script's event, which the follower
// answers itself and sends on, and a form, which it forwards. A page that only
// the other version has changes nothing about it, and while version b is
// locked the visits are counted for neither. No address and no user agent goes
// with any of it.
func TestAFollowersVisitorsAreCountedForTheirVersion(t *testing.T) {
	t.Parallel()
	host, port := mailSink(t)
	w, fs, root := bootCluster(t, 1, func(r *rig) {
		r.over = map[string]string{"SITEBIN_FORMS_SMTP_HOST": host, "SITEBIN_FORMS_SMTP_PORT": port, "SITEBIN_FORMS_SMTP_FROM": "forms@sitebin.example"}
	})
	f := fs[0]
	p := newPair(t, root.Store)
	form, err := root.Store.AddForm(p.a, store.Form{Name: "enquiry", Recipient: "office@example.com"}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := root.Store.ConfirmForm(p.a, form.Key, form.Recipient, form.Seq); err != nil {
		t.Fatal(err)
	}
	waitSynced(t, w, f, 2*time.Minute)
	serveOn(t, w, w, f)
	id := p.start(t, w)
	caughtUp(t, w, f)

	addr := viewHost(f, p.a.ViewID)
	page := func(v abVisitor, target, want string) {
		t.Helper()
		if rec := visitFrom(t, f, v.ip, "GET", addr, target, "", navigation); contentOf(rec) != want {
			t.Fatalf("%s opens %s and gets %s, want %s", v.ip, target, contentOf(rec), want)
		}
	}
	event := func(v abVisitor) {
		t.Helper()
		body := `{"type":"event","payload":{"url":"https://` + addr + `/","name":"enquiry"}}`
		if rec := visitFrom(t, f, v.ip, "POST", addr, "/_sitebin/analytics/send", body,
			map[string]string{"Content-Type": "text/plain", "User-Agent": browserUA, "Sec-Fetch-Site": "same-origin"}); rec.Code != http.StatusNoContent {
			t.Fatalf("an event of %s = %d", v.ip, rec.Code)
		}
	}
	w.hits.holdBatches()
	var want []string
	va, vb := oneOf(t, id, "a"), oneOf(t, id, "b")
	for _, v := range []abVisitor{va, vb} {
		version := v.pick(id)
		stamp := abtest.Stamp(id, version)
		page(v, "/", version)
		page(v, "/only-b.html", "b") // either version: only b has it
		event(v)
		served := w.intake.served.Load()
		rec := visitFrom(t, f, v.ip, "POST", addr, "/_sitebin/forms/"+form.Key, "message=hello",
			map[string]string{"Content-Type": "application/x-www-form-urlencoded", "User-Agent": browserUA, "Referer": "https://" + addr + "/"})
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("a form of %s = %d %s", v.ip, rec.Code, rec.Body)
		}
		if w.intake.served.Load() == served {
			t.Error("the form was not forwarded to the writer")
		}
		want = append(want, "p / - "+stamp, "p /only-b.html - "+stamp, "e / enquiry "+stamp, "e / sitebin:form "+stamp)
	}
	if _, err := root.Store.SetLock(p.b, &store.SiteLock{Reason: "a report", By: store.LockByAdmin}); err != nil {
		t.Fatal(err)
	}
	caughtUp(t, w, f)
	page(vb, "/", "a")
	event(vb)
	want = append(want, "p / - none", "e / enquiry none")

	waitRecords(t, w.hits, p.a.ViewID, 8, f) // all but the two forms, which the writer counts itself
	f.stopHits()
	w.hits.release(t)
	w.api.AnalyticsRecorder().Flush()
	var got []string
	for _, r := range dayRecords(t, w.dir, p.a.ViewID) {
		name, stamp, path := r.N, r.Vr, r.P
		if name == "" {
			name = "-"
		}
		if stamp == "" {
			stamp = "none"
		}
		if path == "" {
			path = "/"
		}
		got = append(got, r.K+" "+path+" "+name+" "+stamp)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("the writer counted\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if recs := dayRecords(t, w.dir, p.b.ViewID); len(recs) != 0 {
		t.Errorf("version b's own statistics got %+v", recs)
	}
	for i, b := range w.hits.recorded() {
		for _, secret := range []string{va.ip, vb.ip, "Mozilla", "Chrome/"} {
			if strings.Contains(string(b.body), secret) {
				t.Errorf("batch %d carries %q", i+1, secret)
			}
		}
	}
}

// mailSink is a mail server for the forms' mailer: it takes every mail and
// drops it.
func mailSink(t *testing.T) (host, port string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	serve := func(c net.Conn) {
		defer c.Close()
		tp := textproto.NewConn(c)
		tp.PrintfLine("220 test")
		for {
			line, err := tp.ReadLine()
			if err != nil {
				return
			}
			switch strings.ToUpper(strings.TrimSpace(line)) {
			case "DATA":
				tp.PrintfLine("354 go ahead")
				if _, err := tp.ReadDotBytes(); err != nil {
					return
				}
				tp.PrintfLine("250 queued")
			case "QUIT":
				tp.PrintfLine("221 bye")
				return
			default:
				tp.PrintfLine("250 ok")
			}
		}
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serve(c)
		}
	}()
	host, port, err = net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return host, port
}

// A follower that may not serve version b, because its unit cannot be applied,
// serves everybody the site itself and counts them for no version. Once it may
// again, each visitor is back at theirs.
func TestAFollowerThatMayNotServeTheOtherVersion(t *testing.T) {
	t.Parallel()
	w, fs, root := bootCluster(t, 1)
	f := fs[0]
	p := newPair(t, root.Store)
	waitSynced(t, w, f, 2*time.Minute)
	serveOn(t, w, w, f)
	id := p.start(t, w)
	caughtUp(t, w, f)
	host, everyone := viewHost(f, p.a.ViewID), abVisitors(40)
	vb := oneOf(t, id, "b")
	count := func() { visitFrom(t, f, vb.ip, "GET", host, "/", "", navigation) }
	everyoneGets(t, "at first", f, host, everyone, func(v abVisitor) string { return v.pick(id) })
	count()

	metaPath := filepath.Join(p.b.Dir(), "meta.json")
	good, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(metaPath, []byte(`{"id":`), 0o644); err != nil {
		t.Fatal(err)
	}
	w.node.Journal().Mark(store.SiteUnit(p.b.ViewID), true)
	// The follower's next attempt to apply the unit ends this wait: it
	// refuses the writer's meta for good, and the site with it.
	waitFor(t, 2*time.Minute, "the follower refusing version b", func() bool { return !f.node.Serves(p.b.ViewID) })
	waitFor(t, time.Minute, "the follower in rotation all the same", f.node.InRotation)
	everyoneGets(t, "while version b may not be served", f, host, everyone, always("a"))
	count()

	if err := os.WriteFile(metaPath, good, 0o644); err != nil {
		t.Fatal(err)
	}
	w.node.Journal().Mark(store.SiteUnit(p.b.ViewID), true)
	waitFor(t, 2*time.Minute, "the follower serving version b again", func() bool { return f.node.Serves(p.b.ViewID) })
	caughtUp(t, w, f)
	everyoneGets(t, "afterwards", f, host, everyone, func(v abVisitor) string { return v.pick(id) })
	count()

	var got []string
	for _, r := range waitRecords(t, w.hits, p.a.ViewID, 3, f) {
		got = append(got, r.Vr)
	}
	slices.Sort(got)
	if want := []string{"", id + ":b", id + ":b"}; !slices.Equal(got, want) {
		t.Errorf("the three visits are counted for %q, want %q", got, want)
	}
}

// The four routes of a test are the writer's: a follower forwards each, and
// answers as the writer does. It writes nothing of its own. While what the
// writer changed is held on its way, the follower's copy of both sites is what
// it was before, and then exactly what the writer has.
func TestATestIsTheWritersToChange(t *testing.T) {
	t.Parallel()
	hs := newHolds()
	w, fs, root := bootCluster(t, 1, hs.tune)
	f := fs[0]
	p := newPair(t, root.Store)
	waitSynced(t, w, f, 2*time.Minute)
	serveOn(t, w, w, f)
	keepServing(t, f)
	forwarded := func(method, route string, body any) *httptest.ResponseRecorder {
		t.Helper()
		served := w.intake.served.Load()
		rec := call(t, f, method, p.a.EditID, route, p.apw, body)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s through the follower = %d %s", method, route, rec.Code, rec.Body)
		}
		if got := w.intake.served.Load() - served; got != 1 {
			t.Errorf("%s %s reached the writer %d times, want once", method, route, got)
		}
		return rec
	}
	copies := func() storetest.Snapshot {
		t.Helper()
		out := storetest.Snapshot{}
		for _, s := range []*store.Site{p.a, p.b} {
			for name, n := range storetest.Take(t, filepath.Join(f.dir, "sites", s.ViewID), storetest.Options{}) {
				out[s.ViewID+"/"+name] = n
			}
		}
		return out
	}
	// changed makes a change through the follower, and shows that it is made
	// on the writer and not on the follower.
	changed := func(what, route string, body any, made func(*store.Test) bool) {
		t.Helper()
		before := copies()
		let := hs.of(f).commits.hold(t, everythingOf(p.a, p.b))
		forwarded("POST", route, body)
		if m, ok := fileMeta(w.dir, p.a.ViewID); !ok || !made(m.Test) {
			t.Fatalf("%s through the follower is not in the writer's store: %+v", what, m.Test)
		}
		if st := hs.of(f).commits.next(t, what); st.step != "plan" {
			t.Fatalf("the first stop of %s is after %q, want before anything is written", what, st.step)
		}
		if d := storetest.Diff(before, copies()); len(d) > 0 {
			t.Errorf("the follower wrote for %s before the writer's change came:\n%s", what, strings.Join(d, "\n"))
		}
		let()
		waitApplied(t, w, f)
		sameOnBoth(t, "after "+what, w, f, p.a, p.b)
	}

	forwarded("GET", "/test/candidates", nil)
	forwarded("POST", "/test", p.settings(true))
	if m, _ := fileMeta(w.dir, p.a.ViewID); m.Test != nil {
		t.Errorf("a check before a start started a test: %+v", m.Test)
	}
	changed("a start", "/test", p.settings(false), func(x *store.Test) bool { return x.Running() })
	if fr, wr := forwarded("GET", "/test", nil), call(t, w, "GET", p.a.EditID, "/test", p.apw, nil); fr.Body.String() != wr.Body.String() {
		t.Errorf("the test's state through the follower is\n%s\nand on the writer\n%s", fr.Body, wr.Body)
	}
	changed("an end", "/test/end", map[string]string{"use": "a"}, func(x *store.Test) bool { return x != nil && !x.Running() && x.Outcome == "a" })
}

// The two sites of a test, and the test, arrive on a follower in any order.
// As long as it does not hold version b, everybody gets the site itself and is
// counted for no version. Newer files of version b that come before the test
// are nobody's version yet.
func TestATestAndItsSitesArriveInAnyOrder(t *testing.T) {
	t.Parallel()
	hs := newHolds()
	w, fs, root := bootCluster(t, 1, hs.tune)
	f := fs[0]
	waitSynced(t, w, f, 2*time.Minute)
	serveOn(t, w, w, f)
	keepServing(t, f)
	everyone, commits := abVisitors(40), hs.of(f).commits

	// The test comes before version b. The new site's commit stands before
	// anything of it is written, while the other one's is let through.
	letAll := commits.hold(t, func(u string) bool {
		id, ok := strings.CutPrefix(u, store.SiteUnit(""))
		return ok && !strings.Contains(id, "/")
	})
	var p abPair
	p.b, p.bpw = newVersion(t, root.Store, "b")
	if st := commits.next(t, "the new site"); st.unit != store.SiteUnit(p.b.ViewID) || st.step != "plan" {
		t.Fatalf("the first commit held is of %s, after %q", st.unit, st.step)
	}
	letB := commits.hold(t, unitOf(p.b)) // the commit above still stands: letAll alone lets it go
	p.a, p.apw = newVersion(t, root.Store, "a")
	if err := root.Store.SetAnalytics(p.a, &store.Analytics{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	id := p.start(t, w)
	// The other site's commits, which nothing holds, end this wait.
	waitFor(t, 2*time.Minute, "the test on the follower", func() bool {
		m, ok := fileMeta(f.dir, p.a.ViewID)
		return ok && m.Test.Running() && !pendingUnit(f, store.SiteUnit(p.a.ViewID))
	})
	if _, err := f.st.ByViewID(p.b.ViewID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the follower holds version b already: %v", err)
	}
	host, vb := viewHost(f, p.a.ViewID), oneOf(t, id, "b")
	everyoneGets(t, "before version b came", f, host, everyone, always("a"))
	visitFrom(t, f, vb.ip, "GET", host, "/", "", navigation)
	letAll()
	letB()
	waitApplied(t, w, f)
	everyoneGets(t, "once version b came", f, host, everyone, func(v abVisitor) string { return v.pick(id) })
	visitFrom(t, f, vb.ip, "GET", host, "/", "", navigation)
	var got []string
	for _, r := range waitRecords(t, w.hits, p.a.ViewID, 2, f) {
		got = append(got, r.Vr)
	}
	slices.Sort(got)
	if want := []string{"", id + ":b"}; !slices.Equal(got, want) {
		t.Errorf("the two visits are counted for %q, want %q", got, want)
	}

	// Version b's new files come before the test.
	q := newPair(t, root.Store)
	waitApplied(t, w, f)
	letA := commits.hold(t, unitOf(q.a))
	id = q.start(t, w)
	if err := root.Store.SaveFile(q.b, "index.html", strings.NewReader(abPage("b", "2"))); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Minute, "version b's new page on the follower", func() bool {
		body, _ := siteFile(f.dir, q.b.ViewID, "index.html")
		return body == abPage("b", "2")
	})
	host = viewHost(f, q.a.ViewID)
	everyoneGets(t, "before the test came", f, host, everyone, always("a"))
	letA()
	waitApplied(t, w, f)
	everyoneGets(t, "once the test came", f, host, everyone, func(v abVisitor) string { return v.pick(id) })
}

// A test ends with version b, whose files replace the site's. At every step of
// a follower's way there a visitor gets the pages of one version, never some
// of each, and nobody is counted for version a who was served version b's
// pages. So it is when the follower lists the site before the end and fetches
// a page after it, and holds a site that is half of each until its next
// attempt, and when what arrives is a take-over that broke off on the writer.
//
// Not when version b's site is deleted right after the end: a follower that
// holds half of each then and hears of the deletion first serves that half, until
// its next attempt, or until it leaves the rotation some seconds later.
func TestTheOtherVersionsFilesReachAFollowerWhole(t *testing.T) {
	t.Parallel()
	hs := newHolds()
	w, fs, root := bootCluster(t, 1, hs.tune)
	f := fs[0]
	step, during, broken := newPair(t, root.Store), newPair(t, root.Store), newPair(t, root.Store)
	waitSynced(t, w, f, 2*time.Minute)
	serveOn(t, w, w, f)
	keepServing(t, f)
	stepID, duringID, brokenID := step.start(t, w), during.start(t, w), broken.start(t, w)
	waitApplied(t, w, f)
	hold := hs.of(f)

	// mixed reports whether the follower's copy of version a's folder holds
	// pages of version b while the site is not version b yet.
	mixed := func(p abPair) bool {
		m, ok := fileMeta(f.dir, p.a.ViewID)
		first, _ := siteFile(f.dir, p.a.ViewID, "p1.html")
		return ok && m.Test.Running() && versionOf(first) == "b"
	}
	run := func(name string, p abPair, id string, end func(), after func(*store.Test) bool) {
		t.Run(name, func(t *testing.T) {
			host := viewHost(f, p.a.ViewID)
			l := &looker{n: f, host: host, who: []abVisitor{oneOf(t, id, "a"), oneOf(t, id, "b")}}
			l.look(t, "before the end")
			hold.commits.hold(t, unitOf(p.a))
			end()
			seen := 0
			hold.commits.through(t, w, f, func(step string) {
				when := "after " + step
				if mixed(p) {
					when += ", with version b's pages on the site"
					seen++
				}
				l.look(t, when)
			})
			if seen == 0 {
				t.Fatal("no commit was seen with version b's pages in place and the test still running: nothing was shown")
			}
			l.look(t, "at the end")
			l.requireCounted(t, w.hits, p.a.ViewID)
			everyoneGets(t, "at the end", f, host, abVisitors(20), always("b"))
			if m, ok := fileMeta(f.dir, p.a.ViewID); !ok || !after(m.Test) {
				t.Errorf("in the end the test on the follower is %+v", m.Test)
			}
			sameOnBoth(t, "at the end", w, f, p.a, p.b)
		})
	}
	ended := func(x *store.Test) bool { return x != nil && !x.Running() && x.Outcome == "b" }
	run("step by step", step, stepID, func() { step.mustEnd(t, w, "b") }, ended)
	run("in the middle of a fetch", during, duringID, func() {
		reached, open := hold.requests.hold(t, asksFor(during.a, "p1.html"))
		if err := root.Store.SaveFile(during.a, "p1.html", strings.NewReader(abPage("a", "2"))); err != nil {
			t.Fatal(err)
		}
		// The follower's request for the page it lacks ends this wait. The
		// commit before it, if any, stands still until it is let go.
		waitReached(t, hold.commits, reached, f)
		during.mustEnd(t, w, "b")
		open()
	}, ended)
	run("broken off on the writer", broken, brokenID, func() {
		// The follower lists the files once all of it has happened, so they
		// come in one commit.
		_, open := hold.requests.hold(t, lists(broken.a))
		broken.breakOff(t, root.Store)
		open()
	}, func(x *store.Test) bool { return x.Running() && x.Ending == "b" })
}

// waitReached waits for reached and lets the commits held go on meanwhile.
func waitReached(t *testing.T, s *commitHold, reached <-chan struct{}, f *testNode) {
	t.Helper()
	bound := time.After(2 * time.Minute)
	for {
		select {
		case <-reached:
			return
		case st := <-s.at:
			close(st.goOn)
		case <-bound:
			t.Fatalf("the follower never asked for the page\nlog:\n%s", tail(f.logs.String()))
		}
	}
}

// A take-over of version b's files that broke off on the writer leaves its site
// half of each version. Every node serves everybody version b whole from then
// on and counts nobody for a version, version a cannot be kept, and ending the
// test with version b again, through the follower, finishes it.
func TestABrokenOffTakeOverIsServedWholeByEveryNode(t *testing.T) {
	t.Parallel()
	w, fs, root := bootCluster(t, 1)
	f := fs[0]
	p := newPair(t, root.Store)
	waitSynced(t, w, f, 2*time.Minute)
	serveOn(t, w, w, f)
	id := p.start(t, w)
	p.breakOff(t, root.Store)
	caughtUp(t, w, f)
	host, everyone := viewHost(f, p.a.ViewID), abVisitors(40)
	for _, n := range []*testNode{w, f} {
		everyoneGets(t, "half finished", n, host, everyone, always("b"))
	}
	for _, version := range []string{"a", "b"} {
		visitFrom(t, f, oneOf(t, id, version).ip, "GET", host, "/", "", navigation)
	}
	for _, r := range waitRecords(t, w.hits, p.a.ViewID, 2, f) {
		if r.Vr != "" {
			t.Errorf("a visit is counted for %s while everybody gets version b", r.Vr)
		}
	}
	if rec := p.end(t, f, "a"); rec.Code != http.StatusConflict {
		t.Errorf("keeping version a = %d %s, want a refusal", rec.Code, rec.Body)
	}
	p.mustEnd(t, f, "b")
	caughtUp(t, w, f)
	for _, n := range []*testNode{w, f} {
		everyoneGets(t, "finished", n, host, everyone, always("b"))
		requireIsVersionB(t, n, p)
	}
}

// requireIsVersionB fails the test unless n's copy of the site is version b,
// every page of it and none of version a's, with its test ended.
func requireIsVersionB(t *testing.T, n *testNode, p abPair) {
	t.Helper()
	name := n.node.Self().Name
	for _, page := range append(slices.Clone(abShared), "only-b.html") {
		if body, ok := siteFile(n.dir, p.a.ViewID, page); !ok || versionOf(body) != "b" {
			t.Errorf("%s of the site on %s is %q", page, name, body)
		}
	}
	if _, ok := siteFile(n.dir, p.a.ViewID, "only-a.html"); ok {
		t.Errorf("the site on %s still has version a's own page", name)
	}
	if m, ok := fileMeta(n.dir, p.a.ViewID); !ok || m.Test == nil || m.Test.Running() || m.Test.Outcome != "b" {
		t.Errorf("the test on %s did not end with version b: %+v", name, m.Test)
	}
}

// A follower becomes the writer because the writer is gone. A test goes on
// there with the same visitors at the same version. A take-over that was
// broken off on the old writer, and one the follower held half of when the
// writer went, are both what they are on the new one: everybody gets version
// b whole, version a cannot be kept, and ending the test with version b again
// finishes it on every node.
func TestATestOutlivesItsWriter(t *testing.T) {
	t.Parallel()
	hs := newHolds()
	c := bootRoles(t, 2, hs.tune)
	w, tn, f := c.node("node-w"), c.node("node-f1"), c.node("node-f2")
	runs, broken, half := newPair(t, c.root.Store), newPair(t, c.root.Store), newPair(t, c.root.Store)
	id := runs.start(t, w)
	broken.start(t, w)
	broken.breakOff(t, c.root.Store)
	half.start(t, w)
	waitApplied(t, w, tn)
	waitApplied(t, w, f)

	// T lists the site, then the test ends with version b, then T fetches a
	// page: T holds half of each, and its next attempt never gets an answer.
	requests := hs.of(tn).requests
	reached, open := requests.hold(t, asksFor(half.a, "p1.html"))
	if err := c.root.Store.SaveFile(half.a, "p1.html", strings.NewReader(abPage("a", "2"))); err != nil {
		t.Fatal(err)
	}
	arrives(t, reached, "T's request for the page", tn)
	half.mustEnd(t, w, "b")
	waitApplied(t, w, f)
	again, _ := requests.hold(t, lists(half.a))
	open()
	arrives(t, again, "T's next attempt", tn)
	for page, want := range map[string]string{"p1.html": "b", "index.html": "a"} {
		if body, _ := siteFile(tn.dir, half.a.ViewID, page); versionOf(body) != want {
			t.Fatalf("%s of the site on T is %q, want version %s's: T does not hold half of each", page, body, want)
		}
	}

	c.stop(t, "node-w")
	c.promote(t, "node-f1")
	live := []string{"node-f1", "node-f2"}
	c.settle(t, time.Minute, func() string { return c.settled("node-f1", c.epoch+1, live...) })
	c.settle(t, 2*time.Minute, func() string {
		if p := f.node.Replica().Progress(); p.Applied.Epoch != c.epoch+1 || !p.Reconciled {
			return fmt.Sprintf("F applied %v (reconciled %v)", p.Applied, p.Reconciled)
		}
		return ""
	})
	tn = c.node("node-f1")
	caughtUp(t, tn, f)
	waitFor(t, time.Minute, "T in rotation", tn.node.InRotation)

	everyone := abVisitors(60)
	for _, n := range []*testNode{tn, f} {
		everyoneGets(t, "the running test", n, viewHost(n, runs.a.ViewID), everyone, func(v abVisitor) string { return v.pick(id) })
		everyoneGets(t, "the take-over broken off", n, viewHost(n, broken.a.ViewID), everyone, always("b"))
		everyoneGets(t, "the take-over T held half of", n, viewHost(n, half.a.ViewID), everyone, always("b"))
	}
	for name, p := range map[string]abPair{"broken off": broken, "held half": half} {
		if rec := p.end(t, f, "a"); rec.Code != http.StatusConflict {
			t.Errorf("%s: keeping version a = %d %s, want a refusal", name, rec.Code, rec.Body)
		}
		p.mustEnd(t, f, "b")
	}
	runs.mustEnd(t, f, "a")
	caughtUp(t, tn, f)
	for _, n := range []*testNode{tn, f} {
		requireIsVersionB(t, n, broken)
		requireIsVersionB(t, n, half)
		everyoneGets(t, "after the end", n, viewHost(n, runs.a.ViewID), everyone[:20], always("a"))
	}
}

// A test needs nodes that know it. A follower whose writer serves by a newer
// format than its own applies nothing, says so and leaves the rotation, so
// nobody gets the wrong version from it; updated, it catches up. A follower
// that is newer than its writer goes on as before, which is the order an
// update takes: followers first.
func TestATestReachesOnlyNodesThatKnowIt(t *testing.T) {
	t.Parallel()
	hs := newHolds()
	w, fs, root := bootCluster(t, 1, hs.tune)
	f := fs[0]
	p := newPair(t, root.Store)
	waitSynced(t, w, f, 2*time.Minute)
	serveOn(t, w, w, f)
	host := viewHost(f, p.a.ViewID)

	// writerFormat makes every journal answer name format from now on, and waits
	// until the follower has it from one. Its poll of the journal ends the wait:
	// it is out there already, or sent soon, and a mark has it answered at once.
	writerFormat := func(format int) {
		t.Helper()
		answer := func(req *http.Request, resp *http.Response) (*http.Response, error) {
			if req.URL.Path != repl.JournalPath {
				return resp, nil
			}
			return withFormat(resp, format)
		}
		hs.of(f).requests.answer.Store(&answer)
		w.node.Journal().Mark(store.SiteUnit(p.a.ViewID), true)
		waitFor(t, 2*time.Minute, fmt.Sprintf("the writer's format %d on the follower", format), func() bool {
			return f.node.Replica().Progress().WriterFormat == format
		})
	}
	inRotation := func() bool { f.node.PollOnce(t.Context()); return f.node.InRotation() }

	// An older writer: it has no tests, and everything else arrives.
	writerFormat(store.ServingFormat - 1)
	if err := root.Store.SaveFile(p.a, "index.html", strings.NewReader(abPage("a", "2"))); err != nil {
		t.Fatal(err)
	}
	waitApplied(t, w, f)
	if body, _ := siteFile(f.dir, p.a.ViewID, "index.html"); body != abPage("a", "2") {
		t.Errorf("a page from an older writer did not arrive: %q", body)
	}
	// Nothing is pending any more, so its next decision ends this wait.
	waitFor(t, time.Minute, "a follower newer than its writer in rotation", inRotation)
	everyoneGets(t, "with an older writer", f, host, abVisitors(20), always("a"))

	// A newer writer.
	writerFormat(store.ServingFormat + 1)
	before := storetest.Take(t, filepath.Join(f.dir, "sites"), storetest.Options{})
	id := p.start(t, w)
	if err := w.node.Journal().Flush(); err != nil {
		t.Fatal(err)
	}
	head, err := w.node.Journal().Head()
	if err != nil {
		t.Fatal(err)
	}
	// The next journal answer, which carries the start, ends this wait, and the
	// decision after it the next one.
	waitFor(t, 2*time.Minute, "the start in a journal answer", func() bool { return f.node.Replica().Progress().Head.Seq >= head.Seq })
	waitFor(t, time.Minute, "the follower out of rotation", func() bool { return !inRotation() })
	if d := storetest.Diff(before, storetest.Take(t, filepath.Join(f.dir, "sites"), storetest.Options{})); len(d) > 0 {
		t.Errorf("the follower applied something of a newer format:\n%s", strings.Join(d, "\n"))
	}
	if !strings.Contains(f.logs.String(), "level=ERROR msg=\"repl: the writer's serving format is newer than this binary's") {
		t.Errorf("the follower did not log it:\n%s", tail(f.logs.String()))
	}
	rec := visit(t, f, "GET", host, "/", "", nil)
	isGate503(t, "a page of the site", rec.Code, rec.Header())

	// The same format again, as after its update.
	hs.of(f).requests.answer.Store(nil)
	w.node.Journal().Mark(store.SiteUnit(p.a.ViewID), true)
	waitFor(t, 2*time.Minute, "the follower back in rotation", inRotation)
	caughtUp(t, w, f)
	everyoneGets(t, "after the update", f, host, abVisitors(100), func(v abVisitor) string { return v.pick(id) })
}

// withFormat is the journal's answer resp with its serving format replaced.
func withFormat(resp *http.Response, format int) (*http.Response, error) {
	defer resp.Body.Close()
	var a map[string]json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&a); err != nil {
		return nil, err
	}
	if _, ok := a["serving_format"]; ok {
		a["serving_format"] = json.RawMessage(strconv.Itoa(format))
	}
	b, err := json.Marshal(a)
	if err != nil {
		return nil, err
	}
	resp.Body, resp.ContentLength = io.NopCloser(bytes.NewReader(b)), int64(len(b))
	resp.Header.Set("Content-Length", strconv.Itoa(len(b)))
	return resp, nil
}
