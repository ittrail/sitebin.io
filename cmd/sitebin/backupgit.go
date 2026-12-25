package main

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/ittrail/sitebin.io/internal/gitrepo"
)

// A backup reads a site's repository while pushes and collections go on. Read
// file by file, as everything else is, the archive could hold what never was:
// a branch without its commit, when a push lands between objects/ and refs/;
// commits without their history, when a collection replaces the packs under
// the walk; a branch one push behind, when it packs the refs. Nothing would
// say so before somebody needs the archive.
//
// The backup cannot keep a push out meanwhile. It is a process of its own, and
// the registration every push holds (store.BeginGitWrite) is the server's. Nor
// should it: a push is refused, not queued, while another registration runs,
// and a large repository takes minutes to read.
//
// So a repository is read until it did not change during the reading
// (addRepo). A second reading costs little: a file of the object store never
// changes under its name, so one that is in the archive stays, and only what
// came since is read.
//
// Whatever happens to one repository costs this repository another reading or
// its place in the archive, never the backup: a push renames a branch, and a
// folder is a file from one moment to the next. Only the archive's own errors
// end the backup.

// A repository is given up after repoReads readings, or once the readings
// after the first took repoRepeats together: a customer who pushes without a
// pause must not hold up the backup of everybody. repoTroubles is after how
// many readings in a row it is given up when something in it cannot be read
// although it did not change, and repoPause how long the backup waits after
// the n-th reading.
const (
	repoReads    = 20
	repoTroubles = 3
)

var (
	repoRepeats = 30 * time.Second
	repoPause   = func(n int) time.Duration { return min(time.Duration(n)*100*time.Millisecond, time.Second) }
)

// heldInMemory is the largest file that is read into memory before it goes
// into the archive: refs, by the thousand. A larger one is read from the open
// file.
const heldInMemory = 256 << 10

// isRepoDir reports whether rel is a site's repository, sites/<id>/git.
func isRepoDir(rel string) bool {
	parts := strings.Split(rel, "/")
	return len(parts) == 3 && parts[0] == "sites" && parts[2] == "git"
}

// repoEntry is one path of a repository's listing.
type repoEntry struct {
	name string // slash path below the data root
	info fs.FileInfo
}

// same reports whether e and f are the same path with the same content. A
// folder's time says nothing: git's scratch files change it.
func (e repoEntry) same(f repoEntry) bool {
	return e.name == f.name && e.info.Mode() == f.info.Mode() && (e.info.IsDir() || unchanged(e.info, f.info))
}

