package main

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/analytics"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/storetest"
)

// errFollower is what the cluster's gate answers on a follower.
var errFollower = errors.New("not the writer: this node is a follower of cluster c1; run this on the writer, node-a")

// fakeGate is a provider's ext.CLIWriteGate: it refuses with err, or acts as
// the writer's, recording what it hears and how often it is finished. Its
// Check answers demoted once demote was called, and counts its calls.
type fakeGate struct {
	ext.Provider
	err       error
	finishErr error

	mu       sync.Mutex
	calls    int
	dirs     []string
	observed []string
	finished int
	checks   int
	demoted  error
}

func (g *fakeGate) CLIWrites(dataDir string) (ext.CLIWrites, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls++
	g.dirs = append(g.dirs, dataDir)
	if g.err != nil {
		return ext.CLIWrites{}, g.err
	}
	return ext.CLIWrites{
		Observe: func(unit string, _ bool) {
			g.mu.Lock()
			g.observed = append(g.observed, unit)
			g.mu.Unlock()
		},
		Finish: func() error {
			g.mu.Lock()
			g.finished++
			g.mu.Unlock()
			return g.finishErr
		},
		Check: func() error {
			g.mu.Lock()
			defer g.mu.Unlock()
			g.checks++
			return g.demoted
		},
	}, nil
}

// demote makes Check refuse from now on, as the cluster's does once the
// node is no longer the writer.
func (g *fakeGate) demote() {
	g.mu.Lock()
	g.demoted = fmt.Errorf("%w: this node is no longer the writer of cluster c1", store.ErrFollower)
	g.mu.Unlock()
}

func (g *fakeGate) heard() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.observed)
}

func TestWritingCommand(t *testing.T) {
	for _, c := range []struct {
		args []string
		want bool
	}{
		{[]string{"scan", "x"}, false},
		{[]string{"scan", "x", "--lock"}, true},
		{[]string{"scan", "--all", "--lock"}, true},
		{[]string{"scan", "--all"}, false},
		{[]string{"delete", "x"}, true},
		{[]string{"delete", "--force", "x"}, true},
		{[]string{"lock", "x", "reason"}, true},
		{[]string{"unlock", "x"}, true},
		{[]string{"hold", "x"}, true},
		{[]string{"unhold", "x"}, true},
		{[]string{"cleanup"}, true},
		{[]string{"backup"}, true},
		{[]string{"backup", "/tmp/b.tar.gz"}, true},
		{[]string{"restore", "f"}, true},
		{[]string{"databases", "dump"}, true},
		{[]string{"databases", "clear"}, false},
		{[]string{"list"}, false},
		{[]string{"provenance", "x"}, false},
		{[]string{"reports"}, false},
		{[]string{"run"}, false},
		{[]string{"caddyfile"}, false},
		{[]string{"healthcheck"}, false},
		{[]string{"analytics", "import-umami", "x", "f"}, false},
		{[]string{"agent", "-data", "/d"}, false},
		{[]string{"version"}, false},
		{[]string{"cluster", "status"}, false},
	} {
		if got := writingCommand(c.args[0], c.args[1:]); got != c.want {
			t.Errorf("writingCommand(%q) = %v, want %v", c.args, got, c.want)
		}
	}
}

// On a follower, backup and restore refuse with the gate's answer before
// they touch anything: no archive is written, and not one byte of the data
// folder changes.
func TestBackupRefusesOnFollower(t *testing.T) {
	dir := t.TempDir()
	st, err := store.New(dir, "sitebin.example", 1<<20, 100)
	if err != nil {
		t.Fatal(err)
	}
	site, _, err := st.Create()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveFile(site, "index.html", strings.NewReader("<p>hi</p>")); err != nil {
		t.Fatal(err)
	}
	// An archive that would add a file, made before the gate is in place.
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(other, "extra.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "in.tar.gz")
	if err := backupData(other, archive); err != nil {
		t.Fatal(err)
	}

	t.Setenv("SITEBIN_DATA_DIR", dir)
	gate := &fakeGate{err: errFollower}
	withProvider(t, gate)
	before := storetest.Take(t, dir, storetest.Options{})

	out := filepath.Join(t.TempDir(), "out.tar.gz")
	if err := backup(out); !errors.Is(err, errFollower) {
		t.Fatalf("backup: err = %v, want the gate's refusal", err)
	}
	if _, err := os.Stat(out); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a refused backup wrote its archive: %v", err)
	}
	if err := restore(archive); !errors.Is(err, errFollower) {
		t.Fatalf("restore: err = %v, want the gate's refusal", err)
	}
	if diff := storetest.Diff(before, storetest.Take(t, dir, storetest.Options{})); len(diff) > 0 {
		t.Fatalf("a refused command changed the data folder:\n%s", strings.Join(diff, "\n"))
	}
	if gate.calls != 2 || !slices.Equal(gate.dirs, []string{dir, dir}) {
		t.Fatalf("gate asked %d times for %v, want twice for %s", gate.calls, gate.dirs, dir)
	}
}

