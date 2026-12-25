package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/ittrail/sitebin.io/internal/dbdump"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/termtext"
)

// errWithoutFiles says that the backup was written to its end and that the
// files of a site are missing from it. Nothing can be read of such a site, and
// nobody but its owner or the operator can change that, so it must not cost
// the backup of every other. Nor may the backup pass for a whole one: whoever
// keeps only the last good one would lose the site's files with it.
var errWithoutFiles = errors.New("it does not hold the files of every site; keep the last backup that does")

// errNotAllRestored says that a restore went through the archive to its end and
// that something of a site is missing: nothing in one site ends the restore of
// the others.
var errNotAllRestored = errors.New("not everything of every site could be restored, see the warnings")

// backupExit is the exit code of `sitebin backup` and `sitebin restore`: 0 for
// a whole one, 3 for one that errWithoutFiles or errNotAllRestored is about, 1
// for none.
func backupExit(err error) int {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, errWithoutFiles), errors.Is(err, errNotAllRestored):
		return 3
	}
	return 1
}

// backup writes a gzip-compressed tar of the data directory SITEBIN_DATA_DIR
// names (else /data) to outPath; like restore it reads nothing else of the
// configuration. Only a cluster's writer backs up: the CLI write gate
// refuses on a follower before anything is read or written, and on the
// writer the backup mark the backup wrote is handed to the running server.
func backup(outPath string) error {
	root := dataDirFromEnv()
	return gated(root, os.Stderr, func(w ext.CLIWrites) error {
		dumps, done := dumpForBackup(root, os.Stderr)
		defer done()
		err := backupWith(root, outPath, dumps)
		if err != nil && !errors.Is(err, errWithoutFiles) {
			return err
		}
		if w.Observe != nil {
			w.Observe(store.UnitBackupMark, true)
		}
		return err
	})
}

// restore extracts a backup into the data directory. The CLI write gate
// refuses on a cluster follower (and on a node waiting to resume) before
// anything is touched. On the writer nothing is observed: a restore runs
// with the server stopped, keeps the node's cluster folder and marks the
// folder restored (restoreData), and the server's next start begins anew,
// which makes every follower reconcile fully.
func restore(inPath string) error {
	root := dataDirFromEnv()
	return gated(root, os.Stderr, func(ext.CLIWrites) error { return restoreData(root, inPath) })
}

// openForBackup opens the file name of root for reading, never blocking on a
// FIFO where the platform can (see openInRoot). Swappable so a test can change
// a file between the walk listing it and the backup reading it.
var openForBackup = openInRoot

// openContent is openForBackup for the files a site holds.
var openContent = fsx.Entry.Open

// afterDirCheck, when set, runs after an entry was checked to be a directory
// and before the walk reads it — the window a test uses to swap it.
var afterDirCheck func(rel string)

// inFlight reports whether rel (slash-separated, relative to the data root)
// is an upload in progress rather than data: tmp/ (the zip spool and replace
// staging) and a site's .replace-* commit directory — directly in the site
// folder, never a user's own folder of that name inside files/. They change
// under the walk, and a restore could do nothing with them. So do the dumps
// of databases: a backup brings its own (backupWith), and those that wait for
// a project's start are carried on by them.
func inFlight(rel string, isDir bool) bool {
	if rel == "tmp" || rel == dbdump.Dir || rel == dbdump.PendingDir {
		return true
	}
	return isDir && strings.HasPrefix(path.Base(rel), ".replace-") && path.Dir(path.Dir(rel)) == "sites"
}

// isAnalyticsSalts reports whether rel (slash-separated) is the analytics
// salts' folder, <data>/analytics/salts. It is never archived: a salt must
// be gone two days after its date, so that nobody can tie that day's
// visitor ids to anyone again, and a backup is kept longer than that.
func isAnalyticsSalts(rel string) bool { return rel == "analytics/salts" }

// isBackupMark reports whether rel is the last backup's note, or its temp
// file: an archive never carries it, so a restore claims no backup.
func isBackupMark(rel string) bool {
	return rel == store.BackupMarkFile || (!strings.Contains(rel, "/") && strings.HasPrefix(rel, ".backup-last-"))
}

// countingWriter counts the bytes that reach w, the archive's size, and the
// time w took for them. err is why w took no more: only then is a backup's
// trouble the archive's own.
type countingWriter struct {
	w    io.Writer
	n    int64
	took time.Duration
	err  error
}

func (c *countingWriter) Write(p []byte) (int, error) {
	start := time.Now()
	n, err := c.w.Write(p)
	c.took += time.Since(start)
	c.n += int64(n)
	if err != nil {
		c.err = err
	}
	return n, err
}

// inSiteContent reports whether rel (slash-separated) lies inside a site's
// files/ — content its owner, or a container, controls.
func inSiteContent(rel string) bool {
	parts := strings.SplitN(rel, "/", 4)
	return len(parts) == 4 && parts[0] == "sites" && parts[2] == "files"
}

// siteOf is the site that the entry rel (slash-separated) belongs to, its own
// folder included; "" for what is the instance's.
func siteOf(rel string) string {
	if parts := strings.SplitN(rel, "/", 3); len(parts) > 1 && parts[0] == "sites" {
		return parts[1]
	}
	return ""
}

// isSiteFilesDir reports whether rel is a site's files/ directory itself.
func isSiteFilesDir(rel string) bool {
	parts := strings.Split(rel, "/")
	return len(parts) == 3 && parts[0] == "sites" && parts[2] == "files"
}

