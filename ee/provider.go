//go:build ee

package ee

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/ittrail/sitebin.io/internal/snapshots"
	"time"

	"github.com/ittrail/sitebin.io/ee/account"
	"github.com/ittrail/sitebin.io/ee/authn"
	"github.com/ittrail/sitebin.io/ee/billing"
	"github.com/ittrail/sitebin.io/ee/cluster"
	"github.com/ittrail/sitebin.io/ee/containers"
	"github.com/ittrail/sitebin.io/ee/eeconfig"
	"github.com/ittrail/sitebin.io/ee/licensing"
	"github.com/ittrail/sitebin.io/ee/ownership"
	"github.com/ittrail/sitebin.io/ee/session"
	"github.com/ittrail/sitebin.io/ee/smtp"
	"github.com/ittrail/sitebin.io/internal/ext"
)

// provider is the enterprise ext.Provider: it gates site creation behind
// accounts/tiers and serves the account dashboard.
type provider struct {
	// snap is the snapshots agent's client (snapshotsClient), made once.
	snapOnce sync.Once
	snap     *snapshots.Client

	host     ext.Host
	cfg      eeconfig.Config
	accounts *account.Store
	// owner is the offers, invitations and share index. nil where Init was
	// not called (sitebin cleanup); every user of it checks.
	owner    *ownership.Store
	sessions *session.Manager
	local    *authn.Local
	oidc     *authn.OIDC
	mailer   *smtp.Mailer
	// mailWG counts the mails still being looked up or sent in the
	// background (ownership_mail.go), so a test can wait for them.
	mailWG sync.WaitGroup
	// acceptRuns holds the offers a run is moving now (claimAccept): one run
	// per offer in this process, the accept's or the background loop's.
	acceptRuns sync.Map
	// siteSlots holds one mutex per account id (holdSiteSlots).
	siteSlots sync.Map
	// erased remembers the erasures the stack ordered (gdpr.go).
	erased erasures
	// adminUnproven holds the accounts isAdmin already logged a refusal for.
	adminUnproven sync.Map
	// The background loop of ownership_loop.go. tickMu lets one tick run at a
	// time and guards lastReconcile and loopLogged; loopStop/loopDone are nil
	// until Init starts the loop.
	tickMu        sync.Mutex
	lastReconcile time.Time
	// lastPrune is when the ended records were last pruned without an error
	// (under tickMu); a failed prune leaves it, so the next tick retries.
	lastPrune    time.Time
	loopLogged   map[string]time.Time
	loopStop     chan struct{}
	loopDone     chan struct{}
	loopStopOnce sync.Once
	// billing is the ONE active backend, chosen by SITEBIN_BILLING. Keeping a
	// single field rather than one per provider is what stops a second
	// processor from quietly becoming reachable.
	billing billing.Backend
	// paygate is the same object as billing when PayGate is the backend, kept
	// separately because a few places need PayGate specifically.
	paygate  *billing.PayGate
	mcpOAuth *mcpOAuth
	// consent asks the stack whether a person accepted the required
	// documents; nil without a stack registration (mcpconsent.go).
	consent *stackConsent
	// limits throttles the local-auth routes. Site passwords have the core's
	// limiter; these are the account's.
	limits *authLimiters
	// events remembers which webhook deliveries were applied, so a replay is
	// recognised.
	events *seenEvents
	// license holds the instance's enterprise licence and its state. It is
	// consulted at exactly one place (AuthorizeCreate) and rendered in the
	// account UI; nothing on the serving path asks it.
	license *licensing.Manager
	// containers runs container sites; nil when SITEBIN_CONTAINERS is off,
	// and on a cluster follower. stopContainers ends its Run (a demotion).
	containers     *containers.Manager
	stopContainers context.CancelFunc
	// puller keeps the enabled projects' images on a cluster follower's
	// Docker Engine (startFollowerContainers); nil elsewhere.
	puller *containers.Puller
	// replicasDone is closed once a cluster follower's replica manager came to
	// its end (startFollowerContainers); nil where none runs.
	replicasDone <-chan struct{}
	// containerLimits is the runtime's book of default container limits,
	// which the console's Containers tab reads and changes; nil when
	// containers are off.
	containerLimits *containers.LimitBook
	// containerUsage is what a site's running containers use, for the same
	// tab; nil when containers are off.
	containerUsage func(viewID string) (ext.ContainerUsage, bool)
	// servicesOf is how many container services an account runs, for a limits
	// check that ENFORCES a cap: an error is an error, never zero. nil when
	// containers are off.
	servicesOf func(owner string) (int, error)
	secret     []byte
	// cluster is this node in its cluster; nil on a single instance.
	cluster *cluster.Node
	// clusterCtx is the context Boot ran in: the writer's container timer
	// runs until it ends.
	clusterCtx context.Context
	// clusterOptions tune the cluster node (tests only; Version is always
	// this build's).
	clusterOptions cluster.Options
	// handover are the switchover hooks the writer gave its node
	// (wireClusterWriter); nil anywhere else.
	handover *cluster.HandoverHooks
	// formerWriter, when set, answers in place of the node's FormerWriter
	// (tests only).
	formerWriter func() bool
}

func newProvider() *provider { return &provider{} }

// writer reports whether this process acts as the writer now: a single
// instance always, a cluster node while it is the writer of the current
// epoch and not handing over (cluster.Node.Writer). What only the writer
// does — renew the licence, register with the stack, run the ownership loop
// and the containers — asks it on every round.
func (p *provider) writer() bool { return p.cluster == nil || p.cluster.Writer() }

