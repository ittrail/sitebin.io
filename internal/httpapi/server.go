// Package httpapi implements Sitebin's backend HTTP surface: the public API
// and UI (proxied by Caddy on the main domain plus /_sitebin/* on every site
// origin), per-site WebDAV, and the internal listener that answers Caddy's
// forward-auth and on-demand-TLS subrequests.
package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ittrail/sitebin.io/internal/analytics"
	"github.com/ittrail/sitebin.io/internal/auth"
	"github.com/ittrail/sitebin.io/internal/config"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/forms"
	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/gitrepo"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/netguard"
	"github.com/ittrail/sitebin.io/internal/provenance"
	"github.com/ittrail/sitebin.io/internal/snapshots"
	"github.com/ittrail/sitebin.io/internal/store"
)

const (
	viewCookieName = "sitebin_v"
	viewCookieTTL  = 12 * time.Hour
)

// Version is the build's version string, reported to MCP clients at
// initialize. cmd/sitebin sets it from the same -ldflags value the CLI prints.
var Version = "dev"

// API holds the wired-up handler state.
type API struct {
	gitOAuthCache gitOAuthCache
	cfg           config.Config
	st            *store.Store
	signer        auth.TokenSigner
	webFS         fs.FS
	altcha        func() ([]byte, error) // the captcha script, built once
	log           *slog.Logger

	verifyCache    *auth.VerifyCache
	createLimiter  *auth.Limiter
	reportLimiter  *auth.Limiter // abuse reports per source
	reportGlobal   *auth.Limiter // abuse reports about sites here, instance-wide
	reportStray    *auth.Limiter // abuse reports naming no site here, instance-wide
	reportsRefused *auth.Limiter // the operator is told once an hour that reports are refused
	reportDedupe   *auth.Limiter // one report per (target, source) per day
	cspLimiter     *auth.Limiter // CSP reports per source
	authLimiter    *auth.Limiter // per (ip, target)
	targetLimiter  *auth.Limiter // per target, any source
	domainChecks   *auth.Limiter // DNS checks an owner asks for, per claim
	domainSites    *auth.Limiter // DNS checks an owner asks for, per site
	davLockSystems *davLocks
	reclaimTold    sync.Map     // what reclaimFolders has logged, by site
	engineSilent   atomic.Int64 // until when (Unix nanoseconds) it asks for no site
	uploads        *uploadTokens
	downloads      *downloadLinks
	assets         assetCache
	csp            *cspAggregator
	forms          *formsState     // nil when the instance has no forms
	alerts         *alerter        // abuse mail to the operator
	clusterAlerts  *alerter        // the cluster's mail to the operator (MailOperator), on a budget of its own
	tripLimiter    *auth.Limiter   // CSP tripwire verifications per site
	tripSlots      chan struct{}   // CSP tripwire verifications running at once
	reportKey      []byte          // signs the report page's form tickets
	git            *gitrepo.Runner // nil: Git is turned off, or no git binary
	gitInspect     pushInspector   // nil: git; a test's stand-in for the push bookkeeping
	sharingWarn    *auth.Limiter   // one "plan unknown" log line per account a minute
	testWarn       *auth.Limiter   // one "other site of a test unreadable" log line per site a minute
	checks         *checkTurns     // the checks before a start of a test that read files right now
	authzMisses    *authzReport    // what authz answered "not found" or could not look up
	analytics      *analytics.Recorder
	analyticsSalts *analytics.Salts  // the one salt store: the recorder hashes with it, the sweep prunes it
	analyticsGeo   *analytics.Geo    // nil: no GeoIP database
	engine         *analytics.Engine // answers the analytics API from the day files
	imports        sync.Map          // view id → struct{}: the sites an Umami import is running into

	// receipts and diskFree bound the bodies on their way in (receive.go);
	// diskFree is the data volume's free space, set by tests only.
	receipts  receipts
	diskFree  func() (uint64, error)
	uploading uploadsInto // those under way, which a take-over does not mix with
	// gitInput stands between a push that has arrived and git; tests only.
	gitInput func(io.Reader) io.Reader

	analyticsLimiter *auth.Limiter // the script's records per (site, client network)

	snap            *snapshots.Client // nil: no snapshots agent (SITEBIN_SNAPSHOTS_AGENT)
	backupRestores  *auth.Limiter     // restores and take-overs per site: each snapshots the whole instance first
	backupDownloads *auth.Limiter     // backup downloads per site: each reads the repository

	cluster    ext.ClusterNode   // nil: a single instance (SetCluster, clustergate.go)
	router     ext.ClusterRouter // nil: no node, or one that does not forward
	writerGate ext.ClusterWriter // nil: no node, a follower, or a writer without the gate (SetCluster)
	holds      ext.ClusterHolds  // nil: no node, a follower, or a writer that holds no site back (SetCluster)
	peerToken  string            // the router's PeerToken, read once; "" matches nothing
	forwarding atomic.Bool       // EnableForwarding was called: Caddy proxies to ForwardBackend
	// storageToken is what this process's Caddy sends to reach Caddy's
	// storage (storageGate): made at SetCluster for a node that offers
	// ext.ClusterStorage, "" otherwise, which matches nothing. Never logged,
	// never written to disk.
	storageToken string

	hits     *hitsQueue          // nil: not a follower with a statistics link (SetCluster, clusterhits.go)
	hitsMu   sync.Mutex          // guards hitsSeen
	hitsSeen map[string]hitsMark // peer → the last batch AcceptHits applied of it
}

