//go:build ee

package cluster

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/forward"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/internal/ext"
)

// stopPair is a writer and a follower that know each other in rotation, not
// started, with the default stop grace and a health listener configured.
func stopPair(t *testing.T) (w *testNode, f *Node, fp *fakeProgress, clk *fakeClock, logs *syncBuf) {
	t.Helper()
	clk, logs = newFakeClock(), &syncBuf{}
	o := Options{Version: "1.2.3", Now: clk.Now, Logger: slog.New(slog.NewTextHandler(logs, nil))}
	w = openWriter(t, "w", o)
	f = openFollower(t, w, "f", true, o)
	fp = &fakeProgress{p: currentProgress(clk.Now())}
	f.progress = fp.get
	// The writer's state lists the follower as it is: serving.
	st := *w.node.cur.Load()
	st.Nodes = slices.Clone(f.cur.Load().Nodes)
	w.node.setCur(st)
	for _, n := range []*Node{w.node, f} {
		n.cfg.StopGrace, n.cfg.HealthListen = DefaultStopGrace, "127.0.0.1:7444"
		n.EdgeReady()
	}
	heard(w.node, f, clk.Now())
	heard(f, w.node, clk.Now())
	return w, f, fp, clk, logs
}

// heard has n hold other's report of now, as a poll leaves it.
func heard(n, other *Node, now time.Time) {
	c := other.Currency()
	editReport(n, other.Self().NodeID, func(p *PeerStatus) {
		p.Currency, p.ReportedAt, p.LastPolledUs, p.LastReached = &c, now, now, now
		p.LastError = ""
	})
}

func stopsWith(t *testing.T, n *Node, lead, grace time.Duration) {
	t.Helper()
	if l, g := n.Stopping(); l != lead || g != grace {
		t.Errorf("Stopping = %v, %v; want %v, %v", l, g, lead, grace)
	}
}

// A follower that was asked to stop is out of the rotation at once, with an
// answer that keeps what is open on it, and it serves on until it ends.
func TestStoppingFollowerDrains(t *testing.T) {
	_, f, _, _, _ := stopPair(t)
	h := f.HealthHandler()
	isHealth(t, "GET /serve", healthAsk(h, http.MethodGet, "/serve"), 200, "in rotation\n")

	stopsWith(t, f, drainLead, DefaultStopGrace)
	isHealth(t, "GET /serve while it stops", healthAsk(h, http.MethodGet, "/serve"), 404, "draining to stop\n")
	isHealth(t, "HEAD /serve while it stops", healthAsk(h, http.MethodHead, "/serve"), 404, "")
	if !f.InRotation() {
		t.Error("the serving gate refuses while the node stops: what is open would end")
	}
	c := f.Currency()
	if c.InRotation || c.Promotable {
		t.Errorf("a stopping follower reports in rotation %v, promotable %v", c.InRotation, c.Promotable)
	}
	if n := strings.Count(strings.Join(c.Reasons, "\n"), nodeStopping); n != 1 {
		t.Errorf("the reasons name the stop %d times, want once: %q", n, c.Reasons)
	}
	stopsWith(t, f, drainLead, DefaultStopGrace) // asked again: the same
}

// What /serve answers while a node stops follows from what it answered then:
// one that was out stays out, one that was in never comes back, and one that
// goes stale meanwhile is out for that.
func TestStoppingServeAnswers(t *testing.T) {
	_, f, fp, clk, _ := stopPair(t)
	h := f.HealthHandler()
	stale := func() {
		fp.set(func(p *repl.Progress) { p.Contact = clk.Now().Add(-2 * time.Hour) })
		clk.Advance(time.Second)
	}
	fresh := func() { fp.set(func(p *repl.Progress) { p.Contact = clk.Now() }); clk.Advance(time.Second) }

	stale()
	// No distributor sends visitors here, so there is nothing to lead, but
	// what is open may still finish.
	stopsWith(t, f, 0, DefaultStopGrace)
	isHealth(t, "GET /serve on a stale node that stops", healthAsk(h, http.MethodGet, "/serve"), 503, "not in rotation\n")
	fresh()
	isHealth(t, "GET /serve once it is current again", healthAsk(h, http.MethodGet, "/serve"), 503, "not in rotation\n")

	_, f, fp, clk, _ = stopPair(t)
	h = f.HealthHandler()
	stopsWith(t, f, drainLead, DefaultStopGrace)
	stale()
	isHealth(t, "GET /serve on a stopping node that went stale", healthAsk(h, http.MethodGet, "/serve"), 503, "not in rotation\n")
	fresh()
	isHealth(t, "GET /serve on a stopping node back in contact", healthAsk(h, http.MethodGet, "/serve"), 404, "draining to stop\n")
}