func (p *provider) Name() string    { return "sitebin-ee" }
func (p *provider) Version() string { return Version }

func (p *provider) Init(h ext.Host) error {
	p.host = h
	p.secret = h.Secret()

	cfg, err := eeconfig.Load(os.Getenv, os.ReadFile)
	if err != nil {
		return fmt.Errorf("enterprise config: %w", err)
	}
	p.cfg = cfg
	// The stack admin key is read; nothing else in this process needs it in
	// the environment, and a child process or a leaked env dump must not
	// find it there. (docker inspect still shows it: use the _FILE form.)
	os.Unsetenv("SITEBIN_STACK_ADMIN_KEY")
	// The MCP issuer is the core's setting; whether it matches the sign-in
	// issuer can only be asked here. Refusing to start is the kind answer: a
	// mismatch would otherwise show up as every OAuth token being refused.
	if err := cfg.CheckMCPOAuthIssuer(h.MCPOAuthIssuer()); err != nil {
		return fmt.Errorf("enterprise config: %w", err)
	}

	// A cluster follower changes nothing but what the writer's replication
	// brings: its stores are read-only and it starts nothing that writes,
	// asks the stack or runs containers. The writer does all of that.
	follower := p.Follower()

	// Licensing. It NEVER fails the start: an absent, malformed, unverifiable
	// or expired key is logged and surfaced in the account UI, and the only
	// thing any of it can do is stop NEW sites and drops being created — see
	// license.go. Circumventing the check is prohibited by ee/LICENSE.
	//
	// A follower has no licence manager at all: loading one writes the trial
	// marker and may write cluster/id, both the writer's. Its licence state
	// reads as unknown, which restricts nothing (licenseStatus).
	if !follower {
		p.initLicensing()
	}

	// Safety: serving user content on /v/<id> paths puts it on the SAME origin
	// as the account dashboard and API. Combined with accounts, a malicious
	// path-hosted page could ride a logged-in visitor's session (same-origin
	// fetch of the CSRF-protected dashboard). Refuse that combination.
	if cfg.Enabled() && h.PathViews() {
		return fmt.Errorf("SITEBIN_VIEW_ACCESS=path/both cannot be combined with accounts (SITEBIN_ACCOUNT_MODE=%s): serving user content on the main-domain origin alongside the account session is an account-takeover risk. Use subdomain view access with accounts, or run without accounts", cfg.Mode)
	}

	newAccounts, newOwnership, newEvents := account.New, ownership.New, newSeenEvents
	if follower {
		newAccounts, newOwnership, newEvents = account.NewFollower, ownership.NewFollower, newFollowerSeenEvents
	}
	store, err := newAccounts(h.DataDir())
	if err != nil {
		return fmt.Errorf("account store: %w", err)
	}
	p.accounts = store
	own, err := newOwnership(h.DataDir())
	if err != nil {
		return fmt.Errorf("ownership store: %w", err)
	}
	p.owner = own
	p.events = newEvents(h.DataDir())
	// The writer journals every change of its stores, from their first
	// write on: each observer is set right after the store is built.
	if p.clusterWriter() {
		store.OnChange(p.UnitChanged)
		own.OnChange(p.UnitChanged)
		p.events.OnChange(p.UnitChanged)
	}
	// The writer runs the projects, and a fresh one starts again what the
	// old writer stopped. A follower runs none: it removes its own
	// leftovers and pulls the projects' images ahead (containers.go).
	if !follower {
		if p.cluster != nil {
			p.cluster.NoteLostRuns(h.Sites()) // before the runtime reads a record
		}
		if err := p.initContainers(); err != nil {
			return fmt.Errorf("containers: %w", err)
		}
		p.restartContainersIfDue()
	} else {
		p.startFollowerContainers()
	}
	p.sessions = session.New(h.Secret(), !h.HTTPOnly(), session.DefaultTTL)
	p.local = authn.NewLocal(store)
	p.limits = newAuthLimiters()
	p.oidc = authn.NewOIDC(cfg, p.baseURL())
	// MCP OAuth is inert unless an issuer is configured. Sitebin validates
	// tokens that issuer signed; it never issues any.
	p.mcpOAuth = newMCPOAuth(h.MCPOAuthIssuer(), h.MCPResource(), func(subject string) (string, bool) {
		acc, err := p.accounts.ByOAuth(account.OIDCProv, subject)
		if err != nil {
			return "", false
		}
		return acc.ID, true
	})
	// Where the instance is registered with a stack, a token is honoured only
	// for a person who passed its consent gate, and such a person's first
	// token creates their account. See mcpconsent.go. A first sign-in in the
	// browser asks the same before it creates one (oauth.go).
	if cfg.StackRegistration != nil {
		p.consent = newStackConsent(cfg.StackRegistration)
		p.erased.onErase = p.consent.forget
	}
	if p.mcpOAuth != nil && p.consent != nil {
		p.mcpOAuth.consent = p.consent.complete
		p.mcpOAuth.provision = p.provisionFromToken
		p.mcpOAuth.provisioned = p.recordTokenSignup
	}
	if cfg.EmailEnabled() {
		p.mailer = smtp.New(*cfg.SMTP)
	}
	// Announce this instance to the stack. Convergent and non-blocking: the
	// declaration is made true on every start, and a stack that is down does
	// not stop Sitebin from serving. Only the writer speaks for the cluster.
	if !follower {
		p.registerWithStack()
	}
	if t, ok := cfg.Tier(cfg.DefaultTier); ok && t.Admin && len(cfg.AdminAccounts) > 0 {
		slog.Warn("the default tier carries the admin flag, so SITEBIN_ADMIN_ACCOUNTS alone decides who opens the admin console; give the flag to a tier of its own",
			"tier", t.ID)
	}
	// Exactly one backend is built, so an unselected provider is not merely
	// unrouted but absent.
	switch cfg.BillingBackend {
	case eeconfig.BackendStripe:
		p.billing = billing.NewStripe(*cfg.Billing.Stripe)
	case eeconfig.BackendPaddle:
		p.billing = billing.NewPaddle(*cfg.Billing.Paddle)
	case eeconfig.BackendPayGate:
		p.paygate = billing.NewPayGate(*cfg.PayGate)
		p.billing = p.paygate
	}
	if p.billing != nil {
		slog.Info("billing backend active", "backend", p.billing.Name())
	}
	if cfg.PayGate != nil {
		if p.paygate == nil {
			// Configured as a tier source without being the seller: still
			// resolves tiers, just cannot take a payment.
			p.paygate = billing.NewPayGate(*cfg.PayGate)
		}
		slog.Info("paygate tier source active", "url", cfg.PayGate.URL, "app", cfg.PayGate.AppID)
		if cfg.OIDC == nil {
			slog.Warn("PayGate is configured but SITEBIN_OAUTH_OIDC_* is not: only accounts signed in through the generic OIDC provider resolve tiers via PayGate")
		}
		if cfg.SelfSelect {
			slog.Warn("SITEBIN_TIER_SELF_SELECT is ignored for PayGate-resolved accounts (PayGate owns their subscription)")
		}
		// Credentials for a direct provider with PayGate selected are inert.
		// Worth saying, because "configured" and "active" now mean different
		// things, and a silently ignored provider is how someone concludes
		// the checkout is broken. BillingEnabled() must NOT be used here: it
		// is true for PayGate itself, so it would warn on every start.
		if cfg.Billing != nil && cfg.BillingBackend == eeconfig.BackendPayGate {
			slog.Warn("Stripe/Paddle credentials are configured but inert; SITEBIN_BILLING selects paygate")
		}
	}
	p.wireClusterMail(h)
	if p.clusterWriter() {
		if err := p.wireClusterWriter(h); err != nil {
			return err
		}
	}
	p.wireClusterServing(h)
	// The background loop of site ownership: expiry, pauses, mail and the
	// marker reconciliation (ownership_loop.go). The writer's alone.
	if !follower {
		p.startOwnershipLoop()
	}
	return nil
}

