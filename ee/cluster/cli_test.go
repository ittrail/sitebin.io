//go:build ee

package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/ext"
)

// runCLI runs `sitebin cluster <args>` against dir with the given environment.
func runCLI(t *testing.T, dir string, env map[string]string, args ...string) (string, error) {
	t.Helper()
	var out, errb bytes.Buffer
	err := Command("test").Run(context.Background(), ext.CommandEnv{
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
	for _, args := range [][]string{nil, {"frob"}, {"serve", "maybe", "x"}, {"serve", "on"}, {"remove"}, {"join"}, {"role", "extra"}} {
		_, err := runCLI(t, t.TempDir(), nil, args...)
		if !errors.Is(err, ext.ErrUsage) {
			t.Errorf("%v: err = %v, want ErrUsage", args, err)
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
	for _, want := range []string{"NAME", "ROLE", "SERVING", "ADDRESS", "VERSION", "CONTACT", "node-a", "node-b",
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

	out := mustCLI(t, w.dir, nil, "remove", "node-c")
	if out != "removed node-c ("+ce.ID+"); its certificate is refused from now on.\n" {
		t.Fatalf("remove: %q", out)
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
