//go:build ee

package containers

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/internal/ext"
)

const keptData = "d-000000f0"

// aKeptCopy is a writer whose site has a database of its own, "now", and a kept
// copy of it whose time is over: the database of a replica that had 15
// transactions and still knows its primary.
func aKeptCopy(t *testing.T) (n *writer, copy string) {
	t.Helper()
	n = newWriter(t, epochPromote)
	n.add(siteA, oneDatabase)
	n.holds("sites/"+siteA+"/files/db", "now")
	return n, n.keeps(siteA, keptData)
}

// keeps gives the site a kept copy with this name while it was in use.
func (n *writer) keeps(id, data string) (copy string) {
	n.t.Helper()
	n.holds(dbreplica.DataPath(id, "db", data), data)
	n.set(func() {
		n.disks[data].set, n.disks[data].channel = mustSet(n.t, uuidOne+":1-15"), true
		n.disks[data].events = []fakeEvent{{schema: "app", name: "nightly", definer: "root@%", status: "REPLICA_SIDE_DISABLED"}}
	})
	since := time.Now().UTC().Add(-40 * 24 * time.Hour)
	if err := dbreplica.Keep(n.dir, id, "db", data, dbreplica.Kept{Why: dbreplica.ReasonDiverged, Waits: true, Since: since}); err != nil {
		n.t.Fatal(err)
	}
	return n.kepts(id, "db")[data].Name
}

func (n *writer) asks(id, copy string) {
	n.t.Helper()
	if err := dbreplica.AskUse(n.dir, id, dbreplica.Request{Folder: "db", Copy: copy, At: time.Now().UTC()}); err != nil {
		n.t.Fatal(err)
	}
}

// refused requires that nothing is asked for any more, and why.
func (n *writer) refused(id, copy, why string) {
	n.t.Helper()
	asked, err := dbreplica.ListUses(n.dir, id)
	if len(asked) > 0 || err != nil {
		n.t.Errorf("still asked for: %+v, %v", asked, err)
	}
	failed, err := dbreplica.ListFailedUses(n.dir, id)
	if len(failed) != 1 || err != nil || failed[0].Copy != copy || failed[0].Failed != why {
		n.t.Errorf("what became of it: %+v, %v, want %q", failed, err, why)
	}
}

// startsFrom requires that the last start of the site's database, one of this
// many, was on the copy, and that the one before it is kept for its long time.
func (n *writer) startsFrom(id string, starts int, before string, asked time.Time) {
	n.t.Helper()
	s := n.startsOf(id, "db")
	if len(s) != starts || s[len(s)-1].data != keptData || s[len(s)-1].set.String() != uuidOne+":1-15" {
		n.t.Errorf("the starts are %+v, want %d and the last on %s", s, starts, keptData)
	}
	if n.databaseIn(id, "db") != keptData {
		n.t.Errorf("the site's folder has %q", n.databaseIn(id, "db"))
	}
	k := n.kepts(id, "db")
	if _, still := k[keptData]; still || len(k) != 1 || !k[before].Waits || k[before].Since.Before(asked) {
		n.t.Errorf("kept: %+v", k)
	}
	if recs := dbreplica.ListSite(n.dir, id); len(recs.Records) > 0 || recs.Err != nil {
		n.t.Errorf("the records that are left: %+v, %v", recs.Records, recs.Err)
	}
	asks, err := dbreplica.ListUses(n.dir, id)
	failed, ferr := dbreplica.ListFailedUses(n.dir, id)
	if len(asks)+len(failed) > 0 || err != nil || ferr != nil {
		n.t.Errorf("left of what was asked for: %+v, %+v, %v, %v", asks, failed, err, ferr)
	}
	if n.projects.events > 0 {
		n.t.Errorf("%d events were switched on, and nobody knows which were off", n.projects.events)
	}
	if !slices.Contains(n.marked(), id) {
		n.t.Error("the followers were not told")
	}
	if !n.mgr.hasGap(id, "db") {
		n.t.Error("the other nodes' replicas may follow it as if nothing had happened")
	}
}

