//go:build ee

package cluster

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/pki"
)

func quietOpts() Options { return Options{Logger: quietLogger()} }

func exists(t *testing.T, dir, slash string) bool {
	t.Helper()
	_, err := os.Stat(abs(dir, slash))
	return err == nil
}

func waitDone(t *testing.T, n *Node, within time.Duration) {
	t.Helper()
	select {
	case <-n.Done():
	case <-time.After(within):
		t.Fatal("Done never closed")
	}
}

func TestFollowerLeaves(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	b := joinNode(t, w, "node-b", "auto", Options{})
	bid := b.node.Self().NodeID
	cid, _ := ReadID(b.dir)

	res, err := Leave(context.Background(), b.dir, quietOpts(), LeaveOptions{})
	if err != nil || res.ClusterOff {
		t.Fatalf("Leave: %+v %v", res, err)
	}
	if _, listed := mustState(t, w).Node(bid); listed {
		t.Fatal("the writer still lists the node")
	}
	m, err := ReadLeft(b.dir)
	if err != nil || m.ClusterID != cid || m.NodeID != bid || m.Name != "node-b" || m.LeftAt.IsZero() {
		t.Fatalf("marker %+v %v", m, err)
	}
	if !exists(t, b.dir, IDFile) {
		t.Fatal("cluster/id was removed")
	}
	for _, f := range []string{StateFile, "cluster/ca", NodeDir} {
		if exists(t, b.dir, f) {
			t.Fatalf("%s is still there", f)
		}
	}
}

// The node may still run and write into its folder while that is removed.
func TestRemovingClusterFilesOutlastsARunningNode(t *testing.T) {
	for range 20 {
		dir := t.TempDir()
		if err := os.MkdirAll(abs(dir, NodeDir), 0o700); err != nil {
			t.Fatal(err)
		}
		written := make(chan struct{})
		go func() {
			defer close(written)
			for i, end := 0, time.Now().Add(50*time.Millisecond); time.Now().Before(end); i++ {
				os.WriteFile(abs(dir, NodeDir+"/f"+strconv.Itoa(i)), nil, 0o600) // no folder, no file
			}
		}()
		time.Sleep(time.Millisecond)
		err := removeClusterFiles(dir)
		<-written
		if err != nil {
			t.Fatal(err)
		}
		if exists(t, dir, NodeDir) {
			t.Fatal("the node folder is still there")
		}
	}
}

func TestLeaveEndsRunningNode(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	b := joinNode(t, w, "node-b", "auto", Options{PollEvery: 20 * time.Millisecond})
	if _, err := Leave(context.Background(), b.dir, quietOpts(), LeaveOptions{}); err != nil {
		t.Fatal(err)
	}
	waitDone(t, b.node, 2*time.Second)
	if c, err := net.DialTimeout("tcp", b.addr, time.Second); err == nil {
		c.Close()
		t.Fatal("the listener is still open")
	}
}

func TestLastWriterLeaveTurnsClusterOff(t *testing.T) {
	w := newWriter(t, "node-w", Options{PollEvery: 20 * time.Millisecond})
	cid, _ := ReadID(w.dir)
	oldCA, err := LoadCA(w.dir)
	if err != nil {
		t.Fatal(err)
	}
	res, err := Leave(context.Background(), w.dir, quietOpts(), LeaveOptions{})
	if err != nil || !res.ClusterOff {
		t.Fatalf("Leave: %+v %v", res, err)
	}
	waitDone(t, w.node, 2*time.Second)
	if got, _ := ReadID(w.dir); got != cid {
		t.Fatalf("cluster id %q, want %q", got, cid)
	}
	if exists(t, w.dir, LeftFile) {
		t.Fatal("a turned-off writer left a marker")
	}
	for _, f := range []string{"cluster/ca", NodeDir, StateFile} {
		if exists(t, w.dir, f) {
			t.Fatalf("%s is still there", f)
		}
	}
	st, err := Init(w.dir, InitOptions{Name: "node-w", Address: w.addr, Now: time.Now()})
	if err != nil {
		t.Fatalf("Init after leave: %v", err)
	}
	newCA, err := LoadCA(w.dir)
	if err != nil {
		t.Fatal(err)
	}
	if st.ClusterID != cid || pki.Fingerprint(newCA.Cert) == pki.Fingerprint(oldCA.Cert) {
		t.Fatalf("new state %+v: same cluster id and a new CA fingerprint expected", st)
	}
}

