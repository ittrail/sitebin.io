//go:build ee && unix

package repl

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/gitrepo"
	"github.com/ittrail/sitebin.io/internal/store"
)

// pausedRepack stands in for git where a collection starts its steps: it
// holds the repack, which comes after the refs were packed, until the test
// lets it go, and says when it is done.
const pausedRepack = `#!/bin/sh
if [ "$1" != repack ]; then exec "$REAL_GIT" "$@"; fi
: > "$STEPS/refs-packed"
while [ ! -e "$STEPS/repack" ]; do sleep 0.01; done
"$REAL_GIT" "$@"; code=$?
: > "$STEPS/repacked"
exit $code
`

// A real push and a real collection land across two listings so that the
// push's pack is in neither: the first has read the names in objects/pack when
// it lands, and the collection has taken it away when the second looks at it.
// The branch in packed-refs, which names the push's commit, is in both. Only
// gc.pid tells the two apart; left out of the listing, the follower would
// count a repository as applied whose branch names a commit it does not have.
func TestAPackThatComesAndGoesBetweenTwoListings(t *testing.T) {
	t.Parallel()
	bin := gitrepo.NeedGit(t)
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
	s := r.site("git")
	unit, base := store.SiteGitUnit(s.ViewID), "sites/"+s.ViewID+"/git/"
	repo, clone := r.wabs(base), t.TempDir()
	command := func(dir string, args ...string) *exec.Cmd {
		c := exec.Command(bin, append([]string{"-c", "user.name=T", "-c", "user.email=t@example.com", "-c", "init.defaultBranch=main", "-c", "pack.threads=1", "-c", "maintenance.auto=false"}, args...)...)
		c.Dir = dir
		c.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
		return c
	}
	git := func(dir string, args ...string) string {
		out, err := command(dir, args...).CombinedOutput()
		if err != nil {
			t.Errorf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	commits := 0
	commit := func() string {
		commits++
		mustDo(t, os.WriteFile(filepath.Join(clone, "page"), []byte(fmt.Sprint("state ", commits)), 0o644))
		git(clone, "add", ".")
		git(clone, "commit", "-q", "-m", fmt.Sprint("commit ", commits))
		return git(clone, "rev-parse", "HEAD")
	}
	push := func(to string) { git(clone, "push", "-q", to, "HEAD:refs/heads/main") }
	packs := func(of string) []string {
		all, _ := filepath.Glob(filepath.Join(of, "objects", "pack", "pack-*"))
		for i := range all {
			all[i] = filepath.Base(all[i])
		}
		slices.Sort(all)
		return all
	}

	// One pack, and the branch in packed-refs.
	mustDo(t, os.RemoveAll(repo))
	mustDo(t, os.MkdirAll(repo, 0o755))
	git(repo, "init", "-q", "--bare", ".")
	git(repo, "--git-dir=.", "config", "transfer.unpackLimit", "1")
	// No maintenance after a push, as on the server: it would take the packs
	// away before the collection does.
	git(repo, "--git-dir=.", "config", "receive.autogc", "false")
	git(clone, "init", "-q")
	commit()
	push(repo)
	git(repo, "--git-dir=.", "gc", "-q", "--prune=now")
	old := packs(repo)
	r.runSynced()

	// The next push's pack must come after the old one in the listing. A pack
	// is named after its content, so a copy shows where it will.
	var pushed string
	for {
		pushed = commit()
		probe := filepath.Join(t.TempDir(), "git")
		mustDo(t, os.CopyFS(probe, os.DirFS(repo)))
		push(probe)
		if now := packs(probe); len(now) > len(old) && slices.Equal(now[:len(old)], old) {
			break
		}
		if commits > 200 {
			t.Fatal("no pack sorts after the first")
		}
	}

	fake, steps := t.TempDir(), t.TempDir()
	mustDo(t, os.WriteFile(filepath.Join(fake, "git"), []byte(pausedRepack), 0o755))
	collection := command(repo, "--git-dir=.", "gc", "-q", "--prune=now")
	collection.Env = append(collection.Env, "GIT_EXEC_PATH="+fake, "PATH="+fake+":"+os.Getenv("PATH"), "REAL_GIT="+bin, "STEPS="+steps)
	reached := func(step string) {
		for until := time.Now().Add(loadedWait); !fexists(filepath.Join(steps, step)); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(until) {
				t.Errorf("the collection never got to %s", step)
				return
			}
		}
	}
	var listings atomic.Int64
	r.w.setRepoHook(func(rel string) {
		var err error
		switch {
		case rel == strings.TrimSuffix(base, "/"):
			listings.Add(1)
		case rel != base+"objects/pack/"+old[len(old)-1]: // the last look at the old pack
		case listings.Load() == 1:
			push(repo)
			err = collection.Start()
			reached("refs-packed")
		case listings.Load() == 2:
			err = os.WriteFile(filepath.Join(steps, "repack"), nil, 0o644)
			reached("repacked")
		}
		if err != nil {
			t.Error(err)
		}
	})
	// Nothing reports a change after this: what the follower takes from
	// these listings is what it keeps.
	r.gitRecord(s)
	r.waitApplied("the push and the collection")
	r.w.setRepoHook(nil)
	if !fexists(filepath.Join(steps, "repacked")) {
		t.Fatalf("the collection did not run within the listings (%d)", listings.Load())
	}
	if err := collection.Wait(); err != nil {
		t.Errorf("the collection: %v", err)
	}
	if r.isPending(unit) {
		t.Error("the repository is still pending")
	}
	if out, err := command(r.fabs(base), "--git-dir=.", "fsck", "--full").CombinedOutput(); err != nil {
		t.Errorf("the follower counts a damaged repository as applied: %v\n%s", err, out)
	}
	if got := git(r.fabs(base), "--git-dir=.", "rev-parse", "refs/heads/main"); got != pushed {
		t.Errorf("main is %s on the follower, want the pushed %s", got, pushed)
	}
}
