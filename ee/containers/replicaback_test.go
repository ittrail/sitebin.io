//go:build ee

package containers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/internal/ext"
)

// ---- the way back to the files ----

func (w *world) switchOff(off bool) {
	w.t.Helper()
	if err := dbreplica.SetSwitchedOff(w.dir, siteA, off); err != nil {
		w.t.Fatal(err)
	}
}

// The writer before still sends while the new one is asked. Those changes nobody
// else has, so the copy with them waits for a person.
func TestWhatTheOldWriterSentWhileTheNewOneIsAsked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := replicated(t)
		was := w.rec()
		w.set(func() {
			w.live("db").disk.slow = true
			last := p.set.highest(uuidOne)
			w.epoch++
			p.server, p.log = uuidTwo, 7
			done := false
			w.statement = func(remote bool, statement string) int {
				if remote && statement == primaryQuestion && !done {
					done = true
					h := w.live("db")
					h.received = union(h.received, plus(gtidSet{}, uuidOne, 1, last+5))
				}
				return 0
			}
		})
		w.sleep(2 * time.Minute)
		if got := w.rec().Epoch; got != was.Epoch {
			t.Errorf("epoch %d, want still %d: the new writer lacks what was received", got, was.Epoch)
		}
		w.set(func() { w.live("db").disk.slow = false })
		w.until("out of use", 20*time.Minute, func() bool { return w.rec().Data != was.Data })
		w.until("away", time.Hour, func() bool { return w.rec().Old == "" })
		if k := w.kept(); len(k) != 1 || !k[0].Waits {
			t.Errorf("kept = %+v, want one that waits for a decision", k)
		}
	})
}

func TestAWaitFromAWrongClockEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := making(t)
		w.set(func() { w.cloneEnds = func(int, *fakeHost) int { return 3862 } })
		w.start()
		w.until("given up", time.Hour, func() bool { return w.rec().Reason == dbreplica.ReasonGaveUp })
		w.stop()
		r := w.rec()
		r.Again = r.Again.AddDate(10, 0, 0)
		if _, err := dbreplica.Save(w.dir, siteA, r); err != nil {
			t.Fatal(err)
		}
		w.set(func() { w.cloneEnds = nil })
		n := w.clones
		w.manager()
		w.start()
		w.sleep(4 * 24 * time.Hour)
		if w.clones != n {
			t.Errorf("%d clones within the wait", w.clones-n)
		}
		// Another start does not begin the wait anew.
		w.stop()
		w.manager()
		w.start()
		w.until("a new copy", 4*24*time.Hour, func() bool { return w.clones == n+1 })
	})
}

func TestGivingUpWaitsForTheFiles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := replicated(t)
		was := w.rec()
		w.set(func() { w.noCopies = true })
		w.switchOff(true)
		w.sleep(2 * time.Hour)
		r := w.rec()
		if w.inUse("without the files", was); r.Exclude || r.Files || r.Old != "" || r.State != dbreplica.Replicating {
			t.Errorf("the record is %+v", r)
		}
		w.commit(p, 2)
		w.sleep(replicaEvery)
		if !w.caughtUp("db", p) {
			t.Error("the replica stands still, and it is what a promotion uses")
		}
		if n := w.asks(); n < 2 || n > 20 {
			t.Errorf("the files were asked for %d times", n)
		}
		w.set(func() { w.noCopies = false })
		w.gaveUp("the files are here", 15*time.Minute)
	})
}

// A copy of files that change is as good as any other of a database that is
// copied as files.
func TestGivingUpTakesAHotCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := replicated(t)
		w.set(func() { p.busy = true })
		w.switchOff(true)
		w.gaveUp("the project runs on", 5*time.Minute)
		w.is("switched off", dbreplica.None, dbreplica.ReasonOff)
	})
}

