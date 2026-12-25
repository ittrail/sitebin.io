package main

import (
	"archive/tar"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ittrail/sitebin.io/internal/dbdump"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/termtext"
)

const databasesUsage = `usage: sitebin databases dump     write a dump of every container project's database to <data>/db-dumps
       sitebin databases clear    remove them`

// databases is `sitebin databases`, for a backup made by another tool than
// `sitebin backup`: dump before it reads the data directory, clear after.
// Like backup, dump reads only SITEBIN_DATA_DIR, and a cluster's follower
// refuses it; clear removes files of this node alone, on any node. What was
// dumped, and why a database was not, goes to log.
//
// A database whose dump takes longer than it may is dumped by the nightly
// `sitebin backup` alone: this command may run every hour.
//
// Both begin with what earlier runs left, those that still run included: that
// tool copies whatever lies there, and a dump belongs to one backup only.
func databases(args []string, log io.Writer) error {
	if len(args) != 1 || (args[0] != "dump" && args[0] != "clear") {
		return ext.ErrUsage
	}
	root := dataDirFromEnv()
	dir := filepath.Join(root, dbdump.Dir)
	if err := clearDumps(root); err != nil || args[0] == "clear" {
		return err
	}
	return gated(root, log, func(ext.CLIWrites) error {
		built, done := dumpInto(root, hostDumpPrefix, false, log)
		defer done()
		if built == "" {
			return nil
		}
		if err := os.WriteFile(filepath.Join(built, dbdump.RunName(time.Now())), nil, 0o600); err != nil {
			return err
		}
		if err := giveToServer(root, built); err != nil {
			fmt.Fprintln(log, "databases: the dumps keep their owner:", termtext.Line(err.Error()))
		}
		// Another tool may take the disk as it is: a dump, or the time that
		// tells an old one from this one, must not lack there.
		if err := dbdump.Sync(built); err != nil {
			return err
		}
		if err := os.Rename(built, dir); err != nil {
			return err
		}
		return dbdump.Sync(root)
	})
}

// hostDumpPrefix starts the name of the folder below <data>/tmp that
// `databases dump` builds in: clear knows it from a `sitebin backup`'s.
const hostDumpPrefix = dbdump.TempPrefix + "dump-"

// clearDumps removes the dumps of every `databases dump`, also of one that
// still runs. That one's folder is renamed first, so nothing it does from
// then on finds it: a client that stopped waiting for it, as a script with a
// time limit does, does not end it.
func clearDumps(root string) error {
	tmp := filepath.Join(root, "tmp")
	entries, err := os.ReadDir(tmp)
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	errs := []error{err}
	for _, e := range entries {
		run, ok := strings.CutPrefix(e.Name(), hostDumpPrefix)
		if !ok {
			continue
		}
		gone := filepath.Join(tmp, dbdump.TempPrefix+"gone-"+run)
		if err := os.Rename(filepath.Join(tmp, e.Name()), gone); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
			continue
		}
		errs = append(errs, os.RemoveAll(gone))
	}
	// Last: until its folder was gone, that run could still put its dumps here.
	return errors.Join(append(errs, os.RemoveAll(filepath.Join(root, dbdump.Dir)))...)
}

// dumpForBackup dumps the databases for `sitebin backup`; see dumpInto.
func dumpForBackup(root string, log io.Writer) (dir string, done func()) {
	return dumpInto(root, dbdump.TempPrefix, true, log)
}

// dumpInto dumps the container projects' databases into a folder of its own
// below <data>/tmp, its name beginning with prefix; for slow see
// ext.DatabaseDumper. It answers "" when there is nothing: a build that runs
// no projects, no project with a database, or a failure, which costs the
// backup the dumps and nothing else. done removes the folder.
func dumpInto(root, prefix string, slow bool, log io.Writer) (dir string, done func()) {
	done = func() {}
	p, ok := ext.Get()
	if !ok {
		return "", done
	}
	d, ok := p.(ext.DatabaseDumper)
	if !ok {
		return "", done
	}
	tmp := filepath.Join(root, "tmp")
	err := os.MkdirAll(tmp, 0o755)
	if err == nil {
		dir, err = os.MkdirTemp(tmp, prefix)
	}
	if err == nil {
		err = giveToServer(root, dir)
	}
	if err != nil {
		if dir != "" {
			os.RemoveAll(dir)
		}
		fmt.Fprintln(log, "databases: no dumps, their files are copied as they are:", termtext.Line(err.Error()))
		return "", done
	}
	done = func() { os.RemoveAll(dir) }
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := d.DumpDatabases(ctx, root, dir, slow, log); err != nil {
		fmt.Fprintln(log, "databases: not every one has a dump, the others' files are copied as they are:", termtext.Line(err.Error()))
	}
	if left, err := os.ReadDir(dir); err != nil || len(left) == 0 {
		done()
		return "", func() {}
	}
	if err := giveToServer(root, dir); err != nil {
		fmt.Fprintln(log, "databases: the dumps keep their owner:", termtext.Line(err.Error()))
	}
	return dir, done
}

