// Command sitebin is the Sitebin backend and all-in-one entrypoint.
//
//	sitebin run          backend + cleanup + supervised Caddy
//	sitebin caddyfile    print the generated Caddyfile and exit
//	sitebin cleanup      run one cleanup sweep and exit
//	sitebin healthcheck  probe the internal health endpoint (container HEALTHCHECK)
//	sitebin list         list all sites (operator)
//	sitebin reports      list filed abuse reports (operator)
//	sitebin provenance <id|domain|ip|cidr>  a site's trail, or every site seen from an address
//	sitebin lock <id|domain> [reason…]    lock a site: served to nobody, frozen, kept as evidence
//	sitebin unlock <id|domain>            lift a lock
//	sitebin hold <id|domain>              evidence hold on a locked site: a case is open, keep it past the lock retention
//	sitebin unhold <id|domain>            release the evidence hold
//	sitebin delete [--force] <id|domain>  operator takedown of a site (--force for a locked one)
//	sitebin scan <id|domain>|--all [--lock]  run the abuse rules over sites on disk
//	sitebin analytics import-umami <view-id> <events.jsonl> [--reports <file>] [--until <RFC3339>]
//	                            import a site's Umami history through the running server
//	sitebin backup [file]       write a tar.gz of the data dir; exit code 3 when it is written
//	                            but lacks the files of a site, 1 when there is none
//	sitebin restore <file>      restore the data dir from a backup; exit code 3 when something
//	                            of a site could not be written, 1 when it stopped
//	sitebin databases dump      write a dump of every container project's database into the data dir,
//	                            for a backup another tool makes of it (Enterprise)
//	sitebin databases clear     remove those dumps, once that tool has read the data dir
//	sitebin cluster …           cluster mode (Enterprise)
//
// On a cluster follower the writing commands (writingCommand) refuse before
// they touch anything, and the reading ones open the store read-only; on
// the writer the writing ones hand what they changed to the running server
// (runWriting).
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ittrail/sitebin.io/internal/analytics"
	"github.com/ittrail/sitebin.io/internal/caddygen"
	"github.com/ittrail/sitebin.io/internal/cleanup"
	"github.com/ittrail/sitebin.io/internal/config"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/ftp"
	"github.com/ittrail/sitebin.io/internal/httpapi"
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/supervisor"
	"github.com/ittrail/sitebin.io/internal/termtext"
	"github.com/ittrail/sitebin.io/web"
)

func main() {
	cmd := "run"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	switch cmd {
	case "run":
		if err := serve(); err != nil {
			lvl, msg := exitLog(err)
			slog.Log(context.Background(), lvl, msg, "err", err)
			os.Exit(1)
		}
	case "caddyfile":
		cfg := mustConfig()
		fmt.Print(caddygen.Generate(cfg))
	case "cleanup":
		os.Exit(runWriting(cmd, func(w ext.CLIWrites) error {
			n, err := sweepOnce(mustConfig(), w, time.Now())
			if err != nil {
				return err
			}
			fmt.Printf("removed %d site(s): expired, or locked past the lock retention\n", n)
			return nil
		}))
	case "healthcheck":
		cfg := mustConfig()
		if err := healthcheck(cfg); err != nil {
			complain("unhealthy:", err)
			os.Exit(1)
		}
		fmt.Println("ok")
	case "delete":
		force, args := forceFlag(os.Args[2:])
		if len(args) != 1 {
			fmt.Fprintln(os.Stderr, "usage: sitebin delete [--force] <view-id|edit-id|domain>")
			os.Exit(2)
		}
		os.Exit(runWriting(cmd, func(w ext.CLIWrites) error {
			return deleteSite(writeStore(mustConfig(), w), os.Stdout, args[0], force)
		}))
	case "lock":
		if len(os.Args) < 3 {
			fmt.Fprintln(os.Stderr, "usage: sitebin lock <view-id|edit-id|domain> [reason…]")
			os.Exit(2)
		}
		os.Exit(runWriting(cmd, func(w ext.CLIWrites) error {
			return lockSite(writeStore(mustConfig(), w), os.Stdout, os.Args[2], strings.Join(os.Args[3:], " "))
		}))
	case "unlock":
		if len(os.Args) != 3 {
			fmt.Fprintln(os.Stderr, "usage: sitebin unlock <view-id|edit-id|domain>")
			os.Exit(2)
		}
		os.Exit(runWriting(cmd, func(w ext.CLIWrites) error {
			return unlockSite(writeStore(mustConfig(), w), os.Stdout, os.Args[2])
		}))
	case "hold", "unhold":
		if len(os.Args) != 3 {
			fmt.Fprintf(os.Stderr, "usage: sitebin %s <view-id|edit-id|domain>\n", cmd)
			os.Exit(2)
		}
		os.Exit(runWriting(cmd, func(w ext.CLIWrites) error {
			return holdSite(writeStore(mustConfig(), w), os.Stdout, os.Args[2], cmd == "hold", time.Now())
		}))
	case "scan":
		all, key := false, ""
		for _, a := range os.Args[2:] {
			switch a {
			case "--all":
				all = true
			case "--lock": // writingCommand: it records and holds
			default:
				key = a
			}
		}
		if all == (key != "") {
			fmt.Fprintln(os.Stderr, "usage: sitebin scan <view-id|edit-id|domain> [--lock]")
			fmt.Fprintln(os.Stderr, "       sitebin scan --all [--lock]")
			os.Exit(2)
		}
		if writingCommand(cmd, os.Args[2:]) {
			os.Exit(runWriting(cmd, func(w ext.CLIWrites) error {
				return scanSites(writeStore(mustConfig(), w), os.Stdout, key, all, true)
			}))
		}
		if err := scanSites(readStore(mustConfig()), os.Stdout, key, all, false); err != nil {
			complain("scan failed:", err)
			os.Exit(1)
		}
	case "analytics":
		args, err := parseImportUmami(os.Args[2:])
		if err != nil {
			complain("", err)
			fmt.Fprintln(os.Stderr, importUmamiUsage)
			os.Exit(2)
		}
		if err := importUmami(internalURL(mustConfig().InternalAddr), args, os.Stdout); err != nil {
			complain("import failed:", err)
			os.Exit(1)
		}
	case "list":
		if err := listSites(readStore(mustConfig()), os.Stdout); err != nil {
			complain("list failed:", err)
			os.Exit(1)
		}
	case "provenance":
		if len(os.Args) != 3 {
			fmt.Fprintln(os.Stderr, "usage: sitebin provenance <view-id|edit-id|domain|ip|cidr>")
			os.Exit(2)
		}
		if err := showProvenance(readStore(mustConfig()), os.Stdout, os.Args[2]); err != nil {
			complain("provenance failed:", err)
			os.Exit(1)
		}
	case "reports":
		if err := listReports(readStore(mustConfig()), os.Stdout); err != nil {
			complain("reports failed:", err)
			os.Exit(1)
		}
	case "backup":
		out := ""
		if len(os.Args) > 2 {
			out = os.Args[2]
		}
		if err := backup(out); err != nil {
			code, what := backupExit(err), "backup failed:"
			if code == 3 {
				what = "backup written, but"
			}
			complain(what, err)
			os.Exit(code)
		}
	case "restore":
		if len(os.Args) < 3 {
			fmt.Fprintln(os.Stderr, "usage: sitebin restore <backup.tar.gz>")
			os.Exit(2)
		}
		if err := restore(os.Args[2]); err != nil {
			code, what := backupExit(err), "restore failed:"
			if code == 3 {
				what = "restored, but"
			}
			complain(what, err)
			os.Exit(code)
		}
	case "databases":
		if err := databases(os.Args[2:], os.Stderr); errors.Is(err, ext.ErrUsage) {
			fmt.Fprintln(os.Stderr, databasesUsage)
			os.Exit(2)
		} else if err != nil {
			complain("databases failed:", err)
			os.Exit(1)
		}
	case "agent":
		if err := runAgent(os.Args[2:]); err != nil {
			complain("agent:", err)
			os.Exit(1)
		}
	case "version", "--version", "-v":
		fmt.Printf("sitebin %s (%s edition%s)\n", version, edition, editionDetail())
	default:
		if c, ok := extCommand(cmd); ok {
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			env := ext.CommandEnv{
				// Like backup and restore: a cluster command (role, id) must
				// not fail on unrelated server configuration.
				DataDir: dataDirFromEnv(),
				Getenv:  os.Getenv,
				Stdin:   os.Stdin,
				Stdout:  os.Stdout,
				Stderr:  os.Stderr,
			}
			code := runExtCommand(ctx, cmd, c, env, os.Args[2:])
			stop()
			os.Exit(code)
		}
		if hint := communityHint(cmd); hint != "" {
			fmt.Fprintln(os.Stderr, hint)
		} else {
			fmt.Fprintf(os.Stderr, "unknown command %q\n", cmd)
		}
		os.Exit(2)
	}
}

