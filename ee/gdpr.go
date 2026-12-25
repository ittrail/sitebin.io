//go:build ee

package ee

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/ittrail/sitebin.io/ee/account"
	"github.com/ittrail/sitebin.io/ee/session"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/provenance"
	"github.com/ittrail/sitebin.io/internal/store"
)

// The stack's GDPR orchestration.
//
// A data subject asks the STACK — in the account console, or an operator does
// it for them in the stack's user directory — and the stack calls every app
// the person belongs to: export first (Art. 20), and for a deletion (Art. 17)
// the app BEFORE the identity, so that a name and an email never outlive the
// only thing that made the app's data findable. These two endpoints are
// Sitebin's side of that; with the suspension order (suspend.go), signed the
// same way, they are the only calls the stack ever makes INTO a Sitebin
// instance.
//
// Three rules:
//
//   - **The signature is the whole authentication.** The stack signs
//     `<X-Timestamp>.<body>` with the secret the instance declared, and
//     nothing else — no session, no admin key, no API token — is ever
//     accepted here. A request that fails verification is refused before its
//     body is even parsed.
//   - **A verified deletion IS the instruction.** The rule that nothing acts
//     destructively on an unknown error still holds: a site that
//     cannot be deleted stops the whole order with a 5xx, and the stack then
//     leaves the identity in place so the operator can retry. What it does
//     not do is second-guess the order itself.
//   - **Deletion is idempotent, and an unknown user is 200.** The stack
//     treats every non-2xx — 404 included — as "the app still holds the data"
//     and aborts, so an endpoint that answered 404 for a user it has already
//     erased could never let a deletion complete.
//
// The account is looked up by the stack's user id, which is the OIDC subject:
// the stack knows nothing about local accounts and never orders anything for
// them.

const (
	gdprDeletePath = "/account/gdpr/delete"
	gdprExportPath = "/account/gdpr/export"

	// gdprMaxSkew is the freshness window, in EITHER direction. The stack's
	// guide rejects requests older than five minutes; a timestamp from the
	// future is refused too, because a signed request minted for later is a
	// replay waiting to happen and no honest clock is that far ahead.
	gdprMaxSkew = 5 * time.Minute
	gdprMaxBody = 1 << 20
)

// gdprRoutes mounts the endpoints the stack calls — the two GDPR orders and
// the suspension — and only when there is a secret to verify a caller with: a
// route the stack could call but nothing could check would be an
// unauthenticated deletion endpoint.
func (p *provider) gdprRoutes(routes map[string]http.Handler) {
	if p.cfg.GDPRSecret == "" {
		return
	}
	routes["POST "+gdprDeletePath] = http.HandlerFunc(p.handleGDPRDelete)
	routes["POST "+gdprExportPath] = http.HandlerFunc(p.handleGDPRExport)
	routes["POST "+gdprSuspendPath] = http.HandlerFunc(p.handleSuspend)
}

// gdprSignature is what X-Signature must carry for body at timestamp:
// `sha256=` + hex(HMAC-SHA256(secret, "<timestamp>.<body>")). The timestamp is
// INSIDE the MAC, which is what stops a captured request being replayed with a
// fresh one; signing the body alone is the documented way to get every request
// refused.
func gdprSignature(secret, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp))
	mac.Write([]byte("."))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// gdprOrder is the body of both calls.
type gdprOrder struct {
	UserID string `json:"userId"`
	Email  string `json:"email"`
}

// verifyGDPROrder authenticates a request from the stack and decodes its
// order. It writes the refusal itself and reports ok=false; the caller then
// simply returns.
func (p *provider) verifyGDPROrder(w http.ResponseWriter, r *http.Request, now time.Time) (gdprOrder, bool) {
	body, ok := p.verifyGDPRRequest(w, r, now)
	if !ok {
		return gdprOrder{}, false
	}
	var order gdprOrder
	if err := json.Unmarshal(body, &order); err != nil || order.UserID == "" {
		// Verified, so it IS the stack — and the stack sent something this
		// instance cannot act on. That is a 400 and worth the detail.
		http.Error(w, "the order must carry a userId", http.StatusBadRequest)
		return gdprOrder{}, false
	}
	return order, true
}

