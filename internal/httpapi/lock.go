package httpapi

import (
	"errors"
	"net/http"
	"time"

	"github.com/ittrail/sitebin.io/internal/mcp"
	"github.com/ittrail/sitebin.io/internal/store"
)

// Locked sites: the operator's evidence hold (store.SiteLock). authz serves
// them to nobody; every write surface refuses them after it has
// authenticated the caller, so a stranger learns nothing about the site and
// the owner learns why. The reason is part of what the site holds, though: the
// abuse guard's names the file it matched ("held for review: <rule> in
// <path>"). So a caller that may change the site and not read it (an OAuth
// grant without the read scope, on every surface it writes through) is told
// that the site is locked, and no more.

const (
	msgSuspendedTitle = "Site suspended"
	msgSuspendedBody  = "This site has been suspended by the operator for violating the terms of use."

	// Also for a site whose delete is not finished: to a visitor it is gone.
	msgNoSiteTitle = "Site not found"
	msgNoSiteBody  = "There is no site at this address. It may have been deleted."
)

// lockedMessage is the lock as act is told it.
func lockedMessage(l *store.SiteLock, act actor) string {
	if act.writeOnly {
		return store.LockedBrief(l)
	}
	return store.LockedMessage(l)
}

// lockedRefusal is the lock as an MCP tool answers it: the server picks the
// form its caller may see.
func lockedRefusal(l *store.SiteLock) error {
	return &mcp.DetailError{Msg: store.LockedMessage(l), Brief: store.LockedBrief(l)}
}

// refuseLocked answers act's request for a locked site with 403 and the
// lock's message, and reports whether it did. Every per-site gate calls it
// once the caller is authenticated.
func refuseLocked(w http.ResponseWriter, site *store.Site, act actor) bool {
	if !site.Meta.IsLocked() {
		return false
	}
	writeError(w, 403, lockedMessage(site.Meta.Locked, act))
	return true
}

// msgFolderUnreadable is a store.ErrUnreadable without the folder's name, for
// a caller that may not read the site.
const msgFolderUnreadable = "a folder of this site cannot be read"

// msgFolderReadOnly is a store.ErrReadOnly without it.
const msgFolderReadOnly = "a folder on the way to this file cannot be changed" + readOnlyHelp

// errorFor is err as act is told it: a hold the abuse guard placed on act's
// own write loses its reason like any other lock, and a folder that cannot be
// read or changed its name.
func errorFor(err error, act actor) error {
	switch {
	case !act.writeOnly:
	case errors.Is(err, store.ErrHeld):
		return store.ErrLocked
	case errors.Is(err, store.ErrUnreadable):
		return &apiError{403, msgFolderUnreadable}
	case errors.Is(err, store.ErrReadOnly):
		return &apiError{403, msgFolderReadOnly}
	case errors.As(err, new(*store.RemainsError)):
		var rem *store.RemainsError
		errors.As(err, &rem)
		return &apiError{409, rem.Brief()}
	}
	return err
}

// lockPayload is the lock as the owner sees it: when, and why. Who placed it
// ("admin" or "account") is the operator's business and is left out.
func lockPayload(l *store.SiteLock) map[string]any {
	if l == nil {
		return nil
	}
	out := map[string]any{"at": l.At.UTC().Format(time.RFC3339)}
	if l.By == store.LockByDelete {
		// Not a lock anybody placed: the owner's own delete, unfinished.
		out["deleted"] = true
	}
	if l.Reason != "" {
		out["reason"] = l.Reason
	}
	return out
}

// lockChanged is what follows a lock or an unlock of site in this process.
// The site's cached password checks and its upload tokens go: whoever held
// access loses it with the lock, and must authenticate afresh after it. A
// container project is handed to the runtime at once — a lock stops it, an
// unlock (which bumped its restart sequence) starts it again — rather than
// at the runtime's next tick. None of this is needed for the lock to hold:
// every gate reads the lock from meta.json, which is how a lock the CLI
// writes from another process takes effect too.
func (a *API) lockChanged(site *store.Site) {
	a.verifyCache.Drop(site.EditID + ":")
	a.uploads.revokeSite(site.ViewID)
	if site.Meta.Mode == store.ModeContainer {
		if rt, ok := containerRuntime(); ok {
			rt.Kick(site.ViewID)
		}
	}
}
