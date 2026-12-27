//go:build ee

package containers

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/dbexec"
)

// Whether a replica and its primary have one history, and how far behind it is.

// restartPrimary starts the primary again: it has another server's name, and
// more in its log.
func (w *world) restartPrimary(p *fakePrimary, change func()) {
	w.set(func() {
		w.cutLocked() // before anything of the new one could get through
		p.server = uuidTwo
		p.log++
		change()
	})
}

func TestReplicationOpensOnlyAfterTheCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		was := w.rec()
		// The checks fail for now, so nothing says that the new server is right.
		w.set(func() {
			w.statement = func(remote bool, _ string) int {
				if remote {
					return 2013
				}
				return 0
			}
		})
		w.restartPrimary(p, func() { w.commitLocked(p, 3) })
		w.sleep(2 * replicaEvery)
		if h := w.host("db"); h.line != nil || w.caughtUp("db", p) {
			t.Fatal("it replicates from a server that was not checked")
		}
		if s := w.status("db"); s.State != dbreplica.Waiting {
			t.Errorf("meanwhile it is %+v", s)
		}
		w.set(func() { w.statement = nil })
		w.until("the check", time.Minute, func() bool { return w.caughtUp("db", p) && w.status("db").State == dbreplica.Replicating })
		if r := w.rec(); r.Source != uuidTwo || r.Log != 3 {
			t.Errorf("the record is %+v", r)
		}
		w.inUse("the replica", was)
	})
}

// The port is never open for a server the record does not name yet: its check
// has passed by then, and a promotion must know whose changes the replica has.
func TestTheRelayOpensForTheRecordedServerOnly(t *testing.T) {
	for name, change := range map[string]func(*world, *fakePrimary){
		"another server, the same history": func(w *world, p *fakePrimary) { w.commitLocked(p, 3) },
		"another server, a shorter one":    func(w *world, p *fakePrimary) { p.set = mustSet(w.t, uuidOne+":1-25") },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, p := seeded(t)
				w.copies.set(func() { w.copies.later = true })
				w.commit(p, 30)
				w.sleep(replicaEvery)
				db, saved := w.m.database(siteA, "db"), 0
				w.set(func() {
					// Whoever saves has the database's lock.
					w.saving = func(dbreplica.Record) {
						on, _, err := dbreplica.Load(w.dir, siteA, "db")
						if err != nil || db.relay == nil {
							return
						}
						db.relay.mu.Lock()
						defer db.relay.mu.Unlock()
						if saved++; db.relay.allowed != "" && db.relay.allowed != on.Source {
							t.Errorf("it is open for %s while the record names %s", db.relay.allowed, on.Source)
						}
					}
				})
				w.restartPrimary(p, func() { change(w, p) })
				w.sleep(3 * replicaEvery)
				if saved == 0 {
					t.Error("no record was saved")
				}
			})
		})
	}
}

// A primary that lost what the replica has already: from a backup, or made
// anew.
func TestAnImportedHistoryIsFound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		was := w.rec()
		w.commit(p, 30)
		w.until("the replica", time.Minute, func() bool { return w.caughtUp("db", p) })
		w.hush()
		w.restartPrimary(p, func() { p.set = mustSet(t, uuidOne+":1-25") })
		w.madeAnew("a replica that has more", was)
		if !slices.Contains(w.states(), "broken diverged") {
			t.Errorf("the states were %q", w.states())
		}
	})
}

// RESET BINARY LOGS AND GTIDS on a server that goes on: its numbers begin
// anew, and soon there are more of them than the replica has.
func TestAResetWithManyTransactionsIsFound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		was := w.rec()
		w.commit(p, 5) // so a mark is in the replica that a reset takes away
		w.sleep(2 * replicaEvery)
		w.hush()
		w.set(func() { p.set, p.log = mustSet(t, uuidOne+":1-100000"), 90 })
		w.madeAnew("numbers that were given twice", was)
		if !slices.Contains(w.states(), "broken diverged") {
			t.Errorf("the states were %q", w.states())
		}
	})
}