var version = "dev" // set via -ldflags at build time

func mustConfig() config.Config {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		complain("configuration error:", err)
		os.Exit(1)
	}
	return cfg
}

// sweepOptions are the cleanup sweep's analytics settings, with the salt
// store visitor ids are hashed with.
func sweepOptions(cfg config.Config, salts *analytics.Salts) cleanup.Options {
	return cleanup.Options{
		AnalyticsRetentionDays: cfg.AnalyticsRetentionDays,
		AnalyticsTimezone:      cfg.AnalyticsTimezone,
		AnalyticsSalts:         salts,
	}
}

// sweepGate is the sweep's writer gate in a cluster: the node's own Writer
// (ext.ClusterWriter), asked on every tick, so that only the writer of the
// current epoch sweeps and a writer handing over does not. nil without a
// node, or with a node that offers no gate: the sweep runs as ever.
func sweepGate(node ext.ClusterNode) func() bool {
	if node == nil {
		return nil
	}
	cw, ok := node.(ext.ClusterWriter)
	if !ok {
		return nil
	}
	return cw.Writer
}

// roleChangedLine is what a run that ended because the node's role changed
// logs: it ends on purpose, and only a restart policy starts it again.
const roleChangedLine = "cluster: this node's role changed; it ends to start again (needs a restart policy such as unless-stopped)"

// exitLog is how the run's end is logged: a role change
// (ext.ErrRoleChanged) at WARN with the line that says what starts the node
// again, anything else at ERROR as "fatal". Both exit 1.
func exitLog(err error) (level slog.Level, msg string) {
	if errors.Is(err, ext.ErrRoleChanged) {
		return slog.LevelWarn, roleChangedLine
	}
	return slog.LevelError, "fatal"
}

func mustStore(cfg config.Config) *store.Store {
	st, err := store.New(cfg.DataDir, cfg.BaseDomain, cfg.MaxSiteBytes, cfg.MaxFiles)
	if err != nil {
		complain("data dir error:", err)
		os.Exit(1)
	}
	configureStore(st, cfg)
	return st
}

// writeStore is mustStore for a writing command, which runWriting has
// already let through: the store tells w.Observe every core unit it changes,
// and asks w.Check before every write, so the command stops writing once its
// node is no longer the writer (both nil on a single instance).
func writeStore(cfg config.Config, w ext.CLIWrites) *store.Store {
	st := mustStore(cfg)
	st.OnUnitChanged(w.Observe)
	st.SetWriteCheck(w.Check)
	return st
}

// readStore opens the store for a command that only reads: list,
// provenance, reports, and scan without --lock. Where the CLI write gate
// refuses writes (a cluster follower, or cluster files it cannot read), the
// store opens in follower mode, which creates nothing: store.New would make
// the index folders a follower's copy lacks (its applier makes a folder only
// as the parent of an entry), and a follower's only writer is the applier.
// Elsewhere it is mustStore, as before cluster mode.
//
// On the writer the gate's CLI lock is held while the store opens and
// released (Finish, with nothing heard) before the command reads.
func readStore(cfg config.Config) *store.Store {
	if w, err := cliWrites(cfg.DataDir); err == nil {
		st := mustStore(cfg)
		if w.Finish != nil {
			if err := w.Finish(); err != nil {
				fmt.Fprintf(os.Stderr, "warning: %v\n", err)
			}
		}
		return st
	}
	st, err := store.NewFollower(cfg.DataDir, cfg.BaseDomain, cfg.MaxSiteBytes, cfg.MaxFiles)
	if err != nil {
		complain("data dir error:", err)
		os.Exit(1)
	}
	configureStore(st, cfg)
	return st
}

