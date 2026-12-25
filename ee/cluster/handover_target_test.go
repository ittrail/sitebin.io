//go:build ee

package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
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
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/store"
)

// The target's side of a switchover: a writer W and its follower
// T in one process (bootCluster), with W's handover requests sent by hand,
// as W's switch sends them. Nothing freezes W here, so a test keeps
// W still between the prepare and the confirm itself.

// handoverBound bounds every wait for an event in these tests: the
// suites run under heavy load.
const handoverBound = 30 * time.Second

// targetPair boots a writer W and one follower T, both at release 1.2.3,
// waits until T holds what W holds, and has T poll W once more so that it
// holds W's state of the moment. T's own poll loop then waits an hour, so
// T's state changes only through the handover routes and the test. tune
// edits T's Options last.
func targetPair(t *testing.T, tune func(*Options)) (w, tn *testNode, root *featured.Root) {
	t.Helper()
	w, fs, root := bootCluster(t, 1, func(r *rig) {
		r.version = "1.2.3"
		r.followerOpts = func(o *Options) {
			o.PollEvery = time.Hour
			if tune != nil {
				tune(o)
			}
		}
	})
	tn = fs[0]
	waitSynced(t, w, tn, 2*time.Minute)
	pollOnce(t, tn.node)
	if ws, ts := mustState(t, w), mustState(t, tn); ws.Revision != ts.Revision {
		t.Fatalf("T holds revision %d of the state, W %d", ts.Revision, ws.Revision)
	}
	return w, tn, root
}

