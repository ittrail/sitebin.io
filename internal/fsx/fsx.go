// Package fsx opens and walks paths below an os.Root without following a
// link anywhere on the way, and on unix without an open that can block.
//
// os.Root keeps every path inside its root, but it follows a link that stays
// inside, and on unix it opens files and folders without O_NONBLOCK (folders
// also without O_DIRECTORY). Below a folder somebody else can write to (a
// container site's files/), both matter: a link swapped in for a folder
// makes a by-name open read another site's file under this one's name, and a
// FIFO swapped in for a file or a folder blocks the open in the kernel,
// where no context can interrupt it.
//
// On unix (fsx_unix.go) every path is therefore walked by descriptor, one
// component at a time from the root's own folder: folders with
// O_DIRECTORY|O_NOFOLLOW|O_NONBLOCK, a file with O_NOFOLLOW|O_NONBLOCK, and
// every entry typed by fstatat(AT_SYMLINK_NOFOLLOW) relative to its already
// open folder, never by a by-name open of a path that may have been swapped.
// Elsewhere (fsx_other.go: Windows, which has no FIFOs) os.Root does the
// opening, with every folder on the way checked to be a real one.
//
// It is MIT core, imported by internal/store and the enterprise cluster
// code alike.
package fsx

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"unicode/utf8"
)

// MaxDepth bounds how many folders deep below its start a walk goes on unix:
// a walk by descriptor holds one per level, so a deeper tree is ErrTooDeep,
// never a descriptor per level without end. (Elsewhere the walk opens by
// path, which the platform's path length bounds.)
const MaxDepth = 512

var (
	// ErrNotRegular is OpenRegular's answer for a path that is no regular
	// file (a folder, a link, a FIFO, a device, a socket) or that lies below
	// something that is no real folder.
	ErrNotRegular = errors.New("fsx: not a regular file below real folders")
	// ErrNotDir is Walk's answer for a path below something that is no real
	// folder (a file, a link, a FIFO), or a folder that turned into one while
	// it was walked.
	ErrNotDir = errors.New("fsx: not a real folder")
	// ErrTooDeep is Walk's answer for a tree deeper than MaxDepth.
	ErrTooDeep = errors.New("fsx: the tree is deeper than the walk goes")
	// ErrChanged is Entry.Open's answer for a file that another file has taken
	// the place of since it was listed.
	ErrChanged = errors.New("fsx: another file has taken its place")
	// ErrTooMany is WalkEntries' answer for a tree with more names than it was
	// to go through.
	ErrTooMany = errors.New("fsx: the tree holds more names than the walk goes through")
	// ErrAbsent is Walk's answer, and the only one, for a start that is not
	// there: the start itself or a folder on the way to it is missing. Such
	// an error is fs.ErrNotExist too. Nothing that happens during the walk
	// is ever ErrAbsent: a caller may read it as "nothing there", and a
	// walk that broke off is never that.
	ErrAbsent = errors.New("fsx: the walk's start is not there")
	// ErrTooLarge is WalkWithin's answer for a tree that lists more than its
	// budget holds.
	ErrTooLarge = errors.New("fsx: the tree lists more than there is room for")
)

// Budget is how much a listing may hold, in bytes: the path of every entry
// plus EntryCost, and what its reader takes for itself.
type Budget struct{ left int64 }

// EntryCost is what an entry costs beside its path. An entry of a cluster
// manifest takes about as much in its JSON.
const EntryCost = 48

// NewBudget is a budget of n bytes.
func NewBudget(n int64) *Budget { return &Budget{left: n} }

// Take takes n bytes, or answers ErrTooLarge once there are fewer.
func (b *Budget) Take(n int) error {
	if b.left -= int64(n); b.left < 0 {
		return ErrTooLarge
	}
	return nil
}