// finishWarning is what a writing command says when it could not hand its
// changes to the running writer. Nothing is undone: replication's
// reconciliation finds them all the same.
const finishWarning = "the change is made; the cluster's followers pick it up at their next reconciliation"

// gated runs one writing command behind the cluster's CLI write gate, which
// reads the role from dataDir's cluster files:
//
//   - the gate asks first, before anything opens or touches dataDir, and its
//     refusal (a follower, or cluster files it cannot read) is the result:
//     run never runs;
//   - run gets the gate's CLIWrites (every field nil on a single instance):
//     Observe to hear every unit it changes, Check for its store to ask
//     before every write (writeStore);
//   - Finish then hands what was heard to the running writer, also after a
//     failed run, whose partial change is a change too, and releases the
//     node's CLI lock. A Finish error only warns on warn: the change is never
//     undone, and the result stays run's.
func gated(dataDir string, warn io.Writer, run func(w ext.CLIWrites) error) error {
	w, err := cliWrites(dataDir)
	if err != nil {
		return err
	}
	err = run(w)
	if w.Finish != nil {
		if ferr := w.Finish(); ferr != nil {
			fmt.Fprintf(warn, "warning: %s (%v)\n", finishWarning, ferr)
		}
	}
	return err
}

// runWriting is gated for a writing command of the switch, on the data
// folder SITEBIN_DATA_DIR names (else /data, as config.Load reads it): the
// gate comes before the configuration and the store. It prints a refusal or
// a failure as "<cmd> failed: …" and returns the exit code. backup and
// restore are gated by their own entry functions, as they read nothing but
// that folder.
func runWriting(cmd string, run func(w ext.CLIWrites) error) int {
	if err := gated(dataDirFromEnv(), os.Stderr, run); err != nil {
		complain(cmd+" failed:", err)
		return 1
	}
	return 0
}

// sweepOnce is `sitebin cleanup`: one sweep, with the store and the salts
// telling w.Observe what they change, and the store asking w.Check.
//
// No git collection here: this one-shot runs apart from a serving process,
// whose push registry it cannot see, so a gc could race a push or a delete.
// The serving process collects in cleanup.Run. The analytics retention and
// the salts' end apply here as there. The enterprise extension is not
// running here either (Init would start its loops and register with the
// stack): an owned site's plan is unknown, so it is kept, never deleted or
// restamped.
func sweepOnce(cfg config.Config, w ext.CLIWrites, now time.Time) (int, error) {
	st := writeStore(cfg, w)
	salts := analytics.NewSalts(cfg.DataDir)
	if w.Observe != nil {
		salts.OnChange(func() { w.Observe(store.UnitSalts, true) })
	}
	return cleanup.Sweep(st, now, sweepOptions(cfg, salts))
}

// clusterNode is the node the serving gate asks: the provider's, when it is
// an ext.ClusterProvider whose Boot started one; nil otherwise (a single
// instance, whose handlers stay exactly as they were).
func clusterNode(p ext.Provider) ext.ClusterNode {
	cp, ok := p.(ext.ClusterProvider)
	if !ok {
		return nil
	}
	return cp.Cluster()
}

