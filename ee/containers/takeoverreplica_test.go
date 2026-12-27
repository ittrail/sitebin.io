//go:build ee

package containers

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

var errCut = errors.New("cut")

// aTakeOver is a writer with one site, whose replica has applied 15 of the 20
// transactions that it received; in the site's folder is what file replication
// had left there.
func aTakeOver(t *testing.T, r dbreplica.Record, change ...func(*fakePrimary)) (n *writer, data string) {
	t.Helper()
	n = newWriter(t, epochPromote)
	n.add(siteA, oneDatabase)
	for _, fn := range change {
		fn(n.primaries[siteA+"/db"])
	}
	n.holds("sites/"+siteA+"/files/db", "files")
	return n, n.replica(siteA, r, 15, 20)
}

// tookOver requires that the project runs on the replica, once, with the
// transactions up to this number.
func (n *writer) tookOver(id, data string, upTo int) {
	n.t.Helper()
	s := n.startsOf(id, "db")
	if len(s) != 1 || s[0].data != data || s[0].set.String() != fmt.Sprintf("%s:1-%d", uuidOne, upTo) {
		n.t.Fatalf("the starts are %+v, want one on %s with %d transactions", s, data, upTo)
	}
	if recs := dbreplica.ListSite(n.dir, id); len(recs.Records) > 0 || recs.Err != nil {
		n.t.Errorf("the records that are left: %+v, %v", recs.Records, recs.Err)
	}
	if found := n.replicaHosts(id, nil); found > 0 {
		n.t.Errorf("%d containers of the replica are left", found)
	}
	if from, err := dbreplica.FromReplica(n.dir); from[id+"/db"] != n.epoch || err != nil {
		n.t.Errorf("that it came from a replica: %v, %v", from, err)
	}
}

// whole requires that the complete copy is where the record says, or in the
// site's folder. The caller may hold nothing.
func (n *writer) whole(when, id, data string) {
	r, ok, err := dbreplica.Load(n.dir, id, "db")
	if err != nil {
		n.t.Errorf("%s: %v", when, err)
		return
	}
	in := n.databaseIn(id, "db") == data
	b, _ := os.ReadFile(filepath.Join(n.dir, filepath.FromSlash(dbreplica.DataPath(id, "db", data)), "mysql.ibd"))
	beside := string(b) == data
	switch {
	case in == beside:
		n.t.Errorf("%s: the copy is in the site's folder: %v, beside it: %v", when, in, beside)
	case beside && (!ok || r.Data != data || r.Use != dbreplica.UseReplica):
		n.t.Errorf("%s: no record names the copy: %+v, %v", when, r, ok)
	}
}

func TestTakeOverOrder(t *testing.T) {
	for _, exclude := range []bool{true, false} {
		t.Run(fmt.Sprintf("the files were left out %v", exclude), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n, data := aTakeOver(t, dbreplica.Record{Exclude: exclude})
				n.step = func(what string) error {
					n.whole("after "+what, siteA, data)
					n.noStarts(siteA, "after "+what)
					// Whatever runs while the folder moves writes into it.
					if found := n.replicaHosts(siteA, nil); found > 0 && slices.Contains([]string{"containers", "noted", "placed"}, what) {
						t.Errorf("after %s the replica has a container", what)
					}
					return nil
				}
				n.run()
				n.untilIt("the start", 5*time.Minute, func() bool { return n.runs(siteA) })
				want := []string{"reserved", "taking", "received", "reset", "events", "stopped", "containers", "noted", "placed", "from-replica", "record"}
				if got := n.stepsDone(); !slices.Equal(got[:min(len(got), len(want))], want) {
					t.Errorf("the steps are %v", got)
				}
				n.tookOver(siteA, data, 20)
				if got := n.marked(); !slices.Equal(got, []string{siteA}) {
					t.Errorf("marked as ready: %v", got)
				}
				if obs := n.sites.get(siteA).Observed; obs.Message != "" {
					t.Errorf("a database that lacks nothing says %q", obs.Message)
				}
				n.waits(5 * time.Minute)
				n.tookOver(siteA, data, 20)

				// What stood there is kept: for a short time when it was one that files
				// were copied into while the database ran.
				k, ok := n.kepts(siteA, "db")["files"]
				if !ok || k.Waits != exclude || k.Why != map[bool]dbreplica.Reason{true: dbreplica.ReasonInTheWay, false: dbreplica.ReasonReplaced}[exclude] || len(n.kepts(siteA, "db")) != 1 {
					t.Errorf("kept: %+v", n.kepts(siteA, "db"))
				}
			})
		})
	}
}

// A replica that followed until its node became the writer, with its container.
func TestAFollowersReplicaIsTakenOver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		w.set(func() { w.slow = true })
		w.commit(p, 5)
		w.sleep(replicaEvery)
		data, had := w.rec().Data, w.host("db").disk.set.String()
		want := p.set.String()
		if had == want {
			t.Fatal("the replica has applied everything")
		}
		n := w.becomes(epochPromote)
		w.set(func() { w.slow = false })
		n.run()
		n.untilIt("the start", 5*time.Minute, func() bool { return n.runs(siteA) })
		if s := n.startsOf(siteA, "db"); len(s) != 1 || s[0].data != data || s[0].set.String() != want || !s[0].settings {
			t.Errorf("the starts are %+v, want one on %s with %s", s, data, want)
		}
	})
}

// takeOverSteps are the steps after which a take-over is cut.
var takeOverSteps = []string{"reserved", "taking", "received", "reset", "events", "stopped", "containers", "noted", "placed", "from-replica", "record"}

