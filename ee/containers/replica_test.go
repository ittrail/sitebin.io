//go:build ee

package containers

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/internal/ext"
)

// project changes what this node knows of siteA.
func (w *world) project(fn func(*ext.ContainerSite)) { w.sites.update(siteA, fn) }

// writerStops is what the writer records when it ends the project for a
// switchover, with checkpoints or, with "", as an owner does.
func (w *world) writerStops(checkpoint func(service string) string) {
	w.project(func(cs *ext.ContainerSite) {
		cs.Observed.Status = "stopped"
		for i, s := range cs.Observed.Services {
			cs.Observed.Services[i].Checkpoint = checkpoint(s.Name)
		}
	})
	w.set(func() {
		for _, p := range w.primaries {
			p.answer = dbreplica.ReasonStopped
		}
	})
	w.cut()
}

func none(string) string { return "" }

// cut ends every replication connection, as a primary that stops does.
func (w *world) cut() { w.set(w.cutLocked) }

func (w *world) cutLocked() {
	for _, h := range w.hosts {
		if h.line != nil {
			h.line.Close()
			h.line, h.receiveErr = nil, 2013
		}
	}
}

// gaveUp requires that the copy in use is the site's files.
func (w *world) gaveUp(what string, within time.Duration) {
	w.t.Helper()
	w.until(what, within, func() bool { r := w.rec(); return r.Use == dbreplica.UseFiles && r.Files })
	w.sleep(replicaEvery)
	if w.host("db") != nil || w.hasNetwork("db") {
		w.t.Errorf("%s: its container or its network is left", what)
	}
}

// madeAnew requires another copy, in order.
func (w *world) madeAnew(what string, was dbreplica.Record) {
	w.t.Helper()
	w.until(what, 3*time.Minute, func() bool {
		r := w.rec()
		return r.Data != was.Data && r.State == dbreplica.Replicating && r.Exclude
	})
}

// From the first round to a replica whose files are let go.
func TestADatabaseGetsAReplica(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		w.is("the replica", dbreplica.Replicating, "")
		r := w.rec()
		if r.Use != dbreplica.UseReplica || !r.Exclude || r.Files || r.Source != p.server || r.Epoch != 5 || r.Log != 2 {
			t.Errorf("the record is %+v", r)
		}
		w.commit(p, 3)
		w.sleep(replicaEvery)
		if !w.caughtUp("db", p) {
			t.Error("the replica does not get what is written")
		}
	})
}

// ---- the project ----

func TestTheOperatorsSwitchGivesAReplicaUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := seeded(t)
		if err := dbreplica.SetSwitchedOff(w.dir, siteA, true); err != nil {
			t.Fatal(err)
		}
		w.gaveUp("switched off", 2*replicaEvery)
		w.is("switched off", dbreplica.None, dbreplica.ReasonOff)
		if err := dbreplica.SetSwitchedOff(w.dir, siteA, false); err != nil {
			t.Fatal(err)
		}
		w.until("switched on", time.Minute, func() bool { return w.status("db").State == dbreplica.Replicating })
	})
}

func TestReplicaOffWithABrokenComposeFile(t *testing.T) {
	for name, breaks := range map[string]func(*ext.ContainerSite){
		"it does not parse":     func(cs *ext.ContainerSite) { cs.Compose = []byte("services: [") },
		"it cannot be read":     func(cs *ext.ContainerSite) { cs.ComposeErr = "it is too large" },
		"its project is broken": func(cs *ext.ContainerSite) { cs.Observed.Status, cs.Compose = "error", nil },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, _ := seeded(t)
				w.project(breaks)
				w.sleep(replicaEvery)
				if err := dbreplica.SetSwitchedOff(w.dir, siteA, true); err != nil {
					t.Fatal(err)
				}
				w.gaveUp(name, 2*replicaEvery)
			})
		})
	}
	synctest.Test(t, func(t *testing.T) { // the site cannot be read at all
		w, _ := seeded(t)
		w.sites.mu.Lock()
		w.sites.getErr = errors.New("input/output error")
		w.sites.mu.Unlock()
		if err := dbreplica.SetSwitchedOff(w.dir, siteA, true); err != nil {
			t.Fatal(err)
		}
		w.sleep(2 * replicaEvery)
		if r := w.rec(); r.Exclude {
			t.Errorf("the files were not asked for: %+v", r)
		}
	})
}

