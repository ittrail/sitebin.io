//go:build ee

package containers

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/internal/ext"
)

// The check of a switchover to this node.

// proof is what the writer records of siteA's databases now.
func (w *world) proof(service string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return Checkpoint(w.primaries[siteA+"/"+service].set.String())
}

// check runs CheckCheckpoints during a handover, for at most within.
func (w *world) check(within time.Duration) (took time.Duration, err error) {
	w.t.Helper()
	w.set(func() { w.handover = true })
	ctx, cancel := context.WithTimeout(w.t.Context(), within)
	defer cancel()
	begin := time.Now()
	err = w.m.CheckCheckpoints(ctx)
	if err == nil {
		w.mu.Lock()
		defer w.mu.Unlock()
		for site, n := range w.due {
			if n > 0 {
				w.t.Errorf("%d copies of %s are still to come", n, site)
			}
		}
	}
	return time.Since(begin), err
}

func TestCheckCheckpoints(t *testing.T) {
	synctest.Test(t, func(t *testing.T) { // the replica has it all, or gets it
		w, p := seeded(t)
		was := w.rec()
		w.set(func() { w.slow = true })
		w.commit(p, 40)
		w.sleep(replicaEvery)
		w.writerStops(w.proof)
		w.set(func() { w.handover = true })
		go func() {
			time.Sleep(3 * time.Second)
			// What it had received already is applied without its primary.
			w.set(func() { h := w.live("db"); h.disk.set = union(h.disk.set, p.set) })
		}()
		took, err := w.check(time.Minute)
		if err != nil || took < 3*time.Second || took > 4*time.Second {
			t.Errorf("after %v: %v", took, err)
		}
		w.inUse("a replica that has it all", was)
	})
	synctest.Test(t, func(t *testing.T) { // it does not
		w, p := seeded(t)
		w.site(siteB, oneDatabase)
		w.set(func() { w.slow = true })
		w.commit(p, 1)
		w.sleep(replicaEvery)
		w.writerStops(w.proof)
		took, err := w.check(20 * time.Second)
		if !errors.Is(err, context.DeadlineExceeded) || took != 20*time.Second {
			t.Fatalf("after %v: %v", took, err)
		}
		if text := err.Error(); !strings.Contains(text, siteA+"/db") || !strings.Contains(text, "sitebin cluster replica off") {
			t.Errorf("the error is %q", text)
		}
	})
	synctest.Test(t, func(t *testing.T) { // it does not run: a round starts it
		w, _ := seeded(t)
		w.writerStops(w.proof)
		w.set(func() { w.handover = true; w.endLocked(w.live("db"), 0, false) })
		if took, err := w.check(time.Minute); err != nil || took > 2*replicaSoon {
			t.Errorf("after %v: %v", took, err)
		}
	})
	synctest.Test(t, func(t *testing.T) { // a broken one gets nothing more
		w, p := seeded(t)
		w.copies.set(func() { w.copies.later = true })
		w.set(func() { p.log = 1 })
		w.sleep(replicaEvery)
		w.commit(p, 1)
		w.writerStops(w.proof)
		if took, err := w.check(time.Minute); err == nil || took > time.Second {
			t.Errorf("after %v: %v", took, err)
		}
	})
}

// Equal numbers of transactions are no proof when the replica is known not to
// have the same changes.
func TestEqualNumbersDoNotProveABrokenReplica(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		w.copies.set(func() { w.copies.later = true })
		w.set(func() { p.log = 1 }) // the log began anew: other changes with the same numbers
		w.sleep(replicaEvery)
		if s := w.status("db"); s.State != dbreplica.Broken {
			t.Fatalf("it is %+v", s)
		}
		w.writerStops(w.proof)
		if took, err := w.check(time.Minute); err == nil || took > time.Second || !strings.Contains(err.Error(), siteA+"/db") {
			t.Errorf("after %v: %v", took, err)
		}
	})
	synctest.Test(t, func(t *testing.T) { // it counts what it leaves out
		w, _ := seeded(t)
		w.writerStops(w.proof)
		w.set(func() { w.filtered = true })
		if took, err := w.check(20 * time.Second); !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), siteA+"/db") {
			t.Errorf("after %v: %v", took, err)
		}
	})
}

