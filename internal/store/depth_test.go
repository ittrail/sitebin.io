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

	"github.com/ittrail/sitebin.io/internal/abuse"
)

// write puts a file at rel in the site's files, as an app does: past every
// check.
func write(t *testing.T, site *Site, rel, body string) {
	t.Helper()
	p := filepath.Join(site.FilesDir(), filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// nested is a path of n folders.
func nested(n int) string { return strings.TrimSuffix(strings.Repeat("d/", n), "/") }

// Every way a path gets into a site takes one at the limit and refuses the
// next deeper one, without leaving a part of it.
func TestFoldersEndAtTheSameDepthOnEveryWayIn(t *testing.T) {
	s := newTestStore(t)
	replacing := func(begin func(*Site) (*Replacement, error), put func(*Replacement) error) func(*Site) error {
		return func(site *Site) error {
			r, err := begin(site)
			if err != nil {
				return err
			}
			defer r.Abort()
			if err := put(r); err != nil {
				return err
			}
			return r.Commit()
		}
	}
	x := func() io.Reader { return strings.NewReader("x") }
	// Each puts something into the folder dir, or makes it.
	for name, in := range map[string]func(site *Site, dir string) error{
		"SaveFile": func(site *Site, dir string) error { return s.SaveFile(site, dir+"/f", x()) },
		"ExtractZip": func(site *Site, dir string) error {
			b := makeZip(t, map[string]string{dir + "/f": "x"}, false)
			return s.ExtractZip(site, bytes.NewReader(b), int64(len(b)))
		},
		"replace": func(site *Site, dir string) error {
			return replacing(s.BeginReplace, func(r *Replacement) error { return r.SaveFile(dir+"/f", x()) })(site)
		},
		"replace with a ZIP": func(site *Site, dir string) error {
			b := makeZip(t, map[string]string{dir + "/f": "x"}, false)
			return replacing(s.BeginReplace, func(r *Replacement) error { return r.ExtractZip(bytes.NewReader(b), int64(len(b))) })(site)
		},
		"atomic": func(site *Site, dir string) error {
			return replacing(s.BeginMerge, func(r *Replacement) error { return r.SaveFile(dir+"/f", x()) })(site)
		},
		"a restored folder": func(site *Site, dir string) error {
			return replacing(s.BeginReplace, func(r *Replacement) error { return r.Mkdir(dir) })(site)
		},
		"a restored link": func(site *Site, dir string) error {
			return replacing(s.BeginReplace, func(r *Replacement) error {
				if err := r.SaveFile("f", x()); err != nil {
					return err
				}
				return r.Symlink(dir+"/l", strings.Repeat("../", folders(dir))+"f")
			})(site)
		},
		"OpenStaged": func(site *Site, dir string) error {
			if err := os.MkdirAll(filepath.Join(site.ContentDir(), filepath.FromSlash(dir)), 0o755); err != nil {
				t.Fatal(err)
			}
			f, err := s.OpenStaged(site, filepath.FromSlash(dir+"/f"), os.O_WRONLY|os.O_CREATE, 0o644, false)
			if err != nil {
				return err
			}
			io.WriteString(f, "x")
			return f.Close()
		},
		"a renamed file": func(site *Site, dir string) error {
			write(t, site, "f", "x")
			if err := os.MkdirAll(filepath.Join(site.ContentDir(), filepath.FromSlash(dir)), 0o755); err != nil {
				t.Fatal(err)
			}
			return s.RenameChecked(site, "f", filepath.FromSlash(dir+"/f"), false)
		},
		"a renamed folder": func(site *Site, dir string) error {
			// counted with what is in it: e/d/d/f lands in dir
			write(t, site, "e/d/d/f", "x")
			to := strings.TrimSuffix(dir, "/d/d")
			if err := os.MkdirAll(filepath.Dir(filepath.Join(site.ContentDir(), filepath.FromSlash(to))), 0o755); err != nil {
				t.Fatal(err)
			}
			return s.RenameChecked(site, "e", filepath.FromSlash(to), false)
		},
		"MakeFolder": func(site *Site, dir string) error {
			if err := CheckFolderDepth(filepath.FromSlash(dir)); err != nil {
				return err
			}
			return s.MakeFolder(site, func() error {
				return os.MkdirAll(filepath.Join(site.ContentDir(), filepath.FromSlash(dir)), 0o755)
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			site, _, err := s.Create()
			if err != nil {
				t.Fatal(err)
			}
			if name == "a restored link" && os.Symlink("x", filepath.Join(t.TempDir(), "l")) != nil {
				t.Skip("no symbolic links here")
			}
			if err := in(site, nested(MaxFolderDepth)); err != nil {
				t.Fatalf("%d folders deep: %v", MaxFolderDepth, err)
			}
			if _, err := os.Stat(filepath.Join(site.ContentDir(), filepath.FromSlash(nested(MaxFolderDepth)))); err != nil {
				t.Errorf("%d folders deep: %v", MaxFolderDepth, err)
			}

			site, _, _ = s.Create()
			err = in(site, nested(MaxFolderDepth+1))
			if !errors.Is(err, ErrTooDeep) || !errors.Is(err, ErrBadPath) {
				t.Errorf("%d folders deep = %v, want ErrTooDeep", MaxFolderDepth+1, err)
			}
			if _, err := os.Stat(filepath.Join(site.ContentDir(), filepath.FromSlash(nested(MaxFolderDepth+1)+"/f"))); err == nil {
				t.Error("the refused file is there")
			}
			if name == "SaveFile" || name == "ExtractZip" || name == "atomic" {
				if left, _ := os.ReadDir(site.ContentDir()); len(left) != 0 {
					t.Errorf("a refused write left %v", left)
				}
			}
		})
	}
}

// What the limit allows is in every count, scan, listing and download, and in
// the walks that start above the content.
func TestEveryWalkReachesTheDeepestFolder(t *testing.T) {
	for _, mode := range []string{ModeWebserver, ModeViewer} {
		t.Run(mode, func(t *testing.T) {
			s, _ := guardedStore(t)
			s.SetScanner(nil)
			site, _, _ := s.Create()
			if err := s.Update(site, func(m *Meta) error { m.Mode = mode; return nil }); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(site.ContentDir(), 0o755); err != nil {
				t.Fatal(err)
			}
			deepest := nested(MaxFolderDepth) + "/f.html"
			if err := s.SaveFile(site, deepest, strings.NewReader(kit)); err != nil {
				t.Fatal(err)
			}
			s.SetScanner(abuse.NewLoader(""))
			if u, err := s.SiteUsage(site); err != nil || u.Files != 1 {
				t.Errorf("SiteUsage = %+v, %v", u, err)
			}

			if l, err := s.ListFiles(site); err != nil || len(l) != 1 || l[0].Path != deepest {
				t.Errorf("ListFiles: %d, %v", len(l), err)
			}
			if r, unread, err := s.ScanSite(site); err != nil || len(r) != 1 || unread.Count != 0 {
				t.Errorf("ScanSite: %d results, %+v, %v", len(r), unread, err)
			}
			var buf bytes.Buffer
			if err := s.ZipContent(site, &buf); err != nil {
				t.Fatal(err)
			}
			z, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
			if err != nil || !slices.ContainsFunc(z.File, func(f *zip.File) bool { return f.Name == deepest }) {
				t.Errorf("the download lacks it: %v", err)
			}
			root, err := os.OpenRoot(s.Root())
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			m, err := WalkUnit(root, SiteUnit(site.ViewID), []string{"sites/" + site.ViewID}, nil)
			if err != nil || !slices.ContainsFunc(m.Entries, func(e Entry) bool { return strings.HasSuffix(e.Path, deepest) }) {
				t.Errorf("the unit's manifest lacks it: %v", err)
			}
		})
	}
}

// A move is counted by where its deepest folder ends up, and what a
// replacement would have removed is still there after a refusal.
func TestCheckMove(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	write(t, site, "tree/"+nested(10)+"/f", "x")
	write(t, site, "deep/"+nested(MaxFolderDepth-20)+"/f", "x")
	write(t, site, "f", "x")
	deep := func(n int) string { return "deep/" + nested(n) }
	for _, c := range []struct {
		name, from, to string
		copied, ok     bool
	}{
		{"a folder at the limit", "tree", deep(MaxFolderDepth-12) + "/t", false, true},
		{"one deeper", "tree", deep(MaxFolderDepth-11) + "/t", false, false},
		{"a copy at the limit", "tree", deep(MaxFolderDepth-12) + "/t", true, true},
		{"a copy one deeper", "tree", deep(MaxFolderDepth-11) + "/t", true, false},
		{"a file at the limit", "f", deep(MaxFolderDepth-1) + "/f", false, true},
		{"a file one deeper", "f", deep(MaxFolderDepth) + "/f", false, false},
		{"what is not there", "none", "other", false, true},
		{"a rename in place", "deep", "other", false, true},
	} {
		err := s.CheckMove(site, filepath.FromSlash(c.from), filepath.FromSlash(c.to), c.copied)
		if c.ok && err != nil || !c.ok && !errors.Is(err, ErrTooDeep) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	// What a container nested too deep can still be moved to where it is no
	// deeper, but not copied or moved further down.
	write(t, site, "app/x/"+nested(MaxFolderDepth+20)+"/f", "x")
	for _, to := range []string{"app/y", "up"} {
		if err := s.CheckMove(site, filepath.FromSlash("app/x"), filepath.FromSlash(to), false); err != nil {
			t.Errorf("a move to %s: %v", to, err)
		}
	}
	if err := s.CheckMove(site, filepath.FromSlash("app/x"), filepath.FromSlash("app/z/x"), false); !errors.Is(err, ErrTooDeep) {
		t.Errorf("a move further down = %v", err)
	}
	if err := s.CheckMove(site, filepath.FromSlash("app/x"), filepath.FromSlash("app/y"), true); !errors.Is(err, ErrTooDeep) {
		t.Errorf("a copy = %v", err)
	}
}
