//go:build unix

package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A folder that is moved while the backup is in it is the same folder: its
// files are read where they are, and the backup says nothing of them.
func TestBackupReadsAFolderThatMoves(t *testing.T) {
	root := twoSites(t)
	files := filepath.Join(root, "sites", "abc", "files")
	writeTree(t, root, map[string]string{"sites/abc/files/b/e/more.txt": "more"})
	afterDirCheck = func(rel string) {
		if rel == "sites/abc/files/b/e" {
			if err := os.Rename(filepath.Join(files, "b"), filepath.Join(files, "moved")); err != nil {
				t.Error(err)
			}
		}
	}
	defer func() { afterDirCheck = nil }()
	said, got := backedUp(t, root, 0)
	for _, p := range []string{"sites/abc/files/b/data.db", "sites/abc/files/b/e/more.txt"} {
		if _, ok := got[p]; !ok {
			t.Errorf("%s is not in the archive\n%s", p, said)
		}
	}
}

// A site's folder nobody can read costs the backup this site alone.
func TestBackupGoesOnPastASiteItCannotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission bits do not bind root")
	}
	for _, closed := range []string{"sites/abc/analytics", "sites/abc/analytics/2026-12.jsonl"} {
		root := twoSites(t)
		writeTree(t, root, map[string]string{"sites/abc/analytics/2026-12.jsonl": "{}"})
		p := filepath.Join(root, filepath.FromSlash(closed))
		if err := os.Chmod(p, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(p, 0o755) })
		if said, _ := backedUp(t, root, 3); !strings.Contains(said, "skipped "+closed+": ") {
			t.Errorf("%s is not named:\n%s", closed, said)
		}
	}
	root := twoSites(t)
	p := filepath.Join(root, "sites", "abc")
	if err := os.Chmod(p, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(p, 0o755) })
	archive := filepath.Join(t.TempDir(), "backup.tar.gz")
	said := stderrOf(t, func() {
		if err := backupData(root, archive); backupExit(err) != 3 {
			t.Errorf("the backup said %v", err)
		}
	})
	if got := archiveEntries(t, archive); got["sites/xyz/files/index.html"] == "" || !strings.Contains(said, "\nsites/abc is in this backup without its files: ") {
		t.Errorf("the archive holds %v, and the backup said:\n%s", got, said)
	}
}

// Every entry of a site has its owner in the archive, whichever way it was
// looked at.
func TestBackupKeepsTheOwner(t *testing.T) {
	root := twoSites(t)
	if err := os.Symlink("a.txt", filepath.Join(root, "sites", "abc", "files", "link")); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() == 0 {
		filepath.WalkDir(root, func(p string, _ fs.DirEntry, _ error) error { return os.Lchown(p, 1234, 1235) })
	}
	uid, gid := fsxOwner(t, filepath.Join(root, "sites"))
	archive := filepath.Join(t.TempDir(), "backup.tar.gz")
	if err := backupData(root, archive); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for tr := tar.NewReader(gz); ; n++ {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Uid != uid || h.Gid != gid {
			t.Errorf("%s is of %d:%d in the archive, want %d:%d", h.Name, h.Uid, h.Gid, uid, gid)
		}
	}
	if n < 10 {
		t.Errorf("only %d entries", n)
	}
}

func fsxOwner(t *testing.T, p string) (uid, gid int) {
	own := ownerOf(p)
	if own == nil {
		t.Fatal("no owner")
	}
	return own[0], own[1]
}

// bounds sets what one site may cost a backup, for a test.
func bounds(t *testing.T, air int64, names, skips int, span time.Duration) {
	a, n, s, d, p := siteAir, siteNames, siteSkips, siteTime, siteTimePerName
	t.Cleanup(func() { siteAir, siteNames, siteSkips, siteTime, siteTimePerName = a, n, s, d, p })
	siteAir, siteNames, siteSkips, siteTime = air, names, skips, span
}

// sparse makes a file of size bytes with data at its start and at its end, and
// a hole between.
func sparse(t *testing.T, p string, size int64) {
	t.Helper()
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, at := range []int64{0, size - 5} {
		if _, err := f.WriteAt([]byte("begin"), at); err != nil {
			t.Fatal(err)
		}
	}
	fi, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if onDisk(f, fi) > size/2 {
		t.Skip("no holes in files here")
	}
}