// serve runs the backend, the cleanup sweep and a supervised Caddy child:
// the one shape Sitebin ships in. A cluster follower runs the same backend
// and Caddy over a read-only store, with the salts prune and its hits queue
// as its jobs (prepareData, loopsFor). Every cluster node also listens on
// the forward listener and runs the cluster Caddyfile, whose storage module
// reaches the backend with the storage token Caddy alone is handed
// (listenersFor, openEdge, caddyEnv), and its health listener says it takes
// visitors only once that Caddy listens (awaitEdge). A signal is a planned
// end: a cluster node leaves the rotation and finishes what is open first
// (leaveRotation); everything else ends the run at once.
func serve() error {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, nil)))
	cfg := mustConfig()
	// asked ends with the signal, ctx with the run: Caddy and the cluster
	// node run on ctx, so that a planned end can let them finish first
	// (leaveRotation). Until this run is up, the signal is its end.
	asked, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, end := context.WithCancel(context.Background())
	defer end()
	up := context.AfterFunc(asked, end)
	// The extension acts first: before the store, .secret or any listener.
	if err := bootExtension(ctx, cfg.DataDir); err != nil {
		return err
	}
	if asked.Err() != nil { // a Boot that blocked until the signal started nothing else
		return nil
	}
	// A cluster node, when Boot started one; nil on a single instance. A
	// follower's store opens in follower mode here, before anything else.
	cb := clusterBooter()
	clustered := cb != nil
	st, secret, err := prepareData(cfg, cb)
	if err != nil {
		return err
	}

	// Where the backend listens (listenersFor): on loopback unless the
	// operator chose other addresses, and on a cluster node the forward
	// listener besides. Everything built from cfg below sees the same two.
	lis := listenersFor(cfg, clustered)
	cfg.PublicAddr, cfg.InternalAddr = lis.Public, lis.Internal

	// Session origins and the front door ride on cross-origin embedding, an
	// enterprise feature: the community build warns once and ignores them,
	// before the server is built from cfg.
	if p, ok := ext.Get(); (cfg.FrontDoor || len(cfg.SessionOrigins) > 0) && (!ok || !p.EmbedOriginsAllowed()) {
		slog.Warn("SITEBIN_FRONT_DOOR / SITEBIN_SESSION_ORIGINS are set, but they need cross-origin embedding, an enterprise feature; ignoring them in this edition")
		cfg.FrontDoor = false
		cfg.SessionOrigins = nil
	}
	httpapi.Version = version // reported to MCP clients at initialize
	api, err := httpapi.New(cfg, st, secret, web.Assets)
	if err != nil {
		return err
	}
	if cb != nil {
		// A follower makes no salt and writes no day summary; it reads the
		// writer's. The store's mode decides, so a demoted writer follows.
		// Without a node the store is never a follower, and neither is set.
		api.AnalyticsSalts().SetReadOnly(st.Follower)
		api.AnalyticsEngine().SetReadOnly(st.Follower)
	}

	// Initialize the premium extension when this is an enterprise build with a
	// provider registered; the community build has none and stays fully open.
	// The host carries the API, which a cluster writer's provider takes
	// followers' statistics through (ext.HitsHost) from Init on.
	var node ext.ClusterNode // nil: a single instance
	if p, ok := ext.Get(); ok {
		if err := p.Init(newExtHost(cfg, secret, st, api)); err != nil {
			return fmt.Errorf("init %s extension: %w", p.Name(), err)
		}
		// The serving gate asks the node, when Boot started one, before the
		// listeners' handlers are built below.
		if node = clusterNode(p); node != nil {
			api.SetCluster(node)
		}
		if err := cfg.CheckFrontDoor(p.EmbedOriginsAllowed(), p.AccountsEnabled()); err != nil {
			return err
		}
		if msg := cfg.SessionOriginsWarning(p.AccountsEnabled()); msg != "" {
			slog.Warn(msg)
		}
		slog.Info("extension active", "name", p.Name(), "version", p.Version(),
			"accounts_enabled", p.AccountsEnabled())
	}
	// Who the operator is, for operator zones. Only a running server wires
	// it: the one-shot cleanup command leaves it unset, and an unanswerable
	// check changes no domain.
	st.SetOperatorCheck(func(owner string) bool {
		p, ok := ext.Get()
		if !ok {
			return false
		}
		op, ok := p.(ext.OperatorAccounts)
		return ok && op.IsOperator(owner)
	})
	// Account zones: the plan says how many, and only a running server asks.
	st.SetZoneCheck(func(owner string) (int, error) {
		p, ok := ext.Get()
		if !ok {
			return 0, nil
		}
		za, ok := p.(ext.ZoneAccounts)
		if !ok {
			return 0, nil
		}
		return za.ZonesAllowed(owner)
	})
	st.SetZoneNamesPerHour(cfg.ZoneNamesPerHour)
	if len(cfg.OperatorDomains) > 0 {
		slog.Info("operator zones", "zones", strings.Join(cfg.OperatorDomains, ","))
	}
	// The abuse guard runs on every write whatever is configured; what the
	// operator hears of it depends on these two.
	if rs := st.AbuseRules(); rs != nil {
		slog.Info("abuse guard", "rules", rs.Rules(), "destinations", rs.Destinations(),
			"rules_file", filepath.Join(cfg.DataDir, store.AbuseRulesFile))
	}
	switch {
	case len(cfg.AbuseAlertsTo) == 0:
		slog.Warn("abuse alerts go to nobody: set SITEBIN_ABUSE_ALERTS_TO (or SITEBIN_ADMIN_ACCOUNTS)")
	case cfg.FormsSMTP == nil:
		slog.Warn("abuse alerts are only logged: they are mailed through the SITEBIN_FORMS_SMTP_* mailer, which is not configured")
	default:
		slog.Info("abuse alerts", "to", strings.Join(cfg.AbuseAlertsTo, ","))
	}
	own, err := net.InterfaceAddrs()
	if err != nil {
		slog.Warn("this machine's networks could not be read", "err", err)
	}
	logFormWebhooks(slog.Default(), cfg, os.Environ(), own)
	if cfg.DomainVerification == config.DomainVerifyOff {
		slog.Warn("SITEBIN_DOMAIN_VERIFICATION=off: custom domains are attached without proof of ownership; only safe when every account holder is trusted")
	}
	if msg := cfg.ProxyHTTP3Warning(); msg != "" {
		slog.Warn(msg)
	}
	if p, ok := ext.Get(); len(cfg.EmbedOrigins) > 0 && (!ok || !p.EmbedOriginsAllowed()) {
		slog.Warn("SITEBIN_EMBED_ORIGINS is set, but cross-origin embedding is an enterprise feature; ignoring it in this edition")
	}

	// Before anybody can write. A follower's files are the writer's.
	if !st.Follower() {
		api.FinishModeSwitches()
	}

	// The background jobs: the writer and a single instance run the sweep,
	// the analytics writer and FTP; a follower the salts prune, the prune of
	// its own dumps and its hits queue.
	run := loopsFor(cfg, st.Follower())
	public := newPublicServer(cfg.PublicAddr, api.Public())
	internal := newInternalServer(cfg.InternalAddr, api.Internal())
	errs := make(chan error, 4) // one per listener: public, internal, FTP, forward
	go func() { errs <- fmt.Errorf("public listener: %w", public.ListenAndServe()) }()
	go func() { errs <- fmt.Errorf("internal listener: %w", internal.ListenAndServe()) }()
	if run.Sweep {
		sweep := sweepOptions(cfg, api.AnalyticsSalts())
		sweep.Writer = sweepGate(node) // the writer of the current epoch alone sweeps
		go cleanup.Run(asked, st, cfg.CleanupInterval, api.GitRunner(), sweep)
		// The account storage cap's figures, measured once now; every sweep
		// measures them again, and every write keeps its own site's current.
		// A follower takes no writes and runs no sweep, so nothing would keep
		// its figures current: it measures none (a low figure never refuses).
		go func() {
			if err := st.MeasureAccounts(); err != nil {
				slog.Error("measure account storage", "err", err)
			}
		}()
	}
	if run.SaltsPrune {
		// It needs no contact with the writer: a salt past its two days goes
		// on every node, whatever replication is doing.
		go analytics.RunPrune(asked, api.AnalyticsSalts(), analytics.PruneCheckEvery, time.Now)
	}
	if run.DumpsPrune {
		go cleanup.RunLocalDumps(asked, st, cfg.CleanupInterval)
	}
	// The analytics writer. It stops after the listeners (below), so a page
	// view authz admits while they shut down is still written, and it drains
	// its queue for at most 2 seconds before it returns.
	analyticsCtx, stopAnalytics := context.WithCancel(context.Background())
	defer stopAnalytics()
	var analyticsDone chan struct{} // nil: no writer to wait for
	if run.Recorder {
		analyticsDone = make(chan struct{})
		go func() {
			defer close(analyticsDone)
			api.AnalyticsRecorder().Run(analyticsCtx)
		}()
	}
	// A follower's hits queue: its view counts and analytics lines go to the
	// writer, and only while it runs does the follower queue them. It too
	// stops after the listeners, so a hit admitted while they shut down is
	// still sent, and its last send takes at most 2 seconds.
	hitsCtx, stopHits := context.WithCancel(context.Background())
	defer stopHits()
	var hitsDone chan struct{} // nil: no queue to wait for
	if run.Hits {
		hitsDone = make(chan struct{})
		go func() {
			defer close(hitsDone)
			api.RunHits(hitsCtx)
		}()
	}
	// What authz answered "Site not found" to, and what it could not look
	// up, once a minute. It stops after the listeners too, so its last line
	// covers what was answered while they shut down.
	reportCtx, stopReport := context.WithCancel(context.Background())
	defer stopReport()
	reportDone := make(chan struct{})
	go func() {
		defer close(reportDone)
		api.RunAuthzReport(reportCtx)
	}()

	// Optional FTP server (off by default). Login is the edit UUID + edit
	// password; each session is confined to that site's files.
	var ftpSrv *ftp.Server
	if cfg.FTPEnabled && !run.FTP {
		slog.Info("FTP is not started on a cluster follower: only the writer takes writes")
	}
	if run.FTP {
		ftpSrv, err = ftp.New(cfg, api)
		if err != nil {
			return fmt.Errorf("ftp server: %w", err)
		}
		go func() { errs <- fmt.Errorf("ftp listener: %w", ftpSrv.ListenAndServe()) }()
		scheme := "ftp (plaintext)"
		if cfg.FTPTLSCert != "" {
			scheme = "ftps (TLS)"
		}
		slog.Warn("FTP enabled", "addr", cfg.FTPAddr, "mode", scheme,
			"passive_ports", fmt.Sprintf("%d-%d", cfg.FTPPasvMin, cfg.FTPPasvMax))
	}
	if cfg.MCPEnabled {
		// Worth its own line: with an issuer set, /mcp answers every call
		// that needs an account with a 401 sign-in challenge, and an operator
		// who cannot see that from the log will read those 401s as an outage.
		slog.Info("mcp server enabled", "path", "/mcp",
			"oauth", cfg.MCPOAuthIssuer != "", "issuer", cfg.MCPOAuthIssuer)
	}
	slog.Info("sitebin backend up",
		"base_domain", cfg.BaseDomain, "public", cfg.PublicAddr,
		"internal", cfg.InternalAddr, "data", cfg.DataDir,
		"version", version, "edition", edition)

	// The Caddyfile, and on a cluster node the forward listener, then
	// forwarding turned on (openEdge). Caddy's storage token goes into its
	// environment alone; on a single instance there is none and Caddy's
	// environment is this process's, as it always was.
	caddyfile, forward, err := openEdge(cfg, clustered, lis.Forward, api, errs)
	if err != nil {
		return err
	}
	if forward != nil {
		slog.Info("cluster: forward listener up", "addr", lis.Forward)
	}
	caddy, err := supervisor.StartCaddy(ctx, caddyfile, caddyEnv(api.StorageToken())...)
	if err != nil {
		return fmt.Errorf("start caddy: %w", err)
	}
	slog.Info("caddy started", "caddyfile", caddyfile, "https", !cfg.HTTPOnly)
	// A cluster node's health listener says it takes visitors only once this
	// Caddy listens; a single instance waits for nothing.
	go awaitEdge(asked, node, intakeProbe, edgePollEvery, edgeWaitMax, edgeSlowEvery, slog.Default())

	// The node's end (it left, was removed, or its role changed) ends the
	// run; without a node the channel is nil and never ready.
	var ended <-chan error
	if cb != nil {
		ended = cb.Ended()
	}
	planned := up() // false: the signal came first, and ctx has ended with it
	var runErr error
	select {
	case <-asked.Done():
		slog.Info("shutting down (signal)")
		if planned {
			again := make(chan os.Signal, 1)
			signal.Notify(again, os.Interrupt, syscall.SIGTERM)
			runErr = leaveRotation(node, caddy, again, errs, ended, slog.Default())
			signal.Stop(again)
		}
	case err := <-errs:
		runErr = err
	case err := <-caddy.Done():
		runErr = fmt.Errorf("caddy exited: %w", err)
	case err := <-ended:
		if err == nil {
			err = errors.New("the cluster node ended")
		}
		runErr = err
	}

	stop()
	end() // asks the caddy child and the cluster node to stop via ctx
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	public.Shutdown(shutdownCtx)
	internal.Shutdown(shutdownCtx)
	if forward != nil {
		forward.Shutdown(shutdownCtx)
	}
	if ftpSrv != nil {
		ftpSrv.Stop()
	}
	if cb != nil {
		cb.Drain(5 * time.Second) // the cluster listener's in-flight requests
	}
	// Form webhooks that wait for another attempt get it now. The mails are
	// out, and a delivery that hangs must not take the stop's time from the
	// writers below.
	hooksDone := make(chan struct{})
	go func() {
		defer close(hooksDone)
		api.CloseFormWebhooks(5 * time.Second)
	}()
	stopAnalytics()
	if analyticsDone != nil {
		select { // the analytics writer's last records
		case <-analyticsDone:
		case <-time.After(3 * time.Second):
		}
	}
	stopHits()
	if hitsDone != nil {
		select { // the hits queue's last batch to the writer
		case <-hitsDone:
		case <-time.After(3 * time.Second):
		}
	}
	stopReport()
	select { // the authz report's last line
	case <-reportDone:
	case <-time.After(time.Second):
	}
	<-hooksDone
	select { // give caddy a moment to drain
	case <-caddy.Done():
	case <-time.After(15 * time.Second):
	}
	if runErr != nil && !errors.Is(runErr, http.ErrServerClosed) {
		return runErr
	}
	return nil
}