func TestGivingUpChangesTheStateWithTheUse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := replicated(t)
		was, before := w.rec(), dbreplica.Record{}
		var after *dbreplica.Record
		w.set(func() {
			w.saving = func(r dbreplica.Record) {
				if after == nil && r.Use == dbreplica.UseFiles {
					after = &r
				} else if after == nil {
					before = r
				}
			}
		})
		w.switchOff(true)
		w.until("the files", 5*time.Minute, func() bool { return after != nil })
		if before.Use != dbreplica.UseReplica || before.Exclude || !before.Files || before.State != dbreplica.Replicating {
			t.Errorf("before it the record was %+v", before)
		}
		if r := *after; r.Data != "" || r.Old != was.Data || r.OldSince.IsZero() || r.State != dbreplica.None || r.Reason != dbreplica.ReasonOff || !r.Files || r.Exclude {
			t.Errorf("the write is %+v", r)
		}
	})
}

// Its container is there until the record that names the files lasts.
func TestAReplicaGoesOnUntilItsEndIsRecorded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := replicated(t)
		was, at := w.rec(), false
		w.set(func() {
			w.saving = func(r dbreplica.Record) {
				if r.Use == dbreplica.UseFiles && !at {
					at = true
					w.set(func() { w.saveErr, w.halfSaved = errors.New("no space"), true })
				}
			}
		})
		w.switchOff(true)
		w.until("the write", 5*time.Minute, func() bool { return at })
		w.sleep(5 * time.Minute)
		if on := w.runsOn(); !slices.Equal(on, []string{was.Data}) {
			t.Errorf("the servers run on %q", on)
		}
		w.set(func() { w.saveErr = nil })
		w.gaveUp("saved", 5*time.Minute)
	})
}

func TestAServiceThatComesBackKeepsItsReplica(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := replicated(t)
		was, compose := w.rec(), []byte(nil)
		w.set(func() { w.pause = 5 * time.Minute })
		w.project(func(cs *ext.ContainerSite) {
			compose = cs.Compose
			cs.Compose = []byte("services:\n  web:\n    image: alpine-node-22\n    command: [node, server.js]\n")
		})
		w.until("the first step", time.Minute, func() bool { return !w.rec().Exclude })
		w.project(func(cs *ext.ContainerSite) { cs.Compose = compose })
		w.until("the replica", time.Minute, w.inOrder)
		w.sleep(10 * time.Minute)
		w.inUse("it is back", was)
		w.is("it is back", dbreplica.Replicating, "")
		if w.clones != 1 {
			t.Errorf("%d clones", w.clones)
		}
	})
}

func TestAMovedFolderGetsARecordOfItsOwn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := replicated(t)
		w.project(func(cs *ext.ContainerSite) {
			cs.Compose = []byte(strings.ReplaceAll(string(cs.Compose), "- db:/", "- db2:/"))
			for i, s := range cs.Observed.Services {
				for j, v := range s.Volumes {
					cs.Observed.Services[i].Volumes[j] = strings.Replace(v, "db:/", "db2:/", 1)
				}
			}
		})
		mkdirs(t, w.dir, "sites/"+siteA+"/files/db2")
		w.set(func() { w.primaries[siteA+"/db"].account = dbreplica.Password([]byte(w.secret), siteA, "db2") })
		w.until("a replica of the new folder", 10*time.Minute, func() bool {
			r, _ := w.recOf(siteA, "db2")
			return r.Use == dbreplica.UseReplica && r.Exclude && r.State == dbreplica.Replicating
		})
		if r, _ := w.recOf(siteA, "db2"); r.Old != "" || r.Service != "db" {
			t.Errorf("its record is %+v", r)
		}
		w.until("the former one", 3*time.Hour, func() bool { _, ok := w.recOf(siteA, "db"); return !ok })
	})
}

// ---- how often ----

func TestBackOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := making(t)
		var at []time.Time
		w.set(func() {
			w.cloneEnds = func(int, *fakeHost) int { at = append(at, time.Now()); return 3862 }
		})
		w.start()
		w.sleep(5*time.Hour + 30*time.Minute)
		if len(at) < 6 || len(at) > 8 {
			t.Fatalf("%d tries", len(at))
		}
		near := func(what string, got, want time.Duration) {
			if got < want || got > want+3*time.Minute {
				t.Errorf("%s: %v, want about %v", what, got, want)
			}
		}
		near("the second", at[1].Sub(at[0]), time.Minute)
		near("the third", at[2].Sub(at[1]), 10*time.Minute)
		for i := 3; i < len(at); i++ {
			near(fmt.Sprint(i), at[i].Sub(at[i-1]), time.Hour)
		}
		w.is("so often", dbreplica.None, dbreplica.ReasonGaveUp)
		if r := w.rec(); r.Seeds != len(at) || !r.Files || r.Use != dbreplica.UseFiles {
			t.Errorf("the record is %+v after %d tries", r, len(at))
		}

		// Another project, or another writer, may fare better.
		for what, change := range map[string]func(){
			"the compose file": func() {
				w.project(func(cs *ext.ContainerSite) { cs.Compose = append(cs.Compose, "# changed\n"...) })
			},
			"the writer": func() { w.set(func() { w.epoch++ }) },
		} {
			n := len(at)
			change()
			w.sleep(2 * time.Minute)
			if len(at) < n+1 || w.rec().Seeds > 2 {
				t.Errorf("%s has changed: %d tries more, the record is %+v", what, len(at)-n, w.rec())
			}
			w.sleep(20 * time.Minute)
		}
	})
}

func TestThreeFailuresEndInFiles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := replicated(t)
		w.set(func() { w.cloneEnds = func(int, *fakeHost) int { return 3862 } })
		was := w.rec()
		w.sleep(25 * time.Hour) // its loss is none of the failures
		w.reset(p)
		w.until("the second try", 20*time.Minute, func() bool { return w.clones == 3 })
		w.inUse("two failures", was)
		w.is("two failures", dbreplica.Broken, dbreplica.ReasonDiverged)
		w.gaveUp("the third", 30*time.Minute)
		w.is("the third", dbreplica.None, dbreplica.ReasonGaveUp)
		if w.clones != 4 {
			t.Errorf("%d clones", w.clones)
		}
		w.set(func() { w.cloneEnds = nil })
		w.until("the next hour", 2*time.Hour, w.inOrder)
		if n := w.rec().Seeds; n != 3 {
			t.Errorf("%d failures right after a success", n)
		}
		w.sleep(23 * time.Hour)
		if n := w.rec().Seeds; n != 3 {
			t.Errorf("%d failures before the day is over", n)
		}
		w.sleep(2 * time.Hour)
		if n := w.rec().Seeds; n != 0 {
			t.Errorf("%d failures after a day", n)
		}
	})
}

// A job that empties the primary each night breaks each replica. It is copied as
// files then, and not cloned each night.
func TestNightlyLossesEndInFiles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := replicated(t)
		w.sleep(20 * time.Hour)
		for night := range 5 {
			w.reset(p)
			w.sleep(24 * time.Hour)
			if r := w.rec(); night < 2 && r.Use != dbreplica.UseReplica {
				t.Errorf("night %d: the record is %+v", night, r)
			}
		}
		w.is("days later", dbreplica.None, dbreplica.ReasonGaveUp)
		if n := w.clones; n > 4 {
			t.Errorf("%d clones", n)
		}
		w.set(func() { w.stop() })
		n := w.clones
		w.manager()
		w.start()
		w.sleep(time.Hour)
		if w.clones > n+1 {
			t.Errorf("%d clones after a restart", w.clones-n)
		}
	})
}

// oddEngine is the world's Engine with one thing wrong.
type oddEngine struct {
	*world
	stuckOn string // a container on this copy cannot be removed
	hang    bool   // a list of the containers is never answered
}

func (o *oddEngine) ContainerRemove(ctx context.Context, id string) error {
	o.mu.Lock()
	_, h := o.find(id)
	bad := h != nil && o.stuckOn != "" && h.disk.name == o.stuckOn
	o.mu.Unlock()
	if bad {
		return &engineError{500, "device or resource busy"}
	}
	return o.world.ContainerRemove(ctx, id)
}

