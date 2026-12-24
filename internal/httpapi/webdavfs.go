package httpapi

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/net/webdav"

	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/store"
)

// siteFS is the webdav.FileSystem every DAV method goes through. It applies
// the store's path rules to every name it is handed, so no method — present
// or future — can reach a reserved name, whatever the handler above it
// remembered to check.
//
// It exists because of LOCK: x/net/webdav creates a missing lock target with
// O_CREATE (a lock-null resource, which desktop clients rely on before their
// first PUT), and the handler's per-method validation did not list LOCK. One
// request could therefore write /.sitebin-trusted into the content root and
// switch the anti-phishing headers off for the site. Validating at the
// filesystem is the fix that cannot be forgotten per method.
//
// It also enforces the site's caps on creation by a LOCK, for the same
// reason: a created lock-null resource is a file the quota has to count, and
// the DAV library does not hear when its commit is refused, as it does for
// every other method: it would keep the lock.
//
// And it resolves every name through an os.Root, never webdav.Dir, which
// follows symlinks: a container site's folders are written by code Sitebin
// does not control, and a link it plants (app/x -> /data) must not become a
// WebDAV path into the instance secret or another customer's site. A named
// pipe, a socket or a device it leaves there is not there for WebDAV: an open
// of a pipe would never come back.
//
// Every write goes through a store.StagedFile and every rename through
// store.RenameChecked, so the abuse guard settles its verdict before
// anything a client wrote becomes visible.
type siteFS struct {
	st       *store.Store
	site     *store.Site
	maxFiles int
	// lockHeld says the handler holds the site lock for this request (its
	// mutating methods); LOCK does not, and its staged file takes it.
	lockHeld bool
	// full is why a PUT is refused whose body is larger than the room there
	// was for it when it began (http.MaxBytesReader).
	full error

	mu sync.Mutex
	// held is the abuse guard's hold on this request, answered as a 403
	// with its message whatever status the DAV library would have chosen.
	held *store.HeldError
	// cut says the write barrier refused one of this request's changes
	// (store.ErrFollower: the store turned cluster follower while the
	// request ran), answered as the cluster gate's unavailable answer.
	cut bool
	// refused is what else the store refused this request for: a folder
	// nested too deep (store.ErrTooDeep), or a file the site has no room for
	// (a cap, or a folder that cannot be counted), or the caller stopped
	// managing the site while the request ran (errStandingGone). Answered by
	// davRefused.
	refused error
}

func newSiteFS(st *store.Store, site *store.Site, lockHeld bool) *siteFS {
	return &siteFS{st: st, site: site, maxFiles: st.EffMaxFiles(site), lockHeld: lockHeld}
}

// unlocked refuses a change the store does not make itself (a delete, a
// folder) once the site is locked: the gate let this request in, but a hold
// may have landed since — a staged write of this very request, or a
// parallel one. Mutating methods hold the site lock, so the read is current.
func (f *siteFS) unlocked() error {
	if err := f.st.CheckUnlocked(f.site); err != nil {
		f.note(err)
		return os.ErrPermission
	}
	return nil
}

// note remembers, for the response, a refusal the DAV library cannot
// answer: the abuse guard's hold, the write barrier's (ErrFollower), or what
// else a client is told why (refused), a caller who no longer manages the
// site included. It answers err.
func (f *siteFS) note(err error) error {
	var h *store.HeldError
	switch {
	case err == nil:
	case errors.As(err, &h):
		f.mu.Lock()
		f.held = h
		f.mu.Unlock()
	case errors.Is(err, store.ErrFollower):
		f.mu.Lock()
		f.cut = true
		f.mu.Unlock()
	case errors.Is(err, store.ErrTooDeep), errors.Is(err, store.ErrTooLarge),
		errors.Is(err, store.ErrTooManyFiles), errors.Is(err, store.ErrUnreadable),
		errors.Is(err, errStandingGone):
		f.mu.Lock()
		f.refused = err
		f.mu.Unlock()
	}
	return err
}

// noted is what note remembered in refused.
func (f *siteFS) noted() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.refused
}

// davRefused answers act with why the store refused a write: no room as a
// WebDAV client knows it (507), anything else as the API does.
func davRefused(w http.ResponseWriter, err error, act actor) {
	switch {
	case errors.Is(err, store.ErrAccountFull): // before ErrTooLarge, which it also is
		http.Error(w, msgAccountFull, http.StatusInsufficientStorage)
	case errors.Is(err, store.ErrTooLarge):
		http.Error(w, "site size limit exceeded", http.StatusInsufficientStorage)
	case errors.Is(err, store.ErrTooManyFiles):
		http.Error(w, "file count limit exceeded", http.StatusInsufficientStorage)
	default:
		respondErr(w, errorFor(err, act))
	}
}

// refusal is what note remembered.
func (f *siteFS) refusal() (held *store.HeldError, cut bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.held, f.cut
}

// stagedDAVFile is a staged write whose Close reports a refusal to its
// siteFS.
type stagedDAVFile struct {
	*store.StagedFile
	fs *siteFS
}

