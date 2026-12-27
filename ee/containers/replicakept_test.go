//go:build ee

package containers

import (
	"errors"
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

const ownSet = "SELECT @@GLOBAL.gtid_executed"

// deaf has a copy's server not say what it has.
func (w *world) deaf() {
	w.set(func() {
		w.statement = func(remote bool, statement string) int {
			if !remote && statement == ownSet {
				return 1105
			}
			return 0
		}
	})
}

// loseLog has the primary without the log that the replica needs next, until it is
// noticed.
func (w *world) loseLog() {
	w.set(func() { w.receiveEnds = 13114; w.cutLocked() })
	w.until("the replica is broken", 5*time.Minute, func() bool { return w.rec().Reason == dbreplica.ReasonLogPurged })
	w.set(func() { w.receiveEnds = 0 })
}

// anotherWriter has another node's server in the primary's place, which lacks the
// last of its transactions.
func (w *world) anotherWriter(p *fakePrimary) {
	w.set(func() {
		w.cutLocked()
		last := p.set.highest(uuidOne)
		p.set = plus(gtidSet{}, uuidOne, 1, last-1)
		p.server, p.log, w.epoch = uuidTwo, 7, w.epoch+1
	})
}

// What becomes of a copy whose place another one takes, or the files.
func TestACopyThatGoesOutOfUse(t *testing.T) {
	const (
		goes = iota
		short
		waits
	)
	for name, c := range map[string]struct {
		again func(w *world, p *fakePrimary) // the replica is made anew,
		back  func(w *world, p *fakePrimary) // or given up
		want  int
		set   bool // what it has is noted
	}{
		"the primary lacks nothing": {
			again: func(w *world, p *fakePrimary) { w.loseLog() },
			back:  func(w *world, p *fakePrimary) {},
			want:  goes,
		},
		"it cannot be asked, and nothing speaks against it": {
			again: func(w *world, p *fakePrimary) { w.deaf(); w.loseLog() },
			back:  func(w *world, p *fakePrimary) { w.deaf() },
			want:  goes,
		},
		"the primary was reset under the same writer": {
			again: func(w *world, p *fakePrimary) { w.reset(p) },
			back:  func(w *world, p *fakePrimary) { w.reset(p) },
			want:  short, set: true,
		},
		"another writer lacks something": {
			again: func(w *world, p *fakePrimary) { w.anotherWriter(p) },
			back:  func(w *world, p *fakePrimary) { w.anotherWriter(p) },
			want:  waits, set: true,
		},
		"it cannot be asked after a check that failed": {
			again: func(w *world, p *fakePrimary) { w.deaf(); w.reset(p) },
			back:  func(w *world, p *fakePrimary) { w.deaf(); w.reset(p); w.sleep(replicaEvery) },
			want:  waits,
		},
		"it cannot be asked after a change of the writer": {
			again: func(w *world, p *fakePrimary) { w.deaf(); w.anotherWriter(p) },
			back: func(w *world, p *fakePrimary) {
				w.deaf()
				w.set(func() { w.epoch++; p.answer = dbreplica.ReasonNoConnection; w.cutLocked() })
			},
			want: waits,
		},
	} {
		check := func(t *testing.T, w *world, was dbreplica.Record, after time.Duration, cause func()) {
			var at time.Time
			w.set(func() {
				w.saving = func(r dbreplica.Record) {
					if r.Old == was.Data {
						at = r.OldSince
					}
				}
			})
			cause()
			w.until("out of use", 10*time.Minute, func() bool { return !at.IsZero() })
			if c.want == goes && after > 0 {
				w.sleep(after - 2*time.Minute)
				if !there(w.path(siteA, "db", was.Data)) || w.rec().Old != was.Data {
					t.Errorf("it is gone too early; the record is %+v", w.rec())
				}
			}
			w.until("put away", 5*time.Minute, func() bool { return w.rec().Old == "" })
			w.sleep(time.Minute)
			if there(w.path(siteA, "db", was.Data)) {
				t.Error("it is still there under its old name")
			}
			all := w.kept()
			if c.want == goes {
				if len(all) != 0 {
					t.Errorf("kept is %+v", all)
				}
				return
			}
			if len(all) != 1 {
				t.Fatalf("kept is %+v", all)
			}
			k := all[0]
			if k.Data() != was.Data || k.Waits != (c.want == waits) || k.Why != dbreplica.ReasonReplaced || !k.Since.Equal(at) || (k.Set != "") != c.set {
				t.Errorf("kept is %+v, and it went out of use at %v", k, at)
			}
			if !there(filepath.Join(w.path(siteA, "db", was.Data), "..", k.Name, madeOf)) {
				t.Error("it is not whole")
			}
		}
		t.Run(name+", seeding again", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, p := replicated(t)
				was := w.rec()
				check(t, w, was, 0, func() { c.again(w, p) })
				if w.sleep(time.Minute); !w.inOrder() {
					t.Errorf("the record is %+v", w.rec())
				}
			})
		})
		t.Run(name+", giving up", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, p := replicated(t)
				was := w.rec()
				check(t, w, was, outAfterGivingUp, func() { c.back(w, p); w.switchOff(true) })
				w.gaveUp("in the end", time.Minute)
			})
		})
	}
}

