//go:build ee

package dbreplica

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"runtime"
	"strconv"
	"strings"
)

// accountName is InitFile's name, and eventsName that of the statements that
// go into it after the account.
const (
	accountName = "account.sql"
	eventsName  = "events.sql"
)

// Note is a file with one word or none that a node keeps for a database it
// runs, beside the database's init file.
type Note string

const (
	// LacksNothing and LacksUnknown are words of NoteNotApplied without a number.
	// The first is there only while a take-over goes on.
	LacksNothing = "0 0"
	LacksUnknown = "unknown 0"
)

// LacksText is what NoteNotApplied, or Kept.Lacks, says of a database, to go on
// after its name; "" when it lacks nothing.
func LacksText(note string) string {
	if note == LacksUnknown {
		return "may lack the last changes of the node it ran on before"
	}
	count, limit, _ := strings.Cut(note, " ")
	n, err := strconv.ParseUint(count, 10, 64)
	if err != nil || n == 0 {
		return ""
	}
	what := fmt.Sprintf("lacks the last %d transactions of the node it ran on before", n)
	if n == 1 {
		what = "lacks the last transaction of the node it ran on before"
	}
	if mb, err := strconv.Atoi(limit); err == nil && mb > 0 {
		what += fmt.Sprintf(": its server reached its memory limit of %d MB", mb)
	}
	return what
}

const (
	// NoteNoReplica is there while something in the database itself keeps it
	// from having a replica. It says the Reason.
	NoteNoReplica Note = "no-replica"
	// NoteRefused says with which settings the server did not start, and when.
	NoteRefused Note = "refused"
	// NoteWithoutSettings is there once the database was started without the
	// settings, or when nobody can say that it was not. What was written then
	// has no place in the history a replica follows, so that history has to
	// begin again. With a word in it, only the silence of the server is why:
	// it is the start of the container that the silence began with.
	NoteWithoutSettings Note = "without-settings"
	// NoteNotApplied is there from a take-over that could not apply everything
	// the replica had received until the project's next start has said so. It has
	// how many transactions are missing, or "unknown", and the memory limit in MB
	// that its server was ended at, or 0.
	NoteNotApplied Note = "not-applied"
	// NoteEventsOff names, as JSON, the events that a take-over did not switch on
	// although they may have been on: each as EventName has it. It goes once none
	// of them is as the replica had it.
	NoteEventsOff Note = "events-off"
)

// allNotes are the notes a node drops that starts as a follower.
var allNotes = []Note{NoteNoReplica, NoteRefused, NoteWithoutSettings, NoteNotApplied, NoteEventsOff}

func databasePath(site, folder string) string { return path.Join(DatabasesDir, site, folder) }

func databaseNotePath(site, folder string, n Note) string {
	return path.Join(databasePath(site, folder), string(n))
}

// WriteAccount puts the init file of a database into place, with what
// events.sql beside it holds after the account, and returns the slash path of
// the folder it is in, relative to the data directory: that folder is what the
// database's container has at /etc/sitebin. Only the owner of the file can read
// it, which is also who the container runs as.
func WriteAccount(dataDir, site, folder, password string) (dir string, err error) {
	root, err := open(dataDir, site, folder)
	if err != nil {
		return "", err
	}
	defer root.Close()
	events, _, err := readFile(root, eventsPath(site, folder))
	if err != nil {
		return "", err
	}
	return databasePath(site, folder), writeAccount(root, site, folder, password, events)
}

func writeAccount(root *os.Root, site, folder, password string, events []byte) error {
	dir, sql := databasePath(site, folder), []byte(AccountSQL(password))
	mode := os.FileMode(0o400)
	if runtime.GOOS == "windows" {
		mode = 0o600 // there a file that is read-only cannot be replaced
	}
	if _, err := writeDurableAs(root, path.Join(dir, accountName), append(sql, events...), mode); err != nil {
		// The error names the file, never what is in it.
		return fmt.Errorf("dbreplica: write the account's file: %w", err)
	}
	return nil
}

// AccountIs reports whether the init file of a database sets this password. An
// error, or a file that is not there, says nothing about it.
func AccountIs(dataDir, site, folder, password string) (is bool, err error) {
	root, err := open(dataDir, site, folder)
	if err != nil {
		return false, err
	}
	defer root.Close()
	b, there, err := readFile(root, path.Join(databasePath(site, folder), accountName))
	if err == nil && !there {
		err = fs.ErrNotExist
	}
	return err == nil && strings.Contains(string(b), " BY '"+password+"' "), err
}

// RemoveAccount removes the init file of a database that is started without it.
func RemoveAccount(dataDir, site, folder string) error {
	root, err := open(dataDir, site, folder)
	if err != nil {
		return err
	}
	defer root.Close()
	return remove(root, path.Join(databasePath(site, folder), accountName))
}

func readFile(root *os.Root, rel string) (b []byte, there bool, err error) {
	there, err = present(root, rel, func() (err error) {
		b, err = root.ReadFile(rel)
		return err
	})
	return b, there, err
}

// SetNote leaves a note, in the place of one that is there. It is durable once
// SetNote returned no error.
func SetNote(dataDir, site, folder string, n Note, text string) error {
	root, err := open(dataDir, site, folder)
	if err != nil {
		return err
	}
	defer root.Close()
	_, err = writeDurable(root, databaseNotePath(site, folder, n), []byte(text))
	return err
}

// ReadNote answers what a note says, and whether it is there.
func ReadNote(dataDir, site, folder string, n Note) (text string, there bool, err error) {
	root, err := open(dataDir, site, folder)
	if err != nil {
		return "", false, err
	}
	defer root.Close()
	b, there, err := readFile(root, databaseNotePath(site, folder, n))
	return string(b), there, err
}

// ClearNote takes a note away; one that is not there is no error.
func ClearNote(dataDir, site, folder string, n Note) error {
	root, err := open(dataDir, site, folder)
	if err != nil {
		return err
	}
	defer root.Close()
	return remove(root, databaseNotePath(site, folder, n))
}

// ForgetRefusals takes back that databases of a site did not start with the
// settings. Each gets them again at its next start.
func ForgetRefusals(dataDir, site string) error {
	root, err := open(dataDir, site)
	if err != nil {
		return err
	}
	defer root.Close()
	names, err := folders(root, path.Join(DatabasesDir, site), ValidFolder)
	errs := []error{err}
	for _, folder := range names {
		errs = append(errs, remove(root, databaseNotePath(site, folder, NoteRefused)))
	}
	return errors.Join(errs...)
}

// DatabaseSites are the sites this node keeps something for, sorted.
func DatabaseSites(dataDir string) ([]string, error) {
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return folders(root, DatabasesDir, ValidSite)
}

// RemoveDatabases removes everything this node keeps for the databases of a
// site it runs, and the site's entries of NotHereDir: the site is gone. The
// databases themselves lie elsewhere.
func RemoveDatabases(dataDir, site string) error {
	root, err := open(dataDir, site)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := DropNotHereSite(dataDir, site); err != nil {
		return err
	}
	rel := path.Join(DatabasesDir, site)
	if err := retry(func() error { return root.RemoveAll(rel) }); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("dbreplica: %w", err)
	}
	return nil
}