func (s stagedDAVFile) Close() error {
	err := s.StagedFile.Close()
	var large *http.MaxBytesError
	if errors.As(err, &large) {
		err = s.fs.full
	}
	return s.fs.note(err)
}

// rootName maps a DAV name onto a name inside the content root.
func rootName(name string) string {
	rel := strings.TrimPrefix(path.Clean("/"+name), "/")
	if rel == "" {
		return "."
	}
	return filepath.FromSlash(rel)
}

// withRoot runs fn against the site's content directory as an os.Root. It is
// opened per call: files opened through it stay valid after it is closed.
func (f *siteFS) withRoot(fn func(*os.Root) error) error {
	r, err := f.st.OpenContentRoot(f.site)
	if err != nil {
		return err
	}
	defer r.Close()
	return fn(r)
}

// heldWriter answers a DAV request the abuse guard held with 403 and the
// hold's message, and one the write barrier cut with the cluster gate's
// unavailable answer (503, Retry-After, no-store), which a client retries.
// The DAV library picks its own status for a failed Mkdir or delete (405),
// open (404), Close (405) or rename (403, silently), and none says why; the
// verdict is known before the library writes its status, so it is swapped
// in there. A hold wins over a cut: it is final, and a retry would only
// meet it.
type heldWriter struct {
	http.ResponseWriter
	fs *siteFS
	// act is who is told (lockedMessage).
	act actor
	// unavailable is the gate's refusal (API.unavailable).
	unavailable func(http.ResponseWriter)
	wrote       bool
	swallow     bool
}

func (w *heldWriter) WriteHeader(code int) {
	if w.wrote {
		return
	}
	w.wrote = true
	refused := w.fs.noted()
	switch h, cut := w.fs.refusal(); {
	case h != nil:
		w.swallow = true
		writeError(w.ResponseWriter, 403, lockedMessage(h.Lock, w.act))
	case cut:
		w.swallow = true
		w.unavailable(w.ResponseWriter)
	case refused != nil:
		w.swallow = true
		davRefused(w.ResponseWriter, refused, w.act)
	default:
		w.ResponseWriter.WriteHeader(code)
	}
}

func (w *heldWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	if w.swallow {
		return len(b), nil
	}
	return w.ResponseWriter.Write(b)
}

