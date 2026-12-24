//go:build unix

package store

import (
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/fsx/fsxtest"
)

// What a container can plant in a folder it mounts, beside links.

// pipeAt makes a named pipe at rel in the site's files.
func pipeAt(t *testing.T, site *Site, rel string) string {
	t.Helper()
	return fsxtest.Pipe(t, filepath.Join(site.FilesDir(), filepath.FromSlash(rel)))
}

// socketAt makes a socket at rel in the site's files.
func socketAt(t *testing.T, site *Site, rel string) {
	t.Helper()
	fsxtest.Socket(t, filepath.Join(site.FilesDir(), filepath.FromSlash(rel)))
}

// holds checks the file at rel, which is only opened once it is known to be
// one.
func holds(t *testing.T, site *Site, rel, want string) {
	t.Helper()
	p := filepath.Join(site.FilesDir(), filepath.FromSlash(rel))
	fi, err := os.Lstat(p)
	if err != nil || !fi.Mode().IsRegular() {
		t.Errorf("%s is no regular file: %v, %v", rel, fi, err)
		return
	}
	if b, err := os.ReadFile(p); string(b) != want {
		t.Errorf("%s holds %q, %v; want %q", rel, b, err, want)
	}
}

func TestPipesAndSocketsNeverBlockTheStore(t *testing.T) {
	s := newTestStore(t)
	site, _, err := s.Create()
	if err != nil {
		t.Fatal(err)
	}
	write(t, site, "app/index.js", "ok")
	pipe := pipeAt(t, site, "app/pipe")
	temp := pipeAt(t, site, "app/new.js.sbtmp")
	socketAt(t, site, "app/sock")
	pipes := []string{pipe, temp}

	fsxtest.Within(t, "Usage", pipes, func() {
		if b, n, err := s.Usage(site); b != 2 || n != 1 || err != nil {
			t.Errorf("Usage = %d, %d, %v; want 2 bytes in 1 file", b, n, err)
		}
	})
	fsxtest.Within(t, "ListFiles", pipes, func() {
		if l, err := s.ListFiles(site); err != nil || len(l) != 1 || l[0].Path != "app/index.js" {
			t.Errorf("ListFiles = %+v, %v", l, err)
		}
	})
	fsxtest.Within(t, "ListDir", pipes, func() {
		if l, _, err := s.ListDir(site, "app"); err != nil || entryNames(l) != "index.js" {
			t.Errorf("ListDir = %s, %v", entryNames(l), err)
		}
	})
	for _, rel := range []string{"app/pipe", "app/sock"} {
		fsxtest.Within(t, "ListDir of "+rel, pipes, func() {
			if _, _, err := s.ListDir(site, rel); !errors.Is(err, ErrNotFound) {
				t.Errorf("ListDir(%s) = %v, want ErrNotFound", rel, err)
			}
		})
		fsxtest.Within(t, "ReadContentFile of "+rel, pipes, func() {
			if _, err := s.ReadContentFile(site, rel); !errors.Is(err, ErrNotFound) {
				t.Errorf("ReadContentFile(%s) = %v, want ErrNotFound", rel, err)
			}
		})
	}
	fsxtest.Within(t, "ZipContent", pipes, func() {
		var buf bytes.Buffer
		if err := s.ZipContent(site, &buf); err != nil {
			t.Errorf("ZipContent: %v", err)
			return
		}
		zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
		if err != nil || len(zr.File) != 1 || zr.File[0].Name != "app/index.js" {
			t.Errorf("the ZIP does not hold the one file: %v", err)
		}
	})
	fsxtest.Within(t, "MissingStartPage", pipes, func() {
		if !MissingStartPage(site) {
			t.Error("the site has files and no start page")
		}
	})
	fsxtest.Within(t, "ScanSite", pipes, func() {
		if _, _, err := s.ScanSite(site); err != nil {
			t.Errorf("ScanSite: %v", err)
		}
	})
	// A pipe planted under the name a write uses for its temp file.
	fsxtest.Within(t, "SaveFile beside a planted temp file", pipes, func() {
		if err := s.SaveFile(site, "app/new.js", strings.NewReader("new")); err != nil {
			t.Errorf("SaveFile: %v", err)
		}
	})
	holds(t, site, "app/new.js", "new")

	// Writing onto a special file replaces it, as it replaces a link.
	fsxtest.Within(t, "SaveFile onto a pipe", pipes, func() {
		if err := s.SaveFile(site, "app/pipe", strings.NewReader("text")); err != nil {
			t.Errorf("SaveFile: %v", err)
		}
	})
	holds(t, site, "app/pipe", "text")

	for _, flag := range []int{os.O_WRONLY | os.O_CREATE | os.O_TRUNC, os.O_WRONLY | os.O_CREATE | os.O_APPEND} {
		p := pipeAt(t, site, "app/staged")
		fsxtest.Within(t, "OpenStaged onto a pipe", []string{p}, func() {
			f, err := s.OpenStaged(site, "app/staged", flag, 0o644, false)
			if err != nil {
				t.Errorf("OpenStaged(%#x): %v", flag, err)
				return
			}
			if _, err := io.WriteString(f, "staged"); err != nil {
				t.Error(err)
			}
			if err := f.Close(); err != nil {
				t.Error(err)
			}
		})
		holds(t, site, "app/staged", "staged")
		os.Remove(p)
	}
	// One that is only opened, not created, is not there.
	p := pipeAt(t, site, "app/staged")
	fsxtest.Within(t, "OpenStaged of a pipe", []string{p}, func() {
		if _, err := s.OpenStaged(site, "app/staged", os.O_RDWR, 0o644, false); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("OpenStaged without O_CREATE = %v, want not there", err)
		}
	})
	fsxtest.Within(t, "DeleteFile of a pipe", []string{p}, func() {
		if err := s.DeleteFile(site, "app/staged"); err != nil {
			t.Errorf("DeleteFile: %v", err)
		}
	})
}

