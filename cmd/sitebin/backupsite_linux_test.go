package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// A process that holds a lease on its file and never gives it up keeps this
// file out of the backup, and nothing else.
func TestBackupGoesOnPastALease(t *testing.T) {
	root := twoSites(t)
	f, err := os.OpenFile(filepath.Join(root, "sites", "abc", "files", "b", "data.db"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := unix.FcntlInt(f.Fd(), unix.F_SETLEASE, unix.F_WRLCK); err != nil {
		t.Skip("no leases here:", err)
	}
	said, got := backedUp(t, root, 3)
	if _, ok := got["sites/abc/files/b/data.db"]; ok || !strings.Contains(said, "skipped sites/abc/files/b/data.db: ") {
		t.Errorf("in the archive %v; the backup said:\n%s", ok, said)
	}
}
