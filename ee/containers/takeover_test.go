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

const (
	onePostgres = `services:
  db:
    image: alpine-postgres-18
    environment:
      POSTGRES_PASSWORD: rootpassword
      PGDATA: /var/lib/postgresql/data
    volumes:
      - db:/var/lib/postgresql/data
`
	noFolder = `services:
  db:
    image: mysql-8.4
    environment:
      MYSQL_ROOT_PASSWORD: rootpassword
`
	noDatabase = `services:
  app:
    image: alpine-node-22
    command: ["node", "/app/server.js"]
    volumes:
      - app:/app
`
)

// renamed is oneDatabase with another name for the service.
var renamed = strings.Replace(oneDatabase, "  db:\n    image", "  data:\n    image", 1)

// siteNo is the n-th of several sites.
func siteNo(n int) string {
	return strings.Repeat("c", 24) + string(rune('a'+n/20)) + string(rune('a'+n%20))
}

// message requires what a project that is held says to its owner.
func (n *writer) message(what, id, part string) {
	n.t.Helper()
	if obs := n.sites.get(id).Observed; obs.Status != store.ContainerStarting || !strings.Contains(obs.Message, part) {
		n.t.Errorf("%s: it is %s (%q), want it to say %q", what, obs.Status, obs.Message, part)
	}
}

func (n *writer) recordOf(id, folder string) (dbreplica.Record, bool) {
	n.t.Helper()
	r, ok, err := dbreplica.Load(n.dir, id, folder)
	if err != nil {
		n.t.Fatal(err)
	}
	return r, ok
}

// Whatever a record says, no project starts beside it: also not when nobody says
// in which epoch this node is, so that nothing is taken over.
func TestApplyStartsNothingWhileARecordIsThere(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newWriter(t, epochPromote)
		replica := dbreplica.Record{Folder: "db", Service: "db", Data: "d-00000001", Use: dbreplica.UseReplica, State: dbreplica.Replicating}
		excluded := replica
		excluded.Exclude = true
		all := []dbreplica.Record{
			replica, excluded,
			{Folder: "db", Service: "db"},
			{Folder: "db", Service: "db", Files: true},
			{Folder: "db", Service: "db", Files: true, Reason: dbreplica.ReasonEmpty},
			{Folder: "other", Service: "gone"},
		}
		for i, r := range all {
			n.add(siteNo(i), oneDatabase)
			n.holds("sites/"+siteNo(i)+"/files/db", fmt.Sprintf("files-%d", i))
			n.save(siteNo(i), r)
		}
		n.holds(dbreplica.DataPath(siteNo(0), "db", "d-00000001"), "replica")
		n.add(siteA, oneDatabase)
		n.blind = true
		n.manager()
		n.run()
		n.waits(5 * time.Minute)
		for i := range all {
			n.noStarts(siteNo(i), "with a record")
			if _, ok := n.recordOf(siteNo(i), all[i].Folder); !ok {
				t.Errorf("the record of %d is gone", i)
			}
		}
		n.message("a replica that is here", siteNo(0), takingOverMessage)
		n.message("a replica that is not", siteNo(1), dbreplica.ReasonNoCopy.Text())
		n.message("files that are not complete", siteNo(2), dbreplica.ReasonNoCopy.Text())
		if len(n.startsOf(siteA, "")) != 1 || !n.runs(siteA) {
			t.Errorf("a site without a record: %+v", n.sites.get(siteA).Observed)
		}

		// Once the record is gone the project starts by itself.
		if err := dbreplica.RemoveRecord(n.dir, siteNo(2), "db"); err != nil {
			t.Fatal(err)
		}
		n.waits(3 * time.Minute)
		if s := n.startsOf(siteNo(2), "db"); len(s) != 1 || s[0].data != "files-2" || !n.runs(siteNo(2)) {
			t.Errorf("without its record: %+v", s)
		}
	})
}

func TestNoStartOnAnUnreadableRecord(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newWriter(t, epochPromote)
		n.add(siteA, oneDatabase)
		n.holds("sites/"+siteA+"/files/db", "files")
		n.save(siteA, dbreplica.Record{Folder: "db", Service: "db", Files: true})
		p := filepath.Join(n.dir, filepath.FromSlash(dbreplica.Dir), siteA, "db", "state.json")
		if err := os.WriteFile(p, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		n.run()
		n.waits(5 * time.Minute)
		n.noStarts(siteA, "with a record nobody can read")
		if b, err := os.ReadFile(p); string(b) != "{" {
			t.Errorf("the record is %q, %v", b, err)
		}

		// The same goes for a node that does not know yet what it has.
		n.set(func() { n.unknown[siteA] = errors.New("not gone over yet") })
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
		n.waits(5 * time.Minute)
		n.noStarts(siteA, "while the databases are not known")
		n.set(func() { delete(n.unknown, siteA) })
		n.untilIt("the start", 3*time.Minute, func() bool { return n.runs(siteA) })
	})
}

