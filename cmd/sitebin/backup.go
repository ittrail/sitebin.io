package main

import (
	"archive/tar"
	"bufio"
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
	"time"

	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/termtext"
)

// backup writes a gzip-compressed tar of the data directory SITEBIN_DATA_DIR
// names (else /data) to outPath; like restore it reads nothing else of the
// configuration. Only a cluster's writer backs up: the CLI write gate
// refuses on a follower before anything is read or written, and on the
// writer the backup mark the backup wrote is handed to the running server.
func backup(outPath string) error {
	root := dataDirFromEnv()
	return gated(root, os.Stderr, func(w ext.CLIWrites) error {
		if err := backupData(root, outPath); err != nil {
			return err
		}
		if w.Observe != nil {
			w.Observe(store.UnitBackupMark, true)
		}
		return nil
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

// afterDirCheck, when set, runs after an entry was checked to be a directory
// and before the walk reads it — the window a test uses to swap it.
var afterDirCheck func(rel string)

// inFlight reports whether rel (slash-separated, relative to the data root)
// is an upload in progress rather than data: tmp/ (the zip spool and replace
// staging) and a site's .replace-* commit directory — directly in the site
// folder, never a user's own folder of that name inside files/. They change
// under the walk, and a restore could do nothing with them.
func inFlight(rel string, isDir bool) bool {
	if rel == "tmp" {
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

// countingWriter counts the bytes that reach w: the archive's size.
type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// inSiteContent reports whether rel (slash-separated) lies inside a site's
// files/ — content its owner, or a container, controls.
func inSiteContent(rel string) bool {
	parts := strings.SplitN(rel, "/", 4)
	return len(parts) == 4 && parts[0] == "sites" && parts[2] == "files"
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
// Everything is read through an os.Root of the data directory, and each
// site's files/ through an os.Root of its own. Containers write into
// files/ while the backup runs and can swap any directory or file there for a
// link at any moment — also in the gap between the walk checking an entry and
// reading it. Resolving every path through the site's own root means such a
// link can at worst lead back into the same site's files, never into another
// site or the instance's secrets.
func backupData(root, outPath string) error {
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
	a := &archiver{root: root, tw: tw}
	err = fs.WalkDir(dataRoot.FS(), ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if p != "." && errors.Is(walkErr, fs.ErrNotExist) {
				return nil // vanished between being listed and being read
			}
			return walkErr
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
			if err := a.add(dataRoot, settings, settings, false); err != nil {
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
		return a.add(dataRoot, p, p, d.IsDir())
	})
	if err != nil {
		return err
	}
	// Closed here, not only deferred: the archive is complete only once the
	// tar trailer and the gzip footer are written, and a backup that exits 0
	// must be complete.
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
	// The operator's health view shows the last complete backup. A note that
	// cannot be written costs the view, never the backup.
	if err := store.WriteBackupMark(root, store.BackupMark{At: time.Now().UTC(), Entries: a.count, Skipped: a.skipped, Bytes: cw.n}); err != nil {
		fmt.Fprintln(os.Stderr, "could not note the backup for the health view:", err)
	}
	return nil
}

// archiver writes entries into the tar stream.
type archiver struct {
	root    string // the data directory, which link targets must stay under
	tw      *tar.Writer
	count   int
	skipped int

	settings string // the meta.json that was archived before its turn
}

// skip reports an entry left out of the archive and counts it; the count is
// on the backup's last line.
func (a *archiver) skip(rel string, why any) {
	a.skipped++
	skipped(rel, why)
}

// skipped names an entry a backup or a restore leaves out, and says why. Its
// name is whatever a container or an archive says, and as long as they like.
func skipped(rel string, why any) {
	fmt.Fprintf(os.Stderr, "skipped %s: %s\n", termtext.Short(rel, 1000), termtext.Short(fmt.Sprint(why), 1000))
}

// addSiteContent archives a site's files/ — the directory rel of dataRoot —
// through an os.Root of its own (see backupData). What a container did in it —
// a folder swapped for a link or a pipe, one it made unreadable — is reported and
// skipped, so one site cannot stop the backup of every other. Any other error
// still aborts: a backup that exits 0 must be complete, because the cron
// recipe keeps the last good one only when a run fails.
func (a *archiver) addSiteContent(dataRoot *os.Root, rel string) error {
	if err := a.add(dataRoot, rel, rel, true); err != nil {
		if err == fs.SkipDir {
			return nil
		}
		return err
	}
	siteRoot, err := dataRoot.OpenRoot(rel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("back up %s: %w", rel, err)
	}
	defer siteRoot.Close()
	return fsx.WalkAll(siteRoot, func(p string, info fs.FileInfo, _ func() (string, error)) error {
		return a.add(siteRoot, p, rel+"/"+p, info.IsDir())
	}, func(p string, walkErr error) error {
		if p == "." {
			return fmt.Errorf("back up %s: %w", rel, walkErr)
		}
		name := rel + "/" + p
		switch {
		case errors.Is(walkErr, fs.ErrPermission), errors.Is(walkErr, fsx.ErrNotDir), errors.Is(walkErr, fsx.ErrTooDeep):
			// One a container made unreadable, swapped for something else
			// since it was checked, or nested without end.
			a.skip(name, walkErr)
			return nil
		}
		// Elsewhere than on unix a swapped folder has no error of its own.
		if fi, err := siteRoot.Lstat(p); err != nil || !fi.IsDir() {
			a.skip(name, walkErr)
			return nil
		}
		return fmt.Errorf("back up %s: %w", name, walkErr)
	})
}

// add archives the entry name of r under the archive path rel. seenAsDir is
// what the walk's listing said; the entry is looked at afresh here, and when
// what it is now differs, the walk is told not to descend.
//
// A container site's folders are written by containers, which can leave
// sockets, pipes and links pointing anywhere. A socket would abort the whole
// archive (tar has no type for it), and a link out of the data root would make
// restore refuse the whole archive. Neither is content Sitebin manages, so
// both are left out, and said so.
func (a *archiver) add(r *os.Root, name, rel string, seenAsDir bool) error {
	// A skipped entry the walk saw as a directory must return SkipDir: the
	// walk trusts its own listing and would otherwise still read it.
	skip := func() error {
		if seenAsDir {
			return fs.SkipDir
		}
		return nil
	}
	info, err := r.Lstat(name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return skip()
		}
		if inSiteContent(rel) && (errors.Is(err, fs.ErrPermission) || parentSwapped(r, name)) {
			a.skip(rel, err)
			return skip()
		}
		return fmt.Errorf("back up %s: %w", rel, err)
	}
	var link string
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		if link, err = r.Readlink(name); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return skip() // an index link removed with its site mid-walk
			}
			if inSiteContent(rel) {
				// Swapped for something else since the Lstat said link.
				a.skip(rel, err)
				return skip()
			}
			return fmt.Errorf("back up %s: %w", rel, err)
		}
		if err := linkStaysUnder(a.root, filepath.Join(a.root, filepath.FromSlash(rel)), link); err != nil {
			a.skip(rel, err)
			return skip()
		}
	case !info.Mode().IsRegular() && !info.IsDir():
		a.skip(rel, "not a file, directory or link")
		return skip()
	}
	// A regular file is opened before its header is written: if it has gone,
	// or been swapped for a link or a FIFO since it was looked at (a container
	// can do that), it is skipped — never followed, never waited on — instead
	// of leaving a header without its content in the archive. The size comes
	// from the open file.
	var f *os.File
	if info.Mode().IsRegular() {
		f, err = openForBackup(r, name)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil // gone since it was looked at
			}
			// A container runs with Sitebin's uid and can chmod its own
			// files; one it made unreadable must not stop the backup of
			// every other site. Reported, skipped.
			if errors.Is(err, fs.ErrPermission) && inSiteContent(rel) {
				a.skip(rel, err)
				return nil
			}
			if fi, lerr := r.Lstat(name); lerr != nil || !fi.Mode().IsRegular() {
				a.skip(rel, "changed while the backup ran")
				return nil
			}
			return fmt.Errorf("back up %s: %w", rel, err)
		}
		defer f.Close()
		opened, err := f.Stat()
		if err != nil {
			return fmt.Errorf("back up %s: %w", rel, err)
		}
		if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
			a.skip(rel, "changed while the backup ran")
			return nil
		}
		info = opened
	}
	hdr, err := tar.FileInfoHeader(info, "")
	if err != nil {
		return err
	}
	hdr.Name = rel
	if link != "" {
		hdr.Typeflag = tar.TypeSymlink
		hdr.Linkname = link
	}
	if err := a.tw.WriteHeader(hdr); err != nil {
		return err
	}
	if f != nil {
		short, err := copyPadded(a.tw, f, hdr.Size)
		if err != nil {
			return fmt.Errorf("back up %s: %w", rel, err)
		}
		if short {
			fmt.Fprintf(os.Stderr, "%s shrank while it was read; its entry is zero-padded\n", termtext.Short(rel, 1000))
		}
	}
	a.count++
	if !info.IsDir() {
		return skip() // listed as a directory, but not one any more
	}
	if seenAsDir && afterDirCheck != nil {
		afterDirCheck(rel)
	}
	return nil
}

