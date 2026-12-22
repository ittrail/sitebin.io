//go:build unix

package viewer

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ittrail/sitebin.io/internal/fsx/fsxtest"
)

// The file list offers files: a pipe, a socket or a link a container left in
// its folder is no entry of it, and none is opened.
func TestListLeavesOutPipesAndLinks(t *testing.T) {
	_, site := makeSite(t)
	app := filepath.Join(site.FilesDir(), "app")
	pipes := []string{fsxtest.Pipe(t, filepath.Join(app, "pipe.pdf")), fsxtest.Pipe(t, filepath.Join(site.FilesDir(), "root-pipe"))}
	fsxtest.Socket(t, filepath.Join(app, "sock"))
	if err := os.WriteFile(filepath.Join(app, "a.pdf"), []byte("%PDF"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a.pdf", filepath.Join(app, "link.pdf")); err != nil {
		t.Fatal(err)
	}
	fsxtest.Within(t, "Apply", pipes, func() {
		if _, err := Apply(site); err != nil {
			t.Errorf("Apply: %v", err)
		}
	})
	var got []string
	for _, f := range wrapperCfg(t, site).Files {
		got = append(got, f.Path)
	}
	if want := []string{"app/a.pdf", "notes.md", "report.pdf"}; !slices.Equal(got, want) {
		t.Errorf("the list offers %v, want %v", got, want)
	}
	fsxtest.Within(t, "Remove", []string{filepath.Join(site.FilesDir(), "_raw", "root-pipe")}, func() {
		if err := Remove(site); err != nil {
			t.Errorf("Remove: %v", err)
		}
	})
}

// A folder its owner is locked out of moves with the rest and stays closed.
// The list leaves out what is in it: the web server cannot read it either.
func TestAClosedFolderMovesAsItIs(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission bits do not bind root")
	}
	_, site := makeSite(t)
	shut := filepath.Join(site.FilesDir(), "shut")
	if err := os.Mkdir(shut, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shut, "a.pdf"), []byte("%PDF"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(shut, 0); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(site.FilesDir(), "_raw", "shut")
	t.Cleanup(func() { os.Chmod(shut, 0o755); os.Chmod(moved, 0o755) })
	closedAt := func(p string) {
		t.Helper()
		if fi, err := os.Lstat(p); err != nil || fi.Mode().Perm() != 0 {
			t.Errorf("the folder is %v, %v; want it closed", fi, err)
		}
	}
	for range 2 { // a second run finds it in place
		if _, err := Apply(site); err != nil {
			t.Fatalf("Apply: %v", err)
		}
		closedAt(moved)
	}
	var got []string
	for _, f := range wrapperCfg(t, site).Files {
		got = append(got, f.Path)
	}
	if want := []string{"notes.md", "report.pdf"}; !slices.Equal(got, want) {
		t.Errorf("the list offers %v, want %v", got, want)
	}
	if err := Remove(site); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	closedAt(shut)
}
