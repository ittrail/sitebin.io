//go:build ee

package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/ids"
)

// runCLI runs `sitebin cluster <args>` against dir with the given environment.
func runCLI(t *testing.T, dir string, env map[string]string, args ...string) (string, error) {
	t.Helper()
	var out, errb bytes.Buffer
	waits := defaultWaits
	waits.removal = 5 * time.Second
	err := command("test", CommandDeps{}, waits).Run(context.Background(), ext.CommandEnv{
		DataDir: dir,
		Getenv:  func(k string) string { return env[k] },
		Stdin:   strings.NewReader(""),
		Stdout:  &out,
		Stderr:  &errb,
	}, args)
	return out.String(), err
}

func mustCLI(t *testing.T, dir string, env map[string]string, args ...string) string {
	t.Helper()
	out, err := runCLI(t, dir, env, args...)
	if err != nil {
		t.Fatalf("%v: %v", args, err)
	}
	return out
}

func TestCLIUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"frob"}, {"serve", "maybe", "x"}, {"serve", "on"}, {"remove"}, {"join"}, {"role", "extra"},
		{"switch"}, {"promote"}, {"promote", "--accept-loss", "x"}, {"resume", "x"}, {"resume", "--frob"}} {
		_, err := runCLI(t, t.TempDir(), nil, args...)
		if !errors.Is(err, ext.ErrUsage) {
			t.Errorf("%v: err = %v, want ErrUsage", args, err)
		}
	}
}

// The usage's `role` line names every answer `role` can print.
func TestUsageRoleNamesEveryRole(t *testing.T) {
	var line string
	for _, l := range strings.Split(Usage, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "role ") {
			line = l
		}
	}
	if line == "" {
		t.Fatalf("no role line in the usage:\n%s", Usage)
	}
	for _, r := range []string{"writer", "follower", "pending", "none"} {
		if !strings.Contains(line, r) {
			t.Errorf("the usage's role line %q does not name %q", line, r)
		}
	}
}

