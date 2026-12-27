//go:build ee

package containers

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/dbexec"
	"github.com/ittrail/sitebin.io/internal/ext"
)

// ---- the world with the real copies ----

// madeOf is what a data folder has in it on disk: the file is there once the
// clone is complete.
const madeOf = "complete"

// making is a world whose copies are made and put away by the manager itself,
// with one site. Whatever happens in it, w.sound holds.
func making(t *testing.T) (*world, *fakePrimary) {
	t.Helper()
	w := newWorld(t)
	w.makes = true
	w.manager()
	return w, w.site(siteA, oneDatabase)
}

// replicated is making with a replica that is in order and whose files were let go.
func replicated(t *testing.T) (*world, *fakePrimary) {
	t.Helper()
	w, p := making(t)
	w.start()
	w.until("the replica", 5*time.Minute, w.inOrder)
	w.sleep(replicaEvery)
	return w, p
}

func (w *world) inOrder() bool {
	r := w.rec()
	return r.Use == dbreplica.UseReplica && r.Exclude && r.State == dbreplica.Replicating
}

// restart is a new Sitebin on the same disk.
func (w *world) restart() {
	w.t.Helper()
	w.stop()
	w.manager()
	w.start()
}

// loseRecord is a power loss that brings back the oldest record it could. Sitebin
// does not run.
func (w *world) loseRecord() {
	w.t.Helper()
	w.mu.Lock()
	all := w.survivors[siteA+"/db"]
	w.mu.Unlock()
	if len(all) == 0 {
		w.t.Fatal("there was no record")
	}
	w.change(func(r *dbreplica.Record) { *r = all[0] })
}

func (w *world) path(site, folder, data string) string {
	return filepath.Join(w.dir, filepath.FromSlash(dbreplica.DataPath(site, folder, data)))
}

func there(path string) bool { _, err := os.Lstat(path); return err == nil }

// copies are the data folders of siteA's db that are there, by name.
func (w *world) folders() []string {
	w.t.Helper()
	all, err := dbreplica.ListCopies(w.dir, siteA, "db")
	if err != nil {
		w.t.Fatal(err)
	}
	return all
}

func (w *world) kept() []dbreplica.Kept {
	w.t.Helper()
	all, err := dbreplica.ListKept(w.dir, siteA)
	if err != nil {
		w.t.Fatal(err)
	}
	return all
}