func (p *provider) AccountsEnabled() bool { return p.cfg.Enabled() }

// CustomDomainsAllowed makes custom domains available in the enterprise
// edition. Per-account/per-tier limits are still enforced by the tier's
// custom_domains cap.
//
// It is consulted only where a domain is ADDED (the JSON API and the MCP tool),
// which is why the licence's instance-wide custom-domain entitlement is applied
// here: it refuses the NEXT domain once the ceiling is reached and never
// touches the ones already configured, which keep serving. A licence with no
// such entitlement, or none at all, is unlimited — see licenseAllowsAnotherDomain.
func (p *provider) CustomDomainsAllowed() error { return p.licenseAllowsAnotherDomain() }

// EmbedOriginsAllowed makes SITEBIN_EMBED_ORIGINS effective in the enterprise
// edition, allowing allowlisted foreign origins to embed the create flow.
func (p *provider) EmbedOriginsAllowed() bool { return true }

// AuthorizeCreate gates site creation and returns the owner + per-site quota
// caps. Logged-in users own their sites; anonymous creation is allowed only
// when the mode/config permits it.
func (p *provider) AuthorizeCreate(r *http.Request) (ext.CreateGrant, error) {
	// The licence gate, and the only place it appears. It runs before the
	// account mode is even considered, because it governs new anonymous drops
	// exactly as it governs a signed-in user's new site — and it restricts
	// nothing when the state is unknown.
	if err := p.licenseGate(); err != nil {
		return ext.CreateGrant{}, err
	}
	if !p.cfg.Enabled() {
		return ext.CreateGrant{}, nil
	}
	// An API token names the account outright; the session cookie is the
	// browser's way of doing the same. Either identifies an owner for the site
	// about to be created.
	if acc, ok := p.accountForAPI(r); ok {
		return p.grantForAccount(acc)
	}
	switch p.cfg.Mode {
	case eeconfig.ModeAccounts:
		if p.cfg.AllowAnon {
			return ext.CreateGrant{}, nil
		}
	case eeconfig.ModeTiers:
		if p.cfg.AnonTier != "" {
			t, _ := p.cfg.Tier(p.cfg.AnonTier)
			return grantFromTier("", t), nil
		}
	}
	return ext.CreateGrant{}, &ext.CreateError{Status: 401, Msg: "sign in to create a site: " + p.baseURL() + "/account"}
}

// errUnknownTier reports that an account names a tier id the configuration does
// not contain — a renamed id, a truncated tiers.json, a bad env rollout. It is
// an operator mistake, never a customer state, and the only honest answer is
// "unknown": the default tier is a guess, and acting on that guess would
// downgrade the account and start a deletion countdown on its sites with no
// record left of what the account was actually on.
var errUnknownTier = errors.New("account references a tier id that is not configured")

