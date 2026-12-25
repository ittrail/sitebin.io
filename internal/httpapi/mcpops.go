package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/mcp"
	"github.com/ittrail/sitebin.io/internal/provenance"
	"github.com/ittrail/sitebin.io/internal/store"
)

// mcpOps implements mcp.Ops on top of the JSON API's own helpers. Every rule
// an agent meets here — the account gate, tier quotas, expiry caps, rate
// limits, the Argon2 verify cache — is the rule curl meets, because it is
// literally the same code. Nothing about authorization is restated in this
// file; what is here is translation.
type mcpOps struct{ a *API }

// Authenticate resolves the request's credentials. It is the ONLY place MCP
// decides who a caller is, which is what lets a second kind of credential —
// an OAuth access token — be one branch here rather than a change to twelve
// tool handlers.
//
// It accepts a bearer token and nothing else. The extension's AuthorizeCreate
// additionally honours a dashboard session cookie, so an exotic caller — a
// browser-based MCP client carrying a live Sitebin session — could create an
// owned site here while the per-site tools still ask it for edit passwords.
// That asymmetry is deliberate and errs strict: a session cookie is a person
// at a keyboard, and an agent should be holding a token it was given on
// purpose, not riding someone's browser login.
//
// With OAuth on, the lazy challenge in front of /mcp has already resolved any
// bearer and left the credential in the request context; it is taken from
// there rather than verified a second time. Without it — OAuth off, or no
// bearer sent — the bearer is resolved here, as it always was.
func (o mcpOps) Authenticate(r *http.Request) mcp.Auth {
	auth := mcp.Auth{ClientIP: clientIP(r), Request: r}
	p, ok := ext.Get()
	if !ok {
		return auth // community build: no accounts, no tokens, fully open
	}
	auth.AccountsEnabled = p.AccountsEnabled()
	cred, ok := ext.CredentialFrom(r.Context())
	if !ok {
		cred, ok = p.BearerCredential(r)
	}
	if ok {
		auth.AccountID = cred.AccountID
		auth.Scopes = cred.Scopes
		auth.OAuth = cred.OAuth
	}
	return auth
}

// ---- errors ----

// mcpError turns an internal error into the sentence the agent is shown. The
// agent reads nothing else at the moment it is stuck, so every message says
// what to do next, and anything unexpected is logged here and replaced rather
// than leaked.
func (o mcpOps) mcpError(err error) error {
	var ae *apiError
	if asAPIError(err, &ae) {
		var be *briefedError
		if errors.As(err, &be) {
			return &mcp.DetailError{Msg: ae.msg, Brief: be.brief}
		}
		return errors.New(ae.msg)
	}
	switch {
	case errors.Is(err, store.ErrNotFound):
		return errors.New("no site with that edit_id — check the id, or list_sites if you have an account token")
	case errors.Is(err, store.ErrDomainTaken):
		return errors.New("that domain is already in use by another site")
	case errors.Is(err, store.ErrAccountFull): // before ErrTooLarge, which it also is
		return errors.New("your account's storage is full: your sites together hold all the storage your plan allows — delete files or sites, or use a plan with more storage")
	case errors.Is(err, store.ErrNoRoom): // likewise
		return errors.New(store.ErrNoRoom.Error())
	case errors.Is(err, store.ErrTooLarge):
		return errors.New("the site's size limit would be exceeded — delete files, or use a plan with a larger quota")
	case errors.Is(err, store.ErrTooManyFiles):
		return errors.New("the site's file-count limit would be exceeded")
	case errors.Is(err, store.ErrTooManyDomain), errors.Is(err, store.ErrBadDomain):
		return errors.New(err.Error())
	case errors.Is(err, store.ErrTooDeep): // before ErrBadPath, which it also is
		return errors.New(store.ErrTooDeep.Error())
	case errors.Is(err, store.ErrBadPath):
		return errors.New("invalid file path: use a relative path with forward slashes, e.g. assets/app.js")
	case store.OwnFolder(err): // before ErrUnreadable, which it also is
		return errors.New(unreadableMessage(err))
	case errors.Is(err, store.ErrUnreadable):
		msg := err.Error() + " - " + unreadableMCP
		if !errors.Is(err, fsx.ErrTooDeep) {
			msg += "delete_file with that folder, which removes it and everything in it; "
		}
		return &mcp.DetailError{Msg: msg + unreadableWaysMCP, Brief: unreadableMCP + unreadableWaysMCP}
	case errors.Is(err, store.ErrReadOnly):
		return &mcp.DetailError{Msg: readOnlyMessage(err), Brief: msgFolderReadOnly}
	case errors.Is(err, store.ErrFormNotFound):
		return errors.New("no form with that key on this site — list_forms shows the keys")
	case errors.Is(err, store.ErrFormActive):
		return errors.New("this form's recipient has already confirmed; there is nothing to resend")
	case errors.Is(err, store.ErrNoWebhook):
		return errors.New("this form has no webhook — set one with update_form and webhook_url")
	case errors.Is(err, store.ErrWebhookActive):
		return errors.New("this form's webhook is already verified; there is no code to send or enter")
	case errors.Is(err, store.ErrWebhookNotActive):
		return errors.New("this form's webhook is not verified yet — pass the code its endpoint received with action verify, or send_code for a new one")
	case errors.Is(err, store.ErrWebhookStale):
		return errors.New("this form's webhook has changed in the meantime — list_forms shows it as it is now")
	case errors.Is(err, store.ErrReplaceBusy):
		return errors.New(msgReplaceBusy)
	case errors.As(err, new(*store.HeldError)):
		var held *store.HeldError
		errors.As(err, &held)
		return lockedRefusal(held.Lock)
	case errors.As(err, new(*store.RemainsError)):
		var rem *store.RemainsError
		errors.As(err, &rem)
		return &mcp.DetailError{Msg: rem.Error(), Brief: rem.Brief()}
	case errors.Is(err, store.ErrLocked):
		return errors.New(store.LockedMessage(nil))
	case errors.Is(err, store.ErrFollower):
		// The write barrier cut the call: this node turned cluster follower
		// while it ran, as storeError says. An expected end of a
		// switchover, not an internal error.
		o.a.log.Info("an mcp write was refused: this node turned cluster follower while it ran")
		return errors.New(msgFollowerMCP)
	default:
		o.a.log.Error("mcp internal error", "err", err)
		return errors.New("internal error")
	}
}

