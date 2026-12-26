package main

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/gitrepo"
	"github.com/ittrail/sitebin.io/internal/store"
)

// gitSite is a data folder with one site, whose repository a clone pushes to
// while the test backs the folder up.
type gitSite struct {
	t      *testing.T
	root   string // the data folder
	repo   string // <root>/sites/abc/git
	clone  string
	n      int
	states map[string]bool // what every push and collection left: refs(repo)
}

const repoRel = "sites/abc/git"

func newGitSite(t *testing.T) *gitSite {
	t.Helper()
	gitrepo.NeedGit(t)
	if runtime.GOOS == "windows" {
		t.Skip("git cannot replace or remove a file another process reads there; the image runs Linux")
	}
	g := &gitSite{t: t, root: t.TempDir(), clone: t.TempDir(), states: map[string]bool{}}
	g.repo = filepath.Join(g.root, "sites", "abc", "git")
	writeTree(t, g.root, map[string]string{
		"sites/abc/meta.json":        `{"id":"abc"}`,
		"sites/abc/files/index.html": "page",
		"sites/zzz/meta.json":        `{"id":"zzz"}`,
	})
	g.init(g.repo)
	g.git(g.clone, "init", "-q")
	return g
}

// init makes an empty repository at repo, as the server does for a push.
func (g *gitSite) init(repo string) {
	g.t.Helper()
	if err := os.MkdirAll(repo, 0o755); err != nil {
		g.t.Fatal(err)
	}
	g.git(repo, "init", "-q", "--bare", ".")
	// As the server has it: a push is kept as the pack it came in.
	g.git(repo, "--git-dir=.", "config", "transfer.unpackLimit", "1")
	// And no maintenance after a push: it would pack and remove files of its
	// own accord, in the background, while a test reads, harms or removes them.
	g.git(repo, "--git-dir=.", "config", "receive.autogc", "false")
}