// newPublicServer is the listener Caddy proxies. Caddy fronts it, but it
// proxies bodies through, so a slow client reaches this server: headers are
// bounded tightly, the body generously — a full-size site over a slow link
// takes minutes — and idle keep-alives are reaped.
func newPublicServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       httpapi.UploadReadTimeout,
		IdleTimeout:       2 * time.Minute,
	}
}

// newInternalServer answers Caddy's own subrequests (authz, tls-check) and
// the healthcheck. Nothing on it is slow, so nothing on it may wait long.
func newInternalServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
}

// newForwardServer is a cluster node's forward listener: Caddy hands it what
// a follower's authz named the writer's (a path view, a container site),
// and it carries the writer's answer back however long it runs — an upload,
// a download, a WebSocket. Headers are bounded and idle keep-alives reaped,
// but there is no whole-request deadline, as on a single instance's Caddy.
func newForwardServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
}

// forwarding is what openEdge needs of the API (*httpapi.API).
type forwarding interface {
	ForwardHandler() http.Handler
	EnableForwarding()
}

// openEdge is the step of serve() right before Caddy starts. It writes this
// node's Caddyfile, <data>/caddy/Caddyfile (caddyfileFor), and returns its
// path. On a cluster node it then opens the forward listener at forwardAddr
// (listenersFor's Forward) and serves the API's ForwardHandler on it,
// reporting the server's end on errs, and only then — the cluster Caddyfile
// written, the forward listener listening — turns forwarding on:
// until then a follower's authz answers 503 NOT_READY for a path
// view and a container site, since the single-instance Caddyfile would serve
// the site's files after an authz that names the forward listener. A single
// instance opens nothing and never turns it on; its forward server is nil.
// A forward address checkForwardAddr refuses is an error before anything
// is written or opened.
func openEdge(cfg config.Config, clustered bool, forwardAddr string, fw forwarding, errs chan<- error) (string, *http.Server, error) {
	if err := checkForwardAddr(clustered, forwardAddr); err != nil {
		return "", nil, err
	}
	caddyDir := filepath.Join(cfg.DataDir, "caddy")
	if err := os.MkdirAll(caddyDir, 0o755); err != nil {
		return "", nil, err
	}
	caddyfile := filepath.Join(caddyDir, "Caddyfile")
	if err := os.WriteFile(caddyfile, []byte(caddyfileFor(cfg, clustered)), 0o644); err != nil {
		return "", nil, err
	}
	if !clustered {
		return caddyfile, nil, nil
	}
	ln, err := net.Listen("tcp", forwardAddr)
	if err != nil {
		return "", nil, fmt.Errorf("forward listener: %w", err)
	}
	forward := newForwardServer(forwardAddr, fw.ForwardHandler())
	go func() { errs <- fmt.Errorf("forward listener: %w", forward.Serve(ln)) }()
	fw.EnableForwarding()
	return caddyfile, forward, nil
}