// unreadableMCP is a store.ErrUnreadable for an agent, without the folder's
// name, and unreadableWaysMCP what helps whoever does not know it.
const (
	unreadableMCP     = "a folder of this site cannot be read, so the site cannot be counted or checked and this was refused. Ways out: "
	unreadableWaysMCP = "write_files with replace set and every file the site should have, which removes the folder; " +
		"restoring an earlier version on the edit page, if the instance keeps backups; " +
		"or, if the site's app made the folder, starting its project (in container mode, if the site has left it) so that the app can repair it"
)

// ---- site addressing ----

// openSiteAs authenticates one tool call against one site and returns the
// standing the connection's account has on it (accountStanding: the owner or
// an admin), or standNone when the edit password opened it. It is
// withEditAuth's rule set, reached without an http.ResponseWriter:
//
//   - an account token or OAuth grant whose account stands on the site (its
//     owner, or a live admin) stands in for the edit password;
//   - otherwise the edit password is verified through the same rate-limited,
//     cached path the API and FTP use;
//   - and a site created without an account has no API on a gated instance,
//     so it has no MCP either.
//
// The last rule is where MCP is deliberately stricter than the JSON API: the
// API lets Sitebin's own pages through on browser fetch metadata, and an MCP
// client is never one of Sitebin's own pages. MCP never reads a session.
//
// A locked site is refused once the caller has authenticated, exactly as
// withEditAuth refuses it; get_site alone opens one (openSiteEvenLocked), so
// an agent can see and report the lock.
func (o mcpOps) openSiteAs(auth mcp.Auth, ref mcp.SiteRef) (*store.Site, standing, error) {
	site, st, err := o.openSiteEvenLocked(auth, ref)
	if err != nil {
		return nil, standNone, err
	}
	if site.Meta.IsLocked() {
		return nil, standNone, lockedRefusal(site.Meta.Locked)
	}
	return site, st, nil
}

// openSiteEvenLocked is openSiteAs without the lock refusal. get_site uses
// it, whose result then carries the lock and no files, and delete_site, which
// refuses a locked site itself and goes on with an unfinished delete.
func (o mcpOps) openSiteEvenLocked(auth mcp.Auth, ref mcp.SiteRef) (*store.Site, standing, error) {
	if strings.TrimSpace(ref.EditID) == "" {
		return nil, standNone, errors.New("edit_id is required")
	}
	site, err := o.a.st.ByEditID(ref.EditID)
	if err != nil {
		return nil, standNone, o.mcpError(err)
	}
	st, err := o.a.accountStanding(site, auth.AccountID)
	if err != nil {
		// A listed admin whose plan could not be asked: this call is
		// refused, never answered with the edit_password prompt.
		return nil, standNone, o.mcpError(err)
	}
	if st != standNone {
		requireStanding(site, actor{account: auth.AccountID, role: st.role()})
		return site, st, nil
	}
	if ref.EditPassword == "" {
		if auth.AccountID != "" {
			return nil, standNone, errors.New("this site is not owned by the connected account: pass its edit_password, or use list_sites to see the sites this token can manage")
		}
		return nil, standNone, errors.New("edit_password is required for this site — it was returned once by create_site")
	}
	if strings.HasPrefix(ref.EditPassword, ids.UploadTokenPrefix) {
		return nil, standNone, errors.New("that is an upload token from open_upload: it works only with your own HTTP client on its upload_url or webdav_url — pass the site's edit_password here, or connect with an account API token")
	}
	switch o.a.verifyEditIP(auth.ClientIP, site, ref.EditPassword) {
	case verifyOK:
		if o.a.gatedAnonymous(site) {
			return nil, standNone, errors.New("this site was created without an account, so it cannot be managed by a script or an agent — create it with an account API token at " + o.a.apiAccountHint() + " to automate it")
		}
		requireStanding(site, actor{role: rolePassword})
		return site, standNone, nil
	case verifyThrottled:
		return nil, standNone, errors.New("too many password attempts for this site, slow down")
	default:
		return nil, standNone, errors.New("wrong edit_password")
	}
}

// ---- results ----

