package store

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"

	"github.com/ittrail/sitebin.io/internal/abuse"
	"github.com/ittrail/sitebin.io/internal/fsx"
)

// StagedFile is a write into one of a site's files that becomes visible
// only when it is closed: the bytes go to a temp file beside the target, and
// Close scans the result, settles the abuse guard's verdict in meta.json and
// only then renames it into place. It is how WebDAV and FTP — whose clients
// write through a file handle rather than hand the store a stream — keep the
// guard's promise that nothing it holds is ever served.
//
// It embeds the temp file, so it is an *os.File for everything but Close.
type StagedFile struct {
	*os.File
	s        *Store
	site     *Site
	rel      string // native, relative to the content root
	tmp      string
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
}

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
	if dir := filepath.Dir(rel); dir != "." {
		// The target's folder must exist, as for a plain open.
		if fi, err := root.Stat(dir); err != nil || !fi.IsDir() {
			return nil, os.ErrNotExist
		}
	}
	tmp := rel + ".sbtmp-" + randomSuffix()[:8]
	f, err := root.OpenFile(tmp, os.O_RDWR|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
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
	return f.File.Write(p)
}

func (f *StagedFile) WriteAt(p []byte, off int64) (int, error) {
	if err := f.fill(); err != nil {
		return 0, err
	}
	f.dirty = true
	return f.File.WriteAt(p, off)
}

func (f *StagedFile) WriteString(s string) (int, error) { return f.Write([]byte(s)) }

func (f *StagedFile) Truncate(size int64) error {
	if err := f.fill(); err != nil {
		return err
	}
	f.dirty = true
	return f.File.Truncate(size)
}

// ReadFrom is what io.Copy uses on an *os.File; without this override it
// would reach the embedded file's and the write would go unnoticed.
func (f *StagedFile) ReadFrom(r io.Reader) (int64, error) {
	if err := f.fill(); err != nil {
		return 0, err
	}
	f.dirty = true
	return f.File.ReadFrom(r)
}

// Close commits the file: scanned, settled, renamed into place. It returns a
// *HeldError when the content held the site (the file is in place, as
// evidence), ErrLocked when the site was locked while the file was written
// (the file is discarded), and ErrNotFound when the site is gone.
func (f *StagedFile) Close() error {
	if f.closed {
		return os.ErrClosed
	}
	f.closed = true
	if err := f.File.Close(); err != nil {
		f.discard()
		return err
	}
	if !f.dirty || f.fillErr != nil {
		f.discard()
		return nil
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
	return f.s.commitStagedLocked(&o, f.site, f.tmp, f.rel)
}

func (f *StagedFile) discard() {
	if root, err := f.s.openContent(f.site); err == nil {
		root.Remove(f.tmp)
		root.Close()
	}
}

// commitStagedLocked scans tmp as the file rel, settles the verdict and
// renames tmp to rel, as changes of o. The caller holds the site lock.
func (s *Store) commitStagedLocked(o *op, site *Site, tmp, rel string) error {
	root, err := s.openContent(site)
	if err != nil {
		return err
	}
	defer root.Close()
	meta, err := readMeta(site.dir)
	if err != nil {
		root.Remove(tmp)
		if os.IsNotExist(err) {
			return ErrNotFound
		}
		return err
	}
	// A lock placed while the file was being written: the transfer is
	// refused, as a replace that began before the lock is.
	if meta.Locked != nil {
		root.Remove(tmp)
		return ErrLocked
	}
	held, err := s.checkLocked(o, site, root, tmp, rel)
	if err != nil {
		root.Remove(tmp)
		return err
	}
	if err := o.change(func() error { return root.Rename(tmp, rel) }); err != nil {
		root.Remove(tmp)
		return err
	}
	if held != nil {
		return held
	}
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
// its new place, or in a folder moved there, is refused (CheckMove).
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
	// A site locked since the session began (FTP asks only at login) keeps
	// its evidence where it is.
	if err := s.CheckUnlocked(site); err != nil {
		return err
	}
	root, err := s.openContent(site)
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
		if held, err = s.checkLocked(&o, site, root, oldRel, newRel); err != nil {
			return err
		}
	}
	if err := o.change(func() error { return root.Rename(oldRel, newRel) }); err != nil {
		return err
	}
	if held != nil {
		return held
	}
	return nil
}
