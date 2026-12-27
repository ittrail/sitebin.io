// Package cleanup deletes expired sites and repairs the filesystem indexes.
// Between expiry and deletion (a 24h grace window) the authz endpoint serves
// 410 Gone, so visitors see a clear signal before the site disappears. A
// locked site is never swept for its expiry: it goes only once its lock is
// older than the lock retention and carries no evidence hold (see
// store.SiteLock and store.PurgeLocked).
package cleanup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/ittrail/sitebin.io/internal/analytics"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/gitrepo"
	"github.com/ittrail/sitebin.io/internal/provenance"
	"github.com/ittrail/sitebin.io/internal/store"
)

// grace is how long an expired site is kept (serving 410) before deletion.
const grace = 24 * time.Hour

// reconcileTrust re-derives a site's trust marker from its owner's current
// tier. The marker is written when quotas are stamped, but a site created
// before this existed has none, and a tier can change without any restamp
// touching it — so the sweep, which walks every site anyway, is the safety net
// the marker's fail-safe polarity relies on.
//
// Only OWNED sites without a marker cost a lookup: an anonymous site is never
// trusted and needs no question asked, and once a trusted site has its marker
// it is never looked up again. A site owned on an untrusted tier is the one
// case that asks every sweep, and the answer comes from the extension's own
// per-account cache.
func reconcileTrust(st *store.Store, site *store.Site) {
	p, ok := ext.Get()
	if !ok {
		// Community build: no accounts and no tiers, so every site is trusted.
		// Creation says so; a site without the marker lost it to a sweep that
		// took every ownerless site for an anonymous one.
		if !st.Trusted(site) {
			if err := st.SetTrusted(site, true); err != nil {
				slog.Error("cleanup: restore trust marker", "id", site.ViewID, "err", err)
			}
		}
		return
	}
	if site.Meta.OwnerAccountID == "" {
		if st.Trusted(site) {
			// An anonymous site must never carry the marker. One here means a
			// site lost its owner (a deleted account) and kept the exemption.
			st.SetTrusted(site, false)
		}
		return
	}
	grant, known, err := p.QuotaFor(site.Meta.OwnerAccountID)
	if err != nil || !known {
		// Unknown tier or a provider outage: leave the marker exactly as it is.
		// Guessing "trusted" here would strip a phishing site's headers on the
		// strength of a failed lookup.
		return
	}
	if st.Trusted(site) != grant.Trusted {
		if err := st.SetTrusted(site, grant.Trusted); err != nil {
			slog.Error("cleanup: reconcile trust marker", "id", site.ViewID, "owner", site.Meta.OwnerAccountID, "err", err)
		}
	}
}

// reconcileGit backfills the git stamp onto an owned site from its owner's
// current plan, and follows a plan change. It writes only that field: the
// site's caps and expiry stay exactly as they are. A community build, a lookup
// error and an unknown owner change nothing.
func reconcileGit(st *store.Store, site *store.Site) {
	if site.Meta.OwnerAccountID == "" {
		return
	}
	p, ok := ext.Get()
	if !ok {
		return
	}
	grant, known, err := p.QuotaFor(site.Meta.OwnerAccountID)
	if err != nil || !known {
		return
	}
	if equalBoolPtr(grant.Git, site.Meta.QuotaGit) {
		return
	}
	if err := st.SetQuotaGit(site, grant.Git); err != nil {
		slog.Error("cleanup: reconcile git stamp", "id", site.ViewID, "owner", site.Meta.OwnerAccountID, "err", err)
	}
}

// reconcileAccountBytes backfills the account cap onto an owned site from its
// owner's current plan, and follows a tiers.json edit, which changes no tier
// id and so restamps nothing. It writes only that field. A community build, a
// lookup error and an unknown owner change nothing.
func reconcileAccountBytes(st *store.Store, site *store.Site) {
	if site.Meta.OwnerAccountID == "" {
		return
	}
	p, ok := ext.Get()
	if !ok {
		return
	}
	grant, known, err := p.QuotaFor(site.Meta.OwnerAccountID)
	if err != nil || !known || grant.MaxAccountBytes == site.Meta.QuotaAccountBytes {
		return
	}
	if err := st.SetQuotaAccountBytes(site, grant.MaxAccountBytes); err != nil {
		slog.Error("cleanup: reconcile account cap", "id", site.ViewID, "owner", site.Meta.OwnerAccountID, "err", err)
	}
}

