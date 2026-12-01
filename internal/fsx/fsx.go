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
	"path"
	"runtime"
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
