package gitrepo

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// The fake git: the test binary itself, as Options.Bin. Run as git (its
// arguments end in "--stateless-rpc ."), it plays a git whose processes do
// not all die at once when the request is stopped, as taskkill leaves them
// on Windows, the same way on every platform: it starts a relay outside
// its process tree (through a process that exits at once, and on unix in a
// process group of its own), which takes over its stdin and stdout, and
// then waits to be killed. So the stop kills the fake git, and the relay
// lives on: it writes "<text>\n" to stdout for every "out:<text>" it reads,
// notes each write as wrote-<text> in GIT_DIR, and ends at the end of its
// input. fakeGitEnv tells the started processes their part and GIT_DIR.
const fakeGitEnv = "SITEBIN_TEST_FAKE_GIT"

func TestMain(m *testing.M) {
	if part, dir, ok := strings.Cut(os.Getenv(fakeGitEnv), ":"); ok {
		switch part {
		case "starter":
			os.Exit(fakeStarter(dir))
		case "relay":
			os.Exit(fakeRelay(dir))
		}
	}
	if n := len(os.Args); n >= 2 && os.Args[n-2] == "--stateless-rpc" {
		os.Exit(fakeGit())
	}
	os.Exit(m.Run())
}

// fakeSelf is this binary as a process of the fake git's.
func fakeSelf(part, dir string) (*exec.Cmd, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), fakeGitEnv+"="+part+":"+dir)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd, nil
}

func fakeGit() int {
	dir := os.Getenv("GIT_DIR")
	starter, err := fakeSelf("starter", dir)
	if err != nil {
		return 1
	}
	if err := starter.Run(); err != nil {
		return 1
	}
	// Up to a minute, while the test runs: the stop kills it.
	time.Sleep(time.Minute)
	return 0
}

// fakeStarter starts the relay and exits at once, so the relay is no
// descendant of the fake git any more (taskkill /T follows descendants).
func fakeStarter(dir string) int {
	relay, err := fakeSelf("relay", dir)
	if err != nil {
		return 1
	}
	detach(relay) // unix: out of the fake git's process group
	if err := relay.Start(); err != nil {
		return 1
	}
	return 0
}

func fakeRelay(dir string) int {
	if err := os.WriteFile(filepath.Join(dir, "relay-ready"), nil, 0o644); err != nil {
		return 1
	}
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		// A line may carry the push's command section before the order.
		_, text, ok := strings.Cut(sc.Text(), "out:")
		if !ok {
			continue
		}
		if _, err := os.Stdout.WriteString(text + "\n"); err != nil {
			return 1
		}
		if err := os.WriteFile(filepath.Join(dir, "wrote-"+text), nil, 0o644); err != nil {
			return 1
		}
	}
	return 0
}

// relayRecorder is a ResponseWriter the test may read while git writes.
type relayRecorder struct {
	mu     sync.Mutex
	header http.Header
	body   bytes.Buffer
	writes int
}

func (r *relayRecorder) Header() http.Header { return r.header }
func (r *relayRecorder) WriteHeader(int) {
	r.mu.Lock()
	r.writes++
	r.mu.Unlock()
}

func (r *relayRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.writes++
	return r.body.Write(p)
}

func (r *relayRecorder) got() (string, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.body.String(), r.writes
}

// fakePush starts a push against the fake git with ctx, and returns the
// request body's writer (the command section is sent), the recorder, and
// ServeRPC's end. It returns once the relay is up.
func fakePush(t *testing.T, ctx context.Context) (dir string, body *io.PipeWriter, rec *relayRecorder, ended <-chan error) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	r, err := New(Options{Bin: exe, StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	dir = t.TempDir()
	pr, pw := io.Pipe()
	t.Cleanup(func() { pw.Close() })
	rec = &relayRecorder{header: http.Header{}}
	ch := make(chan error, 1)
	go func() {
		_, err := r.ServeRPC(ctx, dir, ReceivePack, pr, rec, RPCOptions{})
		ch <- err
	}()
	send(t, pw, pkt(strings.Repeat("0", 40)+" "+strings.Repeat("1", 40)+" refs/heads/main\x00report-status\n")+"0000\n")
	waitFile(t, filepath.Join(dir, "relay-ready"), "the fake git's relay up")
	return dir, pw, rec, ch
}

func send(t *testing.T, w io.Writer, s string) {
	t.Helper()
	if _, err := io.WriteString(w, s); err != nil {
		t.Fatalf("send %q: %v", s, err)
	}
}

func waitFile(t *testing.T, p, what string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := os.Stat(p); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out after 20 s waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// waitEnd waits for ServeRPC to return after the body's end.
func waitEnd(t *testing.T, body *io.PipeWriter, ended <-chan error) {
	t.Helper()
	body.Close()
	select {
	case <-ended:
	case <-time.After(20 * time.Second):
		t.Fatal("ServeRPC did not return within 20 s of the body's end")
	}
}

// A request stopped before git wrote anything gets nothing of git's, even
// what git writes after the stop: the caller answers it (a push a lock or a
// delete stopped is the gate's 409), whatever order git's processes die in.
func TestStoppedBeforeAnyOutputRelaysNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir, body, rec, ended := fakePush(t, ctx)
	cancel() // the stop, before git wrote anything
	send(t, body, "out:late\n")
	waitFile(t, filepath.Join(dir, "wrote-late"), "git's output after the stop")
	waitEnd(t, body, ended)
	if got, writes := rec.got(); writes != 0 {
		t.Fatalf("git's output after the stop reached the client: %d writes, %q", writes, got)
	}
}

// Once git's output has begun, the relay is as before: what git writes
// after a stop still reaches the client, so an answer under way is not cut
// differently than it was.
func TestOutputBegunBeforeTheStopIsRelayed(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir, body, rec, ended := fakePush(t, ctx)
	send(t, body, "out:early\n")
	deadline := time.Now().Add(20 * time.Second)
	for {
		if got, _ := rec.got(); got == "early\n" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out after 20 s waiting for git's first output at the client")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel() // the stop, after git's output began
	send(t, body, "out:late\n")
	waitFile(t, filepath.Join(dir, "wrote-late"), "git's output after the stop")
	waitEnd(t, body, ended)
	if got, _ := rec.got(); got != "early\nlate\n" {
		t.Fatalf("the client got %q, want git's whole output %q", got, "early\nlate\n")
	}
}
