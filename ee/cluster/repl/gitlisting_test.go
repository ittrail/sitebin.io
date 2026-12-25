//go:build ee

package repl

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/store"
)

// repoAt reads and writes a repository's files below a data folder.
type repoAt string

func (r repoAt) read(rel string) string {
	b, _ := os.ReadFile(filepath.Join(string(r), filepath.FromSlash(rel)))
	return string(b)
}

func (r repoAt) has(rel string) bool {
	return fexists(filepath.Join(string(r), filepath.FromSlash(rel)))
}

// put writes rel beside its place and renames it in, as git does.
func (r repoAt) put(rel, content string) error {
	p := filepath.Join(string(r), filepath.FromSlash(rel))
	if err := os.WriteFile(p+".lock", []byte(content), 0o644); err != nil {
		return err
	}
	return os.Rename(p+".lock", p)
}

func (r repoAt) remove(rels ...string) error {
	var errs []error
	for _, rel := range rels {
		errs = append(errs, os.Remove(filepath.Join(string(r), filepath.FromSlash(rel))))
	}
	return errors.Join(errs...)
}

// The branch main and the packs of the tests' repository.
const (
	looseRef   = "refs/heads/main"
	packedRefs = "packed-refs"
	pack0      = "objects/pack/pack-0.pack"
	pack1      = "objects/pack/pack-1.pack"
	pack2      = "objects/pack/pack-2.pack"
)

var (
	oldCommit = strings.Repeat("a", 40) // in the packs 0 and 1 together, or in pack 2
	newCommit = strings.Repeat("e", 40) // in pack 2
)

// broken says what git would miss in the repository, or "".
func (r repoAt) broken() string {
	main := strings.TrimSpace(r.read(looseRef))
	if main == "" {
		main, _, _ = strings.Cut(r.read(packedRefs), " "+looseRef+"\n")
	}
	switch main {
	case oldCommit:
		if !r.has(pack2) && !(r.has(pack0) && r.has(pack1)) {
			return "main names a commit whose packs are not there"
		}
	case newCommit:
		if !r.has(pack2) {
			return "main names a commit that is not there"
		}
	default:
		return "there is no branch main"
	}
	return ""
}

// gitRecord makes a push's record, which has the follower ask for the
// repository.
func (r *frig) gitRecord(g *store.Site) {
	r.t.Helper()
	end, err := r.root.Store.BeginGitWrite(g, nil)
	mustDo(r.t, err)
	now := time.Now()
	mustDo(r.t, os.Chtimes(filepath.Join(g.GitDir(), "HEAD"), now, now))
	end()
}

func (r *frig) isPending(unit string) bool {
	return slices.ContainsFunc(r.f.Progress().Pending, func(p PendingUnit) bool { return p.Unit == unit })
}

// Git writes into a repository while the writer lists it, in an order that
// keeps it whole at every moment. A listing that takes one part from before
// a change and another from after it shows a repository that never was: a
// branch in neither place, a branch without its commit, no pack at all. A
// follower never counts a repository as applied from such a listing, not
// even for as long as the push or the collection goes on: a node promoted
// meanwhile would have reported that it held everything.
func TestARepositoryListedDuringAGitWriteIsWhole(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		at   string // the path the listing reaches when git's next step lands
		step func(repo repoAt) error
	}{
		{"a collection packs the refs", "refs", func(repo repoAt) error {
			return errors.Join(repo.put(packedRefs, oldCommit+" "+looseRef+"\n"), repo.remove(looseRef))
		}},
		{"a push moves the branch", "refs", func(repo repoAt) error {
			return errors.Join(repo.put(pack2, "the new commit"), repo.put(looseRef, newCommit+"\n"))
		}},
		{"a collection replaces the packs", pack0, func(repo repoAt) error {
			return errors.Join(repo.put(pack2, "everything"), repo.remove(pack0, pack1))
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
			g := r.site("git")
			unit, base := store.SiteGitUnit(g.ViewID), "sites/"+g.ViewID+"/git/"
			there, here := repoAt(r.wabs(base)), repoAt(r.fabs(base))
			mustDo(t, there.put(pack0, "half of it"))
			r.runSynced()
			if b := here.broken(); b != "" {
				t.Fatalf("the follower starts with a broken repository: %s", b)
			}

			reached := make(chan func(), 1) // the end of the push or collection
			var once sync.Once
			r.w.setRepoHook(func(rel string) {
				if rel != base+c.at {
					return
				}
				once.Do(func() {
					end, err := r.root.Store.BeginGitWrite(g, nil)
					if err != nil {
						t.Error(err)
						end = func() {}
					}
					if err := c.step(there); err != nil {
						t.Error(err)
					}
					reached <- end
				})
			})
			r.gitRecord(g)
			var end func()
			select {
			case end = <-reached:
			case <-time.After(loadedWait):
				t.Fatal("the writer never listed the repository")
			}
			// Git goes on: nothing reports the change yet.
			for until := time.Now().Add(2 * time.Second); r.isPending(unit) && time.Now().Before(until); {
				time.Sleep(5 * time.Millisecond)
			}
			if b := here.broken(); b != "" && !r.isPending(unit) {
				t.Errorf("the follower counts the repository as applied, and %s", b)
			}
			end()
			r.waitApplied("the end of git's write")
			if b := here.broken(); b != "" {
				t.Errorf("after the end: %s", b)
			}
		})
	}
}

// A repository that changes under every listing is not answered from any of
// them: the writer says BUSY, the follower asks again without counting a
// failure, and the unit stays pending until the repository rests.
func TestARepositoryThatKeepsChangingStaysPending(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
	r.runSynced()
	g := r.site("git")
	unit, base := store.SiteGitUnit(g.ViewID), "sites/"+g.ViewID+"/git/"
	there, here := repoAt(r.wabs(base)), repoAt(r.fabs(base))
	var moving atomic.Bool
	moving.Store(true)
	began := time.Now()
	var n atomic.Int64
	r.w.setRepoHook(func(rel string) {
		if rel != base+"refs" || !moving.Load() {
			return
		}
		// Another time for every write: two within one tick of the file
		// system's clock would look alike.
		at := began.Add(time.Duration(n.Add(1)) * time.Second)
		if err := errors.Join(there.put("refs/heads/next", oldCommit+"\n"), os.Chtimes(r.wabs(base+"refs/heads/next"), at, at)); err != nil {
			t.Error(err)
		}
	})
	asked, again := r.more(of(ManifestPath, unit), 1), r.more(of(ManifestPath, unit), 2)
	r.gitRecord(g)
	waitUntil(t, loadedWait, "the follower to ask again, or to be done", func() bool { return again() || asked() && !r.isPending(unit) })
	if !r.isPending(unit) {
		t.Error("the repository counts as applied while it still changed under every listing")
	}
	if here.has("refs/heads/next") {
		t.Error("the follower took over a listing that never held")
	}
	moving.Store(false)
	r.waitApplied("the repository at rest")
	if got, want := here.read("refs/heads/next"), there.read("refs/heads/next"); got == "" || got != want {
		t.Errorf("refs/heads/next is %q, want %q", got, want)
	}
	if logs := r.flogs.String(); strings.Contains(logs, "could not be applied") {
		t.Errorf("the follower counted BUSY as a failure:\n%s", logs)
	}
}
