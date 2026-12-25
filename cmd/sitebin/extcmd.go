package main

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/ittrail/sitebin.io/internal/ext"
)

// extCommand finds the command group name on the registered provider. With no
// provider, or one that adds no commands, it finds nothing.
func extCommand(name string) (ext.Command, bool) {
	p, ok := ext.Get()
	if !ok {
		return ext.Command{}, false
	}
	cp, ok := p.(ext.CommandProvider)
	if !ok {
		return ext.Command{}, false
	}
	return cp.Command(name)
}

// runExtCommand runs a group and returns the process exit code: 0 on
// success, 2 on a usage error (with the usage on stderr), 1 otherwise.
func runExtCommand(ctx context.Context, name string, c ext.Command, env ext.CommandEnv, args []string) int {
	err := c.Run(ctx, env, args)
	switch {
	case err == nil:
		return 0
	case errors.Is(err, ext.ErrUsage):
		fmt.Fprintln(env.Stderr, c.Usage)
		return 2
	default:
		fmt.Fprintf(env.Stderr, "%s: %v\n", name, err)
		return 1
	}
}

// bootExtension gives the extension its chance to act before the data folder
// opens. It does nothing without a provider or without a Booter.
func bootExtension(ctx context.Context, dataDir string) error {
	p, ok := ext.Get()
	if !ok {
		return nil
	}
	b, ok := p.(ext.Booter)
	if !ok {
		return nil
	}
	if err := b.Boot(ctx, dataDir); err != nil {
		return fmt.Errorf("extension boot: %w", err)
	}
	return nil
}

// clusterBooter is the provider's cluster node, asked right after Boot
// returned nil. It is nil without a provider, without the seam, or when Boot
// started no node (a single instance), so every use of it is guarded.
func clusterBooter() ext.ClusterBooter {
	p, ok := ext.Get()
	if !ok {
		return nil
	}
	cb, ok := p.(ext.ClusterBooter)
	if !ok || !cb.Clustered() {
		return nil
	}
	return cb
}

// cliWrites asks the provider's CLI write gate about the data folder dataDir:
// on a cluster follower it refuses; on the writer Observe hears every unit
// the command changes, Finish hands them to the running server and releases
// the node's CLI lock, and Check stops the command's writes once the node is
// no longer the writer. Without a provider or without the seam every field
// is nil: a single instance, exactly as before cluster mode.
func cliWrites(dataDir string) (ext.CLIWrites, error) {
	p, ok := ext.Get()
	if !ok {
		return ext.CLIWrites{}, nil
	}
	g, ok := p.(ext.CLIWriteGate)
	if !ok {
		return ext.CLIWrites{}, nil
	}
	return g.CLIWrites(dataDir)
}

// writingCommand reports whether the command changes the data folder from
// its own process, and so must ask the CLI write gate before anything else:
// only a cluster's writer changes data, and only the writer backs up (and so
// dumps the databases for a backup). scan
// writes only with --lock. Every other command reads (list, provenance,
// reports, scan), goes through the running server (analytics), touches no
// data (caddyfile, healthcheck, version), is the server itself (run), or
// minds its own role (cluster, and agent, the host's daemon).
func writingCommand(cmd string, args []string) bool {
	switch cmd {
	case "delete", "lock", "unlock", "hold", "unhold", "cleanup", "restore", "backup":
		return true
	case "databases":
		return slices.Contains(args, "dump")
	case "scan":
		return slices.Contains(args, "--lock")
	}
	return false
}

// communityHint is what a build with no such group says about one that
// exists in the enterprise edition; "" for any other word.
func communityHint(name string) string {
	if name == "cluster" {
		return "sitebin cluster: cluster mode is part of the Enterprise edition"
	}
	return ""
}
