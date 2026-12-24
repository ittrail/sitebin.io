//go:build linux

package store

import (
	"archive/zip"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/fsx/fsxtest"
)

// A pipe swapped in for a file or a folder between the moment it is listed
// and the moment it is opened blocks nothing.
func TestSwappedPipesNeverBlockTheStore(t *testing.T) {
	setup := func(t *testing.T) (*Store, *Site) {
		s := newTestStore(t)
		site, _, err := s.Create()
		if err != nil {
			t.Fatal(err)
		}
		return s, site
	}
	file := func(t *testing.T, site *Site) (string, string) {
		write(t, site, "app/x.html", "<p>x</p>")
		return filepath.Join(site.FilesDir(), "app", "x.html"), pipeAt(t, site, "app/y.html")
	}
	folder := func(t *testing.T, site *Site) (string, string) {
		write(t, site, "app/sub/x.html", "<p>x</p>")
		return filepath.Join(site.FilesDir(), "app", "sub"), pipeAt(t, site, "app/pipe")
	}
	t.Run("read", func(t *testing.T) {
		s, site := setup(t)
		a, b := file(t, site)
		fsxtest.Swapped(t, "ReadContentFile", a, b, func() { s.ReadContentFile(site, "app/x.html") })
	})
	t.Run("zip", func(t *testing.T) {
		s, site := setup(t)
		a, b := file(t, site)
		fsxtest.Swapped(t, "ZipContent", a, b, func() { s.ZipContent(site, io.Discard) })
	})
	t.Run("scan", func(t *testing.T) {
		s, site := setup(t)
		a, b := file(t, site)
		fsxtest.Swapped(t, "ScanSite", a, b, func() { s.ScanSite(site) })
	})
	t.Run("staged", func(t *testing.T) {
		s, site := setup(t)
		a, b := file(t, site)
		fsxtest.Swapped(t, "an append", a, b, func() {
			f, err := s.OpenStaged(site, "app/x.html", os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o644, false)
			if err != nil {
				return
			}
			f.Read(make([]byte, 1))
			f.Close()
		})
	})
	t.Run("rename", func(t *testing.T) {
		s, site := setup(t)
		a, b := file(t, site)
		fsxtest.Swapped(t, "RenameChecked", a, b, func() {
			s.RenameChecked(site, "app/x.html", "app/x.txt", false)
			os.Rename(filepath.Join(site.FilesDir(), "app", "x.txt"), a)
		})
	})
	t.Run("start page", func(t *testing.T) {
		_, site := setup(t)
		a, b := folder(t, site)
		fsxtest.Swapped(t, "MissingStartPage", a, b, func() { MissingStartPage(site) })
	})
	t.Run("listing", func(t *testing.T) {
		s, site := setup(t)
		a, b := folder(t, site)
		fsxtest.Swapped(t, "ListDir", a, b, func() { s.ListDir(site, "app/sub") })
	})
}

