package httpapi

import (
	"errors"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/net/webdav"

	"github.com/ittrail/sitebin.io/internal/provenance"
	"github.com/ittrail/sitebin.io/internal/store"
)

// davLocks keeps one in-memory WebDAV lock system per site.
type davLocks struct {
	mu sync.Mutex
	m  map[string]webdav.LockSystem
}

func newDavLocks() *davLocks { return &davLocks{m: make(map[string]webdav.LockSystem)} }

func (d *davLocks) get(viewID string) webdav.LockSystem {
	d.mu.Lock()
	defer d.mu.Unlock()
	ls, ok := d.m[viewID]
	if !ok {
		ls = webdav.NewMemLS()
		d.m[viewID] = ls
	}
	return ls
}

// davMutating lists the methods that change a site's content, and so are
// serialized with API writes, renew the expiry and regenerate the viewer.
// It is NOT the list of methods whose paths are validated: that is every
// method, and it happens in siteFS, where it cannot be skipped per method.
var davMutating = map[string]bool{
	"PUT": true, "DELETE": true, "MKCOL": true, "MOVE": true, "COPY": true,
	"PROPPATCH": true,
}

// webdav serves /dav/{editID}/... — a network-drive view of the site's own
// files, gated by the edit password over HTTP Basic auth, or by an upload
// token from open_upload. Write access equals full edit rights, exactly like
// the API.
func (a *API) webdav(w http.ResponseWriter, r *http.Request) {
	if !a.cfg.WebDAVAllowed {
		writeError(w, 404, "WebDAV is disabled on this instance")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/dav/")
	editID, sub, _ := strings.Cut(rest, "/")
	site, err := a.st.ByEditID(editID)
	if err != nil {
		writeError(w, 404, "not found")
		return
	}

	// Who is writing, for the provenance record: the upload token's account,
	// or whoever holds the edit password.
	act := actor{surface: provenance.SurfaceWebDAV, auth: provenance.AuthPassword, role: rolePassword}

	// An upload token opens the tree whatever the site's WebDAV toggle says:
	// it is an agent's upload channel, not the site's network drive, and it
	// grants nothing the connection that opened it could not do itself: one
	// that may not read the site gets a token that cannot (davWriteOnly). It
	// is answered only as a token — a bad one is a 401, never a fall-through
	// to the edit password.
	if secret := uploadCredential(r); secret != "" {
		act = a.uploadActor(provenance.SurfaceWebDAV, secret)
		end, ok := a.uploads.begin(secret, editID)
		if !ok {
			w.Header().Set("WWW-Authenticate", `Basic realm="Sitebin WebDAV (password = edit password)"`)
			writeError(w, 401, msgUploadTokenRefused)
			return
		}
		defer end()
		// An admin's token only while the admin manages the site.
		if err := a.uploadTokenStands(site, secret); err != nil {
			if errors.Is(err, errUploadTokenRevoked) {
				w.Header().Set("WWW-Authenticate", `Basic realm="Sitebin WebDAV (password = edit password)"`)
			}
			respondErr(w, err)
			return
		}
		if act.writeOnly && !davWriteOnly[r.Method] {
			writeError(w, 403, msgUploadTokenWriteOnly)
			return
		}
	} else {
		if !site.Meta.WebDAVEnabled {
			writeError(w, 404, "not found")
			return
		}
		_, pw, ok := r.BasicAuth()
		if !ok || pw == "" {
			w.Header().Set("WWW-Authenticate", `Basic realm="Sitebin WebDAV (password = edit password)"`)
			writeError(w, 401, "authentication required")
			return
		}
		switch a.verifyEdit(r, site, pw) {
		case verifyThrottled:
			writeError(w, 429, "too many password attempts")
			return
		case verifyFailed:
			w.Header().Set("WWW-Authenticate", `Basic realm="Sitebin WebDAV (password = edit password)"`)
			writeError(w, 401, "wrong edit password")
			return
		}
	}

	// The API is an account feature, and WebDAV must not be a back door
	// around that: when accounts are enabled, an anonymous site has no
	// WebDAV either, exactly like it has no JSON API.
	if a.gatedAnonymous(site) {
		writeError(w, 403, "this site was created without an account, so it has no WebDAV access — create it while signed in at "+a.apiAccountHint()+" to use WebDAV")
		return
	}
	// A locked site's tree is frozen, reads included: a lock holds the
	// content as evidence and keeps it from everyone but the operator.
	if refuseLocked(w, site, act) {
		return
	}

	// A readable refusal for the common cases. siteFS below is the guarantee
	// -- it validates every name on every method -- but a 400 with a reason
	// beats the generic status the DAV library turns a refused open into.
	if sub != "" {
		if _, err := store.CleanRelPath(sub); err != nil {
			writeError(w, 400, "invalid path")
			return
		}
	}
	if dest := r.Header.Get("Destination"); dest != "" {
		if !a.davDestinationOK(dest, editID) {
			writeError(w, 400, "invalid destination")
			return
		}
	}
	if r.Method == "PUT" {
		// Files and repository share the byte cap; the file count is the
		// files'.
		u, err := a.st.SiteUsage(site)
		if errors.Is(err, store.ErrUnreadable) {
			// What a container locked away counts too, but nobody knows how
			// much it is.
			respondErr(w, errorFor(err, act))
			return
		}
		if err != nil {
			writeError(w, 500, "internal error")
			return
		}
		count := u.Files
		maxBytes, account := a.st.ByteCap(site) // the owner's account may leave less
		remaining := maxBytes - u.Bytes()
		if r.ContentLength > remaining || remaining <= 0 {
			msg := "site size limit exceeded"
			if account {
				msg = msgAccountFull
			}
			http.Error(w, msg, http.StatusInsufficientStorage)
			return
		}
		// Only a NEW file counts against the cap; overwriting an existing
		// one at the cap is a change, not an addition.
		if count >= a.st.EffMaxFiles(site) && !a.davExists(site, sub) {
			http.Error(w, "file count limit exceeded", http.StatusInsufficientStorage)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, remaining)
	}

	fsys := newSiteFS(a.st, site, davMutating[r.Method])
	h := &webdav.Handler{
		Prefix:     "/dav/" + editID,
		FileSystem: fsys,
		LockSystem: a.davLockSystems.get(site.ViewID),
	}
	hw := &heldWriter{ResponseWriter: w, fs: fsys, act: act, unavailable: a.unavailable}
	if davMutating[r.Method] {
		// serialize with API writes / mode switches on the same site
		sw := &statusWriter{ResponseWriter: hw, code: 200}
		if err := a.st.WithLock(site.ViewID, func() error {
			// A COPY of depth 0 makes the folder alone, which Mkdir checks.
			if r.Method == "MOVE" || r.Method == "COPY" && r.Header.Get("Depth") != "0" {
				if err := fsys.checkMove(sub, davDestination(r, editID), r.Method == "COPY"); err != nil {
					respondErr(sw, errorFor(err, act))
					return nil
				}
			}
			h.ServeHTTP(sw, r)
			return nil
		}); err != nil {
			// fn never ran (a cluster follower, or a store turning into
			// one): nothing was written, so there is nothing to record,
			// renew or regenerate. The answer is the one heldWriter gives a
			// request cut later.
			a.unavailable(w)
			return
		}
		if _, cut := fsys.refusal(); cut {
			// The switchover cut the request (answered 503): the store
			// refuses every write from now on, so a renewal or a viewer
			// page would only fail.
			return
		}
		if sw.code < 300 {
			a.recordDAV(r, site, act, sub)
		}
	} else {
		h.ServeHTTP(hw, r)
	}

	if davMutating[r.Method] {
		if err := a.st.RenewExpiry(site); err != nil {
			a.log.Error("renew expiry after webdav", "id", site.ViewID, "err", err)
		}
	}

	if davMutating[r.Method] && site.Meta.Mode == store.ModeViewer {
		if err := a.syncViewerLayout(site); err != nil {
			a.log.Error("viewer regen after webdav", "id", site.ViewID, "err", err)
		}
	}
}

// davExists reports whether sub names an existing regular file in the site's
// content root. A name the store would refuse is reported as absent.
func (a *API) davExists(site *store.Site, sub string) bool {
	rel, err := store.CleanRelPath(sub)
	if err != nil {
		return false
	}
	root, err := a.st.OpenContentRoot(site)
	if err != nil {
		return false
	}
	defer root.Close()
	fi, err := root.Lstat(filepath.FromSlash(rel))
	return err == nil && fi.Mode().IsRegular()
}

// davDestination is the path a MOVE or COPY names in the site, or "".
func davDestination(r *http.Request, editID string) string {
	u, err := url.Parse(r.Header.Get("Destination"))
	if err != nil {
		return ""
	}
	rel, _ := strings.CutPrefix(u.Path, "/dav/"+editID+"/")
	return rel
}

// davDestinationOK validates MOVE/COPY targets: same site, sane path.
func (a *API) davDestinationOK(dest, editID string) bool {
	u, err := url.Parse(dest)
	if err != nil {
		return false
	}
	rel, ok := strings.CutPrefix(u.Path, "/dav/"+editID+"/")
	if !ok {
		return false
	}
	if rel == "" {
		return false
	}
	_, err = store.CleanRelPath(strings.TrimSuffix(rel, "/"))
	return err == nil
}

// davActions maps a mutating WebDAV method onto the provenance action.
var davActions = map[string]string{
	"PUT":       provenance.ActionUpload,
	"DELETE":    provenance.ActionDeleteFile,
	"MKCOL":     provenance.ActionMkdir,
	"MOVE":      provenance.ActionMove,
	"COPY":      provenance.ActionCopy,
	"PROPPATCH": provenance.ActionProps,
}

// recordDAV records one successful WebDAV write. A sync is a burst of these,
// and the log merges it into one line.
func (a *API) recordDAV(r *http.Request, site *store.Site, act actor, sub string) {
	e := entryFor(r, act, davActions[r.Method])
	e.Detail = sub
	if r.Method == "PUT" {
		e.Files = 1
	}
	if dest := r.Header.Get("Destination"); dest != "" {
		if u, err := url.Parse(dest); err == nil {
			if rel, ok := strings.CutPrefix(u.Path, "/dav/"+site.EditID+"/"); ok {
				e.Detail = sub + " → " + rel
			}
		}
	}
	a.record(site, e)
}
