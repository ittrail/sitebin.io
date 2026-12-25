//go:build unix

package fsx

import (
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/internal/fsx/fsxtest"
)

// withSpecials is a tree with a pipe, a socket, and a link to the pipe.
func withSpecials(t *testing.T) (root *os.Root, pipes []string) {
	dir, root := tree(t, map[string]string{"a/f": "content", "a/g": "g"})
	pipe := fsxtest.Pipe(t, filepath.Join(dir, "a", "pipe"))
	fsxtest.Socket(t, filepath.Join(dir, "a", "sock"))
	if err := os.Symlink("pipe", filepath.Join(dir, "a", "link")); err != nil {
		t.Fatal(err)
	}
	return root, []string{pipe}
}

func TestOpensOfSpecialFilesNeverBlock(t *testing.T) {
	root, pipes := withSpecials(t)
	for _, name := range []string{"a/pipe", "a/sock", "a/link"} {
		fsxtest.Within(t, name, pipes, func() {
			if _, _, err := Open(root, name); !errors.Is(err, ErrNotRegular) {
				t.Errorf("Open(%s) = %v, want ErrNotRegular", name, err)
			}
			if _, _, err := OpenToRead(root, name); !errors.Is(err, ErrNotRegular) {
				t.Errorf("OpenToRead(%s) = %v, want ErrNotRegular", name, err)
			}
			if _, _, err := OpenShown(root, name); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("OpenShown(%s) = %v, want not there", name, err)
			}
			if _, err := StatShown(root, name); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("StatShown(%s) = %v, want not there", name, err)
			}
		})
	}
	modes := map[string]bool{}
	if err := WalkAll(root, func(p string, info fs.FileInfo, _ func() (string, error)) error {
		modes[p] = Special(info.Mode())
		return nil
	}, nil); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]bool{"a": false, "a/f": false, "a/link": false, "a/pipe": true, "a/sock": true} {
		if got, ok := modes[p]; !ok || got != want {
			t.Errorf("%s: special %v (listed %v), want %v", p, got, ok, want)
		}
	}
}

func TestAFolderShowsNoSpecialFiles(t *testing.T) {
	root, _ := withSpecials(t)
	want := []string{"f", "g", "link"}
	list := func(fn func(Folder) []string) {
		t.Helper()
		f, fi, err := OpenShown(root, "a")
		if err != nil || !fi.IsDir() {
			t.Fatalf("OpenShown = %v, %v", fi, err)
		}
		defer f.Close()
		got := fn(Folder{f})
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("listed %v, want %v", got, want)
		}
	}
	list(func(d Folder) (out []string) {
		fis, err := d.Readdir(-1)
		if err != nil {
			t.Error(err)
		}
		for _, fi := range fis {
			out = append(out, fi.Name())
		}
		return out
	})
	list(func(d Folder) (out []string) {
		es, err := d.ReadDir(0)
		if err != nil {
			t.Error(err)
		}
		for _, e := range es {
			out = append(out, e.Name())
		}
		return out
	})
	// One by one: empty only at the end, and then io.EOF.
	list(func(d Folder) (out []string) {
		for {
			names, err := d.Readdirnames(1)
			if err == io.EOF {
				return out
			}
			if err != nil || len(names) != 1 {
				t.Errorf("Readdirnames(1) = %v, %v", names, err)
				return out
			}
			out = append(out, names...)
		}
	})
}

func TestRenameReplacesASpecialFile(t *testing.T) {
	root, pipes := withSpecials(t)
	fsxtest.Within(t, "Rename", pipes, func() {
		if err := Rename(root, "a/f", root, "a/pipe"); err != nil {
			t.Error(err)
		}
	})
	if b, err := root.ReadFile("a/g"); string(b) != "g" || err != nil {
		t.Errorf("a/g = %q, %v", b, err)
	}
	if fi, err := root.Lstat("a/pipe"); err != nil || !fi.Mode().IsRegular() {
		t.Errorf("a/pipe = %v, %v", fi, err)
	}
}