func equalBoolPtr(a, b *bool) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// stopContainers removes a container site's containers before its files are
// deleted, so nothing keeps writing into a directory that is going away. A
// failure keeps the site for the next sweep.
func stopContainers(site *store.Site) error {
	if site.Meta.Mode != store.ModeContainer {
		return nil
	}
	p, ok := ext.Get()
	if !ok {
		return nil
	}
	cp, ok := p.(ext.ContainerProvider)
	if !ok {
		return nil
	}
	rt := cp.Containers()
	if rt == nil {
		return nil
	}
	return rt.Stop(site.ViewID)
}

// Options are what a sweep needs beyond the store: the instance's analytics
// settings and its salt store. The zero value deletes no analytics day and
// no salt.
type Options struct {
	// AnalyticsRetentionDays is how many days of analytics a site keeps
	// before today (SITEBIN_ANALYTICS_RETENTION_DAYS); 0 keeps every day.
	AnalyticsRetentionDays int
	// AnalyticsTimezone is the instance's default analytics zone
	// (SITEBIN_ANALYTICS_TIMEZONE), for a site whose settings name none.
	AnalyticsTimezone string
	// AnalyticsSalts is the salt store visitor ids are hashed with, pruned
	// once per sweep; nil prunes nothing.
	AnalyticsSalts *analytics.Salts
	// Writer says whether this node is the cluster's writer now: Run's pass
	// (the sweep and the git gc) runs only while it answers true, since a
	// follower's store refuses every write the pass would make. Nil is
	// always.
	Writer func() bool
}

