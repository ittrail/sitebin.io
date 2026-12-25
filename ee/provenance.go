//go:build ee

package ee

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"time"

	"github.com/ittrail/sitebin.io/ee/account"
	"github.com/ittrail/sitebin.io/internal/auth"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/provenance"
)

// The account half of provenance: where an account came from (sign-up), where
// it signs in from, where each of its API tokens was minted — one abuser of
// 2026-09-28 minted a token in the minute the account was created — and the
// core's mirror of its site creations and deletions. See
// https://sitebin.io/docs/operations/#provenance.

var _ ext.AccountProvenance = (*provider)(nil)

// accountEntry builds an entry for a request that acted on an account. The
// address is auth.ClientIP's: the last X-Forwarded-For entry, the one Caddy
// appended.
func accountEntry(r *http.Request, action, surface, credential string) provenance.Entry {
	return provenance.Entry{
		Time:    time.Now().UTC(),
		Action:  action,
		Surface: surface,
		Auth:    credential,
		IP:      auth.ClientIP(r),
		UA:      r.UserAgent(),
	}
}

// RecordAccountProvenance adds an entry to the account's log. Best effort: a
// sign-in or a token is never refused because its record failed.
func (p *provider) RecordAccountProvenance(accountID string, e provenance.Entry) {
	if p.accounts == nil || accountID == "" {
		return
	}
	if err := p.accounts.RecordProvenance(accountID, e); err != nil && !errors.Is(err, account.ErrNotFound) {
		slog.Warn("provenance: could not record for an account", "account", accountID, "action", e.Action, "err", err)
	}
}

// recordAccount is RecordAccountProvenance for a request the account itself
// made.
func (p *provider) recordAccount(r *http.Request, accountID, action, surface, credential, detail string) {
	e := accountEntry(r, action, surface, credential)
	e.Account = accountID
	e.Detail = detail
	p.RecordAccountProvenance(accountID, e)
}

// PurgeProvenance drops account entries older than before. An account held as
// evidence — a suspended one, or one owning a locked site, the same holds
// that keep a locked site's own log and stop a GDPR deletion — keeps its log
// past that, but only back to heldBefore (the lock retention; zero keeps it
// whole). An account one of whose locked sites carries the operator's
// evidence hold ("case open") keeps everything.
func (p *provider) PurgeProvenance(before, heldBefore time.Time) {
	if p.accounts == nil {
		return
	}
	ids, err := p.accounts.ListIDs()
	if err != nil {
		slog.Error("provenance: could not list accounts for the purge", "err", err)
		return
	}
	for _, id := range ids {
		// The sweep runs every few minutes, and asking for the holds walks
		// the account's sites: ask only when there is something to purge.
		// heldBefore is never later than before, so an account with nothing
		// before `before` has nothing before heldBefore either.
		if !hasEntryBefore(p.accounts, id, before) {
			continue
		}
		acc, err := p.accounts.ByID(id)
		if err != nil {
			continue
		}
		// A suspended account is held whatever its sites say: with nothing
		// older than heldBefore there is nothing to purge, and its sites
		// need not be walked.
		if acc.Suspended() && (heldBefore.IsZero() || !hasEntryBefore(p.accounts, id, heldBefore)) {
			continue
		}
		locked, caseOpen, err := p.lockHolds(acc)
		if err != nil || caseOpen {
			continue // an error: keep, and ask again at the next sweep
		}
		cutoff := before
		if acc.Suspended() || locked {
			if heldBefore.IsZero() || !hasEntryBefore(p.accounts, id, heldBefore) {
				continue
			}
			cutoff = heldBefore
		}
		if n, err := p.accounts.PurgeProvenance(id, cutoff); err != nil {
			slog.Error("provenance: purge an account's log", "account", id, "err", err)
		} else if n > 0 {
			slog.Info("provenance: purged account entries past retention", "account", id, "entries", n)
		}
	}
}

// lockHolds reports whether a site the account is involved with is locked,
// and whether one of those locks carries an evidence hold. An account is
// involved with a site it OWNS or is an ADMIN of (listed in the site's
// meta.json, found through its share markers): the lock is evidence about
// what the account did there.
func (p *provider) lockHolds(acc *account.Account) (locked, caseOpen bool, err error) {
	infos, err := p.ownedSiteInfos(acc)
	if err != nil {
		return false, false, err
	}
	for _, info := range infos {
		if info.Locked.Holds() {
			locked = true
			if info.Locked.Hold != nil {
				return true, true, nil
			}
		}
	}
	if p.owner == nil {
		return locked, false, nil
	}
	marked, err := p.owner.SharedSites(acc.ID)
	if err != nil {
		return false, false, err
	}
	for _, id := range marked {
		admins, err := p.siteAdmins(id)
		switch {
		case errors.Is(err, ext.ErrSiteGone):
			continue
		case err != nil:
			return false, false, err
		case !listsAccount(admins, acc.ID):
			continue
		}
		if info, ok := p.host.Sites().Info(id); ok && info.Locked.Holds() {
			locked = true
			if info.Locked.Hold != nil {
				return true, true, nil
			}
		}
	}
	return locked, false, nil
}