func TestAProjectSwitchedOffGivesUpAtOnce(t *testing.T) {
	for name, ends := range map[string]func(*ext.ContainerSite){
		"by its owner":           func(cs *ext.ContainerSite) { cs.Enabled = false },
		"locked":                 func(cs *ext.ContainerSite) { cs.Locked = true },
		"expired":                func(cs *ext.ContainerSite) { cs.Expired = true },
		"no container site":      func(cs *ext.ContainerSite) { cs.Container = false },
		"with a broken compose":  func(cs *ext.ContainerSite) { cs.Enabled, cs.Compose = false, []byte("{") },
		"stopped for a new node": func(cs *ext.ContainerSite) { cs.Enabled = false; cs.Observed.Services[0].Checkpoint = "unproven" },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, _ := seeded(t)
				w.set(func() { w.noCopies = true })
				w.project(ends)
				w.sleep(replicaEvery)
				w.is("while it gives up", dbreplica.Waiting, dbreplica.ReasonStopped)
				if r := w.rec(); r.Exclude || r.Use != dbreplica.UseReplica {
					t.Fatalf("after a round: %+v", r)
				}
				w.set(func() { w.noCopies = false })
				w.copyLater(siteA)
				w.until(name, time.Minute, func() bool { return w.rec().Use == dbreplica.UseFiles })
			})
		})
	}
}

func TestAProjectInErrorGivesUpAfterTenMinutes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := seeded(t)
		was := w.rec()
		w.project(func(cs *ext.ContainerSite) { cs.Observed.Status = "error" })
		w.sleep(replicaPatience - time.Minute)
		w.is("before", dbreplica.Waiting, dbreplica.ReasonStopped)
		w.inUse("before ten minutes", was)
		if !w.rec().Exclude {
			t.Error("the files were asked for before ten minutes")
		}
		// It ran again meanwhile: the time begins anew.
		w.project(func(cs *ext.ContainerSite) { cs.Observed.Status = "running" })
		w.sleep(replicaEvery)
		w.project(func(cs *ext.ContainerSite) { cs.Observed.Status = "error" })
		w.sleep(replicaPatience - time.Minute)
		w.inUse("before ten more minutes", was)
		w.gaveUp("after ten minutes", 2*time.Minute)
	})
}

// Whatever the writer recorded when it stopped the project for a switchover,
// nothing is given up for it, however long it takes.
func TestAProjectStoppedForASwitchoverKeepsItsReplica(t *testing.T) {
	for _, word := range []string{Unproven, Checkpoint(uuidOne + ":1-3")} {
		synctest.Test(t, func(t *testing.T) {
			w, _ := seeded(t)
			was := w.rec()
			w.writerStops(func(string) string { return word })
			w.sleep(6 * replicaPatience)
			w.is(word, dbreplica.Waiting, dbreplica.ReasonStopped)
			w.inUse(word, was)
			if !w.rec().Exclude {
				t.Errorf("%s: the files were asked for", word)
			}
		})
	}
}

func TestABrokenComposeFileGivesUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		was := w.rec()
		w.project(func(cs *ext.ContainerSite) { cs.Compose = []byte("services: [") })
		w.commit(p, 1)
		w.sleep(3 * replicaPatience)
		w.is("while the project runs", dbreplica.Replicating, "")
		w.inUse("while the project runs", was)
		w.project(func(cs *ext.ContainerSite) { cs.Observed.Status = "stopped" })
		w.sleep(replicaPatience - time.Minute)
		w.inUse("before ten minutes", was)
		w.gaveUp("after ten minutes", 2*time.Minute)
	})
	synctest.Test(t, func(t *testing.T) { // at a switchover
		w, _ := seeded(t)
		w.project(func(cs *ext.ContainerSite) { cs.Compose = []byte("services: [") })
		w.writerStops(none)
		w.set(func() { w.handover = true })
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		if err := w.m.CheckCheckpoints(ctx); err != nil {
			t.Fatal(err)
		}
		if r := w.rec(); r.Use != dbreplica.UseFiles || !r.Files {
			t.Errorf("the record is %+v", r)
		}
	})
}

// What cannot be read decides nothing.
func TestAReadErrorRemovesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := seeded(t)
		was := w.rec()
		w.hush()
		_, _, before := w.copies.counts()
		w.sites.mu.Lock()
		w.sites.getErr, w.sites.listErr = errors.New("input/output error"), errors.New("input/output error")
		w.sites.mu.Unlock()
		w.sleep(3 * replicaPatience)
		w.inUse("a site that cannot be read", was)
		if _, _, gave := w.copies.counts(); gave != before || w.asks() != 0 || w.host("db") == nil {
			t.Error("something was done about it")
		}
	})
}