// mayBecome is asked before a record is saved.
func (w *world) mayBecome(site string, r dbreplica.Record) {
	if !w.makes {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	before := w.survivors[site+"/"+r.Folder]
	if len(before) == 0 {
		return
	}
	was := before[len(before)-1]
	if r.Exclude && !was.Exclude {
		for _, b := range before {
			if b.Use != dbreplica.UseReplica || b.Files || b.Data != r.Data {
				w.t.Errorf("the files are left out over a record that may still come back as %+v", b)
			}
		}
	}
	if r.Old != "" && was.Old != "" && r.Old != was.Old {
		w.t.Errorf("%s is out of use before %s was put away", r.Old, was.Old)
	}
	if was.Use == dbreplica.UseReplica && was.Data != "" && was.Data != r.Data && r.Use == dbreplica.UseReplica {
		for _, h := range w.hosts {
			if h.disk.name == was.Data {
				w.t.Errorf("the record names %s while there is a container on %s", r.Data, was.Data)
			}
		}
	}
}

// became notes a record that is in place.
func (w *world) became(site string, r dbreplica.Record, durable bool) {
	w.mu.Lock()
	key := site + "/" + r.Folder
	if durable {
		w.survivors[key] = nil
	}
	if all := w.survivors[key]; len(all) == 0 || !reflect.DeepEqual(all[len(all)-1], r) {
		w.survivors[key] = append(all, r)
	}
	w.mu.Unlock()
	w.sound("after a record was saved")
}

// sound requires that every record a power loss could bring back names a copy that
// is there and complete.
func (w *world) sound(when string) {
	if !w.makes {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for key, all := range w.survivors {
		site, folder, _ := strings.Cut(key, "/")
		for _, r := range all {
			switch {
			case w.gone[site]:
			case r.Use == dbreplica.UseReplica && !there(filepath.Join(w.path(site, folder, r.Data), madeOf)):
				w.t.Errorf("%s: a record names %s, and it is not there, or not complete; there is %q", when, r.Data, names(w.path(site, folder, r.Data)))
			case r.Use != dbreplica.UseReplica && r.Files && !there(filepath.Join(w.dir, "sites", site, "files", folder)):
				w.t.Errorf("%s: a record says that the files of %s are complete, and they are gone", when, folder)
			}
		}
	}
}

func names(dir string) (out []string) {
	es, _ := os.ReadDir(filepath.Dir(dir))
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

// makeEmpty is what the initializing container does. The caller holds mu.
func (w *world) makeEmpty(h *fakeHost) {
	dir := w.path(h.body.Labels[labelSite], h.body.Labels[labelFolder], h.disk.name)
	if in, err := os.ReadDir(dir); err != nil || len(in) > 0 || h.disk.made {
		w.t.Errorf("a database is made in %s, which has %d things in it, %v", h.disk.name, len(in), err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ibdata1"), []byte("empty"), 0o600); err != nil {
		w.t.Error(err)
	}
	h.state = ContainerState{Status: "running", Running: true, StartedAt: time.Now()}
	h.starts++
	life, end := context.WithCancel(context.Background())
	h.end = end
	go func() {
		select {
		case <-life.Done():
			return
		case <-time.After(w.initTakes):
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		if life.Err() != nil {
			return
		}
		code, memory := 0, false
		if w.initEnds != nil {
			code, memory, w.logs[h.id] = w.initEnds()
		}
		h.disk.made = code == 0
		w.endLocked(h, code, memory)
	}()
}

// clone is CLONE INSTANCE in a replica's server: what the primary has when it
// ends, and then the server's own end.
func (w *world) clone(ctx context.Context, h *fakeHost, password, statement string, c dbexec.Cmd) (int, error) {
	if statement != cloneSQL(password) {
		w.t.Errorf("the clone is asked for with %q", statement)
	}
	line := w.connect(ctx, h.name, dbreplica.StreamChecks)
	if line == nil {
		return says("", "ERROR 3862 (HY000): Clone Donor Error\n", 1)(ctx, c)
	}
	defer line.Close()
	w.mu.Lock()
	w.clones++
	n, start := w.clones, h.state.StartedAt
	w.mu.Unlock()
	select {
	case <-ctx.Done():
		return -1, ctx.Err()
	case <-time.After(w.cloneTakes):
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !h.state.Running || !h.state.StartedAt.Equal(start) {
		return -1, dbexec.ErrNotRunning
	}
	code := 3707
	h.disk.set, h.disk.account = maps.Clone(w.primaryOf(h).set), w.primaryOf(h).account
	if w.cloneEnds != nil {
		if code = w.cloneEnds(n, h); !h.state.Running {
			return -1, dbexec.ErrNotRunning
		}
	}
	if code == 3707 {
		if err := os.WriteFile(filepath.Join(w.path(h.body.Labels[labelSite], h.body.Labels[labelFolder], h.disk.name), madeOf), nil, 0o600); err != nil {
			w.t.Error(err)
		}
		go func() {
			time.Sleep(time.Second)
			w.mu.Lock()
			defer w.mu.Unlock()
			if h.state.StartedAt.Equal(start) {
				w.endLocked(h, 0, false)
			}
		}()
	}
	return says("", fmt.Sprintf("ERROR %d (HY000): a customer's text\n", code), 1)(ctx, c)
}

// ---- making a copy ----

func TestSeedingOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := making(t)
		w.set(func() { w.cloneTakes = 20 * time.Minute })
		w.start()
		w.sleep(time.Minute)
		w.is("while it is copied", dbreplica.Seeding, "")
		if r := w.rec(); r.Data != "" || r.Use != dbreplica.UseFiles || !r.Files || r.Exclude {
			t.Errorf("while it is copied the record is %+v", r)
		}
		w.commit(p, 3)
		w.until("the replica", 30*time.Minute, w.inOrder)
		r := w.rec()
		if len(w.folders()) != 1 || w.folders()[0] != r.Data || !dbreplica.IsMark(r.Mark) || r.MarkNo != 2 || r.Source != p.server || r.Epoch != 5 ||
			r.Log != p.log || r.Files || r.Seeds != 0 || r.Seeded.IsZero() || r.Old != "" {
			t.Errorf("the record is %+v, the folders are %q", r, w.folders())
		}
		if !w.caughtUp("db", p) {
			t.Error("it lacks something")
		}
		w.until("the files", time.Minute, func() bool { return !there(filepath.Join(w.dir, "sites", siteA, "files", "db")) })

		// In this order, and nothing else goes to the primary.
		w.mu.Lock()
		asked := slices.Clone(w.asked)
		w.mu.Unlock()
		at := -1
		for _, part := range []string{"r " + hangingQuestion, "r " + primaryQuestion, "CLONE INSTANCE", "r " + primaryQuestion,
			"CHANGE REPLICATION SOURCE TO SOURCE_HOST", "START REPLICA", "r ROLLBACK AND NO CHAIN"} {
			i := slices.IndexFunc(asked[at+1:], func(s string) bool { return strings.Contains(s, part) || strings.HasPrefix(s, part) })
			if i < 0 {
				t.Fatalf("%q is missing after %d of\n%s", part, at, strings.Join(asked, "\n"))
			}
			at += 1 + i
		}
		if w.said("FLUSH") != 0 {
			t.Error("a log that is not the first one is ended")
		}
		// One container, and no trace of the others.
		w.mu.Lock()
		if len(w.hosts) != 1 || w.live("db") == nil {
			t.Errorf("%d containers", len(w.hosts))
		}
		w.mu.Unlock()
		w.sleep(time.Hour)
		w.is("an hour later", dbreplica.Replicating, "")
		w.inUse("an hour later", r)
	})
}

func TestSeedingLeavesTheFirstLog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := making(t)
		w.set(func() { p.log = 1 })
		w.start()
		w.until("the replica", 5*time.Minute, w.inOrder)
		if w.said("r FLUSH BINARY LOGS") != 1 || w.rec().Log != 2 {
			t.Errorf("the log is ended %d times, the record says %d", w.said("FLUSH"), w.rec().Log)
		}
	})
}

