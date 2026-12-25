package store

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/fsx/fsxtest"
)

// A folder that is not Sitebin's own cannot be opened: every change in it is
// refused with its name, and an atomic upload before anything of it moves.
func TestAFolderOfSomebodyElseIsNamed(t *testing.T) {
	asRoot := fsxtest.AsUser(t)
	s := newTestStore(t)
	site, _, _ := s.Create()
	write(t, site, "app/index.js", "ok")
	dir := site.ContentDir()
	t.Cleanup(func() {
		asRoot(func() { os.RemoveAll(filepath.Join(dir, "ro")); os.RemoveAll(filepath.Join(dir, "shut")) })
	})
	asRoot(func() {
		write(t, site, "ro/f.txt", "old")
	})
	merge := func(rels ...string) error {
		m, err := s.BeginMerge(site)
		if err != nil {
			return err
		}
		defer m.Abort()
		for _, rel := range rels {
			if err := m.SaveFile(rel, strings.NewReader("new")); err != nil {
				return err
			}
		}
		return m.Commit()
	}
	for what, err := range map[string]error{
		"a delete":               s.DeleteFile(site, "ro/f.txt"),
		"an upload":              s.SaveFile(site, "ro/g.txt", strings.NewReader("new")),
		"an upload over a file":  s.SaveFile(site, "ro/f.txt", strings.NewReader("new")),
		"an upload to a new one": s.SaveFile(site, "ro/new/g.txt", strings.NewReader("new")),
		"an atomic upload":       merge("app/index.js", "ro/new/g.txt"),
	} {
		if !errors.Is(err, ErrReadOnly) || err.Error() != ErrReadOnly.Error()+": ro" {
			t.Errorf("%s = %v, want ErrReadOnly and the folder's name", what, err)
		}
	}
	holds(t, site, "app/index.js", "ok")
	holds(t, site, "ro/f.txt", "old")
	if left, _ := filepath.Glob(filepath.Join(site.Dir(), replaceCommitPrefix+"*")); len(left) != 0 {
		t.Errorf("the upload was left in %v", left)
	}

	asRoot(func() {
		write(t, site, "shut/f.txt", "old")
		if err := os.Chmod(filepath.Join(dir, "shut"), 0o700); err != nil {
			t.Error(err)
		}
	})
	if err := s.DeleteFile(site, "shut"); !errors.Is(err, ErrReadOnly) || err.Error() != ErrReadOnly.Error()+": shut" {
		t.Errorf("a delete of the whole folder = %v, want ErrReadOnly and its name", err)
	}
}

// theirs makes a folder of somebody else's in the site's files, with a file in
// it when full, and removes it when the test ends.
func theirs(t *testing.T, asRoot func(func()), site *Site, rel string, mode fs.FileMode, full bool) {
	t.Helper()
	p := filepath.Join(site.FilesDir(), filepath.FromSlash(rel))
	t.Cleanup(func() { asRoot(func() { os.RemoveAll(p) }) })
	asRoot(func() {
		if err := os.Mkdir(p, 0o755); err != nil {
			t.Error(err)
		}
		if full {
			write(t, site, rel+"/f", "old")
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Error(err)
		}
	})
}

// kept checks that the site still has everything, and nothing of an upload.
func kept(t *testing.T, site *Site, rels ...string) {
	t.Helper()
	for _, rel := range rels {
		holds(t, site, rel, "old")
	}
	if left, _ := filepath.Glob(filepath.Join(site.Dir(), replaceCommitPrefix+"*")); len(left) != 0 {
		t.Errorf("the upload was left in %v", left)
	}
}

// A replace that cannot remove everything removes nothing: the site stays as
// it was, unheld, and the answer names the folder.
func TestAReplaceThatCannotClearTheSiteTouchesNothing(t *testing.T) {
	asRoot := fsxtest.AsUser(t)
	s, _ := guardedStore(t)
	for name, c := range map[string]struct {
		rel  string
		mode fs.FileMode
	}{"closed": {"data", 0o700}, "read-only": {"data", 0o755}, "in a closed folder": {"shut/data", 0o755}} {
		t.Run(name, func(t *testing.T) {
			site, _, _ := s.Create()
			for _, rel := range []string{"about/index.html", "index.html", "shut/f", "zoo/index.html"} {
				write(t, site, rel, "old")
			}
			theirs(t, asRoot, site, c.rel, c.mode, true)
			shut := filepath.Join(site.FilesDir(), "shut")
			if err := os.Chmod(shut, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(shut, 0o755) })
			want := ErrReadOnly.Error() + ": " + c.rel
			replace := func() error {
				r, err := s.BeginReplace(site)
				if err != nil {
					return err
				}
				defer r.Abort()
				if err := r.SaveFile("index.html", strings.NewReader(kit)); err != nil {
					return err
				}
				return r.Commit()
			}
			for what, err := range map[string]error{"a replace": replace(), "ClearFiles": s.ClearFiles(site)} {
				if !errors.Is(err, ErrReadOnly) || err.Error() != want {
					t.Errorf("%s = %v, want %q", what, err, want)
				}
			}
			if fi, err := os.Lstat(shut); err != nil || fi.Mode().Perm() != 0 {
				t.Errorf("shut is %v, %v; want it closed", fi, err)
			}
			if err := os.Chmod(shut, 0o755); err != nil {
				t.Fatal(err)
			}
			kept(t, site, "about/index.html", "index.html", "shut/f", "zoo/index.html")
			if m := reload(t, s, site).Meta; m.Locked != nil || m.Abuse != nil {
				t.Errorf("the site is held for what it never got: %+v, %+v", m.Locked, m.Abuse)
			}
		})
	}
	t.Run("an empty one can go", func(t *testing.T) {
		site, _, _ := s.Create()
		write(t, site, "index.html", "old")
		theirs(t, asRoot, site, "data", 0o755, false)
		if err := staged(s.BeginReplace, site, "index.html"); err != nil {
			t.Fatal(err)
		}
		gone(t, site, "data")
		holds(t, site, "index.html", "new")
	})
}

