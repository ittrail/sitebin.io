//go:build ee

package ee

import (
	"errors"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/ee/account"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/provenance"
	"github.com/ittrail/sitebin.io/internal/store"
)

// shownFindings is how many abuse-guard findings a register row lists.
const shownFindings = 3

// expiringSoon is the window the console highlights: a site falling due inside
// it is the operator's cue to act, because after it lapses the sweep deletes.
const expiringSoon = 7 * 24 * time.Hour

// isOperator reports whether acc is the instance's operator. BOTH conditions
// must hold: the account's resolved tier carries the admin flag, and its email
// is in SITEBIN_ADMIN_ACCOUNTS. The tier lets a plan source nominate an
// account; the allowlist lets the operator of the container confirm it.
//
// It does not ask whether the address is proven. The operator gave both the
// tier and the list, and what rests on this answer alone — the names in an
// operator zone and the scanner's exemption of the operator's own sites —
// must not come and go with what a sign-in provider says about an address at
// the moment: a name whose proof is gone for three days is detached. The
// console asks for the proof (isAdmin).
//
// The tier is read with the ordinary effectiveTier, which falls open to the
// stored tier when PayGate cannot be reached. That is safe precisely because
// the allowlist is the hard gate: degrading to a stored tier cannot promote
// anyone the operator has not already named.
func (p *provider) isOperator(acc *account.Account) bool {
	if acc == nil {
		return false
	}
	// The allowlist first: it is a string compare, and the tier can be a
	// PayGate call — which the abuse guard's operator check, asked for every
	// account whose upload trips a rule, should not make for strangers.
	return p.listedOperator(acc.Email) && p.effectiveTier(acc).Admin
}

// listedOperator reports whether SITEBIN_ADMIN_ACCOUNTS names the address.
func (p *provider) listedOperator(email string) bool {
	return slices.Contains(p.cfg.AdminAccounts, strings.ToLower(strings.TrimSpace(email)))
}

// isAdmin reports whether acc may reach the admin console: it is the
// operator's account (isOperator), and its address is proven to be the
// account's own (addressProven).
func (p *provider) isAdmin(acc *account.Account) bool {
	if !p.isOperator(acc) {
		return false
	}
	if !p.addressProven(acc) {
		if _, told := p.adminUnproven.LoadOrStore(acc.ID, true); !told {
			slog.Warn("admin console refused: the account's address is in SITEBIN_ADMIN_ACCOUNTS but was never verified",
				"account", acc.ID, "provider", acc.Provider)
		}
		return false
	}
	return true
}

// addressProven reports whether the address of acc is known to be that
// person's, which is what the allowlist rests on: an identity provider's
// unverified address is stored for display only, and several accounts can
// carry the same one. Two addresses count without the verified mark, because
// nothing could ever set it:
//
//   - a password account's on an instance that sends no mail. The address is
//     that account's alone (CreateLocal claims it), and only the operator can
//     have put the account on an admin tier;
//   - a Microsoft account's of the one tenant the operator named. Microsoft
//     sends no email_verified, and the tenant's administrator sets the address.
func (p *provider) addressProven(acc *account.Account) bool {
	switch {
	case acc.EmailVerified:
		return true
	case acc.Provider == account.Local:
		return p.mailer == nil
	default:
		return p.oidc.OneTenant(acc.Provider)
	}
}

// adminAccount resolves the request to an admin account. Callers that get
// ok=false must answer 404, not 403 or a login redirect: the console does not
// announce its existence to people who cannot use it, and "sign in and you
// could" is an announcement.
func (p *provider) adminAccount(r *http.Request) (*account.Account, bool) {
	acc, ok := p.currentAccount(r)
	if !ok || !p.isAdmin(acc) {
		return nil, false
	}
	return acc, true
}

// instanceFigures are the numbers above the list. They describe the whole
// instance, never the filtered subset — a filter narrows what you are looking
// at, not what is there.
type instanceFigures struct {
	Sites        int
	Owned        int
	Anonymous    int
	Bytes        int64
	Files        int
	Expiring     int // carrying any expiry
	ExpiringSoon int // falling due within expiringSoon
	Flagged      int // sites with at least one CSP violation
	Scanner      int // sites with abuse-guard findings not yet reviewed
	Locked       int // sites under the operator's hold
	Remaining    int // deleted sites with files that could not be removed
	Reports      int // abuse reports on file (they are kept 14 days)
}