func (o *oddEngine) ContainerList(ctx context.Context, labels ...string) ([]ContainerSummary, error) {
	o.mu.Lock()
	hang := o.hang
	o.mu.Unlock()
	if hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return o.world.ContainerList(ctx, labels...)
}

// Each clone reads all of the primary, and keeps every other database waiting.
func TestACloneThatLeadsNowhereCounts(t *testing.T) {
	odd := func(w *world) *oddEngine {
		w.stop()
		w.manager()
		o := &oddEngine{world: w}
		w.m.eng = o
		return o
	}
	for name, c := range map[string]struct {
		do   func(w *world, p *fakePrimary)
		most int // clones in a day
	}{
		"the primary takes no mark": {func(w *world, p *fakePrimary) { w.readOnly(); w.start() }, 0},
		"it takes none after the clone": {func(w *world, p *fakePrimary) {
			w.set(func() {
				w.statement = func(remote bool, statement string) int {
					if m := markRe.FindStringSubmatch(statement); remote && m != nil && m[2] != "1" {
						return 1290
					}
					return 0
				}
			})
			w.start()
		}, 9},
		"the old container stays": {func(w *world, p *fakePrimary) {
			w.start()
			w.until("the replica", 5*time.Minute, w.inOrder)
			w.sleep(replicaEvery)
			odd(w).stuckOn = w.rec().Data
			w.start()
			w.reset(p)
		}, 9},
		"the record that names it cannot be saved": {func(w *world, p *fakePrimary) {
			w.set(func() {
				w.saving = func(r dbreplica.Record) {
					w.set(func() {
						if w.saveErr = nil; r.Data != "" {
							w.saveErr = errors.New("no space")
						}
					})
				}
			})
			w.start()
		}, 40},
		"Sitebin ends in each": {func(w *world, p *fakePrimary) {
			w.set(func() { w.cloneTakes = 5 * time.Hour })
			w.start()
			for range 24 * 4 {
				w.sleep(15 * time.Minute)
				w.mu.Lock()
				runs := len(w.hosts) > 0
				w.mu.Unlock()
				if runs {
					w.restart()
				}
			}
		}, 40},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, p := making(t)
				c.do(w, p)
				w.sleep(24 * time.Hour)
				if w.clones > c.most {
					t.Errorf("%d clones", w.clones)
				}
				if r := w.rec(); c.most > 0 && r.Seeds < maxSeeds {
					t.Errorf("%d clones, and the record is %+v", w.clones, r)
				}
			})
		})
	}
}

// Whatever ends a clone, it was one.
func TestACloneThatIsCutCounts(t *testing.T) {
	for name, cut := range map[string]func(w *world){
		"by the end of Sitebin": func(w *world) { w.restart() },
		"by a switchover": func(w *world) {
			w.writerStops(none)
			if took, err := w.check(time.Minute); err != nil {
				w.t.Fatalf("after %v: %v", took, err)
			}
			w.goesOn()
		},
		"by its owner": func(w *world) {
			w.project(func(cs *ext.ContainerSite) { cs.Enabled = false })
			w.sleep(2 * replicaEvery)
			w.project(func(cs *ext.ContainerSite) { cs.Enabled = true })
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, _ := making(t)
				w.set(func() { w.cloneTakes = 5 * time.Hour })
				w.start()
				for n := 1; n <= maxSeeds; n++ {
					w.until("a clone", 15*time.Minute, func() bool { return w.clones == n })
					w.sleep(time.Minute)
					cut(w)
				}
				w.sleep(30 * time.Minute)
				if r := w.rec(); w.clones != maxSeeds || r.Seeds != maxSeeds || r.Reason != dbreplica.ReasonGaveUp {
					t.Errorf("%d clones, the record is %+v", w.clones, r)
				}
				w.set(func() { w.cloneTakes = time.Second })
				w.until("the replica", 2*time.Hour, w.inOrder)
			})
		})
	}
}

