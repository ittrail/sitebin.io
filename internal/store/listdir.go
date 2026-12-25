package store

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/ittrail/sitebin.io/internal/fsx"
)

var (
	// ErrUnreadable is a folder the server may not read — one a container
	// made unreadable, say. It is returned with the folder's path.
	ErrUnreadable = errors.New("this folder cannot be read")
	// ErrReadOnly is a folder nothing can be added to or deleted from,
	// because its permissions refuse it and are not the server's to set. It
	// is returned with the folder's path.
	ErrReadOnly = errors.New("this folder cannot be changed")
)

// DirEntry is one entry of a folder listing: a sub-folder or a regular file.
type DirEntry struct {
	Name string `json:"name"`
	Dir  bool   `json:"dir"`
	Size int64  `json:"size,omitempty"` // files only
	// Closed is a folder that cannot be read (ErrUnreadable): it can only be
	// deleted as a whole (DeleteFile).
	Closed bool `json:"closed,omitempty"`
}

// maxDirEntries caps one folder listing; a folder with more is cut there and
// reported truncated. A variable so a test can lower it.
var maxDirEntries = 10000

// ListDir lists the immediate children of the folder relDir ("" = the content
// root) — sub-folders first, then files, each sorted by name ignoring case.
// It powers the edit page's folder browser, one folder at a time, so that a
// container site of tens of thousands of files is navigable in full.
//
// The folder is read through the content root's os.Root, so a link a
// container planted can never lead the listing out of the site. Only
// directories and regular files are listed — links, sockets and pipes are not
// content, just as ListFiles counts regular files only — and Sitebin's own
// markers are left out. A bad path is ErrBadPath; a folder that does not
// exist, or is no folder, ErrNotFound; one that cannot be read, or lies below
// such a one, ErrUnreadable.
func (s *Store) ListDir(site *Site, relDir string) ([]DirEntry, bool, error) {
	rel, err := CleanDirPath(relDir)
	if err != nil {
		return nil, false, err
	}
	dir := "."
	if rel != "" {
		dir = filepath.FromSlash(rel)
	}
	root, err := s.openContent(site)
	if err != nil {
		return nil, false, err
	}
	defer root.Close()
	if closed := fsx.Closed(root, rel); closed != "" {
		return nil, false, unreadable(closed)
	}
	f, fi, err := fsx.Open(root, dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fsx.ErrNotRegular) {
			return nil, false, ErrNotFound // nothing, or a pipe or a socket
		}
		if fi, lerr := root.Lstat(dir); lerr == nil && fi.Mode()&fs.ModeSymlink != 0 {
			return nil, false, ErrNotFound // a link, which the root refuses to follow out
		}
		if errors.Is(err, fs.ErrPermission) {
			return nil, false, unreadable(rel)
		}
		return nil, false, err
	}
	defer f.Close()
	if !fi.IsDir() {
		return nil, false, ErrNotFound // a file, not a folder
	}
	// ReadDir of a folder opened through the root gets each entry's type
	// from the listing and its size relative to the open folder, not by
	// resolving every path again from the top.
	entries, err := f.ReadDir(-1)
	if err != nil {
		if errors.Is(err, fs.ErrPermission) {
			return nil, false, unreadable(rel)
		}
		return nil, false, err
	}
	out := make([]DirEntry, 0, len(entries))
	for _, e := range entries {
		name := e.Name()
		if dir == "." && (name == SPAMarker || name == TrustedMarker) {
			continue
		}
		// A name the API could not address — one a container made, say a
		// top-level meta.json or a name with a backslash — is not offered:
		// the page could neither open nor delete it.
		if _, err := CleanRelPath(path.Join(rel, name)); err != nil {
			continue
		}
		switch t := e.Type(); {
		case t.IsDir():
			out = append(out, DirEntry{Name: name, Dir: true})
		case t.IsRegular():
			fi, err := e.Info()
			if err != nil {
				continue // gone since the folder was read
			}
			out = append(out, DirEntry{Name: name, Size: fi.Size()})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Dir != out[j].Dir {
			return out[i].Dir
		}
		a, b := strings.ToLower(out[i].Name), strings.ToLower(out[j].Name)
		if a != b {
			return a < b
		}
		return out[i].Name < out[j].Name
	})
	truncated := false
	if len(out) > maxDirEntries {
		out, truncated = out[:maxDirEntries], true
	}
	// Relative to the open folder too: there may be thousands, deep down.
	for i := range out {
		out[i].Closed = out[i].Dir && fsx.ClosedIn(f, out[i].Name)
	}
	return out, truncated, nil
}

// readOnly answers err, a refusal of fsx.ChangeIn, fsx.CheckChange or
// fsx.CheckRemove, as ErrReadOnly with the folder it names, and any other
// error as it is.
func readOnly(err error) error {
	var refused *fs.PathError
	if !errors.Is(err, fs.ErrPermission) || !errors.As(err, &refused) {
		return err
	}
	return fmt.Errorf("%w: %s", ErrReadOnly, cutPath(refused.Path))
}

// changeIn is fsx.ChangeIn in a content root: change makes, moves or removes
// the entry at rel, also when an app or an FTP client left the folder it is
// in read-only. That folder has its permissions back before the site lock,
// which the caller holds, is released, so nobody else sees it open.
func changeIn(root *os.Root, rel string, change func() error) error {
	return readOnly(fsx.ChangeIn(root, rel, change))
}

// CleanDirPath is the folder path ListDir addresses, slash-separated, "" for
// the content root.
func CleanDirPath(relDir string) (string, error) {
	if relDir == "" || relDir == "." || relDir == "/" {
		return "", nil
	}
	rel, err := CleanRelPath(strings.TrimSuffix(relDir, "/"))
	if err != nil {
		return "", err
	}
	return path.Clean(rel), nil
}