// verifyGDPRRequest authenticates a request from the stack and returns its
// body, which nothing reads before the signature over it checks out. It
// writes the refusal itself and reports ok=false. Every refusal to
// authenticate is the same 401 to the caller — the reason goes to the log,
// where the operator is — so a probe learns nothing about which check it
// failed. Every call the stack makes into Sitebin comes through here.
func (p *provider) verifyGDPRRequest(w http.ResponseWriter, r *http.Request, now time.Time) ([]byte, bool) {
	body, err := io.ReadAll(io.LimitReader(r.Body, gdprMaxBody+1))
	if err != nil {
		http.Error(w, "could not read the request", http.StatusBadRequest)
		return nil, false
	}
	if len(body) > gdprMaxBody {
		http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
		return nil, false
	}

	refuse := func(reason string) ([]byte, bool) {
		slog.Warn("gdpr: refused an unverified order", "path", r.URL.Path, "reason", reason)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid signature"})
		return nil, false
	}

	ts := r.Header.Get("X-Timestamp")
	unix, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || unix <= 0 {
		return refuse("missing or malformed X-Timestamp")
	}
	skew := now.Sub(time.Unix(unix, 0))
	if skew > gdprMaxSkew {
		return refuse("stale timestamp")
	}
	if -skew > gdprMaxSkew {
		return refuse("timestamp from the future")
	}
	// hmac.Equal is constant-time. The header is compared against the whole
	// expected string, prefix included, so a bare digest or a different
	// algorithm label is simply not equal.
	if !hmac.Equal([]byte(r.Header.Get("X-Signature")), []byte(gdprSignature(p.cfg.GDPRSecret, ts, body))) {
		return refuse("signature mismatch")
	}
	return body, true
}

// gdprAccount is the account record as exported: everything stored on it
// except the password hash, which is not the subject's data but a
// verifier of it, and useless to them.
type gdprAccount struct {
	ID            string           `json:"id"`
	Provider      account.Provider `json:"provider"`
	Email         string           `json:"email"`
	EmailVerified bool             `json:"email_verified"`
	OAuthSubject  string           `json:"oauth_subject,omitempty"`
	Tier          string           `json:"tier,omitempty"`
	QuotaOverride *int64           `json:"quota_override,omitempty"`
	Billing       *account.Billing `json:"billing,omitempty"`
	Plan          *account.Plan    `json:"plan,omitempty"`
	// A suspension is data held about the subject too.
	SuspendedAt     *time.Time `json:"suspended_at,omitempty"`
	SuspendedReason string     `json:"suspended_reason,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
}

type gdprSite struct {
	ID        string     `json:"id"`
	ViewURL   string     `json:"view_url"`
	Mode      string     `json:"mode"`
	Domains   []string   `json:"custom_domains,omitempty"`
	Tags      []string   `json:"tags,omitempty"`
	Origin    string     `json:"origin,omitempty"`
	Bytes     int64      `json:"bytes"`
	Files     int        `json:"files"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at"`
}

// gdprToken is the token's METADATA. The secret is never stored, only its
// hash, so there is nothing to export even if one wanted to.
type gdprToken struct {
	ID        string    `json:"id"`
	Name      string    `json:"name,omitempty"`
	Prefix    string    `json:"prefix"`
	CreatedAt time.Time `json:"created_at"`
}

// gdprSessions says what Sitebin holds about sign-ins, which is: nothing.
// Sessions are signed cookies the browser keeps; the instance stores no
// session list and can name no device. What it does hold is the revocation
// counter every cookie is checked against.
type gdprSessions struct {
	Stored       bool   `json:"stored"`
	Note         string `json:"note"`
	Lifetime     string `json:"lifetime"`
	TokenVersion int    `json:"token_version"`
}

