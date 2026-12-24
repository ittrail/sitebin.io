package ftp

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/spf13/afero"

	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/provenance"
	"github.com/ittrail/sitebin.io/internal/store"
)

// errQuota is returned when a write would exceed the site's byte/file caps.
var errQuota = errors.New("site storage limit exceeded")

// quotaFs is the per-session filesystem handed to an FTP client. It is rooted
// at the site's content directory (via rootFs, which confines every path —
// symlinks included — with os.Root), rejects reserved/invalid names on
// mutation via the store's path rules, and enforces the site's byte and
// file-count caps on writes.
type quotaFs struct {
	afero.Fs // rootFs over root
	root     string
	maxBytes int64
	maxFiles int
	// onWrite, when set, is told about every write that succeeded, for the
	// site's provenance log.
	onWrite func(action, path string)
	// usedOutside, when set, is what the site holds against maxBytes beyond
	// root (see Session.UsedOutside).
	usedOutside func() int64
	// guard, when set, stages writes and checks renames (see Guard).
	guard Guard
	// stands, when set, is asked before every command (see Session.Stands).
	stands func() error
	// writing, when set, is told of every file that is opened for writing, and
	// done when it is closed.
	writing func() (done func())
}

// over says why the session may do nothing any more, or nil. Every method that
// is a client's command begins with it.
func (q *quotaFs) over() error {
	if q.stands == nil {
		return nil
	}
	return q.stands()
}

// Open and Stat are rootFs's, for a session that still stands.
func (q *quotaFs) Open(name string) (afero.File, error) {
	if err := q.over(); err != nil {
		return nil, err
	}
	return q.Fs.Open(name)
}

func (q *quotaFs) Stat(name string) (os.FileInfo, error) {
	if err := q.over(); err != nil {
		return nil, err
	}
	return q.Fs.Stat(name)
}

// wrote reports a successful write to onWrite.
func (q *quotaFs) wrote(action, path string) {
	if q.onWrite != nil {
		q.onWrite(action, strings.TrimPrefix(filepath.ToSlash(path), "/"))
	}
}

func newQuotaFs(root string, maxBytes int64, maxFiles int) *quotaFs {
	return &quotaFs{Fs: rootFs{dir: root}, root: root, maxBytes: maxBytes, maxFiles: maxFiles}
}

// cleanName validates an FTP path against the store's rules (no traversal, no
// reserved top-level names). The root itself is allowed.
func cleanName(name string) (string, error) {
	rel := strings.TrimPrefix(filepath.ToSlash(name), "/")
	if rel == "" || rel == "." {
		return "", nil // the root directory
	}
	if _, err := store.CleanRelPath(rel); err != nil {
		return "", err
	}
	return rel, nil
}

// usage returns the current byte and file totals under root. Bytes in a
// folder that cannot be read are an error: a session could never be held to
// its cap with them.
func (q *quotaFs) usage() (bytes int64, files int, err error) {
	root, err := os.OpenRoot(q.root)
	if err != nil {
		return 0, 0, err
	}
	defer root.Close()
	err = fsx.WalkAll(root, func(_ string, info fs.FileInfo, _ func() (string, error)) error {
		if info.Mode().IsRegular() {
			bytes += info.Size()
			files++
		}
		return nil
	}, func(_ string, err error) error {
		if errors.Is(err, fsx.ErrNotDir) {
			return nil // no folder any more: a container swapped it
		}
		return err
	})
	return bytes, files, err
}

func (q *quotaFs) Create(name string) (afero.File, error) {
	return q.OpenFile(name, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
}

func (q *quotaFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	if err := q.over(); err != nil {
		return nil, err
	}
	writing := flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_APPEND) != 0
	if !writing {
		return q.Fs.OpenFile(name, flag, perm)
	}
	done, open := func() {}, false
	if q.writing != nil {
		done = q.writing()
	}
	defer func() {
		if !open {
			done()
		}
	}()
	rel, err := cleanName(name)
	if err != nil || rel == "" {
		return nil, errQuota // reject writes to the root / invalid names
	}
	used, count, err := q.usage()
	if err != nil {
		return nil, err
	}
	if q.usedOutside != nil {
		used += q.usedOutside()
	}
	var existing int64
	if fi, err := q.Fs.Stat(name); err == nil {
		// Only a truncating open replaces the file; an append keeps every
		// byte, so nothing comes back to the budget. (A folder has no bytes
		// of its own to give back.)
		if flag&os.O_TRUNC != 0 && fi.Mode().IsRegular() {
			existing = fi.Size()
		}
	} else if count+1 > q.maxFiles {
		return nil, errQuota
	}
	remaining := q.maxBytes - (used - existing)
	if remaining < 0 && flag&os.O_TRUNC == 0 {
		// Nothing could be written, and a resumed transfer begins with a copy
		// of the whole file.
		return nil, errQuota
	}
	var f afero.File
	if q.guard != nil {
		f, err = q.guard.Stage(filepath.FromSlash(rel), flag, perm)
	} else {
		f, err = q.Fs.OpenFile(name, flag, perm)
	}
	if err != nil {
		return nil, err
	}
	open = true
	q.wrote(provenance.ActionUpload, rel)
	return &quotaFile{File: f, remaining: remaining, done: sync.OnceFunc(done)}, nil
}

func (q *quotaFs) Mkdir(name string, perm os.FileMode) error {
	if err := q.over(); err != nil {
		return err
	}
	rel, err := cleanName(name)
	if err == nil {
		err = store.CheckFolderDepth(rel)
	}
	if err != nil {
		return err
	}
	return q.done(provenance.ActionMkdir, name, q.makeFolder(func() error { return q.Fs.Mkdir(name, perm) }))
}