func TestCLIRoleOnSingleInstance(t *testing.T) {
	dir := preClusterFolder(t)
	before := treeSnapshot(t, dir)
	if out := mustCLI(t, dir, nil, "role"); out != "writer\n" {
		t.Fatalf("role = %q", out)
	}
	// status needs a cluster and says so; id prints the id. Neither writes.
	if _, err := runCLI(t, dir, nil, "status"); !errors.Is(err, ErrNoCluster) {
		t.Fatalf("status: %v", err)
	}
	if out := mustCLI(t, dir, nil, "id"); out != idC+"\n" {
		t.Fatalf("id = %q", out)
	}
	if after := treeSnapshot(t, dir); after != before {
		t.Fatalf("a read-only command changed the folder:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

func TestCLIIDBeforeFirstStart(t *testing.T) {
	_, err := runCLI(t, t.TempDir(), nil, "id")
	if err == nil || err.Error() != "no cluster id yet: it is created at the instance's first start" {
		t.Fatalf("err = %v", err)
	}
}

func TestCLIID(t *testing.T) {
	dir := t.TempDir()
	id, err := LoadOrCreateID(dir)
	if err != nil {
		t.Fatal(err)
	}
	if out := mustCLI(t, dir, nil, "id"); out != id+"\n" {
		t.Fatalf("id = %q", out)
	}
}

func TestCLIInitThenRole(t *testing.T) {
	dir := t.TempDir()
	out := mustCLI(t, dir, nil, "init", "--name", "node-a", "--address", "127.0.0.1:7443")
	id, _ := ReadID(dir)
	st, err := NewStateStore(dir).Current()
	if err != nil {
		t.Fatal(err)
	}
	want := "cluster " + id + " is on: this node node-a (" + st.Writer + ") is its writer, epoch 1.\n" +
		"Restart sitebin to open the cluster listener on :7443.\n"
	if out != want {
		t.Fatalf("out = %q\nwant %q", out, want)
	}
	if out := mustCLI(t, dir, nil, "role"); out != "writer\n" {
		t.Fatalf("role = %q", out)
	}
	if _, err := runCLI(t, dir, nil, "init", "--name", "node-a", "--address", "127.0.0.1:7443"); !errors.Is(err, ErrClusterOn) {
		t.Fatalf("second init: %v", err)
	}
}

func TestCLIInitFlagsOverrideEnv(t *testing.T) {
	dir := t.TempDir()
	env := map[string]string{"SITEBIN_CLUSTER_NAME": "envname", "SITEBIN_CLUSTER_ADDRESS": "10.0.0.1:7443"}
	mustCLI(t, dir, env, "init", "--name", "flagname", "--address", "127.0.0.1:7443")
	st, err := NewStateStore(dir).Current()
	if err != nil {
		t.Fatal(err)
	}
	if st.Nodes[0].Name != "flagname" || st.Nodes[0].Address != "127.0.0.1:7443" {
		t.Fatalf("node = %+v", st.Nodes[0])
	}
	// The environment alone works too.
	dir2 := t.TempDir()
	mustCLI(t, dir2, env, "init")
	st, _ = NewStateStore(dir2).Current()
	if st.Nodes[0].Name != "envname" || st.Nodes[0].Address != "10.0.0.1:7443" {
		t.Fatalf("env node = %+v", st.Nodes[0])
	}
	// No address anywhere is an operator-facing error.
	if _, err := runCLI(t, t.TempDir(), nil, "init", "--name", "x"); err == nil || !strings.Contains(err.Error(), "--address") {
		t.Fatalf("err = %v", err)
	}
}

func TestCLITokenOnWriterOnly(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	out := mustCLI(t, w.dir, nil, "token")
	if !strings.Contains(out, "sbj_") || !strings.Contains(out, "SITEBIN_CLUSTER_JOIN="+w.addr) ||
		!strings.Contains(out, "Join token (valid until ") || !strings.Contains(out, "usable once):") ||
		!strings.Contains(out, "sitebin cluster join "+w.addr+" sbj_") {
		t.Fatalf("out = %q", out)
	}
	b := joinNode(t, w, "node-b", "auto", Options{})
	if _, err := runCLI(t, b.dir, nil, "token"); !errors.Is(err, ErrNotWriter) {
		t.Fatalf("follower token: %v", err)
	}
}

// Every command meant for the writer, run on a follower, names the writer the
// same way, and is still ErrNotWriter for errors.Is.
func TestCLIWriterCommandsOnAFollowerNameTheWriter(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	b := joinNode(t, w, "node-b", "auto", Options{})
	for _, args := range [][]string{{"token"}, {"remove", "node-a"}, {"serve", "on", "node-b"}, {"switch", "node-a"}} {
		_, err := runCLI(t, b.dir, nil, args...)
		if err == nil || err.Error() != "run this on the writer, node-a" {
			t.Errorf("%v on a follower: err = %v, want \"run this on the writer, node-a\"", args, err)
		}
		if !errors.Is(err, ErrNotWriter) {
			t.Errorf("%v on a follower: err = %v, not ErrNotWriter", args, err)
		}
	}
	if st, err := NewStateStore(w.dir).Current(); err != nil || len(st.Nodes) != 2 {
		t.Fatalf("the writer's state after the refusals: %d nodes, %v", len(st.Nodes), err)
	}
}

// On an instance with no cluster.json, `token` says there is no cluster
// before it takes the node lock, so it creates nothing.
func TestTokenOnPlainInstanceCreatesNothing(t *testing.T) {
	empty := t.TempDir()
	if _, err := runCLI(t, empty, nil, "token"); !errors.Is(err, ErrNoCluster) {
		t.Fatalf("token on an empty folder: err = %v, want ErrNoCluster", err)
	}
	if ents, _ := os.ReadDir(empty); len(ents) != 0 {
		t.Fatalf("token on an empty folder made %v", ents)
	}
	dir := preClusterFolder(t)
	before := treeSnapshot(t, dir)
	if _, err := runCLI(t, dir, nil, "token"); !errors.Is(err, ErrNoCluster) {
		t.Fatalf("token on a single instance: err = %v, want ErrNoCluster", err)
	}
	if after := treeSnapshot(t, dir); after != before {
		t.Fatalf("token on a single instance changed the folder:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

func TestCLIJoinTokenSources(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	tokenFile := func() string {
		p := filepath.Join(t.TempDir(), "tok")
		os.WriteFile(p, []byte(newToken(t, w)+"\n"), 0o600)
		return p
	}
	cases := map[string]func() (map[string]string, []string){
		"argument": func() (map[string]string, []string) { return nil, []string{"join", w.addr, newToken(t, w)} },
		"env": func() (map[string]string, []string) {
			return map[string]string{"SITEBIN_CLUSTER_JOIN_TOKEN": newToken(t, w)}, []string{"join", w.addr}
		},
		"file": func() (map[string]string, []string) {
			return map[string]string{"SITEBIN_CLUSTER_JOIN_TOKEN_FILE": tokenFile()}, []string{"join", w.addr}
		},
	}
	for name, mk := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			env, args := mk()
			env2 := map[string]string{"SITEBIN_CLUSTER_NAME": "node-" + name}
			for k, v := range env {
				env2[k] = v
			}
			out := mustCLI(t, dir, env2, args...)
			st, err := NewStateStore(dir).Current()
			if err != nil {
				t.Fatal(err)
			}
			e, ok := st.Find("node-" + name)
			if !ok {
				t.Fatal("joined node not in state")
			}
			want := "joined cluster " + st.ClusterID + " as node-" + name + " (" + e.ID + "); its serving switch is off.\n" +
				"Start sitebin on this node. On the writer, switch it on with: sitebin cluster serve on node-" + name + "\n"
			if out != want {
				t.Fatalf("out = %q\nwant %q", out, want)
			}
			if strings.Contains(out, "sbj_") {
				t.Fatal("join printed a token")
			}
		})
	}
}

func TestCLIServeSwitch(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	out := mustCLI(t, w.dir, nil, "serve", "off", "node-a")
	if !strings.Contains(out, "serving switch of node-a is now off.\n") ||
		!strings.Contains(out, "warning: no node of this cluster has its serving switch on") {
		t.Fatalf("off: %q", out)
	}
	out = mustCLI(t, w.dir, nil, "serve", "on", "node-a")
	if out != "serving switch of node-a is now on.\n" {
		t.Fatalf("on: %q", out)
	}
	if _, err := runCLI(t, w.dir, nil, "serve", "on", "nobody"); !errors.Is(err, ErrUnknownNode) {
		t.Fatalf("unknown: %v", err)
	}
	b := joinNode(t, w, "node-b", "auto", Options{})
	_, err := runCLI(t, b.dir, nil, "serve", "on", "node-b")
	if err == nil || err.Error() != "run this on the writer, node-a" {
		t.Fatalf("follower: %v", err)
	}
}

func TestCLIStatus(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	b := joinNode(t, w, "node-b", "auto", Options{})
	mustCLI(t, w.dir, nil, "serve", "on", "node-b")
	mustCLI(t, w.dir, nil, "serve", "off", "node-a")
	ctx := context.Background()
	if err := w.node.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if err := b.node.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	out := mustCLI(t, w.dir, nil, "status")
	for _, want := range []string{"NAME", "ROLE", "EPOCH", "SERVING", "ROTATION", "BEHIND", "PROMOTABLE", "CONFIG", "VERSION", "CONTACT", "node-a", "node-b",
		"this node: node-a (writer)", "this node", "reached "} {
		if !strings.Contains(out, want) {
			t.Errorf("status lacks %q:\n%s", want, out)
		}
	}
	lines := strings.Split(out, "\n")
	if !strings.HasPrefix(lines[0], "cluster ") || !strings.Contains(lines[0], "  epoch 1  revision ") {
		t.Errorf("first line = %q", lines[0])
	}
	for _, l := range lines {
		if f := strings.Fields(l); len(f) < 2 || f[1] != "writer" && f[1] != "follower" {
			continue // not a row of the table
		}
		if strings.HasPrefix(l, "node-a") && !strings.Contains(l, "off") {
			t.Errorf("node-a row: %q", l)
		}
		if strings.HasPrefix(l, "node-b") && !strings.Contains(l, " on ") {
			t.Errorf("node-b row: %q", l)
		}
	}
	if strings.Contains(out, "contact data is from") {
		t.Errorf("fresh peers.json reported stale:\n%s", out)
	}

	var rep StatusReport
	if err := json.Unmarshal([]byte(mustCLI(t, w.dir, nil, "status", "--json")), &rep); err != nil {
		t.Fatal(err)
	}
	if len(rep.Nodes) != 2 || rep.Role != "writer" || rep.Epoch != 1 {
		t.Fatalf("report = %+v", rep)
	}

	// The follower sees the writer and itself.
	fout := mustCLI(t, b.dir, nil, "status")
	if !strings.Contains(fout, "this node: node-b (follower)") {
		t.Errorf("follower status:\n%s", fout)
	}

	if err := os.Remove(filepath.Join(w.dir, filepath.FromSlash(PeersFile))); err != nil {
		t.Fatal(err)
	}
	out = mustCLI(t, w.dir, nil, "status")
	if !strings.Contains(out, "contact data is from ") ||
		!strings.Contains(out, "the sitebin server on this node is not running or not polling") {
		t.Errorf("no staleness line:\n%s", out)
	}
}

func TestContactText(t *testing.T) {
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	ago := func(s int) time.Time { return now.Add(-time.Duration(s) * time.Second) }
	for _, c := range []struct {
		p    PeerStatus
		want string
	}{
		{PeerStatus{}, "no contact yet"},
		{PeerStatus{LastReached: ago(4)}, "reached 4s ago"},
		{PeerStatus{LastPolledUs: ago(7)}, "polls us, last 7s ago"},
		{PeerStatus{Refused: true, LastReached: ago(1)}, "refuses us (not a member)"},
		{PeerStatus{LastReached: ago(60), LastError: "boom", LastErrorAt: ago(5)}, "unreachable since " + ago(5).Format(time.RFC3339) + ": boom"},
		{PeerStatus{LastReached: ago(3), LastError: "old", LastErrorAt: ago(30)}, "reached 3s ago"},
	} {
		if got := contactText(c.p, now); got != c.want {
			t.Errorf("%+v: %q, want %q", c.p, got, c.want)
		}
	}
}

func TestCLIRemoveAndLeave(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	b := joinNode(t, w, "node-b", "auto", Options{})
	cdir := t.TempDir()
	mustCLI(t, cdir, map[string]string{"SITEBIN_CLUSTER_NAME": "node-c"}, "join", w.addr, newToken(t, w))
	cst, _ := NewStateStore(cdir).Current()
	ce, _ := cst.Find("node-c")

	pollOnce(t, w.node)
	w.node.spawn(w.node.watchRemovals)
	out := mustCLI(t, w.dir, nil, "remove", "node-c")
	if !strings.HasPrefix(out, "removed node-c ("+ce.ID+"); its certificate is refused from now on.\n"+removedKeeps("node-c")) ||
		!strings.Contains(out, "gets a new instance secret") || strings.Contains(out, "NOT replaced") ||
		!strings.Contains(out, "sitebin cluster leave") {
		t.Fatalf("remove: %q", out)
	}
	if ok, err := takeMarker(w.dir, NewSecretFile); !ok || err != nil {
		t.Fatalf("remove asked for no new secret: %v", err)
	}
	listMember(t, w, "node-d", "127.0.0.1:1") // nothing listens there
	listMember(t, w, "node-e", "")
	pollOnce(t, w.node)
	if out := mustCLI(t, w.dir, nil, "remove", "node-e"); !strings.Contains(out, "have not confirmed that node-e is removed: node-d.") ||
		!strings.Contains(out, "NOT replaced: node-d could not be reached") || !strings.Contains(out, "delete the file .secret") {
		t.Fatalf("remove with a member out of reach: %q", out)
	}
	// One without an address is never polled, and has not polled this node.
	listMember(t, w, "node-f", "")
	if out := mustCLI(t, w.dir, nil, "remove", "node-d"); !strings.Contains(out, "NOT replaced: node-f could not be reached") {
		t.Fatalf("remove with a member never heard from: %q", out)
	}
	if ok, err := takeMarker(w.dir, NewSecretFile); ok || err != nil {
		t.Fatalf("a new secret was asked for all the same: %v, %v", ok, err)
	}
	if out := mustCLI(t, w.dir, nil, "remove", "node-f"); !strings.Contains(out, "gets a new instance secret") {
		t.Fatalf("remove with every member in contact: %q", out)
	}
	if err := os.WriteFile(abs(w.dir, PeersFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if u, err := AskNewSecret(w.dir); err == nil {
		t.Fatalf("a peer book nobody can read counts as contact: %v", u)
	}
	if _, err := runCLI(t, w.dir, nil, "remove", "node-a"); !errors.Is(err, ErrIsWriter) {
		t.Fatalf("remove writer: %v", err)
	}

	cid, _ := ReadID(b.dir)
	out = mustCLI(t, b.dir, nil, "leave")
	want := "this node left cluster " + cid + ". To use it again, remove the file cluster/left; the node can then re-join the cluster with a new join token.\n"
	if out != want || strings.Contains(strings.ToLower(out), "empty") {
		t.Fatalf("leave: %q", out)
	}
	if strings.Contains(out, "Restart") {
		t.Fatal("leave tells the operator to restart")
	}
	if out := mustCLI(t, b.dir, nil, "role"); out != "none\n" {
		t.Fatalf("role after leave = %q", out)
	}
}

func TestCLILeaveClusterOff(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	out := mustCLI(t, w.dir, nil, "leave")
	if out != "cluster mode is off; this instance runs on its own again. The running node closes the cluster listener by itself.\n" {
		t.Fatalf("out = %q", out)
	}
	if out := mustCLI(t, w.dir, nil, "role"); out != "writer\n" {
		t.Fatalf("role = %q", out)
	}
}

func TestCLIPrintsNoSecrets(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	b := joinNode(t, w, "node-b", "auto", Options{})
	for _, dir := range []string{w.dir, b.dir} {
		for _, args := range [][]string{{"status"}, {"status", "--json"}, {"role"}, {"id"}} {
			out := mustCLI(t, dir, nil, args...)
			if strings.Contains(out, "PRIVATE KEY") || strings.Contains(out, "sbj_") {
				t.Fatalf("%v prints a secret:\n%s", args, out)
			}
		}
	}
}

// fakeSwitchServer does what the server's switch watcher does on dir: it
// takes the switch request (up to 30 s), hands it to answer, which writes
// the results and HandoverFile through the helpers, and then waits (up to
// 30 s) until the CLI removed the result file. The request it took is sent
// on the channel at the end.
func fakeSwitchServer(t *testing.T, dir string, answer func(req SwitchRequest)) <-chan SwitchRequest {
	t.Helper()
	done := make(chan SwitchRequest, 1)
	go func() {
		var req SwitchRequest
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if took, bad, err := takeMarkerInto(dir, SwitchRequestFile, &req); took && bad == nil && err == nil {
				break
			}
		}
		answer(req)
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if ok, err := fileExists(abs(dir, SwitchResultFile)); err == nil && !ok {
				break
			}
		}
		done <- req
	}()
	return done
}

// switchResult writes res as the server does.
func switchResult(t *testing.T, dir string, res SwitchResult) {
	if err := withNodeLock(dir, func() error { return writeMarker(dir, SwitchResultFile, res) }); err != nil {
		t.Error(err)
	}
}

// waitOut waits until out holds want.
func waitOut(out *syncBuf, want string) bool {
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if strings.Contains(out.String(), want) {
			return true
		}
	}
	return false
}

// freshPeers writes a peers.json on dir as a running server does.
func freshPeers(t *testing.T, dir, self string) {
	t.Helper()
	writePeers(t, dir, Peers{UpdatedAt: time.Now(), Self: self, Peers: []PeerStatus{}})
}

// The CLI writes the request under the node lock with the options, prints
// every step the server reports, in SwitchResultFile and HandoverFile,
// prints the done line and removes the result.
func TestSwitchCLIWritesTheRequestAndPrintsTheResult(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "node-a", "node-b")
	dir := f.dir["node-a"]
	freshPeers(t, dir, f.id["node-a"])
	out := &syncBuf{}
	started := time.Now()
	srv := fakeSwitchServer(t, dir, func(req SwitchRequest) {
		switchResult(t, dir, SwitchResult{ID: req.ID, Step: "holding"})
		if !waitOut(out, "switchover to node-b: holding\n") {
			t.Error("holding was not printed")
		}
		mk := handoverMarker{ID: req.ID, Target: f.id["node-b"], Step: "frozen", Epoch: 1, Seq: 17, Revision: 3, Started: time.Now()}
		if err := withNodeLock(dir, func() error { return writeMarker(dir, HandoverFile, mk) }); err != nil {
			t.Error(err)
		}
		if !waitOut(out, "switchover to node-b: frozen\n") {
			t.Error("the HandoverFile's step was not printed")
		}
		switchResult(t, dir, SwitchResult{ID: req.ID, OK: true, Step: "done", Epoch: 2, PauseMS: 1234})
	})
	if _, err := (cliRun{waits: longWaits, out: out}).run(t, dir, "switch", "node-b", "--serve"); err != nil {
		t.Fatalf("switch = %v\n%s", err, out.String())
	}
	req := <-srv
	// At came through JSON, so it is compared by the wall clock, which a
	// VM's time sync may step by a second or so (the Linux race run in
	// Docker did): a minute either way still tells the write time from a
	// zero or stale one.
	if !ids.ValidID(req.ID) || req.Target != "node-b" || !req.Serve || req.Force || req.At.Before(started.Add(-time.Minute)) || req.At.After(time.Now().Add(time.Minute)) {
		t.Errorf("the request = %+v", req)
	}
	if !strings.HasSuffix(out.String(), "node-b is the writer of epoch 2; writes paused for 1.234s\n") {
		t.Errorf("out:\n%s", out.String())
	}
	if n := strings.Count(out.String(), "switchover to node-b: frozen\n"); n != 1 {
		t.Errorf("frozen printed %d times:\n%s", n, out.String())
	}
	for _, f := range []string{SwitchResultFile, SwitchRequestFile} {
		if ok, _ := fileExists(abs(dir, f)); ok {
			t.Errorf("%s is left", f)
		}
	}

	// --force reaches the request too.
	if _, err := takeMarker(dir, HandoverFile); err != nil {
		t.Fatal(err)
	}
	srv = fakeSwitchServer(t, dir, func(req SwitchRequest) {
		switchResult(t, dir, SwitchResult{ID: req.ID, OK: true, Step: "done", Epoch: 2, PauseMS: 5})
	})
	if _, err := (cliRun{waits: longWaits}).run(t, dir, "switch", "--force", "node-b"); err != nil {
		t.Fatal(err)
	}
	if req := <-srv; req.Serve || !req.Force {
		t.Errorf("the request = %+v", req)
	}
}

// A refusal and an abort end the CLI with the server's message as it is
// (the still-starting refusal included), and the result is collected all
// the same.
func TestSwitchCLIPrintsTheMessageAsIs(t *testing.T) {
	t.Parallel()
	for _, res := range []SwitchResult{
		{Step: "refused", Message: switchStarting},
		{Step: "aborted", Message: "node-b refused the prepare: it is behind"},
	} {
		t.Run(res.Step, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, "node-a", "node-b")
			dir := f.dir["node-a"]
			freshPeers(t, dir, f.id["node-a"])
			srv := fakeSwitchServer(t, dir, func(req SwitchRequest) {
				r := res
				r.ID = req.ID
				switchResult(t, dir, r)
			})
			_, err := (cliRun{waits: longWaits}).run(t, dir, "switch", "node-b")
			if err == nil || err.Error() != res.Message {
				t.Fatalf("switch = %v, want %q", err, res.Message)
			}
			<-srv
			if ok, _ := fileExists(abs(dir, SwitchResultFile)); ok {
				t.Error("the result is left")
			}
		})
	}
}

