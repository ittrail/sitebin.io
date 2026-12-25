//go:build !windows

package supervisor

import (
	"context"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeCaddySignals names the file a fake caddy writes the signals it gets
// to, one name a line: with it set, the fake keeps running after an
// interrupt, as Caddy does while a request is open, until it is told to end
// at once (SIGQUIT) or the file fakeCaddySignals+".release" is there.
const fakeCaddySignals = "SITEBIN_TEST_FAKE_CADDY_SIGNALS"

func init() {
	out := os.Getenv(fakeCaddySignals)
	if out == "" {
		return
	}
	got := make(chan os.Signal, 8)
	signal.Notify(got, os.Interrupt, syscall.SIGTERM, syscall.SIGQUIT, syscall.SIGUSR2)
	say := func(s string) {
		f, err := os.OpenFile(out, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			os.Exit(3)
		}
		f.WriteString(s + "\n")
		f.Close()
	}
	say("up")
	for {
		select {
		case s := <-got:
			switch s {
			case syscall.SIGQUIT:
				say("quit")
				os.Exit(2)
			case os.Interrupt:
				say("interrupt")
			case syscall.SIGUSR2:
				say("linger")
			default:
				say("other")
			}
		case <-time.After(5 * time.Millisecond):
			if _, err := os.Stat(out + ".release"); err == nil {
				say("finished")
				os.Exit(0)
			}
		}
	}
}

// signalledCaddy starts a fake caddy that records its signals and returns
// it, once it runs, with the file they go to.
func signalledCaddy(t *testing.T, ctx context.Context) (*Caddy, string) {
	t.Helper()
	installFakeCaddy(t)
	out := filepath.Join(t.TempDir(), "signals")
	t.Setenv(fakeCaddySignals, out)
	c, err := StartCaddy(ctx, filepath.Join(t.TempDir(), "Caddyfile"))
	if err != nil {
		t.Fatal(err)
	}
	waitSignals(t, out, "up")
	return c, out
}

func waitSignals(t *testing.T, out string, want ...string) {
	t.Helper()
	var got string
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		b, _ := os.ReadFile(out)
		if got = strings.TrimSpace(string(b)); got == strings.Join(want, "\n") {
			return
		}
	}
	t.Fatalf("the fake caddy got %q, want %q", got, want)
}

func ended(t *testing.T, c *Caddy) {
	t.Helper()
	select {
	case <-c.Done():
	case <-time.After(20 * time.Second):
		t.Fatal("caddy did not end")
	}
}

// Linger tells Caddy, once, that a planned end began. Finish asks it to end
// as it does without.
func TestLingerIsSaidOnce(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c, out := signalledCaddy(t, ctx)
	c.Linger()
	waitSignals(t, out, "up", "linger")
	c.Linger()
	c.Finish()
	waitSignals(t, out, "up", "linger", "interrupt")
	cancel()
	ended(t, c)
	waitSignals(t, out, "up", "linger", "interrupt", "quit")
}

// Finish asks Caddy to finish what is open and to end, and nothing ends it
// sooner while the run goes on: neither a second ask nor the backstop.
func TestFinishLetsCaddyEndByItself(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c, out := signalledCaddy(t, ctx)
	c.Finish()
	waitSignals(t, out, "up", "interrupt")
	c.Finish() // Caddy takes a second interrupt as "end at once"
	select {
	case <-c.Done():
		t.Fatal("caddy ended while it still had something open")
	case <-time.After(300 * time.Millisecond):
	}
	if err := os.WriteFile(out+".release", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ended(t, c)
	waitSignals(t, out, "up", "interrupt", "finished")
	if err, open := <-c.Done(); open || err != nil {
		t.Errorf("Done after the end = %v, %v; want it closed, so that every later wait returns", err, open)
	}
}

// The run's end while Caddy still finishes tells it to end at once, with
// the signal on which it gives back its certificate locks first.
func TestRunEndCutsAFinishingCaddy(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c, out := signalledCaddy(t, ctx)
	c.Finish()
	waitSignals(t, out, "up", "interrupt")
	start := time.Now()
	cancel()
	ended(t, c)
	if d := time.Since(start); d > 12*time.Second { // the backstop takes 15 s
		t.Errorf("caddy ended %v after the run did", d)
	}
	waitSignals(t, out, "up", "interrupt", "quit")
}

// The run's end before Finish ends a lingering Caddy at once too: on an
// interrupt it would wait for its clients, and what ends a planned end this
// early (a second signal, the node's removal) must not wait.
func TestRunEndCutsALingeringCaddy(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c, out := signalledCaddy(t, ctx)
	c.Linger()
	waitSignals(t, out, "up", "linger")
	cancel()
	waitSignals(t, out, "up", "linger", "quit")
	ended(t, c)
}

// Without Finish the run's end is one interrupt, and Caddy has the time it
// always had to end by itself.
func TestRunEndWithoutFinishIsUnchanged(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c, out := signalledCaddy(t, ctx)
	cancel()
	waitSignals(t, out, "up", "interrupt")
	if err := os.WriteFile(out+".release", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ended(t, c)
	waitSignals(t, out, "up", "interrupt", "finished")
}