// New wires the API. secret signs view-session cookies; webFS provides the
// embedded UI/viewer assets (the web package's FS in production).
func New(cfg config.Config, st *store.Store, secret []byte, webFS fs.FS) (*API, error) {
	if len(secret) < 16 {
		return nil, fmt.Errorf("httpapi: secret too short")
	}
	a := &API{
		csp:            newCSPAggregator(),
		cfg:            cfg,
		st:             st,
		signer:         auth.TokenSigner{Secret: secret, Purpose: "view"},
		webFS:          webFS,
		log:            slog.Default(),
		verifyCache:    auth.NewVerifyCache(5 * time.Minute),
		createLimiter:  auth.NewLimiter(float64(cfg.RateCreatePerHour), cfg.RateCreateBurst),
		reportLimiter:  auth.NewLimiter(20, 5),
		reportGlobal:   auth.NewLimiter(200, 50),
		reportStray:    auth.NewLimiter(50, 25),
		reportsRefused: auth.NewLimiter(1, 1),
		reportDedupe:   auth.NewLimiter(1.0/24, 1),
		cspLimiter:     auth.NewLimiter(cspPerHour, cspBurst),
		authLimiter:    auth.NewLimiter(float64(cfg.RateAuthPer5Min)*12, cfg.RateAuthPer5Min), // per-5min → per-hour
		targetLimiter:  auth.NewLimiter(float64(cfg.RateAuthPer5Min)*12*6, cfg.RateAuthPer5Min*6),
		domainChecks:   auth.NewLimiter(domainChecksPerHour, domainChecksBurst),
		domainSites:    auth.NewLimiter(domainSiteChecksPerHour, domainSiteChecksBurst),
		davLockSystems: newDavLocks(),
		uploads:        newUploadTokens(time.Now),
		downloads:      newDownloadLinks(time.Now),
		forms:          newFormsState(cfg, secret),
		tripLimiter:    auth.NewLimiter(tripPerHour, tripBurst),
		tripSlots:      make(chan struct{}, tripSlots),
		reportKey:      reportTicketKey(secret),
		sharingWarn:    auth.NewLimiter(60, 1),
		testWarn:       auth.NewLimiter(60, 1),
		checks:         newCheckTurns(),
		authzMisses:    newAuthzReport(time.Now),

		analyticsLimiter: auth.NewLimiter(analyticsSendPerHour, analyticsSendBurst),
	}
	a.altcha = sync.OnceValues(a.buildAltcha)
	if a.forms != nil {
		a.forms.hooks = a.newFormHooks(secret, forms.NewWebhookClient(netguard.New(cfg.FormsWebhookBlock)))
	}
	var send forms.Sender
	if s := cfg.FormsSMTP; s != nil {
		send = &forms.SMTPSender{Host: s.Host, Port: s.Port, User: s.User, Pass: s.Pass, ImplicitTLS: s.TLS, Timeout: alertTimeout}
	}
	a.alerts = newAlerter(cfg, send, a.log, abuseKind)
	a.clusterAlerts = newAlerter(cfg, send, a.log, clusterKind)
	// Every decision of the store's abuse guard comes here: lock side
	// effects and the operator's mail.
	st.SetScanHook(a.onScan)
	// Every retention purge of a locked site (the cleanup sweep, in this
	// process) becomes a line in the operator's digest.
	st.SetPurgeHook(a.onLockPurged)
	// What the container runtime's Engine made in a site's files as root,
	// only the runtime can give back.
	st.SetReclaimer(a.reclaimFolders)
	a.git = newGitRunner(cfg, a.log)
	if cfg.SnapshotsAgent != "" {
		a.snap = snapshots.NewClient(cfg.SnapshotsAgent)
	}
	a.backupRestores = auth.NewLimiter(6, 3)
	a.backupDownloads = auth.NewLimiter(30, 10)
	a.analyticsSalts = analytics.NewSalts(cfg.DataDir)
	// A new salt, and a prune that removed one, are changes of the salts unit.
	a.analyticsSalts.OnChange(func() { st.MarkChanged(store.UnitSalts, true) })
	a.analyticsGeo = openAnalyticsGeo(cfg, a.log)
	a.analytics = newAnalyticsRecorder(cfg, st, a.analyticsSalts, a.analyticsGeo, a.log)
	a.engine = analytics.NewEngine(64 << 20)
	return a, nil
}

// MailOperator mails the operator about the cluster (ext.OperatorMailHost)
// through the cluster's alerter: the prefix "[sitebin cluster] ", plain
// text with every URL in the subject and the body defanged, to
// SITEBIN_ABUSE_ALERTS_TO through the forms mailer, at most one mail per key
// an hour and alertBurst an hour in all, the rest in an hourly digest. That
// budget is the cluster's own: the abuse alerts never wait for it, nor it
// for them. It answers whether the mail went out or waits in the digest.
func (a *API) MailOperator(key, subject, body string) bool {
	subject = defangURLs(subject)
	return a.clusterAlerts.notify(alertEvent{key: key, subject: subject, body: defangURLs(body), line: subject})
}

// AnalyticsRecorder is the writer of every site's analytics records. The
// server runs it (Run) beside the cleanup sweep.
func (a *API) AnalyticsRecorder() *analytics.Recorder { return a.analytics }

// AnalyticsSalts is the salt store the recorder hashes visitor ids with, for
// the sweep to prune.
func (a *API) AnalyticsSalts() *analytics.Salts { return a.analyticsSalts }

// AnalyticsEngine answers the analytics API's queries; an import drops the
// days it rewrote from it.
func (a *API) AnalyticsEngine() *analytics.Engine { return a.engine }

// openAnalyticsGeo opens the GeoIP database. One that does not open never
// stops the instance: it is logged, and records carry no location.
func openAnalyticsGeo(cfg config.Config, log *slog.Logger) *analytics.Geo {
	geo, err := analytics.OpenGeo(cfg.AnalyticsGeoIP)
	if err != nil {
		log.Warn("analytics: GeoIP database not opened, records carry no location", "path", cfg.AnalyticsGeoIP, "err", err)
		return nil
	}
	return geo
}

// newAnalyticsRecorder wires the recorder. It stops writing while the data
// volume has less than the recorder's floor (2 GiB) free.
func newAnalyticsRecorder(cfg config.Config, st *store.Store, salts *analytics.Salts, geo *analytics.Geo, log *slog.Logger) *analytics.Recorder {
	return analytics.NewRecorder(analytics.RecorderConfig{
		DailyCap:  cfg.AnalyticsDailyCap,
		FreeSpace: func() (uint64, error) { return analytics.DiskFree(cfg.DataDir) },
		Salts:     salts,
		Geo:       geo,
		WithSite:  st.WithStatsLock,
		Log:       log,
	})
}

// GitRunner is the runner the Git endpoint uses; nil when git is unavailable.
// The cleanup sweep collects through the same one, so both share its slots.
func (a *API) GitRunner() *gitrepo.Runner { return a.git }