// Nobody can write while the writer is stopped, so it waits less.
func TestStoppingWriterWaitsLess(t *testing.T) {
	w, _, _, _, logs := stopPair(t)
	h := w.node.HealthHandler()
	stopsWith(t, w.node, drainLead, writerStopGrace)
	isHealth(t, "GET /serve", healthAsk(h, http.MethodGet, "/serve"), 404, "draining to stop\n")
	isHealth(t, "GET /writer", healthAsk(h, http.MethodGet, "/writer"), 200, "writer\n")
	if !w.node.Writer() {
		t.Error("a stopping writer takes no writes any more")
	}
	if !strings.Contains(logs.String(), "sitebin cluster switch") {
		t.Errorf("the log does not advise a switch first:\n%s", logs)
	}
	if _, err := w.node.StartSwitch("f", SwitchOptions{}); !errors.Is(err, ErrSwitchRefused) || !strings.Contains(err.Error(), "asked to stop") {
		t.Errorf("a stopping writer's switch: %v, want a refusal that says why", err)
	}

	w, _, _, _, _ = stopPair(t)
	w.node.cfg.StopGrace = 3 * time.Second // less than the writer's cap
	stopsWith(t, w.node, drainLead, 3*time.Second)
}

// What a wait would not serve ends at once. That no other node serves must
// be known for that: this node's picture of the others is up to a poll round
// old, and what is open here is cut when it is wrong.
func TestStoppingWaitsForNothing(t *testing.T) {
	other := func(set func(e *NodeEntry)) func(w *testNode, f *Node, _ *fakeClock) {
		return func(w *testNode, f *Node, _ *fakeClock) {
			st := *f.cur.Load()
			st.Nodes = slices.Clone(st.Nodes)
			i := slices.IndexFunc(st.Nodes, func(e NodeEntry) bool { return e.ID == w.node.Self().NodeID })
			set(&st.Nodes[i])
			f.setCur(st)
		}
	}
	report := func(set func(p *PeerStatus, now time.Time)) func(w *testNode, f *Node, clk *fakeClock) {
		return func(w *testNode, f *Node, clk *fakeClock) {
			editReport(f, w.node.Self().NodeID, func(p *PeerStatus) { set(p, clk.Now()) })
		}
	}
	for _, c := range []struct {
		name string
		set  func(w *testNode, f *Node, clk *fakeClock)
		lead time.Duration
		want time.Duration
		says string // what the log gives as the reason nobody else serves
	}{
		{"no grace", func(_ *testNode, f *Node, _ *fakeClock) { f.cfg.StopGrace = 0 }, 0, 0, ""},
		{"its Caddy does not listen", func(_ *testNode, f *Node, _ *fakeClock) { f.edgeReady.Store(false) }, 0, 0, ""},
		{"no health listener", func(_ *testNode, f *Node, _ *fakeClock) { f.cfg.HealthListen = "" }, 0, DefaultStopGrace, ""},
		{"it is the only member", func(_ *testNode, f *Node, _ *fakeClock) {
			st := *f.cur.Load()
			st.Nodes = slices.DeleteFunc(slices.Clone(st.Nodes), func(e NodeEntry) bool { return e.ID != f.Self().NodeID })
			f.setCur(st)
		}, 0, 0, "it is the only member"},
		{"the only other node is switched off", other(func(e *NodeEntry) { e.Serving = false }), 0, 0, "w's serving switch is off"},
		{"the only other node neither answers nor polls", func(w *testNode, f *Node, clk *fakeClock) {
			clk.Advance(f.o.PollEvery + f.o.PeerTimeout + time.Second)
			report(func(p *PeerStatus, now time.Time) { p.LastError, p.LastErrorAt = "connection refused", now })(w, f, clk)
		}, 0, 0, "w does not answer"},
		{"the only other node missed one poll", func(w *testNode, f *Node, clk *fakeClock) {
			clk.Advance(f.o.PollEvery)
			report(func(p *PeerStatus, now time.Time) { p.LastError, p.LastErrorAt = "the peer answered HTTP 500", now })(w, f, clk)
		}, drainLead, DefaultStopGrace, ""},
		{"the only other node never answered nor reported", report(func(p *PeerStatus, now time.Time) {
			*p = PeerStatus{NodeID: p.NodeID, LastError: "connection refused", LastErrorAt: now}
		}), 0, 0, "w does not answer"},
		{"the only other node reported since it did not answer", func(w *testNode, f *Node, clk *fakeClock) {
			editReport(f, w.node.Self().NodeID, func(p *PeerStatus) { p.LastError, p.LastErrorAt = "connection refused", clk.Now() })
			clk.Advance(time.Second)
			editReport(f, w.node.Self().NodeID, func(p *PeerStatus) { p.LastPolledUs, p.ReportedAt = clk.Now(), clk.Now() })
		}, drainLead, DefaultStopGrace, ""},
		{"the only other node was out of rotation as it last reported", report(func(p *PeerStatus, _ time.Time) {
			c := *p.Currency
			c.InRotation = false
			p.Currency = &c
		}), drainLead, DefaultStopGrace, ""},
		{"the only other node answers, but has not reported for long", func(w *testNode, f *Node, clk *fakeClock) {
			clk.Advance(time.Minute)
			editReport(f, w.node.Self().NodeID, func(p *PeerStatus) { p.LastReached = clk.Now() })
		}, drainLead, DefaultStopGrace, ""},
		{"nothing is known of the only other node yet", func(w *testNode, f *Node, _ *fakeClock) {
			other(func(e *NodeEntry) { e.Address = "10.0.0.1:7443" })(w, f, nil)
			f.peers.mu.Lock()
			delete(f.peers.m, w.node.Self().NodeID)
			f.peers.mu.Unlock()
		}, drainLead, DefaultStopGrace, ""},
		{"a switchover's target, from the notice on", func(_ *testNode, f *Node, clk *fakeClock) {
			f.handoverMu.Lock()
			f.noticeUntil = clk.Now().Add(handoverTTL)
			f.targetDrainLocked(clk.Now())
			f.handoverMu.Unlock()
		}, 0, 0, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			w, f, _, clk, logs := stopPair(t)
			c.set(w, f, clk)
			stopsWith(t, f, c.lead, c.want)
			if said := strings.Contains(logs.String(), "no other node"); said != (c.says != "") || !strings.Contains(logs.String(), c.says) {
				t.Errorf("the log is\n%s\nwant the reason %q", logs, c.says)
			}
		})
	}
	t.Run("a writer that switches", func(t *testing.T) {
		w, _, _, _, _ := stopPair(t)
		w.node.sw.claimed = true
		stopsWith(t, w.node, 0, 0)
	})
}

