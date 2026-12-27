//go:build ee

package ee

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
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

	"github.com/ittrail/sitebin.io/ee/account"
	"github.com/ittrail/sitebin.io/ee/cluster"
	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

// clusterTestVersion is the release every node of the console's clusters
// runs: a follower is promotable only at a release it can compare with the
// writer's.
const clusterTestVersion = "1.0.2"

// clusterConsole is a cluster writer's provider with the operator signed in.
type clusterConsole struct {
	p      *provider
	mux    http.Handler
	cookie *http.Cookie
	csrf   string
	dir    string // the writer's data folder
	addr   string // the writer's cluster address
	tokens []string
}

// clusterMember is a bare follower node of a console's cluster.
type clusterMember struct {
	n    *cluster.Node
	dir  string
	addr string
	stop func()
}

// envWith answers the variables in over itself and every other one from
// the process's environment.
func envWith(over map[string]string) func(string) string {
	return func(k string) string {
		if v, ok := over[k]; ok {
			return v
		}
		return os.Getenv(k)
	}
}

// consoleEnv sets the instance's account settings, the same on every node,
// and keeps the default logger's lines out of the test's output.
func consoleEnv(t *testing.T) {
	t.Helper()
	linesAt(t, slog.LevelInfo)
	t.Setenv("SITEBIN_ACCOUNT_MODE", "tiers")
	t.Setenv("SITEBIN_TIERS", adminTiersJSON)
	t.Setenv("SITEBIN_DEFAULT_TIER", "free")
	t.Setenv("SITEBIN_ADMIN_ACCOUNTS", "boss@example.com")
}

// bootNode boots the cluster node of dir, listening on addr, quiet and
// fast, with over in its environment. stop ends it and waits for it; the
// test's end stops it too.
func bootNode(t *testing.T, dir, addr string, over map[string]string) (*cluster.Node, context.Context, func()) {
	t.Helper()
	env := map[string]string{"SITEBIN_CLUSTER_LISTEN": addr}
	for k, v := range over {
		env[k] = v
	}
	ctx, cancel := context.WithCancel(context.Background())
	n, err := cluster.Boot(ctx, dir, envWith(env), cluster.Options{Version: clusterTestVersion, PollEvery: 50 * time.Millisecond, Logger: quietSlog()})
	if err != nil || n == nil {
		cancel()
		t.Fatalf("Boot = %v, %v", n, err)
	}
	// Its Caddy listens, as a running node's does once it started: the
	// rotation it reports follows its /serve, which answers 503 until then.
	n.EdgeReady()
	var once sync.Once
	stop := func() { once.Do(func() { cancel(); <-n.Done() }) }
	t.Cleanup(stop)
	waitListening(t, addr)
	return n, ctx, stop
}

// consoleOn boots the node of dir and a provider on it with host, and
// answers the provider and its routes.
func consoleOn(t *testing.T, dir, addr string, over map[string]string, host ext.Host) (*provider, http.Handler) {
	t.Helper()
	n, ctx, _ := bootNode(t, dir, addr, over)
	p := newProvider()
	p.cluster, p.clusterCtx = n, ctx
	if err := initT(t, p, host); err != nil {
		t.Fatalf("Init: %v", err)
	}
	mux := http.NewServeMux()
	for pat, h := range p.PublicRoutes() {
		mux.Handle(pat, h)
	}
	return p, mux
}

// bootConsole boots the writer of dir and a provider on it, and signs the
// operator up.
func bootConsole(t *testing.T, dir, addr string, over map[string]string, sites *fakeSites) *clusterConsole {
	t.Helper()
	return bootConsoleOn(t, dir, addr, over, writerHost(dir, sites))
}

// bootConsoleOn is bootConsole with the provider on host.
func bootConsoleOn(t *testing.T, dir, addr string, over map[string]string, host ext.Host) *clusterConsole {
	t.Helper()
	p, mux := consoleOn(t, dir, addr, over, host)
	cookie, _ := adminUser(t, p, mux, "boss@example.com", "admin")
	acc, err := p.accounts.ByEmail("boss@example.com")
	if err != nil {
		t.Fatal(err)
	}
	return &clusterConsole{p: p, mux: mux, cookie: cookie, csrf: p.csrf(acc), dir: dir, addr: addr}
}

// setupClusterConsole makes a one-node cluster, node-a, and boots its
// console.
func setupClusterConsole(t *testing.T, over map[string]string) *clusterConsole {
	t.Helper()
	return setupClusterConsoleOn(t, over, func(dir string) ext.Host {
		return writerHost(dir, &fakeSites{infos: map[string]ext.SiteInfo{}})
	})
}