// backupData writes a gzip-compressed tar of root to outPath (or stdout when
// empty/"-"). Symlinks (the edit/domain indexes) are preserved. Uploads in
// flight are left out, and so is a cluster node's own folder but for
// cluster/id (clusterLeftOut); a file that disappears while the walk runs —
// a temp file renamed into place — is skipped rather than failing the
// backup.
//
// No site ends the backup, whatever is wrong with it (archiver.lost): only the
// archive's own errors and those of the instance's own files do. What is left
// out is named, and when a site's files are not all there the error is
// errWithoutFiles: the archive is written to its end and lacks them.
//
// Everything is read through an os.Root of the data directory, and each
// site's files/ by way of the folders that were listed (fsx.WalkEntries).
// Containers write into files/ while the backup runs and can swap any directory
// or file there for a link at any moment, also in the gap between the walk
// checking an entry and reading it. What is read is the entry that was listed,
// so such a link leads nowhere: neither into another site nor to the instance's
// secrets.
func backupData(root, outPath string) error { return backupWith(root, outPath, "") }

// backupWith is backupData with the databases' dumps in the folder dumps ("",
// none), archived first and under dbdump.Dir.
func backupWith(root, outPath, dumps string) error {
	// Before outPath is touched: it may name the last good backup.
	if err := store.CheckSites(root); err != nil {
		return err
	}
	var w io.Writer = os.Stdout
	var out *os.File
	skipRel := ""
	if outPath != "" && outPath != "-" {
		f, err := os.Create(outPath)
		if err != nil {
			return err
		}
		defer f.Close()
		w, out = f, f
		// skip the backup file itself if written inside the data dir
		absRoot, err1 := filepath.Abs(root)
		absOut, err2 := filepath.Abs(outPath)
		if err1 == nil && err2 == nil {
			if rel, err := filepath.Rel(absRoot, absOut); err == nil &&
				rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				skipRel = filepath.ToSlash(rel)
			}
		}
	}
	cw := &countingWriter{w: w}
	gz := gzip.NewWriter(cw)
	defer gz.Close()
	tw := tar.NewWriter(gz)
	defer tw.Close()

	dataRoot, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer dataRoot.Close()
	a := &archiver{root: root, tw: tw, out: cw}
	if dumps != "" {
		if err := a.addDumps(dumps); err != nil {
			return err
		}
	}
	err = fs.WalkDir(dataRoot.FS(), ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if p != "." && errors.Is(walkErr, fs.ErrNotExist) {
				return nil // vanished between being listed and being read
			}
			return a.lost(p, walkErr)
		}
		if p == "." || p == skipRel || p == a.settings {
			return nil
		}
		if inFlight(p, d.IsDir()) || isAnalyticsSalts(p) || isBackupMark(p) || clusterLeftOut(p) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() && isSiteFilesDir(p) {
			// Its settings first: the files in the archive are then of the owner
			// they name, or of a later one, never of one before.
			settings, n := path.Dir(p)+"/meta.json", a.count
			if err := a.add(dataRoot, settings, false); err != nil {
				return err
			}
			if a.count > n {
				a.settings = settings
			}
			if err := a.addSiteContent(dataRoot, p); err != nil {
				return err
			}
			return fs.SkipDir
		}
		if d.IsDir() && isRepoDir(p) {
			if err := a.addRepo(dataRoot, p); err != nil {
				return err
			}
			return fs.SkipDir
		}
		return a.add(dataRoot, p, d.IsDir())
	})
	if err != nil {
		return err
	}
	// Closed here, not only deferred: the archive is complete only once the
	// tar trailer and the gzip footer are written, and one that is not must
	// fail.
	if err := tw.Close(); err != nil {
		return err
	}
	if err := gz.Close(); err != nil {
		return err
	}
	if out != nil {
		if err := out.Close(); err != nil {
			return err
		}
	}
	fmt.Fprintf(os.Stderr, "backed up %d entries from %s (%d skipped)\n", a.count, root, a.skipped)
	mark := store.BackupMark{At: time.Now().UTC(), Entries: a.count, Skipped: a.skipped, Bytes: cw.n, NoFiles: a.noFiles, NoRepository: a.noRepo}
	last, _, _ := store.ReadBackupMark(root) // unreadable: every gap is a new one
	mark.CountFrom(last)
	name := func(gaps []store.BackupGap, without string) {
		for _, m := range gaps {
			what := without
			if m.Since.Before(mark.At) {
				what = "AGAIN " + what + ", in no backup since " + m.Since.Format("2006-01-02 15:04 UTC")
			}
			fmt.Fprintf(os.Stderr, "sites/%s is in this backup %s: %s\n", termtext.Line(m.Site), what, termtext.Line(m.Why))
		}
	}
	name(mark.NoRepository, "without its Git repository")
	name(mark.NoFiles, "without its files")
	// The operator's health view shows the last complete backup. A note that
	// cannot be written costs the view, never the backup.
	if err := store.WriteBackupMark(root, mark); err != nil {
		fmt.Fprintln(os.Stderr, "could not note the backup for the health view:", err)
	}
	if len(mark.NoFiles) > 0 {
		return errWithoutFiles
	}
	return nil
}

// archiver writes entries into the tar stream.
type archiver struct {
	root    string // the data directory, which link targets must stay under
	tw      *tar.Writer
	out     *countingWriter // where tw's stream ends
	count   int
	skipped int
	noFiles []store.BackupGap
	noRepo  []store.BackupGap
	head    [64 << 10]byte // the start of the file that is archived

	settings string      // the meta.json that was archived before its turn
	site     *siteBounds // of the site whose content is archived; else nil
}

// skip reports an entry left out of the archive and counts it; the count is
// on the backup's last line.
func (a *archiver) skip(rel string, why any) {
	a.skipped++
	if a.site != nil {
		if a.site.skips++; a.site.skips > siteSkips {
			return
		}
	}
	skipped(rel, why)
}

// skipped names an entry a backup or a restore leaves out, and says why. Its
// name is whatever a container or an archive says, and as long as they like.
func skipped(rel string, why any) {
	fmt.Fprintf(os.Stderr, "skipped %s: %s\n", termtext.Short(rel, 1000), termtext.Short(fmt.Sprint(why), 1000))
}

