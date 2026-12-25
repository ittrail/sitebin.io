package store

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/ittrail/sitebin.io/internal/abuse"
	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/zipstream"
)

// FileInfo describes one stored user file.
type FileInfo struct {
	Path string `json:"path"` // slash-separated, relative to the content root
	Size int64  `json:"size"`
}

// reservedTopLevel are names uploads may not use at the content root:
// _sitebin is the backend route prefix on site origins, _raw holds viewer-mode
// originals, and meta.json is guarded against confusion even though it lives
// one level above files/.
var reservedTopLevel = map[string]bool{"_sitebin": true, rawDirName: true, "meta.json": true}

// CleanRelPath validates and normalizes an upload path. It returns a
// slash-separated relative path that cannot escape the content root.
func CleanRelPath(p string) (string, error) {
	if p == "" || len(p) > 1024 {
		return "", ErrBadPath
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return "", ErrBadPath
		}
	}
	if strings.Contains(p, `\`) || strings.HasPrefix(p, "/") {
		return "", ErrBadPath
	}
	if len(p) >= 2 && p[1] == ':' {
		return "", ErrBadPath
	}
	c := path.Clean(p)
	if c == "." || c == ".." || strings.HasPrefix(c, "../") || strings.HasPrefix(c, "/") {
		return "", ErrBadPath
	}
	segs := strings.Split(c, "/")
	first := strings.ToLower(segs[0])
	if reservedTopLevel[first] || strings.HasPrefix(first, ".sitebin-") {
		return "", ErrBadPath
	}
	for _, seg := range segs {
		if seg == "" || len(seg) > 255 {
			return "", ErrBadPath
		}
	}
	return c, nil
}

// HumanBytes renders a byte count for people: "512 B", "3.4 MB", "120 GB".
// The one copy the CLI and the dashboard share.
func HumanBytes(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	const units = "KMGT"
	f := float64(n)
	i := -1
	for f >= 1024 && i < len(units)-1 {
		f /= 1024
		i++
	}
	if f >= 100 {
		return fmt.Sprintf("%.0f %cB", f, units[i])
	}
	return fmt.Sprintf("%.1f %cB", f, units[i])
}

// OpenServedRoot opens the folder the file server serves — files/, which in
// viewer mode holds the generated wrapper beside _raw/ — as an os.Root. Unlike
// OpenContentRoot it never creates the folder: it is for a reader that may run
// after the site was deleted (authz's cache and analytics page checks), which
// must not bring the folder back. One that Sitebin may not read is
// ErrUnreadable (OwnFolder). The caller closes it.
func OpenServedRoot(site *Site) (*os.Root, error) { return openReadable(site.FilesDir()) }

// walkedPast is the content walks' answer to a folder they cannot go
// through (fsx.WalkAll's skip). One that a container swapped for something
// else since it was listed is no folder of the content any more, and is left
// out. One that cannot be read, or lies deeper than a walk goes, is
// ErrUnreadable with its path. Any other error is the disk's.
func walkedPast(p string, err error) error {
	switch {
	case errors.Is(err, fsx.ErrNotDir):
		return nil
	case errors.Is(err, fs.ErrPermission):
		return unreadable(p)
	case errors.Is(err, fsx.ErrTooDeep):
		return tooDeepToRead{unreadable(p)}
	}
	return err
}

// WalkFiles calls fn for everything below root, a site's folder, as
// fsx.WalkAll does. A folder in it that cannot be read, or lies deeper than a
// walk goes, ends the walk with ErrUnreadable and its path. With passBy it is
// passed by instead: passBy is told, and what is in the folder is left out.
func WalkFiles(root *os.Root, fn fsx.WalkFunc, passBy func(folder string)) error {
	return fsx.WalkAll(root, fn, func(p string, err error) error {
		if err = walkedPast(p, err); passBy != nil && errors.Is(err, ErrUnreadable) {
			passBy(p)
			return nil
		}
		return err
	})
}

// tooDeepToRead is an unreadable folder that is not closed (DirEntry.Closed)
// but nested deeper than a walk goes. DeleteFile does not take it, so whoever
// says what to do about it has to know: it is an fsx.ErrTooDeep as well.
type tooDeepToRead struct{ error }

func (e tooDeepToRead) Unwrap() error        { return e.error }
func (e tooDeepToRead) Is(target error) bool { return target == fsx.ErrTooDeep }

// unreadable is ErrUnreadable with the path p, cut: a container may have
// chosen it, and the text ends up in answers, in logs and in a project's
// state, which every request reads.
func unreadable(p string) error { return fmt.Errorf("%w: %s", ErrUnreadable, cutPath(p)) }

// cutPath is p for a message: cut after 200 characters, and "/" for the
// content folder itself.
func cutPath(p string) string {
	if p == "" || p == "." {
		return "/"
	}
	n := 0
	for i := range p {
		if n++; n > 200 {
			return p[:i] + "…"
		}
	}
	return p
}

// isMarker reports whether p, relative to the content root, is one of
// Sitebin's own markers. They lie at its top alone: a file of the same name in
// a folder is a file of the site like any other.
func isMarker(p string) bool { return p == SPAMarker || p == TrustedMarker }

// usage returns the current byte and file count under dir (0s if missing).
// Only regular files count: a symlink or a socket a container left behind is
// not content anyone uploaded, and nothing Sitebin serves. entries counts
// those too, and folders: each takes a place on the disk.
//
// A container may be writing all the while. A file that vanishes during the
// count is not counted, and nothing else is lost with it. Behind a folder
// that cannot be read there may be any number of bytes: the count goes on
// with the rest, and returns it with ErrUnreadable, never as if it were all.
func usage(dir string) (bytes int64, files, entries int, err error) {
	root, err := openReadable(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, 0, 0, nil
		}
		return 0, 0, 0, err
	}
	defer root.Close()
	var unreadable error
	err = fsx.WalkAll(root, func(p string, fi fs.FileInfo, _ func() (string, error)) error {
		entries++
		// Sitebin's own markers are not the user's files and must not eat into
		// the quota they paid for: a 200-file tier would otherwise allow 199.
		// They are empty: one that is not is what a container wrote there.
		if !fi.Mode().IsRegular() || isMarker(p) && fi.Size() == 0 {
			return nil
		}
		bytes += fi.Size()
		files++
		return nil
	}, func(p string, err error) error {
		if err = walkedPast(p, err); errors.Is(err, ErrUnreadable) {
			if unreadable == nil {
				unreadable = err
			}
			return nil
		}
		return err
	})
	if err == nil {
		err = unreadable
	}
	return bytes, files, entries, err
}

// Usage reports the site's current content size and file count. With
// ErrUnreadable the figures are those of the folders that can be read.
func (s *Store) Usage(site *Site) (int64, int, error) {
	b, n, _, err := usage(site.ContentDir())
	return b, n, err
}

// EffMaxBytes returns the site's effective storage cap: its stamped per-site
// quota (from the owner's tier) if set, else the instance global.
func (s *Store) EffMaxBytes(site *Site) int64 {
	if site.Meta.QuotaBytes > 0 {
		return site.Meta.QuotaBytes
	}
	return s.maxSiteBytes
}

// EffMaxFiles returns the site's effective file-count cap. A container site
// has none: installing a project's dependencies writes tens of thousands of
// files. The container runtime has a far higher bound of its own.
func (s *Store) EffMaxFiles(site *Site) int {
	if site.Meta.Mode == ModeContainer {
		return math.MaxInt
	}
	if site.Meta.QuotaFiles > 0 {
		return site.Meta.QuotaFiles
	}
	return s.maxFiles
}

// SaveFile stores one file at relPath inside the site's content root,
// enforcing the per-site byte and file-count limits.
func (s *Store) SaveFile(site *Site, relPath string, r io.Reader) error {
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	rel, err := CleanRelPath(relPath)
	if err != nil {
		return err
	}
	l := o.lockSite(site.ViewID)
	l.Lock()
	defer l.Unlock()
	return s.saveFileLocked(&o, site, rel, r)
}

func (s *Store) saveFileLocked(o *op, site *Site, rel string, r io.Reader) error {
	// The gate let the request in before it took the site lock; a hold (or
	// the operator's lock) placed since then — by a parallel upload, say —
	// freezes the content this write would change.
	meta, err := unlockedMeta(site)
	if err != nil {
		return err
	}
	// The mode decides where the content lives, and it may have changed while
	// the request waited too (as in Replacement.Commit).
	site.Meta = meta
	// Files and repository share the byte cap (SiteUsage); the owner's
	// account cap may leave less (ByteCap).
	u, err := s.SiteUsage(site)
	if err != nil {
		return err
	}
	maxBytes, account := s.ByteCap(site)
	written, existing, err := s.writeFileLocked(o, site, rel, r, u.Bytes(), u.Files, maxBytes, s.EffMaxFiles(site))
	if err != nil {
		return refusal(err, account)
	}
	s.acct.note(site, u.Bytes()-existing+written, true)
	return s.renewExpiryLocked(o, site)
}

// writeFileLocked writes one file into the site's content root against a
// budget the CALLER has measured; see writeFileIn. The caller holds the site
// lock, which is what lets the abuse guard settle its verdict in meta.json
// before the file is renamed into place.
func (s *Store) writeFileLocked(o *op, site *Site, rel string, r io.Reader, used int64, count int, maxBytes int64, maxFiles int) (written, existing int64, err error) {
	root, err := s.openContent(site)
	if err != nil {
		return 0, 0, err
	}
	defer root.Close()
	return writeFileIn(root, rel, r, used, count, maxBytes, maxFiles, liveGuard{o: o, s: s, site: site})
}

// fileGuard sees one file between being written and becoming visible: it
// scans the bytes as they stream to the temp file, and settles the verdict
// before the rename. See guard.go.
type fileGuard interface {
	// scan returns the scan for the file at rel, or nil when it is not
	// scanned.
	scan(rel string) *abuse.Scan
	// settle acts on a finished scan. ErrHeld means the site is now locked:
	// the file is still put in place, as evidence, and the write fails.
	// Any other error discards the file.
	settle(res abuse.Result) error
	// commit runs the verdict and the rename that makes the file visible:
	// on a live site as one change of the write barrier, which a freeze
	// refuses (barrier.go); in a replacement's node-local staging folder
	// as it is.
	commit(fn func() error) error
	// cut is asked after each chunk of the file is read and before it is
	// written: an error stops the write, which then removes its temp file. A
	// live site's write is cut once the freeze has begun (barrier.go's
	// cutAtFreeze).
	cut() error
}

// cutReader is the file's source as writeFileIn reads it: io.LimitReader's
// limit, plus the guard's cut after each chunk, so a chunk that arrives
// after the freeze is never written. It takes the place of the
// LimitedReader, so the cut costs a write no allocation of its own.
type cutReader struct {
	r io.Reader
	n int64 // bytes left to read
	g fileGuard
}

func (c *cutReader) Read(p []byte) (int, error) {
	if c.n <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > c.n {
		p = p[:c.n]
	}
	n, err := c.r.Read(p)
	c.n -= int64(n)
	if cerr := c.g.cut(); cerr != nil {
		return 0, cerr
	}
	return n, err
}

// writeFileIn writes one file into root against a budget the CALLER has
// measured: used and count are the totals already in root, maxBytes and
// maxFiles the site's caps. It returns the bytes written and the size of the
// file it replaced (0 for a new one), so a caller writing many files can keep
// the totals current without walking the tree again. root is the live content
// root or a replacement's staging root; the rules are the same for both.
//
// g scans the file as it is written and settles the verdict after the last
// byte and before the rename, so nothing it holds is ever visible under its
// real name. The verdict and the rename are g's commit; a refused commit
// removes the temp file and changes nothing.
//
// A folder an app left read-only is opened for each of the steps alone
// (changeIn), never while the bytes stream.
func writeFileIn(root *os.Root, rel string, r io.Reader, used int64, count int, maxBytes int64, maxFiles int, g fileGuard) (written, existing int64, err error) {
	if err := CheckFileDepth(rel); err != nil {
		return 0, 0, err
	}
	dst := filepath.FromSlash(rel)
	fi, err := root.Lstat(dst)
	if err != nil && !os.IsNotExist(err) || err == nil && fi.IsDir() {
		// Anything but "not there" — above all a parent that is a link out of
		// the site — is a path this site may not write.
		return 0, 0, ErrBadPath
	}
	if err == nil && fi.Mode().IsRegular() {
		existing = fi.Size()
	} else if count+1 > maxFiles {
		// A link, a pipe or a socket in its place is replaced too, but it
		// was never counted.
		return 0, 0, ErrTooManyFiles
	}
	budget := maxBytes - (used - existing)
	if budget < 0 {
		return 0, existing, ErrTooLarge
	}
	if dir := filepath.Dir(dst); dir != "." {
		if err := changeIn(root, rel, func() error { return root.MkdirAll(dir, 0o755) }); err != nil {
			return 0, existing, noRoom(err)
		}
	}
	tmp := dst + ".sbtmp"
	var f *os.File
	if err := changeIn(root, rel, func() (err error) {
		f, err = createTemp(root, tmp)
		return err
	}); err != nil {
		return 0, existing, noRoom(err)
	}
	discard := func() { changeIn(root, rel, func() error { return root.Remove(tmp) }) }
	sc := g.scan(rel)
	var w io.Writer = f
	if sc != nil {
		w = io.MultiWriter(f, sc)
	}
	written, err = io.Copy(w, &cutReader{r: r, n: budget + 1, g: g})
	if err == nil && written > budget {
		// The reader stops silently at budget+1: past the budget by one is
		// past the budget.
		err = ErrTooLarge
	}
	if cerr := f.Close(); err == nil && cerr != nil {
		err = cerr
	}
	if err != nil {
		discard()
		return 0, existing, noRoom(err)
	}
	var held error
	err = g.commit(func() error {
		if sc != nil {
			if err := g.settle(sc.Result()); err != nil {
				if !errors.Is(err, ErrHeld) {
					return err
				}
				held = err
			}
		}
		return changeIn(root, rel, func() error {
			if err := renameBeside(root, tmp, dst); err != nil {
				return fmt.Errorf("commit file: %w", err)
			}
			return nil
		})
	})
	if err != nil {
		discard()
		return 0, existing, err
	}
	return written, existing, held
}

// createTemp creates the file name, a write's temp file, new. Whatever holds
// the name already goes first: a leftover of a crash, or what a container
// planted there, and to open that instead would hang on a pipe or write
// through a link.
func createTemp(root *os.Root, name string) (*os.File, error) {
	for try := 0; ; try++ {
		f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err == nil || try == 3 || !errors.Is(err, fs.ErrExist) {
			return f, err
		}
		if fi, lerr := root.Lstat(name); lerr == nil && fi.IsDir() {
			return nil, err
		}
		if rerr := root.Remove(name); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
			return nil, rerr
		}
	}
}

// DeleteFile removes one file and prunes now-empty parent directories. A
// folder is ErrBadPath, except one that cannot be read (DirEntry.Closed): its
// files cannot be removed one by one, so it goes with everything in it, or not
// at all when something in it cannot be removed (ErrReadOnly). What lies below
// such a folder is ErrUnreadable with its path.
func (s *Store) DeleteFile(site *Site, relPath string) error {
	return s.reclaiming(site, func() error { return s.deleteFile(site, relPath) })
}

func (s *Store) deleteFile(site *Site, relPath string) error {
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	rel, err := CleanRelPath(relPath)
	if err != nil {
		return err
	}
	l := o.lockSite(site.ViewID)
	l.Lock()
	defer l.Unlock()
	meta, err := unlockedMeta(site)
	if err != nil {
		return err
	}
	site.Meta = meta // where the content lives, as it is now

	root, err := s.openContent(site)
	if err != nil {
		return err
	}
	defer root.Close()
	dst := filepath.FromSlash(rel)
	fi, err := root.Lstat(dst)
	switch closed := fsx.Closed(root, rel); {
	case err != nil && os.IsNotExist(err):
		return ErrNotFound
	case err == nil && (!fi.IsDir() || closed == rel):
		// a file, or a folder nobody can look into
	case closed != "":
		return unreadable(closed)
	default:
		return ErrBadPath
	}
	if err := o.change(func() error {
		if fi.IsDir() {
			// Whether one that cannot be looked into is empty only its
			// removal tells, which takes nothing else.
			if err := fsx.CheckRemove(root, rel); err != nil && changeIn(root, rel, func() error { return root.Remove(dst) }) != nil {
				return readOnly(err)
			}
		}
		err := changeIn(root, rel, func() error {
			if fi.IsDir() {
				return fsx.RemoveAll(root, dst)
			}
			return root.Remove(dst)
		})
		if err != nil {
			if fi.IsDir() && errors.Is(err, ErrReadOnly) {
				// What refused is the folder itself, or something in it.
				err = fmt.Errorf("%w: %s", ErrReadOnly, cutPath(rel))
			}
			return err
		}
		for d := path.Dir(rel); d != "."; d = path.Dir(d) {
			if fi, err := root.Lstat(filepath.FromSlash(d)); err != nil || !fi.IsDir() {
				break // a link to the folder, which would go whatever is in there
			}
			if changeIn(root, d, func() error { return root.Remove(filepath.FromSlash(d)) }) != nil {
				break // fails when non-empty — that's the stop signal
			}
		}
		return nil
	}); err != nil {
		return err
	}
	return s.renewExpiryLocked(&o, site)
}

// ClearFiles wipes the site's content root, or nothing when something in it
// cannot be removed (ErrReadOnly).
func (s *Store) ClearFiles(site *Site) error {
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	l := o.lockSite(site.ViewID)
	l.Lock()
	defer l.Unlock()
	root, err := s.openContent(site)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := o.change(func() error {
		if err := checkClear(root, site); err != nil {
			return err
		}
		// First, so that no dump of the files before is loaded beside none.
		names, err := s.expectDatabases(site, "")
		if err != nil {
			return err
		}
		if err := clearContentDir(root, site.ContentDir()); err != nil {
			return err
		}
		return s.takeDumps(site, "", names)
	}); err != nil {
		return err
	}
	return s.renewExpiryLocked(&o, site)
}

// checkClear says before the site's content root is emptied whether everything
// in it can go, and what a swap of a database set aside beside it: a site is
// replaced as a whole or stays as it is. nil, or ErrReadOnly with the folder
// that keeps something. The caller holds the site lock.
func checkClear(root *os.Root, site *Site) error {
	if err := fsx.CheckRemove(root, "."); err != nil {
		return readOnly(err)
	}
	folder, err := os.OpenRoot(site.dir)
	if err != nil {
		return err
	}
	defer folder.Close()
	aside, err := databaseSwaps(folder)
	if err != nil {
		return err
	}
	for _, name := range aside {
		if err := fsx.CheckRemove(folder, name); err != nil {
			return readOnly(err)
		}
	}
	return nil
}

// clearContentDir empties the content root at dir, also one an FTP client
// left read-only. The caller holds the site lock.
func clearContentDir(root *os.Root, dir string) error {
	return fsx.ChangeIn(root, "any", func() error {
		entries, err := os.ReadDir(dir)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		for _, e := range entries {
			// Sitebin's own markers survive a replace. They are not the caller's
			// files, and dropping them would silently change how the site is served
			// — a replace upload would strip the trust marker and harden the site
			// until the next cleanup sweep put it back, which for a site that
			// deploys on every push means breaking itself on every push.
			if e.Name() == SPAMarker || e.Name() == TrustedMarker {
				continue
			}
			if err := removeUnlocked(filepath.Join(dir, e.Name())); err != nil {
				return err
			}
		}
		return nil
	})
}

// removeUnlocked removes the tree at p. A folder in it that a container left
// without permissions does not keep it (fsx.RemoveAll).
func removeUnlocked(p string) error {
	err := os.RemoveAll(p)
	if !errors.Is(err, fs.ErrPermission) {
		return err
	}
	root, oerr := os.OpenRoot(filepath.Dir(p))
	if oerr != nil {
		return err
	}
	defer root.Close()
	return fsx.RemoveAll(root, filepath.Base(p))
}

// MaxEditableBytes caps files that can be read for in-browser editing.
const MaxEditableBytes = 2 << 20

// ReadContentFile returns the bytes of a content file (for the in-browser
// editor). Files larger than MaxEditableBytes are refused, a folder or a link
// is ErrBadPath, and a pipe, socket or device a container made is
// ErrNotFound: it is no content.
func (s *Store) ReadContentFile(site *Site, relPath string) ([]byte, error) {
	rel, err := CleanRelPath(relPath)
	if err != nil {
		return nil, err
	}
	root, err := s.openContent(site)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	p := filepath.FromSlash(rel)
	fi, err := root.Lstat(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotFound
		}
		return nil, ErrBadPath
	}
	if fsx.Special(fi.Mode()) {
		return nil, ErrNotFound
	}
	if !fi.Mode().IsRegular() {
		return nil, ErrBadPath
	}
	f, fi, err := fsx.OpenToRead(root, p)
	if err != nil {
		if os.IsNotExist(err) || errors.Is(err, fsx.ErrNotRegular) {
			return nil, ErrNotFound // gone, or swapped, since the Lstat
		}
		return nil, err
	}
	defer f.Close()
	if fi.Size() > MaxEditableBytes {
		return nil, ErrTooLarge
	}
	b, err := io.ReadAll(io.LimitReader(f, MaxEditableBytes+1))
	if err == nil && len(b) > MaxEditableBytes {
		return nil, ErrTooLarge // it grew
	}
	return b, err
}

// ZipContent writes a zip archive of the site's content files to w as it
// walks them (zipstream: media stored, the rest deflated fast, each file's
// time kept). Nothing is spooled; a client that stops reading stops the walk.
// A folder that cannot be read fails it (ErrUnreadable): an archive that
// lacks some of the site must not look complete.
func (s *Store) ZipContent(site *Site, w io.Writer) error {
	root, err := s.openContent(site)
	if err != nil {
		return err
	}
	defer root.Close()
	zw := zipstream.NewWriter(w)
	walkErr := fsx.WalkAll(root, func(name string, fi fs.FileInfo, _ func() (string, error)) error {
		// Regular files only: a symlink is never followed out of the site,
		// and a socket or pipe has no bytes to archive.
		if !fi.Mode().IsRegular() {
			return nil
		}
		// Sitebin's own markers (and any top-level ".sitebin-" name, which
		// CleanRelPath refuses) stay out: one of them in the archive failed
		// the whole re-upload of a downloaded ZIP.
		if !strings.Contains(name, "/") && strings.HasPrefix(strings.ToLower(name), ".sitebin-") {
			return nil
		}
		src, fi, err := fsx.OpenRegular(root, name)
		if err != nil {
			return nil // vanished or swapped for something else since the walk saw it
		}
		defer src.Close()
		zf, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zipstream.Method(name), Modified: fi.ModTime()})
		if err != nil {
			return err
		}
		_, err = io.Copy(zf, src)
		return err
	}, walkedPast)
	if closeErr := zw.Close(); walkErr == nil {
		return closeErr
	}
	return walkErr
}

// ListFiles returns the site's user files sorted by path. What lies in a
// folder that cannot be read is left out; ListDir names such a folder. When
// it is the content folder itself there is nothing to list: ErrUnreadable.
func (s *Store) ListFiles(site *Site) ([]FileInfo, error) {
	out := []FileInfo{}
	root, err := openReadable(site.ContentDir())
	if err != nil {
		if os.IsNotExist(err) {
			return out, nil
		}
		return nil, err
	}
	defer root.Close()
	err = fsx.WalkAll(root, func(p string, fi fs.FileInfo, _ func() (string, error)) error {
		if !fi.Mode().IsRegular() {
			return nil // directories, and links or sockets a container left
		}
		if isMarker(p) {
			return nil // internal marker, not a user file
		}
		out = append(out, FileInfo{Path: p, Size: fi.Size()})
		return nil
	}, func(p string, err error) error {
		if err = walkedPast(p, err); errors.Is(err, ErrUnreadable) {
			return nil
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}
