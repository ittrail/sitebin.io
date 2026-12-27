//go:build ee

package containers

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/internal/ext"
)

// What a replica had received and not applied is in its server's relay log alone,
// and goes when that server ends. So nobody ends it that still runs, before the
// hour is over, and what is gone all the same is said to the site's owner.

const mayLack = "the database db may lack the last changes of the node it ran on before"

// messageHas requires a part of what the site's owner reads, "" for no message.
func (n *writer) messageHas(part string) {
	n.t.Helper()
	if msg := n.sites.get(siteA).Observed.Message; !strings.Contains(msg, part) || part == "" && msg != "" {
		n.t.Errorf("the site says %q, want %q", msg, part)
	}
}

// refuses has the replicas' servers answer statements with an error: every one, or
// the one that is named.
func (n *writer) refuses(statement string, code int) {
	n.set(func() {
		n.statement = func(remote bool, s string) int {
			if !remote && (statement == "" || s == statement) {
				return code
			}
			return 0
		}
	})
}

// A statement that fails says nothing against a server that runs.
func TestAFailedStatementGivesNothingUp(t *testing.T) {
	for name, c := range map[string]struct {
		statement string
		code      int
		minutes   time.Duration
	}{
		"every one":                 {"", 1040, 12},
		"every one, for long":       {"", 1040, 50},
		"the end of the receiving":  {"STOP REPLICA IO_THREAD", 1114, 20},
		"the look at it":            {replicaQuestion, 1205, 20},
		"the list of the events":    {eventsQuery, 1205, 5},
		"the end of the old writer": {resetReplica, 1205, 5},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n, data := aTakeOver(t, dbreplica.Record{Exclude: true}, someEvents)
				n.refuses(c.statement, c.code)
				n.run()
				n.waits(c.minutes * time.Minute)
				n.noStarts(siteA, "while the server refuses")
				n.replicaHosts(siteA, func(h *fakeHost) {
					if h.starts != 1 || !h.state.Running {
						t.Errorf("the server was started %d times, and runs: %v", h.starts, h.state.Running)
					}
				})
				n.set(func() { n.statement = nil })
				n.untilIt("the start", 2*time.Minute, func() bool { return n.runs(siteA) })
				n.tookOver(siteA, data, 20)
				n.messageHas("")
				if on, _ := n.eventsIn(data); len(on) == 0 {
					t.Error("no event runs")
				}
			})
		})
	}
}

// The wait has its limits all the same, and what is given up then is named: by its
// number, when it was ever read.
func TestAServerThatNeverAnswersIsGivenUp(t *testing.T) {
	for name, c := range map[string]struct {
		change func(n *writer, data string)
		says   string
	}{
		"it refuses everything":               {func(n *writer, _ string) { n.refuses("", 1040) }, mayLack},
		"it hangs":                            {func(n *writer, _ string) { n.replicaHosts(siteA, func(h *fakeHost) { h.full = true }) }, mayLack},
		"it goes on receiving":                {func(n *writer, data string) { n.refuses("STOP REPLICA IO_THREAD", 1114); n.slow(data) }, "lacks the last 5 transactions"},
		"it does not say which events it has": {func(n *writer, _ string) { n.refuses(eventsQuery, 1146) }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n, data := aTakeOver(t, dbreplica.Record{Exclude: true}, someEvents)
				c.change(n, data)
				n.set(func() { n.projects.channels = c.says == mayLack }) // nobody could tell it to forget
				n.run()
				n.untilIt("the start", receivedWithin+2*answersWithin, func() bool { return n.runs(siteA) })
				if s := n.startsOf(siteA, "db"); len(s) != 1 || s[0].data != data {
					t.Errorf("the starts are %+v", s)
				}
				n.messageHas(c.says)
			})
		})
	}
}

func (n *writer) slow(data string) { n.set(func() { n.disks[data].slow = true }) }

