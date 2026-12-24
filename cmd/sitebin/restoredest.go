package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/termtext"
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
	Chmod(name string, mode fs.FileMode) error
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
func (d pathDest) Chmod(name string, mode fs.FileMode) error {
	return os.Chmod(d.at(name), mode)
}

// openFolder makes the folder name below dst with the permissions perm, and
// open to its owner whatever perm says and whatever was there: a restore that
// is not run as root could write nothing into it else.
func openFolder(dst restoreDest, name string, perm fs.FileMode) error {
	perm |= 0o700
	if err := dst.MkdirAll(name, perm); err != nil {
		return err
	}
	fi, err := dst.Lstat(name)
	if err != nil || !fi.IsDir() || fi.Mode().Perm()&0o700 == 0o700 {
		return err
	}
	return dst.Chmod(name, perm)
}

// givePerm gives the entry name below dst the permissions perm, whatever the
// process's umask took of them and whatever was there.
func givePerm(dst restoreDest, name string, perm fs.FileMode) error {
	fi, err := dst.Lstat(name)
	if err != nil || fi.Mode().Perm() == perm {
		return err
	}
	return dst.Chmod(name, perm)
}

// errFolderInPlace is why a file is not restored where a folder is that holds
// something: what the archive does not have is not the restore's to remove.
var errFolderInPlace = errors.New("a folder that is not empty is in its place")

// removeInPlace removes what stands at name below dst, seen as fi.
func removeInPlace(dst restoreDest, name string, fi fs.FileInfo) error {
	err := dst.Remove(name)
	if err != nil && fi.IsDir() {
		return errFolderInPlace
	}
	return err
}

// createFile makes the file name below dst. What stands in its place and
// cannot be written into makes room (replaced): a link restored earlier under
// this name is never written through, an open would wait for a pipe or a socket
// a container left there, and an empty folder is no loss. So does a file its
// owner may not write to, as every object of a Git repository is, and one that
// has another name too: what is under that one is not this entry's to change.
func createFile(dst restoreDest, name string, perm fs.FileMode) (f *os.File, replaced bool, err error) {
	if fi, err := dst.Lstat(name); err == nil {
		if _, names := identity(fi); !fi.Mode().IsRegular() || names > 1 {
			if err := removeInPlace(dst, name, fi); err != nil {
				return nil, false, err
			}
			replaced = !fi.Mode().IsRegular()
		}
	}
	create := func() (*os.File, error) { return dst.OpenFile(name, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, perm) }
	f, err = create()
	if errors.Is(err, fs.ErrPermission) {
		if fi, lerr := dst.Lstat(name); lerr == nil && fi.Mode().IsRegular() && dst.Remove(name) == nil {
			f, err = create()
		}
	}
	return f, replaced, err
}