// Folders and files somebody locked their owner out of, at every level.
func locked(t *testing.T) (dir string, root *os.Root) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("permission bits do not bind root")
	}
	dir, root = tree(t, map[string]string{"a/deep/er/f": "content", "a/x": "x", "b/y": "y", "b/z": "z"})
	for _, p := range []string{"a/deep/er/f", "a/deep/er", "a/deep", "b/y", "b"} {
		if err := os.Chmod(filepath.Join(dir, filepath.FromSlash(p)), 0); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { open(dir) })
	return dir, root
}

// open lets the test's folder be removed.
func open(dir string) {
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, _ error) error {
		if d.IsDir() {
			os.Chmod(p, 0o755)
		}
		return nil
	})
}

// modes are the permissions of everything below dir, by path.
func modes(t *testing.T, dir string) map[string]fs.FileMode {
	t.Helper()
	out := map[string]fs.FileMode{}
	var add func(rel string)
	add = func(rel string) {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		fi, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		if rel != "." {
			out[rel] = fi.Mode()
		}
		if !fi.IsDir() {
			return
		}
		if fi.Mode().Perm()&0o500 != 0o500 { // look inside, and leave it as it was
			if err := os.Chmod(p, 0o700); err != nil {
				t.Fatal(err)
			}
			defer os.Chmod(p, fi.Mode())
		}
		es, err := os.ReadDir(p)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range es {
			add(path.Join(rel, e.Name()))
		}
	}
	add(".")
	return out
}

// skip decides about every folder a walk cannot go through; without it such
// a folder ends the walk.
func TestWalkAllSkips(t *testing.T) {
	_, root := locked(t)
	visit := func(string, fs.FileInfo, func() (string, error)) error { return nil }
	if err := WalkAll(root, visit, nil); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("a strict walk = %v, want the folder's error", err)
	}
	var skipped, seen []string
	err := WalkAll(root, func(p string, _ fs.FileInfo, _ func() (string, error)) error {
		seen = append(seen, p)
		return nil
	}, func(p string, err error) error {
		if !errors.Is(err, fs.ErrPermission) {
			t.Errorf("%s: %v", p, err)
		}
		skipped = append(skipped, p)
		return nil
	})
	if err != nil || !slices.Equal(skipped, []string{"a/deep", "b"}) || !slices.Equal(seen, []string{"a", "a/deep", "a/x", "b"}) {
		t.Errorf("walked %v, skipped %v, %v", seen, skipped, err)
	}
	stop := errors.New("stop")
	if err := WalkAll(root, visit, func(string, error) error { return stop }); err != stop {
		t.Errorf("WalkAll = %v, want skip's error", err)
	}
	// Too deep is such a folder as well.
	_, root = tree(t, map[string]string{strings.Repeat("d/", MaxDepth+3): "", "z": "z"})
	n := 0
	if err := WalkAll(root, func(p string, _ fs.FileInfo, _ func() (string, error)) error {
		if p == "z" {
			n++
		}
		return nil
	}, func(_ string, err error) error {
		if !errors.Is(err, ErrTooDeep) {
			t.Errorf("skipped for %v", err)
		}
		n++
		return nil
	}); err != nil || n != 2 {
		t.Errorf("a tree too deep: %v, %d; want it skipped and its sibling walked", err, n)
	}
}

