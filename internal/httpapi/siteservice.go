package httpapi

import (
	"errors"
	"fmt"
	"time"

	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

// SiteService returns the ext.SiteService implementation the enterprise
// dashboard uses to read and manage owned sites. It goes through the API so
// mutations also invalidate the auth caches.
func (a *API) SiteService() ext.SiteService { return siteService{a} }

type siteService struct{ a *API }

func (s siteService) Info(viewID string) (ext.SiteInfo, bool) {
	site, err := s.a.st.ByViewID(viewID)
	if err != nil {
		return ext.SiteInfo{}, false
	}
	return s.infoOf(site), true
}

// infoOf maps one site onto the seam's view of it. Shared by Info and All so
// the admin console and the account dashboard can never disagree about what a
// site looks like.
func (s siteService) infoOf(site *store.Site) ext.SiteInfo {
	u, uerr := s.a.st.SiteUsage(site)
	st := s.a.st.Stats(site)
	view := site.Meta.ViewRule()
	info := ext.SiteInfo{
		ViewOff:        view.Mode != store.ViewServe,
		ViewRedirectTo: view.To,
		Violations:     st.CSPViolations,
		Blocked:        st.CSPBlocked,
		Reporters:      st.CSPSources,
		ViewID:         site.ViewID,
		Owner:          site.Meta.OwnerAccountID,
		Mode:           site.Meta.Mode,
		SPA:            site.Meta.Mode == store.ModeWebserver && site.Meta.SPAFallback,
		Name:           site.Meta.Name,
		Tags:           append([]string(nil), site.Meta.Tags...),
		Admins:         extAdmins(site.Meta.Admins),
		Domains:        site.Meta.CustomDomains,
		DomainLinks:    s.domainLinks(site),
		Origin:         site.Meta.Origin,
		Bytes:          u.FileBytes,
		GitBytes:       u.GitBytes,
		Files:          u.Files,
		Entries:        u.Entries,
		Forms:          len(site.Meta.Forms),
		ViewURL:        s.a.cfg.ViewURL(site.ViewID),
		EditURL:        s.a.cfg.EditURL(site.Meta.EditID),
		CreatedAt:      site.Meta.CreatedAt,
		ExpiresAt:      site.Meta.ExpiresAt,
		ExpiryByOwner:  site.Meta.ExpiresAt != nil && !site.Meta.ExpiryFromTier,
		ViewPassword:   site.Meta.ViewPasswordProtected,
		Locked:         s.a.extLock(site.Meta.Locked),
		Findings:       extFindings(site.Meta.Abuse),
		FindingsKey:    site.Meta.Abuse.Key(),
		UpdatedAt:      site.Meta.UpdatedAt,
	}
	if errors.Is(uerr, store.ErrUnreadable) {
		info.Uncounted = uerr.Error()
	}
	if c := site.Meta.Container; c != nil {
		info.ContainerEnabled, info.ContainerStatus = c.Enabled, c.Status
	}
	if part := s.a.versionBPart(site); part != nil {
		info.TestVersionB, info.TestTakenOver = part.State == partRunning, part.Ending != ""
	}
	return info
}

// extFindings maps the abuse guard's unreviewed findings onto the seam's.
func extFindings(a *store.AbuseState) []ext.ScanFinding {
	if a == nil || len(a.Findings) == 0 {
		return nil
	}
	out := make([]ext.ScanFinding, 0, len(a.Findings))
	for _, f := range a.Findings {
		out = append(out, ext.ScanFinding{Rule: f.Rule, Severity: f.Severity, Path: f.Path, Excerpt: f.Excerpt, Source: f.Source, At: f.At})
	}
	return out
}

// extLock maps the store's lock record onto the seam's, with the date its
// retention runs out — the core's rule, so the register never states another.
func (a *API) extLock(l *store.SiteLock) *ext.SiteLock {
	if l == nil {
		return nil
	}
	out := &ext.SiteLock{At: l.At, Reason: l.Reason, By: l.By}
	if h := l.Hold; h != nil {
		out.Hold = &ext.LockHold{At: h.At, By: h.By}
	}
	if at, ok := a.st.LockRetentionEnds(l); ok {
		out.PurgeAt = &at
	}
	return out
}

// domainLinks lists the verified domains with the URL each serves at — and
// where it redirects, if it does — then the pending claims, which serve
// nothing yet.
func (s siteService) domainLinks(site *store.Site) []ext.DomainLink {
	var out []ext.DomainLink
	for _, d := range site.Meta.CustomDomains {
		l := ext.DomainLink{Domain: d, URL: s.a.cfg.SiteURL(d)}
		if r, ok := site.Meta.DomainRedirect(d); ok {
			l.RedirectTo = r.To
		}
		out = append(out, l)
	}
	for _, c := range site.PendingDomains() {
		out = append(out, ext.DomainLink{Domain: c.Domain, Pending: true})
	}
	return out
}

func (s siteService) All() ([]ext.SiteInfo, error) {
	sites, err := s.a.st.AllSites()
	if err != nil {
		return nil, err
	}
	out := make([]ext.SiteInfo, 0, len(sites))
	for _, site := range sites {
		out = append(out, s.infoOf(site))
	}
	return out, nil
}

func (s siteService) CustomDomainCount() (int, error) { return s.a.st.CountDomains() }

func (s siteService) SetExpiry(viewID string, at *time.Time) error {
	site, err := s.a.st.ByViewID(viewID)
	if err != nil {
		return mapSiteGone(err, viewID)
	}
	err = s.a.st.Update(site, func(m *store.Meta) error {
		m.ExpiresAt = at
		// An operator's date is not the plan's. Leaving ExpiryFromTier set
		// would let the next sliding renewal move the date the admin just
		// chose, which is the same bug the tier-lifetime work removed from the
		// API path.
		m.ExpiryFromTier = false
		return nil
	})
	return mapSiteGone(err, viewID)
}

func (s siteService) SetName(viewID, name string) error { return s.setName(viewID, name, nil) }

// setName writes the name under the site lock; guard, when set, is asked
// first on the fresh meta and refuses with its error (the owner check of
// SetNameIfOwner).
func (s siteService) setName(viewID, name string, guard func(*store.Meta) error) error {
	clean, err := store.CleanSiteName(name)
	if err != nil {
		return err
	}
	site, err := s.a.st.ByViewID(viewID)
	if err != nil {
		return mapSiteGone(err, viewID)
	}
	err = s.a.st.Update(site, func(m *store.Meta) error {
		if guard != nil {
			if err := guard(m); err != nil {
				return err
			}
		}
		if m.IsLocked() {
			return store.ErrLocked
		}
		m.Name = clean
		return nil
	})
	return mapOwnershipErr(err, viewID)
}

func (s siteService) UpdateTags(viewID string, edit func(current []string) ([]string, error)) error {
	return s.updateTags(viewID, nil, edit)
}

// updateTags is UpdateTags with an optional guard, asked first on the fresh
// meta under the site lock (the owner check of UpdateTagsIfOwner).
func (s siteService) updateTags(viewID string, guard func(*store.Meta) error, edit func(current []string) ([]string, error)) error {
	site, err := s.a.st.ByViewID(viewID)
	if err != nil {
		return mapSiteGone(err, viewID)
	}
	// Errors from edit and from validation are the caller's own: they pass
	// through Update unchanged and are told apart from the store's by identity.
	var own error
	err = s.a.st.Update(site, func(m *store.Meta) error {
		if guard != nil {
			if err := guard(m); err != nil {
				return err
			}
		}
		if m.IsLocked() {
			return store.ErrLocked
		}
		next, err := edit(append([]string(nil), m.Tags...))
		if err != nil {
			own = err
			return err
		}
		clean, err := store.CleanTags(next)
		if err != nil {
			own = err
			return err
		}
		if len(clean) == 0 {
			clean = nil
		}
		m.Tags = clean
		return nil
	})
	if own != nil {
		return own
	}
	return mapOwnershipErr(err, viewID)
}

func (s siteService) RotateEditPassword(viewID string) (string, error) {
	site, err := s.a.st.ByViewID(viewID)
	if err != nil {
		return "", err
	}
	// A new password would be a new way in to a site the operator froze.
	if site.Meta.IsLocked() {
		return "", fmt.Errorf("%w: %s", ext.ErrSiteLocked, viewID)
	}
	pw, err := s.a.st.SetEditPassword(site)
	if err != nil {
		return "", err
	}
	// drop any cached verifications for the old password
	s.a.verifyCache.Drop(site.EditID + ":")
	// and every upload token issued under it: rotating is how an owner cuts
	// off whoever held access
	s.a.uploads.revokeSite(site.ViewID)
	return pw, nil
}

func (s siteService) Delete(viewID string) error { return s.delete(viewID, false) }

func (s siteService) ForceDelete(viewID string) error { return s.delete(viewID, true) }

func (s siteService) delete(viewID string, force bool) error {
	site, err := s.a.st.ByViewID(viewID)
	if err != nil {
		return s.goneOrLeft(err, viewID)
	}
	// Refused before anything is torn down: a locked site's containers and
	// tokens are already stopped, and nothing about it may change.
	if site.Meta.Held() && !force {
		return fmt.Errorf("%w: %s", ext.ErrSiteLocked, viewID)
	}
	s.teardownBeforeDelete(site)
	if force {
		err = s.a.st.ForceDelete(site)
	} else {
		err = s.a.st.Delete(site)
	}
	return mapSiteErr(err, viewID)
}

// goneOrLeft is err, a failed look at the site a caller wants deleted, as the
// seam knows it: gone only when none of its files is on this disk. A folder
// without settings, which an earlier version may have left, is removed if that
// is sure, and is an ErrSiteRemains otherwise.
func (s siteService) goneOrLeft(err error, viewID string) error {
	if errors.Is(err, store.ErrNotFound) {
		if lerr := s.a.st.ClearLeftover(viewID, time.Now(), false); lerr != nil {
			return mapSiteErr(lerr, viewID)
		}
	}
	return mapSiteGone(err, viewID)
}

// teardownBeforeDelete is everything a delete does to a site's live state
// before the store removes it: the cached edit verification, the upload
// tokens and the containers. One helper for every delete path, so they cannot
// drift.
func (s siteService) teardownBeforeDelete(site *store.Site) {
	s.a.verifyCache.Drop(site.EditID + ":")
	s.a.uploads.revokeSite(site.ViewID)
	s.a.stopContainersBeforeDelete(site)
}

func (s siteService) SetLock(viewID string, lock *ext.SiteLock) error {
	site, err := s.a.st.ByViewID(viewID)
	if err != nil {
		return mapSiteGone(err, viewID)
	}
	var sl *store.SiteLock
	if lock != nil {
		sl = &store.SiteLock{At: lock.At, Reason: lock.Reason, By: lock.By}
	}
	changed, err := s.a.st.SetLock(site, sl)
	if err != nil {
		return mapSiteErr(err, viewID)
	}
	if changed {
		s.a.lockChanged(site)
	}
	return nil
}

func (s siteService) SetHold(viewID string, hold *ext.LockHold) error {
	site, err := s.a.st.ByViewID(viewID)
	if err != nil {
		return mapSiteGone(err, viewID)
	}
	var h *store.LockHold
	if hold != nil {
		h = &store.LockHold{At: hold.At, By: hold.By}
	}
	_, err = s.a.st.SetHold(site, h)
	if errors.Is(err, store.ErrNotLocked) {
		return fmt.Errorf("%w: %s", ext.ErrSiteNotLocked, viewID)
	}
	return mapSiteGone(err, viewID)
}

func (s siteService) ReleaseLock(viewID, by string) (bool, error) {
	site, err := s.a.st.ByViewID(viewID)
	if err != nil {
		return false, mapSiteGone(err, viewID)
	}
	released, err := s.a.st.ReleaseLock(site, by)
	if err != nil {
		return false, mapSiteGone(err, viewID)
	}
	if released {
		s.a.lockChanged(site)
	}
	return released, nil
}

func (s siteService) ClearFindings(viewID, shown string) error {
	site, err := s.a.st.ByViewID(viewID)
	if err != nil {
		return mapSiteGone(err, viewID)
	}
	_, err = s.a.st.ClearFindings(site, shown)
	if errors.Is(err, store.ErrFindingsChanged) {
		return ext.ErrFindingsChanged
	}
	return mapSiteGone(err, viewID)
}

func (s siteService) Reports() ([]ext.AbuseReport, error) {
	reps, err := s.a.st.ListReports()
	if err != nil {
		return nil, err
	}
	out := make([]ext.AbuseReport, 0, len(reps))
	for _, r := range reps {
		via := r.Via
		if via == "" {
			via = store.ReportViaAPI // before the page, the API was the only way in
		}
		out = append(out, ext.AbuseReport{Time: r.Time, Target: r.Target, ViewID: r.ViewID, Reason: r.Reason,
			Details: r.Details, Contact: r.Contact, Source: r.Source, Via: via})
	}
	return out, nil
}

func (s siteService) ApplyQuota(viewID string, g ext.CreateGrant) error {
	site, err := s.a.st.ByViewID(viewID)
	if errors.Is(err, store.ErrNotFound) && s.a.st.HasFolder(viewID) {
		// No settings to stamp, but files on this disk: not gone, or the
		// caller would drop the marker that says whose they are.
		return nil
	}
	if err != nil {
		return mapSiteGone(err, viewID)
	}
	// The hold freezes the site's caps and expiry with everything else: a
	// downgrade's grace date or a shrunken cap on a locked site would only
	// be a surprise waiting for the unlock.
	if site.Meta.IsLocked() {
		return nil
	}
	// A tier change can flip trust in either direction, so the marker is
	// restamped with the caps. Failing here would leave the site's headers
	// disagreeing with its tier, which for a downgrade means unprotected.
	if err := s.a.st.SetTrusted(site, g.Trusted); err != nil {
		return err
	}
	if err := s.a.st.ApplyQuota(site, quotaFromGrant(g), store.DowngradeGrace); err != nil {
		// The site can vanish here too, not just at the lookup above: the same
		// edit-page delete or cleanup sweep that races the lookup can just as
		// easily land between it and this write. The store reports that the
		// same way, with ErrNotFound, so the write needs the same mapping —
		// otherwise this one path leaks store.ErrNotFound across the seam and
		// the caller treats a routine "it's gone" as a real failure instead of
		// dropping its stale marker.
		return mapSiteGone(err, viewID)
	}
	return nil
}

// mapSiteGone maps the store's own not-found sentinel onto the seam's
// ErrSiteGone, so callers on the other side of ext never see a core error
// type. A site the extension still has an ownership marker for can have been
// deleted from the edit page or swept away — neither notifies it — so this is
// the caller's cue to drop the stale marker instead of retrying an operation
// that can never succeed. Errors of any other kind pass through unchanged.
func mapSiteGone(err error, viewID string) error {
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("%w: %s", ext.ErrSiteGone, viewID)
	}
	return err
}