// unchanged reports whether two looks at a path saw the same file with the
// same content.
func unchanged(a, b fs.FileInfo) bool {
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// isObject reports whether name, below the repository rel, is a file git
// names after its content: a loose object or part of a pack. Another file is
// never under that name, only another copy of the same.
func isObject(rel, name string) bool {
	segs := strings.Split(strings.TrimPrefix(name, rel+"/"), "/")
	if len(segs) != 3 || segs[0] != "objects" {
		return false
	}
	if segs[1] == "pack" {
		switch path.Ext(segs[2]) {
		case ".pack", ".idx", ".rev":
			return strings.HasPrefix(segs[2], "pack-")
		}
		return false
	}
	return len(segs[1]) == 2
}

// heldFile is a file of a repository read before it is known whether the
// repository stood still: its content, or the open file.
type heldFile struct {
	repoEntry
	data []byte
	f    *os.File
	link string // the target of a link
}

// repoReader reads one repository into the archive. An error that one of its
// methods returns is the archive's and ends the backup. What happens to the
// repository goes into the fields.
type repoReader struct {
	a       *archiver
	r       *os.Root
	rel     string
	written map[string]bool // folders and objects already in the archive

	// Of the current reading:
	held    []heldFile
	changed bool  // git was at work
	trouble error // something could not be read, although nobody changed it

	// cut is true once a file is in the archive only in part. No further
	// reading can mend that.
	cut bool
}

// addRepo archives the repository rel as it was at one moment.
//
// It lists the repository, reads what the list names, and lists it again. If
// the second listing is equal, every file was the same on both sides of the
// moment between them, and what was read is the repository at that moment. A
// file that came and went in between could be in neither: a push's pack, which
// a collection takes away again. It does not go unseen, because the collection
// keeps gc.pid in the repository meanwhile, which is in the second listing and
// not in the first, and because a listing that lost a name on the way does not
// count. Git keeps a repository whole at every moment: objects come before the
// refs that need them, and go only once they are elsewhere.
//
// Objects go into the archive as they are read; everything else, the refs
// first of all, once the repository stood still. So the archive can hold
// objects of an earlier reading that nothing needs, which a later collection
// removes, but never a ref without its objects.
//
// A repository that changed during every reading, or that cannot be read, is
// named and counted as skipped, like any other entry a backup cannot hold. Its
// objects are in the archive by then, its HEAD is not: a restore finds no
// repository there, not a damaged one.
func (a *archiver) addRepo(r *os.Root, rel string) error {
	rr := &repoReader{a: a, r: r, rel: rel, written: map[string]bool{}}
	var first time.Time // the end of the first reading
	troubles := 0
	for n := 1; ; n++ {
		done, err := rr.read()
		if err != nil {
			return fmt.Errorf("back up %s: %w", rel, err)
		}
		if done {
			return nil
		}
		if n == 1 {
			first = time.Now()
		}
		if rr.trouble != nil {
			troubles++
		} else {
			troubles = 0
		}
		switch {
		case rr.cut || troubles == repoTroubles:
			a.skipRepo(rel, fmt.Sprintf("it could not be read (%v)", rr.trouble))
			return nil
		case n == repoReads || n >= 3 && time.Since(first) > repoRepeats:
			a.skipRepo(rel, fmt.Sprintf("it changed during each of %d readings", n))
			return nil
		}
		// The next reading starts with a listing of its own, not with the last
		// one: the pause would be one more time in which a push can land.
		time.Sleep(repoPause(n))
	}
}

// read reads the repository once. done is false when it changed, or when
// something in it could not be read.
func (rr *repoReader) read() (done bool, err error) {
	rr.held, rr.changed, rr.trouble = nil, false, nil
	defer func() {
		for _, h := range rr.held {
			if h.f != nil {
				h.f.Close()
			}
		}
	}()
	var list []repoEntry
	rr.list(func(e repoEntry) bool {
		list = append(list, e)
		return true
	})
	for _, e := range list {
		if err := rr.take(e); err != nil {
			return false, err
		}
		if rr.cut {
			return false, nil
		}
	}
	n := 0
	rr.list(func(e repoEntry) bool {
		if n == len(list) || !list[n].same(e) {
			rr.changed = true
			return false
		}
		n++
		return true
	})
	if rr.changed || rr.trouble != nil || n != len(list) {
		return false, nil
	}
	if err := rr.writeHeld(); err != nil {
		return false, err
	}
	return !rr.cut, nil
}

// afterRepoLook, when set, runs after a listing looked at a path: the moment
// a test uses to let git go on.
var afterRepoLook func(rel string)

// list shows visit every path of the repository in a fixed order, git's
// scratch files left out, until visit answers false.
func (rr *repoReader) list(visit func(e repoEntry) (goOn bool)) {
	info, err := rr.r.Lstat(rr.rel)
	if errors.Is(err, fs.ErrNotExist) {
		return // deleted: nothing is left to change
	}
	if err != nil {
		rr.failed(rr.rel, nil, err)
		return
	}
	rr.listFrom(repoEntry{rr.rel, info}, visit)
}

func (rr *repoReader) listFrom(e repoEntry, visit func(e repoEntry) bool) bool {
	if !visit(e) {
		return false
	}
	if afterRepoLook != nil {
		afterRepoLook(e.name)
	}
	if !e.info.IsDir() {
		return true
	}
	names, err := rr.names(e.name)
	if err != nil {
		rr.failed(e.name, e.info, err)
	}
	for _, name := range names {
		p := e.name + "/" + name
		if segs := strings.Split(p[len(rr.rel)+1:], "/"); gitrepo.Scratch(segs, len(segs)-1) {
			continue
		}
		info, err := rr.r.Lstat(p)
		if err != nil {
			rr.failed(p, nil, err)
			continue
		}
		if !rr.listFrom(repoEntry{p, info}, visit) {
			return false
		}
	}
	return true
}

// names are the names in the folder dir, sorted, a pack's index after the
// pack, as git writes them: a pack that ends early in the archive then has no
// index, and git leaves it alone. (fs.WalkDir would refuse a folder whose name
// is not UTF-8, and a branch may have one.)
func (rr *repoReader) names(dir string) ([]string, error) {
	f, err := openInRoot(rr.r, dir)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	names, err := f.Readdirnames(-1)
	index := func(name string) int {
		if path.Ext(name) == ".idx" {
			return 1
		}
		return 0
	}
	slices.SortFunc(names, func(a, b string) int {
		return cmp.Or(cmp.Compare(index(a), index(b)), cmp.Compare(a, b))
	})
	return names, err
}

// failed notes that the path name, which was was, could not be read. If it is
// gone or something else now, git was at work.
func (rr *repoReader) failed(name string, was fs.FileInfo, err error) {
	gone := func(err error) bool {
		return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
	}
	if !gone(err) {
		now, lerr := rr.r.Lstat(name)
		if !gone(lerr) && (lerr != nil || was == nil || os.SameFile(was, now)) {
			rr.trouble = cmp.Or(rr.trouble, err)
			return
		}
	}
	rr.changed = true
}

// take reads the listed entry e, if the archive does not hold it yet: an
// object into the archive, everything else into rr.held.
func (rr *repoReader) take(e repoEntry) error {
	if rr.written[e.name] {
		return nil
	}
	switch {
	case e.info.IsDir():
		if e.name != rr.rel && !strings.HasPrefix(e.name+"/", rr.rel+"/objects/") {
			rr.held = append(rr.held, heldFile{repoEntry: e})
			return nil
		}
		rr.written[e.name] = true
		_, err := rr.a.write(e.name, e.info, "", nil) // before what is in it
		return err
	case !e.info.Mode().IsRegular(): // git makes none
		h := heldFile{repoEntry: e}
		if e.info.Mode()&os.ModeSymlink != 0 {
			var err error
			if h.link, err = rr.r.Readlink(e.name); err != nil {
				rr.failed(e.name, e.info, err)
				return nil
			}
		}
		rr.held = append(rr.held, h)
		return nil
	}
	f, err := openForBackup(rr.r, e.name)
	if err != nil {
		rr.failed(e.name, e.info, err)
		return nil
	}
	h := heldFile{repoEntry: e, f: f}
	defer func() {
		if h.f != nil {
			h.f.Close()
		}
	}()
	info, err := f.Stat()
	if err != nil {
		rr.failed(e.name, e.info, err)
		return nil
	}
	if !unchanged(e.info, info) {
		rr.changed = true
		return nil
	}
	object := isObject(rr.rel, e.name)
	switch {
	case e.info.Size() <= heldInMemory:
		h.data = make([]byte, e.info.Size())
		_, err = io.ReadFull(f, h.data)
		f.Close()
		h.f = nil
	case !object:
		// Read once now, when another reading is still possible: a ref goes
		// into the archive only if every file can be read.
		if _, err = io.Copy(io.Discard, f); err == nil {
			_, err = f.Seek(0, io.SeekStart)
		}
	}
	switch {
	case errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF): // shorter than it was
		rr.changed = true
		return nil
	case err != nil:
		rr.failed(e.name, e.info, err)
		return nil
	case object:
		rr.written[e.name] = true
		return rr.write(h)
	}
	rr.held = append(rr.held, h)
	h.f = nil // rr.held's now
	return nil
}