// A rolling restart: the follower is back, its /serve says so, and the
// writer is restarted at once. The writer still holds the report the
// follower sent as it started, before its Caddy listened and before it had
// reconciled, and drains all the same.
func TestStoppingDrainsRightAfterTheOthersReturn(t *testing.T) {
	w, f, fp, clk, logs := stopPair(t)
	id := f.Self().NodeID
	editReport(w.node, id, func(p *PeerStatus) { p.LastError, p.LastErrorAt = "connection refused", clk.Now() })
	clk.Advance(time.Second)
	f.edgeReady.Store(false)
	fp.set(func(p *repl.Progress) { p.Contact, p.Reconciled = time.Time{}, false })
	c := f.Currency()
	editReport(w.node, id, func(p *PeerStatus) { p.Currency, p.ReportedAt, p.LastPolledUs = &c, clk.Now(), clk.Now() })
	clk.Advance(2 * time.Second)
	fp.set(func(p *repl.Progress) { *p = currentProgress(clk.Now()) })
	f.EdgeReady()
	isHealth(t, "GET /serve on the follower that is back", healthAsk(f.HealthHandler(), http.MethodGet, "/serve"), 200, "in rotation\n")

	stopsWith(t, w.node, drainLead, writerStopGrace)
	isHealth(t, "GET /serve on the writer", healthAsk(w.node.HealthHandler(), http.MethodGet, "/serve"), 404, "draining to stop\n")
	if strings.Contains(logs.String(), "no other node") {
		t.Errorf("the log says nobody else serves:\n%s", logs)
	}
}

