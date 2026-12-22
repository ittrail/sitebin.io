//go:build unix

package ftp

import (
	"errors"
	"io"
	"os"
	"path/filepath"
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