func TestTheWaitHoldsOverARestart(t *testing.T) {
	t.Run("after failures", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w, _ := making(t)
			w.set(func() { w.cloneEnds = func(int, *fakeHost) int { return 3862 } })
			w.start()
			for range 5 * 12 {
				w.sleep(5 * time.Minute)
				w.restart()
			}
			if w.clones < 6 || w.clones > 8 {
				t.Errorf("%d clones in five hours", w.clones)
			}
			w.is("so often", dbreplica.None, dbreplica.ReasonGaveUp)
		})
	})
	t.Run("after losses", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w, p := replicated(t)
			for range 3 {
				w.sleep(20 * time.Hour)
				w.reset(p)
			}
			w.sleep(2 * time.Hour)
			n := w.clones
			for range 5 {
				w.restart()
				w.sleep(24 * time.Hour)
			}
			if w.clones != n {
				t.Errorf("%d clones within the week", w.clones-n)
			}
			w.sleep(2 * 24 * time.Hour)
			if w.clones != n+1 {
				t.Errorf("%d clones after the week", w.clones-n)
			}
		})
	})
	for name, change := range map[string]func(w *world){
		"another project meanwhile": func(w *world) {
			w.project(func(cs *ext.ContainerSite) { cs.Compose = append(cs.Compose, "# changed\n"...) })
		},
		"another writer meanwhile": func(w *world) { w.set(func() { w.epoch++ }) },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, _ := making(t)
				w.set(func() { w.cloneEnds = func(int, *fakeHost) int { return 3862 } })
				w.start()
				w.until("given up", time.Hour, func() bool { return w.rec().Reason == dbreplica.ReasonGaveUp })
				w.stop()
				w.set(func() { w.cloneEnds = nil })
				change(w)
				w.manager()
				w.start()
				w.until("the replica", 2*time.Minute, w.inOrder)
			})
		})
	}
	t.Run("switched off and on", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w, _ := making(t)
			w.set(func() { w.cloneEnds = func(int, *fakeHost) int { return 3862 } })
			w.start()
			w.until("given up", time.Hour, func() bool { return w.rec().Reason == dbreplica.ReasonGaveUp })
			w.set(func() { w.cloneEnds = nil })
			w.switchOff(true)
			w.until("off", 2*time.Minute, func() bool { return w.rec().Reason == dbreplica.ReasonOff })
			w.switchOff(false)
			w.until("the replica", 2*time.Minute, w.inOrder)
		})
	})
}

// ---- the operator's wish ----

func TestTheOperatorHasItTriedAgain(t *testing.T) {
	retry := func(t *testing.T, w *world) {
		if err := dbreplica.SetRetry(w.dir, siteA); err != nil {
			t.Fatal(err)
		}
	}
	asked := func(t *testing.T, w *world) bool {
		is, err := dbreplica.RetryAsked(w.dir, siteA)
		if err != nil {
			t.Error(err)
		}
		return is
	}
	t.Run("given up", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w, _ := making(t)
			w.set(func() { w.cloneEnds = func(int, *fakeHost) int { return 3862 } })
			w.start()
			w.until("given up", time.Hour, func() bool { return w.rec().Reason == dbreplica.ReasonGaveUp })
			w.set(func() { w.cloneEnds = nil })
			retry(t, w)
			w.until("a replica", 2*time.Minute, w.inOrder)
			if asked(t, w) || w.rec().Seeds != 0 {
				t.Errorf("the note is there: %v, the record is %+v", asked(t, w), w.rec())
			}
		})
	})
	t.Run("killed for memory", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w, _ := making(t)
			w.set(func() { w.initEnds = func() (int, bool, string) { return 137, true, "" } })
			w.start()
			w.until("given up", time.Hour, func() bool { return w.rec().LimitMB > 0 })
			w.set(func() { w.initEnds = nil })
			retry(t, w)
			w.until("a replica", 2*time.Minute, w.inOrder)
		})
	})
	t.Run("in order", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w, _ := replicated(t)
			was := w.rec()
			retry(t, w)
			w.sleep(time.Minute)
			if w.inUse("in order", was); asked(t, w) || w.clones != 1 || !w.inOrder() {
				t.Errorf("the note is there: %v, %d clones, the record is %+v", asked(t, w), w.clones, w.rec())
			}
		})
	})
	t.Run("the record cannot be saved", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w, _ := making(t)
			w.set(func() { w.cloneEnds = func(int, *fakeHost) int { return 3862 } })
			w.start()
			w.until("given up", time.Hour, func() bool { return w.rec().Reason == dbreplica.ReasonGaveUp })
			w.set(func() { w.cloneEnds, w.saveErr = nil, errors.New("no space") })
			retry(t, w)
			w.sleep(5 * time.Minute)
			if !asked(t, w) {
				t.Error("the note is gone, and nothing was done")
			}
			w.set(func() { w.saveErr = nil })
			w.until("a replica", 2*time.Minute, w.inOrder)
			if w.sleep(replicaEvery); asked(t, w) {
				t.Error("the note stays")
			}
		})
	})
}