// cutAt has the take-over end after the step, for good until go() is called: a
// process that ended does nothing any more.
func (n *writer) cutAt(step string) (cut func() bool, on func()) {
	was := false
	n.step = func(what string) error {
		if was = was || what == step; was {
			return errCut
		}
		return nil
	}
	return func() bool { n.wmu.Lock(); defer n.wmu.Unlock(); return was }, func() { n.wmu.Lock(); defer n.wmu.Unlock(); n.step = nil }
}

// Whatever a crash leaves, the next start goes on from there, and what was done
// already does no harm a second time.
func TestTakeOverTwice(t *testing.T) {
	for _, step := range takeOverSteps {
		for _, gone := range []bool{false, true} {
			t.Run(fmt.Sprintf("after %s, container gone %v", step, gone), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					n, data := aTakeOver(t, dbreplica.Record{Exclude: true}, func(p *fakePrimary) {
						p.events = []fakeEvent{{schema: "app", name: "nightly", definer: "root@%", status: "ENABLED"}}
					})
					cut, on := n.cutAt(step)
					n.run()
					n.untilIt("the cut", 5*time.Minute, cut)
					if step != "record" { // from then on nothing is missing
						n.noStarts(siteA, "after the cut")
					}
					n.whole("after the cut", siteA, data)
					n.end()
					if gone {
						n.replicaHosts(siteA, func(h *fakeHost) { n.endLocked(h, 137, false); n.removeLocked(h) })
					}
					on()
					n.restart()
					n.untilIt("the start", 6*time.Minute, func() bool { return n.runs(siteA) })
					n.waits(3 * time.Minute)
					n.tookOver(siteA, data, 20)
					if k := n.kepts(siteA, "db"); len(k) != 1 || !k["files"].Waits {
						t.Errorf("kept: %+v", k)
					}
					if !slices.Contains(n.marked(), siteA) {
						t.Error("the followers were not told")
					}
				})
			})
		}
	}
}

// A take-over that another epoch began says nothing about what is in the site's
// folder now, or in the replica's.
func TestAnotherEpochsTakeOverIsNotTakenForDone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, data := aTakeOver(t, dbreplica.Record{Exclude: true, Taking: 2}, func(p *fakePrimary) {
			p.events = []fakeEvent{{schema: "app", name: "new", definer: "root@%", status: "ENABLED"}}
		})
		if err := dbreplica.WriteEvents(n.dir, siteA, "db", []byte("ALTER DEFINER=`root`@`%` EVENT `app`.`old` ENABLE;\n")); err != nil {
			t.Fatal(err)
		}
		n.replicaHosts(siteA, func(h *fakeHost) { n.endLocked(h, 0, false); n.removeLocked(h) })
		// In this one the folder went with the epoch before.
		n.add(siteB, oneDatabase)
		n.holds("sites/"+siteB+"/files/db", "of whom?")
		n.save(siteB, dbreplica.Record{Folder: "db", Service: "db", Data: "d-0000000f", Use: dbreplica.UseReplica, Exclude: true, Taking: 2, State: dbreplica.Replicating})
		n.run()
		n.untilIt("the start", 5*time.Minute, func() bool { return n.runs(siteA) })
		n.tookOver(siteA, data, 15) // its container was gone, and its relay log with it
		if n.projects.events != 1 {
			t.Errorf("%d events were switched on", n.projects.events)
		}
		n.waits(3 * time.Minute)
		n.noStarts(siteB, "on a folder of another epoch")
		n.message("it", siteB, dbreplica.ReasonNoCopy.Text())
	})
}

func TestNoStartWithoutTheTakeOver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, data := aTakeOver(t, dbreplica.Record{Exclude: true})
		n.core.replaceFails = errors.New("the folder is a mount point")
		n.run()
		n.waits(20 * time.Minute)
		n.noStarts(siteA, "while the replica is not in its place")
		n.message("it", siteA, takingOverMessage)
		n.whole("after the tries", siteA, data)
		if k := n.kepts(siteA, "db"); len(k) != 0 {
			t.Errorf("kept, though nothing was moved: %+v", k)
		}
		if notes, _ := filepath.Glob(filepath.Join(n.dir, filepath.FromSlash(dbreplica.Dir), siteA, "db", "kept-*.json")); len(notes) > 0 {
			t.Errorf("each try leaves a note: %v", notes)
		}
	})
}

// One site whose replica has hours to go, or many, are in nobody's way.
func TestAWaitingSiteHoldsUpNoOther(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newWriter(t, epochPromote)
		const waiting = takeOverSlots + 3
		for i := range waiting + 1 {
			id := siteNo(i)
			n.add(id, oneDatabase)
			data := n.replica(id, dbreplica.Record{Exclude: true}, 15, 20)
			n.set(func() { n.disks[data].slow = i < waiting })
		}
		n.add(siteA, oneDatabase) // has no record at all
		n.holds("sites/"+siteA+"/files/db", "files")
		n.run()
		n.untilIt("the others", 2*time.Minute, func() bool { return n.runs(siteNo(waiting)) && n.runs(siteA) })
		n.waits(30 * time.Minute)
		for i := range waiting {
			n.noStarts(siteNo(i), "while its replica waits")
		}
		n.set(func() {
			for _, d := range n.disks {
				d.slow = false
			}
		})
		for i := range waiting {
			n.untilIt("one of them", 2*time.Minute, func() bool { return n.runs(siteNo(i)) })
		}
	})
}