// A database that was filled before its transactions had numbers, or emptied of
// them since, has them all in no set. Only the marks have a number.
func TestACopyWithMarksOnlySaysNothing(t *testing.T) {
	another := func(w *world, p *fakePrimary) {
		w.set(func() { // it begins with an empty database
			w.cutLocked()
			p.set, p.server, p.log = gtidSet{}, uuidTwo, 2
			w.epoch++
		})
	}
	for name, c := range map[string]struct {
		change func(w *world, p *fakePrimary)
		off    bool
		waits  bool
	}{
		"another writer, seeding again":        {another, false, true},
		"another writer, giving up":            {another, true, true},
		"a reset under the same writer":        {func(w *world, p *fakePrimary) { w.set(func() { w.cutLocked(); p.set = gtidSet{} }) }, false, true},
		"nothing speaks against it":            {func(w *world, p *fakePrimary) { w.loseLog() }, false, false},
		"nothing speaks against it, giving up": {func(w *world, p *fakePrimary) {}, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, p := making(t)
				w.set(func() { p.set = gtidSet{} })
				w.start()
				w.until("the replica", 5*time.Minute, w.inOrder)
				w.sleep(replicaEvery)
				was := w.rec()
				c.change(w, p)
				w.switchOff(c.off)
				w.until("out of use", 10*time.Minute, func() bool { return w.rec().Data != was.Data })
				w.sleep(2 * keptEvery)
				all := w.kept()
				if w.rec().Old != "" || c.waits != (len(all) == 1) || c.waits && (all[0].Data() != was.Data || !all[0].Waits) {
					t.Errorf("kept is %+v, the record is %+v", all, w.rec())
				}
			})
		})
	}
}

// What a replica received is in its relay log, also before it is applied.
func TestWhatWasReceivedIsInTheCopy(t *testing.T) {
	const status = "SHOW REPLICA STATUS"
	// behind has it receive five changes that it does not apply.
	behind := func(w *world, p *fakePrimary) (last uint64) {
		w.set(func() { w.live("db").disk.slow = true; last = p.set.highest(uuidOne); w.commitLocked(p, 5) })
		w.sleep(time.Second)
		return last
	}
	// another has a server that lacks them in the primary's place.
	another := func(w *world, p *fakePrimary, last uint64) {
		w.set(func() {
			w.cutLocked()
			had := gtidSet{}
			for at, rs := range p.set {
				if dbreplica.IsMark(at.uuid) {
					had[at] = rs
				}
			}
			p.set, p.server, p.log, w.epoch = plus(had, uuidOne, 1, last), uuidTwo, 7, w.epoch+1
		})
	}
	for name, c := range map[string]struct {
		do    func(w *world, p *fakePrimary)
		off   bool
		kept  bool
		noSet bool
	}{
		"applied after the first check against another writer": {do: func(w *world, p *fakePrimary) {
			another(w, p, behind(w, p))
			w.sleep(5 * replicaEvery)
			if r := w.rec(); r.Epoch == w.m.cfg.Epoch() || r.State != dbreplica.Replicating {
				w.t.Errorf("the primary lacks what is still to be applied, and the record is %+v", r)
			}
			w.set(func() { w.live("db").disk.slow = false })
		}, kept: true},
		"not applied, another writer": {do: func(w *world, p *fakePrimary) {
			another(w, p, behind(w, p))
			w.sleep(replicaEvery)
		}, off: true, kept: true},
		"not applied, a reset under the same writer": {do: func(w *world, p *fakePrimary) { behind(w, p); w.reset(p) }, kept: true},
		"not applied, the same writer":               {do: func(w *world, p *fakePrimary) { behind(w, p) }, off: true},
		"it does not say what it received": {do: func(w *world, p *fakePrimary) {
			w.set(func() {
				w.statement = func(remote bool, statement string) int {
					if !remote && statement == status {
						return 1105
					}
					return 0
				}
			})
		}, off: true, kept: true, noSet: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, p := replicated(t)
				was := w.rec()
				c.do(w, p)
				w.switchOff(c.off)
				w.until("out of use", 20*time.Minute, func() bool { return w.rec().Data != was.Data })
				w.sleep(2 * keptEvery)
				all := w.kept()
				if w.rec().Old != "" || len(all) != map[bool]int{true: 1}[c.kept] {
					t.Fatalf("kept is %+v, the record is %+v", all, w.rec())
				}
				if !c.kept {
					return
				}
				set, _ := parseGTIDs(all[0].Set)
				if all[0].Data() != was.Data || !all[0].Waits || c.noSet != (all[0].Set == "") || !c.noSet && !set.holds(uuidOne, 25) {
					t.Errorf("kept is %+v", all)
				}
			})
		})
	}
}

