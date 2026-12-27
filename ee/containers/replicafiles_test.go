//go:build ee

package containers

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/internal/ext"
)

// Databases whose copy in use is the site's files.

const oneComposeFile = "cluster/node/replicas/" + siteA + "/db/state.json"

// blocks reports whether a status says that this node could not start the
// database: neither copy is whole.
func blocks(s dbreplica.Status) bool {
	return s.State == dbreplica.Waiting && s.Reason == dbreplica.ReasonNoCopy
}

// only is a world with one site, which runs for a while.
func only(t *testing.T, compose string, before func(w *world, p *fakePrimary)) (*world, *fakePrimary) {
	t.Helper()
	w := newWorld(t)
	p := w.site(siteA, compose)
	if before != nil {
		before(w, p)
	}
	w.start()
	w.sleep(2*replicaEvery + time.Second)
	return w, p
}

func TestADatabaseThatCanHaveNoReplica(t *testing.T) {
	with := func(more string) string { return oneDatabase + more }
	command := func(args string) string { return with("    command: [" + args + "]\n") }
	for name, tc := range map[string]struct {
		compose string
		before  func(*world, *fakePrimary)
		reason  dbreplica.Reason
	}{
		"PostgreSQL": {compose: `services:
  db:
    image: alpine-postgres-18
    environment:
      POSTGRES_PASSWORD: postgrespassword
    volumes:
      - db:/var/lib/postgresql
`, reason: dbreplica.ReasonPostgres},
		"a wrapper":              {compose: command(`"sh", "-c", "exec mysqld"`), reason: dbreplica.ReasonWrapper},
		"its own init file":      {compose: command(`"--init-file=/var/lib/mysql/x.sql"`), reason: dbreplica.ReasonOwnInitFile},
		"its own data folder":    {compose: command(`"--datadir=/var/lib/mysql/data"`), reason: dbreplica.ReasonOwnDatadir},
		"a filtered log":         {compose: command(`"--binlog-do-db=appdb"`), reason: dbreplica.ReasonFilteredLog},
		"its own replication":    {compose: command(`"--server-id=7"`), reason: dbreplica.ReasonOwnReplication},
		"writes somewhere else":  {compose: command(`"--log-error=/var/lib/mysql/logs/error.log"`), reason: dbreplica.ReasonWritesElsewhere},
		"another service has it": {compose: with("  other:\n    image: alpine-node-22\n    command: [\"node\", \"x.js\"]\n    volumes:\n      - db:/data\n"), reason: dbreplica.ReasonSharedVolume},
		"the writer says so": {compose: oneDatabase, reason: dbreplica.ReasonNotInnoDB,
			before: func(_ *world, p *fakePrimary) { p.answer = dbreplica.ReasonNotInnoDB }},
		"it gets the settings later": {compose: oneDatabase, reason: dbreplica.ReasonRestartNeeded,
			before: func(_ *world, p *fakePrimary) { p.answer = dbreplica.ReasonRestartNeeded }},
		"the operator says so": {compose: oneDatabase, reason: dbreplica.ReasonOff,
			before: func(w *world, _ *fakePrimary) {
				if err := dbreplica.SetSwitchedOff(w.dir, siteA, true); err != nil {
					w.t.Fatal(err)
				}
			}},
		"the node keeps none": {compose: oneDatabase, reason: dbreplica.ReasonOff,
			before: func(w *world, _ *fakePrimary) { w.m.cfg.Off = true }},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, _ := only(t, tc.compose, tc.before)
				w.is(name, dbreplica.None, tc.reason)
				if r := w.rec(); r.Use != dbreplica.UseFiles || !r.Files || r.Exclude {
					t.Errorf("the record is %+v", r)
				}
				if made, _, _ := w.copies.counts(); made != 0 {
					t.Error("it got a replica")
				}
			})
		})
	}
}

func TestADatabaseWithoutAFolderHasNoRecordAndBlocksNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := only(t, "services:\n  db:\n    image: mysql-8.4\n    environment:\n      MYSQL_ROOT_PASSWORD: rootpassword\n", nil)
		w.is("it", dbreplica.None, dbreplica.ReasonNoVolume)
		since := w.status("db").Since
		w.sleep(replicaEvery)
		if again := w.status("db").Since; since.IsZero() || !again.Equal(since) {
			t.Errorf("it is so since %v, then since %v", since, again)
		}
		if all, err := dbreplica.List(w.dir); err != nil || len(all) != 0 {
			t.Errorf("it has a record: %+v %v", all, err)
		}
		w.set(func() { w.handover = true })
		if err := w.m.CheckCheckpoints(t.Context()); err != nil {
			t.Error(err)
		}
	})
}