// On the writer, a backup tells the gate it wrote the backup mark, and
// hands it over once it is done. A restore observes nothing: it runs with
// the server stopped, and the writer's next start makes every follower
// reconcile.
func TestBackupObservesTheMark(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SITEBIN_DATA_DIR", dir)
	gate := &fakeGate{}
	withProvider(t, gate)
	archive := filepath.Join(t.TempDir(), "out.tar.gz")
	if err := backup(archive); err != nil {
		t.Fatal(err)
	}
	if got := gate.heard(); !slices.Equal(got, []string{store.UnitBackupMark}) || gate.finished != 1 {
		t.Fatalf("observed %v, finished %d; want [%s] once", got, gate.finished, store.UnitBackupMark)
	}
	if err := restore(archive); err != nil {
		t.Fatal(err)
	}
	if got := gate.heard(); len(got) != 1 || gate.finished != 2 {
		t.Fatalf("restore observed %v (finished %d), want nothing new", got, gate.finished)
	}
}

// A backup that lacks a site's files is one all the same: its note is there
// and handed over, and only the exit code tells it from a whole one.
func TestABackupWithoutASitesFilesHandsItsNoteOver(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("permission bits do not bind here")
	}
	dir := t.TempDir()
	files := filepath.Join(dir, "sites", "abc", "files")
	if err := os.MkdirAll(files, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(files, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(files, 0o755) })
	t.Setenv("SITEBIN_DATA_DIR", dir)
	gate := &fakeGate{}
	withProvider(t, gate)
	if err := backup(filepath.Join(t.TempDir(), "out.tar.gz")); !errors.Is(err, errWithoutFiles) {
		t.Fatalf("backup = %v", err)
	}
	if got := gate.heard(); !slices.Equal(got, []string{store.UnitBackupMark}) || gate.finished != 1 {
		t.Fatalf("observed %v, finished %d; want [%s] once", got, gate.finished, store.UnitBackupMark)
	}
	for err, want := range map[error]int{nil: 0, errors.New("no space left"): 1, errWithoutFiles: 3} {
		if got := backupExit(err); got != want {
			t.Errorf("exit code %d for %v, want %d", got, err, want)
		}
	}
}

// With no provider (the community build) there is no gate: run runs with no
// observer, its error is the result, and the data folder is left alone.
func TestGatedWithoutProvider(t *testing.T) {
	withProvider(t, nil)
	dir := t.TempDir()
	boom := errors.New("boom")
	var warn bytes.Buffer
	ran := false
	err := gated(dir, &warn, func(w ext.CLIWrites) error {
		ran = true
		if w.Observe != nil || w.Check != nil || w.Finish != nil {
			t.Error("an observer, a check or a finish without a gate")
		}
		return boom
	})
	if !ran || !errors.Is(err, boom) || warn.Len() != 0 {
		t.Fatalf("ran %v, err %v, warning %q", ran, err, warn.String())
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Fatalf("the data folder holds %v", ents)
	}
}

// A refusal stops the command before it runs, and is its result.
func TestGatedRefusalRunsNothing(t *testing.T) {
	withProvider(t, &fakeGate{err: errFollower})
	var warn bytes.Buffer
	err := gated(t.TempDir(), &warn, func(ext.CLIWrites) error {
		t.Error("run ran on a follower")
		return nil
	})
	if !errors.Is(err, errFollower) || warn.Len() != 0 {
		t.Fatalf("err %v, warning %q", err, warn.String())
	}
}