// paygateTier resolves an account's tier from PayGate, when PayGate is
// configured and governs that account. ok=false with a nil error means PayGate
// does not govern this account, does not know it, or answered with a tier id
// this instance does not configure — all of which mean "fall back to the
// stored tier". Both effectiveTier and effectiveTierStrict go through here so
// their PayGate handling cannot drift apart.
//
// A plan PayGate says has ended is an answer, and it resolves to the default
// tier. The stored tier must not stand in for it: syncTier wrote the paid tier
// there while the plan ran, so falling back to it would let the plan outlive
// its cancellation or refund for good. Only a lookup that failed falls back to
// the stored tier.
//
// end is set, beside that tier, when it is a plan that ended.
//
// fresh asks PayGate now: the dashboard does, because the customer may have
// just paid on the stack's plan page and the cache (default 5m) still says
// otherwise.
func (p *provider) paygateTier(acc *account.Account, fresh bool) (t eeconfig.Tier, ok bool, end *billing.PlanEnd, err error) {
	if !p.paygateGoverns(acc) {
		return eeconfig.Tier{}, false, nil, nil
	}
	lookup := p.paygate.TierFor
	if fresh {
		lookup = p.paygate.RefreshTierFor
	}
	id, ok, err := lookup(context.Background(), acc.OAuthSubject)
	if errors.As(err, &end) {
		if p.directSubscription(acc) {
			return eeconfig.Tier{}, false, nil, nil
		}
		t, found := p.cfg.Tier(p.cfg.DefaultTier)
		if !found {
			return eeconfig.Tier{}, false, nil, fmt.Errorf("%w: the default tier %q", errUnknownTier, p.cfg.DefaultTier)
		}
		return t, true, end, nil
	}
	if err != nil {
		return eeconfig.Tier{}, false, nil, fmt.Errorf("paygate tier lookup for %s: %w", acc.ID, err)
	}
	if !ok {
		return eeconfig.Tier{}, false, nil, nil
	}
	if t, found := p.cfg.Tier(id); found {
		return t, true, nil, nil
	}
	slog.Warn("paygate returned a tier missing from tiers config; using stored tier", "tier", id)
	return eeconfig.Tier{}, false, nil, nil
}

// paygateGoverns reports whether PayGate knows acc: an account the stack's
// sign-in made.
func (p *provider) paygateGoverns(acc *account.Account) bool {
	return p.paygate != nil && acc.Provider == account.OIDCProv && acc.OAuthSubject != ""
}

// directSubscription reports whether acc pays through the direct backend this
// instance sells with (Stripe or Paddle, with PayGate only as a source of
// tiers). Its stored tier is then what that backend's webhook wrote, and a
// plan that ended at PayGate says nothing about it.
func (p *provider) directSubscription(acc *account.Account) bool {
	return p.billing != nil && liveSubscription(acc) && acc.Billing.Provider == p.billing.Name()
}

// storedTier resolves the tier recorded on the account itself. An account with
// no tier at all (a fresh account, or one created before tiers mode was turned
// on) legitimately starts on the configured default, so that answer is
// authoritative.
//
// authoritative=false means the account NAMES a tier the configuration does not
// have: the returned default is a guess about a plan nobody configured. Callers
// that persist or delete must not act on it — see errUnknownTier.
func (p *provider) storedTier(acc *account.Account) (eeconfig.Tier, bool) {
	if acc.Tier == "" {
		t, ok := p.cfg.Tier(p.cfg.DefaultTier)
		return t, ok
	}
	if t, ok := p.cfg.Tier(acc.Tier); ok {
		return t, true
	}
	t, _ := p.cfg.Tier(p.cfg.DefaultTier)
	return t, false
}

// effectiveTier resolves the tier that governs an account's quotas. With
// PayGate configured, accounts signed in through the generic OIDC provider
// (their OAuth subject is the stack user id) resolve live from PayGate, which
// includes a plan that has ended (the default tier); everything else — other
// providers, unknown tier ids, PayGate outages — falls back to the stored
// tier, then the default.
//
// It fails open, so it is the right choice for creation: a config or PayGate
// problem must not stop a customer publishing. Callers that PERSIST the answer
// or act destructively on it (tier sync, the cleanup sweep's quota lookup) must
// use effectiveTierStrict instead, which reports what this one hides.
func (p *provider) effectiveTier(acc *account.Account) eeconfig.Tier {
	return p.effectiveTierVia(acc, false)
}

// effectiveTierFresh is effectiveTier for the dashboard: it asks PayGate
// now rather than the cache, so a customer back from the stack's plan page
// sees the plan they just paid for.
func (p *provider) effectiveTierFresh(acc *account.Account) eeconfig.Tier {
	return p.effectiveTierVia(acc, true)
}

func (p *provider) effectiveTierVia(acc *account.Account, fresh bool) eeconfig.Tier {
	t, ok, _, err := p.paygateTier(acc, fresh)
	switch {
	case err != nil:
		slog.Warn("paygate lookup failed; using stored tier", "account", acc.ID, "err", err)
	case ok:
		return t
	}
	t, _ = p.storedTier(acc) // fail open: a guessed cap beats refusing to serve
	return t
}

