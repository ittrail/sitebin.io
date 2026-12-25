package fsx

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/ittrail/sitebin.io/internal/fsx/fsxtest"
)

// A folder that belongs to somebody else has permissions that are not the
// server's to set: what cannot be changed in it is known before anything is.
func TestAFolderOfSomebodyElse(t *testing.T) {
	asRoot := fsxtest.AsUser(t)
	dir, root := tree(t, map[string]string{"f": ""})
	t.Cleanup(func() {
		asRoot(func() {
			for _, p := range []string{"ro", "shared", "shut"} {
				os.RemoveAll(filepath.Join(dir, p))
			}
		})
	})
	asRoot(func() {
		for p, perm := range map[string]fs.FileMode{"ro": 0o755, "shared": 0o777, "shut": 0o700} {
			p = filepath.Join(dir, p)
			if err := errors.Join(os.Mkdir(p, 0o755), os.WriteFile(filepath.Join(p, "f"), nil, 0o644), os.Chmod(p, perm)); err != nil {
				t.Error(err)
			}
		}
	})
	for p, want := range map[string]string{"ro/f": "ro", "ro/new/f": "ro", "shut/f": "shut", "shared/f": "", "shared/new/f": ""} {
		change := func() error {
			if d := filepath.Dir(p); filepath.Base(d) == "new" {
				return root.Mkdir(d, 0o755)
			}
			return root.Remove(p)
		}
		_, checked := CheckChange(root, p)
		for what, err := range map[string]error{"CheckChange": checked, "ChangeIn": ChangeIn(root, p, change)} {
			if want == "" {
				if err != nil {
					t.Errorf("%s(%s) = %v", what, p, err)
				}
				continue
			}
			var refused *fs.PathError
			if !errors.Is(err, fs.ErrPermission) || !errors.As(err, &refused) || refused.Path != want {
				t.Errorf("%s(%s) = %v, want a refusal that names %s", what, p, err, want)
			}
		}
	}
	if got := Closed(root, "shut/f"); got != "shut" {
		t.Errorf("Closed = %q, want shut", got)
	}
	if err := RemoveAll(root, "shut"); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("RemoveAll = %v, want it refused", err)
	}
}

