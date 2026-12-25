//go:build ee

package dbexec

import (
	"bytes"
	"context"
	"io"
	"os"
)

// Dump writes a complete copy of the database server to out as SQL: every
// database, with its users and their rights, views, routines, triggers and
// events. It answers how many bytes it wrote.
//
// Each database is read as of one moment, while others write to it: a
// repeatable-read transaction over all of MySQL's InnoDB tables, one snapshot
// per database for Postgres. Two things wait for it. A MySQL table of another
// engine (MyISAM) has no snapshots: it is read whole under its own read lock,
// which holds up its writers, and it may be a little newer than the rest. And
// a change of a table's structure waits for the end of the dump, with every
// later query on that table behind it.
//
// A dump of an unchanged database is the same bytes again, which is what
// keeps it small in a deduplicating backup. The binary log and the GTID
// history are not part of it.
//
// An error means out holds nothing of use.
func (d DB) Dump(ctx context.Context, out io.Writer, o Options) (int64, error) {
	tool, args := "mysqldump", mysqlDumpArgs
	if d.Kind == Postgres {
		tool, args = "pg_dumpall", postgresDumpArgs
	}
	t := &tail{max: trailerWindow}
	n, err := d.Tool(ctx, tool, args, io.MultiWriter(out, t), o)
	if err != nil {
		return n, err
	}
	if !complete(d.Kind, t.b) {
		return n, &Error{Reason: ReasonIncomplete, Exit: 0}
	}
	return n, nil
}

var mysqlDumpArgs = []string{
	"--all-databases", "--single-transaction", "--quick",
	"--routines", "--events", "--triggers",
	// GTIDs would make mysqldump lock every table for its first moment, and
	// a server without them refuses the dump.
	"--set-gtid-purged=OFF",
	"--skip-dump-date", "--max-allowed-packet=1G", "--default-character-set=utf8mb4",
}

var postgresDumpArgs = []string{"-w"}

// The lines a complete dump ends with.
const (
	mysqlTrailer    = "\n-- Dump completed"
	postgresTrailer = "\n-- PostgreSQL database cluster dump complete"
)

// trailerWindow is how far from its end a complete dump holds its last line.
const trailerWindow = 512

// Complete reports whether the dump of kind in the file p ends as a complete
// one does. The clients cannot tell: they load an empty dump, or one cut
// after a statement, without an error.
func Complete(kind Kind, p string) (bool, error) {
	f, err := os.Open(p)
	if err != nil {
		return false, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return false, err
	}
	b, err := io.ReadAll(io.NewSectionReader(f, max(0, fi.Size()-trailerWindow), trailerWindow))
	return err == nil && complete(kind, b), err
}

// complete is Complete for a dump's last trailerWindow bytes.
func complete(kind Kind, end []byte) bool {
	if kind == Postgres {
		return bytes.Contains(end, []byte(postgresTrailer))
	}
	return bytes.Contains(end, []byte(mysqlTrailer))
}

// tail keeps the last max bytes written to it.
type tail struct {
	max int
	b   []byte
}

func (t *tail) Write(p []byte) (int, error) {
	if len(p) >= t.max {
		t.b = append(t.b[:0], p[len(p)-t.max:]...)
		return len(p), nil
	}
	t.b = append(t.b, p...)
	if over := len(t.b) - t.max; over > 0 {
		t.b = append(t.b[:0], t.b[over:]...)
	}
	return len(p), nil
}