// A copy that was given up stays for an hour where it is. When something else
// needs its place in the record it is put aside, and not removed.
func TestACopyInItsHourIsInNobodysWay(t *testing.T) {
	again := func(w *world) (first dbreplica.Record) {
		first = w.rec()
		w.switchOff(true)
		w.gaveUp("first", 10*time.Minute)
		w.switchOff(false)
		w.until("again", 10*time.Minute, w.inOrder)
		w.sleep(time.Minute)
		if w.rec().Old != first.Data {
			w.t.Fatalf("the record is %+v", w.rec())
		}
		return first
	}
	aside := func(w *world, first dbreplica.Record) {
		w.t.Helper()
		all := w.kept()
		if i := slices.IndexFunc(all, func(k dbreplica.Kept) bool { return k.Data() == first.Data }); i < 0 || all[i].Waits ||
			!there(filepath.Join(filepath.Dir(w.path(siteA, "db", first.Data)), all[i].Name, madeOf)) {
			w.t.Errorf("the first was %s, and kept is %+v", first.Data, all)
		}
	}
	files := func(w *world) func() bool { return func() bool { return w.rec().Use == dbreplica.UseFiles } }
	for name, fn := range map[string]func(t *testing.T, w *world, p *fakePrimary){
		"giving up again": func(t *testing.T, w *world, p *fakePrimary) {
			first := again(w)
			w.switchOff(true)
			w.until("the files", time.Minute, files(w))
			aside(w, first)
		},
		"a switchover": func(t *testing.T, w *world, p *fakePrimary) {
			first := again(w)
			w.writerStops(none)
			if took, err := w.check(2 * time.Minute); err != nil || took > 10*time.Second {
				t.Errorf("after %v: %v", took, err)
			}
			aside(w, first)
		},
		"a switchover after replica off": func(t *testing.T, w *world, p *fakePrimary) {
			first := again(w)
			w.switchOff(true)
			w.writerStops(none)
			if took, err := w.check(2 * time.Minute); err != nil || took > 10*time.Second {
				t.Errorf("after %v: %v", took, err)
			}
			aside(w, first)
		},
		"a second switchover": func(t *testing.T, w *world, p *fakePrimary) {
			first := w.rec()
			w.writerStops(none)
			if took, err := w.check(2 * time.Minute); err != nil {
				t.Fatalf("after %v: %v", took, err)
			}
			w.goesOn()
			w.until("again", 30*time.Minute, w.inOrder)
			w.sleep(5 * time.Minute)
			w.writerStops(none)
			if took, err := w.check(2 * time.Minute); err != nil || took > 10*time.Second {
				t.Errorf("after %v: %v", took, err)
			}
			aside(w, first)
		},
		"a new replica that breaks": func(t *testing.T, w *world, p *fakePrimary) {
			first := again(w)
			second := w.rec()
			w.loseLog()
			w.until("a third", 15*time.Minute, func() bool { return w.inOrder() && w.rec().Data != second.Data })
			aside(w, first)
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, p := replicated(t)
				fn(t, w, p)
			})
		})
	}
}