func (w *heldWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// check validates a DAV name. The root itself is always allowed; anything else
// has to be a path the store would accept as an upload.
func (f *siteFS) check(name string) error {
	rel := strings.TrimPrefix(path.Clean("/"+name), "/")
	if rel == "" {
		return nil
	}
	if _, err := store.CleanRelPath(rel); err != nil {
		// os.ErrPermission maps to a 4xx in every x/net/webdav handler; the
		// store's own sentinel would come out as a 500.
		return os.ErrPermission
	}
	return nil
}

func (f *siteFS) Mkdir(ctx context.Context, name string, perm os.FileMode) error {
	if err := f.check(name); err != nil {
		return err
	}
	if err := f.note(store.CheckFolderDepth(rootName(name))); err != nil {
		return err
	}
	if err := f.unlocked(); err != nil {
		return err
	}
	return f.change(func() error {
		return f.withRoot(func(r *os.Root) error { return r.Mkdir(rootName(name), perm) })
	})
}

// checkMove refuses a MOVE or a COPY whose result would be nested too deep,
// and a COPY the site has no room for. The DAV library removes what is at the
// destination first, and copies file by file, so this is asked before it
// begins. The handler holds the site lock.
func (f *siteFS) checkMove(r *http.Request, from, to string) error {
	if f.check(from) != nil || f.check(to) != nil {
		return nil // refused by the request itself
	}
	o, n := rootName(from), rootName(to)
	if o == "." || n == "." {
		return nil
	}
	may := r.Header.Get("Overwrite") // as the library reads it
	if r.Method == "COPY" && may == "F" || r.Method == "MOVE" && may != "T" {
		if _, err := f.Stat(r.Context(), to); err == nil {
			return nil // which it answers with 412
		}
	}
	if r.Method == "COPY" {
		return f.st.CheckCopy(f.site, o, n, r.Header.Get("Depth") == "0")
	}
	return f.st.CheckMove(f.site, o, n, false)
}

// change runs a change the store does not make itself (a folder, a delete)
// as the store's change of the site: refused once the store is a cluster
// follower or turning into one, with nothing changed, and marked. A request
// that holds the site lock lends it to the change, so its release marks the
// site, as a staged write's does. A refusal is noted for the response.
func (f *siteFS) change(fn func() error) error {
	return f.note(f.st.ChangeContent(f.site, f.lockHeld, fn))
}

func (f *siteFS) OpenFile(ctx context.Context, name string, flag int, perm os.FileMode) (webdav.File, error) {
	if err := f.check(name); err != nil {
		return nil, err
	}
	if flag&os.O_CREATE != 0 && !f.lockHeld {
		if _, err := f.Stat(ctx, name); err != nil && os.IsNotExist(err) {
			u, err := f.st.SiteUsage(f.site)
			if err != nil {
				return nil, f.note(err)
			}
			if u.Files+1 > f.maxFiles {
				return nil, f.note(store.ErrTooManyFiles)
			}
			if maxBytes, account := f.st.ByteCap(f.site); u.Bytes() > maxBytes {
				if account {
					return nil, f.note(store.ErrAccountFull)
				}
				return nil, f.note(store.ErrTooLarge)
			}
		}
	}
	if flag&(os.O_WRONLY|os.O_RDWR) != 0 {
		if err := f.parentFolders(name, flag); err != nil {
			return nil, err
		}
		sf, err := f.st.OpenStaged(f.site, rootName(name), flag, perm, f.lockHeld)
		if f.note(err) != nil {
			if errors.Is(err, store.ErrBadPath) {
				return nil, os.ErrPermission
			}
			return nil, err
		}
		return stagedDAVFile{StagedFile: sf, fs: f}, nil
	}
	var file webdav.File
	err := f.withRoot(func(r *os.Root) error {
		o, fi, err := fsx.OpenShown(r, rootName(name))
		if err != nil {
			return err
		}
		if file = o; fi.IsDir() {
			file = fsx.Folder{File: o}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return file, nil
}

// parentFolders creates the folders a new file's path names, as a multipart
// upload does. RFC 4918 lets a PUT into a missing collection fail with 409,
// and x/net/webdav does — but a script publishing file by file (an update
// feed over an upload token) then needs a MKCOL per folder, while the same
// files POSTed to the API land wherever they name. The name has passed check,
// so every folder on the way is a name the store accepts; they are made
// through the content root, so never through a link out of the site.
//
// Missing folders are made as a change of the write barrier of their own,
// before the file is written (a staged file is opened only for a folder that
// is there), and never with the request's site lock lent (lockHeld false,
// whatever f.lockHeld says): the change marks the site itself, inside it,
// so it never dirties the request's lock, and a freeze is never pinned on
// that write, however large the file. The folders are then marked before
// SetFollower(true) returns, or refused with nothing made. This cannot
// deadlock with the request's WithLock in the same goroutine: the change
// takes no lock, only an op of its own (begin) and the barrier's read side,
// neither of which ever waits. Nor does it count twice: the op and the read
// share are its own, balanced on return, and the request's later release
// marks the same unit again, which only repeats a mark.
//
// A request without the site lock (LOCK) takes it for as long as this makes
// folders: nobody may move one of them meanwhile, or they would continue at a
// place nobody checked (store.CheckMove).
func (f *siteFS) parentFolders(name string, flag int) error {
	if flag&os.O_CREATE == 0 {
		return nil
	}
	dir := filepath.Dir(rootName(name))
	if dir == "." {
		return nil
	}
	if err := f.note(store.CheckFolderDepth(dir)); err != nil {
		return err
	}
	if !f.lockHeld {
		return f.note(f.st.WithLock(f.site.ViewID, func() error { return f.makeFolders(dir) }))
	}
	return f.makeFolders(dir)
}

func (f *siteFS) makeFolders(dir string) error {
	if err := f.unlocked(); err != nil {
		return err
	}
	var there bool
	if err := f.withRoot(func(r *os.Root) error {
		fi, err := r.Stat(dir)
		there = err == nil && fi.IsDir()
		return nil
	}); err != nil {
		return err
	}
	if there {
		return nil // nothing to make, so no change and no mark
	}
	return f.note(f.st.ChangeContent(f.site, false, func() error {
		return f.withRoot(func(r *os.Root) error {
			if err := r.MkdirAll(dir, 0o755); err != nil {
				// A file where a folder would go: the DAV library's own
				// answer to a missing parent (409), not a server fault.
				return os.ErrNotExist
			}
			return nil
		})
	}))
}

func (f *siteFS) RemoveAll(ctx context.Context, name string) error {
	if err := f.check(name); err != nil {
		return err
	}
	n := rootName(name)
	if n == "." {
		return os.ErrInvalid // the root itself, as webdav.Dir answers
	}
	if err := f.unlocked(); err != nil {
		return err
	}
	return f.change(func() error {
		return f.withRoot(func(r *os.Root) error { return fsx.RemoveAll(r, n) })
	})
}

func (f *siteFS) Rename(ctx context.Context, oldName, newName string) error {
	if err := f.check(oldName); err != nil {
		return err
	}
	if err := f.check(newName); err != nil {
		return err
	}
	o, n := rootName(oldName), rootName(newName)
	if o == "." || n == "." {
		return os.ErrInvalid
	}
	return f.note(f.st.RenameChecked(f.site, o, n, f.lockHeld))
}

func (f *siteFS) Stat(ctx context.Context, name string) (os.FileInfo, error) {
	if err := f.check(name); err != nil {
		return nil, err
	}
	var fi os.FileInfo
	err := f.withRoot(func(r *os.Root) error {
		var err error
		fi, err = fsx.StatShown(r, rootName(name))
		return err
	})
	return fi, err
}