// WalkUnlocked goes through folders their owner is locked out of, and fn can
// read the files if asked for. However the walk ends, everything has the
// permissions it had.
func TestWalkUnlocked(t *testing.T) {
	stop := errors.New("stop")
	all := []string{"a", "a/deep", "a/deep/er", "a/deep/er/f", "a/x", "b", "b/y", "b/z"}
	strict := func(_ string, err error) error { return err }
	for name, c := range map[string]struct {
		files bool
		at    string // where fn answers ends
		ends  error
		want  error
		seen  []string
	}{
		"to the end":     {seen: all},
		"with the files": {files: true, seen: all},
		"stopped below":  {files: true, at: "a/deep/er/f", ends: stop, want: stop, seen: all[:4]},
		"stopped at one": {at: "a/deep/er", ends: stop, want: stop, seen: all[:3]},
		"past a folder":  {at: "a/deep", ends: fs.SkipDir, seen: []string{"a", "a/deep", "a/x", "b", "b/y", "b/z"}},
	} {
		t.Run(name, func(t *testing.T) {
			dir, root := locked(t)
			// Bits that are no permission of the owner's stay as well.
			if err := os.Chmod(filepath.Join(dir, "b"), fs.ModeSticky|0o050); err != nil {
				t.Fatal(err)
			}
			before := modes(t, dir)
			var seen []string
			err := WalkUnlocked(root, c.files, func(p string, info fs.FileInfo, _ func() (string, error)) error {
				seen = append(seen, p)
				if info.Mode() != before[p] {
					t.Errorf("%s is shown as %v, want %v as it was", p, info.Mode(), before[p])
				}
				if info.Mode().IsRegular() {
					if b, err := root.ReadFile(p); p != "a/x" && p != "b/z" && (err == nil) != c.files {
						t.Errorf("reading %s = %q, %v", p, b, err)
					}
				}
				if p == c.at {
					return c.ends
				}
				return nil
			}, strict)
			if !errors.Is(err, c.want) || (c.want == nil) != (err == nil) || !slices.Equal(seen, c.seen) {
				t.Errorf("walked %v, %v; want %v, %v", seen, err, c.seen, c.want)
			}
			if after := modes(t, dir); !maps.Equal(after, before) {
				t.Errorf("the permissions are %v, want %v", after, before)
			}
		})
	}
}

// A folder too deep to go through ends the walk or not, as skip decides; it
// and those on the way to it have their permissions back.
func TestWalkUnlockedClosesOnEveryWayOut(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission bits do not bind root")
	}
	tooDeep := strings.TrimSuffix(strings.Repeat("d/", MaxDepth+1), "/")
	dir, root := tree(t, map[string]string{tooDeep + "/f": "", "z/f": ""})
	t.Cleanup(func() { open(dir) })
	closed := []string{tooDeep, "d/d", "d", "z"}
	for _, p := range closed {
		if err := os.Chmod(filepath.Join(dir, filepath.FromSlash(p)), 0); err != nil {
			t.Fatal(err)
		}
	}
	check := func(what string) {
		t.Helper()
		after := modes(t, dir)
		for _, p := range closed {
			if after[p].Perm() != 0 {
				t.Errorf("%s: %.20s is %v now", what, p, after[p])
			}
		}
	}
	n := 0
	count := func(p string, _ fs.FileInfo, _ func() (string, error)) error {
		if strings.HasPrefix(p, "z") {
			n++
		}
		return nil
	}
	if err := WalkUnlocked(root, true, count, nil); !errors.Is(err, ErrTooDeep) || n != 0 {
		t.Errorf("a strict walk = %v and %d behind it", err, n)
	}
	check("a strict walk")
	if err := WalkUnlocked(root, true, count, func(string, error) error { return nil }); err != nil || n != 2 {
		t.Errorf("a walk that goes on = %v and %d behind it, want 2", err, n)
	}
	check("a walk that goes on")
	func() {
		defer func() { recover() }()
		WalkUnlocked(root, true, func(p string, _ fs.FileInfo, _ func() (string, error)) error {
			if p == "z/f" {
				panic("fn")
			}
			return nil
		}, func(string, error) error { return nil })
	}()
	check("a panic")
}

// Permissions somebody sets while the walk is there are theirs.
func TestWalkUnlockedLeavesNewPermissionsAlone(t *testing.T) {
	dir, root := locked(t)
	if err := WalkUnlocked(root, false, func(p string, _ fs.FileInfo, _ func() (string, error)) error {
		switch p {
		case "b/y":
			return os.Chmod(filepath.Join(dir, "b"), 0o755)
		case "a/deep/er":
			// Another folder takes the place of a/deep.
			if err := os.Rename(filepath.Join(dir, "a", "deep"), filepath.Join(dir, "a", "moved")); err != nil {
				return err
			}
			return os.Mkdir(filepath.Join(dir, "a", "deep"), 0o700)
		}
		return nil
	}, func(string, error) error { return nil }); err != nil {
		t.Error(err)
	}
	for p, want := range map[string]fs.FileMode{"b": 0o755, "a/deep": 0o700} {
		if fi, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(p))); err != nil || fi.Mode().Perm() != want {
			t.Errorf("%s = %v, %v; want %v", p, fi, err, want)
		}
	}
}

