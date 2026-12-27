//go:build ee

package dbreplica

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"time"
)

// Request asks that a database starts from one of its kept copies. It is a file beside
// the database's record, which the writer reads: whoever asks only writes it, so
// nothing is moved while a server may work on it. No copy of the folder is removed,
// and no project of the site starts, as long as it is there.
//
// When it cannot be done, a second file has the same with the reason, until
// somebody asks again.
type Request struct {
	Folder string    `json:"-"`
	Copy   string    `json:"copy"`             // the kept copy's name
	At     time.Time `json:"at,omitzero"`      // when it was asked for, or when it failed
	Failed string    `json:"failed,omitempty"` // why it was not done
}

const (
	useName       = "use.json"
	useFailedName = "use-failed.json"
)

func usePath(site, folder, name string) string { return path.Join(Dir, site, folder, name) }

// AskUse writes u down, in the place of what became of an earlier one. It is
// durable once there is no error.
func AskUse(dataDir, site string, u Request) error {
	if !ValidKept(u.Copy) {
		return errNotKept(u.Copy)
	}
	root, err := open(dataDir, site, u.Folder)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := ownFolder(root, site, u.Folder); err != nil {
		return err
	}
	b, err := json.Marshal(Request{Copy: u.Copy, At: u.At})
	if err != nil {
		return err
	}
	if err := remove(root, usePath(site, u.Folder, useFailedName)); err != nil {
		return err
	}
	_, err = writeDurable(root, usePath(site, u.Folder, useName), append(b, '\n'))
	return err
}

// UseAsked reports whether somebody asked for a start from one of the folder's
// copies, also when it cannot be read from which.
func UseAsked(dataDir, site, folder string) (bool, error) {
	root, err := open(dataDir, site, folder)
	if err != nil {
		return false, err
	}
	defer root.Close()
	return lies(root, usePath(site, folder, useName))
}

// ListUses lists what is asked for a site, by folder. With an error it has what
// could be read.
func ListUses(dataDir, site string) ([]Request, error) { return listUses(dataDir, site, useName) }

// ListFailedUses lists what was asked for and could not be done, with the reason.
func ListFailedUses(dataDir, site string) ([]Request, error) {
	return listUses(dataDir, site, useFailedName)
}

func listUses(dataDir, site, name string) ([]Request, error) {
	root, err := open(dataDir, site)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	names, err := folders(root, path.Join(Dir, site), ValidFolder)
	errs := []error{err}
	var out []Request
	for _, folder := range names {
		b, there, err := readFile(root, usePath(site, folder, name))
		if err != nil {
			errs = append(errs, err)
			continue
		} else if !there {
			continue
		}
		var u Request
		if err := json.Unmarshal(b, &u); err != nil || !ValidKept(u.Copy) {
			errs = append(errs, fmt.Errorf("dbreplica: %s does not name a kept copy; without that file nobody has asked for one", usePath(site, folder, name)))
			continue
		}
		u.Folder = folder
		out = append(out, u)
	}
	return out, errors.Join(errs...)
}

// EndUse takes away what was asked for the folder: it is done, or cannot be, which
// u.Failed says then. After a cut the same call finishes it.
func EndUse(dataDir, site string, u Request) error {
	root, err := open(dataDir, site, u.Folder)
	if err != nil {
		return err
	}
	defer root.Close()
	return endUse(root, site, u)
}

func endUse(root *os.Root, site string, u Request) error {
	if u.Failed != "" {
		b, err := json.Marshal(u)
		if err != nil {
			return err
		}
		if _, err := writeDurable(root, usePath(site, u.Folder, useFailedName), append(b, '\n')); err != nil {
			return err
		}
	}
	return remove(root, usePath(site, u.Folder, useName))
}

// endUses ends everything that was asked for on this node, also what cannot be
// read. A record that cannot be read is none of its business. Nothing can have been
// asked for below Dir when that is a file: a node with such a folder starts all the
// same, and copies every database.
func endUses(root *os.Root, why string) error {
	if fi, err := root.Lstat(Dir); err == nil && fi.Mode().IsRegular() {
		return nil
	}
	sites, err := folders(root, Dir, ValidSite)
	errs := []error{err}
	for _, site := range sites {
		names, err := folders(root, path.Join(Dir, site), ValidFolder)
		errs = append(errs, err)
		for _, folder := range names {
			b, there, err := readFile(root, usePath(site, folder, useName))
			if err != nil || !there {
				errs = append(errs, err)
				continue
			}
			u := Request{Folder: folder}
			if json.Unmarshal(b, &u) == nil && ValidKept(u.Copy) {
				u.At, u.Failed = time.Now().UTC(), why
			}
			errs = append(errs, endUse(root, site, u))
		}
	}
	return errors.Join(errs...)
}

// TakeBack gives a kept copy the name again that a record can have in use, which is
// Kept.Data, and removes its note. Both are durable once there is no error; after
// one, or a crash, the same call finishes it. A copy that is at neither name is
// fs.ErrNotExist.
//
// The caller holds LockCopies, and a record names the copy already: nothing
// else keeps a folder of that name.
func TakeBack(dataDir, site, folder, name string) error {
	if !ValidKept(name) {
		return errNotKept(name)
	}
	root, err := open(dataDir, site, folder)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := ownFolder(root, site, folder); err != nil {
		return err
	}
	dir := path.Join(Dir, site, folder)
	from, to := path.Join(dir, name), path.Join(dir, dataOf(name))
	kept, err := isFolder(root, from)
	if err != nil {
		return err
	}
	used, err := lies(root, to)
	switch {
	case err != nil:
		return err
	case kept && used:
		return fmt.Errorf("dbreplica: %s/%s has a copy %s already", site, folder, dataOf(name))
	case !kept && !used:
		return &fs.PathError{Op: "rename", Path: from, Err: fs.ErrNotExist}
	case kept:
		if err := retry(func() error { return root.Rename(from, to) }); err != nil {
			return err
		}
	}
	if err := syncDir(root, dir); err != nil {
		return err
	}
	return remove(root, notePath(site, folder, name))
}