// An Engine that takes a question and never answers does not keep the database.
func TestAnEngineThatNeverAnswersIsNotWaitedFor(t *testing.T) {
	for _, damaged := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			w, _ := replicated(t)
			w.stop()
			w.manager()
			odd := &oddEngine{world: w}
			w.m.eng = odd
			w.start()
			w.sleep(time.Minute)
			if damaged {
				w.set(func() { odd.hang = true })
				w.damage(siteA, "db", "{")
			} else {
				w.set(func() {
					w.saving = func(r dbreplica.Record) {
						if r.Use == dbreplica.UseFiles {
							w.set(func() { odd.hang = true })
						}
					}
				})
			}
			w.switchOff(true)
			w.sleep(20 * time.Minute)
			w.set(func() { odd.hang, w.saving = false, nil })
			w.until("the end", 2*replicaEngineWait, func() bool {
				r, ok, err := dbreplica.Load(w.dir, siteA, "db")
				return err == nil && ok && r.Files && r.Use == dbreplica.UseFiles && len(w.runsOn()) == 0
			})
		})
	}
}

// What looks for leftovers may be there before the database's own round is.
func TestASweepLeavesTheFilesToTheRound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := making(t)
		at := false
		w.atStep(2, func(dbreplica.Record) {
			at = true
			w.set(func() { w.saveErr, w.halfSaved = errors.New("slow"), true })
		})
		w.start()
		w.until("the second write", 5*time.Minute, func() bool { return at })
		w.stop()
		w.set(func() { w.saveErr, w.saving = nil, nil })
		w.manager()
		w.m.setup(w.t.Context())
		w.m.copies.sweep(w.t.Context())
		w.start()
		w.until("the files are gone", 10*time.Minute, func() bool { return !there(filepath.Join(w.dir, "sites", siteA, "files", "db")) })
	})
}

// keep puts a copy beside the ones of siteA's db.
func (w *world) keep(data string, size int, k dbreplica.Kept) string {
	w.t.Helper()
	mkdirs(w.t, w.dir, dbreplica.DataPath(siteA, "db", data))
	if err := os.WriteFile(filepath.Join(w.path(siteA, "db", data), madeOf), make([]byte, size), 0o600); err != nil {
		w.t.Fatal(err)
	}
	if err := dbreplica.Keep(w.dir, siteA, "db", data, k); err != nil {
		w.t.Fatal(err)
	}
	return "kept-" + k.Since.UTC().Format("20060102") + "-" + strings.TrimPrefix(data, "d-")
}

func (w *world) keptNames() (out []string) {
	for _, k := range w.kept() {
		out = append(out, k.Name)
	}
	return sorted(out...)
}

func TestAKeptCopyIsComparedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := making(t)
		since := time.Now().Add(-48 * time.Hour).UTC()
		mark := dbreplica.NewMark()
		k := dbreplica.Kept{Why: dbreplica.ReasonOlderVersion, Waits: true, Since: since, Set: uuidOne + ":1-20," + uuidTwo + ":1," + mark + ":1-7"}
		w.keep("d-0000000a", 1, k)
		k.Set = ""
		w.keep("d-0000000b", 1, k)
		k.Set = mark + ":1-7" // nobody knows what was in it before
		w.keep("d-0000000c", 1, k)
		w.start()
		w.until("the replica", 5*time.Minute, w.inOrder)
		w.sleep(3 * keptEvery)
		for _, k := range w.kept() {
			if !k.Waits {
				t.Errorf("%s waits no longer, and the primary lacks something", k.Name)
			}
		}
		w.set(func() { p.set = plus(p.set, uuidTwo, 1, 1) })
		w.sleep(keptEvery + time.Minute)
		for _, k := range w.kept() {
			if k.Waits != (k.Data() != "d-0000000a") {
				t.Errorf("the primary has everything of the first, nobody knows of the others: %+v", k)
			}
		}
	})
}

func TestAComparisonLeavesTheDate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := making(t)
		since := time.Now().Add(-5 * 24 * time.Hour).UTC()
		k := dbreplica.Kept{Why: dbreplica.ReasonReplaced, Waits: true, Since: since, Set: uuidOne + ":1-20", Told: since.Add(time.Hour)}
		w.keep("d-0000000a", 1, k)
		w.start()
		w.until("compared", 5*time.Minute, func() bool { return !w.kept()[0].Waits })
		k.Folder, k.Name, k.Waits = "db", w.kept()[0].Name, false
		if got := w.kept()[0]; got != k {
			t.Errorf("the note is %+v, want %+v", got, k)
		}
	})
}