// fillFile writes what r holds into the new file f, gives it the permissions
// perm and closes it. keptPerm says that it has others: not every file system
// takes them. buf is as in copyWithHoles.
func fillFile(f *os.File, r io.Reader, perm fs.FileMode, buf []byte) (keptPerm bool, err error) {
	src := &entrySource{r: r}
	err = copyWithHoles(f, src, buf)
	if fi, serr := f.Stat(); serr == nil && fi.Mode().Perm() != perm {
		keptPerm = f.Chmod(perm) != nil
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if src.err != nil {
		err = archiveError{src.err}
	}
	return keptPerm, err
}

// zeros is what copyWithHoles compares with, a buffer at a time.
var zeros [64 << 10]byte

// copyWithHoles writes what r holds into the new file f, through buf, which is
// as long as zeros. Zeros become a hole where the file system has holes: an
// app's file can be one for the most part, and restored it is to take no more
// room than it did.
func copyWithHoles(f *os.File, r io.Reader, buf []byte) error {
	size, hole := int64(0), false
	for {
		n, err := io.ReadFull(r, buf)
		if n > 0 {
			if hole = bytes.Equal(buf[:n], zeros[:n]); hole {
				_, werr := f.Seek(int64(n), io.SeekCurrent)
				err = errors.Join(err, werr)
			} else if _, werr := f.Write(buf[:n]); werr != nil {
				return werr
			}
			size += int64(n)
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			break
		}
		if err != nil {
			return err
		}
	}
	if hole {
		return f.Truncate(size)
	}
	return nil
}

// archiveError is an error of the archive a restore reads.
type archiveError struct{ err error }

func (e archiveError) Error() string { return e.err.Error() }
func (e archiveError) Unwrap() error { return e.err }

// endsRestore reports whether err is no matter of the entry it was met at: the
// archive cannot be read, or the disk takes nothing more.
func endsRestore(err error) bool {
	for _, e := range []error{syscall.ENOSPC, syscall.EDQUOT, syscall.EROFS, syscall.EIO, syscall.EMFILE, syscall.ENFILE} {
		if errors.Is(err, e) {
			return true
		}
	}
	return errors.As(err, new(archiveError))
}

// giveTree gives everything in the folder root to owner, uid and gid, the
// folders a restore made on the way included, and root itself; links
// themselves, never what they point at. It goes by the folders themselves, so
// a path can be longer than the system takes in one piece. miss is told, with
// its slash path, of what cannot be given; an error of it ends the way.
func giveTree(root string, owner [2]int, miss func(rel string, err error) error) error {
	r, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer r.Close()
	if err := os.Lchown(root, owner[0], owner[1]); err != nil {
		return err
	}
	return fsx.WalkEntries(r, math.MaxInt, func(e fsx.Entry) error {
		if err := e.Lchown(owner[0], owner[1]); err != nil {
			return miss(e.Path, err)
		}
		return nil
	}, miss)
}

// closedFolders are the folders of sites' content that the archive has with
// less than read, write and search for their owner. They get their
// permissions back when everything is in them.
type closedFolders []closedFolder

type closedFolder struct {
	rel  string // a slash path below the data folder
	perm fs.FileMode
}

func (c *closedFolders) add(rel string, perm fs.FileMode) {
	// What is not in a site's content is Sitebin's, a site's files/ too, and
	// stays open to it.
	if perm&0o700 != 0o700 && inSiteContent(rel) {
		*c = append(*c, closedFolder{rel, perm})
	}
}

// close closes them, what is inside before what it is in. miss is told of one
// that stays open.
func (c closedFolders) close(dests *restoreDests, miss func(rel string, err error)) {
	slices.SortStableFunc(c, func(a, b closedFolder) int { return strings.Compare(b.rel, a.rel) })
	for _, f := range c {
		dst, name, err := dests.to(f.rel, true)
		if err == nil {
			fi, lerr := dst.Lstat(name)
			if lerr != nil || !fi.IsDir() {
				continue // a later entry took its place
			}
			err = dst.Chmod(name, f.perm)
		}
		if err != nil {
			miss(f.rel, err)
		}
	}
}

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

// checkDepth answers store.ErrTooDeep for an entry name of a site's content that
// is deeper than any other way in allows (store.MaxFolderDepth). The File viewer
// keeps a site's files in _raw, which does not count.
func checkDepth(name string, isDir bool) error {
	name = strings.TrimPrefix(name, "_raw/")
	if isDir {
		return store.CheckFolderDepth(name)
	}
	return store.CheckFileDepth(name)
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

	replaced restoreTally // the links, files and special files entries took the place of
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
		if err := openFolder(pathDest(d.root), files, 0o755); err != nil {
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

// makeWay removes what stands where dir, or a folder on the way to it, belongs
// and is no folder, and answers its path. There can be one at most: nothing is
// below it.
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
		case !fi.IsDir():
			if err := d.open.Remove(dir[:i]); err != nil {
				return "", err
			}
			return dir[:i], nil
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
	why   error // the first one's
}

// add counts the entry rel, a slash path below the data folder.
func (t *restoreTally) add(rel string) { t.addWhy(rel, nil) }

// addWhy is add with the error the entry was counted for.
func (t *restoreTally) addWhy(rel string, why error) {
	place := path.Dir(rel)
	if parts := strings.SplitN(rel, "/", 3); len(parts) == 3 && parts[0] == "sites" {
		place = "sites/" + parts[1]
	}
	if t.places == nil {
		t.places = map[string]*tallied{}
	}
	if t.places[place] == nil {
		t.places[place] = &tallied{first: rel, why: why}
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
		p, why := t.places[place], ""
		if p.why != nil {
			why = " (" + termtext.Short(p.why.Error(), 300) + ")"
		}
		fmt.Fprintf(w, "  %s: %d, such as %.200q%s\n", termtext.Line(place), p.n, p.first, why)
	}
}
