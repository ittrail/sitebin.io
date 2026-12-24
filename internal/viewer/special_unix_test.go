//go:build unix

package viewer

import (
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/ittrail/sitebin.io/internal/fsx/fsxtest"
	"github.com/ittrail/sitebin.io/internal/store"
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

// A page that cannot be written in full, on a full disk say, is not there at
// all: a part of one would pass for a start page of the owner's own. A page
// that is there already stays whole.
func TestThePageIsWrittenInFullOrNotAtAll(t *testing.T) {
	// In a process of its own: the limit holds for the whole of it, and the go
	// command's log of the files a test opens has to be written, too.
	const own = "SITEBIN_TEST_NO_ROOM"
	if os.Getenv(own) == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestThePageIsWrittenInFullOrNotAtAll$", "-test.v")
		cmd.Env = append(os.Environ(), own+"=1")
		if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "--- PASS") {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	signal.Ignore(syscall.SIGXFSZ)
	defer signal.Reset(syscall.SIGXFSZ)
	var was syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &was); err != nil {
		t.Fatal(err)
	}
	noRoom := func(site *store.Site) error {
		few := was
		few.Cur = 100
		if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &few); err != nil {
			t.Fatal(err)
		}
		defer syscall.Setrlimit(syscall.RLIMIT_FSIZE, &was)
		_, err := Apply(site)
		return err
	}
	s, site := makeSite(t)
	page := filepath.Join(site.FilesDir(), "index.html")
	left := func() []string {
		m, err := filepath.Glob(filepath.Join(s.Root(), "tmp", "*"))
		if err != nil {
			t.Fatal(err)
		}
		return m
	}

	if err := noRoom(site); err == nil {
		t.Fatal("a page went onto a full disk")
	}
	if b, err := os.ReadFile(page); !os.IsNotExist(err) {
		t.Errorf("a part of the page is there: %q, %v", b, err)
	}
	if l := left(); len(l) != 0 {
		t.Errorf("left in tmp/: %v", l)
	}

	if _, err := Apply(site); err != nil {
		t.Fatal(err)
	}
	whole, err := os.ReadFile(page)
	if err != nil {
		t.Fatal(err)
	}
	if err := noRoom(site); err == nil {
		t.Fatal("a page went onto a full disk")
	}
	if b, err := os.ReadFile(page); string(b) != string(whole) {
		t.Errorf("the page that was there is %q now, %v", b, err)
	}
	if l := left(); len(l) != 0 {
		t.Errorf("left in tmp/: %v", l)
	}
}