func TestAServiceThatIsGoneGivesItsReplicaUp(t *testing.T) {
	const moved = `services:
  db:
    image: mysql-8.4
    environment:
      MYSQL_ROOT_PASSWORD: rootpassword
    volumes:
      - elsewhere:/var/lib/mysql
`
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		w.set(func() { p.account = dbreplica.Password([]byte(worldSecret), siteA, "elsewhere") }) // since it started there
		w.project(func(cs *ext.ContainerSite) {
			cs.Compose = []byte(moved)
			cs.Observed.Services[0].Volumes = []string{"db:/var/lib/mysql", "elsewhere:/var/lib/mysql"}
			cs.Observed.AppliedAt = time.Now()
		})
		w.until("the old folder", 2*time.Minute, func() bool { _, ok := w.recOf(siteA, "db"); return !ok })
		w.until("the new folder", 2*time.Minute, func() bool {
			r, _ := w.recOf(siteA, "elsewhere")
			return r.State == dbreplica.Replicating && r.Exclude
		})
	})
}

func TestARenamedServiceKeepsItsReplica(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		was := w.rec()
		w.set(func() { w.primaries[siteA+"/data"] = p; delete(w.primaries, siteA+"/db") })
		w.project(func(cs *ext.ContainerSite) {
			cs.Compose = []byte(strings.Replace(oneDatabase, "  db:\n", "  data:\n", 1))
			cs.Observed.Services[0].Name = "data"
		})
		w.commit(p, 2)
		w.sleep(2*replicaEvery + time.Second)
		if s := w.status("data"); s.State != dbreplica.Replicating || w.status("db").State != "" {
			t.Errorf("the status is %+v", s)
		}
		w.inUse("a renamed service", was)
		if !w.caughtUp("data", p) || w.host("db") != nil || w.hasNetwork("db") {
			t.Error("its container was not made again under the new name")
		}
	})
}

// ---- the writer's answers ----

// Each of them says that the primary runs, or ran, without a history that the
// replica could go on with. What its transactions look like does not count.
func TestAWriterWithoutAHistoryEndsAReplica(t *testing.T) {
	for _, reason := range []dbreplica.Reason{
		dbreplica.ReasonRestartNeeded, dbreplica.ReasonSettingsRefused, dbreplica.ReasonNotInnoDB, dbreplica.ReasonOwnReplication,
		dbreplica.ReasonWriterOff, dbreplica.ReasonWriterTooOld, dbreplica.ReasonNoBinaryLog, dbreplica.ReasonSettingsOverridden,
		dbreplica.ReasonFilteredLog,
	} {
		t.Run(string(reason), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, p := seeded(t)
				was := w.rec()
				w.set(func() { w.noCopies, p.answer = true, reason })
				w.cut()
				w.sleep(replicaEvery)
				w.is("the replica", dbreplica.Broken, dbreplica.ReasonDiverged)
				w.inUse("until the files are here", was)
				// The primary is as it was again. The replica stays broken.
				w.set(func() { w.noCopies, p.answer = false, "" })
				w.madeAnew("another one", was)
			})
			synctest.Test(t, func(t *testing.T) {
				w, p := seeded(t)
				w.set(func() { p.answer = reason })
				w.cut()
				w.gaveUp("an answer that stays", 2*replicaEvery)
				w.is("an answer that stays", dbreplica.None, reason)
			})
		})
	}
}

func TestAReasonAgainstAnyReplicaGivesUp(t *testing.T) {
	for _, reason := range []dbreplica.Reason{dbreplica.ReasonTLSOff, dbreplica.ReasonOwnDatadir, dbreplica.ReasonNewerVersion} {
		t.Run(string(reason), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, p := seeded(t)
				w.set(func() { p.answer = reason })
				w.cut()
				w.gaveUp("the writer's reason", 2*replicaEvery)
				w.is("the writer's reason", dbreplica.None, reason)
			})
		})
	}
	synctest.Test(t, func(t *testing.T) { // in the compose file
		w, _ := seeded(t)
		w.project(func(cs *ext.ContainerSite) {
			cs.Compose = []byte(oneDatabase + "    command: [\"--binlog-ignore-db=appdb\"]\n")
		})
		w.gaveUp("a filter", 2*replicaEvery)
		w.is("a filter", dbreplica.None, dbreplica.ReasonFilteredLog)
	})
	synctest.Test(t, func(t *testing.T) { // on the replica itself
		w, _ := seeded(t)
		w.set(func() { w.filtered = true })
		w.until("the files", time.Minute, func() bool { return !w.rec().Exclude })
	})
}

func TestNoConnectionGivesNothingUp(t *testing.T) {
	for _, reason := range []dbreplica.Reason{dbreplica.ReasonNoConnection, dbreplica.ReasonStopped, dbreplica.ReasonEngine} {
		t.Run(string(reason), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, p := seeded(t)
				was := w.rec()
				w.set(func() { p.answer = reason })
				w.cut()
				w.sleep(3 * replicaPatience)
				w.is("without a way", dbreplica.Waiting, reason)
				w.inUse("without a way", was)
				if !w.rec().Exclude {
					t.Error("the files were asked for")
				}
				w.set(func() { p.answer = "" })
				w.until("the way back", 2*replicaEvery, func() bool { return w.status("db").State == dbreplica.Replicating })
			})
		})
	}
}