// siteResult maps a site onto the struct every site-shaped tool returns, for
// the caller openSiteAs let in as st: an admin's tags are the admin's own.
func (o mcpOps) siteResult(site *store.Site, auth mcp.Auth, st standing) *mcp.SiteResult {
	files, err := o.a.st.ListFiles(site)
	if err != nil || site.Meta.IsLocked() {
		// A locked site's content stays out of reach, its file names too.
		files = []store.FileInfo{}
	}
	usage, _ := o.a.st.SiteUsage(site)
	m := site.Meta
	out := &mcp.SiteResult{
		ID:            m.ID,
		EditID:        m.EditID,
		ViewURL:       o.a.cfg.ViewURL(m.ID),
		EditURL:       o.a.cfg.EditURL(m.EditID),
		Name:          m.Name,
		Tags:          o.a.tagsFor(site, st.role(), auth.AccountID),
		Mode:          m.Mode,
		EntryFile:     m.EntryFile,
		SPAFallback:   m.SPAFallback,
		Cache:         m.Cache,
		CacheRules:    mcpCacheRules(m.CacheRules),
		NotFoundPage:  m.NotFoundPage,
		ViewProtected: m.ViewPasswordProtected,
		WebDAVEnabled: m.WebDAVEnabled,
		FTPEnabled:    m.FTPEnabled,
		CustomDomains: m.CustomDomains,
		ExpiresAt:     m.ExpiresAt,
		ExpiryCapDays: o.a.expiryCap(site),
		Files:         make([]mcp.FileInfo, 0, len(files)),
		Bytes:         usage.Bytes(), // files + repository; no new field for the repository
		FileCount:     usage.Files,
		MaxBytes:      o.a.st.EffMaxBytes(site),
		MaxFiles:      o.a.st.EffMaxFiles(site),
		Locked:        mcpLock(m.Locked),
		Closed:        closedToVisitors(site),
		// In warnings, an existing field: a client that cached the output
		// schema rejects a result carrying a field it has not seen.
		Warnings: o.a.startPageWarnings(site),
	}
	if out.Closed {
		out.Warnings = append(out.Warnings, closedWarning)
	}
	for _, f := range files {
		out.Files = append(out.Files, mcp.FileInfo{Path: f.Path, Bytes: f.Size})
	}
	for _, p := range o.a.pendingDomains(site) {
		out.PendingDomains = append(out.PendingDomains, mcp.PendingDomain{Domain: p.Domain, TXTName: p.TXTName, TXTValue: p.TXTValue, CNAMETarget: p.CNAMETarget})
	}
	for _, d := range slices.Sorted(maps.Keys(m.DomainRedirects)) {
		r := m.DomainRedirects[d]
		out.DomainRedirects = append(out.DomainRedirects, mcp.DomainRedirect{Domain: d, To: r.To, Code: r.Code})
	}
	if va := m.ViewAddress; va != nil && m.Mode != store.ModeContainer {
		out.ViewAddress = &mcp.ViewAddress{Mode: va.Mode, To: va.To, Code: va.Code}
	}
	for _, ad := range m.Addresses {
		e := mcp.Address{Endpoint: ad.Endpoint, URL: o.a.cfg.ViewURL(ad.Label)}
		if r := ad.Rule; r != nil {
			e.Mode, e.To, e.Code = r.Mode, r.To, r.Code
		}
		if ad.Label == m.ID && ad.Rule != nil {
			out.ViewAddress = &mcp.ViewAddress{Mode: ad.Rule.Mode, To: ad.Rule.To, Code: ad.Rule.Code}
		}
		out.Addresses = append(out.Addresses, e)
	}
	for _, d := range slices.Sorted(maps.Keys(m.DomainTargets)) {
		e := m.DomainTargets[d]
		out.DomainTargets = append(out.DomainTargets, mcp.DomainTarget{Domain: d, Endpoint: e, Declared: m.HasEndpoint(e)})
	}
	// That the site is in a test is read from it, so a connection that may
	// not read sites is not told.
	if auth.CanRead() {
		out.Warnings = append(out.Warnings, o.a.testWarnings(site)...)
	}
	return out
}

// closedToVisitors reports whether visitors see nothing of the site because
// its own folder was closed (store.Meta.Closed), as its owner is told.
func closedToVisitors(site *store.Site) bool {
	return site.Meta.Closed != nil && site.Meta.Mode != store.ModeContainer
}

// closedWarning tells an agent why nobody sees what it publishes.
const closedWarning = "Visitors see nothing of this site: its own folder was closed. Its owner can open it to them again on the edit page (edit_url)."

// mcpLock is the lock as an agent sees it: when, and why — never who placed
// it, which is the operator's business. Nil for an unlocked site, which keeps
// every unlocked site's result exactly what it was before locks existed: a
// client holding an output schema cached before the field existed only ever
// meets it on a locked site.
func mcpLock(l *store.SiteLock) *mcp.SiteLock {
	if l == nil {
		return nil
	}
	reason := l.Reason
	if l.By == store.LockByDelete {
		reason = store.LockedMessage(l)
	}
	return &mcp.SiteLock{At: l.At, Reason: reason}
}

// settings maps the tool argument onto the JSON API's updateSet, so
// applySettings — and every expiry and quota rule inside it — is reached
// unchanged. ExpiresAt is the interesting one: the API distinguishes absent,
// null and a timestamp through json.RawMessage, and MCP's *string carries the
// same three states as nil, "" and a value.
func settingsToUpdateSet(s mcp.Settings) updateSet {
	set := updateSet{
		Name:         s.Name,
		Tags:         s.Tags,
		Mode:         s.Mode,
		EntryFile:    s.EntryFile,
		ViewPassword: s.ViewPassword,
		WebDAV:       s.WebDAV,
		FTP:          s.FTP,
		SPA:          s.SPA,
		Cache:        s.Cache,
		NotFoundPage: s.NotFoundPage,
	}
	if s.CacheRules != nil {
		rules := make([]store.CacheRule, 0, len(*s.CacheRules))
		for _, r := range *s.CacheRules {
			rules = append(rules, store.CacheRule{Pattern: r.Pattern, Cache: r.Cache})
		}
		set.CacheRules = &rules
	}
	if s.ExpiresAt != nil {
		if *s.ExpiresAt == "" {
			set.ExpiresAt = []byte("null")
		} else {
			set.ExpiresAt = []byte(fmt.Sprintf("%q", *s.ExpiresAt))
		}
	}
	return set
}