// skipRepo is skip for a site's whole repository. The operator learns of it by
// name, not only as a number: the archive looks complete without it.
func (a *archiver) skipRepo(rel, why string) {
	a.skip(rel, why+", so the archive holds this site without its Git repository")
	a.noRepo = append(a.noRepo, store.BackupGap{Site: path.Base(path.Dir(rel)), Why: why})
}

// noteFiles notes that the archive lacks files of a site, once for each. Those
// of a site that was deleted and could not be removed yet are nobody's loss.
func (a *archiver) noteFiles(site, why string) {
	if n := len(a.noFiles); n > 0 && a.noFiles[n-1].Site == site || store.SiteDeleted(filepath.Join(a.root, "sites", site)) {
		return
	}
	a.noFiles = append(a.noFiles, store.BackupGap{Site: site, Why: why})
}

// lost is the answer to an error that costs the backup the entry rel. A site's
// entry is left out and named, for one site never ends the backup of the
// others; any other error than one its app can cause (ofTheApp) is noted too.
// An error with the instance's own files ends the backup, and so does whatever
// went wrong when the archive itself could not be written.
func (a *archiver) lost(rel string, err error) error {
	if a.out != nil && a.out.err != nil {
		return fmt.Errorf("write the archive: %w", a.out.err)
	}
	site := siteOf(rel)
	if site == "" {
		return fmt.Errorf("back up %s: %w", rel, err)
	}
	a.skip(rel, err)
	switch own := strings.TrimPrefix(rel, "sites/"+site); {
	case inSiteContent(rel):
		if !ofTheApp(err) {
			a.noteFiles(site, "not all of them could be read ("+fsx.Kinds(err)+")")
		}
	case own == "":
		a.noteFiles(site, "its folder could not be read ("+fsx.Kinds(err)+")")
	default:
		a.noteFiles(site, own[1:]+" could not be read ("+fsx.Kinds(err)+")")
	}
	return nil
}