// What a person asked for is done as an ordinary take-over is, at any time, and
// both databases stay.
func TestUseAKeptCopy(t *testing.T) {
	bubble := func(name string, fn func(t *testing.T)) { t.Run(name, func(t *testing.T) { synctest.Test(t, fn) }) }

	bubble("the project runs meanwhile", func(t *testing.T) {
		n, copy := aKeptCopy(t)
		n.run()
		n.untilIt("the first start", 2*time.Minute, func() bool { return n.runs(siteA) })
		// The other nodes' replicas follow the database that is in use.
		if err := dbreplica.ClearNote(n.dir, siteA, "db", dbreplica.NoteWithoutSettings); err != nil {
			t.Fatal(err)
		}
		n.waits(10 * time.Minute)
		if s := n.sites.get(siteA).Observed.Services; !s[0].Unbroken || n.mgr.hasGap(siteA, "db") {
			t.Fatalf("before, nothing is missing: %+v", s)
		}
		asked := time.Now()
		n.asks(siteA, copy)
		n.untilIt("the next start", 3*time.Minute, func() bool { return len(n.startsOf(siteA, "db")) == 2 && n.runs(siteA) })
		n.waits(3 * time.Minute)
		n.startsFrom(siteA, 2, "now", asked)
	})

	bubble("the writer was off", func(t *testing.T) {
		n, copy := aKeptCopy(t)
		asked := time.Now()
		n.asks(siteA, copy)
		if ok, why, err := n.mgr.mayStart(n.sites.get(siteA)); ok || why != useMessage || err != nil {
			t.Errorf("may start: %v, %q, %v", ok, why, err)
		}
		n.run()
		n.untilIt("the start", 3*time.Minute, func() bool { return n.runs(siteA) })
		n.waits(3 * time.Minute)
		n.startsFrom(siteA, 1, "now", asked)
	})

	for _, step := range append([]string{"use: record", "use: copy", "use: request"}, takeOverSteps...) {
		bubble("a cut after "+step, func(t *testing.T) {
			n, copy := aKeptCopy(t)
			n.run()
			n.untilIt("the first start", 2*time.Minute, func() bool { return n.runs(siteA) })
			asked := time.Now()
			cut, on := n.cutAt(step)
			n.asks(siteA, copy)
			n.untilIt("the cut", 5*time.Minute, cut)
			if step == "use: record" { // the request and the note have the copy still
				if k := n.kepts(siteA, "db"); k[keptData].Name != copy || k[keptData].Why != dbreplica.ReasonDiverged {
					t.Errorf("kept: %+v", k)
				}
			} else {
				n.whole("after the cut", siteA, keptData)
			}
			n.waits(2 * time.Minute)
			if s := n.startsOf(siteA, "db"); step != "record" && len(s) != 1 {
				t.Errorf("after the cut it was started: %+v", s)
			}
			if _, kept := n.kepts(siteA, "db")["now"]; !kept && n.databaseIn(siteA, "db") != "now" {
				t.Error("the database that was in use is gone")
			}
			n.end()
			on()
			n.restart()
			n.untilIt("the next start", 6*time.Minute, func() bool { return len(n.startsOf(siteA, "db")) == 2 && n.runs(siteA) })
			n.waits(3 * time.Minute)
			n.startsFrom(siteA, 2, "now", asked)
		})
	}

	bubble("the copy is gone", func(t *testing.T) {
		n, copy := aKeptCopy(t)
		n.run()
		n.untilIt("the first start", 2*time.Minute, func() bool { return n.runs(siteA) })
		n.asks(siteA, copy)
		if err := dbreplica.RemoveKept(n.dir, siteA, "db", copy); err != nil {
			t.Fatal(err)
		}
		n.waits(5 * time.Minute)
		n.refused(siteA, copy, "the copy is not there any more")
		if s := n.startsOf(siteA, "db"); len(s) != 1 || !n.runs(siteA) || n.databaseIn(siteA, "db") != "now" {
			t.Errorf("the project did not run on: %+v", s)
		}
	})

	bubble("the copy is not whole", func(t *testing.T) {
		n, copy := aKeptCopy(t)
		if err := os.Remove(filepath.Join(n.dir, filepath.FromSlash(dbreplica.DataPath(siteA, "db", copy)), "mysql.ibd")); err != nil {
			t.Fatal(err)
		}
		n.asks(siteA, copy)
		n.run()
		n.untilIt("the start", 2*time.Minute, func() bool { return n.runs(siteA) })
		if failed, err := dbreplica.ListFailedUses(n.dir, siteA); len(failed) != 1 || err != nil {
			t.Errorf("what became of it: %+v, %v", failed, err)
		}
		if s := n.startsOf(siteA, "db"); len(s) != 1 || s[0].data != "now" {
			t.Errorf("the starts are %+v", s)
		}
	})

	bubble("the copy was never finished", func(t *testing.T) {
		n, _ := aKeptCopy(t)
		// The node became the writer while it made a replica: no record names it. One
		// that a record names was finished.
		n.save(siteA, dbreplica.Record{Folder: "db", Service: "db", Files: true, State: dbreplica.Seeding, Data: "d-000000f2"})
		n.holds(dbreplica.DataPath(siteA, "db", "d-000000f1"), "half")
		n.holds(dbreplica.DataPath(siteA, "db", "d-000000f2"), "whole")
		n.run()
		n.untilIt("the start", 3*time.Minute, func() bool { return n.runs(siteA) })
		half := n.kepts(siteA, "db")["half"]
		if half.Waits || half.Why != dbreplica.ReasonUnfinished {
			t.Errorf("kept: %+v", half)
		}
		if whole := n.kepts(siteA, "db")["whole"]; !whole.Waits || whole.Why != dbreplica.ReasonReplaced {
			t.Errorf("kept: %+v", whole)
		}
		n.asks(siteA, half.Name)
		n.waits(3 * time.Minute)
		n.refused(siteA, half.Name, dbreplica.ReasonUnfinished.Text())
		if n.databaseIn(siteA, "db") != "now" || !n.runs(siteA) {
			t.Error("the project did not run on")
		}
	})

	bubble("the site is locked", func(t *testing.T) {
		n, copy := aKeptCopy(t)
		n.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Locked = true })
		n.asks(siteA, copy)
		n.run()
		n.waits(3 * time.Minute)
		n.refused(siteA, copy, "the site is locked")
	})

	bubble("the site waits for a person", func(t *testing.T) {
		n, copy := aKeptCopy(t)
		n.save(siteA, dbreplica.Record{Folder: "db", Service: "db", Reason: dbreplica.ReasonNoCopy})
		n.run()
		n.waits(5 * time.Minute)
		n.noStarts(siteA, "before somebody decided")
		asked := time.Now()
		n.asks(siteA, copy)
		n.untilIt("the start", 3*time.Minute, func() bool { return n.runs(siteA) })
		n.waits(3 * time.Minute)
		n.startsFrom(siteA, 1, "now", asked)
	})

	bubble("another copy is being taken over", func(t *testing.T) {
		n, copy := aKeptCopy(t)
		other := n.replica(siteA, dbreplica.Record{Exclude: true}, 20, 20)
		n.core.replaceFails = os.ErrPermission
		n.run()
		n.waits(5 * time.Minute)
		n.noStarts(siteA, "while the folder cannot be moved")
		n.core.replaceFails = nil
		n.asks(siteA, copy)
		n.untilIt("the start", 5*time.Minute, func() bool { return n.runs(siteA) })
		if s := n.startsOf(siteA, "db"); len(s) != 1 || s[0].data != keptData {
			t.Errorf("the starts are %+v", s)
		}
		if k := n.kepts(siteA, "db"); len(k) != 2 || !k["now"].Waits || !k[other].Waits {
			t.Errorf("kept: %+v", k)
		}
	})

	bubble("what was asked for cannot be read", func(t *testing.T) {
		n, copy := aKeptCopy(t)
		n.asks(siteA, copy)
		file := filepath.Join(n.dir, filepath.FromSlash(dbreplica.Dir), siteA, "db", "use.json")
		if err := os.WriteFile(file, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		n.run()
		n.waits(5 * time.Minute)
		n.noStarts(siteA, "on a database that somebody wanted replaced")
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
		n.untilIt("the start", 3*time.Minute, func() bool { return n.runs(siteA) })
	})
}