// tryGit runs git in dir.
func tryGit(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{
		"-c", "user.name=T", "-c", "user.email=t@example.com", "-c", "init.defaultBranch=main", "-c", "gc.auto=0", "-c", "maintenance.auto=false",
	}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (g *gitSite) git(dir string, args ...string) string {
	g.t.Helper()
	out, err := tryGit(dir, args...)
	if err != nil {
		g.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

// refs is every ref with its commit: a repository's state, for the tests.
func refs(repo string) (string, error) {
	return tryGit(repo, "--git-dir=.", "for-each-ref", "--format=%(refname) %(objectname)")
}

func (g *gitSite) note() {
	g.t.Helper()
	s, err := refs(g.repo)
	if err != nil {
		g.t.Fatalf("refs: %v\n%s", err, s)
	}
	g.states[s] = true
}

// push adds a commit and pushes it to main and to a branch of its own.
func (g *gitSite) push() {
	g.t.Helper()
	g.n++
	if err := os.WriteFile(filepath.Join(g.clone, "page.txt"), []byte(strings.Repeat(fmt.Sprintln("state", g.n), 200)), 0o644); err != nil {
		g.t.Fatal(err)
	}
	g.git(g.clone, "add", ".")
	g.git(g.clone, "commit", "-q", "-m", fmt.Sprint("commit ", g.n))
	g.git(g.clone, "push", "-q", "--atomic", g.repo, "HEAD:refs/heads/main", fmt.Sprintf("HEAD:refs/heads/topic/%d", g.n))
	g.note()
}

// collect is the sweep's collection: one pack, and the refs in packed-refs.
func (g *gitSite) collect() {
	g.t.Helper()
	g.git(g.repo, "--git-dir=.", "gc", "-q")
	g.note()
}

// whenOpened runs step once, as the backup opens the first file whose path
// contains part — after it opened it, so that the backup goes on with it.
func whenOpened(t *testing.T, part string, step func()) (reached func() bool) {
	t.Helper()
	real, done := openForBackup, false
	openForBackup = func(r *os.Root, name string) (*os.File, error) {
		f, err := real(r, name)
		if !done && strings.Contains(name, part) {
			done = true
			step()
		}
		return f, err
	}
	t.Cleanup(func() { openForBackup = real })
	return func() bool { return done }
}

// backUp writes the data folder's archive, restores it and returns the
// restored folder with the note the backup left.
func (g *gitSite) backUp() (restored string, mark store.BackupMark) {
	g.t.Helper()
	archive := filepath.Join(g.t.TempDir(), "backup.tar.gz")
	if err := backupData(g.root, archive); err != nil {
		g.t.Fatalf("backup: %v", err)
	}
	mark, ok, err := store.ReadBackupMark(g.root)
	if err != nil || !ok {
		g.t.Fatalf("the backup left no note: %v", err)
	}
	restored = g.t.TempDir()
	if err := restoreData(restored, archive); err != nil {
		g.t.Fatalf("restore: %v", err)
	}
	return restored, mark
}

// checkWhole fails unless the restored repository is one of the states the
// pushes and collections left, with everything its branches need.
func (g *gitSite) checkWhole(restored string) {
	g.t.Helper()
	repo := filepath.Join(restored, filepath.FromSlash(repoRel))
	got, err := refs(repo)
	if err != nil || !g.states[got] {
		g.t.Errorf("the restored branches are no state the repository was in (%v):\n%s\nstates: %d", err, got, len(g.states))
	}
	if out, err := tryGit(repo, "--git-dir=.", "fsck", "--full", "--strict", "--no-dangling"); err != nil {
		g.t.Errorf("the restored repository is damaged: %v\n%s", err, out)
	}
	if t := g.t; !t.Failed() {
		// It takes the next push: nothing of a running push or collection,
		// a lock say, came along.
		if out, err := tryGit(g.clone, "push", "-q", repo, "HEAD:refs/heads/main", "HEAD:refs/heads/after"); err != nil {
			t.Errorf("the restored repository takes no push: %v\n%s", err, out)
		}
	}
}

// A push or a collection that lands while the backup reads the repository
// leaves the archive with the repository as it was at one moment.
func TestBackupHoldsARepositoryInOneState(t *testing.T) {
	type step struct {
		name string
		run  func(g *gitSite)
	}
	push := step{"a push", func(g *gitSite) { g.push() }}
	collect := step{"a collection", func(g *gitSite) { g.collect() }}
	both := step{"a push and a collection", func(g *gitSite) { g.push(); g.collect() }}
	forced := step{"a rewritten history", func(g *gitSite) {
		g.git(g.clone, "commit", "-q", "--amend", "-m", "again")
		g.git(g.clone, "push", "-q", "--force", g.repo, "HEAD:refs/heads/main")
		g.note()
		g.git(g.repo, "--git-dir=.", "gc", "-q", "--prune=now")
	}}
	for _, at := range []string{"/git/HEAD", ".idx", ".pack", "/git/packed-refs", "/git/refs/heads/main", "/git/refs/heads/topic/"} {
		for _, s := range []step{push, collect, both, forced} {
			t.Run(s.name+" at "+at, func(t *testing.T) {
				g := newGitSite(t)
				g.push()
				g.git(g.repo, "--git-dir=.", "pack-refs", "--all")
				g.push()
				g.push()
				reached := whenOpened(t, at, func() { s.run(g) })
				restored, mark := g.backUp()
				if !reached() {
					t.Fatalf("the backup never opened a file named %s", at)
				}
				g.checkWhole(restored)
				if mark.Skipped != 0 {
					t.Errorf("%d entries skipped", mark.Skipped)
				}
			})
		}
	}
}

// Every file the backup opens may be the one a push or a collection lands on.
func TestBackupHoldsARepositoryInOneStateWhileItKeepsChanging(t *testing.T) {
	g := newGitSite(t)
	g.push()
	g.push()
	real, left := openForBackup, 6
	openForBackup = func(r *os.Root, name string) (*os.File, error) {
		f, err := real(r, name)
		if left > 0 && strings.HasPrefix(name, repoRel+"/") {
			if left--; left%2 == 0 {
				g.collect()
			} else {
				g.push()
			}
		}
		return f, err
	}
	t.Cleanup(func() { openForBackup = real })
	restored, mark := g.backUp()
	if left != 0 {
		t.Fatalf("%d changes did not happen", left)
	}
	g.checkWhole(restored)
	if mark.Skipped != 0 {
		t.Errorf("%d entries skipped", mark.Skipped)
	}
}

// What a push that is still running has written so far stays out: a lock
// would refuse every push to the restored repository.
func TestBackupLeavesOutWhatGitIsStillWriting(t *testing.T) {
	g := newGitSite(t)
	g.push()
	for _, rel := range []string{"packed-refs.lock", "HEAD.lock", "refs/heads/main.lock", "objects/tmp_objdir-incoming-x/pack/tmp_pack_x", "objects/pack/tmp_pack_y", "objects/pack/.tmp-1-pack-z.pack"} {
		p := filepath.Join(g.repo, filepath.FromSlash(rel))
		if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o755), os.WriteFile(p, []byte("half"), 0o644)); err != nil {
			t.Fatal(err)
		}
	}
	restored, _ := g.backUp()
	for name := range treeEntries(t, restored, func(string) bool { return false }) {
		if strings.HasSuffix(name, ".lock") || strings.Contains(name, "tmp") {
			t.Errorf("%s is in the archive", name)
		}
	}
	g.checkWhole(restored)
}

// A repository that changes under every reading is named and counted, like
// any other entry a backup could not hold, and everything else is there. What
// is left of it is no repository, so nobody takes it for one, and the next
// push makes it anew.
func TestBackupNamesARepositoryThatNeverRests(t *testing.T) {
	g := newGitSite(t)
	g.push()
	pause := repoPause
	repoPause = func(int) time.Duration { return 0 }
	t.Cleanup(func() { repoPause = pause })
	real, n := openForBackup, 0
	openForBackup = func(r *os.Root, name string) (*os.File, error) {
		if name == repoRel+"/HEAD" { // once in each reading
			n++
			if err := os.WriteFile(filepath.Join(g.repo, "description"), bytes.Repeat([]byte("x"), n), 0o644); err != nil {
				t.Error(err)
			}
		}
		return real(r, name)
	}
	t.Cleanup(func() { openForBackup = real })
	var restored string
	var mark store.BackupMark
	log := stderrWhile(t, func() { restored, mark = g.backUp() })
	if n != repoReads {
		t.Errorf("read %d times, want %d", n, repoReads)
	}
	if mark.Skipped != 1 || strings.Count(log, "skipped "+repoRel+": ") != 1 {
		t.Errorf("%d entries skipped, want 1 named once:\n%s", mark.Skipped, log)
	}
	if !strings.Contains(log, "Sites without their Git repository, which the backup could not read whole: sites/abc.") {
		t.Errorf("the restore does not say that the repository is missing:\n%s", log)
	}
	repo := filepath.Join(restored, filepath.FromSlash(repoRel))
	if gitrepo.Exists(repo) {
		t.Error("the restored site has a repository")
	}
	for _, rel := range []string{"sites/abc/meta.json", "sites/abc/files/index.html", "sites/zzz/meta.json"} {
		if _, err := os.Stat(filepath.Join(restored, filepath.FromSlash(rel))); err != nil {
			t.Error(err)
		}
	}
	g.init(repo)
	g.git(g.clone, "push", "-q", repo, "HEAD:refs/heads/main")
	g.git(repo, "--git-dir=.", "fsck", "--full", "--strict")
}

// A repository deleted while it is read is gone, not incomplete.
func TestBackupOfARepositoryDeletedMeanwhile(t *testing.T) {
	g := newGitSite(t)
	g.push()
	whenOpened(t, ".pack", func() {
		if err := os.RemoveAll(g.repo); err != nil {
			t.Error(err)
		}
	})
	restored, mark := g.backUp()
	if mark.Skipped != 0 {
		t.Errorf("%d entries skipped", mark.Skipped)
	}
	if gitrepo.Exists(filepath.Join(restored, filepath.FromSlash(repoRel))) {
		t.Error("the restored site has a repository")
	}
}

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

// pausedCollection is a collection of the site's repository that waits before
// its repack: reached waits until it got to a step, repack lets it go on.
func (g *gitSite) pausedCollection() (start func(), reached func(step string), repack func(), wait func()) {
	g.t.Helper()
	bin := gitrepo.NeedGit(g.t)
	fake, steps := g.t.TempDir(), g.t.TempDir()
	if err := os.WriteFile(filepath.Join(fake, "git"), []byte(pausedRepack), 0o755); err != nil {
		g.t.Fatal(err)
	}
	cmd := exec.Command(bin, "--git-dir=.", "gc", "-q", "--prune=now")
	cmd.Dir = g.repo
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_EXEC_PATH="+fake, "PATH="+fake+":"+os.Getenv("PATH"), "REAL_GIT="+bin, "STEPS="+steps)
	step := func(name string) string { return filepath.Join(steps, name) }
	start = func() {
		if err := cmd.Start(); err != nil {
			g.t.Fatal(err)
		}
	}
	reached = func(name string) {
		for until := time.Now().Add(time.Minute); ; time.Sleep(5 * time.Millisecond) {
			if _, err := os.Stat(step(name)); err == nil {
				return
			}
			if time.Now().After(until) {
				g.t.Fatalf("the collection never got to %s", name)
			}
		}
	}
	repack = func() {
		if err := os.WriteFile(step("repack"), nil, 0o644); err != nil {
			g.t.Fatal(err)
		}
	}
	wait = func() {
		if err := cmd.Wait(); err != nil {
			g.t.Errorf("the collection: %v", err)
		}
	}
	return start, reached, repack, wait
}

// packs are the names of the files of a repository's packs.
func packs(repo string) []string {
	all, _ := filepath.Glob(filepath.Join(repo, "objects", "pack", "pack-*"))
	for i := range all {
		all[i] = filepath.Base(all[i])
	}
	slices.Sort(all)
	return all
}

// A push and a collection land across the two looks at the repository so that
// the push's pack is in neither: the first has read the names in objects/pack
// when it lands, and the collection has taken it away when the second looks at
// it. The branch, which names the push's commit, is in both.
func TestBackupSeesAPackThatComesAndGoes(t *testing.T) {
	g := newGitSite(t)
	g.push()
	g.git(g.repo, "--git-dir=.", "gc", "-q", "--prune=now")
	old := packs(g.repo)
	// The next push's pack must come after the old one in the listing. A pack
	// is named after its content, so a copy shows where it will.
	for tries := 0; ; tries++ {
		if tries > 200 {
			t.Skip("the first pack's name is one of the last there are: no other sorts after it") // about once in 200 runs
		}
		g.git(g.clone, "commit", "-q", "--allow-empty", "-m", fmt.Sprint("try ", tries))
		probe := filepath.Join(t.TempDir(), "git")
		if err := os.CopyFS(probe, os.DirFS(g.repo)); err != nil {
			t.Fatal(err)
		}
		g.git(g.clone, "push", "-q", probe, "HEAD:refs/heads/main")
		if now := packs(probe); len(now) > len(old) && slices.Equal(now[:len(old)], old) {
			break
		}
	}
	start, reached, repack, wait := g.pausedCollection()
	looks := 0
	afterRepoLook = func(rel string) {
		if rel != repoRel+"/objects/pack/"+old[len(old)-1] {
			return
		}
		switch looks++; looks {
		case 1:
			g.git(g.clone, "push", "-q", g.repo, "HEAD:refs/heads/main")
			g.note()
			start()
			reached("refs-packed")
		case 2:
			repack()
			reached("repacked")
		}
	}
	t.Cleanup(func() { afterRepoLook = nil })
	restored, mark := g.backUp()
	wait()
	if looks < 2 {
		t.Fatalf("%d looks at the old pack, want both", looks)
	}
	g.checkWhole(restored)
	if mark.Skipped != 0 {
		t.Errorf("%d entries skipped", mark.Skipped)
	}
}

// A backup in the middle of a collection holds the repository whole, and not
// the note that keeps a second collection from starting.
func TestBackupInTheMiddleOfACollection(t *testing.T) {
	g := newGitSite(t)
	g.push()
	g.push()
	start, reached, repack, wait := g.pausedCollection()
	start()
	reached("refs-packed")
	if _, err := os.Stat(filepath.Join(g.repo, "gc.pid")); err != nil {
		t.Fatalf("this git leaves no gc.pid while it collects, which the backup reads as a change: %v", err)
	}
	g.note()
	restored, mark := g.backUp()
	repack()
	wait()
	if mark.Skipped != 0 {
		t.Errorf("%d entries skipped", mark.Skipped)
	}
	if out, err := tryGit(filepath.Join(restored, filepath.FromSlash(repoRel)), "--git-dir=.", "gc", "-q"); err != nil {
		t.Errorf("the restored repository cannot be collected: %v\n%s", err, out)
	}
	g.checkWhole(restored)
}

// No entry is in the archive twice, however often the repository was read.
func TestBackupWritesEveryFileOfARepositoryOnce(t *testing.T) {
	g := newGitSite(t)
	g.push()
	g.push()
	whenOpened(t, ".pack", func() { g.push(); g.collect() })
	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	r, err := os.OpenRoot(g.root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := (&archiver{root: g.root, tw: tw}).addRepo(r, repoRel); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for tr := tar.NewReader(&out); ; {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if seen[h.Name]++; seen[h.Name] == 2 {
			t.Errorf("%s is in the archive twice", h.Name)
		}
	}
	if len(seen) == 0 {
		t.Error("nothing was archived")
	}
}

// stderrWhile is what fn writes to stderr.
func stderrWhile(t *testing.T, fn func()) string {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	real := os.Stderr
	os.Stderr = f
	defer func() { os.Stderr = real }()
	fn()
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
