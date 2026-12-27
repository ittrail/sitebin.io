//go:build ee

package containers

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/internal/ext"
)

const oddEvent = "it`s\n; DROP DATABASE app -- "

// someEvents are what a primary runs: nightly and weekly, whose definer has every
// character that matters in a statement. The other two are off there.
func someEvents(p *fakePrimary) {
	p.events = []fakeEvent{
		{schema: "app", name: "nightly", definer: "root@%", status: "ENABLED"},
		{schema: "a`b.c", name: "week'ly \\ \"x\"", definer: "o'n`e@\\@10.0.0.%", status: "ENABLED"},
		{schema: "app", name: "paused", definer: "root@%", status: "REPLICA_SIDE_DISABLED"},
		{schema: "app", name: oddEvent, definer: "root@%", status: "REPLICA_SIDE_DISABLED"},
	}
}

var someOff = []string{dbreplica.EventName("app", "paused"), dbreplica.EventName("app", oddEvent)}

// eventsIn are the names of the events that run in a database, and off of the ones
// a replica has switched off.
func (n *writer) eventsIn(data string) (on, off []string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, e := range n.disks[data].events {
		switch e.status {
		case "ENABLED":
			on = append(on, e.name)
		case "REPLICA_SIDE_DISABLED":
			off = append(off, e.name)
		}
	}
	return on, off
}

func (n *writer) onlyTheirsRun(when, data string) {
	n.t.Helper()
	if on, off := n.eventsIn(data); !slices.Equal(on, []string{"nightly", "week'ly \\ \"x\""}) || !slices.Equal(off, []string{"paused", oddEvent}) {
		n.t.Errorf("%s: %q run, and %q are off", when, on, off)
	}
}

func (n *writer) notesOf(id string) []string { return n.sites.get(id).Observed.Notes }

// waitingEvents reports whether the statements for them are still to be run.
func (n *writer) waitingEvents(id string) bool {
	n.t.Helper()
	_, there, err := dbreplica.ReadEvents(n.dir, id, "db")
	if err != nil {
		n.t.Fatal(err)
	}
	return there
}

func TestEventsSurviveACut(t *testing.T) {
	for _, step := range takeOverSteps {
		for _, what := range []string{"nothing else", "the container is gone", "the container and the file are gone"} {
			t.Run("after "+step+", "+what, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					n, data := aTakeOver(t, dbreplica.Record{Exclude: true, EventsOff: someOff}, someEvents)
					cut, on := n.cutAt(step)
					n.run()
					n.untilIt("the cut", 5*time.Minute, cut)
					n.end()
					if what != "nothing else" {
						n.replicaHosts(siteA, func(h *fakeHost) { n.endLocked(h, 137, false); n.removeLocked(h) })
					}
					again := what == "the container and the file are gone" && slices.Index(takeOverSteps, step) < slices.Index(takeOverSteps, "containers")
					if again {
						if err := dbreplica.RemoveEvents(n.dir, siteA, "db"); err != nil {
							t.Fatal(err)
						}
					}
					on()
					n.restart()
					n.untilIt("the start", 6*time.Minute, func() bool { return n.runs(siteA) })
					n.onlyTheirsRun("after the start", data)
				})
			})
		}
	}
}

// Until the server has said which events run, each start gets the statements: the
// first one may have ended before it came to them.
func TestTheOrdinaryInitFileDoesNotOverwriteTheEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, data := aTakeOver(t, dbreplica.Record{Exclude: true, EventsOff: someOff}, someEvents)
		n.set(func() { n.projects.mute = true })
		n.run()
		n.untilIt("the start", 2*time.Minute, func() bool { return n.runs(siteA) })
		n.waits(5 * time.Minute)
		if !n.waitingEvents(siteA) {
			t.Fatal("the statements went, and nobody has seen that they worked")
		}
		n.set(func() { // as if the server had ended over them
			n.disks[data].events = asReplicated(n.primaries[siteA+"/db"].events)
			n.projects.mute = false
		})
		n.sites.update(siteA, func(cs *ext.ContainerSite) { cs.RestartSeq++ })
		n.untilIt("the second start", 2*time.Minute, func() bool { return len(n.startsOf(siteA, "db")) == 2 && n.runs(siteA) })
		n.onlyTheirsRun("after the second start", data)
		n.waits(3 * time.Minute)
		if n.waitingEvents(siteA) {
			t.Error("the statements are run again at the next start")
		}
	})
}