// The replica of a database without a change of its own has nothing that a reset
// primary would lack, but the mark.
func TestAnEmptyPrimaryIsMarkedBeforeItIsCopied(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := making(t)
		w.set(func() { p.set = gtidSet{} })
		w.start()
		w.until("the replica", 5*time.Minute, w.inOrder)
		w.sleep(replicaEvery)
		r, has := w.rec(), w.host("db").disk.set
		if !has.holds(r.Mark, 1) || len(has.changes()) != 0 {
			t.Fatalf("the replica has %q", has)
		}
		reset := primaryState{server: p.server, set: gtidSet{}, log: r.Log}
		if why := compareServers(r, replicaState{set: has}, reset); why != dbreplica.ReasonDiverged {
			t.Errorf("the check after a reset says %q", why)
		}
		if why := compareServers(r, replicaState{set: has.changes()}, reset); why != "" {
			t.Errorf("without the mark it says %q too, so what is the mark for?", why)
		}

		w.set(func() { w.cutLocked(); p.set = gtidSet{} })
		w.until("another copy", 10*time.Minute, func() bool { return w.rec().Data != r.Data && w.inOrder() })
	})
}

// The clone's statement says that it is done. What the server has says what it
// got.
func TestACloneIsCompleteOnlyWithThePrimarysHistory(t *testing.T) {
	for name, c := range map[string]struct {
		ends func(p *fakePrimary, h *fakeHost) int
	}{
		"something is missing": {func(p *fakePrimary, h *fakeHost) int { h.disk.set = plus(gtidSet{}, uuidOne, 1, 19); return 3707 }},
		"nothing is there":     {func(p *fakePrimary, h *fakeHost) int { h.disk.set = gtidSet{}; return 3707 }},
		"another end":          {func(p *fakePrimary, h *fakeHost) int { return 3868 }},
		"another history":      {func(p *fakePrimary, h *fakeHost) int { h.disk.set = plus(h.disk.set, uuidTwo, 1, 1); return 3707 }},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, p := making(t)
				w.set(func() {
					w.cloneEnds = func(n int, h *fakeHost) int {
						if n == 1 {
							return c.ends(p, h)
						}
						return 3707
					}
				})
				w.start()
				w.until("the first clone", time.Minute, func() bool { return w.clones == 1 })
				w.sleep(30 * time.Second)
				if r := w.rec(); r.Use != dbreplica.UseFiles || r.Data != "" || r.Seeds != 1 || !r.Files {
					t.Errorf("the record is %+v", r)
				}
				if f := w.folders(); len(f) != 0 {
					t.Errorf("left are %q", f)
				}
				w.until("the second one", 5*time.Minute, w.inOrder)
				if n := w.clones; n != 2 {
					t.Errorf("%d clones", n)
				}
			})
		})
	}
}

