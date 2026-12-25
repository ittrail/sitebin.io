package main

import (
	"archive/tar"
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/gitrepo"
)

// damagedArchive is a plain tar of a data folder, as a tool that copies the
// live folder leaves it, with a whole repository in sites/abc, an empty one,
// one without its newest commit and one without an older commit.
func damagedArchive(t *testing.T) []byte {
	t.Helper()
	g := newGitSite(t)
	var packs []string // one for each push, the oldest first
	for range 3 {
		g.push()
		all, err := filepath.Glob(filepath.Join(g.repo, "objects", "pack", "*.pack"))
		if err != nil || len(all) != len(packs)+1 {
			t.Fatalf("packs %v, %v", all, err)
		}
		for _, p := range all {
			if !slices.Contains(packs, p) {
				packs = append(packs, p)
				break
			}
		}
	}
	for id, lost := range map[string]string{"newest": packs[2], "older": packs[0]} {
		dir := filepath.Join(g.root, "sites", id, "git")
		if err := os.CopyFS(dir, os.DirFS(g.repo)); err != nil {
			t.Fatal(err)
		}
		parts, _ := filepath.Glob(filepath.Join(dir, "objects", "pack", strings.TrimSuffix(filepath.Base(lost), "pack")+"*"))
		if len(parts) < 2 {
			t.Fatalf("%s has the parts %v", lost, parts)
		}
		for _, p := range parts {
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
		}
	}
	empty := filepath.Join(g.root, "sites", "empty", "git")
	if err := os.MkdirAll(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	g.git(empty, "init", "-q", "--bare", ".")
	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	if err := tw.AddFS(os.DirFS(g.root)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// restoreWarnings restores the archive through the agent's Extract and
// answers the warnings its result shows.
func restoreWarnings(t *testing.T, archive []byte) []string {
	t.Helper()
	withProvider(t, nil)
	s, err := parseAgent([]string{"-data", t.TempDir(), "-source", "dir", "-dir", t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	warnings, err := s.cfg.Extract(filepath.Join(t.TempDir(), "incoming"), bytes.NewReader(archive))
	if err != nil {
		t.Fatalf("a damaged repository stopped the restore: %v", err)
	}
	return warnings
}

// A restored repository that lacks what its branches need is named: the site
// looks right without it, and a push says "Everything up-to-date".
func TestRestoreNamesDamagedRepositories(t *testing.T) {
	archive := damagedArchive(t)
	warnings := restoreWarnings(t, archive)
	if len(warnings) != 1 || !strings.Contains(warnings[0], ": sites/newest, sites/older. ") || !strings.Contains(warnings[0], "delete it on the site's edit page") {
		t.Errorf("warnings: %q, want one that names newest and older and says what to do", warnings)
	}

	// The command says the same.
	file := filepath.Join(t.TempDir(), "backup.tar")
	if err := os.WriteFile(file, archive, 0o644); err != nil {
		t.Fatal(err)
	}
	if said := stderrWhile(t, func() {
		if err := restoreData(t.TempDir(), file); err != nil {
			t.Error(err)
		}
	}); !strings.Contains(said, warnings[0]) {
		t.Errorf("sitebin restore said:\n%s\nwant %q in it", said, warnings[0])
	}
}

// Where git is missing (the agent runs on the host), or the time is up, the
// result says that nothing was checked, never that all is well.
func TestRestoreSaysWhatItCouldNotCheck(t *testing.T) {
	archive := damagedArchive(t)
	t.Run("the time is up", func(t *testing.T) {
		was := repoCheckTime
		repoCheckTime = time.Nanosecond
		defer func() { repoCheckTime = was }()
		w := restoreWarnings(t, archive)
		if len(w) != 1 || w[0] != "Git repositories not checked, because the check of all may take 1ns at most: sites/abc, sites/empty, sites/newest, sites/older." {
			t.Errorf("warnings: %q", w)
		}
	})
	t.Run("no git", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		w := restoreWarnings(t, archive)
		if len(w) != 1 || w[0] != "Git repositories not checked: 4, because git is not installed here." {
			t.Errorf("warnings: %q", w)
		}
	})
}

// standInGit puts a script in git's place for the check. $REAL is git.
func standInGit(t *testing.T, script string) {
	t.Helper()
	real := gitrepo.NeedGit(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\nREAL="+real+"\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func repoWarnings(root string) (warnings []string) {
	checkRestoredRepos(root, nil, func(msg string) { warnings = append(warnings, msg) })
	return warnings
}

// A repository is called damaged, and its owner told to delete it, only when
// something in it is proven to be missing.
func TestRestoreCallsNoWholeRepositoryDamaged(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(t *testing.T, g *gitSite)
		want    string // in the only warning; "" for no warning
	}{
		"git is killed": {want: "sites/abc (gitrepo: git fsck: signal: killed).", prepare: func(t *testing.T, g *gitSite) {
			standInGit(t, "kill -9 $$\n")
		}},
		"git does not know the format": {want: "sites/abc (fatal: unknown repository extension found: fromlatergit).", prepare: func(t *testing.T, g *gitSite) {
			g.git(g.repo, "--git-dir=.", "config", "core.repositoryformatversion", "1")
			g.git(g.repo, "--git-dir=.", "config", "extensions.fromLaterGit", "1")
		}},
		"the commit-graph is older than the packs": {prepare: func(t *testing.T, g *gitSite) {
			graph := filepath.Join(g.repo, "objects", "info", "commit-graph")
			g.git(g.repo, "--git-dir=.", "gc", "-q", "--prune=now")
			old, err := os.ReadFile(graph)
			if err != nil {
				t.Fatal(err)
			}
			g.git(g.clone, "commit", "-q", "--amend", "-m", "in place of the last one")
			g.git(g.clone, "push", "-q", "--force", g.repo, "HEAD:refs/heads/main", ":refs/heads/topic/1")
			g.git(g.repo, "--git-dir=.", "gc", "-q", "--prune=now")
			if err := errors.Join(os.Remove(graph), os.WriteFile(graph, old, 0o444)); err != nil {
				t.Fatal(err)
			}
			if out, err := tryGit(g.repo, "--git-dir=.", "fsck", "--connectivity-only"); err == nil {
				t.Fatalf("git has nothing against the old commit-graph:\n%s", out)
			}
		}},
		"a pack's index is broken": {want: "sites/abc (", prepare: func(t *testing.T, g *gitSite) {
			all, _ := filepath.Glob(filepath.Join(g.repo, "objects", "pack", "*.idx"))
			for _, p := range all {
				if err := errors.Join(os.Chmod(p, 0o644), os.WriteFile(p, make([]byte, 100), 0o644)); err != nil {
					t.Fatal(err)
				}
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGitSite(t)
			g.push()
			tc.prepare(t, g)
			w := repoWarnings(g.root)
			switch {
			case strings.Contains(strings.Join(w, " "), "delete"):
				t.Errorf("the restore says to delete a whole repository: %q", w)
			case tc.want == "" && len(w) != 0:
				t.Errorf("warnings: %q, want none", w)
			case tc.want != "" && (len(w) != 1 || !strings.Contains(w[0], tc.want) || !strings.Contains(w[0], "does not mean that they are damaged")):
				t.Errorf("warnings: %q, want one with %q", w, tc.want)
			}
		})
	}
}

// One slow repository takes its own time, not that of the others.
func TestRestoreChecksTheOthersBesideASlowRepository(t *testing.T) {
	g := newGitSite(t)
	g.push()
	for _, id := range []string{"b1", "b2"} {
		if err := os.CopyFS(filepath.Join(g.root, "sites", id, "git"), os.DirFS(g.repo)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(filepath.Join(g.root, "sites", "b2", "git", "refs", "heads", "main")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(g.root, "sites", "b2", "git", "refs", "heads", "main"), []byte(strings.Repeat("1", 40)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	was := repoCheckEach
	repoCheckEach = 2 * time.Second
	defer func() { repoCheckEach = was }()
	standInGit(t, "case $GIT_DIR in */sites/abc/git) exec sleep 60;; esac\nexec $REAL \"$@\"\n")
	w := repoWarnings(g.root)
	if len(w) != 2 || !strings.Contains(w[0], "missing: sites/b2. ") || !strings.HasSuffix(w[1], ": sites/abc (it took longer than 2s).") {
		t.Errorf("warnings: %q, want b2 damaged and abc not checked", w)
	}
}

func TestSomeOf(t *testing.T) {
	names := []string{"a", "b", "c", "d", "e", "f", "g"}
	if got := someOf(names[:5]); got != "a, b, c, d, e" {
		t.Errorf("five: %q", got)
	}
	if got := someOf(names); got != "a, b, c, d, e and 2 more" {
		t.Errorf("seven: %q", got)
	}
}