// After that the events are their owner's again: neither a restart by the Engine
// nor one of the project switches one on.
func TestEventsAreSwitchedOnOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, data := aTakeOver(t, dbreplica.Record{Exclude: true, EventsOff: someOff}, someEvents)
		n.run()
		n.untilIt("the start", 2*time.Minute, func() bool { return n.runs(siteA) })
		n.untilIt("the end of the statements", 3*time.Minute, func() bool { return !n.waitingEvents(siteA) })
		n.set(func() { n.disks[data].events[0].status = "DISABLED" })
		n.set(func() {
			for _, h := range n.hosts {
				n.endLocked(h, 1, false)
				if err := n.startProject(h); err != nil {
					t.Error(err)
				}
				n.fake.setState(h.name, "running")
			}
		})
		n.sites.update(siteA, func(cs *ext.ContainerSite) { cs.RestartSeq++ })
		n.untilIt("another start", 2*time.Minute, func() bool { return len(n.startsOf(siteA, "db")) == 3 && n.runs(siteA) })
		if on, _ := n.eventsIn(data); slices.Contains(on, "nightly") {
			t.Error("an event that its owner switched off runs again")
		}
		if n.projects.events != 2 {
			t.Errorf("%d statements were run", n.projects.events)
		}
	})
}

func TestAnEventThatWasOffStaysOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, data := aTakeOver(t, dbreplica.Record{Exclude: true, EventsOff: someOff}, someEvents)
		n.run()
		n.untilIt("the start", 2*time.Minute, func() bool { return n.runs(siteA) })
		n.waits(5 * time.Minute)
		n.onlyTheirsRun("after the look", data)
		// They were off before, so that is no news.
		if notes := n.notesOf(siteA); len(notes) > 0 {
			t.Errorf("the owner is told %v", notes)
		}
	})
}

// A list that is full may lack one, and of another copy nobody has a list.
func TestAFullListOfEventsSwitchesNoneOn(t *testing.T) {
	full := slices.Clone(someOff)
	for i := len(full); i < dbreplica.MaxEventsOff; i++ {
		full = append(full, dbreplica.EventName("app", fmt.Sprint("off", i)))
	}
	for name, r := range map[string]dbreplica.Record{
		"a full list": {Exclude: true, EventsOff: full},
		"no list":     {Exclude: true, EventsUnknown: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n, data := aTakeOver(t, r, someEvents)
				n.run()
				n.untilIt("the start", 2*time.Minute, func() bool { return n.runs(siteA) })
				n.untilIt("the word to the owner", 5*time.Minute, func() bool { return slices.Contains(n.notesOf(siteA), "events-off") })
				if on, off := n.eventsIn(data); len(on) > 0 || len(off) != 4 {
					t.Errorf("%q run, and %q are off", on, off)
				}
			})
		})
	}
}

