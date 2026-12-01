//go:build ee

package cluster

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func freeAddr(t *testing.T) string {
	t.Helper()
	ln := listenLoopback(t)
	a := ln.Addr().String()
	ln.Close()
	return a
}

func TestBootSingleInstance(t *testing.T) {
	dir := preClusterFolder(t)
	before := treeSnapshot(t, dir)
	// Even a malformed cluster variable is not read without cluster mode.
	n, err := Boot(context.Background(), dir, envOf(map[string]string{"SITEBIN_CLUSTER_LISTEN": "bad", "SITEBIN_CLUSTER_NAME": "!!"}), Options{})
	if n != nil || err != nil {
		t.Fatalf("Boot = %v, %v", n, err)
	}
	if after := treeSnapshot(t, dir); after != before {
		t.Fatalf("Boot changed a single instance's folder:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

func TestBootRefusesLeftFolder(t *testing.T) {
	dir := t.TempDir()
	b, _ := encodeLeft(LeftMarker{ClusterID: "c1", NodeID: "n1", Name: "node-x", LeftAt: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)})
	if err := writeDurable(abs(dir, LeftFile), b); err != nil {
		t.Fatal(err)
	}
	n, err := Boot(context.Background(), dir, envOf(nil), Options{})
	if n != nil || !errors.Is(err, ErrLeft) || !strings.Contains(err.Error(), "node-x") || !strings.Contains(err.Error(), "2026-11-01") {
		t.Fatalf("Boot = %v, %v", n, err)
	}
}

func TestBootStartsWriter(t *testing.T) {
	dir := t.TempDir()
	addr := freeAddr(t)
	if _, err := Init(dir, InitOptions{Name: "node-a", Address: addr, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	n, err := Boot(ctx, dir, envOf(map[string]string{"SITEBIN_CLUSTER_LISTEN": addr}), Options{Logger: quietLogger()})
	if err != nil || n == nil {
		t.Fatalf("Boot = %v, %v", n, err)
	}
	t.Cleanup(func() { cancel(); <-n.Done() })
	if r, err := n.Role(); err != nil || r != RoleWriter {
		t.Fatalf("role = %v, %v", r, err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		c, err := tls.Dial("tcp", addr, &tls.Config{InsecureSkipVerify: true})
		if err == nil {
			c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no TLS listener at %s: %v", addr, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestBootJoinsFromEnvironment(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	dir := t.TempDir()
	addr := freeAddr(t)
	ctx, cancel := context.WithCancel(context.Background())
	n, err := Boot(ctx, dir, envOf(map[string]string{
		"SITEBIN_CLUSTER_JOIN": w.addr, "SITEBIN_CLUSTER_JOIN_TOKEN": newToken(t, w),
		"SITEBIN_CLUSTER_NAME": "node-b", "SITEBIN_CLUSTER_LISTEN": addr, "SITEBIN_CLUSTER_ADDRESS": addr,
	}), Options{Logger: quietLogger()})
	if err != nil || n == nil {
		t.Fatalf("Boot = %v, %v", n, err)
	}
	t.Cleanup(func() { cancel(); <-n.Done() })
	if r, _ := n.Role(); r != RoleFollower {
		t.Fatalf("role = %v", r)
	}
	st, err := w.node.State()
	if err != nil {
		t.Fatal(err)
	}
	if e, ok := st.Find("node-b"); !ok || e.ID != n.Self().NodeID {
		t.Fatalf("the writer does not list the node: %+v", st.Nodes)
	}
}

func TestBootIgnoresJoinWhenMember(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	dir := t.TempDir()
	if _, err := Join(context.Background(), dir, joinCfg(w, newToken(t, w), "node-b", ""), ""); err != nil {
		t.Fatal(err)
	}
	tok := newToken(t, w)
	var logs syncBuf
	ctx, cancel := context.WithCancel(context.Background())
	n, err := Boot(ctx, dir, envOf(map[string]string{
		"SITEBIN_CLUSTER_JOIN": w.addr, "SITEBIN_CLUSTER_JOIN_TOKEN": tok, "SITEBIN_CLUSTER_LISTEN": freeAddr(t),
	}), Options{Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	if err != nil || n == nil {
		t.Fatalf("Boot = %v, %v", n, err)
	}
	t.Cleanup(func() { cancel(); <-n.Done() })
	if !strings.Contains(logs.String(), "SITEBIN_CLUSTER_JOIN is ignored: this node is already a member of cluster ") {
		t.Fatalf("log = %q", logs.String())
	}
	// The token was never presented, so it still works.
	if _, err := Join(context.Background(), t.TempDir(), joinCfg(w, tok, "node-c", ""), ""); err != nil {
		t.Fatalf("the token was spent: %v", err)
	}
}

func TestBootJoinFailureAborts(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	tok := newToken(t, w)
	if _, err := Join(context.Background(), t.TempDir(), joinCfg(w, tok, "node-b", ""), ""); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	n, err := Boot(context.Background(), dir, envOf(map[string]string{
		"SITEBIN_CLUSTER_JOIN": w.addr, "SITEBIN_CLUSTER_JOIN_TOKEN": tok, "SITEBIN_CLUSTER_NAME": "node-c",
	}), Options{Logger: quietLogger()})
	if n != nil || err == nil || !strings.Contains(err.Error(), "TOKEN_INVALID") {
		t.Fatalf("Boot = %v, %v", n, err)
	}
	if strings.Contains(err.Error(), tok) {
		t.Fatal("the error carries the token")
	}
	if has, _ := fileExists(abs(dir, StateFile)); has {
		t.Fatal("a failed join left a cluster.json")
	}
}

func TestBootMalformedConfigAborts(t *testing.T) {
	dir := t.TempDir()
	if _, err := Init(dir, InitOptions{Name: "node-a", Address: "127.0.0.1:7443", Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	n, err := Boot(context.Background(), dir, envOf(map[string]string{"SITEBIN_CLUSTER_LISTEN": "bad"}), Options{})
	if n != nil || err == nil || !strings.Contains(err.Error(), "SITEBIN_CLUSTER_LISTEN") {
		t.Fatalf("Boot = %v, %v", n, err)
	}
}