// The server ends at the first thing that it is asked to do: the number is on the
// disk by then.
func TestAServerThatEndsAtTheFirstStatementNamesWhatIsMissing(t *testing.T) {
	for _, st := range []string{"STOP REPLICA IO_THREAD", oneAtATime} {
		for _, all := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, and Sitebin with it %v", st, all), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					n, data := aTakeOver(t, dbreplica.Record{Exclude: true, State: dbreplica.Waiting, Reason: dbreplica.ReasonMemoryLimit, LimitMB: 512})
					n.slow(data)
					done := false
					n.set(func() {
						n.statement = func(remote bool, s string) int {
							if remote || s != st || done {
								return 0
							}
							done = true
							for _, h := range n.hosts {
								n.endLocked(h, 137, true)
							}
							if all {
								n.down = errCut
							}
							return 2013
						}
					})
					n.run()
					n.untilIt("the end", 5*time.Minute, func() bool { n.mu.Lock(); defer n.mu.Unlock(); return done })
					if all {
						n.end()
						n.set(func() { n.down = nil })
						n.restart()
					}
					n.untilIt("the start", 10*time.Minute, func() bool { return n.runs(siteA) })
					n.tookOver(siteA, data, 15)
					n.messageHas("the database db lacks the last 5 transactions")
				})
			})
		}
	}
}

// The relay log was gone before anybody read it. After a planned switch it had
// nothing that the database lacks, unless the node was not asked.
func TestAReplicaThatHadEndedMayLackChanges(t *testing.T) {
	const notAsked = epochSwitchover + " that nobody asked the replicas for"
	for kind, says := range map[string]string{epochPromote: mayLack, epochRestore: mayLack, epochSwitchover: "", notAsked: mayLack} {
		for _, gone := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, its container is gone %v", kind, gone), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					n, data := aTakeOver(t, dbreplica.Record{Exclude: true})
					kind := kind
					if kind == notAsked {
						kind = epochSwitchover
						if err := dbreplica.SetNote(n.dir, siteA, "db", dbreplica.NoteNotApplied, dbreplica.LacksUnknown); err != nil {
							t.Fatal(err)
						}
					}
					n.set(func() { n.kind, n.disks[data].relay = kind, nil })
					n.ends(siteA, false)
					if gone {
						n.replicaHosts(siteA, func(h *fakeHost) { n.removeLocked(h) })
					}
					n.run()
					n.untilIt("the start", 5*time.Minute, func() bool { return n.runs(siteA) })
					n.tookOver(siteA, data, 15)
					n.messageHas(says)
				})
			})
		}
	}
}

// A replica that had everything after its server's last start has received nothing
// since: an idle database is not said to lack anything.
func TestAnIdleReplicaLacksNothing(t *testing.T) {
	for _, tc := range []struct {
		seen time.Duration // after the server's start
		says string
	}{{time.Hour, ""}, {-time.Minute, mayLack}} {
		t.Run(tc.seen.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newWriter(t, epochPromote)
				n.add(siteA, oneDatabase)
				n.holds("sites/"+siteA+"/files/db", "files")
				data := n.replica(siteA, dbreplica.Record{Exclude: true}, 20, 20)
				n.set(func() { n.disks[data].relay = nil })
				n.ends(siteA, false)
				var id string
				n.replicaHosts(siteA, func(h *fakeHost) { id = h.id })
				if err := n.world.ContainerStart(t.Context(), id); err != nil {
					t.Fatal(err)
				}
				started := time.Now()
				time.Sleep(2 * time.Hour)
				r, _ := n.recordOf(siteA, "db")
				r.LastSeen = started.Add(tc.seen).UTC().Truncate(time.Second)
				n.save(siteA, r)
				n.run()
				n.untilIt("the start", 5*time.Minute, func() bool { return n.runs(siteA) })
				n.tookOver(siteA, data, 20)
				n.messageHas(tc.says)
			})
		})
	}
}

// All it had received was applied, and the server ends at the first statement.
func TestAServerThatEndsWithEverythingAppliedLacksNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newWriter(t, epochPromote)
		n.add(siteA, oneDatabase)
		n.holds("sites/"+siteA+"/files/db", "files")
		data := n.replica(siteA, dbreplica.Record{Exclude: true}, 20, 20)
		n.set(func() {
			done := false
			n.statement = func(remote bool, s string) int {
				if remote || done || s != "STOP REPLICA IO_THREAD" {
					return 0
				}
				done = true
				for _, h := range n.hosts {
					n.endLocked(h, 137, false)
				}
				return 2013
			}
		})
		n.run()
		n.untilIt("the start", 10*time.Minute, func() bool { return n.runs(siteA) })
		n.tookOver(siteA, data, 20)
		n.messageHas("")
	})
}

