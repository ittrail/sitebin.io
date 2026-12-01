//go:build ee

package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster"
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/storetest"
)

// agentWriterFor is the Writer the enterprise agent runs with for the data
// folder dir.
func agentWriterFor(t *testing.T, dir string) func() error {
	t.Helper()
	s, err := parseAgent([]string{"-data", dir, "-source", "dir", "-dir", t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if s.cfg.Writer == nil {
		t.Fatal("the enterprise agent has no Writer")
	}
	return s.cfg.Writer
}

// initWriter makes dir the writer of a new cluster, node-a.
func initWriter(t *testing.T, dir string) {
	t.Helper()
	if _, err := cluster.Init(dir, cluster.InitOptions{Name: "node-a", Address: "127.0.0.1:7443", Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

// cliLockFree fails unless an exclusive hold of dir's CLI lock succeeds at
// once: nobody holds it, shared or not.
func cliLockFree(t *testing.T, dir string) {
	t.Helper()
	if !tryExclusiveCLILock(t, dir) {
		t.Error("the node's CLI lock is held after the Writer answered")
	}
}

// The enterprise agent's Writer is the cluster's CLI write gate: it refuses
// on a follower and on a node that waits to resume as the writer, lets the
// writer and a single instance through, and holds the node's CLI lock in
// none of these cases once it has answered (a switchover's exclusive hold
// would wait on the agent, which never ends).
func TestAgentWiresTheGate(t *testing.T) {
	t.Run("follower", func(t *testing.T) {
		dir := joinedFollower(t)
		err := agentWriterFor(t, dir)()
		if err == nil || !strings.HasPrefix(err.Error(), "not the writer: this node is a follower of cluster ") || !strings.HasSuffix(err.Error(), "; run this on the writer, node-a") {
			t.Fatalf("Writer on a follower = %v", err)
		}
		cliLockFree(t, dir)
	})
	t.Run("pending", func(t *testing.T) {
		dir := t.TempDir()
		initWriter(t, dir)
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(store.ClusterPendingFile)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		const want = "this node waits to resume as the writer; run sitebin cluster resume first, or wait for it"
		if err := agentWriterFor(t, dir)(); err == nil || err.Error() != want {
			t.Fatalf("Writer on a pending node = %v, want %q", err, want)
		}
		cliLockFree(t, dir)
	})
	t.Run("writer", func(t *testing.T) {
		dir := t.TempDir()
		initWriter(t, dir)
		w := agentWriterFor(t, dir)
		// The probe sees a held lock: a writing command's shared hold.
		held, err := cluster.CLIWrites(dir)
		if err != nil {
			t.Fatal(err)
		}
		if tryExclusiveCLILock(t, dir) {
			t.Fatal("an exclusive hold succeeded while a command held the lock")
		}
		if err := held.Finish(); err != nil {
			t.Fatal(err)
		}
		if err := w(); err != nil {
			t.Fatalf("Writer on the writer = %v", err)
		}
		cliLockFree(t, dir)
		if ents, err := os.ReadDir(filepath.Join(dir, "cluster", "inbox")); err == nil && len(ents) > 0 {
			t.Errorf("the Writer left change notes: %v", ents)
		}
	})
	t.Run("single instance", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "cluster"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(store.ClusterIDFile)), []byte("the-id\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		before := storetest.Take(t, dir, storetest.Options{})
		if err := agentWriterFor(t, dir)(); err != nil {
			t.Fatalf("Writer on a single instance = %v", err)
		}
		if diff := storetest.Diff(before, storetest.Take(t, dir, storetest.Options{})); len(diff) > 0 {
			t.Fatalf("the Writer changed a single instance's folder:\n%s", strings.Join(diff, "\n"))
		}
	})
}

// The agent runs as root. The CLI lock file the gate creates on the writer
// must belong to the data folder's owner, the container's user, or every
// writing command in the container and the switchover could not open it.
func TestAgentWriterGivesTheLockTheDataOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root, as the agent runs")
	}
	dir := t.TempDir()
	initWriter(t, dir)
	if err := filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return os.Lchown(p, 4321, 4322)
	}); err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(dir, filepath.FromSlash(store.ClusterCLILockFile))
	if _, err := os.Lstat(lock); !os.IsNotExist(err) {
		t.Fatalf("the lock file exists before the Writer ran: %v", err)
	}
	if err := agentWriterFor(t, dir)(); err != nil {
		t.Fatal(err)
	}
	if o := ownerOf(lock); o == nil || *o != [2]int{4321, 4322} {
		t.Fatalf("the CLI lock is owned by %v, want 4321:4322", o)
	}
}
