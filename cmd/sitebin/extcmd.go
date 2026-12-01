package main

import (
	"context"
	"errors"
	"fmt"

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

// communityHint is what a build with no such group says about one that
// exists in the enterprise edition; "" for any other word.
func communityHint(name string) string {
	if name == "cluster" {
		return "sitebin cluster: cluster mode is part of the Enterprise edition"
	}
	return ""
}