// The owner can make a folder with the mark's name in the database's folder.
func TestAFolderInTheMarksPlace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, data := aTakeOver(t, dbreplica.Record{Exclude: true})
		p := filepath.Join(n.dir, filepath.FromSlash(dbreplica.DataPath(siteA, "db", data)), dbreplica.TakeOverMark)
		if err := errors.Join(os.Mkdir(p, 0o700), os.WriteFile(filepath.Join(p, "x"), nil, 0o600)); err != nil {
			t.Fatal(err)
		}
		n.run()
		n.untilIt("the start", 10*time.Minute, func() bool { return n.runs(siteA) })
		n.tookOver(siteA, data, 20)
	})
}

// Everything was applied, and then the server ended.
func TestAServerThatEndsWithNothingLeftLacksNothing(t *testing.T) {
	for _, step := range []string{"received", "reset"} {
		t.Run("after "+step, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n, data := aTakeOver(t, dbreplica.Record{Exclude: true})
				cut, on := n.cutAt(step)
				n.run()
				n.untilIt("the cut", 5*time.Minute, cut)
				n.end()
				n.ends(siteA, false)
				on()
				n.restart()
				n.untilIt("the start", 5*time.Minute, func() bool { return n.runs(siteA) })
				n.tookOver(siteA, data, 20)
				n.messageHas("")
				if note, there, err := dbreplica.ReadNote(n.dir, siteA, "db", dbreplica.NoteNotApplied); there || err != nil {
					t.Errorf("a note is left: %q, %v", note, err)
				}
			})
		})
	}
}

// Servers that take a connection and never answer.
func TestHangingServersHoldUpNoOther(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newWriter(t, epochPromote)
		for i := range takeOverSlots {
			n.add(siteNo(i), oneDatabase)
			n.replica(siteNo(i), dbreplica.Record{Exclude: true}, 15, 20)
			n.replicaHosts(siteNo(i), func(h *fakeHost) { h.full = true })
		}
		n.run()
		n.waits(5 * time.Second) // each of them has a slot
		n.add(siteA, oneDatabase)
		n.replica(siteA, dbreplica.Record{Exclude: true}, 15, 20)
		n.untilIt("the healthy one", 3*time.Minute, func() bool { return n.runs(siteA) })
		n.set(func() {
			for _, h := range n.hosts {
				h.full = false
			}
		})
		for i := range takeOverSlots {
			n.untilIt("one that answers again", 5*time.Minute, func() bool { return n.runs(siteNo(i)) })
			if s := n.startsOf(siteNo(i), "db"); len(s) != 1 || s[0].set.String() != uuidOne+":1-20" {
				t.Errorf("%s: %+v", siteNo(i), s)
			}
		}
	})
}

// Another copy is asked for while a replica is on its way into the site's folder.
// What that had received is applied first, since nobody else has it, and no server
// runs on a folder that is moved.
func TestUseWaitsForTheReplicaBefore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, copy := aKeptCopy(t)
		data := n.replica(siteA, dbreplica.Record{Exclude: true}, 15, 20)
		n.slow(data)
		n.step = func(what string) error {
			n.replicaHosts(siteA, func(h *fakeHost) {
				if h.state.Running && standingAt(n.mgr.copiesDir(siteA, "db"), h.disk.name) != standsFolder {
					t.Errorf("after %q a server runs on %s, which was moved", what, h.disk.name)
				}
			})
			return nil
		}
		n.asks(siteA, copy)
		n.run()
		n.waits(20 * time.Minute)
		n.noStarts(siteA, "while the replica before applies what it has")
		if n.mgr.standing(siteA, "db") != standsFolder || n.kepts(siteA, "db")[keptData].Name != copy {
			t.Error("the copy was moved")
		}
		n.message("it", siteA, takingOverMessage)
		n.set(func() { n.disks[data].slow = false })
		n.untilIt("the start", 5*time.Minute, func() bool { return n.runs(siteA) })
		if s := n.startsOf(siteA, "db"); len(s) != 1 || s[0].data != keptData {
			t.Errorf("the starts are %+v", s)
		}
		k := n.kepts(siteA, "db")[data]
		if k.Lacks != "" || !k.Waits {
			t.Errorf("the replica is kept as %+v", k)
		}

		// And back.
		n.waits(3 * time.Minute)
		n.asks(siteA, k.Name)
		n.untilIt("the second start", 10*time.Minute, func() bool { return len(n.startsOf(siteA, "db")) == 2 && n.runs(siteA) })
		if s := n.startsOf(siteA, "db")[1]; s.data != data || s.set.String() != uuidOne+":1-20" {
			t.Errorf("the second start is %+v", s)
		}
		n.messageHas("")
	})
}