// A link planted under the name a write uses for its temp file would make
// the write go to the link's target: the project's own compose file, say,
// which no container can reach.
func TestSaveFileNeverWritesThroughAPlantedTempFile(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	write(t, site, ComposeFile, "services: {}\n")
	write(t, site, "app/index.js", "ok")
	if err := os.Symlink("../"+ComposeFile, filepath.Join(site.FilesDir(), "app", "x.js.sbtmp")); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveFile(site, "app/x.js", strings.NewReader("uploaded")); err != nil {
		t.Fatal(err)
	}
	holds(t, site, ComposeFile, "services: {}\n")
	holds(t, site, "app/x.js", "uploaded")
}

// An atomic upload is renamed into place through the content root: a link
// that leaves it, though it stays in the site's own folder, would put a file
// of the upload over the site's meta.json.
func TestAtomicUploadNeverLeavesTheContent(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	write(t, site, "app/index.js", "ok")
	if err := os.Symlink("../..", filepath.Join(site.FilesDir(), "app", "out")); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(site.Dir(), "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.BeginMerge(site)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Abort()
	if err := r.SaveFile("app/out/meta.json", strings.NewReader(`{"quota_bytes":1}`)); err != nil {
		t.Fatal(err)
	}
	if err := r.Commit(); !errors.Is(err, ErrBadPath) {
		t.Errorf("Commit = %v, want ErrBadPath", err)
	}
	after, err := os.ReadFile(filepath.Join(site.Dir(), "meta.json"))
	if err != nil || !bytes.Equal(before, after) {
		t.Errorf("meta.json was replaced by an uploaded file: %s (%v)", after, err)
	}
}

// A link that stays inside the content is followed, as every other write
// follows it, and a pipe in an atomic upload's way is replaced.
func TestAtomicUploadThroughALinkInTheContent(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	write(t, site, "app/real/index.js", "old")
	if err := os.Symlink("real", filepath.Join(site.FilesDir(), "app", "current")); err != nil {
		t.Fatal(err)
	}
	p := pipeAt(t, site, "app/pipe")
	r, err := s.BeginMerge(site)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Abort()
	for _, rel := range []string{"app/current/index.js", "app/current/sub/new.js", "app/pipe"} {
		if err := r.SaveFile(rel, strings.NewReader("new")); err != nil {
			t.Fatal(err)
		}
	}
	fsxtest.Within(t, "Commit", []string{p}, func() {
		if err := r.Commit(); err != nil {
			t.Errorf("Commit: %v", err)
		}
	})
	for _, rel := range []string{"app/real/index.js", "app/real/sub/new.js", "app/pipe"} {
		holds(t, site, rel, "new")
	}
}

// Leaving container mode leaves nothing behind that Caddy's file server
// would follow or hang on.
func TestPurgeRemovesPipesAndSocketsToo(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	write(t, site, "app/index.js", "ok")
	pipe := pipeAt(t, site, "app/index.html")
	pipeAt(t, site, "app/deep/er/pipe")
	socketAt(t, site, "app/sock")
	if err := os.Symlink("index.js", filepath.Join(site.FilesDir(), "app", "link")); err != nil {
		t.Fatal(err)
	}
	fsxtest.Within(t, "purge", []string{pipe}, func() {
		if n, err := s.PurgeSpecials(site); n != 4 || err != nil {
			t.Errorf("PurgeSpecials = %d, %v; want 4", n, err)
		}
	})
	var left []string
	filepath.WalkDir(site.FilesDir(), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			left = append(left, filepath.Base(p))
		}
		return nil
	})
	if len(left) != 1 || left[0] != "index.js" {
		t.Errorf("left: %v", left)
	}
}

