//go:build ee

package containers

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

const (
	keptSet   = uuidOne + ":1-20"
	movedFile = "mysql.ibd"
)

// wayBack is a world as the old writer finds it after a switchover: each
// site's database complete in its files, with its checkpoint recorded.
type wayBack struct {
	*world
	cfg   Config
	ops   keepOps
	aside map[string]bool
}

func newWayBack(t *testing.T, w *world, sites ...string) *wayBack {
	t.Helper()
	b := &wayBack{world: w, ops: realKeepOps(), aside: map[string]bool{}}
	b.cfg = Config{DataDir: w.dir, DataMount: "/srv/data", Self: "sitebin", Node: replicaNode,
		Databases: DatabaseConfig{On: true, Secret: []byte(w.secret)},
		SetAside:  func() (map[string]bool, error) { return b.aside, nil }}
	for _, id := range sites {
		w.site(id, oneDatabase)
		b.meta(id, `{"mode":"container"}`)
		b.put(b.files(id)+"/"+movedFile, "rows")
		b.checkpoint(id, Checkpoint(keptSet))
	}
	return b
}

func (b *wayBack) files(id string) string { return "sites/" + id + "/files/db" }

func (b *wayBack) put(rel, content string) {
	b.t.Helper()
	p := filepath.Join(b.dir, filepath.FromSlash(rel))
	if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o700), os.WriteFile(p, []byte(content), 0o600)); err != nil {
		b.t.Fatal(err)
	}
}

func (b *wayBack) there(rel string) bool {
	_, err := os.Stat(filepath.Join(b.dir, filepath.FromSlash(rel)))
	return err == nil
}

func (b *wayBack) meta(id, json string) { b.put("sites/"+id+"/meta.json", json) }

func (b *wayBack) checkpoint(id, point string) {
	b.sites.update(id, func(cs *ext.ContainerSite) { cs.Observed.Services[0].Checkpoint = point })
}

func (b *wayBack) keep() error {
	b.t.Helper()
	sites, err := b.sites.ContainerSites()
	if err != nil {
		b.t.Fatal(err)
	}
	return keepDatabases(context.Background(), b.cfg, sites, b.fake, b.ops)
}

// moved is true when id's database lies beside a record that says so.
func (b *wayBack) moved(id string) bool {
	r, ok := b.recOf(id, "db")
	return ok && r.Use == dbreplica.UseReplica && r.Exclude && b.there(dbreplica.DataPath(id, "db", r.Data)+"/"+movedFile) && !b.there(b.files(id))
}

// untouched is true when id's database is in its files and no record leaves
// them out.
func (b *wayBack) untouched(id string) bool {
	r, ok := b.recOf(id, "db")
	return b.there(b.files(id)+"/"+movedFile) && (!ok || r.Use == dbreplica.UseFiles && !r.Exclude && !r.Files && r.Data == "")
}

func TestKeepDatabasesAfterASwitchover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newWayBack(t, newWorld(t), siteA)
		if _, err := b.fake.ContainerCreate(context.Background(), containerName(siteA, "db"),
			CreateBody{Labels: map[string]string{labelManaged: "true", labelSite: siteA, labelNode: replicaNode}}); err != nil {
			t.Fatal(err)
		}
		if err := b.keep(); err != nil {
			t.Fatal(err)
		}
		if l, err := b.fake.ContainerList(context.Background(), labelManaged+"=true"); err != nil || len(l) != 0 {
			t.Fatalf("containers left: %v %v", l, err)
		}
		if !b.moved(siteA) {
			t.Fatalf("not moved: %+v", b.rec())
		}
		r := b.rec()
		if r.State != dbreplica.Waiting || r.Source != "" || r.Mark == "" || r.Epoch != 0 || !r.Seeded.IsZero() || r.Service != "db" {
			t.Fatalf("the record is %+v", r)
		}
		// The manager runs it as it is: no copy is made.
		b.set(func() {
			b.disks[r.Data] = &fakeDisk{name: r.Data, set: mustSet(t, keptSet), made: true,
				account: dbreplica.Password([]byte(b.secret), siteA, "db")}
		})
		b.start()
		b.until("the replica", 5*time.Minute, func() bool { return b.rec().State == dbreplica.Replicating })
		if made, _, _ := b.copies.counts(); made != 0 {
			t.Fatalf("%d copies made", made)
		}
	})
}

func TestKeepDatabasesNeedsACheckpoint(t *testing.T) {
	for _, point := range []string{"", Unproven, "abc"} {
		b := newWayBack(t, newWorld(t), siteA)
		b.checkpoint(siteA, point)
		if err := b.keep(); err != nil {
			t.Fatal(err)
		}
		if _, ok := b.recOf(siteA, "db"); ok || !b.untouched(siteA) {
			t.Errorf("checkpoint %q: moved", point)
		}
	}
}