// An unknown outcome is a step, not the end. The CLI prints it with
// its message and waits on: a done that comes later is printed and
// collected; at the bound it says the message and where to look, and
// leaves the result, since the switchover goes on.
func TestSwitchCLIWaitsPastUnknown(t *testing.T) {
	t.Parallel()
	msg := strings.TrimPrefix(unknownMessage("node-b"), "cluster: ")
	t.Run("then done", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, "node-a", "node-b")
		dir := f.dir["node-a"]
		freshPeers(t, dir, f.id["node-a"])
		out := &syncBuf{}
		srv := fakeSwitchServer(t, dir, func(req SwitchRequest) {
			switchResult(t, dir, SwitchResult{ID: req.ID, Step: "unknown", Message: unknownMessage("node-b")})
			if !waitOut(out, "switchover to node-b: unknown\n  "+msg+"\n") {
				t.Error("unknown was not printed with its message")
			}
			time.Sleep(200 * time.Millisecond) // the CLI looks again, and must not collect
			if ok, _ := fileExists(abs(dir, SwitchResultFile)); !ok {
				t.Error("the CLI collected an unknown result")
			}
			switchResult(t, dir, SwitchResult{ID: req.ID, OK: true, Step: "done", Epoch: 2, PauseMS: 61000})
		})
		if _, err := (cliRun{waits: longWaits, out: out}).run(t, dir, "switch", "node-b"); err != nil {
			t.Fatalf("switch = %v\n%s", err, out.String())
		}
		<-srv
		if !strings.HasSuffix(out.String(), "node-b is the writer of epoch 2; writes paused for 1m1s\n") {
			t.Errorf("out:\n%s", out.String())
		}
		if ok, _ := fileExists(abs(dir, SwitchResultFile)); ok {
			t.Error("the done result is left")
		}
	})
	t.Run("at the bound", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t, "node-a", "node-b")
		dir := f.dir["node-a"]
		freshPeers(t, dir, f.id["node-a"])
		out := &syncBuf{}
		var id string
		srv := fakeSwitchServer(t, dir, func(req SwitchRequest) {
			id = req.ID
			switchResult(t, dir, SwitchResult{ID: req.ID, Step: "unknown", Message: unknownMessage("node-b")})
		})
		waits := cliWaits{switchMax: 2 * time.Second, resumeMax: time.Second, poll: 20 * time.Millisecond}
		_, err := (cliRun{waits: waits, out: out}).run(t, dir, "switch", "node-b")
		if want := msg + "; sitebin cluster status shows how it ends"; err == nil || err.Error() != want {
			t.Fatalf("switch = %v\nwant %q\n%s", err, want, out.String())
		}
		var left SwitchResult
		if ok, err := readMarker(dir, SwitchResultFile, &left); !ok || err != nil || left.ID != id || left.Step != "unknown" {
			t.Fatalf("the result = %+v, %v, %v; want it left", left, ok, err)
		}
		if _, err := takeMarker(dir, SwitchResultFile); err != nil {
			t.Fatal(err)
		}
		<-srv
	})
	// A resume of this node ends the switchover, and swResumed says so
	// in an unknown result of its own. The CLI ends on it at once, with its
	// message, and collects it: whether it printed the regular unknown
	// before (which the server writes after an unknown step without a
	// message, swLogged), or the resume came at confirming.
	const resumed = "this node resumes as the writer"
	for _, c := range []struct {
		name    string
		regular bool // the regular unknown came first
	}{{"resumed after unknown", true}, {"resumed at confirming", false}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, "node-a", "node-b")
			dir := f.dir["node-a"]
			freshPeers(t, dir, f.id["node-a"])
			out := &syncBuf{}
			srv := fakeSwitchServer(t, dir, func(req SwitchRequest) {
				if c.regular {
					switchResult(t, dir, SwitchResult{ID: req.ID, Step: "unknown"})
					if !waitOut(out, "switchover to node-b: unknown\n") {
						t.Error("unknown was not printed")
					}
					time.Sleep(100 * time.Millisecond) // the CLI looks again at the step without its message
					switchResult(t, dir, SwitchResult{ID: req.ID, Step: "unknown", Message: unknownMessage("node-b")})
					if !waitOut(out, "switchover to node-b: unknown\n  "+msg+"\n") {
						t.Error("the unknown message was not printed after the step without one")
					}
				} else {
					switchResult(t, dir, SwitchResult{ID: req.ID, Step: "confirming"})
					if !waitOut(out, "switchover to node-b: confirming\n") {
						t.Error("confirming was not printed")
					}
				}
				switchResult(t, dir, SwitchResult{ID: req.ID, Step: "unknown", Message: resumed})
			})
			_, err := (cliRun{waits: longWaits, out: out}).run(t, dir, "switch", "node-b")
			<-srv // its checks have run before this test ends
			if err == nil || err.Error() != resumed {
				t.Fatalf("switch = %v, want %q\n%s", err, resumed, out.String())
			}
			if ok, _ := fileExists(abs(dir, SwitchResultFile)); ok {
				t.Error("the result is left")
			}
			if n := strings.Count(out.String(), "switchover to node-b: unknown\n"); n != 1 {
				t.Errorf("unknown printed %d times:\n%s", n, out.String())
			}
			if !c.regular && strings.Contains(out.String(), msg) {
				t.Errorf("the regular unknown message was printed:\n%s", out.String())
			}
		})
	}
}