// An apply may take ten minutes. This may take longer, and a scan neither starts
// the project meanwhile nor ends the wait.
func TestATakeOverOutlivesAnApplysDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, data := aTakeOver(t, dbreplica.Record{Exclude: true})
		n.set(func() { n.disks[data].slow = true })
		n.run()
		n.waits(4 * applyTimeout)
		n.noStarts(siteA, "while it waits")
		n.message("it", siteA, takingOverMessage)
		if s := n.said("STOP REPLICA IO_THREAD"); s != 1 {
			t.Errorf("the wait began %d times", s)
		}
		n.set(func() { n.disks[data].slow = false })
		n.untilIt("the start", 2*time.Minute, func() bool { return n.runs(siteA) })
		n.tookOver(siteA, data, 20)
	})
}

func TestSuspendAndStopEndATakeOver(t *testing.T) {
	for name, end := range map[string]func(n *writer) error{
		"suspend": func(n *writer) error { return n.mgr.Suspend(n.t.Context()) },
		"stop":    func(n *writer) error { return n.mgr.Stop(siteA) },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n, data := aTakeOver(t, dbreplica.Record{Exclude: true})
				n.set(func() { n.disks[data].slow = true })
				n.run()
				n.waits(5 * time.Minute)
				begun := time.Now()
				if err := end(n); err != nil {
					t.Fatal(err)
				}
				if took := time.Since(begun); took > time.Minute {
					t.Errorf("it took %v", took)
				}
				n.whole("after the end", siteA, data)
				n.set(func() { n.disks[data].slow = false })
				n.waits(5 * time.Minute)
				_, there := n.recordOf(siteA, "db")
				if name == "suspend" && !there {
					t.Error("a suspended node goes on")
				}
				if name == "stop" && there { // the database is the stopped project's all the same
					t.Error("the take-over does not go on")
				}
			})
		})
	}
}

// The files of a stopped project are handed out, backed up and started later as
// any other's.
func TestAStoppedLockedOrFailedProjectIsTakenOverToo(t *testing.T) {
	for name, change := range map[string]func(*ext.ContainerSite){
		"stopped": func(cs *ext.ContainerSite) { cs.Enabled, cs.Observed.Status = false, store.ContainerStopped },
		"locked":  func(cs *ext.ContainerSite) { cs.Locked, cs.Observed.Status = true, store.ContainerStopped },
		"expired": func(cs *ext.ContainerSite) { cs.Expired, cs.Observed.Status = true, store.ContainerStopped },
		"failed": func(cs *ext.ContainerSite) {
			cs.Compose, cs.Observed.Status = []byte("services: ["), store.ContainerError
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n, data := aTakeOver(t, dbreplica.Record{Exclude: true})
				n.sites.update(siteA, change)
				n.run()
				n.untilIt("the end of the record", 2*time.Minute, func() bool { _, ok := n.recordOf(siteA, "db"); return !ok })
				n.waits(3 * time.Minute)
				n.noStarts(siteA, "though it is "+name)
				if got := n.databaseIn(siteA, "db"); got != data {
					t.Errorf("the site has the database %q", got)
				}
				if !slices.Equal(n.marked(), []string{siteA}) {
					t.Errorf("marked: %v", n.marked())
				}
			})
		})
	}
}

// ---- the wait ----

func TestTakeOverAppliesWhatWasReceived(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, data := aTakeOver(t, dbreplica.Record{Exclude: true})
		n.run()
		n.untilIt("the start", 2*time.Minute, func() bool { return n.runs(siteA) })
		n.tookOver(siteA, data, 20)
		n.mu.Lock()
		asked := slices.Clone(n.asked)
		n.mu.Unlock()
		order := []string{"STOP REPLICA IO_THREAD", "FROM information_schema.events", "RESET REPLICA ALL"}
		at := -1
		for _, part := range order {
			i := slices.IndexFunc(asked, func(s string) bool { return !strings.HasPrefix(s, "p ") && strings.Contains(s, part) })
			if i <= at {
				t.Errorf("%q comes at %d, after %d", part, i, at)
			}
			at = i
		}
	})
}

func TestALongTransactionIsWaitedFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, data := aTakeOver(t, dbreplica.Record{Exclude: true})
		n.set(func() { n.disks[data].slow = true })
		n.run()
		n.waits(55 * time.Minute)
		n.noStarts(siteA, "before the hour is over")
		if note, there, err := dbreplica.ReadNote(n.dir, siteA, "db", dbreplica.NoteNotApplied); note != "5 0" || !there || err != nil {
			t.Errorf("what a crash would lose now: %q, %v, %v", note, there, err)
		}
		n.set(func() { n.disks[data].slow = false })
		n.untilIt("the start", 2*time.Minute, func() bool { return n.runs(siteA) })
		n.tookOver(siteA, data, 20)
		if obs := n.sites.get(siteA).Observed; obs.Message != "" {
			t.Errorf("it lacks nothing, and says %q", obs.Message)
		}
	})
}

func TestAnApplierErrorInTheWaitIsTriedWithOneThread(t *testing.T) {
	for name, c := range map[string]struct {
		bad  badChange
		upTo int
	}{
		"transactions in each other's way":    {badChange{code: 1213}, 20},
		"one that cannot be applied, however": {badChange{code: 1032, alone: true}, 17},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n, data := aTakeOver(t, dbreplica.Record{Exclude: true}, func(p *fakePrimary) { p.bad = map[uint64]badChange{18: c.bad} })
				n.run()
				n.untilIt("the start", 5*time.Minute, func() bool { return n.runs(siteA) })
				n.tookOver(siteA, data, c.upTo)
				if s := n.said("replica_parallel_workers=1"); s != 1 {
					t.Errorf("one thread was tried %d times", s)
				}
				msg := n.sites.get(siteA).Observed.Message
				if lacks := strings.Contains(msg, "lacks the last 3 transactions"); lacks != (c.upTo < 20) {
					t.Errorf("the site says %q", msg)
				}
			})
		})
	}
}

