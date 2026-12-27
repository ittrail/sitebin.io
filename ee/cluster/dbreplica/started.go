//go:build ee

package dbreplica

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
)

const (
	// DatabasesDir has what this node keeps for the databases it runs itself,
	// one folder per site and in it one per database folder. It is a slash path
	// relative to the data directory.
	DatabasesDir = nodeDir + "/databases"
	startedName  = "started"
	// siteStartedName lies beside a site's folders, and is the name of none.
	siteStartedName = ".started"
	// checkedPath is a file beside the sites' folders.
	checkedPath = DatabasesDir + "/checked.json"
)

// Checked says that a node which an emergency made the writer has looked, before
// it answered anybody, for the databases it lacks, and has noted each down in a
// record. That is done once: later nobody can tell a database that was never
// here from one that is just being made, or put back.
type Checked struct {
	Epoch uint64 `json:"epoch"` // the one that began with it
	// Open are the sites of which it could not be told, or not be noted down.
	// Each has the root folders of its files that were not empty then, and those
	// with a record of their own: any other database of the site was not here.
	Open map[string][]string `json:"open,omitempty"`
}

// SaveChecked writes the note, durably.
func SaveChecked(dataDir string, c Checked) error {
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return err
	}
	defer root.Close()
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	_, err = writeDurable(root, checkedPath, b)
	return err
}

// LoadChecked reads the note; ok is false when there is none.
func LoadChecked(dataDir string) (c Checked, ok bool, err error) {
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return Checked{}, false, err
	}
	defer root.Close()
	var b []byte
	ok, err = present(root, checkedPath, func() (err error) {
		b, err = root.ReadFile(checkedPath)
		return err
	})
	if !ok {
		return Checked{}, false, err
	}
	if err = json.Unmarshal(b, &c); err == nil && c.Epoch == 0 {
		err = errors.New("it names no epoch")
	}
	if err != nil {
		return Checked{}, false, fmt.Errorf("dbreplica: %s: %w", checkedPath, err)
	}
	return c, true, nil
}

func startedPath(site, folder string) string {
	return path.Join(DatabasesDir, site, folder, startedName)
}

// SetStarted notes that the database in this folder was started here since the
// node became the writer, or that an operator said that it may be. From then on
// an empty folder is what its owner made of it, and not a copy that is missing
// here. The note is durable once SetStarted returned no error; write it before
// the start, or a crash in between leaves a database nobody vouches for.
func SetStarted(dataDir, site, folder string) error {
	root, err := open(dataDir, site, folder)
	if err != nil {
		return err
	}
	defer root.Close()
	_, err = writeDurable(root, startedPath(site, folder), nil)
	return err
}

// Started reports whether SetStarted noted the database.
func Started(dataDir, site, folder string) (bool, error) {
	root, err := open(dataDir, site, folder)
	if err != nil {
		return false, err
	}
	defer root.Close()
	return lies(root, startedPath(site, folder))
}

func siteStartedPath(site string) string { return path.Join(DatabasesDir, site, siteStartedName) }

// SetSiteStarted is SetStarted for all databases of a site at once, for a site
// whose databases are not known here: an operator said that each may start with
// what the site's files have.
func SetSiteStarted(dataDir, site string) error {
	root, err := open(dataDir, site)
	if err != nil {
		return err
	}
	defer root.Close()
	_, err = writeDurable(root, siteStartedPath(site), nil)
	return err
}

// SiteStarted reports whether SetSiteStarted noted the site.
func SiteStarted(dataDir, site string) (bool, error) {
	root, err := open(dataDir, site)
	if err != nil {
		return false, err
	}
	defer root.Close()
	return lies(root, siteStartedPath(site))
}

// ClearStarted removes every note of SetStarted, SetSiteStarted and SaveChecked,
// every Note and every events.sql, ends what AskUse wrote down, and does nothing
// else: a node that starts as a follower has started no database as the writer,
// and the ones it noted something about are no longer the ones it has. It goes on
// after an error; what it could not remove is in the error it returns.
func ClearStarted(dataDir string) error {
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return err
	}
	defer root.Close()
	sites, err := folders(root, DatabasesDir, ValidSite)
	errs := []error{err, remove(root, checkedPath), endUses(root, "this node was started as a follower, or from a backup, before it was done")}
	for _, site := range sites {
		names, err := folders(root, path.Join(DatabasesDir, site), ValidFolder)
		errs = append(errs, err, remove(root, siteStartedPath(site)))
		for _, folder := range names {
			errs = append(errs, remove(root, startedPath(site, folder)), remove(root, eventsPath(site, folder)))
			for _, n := range allNotes {
				errs = append(errs, remove(root, databaseNotePath(site, folder, n)))
			}
		}
	}
	return errors.Join(errs...)
}
