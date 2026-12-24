package gitrepo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

// A few kilobytes of folders that name the same folder again and again spell
// out to a billion files. The commit view and the ZIP refuse such a tree
// instead of spelling it out.
func TestATreeNamingItselfIsNotSpelledOut(t *testing.T) {
	r, dir := newBare(t)
	in := func(stdin string, args ...string) string {
		t.Helper()
		cmd := r.command(context.Background(), dir, args...)
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	// Three levels of 60 names: 219,660 files and folders, which a git that
	// does spell them out survives.
	level := func(kind, sha string) string {
		var b strings.Builder
		for i := range 60 {
			fmt.Fprintf(&b, "%s %s\tname-%04d\n", kind, sha, i)
		}
		return in(b.String(), "mktree")
	}
	wide := level("100644 blob", in("x\n", "hash-object", "-w", "--stdin"))
	for range 2 {
		wide = level("040000 tree", wide)
	}
	small := in("100644 blob "+in("y\n", "hash-object", "-w", "--stdin")+"\ta.txt\n", "mktree")
	commit := func(tree string, parents ...string) string {
		args := []string{"-c", "user.name=a", "-c", "user.email=a@example.com", "commit-tree", "-m", "subject"}
		for _, p := range parents {
			args = append(args, "-p", p)
		}
		return in("", append(args, tree)...)
	}
	root := commit(wide)
	removed := commit(small, root)
	after := commit(small, removed)

	for name, sha := range map[string]string{"the commit that adds it": root, "the commit that removes it": removed} {
		start := time.Now()
		d, err := r.Commit(context.Background(), dir, sha)
		if err != nil || d.Subject != "subject" || !d.FilesTruncated || d.Files == nil || len(d.Files) != 0 {
			t.Errorf("%s: %d files, truncated %v, %v", name, len(d.Files), d.FilesTruncated, err)
		}
		if took := time.Since(start); took > 10*time.Second {
			t.Errorf("%s took %v", name, took)
		}
	}
	if err := r.Archive(context.Background(), dir, root, io.Discard); !errors.Is(err, ErrTooManyFiles) {
		t.Errorf("the ZIP of it: %v, want ErrTooManyFiles", err)
	}
	if d, err := r.Commit(context.Background(), dir, after); err != nil || d.FilesTruncated {
		t.Errorf("a commit after it: %+v, %v", d, err)
	}
	if err := r.Archive(context.Background(), dir, removed, io.Discard); err != nil {
		t.Errorf("the ZIP of a small tree: %v", err)
	}
}

// Who wrote a commit and why is read without looking at its files: the bound
// on them is checked only after that. Here a folder of the commit is not in
// the repository, so a git that looks at the files fails.
func TestACommitsHeaderIsReadWithoutItsFiles(t *testing.T) {
	r, dir := newBare(t)
	in := func(stdin string, args ...string) string {
		t.Helper()
		cmd := r.command(context.Background(), dir, args...)
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	commit := func(tree string, parents ...string) string {
		args := []string{"-c", "user.name=a", "-c", "user.email=a@example.com", "commit-tree", "-m", "subject"}
		for _, p := range parents {
			args = append(args, "-p", p)
		}
		return in("", append(args, tree)...)
	}
	gone := in("040000 tree "+strings.Repeat("1", 40)+"\tgone\n", "mktree", "--missing")
	small := in("100644 blob "+in("y\n", "hash-object", "-w", "--stdin")+"\ta.txt\n", "mktree")
	root := commit(gone)
	for name, sha := range map[string]string{"the first commit": root, "a commit after it": commit(small, root)} {
		d, err := r.Commit(context.Background(), dir, sha)
		if err == nil {
			t.Errorf("%s: no error, though its files cannot be read", name)
		}
		if d.SHA != sha || d.Subject != "subject" || d.Author != "a" {
			t.Errorf("%s: header %+v, %v", name, d, err)
		}
	}
}