func TestSwitchCLIRefusesOnAFollower(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "node-a", "node-b")
	dir := f.dir["node-b"]
	freshPeers(t, dir, f.id["node-b"])
	if _, err := (cliRun{}).run(t, dir, "switch", "node-b"); err == nil || err.Error() != "run this on the writer, node-a" {
		t.Fatalf("switch on a follower = %v", err)
	}
	if ok, _ := fileExists(abs(dir, SwitchRequestFile)); ok {
		t.Error("a request was written on the follower")
	}
	for _, args := range [][]string{{"switch"}, {"switch", "a", "b"}, {"switch", "--frob", "node-b"}} {
		if _, err := (cliRun{}).run(t, dir, args...); !errors.Is(err, ext.ErrUsage) {
			t.Errorf("%v = %v, want a usage error", args, err)
		}
	}
}

// Without a fresh peers.json the server is not running, and nobody would
// take the request: none is written.
func TestSwitchCLIServerNotRunning(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "node-a", "node-b")
	dir := f.dir["node-a"]
	const want = "the sitebin server on this node is not running; start it, then switch"
	for _, peers := range []*Peers{nil, {UpdatedAt: time.Now().Add(-PeersStaleAfter - time.Second), Self: f.id["node-a"]}} {
		if peers != nil {
			writePeers(t, dir, *peers)
		}
		if _, err := (cliRun{}).run(t, dir, "switch", "node-b"); err == nil || err.Error() != want {
			t.Fatalf("switch = %v, want %q", err, want)
		}
		if ok, _ := fileExists(abs(dir, SwitchRequestFile)); ok {
			t.Fatal("a request was written")
		}
	}
}

// A request nobody takes is withdrawn when the wait ends; one taken whose
// outcome never comes says the last step.
func TestSwitchCLITimesOut(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "node-a", "node-b")
	dir := f.dir["node-a"]
	freshPeers(t, dir, f.id["node-a"])
	_, err := (cliRun{}).run(t, dir, "switch", "node-b")
	if err == nil || err.Error() != "the sitebin server did not take the switch request within 600ms; it is withdrawn" {
		t.Fatalf("switch = %v", err)
	}
	if ok, _ := fileExists(abs(dir, SwitchRequestFile)); ok {
		t.Error("the request is left")
	}

	out := &syncBuf{}
	srv := fakeSwitchServer(t, dir, func(req SwitchRequest) {
		switchResult(t, dir, SwitchResult{ID: req.ID, Step: "paused"})
	})
	waits := cliWaits{switchMax: 3 * time.Second, resumeMax: time.Second, poll: 20 * time.Millisecond}
	_, err = (cliRun{waits: waits, out: out}).run(t, dir, "switch", "node-b")
	if err == nil || err.Error() != "the switch reached paused, and its outcome did not come within 3s; see sitebin cluster status" {
		t.Fatalf("switch = %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "switchover to node-b: paused\n") {
		t.Errorf("out:\n%s", out.String())
	}
	if _, err := takeMarker(dir, SwitchResultFile); err != nil {
		t.Fatal(err)
	}
	<-srv
}

// A request that waits already (younger than 5 min), a running switchover
// and a waiting writer are refused; an older request is replaced.
func TestSwitchCLIRefusesWhileAnotherSwitchWaits(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "node-a", "node-b")
	dir := f.dir["node-a"]
	freshPeers(t, dir, f.id["node-a"])
	at := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	waiting := SwitchRequest{ID: ids.New(), Target: "node-b", At: at}
	if err := writeMarker(dir, SwitchRequestFile, waiting); err != nil {
		t.Fatal(err)
	}
	_, err := (cliRun{}).run(t, dir, "switch", "node-b")
	if err == nil || err.Error() != "a switch request from "+at.Format(time.RFC3339)+" waits already; try again once it is taken" {
		t.Fatalf("switch = %v", err)
	}
	var left SwitchRequest
	if ok, err := readMarker(dir, SwitchRequestFile, &left); !ok || err != nil || left.ID != waiting.ID {
		t.Fatalf("the waiting request = %+v, %v, %v", left, ok, err)
	}
	// An old one is replaced: the new request is the one withdrawn.
	waiting.At = time.Now().Add(-6 * time.Minute)
	if err := writeMarker(dir, SwitchRequestFile, waiting); err != nil {
		t.Fatal(err)
	}
	if _, err := (cliRun{}).run(t, dir, "switch", "node-b"); err == nil || !strings.Contains(err.Error(), "did not take the switch request") {
		t.Fatalf("switch over an old request = %v", err)
	}
	if ok, _ := fileExists(abs(dir, SwitchRequestFile)); ok {
		t.Error("a request is left")
	}

	mk := handoverMarker{ID: ids.New(), Target: f.id["node-b"], Step: "paused", Epoch: 1, Started: time.Now()}
	if err := writeMarker(dir, HandoverFile, mk); err != nil {
		t.Fatal(err)
	}
	if _, err := (cliRun{}).run(t, dir, "switch", "node-b"); err == nil || err.Error() != "a switchover to node-b runs on this node (step paused); wait until it ends" {
		t.Fatalf("switch during a switchover = %v", err)
	}
	if _, err := takeMarker(dir, HandoverFile); err != nil {
		t.Fatal(err)
	}
	if err := writeMarker(dir, PendingFile, pendingMarker{Since: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := (cliRun{}).run(t, dir, "switch", "node-b"); !errors.Is(err, errCLIPending) {
		t.Fatalf("switch on a waiting writer = %v", err)
	}
	if ok, _ := fileExists(abs(dir, SwitchRequestFile)); ok {
		t.Error("a request was written")
	}
}

// resumeWarning is what every resume prints before it confirms.
const resumeWarning = "It is safe only when no other node was promoted"

// A writer whose HandoverFile is at a step where the target decides
// (confirming, confirmed, unknown, ready, done) takes E + 2 from (E, N):
// StartContainersFile is written, HandoverFile removed, then
// ResumeFile. With no server running, the wait ends with the restart hint.
// A step where the writer carries on is nothing to resume.
func TestResumeUnknownBumpsByTwo(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"confirming", "confirmed", "unknown", "ready", "done"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, "node-w", "node-t")
			dir := f.dir["node-w"]
			mk := handoverMarker{ID: ids.New(), Target: f.id["node-t"], Step: step, Epoch: 1, Seq: 17, Revision: 3,
				Handover: ids.New(), Started: time.Now()}
			if err := writeMarker(dir, HandoverFile, mk); err != nil {
				t.Fatal(err)
			}
			out, err := cliRun{}.run(t, dir, "resume", "--yes")
			if err == nil || err.Error() != resumeTimeout {
				t.Fatalf("resume = %v, want the restart hint", err)
			}
			if !strings.Contains(out, resumeWarning) || !strings.Contains(out, "node-t") {
				t.Errorf("out:\n%s", out)
			}
			// At confirming and unknown the target has not answered;
			// at confirmed, ready and done it did, and took E + 1.
			said, other := "node-t has not answered whether it took over.\n", "node-t answered that it took over as the writer of epoch 2, but this node did not record that.\n"
			if step == "confirmed" || step == "ready" || step == "done" {
				said, other = other, said
				if !strings.Contains(out, "resume makes this node the writer of epoch 3 over node-t's takeover.") {
					t.Errorf("no word of the takeover it overrides:\n%s", out)
				}
			}
			if !strings.Contains(out, "(step "+step+"); "+said) || strings.Contains(out, other) {
				t.Errorf("the step's text is wrong:\n%s", out)
			}
			st, err := NewStateStore(dir).Current()
			if err != nil {
				t.Fatal(err)
			}
			last := st.History[len(st.History)-1]
			if st.Epoch != 3 || st.Writer != f.id["node-w"] || last.Kind != KindResume || last.FromEpoch != 1 || last.FromSeq != 17 {
				t.Fatalf("state epoch %d writer %s, last entry %+v", st.Epoch, st.Writer, last)
			}
			if hasHandoverFile(t, dir) {
				t.Error("HandoverFile is left")
			}
			for _, m := range []string{ResumeFile, StartContainersFile} {
				if ok, _ := fileExists(abs(dir, m)); !ok {
					t.Errorf("no %s", m)
				}
			}
		})
	}
	f := newFixture(t, "node-w", "node-t")
	dir := f.dir["node-w"]
	mk := handoverMarker{ID: ids.New(), Target: f.id["node-t"], Step: "prepared", Epoch: 1, Seq: 17, Started: time.Now()}
	if err := writeMarker(dir, HandoverFile, mk); err != nil {
		t.Fatal(err)
	}
	before := treeSnapshot(t, dir)
	if _, err := (cliRun{}).run(t, dir, "resume", "--yes"); err == nil || err.Error() != "nothing to resume: this node is the writer of epoch 1" {
		t.Fatalf("resume at prepared = %v", err)
	}
	if after := treeSnapshot(t, dir); after != before {
		t.Fatal("resume at prepared changed the folder")
	}
}

