package store

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/internal/abuse"
	"github.com/ittrail/sitebin.io/internal/fsx"
)

// StagedFile is a write into one of a site's files that becomes visible
// only when it is closed: the bytes go to a temp file in the store's tmp/, and
// Close scans the result, settles the abuse guard's verdict in meta.json and
// only then renames it into place. It is how WebDAV and FTP — whose clients
// write through a file handle rather than hand the store a stream — keep the
// guard's promise that nothing it holds is ever served.
//
// Until then nothing of it lies in the site's folder, where it would be served,
// listed and counted, and move with the folder around it.
//
// It embeds the temp file, so it is an *os.File for everything but Close.
type StagedFile struct {
	*os.File
	s        *Store
	site     *Site
	rel      string // native, relative to the content root
	tmp      string // its name in tmp/
	lockHeld bool
	// dirty is set by any write. A handle opened read-write and never
	// written (WebDAV's PROPPATCH does this) is discarded on Close instead
	// of committing an identical copy.
	dirty  bool
	closed bool
	// pending says the existing content has yet to be copied in (see fill);
	// appends that the handle was opened O_APPEND.
	pending, appends bool
	fillErr          error
	failed           error            // see Abandon
	allowed          func(Meta) error // see AllowedBy
}

// AllowedBy has Close ask ok, under the site lock and with the site's settings
// as they are then, whether the file may still go in: ok's error discards it,
// and is what Close answers. For a caller whose client may write for a long
// time after it was let in.
func (f *StagedFile) AllowedBy(ok func(Meta) error) { f.allowed = ok }

// Abandon has Close discard the file, and answer err unless there was an error
// before. Every write that fails does this by itself, and a ReadFrom whose
// source does: what is there is not what the client sent, and the file it was
// to replace stays as it is. A nil err does nothing.
func (f *StagedFile) Abandon(err error) {
	if f.failed == nil {
		f.failed = err
	}
}

// stagedPrefix begins the name of a staged write's temp file in tmp/, followed
// by the site's view id and a random part.
const stagedPrefix = "write-"

// OpenStaged opens rel (native, relative to the content root, already
// validated as an upload path) for writing through a StagedFile. flag is the
// caller's os.OpenFile flag: without O_TRUNC the existing content is copied
// into the temp file first, so an append or a resumed transfer continues
// where the file ended. lockHeld says whether the caller already holds the
// site lock (the WebDAV handler does for its mutating methods), so Close
// must not take it again.
func (s *Store) OpenStaged(site *Site, rel string, flag int, perm os.FileMode, lockHeld bool) (*StagedFile, error) {
	if err := CheckFileDepth(rel); err != nil {
		return nil, err
	}
	o, err := s.begin()
	if err != nil {
		return nil, err
	}
	defer o.done()
	root, err := s.openContent(site)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	exists := false
	switch fi, err := root.Lstat(rel); {
	case err == nil && fi.Mode().IsRegular():
		exists = true
		if flag&os.O_EXCL != 0 && flag&os.O_CREATE != 0 {
			return nil, os.ErrExist
		}
	case err == nil && !fsx.Special(fi.Mode()), err != nil && !os.IsNotExist(err):
		return nil, ErrBadPath
	case flag&os.O_CREATE == 0:
		return nil, os.ErrNotExist
	}
	// A pipe, socket or device a container made is no file of the site: it
	// reads as missing, and the commit's rename replaces it.
	if !parentThere(root, rel) { // as for a plain open
		return nil, os.ErrNotExist
	}
	if err := os.MkdirAll(s.tmpDir(), 0o755); err != nil {
		return nil, err
	}
	tmp := stagedPrefix + site.ViewID + "-" + randomSuffix()
	s.staging.Store(tmp, filepath.ToSlash(rel))
	f, err := os.OpenFile(filepath.Join(s.tmpDir(), tmp), os.O_RDWR|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		s.staging.Delete(tmp)
		return nil, err
	}
	sf := &StagedFile{File: f, s: s, site: site, rel: rel, tmp: tmp, lockHeld: lockHeld,
		// a new file, or an existing one truncated, is a change even if
		// nothing is ever written to it
		dirty: !exists || flag&os.O_TRUNC != 0,
		// the existing content is copied in on first use, not here: a
		// handle opened read-write and never touched (WebDAV's PROPPATCH,
		// which some clients send after every PUT) costs no copy
		pending: exists && flag&os.O_TRUNC == 0,
		appends: flag&os.O_APPEND != 0,
	}
	return sf, nil
}

