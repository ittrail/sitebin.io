//go:build unix

package fsx

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"golang.org/x/sys/unix"
)

// withModes is tree with the given permissions, the innermost set first.
func withModes(t *testing.T, files map[string]string, perms map[string]fs.FileMode) (string, *os.Root) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("permission bits do not bind root")
	}
	dir, root := tree(t, files)
	t.Cleanup(func() { open(dir) })
	var ps []string
	for p := range perms {
		ps = append(ps, p)
	}
	slices.Sort(ps)
	for _, p := range slices.Backward(ps) {
		if err := os.Chmod(filepath.Join(dir, filepath.FromSlash(p)), perms[p]); err != nil {
			t.Fatal(err)
		}
	}
	return dir, root
}

// chain makes folders named d, each in the one before, levels deep below dir,
// with a file in each, and takes the permissions of every nth away. It goes
// from folder to folder: such a path is too long for one call.
func chain(t *testing.T, dir string, levels, nth int) {
	t.Helper()
	must := func(errs ...error) {
		t.Helper()
		if err := errors.Join(errs...); err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(dir, 0o755), os.WriteFile(filepath.Join(dir, "f"), nil, 0o644))
	in, err := os.OpenRoot(dir)
	must(err)
	var before []*os.Root // the folders a closed one is in
	for i := 1; i <= levels; i++ {
		must(in.Mkdir("d", 0o755))
		next, err := in.OpenRoot("d")
		must(err, next.WriteFile("f", nil, 0o644))
		if i%nth == 0 {
			before = append(before, in)
		} else {
			in.Close()
		}
		in = next
	}
	in.Close()
	for _, r := range before {
		must(r.Chmod("d", 0))
		r.Close()
	}
}

// A tree goes however deep its closed folders lie, also with fewer files
// allowed open than it has levels.
func TestRemoveAllAtAnyDepth(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission bits do not bind root")
	}
	top := t.TempDir()
	t.Cleanup(func() { exec.Command("chmod", "-R", "u+rwx", top).Run() })
	root, err := os.OpenRoot(top)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	chain(t, filepath.Join(top, "x", "a"), 3*MaxDepth, 700)
	chain(t, filepath.Join(top, "x", "b"), 2*MaxDepth, MaxDepth+1)
	var was unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &was); err != nil {
		t.Fatal(err)
	}
	few := was
	few.Cur = MaxDepth + 100
	if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &few); err != nil {
		t.Fatal(err)
	}
	defer unix.Setrlimit(unix.RLIMIT_NOFILE, &was)
	if err := RemoveAll(root, "x"); err != nil {
		t.Errorf("RemoveAll: %.200v", err)
	}
	if left, err := os.ReadDir(top); err != nil || len(left) != 0 {
		t.Errorf("left behind: %v, %v", left, err)
	}
}

// Closed names the first folder on a path that a walk cannot go through.
func TestClosed(t *testing.T) {
	dir, root := withModes(t, map[string]string{
		"none/in/f": "", "list/f": "", "enter/f": "", "write/f": "", "ro/f": "", "open/none/f": "", "file": "",
	}, map[string]fs.FileMode{
		"none": 0, "list": 0o600, "enter": 0o300, "write": 0o200, "ro": 0o555, "open/none": 0, "file": 0,
	})
	if err := os.Symlink("none", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]string{
		"none": "none", "none/in": "none", "none/in/f": "none", // nothing on the way
		"list": "list", "list/f": "list", // its names, but nothing about them
		"enter": "enter", "write": "write", // what is in it, for who knows the name
		"ro": "", "open": "", "open/none": "open/none", "open/none/f": "open/none",
		"file": "", "link": "", "link/in": "", "missing": "", "missing/x": "", "file/x": "", "../x": "", ".": "",
	} {
		if got := Closed(root, p); got != want {
			t.Errorf("Closed(%s) = %q, want %q", p, got, want)
		}
	}
}

// A folder whose names can be read, and nothing about them, is one folder the
// walk cannot go through, not one per name.
func TestAWalkNamesTheFolderItMayNotSearch(t *testing.T) {
	_, root := withModes(t, map[string]string{"a/list/x": "", "a/list/y": "", "a/z": ""}, map[string]fs.FileMode{"a/list": 0o600})
	var skipped, seen []string
	err := WalkAll(root, func(p string, _ fs.FileInfo, _ func() (string, error)) error {
		seen = append(seen, p)
		return nil
	}, func(p string, err error) error {
		skipped = append(skipped, p)
		if !errors.Is(err, fs.ErrPermission) {
			t.Errorf("%s: %v", p, err)
		}
		return nil
	})
	if err != nil || !slices.Equal(skipped, []string{"a/list"}) || !slices.Equal(seen, []string{"a", "a/list", "a/z"}) {
		t.Errorf("walked %v, skipped %v, %v", seen, skipped, err)
	}
}

