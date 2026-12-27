//go:build ee

package dbreplica

import (
	"fmt"
	"path"
)

// The events of a database that a replica became. On a replica the server has
// switched off each event it got from its primary, and only its init file can
// switch one on again without making itself the definer. So a take-over writes the
// statements for it into events.sql, and WriteAccount joins them to the init file
// of every start until they are seen to have worked.

func eventsPath(site, folder string) string { return path.Join(databasePath(site, folder), eventsName) }

// WriteEvents puts sql in the place of the statements that go into a database's
// init file after the account, in one step. It is durable once there is no error.
// Each statement is one line, as each comment is.
func WriteEvents(dataDir, site, folder string, sql []byte) error {
	root, err := open(dataDir, site, folder)
	if err != nil {
		return err
	}
	defer root.Close()
	_, err = writeDurable(root, eventsPath(site, folder), sql)
	return err
}

// TakeOverMark is a file in the data folder of a replica that a take-over makes the
// database of its site. It goes with the folder wherever that goes, and a restore,
// a dump or the site's owner who puts another database there leaves none. MySQL
// passes over a file that it does not know.
const TakeOverMark = ".sitebin-takeover"

// MarkCopy writes text into the TakeOverMark of the copy data, "d-<8 hex>", which
// is in use. It is durable once there is no error. A folder of that name goes:
// no database has one, and it would keep the copy from being used for good.
func MarkCopy(dataDir, site, folder, data, text string) error {
	if !dataRe.MatchString(data) {
		return fmt.Errorf("dbreplica: %q does not name a copy", data)
	}
	root, err := open(dataDir, site, folder)
	if err != nil {
		return err
	}
	defer root.Close()
	rel := path.Join(Dir, site, folder, data)
	if there, err := isFolder(root, rel); err != nil {
		return err
	} else if !there {
		return fmt.Errorf("dbreplica: %s/%s has no copy %s", site, folder, data)
	}
	mark := path.Join(rel, TakeOverMark)
	if fi, err := root.Lstat(mark); err == nil && fi.IsDir() {
		if err := retry(func() error { return root.RemoveAll(mark) }); err != nil {
			return err
		}
	}
	_, err = writeDurable(root, mark, []byte(text))
	return err
}

// ReadEvents answers what WriteEvents wrote, and whether it is there.
func ReadEvents(dataDir, site, folder string) (sql []byte, there bool, err error) {
	root, err := open(dataDir, site, folder)
	if err != nil {
		return nil, false, err
	}
	defer root.Close()
	return readFile(root, eventsPath(site, folder))
}

// EndEvents ends them once they have done their work: from now on a server that is
// started again, by the Engine too, runs the init file without them, so that an
// event its owner switches off stays off. A database without an init file gets
// none.
//
// The init file comes first. After a cut the statements are still there, and
// whoever ends them looks again.
func EndEvents(dataDir, site, folder, password string) error {
	root, err := open(dataDir, site, folder)
	if err != nil {
		return err
	}
	defer root.Close()
	if _, there, err := readFile(root, path.Join(databasePath(site, folder), accountName)); err != nil {
		return err
	} else if there {
		if err := writeAccount(root, site, folder, password, nil); err != nil {
			return err
		}
	}
	return remove(root, eventsPath(site, folder))
}

// RemoveEvents takes them away; none is no error. An init file that has them
// already keeps them until the next WriteAccount.
func RemoveEvents(dataDir, site, folder string) error {
	root, err := open(dataDir, site, folder)
	if err != nil {
		return err
	}
	defer root.Close()
	return remove(root, eventsPath(site, folder))
}

// UnnoteKept removes the note of a kept copy that did not come to be: nothing was
// moved to its name. It touches nothing but the note.
func UnnoteKept(dataDir, site, folder, name string) error {
	if !ValidKept(name) {
		return errNotKept(name)
	}
	root, err := open(dataDir, site, folder)
	if err != nil {
		return err
	}
	defer root.Close()
	return remove(root, notePath(site, folder, name))
}
