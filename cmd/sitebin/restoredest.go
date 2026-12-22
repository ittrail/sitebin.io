package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/store"
)

// restoreDest is what a restore writes an entry through; names are slash
// paths below it. An *os.Root is one.
type restoreDest interface {
	Lstat(name string) (fs.FileInfo, error)
	MkdirAll(name string, perm fs.FileMode) error
	OpenFile(name string, flag int, perm fs.FileMode) (*os.File, error)
	Remove(name string) error
	Symlink(target, name string) error
	Link(source, name string) error
}

// pathDest is the data folder, written by path: a link the operator set up
// in it (sites/ on another volume mounted below, say) is followed.
type pathDest string

func (d pathDest) at(name string) string { return filepath.Join(string(d), filepath.FromSlash(name)) }

func (d pathDest) Lstat(name string) (fs.FileInfo, error) { return os.Lstat(d.at(name)) }
func (d pathDest) MkdirAll(name string, perm fs.FileMode) error {
	return os.MkdirAll(d.at(name), perm)
}
func (d pathDest) OpenFile(name string, flag int, perm fs.FileMode) (*os.File, error) {
	return os.OpenFile(d.at(name), flag, perm)
}
func (d pathDest) Remove(name string) error          { return os.Remove(d.at(name)) }
func (d pathDest) Symlink(target, name string) error { return os.Symlink(target, d.at(name)) }
func (d pathDest) Link(source, name string) error    { return os.Link(d.at(source), d.at(name)) }

// splitSiteContent splits the slash path rel of an entry in a site's content
// into the site's files folder and the name below it. For any other entry
// files is "" and name is rel.
func splitSiteContent(rel string) (files, name string) {
	if !inSiteContent(rel) {
		return "", rel
	}
	parts := strings.SplitN(rel, "/", 4)
	return strings.Join(parts[:3], "/"), parts[3]
}

// depthOK reports whether the entry name of a site's content is within the
// depth every other way in allows (store.MaxFolderDepth). The File viewer
// keeps a site's files in _raw, which does not count.
func depthOK(name string, isDir bool) bool {
	name = strings.TrimPrefix(name, "_raw/")
	if isDir {
		return store.CheckFolderDepth(name) == nil
	}
	return store.CheckFileDepth(name) == nil
}

// restoreDests hands out the destination of each entry. A site's content is
// written through an os.Root of its files folder, as the backup reads it: a
// container can put a link in place of any folder there, also while the
// restore runs, and no entry may follow it into another site or out of the
// content.
type restoreDests struct {
	root  string   // the data folder
	files string   // the site whose content is open; "" for none
	open  *os.Root // its files folder

	// way is a folder makeWay looked at last: it is one, and so is everything
	// on the way to it. An archive has a folder's entries together, so only
	// what is new below way has to be looked at. An entry cuts it back to what
	// it shares with the entry's own folder: no entry can replace a part of
	// way that a later one relies on.
	way    string
	looked int // how many times makeWay looked

	replaced restoreTally // the links and special files entries took the place of
}

// to is the destination of the entry rel and its name there. In a site's
// content, whatever stands in the place of a folder the entry needs is
// removed first (makeWay).
func (d *restoreDests) to(rel string, isDir bool) (restoreDest, string, error) {
	files, name := splitSiteContent(rel)
	if files == "" {
		return pathDest(d.root), name, nil
	}
	if files != d.files {
		d.Close()
		p := filepath.Join(d.root, filepath.FromSlash(files))
		if err := os.MkdirAll(p, 0o755); err != nil {
			return nil, "", err
		}
		r, err := os.OpenRoot(p)
		if err != nil {
			return nil, "", err
		}
		d.files, d.open = files, r
	}
	folder := name
	if !isDir {
		folder = path.Dir(name)
	}
	gone, err := d.makeWay(folder)
	if err != nil {
		d.way = ""
	}
	if gone != "" {
		d.replaced.add(files + "/" + gone)
	}
	return d.open, name, err
}

func (d *restoreDests) Close() {
	if d.open != nil {
		d.open.Close()
	}
	d.files, d.open, d.way = "", nil, ""
}

// makeWay removes the link, pipe, socket or device that stands where dir, or
// a folder on the way to it, belongs, and answers its path. There can be one
// at most: nothing is below it. A regular file there stays, and the restore
// fails on it.
func (d *restoreDests) makeWay(dir string) (gone string, err error) {
	known := sharedFolder(d.way, dir)
	d.way = dir[:known]
	for i := known; i <= len(dir); i++ {
		if i < len(dir) && dir[i] != '/' || i == known && known > 0 {
			continue
		}
		d.looked++
		fi, err := d.open.Lstat(dir[:i])
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return "", nil
		case err != nil:
			return "", err
		case replacedByRestore(fi.Mode()):
			if err := d.open.Remove(dir[:i]); err != nil {
				return "", err
			}
			return dir[:i], nil
		case !fi.IsDir():
			return "", nil
		}
		d.way = dir[:i]
	}
	return "", nil
}

// sharedFolder is the length of the longest path a and b, or folders above
// them, have in common; 0 for none.
func sharedFolder(a, b string) (n int) {
	for i := 0; ; i++ {
		if (i == len(a) || a[i] == '/') && (i == len(b) || b[i] == '/') {
			n = i
		}
		if i == len(a) || i == len(b) || a[i] != b[i] {
			return n
		}
	}
}

// replacedByRestore reports whether an entry takes the place of what is there
// now instead of being written into it: a link, never written through, or
// something an open would wait for.
func replacedByRestore(mode fs.FileMode) bool {
	return mode&fs.ModeSymlink != 0 || fsx.Special(mode)
}

// restoreTally counts entries for the restore's summary, by the site they are
// in, with one of each as an example: a project can have thousands.
type restoreTally struct {
	total  int
	places map[string]*tallied
}

type tallied struct {
	n     int
	first string
}

// add counts the entry rel, a slash path below the data folder.
func (t *restoreTally) add(rel string) {
	place := path.Dir(rel)
	if parts := strings.SplitN(rel, "/", 3); len(parts) == 3 && parts[0] == "sites" {
		place = "sites/" + parts[1]
	}
	if t.places == nil {
		t.places = map[string]*tallied{}
	}
	if t.places[place] == nil {
		t.places[place] = &tallied{first: rel}
	}
	t.places[place].n++
	t.total++
}

// print writes what was done and the sum, and a line for each place. The
// example is quoted and cut: a container chose the name.
func (t *restoreTally) print(w io.Writer, what string) {
	if t.total == 0 {
		return
	}
	fmt.Fprintf(w, "%s: %d\n", what, t.total)
	for _, place := range slices.Sorted(maps.Keys(t.places)) {
		fmt.Fprintf(w, "  %s: %d, such as %.200q\n", place, t.places[place].n, t.places[place].first)
	}
}