// How serve() waits for this node's Caddy before the node's health listener
// may say it takes visitors (awaitEdge): a dial of the intake port every
// edgePollEvery for edgeWaitMax, then every edgeSlowEvery until it answers.
const (
	edgePollEvery = 200 * time.Millisecond
	edgeWaitMax   = 60 * time.Second
	edgeSlowEvery = 5 * time.Second
)

// intakeProbe is where awaitEdge dials this node's Caddy: the cluster
// intake port, bound to 127.0.0.1, which on a cluster
// node only Caddy listens on.
const intakeProbe = "127.0.0.1:" + caddygen.IntakePort

// awaitEdge tells a cluster node that its edge runs (ext.EdgeReady) once a
// TCP dial of addr succeeds: until then the node's health listener answers
// 503 on both paths. Caddy provisions its whole
// configuration before its HTTP app binds any server, and then binds every
// server in one pass, the intake's among them (a bind that fails ends
// Caddy, and with it the run), so the intake port answering means the
// configuration loaded and the public ports are bound or about to be. The
// probe sends nothing and closes at once. A wait that runs past max is one
// ERROR, and the node keeps answering 503 while the wait dials on every
// slow: a Caddy that binds late still puts the node in rotation, with one
// INFO, and nothing has to be restarted. Only the run's end stops the
// wait. A single instance has no node, and a node without the seam has
// nothing to be told: both return at once and dial nothing. Forwarding is
// not this wait's: openEdge turned it on before Caddy started.
func awaitEdge(ctx context.Context, node ext.ClusterNode, addr string, every, max, slow time.Duration, log *slog.Logger) {
	er, ok := node.(ext.EdgeReady)
	if !ok {
		return
	}
	d := net.Dialer{Timeout: every}
	deadline := time.Now().Add(max)
	late := false
	for {
		c, err := d.DialContext(ctx, "tcp", addr)
		if err == nil {
			c.Close()
			if late {
				log.Info("cluster: Caddy listens on the intake port after all", "address", addr)
			}
			er.EdgeReady()
			return
		}
		if ctx.Err() != nil {
			return
		}
		if !late && !time.Now().Before(deadline) {
			log.Error("cluster: Caddy does not listen on the intake port yet; this node's health listener answers 503 until it does. The node keeps checking and takes visitors by itself once Caddy listens",
				"address", addr, "waited", max, "every", slow, "error", err)
			late = true
		}
		pace := every
		if late {
			pace = slow
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pace):
		}
	}
}

// checkForwardAddr refuses a forward address that does not agree with the
// node — a cluster node without one, a single instance with one — or whose
// host is not a loopback IP. The forward listener relays whatever reaches it
// to the writer under this node's identity, past this node's authz, so it
// must never listen beyond the host; and Caddy only ever proxies to
// ForwardBackend, so any other address is a wiring mistake to stop on.
func checkForwardAddr(clustered bool, addr string) error {
	switch {
	case clustered && addr == "":
		return errors.New("forward listener: a cluster node needs one, and no address was given")
	case !clustered && addr != "":
		return fmt.Errorf("forward listener: a single instance has none, but %q was given", addr)
	case !clustered:
		return nil
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("forward listener: %q: %w", addr, err)
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("forward listener: %q is not a loopback address", addr)
	}
	return nil
}

// internalURL is the base URL of the internal listener at addr, as a
// command in the same container reaches it: a bare port is loopback's.
func internalURL(addr string) string {
	if strings.HasPrefix(addr, ":") {
		addr = "127.0.0.1" + addr
	}
	return "http://" + addr
}