// headOf makes W's marks durable and answers its journal's head.
func headOf(t *testing.T, w *testNode) journal.Position {
	t.Helper()
	j := w.node.Journal()
	if err := j.Flush(); err != nil {
		t.Fatal(err)
	}
	h, err := j.Head()
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// prepareAt is the prepare W sends at seq: its epoch, its journal's boot,
// its release and configuration, and its state as it holds it now, which
// stands for the state it froze.
func prepareAt(t *testing.T, w *testNode, seq uint64) HandoverRequest {
	t.Helper()
	st := mustState(t, w)
	return HandoverRequest{Epoch: st.Epoch, Boot: w.node.Journal().Boot(), Seq: seq,
		Version: w.node.o.Version, Fingerprint: w.node.Fingerprint(), State: st}
}

// peerAnswer is what a node answered a call: the status, and the error's
// code and message, or the body of a 200.
type peerAnswer struct {
	status    int
	code, msg string
	body      []byte
}

// postPeer sends body (a string as it is, anything else as JSON) from the
// node `from` to path on the node `to`, over the cluster wire, with from's
// certificate. It may run in a goroutine.
func postPeer(from, to *testNode, path string, body any) (peerAnswer, error) {
	var b []byte
	if s, ok := body.(string); ok {
		b = []byte(s)
	} else {
		var err error
		if b, err = json.Marshal(body); err != nil {
			return peerAnswer{}, err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, NodeURL(to.node.Self().NodeID, path), bytes.NewReader(b))
	if err != nil {
		return peerAnswer{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := from.node.Client().Do(req)
	if err != nil {
		return peerAnswer{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return peerAnswer{}, err
	}
	a := peerAnswer{status: resp.StatusCode, body: raw}
	if resp.StatusCode != http.StatusOK {
		var e struct{ Error, Message string }
		json.Unmarshal(raw, &e)
		a.code, a.msg = e.Error, e.Message
	}
	return a, nil
}

func mustPost(t *testing.T, from, to *testNode, path string, body any) peerAnswer {
	t.Helper()
	a, err := postPeer(from, to, path, body)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	return a
}

// prepareOK sends req from W to T and requires a 200; it answers T's
// handover id.
func prepareOK(t *testing.T, w, tn *testNode, req HandoverRequest) HandoverAnswer {
	t.Helper()
	a := mustPost(t, w, tn, HandoverPath, req)
	if a.status != http.StatusOK {
		t.Fatalf("the prepare answered %d %s: %s\nT's log:\n%s", a.status, a.code, a.msg, tail(tn.logs.String()))
	}
	var ans HandoverAnswer
	if err := json.Unmarshal(a.body, &ans); err != nil {
		t.Fatalf("the prepare's answer %q: %v", a.body, err)
	}
	return ans
}

// confirmFor is W's confirm of the prepared handover id at req's position.
func confirmFor(id string, req HandoverRequest, serve bool) ConfirmRequest {
	return ConfirmRequest{Handover: id, Epoch: req.Epoch, Seq: req.Seq, Serve: serve}
}

// confirmed decodes a 200 confirm answer's state.
func confirmed(t *testing.T, a peerAnswer) State {
	t.Helper()
	if a.status != http.StatusOK {
		t.Fatalf("the confirm answered %d %s: %s", a.status, a.code, a.msg)
	}
	var ans ConfirmAnswer
	if err := json.Unmarshal(a.body, &ans); err != nil {
		t.Fatalf("the confirm's answer %q: %v", a.body, err)
	}
	return ans.State
}

// phaseOf is the phase of n's handover record id; ok is false without one.
func phaseOf(n *Node, id string) (phase string, ok bool) {
	n.handoverMu.Lock()
	defer n.handoverMu.Unlock()
	rec, ok := n.handovers[id]
	if !ok {
		return "", false
	}
	return rec.phase, true
}

// recordCount is how many handover records n keeps, tombstones included.
func recordCount(n *Node) int {
	n.handoverMu.Lock()
	defer n.handoverMu.Unlock()
	return len(n.handovers)
}

// stateJSON is st as cluster.json holds it, for comparing states whole.
func stateJSON(t *testing.T, st State) string {
	t.Helper()
	b, err := encodeState(st)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// jsonOf is v as JSON, for comparing values that hold times.
func jsonOf(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// requireAnswer requires a refusal's status and code.
func requireAnswer(t *testing.T, what string, a peerAnswer, status int, code string) {
	t.Helper()
	if a.status != status || a.code != code {
		t.Fatalf("%s answered %d %s (%s), want %d %s", what, a.status, a.code, a.msg, status, code)
	}
}

// writeHold makes a node's test hold name step ("" removes the file). On
// Windows a hold polling the file keeps it open for a moment, and a remove
// meanwhile fails with a sharing violation: the remove is tried again for a
// few seconds.
func writeHold(t *testing.T, dir, step string) {
	t.Helper()
	p := abs(dir, TestHoldFile)
	if step == "" {
		deadline := time.Now().Add(5 * time.Second)
		for {
			err := os.Remove(p)
			if err == nil || errors.Is(err, os.ErrNotExist) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal(err)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(step+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A site written on W just before the prepare: T catches up to W's head,
// answers 200 with that position, keeps a prepared record and holds the
// site.
func TestPrepareCatchesUpAndAnswers(t *testing.T) {
	t.Parallel()
	w, tn, root := targetPair(t, nil)
	site, _, err := root.Store.Create()
	if err != nil {
		t.Fatal(err)
	}
	const page = "<h1>written just before the handover</h1>"
	if err := root.Store.SaveFile(site, "index.html", strings.NewReader(page)); err != nil {
		t.Fatal(err)
	}
	head := headOf(t, w)
	ans := prepareOK(t, w, tn, prepareAt(t, w, head.Seq))
	if ans.Applied != head.String() {
		t.Errorf("applied %q, want the head %s", ans.Applied, head)
	}
	if !ids.ValidID(ans.Handover) {
		t.Errorf("handover id %q", ans.Handover)
	}
	if p, ok := phaseOf(tn.node, ans.Handover); !ok || p != phasePrepared {
		t.Errorf("T's record: %q %v, want prepared", p, ok)
	}
	rel, err := filepath.Rel(w.dir, filepath.Join(site.FilesDir(), "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(tn.dir, rel)); err != nil || string(b) != page {
		t.Errorf("the site on T: %q, %v", b, err)
	}
	if want := "cluster: handover from node-w: prepared at " + head.String(); !strings.Contains(tn.logs.String(), want) {
		t.Errorf("T's log has no %q:\n%s", want, tail(tn.logs.String()))
	}
}

// The prepare carries W's frozen state, which T adopts before its
// checks. A serving switch W turned off just before (T still at the
// revision before it) holds on T after the prepare.
func TestPrepareAdoptsTheWritersState(t *testing.T) {
	t.Parallel()
	w, tn, _ := targetPair(t, nil)
	serveOn(t, w, tn)
	before := mustState(t, tn)
	if err := cliServe(w.dir, io.Discard, []string{"off", tn.node.Self().Name}); err != nil {
		t.Fatal(err)
	}
	frozen := mustState(t, w)
	if frozen.Revision != before.Revision+1 {
		t.Fatalf("W's state is at revision %d after the switch, T's at %d", frozen.Revision, before.Revision)
	}
	time.Sleep(time.Second)
	if got := mustState(t, tn); got.Revision != before.Revision {
		t.Fatalf("T adopted revision %d before the prepare", got.Revision)
	}
	prepareOK(t, w, tn, prepareAt(t, w, headOf(t, w).Seq))
	after := mustState(t, tn)
	e, _ := after.Node(tn.node.Self().NodeID)
	if after.Revision != frozen.Revision || e.Serving {
		t.Fatalf("T's state after the prepare: revision %d, serving %v; want %d, off", after.Revision, e.Serving, frozen.Revision)
	}
	if c := tn.node.Currency(); c.InRotation {
		t.Errorf("T is in rotation with its switch off: %+v", c)
	}
}

// W's frozen state is adopted BEFORE the epoch and
// boot check, the promotability check and the busy check. A prepare any of
// them refuses keeps no record, and still leaves T at W's newer revision.
func TestPrepareAdoptsBeforeItsChecks(t *testing.T) {
	t.Parallel()
	w, tn, _ := targetPair(t, nil)
	name := tn.node.Self().Name
	next := "on" // T's serving switch, which a join left off
	// newer moves W's state on by one revision (T's serving switch), which
	// T has not adopted: its poll loop waits an hour.
	newer := func(t *testing.T) State {
		t.Helper()
		before := mustState(t, w)
		if err := cliServe(w.dir, io.Discard, []string{next, name}); err != nil {
			t.Fatal(err)
		}
		next = map[string]string{"on": "off", "off": "on"}[next]
		st := mustState(t, w)
		if st.Revision != before.Revision+1 {
			t.Fatalf("W's state is at revision %d after the switch, was %d", st.Revision, before.Revision)
		}
		if got := mustState(t, tn); got.Revision >= st.Revision {
			t.Fatalf("T adopted revision %d before the prepare", got.Revision)
		}
		return st
	}
	adopted := func(t *testing.T, want State) {
		t.Helper()
		if got := mustState(t, tn); got.Revision != want.Revision {
			t.Errorf("T holds revision %d after the refused prepare, want W's %d: the state was not adopted before the check", got.Revision, want.Revision)
		}
	}
	for _, row := range []struct {
		name string
		edit func(*HandoverRequest)
		code string
	}{
		{"another writer boot (check 4)", func(r *HandoverRequest) { r.Boot = "another-boot" }, codeWrongEpoch},
		{"a newer writer (check 5)", func(r *HandoverRequest) { r.Version = "1.2.4" }, codeNotPromotable},
		{"another configuration (check 5)", func(r *HandoverRequest) { r.Fingerprint["mail"] = strings.Repeat("0", 32) }, codeNotPromotable},
	} {
		t.Run(row.name, func(t *testing.T) {
			st := newer(t)
			req := prepareAt(t, w, headOf(t, w).Seq)
			row.edit(&req)
			requireAnswer(t, "the prepare", mustPost(t, w, tn, HandoverPath, req), http.StatusConflict, row.code)
			adopted(t, st)
			if n := recordCount(tn.node); n != 0 {
				t.Errorf("%d records kept", n)
			}
		})
	}
	t.Run("busy (check 6)", func(t *testing.T) {
		prepareOK(t, w, tn, prepareAt(t, w, headOf(t, w).Seq)) // a live prepared record
		st := newer(t)
		requireAnswer(t, "a prepare while one is prepared", mustPost(t, w, tn, HandoverPath, prepareAt(t, w, headOf(t, w).Seq)),
			http.StatusConflict, codeHandoverBusy)
		adopted(t, st)
		if n := recordCount(tn.node); n != 1 {
			t.Errorf("%d records kept, want the one prepared", n)
		}
	})
}

// Every check of the prepare, in its order, refuses with its status and
// code and keeps nothing: no record, and T's state as it was. A second
// prepare while one catches up, or while one is prepared, is busy.
func TestPrepareRefuses(t *testing.T) {
	t.Parallel()
	w, tn, _ := targetPair(t, func(o *Options) { o.testHold = true })
	head := headOf(t, w)
	tid := tn.node.Self().NodeID
	edit := func(fn func(*HandoverRequest)) func() any {
		return func() any {
			req := prepareAt(t, w, head.Seq)
			fn(&req)
			return req
		}
	}
	same := edit(func(*HandoverRequest) {})
	rows := []struct {
		name     string
		from, to *testNode
		req      func() any
		status   int
		code     string
		says     string
	}{
		{"a request that is not one", w, tn, func() any { return `{"epoch":` }, http.StatusBadRequest, "BAD_REQUEST", ""},
		{"a caller that is not the writer", tn, tn, same, http.StatusForbidden, codeNotTheWriter, ""},
		{"a handover asked of the writer", w, w, same, http.StatusConflict, codeNotFollower, ""},
		{"a state another writer claims at the epoch", w, tn, edit(func(r *HandoverRequest) { r.State.Writer = tid }),
			http.StatusConflict, codeWrongEpoch, ""},
		{"a state older than this node's", w, tn, edit(func(r *HandoverRequest) { r.State.Revision-- }),
			http.StatusConflict, codeWrongEpoch, ""},
		{"another epoch", w, tn, edit(func(r *HandoverRequest) { r.Epoch++ }), http.StatusConflict, codeWrongEpoch, ""},
		{"another writer boot", w, tn, edit(func(r *HandoverRequest) { r.Boot = "another-boot" }), http.StatusConflict, codeWrongEpoch, ""},
		{"a newer writer", w, tn, edit(func(r *HandoverRequest) { r.Version = "1.2.4" }),
			http.StatusConflict, codeNotPromotable, "version 1.2.3 is older than the writer's 1.2.4"},
		{"an unknown version", w, tn, edit(func(r *HandoverRequest) { r.Version = "dev" }),
			http.StatusConflict, codeNotPromotable, "version unknown"},
		{"another configuration", w, tn, edit(func(r *HandoverRequest) { r.Fingerprint["mail"] = strings.Repeat("0", 32) }),
			http.StatusConflict, codeNotPromotable, "configuration differs from the writer's: mail"},
		{"no configuration", w, tn, edit(func(r *HandoverRequest) { r.Fingerprint = nil }),
			http.StatusConflict, codeNotPromotable, "the writer's configuration is not known"},
	}
	before := stateJSON(t, mustState(t, tn))
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			a := mustPost(t, row.from, row.to, HandoverPath, row.req())
			requireAnswer(t, "the prepare", a, row.status, row.code)
			if !strings.Contains(a.msg, row.says) {
				t.Errorf("message %q does not say %q", a.msg, row.says)
			}
			if n := recordCount(tn.node) + recordCount(w.node); n != 0 {
				t.Errorf("%d records kept", n)
			}
			if after := stateJSON(t, mustState(t, tn)); after != before {
				t.Errorf("T's state changed:\n%s\nwant\n%s", after, before)
			}
		})
	}

	t.Run("busy", func(t *testing.T) {
		// A prepare held at catching-up (the test hold) keeps a second one
		// out; once it is prepared, its live record does.
		writeHold(t, tn.dir, "catching-up")
		first := make(chan peerAnswer, 1)
		req := same()
		go func() {
			a, err := postPeer(w, tn, HandoverPath, req)
			if err != nil {
				a = peerAnswer{msg: err.Error()}
			}
			first <- a
		}()
		waitFor(t, handoverBound, "the prepare held at catching-up", func() bool {
			return strings.Contains(tn.logs.String(), "cluster: test hold at catching-up")
		})
		requireAnswer(t, "a prepare while one catches up", mustPost(t, w, tn, HandoverPath, same()), http.StatusConflict, codeHandoverBusy)
		writeHold(t, tn.dir, "")
		var a peerAnswer
		select {
		case a = <-first:
		case <-time.After(handoverBound):
			t.Fatal("the held prepare never answered")
		}
		if a.status != http.StatusOK {
			t.Fatalf("the held prepare answered %d %s: %s", a.status, a.code, a.msg)
		}
		requireAnswer(t, "a prepare while one is prepared", mustPost(t, w, tn, HandoverPath, same()), http.StatusConflict, codeHandoverBusy)
		if n := recordCount(tn.node); n != 1 {
			t.Errorf("%d records kept, want the one prepared", n)
		}
	})
}

// A unit that keeps failing on T is a refusal naming it (409); a journal
// that never reaches N within the (shortened) deadline is a timeout (504).
// Neither keeps a record.
func TestPrepareTimesOut(t *testing.T) {
	t.Parallel()
	var deadline atomic.Int64
	w, tn, root := targetPair(t, func(o *Options) {
		o.handoverMax = func() time.Duration { return time.Duration(deadline.Load()) }
	})
	plain := root.Sites["plain"]
	unit := store.SiteUnit(plain.ViewID)
	meta := filepath.Join(plain.Dir(), "meta.json")
	good, err := os.ReadFile(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(meta, []byte(`{"id":`), 0o644); err != nil {
		t.Fatal(err)
	}
	w.node.Journal().Mark(unit, true)
	waitFor(t, time.Minute, "the unit failing on T", func() bool {
		for _, u := range tn.node.Replica().Progress().Pending {
			if u.Unit == unit && u.Failing != "" {
				return true
			}
		}
		return false
	})
	a := mustPost(t, w, tn, HandoverPath, prepareAt(t, w, headOf(t, w).Seq))
	requireAnswer(t, "a prepare with a unit failing", a, http.StatusConflict, codeNotPromotable)
	if !strings.Contains(a.msg, unit+" cannot be applied") {
		t.Errorf("the refusal does not name %s: %q", unit, a.msg)
	}
	if n := recordCount(tn.node); n != 0 {
		t.Errorf("%d records kept", n)
	}

	if err := os.WriteFile(meta, good, 0o644); err != nil {
		t.Fatal(err)
	}
	w.node.Journal().Mark(unit, true)
	waitFor(t, time.Minute, "the unit applied on T", func() bool { return !pendingUnit(tn, unit) })
	deadline.Store(int64(time.Second))
	head := headOf(t, w)
	to := journal.Position{Epoch: head.Epoch, Seq: head.Seq + 5}
	start := time.Now()
	a = mustPost(t, w, tn, HandoverPath, prepareAt(t, w, to.Seq))
	requireAnswer(t, "a prepare past the journal's head", a, http.StatusGatewayTimeout, codeTimeout)
	if !strings.Contains(a.msg, fmt.Sprintf("records up to %s not received yet", to)) {
		t.Errorf("the timeout says %q", a.msg)
	}
	if took := time.Since(start); took > handoverBound {
		t.Errorf("the prepare took %v with a deadline of 1 s", took)
	}
	if n := recordCount(tn.node); n != 0 {
		t.Errorf("%d records kept", n)
	}
}

// The confirm promotes T to the writer of E + 1 from W's frozen state,
// with the switchover in its history, writes both markers, sets T's switch
// for Serve, answers the state (after the committed hold, which only
// delays), and ends T so that it starts again as the writer.
func TestConfirmPromotesAndEnds(t *testing.T) {
	t.Parallel()
	w, tn, _ := targetPair(t, func(o *Options) { o.testHold = true })
	head := headOf(t, w)
	req := prepareAt(t, w, head.Seq)
	frozen := req.State
	id := prepareOK(t, w, tn, req).Handover
	writeHold(t, tn.dir, "committed")
	answered := make(chan peerAnswer, 1)
	go func() {
		a, err := postPeer(w, tn, HandoverConfirmPath, confirmFor(id, req, true))
		if err != nil {
			a = peerAnswer{msg: err.Error()}
		}
		answered <- a
	}()
	waitFor(t, handoverBound, "the confirm held at committed", func() bool {
		return strings.Contains(tn.logs.String(), "cluster: test hold at committed")
	})
	if st := mustState(t, tn); st.Epoch != frozen.Epoch+1 {
		t.Fatalf("T holds epoch %d at the committed hold, want %d", st.Epoch, frozen.Epoch+1)
	}
	// What T's poll loop runs after every round: it must not end T before
	// the confirm has answered, or the hold (the e2e's kill point) lasts
	// only until the next round.
	tn.node.checkRole()
	select {
	case a := <-answered:
		t.Fatalf("the confirm answered during the hold: %d %s", a.status, a.code)
	case err := <-tn.node.Ended():
		t.Fatalf("T ended during the committed hold: %v", err)
	case <-time.After(time.Second):
	}
	writeHold(t, tn.dir, "")
	var a peerAnswer
	select {
	case a = <-answered:
	case <-time.After(handoverBound):
		t.Fatal("the confirm never answered")
	}
	got := confirmed(t, a)
	st := mustState(t, tn)
	if stateJSON(t, got) != stateJSON(t, st) {
		t.Errorf("the answer's state is not T's:\n%s\nT holds\n%s", stateJSON(t, got), stateJSON(t, st))
	}
	self := tn.node.Self().NodeID
	if st.Epoch != frozen.Epoch+1 || st.Writer != self || st.Revision != 1 || st.ClusterID != frozen.ClusterID {
		t.Fatalf("T's state: epoch %d, writer %s, revision %d", st.Epoch, st.Writer, st.Revision)
	}
	wantNodes := append([]NodeEntry(nil), frozen.Nodes...)
	for i := range wantNodes {
		if wantNodes[i].ID == self {
			wantNodes[i].Serving = true
		}
	}
	if got, want := jsonOf(t, st.Nodes), jsonOf(t, wantNodes); got != want {
		t.Errorf("T's nodes:\n%s\nwant W's frozen ones, T serving:\n%s", got, want)
	}
	if len(st.History) != len(frozen.History)+1 {
		t.Fatalf("history %+v after %+v", st.History, frozen.History)
	}
	last := st.History[len(st.History)-1]
	last.At = time.Time{}
	if want := (EpochEntry{Epoch: frozen.Epoch + 1, Writer: self, Kind: KindSwitchover, FromEpoch: frozen.Epoch, FromSeq: head.Seq}); last != want {
		t.Errorf("the new history entry %+v, want %+v", last, want)
	}
	var pm promotedMarker
	if ok, err := readMarker(tn.dir, PromotedFile, &pm); !ok || err != nil || pm.Epoch != st.Epoch {
		t.Errorf("PromotedFile: %v %v %+v", ok, err, pm)
	}
	if ok, err := readMarker(tn.dir, StartContainersFile, nil); !ok || err != nil {
		t.Errorf("StartContainersFile: %v %v", ok, err)
	}
	if p, ok := phaseOf(tn.node, id); !ok || p != phaseCommitted {
		t.Errorf("T's record: %q %v, want committed", p, ok)
	}
	if want := fmt.Sprintf("cluster: handover from node-w: this node is the writer of epoch %d", st.Epoch); !strings.Contains(tn.logs.String(), want) {
		t.Errorf("T's log has no %q", want)
	}
	select {
	case err := <-tn.node.Ended():
		if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("(epoch %d)", st.Epoch)) {
			t.Errorf("Ended = %v", err)
		}
	case <-time.After(handoverBound):
		t.Fatal("T did not end after its promotion")
	}
}

// serveBody is /serve's body for its status code.
func serveBody(code int) string {
	switch code {
	case http.StatusOK:
		return healthInRotation
	case http.StatusNotFound:
		return healthDraining
	}
	return healthNotInRotation
}

// targetServe requires T's /serve answer: 200 in rotation, 404 while it
// drains, or 503.
func targetServe(t *testing.T, h http.Handler, what string, code int) {
	t.Helper()
	isHealth(t, "T's /serve "+what, healthAsk(h, http.MethodGet, "/serve"), code, serveBody(code))
}

// watchServe asks h's /serve every 10 ms until the returned stop is called,
// which answers every code it got that is none of want.
func watchServe(h http.Handler, want ...int) (stop func() []int) {
	done, watched := make(chan struct{}), make(chan []int, 1)
	go func() {
		var other []int
		for {
			select {
			case <-done:
				watched <- other
				return
			case <-time.After(10 * time.Millisecond):
			}
			if code := healthAsk(h, http.MethodGet, "/serve").Code; !slices.Contains(want, code) {
				other = append(other, code)
			}
		}
	}()
	return func() []int {
		close(done)
		return <-watched
	}
}

// noticeOK sends W's notice to T at W's epoch and requires a 200.
func noticeOK(t *testing.T, w, tn *testNode) {
	t.Helper()
	a := mustPost(t, w, tn, HandoverNoticePath, HandoverNotice{Epoch: mustState(t, w).Epoch})
	if a.status != http.StatusOK {
		t.Fatalf("the notice answered %d %s: %s", a.status, a.code, a.msg)
	}
}

// endsPromptly requires that T ends within drainLead/2 of answered: its
// drain holds nothing back.
func endsPromptly(t *testing.T, tn *testNode, answered time.Time) {
	t.Helper()
	select {
	case <-tn.node.Ended():
		if took := time.Since(answered); took >= drainLead/2 {
			t.Errorf("T ended %v after the confirm was answered, want within %v", took.Round(time.Millisecond), drainLead/2)
		}
	case <-time.After(handoverBound):
		t.Fatal("T did not end after its promotion")
	}
}

// From its first step of a handover, catching up, with no notice before
// it, the target's /serve answers 404 while its gate still serves, so a
// distributor takes it out before it ends and keeps what is open on it;
// once it took over, /serve stays 404 and T ends no sooner than drainLead
// after /serve left 200, though the confirm came sooner.
func TestTargetLeavesTheRotationUntilItEnds(t *testing.T) {
	t.Parallel()
	w, tn, _ := targetPair(t, func(o *Options) { o.testHold = true })
	serveOn(t, w, tn)
	h := tn.node.HealthHandler()
	tn.node.EdgeReady()
	targetServe(t, h, "before the handover", http.StatusOK)
	req := prepareAt(t, w, headOf(t, w).Seq)
	writeHold(t, tn.dir, "catching-up")
	start := time.Now() // /serve leaves 200 after this
	prepared := make(chan peerAnswer, 1)
	go func() {
		a, err := postPeer(w, tn, HandoverPath, req)
		if err != nil {
			a = peerAnswer{msg: err.Error()}
		}
		prepared <- a
	}()
	waitFor(t, handoverBound, "the prepare held at catching-up", func() bool {
		return strings.Contains(tn.logs.String(), "cluster: test hold at catching-up")
	})
	targetServe(t, h, "while it catches up", http.StatusNotFound)
	if !tn.node.InRotation() {
		t.Error("T's gate stopped serving while it catches up")
	}
	// From here until T ends, /serve never answers anything but 404.
	stop := watchServe(h, http.StatusNotFound)
	writeHold(t, tn.dir, "")
	var a peerAnswer
	select {
	case a = <-prepared:
	case <-time.After(handoverBound):
		t.Fatal("the prepare never answered")
	}
	if a.status != http.StatusOK {
		t.Fatalf("the prepare answered %d %s: %s", a.status, a.code, a.msg)
	}
	var ans HandoverAnswer
	if err := json.Unmarshal(a.body, &ans); err != nil {
		t.Fatalf("the prepare's answer %q: %v", a.body, err)
	}
	confirmed(t, mustPost(t, w, tn, HandoverConfirmPath, confirmFor(ans.Handover, req, false)))
	select {
	case <-tn.node.Ended():
		if took := time.Since(start); took < drainLead {
			t.Errorf("T ended %v after its /serve left 200, want at least %v", took.Round(time.Millisecond), drainLead)
		}
	case <-time.After(handoverBound):
		t.Fatal("T did not end after its promotion")
	}
	if other := stop(); len(other) > 0 {
		t.Errorf("T's /serve answered %v between its handover and its end, want only 404", other)
	}
}

// W's notice at its holding takes T out of rotation at once: /serve answers
// 404 while the gate still serves, and T claims no record, so the prepare
// that follows is not busy with it. With no prepare, the notice lapses
// after handoverTTL and /serve answers as before; a prepare refused after
// it ends it at once.
func TestNoticeTakesTheTargetOutOfRotationUntilItLapses(t *testing.T) {
	t.Parallel()
	clearOfMidnight(t)
	var clk offsetClock
	w, tn, _ := targetPair(t, func(o *Options) { o.Now = clk.Now })
	serveOn(t, w, tn)
	h := tn.node.HealthHandler()
	tn.node.EdgeReady()
	targetServe(t, h, "before the notice", http.StatusOK)
	noticeOK(t, w, tn)
	targetServe(t, h, "after the notice", http.StatusNotFound)
	if !tn.node.InRotation() {
		t.Error("T's gate stopped serving after the notice")
	}
	if n := recordCount(tn.node); n != 0 {
		t.Errorf("the notice left %d handover records", n)
	}
	clk.off.Add(int64(handoverTTL - time.Second))
	tn.node.pruneHandovers() // what the prune timer runs
	targetServe(t, h, "just before the notice lapses", http.StatusNotFound)
	clk.off.Add(int64(2 * time.Second))
	tn.node.pruneHandovers()
	targetServe(t, h, "once the notice lapsed", http.StatusOK)

	noticeOK(t, w, tn)
	bad := prepareAt(t, w, headOf(t, w).Seq)
	bad.Version = "dev"
	requireAnswer(t, "a prepare of an unknown version", mustPost(t, w, tn, HandoverPath, bad), http.StatusConflict, codeNotPromotable)
	targetServe(t, h, "once the prepare after the notice was refused", http.StatusOK)

	noticeOK(t, w, tn)
	prepareOK(t, w, tn, prepareAt(t, w, headOf(t, w).Seq))
	targetServe(t, h, "while the handover prepared after the notice holds", http.StatusNotFound)
}

// A target whose /serve did not answer 200 as its drain began, here with
// its serving switch off, has nothing to drain: it ends promptly after the
// confirm, and its /serve answers 503 from its first step to its end, as a
// node switched off does: also from the commit, which makes it the writer
// with its switch on, since the distributor held it out and nothing open on
// it is to be kept (a 404 there would ask a distributor to keep it).
func TestTargetOutOfRotationEndsPromptly(t *testing.T) {
	t.Parallel()
	w, tn, _ := targetPair(t, func(o *Options) { o.testHold = true })
	h := tn.node.HealthHandler()
	tn.node.EdgeReady()
	targetServe(t, h, "with its serving switch off", http.StatusServiceUnavailable)
	// From here until T ends, /serve never answers anything but 503: its
	// drain began while it served nothing, so it has nothing to keep, also
	// once the confirm switched its serving on.
	stop := watchServe(h, http.StatusServiceUnavailable)
	req := prepareAt(t, w, headOf(t, w).Seq)
	id := prepareOK(t, w, tn, req).Handover
	writeHold(t, tn.dir, "committed")
	answered := make(chan peerAnswer, 1)
	go func() {
		a, err := postPeer(w, tn, HandoverConfirmPath, confirmFor(id, req, true))
		if err != nil {
			a = peerAnswer{msg: err.Error()}
		}
		answered <- a
	}()
	waitHeld(t, tn, "committed")
	if st := mustState(t, tn); st.Writer != tn.node.Self().NodeID {
		t.Fatalf("T is held after its commit, but its state names %s", st.Writer)
	}
	targetServe(t, h, "between its commit and its end", http.StatusServiceUnavailable)
	writeHold(t, tn.dir, "")
	var a peerAnswer
	select {
	case a = <-answered:
	case <-time.After(handoverBound):
		t.Fatal("the confirm never answered")
	}
	st := confirmed(t, a)
	endsPromptly(t, tn, time.Now())
	if e, ok := st.Node(tn.node.Self().NodeID); !ok || !e.Serving {
		t.Errorf("the confirm did not switch T's serving on: %+v", e)
	}
	if other := stop(); len(other) > 0 {
		t.Errorf("T's /serve answered %v between its handover and its end, want only 503", other)
	}
}

// A node out of rotation for any other reason answers /serve 503 while it
// drains, never 404: a distributor marks it down as before, so what is
// open on a node that serves nothing is not kept on it.
func TestDrainingNodeOutOfRotationAnswers503(t *testing.T) {
	t.Parallel()
	t.Run("a target switched off", func(t *testing.T) {
		t.Parallel()
		w, tn, _ := targetPair(t, nil)
		h := tn.node.HealthHandler()
		tn.node.EdgeReady()
		noticeOK(t, w, tn)
		if !tn.node.draining.Load() {
			t.Fatal("T does not drain after the notice")
		}
		targetServe(t, h, "switched off after the notice", http.StatusServiceUnavailable)
		prepareOK(t, w, tn, prepareAt(t, w, headOf(t, w).Seq))
		targetServe(t, h, "switched off while a handover is prepared", http.StatusServiceUnavailable)
	})
	t.Run("a target whose edge does not run", func(t *testing.T) {
		t.Parallel()
		w, tn, _ := targetPair(t, nil)
		serveOn(t, w, tn)
		h := tn.node.HealthHandler()
		tn.node.edgeReady.Store(false) // as before its Caddy listens; the rig made it ready
		noticeOK(t, w, tn)
		targetServe(t, h, "after the notice before its edge runs", http.StatusServiceUnavailable)
		// The drain began while /serve answered 503: nothing on the node
		// is to be kept, so it stays 503 until that drain ends.
		tn.node.EdgeReady()
		targetServe(t, h, "after the notice once its edge runs", http.StatusServiceUnavailable)
	})
	t.Run("a writer switched off", func(t *testing.T) {
		t.Parallel()
		s := bootSwitch(t, switchOpts{})
		if err := cliServe(s.w.dir, io.Discard, []string{"off", s.w.node.Self().Name}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, time.Minute, "W out of rotation", func() bool {
			s.w.node.refreshCur()
			return !s.w.node.InRotation()
		})
		h := s.w.node.HealthHandler()
		writeHold(t, s.w.dir, "paused")
		ch := s.start(t, SwitchOptions{Force: true})
		s.held(t, ch, "paused")
		isHealth(t, "W's /serve switched off during the hold", healthAsk(h, http.MethodGet, "/serve"), http.StatusServiceUnavailable, healthNotInRotation)
		writeHold(t, s.w.dir, "")
		s.done(t, ch)
		isHealth(t, "W's /serve switched off after done", healthAsk(h, http.MethodGet, "/serve"), http.StatusServiceUnavailable, healthNotInRotation)
	})
}

// A follower that took over, and stores a newer state that names another
// writer before it ends (that writer promoted again, a resume), took over
// no longer: its drain lifts and /serve answers as before, without a
// restart, and the role check keeps it a follower.
func TestTakeoverUndoneByANewerStateLiftsTheDrain(t *testing.T) {
	t.Parallel()
	w, f := promotedFollower(t, true, time.Now().Add(-time.Second))
	h := f.HealthHandler()
	targetServe(t, h, "before the promotion", http.StatusOK)
	promoted := promoteByCommand(t, f.dir, f.Self().NodeID)
	f.refreshCur()
	targetServe(t, h, "once it read the promotion", http.StatusNotFound)
	back := promoteByCommand(t, f.dir, w.node.Self().NodeID)
	if back.Epoch != promoted.Epoch+1 || back.Writer != w.node.Self().NodeID {
		t.Fatalf("the second promotion stored epoch %d naming %s", back.Epoch, back.Writer)
	}
	f.refreshCur()
	if f.draining.Load() {
		t.Error("the follower still drains once a newer state names another writer")
	}
	targetServe(t, h, "once a newer state names another writer", http.StatusOK)
	f.checkRole()
	select {
	case err := <-f.Ended():
		t.Fatalf("the follower ended though the newest state names another writer: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	targetServe(t, h, "after the role check", http.StatusOK)
}

// A target in rotation whose notice came at least drainLead before the
// confirm has drained by then: its drain ran beside the writer's, so it
// ends promptly after the confirm.
func TestTargetNoticedDrainLeadBeforeEndsPromptly(t *testing.T) {
	t.Parallel()
	clearOfMidnight(t)
	var clk offsetClock
	w, tn, _ := targetPair(t, func(o *Options) { o.Now = clk.Now })
	serveOn(t, w, tn)
	h := tn.node.HealthHandler()
	tn.node.EdgeReady()
	targetServe(t, h, "before the notice", http.StatusOK)
	noticeOK(t, w, tn)
	clk.off.Add(int64(drainLead)) // the writer's drain, by T's clock
	req := prepareAt(t, w, headOf(t, w).Seq)
	id := prepareOK(t, w, tn, req).Handover
	confirmed(t, mustPost(t, w, tn, HandoverConfirmPath, confirmFor(id, req, false)))
	endsPromptly(t, tn, time.Now())
}

// promotedFollower opens a writer and a follower of it, neither started,
// the follower's edge running and its copy current, with its serving
// switch as serving and its last contact with the writer at contact.
func promotedFollower(t *testing.T, serving bool, contact time.Time) (w *testNode, f *Node) {
	t.Helper()
	w = openWriter(t, "node-w", Options{Version: "1.2.3"})
	f = openFollower(t, w, "node-f", serving, Options{Version: "1.2.3"})
	p := currentProgress(time.Now())
	p.Contact = contact
	f.progress = (&fakeProgress{p: p}).get
	f.EdgeReady()
	return w, f
}

// promoteByCommand promotes the member id in the folder dir as sitebin
// cluster promote does from its own process: the state file names id the
// writer of the next epoch. The node in dir reads it as its poll loop does
// after a round (refreshCur).
func promoteByCommand(t *testing.T, dir, id string) State {
	t.Helper()
	st, err := NewStateStore(dir).Promote(id, PromoteOptions{Kind: KindPromote, Checked: checkedOf(t, dir)})
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// A follower in rotation that a promotion names the writer drains like a
// switchover's target: its /serve answers 404 from the moment it reads the
// promoted state, while its gate still serves, and it ends no sooner than
// drainLead after that.
func TestPromotedFollowerDrainsBeforeItEnds(t *testing.T) {
	t.Parallel()
	_, f := promotedFollower(t, true, time.Now().Add(-time.Second))
	h := f.HealthHandler()
	targetServe(t, h, "before the promotion", http.StatusOK)
	start := time.Now() // /serve leaves 200 after this
	st := promoteByCommand(t, f.dir, f.Self().NodeID)
	f.refreshCur()
	targetServe(t, h, "once it read the promotion", http.StatusNotFound)
	if !f.InRotation() {
		t.Error("the promoted follower's gate stopped serving")
	}
	stop := watchServe(h, http.StatusNotFound)
	f.checkRole() // what the poll loop runs after its round
	select {
	case err := <-f.Ended():
		if took := time.Since(start); took < drainLead {
			t.Errorf("the promoted follower ended %v after its /serve left 200, want at least %v", took.Round(time.Millisecond), drainLead)
		}
		if !errors.Is(err, ErrRoleChanged) || !strings.Contains(err.Error(), fmt.Sprintf("(epoch %d)", st.Epoch)) {
			t.Errorf("Ended = %v", err)
		}
	case <-time.After(handoverBound):
		t.Fatal("the promoted follower did not end")
	}
	if other := stop(); len(other) > 0 {
		t.Errorf("the promoted follower's /serve answered %v between its promotion and its end, want only 404", other)
	}
}

// A promoted follower whose /serve did not answer 200 as it read the
// promotion has nothing to drain, and ends promptly: its serving switch
// off, or its copy stale, though the writer's rules would put a stale one
// in rotation at once.
func TestPromotedFollowerOutOfRotationEndsPromptly(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		serving bool
		silent  time.Duration // since the last contact with the writer
	}{
		{"switched off", false, time.Second},
		{"stale", true, DefaultStaleAfter + time.Minute},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			_, f := promotedFollower(t, c.serving, time.Now().Add(-c.silent))
			targetServe(t, f.HealthHandler(), "before the promotion", http.StatusServiceUnavailable)
			promoteByCommand(t, f.dir, f.Self().NodeID)
			learned := time.Now()
			f.refreshCur()
			f.checkRole()
			select {
			case <-f.Ended():
				if took := time.Since(learned); took >= drainLead/2 {
					t.Errorf("the promoted follower ended %v after it read the promotion, want within %v", took.Round(time.Millisecond), drainLead/2)
				}
			case <-time.After(handoverBound):
				t.Fatal("the promoted follower did not end")
			}
		})
	}
}

// A writer in rotation that a promotion of another node demotes still
// ends at once: a writer drains only for its own switchover.
func TestDemotedWriterEndsPromptly(t *testing.T) {
	t.Parallel()
	w, f := promotedFollower(t, true, time.Now().Add(-time.Second))
	w.node.EdgeReady()
	isHealth(t, "W's /serve before the demotion", healthAsk(w.node.HealthHandler(), http.MethodGet, "/serve"), http.StatusOK, healthInRotation)
	promoteByCommand(t, w.dir, f.Self().NodeID)
	learned := time.Now()
	w.node.refreshCur()
	w.node.checkRole()
	select {
	case err := <-w.node.Ended():
		if took := time.Since(learned); took >= drainLead/2 {
			t.Errorf("the demoted writer ended %v after it read the promotion, want within %v", took.Round(time.Millisecond), drainLead/2)
		}
		if !errors.Is(err, ErrRoleChanged) {
			t.Errorf("Ended = %v", err)
		}
	case <-time.After(handoverBound):
		t.Fatal("the demoted writer did not end")
	}
}

// A target that drains for a switchover reports itself out of rotation, as
// its /serve answers, though its gate still serves: the writer's check for
// a node left in rotation does not count it.
func TestDrainingTargetReportsItselfOutOfRotation(t *testing.T) {
	t.Parallel()
	w, tn, _ := targetPair(t, nil)
	serveOn(t, w, tn)
	tn.node.EdgeReady()
	self := tn.node.Self().NodeID
	reported := func() *Currency {
		t.Helper()
		pollOnce(t, tn.node)
		p, ok := heardOf(w.node, self)
		if !ok || p.Currency == nil {
			t.Fatal("W holds no report of T")
		}
		return p.Currency
	}
	if c := reported(); !c.InRotation {
		t.Fatalf("T reports itself out of rotation before the notice: %+v", c)
	}
	noticeOK(t, w, tn)
	c := reported()
	if c.InRotation || !slices.Contains(c.Reasons, switchoverOut) {
		t.Errorf("T's report while it drains: in rotation %v, reasons %q", c.InRotation, c.Reasons)
	}
	if !tn.node.InRotation() {
		t.Error("T's gate stopped serving while it drains")
	}
	reports := map[string]PeerStatus{self: {NodeID: self, Currency: c}}
	if !NoRotationLeft(mustState(t, w), w.node.Currency(), reports, w.node.Self().NodeID) {
		t.Error("the check for a node left in rotation counts the draining target")
	}
}

// The target's drain ends with its handover: a prepare refused after it
// began to catch up, a prepared handover that expired unconfirmed, and a
// refused confirm each give /serve back its answer from before, and the
// serving switch in the state never changes.
func TestTargetDrainEndsWithTheHandover(t *testing.T) {
	t.Parallel()
	clearOfMidnight(t)
	var clk offsetClock
	var deadline atomic.Int64
	w, tn, _ := targetPair(t, func(o *Options) {
		o.Now = clk.Now
		o.handoverMax = func() time.Duration { return time.Duration(deadline.Load()) }
	})
	serveOn(t, w, tn)
	h := tn.node.HealthHandler()
	tn.node.EdgeReady()
	self := tn.node.Self().NodeID
	serving := func() bool {
		e, ok := mustState(t, tn).Node(self)
		return ok && e.Serving
	}
	wasServing := serving()
	targetServe(t, h, "before any handover", http.StatusOK)

	deadline.Store(int64(time.Second))
	a := mustPost(t, w, tn, HandoverPath, prepareAt(t, w, headOf(t, w).Seq+5))
	requireAnswer(t, "a prepare past the journal's head", a, http.StatusGatewayTimeout, codeTimeout)
	deadline.Store(0)
	targetServe(t, h, "after a prepare that timed out", http.StatusOK)

	prepareOK(t, w, tn, prepareAt(t, w, headOf(t, w).Seq))
	targetServe(t, h, "while a handover is prepared", http.StatusNotFound)
	if !tn.node.InRotation() {
		t.Error("T's gate stopped serving while a handover is prepared")
	}
	clk.off.Add(int64(handoverTTL + time.Second))
	tn.node.pruneHandovers() // what the prune timer runs
	targetServe(t, h, "once the prepared handover expired", http.StatusOK)

	req := prepareAt(t, w, headOf(t, w).Seq)
	id := prepareOK(t, w, tn, req).Handover
	targetServe(t, h, "while the next handover is prepared", http.StatusNotFound)
	c := confirmFor(id, req, false)
	c.Seq++
	requireAnswer(t, "a confirm at another position", mustPost(t, w, tn, HandoverConfirmPath, c), http.StatusConflict, codeMoved)
	targetServe(t, h, "once its confirm was refused", http.StatusOK)

	if serving() != wasServing {
		t.Errorf("T's serving switch changed from %v", wasServing)
	}
	select {
	case err := <-tn.node.Ended():
		t.Fatalf("T ended: %v", err)
	default:
	}
}

// A confirm sent again after T committed, and one sent to T started again
// as the writer of E + 1 (which holds no record), both answer 200 with the
// committed state.
func TestConfirmResentAfterCommitAnswersTheState(t *testing.T) {
	t.Parallel()
	w, tn, _ := targetPair(t, nil)
	req := prepareAt(t, w, headOf(t, w).Seq)
	id := prepareOK(t, w, tn, req).Handover
	c := confirmFor(id, req, false)
	first := confirmed(t, mustPost(t, w, tn, HandoverConfirmPath, c))
	if again := confirmed(t, mustPost(t, w, tn, HandoverConfirmPath, c)); stateJSON(t, again) != stateJSON(t, first) {
		t.Errorf("the resent confirm's state:\n%s\nwant\n%s", stateJSON(t, again), stateJSON(t, first))
	}
	tn.stop()
	// W's client may still hold a kept-alive connection to the stopped T;
	// a POST sent on it ends in EOF and is never sent again.
	w.node.Client().CloseIdleConnections()
	t2 := bootNode(t, tn.dir, tn.addr, tn.opts)
	if t2.node.Follower() {
		t.Fatal("T started again as a follower")
	}
	if n := recordCount(t2.node); n != 0 {
		t.Fatalf("the restarted T holds %d records", n)
	}
	if after := confirmed(t, mustPost(t, w, t2, HandoverConfirmPath, c)); stateJSON(t, after) != stateJSON(t, first) {
		t.Errorf("the restarted T's state:\n%s\nwant\n%s", stateJSON(t, after), stateJSON(t, first))
	}
}

// requireSuperseded requires a confirm's 409 SUPERSEDED that carries
// want, the target's state, whole.
func requireSuperseded(t *testing.T, what string, a peerAnswer, want State) {
	t.Helper()
	requireAnswer(t, what, a, http.StatusConflict, codeSuperseded)
	var ans SupersededAnswer
	if err := json.Unmarshal(a.body, &ans); err != nil {
		t.Fatalf("%s: the answer %q: %v", what, a.body, err)
	}
	if got := stateJSON(t, ans.State); got != stateJSON(t, want) {
		t.Errorf("%s carries the state\n%s\nwant\n%s", what, got, stateJSON(t, want))
	}
}

// A confirm whose epoch T's state has moved past is answered with that
// state (409 SUPERSEDED), never with the refusal that says nothing was
// committed: after T committed E + 1 and moved on to E + 2 (a restore),
// and after T adopted a newer epoch while the handover was prepared, or
// between the confirm's checks and its promotion. In the last case the
// promotion is refused under the node lock: T never takes E + 2 "from
// (E, N)" over the state it adopted.
func TestConfirmPastTheEpochAnswersTheState(t *testing.T) {
	t.Parallel()
	t.Run("committed then moved on", func(t *testing.T) {
		t.Parallel()
		w, tn, _ := targetPair(t, nil)
		req := prepareAt(t, w, headOf(t, w).Seq)
		id := prepareOK(t, w, tn, req).Handover
		c := confirmFor(id, req, false)
		if st := confirmed(t, mustPost(t, w, tn, HandoverConfirmPath, c)); st.Epoch != req.Epoch+1 {
			t.Fatalf("T committed epoch %d, want %d", st.Epoch, req.Epoch+1)
		}
		tn.stop()
		w.node.Client().CloseIdleConnections() // as above: no connection to the stopped T
		if err := store.WriteClusterRestored(tn.dir, time.Now()); err != nil {
			t.Fatal(err)
		}
		t2 := bootNode(t, tn.dir, tn.addr, tn.opts)
		st := mustState(t, t2)
		if t2.node.Follower() || st.Epoch != req.Epoch+2 || st.Writer != t2.node.Self().NodeID {
			t.Fatalf("T started again at epoch %d naming %s (follower %v), want the writer of %d", st.Epoch, st.Writer, t2.node.Follower(), req.Epoch+2)
		}
		requireSuperseded(t, "the confirm resent to T at E + 2", mustPost(t, w, t2, HandoverConfirmPath, c), st)
	})
	t.Run("a newer epoch adopted while prepared", func(t *testing.T) {
		t.Parallel()
		w, tn, _ := targetPair(t, nil)
		req := prepareAt(t, w, headOf(t, w).Seq)
		id := prepareOK(t, w, tn, req).Handover
		newer, err := NewStateStore(tn.dir).BumpEpoch(w.node.Self().NodeID, KindRestore, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		requireSuperseded(t, "the confirm", mustPost(t, w, tn, HandoverConfirmPath, confirmFor(id, req, false)), newer)
		if p, ok := phaseOf(tn.node, id); !ok || p != phaseExpired {
			t.Errorf("the record: %q %v, want an expired tombstone", p, ok)
		}
		if st := mustState(t, tn); stateJSON(t, st) != stateJSON(t, newer) {
			t.Errorf("T's state changed:\n%s\nwant\n%s", stateJSON(t, st), stateJSON(t, newer))
		}
	})
	t.Run("a newer epoch adopted before the promotion", func(t *testing.T) {
		t.Parallel()
		var dir, writer atomic.Pointer[string]
		var newer atomic.Pointer[State]
		w, tn, _ := targetPair(t, func(o *Options) {
			o.promote = func(real func() (State, error)) (State, error) {
				st, err := NewStateStore(*dir.Load()).BumpEpoch(*writer.Load(), KindRestore, time.Now())
				if err != nil {
					return State{}, err
				}
				newer.Store(&st)
				return real()
			}
		})
		dir.Store(&tn.dir)
		wid := w.node.Self().NodeID
		writer.Store(&wid)
		req := prepareAt(t, w, headOf(t, w).Seq)
		id := prepareOK(t, w, tn, req).Handover
		a := mustPost(t, w, tn, HandoverConfirmPath, confirmFor(id, req, false))
		if newer.Load() == nil {
			t.Fatalf("the promote hook never ran: %d %s %s", a.status, a.code, a.msg)
		}
		requireSuperseded(t, "the confirm", a, *newer.Load())
		if st := mustState(t, tn); stateJSON(t, st) != stateJSON(t, *newer.Load()) {
			t.Errorf("T's state is\n%s\nwant the adopted one\n%s", stateJSON(t, st), stateJSON(t, *newer.Load()))
		}
		if ok, err := fileExists(abs(tn.dir, PromotedFile)); err != nil || ok {
			t.Errorf("T wrote its promotion marker (%v)", err)
		}
		if p, ok := phaseOf(tn.node, id); !ok || p != phaseExpired {
			t.Errorf("the record: %q %v, want an expired tombstone", p, ok)
		}
	})
}

// The confirm claims the record before its checks: held before its
// promotion past the record's expiry, the claim is never expired (nor
// pruned, nor taken by a new prepare), and the confirm commits.
func TestConfirmClaimBeatsExpiry(t *testing.T) {
	t.Parallel()
	clearOfMidnight(t)
	var clk offsetClock
	claimed, hold := make(chan struct{}, 1), make(chan struct{})
	release := sync.OnceFunc(func() { close(hold) })
	w, tn, _ := targetPair(t, func(o *Options) {
		o.Now = clk.Now
		o.promote = func(real func() (State, error)) (State, error) { claimed <- struct{}{}; <-hold; return real() }
	})
	t.Cleanup(release) // before the nodes stop: a held confirm keeps T's listener open
	req := prepareAt(t, w, headOf(t, w).Seq)
	id := prepareOK(t, w, tn, req).Handover
	answered := make(chan peerAnswer, 1)
	go func() {
		a, err := postPeer(w, tn, HandoverConfirmPath, confirmFor(id, req, false))
		if err != nil {
			a = peerAnswer{msg: err.Error()}
		}
		answered <- a
	}()
	select {
	case <-claimed:
	case <-time.After(handoverBound):
		t.Fatal("the confirm never reached its promotion")
	}
	clk.off.Add(int64(handoverTTL + time.Second))
	tn.node.pruneHandovers() // what the prune timer runs
	if p, ok := phaseOf(tn.node, id); !ok || p != phaseClaimed {
		t.Fatalf("the claimed record past its expiry: %q %v", p, ok)
	}
	requireAnswer(t, "a prepare during the claim", mustPost(t, w, tn, HandoverPath, prepareAt(t, w, req.Seq)), http.StatusConflict, codeHandoverBusy)
	release()
	var a peerAnswer
	select {
	case a = <-answered:
	case <-time.After(handoverBound):
		t.Fatal("the confirm never answered")
	}
	if st := confirmed(t, a); st.Epoch != req.Epoch+1 || st.Writer != tn.node.Self().NodeID {
		t.Fatalf("the committed state: epoch %d, writer %s", st.Epoch, st.Writer)
	}
	if p, ok := phaseOf(tn.node, id); !ok || p != phaseCommitted {
		t.Errorf("T's record: %q %v, want committed", p, ok)
	}
}

// Two confirms at once: one claims and commits, the other waits for that
// claim's outcome (it is seen waiting while the claim is held, so it cannot
// have been answered by the resend path after the commit); both answer 200
// with the one committed state.
func TestConcurrentConfirmsAnswerOneOutcome(t *testing.T) {
	t.Parallel()
	var promotes atomic.Int32
	claimed, waiting, hold := make(chan struct{}, 2), make(chan struct{}, 2), make(chan struct{})
	release := sync.OnceFunc(func() { close(hold) })
	w, tn, _ := targetPair(t, func(o *Options) {
		o.promote = func(real func() (State, error)) (State, error) {
			promotes.Add(1)
			claimed <- struct{}{}
			<-hold
			return real()
		}
		o.confirmWaits = func() { waiting <- struct{}{} }
	})
	t.Cleanup(release) // before the nodes stop: a held confirm keeps T's listener open
	req := prepareAt(t, w, headOf(t, w).Seq)
	id := prepareOK(t, w, tn, req).Handover
	c := confirmFor(id, req, false)
	answers := make(chan peerAnswer, 2)
	start := make(chan struct{})
	for range 2 {
		go func() {
			<-start
			a, err := postPeer(w, tn, HandoverConfirmPath, c)
			if err != nil {
				a = peerAnswer{msg: err.Error()}
			}
			answers <- a
		}()
	}
	close(start)
	select {
	case <-claimed:
	case <-time.After(handoverBound):
		t.Fatal("no confirm reached its promotion")
	}
	select {
	case <-waiting:
	case a := <-answers:
		t.Fatalf("a confirm answered while the claim held: %d %s %s", a.status, a.code, a.msg)
	case <-claimed:
		t.Fatal("both confirms claimed the record")
	case <-time.After(handoverBound):
		t.Fatal("the second confirm never waited for the first one's claim")
	}
	select {
	case a := <-answers:
		t.Fatalf("a confirm answered while the claim held: %d %s %s", a.status, a.code, a.msg)
	case <-claimed:
		t.Fatal("both confirms claimed the record")
	case <-time.After(time.Second):
	}
	release()
	var states []string
	for range 2 {
		select {
		case a := <-answers:
			states = append(states, stateJSON(t, confirmed(t, a)))
		case <-time.After(handoverBound):
			t.Fatal("a confirm never answered")
		}
	}
	if states[0] != states[1] {
		t.Errorf("two outcomes:\n%s\n%s", states[0], states[1])
	}
	st := mustState(t, tn)
	if n := promotes.Load(); n != 1 || st.Epoch != req.Epoch+1 || len(st.History) != len(req.State.History)+1 {
		t.Errorf("%d promotions; T at epoch %d with history %+v", n, st.Epoch, st.History)
	}
}

// Each refusal of the confirm answers its code, leaves T's state as it was,
// and turns the handover's record into an expired tombstone.
func TestConfirmRefuses(t *testing.T) {
	t.Parallel()
	clearOfMidnight(t)
	var clk offsetClock
	w, tn, root := targetPair(t, func(o *Options) { o.Now = clk.Now })
	prepare := func(t *testing.T) (string, HandoverRequest) {
		t.Helper()
		req := prepareAt(t, w, headOf(t, w).Seq)
		return prepareOK(t, w, tn, req).Handover, req
	}
	refused := func(t *testing.T, from *testNode, c ConfirmRequest, id string, status int, code string) {
		t.Helper()
		before := stateJSON(t, mustState(t, tn))
		requireAnswer(t, "the confirm", mustPost(t, from, tn, HandoverConfirmPath, c), status, code)
		if after := stateJSON(t, mustState(t, tn)); after != before {
			t.Errorf("T's state changed:\n%s\nwant\n%s", after, before)
		}
		if p, ok := phaseOf(tn.node, id); !ok || p != phaseExpired {
			t.Errorf("the record: %q %v, want an expired tombstone", p, ok)
		}
	}

	var pending string // the record the wrong id left prepared
	var pendingReq HandoverRequest
	t.Run("a wrong id", func(t *testing.T) {
		id, req := prepare(t)
		pending, pendingReq = id, req
		wrong := ids.New()
		before := stateJSON(t, mustState(t, tn))
		requireAnswer(t, "the confirm", mustPost(t, w, tn, HandoverConfirmPath, confirmFor(wrong, req, false)),
			http.StatusConflict, codeHandoverExpired)
		if _, ok := phaseOf(tn.node, wrong); ok {
			t.Error("a record was made for the wrong id")
		}
		if p, ok := phaseOf(tn.node, id); !ok || p != phasePrepared {
			t.Errorf("the prepared record: %q %v", p, ok)
		}
		if after := stateJSON(t, mustState(t, tn)); after != before {
			t.Errorf("T's state changed")
		}
	})
	t.Run("an expired one", func(t *testing.T) {
		clk.off.Add(int64(handoverTTL + time.Second))
		refused(t, w, confirmFor(pending, pendingReq, false), pending, http.StatusConflict, codeHandoverExpired)
	})
	t.Run("a caller other than the writer", func(t *testing.T) {
		id, req := prepare(t)
		refused(t, tn, confirmFor(id, req, false), id, http.StatusConflict, codeWrongEpoch)
	})
	t.Run("another position than the prepared one", func(t *testing.T) {
		id, req := prepare(t)
		c := confirmFor(id, req, false)
		c.Seq++
		refused(t, w, c, id, http.StatusConflict, codeMoved)
	})
	t.Run("an applied position that moved", func(t *testing.T) {
		id, req := prepare(t)
		if err := root.Store.SaveFile(root.Sites["plain"], "moved.txt", strings.NewReader("after the prepare")); err != nil {
			t.Fatal(err)
		}
		head := headOf(t, w)
		waitFor(t, time.Minute, "T past the prepared position", func() bool {
			p := tn.node.Replica().Progress()
			return p.Applied.Seq >= head.Seq && len(p.Pending) == 0
		})
		refused(t, w, confirmFor(id, req, false), id, http.StatusConflict, codeMoved)
	})
	t.Run("a revision other than the prepare's", func(t *testing.T) {
		id, req := prepare(t)
		if err := cliServe(w.dir, io.Discard, []string{"on", tn.node.Self().Name}); err != nil {
			t.Fatal(err)
		}
		pollOnce(t, tn.node)
		if st := mustState(t, tn); st.Revision == req.State.Revision {
			t.Fatal("T did not adopt W's next revision")
		}
		refused(t, w, confirmFor(id, req, false), id, http.StatusConflict, codeMoved)
	})
	if st := mustState(t, tn); st.Writer != w.node.Self().NodeID {
		t.Errorf("T's state names %s as writer after the refusals", st.Writer)
	}
}

// errInjected is the failure the promote hook stands in for the disk with.
var errInjected = errors.New("injected for the test")

// A promotion that fails (the promote hook stands for the disk) always ends
// the handover. A confirm is never refused as if nothing was committed
// while that cannot be told, the record never stays claimed (prepares are
// not busy with it), and a state that was written after all is taken into
// memory, so the node ends at once.
func TestConfirmWhenThePromotionFails(t *testing.T) {
	t.Parallel()
	// ended requires a 500 for the confirm, an expired tombstone, T at E
	// on disk; a resend then answers 409 HANDOVER_EXPIRED (the state reads:
	// nothing was committed) and a new prepare is not busy.
	ended := func(t *testing.T, w, tn *testNode, id string, req HandoverRequest, a peerAnswer, says string) {
		t.Helper()
		requireAnswer(t, "the confirm", a, http.StatusInternalServerError, codeInternal)
		if !strings.Contains(a.msg, says) {
			t.Errorf("the confirm says %q, want %q", a.msg, says)
		}
		if p, ok := phaseOf(tn.node, id); !ok || p != phaseExpired {
			t.Errorf("the record: %q %v, want an expired tombstone", p, ok)
		}
		if st := mustState(t, tn); st.Epoch != req.Epoch || st.Writer != w.node.Self().NodeID {
			t.Fatalf("T's state: epoch %d, writer %s", st.Epoch, st.Writer)
		}
		requireAnswer(t, "a resent confirm", mustPost(t, w, tn, HandoverConfirmPath, confirmFor(id, req, false)),
			http.StatusConflict, codeHandoverExpired)
		prepareOK(t, w, tn, prepareAt(t, w, headOf(t, w).Seq))
	}
	t.Run("nothing written", func(t *testing.T) {
		t.Parallel()
		w, tn, _ := targetPair(t, func(o *Options) {
			o.promote = func(func() (State, error)) (State, error) { return State{}, errInjected }
		})
		req := prepareAt(t, w, headOf(t, w).Seq)
		id := prepareOK(t, w, tn, req).Handover
		a := mustPost(t, w, tn, HandoverConfirmPath, confirmFor(id, req, false))
		ended(t, w, tn, id, req, a, "the handover ended")
	})
	t.Run("the state unreadable after it", func(t *testing.T) {
		t.Parallel()
		var dir atomic.Pointer[string]
		w, tn, _ := targetPair(t, func(o *Options) {
			o.promote = func(func() (State, error)) (State, error) {
				if err := os.WriteFile(abs(*dir.Load(), StateFile), []byte(`{"format":`), 0o600); err != nil {
					return State{}, err
				}
				return State{}, errInjected
			}
		})
		dir.Store(&tn.dir)
		req := prepareAt(t, w, headOf(t, w).Seq)
		id := prepareOK(t, w, tn, req).Handover
		saved, err := os.ReadFile(abs(tn.dir, StateFile))
		if err != nil {
			t.Fatal(err)
		}
		a := mustPost(t, w, tn, HandoverConfirmPath, confirmFor(id, req, false))
		// While the state cannot be read, a resend learns nothing either
		// way: 503, never the 409 that would say nothing was committed (the
		// peer gate answers the same; the route is asked directly here).
		self, ok := mustState(t, w).Node(w.node.Self().NodeID)
		if !ok {
			t.Fatal("W is not in its own state")
		}
		body, err := json.Marshal(confirmFor(id, req, false))
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodPost, HandoverConfirmPath, bytes.NewReader(body))
		r = r.WithContext(context.WithValue(r.Context(), peerKey{}, self))
		rec := httptest.NewRecorder()
		tn.node.serveHandoverConfirm(rec, r)
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "STATE_UNAVAILABLE") {
			t.Errorf("a confirm while the state cannot be read: %d %s", rec.Code, rec.Body.String())
		}
		if err := os.WriteFile(abs(tn.dir, StateFile), saved, 0o600); err != nil {
			t.Fatal(err)
		}
		ended(t, w, tn, id, req, a, "cannot tell whether it did")
	})
	t.Run("written then failed", func(t *testing.T) { // no comma: mklink /J on Windows
		t.Parallel()
		var target atomic.Pointer[Node]
		w, tn, _ := targetPair(t, func(o *Options) {
			o.promote = func(real func() (State, error)) (State, error) {
				n := target.Load()
				old := n.cur.Load()
				if _, err := real(); err != nil {
					return State{}, err
				}
				n.cur.Store(old) // the rename landed; memory never heard of it
				return State{}, errInjected
			}
		})
		target.Store(tn.node)
		req := prepareAt(t, w, headOf(t, w).Seq)
		id := prepareOK(t, w, tn, req).Handover
		st := confirmed(t, mustPost(t, w, tn, HandoverConfirmPath, confirmFor(id, req, false)))
		if st.Epoch != req.Epoch+1 || st.Writer != tn.node.Self().NodeID {
			t.Fatalf("the committed state: epoch %d, writer %s", st.Epoch, st.Writer)
		}
		if p, ok := phaseOf(tn.node, id); !ok || p != phaseCommitted {
			t.Errorf("the record: %q %v, want committed", p, ok)
		}
		if cur := tn.node.cur.Load(); cur == nil || cur.Epoch != st.Epoch {
			t.Errorf("T's state in memory after the commit: %+v, want epoch %d", cur, st.Epoch)
		}
		select {
		case err := <-tn.node.Ended():
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("(epoch %d)", st.Epoch)) {
				t.Errorf("Ended = %v", err)
			}
		case <-time.After(handoverBound):
			t.Fatal("T did not end after the commit (its next poll round is an hour away)")
		}
	})
}

// A promotion whose end is unknown: it renamed E+1 into
// place, then failed (its directory sync, say), and its re-read could not
// read the state either, so its claim ended as an unknown tombstone and its
// confirm answered 500. A confirm that read the state at E before that
// promotion (a resend held between its first read and the record) or that
// waited on the claim must never answer 409 HANDOVER_EXPIRED from what it
// read before: W would thaw while T's disk names T the writer. It answers
// from a read of its own: the commit once the state reads again, 503 while
// it cannot.
func TestConfirmMeetingAnUnknownEndReadsAgain(t *testing.T) {
	t.Parallel()
	// unknownPair is a pair whose claimed confirm signals claimed, waits for
	// ready, commits E+1, then breaks T's state file, puts the old state
	// back into memory and fails. good answers the committed file's bytes.
	unknownPair := func(t *testing.T, ready <-chan struct{}, tune func(*Options)) (w, tn *testNode, claimed <-chan struct{}, good func() []byte) {
		t.Helper()
		var target atomic.Pointer[testNode]
		var saved atomic.Pointer[[]byte]
		cl := make(chan struct{}, 1)
		w, tn, _ = targetPair(t, func(o *Options) {
			tune(o)
			o.promote = func(real func() (State, error)) (State, error) {
				cl <- struct{}{}
				select {
				case <-ready:
				case <-time.After(handoverBound):
					return State{}, errors.New("the other confirm never got in place")
				}
				tn := target.Load()
				old := tn.node.cur.Load()
				if _, err := real(); err != nil {
					return State{}, err
				}
				b, err := os.ReadFile(abs(tn.dir, StateFile))
				if err != nil {
					return State{}, err
				}
				saved.Store(&b)
				if err := os.WriteFile(abs(tn.dir, StateFile), []byte(`{"format":`), 0o600); err != nil {
					return State{}, err
				}
				tn.node.cur.Store(old) // the rename landed; memory never heard of it
				tn.node.handoverMu.Lock()
				tn.node.tookOver = false // nor of the drain its learning raised
				tn.node.handoverMu.Unlock()
				return State{}, errInjected
			}
		})
		target.Store(tn)
		return w, tn, cl, func() []byte { return *saved.Load() }
	}
	send := func(w, tn *testNode, c ConfirmRequest) <-chan peerAnswer {
		ch := make(chan peerAnswer, 1)
		go func() {
			a, err := postPeer(w, tn, HandoverConfirmPath, c)
			if err != nil {
				a = peerAnswer{msg: err.Error()}
			}
			ch <- a
		}()
		return ch
	}
	answerOf := func(t *testing.T, what string, ch <-chan peerAnswer) peerAnswer {
		t.Helper()
		select {
		case a := <-ch:
			return a
		case <-time.After(handoverBound):
			t.Fatalf("%s never answered", what)
			return peerAnswer{}
		}
	}
	awaitClaim := func(t *testing.T, claimed <-chan struct{}) {
		t.Helper()
		select {
		case <-claimed:
		case <-time.After(handoverBound):
			t.Fatal("the confirm never reached its promotion")
		}
	}
	// unknownEnd requires the claimed confirm's 500 and its tombstone,
	// expired and marked unknown.
	unknownEnd := func(t *testing.T, tn *testNode, id string, a peerAnswer) {
		t.Helper()
		requireAnswer(t, "the claimed confirm", a, http.StatusInternalServerError, codeInternal)
		if !strings.Contains(a.msg, "cannot tell whether it did") {
			t.Errorf("the claimed confirm says %q", a.msg)
		}
		tn.node.handoverMu.Lock()
		rec := tn.node.handovers[id]
		ok := rec != nil && rec.phase == phaseExpired && rec.out.unknown
		tn.node.handoverMu.Unlock()
		if !ok {
			t.Fatal("the claim did not end as an expired tombstone marked unknown")
		}
	}
	writeGood := func(t *testing.T, tn *testNode, good func() []byte) {
		t.Helper()
		if err := os.WriteFile(abs(tn.dir, StateFile), good(), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// committedAndEnded requires the E+1 state naming T in a, and T ending
	// with it: its poll loop waits an hour, so only the role check after
	// the answer can end it.
	committedAndEnded := func(t *testing.T, tn *testNode, req HandoverRequest, what string, a peerAnswer) {
		t.Helper()
		if a.status != http.StatusOK {
			t.Fatalf("%s answered %d %s (%s), want 200 with the commit", what, a.status, a.code, a.msg)
		}
		st := confirmed(t, a)
		if st.Epoch != req.Epoch+1 || st.Writer != tn.node.Self().NodeID {
			t.Fatalf("%s answered epoch %d, writer %s", what, st.Epoch, st.Writer)
		}
		select {
		case err := <-tn.node.Ended():
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("(epoch %d)", st.Epoch)) {
				t.Errorf("Ended = %v", err)
			}
		case <-time.After(handoverBound):
			t.Fatal("T did not end after the commit was answered (its next poll round is an hour away)")
		}
	}
	// resend runs the window: the claimed confirm C waits in its promotion
	// until the resend R has read the state (E) in step 1 and is held
	// before step 2; C then commits and ends unknown. R is still held.
	resend := func(t *testing.T) (w, tn *testNode, req HandoverRequest, c ConfirmRequest, r <-chan peerAnswer, release func(), good func() []byte) {
		t.Helper()
		var reads atomic.Int32
		read, hold := make(chan struct{}, 1), make(chan struct{})
		release = sync.OnceFunc(func() { close(hold) })
		var claimed <-chan struct{}
		w, tn, claimed, good = unknownPair(t, read, func(o *Options) {
			o.confirmRead = func() {
				if reads.Add(1) == 2 { // R; the first is C
					read <- struct{}{}
					<-hold
				}
			}
		})
		t.Cleanup(release) // before the nodes stop: a held confirm keeps T's listener open
		req = prepareAt(t, w, headOf(t, w).Seq)
		id := prepareOK(t, w, tn, req).Handover
		c = confirmFor(id, req, false)
		cAns := send(w, tn, c)
		awaitClaim(t, claimed)
		r = send(w, tn, c)
		unknownEnd(t, tn, id, answerOf(t, "the claimed confirm", cAns))
		select {
		case a := <-r:
			t.Fatalf("the held resend answered: %d %s (%s)", a.status, a.code, a.msg)
		default:
		}
		return w, tn, req, c, r, release, good
	}
	t.Run("a resend that read before it then a readable state", func(t *testing.T) {
		t.Parallel()
		_, tn, req, _, r, release, good := resend(t)
		writeGood(t, tn, good)
		release()
		committedAndEnded(t, tn, req, "the resend", answerOf(t, "the resend", r))
	})
	t.Run("a resend that read before it then a state still unreadable", func(t *testing.T) {
		t.Parallel()
		w, tn, req, c, r, release, good := resend(t)
		release()
		requireAnswer(t, "the resend", answerOf(t, "the resend", r), http.StatusServiceUnavailable, "STATE_UNAVAILABLE")
		writeGood(t, tn, good)
		committedAndEnded(t, tn, req, "a later resend", mustPost(t, w, tn, HandoverConfirmPath, c))
	})
	// The drain lifted with the unknown end: a resend that finds the commit
	// takes T out of rotation again until it ends.
	t.Run("a resend after the unknown end drains again", func(t *testing.T) {
		t.Parallel()
		ready := make(chan struct{})
		close(ready)
		w, tn, claimed, good := unknownPair(t, ready, func(*Options) {})
		serveOn(t, w, tn)
		h := tn.node.HealthHandler()
		tn.node.EdgeReady()
		req := prepareAt(t, w, headOf(t, w).Seq)
		id := prepareOK(t, w, tn, req).Handover
		c := confirmFor(id, req, false)
		cAns := send(w, tn, c)
		awaitClaim(t, claimed)
		unknownEnd(t, tn, id, answerOf(t, "the claimed confirm", cAns))
		targetServe(t, h, "once the handover ended unknown", http.StatusOK)
		writeGood(t, tn, good)
		a := mustPost(t, w, tn, HandoverConfirmPath, c)
		targetServe(t, h, "once a resend found the commit", http.StatusNotFound)
		committedAndEnded(t, tn, req, "the resend", a)
	})
	t.Run("a confirm that waited on the claim", func(t *testing.T) {
		t.Parallel()
		waiting := make(chan struct{}, 1)
		w, tn, claimed, good := unknownPair(t, waiting, func(o *Options) {
			o.confirmWaits = func() { waiting <- struct{}{} }
		})
		req := prepareAt(t, w, headOf(t, w).Seq)
		id := prepareOK(t, w, tn, req).Handover
		c := confirmFor(id, req, false)
		cAns := send(w, tn, c)
		awaitClaim(t, claimed)
		q := send(w, tn, c)
		unknownEnd(t, tn, id, answerOf(t, "the claimed confirm", cAns))
		// Its own read, not the stored 500: the state still cannot be read.
		requireAnswer(t, "the waiting confirm", answerOf(t, "the waiting confirm", q), http.StatusServiceUnavailable, "STATE_UNAVAILABLE")
		writeGood(t, tn, good)
		committedAndEnded(t, tn, req, "a later resend", mustPost(t, w, tn, HandoverConfirmPath, c))
	})
}

// holdNode is a bare node for the test hold: its folder, its clock and a
// log the test reads.
func holdNode(t *testing.T, on bool, now func() time.Time) (*Node, *syncBuf) {
	t.Helper()
	logs := &syncBuf{}
	n := &Node{dir: t.TempDir(), o: Options{testHold: on, Now: now, Logger: slog.New(slog.NewTextHandler(logs, nil))}}
	return n, logs
}

// timedHold runs n.hold(step) in the background and answers when it
// returned.
func timedHold(n *Node, step string) <-chan time.Duration {
	took := make(chan time.Duration, 1)
	start := time.Now() // before the goroutine: the caller's waits start after it
	go func() {
		n.hold(step)
		took <- time.Since(start)
	}()
	return took
}

// The test hold only ever delays, and only while it is on: off, a file
// naming the step adds nothing; on, the step waits while the file names it
// and at most testHoldMax by the node's clock, logging once; Boot turns it
// on from SITEBIN_CLUSTER_TEST_HOLD and says so in a WARN.
func TestTestHoldOnlyWhenEnabled(t *testing.T) {
	t.Parallel()
	const line = "cluster: test hold at committed"
	t.Run("off", func(t *testing.T) {
		t.Parallel()
		n, logs := holdNode(t, false, time.Now)
		writeHold(t, n.dir, "committed")
		select {
		case d := <-timedHold(n, "committed"):
			if d > time.Second {
				t.Errorf("the hold took %v while off", d)
			}
		case <-time.After(handoverBound):
			t.Fatal("the hold waited while off")
		}
		if strings.Contains(logs.String(), "test hold") {
			t.Errorf("log: %s", logs.String())
		}
	})
	t.Run("another step", func(t *testing.T) {
		t.Parallel()
		n, logs := holdNode(t, true, time.Now)
		writeHold(t, n.dir, "catching-up")
		select {
		case d := <-timedHold(n, "committed"):
			if d > time.Second {
				t.Errorf("the hold took %v for a step the file does not name", d)
			}
		case <-time.After(handoverBound):
			t.Fatal("the hold waited for a step the file does not name")
		}
		if strings.Contains(logs.String(), "test hold") {
			t.Errorf("log: %s", logs.String())
		}
	})
	t.Run("on until released", func(t *testing.T) {
		t.Parallel()
		n, logs := holdNode(t, true, time.Now)
		writeHold(t, n.dir, "committed")
		took := timedHold(n, "committed")
		time.Sleep(2 * time.Second)
		writeHold(t, n.dir, "frozen")
		select {
		case d := <-took:
			if d < 2*time.Second {
				t.Errorf("the hold took %v, released after 2 s", d)
			}
		case <-time.After(handoverBound):
			t.Fatal("the hold did not end once the file named another step")
		}
		if c := strings.Count(logs.String(), line); c != 1 {
			t.Errorf("the hold's line came %d times:\n%s", c, logs.String())
		}
	})
	t.Run("on at most testHoldMax", func(t *testing.T) {
		t.Parallel()
		var clk offsetClock
		n, logs := holdNode(t, true, clk.Now)
		writeHold(t, n.dir, "committed")
		took := timedHold(n, "committed")
		waitFor(t, handoverBound, "the hold's line", func() bool { return strings.Contains(logs.String(), line) })
		select {
		case <-took:
			t.Fatal("the hold ended before its bound")
		case <-time.After(time.Second):
		}
		clk.off.Add(int64(testHoldMax))
		select {
		case <-took:
		case <-time.After(handoverBound):
			t.Fatal("the hold outlasted testHoldMax on the node's clock")
		}
		if c := strings.Count(logs.String(), line); c != 1 {
			t.Errorf("the hold's line came %d times:\n%s", c, logs.String())
		}
	})
	t.Run("Boot", func(t *testing.T) {
		t.Parallel()
		// unset means the variable is absent. Only a value ParseBool reads
		// as true turns the hold on, with its WARN; a false one is off and
		// quiet; one that is no boolean is off and says so.
		const unset = "<unset>"
		for _, row := range []struct {
			value    string
			on       bool
			warnSays string // "" means no WARN names the variable
		}{
			{unset, false, ""},
			{"1", true, "a switchover waits at each step"},
			{"true", true, "a switchover waits at each step"},
			{"0", false, ""},
			{"false", false, ""},
			{"yes", false, "is not a boolean"},
		} {
			dir, addr := t.TempDir(), freeAddr(t)
			if _, err := Init(dir, InitOptions{Name: "node-a", Address: addr, Now: time.Now()}); err != nil {
				t.Fatal(err)
			}
			env := map[string]string{"SITEBIN_CLUSTER_LISTEN": addr}
			if row.value != unset {
				env["SITEBIN_CLUSTER_TEST_HOLD"] = row.value
			}
			var logs syncBuf
			ctx, cancel := context.WithCancel(context.Background())
			n, err := Boot(ctx, dir, envOf(env), Options{Logger: slog.New(slog.NewTextHandler(&logs, nil))})
			if err != nil || n == nil {
				cancel()
				t.Fatalf("Boot = %v, %v", n, err)
			}
			cancel()
			<-n.Done()
			var warns []string
			for _, l := range strings.Split(logs.String(), "\n") {
				if strings.Contains(l, "level=WARN") && strings.Contains(l, "SITEBIN_CLUSTER_TEST_HOLD") {
					warns = append(warns, l)
				}
			}
			warnedRight := len(warns) == 0 && row.warnSays == "" ||
				len(warns) == 1 && row.warnSays != "" && strings.Contains(warns[0], row.warnSays)
			if n.o.testHold != row.on || !warnedRight {
				t.Errorf("SITEBIN_CLUSTER_TEST_HOLD %s: the hold is on %v (want %v), warnings %q (want one saying %q)",
					row.value, n.o.testHold, row.on, warns, row.warnSays)
			}
		}
	})
}

// A follower whose copy lost its sites does not take over in a switchover: it
// would not start as the writer.
func TestATargetWithoutItsSitesIsNotPromotable(t *testing.T) {
	t.Parallel()
	w, tn, _ := targetPair(t, nil)
	req := prepareAt(t, w, headOf(t, w).Seq)
	if why := tn.node.notPromotableFrom(req); len(why) != 0 {
		t.Fatalf("before: %v", why)
	}
	if err := os.Rename(abs(tn.dir, "sites"), abs(tn.dir, "sites-away")); err != nil {
		t.Fatal(err)
	}
	loseSites(t, tn.dir)
	if why := strings.Join(tn.node.notPromotableFrom(req), "; "); why != store.ErrSitesLost.Error() {
		t.Errorf("without its sites: %q", why)
	}
}
