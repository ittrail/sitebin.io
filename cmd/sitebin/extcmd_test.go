package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"testing"

	"github.com/ittrail/sitebin.io/internal/ext"
)

// withProvider swaps the registered provider for the test (the ee build
// registers the real one) and restores it afterwards.
func withProvider(t *testing.T, p ext.Provider) {
	t.Helper()
	saved, had := ext.Get()
	ext.Reset()
	if p != nil {
		ext.Register(p)
	}
	t.Cleanup(func() {
		ext.Reset()
		if had {
			ext.Register(saved)
		}
	})
}

type fakeExt struct {
	ext.Provider
	cmds map[string]ext.Command
	boot func(context.Context, string) error
}

func (f fakeExt) Command(name string) (ext.Command, bool) {
	c, ok := f.cmds[name]
	return c, ok
}

func (f fakeExt) Boot(ctx context.Context, dir string) error {
	if f.boot == nil {
		return nil
	}
	return f.boot(ctx, dir)
}

type plainExt struct{ ext.Provider }

func TestExtCommandWithoutProvider(t *testing.T) {
	withProvider(t, nil)
	if _, ok := extCommand("cluster"); ok {
		t.Fatal("extCommand found a group with no provider")
	}
	if got, want := communityHint("cluster"), "sitebin cluster: cluster mode is part of the Enterprise edition"; got != want {
		t.Errorf("communityHint(cluster) = %q, want %q", got, want)
	}
	if got := communityHint("frobnicate"); got != "" {
		t.Errorf("communityHint(frobnicate) = %q, want empty", got)
	}
}

func TestExtCommandProviderWithoutCommands(t *testing.T) {
	withProvider(t, plainExt{})
	if _, ok := extCommand("cluster"); ok {
		t.Fatal("extCommand found a group on a provider without CommandProvider")
	}
}

func TestExtCommandRunsGroup(t *testing.T) {
	var gotArgs []string
	var gotDir string
	c := ext.Command{Usage: "u", Run: func(_ context.Context, env ext.CommandEnv, args []string) error {
		gotArgs, gotDir = args, env.DataDir
		return nil
	}}
	withProvider(t, fakeExt{cmds: map[string]ext.Command{"cluster": c}})
	got, ok := extCommand("cluster")
	if !ok {
		t.Fatal("group not found")
	}
	var out, errb bytes.Buffer
	code := runExtCommand(context.Background(), "cluster", got, ext.CommandEnv{DataDir: "/d", Stdout: &out, Stderr: &errb}, []string{"status", "--json"})
	if code != 0 {
		t.Fatalf("exit code %d", code)
	}
	if !reflect.DeepEqual(gotArgs, []string{"status", "--json"}) || gotDir != "/d" {
		t.Errorf("got args %v dir %q", gotArgs, gotDir)
	}
}

func TestExtCommandUsageExitsTwo(t *testing.T) {
	c := ext.Command{Usage: "usage: sitebin cluster <x>", Run: func(context.Context, ext.CommandEnv, []string) error {
		return fmt.Errorf("serve: %w", ext.ErrUsage)
	}}
	var errb bytes.Buffer
	code := runExtCommand(context.Background(), "cluster", c, ext.CommandEnv{Stderr: &errb}, nil)
	if code != 2 {
		t.Fatalf("exit code %d, want 2", code)
	}
	if !bytes.Contains(errb.Bytes(), []byte(c.Usage)) {
		t.Errorf("stderr %q lacks usage", errb.String())
	}
}

func TestExtCommandErrorExitsOne(t *testing.T) {
	c := ext.Command{Usage: "u", Run: func(context.Context, ext.CommandEnv, []string) error {
		return errors.New("boom")
	}}
	var errb bytes.Buffer
	code := runExtCommand(context.Background(), "cluster", c, ext.CommandEnv{Stderr: &errb}, nil)
	if code != 1 {
		t.Fatalf("exit code %d, want 1", code)
	}
	if errb.String() != "cluster: boom\n" {
		t.Errorf("stderr %q", errb.String())
	}
}

func TestBootWithoutProvider(t *testing.T) {
	withProvider(t, nil)
	dir := t.TempDir()
	if err := bootExtension(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("boot without a provider touched the data dir: %v", entries)
	}
}

func TestBootProviderWithoutBooter(t *testing.T) {
	withProvider(t, plainExt{})
	if err := bootExtension(context.Background(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
}

func TestBootErrorAbortsStart(t *testing.T) {
	x := errors.New("x")
	withProvider(t, fakeExt{boot: func(context.Context, string) error { return x }})
	err := bootExtension(context.Background(), t.TempDir())
	if !errors.Is(err, x) {
		t.Fatalf("err = %v, want it to wrap x", err)
	}
}