func TestAReplicaBeingGivenUpForMemoryIsAppliedByOneThread(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, data := aTakeOver(t, dbreplica.Record{Exclude: true, State: dbreplica.Waiting, Reason: dbreplica.ReasonMemoryLimit, LimitMB: 512})
		n.set(func() { n.disks[data].slow = true })
		n.run()
		n.waits(time.Minute)
		if n.replicaHosts(siteA, func(h *fakeHost) {
			if h.workers != 1 || !h.apply {
				t.Errorf("%d threads apply, %v", h.workers, h.apply)
			}
		}) != 1 {
			t.Error("there is no replica")
		}
		n.set(func() { n.disks[data].slow = false })
		n.untilIt("the start", 5*time.Minute, func() bool { return n.runs(siteA) })
		n.tookOver(siteA, data, 20)
	})
}

func TestAKillInTheWaitNamesWhatIsMissing(t *testing.T) {
	for _, memory := range []bool{true, false} {
		t.Run(fmt.Sprintf("by the kernel %v", memory), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n, data := aTakeOver(t, dbreplica.Record{Exclude: true}, func(p *fakePrimary) {
					p.events = []fakeEvent{{schema: "app", name: "nightly", definer: "root@%", status: "ENABLED"}}
				})
				n.set(func() { n.disks[data].slow = true })
				n.run()
				n.waits(10 * time.Minute)
				n.ends(siteA, memory) // `docker stop`, or its limit
				n.untilIt("the start", 2*time.Minute, func() bool { return n.runs(siteA) })
				n.tookOver(siteA, data, 15)
				msg := n.sites.get(siteA).Observed.Message
				if !strings.Contains(msg, "the database db lacks the last 5 transactions") || strings.Contains(msg, "memory limit of 512 MB") != memory {
					t.Errorf("the site says %q", msg)
				}
				if n.projects.events != 1 {
					t.Error("the events went with the server") // it was started once more
				}

				// It is said once.
				n.sites.update(siteA, func(cs *ext.ContainerSite) { cs.RestartSeq++ })
				n.untilIt("the next start", 2*time.Minute, func() bool { return len(n.startsOf(siteA, "db")) == 2 && n.runs(siteA) })
				if msg := n.sites.get(siteA).Observed.Message; msg != "" {
					t.Errorf("the next start still says %q", msg)
				}
			})
		})
	}
}

func TestNoChannelMeansNothingToWaitFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, data := aTakeOver(t, dbreplica.Record{Exclude: true})
		n.set(func() { n.disks[data].channel, n.disks[data].slow = false, true })
		n.run()
		n.untilIt("the start", 2*time.Minute, func() bool { return n.runs(siteA) })
		n.tookOver(siteA, data, 15)
		if s := n.said("RESET REPLICA"); s != 0 {
			t.Errorf("a replica without a primary forgot it %d times", s)
		}
	})
}

// An hour is all there is. What was not applied then is counted, and said to the
// site's owner; the project does not wait for good.
func TestWhatWasNotAppliedIsNamed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, data := aTakeOver(t, dbreplica.Record{Exclude: true})
		n.set(func() { n.disks[data].slow = true })
		n.run()
		n.waits(receivedWithin - time.Minute)
		n.noStarts(siteA, "before the hour is over")
		n.untilIt("the start", 5*time.Minute, func() bool { return n.runs(siteA) })
		n.tookOver(siteA, data, 15)
		if msg := n.sites.get(siteA).Observed.Message; !strings.Contains(msg, "lacks the last 5 transactions") {
			t.Errorf("the site says %q", msg)
		}
	})
}

// The host went down in the wait. The server that starts again does not know what
// it had received, so the last count is what there is to say.
func TestAPowerLossInTheWaitNamesWhatWasLeft(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, data := aTakeOver(t, dbreplica.Record{Exclude: true})
		n.set(func() { n.disks[data].slow = true })
		n.run()
		n.waits(10 * time.Minute)
		n.end()
		n.ends(siteA, false)
		n.set(func() { n.disks[data].slow = false })
		n.restart()
		n.untilIt("the start", 5*time.Minute, func() bool { return n.runs(siteA) })
		n.tookOver(siteA, data, 15)
		if msg := n.sites.get(siteA).Observed.Message; !strings.Contains(msg, "lacks the last 5 transactions") {
			t.Errorf("the site says %q", msg)
		}
	})
}

// A server that does not come up is no reason to leave the project without the
// database: it may start where the replica's does not.
func TestAReplicaThatDoesNotStartIsTakenAsItIs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, data := aTakeOver(t, dbreplica.Record{Exclude: true}, func(p *fakePrimary) {
			p.events = []fakeEvent{{schema: "app", name: "nightly", definer: "root@%", status: "ENABLED"}}
		})
		n.ends(siteA, false)
		n.set(func() { n.account(data, "another's"); n.projects.channels = true })
		n.run()
		n.waits(receivedWithin - time.Minute)
		n.noStarts(siteA, "before the hour is over")
		n.untilIt("the start", 5*time.Minute, func() bool { return n.runs(siteA) })
		if s := n.startsOf(siteA, "db"); len(s) != 1 || s[0].data != data {
			t.Errorf("it started on %+v", s)
		}
		if n.projects.events != 0 {
			t.Errorf("%d events were switched on, and nobody could read them", n.projects.events)
		}
		n.messageHas(mayLack)
	})
}