// A round may take as long as the Engine needs for an image.
func TestARoundUnderWayDoesNotUseUpASwitchover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := seeded(t)
		was := w.rec()
		w.fake.mu.Lock()
		w.fake.images = map[string]bool{}
		w.fake.pullHook = func(ctx context.Context, _ string) error {
			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Minute):
			}
			return ctx.Err()
		}
		w.fake.mu.Unlock()
		w.project(func(cs *ext.ContainerSite) { cs.Limits = map[string]ext.ContainerLimits{"db": {MemoryMB: 600}} })
		w.sleep(replicaEvery)
		if w.m.database(siteA, "db").lock.tryLock() {
			t.Fatal("no round is under way")
		}
		w.writerStops(w.proof)
		if took, err := w.check(2 * time.Minute); err != nil || took > 2*time.Second {
			t.Errorf("after %v: %v", took, err)
		}
		w.inUse("a round under way", was)
	})
	synctest.Test(t, func(t *testing.T) { // whatever has the database does not end
		w, _ := seeded(t)
		w.site(siteB, oneDatabase)
		w.sleep(2 * replicaEvery)
		db := w.m.database(siteA, "db")
		db.lock.Lock()
		defer db.lock.Unlock()
		took, err := w.check(20 * time.Second)
		if !errors.Is(err, context.DeadlineExceeded) || took != 20*time.Second {
			t.Fatalf("after %v: %v", took, err)
		}
		if text := err.Error(); !strings.Contains(text, siteA+"/db") || strings.Contains(text, siteB) || !strings.Contains(text, "sitebin cluster replica off") {
			t.Errorf("the error is %q", text)
		}
	})
}

func TestARecordThatCannotBeReadEndsTheHandover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := seeded(t)
		w.writerStops(w.proof)
		file := filepath.Join(w.dir, filepath.FromSlash(oneComposeFile))
		if err := os.WriteFile(file, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		if took, err := w.check(time.Minute); err == nil || took > time.Second || !strings.Contains(err.Error(), siteA+"/db") {
			t.Errorf("after %v: %v", took, err)
		}
	})
}

func TestAnUnprovenDatabaseEndsTheHandover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := seeded(t)
		w.writerStops(func(string) string { return Unproven })
		took, err := w.check(time.Minute)
		if err == nil || took > time.Second || !strings.Contains(err.Error(), siteA+"/db") {
			t.Errorf("after %v: %v", took, err)
		}
		if !w.rec().Exclude {
			t.Error("its replica was given up")
		}
	})
	// The operator answers it: its files are at rest, and are copied.
	synctest.Test(t, func(t *testing.T) {
		w, _ := seeded(t)
		w.writerStops(func(string) string { return Unproven })
		if err := dbreplica.SetSwitchedOff(w.dir, siteA, true); err != nil {
			t.Fatal(err)
		}
		w.set(func() { w.noCopies = true })
		w.sleep(replicaEvery)
		w.set(func() { w.noCopies = false })
		w.copyLater(siteA)
		if _, err := w.check(time.Minute); err != nil {
			t.Error(err)
		}
		if r := w.rec(); r.Use != dbreplica.UseFiles || !r.Files {
			t.Errorf("the record is %+v", r)
		}
	})
}

// Its replica may lack what came right before it was stopped.
func TestAProjectThatDidNotRunNeedsNoCheckpoint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := seeded(t)
		w.project(func(cs *ext.ContainerSite) { cs.Observed.Status = "stopped" })
		w.sleep(time.Minute)
		took, err := w.check(time.Minute)
		if err != nil || took < time.Second || took > 3*time.Second {
			t.Errorf("after %v: %v", took, err)
		}
		if r := w.rec(); r.Use != dbreplica.UseFiles || !r.Files {
			t.Errorf("the record is %+v", r)
		}
	})
	synctest.Test(t, func(t *testing.T) { // its files do not come
		w, _ := seeded(t)
		was := w.rec()
		w.set(func() { w.noCopies = true })
		w.project(func(cs *ext.ContainerSite) { cs.Observed.Status = "stopped" })
		if _, err := w.check(30 * time.Second); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("it ended with %v", err)
		}
		w.inUse("without its files", was)
	})
}

