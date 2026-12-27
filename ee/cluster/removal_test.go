//go:build ee

package cluster

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

// onList reports whether the state on n's disk lists the node name.
func onList(t *testing.T, n *testNode, name string) bool {
	t.Helper()
	_, ok := mustState(t, n).Find(name)
	return ok
}

// When the command ends, every other member has stored the list without the
// node: the one the writer can ask, and the one that has no address.
func TestRemoveEndsOnceEveryMemberKnows(t *testing.T) {
	t.Parallel()
	w := newWriter(t, "node-w", Options{})
	b := joinNode(t, w, "node-b", "auto", Options{PollEvery: time.Hour})
	c := joinNode(t, w, "node-c", "", Options{PollEvery: 2 * time.Second})
	listMember(t, w, "node-x", "")
	syncStates(t, w, b, c)
	if !onList(t, b, "node-x") || !onList(t, c, "node-x") {
		t.Fatal("the members do not list the node: nothing to test")
	}
	w.node.spawn(w.node.watchRemovals)
	out := mustCLI(t, w.dir, nil, "remove", "node-x")
	if onList(t, b, "node-x") || onList(t, c, "node-x") {
		t.Errorf("a member still lists the node: node-b %v, node-c %v", onList(t, b, "node-x"), onList(t, c, "node-x"))
	}
	if strings.Contains(out, "not confirmed") || !strings.Contains(out, "gets a new instance secret") {
		t.Errorf("remove: %q", out)
	}
	if ok, err := readMarker(w.dir, NewSecretFile, nil); !ok || err != nil {
		t.Errorf("no new secret was asked for: %v", err)
	}
}

// A member that does not answer is named, with what to do. The removal stands,
// and the instance secret stays until every member knows.
func TestRemoveNamesTheMemberThatDoesNotAnswer(t *testing.T) {
	t.Parallel()
	w := newWriter(t, "node-w", Options{})
	b := joinNode(t, w, "node-b", "auto", Options{PollEvery: time.Hour})
	listMember(t, w, "node-x", "")
	syncStates(t, w, b)
	pollOnce(t, w.node) // node-b was in contact just now
	w.node.spawn(w.node.watchRemovals)
	b.stop()
	out := mustCLI(t, w.dir, nil, "remove", "node-x")
	if onList(t, w, "node-x") {
		t.Error("the writer still lists the node")
	}
	for _, want := range []string{"removed node-x", "have not confirmed that node-x is removed: node-b.", "do not promote it",
		"sitebin cluster remove <node>", "NOT replaced: node-b could not be reached"} {
		if !strings.Contains(out, want) {
			t.Errorf("remove does not say %q: %q", want, out)
		}
	}
	if ok, err := readMarker(w.dir, NewSecretFile, nil); ok || err != nil {
		t.Errorf("a new secret was asked for all the same: %v, %v", ok, err)
	}
}

// Nobody tells the members while Sitebin does not run: the command does not wait.
func TestRemoveDoesNotWaitWithoutTheServer(t *testing.T) {
	t.Parallel()
	w := newWriter(t, "node-w", Options{})
	listMember(t, w, "node-b", "127.0.0.1:1")
	w.stop()
	writePeers(t, w.dir, Peers{UpdatedAt: time.Now().Add(-PeersStaleAfter - time.Minute)})
	start := time.Now()
	if away := awaitConfirmed(context.Background(), w.dir, time.Minute); !slices.Equal(away, []string{"node-b"}) {
		t.Errorf("not confirmed: %v", away)
	}
	if d := time.Since(start); d > 30*time.Second {
		t.Errorf("waited %v", d)
	}
}

// Only a member's answer at this very epoch and revision, or a later one, says
// that it has the list. One of another epoch may still list the node.
func TestUnconfirmed(t *testing.T) {
	st := State{Epoch: 3, Revision: 7, Nodes: []NodeEntry{{ID: "self", Name: "node-w"}, {ID: "b", Name: "node-b"}, {ID: "c", Name: "node-c"}}}
	at := func(id string, epoch, rev uint64) PeerStatus {
		return PeerStatus{NodeID: id, Epoch: epoch, Revision: rev}
	}
	for _, c := range []struct {
		peers []PeerStatus
		want  []string
	}{
		{nil, []string{"node-b", "node-c"}},
		{[]PeerStatus{at("b", 3, 7), at("c", 3, 8)}, nil},
		{[]PeerStatus{at("b", 3, 6), at("c", 3, 7)}, []string{"node-b"}},
		{[]PeerStatus{at("b", 4, 9), at("c", 2, 9)}, []string{"node-b", "node-c"}},
	} {
		if got := st.unconfirmed("self", c.peers); !slices.Equal(got, c.want) {
			t.Errorf("%+v: %v, want %v", c.peers, got, c.want)
		}
	}
}