// Sweep removes sites expired for longer than the grace period, locked sites
// past the lock retention and the rest of deleted sites, deletes analytics
// days past the retention and salts whose day is over, and prunes index links
// whose target no longer exists. It returns the number of sites deleted. While
// the sites are missing (store.ErrSitesLost) it is that error, and does nothing.
func Sweep(st *store.Store, now time.Time, opts Options) (int, error) {
	sites, err := st.AllSites()
	if err != nil {
		return 0, err
	}
	// First of all, for what cannot be read is neither counted nor served.
	for _, site := range sites {
		reopenContent(st, site)
	}
	// The account storage cap's figures, rebuilt from disk: what a container
	// wrote, and what a delete behind the store's back removed.
	if err := st.MeasureAccounts(); err != nil {
		slog.Error("cleanup: measure account storage", "err", err)
	}
	// Zones first, so a zone verified now attaches its pending names in the
	// per-site pass below, in this same sweep.
	st.ReconcileZones(context.Background(), now)
	removed := sweepLeftovers(st, now)
	for _, site := range sites {
		if site.Meta.Deleting() {
			if finishDelete(st, site) {
				removed++
			}
			continue
		}
		// A locked site is the operator's evidence hold, and the sweep leaves
		// it alone: no expiry (it outlives its date), no restamp from the
		// owner's tier, no trust or domain reconciliation, no provenance
		// purge, no analytics retention — it is kept exactly as the lock
		// found it. store.Delete refuses it as well. The one thing the sweep
		// does to a locked site is the lock retention: once the lock is older
		// than it and carries no evidence hold, the site is purged whole.
		if site.Meta.IsLocked() {
			if st.LockPurgeDue(site.Meta, now) && purgeLocked(st, site, now) {
				removed++
			}
			continue
		}
		// Provenance is kept for provenance.Retention (the privacy policy's
		// 90 days). A locked site's log is part of what the lock holds, and
		// the skip above keeps it until the site itself goes.
		if n, err := st.PurgeProvenance(site, now.Add(-provenance.Retention)); err != nil {
			slog.Error("cleanup: purge provenance", "id", site.ViewID, "err", err)
		} else if n > 0 {
			slog.Info("cleanup: purged provenance past retention", "id", site.ViewID, "entries", n)
		}
		if n, err := PurgeAnalytics(st, site, now, opts.AnalyticsRetentionDays, opts.AnalyticsTimezone); err != nil {
			slog.Error("cleanup: purge analytics past retention", "id", site.ViewID, "err", err)
		} else if n > 0 {
			slog.Info("cleanup: purged analytics past retention", "id", site.ViewID, "files", n)
		}
		reconcileTrust(st, site)
		// The visitors' warning goes once the page that asked for a password
		// is gone, by whatever way it went.
		if site.Meta.VisitorWarning != nil {
			if lifted, err := st.RecheckWarning(site); err != nil {
				slog.Error("cleanup: recheck the visitors' warning", "id", site.ViewID, "err", err)
			} else if lifted {
				slog.Info("cleanup: lifted the visitors' warning, the site no longer asks for a password", "id", site.ViewID)
			}
		}
		// A site that left container mode is served as files: what only its
		// containers can have made has no place there.
		if site.Meta.LeftContainers() {
			if n, err := st.SweepSpecials(site); err != nil {
				slog.Error("cleanup: remove links and pipes left by containers", "id", site.ViewID, "err", store.Kinds(err))
			} else if n > 0 {
				slog.Info("cleanup: removed links, pipes and sockets left by containers", "id", site.ViewID, "count", n)
			}
			// Its ports' addresses went with the containers, unless that failed.
			if len(site.Meta.Addresses)+len(site.Meta.DomainTargets) > 0 {
				if err := st.ClearAddresses(site); err != nil {
					slog.Error("cleanup: clear the addresses left by containers", "id", site.ViewID, "err", err)
				}
			}
		}
		reconcileGit(st, site)
		reconcileAccountBytes(st, site)
		reconcileAnalytics(st, site)
		reconcileABTests(st, site)
		// The second half of custom-domain verification: claims whose record
		// appeared since the owner asked are attached, verified domains are
		// re-checked. Lookup errors change nothing (see store.ReconcileDomains).
		if len(site.Meta.DomainClaims) > 0 {
			if err := st.ReconcileDomains(context.Background(), site, now); err != nil {
				slog.Error("cleanup: reconcile domains", "id", site.ViewID, "err", err)
			}
		}
		if site.Meta.ExpiresAt == nil || !now.After(site.Meta.ExpiresAt.Add(grace)) {
			continue
		}
		// Every decision line carries the owner: the failure modes this sweep
		// now has are per-account (one PayGate outage, one account on a tier the
		// config does not have) and these lines are the only place an operator
		// can see that N sites are being held for one owner. An empty owner is
		// an anonymous site.
		if keep, err := reconcile(st, site, now); err != nil {
			slog.Error("cleanup: reconcile failed, keeping site", "id", site.ViewID, "owner", site.Meta.OwnerAccountID, "err", err)
			continue
		} else if keep {
			// Two shapes of reprieve reach this line: the owner's current tier
			// no longer expires sites at all (expires is nil), or it still does
			// but its cap grew and carried the date out with it. The date says
			// which, so the message must not claim either.
			slog.Info("cleanup: kept expired site, its owner's current tier gives it more time",
				"id", site.ViewID, "owner", site.Meta.OwnerAccountID, "expires", site.Meta.ExpiresAt)
			continue
		}
		if err := stopContainers(site); err != nil {
			slog.Error("cleanup: could not stop the site's containers, keeping it", "id", site.ViewID, "owner", site.Meta.OwnerAccountID, "err", err)
			continue
		}
		if err := st.Delete(site); err != nil {
			if !errors.Is(err, store.ErrRemains) { // else the store said it
				slog.Error("cleanup: delete site", "id", site.ViewID, "owner", site.Meta.OwnerAccountID, "err", store.Kinds(err))
			}
			continue
		}
		slog.Info("cleanup: deleted expired site", "id", site.ViewID, "owner", site.Meta.OwnerAccountID)
		removed++
	}
	// The extension's account logs (sign-ups, sign-ins, tokens) keep the same
	// retention; it knows which accounts it holds as evidence. Those it holds
	// keep theirs up to the lock retention — after the loop above, so an
	// account whose last locked site was just purged is no longer held.
	if p, ok := ext.Get(); ok {
		if ap, ok := p.(ext.AccountProvenance); ok {
			before, heldBefore := provenanceCutoffs(now, st.LockRetention())
			ap.PurgeProvenance(before, heldBefore)
		}
	}
	// A salt goes once its day is over everywhere; the recorder prunes too,
	// but only while it runs.
	if opts.AnalyticsSalts != nil {
		if err := opts.AnalyticsSalts.Prune(now); err != nil {
			slog.Error("cleanup: prune analytics salts", "err", err)
		}
	}
	// Abuse reports are a log somebody typed; they go after the retention the
	// privacy page promises for logs.
	if n, err := st.PurgeReports(now.Add(-store.ReportRetention)); err != nil {
		slog.Error("cleanup: purge reports", "err", err)
	} else if n > 0 {
		slog.Info("cleanup: purged reports past retention", "count", n)
	}
	if err := st.PruneDatabaseDumps(now); err != nil {
		slog.Error("cleanup: remove the databases' dumps nobody needs", "err", err)
	}
	if _, err := st.PruneDanglingLinks(); err != nil {
		return removed, err
	}
	return removed, nil
}