func TestAnEventThatStaysOffIsNamed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, data := aTakeOver(t, dbreplica.Record{Exclude: true, EventsOff: someOff[:1]}, someEvents)
		n.run()
		n.untilIt("the start", 2*time.Minute, func() bool { return n.runs(siteA) })
		n.untilIt("the word to the owner", 5*time.Minute, func() bool { return slices.Contains(n.notesOf(siteA), "events-off") })
		n.onlyTheirsRun("after the start", data) // the odd one ran before, and no statement can name it

		// A restart does not end it, and the owner's own ALTER EVENT does.
		n.restart()
		n.waits(5 * time.Minute)
		if !slices.Contains(n.notesOf(siteA), "events-off") {
			t.Errorf("after a restart the owner reads %v", n.notesOf(siteA))
		}
		n.set(func() { n.disks[data].events[3].status = "ENABLED" })
		n.untilIt("the end of the word", eventsAgain+5*time.Minute, func() bool { return !slices.Contains(n.notesOf(siteA), "events-off") })
	})
}

// The settings and the init file are not used where the server does not come up
// with them. Then no event runs, and somebody has to know.
func TestEventsWithoutAnInitFileAreNamed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, data := aTakeOver(t, dbreplica.Record{Exclude: true}, someEvents)
		// The compose file starts the server in a way of its own.
		n.sites.update(siteA, func(cs *ext.ContainerSite) {
			cs.Compose = []byte(strings.Replace(oneDatabase, "    environment:", "    command: [\"sh\", \"-c\", \"exec mysqld\"]\n    environment:", 1))
		})
		n.run()
		n.untilIt("the start", 2*time.Minute, func() bool { return n.runs(siteA) })
		if s := n.startsOf(siteA, "db"); s[0].settings {
			t.Fatal("it has the settings")
		}
		n.untilIt("the word to the owner", 5*time.Minute, func() bool { return slices.Contains(n.notesOf(siteA), "events-off") })
		if on, _ := n.eventsIn(data); len(on) > 0 {
			t.Errorf("%q run", on)
		}
	})
}

// A node that keeps no replicas starts its databases without the settings, also one
// that it takes over. Then too somebody has to know that no event runs, until they
// do; and nobody hears anything of a database that was not taken over.
func TestEventsAreNamedWithReplicasTurnedOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, data := aTakeOver(t, dbreplica.Record{Exclude: true}, someEvents)
		n.off = true
		n.manager()
		n.add(siteY, oneDatabase)
		n.holds("sites/"+siteY+"/files/db", "the other")
		n.sites.update(siteY, func(cs *ext.ContainerSite) { cs.Observed.Notes = []string{"persisted-settings"} })
		n.run()
		n.untilIt("the start", 2*time.Minute, func() bool { return n.runs(siteA) && n.runs(siteY) })
		if s := n.startsOf(siteA, "db"); s[0].settings {
			t.Fatal("it has the settings")
		}
		told := func() bool { return slices.Contains(n.notesOf(siteA), "events-off") }
		n.untilIt("the word to the owner", 5*time.Minute, told)
		n.restart()
		n.waits(5 * time.Minute)
		if !told() {
			t.Errorf("after a restart the owner reads %v", n.notesOf(siteA))
		}
		if notes := n.notesOf(siteY); slices.Contains(notes, "events-off") {
			t.Errorf("the owner of the other one reads %v", notes)
		}
		n.set(func() {
			for i := range n.disks[data].events {
				n.disks[data].events[i].status = "ENABLED"
			}
		})
		n.untilIt("the end of the word", eventsAgain+5*time.Minute, func() bool { return !told() })
	})
}

