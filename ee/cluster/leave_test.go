//go:build ee

package cluster

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/cluster/pki"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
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

// A node that leaves takes the servers of its database replicas with it: nobody
// looks after them any more. They go before their files, and again after them,
// because the running node may have started one meanwhile. An Engine that does not
// answer does not keep a node in its cluster, and the operator hears what is left.
func TestLeavingRemovesReplicas(t *testing.T) {
	for _, down := range []bool{false, true} {
		w := newWriter(t, "node-a", Options{})
		b := joinNode(t, w, "node-b", "auto", Options{})
		site := strings.Repeat("a", 26)
		saveRecord(t, b.dir, site, aReplica("db", time.Now()))
		if err := dbreplica.SetStarted(b.dir, site, "db"); err != nil {
			t.Fatal(err)
		}
		var files []bool // whether the replica's were there, each time
		leave := func(args ...string) (string, error) {
			var out strings.Builder
			err := Command("test", CommandDeps{RemoveReplicas: func(_ context.Context, node string) error {
				if node != b.node.id.NodeID {
					t.Errorf("the replicas of node %s", node)
				}
				files = append(files, exists(t, b.dir, dbreplica.Dir))
				if down {
					return errors.New("the engine does not answer")
				}
				return nil
			}}).Run(t.Context(), ext.CommandEnv{DataDir: b.dir, Getenv: func(string) string { return "" },
				Stdin: strings.NewReader(""), Stdout: &out, Stderr: io.Discard}, append([]string{"leave"}, args...))
			return out.String(), err
		}
		// The only complete copy, for all the writer says.
		if out, err := leave(); err == nil || len(files) != 0 || !exists(t, b.dir, dbreplica.Dir) {
			t.Fatalf("a leave that is refused: %q, %v, the replicas removed %d times", out, err, len(files))
		}
		out, err := leave("--delete-copies")
		if err != nil || !slices.Equal(files, []bool{true, false}) {
			t.Fatalf("leave: %v, the replicas removed with their files there %v", err, files)
		}
		for _, d := range []string{dbreplica.Dir, dbreplica.DatabasesDir} {
			if exists(t, b.dir, d) {
				t.Errorf("%s is left", d)
			}
		}
		if says := strings.Contains(out, "the engine does not answer") && strings.Contains(out, "io.sitebin.node="+b.node.id.NodeID); says != down || !strings.Contains(out, "this node left cluster") {
			t.Errorf("with an engine that is down %v it says\n%s", down, out)
		}
	}
}

// The same for the last node, which only turns cluster mode off.
func TestTheLastNodeTakesItsReplicasWithIt(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	n := 0
	res, err := Leave(t.Context(), w.dir, quietOpts(), LeaveOptions{RemoveReplicas: func(context.Context, string) error { n++; return nil }})
	if err != nil || !res.ClusterOff || res.ReplicasLeft != nil || n == 0 {
		t.Errorf("%+v, %v, the replicas removed %d times", res, err, n)
	}
}

// leaveBy runs `sitebin cluster leave` on dir; remove is what asks the Engine.
func leaveBy(t *testing.T, dir string, remove func(context.Context, string) error, args ...string) (string, error) {
	t.Helper()
	var out strings.Builder
	err := Command("test", CommandDeps{RemoveReplicas: remove}).Run(t.Context(),
		ext.CommandEnv{DataDir: dir, Getenv: func(string) string { return "" }, Stdin: strings.NewReader(""), Stdout: &out, Stderr: io.Discard},
		append([]string{"leave"}, args...))
	return out.String(), err
}