// It ends each time, or cannot be started at all.
func TestAReplicaThatEndsAtEachStartIsTakenAsItIs(t *testing.T) {
	for name, change := range map[string]func(n *writer){
		"it ends": func(n *writer) {
			n.statement = func(bool, string) int {
				for _, h := range n.hosts {
					n.endLocked(h, 1, false)
				}
				return 2013
			}
		},
		"it does not start": func(n *writer) { n.noStart = true },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n, data := aTakeOver(t, dbreplica.Record{Exclude: true})
				n.ends(siteA, false)
				n.set(func() { change(n); n.projects.channels = true })
				n.run()
				n.waits(90 * time.Second)
				n.noStarts(siteA, "after the first tries")
				n.untilIt("the last step", 10*time.Minute, func() bool { return n.databaseIn(siteA, "db") == data })
				n.set(func() { n.noStart, n.statement = false, nil })
				n.untilIt("the start", 5*time.Minute, func() bool { return n.runs(siteA) })
				n.messageHas(mayLack)
			})
		})
	}
}

// Of what only the Engine is to blame for, nothing is given up, also when that is
// there and answers with errors.
func TestTheEngineIsWaitedFor(t *testing.T) {
	for name, cause := range map[string]error{
		"it is not there":  errors.New("dial unix: no such file"),
		"it answers a 500": &engineError{500, "the daemon is shutting down"},
	} {
		for _, stopped := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, the server had ended %v", name, stopped), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					n, data := aTakeOver(t, dbreplica.Record{Exclude: true})
					n.set(func() { n.disks[data].slow = true })
					if stopped {
						n.ends(siteA, false)
						n.set(func() { n.down, n.engineErr = cause, cause })
					}
					n.run()
					n.waits(2 * time.Minute)
					n.set(func() { n.down, n.engineErr, n.disks[data].slow = cause, cause, false })
					n.waits(3 * time.Hour)
					n.noStarts(siteA, "without the Engine")
					n.whole("without the Engine", siteA, data)
					if sql, there, err := dbreplica.ReadEvents(n.dir, siteA, "db"); there || err != nil {
						t.Errorf("the events were given up: %q, %v", sql, err)
					}
					n.set(func() { n.down, n.engineErr = nil, nil })
					n.untilIt("the start", 5*time.Minute, func() bool { return len(n.startsOf(siteA, "db")) > 0 && n.runs(siteA) })
					if stopped { // with its relay log
						n.tookOver(siteA, data, 15)
						n.messageHas(mayLack)
					} else {
						n.tookOver(siteA, data, 20)
						n.messageHas("")
					}
				})
			})
		}
	}
}

// ---- what is beside it ----

// The name that a replaced folder gets may be taken, by a copy or by what a cut
// left there. Then it gets another one.
func TestATakeOverKeepsADatabaseItReplaces(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, data := aTakeOver(t, dbreplica.Record{Exclude: true})
		n.core.replaceErr = &os.PathError{Op: "rename", Path: "kept", Err: os.ErrExist}
		n.run()
		n.untilIt("the start", 2*time.Minute, func() bool { return n.runs(siteA) })
		n.tookOver(siteA, data, 20)
		if k := n.kepts(siteA, "db"); len(k) != 1 || k["files"].Name == "" {
			t.Errorf("kept: %+v", k)
		}
		names := slices.Clone(n.core.keeps)
		slices.Sort(names)
		if len(names) < 2 || len(slices.Compact(names)) != len(n.core.keeps) {
			t.Errorf("the names that were tried: %v", n.core.keeps)
		}
		notes, err := filepath.Glob(filepath.Join(n.dir, filepath.FromSlash(dbreplica.Dir), siteA, "db", "kept-*.json"))
		if err != nil || len(notes) != 1 {
			t.Errorf("the notes: %v, %v", notes, err)
		}

		// A file is no database, and no copy of one.
		n.add(siteB, oneDatabase)
		p := filepath.Join(n.dir, "sites", siteB, "files", "db")
		if err := errors.Join(os.Remove(p), os.WriteFile(p, []byte("a customer's file"), 0o600)); err != nil {
			t.Fatal(err)
		}
		n.replica(siteB, dbreplica.Record{Exclude: true}, 20, 20)
		n.untilIt("the start", 2*time.Minute, func() bool { return n.runs(siteB) })
		if k := n.kepts(siteB, "db"); len(k) != 0 {
			t.Errorf("a file is kept as a copy: %+v", k)
		}
	})
}

func TestATakeOverLeavesKeptCopies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, data := aTakeOver(t, dbreplica.Record{Exclude: true, Reason: dbreplica.ReasonOlderVersion, Old: "d-0000000a", OldSince: time.Now().Add(-time.Hour)})
		n.holds(dbreplica.DataPath(siteA, "db", "d-0000000a"), "the one before")
		n.holds(dbreplica.DataPath(siteA, "db", "d-0000000b"), "a seeding that was cut")
		n.holds(dbreplica.DataPath(siteA, "db", "d-0000000c"), "an older one")
		was := dbreplica.Kept{Why: dbreplica.ReasonDiverged, Waits: true, Since: time.Now().Add(-10 * 24 * time.Hour).UTC().Truncate(time.Second)}
		if err := dbreplica.Keep(n.dir, siteA, "db", "d-0000000c", was); err != nil {
			t.Fatal(err)
		}
		n.run()
		n.untilIt("the start", 2*time.Minute, func() bool { return n.runs(siteA) })
		n.tookOver(siteA, data, 20)
		got := n.kepts(siteA, "db")
		if len(got) != 4 {
			t.Fatalf("kept: %v", slices.Sorted(maps.Keys(got)))
		}
		if k := got["an older one"]; !k.Since.Equal(was.Since) || !k.Waits || k.Why != was.Why {
			t.Errorf("one that was kept before: %+v", k)
		}
		if k := got["the one before"]; !k.Waits || k.Why != dbreplica.ReasonOlderVersion || time.Since(k.Since) < time.Hour {
			t.Errorf("the one that the record names as replaced: %+v", k)
		}
		if k := got["a seeding that was cut"]; k.Waits {
			t.Errorf("one that nothing names: %+v", k)
		}
	})
}

