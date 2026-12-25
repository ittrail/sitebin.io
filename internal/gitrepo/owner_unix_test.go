//go:build unix

package gitrepo

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// Root never reads a user's repository as root when it is told whose it is.
func TestOwnerRunsGitAsTheOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root can run git as somebody else")
	}
	// Not t.TempDir: its folders are closed to other users.
	base, err := os.MkdirTemp("", "gitrepo-owner-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(base)
	if err := os.Chmod(base, 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(base, "git")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho \"$(id -u) $(id -G)\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		owner *[2]int
		want  string
	}{{&[2]int{4711, 4712}, "4711 4712\n"}, {nil, "0 "}} {
		r, err := New(Options{Bin: bin, StateDir: filepath.Join(base, "state"), Owner: c.owner})
		if err != nil {
			t.Fatal(err)
		}
		out, _, err := r.run(context.Background(), base, 100, "whoami")
		if err != nil || len(out) < len(c.want) || string(out[:len(c.want)]) != c.want {
			t.Errorf("owner %v: git ran as %q, %v; want %q", c.owner, out, err, c.want)
		}
	}
}