// mapSiteErr is mapSiteGone that also maps the store's lock refusal onto the
// seam's ErrSiteLocked, for the methods a lock refuses, and an unfinished
// delete onto its ErrSiteRemains.
func mapSiteErr(err error, viewID string) error {
	switch {
	case errors.Is(err, store.ErrLocked):
		return fmt.Errorf("%w: %s", ext.ErrSiteLocked, viewID)
	case errors.Is(err, store.ErrRemains):
		return siteRemains{err}
	}
	return mapSiteGone(err, viewID)
}

// siteRemains is the store's unfinished delete as the seam knows it, with the
// store's text for the owner.
type siteRemains struct{ err error }

func (e siteRemains) Error() string        { return e.err.Error() }
func (e siteRemains) Unwrap() error        { return e.err }
func (e siteRemains) Is(target error) bool { return target == ext.ErrSiteRemains }

// quotaFromGrant maps the extension's grant onto the store's cap set.
func quotaFromGrant(g ext.CreateGrant) store.Quota {
	return store.Quota{
		Bytes:        g.MaxSiteBytes,
		Files:        g.MaxFiles,
		ExpiryDays:   g.MaxExpiryDays,
		Domains:      g.MaxCustomDomain,
		WebDAV:       g.WebDAV,
		Git:          g.Git,
		Analytics:    g.Analytics,
		ABTests:      g.ABTests,
		Forms:        g.MaxForms,
		AccountBytes: g.MaxAccountBytes,
	}
}