// The followers ask for the site as soon as they are told, so it has to be whole
// by then. They are told again after a restart in the moment between.
func TestTheSiteIsMarkedOnceTheRecordIsGone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, _ := aTakeOver(t, dbreplica.Record{Exclude: true})
		n.add(siteB, oneDatabase)
		n.sites.update(siteB, func(cs *ext.ContainerSite) { cs.Enabled = false })
		n.holds("sites/"+siteB+"/files/db", "of the epoch before")
		if err := dbreplica.NoteFromReplica(n.dir, siteB, "db", n.epoch-1); err != nil {
			t.Fatal(err)
		}
		cut, on := n.cutAt("record")
		n.run()
		n.untilIt("the cut", 2*time.Minute, cut)
		if len(n.marked()) > 0 {
			t.Fatalf("marked: %v", n.marked())
		}
		n.end()
		on()
		n.restart()
		n.waits(3 * time.Minute)
		if got := n.marked(); !slices.Equal(got, []string{siteA}) {
			t.Errorf("marked after the restart: %v", got)
		}
	})
}

// aDump gives the site a dump that a restore brings now.
func (n *writer) aDump(id string) {
	n.t.Helper()
	n.core.mu.Lock()
	n.core.pending[id] = []ext.PendingDatabase{{Service: "db", Kind: "mysql", Path: "db-restore/" + id + "/db.mysql.sql", Bytes: 1000, At: time.Now()}}
	n.core.mu.Unlock()
	dump := filepath.Join(n.dir, "db-restore", id, "db.mysql.sql")
	if err := errors.Join(os.MkdirAll(filepath.Dir(dump), 0o755), os.WriteFile(dump, []byte(mysqlDump), 0o600)); err != nil {
		n.t.Fatal(err)
	}
}

// The secret of the instance changes when a node is removed, and a replica's
// server learns the new password only when it is started again. That is put off
// while the writer does not answer, so a node that becomes the writer meanwhile
// signs in with the one before.
func TestATakeOverSignsInWithAReplacedPassword(t *testing.T) {
	const second, third = "another secret for this instance", "and one more"
	for name, before := range map[string]func(t *testing.T, n *writer){
		"nobody has written the init file again": func(*testing.T, *writer) {},
		"the follower has written it": func(t *testing.T, n *writer) {
			if err := n.mgr.replicaTools().writeAccount(siteA, "db"); err != nil {
				t.Fatal(err)
			}
		},
		"and then the secret changed once more": func(t *testing.T, n *writer) {
			if err := n.mgr.replicaTools().writeAccount(siteA, "db"); err != nil {
				t.Fatal(err)
			}
			n.secret = third
			n.manager()
			if err := n.mgr.replicaTools().writeAccount(siteA, "db"); err != nil {
				t.Fatal(err)
			}
		},
		"nobody knows the one before": func(t *testing.T, n *writer) { // that is waited for, as before
			if err := os.RemoveAll(filepath.Join(n.dir, dbreplica.Dir, siteA, "db", dbreplica.AccountFolder)); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n, data := aTakeOver(t, dbreplica.Record{Exclude: true}, someEvents)
				was := n.secret
				n.secret = second
				n.manager()
				before(t, n)
				said := logged(func() {
					n.run()
					n.waits(2 * time.Minute)
				})
				if name == "nobody knows the one before" {
					n.noStarts(siteA, "without its password")
					return
				}
				n.tookOver(siteA, data, 20)
				if n.projects.events == 0 {
					t.Error("no event was switched on")
				}
				for _, secret := range []string{was, second, third} {
					if strings.Contains(said, dbreplica.Password([]byte(secret), siteA, "db")) {
						t.Error("a password is in the log")
					}
				}
				if left, err := dbreplica.EarlierPasswords(n.dir, siteA, "db", dbreplica.Password([]byte(n.secret), siteA, "db")); err != nil {
					t.Error(err)
				} else if len(left) > 0 && name != "nobody has written the init file again" {
					t.Errorf("%d replaced passwords are left", len(left))
				}
			})
		})
	}
}