// ofTheApp reports whether err, met in a site's files, is what its app made of
// the entry: closed it, put something else in its place, or nested it without
// end.
func ofTheApp(err error) bool {
	for _, e := range []error{fs.ErrPermission, fsx.ErrNotRegular, fsx.ErrChanged, fsx.ErrNotDir, fsx.ErrTooDeep} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

// openToRead opens the folder name of r, which has to let its files be read.
func openToRead(r *os.Root, name string) (*os.Root, error) {
	dir, err := r.OpenRoot(name) // needs read
	if err != nil {
		return nil, err
	}
	if _, err := dir.Lstat("."); err != nil { // needs search
		dir.Close()
		return nil, err
	}
	return dir, nil
}

// addSiteContent archives a site's files/, the directory rel of dataRoot, by way
// of its own folders (see backupData). What a container did in it (a folder
// swapped for a link or a pipe, one it made unreadable) is reported and
// skipped, because one site cannot stop the backup of every other. When it is
// files/ itself that cannot be read, or the folder in it that the File viewer
// keeps a site's files in, from the start or from some moment of the walk on,
// the backup says at its end that these are missing (noteFiles).
func (a *archiver) addSiteContent(dataRoot *os.Root, rel string) error {
	if err := a.add(dataRoot, rel, true); err != nil {
		if err == fs.SkipDir {
			return nil
		}
		return err
	}
	site := siteOf(rel)
	siteRoot, err := openToRead(dataRoot, rel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		a.skip(rel, "it could not be read, so the archive holds this site without its files: "+err.Error())
		a.noteFiles(site, "they could not be read ("+fsx.Kinds(err)+")")
		return nil
	}
	defer siteRoot.Close()
	a.site = newSiteBounds(a.out)
	defer func() {
		if n := a.site.skips - siteSkips; n > 0 {
			fmt.Fprintf(os.Stderr, "skipped %d more in %s\n", n, rel)
		}
		a.site = nil
	}()
	kept := "." // the folder with the site's files
	if mode, err := store.SiteMode(filepath.Join(a.root, "sites", site)); err == nil && mode == store.ModeViewer {
		kept = "_raw"
	}
	var closed error // why the walk could not read that folder to its end
	skipped := a.skipped
	err = fsx.WalkEntries(siteRoot, siteNames, func(e fsx.Entry) error {
		name := rel + "/" + e.Path
		if err := a.site.name(name); err != nil {
			return err
		}
		return a.put(contentEntry(name, e), e.Info.IsDir())
	}, func(p string, walkErr error) error {
		if p == "." || p == kept && errors.Is(walkErr, fs.ErrPermission) {
			closed = walkErr
		}
		if now, err := siteRoot.Lstat(p); p != "." && (err != nil || !now.IsDir()) {
			// Swapped for something else since it was listed, which has an
			// error of its own only on unix.
			a.skip(path.Join(rel, p), walkErr)
			return nil
		}
		return a.lost(path.Join(rel, p), walkErr)
	})
	switch {
	case errors.Is(err, fsx.ErrTooMany):
		err = fmt.Errorf("they are more than %d files and folders", siteNames)
		fallthrough
	case errors.Is(err, errRestTooMuch), errors.Is(err, errRestTooLong):
		a.skip(rel, "the rest of the site's files is not in the archive: "+err.Error())
		a.noteFiles(site, "not all of them were read: "+err.Error())
	case err != nil:
		return err
	}
	if closed == nil && a.skipped > skipped {
		// Closed while the walk was in the last of its folders, it shows only
		// in what was skipped there.
		dir, err := openToRead(siteRoot, kept)
		if err == nil {
			dir.Close()
		} else if errors.Is(err, fs.ErrPermission) {
			closed = err
		}
	}
	if closed != nil {
		a.noteFiles(site, "they could not all be read ("+fsx.Kinds(closed)+")")
	}
	return nil
}

// entry is one path to archive: what it was when it was looked at, and how to
// read it. open opens the very file that info is of: something else in its
// place is fsx.ErrNotRegular or fsx.ErrChanged. again looks at what has the
// entry's name by now.
type entry struct {
	rel      string // its slash path in the archive
	info     fs.FileInfo
	readlink func() (string, error)
	open     func() (*os.File, fs.FileInfo, error)
	again    func() (entry, error)
}

// contentEntry is the entry e of a site's files, called rel in the archive.
func contentEntry(rel string, e fsx.Entry) entry {
	return entry{
		rel: rel, info: e.Info, readlink: e.Readlink,
		open: func() (*os.File, fs.FileInfo, error) { return openContent(e) },
		again: func() (entry, error) {
			now, err := e.Again()
			return contentEntry(rel, now), err
		},
	}
}

// add archives the entry rel of r. seenAsDir is what the walk's listing said;
// the entry is looked at afresh here.
func (a *archiver) add(r *os.Root, rel string, seenAsDir bool) error {
	e, err := lookAt(r, rel)
	if errors.Is(err, fs.ErrNotExist) {
		return skipOf(seenAsDir)
	}
	if err != nil {
		if err := a.lost(rel, err); err != nil {
			return err
		}
		return skipOf(seenAsDir)
	}
	return a.put(e, seenAsDir)
}

// lookAt is the entry rel of r as it is now.
func lookAt(r *os.Root, rel string) (entry, error) {
	info, err := r.Lstat(rel)
	return entry{
		rel: rel, info: info,
		readlink: func() (string, error) { return r.Readlink(rel) },
		open: func() (*os.File, fs.FileInfo, error) {
			f, err := openForBackup(r, rel)
			if err != nil {
				return nil, nil, err
			}
			opened, err := f.Stat()
			switch {
			case err != nil:
			case !opened.Mode().IsRegular():
				err = fsx.ErrNotRegular
			case !os.SameFile(info, opened):
				err = fsx.ErrChanged
			}
			if err != nil {
				f.Close()
				return nil, nil, err
			}
			return f, opened, nil
		},
		again: func() (entry, error) { return lookAt(r, rel) },
	}, err
}

// skipOf is a walk's answer to an entry that is left out. One the walk saw as
// a directory must be fs.SkipDir: the walk trusts its own listing and would
// otherwise still read it.
func skipOf(seenAsDir bool) error {
	if seenAsDir {
		return fs.SkipDir
	}
	return nil
}

// put archives e. When it is no directory although the walk saw one, the walk
// is told not to descend.
//
// A container site's folders are written by containers, which can leave
// sockets, pipes and links pointing anywhere. A socket would abort the whole
// archive (tar has no type for it), and a link out of the data root would make
// restore refuse the whole archive. Neither is content Sitebin manages, so
// both are left out, and said so.
func (a *archiver) put(e entry, seenAsDir bool) error {
	switch mode := e.info.Mode(); {
	case mode&os.ModeSymlink != 0:
		return a.putLink(e, seenAsDir)
	case mode.IsRegular():
		if err := a.putFile(e); err != nil {
			return err
		}
		return skipOf(seenAsDir)
	case !mode.IsDir():
		a.skip(e.rel, "not a file, directory or link")
		return skipOf(seenAsDir)
	}
	if _, err := a.write(e.rel, e.info, "", nil); err != nil {
		if err := a.lost(e.rel, err); err != nil {
			return err
		}
	}
	if seenAsDir && afterDirCheck != nil {
		afterDirCheck(e.rel)
	}
	return nil
}

func (a *archiver) putLink(e entry, seenAsDir bool) error {
	link, err := e.readlink()
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return skipOf(seenAsDir) // an index link removed with its site mid-walk
	case err != nil && inSiteContent(e.rel):
		a.skip(e.rel, err) // swapped for something else since it was a link
		return skipOf(seenAsDir)
	case err == nil:
		if err := linkStaysUnder(a.root, filepath.Join(a.root, filepath.FromSlash(e.rel)), link); err != nil {
			a.skip(e.rel, err)
			return skipOf(seenAsDir)
		}
		_, err = a.write(e.rel, e.info, link, nil)
	}
	if err != nil {
		if err := a.lost(e.rel, err); err != nil {
			return err
		}
	}
	return skipOf(seenAsDir)
}

// putFile archives the regular file e. It is opened, and its start read, before
// its header is written: if it has gone, cannot be read, or has been swapped
// for something else since it was looked at (a container can do that), it is
// left out, never followed and never waited on, instead of leaving a header
// without its content in the archive. The size comes from the open file.
func (a *archiver) putFile(e entry) error {
	f, info, err := a.openFile(e)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // gone since it was looked at
	}
	if err != nil {
		return a.lost(e.rel, err)
	}
	defer f.Close()
	if a.site != nil {
		if err := a.site.file(f, info); err != nil {
			a.skip(e.rel, err)
			a.noteFiles(siteOf(e.rel), "a file of it takes far more in an archive than on the disk")
			return nil
		}
	}
	n, err := io.ReadFull(f, a.head[:min(info.Size(), int64(len(a.head)))])
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return a.lost(e.rel, err)
	}
	src := &repoSource{r: io.MultiReader(bytes.NewReader(a.head[:n]), f)}
	short, err := a.write(e.rel, info, "", src)
	switch {
	case err != nil:
		return a.lost(e.rel, err)
	case src.err != nil:
		return a.lost(e.rel, fmt.Errorf("only its start is in the archive, the rest is zeros: %w", src.err))
	case short:
		fmt.Fprintf(os.Stderr, "%s shrank while it was read; its entry is zero-padded\n", termtext.Short(e.rel, 1000))
	}
	return nil
}