func TestACopyIsUsedOnlyOnceTheFirstMarkIsThere(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := making(t)
		w.set(func() { w.slow = true })
		w.start()
		w.sleep(20 * time.Minute)
		w.is("nothing arrives", dbreplica.Seeding, "")
		if r := w.rec(); r.Data != "" || !r.Files || len(w.folders()) != 1 {
			t.Errorf("the record is %+v, the folders are %q", r, w.folders())
		}
		w.sleep(20 * time.Minute)
		if r := w.rec(); r.Data != "" || r.Seeds != 2 || w.clones != 2 { // the second is on its way
			t.Errorf("it took too long, and the record is %+v", r)
		}
		w.set(func() { w.slow = false })
		w.until("the replica", 10*time.Minute, w.inOrder)
		if !w.caughtUp("db", p) {
			t.Error("it lacks something")
		}
	})
}

func TestACutInitializationIsThrownAway(t *testing.T) {
	first := ""
	begin := func(t *testing.T, w *world) {
		w.set(func() { w.initTakes = time.Minute })
		w.start()
		w.until("the beginning", time.Minute, func() bool { return len(w.folders()) == 1 })
		first = w.folders()[0]
		w.sleep(20 * time.Second)
	}
	ends := func(t *testing.T, w *world) {
		w.until("the replica", 2*time.Hour, w.inOrder)
		w.sleep(replicaEvery)
		if f := w.folders(); len(f) != 1 || f[0] == first || f[0] != w.rec().Data {
			t.Errorf("the folders are %q, and the first was %s", f, first)
		}
	}
	t.Run("it is killed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w, _ := making(t)
			n := 0
			w.set(func() {
				w.initEnds = func() (int, bool, string) {
					if n++; n == 1 {
						return 137, false, "2000-01-01 [System] mysqld: ready to be ended"
					}
					return 0, false, ""
				}
			})
			begin(t, w)
			ends(t, w)
		})
	})
	t.Run("the Engine is gone", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w, _ := making(t)
			begin(t, w)
			w.set(func() { w.down = errors.New("the Engine is not there"); w.initTakes = time.Second })
			w.sleep(time.Hour)
			if f := w.folders(); len(f) != 1 || f[0] != first {
				t.Errorf("the folders are %q: a server may run on %s", f, first)
			}
			w.set(func() { w.down = nil })
			ends(t, w)
		})
	})
	t.Run("Sitebin is started again", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w, _ := making(t)
			begin(t, w)
			w.set(func() { w.initTakes = time.Second })
			w.restart()
			ends(t, w)
		})
	})
}

