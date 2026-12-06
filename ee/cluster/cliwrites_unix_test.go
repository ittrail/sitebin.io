//go:build ee && unix

package cluster

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/internal/store"
)

// A writing command run as root (a backup hook beside the snapshots agent,
// or docker exec -u 0) leaves what it creates in the node's cluster folder to
// that folder's owner, the container's user: the server drains the change
// note and a switchover opens the CLI lock as that user, and a node that
// cannot list its inbox does not start once it is no longer the writer.
func TestCLIWritesAsRootLeavesItsFilesToTheNodesUser(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root, as such a command runs")
	}
	dir := t.TempDir()
	if _, err := Init(dir, initOpts()); err != nil {
		t.Fatal(err)
	}
	if err := filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return os.Lchown(p, 4321, 4322)
	}); err != nil {
		t.Fatal(err)
	}
	w, err := CLIWrites(dir)
	if err != nil || w.Observe == nil || w.Finish == nil {
		t.Fatalf("CLIWrites on the writer = %v, %v, %v", w.Observe != nil, w.Finish != nil, err)
	}
	w.Observe(store.UnitBackupMark, true)
	if err := w.Finish(); err != nil {
		t.Fatal(err)
	}
	inbox := filepath.Join(dir, filepath.FromSlash(units.InboxDir))
	paths := []string{abs(dir, CLILockFile), inbox}
	for _, e := range inboxNames(t, dir) {
		paths = append(paths, filepath.Join(inbox, e.Name()))
	}
	if len(paths) != 3 {
		t.Fatalf("%d change notes, want 1", len(paths)-2)
	}
	for _, p := range paths {
		fi, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		st := fi.Sys().(*syscall.Stat_t)
		if st.Uid != 4321 || st.Gid != 4322 {
			rel, _ := filepath.Rel(dir, p)
			t.Errorf("%s is owned by %d:%d, want 4321:4322, the cluster folder's owner", filepath.ToSlash(rel), st.Uid, st.Gid)
		}
	}
}