func TestALowerLogNumberIsFound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		was := w.rec()
		w.hush()
		w.set(func() { p.set, p.log = plus(p.set, p.server, 1, 5000), 1 })
		w.madeAnew("a log that began anew", was)
		if !slices.Contains(w.states(), "broken diverged") {
			t.Errorf("the states were %q", w.states())
		}
	})
	synctest.Test(t, func(t *testing.T) { // another server counts for itself
		w, p := seeded(t)
		was := w.rec()
		w.restartPrimary(p, func() { p.log = 1 })
		w.sleep(2 * replicaEvery)
		w.is("another server", dbreplica.Replicating, "")
		w.inUse("another server", was)
	})
}

// While it is broken it gets nothing, also when its primary looks right again.
func TestABrokenReplicaStaysBroken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		was := w.rec()
		w.copies.set(func() { w.copies.later = true })
		w.set(func() { p.log = 1 })
		w.sleep(replicaEvery)
		w.set(func() { p.log = 9 })
		w.commit(p, 4)
		w.cut()
		w.sleep(3 * replicaEvery)
		if s := w.status("db"); s.State != dbreplica.Broken || w.caughtUp("db", p) {
			t.Errorf("it is %+v, and has everything: %v", s, w.caughtUp("db", p))
		}
		w.inUse("a broken replica", was)
		// Also after a restart of Sitebin.
		w.stop()
		w.manager()
		w.copies.later, w.copies.made = true, 1
		w.start()
		w.sleep(2 * replicaEvery)
		if s := w.status("db"); s.State != dbreplica.Broken || w.caughtUp("db", p) {
			t.Errorf("after a restart it is %+v", s)
		}
	})
}

func TestTheEventsThatAreOffAreRecorded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		w.set(func() { p.off = [][2]string{{"appdb", "nightly"}} })
		w.sleep(replicaEvery)
		if r := w.rec(); len(r.EventsOff) != 1 || r.EventsOff[0] != dbreplica.EventName("appdb", "nightly") {
			t.Errorf("the events are %q", r.EventsOff)
		}
		w.set(func() { p.off = nil })
		w.sleep(replicaEvery)
		if r := w.rec(); len(r.EventsOff) != 0 {
			t.Errorf("the events are %q", r.EventsOff)
		}
	})
}

// ---- marks ----

// marksOf is the number of the last mark of a record's that the primary has.
func (w *world) marksOf(p *fakePrimary, r dbreplica.Record) uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return p.set.highest(r.Mark)
}

func TestAnIdleDatabaseGetsNoMarks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		w.commit(p, 1)
		w.sleep(3 * replicaEvery)
		if n := w.marksOf(p, w.rec()); n != 1 {
			t.Fatalf("one change got %d marks", n)
		}
		// Another follower marks it, too: that is no change.
		for n := range uint64(20) {
			w.set(func() { p.set = plus(p.set, markTwo, n+1, n+1) })
			w.sleep(replicaEvery)
		}
		if n := w.marksOf(p, w.rec()); n != 1 {
			t.Errorf("an idle database got %d marks", n)
		}
		w.is("an idle database", dbreplica.Replicating, "")
	})
}

func TestABusyDatabaseGetsAMarkAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		w.set(func() { p.busy = true })
		w.sleep(time.Hour)
		if n := w.marksOf(p, w.rec()); n < 100 || n > 145 {
			t.Errorf("an hour of changes got %d marks", n)
		}
		if s := w.status("db"); s.State != dbreplica.Replicating || s.Behind > replicaEvery {
			t.Errorf("it is %+v", s)
		}
		if r := w.rec(); time.Since(r.LastSeen) > seenEvery+2*replicaEvery {
			t.Errorf("it was last up to date at %v, by its record", r.LastSeen)
		}
	})
}

func TestMarksAreNumberedOnAfterARestart(t *testing.T) {
	for name, forget := range map[string]func(*world){
		"the record knows":     func(*world) {},
		"the record is behind": func(w *world) { w.change(func(r *dbreplica.Record) { r.MarkNo = 0 }) },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, p := seeded(t)
				for range 3 {
					w.commit(p, 1)
					w.sleep(replicaEvery)
				}
				before := w.marksOf(p, w.rec())
				w.stop()
				forget(w)
				w.manager()
				w.start()
				w.sleep(replicaEvery)
				w.commit(p, 1)
				w.sleep(2 * replicaEvery) // a number that is used twice is an error of the primary's
				if r := w.rec(); w.marksOf(p, r) <= before || r.MarkNo != w.marksOf(p, r) {
					t.Errorf("%d marks before, %d after, the record says %d", before, w.marksOf(p, r), r.MarkNo)
				}
			})
		})
	}
}

