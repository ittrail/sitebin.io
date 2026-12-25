// Package supervisor runs Caddy as a child of the backend for the all-in-one
// container: one image, one process tree, graceful shutdown for both.
package supervisor

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"sync/atomic"
	"syscall"
	"time"
)

// Caddy is the running child.
type Caddy struct {
	cmd      *exec.Cmd
	done     chan error
	lingers  atomic.Bool
	finishes atomic.Bool
}

// StartCaddy launches caddy with the given Caddyfile. Cancelling ctx asks
// Caddy to shut down gracefully (SIGINT) and kills it after 15 seconds; a
// Caddy in a planned end (Linger, Finish) ends at once instead.
//
// extraEnv ("KEY=value" entries) is added to Caddy's environment, and only
// there: a cluster node hands its Caddy the storage token this way, and it
// must never reach a file or a log line, so neither this function nor its
// errors ever name it. Without any, Caddy inherits
// this process's environment exactly as it always has.
func StartCaddy(ctx context.Context, caddyfile string, extraEnv ...string) (*Caddy, error) {
	cmd := exec.CommandContext(ctx, "caddy", "run", "--config", caddyfile, "--adapter", "caddyfile")
	c := &Caddy{cmd: cmd, done: make(chan error, 1)}
	cmd.Env = childEnv(extraEnv)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if runtime.GOOS != "windows" {
		cmd.Cancel = func() error {
			if c.finishes.Load() || c.lingers.Load() { // on an interrupt it would wait for its clients
				return cmd.Process.Signal(syscall.SIGQUIT)
			}
			return cmd.Process.Signal(os.Interrupt)
		}
	}
	cmd.WaitDelay = 15 * time.Second // SIGKILL backstop after graceful ask
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go func() {
		c.done <- cmd.Wait()
		close(c.done)
	}()
	return c, nil
}

// Done yields the process exit error once (nil on a clean exit), then
// closes.
func (c *Caddy) Done() <-chan error { return c.done }

// Linger tells Caddy that a planned end began (SIGUSR2). A cluster node's
// Caddy, whose public ports have the listener wrapper sitebin_linger, then
// keeps each connection it closes until the client has everything, and ends
// only after that; what the kernel still held for a slow client would else
// go down with the container's network. Say it before Finish; once ctx ends,
// Caddy ends at once, as after Finish. Any other Caddy only logs the signal.
// A second call does nothing, nor does any where the platform has no such
// signal (Windows).
func (c *Caddy) Linger() {
	if !c.lingers.Swap(true) {
		signalLinger(c.cmd.Process)
	}
}

// Finish asks Caddy to take no new connection, to finish the requests that
// are open, however long they take, and then to end. Nothing bounds it but
// the run: once ctx ends, Caddy ends at once, on the signal on which it
// gives back its certificate locks first (SIGQUIT). A second call does
// nothing: Caddy would take a second interrupt as "end now". Where the
// platform has no such signal (Windows), Caddy runs on until ctx ends.
func (c *Caddy) Finish() {
	if !c.finishes.Swap(true) {
		_ = c.cmd.Process.Signal(os.Interrupt)
	}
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
