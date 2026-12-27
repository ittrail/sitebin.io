//go:build ee

package cluster

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/pki"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/internal/ids"
)

// waitWithin polls cond until it holds, for at most d (generous bounds,
// never a fixed window).
func waitWithin(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting until %s", d, what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// reportOf is the report of member id among reps.
func reportOf(t *testing.T, reps []PeerStatus, id string) PeerStatus {
	t.Helper()
	for _, r := range reps {
		if r.NodeID == id {
			return r
		}
	}
	t.Fatalf("no report of %s among %d", id, len(reps))
	return PeerStatus{}
}

// postPoll sends body to target's poll route over n's member client.
func postPoll(t *testing.T, n *Node, target, body string) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest("POST", NodeURL(target, PollPath), strings.NewReader(body))
	resp, err := n.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

// wantOwnIDs checks a reported uid and gid against this process's: nil where
// the platform has none (Windows).
func wantOwnIDs(t *testing.T, uid, gid *int) {
	t.Helper()
	for _, c := range []struct {
		what string
		got  *int
		own  int
	}{{"uid", uid, os.Getuid()}, {"gid", gid, os.Getgid()}} {
		switch {
		case c.own < 0 && c.got != nil:
			t.Errorf("%s %d reported where the platform has none", c.what, *c.got)
		case c.own >= 0 && (c.got == nil || *c.got != c.own):
			t.Errorf("%s %v, want %d", c.what, c.got, c.own)
		}
	}
}

// sameAside reports whether two set-aside summaries say the same.
func sameAside(a, b SetAsideSummary) bool {
	return a.Dir == b.Dir && a.Epoch == b.Epoch && a.AfterSeq == b.AfterSeq && a.Units == b.Units &&
		a.At.Equal(b.At) && slices.Equal(a.Why, b.Why)
}

func TestPollCarriesTheReport(t *testing.T) {
	w := newWriter(t, "node-w", Options{PollEvery: time.Hour})
	// D is listed at an address nobody listens on.
	_, dead := listMember(t, w, "node-d", freeAddr(t))
	cid := w.node.Self().ClusterID
	own := ConfigFingerprint(cid, envOf(map[string]string{"SITEBIN_SMTP_HOST": "smtp.example.test"}), os.ReadFile)
	f := addMember(t, w, "node-f", "auto", Options{PollEvery: time.Hour, fingerprint: own})
	fid := f.node.Self().NodeID
	f.node.AttachForward()
	f.node.EdgeReady()
	at := time.Now().UTC().Truncate(time.Second)
	aside := []SetAsideSummary{{Dir: "cluster/diverged/3-20261120T101500Z", Epoch: 3, AfterSeq: 41, Units: 2, At: at,
		Why: []string{"journal", "git\x1b[2J"}}}
	f.node.SetSetAside(aside)
	f.node.SetImageWarning("1 image missing")

	// F's first round (in startNode) failed to reach D; this one says so.
	pollOnce(t, f.node)
	r := reportOf(t, w.node.Reports(), fid)
	if r.ReportedAt.IsZero() {
		t.Error("the report has no time")
	}
	if r.Currency == nil || r.Currency.Role != "follower" || !slices.Equal(r.Currency.Warnings, []string{"1 image missing"}) {
		t.Errorf("currency %+v", r.Currency)
	}
	if d := r.Fingerprint.Differs(own); d != nil {
		t.Errorf("the reported fingerprint differs from F's in %v", d)
	}
	if !slices.Equal(r.Unreachable, []string{dead.NodeID}) {
		t.Errorf("unreachable %v, want [%s]", r.Unreachable, dead.NodeID)
	}
	if !r.Ready {
		t.Error("F takes forwards and its edge listens, yet reports not ready")
	}
	// The reasons come along, a control character replaced as in every
	// text a peer reports.
	want := aside[0]
	want.Why = []string{"journal", "git?[2J"}
	if len(r.SetAside) != 1 || !sameAside(r.SetAside[0], want) {
		t.Errorf("set-aside %+v, want %+v", r.SetAside, want)
	}
	wantOwnIDs(t, r.UID, r.GID)
	// Reports are copies: changing one changes nothing the node holds.
	if len(r.Unreachable) == 1 {
		r.Unreachable[0], r.Fingerprint["mail"] = "changed", "changed"
		if again := reportOf(t, w.node.Reports(), fid); !slices.Equal(again.Unreachable, []string{dead.NodeID}) ||
			again.Fingerprint["mail"] != own["mail"] {
			t.Errorf("a caller changed the node's reports: %+v", again)
		}
	}
	if len(r.SetAside) == 1 && len(r.SetAside[0].Why) > 0 {
		r.SetAside[0].Why[0] = "changed"
		if again := reportOf(t, w.node.Reports(), fid); len(again.SetAside) != 1 || !sameAside(again.SetAside[0], want) {
			t.Errorf("a caller changed the node's set-aside reasons: %+v", again.SetAside)
		}
	}

	// The writer's answer carries its fingerprint, which F now knows, and
	// its readiness.
	got, ok := f.node.WriterFingerprint()
	if !ok || got.Differs(w.node.Fingerprint()) != nil {
		t.Errorf("F's view of the writer's fingerprint: %v %v", got, ok)
	}
	for _, ready := range []bool{false, true} {
		if ready {
			w.node.AttachForward()
			w.node.EdgeReady()
		}
		status, b := postPoll(t, f.node, w.node.Self().NodeID, `{"protocol":1}`)
		var pr PollResponse
		if status != 200 || json.Unmarshal(b, &pr) != nil {
			t.Fatalf("poll: %d %s", status, b)
		}
		if pr.Ready != ready || pr.Fingerprint.Differs(w.node.Fingerprint()) != nil {
			t.Errorf("the writer's answer: ready %v (want %v), fingerprint %v", pr.Ready, ready, pr.Fingerprint)
		}
	}
}

// Every node keeps what each member last reported, not only the writer,
// and writes it to peers.json with its own currency and fingerprint.
func TestEveryNodeKeepsReports(t *testing.T) {
	w := newWriter(t, "node-w", Options{PollEvery: time.Hour})
	f := addMember(t, w, "node-f", "auto", Options{PollEvery: time.Hour})
	tn := addMember(t, w, "node-t", "auto", Options{PollEvery: time.Hour})
	syncStates(t, w, f, tn)
	tn.node.SetImageWarning("2 images missing")
	pollOnce(t, tn.node) // T polls W and F
	pollOnce(t, f.node)  // F writes peers.json
	p, err := LoadPeers(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	var rep *PeerStatus
	for i := range p.Peers {
		if p.Peers[i].NodeID == tn.node.Self().NodeID {
			rep = &p.Peers[i]
		}
	}
	if rep == nil {
		t.Fatalf("F's peers.json has no entry for T: %+v", p)
	}
	if rep.ReportedAt.IsZero() || rep.Currency == nil || !slices.Equal(rep.Currency.Warnings, []string{"2 images missing"}) ||
		rep.Fingerprint.Differs(tn.node.Fingerprint()) != nil {
		t.Errorf("T's report in F's peers.json: %+v (currency %+v)", rep, rep.Currency)
	}
	// Self stays the id; the node's own currency is beside it.
	if p.Self != f.node.Self().NodeID || p.SelfCurrency == nil || p.SelfCurrency.Role != "follower" {
		t.Errorf("self %q, self currency %+v", p.Self, p.SelfCurrency)
	}
	if p.Fingerprint.Differs(f.node.Fingerprint()) != nil {
		t.Errorf("peers.json fingerprint %v", p.Fingerprint)
	}
}

func TestPollBodyLimit(t *testing.T) {
	w := newWriter(t, "node-w", Options{PollEvery: time.Hour})
	b := addMember(t, w, "node-b", "auto", Options{PollEvery: time.Hour})
	sized := func(n int) string {
		head, tail := `{"protocol":1,"pad":"`, `"}`
		return head + strings.Repeat("x", n-len(head)-len(tail)) + tail
	}
	if status, body := postPoll(t, b.node, w.node.Self().NodeID, sized(63<<10)); status != 200 {
		t.Fatalf("63 KiB: %d %s", status, body)
	}
	status, body := postPoll(t, b.node, w.node.Self().NodeID, sized(65<<10))
	if status != 400 || !bytes.Contains(body, []byte(`"BAD_REQUEST"`)) {
		t.Fatalf("65 KiB: %d %s", status, body)
	}
}

// A poll that carries a higher epoch makes the polled node poll its
// sender at once, not at its next round (the round is ten minutes away,
// the bound is 30 s).
func TestHigherEpochInAPollMakesUsPollBack(t *testing.T) {
	a := newWriter(t, "node-a", Options{PollEvery: 10 * time.Minute})
	b := addMember(t, a, "node-b", "auto", Options{PollEvery: 10 * time.Minute})
	bid := b.node.Self().NodeID
	syncStates(t, a, b)
	rewriteState(t, a.dir, func(s *State) { s.Epoch = 3 })
	rewriteState(t, b.dir, func(s *State) { s.Epoch, s.Writer = 4, bid })
	pollOnce(t, b.node) // B, at epoch 4, polls A at 3
	waitWithin(t, 30*time.Second, "A adopted epoch 4", func() bool {
		st := mustState(t, a)
		return st.Epoch == 4 && st.Writer == bid
	})
}

// The immediate poll goes to one member at most every 2 s, by the node's
// clock.
func TestPollBackAtMostEveryTwoSeconds(t *testing.T) {
	clk := newFakeClock()
	a := newWriter(t, "node-a", Options{PollEvery: 10 * time.Minute, Now: clk.Now})
	// D is a member a test plays: it polls A with a higher epoch, and its
	// listener counts A's polls and answers with A's own state.
	_, did := provision(t, a, "node-d")
	ca, err := LoadCA(a.dir)
	if err != nil {
		t.Fatal(err)
	}
	var polled atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		polled.Add(1)
		st, _ := a.node.State() // never t.Fatal off the test's goroutine
		json.NewEncoder(rw).Encode(PollResponse{Protocol: Protocol, NodeID: did.NodeID, State: st})
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{did.TLSCertificate(ca.Cert)}, MinVersion: tls.VersionTLS13}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	if _, err := a.node.store.Update(a.node.Self().NodeID, func(s *State) error {
		s.Nodes = append(s.Nodes, NodeEntry{ID: did.NodeID, Name: "node-d", Address: srv.Listener.Addr().String(),
			Fingerprint: pki.Fingerprint(did.Cert), JoinedAt: time.Now()})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	cert := did.TLSCertificate(ca.Cert)
	client := rawClient(a, tlsFor(t, a, &cert))
	poll := func() {
		t.Helper()
		req, _ := http.NewRequest("POST", "https://"+pki.ServerName(a.node.Self().NodeID)+PollPath,
			strings.NewReader(`{"protocol":1,"epoch":9,"revision":1}`))
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("poll: %d", resp.StatusCode)
		}
	}
	for range 5 {
		poll()
	}
	waitWithin(t, 30*time.Second, "A polled D back", func() bool { return polled.Load() >= 1 })
	clk.Advance(2 * time.Second)
	poll()
	waitWithin(t, 30*time.Second, "A polled D back again", func() bool { return polled.Load() >= 2 })
	if n := polled.Load(); n != 2 {
		t.Fatalf("A polled D %d times for six polls in two 2 s windows", n)
	}
}

// While a switchover holds the state, a member's report is not
// recorded, and its poll is still answered.
func TestRecordReportedQuietDuringAHandover(t *testing.T) {
	w := newWriter(t, "node-w", Options{PollEvery: time.Hour})
	b := addMember(t, w, "node-b", "auto", Options{PollEvery: time.Hour, Version: "1.0.0"})
	if err := writeMarker(w.dir, HandoverFile, map[string]string{"step": "holding"}); err != nil {
		t.Fatal(err)
	}
	before := mustState(t, w)
	status, body := postPoll(t, b.node, w.node.Self().NodeID, `{"protocol":1,"version":"2.0.0","address":"127.0.0.1:9"}`)
	if status != 200 {
		t.Fatalf("poll during a handover: %d %s", status, body)
	}
	after := mustState(t, w)
	e, _ := after.Node(b.node.Self().NodeID)
	if after.Revision != before.Revision || e.Version != "1.0.0" || e.Address != b.addr {
		t.Fatalf("the frozen state changed: revision %d -> %d, entry %+v", before.Revision, after.Revision, e)
	}
}

// A peer's report is checked: its digests and ids by their shape (a 400
// otherwise), its words cleaned of control characters.
func TestPollReportIsChecked(t *testing.T) {
	w := newWriter(t, "node-w", Options{PollEvery: time.Hour})
	b := addMember(t, w, "node-b", "auto", Options{PollEvery: time.Hour})
	wid := w.node.Self().NodeID
	for name, body := range map[string]string{
		"an unreachable id":         `{"protocol":1,"unreachable":["not an id"]}`,
		"a negative uid":            `{"protocol":1,"uid":-1}`,
		"a negative gid":            `{"protocol":1,"gid":-2}`,
		"a set-aside dir byte":      `{"protocol":1,"set_aside":[{"dir":"a\u0000b"}]}`,
		"a long set-aside dir":      `{"protocol":1,"set_aside":[{"dir":"` + strings.Repeat("d", 257) + `"}]}`,
		"a negative set-aside size": `{"protocol":1,"set_aside":[{"dir":"cluster/diverged/3-20261120T101500Z","units":-1}]}`,
	} {
		if status, resp := postPoll(t, b.node, wid, body); status != 400 || !bytes.Contains(resp, []byte(`"BAD_REQUEST"`)) {
			t.Errorf("%s: %d %s", name, status, resp)
		}
	}
	status, resp := postPoll(t, b.node, wid, `{"protocol":1,"currency":{"role":"follower","reasons":["late \u001b[31mred"],"warnings":["`+
		strings.Repeat("w", 600)+`"]}}`)
	if status != 200 {
		t.Fatalf("a report with control characters: %d %s", status, resp)
	}
	r := reportOf(t, w.node.Reports(), b.node.Self().NodeID)
	if r.Currency == nil || len(r.Currency.Reasons) != 1 || strings.ContainsRune(r.Currency.Reasons[0], 0x1b) ||
		!strings.HasPrefix(r.Currency.Reasons[0], "late ") || len(r.Currency.Warnings) != 1 || len(r.Currency.Warnings[0]) > 512 {
		t.Fatalf("stored currency %+v", r.Currency)
	}
}

// A fingerprint of another shape, another release's
// say, never costs the poll. It is kept as none, which is unknown, and the
// rest of the report is taken.
func TestUnusableFingerprintIsNone(t *testing.T) {
	w := newWriter(t, "node-w", Options{PollEvery: time.Hour})
	b := addMember(t, w, "node-b", "auto", Options{PollEvery: time.Hour})
	wid, bid := w.node.Self().NodeID, b.node.Self().NodeID
	for name, fp := range map[string]string{
		"a value":         `{"mail":"the password"}`,
		"a group":         `{"Mail\u001b":"0123456789abcdef0123456789abcdef"}`,
		"a longer digest": `{"mail":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}`,
	} {
		status, resp := postPoll(t, b.node, wid, `{"protocol":1,"fingerprint":`+fp+`,"currency":{"role":"follower","warnings":["`+name+`"]}}`)
		if status != 200 {
			t.Fatalf("%s: %d %s", name, status, resp)
		}
		r := reportOf(t, w.node.Reports(), bid)
		if r.Fingerprint != nil || r.ReportedAt.IsZero() || r.Currency == nil || !slices.Equal(r.Currency.Warnings, []string{name}) {
			t.Fatalf("%s: stored fingerprint %v, currency %+v", name, r.Fingerprint, r.Currency)
		}
	}
}

// A node never sends a set-aside its peers would refuse,
// so a bad one cannot cost it its polls; the good ones still go out.
func TestBadSetAsideNeverCostsThePoll(t *testing.T) {
	w := newWriter(t, "node-w", Options{PollEvery: time.Hour})
	logs := &syncBuf{}
	b := addMember(t, w, "node-b", "auto", Options{PollEvery: time.Hour,
		Logger: slog.New(slog.NewTextHandler(logs, nil))})
	at := time.Now().UTC().Truncate(time.Second)
	good := SetAsideSummary{Dir: "cluster/diverged/3-20261120T101500Z", Epoch: 3, AfterSeq: 41, Units: 2, At: at}
	secret := "secret\x00dir"
	b.node.SetSetAside([]SetAsideSummary{
		{Dir: secret, Epoch: 3, Units: 1, At: at},
		good,
		{Dir: "cluster/diverged/" + strings.Repeat("x", 300), Epoch: 3, Units: 1, At: at},
		{Dir: "cluster/diverged/4-20261121T101500Z", Epoch: 4, Units: -1, At: at},
	})
	before := len(w.node.Reports())
	pollOnce(t, b.node) // a 400 would show as a failed poll of the writer
	if p, ok := peerOf(t, b, w); !ok || p.LastError != "" {
		t.Fatalf("B's poll of the writer: %+v", p)
	}
	r := reportOf(t, w.node.Reports(), b.node.Self().NodeID)
	if len(r.SetAside) != 1 || !sameAside(r.SetAside[0], good) {
		t.Fatalf("the writer holds set-asides %+v, want only %+v (of %d reports)", r.SetAside, good, before)
	}
	out := logs.String()
	if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "count=3") || strings.Contains(out, "secret") ||
		strings.Contains(out, strings.Repeat("x", 300)) {
		t.Fatalf("the log:\n%s", out)
	}
}

// `status --json` never shows a fingerprint value, although peers.json
// holds the members' fingerprints.
func TestStatusJSONHoldsNoFingerprintValue(t *testing.T) {
	w := newWriter(t, "node-w", Options{PollEvery: time.Hour})
	cid := w.node.Self().ClusterID
	own := ConfigFingerprint(cid, envOf(map[string]string{"SITEBIN_SMTP_PASS": "a password"}), os.ReadFile)
	f := addMember(t, w, "node-f", "auto", Options{PollEvery: time.Hour, fingerprint: own})
	pollOnce(t, f.node)
	pollOnce(t, w.node)
	raw, err := os.ReadFile(abs(w.dir, PeersFile))
	if err != nil || !strings.Contains(string(raw), own["mail"]) {
		t.Fatalf("peers.json holds no fingerprint of F: %v\n%s", err, raw)
	}
	var out bytes.Buffer
	if err := cliStatus(w.dir, nil, &out, []string{"--json"}); err != nil {
		t.Fatal(err)
	}
	for _, fp := range []Fingerprint{own, w.node.Fingerprint()} {
		for g, v := range fp {
			if strings.Contains(out.String(), v) {
				t.Fatalf("status --json shows the %s digest:\n%s", g, out.String())
			}
		}
	}
}

// decide: a follower whose writer runs another configuration is not
// promotable, and says which groups differ; it still serves.
func TestConfigDiffersCostsPromotability(t *testing.T) {
	clk := newFakeClock()
	w := openWriter(t, "w", Options{Version: "1.2.3"})
	cid := w.node.Self().ClusterID
	own := ConfigFingerprint(cid, envOf(map[string]string{"SITEBIN_TIERS": `{"tiers":[{"id":"free"}]}`}), os.ReadFile)
	theirs := ConfigFingerprint(cid, envOf(map[string]string{"SITEBIN_TIERS": `{"tiers":[{"id":"pro"}]}`}), os.ReadFile)
	n := openFollower(t, w, "f", true, Options{Version: "1.2.3", Now: clk.Now, fingerprint: own})
	// Its Caddy listens, as a running node's does: the rotation it
	// reports follows its /serve, which answers 503 until then.
	n.EdgeReady()
	n.progress = (&fakeProgress{p: currentProgress(clk.Now())}).get
	wid := w.node.Self().NodeID
	for _, r := range []struct {
		name     string
		writerFP Fingerprint
		from     string // the writer that answered with writerFP
		pr       bool
		differs  []string
		reasons  []string
	}{
		{"equal", own, wid, true, nil, nil},
		{"another tiers group", theirs, wid, false, []string{"tiers"},
			[]string{"configuration differs from the writer's: tiers"}},
		{"not known", nil, wid, false, nil, []string{"the writer's configuration is not known yet"}},
		{"known from another writer only", own, ids.New(), false, nil, []string{"the writer's configuration is not known yet"}},
	} {
		t.Run(r.name, func(t *testing.T) {
			n.noteWriterFingerprint(r.from, r.writerFP)
			c := n.Currency()
			if c.Promotable != r.pr || !c.ServingCurrent || !c.InRotation || !slices.Equal(c.ConfigDiffers, r.differs) ||
				!slices.Equal(c.Reasons, r.reasons) {
				t.Errorf("promotable %v serving-current %v in rotation %v differs %v reasons %q; want %v, %v, %q",
					c.Promotable, c.ServingCurrent, c.InRotation, c.ConfigDiffers, c.Reasons, r.pr, r.differs, r.reasons)
			}
			clk.Advance(time.Second) // past the hot paths' cached decision
			checkCached(t, n, c)
		})
	}
}

// A missing image is a warning, never a block.
func TestImageWarningIsNoBlock(t *testing.T) {
	clk := newFakeClock()
	w := openWriter(t, "w", Options{Version: "1.2.3"})
	n := openFollower(t, w, "f", true, Options{Version: "1.2.3", Now: clk.Now})
	n.progress = (&fakeProgress{p: currentProgress(clk.Now())}).get
	before := n.Currency()
	n.SetImageWarning("1 image missing")
	c := n.Currency()
	if !slices.Equal(c.Warnings, []string{"1 image missing"}) || c.Promotable != before.Promotable || !c.Promotable ||
		!slices.Equal(c.Reasons, before.Reasons) {
		t.Fatalf("with the warning: %+v; before: %+v", c, before)
	}
	n.SetImageWarning("")
	if c := n.Currency(); c.Warnings != nil {
		t.Fatalf("a cleared warning stays: %q", c.Warnings)
	}
	// The writer shows it too.
	w.node.SetImageWarning("1 image missing")
	if c := w.node.Currency(); !slices.Equal(c.Warnings, []string{"1 image missing"}) {
		t.Fatalf("the writer's warnings: %q", c.Warnings)
	}
}

// Ready is "takes forwards and its Caddy listens".
func TestReadyNeedsTheEdge(t *testing.T) {
	a := openWriter(t, "a", Options{})
	if a.node.Ready() {
		t.Fatal("ready before anything")
	}
	a.node.AttachForward()
	if a.node.Ready() {
		t.Fatal("ready with forwarding only")
	}
	a.node.EdgeReady()
	if !a.node.Ready() {
		t.Fatal("not ready with forwarding and the edge")
	}
	b := openWriter(t, "b", Options{})
	b.node.EdgeReady()
	if b.node.Ready() {
		t.Fatal("ready with the edge only")
	}
}

// The applied epoch is the follower's position's epoch.
func TestCurrencyCarriesTheAppliedEpoch(t *testing.T) {
	clk := newFakeClock()
	w := openWriter(t, "w", Options{Version: "1.2.3"})
	n := openFollower(t, w, "f", true, Options{Version: "1.2.3", Now: clk.Now})
	fp := &fakeProgress{p: currentProgress(clk.Now())}
	fp.set(func(p *repl.Progress) { p.Applied.Epoch, p.Head.Epoch = 3, 3 })
	n.progress = fp.get
	if c := n.Currency(); c.AppliedEpoch != 3 || c.Applied != 10 {
		t.Fatalf("applied %d.%d, want 3.10", c.AppliedEpoch, c.Applied)
	}
	b, _ := json.Marshal(Currency{Role: "follower"})
	if !strings.Contains(string(b), `"applied_epoch":0`) || strings.Contains(string(b), "warnings") || strings.Contains(string(b), "config_differs") {
		t.Fatalf("JSON %s", b)
	}
}
