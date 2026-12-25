//go:build unix

package ftp

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/internal/fsx/fsxtest"
)

// A pipe or a socket a container left in its folder is not there for an FTP
// session: no command waits for it.
func TestFTPPassesPipesBy(t *testing.T) {
	dir := t.TempDir()
	q := newQuotaFs(dir, 1000, 10)
	if err := os.MkdirAll(filepath.Join(dir, "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "app", "index.js"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	pipe := fsxtest.Pipe(t, filepath.Join(dir, "app", "pipe"))
	fsxtest.Socket(t, filepath.Join(dir, "app", "sock"))
	pipes := []string{pipe}

	for _, name := range []string{"/app/pipe", "/app/sock"} {
		// RETR
		fsxtest.Within(t, "open "+name, pipes, func() {
			if f, err := q.OpenFile(name, os.O_RDONLY, 0o777); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("open %s = %v, want not there", name, err)
				if err == nil {
					f.Close()
				}
			}
		})
		// SIZE, MDTM, MLST
		if _, err := q.Stat(name); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("Stat(%s) = %v, want not there", name, err)
		}
	}
	// LIST, NLST
	fsxtest.Within(t, "list", pipes, func() {
		d, err := q.Open("/app")
		if err != nil {
			t.Error(err)
			return
		}
		defer d.Close()
		fis, err := d.Readdir(-1)
		if err != nil || len(fis) != 1 || fis[0].Name() != "index.js" {
			t.Errorf("the listing holds %v, %v; want index.js alone", fis, err)
		}
	})
	// One at a time, as a caller may ask: never an empty answer before the end.
	d, err := q.Open("/app")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	n := 0
	for {
		fis, err := d.Readdir(1)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil || len(fis) != 1 {
			t.Fatalf("Readdir(1) = %v, %v", fis, err)
		}
		n++
	}
	if n != 1 {
		t.Errorf("listed %d entries one by one, want 1", n)
	}
	// DELE takes one away.
	if err := q.Remove("/app/sock"); err != nil {
		t.Error(err)
	}
	if b, files, err := q.usage(); b != 2 || files != 1 || err != nil {
		t.Errorf("usage = %d, %d, %v", b, files, err)
	}
}

// Bytes in a folder nobody can read are not room for more.
func TestFTPAndAnUnreadableFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission bits do not bind root")
	}
	dir := t.TempDir()
	q := newQuotaFs(dir, 1000, 10)
	locked := filepath.Join(dir, "secret")
	if err := os.Mkdir(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "big.bin"), make([]byte, 1000), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	if f, err := q.Create("/new.txt"); err == nil {
		f.Close()
		t.Error("a transfer began though the session's use cannot be counted")
	}
	if err := q.RemoveAll("/secret"); err != nil {
		t.Errorf("RemoveAll = %v", err)
	}
	f, err := q.Create("/new.txt")
	if err != nil {
		t.Fatalf("Create after the folder is gone = %v", err)
	}
	f.Close()
}

// The root of a session is the site's own folder. Nobody could undo a mode
// that closes it, least of all the client that set it, so there is always
// read, write and search for the owner on it.
func TestFTPNeverClosesItsRoot(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	if err := os.Symlink("..", filepath.Join(dir, "app", "up")); err != nil {
		t.Fatal(err)
	}
	var wrote []string
	q := newQuotaFs(dir, 1000, 10)
	q.onWrite = func(action, path string) { wrote = append(wrote, action+" "+path) }
	modeOf := func() os.FileMode {
		t.Helper()
		fi, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		return fi.Mode().Perm()
	}
	for _, name := range []string{"/", "", "/.", "/app/up"} {
		for _, mode := range []os.FileMode{0, 0o077, 0o300, 0o500, 0o600, 0o644} {
			err := q.Chmod(name, mode)
			if err == nil || !strings.Contains(err.Error(), "700") || strings.Contains(err.Error(), dir) {
				t.Errorf("Chmod(%q, %04o) = %v, want an answer that names the mode it needs", name, mode, err)
			}
			if got := modeOf(); got != 0o755 {
				t.Errorf("Chmod(%q, %04o) left the root at %04o", name, mode, got)
				os.Chmod(dir, 0o755)
			}
		}
	}
	if len(wrote) != 0 {
		t.Errorf("a refused mode is on record as a change: %q", wrote)
	}
	for _, mode := range []os.FileMode{0o700, 0o750, 0o775, 0o755} {
		if err := q.Chmod("/", mode); err != nil || modeOf() != mode {
			t.Errorf("Chmod(/, %04o) = %v, the root is %04o", mode, err, modeOf())
		}
	}
	// Below the root a client may close what it likes, and open it again.
	for _, mode := range []os.FileMode{0, 0o755} {
		if err := q.Chmod("/app", mode); err != nil {
			t.Errorf("Chmod(/app, %04o) = %v", mode, err)
		}
	}
}