// ---- tools ----

func (o mcpOps) CreateSite(_ context.Context, auth mcp.Auth, in mcp.CreateInput) (*mcp.SiteResult, error) {
	if !o.a.createLimiter.Allow(clientNet(auth.ClientIP)) {
		return nil, errors.New("site creation rate limit reached, try again later")
	}
	// The MCP request is handed to createSiteWith so the extension resolves the
	// caller's tier from the same Authorization header the tools authenticated
	// with. browserOK is false: an MCP client is never one of Sitebin's pages.
	act := mcpActor(auth, nil, standNone)
	site, editPassword, warnings, err := o.a.createSiteWith(auth.Request, createOpts{
		origin:    store.OriginMCP,
		browserOK: false,
		actor:     &act,
		fill: func(site *store.Site) (updateSet, error) {
			for _, f := range in.Files {
				if err := o.a.st.SaveFile(site, f.Path, bytes.NewReader(f.Data)); err != nil {
					return updateSet{}, err
				}
			}
			set := settingsToUpdateSet(in.Settings)
			set.Domains = in.Domains
			return set, nil
		},
	})
	if err != nil {
		return nil, o.mcpError(err)
	}
	res := o.siteResult(site, auth, standNone) // the creator: the owner, or nobody
	res.EditPassword = editPassword
	res.Warnings = append(warnings, res.Warnings...)
	return res, nil
}

func (o mcpOps) ListSites(_ context.Context, auth mcp.Auth) ([]mcp.SiteSummary, error) {
	if auth.AccountID == "" {
		if !auth.AccountsEnabled {
			return nil, errors.New("this Sitebin instance has no accounts, so there is no list of sites to show — keep the edit_id and edit_password create_site returned")
		}
		return nil, errors.New("list_sites needs an account API token: create one at " + o.a.apiAccountHint() + " and send it as an Authorization: Bearer header")
	}
	p, ok := ext.Get()
	if !ok {
		return nil, errors.New("accounts are not available on this instance")
	}
	ids, ok := p.AccountSiteIDs(auth.AccountID)
	if !ok {
		return nil, errors.New("could not read this account's sites")
	}
	out := make([]mcp.SiteSummary, 0, len(ids))
	listed := make(map[string]bool, len(ids))
	for _, id := range ids {
		site, err := o.a.st.ByViewID(id)
		if err != nil {
			// The account's ownership record can outlive the site — the edit
			// page's delete and the cleanup sweep both go straight to the
			// store. A stale id is a row to skip, not a failed listing.
			continue
		}
		listed[site.ViewID] = true
		out = append(out, o.siteSummary(site, append([]string(nil), site.Meta.Tags...), ""))
	}
	// Then the sites shared with the account, in the extension's order:
	// each only where the account's standing on it really is admin
	// (accountStanding, from meta.json and both plans), so a share that
	// ended, a stale index entry or a site the account owns is never shown
	// as shared; a plan that could not be asked leaves its row out. Each
	// plan is asked once per listing (the caller's, each owner's). An
	// admin's row carries the admin's own tags.
	if sa, ok := sharingProvider(); ok {
		plans := planCache{}
		for _, id := range sa.SharedSiteIDs(auth.AccountID) {
			if listed[id] {
				continue
			}
			site, err := o.a.st.ByViewID(id)
			if err != nil {
				continue
			}
			if st, _ := o.a.standingWith(site, auth.AccountID, plans); st != standAdmin {
				continue
			}
			listed[site.ViewID] = true
			out = append(out, o.siteSummary(site, sa.AdminTags(auth.AccountID, site.ViewID), roleAdmin))
		}
	}
	return out, nil
}

// siteSummary is one list_sites row, with the tags the caller sees and its
// role ("" on the caller's own site).
func (o mcpOps) siteSummary(site *store.Site, tags []string, role string) mcp.SiteSummary {
	u, _ := o.a.st.SiteUsage(site)
	return mcp.SiteSummary{
		ID:        site.Meta.ID,
		EditID:    site.Meta.EditID,
		ViewURL:   o.a.cfg.ViewURL(site.Meta.ID),
		Name:      site.Meta.Name,
		Tags:      tags,
		Mode:      site.Meta.Mode,
		Bytes:     u.Bytes(),
		FileCount: u.Files,
		Domains:   site.Meta.CustomDomains,
		CreatedAt: site.Meta.CreatedAt,
		ExpiresAt: site.Meta.ExpiresAt,
		Origin:    site.Meta.Origin,
		Locked:    mcpLock(site.Meta.Locked),
		Closed:    closedToVisitors(site),
		Role:      role,
	}
}

func (o mcpOps) GetSite(_ context.Context, auth mcp.Auth, ref mcp.SiteRef) (*mcp.SiteResult, error) {
	site, st, err := o.openSiteEvenLocked(auth, ref)
	if err != nil {
		return nil, err
	}
	return o.siteResult(site, auth, st), nil
}

