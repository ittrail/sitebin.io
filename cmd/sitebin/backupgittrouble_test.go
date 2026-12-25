package main

import (
	"archive/tar"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/gitrepo"
	"github.com/ittrail/sitebin.io/internal/store"
)

// One push renames a branch, as a customer does: feature/x goes and feature
// comes, so a folder of refs/heads is a file from one moment to the next.
func (g *gitSite) rename(from, to string) {
	g.t.Helper()
	g.git(g.clone, "push", "-q", g.repo, ":refs/heads/"+from, "HEAD:refs/heads/"+to)
	g.note()
}

// A folder of branches that becomes a branch while the repository is listed
// costs another reading, not the backup of the instance.
func TestBackupOfARenamedBranch(t *testing.T) {
	for _, at := range []string{"refs/heads/feature", "refs/heads/feature/x"} {
		t.Run("after the look at "+at, func(t *testing.T) {
			g := newGitSite(t)
			g.push()
			g.git(g.clone, "push", "-q", g.repo, "HEAD:refs/heads/feature/x", "HEAD:refs/heads/feature/y")
			g.git(g.clone, "push", "-q", g.repo, ":refs/heads/feature/y")
			g.note()
			renamed := false
			afterRepoLook = func(rel string) {
				if rel == repoRel+"/"+at && !renamed {
					renamed = true
					g.rename("feature/x", "feature")
				}
			}
			t.Cleanup(func() { afterRepoLook = nil })
			restored, mark := g.backUp()
			if !renamed {
				t.Fatal("the branch was not renamed")
			}
			g.checkWhole(restored)
			if mark.Skipped != 0 {
				t.Errorf("%d entries skipped", mark.Skipped)
			}
		})
	}
}

// The same with nothing arranged: branches are renamed by one push after
// another while the backup reads many of them.
func TestBackupBesideRenamedBranches(t *testing.T) {
	g := newGitSite(t)
	g.push()
	g.git(g.clone, "push", "-q", g.repo, "HEAD:refs/heads/feature/x")
	commit := g.git(g.clone, "rev-parse", "HEAD")
	for i := range 6000 { // so many that a push lands while they are listed
		p := filepath.Join(g.repo, "refs", "heads", "build", fmt.Sprint(i))
		if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o755), os.WriteFile(p, []byte(commit+"\n"), 0o644)); err != nil {
			t.Fatal(err)
		}
	}
	stop, ended := make(chan struct{}), make(chan int)
	go func() {
		n := 0
		defer func() { ended <- n }()
		for from, to := "feature/x", "feature"; ; from, to = to, from {
			select {
			case <-stop:
				return
			default:
			}
			if out, err := tryGit(g.clone, "push", "-q", g.repo, ":refs/heads/"+from, "HEAD:refs/heads/"+to); err != nil {
				t.Errorf("push: %v\n%s", err, out)
				return
			}
			n++
		}
	}()
	pause, repeats := repoPause, repoRepeats
	repoPause, repoRepeats = func(int) time.Duration { return 0 }, 2*time.Second
	t.Cleanup(func() { repoPause, repoRepeats = pause, repeats })
	const backups = 5
	for range backups {
		if err := backupData(g.root, os.DevNull); err != nil {
			t.Errorf("the backup of the instance failed: %v", err)
		}
	}
	close(stop)
	if n := <-ended; n < backups {
		t.Errorf("only %d pushes beside %d backups", n, backups)
	}
}

// Git takes a branch in any encoding, so its folder can have a name that is
// not UTF-8.
func TestBackupOfABranchThatIsNotUTF8(t *testing.T) {
	g := newGitSite(t)
	g.push()
	g.git(g.clone, "push", "-q", g.repo, "HEAD:refs/heads/caf\xe9/cr\xe8me")
	g.note()
	restored, mark := g.backUp()
	g.checkWhole(restored)
	if mark.Skipped != 0 {
		t.Errorf("%d entries skipped", mark.Skipped)
	}
}

// unreadable makes every read of the repository's files whose path contains
// part fail, while the files stay as they are: a broken disk.
func (g *gitSite) unreadable(part string) {
	g.t.Helper()
	real := openForBackup
	openForBackup = func(r *os.Root, name string) (*os.File, error) {
		if !strings.Contains(name, part) {
			return real(r, name)
		}
		p := filepath.Join(g.root, filepath.FromSlash(name))
		if err := os.Chmod(p, 0o644); err != nil {
			g.t.Error(err)
		}
		return os.OpenFile(p, os.O_WRONLY, 0) // which cannot be read
	}
	g.t.Cleanup(func() { openForBackup = real })
}