// A change in a folder its owner may not write to is made, and the folder is
// as it was afterwards. The folder is the last one there on the way.
func TestChangeIn(t *testing.T) {
	stop := errors.New("stop")
	for name, c := range map[string]struct {
		at     string
		change func(root *os.Root) error
		want   error
		gone   string
		made   string
	}{
		"remove":           {at: "ro/f", change: func(r *os.Root) error { return r.Remove("ro/f") }, gone: "ro/f"},
		"make folders":     {at: "ro/new/er/f", change: func(r *os.Root) error { return r.MkdirAll("ro/new/er", 0o755) }, made: "ro/new/er"},
		"without a search": {at: "shut/in/f", change: func(r *os.Root) error { return r.Remove("shut/in/f") }, gone: "shut/in/f"},
		"fails all the same": {at: "ro/f", want: stop, change: func(r *os.Root) error {
			if err := r.Remove("ro/f"); err != nil {
				return err
			}
			return stop
		}},
		"no matter of the folder": {at: "ro/f", want: stop, change: func(*os.Root) error { return stop }},
	} {
		t.Run(name, func(t *testing.T) {
			perms := map[string]fs.FileMode{"ro": 0o555, "shut/in": 0o400}
			dir, root := withModes(t, map[string]string{"ro/f": "", "ro/g": "", "shut/in/f": "", "shut/in/g": ""}, perms)
			if err := ChangeIn(root, c.at, func() error { return c.change(root) }); !errors.Is(err, c.want) || (c.want == nil) != (err == nil) {
				t.Errorf("ChangeIn = %v, want %v", err, c.want)
			}
			after := modes(t, dir)
			for p, want := range perms {
				if after[p].Perm() != want {
					t.Errorf("%s is %v now, want %v", p, after[p], want)
				}
			}
			if _, there := after[c.gone]; there {
				t.Errorf("%s is still there", c.gone)
			}
			if _, there := after[c.made]; c.made != "" && !there {
				t.Errorf("%s was not made", c.made)
			}
		})
	}
	// The folder root itself is.
	dir, root := withModes(t, map[string]string{"f": "", "g": ""}, map[string]fs.FileMode{".": 0o555})
	if err := ChangeIn(root, "f", func() error { return root.Remove("f") }); err != nil {
		t.Errorf("in the root's own folder: %v", err)
	}
	if fi, err := os.Lstat(dir); err != nil || fi.Mode().Perm() != 0o555 {
		t.Errorf("the root's own folder is %v, %v", fi, err)
	}
	// However the change ends.
	func() {
		defer func() { recover() }()
		ChangeIn(root, "g", func() error {
			if err := root.Remove("g"); err != nil {
				return err
			}
			panic("change")
		})
	}()
	if fi, err := os.Lstat(dir); err != nil || fi.Mode().Perm() != 0o555 {
		t.Errorf("after a panic the root's own folder is %v, %v", fi, err)
	}
}

// What cannot be changed names the folder, before a change and after one, and
// a refusal of its own is no reason to open anything.
func TestChangeInNamesWhatItCannotChange(t *testing.T) {
	_, root := withModes(t, map[string]string{"ok/f": ""}, nil)
	var refused *fs.PathError
	err := ChangeIn(root, "ok/new/f", func() error { return fs.ErrPermission })
	if !errors.Is(err, fs.ErrPermission) || !errors.As(err, &refused) || refused.Path != "ok" {
		t.Errorf("ChangeIn = %v, want a refusal that names ok", err)
	}
	for _, p := range []string{"ok/new/f", "f"} {
		if all, err := CheckChange(root, p); !all || err != nil {
			t.Errorf("CheckChange(%s) = %v, %v", p, all, err)
		}
	}
}

// A folder can be asked about by its name in an open one, whatever happens to
// the way there.
func TestClosedIn(t *testing.T) {
	perms := map[string]fs.FileMode{"in/none": 0, "in/list": 0o600, "in/enter": 0o300, "in/ro": 0o555, "in/file": 0}
	dir, root := withModes(t, map[string]string{"in/none/f": "", "in/list/f": "", "in/enter/f": "", "in/ro/f": "", "in/file": ""}, perms)
	if err := os.Symlink("none", filepath.Join(dir, "in", "link")); err != nil {
		t.Fatal(err)
	}
	f, _, err := Open(root, "in")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := os.Rename(filepath.Join(dir, "in"), filepath.Join(dir, "moved")); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{"none": true, "list": true, "enter": true, "ro": false, "file": false, "link": false, "missing": false} {
		if got := ClosedIn(f, name); got != want {
			t.Errorf("ClosedIn(%s) = %v, want %v", name, got, want)
		}
	}
}

