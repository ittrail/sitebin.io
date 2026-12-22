package ftp

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ittrail/sitebin.io/internal/fsx/fsxtest"
)

// A link out of the site swapped in for a folder leads the count of an FTP
// session's use nowhere.
func TestFTPUsageOfSwappedFolders(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "app", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "app", "sub", "x"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "big"), make([]byte, 1000), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "app", "zlink")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	q := newQuotaFs(dir, 1000, 10)
	fsxtest.Swapped(t, "usage", filepath.Join(dir, "app", "sub"), link, func() {
		// Twice when the folder moves from the first name to the second
		// while the walk is between them.
		if b, files, err := q.usage(); b > 2 || files > 2 || err != nil {
			t.Errorf("usage = %d bytes in %d files, %v: counted outside the site", b, files, err)
		}
	})
}