// finish follows run, also when run failed (a partial change is still a
// change). Its error only warns: the result stays run's.
func TestGatedFinishErrorOnlyWarns(t *testing.T) {
	gate := &fakeGate{finishErr: errors.New("disk full")}
	withProvider(t, gate)
	var warn bytes.Buffer
	err := gated(t.TempDir(), &warn, func(w ext.CLIWrites) error {
		w.Observe("site/x", true)
		return nil
	})
	if err != nil {
		t.Fatalf("err = %v: a finish error must not fail the command", err)
	}
	if gate.finished != 1 {
		t.Fatalf("finished %d times", gate.finished)
	}
	if !strings.Contains(warn.String(), "the change is made; the cluster's followers pick it up at their next reconciliation") {
		t.Fatalf("warning = %q", warn.String())
	}

	boom := errors.New("boom")
	warn.Reset()
	err = gated(t.TempDir(), &warn, func(w ext.CLIWrites) error {
		w.Observe("site/y", true)
		return boom
	})
	if !errors.Is(err, boom) || gate.finished != 2 {
		t.Fatalf("err %v, finished %d: a failed run is still finished", err, gate.finished)
	}
}

// A writing command's store tells observe every unit it changes: lock is
// the site's unit.
func TestWriteStoreObservesUnits(t *testing.T) {
	dir := t.TempDir()
	cfg := dataConfig(t, dir, nil)
	seed, err := store.New(dir, cfg.BaseDomain, cfg.MaxSiteBytes, cfg.MaxFiles)
	if err != nil {
		t.Fatal(err)
	}
	site, _, err := seed.Create()
	if err != nil {
		t.Fatal(err)
	}
	gate := &fakeGate{}
	withProvider(t, gate)
	if err := gated(dir, os.Stderr, func(w ext.CLIWrites) error {
		return lockSite(writeStore(cfg, w), &bytes.Buffer{}, site.ViewID, "kit")
	}); err != nil {
		t.Fatal(err)
	}
	if got := gate.heard(); !slices.Contains(got, store.SiteUnit(site.ViewID)) || gate.finished != 1 {
		t.Fatalf("observed %v, finished %d", got, gate.finished)
	}
}

