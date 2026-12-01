//go:build ee

package ee

import (
	"context"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster"
	"github.com/ittrail/sitebin.io/internal/ext"
)

func TestProviderAddsTheClusterCommandGroup(t *testing.T) {
	var cp ext.CommandProvider = newProvider()
	c, ok := cp.Command("cluster")
	if !ok || c.Run == nil || !strings.HasPrefix(c.Usage, "usage: sitebin cluster") {
		t.Fatalf("cluster group = %+v, %v", c, ok)
	}
	if _, ok := cp.Command("frob"); ok {
		t.Fatal("an unknown group was found")
	}
}

func TestProviderBootSingleInstanceReturns(t *testing.T) {
	p := newProvider()
	if err := p.Boot(context.Background(), t.TempDir()); err != nil || p.cluster != nil {
		t.Fatalf("Boot = %v, cluster = %v", err, p.cluster)
	}
}

func TestProviderBootUnsetsJoinToken(t *testing.T) {
	t.Setenv("SITEBIN_CLUSTER_JOIN_TOKEN", "secret-token")
	if err := newProvider().Boot(context.Background(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if v := os.Getenv("SITEBIN_CLUSTER_JOIN_TOKEN"); v != "" {
		t.Fatalf("the token is still in the environment: %q", v)
	}
}

func freeClusterAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// followerFolder runs a writer in-process and joins a fresh folder to it
// (without starting the follower). The environment is set for Boot.
func followerFolder(t *testing.T) string {
	t.Helper()
	wdir := t.TempDir()
	waddr := freeClusterAddr(t)
	if _, err := cluster.Init(wdir, cluster.InitOptions{Name: "node-a", Address: waddr, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	w, err := cluster.Boot(ctx, wdir, func(k string) string {
		if k == "SITEBIN_CLUSTER_LISTEN" {
			return waddr
		}
		return ""
	}, cluster.Options{})
	if err != nil || w == nil {
		cancel()
		t.Fatalf("writer Boot = %v, %v", w, err)
	}
	t.Cleanup(func() { cancel(); <-w.Done() })
	tok, _, err := cluster.CreateToken(wdir, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cfg := cluster.Config{Join: waddr, JoinToken: tok, Name: "node-b"}
	if _, err := cluster.Join(context.Background(), dir, cfg, ""); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SITEBIN_CLUSTER_LISTEN", freeClusterAddr(t))
	return dir
}

func TestProviderBootFollowerBlocks(t *testing.T) {
	dir := followerFolder(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	res := make(chan error, 1)
	go func() { res <- newProvider().Boot(ctx, dir) }()
	select {
	case err := <-res:
		t.Fatalf("a follower's Boot returned: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-res:
		if err != nil {
			t.Fatalf("Boot after cancel = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Boot did not return after cancel")
	}
}

func TestProviderBootEndsWhenNodeLeaves(t *testing.T) {
	dir := followerFolder(t)
	res := make(chan error, 1)
	go func() { res <- newProvider().Boot(context.Background(), dir) }()
	select {
	case err := <-res:
		t.Fatalf("a follower's Boot returned: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if _, err := cluster.Leave(context.Background(), dir, cluster.Options{}, cluster.LeaveOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-res:
		if err == nil || !strings.Contains(err.Error(), "left cluster") {
			t.Fatalf("Boot = %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Boot did not end after the node left")
	}
}