// A node that stops takes no handover: the writer would hand the cluster to
// a node that is about to end.
func TestStoppingTargetRefusesThePrepare(t *testing.T) {
	t.Parallel()
	w, tn, _ := targetPair(t, nil)
	tn.node.Stopping()
	a := mustPost(t, w, tn, HandoverPath, prepareAt(t, w, headOf(t, w).Seq))
	requireAnswer(t, "a prepare on a stopping node", a, http.StatusConflict, codeNotPromotable)
	if !strings.Contains(a.msg, nodeStopping) {
		t.Errorf("the refusal says %q", a.msg)
	}
}

// Over the wire, on a running node: its health listener answers the 404
// until the run ends, not only until the node was asked to stop, since a
// distributor cuts what is open on a node that answers nothing.
func TestStoppingKeepsTheHealthListener(t *testing.T) {
	t.Parallel()
	w, tn, _ := targetPair(t, nil)
	serveOn(t, w, tn)
	url := "http://" + tn.health + "/serve"
	if code, body, _ := healthGet(t, http.MethodGet, url, nil); code != 200 {
		t.Fatalf("GET /serve = %d %q", code, body)
	}
	if lead, grace := tn.node.Stopping(); lead <= 0 || grace != DefaultStopGrace {
		t.Fatalf("Stopping = %v, %v", lead, grace)
	}
	for range 3 {
		if code, body, _ := healthGet(t, http.MethodGet, url, nil); code != 404 || body != "draining to stop\n" {
			t.Errorf("GET /serve while it stops = %d %q", code, body)
		}
	}
	requireRunning(t, tn, 100*time.Millisecond)
	tn.stop()
	if resp, err := healthClient().Get(url); err == nil {
		resp.Body.Close()
		t.Errorf("GET /serve after the end = %d, want no answer", resp.StatusCode)
	}
}

// writerStub answers a follower's forwards as the writer's intake would.
type writerStub struct{ srv *httptest.Server }

func (w writerStub) DoWriter(req *http.Request) (*http.Response, error) {
	u, err := url.Parse(w.srv.URL)
	if err != nil {
		return nil, err
	}
	req.URL.Scheme, req.URL.Host = u.Scheme, u.Host
	return w.srv.Client().Do(req)
}

