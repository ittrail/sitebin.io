//go:build ee && unix

package cluster

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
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

// A writing command run as root refuses to write through a node or inbox
// folder that is a symbolic link, or into one that belongs to another user:
// the node's user could point root's write somewhere else and own what it
// leaves there. It names the folder, writes nothing there or behind the
// link, and removes nothing.
func TestCLIWritesAsRootRefusesALinkedOrForeignFolder(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root, as such a command runs")
	}
	// setup is a writer's data folder owned by 4321:4322, as the container's
	// user owns it, with the folder rel then changed by edit.
	setup := func(t *testing.T, rel string, edit func(p string)) string {
		t.Helper()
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
		edit(filepath.Join(dir, filepath.FromSlash(rel)))
		return dir
	}
	// linkTo makes p a link to the folder target, moving p's folder there
	// first when it exists.
	linkTo := func(t *testing.T, p, target string) {
		t.Helper()
		if _, err := os.Lstat(p); err == nil {
			if err := os.Rename(p, target); err != nil {
				t.Fatal(err)
			}
		} else if err := os.Mkdir(target, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
	}
	names := func(t *testing.T, dir string) []string {
		t.Helper()
		es, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range es {
			out = append(out, e.Name())
		}
		return out
	}
	isLink := func(t *testing.T, p string) {
		t.Helper()
		if fi, err := os.Lstat(p); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Errorf("%s is no longer the link (%v)", p, err)
		}
	}
	finish := func(dir string) error {
		w, err := CLIWrites(dir)
		if err != nil {
			return err
		}
		w.Observe(store.UnitBackupMark, true)
		return w.Finish()
	}

	t.Run("the node folder is a link", func(t *testing.T) {
		var node, behind string
		dir := setup(t, NodeDir, func(p string) {
			node, behind = p, p+"-elsewhere"
			linkTo(t, p, behind)
		})
		before := names(t, behind)
		_, err := CLIWrites(dir)
		if err == nil || !strings.Contains(err.Error(), node+" is a symbolic link") {
			t.Fatalf("CLIWrites = %v, want a refusal naming %s as a link", err, node)
		}
		isLink(t, node)
		if after := names(t, behind); len(after) != len(before) {
			t.Errorf("the folder behind the link went from %q to %q", before, after)
		}
	})
	t.Run("the inbox folder is a link", func(t *testing.T) {
		var inbox, behind string
		dir := setup(t, units.InboxDir, func(p string) {
			inbox, behind = p, filepath.Join(t.TempDir(), "elsewhere")
			linkTo(t, p, behind)
		})
		err := finish(dir)
		if err == nil || !strings.Contains(err.Error(), inbox+" is a symbolic link") {
			t.Fatalf("Finish = %v, want a refusal naming %s as a link", err, inbox)
		}
		isLink(t, inbox)
		if got := names(t, behind); len(got) != 0 {
			t.Errorf("the folder behind the link holds %q, want nothing", got)
		}
	})
	t.Run("the inbox folder belongs to another user", func(t *testing.T) {
		var inbox string
		dir := setup(t, units.InboxDir, func(p string) {
			inbox = p
			if err := os.MkdirAll(p, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Lchown(p, 5555, 5555); err != nil {
				t.Fatal(err)
			}
		})
		err := finish(dir)
		if err == nil || !strings.Contains(err.Error(), inbox+" belongs to uid 5555, not to uid 4321") {
			t.Fatalf("Finish = %v, want a refusal naming %s and its owner", err, inbox)
		}
		if got := names(t, inbox); len(got) != 0 {
			t.Errorf("the inbox folder holds %q, want nothing", got)
		}
		fi, err := os.Lstat(inbox)
		if err != nil {
			t.Fatal(err)
		}
		if st := fi.Sys().(*syscall.Stat_t); st.Uid != 5555 {
			t.Errorf("the inbox folder now belongs to uid %d, want it left at 5555", st.Uid)
		}
	})
}
