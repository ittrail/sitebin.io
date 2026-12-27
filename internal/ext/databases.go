package ext

import (
	"context"
	"io"
	"time"
)

// DatabaseDumper is implemented by a Provider that runs container projects
// and can have their databases write a dump of themselves. OPTIONAL, like
// ContainerProvider: without it a backup holds the databases' files alone,
// copied while they run.
//
// DumpDatabases runs in a command's own process, on a Provider that was
// never initialised. It creates the folder into and writes there, per
// database of every container site in dataDir, <view id>/<name>, the name one
// of package dbdump's: a whole dump, or an empty file whose name says why
// there is none. It bounds its own time, and writes a line per database to
// log, never one with a password or with text from a container. An error is
// about the run; what it wrote before is good.
//
// slow also tries the databases whose last dump ran into its time limit.
// Without it they are left out for a day: each run would cost their server
// that time, and bring no dump.
type DatabaseDumper interface {
	DumpDatabases(ctx context.Context, dataDir, into string, slow bool, log io.Writer) error
}

// PendingDatabase is a database's dump that a restore brought back and that
// waits for the site's project to start: the runtime rebuilds the database
// from it before anything of the project runs.
type PendingDatabase struct {
	Service string
	Kind    string // mysql or postgres
	Path    string // the dump, relative to the data directory, with slashes
	Bytes   int64
	At      time.Time // when the restore brought it back
	// Note stands for a dump that is not used after all: what the site's
	// owner is told. There is no dump then, and At is when it was given up.
	Note string
}

// DatabaseFolder is where a database keeps its data: the folder Folder of
// the site's files, and in it the folder Sub ("" for Folder itself).
type DatabaseFolder struct {
	Folder, Sub string
	// Keep names the files the rebuilt folder takes over from the old one:
	// base names, or patterns of path.Match. Only small regular files are.
	Keep []string
	// Drop names files that must not be in the rebuilt folder when the
	// server starts on it.
	Drop []string
}

// DatabaseRestores is implemented by a SiteService that keeps the dumps a
// restore brought back. OPTIONAL: the runtime asserts it, and without it a
// project starts on its files as they are.
//
// The runtime calls these under its own lock of the site, with nothing of
// the project running.
type DatabaseRestores interface {
	// PendingDatabases are the site's, by service.
	PendingDatabases(viewID string) ([]PendingDatabase, error)
	// NewDatabaseFolder makes an empty folder outside the site's files for
	// the rebuilt database and answers its path relative to the data
	// directory. It first puts right what an interrupted swap left.
	NewDatabaseFolder(viewID, service string, f DatabaseFolder) (string, error)
	// SwapDatabaseFolder puts the rebuilt folder in the place of f, removes
	// what was there, and then the dump: the database is restored.
	SwapDatabaseFolder(viewID, service string, f DatabaseFolder) error
	// GiveUpDatabase drops the dump: the project starts on the files it has.
	// note takes the dump's place, for the start that says so, however many
	// tries it needs.
	GiveUpDatabase(viewID, service, note string) error
	// SetAsideDatabase does the same for a dump that may hold what the
	// database that is there has lost: it is kept out of use for up to 30
	// days, as one of the service's newest two. kept is its path relative to
	// the data directory.
	SetAsideDatabase(viewID, service, note string) (kept string, err error)
	// ForgetDatabaseNotes removes the site's notes: its state says them now.
	ForgetDatabaseNotes(viewID string) error
}