// How far behind it is, is the age of the oldest mark it does not have.
func TestTheFirstRowAfterAnIdleHourIsNotAnHourBehind(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		w.sleep(time.Hour)
		w.set(func() { w.slow = true })
		w.commit(p, 1)
		soon := replicaEvery + replicaSoon + time.Second
		w.sleep(soon)
		if s := w.status("db"); s.State != dbreplica.Replicating || s.Behind <= 0 || s.Behind > soon {
			t.Errorf("after an idle hour it is %+v", s)
		}
		for range 10 {
			w.commit(p, 1)
			w.sleep(replicaEvery)
		}
		if s := w.status("db"); s.Behind < 10*replicaEvery || s.Behind > 10*replicaEvery+soon {
			t.Errorf("after five minutes it is %v behind", s.Behind)
		}
		w.set(func() { w.slow = false })
		w.sleep(2 * replicaEvery)
		if s := w.status("db"); s.Behind != 0 {
			t.Errorf("up to date again it is %v behind", s.Behind)
		}
	})
}

// readOnly has the primary refuse every mark, while others may still write.
func (w *world) readOnly() {
	w.set(func() {
		w.statement = func(remote bool, statement string) int {
			if remote && strings.Contains(statement, "gtid_next") {
				return 1290
			}
			return 0
		}
	})
}

// Without marks it is as far behind as the last time it had everything.
func TestAReplicaThatCannotBeMarkedSaysHowFarBehindItIs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		w.sleep(time.Hour) // idle, which is not behind
		w.readOnly()
		w.set(func() { w.slow = true })
		said := logged(func() {
			w.commit(p, 1000)
			w.sleep(time.Hour)
		})
		if s := w.status("db"); s.State != dbreplica.Replicating || s.Behind < time.Hour-2*replicaEvery || s.Behind > time.Hour+replicaEvery {
			t.Errorf("an hour without a change that was applied, and it is %+v", s)
		}
		if n := strings.Count(said, "1290"); n != 1 {
			t.Errorf("the error is logged %d times:\n%s", n, said)
		}

		// What it knows of that outlives Sitebin.
		w.stop()
		w.manager()
		w.copies.made = 1
		w.start()
		w.sleep(replicaEvery)
		if s := w.status("db"); s.State != dbreplica.Replicating || s.Behind < time.Hour-seenEvery || s.Behind > time.Hour+2*seenEvery {
			t.Errorf("after a restart it is %+v", s)
		}

		w.set(func() { w.slow = false })
		w.sleep(2 * replicaEvery)
		if s := w.status("db"); s.State != dbreplica.Replicating || s.Behind != 0 {
			t.Errorf("up to date again it is %+v", s)
		}
	})
	synctest.Test(t, func(t *testing.T) { // it keeps up with changes that never end
		w, p := seeded(t)
		w.readOnly()
		w.set(func() { p.busy = true })
		for range 60 {
			w.sleep(time.Minute)
			if s := w.status("db"); s.State != dbreplica.Replicating || s.Behind > replicaEvery {
				t.Fatalf("it is %+v", s)
			}
		}
	})
}

// The last mark it had is as old as the last time it had everything, also for a
// Sitebin that was only just started.
func TestAnOldMarkIsNoNewsAfterARestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		w.commit(p, 1)
		w.sleep(3 * replicaEvery)
		if w.rec().MarkNo == 0 {
			t.Fatal("it was never marked")
		}
		w.readOnly()
		w.set(func() { w.slow = true })
		w.commit(p, 1000)
		w.sleep(time.Hour)
		w.stop()
		seen := w.rec().LastSeen
		w.change(func(r *dbreplica.Record) { r.Exclude, r.Files = false, true })
		w.manager()
		w.copies.made = 1
		w.start()
		// Its connection went with Sitebin. When its first try is a moment before
		// Sitebin listens again, the next one is five seconds later.
		w.sleep(time.Second)
		w.until("connected again", 3*replicaSoon, func() bool { return w.status("db").Reason != dbreplica.ReasonNoConnection })
		for _, d := range []time.Duration{0, replicaEvery, 5 * time.Minute} {
			w.sleep(d)
			if s := w.status("db"); s.State != dbreplica.Replicating || s.Behind < time.Hour-seenEvery {
				t.Errorf("%v later it is %+v", d, s)
			}
		}
		if r := w.rec(); !r.LastSeen.Equal(seen) || r.Exclude {
			t.Errorf("it had everything at %v; the record is %+v", seen, r)
		}
	})
}