// HumanBytes renders the stored total for the figure stub.
func (f instanceFigures) HumanBytes() string { return humanBytes(f.Bytes) }

func (p *provider) instanceStats(sites []ext.SiteInfo) instanceFigures {
	var f instanceFigures
	cutoff := time.Now().Add(expiringSoon)
	for _, s := range sites {
		f.Sites++
		if s.Owner != "" {
			f.Owned++
		} else {
			f.Anonymous++
		}
		f.Bytes += s.Bytes + s.GitBytes
		f.Files += s.Files
		if s.ExpiresAt != nil {
			f.Expiring++
			if s.ExpiresAt.Before(cutoff) {
				f.ExpiringSoon++
			}
		}
		if s.Violations > 0 {
			f.Flagged++
		}
		if len(s.Findings) > 0 {
			f.Scanner++
		}
		if s.Locked.Holds() {
			f.Locked++
		}
		if s.Locked.Deleted() {
			f.Remaining++
		}
	}
	return f
}

// ownerEmails resolves the distinct owner ids in sites to email addresses. An
// id that no longer resolves keeps its raw form rather than vanishing: an
// orphaned site is exactly the kind of thing an operator opened this page to
// find.
func (p *provider) ownerEmails(sites []ext.SiteInfo) map[string]string {
	out := map[string]string{}
	for _, s := range sites {
		if s.Owner == "" {
			continue
		}
		if _, done := out[s.Owner]; done {
			continue
		}
		if acc, err := p.accounts.ByID(s.Owner); err == nil {
			out[s.Owner] = acc.Email
		} else {
			out[s.Owner] = s.Owner
		}
	}
	return out
}

type adminRow struct {
	ext.SiteInfo
	OwnerLabel  string
	SizeText    string
	CreatedText string
	// ExpiryText is the compact column form: the bare date, or an em dash. The
	// dashboard's "expires 2026-08-28" phrasing reads well in a sentence and
	// wraps badly in a table that already has an Expiry heading.
	ExpiryText  string
	DomainsText string
	ExpiringNow bool
	ExpiryValue string // yyyy-mm-dd for the date input, empty when none
	BlockedText string // the destinations the site's pages were stopped from reaching
	// Confirming turns this row into the delete confirmation. The page's CSP
	// is script-src 'none', so a confirm() dialog would silently never appear;
	// the confirmation has to be a step the server renders.
	Confirming bool
	// DeleteNote is what else a delete of the site does, for that question.
	DeleteNote string
	// Locking and Unlocking are the same kind of step for the lock: locking
	// takes the site off the web and asks for the reason; unlocking puts it
	// back and its expiry in force again. Neither is a single stray click.
	Locking   bool
	Unlocking bool
	// LockText describes the lock for the row — date, who, reason — and is
	// empty for an unlocked site. LockedByMachine marks a lock a suspension
	// or the abuse guard placed, which the register offers to keep as the
	// operator's own.
	LockText        string
	LockBadge       string
	LockedByMachine bool
	// Removing marks a site that is deleted and not gone yet: its row says so
	// in the lock's place, and offers only to try again.
	Removing bool
	// RetentionText is what the lock retention does with a locked site:
	// "purge due <date>", "held (case open) …" (Held), or that it is kept
	// until unlocked when the instance keeps locks forever. PurgeDate is the
	// bare date the retention runs out, held or not (the steps name it), and
	// PurgePast that it has already passed.
	RetentionText string
	Held          bool
	PurgeDate     string
	PurgePast     bool
	// Holding and Unholding are the confirmation steps of the evidence hold.
	Holding   bool
	Unholding bool
	// FindingLines are the abuse guard's newest hits as the row shows them,
	// MoreFindings how many are not shown.
	FindingLines []string
	MoreFindings int
	// OwnerSuspended is the owner's suspension on the stack, with its date
	// and reason; empty for an active or anonymous owner.
	OwnerSuspended string
	// ShareLines are the site's admins and its open, paused or accepting
	// offers, one line each.
	ShareLines []string
}

