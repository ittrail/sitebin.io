//go:build ee

package containers

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/internal/ext"
)

// What happens at the same time.

// manyDatabases is a project of n databases.
func manyDatabases(n int) string {
	var b strings.Builder
	b.WriteString("services:\n")
	for i := range n {
		fmt.Fprintf(&b, "  db%d:\n    image: mysql-8.4\n    environment:\n      MYSQL_ROOT_PASSWORD: rootpassword\n    volumes:\n      - data%d:/var/lib/mysql\n", i, i)
	}
	return b.String()
}

func TestAtMostFourDatabasesAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.site(siteA, manyDatabases(9))
		w.set(func() {
			for _, p := range w.primaries {
				p.answer = dbreplica.ReasonNotInnoDB
			}
		})
		var mu sync.Mutex
		var now, most int
		dial := w.m.cfg.Dial
		w.m.cfg.Dial = func(ctx context.Context, site, service string, use dbreplica.StreamUse) (net.Conn, string, error) {
			mu.Lock()
			now++
			most = max(most, now)
			mu.Unlock()
			time.Sleep(time.Second) // a slow writer
			mu.Lock()
			now--
			mu.Unlock()
			return dial(ctx, site, service, use)
		}
		w.start()
		w.sleep(10 * time.Second)
		if most != replicaSlots {
			t.Errorf("%d databases at a time", most)
		}
		for i := range 9 {
			if s := w.status(fmt.Sprintf("db%d", i)); s.State != dbreplica.None {
				t.Errorf("db%d is %+v", i, s)
			}
		}
	})
}

// Servers that hang keep their places, and those of others only once.
func TestServersThatHangDoNotHoldUpTheOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.site(siteA, manyDatabases(9))
		w.start()
		w.until("all of them", 10*time.Minute, func() bool {
			for i := range 9 {
				if w.status(fmt.Sprintf("db%d", i)).State != dbreplica.Replicating {
					return false
				}
			}
			return true
		})
		w.set(func() {
			for _, h := range w.hosts {
				h.full = h.name != replicaName(siteA, "db0", replicaNode)
			}
		})
		w.sleep(3 * time.Minute)
		w.hush()
		w.sleep(time.Hour)
		// Only the one that answers gets as far as its primary.
		if n := w.said("r " + primaryQuestion); n < 100 {
			t.Errorf("it was looked at %d times in an hour", n)
		}
	})
}

func TestOneDatabaseIsSeededAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.site(siteA, manyDatabases(3))
		hold := make(chan struct{})
		w.copies.hold = hold
		w.start()
		w.sleep(replicaEvery)
		if n := w.copies.begin(); n != 1 {
			t.Fatalf("%d seedings began", n)
		}
		for i := range 3 {
			if s := w.status(fmt.Sprintf("db%d", i)); s.State != dbreplica.Seeding {
				t.Errorf("db%d is %+v", i, s)
			}
		}
		close(hold)
		w.until("all of them", 2*time.Minute, func() bool {
			for i := range 3 {
				if w.status(fmt.Sprintf("db%d", i)).State != dbreplica.Replicating {
					return false
				}
			}
			return true
		})
	})
}

// The files arrive while it is seeded, which may take hours.
func TestFilesThatArriveDuringASeedingCount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.site(siteA, oneDatabase)
		w.noCopies = true
		w.copies.hold = make(chan struct{})
		w.start()
		w.sleep(replicaEvery)
		w.is("before", dbreplica.Waiting, dbreplica.ReasonNoCopy)
		w.m.Applied(siteA, copyOf("db"))
		w.sleep(replicaEvery)
		w.is("after", dbreplica.Seeding, "")
		if r := w.rec(); !r.Files {
			t.Errorf("the record is %+v", r)
		}
	})
}

// Whoever waits for a database that is dropped meanwhile gets the one that
// everybody else uses from then on.
func TestALockThatWasWaitedForIsTheDatabases(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		old := w.m.database(siteA, "db")
		old.lock.Lock()
		got := make(chan *replicaDB, 1)
		go func() {
			db, err := w.m.lockDatabase(t.Context(), siteA, "db")
			if err != nil {
				t.Error(err)
			}
			got <- db
		}()
		synctest.Wait()
		(&replicaWork{m: w.m, db: old}).forget()
		now := w.m.database(siteA, "db") // another round of the site
		old.lock.Unlock()
		if db := <-got; db != now || now.lock.tryLock() || !old.lock.tryLock() {
			t.Error("two can work on one database")
		}
	})
}

// The warnings of a seeding are its own.
func TestASeedingThatCannotSaveWarns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.site(siteA, oneDatabase)
		w.copies.hold = make(chan struct{})
		record := w.m.record
		w.m.record = func(dir, site string, r dbreplica.Record) (bool, error) {
			if r.State == dbreplica.Seeding {
				return false, errors.New("no space left")
			}
			return record(dir, site, r)
		}
		w.start()
		w.sleep(3 * replicaEvery)
		w.is("it cannot be saved", dbreplica.None, "")
	})
}

