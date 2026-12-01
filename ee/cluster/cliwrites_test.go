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
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/storetest"
)

// noGate fails unless CLIWrites on dir answers "no gate" (nil, nil, nil)
// and leaves the folder exactly as it was.
func noGate(t *testing.T, dir string) {
	t.Helper()
	before := storetest.Take(t, dir, storetest.Options{})
	observe, finish, err := CLIWrites(dir)
	if observe != nil || finish != nil || err != nil {
		t.Fatalf("CLIWrites = %v, %v, %v; want nil, nil, nil", observe != nil, finish != nil, err)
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
// cluster mode and a folder that left its cluster all answer nil, nil, nil,
// and not one byte changes.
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
	observe, finish, err := CLIWrites(dir)
	if observe != nil || finish != nil {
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

	observe, finish, err := CLIWrites(dir)
	if err != nil || observe == nil || finish == nil {
		t.Fatalf("CLIWrites on the writer = %v, %v, %v", observe != nil, finish != nil, err)
	}
	// What `sitebin lock` does: lockSite's SetLock on a store observed.
	st.OnUnitChanged(observe)
	if _, err := st.SetLock(site, &store.SiteLock{Reason: "kit", By: store.LockByAdmin}); err != nil {
		t.Fatal(err)
	}
	if err := finish(); err != nil {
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
	go func() { rw.RunInbox(ctx, 10*time.Millisecond); close(done) }()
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
	observe, finish, err := CLIWrites(dir)
	if err != nil {
		t.Fatal(err)
	}
	observe(store.UnitZones, false)
	observe(store.UnitZones, true)
	observe(store.UnitZones, false)
	observe("site/abc/stats", false)
	observe("site/abc/stats", false)
	if err := finish(); err != nil {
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
// folder either.
func TestCLIWritesNothingObserved(t *testing.T) {
	dir := t.TempDir()
	if _, err := Init(dir, initOpts()); err != nil {
		t.Fatal(err)
	}
	before := storetest.Take(t, dir, storetest.Options{})
	_, finish, err := CLIWrites(dir)
	if err != nil || finish == nil {
		t.Fatalf("finish = %v, err = %v", finish != nil, err)
	}
	if err := finish(); err != nil {
		t.Fatal(err)
	}
	if diff := storetest.Diff(before, storetest.Take(t, dir, storetest.Options{})); len(diff) > 0 {
		t.Fatalf("finish with nothing observed changed the folder:\n%s", strings.Join(diff, "\n"))
	}
}