// A file that is a hole for the most part takes no more of the archive than a
// backup holds of one site beside what is on the disk. What a site has on the
// disk is in the archive, however much it is.
func TestBackupLeavesOutAFileOfHoles(t *testing.T) {
	bounds(t, 1<<20, 1000, 1000, time.Hour)
	root := twoSites(t)
	files := filepath.Join(root, "sites", "abc", "files")
	sparse(t, filepath.Join(files, "b", "hollow.db"), 4<<20)
	sparse(t, filepath.Join(files, "b", "little.db"), 512<<10)
	writeTree(t, root, map[string]string{"sites/abc/files/z/large.bin": strings.Repeat("x", 3<<19)})
	said, got := backedUp(t, root, 3)
	if _, ok := got["sites/abc/files/b/hollow.db"]; ok {
		t.Error("the file of holes is in the archive")
	}
	if !strings.Contains(said, "skipped sites/abc/files/b/hollow.db: it would take 4.0 MB in the archive and has 8") {
		t.Errorf("it is not named:\n%s", said)
	}
	for _, p := range []string{"sites/abc/files/b/little.db", "sites/abc/files/z/large.bin", "sites/abc/files/c.txt"} {
		if _, ok := got[p]; !ok {
			t.Errorf("%s is not in the archive\n%s", p, said)
		}
	}
}

// Every name of a file is in the archive with its content, until it is a
// matter of the names alone. A file that is moved ahead of the backup, to be
// read again, counts the same.
func TestBackupBoundsWhatOneFileTakes(t *testing.T) {
	bounds(t, 1<<20, 1000, 1000, time.Hour)
	root := twoSites(t)
	files := filepath.Join(root, "sites", "abc", "files")
	body := strings.Repeat("x", 300<<10)
	writeTree(t, root, map[string]string{"sites/abc/files/n/00": body, "sites/xyz/files/n/00": body})
	for n := 1; n < 20; n++ {
		if err := os.Link(filepath.Join(files, "n", "00"), filepath.Join(files, "n", fmt.Sprintf("%02d", n))); err != nil {
			t.Fatal(err)
		}
	}
	other := filepath.Join(root, "sites", "xyz", "files", "n")
	if err := os.Link(filepath.Join(other, "00"), filepath.Join(other, "01")); err != nil {
		t.Fatal(err)
	}
	said, got := backedUp(t, root, 3)
	// 1 MB and three times the 300 KB on the disk are 6 names beside the first.
	if n := len(below(got, "sites/abc/files/n/")); n != 7 {
		t.Errorf("%d of 20 names are in the archive\n%s", n, said)
	}
	if n := strings.Count(said, "skipped sites/abc/files/n/"); n != 13 {
		t.Errorf("%d of the others are named\n%s", n, said)
	}
	if n := len(below(got, "sites/xyz/files/n/")); n != 2 {
		t.Errorf("%d of the other site's 2 names are in the archive", n)
	}

	t.Run("moved", func(t *testing.T) {
		root := twoSites(t)
		files := filepath.Join(root, "sites", "abc", "files")
		all := map[string]string{"sites/abc/files/m/00/x": body}
		for n := 1; n < 20; n++ {
			all[fmt.Sprintf("sites/abc/files/m/%02d/y", n)] = "y"
		}
		writeTree(t, root, all)
		at := filepath.Join(files, "m", "00", "x")
		n := 0
		afterDirCheck = func(rel string) {
			if strings.HasPrefix(rel, "sites/abc/files/m/") {
				to := filepath.Join(root, filepath.FromSlash(rel), "x")
				if err := os.Rename(at, to); err != nil {
					t.Error(err)
				}
				at = to
				n++
			}
		}
		defer func() { afterDirCheck = nil }()
		_, got := backedUp(t, root, 3)
		times := 0
		for p := range got {
			if strings.HasSuffix(p, "/x") {
				times++
			}
		}
		if n != 20 || times != 7 {
			t.Errorf("moved %d times, it is in the archive %d times", n, times)
		}
	})
}

