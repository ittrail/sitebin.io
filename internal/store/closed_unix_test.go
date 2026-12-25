//go:build unix

package store

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/internal/fsx"
)

// Nobody can look into a closed folder and delete what is in it file by
// file, so it can be deleted as a whole, whatever it lacks. Then the site can
// be counted again, and changed.
func TestDeleteAFolderNobodyCanRead(t *testing.T) {
	s, r := observed(t)
	for name, mode := range map[string]fs.FileMode{"nothing": 0, "no names": 0o300, "names only": 0o600, "write only": 0o200} {
		t.Run(name, func(t *testing.T) {
			site, _, _ := s.Create()
			write(t, site, "app/index.js", "ok")
			write(t, site, "app/cache/f", "f")
			write(t, site, "app/cache/deep/er/g", "g")
			perm(t, site, "app/cache/deep", 0)
			perm(t, site, "app/cache", mode)
			r.take()
			if err := s.DeleteFile(site, "app/cache"); err != nil {
				t.Fatalf("DeleteFile = %v", err)
			}
			sameSet(t, "the delete", r.take(), want(SiteUnit(site.ViewID)))
			gone(t, site, "app/cache")
			holds(t, site, "app/index.js", "ok")
			if err := s.SaveFile(site, "app/new.js", strings.NewReader("new")); err != nil {
				t.Errorf("SaveFile afterwards = %v", err)
			}
		})
	}
	t.Run("the last thing in its folder", func(t *testing.T) {
		site, _, _ := s.Create()
		write(t, site, "app/cache/f", "f")
		perm(t, site, "app/cache", 0)
		if err := s.DeleteFile(site, "app/cache"); err != nil {
			t.Fatal(err)
		}
		gone(t, site, "app") // as when a file was the last
	})
	t.Run("in a read-only folder", func(t *testing.T) {
		site, _, _ := s.Create()
		write(t, site, "app/index.js", "ok")
		write(t, site, "app/cache/f", "f")
		perm(t, site, "app/cache", 0)
		perm(t, site, "app", 0o555)
		if err := s.DeleteFile(site, "app/cache"); err != nil {
			t.Fatal(err)
		}
		gone(t, site, "app/cache")
		hasPerm(t, site, "app", 0o555)
	})
}

// Only such a folder: one that can be opened goes file by file, as ever, and
// what is below a closed one is answered with the closed one's name.
func TestDeleteFileKeepsEveryOtherFolder(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	write(t, site, "open/cache/f", "f")
	write(t, site, "ro/f", "f")
	perm(t, site, "ro", 0o555)
	perm(t, site, "open/cache", 0)
	write(t, site, "enter/sub/f", "f")
	perm(t, site, "enter", 0o300)
	if err := s.DeleteFile(site, "enter/sub"); !errors.Is(err, ErrUnreadable) || !strings.HasSuffix(err.Error(), ": enter") {
		t.Errorf("DeleteFile of an open folder below a closed one = %v, want ErrUnreadable and enter", err)
	}
	for _, rel := range []string{"open", "ro"} {
		if err := s.DeleteFile(site, rel); !errors.Is(err, ErrBadPath) {
			t.Errorf("DeleteFile(%s) = %v, want ErrBadPath", rel, err)
		}
	}
	err := s.DeleteFile(site, "open/cache/f")
	if !errors.Is(err, ErrUnreadable) || !strings.HasSuffix(err.Error(), ": open/cache") {
		t.Errorf("DeleteFile below it = %v, want ErrUnreadable with its name", err)
	}
	hasPerm(t, site, "open/cache", 0)

	// A locked site keeps it as evidence.
	if _, err := s.SetLock(site, &SiteLock{Reason: "evidence"}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteFile(site, "open/cache"); !errors.Is(err, ErrLocked) {
		t.Errorf("DeleteFile on a locked site = %v, want ErrLocked", err)
	}
	hasPerm(t, site, "open/cache", 0)
}

// A folder nested too deep cannot be read either, but is not closed: whoever
// answers can tell the two apart.
func TestTooDeepIsNotClosed(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	tooDeep(t, site, "deep")
	if _, _, err := s.Usage(site); !errors.Is(err, ErrUnreadable) || !errors.Is(err, fsx.ErrTooDeep) || !strings.HasPrefix(err.Error(), ErrUnreadable.Error()+": deep/d/") {
		t.Errorf("Usage = %v, want ErrUnreadable and fsx.ErrTooDeep", err)
	}
	if es, _, err := s.ListDir(site, ""); err != nil || len(es) != 1 || es[0].Closed {
		t.Errorf("listed %+v, %v", es, err)
	}
	if err := s.DeleteFile(site, "deep"); !errors.Is(err, ErrBadPath) {
		t.Errorf("DeleteFile = %v, want ErrBadPath", err)
	}
	site, _, _ = s.Create()
	write(t, site, "shut/f", "f")
	perm(t, site, "shut", 0)
	if _, _, err := s.Usage(site); !errors.Is(err, ErrUnreadable) || errors.Is(err, fsx.ErrTooDeep) {
		t.Errorf("Usage past a closed folder = %v", err)
	}
}

// The listing says which folders cannot be opened, whatever they lack, and
// opening one, or one below it, answers its name.
func TestListDirMarksClosedFolders(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	for _, d := range []string{"names", "none", "ok", "ro"} {
		write(t, site, "app/"+d+"/sub/f", "f")
	}
	perm(t, site, "app/names", 0o600)
	perm(t, site, "app/none", 0)
	perm(t, site, "app/ro", 0o555)
	es, _, err := s.ListDir(site, "app")
	if err != nil {
		t.Fatal(err)
	}
	var closed []string
	for _, e := range es {
		if e.Closed {
			closed = append(closed, e.Name)
		}
	}
	if len(es) != 4 || !slices.Equal(closed, []string{"names", "none"}) {
		t.Errorf("listed %+v, want names and none marked closed", es)
	}
	// The folder that is listed counts, not the way to it.
	if err := os.Symlink("app", filepath.Join(site.FilesDir(), "link")); err != nil {
		t.Fatal(err)
	}
	if behind, _, err := s.ListDir(site, "link"); err != nil || !slices.Equal(behind, es) {
		t.Errorf("listed behind a link %+v, %v; want %+v", behind, err, es)
	}
	for _, rel := range []string{"app/names", "app/names/sub", "app/none", "app/none/sub"} {
		_, _, err := s.ListDir(site, rel)
		if want := ": " + strings.TrimSuffix(rel, "/sub"); !errors.Is(err, ErrUnreadable) || !strings.HasSuffix(err.Error(), want) {
			t.Errorf("ListDir(%s) = %v, want ErrUnreadable and %q", rel, err, want)
		}
	}
	// The content folder itself has a name too.
	perm(t, site, ".", 0o600)
	if _, _, err := s.ListDir(site, ""); !errors.Is(err, ErrUnreadable) || err.Error() != ErrUnreadable.Error()+": /" {
		t.Errorf("ListDir of the content folder = %v, want ErrUnreadable and /", err)
	}
}
