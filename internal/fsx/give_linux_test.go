package fsx

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/ittrail/sitebin.io/internal/fsx/fsxtest"
)

// What root made in a tree can be removed once its folders are given to who
// owns the rest, and nothing outside the tree changes hands.
func TestGiveFolders(t *testing.T) {
	asRoot := fsxtest.AsUser(t)
	dir, root := tree(t, map[string]string{"app/src/index.js": "x", "closed/a/b": "x"})
	outside := t.TempDir()
	uid := os.Geteuid()
	deep := "app/src" + strings.Repeat("/d", MaxDepth+8)
	at := func(p string) string { return filepath.Join(dir, filepath.FromSlash(p)) }
	asRoot(func() {
		if err := errors.Join(
			os.MkdirAll(at("app/var/data"), 0o755),
			os.WriteFile(at("app/var/f"), []byte("x"), 0o600),
			os.MkdirAll(at("closed/a/roots/in"), 0o700),
			os.MkdirAll(at(deep), 0o755),
			os.Mkdir(filepath.Join(outside, "roots"), 0o755),
			os.Symlink(filepath.Join(outside, "roots"), at("app/var/link")),
			unix.Mkfifo(at("app/pipe"), 0o600),
		); err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(func() { asRoot(func() { os.RemoveAll(dir); os.RemoveAll(outside) }) })
	if err := os.Chmod(at("closed"), 0); err != nil {
		t.Fatal(err)
	}
	if err := RemoveAll(root, "app"); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("removing what root made = %v, want refused", err)
	}

	var n int
	var err error
	asRoot(func() { n, err = GiveFolders(root, uid, uid) })
	// app/var, app/var/data, closed/a/roots, its in, and the deep ones.
	if want := 4 + MaxDepth + 8; err != nil || n != want {
		t.Fatalf("GiveFolders = %d, %v, want %d", n, err, want)
	}
	asRoot(func() { n, err = GiveFolders(root, uid, uid) })
	if err != nil || n != 0 {
		t.Errorf("the second time = %d, %v, want nothing to give", n, err)
	}
	var st unix.Stat_t
	if err := unix.Stat(filepath.Join(outside, "roots"), &st); err != nil || st.Uid != 0 {
		t.Errorf("the folder behind the link belongs to %d now (%v)", st.Uid, err)
	}
	if fi, err := os.Lstat(at("closed")); err != nil || fi.Mode().Perm() != 0 {
		t.Errorf("a closed folder is %v now (%v)", fi.Mode(), err)
	}
	for _, p := range []string{"app", "closed"} {
		if err := RemoveAll(root, p); err != nil {
			t.Errorf("removing %s afterwards = %v", p, err)
		}
	}
}