// What cannot be read of a repository costs the backup this repository, by
// name, and nothing else; it does not come back half.
func TestBackupOfARepositoryThatCannotBeRead(t *testing.T) {
	pause := repoPause
	repoPause = func(int) time.Duration { return 0 }
	t.Cleanup(func() { repoPause = pause })
	for name, tc := range map[string]struct {
		prepare func(g *gitSite)
		part    string
	}{
		"a branch": {part: "refs/heads/main"},
		"a pack":   {part: ".pack"},
		"a large pack": {part: ".pack", prepare: func(g *gitSite) {
			noise := make([]byte, 2*heldInMemory)
			for i, x := 0, uint32(1); i < len(noise); i++ {
				x = x*1664525 + 1013904223
				noise[i] = byte(x >> 24)
			}
			if err := os.WriteFile(filepath.Join(g.clone, "noise"), noise, 0o644); err != nil {
				g.t.Fatal(err)
			}
		}},
		"large packed refs": {part: "packed-refs", prepare: func(g *gitSite) {
			var in strings.Builder
			commit := strings.Repeat("0", 40)
			if out, err := tryGit(g.repo, "--git-dir=.", "rev-parse", "main"); err == nil {
				commit = out
			}
			in.WriteString("# pack-refs with: peeled fully-peeled sorted \n")
			for i := range 6000 {
				fmt.Fprintf(&in, "%s refs/tags/%05d\n", commit, i)
			}
			if err := os.WriteFile(filepath.Join(g.repo, "packed-refs"), []byte(in.String()), 0o644); err != nil {
				g.t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGitSite(t)
			g.push()
			if tc.prepare != nil {
				tc.prepare(g)
				g.push()
			}
			g.unreadable(tc.part)
			var restored string
			var mark store.BackupMark
			log := stderrWhile(t, func() { restored, mark = g.backUp() })
			if mark.Skipped != 1 || strings.Count(log, "skipped "+repoRel+": it could not be read (") != 1 {
				t.Errorf("%d entries skipped, want 1 named once:\n%s", mark.Skipped, log)
			}
			repo := filepath.Join(restored, filepath.FromSlash(repoRel))
			if gitrepo.Exists(repo) {
				t.Error("the restored site has a repository")
			}
			if _, err := os.Stat(filepath.Join(restored, "sites", "zzz", "meta.json")); err != nil {
				t.Errorf("another site: %v", err)
			}
			// As the server does it at the next push.
			g.git(repo, "init", "-q", "--bare", ".")
			g.git(g.clone, "push", "-q", repo, "HEAD:refs/heads/main")
			g.git(repo, "--git-dir=.", "fsck", "--connectivity-only", "--no-dangling")
		})
	}
}

// The operator learns of a repository that is missing from the backup by name,
// and that it was missing from the one before.
func TestBackupNotesTheSitesWithoutTheirRepository(t *testing.T) {
	pause := repoPause
	repoPause = func(int) time.Duration { return 0 }
	t.Cleanup(func() { repoPause = pause })
	g := newGitSite(t)
	g.push()
	g.unreadable("refs/heads/main")
	backUp := func() (mark store.BackupMark, log string) {
		log = stderrWhile(t, func() { _, mark = g.backUp() })
		return mark, log
	}
	first, log := backUp()
	if len(first.NoRepository) != 1 || first.NoRepository[0].Site != "abc" || !first.NoRepository[0].Since.Equal(first.At) || !strings.HasPrefix(first.NoRepository[0].Why, "it could not be read (") {
		t.Fatalf("note %+v", first)
	}
	if !strings.Contains(log, "\nsites/abc is in this backup without its Git repository: it could not be read (") {
		t.Errorf("the backup said:\n%s", log)
	}
	second, log := backUp()
	if len(second.NoRepository) != 1 || !second.NoRepository[0].Since.Equal(first.At) {
		t.Errorf("the second note %+v, want the gap since %v", second, first.At)
	}
	if !strings.Contains(log, "\nsites/abc is in this backup AGAIN without its Git repository, in no backup since "+first.At.Format("2006-01-02 15:04 UTC")) {
		t.Errorf("the second backup said:\n%s", log)
	}
	openForBackup = openInRoot
	if third, _ := backUp(); len(third.NoRepository) != 0 || third.Skipped != 0 {
		t.Errorf("once it can be read again: %+v", third)
	}
}

// Only the archive's own errors end the backup: one that cannot be written
// must not count as done.
func TestBackupStopsWhenTheArchiveCannotBeWritten(t *testing.T) {
	g := newGitSite(t)
	g.push()
	r, err := os.OpenRoot(g.root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	size := 0
	for size < 200<<10 { // past every entry of the small repository
		a := &archiver{root: g.root, tw: tar.NewWriter(&fullDisk{room: size})}
		err := a.addRepo(r, repoRel)
		if err == nil {
			break
		}
		if !errors.Is(err, errFull) || a.skipped != 0 {
			t.Fatalf("room for %d bytes: %v, %d skipped, want the disk's error", size, err, a.skipped)
		}
		size += 1000
	}
	if size < 5000 || size >= 200<<10 {
		t.Errorf("the archive was whole with %d bytes", size)
	}
}

// A repository that never rests holds the backup up for a while, not for
// twenty readings of whatever length.
func TestBackupGivesUpARepositoryInTime(t *testing.T) {
	repeats, pause := repoRepeats, repoPause
	repoRepeats, repoPause = 0, func(int) time.Duration { return 0 }
	t.Cleanup(func() { repoRepeats, repoPause = repeats, pause })
	g := newGitSite(t)
	g.push()
	n := 0
	afterRepoLook = func(rel string) {
		if rel == repoRel+"/HEAD" {
			n++
			if err := os.WriteFile(filepath.Join(g.repo, "description"), []byte(strings.Repeat("x", n)), 0o644); err != nil {
				t.Error(err)
			}
		}
	}
	t.Cleanup(func() { afterRepoLook = nil })
	if _, mark := g.backUp(); len(mark.NoRepository) != 1 || mark.NoRepository[0].Why != "it changed during each of 3 readings" {
		t.Errorf("note %+v", mark)
	}
}

// fullDisk takes room bytes and then fails, as a disk does that is full.
type fullDisk struct{ room int }

var errFull = errors.New("no space left on device")

func (d *fullDisk) Write(p []byte) (int, error) {
	if d.room -= len(p); d.room < 0 {
		return 0, errFull
	}
	return len(p), nil
}