// Without --yes, only a typed yes confirms; anything else changes nothing.
func TestResumeNeedsAYes(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "node-w", "node-t")
	dir := f.dir["node-w"]
	mk := handoverMarker{ID: ids.New(), Target: f.id["node-t"], Step: "unknown", Epoch: 1, Seq: 17, Started: time.Now()}
	if err := writeMarker(dir, HandoverFile, mk); err != nil {
		t.Fatal(err)
	}
	before := treeSnapshot(t, dir)
	for _, typed := range []string{"", "no\n", "y\n"} {
		out, err := cliRun{stdin: typed}.run(t, dir, "resume")
		if err == nil || err.Error() != "not confirmed: type yes, or give --yes; nothing changed" {
			t.Fatalf("typed %q: %v", typed, err)
		}
		if !strings.Contains(out, resumeWarning) || !strings.Contains(out, "type yes to resume: ") {
			t.Errorf("out:\n%s", out)
		}
	}
	if after := treeSnapshot(t, dir); after != before {
		t.Fatal("an unconfirmed resume changed the folder")
	}
	if _, err := (cliRun{stdin: "yes\n"}).run(t, dir, "resume"); err == nil || err.Error() != resumeTimeout {
		t.Fatalf("typed yes: %v", err)
	}
	if st, _ := NewStateStore(dir).Current(); st.Epoch != 3 {
		t.Fatalf("epoch %d after a typed yes", st.Epoch)
	}
}

// pendingFolder is node-w of a fixture waiting in its start check, its
// server running (a fresh peers.json).
func pendingFolder(t *testing.T) (fixture, string) {
	t.Helper()
	f := newFixture(t, "node-w", "node-t")
	dir := f.dir["node-w"]
	if err := writeMarker(dir, PendingFile, pendingMarker{Since: time.Now().Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	freshPeers(t, dir, f.id["node-w"])
	return f, dir
}

// waitServer does what a pending wait does once the operator resumed: it
// waits for ResumeFile (up to 30 s), runs then, leaves the wait (PendingFile
// removed, then ResumeFile taken), and once returned (the CLI must not have
// ended meanwhile) writes the started node's first report under the run of
// the wait's reports. The channel closes once it is done, so the test's
// check that the CLI waited has run before the test ends.
func waitServer(t *testing.T, dir string, then func(), returned *atomic.Bool) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if ok, _ := fileExists(abs(dir, ResumeFile)); ok {
				time.Sleep(100 * time.Millisecond)
				if then != nil {
					then()
				}
				takeMarker(dir, PendingFile)
				takeMarker(dir, ResumeFile)
				time.Sleep(300 * time.Millisecond)
				if returned != nil && returned.Load() {
					t.Error("the CLI ended before the node's report said it started")
				}
				p, _ := LoadPeers(dir)
				p.UpdatedAt, p.Starting = time.Now(), false
				writePeers(t, dir, p)
				return
			}
		}
	}()
	return done
}

// pendingReport writes dir's report as a waiting writer's start check
// writes it: under its run, Starting.
func pendingReport(t *testing.T, dir, self, run string) {
	t.Helper()
	writePeers(t, dir, Peers{UpdatedAt: time.Now(), Self: self, Peers: []PeerStatus{}, Run: run, Starting: true})
}

// A pending node with its server running gets ResumeFile, and the CLI
// waits until the server took it and the wait ended, then says the
// role; nobody taking it ends with the restart hint.
func TestResumePending(t *testing.T) {
	t.Parallel()
	f, dir := pendingFolder(t)
	pendingReport(t, dir, f.id["node-w"], "run-1")
	if err := writeMarker(dir, PendingFile, pendingMarker{Since: time.Now().Add(-time.Minute).UTC(), Why: "a member names another writer of epoch 1"}); err != nil {
		t.Fatal(err)
	}
	before, err := NewStateStore(dir).Current()
	if err != nil {
		t.Fatal(err)
	}
	var returned atomic.Bool
	server := waitServer(t, dir, nil, &returned)
	out, err := cliRun{waits: longWaits}.run(t, dir, "resume", "--yes")
	returned.Store(true)
	<-server
	if err != nil {
		t.Fatalf("resume = %v\n%s", err, out)
	}
	if !strings.Contains(out, resumeWarning) || !strings.HasSuffix(out, "resumed: this node is the writer of epoch 1\n") {
		t.Errorf("out:\n%s", out)
	}
	// The wait's own reason.
	if !strings.Contains(out, " and waits since ") || !strings.Contains(out, ": a member names another writer of epoch 1.\n") {
		t.Errorf("the reason is not the wait's:\n%s", out)
	}
	if after, _ := NewStateStore(dir).Current(); after.Epoch != before.Epoch || after.Revision != before.Revision {
		t.Errorf("a pending resume changed the state: %d.%d -> %d.%d", before.Epoch, before.Revision, after.Epoch, after.Revision)
	}

	_, dir = pendingFolder(t)
	out, err = cliRun{}.run(t, dir, "resume", "--yes")
	if err == nil || err.Error() != resumeTimeout {
		t.Fatalf("resume nobody takes = %v", err)
	}
	if ok, _ := fileExists(abs(dir, ResumeFile)); !ok {
		t.Error("no ResumeFile")
	}
	// A marker without its reason (no wait of this release writes one).
	if !strings.Contains(out, ": its start check has not decided whether it may go on as the writer.\n") {
		t.Errorf("no reason for a marker without one:\n%s", out)
	}

	// A wait that removed the marker as older than itself waits on: the
	// CLI says so, with the wait's reason.
	_, dir = pendingFolder(t)
	if err := writeMarker(dir, PendingFile, pendingMarker{Since: time.Now().UTC(), Why: "it reaches no other member"}); err != nil {
		t.Fatal(err)
	}
	go func(dir string) { // its own: dir names another folder below
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if took, _ := takeMarker(dir, ResumeFile); took {
				return
			}
		}
	}(dir)
	_, err = cliRun{waits: longWaits}.run(t, dir, "resume", "--yes")
	if want := "this node waits again: it reaches no other member; run sitebin cluster resume again once you are sure no other node was promoted"; err == nil || err.Error() != want {
		t.Fatalf("resume = %v\nwant %q", err, want)
	}

	// The wait left its markers but no report of the started node
	// came within the bound: the CLI says the take, not resumeTimeout.
	g, dir := pendingFolder(t)
	pendingReport(t, dir, g.id["node-w"], "run-1")
	go func() {
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if ok, _ := fileExists(abs(dir, ResumeFile)); ok {
				takeMarker(dir, PendingFile)
				takeMarker(dir, ResumeFile)
				return
			}
		}
	}()
	_, err = cliRun{waits: cliWaits{switchMax: time.Second, resumeMax: 2 * time.Second, poll: 20 * time.Millisecond}}.run(t, dir, "resume", "--yes")
	if want := "the sitebin server took the resume but has not decided yet; sitebin cluster status shows how it ends"; err == nil || err.Error() != want {
		t.Fatalf("resume taken, undecided = %v\nwant %q", err, want)
	}
}

