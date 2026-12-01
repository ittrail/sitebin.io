package main

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/internal/store"
)

// backup writes a gzip-compressed tar of the data directory SITEBIN_DATA_DIR
// names (else /data) to outPath; like restore it reads nothing else of the
// configuration. Only a cluster's writer backs up: the CLI write gate
// refuses on a follower before anything is read or written, and on the
// writer the backup mark the backup wrote is handed to the running server.
func backup(outPath string) error {
	root := dataDirFromEnv()
	return gated(root, os.Stderr, func(observe func(string, bool)) error {
		if err := backupData(root, outPath); err != nil {
			return err
		}
		if observe != nil {
			observe(store.UnitBackupMark, true)
		}
		return nil
	})
}

// restore extracts a backup into the data directory. The CLI write gate
// refuses on a cluster follower before anything is touched. On the writer
// nothing is observed: a restore runs with the server stopped, and the
// server's next start opens a new journal boot id, which makes every
// follower reconcile fully.
func restore(inPath string) error {
	root := dataDirFromEnv()
	return gated(root, os.Stderr, func(func(string, bool)) error { return restoreData(root, inPath) })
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
// flight are left out, and a file that disappears while the walk runs — a
// temp file renamed into place — is skipped rather than failing the backup.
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
		if p == "." || p == skipRel {
			return nil
		}
		if inFlight(p, d.IsDir()) || isAnalyticsSalts(p) || isBackupMark(p) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() && isSiteFilesDir(p) {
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
}

// skip reports an entry left out of the archive and counts it; the count is
// on the backup's last line.
func (a *archiver) skip(rel string, why any) {
	a.skipped++
	fmt.Fprintf(os.Stderr, "skipped %s: %v\n", rel, why)
}

// addSiteContent archives a site's files/ — the directory rel of dataRoot —
// through an os.Root of its own (see backupData). What a container did in it —
// a folder swapped for a link, one it made unreadable — is reported and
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
	return fs.WalkDir(siteRoot.FS(), ".", func(p string, d fs.DirEntry, walkErr error) error {
		name := rel
		if p != "." {
			name = rel + "/" + p
		}
		if walkErr != nil {
			switch {
			case errors.Is(walkErr, fs.ErrNotExist):
				return nil // gone since it was listed
			case p == ".":
				return fmt.Errorf("back up %s: %w", name, walkErr)
			case errors.Is(walkErr, fs.ErrPermission):
				a.skip(name, walkErr)
				return nil
			}
			// A folder a container swapped for a link or a file since it
			// was checked: the root refused to follow it out, or it is no
			// folder any more. Anything else is a real read error.
			if fi, err := siteRoot.Lstat(p); err != nil || !fi.IsDir() {
				a.skip(name, walkErr)
				return nil
			}
			return fmt.Errorf("back up %s: %w", name, walkErr)
		}
		if p == "." {
			return nil
		}
		return a.add(siteRoot, p, name, d.IsDir())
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
			fmt.Fprintf(os.Stderr, "%s shrank while it was read; its entry is zero-padded\n", rel)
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

// restoreData extracts a backup (from backupData, or a plain tar such as
// Borg's export-tar writes) into root.
func restoreData(root, inPath string) error {
	f, err := os.Open(inPath)
	if err != nil {
		return err
	}
	defer f.Close()
	n, err := restoreFrom(root, f, restoreOpts{})
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "restored %d entries into %s\n", n, root)
	return nil
}

// restoreOpts tunes restoreFrom.
type restoreOpts struct {
	// Owner, when set, is the uid and gid every restored entry is given: the
	// agent restores as root into a tree the container's user must own.
	Owner *[2]int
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
// `sitebin backup` itself leaves out. Nothing is ever written through a link.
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
	count := 0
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
		// The lexical guard sees a path under the root; the filesystem follows
		// symlinks. An earlier symlink entry pointing outside, followed by a
		// regular entry beneath it, would land outside — so the parent is
		// resolved for real before anything is written, and no link pointing
		// out of the root is ever created.
		if hdr.Typeflag != tar.TypeDir {
			if err := parentStaysUnder(root, target); err != nil {
				return count, fmt.Errorf("refusing archive entry %q: %w", hdr.Name, err)
			}
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, os.FileMode(hdr.Mode)); err != nil {
				return count, err
			}
		case tar.TypeSymlink:
			if err := linkStaysUnder(root, target, hdr.Linkname); err != nil {
				fmt.Fprintf(os.Stderr, "skipped %s: %v\n", hdr.Name, err)
				continue
			}
			os.MkdirAll(filepath.Dir(target), 0o755)
			os.Remove(target)
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return count, err
			}
		case tar.TypeLink:
			// A hard link names an earlier entry of the same archive.
			src := filepath.Join(root, filepath.FromSlash(hdr.Linkname))
			if !strings.HasPrefix(filepath.Clean(src)+string(os.PathSeparator), rootClean) || parentStaysUnder(root, src) != nil {
				fmt.Fprintf(os.Stderr, "skipped %s: hard link target %q leaves the data root\n", hdr.Name, hdr.Linkname)
				continue
			}
			os.MkdirAll(filepath.Dir(target), 0o755)
			os.Remove(target)
			if err := os.Link(src, target); err != nil {
				fmt.Fprintf(os.Stderr, "skipped %s: %v\n", hdr.Name, err)
				continue
			}
		case tar.TypeReg:
			os.MkdirAll(filepath.Dir(target), 0o755)
			out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, os.FileMode(hdr.Mode))
			if err != nil {
				return count, err
			}
			_, err = io.Copy(out, tr)
			out.Close()
			if err != nil {
				return count, err
			}
		default:
			continue // devices, FIFOs: not content Sitebin manages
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