// effectiveTierStrict resolves an account's tier like effectiveTier, but
// returns an error instead of guessing: a PayGate failure, or (wrapping
// errUnknownTier) an account naming a tier this instance does not configure.
// Callers that would destroy data or overwrite the stored tier on a wrong
// answer use this one, and get no tier at all when the answer is not known.
func (p *provider) effectiveTierStrict(acc *account.Account) (eeconfig.Tier, error) {
	t, _, err := p.strictPlan(acc)
	return t, err
}

// strictPlan is effectiveTierStrict with the end of the plan, when the tier is
// the default one because PayGate says so. One answer for both, so that a
// caller that acts on the end cannot see a newer answer in between.
func (p *provider) strictPlan(acc *account.Account) (eeconfig.Tier, *billing.PlanEnd, error) {
	t, ok, end, err := p.paygateTier(acc, false)
	if err != nil {
		return eeconfig.Tier{}, nil, err
	}
	if ok {
		return t, end, nil
	}
	t, authoritative := p.storedTier(acc)
	if !authoritative {
		return eeconfig.Tier{}, nil, fmt.Errorf("%w: account %s is on tier %q, which is not in SITEBIN_TIERS", errUnknownTier, acc.ID, acc.Tier)
	}
	return t, nil, nil
}

// errNotInitialized is QuotaFor's answer in a process that never ran Init
// (`sitebin cleanup`, the one-shot sweep): no config was loaded and no
// account store opened, so an owner's plan cannot be asked. It is an error,
// never "no such account": the sweep keeps what it cannot ask about.
var errNotInitialized = errors.New("the enterprise extension is not running in this process (sitebin cleanup); the owner's plan is unknown, the serving process's sweep decides")

// QuotaFor returns the caps the owner's current tier grants. See ext.Provider.
func (p *provider) QuotaFor(ownerAccountID string) (ext.CreateGrant, bool, error) {
	if ownerAccountID == "" {
		return ext.CreateGrant{}, false, nil
	}
	if p.accounts == nil {
		return ext.CreateGrant{}, false, errNotInitialized
	}
	if !p.cfg.Enabled() {
		return ext.CreateGrant{}, false, nil
	}
	acc, err := p.accounts.ByID(ownerAccountID)
	if err != nil {
		if errors.Is(err, account.ErrNotFound) {
			// an account that no longer exists is not an error: the site is
			// orphaned and its caller may proceed
			return ext.CreateGrant{}, false, nil
		}
		return ext.CreateGrant{}, false, err
	}
	if p.cfg.Mode != eeconfig.ModeTiers {
		on := true
		return ext.CreateGrant{OwnerAccountID: acc.ID, Git: &on, Analytics: &on, ABTests: &on}, true, nil
	}
	// Strict: the cleanup sweep deletes on this answer. A PayGate outage or an
	// account on a tier the config does not have both surface as an error, and
	// the sweep keeps the site rather than deleting it against a guessed cap.
	t, err := p.effectiveTierStrict(acc)
	if err != nil {
		return ext.CreateGrant{}, false, err
	}
	return grantFromTier(acc.ID, t), true, nil
}

// grantForAccount enforces the account's tier site-count cap and returns the
// grant carrying its per-site quota caps.
func (p *provider) grantForAccount(acc *account.Account) (ext.CreateGrant, error) {
	if p.cfg.Mode != eeconfig.ModeTiers {
		on := true
		return ext.CreateGrant{OwnerAccountID: acc.ID, Git: &on, Analytics: &on, ABTests: &on}, nil // accounts mode: ownership, git, analytics and tests
	}
	// Creation is the only moment a downgraded customer is guaranteed to come
	// back for. Their existing sites have no expiry, so the cleanup sweep skips
	// them entirely and never consults the tier at all — it is structurally
	// incapable of noticing a downgrade. Without this call, someone who cancels
	// in the billing portal and never opens /account again keeps permanent
	// hosting for their whole back catalogue, which is the bug this branch
	// exists to kill. syncTier no-ops on a resolve error, so a PayGate outage
	// still cannot block creation.
	p.syncTier(acc)
	tier := p.effectiveTier(acc)
	if tier.MaxSites > 0 {
		owned, err := p.countSites(acc)
		if err != nil {
			return ext.CreateGrant{}, errSitesUncounted
		}
		if len(owned) >= tier.MaxSites && p.occupied(owned) >= tier.MaxSites {
			return ext.CreateGrant{}, p.siteCapError(tier)
		}
	}
	return grantFromTier(acc.ID, tier), nil
}

// errSitesUncounted refuses a creation while the account's sites cannot be
// listed: the count is unknown, not zero.
var errSitesUncounted = &ext.CreateError{Status: 503, Msg: "could not read your account's sites, try again in a minute"}

func (p *provider) siteCapError(tier eeconfig.Tier) *ext.CreateError {
	label := tier.Label
	if label == "" {
		label = tier.ID
	}
	return &ext.CreateError{
		Status: 403,
		Msg:    fmt.Sprintf("your %s plan allows %d site(s); delete one or upgrade at %s/account", label, tier.MaxSites, p.baseURL()),
	}
}