// ---- the record ----

// atStep runs a seeding and calls fn when the record is to be saved with what
// decides which copy is used, for the n-th time.
func (w *world) atStep(n int, fn func(r dbreplica.Record)) {
	was, seen := dbreplica.Record{}, 0
	w.set(func() {
		w.saving = func(r dbreplica.Record) {
			if r.Use == was.Use && r.Exclude == was.Exclude && r.Data == was.Data {
				return
			}
			if was = r; r.Use == "" && r.Data == "" && seen == 0 {
				return // the first record of all
			}
			if seen++; seen == n {
				fn(r)
			}
		}
	})
}

// Each write of a seeding names one copy that is there, before and after a crash
// at it.
func TestUseChangesInOneWrite(t *testing.T) {
	for n, what := range []string{1: "the replica is used", 2: "the files are let go"} {
		if what == "" {
			continue
		}
		for _, lost := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, lost %v", what, lost), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					w, _ := making(t)
					var at dbreplica.Record
					w.atStep(n, func(r dbreplica.Record) {
						at = r
						w.set(func() { w.saveErr, w.halfSaved = errors.New("the power is gone"), !lost })
					})
					w.start()
					w.until("the step", 5*time.Minute, func() bool { return at.Data != "" })
					switch {
					case n == 1 && (at.Use != dbreplica.UseReplica || at.Files || at.Exclude || at.State != dbreplica.Replicating):
						t.Errorf("the first write is %+v", at)
					case n == 2 && (at.Use != dbreplica.UseReplica || at.Files || !at.Exclude):
						t.Errorf("the second write is %+v", at)
					}
					w.stop()
					w.loseRecord()
					w.set(func() { w.saveErr, w.saving = nil, nil })
					w.sound("after the crash")
					w.manager()
					w.start()
					w.until("after the crash", 5*time.Minute, w.inOrder)
					w.sleep(2 * time.Hour)
					if f := w.folders(); len(f) != 1 || f[0] != w.rec().Data {
						t.Errorf("the folders are %q", f)
					}
				})
			})
		}
	}
}

func TestTheFilesGoOnlyAfterADurableRecord(t *testing.T) {
	files := func(w *world) bool { return there(filepath.Join(w.dir, "sites", siteA, "files", "db")) }
	for n := 1; n <= 2; n++ {
		for _, half := range []bool{false, true} {
			t.Run(fmt.Sprintf("write %d, replaced %v", n, half), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					w, _ := making(t)
					failed := false
					w.atStep(n, func(dbreplica.Record) {
						failed = true
						w.set(func() { w.saveErr, w.halfSaved = errors.New("no space"), half })
					})
					w.start()
					w.until("the write", 5*time.Minute, func() bool { return failed })
					w.hush()
					w.sleep(3 * time.Minute)
					r := w.rec()
					if !files(w) || w.asks() != 0 {
						t.Errorf("the files are there: %v, and were asked for %d times", files(w), w.asks())
					}
					if in := r.Use == dbreplica.UseReplica; in != (n == 2 || half) {
						t.Errorf("the record is %+v", r)
					}
					w.set(func() { w.saveErr, w.saving = nil, nil })
					w.until("saved again", 10*time.Minute, w.inOrder)
					w.until("the files", time.Minute, func() bool { return !files(w) })
				})
			})
		}
	}
}

func TestTheSecondWriteIsMadeUpFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := making(t)
		at := false
		w.atStep(2, func(dbreplica.Record) { at = true; w.crashNow() })
		w.start()
		w.until("the second write", 5*time.Minute, func() bool { return at })
		w.stop()
		was := w.rec()
		if was.Use != dbreplica.UseReplica || was.Exclude || was.Files {
			t.Fatalf("the record is %+v", was)
		}
		w.set(func() { w.saveErr, w.saving = nil, nil })
		w.manager()
		w.start()
		w.until("made up for", time.Minute, w.inOrder)
		w.inUse("made up for", was)
		if w.clones != 1 {
			t.Errorf("%d clones", w.clones)
		}
	})
}

