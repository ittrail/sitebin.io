package gitrepo

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckFindsAMissingObject(t *testing.T) {
	NeedGit(t)
	r, dir := newBare(t)
	ctx := context.Background()
	if err := r.Check(ctx, dir); err != nil {
		t.Errorf("an empty repository: %v", err)
	}
	gitOut(t, r, dir, "hash-object", "-w", "-t", "tree", os.DevNull) // the empty tree, which git knows without one
	sha := commitEmpty(t, r, dir)
	gitOut(t, r, dir, "update-ref", "refs/heads/main", sha)
	if err := r.Check(ctx, dir); err != nil {
		t.Errorf("a whole repository: %v", err)
	}
	if err := os.Remove(filepath.Join(dir, "objects", sha[:2], sha[2:])); err != nil {
		t.Fatal(err)
	}
	if err := r.Check(ctx, dir); !errors.Is(err, ErrDamaged) {
		t.Errorf("without its commit: %v, want ErrDamaged", err)
	}
}

// packedRepo is a bare repository whose main branch has its commit in the one
// pack there is; it returns that pack's path without its ending.
func packedRepo(t *testing.T) (r *Runner, dir, pack string) {
	t.Helper()
	NeedGit(t)
	r, dir = newBare(t)
	gitOut(t, r, dir, "hash-object", "-w", "-t", "tree", os.DevNull)
	gitOut(t, r, dir, "update-ref", "refs/heads/main", commitEmpty(t, r, dir))
	gitOut(t, r, dir, "repack", "-adq")
	all, _ := filepath.Glob(filepath.Join(dir, "objects", "pack", "*.idx"))
	if len(all) != 1 {
		t.Fatalf("indexes %v", all)
	}
	return r, dir, strings.TrimSuffix(all[0], ".idx")
}

// rewrite gives the file at path, which git made read-only, the content
// change makes of it.
func rewrite(t *testing.T, path string, change func([]byte) []byte) {
	t.Helper()
	old, err := os.ReadFile(path)
	if err == nil {
		err = errors.Join(os.Chmod(path, 0o644), os.WriteFile(path, change(old), 0o644))
	}
	if err != nil {
		t.Fatal(err)
	}
}

// Files that git writes anew from the objects prove nothing about them. Git
// says of some of these that commits are missing, and which ones it does that
// for differs between its versions.
func TestCheckOfARepositoryWithABrokenIndex(t *testing.T) {
	for name, harm := range map[string]func(t *testing.T, pack string){
		"zeros in its place": func(t *testing.T, pack string) {
			rewrite(t, pack+".idx", func([]byte) []byte { return make([]byte, 100) })
		},
		"empty": func(t *testing.T, pack string) {
			rewrite(t, pack+".idx", func([]byte) []byte { return nil })
		},
		"cut short": func(t *testing.T, pack string) {
			rewrite(t, pack+".idx", func(b []byte) []byte { return b[:len(b)-30] })
		},
		// The header and the size are right, the objects' names are not: git
		// finds none of them.
		"wrong names in it": func(t *testing.T, pack string) {
			rewrite(t, pack+".idx", func(b []byte) []byte {
				const names, size = 8 + 256*4, 20 // two objects
				b[names+size-1] ^= 1
				b[names+2*size-1] ^= 1
				return b
			})
		},
		"missing": func(t *testing.T, pack string) {
			if err := os.Remove(pack + ".idx"); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, dir, pack := packedRepo(t)
			harm(t, pack)
			if err := r.Check(context.Background(), dir); err == nil || errors.Is(err, ErrDamaged) {
				t.Errorf("a broken index beside a whole pack: %v, want an error that is no damage", err)
			}
		})
	}
}

// A pack that is gone, or lost a part of itself, took objects with it.
func TestCheckFindsABrokenPack(t *testing.T) {
	for name, harm := range map[string]func(t *testing.T, pack string){
		"gone with its index": func(t *testing.T, pack string) {
			if err := errors.Join(os.Remove(pack+".pack"), os.Remove(pack+".idx")); err != nil {
				t.Fatal(err)
			}
		},
		"gone, its index is left": func(t *testing.T, pack string) {
			if err := os.Remove(pack + ".pack"); err != nil {
				t.Fatal(err)
			}
		},
		"cut short": func(t *testing.T, pack string) {
			rewrite(t, pack+".pack", func(b []byte) []byte { return b[:40] })
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, dir, pack := packedRepo(t)
			if err := r.Check(context.Background(), dir); err != nil {
				t.Fatalf("before: %v", err)
			}
			harm(t, pack)
			if err := r.Check(context.Background(), dir); !errors.Is(err, ErrDamaged) {
				t.Errorf("%v, want ErrDamaged", err)
			}
		})
	}
}

// A check that could not run says nothing about the repository.
func TestCheckThatCouldNotRunIsNoDamage(t *testing.T) {
	NeedGit(t)
	r, dir := newBare(t)
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if err := r.Check(ended, dir); err == nil || errors.Is(err, ErrDamaged) {
		t.Errorf("with its time up: %v", err)
	}
	if err := r.Check(context.Background(), filepath.Join(dir, "gone")); err == nil || errors.Is(err, ErrDamaged) {
		t.Errorf("a folder that is not there: %v", err)
	}
}
