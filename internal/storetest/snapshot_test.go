package storetest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, p, body string, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func TestTakeAndDiff(t *testing.T) {
	m := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	build := func(dir, bytes string, mtime time.Time, target string) {
		write(t, filepath.Join(dir, "a/one.txt"), bytes, m)
		write(t, filepath.Join(dir, "a/two.txt"), "same", mtime)
		write(t, filepath.Join(dir, "skipme/x.txt"), bytes, m)
		if err := os.Symlink(target, filepath.Join(dir, "a/link")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
	}
	d1, d2 := t.TempDir(), t.TempDir()
	build(d1, "abc", m, "t1")
	build(d2, "abd", m.Add(time.Second), "t2")

	s1, s2 := Take(t, d1, Options{}), Take(t, d2, Options{})
	// a byte in two files, one mtime, one link target
	if diff := Diff(s1, s2); len(diff) != 4 {
		t.Fatalf("want 4 lines, got %d: %v", len(diff), diff)
	}
	// With the folder holding the second byte difference hidden: three.
	skip := Options{Skip: func(rel string, isDir bool) bool { return isDir && rel == "skipme" }}
	hidden1, hidden2 := Take(t, d1, skip), Take(t, d2, skip)
	diff := Diff(hidden1, hidden2)
	if len(diff) != 3 {
		t.Fatalf("want 3 lines with skipme hidden, got %d: %v", len(diff), diff)
	}
	if len(hidden1) >= len(s1) {
		t.Fatalf("Skip hid nothing")
	}
	for _, l := range diff {
		if strings.Contains(l, "skipme") {
			t.Fatalf("skipped folder reported: %s", l)
		}
	}
	// Link renders the target as given.
	lo := Options{Link: func(rel, target string) string { return "L:" + rel + ":" + target }}
	if got := Take(t, d1, lo)["a/link"].Target; got != "L:a/link:t1" {
		t.Fatalf("Link form = %q", got)
	}
	if d := Diff(s1, Take(t, d1, Options{})); len(d) != 0 {
		t.Fatalf("same tree differs: %v", d)
	}
}