// The place of each database that is held is kept before anything else is done
// for any site: an older version of Sitebin, too, makes no database there then.
func TestEveryHeldFolderIsReservedFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newWriter(t, epochPromote)
		const sites = 12
		for i := range sites {
			id := siteNo(i)
			n.add(id, oneDatabase)
			if err := os.RemoveAll(filepath.Join(n.dir, "sites", id, "files", "db")); err != nil {
				t.Fatal(err)
			}
			n.save(id, dbreplica.Record{Folder: "db", Service: "db"})
		}
		for range takeOverSlots { // others are at work
			n.mgr.takes.slots <- struct{}{}
		}
		n.run()
		n.waits(time.Second)
		for i := range sites {
			if got := n.mgr.standing(siteNo(i), "db"); got != standsEmptyFile {
				t.Errorf("site %d has %v in the place of its database", i, got)
			}
			n.noStarts(siteNo(i), "without its database")
		}
		for range takeOverSlots {
			<-n.mgr.takes.slots
		}
	})
}

// A database that has run and is not here is not made anew by a project's start:
// each of these waits until an operator says so.
func TestNoEmptyDatabaseAfterAChangeOfTheWriter(t *testing.T) {
	files := dbreplica.Record{Folder: "db", Service: "db", State: dbreplica.Seeding}
	gone := dbreplica.Record{Folder: "db", Service: "db", Data: "d-00000001", Use: dbreplica.UseReplica, Exclude: true, State: dbreplica.Broken}
	for name, c := range map[string]struct {
		compose string // of now; "" is what it ran with
		ran     string
		rec     *dbreplica.Record
		kind    string
	}{
		"its files were never complete":        {"", oneDatabase, &files, epochPromote},
		"nor after a switchover":               {"", oneDatabase, &files, epochSwitchover},
		"the replica is not there any more":    {"", oneDatabase, &gone, epochPromote},
		"the service has another name now":     {renamed, oneDatabase, &files, epochPromote},
		"the service is not in the file":       {noDatabase, oneDatabase, &files, epochPromote},
		"no record, and nothing here":          {"", oneDatabase, nil, epochPromote},
		"nor after a restore of the cluster":   {"", oneDatabase, nil, epochRestore},
		"no record and another name":           {renamed, oneDatabase, nil, epochPromote},
		"no record, and it is not in the file": {noDatabase, oneDatabase, nil, epochPromote},
		"PostgreSQL has no replica":            {"", onePostgres, nil, epochPromote},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newWriter(t, c.kind)
				n.add(siteA, c.ran)
				if c.compose != "" {
					n.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Compose = []byte(c.compose) })
				}
				if c.rec != nil {
					n.save(siteA, *c.rec)
				}
				n.run()
				n.waits(10 * time.Minute)
				n.noStarts(siteA, "with nothing of its database")
				n.message("it", siteA, dbreplica.ReasonNoCopy.Text())
				r, ok := n.recordOf(siteA, "db")
				if !ok || r.Files || r.Service == "" {
					t.Fatalf("the record is %+v, %v", r, ok)
				}
				if held, err := dbreplica.Held(n.dir, siteA); err != nil || len(held) != 1 || held[0].Reason != dbreplica.ReasonNoCopy || held[0].Since.IsZero() && c.rec == nil {
					t.Errorf("held back: %+v, %v", held, err)
				}

				// What `sitebin cluster replica forget` does.
				if err := dbreplica.SetStarted(n.dir, siteA, "db"); err != nil {
					t.Fatal(err)
				}
				if err := dbreplica.RemoveRecord(n.dir, siteA, "db"); err != nil {
					t.Fatal(err)
				}
				n.untilIt("the start", 3*time.Minute, func() bool { return n.runs(siteA) })
			})
		})
	}
}

