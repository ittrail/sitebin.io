//go:build ee

package dbreplica

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
)

// NotHereDir lists the databases that are not in their sites' files here because
// the node left its cluster and had only replicas of them: one empty file
// <site>/<folder> for each. It lies outside nodeDir, so a new cluster made of
// the folder still has it, and every entry is a file of its own, so that the
// processes that add and drop entries never overwrite each other's.
//
// An empty file keeps the place of such a database in the site's files. An entry
// ends once that place is no empty file any more.
const NotHereDir = "cluster/not-here"

func notHerePath(site, folder string) string { return path.Join(NotHereDir, site, folder) }

// NoteNotHere adds a database to the list, durably.
func NoteNotHere(dataDir, site, folder string) error {
	root, err := open(dataDir, site, folder)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, dir := range []string{path.Dir(NotHereDir), NotHereDir, path.Join(NotHereDir, site)} {
		err := root.Mkdir(dir, 0o700)
		if err == nil {
			err = giveParentsOwner(root, dir)
		} else if errors.Is(err, fs.ErrExist) {
			err = nil
		}
		if err == nil {
			err = syncDir(root, path.Dir(dir))
		}
		if err != nil {
			return fmt.Errorf("dbreplica: %w", err)
		}
	}
	rel := notHerePath(site, folder)
	f, err := root.OpenFile(rel, os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("dbreplica: %w", err)
	}
	if err := errors.Join(fsync(f), f.Close(), giveParentsOwner(root, rel)); err != nil {
		return fmt.Errorf("dbreplica: %s: %w", rel, err)
	}
	return syncDir(root, path.Dir(rel))
}

// ListNotHere is the whole list, by site. It changes nothing.
func ListNotHere(dataDir string) (map[string][]string, error) {
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	sites, err := folders(root, NotHereDir, ValidSite)
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, site := range sites {
		entries, err := readDir(root, path.Join(NotHereDir, site))
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if ValidFolder(e.Name()) {
				out[site] = append(out[site], e.Name())
			}
		}
	}
	return out, nil
}

// NotHere reports whether the list has the database and its place in the site's
// files is still the empty file. An entry whose place is anything else, or
// nothing, has ended, and is dropped. So ask only about a database that has no
// record: while a node leaves, the entry is there before the place is kept.
// Without the site's folder nobody can look, and the entry stays: the disk of the
// sites may be missing.
//
// An error means that nobody knows, and never that the database is here.
func NotHere(dataDir, site, folder string) (bool, error) {
	root, err := open(dataDir, site, folder)
	if err != nil {
		return false, err
	}
	defer root.Close()
	listed, err := lies(root, notHerePath(site, folder))
	if !listed || err != nil {
		return false, err
	}
	fi, err := root.Lstat(path.Join("sites", site, "files", folder))
	switch {
	case err == nil && fi.Mode().IsRegular() && fi.Size() == 0:
		return true, nil
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return true, fmt.Errorf("dbreplica: %w", err)
	case err != nil:
		if _, err := root.Lstat(path.Join("sites", site)); err != nil {
			return true, fmt.Errorf("dbreplica: %w", err)
		}
	}
	return false, DropNotHere(dataDir, site, folder)
}

// DropNotHere ends one entry; one that is not there is no error.
func DropNotHere(dataDir, site, folder string) error {
	root, err := open(dataDir, site, folder)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := remove(root, notHerePath(site, folder)); err != nil {
		return err
	}
	// The site's folder goes with its last entry.
	_ = root.Remove(path.Join(NotHereDir, site))
	return nil
}

// DropNotHereSite ends the entries of a site.
func DropNotHereSite(dataDir, site string) error {
	root, err := open(dataDir, site)
	if err != nil {
		return err
	}
	defer root.Close()
	return removeTree(root, path.Join(NotHereDir, site))
}

// ForgetNotHere ends the whole list, durably: a folder that joins a cluster gets
// its files from the writer.
func ForgetNotHere(dataDir string) error {
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return err
	}
	defer root.Close()
	return removeTree(root, NotHereDir)
}

func removeTree(root *os.Root, rel string) error {
	there, err := present(root, rel, func() error { _, err := root.Lstat(rel); return err })
	if !there {
		return err
	}
	if err := retry(func() error { return root.RemoveAll(rel) }); err != nil {
		return fmt.Errorf("dbreplica: %w", err)
	}
	return syncDir(root, path.Dir(rel))
}