func (o mcpOps) UpdateSite(_ context.Context, auth mcp.Auth, ref mcp.SiteRef, s mcp.Settings) (*mcp.SiteResult, error) {
	site, st, err := o.openSiteAs(auth, ref)
	if err != nil {
		return nil, err
	}
	set := settingsToUpdateSet(s)
	// The API's own path: an admin is refused expires_at before anything is
	// written, and an admin's tags are the admin's own.
	changed, err := o.a.applySettingsAs(site, set, mcpActor(auth, site, st))
	if err != nil {
		return nil, o.mcpError(err)
	}
	if !changed {
		// Only the admin's own labels changed: nothing of the site to lay
		// out, or to record.
		return o.siteResult(site, auth, st), nil
	}
	o.a.recordMCP(auth, site, st, provenance.ActionSettings, 0, settingsDetail(set))
	if err := o.a.syncViewerLayout(site); err != nil {
		return nil, o.mcpError(err)
	}
	return o.siteResult(site, auth, st), nil
}

func (o mcpOps) ListFiles(_ context.Context, auth mcp.Auth, ref mcp.SiteRef) ([]mcp.FileInfo, error) {
	site, st, err := o.openSiteAs(auth, ref)
	if err != nil {
		return nil, err
	}
	return o.siteResult(site, auth, st).Files, nil
}

// ReadFile returns text as text and anything else as base64. The choice is
// made from the bytes, not the extension: a .txt holding a JPEG is still a
// JPEG, and handing invalid UTF-8 to a model as "text" corrupts it silently.
func (o mcpOps) ReadFile(_ context.Context, auth mcp.Auth, ref mcp.SiteRef, path string) (mcp.File, error) {
	site, _, err := o.openSiteAs(auth, ref)
	if err != nil {
		return mcp.File{}, err
	}
	b, err := o.a.st.ReadContentFile(site, path)
	if err != nil {
		return mcp.File{}, o.mcpError(err)
	}
	if len(b) > mcp.MaxContentBytes {
		return mcp.File{}, fmt.Errorf("%s is larger than %d MiB — use download_site, or fetch it over HTTP from the site's URL", path, mcp.MaxContentBytes>>20)
	}
	f := mcp.File{Path: path}
	if utf8.Valid(b) && !bytes.ContainsRune(b, 0) {
		f.Text = string(b)
	} else {
		f.Base64 = base64.StdEncoding.EncodeToString(b)
	}
	return f, nil
}

func (o mcpOps) WriteFiles(_ context.Context, auth mcp.Auth, ref mcp.SiteRef, files []mcp.DecodedFile, replace bool) (*mcp.SiteResult, error) {
	site, st, err := o.openSiteAs(auth, ref)
	if err != nil {
		return nil, err
	}
	if replace {
		// Staged, like the API's replace: the old files go only once every
		// new one is written and within the site's caps.
		rep, err := o.a.st.BeginReplace(site)
		if err != nil {
			return nil, o.mcpError(err)
		}
		defer rep.Abort()
		for _, f := range files {
			if err := rep.SaveFile(f.Path, bytes.NewReader(f.Data)); err != nil {
				return nil, o.mcpError(err)
			}
		}
		if err := rep.Commit(); err != nil {
			if errors.Is(err, store.ErrHeld) {
				// committed, as evidence: the trail names it
				o.a.recordMCP(auth, site, st, provenance.ActionReplace, len(files), mcpPaths(files)+", held for review")
			}
			return nil, o.mcpError(err)
		}
	} else {
		for i, f := range files {
			if err := o.a.st.SaveFile(site, f.Path, bytes.NewReader(f.Data)); err != nil {
				// The files before this one are in — and this one too, when
				// it held the site: record what happened.
				done, detail := i, ""
				if errors.Is(err, store.ErrHeld) {
					done, detail = i+1, ", held for review"
				}
				if done > 0 {
					o.a.recordMCP(auth, site, st, provenance.ActionUpload, done, mcpPaths(files[:done])+detail)
				}
				return nil, o.mcpError(err)
			}
		}
	}
	action := provenance.ActionUpload
	if replace {
		action = provenance.ActionReplace
	}
	o.a.recordMCP(auth, site, st, action, len(files), mcpPaths(files))
	if err := o.a.syncViewerLayout(site); err != nil {
		return nil, o.mcpError(err)
	}
	return o.siteResult(site, auth, st), nil
}

func (o mcpOps) DeleteFile(_ context.Context, auth mcp.Auth, ref mcp.SiteRef, path string) (*mcp.SiteResult, error) {
	site, st, err := o.openSiteAs(auth, ref)
	if err != nil {
		return nil, err
	}
	if err := o.a.st.DeleteFile(site, path); err != nil {
		return nil, o.mcpError(err)
	}
	o.a.recordMCP(auth, site, st, provenance.ActionDeleteFile, 0, path)
	if err := o.a.syncViewerLayout(site); err != nil {
		return nil, o.mcpError(err)
	}
	return o.siteResult(site, auth, st), nil
}

func (o mcpOps) DeleteSite(_ context.Context, auth mcp.Auth, ref mcp.SiteRef) error {
	site, st, err := o.openSiteEvenLocked(auth, ref)
	if err != nil {
		return err
	}
	if site.Meta.Held() {
		return lockedRefusal(site.Meta.Locked)
	}
	if err := ownerOnly(st.role()); err != nil {
		return o.mcpError(err)
	}
	o.a.stopContainersBeforeDelete(site)
	err = o.a.st.Delete(site)
	remains := errors.Is(err, store.ErrRemains)
	if err != nil && !remains {
		return o.mcpError(err)
	}
	o.a.verifyCache.Drop(site.EditID + ":")
	o.a.uploads.revokeSite(site.ViewID)
	if remains {
		o.a.recordMCP(auth, site, st, provenance.ActionSiteDelete, 0, detailRemains)
		return o.mcpError(err)
	}
	o.a.recordMCP(auth, site, st, provenance.ActionSiteDelete, 0, "")
	o.a.log.Info("site deleted", "id", site.ViewID, "via", "mcp")
	return nil
}