// One that never ran has nothing to lose.
func TestANewProjectStartsOnAnEmptyFolder(t *testing.T) {
	for name, compose := range map[string]string{"MySQL": oneDatabase, "PostgreSQL": onePostgres} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newWriter(t, epochPromote)
				n.add(siteA, compose)
				n.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Observed = ext.ContainerState{} })
				n.run()
				n.untilIt("the start", time.Minute, func() bool { return n.runs(siteA) })

				// Neither has a service that the project gets now.
				n.add(siteB, noDatabase)
				n.untilIt("another project", 2*time.Minute, func() bool { return n.runs(siteB) })
				n.sites.update(siteB, func(cs *ext.ContainerSite) {
					cs.Compose, cs.RestartSeq = []byte(compose), cs.RestartSeq+1
				})
				n.untilIt("a new service", 2*time.Minute, func() bool { return len(n.startsOf(siteB, "db")) == 1 })
			})
		})
	}
}

// Its data is in the container, and went with the old writer's in every version.
func TestADatabaseWithoutAFolderStartsAfterAChangeOfTheWriter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newWriter(t, epochPromote)
		n.add(siteA, noFolder)
		n.run()
		n.untilIt("the start", time.Minute, func() bool { return n.runs(siteA) })
	})
}

// On the writer that ran it, an empty folder is what its owner made of it.
func TestAnEmptiedPostgresFolderStartsAgainOnTheSameWriter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newWriter(t, epochPromote)
		n.add(siteA, onePostgres)
		data := filepath.Join(n.dir, "sites", siteA, "files", "db")
		if err := os.WriteFile(filepath.Join(data, "PG_VERSION"), []byte("18\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		n.run()
		n.untilIt("the first start", time.Minute, func() bool { return n.runs(siteA) })
		if err := os.RemoveAll(data); err != nil {
			t.Fatal(err)
		}
		mkdirs(t, data)
		n.sites.update(siteA, func(cs *ext.ContainerSite) { cs.RestartSeq++ })
		n.untilIt("the second one", 2*time.Minute, func() bool { return len(n.startsOf(siteA, "db")) == 2 })
	})
}

// "empty" is what a follower notes of a folder that the writer has nothing in.
// After a planned change that is still so. After an emergency nobody knows what
// came since.
func TestAnEmptiedFolderStartsAfterASwitchoverAndNotAfterAPromotion(t *testing.T) {
	for _, kind := range []string{epochSwitchover, epochPromote, epochRestore, "resume"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newWriter(t, kind)
				n.add(siteA, oneDatabase)
				n.add(siteB, oneDatabase)
				n.sites.update(siteB, func(cs *ext.ContainerSite) { cs.Enabled = false }) // nobody will start it
				for _, id := range []string{siteA, siteB} {
					// As a follower writes it of a folder that is empty on the writer.
					n.save(id, dbreplica.Record{Folder: "db", Service: "db", State: dbreplica.None, Reason: dbreplica.ReasonEmpty})
				}
				n.run()
				n.waits(5 * time.Minute)
				_, here := n.recordOf(siteB, "db")
				started, err := dbreplica.Started(n.dir, siteB, "db")
				if err != nil {
					t.Fatal(err)
				}
				if kind == epochSwitchover {
					if !n.runs(siteA) || len(n.startsOf(siteB, "")) > 0 {
						t.Errorf("the starts: %+v", n.projects.starts)
					}
					if here || !started || !slices.Contains(n.marked(), siteB) {
						t.Errorf("a stopped project still holds its site back: record %v, started %v, marked %v", here, started, n.marked())
					}
					return
				}
				n.noStarts(siteA, "after an emergency")
				if !here || started {
					t.Errorf("a stopped project: record %v, started %v", here, started)
				}
				if r, _ := n.recordOf(siteA, "db"); r.Files {
					t.Errorf("the record still calls the files complete: %+v", r)
				}
			})
		})
	}
}

// The site is not held by a record, but by the look of its folder: only a start
// ends that, so nothing may be in the way of it.
func TestTheStartThatEndsAHoldIsNotRefused(t *testing.T) {
	for name, kind := range map[string]string{"after a switchover": epochSwitchover, "after an emergency, when somebody has looked": epochPromote} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newWriter(t, kind)
				n.add(siteA, oneDatabase)
				if err := dbreplica.SaveChecked(n.dir, dbreplica.Checked{Epoch: n.epoch}); err != nil {
					t.Fatal(err)
				}
				n.run()
				n.untilIt("the start", time.Minute, func() bool { return n.runs(siteA) })
				if on, err := dbreplica.Started(n.dir, siteA, "db"); !on || err != nil {
					t.Errorf("the start is not noted: %v, %v", on, err)
				}
			})
		})
	}
}