// A dump that waits ends the hold of a database that is not here. When it cannot
// be loaded, there is still nothing: the project does not start on an empty
// database then, and the site is held back again.
func TestADumpThatCannotBeLoadedStartsNothingOnNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newWriter(t, epochPromote)
		n.add(siteA, oneDatabase)
		if err := os.RemoveAll(filepath.Join(n.dir, "sites", siteA, "files", "db")); err != nil {
			t.Fatal(err)
		}
		n.save(siteA, dbreplica.Record{Folder: "db", Service: "db", Reason: dbreplica.ReasonNoCopy})
		n.run()
		n.waits(5 * time.Minute)
		n.noStarts(siteA, "with nothing of its database")
		cut := func() {
			t.Helper()
			n.aDump(siteA)
			if err := os.WriteFile(filepath.Join(n.dir, "db-restore", siteA, "db.mysql.sql"), []byte("-- cut off"), 0o600); err != nil {
				t.Fatal(err)
			}
			n.waits(20 * time.Minute)
		}
		cut()
		n.noStarts(siteA, "with a dump that is cut off")
		if r, ok := n.recordOf(siteA, "db"); !ok || r.Files || r.Use != dbreplica.UseFiles || r.Reason != dbreplica.ReasonNoCopy {
			t.Errorf("the record is %+v, %v", r, ok)
		}
		n.messageHas("the database in db cannot start here")
		n.core.mu.Lock()
		log := slices.Clone(n.core.log)
		n.core.mu.Unlock()
		if !slices.ContainsFunc(log, func(l string) bool { return l == "keep db" }) {
			t.Errorf("the dump was not kept: %q", log)
		}

		// With the files that the backup copied it runs on those, as anywhere.
		n.restores(siteA, "copied")
		cut()
		if s := n.startsOf(siteA, "db"); len(s) != 1 || s[0].data != "copied" {
			t.Errorf("the starts are %+v", s)
		}
	})
}

// The dump of a backup is loaded into what is there. So the take-over comes first,
// and that the folder is another one since is no reason to set the dump aside: a
// restore is newer than the replica.
func TestAWaitingDumpIsLoadedAfterTheTakeOver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, data := aTakeOver(t, dbreplica.Record{Exclude: true}, someEvents)
		n.slow(data)
		n.run()
		n.waits(5 * time.Minute)
		n.aDump(siteA)
		n.core.loaded = func(id string) {
			n.restores(id, "from the dump")
			n.set(func() {
				n.disks["from the dump"].events = []fakeEvent{{schema: "app", name: "nightly", definer: "root@%", status: "DISABLED"}}
			})
		}
		n.waits(10 * time.Minute)
		if got := n.core.steps(); got != "" {
			t.Fatalf("while the replica waits: %s", got)
		}
		n.ends(siteA, false) // so that the replica lacks something, and the dump does not
		n.untilIt("the dump", 10*time.Minute, func() bool { return n.core.steps() != "" })
		if _, there := n.recordOf(siteA, "db"); there {
			t.Error("the dump is loaded before the take-over")
		}
		n.untilIt("the start", 5*time.Minute, func() bool { return n.runs(siteA) })
		if got := n.core.steps(); got != "new db, swap db" {
			t.Errorf("the steps are %q", got)
		}
		if s := n.startsOf(siteA, "db"); len(s) != 1 || s[0].data != "from the dump" || n.projects.events != 0 {
			t.Errorf("the starts are %+v, and %d events were switched on", s, n.projects.events)
		}
		n.messageHas("")
	})
}

// Before a take-over that a deletion overtakes is done, nothing else may know of
// the copy.
func TestADeletedSitesReplicaGoes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, data := aTakeOver(t, dbreplica.Record{Exclude: true})
		n.slow(data)
		n.run()
		n.waits(5 * time.Minute)
		n.sites.remove(siteA)
		n.untilIt("the end of the containers", 90*time.Minute, func() bool { return n.replicaHosts(siteA, nil) == 0 })
		n.waits(5 * time.Minute)
		copies := n.mgr.copiesDir(siteA, "db")
		if standingAt(copies, data) != standsFolder {
			t.Fatal("the copy went, and the site's files are still there")
		}
		// A site that the edit index still names was not deleted: its folder is missing.
		link := filepath.Join(n.dir, "edit-index", siteB)
		if err := errors.Join(os.MkdirAll(filepath.Dir(link), 0o755), os.Symlink("../sites/"+siteA, link), os.RemoveAll(filepath.Join(n.dir, "sites", siteA))); err != nil {
			if runtime.GOOS == "windows" {
				t.Skip("no right to make a symbolic link: ", err)
			}
			t.Fatal(err)
		}
		n.waits(3 * time.Minute)
		if standingAt(copies, data) != standsFolder {
			t.Fatal("the copy went, and the site is only missing")
		}
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
		n.waits(3 * time.Minute)
		if _, err := os.Lstat(filepath.Dir(copies)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("what the node had of the site: %v", err)
		}
	})
}

// The same while something of the deleted site cannot be removed: nothing is put
// among its files any more.
func TestADatabaseOfADeletedSiteIsNotTakenOver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, _ := aTakeOver(t, dbreplica.Record{Exclude: true})
		files := filepath.Join(n.dir, "sites", siteA, "files")
		if err := os.RemoveAll(files); err != nil {
			t.Fatal(err)
		}
		n.sites.update(siteA, func(cs *ext.ContainerSite) {
			*cs = ext.ContainerSite{ViewID: siteA, Owner: cs.Owner, Container: true, Locked: true, Deleted: true, ComposeErr: "it is missing"}
		})
		n.run()
		n.waits(30 * time.Minute)
		if _, err := os.Lstat(files); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the site has files again: %v", err)
		}
		if c := n.replicaHosts(siteA, nil); c != 0 {
			t.Errorf("%d containers of its replicas are left", c)
		}
	})
}

// No version of Sitebin may make an empty database there, also when the Engine is
// repaired with an older one.
func TestThePlacesAreReservedWithoutTheEngine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newWriter(t, epochPromote)
		n.add(siteA, oneDatabase)
		if err := os.RemoveAll(filepath.Join(n.dir, "sites", siteA, "files", "db")); err != nil {
			t.Fatal(err)
		}
		data := n.replica(siteA, dbreplica.Record{Exclude: true}, 15, 20)
		n.fake.mu.Lock()
		n.fake.pingErr = errors.New("connection refused")
		n.fake.mu.Unlock()
		n.run()
		n.waits(time.Second)
		if at := n.mgr.standing(siteA, "db"); at != standsEmptyFile {
			t.Errorf("in the place of the database is %v", at)
		}
		n.fake.mu.Lock()
		n.fake.pingErr = nil
		n.fake.mu.Unlock()
		n.untilIt("the start", 5*time.Minute, func() bool { return len(n.startsOf(siteA, "db")) > 0 && n.runs(siteA) })
		n.tookOver(siteA, data, 20)
	})
}