// ---- folders a container made unreadable ----

// lockedFolder makes app/secret, a folder of one file nobody can read. Needs
// a user permission bits bind.
func lockedFolder(t *testing.T, site *Site, size int) string {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("permission bits do not bind root")
	}
	write(t, site, "app/secret/big.bin", strings.Repeat("x", size))
	dir := filepath.Join(site.FilesDir(), "app", "secret")
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	return dir
}

// Bytes behind a folder nobody can read are not nothing: the figure is what
// could be counted, with an error that says it is not all.
func TestUsageOfAnUnreadableFolder(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	write(t, site, "app/index.js", "1234")
	write(t, site, "zoo/last.js", "56")
	lockedFolder(t, site, 1000)

	b, n, err := s.Usage(site)
	if b != 6 || n != 2 || !errors.Is(err, ErrUnreadable) {
		t.Errorf("Usage = %d, %d, %v; want the 6 readable bytes in 2 files and ErrUnreadable", b, n, err)
	}
	if err != nil && !strings.Contains(err.Error(), "app/secret") {
		t.Errorf("the error does not name the folder: %v", err)
	}
	u, err := s.SiteUsage(site)
	if u.Bytes() != 6 || !errors.Is(err, ErrUnreadable) {
		t.Errorf("SiteUsage = %+v, %v", u, err)
	}
	// No write goes past a cap nobody can check.
	if err := s.SaveFile(site, "app/x.js", strings.NewReader("x")); !errors.Is(err, ErrUnreadable) {
		t.Errorf("SaveFile = %v, want ErrUnreadable", err)
	}
	// What can be read is still listed and downloaded.
	l, err := s.ListFiles(site)
	if err != nil || len(l) != 2 {
		t.Errorf("ListFiles = %+v, %v; want the 2 readable files", l, err)
	}
	var buf bytes.Buffer
	// But an archive that lacks a part of the site never looks complete.
	if err := s.ZipContent(site, &buf); !errors.Is(err, ErrUnreadable) {
		t.Errorf("ZipContent = %v, want ErrUnreadable", err)
	}
}

// A replace removes the content, whatever nobody can read in it included: a
// folder a container locked, or nested without end, must not keep the owner
// from putting the site right. An upload that adds to the content is refused
// as any write is, whose cap nobody can check.
func TestReplaceRemovesAFolderNobodyCanRead(t *testing.T) {
	s := newTestStore(t)
	for name, plant := range map[string]func(t *testing.T, site *Site) string{
		"without permissions": func(t *testing.T, site *Site) string { return lockedFolder(t, site, 1000) },
		"too deep": func(t *testing.T, site *Site) string {
			write(t, site, "app/deep"+strings.Repeat("/d", fsx.MaxDepth+1)+"/x.txt", "x")
			return filepath.Join(site.FilesDir(), "app", "deep")
		},
	} {
		t.Run(name, func(t *testing.T) {
			site, _, _ := s.Create()
			write(t, site, "app/index.js", "1234")
			dir := plant(t, site)
			if _, err := s.BeginMerge(site); !errors.Is(err, ErrUnreadable) {
				t.Errorf("BeginMerge = %v, want ErrUnreadable", err)
			}
			rep, err := s.BeginReplace(site)
			if err != nil {
				t.Fatalf("BeginReplace: %v", err)
			}
			defer rep.Abort()
			if err := rep.SaveFile("index.html", strings.NewReader("new")); err != nil {
				t.Fatal(err)
			}
			if err := rep.Commit(); err != nil {
				t.Fatalf("Commit: %v", err)
			}
			if _, err := os.Lstat(dir); !os.IsNotExist(err) {
				t.Errorf("the folder is still there: %v", err)
			}
			holds(t, site, "index.html", "new")
			if b, n, err := s.Usage(site); b != 3 || n != 1 || err != nil {
				t.Errorf("Usage = %d, %d, %v; want the new file's 3 bytes", b, n, err)
			}
		})
	}
}