func (o mcpOps) AddDomain(ctx context.Context, auth mcp.Auth, ref mcp.SiteRef, domain, target string) (*mcp.SiteResult, error) {
	site, st, err := o.openSiteAs(auth, ref)
	if err != nil {
		return nil, err
	}
	pending, err := o.a.claimDomain(ctx, site, domain, target, st.role())
	if err != nil {
		return nil, o.mcpError(err)
	}
	detail := strings.ToLower(strings.TrimSpace(domain))
	if t := site.Meta.DomainTargets[strings.TrimSuffix(detail, ".")]; t != "" {
		detail += " → " + t
	}
	if pending != "" {
		detail += " (pending)"
	}
	o.a.recordMCP(auth, site, st, provenance.ActionDomainAdd, 0, detail)
	res := o.domainResult(site, auth, st, domain)
	// A site under a path that is not built for it: in warnings too. It
	// quotes the site's start page, so it is not one of the call's own.
	if w := o.a.st.BasePathWarning(site, res.Own.Domain); w != "" {
		res.Warnings = append(res.Warnings, w)
	}
	if pending != "" {
		// In warnings, an existing field: a client that cached the output
		// schema rejects a result carrying a field it has not seen.
		res.Own.Warnings = []string{fmt.Sprintf("%s is not verified yet: %s. "+
			"Create the record listed under pending_domains, then call add_domain again; "+
			"the instance also checks by itself every %d minutes.",
			strings.ToLower(strings.TrimSuffix(strings.TrimSpace(domain), ".")), pending, o.a.recheckMinutes())}
		res.Warnings = append(res.Warnings, res.Own.Warnings...)
	}
	return res, nil
}

// domainResult is siteResult for a call that acted on one custom domain, as
// the caller wrote it: the result names the address the site holds it under.
func (o mcpOps) domainResult(site *store.Site, auth mcp.Auth, st standing, domain string) *mcp.SiteResult {
	res := o.siteResult(site, auth, st)
	res.Own.Domain, _ = store.NormalizeAddress(domain)
	return res
}

func (o mcpOps) RemoveDomain(_ context.Context, auth mcp.Auth, ref mcp.SiteRef, domain string) (*mcp.SiteResult, error) {
	site, st, err := o.openSiteAs(auth, ref)
	if err != nil {
		return nil, err
	}
	if err := o.a.st.RemoveDomain(site, domain); err != nil {
		return nil, o.mcpError(err)
	}
	o.a.recordMCP(auth, site, st, provenance.ActionDomainRemove, 0, domain)
	return o.siteResult(site, auth, st), nil
}

// SetDomainRedirect goes through changeDomainRedirect, the API's own path.
func (o mcpOps) SetDomainRedirect(_ context.Context, auth mcp.Auth, ref mcp.SiteRef, domain, to string, code int) (*mcp.SiteResult, error) {
	site, st, err := o.openSiteAs(auth, ref)
	if err != nil {
		return nil, err
	}
	if err := o.a.changeDomainRedirect(site, domain, to, code); err != nil {
		return nil, o.mcpError(err)
	}
	d := strings.ToLower(strings.TrimSpace(domain))
	o.a.recordMCP(auth, site, st, provenance.ActionDomainRedirect, 0, addressDetail(d, "", to, site.Meta.DomainRedirects[d].Code))
	return o.domainResult(site, auth, st, domain), nil
}

// SetDomainTarget goes through changeDomainTarget, the API's own path.
func (o mcpOps) SetDomainTarget(_ context.Context, auth mcp.Auth, ref mcp.SiteRef, domain, target string) (*mcp.SiteResult, error) {
	site, st, err := o.openSiteAs(auth, ref)
	if err != nil {
		return nil, err
	}
	if err := o.a.changeDomainTarget(site, domain, target); err != nil {
		return nil, o.mcpError(err)
	}
	o.a.recordMCP(auth, site, st, provenance.ActionDomainTarget, 0, strings.ToLower(strings.TrimSpace(domain))+" → "+strings.TrimSpace(target))
	return o.domainResult(site, auth, st, domain), nil
}

// SetViewAddress goes through changeViewAddress, the API's own path.
func (o mcpOps) SetViewAddress(_ context.Context, auth mcp.Auth, ref mcp.SiteRef, endpoint, mode, to string, code int) (*mcp.SiteResult, error) {
	site, st, err := o.openSiteAs(auth, ref)
	if err != nil {
		return nil, err
	}
	if err := o.a.changeViewAddress(site, endpoint, mode, to, code); err != nil {
		return nil, o.mcpError(err)
	}
	from, stored := viewAddressStored(site.Meta, endpoint)
	o.a.recordMCP(auth, site, st, provenance.ActionViewAddress, 0, addressDetail(from, mode, stored.To, stored.Code))
	return o.siteResult(site, auth, st), nil
}

func (o mcpOps) DownloadSite(_ context.Context, auth mcp.Auth, ref mcp.SiteRef) ([]byte, error) {
	site, _, err := o.openSiteAs(auth, ref)
	if err != nil {
		return nil, err
	}
	// Buffered rather than streamed: the result is one JSON-RPC message, so it
	// has to be complete before it can be sent. The cap is what keeps that
	// buffer bounded.
	// The download is of the site's files, so it is bounded by file bytes
	// (Store.Usage), not by files + repository.
	if b, _, _ := o.a.st.Usage(site); b > mcp.MaxContentBytes {
		return nil, fmt.Errorf("this site holds more than %d MiB — download it over HTTP from its edit URL instead", mcp.MaxContentBytes>>20)
	}
	var buf bytes.Buffer
	if err := o.a.st.ZipContent(site, &buf); err != nil {
		return nil, o.mcpError(err)
	}
	return buf.Bytes(), nil
}