// ---- what no record names ----

// leftover is a container of a replica that nobody looks after, with its network.
func (w *world) leftover(node, site, folder, data string) (name string) {
	w.t.Helper()
	name = replicaName(site, "db", node)
	labels := map[string]string{labelReplica: "true", labelNode: node, labelSite: site, labelService: "db", labelFolder: folder}
	ctx := context.Background()
	if err := w.fake.NetworkCreate(ctx, name, true, labels, nil); err != nil {
		w.t.Fatal(err)
	}
	mkdirs(w.t, w.dir, dbreplica.DataPath(site, folder, data))
	body := CreateBody{Labels: labels}
	body.HostConfig.NetworkMode = name
	body.HostConfig.Mounts = []Mount{{Type: "bind", Source: "/srv/data/" + dbreplica.DataPath(site, folder, data), Target: "/var/lib/mysql"}}
	if _, err := w.ContainerCreate(ctx, name, body); err != nil {
		w.t.Fatal(err)
	}
	return name
}

// damage puts text in the place of a record.
func (w *world) damage(site, folder, text string) {
	w.t.Helper()
	mkdirs(w.t, w.dir, dbreplica.Dir+"/"+site+"/"+folder)
	if err := os.WriteFile(filepath.Join(w.dir, filepath.FromSlash(dbreplica.Dir), site, folder, "state.json"), []byte(text), 0o600); err != nil {
		w.t.Fatal(err)
	}
	w.set(func() { delete(w.survivors, site+"/"+folder) })
}

func (w *world) thereIs(name string) (container, network bool) {
	ok, err := w.fake.NetworkExists(context.Background(), name)
	if err != nil {
		w.t.Fatal(err)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	_, h := w.find(name)
	return h != nil, ok
}

func TestOrphansOfAnotherNodeStay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := making(t)
		const other = "zzzzzzzzzzzzzzzz"
		theirs := w.leftover(other, siteB, "db", "d-0000000a")
		ours := w.leftover(replicaNode, siteB, "db", "d-0000000b")
		w.start()
		w.until("the replica", 5*time.Minute, w.inOrder)
		if c, n := w.thereIs(theirs); !c || !n {
			t.Errorf("of the other node: container %v, network %v", c, n)
		}
		if c, n := w.thereIs(ours); c || n {
			t.Errorf("of this node: container %v, network %v", c, n)
		}
		late := w.leftover(replicaNode, siteB, "db", "d-0000000c")
		w.sleep(sweepEvery + time.Minute)
		if c, n := w.thereIs(late); c || n {
			t.Errorf("an hour later: container %v, network %v", c, n)
		}
	})
}

func TestAnOrphanGoesOnlyAfterASafeSave(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := replicated(t)
		w.stop()
		was := w.rec()
		mkdirs(t, w.dir, dbreplica.DataPath(siteA, "db", "d-0000000a"))
		w.set(func() { w.saveErr, w.halfSaved = errors.New("the disk is slow to say"), true })
		w.manager()
		w.start()
		w.sleep(3 * sweepEvery)
		if f := w.folders(); !slices.Equal(f, sorted("d-0000000a", was.Data)) {
			t.Errorf("nobody knows whether the record lasts, and the folders are %q", f)
		}
		w.set(func() { w.saveErr = nil })
		w.sleep(sweepEvery + time.Minute)
		if f := w.folders(); !slices.Equal(f, []string{was.Data}) {
			t.Errorf("the folders are %q", f)
		}
	})
}