// What a node's replicas had is not in its folder after it left. The sites say so,
// and none of their projects starts with an empty database.
func TestLeavingNamesTheDatabasesThatAreNotInTheFolder(t *testing.T) {
	for _, last := range []bool{false, true} {
		dir := newWriter(t, "node-a", Options{}).dir
		if !last {
			w := newWriter(t, "node-w", Options{})
			dir = joinNode(t, w, "node-b", "auto", Options{}).dir
		}
		files := func(r dbreplica.Record) dbreplica.Record {
			r.Use, r.Data, r.Exclude, r.Files, r.State = dbreplica.UseFiles, "", false, true, dbreplica.None
			return r
		}
		part := func(r dbreplica.Record) dbreplica.Record { r = files(r); r.Files = false; return r }
		none := func(r dbreplica.Record) dbreplica.Record { r = part(r); r.Reason = dbreplica.ReasonEmpty; return r }
		replica := aReplica("db", time.Now())
		left, back, cut, whole, empty, gone, static := mysqlSite(t, dir), mysqlSite(t, dir), mysqlSite(t, dir), mysqlSite(t, dir), mysqlSite(t, dir),
			strings.Repeat("a", 26), mysqlSite(t, dir, func(m *store.Meta) { m.Mode = store.ModeWebserver })
		for site, r := range map[string]dbreplica.Record{left: replica, back: part(replica), cut: part(replica), whole: files(replica),
			empty: none(replica), gone: replica, static: replica} {
			saveRecord(t, dir, site, r)
		}
		putFile(t, inSite(dir, left, "app", "index.js"), "the app")
		putFile(t, inSite(dir, cut, "db", "ibdata1"), "a part")
		putFile(t, inSite(dir, whole, "db", "ibdata1"), "all of it")

		out, err := leaveBy(t, dir, nil, "--delete-copies")
		if err != nil {
			t.Fatal(err)
		}
		says := map[string]string{"leave": out}
		if !last {
			_, err := Boot(t.Context(), dir, func(string) string { return "" }, quietOpts())
			if !errors.Is(err, ErrLeft) {
				t.Fatalf("a start: %v", err)
			}
			says["a start"] = err.Error()
		}
		for who, text := range says {
			wantIn(t, who, text, left+"/db", back+"/db", cut+"/db", "empty database", "SITEBIN_CLUSTER_DATABASE_REPLICAS=off")
			for _, site := range []string{whole, empty, gone, static} {
				if strings.Contains(text, site) {
					t.Errorf("%s names %s:\n%s", who, site, text)
				}
			}
		}
		st, err := store.New(dir, "sitebin.example", 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct {
			site   string
			starts bool
		}{{left, false}, {back, false}, {cut, true}, {whole, true}, {empty, true}} {
			s, err := st.ByViewID(c.site)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.PrepareVolume(s, "db"); (err == nil) != c.starts {
				t.Errorf("a project of %s has its database's folder: %v, want %v", c.site, err, c.starts)
			}
		}
		if b, err := os.ReadFile(inSite(dir, cut, "db", "ibdata1")); err != nil || string(b) != "a part" {
			t.Errorf("what was there: %q, %v", b, err)
		}
	}
}

// A folder that holds all of its databases says nothing about them.
func TestLeavingWithEveryDatabaseInTheFolder(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	b := joinNode(t, w, "node-b", "auto", Options{})
	mysqlSite(t, b.dir)
	out, err := leaveBy(t, b.dir, nil)
	if err != nil || !strings.Contains(out, "its data stays") || strings.Contains(out, "database") {
		t.Errorf("%v\n%s", err, out)
	}
}

// The writer removed a node, or a leave broke off after its marker: what is left of
// the cluster in the folder, and on the Engine, goes with a leave all the same.
func TestLeaveOnARemovedNode(t *testing.T) {
	for _, how := range []string{"removed", "broken off", "a marker that cannot be read"} {
		t.Run(how, func(t *testing.T) {
			w := newWriter(t, "node-a", Options{})
			b := joinNode(t, w, "node-b", "auto", Options{})
			site := mysqlSite(t, b.dir)
			saveRecord(t, b.dir, site, aReplica("db", time.Now()))
			if _, err := Remove(w.dir, "node-b"); err != nil {
				t.Fatal(err)
			}
			b.node.removed()
			if how == "a marker that cannot be read" {
				putFile(t, abs(b.dir, LeftFile), "{")
			}
			if how == "broken off" {
				if err := os.Remove(abs(b.dir, StateFile)); err != nil {
					t.Fatal(err)
				}
			}
			start := func() string {
				_, err := Boot(t.Context(), b.dir, func(string) string { return "" }, quietOpts())
				if !errors.Is(err, ErrLeft) {
					t.Fatalf("a start: %v", err)
				}
				return err.Error()
			}
			wantIn(t, "a start", start(), "sitebin cluster leave", site+"/db")
			var asked []string
			remove := func(_ context.Context, node string) error { asked = append(asked, node); return nil }
			// Nobody can be asked whether the writer has it.
			if out, err := leaveBy(t, b.dir, remove); err == nil || !strings.Contains(err.Error(), "--delete-copies") || !strings.Contains(err.Error(), "the writer did not say") || len(asked) > 0 {
				t.Fatalf("with a replica that may be the only copy: %v, %d times asked\n%s", err, len(asked), out)
			}
			out, err := leaveBy(t, b.dir, remove, "--delete-copies")
			if err != nil {
				t.Fatal(err)
			}
			if len(asked) == 0 || slices.ContainsFunc(asked, func(n string) bool { return n != b.node.id.NodeID }) {
				t.Errorf("the replicas removed of %v, want of %s", asked, b.node.id.NodeID)
			}
			wantIn(t, "leave", out, "this node left cluster "+b.node.id.ClusterID, site+"/db")
			for _, f := range []string{StateFile, NodeDir, "cluster/ca"} {
				if exists(t, b.dir, f) {
					t.Errorf("%s is left", f)
				}
			}
			if says := start(); strings.Contains(says, "sitebin cluster leave") || !strings.Contains(says, site+"/db") {
				t.Errorf("a start afterwards: %s", says)
			}
			if _, err := leaveBy(t, b.dir, remove); !errors.Is(err, ErrLeft) {
				t.Errorf("once more: %v", err)
			}
		})
	}
}

// With containers off nobody looked for replicas on the Engine. That is said where
// there were some.
func TestLeavingWithContainersOffSaysThatNobodyLooked(t *testing.T) {
	for _, had := range []bool{true, false} {
		w := newWriter(t, "node-a", Options{})
		b := joinNode(t, w, "node-b", "auto", Options{})
		if had {
			saveRecord(t, b.dir, mysqlSite(t, b.dir), aReplica("db", time.Now()))
		}
		out, err := leaveBy(t, b.dir, func(context.Context, string) error { return ErrContainersOff }, "--delete-copies")
		if err != nil {
			t.Fatal(err)
		}
		if says := strings.Contains(out, "containers are off") && strings.Contains(out, "docker rm") && strings.Contains(out, "io.sitebin.node="+b.node.id.NodeID); says != had {
			t.Errorf("with replicas %v it says\n%s", had, out)
		}
	}
}

// The Engine may take minutes, and nothing else of the node goes on without its lock.
func TestLeavingAsksTheEngineWithoutTheLock(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	b := joinNode(t, w, "node-b", "auto", Options{})
	for _, dir := range []string{b.dir, w.dir} { // the last one is the writer
		asked := 0
		_, err := leaveBy(t, dir, func(context.Context, string) error {
			asked++
			free := make(chan error, 1)
			go func() { free <- withNodeLock(dir, func() error { return nil }) }()
			select {
			case err := <-free:
				return err
			case <-time.After(3 * time.Second):
				t.Error("the node's lock is held")
				return nil
			}
		})
		if err != nil || asked != 2 {
			t.Errorf("%v, the Engine asked %d times", err, asked)
		}
	}
	// One that cannot leave keeps its replicas.
	w = newWriter(t, "node-a", Options{})
	joinNode(t, w, "node-b", "auto", Options{})
	if _, err := leaveBy(t, w.dir, func(context.Context, string) error { t.Error("the replicas were removed"); return nil }); !errors.Is(err, ErrWriterCannotLeave) {
		t.Errorf("%v", err)
	}
}
