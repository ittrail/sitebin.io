//go:build ee

package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/storetest"
)

// noGate fails unless CLIWrites on dir answers "no gate" (no observer, no
// finish, no check, no error) and leaves the folder exactly as it was.
func noGate(t *testing.T, dir string) {
	t.Helper()
	before := storetest.Take(t, dir, storetest.Options{})
	w, err := CLIWrites(dir)
	if w.Observe != nil || w.Finish != nil || w.Check != nil || err != nil {
		t.Fatalf("CLIWrites = %v, %v, %v, %v; want none and no error", w.Observe != nil, w.Finish != nil, w.Check != nil, err)
	}
	if diff := storetest.Diff(before, storetest.Take(t, dir, storetest.Options{})); len(diff) > 0 {
		t.Fatalf("CLIWrites changed the folder:\n%s", strings.Join(diff, "\n"))
	}
}

// inboxNames lists the change notes in dir's inbox, without reading them.
func inboxNames(t *testing.T, dir string) []os.DirEntry {
	t.Helper()
	ents, err := os.ReadDir(filepath.Join(dir, filepath.FromSlash(units.InboxDir)))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return ents
}

// inboxNotes reads every change note in dir's inbox. A note a drain removed
// since the listing is skipped.
func inboxNotes(t *testing.T, dir string) []repl.Inbox {
	t.Helper()
	ents := inboxNames(t, dir)
	var out []repl.Inbox
	for _, e := range ents {
		b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(units.InboxDir), e.Name()))
		if errors.Is(err, os.ErrNotExist) {
			continue // drained since the listing
		}
		if err != nil {
			t.Fatal(err)
		}
		var in repl.Inbox
		if err := json.Unmarshal(b, &in); err != nil {
			t.Fatalf("note %s: %v", e.Name(), err)
		}
		out = append(out, in)
	}
	return out
}

// A single instance has no gate: an empty folder, an instance from before
// cluster mode and a folder that left its cluster all answer no gate, and
// not one byte changes.
func TestCLIWritesSingleInstance(t *testing.T) {
	empty := t.TempDir()
	noGate(t, empty)
	if ents, _ := os.ReadDir(empty); len(ents) != 0 {
		t.Fatalf("the empty folder holds %v", ents)
	}
	noGate(t, preClusterFolder(t))

	left := preClusterFolder(t)
	if err := writeDurable(abs(left, LeftFile), []byte(`{"cluster_id":"c"}`+"\n")); err != nil {
		t.Fatal(err)
	}
	noGate(t, left)
}

// On a joined follower the gate refuses, names the cluster and the writer,
// and reads its answer from the cluster files without touching the folder.
func TestCLIWritesFollowerRefuses(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	dir := t.TempDir()
	st, err := Join(context.Background(), dir, joinCfg(w, newToken(t, w), "node-b", "127.0.0.1:7444"), "test")
	if err != nil {
		t.Fatal(err)
	}
	before := storetest.Take(t, dir, storetest.Options{})
	cw, err := CLIWrites(dir)
	if cw.Observe != nil || cw.Finish != nil || cw.Check != nil {
		t.Fatal("a follower got observers")
	}
	want := fmt.Sprintf("not the writer: this node is a follower of cluster %s; run this on the writer, node-a", st.ClusterID)
	if err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q", err, want)
	}
	if diff := storetest.Diff(before, storetest.Take(t, dir, storetest.Options{})); len(diff) > 0 {
		t.Fatalf("the gate changed the follower's folder:\n%s", strings.Join(diff, "\n"))
	}
}