func TestOfTheCopiesOfAFewDaysTheNewestStays(t *testing.T) {
	for _, locked := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			w, _ := making(t)
			now, all := time.Now().UTC(), []string(nil)
			for i, data := range []string{"d-0000000a", "d-0000000b", "d-0000000c"} {
				all = append(all, w.keep(data, 1, dbreplica.Kept{Why: dbreplica.ReasonReplaced, Since: now.Add(time.Duration(i-3) * time.Hour)}))
			}
			old := now.Add(-5 * 24 * time.Hour)
			waiting := w.keep("d-0000000d", 1, dbreplica.Kept{Why: dbreplica.ReasonReplaced, Waits: true, Since: old})
			held := w.keep("d-0000000e", 1, dbreplica.Kept{Why: dbreplica.ReasonReplaced, Since: old, Stay: dbreplica.ReasonInUse})
			w.project(func(cs *ext.ContainerSite) { cs.Locked = locked })
			w.start()
			w.sleep(time.Hour)
			want := sorted(all[2], waiting, held)
			if locked {
				want = sorted(append(all, waiting, held)...)
			}
			if got := w.keptNames(); !slices.Equal(got, want) {
				t.Errorf("locked %v: kept are %q, want %q", locked, got, want)
			}
		})
	}
}

func TestOnlyCopiesWithADayMakeRoom(t *testing.T) {
	for name, c := range map[string]struct {
		waits bool
		size  int
		goes  bool
	}{
		"a few days":             {false, 4096, true},
		"a decision":             {true, 4096, false},
		"it would not be enough": {false, 10, false},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, p := making(t)
				kept := w.keep("d-0000000a", c.size, dbreplica.Kept{Why: dbreplica.ReasonReplaced, Waits: c.waits, Since: time.Now().UTC()})
				at := filepath.Join(filepath.Dir(w.path(siteA, "db", "d-0000000a")), kept)
				w.set(func() {
					w.freeDisk = func() (uint64, error) {
						free := 2*p.size + seedSpare
						if there(at) {
							free -= 1000
						}
						return free, nil
					}
				})
				w.start()
				w.sleep(time.Hour)
				if c.goes != w.inOrder() || c.goes == there(at) {
					t.Errorf("the copy is there: %v, the record is %+v", there(at), w.rec())
				}
				if !c.goes {
					w.is(name, dbreplica.Seeding, dbreplica.ReasonNoRoom)
				}
			})
		})
	}
	synctest.Test(t, func(t *testing.T) { // a replica that is in use does not become a better one by it
		w, p := replicated(t)
		was := w.rec()
		w.set(func() { w.freeDisk = func() (uint64, error) { return seedSpare, nil } })
		w.reset(p)
		w.sleep(time.Hour)
		w.is("no room for another one", dbreplica.Broken, dbreplica.ReasonNoRoom)
		w.inUse("no room for another one", was)
	})
}

func TestAReplacedCopyIsNoOrphanAfterACrash(t *testing.T) {
	keep := func(w *world, r dbreplica.Record) error {
		return dbreplica.Keep(w.dir, siteA, "db", r.Old, dbreplica.Kept{Why: dbreplica.ReasonReplaced, Since: r.OldSince, Waits: true})
	}
	for name, step := range map[string]func(w *world, r dbreplica.Record) error{
		"right after the write": func(*world, dbreplica.Record) error { return nil },
		"after the note": func(w *world, r dbreplica.Record) error {
			_, err := dbreplica.NoteKept(w.dir, siteA, "db", r.Old, dbreplica.Kept{Why: dbreplica.ReasonReplaced, Since: r.OldSince, Waits: true})
			return err
		},
		"after the rename": keep,
		"after its record": func(w *world, r dbreplica.Record) error {
			w.change(func(r *dbreplica.Record) { r.Old, r.OldSince = "", time.Time{} })
			return keep(w, r)
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, p := replicated(t)
				was, at := w.rec(), false
				w.set(func() {
					w.saving = func(r dbreplica.Record) {
						if at {
							w.crashNow()
						}
						at = at || r.Data != was.Data
					}
				})
				w.reset(p)
				w.until("the write", 10*time.Minute, func() bool { return w.rec().Data != was.Data })
				w.stop()
				r := w.rec()
				if name != "right after the write" && w.kept() != nil {
					t.Fatalf("kept already: %+v", w.kept())
				}
				if r.Old != was.Data {
					t.Fatalf("the record is %+v", r)
				}
				if len(w.kept()) == 0 {
					if err := step(w, r); err != nil {
						t.Fatal(err)
					}
				}
				w.set(func() { w.saveErr, w.saving = nil, nil })
				w.manager()
				w.start()
				w.sleep(2 * sweepEvery)
				all := w.kept()
				if len(all) != 1 || all[0].Data() != was.Data || !all[0].Waits || !all[0].Since.Equal(r.OldSince) ||
					!there(filepath.Join(filepath.Dir(w.path(siteA, "db", was.Data)), all[0].Name, madeOf)) {
					t.Errorf("kept is %+v", all)
				}
				if now := w.rec(); now.Old != "" || now.Data != r.Data || !slices.Equal(w.folders(), []string{r.Data}) || !w.inOrder() {
					t.Errorf("the record is %+v, the folders are %q", now, w.folders())
				}
			})
		})
	}
}