// Only a start of the primary makes the account again, and only its owner
// mends its init_connect.
func TestAnAccountThatCannotSignInGivesUpAfterTenMinutes(t *testing.T) {
	for code, reason := range map[int]dbreplica.Reason{1045: dbreplica.ReasonNoAccount, 1184: dbreplica.ReasonInitConnect} {
		t.Run(string(reason), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, p := seeded(t)
				was := w.rec()
				w.set(func() { p.login = code })
				w.sleep(replicaPatience - time.Minute)
				w.is("refused", dbreplica.Waiting, reason)
				w.inUse("before ten minutes", was)
				w.set(func() { p.login = 0 })
				w.sleep(2 * replicaEvery)
				w.is("let in again", dbreplica.Replicating, "")
				w.set(func() { p.login = code })
				w.sleep(replicaPatience - time.Minute)
				w.inUse("before ten more minutes", was)
				w.until("after ten minutes", 3*time.Minute, func() bool { return w.rec().Use == dbreplica.UseFiles })
			})
		})
	}
}

// ---- its container ----

func (w *world) ends(memory bool) {
	w.t.Helper()
	w.set(func() { w.endLocked(w.live("db"), 137, memory) })
}

func TestAStoppedReplicaIsStartedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		was := w.rec()
		w.commit(p, 1)
		w.ends(false)
		w.sleep(replicaSoon) // its connection ended, so no round is waited for
		if h := w.host("db"); !h.state.Running {
			t.Error("it was not started")
		}
		w.until("it replicates", replicaEvery, func() bool {
			return w.status("db").State == dbreplica.Replicating && w.caughtUp("db", p)
		})
		w.inUse("the replica", was)
	})
}

// An end counts once, however long it takes to start it again.
func TestAReplicaThatCannotBeStartedIsNotMadeAnew(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := seeded(t)
		was := w.rec()
		w.set(func() { w.noStart = true })
		w.ends(false)
		w.sleep(10 * replicaEvery)
		w.is("without a start", dbreplica.Waiting, dbreplica.ReasonEngine)
		w.set(func() { w.noStart = false })
		w.sleep(2 * replicaEvery)
		w.is("started", dbreplica.Replicating, "")
		w.inUse("the replica", was)
	})
}

// Its server knows the account from its last start, or not at all: the secret
// changed since, or somebody dropped it on the primary.
func TestAReplicaThatRefusesItsOwnAccountIsStartedAgain(t *testing.T) {
	drop := func(w *world) { w.set(func() { w.live("db").disk.account = "" }) }
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		was, before := w.rec(), w.host("db")
		w.hush()
		drop(w)
		w.commit(p, 3)
		w.until("it replicates", 2*replicaEvery, func() bool {
			return w.host("db").starts > before.starts && w.status("db").State == dbreplica.Replicating && w.caughtUp("db", p)
		})
		h := w.host("db")
		if h.id != before.id || h.starts != before.starts+1 {
			t.Errorf("its container is %s, started %d times, and was %s, started %d times", h.id, h.starts, before.id, before.starts)
		}
		if went := w.states(); !slices.Contains(went, "waiting no-account") {
			t.Errorf("it went through %q", went)
		}
		w.inUse("the replica", was)

		// Whatever drops it does so every minute.
		for range 60 {
			drop(w)
			w.sleep(time.Minute)
		}
		if n := w.host("db").starts - h.starts; n < 5 || n > 7 {
			t.Errorf("started again %d times in an hour", n)
		}
		w.inUse("after an hour", was) // no start of these was a crash
	})
	synctest.Test(t, func(t *testing.T) { // a start does not help
		w, _ := seeded(t)
		was := w.rec()
		w.set(func() { w.noInit = true })
		drop(w)
		w.sleep(replicaPatience - replicaEvery)
		w.is("refused", dbreplica.Waiting, dbreplica.ReasonNoAccount)
		w.inUse("refused", was)
		w.madeAnew("refused again", was)
	})
	synctest.Test(t, func(t *testing.T) { // but nothing is made anew without the project
		w, _ := seeded(t)
		was := w.rec()
		w.writerStops(w.proof)
		w.set(func() { w.noInit = true })
		drop(w)
		w.sleep(3 * replicaPatience)
		w.is("the project does not run", dbreplica.Waiting, dbreplica.ReasonStopped)
		w.set(func() { w.noInit = false })
		if took, err := w.check(replicaPatience + time.Minute); err != nil {
			t.Errorf("after %v: %v", took, err)
		}
		w.inUse("the project does not run", was)
	})
}