func TestKeepDatabasesLeavesAlone(t *testing.T) {
	for name, c := range map[string]struct {
		do    func(b *wayBack)
		fails bool
	}{
		"the Engine does not answer": {func(b *wayBack) { b.fake.pingErr = errors.New("down") }, true},
		"the set-asides are not known": {func(b *wayBack) {
			b.cfg.SetAside = func() (map[string]bool, error) { return nil, errors.New("unread") }
		}, true},
		"nobody lists the set-asides": {func(b *wayBack) { b.cfg.SetAside = nil }, true},
		"replicas are off":            {func(b *wayBack) { b.cfg.Databases.On = false }, false},
		"the site's replicas are off": {func(b *wayBack) { must(b.t, dbreplica.SetSwitchedOff(b.dir, siteA, true)) }, false},
		"the site is not known":       {func(b *wayBack) { b.cfg.Known = func(string) error { return errors.New("not known") } }, false},
		"the project is disabled":     {func(b *wayBack) { b.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Enabled = false }) }, false},
		"a locked site":               {func(b *wayBack) { b.meta(siteA, `{"mode":"container","locked":{}}`) }, true},
		"a folder that is no database": {func(b *wayBack) {
			must(b.t, os.Remove(filepath.Join(b.dir, b.files(siteA), movedFile)))
			b.put(b.files(siteA)+"/other", "x")
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			b := newWayBack(t, newWorld(t), siteA)
			c.do(b)
			if err := b.keep(); (err != nil) != c.fails {
				t.Fatalf("error %v", err)
			}
			if _, ok := b.recOf(siteA, "db"); ok || !b.there(b.files(siteA)) {
				t.Error("a record was written, or the folder moved")
			}
		})
	}
}

func TestKeepDatabasesKeepsARecordThatNamesACopy(t *testing.T) {
	const data = "d-0123abcd"
	for name, rec := range map[string]dbreplica.Record{
		"started from a kept copy": {Use: dbreplica.UseReplica, Exclude: true, Data: data, EventsUnknown: true, State: dbreplica.Waiting},
		"a take-over cut short":    {Use: dbreplica.UseReplica, Data: data, Taking: 3, State: dbreplica.Waiting},
		"data out of use":          {Old: data, OldSince: time.Now().UTC(), State: dbreplica.Seeding},
		"data not in use":          {Data: data, State: dbreplica.Broken},
	} {
		t.Run(name, func(t *testing.T) {
			b := newWayBack(t, newWorld(t), siteA)
			rec.Folder, rec.Service = "db", "db"
			if _, err := dbreplica.Save(b.dir, siteA, rec); err != nil {
				t.Fatal(err)
			}
			before := b.rec()
			if err := b.keep(); err != nil {
				t.Fatal(err)
			}
			if after := b.rec(); after.Data != before.Data || after.Old != before.Old || after.Taking != before.Taking || !b.there(b.files(siteA)+"/"+movedFile) {
				t.Errorf("the record is %+v", after)
			}
		})
	}
}

func TestKeepDatabasesCutBetweenRecordAndMove(t *testing.T) {
	b := newWayBack(t, newWorld(t), siteA)
	b.ops.take = func(string, string, string, string) error { panic("cut") }
	func() {
		defer func() { _ = recover() }()
		_ = b.keep()
	}()
	if r := b.rec(); !r.Exclude || !b.there(b.files(siteA)+"/"+movedFile) {
		t.Fatalf("not the record first: %+v", r)
	}
	must(t, dbreplica.Interrupted(b.dir))
	if !b.untouched(siteA) {
		t.Fatalf("after the next start: %+v", b.rec())
	}
}

func TestAnotherSitesSetAsideForcesNoClone(t *testing.T) {
	b := newWayBack(t, newWorld(t), siteA, siteB)
	b.aside[siteB] = true
	if err := b.keep(); err != nil {
		t.Fatal(err)
	}
	if !b.moved(siteA) {
		t.Error("siteA is not kept")
	}
	if _, ok := b.recOf(siteB, "db"); ok || !b.untouched(siteB) {
		t.Error("siteB was moved, and a set-aside holds its files")
	}
}