// A backup goes through so many names of a site, and takes so long for it. It
// names so many of the entries it leaves out, and counts the others.
func TestBackupBoundsNamesTimeAndWhatItSays(t *testing.T) {
	many := map[string]string{}
	for n := range 50 {
		many[fmt.Sprintf("sites/abc/files/n/%02d", n)] = ""
	}
	for name, c := range map[string]struct {
		air   int64
		names int
		span  time.Duration
		why   string
	}{
		"names": {1 << 20, 30, time.Hour, "they are more than 30 files and folders"},
		"paths": {600, 1000, time.Hour, "the names of its files alone"},
		"time":  {1 << 20, 1000, 0, "reading it takes too long"},
	} {
		t.Run(name, func(t *testing.T) {
			bounds(t, c.air, c.names, 1000, c.span)
			siteTimePerName = 0
			root := twoSites(t)
			writeTree(t, root, many)
			// The other site has to stay below the bounds the test sets.
			said, got := backedUpBounded(t, root, name)
			if n := len(below(got, "sites/abc/files/")); n >= 50 {
				t.Errorf("%d entries of the site are in the archive", n)
			}
			if !strings.Contains(said, "skipped sites/abc/files: the rest of the site's files is not in the archive: "+c.why) ||
				!strings.Contains(said, "\nsites/abc is in this backup without its files: not all of them were read: "+c.why) {
				t.Errorf("the site is not named:\n%s", said)
			}
		})
	}
	t.Run("said", func(t *testing.T) {
		bounds(t, 1<<20, 1000, 10, time.Hour)
		root := twoSites(t)
		for n := range 25 {
			if err := os.Symlink("/etc", filepath.Join(root, "sites", "abc", "files", fmt.Sprintf("l%02d", n))); err != nil {
				t.Fatal(err)
			}
		}
		said, _ := backedUp(t, root, 0)
		if n := strings.Count(said, "skipped sites/abc/files/l"); n != 10 || !strings.Contains(said, "\nskipped 15 more in sites/abc/files\n") || !strings.Contains(said, "(25 skipped)") {
			t.Errorf("%d are named:\n%s", n, said)
		}
	})
}

// A site of many small files may take longer than one of as many bytes in a few
// files, for the disk has to find each of them.
func TestTheTimeOfASiteGrowsWithItsNames(t *testing.T) {
	bounds(t, 1<<20, 1000, 1000, time.Minute)
	b := newSiteBounds(&countingWriter{})
	b.start = time.Now().Add(-time.Minute - 5*time.Second)
	if err := b.name("f"); err != errRestTooLong {
		t.Errorf("one name after 65 s: %v", err)
	}
	b.names = 600
	if err := b.name("f"); err != nil {
		t.Errorf("601 names after 65 s: %v", err)
	}
	b.names = 100
	if err := b.name("f"); err != errRestTooLong {
		t.Errorf("101 names after 65 s: %v", err)
	}
	b.out.took = 5 * time.Second
	if err := b.name("f"); err != nil {
		t.Errorf("101 names after 65 s, 5 of them for the reader: %v", err)
	}
}

// The time a site may take is the backup's own: however long the reader of the
// archive takes, all of the site is in it.
func TestBackupWaitsForASlowReader(t *testing.T) {
	bounds(t, 1<<20, 1000, 1000, 500*time.Millisecond)
	root := twoSites(t)
	for n := range 5 {
		b := make([]byte, 200<<10) // more than a pipe holds, and nothing to compress
		rand.Read(b)
		writeTree(t, root, map[string]string{fmt.Sprintf("sites/abc/files/n/%d", n): string(b)})
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	archive := filepath.Join(t.TempDir(), "backup.tar.gz")
	read := make(chan error, 1)
	go func() {
		time.Sleep(time.Second)
		b, err := io.ReadAll(r)
		read <- errors.Join(err, os.WriteFile(archive, b, 0o644))
	}()
	stdout := os.Stdout
	os.Stdout = w
	said := stderrOf(t, func() { err = backupData(root, "-") })
	os.Stdout = stdout
	w.Close()
	if err := errors.Join(err, <-read); err != nil {
		t.Fatalf("%v\n%s", err, said)
	}
	if n := len(below(archiveEntries(t, archive), "sites/abc/files/n/")); n != 5 {
		t.Errorf("%d of 5 files are in the archive\n%s", n, said)
	}
}

// backedUpBounded is backedUp for a test whose bound no site stays below when
// it is one of time.
func backedUpBounded(t *testing.T, root, bound string) (string, map[string]string) {
	if bound != "time" {
		return backedUp(t, root, 3)
	}
	archive := filepath.Join(t.TempDir(), "backup.tar.gz")
	said := stderrOf(t, func() {
		if err := backupData(root, archive); backupExit(err) != 3 {
			t.Errorf("the backup said %v", err)
		}
	})
	return said, archiveEntries(t, archive)
}