// A frozen writer (its server runs, it waits in no start check) takes
// the resume and ends; the process starts again, and only its start check
// decides. The CLI says the resume was taken and then waits for that
// decision: the writer once a report of the new run that no start check
// wrote is there, the wait when PendingFile appears, else the bound. The
// frozen run's own reports, before and after the take, and the new run's
// start check's reports decide nothing.
func TestResumeFrozenWriterWaitsForTheRestart(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		then func(t *testing.T, dir, self string)
		want string // the error, "" for none
	}{
		{"writer", func(t *testing.T, dir, self string) {
			writePeers(t, dir, Peers{UpdatedAt: time.Now(), Self: self, Peers: []PeerStatus{}, Run: "run-2"})
		}, ""},
		{"pending", func(t *testing.T, dir, self string) {
			if err := writeMarker(dir, PendingFile, pendingMarker{Since: time.Now().UTC(), Why: "it reaches no other member"}); err != nil {
				t.Error(err)
			}
		}, "this node waits again: it reaches no other member; run sitebin cluster resume again once you are sure no other node was promoted"},
		// The bound after the take says the take, not resumeTimeout.
		{"timeout", func(*testing.T, string, string) {}, "the sitebin server took the resume but has not decided yet; sitebin cluster status shows how it ends"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, "node-w", "node-t")
			dir, self := f.dir["node-w"], f.id["node-w"]
			mk := handoverMarker{ID: ids.New(), Target: f.id["node-t"], Step: "unknown", Epoch: 1, Seq: 17, Revision: 3,
				Handover: ids.New(), Started: time.Now()}
			if err := writeMarker(dir, HandoverFile, mk); err != nil {
				t.Fatal(err)
			}
			frozen := func() {
				writePeers(t, dir, Peers{UpdatedAt: time.Now(), Self: self, Peers: []PeerStatus{}, Run: "run-1"})
			}
			frozen()
			var returned atomic.Bool
			server := make(chan struct{})
			go func() {
				defer close(server)
				for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
					if ok, _ := fileExists(abs(dir, ResumeFile)); !ok {
						continue
					}
					frozen()                    // the frozen run's last round
					takeMarker(dir, ResumeFile) // swResumed
					time.Sleep(150 * time.Millisecond)
					frozen() // a round of the frozen run after the take
					time.Sleep(150 * time.Millisecond)
					writePeers(t, dir, Peers{UpdatedAt: time.Now(), Self: self, Peers: []PeerStatus{}, Run: "run-2", Starting: true})
					time.Sleep(300 * time.Millisecond)
					if returned.Load() {
						t.Error("the CLI ended before the restarted node decided")
					}
					c.then(t, dir, self)
					return
				}
			}()
			waits := cliWaits{switchMax: time.Second, resumeMax: 5 * time.Second, poll: 20 * time.Millisecond}
			out, err := cliRun{waits: waits}.run(t, dir, "resume", "--yes")
			returned.Store(true)
			<-server // its check that the CLI waited has run
			if c.want == "" && err != nil || c.want != "" && (err == nil || err.Error() != c.want) {
				t.Fatalf("resume = %v, want %q\n%s", err, c.want, out)
			}
			if !strings.Contains(out, "this node took epoch 3.\nthe sitebin server took the resume and starts again\n") {
				t.Errorf("the take is not said:\n%s", out)
			}
			if c.want == "" && !strings.HasSuffix(out, "the sitebin server took the resume and starts again\nthis node is the writer of epoch 3\n") {
				t.Errorf("out:\n%s", out)
			}
			if c.want != "" && strings.Contains(out, "is the writer of epoch 3") {
				t.Errorf("an outcome the server did not reach is claimed:\n%s", out)
			}
		})
	}
}

// The CLI reads a pending marker left after the resume marker went as a
// wait that goes on (waitResumed), so a wait that takes a resume removes
// its own marker first: while that marker cannot be removed, the resume
// stays and the node waits on; once it can, the resume is taken.
func TestPendingWaitDropsItsMarkerBeforeItTakesTheResume(t *testing.T) {
	t.Parallel()
	ms := clusterOf(t, "node-w", "node-f")
	b := bootAsync(t, ms[0], Options{PollEvery: time.Second})
	waitPending(t, ms[0], b)
	pf := abs(ms[0].dir, PendingFile)
	// A marker that cannot be removed: a folder with a file in it.
	if err := os.Remove(pf); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(pf, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeMarker(ms[0].dir, ResumeFile, nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2*pendingRetry + time.Second)
	if b.returned() {
		t.Fatalf("Boot returned while the wait's marker stayed: %v, %v\nlog:\n%s", b.r.n, b.r.err, tail(b.logs.String()))
	}
	if ok, _ := fileExists(abs(ms[0].dir, ResumeFile)); !ok {
		t.Fatal("the resume was taken while the wait's marker stayed")
	}
	if !strings.Contains(b.logs.String(), "the pending marker cannot be removed, so the resume is not taken yet") {
		t.Errorf("no line for the marker:\n%s", tail(b.logs.String()))
	}
	if err := os.RemoveAll(pf); err != nil {
		t.Fatal(err)
	}
	r := b.wait(t, handoverBound)
	if r.err != nil || r.n == nil || r.n.Follower() {
		t.Fatalf("Boot = %v, %v, want the writer\nlog:\n%s", r.n, r.err, tail(b.logs.String()))
	}
	if ok, _ := fileExists(abs(ms[0].dir, ResumeFile)); ok {
		t.Error("the ResumeFile is left")
	}
}

// A marker that was removed but whose folder cannot be synced
// (takeMarker's (true, err)) is gone: the wait takes the resume in the same
// round, and the log says the sync failed, not that the marker stayed.
func TestPendingWaitTakesTheResumeWhenOnlyTheSyncFails(t *testing.T) {
	t.Parallel()
	ms := clusterOf(t, "node-w", "node-f")
	var injected atomic.Bool
	b := bootAsync(t, ms[0], Options{PollEvery: time.Second, testTakePending: func(dir string) (bool, error) {
		took, err := takeMarker(dir, PendingFile)
		if took && err == nil && injected.CompareAndSwap(false, true) {
			return true, errors.New("injected: the folder cannot be synced")
		}
		return took, err
	}})
	waitPending(t, ms[0], b)
	if err := writeMarker(ms[0].dir, ResumeFile, nil); err != nil {
		t.Fatal(err)
	}
	r := b.wait(t, handoverBound)
	if r.err != nil || r.n == nil || r.n.Follower() {
		t.Fatalf("Boot = %v, %v, want the writer\nlog:\n%s", r.n, r.err, tail(b.logs.String()))
	}
	if !injected.Load() {
		t.Fatal("the sync error was never given")
	}
	logs := b.logs.String()
	if strings.Contains(logs, "the pending marker cannot be removed") {
		t.Errorf("a removed marker is said to stay:\n%s", tail(logs))
	}
	if !strings.Contains(logs, "the pending marker is removed, but its folder cannot be synced") || !strings.Contains(logs, "injected: the folder cannot be synced") {
		t.Errorf("no line for the sync error:\n%s", tail(logs))
	}
	for _, m := range []string{PendingFile, ResumeFile} {
		if ok, _ := fileExists(abs(ms[0].dir, m)); ok {
			t.Errorf("%s is left", m)
		}
	}
}

// Step 1 reads the report it compares with before it bumps the epoch.
// One that cannot be read refuses the resume before anything is written,
// for a frozen writer and a waiting one alike: an empty run would let the
// frozen run's last report count as the restarted node's.
func TestResumeRefusesAnUnreadableReportBeforeTheBump(t *testing.T) {
	t.Parallel()
	for _, pending := range []bool{false, true} {
		t.Run("pending "+strconv.FormatBool(pending), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, "node-w", "node-t")
			dir := f.dir["node-w"]
			mk := handoverMarker{ID: ids.New(), Target: f.id["node-t"], Step: "unknown", Epoch: 1, Seq: 17, Revision: 3,
				Handover: ids.New(), Started: time.Now()}
			if err := writeMarker(dir, HandoverFile, mk); err != nil {
				t.Fatal(err)
			}
			if pending {
				if err := writeMarker(dir, PendingFile, pendingMarker{Since: time.Now().UTC()}); err != nil {
					t.Fatal(err)
				}
			}
			if err := writeDurable(abs(dir, PeersFile), []byte("{")); err != nil {
				t.Fatal(err)
			}
			before := treeSnapshot(t, dir)
			out, err := cliRun{}.run(t, dir, "resume", "--yes")
			if err == nil || !strings.HasPrefix(err.Error(), PeersFile+" cannot be read: ") {
				t.Fatalf("resume = %v, want %s cannot be read\n%s", err, PeersFile, out)
			}
			if after := treeSnapshot(t, dir); after != before {
				t.Fatalf("a refused resume changed the folder\nbefore:\n%s\nafter:\n%s", before, after)
			}
		})
	}
}