// A site whose databases nobody knew at the look of a new writer starts once its
// services name one, and each of them was here then.
func TestASiteStartsOnceItsDatabasesAreKnown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newWriter(t, epochPromote)
		broken, was := siteNo(0), siteNo(1)
		for _, id := range []string{broken, was} {
			n.add(id, oneDatabase)
			n.sites.update(id, func(cs *ext.ContainerSite) { cs.Observed.Services = nil })
		}
		n.sites.update(broken, func(cs *ext.ContainerSite) { cs.Compose = []byte("services: [") })
		n.holds("sites/"+broken+"/files/db", "files")
		if err := dbreplica.SaveChecked(n.dir, dbreplica.Checked{Epoch: n.epoch, Open: map[string][]string{broken: {"db"}, was: {"app"}}}); err != nil {
			t.Fatal(err)
		}
		n.run()
		n.waits(5 * time.Minute)
		n.noStarts(broken, "with a compose file nobody can read")
		n.noStarts(was, "with a database that was not here")
		n.message("a broken file", broken, "compose")
		n.message("one that was not here", was, "was not on this node")

		n.sites.update(broken, func(cs *ext.ContainerSite) { cs.Compose = []byte(noDatabase) })
		n.waits(3 * time.Minute)
		n.noStarts(broken, "with a file that names no database")
		n.sites.update(broken, func(cs *ext.ContainerSite) { cs.Compose = []byte(oneDatabase) })
		n.untilIt("the start", 3*time.Minute, func() bool { return n.runs(broken) })
		if on, err := dbreplica.SiteStarted(n.dir, broken); !on || err != nil {
			t.Errorf("the site is still one nobody knows: %v, %v", on, err)
		}
	})
}

// A site that runs no containers is free, whatever copy of a database is left of
// it. Once it runs some again, its database is that copy or nothing, and an
// operator says which.
func TestASiteThatIsStaticForAWhileIsHeldAfterwards(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newWriter(t, epochPromote)
		n.add(siteA, oneDatabase)
		n.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Container = false })
		n.holds(dbreplica.DataPath(siteA, "db", "d-0000000a"), "the old one")
		n.save(siteA, dbreplica.Record{Folder: "db", Service: "db", Files: true, Reason: dbreplica.ReasonOlderVersion, Old: "d-0000000a", OldSince: time.Now()})
		n.run()
		n.waits(3 * time.Minute)
		if held, err := dbreplica.Held(n.dir, siteA); len(held) > 0 || err != nil {
			t.Fatalf("a static site is held back: %+v, %v", held, err)
		}
		if k, ok := n.kepts(siteA, "db")["the old one"]; !ok || !k.Waits || k.Why != dbreplica.ReasonOlderVersion {
			t.Errorf("the copy is kept as %+v, %v", k, ok)
		}
		if _, ok := n.recordOf(siteA, "db"); !ok {
			t.Fatal("nothing knows of the database any more")
		}

		n.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Container = true })
		n.mgr.Kick(siteA)
		n.waits(3 * time.Minute)
		n.noStarts(siteA, "on nothing")
		n.message("it", siteA, dbreplica.ReasonOlderVersion.Text())
		if held, err := dbreplica.Held(n.dir, siteA); len(held) != 1 || held[0].Reason != dbreplica.ReasonOlderVersion || err != nil {
			t.Errorf("held back: %+v, %v", held, err)
		}

		// Another one, whose copy's time is over while it is static.
		n.add(siteB, oneDatabase)
		n.sites.update(siteB, func(cs *ext.ContainerSite) { cs.Container = false })
		n.save(siteB, dbreplica.Record{Folder: "db", Service: "db", Files: true, Reason: dbreplica.ReasonOlderVersion, Old: "d-0000000b", OldSince: time.Now()})
		n.untilIt("the end of the record", 2*time.Minute, func() bool { _, ok := n.recordOf(siteB, "db"); return !ok })
	})
}

