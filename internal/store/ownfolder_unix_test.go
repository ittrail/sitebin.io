//go:build unix

package store

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// closeContent gives the site's folder name, files/ or files/_raw, the
// permissions mode for the time of the test.
func closeContent(t *testing.T, site *Site, name string, mode fs.FileMode) {
	t.Helper()
	dir := filepath.Join(site.dir, filepath.FromSlash(name))
	if err := os.Chmod(dir, mode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
}

func ownerMode(t *testing.T, site *Site, name string) fs.FileMode {
	t.Helper()
	fi, err := os.Lstat(filepath.Join(site.dir, filepath.FromSlash(name)))
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

// Sitebin's own folders of a site are open to it again whatever closed them,
// and then the site can be changed as before. If visitors could not get at
// anything in them, the site is closed to them from then on. One that lacks
// nothing is not touched, and nothing is marked for it.
func TestReopenContent(t *testing.T) {
	s, r := observed(t)
	for _, viewer := range []bool{false, true} {
		for _, mode := range []fs.FileMode{0, 0o077, 0o300, 0o500, 0o600} {
			site, _, err := s.Create()
			if err != nil {
				t.Fatal(err)
			}
			closed := []string{"files"}
			if viewer {
				if err := s.Update(site, func(m *Meta) error { m.Mode = ModeViewer; return nil }); err != nil {
					t.Fatal(err)
				}
				closed = []string{"files/_raw", "files"} // the inner one first, while it can be reached
			}
			if err := s.SaveFile(site, "sub/a.txt", strings.NewReader("a")); err != nil {
				t.Fatal(err)
			}
			for _, name := range closed {
				closeContent(t, site, name, mode)
			}
			r.take()
			if opened, err := s.ReopenContent(site); !opened || err != nil {
				t.Errorf("viewer %v, %04o: ReopenContent = %v, %v", viewer, mode, opened, err)
			}
			sameSet(t, "the reopening", r.take(), want(SiteUnit(site.ViewID)))
			if now := reload(t, s, site); (now.Meta.Closed != nil) != (mode&0o100 == 0) || (site.Meta.Closed != nil) != (now.Meta.Closed != nil) ||
				!now.Meta.UpdatedAt.Equal(site.Meta.UpdatedAt) {
				t.Errorf("viewer %v, %04o: closed to visitors since %v, last change %v", viewer, mode, now.Meta.Closed, now.Meta.UpdatedAt)
			}
			for _, name := range []string{"files", closed[0]} {
				if got := ownerMode(t, site, name); got != 0o755 {
					t.Errorf("viewer %v, %04o: %s is %04o afterwards", viewer, mode, name, got)
				}
			}
			if err := s.SaveFile(site, "b.txt", strings.NewReader("b")); err != nil {
				t.Errorf("viewer %v, %04o: SaveFile afterwards = %v", viewer, mode, err)
			}
			r.take()
			if opened, err := s.ReopenContent(site); opened || err != nil {
				t.Errorf("viewer %v, %04o: once more = %v, %v", viewer, mode, opened, err)
			}
			if got := r.take(); len(got) != 0 {
				t.Errorf("nothing was to do, but %v is marked", got)
			}
		}
	}
	site, _, _ := s.Create()
	closeContent(t, site, "files", 0o710)
	if opened, err := s.ReopenContent(site); opened || err != nil || ownerMode(t, site, "files") != 0o710 {
		t.Errorf("a folder its owner lacks nothing on: %v, %v, %04o", opened, err, ownerMode(t, site, "files"))
	}
	if err := s.Delete(site); err != nil {
		t.Fatal(err)
	}
	if opened, err := s.ReopenContent(site); opened || !errors.Is(err, ErrNotFound) {
		t.Errorf("a site that is gone: %v, %v", opened, err)
	}
}

// What a lock holds is evidence, and a backup needs it as much as the rest:
// the folder is opened, and the lock stays. A site that was deleted is left to
// what removes it.
func TestReopenContentOfALockedSite(t *testing.T) {
	s, r := observed(t)
	for by, want := range map[string]bool{LockByAdmin: true, LockByScanner: true, LockByDelete: false} {
		site, _, _ := s.Create()
		if err := s.Update(site, func(m *Meta) error {
			m.Locked = &SiteLock{By: by, At: time.Now()}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		closeContent(t, site, "files", 0)
		r.take()
		if opened, err := s.ReopenContent(site); opened != want || err != nil {
			t.Errorf("locked by %s: ReopenContent = %v, %v", by, opened, err)
		}
		now := reload(t, s, site)
		if (ownerMode(t, site, "files") == 0o755) != want || (now.Meta.Closed != nil) != want || now.Meta.Locked == nil || now.Meta.Locked.By != by {
			t.Errorf("locked by %s: the folder is %04o, closed %v, lock %+v", by, ownerMode(t, site, "files"), now.Meta.Closed, now.Meta.Locked)
		}
		if got := r.take(); (len(got) != 0) != want {
			t.Errorf("locked by %s: %v is marked", by, got)
		}
	}
}

// A site stays closed to visitors through every sweep and every change, until
// its owner opens it.
func TestAClosedSiteStaysClosed(t *testing.T) {
	s, _ := observed(t)
	site, _, _ := s.Create()
	closeContent(t, site, "files", 0)
	if opened, err := s.ReopenContent(site); !opened || err != nil {
		t.Fatal(opened, err)
	}
	since := *site.Meta.Closed
	if err := s.SaveFile(site, "index.html", strings.NewReader("new")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(site.FilesDir(), 0); err != nil {
		t.Fatal(err)
	}
	if opened, err := s.ReopenContent(site); !opened || err != nil {
		t.Fatal(opened, err)
	}
	if now := reload(t, s, site); now.Meta.Closed == nil || !now.Meta.Closed.Equal(since) {
		t.Errorf("closed since %v, want %v", now.Meta.Closed, since)
	}
}

// As long as the content folder is closed every answer says that it is, and
// none passes for an empty site. The site can be deleted all the same.
func TestAClosedContentFolderIsNamed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission bits do not bind root")
	}
	s := newTestStore(t)
	for _, viewer := range []bool{false, true} {
		for _, mode := range []fs.FileMode{0, 0o300, 0o600} {
			site, _, _ := s.Create()
			if viewer {
				if err := s.Update(site, func(m *Meta) error { m.Mode = ModeViewer; return nil }); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.SaveFile(site, "a.txt", strings.NewReader("a")); err != nil {
				t.Fatal(err)
			}
			closeContent(t, site, strings.TrimPrefix(filepath.ToSlash(site.ContentDir()), filepath.ToSlash(site.dir)+"/"), mode)
			for what, do := range map[string]func() error{
				"SiteUsage":    func() error { _, err := s.SiteUsage(site); return err },
				"ListFiles":    func() error { _, err := s.ListFiles(site); return err },
				"ListDir":      func() error { _, _, err := s.ListDir(site, ""); return err },
				"ZipContent":   func() error { return s.ZipContent(site, io.Discard) },
				"SaveFile":     func() error { return s.SaveFile(site, "b.txt", strings.NewReader("b")) },
				"DeleteFile":   func() error { return s.DeleteFile(site, "a.txt") },
				"ClearFiles":   func() error { return s.ClearFiles(site) },
				"BeginMerge":   func() error { _, err := s.BeginMerge(site); return err },
				"BeginReplace": func() error { _, err := s.BeginReplace(site); return err },
			} {
				if err := do(); !errors.Is(err, ErrUnreadable) || !OwnFolder(err) || strings.Contains(err.Error(), site.dir) {
					t.Errorf("viewer %v, %04o: %s = %v", viewer, mode, what, err)
				}
			}
			if !viewer { // whose pages are beside its files
				if root, err := OpenServedRoot(site); !errors.Is(err, ErrUnreadable) || !OwnFolder(err) || strings.Contains(err.Error(), site.dir) {
					t.Errorf("%04o: OpenServedRoot = %v, %v", mode, root, err)
				}
			}
			if _, unread, err := s.ScanSite(site); err != nil || unread.Count != 1 || len(unread.First) != 1 || unread.First[0] != "/" {
				t.Errorf("viewer %v, %04o: ScanSite says of what it could not read: %+v, %v", viewer, mode, unread, err)
			}
			if err := s.Delete(site); err != nil {
				t.Errorf("viewer %v, %04o: Delete = %v", viewer, mode, err)
			}
			if _, err := os.Lstat(site.dir); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("viewer %v, %04o: the site's folder is still there: %v", viewer, mode, err)
			}
		}
	}
	// A closed folder in the content is another matter: that one can go.
	site, _, _ := s.Create()
	write(t, site, "sub/a.txt", "a")
	perm(t, site, "sub", 0)
	if _, err := s.SiteUsage(site); !errors.Is(err, ErrUnreadable) || OwnFolder(err) {
		t.Errorf("SiteUsage with a closed folder in the content = %v", err)
	}
}
