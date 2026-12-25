package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/internal/gitrepo"
	"github.com/ittrail/sitebin.io/internal/termtext"
)

// repoCheckTime bounds the look at all of a restored tree's repositories: a
// restore that is waited for does not wait for this longer. repoCheckEach
// bounds the look at one, so that a slow one does not take the time of all; a
// repository with a million files takes a second.
var (
	repoCheckTime = 5 * time.Minute
	repoCheckEach = time.Minute
)

// checkRestoredRepos looks whether every branch of the restored sites'
// repositories has its commits, and tells warn what the operator has to know.
// An archive that another tool read from the live data folder, or an older
// Sitebin wrote, can hold a repository with commits missing, and nobody would
// see it: the site is served from its files, and a push says "Everything
// up-to-date", because the branch names the commit that is missing.
//
// Only a repository of which something is proven to be missing is called
// damaged: the way to mend it is to delete it.
//
// git runs as owner (nil: as this process). It never fails a restore.
func checkRestoredRepos(root string, owner *[2]int, warn func(msg string)) {
	dirs, _ := filepath.Glob(filepath.Join(root, "sites", "*", "git"))
	var repos, without []string
	for _, dir := range dirs {
		if gitrepo.Exists(dir) {
			repos = append(repos, dir)
		} else if fi, err := os.Stat(filepath.Join(dir, "objects")); err == nil && fi.IsDir() {
			without = append(without, siteOfRepo(dir))
		}
	}
	if len(without) > 0 {
		warn(fmt.Sprintf("Sites without their Git repository, which the backup could not read whole: %s. The sites' files are not affected; push again from a clone.", someOf(without)))
	}
	if len(repos) == 0 {
		return
	}
	state, err := os.MkdirTemp("", "sitebin-git-*")
	if err == nil {
		defer os.RemoveAll(state)
		err = os.Chmod(state, 0o755) // for owner, too: it holds nothing
	}
	var git *gitrepo.Runner
	if err == nil {
		git, err = gitrepo.New(gitrepo.Options{StateDir: state, Owner: owner})
	}
	if errors.Is(err, gitrepo.ErrNoGit) {
		warn(fmt.Sprintf("Git repositories not checked: %d, because git is not installed here.", len(repos)))
		return
	}
	if err != nil {
		warn(fmt.Sprintf("Git repositories not checked: %d (%v).", len(repos), err))
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), repoCheckTime)
	defer cancel()
	var damaged, unchecked []string
	for i, dir := range repos {
		one, done := context.WithTimeout(ctx, repoCheckEach)
		err := git.Check(one, dir)
		done()
		if err == nil {
			continue
		}
		site := siteOfRepo(dir)
		damage := errors.Is(err, gitrepo.ErrDamaged)
		if ctx.Err() != nil && !damage {
			var late []string
			for _, dir := range repos[i:] {
				late = append(late, siteOfRepo(dir))
			}
			warn(fmt.Sprintf("Git repositories not checked, because the check of all may take %v at most: %s.", repoCheckTime, someOf(late)))
			break
		}
		fmt.Fprintf(os.Stderr, "%s/git: %s\n", site, termtext.Line(err.Error()))
		switch {
		case damage:
			damaged = append(damaged, site)
		case errors.Is(err, context.DeadlineExceeded):
			unchecked = append(unchecked, fmt.Sprintf("%s (it took longer than %v)", site, repoCheckEach))
		default:
			unchecked = append(unchecked, fmt.Sprintf("%s (%s)", site, whyNot(err)))
		}
	}
	if len(damaged) > 0 {
		warn(fmt.Sprintf("Damaged Git repositories, with commits or files missing: %s. The sites' files are not affected. A push does not repair a repository: delete it on the site's edit page, then push again from a complete clone.", someOf(damaged)))
	}
	if len(unchecked) > 0 {
		warn(fmt.Sprintf("Git repositories that could not be checked, which does not mean that they are damaged: %s.", someOf(unchecked)))
	}
}

// whyNot is err on one line, from where git says why it gave up.
func whyNot(err error) string {
	s := strings.Join(strings.Fields(err.Error()), " ")
	if i := strings.LastIndex(s, "fatal: "); i >= 0 {
		s = s[i:]
	}
	return strings.TrimRight(fmt.Sprintf("%.200s", s), ":")
}

// siteOfRepo is the site a repository belongs to, as sites/<id>.
func siteOfRepo(dir string) string { return "sites/" + filepath.Base(filepath.Dir(dir)) }

// someOf names the first of names and counts the rest.
func someOf(names []string) string {
	const most = 5
	if len(names) <= most {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(names[:most], ", "), len(names)-most)
}
