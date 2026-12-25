package cleanup

import (
	"log/slog"

	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

// reconcileABTests backfills an owned site's stamp for tests between two sites
// from its owner's current plan, and follows a plan change. It writes only
// that field: the site's caps and expiry stay exactly as they are, and so does
// a test it holds, which runs again once the plan allows tests again. A
// community build, a lookup error and an unknown owner change nothing.
func reconcileABTests(st *store.Store, site *store.Site) {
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
	if equalBoolPtr(grant.ABTests, site.Meta.QuotaABTests) {
		return
	}
	if err := st.SetQuotaABTests(site, grant.ABTests); err != nil {
		slog.Error("cleanup: reconcile the stamp for tests", "id", site.ViewID, "owner", site.Meta.OwnerAccountID, "err", err)
	}
}