// Nothing is taken for left over that nobody can judge.
func TestWhatCannotBeReadIsNoOrphan(t *testing.T) {
	for name, is := range map[string]func(w *world){
		"a record says nothing": func(w *world) { w.damage(siteB, "db", "{") },
		"another database's":    func(w *world) { w.damage(siteB, "other", "{") },
		"the site is not known": func(w *world) { w.set(func() { w.unknown[siteB] = errors.New("not gone over yet") }) },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, _ := making(t)
				left := w.leftover(replicaNode, siteB, "db", "d-0000000b")
				is(w)
				w.start()
				w.sleep(3 * sweepEvery)
				if c, n := w.thereIs(left); !c || !n || !there(w.path(siteB, "db", "d-0000000b")) {
					t.Errorf("container %v, network %v, folder %v", c, n, there(w.path(siteB, "db", "d-0000000b")))
				}
			})
		})
	}
}

// What a seeding left goes with the first round that finds it, not only when all
// is looked through.
func TestASeedingThatNobodyWantsLeavesNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := making(t)
		w.set(func() { w.cloneTakes = time.Hour })
		w.start()
		w.until("the clone", 5*time.Minute, func() bool { return w.clones == 1 })
		w.switchOff(true)
		w.sleep(2 * replicaEvery)
		w.mu.Lock()
		n := len(w.hosts)
		w.mu.Unlock()
		if f := w.folders(); n != 0 || len(f) != 0 || w.hasNetwork("db") {
			t.Errorf("%d containers, the folders are %q", n, f)
		}
	})
}

// A node's replicas are turned off and on again, by the setting or with the
// containers. At each moment one complete copy is what the database would start from:
// the replica until the files are here, and the files until a new replica has caught
// up. One that was not given up yet goes on.
func TestReplicasTurnedOffAndOnAgain(t *testing.T) {
	turn := func(w *world, off bool) {
		w.stop()
		w.manager()
		w.m.cfg.Off = off
		w.start()
	}
	for name, tc := range map[string]struct {
		off    func(t *testing.T, w *world)
		copied bool
	}{
		"the setting, until the files are here": {func(t *testing.T, w *world) { turn(w, true) }, true},
		"the setting, for a moment":             {func(t *testing.T, w *world) { w.set(func() { w.noCopies = true }); turn(w, true) }, false},
		"containers, until the files are here": {func(t *testing.T, w *world) {
			w.stop()
			files := filepath.Join(w.dir, "sites", siteA, "files", "db")
			if err := errors.Join(dbreplica.LeaveNothingOut(w.dir), os.MkdirAll(files, 0o755), dbreplica.NoteCopied(w.dir, siteA, []string{"db"}, nil)); err != nil {
				t.Fatal(err)
			}
		}, true},
		"containers, for a moment": {func(t *testing.T, w *world) {
			w.stop()
			if err := dbreplica.LeaveNothingOut(w.dir); err != nil {
				t.Fatal(err)
			}
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, p := replicated(t)
				was := w.rec()
				tc.off(t, w)
				w.sleep(10 * time.Minute)
				if r := w.rec(); tc.copied && (r.Use != dbreplica.UseFiles || !r.Files || r.Exclude) || !tc.copied && (r.Use != dbreplica.UseReplica || r.Data != was.Data || r.Exclude) {
					t.Fatalf("turned off: %+v", r)
				}
				w.commit(p, 3)
				w.set(func() { w.noCopies = false })
				turn(w, false)
				w.until("a replica again", 30*time.Minute, func() bool { return w.inOrder() && w.caughtUp("db", p) })
				if r := w.rec(); (r.Data == was.Data) == tc.copied || r.Files {
					t.Errorf("turned on again: %+v, before %+v", r, was)
				}
				w.until("nothing left of the way", time.Hour, func() bool { return w.rec().Old == "" })
				w.sound("at the end")
			})
		})
	}
}
