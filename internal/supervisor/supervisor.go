// Package supervisor runs Caddy as a child of the backend for the all-in-one
// container: one image, one process tree, graceful shutdown for both.
package supervisor

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"time"
)

// StartCaddy launches caddy with the given Caddyfile. The returned channel
// receives the process exit error (nil on clean exit). Cancelling ctx asks
// Caddy to shut down gracefully (SIGTERM) before it is killed.
//
// extraEnv ("KEY=value" entries) is added to Caddy's environment, and only
// there: a cluster node hands its Caddy the storage token this way, and it
// must never reach a file or a log line, so neither this function nor its
// errors ever name it. Without any, Caddy inherits
// this process's environment exactly as it always has.
func StartCaddy(ctx context.Context, caddyfile string, extraEnv ...string) (<-chan error, error) {
	cmd := exec.CommandContext(ctx, "caddy", "run", "--config", caddyfile, "--adapter", "caddyfile")
	cmd.Env = childEnv(extraEnv)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if runtime.GOOS != "windows" {
		cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	}
	cmd.WaitDelay = 15 * time.Second // SIGKILL backstop after graceful ask
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	return done, nil
}

// childEnv is the environment Caddy starts with: nil when extraEnv is empty,
// which exec reads as this process's own; otherwise this process's with
// extraEnv after it, so an extra entry wins over one of the same name (exec
// keeps the last).
func childEnv(extraEnv []string) []string {
	if len(extraEnv) == 0 {
		return nil
	}
	return append(os.Environ(), extraEnv...)
}