func TestAServiceThatNeverRanHasNoRecord(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := only(t, oneDatabase, func(w *world, _ *fakePrimary) {
			w.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Observed = ext.ContainerState{Status: "starting"} })
		})
		if _, ok := w.recOf(siteA, "db"); ok || w.status("db").State != "" {
			t.Errorf("a database that never ran has a record, or the status %+v", w.status("db"))
		}
		w.sites.update(siteA, func(cs *ext.ContainerSite) {
			cs.Observed = ext.ContainerState{Status: "running", AppliedAt: time.Now(),
				Services: []ext.ContainerService{{Name: "db", Image: "mysql-8.4", Volumes: []string{"db:/var/lib/mysql"}}}}
		})
		w.until("it runs", time.Minute, func() bool { return w.rec().Use == dbreplica.UseReplica })
	})
}

// A node that has neither copy says so, whatever it is doing about it.
func TestNeitherCopyIsNotPromotable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.site(siteA, oneDatabase)
		w.noCopies = true
		hold := make(chan struct{})
		w.copies.hold = hold
		w.start()
		w.sleep(replicaEvery + time.Second)
		if s, r := w.status("db"), w.rec(); !blocks(s) || r.State != s.State || r.Reason != s.Reason {
			t.Errorf("while it is seeded the status is %+v, the record %+v", s, r)
		}
		if w.said("") != 0 || w.asks() != 1 {
			t.Errorf("the files were asked for %d times", w.asks())
		}
		close(hold)
		w.sleep(replicaEvery)
		w.is("with a replica", dbreplica.Replicating, "")
	})
	synctest.Test(t, func(t *testing.T) {
		w, _ := only(t, oneDatabase, func(w *world, p *fakePrimary) {
			w.noCopies, p.answer = true, dbreplica.ReasonNotInnoDB
		})
		if s := w.status("db"); !blocks(s) {
			t.Errorf("a database that gets no replica, without its files: %+v", s)
		}
	})
}

func TestAFolderTheWriterDoesNotHaveIsNotComplete(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := only(t, oneDatabase, func(w *world, p *fakePrimary) {
			w.lost[siteA+"/db"], p.answer = true, dbreplica.ReasonNotInnoDB
		})
		if r := w.rec(); r.Files {
			t.Errorf("a folder nobody handed out is complete: %+v", r)
		}
	})
}

// Its owner emptied the folder and has not started the project since.
func TestAnEmptiedDatabaseFolderBlocksNobody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := only(t, oneDatabase, func(w *world, p *fakePrimary) {
			w.lost[siteA+"/db"], p.answer = true, dbreplica.ReasonNotInnoDB
		})
		w.is("an empty folder", dbreplica.None, dbreplica.ReasonEmpty)
		w.set(func() { w.handover = true })
		if err := w.m.CheckCheckpoints(t.Context()); err != nil {
			t.Error(err)
		}
		// Its project ran again, so the next copy has something in the folder.
		w.set(func() { w.handover, p.answer = false, ""; delete(w.lost, siteA+"/db") })
		w.copyLater(siteA)
		w.sleep(replicaEvery)
		w.is("a folder with something in it", dbreplica.Replicating, "")
	})
}

// Whether there is a database in a folder is not this node's to judge.
func TestAnEmptyOrForeignFolderBlocksNoPromotion(t *testing.T) {
	for name, compose := range map[string]string{
		"its own data folder": oneDatabase + "    command: [\"--datadir=/var/lib/mysql/data\"]\n",
		"PostgreSQL":          "services:\n  db:\n    image: alpine-postgres-18\n    environment:\n      POSTGRES_PASSWORD: postgrespassword\n    volumes:\n      - db:/var/lib/postgresql\n",
		"never initialized":   oneDatabase + "    command: [\"sh\", \"-c\", \"exit 1\"]\n",
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, _ := only(t, compose, nil)
				if s := w.status("db"); s.State != dbreplica.None || !w.rec().Files {
					t.Errorf("status %+v, record %+v", s, w.rec())
				}
			})
		})
	}
}

