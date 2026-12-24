package store

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/ittrail/sitebin.io/internal/fsx"
)

// MaxFolderDepth is how many folders deep a site's files can be nested,
// however they got there: a file lies below at most this many folders.
//
// Every count, scan, download and backup is a walk that goes fsx.MaxDepth
// folders deep from where it starts, and some start above the site's files (a
// cluster's copy of a site, or files/ with the File viewer's _raw in it): the
// difference is for those. What lies deeper would be served and be in none of
// them.
//
// Only a container can still make a deeper tree, in a folder it mounts. The
// walks say so when they meet one (ErrUnreadable).
const MaxFolderDepth = fsx.MaxDepth - 12

// ErrTooDeep refuses a path that would nest folders deeper than
// MaxFolderDepth. It is an ErrBadPath.
var ErrTooDeep = fmt.Errorf("%w: a site's folders can be nested at most %d deep", ErrBadPath, MaxFolderDepth)

// CheckFolderDepth answers ErrTooDeep for a folder at rel that would be nested
// too deep. rel is relative to the site's files; those themselves are "" or
// ".". Every way that makes a folder asks this, or CheckFileDepth, or
// CheckMove.
func CheckFolderDepth(rel string) error {
	if folders(rel) > MaxFolderDepth {
		return ErrTooDeep
	}
	return nil
}

// CheckFileDepth is CheckFolderDepth for the folder of the file at rel.
func CheckFileDepth(rel string) error { return CheckFolderDepth(path.Dir(filepath.ToSlash(rel))) }

// folders is how many folders the path of the folder rel names.
func folders(rel string) int {
	if rel = path.Clean(filepath.ToSlash(rel)); rel == "." {
		return 0
	}
	return strings.Count(rel, "/") + 1
}

// CheckMove answers ErrTooDeep when what is at from (both native, relative to
// the site's files) would be nested too deep at to, the deepest folder in it
// counted, and ErrLinkMove for a link that would leave its folder. For a caller
// that would remove what is at to first; RenameChecked asks by itself. The
// caller holds the site lock.
//
// copied says that from stays. A folder that is only moved, and to no deeper
// place, is not looked into: nothing in it gets deeper. In any other a folder
// that cannot be read is ErrUnreadable, for nobody knows how deep it is.
func (s *Store) CheckMove(site *Site, from, to string, copied bool) error {
	root, err := s.openContent(site)
	if err != nil {
		return err
	}
	defer root.Close()
	return checkMove(root, from, to, copied)
}

func checkMove(root *os.Root, from, to string, copied bool) error {
	fi, err := root.Lstat(from)
	if err == nil && !copied && isLink(fi) && filepath.Dir(from) != filepath.Dir(to) {
		return ErrLinkMove
	}
	if err != nil || !fi.IsDir() {
		return CheckFileDepth(to) // what is not there is for the move to say
	}
	depth := folders(to)
	if err := CheckFolderDepth(to); err != nil || !copied && depth <= folders(from) {
		return err
	}
	start := filepath.ToSlash(from)
	err = fsx.Walk(root, start, func(p string, fi fs.FileInfo, _ func() (string, error)) error {
		if fi.IsDir() && depth+folders(p)-folders(start) > MaxFolderDepth {
			return ErrTooDeep
		}
		return nil
	})
	switch {
	case errors.Is(err, fsx.ErrAbsent):
		return nil
	case errors.Is(err, fsx.ErrTooDeep):
		return ErrTooDeep
	case errors.Is(err, fs.ErrPermission):
		p := start
		if perr := (*fs.PathError)(nil); errors.As(err, &perr) {
			p = perr.Path
		}
		return unreadable(p)
	}
	return err
}