// The switchover ends when a site is queued, so whatever was asked for has to
// have come, also what waits for its time.
func TestTheCheckpointCheckLeavesNothingPending(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := seeded(t)
		w.project(func(cs *ext.ContainerSite) { cs.Observed.Status = "stopped" })
		// Another copy of the site brings the files after a second, and the one
		// that was asked for is still to come.
		w.copyLater(siteA)
		w.set(func() { w.pause = 8 * time.Second })
		if took, err := w.check(time.Minute); err != nil || took < 8*time.Second {
			t.Errorf("after %v: %v", took, err)
		}
	})
}

func TestNoRoundQueuesASiteDuringAHandover(t *testing.T) {
	for name, change := range map[string]func(*world, *fakePrimary){
		"switched off":      func(w *world, _ *fakePrimary) { dbreplica.SetSwitchedOff(w.dir, siteA, true) },
		"no container site": func(w *world, _ *fakePrimary) { w.project(func(cs *ext.ContainerSite) { cs.Container = false }) },
		"not wanted":        func(w *world, _ *fakePrimary) { w.project(func(cs *ext.ContainerSite) { cs.Enabled = false }) },
		"stopped": func(w *world, _ *fakePrimary) {
			w.project(func(cs *ext.ContainerSite) { cs.Observed.Status = "stopped" })
		},
		"refused":           func(w *world, p *fakePrimary) { w.set(func() { p.answer = dbreplica.ReasonNotInnoDB }) },
		"diverged":          func(w *world, p *fakePrimary) { w.set(func() { p.log = 1 }) },
		"killed for memory": func(w *world, _ *fakePrimary) { w.ends(true) },
		"no service": func(w *world, _ *fakePrimary) {
			w.project(func(cs *ext.ContainerSite) {
				cs.Compose = []byte("services:\n  app:\n    image: alpine-node-22\n    command: [\"node\", \"x.js\"]\n")
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, p := seeded(t)
				was := w.rec()
				w.hush()
				w.set(func() { w.handover = true })
				change(w, p)
				w.cut()
				w.sleep(2 * replicaPatience)
				if r := w.rec(); w.asks() != 0 || !r.Exclude {
					t.Errorf("%d copies were asked for, the record is %+v", w.asks(), r)
				}
				w.inUse(name, was)
				w.set(func() { w.handover = false }) // it ended without a change of the writer
				w.until("it goes on", 2*replicaEvery, func() bool { r := w.rec(); return r.Data != was.Data || !r.Exclude })
			})
		})
	}
	synctest.Test(t, func(t *testing.T) { // files that did not come yet are asked for again later
		w, _ := only(t, oneDatabase, func(w *world, p *fakePrimary) { w.noCopies, p.answer = true, dbreplica.ReasonNotInnoDB })
		w.hush()
		w.set(func() { w.handover = true })
		w.sleep(2 * askAgain)
		if w.asks() != 0 {
			t.Errorf("%d copies were asked for", w.asks())
		}
	})
	synctest.Test(t, func(t *testing.T) { // a database that is new to this node
		w := newWorld(t)
		w.set(func() { w.handover = true })
		w.site(siteA, oneDatabase)
		w.start()
		w.sleep(3 * replicaEvery)
		if _, ok := w.recOf(siteA, "db"); ok || w.asks() != 0 {
			t.Error("a round made a record, or asked for files")
		}
	})
}