// The closed folder is closed again also when the folder it is in was moved
// while the walk was in it.
func TestAClosedFolderThatMovedIsClosedAgain(t *testing.T) {
	dir, root := withModes(t, map[string]string{"in/shut/f": "", "in/z": ""}, map[string]fs.FileMode{"in/shut": 0})
	if err := WalkUnlocked(root, false, func(p string, _ fs.FileInfo, _ func() (string, error)) error {
		if p == "in/shut/f" {
			return os.Rename(filepath.Join(dir, "in"), filepath.Join(dir, "moved"))
		}
		return nil
	}, func(string, error) error { return nil }); err != nil {
		t.Error(err)
	}
	if fi, err := os.Lstat(filepath.Join(dir, "moved", "shut")); err != nil || fi.Mode().Perm() != 0 {
		t.Errorf("the closed folder is %v, %v; want it closed", fi, err)
	}
}

// A folder that took the place of a closed one just before that is opened is
// not closed for it.
func TestWhatTakesTheClosedFoldersPlaceStaysOpen(t *testing.T) {
	dir, root := locked(t)
	swap := func(p string) {
		t.Helper()
		p = filepath.Join(dir, filepath.FromSlash(p))
		if err := os.Rename(p, p+".old"); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(p, 0o755); err != nil {
			t.Fatal(err)
		}
		// One that needs opening too, for a while.
		if err := os.Chmod(p, 0o555); err != nil {
			t.Fatal(err)
		}
	}
	if err := WalkUnlocked(root, false, func(p string, _ fs.FileInfo, _ func() (string, error)) error {
		if p == "b" {
			swap(p)
		}
		return nil
	}, func(string, error) error { return nil }); err != nil {
		t.Error(err)
	}
	fi, err := os.Lstat(filepath.Join(dir, "b"))
	if err != nil || fi.Mode().Perm() != 0o555 {
		t.Errorf("the new folder is %v, %v; want it as it came", fi, err)
	}
	if fi, err := os.Lstat(filepath.Join(dir, "b.old")); err != nil || fi.Mode().Perm() != 0 {
		t.Errorf("the closed folder is %v, %v; want it closed", fi, err)
	}
}

// Nor is what a link leads to that took its place.
func TestWhatALinkInItsPlaceLeadsToStaysOpen(t *testing.T) {
	dir, root := locked(t)
	other := filepath.Join(dir, "a", "deep")
	if err := os.Chmod(other, 0o555); err != nil {
		t.Fatal(err)
	}
	if err := WalkUnlocked(root, false, func(p string, _ fs.FileInfo, _ func() (string, error)) error {
		if p != "b" {
			return nil
		}
		b := filepath.Join(dir, p)
		return errors.Join(os.Rename(b, b+".old"), os.Symlink(filepath.Join("a", "deep"), b))
	}, func(string, error) error { return nil }); err != nil {
		t.Error(err)
	}
	if fi, err := os.Lstat(other); err != nil || fi.Mode().Perm() != 0o555 {
		t.Errorf("the link's folder is %v, %v; want it as it was", fi, err)
	}
}

// Permissions the app set itself since the walk saw the folder stay too.
func TestWhatIsOpenedMeanwhileStaysOpen(t *testing.T) {
	dir, root := locked(t)
	if err := WalkUnlocked(root, false, func(p string, _ fs.FileInfo, _ func() (string, error)) error {
		if p == "b" {
			return os.Chmod(filepath.Join(dir, "b"), 0o555)
		}
		return nil
	}, func(string, error) error { return nil }); err != nil {
		t.Error(err)
	}
	if fi, err := os.Lstat(filepath.Join(dir, "b")); err != nil || fi.Mode().Perm() != 0o555 {
		t.Errorf("the folder is %v, %v; want 0555 as the app set it", fi, err)
	}
}

