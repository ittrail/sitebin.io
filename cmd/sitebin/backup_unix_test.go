//go:build unix

package main

import (
	"archive/tar"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/fsx/fsxtest"
	"github.com/ittrail/sitebin.io/internal/store"
)

// A container swaps a folder for a named pipe right before the backup reads
// it: an open of the pipe would hang the backup of the whole instance, and
// with it the cron job, for ever.
func TestBackupNeverWaitsForAPipe(t *testing.T) {
	src := t.TempDir()
	files := filepath.Join(src, "sites", "abc", "files")
	writeTree(t, src, map[string]string{
		"sites/abc/files/app/b/page.html": "mine",
		"sites/abc/files/app/c.html":      "after it",
		"sites/xyz/files/other.txt":       "other",
	})
	pipe := filepath.Join(files, "app", "b")
	fsxtest.Pipe(t, filepath.Join(files, "app", "planted"))
	afterDirCheck = func(rel string) {
		if rel == "sites/abc/files/app/b" {
			os.RemoveAll(pipe)
			fsxtest.Pipe(t, pipe)
		}
	}
	defer func() { afterDirCheck = nil }()
	archive := filepath.Join(t.TempDir(), "backup.tar.gz")
	fsxtest.Within(t, "backup", []string{pipe}, func() {
		if err := backupData(src, archive); err != nil {
			t.Errorf("one site's container aborted the whole backup: %v", err)
		}
	})
	got := archiveEntries(t, archive)
	for _, want := range []string{"sites/abc/files/app/c.html", "sites/xyz/files/other.txt"} {
		if _, ok := got[want]; !ok {
			t.Errorf("%s is not in the archive", want)
		}
	}
	for _, not := range []string{"sites/abc/files/app/planted", "sites/abc/files/app/b/page.html"} {
		if _, ok := got[not]; ok {
			t.Errorf("%s is in the archive", not)
		}
	}
}

// A restore over a tree that holds a named pipe where the archive has a file
// puts the file in its place.
func TestRestoreReplacesAPipe(t *testing.T) {
	src := t.TempDir()
	writeTree(t, src, map[string]string{"sites/abc/files/app/x.html": "from the backup"})
	archive := filepath.Join(t.TempDir(), "backup.tar.gz")
	if err := backupData(src, archive); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	p := filepath.Join(dst, "sites", "abc", "files", "app", "x.html")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(p, 0o644); err != nil {
		t.Fatal(err)
	}
	fsxtest.Within(t, "restore", []string{p}, func() {
		if err := restoreData(dst, archive); err != nil {
			t.Error(err)
		}
	})
	fi, err := os.Lstat(p)
	if err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("the target is %v, %v", fi, err)
	}
	if b, err := os.ReadFile(p); string(b) != "from the backup" {
		t.Errorf("restored %q, %v", b, err)
	}
}

// whole keeps every path of a tree (treeEntries).
func whole(string) bool { return false }

