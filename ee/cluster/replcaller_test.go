//go:build ee

package cluster

import (
	"io"
	"net/http"
	"testing"
	"time"
)

// whoAnswers asks, through n's writerCaller, the route the test nodes answer
// with their name.
func whoAnswers(t *testing.T, n *Node) string {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "/test/who", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := writerCaller{n}.DoWriter(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HTTP %d: %s", resp.StatusCode, b)
	}
	return string(b)
}

// The follower's caller reaches the writer the state in memory names now,
// not the one it named when the follower started.
func TestCallerFollowsTheWriter(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	b := addMember(t, w, "node-b", "auto", Options{PollEvery: time.Hour})
	c := addMember(t, w, "node-c", "auto", Options{PollEvery: time.Hour})
	pollOnce(t, b.node) // B learns of C from the writer, so its gate admits C
	for _, tn := range []*testNode{w, b} {
		name := tn.node.Self().Name
		tn.node.Handle("GET /test/who", http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
			io.WriteString(rw, name)
		}))
	}
	if got := whoAnswers(t, c.node); got != "node-w" {
		t.Fatalf("the caller reached %q, want node-w", got)
	}
	rewriteState(t, c.dir, func(s *State) {
		s.Epoch, s.Revision, s.Writer = 2, 1, b.node.Self().NodeID
	})
	c.node.refreshCur()
	if got := whoAnswers(t, c.node); got != "node-b" {
		t.Fatalf("after the state named node-b, the caller reached %q", got)
	}
}

// An answer in another cluster protocol is never handed to the replicator.
func TestCallerRefusesOtherProtocol(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	b := addMember(t, w, "node-b", "auto", Options{PollEvery: time.Hour})
	w.node.Handle("GET /test/proto2", http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		rw.Header().Set(ProtocolHeader, "2")
		io.WriteString(rw, "{}")
	}))
	w.node.Handle("GET /test/proto1", http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		io.WriteString(rw, "{}")
	}))
	req, _ := http.NewRequest(http.MethodGet, "/test/proto2", nil)
	if resp, err := (writerCaller{b.node}).DoWriter(req); err == nil {
		resp.Body.Close()
		t.Fatal("an answer in protocol 2 was accepted")
	}
	req, _ = http.NewRequest(http.MethodGet, "/test/proto1", nil)
	resp, err := writerCaller{b.node}.DoWriter(req)
	if err != nil {
		t.Fatalf("an answer in protocol 1: %v", err)
	}
	resp.Body.Close()
}