// newGitRunner finds the git binary for the Git endpoint. Git never stops
// the instance from starting: without a binary (or a state directory) it is
// off, logged once here, and every site says "not available".
func newGitRunner(cfg config.Config, log *slog.Logger) *gitrepo.Runner {
	if !cfg.GitEnabled {
		return nil
	}
	r, err := gitrepo.New(gitrepo.Options{
		StateDir:     filepath.Join(cfg.DataDir, "gitstate"),
		MaxProcesses: cfg.GitMaxProcesses,
	})
	if err != nil {
		log.Warn("git: not available", "err", err)
		return nil
	}
	return r
}

// Public returns the handler Caddy proxies: main-domain UI + API + WebDAV,
// and /_sitebin/* on site origins.
func (a *API) Public() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /{$}", a.landingPage)
	mux.HandleFunc("GET "+securityTxtPath, a.securityTxt)
	mux.HandleFunc("GET /e/{editID}", a.editPage)

	mux.HandleFunc("POST /api/sites", a.createSite)
	mux.HandleFunc("OPTIONS /api/sites", a.createPreflight)
	mux.HandleFunc("POST /api/report", a.report)
	mux.HandleFunc("GET /report", a.reportPage)
	mux.HandleFunc("POST /report", a.reportSubmit)
	mux.HandleFunc("GET /api/sites/{editID}", a.withEditAuthEvenLocked(a.getSite))
	mux.HandleFunc("GET /api/sites/{editID}/download", a.withDownloadAuth(a.downloadSite))
	mux.HandleFunc("POST /api/sites/{editID}/download-link", a.withEditAuth(a.createDownloadLink))
	mux.HandleFunc("GET /api/sites/{editID}/content/{path...}", a.withEditAuth(a.getFileContent))
	mux.HandleFunc("GET /api/sites/{editID}/dir", a.withEditAuth(a.listDir))
	mux.HandleFunc("PUT /api/sites/{editID}", a.withEditAuth(a.recorded(provenance.ActionSettings, a.updateSite)))
	mux.HandleFunc("DELETE /api/sites/{editID}", a.withEditAuthEvenLocked(a.recorded(provenance.ActionSiteDelete, a.deleteSite)))
	mux.HandleFunc("POST /api/sites/{editID}/files", a.withUploadAuth(a.recorded(provenance.ActionUpload, a.uploadFiles)))
	mux.HandleFunc("DELETE /api/sites/{editID}/files/{path...}", a.withEditAuth(a.recorded(provenance.ActionDeleteFile, a.deleteFile)))
	mux.HandleFunc("POST /api/sites/{editID}/domains", a.withEditAuth(a.recorded(provenance.ActionDomainAdd, a.addDomain)))
	mux.HandleFunc("DELETE /api/sites/{editID}/domains/{domain}", a.withEditAuth(a.recorded(provenance.ActionDomainRemove, a.removeDomain)))
	mux.HandleFunc("PUT /api/sites/{editID}/domains/{domain}/redirect", a.withEditAuth(a.recorded(provenance.ActionDomainRedirect, a.putDomainRedirect)))
	mux.HandleFunc("DELETE /api/sites/{editID}/domains/{domain}/redirect", a.withEditAuth(a.recorded(provenance.ActionDomainRedirect, a.deleteDomainRedirect)))
	mux.HandleFunc("PUT /api/sites/{editID}/domains/{domain}/target", a.withEditAuth(a.recorded(provenance.ActionDomainTarget, a.putDomainTarget)))
	mux.HandleFunc("PUT /api/sites/{editID}/view-address", a.withEditAuth(a.recorded(provenance.ActionViewAddress, a.putViewAddress)))
	mux.HandleFunc("POST /api/sites/{editID}/containers/{action}", a.withEditAuth(a.recorded(provenance.ActionContainer, a.containerAction)))
	mux.HandleFunc("GET /api/sites/{editID}/containers/{service}/logs", a.withEditAuth(a.containerLogs))
	mux.HandleFunc("GET /api/sites/{editID}/containers/stats", a.withEditAuth(a.containerStats))

	mux.HandleFunc("GET /api/sites/{editID}/backups", a.withEditAuth(a.listBackups))
	mux.HandleFunc("GET /api/sites/{editID}/backups/{snapshot}/download", a.withDownloadAuth(a.downloadBackup))
	mux.HandleFunc("POST /api/sites/{editID}/backups/{snapshot}/restore", a.withEditAuth(a.recorded(provenance.ActionRestore, a.restoreBackup)))

	mux.HandleFunc("GET /api/sites/{editID}/forms", a.withEditAuth(a.listForms))
	mux.HandleFunc("POST /api/sites/{editID}/forms", a.withEditAuth(a.recorded(provenance.ActionFormAdd, a.createForm)))
	mux.HandleFunc("PUT /api/sites/{editID}/forms/{key}", a.withEditAuth(a.recorded(provenance.ActionFormUpdate, a.patchForm)))
	mux.HandleFunc("DELETE /api/sites/{editID}/forms/{key}", a.withEditAuth(a.recorded(provenance.ActionFormRemove, a.removeForm)))
	mux.HandleFunc("POST /api/sites/{editID}/forms/{key}/confirmation", a.withEditAuth(a.recorded(provenance.ActionFormResend, a.resendFormConfirmation)))
	mux.HandleFunc("POST /api/sites/{editID}/forms/{key}/webhook/{action}", a.withEditAuth(a.recorded(provenance.ActionFormWebhook, a.formWebhook)))

	mux.HandleFunc("GET /api/sites/{editID}/git", a.withEditAuth(gitOwned(a.gitInfo)))
	mux.HandleFunc("GET /api/sites/{editID}/git/refs", a.withEditAuth(gitOwned(a.gitRefs)))
	mux.HandleFunc("GET /api/sites/{editID}/git/log", a.withEditAuth(gitOwned(a.gitLog)))
	mux.HandleFunc("GET /api/sites/{editID}/git/commit/{sha}", a.withEditAuth(gitOwned(a.gitCommit)))
	mux.HandleFunc("GET /api/sites/{editID}/git/tree", a.withEditAuth(gitOwned(a.gitTree)))
	mux.HandleFunc("GET /api/sites/{editID}/git/blob", a.withEditAuth(gitOwned(a.gitBlob)))
	mux.HandleFunc("GET /api/sites/{editID}/git/archive", a.withDownloadAuth(gitOwned(a.gitArchive)))
	mux.HandleFunc("DELETE /api/sites/{editID}/git", a.withEditAuth(a.recorded(provenance.ActionGitDelete, a.deleteGitRepo)))

	mux.HandleFunc("GET /api/sites/{editID}/analytics", a.withEditAuthEvenLocked(a.getAnalytics))
	mux.HandleFunc("PUT /api/sites/{editID}/analytics", a.withEditAuth(a.recorded(provenance.ActionAnalyticsSettings, a.putAnalytics)))
	mux.HandleFunc("GET /api/sites/{editID}/analytics/overview", a.withEditAuth(a.analyticsOverview))
	mux.HandleFunc("GET /api/sites/{editID}/analytics/table", a.withEditAuth(a.analyticsTable))
	mux.HandleFunc("GET /api/sites/{editID}/analytics/event-data", a.withEditAuth(a.analyticsEventData))
	mux.HandleFunc("GET /api/sites/{editID}/analytics/realtime", a.withEditAuth(a.analyticsRealtime))
	mux.HandleFunc("GET /api/sites/{editID}/analytics/funnels", a.withEditAuth(a.analyticsFunnels))
	mux.HandleFunc("GET /api/sites/{editID}/analytics/goals", a.withEditAuth(a.analyticsGoals))

	mux.HandleFunc("GET /api/sites/{editID}/test", a.withEditAuth(a.getTest))
	mux.HandleFunc("POST /api/sites/{editID}/test", a.withEditAuth(a.recorded(provenance.ActionTestStart, a.startTest)))
	mux.HandleFunc("POST /api/sites/{editID}/test/end", a.withEditAuth(a.recorded(provenance.ActionTestEnd, a.endTest)))
	mux.HandleFunc("GET /api/sites/{editID}/test/candidates", a.withEditAuth(a.testCandidates))

	mux.Handle("/dav/", http.HandlerFunc(a.webdav))

	// Every site's repository, /git/<edit-id>.git, smart HTTP only. The
	// handler answers on the base domain alone (see serveGit).
	mux.HandleFunc("GET /git/{repo}/info/refs", a.serveGit)
	mux.HandleFunc("POST /git/{repo}/git-upload-pack", a.serveGit)
	mux.HandleFunc("POST /git/{repo}/git-receive-pack", a.serveGit)

	// The Model Context Protocol endpoint. Mounted on the main domain, which
	// Caddy already proxies wholesale, so it needs no Caddy configuration. Not
	// mounted at all when disabled, so /mcp then 404s like any unknown path.
	if a.cfg.MCPEnabled {
		mux.Handle("/mcp", a.mcpHandler())
		a.mcpDiscoveryRoutes(mux)
	}

	mux.HandleFunc("GET /_sitebin/assets/{path...}", a.asset)
	mux.HandleFunc("GET /_sitebin/embed.js", a.embedScript)
	mux.HandleFunc("GET /_sitebin/qrcode.min.js", a.qrScript)
	mux.HandleFunc("POST /_sitebin/unlock", a.unlock)
	mux.HandleFunc("POST /_sitebin/continue", a.continueToPage)
	mux.HandleFunc("POST /_sitebin/csp-report", a.handleCSPReport)
	mux.HandleFunc("GET /_sitebin/not-found", a.siteNotFound)
	mux.HandleFunc("POST /_sitebin/forms/{key}", a.submitForm)
	mux.HandleFunc("GET /_sitebin/forms/{key}/challenge", a.formChallenge)
	mux.HandleFunc("GET /_sitebin/forms/{key}/thanks", a.formThanks)
	mux.HandleFunc("GET /_sitebin/altcha.js", a.altchaScript)
	mux.HandleFunc("GET /_sitebin/analytics.js", a.analyticsScript)
	mux.HandleFunc("POST /_sitebin/analytics/send", a.analyticsSend)
	mux.HandleFunc("GET /_sitebin/analytics/opt-out", a.analyticsOptOutPage)
	mux.HandleFunc("POST /_sitebin/analytics/opt-out", a.analyticsOptOut)

	mux.HandleFunc("GET /forms/confirm", a.formConfirmPage)
	mux.HandleFunc("POST /forms/confirm", a.formConfirm)
	mux.HandleFunc("GET /forms/stop", a.formStopPage)
	mux.HandleFunc("POST /forms/stop", a.formStop)

	mux.HandleFunc("GET /account/status", a.accountStatus)

	// Enterprise: mount the account dashboard + auth routes when a provider is
	// active. Guarded so a provider can only ever add routes on the main domain.
	if p, ok := ext.Get(); ok {
		for pattern, h := range p.PublicRoutes() {
			mux.Handle(pattern, h)
		}
	}

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		a.notFoundPage(w, r)
	})
	// The serving gate (clustergate.go) sits inside the log, so a refusal or
	// a forward is logged like any answer; without a cluster node it is no
	// handler at all. It classifies a request by this mux's own patterns.
	return a.logMiddleware(a.gatePublic(mux, a.viewApexGuard(mux)))
}