// What RemoveAll could not remove is not left open.
func TestAFailedRemoveAllLeavesNothingOpen(t *testing.T) {
	asRoot := fsxtest.AsUser(t)
	dir, root := tree(t, map[string]string{"a/d/d/f": ""})
	theirs := filepath.Join(dir, "a", "d", "d", "theirs")
	t.Cleanup(func() { asRoot(func() { os.RemoveAll(filepath.Join(dir, "a")) }) })
	asRoot(func() {
		if err := errors.Join(os.Mkdir(theirs, 0o755), os.WriteFile(filepath.Join(theirs, "f"), nil, 0o644)); err != nil {
			t.Error(err)
		}
	})
	for _, p := range []string{"a/d/d", "a/d", "a"} {
		if err := os.Chmod(filepath.Join(dir, filepath.FromSlash(p)), 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := RemoveAll(root, "a"); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("RemoveAll = %v, want it refused", err)
	}
	asRoot(func() {
		after := modes(t, dir)
		for _, p := range []string{"a", "a/d", "a/d/d"} {
			if after[p].Perm() != 0 {
				t.Errorf("%s is %v now", p, after[p])
			}
		}
		if _, there := after["a/d/d/f"]; there {
			t.Error("a/d/d/f is still there")
		}
	})
}

// Whatever of a folder somebody else's permissions keep, CheckRemove says so,
// with the folder's path, and RemoveAll agrees.
func TestCheckRemove(t *testing.T) {

	asRoot := fsxtest.AsUser(t)
	mk := func(dir string, perm fs.FileMode, files ...string) error {
		err := os.MkdirAll(dir, 0o755)
		for _, f := range files {
			err = errors.Join(err, os.WriteFile(filepath.Join(dir, f), nil, 0o644))
		}
		return errors.Join(err, os.Chmod(dir, perm))
	}
	const sticky = 0o777 | fs.ModeSticky
	for name, c := range map[string]struct {
		theirs map[string]fs.FileMode // root's folders, with a file in each
		empty  map[string]fs.FileMode // and without
		ours   []string               // files of ours in them
		at     string
		want   string // the folder that keeps something
	}{
		"read-only":            {theirs: map[string]fs.FileMode{"d/ro": 0o755}, at: "d", want: "d/ro"},
		"closed":               {theirs: map[string]fs.FileMode{"d/shut": 0o700}, at: "d", want: "d/shut"},
		"names only":           {theirs: map[string]fs.FileMode{"d/list": 0o744}, at: "d", want: "d/list"},
		"in everything":        {theirs: map[string]fs.FileMode{"d/ro": 0o755}, at: ".", want: "d/ro"},
		"itself":               {theirs: map[string]fs.FileMode{"ro": 0o755}, at: "ro", want: "ro"},
		"itself, closed":       {theirs: map[string]fs.FileMode{"shut": 0o700}, at: "shut", want: "shut"},
		"in one of theirs":     {theirs: map[string]fs.FileMode{"ro": 0o755}, empty: map[string]fs.FileMode{"ro/in": 0o777}, at: "ro/in", want: "ro"},
		"open to all":          {theirs: map[string]fs.FileMode{"d/all": 0o777}, at: "d"},
		"empty":                {empty: map[string]fs.FileMode{"d/ro": 0o755}, at: "d"},
		"sticky, theirs in it": {theirs: map[string]fs.FileMode{"d/tmp": sticky}, at: "d", want: "d/tmp"},
		"sticky, ours in it":   {empty: map[string]fs.FileMode{"d/tmp": sticky}, ours: []string{"d/tmp/f"}, at: "d"},
	} {
		t.Run(name, func(t *testing.T) {
			dir, root := tree(t, map[string]string{"d/a/f": ""})
			t.Cleanup(func() {
				asRoot(func() {
					os.RemoveAll(filepath.Join(dir, "d"))
					os.RemoveAll(filepath.Join(dir, "ro"))
					os.RemoveAll(filepath.Join(dir, "shut"))
				})
			})
			asRoot(func() {
				for p, perm := range c.theirs {
					if err := mk(filepath.Join(dir, p), perm, "f"); err != nil {
						t.Error(err)
					}
				}
				for p, perm := range c.empty {
					if err := mk(filepath.Join(dir, p), perm); err != nil {
						t.Error(err)
					}
				}
			})
			for _, p := range c.ours {
				if err := os.WriteFile(filepath.Join(dir, p), nil, 0o644); err != nil {
					t.Error(err)
				}
			}
			// Behind a closed folder of ours as well.
			if c.at == "d" {
				if err := os.Chmod(filepath.Join(dir, "d"), 0); err != nil {
					t.Fatal(err)
				}
			}
			err := CheckRemove(root, c.at)
			var refused *fs.PathError
			if c.want == "" && err != nil {
				t.Errorf("CheckRemove = %v", err)
			}
			if c.want != "" && (!errors.Is(err, fs.ErrPermission) || !errors.As(err, &refused) || refused.Path != c.want) {
				t.Errorf("CheckRemove = %v, want a refusal that names %s", err, c.want)
			}
			if fi, err := os.Lstat(filepath.Join(dir, "d")); err != nil || (fi.Mode().Perm() == 0) != (c.at == "d") {
				t.Errorf("d is %v, %v", fi, err)
			}
			if c.at != "." {
				if err := RemoveAll(root, c.at); (err == nil) != (c.want == "") {
					t.Errorf("RemoveAll = %v", err)
				}
			}
		})
	}
}

// In a sticky folder the answer is about the one entry: only its owner may
// replace it, and everybody can add one.
func TestCheckChangeInAStickyFolder(t *testing.T) {
	asRoot := fsxtest.AsUser(t)
	dir, root := tree(t, map[string]string{"own/ours": ""})
	tmp := filepath.Join(dir, "tmp")
	t.Cleanup(func() { asRoot(func() { os.RemoveAll(tmp) }) })
	asRoot(func() {
		if err := errors.Join(os.Mkdir(tmp, 0o755), os.WriteFile(filepath.Join(tmp, "theirs"), nil, 0o666), os.Chmod(tmp, 0o777|fs.ModeSticky),
			os.WriteFile(filepath.Join(dir, "own", "theirs"), nil, 0o644)); err != nil {
			t.Error(err)
		}
	})
	if err := errors.Join(os.WriteFile(filepath.Join(tmp, "ours"), nil, 0o644), os.Chmod(filepath.Join(dir, "own"), 0o755|fs.ModeSticky)); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]struct{ all, ok bool }{
		"tmp/theirs": {false, false}, "tmp/ours": {false, true}, "tmp/new": {false, true},
		"own/theirs": {true, true}, "own/ours": {true, true}, // the folder's owner may do anything
	} {
		all, err := CheckChange(root, p)
		if all != want.all || (err == nil) != want.ok || (err != nil && !errors.Is(err, fs.ErrPermission)) {
			t.Errorf("CheckChange(%s) = %v, %v; want %+v", p, all, err, want)
		}
		if err == nil && filepath.Base(p) != "new" {
			if err := root.Remove(p); err != nil {
				t.Errorf("it said yes, but: %v", err)
			}
		}
	}
}

// A pipe that takes the folder's place at the wrong moment does not stop the
// look, nor a removal.
func TestSwappedPipesNeverBlockARemoval(t *testing.T) {
	dir, root := tree(t, map[string]string{"d/f": ""})
	d, pipe := filepath.Join(dir, "d"), fsxtest.Pipe(t, filepath.Join(dir, "pipe"))
	fsxtest.Swapped(t, "CheckRemove", d, pipe, func() { CheckRemove(root, "d") })
}