// gdprProvenance is the provenance held about the subject: the account's
// own log (sign-up, sign-ins, tokens minted, its sites created and deleted),
// and from each site it owns the entries that were its own. An entry made on
// its site with the site's edit password is not exported: nothing says it was
// this person, and it may be somebody else's address.
type gdprProvenance struct {
	Account   []provenance.Entry   `json:"account"`
	Sites     []gdprSiteProvenance `json:"sites"`
	Retention string               `json:"retention"`
}

type gdprSiteProvenance struct {
	Site    string             `json:"site"`
	Entries []provenance.Entry `json:"entries"`
}

type gdprExport struct {
	Account    *gdprAccount         `json:"account"`
	Sites      []gdprSite           `json:"sites"`
	APITokens  []gdprToken          `json:"api_tokens"`
	Sessions   *gdprSessions        `json:"sessions"`
	Provenance *gdprProvenance      `json:"provenance,omitempty"`
	Tags       *account.TagRegistry `json:"tags,omitempty"`
	Ownership  *gdprOwnership       `json:"ownership,omitempty"`
}

// handleGDPRExport answers with everything this instance holds about the
// user: the account record, the metadata of every site it owns, the metadata
// of every API token, and what is (not) held about sessions. An unknown user
// gets an export of nothing rather than an error: the stack folds this into a
// combined document and a 4xx here would only mark that document incomplete.
func (p *provider) handleGDPRExport(w http.ResponseWriter, r *http.Request) {
	order, ok := p.verifyGDPROrder(w, r, time.Now())
	if !ok {
		return
	}
	out := gdprExport{Sites: []gdprSite{}, APITokens: []gdprToken{}}
	acc, err := p.accounts.ByOAuth(account.OIDCProv, order.UserID)
	switch {
	case errors.Is(err, account.ErrNotFound):
		slog.Info("gdpr: export ordered for a user with no account here", "subject", order.UserID)
	case err != nil:
		slog.Error("gdpr: could not load the account for an export", "subject", order.UserID, "err", err)
		http.Error(w, "could not read the account", http.StatusInternalServerError)
		return
	default:
		out.Account = &gdprAccount{
			ID: acc.ID, Provider: acc.Provider, Email: acc.Email, EmailVerified: acc.EmailVerified,
			OAuthSubject: acc.OAuthSubject, Tier: acc.Tier, QuotaOverride: acc.QuotaOverride,
			Billing: acc.Billing, Plan: acc.Plan, SuspendedAt: acc.SuspendedAt, SuspendedReason: acc.SuspendedReason,
			CreatedAt: acc.CreatedAt, UpdatedAt: acc.UpdatedAt,
		}
		infos, err := p.ownedSiteInfos(acc)
		if err != nil {
			slog.Error("gdpr: could not list the account's sites for an export", "account", acc.ID, "err", err)
			http.Error(w, "could not list the account's sites", http.StatusInternalServerError)
			return
		}
		ids := make([]string, 0, len(infos))
		for _, info := range infos {
			ids = append(ids, info.ViewID)
			out.Sites = append(out.Sites, gdprSite{
				ID: info.ViewID, ViewURL: info.ViewURL, Mode: info.Mode, Domains: info.Domains,
				Tags: info.Tags, Origin: info.Origin, Bytes: info.Bytes + info.GitBytes, Files: info.Files,
				CreatedAt: info.CreatedAt, ExpiresAt: info.ExpiresAt,
			})
		}
		toks, err := p.accounts.ListTokens(acc)
		if err != nil {
			slog.Error("gdpr: could not list the account's tokens for an export", "account", acc.ID, "err", err)
			http.Error(w, "could not list the account's tokens", http.StatusInternalServerError)
			return
		}
		for _, t := range toks {
			out.APITokens = append(out.APITokens, gdprToken{ID: t.ID, Name: t.Name, Prefix: t.Prefix, CreatedAt: t.CreatedAt})
		}
		out.Provenance = p.gdprProvenance(acc, ids)
		out.Ownership = p.gdprOwnership(acc, ids)
		if reg, err := p.accounts.Tags(acc.ID); err != nil {
			slog.Error("gdpr: could not read the account's tag registry for an export", "account", acc.ID, "err", err)
		} else {
			out.Tags = &reg
		}
		out.Sessions = &gdprSessions{
			Stored:       false,
			Note:         "sessions are signed cookies held by the browser; the instance stores no session list and can name no device",
			Lifetime:     session.DefaultTTL.String(),
			TokenVersion: acc.TokenVersion,
		}
		slog.Info("gdpr: exported an account", "account", acc.ID, "sites", len(out.Sites), "tokens", len(out.APITokens))
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(out)
}

// erasedFor is how long an erased person's access tokens create no account.
// It only has to outlast the tokens issued before the erasure (minutes). The
// person's own sign-in in the browser is not held to it.
const erasedFor = 24 * time.Hour

var errErased = errors.New("the stack had this person's data erased a short while ago")

// erasures remembers whose erasure the stack ordered, by the hash of the
// subject and in memory only: a record on disk would keep what the order asks
// to remove. Whoever creates an account from a token holds mu across the
// question and the creation, so an order never misses one in between.
type erasures struct {
	mu      sync.Mutex
	at      map[[sha256.Size]byte]time.Time
	onErase func(subject string) // drops what else is remembered; may be nil
}

func (e *erasures) add(subject string, now time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.at == nil {
		e.at = map[[sha256.Size]byte]time.Time{}
	}
	for k, t := range e.at {
		if now.Sub(t) >= erasedFor {
			delete(e.at, k)
		}
	}
	e.at[sha256.Sum256([]byte(subject))] = now
	if e.onErase != nil {
		e.onErase(subject)
	}
}

// holds is asked with mu held.
func (e *erasures) holds(subject string, now time.Time) bool {
	t, ok := e.at[sha256.Sum256([]byte(subject))]
	return ok && now.Sub(t) < erasedFor
}

// handleGDPRDelete erases the account, its sites, its ownership markers, its
// API tokens and — by removing the record every cookie is validated against —
// its sessions. It is idempotent: a user with no account here is already in
// the desired end state and gets a 200 saying so.
//
// A site that cannot be deleted fails the whole order with a 500 and leaves
// the account in place, so the stack keeps the identity and the operator can
// retry. Sites deleted before the failure stay deleted; a retry finds them
// gone (ErrSiteGone), drops their markers and carries on.
func (p *provider) handleGDPRDelete(w http.ResponseWriter, r *http.Request) {
	order, ok := p.verifyGDPROrder(w, r, time.Now())
	if !ok {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	p.erased.add(order.UserID, time.Now())
	acc, err := p.accounts.ByOAuth(account.OIDCProv, order.UserID)
	switch {
	case errors.Is(err, account.ErrNotFound):
		slog.Info("gdpr: deletion ordered for a user with no account here; nothing to do", "subject", order.UserID)
		json.NewEncoder(w).Encode(map[string]any{
			"status": "deleted", "found": false, "deletedResources": []string{},
		})
		return
	case err != nil:
		slog.Error("gdpr: could not load the account for a deletion", "subject", order.UserID, "err", err)
		http.Error(w, `{"error":"could not read the account"}`, http.StatusInternalServerError)
		return
	}

	// A site the operator holds locked is evidence, and erasing the account
	// would end the hold. The order is refused whole, before anything is
	// deleted, so the stack keeps the identity and the operator decides:
	// collect what the lock holds, delete the site in the register, retry.
	// GDPR Art. 17(3)(e) is the reason this is lawful; the lock is the
	// operator's statement that it applies.
	locked, err := p.lockedSites(acc)
	if err != nil {
		slog.Error("gdpr: could not check the account's sites for locks", "account", acc.ID, "err", err)
		http.Error(w, `{"error":"could not read the account's sites"}`, http.StatusInternalServerError)
		return
	}
	if len(locked) > 0 {
		slog.Warn("gdpr: deletion refused: the operator holds sites of this account locked; nothing was deleted",
			"account", acc.ID, "subject", order.UserID, "sites", locked)
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(map[string]any{
			"error":       "the operator of this instance holds sites of this account locked; delete them in the instance register, or retry once the lock retention has purged them",
			"lockedSites": locked,
		})
		return
	}

	// The account's shares on other people's sites and its offers and
	// invitations end before the account does. A failure stops the order
	// (5xx, the stack keeps the identity and retries): the account is never
	// erased while a share of it may still grant access.
	if err := p.beforeAccountDelete(acc, ext.ChangeBy{Account: acc.ID, Surface: provenance.SurfaceBackground}); err != nil {
		slog.Error("gdpr: could not end the account's shares and offers; the account is kept so the order can be retried",
			"account", acc.ID, "subject", order.UserID, "err", err)
		http.Error(w, `{"error":"could not end the account's shares and offers"}`, http.StatusInternalServerError)
		return
	}

	sites, err := p.deleteAccountAndSites(acc)
	if remain := new(sitesRemain); errors.As(err, &remain) && errors.Is(err, ext.ErrSiteRemains) {
		// Files of the account are still on this disk: the order is not done,
		// and saying so would let the stack forget whose they are. The sweep
		// goes on removing them; the stack's retry finds what is left then.
		// The log names the sites, and none of the files: it outlives the
		// erasure.
		slog.Error("gdpr: the account's sites are deleted, but some of their files could not be removed; the account is kept so the order can be retried",
			"account", acc.ID, "subject", order.UserID, "sites", remain.ids, "err", store.Kinds(err))
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]any{
			"error":          "the account's sites are deleted and served to nobody, but some of their files could not be removed yet; this instance's register says what is in the way, and it tries again by itself: retry the order later",
			"remainingSites": remain.ids,
		})
		return
	}
	if err != nil {
		slog.Error("gdpr: deletion failed; the account is kept so the stack keeps the identity and the order can be retried",
			"account", acc.ID, "subject", order.UserID, "err", err)
		http.Error(w, `{"error":"could not delete the account's sites"}`, http.StatusInternalServerError)
		return
	}
	p.releaseZones(acc.ID)
	slog.Info("gdpr: deleted an account on the stack's order", "account", acc.ID, "subject", order.UserID, "sites", sites)
	json.NewEncoder(w).Encode(map[string]any{
		"status": "deleted", "found": true,
		"deletedResources": []string{"account", "sites", "api_tokens", "sessions"},
		"sites":            sites,
	})
}

// gdprProvenance collects what the export carries about provenance. A log
// that cannot be read is logged and left out rather than failing the export:
// the rest of it is still owed.
func (p *provider) gdprProvenance(acc *account.Account, siteIDs []string) *gdprProvenance {
	out := &gdprProvenance{Account: []provenance.Entry{}, Sites: []gdprSiteProvenance{}, Retention: "90 days"}
	if es, err := p.accounts.Provenance(acc.ID); err != nil {
		slog.Error("gdpr: could not read the account's provenance for an export", "account", acc.ID, "err", err)
	} else if es != nil {
		out.Account = redactForeign(es, acc.ID)
	}
	sp, ok := p.host.Sites().(ext.SiteProvenance)
	if !ok {
		return out
	}
	for _, id := range p.touchedSites(acc, siteIDs) {
		es, err := sp.SiteProvenance(id)
		if err != nil {
			continue
		}
		var own []provenance.Entry
		for _, e := range es {
			if e.Account == acc.ID {
				own = append(own, withoutOtherAccounts(e, acc.ID))
			}
		}
		if len(own) > 0 {
			out.Sites = append(out.Sites, gdprSiteProvenance{Site: id, Entries: own})
		}
	}
	return out
}