// OpenUpload issues an upload token for a site the caller may write to. The
// authority check is openSiteAs — the one write_files uses — so whoever may
// write files through MCP may open an upload, and nobody else.
func (o mcpOps) OpenUpload(_ context.Context, auth mcp.Auth, ref mcp.SiteRef) (*mcp.UploadResult, error) {
	site, st, err := o.openSiteAs(auth, ref)
	if err != nil {
		return nil, err
	}
	// The token carries the connection's account only when that account
	// opened the site as its owner or an admin: an upload through it is then
	// that account's, in that role, and otherwise it is the edit password's,
	// bound to the hash that password was checked against.
	issuer, role := "", ""
	if act := mcpActor(auth, site, st); act.auth != provenance.AuthPassword {
		issuer, role = act.account, act.role
	}
	// It carries the connection's limits too: opened by one that may not read
	// the site, it uploads and reads nothing back.
	secret, expires, err := o.a.uploads.issueAs(site.ViewID, site.EditID, issuer, role, site.Meta.EditPasswordHash, !auth.CanRead())
	if err != nil {
		return nil, err // errTooManyUploads says what to do
	}
	o.a.recordMCP(auth, site, st, provenance.ActionOpenUpload, 0, "")
	o.a.log.Info("upload token issued", "id", site.ViewID, "token", secret[:10])

	res := &mcp.UploadResult{
		EditID:             site.EditID,
		ViewURL:            o.a.cfg.ViewURL(site.Meta.ID),
		Token:              secret,
		UploadURL:          o.a.cfg.FilesURL(site.EditID),
		IdleTimeoutSeconds: int(uploadTokenIdle / time.Second),
		ExpiresAt:          expires,
	}
	h := "-H 'Authorization: Bearer " + secret + "'"
	// A container site's volumes are root folders of its files (db:/var/lib/mysql
	// is files/db), and a replace clears every one of them, so its first
	// suggestion is never the command that would wipe its database. Nor is it
	// for a connection that may not read, which cannot know: leaving it out
	// only for a container site would say what the site is.
	if auth.CanRead() && site.Meta.Mode != store.ModeContainer {
		res.Examples = append(res.Examples, "curl "+h+" -F 'zip=@dist.zip' '"+res.UploadURL+"?replace=true'")
	}
	res.Examples = append(res.Examples, "curl "+h+" -F 'files=@video.mp4;filename=media/video.mp4' '"+res.UploadURL+"'")
	// Several files that must go live together — a release's installer and
	// the feed naming it — land all at once, in this order, or not at all.
	res.Examples = append(res.Examples, "curl "+h+" -F 'files=@app-1.0.exe;filename=stable/app-1.0.exe' -F 'files=@latest.yml;filename=stable/latest.yml' '"+res.UploadURL+"?atomic=true'")
	// With WebDAV off instance-wide the route is a 404, so it is not offered.
	if o.a.cfg.WebDAVAllowed {
		res.WebDAVURL = o.a.cfg.DAVURL(site.EditID)
		res.Examples = append(res.Examples, "curl "+h+" -T big.bin '"+res.WebDAVURL+"big.bin'")
	}
	return res, nil
}

// ---- forms: the same helpers as the JSON API ----

func toFormInput(in mcp.FormInput) formInput {
	return formInput{Name: in.Name, Recipient: in.Recipient, Captcha: in.Captcha, Files: in.Files, Redirect: in.Redirect, WebhookURL: in.WebhookURL}
}

func toFormsResult(v formsJSON) *mcp.FormsResult {
	out := &mcp.FormsResult{Enabled: v.Enabled, Limit: v.Limit, Used: v.Used, Forms: make([]mcp.FormResult, 0, len(v.Forms)), Warnings: v.Warnings}
	// A listing never warns: what is there is about this call's own mail and
	// its own webhook's code.
	out.Own = mcp.Own{Warnings: v.Warnings, Form: v.added}
	for _, f := range v.Forms {
		out.Forms = append(out.Forms, mcp.FormResult{
			Key: f.Key, Name: f.Name, Recipient: f.Recipient, Captcha: f.Captcha, Files: f.Files,
			Redirect: f.Redirect, Status: f.Status, CreatedAt: f.CreatedAt,
			ConfirmedAt: f.ConfirmedAt, StoppedAt: f.StoppedAt, Snippet: f.Snippet,
			Webhook: toFormWebhookResult(f.Webhook),
		})
	}
	return out
}

func toFormWebhookResult(w *webhookJSON) *mcp.FormWebhookResult {
	if w == nil {
		return nil
	}
	out := &mcp.FormWebhookResult{URL: w.URL, Status: w.Status, StoppedBy: w.StoppedBy, CreatedAt: w.CreatedAt,
		VerifiedAt: w.VerifiedAt, StoppedAt: w.StoppedAt, OldSecretUntil: w.OldSecretUntil, Secret: w.Secret}
	if d := w.Delivery; d != nil {
		out.Delivery = &mcp.DeliveryResult{LastSuccessAt: d.LastSuccessAt, LastFailureAt: d.LastFailureAt, LastError: d.LastError, FailedInARow: d.FailedInARow}
	}
	return out
}

func (o mcpOps) ListForms(_ context.Context, auth mcp.Auth, ref mcp.SiteRef) (*mcp.FormsResult, error) {
	site, _, err := o.openSiteAs(auth, ref)
	if err != nil {
		return nil, err
	}
	return toFormsResult(o.a.listFormsFor(site)), nil
}

