package httpapi

import (
	"errors"
	"os"
	"time"

	"github.com/ittrail/sitebin.io/internal/ftp"
	"github.com/ittrail/sitebin.io/internal/provenance"
	"github.com/ittrail/sitebin.io/internal/store"
)

// FTPAuth authenticates an FTP login (username = edit UUID, password = edit
// password) and returns the site's content directory, its effective quota
// caps and its write guard. It reuses the same rate limiting and
// verification cache as the HTTP edit-auth path. Implements
// ftp.Authenticator.
//
// A cluster node out of rotation (a writer switched off: a follower runs no
// FTP server) refuses every login as an instance without FTP does, before
// any password work.
func (a *API) FTPAuth(editID, password, clientIP string) (ftp.Session, error) {
	if !a.cfg.FTPEnabled || a.cluster != nil && !a.cluster.InRotation() {
		return ftp.Session{}, errors.New("ftp is disabled on this instance")
	}
	site, err := a.st.ByEditID(editID)
	if err != nil {
		return ftp.Session{}, errors.New("unknown site")
	}
	if !site.Meta.FTPEnabled {
		return ftp.Session{}, errors.New("ftp is not enabled for this site")
	}
	switch a.verifyEditIP(clientIP, site, password) {
	case verifyOK:
		// The API is an account feature, and FTP must not be a back door
		// around that: when accounts are enabled, an anonymous site has no
		// FTP either, exactly like it has no JSON API. ee/eeconfig.Tier has
		// no FTP field, so this is the only place that rule is enforced.
		if a.gatedAnonymous(site) {
			return ftp.Session{}, errors.New("this site was created without an account, so it has no FTP access")
		}
		if site.Meta.IsLocked() {
			return ftp.Session{}, errors.New(store.LockedMessage(site.Meta.Locked))
		}
		// The session outlives this check: each of its changes asks whether
		// the password it signed in with is still the site's. The guard asks
		// before every command, reads included, and ends the session.
		requireStanding(site, actor{surface: provenance.SurfaceFTP, auth: provenance.AuthPassword, role: rolePassword})
		guard := ftpGuard{st: a.st, site: site, was: site.Meta}
		return ftp.Session{
			// The edit password opens this site alone, so the session counts
			// for it, not for the account the site belongs to.
			Holder:   site.ViewID,
			Dir:      site.ContentDir(),
			MaxBytes: a.st.EffMaxBytes(site),
			MaxFiles: a.st.EffMaxFiles(site),
			Guard:    guard,
			Stands:   guard.stands,
			// The repository shares the byte cap, and a push can land
			// between two transfers: asked at every check, never cached.
			// So is the owner's account cap: what it takes from the site's
			// own cap (EffMaxBytes - ByteCap) counts as used, which makes
			// the session's files + UsedOutside <= MaxBytes the account's
			// rule too.
			UsedOutside: func() int64 {
				// The repository's figure stands also when a folder of the
				// site cannot be read; the session counts the files itself.
				u, err := a.st.SiteUsage(site)
				if err != nil && !errors.Is(err, store.ErrUnreadable) {
					return 0
				}
				maxBytes, _ := a.st.ByteCap(site)
				return u.GitBytes + max(0, a.st.EffMaxBytes(site)-maxBytes)
			},
		}, nil
	case verifyThrottled:
		return ftp.Session{}, errors.New("too many authentication attempts")
	default:
		return ftp.Session{}, errors.New("incorrect edit password")
	}
}

// FTPWrote records an FTP write in the site's provenance log. Implements
// ftp.Recorder. FTP logs in with the edit password and carries no user agent.
func (a *API) FTPWrote(editID, clientIP, action, path string) {
	site, err := a.st.ByEditID(editID)
	if err != nil {
		return
	}
	// Every FTP write has marked the site's unit by now, in the store:
	// transfers and renames as staged writes, the other commands through
	// ftpGuard.Change.
	e := provenance.Entry{
		Time:    time.Now().UTC(),
		Action:  action,
		Surface: provenance.SurfaceFTP,
		Auth:    provenance.AuthPassword,
		IP:      clientIP,
		Detail:  path,
	}
	if action == provenance.ActionUpload {
		e.Files = 1
	}
	a.record(site, e)
}

// ftpGuard writes an FTP session's files the way WebDAV does: staged, and
// visible only once the abuse guard has settled them. FTP holds no site lock
// of its own, so each commit takes it. was is the site's settings as the login
// found them; site's own may be refreshed by the store.
type ftpGuard struct {
	st   *store.Store
	site *store.Site
	was  store.Meta
}

const errFTPSessionOver = ftp.Over("this session is over, because the site's edit password, owner, type or FTP setting changed: log in again")

// stands is ftp.Session.Stands. The login is the only time a client sends the
// edit password, and a connection can outlive what it proved by days.
func (g ftpGuard) stands() error {
	now, err := g.st.ByViewID(g.site.ViewID)
	if errors.Is(err, store.ErrNotFound) {
		return ftp.Over("the site is gone")
	}
	if err != nil {
		return errors.New("the site cannot be read at the moment, try again")
	}
	if now.Meta.IsLocked() {
		return ftp.Over(store.LockedMessage(now.Meta.Locked))
	}
	return g.admits(now.Meta)
}

// admits says why the session's login would not be let in with the settings
// now, or would show another folder: in the File viewer the files are not where
// they are for a website.
func (g ftpGuard) admits(now store.Meta) error {
	moved := (now.Mode == store.ModeViewer) != (g.was.Mode == store.ModeViewer)
	if now.EditPasswordHash != g.was.EditPasswordHash || now.OwnerAccountID != g.was.OwnerAccountID || !now.FTPEnabled || moved {
		return errFTPSessionOver
	}
	return nil
}

func (g ftpGuard) Stage(rel string, flag int, perm os.FileMode) (ftp.File, error) {
	f, err := g.st.OpenStaged(g.site, rel, flag, perm, false)
	if err != nil {
		return nil, err // never a typed nil in the interface
	}
	f.AllowedBy(g.admits) // the transfer may take as long as its client likes
	return f, nil
}

func (g ftpGuard) Rename(oldRel, newRel string) error {
	return g.st.RenameChecked(g.site, oldRel, newRel, false)
}

func (g ftpGuard) Check() error { return g.st.CheckUnlocked(g.site) }

// Change runs an FTP command that changes the tree but is not a transfer
// (DELE, RMD, SITE CHMOD and CHOWN, MFMT) as the store's change of the
// site. FTP holds no site lock, so the change marks the site itself.
func (g ftpGuard) Change(fn func() error) error { return g.st.ChangeContent(g.site, false, fn) }

// MakeFolder is Change for MKD and SITE MKDIR, under the site lock.
func (g ftpGuard) MakeFolder(fn func() error) error { return g.st.MakeFolder(g.site, fn) }