// openFile opens the file e. One that another process holds a lease on cannot
// be opened at once: the open asks the holder to give the lease up, which an
// honest one does in a moment, so it is tried again for a moment. Nor can one
// that another file took the place of since it was looked at, which is how
// Sitebin and many an app save a file: then it is the new one that is opened.
func (a *archiver) openFile(e entry) (*os.File, fs.FileInfo, error) {
	for leased, replaced := 0, 0; ; {
		f, info, err := e.open()
		switch {
		case errors.Is(err, syscall.EAGAIN) && leased < leaseTries:
			leased++
			time.Sleep(leasePause)
		case errors.Is(err, fsx.ErrChanged) && replaced < replacedTries:
			replaced++
			if e, err = e.again(); err != nil {
				return nil, nil, err
			}
		default:
			return f, info, err
		}
	}
}

// How often a file somebody holds a lease on is tried again, and after what
// time, and how often one that is replaced.
const (
	leaseTries    = 5
	leasePause    = 20 * time.Millisecond
	replacedTries = 10
)

// write writes the entry rel: its header, and a regular file's content. short
// is true when the content ended before the size the header promised.
func (a *archiver) write(rel string, info fs.FileInfo, link string, content io.Reader) (short bool, err error) {
	hdr, err := tar.FileInfoHeader(withOwner(info), "")
	if err != nil {
		return false, err
	}
	hdr.Name = rel
	if link != "" {
		hdr.Typeflag = tar.TypeSymlink
		hdr.Linkname = link
	}
	if err := a.tw.WriteHeader(hdr); err != nil {
		return false, err
	}
	if content != nil {
		if short, err = copyPadded(a.tw, content, hdr.Size); err != nil {
			return short, err
		}
	}
	a.count++
	return short, nil
}

// copyPadded copies exactly n bytes of r to w — the size the tar header
// already promised. A file that shrank after its size was read yields fewer;
// the rest is zero-filled so the archive stays well-formed (what GNU tar does),
// and short reports it. A file that grew is cut at n.
func copyPadded(w io.Writer, r io.Reader, n int64) (short bool, err error) {
	copied, err := io.CopyN(w, r, n)
	if err == io.EOF {
		if _, err := io.CopyN(w, zeroReader{}, n-copied); err != nil {
			return true, err
		}
		return true, nil
	}
	return false, err
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// linkStaysUnder refuses a symlink whose target, resolved from the link's own
// directory, leaves root: absolute targets and enough "..". A symlink inside
// the data dir only ever points at a sibling (the indexes point at
// ../sites/<id>), so nothing legitimate is lost.
func linkStaysUnder(root, link, linkname string) error {
	if filepath.IsAbs(linkname) || strings.HasPrefix(filepath.ToSlash(linkname), "/") {
		return fmt.Errorf("absolute link target %q", linkname)
	}
	resolved := filepath.Clean(filepath.Join(filepath.Dir(link), filepath.FromSlash(linkname)))
	rootClean := filepath.Clean(root)
	if resolved != rootClean && !strings.HasPrefix(resolved, rootClean+string(os.PathSeparator)) {
		return fmt.Errorf("link target %q escapes the data root", linkname)
	}
	return nil
}

// parentStaysUnder resolves the nearest existing ancestor of target through
// any symlinks and checks it is still under root, so a write can never be
// redirected outside by a link an earlier entry created.
func parentStaysUnder(root, target string) error {
	rootReal, err := filepath.EvalSymlinks(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // nothing exists yet, nothing can redirect
		}
		return err
	}
	dir := filepath.Dir(target)
	for {
		real, err := filepath.EvalSymlinks(dir)
		if err == nil {
			if real != rootReal && !strings.HasPrefix(real, rootReal+string(os.PathSeparator)) {
				return fmt.Errorf("parent %q resolves outside the data root", dir)
			}
			return nil
		}
		if !os.IsNotExist(err) {
			return err
		}
		next := filepath.Dir(dir)
		if next == dir {
			return nil
		}
		dir = next
	}
}

