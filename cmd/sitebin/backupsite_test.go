package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/store"
)

// twoSites is a data folder with a site whose files a test makes hard to read,
// and another one, which every backup has to hold.
func twoSites(t *testing.T) (root string) {
	root = t.TempDir()
	writeTree(t, root, map[string]string{
		"sites/abc/meta.json":        "{}",
		"sites/abc/files/a.txt":      "a",
		"sites/abc/files/b/data.db":  "data",
		"sites/abc/files/c.txt":      "c",
		"sites/xyz/meta.json":        "{}",
		"sites/xyz/files/index.html": "xyz",
	})
	return root
}

// backedUp makes a backup of root, wants its exit code, and answers what it
// said and what is in the archive.
func backedUp(t *testing.T, root string, exit int) (said string, entries map[string]string) {
	t.Helper()
	archive := filepath.Join(t.TempDir(), "backup.tar.gz")
	var err error
	said = stderrOf(t, func() { err = backupData(root, archive) })
	if backupExit(err) != exit {
		t.Fatalf("the backup said %v (exit code %d), want %d\n%s", err, backupExit(err), exit, said)
	}
	entries = archiveEntries(t, archive)
	for _, p := range []string{"sites/abc/meta.json", "sites/xyz/meta.json", "sites/xyz/files/index.html"} {
		if _, ok := entries[p]; !ok {
			t.Errorf("%s is not in the archive\n%s", p, said)
		}
	}
	mark, _, err := store.ReadBackupMark(root)
	if err != nil || (len(mark.NoFiles) == 1 && mark.NoFiles[0].Site == "abc") != (exit == 3) {
		t.Errorf("the note is %+v, %v", mark, err)
	}
	return said, entries
}

// Whatever happens to a file of a site costs the backup this file: it is
// named, and the backup of everything else goes on.
func TestBackupGoesOnPastAFileItCannotRead(t *testing.T) {
	pathError := func(err error) func(e fsx.Entry) (*os.File, fs.FileInfo, error) {
		return func(e fsx.Entry) (*os.File, fs.FileInfo, error) {
			return nil, nil, &fs.PathError{Op: "open", Path: e.Path, Err: err}
		}
	}
	for name, c := range map[string]struct {
		open func(e fsx.Entry) (*os.File, fs.FileInfo, error)
		exit int
	}{
		"a damaged disk":    {pathError(syscall.EIO), 3},
		"a lease on it":     {pathError(syscall.EAGAIN), 3},
		"an unexpected one": {pathError(syscall.EINVAL), 3},
		"another in place":  {pathError(fsx.ErrChanged), 0},
		"a link in place":   {pathError(fsx.ErrNotRegular), 0},
		"closed by its app": {pathError(fs.ErrPermission), 0},
		"damaged where read": {func(e fsx.Entry) (*os.File, fs.FileInfo, error) { // a folder opens, and cannot be read
			_, fi, err := e.Open()
			if err != nil {
				return nil, nil, err
			}
			f, err := os.Open(t.TempDir())
			return f, fi, err
		}, 3},
	} {
		t.Run(name, func(t *testing.T) {
			real := openContent
			openContent = func(e fsx.Entry) (*os.File, fs.FileInfo, error) {
				if e.Path == "b/data.db" {
					return c.open(e)
				}
				return real(e)
			}
			defer func() { openContent = real }()
			said, got := backedUp(t, twoSites(t), c.exit)
			if !strings.Contains(said, "skipped sites/abc/files/b/data.db: ") {
				t.Errorf("the file is not named:\n%s", said)
			}
			if _, ok := got["sites/abc/files/b/data.db"]; ok {
				t.Error("the archive holds an entry for it")
			}
			for _, p := range []string{"sites/abc/files/a.txt", "sites/abc/files/c.txt"} {
				if _, ok := got[p]; !ok {
					t.Errorf("%s is not in the archive", p)
				}
			}
		})
	}
}