// The whole of a switchover, on the node that takes over and on a third one.
func TestASwitchoverGivesNothingUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		was := w.rec()
		w.commit(p, 7)
		w.sleep(replicaEvery)
		w.hush()
		same := func(when string) {
			t.Helper()
			w.sleep(replicaEvery + time.Second)
			w.inUse(when, was)
			if r := w.rec(); !r.Exclude || w.asks() != 0 {
				t.Errorf("%s: %+v, %d copies asked for", when, r, w.asks())
			}
		}
		// The writer refuses every connection first, and records later.
		w.set(func() { w.handover, p.answer = true, dbreplica.ReasonStopped })
		w.cut()
		same("it refuses")
		w.is("it refuses", dbreplica.Waiting, dbreplica.ReasonStopped)
		w.writerStops(none)
		same("stopped, without a checkpoint yet")
		w.writerStops(w.proof)
		same("stopped, with a checkpoint")
		if _, err := w.check(time.Minute); err != nil {
			t.Fatal(err)
		}
		same("prepared")
		if s := w.status("db"); s.State != dbreplica.Waiting || s.Reason != dbreplica.ReasonStopped {
			t.Errorf("prepared, it is %+v", s)
		}
	})
	// A third node follows the new writer, which has not started the project
	// yet, and then has with another server's name on the same history.
	for _, word := range []string{"", Unproven} {
		synctest.Test(t, func(t *testing.T) {
			w, p := seeded(t)
			was := w.rec()
			w.commit(p, 7)
			w.sleep(replicaEvery)
			w.hush()
			w.writerStops(func(s string) string {
				if word != "" {
					return word
				}
				return w.proof(s)
			})
			w.sleep(time.Hour)
			w.inUse("the project waits for the new writer", was)
			w.set(func() { w.epoch = 6 })
			w.project(func(cs *ext.ContainerSite) {
				cs.Observed.Status, cs.Observed.Services[0].Checkpoint = "running", ""
			})
			w.restartPrimary(p, func() { p.answer, p.log = "", 1; w.commitLocked(p, 2) })
			w.until("the new writer", 2*replicaEvery, func() bool { return w.caughtUp("db", p) })
			w.sleep(replicaEvery)
			w.is("the new writer", dbreplica.Replicating, "")
			w.inUse("the new writer", was)
			if r := w.rec(); r.Source != uuidTwo || r.Epoch != 6 || w.asks() != 0 {
				t.Errorf("the record is %+v, %d copies asked for", r, w.asks())
			}
		})
	}
}

func TestNothingIsPutAwayDuringAHandover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := seeded(t)
		w.set(func() { w.handover = true })
		w.sleep(replicaEvery)
		tidied, swept := w.copies.cleaned()
		w.sleep(5 * replicaEvery)
		if a, b := w.copies.cleaned(); a != tidied || b != swept {
			t.Errorf("tidied %d times, swept %d times", a-tidied, b-swept)
		}
		w.set(func() { w.handover = false })
		w.sleep(2 * replicaEvery)
		if a, b := w.copies.cleaned(); a == tidied || b == swept {
			t.Error("nothing is cleaned up after it")
		}
	})
}

// A seeding that runs when a switchover begins would change what is used.
func TestASwitchoverEndsASeeding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.site(siteA, oneDatabase)
		w.copies.hold = make(chan struct{})
		w.start()
		w.sleep(2 * time.Second)
		w.writerStops(none)
		if took, err := w.check(time.Minute); err != nil || took > 2*time.Second {
			t.Errorf("after %v: %v", took, err)
		}
		if r := w.rec(); r.Use != dbreplica.UseFiles || !r.Files {
			t.Errorf("the record is %+v", r)
		}
	})
}

// A deleted site says nothing about what the others have.
func TestASwitchoverDoesNotWaitForADeletedSite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := seeded(t)
		w.site(siteB, oneDatabase)
		w.sleep(2 * replicaEvery)
		w.stop()
		w.manager()
		w.copies.made = 2
		w.m.eng = failingEngine{w.m.eng, func(ctx context.Context) error {
			select {
			case <-time.After(3 * time.Minute):
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}}
		w.start()
		w.sleep(replicaEvery)
		w.sites.remove(siteB)
		w.set(func() { w.gone[siteB] = true })
		w.sleep(replicaEvery + time.Second)
		w.writerStops(w.proof)
		if took, err := w.check(2 * time.Minute); err != nil || took > 10*time.Second {
			t.Errorf("after %v: %v", took, err)
		}
	})
}

func TestASwitchoverSaysWhyASiteIsNotKnown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := seeded(t)
		w.writerStops(w.proof)
		w.set(func() { w.unknown[siteA] = errors.New("what an older version left is not gone over yet") })
		_, err := w.check(10 * time.Second)
		if err == nil || !strings.Contains(err.Error(), "not gone over yet") || !strings.Contains(err.Error(), siteA) || strings.Contains(err.Error(), "replica off") {
			t.Errorf("the check says %v", err)
		}
	})
}