// setupClusterConsoleOn is setupClusterConsole with the provider on the
// host that host makes for node-a's data folder.
func setupClusterConsoleOn(t *testing.T, over map[string]string, host func(dir string) ext.Host) *clusterConsole {
	t.Helper()
	consoleEnv(t)
	dir, addr := t.TempDir(), freeClusterAddr(t)
	if _, err := cluster.Init(dir, cluster.InitOptions{Name: "node-a", Address: addr, Version: clusterTestVersion, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	writeTestSecret(t, dir)
	openCoreStore(t, dir)
	return bootConsoleOn(t, dir, addr, over, host(dir))
}

// blindHost is the writer's fake host whose data folder, while blind is
// set, is a path no system can look up: every check of it fails, as on a
// folder this node cannot read.
type blindHost struct {
	*hitsClusterHost
	blind atomic.Bool
}

func (h *blindHost) DataDir() string {
	if h.blind.Load() {
		return h.hitsClusterHost.DataDir() + "\x00"
	}
	return h.hitsClusterHost.DataDir()
}

// openCoreStore opens the core's store on a writer's folder, as every start
// does before the node serves: it makes the folders followers copy.
func openCoreStore(t *testing.T, dir string) {
	t.Helper()
	if _, err := store.New(dir, "sitebin.example", 0, 0); err != nil {
		t.Fatal(err)
	}
}

// joinMember joins a fresh folder as name to the writer at waddr with tok,
// and boots it with over in its environment.
func joinMember(t *testing.T, waddr, tok, name string, over map[string]string) *clusterMember {
	t.Helper()
	dir, addr := t.TempDir(), freeClusterAddr(t)
	cfg := cluster.Config{Join: waddr, JoinToken: tok, Name: name, Address: addr}
	if _, err := cluster.Join(context.Background(), dir, cfg, clusterTestVersion); err != nil {
		t.Fatalf("join %s: %v", name, err)
	}
	n, _, stop := bootNode(t, dir, addr, over)
	return &clusterMember{n: n, dir: dir, addr: addr, stop: stop}
}

// join adds the follower name to the console's cluster.
func (c *clusterConsole) join(t *testing.T, name string, over map[string]string) *clusterMember {
	t.Helper()
	tok, _, err := cluster.CreateToken(c.dir, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	c.tokens = append(c.tokens, tok)
	return joinMember(t, c.addr, tok, name, over)
}

// followerConsole joins name to the console's cluster and boots a console
// on it. A follower signs nobody up: the operator's session works there once
// their account has reached it.
func (c *clusterConsole) followerConsole(t *testing.T, name string) *clusterConsole {
	t.Helper()
	tok, _, err := cluster.CreateToken(c.dir, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	c.tokens = append(c.tokens, tok)
	dir, addr := t.TempDir(), freeClusterAddr(t)
	if _, err := cluster.Join(context.Background(), dir, cluster.Config{Join: c.addr, JoinToken: tok, Name: name, Address: addr}, clusterTestVersion); err != nil {
		t.Fatalf("join %s: %v", name, err)
	}
	p, mux := consoleOn(t, dir, addr, nil, &clusterHost{fakeHost: &fakeHost{dir: dir, sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}})
	if !p.Follower() {
		t.Fatalf("%s is no follower", name)
	}
	var acc *account.Account
	waitUpTo(t, time.Minute, "the operator's account on "+name, func() bool {
		a, err := p.accounts.ByEmail("boss@example.com")
		if err != nil || a.Tier != "admin" {
			return false
		}
		acc = a
		return true
	})
	return &clusterConsole{p: p, mux: mux, cookie: c.cookie, csrf: p.csrf(acc), dir: dir, addr: addr}
}

// waitUpTo waits up to d for cond.
func waitUpTo(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(d); !cond(); {
		if time.Now().After(deadline) {
			t.Fatalf("not within %s: %s", d, what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitReport waits until the writer's latest report of m satisfies cond.
func (c *clusterConsole) waitReport(t *testing.T, m *clusterMember, what string, cond func(cluster.PeerStatus) bool) {
	t.Helper()
	id := m.n.Self().NodeID
	waitUpTo(t, time.Minute, m.n.Self().Name+": "+what, func() bool {
		for _, r := range c.p.cluster.Reports() {
			if r.NodeID == id {
				return cond(r)
			}
		}
		return false
	})
}

// freshReport: the member reported within the last 5 s, and the writer's
// last poll of it was answered.
func freshReport(r cluster.PeerStatus) bool {
	return r.Currency != nil && len(r.Fingerprint) > 0 && r.LastError == "" && !r.ReportedAt.IsZero() && time.Since(r.ReportedAt) < 5*time.Second
}

// promotableReport: a fresh report that a switch to the member passes.
func promotableReport(r cluster.PeerStatus) bool {
	return freshReport(r) && r.Currency.Promotable && len(r.Unreachable) == 0
}

func (c *clusterConsole) post(path string, fields url.Values) *httptest.ResponseRecorder {
	v := url.Values{"csrf": {c.csrf}}
	for k, x := range fields {
		v[k] = x
	}
	r := form(v)
	r.URL.Path = "/account/admin/cluster/" + path
	r.AddCookie(c.cookie)
	// The operator has just signed in again (freshsignin_test.go).
	if id, ver, ok := c.p.sessions.Validate(r); ok {
		r.AddCookie(c.p.sessions.FreshCookie(id, ver, time.Now()))
	}
	return serve(c.mux, r)
}

func (c *clusterConsole) get(t *testing.T) (clusterView, string) {
	t.Helper()
	w := getAs(c.mux, "/account/api/admin/cluster", c.cookie)
	if w.Code != http.StatusOK {
		t.Fatalf("GET = %d %s", w.Code, w.Body)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type = %q", ct)
	}
	var v clusterView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatalf("%v: %s", err, w.Body)
	}
	return v, w.Body.String()
}

func (c *clusterConsole) state(t *testing.T) cluster.State {
	t.Helper()
	st, err := c.p.cluster.State()
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// consoleAnswer is a POST's JSON answer.
type consoleAnswer struct {
	OK      bool      `json:"ok"`
	Error   string    `json:"error"`
	Force   bool      `json:"force"`
	ID      string    `json:"id"`
	Node    string    `json:"node"`
	Serving bool      `json:"serving"`
	Removed string    `json:"removed"`
	Token   string    `json:"token"`
	Expires time.Time `json:"expires"`
	Join    string    `json:"join"`
}

func answerOf(t *testing.T, w *httptest.ResponseRecorder, code int) consoleAnswer {
	t.Helper()
	if w.Code != code {
		t.Fatalf("answer = %d %s, want %d", w.Code, w.Body, code)
	}
	var a consoleAnswer
	if err := json.Unmarshal(w.Body.Bytes(), &a); err != nil {
		t.Fatalf("%v: %s", err, w.Body)
	}
	return a
}

// handoverText is what the console answers while a switch runs.
const handoverText = "A switchover is running on this node; the cluster state is frozen until it ends."

// startSwitch asks the console to switch the writer to m, again for up to
// 30 s while the switch's checks refuse it for a moment (a report that
// lags, or a poll that timed out under a loaded run), and answers the
// switch's id.
func (c *clusterConsole) startSwitch(t *testing.T, m *clusterMember, extra url.Values) string {
	t.Helper()
	fields := url.Values{"node": {m.n.Self().Name}}
	for k, v := range extra {
		fields[k] = v
	}
	for deadline := time.Now().Add(30 * time.Second); ; {
		w := c.post("switch", fields)
		if w.Code == http.StatusAccepted {
			a := answerOf(t, w, http.StatusAccepted)
			if !a.OK || a.ID == "" {
				t.Fatalf("a switch's answer without its id: %s", w.Body)
			}
			return a.ID
		}
		if w.Code != http.StatusConflict || time.Now().After(deadline) {
			t.Fatalf("switch = %d %s", w.Code, w.Body)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// heldSwitch starts a switch of the writer to m with force and holds it
// at its pause step through the test hold, its record written, until the
// test ends. The console's node must boot with SITEBIN_CLUSTER_TEST_HOLD.
func (c *clusterConsole) heldSwitch(t *testing.T, m *clusterMember, extra url.Values) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(c.dir, filepath.FromSlash(cluster.TestHoldFile)), []byte("paused"), 0o600); err != nil {
		t.Fatal(err)
	}
	fields := url.Values{"force": {"1"}}
	for k, v := range extra {
		fields[k] = v
	}
	id := c.startSwitch(t, m, fields)
	waitUpTo(t, time.Minute, "the switch held at its pause", func() bool {
		h := c.p.cluster.HandoverStatus()
		return h.ID == id && h.Step == "paused"
	})
	return id
}

var holdEnv = map[string]string{"SITEBIN_CLUSTER_TEST_HOLD": "1"}

func rowOf(t *testing.T, v clusterView, name string) clusterNodeView {
	t.Helper()
	for _, n := range v.Nodes {
		if n.Name == name {
			return n
		}
	}
	t.Fatalf("no row for %s in %+v", name, v.Nodes)
	return clusterNodeView{}
}

// writeSetAside leaves a set-aside's record in dataDir, as a node does that
// set its writes aside.
func writeSetAside(t *testing.T, dataDir, name string, sa cluster.SetAside) {
	t.Helper()
	dir := filepath.Join(dataDir, filepath.FromSlash(cluster.DivergedDir), name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(sa)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "set-aside.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Three nodes: node-b serves and could take over, node-c runs another mail
// configuration and has stopped. Every column comes from what the writer
// holds of each, and nothing that proves a member or a configuration, nor
// a setting's value, is in the answer.
func TestAdminClusterJSON(t *testing.T) {
	const adminKey = "stack-admin-key-of-the-console-test"
	key := map[string]string{"SITEBIN_STACK_ADMIN_KEY": adminKey}
	c := setupClusterConsole(t, key)
	b := c.join(t, "node-b", key)
	cn := c.join(t, "node-c", map[string]string{"SITEBIN_STACK_ADMIN_KEY": adminKey, "SITEBIN_SMTP_FROM": "other@example.com"})
	aID, bID, cID := c.p.cluster.Self().NodeID, b.n.Self().NodeID, cn.n.Self().NodeID

	// node-b reports two set-asides: one with its reasons, and one without,
	// as an older release reports them.
	bAt := time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Second)
	bDir := "1-" + bAt.Format("20060102T150405Z")
	oldAt := bAt.Add(-time.Hour)
	oldDir := "1-" + oldAt.Format("20060102T150405Z")
	b.n.SetSetAside([]cluster.SetAsideSummary{
		{Dir: bDir, Epoch: 1, AfterSeq: 7, Units: 3, Why: []string{"containers"}, At: bAt},
		{Dir: oldDir, Epoch: 1, AfterSeq: 5, Units: 1, At: oldAt},
	})
	answerOf(t, c.post("serve", url.Values{"node": {"node-b"}, "on": {"1"}}), http.StatusOK)
	c.waitReport(t, b, "a promotable report in rotation with its set-asides", func(r cluster.PeerStatus) bool {
		return promotableReport(r) && r.Currency.InRotation && len(r.SetAside) == 2
	})
	c.waitReport(t, cn, "a report with its configuration", func(r cluster.PeerStatus) bool {
		return freshReport(r) && len(r.Unreachable) == 0 && slices.Equal(r.Currency.ConfigDiffers, []string{"mail"})
	})
	aAt := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	aDir := "1-" + aAt.Format("20060102T150405Z")
	writeSetAside(t, c.dir, aDir, cluster.SetAside{Epoch: 1, AfterSeq: 4, Units: []string{"site:one", "site:two"}, Why: []string{"journal", "git"}, At: aAt, Node: aID})

	cn.stop()
	c.waitReport(t, cn, "the writer's poll fails", func(r cluster.PeerStatus) bool { return r.LastError != "" })
	c.waitReport(t, b, "node-c unreachable", func(r cluster.PeerStatus) bool {
		return freshReport(r) && slices.Contains(r.Unreachable, cID)
	})

	v, body := c.get(t)
	st := c.state(t)
	if v.ClusterID != st.ClusterID || v.Epoch != 1 || v.Self != aID || len(v.Nodes) != 3 {
		t.Fatalf("view = %s", body)
	}
	a := rowOf(t, v, "node-a")
	if a.ID != aID || a.Role != "writer" || a.Epoch != 1 || a.Version != clusterTestVersion || a.Address != c.addr ||
		!a.Serving || !a.InRotation || !a.ServingCurrent || a.Replicas != "primary" || !a.LastContact.IsZero() {
		t.Errorf("node-a = %+v", a)
	}
	bv := rowOf(t, v, "node-b")
	if bv.ID != bID || bv.Role != "follower" || bv.Epoch != 1 || bv.Version != clusterTestVersion || bv.Address != b.addr ||
		!bv.Serving || !bv.InRotation || !bv.ServingCurrent || !bv.Promotable || bv.Behind != 0 || bv.Replicas != "—" ||
		len(bv.UnreachableFrom) != 0 || len(bv.ConfigDiffers) != 0 || !bv.ConfigKnown {
		t.Errorf("node-b = %+v", bv)
	}
	if bv.LastContact.IsZero() || time.Since(bv.LastContact) > time.Minute {
		t.Errorf("node-b's last contact = %v", bv.LastContact)
	}
	cv := rowOf(t, v, "node-c")
	if cv.ID != cID || cv.Role != "follower" || cv.Version != clusterTestVersion || cv.Serving || cv.InRotation || cv.Promotable ||
		!slices.Equal(cv.ConfigDiffers, []string{"mail"}) || !slices.Equal(cv.UnreachableFrom, []string{"node-a", "node-b"}) || cv.Replicas != "—" {
		t.Errorf("node-c = %+v", cv)
	}
	if !strings.Contains(strings.Join(cv.Reasons, "; "), "configuration differs from the writer's: mail") {
		t.Errorf("node-c's reasons = %q", cv.Reasons)
	}
	if len(v.History) != 1 || v.History[0].Kind != cluster.KindInit || v.History[0].Writer != aID {
		t.Errorf("history = %+v", v.History)
	}
	if v.Handover.ID != "" || len(v.Warnings) != 0 || v.HotCopies != nil || strings.Contains(body, `"hot_copies"`) {
		t.Errorf("handover %+v, warnings %q, hot copies %q", v.Handover, v.Warnings, v.HotCopies)
	}
	// Every node's reasons, its own from its folder and another's from its
	// report; a list a node did not report stays null.
	want := []clusterSetAside{
		{Node: "node-a", Dir: aDir, Epoch: 1, AfterSeq: 4, Units: 2, Why: []string{"journal", "git"}, At: aAt},
		{Node: "node-b", Dir: oldDir, Epoch: 1, AfterSeq: 5, Units: 1, Why: nil, At: oldAt},
		{Node: "node-b", Dir: bDir, Epoch: 1, AfterSeq: 7, Units: 3, Why: []string{"containers"}, At: bAt},
	}
	if len(v.SetAside) != len(want) {
		t.Fatalf("set-asides = %+v", v.SetAside)
	}
	for i, w := range want {
		g := v.SetAside[i]
		if g.Node != w.Node || g.Dir != w.Dir || g.Epoch != w.Epoch || g.AfterSeq != w.AfterSeq || g.Units != w.Units ||
			!slices.Equal(g.Why, w.Why) || (g.Why == nil) != (w.Why == nil) || !g.At.Equal(w.At) {
			t.Errorf("set-aside %d = %+v, want %+v", i, g, w)
		}
	}
	if !strings.Contains(body, `"dir":"`+oldDir+`"`) || !strings.Contains(body, `"why":null`) {
		t.Errorf("a set-aside without reasons is not null in the JSON: %s", body)
	}
	for _, key := range []string{`"in_rotation"`, `"serving_current"`, `"lag_seconds"`, `"unreachable_from"`, `"config_differs"`, `"replicas":"—"`, `"set_aside"`, `"warnings":[]`} {
		if !strings.Contains(body, key) {
			t.Errorf("the JSON has no %s", key)
		}
	}

	// Nothing that proves a member, a configuration or a join.
	for _, fp := range []cluster.Fingerprint{c.p.cluster.Fingerprint(), b.n.Fingerprint(), cn.n.Fingerprint()} {
		for g, d := range fp {
			if strings.Contains(body, d) {
				t.Errorf("the %s digest is in the JSON", g)
			}
		}
	}
	for _, e := range st.Nodes {
		if strings.Contains(body, e.Fingerprint) {
			t.Errorf("%s's certificate fingerprint is in the JSON", e.Name)
		}
	}
	for _, tok := range c.tokens {
		if strings.Contains(body, tok) {
			t.Error("a join token is in the JSON")
		}
	}
	secret, err := os.ReadFile(filepath.Join(c.dir, ".secret"))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{hex.EncodeToString(secret), base64.StdEncoding.EncodeToString(secret), base64.RawURLEncoding.EncodeToString(secret)} {
		if strings.Contains(body, s) {
			t.Error("the instance secret is in the JSON")
		}
	}
	if strings.Contains(body, adminKey) {
		t.Error("the stack's admin key is in the JSON")
	}
	if strings.Contains(body, "sha256:") || strings.Contains(body, `"fingerprint"`) || strings.Contains(body, "token") {
		t.Errorf("the JSON names a fingerprint or a token: %s", body)
	}
}

// clusterPosts are the console's cluster actions.
var clusterPosts = []string{"serve", "switch", "token", "remove"}

// Only the operator sees the cluster: anyone else gets the console's 404.
// Without a node nothing of it exists: the routes are not registered, the
// state names no cluster, and every path answers what an unknown path
// does.
func TestAdminClusterAdminOnly(t *testing.T) {
	t.Run("not the operator", func(t *testing.T) {
		c := setupClusterConsole(t, nil)
		for _, tc := range []struct{ email, tier string }{{"user@example.com", "admin"}, {"boss2@example.com", "free"}} {
			cookie, _ := adminUser(t, c.p, c.mux, tc.email, tc.tier)
			acc, err := c.p.accounts.ByEmail(tc.email)
			if err != nil {
				t.Fatal(err)
			}
			if w := getAs(c.mux, "/account/api/admin/cluster", cookie); w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "node-a") {
				t.Errorf("%s GET = %d %s", tc.email, w.Code, w.Body)
			}
			for _, path := range clusterPosts {
				w := postAs(c.mux, "/account/admin/cluster/"+path, cookie, url.Values{"csrf": {c.p.csrf(acc)}, "node": {"node-a"}, "on": {"0"}, "force": {"1"}, "confirm": {"node-a"}})
				if w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "token\"") {
					t.Errorf("%s POST %s = %d %s", tc.email, path, w.Code, w.Body)
				}
			}
		}
		if w := getAs(c.mux, "/account/api/admin/cluster", nil); w.Code != http.StatusNotFound {
			t.Errorf("signed out GET = %d", w.Code)
		}
		if e, _ := c.state(t).Find("node-a"); !e.Serving {
			t.Error("a refused request switched node-a's serving off")
		}
	})
	t.Run("single instance", func(t *testing.T) {
		p, _, mux := setupAdmin(t, "boss@example.com")
		cookie, _ := adminUser(t, p, mux, "boss@example.com", "admin")
		acc, err := p.accounts.ByEmail("boss@example.com")
		if err != nil {
			t.Fatal(err)
		}
		same := func(what string, got, want *httptest.ResponseRecorder) {
			t.Helper()
			if got.Code != http.StatusNotFound || got.Code != want.Code || got.Body.String() != want.Body.String() || got.Header().Get("Content-Type") != want.Header().Get("Content-Type") {
				t.Errorf("%s = %d %q, an unknown path %d %q", what, got.Code, got.Body, want.Code, want.Body)
			}
		}
		same("GET", getAs(mux, "/account/api/admin/cluster", cookie), getAs(mux, "/account/api/admin/no-such-view", cookie))
		fields := url.Values{"csrf": {p.csrf(acc)}, "node": {"node-a"}, "on": {"0"}}
		for _, path := range clusterPosts {
			same("POST "+path, postAs(mux, "/account/admin/cluster/"+path, cookie, fields), postAs(mux, "/account/admin/no-such-action/"+path, cookie, fields))
		}
		for pat := range p.PublicRoutes() {
			if strings.Contains(pat, "cluster") {
				t.Errorf("a single instance registers %s", pat)
			}
		}
		if w := getAs(mux, "/account/api/state", cookie); w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"cluster"`) {
			t.Errorf("state = %d %s", w.Code, w.Body)
		}
	})
}

// Every action wants the form's token: without it nothing changes.
func TestAdminClusterCSRF(t *testing.T) {
	c := setupClusterConsole(t, nil)
	before := c.state(t)
	for _, path := range clusterPosts {
		for _, token := range []string{"", "not-the-token"} {
			w := postAs(c.mux, "/account/admin/cluster/"+path, c.cookie, url.Values{"csrf": {token}, "node": {"node-a"}, "on": {"0"}, "force": {"1"}, "confirm": {"node-a"}})
			if w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), "token\"") {
				t.Errorf("POST %s with csrf %q = %d %s", path, token, w.Code, w.Body)
			}
		}
	}
	if after := c.state(t); after.Revision != before.Revision {
		t.Errorf("the state changed: revision %d → %d", before.Revision, after.Revision)
	}
	if h := c.p.cluster.HandoverStatus(); h.ID != "" {
		t.Errorf("a switch started: %+v", h)
	}
}

// Switching off the last node in rotation needs force=1, after the
// warning; switching on never does. While a switch runs the state is
// frozen.
func TestAdminClusterServeWarns(t *testing.T) {
	c := setupClusterConsole(t, holdEnv)
	b := c.join(t, "node-b", nil)
	c.waitReport(t, b, "a promotable report", promotableReport)

	// node-b's serving switch is off since its join: node-a is the last
	// node that serves visitors. The warning says that this console goes
	// too, and how serving comes back.
	a := answerOf(t, c.post("serve", url.Values{"node": {"node-a"}, "on": {"0"}}), http.StatusConflict)
	if a.Error != "With node-a switched off, no node of this cluster serves visitors, and this console cannot be reached either. "+
		"To switch it on again, run sitebin cluster serve on node-a on the writer." || !a.Force {
		t.Errorf("the warning = %+v", a)
	}
	if e, _ := c.state(t).Find("node-a"); !e.Serving {
		t.Fatal("the warning switched node-a off")
	}
	a = answerOf(t, c.post("serve", url.Values{"node": {"node-a"}, "on": {"0"}, "force": {"1"}}), http.StatusOK)
	if !a.OK || a.Node != "node-a" || a.Serving {
		t.Errorf("forced = %+v", a)
	}
	if e, _ := c.state(t).Find("node-a"); e.Serving {
		t.Fatal("node-a still serves")
	}
	a = answerOf(t, c.post("serve", url.Values{"node": {"node-a"}, "on": {"1"}}), http.StatusOK)
	if !a.OK || !a.Serving {
		t.Errorf("on again = %+v", a)
	}
	if e, _ := c.state(t).Find("node-a"); !e.Serving {
		t.Fatal("node-a does not serve again")
	}
	answerOf(t, c.post("serve", url.Values{"node": {"node-a"}, "on": {"maybe"}}), http.StatusBadRequest)
	answerOf(t, c.post("serve", url.Values{"node": {"node-x"}, "on": {"1"}}), http.StatusNotFound)

	c.heldSwitch(t, b, nil)
	before := c.state(t)
	for _, on := range []string{"1", "0"} {
		a = answerOf(t, c.post("serve", url.Values{"node": {"node-b"}, "on": {on}, "force": {"1"}}), http.StatusConflict)
		if a.Error != handoverText {
			t.Errorf("during a switch = %+v", a)
		}
	}
	if after := c.state(t); after.Revision != before.Revision {
		t.Error("the state changed during the switch")
	}
}

// A switch answers 202 with its id once its checks passed and runs on; the
// view then shows it. Refusals answer 409 with the reason, and the warning
// that no node would serve needs force=1.
func TestAdminClusterSwitchStartsAsync(t *testing.T) {
	c := setupClusterConsole(t, holdEnv)
	b := c.join(t, "node-b", nil)
	bID := b.n.Self().NodeID
	c.waitReport(t, b, "a promotable report", promotableReport)

	a := answerOf(t, c.post("switch", url.Values{"node": {"node-a"}}), http.StatusConflict)
	if a.Error != "node-a is this node; name the member that takes over." || a.Force {
		t.Errorf("to itself = %+v", a)
	}
	a = answerOf(t, c.post("switch", url.Values{"node": {"node-x"}}), http.StatusConflict)
	if a.Error != `No member is named "node-x".` || a.Force {
		t.Errorf("to nobody = %+v", a)
	}
	// node-b's serving switch is off: while both restart, nobody serves.
	// Only that refusal of the switch offers force.
	a = answerOf(t, c.post("switch", url.Values{"node": {"node-b"}}), http.StatusConflict)
	if a.Error != "While node-a and node-b restart, no other node serves visitors." || !a.Force {
		t.Errorf("the warning = %+v", a)
	}
	if h := c.p.cluster.HandoverStatus(); h.ID != "" {
		t.Fatalf("a refused switch started: %+v", h)
	}

	id := c.heldSwitch(t, b, url.Values{"serve": {"1"}})
	v, _ := c.get(t)
	if v.Handover.ID != id || v.Handover.Target != bID || v.Handover.Step != "paused" || v.Handover.Outcome != "" {
		t.Errorf("the view's switch = %+v", v.Handover)
	}
	// "Make writer and serve": the switch puts node-b in rotation.
	rec, err := os.ReadFile(filepath.Join(c.dir, filepath.FromSlash(cluster.HandoverFile)))
	if err != nil || !strings.Contains(string(rec), `"serve":true`) {
		t.Errorf("the switch's record = %s, %v", rec, err)
	}
	a = answerOf(t, c.post("remove", url.Values{"node": {"node-b"}, "confirm": {"node-b"}, "force": {"1"}}), http.StatusConflict)
	if a.Error != handoverText {
		t.Errorf("removal during the switch = %+v", a)
	}
	// A second switch is refused for that, with or without force, and
	// never offers force: nobody serving is not what stops it.
	for _, force := range []string{"", "1"} {
		a = answerOf(t, c.post("switch", url.Values{"node": {"node-b"}, "force": {force}}), http.StatusConflict)
		if a.Error != "A switchover is already running on this node." || a.Force {
			t.Errorf("a second switch with force %q = %+v", force, a)
		}
	}
}

// Removing a member wants its name typed; the writer is never removed;
// removing the last node in rotation needs force=1.
func TestAdminClusterRemove(t *testing.T) {
	c := setupClusterConsole(t, nil)
	b := c.join(t, "node-b", nil)

	for _, confirm := range []string{"", "node-x", "node-a"} {
		a := answerOf(t, c.post("remove", url.Values{"node": {"node-b"}, "confirm": {confirm}}), http.StatusBadRequest)
		if a.Error != "Type the node's name, node-b, to confirm." {
			t.Errorf("confirm %q = %+v", confirm, a)
		}
	}
	a := answerOf(t, c.post("remove", url.Values{"node": {"node-a"}, "confirm": {"node-a"}, "force": {"1"}}), http.StatusConflict)
	if a.Error != "node-a is the writer and cannot be removed; switch the writer to another node first." {
		t.Errorf("the writer = %+v", a)
	}
	answerOf(t, c.post("remove", url.Values{"node": {"node-x"}, "confirm": {"node-x"}}), http.StatusNotFound)
	if n := len(c.state(t).Nodes); n != 2 {
		t.Fatalf("%d members after refusals", n)
	}

	// node-b alone serves visitors: removing it leaves nobody, this console
	// included. The warning says so, and how the writer serves again.
	answerOf(t, c.post("serve", url.Values{"node": {"node-b"}, "on": {"1"}}), http.StatusOK)
	c.waitReport(t, b, "in rotation", func(r cluster.PeerStatus) bool { return freshReport(r) && r.Currency.InRotation })
	answerOf(t, c.post("serve", url.Values{"node": {"node-a"}, "on": {"0"}}), http.StatusOK)
	a = answerOf(t, c.post("remove", url.Values{"node": {"node-b"}, "confirm": {"node-b"}}), http.StatusConflict)
	if a.Error != "With node-b removed, no node of this cluster serves visitors, and this console cannot be reached either. "+
		"To serve visitors again, run sitebin cluster serve on node-a on the writer." || !a.Force {
		t.Errorf("the warning = %+v", a)
	}
	if n := len(c.state(t).Nodes); n != 2 {
		t.Fatal("the warning removed node-b")
	}
	a = answerOf(t, c.post("remove", url.Values{"node": {"node-b"}, "confirm": {" node-b "}, "force": {"1"}}), http.StatusOK)
	if !a.OK || a.Removed != "node-b" {
		t.Errorf("removed = %+v", a)
	}
	st := c.state(t)
	if _, ok := st.Find("node-b"); ok || len(st.Nodes) != 1 {
		t.Errorf("the state still lists node-b: %+v", st.Nodes)
	}
	if v, _ := c.get(t); len(v.Nodes) != 1 {
		t.Errorf("the view lists %d nodes", len(v.Nodes))
	}
}

// On a follower the view is this node's, its configuration judged against
// the writer's fingerprint as it last heard it. Every change is the
// writer's: serve and remove refuse for the role before they ask for
// force, and the token and the switch refuse too.
func TestAdminClusterOnAFollower(t *testing.T) {
	c := setupClusterConsole(t, nil)
	f := c.followerConsole(t, "node-b")
	fm := &clusterMember{n: f.p.cluster}
	fID := fm.n.Self().NodeID

	// node-b alone serves visitors: switching it off or removing it
	// would leave nobody, which on the writer asks for force.
	answerOf(t, c.post("serve", url.Values{"node": {"node-b"}, "on": {"1"}}), http.StatusOK)
	c.waitReport(t, fm, "in rotation", func(r cluster.PeerStatus) bool { return freshReport(r) && r.Currency.InRotation })
	answerOf(t, c.post("serve", url.Values{"node": {"node-a"}, "on": {"0"}}), http.StatusOK)
	waitUpTo(t, time.Minute, "node-b's state with node-b alone serving and the writer's configuration", func() bool {
		st, err := f.p.cluster.State()
		a, _ := st.Find("node-a")
		b, _ := st.Find("node-b")
		_, known := f.p.cluster.WriterFingerprint()
		return err == nil && !a.Serving && b.Serving && known
	})
	before := c.state(t)

	v, body := f.get(t)
	if v.Self != fID || len(v.Nodes) != 2 || len(v.History) != 1 {
		t.Fatalf("view = %s", body)
	}
	if a := rowOf(t, v, "node-a"); a.Role != "writer" || a.Serving || !a.ConfigKnown {
		t.Errorf("node-a = %+v", a)
	}
	if b := rowOf(t, v, "node-b"); b.Role != "follower" || b.ID != fID || !b.Serving || !b.ConfigKnown || len(b.ConfigDiffers) != 0 {
		t.Errorf("node-b = %+v", b)
	}

	notWriter := "Only the writer, node-a, changes the cluster: open its console."
	for _, tc := range []struct {
		path   string
		fields url.Values
	}{
		{"serve", url.Values{"node": {"node-b"}, "on": {"0"}}},
		{"serve", url.Values{"node": {"node-b"}, "on": {"0"}, "force": {"1"}}},
		{"serve", url.Values{"node": {"node-a"}, "on": {"1"}}},
		{"remove", url.Values{"node": {"node-b"}, "confirm": {"node-b"}}},
		{"remove", url.Values{"node": {"node-b"}, "confirm": {"node-b"}, "force": {"1"}}},
		{"token", nil},
	} {
		a := answerOf(t, f.post(tc.path, tc.fields), http.StatusConflict)
		if a.Error != notWriter || a.Force || a.Token != "" {
			t.Errorf("%s %v on the follower = %+v", tc.path, tc.fields, a)
		}
	}
	a := answerOf(t, f.post("switch", url.Values{"node": {"node-a"}}), http.StatusConflict)
	if a.Error != "This node is not the writer." || a.Force {
		t.Errorf("a switch on the follower = %+v", a)
	}
	if after := c.state(t); after.Revision != before.Revision {
		t.Errorf("the state changed: revision %d → %d", before.Revision, after.Revision)
	}
}

// The view warns when no node serves visitors, and when a switchover's
// record is left on this node with no switch running: the state then stays
// frozen, and every change says so.
func TestAdminClusterViewWarns(t *testing.T) {
	c := setupClusterConsole(t, nil)
	nobody := "No node of this cluster serves visitors now: switch a node's serving on, or wait until one is current."
	answerOf(t, c.post("serve", url.Values{"node": {"node-a"}, "on": {"0"}, "force": {"1"}}), http.StatusOK)
	if v, _ := c.get(t); !slices.Equal(v.Warnings, []string{nobody}) {
		t.Errorf("warnings with nobody serving = %q", v.Warnings)
	}
	answerOf(t, c.post("serve", url.Values{"node": {"node-a"}, "on": {"1"}}), http.StatusOK)
	waitUpTo(t, time.Minute, "node-a in rotation again", func() bool {
		v, _ := c.get(t)
		return len(v.Warnings) == 0
	})

	// A database that was to start from a copy, and could not.
	site, at := strings.Repeat("a", 26), time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	u := dbreplica.Request{Folder: "db", Copy: "kept-20261220-0123abcd", At: at}
	folder := filepath.Join(c.dir, filepath.FromSlash(dbreplica.Dir), site, "db")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	u.Failed = "open /somewhere: input/output error"
	if err := dbreplica.EndUse(c.dir, site, u); err != nil {
		t.Fatal(err)
	}
	failed := "The database " + site + "/db was to start from its copy kept-20261220-0123abcd, and could not. sitebin cluster status on this node says why."
	if v, _ := c.get(t); !slices.Equal(v.Warnings, []string{failed}) {
		t.Errorf("warnings with a copy that was not taken = %q", v.Warnings)
	}
	if err := os.RemoveAll(filepath.Dir(folder)); err != nil {
		t.Fatal(err)
	}

	rec := filepath.Join(c.dir, filepath.FromSlash(cluster.HandoverFile))
	if err := os.WriteFile(rec, []byte(`{"id":"left"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(rec) })
	left := "A switchover's record (" + cluster.HandoverFile + ") is left on this node: the cluster state stays frozen until it is resolved. sitebin cluster status says more."
	if v, _ := c.get(t); !slices.Equal(v.Warnings, []string{left}) || v.Handover.ID != "" {
		t.Errorf("warnings with a record left = %q, handover %+v", v.Warnings, v.Handover)
	}
	if a := answerOf(t, c.post("serve", url.Values{"node": {"node-a"}, "on": {"0"}, "force": {"1"}}), http.StatusConflict); a.Error != handoverText {
		t.Errorf("serve with a record left = %+v", a)
	}
	if err := os.Remove(rec); err != nil {
		t.Fatal(err)
	}
	if v, _ := c.get(t); len(v.Warnings) != 0 {
		t.Errorf("warnings once the record is gone = %q", v.Warnings)
	}
}

// The console offers the switchover beside this: a restored database whose
// consistent copy still waits on this node starts without it on another.
func TestAdminClusterWarnsOfRestoresThatWait(t *testing.T) {
	c := setupClusterConsole(t, nil)
	id := strings.Repeat("a", 26)
	dumpWaits(t, c.dir, id)
	if v, _ := c.get(t); len(v.Warnings) != 1 || !strings.HasPrefix(v.Warnings[0], "Site "+id+": ") {
		t.Errorf("warnings = %q", v.Warnings)
	}
	if err := os.RemoveAll(filepath.Join(c.dir, "db-restore")); err != nil {
		t.Fatal(err)
	}
	if v, _ := c.get(t); len(v.Warnings) != 0 {
		t.Errorf("warnings once it was loaded = %q", v.Warnings)
	}
}

// dumpWaits puts a restored dump of the container site viewID below dir.
func dumpWaits(t *testing.T, dir, viewID string) {
	t.Helper()
	site, dump := filepath.Join(dir, "sites", viewID), filepath.Join(dir, "db-restore", viewID)
	if err := errors.Join(os.MkdirAll(site, 0o755), os.MkdirAll(dump, 0o700),
		os.WriteFile(filepath.Join(site, "meta.json"), []byte(`{"mode":"container"}`), 0o600),
		os.WriteFile(filepath.Join(dump, "db.mysql.sql"), []byte("dump"), 0o600), store.RecordRestored(dir)); err != nil {
		t.Fatal(err)
	}
}

// When this node cannot check for a switchover's record, the view says so
// rather than take it for "no record", and a change is refused with the
// reason.
func TestAdminClusterWarnsWhenTheRecordCannotBeChecked(t *testing.T) {
	var host *blindHost
	c := setupClusterConsoleOn(t, nil, func(dir string) ext.Host {
		host = &blindHost{hitsClusterHost: writerHost(dir, &fakeSites{infos: map[string]ext.SiteInfo{}}).(*hitsClusterHost)}
		return host
	})
	before := c.state(t)
	host.blind.Store(true)
	const cannot = "cannot check for a running switchover: "
	warn := "Whether a switchover's record is left on this node cannot be checked: " + cannot
	if v, _ := c.get(t); !slices.ContainsFunc(v.Warnings, func(w string) bool { return strings.HasPrefix(w, warn) }) {
		t.Errorf("warnings = %q, want one starting %q", v.Warnings, warn)
	}
	a := answerOf(t, c.post("serve", url.Values{"node": {"node-a"}, "on": {"0"}, "force": {"1"}}), http.StatusInternalServerError)
	if !strings.HasPrefix(a.Error, "The cluster state could not be changed: "+cannot) || a.Force {
		t.Errorf("serve = %+v", a)
	}
	host.blind.Store(false)
	if v, _ := c.get(t); len(v.Warnings) != 0 {
		t.Errorf("warnings once the folder reads again = %q", v.Warnings)
	}
	if after := c.state(t); after.Revision != before.Revision {
		t.Errorf("the state changed: revision %d → %d", before.Revision, after.Revision)
	}
}

// A join token is in the POST's answer once, with the lines that start a
// node, and never in the view.
func TestAdminClusterTokenShownOnce(t *testing.T) {
	c := setupClusterConsole(t, nil)
	a := answerOf(t, c.post("token", nil), http.StatusOK)
	if !a.OK || a.Token == "" || a.Expires.Before(time.Now().Add(59*time.Minute)) || a.Expires.After(time.Now().Add(61*time.Minute)) {
		t.Fatalf("token answer = %+v", a)
	}
	if want := "SITEBIN_CLUSTER_JOIN=" + c.addr + "\nSITEBIN_CLUSTER_JOIN_TOKEN=" + a.Token; a.Join != want {
		t.Errorf("join = %q, want %q", a.Join, want)
	}
	// It is a real token: a fresh folder joins with it.
	dir := t.TempDir()
	if _, err := cluster.Join(context.Background(), dir, cluster.Config{Join: c.addr, JoinToken: a.Token, Name: "node-b"}, clusterTestVersion); err != nil {
		t.Fatalf("join with the console's token: %v", err)
	}
	again := answerOf(t, c.post("token", nil), http.StatusOK)
	if again.Token == "" || again.Token == a.Token {
		t.Errorf("the second token = %q", again.Token)
	}
	v, body := c.get(t)
	if len(v.Nodes) != 2 {
		t.Errorf("the view lists %d nodes", len(v.Nodes))
	}
	for _, tok := range []string{a.Token, again.Token} {
		if strings.Contains(body, tok) {
			t.Error("a join token is in the view")
		}
	}
}

// promotedConsole runs node-a and node-b, stops both, lets node-b take
// epoch 2 as kind leaves it, and boots node-b's console with sites.
func promotedConsole(t *testing.T, kind string, sites *fakeSites) *clusterConsole {
	t.Helper()
	consoleEnv(t)
	adir, aaddr := t.TempDir(), freeClusterAddr(t)
	if _, err := cluster.Init(adir, cluster.InitOptions{Name: "node-a", Address: aaddr, Version: clusterTestVersion, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	writeTestSecret(t, adir)
	openCoreStore(t, adir)
	_, _, stopA := bootNode(t, adir, aaddr, nil)
	tok, _, err := cluster.CreateToken(adir, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	// node-b's Boot returns once it holds the cluster's secret, CA key and
	// id: what it needs to start as the writer.
	b := joinMember(t, aaddr, tok, "node-b", nil)
	b.stop()
	stopA()
	from := journal.Position{Epoch: 1, Seq: b.n.Currency().Applied}
	cur, err := cluster.NewStateStore(b.dir).Current()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cluster.NewStateStore(b.dir).Promote(b.n.Self().NodeID, cluster.PromoteOptions{From: from, Kind: kind, Checked: cur.Mark()}); err != nil {
		t.Fatal(err)
	}
	return bootConsole(t, b.dir, b.addr, nil, sites)
}

// After a promotion the projects with a database started from a copy of
// their files taken while the database ran: the view names them. After a
// switchover the old writer stopped them first, so it names none.
func TestAdminClusterHotCopiesAfterAPromotion(t *testing.T) {
	const db, web, off = "dbdbdbdbdbdbdbdbdbdbdbdbdb", "webwebwebwebwebwebwebwebwe", "offoffoffoffoffoffoffoffof"
	mysql := []byte("services:\n  db:\n    image: mysql-8.4\n")
	for _, tc := range []struct {
		kind string
		want []string
	}{{cluster.KindPromote, []string{db}}, {cluster.KindSwitchover, nil}} {
		t.Run(tc.kind, func(t *testing.T) {
			sites := &fakeSites{infos: map[string]ext.SiteInfo{}, containers: []ext.ContainerSite{
				{ViewID: db, Container: true, Enabled: true, Compose: mysql},
				{ViewID: web, Container: true, Enabled: true, Compose: []byte("services:\n  web:\n    image: alpine-node-22\n")},
				{ViewID: off, Container: true, Enabled: false, Compose: mysql},
			}}
			c := promotedConsole(t, tc.kind, sites)
			v, body := c.get(t)
			if v.Epoch != 2 || len(v.History) != 2 || v.History[1].Kind != tc.kind || v.History[1].Writer != v.Self {
				t.Fatalf("view = %s", body)
			}
			if !slices.Equal(v.HotCopies, tc.want) {
				t.Errorf("hot copies = %q, want %q", v.HotCopies, tc.want)
			}
			if tc.want == nil && strings.Contains(body, `"hot_copies"`) {
				t.Errorf("a switchover's view names hot copies: %s", body)
			}
		})
	}
}

// The workspace has the Cluster view, for the operator of a cluster node
// only, as it has the Backups view for an instance with an agent.
func TestWorkspaceHasTheClusterTab(t *testing.T) {
	app, err := fs.ReadFile(uiFS, "ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	shell, err := fs.ReadFile(uiFS, "ui/shell.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"cluster: renderCluster",
		`"containers", "backups", "cluster"].includes(r.view) && !st().account.is_admin`,
		"async function renderCluster(",
		`adminGet("cluster")`,
		`"/account/admin/cluster/switch"`,
		`"/account/admin/cluster/serve"`,
		`"/account/admin/cluster/token"`,
		`"/account/admin/cluster/remove"`,
		"sitebin cluster promote --accept-loss",
		"sitebin cluster resume",
		"started from a hot copy of its database: restore it from a backup on its Backups tab if it matters",
		// Every set-aside shows its reasons, and says so when its node did
		// not report them.
		`" · why: " + (s.why && s.why.length ? s.why.join(", ") : "not reported")`,
	} {
		if !strings.Contains(string(app), want) {
			t.Errorf("app.js has no %s", want)
		}
	}
	for _, want := range []string{`a.cluster ? nav("cluster", `, `["Cluster", "nodes", "#/cluster"]`, `h !== "#/cluster" || state.account.cluster`} {
		if !strings.Contains(string(shell), want) {
			t.Errorf("shell.js has no %s", want)
		}
	}

	c := setupClusterConsole(t, nil)
	stateOf := func(cookie *http.Cookie) map[string]any {
		t.Helper()
		w := getAs(c.mux, "/account/api/state", cookie)
		var s struct {
			Account map[string]any `json:"account"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &s) != nil {
			t.Fatalf("state = %d %s", w.Code, w.Body)
		}
		return s.Account
	}
	if got := stateOf(c.cookie)["cluster"]; got != true {
		t.Errorf("the operator's cluster flag = %v", got)
	}
	user, _ := adminUser(t, c.p, c.mux, "user@example.com", "free")
	if _, ok := stateOf(user)["cluster"]; ok {
		t.Error("a user's state names the cluster")
	}
}