func healthcheck(cfg config.Config) error {
	client := &http.Client{Timeout: 3 * time.Second}
	res, err := client.Get(internalURL(cfg.InternalAddr) + "/internal/health")
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("status %d", res.StatusCode)
	}
	return nil
}

// listSites prints all sites for the operator (`sitebin list`). A locked
// site says so in its row, and the lock's date, author and reason follow on
// a line of their own.
func listSites(st *store.Store, out io.Writer) error {
	sites, err := st.AllSites()
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "%-26s  %-9s  %5s  %-10s  %-20s  %-15s  %-7s  %s\n", "VIEW-ID", "SIZE", "FILES", "MODE", "CREATED", "FROM", "LOCK", "OWNER/DOMAINS")
	locked, deleted := 0, 0
	for _, site := range sites {
		bytes, files, _ := st.Usage(site)
		owner := site.Meta.OwnerAccountID
		if len(site.Meta.CustomDomains) > 0 {
			owner += " " + strings.Join(site.Meta.CustomDomains, ",")
		}
		lock := "-"
		switch {
		case site.Meta.Deleting():
			lock = "DELETED"
			deleted++
		case site.Meta.IsLocked():
			lock = "LOCKED"
			locked++
		}
		fmt.Fprintf(out, "%-26s  %-9s  %5d  %-10s  %-20s  %-15s  %-7s  %s\n",
			site.ViewID, humanSize(bytes), files, site.Meta.Mode,
			site.Meta.CreatedAt.Format("2006-01-02 15:04"), creatorIP(st, site), lock, termtext.Line(strings.TrimSpace(owner)))
		if l := site.Meta.Locked; site.Meta.Deleting() {
			fmt.Fprintf(out, "    deleted %s%s · the running server tries again by itself\n", l.At.Format("2006-01-02 15:04"), reasonSuffix(l.Reason))
		} else if l != nil {
			fmt.Fprintf(out, "    locked %s by %s%s · %s\n", l.At.Format("2006-01-02 15:04"), l.By, reasonSuffix(l.Reason), retentionState(st, l))
		}
	}
	fmt.Fprintf(out, "\n%d site(s), %d locked", len(sites), locked)
	if deleted > 0 {
		fmt.Fprintf(out, ", %d deleted with files that could not be removed", deleted)
	}
	fmt.Fprintln(out, ".")
	left, err := st.Leftovers(time.Now())
	if err != nil {
		return err
	}
	for _, l := range left {
		what := "left by the delete of an earlier version; the running server removes it"
		if !l.Sure {
			what = l.Why
		}
		fmt.Fprintf(out, "%s  no meta.json, changed %s: %s\n", termtext.Line(l.ViewID), l.Changed.Format("2006-01-02 15:04"), termtext.Line(what))
	}
	return nil
}

func reasonSuffix(reason string) string {
	if reason == "" {
		return ""
	}
	return ": " + termtext.Line(reason)
}

// listReports prints filed abuse reports (`sitebin reports`). Anybody can file
// one, so all of it is shown as text; only a report's own first line starts at
// the margin.
func listReports(st *store.Store, out io.Writer) error {
	reports, err := st.ListReports()
	if err != nil {
		return err
	}
	if len(reports) == 0 {
		fmt.Fprintln(out, "No reports.")
		return nil
	}
	for _, r := range reports {
		via := r.Via
		if via == "" {
			via = store.ReportViaAPI // before the report page, the API was the only way in
		}
		fmt.Fprintf(out, "%s  target=%s  site=%s  source=%s  via=%s\n  reason: %s\n",
			r.Time.Format("2006-01-02 15:04:05"), termtext.Line(r.Target), termtext.Line(r.ViewID), termtext.Line(r.Source), termtext.Line(via), termtext.Lines(r.Reason, "    "))
		if r.Contact != "" {
			fmt.Fprintf(out, "  contact: %s\n", termtext.Line(r.Contact))
		}
		if r.Details != "" {
			fmt.Fprintf(out, "  details: %s\n", termtext.Lines(r.Details, "    "))
		}
	}
	fmt.Fprintf(out, "\n%d report(s). Hold a site as evidence with: sitebin lock <view-id|domain> <reason>; take one down with: sitebin delete <view-id|domain>\n", len(reports))
	return nil
}

// complain prints err on stderr, after what. An error can name a file an app
// or a customer named.
func complain(what string, err error) {
	if what != "" {
		what += " "
	}
	fmt.Fprintln(os.Stderr, what+termtext.Lines(err.Error(), "    "))
}

func humanSize(n int64) string { return store.HumanBytes(n) }

// findSite resolves what an operator typed: a view id, an edit id, or a
// custom domain.
func findSite(st *store.Store, key string) (*store.Site, error) {
	site, err := st.ByViewID(key)
	if err != nil {
		site, err = st.ByEditID(key)
	}
	if err != nil {
		site, err = st.ByDomain(key)
	}
	if err != nil {
		return nil, fmt.Errorf("no site found for %q", key)
	}
	return site, nil
}

// forceFlag takes --force out of args, wherever it stands.
func forceFlag(args []string) (bool, []string) {
	force := false
	rest := make([]string, 0, len(args))
	for _, a := range args {
		if a == "--force" || a == "-f" {
			force = true
			continue
		}
		rest = append(rest, a)
	}
	return force, rest
}

// deleteSite is the operator/abuse takedown. A locked site is the operator's
// own evidence hold, so deleting one takes --force: typing the takedown for a
// site somebody locked for an abuse report must not quietly end the hold.
func deleteSite(st *store.Store, out io.Writer, key string, force bool) error {
	site, err := findSite(st, key)
	if err != nil {
		if gone, lerr := deleteLeftover(st, out, key, force); gone || lerr != nil {
			return lerr
		}
		return err
	}
	if site.Meta.Held() && !force {
		return fmt.Errorf("site %s is locked%s — unlock it first, or delete it anyway with: sitebin delete --force %s",
			site.ViewID, reasonSuffix(site.Meta.Locked.Reason), site.ViewID)
	}
	del := st.Delete
	if force {
		del = st.ForceDelete
	}
	if err := del(site); err != nil {
		return asRootHint(err)
	}
	fmt.Fprintln(out, "deleted site", site.ViewID)
	return nil
}