// The report the CLI waits for is what the server writes: a waiting
// writer's start check reports Starting under its run, the node started
// after the resume reports under the same run without it, and a restart is
// another run. resume against the real server ends with the writer.
func TestResumeWaitsForTheStartedNodesReport(t *testing.T) {
	t.Parallel()
	ms := clusterOf(t, "node-w", "node-f")
	b := bootAsync(t, ms[0], Options{PollEvery: time.Second})
	waitPending(t, ms[0], b)
	var waiting Peers
	waitFor(t, handoverBound, "the start check's report", func() bool {
		waiting, _ = LoadPeers(ms[0].dir)
		return waiting.Starting && waiting.Run != ""
	})
	var pm pendingMarker
	if ok, err := readMarker(ms[0].dir, PendingFile, &pm); !ok || err != nil || pm.Why != "it reaches no other member" {
		t.Fatalf("the pending marker = %+v, %v, %v", pm, ok, err)
	}
	out, err := cliRun{waits: longWaits}.run(t, ms[0].dir, "resume", "--yes")
	if err != nil || !strings.HasSuffix(out, "resumed: this node is the writer of epoch 1\n") ||
		!strings.Contains(out, ": it reaches no other member.\n") {
		t.Fatalf("resume = %v\n%s\nlog:\n%s", err, out, tail(b.logs.String()))
	}
	r := b.wait(t, handoverBound)
	if r.err != nil || r.n == nil || r.n.Follower() {
		t.Fatalf("Boot = %v, %v", r.n, r.err)
	}
	if p, _ := LoadPeers(ms[0].dir); p.Run != waiting.Run || p.Starting {
		t.Fatalf("the started node's report: run %q starting %v, want run %q not starting", p.Run, p.Starting, waiting.Run)
	}
	b.cancel()
	<-r.n.Done()
	again := bootAsync(t, ms[0], Options{PollEvery: time.Second})
	waitPending(t, ms[0], again)
	waitFor(t, handoverBound, "the restart's report", func() bool {
		p, _ := LoadPeers(ms[0].dir)
		return p.Starting && p.Run != "" && p.Run != waiting.Run
	})
}

// A wait that ends as a follower says so, as an error.
func TestResumePendingEndsAsAFollower(t *testing.T) {
	t.Parallel()
	f, dir := pendingFolder(t)
	server := waitServer(t, dir, func() {
		rewriteState(t, dir, func(s *State) { s.Epoch, s.Revision, s.Writer = 2, 1, f.id["node-t"] })
	}, nil)
	_, err := cliRun{waits: longWaits}.run(t, dir, "resume", "--yes")
	<-server
	if err == nil || err.Error() != "this node did not resume: it follows node-t, the writer of epoch 2" {
		t.Fatalf("resume = %v", err)
	}
}

// A pending marker without a fresh peers.json is a server that is not
// running; nothing is written.
func TestResumePendingNeedsTheServer(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "node-w", "node-t")
	dir := f.dir["node-w"]
	if err := writeMarker(dir, PendingFile, pendingMarker{Since: time.Now()}); err != nil {
		t.Fatal(err)
	}
	const want = "the sitebin server on this node is not running; start it, and run resume once it waits"
	for _, peers := range []*Peers{nil, {UpdatedAt: time.Now().Add(-PeersStaleAfter - time.Second), Self: f.id["node-w"]}} {
		if peers != nil {
			writePeers(t, dir, *peers)
		}
		if _, err := (cliRun{}).run(t, dir, "resume", "--yes"); err == nil || err.Error() != want {
			t.Fatalf("resume = %v, want %q", err, want)
		}
		if ok, _ := fileExists(abs(dir, ResumeFile)); ok {
			t.Fatal("ResumeFile written")
		}
	}
}

func TestResumeNothingToResume(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "node-w", "node-t")
	for name, want := range map[string]string{
		"node-w": "nothing to resume: this node is the writer of epoch 1",
		"node-t": "nothing to resume: this node is a follower of epoch 1",
	} {
		before := treeSnapshot(t, f.dir[name])
		if _, err := (cliRun{}).run(t, f.dir[name], "resume", "--yes"); err == nil || err.Error() != want {
			t.Errorf("%s: resume = %v, want %q", name, err, want)
		}
		if after := treeSnapshot(t, f.dir[name]); after != before {
			t.Errorf("%s: resume changed the folder", name)
		}
	}
	if _, err := (cliRun{}).run(t, f.dir["node-w"], "resume", "extra"); !errors.Is(err, ext.ErrUsage) {
		t.Errorf("resume extra = %v", err)
	}
}

// A ResumeFile the CLI wrote for a server that
// was not running is removed by the next writer start whose check passed,
// and resumes nothing of a later wait.
func TestResumeLeftResumeFileClearedAtTheNextStart(t *testing.T) {
	t.Parallel()
	ms := clusterOf(t, "node-w", "node-f")
	handoverAt(t, ms[0], "unknown", ms[1].id.NodeID, 1, 0)
	if _, err := (cliRun{}).run(t, ms[0].dir, "resume", "--yes"); err == nil || err.Error() != resumeTimeout {
		t.Fatalf("resume = %v", err)
	}
	if ok, _ := fileExists(abs(ms[0].dir, ResumeFile)); !ok {
		t.Fatal("no ResumeFile")
	}
	bootNode(t, ms[1].dir, ms[1].addr, Options{PollEvery: time.Second})
	w := bootNode(t, ms[0].dir, ms[0].addr, Options{PollEvery: time.Second})
	if w.node.Follower() {
		t.Fatalf("W started as a follower\nlog:\n%s", tail(w.logs.String()))
	}
	if st := mustState(t, w); st.Epoch != 3 || st.Writer != ms[0].id.NodeID {
		t.Fatalf("W's state is epoch %d naming %s", st.Epoch, st.Writer)
	}
	if ok, _ := fileExists(abs(ms[0].dir, ResumeFile)); ok {
		t.Error("the ResumeFile is left")
	}
	if !strings.Contains(w.logs.String(), "a resume marker this start did not wait for is removed") {
		t.Errorf("no line about the removed marker in the log:\n%s", tail(w.logs.String()))
	}
}

// statusFixture is a three-node cluster seen from its writer node-a at now:
// node-b current and promotable, node-c behind, older, with another mail
// configuration, its serving switch off and a set-aside of its own, and a
// set-aside on node-a.
func statusFixture(t *testing.T, now time.Time) fixture {
	t.Helper()
	f := newFixture(t, "node-a", "node-b", "node-c")
	f.edit(t, func(s *State) {
		for i := range s.Nodes {
			if s.Nodes[i].Name == "node-c" {
				s.Nodes[i].Serving, s.Nodes[i].Version = false, "1.2.2"
			}
		}
	})
	at := time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC)
	writePeers(t, f.dir["node-a"], Peers{UpdatedAt: now.Add(-2 * time.Second), Self: f.id["node-a"], Fingerprint: fpSame(),
		SelfCurrency: &Currency{Role: "writer", ServingCurrent: true, InRotation: true, Reasons: []string{"this node is the writer"}},
		Peers: []PeerStatus{
			{NodeID: f.id["node-b"], LastPolledUs: now.Add(-4 * time.Second), Version: "1.2.3", Epoch: 1, Revision: 4,
				Currency: &Currency{Role: "follower", ServingCurrent: true, Promotable: true, InRotation: true, Head: 17, Applied: 17,
					AppliedEpoch: 1, LastContact: now.Add(-time.Second)},
				Fingerprint: fpSame(), ReportedAt: now.Add(-4 * time.Second)},
			{NodeID: f.id["node-c"], LastReached: now.Add(-7 * time.Second), Version: "1.2.2", Epoch: 1, Revision: 4,
				Currency: &Currency{Role: "follower", Head: 17, Applied: 12, AppliedEpoch: 1, Behind: 2, Lag: 40 * time.Second,
					LastContact: now.Add(-2 * time.Second), ConfigDiffers: []string{"mail"}, Reasons: []string{
						"2 changes not applied for more than 5 s", "2 changes not applied",
						"version 1.2.2 is older than the writer's 1.2.3", "configuration differs from the writer's: mail",
						"serving switch is off"}},
				Fingerprint: fpMail(), ReportedAt: now.Add(-7 * time.Second),
				SetAside: []SetAsideSummary{{Dir: "1-20261119T100000Z", Epoch: 1, AfterSeq: 9, Units: 3, At: at}}},
		}})
	name := "1-20261118T080000Z"
	b, _ := json.Marshal(SetAside{Epoch: 1, AfterSeq: 4, Units: []string{"site/x", "site/y"}, At: at.Add(-26 * time.Hour), Node: f.id["node-a"]})
	if err := writeDurable(abs(f.dir["node-a"], DivergedDir+"/"+name+"/"+asideFile), b); err != nil {
		t.Fatal(err)
	}
	return f
}