// A copy that began before the files were let go ends after it.
func TestALateReportDoesNotCountAsFiles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := seeded(t)
		mkdirs(t, w.dir, "sites/"+siteA+"/files/db") // nothing removed them yet
		w.m.Applied(siteA, repl.SiteCopy{Folders: []string{"db"}})
		w.sleep(replicaEvery)
		if r := w.rec(); r.Files || !r.Exclude {
			t.Fatalf("a late report was believed: %+v", r)
		}
		w.ends(false)
		w.sleep(replicaEvery)
		w.is("after a late report", dbreplica.Replicating, "")
		if !w.host("db").state.Running {
			t.Error("its rounds end at a late report")
		}
		// One without the folder, after the files were asked for again.
		w.set(func() { w.noCopies = true })
		w.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Enabled = false })
		w.sleep(replicaEvery)
		w.m.Applied(siteA, repl.SiteCopy{LeftOut: []string{"db"}})
		w.sleep(time.Second)
		if r := w.rec(); r.Files || r.Use != dbreplica.UseReplica {
			t.Fatalf("a report without the folder was believed: %+v", r)
		}
		// The copy that was asked for got lost: another one is, in the end.
		w.set(func() { w.noCopies = false })
		w.until("the files", askAgain+replicaEvery, func() bool { r := w.rec(); return r.Files && r.Use == dbreplica.UseFiles })
	})
}

func TestAReportDoesNotWaitForASeeding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.site(siteA, oneDatabase)
		w.copies.hold = make(chan struct{})
		w.start()
		w.sleep(time.Second)
		if c := w.copies; c.begin() != 1 {
			t.Fatalf("%d seedings began", c.begin())
		}
		begin := time.Now()
		w.m.Applied(siteA, repl.SiteCopy{Folders: []string{"db"}})
		if d := time.Since(begin); d != 0 {
			t.Errorf("the report waited %v", d)
		}
	})
}

// What a node cannot read it does not know, and "no replica" would be a claim.
func TestAnUnknownSiteIsNotWithoutAReplica(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := seeded(t)
		was := w.rec()
		w.stop()
		file := filepath.Join(w.dir, filepath.FromSlash(oneComposeFile))
		whole, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		w.manager()
		w.start()
		w.sleep(2 * replicaEvery)
		w.is("a record that cannot be read", dbreplica.Waiting, dbreplica.ReasonUnreadable)
		if made, wanted, gave := w.copies.counts(); made+wanted+gave != 0 || w.host("db") == nil {
			t.Error("something was done about a database that is not known")
		}
		if err := os.WriteFile(file, whole, 0o600); err != nil {
			t.Fatal(err)
		}
		w.until("a record that can be read again", 2*replicaEvery, func() bool { return w.status("db").State == dbreplica.Replicating })
		w.inUse("the replica", was)
	})
}

// Until this node has gone over what an older version left, none of its records
// of the site says which copy counts.
func TestASiteThatIsNotKnownYetIsLeftAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := seeded(t)
		w.site(siteB, oneDatabase)
		w.stop()
		was, before := w.rec(), w.host("db")
		w.manager()
		w.copies.made = 1
		w.unknown[siteA] = errors.New("not gone over yet")
		w.hush()
		w.start()
		w.sleep(replicaPatience)
		for _, change := range []func(){
			func() {},
			func() { w.commit(p, 1) },
			func() { w.ends(false) },
			func() { w.project(func(cs *ext.ContainerSite) { cs.Enabled = false }) },
			func() { w.m.Applied(siteA, copyOf("db")) },
			func() { w.sites.remove(siteA); w.set(func() { w.gone[siteA] = true }) },
		} {
			change()
			w.sleep(replicaEvery)
		}
		w.sleep(3 * replicaPatience)
		if r := w.rec(); r.Data != was.Data || r.Use != was.Use || r.Exclude != was.Exclude || r.Files != was.Files || r.State != was.State {
			t.Errorf("the record is %+v, and was %+v", r, was)
		}
		if h := w.host("db"); h == nil || h.id != before.id || h.starts != before.starts {
			t.Errorf("its container is %+v", h)
		}
		w.mu.Lock()
		if slices.Contains(w.rechecks, siteA) {
			t.Error("its files were asked for")
		}
		w.mu.Unlock()
		w.is("not known", dbreplica.Waiting, dbreplica.ReasonUnreadable)
		if s := w.statusOf(siteB, "db"); s.State != dbreplica.Replicating {
			t.Errorf("another site is %+v", s)
		}
	})
	synctest.Test(t, func(t *testing.T) { // nor does it take part in a switchover
		w, _ := seeded(t)
		w.stop()
		w.manager()
		w.copies.made = 1
		w.unknown[siteA] = errors.New("not gone over yet")
		w.writerStops(w.proof)
		w.start()
		if took, err := w.check(20 * time.Second); !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), siteA+"/db") {
			t.Errorf("after %v: %v", took, err)
		}
		w.set(func() { delete(w.unknown, siteA) })
		if took, err := w.check(time.Minute); err != nil {
			t.Errorf("known again, after %v: %v", took, err)
		}
	})
}