// A start throws away what was received and not applied yet, to get it again. A
// primary that cannot be reached may be gone for good.
func TestAReplicaIsNotStartedAgainWithoutItsPrimary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		was, before := w.rec(), w.host("db")
		w.set(func() { p.answer = dbreplica.ReasonNoConnection })
		w.cut()
		w.set(func() { w.live("db").disk.account = "" })
		w.sleep(3 * replicaPatience)
		w.is("no primary", dbreplica.Waiting, dbreplica.ReasonNoAccount)
		if h := w.host("db"); h.starts != before.starts {
			t.Errorf("it was started again %d times", h.starts-before.starts)
		}
		w.set(func() { p.answer = "" })
		w.sleep(2 * replicaEvery)
		w.is("with its primary", dbreplica.Replicating, "")
		w.inUse("with its primary", was)
	})
}

// A node that becomes the writer may have to sign in to the replica's server with
// the password it still has. So a new secret of the instance leaves that on the
// disk until the server has the new one.
func TestAReplacedPasswordStaysUntilTheServerHasTheNewOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const newSecret = "another secret"
		w, p := seeded(t)
		old, today := dbreplica.Password([]byte(worldSecret), siteA, "db"), dbreplica.Password([]byte(newSecret), siteA, "db")
		earlier := func(when string, want ...string) {
			t.Helper()
			got, err := dbreplica.EarlierPasswords(w.dir, siteA, "db", today)
			if err != nil || !slices.Equal(got, want) {
				t.Errorf("%s: %d passwords, %v; want %d", when, len(got), err, len(want))
			}
		}
		w.stop()
		w.secret = newSecret
		w.set(func() { p.answer = dbreplica.ReasonNoConnection })
		w.manager()
		said := logged(func() {
			w.start()
			w.cut()
			w.sleep(3 * replicaPatience)
			w.is("no primary", dbreplica.Waiting, dbreplica.ReasonNoAccount)
			if err := w.m.writeAccount(siteA, "db"); err != nil {
				t.Fatal(err)
			}
			earlier("while the server has the old one", old)
			w.set(func() { p.answer, p.account = "", today })
			w.sleep(5 * time.Minute)
		})
		w.is("with its primary", dbreplica.Replicating, "")
		earlier("once it has the new one")
		if strings.Contains(said, old) || strings.Contains(said, today) {
			t.Error("a password is in the log")
		}
	})
}

// The thread that receives may end with an error that no new copy takes away.
func TestAReceivingThreadThatEndsIsStartedNowAndThen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		was := w.rec()
		w.set(func() { w.receiveEnds = 1593 })
		w.hush()
		said := logged(func() {
			w.cut()
			w.commit(p, 1)
			w.sleep(time.Hour)
		})
		w.is("it ends each time", dbreplica.Waiting, dbreplica.ReasonNoConnection)
		if n := w.said("START REPLICA"); n < 50 || n > 150 {
			t.Errorf("started %d times in an hour", n)
		}
		if n := strings.Count(said, "1593"); n < 1 || n > 2 {
			t.Errorf("the error is logged %d times in an hour", n)
		}
		w.set(func() { w.receiveEnds = 0 })
		w.sleep(2 * replicaEvery)
		w.is("it goes on", dbreplica.Replicating, "")
		w.inUse("it goes on", was)
	})
}

// The disk of this node is full, so the replica's own server does not answer.
func TestAReplicaThatHangsIsWaitedFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		was, before := w.rec(), w.host("db")
		w.set(func() { w.live("db").full = true })
		w.commit(p, 1)
		w.sleep(5 * time.Hour)
		w.is("a full disk", dbreplica.Waiting, dbreplica.ReasonEngine)
		w.inUse("a full disk", was)
		if h := w.host("db"); h.most > 1 {
			t.Errorf("%d of its connections wait", h.most)
		}
		w.set(func() { h := w.live("db"); h.full, h.waiting = false, 0 })
		w.sleep(2 * replicaEvery)
		w.is("with room", dbreplica.Replicating, "")
		w.inUse("with room", was)
		if h := w.host("db"); h.id != before.id || h.starts != before.starts {
			t.Error("its container was touched")
		}
		if made, wanted, gave := w.copies.counts(); made != 1 || wanted != 1 || gave != 0 {
			t.Errorf("%d copies made, %d wanted, given up %d times", made, wanted, gave)
		}
	})
}