// RemoveAll takes what it removes back, and leaves its neighbours as they
// are.
func TestRemoveAllOfALockedFolder(t *testing.T) {
	dir, root := locked(t)
	if err := RemoveAll(root, "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "a")); !os.IsNotExist(err) {
		t.Errorf("still there: %v", err)
	}
	if fi, err := os.Lstat(filepath.Join(dir, "b")); err != nil || fi.Mode().Perm() != 0 {
		t.Errorf("the neighbour is now %v, %v", fi, err)
	}
	if err := RemoveAll(root, "missing"); err != nil {
		t.Errorf("RemoveAll of nothing = %v", err)
	}
}

// A folder too deep to go through does not hide a closed one after it.
func TestRemoveAllPastAFolderTooDeep(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission bits do not bind root")
	}
	dir, root := tree(t, map[string]string{"a/" + strings.Repeat("d/", MaxDepth+3) + "f": "", "a/z/f": ""})
	t.Cleanup(func() { open(dir) })
	for _, p := range []string{"d", "z"} {
		if err := os.Chmod(filepath.Join(dir, "a", p), 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := RemoveAll(root, "a"); err != nil {
		t.Errorf("RemoveAll = %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "a")); !os.IsNotExist(err) {
		t.Errorf("still there: %v", err)
	}
}

// A folder without write for its owner cannot be moved to another folder: it
// is opened for the move alone.
func TestRenameUnlocked(t *testing.T) {
	dir, root := locked(t)
	if err := RenameUnlocked(root, "b", "a/b"); err != nil {
		t.Fatal(err)
	}
	if err := RenameUnlocked(root, "a/x", "x"); err != nil {
		t.Fatal(err)
	}
	after := modes(t, dir)
	if after["a/b"] != fs.ModeDir || after["a/b/y"] != 0 || after["x"].Perm() != 0o644 {
		t.Errorf("the permissions after the moves are %v", after)
	}
	if err := RenameUnlocked(root, "missing", "a/missing"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("moving nothing = %v", err)
	}
	// A target that keeps it out leaves it where and as it was.
	if err := RenameUnlocked(root, "a/b", "a/deep/b"); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("a move into a closed folder = %v", err)
	}
	if after := modes(t, dir); after["a/b"] != fs.ModeDir {
		t.Errorf("after a failed move the folder is %v", after["a/b"])
	}
}

// An entry is read by way of the folder it was listed in, wherever that is by
// now, and never another in its place.
func TestAnEntryIsTheOneThatWasListed(t *testing.T) {
	dir, root := tree(t, map[string]string{"a/f": "listed", "a/g": "g", "a/h": "h", "a/i": "i", "other/f": "another"})
	at := func(p string) string { return filepath.Join(dir, filepath.FromSlash(p)) }
	must := func(err error) {
		if err != nil {
			t.Helper()
			t.Fatal(err)
		}
	}
	got := map[string]error{}
	must(WalkEntries(root, 100, func(e Entry) error {
		switch e.Path {
		case "a/f": // the folder is moved away, and another put in its place
			must(os.Rename(at("a"), at("z")))
			must(os.Rename(at("other"), at("a")))
		case "a/g":
			must(os.Remove(at("z/g")))
			must(os.Symlink("f", at("z/g")))
		case "a/h":
			must(os.Remove(at("z/h")))
			fsxtest.Pipe(t, at("z/h"))
		case "a/i":
			must(os.WriteFile(at("z/new"), []byte("new"), 0o644))
			must(os.Rename(at("z/new"), at("z/i")))
		default:
			return nil
		}
		f, _, err := e.Open()
		got[e.Path] = err
		if err != nil {
			return nil
		}
		defer f.Close()
		if b, err := io.ReadAll(f); err != nil || string(b) != "listed" {
			t.Errorf("%s holds %q (%v)", e.Path, b, err)
		}
		return nil
	}, nil))
	for p, want := range map[string]error{"a/f": nil, "a/g": ErrNotRegular, "a/h": ErrNotRegular, "a/i": ErrChanged} {
		if err, ok := got[p]; !ok || !errors.Is(err, want) {
			t.Errorf("%s: %v (walked %v), want %v", p, err, ok, want)
		}
	}
}