func (q *quotaFs) MkdirAll(path string, perm os.FileMode) error {
	if err := q.over(); err != nil {
		return err
	}
	rel, err := cleanName(path)
	if err == nil {
		err = store.CheckFolderDepth(rel)
	}
	if err != nil {
		return err
	}
	return q.done(provenance.ActionMkdir, path, q.makeFolder(func() error { return q.Fs.MkdirAll(path, perm) }))
}

// check asks the guard, when there is one, whether the site may still change.
func (q *quotaFs) check() error {
	if q.guard == nil {
		return nil
	}
	return q.guard.Check()
}

// change runs fn, a change to the tree that is not a transfer, through the
// guard (Guard.Change), when there is one.
func (q *quotaFs) change(fn func() error) error {
	if q.guard == nil {
		return fn()
	}
	return q.guard.Change(fn)
}

// makeFolder is check and change for a command that makes folders
// (Guard.MakeFolder).
func (q *quotaFs) makeFolder(fn func() error) error {
	if q.guard == nil {
		return fn()
	}
	return q.guard.MakeFolder(fn)
}

func (q *quotaFs) Rename(oldname, newname string) error {
	if err := q.over(); err != nil {
		return err
	}
	o, err := cleanName(oldname)
	if err != nil {
		return err
	}
	n, err := cleanName(newname)
	if err != nil {
		return err
	}
	moved := strings.TrimPrefix(filepath.ToSlash(oldname), "/") + " → " + strings.TrimPrefix(filepath.ToSlash(newname), "/")
	if q.guard != nil {
		if o == "" || n == "" {
			return errQuota // the root itself
		}
		return q.done(provenance.ActionMove, moved, q.guard.Rename(filepath.FromSlash(o), filepath.FromSlash(n)))
	}
	return q.done(provenance.ActionMove, moved, q.Fs.Rename(oldname, newname))
}

func (q *quotaFs) Remove(name string) error {
	if err := q.over(); err != nil {
		return err
	}
	if _, err := cleanName(name); err != nil {
		return err
	}
	if err := q.check(); err != nil {
		return err
	}
	return q.done(provenance.ActionDeleteFile, name, q.change(func() error { return q.Fs.Remove(name) }))
}

func (q *quotaFs) RemoveAll(path string) error {
	if err := q.over(); err != nil {
		return err
	}
	if _, err := cleanName(path); err != nil {
		return err
	}
	if err := q.check(); err != nil {
		return err
	}
	return q.done(provenance.ActionDeleteFile, path, q.change(func() error { return q.Fs.RemoveAll(path) }))
}

// Chmod (SITE CHMOD), Chown (SITE CHOWN) and Chtimes (MFMT) change the
// tree, so they report like any write; the trail shows them as a property
// change, as WebDAV's do.
func (q *quotaFs) Chmod(name string, mode os.FileMode) error {
	if err := q.over(); err != nil {
		return err
	}
	if _, err := cleanName(name); err != nil {
		return err
	}
	return q.done(provenance.ActionProps, name, q.change(func() error { return q.Fs.Chmod(name, mode) }))
}

func (q *quotaFs) Chown(name string, uid, gid int) error {
	if err := q.over(); err != nil {
		return err
	}
	if _, err := cleanName(name); err != nil {
		return err
	}
	return q.done(provenance.ActionProps, name, q.change(func() error { return q.Fs.Chown(name, uid, gid) }))
}

func (q *quotaFs) Chtimes(name string, atime, mtime time.Time) error {
	if err := q.over(); err != nil {
		return err
	}
	if _, err := cleanName(name); err != nil {
		return err
	}
	return q.done(provenance.ActionProps, name, q.change(func() error { return q.Fs.Chtimes(name, atime, mtime) }))
}

// done reports a write to onWrite when it succeeded — or happened and held
// the site, which is a write the trail must show — and passes err on.
func (q *quotaFs) done(action, path string, err error) error {
	if err == nil || errors.Is(err, store.ErrHeld) {
		q.wrote(action, path)
	}
	return err
}

// quotaFile aborts a transfer that would exceed the site's byte budget.
type quotaFile struct {
	afero.File
	remaining int64
	done      func()
	wrote     bool
}

// refuse has the file discarded and answers why: part of it is not what the
// client sent, and the file it was to replace stays as it is.
func (f *quotaFile) refuse(why error) error {
	if a, ok := f.File.(interface{ Abandon(error) }); ok {
		a.Abandon(why)
	}
	return why
}

// TransferError implements ftpserver.FileTransferError. A connection that broke
// leaves what arrived, for the client to go on with; one that sent nothing, or
// never came, changes nothing.
func (f *quotaFile) TransferError(err error) {
	if !f.wrote {
		f.refuse(err)
	}
}

func (f *quotaFile) Close() error {
	defer f.done()
	return f.File.Close()
}

func (f *quotaFile) Write(p []byte) (int, error) {
	if int64(len(p)) > f.remaining {
		return 0, f.refuse(errQuota)
	}
	n, err := f.File.Write(p)
	f.wrote = f.wrote || n > 0
	f.remaining -= int64(n)
	return n, err
}

func (f *quotaFile) WriteString(s string) (int, error) { return f.Write([]byte(s)) }

func (f *quotaFile) WriteAt(p []byte, off int64) (int, error) {
	if int64(len(p)) > f.remaining {
		return 0, f.refuse(errQuota)
	}
	n, err := f.File.WriteAt(p, off)
	f.wrote = f.wrote || n > 0
	f.remaining -= int64(n)
	return n, err
}