// A folder without permissions does not keep a site from being emptied or
// deleted: Sitebin owns it.
func TestAnUnreadableFolderGoesWithTheSite(t *testing.T) {
	s := newTestStore(t)
	t.Run("clear", func(t *testing.T) {
		site, _, _ := s.Create()
		dir := lockedFolder(t, site, 10)
		if err := s.ClearFiles(site); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(dir); !os.IsNotExist(err) {
			t.Errorf("the folder is still there: %v", err)
		}
	})
	t.Run("delete", func(t *testing.T) {
		site, _, _ := s.Create()
		lockedFolder(t, site, 10)
		if err := s.Delete(site); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(site.Dir()); !os.IsNotExist(err) {
			t.Errorf("the site's folder is still there: %v", err)
		}
	})
}

// closedTree gives site a page without permissions beside a folder without
// any that holds a page, a link and a pipe, and answers a check that both are
// still closed.
func closedTree(t *testing.T, site *Site, page string) (stillClosed func(what string)) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("permission bits do not bind root")
	}
	write(t, site, "app/closed.html", page)
	write(t, site, "app/shut/index.html", page)
	pipeAt(t, site, "app/shut/pipe")
	shut := filepath.Join(site.FilesDir(), "app", "shut")
	if err := os.Symlink("index.html", filepath.Join(shut, "link")); err != nil {
		t.Fatal(err)
	}
	closed := []string{filepath.Join(site.FilesDir(), "app", "closed.html"), shut}
	for _, p := range closed {
		if err := os.Chmod(p, 0); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { os.Chmod(shut, 0o755) })
	return func(what string) {
		t.Helper()
		for _, p := range closed {
			if fi, err := os.Lstat(p); err != nil || fi.Mode().Perm() != 0 {
				t.Errorf("%s: %s is %v, %v; it was closed before", what, filepath.Base(p), fi, err)
			}
		}
	}
}

// inside are the names in the closed folder of closedTree.
func inside(t *testing.T, site *Site) string {
	t.Helper()
	shut := filepath.Join(site.FilesDir(), "app", "shut")
	if err := os.Chmod(shut, 0o700); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(shut, 0)
	es, err := os.ReadDir(shut)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range es {
		names = append(names, e.Name())
	}
	return strings.Join(names, " ")
}

// tooDeep gives site a folder deeper than a walk goes, at rel.
func tooDeep(t *testing.T, site *Site, rel string) {
	t.Helper()
	write(t, site, rel+strings.Repeat("/d", fsx.MaxDepth+1)+"/x.txt", "x")
}

// The path in ErrUnreadable ends after 200 characters, never inside one.
func TestTheNameOfAnUnreadableFolderIsCut(t *testing.T) {
	s := newTestStore(t)
	for _, seg := range []string{"d", "ä", "日", "x日"} {
		site, _, _ := s.Create()
		name := strings.Repeat(seg, 240/len(seg))
		tooDeep(t, site, name+"/"+name)
		_, _, err := s.Usage(site)
		if !errors.Is(err, ErrUnreadable) {
			t.Fatalf("Usage = %v", err)
		}
		p := strings.TrimPrefix(err.Error(), ErrUnreadable.Error()+": ")
		if full := name + "/" + name + strings.Repeat("/d", 200); !utf8.ValidString(p) || utf8.RuneCountInString(p) != 201 || !strings.HasPrefix(full, strings.TrimSuffix(p, "…")) {
			t.Errorf("%d characters: %s", utf8.RuneCountInString(p), p)
		}
	}
	if got := cutPath(strings.Repeat("ä", 200)); got != strings.Repeat("ä", 200) {
		t.Errorf("200 characters were cut: %s", got)
	}
}

// What was closed is not open for the web server because Sitebin looked
// inside: the clean-up opens a folder for as long as it is in it, however it
// ends, and never a file.
func TestTheCleanUpLeavesPermissionsAsTheyWere(t *testing.T) {
	s := newTestStore(t)
	for name, purge := range map[string]func(site *Site) error{
		"leaving container mode": func(site *Site) error { _, err := s.PurgeSpecials(site); return err },
		"after a restore":        func(site *Site) error { return PurgeRestored(site.Dir(), nil) },
	} {
		t.Run(name, func(t *testing.T) {
			site, _, _ := s.Create()
			stillClosed := closedTree(t, site, "page")
			if err := purge(site); err != nil {
				t.Fatal(err)
			}
			stillClosed("after the clean-up")
			if got := inside(t, site); got != "index.html" {
				t.Errorf("the closed folder holds %q, want the page alone", got)
			}

			// One that ends at a folder it cannot go through, before and
			// after the closed ones.
			for _, deep := range []string{"zoo", "aaa"} {
				site, _, _ := s.Create()
				tooDeep(t, site, deep)
				stillClosed := closedTree(t, site, "page")
				if err := purge(site); !errors.Is(err, ErrUnreadable) {
					t.Errorf("%s too deep: %v, want ErrUnreadable", deep, err)
				}
				stillClosed("after a clean-up that failed at " + deep)
				if got := inside(t, site); name == "after a restore" && got != "index.html" {
					t.Errorf("%s too deep: the closed folder holds %q; a restore's clean-up goes on", deep, got)
				}
			}
		})
	}
}