func TestOneUnreadableSiteDoesNotStopTheOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.site(siteA, oneDatabase)
		w.site(siteB, oneDatabase)
		dir := filepath.Join(w.dir, "cluster/node/replicas", siteA, "db")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		w.start()
		w.sleep(2 * replicaEvery)
		w.is("the one", dbreplica.Waiting, dbreplica.ReasonUnreadable)
		if s := w.statusOf(siteB, "db"); s.State != dbreplica.Replicating {
			t.Errorf("the other is %+v", s)
		}
	})
}

// Nothing is reported before every site was looked at, and then all of it is.
func TestAReportIsComplete(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.site(siteA, oneDatabase+"  second:\n    image: mysql-8.4\n    environment:\n      MYSQL_ROOT_PASSWORD: rootpassword\n    volumes:\n      - more:/var/lib/mysql\n")
		w.site(siteB, oneDatabase)
		var bad []string
		report := w.m.cfg.Report
		w.m.cfg.Report = func(s []dbreplica.Status) {
			var names []string
			for _, st := range s {
				names = append(names, st.Site+"/"+st.Service)
			}
			if len(s) != 3 || !slices.IsSorted(names) {
				bad = append(bad, strings.Join(names, " "))
			}
			report(s)
		}
		w.start()
		w.sleep(3 * replicaEvery)
		w.stop()
		if len(bad) > 0 || w.reports() == 0 {
			t.Errorf("%d reports, among them %q", w.reports(), bad)
		}
	})
}

// A site that is deleted takes everything with it; one that is only not here
// loses nothing.
func TestADeletedSiteTakesItsReplicaWithIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := seeded(t)
		was := w.rec()
		w.sites.remove(siteA)
		w.sleep(2 * replicaEvery)
		w.inUse("a site that is not here", was)
		w.set(func() { w.goneErr = errors.New("the tombstones cannot be read") })
		w.sleep(replicaEvery)
		w.inUse("a site that nobody knows about", was)

		w.set(func() { w.goneErr, w.gone[siteA] = nil, true })
		w.sleep(replicaEvery)
		if _, err := os.Stat(filepath.Join(w.dir, "cluster/node/replicas", siteA)); !os.IsNotExist(err) {
			t.Errorf("something of a deleted site is left: %v", err)
		}
		if w.host("db") != nil || w.hasNetwork("db") {
			t.Error("its container or its network is left")
		}
		if s := w.status("db"); s.State != "" {
			t.Errorf("it still has the status %+v", s)
		}
	})
}

// The writer may not be able to remove all of a deleted site at once. Its database
// goes from here all the same.
func TestTheRestOfADeletedSiteKeepsNoReplica(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := seeded(t)
		w.sites.update(siteA, func(cs *ext.ContainerSite) {
			*cs = ext.ContainerSite{ViewID: siteA, Owner: cs.Owner, Container: true, Locked: true, Deleted: true, ComposeErr: "it is missing"}
		})
		w.sleep(replicaEvery)
		if _, err := os.Stat(filepath.Join(w.dir, "cluster/node/replicas", siteA)); !os.IsNotExist(err) {
			t.Errorf("something of its database is left: %v", err)
		}
		if w.host("db") != nil || w.hasNetwork("db") {
			t.Error("its container or its network is left")
		}
	})
}

// A folder that no database has any more is the site's like any other.
func TestARecordEndsWithItsService(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := only(t, oneDatabase, func(_ *world, p *fakePrimary) { p.answer = dbreplica.ReasonNotInnoDB })
		w.sites.update(siteA, func(cs *ext.ContainerSite) {
			cs.Compose = []byte("services:\n  app:\n    image: alpine-node-22\n    command: [\"node\", \"x.js\"]\n")
		})
		w.sleep(replicaEvery)
		if _, ok := w.recOf(siteA, "db"); ok {
			t.Error("the record is still there")
		}
	})
}

// Until a save went well, a power loss may bring back the record before it, and
// nothing may rely on the new one.
func TestAFailedSaveIsTriedAgain(t *testing.T) {
	for name, half := range map[string]bool{"the old record is there": false, "the new one is, but not for certain": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, _ := seeded(t)
				was := w.rec()
				w.hush()
				w.set(func() { w.saveErr, w.halfSaved = errors.New("no space left"), half })
				w.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Enabled = false })
				w.sleep(2 * replicaEvery)
				w.inUse(name, was)
				if w.asks() != 0 || w.host("db") == nil {
					t.Errorf("it went on without the record: %+v, %d copies asked for", w.rec(), w.asks())
				}
				w.set(func() { w.saveErr = nil })
				w.until("the files", replicaEvery, func() bool { return w.rec().Use == dbreplica.UseFiles })
			})
		})
	}
}
