package cleanup

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"io/fs"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/gitrepo"
	"github.com/ittrail/sitebin.io/internal/store"
)

func gitBytes(t *testing.T, st *store.Store, site *store.Site) int64 {
	t.Helper()
	u, err := st.SiteUsage(site)
	if err != nil {
		t.Fatal(err)
	}
	return u.GitBytes
}

func leftovers(t *testing.T, dir string) []string {
	t.Helper()
	var found []string
	for _, pat := range []string{"objects/tmp_objdir-*", "objects/incoming-*", "objects/pack/tmp_*"} {
		m, err := filepath.Glob(filepath.Join(dir, filepath.FromSlash(pat)))
		if err != nil {
			t.Fatal(err)
		}
		found = append(found, m...)
	}
	return found
}

// leftoverBytes is the size of the regular files below the leftover paths
// (leftovers) of the repository at dir: what a push killed now leaves
// behind. Each file is asked with Stat: on Windows a folder listing reports
// a file that is open for writing as empty. A file that vanishes while it
// is counted is not counted.
func leftoverBytes(t *testing.T, dir string) int64 {
	t.Helper()
	var n int64
	for _, p := range leftovers(t, dir) {
		filepath.WalkDir(p, func(path string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return nil
			}
			if fi, err := os.Stat(path); err == nil {
				n += fi.Size()
			}
			return nil
		})
	}
	return n
}

// What an interrupted push leaves in the object store is removed by the
// next collection round, gc due or not, and the site's bytes are what they
// were before the push.
func TestCollectGitRemovesLeftovers(t *testing.T) {
	st, r := collectFixture(t)
	site := gitSite(t, st, r)
	CollectGit(context.Background(), st, r) // the push's collection
	before := gitBytes(t, st, site)
	for rel, n := range map[string]int{
		"objects/tmp_objdir-incoming-x1/pack/tmp_pack_a": 2 << 20,
		"objects/incoming-y2/pack/tmp_pack_b":            1 << 20,
		"objects/pack/tmp_pack_c":                        1 << 20,
	} {
		p := filepath.Join(site.GitDir(), filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, make([]byte, n), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got := gitBytes(t, st, site); got != before+4<<20 {
		t.Fatalf("setup: %d bytes, want %d", got, before+4<<20)
	}
	CollectGit(context.Background(), st, r)
	if l := leftovers(t, site.GitDir()); len(l) != 0 {
		t.Errorf("left after the collection: %v", l)
	}
	if got := gitBytes(t, st, site); got != before {
		t.Errorf("GitBytes = %d after the collection, want %d as before the push", got, before)
	}
}

// A push killed while it streams its pack (a client hanging up, a delete,
// a lock, the read timeout): git cannot remove its quarantine, and the next
// collection does. The kill reaches git's whole process tree: its process
// group on Linux (the image), taskkill /T on Windows.
//
// On Windows taskkill ends the tree one process at a time. When it ends
// index-pack first, receive-pack lives on long enough to see its child die
// and remove its own quarantine, and the kill leaves nothing: git cleaned up
// after itself, and there is nothing to collect. Such a round proves
// nothing about the collection and is pushed again, up to killRounds
// times. On Linux the group dies at once, so every round must leave
// something.
func TestCollectGitRemovesAKilledPushsLeftovers(t *testing.T) {
	st, r := collectFixture(t)
	site := gitSite(t, st, r)
	CollectGit(context.Background(), st, r)
	before := gitBytes(t, st, site)

	pack, sha := randomPack(t, 200, 32<<10) // over 100 objects: index-pack, writing as it receives
	const killRounds = 5
	for round := 1; ; round++ {
		if left := killPush(t, r, site, pack, sha); left {
			break
		}
		if got := gitBytes(t, st, site); got != before {
			t.Fatalf("round %d: the kill left no leftover path, but GitBytes = %d, %d before", round, got, before)
		}
		if runtime.GOOS != "windows" {
			t.Fatalf("round %d: the killed push left nothing: git's process group was not killed at once", round)
		}
		if round == killRounds {
			t.Skipf("in %d rounds, git removed its own quarantine before taskkill ended it every time: nothing to collect, nothing tested", killRounds)
		}
		t.Logf("round %d: git removed its own quarantine before taskkill ended it (Windows); the push is killed again", round)
	}
	if got := gitBytes(t, st, site); got <= before {
		t.Fatalf("the killed push left nothing (%d bytes, %d before): nothing to test", got, before)
	}
	t.Logf("left by the killed push: %v (%d bytes)", leftovers(t, site.GitDir()), gitBytes(t, st, site)-before)

	CollectGit(context.Background(), st, r)
	if l := leftovers(t, site.GitDir()); len(l) != 0 {
		t.Errorf("left after the collection: %v", l)
	}
	if got := gitBytes(t, st, site); got != before {
		t.Errorf("GitBytes = %d after the collection, want %d as before the push", got, before)
	}
}

// killPush pushes half of pack to the repository of site, waits until
// index-pack has written bytes below a leftover path (not just made its
// folder), kills the push, and reports whether anything was left below a
// leftover path once git is gone.
func killPush(t *testing.T, r *gitrepo.Runner, site *store.Site, pack []byte, sha string) (left bool) {
	t.Helper()
	cmd := strings.Repeat("0", 40) + " " + sha + " refs/heads/main\x00report-status\n"
	cmds := fmt.Sprintf("%04x%s0000", len(cmd)+4, cmd)
	pr, pw := io.Pipe()
	defer pw.Close()
	go func() { _, _ = pw.Write(append([]byte(cmds), pack[:len(pack)/2]...)) }() // then silence
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan gitrepo.RPCResult, 1)
	go func() {
		res, _ := r.ServeRPC(ctx, site.GitDir(), gitrepo.ReceivePack, pr, httptest.NewRecorder(), gitrepo.RPCOptions{MaxInputSize: 100 << 20})
		done <- res
	}()
	deadline := time.Now().Add(20 * time.Second)
	for leftoverBytes(t, site.GitDir()) == 0 {
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatalf("the push never wrote below a leftover path (found %v)", leftovers(t, site.GitDir()))
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	var res gitrepo.RPCResult
	select {
	case res = <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the cancelled push never returned")
	}
	if !res.Started {
		t.Error("RPCResult.Started is false for a push git ran")
	}
	return leftoverBytes(t, site.GitDir()) > 0
}

// randomPack is a pack of n random blobs of size bytes each, and the sha
// a push of it would name (any object name: the push never gets that far).
func randomPack(t *testing.T, n, size int) ([]byte, string) {
	t.Helper()
	wd := t.TempDir()
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + wd, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + filepath.Join(wd, "none")}
	git := func(stdin io.Reader, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env, cmd.Stdin = wd, env, stdin
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return string(out)
	}
	git(nil, "init", "-q", "--bare", ".")
	var shas bytes.Buffer
	blob := make([]byte, size)
	for i := 0; i < n; i++ {
		if _, err := rand.Read(blob); err != nil {
			t.Fatal(err)
		}
		shas.WriteString(git(bytes.NewReader(blob), "hash-object", "-w", "--stdin"))
	}
	sha := strings.TrimSpace(strings.SplitN(shas.String(), "\n", 2)[0])
	return []byte(git(&shas, "pack-objects", "--stdout", "-q")), sha
}