// A record that calls the files complete is worth nothing beside a folder with
// nothing in it. Beside one with a database it is over.
func TestCompleteFilesAreWhatIsThere(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newWriter(t, epochPromote)
		good, bad := siteNo(0), siteNo(1)
		for _, id := range []string{good, bad} {
			n.add(id, oneDatabase)
			n.holds(dbreplica.DataPath(id, "db", "d-0000000a"), "old "+id)
			n.save(id, dbreplica.Record{Folder: "db", Service: "db", Files: true, Reason: dbreplica.ReasonGaveUp, Old: "d-0000000a", OldSince: time.Now()})
		}
		n.holds("sites/"+good+"/files/db", "files")
		n.run()
		n.untilIt("the start", time.Minute, func() bool { return n.runs(good) })
		n.waits(3 * time.Minute)
		if s := n.startsOf(good, "db"); len(s) != 1 || s[0].data != "files" {
			t.Errorf("it started on %+v", s)
		}
		n.noStarts(bad, "on nothing")
		for _, id := range []string{good, bad} {
			if k, ok := n.kepts(id, "db")["old "+id]; !ok || !k.Waits {
				t.Errorf("the copy that was replaced is kept as %+v, %v", k, ok)
			}
		}
		if got := n.marked(); !slices.Equal(got, []string{good}) {
			t.Errorf("marked as ready: %v", got)
		}
	})
}

// The place that a command kept, which was cut, is not in the way of a start.
func TestAReservationWithoutARecordIsReleased(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newWriter(t, epochPromote)
		n.add(siteA, oneDatabase)
		data := filepath.Join(n.dir, "sites", siteA, "files", "db")
		if err := errors.Join(os.Remove(data), os.WriteFile(data, nil, 0o600), dbreplica.SetStarted(n.dir, siteA, "db")); err != nil {
			t.Fatal(err)
		}
		n.run()
		n.untilIt("the start", time.Minute, func() bool { return n.runs(siteA) || n.sites.get(siteA).Observed.Status == store.ContainerError })
		if got := n.mgr.standing(siteA, "db"); got == standsEmptyFile {
			t.Error("the place is still kept")
		}
	})
}

// The place that a leave kept, of a database that this folder has not: the project
// starts neither on its own nor in a new cluster of this node with an empty one, and
// each way of getting it running works.
func TestAPlaceThatALeaveKeptHoldsTheProject(t *testing.T) {
	kept := func(t *testing.T, kind string) *writer {
		n := newWriter(t, kind)
		n.add(siteA, oneDatabase)
		if err := dbreplica.NoteNotHere(n.dir, siteA, "db"); err != nil {
			t.Fatal(err)
		}
		if held, err := store.ReserveVolumeAt(n.dir, siteA, "db"); err != nil || !held {
			t.Fatal(held, err)
		}
		return n
	}
	site := func(t *testing.T, n *writer) *store.Site {
		s, err := n.core.st.ByViewID(siteA)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	for name, c := range map[string]struct {
		cluster bool
		end     func(t *testing.T, n *writer)
		data    string
	}{
		"alone, the file is deleted": {false, func(t *testing.T, n *writer) {
			if err := n.core.st.DeleteFile(site(t, n), "db"); err != nil {
				t.Fatal(err)
			}
		}, ""},
		"alone, the site is restored": {false, func(t *testing.T, n *writer) {
			st, err := store.New(n.dir, "sitebin.example", 1<<20, 100)
			if err != nil {
				t.Fatal(err)
			}
			rep, err := st.BeginReplace(site(t, n))
			if err != nil {
				t.Fatal(err)
			}
			defer rep.Abort()
			if err := errors.Join(rep.SaveFile("db/mysql.ibd", strings.NewReader("restored")), rep.Commit()); err != nil {
				t.Fatal(err)
			}
		}, "restored"},
		"in a cluster, it is forgotten": {true, func(t *testing.T, n *writer) {
			if err := errors.Join(store.ReleaseVolumeAt(n.dir, siteA, "db"), dbreplica.SetStarted(n.dir, siteA, "db"), dbreplica.RemoveRecord(n.dir, siteA, "db")); err != nil {
				t.Fatal(err)
			}
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := kept(t, "init")
				if !c.cluster {
					n.mgr.cfg.Node, n.mgr.cfg.Epoch, n.mgr.cfg.Databases = "", nil, DatabaseConfig{}
				}
				n.holds("elsewhere", "restored")
				n.run()
				n.waits(10 * time.Minute)
				if s := n.startsOf(siteA, "db"); len(s) > 0 || n.mgr.standing(siteA, "db") != standsEmptyFile {
					t.Fatalf("started %+v, with %v in the database's place", s, n.mgr.standing(siteA, "db"))
				}
				obs := n.sites.get(siteA).Observed
				held, err := dbreplica.Held(n.dir, siteA)
				if err != nil || (len(held) == 1 && held[0].Folder == "db") != c.cluster || (obs.Status == store.ContainerError) == c.cluster || !strings.Contains(obs.Message, "db") {
					t.Errorf("it is held as %+v, %v; the owner reads %s: %s", held, err, obs.Status, obs.Message)
				}
				c.end(t, n)
				n.mgr.Kick(siteA)
				n.untilIt("the start", 10*time.Minute, func() bool { return n.runs(siteA) })
				if s := n.startsOf(siteA, "db"); len(s) != 1 || c.data != "" && s[0].data != c.data {
					t.Errorf("it started on %+v, want %q", s, c.data)
				}
			})
		})
	}
}