// WalkFunc is called by Walk for every path, with the path's own info (Lstat,
// never following a link) and a readlink for it. Returning fs.SkipDir from a
// folder skips what is below it; any other error ends the walk.
//
// readlink is valid only while fn runs: on unix it reads the link through
// its folder's descriptor, which is closed once the walk leaves that folder.
// Call it inside fn, never keep it.
type WalkFunc func(path string, info fs.FileInfo, readlink func() (string, error)) error

// NameBytesOK reports whether the bytes of p, a slash path, can name a path
// on this platform exactly. NUL never can. On unix a name is any other bytes:
// a backslash is an ordinary byte, and so is a byte that is not valid UTF-8, which a legacy zip,
// an FTP client or a container may put in a site. On Windows a
// backslash is a separator, so a\..\..\x would climb past every check that
// splits a path on "/", and a name is UTF-16, so bytes that are not valid
// UTF-8 would name another file.
func NameBytesOK(p string) bool { return nameBytesOK(p, runtime.GOOS) }

func nameBytesOK(p, goos string) bool {
	if strings.IndexByte(p, 0) >= 0 {
		return false
	}
	if goos == "windows" {
		return !strings.Contains(p, `\`) && utf8.ValidString(p)
	}
	return true
}

// validRel reports whether rel is a clean slash path below the root. It is
// fs.ValidPath without its UTF-8 rule, which NameBytesOK decides per
// platform.
func validRel(rel string) bool {
	if rel == "" || rel == "." || path.IsAbs(rel) || path.Clean(rel) != rel || !NameBytesOK(rel) {
		return false
	}
	for _, s := range strings.Split(rel, "/") {
		if s == ".." {
			return false
		}
	}
	return true
}

func invalid(op, rel string) error { return &fs.PathError{Op: op, Path: rel, Err: fs.ErrInvalid} }

// absent marks err, a "not there" error of the start or a folder on the way
// to it, as ErrAbsent (it stays fs.ErrNotExist too).
func absent(err error) error { return fmt.Errorf("%w: %w", ErrAbsent, err) }

// OpenRegular opens the regular file at rel (a clean slash path) below root
// without following a link anywhere on the way and without an open that can
// block. A missing component is fs.ErrNotExist; a path that is no regular
// file, or below something that is no real folder, is ErrNotRegular. The
// FileInfo is the open file's own (f.Stat()).
//
// func OpenRegular(root *os.Root, rel string) (*os.File, fs.FileInfo, error)

// Walk calls fn for rel (a clean slash path below root) and, when rel is a
// real folder, for everything below it, depth first and in lexical order,
// without following a link and without an open that can block.
//
//   - rel missing, or a folder on the way to it missing: ErrAbsent (which is
//     fs.ErrNotExist too), and only then.
//   - Something on the way to rel that is no real folder: ErrNotDir.
//   - A path that vanishes during the walk is left out, a folder with
//     everything in it (also one removed after it was opened); the walk goes
//     on with its siblings.
//   - A folder that cannot be read, or that turned into something else
//     since it was listed, ends the walk with an error: a walk is never
//     shorter than the tree.
//   - FIFOs, sockets and devices are entries like any other; nothing is
//     ever opened but folders.
//
// func Walk(root *os.Root, rel string, fn WalkFunc) error

// WalkWithin is Walk for a caller that keeps what it is given: each entry
// takes its path and EntryCost from b, on unix before its folder is even read
// to the end, and past b the walk ends with ErrTooLarge. fn may take from b
// too.
//
// func WalkWithin(root *os.Root, rel string, b *Budget, fn WalkFunc) error

// WalkAll calls fn for everything below root, with paths relative to it, by
// the same rules as Walk; root's own folder is not reported. Because root is
// open, there is no absent start.
//
// skip decides about a folder the walk cannot go through: one that cannot be
// read, one that turned into something else since it was listed (ErrNotDir),
// one deeper than MaxDepth (ErrTooDeep). When it returns nil, the walk
// leaves out what is below that folder and goes on; an error ends the walk
// with that error. With a nil skip every such folder ends the walk, as in
// Walk. fn's own errors never reach skip.
//
// func WalkAll(root *os.Root, fn WalkFunc, skip func(path string, err error) error) error

// Entry is what WalkEntries found: a path, relative to the walk's root, and its
// own info (Lstat, never following a link).
//
// Its methods go by the folder the entry was listed in, whatever its path
// leads to by now, and cost the same however deep it lies. They are valid only
// while the walk's function runs, as WalkFunc's readlink is.
type Entry struct {
	Path string
	Info fs.FileInfo
	in   folderRef
}

// Readlink is the target of the link the entry is.
//
// func (e Entry) Readlink() (string, error)

// Open opens the regular file the entry is, without following a link and
// without an open that can block. Something that is no regular file by now is
// ErrNotRegular, and another file ErrChanged. The FileInfo is the open file's.
//
// func (e Entry) Open() (*os.File, fs.FileInfo, error)

// Again is the entry that has e's name by now, looked at afresh in the folder e
// was listed in.
//
// func (e Entry) Again() (Entry, error)

// Lchown gives the entry to uid and gid: a link itself, never what it leads to.
//
// func (e Entry) Lchown(uid, gid int) error

// WalkEntries is WalkAll with entries that can be opened. It goes through
// maxNames names at most, all folders together: one that is still being listed
// then is left, and the walk ends with ErrTooMany. So neither the time nor the
// memory a tree takes is up to whoever fills it.
//
// func WalkEntries(root *os.Root, maxNames int, fn func(e Entry) error, skip func(path string, err error) error) error

// Closed names the folder that keeps a walk from rel (a clean slash path
// below root): the first one on the way, rel itself included, that may not be
// read or not be searched. "" when there is none, also where the way ends
// before: at a name that is not there, or at a file or a link.
//
// func Closed(root *os.Root, rel string) string

// ClosedIn is Closed for the entry name of the open folder dir, whatever the
// way to that folder: how deep it lies does not count.
//
// func ClosedIn(dir *os.File, name string) bool

// Special reports whether mode is a named pipe, a socket or a device: what a
// container can make in a folder it mounts, beside files, folders and links,
// and what no surface of Sitebin reads, serves or counts.
func Special(mode fs.FileMode) bool {
	return mode&(fs.ModeNamedPipe|fs.ModeSocket|fs.ModeDevice|fs.ModeCharDevice) != 0
}

// Open opens the regular file or the folder at name, a path as os.Root takes
// it. Links are followed as os.Root follows them, as long as they stay
// inside root; where none may be followed, use OpenRegular. On unix the open
// cannot block, whatever name leads to by then: anything that is neither a
// file nor a folder is ErrNotRegular. The FileInfo is the open file's own.
func Open(root *os.Root, name string) (*os.File, fs.FileInfo, error) {
	f, err := root.OpenFile(name, os.O_RDONLY|nonblock, 0)
	if err != nil {
		if noOpen(err) {
			err = &fs.PathError{Op: "open", Path: name, Err: ErrNotRegular}
		}
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err == nil && !fi.IsDir() && !fi.Mode().IsRegular() {
		err = &fs.PathError{Op: "open", Path: name, Err: ErrNotRegular}
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, fi, nil
}

// OpenToRead is Open for a regular file alone: a folder is ErrNotRegular too.
func OpenToRead(root *os.Root, name string) (*os.File, fs.FileInfo, error) {
	f, fi, err := Open(root, name)
	if err == nil && fi.IsDir() {
		f.Close()
		return nil, nil, &fs.PathError{Op: "open", Path: name, Err: ErrNotRegular}
	}
	return f, fi, err
}

// unlocked is an entry whose owner had locked itself out of it, opened for as
// long as Sitebin needs it. A container and an FTP client act as Sitebin's
// own user, so what they made unreadable is Sitebin's to open, and to close
// again: the web server runs as that user too, and would serve what stays
// open.
type unlocked struct {
	path string      // a slash path below the root
	was  fs.FileMode // its permissions before
	now  fs.FileInfo // the entry as it was opened
}

// permBits is what of a mode chmod sets.
const permBits = fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky

// lacks is what the owner of an entry of that mode lacks of read, write and
// search on a folder, or of read on a regular file.
func lacks(mode fs.FileMode) fs.FileMode {
	switch {
	case mode.IsDir():
		return 0o700 &^ mode
	case mode.IsRegular():
		return 0o400 &^ mode
	}
	return 0
}

// afterUnlock, when set (tests only), runs after unlock changed permissions:
// a test puts something else at the path there.
var afterUnlock func(path string)

// unlock gives the owner of the entry at p, which was seen as info, what it
// lacks. nil: there was nothing to change, or it cannot be changed, or
// something else has taken its place, which must not get its permissions. A
// link at p stands for what it leads to inside root.
func unlock(root *os.Root, p string, info fs.FileInfo) *unlocked {
	if lacks(info.Mode()) == 0 {
		return nil
	}
	name := filepath.FromSlash(p)
	found, err := root.Stat(name)
	if err != nil || !sameEntry(found, info) {
		return nil
	}
	// Its permissions now, which somebody may have set since it was seen.
	was, need := found.Mode()&permBits, lacks(found.Mode())
	if need == 0 || root.Chmod(name, was|need) != nil {
		return nil
	}
	if afterUnlock != nil {
		afterUnlock(p)
	}
	now, err := root.Stat(name)
	if err != nil || !os.SameFile(now, found) {
		return nil // gone or swapped meanwhile
	}
	return &unlocked{path: p, was: was, now: now}
}

// lock gives the entry its old permissions back. One that is gone, that
// something else took the place of, or whose permissions somebody set since is
// left alone.
func (u *unlocked) lock(root *os.Root) error { return u.lockAt(root, u.path) }

// lockAt is lock for the entry at p below another root than the first.
func (u *unlocked) lockAt(root *os.Root, p string) error {
	name := filepath.FromSlash(p)
	fi, err := root.Stat(name)
	if err == nil {
		if !os.SameFile(fi, u.now) || fi.Mode() != u.now.Mode() {
			return nil
		}
		err = root.Chmod(name, u.was)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// UnlockEntry gives the owner of the entry at p, a slash path below root that
// was seen as info, what it lacks, for as long as it is needed: lock gives the
// entry its old permissions back, below the same folder as root is. It leaves
// one alone that is gone, that something else took the place of, or whose
// permissions somebody set since. lock is nil when nothing was changed: the
// owner lacks nothing, or the entry cannot be opened, or is another one now.
func UnlockEntry(root *os.Root, p string, info fs.FileInfo) (lock func(root *os.Root) error) {
	if u := unlock(root, p, info); u != nil {
		return u.lock
	}
	return nil
}

// nearby is unlock and lock by way of the folder an entry is in, which stays
// open for the next one: thousands in one folder cost no more deep down, and
// each is found again when the folder was moved meanwhile.
type nearby struct {
	root *os.Root
	dir  string   // the path of the folder that is open
	in   *os.Root // the folder; nil: none is
}

// find is where the entry at p is reached: a root and the path there.
func (n *nearby) find(p string) (*os.Root, string) {
	dir := path.Dir(p)
	if dir == "." {
		return n.root, p
	}
	if n.in == nil || n.dir != dir {
		n.close()
		in, err := openFolder(n.root, filepath.FromSlash(dir))
		if err != nil {
			return n.root, p
		}
		n.dir, n.in = dir, in
	}
	return n.in, path.Base(p)
}

func (n *nearby) unlock(p string, info fs.FileInfo) *unlocked {
	if lacks(info.Mode()) == 0 {
		return nil
	}
	root, name := n.find(p)
	u := unlock(root, name, info)
	if u != nil {
		u.path = p
	}
	return u
}

func (n *nearby) lock(u *unlocked) error { return u.lockAt(n.find(u.path)) }

func (n *nearby) close() {
	if n.in != nil {
		n.in.Close()
		n.in = nil
	}
}

// WalkUnlocked is WalkAll for a tree with folders their owner is locked out
// of: each has read, write and search for its owner while the walk is below
// it, and with files a regular file has read while fn runs for it. fn is given
// the info from before. However the walk ends, all have their old permissions
// back when it returns; one that cannot get them back is an error. What cannot
// be opened is left as it is, and skip decides about such a folder.
func WalkUnlocked(root *os.Root, files bool, fn WalkFunc, skip func(path string, err error) error) (err error) {
	var open []*unlocked // the folders the walk is in, the innermost last
	var failed []error
	near := &nearby{root: root}
	defer near.close()
	lock := func(u *unlocked) {
		if err := near.lock(u); err != nil {
			failed = append(failed, err)
		}
	}
	// leave closes the folders that p, where the walk is now, is not in.
	leave := func(p string) {
		for i := len(open) - 1; i >= 0 && !strings.HasPrefix(p, open[i].path+"/"); i-- {
			lock(open[i])
			open = open[:i]
		}
	}
	defer func() {
		leave("")
		if failed != nil {
			err = errors.Join(append(failed, err)...)
		}
	}()
	return WalkAll(root, func(p string, info fs.FileInfo, readlink func() (string, error)) error {
		leave(p)
		if files && info.Mode().IsRegular() {
			if u := near.unlock(p, info); u != nil {
				defer lock(u)
			}
		}
		if err := fn(p, info, readlink); err != nil || !info.IsDir() {
			return err
		}
		if u := near.unlock(p, info); u != nil {
			open = append(open, u)
		}
		return nil
	}, skip)
}

// openFolder is root.OpenRoot for the folder at name. What takes its place
// meanwhile, a pipe say, cannot block it: with the "." behind it the name is
// only ever opened as a folder.
func openFolder(root *os.Root, name string) (*os.Root, error) { return root.OpenRoot(name + "/.") }

// RemoveAll is root.RemoveAll for a tree a container may have written:
// neither a folder in it that its owner is locked out of nor its depth keeps
// it. What stays all the same has the permissions it had.
func RemoveAll(root *os.Root, name string) error {
	err := root.RemoveAll(name)
	if err == nil {
		return nil
	}
	info, lerr := root.Lstat(name)
	if lerr != nil || !info.IsDir() {
		return err
	}
	var open []*unlocked
	near := &nearby{root: root}
	defer near.close()
	look := func(p string, info fs.FileInfo) {
		if !info.IsDir() {
			return
		}
		if u := near.unlock(p, info); u != nil {
			open = append(open, u)
		}
	}
	top := filepath.ToSlash(name)
	look(top, info)
	if below, berr := openFolder(root, name); berr == nil {
		// A folder too deep for the walk is moved up to the top and walked
		// from there: so the tree is never deeper than the walk goes.
		moved := 0
		moveUp := func(p string) (string, bool) {
			for {
				moved++
				to := fmt.Sprintf(".deep-%d", moved)
				if _, err := below.Lstat(to); errors.Is(err, fs.ErrNotExist) {
					return to, below.Rename(filepath.FromSlash(p), to) == nil
				} else if err != nil {
					return "", false
				}
			}
		}
		for todo := []string{"."}; len(todo) > 0; todo = todo[1:] {
			at, err := openFolder(below, todo[0])
			if err != nil {
				continue
			}
			var deep []string
			WalkAll(at, func(p string, info fs.FileInfo, _ func() (string, error)) error {
				look(path.Join(top, todo[0], p), info)
				return nil
			}, func(p string, err error) error {
				if errors.Is(err, ErrTooDeep) {
					deep = append(deep, path.Join(todo[0], p))
				}
				return nil
			})
			at.Close()
			for _, p := range deep {
				to, ok := moveUp(p)
				if !ok {
					continue
				}
				for _, u := range open {
					if u.path == path.Join(top, p) {
						u.path = path.Join(top, to)
					}
				}
				todo = append(todo, to)
			}
		}
		below.Close()
	}
	if err = root.RemoveAll(name); err == nil {
		return nil
	}
	for _, u := range slices.Backward(open) { // a folder closes after what is in it
		if lerr := near.lock(u); lerr != nil {
			err = errors.Join(err, lerr)
		}
	}
	return err
}

// RenameUnlocked is root.Rename for a folder too that its owner may not write
// to, which cannot change its parent folder: it may for the move alone. from
// and to are slash paths. What goes into a folder with a project of its own
// joins that (Into).
func RenameUnlocked(root *os.Root, from, to string) error {
	return moveUnlocked(root, from, to, func() error {
		return Into(root, from, root, to, func() error { return root.Rename(filepath.FromSlash(from), filepath.FromSlash(to)) })
	})
}

// SwapUnlocked makes the entries at from and to, whatever they are, change
// places. That is one step, also for a crash, so neither name is free at any
// moment. from may be a folder its owner may not write to, as for
// RenameUnlocked, and each of the two joins the project of the folder it goes
// into.
//
// A system or a file system that cannot do it is errors.ErrUnsupported. After
// that, and every other error of the move itself, both are where they were.
func SwapUnlocked(root *os.Root, from, to string) error {
	return moveUnlocked(root, from, to, func() error {
		// swap sees to what goes to to (renameIn).
		return Into(root, to, root, from, func() error { return swap(root, from, to) })
	})
}

// moveUnlocked runs move, which brings the entry at from to to, once more with
// that entry opened to its owner when it is a folder and the first try is
// refused.
func moveUnlocked(root *os.Root, from, to string, move func() error) error {
	err := move()
	if !errors.Is(err, fs.ErrPermission) {
		return err
	}
	info, lerr := root.Lstat(filepath.FromSlash(from))
	if lerr != nil || !info.IsDir() {
		return err
	}
	u := unlock(root, from, info)
	if u == nil {
		return err
	}
	if err = move(); err == nil {
		u.path = to
	}
	if lerr := u.lock(root); lerr != nil {
		err = errors.Join(err, lerr)
	}
	return err
}

// CheckRename says before RenameUnlocked, or SwapUnlocked, moves the entry at
// from to to whether it can. It answers nil, or an *fs.PathError with
// fs.ErrPermission and the path of the folder whose permissions keep it: one of
// the two the entry is in, or the entry itself, because a folder that changes
// its parent folder is written to. Or it answers an *os.LinkError with
// syscall.EXDEV: the two places are on different file systems, or the folder
// at from is one of its own. It changes nothing.
func CheckRename(root *os.Root, from, to string) error {
	info, err := root.Lstat(filepath.FromSlash(from))
	if err != nil {
		return err
	}
	if info.IsDir() && path.Dir(from) != path.Dir(to) && !accessTo(root, from, info).writable {
		return &fs.PathError{Op: "rename", Path: from, Err: fs.ErrPermission}
	}
	// Folders only: a file on an overlay names the layer it is in.
	var in []fs.FileInfo
	if info.IsDir() {
		in = append(in, info)
	}
	for _, p := range []string{from, to} {
		if _, err := CheckChange(root, p); err != nil {
			return err
		}
		_, dir, err := folderOf(root, p)
		if err != nil {
			return err
		}
		in = append(in, dir)
	}
	for _, dir := range in[1:] {
		if !sameFileSystem(in[0], dir) {
			return &os.LinkError{Op: "rename", Old: from, New: to, Err: syscall.EXDEV}
		}
	}
	return nil
}

// folderOf is the folder a change of the entry at p is made in ("." for
// root's own) and what is known of it: the last one there on the way to p,
// because the change may make the others. A link there is followed inside
// root; one that leads out of it, or to nothing, is an error, and so is
// something that is no folder.
func folderOf(root *os.Root, p string) (dir string, info fs.FileInfo, err error) {
	for dir = path.Dir(p); ; dir = path.Dir(dir) {
		name := filepath.FromSlash(dir)
		info, err = root.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) && dir != "." {
			continue
		}
		if err == nil && info.Mode()&fs.ModeSymlink != 0 {
			info, err = root.Stat(name)
		}
		if err == nil && !info.IsDir() {
			err = &fs.PathError{Op: "change", Path: dir, Err: ErrNotDir}
		}
		return dir, info, err
	}
}

// access is what the server may do in a folder: add and remove entries, with
// sticky only its own.
type access struct{ writable, sticky bool }

// accessTo is the access to the folder at dir, seen as info: any where its
// permissions are the server's to set.
func accessTo(root *os.Root, dir string, info fs.FileInfo) access {
	if owns(info) {
		return access{writable: true}
	}
	return access{writable: mayWrite(root, dir), sticky: info.Mode()&fs.ModeSticky != 0}
}

// lets reports whether entry can be removed from the folder, or replaced;
// nil: whether one can be made in it.
func (a access) lets(entry fs.FileInfo) bool {
	return a.writable && (!a.sticky || entry == nil || owns(entry))
}

// ChangeIn runs change, which makes, moves or removes the entry at p (a slash
// path) and may make the folders on the way to it. Refused by the permissions
// of the folder it is made in, it is run once more with that folder opened to
// its owner, which has its old permissions back when ChangeIn returns. change
// must bear running twice. One refused all the same is an *fs.PathError with
// the folder's path, and fs.ErrPermission.
func ChangeIn(root *os.Root, p string, change func() error) (err error) {
	if err = change(); !errors.Is(err, fs.ErrPermission) {
		return err
	}
	dir, info, ferr := folderOf(root, p)
	if ferr != nil {
		return err
	}
	if u := unlock(root, dir, info); u != nil {
		defer func() {
			if lerr := u.lock(root); lerr != nil {
				err = errors.Join(err, lerr)
			}
		}()
		err = change()
	}
	if errors.Is(err, fs.ErrPermission) {
		return &fs.PathError{Op: "change", Path: dir, Err: err}
	}
	return err
}

// CheckChange says before a change whether ChangeIn could make it: nil, or
// the error it would answer. It changes nothing. all: the answer nil goes for
// every entry of the folder, not only for the one at p.
func CheckChange(root *os.Root, p string) (all bool, err error) {
	dir, info, err := folderOf(root, p)
	if err != nil {
		return false, err
	}
	a := accessTo(root, dir, info)
	var entry fs.FileInfo
	if a.sticky {
		if fi, err := root.Lstat(filepath.FromSlash(p)); err == nil {
			entry = fi
		}
	}
	if !a.lets(entry) {
		return false, &fs.PathError{Op: "change", Path: dir, Err: fs.ErrPermission}
	}
	return !a.sticky, nil
}

// CheckRemove says before ChangeIn and RemoveAll remove the folder at name (a
// slash path; "." for everything in root's own) whether all of it can go: nil,
// or an *fs.PathError with fs.ErrPermission and the path of the folder that
// keeps something. Folders their owner is locked out of are opened for the
// look, as in WalkUnlocked. One that cannot be opened counts as keeping
// something, although it may be empty; what is nested too deep is not looked
// at.
func CheckRemove(root *os.Root, name string) (err error) {
	refused := func(p string) error {
		return &fs.PathError{Op: "remove", Path: path.Join(name, p), Err: fs.ErrPermission}
	}
	info, err := root.Lstat(filepath.FromSlash(name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if name != "." {
		if _, err := CheckChange(root, name); err != nil || !info.IsDir() {
			return err
		}
	}
	if u := unlock(root, name, info); u != nil {
		defer func() {
			if lerr := u.lock(root); lerr != nil {
				err = errors.Join(err, lerr)
			}
		}()
	}
	below, err := openFolder(root, filepath.FromSlash(name))
	if errors.Is(err, fs.ErrPermission) {
		return refused(".")
	}
	if err != nil {
		return err
	}
	defer below.Close()
	bound := map[string]access{} // the folders not everything can be removed from
	look := func(p string, info fs.FileInfo) {
		if a := accessTo(below, p, info); !a.writable || a.sticky {
			bound[p] = a
		}
	}
	look(".", info)
	return WalkUnlocked(below, false, func(p string, info fs.FileInfo, _ func() (string, error)) error {
		if a, is := bound[path.Dir(p)]; is && !a.lets(info) {
			return refused(path.Dir(p))
		}
		if info.IsDir() {
			look(p, info)
		}
		return nil
	}, func(p string, err error) error {
		if errors.Is(err, fs.ErrPermission) {
			return refused(p)
		}
		return nil
	})
}

// errFree ends Stuck's walk.
var errFree = errors.New("free")

// Stuck tells what a plain removal of everything in root leaves: stuck is the
// first folder whose entries it is refused, "" when there is none, and free
// the first entry beside folders that it would have removed, "" when there is
// none. It changes nothing, no permissions either, and so does not see what a
// closed folder holds: that is stuck. The path of a folder nested too deep to
// look into is free: nobody can say.
func Stuck(root *os.Root) (stuck, free string, err error) {
	in := ""                     // the folder whose entries stay that the walk is in
	bound := map[string]access{} // those only some of whose entries stay
	hold := func(p string) {
		in = p
		if stuck == "" {
			stuck = p
		}
	}
	err = WalkAll(root, func(p string, info fs.FileInfo, _ func() (string, error)) error {
		if in != "" && strings.HasPrefix(p, in+"/") {
			return nil
		}
		in = ""
		if a, is := bound[path.Dir(p)]; is && !a.lets(info) {
			hold(p)
			return nil
		}
		if !info.IsDir() {
			free = p
			return errFree
		}
		switch a := accessTo(root, p, info); {
		case lacks(info.Mode()) != 0, !a.writable:
			hold(p)
		case a.sticky:
			bound[p] = a
		}
		return nil
	}, func(p string, err error) error {
		switch {
		case in != "" && (p == in || strings.HasPrefix(p, in+"/")):
			return nil
		case errors.Is(err, ErrTooDeep):
			free = p
			return errFree
		}
		return err
	})
	if err == errFree {
		err = nil
	}
	return stuck, free, err
}

// Owns reports whether the entry seen as info is the server's own, or the
// server is root: its permissions are the server's to set. Without such
// owners it always is.
func Owns(info fs.FileInfo) bool { return owns(info) }

// GiveFolders gives every folder that belongs to root, the user 0, from the
// root's own folder down, to uid and gid, and answers how many. Whoever has a
// folder can remove everything in it, so nothing else needs a new owner.
//
// It is for a process with root's rights in a tree others change meanwhile:
// each folder is opened below the one it was listed in, never through a link,
// and asked and given by that descriptor. It goes on past what it cannot open
// or give; err is the first such. There is no bound on the depth but the
// number of files the process may have open.
//
// func GiveFolders(root *os.Root, uid, gid int) (n int, err error)

// Rename moves the file at from, below src, to the path to, below dst,
// replacing a file, a link or a special file there. Links on the way are
// followed only as long as they stay inside the path's own root, which one
// os.Root above both could not promise. Both roots are on one file system.
//
// func Rename(src *os.Root, from string, dst *os.Root, to string) error