// Files that arrive between the two writes are no reason to go back to them.
func TestAReportBetweenTheTwoWritesKeepsTheReplica(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := making(t)
		at := false
		w.atStep(2, func(dbreplica.Record) { at = true; w.crashNow() })
		w.start()
		w.until("the second write", 5*time.Minute, func() bool { return at })
		w.stop()
		was := w.rec()
		w.change(func(r *dbreplica.Record) { r.Files = true })
		var went []dbreplica.Record
		w.set(func() { w.saveErr, w.saving = nil, func(r dbreplica.Record) { went = append(went, r) } })
		w.manager()
		w.m.Applied(siteA, copyOf("db"))
		w.start()
		w.until("in order", time.Minute, w.inOrder)
		w.inUse("a report came", was)
		for i, r := range went {
			if r.Exclude && (i == 0 || went[i-1].Files) {
				t.Errorf("the files are called complete and left out in one write")
			}
		}
	})
}

// crashNow has every later write fail, as if none followed.
func (w *world) crashNow() {
	w.set(func() { w.saveErr, w.halfSaved = errors.New("the power is gone"), false })
}

func TestBothCopiesStayAfterAnUnsafeSave(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := replicated(t)
		was := w.rec()
		at := false
		w.set(func() {
			w.saving = func(r dbreplica.Record) {
				if r.Data != was.Data && !at {
					at = true
					w.set(func() { w.saveErr, w.halfSaved = errors.New("the disk is slow to say"), true })
				}
			}
		})
		w.reset(p)
		w.until("the new copy", 10*time.Minute, func() bool { return at })
		w.sleep(3 * time.Minute)
		r := w.rec()
		if r.Data == was.Data || r.Old != was.Data || !slices.Equal(w.folders(), sorted(was.Data, r.Data)) {
			t.Fatalf("the record is %+v, the folders are %q", r, w.folders())
		}
		if on := w.runsOn(); !slices.Equal(on, []string{r.Data}) {
			t.Errorf("the servers run on %q", on)
		}
		w.set(func() { w.saveErr, w.saving = nil, nil })
		w.until("the old one", 5*time.Minute, func() bool { return w.rec().Old == "" })
		if f := w.folders(); len(f) != 1 || f[0] != r.Data {
			t.Errorf("the folders are %q", f)
		}
	})
}

// runsOn are the copies that a server runs on.
func (w *world) runsOn() (out []string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, h := range w.hosts {
		if h.state.Running {
			out = append(out, h.disk.name)
		}
	}
	return sorted(out...)
}

func sorted(all ...string) []string { slices.Sort(all); return all }

// reset is RESET BINARY LOGS AND GTIDS on the primary, and what its owner did
// after it.
func (w *world) reset(p *fakePrimary) {
	w.set(func() {
		w.cutLocked()
		p.set, p.log = gtidSet{}, 1
		w.commitLocked(p, 3)
	})
}

func TestSeedingAgainKeepsTheOldCopyUntilTheEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := replicated(t)
		was := w.rec()
		w.set(func() { w.cloneTakes = time.Hour })
		w.hush()
		var went []dbreplica.Record
		w.set(func() { w.saving = func(r dbreplica.Record) { went = append(went, r) } })
		w.reset(p)
		w.until("the clone", 5*time.Minute, func() bool { return w.clones == 2 })
		for range 5 {
			w.sleep(10 * time.Minute)
			w.inUse("while another is made", was)
			if s := w.status("db"); s.State != dbreplica.Broken {
				t.Errorf("it is %s", s.State)
			}
		}
		w.until("the new one", time.Hour, func() bool { return w.rec().Data != was.Data })
		w.sleep(2 * replicaEvery)
		if !w.inOrder() || w.asks() > 0 {
			t.Errorf("the files were asked for %d times, the record is %+v", w.asks(), w.rec())
		}
		for i, r := range went {
			if i > 0 && r.Data != went[i-1].Data && (r.Old != was.Data || r.OldSince.IsZero() || !r.Exclude || r.Files) {
				t.Errorf("the write that replaces it is %+v", r)
			}
		}
	})
}

func TestOneSeedingAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := making(t)
		w.site(siteB, oneDatabase)
		w.set(func() { w.cloneTakes = 10 * time.Minute })
		w.start()
		w.sleep(5 * time.Minute)
		if n := w.clones; n != 1 {
			t.Errorf("%d clones at a time", n)
		}
		for _, id := range []string{siteA, siteB} {
			if s := w.statusOf(id, "db"); s.State != dbreplica.Seeding {
				t.Errorf("%s is %s (%s)", id, s.State, s.Reason)
			}
		}
		w.until("both", time.Hour, func() bool {
			b, _ := w.recOf(siteB, "db")
			return w.inOrder() && b.Exclude
		})
	})
}

func (w *world) limit(mb int) {
	w.project(func(cs *ext.ContainerSite) { cs.Limits = map[string]ext.ContainerLimits{"db": {MemoryMB: mb}} })
}

// A second try has no more room than the first.
func TestAKillWhileSeedingGivesUp(t *testing.T) {
	kill := func(w *world, at string) {
		w.set(func() {
			switch at {
			case "init":
				w.initEnds = func() (int, bool, string) { return 137, true, "" }
			case "clone":
				w.cloneEnds = func(_ int, h *fakeHost) int { w.endLocked(h, 137, true); return 0 }
			}
		})
	}
	for _, at := range []string{"init", "clone"} {
		t.Run(at, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, _ := making(t)
				kill(w, at)
				w.start()
				w.until("the kill", 5*time.Minute, func() bool { return w.rec().LimitMB > 0 })
				w.sleep(3 * time.Hour)
				w.is("killed", dbreplica.None, dbreplica.ReasonMemoryLimit)
				if r := w.rec(); r.LimitMB != 512 || !r.Files || r.Use != dbreplica.UseFiles || w.clones > 1 || len(w.folders()) != 0 {
					t.Errorf("the record is %+v, %d clones, the folders are %q", r, w.clones, w.folders())
				}
				w.set(func() { w.initEnds, w.cloneEnds = nil, nil })
				w.limit(1024)
				w.until("more memory", 50*time.Second, w.inOrder) // nothing else keeps it
			})
		})
	}
	t.Run("while another is in use", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w, p := replicated(t)
			kill(w, "clone")
			w.reset(p)
			w.until("the files", 10*time.Minute, func() bool { return w.rec().Use == dbreplica.UseFiles })
			w.is("killed", dbreplica.None, dbreplica.ReasonMemoryLimit)
			if w.clones != 2 {
				t.Errorf("%d clones", w.clones)
			}
		})
	})
}