// What was given up is written down at the copy that lacks it, and its owner reads
// it when that is in use.
func TestAKeptCopySaysWhatItLacks(t *testing.T) {
	for name, c := range map[string]struct {
		before      func(n *writer, data string)
		during      func(n *writer)
		lacks, says string
	}{
		"its server ended in the wait": {(*writer).slow, func(n *writer) { n.ends(siteA, false) }, "5 0", "the database db lacks the last 5 transactions"},
		"it had ended before":          {func(n *writer, _ string) { n.ends(siteA, false) }, func(*writer) {}, "unknown 0", mayLack},
	} {
		for _, step := range []string{"", "stopped", "use: record", "use: copy", "use: request", "taking"} {
			if step == "taking" { // the server ends before anybody asked it
				c.lacks, c.says = "unknown 0", mayLack
			}
			t.Run(name+", a cut after "+step, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					n, copy := aKeptCopy(t)
					data := n.replica(siteA, dbreplica.Record{Exclude: true}, 15, 20)
					c.before(n, data)
					n.asks(siteA, copy)
					if step != "" {
						cut, on := n.cutAt(step)
						n.run()
						n.waits(2 * time.Minute)
						c.during(n)
						n.untilIt("the cut", 5*time.Minute, cut)
						n.end()
						on()
						n.restart()
					} else {
						n.run()
						n.waits(2 * time.Minute)
						c.during(n)
					}
					n.untilIt("the start", 5*time.Minute, func() bool { return n.runs(siteA) })
					n.messageHas(mayLack) // the copy that was asked for had not applied everything either
					k := n.kepts(siteA, "db")[data]
					if k.Lacks != c.lacks {
						t.Errorf("the replica is kept as %+v", k)
					}
					n.waits(3 * time.Minute)
					n.asks(siteA, k.Name)
					n.untilIt("the second start", 10*time.Minute, func() bool { return len(n.startsOf(siteA, "db")) == 2 && n.runs(siteA) })
					if s := n.startsOf(siteA, "db")[1]; s.data != data {
						t.Errorf("the second start is %+v", s)
					}
					n.messageHas(c.says)
				})
			})
		}
	}
}

// The project was never started after its take-over, so nobody has read what its
// database lacks when another copy takes its place.
func TestWhatNobodyHasReadGoesWithTheDatabase(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, copy := aKeptCopy(t)
		data := n.replica(siteA, dbreplica.Record{Exclude: true}, 15, 20)
		n.slow(data)
		n.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Enabled = false })
		n.run()
		n.waits(2 * time.Minute)
		n.ends(siteA, false)
		n.untilIt("the end of the record", 5*time.Minute, func() bool { _, ok := n.recordOf(siteA, "db"); return !ok })
		n.asks(siteA, copy)
		n.untilIt("the other copy", 5*time.Minute, func() bool { return n.databaseIn(siteA, "db") == keptData })
		n.waits(time.Minute)
		if k := n.kepts(siteA, "db")[data]; k.Lacks != "5 0" {
			t.Errorf("it is kept as %+v", k)
		}
	})
}

// A site that runs no containers any more waits for nothing. Its copy says so.
func TestACopyOfASiteWithoutContainersSaysWhatItMayLack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, data := aTakeOver(t, dbreplica.Record{Exclude: true})
		n.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Container = false })
		n.run()
		n.untilIt("the end of the record", 2*time.Minute, func() bool { _, ok := n.recordOf(siteA, "db"); return !ok })
		if k := n.kepts(siteA, "db")[data]; k.Lacks != "unknown 0" {
			t.Errorf("the replica is kept as %+v", k)
		}
	})
}