// reopenContent opens the site's own content folder again when it is closed
// to Sitebin, and says when it may not. The operator learns of a site that
// visitors do not see, which only its owner opens to them.
func reopenContent(st *store.Store, site *store.Site) {
	switch opened, err := st.ReopenContent(site); {
	case errors.Is(err, store.ErrNotFound): // deleted meanwhile
	case err != nil:
		if tellOnce(site.Dir(), "closed") {
			slog.Error("cleanup: a site's own folder is closed to Sitebin and cannot be opened: the site is not served, not changed and in no backup",
				"id", site.ViewID, "owner", site.Meta.OwnerAccountID, "folder", site.ContentDir(), "err", err)
		}
	case opened:
		visitors := "as before"
		if site.Meta.Closed != nil && site.Meta.Mode != store.ModeContainer {
			visitors = "closed"
		}
		slog.Warn("cleanup: opened a site's own folder again, which was closed to Sitebin; a site that is closed to visitors is opened to them by its owner, on its edit page",
			"id", site.ViewID, "owner", site.Meta.OwnerAccountID, "visitors", visitors)
	}
}

// told keeps what the sweep said once in this process and need not repeat
// every few minutes.
var told sync.Map

// tellOnce reports whether what about the folder dir is still to be said.
func tellOnce(dir, what string) bool {
	_, was := told.LoadOrStore(dir+"\x00"+what, true)
	return !was
}

// finishDelete tries again to remove a deleted site some of which could not be
// removed, and reports whether it is gone.
func finishDelete(st *store.Store, site *store.Site) bool {
	if err := stopContainers(site); err != nil {
		slog.Error("cleanup: could not stop a deleted site's containers", "id", site.ViewID, "owner", site.Meta.OwnerAccountID, "err", err)
		return false
	}
	err := st.Delete(site)
	switch {
	case err == nil:
		slog.Info("cleanup: removed the rest of a deleted site", "id", site.ViewID, "owner", site.Meta.OwnerAccountID)
		return true
	case !errors.Is(err, store.ErrRemains):
		slog.Error("cleanup: delete site", "id", site.ViewID, "owner", site.Meta.OwnerAccountID, "err", store.Kinds(err))
	case tellOnce(site.Dir(), site.Meta.Locked.Reason):
		slog.Error("cleanup: a deleted site still keeps files that cannot be removed; `sitebin list` says what is in the way, and `sitebin delete`, as root, removes it",
			"id", site.ViewID, "owner", site.Meta.OwnerAccountID, "deleted_at", site.Meta.Locked.At, "err", store.Kinds(err))
	}
	return false
}

// sweepLeftovers removes what earlier versions left of sites they could not
// delete whole, and reports how many are gone. One that is not surely such a
// leftover is named and kept, once it is old enough for anybody to say: a site
// that is being made or restored has no meta.json either.
func sweepLeftovers(st *store.Store, now time.Time) (removed int) {
	left, err := st.Leftovers(now)
	if err != nil {
		slog.Error("cleanup: look for leftovers of deleted sites", "err", err)
		return 0
	}
	for _, l := range left {
		if !l.Sure {
			if !l.Fresh && tellOnce(l.ViewID, l.Kind) {
				slog.Warn("cleanup: a site's folder has no meta.json, and it may be no leftover of a deleted site: it is kept. `sitebin list` says more, and `sitebin delete --force` removes it",
					"id", l.ViewID, "why", l.Kind, "changed", l.Changed)
			}
			continue
		}
		slog.Warn("cleanup: removing what is left of a deleted site", "id", l.ViewID, "changed", l.Changed)
		switch err := st.ClearLeftover(l.ViewID, now, false); {
		case err == nil:
			slog.Info("cleanup: removed a leftover of a deleted site", "id", l.ViewID)
			removed++
		case !errors.Is(err, store.ErrRemains): // else the store said what is in the way
			slog.Error("cleanup: remove a leftover of a deleted site", "id", l.ViewID, "err", store.Kinds(err))
		}
	}
	return removed
}