// A replace that fails leaves the rest of the site as closed as it was.
func TestAFailedReplaceOpensNothing(t *testing.T) {
	asRoot := fsxtest.AsUser(t)
	s := newTestStore(t)
	site, _, _ := s.Create()
	stillClosed := closedTree(t, site, "page")
	theirs(t, asRoot, site, "aaa", 0o755, true)
	if err := s.ClearFiles(site); err == nil {
		t.Fatal("the folder should have kept the site from being emptied")
	}
	stillClosed("after a failed replace")
}

// A closed folder is deleted with everything in it or stays as it is.
func TestADeleteOfAClosedFolderIsWholeOrNothing(t *testing.T) {
	asRoot := fsxtest.AsUser(t)
	s := newTestStore(t)
	site, _, _ := s.Create()
	for _, rel := range []string{"shut/a/f", "shut/z/f"} {
		write(t, site, rel, "old")
	}
	theirs(t, asRoot, site, "shut/m", 0o755, true)
	shut := filepath.Join(site.FilesDir(), "shut")
	if err := os.Chmod(shut, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteFile(site, "shut"); !errors.Is(err, ErrReadOnly) || err.Error() != ErrReadOnly.Error()+": shut/m" {
		t.Errorf("DeleteFile = %v, want ErrReadOnly and shut/m", err)
	}
	if fi, err := os.Lstat(shut); err != nil || fi.Mode().Perm() != 0 {
		t.Errorf("shut is %v, %v; want it closed", fi, err)
	}
	if err := os.Chmod(shut, 0o755); err != nil {
		t.Fatal(err)
	}
	kept(t, site, "shut/a/f", "shut/z/f", "shut/m/f")

	// Nobody can look into this one, but it is empty.
	theirs(t, asRoot, site, "data", 0o700, false)
	if err := s.DeleteFile(site, "data"); err != nil {
		t.Errorf("DeleteFile of an empty closed folder = %v", err)
	}
	gone(t, site, "data")
}

// In a folder everybody may write to, but where only its owner may replace a
// file, an atomic upload over such a file is refused before any of it moves.
func TestAnAtomicUploadOverAFileOfSomebodyElse(t *testing.T) {
	asRoot := fsxtest.AsUser(t)
	s := newTestStore(t)
	site, _, _ := s.Create()
	write(t, site, "app/index.js", "old")
	theirs(t, asRoot, site, "tmp", 0o777|fs.ModeSticky, true)
	err := staged(s.BeginMerge, site, "app/index.js", "tmp/new", "tmp/f")
	if !errors.Is(err, ErrReadOnly) || err.Error() != ErrReadOnly.Error()+": tmp" {
		t.Errorf("an atomic upload = %v, want ErrReadOnly and tmp", err)
	}
	kept(t, site, "app/index.js", "tmp/f")
	if err := staged(s.BeginMerge, site, "app/index.js", "tmp/new"); err != nil {
		t.Errorf("one beside it = %v", err)
	}
	holds(t, site, "tmp/new", "new")
}

// A replace, or a clearing, that is refused because it cannot remove a folder
// changed nothing: the dump of an earlier restore still waits, and the refused
// one's is gone. The database it is of is still the site's.
func TestARefusedReplaceKeepsTheWaitingDump(t *testing.T) {
	asRoot := fsxtest.AsUser(t)
	s, site := dbSite(t)
	write(t, site, "app/index.js", "old")
	asRoot(func() {
		write(t, site, "shut/f.txt", "old")
		if err := os.Chmod(filepath.Join(site.ContentDir(), "shut"), 0o700); err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(func() { asRoot(func() { os.RemoveAll(filepath.Join(site.ContentDir(), "shut")) }) })
	pending := filepath.Join(s.root, "db-restore", site.ViewID, "db.mysql.sql")
	was, err := os.ReadFile(pending)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := s.BeginReplace(site)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(rep.SaveFile("app/index.js", strings.NewReader("new")),
		rep.SaveDump("db.mysql.sql", strings.NewReader("the refused restore's"))); err != nil {
		t.Fatal(err)
	}
	for what, err := range map[string]error{"a replace": rep.Commit(), "a clearing": s.ClearFiles(site)} {
		if !errors.Is(err, ErrReadOnly) {
			t.Errorf("%s = %v, want ErrReadOnly", what, err)
		}
	}
	holds(t, site, "app/index.js", "old")
	if b, err := os.ReadFile(pending); err != nil || string(b) != string(was) {
		t.Errorf("the dump that waits is %q, %v, want %q", b, err, was)
	}
	if left, _ := filepath.Glob(filepath.Join(s.root, "tmp", "*")); len(left) != 0 {
		t.Errorf("left in tmp: %v", left)
	}
}

// What a swap of an earlier restore's database set aside goes with the content.
// When it cannot, the replace is refused before anything changed.
func TestAReplaceThatCannotRemoveASetAsideDatabase(t *testing.T) {
	asRoot := fsxtest.AsUser(t)
	s, site := dbSite(t)
	write(t, site, "app/index.js", "old")
	aside := filepath.Join(site.Dir(), DatabaseSwapPrefix+"db")
	asRoot(func() {
		put(t, aside, map[string]string{"old/ibdata1": "somebody else's"})
		if err := os.Chmod(aside, 0o700); err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(func() { asRoot(func() { os.RemoveAll(aside) }) })
	rep, err := s.BeginReplace(site)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(rep.SaveFile("app/index.js", strings.NewReader("new")),
		rep.SaveDump("db.mysql.sql", strings.NewReader("the refused restore's"))); err != nil {
		t.Fatal(err)
	}
	for what, err := range map[string]error{"a replace": rep.Commit(), "a clearing": s.ClearFiles(site)} {
		if !errors.Is(err, ErrReadOnly) {
			t.Errorf("%s = %v, want ErrReadOnly", what, err)
		}
	}
	holds(t, site, "app/index.js", "old")
	if got, err := s.PendingDatabases(site); err != nil || len(got) != 1 || got[0].Path == "" || got[0].Bytes != int64(len("the dump")) {
		t.Errorf("the dump that waited: %+v, %v", got, err)
	}
}

// Nor is a site held for files that such a replace did not bring.
func TestAReplaceRefusedForASetAsideDatabaseHoldsNoSite(t *testing.T) {
	asRoot := fsxtest.AsUser(t)
	s, _ := guardedStore(t)
	site, _, err := s.Create()
	if err != nil {
		t.Fatal(err)
	}
	write(t, site, "old.html", "old")
	aside := filepath.Join(site.Dir(), DatabaseSwapPrefix+"db")
	asRoot(func() {
		put(t, aside, map[string]string{"old/ibdata1": "somebody else's"})
		if err := os.Chmod(aside, 0o700); err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(func() { asRoot(func() { os.RemoveAll(aside) }) })
	rep, err := s.BeginReplace(site)
	if err != nil {
		t.Fatal(err)
	}
	if err := rep.SaveFile("index.html", strings.NewReader(kit)); err != nil {
		t.Fatal(err)
	}
	if err := rep.Commit(); !errors.Is(err, ErrReadOnly) {
		t.Errorf("Commit = %v, want ErrReadOnly", err)
	}
	if m := reload(t, s, site).Meta; m.Locked != nil || m.Abuse != nil {
		t.Errorf("the site is held for what it never got: %+v, %+v", m.Locked, m.Abuse)
	}
	kept(t, site, "old.html")
	gone(t, site, "index.html")
}

// A clearing that ends halfway leaves the rest of the files, and no dump that
// would be loaded beside them. The next start says what they are.
func TestAClearingThatFailsLeavesNoDump(t *testing.T) {
	asRoot := fsxtest.AsUser(t)
	s, site := dbSite(t)
	// Somebody else's, and nested deeper than anybody looks beforehand.
	deep := filepath.Join(site.ContentDir(), filepath.FromSlash(strings.Repeat("d/", fsx.MaxDepth+3)))
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	asRoot(func() { put(t, deep, map[string]string{"theirs/f": "somebody else's"}) })
	t.Cleanup(func() { asRoot(func() { os.RemoveAll(site.ContentDir()) }) })
	if err := s.ClearFiles(site); err == nil {
		t.Fatal("the clearing did not fail")
	}
	if got, err := s.PendingDatabases(site); err != nil || len(got) != 1 || got[0].Path != "" || got[0].Note == "" {
		t.Errorf("waiting: %+v, %v; want a note and no dump", got, err)
	}
}
