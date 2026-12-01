package main

import (
	"fmt"
	"path/filepath"

	"github.com/ittrail/sitebin.io/internal/auth"
	"github.com/ittrail/sitebin.io/internal/config"
	"github.com/ittrail/sitebin.io/internal/ext"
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
}

// loopsFor is what this process runs. The writer and a single instance run
// what serve() has always run. A follower changes nothing but what the
// writer's replication brings, with one exception:
// it deletes salts past their two days itself, even while it is cut off from
// the writer, so a salt never outlives its promise on any node.
func loopsFor(cfg config.Config, follower bool) loops {
	if follower {
		return loops{SaltsPrune: true}
	}
	return loops{Sweep: true, FTP: cfg.FTPEnabled, Recorder: true}
}