// The project may be stopping: what cannot be marked changes nothing.
func TestAMarkThatCannotBeCommittedChangesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		was := w.rec()
		w.set(func() {
			w.statement = func(remote bool, statement string) int {
				if remote && strings.Contains(statement, "gtid_next") {
					return 1290 // read-only
				}
				return 0
			}
		})
		w.commit(p, 1)
		w.sleep(3 * replicaEvery)
		w.is("without a mark", dbreplica.Replicating, "")
		if r := w.rec(); r.MarkNo != was.MarkNo || r.Data != was.Data {
			t.Errorf("the record is %+v", r)
		}
	})
}

// On a full disk the primary's writes hang, and go on by themselves once there
// is room. Nothing is wrong with a replica then, however long it takes.
func TestAFullDiskOfTheWritersIsWaitedFor(t *testing.T) {
	for name, first := range map[string]string{
		"the mark is the first that hangs": "",
		"the application's write is":       "the application's",
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, p := seeded(t)
				was := w.rec()
				h := w.host("db")
				w.commit(p, 3)
				w.hush()
				w.set(func() {
					p.full = true
					if first != "" {
						p.waiting = append(p.waiting, first)
					}
				})
				w.sleep(2 * time.Minute)
				w.is("a full disk", dbreplica.Waiting, dbreplica.ReasonWritesHang)
				w.sleep(5 * time.Hour)
				w.is("after hours", dbreplica.Waiting, dbreplica.ReasonWritesHang)
				w.inUse("after hours", was)
				if r := w.rec(); !r.Exclude || w.asks() != 0 {
					t.Errorf("the record is %+v, %d copies of the files were asked for", r, w.asks())
				}
				if made, wanted, gave := w.copies.counts(); made != 1 || wanted != 1 || gave != 0 {
					t.Errorf("%d copies made, %d wanted, given up %d times", made, wanted, gave)
				}
				for _, s := range w.states() {
					if strings.HasPrefix(s, "broken") {
						t.Errorf("the states were %q", w.states())
					}
				}
				// Each one that waits is one of the customer's connections.
				if p.most > 2 {
					t.Errorf("%d statements waited at a time", p.most)
				}

				w.room(p)
				w.until("room", 2*replicaEvery, func() bool { return w.status("db").State == dbreplica.Replicating && w.caughtUp("db", p) })
				w.sleep(2 * replicaEvery)
				w.is("with room", dbreplica.Replicating, "")
				r := w.rec()
				if s := w.status("db"); s.Behind != 0 || r.MarkNo != 1 || w.marksOf(p, r) != 1 { // the one that hung
					t.Errorf("it is %v behind, its mark is %d of %d", s.Behind, r.MarkNo, w.marksOf(p, r))
				}
				if now := w.host("db"); now.id != h.id || now.starts != h.starts {
					t.Error("its container was touched")
				}
				w.inUse("with room", was)
			})
		})
	}
}

// Each new Sitebin asks before it sends anything that could wait there, too.
func TestARestartLeavesNoMoreStatementsWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		was := w.rec()
		w.commit(p, 1)
		w.set(func() { p.full = true })
		w.sleep(5 * time.Minute)
		for range 10 {
			w.stop()
			w.manager()
			w.copies.made = 1
			w.start()
			w.sleep(5 * time.Minute)
			w.is("a full disk", dbreplica.Waiting, dbreplica.ReasonWritesHang)
		}
		if p.most > 2 {
			t.Errorf("%d statements waited at a time", p.most)
		}
		w.room(p)
		w.sleep(2 * replicaEvery)
		w.is("with room", dbreplica.Replicating, "")
		w.inUse("with room", was)
	})
}

