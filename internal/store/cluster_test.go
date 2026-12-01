package store

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// A second restore writes over the marker an earlier one left, in place:
// the marker is never gone in between, so a crash there cannot lose the
// news that the folder was restored.
func TestWriteClusterRestoredWritesOverTheMarker(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ClusterDir), 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, filepath.FromSlash(ClusterRestoredFile))
	if err := WriteClusterRestored(dir, time.Date(2026, 10, 1, 8, 0, 0, 0, time.FixedZone("CEST", 2*3600))); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != "2026-10-01T06:00:00Z\n" {
		t.Fatalf("marker = %q, want the time in UTC", b)
	}
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	// A second name of the marker's file: written over in place, it reads
	// the new marker; replaced by a new file, it keeps the old one.
	probe := filepath.Join(dir, "probe")
	if err := os.Link(p, probe); err != nil {
		t.Fatal(err)
	}
	if err := WriteClusterRestored(dir, time.Date(2026, 11, 23, 12, 30, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != "2026-11-23T12:30:00Z\n" {
		t.Errorf("marker = %q", b)
	}
	if b, _ := os.ReadFile(probe); string(b) != "2026-11-23T12:30:00Z\n" {
		t.Errorf("the marker's file still reads %q: it was replaced by a new file, not written over, and a crash in between leaves none", b)
	}
	if fi, err := os.Lstat(p); err != nil || (runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600) {
		t.Errorf("marker: %v %v, want mode 0600", fi, err)
	}
}

// A link at the marker's name is replaced by the marker, never written
// through.
func TestWriteClusterRestoredNeverWritesThroughALink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need elevation on windows")
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ClusterDir), 0o700); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, filepath.FromSlash(ClusterRestoredFile))
	if err := os.Symlink(victim, p); err != nil {
		t.Fatal(err)
	}
	if err := WriteClusterRestored(dir, time.Date(2026, 11, 23, 12, 30, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "outside" {
		t.Errorf("the link's target = %q: the marker was written through the link", b)
	}
	if fi, err := os.Lstat(p); err != nil || !fi.Mode().IsRegular() {
		t.Errorf("marker: %v %v, want a regular file", fi, err)
	}
}