// holdSiteSlots makes counting the account's sites and adding one to them a
// single step: a creation, an adoption and a takeover hold it from the count
// to the marker, so two at once cannot both take the plan's last site.
func (p *provider) holdSiteSlots(accountID string) (release func()) {
	l, _ := p.siteSlots.LoadOrStore(accountID, &sync.Mutex{})
	mu := l.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// grantFromTier stamps a tier's caps into a CreateGrant.
func grantFromTier(owner string, t eeconfig.Tier) ext.CreateGrant {
	webdav := t.WebDAV
	git := t.Git
	analytics := t.Analytics
	abTests := t.ABTests
	domains := t.CustomDomains
	forms := t.MaxForms
	return ext.CreateGrant{
		OwnerAccountID:  owner,
		MaxSiteBytes:    t.MaxSiteBytes,
		MaxAccountBytes: t.MaxAccountBytes,
		MaxFiles:        t.MaxFiles,
		MaxExpiryDays:   t.MaxExpiryDays,
		MaxCustomDomain: &domains,
		WebDAV:          &webdav,
		Git:             &git,
		Analytics:       &analytics,
		ABTests:         &abTests,
		MaxForms:        &forms,
		// An anonymous site is never trusted, whatever its tier says: the
		// anonymous tier is a quota bundle, not a statement about who uploaded.
		Trusted: t.Trusted && owner != "",
	}
}

// OnSiteCreated takes a new site into the account, or refuses it: the grant
// was given before the site existed, so the account is asked again here. The
// marker is written first and the account read after it, while a suspension
// marks the account first and reads the markers after: whichever comes
// second sees the other.
func (p *provider) OnSiteCreated(ownerAccountID, viewID string) error {
	if ownerAccountID == "" {
		return nil
	}
	defer p.holdSiteSlots(ownerAccountID)()
	acc, err := p.accounts.ByID(ownerAccountID)
	if err != nil {
		return err
	}
	if err := p.accounts.LinkSite(acc, viewID); err != nil {
		return err
	}
	if err := p.keepsNewSite(ownerAccountID); err != nil {
		if uerr := p.accounts.UnlinkSite(acc, viewID); uerr != nil {
			slog.Warn("could not drop the marker of a refused site; the hourly reconciliation will", "account", acc.ID, "site", viewID, "err", uerr)
		}
		return err
	}
	return nil
}

// keepsNewSite reports whether the account may keep the site just linked to
// it: it still exists, is not suspended, and its plan holds that many sites.
func (p *provider) keepsNewSite(accountID string) error {
	acc, err := p.accounts.ByID(accountID)
	if err != nil {
		return err
	}
	if acc.Suspended() {
		return &ext.CreateError{Status: 403, Msg: "this account is suspended"}
	}
	if p.cfg.Mode != eeconfig.ModeTiers {
		return nil
	}
	tier := p.effectiveTier(acc)
	if tier.MaxSites <= 0 {
		return nil
	}
	owned, err := p.countSites(acc)
	if err != nil {
		return errSitesUncounted
	}
	if len(owned) > tier.MaxSites && p.occupied(owned) > tier.MaxSites {
		return p.siteCapError(tier)
	}
	return nil
}

// accountForAPI resolves the caller of an API-shaped request: an
// Authorization: Bearer token, else the session cookie (which is how the
// browser's own drop page creates sites).
//
// A presented bearer is answered ONLY from that bearer: an account API token,
// or — where MCP OAuth is configured, and only on a request that came through
// /mcp — an access token from the issuer. The token's audience is the MCP
// resource; on POST /api/sites it would let a read-only grant create sites,
// since the JSON API has no scopes to hold it to. It deliberately does not
// fall back to the session cookie when a bearer was sent and did not check
// out, because a wrong credential must fail rather than quietly succeed as
// whoever happens to be logged in.
func (p *provider) accountForAPI(r *http.Request) (*account.Account, bool) {
	if secret := bearerToken(r); secret != "" {
		if acc, ok := p.accounts.ByToken(secret); ok {
			return acc, !acc.Suspended()
		}
		if p.mcpOAuth != nil && ext.IsMCPCaller(r.Context()) {
			if cred, ok := p.mcpOAuth.Verify(withReqInfo(r.Context(), r), secret); ok {
				if acc, err := p.accounts.ByID(cred.AccountID); err == nil && !acc.Suspended() {
					return acc, true
				}
			}
		}
		return nil, false
	}
	return p.currentAccount(r)
}

// bearerToken extracts an Authorization: Bearer credential, or "" when the
// header is absent or shaped differently.
func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) < 7 || !strings.EqualFold(h[:7], "bearer ") {
		return ""
	}
	return strings.TrimSpace(h[7:])
}

// BearerCredential resolves an Authorization: Bearer credential. See
// ext.Provider.
//
// Two kinds of credential arrive on the same header, and telling them apart is
// this method's job so the core never has to. An account API token is
// recognised by its own prefix and grants everything its account can do, which
// is why it carries no scopes. Anything else is offered to the OAuth verifier,
// when one is configured — and only on a request that came through /mcp or the
// Git gate (ext.OAuthSurface), the two places that hold a token to its scopes.
// Elsewhere it is not even verified: a JSON API request cannot make this
// instance ask the stack about consent or create an account. The core refuses
// an OAuth credential outside those two as well; this is the same rule held on
// both sides of the seam.
func (p *provider) BearerCredential(r *http.Request) (ext.Credential, bool) {
	if !p.cfg.Enabled() {
		return ext.Credential{}, false
	}
	secret := bearerToken(r)
	if secret == "" {
		return ext.Credential{}, false
	}
	// A suspended account's credentials are refused like wrong ones. Neither
	// kind is bound to the token version a suspension bumps, so the account
	// is asked here — for an OAuth token after it verified, because the
	// verifier's first-use provisioning hands an existing account's id back.
	if acc, ok := p.accounts.ByToken(secret); ok {
		if acc.Suspended() {
			return ext.Credential{}, false
		}
		return ext.Credential{AccountID: acc.ID}, true
	}
	if p.mcpOAuth != nil && ext.OAuthSurface(r.Context()) {
		if cred, ok := p.mcpOAuth.Verify(withReqInfo(r.Context(), r), secret); ok {
			if acc, err := p.accounts.ByID(cred.AccountID); err != nil || acc.Suspended() {
				return ext.Credential{}, false
			}
			return cred, true
		}
	}
	return ext.Credential{}, false
}