// The statements are for one database. Another one may be in its place before the
// project's first start, and its events are as its owner left them.
func TestTheEventsOfAnotherDatabaseAreLeftAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, data := aTakeOver(t, dbreplica.Record{Exclude: true}, someEvents)
		n.slow(data)
		n.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Enabled = false })
		n.run()
		n.waits(2 * time.Minute)
		n.ends(siteA, false)
		n.untilIt("the end of the record", 5*time.Minute, func() bool { _, ok := n.recordOf(siteA, "db"); return !ok })
		n.waits(24 * time.Hour)
		n.restores(siteA, "from the backup")
		n.set(func() {
			n.disks["from the backup"].events = []fakeEvent{{schema: "app", name: "nightly", definer: "root@%", status: "DISABLED"}}
		})
		n.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Enabled = true; cs.RestartSeq++ })
		n.untilIt("the start", 5*time.Minute, func() bool { return n.runs(siteA) })
		if s := n.startsOf(siteA, "db"); len(s) != 1 || s[0].data != "from the backup" || !s[0].settings {
			t.Errorf("the starts are %+v", s)
		}
		n.messageHas("") // what the other one lacks is not about this one
		n.waits(3 * time.Minute)
		if on, _ := n.eventsIn("from the backup"); len(on) > 0 || n.projects.events > 0 || n.waitingEvents(siteA) {
			t.Errorf("%q run", on)
		}
		if notes := n.notesOf(siteA); slices.Contains(notes, "events-off") {
			t.Errorf("the owner is told %v", notes)
		}
	})
}

// A start without the init file is the end of the statements, or they would run at
// one that comes much later, over what the owner chose meanwhile.
func TestEventsAreNotSwitchedOnLater(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, data := aTakeOver(t, dbreplica.Record{Exclude: true, EventsOff: someOff}, someEvents)
		n.off = true
		n.manager()
		n.run()
		n.untilIt("the start", 2*time.Minute, func() bool { return n.runs(siteA) })
		n.waits(24 * time.Hour)
		if on, _ := n.eventsIn(data); len(on) > 0 {
			t.Errorf("%q run", on)
		}
		n.end()
		n.off = false
		n.restart()
		n.sites.update(siteA, func(cs *ext.ContainerSite) { cs.RestartSeq++ })
		n.untilIt("a start with the settings", 5*time.Minute, func() bool {
			s := n.startsOf(siteA, "db")
			return len(s) > 1 && s[len(s)-1].settings && n.runs(siteA)
		})
		if on, _ := n.eventsIn(data); len(on) > 0 {
			t.Errorf("a day later %q run", on)
		}
		n.untilIt("the word to the owner", 5*time.Minute, func() bool { return slices.Contains(n.notesOf(siteA), "events-off") })
	})
}

// What a customer calls an event, and its definer, cannot become a statement.
func TestTheEventsFile(t *testing.T) {
	k := &taking{site: siteA}
	r := dbreplica.Record{Service: "db", EventsOff: []string{dbreplica.EventName("app", "off\nALTER USER root"), dbreplica.EventName("app", "\u2028x")}}
	file, on := k.eventsFile(r, []replicaEvent{
		{"app", "off\nALTER USER root", "root@%"},
		{"app", "on", "a`b@c`d"},
		{"app", "two\nlines", "root@%"},
		{"app", "definer", "ro\not@%"},
		{"app", "nobody", "root"},
		{"app", "sep\u2028arated", "root@%"},
		{"app", "", "root@%"},
		{"app", "bytes\xff", "root@%"},
		{"app", "umläut ; --", "@"},
	})
	want := eventsSome +
		"-- off: \"`app`.`off\\nALTER USER root`\"\n" +
		"-- off: \"`app`.`\\u2028x`\"\n" +
		"ALTER DEFINER=`a``b`@`c``d` EVENT `app`.`on` ENABLE;\n" +
		"ALTER DEFINER=``@`` EVENT `app`.`umläut ; --` ENABLE;\n"
	if string(file) != want || on != 2 {
		t.Errorf("%d in\n%s\nwant\n%s", on, file, want)
	}
	if got := meantOff(file); !slices.Equal(got, r.EventsOff) {
		t.Errorf("read again, the ones that were off are %q", got)
	}
	if _, err := readEvents([][]string{{"61", "62"}}); !errors.Is(err, errReplicaAnswer) {
		t.Errorf("a short row: %v", err)
	}
	if _, err := readEvents([][]string{{"61", "62", "x"}}); !errors.Is(err, errReplicaAnswer) {
		t.Errorf("no HEX: %v", err)
	}
}