type adminView struct {
	Email   string
	CSRF    string
	Figures instanceFigures
	Rows    []adminRow
	Query   string
	Filter  string
	Shown   int
	Flash   string
	// Params carries q and filter through the confirm step, so cancelling
	// returns to the list the operator was actually looking at. Params is
	// prefixed with "&" for appending to an existing query; ParamsQ is the
	// bare form for starting one.
	//
	// Both are template.URL: listParams builds them with url.Values.Encode,
	// so they are already escaped, and as plain strings html/template
	// escaped them again in query position — "filter=anon" became
	// "filter%3danon", and every cancel and redirect lost the view.
	Params  template.URL
	ParamsQ template.URL
	// Prov is each shown row's provenance, by view id; IP is the address
	// search's account panel, set when the query is an address or a range.
	Prov map[string]*rowProv
	IP   *ipPanel
	// RetentionDays is the lock retention in days, 0 when locks are kept
	// forever (and the evidence hold has nothing to hold off).
	RetentionDays int
	// Containers shows the Containers tab: the instance runs container
	// sites.
	Containers bool
	// Counts is how many of the instance's sites each filter holds, by the
	// filter's value ("" for all), whatever the query: the workspace's
	// register shows them on its filter chips.
	Counts map[string]int
}

// matches decides whether a site survives the text query. It searches the
// handles an operator is likely to have: the site's name, the view id, the
// owner's email, and a custom domain.
func matches(row adminRow, q string) bool {
	if q == "" {
		return true
	}
	if strings.Contains(strings.ToLower(row.ViewID), q) ||
		strings.Contains(strings.ToLower(row.Name), q) ||
		strings.Contains(strings.ToLower(row.OwnerLabel), q) {
		return true
	}
	for _, d := range row.Domains {
		if strings.Contains(strings.ToLower(d), q) {
			return true
		}
	}
	return false
}