// AccountSiteIDs returns the view ids the account owns. Like BearerAccount it
// reports an unknown account and a disabled instance the same way — the caller
// is asking "which sites may I list", and both answers are "none you can name".
func (p *provider) AccountSiteIDs(accountID string) ([]string, bool) {
	if !p.cfg.Enabled() {
		return nil, false
	}
	acc, err := p.accounts.ByID(accountID)
	if err != nil {
		return nil, false
	}
	// A listing is not destructive: the sites that resolved are returned
	// even when one site's owner could not be read.
	ids, err := p.ownedSiteIDs(acc)
	if err != nil {
		if ids == nil {
			return nil, false
		}
		slog.Error("list sites: some sites left out", "account", accountID, "err", err)
	}
	return ids, true
}

// currentAccount resolves the SESSION COOKIE to an account, honoring token
// version (revocation) and suspension. A suspension bumps the token version
// too, so this check is the second lock on the same door.
//
// It deliberately does not accept API tokens. Those are script credentials for
// the site API; letting one drive the dashboard would let it read a CSRF token
// and go on to change the tier, rotate passwords or delete the account. A
// token can act on sites, not on the account that owns them.
func (p *provider) currentAccount(r *http.Request) (*account.Account, bool) {
	id, ver, ok := p.sessions.Validate(r)
	if !ok {
		return nil, false
	}
	acc, err := p.accounts.ByID(id)
	if err != nil || acc.TokenVersion != ver || acc.Suspended() {
		return nil, false
	}
	return acc, true
}

// SessionAccount implements ext.SessionAccounts: the account whose browser
// session made the request, by exactly the rule the dashboard trusts — so
// signing out, which bumps the token version, closes the edit page too. The
// core compares ownership and enforces the cross-site rule; this only says
// whose session it is, and like currentAccount it never reads a bearer token.
func (p *provider) SessionAccount(r *http.Request) (string, bool) {
	acc, ok := p.currentAccount(r)
	if !ok {
		return "", false
	}
	return acc.ID, true
}

var _ ext.SessionAccounts = (*provider)(nil)

// owns reports whether the account owns the given site, by meta.json (see
// ownedSiteIDs). It is owner-only: an admin's access is not decided here.
func (p *provider) owns(acc *account.Account, viewID string) bool {
	ids, err := p.accounts.ListSiteIDs(acc)
	if err != nil {
		return false
	}
	if !slices.Contains(ids, viewID) {
		return false
	}
	owner, err := p.siteOwner(viewID)
	return err == nil && owner == acc.ID
}

// baseURL returns the main-domain URL for building links.
func (p *provider) baseURL() string { return p.host.BaseURL() }

// ---- CSRF (stateless, derived from the session) ----