// What another start of this node took out of use is put away before anything
// else begins, with the reason of that time.
func TestAFormerReplicasContainerGoesFirst(t *testing.T) {
	const (
		goes = iota
		waits
		silent // its server does not run, and a start would drop what it received
	)
	for _, want := range []int{goes, waits, silent} {
		synctest.Test(t, func(t *testing.T) {
			w, p := replicated(t)
			w.stop()
			was := w.rec()
			switch want {
			case waits:
				w.reset(p)
			case silent:
				w.set(func() { w.endLocked(w.live("db"), 0, false) })
			}
			starts := w.host("db").starts
			former := w.host("db")
			since := time.Now().UTC().Truncate(time.Second)
			mkdirs(t, w.dir, "sites/"+siteA+"/files/db")
			w.change(func(r *dbreplica.Record) {
				*r = dbreplica.Record{Folder: "db", Service: "db", Files: true, State: dbreplica.None, Reason: dbreplica.ReasonOlderVersion, Old: was.Data, OldSince: since}
			})
			w.set(func() {
				w.created = func(n *fakeHost) {
					for _, h := range w.hosts {
						if h != n && h.disk.name == was.Data {
							t.Errorf("%s is made while there is %s on the former copy", n.name, h.name)
						}
					}
					if former != nil && former.starts != starts {
						t.Error("the former server was started")
					}
				}
			})
			w.manager()
			w.start()
			w.until("another replica", 10*time.Minute, w.inOrder)
			if w.sleep(2 * time.Hour); w.rec().Old != "" {
				t.Errorf("the record is %+v", w.rec())
			}
			all := w.kept()
			if want == goes && len(all) != 0 || want != goes && (len(all) != 1 || all[0].Why != dbreplica.ReasonOlderVersion || !all[0].Waits ||
				(all[0].Set == "") != (want == silent) || !all[0].Since.Equal(since)) {
				t.Errorf("case %d: kept is %+v", want, all)
			}
		})
	}
	synctest.Test(t, func(t *testing.T) { // nobody wants a replica now, and the reason of that time stays
		w, p := replicated(t)
		w.stop()
		was := w.rec()
		w.reset(p)
		mkdirs(t, w.dir, "sites/"+siteA+"/files/db")
		w.change(func(r *dbreplica.Record) {
			*r = dbreplica.Record{Folder: "db", Service: "db", Files: true, State: dbreplica.None, Reason: dbreplica.ReasonInterrupted, Old: was.Data, OldSince: time.Now().UTC()}
		})
		w.switchOff(true)
		w.set(func() { // the copy is not asked before the second round
			w.statement = func(remote bool, statement string) int {
				if !remote && statement == ownSet && w.clones == 1 {
					w.clones++
					return 1105
				}
				return 0
			}
		})
		w.manager()
		w.start()
		w.until("switched off", 10*time.Minute, func() bool { return w.rec().Reason == dbreplica.ReasonOff })
		if all := w.kept(); len(all) != 1 || all[0].Why != dbreplica.ReasonInterrupted || all[0].Set == "" || len(w.runsOn()) != 0 {
			t.Errorf("kept is %+v, the servers run on %q", all, w.runsOn())
		}
	})
	synctest.Test(t, func(t *testing.T) { // a take-over that was cut left an empty file in its place
		w, _ := making(t)
		mkdirs(t, w.dir, dbreplica.Dir+"/"+siteA+"/db")
		if err := os.WriteFile(w.path(siteA, "db", "d-0000000a"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		w.change(func(r *dbreplica.Record) {
			*r = dbreplica.Record{Folder: "db", Service: "db", Files: true, State: dbreplica.None, Reason: dbreplica.ReasonInterrupted, Old: "d-0000000a", OldSince: time.Now().UTC()}
		})
		w.start()
		w.until("a replica", 10*time.Minute, w.inOrder)
		if w.sleep(time.Minute); w.rec().Old != "" || there(w.path(siteA, "db", "d-0000000a")) || len(w.kept()) != 0 {
			t.Errorf("the record is %+v, kept is %+v", w.rec(), w.kept())
		}
	})
}

// A second copy goes out of use while nobody knows yet what becomes of the first.
func TestNoCopyIsForgottenWhileAnotherIsPutAway(t *testing.T) {
	for name, next := range map[string]func(w *world, p *fakePrimary){
		"seeding again": func(w *world, p *fakePrimary) { w.reset(p) },
		"giving up":     func(w *world, p *fakePrimary) { w.switchOff(true) },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w, p := replicated(t)
				first, second := w.rec().Data, ""
				if name == "seeding again" {
					w.sleep(replicaSettled + time.Hour) // so the next copies are made soon
				}
				w.deaf()
				w.reset(p)
				w.until("the second copy", 10*time.Minute, func() bool { second = w.rec().Data; return second != first })
				if w.rec().Old != first {
					t.Fatalf("the record is %+v", w.rec())
				}
				w.set(func() { w.saving = nil })
				next(w, p)
				w.sleep(3 * sweepEvery)
				all := w.kept()
				if i := slices.IndexFunc(all, func(k dbreplica.Kept) bool { return k.Data() == first }); i < 0 || !all[i].Waits {
					t.Errorf("the first is %s, the second %s, and kept is %+v", first, second, all)
				}
				if i := slices.IndexFunc(all, func(k dbreplica.Kept) bool { return k.Data() == second }); (i >= 0) != (name == "seeding again") {
					t.Errorf("the first is %s, the second %s, and kept is %+v", first, second, all)
				}
				if w.rec().Old != "" {
					t.Errorf("the record is %+v", w.rec())
				}
			})
		})
	}
}

