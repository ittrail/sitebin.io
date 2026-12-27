// Package dbdump names the dumps of container projects' databases: where a
// backup finds them, where a restore puts them, and what their file names say.
//
// A backup copies a database's files while the server writes them. Beside
// that copy it holds, per database, a dump the server itself made: one
// moment, complete. A restore loads the dump instead of trusting the copy.
package dbdump

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ittrail/sitebin.io/internal/fsx"
)

const (
	// Dir is the folder of a snapshot, and of the data directory while a
	// backup reads it, that holds the dumps: <Dir>/<view id>/<Entry.Name>.
	Dir = "db-dumps"
	// PendingDir is the folder of the data directory that holds the dumps a
	// restore brought back, until the project next starts and its databases
	// are rebuilt from them: <PendingDir>/<view id>/<Entry.Name>.
	PendingDir = "db-restore"
	// TempPrefix starts the name of every folder below <data>/tmp that dumps
	// are built or received in.
	TempPrefix = "db-"
)

// Kinds are the database engines a dump can be of.
var Kinds = []string{"mysql", "postgres"}

// ReasonStopped is the one reason that costs nothing: the project did not
// run, so its files were at rest and the copy of them is a good one.
const ReasonStopped = "stopped"

// ReasonOutdated is a dump that is older than the files beside it: an earlier
// backup left it behind, and this one copied it.
const ReasonOutdated = "outdated"

// ReasonIncomplete is a dump that does not end as a whole one does.
const ReasonIncomplete = "incomplete"

// ReasonRestored is a project that has not started since a restore brought its
// files back and whose dump is not used, or not here: it is stopped, and still
// its files are the ones that were copied while it was running.
const ReasonRestored = "restored"

// ReasonFailed is a dump that could not be made, or not be read afterwards.
const ReasonFailed = "failed"

// MaxLag is how much later than the end of its run a dump's site may have
// changed: for as long, a tool that reads the data directory may take to get
// from the dumps to the site's files. It is less than an hour, or the dumps an
// hourly backup left behind would pass for the next one's.
const MaxLag = 45 * time.Minute

const runPrefix = "run-"

// RunName names the empty file in Dir that says when the dumps beside it were
// whole. Only dumps for another tool's backup have one: that tool copies
// whatever lies in Dir. `sitebin backup` archives the dumps it just made.
func RunName(at time.Time) string { return runPrefix + strconv.FormatInt(at.Unix(), 10) }

// ParseRun is the time a RunName names.
func ParseRun(name string) (time.Time, bool) {
	digits, ok := strings.CutPrefix(name, runPrefix)
	if !ok {
		return time.Time{}, false
	}
	n, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || n <= 0 || RunName(time.Unix(n, 0)) != name {
		return time.Time{}, false
	}
	return time.Unix(n, 0), true
}

// Outdated reports whether dumps whose run ended at run are too old for a
// site whose newest file is from newest. A zero run is that of a backup that
// made its dumps itself.
func Outdated(run, newest time.Time) bool { return !run.IsZero() && newest.Sub(run) > MaxLag }

// Entry is what a snapshot holds of one database besides its files.
type Entry struct {
	Service string // the compose service
	Kind    string // mysql or postgres
	// Reason says why there is no dump; "" means there is one.
	Reason string
}

var nameRe = regexp.MustCompile(`\A([a-z][a-z0-9-]{0,31})\.(mysql|postgres)\.(?:sql|none-([a-z][a-z-]{0,31}))\z`)

// Name is the entry's file name. The kind and the reason are part of it, so a
// listing of an archive tells them without reading a file.
func (e Entry) Name() string {
	if e.Reason != "" {
		return e.Service + "." + e.Kind + ".none-" + e.Reason
	}
	return e.Service + "." + e.Kind + ".sql"
}

// ParseName is the entry a file name stands for.
func ParseName(name string) (Entry, bool) {
	m := nameRe.FindStringSubmatch(name)
	if m == nil {
		return Entry{}, false
	}
	return Entry{Service: m[1], Kind: m[2], Reason: m[3]}, true
}

// A note stands in PendingDir where a dump was that is not used after all. It
// holds what the site's owner is told, until the project's state says it.
const (
	noteSuffix = ".note"
	noteMax    = 2000
)

// NoteName is the file name of the note on e's dump.
func (e Entry) NoteName() string { return e.Service + "." + e.Kind + noteSuffix }

// ParseNote is the entry a note's file name stands for.
func ParseNote(name string) (Entry, bool) {
	base, ok := strings.CutSuffix(name, noteSuffix)
	if !ok {
		return Entry{}, false
	}
	return ParseName(base + ".sql")
}

// unusedMark stands in PendingDir between the name of a dump that is set aside,
// because the database that is there is the newer one, and since when it is.
const unusedMark = ".unused-"

// UnusedName is the name e's dump gets when it is set aside at at.
func (e Entry) UnusedName(at time.Time) string {
	return e.Name() + unusedMark + strconv.FormatInt(at.Unix(), 10)
}

// ParseUnused is since when the dump of that file name is set aside.
func ParseUnused(name string) (time.Time, bool) {
	dump, digits, _ := strings.Cut(name, unusedMark)
	e, ok := ParseName(dump)
	n, err := strconv.ParseInt(digits, 10, 64)
	if at := time.Unix(n, 0); ok && e.Reason == "" && err == nil && n > 0 && e.UnusedName(at) == name {
		return at, true
	}
	return time.Time{}, false
}

// WriteNote leaves the note on e's dump in dir, whole or not at all.
func WriteNote(dir string, e Entry, text string) error {
	p := filepath.Join(dir, e.NoteName())
	f, err := os.OpenFile(p+".partial", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(text[:min(len(text), noteMax)])
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		os.Remove(p + ".partial")
		return err
	}
	return os.Rename(p+".partial", p)
}