func TestWhatKeepsADatabaseFromBeingCopied(t *testing.T) {
	const unknown = "2000-01-01T00:00:00Z 0 [ERROR] [MY-000067] [Server] unknown variable 'validate_password.policy=LOW'.\n"
	for name, c := range map[string]struct {
		is     func(w *world, p *fakePrimary)
		state  dbreplica.State
		reason dbreplica.Reason
		over   func(w *world, p *fakePrimary)
	}{
		"no room": {func(w *world, p *fakePrimary) {
			p.size = 10 << 30
			w.freeDisk = func() (uint64, error) { return 22<<30 - 1, nil }
		},
			dbreplica.Seeding, dbreplica.ReasonNoRoom, func(w *world, p *fakePrimary) { w.freeDisk = func() (uint64, error) { return 22 << 30, nil } }},
		"no memory": {func(w *world, p *fakePrimary) { w.freeMemory = 512<<20 - 1 }, dbreplica.Seeding, dbreplica.ReasonNoMemory,
			func(w *world, p *fakePrimary) { w.freeMemory = 512 << 20 }},
		"other tables": {func(w *world, p *fakePrimary) { p.others = 1 }, dbreplica.None, dbreplica.ReasonNotInnoDB,
			func(w *world, p *fakePrimary) { p.others = 0 }},
		"a newer server": {func(w *world, p *fakePrimary) { p.version = "8.4.12-log" }, dbreplica.None, dbreplica.ReasonNewerVersion,
			func(w *world, p *fakePrimary) { p.version = "8.4.9" }},
		"writes hang": {func(w *world, p *fakePrimary) { p.full, p.log = true, 1 }, dbreplica.Seeding, dbreplica.ReasonWritesHang,
			func(w *world, p *fakePrimary) { p.full, p.waiting = false, nil }},
		"an option of a plugin, while it is made": {func(w *world, p *fakePrimary) {
			w.initEnds = func() (int, bool, string) { return 1, false, unknown }
		}, dbreplica.None, dbreplica.ReasonUnknownOption, func(w *world, p *fakePrimary) { w.initEnds = nil }},
		"an option of a plugin, at the first start": {func(w *world, p *fakePrimary) { w.badStart = unknown },
			dbreplica.None, dbreplica.ReasonUnknownOption, func(w *world, p *fakePrimary) { w.badStart = "" }},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, p := making(t)
				w.set(func() { c.is(w, p) })
				w.start()
				w.sleep(3 * time.Hour)
				w.is(name, c.state, c.reason)
				if r := w.rec(); r.Seeds != 0 || r.Use != dbreplica.UseFiles || w.clones != 0 || len(w.folders()) != 0 {
					t.Errorf("the record is %+v, %d clones, the folders are %q", r, w.clones, w.folders())
				}
				if p.most > 1 {
					t.Errorf("%d statements waited at a time", p.most)
				}
				w.set(func() { c.over(w, p) })
				w.until("over", 2*time.Hour, w.inOrder)
			})
		})
	}
}

// A primary that refuses to be copied says so while it is tried again.
func TestARefusedCloneSaysSo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := making(t)
		w.set(func() { w.cloneEnds = func(int, *fakeHost) int { return 3870 } })
		w.start()
		w.until("the first try", 5*time.Minute, func() bool { r := w.rec(); return r.Seeds == 1 && !r.Again.IsZero() })
		w.is("refused", dbreplica.Seeding, dbreplica.ReasonCloneRefused)
	})
}

// A switchover does not wait for a seeding, and nothing of one is used after it.
func TestASwitchoverEndsASeedingOfTheRealKind(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := making(t)
		w.set(func() { w.cloneTakes = time.Hour })
		w.start()
		w.until("the clone", 5*time.Minute, func() bool { return w.clones == 1 })
		first := w.folders()
		w.writerStops(none)
		if took, err := w.check(time.Minute); err != nil || took > 2*time.Second {
			t.Errorf("after %v: %v", took, err)
		}
		if r := w.rec(); r.Use != dbreplica.UseFiles || !r.Files || !slices.Equal(first, w.folders()) {
			t.Errorf("the record is %+v, the folders are %q", r, w.folders())
		}
		w.set(func() { w.cloneTakes = time.Second })
		w.goesOn()
		w.until("the replica", 10*time.Minute, w.inOrder)
		if f := w.folders(); len(f) != 1 || f[0] == first[0] {
			t.Errorf("the folders are %q", f)
		}
	})
}

// goesOn is the end of a switchover that did not come about.
func (w *world) goesOn() {
	w.set(func() {
		w.handover = false
		for _, p := range w.primaries {
			p.answer = ""
		}
	})
	w.project(func(cs *ext.ContainerSite) {
		cs.Observed.Status = "running"
		for i := range cs.Observed.Services {
			cs.Observed.Services[i].Checkpoint = ""
		}
	})
}
