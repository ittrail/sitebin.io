//go:build unix

package store

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// hasPerm checks the permissions of rel in the site's files (perm sets them).
func hasPerm(t *testing.T, site *Site, rel string, want fs.FileMode) {
	t.Helper()
	fi, err := os.Lstat(filepath.Join(site.FilesDir(), filepath.FromSlash(rel)))
	if err != nil || fi.Mode().Perm() != want {
		t.Errorf("%s is %v, %v; want %v", rel, fi, err, want)
	}
}

func gone(t *testing.T, site *Site, rel string) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(site.FilesDir(), filepath.FromSlash(rel))); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s is still there: %v", rel, err)
	}
}

// Such a folder is Sitebin's own: files in it are deleted, replaced and added
// as anywhere, and it stays read-only.
func TestChangesInAReadOnlyFolder(t *testing.T) {
	s := newTestStore(t)
	upload := func(put func(site *Site, rel string) error) func(t *testing.T, site *Site) {
		return func(t *testing.T, site *Site) {
			for _, rel := range []string{"ro/f.txt", "ro/new.txt", "ro/sub/dir/new.txt"} {
				if err := put(site, rel); err != nil {
					t.Errorf("%s: %v", rel, err)
				}
				holds(t, site, rel, "new")
			}
			holds(t, site, "ro/keep.txt", "keep")
		}
	}
	for name, change := range map[string]func(t *testing.T, site *Site){
		"a delete": func(t *testing.T, site *Site) {
			if err := s.DeleteFile(site, "ro/f.txt"); err != nil {
				t.Error(err)
			}
			gone(t, site, "ro/f.txt")
			// The last file of a folder in it takes that folder along.
			if err := s.DeleteFile(site, "ro/inner/g.txt"); err != nil {
				t.Error(err)
			}
			gone(t, site, "ro/inner")
			holds(t, site, "ro/keep.txt", "keep")
		},
		"an upload": upload(func(site *Site, rel string) error {
			return s.SaveFile(site, rel, strings.NewReader("new"))
		}),
		"an archive": upload(func(site *Site, rel string) error {
			b := makeZip(t, map[string]string{rel: "new"}, false)
			return s.ExtractZip(site, strings.NewReader(string(b)), int64(len(b)))
		}),
		"an atomic upload": upload(func(site *Site, rel string) error {
			m, err := s.BeginMerge(site)
			if err != nil {
				return err
			}
			defer m.Abort()
			if err := m.SaveFile(rel, strings.NewReader("new")); err != nil {
				return err
			}
			return m.Commit()
		}),
	} {
		t.Run(name, func(t *testing.T) {
			site, _, _ := s.Create()
			write(t, site, "ro/f.txt", "old")
			write(t, site, "ro/keep.txt", "keep")
			write(t, site, "ro/inner/g.txt", "g")
			perm(t, site, "ro", 0o555)
			change(t, site)
			hasPerm(t, site, "ro", 0o555)
			if left, _ := filepath.Glob(filepath.Join(site.FilesDir(), "ro", "*.sbtmp*")); len(left) != 0 {
				t.Errorf("left behind: %v", left)
			}
		})
	}
	// An upload that fails leaves nothing there, not its temp file either; a
	// crashed one's is replaced.
	site, _, _ := s.Create()
	write(t, site, "ro/f.txt.sbtmp", "left by a crash")
	perm(t, site, "ro", 0o555)
	cut := errors.New("cut off")
	if err := s.SaveFile(site, "ro/f.txt", &cutOff{err: cut}); !errors.Is(err, cut) {
		t.Errorf("SaveFile = %v, want the reader's error", err)
	}
	hasPerm(t, site, "ro", 0o555)
	if es, err := os.ReadDir(filepath.Join(site.FilesDir(), "ro")); err != nil || len(es) != 0 {
		t.Errorf("the folder holds %v, %v; want nothing", es, err)
	}
}