func (p *provider) handleAdmin(w http.ResponseWriter, r *http.Request) {
	acc, ok := p.adminAccount(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	sites, err := p.host.Sites().All()
	if err != nil {
		// Never fall through to an empty list: telling an operator their
		// instance is empty is the one wrong answer to "what is on it".
		slog.Error("admin console could not enumerate sites", "admin", acc.ID, "err", err)
		http.Error(w, "could not read the instance's sites", http.StatusInternalServerError)
		return
	}

	figures := p.instanceStats(sites)
	emails := p.ownerEmails(sites)
	suspended := p.suspendedOwners(sites)
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	filter := r.URL.Query().Get("filter")
	confirm := r.URL.Query().Get("confirm")
	locking := r.URL.Query().Get("lock")
	unlocking := r.URL.Query().Get("unlock")
	holding := r.URL.Query().Get("hold")
	unholding := r.URL.Query().Get("unhold")
	now := time.Now()
	cutoff := now.Add(expiringSoon)

	// A query that is an address or a CIDR range searches provenance instead
	// of names: every site whose log names an address in it.
	ipMatch, ipMode := provenance.ParseMatch(q)
	var seen map[string][]provenance.Entry
	if ipMode {
		if sp, ok := p.siteProvenance(); ok {
			var err error
			if seen, err = sp.SitesSeenFrom(ipMatch); err != nil {
				slog.Error("admin console could not search provenance", "admin", acc.ID, "err", err)
				http.Error(w, "could not search the instance's provenance", http.StatusInternalServerError)
				return
			}
		}
	}

	offersBySite := p.openOffersBySite()
	rows := make([]adminRow, 0, len(sites))
	counts := map[string]int{}
	for _, s := range sites {
		row := adminRow{
			SiteInfo:       s,
			OwnerLabel:     emails[s.Owner],
			SizeText:       humanBytes(s.Bytes + s.GitBytes),
			CreatedText:    s.CreatedAt.Local().Format("2006-01-02"),
			ExpiryText:     "—",
			DomainsText:    strings.Join(s.Domains, ", "),
			BlockedText:    strings.Join(s.Blocked, ", "),
			Confirming:     s.ViewID == confirm,
			Locking:        s.ViewID == locking && !s.Locked.Deleted(),
			Unlocking:      s.ViewID == unlocking && s.Locked.Holds(),
			OwnerSuspended: suspended[s.Owner],
			ShareLines:     p.shareLines(s.Admins, offersBySite[s.ViewID]),
			DeleteNote:     versionBQuestion(s),
		}
		if l := s.Locked; l.Deleted() {
			row.Removing = true
			row.LockText, row.LockBadge = lockText(l), lockBadge(l)
			row.RetentionText = "the cleanup sweep tries again by itself"
		} else if l != nil {
			row.LockText, row.LockBadge = lockText(l), lockBadge(l)
			row.LockedByMachine = l.By == ext.LockByAccount || l.By == ext.LockByScanner
			row.RetentionText = p.retentionText(l)
			row.Held = l.Hold != nil
			if l.PurgeAt != nil {
				row.PurgeDate = l.PurgeAt.Local().Format("2006-01-02")
				row.PurgePast = !l.PurgeAt.After(now)
			}
			row.Holding = s.ViewID == holding && l.Hold == nil && p.host.LockRetention() > 0
			row.Unholding = s.ViewID == unholding && l.Hold != nil
		}
		shown := s.Findings
		if n := len(shown); n > shownFindings {
			// the newest are the last ones
			shown, row.MoreFindings = shown[n-shownFindings:], n-shownFindings
		}
		for _, f := range shown {
			row.FindingLines = append(row.FindingLines, findingText(f))
		}
		if row.OwnerLabel == "" {
			row.OwnerLabel = "anonymous"
		}
		if s.ExpiresAt != nil {
			row.ExpiringNow = s.ExpiresAt.Before(cutoff)
			row.ExpiryValue = s.ExpiresAt.Local().Format("2006-01-02")
			row.ExpiryText = row.ExpiryValue
		}
		counts[""]++
		if s.Owner != "" {
			counts["owned"]++
		} else {
			counts["anon"]++
		}
		if row.ExpiringNow {
			counts["expiring"]++
		}
		if s.Origin == store.OriginMCP {
			counts["mcp"]++
		}
		if s.Violations > 0 || len(s.Findings) > 0 {
			counts["flagged"]++
		}
		switch {
		case s.Locked.Deleted():
			counts["deleted"]++
		case s.Locked != nil:
			counts["locked"]++
		}
		switch filter {
		case "owned":
			if s.Owner == "" {
				continue
			}
		case "anon":
			if s.Owner != "" {
				continue
			}
		case "expiring":
			if !row.ExpiringNow {
				continue
			}
		case "mcp":
			// Sites an agent created. The marker is provenance only, but
			// "what did the agents make?" is the first question an operator
			// asks when agent-driven abuse turns up.
			if s.Origin != store.OriginMCP {
				continue
			}
		case "flagged":
			// Either signal: the abuse guard's findings, or a CSP report
			// naming a blocked destination.
			if s.Violations == 0 && len(s.Findings) == 0 {
				continue
			}
		case "locked":
			if !s.Locked.Holds() {
				continue
			}
		case "deleted":
			// Deleted, with files that could not be removed: the operator's
			// to clear.
			if !s.Locked.Deleted() {
				continue
			}
		}
		if ipMode {
			if _, ok := seen[s.ViewID]; !ok {
				continue
			}
		} else if !matches(row, q) {
			continue
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(a, b int) bool { return rows[a].CreatedAt.After(rows[b].CreatedAt) })

	var panel *ipPanel
	if ipMode {
		panel = p.ipSearch(ipMatch, seen)
	}
	if reps, err := p.host.Sites().Reports(); err == nil {
		figures.Reports = len(reps)
	}
	p.securityHeaders(w)
	adminTmpl.Execute(w, adminView{
		RetentionDays: int(p.host.LockRetention() / (24 * time.Hour)),
		Containers:    p.containerLimits != nil,
		Counts:        counts,
		Prov:          p.rowProvenance(rows),
		IP:            panel,
		Email:         acc.Email,
		CSRF:          p.csrf(acc),
		Figures:       figures,
		Rows:          rows,
		Query:         r.URL.Query().Get("q"),
		Filter:        filter,
		Shown:         len(rows),
		Flash:         r.URL.Query().Get("flash"),
		Params:        template.URL(listParams(r)),
		ParamsQ:       template.URL(strings.TrimPrefix(listParams(r), "&")),
	})
}

// lockText is a lock as the register's row states it: when, who, and why.
func lockText(l *ext.SiteLock) string {
	if l.Deleted() {
		return "deleted " + l.At.Local().Format("2006-01-02 15:04") + " · " + l.Reason
	}
	who := "by an admin"
	switch l.By {
	case ext.LockByAccount:
		who = "with the owner's suspension"
	case ext.LockByScanner:
		who = "by the scanner"
	}
	out := "locked " + l.At.Local().Format("2006-01-02 15:04") + " " + who
	if l.Reason != "" {
		out += " · " + l.Reason
	}
	return out
}

// lockBadge is the word beside lockText.
func lockBadge(l *ext.SiteLock) string {
	if l.Deleted() {
		return "DELETED"
	}
	return "LOCKED"
}

// retentionText is what the lock retention does with a lock, as the
// register's row states it. The date comes from the core (PurgeAt), which
// is the rule the sweep applies.
func (p *provider) retentionText(l *ext.SiteLock) string {
	if h := l.Hold; h != nil {
		out := "held (case open) since " + h.At.Local().Format("2006-01-02") + " by " + p.holderLabel(h.By)
		if l.PurgeAt != nil {
			out += " · retention ends " + l.PurgeAt.Local().Format("2006-01-02")
		}
		return out
	}
	if l.PurgeAt != nil {
		return "purge due " + l.PurgeAt.Local().Format("2006-01-02")
	}
	return "kept until unlocked"
}

// holderLabel names who placed an evidence hold: an admin's email where the
// account still exists, the CLI, or the raw id.
func (p *provider) holderLabel(by string) string {
	if by == store.HoldByCLI {
		return "the CLI"
	}
	if acc, err := p.accounts.ByID(by); err == nil {
		return acc.Email
	}
	return by
}

// listParams re-encodes just the list's own query so a redirect or a cancel
// link lands back on the same view, without carrying "confirm" along.
func listParams(r *http.Request) string {
	v := url.Values{}
	if q := r.URL.Query().Get("q"); q != "" {
		v.Set("q", q)
	}
	if f := r.URL.Query().Get("filter"); f != "" {
		v.Set("filter", f)
	}
	if len(v) == 0 {
		return ""
	}
	return "&" + v.Encode()
}

func (p *provider) handleAdminDelete(w http.ResponseWriter, r *http.Request) {
	acc, ok := p.adminAccount(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if !p.checkCSRF(r, acc) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	viewID := r.PathValue("id")
	// ForceDelete: the operator's takedown is the one delete a lock does not
	// stop. The confirmation step said the site was locked.
	if err := p.host.Sites().ForceDelete(viewID); err != nil {
		if errors.Is(err, ext.ErrSiteRemains) {
			slog.Info("admin deleted a site; some of its files remain", "admin", acc.ID, "site", viewID)
			p.renderRemains(w, err, "/account/admin")
			return
		}
		http.Error(w, "could not delete the site", http.StatusInternalServerError)
		return
	}
	// An operator acting on sites that are not theirs leaves a trail.
	slog.Info("admin deleted a site", "admin", acc.ID, "site", viewID)
	p.redirect(w, r, "/account/admin?flash=deleted"+listParams(r))
}

// handleAdminLock places the operator's hold on a site, or turns a
// suspension's lock into the operator's own ("keep locked"), which an
// unsuspension then leaves in place.
func (p *provider) handleAdminLock(w http.ResponseWriter, r *http.Request) {
	acc, ok := p.adminAccount(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if !p.checkCSRF(r, acc) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	viewID := r.PathValue("id")
	reason := store.CleanLockReason(r.PostFormValue("reason"))
	if err := p.host.Sites().SetLock(viewID, &ext.SiteLock{At: time.Now(), Reason: reason, By: ext.LockByAdmin}); err != nil {
		slog.Error("admin could not lock a site", "admin", acc.ID, "site", viewID, "err", err)
		http.Error(w, "could not lock the site", http.StatusInternalServerError)
		return
	}
	slog.Info("admin locked a site", "admin", acc.ID, "site", viewID, "reason", reason)
	if r.URL.Query().Get("return") == "reports" {
		// locked from the Reports tab: back to it
		p.redirect(w, r, "/account/admin/reports?flash=locked")
		return
	}
	p.redirect(w, r, "/account/admin?flash=locked"+listParams(r))
}

// handleAdminUnlock lifts any lock, the operator's or a suspension's.
func (p *provider) handleAdminUnlock(w http.ResponseWriter, r *http.Request) {
	acc, ok := p.adminAccount(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if !p.checkCSRF(r, acc) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	viewID := r.PathValue("id")
	if err := p.host.Sites().SetLock(viewID, nil); err != nil {
		slog.Error("admin could not unlock a site", "admin", acc.ID, "site", viewID, "err", err)
		http.Error(w, "could not unlock the site", http.StatusInternalServerError)
		return
	}
	slog.Info("admin unlocked a site", "admin", acc.ID, "site", viewID)
	p.redirect(w, r, "/account/admin?flash=unlocked"+listParams(r))
}

// handleAdminHold places the operator's evidence hold on a locked site: a
// case, investigation or proceeding is open, so the cleanup sweep keeps the
// site past the lock retention until the hold is released.
func (p *provider) handleAdminHold(w http.ResponseWriter, r *http.Request) {
	p.adminSetHold(w, r, true)
}

// handleAdminUnhold releases the evidence hold: the lock retention applies
// again, and a lock already older than it is purged at the next sweep.
func (p *provider) handleAdminUnhold(w http.ResponseWriter, r *http.Request) {
	p.adminSetHold(w, r, false)
}

func (p *provider) adminSetHold(w http.ResponseWriter, r *http.Request, hold bool) {
	acc, ok := p.adminAccount(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if !p.checkCSRF(r, acc) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	viewID := r.PathValue("id")
	var h *ext.LockHold
	if hold {
		h = &ext.LockHold{At: time.Now(), By: acc.ID}
	}
	if err := p.host.Sites().SetHold(viewID, h); err != nil {
		if errors.Is(err, ext.ErrSiteNotLocked) {
			http.Error(w, "the site is not locked: an evidence hold keeps a locked site", http.StatusConflict)
			return
		}
		slog.Error("admin could not change a site's evidence hold", "admin", acc.ID, "site", viewID, "hold", hold, "err", err)
		http.Error(w, "could not change the evidence hold", http.StatusInternalServerError)
		return
	}
	if hold {
		slog.Info("admin placed an evidence hold", "admin", acc.ID, "site", viewID)
		p.redirect(w, r, "/account/admin?flash=held"+listParams(r))
		return
	}
	slog.Info("admin released an evidence hold", "admin", acc.ID, "site", viewID)
	p.redirect(w, r, "/account/admin?flash=unheld"+listParams(r))
}

func (p *provider) handleAdminExpiry(w http.ResponseWriter, r *http.Request) {
	acc, ok := p.adminAccount(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if !p.checkCSRF(r, acc) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	viewID := r.PathValue("id")
	var at *time.Time
	if raw := strings.TrimSpace(r.FormValue("expires")); raw != "" {
		// End of the chosen day, in the server's zone: an operator picking a
		// date means "through that day", not "at midnight as it begins".
		d, err := time.ParseInLocation("2006-01-02", raw, time.Local)
		if err != nil {
			http.Error(w, "expiry must be a date like 2027-01-31", http.StatusBadRequest)
			return
		}
		d = d.Add(24*time.Hour - time.Second)
		at = &d
	}
	if err := p.host.Sites().SetExpiry(viewID, at); err != nil {
		http.Error(w, "could not set the expiry", http.StatusInternalServerError)
		return
	}
	slog.Info("admin set a site's expiry", "admin", acc.ID, "site", viewID, "expires", at)
	p.redirect(w, r, "/account/admin?flash=expiry"+listParams(r))
}