// Where a folder is expected, a link that leads out of the root is answered
// the same whatever is there, and so is one that leads to nothing.
func TestALinkOutOfTheRootSaysNothingAboutItsTarget(t *testing.T) {
	_, other := tree(t, map[string]string{"is/there/f": "x"})
	dir, root := tree(t, map[string]string{"app/f": "", "file": ""})
	links := map[string]string{
		"there": filepath.Join(other.Name(), "is", "there"), "missing": filepath.Join(other.Name(), "is", "missing"),
		"up": "../../" + filepath.Base(other.Name()), "up-missing": "../../missing",
		"nothing": "gone", "chain": "there", "to-file": "../file", "round": "round",
		"system": "/etc", "shared": os.TempDir(),
	}
	for name, to := range links {
		if err := os.Symlink(to, filepath.Join(dir, "app", name)); err != nil {
			t.Fatal(err)
		}
	}
	for name := range links {
		for _, below := range []string{"f", "new/f"} {
			p := "app/" + name + "/" + below
			if all, err := CheckChange(root, p); all || err == nil || errors.Is(err, fs.ErrPermission) {
				t.Errorf("CheckChange(%s) = %v, %v; want an error that is no refusal", p, all, err)
			}
		}
	}
	if _, err := CheckChange(root, "file/f"); !errors.Is(err, ErrNotDir) {
		t.Errorf("CheckChange below a file = %v, want ErrNotDir", err)
	}
}

// A link inside the root is followed to its folder, which is Sitebin's own
// as any other.
func TestChangeInBehindALink(t *testing.T) {
	dir, root := withModes(t, map[string]string{"releases/1/f": "", "releases/1/g": ""}, map[string]fs.FileMode{"releases/1": 0o555})
	if err := os.Symlink("releases/1", filepath.Join(dir, "current")); err != nil {
		t.Fatal(err)
	}
	if all, err := CheckChange(root, "current/f"); !all || err != nil {
		t.Errorf("CheckChange = %v, %v", all, err)
	}
	for p, change := range map[string]func() error{
		"current/f":     func() error { return root.Remove("current/f") },
		"current/new/f": func() error { return root.MkdirAll("current/new", 0o755) },
	} {
		if err := ChangeIn(root, p, change); err != nil {
			t.Errorf("ChangeIn(%s) = %v", p, err)
		}
	}
	after := modes(t, dir)
	if _, there := after["releases/1/f"]; there || after["releases/1/new"] == 0 || after["releases/1"].Perm() != 0o555 {
		t.Errorf("afterwards: %v", after)
	}
}

// Only the entry that was seen gets its permissions changed, and only it gets
// its old ones back.
func TestUnlockKnowsTheEntryAgain(t *testing.T) {
	dir, root := withModes(t, map[string]string{"a/f": "", "b/f": "", "c/f": ""}, map[string]fs.FileMode{"a": 0, "b": 0, "c": 0})
	b, err := root.Lstat("b")
	if err != nil {
		t.Fatal(err)
	}
	if u := unlock(root, "a", b); u != nil {
		t.Errorf("a was opened for b: %+v", u)
	}
	if UnlockEntry(root, "a", b) != nil {
		t.Error("UnlockEntry opened a for b")
	}

	// Another folder takes c's place right after c was opened.
	afterUnlock = func(string) {
		if err := errors.Join(os.Rename(filepath.Join(dir, "c"), filepath.Join(dir, "old")), os.Mkdir(filepath.Join(dir, "c"), 0o755)); err != nil {
			t.Error(err)
		}
	}
	defer func() { afterUnlock = nil }()
	c, err := root.Lstat("c")
	if err != nil {
		t.Fatal(err)
	}
	if u := unlock(root, "c", c); u != nil {
		t.Errorf("the new c was taken for the old: %+v", u)
		u.lock(root)
	}
	after := modes(t, dir)
	for p, want := range map[string]fs.FileMode{"a": 0, "b": 0, "c": 0o755} {
		if after[p].Perm() != want {
			t.Errorf("%s is %v, want %v", p, after[p], want)
		}
	}
}

// Everything that is Sitebin's own can go, and the look changes nothing.
func TestCheckRemoveOfItsOwn(t *testing.T) {
	perms := map[string]fs.FileMode{"shut/in": 0, "shut/list": 0o600, "shut": 0, "ro": 0o555}
	dir, root := withModes(t, map[string]string{"shut/in/f": "", "shut/list/f": "", "ro/sub/f": "", "f": ""}, perms)
	for _, name := range []string{".", "shut", "ro", "ro/sub", "f", "missing", "missing/x"} {
		if err := CheckRemove(root, name); err != nil {
			t.Errorf("CheckRemove(%s) = %v", name, err)
		}
	}
	after := modes(t, dir)
	for p, want := range perms {
		if after[p].Perm() != want {
			t.Errorf("%s is %v now, want %v", p, after[p], want)
		}
	}
}