// cleanup's salts prune is a change too: the salts unit is observed.
func TestSweepOnceObservesSalts(t *testing.T) {
	dir := t.TempDir()
	cfg := dataConfig(t, dir, nil)
	salts := filepath.Join(dir, filepath.FromSlash(analytics.SaltsDir))
	if err := os.MkdirAll(salts, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(salts, "2020-01-01"), make([]byte, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	var heard []string
	observe := func(unit string, _ bool) { heard = append(heard, unit) }
	if _, err := sweepOnce(cfg, ext.CLIWrites{Observe: observe}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(heard, store.UnitSalts) {
		t.Fatalf("observed %v, want %s", heard, store.UnitSalts)
	}
	if _, err := os.Stat(filepath.Join(salts, "2020-01-01")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the expired salt is still there: %v", err)
	}
}

// replicaFolder is a follower's copy as the applier leaves it: a site with
// a file, the edit index, and none of the index folders the writer holds
// empty — the applier makes a folder only as the parent of an entry.
func replicaFolder(t *testing.T) (string, *store.Site) {
	t.Helper()
	dir := t.TempDir()
	return dir, seedReplica(t, dir)
}

// seedReplica adds replicaFolder's content to dir.
func seedReplica(t *testing.T, dir string) *store.Site {
	t.Helper()
	w, err := store.New(dir, "sitebin.example", 1<<20, 100)
	if err != nil {
		t.Fatal(err)
	}
	site, _, err := w.Create()
	if err != nil {
		t.Fatal(err)
	}
	if err := w.SaveFile(site, "index.html", strings.NewReader("<p>hi</p>")); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"domain-index", "path-index", "address-index"} {
		if err := os.Remove(filepath.Join(dir, d)); err != nil {
			t.Fatal(err)
		}
	}
	return site
}

// A reading command on a follower writes nothing: list, provenance,
// reports and scan without --lock open their store in follower mode, so
// not a folder appears and not a byte changes.
func TestReadingCommandsOnFollowerWriteNothing(t *testing.T) {
	dir, site := replicaFolder(t)
	cfg := dataConfig(t, dir, nil)
	withProvider(t, &fakeGate{err: errFollower})
	before := storetest.Take(t, dir, storetest.Options{})

	var out bytes.Buffer
	st := readStore(cfg)
	if !st.Follower() {
		t.Fatal("a reading command's store on a follower is not in follower mode")
	}
	if err := listSites(st, &out); err != nil {
		t.Fatal(err)
	}
	if err := showProvenance(readStore(cfg), &out, site.ViewID); err != nil {
		t.Fatal(err)
	}
	if err := listReports(readStore(cfg), &out); err != nil {
		t.Fatal(err)
	}
	if err := scanSites(readStore(cfg), &out, "", true, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), site.ViewID) {
		t.Fatalf("the follower's copy was not read:\n%s", out.String())
	}
	if diff := storetest.Diff(before, storetest.Take(t, dir, storetest.Options{})); len(diff) > 0 {
		t.Fatalf("a reading command changed the follower's folder:\n%s", strings.Join(diff, "\n"))
	}
}

// Without a gate (a single instance, the community build) and on the
// writer, a reading command opens its store as before cluster mode:
// store.New, which makes the index folders it finds missing.
func TestReadStoreSingleInstanceUnchanged(t *testing.T) {
	for name, p := range map[string]ext.Provider{"no provider": nil, "writer": &fakeGate{}} {
		t.Run(name, func(t *testing.T) {
			dir, _ := replicaFolder(t)
			withProvider(t, p)
			st := readStore(dataConfig(t, dir, nil))
			if st.Follower() {
				t.Fatal("the store is in follower mode")
			}
			for _, d := range []string{"domain-index", "path-index", "address-index"} {
				if _, err := os.Stat(filepath.Join(dir, d)); err != nil {
					t.Errorf("%s: %v; store.New makes it, as before", d, err)
				}
			}
		})
	}
}

// TestGatedCommandStopsWritingWhenDemoted: a `sitebin lock` run whose check
// begins refusing mid-run refuses its next write, with the check's error,
// and that write changes nothing. Without a provider there is no check, and
// nothing is asked.
func TestGatedCommandStopsWritingWhenDemoted(t *testing.T) {
	dir := t.TempDir()
	cfg := dataConfig(t, dir, nil)
	seed, err := store.New(dir, cfg.BaseDomain, cfg.MaxSiteBytes, cfg.MaxFiles)
	if err != nil {
		t.Fatal(err)
	}
	first, _, err := seed.Create()
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := seed.Create()
	if err != nil {
		t.Fatal(err)
	}
	gate := &fakeGate{}
	withProvider(t, gate)
	err = gated(dir, os.Stderr, func(w ext.CLIWrites) error {
		st := writeStore(cfg, w)
		if err := lockSite(st, &bytes.Buffer{}, first.ViewID, "kit"); err != nil {
			return err
		}
		gate.demote() // a switchover made another node the writer
		return lockSite(st, &bytes.Buffer{}, second.ViewID, "kit")
	})
	if !errors.Is(err, store.ErrFollower) || !strings.Contains(err.Error(), "no longer the writer") {
		t.Fatalf("the write after the demotion: err = %v", err)
	}
	if gate.checks == 0 || gate.finished != 1 {
		t.Fatalf("check asked %d times, finished %d", gate.checks, gate.finished)
	}
	if got, _ := seed.ByViewID(first.ViewID); got.Meta.Locked == nil {
		t.Error("the write before the demotion did not land")
	}
	if got, _ := seed.ByViewID(second.ViewID); got.Meta.Locked != nil {
		t.Error("the write after the demotion landed")
	}

	withProvider(t, nil)
	if err := gated(dir, os.Stderr, func(w ext.CLIWrites) error {
		if w.Check != nil {
			t.Error("a check without a provider")
		}
		return lockSite(writeStore(cfg, w), &bytes.Buffer{}, second.ViewID, "kit")
	}); err != nil {
		t.Fatalf("without a provider: %v", err)
	}
	if got, _ := seed.ByViewID(second.ViewID); got.Meta.Locked == nil {
		t.Error("the single instance's write did not land")
	}
}
