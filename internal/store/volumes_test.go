package store

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/fsx"
)

const (
	replica  = "d-0a1b2c3d"
	keptCopy = "kept-20261223-0a1b2c3d"
)

// volumeSite is a site in container mode on a cluster's node, with nothing at
// its folder db yet and a prepared database beside it.
type volumeSite struct {
	*Store
	*Site
	at         string // the folder db, on the disk
	from, keep string // as the operations name them
}

func newVolumeSite(t *testing.T, st *Store) volumeSite {
	t.Helper()
	site, _, err := st.Create()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Update(site, func(m *Meta) error { m.Mode = ModeContainer; return nil }); err != nil {
		t.Fatal(err)
	}
	return volumeSite{Store: st, Site: site, at: filepath.Join(site.FilesDir(), "db")}.fresh(t)
}

// fresh is v as it was in the beginning: a new site takes a while.
func (v volumeSite) fresh(t *testing.T) volumeSite {
	t.Helper()
	v.from, v.keep = v.beside(replica), v.beside(keptCopy)
	if err := errors.Join(os.RemoveAll(v.at), os.RemoveAll(filepath.Dir(v.disk(v.from)))); err != nil {
		t.Fatal(err)
	}
	put(t, v.disk(v.from), replicaFiles)
	return v
}

var (
	replicaFiles = map[string]string{"mysql.ibd": "replica", "app/t.ibd": "all rows"}
	oldFiles     = map[string]string{"mysql.ibd": "old", "app/t.ibd": "some rows"}
)

const (
	replicaTree = "app/t.ibd=all rows mysql.ibd=replica"
	oldTree     = "app/t.ibd=some rows mysql.ibd=old"
)

// beside is the path of a copy of the site's folder db.
func (v volumeSite) beside(copy string) string {
	return path.Join("cluster/node/replicas", v.ViewID, "db", copy)
}

func (v volumeSite) disk(rel string) string { return filepath.Join(v.root, filepath.FromSlash(rel)) }

// stands says what is at p: "nothing", "an empty folder", "an empty file", or
// the files and what they hold.
func stands(t *testing.T, p string) string {
	t.Helper()
	fi, err := os.Lstat(p)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "nothing"
	case err != nil:
		t.Fatal(err)
	case fi.Mode().IsRegular() && fi.Size() == 0:
		return "an empty file"
	case fi.Mode().IsRegular():
		return "a file"
	case !fi.IsDir():
		return fi.Mode().Type().String()
	}
	if s := treeOf(t, p); s != "" {
		return s
	}
	return "an empty folder"
}

// holds checks what is at the folder db, and at the two paths beside it.
func (v volumeSite) holds(t *testing.T, what, at, from, keep string) {
	t.Helper()
	for _, c := range [][3]string{{"the folder", v.at, at}, {"the source", v.disk(v.from), from}, {"the kept one", v.disk(v.keep), keep}} {
		if got := stands(t, c[1]); got != c[2] {
			t.Errorf("%s: %s is %q, want %q", what, c[0], got, c[2])
		}
	}
}

// before is what can stand at the folder db when it is replaced, and what is
// kept of it.
var before = map[string]struct {
	put   func(t *testing.T, p string)
	keeps string
}{
	"nothing": {func(*testing.T, string) {}, "nothing"},
	"an empty folder": {func(t *testing.T, p string) {
		if err := os.Mkdir(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}, "nothing"},
	"an empty file": {func(t *testing.T, p string) { put(t, filepath.Dir(p), map[string]string{filepath.Base(p): ""}) }, "nothing"},
	"a file":        {func(t *testing.T, p string) { put(t, filepath.Dir(p), map[string]string{filepath.Base(p): "x"}) }, "a file"},
	"a database":    {func(t *testing.T, p string) { put(t, p, oldFiles) }, oldTree},
	"no database":   {func(t *testing.T, p string) { put(t, p, map[string]string{"half": "x"}) }, "half=x"},
}

// bothWays runs test on a file system where two entries change places in one
// step, if this is one, and as on one where they cannot.
func bothWays(t *testing.T, test func(t *testing.T, swaps bool)) {
	t.Helper()
	t.Run("in one step", func(t *testing.T) {
		// Where t.TempDir is, but not that: test may go on as another user.
		dir, err := os.MkdirTemp(os.Getenv("GOTMPDIR"), "")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(dir)
		put(t, dir, map[string]string{"file": "", "folder/f": ""})
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		if err := fsx.SwapUnlocked(root, "folder", "file"); errors.Is(err, errors.ErrUnsupported) {
			t.Skip("not on this file system")
		} else if err != nil {
			t.Fatal(err)
		}
		test(t, true)
	})
	t.Run("in two steps", func(t *testing.T) {
		volumesSwap = false
		defer func() { volumesSwap = true }()
		test(t, false)
	})
}

func TestReplaceVolume(t *testing.T) { bothWays(t, testReplaceVolume) }

func testReplaceVolume(t *testing.T, _ bool) {
	st, r := observed(t)
	for name, c := range before {
		t.Run(name, func(t *testing.T) {
			v := newVolumeSite(t, st)
			c.put(t, v.at)
			r.take()
			if err := st.ReplaceVolume(v.Site, "db", v.from, v.keep); err != nil {
				t.Fatal(err)
			}
			v.holds(t, "replaced", replicaTree, "nothing", c.keeps)
			sameSet(t, "ReplaceVolume", r.take(), want(SiteUnit(v.ViewID)))
			// A project starts on it.
			if _, err := st.PrepareVolume(v.Site, "db"); err != nil {
				t.Error(err)
			}
		})
	}
	t.Run("a site without files", func(t *testing.T) {
		v := newVolumeSite(t, st)
		if err := os.Remove(v.FilesDir()); err != nil {
			t.Fatal(err)
		}
		if err := st.ReplaceVolume(v.Site, "db", v.from, v.keep); err != nil {
			t.Fatal(err)
		}
		v.holds(t, "replaced", replicaTree, "nothing", "nothing")
	})
}

func TestReplaceVolumeWithoutASourceChangesNothing(t *testing.T) {
	st := newTestStore(t)
	for name, c := range before {
		t.Run(name, func(t *testing.T) {
			v := newVolumeSite(t, st)
			c.put(t, v.at)
			was := stands(t, v.at)
			if err := os.RemoveAll(v.disk(v.from)); err != nil {
				t.Fatal(err)
			}
			if err := st.ReplaceVolume(v.Site, "db", v.from, v.keep); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("without a source: %v, want fs.ErrNotExist", err)
			}
			v.holds(t, "without a source", was, "nothing", "nothing")

			// Nor does this node have one that was never part of a cluster.
			if err := os.RemoveAll(filepath.Join(st.root, "cluster")); err != nil {
				t.Fatal(err)
			}
			if err := st.ReplaceVolume(v.Site, "db", v.from, v.keep); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("without a node: %v, want fs.ErrNotExist", err)
			}
			v.holds(t, "without a node", was, "nothing", "nothing")
		})
	}
	// The site's folder of files is not made for nothing either.
	v := newVolumeSite(t, st)
	if err := errors.Join(os.RemoveAll(v.disk(v.from)), os.Remove(v.FilesDir())); err != nil {
		t.Fatal(err)
	}
	if err := st.ReplaceVolume(v.Site, "db", v.from, v.keep); !errors.Is(err, fs.ErrNotExist) || stands(t, v.FilesDir()) != "nothing" {
		t.Errorf("without a source and files: %v, and the files are %q", err, stands(t, v.FilesDir()))
	}
}