// Internal returns the handler for Caddy's subrequests plus health checks,
// and the operator's Umami import (`sitebin analytics import-umami`).
// On a cluster node that offers it, Caddy's storage is mounted too, behind
// the storage token (storageGate). It must never be exposed publicly; it
// binds its own listener.
func (a *API) Internal() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /internal/authz", a.authz)
	mux.HandleFunc("GET /internal/tls-check", a.tlsCheck)
	mux.HandleFunc("GET /internal/health", a.health)
	mux.HandleFunc("POST /internal/analytics/import", a.analyticsImport)
	if s, ok := a.cluster.(ext.ClusterStorage); ok && a.storageToken != "" {
		mux.Handle(storagePath, a.storageGate(s.StorageHandler()))
	}
	return a.gateInternal(mux)
}

func (a *API) logMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, code: 200}
		next.ServeHTTP(sw, r)
		attrs := []any{"method", r.Method, "host", r.Host, "path", r.URL.Path,
			"status", sw.code, "ms", time.Since(start).Milliseconds()}
		// Analytics stores no visitor's address, so its routes' lines carry
		// none either; and its beacon comes once per page view, so that line
		// is debug, not info.
		if !analyticsRoute(r.URL.Path) {
			attrs = append(attrs, "ip", clientIP(r))
		}
		level := slog.LevelInfo
		if r.URL.Path == "/_sitebin/analytics/send" {
			level = slog.LevelDebug
		}
		a.log.Log(r.Context(), level, "http", attrs...)
	})
}