// Nobody sends anything to a primary in which a statement waits, also not to ask
// what a copy may be removed for.
func TestAFullDiskOfTheWritersIsNotAskedAboutCopies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, p := replicated(t)
		was := w.rec()
		w.anotherWriter(p)
		w.set(func() { p.full, p.waiting = true, append(p.waiting, "the application's") })
		w.sleep(2 * time.Minute)
		w.switchOff(true)
		w.until("the files", 10*time.Minute, func() bool { return w.rec().Use == dbreplica.UseFiles })
		w.sleep(2 * outAfterGivingUp)
		if p.most > 2 {
			t.Errorf("%d statements waited at a time", p.most)
		}
		if all := w.kept(); len(all) != 1 || all[0].Data() != was.Data || !all[0].Waits || all[0].Set == "" {
			t.Errorf("kept is %+v", all)
		}
	})
}

// ---- a record that says nothing ----

func TestTheSwitchIsAWayOutOfADamagedRecord(t *testing.T) {
	const text = `{"folder":"db","service":"db","state":"from-another-version"}`
	record := func(w *world, name string) string {
		return filepath.Join(filepath.Dir(w.path(siteA, "db", "d-0000000a")), name)
	}
	damaged := func(t *testing.T, off bool) (*world, dbreplica.Record) {
		w, _ := replicated(t)
		w.stop()
		was := w.rec()
		w.damage(siteA, "db", text)
		mkdirs(t, w.dir, dbreplica.DataPath(siteA, "db", "d-0000000a"))
		w.switchOff(off)
		w.hush()
		w.manager()
		return w, was
	}
	back := func(t *testing.T, w *world, was dbreplica.Record) {
		t.Helper()
		w.until("the files", 10*time.Minute, func() bool { r, ok, err := dbreplica.Load(w.dir, siteA, "db"); return err == nil && ok && r.Files })
		w.sleep(replicaEvery)
		w.is("the files", dbreplica.None, dbreplica.ReasonOff)
		if r := w.rec(); r.Use != dbreplica.UseFiles || r.Exclude || r.Data != "" || r.Old != "" || r.Service != "db" || w.asks() == 0 {
			t.Errorf("the record is %+v, the files were asked for %d times", r, w.asks())
		}
		if w.host("db") != nil || w.hasNetwork("db") {
			t.Error("its container or its network is left")
		}
		aside, err := dbreplica.ListAside(w.dir, siteA, "db")
		if err != nil || len(aside) != 1 || w.status("db").Aside != aside[0] {
			t.Fatalf("set aside are %q, %v; the status says %q", aside, err, w.status("db").Aside)
		}
		if b, err := os.ReadFile(record(w, aside[0])); err != nil || string(b) != text {
			t.Errorf("the record set aside is %q, %v", b, err)
		}
		w.sleep(2 * sweepEvery)
		all := w.kept()
		if len(all) != 2 || len(w.folders()) != 0 {
			t.Fatalf("kept is %+v, the folders are %q", all, w.folders())
		}
		for _, k := range all {
			if !k.Waits || k.Why != dbreplica.ReasonRecordSetAside || k.Since.IsZero() {
				t.Errorf("kept is %+v", k)
			}
		}
	}
	t.Run("switched off", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w, was := damaged(t, true)
			w.start()
			back(t, w, was)
			if i := slices.IndexFunc(w.kept(), func(k dbreplica.Kept) bool { return k.Data() == was.Data }); i < 0 || w.kept()[i].Set == "" {
				t.Errorf("what the copy that ran has is not noted: %+v", w.kept())
			}
		})
	})
	stays := func(t *testing.T, w *world, was dbreplica.Record, what string) {
		t.Helper()
		w.start()
		w.sleep(2 * sweepEvery)
		if on := w.runsOn(); !slices.Equal(on, []string{was.Data}) || !slices.Equal(w.folders(), sorted("d-0000000a", was.Data)) || len(w.kept()) != 0 || w.asks() != 0 {
			t.Errorf("%s: the servers run on %q, the folders are %q, kept is %+v, %d copies asked for", what, on, w.folders(), w.kept(), w.asks())
		}
		w.is(what, dbreplica.Waiting, dbreplica.ReasonUnreadable)
	}
	t.Run("not switched off", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w, was := damaged(t, false)
			stays(t, w, was, "not switched off")
		})
	})
	t.Run("the disk cannot be read", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w, was := damaged(t, true)
			if err := errors.Join(os.Remove(record(w, "state.json")), os.Mkdir(record(w, "state.json"), 0o700)); err != nil {
				t.Fatal(err)
			}
			stays(t, w, was, "the disk cannot be read")
		})
	})
	t.Run("cut", func(t *testing.T) {
		k := dbreplica.Kept{Why: dbreplica.ReasonRecordSetAside, Waits: true, Since: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)}
		steps := []func(w *world, was dbreplica.Record) error{
			func(w *world, was dbreplica.Record) error {
				w.m.setup(w.t.Context())
				return w.m.removeContainersOf(w.t.Context(), siteA, "db")
			},
			func(w *world, was dbreplica.Record) error { return dbreplica.Keep(w.dir, siteA, "db", "d-0000000a", k) },
			func(w *world, was dbreplica.Record) error { return dbreplica.Keep(w.dir, siteA, "db", was.Data, k) },
			func(w *world, was dbreplica.Record) error {
				_, err := dbreplica.SetAside(w.dir, siteA, "db")
				return err
			},
		}
		for n := range steps {
			synctest.Test(t, func(t *testing.T) {
				w, was := damaged(t, true)
				for _, step := range steps[:n+1] {
					if err := step(w, was); err != nil {
						t.Fatal(err)
					}
				}
				w.start()
				back(t, w, was)
			})
		}
		synctest.Test(t, func(t *testing.T) { // the new record is in place, and a power loss undoes that
			w, was := damaged(t, true)
			at := false
			w.set(func() {
				w.saving = func(dbreplica.Record) {
					at = true
					w.set(func() { w.saveErr, w.halfSaved = errors.New("no power"), true })
				}
			})
			w.start()
			w.until("the new record", 5*time.Minute, func() bool { return at })
			w.stop()
			w.damage(siteA, "db", text)
			w.set(func() { w.saveErr, w.saving = nil, nil })
			w.manager()
			w.start()
			back(t, w, was)
		})
	})
}