// writeHeld archives what was held of a repository that stood still, HEAD
// last: without it, nobody takes what there is for a repository. The note of
// a collection that was at work stays out: in a restored repository it would
// keep every collection from starting for half a day.
func (rr *repoReader) writeHeld() error {
	var head *heldFile
	for i, h := range rr.held {
		switch h.name {
		case rr.rel + "/gc.pid":
			continue
		case rr.rel + "/HEAD":
			head = &rr.held[i]
			continue
		}
		if err := rr.write(h); err != nil || rr.cut {
			return err
		}
	}
	if head == nil {
		return nil
	}
	return rr.write(*head)
}

// write archives h. If it cannot be read to its end, rr.cut is set.
func (rr *repoReader) write(h heldFile) error {
	mode := h.info.Mode()
	switch {
	case mode&os.ModeSymlink != 0:
		if err := linkStaysUnder(rr.a.root, filepath.Join(rr.a.root, filepath.FromSlash(h.name)), h.link); err != nil {
			rr.a.skip(h.name, err)
			return nil
		}
	case !mode.IsRegular() && !mode.IsDir():
		rr.a.skip(h.name, "not a file, directory or link")
		return nil
	}
	if !mode.IsRegular() {
		_, err := rr.a.write(h.name, h.info, h.link, nil)
		return err
	}
	src := &repoSource{r: bytes.NewReader(h.data)}
	if h.f != nil {
		src.r = h.f
	}
	short, err := rr.a.write(h.name, h.info, "", src)
	if short {
		rr.cut = true
		rr.trouble = cmp.Or(src.err, fmt.Errorf("%s became shorter", h.name))
	}
	return err
}

// repoSource is a file of the repository, or a dump, on its way into the
// archive. An error ends it as the end of the file would, and is kept in err:
// what the archive reports is then its own error only.
type repoSource struct {
	r   io.Reader
	err error
}

func (s *repoSource) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if err != nil && err != io.EOF {
		s.err, err = err, io.EOF
	}
	return n, err
}