// A site that leaves container mode is scanned whole: a page its app closed
// could be opened later, over FTP, without another scan. It is closed again
// before the site is served.
func TestScanBeforeServingReadsWhatIsClosed(t *testing.T) {
	s, r := observed(t)
	leaving := func(page string) (*Site, func(string)) {
		t.Helper()
		site, _, _ := s.Create()
		write(t, site, "app/index.js", "open")
		stillClosed := closedTree(t, site, page)
		if err := s.Update(site, func(m *Meta) error { m.Mode = ModeContainer; return nil }); err != nil {
			t.Fatal(err)
		}
		if _, err := s.PurgeSpecials(site); err != nil {
			t.Fatal(err)
		}
		r.take()
		return site, stillClosed
	}
	site, stillClosed := leaving("a harmless page")
	if err := s.ScanBeforeServing(site); err != nil {
		t.Errorf("a harmless site: %v", err)
	}
	stillClosed("after the scan")
	// Its permissions changed and changed back: a copy made meanwhile is
	// made again.
	sameSet(t, "a scan that opened something", r.take(), want(SiteUnit(site.ViewID)))

	site, stillClosed = leaving(kit)
	if err := s.ScanBeforeServing(site); !errors.Is(err, ErrHeld) {
		t.Errorf("a phishing page in a closed folder: %v, want ErrHeld", err)
	}
	stillClosed("after a scan that held the site")
	var found []string
	for _, f := range reload(t, s, site).Meta.Abuse.Findings {
		found = append(found, f.Path)
	}
	if got := strings.Join(found, " "); !strings.Contains(got, "app/closed.html") || !strings.Contains(got, "app/shut/index.html") {
		t.Errorf("findings in %q, want both closed pages", got)
	}

	site, _, _ = s.Create()
	write(t, site, "app/index.js", "open")
	r.take()
	if err := s.ScanBeforeServing(site); err != nil {
		t.Error(err)
	}
	sameSet(t, "a scan with nothing closed", r.take(), nil)
}