// mcpFormCaller is the MCP caller of a form write: its client IP, and its
// account when openSiteAs let it in as the site's owner. An admin and the
// edit password never vouch for a recipient (knownRecipient).
func mcpFormCaller(auth mcp.Auth, st standing) formCaller {
	c := formCaller{ip: auth.ClientIP, writeOnly: !auth.CanRead()}
	if st == standOwner {
		c.owner = auth.AccountID
	}
	return c
}

func (o mcpOps) AddForm(ctx context.Context, auth mcp.Auth, ref mcp.SiteRef, in mcp.FormInput) (*mcp.FormsResult, error) {
	site, st, err := o.openSiteAs(auth, ref)
	if err != nil {
		return nil, err
	}
	v, err := o.a.addForm(ctx, site, toFormInput(in), mcpFormCaller(auth, st))
	if err != nil {
		return nil, o.mcpError(err)
	}
	name := ""
	if in.Name != nil {
		name = *in.Name
	}
	o.a.recordMCP(auth, site, st, provenance.ActionFormAdd, 0, name)
	if v.webhookDid != "" {
		o.a.recordMCP(auth, site, st, provenance.ActionFormWebhook, 0, v.webhookDid)
	}
	return toFormsResult(v), nil
}

func (o mcpOps) UpdateForm(ctx context.Context, auth mcp.Auth, ref mcp.SiteRef, key string, in mcp.FormInput) (*mcp.FormsResult, error) {
	site, st, err := o.openSiteAs(auth, ref)
	if err != nil {
		return nil, err
	}
	change := toFormInput(in)
	v, err := o.a.updateForm(ctx, site, key, change, mcpFormCaller(auth, st))
	if err != nil {
		return nil, o.mcpError(err)
	}
	if v.webhookDid == "" || !webhookOnly(change) {
		o.a.recordMCP(auth, site, st, provenance.ActionFormUpdate, 0, key)
	}
	if v.webhookDid != "" {
		o.a.recordMCP(auth, site, st, provenance.ActionFormWebhook, 0, v.webhookDid)
	}
	return toFormsResult(v), nil
}

func (o mcpOps) RemoveForm(_ context.Context, auth mcp.Auth, ref mcp.SiteRef, key string) (*mcp.FormsResult, error) {
	site, st, err := o.openSiteAs(auth, ref)
	if err != nil {
		return nil, err
	}
	v, err := o.a.deleteForm(site, key)
	if err != nil {
		return nil, o.mcpError(err)
	}
	o.a.recordMCP(auth, site, st, provenance.ActionFormRemove, 0, key)
	return toFormsResult(v), nil
}

func (o mcpOps) ResendFormConfirmation(ctx context.Context, auth mcp.Auth, ref mcp.SiteRef, key string) (*mcp.FormsResult, error) {
	site, st, err := o.openSiteAs(auth, ref)
	if err != nil {
		return nil, err
	}
	v, err := o.a.resendConfirmation(ctx, site, key, mcpFormCaller(auth, st))
	if err != nil {
		return nil, o.mcpError(err)
	}
	o.a.recordMCP(auth, site, st, provenance.ActionFormResend, 0, key)
	return toFormsResult(v), nil
}

func (o mcpOps) ManageFormWebhook(ctx context.Context, auth mcp.Auth, ref mcp.SiteRef, key, action, code string) (*mcp.FormsResult, error) {
	site, st, err := o.openSiteAs(auth, ref)
	if err != nil {
		return nil, err
	}
	var v formsJSON
	var test *mcp.WebhookTestResult
	var did string
	switch action {
	case mcp.WebhookSendCode:
		did = webhookActionCode
		v, err = o.a.sendWebhookCode(ctx, site, key, mcpFormCaller(auth, st))
	case mcp.WebhookVerify:
		did = webhookActionVerify
		v, err = o.a.verifyWebhook(site, key, code)
	case mcp.WebhookNewSecret:
		did = webhookActionSecret
		v, err = o.a.rotateWebhookSecret(site, key)
	case mcp.WebhookTest:
		did = webhookActionTest
		var t webhookTestJSON
		if t, err = o.a.testWebhook(ctx, site, key); err == nil {
			test = &mcp.WebhookTestResult{Delivered: t.Delivered, HTTPStatus: t.HTTPStatus, Error: t.Error}
			v = o.a.formsListing(site)
		}
	default:
		return nil, errors.New("action must be send_code, verify, new_secret or test")
	}
	if err != nil {
		return nil, o.mcpError(err)
	}
	o.a.recordMCP(auth, site, st, provenance.ActionFormWebhook, 0, webhookDetail(key, did))
	out := toFormsResult(v)
	out.WebhookTest = test
	return out, nil
}

// mcpPaths names the first few files a write_files call carried.
func mcpPaths(files []mcp.DecodedFile) string {
	paths := make([]string, 0, maxNotedPaths+1)
	for i, f := range files {
		if i > maxNotedPaths {
			break
		}
		paths = append(paths, f.Path)
	}
	return filesDetail(paths)
}

// mcpCacheRules is a site's cache rules as MCP shows them: nil for none, so
// the field stays out of every result that had none (cached output schemas).
func mcpCacheRules(rules []store.CacheRule) []mcp.CacheRule {
	if len(rules) == 0 {
		return nil
	}
	out := make([]mcp.CacheRule, 0, len(rules))
	for _, r := range cacheRulesOut(rules) {
		out = append(out, mcp.CacheRule{Pattern: r.Pattern, Cache: r.Cache})
	}
	return out
}