// Nobody knows whether a mark without an answer was committed. One that never
// was must not count as something the replica lacks.
func TestAMarkThatGotLostIsMadeAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		was := w.rec()
		w.set(func() { p.loses = true })
		w.commit(p, 1)
		w.sleep(2 * replicaEvery)
		w.set(func() { p.loses = false })
		w.sleep(2*replicaEvery + replicaSoon)
		w.is("after a lost mark", dbreplica.Replicating, "")
		if s, r := w.status("db"), w.rec(); s.Behind != 0 || w.marksOf(p, r) != 1 || r.MarkNo != 1 {
			t.Errorf("it is %v behind, its mark is %d of %d", s.Behind, r.MarkNo, w.marksOf(p, r))
		}
		w.inUse("after a lost mark", was)
	})
}

// ---- goroutines ----

func TestCloseInTheMiddleOfARound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.site(siteA, oneDatabase)
		w.copies.hold = make(chan struct{}) // a seeding that never ends by itself
		w.start()
		w.sleep(time.Second)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := w.m.Close(ctx); err != nil {
			t.Fatal(err)
		}
		w.m.Applied(siteA, copyOf("db"))
		w.m.Kick(siteA)
		n := w.reports()
		w.sleep(3 * replicaEvery)
		if w.reports() != n {
			t.Error("it goes on after its end")
		}
	})
}

// failingEngine is an Engine some of whose answers a test changes.
type failingEngine struct {
	engine
	stop func(ctx context.Context) error // before a container is stopped
}

func (e failingEngine) ContainerStop(ctx context.Context, id string, grace time.Duration) error {
	if err := e.stop(ctx); err != nil {
		return err
	}
	return e.engine.ContainerStop(ctx, id, grace)
}

// A start that did not come about helps nobody, and proves nothing.
func TestAReplicaIsNotThrownAwayBeforeItWasStartedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		was, stops := w.rec(), 0
		db := w.m.database(siteA, "db")
		db.lock.Lock()
		w.m.eng = failingEngine{w.m.eng, func(context.Context) error {
			if stops++; stops == 1 {
				return errors.New("the Engine is busy")
			}
			return nil
		}}
		db.lock.Unlock()
		w.set(func() { w.live("db").disk.account = "" })
		w.commit(p, 1)
		w.sleep(3 * replicaPatience)
		w.is("after the second try", dbreplica.Replicating, "")
		w.inUse("after the second try", was)
	})
}

func TestAStarvedReplicaIsNotStartedAllTheTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		w.set(func() { w.noCopies, w.receiveEnds = true, 1593 })
		w.ends(true)
		w.commit(p, 1)
		w.hush()
		said := logged(func() { w.sleep(time.Hour) })
		if n := w.said("START REPLICA IO_THREAD"); n == 0 || n > int(time.Hour/receiveEvery)+1 {
			t.Errorf("the thread was started %d times", n)
		}
		if n := strings.Count(said, "1593"); n != 1 {
			t.Errorf("the error is logged %d times:\n%s", n, said)
		}
	})
}

// hangingExec is a replica whose server never ends one kind of statement.
type hangingExec struct {
	dbexec.Engine
	part string
	hung *atomic.Int32
}

func (e hangingExec) Exec(ctx context.Context, container string, c dbexec.Cmd) (int, error) {
	if !strings.Contains(string(c.Stdin), e.part) {
		return e.Engine.Exec(ctx, container, c)
	}
	e.hung.Add(1)
	<-ctx.Done()
	return -1, ctx.Err()
}

func TestAStartThatHangsInTheReplicaIsWaitedFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		var hung atomic.Int32
		db := w.m.database(siteA, "db")
		db.lock.Lock()
		w.m.exec = hangingExec{w, "START REPLICA", &hung}
		db.lock.Unlock()
		w.ends(false)
		w.commit(p, 1)
		w.until("the start", time.Minute, func() bool {
			w.set(func() { w.live("db").waiting = int(hung.Load()) })
			return hung.Load() > 0
		})
		w.sleep(time.Hour)
		if n := hung.Load(); n != 1 {
			t.Errorf("%d statements wait in the replica's server", n)
		}
		w.is("while it hangs", dbreplica.Waiting, dbreplica.ReasonEngine)
	})
}
