package fsx

import (
	"errors"
	"io/fs"
	"os"
)

// What the surfaces see that show people a site's files as a file system of
// its own (WebDAV, FTP): files, folders and links. A special file is not
// there for them, by name or in a listing.

// OpenShown is Open, to which a special file is not there (fs.ErrNotExist).
// A folder's listing still holds its special files: hand it on as a Folder.
func OpenShown(root *os.Root, name string) (*os.File, fs.FileInfo, error) {
	f, fi, err := Open(root, name)
	if errors.Is(err, ErrNotRegular) {
		err = &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	return f, fi, err
}

// StatShown is root.Stat, to which a special file is not there.
func StatShown(root *os.Root, name string) (fs.FileInfo, error) {
	fi, err := root.Stat(name)
	if err == nil && Special(fi.Mode()) {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrNotExist}
	}
	return fi, err
}

// Folder is an open folder whose listings leave out special files.
type Folder struct{ *os.File }

// Readdir is os.File's, without the special files.
func (f Folder) Readdir(n int) ([]fs.FileInfo, error) {
	for {
		all, err := f.File.Readdir(n)
		shown := all[:0]
		for _, fi := range all {
			if !Special(fi.Mode()) {
				shown = append(shown, fi)
			}
		}
		// With n > 0 an answer is empty only at the end.
		if len(shown) > 0 || err != nil || n <= 0 {
			return shown, err
		}
	}
}

// ReadDir is os.File's, without the special files.
func (f Folder) ReadDir(n int) ([]fs.DirEntry, error) {
	fis, err := f.Readdir(n)
	out := make([]fs.DirEntry, len(fis))
	for i, fi := range fis {
		out[i] = fs.FileInfoToDirEntry(fi)
	}
	return out, err
}

// Readdirnames is os.File's, without the special files.
func (f Folder) Readdirnames(n int) ([]string, error) {
	fis, err := f.Readdir(n)
	out := make([]string, len(fis))
	for i, fi := range fis {
		out[i] = fi.Name()
	}
	return out, err
}
