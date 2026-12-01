//go:build ee

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/storetest"
)

// joinedFollower runs a writer, node-a, in this process and joins a fresh
// folder to it as `sitebin cluster join` does. The follower is not started.
func joinedFollower(t *testing.T) string {
	t.Helper()
	free := func() string {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		return ln.Addr().String()
	}
	wdir, waddr := t.TempDir(), free()
	if _, err := cluster.Init(wdir, cluster.InitOptions{Name: "node-a", Address: waddr, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	secret := make([]byte, 32)
	rand.Read(secret)
	if err := os.WriteFile(filepath.Join(wdir, ".secret"), secret, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	w, err := cluster.Boot(ctx, wdir, func(k string) string {
		if k == "SITEBIN_CLUSTER_LISTEN" {
			return waddr
		}
		return ""
	}, cluster.Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil || w == nil {
		cancel()
		t.Fatalf("writer Boot = %v, %v", w, err)
	}
	t.Cleanup(func() { cancel(); <-w.Done() })
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if c, err := net.DialTimeout("tcp", waddr, time.Second); err == nil {
			c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the writer's listener never opened")
		}
	}
	tok, _, err := cluster.CreateToken(wdir, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if _, err := cluster.Join(context.Background(), dir, cluster.Config{Join: waddr, JoinToken: tok, Name: "node-b"}, ""); err != nil {
		t.Fatal(err)
	}
	return dir
}

// On a joined follower, with the enterprise provider this binary registers:
// a reading command reads the follower's copy and leaves its folder exactly
// as it was, and a writing command is refused before it runs.
func TestCLIOnJoinedFollower(t *testing.T) {
	if p, ok := ext.Get(); !ok {
		t.Fatal("the enterprise build registers no provider")
	} else if _, ok := p.(ext.CLIWriteGate); !ok {
		t.Fatal("the enterprise provider is no CLI write gate")
	}
	dir := joinedFollower(t)
	site := seedReplica(t, dir)
	cfg := dataConfig(t, dir, nil)
	t.Setenv("SITEBIN_DATA_DIR", dir)
	before := storetest.Take(t, dir, storetest.Options{})

	var out bytes.Buffer
	if err := listSites(readStore(cfg), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), site.ViewID) {
		t.Fatalf("list did not read the follower's copy:\n%s", out.String())
	}
	err := gated(dir, io.Discard, func(ext.CLIWrites) error {
		t.Error("a writing command ran on a follower")
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "not the writer") || !strings.HasSuffix(err.Error(), "run this on the writer, node-a") {
		t.Fatalf("gate: err = %v", err)
	}
	if err := backup(filepath.Join(t.TempDir(), "b.tar.gz")); err == nil || !strings.Contains(err.Error(), "node-a") {
		t.Fatalf("backup on a follower: err = %v", err)
	}
	if diff := storetest.Diff(before, storetest.Take(t, dir, storetest.Options{})); len(diff) > 0 {
		t.Fatalf("the CLI changed the follower's folder:\n%s", strings.Join(diff, "\n"))
	}
}

// With the enterprise provider: a `sitebin lock` on the writer whose node
// is demoted after the gate let it through (the state now names another
// writer) refuses its write, and the site is left as it was.
func TestGatedCommandStopsWritingWhenDemotedEE(t *testing.T) {
	dir := t.TempDir()
	if _, err := cluster.Init(dir, cluster.InitOptions{Name: "node-a", Address: "127.0.0.1:7443", Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	site := seedReplica(t, dir)
	cfg := dataConfig(t, dir, nil)
	id, err := cluster.LoadIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	err = gated(dir, io.Discard, func(w ext.CLIWrites) error {
		if w.Check == nil {
			t.Error("the writer's gate gave no check")
		}
		other := ids.New()
		if _, err := cluster.NewStateStore(dir).Update(id.NodeID, func(st *cluster.State) error {
			st.Nodes = append(st.Nodes, cluster.NodeEntry{ID: other, Name: "node-b",
				Fingerprint: "sha256:" + strings.Repeat("ab", 32), JoinedAt: time.Now()})
			st.Writer = other
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return lockSite(writeStore(cfg, w), &bytes.Buffer{}, site.ViewID, "kit")
	})
	if !errors.Is(err, store.ErrFollower) || !strings.Contains(err.Error(), "no longer the writer") {
		t.Fatalf("lock after the demotion: err = %v", err)
	}
	st, err := store.New(dir, cfg.BaseDomain, cfg.MaxSiteBytes, cfg.MaxFiles)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := st.ByViewID(site.ViewID); err != nil || got.Meta.Locked != nil {
		t.Fatalf("the refused lock landed: %v", err)
	}
}