// analyticsRoute reports whether path is one of the routes a site's visitors
// reach through analytics: the script, the beacon, the opt-out page and the
// opt-out page's own script.
func analyticsRoute(path string) bool {
	return strings.HasPrefix(path, "/_sitebin/analytics") || path == "/_sitebin/assets/static/analytics-optout.js"
}

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) WriteHeader(code int) {
	w.code = code
	w.ResponseWriter.WriteHeader(code)
}

// Unwrap hands http.ResponseController the writer underneath, so a handler
// can still flush through this one. Embedding the interface does not promote
// Flush, and without this every Flush below was a silent no-op: short
// responses never noticed, but an MCP subscriptions/listen stream held its
// first event in the buffer for as long as it stayed open.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// ---- helpers ----

// clientIP returns the caller's IP. Behind Caddy the last X-Forwarded-For
// entry is the peer Caddy actually saw; earlier entries are client-supplied
// and untrustworthy.
func clientIP(r *http.Request) string { return auth.ClientIP(r) }

// clientNet is what the client address ip counts as in a limit per client.
func clientNet(ip string) string { return auth.ClientNet(ip) }

func hostWithoutPort(h string) string {
	if host, _, err := net.SplitHostPort(h); err == nil {
		return host
	}
	return strings.ToLower(h)
}

// siteByHost resolves a request Host (subdomain or custom domain) to a site.
// On a follower a site the writer has and this node does not is
// store.ErrNotHere: the index says so of a domain and of a container's further
// addresses, and the node of a site's own address, which has no index link.
func (a *API) siteByHost(host string) (*store.Site, error) {
	h := strings.ToLower(hostWithoutPort(host))
	if label, ok := strings.CutSuffix(h, "."+a.cfg.ViewDomain); ok {
		if strings.Contains(label, ".") {
			return nil, store.ErrNotFound
		}
		// A site's own address, else another generated address of a
		// container site (one per HTTP port).
		site, err := a.st.ByViewID(label)
		if errors.Is(err, store.ErrNotFound) {
			site, err = a.st.ByAddress(label)
		}
		if errors.Is(err, store.ErrNotFound) && !a.followerServes(label) {
			err = store.ErrNotHere
		}
		return site, err
	}
	return a.st.ByDomain(h)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// msgReplaceBusy answers a replace or an atomic upload of a site while
// another is still running, on the API and over MCP alike.
const msgReplaceBusy = "another replace or atomic upload of this site is still running — wait for it to finish, then try again"

// msgAccountFull refuses a write because the owner's sites together hold all
// the storage the plan allows (store.ErrAccountFull).
const msgAccountFull = "account storage limit exceeded: your sites together hold all the storage your plan allows — delete files or sites, or upgrade"

// msgFollower answers a write the store refused because this node turned
// cluster follower while it ran (store.ErrFollower). The cut falls between
// two writes of one request, so what the request wrote before it stays: a
// creation may have left the site behind, an upload some of its files. The
// text says so, and asks for a check before the request is sent again,
// never a blind retry that would create a second site.
const msgFollower = "temporarily unavailable: this server stopped taking writes while the request ran, and it may have taken effect in part or in full — before you send it again, check what it changed: whether a new site now exists (in your site list), or what a site holds (by its id)"

// msgFollowerMCP is msgFollower for an agent, naming the tools that check.
const msgFollowerMCP = "the server stopped taking writes while this call ran, and the call may have taken effect in part or in full — before you call it again, check what it changed: list_sites shows whether a new site now exists, get_site and list_files what a site holds by its edit_id"

// storeError maps store sentinel errors onto HTTP responses.
func storeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, 404, "not found")
	case errors.Is(err, store.ErrDomainTaken):
		writeError(w, 409, "domain already in use by another site")
	case errors.Is(err, store.ErrAccountFull): // before ErrTooLarge, which it also is
		writeError(w, 413, msgAccountFull)
	case errors.Is(err, store.ErrNoRoom): // likewise
		writeError(w, 413, store.ErrNoRoom.Error())
	case errors.Is(err, store.ErrTooLarge):
		writeError(w, 413, "site size limit exceeded")
	case errors.Is(err, store.ErrTooManyFiles):
		writeError(w, 413, "file count limit exceeded")
	case errors.Is(err, store.ErrTooManyDomain):
		writeError(w, 409, err.Error())
	case errors.Is(err, store.ErrTooDeep): // before ErrBadPath, which it also is
		writeError(w, 400, store.ErrTooDeep.Error())
	case errors.Is(err, store.ErrBadPath):
		writeError(w, 400, "invalid file path")
	case errors.Is(err, store.ErrUnreadable):
		writeError(w, 403, unreadableMessage(err))
	case errors.Is(err, store.ErrReadOnly):
		writeError(w, 403, readOnlyMessage(err))
	case errors.Is(err, store.ErrBadArchive):
		writeError(w, 400, err.Error())
	case errors.Is(err, errUploadCutOff):
		writeError(w, 400, errUploadCutOff.Error())
	case errors.Is(err, errUploadTimedOut):
		writeError(w, 408, errUploadTimedOut.Error())
	case errors.As(err, new(*http.MaxBytesError)):
		// A body past what the site can take (uploadBodyLimit): the
		// uploader's to fix, so the answer says by how much.
		var tooLarge *http.MaxBytesError
		errors.As(err, &tooLarge)
		writeError(w, 413, fmt.Sprintf("the upload is too large: one request to this site may carry at most %s (its size cap plus %s for the form) — send the files in several requests",
			store.HumanBytes(tooLarge.Limit), store.HumanBytes(uploadFormRoom)))
	case errors.Is(err, store.ErrBadDomain):
		writeError(w, 400, err.Error())
	case errors.Is(err, store.ErrFormNotFound):
		writeError(w, 404, err.Error())
	case errors.Is(err, store.ErrTooManyForms):
		writeError(w, 403, err.Error())
	case errors.Is(err, store.ErrFormActive):
		writeError(w, 409, err.Error())
	case errors.Is(err, store.ErrNoWebhook):
		writeError(w, 404, err.Error())
	case errors.Is(err, store.ErrWebhookActive), errors.Is(err, store.ErrWebhookNotActive), errors.Is(err, store.ErrWebhookStale):
		writeError(w, 409, err.Error())
	case errors.Is(err, store.ErrFormStale):
		writeError(w, 410, err.Error())
	case errors.Is(err, store.ErrReplaceBusy):
		writeError(w, 409, msgReplaceBusy)
	case errors.Is(err, store.ErrGitBusy):
		writeError(w, 409, store.ErrGitBusy.Error())
	case errors.As(err, new(*store.HeldError)):
		// The abuse guard locked the site on this very write.
		var held *store.HeldError
		errors.As(err, &held)
		writeError(w, 403, held.Error())
	case errors.Is(err, store.ErrRemains):
		// The delete's own text says what is in the way; the store logged
		// why it could not go.
		var rem *store.RemainsError
		if errors.As(err, &rem) {
			err = rem
		}
		writeError(w, 409, err.Error())
	case errors.Is(err, store.ErrLocked):
		// A lock placed while the request was on its way (a replace commit,
		// a delete): the gate let it in, the store held the line.
		writeError(w, 403, store.LockedMessage(nil))
	case errors.Is(err, store.ErrFollower):
		// The write barrier refused or cut the write: this node turned
		// cluster follower (a planned switchover) while the request was on
		// its way. The write it refused changed nothing, but those the
		// request made before it stay (msgFollower). The cluster gate's
		// answer (503, Retry-After, no-store); a request sent again reaches
		// the new writer through the gate. WebDAV answers with the gate's
		// page (webdavfs.go). An expected end of a switchover, not an error.
		// A single instance's store never turns follower.
		slog.Info("a write was refused: this node turned cluster follower while it ran")
		w.Header().Set("Retry-After", strconv.Itoa(gateRetryAfter))
		w.Header().Set("Cache-Control", "no-store")
		writeError(w, http.StatusServiceUnavailable, msgFollower)
	default:
		slog.Error("internal error", "err", err)
		writeError(w, 500, "internal error")
	}
}

