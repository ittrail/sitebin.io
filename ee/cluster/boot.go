//go:build ee

package cluster

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
)

// Boot makes `sitebin run` a cluster node when it is one. It reads nothing
// and creates nothing on a single instance: no cluster.json and no
// SITEBIN_CLUSTER_JOIN means nil, nil, whatever else the environment holds.
//
//  1. A left marker is an error wrapping ErrLeft.
//  2. A joining node (no cluster.json, JOIN set) joins first; its error
//     carries the writer's code and message, never the token.
//  3. A member opens (its cluster id checked against its identity) and
//     computes its configuration fingerprint from getenv (fingerprint.go).
//     A node the state names the writer asks the cluster first
//     (returning.go): it may follow instead, or wait until a peer answers
//     or the operator resumes it (a signal meanwhile returns nil, nil). A
//     follower sets aside what it wrote as a writer the cluster did not
//     keep (setaside.go). It then prepares its replication and its serving
//     (the forward route): every route is registered before Start.
//  4. It starts its listener and poll loop, and the health listener when
//     SITEBIN_CLUSTER_HEALTH_LISTEN names an address. A set
//     SITEBIN_CLUSTER_STALE_AFTER replaces Options.StaleAfter; one above
//     the default is logged once, as a warning. SITEBIN_CLUSTER_TEST_HOLD
//     set to a true value (1) turns the switchover's test hold on, with a
//     warning (testing only); any other value leaves it off.
//  5. A follower without the instance secret, the CA key or the cluster id
//     syncs them from the writer first, asking every second; a signal
//     meanwhile returns nil, nil once the node is done.
//  6. The writer drains the CLI's change notes and a follower runs its
//     replicator, in the background, every node its operator mail loop
//     (mail.go), and the node is returned. A role change, a removal or a
//     leave is reported on Ended from then on.
func Boot(ctx context.Context, dataDir string, getenv func(string) string, o Options) (*Node, error) {
	if has, err := fileExists(abs(dataDir, LeftFile)); err != nil {
		return nil, err
	} else if has {
		m, rerr := ReadLeft(dataDir)
		advice := leftAdvice(dataDir)
		if rerr != nil {
			return nil, fmt.Errorf("%w: this data folder belonged to a cluster node. %s", ErrLeft, advice)
		}
		return nil, fmt.Errorf("%w: this data folder belonged to node %s of cluster %s until %s. %s",
			ErrLeft, m.Name, m.ClusterID, m.LeftAt.UTC().Format("2006-01-02"), advice)
	}
	member, err := fileExists(abs(dataDir, StateFile))
	if err != nil {
		return nil, err
	}
	if !member && strings.TrimSpace(getenv("SITEBIN_CLUSTER_JOIN")) == "" {
		return nil, nil
	}
	// Only a joining node reads the token and the name: a member must start
	// even when its spent token file is gone.
	load := LoadConfig
	if member {
		load = LoadMemberConfig
	}
	cfg, err := load(getenv)
	if err != nil {
		return nil, err
	}
	log := o.Logger
	if log == nil {
		log = slog.Default()
	}
	// The operator's limit wins over the caller's. One above the default is
	// allowed, and said once, with what it costs.
	if cfg.StaleAfter > 0 {
		o.StaleAfter = cfg.StaleAfter
		if d := shortDuration(cfg.StaleAfter); cfg.StaleAfter > DefaultStaleAfter {
			log.Warn("SITEBIN_CLUSTER_STALE_AFTER is " + d + ", above the default of " + shortDuration(DefaultStaleAfter) +
				": a follower cut off from the writer keeps serving locked, deleted or expired sites for up to " + d)
		}
	}
	// The test hold (testhold.go) only delays a switchover, and only for
	// the e2e: on for a value strconv.ParseBool reads as true (such as
	// =1), said at every start; off for anything else, and a
	// value that is no boolean says so.
	hold := strings.TrimSpace(getenv("SITEBIN_CLUSTER_TEST_HOLD"))
	switch on, err := strconv.ParseBool(hold); {
	case hold == "":
	case err != nil:
		log.Warn("SITEBIN_CLUSTER_TEST_HOLD is not a boolean, so the switchover's test hold stays off; it is for testing only, set to 1")
	case on:
		o.testHold = true
		log.Warn("SITEBIN_CLUSTER_TEST_HOLD is set, which is for testing only: a switchover waits at each step " +
			TestHoldFile + " names, for up to " + shortDuration(testHoldMax) + " each")
	}
	if !member {
		_, err := Join(ctx, dataDir, cfg, o.Version)
		cfg.JoinToken = "" // the node must not keep the token in memory
		if err != nil {
			return nil, fmt.Errorf("joining cluster at %s: %w", cfg.Join, err)
		}
	} else if cfg.Join != "" {
		id, _ := ReadID(dataDir)
		log.Info("SITEBIN_CLUSTER_JOIN is ignored: this node is already a member of cluster " + id)
	}
	n, err := Open(dataDir, cfg, o)
	if err != nil {
		if errors.Is(err, ErrNotMember) {
			return nil, fmt.Errorf("%w: this node's certificate is not listed in the cluster state", err)
		}
		return nil, err
	}
	// Once, from the environment as it is now: the provider's Init unsets
	// SITEBIN_STACK_ADMIN_KEY later. Before Start, so nothing reads it
	// meanwhile.
	n.fp = ConfigFingerprint(n.id.ClusterID, getenv, os.ReadFile)
	if err := pruneDiverged(dataDir, n.o.Now(), log); err != nil {
		log.Warn("cluster: old set-asides could not all be removed", "error", err)
	}
	if !n.follower {
		// The writer per the state asks the cluster first (returning.go).
		fp := n.fp
		reopen := func() (*Node, error) {
			m, err := Open(dataDir, cfg, o)
			if err != nil {
				return nil, err
			}
			m.fp = fp
			return m, nil
		}
		if n, err = n.writerStart(ctx, reopen); err != nil || n == nil {
			return nil, err
		}
	}
	watchSecret := false
	if n.follower {
		n.dropNewSecret()
	} else {
		watchSecret = n.renewSecret()
	}
	if n.follower {
		st, err := n.store.Current()
		if err != nil {
			return nil, err
		}
		if err := n.followerStart(ctx, st); err != nil {
			return nil, err
		}
	}
	n.reportSetAside()
	if err := n.prepareReplication(); err != nil {
		n.closeReplication()
		return nil, fmt.Errorf("cluster replication: %w", err)
	}
	if err := n.prepareServing(); err != nil {
		n.closeReplication()
		return nil, fmt.Errorf("cluster serving: %w", err)
	}
	n.Start(ctx)
	if n.Follower() && !n.holdsBootstrap() {
		log.Info("this node does not hold the cluster's instance secret, CA key and id yet; it syncs them from the writer before it starts")
		if err := n.syncBootstrap(); err != nil {
			<-n.Done()
			if ctx.Err() != nil {
				return nil, nil // a signal: nothing else starts
			}
			select {
			case why, ok := <-n.Ended():
				if ok && why != nil {
					return nil, why
				}
			default:
			}
			return nil, fmt.Errorf("cluster: the initial sync ended: %w", err)
		}
	}
	n.startReplication()
	// The operator's mail, on every role; it mails nothing until the
	// provider's Init hands it the mailer (SetMailer).
	n.spawn(n.mailLoop)
	if !n.follower {
		// The CLI's switch requests (switchwatch.go), on the writer only.
		n.spawn(n.runSwitchWatch)
		if watchSecret {
			n.spawn(n.watchNewSecret)
		}
		// Only now: a start that failed before this is still the fresh
		// promotion's, and does not ask the cluster again.
		n.consumePromotion()
	}
	return n, nil
}

// leftAdvice says what an operator removes to use a left folder again. It
// never advises emptying a folder that holds sites or accounts.
func leftAdvice(dataDir string) string {
	for _, d := range []string{"sites", "accounts"} {
		if ents, err := os.ReadDir(abs(dataDir, d)); err == nil && len(ents) > 0 {
			return "It holds sites or accounts: leave them in place and remove only the file cluster/left to run it on its own again (its data stays; a node can only join a cluster while it holds no sites or accounts)."
		}
	}
	return "To use it again, remove the file cluster/left; the node can then re-join the cluster with a new join token."
}