// A new secret of the instance changes the password everywhere: at a replica
// with its next start, at the primary with its own, and in the channel, which
// keeps what it was told.
func TestANewSecretReachesTheReplicaAndItsChannel(t *testing.T) {
	const newSecret = "another secret"
	for name, wait := range map[string]time.Duration{
		"the primary started again before": 0,
		"the primary does so later":        5 * time.Minute,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, p := seeded(t)
				was, before := w.rec(), w.host("db")
				primaryStarts := func() {
					w.set(func() { p.account = dbreplica.Password([]byte(newSecret), siteA, "db") })
					w.cut()
				}
				w.stop()
				w.secret = newSecret
				w.manager()
				w.commit(p, 3)
				if wait == 0 {
					primaryStarts()
				}
				w.start()
				if wait > 0 {
					w.sleep(wait)
					w.is("the primary has the old one", dbreplica.Waiting, dbreplica.ReasonNoAccount)
					primaryStarts()
				}
				w.hush()
				w.commit(p, 1)
				w.until("it replicates", 2*time.Minute, func() bool {
					return w.status("db").State == dbreplica.Replicating && w.caughtUp("db", p)
				})
				w.sleep(time.Hour)
				w.is("an hour later", dbreplica.Replicating, "")
				if h := w.host("db"); h.id != before.id || h.starts != before.starts+1 {
					t.Errorf("its container is %s, started %d times, and was %s, started %d times", h.id, h.starts, before.id, before.starts)
				}
				if n := w.said("SOURCE_PASSWORD"); n != 1 {
					t.Errorf("the channel was told %d times", n)
				}
				w.inUse("the replica", was)
			})
		})
	}
}

// The channel may be refused without a reason that a new password takes away.
func TestAChannelThatIsRefusedIsToldOnceInAWhile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		was := w.rec()
		w.hush()
		w.set(func() { w.refuseChannel = true })
		w.cut()
		w.sleep(time.Hour)
		w.is("refused", dbreplica.Waiting, dbreplica.ReasonNoAccount)
		if n := w.said("SOURCE_PASSWORD"); n < 5 || n > 7 {
			t.Errorf("told %d times in an hour", n)
		}
		w.set(func() { w.refuseChannel = false })
		w.commit(p, 1)
		w.sleep(2 * replicaEvery)
		w.is("let in", dbreplica.Replicating, "")
		w.inUse("the replica", was)
	})
}

func TestARestartedContainerReplicatesAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		w.set(func() { w.endLocked(w.live("db"), 0, false) })
		if err := w.ContainerStart(t.Context(), replicaName(siteA, "db", replicaNode)); err != nil { // by somebody else
			t.Fatal(err)
		}
		w.commit(p, 2)
		w.until("its threads run", replicaEvery, func() bool { return w.caughtUp("db", p) })
		if made, _, _ := w.copies.counts(); made != 1 {
			t.Error("it was made anew")
		}
	})
}

func TestALostChannelIsConfiguredAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		w.set(func() { w.endLocked(w.live("db"), 0, false); w.live("db").disk.channel = false })
		w.commit(p, 2)
		w.until("it replicates", time.Minute, func() bool { return w.host("db").disk.channel && w.caughtUp("db", p) })
		if made, _, _ := w.copies.counts(); made != 1 {
			t.Error("it was made anew")
		}
	})
}

// An answer that was cut, or none, is no server without a channel.
func TestAnAnswerThatIsMissingChangesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := seeded(t)
		was := w.rec()
		w.hush()
		w.set(func() {
			w.statement = func(remote bool, statement string) int {
				if !remote && statement == replicaQuestion {
					return 2002
				}
				return 0
			}
		})
		w.sleep(2 * replicaPatience)
		w.is("a server that does not answer", dbreplica.Waiting, dbreplica.ReasonNoConnection)
		if w.said("CHANGE REPLICATION") != 0 || w.said("START") != 0 {
			t.Error("it was configured")
		}
		w.set(func() { w.statement, w.engineErr = nil, errors.New("the Engine is gone") })
		w.sleep(2 * replicaEvery)
		w.is("an Engine that does not answer", dbreplica.Waiting, dbreplica.ReasonEngine)
		w.inUse("neither", was)
		w.set(func() { w.engineErr = nil })
		w.until("both do", 2*replicaEvery, func() bool { return w.status("db").State == dbreplica.Replicating })
	})
}