// unreadableMessage says what to do about a store.ErrUnreadable, whose own
// text names the folder. The file list deletes a closed folder as a whole
// (deleteFile), but not one that is nested too deep, and not the site's own.
func unreadableMessage(err error) string {
	if store.OwnFolder(err) {
		return err.Error() + ownFolderHelp
	}
	if errors.Is(err, fsx.ErrTooDeep) {
		return err.Error() + ". It is nested too deep. Replace all files, or let the app that made it remove it."
	}
	return err.Error() + ". Delete it in the file list, or replace all files."
}

// ownFolderHelp says what becomes of a site whose own content folder cannot
// be read: the sweep opens it, not to visitors though (store.ReopenContent).
const ownFolderHelp = ". It is the site's own folder. Sitebin makes it readable again by itself within a few minutes, if it may; if not, ask the operator of this instance. Visitors see the site once you open it to them on its edit page."

// readOnlyHelp says what to do about a folder that is not Sitebin's own.
const readOnlyHelp = ". Its permissions are not Sitebin's to set; ask the operator of this instance."

// readOnlyMessage does the same for a store.ErrReadOnly.
func readOnlyMessage(err error) string { return err.Error() + readOnlyHelp }

// standing is what an account is to a site: nothing, its owner, or an admin
// the owner shared it with. An admin may do everything the owner may with the
// site, except the owner-only actions (refuseUnlessOwner).
type standing int

const (
	standNone standing = iota
	standOwner
	standAdmin
)

// role is the standing as the actor records it and the payloads name it;
// standNone has none (the caller then authenticated otherwise, if at all).
func (s standing) role() string {
	switch s {
	case standOwner:
		return roleOwner
	case standAdmin:
		return roleAdmin
	}
	return ""
}

// accountStanding is what accountID is to site — the ONE rule by which the
// core's access gates compare an account with a site: tokenAccount (an
// account token, on the JSON API and the Git endpoint), sessionStanding (a
// browser session on the edit page), MCP's openSiteAs (the connection's
// account) and gitAuth's OAuth branch. None of them compares an account with
// the owner or the admins itself, and nothing else may treat an account as
// standing on a site.
//
//   - Owner: the site's OwnerAccountID. An anonymous site (no owner) has
//     nobody standing on it.
//   - Admin: an account the site's meta lists as a live admin
//     (store.Meta.LiveAdmin: no end date, or one still ahead) while the
//     extension's SharingAllowed is true for BOTH the owner and that
//     account, and the owner is not the operator (ext.OperatorAccounts, when
//     the provider has it, asked only after the meta lists the account). The
//     operator account as an ADMIN of someone else's site stands as any other.
//     Without a provider implementing ext.SharingAccounts there is no admin
//     standing at all.
//
// The error is errSharingUnknown, and only that: a listed admin whose plan
// (or whose owner's plan) could not be asked. It refuses this one request —
// every gate answers it as such (503 on the API, a tool error on MCP, a
// readable refusal on Git, never the password prompt) — and changes nothing
// stored: the share stays. The standing returned with it is standNone, so a
// caller that only reads the standing can never let it in.
//
// The plan is asked only for an account the meta lists, so an owner, a
// stranger and every site nobody shares cost no lookup.
//
// Attribution follows the standing a gate found, never a second comparison:
// the actor's role (editAuth, gitAuth, mcpActor from openSiteAs, an upload
// token's issuer). The enterprise dashboard's provider.owns (ee/provider.go)
// is the extension's own decision over the account's own site list.
func (a *API) accountStanding(site *store.Site, accountID string) (standing, error) {
	return a.standingWith(site, accountID, nil)
}

// standingWith is accountStanding with the plan answers memoized in plans
// for the length of one request (list_sites asks for many sites of the same
// owners); nil asks the extension every time.
func (a *API) standingWith(site *store.Site, accountID string, plans planCache) (standing, error) {
	m := site.Meta
	if accountID == "" || m.OwnerAccountID == "" {
		return standNone, nil
	}
	if accountID == m.OwnerAccountID {
		return standOwner, nil
	}
	if !m.LiveAdmin(accountID, time.Now()) {
		return standNone, nil
	}
	sa, ok := sharingProvider()
	if !ok {
		return standNone, nil
	}
	// An operator-owned site carries the operator's exemptions (operator
	// zones, no scanner lock); an admin there would borrow them. Keyed on
	// the OWNER only: the operator as an admin elsewhere lends nothing.
	if op, ok := sa.(ext.OperatorAccounts); ok && op.IsOperator(m.OwnerAccountID) {
		return standNone, nil
	}
	for _, id := range []string{m.OwnerAccountID, accountID} {
		allowed, err := plans.sharingAllowed(sa, id)
		if err != nil {
			if a.sharingWarn.Allow(id) {
				a.log.Warn("sharing: plan unknown, admin standing refused for this request", "id", site.ViewID, "account", id, "err", err)
			}
			return standNone, errSharingUnknown
		}
		if !allowed {
			return standNone, nil
		}
	}
	return standAdmin, nil
}