// An empty file that an owner made in a database's place is no database that is
// missing: it goes, and the project starts.
func TestAnOwnersEmptyFileDoesNotHoldTheProject(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newWriter(t, "init")
		n.add(siteA, oneDatabase)
		if held, err := store.ReserveVolumeAt(n.dir, siteA, "db"); err != nil || !held {
			t.Fatal(held, err)
		}
		n.run()
		n.untilIt("the start", 10*time.Minute, func() bool { return n.runs(siteA) })
		if r, held := n.recordOf(siteA, "db"); held {
			t.Errorf("the record is %+v", r)
		}
	})
}

// While the list of the databases that did not stay cannot be read, nobody knows
// whether an empty file stands for one.
func TestAListThatCannotBeReadHoldsTheProject(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a path below a file is \"not there\" on Windows, not an error")
	}
	synctest.Test(t, func(t *testing.T) {
		n := newWriter(t, "init")
		n.add(siteA, oneDatabase)
		if held, err := store.ReserveVolumeAt(n.dir, siteA, "db"); err != nil || !held {
			t.Fatal(held, err)
		}
		mkdirs(t, n.dir, "cluster")
		if err := os.WriteFile(filepath.Join(n.dir, "cluster", "not-here"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		n.run()
		n.waits(10 * time.Minute)
		if n.noStarts(siteA, "with a list that cannot be read"); n.mgr.standing(siteA, "db") != standsEmptyFile {
			t.Errorf("in the database's place is %v", n.mgr.standing(siteA, "db"))
		}
	})
}

// A place that the take-over kept goes with the hold, also when a restored dump is
// what ends that.
func TestAWaitingDumpEndsTheHoldOfAPlace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newWriter(t, epochPromote)
		n.add(siteA, oneDatabase)
		if err := os.RemoveAll(filepath.Join(n.dir, "sites", siteA, "files", "db")); err != nil {
			t.Fatal(err)
		}
		n.save(siteA, dbreplica.Record{Folder: "db", Service: "db", Reason: dbreplica.ReasonNoCopy})
		n.run()
		n.waits(5 * time.Minute)
		if n.noStarts(siteA, "with nothing of its database"); n.mgr.standing(siteA, "db") != standsEmptyFile {
			t.Fatalf("in the database's place is %v", n.mgr.standing(siteA, "db"))
		}
		n.aDump(siteA)
		n.core.loaded = func(id string) { n.restores(id, "from the dump") }
		n.untilIt("the start", 10*time.Minute, func() bool { return n.runs(siteA) })
		if s := n.startsOf(siteA, "db"); len(s) != 1 || s[0].data != "from the dump" {
			t.Errorf("the starts are %+v", s)
		}
	})
}

func TestFoldersThatRan(t *testing.T) {
	site := func(compose string, services ...ext.ContainerService) ext.ContainerSite {
		return ext.ContainerSite{Compose: []byte(compose), Observed: ext.ContainerState{Services: services}}
	}
	app := ext.ContainerService{Name: "app", Image: "alpine-node-22", Volumes: []string{"app:/app"}}
	mysql := ext.ContainerService{Name: "old", Image: "mysql-8.4", Volumes: []string{"data:/var/lib/mysql"}}
	ownPlace := strings.ReplaceAll(onePostgres, "/var/lib/postgresql/data", "/pg")
	for name, c := range map[string]struct {
		cs   ext.ContainerSite
		want map[string]string
	}{
		"what ran counts, not the file": {site(noDatabase, mysql), map[string]string{"data": "old"}},
		"a new service did not run":     {site(oneDatabase, app), map[string]string{}},
		"nobody knows what ran":         {site(oneDatabase), map[string]string{"db": "db"}},
		"a place of its own":            {site(ownPlace, ext.ContainerService{Name: "db", Image: "alpine-postgres-18", Volumes: []string{"db:/pg"}}), map[string]string{"db": "db"}},
		"a broken file":                 {site("services: [", mysql), map[string]string{"data": "old"}},
	} {
		if got := foldersThatRan(c.cs); !maps.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}