// purgeLocked deletes a locked site past the lock retention and reports
// whether it did. A container project is stopped first, as for an expired
// site; the store decides again under the site lock, so an evidence hold or
// an unlock that arrived since the sweep read the site keeps it.
func purgeLocked(st *store.Store, site *store.Site, now time.Time) bool {
	// The sweep's snapshot can be minutes old by now (zones and domain
	// checks run first): read the site again before stopping anything, or a
	// container site unlocked meanwhile — already restarted by the runtime —
	// would be torn down and stay down.
	site, err := st.ByViewID(site.ViewID)
	if err != nil || !st.LockPurgeDue(site.Meta, now) {
		return false
	}
	l := site.Meta.Locked
	if err := stopContainers(site); err != nil {
		slog.Error("cleanup: could not stop a locked site's containers, keeping it", "id", site.ViewID, "owner", site.Meta.OwnerAccountID, "err", err)
		return false
	}
	purged, err := st.PurgeLocked(site, now)
	if err != nil {
		if !errors.Is(err, store.ErrRemains) { // else the store said it
			slog.Error("cleanup: purge a locked site past the lock retention", "id", site.ViewID, "owner", site.Meta.OwnerAccountID, "err", store.Kinds(err))
		}
		return false
	}
	if purged {
		slog.Info("cleanup: purged a locked site past the lock retention",
			"id", site.ViewID, "owner", site.Meta.OwnerAccountID, "locked_at", l.At, "locked_by", l.By,
			"reason", l.Reason, "retention_days", int(st.LockRetention()/(24*time.Hour)))
	}
	return purged
}

// provenanceCutoffs are the account-log cutoffs at now: before for every
// account (90 days), heldBefore for one held as evidence — a suspended
// account, or one owning a locked site — which keeps its log past the 90
// days up to the lock retention, never less than 90 days. A zero retention
// keeps locked sites forever, and heldBefore is zero: held logs are kept
// whole.
func provenanceCutoffs(now time.Time, lockRetention time.Duration) (before, heldBefore time.Time) {
	before = now.Add(-provenance.Retention)
	if lockRetention <= 0 {
		return before, time.Time{}
	}
	return before, now.Add(-max(provenance.Retention, lockRetention))
}

// reconcile restamps an owned site from its owner's CURRENT tier before the
// site is deleted, and reports whether the site should now be kept. A tier
// change between creation and expiry is invisible in the stamped meta, so an
// upgrade would otherwise arrive too late to save the site.
//
// An error means the owner's tier could not be determined; the caller must keep
// the site and retry on the next sweep. The error is wrapped so the log can
// tell a provider-side lookup failure apart from a local ApplyQuota failure
// (a disk error, or the site being deleted concurrently) — the two call for
// different responses from whoever reads the log.
//
// now is the sweep's timestamp, not a fresh read: ApplyQuota takes the site
// lock and re-reads meta.json from disk, so by the time it returns,
// site.Meta may reflect a concurrent write (e.g. an upload sliding the
// expiry forward) that happened while this site waited its turn in the
// sweep. The keep decision must re-test that fresh expiry against now,
// not just check it for nil, or such a site would be deleted anyway.
func reconcile(st *store.Store, site *store.Site, now time.Time) (keep bool, err error) {
	if site.Meta.OwnerAccountID == "" {
		return false, nil // anonymous: nothing to look up
	}
	p, ok := ext.Get()
	if !ok {
		return false, nil // community build: no accounts, no tiers
	}
	grant, found, err := p.QuotaFor(site.Meta.OwnerAccountID)
	if err != nil {
		return false, fmt.Errorf("quota lookup: %w", err)
	}
	if !found {
		return false, nil // the account is gone; the site is orphaned
	}
	// grace 0: this site already has an expiry, and a sweep must never invent one
	if err := st.ApplyQuota(site, store.Quota{
		Bytes:        grant.MaxSiteBytes,
		Files:        grant.MaxFiles,
		ExpiryDays:   grant.MaxExpiryDays,
		Domains:      grant.MaxCustomDomain,
		WebDAV:       grant.WebDAV,
		Git:          grant.Git,
		Analytics:    grant.Analytics,
		ABTests:      grant.ABTests,
		Forms:        grant.MaxForms,
		AccountBytes: grant.MaxAccountBytes,
	}, 0); err != nil {
		return false, fmt.Errorf("apply quota: %w", err)
	}
	return site.Meta.ExpiresAt == nil || !now.After(site.Meta.ExpiresAt.Add(grace)), nil
}