// msgSharingUnknown answers a request refused only because a sharing plan
// could not be asked.
const msgSharingUnknown = "could not check the sharing plan; try again"

// errSharingUnknown is accountStanding's one error. An apiError, so the API
// (respondErr: 503) and MCP (mcpError) answer it without restating it.
var errSharingUnknown = &apiError{http.StatusServiceUnavailable, msgSharingUnknown}

// planCache memoizes SharingAllowed answers, errors included, for one
// request. A nil planCache memoizes nothing.
type planCache map[string]planAnswer

type planAnswer struct {
	ok  bool
	err error
}

func (c planCache) sharingAllowed(sa ext.SharingAccounts, id string) (bool, error) {
	if c == nil {
		return sa.SharingAllowed(id)
	}
	if ans, ok := c[id]; ok {
		return ans.ok, ans.err
	}
	ok, err := sa.SharingAllowed(id)
	c[id] = planAnswer{ok, err}
	return ok, err
}

// sharingProvider returns the extension's sharing answers, when there is a
// provider with accounts enabled that has them.
func sharingProvider() (ext.SharingAccounts, bool) {
	p, ok := ext.Get()
	if !ok || !p.AccountsEnabled() {
		return nil, false
	}
	sa, ok := p.(ext.SharingAccounts)
	return sa, ok
}

// tokenAccount resolves the request's account API token (Authorization:
// Bearer) to the account it acts for and that account's standing on site
// (accountStanding); standNone, with no account, when it has none, and
// accountStanding's errSharingUnknown when that could not be decided. The check
// lives here, in the core, because the core is the side that holds the site's
// metadata; the extension only says which account the token belongs to.
//
// An OAuth access token never counts, whatever the extension hands back. Its
// audience is the MCP resource, and the JSON API has no scope check to hold
// it to what it was granted: honoured here, a read-only grant could overwrite
// and delete sites. MCP reads its OAuth credentials in mcpOps.Authenticate and
// the Git endpoint in gitAuth's own OAuth branch, never through this.
func (a *API) tokenAccount(r *http.Request, site *store.Site) (string, standing, error) {
	cred, ok := bearerCredential(r)
	if !ok || cred.OAuth {
		return "", standNone, nil
	}
	st, err := a.accountStanding(site, cred.AccountID)
	if st == standNone {
		return "", standNone, err
	}
	return cred.AccountID, st, nil
}

// bearerCredential asks the extension what the request's bearer is. Without a
// provider nothing is a credential.
func bearerCredential(r *http.Request) (ext.Credential, bool) {
	p, ok := ext.Get()
	if !ok {
		return ext.Credential{}, false
	}
	return p.BearerCredential(r)
}

// sessionHeader marks a request from Sitebin's own edit page that asks for
// the browser's account session to be honoured. See sessionStanding.
const sessionHeader = "X-Sitebin-Session"

// sessionStanding resolves the request's browser session to its account and
// that account's standing on site (accountStanding) — the standing an account
// token has, reached from the owner's or an admin's own browser; standNone,
// with no account, when it has none, and accountStanding's errSharingUnknown
// when that could not be decided.
//
// THIS IS A SECURITY BOUNDARY, unlike fromOwnBrowser. A cookie rides along on
// any request the browser makes, where an edit password or a bearer token
// never does, so the session is honoured only on a request carrying
// sessionHeader: a page on another origin cannot add a custom header without
// a CORS preflight, and no per-site route answers one. SameSite=Lax alone
// would not do — the marketing apex serves uploaded content and is same-site
// with the app — so a Sec-Fetch-Site the browser did send must also say
// same-origin. Never relax this into fromOwnBrowser's forgeable heuristics.
func (a *API) sessionStanding(r *http.Request, site *store.Site) (string, standing, error) {
	if r.Header.Get(sessionHeader) != "1" {
		return "", standNone, nil
	}
	if s := r.Header.Get("Sec-Fetch-Site"); s != "" && s != "same-origin" {
		return "", standNone, nil
	}
	sa, ok := a.sessionProvider()
	if !ok {
		return "", standNone, nil
	}
	id, ok := sa.SessionAccount(r)
	if !ok {
		return "", standNone, nil
	}
	st, err := a.accountStanding(site, id)
	if st == standNone {
		return "", standNone, err
	}
	return id, st, nil
}

// sessionProvider returns the extension's session lookup, when there is a
// provider with accounts enabled that has one.
func (a *API) sessionProvider() (ext.SessionAccounts, bool) {
	p, ok := ext.Get()
	if !ok || !p.AccountsEnabled() {
		return nil, false
	}
	sa, ok := p.(ext.SessionAccounts)
	return sa, ok
}

// withEditAuth authenticates edit operations: the edit id in the path plus
// the edit password from X-Edit-Password (or Basic auth), rate limited and
// cached to keep Argon2 work off the hot path.
//
// A locked site is refused with 403 once the caller has authenticated —
// whichever credential it used — so every per-site route is frozen by the
// lock without restating the rule in each handler.
func (a *API) withEditAuth(next func(http.ResponseWriter, *http.Request, *store.Site)) http.HandlerFunc {
	return a.editAuth(next, false)
}

// withEditAuthEvenLocked is withEditAuth for the reads that answer a locked
// site: GET /api/sites/{editID}, the edit page's load, which is how the owner
// learns about the lock (its payload then carries no file list), and the
// analytics state, which carries no record. And for the delete, which refuses
// a locked site itself and goes on with one whose delete is not finished.
func (a *API) withEditAuthEvenLocked(next func(http.ResponseWriter, *http.Request, *store.Site)) http.HandlerFunc {
	return a.editAuth(next, true)
}