// landsAt is where the restore's target (a path below root, which resolves
// to rootReal) lands once the filesystem follows the links already in the
// tree, as a slash path below root: its nearest existing ancestor resolved,
// with the rest joined on. The target itself is not resolved: a link there
// is replaced, never written through.
func landsAt(root, rootReal, target string) (string, error) {
	dir, tail := filepath.Dir(filepath.Clean(target)), filepath.Base(target)
	for {
		real, err := filepath.EvalSymlinks(dir)
		if err == nil {
			rel, err := filepath.Rel(rootReal, filepath.Join(real, tail))
			if err != nil {
				return "", err
			}
			return filepath.ToSlash(rel), nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		next := filepath.Dir(dir)
		if next == dir {
			rel, err := filepath.Rel(filepath.Clean(root), target)
			if err != nil {
				return "", err
			}
			return filepath.ToSlash(rel), nil
		}
		dir, tail = next, filepath.Join(filepath.Base(dir), tail)
	}
}

// restoreData extracts a backup (from backupData, or a plain tar such as
// Borg's export-tar writes) into root. On a cluster member's folder the
// node's cluster folder stays as it is (KeepCluster), and the folder is
// marked restored (markRestoredMember) — also when the extraction failed
// part-way, since what it wrote is a change the journal does not hold. A
// restore that wrote nothing (an archive broken at its first read, an empty
// one) leaves a member's folder as it was, its journal and staged applies
// included.
func restoreData(root, inPath string) error {
	f, err := os.Open(inPath)
	if err != nil {
		return err
	}
	defer f.Close()
	member, err := holdsClusterState(root)
	if err != nil {
		return err
	}
	wrote, missing := false, false
	// Last, where they are seen, also when the restore stopped.
	var warnings []string
	defer func() {
		for _, w := range warnings {
			fmt.Fprintln(os.Stderr, termtext.Lines(w, ""))
		}
	}()
	n, err := restoreFrom(root, f, restoreOpts{KeepCluster: member, Wrote: &wrote, Missing: &missing, Warn: func(msg string) { warnings = append(warnings, msg) }})
	marked := member && wrote
	if marked {
		if merr := markRestoredMember(root, time.Now()); merr != nil {
			err = errors.Join(err, merr)
		}
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "restored %d entries into %s\n", n, root)
	if marked {
		fmt.Fprintf(os.Stderr, "kept this node's cluster folder and marked the folder restored (%s)\n", store.ClusterRestoredFile)
	}
	checkRestoredRepos(root, nil, func(msg string) { fmt.Fprintln(os.Stderr, msg) })
	if missing {
		return errNotAllRestored
	}
	return nil
}

// restoreOpts tunes restoreFrom.
type restoreOpts struct {
	// Owner, when set, is the uid and gid every restored entry is given: the
	// agent restores as root into a tree the container's user must own.
	Owner *[2]int
	// KeepCluster skips every entry of cluster/, cluster/id included: the
	// root is a cluster member's (it holds store.ClusterStateFile), whose
	// cluster folder stays as it is.
	KeepCluster bool
	// Wrote, when set, is set to true right before the restore first
	// changes the tree: a restore that fails before that (an archive
	// broken at its first read) changed nothing.
	Wrote *bool
	// Missing, when set, is set to true when something of a site could not be
	// restored. Warn has been told what.
	Missing *bool
	// Warn is told what the operator has to look at before the restored
	// tree is served.
	Warn func(msg string)
}

// skipsCluster reports whether the restore leaves the entry rel (slash
// path below the root) alone: clusterLeftOut, or all of cluster/ on a
// member.
func (o restoreOpts) skipsCluster(rel string) bool {
	if first, _, _ := strings.Cut(rel, "/"); o.KeepCluster && strings.EqualFold(first, store.ClusterDir) {
		return true
	}
	return clusterLeftOut(rel)
}

// clusterLeftOut reports whether rel (slash-separated, relative to the data
// root) lies below cluster/ and is not cluster/id. Those are the node's own
// files: the cluster's state, the CA and node keys, the peers and their
// fingerprints, the journal, the staging area, the inbox, the set-asides,
// the locks and the markers. They are what makes the folder this member of
// its cluster, never data. A backup leaves them out, and every restore
// skips them, so that no archive (also not one an older build made) can
// give a folder another node's identity. cluster/id is the installation's
// id, which a licence binds to: it travels as it did before cluster mode.
//
// The first segment is compared in any case, on every platform: on a
// case-insensitive file system CLUSTER/ is the same folder. Only the exact
// cluster/id passes.
func clusterLeftOut(rel string) bool {
	first, _, below := strings.Cut(rel, "/")
	return below && strings.EqualFold(first, store.ClusterDir) && rel != store.ClusterIDFile
}

// holdsClusterState reports whether the data folder root is a cluster
// member's: it holds store.ClusterStateFile. A folder that does not exist
// yet holds none; any other error is returned, never guessed.
func holdsClusterState(root string) (bool, error) {
	_, err := os.Lstat(filepath.Join(root, filepath.FromSlash(store.ClusterStateFile)))
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	}
	return false, err
}

// markRestoredMember finishes a restore onto a member's folder root, whose
// cluster folder the restore kept: it writes store.ClusterRestoredFile
// first, so that the node's next start as the writer begins a new epoch,
// then removes the node's journal and staging area. They record writes the
// restored data does not hold, and a journal of the epoch before the
// restore would otherwise be set aside whole at the node's next start as a
// follower.
func markRestoredMember(root string, now time.Time) error {
	if err := store.WriteClusterRestored(root, now); err != nil {
		return fmt.Errorf("mark the folder restored: %w", err)
	}
	for _, d := range []string{store.ClusterJournalDir, store.ClusterStagingDir} {
		if err := os.RemoveAll(filepath.Join(root, filepath.FromSlash(d))); err != nil {
			return fmt.Errorf("remove %s: %w", d, err)
		}
	}
	return nil
}

// dataDirFromEnv is the data directory the restore command writes into:
// SITEBIN_DATA_DIR, else /data. Nothing else of the configuration is read —
// a recovery on a fresh machine must not first reproduce the instance's
// settings.
func dataDirFromEnv() string {
	if v := os.Getenv("SITEBIN_DATA_DIR"); v != "" {
		return v
	}
	return "/data"
}