// CollectGit runs garbage collection on every site's repository where one is
// due (gitrepo.Collect: pushed to since its last collection, or once more a
// day after a push), one repository at a time (gc holds a git process slot
// for up to ten minutes), and first removes what an interrupted push left in
// its object store (gitrepo.RemoveLeftovers). It is only for the process that
// serves pushes: each repository is registered through BeginGitWrite first,
// so no push runs beside it, a delete or a lock that arrives during gc
// cancels it, and a repository with a push running is skipped until the next
// round. A locked site is never touched. Errors are logged and never stop the
// round.
func CollectGit(ctx context.Context, st *store.Store, git *gitrepo.Runner) {
	if git == nil {
		return
	}
	sites, err := st.AllSites()
	if err != nil {
		slog.Error("git gc: list sites", "err", err)
		return
	}
	for _, site := range sites {
		if ctx.Err() != nil {
			return
		}
		if site.Meta.IsLocked() || !gitrepo.Exists(site.GitDir()) {
			continue
		}
		collectOne(ctx, st, git, site)
	}
}

func collectOne(ctx context.Context, st *store.Store, git *gitrepo.Runner, site *store.Site) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	end, err := st.BeginGitWrite(site, cancel)
	if err != nil {
		if errors.Is(err, store.ErrGitBusy) || errors.Is(err, store.ErrLocked) || errors.Is(err, store.ErrNotFound) {
			slog.Debug("git gc skipped", "site", site.ViewID, "reason", err)
		} else {
			slog.Error("git gc: register", "site", site.ViewID, "err", err)
		}
		return
	}
	defer end()
	// The registration means no push runs: whatever a killed one left in
	// the object store is nobody's now, and it counts against the quota.
	if n, err := gitrepo.RemoveLeftovers(site.GitDir()); err != nil {
		slog.Error("git: remove the leftovers of an interrupted push", "site", site.ViewID, "err", err)
	} else if n > 0 {
		slog.Info("git: removed the leftovers of an interrupted push", "site", site.ViewID, "entries", n)
	}
	if _, err := git.Collect(ctx, site.GitDir()); err != nil {
		if ctx.Err() != nil {
			// Cancelled on purpose: a delete, a lock or the shutdown.
			slog.Debug("git gc stopped", "site", site.ViewID, "err", err)
			return
		}
		slog.Error("git gc", "site", site.ViewID, "err", err)
	}
}

// newTicker is time.NewTicker as Run reads it: the channel and the stop. A
// test drives Run's ticks through it.
var newTicker = func(d time.Duration) (<-chan time.Time, func()) {
	t := time.NewTicker(d)
	return t.C, t.Stop
}

// afterPass, when set, is told after each tick whether its pass ran.
var afterPass func(ran bool)

// Run sweeps on the given interval until ctx is cancelled, with opts. With a
// non-nil git runner (the one the API pushes through) each sweep is followed
// by a garbage collection of the changed repositories. A tick while
// opts.Writer answers false runs no pass; the first one skipped after a pass
// ran says so in one Debug line. While the sites are missing the passes do
// nothing, and the first one says so.
//
// It also clears what the last run left in tmp/, at once and after each sweep.
// That is no part of Sweep: `sitebin cleanup` runs beside a serving process,
// whose open uploads it cannot see.
func Run(ctx context.Context, st *store.Store, interval time.Duration, git *gitrepo.Runner, opts Options) {
	ticks, stop := newTicker(interval)
	defer stop()
	st.SweepTmp(time.Now())
	ranLast, lost := false, false
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			ran := opts.Writer == nil || opts.Writer()
			if ran {
				_, err := Sweep(st, time.Now(), opts)
				said := lost
				lost = errors.Is(err, store.ErrSitesLost)
				if err != nil && !(lost && said) {
					slog.Error("cleanup sweep", "err", err)
				}
				st.SweepTmp(time.Now())
				if !lost {
					CollectGit(ctx, st, git)
				}
			} else if ranLast {
				slog.Debug("cleanup: the sweep is skipped while this node is not the cluster's writer")
			}
			ranLast = ran
			if afterPass != nil {
				afterPass(ran)
			}
		}
	}
}

// RunFollower removes the database dumps that a cluster follower still has of
// its time as the writer (store.PruneFollowerDumps), at the start and then on
// the given interval, until ctx is cancelled. Nothing else sweeps there. It
// needs no contact with the writer.
func RunFollower(ctx context.Context, st *store.Store, interval time.Duration) {
	ticks, stop := newTicker(interval)
	defer stop()
	for {
		if err := st.PruneFollowerDumps(time.Now()); err != nil {
			slog.Error("cleanup: database dumps", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
	}
}