// A follower that stops breaks off the event stream of a client that listens
// streamStopGrace after the lead, so that it never holds the stop for the
// whole grace, and not before. An event stream that ends by itself goes on
// past that and comes whole.
func TestStoppingEndsRelayedStreams(t *testing.T) {
	t.Parallel()
	const lead = 200 * time.Millisecond
	w, tn, _ := targetPair(t, func(o *Options) { o.testDrainLead = lead })
	serveOn(t, w, tn)
	finish := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(forward.ForwardedHeader, "1")
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: 1\n\n")
		http.NewResponseController(w).Flush()
		if r.Method == http.MethodPost {
			<-finish
			io.WriteString(w, "data: 2\n\n")
			return
		}
		select {
		case <-r.Context().Done():
		case <-finish: // a stream nothing ended must not hold the test's end
		}
	}))
	t.Cleanup(srv.Close)
	release := sync.OnceFunc(func() { close(finish) })
	t.Cleanup(release)
	n := tn.node
	n.forwarder = forward.NewForwarder(writerStub{srv}, quietLogger())

	type end struct {
		body     string
		panicked any
		err      error
	}
	open := func(method string) <-chan end {
		ended := make(chan end, 1)
		go func() {
			rec := httptest.NewRecorder()
			var e end
			defer func() {
				e.panicked, e.body = recover(), rec.Body.String()
				ended <- e
			}()
			r := httptest.NewRequest(method, "http://example.test/events", nil)
			r.Header.Set("Accept", "text/event-stream")
			e.err = n.forwarder.Forward(rec, r, ext.Forwarded{ClientIP: "203.0.113.7", Host: "example.test", URI: "/events"})
		}()
		return ended
	}
	listening, answer := open(http.MethodGet), open(http.MethodPost)
	asked := time.Now()
	if l, g := n.Stopping(); l != lead || g != DefaultStopGrace {
		t.Fatalf("Stopping = %v, %v", l, g)
	}
	select {
	case e := <-listening:
		if took := time.Since(asked); e.panicked != http.ErrAbortHandler || took < lead+streamStopGrace {
			t.Errorf("the stream ended after %v with %v, %v; want it broken off after %v", took, e.err, e.panicked, lead+streamStopGrace)
		}
		if e.body != "data: 1\n\n" {
			t.Errorf("the stream carried %q", e.body)
		}
	case <-time.After(streamStopGrace + handoverBound):
		t.Fatal("the stream was never ended")
	}
	select {
	case e := <-answer:
		t.Fatalf("an answer that ends by itself was cut: %q, %v, %v", e.body, e.err, e.panicked)
	case <-time.After(500 * time.Millisecond):
	}
	release()
	select {
	case e := <-answer:
		if e.body != "data: 1\n\ndata: 2\n\n" || e.err != nil || e.panicked != nil {
			t.Errorf("the answer ended with %q, %v, %v; want it whole", e.body, e.err, e.panicked)
		}
	case <-time.After(handoverBound):
		t.Fatal("the answer never ended")
	}
}

// SITEBIN_CLUSTER_STOP_GRACE, on a joining node and on a member's start.
func TestLoadConfigStopGrace(t *testing.T) {
	const name = "SITEBIN_CLUSTER_STOP_GRACE"
	for what, load := range map[string]func(func(string) string) (Config, error){
		"LoadConfig": LoadConfig, "LoadMemberConfig": LoadMemberConfig,
	} {
		for set, want := range map[string]time.Duration{
			"": DefaultStopGrace, " ": DefaultStopGrace, "0": 0, "0s": 0, "1s": MinStopGrace, "90s": 90 * time.Second, "1h": MaxStopGrace,
		} {
			if c, err := load(envOf(map[string]string{name: set})); err != nil || c.StopGrace != want {
				t.Errorf("%s %q: %v, %v; want %v", what, set, c.StopGrace, err, want)
			}
		}
		for set, says := range map[string]string{"x": "duration", "120": "duration", "-1s": "1s", "500ms": "1s", "61m": "1h"} {
			if _, err := load(envOf(map[string]string{name: set})); err == nil || !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), says) {
				t.Errorf("%s %q: %v, want an error naming the variable and saying %q", what, set, err, says)
			}
		}
	}
	// Node-local: nodes may differ in it without a warning.
	if a, b := testFP(t, map[string]string{name: "10s"}), testFP(t, nil); len(a.Differs(b)) != 0 {
		t.Errorf("the grace is in the configuration fingerprint: %v", a.Differs(b))
	}
}

func testFP(t *testing.T, env map[string]string) Fingerprint {
	t.Helper()
	return ConfigFingerprint("c", envOf(env), func(string) ([]byte, error) { return nil, io.EOF })
}