// A replace that fails leaves the rest of the site as closed as it was.
func TestAFailedReplaceOpensNothing(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	stillClosed := closedTree(t, site, "page")
	// Goes first, and stays: its last folder is closed too, and deeper than
	// Sitebin looks for closed ones.
	last := filepath.Join(site.FilesDir(), "aaa"+strings.Repeat("/d", fsx.MaxDepth+3))
	if err := os.MkdirAll(filepath.Join(last, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(last, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(last, 0o755) })
	if err := s.ClearFiles(site); err == nil {
		t.Fatal("the folder should have kept the site from being emptied")
	}
	stillClosed("after a failed replace")
}

// The sweep's purge touches only a file site that was a container site, and
// marks it changed only when it removed something: a mark at every sweep
// would have a cluster's followers read the site again and again.
func TestSweepSpecials(t *testing.T) {
	s, r := observed(t)
	site, _, _ := s.Create()
	write(t, site, "app/keep.txt", "keep")
	pipe := pipeAt(t, site, "app/pipe")
	socketAt(t, site, "app/sock")
	if err := os.Symlink("keep.txt", filepath.Join(site.FilesDir(), "app", "link")); err != nil {
		t.Fatal(err)
	}
	set := func(mode string, c *ContainerMeta, l *SiteLock) {
		t.Helper()
		if err := s.Update(site, func(m *Meta) error { m.Mode, m.Container, m.Locked = mode, c, l; return nil }); err != nil {
			t.Fatal(err)
		}
		r.take()
	}
	sweep := func(what string, wantN int, marks ...string) {
		t.Helper()
		var n int
		var err error
		fsxtest.Within(t, what, []string{pipe}, func() { n, err = s.SweepSpecials(site) })
		if n != wantN || err != nil {
			t.Errorf("%s: SweepSpecials = %d, %v; want %d", what, n, err, wantN)
		}
		sameSet(t, what, r.take(), want(marks...))
	}
	set(ModeWebserver, nil, nil)
	sweep("a site that never had containers", 0)
	set(ModeContainer, &ContainerMeta{}, nil)
	sweep("a container site", 0)
	set(ModeWebserver, &ContainerMeta{}, &SiteLock{By: LockByAdmin})
	sweep("a locked site", 0)
	set(ModeWebserver, &ContainerMeta{}, nil)
	sweep("a site that left container mode", 3, SiteUnit(site.ViewID))
	sweep("the same site again", 0)
	holds(t, site, "app/keep.txt", "keep")

	// A folder it cannot read neither stops it nor is opened up.
	if os.Geteuid() == 0 {
		return
	}
	pipe = pipeAt(t, site, "app/zpipe")
	locked := filepath.Join(site.FilesDir(), "app", "locked")
	if err := os.Mkdir(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	sweep("beside a folder nobody can read", 1, SiteUnit(site.ViewID))
	if fi, err := os.Lstat(locked); err != nil || fi.Mode().Perm() != 0 {
		t.Errorf("the folder is %v, %v; its permissions were changed", fi, err)
	}

	// Nor does one it cannot remove from: what is there stays, and what comes
	// after it goes all the same.
	fixed := filepath.Join(site.FilesDir(), "app", "fixed")
	if err := os.Mkdir(fixed, 0o755); err != nil {
		t.Fatal(err)
	}
	stays := pipeAt(t, site, "app/fixed/pipe")
	if err := os.Chmod(fixed, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(fixed, 0o755) })
	pipe = pipeAt(t, site, "app/zpipe")
	sweep("beside a read-only folder", 1, SiteUnit(site.ViewID))
	if _, err := os.Lstat(pipe); !os.IsNotExist(err) {
		t.Errorf("the pipe after the read-only folder is still there: %v", err)
	}
	if _, err := os.Lstat(stays); err != nil {
		t.Errorf("the pipe in the read-only folder: %v", err)
	}
	sweep("with nothing left it can remove", 0)
}

// After a restore a file site is cleaned whether or not its settings say that
// it had containers, and a container site is left as it is.
func TestPurgeRestored(t *testing.T) {
	s := newTestStore(t)
	purged := func(site *Site) ([]string, error) {
		var names []string
		err := PurgeRestored(site.Dir(), func(name string) { names = append(names, name) })
		return names, err
	}
	plant := func(mode string) *Site {
		t.Helper()
		site, _, err := s.Create()
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Update(site, func(m *Meta) error { m.Mode = mode; return nil }); err != nil {
			t.Fatal(err)
		}
		write(t, site, "app/keep.txt", "keep")
		pipeAt(t, site, "app/pipe")
		if err := os.Symlink("keep.txt", filepath.Join(site.FilesDir(), "app", "link")); err != nil {
			t.Fatal(err)
		}
		return site
	}
	// A site that never had containers can hold closed files as well, made
	// so over FTP.
	ordinary, _, _ := s.Create()
	if os.Geteuid() != 0 {
		stillClosed := closedTree(t, ordinary, "page")
		if names, err := purged(ordinary); err != nil || strings.Join(names, " ") != "app/shut/link app/shut/pipe" {
			t.Errorf("PurgeRestored removed %v, %v", names, err)
		}
		stillClosed("after a restore")
	}
	for _, mode := range []string{ModeWebserver, ModeViewer} {
		site := plant(mode)
		if names, err := purged(site); err != nil || strings.Join(names, " ") != "app/link app/pipe" {
			t.Errorf("%s: PurgeRestored removed %v, %v; want the link and the pipe", mode, names, err)
		}
		holds(t, site, "app/keep.txt", "keep")
	}
	if names, err := purged(plant(ModeContainer)); err != nil || len(names) != 0 {
		t.Errorf("a container site lost %v, %v", names, err)
	}
	bare := plant(ModeWebserver)
	if err := os.Remove(filepath.Join(bare.Dir(), "meta.json")); err != nil {
		t.Fatal(err)
	}
	if names, err := purged(bare); err != nil || len(names) != 0 {
		t.Errorf("a folder without settings lost %v, %v", names, err)
	}
	if err := os.WriteFile(filepath.Join(bare.Dir(), "meta.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if names, err := purged(bare); err == nil || len(names) != 0 {
		t.Errorf("a site whose settings cannot be read lost %v, %v; want an error", names, err)
	}
}

// What a container hides in a folder nobody can read stays counted against
// the account's cap at the figure it had.
func TestAccountFigureNeverDropsWithAnUnreadableFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission bits do not bind root")
	}
	s := newTestStore(t)
	other := acctSite(t, s, "acct-a", 1000, 0)
	site := acctSite(t, s, "acct-a", 1000, 0)
	dir := filepath.Join(site.ContentDir(), "app")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	grow(t, site, "app/db.bin", 600)
	figure := func(want int64) {
		t.Helper()
		if err := s.MeasureAccounts(); err != nil {
			t.Fatal(err)
		}
		if _, others := s.AccountUsage(other); others != want {
			t.Errorf("the account's other sites hold %d, want %d", others, want)
		}
	}
	figure(600)
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	figure(600)
	grow(t, site, "seen.bin", 700) // what can be counted is more than it was
	figure(700)
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	figure(1300)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	figure(700)
}