// ReadNote answers the note on e's dump in dir.
func ReadNote(dir string, e Entry) (string, error) {
	f, err := os.Open(filepath.Join(dir, e.NoteName()))
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, noteMax))
	return string(b), err
}

var viewIDRe = regexp.MustCompile(`\A[a-z2-7]{26}\z`)

// HandOver moves the dumps a restore extracted into root (Dir) to where they
// wait for their projects' next start (PendingDir), and answers for how many
// sites. Whatever waited there before is dropped: it belongs to files the
// restore replaced. A dump that is older than its site's files (Outdated) is
// not used, and a note waits in its place, as for a database the backup has no
// dump of (Note): newest is when the newest file of each site was last written,
// by view ID, as the archive says (the restored files themselves are of now).
// It runs with the server stopped, or on a tree no server uses yet.
func HandOver(root string, newest map[string]time.Time) (int, error) {
	from, to := filepath.Join(root, Dir), filepath.Join(root, PendingDir)
	r, err := os.OpenRoot(root)
	if err != nil {
		return 0, err
	}
	defer r.Close()
	// A rebuild that ended may have left folders there a container wrote.
	if err := fsx.RemoveAll(r, PendingDir); err != nil {
		return 0, err
	}
	sites, err := os.ReadDir(from)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var run time.Time
	for _, e := range sites {
		if at, ok := ParseRun(e.Name()); ok && (run.IsZero() || at.Before(run)) {
			run = at
		}
	}
	n, waits := 0, false
	for _, s := range sites {
		if !s.IsDir() || !viewIDRe.MatchString(s.Name()) {
			continue
		}
		if _, err := os.Lstat(filepath.Join(root, "sites", s.Name(), "meta.json")); err != nil {
			continue // a site the snapshot does not hold
		}
		entries, err := os.ReadDir(filepath.Join(from, s.Name()))
		if err != nil {
			return n, err
		}
		moved, noted := false, false
		for _, e := range entries {
			d, ok := ParseName(e.Name())
			if ok && d.Reason == "" && Outdated(run, newest[s.Name()]) {
				d.Reason = ReasonOutdated
			}
			if !ok || d.Reason == ReasonStopped || !e.Type().IsRegular() {
				continue
			}
			if err := os.MkdirAll(filepath.Join(to, s.Name()), 0o700); err != nil {
				return n, err
			}
			if d.Reason != "" {
				if err := WriteNote(filepath.Join(to, s.Name()), d, d.Note()); err != nil {
					return n, err
				}
				noted = true
				continue
			}
			dst := filepath.Join(to, s.Name(), e.Name())
			if err := os.Rename(filepath.Join(from, s.Name(), e.Name()), dst); err != nil {
				return n, fmt.Errorf("hand over the dump of %s: %w", s.Name(), err)
			}
			// Its time says when it came back: a project that started after
			// it has moved on (the runtime compares).
			now := time.Now()
			if err := errors.Join(os.Chtimes(dst, now, now), Sync(dst)); err != nil {
				return n, err
			}
			moved = true
		}
		if moved {
			n++
		}
		if moved || noted {
			waits = true
			if err := Sync(filepath.Join(to, s.Name())); err != nil {
				return n, err
			}
		}
	}
	if err := os.RemoveAll(from); err != nil || !waits {
		return n, err
	}
	return n, errors.Join(Sync(to), Sync(root))
}

// Sync makes the file or folder p last through a power loss, or a snapshot of
// the disk taken now: a file's bytes and time, a folder's names. A dump counts
// as there from its name on, so its bytes go first. It is a variable for
// tests, which ask what had its name already when it was called.
var Sync = func(p string) error {
	fi, err := os.Stat(p)
	if err != nil {
		return err
	}
	flag := os.O_RDONLY
	if runtime.GOOS == "windows" {
		if fi.IsDir() {
			return nil // it has no such call
		}
		flag = os.O_WRONLY // which FlushFileBuffers needs
	}
	f, err := os.OpenFile(p, flag, 0)
	if err != nil {
		return err
	}
	err = f.Sync()
	if fi.IsDir() && (errors.Is(err, syscall.EINVAL) || errors.Is(err, errors.ErrUnsupported)) {
		err = nil // a file system that syncs no folders
	}
	return errors.Join(err, f.Close())
}

// SameTime reports whether a dump's time, as its file has it, is at, the one
// the site's settings name it with: not every file system keeps the fraction
// of a second.
func SameTime(file, at time.Time) bool { return file.Unix() == at.Unix() }

// MissingNote is what the owner reads of a database that has a consistent
// copy to come and none on the node the project starts on: it stayed on the
// cluster's former writer, the restore broke off before it was in place, or
// the site ran no containers for a while.
func MissingNote(service string) string {
	return "the database of " + service + " runs on the files the backup copied while it was running, because no consistent copy of it is on this server; if the version has one, restore the version again"
}

// NoCopyNote is what the owner reads of a database the restored backup has no
// dump of.
func NoCopyNote(service string) string {
	return "the database of " + service + " runs on the files the backup copied while it was running: the backup has no consistent copy of it"
}

// Note is what the owner is told of a database a restored backup has no dump
// of, for the reason e names. "" is nothing: its files were at rest.
func (e Entry) Note() string {
	switch e.Reason {
	case "", ReasonStopped:
		return ""
	case ReasonOutdated:
		return OutdatedNote(e.Service)
	}
	return NoCopyNote(e.Service)
}

// OutdatedNote is what the owner of a site is told whose dump is Outdated.
func OutdatedNote(service string) string {
	return "the backup's consistent copy of the database of " + service + " is from an earlier time than its files, so it was not used: the database runs on the files the backup copied while it was running"
}