// csrf returns a token bound to the account + token version. Combined with the
// SameSite=Lax session cookie this defends state-changing POSTs.
func (p *provider) csrf(acc *account.Account) string {
	mac := hmac.New(sha256.New, p.secret)
	fmt.Fprintf(mac, "%s|%d|csrf", acc.ID, acc.TokenVersion)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (p *provider) checkCSRF(r *http.Request, acc *account.Account) bool {
	got := r.PostFormValue("csrf")
	want := p.csrf(acc)
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// syncTier reconciles an account's sites with its current tier when a tier
// change is discovered without any dedicated notice. PayGate has no webhook
// at all — it is only ever polled — so a dashboard render is the first
// moment Sitebin can notice a plan change made there. The billing webhook
// and self-select routes already know the new tier the instant they write
// it, so they call restampSites directly instead of this.
//
// It logs its failures instead of returning them: it runs on request paths
// whose primary job is something else, and a stale stamp is not worth failing
// a page render over. The cleanup sweep is the backstop that keeps a missed
// sync from destroying data.
func (p *provider) syncTier(acc *account.Account) {
	if p.cfg.Mode != eeconfig.ModeTiers {
		return
	}
	t, end, err := p.strictPlan(acc)
	if err != nil {
		// An unresolvable tier is never a reason to rewrite the account: the
		// stored tier is the only remaining record of what it is on, and the
		// default is a guess that would downgrade it and put a deletion date on
		// every site it owns. Leave everything as it is and say so loudly —
		// errUnknownTier is an operator mistake that only a human can fix.
		if errors.Is(err, errUnknownTier) {
			slog.Error("tier sync: account tier is not in the tiers config; leaving the account and its sites untouched",
				"account", acc.ID, "tier", acc.Tier, "err", err)
		} else {
			slog.Warn("tier sync: could not resolve tier", "account", acc.ID, "err", err)
		}
		return
	}
	// Before the tier is overwritten, which until now is where the ended
	// plan is named.
	if err := p.trackPlan(acc, t, end); err != nil {
		slog.Warn("tier sync: could not record the plan; the next pass retries", "account", acc.ID, "err", err)
		return
	}
	if t.ID == acc.Tier {
		return
	}
	// Restamp BEFORE persisting the new tier. acc.Tier is this function's only
	// retry marker: the moment it matches the resolved tier, every later pass
	// early-returns above, so sites that failed to restamp would keep their old
	// caps forever. Leaving it stale costs one repeated pass and converges;
	// writing it first makes a partial failure permanent.
	//
	// The retry is safe because restamping is idempotent: once the first pass
	// has stamped the new cap on a site, a second pass with the same tier sees
	// an unchanged cap and leaves the expiry — including a freshly stamped
	// 30-day downgrade grace — exactly where it is. See store.ApplyQuota.
	if err := p.restampSites(acc, t); err != nil {
		slog.Error("tier sync: leaving the stored tier stale so the next pass retries the restamp",
			"account", acc.ID, "tier", t.ID, "err", err)
		return
	}
	if err := p.accounts.Update(acc, func(cur *account.Account) error { cur.Tier = t.ID; return nil }); err != nil {
		slog.Error("tier sync: could not persist tier", "account", acc.ID, "tier", t.ID, "err", err)
	}
}

// restampSites applies tier t's caps to every site acc owns, via
// ext.SiteService.ApplyQuota, which also reconciles each site's expiry with
// the new lifetime cap. It is the single place the three tier-change routes
// (PayGate sync, self-select, billing webhook) do this, so none of them can
// silently skip logging a failure.
//
// It logs every failure itself, so callers that have nothing better to do than
// log may ignore the returned error; it exists for syncTier, which uses it to
// decide whether the account's stored tier may be advanced yet. A site that
// could not be restamped never stops the others from being tried.
//
// A site that no longer exists is NOT a failure. Ownership markers outlive the
// site whenever it is deleted anywhere but the dashboard — the edit page's
// delete and the cleanup sweep both go straight to the store — and a dangling
// marker that counted as a failure would block this account's tier from ever
// being persisted again, re-running the whole restamp on every dashboard render
// and every site creation for good. The marker is dropped instead, so the
// account heals itself on the pass that discovers it.
func (p *provider) restampSites(acc *account.Account, t eeconfig.Tier) error {
	// The sites that resolved are restamped even when one site's owner could
	// not be read; that one is a failure, which keeps the tier unpersisted so
	// the next pass retries it.
	ids, err := p.ownedSiteIDs(acc)
	var failed []error
	if err != nil {
		slog.Error("restamp sites: could not resolve every site", "account", acc.ID, "tier", t.ID, "err", err)
		if ids == nil {
			return fmt.Errorf("list sites of %s: %w", acc.ID, err)
		}
		failed = append(failed, err)
	}
	grant := grantFromTier(acc.ID, t)
	stamped := 0
	for _, id := range ids {
		err := p.host.Sites().ApplyQuota(id, grant)
		switch {
		case err == nil:
			stamped++
		case errors.Is(err, ext.ErrSiteGone):
			slog.Info("restamp sites: dropping the ownership marker of a site that no longer exists",
				"account", acc.ID, "site", id)
			if err := p.accounts.UnlinkSite(acc, id); err != nil {
				// The marker survives to the next pass, which will discover it
				// is stale again and retry the unlink. That is a nuisance, not a
				// failure of the restamp, so it must not block the tier persist —
				// blocking on it is exactly the deadlock this arm exists to end.
				slog.Error("restamp sites: could not drop a stale ownership marker",
					"account", acc.ID, "site", id, "err", err)
			}
		default:
			slog.Error("restamp sites: could not restamp site", "account", acc.ID, "site", id, "err", err)
			failed = append(failed, fmt.Errorf("site %s: %w", id, err))
		}
	}
	if len(failed) > 0 {
		return errors.Join(failed...)
	}
	slog.Info("restamp sites: applied new tier caps", "account", acc.ID, "tier", t.ID, "sites", stamped)
	return nil
}

// provisionFromToken creates the account for a stack user whose first
// contact with this instance is an MCP access token, exactly as their first
// browser sign-in would have (linkOrCreateOAuth): the generic OIDC identity,
// the token's email and its verification, the tier for new accounts. The
// verifier calls it only after the stack confirmed the person's consent.
//
// Never for a person the stack has just had erased: a token issued before the
// erasure is valid until it expires, and would bring the account back.
func (p *provider) provisionFromToken(subject, email string, emailVerified bool) (string, error) {
	p.erased.mu.Lock()
	defer p.erased.mu.Unlock()
	if p.erased.holds(subject, time.Now()) {
		return "", errErased
	}
	acc, err := p.accounts.CreateOAuth(account.OIDCProv, subject, email, emailVerified, p.tierForNewAccount())
	if err != nil {
		// Two first requests at once: the other one created it a moment ago.
		if existing, lookupErr := p.accounts.ByOAuth(account.OIDCProv, subject); lookupErr == nil {
			return existing.ID, nil
		}
		return "", err
	}
	slog.Info("mcp oauth: account created on the first use of an access token", "account", acc.ID, "subject", subject)
	return acc.ID, nil
}

// tierForNewAccount returns the tier id a new account starts on.
func (p *provider) tierForNewAccount() string {
	if p.cfg.DefaultTier != "" {
		return p.cfg.DefaultTier
	}
	return ""
}