// On the writer, the units a command changed reach the journal: the store
// tells observe, finish writes one change note, and the writer's inbox drain
// marks them.
func TestCLIWritesWriterInbox(t *testing.T) {
	dir := t.TempDir()
	cs, err := Init(dir, initOpts())
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.New(dir, "sitebin.example", 1<<20, 100)
	if err != nil {
		t.Fatal(err)
	}
	site, _, err := st.Create()
	if err != nil {
		t.Fatal(err)
	}

	w, err := CLIWrites(dir)
	if err != nil || w.Observe == nil || w.Finish == nil || w.Check == nil {
		t.Fatalf("CLIWrites on the writer = %v, %v, %v, %v", w.Observe != nil, w.Finish != nil, w.Check != nil, err)
	}
	// What `sitebin lock` does: lockSite's SetLock on a store observed and
	// checked.
	st.OnUnitChanged(w.Observe)
	st.SetWriteCheck(w.Check)
	if _, err := st.SetLock(site, &store.SiteLock{Reason: "kit", By: store.LockByAdmin}); err != nil {
		t.Fatal(err)
	}
	if err := w.Finish(); err != nil {
		t.Fatal(err)
	}
	notes := inboxNotes(t, dir)
	if len(notes) != 1 {
		t.Fatalf("%d change notes, want 1", len(notes))
	}
	if want := []repl.InboxUnit{{Unit: store.SiteUnit(site.ViewID), Fast: true}}; !slices.Equal(notes[0].Units, want) {
		t.Fatalf("note = %+v, want %+v", notes[0].Units, want)
	}

	// The running writer's drain hands it to the journal.
	j, err := journal.Open(filepath.Join(dir, filepath.FromSlash(units.JournalDir)), cs.Epoch, journal.Options{Logger: quietLogger()})
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	rw, err := repl.NewWriter(repl.WriterOptions{DataDir: dir, Journal: j, Logger: quietLogger()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { rw.RunInbox(ctx, 10*time.Millisecond, nil); close(done) }()
	defer func() { cancel(); <-done }()
	// Drained is no note listed. The notes are not read here: on Windows a
	// note the drain is removing cannot be opened ("access denied").
	waitUntil(t, "the inbox is drained", func() bool { return len(inboxNames(t, dir)) == 0 })
	waitUntil(t, "the journal holds the site's unit", func() bool {
		recs, _, err := j.After(journal.Position{Epoch: cs.Epoch}, 100)
		if err != nil {
			return false
		}
		return slices.ContainsFunc(recs, func(r journal.Record) bool { return r.Unit == store.SiteUnit(site.ViewID) })
	})
}

// A unit heard twice is noted once, fast when it was ever heard fast.
func TestCLIWritesDeduplicates(t *testing.T) {
	dir := t.TempDir()
	if _, err := Init(dir, initOpts()); err != nil {
		t.Fatal(err)
	}
	w, err := CLIWrites(dir)
	if err != nil {
		t.Fatal(err)
	}
	w.Observe(store.UnitZones, false)
	w.Observe(store.UnitZones, true)
	w.Observe(store.UnitZones, false)
	w.Observe("site/abc/stats", false)
	w.Observe("site/abc/stats", false)
	if err := w.Finish(); err != nil {
		t.Fatal(err)
	}
	notes := inboxNotes(t, dir)
	if len(notes) != 1 {
		t.Fatalf("%d change notes, want 1", len(notes))
	}
	want := []repl.InboxUnit{{Unit: "site/abc/stats", Fast: false}, {Unit: store.UnitZones, Fast: true}}
	if !slices.Equal(notes[0].Units, want) {
		t.Fatalf("note = %+v, want %+v", notes[0].Units, want)
	}
}

// A writing command that changed nothing leaves no note, and no inbox
// folder either: past the CLI lock file the gate holds, finish changes
// nothing.
func TestCLIWritesNothingObserved(t *testing.T) {
	dir := t.TempDir()
	if _, err := Init(dir, initOpts()); err != nil {
		t.Fatal(err)
	}
	w, err := CLIWrites(dir)
	if err != nil || w.Finish == nil {
		t.Fatalf("finish = %v, err = %v", w.Finish != nil, err)
	}
	before := storetest.Take(t, dir, storetest.Options{})
	if err := w.Finish(); err != nil {
		t.Fatal(err)
	}
	if diff := storetest.Diff(before, storetest.Take(t, dir, storetest.Options{})); len(diff) > 0 {
		t.Fatalf("finish with nothing observed changed the folder:\n%s", strings.Join(diff, "\n"))
	}
}

// fakeCLIClock makes the CLI check's clock now, and returns a function that
// moves it on.
func fakeCLIClock(t *testing.T) (advance func(time.Duration)) {
	t.Helper()
	now := time.Now()
	old := cliNow
	cliNow = func() time.Time { return now }
	t.Cleanup(func() { cliNow = old })
	return func(d time.Duration) { now = now.Add(d) }
}

// demoteState rewrites dir's cluster.json to name another member the
// writer, as the state a switchover leaves on the old writer.
func demoteState(t *testing.T, dir string) {
	t.Helper()
	rewriteState(t, dir, func(st *State) {
		other := NodeEntry{ID: ids.New(), Name: "node-z", Fingerprint: "sha256:" + strings.Repeat("cd", 32), JoinedAt: time.Now()}
		st.Nodes = append(st.Nodes, other)
		st.Writer = other.ID
		st.Revision++
	})
}

// TestCLIWritesCheckRefusesAfterDemotion: the gate passes on the writer;
// once the state names another writer, Check refuses, wrapping
// store.ErrFollower, from the next re-read on: at most a second later.
func TestCLIWritesCheckRefusesAfterDemotion(t *testing.T) {
	dir := t.TempDir()
	cs, err := Init(dir, initOpts())
	if err != nil {
		t.Fatal(err)
	}
	advance := fakeCLIClock(t)
	w, err := CLIWrites(dir)
	if err != nil || w.Check == nil {
		t.Fatalf("the writer's gate: check %v, err %v", w.Check != nil, err)
	}
	defer w.Finish()
	if err := w.Check(); err != nil {
		t.Fatalf("Check on the writer: %v", err)
	}
	demoteState(t, dir)
	if err := w.Check(); err != nil {
		t.Fatalf("Check re-read within the second: %v", err)
	}
	advance(time.Second)
	err = w.Check()
	if !errors.Is(err, store.ErrFollower) || !strings.Contains(err.Error(), "this node is no longer the writer of cluster "+cs.ClusterID) {
		t.Fatalf("Check after the demotion: %v", err)
	}
	if err2 := w.Check(); !errors.Is(err2, store.ErrFollower) {
		t.Fatalf("a refusal is not kept: %v", err2)
	}
}

// TestCLIWritesCheckFailsClosedOnAReadError: when the cluster files cannot
// be read, Check refuses, wrapping store.ErrFollower; the error is kept for
// at most a second, and read again then. Readable files let the command go
// on: a read error is no refusal.
func TestCLIWritesCheckFailsClosedOnAReadError(t *testing.T) {
	dir := t.TempDir()
	if _, err := Init(dir, initOpts()); err != nil {
		t.Fatal(err)
	}
	advance := fakeCLIClock(t)
	w, err := CLIWrites(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Finish()
	if err := w.Check(); err != nil {
		t.Fatalf("Check on the writer: %v", err)
	}
	state := filepath.Join(dir, filepath.FromSlash(StateFile))
	good, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeDurable(state, []byte("{")); err != nil {
		t.Fatal(err)
	}
	advance(time.Second)
	err = w.Check()
	if !errors.Is(err, store.ErrFollower) || !strings.Contains(err.Error(), "cannot read the cluster files") {
		t.Fatalf("Check with unreadable cluster files: %v", err)
	}
	if err := writeDurable(state, good); err != nil {
		t.Fatal(err)
	}
	advance(time.Second - time.Millisecond)
	if err := w.Check(); !errors.Is(err, store.ErrFollower) {
		t.Fatalf("the read error is kept until the next read, within the second: %v", err)
	}
	advance(time.Millisecond)
	if err := w.Check(); err != nil {
		t.Fatalf("Check once the files read again: %v", err)
	}
}

// TestCLIWritesRefusedDuringASwitchover: while HandoverFile exists, or a
// switchover holds the CLI lock, the gate refuses; a switchover that
// begins while a command runs makes its Check refuse.
func TestCLIWritesRefusedDuringASwitchover(t *testing.T) {
	dir := t.TempDir()
	if _, err := Init(dir, initOpts()); err != nil {
		t.Fatal(err)
	}
	const refusal = "a switchover is running on this node; try again once it is done"
	handover := abs(dir, HandoverFile)
	if err := writeDurable(handover, []byte(`{"step":"holding"}`+"\n")); err != nil {
		t.Fatal(err)
	}
	w, err := CLIWrites(dir)
	if err == nil || err.Error() != refusal || w.Observe != nil || w.Finish != nil || w.Check != nil {
		t.Fatalf("gate during a switchover: err %v", err)
	}
	if err := os.Remove(handover); err != nil {
		t.Fatal(err)
	}

	release, err := holdCLIExclusive(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := CLIWrites(dir); err == nil || err.Error() != refusal {
		t.Fatalf("gate while a switchover holds the CLI lock: err %v", err)
	}
	release()

	w, err = CLIWrites(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Finish()
	if err := writeDurable(handover, []byte(`{"step":"holding"}`+"\n")); err != nil {
		t.Fatal(err)
	}
	if err := w.Check(); !errors.Is(err, store.ErrFollower) || !strings.Contains(err.Error(), "a switchover is running on this node") {
		t.Fatalf("Check during a switchover: %v", err)
	}
}

// TestRoleOfPending: while the pending marker exists, RoleOf answers
// pending.
func TestRoleOfPending(t *testing.T) {
	dir := t.TempDir()
	if _, err := Init(dir, initOpts()); err != nil {
		t.Fatal(err)
	}
	if r, err := RoleOf(dir); err != nil || r != "writer" {
		t.Fatalf("RoleOf = %q, %v", r, err)
	}
	if err := writeDurable(abs(dir, store.ClusterPendingFile), nil); err != nil {
		t.Fatal(err)
	}
	if r, err := RoleOf(dir); err != nil || r != "pending" {
		t.Fatalf("RoleOf with the pending marker = %q, %v", r, err)
	}
}

// TestCLIWritesRefusedOnAPendingNode: a node that waits to resume as the
// writer refuses every writing command.
func TestCLIWritesRefusedOnAPendingNode(t *testing.T) {
	dir := t.TempDir()
	if _, err := Init(dir, initOpts()); err != nil {
		t.Fatal(err)
	}
	if err := writeDurable(abs(dir, PendingFile), nil); err != nil {
		t.Fatal(err)
	}
	w, err := CLIWrites(dir)
	const want = "this node waits to resume as the writer; run sitebin cluster resume first, or wait for it"
	if err == nil || err.Error() != want || w.Finish != nil {
		t.Fatalf("gate on a pending node: err %v", err)
	}
}

// TestCLILockSharedAndExclusive: two shared holders at once; an exclusive
// hold waits for both, and fails after its wait while one stays; while it
// is held, a shared hold is ErrCLILocked at once. Finish releases a
// command's hold.
func TestCLILockSharedAndExclusive(t *testing.T) {
	dir := t.TempDir()
	// each shared hold is released once, by the test or, when it failed
	// first, before the folder is removed (Windows keeps a held file)
	shared := func() func() {
		release, err := holdCLIShared(dir)
		if err != nil {
			t.Fatalf("a shared holder: %v", err)
		}
		var once sync.Once
		r := func() { once.Do(release) }
		t.Cleanup(r)
		return r
	}
	r1, r2 := shared(), shared()
	const wait = 300 * time.Millisecond
	start := time.Now()
	if _, err := holdCLIExclusive(dir, wait); err == nil {
		t.Fatal("an exclusive hold beside two shared ones")
	}
	if d := time.Since(start); d < wait || d > 10*time.Second {
		t.Errorf("the exclusive hold failed after %v, want its wait of %v", d, wait)
	}

	// While one shared hold stays, the exclusive one keeps trying and
	// keeps failing: two tries made after the first shared hold was
	// released (the second began after the first was seen), and no result.
	tried := make(chan struct{}, 1)
	cliLockTried = func() {
		select {
		case tried <- struct{}{}:
		default:
		}
	}
	t.Cleanup(func() { cliLockTried = nil })
	got := make(chan error, 1)
	var release func()
	go func() {
		var err error
		release, err = holdCLIExclusive(dir, 20*time.Second)
		got <- err
	}()
	r1()
	select {
	case <-tried: // a try that may have begun before the release
	default:
	}
	for n := 0; n < 2; {
		select {
		case <-tried:
			n++
		case err := <-got:
			t.Fatalf("the exclusive hold came while a shared one stays: %v", err)
		case <-time.After(20 * time.Second):
			t.Fatal("the exclusive hold stopped trying")
		}
	}
	r2()
	select {
	case err := <-got:
		if err != nil {
			t.Fatalf("the exclusive hold after both were released: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the exclusive hold never came")
	}
	start = time.Now()
	if _, err := holdCLIShared(dir); !errors.Is(err, ErrCLILocked) {
		t.Fatalf("a shared hold beside the exclusive one: %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("the shared hold waited %v", d)
	}
	release()

	node := t.TempDir()
	if _, err := Init(node, initOpts()); err != nil {
		t.Fatal(err)
	}
	w, err := CLIWrites(node)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := holdCLIExclusive(node, 200*time.Millisecond); err == nil {
		t.Fatal("an exclusive hold beside a running command")
	}
	if err := w.Finish(); err != nil {
		t.Fatal(err)
	}
	ex, err := holdCLIExclusive(node, 5*time.Second)
	if err != nil {
		t.Fatalf("after Finish: %v", err)
	}
	ex()
}

// The store names the cluster files it reads by its own constants; they
// are this package's paths.
func TestClusterPathsAreTheStores(t *testing.T) {
	for _, c := range [][2]string{
		{strings.SplitN(StateFile, "/", 2)[0], store.ClusterDir},
		{StateFile, store.ClusterStateFile},
		{IDFile, store.ClusterIDFile},
		{PendingFile, store.ClusterPendingFile},
		{RestoredFile, store.ClusterRestoredFile},
		{units.JournalDir, store.ClusterJournalDir},
		{units.StagingDir, store.ClusterStagingDir},
		{NodeFile, store.ClusterNodeFile},
		{CLILockFile, store.ClusterCLILockFile},
		{NodeDir + "/replicas", store.ClusterReplicasDir},
		{dbreplica.NotHereDir, store.ClusterNotHereDir},
	} {
		if c[0] != c[1] {
			t.Errorf("cluster path %q, store's %q", c[0], c[1])
		}
	}
}