// The same node goes on as the writer in a new epoch: nobody else was at the folder.
func TestAPlacedReplicaIsOneInTheNextEpochToo(t *testing.T) {
	for _, step := range []string{"placed", "from-replica"} {
		t.Run("after "+step, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n, data := aTakeOver(t, dbreplica.Record{Exclude: true})
				cut, on := n.cutAt(step)
				n.run()
				n.untilIt("the cut", 5*time.Minute, cut)
				n.end()
				on()
				n.set(func() { n.epoch++; n.kind = epochResume })
				n.restart()
				n.untilIt("the start", 5*time.Minute, func() bool { return n.runs(siteA) })
				n.tookOver(siteA, data, 20)
				n.messageHas("")
			})
		})
	}
}

// Its owner gave the site other content: the replica is no one's database, and may
// be the only copy.
func TestASiteThatLeftContainerModeKeepsItsCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, data := aTakeOver(t, dbreplica.Record{Exclude: true})
		n.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Container = false })
		// An older try kept the place, before it was a static site.
		p := filepath.Join(n.dir, "sites", siteA, "files", "db")
		if err := errors.Join(os.RemoveAll(p), os.WriteFile(p, nil, 0o600)); err != nil {
			t.Fatal(err)
		}
		n.run()
		n.untilIt("the end of the record", 2*time.Minute, func() bool { _, ok := n.recordOf(siteA, "db"); return !ok })
		n.waits(time.Minute)
		if k := n.kepts(siteA, "db")[data]; !k.Waits || k.Why != dbreplica.ReasonNoContainerSite {
			t.Errorf("the replica is kept as %+v", k)
		}
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the site goes out with an empty file: %v", err)
		}
		if n.replicaHosts(siteA, nil) > 0 || !slices.Equal(n.marked(), []string{siteA}) {
			t.Errorf("a container is left, or marked is %v", n.marked())
		}
	})
}

// A copy waits for a person only as long as it may have something that the
// database lacks.
func TestAKeptCopyThatTheDatabaseHasWaitsNoLonger(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, data := aTakeOver(t, dbreplica.Record{Exclude: true})
		sets := map[string]string{"within": uuidOne + ":1-18", "beyond": uuidOne + ":1-20:25", "another's": "aaaaaaaa-71ca-11e1-9e33-c80aa9429562:1-3", "unknown": "", "no set": "what?",
			"within, but for a mark": uuidOne + ":1-20," + dbreplica.NewMark() + ":1-9"}
		i := 0
		for name, set := range sets {
			i++
			copy := fmt.Sprintf("d-%08x", 0xf0+i)
			n.holds(dbreplica.DataPath(siteA, "db", copy), name)
			if err := dbreplica.Keep(n.dir, siteA, "db", copy, dbreplica.Kept{Why: dbreplica.ReasonDiverged, Waits: true, Since: time.Now().UTC(), Set: set}); err != nil {
				t.Fatal(err)
			}
		}
		n.set(func() { n.disks[data].slow = true })
		n.run()
		n.waits(10 * time.Minute)
		for name, k := range n.kepts(siteA, "db") {
			if !k.Waits {
				t.Errorf("before the database runs, %s waits no longer", name)
			}
		}
		n.set(func() { n.disks[data].slow = false })
		n.untilIt("the start", 2*time.Minute, func() bool { return n.runs(siteA) })
		n.waits(5 * time.Minute)
		for name, k := range n.kepts(siteA, "db") {
			if want := !strings.HasPrefix(name, "within"); k.Waits != want {
				t.Errorf("%s: waits %v, want %v", name, k.Waits, want)
			}
		}

		// What the database gets later counts at the next look.
		n.set(func() { n.disks[data].set = mustSet(t, uuidOne+":1-30") })
		n.untilIt("the next look", keptAgain+2*time.Minute, func() bool { return !n.kepts(siteA, "db")["beyond"].Waits })
	})
}

// A node that had containers off when it became the writer had its replica standing
// still, and the site's files copied. The project starts on the files, and what was
// the replica waits for a decision.
func TestFilesThatCameLaterThanTheReplicaAreTheDatabase(t *testing.T) {
	for _, kind := range []string{epochSwitchover, epochPromote} {
		synctest.Test(t, func(t *testing.T) {
			n, data := aTakeOver(t, dbreplica.Record{})
			n.set(func() { n.kind = kind })
			if err := dbreplica.NoteCopied(n.dir, siteA, []string{"db"}, nil); err != nil {
				t.Fatal(err)
			}
			n.manager()
			n.run()
			n.untilIt("the start", 5*time.Minute, func() bool { return n.runs(siteA) })
			if on := n.databaseIn(siteA, "db"); on != "files" {
				t.Errorf("%s: the project runs on %q", kind, on)
			}
			if k := n.kepts(siteA, "db"); len(k) != 1 || !k[data].Waits {
				t.Errorf("%s: kept: %+v", kind, k)
			}
			if h := n.projects.events; h != 0 {
				t.Errorf("%s: %d events were switched on", kind, h)
			}
		})
	}
}
