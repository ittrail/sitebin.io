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
	// ErrAbsent is Walk's answer, and the only one, for a start that is not
	// there: the start itself or a folder on the way to it is missing. Such
	// an error is fs.ErrNotExist too. Nothing that happens during the walk
	// is ever ErrAbsent: a caller may read it as "nothing there", and a
	// walk that broke off is never that.
	ErrAbsent = errors.New("fsx: the walk's start is not there")
)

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

// unlock gives the owner of the entry at p, whose Lstat is info, what it lacks
// of read, write and search on a folder, or of read on a regular file. nil:
// there was nothing to change, or it cannot be changed.
func unlock(root *os.Root, p string, info fs.FileInfo) *unlocked {
	var need fs.FileMode
	switch mode := info.Mode(); {
	case mode.IsDir():
		need = 0o700
	case mode.IsRegular():
		need = 0o400
	}
	if info.Mode()&need == need {
		return nil
	}
	name, was := filepath.FromSlash(p), info.Mode()&permBits
	if root.Chmod(name, was|need) != nil {
		return nil
	}
	now, err := root.Lstat(name)
	if err != nil {
		return nil // gone meanwhile
	}
	return &unlocked{path: p, was: was, now: now}
}

// lock gives the entry its old permissions back. One that is gone, that
// something else took the place of, or whose permissions somebody set since is
// left alone.
func (u *unlocked) lock(root *os.Root) error {
	name := filepath.FromSlash(u.path)
	fi, err := root.Lstat(name)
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

// WalkUnlocked is WalkAll for a tree with folders their owner is locked out
// of: each has read, write and search for its owner while the walk is below
// it, and with files a regular file has read while fn runs for it. fn is given
// the info from before. However the walk ends, all have their old permissions
// back when it returns; one that cannot get them back is an error. What cannot
// be opened is left as it is, and skip decides about such a folder.
func WalkUnlocked(root *os.Root, files bool, fn WalkFunc, skip func(path string, err error) error) (err error) {
	var open []*unlocked // the folders the walk is in, the innermost last
	var failed []error
	lock := func(u *unlocked) {
		if err := u.lock(root); err != nil {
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
			if u := unlock(root, p, info); u != nil {
				defer lock(u)
			}
		}
		if err := fn(p, info, readlink); err != nil || !info.IsDir() {
			return err
		}
		if u := unlock(root, p, info); u != nil {
			open = append(open, u)
		}
		return nil
	}, skip)
}

// RemoveAll is root.RemoveAll for a tree a container may have written: a
// folder in it that its owner is locked out of does not keep it. What stays
// all the same has the permissions it had.
func RemoveAll(root *os.Root, name string) error {
	err := root.RemoveAll(name)
	if !errors.Is(err, fs.ErrPermission) {
		return err
	}
	info, lerr := root.Lstat(name)
	if lerr != nil || !info.IsDir() {
		return err
	}
	var open []*unlocked
	look := func(p string, info fs.FileInfo) {
		if !info.IsDir() {
			return
		}
		if u := unlock(root, p, info); u != nil {
			open = append(open, u)
		}
	}
	top := filepath.ToSlash(name)
	look(top, info)
	if below, berr := root.OpenRoot(name); berr == nil {
		WalkAll(below, func(p string, info fs.FileInfo, _ func() (string, error)) error {
			look(top+"/"+p, info)
			return nil
		}, func(string, error) error { return nil })
		below.Close()
	}
	err = root.RemoveAll(name)
	for _, u := range slices.Backward(open) { // a folder closes after what is in it
		if lerr := u.lock(root); lerr != nil {
			err = errors.Join(err, lerr)
		}
	}
	return err
}

// RenameUnlocked is root.Rename for a folder too that its owner may not write
// to, which cannot change its parent folder: it may for the move alone. from
// and to are slash paths.
func RenameUnlocked(root *os.Root, from, to string) error {
	rename := func() error { return root.Rename(filepath.FromSlash(from), filepath.FromSlash(to)) }
	err := rename()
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
	if err = rename(); err == nil {
		u.path = to
	}
	if lerr := u.lock(root); lerr != nil {
		err = errors.Join(err, lerr)
	}
	return err
}

// Rename moves the file at from, below src, to the path to, below dst,
// replacing a file, a link or a special file there. Links on the way are
// followed only as long as they stay inside the path's own root, which one
// os.Root above both could not promise. Both roots are on one file system.
//
// func Rename(src *os.Root, from string, dst *os.Root, to string) error
