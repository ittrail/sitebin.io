package store

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// everything is what is below dir: each entry with its permissions, its time
// and what it holds.
func everything(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := os.Lstat(p) // the listing of a folder on NTFS can have an old time
		if err != nil {
			return err
		}
		var holds []byte
		if fi.Mode().IsRegular() {
			if holds, err = os.ReadFile(p); err != nil {
				return err
			}
		}
		fmt.Fprintf(&b, "%s %v %v %q\n", p, fi.Mode(), fi.ModTime().UnixNano(), holds)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// whyNot is what a caller can tell of err: "ok" of none.
func whyNot(err error) string {
	if err == nil {
		return "ok"
	}
	var is []string
	for _, e := range []error{ErrBadPath, ErrNotFound, ErrNotContainerSite, ErrLocked, fs.ErrNotExist, fs.ErrExist, fs.ErrPermission, syscall.EXDEV} {
		if errors.Is(err, e) {
			is = append(is, e.Error())
		}
	}
	if is == nil {
		return "another error"
	}
	return strings.Join(is, ", ")
}

// asks runs a check, which must change nothing, and answers what it says.
func (v volumeSite) asks(t *testing.T, what string, check func() error) string {
	t.Helper()
	was := everything(t, v.root)
	did, err := v.steps(-1, check)
	if is := everything(t, v.root); is != was || len(did) != 0 {
		t.Errorf("%s: the check changed something (%q):\n%s\nbefore:\n%s", what, did, is, was)
	}
	return whyNot(err)
}

func (v volumeSite) checkTake(to string) func() error {
	return func() error { return CheckTakeVolumeAt(v.root, v.ViewID, "db", to) }
}

func (v volumeSite) checkCopy(from string) func() error {
	return func() error { return CheckVolumeCopy(v.root, v.ViewID, "db", from) }
}

// Whoever notes a move before it is made asks first, and a note of one that is
// refused for good would hold the site for good. So a check answers what the
// move does, whatever stands at the two places.
func TestVolumeChecksAnswerAsTheMoves(t *testing.T) {
	st := newTestStore(t)
	site := newVolumeSite(t, st)
	for at, a := range before {
		for beside, b := range before {
			set := func() volumeSite {
				v := site.fresh(t)
				if err := os.RemoveAll(v.disk(v.from)); err != nil {
					t.Fatal(err)
				}
				a.put(t, v.at)
				b.put(t, v.disk(v.from))
				return v
			}
			states := at + " at the site, " + beside + " beside it"

			v := set()
			said := v.asks(t, states, v.checkTake(v.from))
			if did := whyNot(TakeVolumeAt(st.root, v.ViewID, "db", v.from)); said != did {
				t.Errorf("%s: CheckTakeVolumeAt answers %q, TakeVolumeAt %q", states, said, did)
			}
			if want := at == "a database" && beside == "nothing"; (said == "ok") != want {
				t.Errorf("%s: CheckTakeVolumeAt answers %q", states, said)
			}

			v = set()
			said = v.asks(t, states, v.checkCopy(v.from))
			did := whyNot(st.ReplaceVolume(v.Site, "db", v.from, v.keep))
			if at == "a database" && beside == "an empty file" {
				// That is the end of a call that was cut short, but no copy.
				if did != "ok" {
					t.Errorf("%s: ReplaceVolume answers %q", states, did)
				}
				did = whyNot(fs.ErrNotExist)
			}
			if said != did {
				t.Errorf("%s: CheckVolumeCopy answers %q, ReplaceVolume %q", states, said, did)
			}
			if want := beside == "a database"; (said == "ok") != want {
				t.Errorf("%s: CheckVolumeCopy answers %q", states, said)
			}
		}
	}
}

func TestVolumeChecksRefuseWhatTheMovesDo(t *testing.T) {
	st := newTestStore(t)
	other := newVolumeSite(t, st)
	meta := func(set func(m *Meta)) func(t *testing.T, v volumeSite) {
		return func(t *testing.T, v volumeSite) {
			if err := st.UpdateObserved(v.Site, func(m *Meta) error { set(m); return nil }); err != nil {
				t.Fatal(err)
			}
		}
	}
	past := time.Now().Add(-time.Hour)
	nothing := func(*testing.T, volumeSite) {}
	missing := func(p func(v volumeSite) string) func(t *testing.T, v volumeSite) {
		return func(t *testing.T, v volumeSite) {
			if err := os.RemoveAll(p(v)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, c := range map[string]struct {
		set        func(t *testing.T, v volumeSite)
		take, copy string // what each answers
	}{
		"as it should be":       {nothing, "ok", "ok"},
		"a locked site":         {meta(func(m *Meta) { m.Locked = &SiteLock{At: past, By: "operator", Reason: "abuse"} }), whyNot(ErrLocked), "ok"},
		"an expired site":       {meta(func(m *Meta) { m.ExpiresAt = &past }), "ok", "ok"},
		"a project that is off": {meta(func(m *Meta) { m.Container = &ContainerMeta{Status: ContainerStopped} }), "ok", "ok"},
		"not in container mode": {meta(func(m *Meta) { m.Mode = ModeWebserver }), whyNot(ErrNotContainerSite), whyNot(ErrNotContainerSite)},
		"a site that is gone":   {missing(func(v volumeSite) string { return v.Dir() }), whyNot(ErrNotFound), whyNot(ErrNotFound)},
		"a site without files":  {missing(func(v volumeSite) string { return v.FilesDir() }), whyNot(fs.ErrNotExist), "ok"},
		"a file for the files": {func(t *testing.T, v volumeSite) {
			missing(func(v volumeSite) string { return v.FilesDir() })(t, v)
			put(t, v.Dir(), map[string]string{"files": "x"})
		}, whyNot(ErrBadPath), "another error"},
		"a file for the copies": {func(t *testing.T, v volumeSite) {
			copies := filepath.Dir(v.disk(v.from))
			missing(func(volumeSite) string { return copies })(t, v)
			put(t, filepath.Dir(copies), map[string]string{"db": "x"})
		}, whyNot(ErrBadPath), whyNot(ErrBadPath)},
		"a link for the copies": {func(t *testing.T, v volumeSite) {
			copies := filepath.Dir(v.disk(v.from))
			missing(func(volumeSite) string { return copies })(t, v)
			if err := os.Symlink(filepath.Join("..", other.ViewID, "db"), copies); err != nil {
				t.Skipf("cannot make links here: %v", err)
			}
		}, whyNot(ErrBadPath), whyNot(ErrBadPath)},
		"a link for the database's file": {func(t *testing.T, v volumeSite) {
			for _, p := range []string{v.at, v.disk(v.from)} {
				file := filepath.Join(p, databaseFile)
				if err := errors.Join(os.Rename(file, file+"x"), os.Symlink(databaseFile+"x", file)); err != nil {
					t.Skipf("cannot make links here: %v", err)
				}
			}
		}, whyNot(ErrBadPath), whyNot(ErrBadPath)},
	} {
		t.Run(name, func(t *testing.T) {
			v := newVolumeSite(t, st)
			put(t, v.at, oldFiles)
			c.set(t, v)
			if said := v.asks(t, "take", v.checkTake(v.keep)); said != c.take {
				t.Errorf("CheckTakeVolumeAt answers %q, want %q", said, c.take)
			}
			if said := v.asks(t, "copy", v.checkCopy(v.from)); said != c.copy {
				t.Errorf("CheckVolumeCopy answers %q, want %q", said, c.copy)
			}
			// ReplaceVolume first: the other one takes the folder away.
			if did := whyNot(replaceVolume(st.root, v.ViewID, "db", v.from, v.beside("kept-1"))); did != c.copy {
				t.Errorf("ReplaceVolume answers %q, want %q", did, c.copy)
			}
			if name == "a site without files" { // it has some now
				missing(func(v volumeSite) string { return v.FilesDir() })(t, v)
			}
			if did := whyNot(TakeVolumeAt(st.root, v.ViewID, "db", v.keep)); did != c.take {
				t.Errorf("TakeVolumeAt answers %q, want %q", did, c.take)
			}
		})
	}

	v := newVolumeSite(t, st)
	put(t, v.at, oldFiles)
	for name, c := range map[string]struct{ site, folder, beside string }{
		"no site":                {"../" + v.ViewID, "db", v.keep},
		"no folder name":         {v.ViewID, "../db", v.keep},
		"a hidden folder":        {v.ViewID, ".db", v.keep},
		"another site's":         {v.ViewID, "db", other.keep},
		"the copies' own folder": {v.ViewID, "db", path.Dir(v.keep)},
		"the site's files":       {v.ViewID, "db", "sites/" + v.ViewID + "/files/db"},
		"a way up":               {v.ViewID, "db", path.Dir(v.keep) + "/../" + keptCopy},
		"no path":                {v.ViewID, "db", ""},
	} {
		take := v.asks(t, name, func() error { return CheckTakeVolumeAt(st.root, c.site, c.folder, c.beside) })
		from := v.asks(t, name, func() error { return CheckVolumeCopy(st.root, c.site, c.folder, c.beside) })
		if want := whyNot(ErrBadPath); take != want || from != want {
			t.Errorf("%s: the answers are %q and %q, want %q", name, take, from, want)
		}
	}
}

// The folder for a database's copies is made with the note of the move, so it
// may be missing when somebody asks. Without a node nothing makes it.
func TestCheckTakeVolumeAtBeforeTheNote(t *testing.T) {
	st := newTestStore(t)
	v := newVolumeSite(t, st)
	put(t, v.at, oldFiles)
	copies := filepath.Dir(v.disk(v.keep))
	for _, gone := range []string{copies, filepath.Dir(copies), filepath.Join(st.root, "cluster", "node", "replicas")} {
		if err := os.RemoveAll(gone); err != nil {
			t.Fatal(err)
		}
		if said := v.asks(t, gone, v.checkTake(v.keep)); said != "ok" {
			t.Errorf("without %s it answers %q", gone, said)
		}
	}
	if err := os.MkdirAll(copies, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := TakeVolumeAt(st.root, v.ViewID, "db", v.keep); err != nil {
		t.Errorf("with the folder: %v", err)
	}

	v = newVolumeSite(t, st)
	put(t, v.at, oldFiles)
	if err := os.RemoveAll(filepath.Join(st.root, "cluster")); err != nil {
		t.Fatal(err)
	}
	if said, did := v.asks(t, "without a node", v.checkTake(v.keep)), whyNot(TakeVolumeAt(st.root, v.ViewID, "db", v.keep)); said != did || said != whyNot(fs.ErrNotExist) {
		t.Errorf("without a node: the check answers %q, TakeVolumeAt %q", said, did)
	}
}