func TestReplaceVolumeRefusesLinksAndOtherPaths(t *testing.T) {
	st := newTestStore(t)
	v := newVolumeSite(t, st)
	put(t, v.at, oldFiles)
	other := newVolumeSite(t, st)
	refused := func(t *testing.T, err, want error) {
		t.Helper()
		// Only a source that is missing may say so: the caller takes that for
		// one that is in use already.
		if !errors.Is(err, want) || errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%v, want %v", err, want)
		}
		v.holds(t, "refused", oldTree, replicaTree, "nothing")
	}
	replicas := path.Dir(v.from)
	for name, c := range map[string]struct{ folder, from, keep string }{
		"no folder name":               {"a/b", v.from, v.keep},
		"a hidden folder":              {".db", v.from, v.keep},
		"another site's copy":          {"db", other.from, v.keep},
		"into another site's":          {"db", v.from, other.keep},
		"another folder's copy":        {"app", v.from, v.keep},
		"the replicas themselves":      {"db", replicas, v.keep},
		"below a copy":                 {"db", v.from + "/app", v.keep},
		"into a copy":                  {"db", v.from, v.from + "/kept"},
		"a way up":                     {"db", replicas + "/../db/" + replica, v.keep},
		"up from there":                {"db", replicas + "/..", v.keep},
		"a slash too many":             {"db", v.from + "/", v.keep},
		"the site's own files":         {"db", "sites/" + v.ViewID + "/files/db", v.keep},
		"kept in the site's files":     {"db", v.from, "sites/" + v.ViewID + "/files/old"},
		"an absolute path":             {"db", "/" + v.from, v.keep},
		"with the system's separators": {"db", strings.ReplaceAll(v.from, "/", `\`), v.keep},
		"kept where it is":             {"db", v.from, v.from},
		"no source":                    {"db", "", v.keep},
		"no place to keep":             {"db", v.from, ""},
	} {
		t.Run(name, func(t *testing.T) { refused(t, st.ReplaceVolume(v.Site, c.folder, c.from, c.keep), ErrBadPath) })
	}
	t.Run("something is kept there", func(t *testing.T) {
		for _, there := range []string{"an empty folder", "a database", "a file"} {
			before[there].put(t, v.disk(v.keep))
			err := st.ReplaceVolume(v.Site, "db", v.from, v.keep)
			if err := os.RemoveAll(v.disk(v.keep)); err != nil {
				t.Fatal(err)
			}
			refused(t, err, fs.ErrExist)
		}
		// A file would take the place of a file without a word.
		l := newVolumeSite(t, st)
		before["a file"].put(t, l.at)
		before["a file"].put(t, l.disk(l.keep))
		if err := st.ReplaceVolume(l.Site, "db", l.from, l.keep); !errors.Is(err, fs.ErrExist) {
			t.Errorf("a file over a file: %v, want fs.ErrExist", err)
		}
		l.holds(t, "a file over a file", "a file", replicaTree, "a file")
	})
	t.Run("no database", func(t *testing.T) {
		marker := filepath.Join(v.disk(v.from), "mysql.ibd")
		aside := filepath.Join(t.TempDir(), "mysql.ibd")
		if err := os.Rename(marker, aside); err != nil {
			t.Fatal(err)
		}
		missing := st.ReplaceVolume(v.Site, "db", v.from, v.keep)
		if err := os.Mkdir(marker, 0o755); err != nil {
			t.Fatal(err)
		}
		folder := st.ReplaceVolume(v.Site, "db", v.from, v.keep)
		if err := errors.Join(os.Remove(marker), os.Rename(aside, marker)); err != nil {
			t.Fatal(err)
		}
		refused(t, missing, ErrBadPath)
		refused(t, folder, ErrBadPath)
	})
	t.Run("not in container mode", func(t *testing.T) {
		mode := func(mode string) {
			if err := st.Update(v.Site, func(m *Meta) error { m.Mode = mode; return nil }); err != nil {
				t.Fatal(err)
			}
		}
		mode(ModeWebserver)
		defer mode(ModeContainer)
		refused(t, st.ReplaceVolume(v.Site, "db", v.from, v.keep), ErrNotContainerSite)
		// Not even what an empty folder would have it do.
		if err := st.ReserveVolume(v.Site, "new"); !errors.Is(err, ErrNotContainerSite) || stands(t, filepath.Join(v.FilesDir(), "new")) != "nothing" {
			t.Errorf("ReserveVolume = %v", err)
		}
		if err := st.TakeVolume(v.Site, "db", v.keep); !errors.Is(err, ErrNotContainerSite) {
			t.Errorf("TakeVolume = %v", err)
		}
		v.holds(t, "refused", oldTree, replicaTree, "nothing")
	})
	t.Run("a site that is gone", func(t *testing.T) {
		gone := newVolumeSite(t, st)
		if err := st.Delete(gone.Site); err != nil {
			t.Fatal(err)
		}
		if err := st.ReplaceVolume(gone.Site, "db", gone.from, gone.keep); !errors.Is(err, ErrNotFound) {
			t.Errorf("ReplaceVolume = %v, want ErrNotFound", err)
		}
		if got := stands(t, gone.disk(gone.from)); got != replicaTree {
			t.Errorf("the source is %q", got)
		}
		if got := stands(t, gone.Dir()); got != "nothing" {
			t.Errorf("the site is back: %q", got)
		}
	})
	// Links last: Windows may not let the test make one.
	link := func(t *testing.T, to, at string) {
		t.Helper()
		if err := os.Symlink(to, at); err != nil {
			t.Skipf("cannot make links here: %v", err)
		}
	}
	t.Run("a link as the source", func(t *testing.T) {
		link(t, replica, v.disk(v.beside("d-link")))
		refused(t, st.ReplaceVolume(v.Site, "db", v.beside("d-link"), v.keep), ErrBadPath)
	})
	t.Run("a link for the database's file", func(t *testing.T) {
		from := v.disk(v.beside("d-1"))
		if err := os.Mkdir(from, 0o755); err != nil {
			t.Fatal(err)
		}
		link(t, "../"+replica+"/mysql.ibd", filepath.Join(from, "mysql.ibd"))
		refused(t, st.ReplaceVolume(v.Site, "db", v.beside("d-1"), v.keep), ErrBadPath)
	})
	t.Run("a link on the way", func(t *testing.T) {
		l := newVolumeSite(t, st)
		link(t, filepath.Join("..", v.ViewID, "db"), filepath.Join(st.root, "cluster/node/replicas", l.ViewID, "app"))
		p := path.Join("cluster/node/replicas", l.ViewID, "app")
		if err := st.ReplaceVolume(l.Site, "app", p+"/"+replica, p+"/"+keptCopy); !errors.Is(err, ErrBadPath) {
			t.Errorf("%v, want ErrBadPath", err)
		}
		empty := v.beside("d-empty")
		before["an empty file"].put(t, v.disk(empty))
		if err := st.ReplaceVolume(l.Site, "app", p+"/d-empty", p+"/"+keptCopy); !errors.Is(err, ErrBadPath) || stands(t, v.disk(empty)) != "an empty file" {
			t.Errorf("an empty file: %v, want ErrBadPath, and there is %q", err, stands(t, v.disk(empty)))
		}
		app := filepath.Join(l.FilesDir(), "app")
		put(t, app, oldFiles)
		if err := TakeVolumeAt(st.root, l.ViewID, "app", p+"/"+keptCopy); !errors.Is(err, ErrBadPath) || stands(t, app) != oldTree {
			t.Errorf("TakeVolumeAt = %v, want ErrBadPath, and the folder is %q", err, stands(t, app))
		}
		v.holds(t, "through a link", oldTree, replicaTree, "nothing")
	})
	t.Run("a link at the site is kept", func(t *testing.T) {
		l := newVolumeSite(t, st)
		link(t, v.at, l.at)
		if err := st.ReplaceVolume(l.Site, "db", l.from, l.keep); err != nil {
			t.Fatal(err)
		}
		if to, err := os.Readlink(l.disk(l.keep)); err != nil || to != v.at {
			t.Errorf("the kept link leads to %q, %v", to, err)
		}
		v.holds(t, "what the link leads to", oldTree, replicaTree, "nothing")
	})
}

var errCut = errors.New("the power went")

// steps runs fn and answers what it did on the disk, one step after the
// other, with the paths of v shortened. After cut steps, -1 for never, fn ends
// where it is, as in a crash. Such an fn must hold no lock.
func (v volumeSite) steps(cut int, fn func() error) (did []string, err error) {
	short := strings.NewReplacer(path.Dir(v.from), "replicas", "sites/"+v.ViewID, "site")
	afterVolumeStep = func(what string) error {
		did = append(did, short.Replace(what))
		if len(did) == cut {
			panic(errCut)
		}
		return nil
	}
	defer func() {
		afterVolumeStep = nil
		if r := recover(); r == errCut {
			err = errCut
		} else if r != nil {
			panic(r)
		}
	}()
	err = fn()
	return did, err
}

// Whatever a crash leaves, the source is in one piece, in one of two places,
// and so is what was there before. While anything is still where the source
// was, the next call does the rest.
//
// And the place is never free, or an older version, started now, would run the
// project on an empty database. Where the two cannot change places in one step,
// it is for the moment between two.
func TestReplaceVolumeAfterACrashBetweenRenames(t *testing.T) {
	bothWays(t, func(t *testing.T, swaps bool) {
		st := newTestStore(t)
		for name, c := range before {
			t.Run(name, func(t *testing.T) {
				site := newVolumeSite(t, st)
				for _, next := range []string{keptCopy, "kept-20261224-00000000"} {
					for cut := 1; ; cut++ {
						v := site.fresh(t)
						c.put(t, v.at)
						was := stands(t, v.at)
						did, err := v.steps(cut, func() error { return replaceVolume(st.root, v.ViewID, "db", v.from, v.keep) })
						if err == nil {
							if cut < 5 {
								t.Errorf("it took only %d steps: %q", cut-1, did)
							}
							break
						}
						if !errors.Is(err, errCut) {
							t.Fatal(err)
						}
						after := "after " + strings.Join(did, ", ")
						at, from, kept := stands(t, v.at), stands(t, v.disk(v.from)), stands(t, v.disk(v.keep))
						switch {
						case at == replicaTree && (from == "an empty file" || from == "nothing") && kept == c.keeps:
						case from != replicaTree:
							t.Fatalf("%s: the source is %q", after, from)
						case at == was && (kept == "nothing" || kept == "an empty file"):
						case (at == "an empty file" || at == "nothing") && kept == c.keeps:
						default:
							t.Errorf("%s: the folder is %q and the kept one %q, and before it was %q", after, at, kept, was)
						}
						held := was != "nothing" && was != "an empty folder" || slices.Contains(did, "create site/files/db")
						if last := did[len(did)-1]; !swaps && (last == "remove site/files/db" || last == "rename site/files/db to replicas/"+keptCopy) {
							held = false
						}
						if held && at == "nothing" {
							t.Errorf("%s: nothing holds the place", after)
						}

						// The next start may name another place to keep it in.
						first := v.keep
						v.keep = v.beside(next)
						err = st.ReplaceVolume(v.Site, "db", v.from, v.keep)
						if from == "nothing" && !errors.Is(err, fs.ErrNotExist) || from != "nothing" && err != nil {
							t.Fatalf("%s, once more: %v", after, err)
						}
						if first != v.keep {
							// One of the two has it, and the other nothing in it.
							a, b := stands(t, v.disk(first)), stands(t, v.disk(v.keep))
							if a == c.keeps {
								a, b = b, a
								v.keep = first
							}
							if a != "nothing" && a != "an empty file" {
								t.Errorf("%s, and once more: kept are %q and %q", after, a, b)
							}
						}
						v.holds(t, after+", and once more", replicaTree, "nothing", c.keeps)
					}
				}
			})
		}
	})
}

// An error leaves the place reserved as well, wherever it comes: here
// something goes away after one of the steps.
func TestAVolumeStaysReservedAfterAnError(t *testing.T) {
	bothWays(t, func(t *testing.T, _ bool) {
		st := newTestStore(t)
		for name, c := range before {
			t.Run(name+", and the source goes away", func(t *testing.T) {
				site := newVolumeSite(t, st)
				for at := 1; ; at++ {
					v := site.fresh(t)
					c.put(t, v.at)
					from, away := v.disk(v.from), v.disk(v.beside("d-away"))
					did, err := v.disturbed(at, func() error { return os.Rename(from, away) }, func() bool { return stands(t, from) == replicaTree })
					if did == "" {
						if err != nil || at < 4 {
							t.Errorf("disturbed after %d steps: %v", at, err)
						}
						break
					}
					// It was there, so nobody may take it for one in use.
					if err == nil || errors.Is(err, fs.ErrNotExist) {
						t.Errorf("without the source after %s: %v", did, err)
					}
					v.holds(t, "without the source after "+did, "an empty file", "nothing", c.keeps)
					if err := os.Rename(away, from); err != nil {
						t.Fatal(err)
					}
					if err := st.ReplaceVolume(v.Site, "db", v.from, v.keep); err != nil {
						t.Fatal(err)
					}
					v.holds(t, "once more", replicaTree, "nothing", c.keeps)
				}
			})
			// So does what is at the place: the empty file, or what stood there.
			for gone, kept := range map[string]string{"an empty file": c.keeps, c.keeps: "nothing"} {
				if gone == "nothing" {
					continue
				}
				t.Run(name+", and "+gone+" goes away", func(t *testing.T) {
					seen := false
					site := newVolumeSite(t, st)
					for at := 1; at < 20; at++ {
						v := site.fresh(t)
						c.put(t, v.at)
						did, err := v.disturbed(at, func() error { return os.RemoveAll(v.at) }, func() bool { return stands(t, v.at) == gone })
						if did == "" { // too late
							v.holds(t, "undisturbed", replicaTree, "nothing", c.keeps)
							continue
						}
						seen = true
						if errors.Is(err, fs.ErrNotExist) {
							t.Errorf("without it after %s: %v", did, err)
						}
						if err == nil { // early enough to reserve the place
							v.holds(t, "without it after "+did, replicaTree, "nothing", kept)
						} else {
							v.holds(t, "without it after "+did, "an empty file", replicaTree, kept)
						}
					}
					if !seen {
						t.Error("it never went away")
					}
				})
			}
		}
	})
}

// disturbed is ReplaceVolume with change after its step at, if may says yes
// there; did is that step, or "".
func (v volumeSite) disturbed(at int, change func() error, may func() bool) (did string, err error) {
	n := 0
	afterVolumeStep = func(what string) error {
		if n++; n != at || !may() {
			return nil
		}
		did = what
		return change()
	}
	defer func() { afterVolumeStep = nil }()
	err = v.ReplaceVolume(v.Site, "db", v.from, v.keep)
	return did, err
}

// What somebody puts in the empty file's place meanwhile, by FTP say, is not
// lost, and the next call keeps it like all that stands there.
func TestReplaceVolumeLosesNothingThatComesMeanwhile(t *testing.T) {
	bothWays(t, func(t *testing.T, _ bool) {
		st := newTestStore(t)
		for name, c := range before {
			t.Run(name, func(t *testing.T) {
				v := newVolumeSite(t, st)
				c.put(t, v.at)
				came := false
				afterVolumeStep = func(string) error {
					if came || stands(t, v.at) != "an empty file" {
						return nil
					}
					came = true
					return os.WriteFile(v.at, []byte("x"), 0o644)
				}
				err := st.ReplaceVolume(v.Site, "db", v.from, v.keep)
				afterVolumeStep = nil
				if name == "an empty file" { // before anybody looked at it
					if err != nil {
						t.Fatal(err)
					}
					v.holds(t, "replaced", replicaTree, "nothing", "a file")
					return
				}
				if !errors.Is(err, fs.ErrExist) {
					t.Errorf("%v, want fs.ErrExist", err)
				}
				v.holds(t, "refused", "a file", replicaTree, c.keeps)
				v.keep = v.beside("kept-20261224-00000000")
				if err := st.ReplaceVolume(v.Site, "db", v.from, v.keep); err != nil {
					t.Fatal(err)
				}
				v.holds(t, "once more", replicaTree, "nothing", "a file")
			})
		}
	})
}

// The empty file that came to the source's place for the folder is all a call
// has to remove there, and it says whether the database is in place.
func TestReplaceVolumeEndsWhatACrashLeft(t *testing.T) {
	st := newTestStore(t)
	for name, c := range before {
		t.Run(name, func(t *testing.T) {
			v := newVolumeSite(t, st)
			c.put(t, v.at)
			was := stands(t, v.at)
			if err := os.RemoveAll(v.disk(v.from)); err != nil {
				t.Fatal(err)
			}
			before["an empty file"].put(t, v.disk(v.from))
			var want error
			if name != "a database" {
				want = fs.ErrNotExist
			}
			if err := st.ReplaceVolume(v.Site, "db", v.from, v.keep); !errors.Is(err, want) {
				t.Errorf("%v, want %v", err, want)
			}
			v.holds(t, "ended", was, "nothing", "nothing")
		})
	}
}

// Only the empty file goes: what somebody put in its place in the last moment
// stays.
func TestVolumesRemoveOnlyTheEmptyFile(t *testing.T) {
	for name, c := range before {
		dir := t.TempDir()
		c.put(t, filepath.Join(dir, "db"))
		was := stands(t, filepath.Join(dir, "db"))
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		err = (&volume{root: root}).removeEmpty("db")
		if now := stands(t, filepath.Join(dir, "db")); name == "an empty file" {
			if err != nil || now != "nothing" {
				t.Errorf("%s: %v, and there is %q", name, err, now)
			}
		} else if err == nil || now != was {
			t.Errorf("%s: %v, and there is %q", name, err, now)
		}
	}
}

// What a rename did is on the disk, at its new place first, before the next
// step, and before the caller hears of it. So is what an earlier call did
// that ended before it could flush it.
func TestVolumesAreFlushedStepByStep(t *testing.T) {
	bothWays(t, testVolumesAreFlushedStepByStep)
}

func testVolumesAreFlushedStepByStep(t *testing.T, swaps bool) {
	const (
		flushed  = "sync site/files, sync replicas"
		again    = flushed + ", sync site/files, "
		reserved = "create site/files/db, sync site/files"
		kept     = "replicas/" + keptCopy
	)
	placed := "swap replicas/" + replica + " and site/files/db, sync site/files, sync replicas, remove replicas/" + replica + ", sync replicas"
	aside := "create " + kept + ", sync replicas, swap site/files/db and " + kept + ", sync replicas, sync site/files, "
	if !swaps {
		placed = "remove site/files/db, rename replicas/" + replica + " to site/files/db, sync site/files, sync replicas"
		aside = "create " + kept + ", sync replicas, remove " + kept + ", rename site/files/db to " + kept + ", create site/files/db, sync replicas, sync site/files, "
	}
	st := newTestStore(t)
	for name, want := range map[string]string{
		"nothing":         flushed + ", " + reserved + ", " + placed,
		"an empty folder": flushed + ", remove site/files/db, " + reserved + ", " + placed,
		"an empty file":   again + placed,
		"a database":      again + aside + placed,
	} {
		v := newVolumeSite(t, st)
		before[name].put(t, v.at)
		replace := func() error { return st.ReplaceVolume(v.Site, "db", v.from, v.keep) }
		did, err := v.steps(-1, replace)
		if got := strings.Join(did, ", "); err != nil || got != want {
			t.Errorf("ReplaceVolume over %s: %v\n got %s\nwant %s", name, err, got, want)
		}
		if did, err := v.steps(-1, replace); !errors.Is(err, fs.ErrNotExist) || strings.Join(did, ", ") != flushed {
			t.Errorf("ReplaceVolume once it is done: %v, %q", err, did)
		}
	}

	for name, want := range map[string]string{
		"nothing":         reserved,
		"an empty folder": "remove site/files/db, " + reserved,
		"an empty file":   "sync site/files",
		"a database":      "sync site/files",
	} {
		v := newVolumeSite(t, st)
		before[name].put(t, v.at)
		did, err := v.steps(-1, func() error { return st.ReserveVolume(v.Site, "db") })
		if got := strings.Join(did, ", "); err != nil || got != want {
			t.Errorf("ReserveVolume over %s: %v\n got %s\nwant %s", name, err, got, want)
		}
	}

	v := newVolumeSite(t, st)
	if err := os.Remove(v.FilesDir()); err != nil {
		t.Fatal(err)
	}
	did, err := v.steps(-1, func() error { return st.ReserveVolume(v.Site, "db") })
	if got, want := strings.Join(did, ", "), "make site/files, sync site, "+reserved; err != nil || got != want {
		t.Errorf("ReserveVolume without files: %v\n got %s\nwant %s", err, got, want)
	}

	for range 2 {
		did, err := v.steps(-1, func() error { return ReleaseVolumeAt(st.root, v.ViewID, "db") })
		want := "sync site/files"
		if len(did) == 2 {
			want = "remove site/files/db, " + want
		}
		if got := strings.Join(did, ", "); err != nil || got != want {
			t.Errorf("ReleaseVolumeAt: %v\n got %s\nwant %s", err, got, want)
		}
	}

	put(t, v.at, oldFiles)
	did, err = v.steps(-1, func() error { return TakeVolumeAt(st.root, v.ViewID, "db", v.keep) })
	if got, want := strings.Join(did, ", "), "rename site/files/db to replicas/"+keptCopy+", sync replicas, sync site/files"; err != nil || got != want {
		t.Errorf("TakeVolumeAt: %v\n got %s\nwant %s", err, got, want)
	}
}

// This node's own copy of a database is put in place whatever the owner's
// project is: until then its data would be in no backup.
func TestReplaceVolumeOfALockedSite(t *testing.T) {
	st := newTestStore(t)
	past := time.Now().Add(-time.Hour)
	for name, set := range map[string]func(m *Meta){
		"locked":       func(m *Meta) { m.Locked = &SiteLock{At: past, By: "operator", Reason: "abuse"} },
		"expired":      func(m *Meta) { m.ExpiresAt = &past },
		"switched off": func(m *Meta) { m.Container = &ContainerMeta{Status: ContainerStopped} },
	} {
		t.Run(name, func(t *testing.T) {
			v := newVolumeSite(t, st)
			if err := st.UpdateObserved(v.Site, func(m *Meta) error { set(m); return nil }); err != nil {
				t.Fatal(err)
			}
			if err := st.ReserveVolume(v.Site, "db"); err != nil || stands(t, v.at) != "an empty file" {
				t.Errorf("ReserveVolume = %v, and the folder is %q", err, stands(t, v.at))
			}
			if err := st.ReplaceVolume(v.Site, "db", v.from, v.keep); err != nil {
				t.Errorf("ReplaceVolume = %v", err)
			}
			v.holds(t, "replaced", replicaTree, "nothing", "nothing")
		})
	}
}

// Whoever works on the site's files, a replication's copy of them say, does
// not see them change meanwhile.
func TestVolumesWaitForTheSiteLock(t *testing.T) {
	st := newTestStore(t)
	for name, fn := range map[string]func(v volumeSite) error{
		"ReplaceVolume": func(v volumeSite) error { return st.ReplaceVolume(v.Site, "db", v.from, v.keep) },
		"ReserveVolume": func(v volumeSite) error { return st.ReserveVolume(v.Site, "db") },
		"TakeVolume":    func(v volumeSite) error { return st.TakeVolume(v.Site, "db", v.keep) },
		// It would see a folder in the middle of its way.
		"CheckVolumeCopy": func(v volumeSite) error { return st.CheckVolumeCopy(v.Site, "db", v.from) },
	} {
		v := newVolumeSite(t, st)
		put(t, v.at, oldFiles)
		l := st.lockSiteQuiet(v.ViewID)
		l.Lock()
		done := make(chan error, 1)
		go func() { done <- fn(v) }()
		select {
		case err := <-done:
			t.Errorf("%s did not wait: %v", name, err)
			l.Unlock()
			continue
		case <-time.After(50 * time.Millisecond):
		}
		l.Unlock()
		if err := <-done; err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestReserveVolume(t *testing.T) {
	st, r := observed(t)
	for name, c := range before {
		t.Run(name, func(t *testing.T) {
			v := newVolumeSite(t, st)
			c.put(t, v.at)
			want := "an empty file"
			if name != "nothing" && c.keeps != "nothing" {
				want = c.keeps
			}
			r.take()
			for _, time := range []string{"once", "twice"} {
				if err := st.ReserveVolume(v.Site, "db"); err != nil {
					t.Fatalf("%s: %v", time, err)
				}
				v.holds(t, time, want, replicaTree, "nothing")
			}
			// The others need not fetch it: the site is held back meanwhile.
			sameSet(t, "ReserveVolume", r.take(), nil)
		})
	}
	t.Run("a link stays", func(t *testing.T) {
		v := newVolumeSite(t, st)
		if err := os.Symlink("elsewhere", v.at); err != nil {
			t.Skipf("cannot make links here: %v", err)
		}
		if err := st.ReserveVolume(v.Site, "db"); err != nil {
			t.Fatal(err)
		}
		if to, err := os.Readlink(v.at); err != nil || to != "elsewhere" {
			t.Errorf("the link leads to %q, %v", to, err)
		}
	})
	v := newVolumeSite(t, st)
	for _, name := range []string{"", "a/b", "..", ".db"} {
		if err := st.ReserveVolume(v.Site, name); !errors.Is(err, ErrBadPath) {
			t.Errorf("ReserveVolume(%q) = %v, want ErrBadPath", name, err)
		}
	}
	// An end after each of its steps, and then the next call.
	for cut := 1; ; cut++ {
		v := newVolumeSite(t, st)
		before["an empty folder"].put(t, v.at)
		did, err := v.steps(cut, func() error {
			_, err := reserveVolume(st.root, v.ViewID, "db")
			return err
		})
		if err == nil {
			break
		}
		if err := st.ReserveVolume(v.Site, "db"); err != nil {
			t.Fatal(err)
		}
		v.holds(t, "after "+strings.Join(did, ", ")+", and once more", "an empty file", replicaTree, "nothing")
	}
}

func TestNoProjectStartsOnAReservedVolume(t *testing.T) {
	st := newTestStore(t)
	v := newVolumeSite(t, st)
	if err := st.ReserveVolume(v.Site, "db"); err != nil {
		t.Fatal(err)
	}
	if rel, err := st.PrepareVolume(v.Site, "db"); !errors.Is(err, ErrBadPath) {
		t.Errorf("PrepareVolume = %q, %v, want ErrBadPath", rel, err)
	} else if !strings.Contains(err.Error(), `"db" is not a folder`) || !strings.Contains(err.Error(), "delete the file") {
		t.Errorf("it says %v", err)
	}
	v.holds(t, "prepared", "an empty file", replicaTree, "nothing")
}

func TestReleaseVolumeRemovesOnlyTheEmptyFile(t *testing.T) {
	st := newTestStore(t)
	for name, c := range before {
		t.Run(name, func(t *testing.T) {
			v := newVolumeSite(t, st)
			c.put(t, v.at)
			want := stands(t, v.at)
			if name == "an empty file" {
				want = "nothing"
			}
			// Whatever the site is by now: it may have left container mode, and
			// its record may be the one that cannot be read.
			if err := os.WriteFile(filepath.Join(v.Dir(), "meta.json"), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := ReleaseVolumeAt(st.root, v.ViewID, "db"); err != nil {
					t.Fatal(err)
				}
				v.holds(t, "released", want, replicaTree, "nothing")
			}
		})
	}
	v := newVolumeSite(t, st)
	if err := os.Symlink("index.html", v.at); err == nil {
		if err := ReleaseVolumeAt(st.root, v.ViewID, "db"); err != nil {
			t.Error(err)
		}
		if _, err := os.Readlink(v.at); err != nil {
			t.Errorf("the link is gone: %v", err)
		}
	}
	if err := os.RemoveAll(v.Dir()); err != nil {
		t.Fatal(err)
	}
	if err := ReleaseVolumeAt(st.root, v.ViewID, "db"); err != nil {
		t.Errorf("of a site that is gone: %v", err)
	}
	for _, c := range [][2]string{{"../" + v.ViewID, "db"}, {"", "db"}, {v.ViewID, "../db"}, {v.ViewID, ""}} {
		if err := ReleaseVolumeAt(st.root, c[0], c[1]); !errors.Is(err, ErrBadPath) {
			t.Errorf("ReleaseVolumeAt(%q, %q) = %v, want ErrBadPath", c[0], c[1], err)
		}
	}
}

func TestTakeVolumeAt(t *testing.T) {
	st, r := observed(t)
	take := map[string]func(v volumeSite) error{
		"before the node serves": func(v volumeSite) error { return TakeVolumeAt(st.root, v.ViewID, "db", v.keep) },
		"by the store":           func(v volumeSite) error { return st.TakeVolume(v.Site, "db", v.keep) },
	}
	for name, fn := range take {
		t.Run(name, func(t *testing.T) {
			v := newVolumeSite(t, st)
			put(t, v.at, oldFiles)
			r.take()
			if err := fn(v); err != nil {
				t.Fatal(err)
			}
			v.holds(t, "taken", "nothing", replicaTree, oldTree)
			var marked []string
			if name == "by the store" {
				marked = want(SiteUnit(v.ViewID))
			}
			sameSet(t, name, r.take(), marked)
			if err := fn(v); !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, fs.ErrExist) {
				t.Errorf("once more: %v", err)
			}
			v.holds(t, "taken twice", "nothing", replicaTree, oldTree)
		})
		t.Run(name+", without a database", func(t *testing.T) {
			for left, c := range before {
				if left == "a database" {
					continue
				}
				v := newVolumeSite(t, st)
				c.put(t, v.at)
				was := stands(t, v.at)
				want := ErrBadPath
				if left == "nothing" {
					want = fs.ErrNotExist
				}
				if err := fn(v); !errors.Is(err, want) {
					t.Errorf("%s: %v, want %v", left, err, want)
				}
				v.holds(t, left, was, replicaTree, "nothing")
			}
		})
		t.Run(name+", of a locked site", func(t *testing.T) {
			v := newVolumeSite(t, st)
			put(t, v.at, oldFiles)
			if _, err := st.SetLock(v.Site, &SiteLock{At: time.Now(), By: "operator", Reason: "abuse"}); err != nil {
				t.Fatal(err)
			}
			if err := fn(v); !errors.Is(err, ErrLocked) {
				t.Errorf("%v, want ErrLocked", err)
			}
			v.holds(t, "locked", oldTree, replicaTree, "nothing")
		})
	}
	// Cut after each step the database is in one of the two places.
	for cut := 1; ; cut++ {
		v := newVolumeSite(t, st)
		put(t, v.at, oldFiles)
		did, err := v.steps(cut, func() error { return TakeVolumeAt(st.root, v.ViewID, "db", v.keep) })
		if err == nil {
			break
		}
		if at, kept := stands(t, v.at), stands(t, v.disk(v.keep)); at+kept != oldTree+"nothing" && at+kept != "nothing"+oldTree {
			t.Errorf("after %s: the folder is %q, the taken one %q", strings.Join(did, ", "), at, kept)
		}
	}
	// Not a node any more: nothing makes the folder it would go to.
	v := newVolumeSite(t, st)
	put(t, v.at, oldFiles)
	if err := os.RemoveAll(filepath.Join(st.root, "cluster")); err != nil {
		t.Fatal(err)
	}
	if err := TakeVolumeAt(st.root, v.ViewID, "db", v.keep); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("without a node: %v", err)
	}
	v.holds(t, "without a node", oldTree, "nothing", "nothing")
	if got := stands(t, filepath.Join(st.root, "cluster")); got != "nothing" {
		t.Errorf("cluster/ is back: %s", got)
	}
}

func TestTakeVolumeRefusesAnExistingTarget(t *testing.T) {
	st := newTestStore(t)
	v := newVolumeSite(t, st)
	put(t, v.at, oldFiles)
	for name, c := range map[string]struct {
		to   string
		want error
	}{
		"a copy":              {v.from, fs.ErrExist},
		"a file":              {v.beside("d-file"), fs.ErrExist},
		"an empty folder":     {v.beside("d-empty"), fs.ErrExist},
		"another site's":      {newVolumeSite(t, st).keep, ErrBadPath},
		"the replicas' own":   {path.Dir(v.from), ErrBadPath},
		"the site's files":    {"sites/" + v.ViewID + "/files/kept", ErrBadPath},
		"a way up":            {path.Dir(v.from) + "/../" + keptCopy, ErrBadPath},
		"nowhere in the data": {"", ErrBadPath},
	} {
		if there, ok := before[name]; ok {
			there.put(t, v.disk(c.to))
		}
		for how, err := range map[string]error{
			"TakeVolumeAt": TakeVolumeAt(st.root, v.ViewID, "db", c.to), "TakeVolume": st.TakeVolume(v.Site, "db", c.to),
		} {
			if !errors.Is(err, c.want) {
				t.Errorf("%s to %s = %v, want %v", how, name, err, c.want)
			}
		}
		v.holds(t, name, oldTree, replicaTree, "nothing")
	}
	for _, c := range [][2]string{{"../" + v.ViewID, "db"}, {v.ViewID, "../db"}, {v.ViewID, ".db"}} {
		if err := TakeVolumeAt(st.root, c[0], c[1], v.keep); !errors.Is(err, ErrBadPath) {
			t.Errorf("TakeVolumeAt(%q, %q) = %v, want ErrBadPath", c[0], c[1], err)
		}
	}
}

// Sites from before these fields were kept have none, and a site that needs
// none is written as before: an older version reads and writes the same.
func TestOldMetaWithoutCheckpoint(t *testing.T) {
	const old = `{"enabled":true,"status":"running","services":[{"name":"db","image":"mysql-8.4","volumes":["db"]}]}`
	var m ContainerMeta
	if err := json.Unmarshal([]byte(old), &m); err != nil {
		t.Fatal(err)
	}
	if m.Services[0].Checkpoint != "" || m.Notes != nil {
		t.Errorf("read as %+v", m)
	}
	if b, err := json.Marshal(m); err != nil || string(b) != old {
		t.Errorf("written as %s, %v", b, err)
	}

	m.Services[0].Checkpoint, m.Notes = "sha256:ab", []string{"events-off"}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var back ContainerMeta
	if err := json.Unmarshal(b, &back); err != nil || back.Services[0].Checkpoint != "sha256:ab" || !slices.Equal(back.Notes, m.Notes) {
		t.Errorf("%s is read as %+v, %v", b, back, err)
	}
}