// asRootHint adds to an unfinished delete what finishes it: root may remove
// what a container's root made.
func asRootHint(err error) error {
	if errors.Is(err, store.ErrRemains) {
		return fmt.Errorf("%w To remove what is left now, run the same command as root (docker exec -u 0 ...)", err)
	}
	return err
}

// deleteLeftover removes the folder of a site that has no meta.json, named by
// its view id. Unless a delete surely left it, that takes --force: its files
// may be all that is left of somebody's site.
func deleteLeftover(st *store.Store, out io.Writer, viewID string, force bool) (gone bool, err error) {
	left, err := st.Leftovers(time.Now())
	if err != nil {
		return false, err
	}
	for _, l := range left {
		if l.ViewID != viewID {
			continue
		}
		if !l.Sure && !force {
			return false, fmt.Errorf("site folder %s has no meta.json, and it may be no leftover of a deleted site: %s — look at it first, or delete it anyway with: sitebin delete --force %s", viewID, l.Why, viewID)
		}
		if err := st.ClearLeftover(viewID, time.Now(), force); err != nil {
			return false, asRootHint(err)
		}
		fmt.Fprintln(out, "deleted the folder of site", viewID)
		return true, nil
	}
	return false, nil
}

// lockSite places the operator's lock on a site from the command line: it is
// served to nobody from the next request on, frozen for its owner, and kept
// past its expiry — up to the lock retention, unless an evidence hold is
// placed. The running server needs no signal — every gate reads the lock
// from meta.json — and its container runtime stops a locked project on its
// next pass. Locking a locked site replaces the lock, which turns a
// suspension's lock into the operator's own; the lock's date, the
// retention's clock, stays.
func lockSite(st *store.Store, out io.Writer, key, reason string) error {
	site, err := findSite(st, key)
	if err != nil {
		return err
	}
	if _, err := st.SetLock(site, &store.SiteLock{Reason: reason, By: store.LockByAdmin}); err != nil {
		return err
	}
	l := site.Meta.Locked
	fmt.Fprintf(out, "locked site %s%s (locked since %s)\n", site.ViewID, reasonSuffix(l.Reason), l.At.Format("2006-01-02 15:04"))
	fmt.Fprintf(out, "It is served to nobody, frozen for its owner and kept past its expiry; %s.\n", retentionState(st, l))
	fmt.Fprintln(out, "Lift it with: sitebin unlock "+site.ViewID)
	return nil
}

// retentionState says what the lock retention does with a lock: purge the
// site on a date, nothing while an evidence hold stands, or nothing at all.
func retentionState(st *store.Store, l *store.SiteLock) string {
	if h := l.Hold; h != nil {
		out := fmt.Sprintf("held (case open) since %s by %s", h.At.Format("2006-01-02"), h.By)
		if end, ok := st.LockRetentionEnds(l); ok {
			out += ", retention ends " + end.Format("2006-01-02")
		}
		return out
	}
	if at, ok := st.LockPurgeAt(l); ok {
		return "purge due " + at.Format("2006-01-02 15:04")
	}
	return "kept until unlocked (SITEBIN_LOCK_RETENTION_DAYS=0)"
}

// holdSite places or releases the evidence hold on a locked site: while a
// case, investigation or proceeding is open, the sweep does not purge it
// past the lock retention. Like a lock it lives in meta.json, where the
// running server's sweep reads it; no signal is needed.
func holdSite(st *store.Store, out io.Writer, key string, hold bool, now time.Time) error {
	site, err := findSite(st, key)
	if err != nil {
		return err
	}
	var h *store.LockHold
	if hold {
		h = &store.LockHold{At: now, By: store.HoldByCLI}
	}
	changed, err := st.SetHold(site, h)
	if errors.Is(err, store.ErrNotLocked) {
		return fmt.Errorf("site %s is not locked; an evidence hold keeps a locked site — lock it first with: sitebin lock %s <reason>", site.ViewID, site.ViewID)
	}
	if err != nil {
		return err
	}
	// The server's sweep runs in another process: a purge that read the
	// site before this write can still delete it after. Say so rather than
	// report a hold on a site that is gone.
	if _, err := st.ByViewID(site.ViewID); errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("site %s was purged by the lock retention while the hold was being placed", site.ViewID)
	}
	l := site.Meta.Locked
	switch {
	case hold && !changed:
		fmt.Fprintf(out, "site %s is already held: %s\n", site.ViewID, retentionState(st, l))
	case hold:
		fmt.Fprintf(out, "evidence hold placed on site %s: it is kept past the lock retention until you release it with: sitebin unhold %s\n", site.ViewID, site.ViewID)
	case !changed:
		fmt.Fprintf(out, "site %s had no evidence hold; %s\n", site.ViewID, retentionState(st, l))
	default:
		fmt.Fprintf(out, "evidence hold released on site %s; %s", site.ViewID, retentionState(st, l))
		if at, ok := st.LockPurgeAt(l); ok && !at.After(now) {
			fmt.Fprint(out, " — already past, so the next sweep purges the site")
		}
		fmt.Fprintln(out)
	}
	return nil
}

// unlockSite lifts any lock. The site's expiry applies again: one already
// past means the next sweep deletes the site after the usual grace.
func unlockSite(st *store.Store, out io.Writer, key string) error {
	site, err := findSite(st, key)
	if err != nil {
		return err
	}
	changed, err := st.SetLock(site, nil)
	if err != nil {
		return err
	}
	if !changed {
		fmt.Fprintf(out, "site %s was not locked\n", site.ViewID)
		return nil
	}
	fmt.Fprintf(out, "unlocked site %s: it is served again", site.ViewID)
	if at := site.Meta.ExpiresAt; at != nil {
		fmt.Fprintf(out, ", and its expiry (%s) applies again", at.Format("2006-01-02 15:04"))
		if at.Before(time.Now()) {
			fmt.Fprint(out, " — it has passed, so the next sweep deletes the site")
		}
	}
	fmt.Fprintln(out)
	return nil
}