func TestAReplicaKilledForMemoryIsGivenUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		was := w.rec()
		w.commit(p, 1)
		n := w.last(p)
		w.set(func() { w.noCopies, p.bad[n] = true, badChange{memory: true} })
		w.until("the kill", time.Minute, func() bool { return w.rec().LimitMB != 0 })
		w.sleep(2 * replicaEvery)
		w.is("a killed replica", dbreplica.Waiting, dbreplica.ReasonMemoryLimit)
		w.inUse("until the files are here", was)
		if r := w.rec(); r.LimitMB != 512 || r.Exclude || w.status("db").LimitMB != 512 {
			t.Errorf("the record is %+v", r)
		}
		h := w.host("db")
		if !h.state.Running || h.line == nil || h.apply {
			t.Errorf("only the receiving thread should run: %+v", h)
		}
		w.set(func() { w.noCopies = false })
		w.copyLater(siteA)
		w.gaveUp("its files are here", time.Minute)
		w.is("at the same limit", dbreplica.None, dbreplica.ReasonMemoryLimit)
		w.sleep(replicaPatience)
		if made, _, _ := w.copies.counts(); made != 1 {
			t.Error("it was made anew at the same limit")
		}
		w.set(func() { delete(p.bad, n) })
		w.project(func(cs *ext.ContainerSite) { cs.Limits = map[string]ext.ContainerLimits{"db": {MemoryMB: 1024}} })
		w.madeAnew("at a higher limit", was)
		if r := w.rec(); r.LimitMB != 0 {
			t.Errorf("the old limit is still recorded: %+v", r)
		}
	})
	synctest.Test(t, func(t *testing.T) { // the operator switches it off and on
		w, p := seeded(t)
		was := w.rec()
		w.commit(p, 1)
		n := w.last(p)
		w.set(func() { p.bad[n] = badChange{memory: true} })
		w.gaveUp("the kill", 2*time.Minute)
		w.set(func() { delete(p.bad, n) })
		for _, off := range []bool{true, false} {
			if err := dbreplica.SetSwitchedOff(w.dir, siteA, off); err != nil {
				t.Fatal(err)
			}
			w.sleep(replicaEvery)
		}
		w.madeAnew("switched on again", was)
	})
}

func TestAKillIsSavedBeforeTheNextStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := seeded(t)
		// Sitebin ends right after the record is saved: the container was not started.
		started := w.host("db").state.StartedAt
		save := w.m.record
		w.m.record = func(dir, site string, r dbreplica.Record) (bool, error) {
			replaced, err := save(dir, site, r)
			if r.LimitMB != 0 {
				if h := w.host("db"); h.state.Running || !h.state.StartedAt.Equal(started) {
					t.Error("it was started before the kill was saved")
				}
				w.set(func() { w.noStart = true })
				w.m.end()
			}
			return replaced, err
		}
		w.set(func() { w.noCopies = true })
		w.ends(true)
		w.sleep(replicaEvery)
		w.stop()
		if r := w.rec(); r.LimitMB != 512 {
			t.Fatalf("the record is %+v", r)
		}
		if w.host("db").state.Running {
			t.Fatal("it was started")
		}
		w.set(func() { w.noStart = false })
		w.manager()
		w.start()
		w.sleep(2 * replicaEvery)
		w.is("the next Sitebin", dbreplica.Waiting, dbreplica.ReasonMemoryLimit)
		if h := w.host("db"); !h.state.Running || h.apply {
			t.Error("it should run, and only receive")
		}
	})
	synctest.Test(t, func(t *testing.T) { // it cannot be saved
		w, _ := seeded(t)
		w.set(func() { w.saveErr = errors.New("no space left") })
		w.ends(true)
		w.sleep(replicaEvery)
		if h := w.host("db"); h.state.Running {
			t.Error("it was started, and nobody knows that it was killed")
		}
	})
}

// A transaction that ends the server is met again after each start. The set
// moves a little each time, because small ones get through before it.
func TestThreeCrashesEndInANewClone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		was := w.rec()
		crashes := func(n int) {
			w.commit(p, 100)
			last := w.last(p)
			w.set(func() {
				for i := range uint64(n) {
					p.bad[last-50+10*i] = badChange{ends: true, once: true}
				}
			})
			w.sleep(2 * replicaEvery)
		}
		for range 2 {
			crashes(2)
			w.is("after two crashes", dbreplica.Replicating, "")
			w.inUse("after two crashes", was)
		}
		if n := w.host("db").starts; n != 5 {
			t.Errorf("it was started %d times", n)
		}
		w.hush()
		crashes(3)
		w.madeAnew("after three", was)
		if !slices.Contains(w.states(), "broken applier-error") {
			t.Errorf("the states were %q", w.states())
		}
	})
	synctest.Test(t, func(t *testing.T) { // it was up to date after each
		w, _ := seeded(t)
		was := w.rec()
		for range 5 {
			w.ends(false)
			w.sleep(2 * replicaEvery)
		}
		w.inUse("a replica that catches up each time", was)
		w.is("it", dbreplica.Replicating, "")
	})
}