func TestWriterCannotLeaveWithMembers(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	joinNode(t, w, "node-b", "auto", Options{})
	before, _ := os.ReadFile(abs(w.dir, StateFile))
	if _, err := Leave(context.Background(), w.dir, quietOpts(), LeaveOptions{}); !errors.Is(err, ErrWriterCannotLeave) {
		t.Fatalf("Leave: %v", err)
	}
	if after, _ := os.ReadFile(abs(w.dir, StateFile)); !bytes.Equal(before, after) {
		t.Fatal("the state changed")
	}
}

func TestLeaveNotAMember(t *testing.T) {
	if _, err := Leave(context.Background(), t.TempDir(), quietOpts(), LeaveOptions{}); !errors.Is(err, ErrNoCluster) {
		t.Fatalf("Leave: %v", err)
	}
}

func TestLeaveForceWithoutWriter(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	b := joinNode(t, w, "node-b", "auto", Options{})
	w.stop()
	before, _ := os.ReadFile(abs(b.dir, StateFile))
	if _, err := Leave(context.Background(), b.dir, quietOpts(), LeaveOptions{}); err == nil {
		t.Fatal("Leave succeeded without the writer")
	}
	if after, _ := os.ReadFile(abs(b.dir, StateFile)); !bytes.Equal(before, after) || exists(t, b.dir, LeftFile) {
		t.Fatal("a failed leave changed the folder")
	}
	if _, err := Leave(context.Background(), b.dir, quietOpts(), LeaveOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadLeft(b.dir); err != nil {
		t.Fatalf("no marker: %v", err)
	}
}

func TestRemoveMember(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	b := joinNode(t, w, "node-b", "auto", Options{})
	e, err := Remove(w.dir, "node-b")
	if err != nil || e.ID != b.node.Self().NodeID || e.Name != "node-b" {
		t.Fatalf("Remove: %+v %v", e, err)
	}
	req, _ := http.NewRequest(http.MethodPost, NodeURL(w.node.Self().NodeID, PollPath), strings.NewReader("{}"))
	resp, err := b.node.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

func TestRemovedNodeWritesAReadableMarker(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	b := joinNode(t, w, "node-b", "auto", Options{PollEvery: 20 * time.Millisecond})
	cid, _ := ReadID(b.dir)
	if _, err := Remove(w.dir, "node-b"); err != nil {
		t.Fatal(err)
	}
	waitDone(t, b.node, 5*time.Second)
	m, err := ReadLeft(b.dir)
	if err != nil || m.ClusterID != cid || m.NodeID != b.node.Self().NodeID || m.Name != "node-b" {
		t.Fatalf("marker %+v %v", m, err)
	}
}

func TestRemoveRefusals(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	b := joinNode(t, w, "node-b", "auto", Options{})
	if _, err := Remove(w.dir, "node-w"); !errors.Is(err, ErrIsWriter) {
		t.Fatalf("writer: %v", err)
	}
	if _, err := Remove(w.dir, "nope"); !errors.Is(err, ErrUnknownNode) {
		t.Fatalf("unknown: %v", err)
	}
	if _, err := Remove(b.dir, "node-w"); !errors.Is(err, ErrNotWriter) {
		t.Fatalf("follower: %v", err)
	}
}

func TestLeftFolderRefusesInitAndJoin(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	b := joinNode(t, w, "node-b", "auto", Options{})
	if _, err := Leave(context.Background(), b.dir, quietOpts(), LeaveOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := Init(b.dir, InitOptions{Name: "node-b", Address: b.addr, Now: time.Now()}); !errors.Is(err, ErrLeft) {
		t.Fatalf("Init: %v", err)
	}
	if _, err := Join(context.Background(), b.dir, joinCfg(w, newToken(t, w), "node-b", ""), ""); !errors.Is(err, ErrLeft) {
		t.Fatalf("Join: %v", err)
	}
	if _, err := Leave(context.Background(), b.dir, quietOpts(), LeaveOptions{}); !errors.Is(err, ErrLeft) {
		t.Fatalf("second Leave: %v", err)
	}
}

func TestLeaveHandlerRefusals(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	b := joinNode(t, w, "node-b", "auto", Options{})
	c := joinNode(t, w, "node-c", "auto", Options{})
	// Let b and c learn each other from the writer.
	pollOnce(t, b.node)
	pollOnce(t, c.node)
	post := func(from *testNode, to *testNode, body string) (int, string) {
		req, _ := http.NewRequest(http.MethodPost, NodeURL(to.node.Self().NodeID, LeavePath), strings.NewReader(body))
		resp, err := from.node.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode == http.StatusOK {
			resp.Body.Close()
			return resp.StatusCode, ""
		}
		var pe *PeerError
		errors.As(decodePeerError(resp), &pe)
		return pe.Status, pe.Code
	}
	if s, c := post(w, w, ""); s != 409 || c != "WRITER_CANNOT_LEAVE" {
		t.Fatalf("writer: %d %s", s, c)
	}
	if s, c := post(b, c, ""); s != 409 || c != "NOT_WRITER" {
		t.Fatalf("follower: %d %s", s, c)
	}
	if s, _ := post(b, w, strings.Repeat("x", maxLeaveBody+1)); s != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized: %d", s)
	}
	if _, listed := mustState(t, w).Node(b.node.Self().NodeID); !listed {
		t.Fatal("a refused leave removed the node")
	}
}

// The writer's 403 NOT_A_MEMBER on 3 consecutive rounds is a removal;
// fewer, or interrupted by anything else, is not.
func TestWriterRefusalsRemoveOnlyOnThreeConsecutiveRounds(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	b := addMember(t, w, "node-b", "auto", Options{PollEvery: time.Hour})
	if _, err := Remove(w.dir, "node-b"); err != nil {
		t.Fatal(err)
	}
	stillAlive := func() {
		t.Helper()
		select {
		case <-b.node.Done():
			t.Fatal("the node ended too early")
		default:
		}
		if exists(t, b.dir, LeftFile) {
			t.Fatal("a left marker too early")
		}
	}
	good, _ := os.ReadFile(abs(w.dir, StateFile))

	pollOnce(t, b.node)
	pollOnce(t, b.node)
	stillAlive()

	// STATE_UNAVAILABLE from the writer interrupts the run.
	if err := os.WriteFile(abs(w.dir, StateFile), []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	pollOnce(t, b.node)
	if err := os.WriteFile(abs(w.dir, StateFile), good, 0o600); err != nil {
		t.Fatal(err)
	}
	pollOnce(t, b.node)
	pollOnce(t, b.node)
	stillAlive()

	b.node.PollOnce(context.Background()) // the third in a row
	waitDone(t, b.node, 2*time.Second)
	if _, err := ReadLeft(b.dir); err != nil {
		t.Fatalf("marker: %v", err)
	}
	if _, err := Open(b.dir, Config{}, quietOpts()); !errors.Is(err, ErrLeft) {
		t.Fatalf("Open: %v", err)
	}
}

func TestTransportErrorsDoNotCountAsRefusals(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	b := addMember(t, w, "node-b", "auto", Options{PollEvery: time.Hour})
	if _, err := Remove(w.dir, "node-b"); err != nil {
		t.Fatal(err)
	}
	pollOnce(t, b.node)
	pollOnce(t, b.node)
	w.stop()
	for i := 0; i < 5; i++ {
		pollOnce(t, b.node)
	}
	select {
	case <-b.node.Done():
		t.Fatal("transport errors ended the node")
	default:
	}
	if exists(t, b.dir, LeftFile) {
		t.Fatal("a marker from transport errors")
	}
}

// A lagging follower refuses a just-joined node with NOT_A_MEMBER,
// but the writer answers 200, so the node must never act as removed.
func TestLaggingFollowerRefusalDoesNotRemoveHealthyNode(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	joinNode(t, w, "node-c", "auto", Options{PollEvery: time.Hour}) // C's state predates B
	b := joinNode(t, w, "node-b", "auto", Options{PollEvery: time.Hour})
	for i := 0; i < 5; i++ {
		pollOnce(t, b.node)
	}
	select {
	case <-b.node.Done():
		t.Fatal("a healthy node ended")
	default:
	}
	if exists(t, b.dir, LeftFile) {
		t.Fatal("a healthy node got a left marker")
	}
	p, _ := LoadPeers(b.dir)
	refused := false
	for _, s := range p.Peers {
		refused = refused || s.Refused
	}
	if !refused {
		t.Fatal("the lagging follower never refused B; the test proves nothing")
	}
}

// A member that asks to leave while a switchover holds the writer's
// state is told so (409 SWITCHING, never a 500), and stays a member.
func TestLeaveRefusedDuringASwitchover(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	b := joinNode(t, w, "node-b", "auto", Options{})
	bid := b.node.Self().NodeID
	if err := writeMarker(w.dir, HandoverFile, map[string]string{"step": "holding"}); err != nil {
		t.Fatal(err)
	}
	_, err := Leave(context.Background(), b.dir, quietOpts(), LeaveOptions{})
	if pe := peerCode(t, err); pe.Status != 409 || pe.Code != "SWITCHING" {
		t.Fatalf("%+v", pe)
	}
	if _, listed := mustState(t, w).Node(bid); !listed {
		t.Fatal("the writer no longer lists the node")
	}
	if exists(t, b.dir, LeftFile) || !exists(t, b.dir, StateFile) {
		t.Fatal("the refused leave took the node out of its cluster")
	}
}