// Arriving names a file, by its slash path, that is being written into the site
// through a StagedFile right now. It is none of the site's until it is whole.
func (s *Store) Arriving(viewID string) (rel string, ok bool) {
	s.staging.Range(func(tmp, r any) bool {
		if strings.HasPrefix(tmp.(string), stagedPrefix+viewID+"-") {
			rel, ok = r.(string)
		}
		return !ok
	})
	return rel, ok
}

// parentThere reports whether the folder that rel lies in exists.
func parentThere(root *os.Root, rel string) bool {
	fi, err := root.Stat(filepath.Dir(rel))
	return err == nil && fi.IsDir()
}

// tmpUploads begin the names in tmp/ that an upload can leave there when the
// process ends: over WebDAV or FTP, of several files at once (replace.go), and
// of a ZIP archive (httpapi).
var tmpUploads = []string{stagedPrefix, replaceTmpPrefix, "sitebin-zip-"}

// SweepTmp removes the uploads that a crash left in tmp/: older than any that
// another process may still be writing, and none that is open here. They count
// toward no quota, so nothing else would ever notice them.
func (s *Store) SweepTmp(now time.Time) {
	o, err := s.begin()
	if err != nil {
		return
	}
	defer o.done()
	entries, err := os.ReadDir(s.tmpDir())
	if err != nil {
		return
	}
	for _, e := range entries {
		if _, open := s.staging.Load(e.Name()); open ||
			!slices.ContainsFunc(tmpUploads, func(p string) bool { return strings.HasPrefix(e.Name(), p) }) {
			continue
		}
		if fi, err := e.Info(); err == nil && now.Sub(fi.ModTime()) > staleStagingAge {
			os.RemoveAll(filepath.Join(s.tmpDir(), e.Name()))
		}
	}
}

// TmpPath is a new name in tmp/ for a file that is written there in full before
// it is renamed into the site. What a crash leaves of one, SweepTmp clears.
func (s *Site) TmpPath() string {
	return filepath.Join(s.dir, "..", "..", tmpDirName, stagedPrefix+s.ViewID+"-"+randomSuffix())
}

// fill copies the existing content into the temp file the first time the
// handle is used, leaving the offset at the start (or at the end, for an
// append), as a plain open of the file would have.
func (f *StagedFile) fill() error {
	if !f.pending {
		return f.fillErr
	}
	f.pending = false
	root, err := f.s.openContent(f.site)
	if err == nil {
		var src *os.File
		if src, _, err = fsx.OpenToRead(root, f.rel); err == nil {
			_, err = io.Copy(f.File, src)
			src.Close()
		}
		root.Close()
	}
	if err == nil && !f.appends {
		_, err = f.File.Seek(0, io.SeekStart)
	}
	f.fillErr = err
	f.Abandon(err)
	return err
}

func (f *StagedFile) Read(p []byte) (int, error) {
	if err := f.fill(); err != nil {
		return 0, err
	}
	return f.File.Read(p)
}

func (f *StagedFile) ReadAt(p []byte, off int64) (int, error) {
	if err := f.fill(); err != nil {
		return 0, err
	}
	return f.File.ReadAt(p, off)
}

func (f *StagedFile) Seek(off int64, whence int) (int64, error) {
	if err := f.fill(); err != nil {
		return 0, err
	}
	return f.File.Seek(off, whence)
}

func (f *StagedFile) Stat() (os.FileInfo, error) {
	if err := f.fill(); err != nil {
		return nil, err
	}
	return f.File.Stat()
}

func (f *StagedFile) Write(p []byte) (int, error) {
	if err := f.fill(); err != nil {
		return 0, err
	}
	f.dirty = true
	n, err := f.File.Write(p)
	f.Abandon(err)
	return n, err
}

func (f *StagedFile) WriteAt(p []byte, off int64) (int, error) {
	if err := f.fill(); err != nil {
		return 0, err
	}
	f.dirty = true
	n, err := f.File.WriteAt(p, off)
	f.Abandon(err)
	return n, err
}

func (f *StagedFile) WriteString(s string) (int, error) { return f.Write([]byte(s)) }

func (f *StagedFile) Truncate(size int64) error {
	if err := f.fill(); err != nil {
		return err
	}
	f.dirty = true
	err := f.File.Truncate(size)
	f.Abandon(err)
	return err
}

// ReadFrom is what io.Copy uses on an *os.File; without this override it
// would reach the embedded file's and the write would go unnoticed.
func (f *StagedFile) ReadFrom(r io.Reader) (int64, error) {
	if err := f.fill(); err != nil {
		return 0, err
	}
	f.dirty = true
	n, err := f.File.ReadFrom(r)
	f.Abandon(err)
	return n, err
}

