//go:build ee

package cluster

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/cleanup"
	"github.com/ittrail/sitebin.io/internal/store"
)

// gitOn is the environment of an instance with repositories; a test that
// pushes needs git on its host.
func gitOn(t *testing.T) func(*rig) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git on this host")
	}
	return func(r *rig) { r.over = map[string]string{"SITEBIN_GIT_ENABLED": "true"} }
}

// gitBound is how long any one git command may take: a push starts several
// processes, on both sides, and a loaded host takes seconds for each.
const gitBound = 3 * time.Minute

// gitIn runs git in dir, away from the host's configuration, and answers
// what it printed.
func gitIn(dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), gitBound)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com",
		"-c", "init.defaultBranch=main", "-c", "maintenance.auto=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		err = fmt.Errorf("git was still running after %v: %w", gitBound, err)
	}
	return strings.TrimSpace(string(out)), err
}

func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := gitIn(dir, args...)
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

// gitClone is a working copy whose pushes go to one site.
type gitClone struct {
	dir, remote string
	auth        []string
}

// newClone is a new working copy that pushes to site s through n's Edge, as
// a visitor's git would.
func newClone(t *testing.T, n *testNode, s *store.Site, pw string) *gitClone {
	t.Helper()
	srv := httptest.NewServer(n.edge)
	t.Cleanup(srv.Close)
	c := &gitClone{dir: t.TempDir(), remote: srv.URL + "/git/" + s.EditID + ".git",
		auth: []string{"-c", "http.extraHeader=Host: " + rigBase, "-c", "http.extraHeader=Authorization: Basic " + basicAuth("t", pw)}}
	mustGit(t, c.dir, "init", "-q")
	return c
}

// push commits body and pushes main; it answers the commit.
func (c *gitClone) push(t *testing.T, body string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(c.dir, "index.html"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, c.dir, "add", "index.html")
	mustGit(t, c.dir, "commit", "-q", "-m", "a change")
	mustGit(t, c.dir, append(c.auth, "push", "-q", c.remote, "main")...)
	return mustGit(t, c.dir, "rev-parse", "HEAD")
}

// repoOf is n's copy of the site's repository.
func repoOf(n *testNode, id string) string { return filepath.Join(n.dir, "sites", id, "git") }

// looseMain is what refs/heads/main holds as a file of its own.
func looseMain(repo string) string {
	b, _ := os.ReadFile(filepath.Join(repo, "refs", "heads", "main"))
	return strings.TrimSpace(string(b))
}

// requireMain fails unless the repository says main is commit and holds
// everything the commit needs.
func requireMain(t *testing.T, when, repo, commit string) {
	t.Helper()
	if got, err := gitIn(repo, "--git-dir=.", "rev-parse", "--verify", "refs/heads/main"); err != nil || got != commit {
		t.Fatalf("%s: main is %q (%v), want %s", when, got, err, commit)
	}
	if out, err := gitIn(repo, "--git-dir=.", "fsck", "--full", "--strict"); err != nil {
		t.Fatalf("%s: git fsck: %v\n%s", when, err, out)
	}
}

// A push reaches the follower's copy of the repository by its record alone
// (the periodic comparison stays out of the way), and so does the collection
// that follows it. The collection packs the refs: main is no file of its own
// any more, on both nodes, and git still finds the commit.
func TestFollowerHoldsAPushedCommit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a collection writes read-only packs anew under their old names, and a rename cannot replace a read-only file on Windows")
	}
	t.Parallel()
	w, fs, root := bootCluster(t, 1, gitOn(t), quietRuns)
	f := fs[0]
	s, pw := newSite(t, root.Store, "<p>served</p>")
	waitSynced(t, w, f, 2*time.Minute)
	serveOn(t, w, w, f)
	c := newClone(t, f, s, pw)
	repo := repoOf(f, s.ViewID)

	for _, body := range []string{"one", "two"} {
		commit := c.push(t, body)
		waitApplied(t, w, f)
		requireMain(t, "after the push of "+body, repo, commit)
		if got := looseMain(repo); got != commit {
			t.Fatalf("after the push of %s: refs/heads/main holds %q, want %s", body, got, commit)
		}

		cleanup.CollectGit(context.Background(), w.st, w.api.GitRunner())
		waitApplied(t, w, f)
		requireMain(t, "after the collection of "+body, repo, commit)
		if got := looseMain(repo); got != "" {
			t.Fatalf("after the collection of %s: refs/heads/main is still a file and holds %q", body, got)
		}
		if d := replDiff(t, w.dir, f.dir); len(d) != 0 {
			t.Fatalf("after the collection of %s the follower differs from the writer:\n%s", body, strings.Join(d, "\n"))
		}
	}
	if got, ok := siteFile(f.dir, s.ViewID, "index.html"); !ok || got != "<p>served</p>" {
		t.Errorf("the pushes changed the served page: %q (%v)", got, ok)
	}
}