// hasEntryBefore reports whether the account's log holds an entry the purge
// would drop.
func hasEntryBefore(st *account.Store, id string, before time.Time) bool {
	es, err := st.Provenance(id)
	if err != nil {
		return false
	}
	for _, e := range es {
		if e.Latest().Before(before) {
			return true
		}
	}
	return false
}

// recordSite adds a change the dashboard made to a site's log, through the
// core's optional seam.
func (p *provider) recordSite(r *http.Request, acc *account.Account, viewID, action, detail string) {
	sp, ok := p.host.Sites().(ext.SiteProvenance)
	if !ok {
		return
	}
	e := accountEntry(r, action, provenance.SurfaceDashboard, provenance.AuthSession)
	e.Account = acc.ID
	e.Detail = detail
	sp.RecordSiteProvenance(viewID, e)
}

// recordSiteDelete keeps a dashboard deletion in the account's log: the
// site's own log went with the site.
func (p *provider) recordSiteDelete(r *http.Request, acc *account.Account, viewID string) {
	e := accountEntry(r, provenance.ActionSiteDelete, provenance.SurfaceDashboard, provenance.AuthSession)
	e.Account = acc.ID
	e.Site = viewID
	p.RecordAccountProvenance(acc.ID, e)
}

// reqInfo carries a request's address and client into a context that does
// not otherwise have them: the MCP token verifier, which may create the
// account of a first-time user.
type reqInfo struct{ ip, ua string }

type reqInfoKey struct{}

func withReqInfo(ctx context.Context, r *http.Request) context.Context {
	return context.WithValue(ctx, reqInfoKey{}, reqInfo{ip: auth.ClientIP(r), ua: r.UserAgent()})
}

// recordTokenSignup records the sign-up of an account the MCP verifier just
// created from an access token — on the surface the token came through: the
// Git gate's when the request carried its marker, MCP's otherwise.
func (p *provider) recordTokenSignup(ctx context.Context, accountID string) {
	info, _ := ctx.Value(reqInfoKey{}).(reqInfo)
	surface := provenance.SurfaceMCP
	if ext.IsGitCaller(ctx) {
		surface = provenance.SurfaceGit
	}
	p.RecordAccountProvenance(accountID, provenance.Entry{
		Time:    time.Now().UTC(),
		Action:  provenance.ActionSignup,
		Surface: surface,
		Auth:    provenance.AuthOAuth,
		Account: accountID,
		IP:      info.ip,
		UA:      info.ua,
	})
}

// tokenDetail describes a minted token for the log: its name and the prefix
// the dashboard shows, never the secret.
func tokenDetail(tok account.Token) string {
	d := tok.Prefix + "…"
	if tok.Name != "" {
		d = "\"" + tok.Name + "\" " + d
	}
	return d
}

// counterpartNotice is a log line for the OTHER party of a change: the same
// notice, without the acting account, address or client. The actor's own
// line keeps them; the counterpart's log is exported to the counterpart, who
// must not receive the actor's identity.
func counterpartNotice(e provenance.Entry) provenance.Entry {
	e.Account, e.IP, e.UA = "", "", ""
	return e
}

// redactForeign copies an account log for export, blanking Account, IP and UA
// on every entry not made by this one (the core mirrors a site's deletion
// into its owner's log, whoever deleted it: another account, or somebody with
// the edit password and no account). The stored log is untouched.
func redactForeign(es []provenance.Entry, accountID string) []provenance.Entry {
	out := make([]provenance.Entry, len(es))
	for i, e := range es {
		if e.Account != accountID {
			e = counterpartNotice(e)
		}
		out[i] = e
	}
	return out
}

var idLikeToken = regexp.MustCompile(`[A-Za-z0-9]{26}`)

// withoutOtherAccounts is an own entry for the export with every account id
// but the exporting account's taken out of its Detail. The core's ownership
// lines name both accounts ("from <sender> to <recipient>") for the operator;
// the exported copy must not hand one party the other's id. Only the
// ownership actions are looked at: their detail is the only text that carries
// account ids. The stored line is untouched.
func withoutOtherAccounts(e provenance.Entry, self string) provenance.Entry {
	switch e.Action {
	case provenance.ActionTransfer, provenance.ActionAdopt, provenance.ActionAdmins:
	default:
		return e
	}
	e.Detail = idLikeToken.ReplaceAllStringFunc(e.Detail, func(w string) string {
		if w != self && ids.ValidID(w) {
			return "another account"
		}
		return w
	})
	return e
}