// The status table, golden, with the reasons of the node that is not
// promotable and the set-asides; then the switchover and the wait.
func TestStatusShowsReportsAndReasons(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	f := statusFixture(t, now)
	dir := f.dir["node-a"]
	rep, err := Status(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := printStatus(&out, rep, now); err != nil {
		t.Fatal(err)
	}
	st, _ := NewStateStore(dir).Current()
	want := strings.ReplaceAll(statusGolden, "REV", strconv.FormatUint(st.Revision, 10))
	if out.String() != want {
		t.Errorf("status:\n%s\nwant:\n%s", out.String(), want)
	}

	mk := handoverMarker{ID: ids.New(), Target: f.id["node-b"], Step: "unknown", Epoch: 1, Seq: 17, Started: now.Add(-3 * time.Minute)}
	if err := writeMarker(dir, HandoverFile, mk); err != nil {
		t.Fatal(err)
	}
	if err := writeMarker(dir, SwitchResultFile, SwitchResult{ID: mk.ID, Step: "unknown", Message: unknownMessage("node-b")}); err != nil {
		t.Fatal(err)
	}
	if err := writeMarker(dir, PendingFile, pendingMarker{Since: now.Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if rep, err = Status(dir, nil); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := printStatus(&out, rep, now); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"this node: node-a (pending)\n",
		"\nswitchover to node-b, started 2026-11-20T11:57:00Z: step unknown at 1.17\n  " + unknownMessage("node-b") + "\n",
		"\npending since 2026-11-20T11:59:00Z: this node waits to resume as the writer; run sitebin cluster resume once you are sure no other node was promoted\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("status lacks %q:\n%s", want, out.String())
		}
	}
	if !rep.Pending || !rep.PendingSince.Equal(now.Add(-time.Minute)) || rep.Handover == nil || rep.Handover.Step != "unknown" ||
		rep.Handover.Outcome != "unknown" || rep.Handover.Target != f.id["node-b"] || rep.Handover.Seq != 17 {
		t.Errorf("report: pending %v since %v, handover %+v", rep.Pending, rep.PendingSince, rep.Handover)
	}
}

// Text status shows the warnings a node's currency carries (a missing image),
// as `--json` and the console do: one line per warning, with the node's name,
// the writer's included. Without warnings there is no such block
// (statusGolden).
func TestStatusPrintsWarnings(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	f := statusFixture(t, now)
	rep, err := Status(f.dir["node-a"], nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep.SelfCurrency == nil {
		t.Fatal("no currency of this node in the fixture")
	}
	rep.SelfCurrency.Warnings = []string{"1 image(s) of enabled projects are not pulled yet: example/app:1"}
	for i := range rep.Nodes {
		if rep.Nodes[i].Name == "node-b" {
			rep.Nodes[i].Contact.Currency.Warnings = []string{"2 image(s) of enabled projects\nare not pulled yet: a, b"}
		}
	}
	var out strings.Builder
	if err := printStatus(&out, rep, now); err != nil {
		t.Fatal(err)
	}
	want := "\nwarnings:\n" +
		"  node-a: 1 image(s) of enabled projects are not pulled yet: example/app:1\n" +
		"  node-b: 2 image(s) of enabled projects are not pulled yet: a, b\n"
	if !strings.Contains(out.String(), want) {
		t.Errorf("status lacks %q:\n%s", want, out.String())
	}
}

const statusGolden = `cluster cccccccccccccccccccccccccc  epoch 1  revision REV
this node: node-a (writer)

NAME    ROLE      EPOCH  SERVING  ROTATION  BEHIND   PROMOTABLE  CONFIG  VERSION  CONTACT
node-a  writer    1      on       in        -        -           same    1.2.3    this node
node-b  follower  1      on       in        0        yes         same    1.2.3    polls us, last 4s ago
node-c  follower  1      off      out       2 (40s)  no          mail    1.2.2    reached 7s ago

node-c is not promotable:
  2 changes not applied for more than 5 s
  2 changes not applied
  version 1.2.2 is older than the writer's 1.2.3
  configuration differs from the writer's: mail
  serving switch is off

set aside (kept 30 days):
  node-a: cluster/diverged/1-20261118T080000Z: epoch 1 after 4, 2 units, 2026-11-18T08:00:00Z
  node-c: cluster/diverged/1-20261119T100000Z: epoch 1 after 9, 3 units, 2026-11-19T10:00:00Z
`

// The JSON names the differing groups per node, always present, and
// no digest of any fingerprint.
func TestStatusJSONNamesNoFingerprint(t *testing.T) {
	t.Parallel()
	now := time.Now()
	f := statusFixture(t, now)
	out, err := cliRun{}.run(t, f.dir["node-a"], "status", "--json")
	if err != nil {
		t.Fatal(err)
	}
	for _, fp := range []Fingerprint{fpSame(), fpMail()} {
		for g, d := range fp {
			if strings.Contains(out, d) {
				t.Fatalf("the JSON holds the digest of %s:\n%s", g, out)
			}
		}
	}
	var raw struct {
		Nodes []map[string]json.RawMessage `json:"nodes"`
	}
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		t.Fatal(err)
	}
	for _, n := range raw.Nodes {
		if _, ok := n["config_differs"]; !ok {
			t.Errorf("a node without config_differs: %s", n["name"])
		}
	}
	var rep StatusReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatal(err)
	}
	for _, n := range rep.Nodes {
		if n.Contact.Fingerprint != nil {
			t.Errorf("%s's contact holds a fingerprint", n.Name)
		}
		want := []string{}
		if n.Name == "node-c" {
			want = []string{"mail"}
		}
		if !slices.Equal(n.ConfigDiffers, want) {
			t.Errorf("%s: config_differs %v, want %v", n.Name, n.ConfigDiffers, want)
		}
	}
	if rep.Self != f.id["node-a"] || rep.SelfCurrency == nil || rep.SelfCurrency.Role != "writer" || len(rep.SetAside) != 1 || rep.Pending || rep.Handover != nil {
		t.Errorf("report: self %q, currency %+v, set aside %+v, pending %v, handover %+v", rep.Self, rep.SelfCurrency, rep.SetAside, rep.Pending, rep.Handover)
	}
	if !strings.Contains(out, `"self": "`+f.id["node-a"]+`"`) {
		t.Errorf("self is not the id:\n%s", out)
	}

	// A follower's view holds its own fingerprint and the writer's in
	// peers.json; the JSON holds neither, and names the groups.
	writePeers(t, f.dir["node-b"], Peers{UpdatedAt: now, Self: f.id["node-b"], Fingerprint: fpSame(),
		SelfCurrency: &Currency{Role: "follower", Promotable: true, InRotation: true},
		Peers: []PeerStatus{
			{NodeID: f.id["node-a"], LastPolledUs: now, Epoch: 1, Version: "1.2.3", Fingerprint: fpMail(), Currency: &Currency{Role: "writer"}},
			{NodeID: f.id["node-c"], LastReached: now, Epoch: 1, Version: "1.2.2", Fingerprint: fpMail(), Currency: &Currency{Role: "follower"}},
		}})
	out, err = cliRun{}.run(t, f.dir["node-b"], "status", "--json")
	if err != nil {
		t.Fatal(err)
	}
	for _, fp := range []Fingerprint{fpSame(), fpMail()} {
		for g, d := range fp {
			if strings.Contains(out, d) {
				t.Fatalf("the follower's JSON holds the digest of %s:\n%s", g, out)
			}
		}
	}
	rep = StatusReport{}
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatal(err)
	}
	for _, n := range rep.Nodes {
		want := []string{}
		if n.Name == "node-b" {
			want = []string{"mail"} // its own against the writer's
		}
		if !slices.Equal(n.ConfigDiffers, want) || !n.ConfigKnown || n.Contact.Fingerprint != nil {
			t.Errorf("%s: config_differs %v known %v, contact fingerprint %v", n.Name, n.ConfigDiffers, n.ConfigKnown, n.Contact.Fingerprint)
		}
	}
	if rep.Self != f.id["node-b"] || rep.Role != "follower" {
		t.Errorf("the follower's report: self %q role %q", rep.Self, rep.Role)
	}
}

// SetServing is cliServe's write, shared with the console; the CLI still
// prints as it did.
func TestSetServingShared(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "node-a", "node-b")
	next, target, err := SetServing(f.dir["node-a"], f.id["node-a"], "node-b", false)
	if err != nil {
		t.Fatal(err)
	}
	if target.Name != "node-b" || target.Serving {
		t.Errorf("target = %+v", target)
	}
	if e, _ := next.Find("node-b"); e.Serving {
		t.Error("the state returned still serves node-b")
	}
	if st, _ := NewStateStore(f.dir["node-a"]).Current(); st.Revision != next.Revision {
		t.Errorf("the state on disk is revision %d, returned %d", st.Revision, next.Revision)
	}
	if _, _, err := SetServing(f.dir["node-a"], f.id["node-a"], "nobody", true); !errors.Is(err, ErrUnknownNode) {
		t.Errorf("unknown = %v", err)
	}
	if _, _, err := SetServing(f.dir["node-b"], f.id["node-b"], "node-b", true); !errors.Is(err, ErrNotWriter) {
		t.Errorf("on a follower = %v", err)
	}
	if out := mustCLI(t, f.dir["node-a"], nil, "serve", "on", f.id["node-b"]); out != "serving switch of node-b is now on.\n" {
		t.Errorf("serve on = %q", out)
	}
	out := mustCLI(t, f.dir["node-a"], nil, "serve", "off", "node-a")
	if out != "serving switch of node-a is now off.\n" {
		t.Errorf("serve off = %q", out)
	}
	out = mustCLI(t, f.dir["node-a"], nil, "serve", "off", "node-b")
	if out != "serving switch of node-b is now off.\nwarning: no node of this cluster has its serving switch on\n" {
		t.Errorf("serve off the last = %q", out)
	}
	if _, err := runCLI(t, f.dir["node-b"], nil, "serve", "on", "node-b"); err == nil || err.Error() != "run this on the writer, node-a" {
		t.Errorf("serve on a follower = %v", err)
	}
}