// What the checks did not see comes back from the move: the record goes back,
// so that the files are copied over the folder and no clean-up takes it.
func TestAFailedMoveCopiesAgain(t *testing.T) {
	held := func(err error) bool {
		var sites dbreplica.SiteErrors
		return errors.As(err, &sites) && sites[siteA] != nil
	}
	after := func(b *wayBack, fn func()) {
		save := b.ops.save
		b.ops.save = func(dir, site string, r dbreplica.Record) (bool, error) {
			replaced, err := save(dir, site, r)
			if r.Exclude {
				fn()
			}
			return replaced, err
		}
	}
	t.Run("a locked site", func(t *testing.T) {
		b := newWayBack(t, newWorld(t), siteA)
		after(b, func() { b.meta(siteA, `{"mode":"container","locked":{}}`) })
		if err := b.keep(); !errors.Is(err, store.ErrLocked) || held(err) {
			t.Fatalf("error %v", err)
		}
		if !b.untouched(siteA) {
			t.Fatalf("the record is %+v", b.rec())
		}
	})
	t.Run("the record cannot be put back", func(t *testing.T) {
		b := newWayBack(t, newWorld(t), siteA)
		b.ops.take = func(string, string, string, string) error { return errors.New("no move") }
		save := b.ops.save
		b.ops.save = func(dir, site string, r dbreplica.Record) (bool, error) {
			if !r.Exclude {
				return false, errors.New("the disk is full")
			}
			return save(dir, site, r)
		}
		if err := b.keep(); !held(err) {
			t.Fatalf("the site is not held: %v", err)
		}
		must(t, dbreplica.Interrupted(b.dir))
		if !b.untouched(siteA) {
			t.Fatalf("once it is settled: %+v", b.rec())
		}
	})
	t.Run("the first record may not be durable", func(t *testing.T) {
		b := newWayBack(t, newWorld(t), siteA)
		save := b.ops.save
		b.ops.save = func(dir, site string, r dbreplica.Record) (bool, error) {
			replaced, err := save(dir, site, r)
			if r.Exclude {
				err = errors.New("not flushed")
			}
			return replaced, err
		}
		b.ops.take = func(string, string, string, string) error {
			t.Error("moved after a failed save")
			return nil
		}
		if err := b.keep(); err == nil || held(err) {
			t.Fatalf("error %v", err)
		}
		if !b.untouched(siteA) {
			t.Fatalf("the record is %+v", b.rec())
		}
	})
	t.Run("moved, and then an error", func(t *testing.T) {
		b := newWayBack(t, newWorld(t), siteA)
		take := b.ops.take
		b.ops.take = func(dir, id, name, to string) error {
			return errors.Join(take(dir, id, name, to), errors.New("not flushed"))
		}
		if err := b.keep(); err == nil {
			t.Fatal("no error")
		}
		// The record is all that keeps the clean-up from the only copy here.
		if !b.moved(siteA) {
			t.Fatalf("the record is %+v", b.rec())
		}
	})
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// A record without complete files and without a copy says that this node never
// had the whole database: the checkpoint is the writer's before it, and a copy
// that was cut may have left anything in the folder.
func TestKeepDatabasesNeedsTheWholeDatabase(t *testing.T) {
	for name, c := range map[string]struct {
		rec  dbreplica.Record
		kept bool
	}{
		"held with a partial folder": {dbreplica.Record{State: dbreplica.None, Reason: dbreplica.ReasonOlderVersion}, false},
		"held by a take-over":        {dbreplica.Record{State: dbreplica.None, Reason: dbreplica.ReasonNoCopy}, false},
		"only the events unknown":    {dbreplica.Record{State: dbreplica.Seeding, EventsUnknown: true}, false},
		"complete files":             {dbreplica.Record{State: dbreplica.Seeding, Files: true}, true},
	} {
		t.Run(name, func(t *testing.T) {
			b := newWayBack(t, newWorld(t), siteA)
			c.rec.Folder, c.rec.Service = "db", "db"
			if _, err := dbreplica.Save(b.dir, siteA, c.rec); err != nil {
				t.Fatal(err)
			}
			if err := b.keep(); err != nil {
				t.Fatal(err)
			}
			if c.kept != b.moved(siteA) || c.kept == b.there(b.files(siteA)+"/"+movedFile) {
				t.Errorf("moved %v: %+v", b.moved(siteA), b.rec())
			}
		})
	}
}

// A site an emergency's writer could not tell about has no record to say it.
func TestKeepDatabasesNotOfASiteStillOpen(t *testing.T) {
	b := newWayBack(t, newWorld(t), siteA, siteB)
	must(t, dbreplica.SaveChecked(b.dir, dbreplica.Checked{Epoch: 4, Open: map[string][]string{siteB: {"db"}}}))
	if err := b.keep(); err != nil {
		t.Fatal(err)
	}
	if !b.moved(siteA) || !b.untouched(siteB) {
		t.Error("only the open site stays as it is")
	}
	b = newWayBack(t, newWorld(t), siteA)
	b.put("cluster/node/databases/checked.json", "{")
	if err := b.keep(); err == nil || !b.untouched(siteA) {
		t.Errorf("an unreadable note: %v", err)
	}
}