// A lease its holder gives up when it is asked costs nothing.
func TestBackupAsksAgainForAFileWithALease(t *testing.T) {
	real, asked := openContent, 0
	openContent = func(e fsx.Entry) (*os.File, fs.FileInfo, error) {
		if e.Path == "b/data.db" {
			if asked++; asked < 3 {
				return nil, nil, &fs.PathError{Op: "open", Path: e.Path, Err: syscall.EAGAIN}
			}
		}
		return real(e)
	}
	defer func() { openContent = real }()
	if said, got := backedUp(t, twoSites(t), 0); got["sites/abc/files/b/data.db"] == "" {
		t.Errorf("the file is not in the archive:\n%s", said)
	}
}

// Sitebin and many an app save a file as a new one that takes the old one's
// place. The backup then has the new one, wherever the file belongs.
func TestBackupReadsAFileThatIsReplaced(t *testing.T) {
	for _, rel := range []string{"accounts/a1/account.json", "sites/abc/meta.json", "sites/abc/files/b/data.db"} {
		t.Run(rel, func(t *testing.T) {
			root := twoSites(t)
			writeTree(t, root, map[string]string{"accounts/a1/account.json": "{}"})
			at, replaced := filepath.Join(root, filepath.FromSlash(rel)), 0
			replace := func() {
				if replaced++; replaced > 3 {
					return
				}
				writeTree(t, root, map[string]string{"tmp/new": "the new one"})
				if err := os.Rename(filepath.Join(root, "tmp", "new"), at); err != nil {
					t.Error(err)
				}
			}
			own, content := openForBackup, openContent
			defer func() { openForBackup, openContent = own, content }()
			openForBackup = func(r *os.Root, name string) (*os.File, error) {
				if name == rel {
					replace()
				}
				return own(r, name)
			}
			openContent = func(e fsx.Entry) (*os.File, fs.FileInfo, error) {
				if "sites/abc/files/"+e.Path == rel {
					replace()
				}
				return content(e)
			}
			said, got := backedUp(t, root, 0)
			if !strings.Contains(got[rel], "the new one") || replaced == 0 || strings.Contains(said, "skipped ") {
				t.Errorf("replaced %d times, it is %q in the archive\n%s", replaced, got[rel], said)
			}
		})
	}
}

// An error in the instance's own files still ends the backup: nothing without
// them is a backup.
func TestBackupEndsWithoutTheInstancesOwnFiles(t *testing.T) {
	root := twoSites(t)
	writeTree(t, root, map[string]string{"accounts/a1/account.json": "{}"})
	real := openForBackup
	openForBackup = func(r *os.Root, name string) (*os.File, error) {
		if name == "accounts/a1/account.json" {
			return nil, &fs.PathError{Op: "open", Path: name, Err: syscall.EIO}
		}
		return real(r, name)
	}
	defer func() { openForBackup = real }()
	stderrOf(t, func() {
		if err := backupData(root, filepath.Join(t.TempDir(), "backup.tar.gz")); backupExit(err) != 1 {
			t.Errorf("the backup said %v", err)
		}
	})
}

// A site's own settings that cannot be read are that site's trouble too.
func TestBackupGoesOnPastASitesSettings(t *testing.T) {
	root := twoSites(t)
	writeTree(t, root, map[string]string{"sites/abc/stats.json": "{}"})
	real := openForBackup
	openForBackup = func(r *os.Root, name string) (*os.File, error) {
		if name == "sites/abc/stats.json" {
			return nil, &fs.PathError{Op: "open", Path: name, Err: syscall.EIO}
		}
		return real(r, name)
	}
	defer func() { openForBackup = real }()
	said, got := backedUp(t, root, 3)
	if !strings.Contains(said, "skipped sites/abc/stats.json: ") || !strings.Contains(said, "sites/abc is in this backup without its files: stats.json could not be read (open: ") {
		t.Errorf("it is not named:\n%s", said)
	}
	if !slices.Contains(below(got, "sites/abc/files/"), "sites/abc/files/a.txt") {
		t.Errorf("the archive lacks the site's files: %v", got)
	}
}