// A link out of the site swapped in for a folder leads no walk out: nothing
// there is counted, listed, archived or removed.
func TestSwappedLinksLeadNoWalkOut(t *testing.T) {
	setup := func(t *testing.T) (s *Store, site *Site, outside, a, b string) {
		s = newTestStore(t)
		site, _, err := s.Create()
		if err != nil {
			t.Fatal(err)
		}
		outside = t.TempDir()
		for i := range 20 {
			if err := os.WriteFile(filepath.Join(outside, "outside"+strings.Repeat("x", i)), make([]byte, 1<<16), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink("/nowhere", filepath.Join(outside, "outside-link")); err != nil {
			t.Fatal(err)
		}
		write(t, site, "app/sub/x.html", "x")
		a, b = filepath.Join(site.FilesDir(), "app", "sub"), filepath.Join(site.FilesDir(), "app", "zlink")
		if err := os.Symlink(outside, b); err != nil {
			t.Fatal(err)
		}
		return s, site, outside, a, b
	}
	t.Run("usage", func(t *testing.T) {
		s, site, _, a, b := setup(t)
		fsxtest.Swapped(t, "Usage", a, b, func() {
			if n, files, err := s.Usage(site); n > 2 || files > 2 || err != nil {
				t.Errorf("Usage = %d bytes in %d files, %v: counted outside the site", n, files, err)
			}
		})
	})
	t.Run("list", func(t *testing.T) {
		s, site, _, a, b := setup(t)
		fsxtest.Swapped(t, "ListFiles", a, b, func() {
			l, _ := s.ListFiles(site)
			for _, f := range l {
				if strings.Contains(f.Path, "outside") {
					t.Errorf("listed %s from outside the site", f.Path)
				}
			}
		})
	})
	t.Run("zip", func(t *testing.T) {
		s, site, _, a, b := setup(t)
		fsxtest.Swapped(t, "ZipContent", a, b, func() {
			var buf bytes.Buffer
			if err := s.ZipContent(site, &buf); err != nil {
				t.Errorf("ZipContent: %v", err)
				return
			}
			zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
			if err != nil {
				t.Error(err)
				return
			}
			for _, f := range zr.File {
				if strings.Contains(f.Name, "outside") {
					t.Errorf("archived %s from outside the site", f.Name)
				}
			}
		})
	})
	t.Run("purge", func(t *testing.T) {
		s, site, outside, a, b := setup(t)
		fsxtest.Swapped(t, "PurgeSpecials", a, b, func() {
			s.PurgeSpecials(site)
			if _, err := os.Lstat(filepath.Join(outside, "outside-link")); err != nil {
				t.Errorf("removed a link outside the site: %v", err)
			}
			os.Symlink(outside, b)
		})
	})
}

// Whatever a container swaps in its own folders while a file or a folder is
// moved or written, no link comes to lie at the top of the site's files, where
// the runtime finds the folders it mounts.
func TestNoSwapPutsALinkAtTheTop(t *testing.T) {
	setup := func(t *testing.T) (s *Store, site *Site, at func(rel string) string) {
		s = newTestStore(t)
		site, _, err := s.Create()
		if err != nil {
			t.Fatal(err)
		}
		project(t, s, site)
		write(t, site, "app/sub/x.html", "x")
		return s, site, func(rel string) string { return filepath.Join(site.FilesDir(), filepath.FromSlash(rel)) }
	}
	// watch looks at the entry at p until the test ends.
	watch := func(t *testing.T, p string) {
		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				if fi, err := os.Lstat(p); err == nil && fi.Mode()&os.ModeSymlink != 0 {
					t.Errorf("%s is a link", filepath.Base(p))
					return
				}
			}
		})
		t.Cleanup(func() { close(stop); wg.Wait() })
	}
	t.Run("move", func(t *testing.T) {
		s, site, at := setup(t)
		linkAt(t, site, "/", "app/link")
		watch(t, at("data"))
		moved := 0
		fsxtest.Swapped(t, "RenameChecked", at("app/sub"), at("app/link"), func() {
			if s.RenameChecked(site, "app/sub", "data", false) == nil {
				moved++
			}
			os.RemoveAll(at("data"))
			// What went is made again, so that there is something to swap.
			os.Mkdir(at("app/sub"), 0o755)
			os.Symlink("/", at("app/link"))
		})
		if moved == 0 {
			t.Error("no folder was moved")
		}
	})
	// A folder swapped for a link to the top of the files, while a write into
	// it is on its way.
	t.Run("write", func(t *testing.T) {
		s, site, at := setup(t)
		linkAt(t, site, "..", "app/up")
		linkAt(t, site, "/", "app/sub/data.sbtmp")
		watch(t, at("data"))
		fsxtest.Swapped(t, "SaveFile", at("app/sub"), at("app/up"), func() {
			s.SaveFile(site, "app/sub/data", strings.NewReader("x"))
			for _, dir := range []string{"app/sub", "app/up"} {
				if fi, err := os.Lstat(at(dir)); err == nil && fi.IsDir() {
					os.Symlink("/", at(dir+"/data.sbtmp"))
				}
			}
		})
	})
}

// Files that come and go during a count never turn it into nothing: a busy
// container would then have no size at all.
func TestUsageWhileFilesVanish(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	write(t, site, "app/data.bin", strings.Repeat("x", 1000))
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for _, name := range []string{"a", "b", "z"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p := filepath.Join(site.FilesDir(), "app", "tmp-"+name)
			for {
				select {
				case <-stop:
					return
				default:
					os.WriteFile(p, nil, 0o644)
					os.Remove(p)
				}
			}
		}()
	}
	defer func() { close(stop); wg.Wait() }()
	walks, wrong := 0, 0
	for end := time.Now().Add(time.Second); time.Now().Before(end); walks++ {
		if n, _, err := s.Usage(site); n != 1000 || err != nil {
			if wrong++; wrong == 1 {
				t.Errorf("Usage = %d, %v while the site holds 1000 bytes throughout", n, err)
			}
		}
	}
	t.Logf("%d of %d walks wrong", wrong, walks)
}