// A content folder an FTP client left read-only is replaced and emptied as
// any other.
func TestReplaceInAReadOnlyContentFolder(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	write(t, site, "about/index.html", "old")
	write(t, site, "index.html", "old")
	perm(t, site, ".", 0o555)
	if err := staged(s.BeginReplace, site, "a.txt", "index.html"); err != nil {
		t.Fatalf("replace = %v", err)
	}
	hasPerm(t, site, ".", 0o555)
	holds(t, site, "a.txt", "new")
	holds(t, site, "index.html", "new")
	gone(t, site, "about")
	if err := s.ClearFiles(site); err != nil {
		t.Fatalf("ClearFiles = %v", err)
	}
	hasPerm(t, site, ".", 0o555)
	gone(t, site, "index.html")
}

// staged uploads "new" to each path in one step: with BeginReplace as the
// site's whole content, with BeginMerge as an atomic upload.
func staged(begin func(*Site) (*Replacement, error), site *Site, rels ...string) error {
	r, err := begin(site)
	if err != nil {
		return err
	}
	defer r.Abort()
	for _, rel := range rels {
		if err := r.SaveFile(rel, strings.NewReader("new")); err != nil {
			return err
		}
	}
	return r.Commit()
}

// A link of an app's to a folder of the site is that folder, also when it is
// read-only, and a delete below the link leaves the link.
func TestChangesBehindALinkInTheSite(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	for _, f := range []string{"f", "g", "keep"} {
		write(t, site, "releases/1/"+f, "old")
	}
	link := filepath.Join(site.FilesDir(), "current")
	if err := os.Symlink("releases/1", link); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []fs.FileMode{0o755, 0o555} {
		perm(t, site, "releases/1", mode)
		for what, err := range map[string]error{
			"an upload":        s.SaveFile(site, "current/f", strings.NewReader("new")),
			"an atomic upload": staged(s.BeginMerge, site, "current/g", "current/sub/h"),
		} {
			if err != nil {
				t.Errorf("%o: %s = %v", mode, what, err)
			}
		}
		for _, f := range []string{"f", "g", "sub/h"} {
			holds(t, site, "releases/1/"+f, "new")
			if err := s.DeleteFile(site, "current/"+f); err != nil {
				t.Errorf("%o: a delete of %s = %v", mode, f, err)
			}
			gone(t, site, "releases/1/"+f)
		}
		holds(t, site, "releases/1/keep", "old")
		hasPerm(t, site, "releases/1", mode)
		if fi, err := os.Lstat(link); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
			t.Fatalf("%o: the link is %v, %v", mode, fi, err)
		}
	}
}

// An atomic upload through a link that leads out of the site is refused alike
// whatever is there, before any of it moves, and so is one through a link to
// nothing.
func TestAnAtomicUploadThroughALinkOutOfTheSite(t *testing.T) {
	s := newTestStore(t)
	other, _, _ := s.Create()
	write(t, other, "there/f", "theirs")
	site, _, _ := s.Create()
	write(t, site, "app/index.js", "old")
	for name, to := range map[string]string{
		"a folder of another site": filepath.Join(other.FilesDir(), "there"),
		"no folder there":          filepath.Join(other.FilesDir(), "missing"),
		"a folder all may write":   os.TempDir(),
		"one nobody may":           "/etc",
		"nothing in the site":      "../missing",
	} {
		link := filepath.Join(site.FilesDir(), "app", "probe")
		os.Remove(link)
		if err := os.Symlink(to, link); err != nil {
			t.Fatal(err)
		}
		for _, rel := range []string{"app/probe/x", "app/probe/new/x"} {
			err := staged(s.BeginMerge, site, "app/index.js", rel)
			if !errors.Is(err, ErrBadPath) || err.Error() != ErrBadPath.Error()+": "+rel {
				t.Errorf("%s: %s = %v, want ErrBadPath", name, rel, err)
			}
		}
		holds(t, site, "app/index.js", "old")
	}
	holds(t, other, "there/f", "theirs")
}

// cutOff is an upload that breaks off.
type cutOff struct{ err error }

func (c *cutOff) Read([]byte) (int, error) { return 0, c.err }
