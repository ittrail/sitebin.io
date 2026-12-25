//go:build windows

package store

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

const junctionPage = "<h1>hi</h1>"

// junctionPair makes a site folder holding index.html inside a folder called
// name, and returns it with a free link path beside it.
func junctionPair(t *testing.T, name string) (target, link string) {
	t.Helper()
	parent := filepath.Join(t.TempDir(), name)
	target = filepath.Join(parent, "site")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "index.html"), []byte(junctionPage), 0o644); err != nil {
		t.Fatal(err)
	}
	return target, filepath.Join(parent, "link")
}

// requireJunctionTo checks that link is a link, not a real folder, that it
// names target, and that the target's page reads through it.
func requireJunctionTo(t *testing.T, link, target string) {
	t.Helper()
	fi, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if realDir(fi) || !linkLike(fi.Mode()) {
		t.Fatalf("%s is no link: mode %v", link, fi.Mode())
	}
	got, err := os.Readlink(link)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Clean(got) != filepath.Clean(target) {
		t.Fatalf("the link names %q, want %q", got, target)
	}
	b, err := os.ReadFile(filepath.Join(link, "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != junctionPage {
		t.Fatalf("read through the link: %q", b)
	}
}

// A junction is made without a shell: with no cmd.exe to be found, the link
// is still made and reads through to its target.
func TestJunctionNeedsNoShell(t *testing.T) {
	target, link := junctionPair(t, "plain")
	t.Setenv("PATH", "")
	t.Setenv("ComSpec", "")
	if err := makeJunction(link, target); err != nil {
		t.Fatal(err)
	}
	requireJunctionTo(t, link, target)
}

// A junction takes any folder name Windows allows, also the characters a
// command line splits on or expands.
func TestJunctionTakesAnyFolderName(t *testing.T) {
	for _, name := range []string{"a,b", "c=d", "e;f", "g&h", "p%PATH%q", "caret^x", "sp ace", "(round)"} {
		target, link := junctionPair(t, name)
		if err := makeJunction(link, target); err != nil {
			t.Errorf("folder %q: %v", name, err)
			continue
		}
		requireJunctionTo(t, link, target)
	}
}

// A junction may come before its target, as a follower can place an index
// entry before the site it names: it is made dangling and reads through once
// the target is there.
func TestJunctionBeforeItsTarget(t *testing.T) {
	parent := t.TempDir()
	target, link := filepath.Join(parent, "later"), filepath.Join(parent, "link")
	if err := makeJunction(link, target); err != nil {
		t.Fatal(err)
	}
	if !linkDangling(link) {
		t.Fatal("a link to a missing folder is not dangling")
	}
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "index.html"), []byte(junctionPage), 0o644); err != nil {
		t.Fatal(err)
	}
	requireJunctionTo(t, link, target)
}

// Removing a junction removes the link alone; its target keeps its files.
func TestJunctionRemovedLeavesItsTarget(t *testing.T) {
	target, link := junctionPair(t, "removed")
	if err := makeJunction(link, target); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(link); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the link is still there: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, "index.html")); err != nil {
		t.Fatalf("the target lost its page: %v", err)
	}
}

// A junction never replaces an entry already at its path: the call fails and
// the folder there keeps what it holds.
func TestJunctionOverAnEntryFails(t *testing.T) {
	target, link := junctionPair(t, "taken")
	if err := os.Mkdir(link, 0o755); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(link, "keep.txt")
	if err := os.WriteFile(keep, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := makeJunction(link, target); err == nil {
		t.Fatal("a junction was made over a folder")
	}
	if b, err := os.ReadFile(keep); err != nil || string(b) != "mine" {
		t.Fatalf("the folder lost its file: %q, %v", b, err)
	}
}