// parentSwapped reports whether the folder holding name is no longer a real
// folder of r — a container swapped it for a link (which the root refuses to
// follow out) or a file while the walk was still inside it. That is what makes
// an entry's Lstat fail with an escape or ENOTDIR error; any other failure
// with the parent intact is a real read error.
func parentSwapped(r *os.Root, name string) bool {
	dir := path.Dir(name)
	if dir == "." {
		return false
	}
	fi, err := r.Lstat(dir)
	return err != nil || !fi.IsDir()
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
	wrote := false
	// Last, where they are seen, also when the restore stopped.
	var warnings []string
	defer func() {
		for _, w := range warnings {
			fmt.Fprintln(os.Stderr, termtext.Lines(w, ""))
		}
	}()
	n, err := restoreFrom(root, f, restoreOpts{KeepCluster: member, Wrote: &wrote, Warn: func(msg string) { warnings = append(warnings, msg) }})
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
// or removed is summed up at the end. o.Warn is told of a site that could not
// be cleaned, and of each that was in container mode until now: what its app
// made is not in the archive, so it is still among the site's files.
//
// Entries of a node's cluster folder (o.skipsCluster) are skipped, judged by
// where they would land: whatever the spelling ("./cluster/…",
// "/cluster/…") and through the links already in the tree (landsAt). So is a
// hard link to one, and a regular entry replaces a link restored under its
// name rather than writing through it. Of cluster/ an archive restores
// cluster/id alone, and on a member nothing.
func restoreFrom(root string, r io.Reader, o restoreOpts) (int, error) {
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

	rootClean := filepath.Clean(root) + string(os.PathSeparator)
	rootReal, err := filepath.EvalSymlinks(root)
	if err != nil {
		return 0, err
	}
	dests := &restoreDests{root: root}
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
	count, clusterSkipped := 0, 0
	var special, tooDeep, removed restoreTally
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
		if len(public) > 0 {
			warn("WARNING: sites that were in container mode and are not any more: %d\n%s"+
				"The files their apps made (databases, keys, .env files) are still in them. They are publicly reachable at the sites' addresses and were not scanned. "+
				"Remove what is not for everybody before you start Sitebin.", len(public), strings.Join(public, ""))
		}
		dests.replaced.print(os.Stderr, "links, pipes, sockets and devices replaced by what the archive has in their place")
		special.print(os.Stderr, "pipes and devices in the archive, skipped")
		tooDeep.print(os.Stderr, fmt.Sprintf("files and folders skipped, a site's folders can be nested at most %d deep", store.MaxFolderDepth))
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
		if files != "" && !depthOK(name, hdr.Typeflag == tar.TypeDir) {
			tooDeep.add(rel)
			continue
		}
		// The lexical guard sees a path under the root; the filesystem follows
		// symlinks. An earlier symlink entry pointing outside, followed by a
		// regular entry beneath it, would land outside — so the parent is
		// resolved for real before anything is written, and no link pointing
		// out of the root is ever created. Of a site's content that is the way
		// to its files folder; dests sees to the rest.
		if files != "" {
			if err := parentStaysUnder(root, filepath.Join(root, filepath.FromSlash(files), "content")); err != nil {
				return count, fmt.Errorf("refusing archive entry %q: %w", hdr.Name, err)
			}
		} else if hdr.Typeflag != tar.TypeDir {
			if err := parentStaysUnder(root, target); err != nil {
				return count, fmt.Errorf("refusing archive entry %q: %w", hdr.Name, err)
			}
		}
		// The errors below name a path in the site's content at most.
		stop := func(err error) (int, error) {
			return count, fmt.Errorf("archive entry %q: %w", hdr.Name, err)
		}
		perm := os.FileMode(hdr.Mode).Perm()
		switch hdr.Typeflag {
		case tar.TypeDir:
			wrote(rel)
			dst, name, err := dests.to(rel, true)
			if err != nil {
				return stop(err)
			}
			if err := dst.MkdirAll(name, perm); err != nil {
				return stop(err)
			}
		case tar.TypeSymlink:
			if err := linkStaysUnder(root, target, hdr.Linkname); err != nil {
				skipped(hdr.Name, err)
				continue
			}
			wrote(rel)
			dst, name, err := dests.to(rel, false)
			if err != nil {
				return stop(err)
			}
			dst.MkdirAll(path.Dir(name), 0o755)
			// A link in place of a link is nothing to report.
			if fi, err := dst.Lstat(name); err == nil && fsx.Special(fi.Mode()) {
				dests.replaced.add(rel)
			}
			dst.Remove(name)
			if err := dst.Symlink(hdr.Linkname, name); err != nil {
				return stop(err)
			}
		case tar.TypeLink:
			// A hard link names an earlier entry of the same archive.
			src := filepath.Join(root, filepath.FromSlash(hdr.Linkname))
			srcFiles, srcName := splitSiteContent(relOf(hdr.Linkname))
			switch {
			case srcFiles != files:
				skipped(hdr.Name, fmt.Sprintf("hard link target %q is not in the same site's content", hdr.Linkname))
				continue
			case files == "" && (!strings.HasPrefix(filepath.Clean(src)+string(os.PathSeparator), rootClean) || parentStaysUnder(root, src) != nil):
				skipped(hdr.Name, fmt.Sprintf("hard link target %q leaves the data root", hdr.Linkname))
				continue
			}
			wrote(rel)
			dst, name, err := dests.to(rel, false)
			if err != nil {
				return stop(err)
			}
			dst.MkdirAll(path.Dir(name), 0o755)
			if fi, err := dst.Lstat(name); err == nil && replacedByRestore(fi.Mode()) {
				dests.replaced.add(rel)
			}
			dst.Remove(name)
			if err := dst.Link(srcName, name); err != nil {
				skipped(hdr.Name, err)
				continue
			}
		case tar.TypeReg:
			wrote(rel)
			dst, name, err := dests.to(rel, false)
			if err != nil {
				return stop(err)
			}
			dst.MkdirAll(path.Dir(name), 0o755)
			// A link restored earlier under this name is replaced, never
			// written through, and so is a pipe or a socket a container left
			// there, which an open would wait for.
			if fi, err := dst.Lstat(name); err == nil && replacedByRestore(fi.Mode()) {
				if err := dst.Remove(name); err != nil {
					return stop(err)
				}
				dests.replaced.add(rel)
			}
			out, err := dst.OpenFile(name, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, perm)
			if err != nil {
				return stop(err)
			}
			_, err = io.Copy(out, tr)
			out.Close()
			if err != nil {
				return stop(err)
			}
		case tar.TypeFifo, tar.TypeChar, tar.TypeBlock:
			special.add(rel)
			continue
		default:
			continue // not content Sitebin manages
		}
		count++
	}
	if o.Owner != nil {
		// Every entry, the folders MkdirAll made on the way included; links
		// themselves, never what they point at.
		err := filepath.WalkDir(root, func(p string, _ fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			return own(p)
		})
		if err != nil {
			return count, fmt.Errorf("give the restored tree its owner: %w", err)
		}
	}
	return count, nil
}
