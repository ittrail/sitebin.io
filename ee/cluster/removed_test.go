//go:build ee

package cluster

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// A removed node stays out: a member that has not heard of the removal may
// still take its word, and nobody who has takes it from that member.
func TestRemovedNodeStaysOut(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	b := addMember(t, w, "node-b", "auto", Options{})
	c := addMember(t, w, "node-c", "auto", Options{})
	d := addMember(t, w, "node-d", "auto", Options{})
	syncStates(t, w, b, c, d)
	bid := b.node.Self().NodeID
	if _, err := Remove(w.dir, "node-b"); err != nil {
		t.Fatal(err)
	}
	pollOnce(t, d.node) // D hears of it, C does not
	rewriteState(t, b.dir, func(s *State) { s.Epoch, s.Writer = s.Epoch+2, bid })
	// C reaches B before the writer.
	if ok, err := c.node.store.Offer(mustState(t, b), bid); !ok || err != nil {
		t.Fatalf("C, which lists B, answers %v, %v", ok, err)
	}
	b.stop()
	for _, n := range []*testNode{w, d} {
		n.node.cli.http.CloseIdleConnections()
		pollOnce(t, n.node)
		if st := mustState(t, n); st.Writer != w.node.Self().NodeID || st.Epoch != 1 {
			t.Errorf("%s holds epoch %d of writer %s", n.node.Self().Name, st.Epoch, st.Writer)
		}
		if p, _ := peerOf(t, n, c); !strings.Contains(p.LastError, "node-b") {
			t.Errorf("%s says of C: %q", n.node.Self().Name, p.LastError)
		}
	}
	if r, err := w.node.Role(); err != nil || r != RoleWriter {
		t.Errorf("the writer is %v, %v", r, err)
	}
}

// A member promoted before it heard of a removal is taken once the node is
// removed there too.
func TestPromotedWithARemovedNode(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	listMember(t, w, "node-b", "")
	_, cid := listMember(t, w, "node-c", "")
	before := mustState(t, w)
	if _, err := Remove(w.dir, "node-b"); err != nil {
		t.Fatal(err)
	}
	promoted := before
	promoted.Epoch, promoted.Writer = 2, cid.NodeID
	if ok, err := w.node.store.Offer(promoted, cid.NodeID); ok || !errors.Is(err, ErrRemovedMember) || !strings.Contains(err.Error(), "sitebin cluster remove node-b") {
		t.Fatalf("Offer = %v, %v", ok, err)
	}
	promoted.Nodes = nil
	for _, n := range before.Nodes {
		if n.Name != "node-b" {
			promoted.Nodes = append(promoted.Nodes, n)
		}
	}
	promoted.Revision++
	if ok, err := w.node.store.Offer(promoted, cid.NodeID); !ok || err != nil {
		t.Fatalf("Offer without the node = %v, %v", ok, err)
	}
	if st := mustState(t, w); len(st.Removed) != 1 {
		t.Fatalf("the list is lost with the adoption: %+v", st.Removed)
	}
}

// An older release keeps no list of removed nodes. Its state is read, and what
// it takes out is noted here.
func TestRemovedNodesAcrossVersions(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	d := addMember(t, w, "node-d", "auto", Options{})
	_, bid := listMember(t, w, "node-b", "")
	syncStates(t, w, d)
	old := mustState(t, w)
	if b, err := json.Marshal(old); err != nil || strings.Contains(string(b), "removed") {
		t.Fatalf("a state with nobody removed says so: %s %v", b, err)
	}
	if _, err := Remove(w.dir, "node-b"); err != nil {
		t.Fatal(err)
	}
	rewriteState(t, w.dir, func(s *State) { s.Removed = nil }) // as an older writer writes it
	pollOnce(t, d.node)
	st := mustState(t, d)
	if len(st.Removed) != 1 || st.Removed[0].ID != bid.NodeID || len(st.Nodes) != 2 {
		t.Fatalf("D holds %+v", st)
	}
	// And D's next adoption from it keeps the entry.
	if _, err := w.node.store.Update(old.Writer, func(s *State) error { s.Nodes[0].Version = "1.2.2"; s.Removed = nil; return nil }); err != nil {
		t.Fatal(err)
	}
	pollOnce(t, d.node)
	if st := mustState(t, d); len(st.Removed) != 1 {
		t.Fatalf("the entry is gone: %+v", st.Removed)
	}
}

func TestKeepRemovedIsBounded(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	st := mustState(t, w)
	self := st.Nodes[0]
	var many []RemovedNode
	for i := range maxRemoved + 5 {
		fp := "sha256:" + strings.Repeat("0", 60) + string("0123456789abcdef"[i>>12&15]) + string("0123456789abcdef"[i>>8&15]) + string("0123456789abcdef"[i>>4&15]) + string("0123456789abcdef"[i&15])
		many = append(many, RemovedNode{ID: self.ID, Fingerprint: fp, RemovedAt: time.Unix(int64(i), 0)})
	}
	got := keepRemoved(st, many, many, []RemovedNode{{ID: self.ID, Fingerprint: self.Fingerprint}, {ID: "x", Fingerprint: "y"}})
	if len(got) != maxRemoved || got[len(got)-1] != many[len(many)-1] {
		t.Fatalf("%d entries, the last %+v", len(got), got[len(got)-1])
	}
}