// Close commits the file: counted, scanned, settled, renamed into place. It
// returns a *HeldError when the content held the site (the file is in place,
// as evidence), ErrLocked when the site was locked while the file was written,
// ErrTooLarge or ErrTooManyFiles when the site has no room for it (the file is
// discarded), ErrNotFound when the site is gone, and what it was abandoned for
// (Abandon).
func (f *StagedFile) Close() error {
	if f.closed {
		return os.ErrClosed
	}
	f.closed = true
	defer f.s.staging.Delete(f.tmp)
	f.Abandon(f.File.Close())
	if f.failed != nil || !f.dirty {
		f.discard()
		return f.failed
	}
	// The commit is an op of its own: the handle may be written for as long
	// as the client streams, and no op stays in flight for that.
	o, err := f.s.begin()
	if err != nil {
		f.discard()
		return err
	}
	defer o.done()
	if f.lockHeld {
		o.borrowSite(f.site.ViewID)
		defer o.release(f.site.ViewID)
	} else {
		l := o.lockSite(f.site.ViewID)
		l.Lock()
		defer l.Unlock()
	}
	return f.s.commitStagedLocked(&o, f.site, f.tmp, f.rel, f.allowed)
}

func (f *StagedFile) discard() { os.Remove(filepath.Join(f.s.tmpDir(), f.tmp)) }

// stagedRoom checks the site's caps with a file of size bytes at rel in root,
// and answers what the site holds then. Everything but the write itself is
// measured here, under the site lock, whatever its caller found when the write
// began: another one may have been committed since, on this site or on another
// of its owner. Those that are still open count when they are committed.
func (s *Store) stagedRoom(site *Site, root *os.Root, rel string, size int64) (after int64, err error) {
	u, err := s.SiteUsage(site)
	if err != nil {
		return 0, err
	}
	after = u.Bytes() + size
	if old, err := root.Lstat(rel); err == nil && old.Mode().IsRegular() {
		after -= old.Size()
	} else if u.Files+1 > s.EffMaxFiles(site) {
		return 0, ErrTooManyFiles
	}
	if maxBytes, account := s.ByteCap(site); after > maxBytes {
		return 0, refusal(ErrTooLarge, account)
	}
	return after, nil
}

// commitStagedLocked checks the caps, scans tmp (in tmp/) as the file rel,
// settles the verdict and renames tmp to rel, as changes of o. allowed may
// refuse it (StagedFile.AllowedBy). Refused, tmp is gone and nothing changed.
// The caller holds the site lock.
func (s *Store) commitStagedLocked(o *op, site *Site, tmp, rel string, allowed func(Meta) error) error {
	staged, err := os.OpenRoot(s.tmpDir())
	if err != nil {
		return err
	}
	defer staged.Close()
	defer staged.Remove(tmp) // nothing, once it has moved
	// A lock placed while the file was being written: the transfer is
	// refused, as a replace that began before the lock is.
	meta, err := unlockedMeta(site)
	if err != nil {
		return err
	}
	if allowed != nil {
		if err := allowed(meta); err != nil {
			return err
		}
	}
	// The mode decides where the content lives: it is measured, and the file
	// goes in, where it is now, not where it was when the upload began.
	now := *site
	now.Meta = meta
	root, err := s.openContent(&now)
	if err != nil {
		return err
	}
	defer root.Close()
	// Before the verdict is settled: a file with no place to go holds no site.
	if !parentThere(root, rel) {
		return os.ErrNotExist
	}
	fi, err := staged.Lstat(tmp)
	if err != nil {
		return err
	}
	after, err := s.stagedRoom(&now, root, rel, fi.Size())
	if err != nil {
		return err
	}
	held, err := s.checkLocked(o, &now, staged, tmp, rel)
	if err != nil {
		return err
	}
	if err := o.change(func() error { return fsx.Rename(staged, tmp, root, rel) }); err != nil {
		return err
	}
	if held != nil {
		return held
	}
	s.acct.note(&now, after, true)
	return nil
}

// checkLocked scans the file at src in root as if it were at dst and
// settles the verdict. It returns the hold when the site is now held, and an
// error when the check itself failed. The caller holds the site lock.
func (s *Store) checkLocked(o *op, site *Site, root *os.Root, src, dst string) (*HeldError, error) {
	sc := s.newScan(filepath.ToSlash(dst))
	if sc == nil {
		return nil, nil
	}
	in, _, err := fsx.OpenToRead(root, src)
	if err != nil {
		return nil, err
	}
	_, err = feed(sc, in)
	in.Close()
	if err != nil {
		return nil, err
	}
	res := sc.Result()
	if len(res.Hits) == 0 {
		return nil, nil
	}
	ev, err := s.settleLocked(o, site, []abuse.Result{res}, FindingUpload, "", false)
	s.emit(ev)
	var held *HeldError
	if errors.As(err, &held) {
		return held, nil
	}
	return nil, err
}

