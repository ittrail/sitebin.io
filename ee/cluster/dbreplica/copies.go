//go:build ee

package dbreplica

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"
)

// MakeCopy makes an empty folder for a new copy of a database and answers its
// name. No record names it, and no copy beside it, in use or not, has or had its
// number. It belongs to this process's user, whom the servers on it run as.
func MakeCopy(dataDir, site, folder string) (data string, err error) {
	root, err := open(dataDir, site, folder)
	if err != nil {
		return "", err
	}
	defer root.Close()
	if err := ownFolder(root, site, folder); err != nil {
		return "", err
	}
	dir := path.Join(Dir, site, folder)
	if err := makeDir(root, dir); err != nil {
		return "", err
	}
	entries, err := readDir(root, dir)
	if err != nil {
		return "", err
	}
	for range 100 {
		var b [4]byte
		rand.Read(b[:])
		number := hex.EncodeToString(b[:])
		if slices.ContainsFunc(entries, func(e fs.DirEntry) bool { return strings.Contains(e.Name(), number) }) {
			continue
		}
		data = dataPrefix + number
		if err := root.Mkdir(path.Join(dir, data), 0o700); err != nil {
			return "", err
		}
		return data, syncDir(root, dir)
	}
	return "", fmt.Errorf("dbreplica: %s/%s has no name left for a copy", site, folder)
}

// RemoveCopy removes a copy that the record of its database does not name, or an
// empty file that keeps the place of one. While the record names it, or cannot be
// read, that is an error. After a removal that was cut the rest is still such a
// copy. One that is not there is no error.
//
// The caller knows that the record on disk is the one a power loss leaves.
func RemoveCopy(dataDir, site, folder, data string) error {
	if !dataRe.MatchString(data) {
		return fmt.Errorf("dbreplica: %q does not name a copy", data)
	}
	root, err := open(dataDir, site, folder)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := ownFolder(root, site, folder); err != nil {
		return err
	}
	r, found, err := load(root, site, folder)
	if err != nil {
		return err
	}
	if found && (r.Data == data || r.Old == data) {
		return fmt.Errorf("dbreplica: the record of %s/%s names %s", site, folder, data)
	}
	dir := path.Join(Dir, site, folder)
	if err := retry(func() error { return root.RemoveAll(path.Join(dir, data)) }); err != nil {
		return err
	}
	if err := syncDir(root, dir); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// ListUnnamed lists the copies of a site's databases, by folder, that the record
// beside them does not name, or that have none beside them. An empty file that
// keeps the place of one is among them. A folder whose record cannot be read is
// left out, and an error.
func ListUnnamed(dataDir, site string) (map[string][]string, error) {
	root, err := open(dataDir, site)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	names, err := folders(root, path.Join(Dir, site), ValidFolder)
	errs := []error{err}
	out := map[string][]string{}
	for _, folder := range names {
		if err := ownFolder(root, site, folder); err != nil {
			errs = append(errs, err)
			continue
		}
		r, _, err := load(root, site, folder)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		entries, err := readDir(root, path.Join(Dir, site, folder))
		errs = append(errs, err)
		for _, e := range entries {
			name := e.Name()
			if !dataRe.MatchString(name) || name == r.Data || name == r.Old {
				continue
			}
			if !e.IsDir() {
				if fi, err := e.Info(); err != nil || !fi.Mode().IsRegular() || fi.Size() > 0 {
					continue // nobody knows what it is
				}
			}
			out[folder] = append(out[folder], name)
		}
		slices.Sort(out[folder])
	}
	return out, errors.Join(errs...)
}

// asidePrefix is before a number made from what a record that was set aside says.
const asidePrefix = recordName + ".unreadable-"

// SetAside keeps a record that says nothing valid (ErrInvalid), under a name of
// its own beside it, and answers that name. The record stays too, until the next
// Save. What cannot be read at all is an error, as is a record that is valid or
// not there. The same record has the same name each time.
func SetAside(dataDir, site, folder string) (name string, err error) {
	root, err := open(dataDir, site, folder)
	if err != nil {
		return "", err
	}
	defer root.Close()
	rel := recordPath(site, folder)
	var b []byte
	there, err := present(root, rel, func() (err error) {
		b, err = root.ReadFile(rel)
		return err
	})
	if err != nil {
		return "", err
	}
	if _, bad := parse(b, folder); !there || bad == nil {
		return "", fmt.Errorf("dbreplica: %s is not set aside: it is valid, or not there", rel)
	}
	sum := sha256.Sum256(b)
	name = asidePrefix + hex.EncodeToString(sum[:4])
	_, err = writeDurable(root, path.Join(path.Dir(rel), name), b)
	return name, err
}

// ListAside lists the records of a database that were set aside, by name.
func ListAside(dataDir, site, folder string) ([]string, error) {
	root, err := open(dataDir, site, folder)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	entries, err := readDir(root, path.Join(Dir, site, folder))
	var names []string
	for _, e := range entries {
		if number, ok := strings.CutPrefix(e.Name(), asidePrefix); ok && !strings.Contains(number, ".") && e.Type().IsRegular() {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	return names, err
}