// A restore over a site whose container put something else where the backup
// has a folder: every entry lands in its own site, in real folders, and the
// other site keeps what it holds.
func TestRestoreStaysInsideTheSite(t *testing.T) {
	src := t.TempDir()
	writeTree(t, src, map[string]string{
		"sites/abc/files/app/x/one.txt":     "one",
		"sites/abc/files/app/x/own.txt":     "abc's",
		"sites/abc/files/app/x/sub/two.txt": "two",
		"sites/abc/files/app/z.txt":         "after them",
	})
	want := treeEntries(t, filepath.Join(src, "sites", "abc"), whole)
	names := []string{
		"sites/abc/files/app/x/one.txt", "sites/abc/files/app/x/own.txt",
		"sites/abc/files/app/x/sub/two.txt", "sites/abc/files/app/z.txt",
	}
	full, filesOnly := filepath.Join(t.TempDir(), "full.tar.gz"), filepath.Join(t.TempDir(), "files.tar.gz")
	if err := backupData(src, full); err != nil {
		t.Fatal(err)
	}
	writeTarFiles(t, filesOnly, names, map[string]string{names[0]: "one", names[1]: "abc's", names[2]: "two", names[3]: "after them"})

	link := func(target string) func(*testing.T, string) {
		return func(t *testing.T, p string) {
			if err := os.Symlink(target, p); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, c := range []struct {
		name, at string
		plant    func(t *testing.T, p string)
	}{
		{"a link to another site", "app/x", link("../../../xyz/files/app")},
		{"a link to another site further down", "app/x/sub", link("../../../../xyz/files/app/sub")},
		{"a link to another site in place of the container's folder", "app", link("../../xyz/files/app")},
		{"a link to the site's own settings", "app/x", link("../..")},
		{"a link to nothing", "app/x", link("../../../xyz/files/app/fresh")},
		{"a link to itself", "app/x", link("x")},
		{"a link out of the data folder", "app/x", link("/")},
		{"a pipe", "app/x", func(t *testing.T, p string) { fsxtest.Pipe(t, p) }},
	} {
		for kind, archive := range map[string]string{"whole archive": full, "files only": filesOnly} {
			t.Run(c.name+"/"+kind, func(t *testing.T) {
				dst := t.TempDir()
				writeTree(t, dst, map[string]string{
					"sites/xyz/meta.json":            `{"id":"xyz"}`,
					"sites/xyz/files/app/own.txt":    "xyz's",
					"sites/xyz/files/app/sub/in.txt": "xyz's too",
				})
				other := treeEntries(t, filepath.Join(dst, "sites", "xyz"), whole)
				p := filepath.Join(dst, "sites", "abc", "files", filepath.FromSlash(c.at))
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				c.plant(t, p)
				fsxtest.Within(t, "restore", []string{p}, func() {
					if err := restoreData(dst, archive); err != nil {
						t.Errorf("restore: %v", err)
					}
				})
				if got := treeEntries(t, filepath.Join(dst, "sites", "xyz"), whole); !maps.Equal(got, other) {
					t.Errorf("the other site changed:\n got %v\nwant %v", got, other)
				}
				if got := treeEntries(t, filepath.Join(dst, "sites", "abc"), whole); !maps.Equal(got, want) {
					t.Errorf("the site is not what was backed up:\n got %v\nwant %v", got, want)
				}
			})
		}
	}
}

// A container site's own links are content: a restore brings them back as
// links with their targets, into an empty folder and over the site as it is
// now, with the modes of the files and folders.
func TestRestoreKeepsAContainerSitesLinks(t *testing.T) {
	src := t.TempDir()
	writeTree(t, src, map[string]string{
		"sites/abc/meta.json":                            `{"id":"abc","mode":"container"}`,
		"sites/abc/files/app/node_modules/tool/cli.js":   "cli",
		"sites/abc/files/app/node_modules/.bin/keep":     "",
		"sites/abc/files/app/releases/1/index.html":      "old",
		"sites/abc/files/app/releases/2/index.html":      "new",
		"sites/abc/files/app/private/key.txt":            "k",
		"sites/abc/files/app/shared/s.txt":               "s",
		"sites/abc/files/sitebin-container-compose.yaml": "services: {}",
	})
	app := filepath.Join(src, "sites", "abc", "files", "app")
	links := map[string]string{
		"node_modules/.bin/tool": "../tool/cli.js",
		"current":                "releases/2",
		"current-file":           "current/index.html",
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(app, filepath.FromSlash(name))); err != nil {
			t.Fatal(err)
		}
	}
	modes := map[string]fs.FileMode{
		"private": 0o700, "private/key.txt": 0o600, "shared": 0o750 | fs.ModeSetgid, "node_modules/tool/cli.js": 0o755,
	}
	for name, mode := range modes {
		if err := os.Chmod(filepath.Join(app, filepath.FromSlash(name)), mode); err != nil {
			t.Fatal(err)
		}
	}
	want := treeEntries(t, src, whole)
	archive := filepath.Join(t.TempDir(), "backup.tar.gz")
	if err := backupData(src, archive); err != nil {
		t.Fatal(err)
	}
	check := func(t *testing.T, dst string) {
		t.Helper()
		said := stderrOf(t, func() {
			if err := restoreData(dst, archive); err != nil {
				t.Errorf("restore: %v", err)
			}
		})
		if strings.Contains(said, "replaced") || strings.Contains(said, "removed") {
			t.Errorf("an ordinary restore reports something out of the ordinary:\n%s", said)
		}
		if got := treeEntries(t, dst, whole); !maps.Equal(got, want) {
			t.Errorf("restored\n got %v\nwant %v", got, want)
		}
		for name, mode := range modes {
			fi, err := os.Lstat(filepath.Join(dst, "sites", "abc", "files", "app", filepath.FromSlash(name)))
			if err != nil || fi.Mode().Perm() != mode.Perm() {
				t.Errorf("%s: %v, %v, want the mode %v", name, fi, err, mode.Perm())
			}
		}
	}
	t.Run("into an empty folder", func(t *testing.T) { check(t, t.TempDir()) })
	t.Run("over the site as it is now", func(t *testing.T) {
		dst := t.TempDir()
		if err := restoreData(dst, archive); err != nil {
			t.Fatal(err)
		}
		now := filepath.Join(dst, "sites", "abc", "files", "app")
		if err := os.WriteFile(filepath.Join(now, "releases", "2", "index.html"), []byte("edited"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(now, "current")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("releases/1", filepath.Join(now, "current")); err != nil {
			t.Fatal(err)
		}
		check(t, dst)
	})
}

// A hard link stays inside its site: one to a file of the same site is
// restored, one to another site's file is left out.
func TestRestoreHardLinksStayInsideTheSite(t *testing.T) {
	archive := filepath.Join(t.TempDir(), "links.tar")
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(f)
	for _, h := range []*tar.Header{
		{Name: "sites/abc/files/app/one", Typeflag: tar.TypeReg, Mode: 0o644, Size: 3},
		{Name: "sites/abc/files/app/sub/same", Typeflag: tar.TypeLink, Linkname: "sites/abc/files/app/one"},
		{Name: "sites/abc/files/app/theirs", Typeflag: tar.TypeLink, Linkname: "sites/xyz/files/app/own.txt"},
		{Name: "sites/abc/files/app/last", Typeflag: tar.TypeReg, Mode: 0o644, Size: 3},
	} {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte("one")); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	writeTree(t, dst, map[string]string{"sites/xyz/files/app/own.txt": "xyz's"})
	if err := restoreData(dst, archive); err != nil {
		t.Fatalf("restore: %v", err)
	}
	app := filepath.Join(dst, "sites", "abc", "files", "app")
	one, err1 := os.Lstat(filepath.Join(app, "one"))
	same, err2 := os.Lstat(filepath.Join(app, "sub", "same"))
	if err1 != nil || err2 != nil || !os.SameFile(one, same) {
		t.Errorf("the hard link inside the site was not restored: %v, %v", err1, err2)
	}
	if fi, err := os.Lstat(filepath.Join(app, "theirs")); !os.IsNotExist(err) {
		t.Errorf("a hard link to another site's file was made: %v, %v", fi, err)
	}
	if _, err := os.Lstat(filepath.Join(app, "last")); err != nil {
		t.Errorf("the entry after the hard links is missing: %v", err)
	}
}

// linkAt makes a link to target at p.
func linkAt(t *testing.T, target, p string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, p); err != nil {
		t.Fatal(err)
	}
}

// linksAndSpecials are the paths below root that are neither files nor
// folders.
func linksAndSpecials(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && !d.Type().IsRegular() {
			rel, _ := filepath.Rel(root, p)
			out = append(out, filepath.ToSlash(rel))
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A backup from before a site became a container site, restored over the
// data: the site is a file site again, and what its containers left among its
// files, which the web server would follow or wait for, goes as it does when a
// site leaves container mode. The operator is told. A container site keeps
// its links, whether the backup has it or not.
func TestRestoreLeavesNoLinksInAFileSite(t *testing.T) {
	src := t.TempDir()
	writeTree(t, src, map[string]string{
		"sites/abc/meta.json":           `{"id":"abc","mode":"webserver"}`,
		"sites/abc/files/index.html":    "page",
		"sites/app/meta.json":           `{"id":"app","mode":"container"}`,
		"sites/app/files/app/index.js":  "app",
		"sites/left/meta.json":          `{"id":"left","mode":"webserver","container":{}}`,
		"sites/left/files/app/index.js": "left",
	})
	linkAt(t, "index.js", filepath.Join(src, "sites", "app", "files", "app", "main"))
	linkAt(t, "index.js", filepath.Join(src, "sites", "left", "files", "app", "main"))
	archive := filepath.Join(t.TempDir(), "backup.tar.gz")
	if err := backupData(src, archive); err != nil {
		t.Fatal(err)
	}

	dst := t.TempDir()
	writeTree(t, dst, map[string]string{
		"sites/abc/meta.json":              `{"id":"abc","mode":"container"}`,
		"sites/abc/files/app/index.js":     "app",
		"sites/abc/files/app/hidden/x.txt": "x",
		"sites/new/meta.json":              `{"id":"new","mode":"container"}`,
		"sites/new/files/app/index.js":     "new",
	})
	abc := filepath.Join(dst, "sites", "abc", "files", "app")
	linkAt(t, "../../../new/files", filepath.Join(abc, "theirs"))
	linkAt(t, "/etc", filepath.Join(abc, "out"))
	linkAt(t, "../tool/cli.js", filepath.Join(abc, "node_modules", ".bin", "tool"))
	linkAt(t, "x.txt", filepath.Join(abc, "hidden", "link"))
	pipe := fsxtest.Pipe(t, filepath.Join(abc, "pipe"))
	fsxtest.Socket(t, filepath.Join(abc, "sock"))
	linkAt(t, "index.js", filepath.Join(dst, "sites", "new", "files", "app", "main"))
	if err := os.Chmod(filepath.Join(abc, "hidden"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(filepath.Join(abc, "hidden"), 0o755) })

	var said string
	fsxtest.Within(t, "restore", []string{pipe}, func() {
		said = stderrOf(t, func() {
			if err := restoreData(dst, archive); err != nil {
				t.Errorf("restore: %v", err)
			}
		})
	})
	if fi, err := os.Lstat(filepath.Join(abc, "hidden")); err != nil || fi.Mode().Perm() != 0 {
		t.Errorf("the closed folder is %v, %v now", fi, err)
	}
	os.Chmod(filepath.Join(abc, "hidden"), 0o755)
	for site, want := range map[string]string{"abc": "", "left": "", "app": "files/app/main", "new": "files/app/main"} {
		if got := strings.Join(linksAndSpecials(t, filepath.Join(dst, "sites", site)), " "); got != want {
			t.Errorf("site %s holds the links and special files %q, want %q", site, got, want)
		}
	}
	for p, want := range map[string]string{"index.html": "page", "app/index.js": "app", "app/hidden/x.txt": "x"} {
		if b, err := os.ReadFile(filepath.Join(dst, "sites", "abc", "files", filepath.FromSlash(p))); err != nil || string(b) != want {
			t.Errorf("%s = %q, %v; want %q", p, b, err, want)
		}
	}
	for _, want := range []string{"removed from sites that are not in container mode: 7\n", "sites/abc: 6,", "sites/left: 1,"} {
		if !strings.Contains(said, want) {
			t.Errorf("the summary lacks %q:\n%s", want, said)
		}
	}
	if n := strings.Count(said, "sites/abc"); n > 3 { // the site, one example and the warning
		t.Errorf("the site is named %d times, once per file:\n%s", n, said)
	}
}

// A folder nothing can go through does not keep the links beside it, nor the
// restore from ending well; the operator learns which site to look at.
func TestRestoreNamesASiteItCannotClean(t *testing.T) {
	src := t.TempDir()
	writeTree(t, src, map[string]string{
		"sites/abc/meta.json":        `{"id":"abc","mode":"webserver"}`,
		"sites/abc/files/index.html": "page",
	})
	archive := filepath.Join(t.TempDir(), "backup.tar.gz")
	if err := backupData(src, archive); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	files := filepath.Join(dst, "sites", "abc", "files")
	if err := os.MkdirAll(filepath.Join(files, "app", "deep"+strings.Repeat("/d", fsx.MaxDepth+1)), 0o755); err != nil {
		t.Fatal(err)
	}
	linkAt(t, "deep", filepath.Join(files, "app", "a-link"))
	linkAt(t, "deep", filepath.Join(files, "app", "z-link"))
	said := stderrOf(t, func() {
		if err := restoreData(dst, archive); err != nil {
			t.Errorf("restore: %v", err)
		}
	})
	for _, l := range []string{"a-link", "z-link"} {
		if _, err := os.Lstat(filepath.Join(files, "app", l)); !os.IsNotExist(err) {
			t.Errorf("%s is still there: %v", l, err)
		}
	}
	if !strings.Contains(said, "sites/abc may still hold") {
		t.Errorf("nothing says that the site is not clean:\n%s", said)
	}
}

// An entry can take the place of a folder an earlier one made or went
// through. What comes below it later finds what is there by then, never what
// was there before. A folder named twice is one the restore has seen.
func TestRestoreFollowsWhatLaterEntriesReplace(t *testing.T) {
	const d, f, l, h = tar.TypeDir, tar.TypeReg, tar.TypeSymlink, tar.TypeLink
	type entry struct {
		kind         byte
		name, target string // a file's body is its name in the archive
	}
	site := "sites/abc/files/"
	for name, c := range map[string]struct {
		entries []entry
		want    string // the files there afterwards, below sites/, that the archive brought
		stops   string // the entry it stops at
	}{
		"a folder, then a link in its place": {
			entries: []entry{{d, site + "a/b", ""}, {d, site + "a/b", ""}, {l, site + "a/b", "../other"}, {f, site + "a/b/c", ""}},
			want:    "abc/files/a/b/c",
		},
		"a folder, then a link, then the folder again": {
			entries: []entry{{d, site + "a/y", ""}, {d, site + "a/y", ""}, {l, site + "a/y", "../other"}, {d, site + "a/y", ""}, {f, site + "a/y/c", ""}},
			want:    "abc/files/a/y/c",
		},
		"a link further up": {
			entries: []entry{{d, site + "a", ""}, {d, site + "a", ""}, {l, site + "a", "other"}, {f, site + "a/b/c", ""}, {f, site + "a/b/e", ""}},
			want:    "abc/files/a/b/c abc/files/a/b/e",
		},
		"a folder, then a file in its place": {
			entries: []entry{{f, site + "one", ""}, {d, site + "a/b", ""}, {d, site + "a/b", ""}, {h, site + "a/b", site + "one"}, {f, site + "a/b/c", ""}, {f, site + "last", ""}},
			want:    "abc/files/a/b abc/files/one",
			stops:   "a/b/c",
		},
		"a folder with something in it, then a link": {
			entries: []entry{{f, site + "a/b/c", ""}, {l, site + "a/b", "../other"}, {f, site + "a/b/e", ""}},
			want:    "abc/files/a/b/c",
			stops:   "a/b",
		},
		"a folder with something in it, then a file": {
			entries: []entry{{f, site + "a/b/c", ""}, {f, site + "a/b", ""}, {f, site + "a/b/e", ""}},
			want:    "abc/files/a/b/c",
			stops:   "a/b",
		},
		"the same folder in two sites": {
			entries: []entry{{f, site + "link/c", ""}, {f, site + "link/e", ""}, {f, "sites/xyz/files/link/c", ""}, {f, "sites/xyz/files/link/e", ""}},
			want:    "abc/files/link/c abc/files/link/e xyz/files/link/c xyz/files/link/e",
		},
	} {
		for into, over := range map[string]bool{"an empty folder": false, "the sites as they are now": true} {
			t.Run(name+"/"+into, func(t *testing.T) {
				archive := filepath.Join(t.TempDir(), "a.tar")
				w, err := os.Create(archive)
				if err != nil {
					t.Fatal(err)
				}
				tw := tar.NewWriter(w)
				for _, e := range append([]entry{{f, "sites/abc/meta.json", ""}, {f, "sites/xyz/meta.json", ""}}, c.entries...) {
					body := ""
					if e.kind == f {
						body = e.name
						if strings.HasSuffix(e.name, "meta.json") {
							body = `{"mode":"container"}`
						}
					}
					if err := tw.WriteHeader(&tar.Header{Name: e.name, Typeflag: e.kind, Linkname: e.target, Mode: 0o755, Size: int64(len(body))}); err != nil {
						t.Fatal(err)
					}
					if _, err := tw.Write([]byte(body)); err != nil {
						t.Fatal(err)
					}
				}
				if err := errors.Join(tw.Close(), w.Close()); err != nil {
					t.Fatal(err)
				}
				dst := t.TempDir()
				if over {
					writeTree(t, dst, map[string]string{"sites/abc/files/other/own": "own", "sites/xyz/files/other/own": "own"})
					for _, id := range []string{"abc", "xyz"} {
						linkAt(t, "other", filepath.Join(dst, "sites", id, "files", "link"))
					}
				}
				var rerr error
				said := stderrOf(t, func() { rerr = restoreData(dst, archive) })
				if (rerr != nil) != (c.stops != "") || rerr != nil && !strings.Contains(rerr.Error(), `"`+site+c.stops+`"`) {
					t.Errorf("restore = %v, want it to stop at %q\n%s", rerr, c.stops, said)
				}
				var got []string
				sites := filepath.Join(dst, "sites")
				if err := filepath.WalkDir(sites, func(p string, e fs.DirEntry, err error) error {
					rel, _ := filepath.Rel(sites, p)
					if err != nil || !e.Type().IsRegular() || strings.HasSuffix(rel, "meta.json") {
						return err
					}
					b, err := os.ReadFile(p)
					if string(b) != "own" {
						got = append(got, rel)
						if string(b) != "sites/"+rel && !strings.HasSuffix(string(b), "/one") {
							t.Errorf("%s holds %q", rel, b)
						}
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if strings.Join(got, " ") != c.want {
					t.Errorf("restored %q, want %q\n%s", got, c.want, said)
				}
				if over {
					for _, id := range []string{"abc", "xyz"} {
						if in, _ := os.ReadDir(filepath.Join(sites, id, "files", "other")); len(in) != 1 {
							t.Errorf("%s: entries went through a link: %v", id, in)
						}
					}
				}
			})
		}
	}
}

// What a restore looks at grows with the entries, not with how deep they are:
// one deep folder must not hold up the restore of a whole instance.
func TestRestoreLooksAtAFolderOnce(t *testing.T) {
	const files = 40
	folder := func(n int) string { return strings.TrimSuffix(strings.Repeat("d/", n), "/") }
	for name, folders := range map[string]bool{"whole archive": true, "files only": false} {
		t.Run(name, func(t *testing.T) {
			d := &restoreDests{root: t.TempDir()}
			defer d.Close()
			entries := 0
			put := func(rel string, isDir bool) {
				t.Helper()
				entries++
				dst, at, err := d.to("sites/abc/files/"+rel, isDir)
				if err != nil {
					t.Fatal(err)
				}
				if !isDir {
					at = path.Dir(at)
				}
				if err := dst.MkdirAll(at, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			for i := range store.MaxFolderDepth {
				if folders {
					put(folder(i+1), true)
				}
			}
			for i := range files {
				put(folder(store.MaxFolderDepth)+"/"+strconv.Itoa(i), false)
			}
			if most := 2*entries + store.MaxFolderDepth; d.looked > most {
				t.Errorf("%d entries took %d looks, want %d at most", entries, d.looked, most)
			}
		})
	}
}

// A restore puts nothing deeper into a site than any other way in: what an
// archive has below the limit is left out and named, and the rest comes back.
func TestRestoreLeavesOutWhatIsNestedTooDeep(t *testing.T) {
	archive := filepath.Join(t.TempDir(), "a.tar")
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(f)
	add := func(name string, kind byte, body string) {
		t.Helper()
		h := &tar.Header{Name: name, Typeflag: kind, Mode: 0o755, Size: int64(len(body))}
		if kind == tar.TypeSymlink {
			h.Linkname = "f"
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	nested := func(n int) string { return strings.TrimSuffix(strings.Repeat("d/", n), "/") }
	add("sites/abc/meta.json", tar.TypeReg, `{"id":"abc","mode":"container"}`)
	add("sites/vvv/meta.json", tar.TypeReg, `{"id":"vvv","mode":"viewer"}`)
	for _, content := range []string{"sites/abc/files/", "sites/vvv/files/_raw/"} {
		for _, depth := range []int{store.MaxFolderDepth, store.MaxFolderDepth + 1} {
			add(content+nested(depth)+"/", tar.TypeDir, "")
			add(content+nested(depth)+"/f", tar.TypeReg, "x")
			add(content+nested(depth)+"/l", tar.TypeSymlink, "")
		}
		add(content+"last.txt", tar.TypeReg, "x")
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()

	dst := t.TempDir()
	said := stderrOf(t, func() {
		if err := restoreData(dst, archive); err != nil {
			t.Errorf("restore: %v", err)
		}
	})
	for _, content := range []string{"sites/abc/files/", "sites/vvv/files/_raw/"} {
		at := filepath.Join(dst, filepath.FromSlash(content))
		for _, p := range []string{nested(store.MaxFolderDepth) + "/f", "last.txt"} {
			if _, err := os.Stat(filepath.Join(at, p)); err != nil {
				t.Errorf("%s was not restored: %v", content, err)
			}
		}
		if _, err := os.Stat(filepath.Join(at, nested(store.MaxFolderDepth+1))); !os.IsNotExist(err) {
			t.Errorf("%s: a folder below the limit is there: %v", content, err)
		}
	}
	// What is at the limit is in the next backup, in every mode.
	again, dst2 := filepath.Join(t.TempDir(), "b.tar.gz"), t.TempDir()
	stderrOf(t, func() {
		if err := errors.Join(backupData(dst, again), restoreData(dst2, again)); err != nil {
			t.Error(err)
		}
	})
	note := func(rel string) bool { return rel == "backup-last.json" } // the backup's own, in no archive
	got, want := treeEntries(t, dst2, note), treeEntries(t, dst, note)
	for p, e := range want {
		if got[p] != e {
			t.Errorf("the next backup has %q for %.100s (%d characters), want %q", got[p], p, len(p), e)
		}
	}
	if len(got) < 2*store.MaxFolderDepth || len(got) != len(want) {
		t.Errorf("the next backup holds %d entries of %d", len(got), len(want))
	}
	for _, want := range []string{"a site's folders can be nested at most 500 deep: 6\n", "sites/abc: 3,", "sites/vvv: 3,"} {
		if !strings.Contains(said, want) {
			t.Errorf("the restore does not say %q:\n%.2000s", want, said)
		}
	}
}

// The agent starts the instance by itself after a restore, so what has to be
// looked at goes into its result, not only into its log.
func TestAgentExtractAnswersTheWarnings(t *testing.T) {
	withProvider(t, nil)
	s, err := parseAgent([]string{"-data", t.TempDir(), "-source", "dir", "-dir", t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "a.tar.gz")
	writeTarFiles(t, archive,
		[]string{"sites/abc/meta.json", "sites/xyz/meta.json", "sites/xyz/files/index.html"},
		map[string]string{"sites/abc/meta.json": `{"id":"abc","mode":"webserver"}`, "sites/xyz/meta.json": `{"id":"xyz","mode":"webserver"}`})
	f, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// No archive brings a folder the clean-up cannot go through (the restore
	// leaves it out), so one is there already.
	incoming := filepath.Join(t.TempDir(), "incoming")
	if err := os.MkdirAll(filepath.Join(incoming, "sites", "abc", "files", strings.Repeat("d/", fsx.MaxDepth+1)), 0o755); err != nil {
		t.Fatal(err)
	}
	var warnings []string
	stderrOf(t, func() { warnings, err = s.cfg.Extract(incoming, f) })
	if err != nil || len(warnings) != 1 || !strings.Contains(warnings[0], "sites/abc may still hold") {
		t.Errorf("Extract = %q, %v; want a warning about sites/abc alone", warnings, err)
	}
}

// A restore that stops part-way leaves the sites it already restored without
// links too.
func TestRestoreThatStopsStillCleansTheFileSites(t *testing.T) {
	archive := filepath.Join(t.TempDir(), "a.tar.gz")
	writeTarFiles(t, archive,
		[]string{"sites/abc/files/index.html", "sites/abc/meta.json", "sites/xyz/files/app/", "sites/xyz/files/app/x.txt"},
		map[string]string{"sites/abc/files/index.html": "page", "sites/abc/meta.json": `{"id":"abc","mode":"webserver"}`, "sites/xyz/files/app/x.txt": "x"})
	dst := t.TempDir()
	writeTree(t, dst, map[string]string{"sites/abc/files/app/index.js": "app", "sites/xyz/files/app": "a file, not a folder"})
	linkAt(t, "index.js", filepath.Join(dst, "sites", "abc", "files", "app", "main"))
	if err := restoreData(dst, archive); err == nil {
		t.Error("the restore put a folder over a file")
	}
	if got := linksAndSpecials(t, filepath.Join(dst, "sites", "abc")); len(got) != 0 {
		t.Errorf("the restored site still holds %v", got)
	}
}

// What an entry took the place of, and what the archive holds that a restore
// never makes, is said once with a number, not once per file.
func TestRestoreSumsUpWhatItReplacesAndSkips(t *testing.T) {
	archive := filepath.Join(t.TempDir(), "a.tar")
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(f)
	for _, h := range []*tar.Header{
		{Name: "sites/abc/meta.json", Typeflag: tar.TypeReg, Mode: 0o644, Size: 31},
		{Name: "sites/abc/files/app/", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: "sites/abc/files/app/folder/", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: "sites/abc/files/app/file.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: 31},
		{Name: "sites/abc/files/app/link", Typeflag: tar.TypeSymlink, Linkname: "file.txt"},
		{Name: "sites/abc/files/app/same", Typeflag: tar.TypeSymlink, Linkname: "file.txt"},
		{Name: "sites/abc/files/app/hard", Typeflag: tar.TypeLink, Linkname: "sites/abc/files/app/file.txt"},
		{Name: "sites/abc/files/app/pipe1", Typeflag: tar.TypeFifo, Mode: 0o644},
		{Name: "sites/abc/files/app/pipe2", Typeflag: tar.TypeFifo, Mode: 0o644},
		{Name: "sites/abc/files/app/device", Typeflag: tar.TypeChar, Mode: 0o644},
	} {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(`{"id":"abc","mode":"container"}`)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()

	dst := t.TempDir()
	app := filepath.Join(dst, "sites", "abc", "files", "app")
	linkAt(t, "../x", filepath.Join(app, "folder"))
	linkAt(t, "../x", filepath.Join(app, "file.txt"))
	linkAt(t, "../x", filepath.Join(app, "same")) // a link for a link is nothing to report
	linkAt(t, "../x", filepath.Join(app, "hard"))
	pipe := fsxtest.Pipe(t, filepath.Join(app, "link"))
	var said string
	fsxtest.Within(t, "restore", []string{pipe}, func() {
		said = stderrOf(t, func() {
			if err := restoreData(dst, archive); err != nil {
				t.Errorf("restore: %v", err)
			}
		})
	})
	for _, want := range []string{"in their place: 4\n", "sites/abc: 4,", "in the archive, skipped: 3\n", "sites/abc: 3,"} {
		if !strings.Contains(said, want) {
			t.Errorf("the summary lacks %q:\n%s", want, said)
		}
	}
	if n := strings.Count(said, "\n"); n != 5 { // two sums of two lines, and the restore's own
		t.Errorf("the restore said %d lines, want 5:\n%s", n, said)
	}
}