// A seeding that nobody would keep the copy of ends at once.
func TestASeedingEndsWithItsProject(t *testing.T) {
	for name, change := range map[string]func(*world){
		"switched off": func(w *world) { dbreplica.SetSwitchedOff(w.dir, siteA, true) },
		"not wanted":   func(w *world) { w.project(func(cs *ext.ContainerSite) { cs.Enabled = false }) },
		"its service":  func(w *world) { w.project(func(cs *ext.ContainerSite) { cs.Compose = []byte(manyDatabases(1)) }) },
		"the site":     func(w *world) { w.sites.remove(siteA); w.set(func() { w.gone[siteA] = true }) },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t)
				w.site(siteA, oneDatabase)
				w.copies.hold = make(chan struct{})
				w.start()
				w.sleep(2 * time.Second)
				w.copies.set(func() { w.copies.hold = nil })
				change(w)
				w.sleep(replicaEvery)
				select {
				case w.m.seeding <- struct{}{}:
					<-w.m.seeding
				default:
					t.Error("it still runs")
				}
				if r, _ := w.recOf(siteA, "db"); r.Use == dbreplica.UseReplica {
					t.Errorf("it has a replica: %+v", r)
				}
			})
		})
	}
}

// Reports, rounds, the check of a handover and the end, from all sides.
func TestEverythingAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		p := w.site(siteA, manyDatabases(5))
		w.site(siteB, oneDatabase)
		w.start()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
		defer cancel()
		var wg sync.WaitGroup
		every := func(d time.Duration, fn func()) {
			wg.Go(func() {
				for ctx.Err() == nil {
					time.Sleep(d)
					fn()
				}
			})
		}
		every(700*time.Millisecond, func() { w.m.Kick(siteA) })
		every(1100*time.Millisecond, func() { w.m.Applied(siteA, copyOf("data0", "data1", "data3")) })
		every(3*time.Second, func() { w.commit(p, 1) })
		every(17*time.Second, func() { w.cut() })
		every(41*time.Second, func() {
			w.set(func() { w.handover = true })
			c, end := context.WithTimeout(ctx, 7*time.Second)
			w.m.CheckCheckpoints(c)
			end()
			w.set(func() { w.handover = false })
		})
		every(53*time.Second, func() {
			w.mu.Lock()
			defer w.mu.Unlock()
			for _, h := range w.hosts {
				w.endLocked(h, 1, false)
				break
			}
		})
		wg.Wait()
		if err := w.m.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}

// A promotion renames the data into the site's files.
func TestANodeWithItsReplicasOnAnotherDiskHasNone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.site(siteA, oneDatabase)
		w.m.rename = func(_ *os.Root, from, to string) error {
			if from != "sites/"+siteA+"/files/db" || to != dbreplica.Dir+"/"+siteA {
				t.Errorf("it is asked for %s to %s", from, to)
			}
			return &os.LinkError{Op: "rename", Old: from, New: to, Err: syscall.EXDEV}
		}
		w.start()
		w.sleep(replicaEvery)
		w.is("on another disk", dbreplica.None, dbreplica.ReasonOtherFileSystem)
		if made, wanted, _ := w.copies.counts(); made+wanted != 0 {
			t.Error("it was seeded")
		}
	})
	synctest.Test(t, func(t *testing.T) { // moved there later
		w, _ := seeded(t)
		w.stop()
		w.manager()
		w.m.rename = func(*os.Root, string, string) error { return syscall.EXDEV }
		w.start()
		w.gaveUp("moved to another disk", 2*replicaEvery)
	})
}

// The reason went away before the files were here.
func TestAReplicaThatIsKeptAfterAllLetsTheFilesGo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := seeded(t)
		was := w.rec()
		w.set(func() { w.noCopies = true })
		w.project(func(cs *ext.ContainerSite) { cs.Enabled = false })
		w.sleep(replicaEvery)
		if w.rec().Exclude {
			t.Fatal("the files were not asked for")
		}
		w.set(func() { w.noCopies = false })
		w.project(func(cs *ext.ContainerSite) { cs.Enabled = true })
		w.sleep(2 * replicaEvery)
		w.is("wanted again", dbreplica.Replicating, "")
		if r := w.rec(); !r.Exclude || r.Data != was.Data {
			t.Errorf("the record is %+v", r)
		}
	})
}

func TestAManagerNeedsItsFunctions(t *testing.T) {
	w := newWorld(t)
	good := w.m.cfg
	for name, change := range map[string]func(*ReplicaConfig){
		"node": func(c *ReplicaConfig) { c.Node = "" }, "secret": func(c *ReplicaConfig) { c.Secret = nil },
		"dial": func(c *ReplicaConfig) { c.Dial = nil }, "queued": func(c *ReplicaConfig) { c.Queued = nil },
		"site gone": func(c *ReplicaConfig) { c.SiteGone = nil }, "known": func(c *ReplicaConfig) { c.Known = nil }, "handover": func(c *ReplicaConfig) { c.Handover = nil },
	} {
		c := good
		change(&c)
		if _, err := newReplicas(c, w, w.sites); err == nil {
			t.Errorf("%s: it is missing, and nothing said", name)
		}
	}
}
