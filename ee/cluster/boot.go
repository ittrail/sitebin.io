//go:build ee

package cluster

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
)

// Boot makes `sitebin run` a cluster node when it is one. It reads nothing
// and creates nothing on a single instance: no cluster.json and no
// SITEBIN_CLUSTER_JOIN means nil, nil, whatever else the environment holds.
//
//  1. A left marker is an error wrapping ErrLeft.
//  2. A joining node (no cluster.json, JOIN set) joins first; its error
//     carries the writer's code and message, never the token.
//  3. A member opens, starts its listener and poll loop, and is returned.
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
	n.Start(ctx)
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