// giveToServer gives <data>/tmp and what is in dir to the data directory's
// owner when root runs the backup: the server stages uploads in tmp, and
// removes dumps that were left behind.
func giveToServer(root, dir string) error {
	owner := ownerOf(root)
	if owner == nil || os.Geteuid() != 0 {
		return nil
	}
	return errors.Join(os.Lchown(filepath.Dir(dir), owner[0], owner[1]),
		filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			return os.Lchown(p, owner[0], owner[1])
		}))
}

// addDumps archives the dumps in dir under dbdump.Dir: a restore finds them
// first, and a reader of the archive's listing sees them at once.
//
// Only the archive's own errors end the backup, as with a repository
// (addRepo). A dump that cannot be read costs this backup that dump: it is
// named and counted as skipped, and the archive says that the database's
// files are all it holds.
func (a *archiver) addDumps(dir string) error {
	r, err := os.OpenRoot(dir)
	if err != nil {
		a.skip(dbdump.Dir, err)
		return nil
	}
	defer r.Close()
	sites, err := a.addDumpFolder(r, ".")
	if err != nil {
		return err
	}
	for _, s := range sites {
		if !s.IsDir() {
			continue
		}
		files, err := a.addDumpFolder(r, s.Name())
		if err != nil {
			return err
		}
		for _, f := range files {
			if d, ok := dbdump.ParseName(f.Name()); ok {
				if err := a.addDump(r, s.Name(), d); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// addDumpFolder archives the folder name of r and answers what is in it,
// nothing when it cannot be read.
func (a *archiver) addDumpFolder(r *os.Root, name string) ([]fs.DirEntry, error) {
	rel := path.Join(dbdump.Dir, name)
	list, err := fs.ReadDir(r.FS(), name)
	var info fs.FileInfo
	if err == nil {
		info, err = r.Lstat(name)
	}
	if err != nil {
		a.skip(rel, err)
		return nil, nil
	}
	if _, err := a.write(rel, info, "", nil); err != nil {
		return nil, fmt.Errorf("back up %s: %w", rel, err)
	}
	return list, nil
}

// addDump archives the entry d of the folder site of r: a dump, or a marker,
// whose name is all there is to it. A dump that cannot be read leaves a marker.
func (a *archiver) addDump(r *os.Root, site string, d dbdump.Entry) error {
	rel := path.Join(dbdump.Dir, site, d.Name())
	var info fs.FileInfo
	f, err := openForBackup(r, site+"/"+d.Name())
	if err == nil {
		defer f.Close()
		if info, err = f.Stat(); err == nil && !info.Mode().IsRegular() {
			err = errors.New("not a file")
		}
	}
	if err == nil {
		return a.writeDump(rel, info, f)
	}
	if d.Reason == "" {
		a.skip(rel, err)
		d.Reason = dbdump.ReasonFailed
		rel = path.Join(dbdump.Dir, site, d.Name())
	}
	if err := a.tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: rel, Mode: 0o600, ModTime: time.Now()}); err != nil {
		return fmt.Errorf("back up %s: %w", rel, err)
	}
	a.count++
	return nil
}

// writeDump archives a dump. When reading it breaks off, part of it is in the
// archive already: the rest is filled up, and a restore finds that it does not
// end as a whole dump does.
func (a *archiver) writeDump(rel string, info fs.FileInfo, content io.Reader) error {
	src := &repoSource{r: content}
	short, err := a.write(rel, info, "", src)
	if err != nil {
		return fmt.Errorf("back up %s: %w", rel, err)
	}
	if short {
		a.skip(rel, fmt.Sprintf("only part of it is in the archive, and a restore will not use it (%v)",
			cmp.Or(src.err, errors.New("it became shorter"))))
	}
	return nil
}