// RenameChecked renames oldRel to newRel (native, relative to the content
// root, both already validated) the way WebDAV's MOVE and FTP's RNTO need
// it: a regular file whose extension changes is scanned as its new name
// first — kit.txt renamed to kit.html becomes active — and the verdict is
// settled before the rename. Directories, and files keeping their
// extension, are renamed as they are: their content was scanned under a
// name of the same kind when it was written. What would be nested too deep at
// its new place, or in a folder moved there, is refused, and so is a link that
// would leave its folder (CheckMove).
func (s *Store) RenameChecked(site *Site, oldRel, newRel string, lockHeld bool) error {
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	if lockHeld {
		o.borrowSite(site.ViewID)
		defer o.release(site.ViewID)
	} else {
		l := o.lockSite(site.ViewID)
		l.Lock()
		defer l.Unlock()
	}
	// A site locked since the request began keeps its evidence where it is.
	meta, err := unlockedMeta(site)
	if err != nil {
		return err
	}
	now := *site // its files are where its mode says now
	now.Meta = meta
	root, err := s.openContent(&now)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := checkMove(root, oldRel, newRel, false); err != nil {
		return err
	}
	var held *HeldError
	if fi, err := root.Lstat(oldRel); err == nil && fsx.Special(fi.Mode()) {
		return &fs.PathError{Op: "rename", Path: oldRel, Err: fs.ErrNotExist} // no file of the site, as everywhere
	} else if err == nil && fi.Mode().IsRegular() &&
		path.Ext(filepath.ToSlash(oldRel)) != path.Ext(filepath.ToSlash(newRel)) {
		if held, err = s.checkLocked(&o, &now, root, oldRel, newRel); err != nil {
			return err
		}
	}
	if err := o.change(func() error { return moveEntry(root, oldRel, newRel, meta.Container != nil) }); err != nil {
		return err
	}
	if held != nil {
		return held
	}
	return nil
}

// ErrLinkMove refuses to move a link to where it could lie at the top of a
// site's files. The folders there are what the container runtime mounts, and
// Docker follows a link it finds in the place of one, out of the site too.
var ErrLinkMove = fmt.Errorf("%w: a link cannot be moved to another folder, and none can be at the top of the site's files", ErrBadPath)

func isLink(fi fs.FileInfo) bool { return fi.Mode()&fs.ModeSymlink != 0 }

// sameFolder reports whether both are the same folder, whatever led to it.
func sameFolder(a, b *os.Root) (bool, error) {
	fa, err := a.Stat(".")
	if err != nil {
		return false, err
	}
	fb, err := b.Stat(".")
	if err != nil {
		return false, err
	}
	return os.SameFile(fa, fb), nil
}

// renameBeside renames from to to, both native, relative to root and in the
// same folder, which is looked up once. A container can swap a folder of its
// own for a link at any time, so a rename that looks the folder up for each
// name could take a link the container made out of the folder it is in.
func renameBeside(root *os.Root, from, to string) error {
	dir, err := root.OpenRoot(filepath.Dir(from))
	if err != nil {
		return err
	}
	defer dir.Close()
	if fi, err := dir.Lstat(filepath.Base(from)); err == nil && isLink(fi) {
		if top, err := sameFolder(root, dir); err != nil {
			return err
		} else if top {
			return ErrLinkMove
		}
	}
	return dir.Rename(filepath.Base(from), filepath.Base(to))
}

// moveEntry renames from to to for RenameChecked. In a site with a container
// project, what is looked at can be something else by the time it is renamed.
// So an entry changes folders there by way of a name at the top of the
// content, where no container can write: what has arrived there is looked at,
// and only a file or a folder goes on.
func moveEntry(root *os.Root, from, to string, project bool) error {
	if filepath.Dir(from) == filepath.Dir(to) {
		return renameBeside(root, from, to)
	}
	if !project {
		return root.Rename(from, to)
	}
	hold := ".moved-" + randomSuffix()[:8]
	if err := root.Rename(from, hold); err != nil {
		return err
	}
	fi, err := root.Lstat(hold)
	if err != nil {
		return err
	}
	if isLink(fi) || fsx.Special(fi.Mode()) {
		// Swapped in since checkMove looked. It does not go back: by now from
		// may lead somewhere else.
		root.Remove(hold)
		return ErrLinkMove
	}
	if err := root.Rename(hold, to); err != nil {
		if back := root.Rename(hold, from); back != nil {
			return fmt.Errorf("%w; it is called %s now", err, hold)
		}
		return err
	}
	return nil
}
