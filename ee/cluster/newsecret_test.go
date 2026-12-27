//go:build ee

package cluster

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/repl"
)

func secretOf(t *testing.T, dir string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, SecretFile))
	if err != nil || len(b) != 32 {
		t.Fatalf("the secret in %s: %d bytes, %v", dir, len(b), err)
	}
	return b
}

func waitEnd(t *testing.T, n *testNode, want error) {
	t.Helper()
	select {
	case err := <-n.node.Ended():
		if err == nil || err.Error() != want.Error() {
			t.Fatalf("Ended yielded %v, want %v", err, want)
		}
	case <-time.After(time.Minute):
		t.Fatalf("the node did not end\nlog:\n%s", tail(n.logs.String()))
	}
}

// Removing a node gives the cluster a new CA key and a new instance secret: the
// running writer replaces the CA and ends, has another secret after its start, and
// the follower that stays ends with it. The writer then runs on: one removal, one
// restart.
func TestRemovingANodeReplacesTheSecret(t *testing.T) {
	t.Parallel()
	w, fs, root := bootCluster(t, 2, func(r *rig) {
		r.follower = func(o *repl.FollowerOptions) { o.Reconcile = 24 * time.Hour }
	})
	stays, goes := fs[0], fs[1]
	waitSynced(t, w, stays, 2*time.Minute)
	old := secretOf(t, w.dir)
	if !bytes.Equal(old, secretOf(t, goes.dir)) {
		t.Fatal("the followers do not hold the writer's secret: nothing to test")
	}

	pollOnce(t, w.node)
	out := mustCLI(t, w.dir, nil, "remove", goes.node.Self().Name)
	if !strings.Contains(out, "gets a new instance secret") {
		t.Fatalf("remove: %q", out)
	}
	// The CA was replaced before that, and the follower that stays has the new one.
	fresh := caOf(t, w.dir)
	if sameCA(fresh, caOf(t, goes.dir)) {
		t.Fatal("the CA is the one the removed node has")
	}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if got := caOf(t, stays.dir); sameCA(got, fresh) && got.Key.Equal(fresh.Key) {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("the follower that stays does not get the new CA\nlog:\n%s", tail(stays.logs.String()))
		}
	}
	waitEnd(t, w, errNewSecret)
	if !bytes.Equal(old, secretOf(t, w.dir)) {
		t.Fatal("the secret on disk changed under the running writer")
	}
	w.stop()

	again := bootNodeAt(t, bootSpec{dir: w.dir, listen: w.listen, address: w.addr, health: w.health, logs: w.logs}, w.opts)
	again.node.AttachLocks(repl.NewLocks(root.Store.ReadUnit, root.Accounts.WithLock, root.Owner.WithLock))
	secret := secretOf(t, w.dir)
	if bytes.Equal(old, secret) {
		t.Fatal("the writer started with the old secret")
	}
	waitEnd(t, stays, errSecretChanged)
	if !bytes.Equal(secret, secretOf(t, stays.dir)) {
		t.Error("the follower that stays does not have the new secret")
	}
	if bytes.Equal(secret, secretOf(t, goes.dir)) {
		t.Error("the removed node got the new secret")
	}
	time.Sleep(2500 * time.Millisecond) // two looks of the watch
	select {
	case err := <-again.node.Ended():
		t.Fatalf("the writer ended a second time: %v", err)
	default:
	}
}

// --keep-secret leaves the secret as it is, and says what follows from that.
func TestRemoveKeepsTheSecretWhenAsked(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	joinNode(t, w, "node-b", "auto", Options{})
	out := mustCLI(t, w.dir, nil, "remove", "--keep-secret", "node-b")
	if !strings.Contains(out, "stays as it is") {
		t.Errorf("remove: %q", out)
	}
	if ok, err := readMarker(w.dir, NewSecretFile, nil); ok || err != nil {
		t.Errorf("a new secret was asked for: %v, %v", ok, err)
	}
}
