package store

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/internal/fsx/fsxtest"
)

// A folder of another user, as a database server that does not run as
// Sitebin's own makes one, can change its parent folder only if that user lets
// others write to it. That is known before anything moves, and said.
func TestVolumesOfAnotherUser(t *testing.T) { bothWays(t, testVolumesOfAnotherUser) }

func testVolumesOfAnotherUser(t *testing.T, _ bool) {
	asRoot := fsxtest.AsUser(t)
	st := newTestStore(t)
	t.Cleanup(func() { asRoot(func() { os.RemoveAll(st.root) }) })
	// theirs gives everything at p to root, with that mode for the folder.
	theirs := func(p string, mode fs.FileMode) {
		t.Helper()
		asRoot(func() {
			err := filepath.WalkDir(p, func(p string, _ fs.DirEntry, err error) error { return errors.Join(err, os.Lchown(p, 0, 0)) })
			if err := errors.Join(err, os.Chmod(p, mode)); err != nil {
				t.Error(err)
			}
		})
	}
	// looks is v.holds for what only root may read.
	looks := func(v volumeSite, what, at, from, keep string) {
		t.Helper()
		asRoot(func() { v.holds(t, what, at, from, keep) })
	}
	refuses := func(err error, folder string) {
		t.Helper()
		if !errors.Is(err, fs.ErrPermission) || !strings.Contains(err.Error(), folder+" belongs to another user") {
			t.Errorf("%v, want a refusal that names %s and says why", err, folder)
		}
	}
	for _, mode := range []fs.FileMode{0o700, 0o755} {
		v := newVolumeSite(t, st)
		put(t, v.at, oldFiles)
		theirs(v.disk(v.from), mode)
		refuses(v.checkCopy(v.from)(), v.from)
		refuses(st.ReplaceVolume(v.Site, "db", v.from, v.keep), v.from)
		looks(v, "their source", oldTree, replicaTree, "nothing")

		v = newVolumeSite(t, st)
		put(t, v.at, oldFiles)
		theirs(v.at, mode)
		at := "sites/" + v.ViewID + "/files/db"
		refuses(v.checkCopy(v.from)(), at)
		refuses(v.checkTake(v.keep)(), at)
		refuses(st.ReplaceVolume(v.Site, "db", v.from, v.keep), at)
		refuses(TakeVolumeAt(st.root, v.ViewID, "db", v.keep), at)
		looks(v, "their folder", oldTree, replicaTree, "nothing")

		// Whether it is empty needs no look into it.
		v = newVolumeSite(t, st)
		before["an empty folder"].put(t, v.at)
		theirs(v.at, mode)
		// But a look is all a check has: it refuses one it cannot read.
		if err := v.checkCopy(v.from)(); mode == 0o700 {
			refuses(err, "sites/"+v.ViewID+"/files/db")
		} else if err != nil {
			t.Errorf("CheckVolumeCopy over their empty folder: %v", err)
		}
		if err := st.ReplaceVolume(v.Site, "db", v.from, v.keep); err != nil {
			t.Errorf("over their empty folder: %v", err)
		}
		looks(v, "their empty folder", replicaTree, "nothing", "nothing")

		v = newVolumeSite(t, st)
		put(t, v.at, oldFiles)
		theirs(v.at, mode)
		if err := st.ReserveVolume(v.Site, "db"); err != nil {
			t.Errorf("ReserveVolume over their folder: %v", err)
		}
		looks(v, "their folder, reserved", oldTree, replicaTree, "nothing")
	}
	// One that lets others write moves, with its owner.
	v := newVolumeSite(t, st)
	put(t, v.at, oldFiles)
	theirs(v.at, 0o777)
	theirs(v.disk(v.from), 0o777)
	if err := errors.Join(v.checkCopy(v.from)(), v.checkTake(v.keep)()); err != nil {
		t.Errorf("the checks of folders open to others: %v", err)
	}
	if err := st.ReplaceVolume(v.Site, "db", v.from, v.keep); err != nil {
		t.Fatal(err)
	}
	looks(v, "folders open to others", replicaTree, "nothing", oldTree)
}

// Folders a project, or an FTP client, closed to Sitebin's own user are
// opened for the move alone, and arrive as they were.
func TestVolumesInClosedFolders(t *testing.T) { bothWays(t, testVolumesInClosedFolders) }

func testVolumesInClosedFolders(t *testing.T, _ bool) {
	fsxtest.AsUser(t)
	st := newTestStore(t)
	mode := func(p string, want fs.FileMode) {
		t.Helper()
		if fi, err := os.Lstat(p); err != nil || fi.Mode().Perm() != want {
			t.Errorf("%s: %v, %v, want %v", p, fi.Mode().Perm(), err, want)
		}
	}
	chmod := func(p string, mode fs.FileMode) {
		t.Helper()
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
	}
	for _, closed := range []fs.FileMode{0, 0o500, 0o300} {
		v := newVolumeSite(t, st)
		put(t, v.at, oldFiles)
		files := v.FilesDir()
		t.Cleanup(func() {
			for _, p := range []string{files, v.at, v.disk(v.from), v.disk(v.keep)} {
				os.Chmod(p, 0o755)
			}
		})
		chmod(v.disk(v.from), closed)
		chmod(v.at, closed)
		chmod(files, closed)
		// A look into them leaves them as they are, too.
		if err := errors.Join(v.checkCopy(v.from)(), v.checkTake(v.keep)()); err != nil {
			t.Errorf("the checks of folders with %v: %v", closed, err)
		}
		mode(files, closed)
		chmod(files, 0o755)
		mode(v.at, closed)
		mode(v.disk(v.from), closed)
		chmod(files, closed)
		if err := st.ReplaceVolume(v.Site, "db", v.from, v.keep); err != nil {
			t.Fatalf("%v: %v", closed, err)
		}
		mode(files, closed)
		chmod(files, 0o755)
		mode(v.at, closed)
		mode(v.disk(v.keep), closed)
		chmod(v.at, 0o755)
		chmod(v.disk(v.keep), 0o755)
		v.holds(t, "replaced", replicaTree, "nothing", oldTree)

		// And away again, with what was reserved in its place meanwhile.
		chmod(v.at, closed)
		chmod(files, closed)
		if err := TakeVolumeAt(st.root, v.ViewID, "db", v.from); err != nil {
			t.Fatalf("%v: %v", closed, err)
		}
		mode(files, closed)
		mode(v.disk(v.from), closed)
		if err := st.ReserveVolume(v.Site, "db"); err != nil {
			t.Fatal(err)
		}
		mode(files, closed)
		chmod(files, 0o755)
		if got := stands(t, v.at); got != "an empty file" {
			t.Errorf("the folder is %q", got)
		}
		chmod(files, closed)
		if err := ReleaseVolumeAt(st.root, v.ViewID, "db"); err != nil {
			t.Fatal(err)
		}
		mode(files, closed)
		chmod(files, 0o755)
		if got := stands(t, v.at); got != "nothing" {
			t.Errorf("the folder is %q", got)
		}
		if err := st.ReplaceVolume(v.Site, "db", v.from, v.keep); err != nil {
			t.Fatal(err)
		}
		mode(v.at, closed)
	}
}