// A changed body is another container on the same data, and what Sitebin ended
// itself is no failure.
func TestAChangedBodyIsAnotherContainer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := seeded(t)
		was := w.rec()
		for i := range 4 {
			old := w.host("db")
			w.project(func(cs *ext.ContainerSite) {
				cs.Limits = map[string]ext.ContainerLimits{"db": {MemoryMB: 600 + 100*i}}
			})
			w.sleep(2*replicaEvery + time.Second)
			if h := w.host("db"); h == nil || h.id == old.id || h.disk.name != old.disk.name {
				t.Fatal("it was not made again on its data")
			}
			w.is("the new container", dbreplica.Replicating, "")
		}
		w.inUse("the same data", was)
	})
}

func TestAContainerThatIsGoneIsMadeAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := seeded(t)
		was := w.rec()
		remove := func() {
			w.mu.Lock()
			id, _ := w.find(replicaName(siteA, "db", replicaNode))
			w.mu.Unlock()
			if err := w.ContainerRemove(t.Context(), id); err != nil {
				t.Fatal(err)
			}
		}
		remove()
		w.sleep(2 * replicaEvery)
		w.is("a container that was removed", dbreplica.Replicating, "")
		w.inUse("a container that was removed", was)
		// Also while the project is stopped: a switchover compares its history.
		w.writerStops(func(string) string { return Unproven })
		remove()
		w.sleep(2 * replicaEvery)
		if h := w.host("db"); h == nil || !h.state.Running {
			t.Error("it is not there while the project is stopped")
		}
	})
}

func TestARestartKeepsTheContainers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		h, was := w.host("db"), w.rec()
		started := h.state.StartedAt
		w.stop()
		if !w.host("db").state.Running {
			t.Fatal("it was stopped with Sitebin")
		}
		w.commit(p, 5)
		w.manager()
		w.start()
		w.until("the replica", time.Minute, func() bool { return w.caughtUp("db", p) })
		if now := w.host("db"); !now.state.StartedAt.Equal(started) || now.id != h.id {
			t.Error("it was started again")
		}
		w.inUse("the replica", was)
		// The host starts again: nothing runs, and that is no failure.
		w.stop()
		w.off()
		w.manager()
		w.start()
		w.sleep(replicaEvery + time.Second)
		w.is("after the host's start", dbreplica.Replicating, "")
		w.inUse("after the host's start", was)
	})
}

func TestLostDataIsMadeAnew(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := seeded(t)
		was := w.rec()
		w.stop()
		if err := dbreplicaRemoveData(w.dir, was.Data); err != nil {
			t.Fatal(err)
		}
		w.manager()
		w.copies.made = 1
		w.start()
		w.madeAnew("a replica without its data", was)
	})
}

// ---- its threads ----

func TestAnApplierErrorIsTriedOnceWithOneThread(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		was := w.rec()
		w.hush()
		w.commit(p, 1)
		n := w.last(p)
		w.set(func() { p.bad[n] = badChange{code: 1062} })
		w.until("one thread", time.Minute, func() bool { return w.host("db").workers == 1 })
		w.until("it goes on", time.Minute, func() bool { return w.caughtUp("db", p) })
		w.sleep(2 * replicaEvery)
		if h := w.host("db"); h.workers != replicaWorkers || !h.apply {
			t.Errorf("it applies with %d threads", h.workers)
		}
		w.is("the replica", dbreplica.Replicating, "")
		w.inUse("the replica", was)
		if w.said("workers=1") != 1 {
			t.Errorf("one thread was tried %d times", w.said("workers=1"))
		}
	})
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		was := w.rec()
		w.hush()
		w.commit(p, 1)
		n := w.last(p)
		w.set(func() { p.bad[n] = badChange{code: 1062, alone: true} })
		w.madeAnew("one that fails with one thread, too", was)
		once, twice := slices.Index(w.states(), "waiting applier-error"), slices.Index(w.states(), "broken applier-error")
		if once < 0 || twice < once || w.said("workers=1") != 1 {
			t.Errorf("the states were %q, one thread was tried %d times", w.states(), w.said("workers=1"))
		}
	})
}

func TestALogThatIsGoneEndsAReplica(t *testing.T) {
	for _, code := range purged {
		synctest.Test(t, func(t *testing.T) {
			w, _ := seeded(t)
			was := w.rec()
			w.copies.set(func() { w.copies.later = true })
			w.cut()
			synctest.Wait()
			w.set(func() { h := w.live("db"); h.receive, h.receiveErr = false, code })
			w.sleep(replicaEvery)
			w.inUse("until there is another", was)
			if s := w.status("db"); s.State != dbreplica.Broken || !slices.Contains(w.states(), "broken log-purged") {
				t.Fatalf("the status is %+v, and was %q", s, w.states())
			}
			w.copies.set(func() { w.copies.later = false })
			w.madeAnew("another copy", was)
		})
	}
}
