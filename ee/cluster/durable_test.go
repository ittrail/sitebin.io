//go:build ee

package cluster

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestNodeLockExcludes(t *testing.T) {
	dir := t.TempDir()
	entered := make(chan struct{})
	release := make(chan struct{})
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		_ = withNodeLock(dir, func() error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered
	second := make(chan struct{})
	go func() {
		_ = withNodeLock(dir, func() error {
			close(second)
			return nil
		})
	}()
	select {
	case <-second:
		t.Fatal("second lock entered while the first was held")
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	select {
	case <-second:
	case <-time.After(5 * time.Second):
		t.Fatal("second lock never entered after the first returned")
	}
	<-firstDone
}

func TestWriteDurableModes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX modes")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "a", "b", "f.json")
	if err := writeDurable(p, []byte("x")); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("file mode = %v, %v", fi, err)
	}
	di, err := os.Stat(filepath.Dir(p))
	if err != nil || di.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode = %v, %v", di, err)
	}
}

func TestWriteDurableReplaces(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x", "f")
	for _, v := range []string{"one", "two"} {
		if err := writeDurable(p, []byte(v)); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(p)
	if string(b) != "two" {
		t.Fatalf("got %q", b)
	}
	ents, _ := os.ReadDir(filepath.Dir(p))
	if len(ents) != 1 {
		t.Fatalf("temp file left behind: %v", ents)
	}
}