// restoreFrom extracts the tar stream r — gzip-compressed or plain, told
// apart by the gzip magic — into root and answers how many entries it wrote.
// A symlink pointing out of root is reported and skipped rather than failing
// the whole restore: an hourly archive can hold one a container made, which
// `sitebin backup` itself leaves out. No file is ever written through a link
// under its own name, and in a site's content none is written through a link
// anywhere on the way either: an entry takes the place of the link a container
// put there since, and lands in the site it belongs to (restoreDests). A hard
// link between two sites is left out. A site it wrote to that is not in
// container mode afterwards holds no links, pipes or sockets
// (store.PurgeRestored), also when the restore ended early. What was replaced
// or removed is summed up at the end.
//
// An entry of a site that cannot be written costs the site this entry
// (o.Missing): the restore goes on with the next one. It ends early for the
// archive's own errors, a full disk and the instance's own files.
//
// o.Warn is told of a site that could not be cleaned, and of each that was in
// container mode until now: what its app made is not in the archive, so it is
// still among the site's files.
//
// Entries of a node's cluster folder (o.skipsCluster) are skipped, judged by
// where they would land: whatever the spelling ("./cluster/…",
// "/cluster/…") and through the links already in the tree (landsAt). So is a
// hard link to one, and a regular entry replaces a link restored under its
// name rather than writing through it. Of cluster/ an archive restores
// cluster/id alone, and on a member nothing.
func restoreFrom(root string, r io.Reader, o restoreOpts) (count int, err error) {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return 0, err
	}
	own := func(p string) error {
		if o.Owner == nil {
			return nil
		}
		return os.Lchown(p, o.Owner[0], o.Owner[1])
	}
	if err := own(root); err != nil {
		return 0, err
	}
	br := bufio.NewReader(r)
	var in io.Reader = br
	if magic, err := br.Peek(2); err == nil && magic[0] == 0x1f && magic[1] == 0x8b {
		gz, err := gzip.NewReader(br)
		if err != nil {
			return 0, err
		}
		defer gz.Close()
		in = gz
	}
	tr := tar.NewReader(in)
	// Dumps that lie here are of another backup. Only this archive's own may
	// be handed over at the end.
	if err := os.RemoveAll(filepath.Join(root, dbdump.Dir)); err != nil {
		return 0, err
	}

	rootClean := filepath.Clean(root) + string(os.PathSeparator)
	rootReal, err := filepath.EvalSymlinks(root)
	if err != nil {
		return 0, err
	}
	dests := &restoreDests{root: root}
	var closed closedFolders
	// relOf is where an entry name lands, as a slash path below the root
	// ("." for the root itself).
	relOf := func(name string) string {
		rel, err := filepath.Rel(filepath.Clean(root), filepath.Join(root, filepath.FromSlash(name)))
		if err != nil {
			return name
		}
		return filepath.ToSlash(rel)
	}
	// wrote marks the first change to the tree, once its entry rel passed
	// every check (restoreOpts.Wrote), and the site it is in with the mode it
	// had before.
	sites := map[string]string{}
	wrote := func(rel string) {
		if o.Wrote != nil {
			*o.Wrote = true
		}
		if parts := strings.SplitN(rel, "/", 3); len(parts) > 1 && parts[0] == "sites" {
			if _, seen := sites[parts[1]]; !seen {
				sites[parts[1]], _ = store.SiteMode(filepath.Join(root, "sites", parts[1]))
			}
		}
	}
	newest := map[string]time.Time{} // of each site's files, by view ID
	clusterSkipped := 0
	buf := make([]byte, len(zeros))
	var special, removed, modes, lost restoreTally
	// miss is the answer to an error with the entry rel, whose name in the
	// archive is name.
	miss := func(rel, name string, err error) error {
		if siteOf(rel) == "" || endsRestore(err) {
			return fmt.Errorf("archive entry %q: %w", name, err)
		}
		lost.addWhy(rel, err)
		if o.Missing != nil {
			*o.Missing = true
		}
		return nil
	}
	defer func() {
		dests.Close()
		warn := func(format string, args ...any) {
			if o.Warn != nil {
				o.Warn(fmt.Sprintf(format, args...))
			}
		}
		var public []string
		for _, id := range slices.Sorted(maps.Keys(sites)) {
			site, dir := "sites/"+id, filepath.Join(root, "sites", id)
			if err := store.PurgeRestored(dir, func(name string) {
				removed.add(site + "/files/" + name)
			}); err != nil {
				// Quoted and cut: a container chose the names in it.
				warn("%s may still hold links, pipes or sockets a container made, look at it before it is served: %.300q", site, err.Error())
			}
			if mode, err := store.SiteMode(dir); err == nil && mode != store.ModeContainer && sites[id] == store.ModeContainer {
				public = append(public, "  "+site+"\n")
			}
		}
		if lost.total > 0 {
			var b strings.Builder
			lost.print(&b, "WARNING: files and folders of sites that could not be restored")
			if err == nil {
				b.WriteString("Everything else is restored.")
			}
			warn("%s", strings.TrimSuffix(b.String(), "\n"))
		}
		if len(public) > 0 {
			warn("WARNING: sites that were in container mode and are not any more: %d\n%s"+
				"The files their apps made (databases, keys, .env files) are still in them. They are publicly reachable at the sites' addresses and were not scanned. "+
				"Remove what is not for everybody before you start Sitebin.", len(public), strings.Join(public, ""))
		}
		dests.replaced.print(os.Stderr, "links, pipes, sockets, devices and files replaced by what the archive has in their place")
		modes.print(os.Stderr, "files and folders that have other permissions now than in the archive")
		special.print(os.Stderr, "pipes and devices in the archive, skipped")
		removed.print(os.Stderr, "links, pipes, sockets and devices removed from sites that are not in container mode")
		if clusterSkipped == 0 {
			return
		}
		why := "an archive never restores a node's cluster files, only " + store.ClusterIDFile
		if o.KeepCluster {
			why = "this node keeps its own cluster folder"
		}
		fmt.Fprintf(os.Stderr, "skipped %d entries below %s/: %s\n", clusterSkipped, store.ClusterDir, why)
	}()
	// Also when the restore ends early: before the above, which closes dests.
	defer func() {
		closed.close(dests, func(rel string, cerr error) {
			if cerr = miss(rel, rel, fmt.Errorf("give it its permissions: %w", cerr)); err == nil {
				err = cerr
			}
		})
	}()
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return count, err
		}
		target := filepath.Join(root, filepath.FromSlash(hdr.Name))
		// zip-slip guard: the target must stay under the data root
		if !strings.HasPrefix(filepath.Clean(target)+string(os.PathSeparator), rootClean) &&
			filepath.Clean(target) != filepath.Clean(root) {
			return count, fmt.Errorf("refusing unsafe path in archive: %q", hdr.Name)
		}
		rel := relOf(hdr.Name)
		files, name := splitSiteContent(rel)
		skip := o.skipsCluster(rel)
		if !skip {
			// Where it lands once the links already restored are followed: a
			// link to cluster/ restored earlier must not carry an entry in.
			// In a site's content none is followed, so one that leads nowhere
			// is no reason to refuse.
			at, err := landsAt(root, rootReal, target)
			if err != nil && files == "" {
				return count, fmt.Errorf("refusing archive entry %q: %w", hdr.Name, err)
			}
			skip = err == nil && o.skipsCluster(at)
		}
		if !skip && hdr.Typeflag == tar.TypeLink {
			// A target that cannot be resolved is refused below.
			src := filepath.Join(root, filepath.FromSlash(hdr.Linkname))
			at, err := landsAt(root, rootReal, src)
			skip = o.skipsCluster(relOf(hdr.Linkname)) || (err == nil && o.skipsCluster(at))
		}
		if skip {
			clusterSkipped++
			continue
		}
		if files != "" {
			if err := checkDepth(name, hdr.Typeflag == tar.TypeDir); err != nil {
				if err := miss(rel, hdr.Name, err); err != nil {
					return count, err
				}
				continue
			}
		}
		// The lexical guard sees a path under the root; the filesystem follows
		// symlinks. An earlier symlink entry pointing outside, followed by a
		// regular entry beneath it, would land outside — so the parent is
		// resolved for real before anything is written, and no link pointing
		// out of the root is ever created. Of a site's content that is the way
		// to its files folder; dests sees to the rest.
		if files != "" {
			if err := parentStaysUnder(root, filepath.Join(root, filepath.FromSlash(files), "content")); err != nil {
				if err := miss(rel, hdr.Name, err); err != nil {
					return count, err
				}
				continue
			}
		} else if hdr.Typeflag != tar.TypeDir {
			if err := parentStaysUnder(root, target); err != nil {
				return count, fmt.Errorf("refusing archive entry %q: %w", hdr.Name, err)
			}
		}
		perm := os.FileMode(hdr.Mode).Perm()
		// put writes the entry. done is false for one that is left out for good
		// reason.
		put := func() (done bool, err error) {
			switch hdr.Typeflag {
			case tar.TypeDir:
				wrote(rel)
				dst, name, err := dests.to(rel, true)
				if err != nil {
					return false, err
				}
				if err := openFolder(dst, name, perm); err != nil {
					return false, err
				}
				if name != "." && givePerm(dst, name, perm|0o700) != nil {
					modes.add(rel)
				}
				closed.add(rel, perm)
			case tar.TypeSymlink:
				if err := linkStaysUnder(root, target, hdr.Linkname); err != nil {
					skipped(hdr.Name, err)
					return false, nil
				}
				wrote(rel)
				dst, name, err := dests.to(rel, false)
				if err != nil {
					return false, err
				}
				dst.MkdirAll(path.Dir(name), 0o755)
				if fi, err := dst.Lstat(name); err == nil {
					if err := removeInPlace(dst, name, fi); err != nil {
						return false, err
					}
					// A link in place of a link is nothing to report.
					if fsx.Special(fi.Mode()) {
						dests.replaced.add(rel)
					}
				}
				if err := dst.Symlink(hdr.Linkname, name); err != nil {
					return false, err
				}
			case tar.TypeLink:
				// A hard link names an earlier entry of the same archive.
				src := filepath.Join(root, filepath.FromSlash(hdr.Linkname))
				srcFiles, srcName := splitSiteContent(relOf(hdr.Linkname))
				switch {
				case srcFiles != files:
					skipped(hdr.Name, fmt.Sprintf("hard link target %q is not in the same site's content", hdr.Linkname))
					return false, nil
				case files == "" && (!strings.HasPrefix(filepath.Clean(src)+string(os.PathSeparator), rootClean) || parentStaysUnder(root, src) != nil):
					skipped(hdr.Name, fmt.Sprintf("hard link target %q leaves the data root", hdr.Linkname))
					return false, nil
				}
				wrote(rel)
				dst, name, err := dests.to(rel, false)
				if err != nil {
					return false, err
				}
				dst.MkdirAll(path.Dir(name), 0o755)
				if fi, err := dst.Lstat(name); err == nil {
					if err := removeInPlace(dst, name, fi); err != nil {
						return false, err
					}
					if replacedByRestore(fi.Mode()) {
						dests.replaced.add(rel)
					}
				}
				if err := dst.Link(srcName, name); err != nil {
					return false, err
				}
			case tar.TypeReg:
				wrote(rel)
				dst, name, err := dests.to(rel, false)
				if err != nil {
					return false, err
				}
				dst.MkdirAll(path.Dir(name), 0o755)
				out, replaced, err := createFile(dst, name, perm)
				if replaced {
					dests.replaced.add(rel)
				}
				if err != nil {
					return false, err
				}
				kept, err := fillFile(out, tr, perm, buf)
				if err != nil {
					// Half a file would pass for the whole one.
					dst.Remove(name)
					return false, err
				}
				if kept {
					modes.add(rel)
				}
				if p := strings.SplitN(rel, "/", 4); len(p) == 4 && p[0] == "sites" && p[2] == "files" && hdr.ModTime.After(newest[p[1]]) {
					newest[p[1]] = hdr.ModTime
				}
			case tar.TypeFifo, tar.TypeChar, tar.TypeBlock:
				special.add(rel)
				return false, nil
			default:
				return false, nil // not content Sitebin manages
			}
			return true, nil
		}
		done, err := put()
		if err != nil {
			if err := miss(rel, hdr.Name, err); err != nil {
				return count, err
			}
		}
		if done {
			count++
		}
	}
	if count > 0 {
		if _, err := dbdump.HandOver(root, newest); err != nil {
			return count, fmt.Errorf("hand the databases' dumps over: %w", err)
		}
		if err := store.RecordRestored(root); err != nil && o.Warn != nil {
			o.Warn(fmt.Sprintf("databases that will run on the files the backup copied while they were running, because their consistent copy could not be noted in the settings of their site: %.500q", err.Error()))
		}
	}
	if o.Owner != nil {
		if err := giveTree(root, *o.Owner, func(rel string, err error) error { return miss(rel, rel, err) }); err != nil {
			return count, fmt.Errorf("give the restored tree its owner: %w", err)
		}
	}
	return count, nil
}