// linkAt makes a link at rel in the site's files.
func linkAt(t *testing.T, site *Site, target, rel string) {
	t.Helper()
	if err := os.Symlink(target, filepath.Join(site.FilesDir(), filepath.FromSlash(rel))); err != nil {
		t.Fatal(err)
	}
}

// project makes the site one with a container project.
func project(t *testing.T, s *Store, site *Site) {
	t.Helper()
	if err := s.Update(site, func(m *Meta) error {
		m.Mode, m.Container = ModeContainer, &ContainerMeta{Enabled: true}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// The folders at the top of a site's files are what the runtime mounts, so no
// link comes to lie there: a link keeps the folder it is in.
func TestALinkKeepsItsFolder(t *testing.T) {
	s := newTestStore(t)
	site, _, err := s.Create()
	if err != nil {
		t.Fatal(err)
	}
	project(t, s, site)
	write(t, site, "app/index.js", "ok")
	write(t, site, "app/sub/a.txt", "a")
	linkAt(t, site, "index.js", "app/link")
	linkAt(t, site, "..", "app/up") // leads to the top of the files
	linkAt(t, site, "app", "old")   // one from an earlier version
	at := func(rel string) string { return filepath.Join(site.FilesDir(), filepath.FromSlash(rel)) }
	for _, to := range []string{"data", "app/up/data", "app/sub/data"} {
		if err := s.RenameChecked(site, filepath.FromSlash("app/link"), filepath.FromSlash(to), false); !errors.Is(err, ErrLinkMove) {
			t.Errorf("a link moved to %s: %v", to, err)
		}
		if err := s.CheckMove(site, filepath.FromSlash("app/link"), filepath.FromSlash(to), false); !errors.Is(err, ErrLinkMove) {
			t.Errorf("CheckMove of a link to %s: %v", to, err)
		}
	}
	for _, c := range [][2]string{{"old", "data"}, {"app/up/old", "app/up/data"}} {
		if err := s.RenameChecked(site, filepath.FromSlash(c[0]), filepath.FromSlash(c[1]), false); !errors.Is(err, ErrLinkMove) {
			t.Errorf("%s renamed to %s: %v", c[0], c[1], err)
		}
	}
	if fi, err := os.Lstat(at("data")); !os.IsNotExist(err) {
		t.Errorf("data is there: %v, %v", fi, err)
	}
	if got, err := os.Readlink(at("app/link")); got != "index.js" {
		t.Errorf("the link leads to %q, %v", got, err)
	}
	if err := s.RenameChecked(site, filepath.FromSlash("app/link"), filepath.FromSlash("app/current"), false); err != nil {
		t.Errorf("a link renamed in its folder: %v", err)
	}
	if got, err := os.Readlink(at("app/current")); got != "index.js" {
		t.Errorf("the renamed link leads to %q, %v", got, err)
	}
	if err := s.CheckMove(site, filepath.FromSlash("app/current"), "copy", true); err != nil {
		t.Errorf("CheckMove of a copy: %v", err) // which copies what the link leads to
	}
}

// Files and folders of a container site move as anywhere else, and one that
// cannot go where it should stays where it was.
func TestMovesOnAContainerSite(t *testing.T) {
	s := newTestStore(t)
	site, _, err := s.Create()
	if err != nil {
		t.Fatal(err)
	}
	project(t, s, site)
	write(t, site, "app/index.js", "ok")
	write(t, site, "app/sub/a.txt", "a")
	write(t, site, "app/sub/deep/b.txt", "b")
	write(t, site, "full/x.txt", "x")
	write(t, site, "top.txt", "top")
	move := func(from, to string) error {
		return s.RenameChecked(site, filepath.FromSlash(from), filepath.FromSlash(to), false)
	}
	for _, c := range [][2]string{{"app/sub", "data"}, {"data/deep", "app/deep"}, {"app/index.js", "index.js"}, {"top.txt", "app/top.txt"}, {"index.js", "main.js"}, {"data", "store"}} {
		if err := move(c[0], c[1]); err != nil {
			t.Errorf("%s to %s: %v", c[0], c[1], err)
		}
	}
	holds(t, site, "store/a.txt", "a")
	holds(t, site, "app/deep/b.txt", "b")
	holds(t, site, "main.js", "ok")
	holds(t, site, "app/top.txt", "top")
	for _, to := range []string{"full", "missing/deep"} {
		if err := move("app/deep", to); err == nil {
			t.Errorf("moved to %s", to)
		}
		holds(t, site, "app/deep/b.txt", "b")
	}
	holds(t, site, "full/x.txt", "x")
	entries, err := os.ReadDir(site.FilesDir())
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if want := "app full main.js store"; strings.Join(names, " ") != want {
		t.Errorf("the site holds %q, %v; want %q", names, err, want)
	}
}

// A link at the top of a container site's files, which only an earlier version
// can have let through, is out of the runtime's way before anything is mounted.
func TestSetAsideLinks(t *testing.T) {
	s := newTestStore(t)
	site, _, err := s.Create()
	if err != nil {
		t.Fatal(err)
	}
	if found, err := s.SetAsideLinks(site); len(found) != 0 || err != nil {
		t.Errorf("a site without links: %v, %v", found, err)
	}
	project(t, s, site)
	write(t, site, "app/index.js", "ok")
	linkAt(t, site, "index.js", "app/link")
	linkAt(t, site, "../../..", "data")
	linkAt(t, site, "app", "old")
	found, err := s.SetAsideLinks(site)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 2 || !slices.Contains(found, AsideLink{"data", "../../.."}) || !slices.Contains(found, AsideLink{"old", "app"}) {
		t.Errorf("found %+v", found)
	}
	entries, err := os.ReadDir(site.FilesDir())
	if err != nil {
		t.Fatal(err)
	}
	aside := 0
	for _, e := range entries {
		if e.Type()&os.ModeSymlink == 0 {
			continue
		}
		if _, err := CleanRelPath(e.Name()); err == nil || ValidVolumeFolder(e.Name()) || !strings.HasPrefix(e.Name(), asideMark) {
			t.Errorf("a link called %q is still in the way", e.Name())
		}
		aside++
	}
	if aside != 2 {
		t.Errorf("%d links set aside, want 2: they show the operator where they led", aside)
	}
	if got, err := os.Readlink(filepath.Join(site.FilesDir(), "app", "link")); got != "index.js" {
		t.Errorf("the app's own link leads to %q, %v", got, err)
	}
	if _, err := s.PrepareVolume(site, "data"); err != nil {
		t.Errorf("PrepareVolume = %v", err)
	}
	if fi, err := os.Lstat(filepath.Join(site.FilesDir(), "data")); err != nil || !fi.IsDir() {
		t.Errorf("the volume is %v, %v", fi, err)
	}
	if found, err := s.SetAsideLinks(site); len(found) != 0 || err != nil {
		t.Errorf("a second time: %v, %v", found, err)
	}
}

// A restore brings back the links an app made in its folders, and none at the
// top, however the path leads there.
func TestReplacementLinksStayBelowTheTop(t *testing.T) {
	s := newTestStore(t)
	site, _, err := s.Create()
	if err != nil {
		t.Fatal(err)
	}
	project(t, s, site)
	rep, err := s.BeginReplace(site)
	if err != nil {
		t.Fatal(err)
	}
	defer rep.Abort()
	if err := rep.SaveFile("app/index.js", strings.NewReader("ok")); err != nil {
		t.Fatal(err)
	}
	if err := rep.Symlink("app/up", ".."); err != nil {
		t.Errorf("a link in a folder: %v", err)
	}
	for _, rel := range []string{"data", "app/up/data"} {
		if err := rep.Symlink(rel, "app"); !errors.Is(err, ErrLinkMove) {
			t.Errorf("a link at %s: %v", rel, err)
		}
	}
	if err := rep.Commit(); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(filepath.Join(site.FilesDir(), "data")); !os.IsNotExist(err) {
		t.Errorf("data is there: %v, %v", fi, err)
	}
}
