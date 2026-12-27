package main

import (
	"fmt"
	"path/filepath"

	"github.com/ittrail/sitebin.io/internal/auth"
	"github.com/ittrail/sitebin.io/internal/caddygen"
	"github.com/ittrail/sitebin.io/internal/config"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/httpapi"
	"github.com/ittrail/sitebin.io/internal/store"
)

// configureStore gives a freshly opened store the instance's settings. It
// touches no disk, so a follower's store gets it like any other.
func configureStore(st *store.Store, cfg config.Config) {
	// Nobody may claim a custom domain under the view namespace.
	st.ReserveDomains(cfg.ViewDomain)
	// A custom domain is attached only once its DNS proves it belongs to the
	// site — unless the operator switched that off for a trusted instance.
	// The CNAME route needs the view host, which only exists with subdomain
	// views.
	viewDomain := ""
	if cfg.SubdomainViews() {
		viewDomain = cfg.ViewDomain
	}
	if cfg.DomainVerification == config.DomainVerifyOff {
		st.SetDomainVerifier(store.TrustingVerifier{}, viewDomain)
	} else {
		st.SetDomainVerifier(store.NewDNSVerifier(), viewDomain)
	}
	st.SetOperatorZones(cfg.OperatorDomains)
	// Every command that reads or sweeps locks agrees on when one expires:
	// the server's sweep, `sitebin cleanup`, `sitebin list`, `sitebin hold`.
	st.SetLockRetention(cfg.LockRetention)
}

// prepareData opens the store and loads the instance secret, as the node's
// role needs them. It never exits; serve() returns its error.
//
//   - No booter (a single instance, the community build): store.New and
//     LoadOrCreateSecret, exactly as before cluster mode.
//   - A follower: the store opens in follower mode before anything else and
//     creates nothing; the secret is the writer's, replicated, so a missing
//     .secret is an error and never a new one.
//   - The writer of a cluster: as a single instance, with every change the
//     store makes handed to the node's journal from the first write on.
func prepareData(cfg config.Config, cb ext.ClusterBooter) (*store.Store, []byte, error) {
	secretPath := filepath.Join(cfg.DataDir, ".secret")
	if cb != nil && cb.Follower() {
		st, err := store.NewFollower(cfg.DataDir, cfg.BaseDomain, cfg.MaxSiteBytes, cfg.MaxFiles)
		if err != nil {
			return nil, nil, fmt.Errorf("data dir error: %w", err)
		}
		configureStore(st, cfg)
		secret, err := auth.LoadSecret(secretPath)
		if err != nil {
			return nil, nil, fmt.Errorf("a follower uses the writer's instance secret and never makes one: %w", err)
		}
		return st, secret, nil
	}
	st, err := store.New(cfg.DataDir, cfg.BaseDomain, cfg.MaxSiteBytes, cfg.MaxFiles)
	if err != nil {
		return nil, nil, fmt.Errorf("data dir error: %w", err)
	}
	configureStore(st, cfg)
	if cb != nil {
		st.OnUnitChanged(cb.UnitChanged)
	}
	secret, err := auth.LoadOrCreateSecret(secretPath)
	if err != nil {
		return nil, nil, err
	}
	return st, secret, nil
}

// loops are the background jobs serve() starts beside its listeners.
type loops struct {
	Sweep      bool // cleanup.Run: expiry, retention, purges, Git gc, the salts too
	FTP        bool // the FTP listener
	Recorder   bool // the analytics writer; its housekeeping prunes the salts
	SaltsPrune bool // analytics.RunPrune alone
	Dumps      bool // cleanup.RunFollower: the dumps of a follower that was the writer
	Hits       bool // API.RunHits: a follower's statistics queue to the writer
}

// loopsFor is what this process runs. The writer and a single instance run
// what serve() has always run. A follower changes nothing but what the
// writer's replication brings, with two exceptions, even while it is cut off
// from the writer: it deletes salts past their two days itself, so a salt never
// outlives its promise on any node, and the database dumps it has of its time
// as the writer, which no other node knows. And it runs
// its hits queue, which sends the writer its view counts and analytics
// lines: a follower queues them only while RunHits runs, so without
// it every follower's statistics would be dropped.
func loopsFor(cfg config.Config, follower bool) loops {
	if follower {
		return loops{SaltsPrune: true, Dumps: true, Hits: true}
	}
	return loops{Sweep: true, FTP: cfg.FTPEnabled, Recorder: true}
}

// listeners are the addresses serve() listens on.
type listeners struct {
	Public   string // the backend's public listener, which Caddy proxies
	Internal string // Caddy's subrequests (authz, tls-check, storage) and the healthcheck
	Forward  string // a cluster node's forward listener (httpapi.ForwardBackend); "" without a node
}

// listenersFor is where serve() listens. Caddy is a child on the same host
// and reaches the backend over 127.0.0.1, so the backend listeners are bound
// to loopback unless the operator chose other addresses: the internal one
// answers Caddy's authz subrequests and must not be reachable from the
// docker network. A cluster node adds the forward listener, which its
// Caddyfile names for what the writer answers; a single instance has none.
func listenersFor(cfg config.Config, clustered bool) listeners {
	l := listeners{Public: cfg.PublicAddr, Internal: cfg.InternalAddr}
	if l.Public == ":8080" {
		l.Public = "127.0.0.1:8080"
	}
	if l.Internal == ":9000" {
		l.Internal = "127.0.0.1:9000"
	}
	if clustered {
		l.Forward = httpapi.ForwardBackend
	}
	return l
}

// caddyfileFor is the Caddyfile this process's Caddy runs: a cluster node's
// (the sitebin storage module, the intake, the forward route) when it is
// one, else exactly a single instance's, Generate(cfg). It says whether the
// node is in a cluster, never its role, so one file serves every role.
func caddyfileFor(cfg config.Config, clustered bool) string {
	return caddygen.GenerateWith(cfg, caddygen.Extra{Cluster: clustered})
}

// storageTokenEnv is the variable the cluster Caddyfile's storage block
// reads the storage token from ({env.SITEBIN_STORAGE_TOKEN}).
const storageTokenEnv = "SITEBIN_STORAGE_TOKEN"

// caddyEnv is what Caddy's environment gets beyond this process's: the
// storage token (API.StorageToken) on a cluster node, nothing without one,
// so a single instance's Caddy starts as it always has. The token goes
// there and nowhere else: never a log line, never a file.
func caddyEnv(token string) []string {
	if token == "" {
		return nil
	}
	return []string{storageTokenEnv + "=" + token}
}