func (a *API) editAuth(next func(http.ResponseWriter, *http.Request, *store.Site), showLocked bool) http.HandlerFunc {
	if !showLocked {
		handler := next
		next = func(w http.ResponseWriter, r *http.Request, site *store.Site) {
			if refuseLocked(w, site, a.actorOf(r)) {
				return
			}
			handler(w, r, site)
		}
	}
	return func(w http.ResponseWriter, r *http.Request) {
		// An upload token opens exactly one route, which withUploadAuth
		// guards. Everywhere else it is refused before any password work, so
		// it neither burns the rate limit nor reads as a wrong password.
		if uploadCredential(r) != "" {
			writeError(w, 403, msgUploadTokenOnlyUploads)
			return
		}
		editID := r.PathValue("editID")
		site, err := a.st.ByEditID(editID)
		if err != nil {
			storeError(w, err)
			return
		}
		// An account API token stands in for the edit password on sites that
		// account owns or administers. That is the whole point of tokens: a
		// script should not have to carry one secret per site to manage the
		// sites it created. The actor carries the standing as its role, which
		// is what refuseUnlessOwner and payloadFor read.
		// A plan that could not be asked refuses the request (503), never
		// falls through to a weaker credential or the password prompt.
		account, st, err := a.tokenAccount(r, site)
		if err != nil {
			respondErr(w, err)
			return
		}
		if st != standNone {
			act := actor{surface: a.apiSurface(r), auth: provenance.AuthToken, account: account, role: st.role()}
			requireStanding(site, act)
			next(w, withActor(r, act), site)
			return
		}
		// The owner or an admin, signed in, on Sitebin's own edit page: the
		// same standing, through the browser session. It is asked before the
		// edit password the page may send beside it, so a signed-in admin who
		// also holds the password is still an admin.
		account, st, err = a.sessionStanding(r, site)
		if err != nil {
			respondErr(w, err)
			return
		}
		if st != standNone {
			act := actor{surface: a.apiSurface(r), auth: provenance.AuthSession, account: account, role: st.role()}
			requireStanding(site, act)
			next(w, withActor(r, act), site)
			return
		}
		pw := r.Header.Get("X-Edit-Password")
		if pw == "" {
			if _, p, ok := r.BasicAuth(); ok {
				pw = p
			}
		}
		if pw == "" {
			body := map[string]string{"error": "edit password required (X-Edit-Password header), or an account API token as Authorization: Bearer"}
			// Where accounts sign in, the edit page offers that instead of
			// the password: the owner's session opens the site.
			if _, ok := a.sessionProvider(); ok {
				body["account_url"] = a.apiAccountHint()
			}
			writeJSON(w, 401, body)
			return
		}
		switch a.verifyEdit(r, site, pw) {
		case verifyOK:
			// The API is an account feature. An anonymous site keeps its claim
			// ticket and its edit page; it just cannot be scripted.
			if !a.apiAllowedFor(site, r) {
				writeError(w, 403, "this site was created without an account, so it has no API — create it while signed in at "+a.apiAccountHint()+" to script it")
				return
			}
			act := actor{surface: a.apiSurface(r), auth: provenance.AuthPassword, role: rolePassword}
			requireStanding(site, act)
			next(w, withActor(r, act), site)
		case verifyThrottled:
			writeError(w, 429, "too many password attempts, slow down")
		default:
			writeError(w, 401, "wrong edit password")
		}
	}
}

// errStandingGone refuses a change whose caller lost the site after the gate
// let the request in.
var errStandingGone = &apiError{http.StatusForbidden, "you no longer manage this site, so this was not applied"}

// standingHolds reports whether the standing act was let in with, on a site
// whose meta.json was was, still holds with now:
//   - an owner: the site still has that owner;
//   - an admin: the site has the same owner, and still lists the admin with
//     no end date or one ahead (store.Meta.LiveAdmin);
//   - the edit password: its hash has not changed (a rotation, a transfer).
//
// It reads meta.json only. The plan's half of an admin's standing
// (SharingAllowed) was asked at the gate, and nothing that holds the site
// lock may wait for a plan lookup.
func standingHolds(act actor, was, now store.Meta) bool {
	switch act.role {
	case roleOwner:
		return act.account != "" && now.OwnerAccountID == act.account
	case roleAdmin:
		return now.OwnerAccountID == was.OwnerAccountID && now.LiveAdmin(act.account, time.Now())
	case rolePassword:
		return now.EditPasswordHash == was.EditPasswordHash
	}
	return false
}

// requireStanding binds the request's changes to the standing its gate found
// (store.Site.Require). Every gate that hands a site to a writer calls it.
func requireStanding(site *store.Site, act actor) {
	was := site.Meta
	site.Require(func(now store.Meta) error {
		if !standingHolds(act, was, now) {
			return errStandingGone
		}
		return nil
	})
}

type verifyResult int

const (
	verifyOK verifyResult = iota
	verifyFailed
	verifyThrottled
)

// verifyEdit checks an edit password with rate limiting and caching. Callers
// render their own error responses (JSON for the API, Basic challenge for
// WebDAV).
func (a *API) verifyEdit(r *http.Request, site *store.Site, pw string) verifyResult {
	return a.verifyEditIP(clientIP(r), site, pw)
}

// verifyEditIP is verifyEdit keyed by a client IP string (used by non-HTTP
// callers such as the FTP server).
func (a *API) verifyEditIP(clientIP string, site *store.Site, pw string) verifyResult {
	// An upload token is never an edit password; refusing it here keeps it
	// from spending the password rate limits on any surface — API, WebDAV,
	// FTP, MCP.
	if strings.HasPrefix(pw, ids.UploadTokenPrefix) {
		return verifyFailed
	}
	// The entry is bound to the hash it was checked against: a reader of a
	// newer hash (a transfer, a rotation) never matches an entry made against
	// the old one, and a late Put against a stale site object never matches a
	// later read. The EditID prefix stays, so Drop(EditID + ":") still works.
	sum := sha256.Sum256([]byte(site.Meta.EditPasswordHash + "|" + pw)) // the hash holds no "|", so the join is unambiguous
	cacheKey := site.EditID + ":" + hex.EncodeToString(sum[:])
	if a.verifyCache.Check(cacheKey) {
		return verifyOK
	}
	if !a.authLimiter.Allow(clientNet(clientIP)+"|"+site.EditID) || !a.targetLimiter.Allow(site.EditID) {
		return verifyThrottled
	}
	if !auth.VerifyPassword(site.Meta.EditPasswordHash, pw) {
		return verifyFailed
	}
	a.verifyCache.Put(cacheKey)
	return verifyOK
}
