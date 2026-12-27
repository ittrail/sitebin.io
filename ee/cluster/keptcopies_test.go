//go:build ee

package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/ee/containers"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/store"
)

const aDay = 24 * time.Hour

// keptRig is a node of two with a site and its database, whose rounds the test
// runs by a clock of its own. It neither listens nor polls.
type keptRig struct {
	t        *testing.T
	dir      string
	other    string // the other node's id
	site     string
	clk      *fakeClock
	start    time.Time
	logs     *syncBuf
	mail     *fakeMailer
	noMailer bool
	follower bool
	off      bool // no containers on this node
	progress *fakeProgress
	writer   func() (lacks bool, err error) // what the writer says of the site to a follower
	asked    int
	locked   bool          // what the writer says of the site's lock
	jumped   time.Duration // how far the clock was set ahead of the time that passed
	n        *Node
}

func newKeptRig(t *testing.T, follower bool, change ...func(*store.Meta)) *keptRig {
	t.Helper()
	clk := newFakeClock()
	w := openWriter(t, "node-a", Options{Now: clk.Now})
	dir, id := listMember(t, w, "node-b", "")
	r := &keptRig{t: t, dir: w.dir, other: id.NodeID, clk: clk, start: clk.Now(), logs: &syncBuf{}, mail: &fakeMailer{}, follower: follower,
		progress: &fakeProgress{p: currentProgress(clk.Now())}, writer: func() (bool, error) { return false, nil }}
	if follower {
		r.dir, r.other = dir, w.node.Self().NodeID
	}
	r.site = mysqlSite(t, r.dir, change...)
	putFile(t, inSite(r.dir, r.site, "db", "ibdata1"), "the database in use")
	r.open()
	return r
}

// open is a start of the node's process.
func (r *keptRig) open() {
	r.t.Helper()
	n, err := Open(r.dir, Config{}, Options{Now: r.clk.Now, Logger: slog.New(slog.NewTextHandler(r.logs, nil)),
		ComposeServices: containers.ComposeServices, ContainersOff: r.off, fingerprint: testFingerprint()})
	if err != nil {
		r.t.Fatal(err)
	}
	if n.Follower() != r.follower {
		r.t.Fatalf("follower: %v", n.Follower())
	}
	if r.follower {
		n.progress = r.progress.get
	}
	n.kept.running = func() time.Duration { return r.clk.Now().Sub(r.start) - r.jumped }
	n.kept.ask = func(context.Context, string) (keptAnswer, error) {
		r.asked++
		lacks, err := r.writer()
		return keptAnswer{lacks: lacks, locked: r.locked}, err
	}
	if !r.noMailer {
		n.SetMailer(r.mail.send)
	}
	r.n = n
}

// at runs a round d after the start.
func (r *keptRig) at(d time.Duration) {
	r.t.Helper()
	r.clk.Advance(r.start.Add(d).Sub(r.clk.Now()))
	r.progress.set(func(p *repl.Progress) { p.Contact = r.clk.Now() })
	r.n.keptRound(r.t.Context())
}

// jump sets the clock ahead by d without that time having passed.
func (r *keptRig) jump(d time.Duration) {
	r.jumped += d
	r.clk.Advance(d)
}

// daily runs a round a day from one day to another, both with it.
func (r *keptRig) daily(from, to int) {
	r.t.Helper()
	for d := from; d <= to; d++ {
		r.at(time.Duration(d) * aDay)
	}
}

// keep puts a copy of the database out of use, and answers its name.
func (r *keptRig) keep(hex string, k dbreplica.Kept) string {
	r.t.Helper()
	data := "d-" + hex
	putFile(r.t, copyPath(r.dir, r.site, data+"/ibdata1"), "copy "+hex)
	if err := dbreplica.Keep(r.dir, r.site, "db", data, k); err != nil {
		r.t.Fatal(err)
	}
	return "kept-" + k.Since.UTC().Format("20060102") + "-" + hex
}

// diverged is a copy that waits since the start.
func (r *keptRig) diverged() string {
	r.t.Helper()
	return r.keep("0123abcd", dbreplica.Kept{Why: dbreplica.ReasonDiverged, Waits: true, Since: r.start, Set: "3e11fa47-71ca-11e1-9e33-c80aa9429562:1-9"})
}

func (r *keptRig) note(name string) dbreplica.Kept {
	r.t.Helper()
	list, err := dbreplica.ListKept(r.dir, r.site)
	if err != nil {
		r.t.Fatal(err)
	}
	i := slices.IndexFunc(list, func(k dbreplica.Kept) bool { return k.Name == name })
	if i < 0 {
		r.t.Fatalf("no copy %s in %+v\n%s", name, list, r.logs.String())
	}
	return list[i]
}

// requireThere fails unless the whole copy is there.
func (r *keptRig) requireThere(name, when string) {
	r.t.Helper()
	b, err := os.ReadFile(copyPath(r.dir, r.site, name+"/ibdata1"))
	if want := "copy " + name[len(name)-8:]; err != nil || string(b) != want {
		r.t.Fatalf("%s: the copy has %q, %v\n%s", when, b, err, r.logs.String())
	}
}

// requireGone fails unless nothing is left of the copy.
func (r *keptRig) requireGone(name, when string) {
	r.t.Helper()
	ents, err := os.ReadDir(copyPath(r.dir, r.site, ""))
	if err != nil && !os.IsNotExist(err) {
		r.t.Fatal(err)
	}
	for _, e := range ents {
		if strings.Contains(e.Name(), name) {
			r.t.Fatalf("%s: %s is there\n%s", when, e.Name(), r.logs.String())
		}
	}
}

// endsAt fails unless the copy goes at d, and not a minute before.
func (r *keptRig) endsAt(name string, d time.Duration, when string) {
	r.t.Helper()
	r.at(d - time.Minute)
	r.requireThere(name, when+", a minute before its time is over")
	r.at(d)
	r.requireGone(name, when+", when its time is over")
}

func (r *keptRig) ending() string { return r.n.Self().NodeID + ":kept:" }
func (r *keptRig) day(d int) string {
	return r.start.Add(time.Duration(d) * aDay).UTC().Format("2006-01-02")
}

// lines counts the log's lines at a level that hold part.
func (r *keptRig) lines(level, part string) int {
	n := 0
	for _, l := range strings.Split(r.logs.String(), "\n") {
		if strings.Contains(l, "level="+level) && strings.Contains(l, part) {
			n++
		}
	}
	return n
}

func (r *keptRig) rewriteNote(name string, change func(m map[string]any)) {
	r.t.Helper()
	path := copyPath(r.dir, r.site, name+".json")
	b, err := os.ReadFile(path)
	if err != nil {
		r.t.Fatal(err)
	}
	m := map[string]any{}
	if err := json.Unmarshal(b, &m); err != nil {
		r.t.Fatal(err)
	}
	change(m)
	if b, err = json.Marshal(m); err != nil {
		r.t.Fatal(err)
	}
	putFile(r.t, path, string(b))
}

// onBothRoles runs a test for a writer's copy and for a follower's.
func onBothRoles(t *testing.T, test func(t *testing.T, follower bool)) {
	for _, follower := range []bool{false, true} {
		t.Run(map[bool]string{false: "writer", true: "follower"}[follower], func(t *testing.T) { test(t, follower) })
	}
}

func TestACopyEndsAfterThirtyDays(t *testing.T) {
	t.Parallel()
	onBothRoles(t, func(t *testing.T, follower bool) {
		r := newKeptRig(t, follower)
		saveRecord(t, r.dir, r.site, dbreplica.Record{Folder: "db", Service: "db", Data: "d-89abcdef", Files: true, State: dbreplica.Seeding, Since: r.start})
		putFile(t, copyPath(r.dir, r.site, "d-89abcdef/ibdata1"), "the replica")
		name := r.diverged()
		begin, end := r.ending()+name+":begin", r.ending()+name+":end"
		r.at(0)
		wantMails(t, r.mail, begin, 1, "it begins to wait")
		r.daily(1, 22)
		r.at(23*aDay - time.Minute)
		wantMails(t, r.mail, end, 0, "a minute before day 23")
		r.at(23 * aDay)
		wantMails(t, r.mail, end, 1, "day 23")
		r.daily(24, 29)
		if k := r.note(name); !k.Since.Equal(r.start) || !k.Told.Equal(r.start) || !k.Warned.Equal(r.start.Add(23*aDay)) || k.Stay != "" || !k.Freed.IsZero() {
			t.Errorf("the note: %+v", k)
		}
		r.endsAt(name, 30*aDay, "the copy")
		if got := r.mail.all(); len(got) != 2 {
			t.Errorf("%d mails: %+v", len(got), got)
		}
		if n := r.lines("INFO", name); n != 1 {
			t.Errorf("%d lines of its end\n%s", n, r.logs.String())
		}
		wantIn(t, "the log", r.logs.String(), "site="+r.site, "node="+r.n.Self().Name, "copy=db/"+name, "service=db", dbreplica.ReasonDiverged.Text(),
			r.start.UTC().Format(mailTimeLayout), r.start.Add(23*aDay).UTC().Format(mailTimeLayout))
		// Nothing else of the site went.
		if b, err := os.ReadFile(copyPath(r.dir, r.site, "d-89abcdef/ibdata1")); err != nil || string(b) != "the replica" {
			t.Errorf("the replica has %q, %v", b, err)
		}
		if _, ok, err := dbreplica.Load(r.dir, r.site, "db"); !ok || err != nil {
			t.Errorf("the record: %v, %v", ok, err)
		}
		if b, err := os.ReadFile(inSite(r.dir, r.site, "db", "ibdata1")); err != nil || string(b) != "the database in use" {
			t.Errorf("the database in use has %q, %v", b, err)
		}
	})
}

// The day is counted from when the copy went out of use, and nothing that
// happens to the node or the note begins it again.
func TestTheDayDoesNotMove(t *testing.T) {
	t.Parallel()
	// become makes the node the writer, or a follower, as a switchover does: its
	// process ends, and starts again in the other role.
	become := func(r *keptRig, follower bool) {
		rewriteState(r.t, r.dir, func(s *State) {
			if s.Writer = r.other; !follower {
				s.Writer = s.Nodes[slices.IndexFunc(s.Nodes, func(e NodeEntry) bool { return e.ID != r.other })].ID
			}
			s.Epoch++
			s.History = append(s.History, EpochEntry{Epoch: s.Epoch, Writer: s.Writer, At: r.clk.Now(), Kind: KindSwitchover})
		})
		r.follower = follower
		r.open()
	}
	for name, c := range map[string]struct {
		follower bool
		happens  func(t *testing.T, r *keptRig, name string)
	}{
		"a restart": {false, func(t *testing.T, r *keptRig, name string) { r.open() }},
		"another version's note": {true, func(t *testing.T, r *keptRig, name string) {
			r.rewriteNote(name, func(m map[string]any) { m["of a later version"] = 1 })
			r.open()
		}},
		"a switchover to it": {true, func(t *testing.T, r *keptRig, name string) { become(r, false) }},
		"a switchover away":  {false, func(t *testing.T, r *keptRig, name string) { become(r, true) }},
		"there and back": {false, func(t *testing.T, r *keptRig, name string) {
			become(r, true)
			r.at(29*aDay + time.Hour)
			become(r, false)
		}},
		"a handover that does not go through": {false, func(t *testing.T, r *keptRig, name string) {
			r.n.sw.handing.Store(true)
			r.at(29*aDay + time.Minute)
			r.n.sw.handing.Store(false)
		}},
		"a handover to it that does not": {true, func(t *testing.T, r *keptRig, name string) {
			r.n.draining.Store(true)
			r.at(29*aDay + time.Minute)
			r.n.draining.Store(false)
		}},
		"a promotion": {true, func(t *testing.T, r *keptRig, name string) {
			if _, err := r.n.store.Promote(r.n.Self().NodeID, PromoteOptions{Kind: KindPromote, Serve: true, Now: r.clk.Now(), Checked: checkedOf(t, r.dir)}); err != nil {
				t.Fatal(err)
			}
			r.at(29*aDay + time.Minute) // its process has not ended yet
			r.follower = false
			r.open()
		}},
		"a comparison": {true, func(t *testing.T, r *keptRig, name string) {
			if _, err := dbreplica.UpdateKept(r.dir, r.site, "db", name, func(k *dbreplica.Kept) { k.Set = "3e11fa47-71ca-11e1-9e33-c80aa9429562:1-99" }); err != nil {
				t.Fatal(err)
			}
		}},
		"a step that is repeated": {true, func(t *testing.T, r *keptRig, name string) {
			if err := dbreplica.Keep(r.dir, r.site, "db", "d-0123abcd", dbreplica.Kept{Why: dbreplica.ReasonReplaced, Waits: true, Since: r.clk.Now()}); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newKeptRig(t, c.follower)
			copy := r.diverged()
			r.daily(0, 29)
			c.happens(t, r, copy)
			if k := r.note(copy); !k.Since.Equal(r.start) {
				t.Errorf("out of use since %v, want %v", k.Since, r.start)
			}
			r.endsAt(copy, 30*aDay, name+" on day 29")
			if got := r.mail.all(); len(got) != 2 {
				t.Errorf("%d mails: %+v", len(got), got)
			}
		})
	}
}

func TestTheSecondMailIsWaitedForUntilDay37(t *testing.T) {
	t.Parallel()
	const cannot = "cannot be sent"
	for name, prepare := range map[string]func(r *keptRig){
		"no mailer":              func(r *keptRig) { r.noMailer = true; r.open() },
		"one that answers false": func(r *keptRig) { r.mail.setFails(true) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newKeptRig(t, false)
			prepare(r)
			copy := r.diverged()
			r.at(0)
			r.daily(1, 22)
			if n := r.lines("ERROR", cannot); n != 0 {
				t.Errorf("%d ERROR lines before a mail of its end is due\n%s", n, r.logs.String())
			}
			for d := 23; d < 37; d++ {
				for h := range 24 {
					r.at(time.Duration(d)*aDay + time.Duration(h)*time.Hour)
				}
				if n := r.lines("ERROR", cannot); n != d-22 {
					t.Fatalf("%d ERROR lines on day %d, want %d\n%s", n, d, d-22, r.logs.String())
				}
			}
			wantIn(t, "the log", r.logs.String(), "deleted_on=\""+r.start.Add(37*aDay).UTC().Format(mailTimeLayout)+`"`)
			if k := r.note(copy); !k.Warned.IsZero() || !k.Told.IsZero() {
				t.Errorf("the note says a mail went out: %+v", k)
			}
			r.endsAt(copy, 37*aDay, "never sent")
		})
	}
	t.Run("sent on day 33", func(t *testing.T) {
		t.Parallel()
		r := newKeptRig(t, true)
		copy := r.diverged()
		r.at(0)
		r.mail.setFails(true)
		r.daily(23, 32)
		r.mail.setFails(false)
		r.at(33 * aDay)
		sent := r.mail.keyed(r.ending() + copy + ":end")
		if last := sent[len(sent)-1]; !strings.Contains(last.subject, r.day(37)) {
			t.Errorf("the subject %q does not name day 37, %s", last.subject, r.day(37))
		}
		r.daily(34, 36)
		if got := r.mail.keyed(r.ending() + copy + ":end"); len(got) != len(sent) {
			t.Errorf("%d mails after the one that went out", len(got)-len(sent))
		}
		r.endsAt(copy, 37*aDay, "warned on day 33")
	})
	t.Run("sent on day 25", func(t *testing.T) {
		t.Parallel()
		r := newKeptRig(t, true)
		copy := r.diverged()
		r.at(0)
		r.at(25 * aDay)
		if got := wantMails(t, r.mail, r.ending()+copy+":end", 1, "day 25"); !strings.Contains(got[0].subject, r.day(32)) {
			t.Errorf("the subject %q does not name day 32, %s", got[0].subject, r.day(32))
		}
		r.endsAt(copy, 32*aDay, "warned on day 25")
	})
}

func TestANodeThatWasOffPastDay37DeletesInItsFirstRound(t *testing.T) {
	t.Parallel()
	onBothRoles(t, func(t *testing.T, follower bool) {
		r := newKeptRig(t, follower)
		copy := r.diverged()
		r.clk.Advance(38 * aDay)
		r.open()
		r.at(38 * aDay)
		r.requireGone(copy, "the first round")
		if got := r.mail.all(); len(got) != 0 {
			t.Errorf("it mailed what is over: %+v", got)
		}
	})
	t.Run("a follower without its writer", func(t *testing.T) {
		r := newKeptRig(t, true)
		copy := r.diverged()
		r.clk.Advance(38 * aDay)
		r.open()
		r.writer = func() (bool, error) { return false, errors.New("no route") }
		for range 4 {
			r.progress.set(func(p *repl.Progress) { p.Contact = time.Time{} })
			r.n.keptRound(t.Context())
			r.requireThere(copy, "nobody knows yet whether the writer has it")
			r.clk.Advance(time.Minute)
		}
		if k := r.note(copy); k.Stay != "" {
			t.Errorf("the note %+v", k)
		}
		r.writer = func() (bool, error) { return false, nil }
		r.at(r.clk.Now().Sub(r.start))
		r.requireGone(copy, "the writer has it")
	})
}

// From a machine whose clock was wrong a copy may have any date. It ends 30 days
// after somebody could have seen it.
func TestAFutureOrMissingDateCountsFromTheFirstLook(t *testing.T) {
	t.Parallel()
	waits := func(k dbreplica.Kept) dbreplica.Kept {
		k.Why, k.Waits = dbreplica.ReasonOlderVersion, true
		return k
	}
	for name, prepare := range map[string]func(r *keptRig) string{
		"no date": func(r *keptRig) string {
			name := r.keep("0123abcd", waits(dbreplica.Kept{Since: r.start.Add(-100 * aDay)}))
			r.rewriteNote(name, func(m map[string]any) { delete(m, "since") })
			return name
		},
		"no note": func(r *keptRig) string {
			name := r.keep("0123abcd", waits(dbreplica.Kept{Since: r.start.Add(-100 * aDay)}))
			if err := os.Remove(copyPath(r.dir, r.site, name+".json")); err != nil {
				r.t.Fatal(err)
			}
			return name
		},
		"half a note": func(r *keptRig) string {
			name := r.keep("0123abcd", waits(dbreplica.Kept{Since: r.start.Add(-100 * aDay)}))
			putFile(r.t, copyPath(r.dir, r.site, name+".json"), `{"why":"older-version","since":"20`)
			return name
		},
		"in the future": func(r *keptRig) string {
			return r.keep("0123abcd", waits(dbreplica.Kept{Since: r.start.Add(400 * aDay)}))
		},
		"before the site was created": func(r *keptRig) string {
			rewriteSite(r.t, r.dir, r.site, func(m *store.Meta) { m.CreatedAt = r.start.Add(-50 * aDay) })
			return r.keep("0123abcd", waits(dbreplica.Kept{Since: r.start.Add(-51 * aDay)}))
		},
		"a note that says nothing": func(r *keptRig) string {
			name := r.keep("0123abcd", waits(dbreplica.Kept{Since: r.start.Add(-100 * aDay)}))
			putFile(r.t, copyPath(r.dir, r.site, name+".json"), `{}`)
			return name
		},
		"a note that is null": func(r *keptRig) string {
			name := r.keep("0123abcd", waits(dbreplica.Kept{Since: r.start.Add(-100 * aDay)}))
			putFile(r.t, copyPath(r.dir, r.site, name+".json"), `null`)
			return name
		},
		"before the day in its name": func(r *keptRig) string {
			name := r.keep("0123abcd", waits(dbreplica.Kept{Since: r.start.Add(-10 * aDay)}))
			r.rewriteNote(name, func(m map[string]any) { m["since"] = r.start.Add(-60 * aDay) })
			return name
		},
		"replaced by its owner, and in the future": func(r *keptRig) string {
			return r.keep("0123abcd", dbreplica.Kept{Why: dbreplica.ReasonReplaced, Since: r.start.Add(100 * aDay)})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newKeptRig(t, false)
			name := prepare(r)
			r.at(time.Hour)
			first := r.start.Add(time.Hour)
			if k := r.note(name); !k.Since.Equal(first) {
				t.Fatalf("out of use since %v, want %v\n%s", k.Since, first, r.logs.String())
			}
			if n := r.lines("WARN", "counts from now"); n != 1 {
				t.Errorf("%d lines say that the date was set\n%s", n, r.logs.String())
			}
			r.open()
			r.at(2 * aDay)
			if k := r.note(name); !k.Since.Equal(first) {
				t.Fatalf("after a restart: out of use since %v, want %v", k.Since, first)
			}
			end := 7 * aDay
			if r.note(name).Waits {
				end = 30 * aDay
				r.daily(3, 22)
				r.at(time.Hour + 23*aDay) // the mail
			}
			r.endsAt(name, time.Hour+end, name)
		})
	}

	// The clock is years behind for a while, and what it has made of the date then
	// is not believed once it is right.
	t.Run("a clock that is behind for a while", func(t *testing.T) {
		t.Parallel()
		r := newKeptRig(t, false, func(m *store.Meta) { m.CreatedAt = time.Now().Add(-100 * aDay) })
		name := r.diverged()
		r.at(0)
		for _, behind := range []time.Duration{-3000 * aDay, -20 * aDay} {
			r.at(behind)
			r.at(6 * aDay)
			if k := r.note(name); k.Since.Before(r.start) {
				t.Fatalf("%v behind: out of use since %v, want no day before %v", behind, k.Since, r.start)
			}
			r.at(29 * aDay)
			r.requireThere(name, "day 29")
		}
	})
	// A site from the future cannot make every date wrong for ever.
	t.Run("a site that was created in the future", func(t *testing.T) {
		t.Parallel()
		r := newKeptRig(t, false, func(m *store.Meta) { m.CreatedAt = time.Now().Add(1000 * aDay) })
		name := r.diverged()
		r.daily(0, 29)
		r.endsAt(name, 30*aDay, "the copy")
	})
}

// A clock that is set ahead while the node runs does not end a copy at once:
// whoever it belongs to is told first, and has the days the mail names.
func TestAClockThatJumpsAheadDeletesNothing(t *testing.T) {
	t.Parallel()
	t.Run("and stays ahead", func(t *testing.T) {
		t.Parallel()
		r := newKeptRig(t, false)
		waits, short := r.diverged(), r.keep("00000002", dbreplica.Kept{Why: dbreplica.ReasonReplaced, Since: r.start})
		r.at(0)
		r.jump(400 * aDay)
		r.at(400 * aDay)
		r.requireThere(waits, "the clock jumped")
		r.requireThere(short, "the clock jumped")
		if got := wantMails(t, r.mail, r.ending()+waits+":end", 1, "the jump"); !strings.Contains(got[0].subject, r.day(407)) {
			t.Errorf("the subject %q does not name %s", got[0].subject, r.day(407))
		}
		if n := r.lines("ERROR", "the clock jumped"); n != 1 {
			t.Errorf("%d lines of the jump\n%s", n, r.logs.String())
		}
		r.open() // what the jump did is in the notes
		r.at(406 * aDay)
		r.requireThere(short, "six days later")
		r.endsAt(waits, 407*aDay, "a week after the jump")
		r.requireGone(short, "a week after the jump")
	})
	t.Run("and is set right", func(t *testing.T) {
		t.Parallel()
		r := newKeptRig(t, false)
		name := r.diverged()
		r.at(0)
		r.jump(400 * aDay)
		r.at(400 * aDay)
		r.jump(-400 * aDay)
		r.daily(1, 22)
		r.requireThere(name, "day 22")
		r.at(23 * aDay)
		r.at(29 * aDay)
		r.requireThere(name, "day 29")
		if k := r.note(name); !k.Since.Equal(r.start) || k.Planned().After(r.start.Add(30*aDay)) {
			t.Errorf("the note: %+v", k)
		}
		r.endsAt(name, 30*aDay, "once the clock is right")
	})
}

// Only the folder that the note belongs to goes: no link is followed, and the
// files of a site are never touched.
func TestARemovalFollowsNoLink(t *testing.T) {
	t.Parallel()
	link := func(t *testing.T, target, at string) {
		t.Helper()
		rel, err := filepath.Rel(filepath.Dir(at), target)
		if err == nil {
			err = os.Symlink(rel, at)
		}
		if err != nil {
			t.Skipf("no links here: %v", err)
		}
	}
	live := func(t *testing.T, r *keptRig) {
		t.Helper()
		if b, err := os.ReadFile(inSite(r.dir, r.site, "db", "ibdata1")); err != nil || string(b) != "the database in use" {
			t.Errorf("the database in use has %q, %v\n%s", b, err, r.logs.String())
		}
	}
	replaced := func(r *keptRig) dbreplica.Kept { return dbreplica.Kept{Why: dbreplica.ReasonReplaced, Since: r.start} }
	t.Run("in a copy", func(t *testing.T) {
		t.Parallel()
		r := newKeptRig(t, false)
		name := r.keep("0123abcd", replaced(r))
		link(t, inSite(r.dir, r.site, "db"), copyPath(r.dir, r.site, name+"/live"))
		r.endsAt(name, 7*aDay, "a link in it")
		live(t, r)
	})
	t.Run("the copy is one", func(t *testing.T) {
		t.Parallel()
		r := newKeptRig(t, false)
		name := r.keep("0123abcd", replaced(r))
		if err := os.RemoveAll(copyPath(r.dir, r.site, name)); err != nil {
			t.Fatal(err)
		}
		link(t, inSite(r.dir, r.site, "db"), copyPath(r.dir, r.site, name))
		r.daily(0, 8)
		live(t, r)
	})
	t.Run("the folder of the database is one", func(t *testing.T) {
		t.Parallel()
		r := newKeptRig(t, false)
		const name = "kept-20260101-0123abcd"
		theirs := inSite(r.dir, r.site, name, "page.html")
		putFile(t, theirs, "a file of the site")
		b, err := json.Marshal(replaced(r))
		if err != nil {
			t.Fatal(err)
		}
		putFile(t, inSite(r.dir, r.site, name+".json"), string(b))
		if err := os.MkdirAll(filepath.Dir(copyPath(r.dir, r.site, "x")), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(copyPath(r.dir, r.site, "")); err != nil {
			t.Fatal(err)
		}
		link(t, filepath.Join(r.dir, "sites", r.site, "files"), copyPath(r.dir, r.site, ""))
		r.daily(0, 60)
		if got, err := os.ReadFile(theirs); err != nil || string(got) != "a file of the site" {
			t.Errorf("the site's file has %q, %v\n%s", got, err, r.logs.String())
		}
		if got, err := os.ReadFile(inSite(r.dir, r.site, name+".json")); err != nil || string(got) != string(b) {
			t.Errorf("a file of the site was written: %q, %v", got, err)
		}
		if err := dbreplica.RemoveKept(r.dir, r.site, "db", name); err == nil {
			t.Error("a removal through a link went on")
		}
		live(t, r)
		wantIn(t, "the log", r.logs.String(), "is a link")
	})
}

// What has a name Sitebin does not know is nobody's to delete. It is said.
func TestAFolderWithAnUnknownNameStaysAndIsSaid(t *testing.T) {
	t.Parallel()
	r := newKeptRig(t, true)
	r.keep("00000002", dbreplica.Kept{Why: dbreplica.ReasonReplaced, Since: r.start})
	const odd = "kept-2026-old"
	putFile(t, copyPath(r.dir, r.site, odd+"/ibdata1"), "whose?")
	r.daily(0, 100)
	for m := range 90 {
		r.at(100*aDay + time.Duration(m)*time.Minute)
	}
	if b, err := os.ReadFile(copyPath(r.dir, r.site, odd+"/ibdata1")); err != nil || string(b) != "whose?" {
		t.Errorf("it has %q, %v", b, err)
	}
	if n := r.lines("WARN", odd); n != 101 {
		t.Errorf("%d lines in 101 days\n%s", n, r.logs.String())
	}
	rep, err := Status(r.dir, containers.ComposeServices)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	if err := printStatus(&b, rep, r.clk.Now()); err != nil {
		t.Fatal(err)
	}
	wantIn(t, "status", b.String(), r.site+": db/"+odd+": Sitebin does not know this name, and does not delete it")
	_, err = cliRun{}.run(t, r.dir, "leave", "--force")
	if err == nil || !strings.Contains(err.Error(), odd) {
		t.Errorf("leave: %v", err)
	}
}

func TestANoteThatCannotBeWrittenDeletesNothing(t *testing.T) {
	t.Parallel()
	refuse := func(r *keptRig, on *bool) {
		r.n.kept.update = func(dataDir, site, folder, name string, change func(*dbreplica.Kept)) (dbreplica.Kept, error) {
			if *on {
				return dbreplica.Kept{}, errors.New("no space left on device")
			}
			return dbreplica.UpdateKept(dataDir, site, folder, name, change)
		}
	}
	t.Run("its date", func(t *testing.T) {
		t.Parallel()
		r := newKeptRig(t, false)
		full := true
		refuse(r, &full)
		name := r.diverged()
		if err := os.Remove(copyPath(r.dir, r.site, name+".json")); err != nil {
			t.Fatal(err)
		}
		r.daily(0, 100)
		r.requireThere(name, "a date that is not written")
		if n := r.lines("ERROR", "no space left on device"); n == 0 || n > 101 {
			t.Errorf("%d ERROR lines\n%s", n, r.logs.String())
		}
		wantIn(t, "the log", r.logs.String(), "the copy stays")
		full = false
		r.daily(101, 130)
		if k := r.note(name); !k.Since.Equal(r.start.Add(101 * aDay)) {
			t.Errorf("out of use since %v", k.Since)
		}
		r.endsAt(name, 131*aDay, "once it is written")
	})
	t.Run("that the mail went out", func(t *testing.T) {
		t.Parallel()
		r := newKeptRig(t, false)
		full := false
		refuse(r, &full)
		name := r.diverged()
		r.at(0)
		full = true
		r.daily(23, 40)
		r.requireThere(name, "that its mail went out is not written")
		wantMails(t, r.mail, r.ending()+name+":end", 1, "with an error at each write")
		full = false
		r.at(41 * aDay)
		r.requireGone(name, "once it is written")
	})
	t.Run("a note that cannot be read", func(t *testing.T) {
		t.Parallel()
		r := newKeptRig(t, false)
		name := r.diverged()
		if err := errors.Join(os.Remove(copyPath(r.dir, r.site, name+".json")), os.MkdirAll(copyPath(r.dir, r.site, name+".json/x"), 0o755)); err != nil {
			t.Fatal(err)
		}
		r.daily(0, 60)
		r.requireThere(name, "a note that cannot be read")
		if r.lines("ERROR", name) == 0 {
			t.Errorf("no line says so\n%s", r.logs.String())
		}
	})
}

func TestMailsNameSiteNodeReasonDayAndCommands(t *testing.T) {
	t.Parallel()
	onBothRoles(t, func(t *testing.T, follower bool) {
		r := newKeptRig(t, follower)
		name := r.diverged()
		r.at(0)
		r.at(23 * aDay)
		lacks := func(on bool) {
			r.writer = func() (bool, error) { return on, nil }
			if !follower {
				if on {
					os.RemoveAll(inSite(r.dir, r.site, "db"))
				} else {
					putFile(t, inSite(r.dir, r.site, "db", "ibdata1"), "back")
				}
			}
		}
		lacks(true)
		r.at(24 * aDay)
		self := r.n.Self().Name
		begin := wantMails(t, r.mail, r.ending()+name+":begin", 1, "the first")
		end := wantMails(t, r.mail, r.ending()+name+":end", 2, "the others")
		for what, m := range map[string]sentMail{"the first": begin[0], "the second": end[0], "the only copy": end[1]} {
			wantIn(t, what+"'s subject", m.subject, self, r.site, r.day(30))
			if len(m.subject) > 140 || strings.ContainsAny(m.subject, "\r\n") {
				t.Errorf("%s: the subject %q", what, m.subject)
			}
			wantIn(t, what, m.body, self, r.site, "db/"+name, dbreplica.ReasonDiverged.Text(), r.day(30), "13 B", // the size
				"\n  sitebin cluster replica use "+r.site+" "+name+"\n", "\n  sitebin cluster replica forget "+r.site+" "+name+"\n",
				"does not have all of its changes")
			if on := strings.Contains(m.body, "\n  sitebin cluster switch "+self+"\n"); on != follower {
				t.Errorf("%s names the switchover: %v, on a follower: %v\n%s", what, on, follower, m.body)
			}
			if strings.Contains(m.body, "%!") {
				t.Errorf("%s:\n%s", what, m.body)
			}
		}
		if strings.Contains(end[0].subject, " not ") || !strings.Contains(end[1].subject, "does not delete") {
			t.Errorf("the subjects %q and %q", end[0].subject, end[1].subject)
		}
		wantIn(t, "the only copy", end[1].body, "is not deleted on "+r.day(30), "no node serves this database", "until you decide or the database runs again")
	})
	t.Run("nobody compared it", func(t *testing.T) {
		r := newKeptRig(t, false)
		name := r.keep("0123abcd", dbreplica.Kept{Why: dbreplica.ReasonInterrupted, Waits: true, Since: r.start})
		r.at(0)
		m := wantMails(t, r.mail, r.ending()+name+":begin", 1, "the first")[0]
		wantIn(t, "the mail", m.body, "Nobody could compare", dbreplica.ReasonInterrupted.Text())
	})
	t.Run("a locked site", func(t *testing.T) {
		r := newKeptRig(t, false, func(m *store.Meta) { m.Locked = &store.SiteLock{At: time.Now(), By: store.LockByAdmin} })
		name := r.diverged()
		r.at(0)
		m := wantMails(t, r.mail, r.ending()+name+":begin", 1, "the first")[0]
		wantIn(t, "the mail", m.body, "It stays for now: the site is locked.")
	})
}

func TestAMailIsNotRepeated(t *testing.T) {
	t.Parallel()
	r := newKeptRig(t, false)
	broken := true
	r.n.kept.update = func(dataDir, site, folder, name string, change func(*dbreplica.Kept)) (dbreplica.Kept, error) {
		if broken {
			return dbreplica.Kept{}, errors.New("an error")
		}
		return dbreplica.UpdateKept(dataDir, site, folder, name, change)
	}
	name := r.diverged()
	for i := range 30 {
		r.at(time.Duration(i) * time.Minute)
	}
	wantMails(t, r.mail, r.ending()+name+":begin", 1, "that it was sent is not written")
	broken = false
	r.at(time.Hour)
	if k := r.note(name); !k.Told.Equal(r.start) {
		t.Errorf("told %v, want %v", k.Told, r.start)
	}
	r.open()
	r.at(2 * time.Hour)
	wantMails(t, r.mail, r.ending()+name+":begin", 1, "after a restart")
	r.at(23 * aDay)
	r.open()
	r.at(23*aDay + time.Hour)
	wantMails(t, r.mail, r.ending()+name+":end", 1, "after another")
}

// `forget` keeps what a record has named for months. The operator who was just told
// so has a week, and a mail.
func TestACopyThatWasForgottenIsNotDeletedAtOnce(t *testing.T) {
	t.Parallel()
	r := newKeptRig(t, false)
	putFile(t, copyPath(r.dir, r.site, "d-0123abcd/ibdata1"), "copy 0123abcd")
	putFile(t, copyPath(r.dir, r.site, "d-89abcdef/ibdata1"), "copy 89abcdef")
	old := r.start.Add(-100 * aDay)
	saveRecord(t, r.dir, r.site, noCopy(r.start, old))
	out, err := forget(t, r.dir, "yes\n", r.site)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	wantIn(t, "forget", out, "is kept for 30 days", "for 30 days; `sitebin cluster replica forget "+r.site+" db/kept-")
	name := "kept-" + old.UTC().Format("20060102") + "-89abcdef"
	r.at(time.Minute) // forget goes by the real clock
	if got := wantMails(t, r.mail, r.ending()+name+":end", 1, "the first round")[0]; !strings.Contains(got.subject, r.day(7)) {
		t.Errorf("the subject %q does not name %s", got.subject, r.day(7))
	}
	r.daily(1, 6)
	r.requireThere(name, "day 6")
	r.at(7*aDay + time.Minute)
	r.requireGone(name, "a week later")
	r.requireThere("kept-"+r.start.UTC().Format("20060102")+"-0123abcd", "a week later")
}

func TestACopyOfSevenDaysMailsNothing(t *testing.T) {
	t.Parallel()
	onBothRoles(t, func(t *testing.T, follower bool) {
		r := newKeptRig(t, follower)
		name := r.keep("0123abcd", dbreplica.Kept{Why: dbreplica.ReasonReplaced, Since: r.start})
		r.daily(0, 6)
		r.endsAt(name, 7*aDay, "replaced")
		if got := r.mail.all(); len(got) != 0 {
			t.Errorf("it mailed %+v", got)
		}
	})
	// Somebody found that the database in use has everything of it.
	t.Run("from 30 days to 7", func(t *testing.T) {
		r := newKeptRig(t, true)
		name := r.diverged()
		r.daily(0, 10)
		if _, err := dbreplica.UpdateKept(r.dir, r.site, "db", name, func(k *dbreplica.Kept) { k.Waits = false }); err != nil {
			t.Fatal(err)
		}
		r.at(10*aDay + time.Minute)
		r.requireGone(name, "nobody waits for it any more")
	})
}

func TestACopyInUseStays(t *testing.T) {
	t.Parallel()
	taking := func(step func(*dbreplica.Record)) func(r *keptRig) func() {
		return func(r *keptRig) func() {
			rec := aReplica("db", r.start)
			rec.Data = "d-89abcdef"
			step(&rec)
			saveRecord(r.t, r.dir, r.site, rec)
			return func() {
				if err := dbreplica.RemoveRecord(r.dir, r.site, "db"); err != nil {
					r.t.Fatal(err)
				}
			}
		}
	}
	for name, c := range map[string]struct {
		follower bool
		begin    func(r *keptRig) (end func())
	}{
		"asked for": {false, func(r *keptRig) func() {
			path := copyPath(r.dir, r.site, "use.json")
			putFile(r.t, path, "{}")
			return func() { os.Remove(path) }
		}},
		"asked for on a node that is no writer any more": {true, func(r *keptRig) func() {
			path := copyPath(r.dir, r.site, "use.json")
			putFile(r.t, path, "{}")
			return func() { os.Remove(path) }
		}},
		"a take-over that has not begun":     {false, taking(func(*dbreplica.Record) {})},
		"a take-over that has begun":         {false, taking(func(rec *dbreplica.Record) { rec.Taking = 3 })},
		"a take-over that waits at the site": {false, taking(func(rec *dbreplica.Record) { rec.Taking, rec.State = 3, dbreplica.Waiting })},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newKeptRig(t, c.follower)
			copy := r.diverged()
			r.daily(0, 25)
			end := c.begin(r)
			r.daily(26, 60)
			r.requireThere(copy, "day 60")
			if k := r.note(copy); k.Stay != dbreplica.ReasonInUse || !k.Warned.IsZero() {
				t.Errorf("the note: %+v", k)
			}
			sent := len(r.mail.all())
			end()
			r.at(61 * aDay)
			if k := r.note(copy); k.Stay != "" || !k.Freed.Equal(r.start.Add(61*aDay)) {
				t.Errorf("after it the note says: %+v", k)
			}
			if got := r.mail.all(); len(got) != sent+1 || !strings.Contains(got[sent].subject, r.day(68)) {
				t.Errorf("mails %+v; want one more, of day 68, %s", got, r.day(68))
			}
			r.daily(62, 67)
			r.endsAt(copy, 68*aDay, "seven days after it")
		})
	}
	t.Run("a handover", func(t *testing.T) {
		t.Parallel()
		onBothRoles(t, func(t *testing.T, follower bool) {
			r := newKeptRig(t, follower)
			copy := r.diverged()
			r.daily(0, 29)
			running := &r.n.sw.handing
			if follower {
				running = &r.n.draining
			}
			running.Store(true)
			r.daily(30, 40)
			r.requireThere(copy, "while a handover runs")
			running.Store(false)
			r.at(40*aDay + time.Minute)
			r.requireGone(copy, "after it")
		})
	})
}

func TestTheOnlyCopyStaysAndSaysSo(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		follower bool
		prepare  func(r *keptRig)
		silent   bool
	}{
		"the writer has a record of it": {false, func(r *keptRig) {
			saveRecord(r.t, r.dir, r.site, dbreplica.Record{Folder: "db", Service: "db", State: dbreplica.None, Reason: dbreplica.ReasonNoCopy, Since: r.start})
		}, false},
		"the writer cannot read its record": {false, func(r *keptRig) { putFile(r.t, recordPath(r.dir, r.site, "db"), `{"folder":`) }, false},
		"the writer has nothing in the folder": {false, func(r *keptRig) {
			os.RemoveAll(inSite(r.dir, r.site, "db"))
		}, false},
		"the writer's replica is gone": {false, func(r *keptRig) {
			rec := aReplica("db", r.start)
			rec.Data = "d-89abcdef"
			saveRecord(r.t, r.dir, r.site, rec)
			os.RemoveAll(copyPath(r.dir, r.site, rec.Data))
		}, false},
		"a follower whose writer lacks it": {true, func(r *keptRig) { r.writer = func() (bool, error) { return true, nil } }, false},
		"a follower without a writer":      {true, func(r *keptRig) { r.writer = func() (bool, error) { return false, errors.New("no route") } }, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newKeptRig(t, c.follower)
			a, b := r.diverged(), r.keep("00000001", dbreplica.Kept{Why: dbreplica.ReasonOlderVersion, Waits: true, Since: r.start})
			short := r.keep("00000002", dbreplica.Kept{Why: dbreplica.ReasonReplaced, Since: r.start})
			c.prepare(r)
			days := func(from, to int) {
				for d := from; d <= to; d++ {
					r.clk.Advance(r.start.Add(time.Duration(d) * aDay).Sub(r.clk.Now()))
					r.progress.set(func(p *repl.Progress) {
						if p.Contact = r.clk.Now(); c.silent {
							p.Contact = r.start.Add(-keptWriterAway)
						}
					})
					r.n.keptRound(t.Context())
				}
			}
			days(0, 22)
			for _, copy := range []string{a, b} {
				wantMails(t, r.mail, r.ending()+copy+":end", 0, "day 22")
			}
			days(23, 52)
			for _, copy := range []string{a, b, short} {
				r.requireThere(copy, "day 52")
				if k := r.note(copy); k.Stay != dbreplica.ReasonOnlyCopy {
					t.Errorf("the note of %s: %+v", copy, k)
				}
			}
			for _, copy := range []string{a, b} {
				if m := wantMails(t, r.mail, r.ending()+copy+":end", 1, "day 52")[0]; !strings.Contains(m.subject, "does not delete") {
					t.Errorf("the subject %q", m.subject)
				}
			}
			wantMails(t, r.mail, r.ending()+short+":end", 0, "one that was replaced")
			days(53, 53)
			wantMails(t, r.mail, r.ending()+a+":end", 2, "30 days after the first")
			days(54, 82)
			wantMails(t, r.mail, r.ending()+a+":end", 2, "29 days after the second")
			days(83, 83)
			wantMails(t, r.mail, r.ending()+a+":end", 3, "30 days after the second")
			rep, err := Status(r.dir, containers.ComposeServices)
			if err != nil {
				t.Fatal(err)
			}
			for _, kc := range rep.Copies {
				if got := kc.fate(r.clk.Now()); got != "stays: "+dbreplica.ReasonOnlyCopy.Text() {
					t.Errorf("status says of %s: %s", kc.Name, got)
				}
			}
		})
	}
	t.Run("a writer that does not answer for a moment", func(t *testing.T) {
		t.Parallel()
		r := newKeptRig(t, true)
		name := r.diverged()
		r.daily(0, 29)
		r.writer = func() (bool, error) { return false, errors.New("starting") }
		r.at(30 * aDay)
		r.requireThere(name, "nobody can tell")
		if k := r.note(name); k.Stay != "" || !k.Freed.IsZero() {
			t.Errorf("the note: %+v", k)
		}
		r.writer = func() (bool, error) { return false, nil }
		r.at(30*aDay + time.Minute)
		r.requireGone(name, "the writer has it")
	})
	t.Run("the writer is asked near the day only", func(t *testing.T) {
		t.Parallel()
		r := newKeptRig(t, true)
		r.diverged()
		r.daily(0, 22)
		if r.asked != 0 {
			t.Errorf("asked %d times before day 23", r.asked)
		}
		for m := range 180 {
			r.at(23*aDay + time.Duration(m)*time.Minute)
		}
		if r.asked != 3 {
			t.Errorf("asked %d times in three hours", r.asked)
		}
	})
	t.Run("databases nobody knows", func(t *testing.T) {
		t.Parallel()
		r := newKeptRig(t, false)
		name := r.diverged()
		r.daily(0, 29)
		r.n.trust.mu.Lock()
		r.n.trust.left = map[string]error{r.site: errors.New("an error")}
		r.n.trust.mu.Unlock()
		r.daily(30, 50)
		r.requireThere(name, "what this node has is not known")
		wantIn(t, "the log", r.logs.String(), "an error")
		r.n.trust.mu.Lock()
		r.n.trust.left = nil
		r.n.trust.mu.Unlock()
		r.at(50*aDay + time.Hour)
		r.requireGone(name, "it is known")
	})
}

func TestAfterAnExceptionSevenDaysAreLeft(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		end        int
		begin, off func(r *keptRig)
	}{
		"a lock lifted on day 60": {60,
			func(r *keptRig) {
				rewriteSite(r.t, r.dir, r.site, func(m *store.Meta) { m.Locked = &store.SiteLock{At: r.clk.Now(), By: store.LockByAdmin} })
			},
			func(r *keptRig) { rewriteSite(r.t, r.dir, r.site, func(m *store.Meta) { m.Locked = nil }) }},
		"the database back on day 40": {40,
			func(r *keptRig) { r.writer = func() (bool, error) { return true, nil } },
			func(r *keptRig) { r.writer = func() (bool, error) { return false, nil } }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newKeptRig(t, true)
			copy := r.diverged()
			r.at(0)
			c.begin(r)
			r.daily(1, c.end-1)
			before := len(r.mail.keyed(r.ending() + copy + ":end"))
			c.off(r)
			r.at(time.Duration(c.end) * aDay)
			sent := r.mail.keyed(r.ending() + copy + ":end")
			if len(sent) != before+1 || !strings.Contains(sent[before].subject, "deletes") || !strings.Contains(sent[before].subject, r.day(c.end+7)) {
				t.Errorf("mails %+v; want one more, of %s", sent, r.day(c.end+7))
			}
			if k := r.note(copy); !k.Since.Equal(r.start) || !k.Freed.Equal(r.start.Add(time.Duration(c.end)*aDay)) || k.Stay != "" {
				t.Errorf("the note: %+v", k)
			}
			r.open()
			r.endsAt(copy, time.Duration(c.end+7)*aDay, name)
		})
	}
	// One that ends early takes nothing from the 30 days, and adds nothing.
	t.Run("a lock lifted on day 10", func(t *testing.T) {
		t.Parallel()
		r := newKeptRig(t, false, func(m *store.Meta) { m.Locked = &store.SiteLock{At: time.Now(), By: store.LockByAdmin} })
		copy := r.diverged()
		r.daily(0, 9)
		rewriteSite(t, r.dir, r.site, func(m *store.Meta) { m.Locked = nil })
		r.daily(10, 22)
		wantMails(t, r.mail, r.ending()+copy+":end", 0, "day 22")
		r.daily(23, 29)
		r.endsAt(copy, 30*aDay, "locked for ten days")
	})
}

func TestALockedSiteKeepsItsCopies(t *testing.T) {
	t.Parallel()
	onBothRoles(t, func(t *testing.T, follower bool) {
		for _, held := range []bool{false, true} {
			t.Run(fmt.Sprintf("hold %v", held), func(t *testing.T) {
				lock := &store.SiteLock{At: time.Now(), By: store.LockByScanner}
				if held {
					lock.Hold = &store.LockHold{At: lock.At}
				}
				r := newKeptRig(t, follower, func(m *store.Meta) { m.Locked = lock })
				waits, short := r.diverged(), r.keep("00000002", dbreplica.Kept{Why: dbreplica.ReasonReplaced, Since: r.start})
				r.daily(0, 100)
				for _, copy := range []string{waits, short} {
					r.requireThere(copy, "day 100")
					if k := r.note(copy); k.Stay != dbreplica.ReasonLocked {
						t.Errorf("the note: %+v", k)
					}
				}
				if held { // the hold is released, and the lock stays
					rewriteSite(t, r.dir, r.site, func(m *store.Meta) { m.Locked.Hold = nil })
					r.daily(101, 120)
					r.requireThere(waits, "day 120")
				}
				if got := r.mail.kind(":end"); len(got) != 0 {
					t.Errorf("mailed %+v", got)
				}
				rewriteSite(t, r.dir, r.site, func(m *store.Meta) { m.Locked = nil })
				r.at(121 * aDay)
				if got := r.mail.kind(":end"); len(got) != 1 {
					t.Errorf("after the lock %d mails", len(got))
				}
				r.at(128*aDay - time.Minute)
				r.requireThere(short, "seven days after the lock")
				r.at(128 * aDay)
				r.requireGone(waits, "after the lock")
				r.requireGone(short, "after the lock")
			})
		}
	})
}

func TestTheEndOfALockTakesTheCopies(t *testing.T) {
	t.Parallel()
	r := newKeptRig(t, false)
	name, locked := r.diverged(), r.start
	saveRecord(t, r.dir, r.site, dbreplica.Record{Folder: "db", Service: "db", Files: true, State: dbreplica.None, Since: r.start})
	rewriteSite(t, r.dir, r.site, func(m *store.Meta) { m.Locked = &store.SiteLock{At: locked, By: store.LockByAdmin} })
	st, err := store.New(r.dir, rigBase, 64<<20, 1000)
	if err != nil {
		t.Fatal(err)
	}
	st.SetLockRetention(180 * aDay)
	mysqlSite(t, r.dir) // the node has other sites
	purge := func(d time.Duration, want bool) {
		t.Helper()
		site, err := st.ByViewID(r.site)
		if err != nil {
			t.Fatal(err)
		}
		if gone, err := st.PurgeLocked(site, r.start.Add(d)); gone != want || err != nil {
			t.Fatalf("purged %v, %v", gone, err)
		}
	}
	r.daily(0, 5)
	r.at(180 * aDay)
	purge(180*aDay, false)
	r.requireThere(name, "day 180")
	purge(180*aDay+time.Minute, true)
	r.at(180*aDay + 2*time.Minute)
	r.requireGone(name, "the site is purged")
	if got := r.mail.kind(":end"); len(got) != 0 {
		t.Errorf("mailed %+v", got)
	}
}

// Such a node has none of the sites yet, and says so of none.
func TestANodeThatCopiesAnewDeletesNoCopies(t *testing.T) {
	t.Parallel()
	r := newKeptRig(t, true)
	waits, short := r.diverged(), r.keep("00000002", dbreplica.Kept{Why: dbreplica.ReasonReplaced, Since: r.start})
	r.at(0)
	away := filepath.Join(t.TempDir(), "site")
	move := func(from, to string) {
		t.Helper()
		if err := os.Rename(from, to); err != nil {
			t.Fatal(err)
		}
	}
	folder := filepath.Join(r.dir, "sites", r.site)
	move(folder, away)
	r.progress.set(func(p *repl.Progress) { p.Reconciled = false })
	r.daily(1, 100)
	r.progress.set(func(p *repl.Progress) {
		p.Reconciled, p.Pending = true, []repl.PendingUnit{{Unit: store.SiteUnit(r.site)}}
	})
	r.at(101 * aDay)
	for _, name := range []string{waits, short} {
		r.requireThere(name, "the site is not here yet")
		if k := r.note(name); k.Stay != "" {
			t.Errorf("the note: %+v", k)
		}
	}
	if got := r.mail.kind(":end"); len(got) != 0 {
		t.Errorf("mailed %+v", got)
	}
	move(away, folder)
	r.progress.set(func(p *repl.Progress) { p.Pending = nil })
	r.at(102 * aDay)
	r.requireGone(waits, "the site is here, and day 37 is long past")
	r.requireGone(short, "the site is here")
}

// A folder that a crash left half removed is no copy any more, whatever its
// dates would have been.
func TestARemovalThatWasCutIsFinished(t *testing.T) {
	t.Parallel()
	r := newKeptRig(t, false)
	name, other := r.diverged(), r.keep("00000001", dbreplica.Kept{Why: dbreplica.ReasonInTheWay, Waits: true, Since: r.start})
	if err := os.Rename(copyPath(r.dir, r.site, name), copyPath(r.dir, r.site, "gone-"+name)); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(copyPath(r.dir, r.site, other)); err != nil { // its note is left
		t.Fatal(err)
	}
	rep, err := Status(r.dir, containers.ComposeServices)
	if err != nil || len(rep.Copies) != 0 {
		t.Errorf("status lists %+v, %v", rep.Copies, err)
	}
	r.at(time.Minute)
	r.requireGone(name, "the next round")
	r.requireGone(other, "the next round")
	if got := r.mail.all(); len(got) != 0 {
		t.Errorf("mailed %+v", got)
	}
}

// Whoever comes second finds that the copy is not there any more, or that it is
// asked for. No copy is ever used of which something is missing.
func TestDeletingAndUsingAtOnce(t *testing.T) {
	t.Parallel()
	r := newKeptRig(t, false)
	used, deleted := 0, 0
	for i := range 40 {
		name := r.whole(r.keep(fmt.Sprintf("%08x", i), dbreplica.Kept{Why: dbreplica.ReasonReplaced, Since: r.start.Add(-8 * aDay)}))
		for f := range 5 {
			putFile(t, copyPath(r.dir, r.site, fmt.Sprintf("%s/app/t%d.ibd", name, f)), "a table")
		}
		inUse := copyPath(r.dir, r.site, fmt.Sprintf("d-%08x", i))
		var out string
		var uerr, terr error
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			if out, uerr = useOf(t, r.dir, "yes\n", r.site, name); uerr == nil {
				defer dbreplica.LockCopies(r.site)() // the writer's next round
				terr = dbreplica.TakeBack(r.dir, r.site, "db", name)
			}
		}()
		time.Sleep(time.Duration(i%8) * 500 * time.Microsecond)
		r.n.keptRound(t.Context())
		wg.Wait()
		if terr != nil && !errors.Is(terr, os.ErrNotExist) {
			t.Fatal(terr)
		}
		switch _, err := os.Lstat(inUse); {
		case err == nil:
			used++
			if got := filesBelow(t, inUse); len(got) != 7 {
				t.Errorf("a copy in use has %d of 7 files", len(got))
			}
		case os.IsNotExist(err):
			deleted++
			r.requireGone(name, "deleted")
			if uerr == nil && terr == nil {
				t.Errorf("it is neither used nor refused\n%s", out)
			}
		default:
			t.Fatal(err)
		}
		if err := dbreplica.EndUse(r.dir, r.site, dbreplica.Request{Folder: "db", Copy: name}); err != nil {
			t.Fatal(err)
		}
		os.RemoveAll(inUse)
	}
	t.Logf("%d used, %d deleted", used, deleted)
}

func TestStatusAlwaysShowsTheDay(t *testing.T) {
	t.Parallel()
	r := newKeptRig(t, false)
	waits := r.diverged()
	r.keep("00000002", dbreplica.Kept{Why: dbreplica.ReasonReplaced, Since: r.start})
	says := func(when string, want ...string) {
		t.Helper()
		rep, err := Status(r.dir, containers.ComposeServices)
		if err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		if err := printStatus(&b, rep, r.clk.Now()); err != nil {
			t.Fatal(err)
		}
		wantIn(t, when, b.String(), append(want, "\ncopies of databases that are out of use:\n")...)
		js, err := json.Marshal(rep)
		if err != nil {
			t.Fatal(err)
		}
		wantIn(t, when+", as JSON", string(js), `"site":"`+r.site+`"`, `"name":"`+waits+`"`)
	}
	line := func(name, why string, fate string) string {
		return "  " + r.site + ": db/" + name + ", service db, 13 B, " + why + ": " + fate + "\n"
	}
	short := "kept-" + r.start.UTC().Format("20060102") + "-00000002"
	diverged, replaced := dbreplica.ReasonDiverged.Text(), dbreplica.ReasonReplaced.Text()
	// Before any round, too: the node may not run.
	says("at once", line(waits, diverged, "is deleted on "+r.day(30)), line(short, replaced, "is deleted on "+r.day(7)))
	r.daily(0, 7)
	r.at(25 * aDay) // the mail goes out late
	says("warned on day 25", line(waits, diverged, "is deleted on "+r.day(32)))
	rewriteSite(t, r.dir, r.site, func(m *store.Meta) { m.Locked = &store.SiteLock{At: r.clk.Now(), By: store.LockByAdmin} })
	r.at(26 * aDay)
	says("locked", line(waits, diverged, "stays: the site is locked"))
	rewriteSite(t, r.dir, r.site, func(m *store.Meta) { m.Locked = nil })
	r.mail.setFails(true)
	r.at(40 * aDay)
	says("unlocked", line(waits, diverged, "is deleted on "+r.day(47)))
	r.at(48 * aDay)
	says("without a mailer", line(waits, diverged, "was to be deleted on "+r.day(47)+", waits for its mail until "+r.day(54)))
	r.clk.Advance(10 * aDay)
	says("nobody runs", line(waits, diverged, "was to be deleted on "+r.day(54)+"; the log of this node says why it is still there"))
	if err := os.Remove(copyPath(r.dir, r.site, waits+".json")); err != nil {
		t.Fatal(err)
	}
	says("no note", line(waits, "nobody knows why it was kept", "stays: nobody knows since when it is out of use"))
}

func TestLeavingRefusesWhileCopiesWait(t *testing.T) {
	t.Parallel()
	leave := func(r *keptRig, args ...string) (string, error) {
		r.t.Helper()
		return cliRun{}.run(r.t, r.dir, append([]string{"leave"}, args...)...)
	}
	refused := func(r *keptRig, args []string, want ...string) {
		r.t.Helper()
		_, err := leave(r, args...)
		if err == nil {
			r.t.Fatalf("leave %v went on", args)
		}
		wantIn(r.t, "the refusal", err.Error(), append(want, "--delete-copies")...)
		if exists(r.t, r.dir, LeftFile) || !exists(r.t, r.dir, StateFile) {
			r.t.Error("the node left")
		}
	}
	t.Run("a follower", func(t *testing.T) {
		t.Parallel()
		r := newKeptRig(t, true)
		waits, short := r.diverged(), r.keep("00000002", dbreplica.Kept{Why: dbreplica.ReasonReplaced, Since: r.start})
		for _, args := range [][]string{nil, {"--force"}} {
			refused(r, args, r.site, "db/"+waits, r.day(30))
		}
		r.requireThere(waits, "a leave that was refused")
		if out, err := leave(r, "--force", "--delete-copies"); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		r.requireGone(waits, "left")
		r.requireGone(short, "left")
	})
	t.Run("the last writer", func(t *testing.T) {
		t.Parallel()
		r := newKeptRig(t, false)
		if _, err := Remove(r.dir, "node-b"); err != nil {
			t.Fatal(err)
		}
		waits := r.diverged()
		refused(r, nil, r.site, "db/"+waits)
		refused(r, []string{"--force"}, r.site, "db/"+waits)
		if _, err := leave(r, "--delete-copies"); err != nil {
			t.Fatal(err)
		}
		r.requireGone(waits, "left")
	})
	t.Run("one that is kept as evidence", func(t *testing.T) {
		t.Parallel()
		r := newKeptRig(t, true, func(m *store.Meta) { m.Locked = &store.SiteLock{At: time.Now(), By: store.LockByAdmin} })
		short := r.keep("00000002", dbreplica.Kept{Why: dbreplica.ReasonReplaced, Since: r.start})
		r.at(0)
		refused(r, []string{"--force"}, "db/"+short, "the site is locked")
	})
	t.Run("one that nobody waits for", func(t *testing.T) {
		t.Parallel()
		r := newKeptRig(t, true)
		r.keep("00000002", dbreplica.Kept{Why: dbreplica.ReasonReplaced, Since: r.start})
		if _, err := leave(r, "--force"); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("copies that cannot be listed", func(t *testing.T) {
		t.Parallel()
		r := newKeptRig(t, true)
		name := r.keep("00000002", dbreplica.Kept{Why: dbreplica.ReasonReplaced, Since: r.start})
		if err := errors.Join(os.Remove(copyPath(r.dir, r.site, name+".json")), os.MkdirAll(copyPath(r.dir, r.site, name+".json/x"), 0o755)); err != nil {
			t.Fatal(err)
		}
		refused(r, []string{"--force"})
	})
}

// A deleted site is gone for good on every node, and so is what was kept of its
// databases.
// What a follower hears from a running writer.
func TestAskingTheWriterForADatabase(t *testing.T) {
	t.Parallel()
	w, fs, root := bootCluster(t, 1, quietRuns, func(r *rig) {
		r.writerOpts = func(o *Options) { o.testHeldEvery = 50 * time.Millisecond }
	})
	f, site := fs[0], root.Sites["container"].ViewID
	waitSynced(t, w, f, 2*time.Minute)
	if a, err := f.node.askWriterLacks(t.Context(), site); a.lacks || a.locked || err != nil {
		t.Errorf("a site that the writer has: %+v, %v", a, err)
	}
	if a, err := f.node.askWriterLacks(t.Context(), ids.New()); a.lacks || err == nil {
		t.Errorf("a site that the writer does not know: %+v, %v", a, err)
	}
	if _, err := f.node.askWriterLacks(t.Context(), ids.New()); !errors.Is(err, errSiteUnknown) {
		t.Errorf("a site that the writer does not have: %v", err)
	}
	saveRecord(t, w.dir, site, aReplica("db", time.Now()))
	waitFor(t, time.Minute, "the writer to hold the site back", func() bool {
		a, err := f.node.askWriterLacks(t.Context(), site)
		return a.lacks && err == nil
	})
	// The other members' clocks are known from their answers.
	for _, n := range []*testNode{w, f} {
		waitFor(t, time.Minute, "an answer with a date", func() bool { return n.node.clocksKnown() > 0 })
		if who, ahead := n.node.clockAhead(); ahead != 0 {
			t.Errorf("%s is %v ahead of %s", n.node.Self().Name, ahead, who)
		}
	}
	// Somebody locks the site: the answer says it.
	s, err := root.Store.ByViewID(site)
	if err != nil {
		t.Fatal(err)
	}
	if err := dbreplica.RemoveRecord(w.dir, site, "db"); err != nil {
		t.Fatal(err)
	}
	if _, err := root.Store.SetLock(s, &store.SiteLock{At: time.Now(), By: store.LockByAdmin}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, time.Minute, "the writer to say that the site is locked", func() bool {
		a, err := f.node.askWriterLacks(t.Context(), site)
		return a.locked && err == nil
	})
	w.stop()
	if a, err := f.node.askWriterLacks(t.Context(), site); a.lacks || err == nil {
		t.Errorf("a writer that is off: %+v, %v", a, err)
	}
}

func TestADeletedSiteTakesItsCopiesOnEveryNode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the held round reads every site's meta.json all the time here, and Windows does not replace a file that is open")
	}
	t.Parallel()
	every := func(o *Options) { o.testHeldEvery = 50 * time.Millisecond }
	w, fs, root := bootCluster(t, 2, quietRuns, func(r *rig) { r.writerOpts, r.followerOpts = every, every })
	off, without := fs[0], fs[1]
	for _, f := range fs {
		waitSynced(t, w, f, 2*time.Minute)
	}
	c := root.Sites["container"]
	keep := func(n *testNode, site string) {
		t.Helper()
		now := time.Now()
		for hex, k := range map[string]dbreplica.Kept{
			"0123abcd": {Why: dbreplica.ReasonDiverged, Waits: true, Since: now},
			"00000002": {Why: dbreplica.ReasonReplaced, Since: now},
		} {
			putFile(t, copyPath(n.dir, site, "d-"+hex+"/ibdata1"), "x")
			if err := dbreplica.Keep(n.dir, site, "db", "d-"+hex, k); err != nil {
				t.Fatal(err)
			}
		}
	}
	nodes := []*testNode{w, off, without}
	for _, n := range nodes {
		keep(n, c.ViewID)
		saveRecord(t, n.dir, c.ViewID, dbreplica.Record{Folder: "db", Service: "db", Data: "d-89abcdef", Files: true, State: dbreplica.Seeding, Since: time.Now()})
		putFile(t, filepath.Join(n.dir, "cluster", "node", "databases", c.ViewID, "db", "note"), "x")
	}
	copies := func(n *testNode) int {
		list, err := dbreplica.ListKept(n.dir, c.ViewID)
		if err != nil {
			t.Fatal(err)
		}
		return len(list)
	}
	off.stop()
	without.stop()
	o := without.opts
	o.ContainersOff = true
	without = bootNode(t, without.dir, without.addr, o)
	// A site that is only out of use for a while keeps them.
	if copies(w) != 2 || copies(without) != 2 {
		t.Fatalf("%d and %d copies before the site is deleted", copies(w), copies(without))
	}
	if err := root.Store.Delete(c); err != nil {
		t.Fatal(err)
	}
	waitFor(t, time.Minute, "the copies to go", func() bool { return copies(w) == 0 && copies(without) == 0 })
	waitFor(t, time.Minute, "all of the site to go where no containers run", func() bool {
		return !exists(t, without.dir, "cluster/node/replicas/"+c.ViewID) && !exists(t, without.dir, "cluster/node/databases/"+c.ViewID)
	})
	// Whoever runs the containers takes the replica out of its server's hands first.
	if _, ok, err := dbreplica.Load(w.dir, c.ViewID, "db"); !ok || err != nil {
		t.Errorf("the record on a node with containers: %v, %v", ok, err)
	}
	if copies(off) != 2 {
		t.Errorf("%d copies on a node that is off", copies(off))
	}
	off = bootNode(t, off.dir, off.addr, off.opts)
	waitFor(t, time.Minute, "the copies to go on the node that was off", func() bool {
		return copies(off) == 0 && !exists(t, off.dir, "cluster/node/databases/"+c.ViewID)
	})
}

// An account is deleted site by site. One of its sites that is locked keeps the
// whole account, and so its copies.
func TestADeletedAccountTakesTheCopiesOfItsSites(t *testing.T) {
	t.Parallel()
	r := newKeptRig(t, false)
	st, err := store.New(r.dir, rigBase, 64<<20, 1000)
	if err != nil {
		t.Fatal(err)
	}
	account, copies := ids.New(), map[string]string{}
	sites := []string{r.site, mysqlSite(t, r.dir), mysqlSite(t, r.dir), mysqlSite(t, r.dir)}
	for i, site := range sites {
		r.site = site
		putFile(t, inSite(r.dir, site, "db", "ibdata1"), "x")
		rewriteSite(t, r.dir, site, func(m *store.Meta) {
			if m.OwnerAccountID = account; i == 3 {
				m.OwnerAccountID = ids.New()
			}
		})
		copies[site] = r.diverged()
	}
	r.at(0)
	for _, site := range sites[:3] {
		s, err := st.ByViewID(site)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.DeleteIfOwner(s, account); err != nil {
			t.Fatal(err)
		}
	}
	r.at(time.Minute)
	for i, site := range sites {
		if r.site = site; i < 3 {
			r.requireGone(copies[site], "a site of the account")
		} else {
			r.requireThere(copies[site], "another account's site")
		}
	}
}

// What a node without containers noted about the databases of a site goes with
// the site, and not before.
func TestTheNotesOfASiteThatIsThereStay(t *testing.T) {
	t.Parallel()
	onBothRoles(t, func(t *testing.T, follower bool) {
		r := newKeptRig(t, follower)
		r.off = true
		r.open()
		if err := dbreplica.SetStarted(r.dir, r.site, "db"); err != nil {
			t.Fatal(err)
		}
		if err := dbreplica.SetNote(r.dir, r.site, "db", dbreplica.NoteWithoutSettings, ""); err != nil {
			t.Fatal(err)
		}
		r.daily(0, 2)
		started, err := dbreplica.Started(r.dir, r.site, "db")
		_, gap, err2 := dbreplica.ReadNote(r.dir, r.site, "db", dbreplica.NoteWithoutSettings)
		if !started || !gap || err != nil || err2 != nil {
			t.Errorf("started %v (%v), without settings %v (%v)\n%s", started, err, gap, err2, r.logs.String())
		}
	})
}

// A replica that the site's files do not have yet may be all there is of the
// database, and leaving deletes it.
func TestLeavingRefusesForTheOnlyCompleteCopy(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		follower bool
		args     []string
	}{
		"the last writer":                  {false, nil},
		"the last writer, by force":        {false, []string{"--force"}},
		"a follower by force":              {true, []string{"--force"}},
		"a follower that reaches nobody":   {true, nil},
		"the last writer, unreadable note": {false, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newKeptRig(t, c.follower)
			if !c.follower {
				if _, err := Remove(r.dir, "node-b"); err != nil {
					t.Fatal(err)
				}
			}
			rec := aReplica("db", r.start)
			rec.Data = "d-89abcdef"
			saveRecord(t, r.dir, r.site, rec)
			if strings.Contains(name, "unreadable") {
				putFile(t, recordPath(r.dir, r.site, "db"), `{"folder":`)
			}
			only := copyPath(r.dir, r.site, "d-89abcdef/ibdata1")
			putFile(t, only, "the only one")
			leave := func(args ...string) error {
				_, err := cliRun{}.run(t, r.dir, append([]string{"leave"}, args...)...)
				return err
			}
			err := leave(c.args...)
			if err == nil {
				t.Fatal("it left")
			}
			service := "service db"
			if strings.Contains(name, "unreadable") {
				service = "service unknown"
			}
			wantIn(t, "the refusal", err.Error(), r.site, service, "not in the site's files", "--delete-copies")
			if b, err := os.ReadFile(only); err != nil || string(b) != "the only one" {
				t.Errorf("the replica has %q, %v", b, err)
			}
			if !c.follower || len(c.args) > 0 {
				if err := leave(append(c.args, "--delete-copies")...); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	t.Run("the site's files have it", func(t *testing.T) {
		t.Parallel()
		r := newKeptRig(t, true)
		rec := aReplica("db", r.start)
		rec.Data, rec.Use, rec.State, rec.Exclude, rec.Files = "d-89abcdef", dbreplica.UseFiles, dbreplica.Seeding, false, true
		saveRecord(t, r.dir, r.site, rec)
		putFile(t, copyPath(r.dir, r.site, "d-89abcdef/ibdata1"), "a second one")
		if _, err := (cliRun{}).run(t, r.dir, "leave", "--force"); err != nil {
			t.Fatal(err)
		}
	})
}

// A follower may not have heard of a lock yet: the writer's answer counts.
func TestAFollowerGoesByTheWritersLock(t *testing.T) {
	t.Parallel()
	r := newKeptRig(t, true)
	waits, short := r.diverged(), r.keep("00000002", dbreplica.Kept{Why: dbreplica.ReasonReplaced, Since: r.start})
	r.locked = true
	r.clk.Advance(40 * aDay)
	r.open()
	r.progress.set(func(p *repl.Progress) { p.Reconciled = false })
	r.n.keptRound(t.Context())
	r.requireThere(waits, "the writer says the site is locked")
	r.requireThere(short, "the writer says the site is locked")
	if k := r.note(waits); k.Stay != dbreplica.ReasonLocked {
		t.Errorf("the note: %+v", k)
	}
	r.daily(41, 60)
	r.requireThere(waits, "day 60")
	if k := r.note(waits); k.Stay != dbreplica.ReasonLocked || !k.Freed.IsZero() {
		t.Errorf("the note: %+v", k)
	}
}

// Another member's clock says when this node's is far ahead.
func TestAClockAheadOfAMemberDeletesNothing(t *testing.T) {
	t.Parallel()
	onBothRoles(t, func(t *testing.T, follower bool) {
		r := newKeptRig(t, follower)
		waits := r.diverged()
		r.daily(0, 1)
		r.clk.Advance(60 * aDay)
		r.open()
		r.n.noteClock(r.other, 60*aDay)
		for h := range 48 {
			r.at(61*aDay + time.Duration(h)*time.Hour)
		}
		r.requireThere(waits, "a member's clock is two months behind this one")
		if k := r.note(waits); !k.Warned.IsZero() || !k.Freed.IsZero() {
			t.Errorf("the note: %+v", k)
		}
		if n := r.lines("ERROR", "ahead of"); n != 2 {
			t.Errorf("%d lines in two days\n%s", n, r.logs.String())
		}
		r.n.noteClock(r.other, time.Minute)
		r.at(63 * aDay)
		r.requireThere(waits, "the clocks have just agreed, and nobody was told")
		if m := wantMails(t, r.mail, r.ending()+waits+":end", 1, "they agree"); !strings.Contains(m[0].subject, r.day(70)) {
			t.Errorf("the subject %q does not name %s", m[0].subject, r.day(70))
		}
		r.endsAt(waits, 70*aDay, "a week after they agreed")
	})
}

// What only a record names as replaced is out of use like a kept copy.
func TestACopyThatOnlyTheRecordNames(t *testing.T) {
	t.Parallel()
	const old = "d-89abcdef"
	rig := func(t *testing.T, off bool) *keptRig {
		r := newKeptRig(t, true)
		saveRecord(t, r.dir, r.site, dbreplica.Record{Folder: "db", Service: "db", State: dbreplica.Seeding, Reason: dbreplica.ReasonInterrupted,
			Old: old, OldSince: r.start, Since: r.start})
		putFile(t, copyPath(r.dir, r.site, old+"/ibdata1"), "copy 89abcdef")
		r.off = off
		r.open()
		return r
	}
	for _, off := range []bool{false, true} {
		t.Run(fmt.Sprintf("status and leave, containers off %v", off), func(t *testing.T) {
			t.Parallel()
			r := rig(t, off)
			rep, err := Status(r.dir, containers.ComposeServices)
			if err != nil || len(rep.Copies) != 1 || rep.Copies[0].Name != old || !rep.Copies[0].Waits {
				t.Errorf("status lists %+v, %v", rep.Copies, err)
			}
			_, err = cliRun{}.run(t, r.dir, "leave", "--force")
			if err == nil || !strings.Contains(err.Error(), old) {
				t.Errorf("leave: %v", err)
			}
		})
	}
	t.Run("without containers it is put aside, mailed and ended", func(t *testing.T) {
		t.Parallel()
		r := rig(t, true)
		name := "kept-" + r.start.UTC().Format("20060102") + "-89abcdef"
		r.at(0)
		r.requireThere(name, "put aside")
		rec, ok, err := dbreplica.Load(r.dir, r.site, "db")
		if !ok || err != nil || rec.Old != "" || !rec.OldSince.IsZero() {
			t.Errorf("the record: %+v, %v, %v", rec, ok, err)
		}
		wantMails(t, r.mail, r.ending()+name+":begin", 1, "it begins to wait")
		r.daily(1, 29)
		wantMails(t, r.mail, r.ending()+name+":end", 1, "day 29")
		r.endsAt(name, 30*aDay, "the copy")
	})
	// A container may still hold it where containers run.
	t.Run("with containers it stays where it is", func(t *testing.T) {
		t.Parallel()
		r := rig(t, false)
		r.daily(0, 60)
		if b, err := os.ReadFile(copyPath(r.dir, r.site, old+"/ibdata1")); err != nil || string(b) != "copy 89abcdef" {
			t.Errorf("it has %q, %v", b, err)
		}
	})
}

// A folder of all sites that is empty says nothing: its disk may be missing.
func TestAnEmptyFolderOfAllSitesDeletesNothing(t *testing.T) {
	t.Parallel()
	r := newKeptRig(t, false)
	name := r.diverged()
	r.at(0)
	if err := errors.Join(os.RemoveAll(filepath.Join(r.dir, "sites")), os.Mkdir(filepath.Join(r.dir, "sites"), 0o755)); err != nil {
		t.Fatal(err)
	}
	r.open()
	r.at(time.Minute)
	r.requireThere(name, "no site at all is there")
}

// Containers off: a replica that nothing takes over serves nobody.
func TestWithoutContainersAReplicaServesNobody(t *testing.T) {
	t.Parallel()
	r := newKeptRig(t, false)
	r.off = true
	r.open()
	copy := r.diverged()
	rec := aReplica("db", r.start)
	rec.Data = "d-89abcdef"
	saveRecord(t, r.dir, r.site, rec)
	putFile(t, copyPath(r.dir, r.site, "d-89abcdef/ibdata1"), "x")
	r.daily(0, 30)
	r.requireThere(copy, "day 30")
	if k := r.note(copy); k.Stay != dbreplica.ReasonOnlyCopy {
		t.Errorf("the note: %+v", k)
	}
	wantMails(t, r.mail, r.ending()+copy+":end", 1, "day 30")
}

// The writer is asked while nobody is kept from the site's copies.
func TestTheWriterIsAskedWithoutTheLockOnTheCopies(t *testing.T) {
	t.Parallel()
	r := newKeptRig(t, true)
	name := r.keep("0123abcd", dbreplica.Kept{Why: dbreplica.ReasonReplaced, Since: r.start})
	held := false
	r.writer = func() (bool, error) {
		free := make(chan struct{})
		go func() { dbreplica.LockCopies(r.site)(); close(free) }()
		select {
		case <-free:
		case <-time.After(2 * time.Second):
			held = true
		}
		return false, nil
	}
	r.at(7 * aDay)
	r.requireGone(name, "its time is over")
	if held || r.asked == 0 {
		t.Errorf("asked %d times, with the lock held: %v", r.asked, held)
	}
}

// A writer that is away for some minutes does not move a day.
func TestAWriterThatIsAwayForMinutesMovesNoDay(t *testing.T) {
	t.Parallel()
	r := newKeptRig(t, true)
	name := r.diverged()
	r.daily(0, 24)
	r.writer = func() (bool, error) { return false, errors.New("no route") }
	r.clk.Advance(aDay)
	r.progress.set(func(p *repl.Progress) { p.Contact = r.clk.Now().Add(-6 * time.Minute) })
	r.n.keptRound(t.Context())
	if k := r.note(name); k.Stay != "" {
		t.Errorf("the note: %+v", k)
	}
}

// An answer that does not say whether the site is locked decides nothing.
func TestAnAnswerWithoutTheLockDecidesNothing(t *testing.T) {
	t.Parallel()
	for name, meta := range map[string][]byte{"none": nil, "cut off": []byte(`{"id":`), "not one": []byte("<html>")} {
		if a, err := keptSiteSays(repl.SiteAnswer{Exists: true, Meta: meta}); err == nil {
			t.Errorf("%s: %+v", name, a)
		}
	}
	if a, err := keptSiteSays(repl.SiteAnswer{Meta: []byte("{}")}); err == nil {
		t.Errorf("a site the writer does not have: %+v", a)
	}
}

// The last site of a node leaves its folder of all sites empty, as a disk that
// is not there does. A follower asks the writer; a writer says how to delete.
func TestTheLastSiteWasDeleted(t *testing.T) {
	t.Parallel()
	gone := func(t *testing.T, follower bool) (*keptRig, string) {
		r := newKeptRig(t, follower)
		name := r.diverged()
		r.at(0)
		if err := os.RemoveAll(filepath.Join(r.dir, "sites", r.site)); err != nil {
			t.Fatal(err)
		}
		return r, name
	}
	for what, c := range map[string]struct {
		says func() (bool, error)
		goes bool
	}{
		"the writer does not have it": {func() (bool, error) { return false, errSiteUnknown }, true},
		"the writer has it":           {func() (bool, error) { return false, nil }, false},
		"the writer holds it back":    {func() (bool, error) { return true, nil }, false},
		"the writer does not answer":  {func() (bool, error) { return false, errors.New("no route") }, false},
	} {
		t.Run("a follower, "+what, func(t *testing.T) {
			t.Parallel()
			r, name := gone(t, true)
			r.writer = c.says
			r.at(time.Minute)
			if c.goes {
				r.requireGone(name, what)
			} else {
				r.daily(1, 60)
				r.requireThere(name, what)
			}
		})
	}
	t.Run("a writer", func(t *testing.T) {
		t.Parallel()
		r, name := gone(t, false)
		r.daily(1, 60)
		r.requireThere(name, "the disk may be missing")
		wantIn(t, "the log", r.logs.String(), "sitebin cluster replica forget "+r.site+" <copy>")
		if out, err := forget(t, r.dir, "yes\n", r.site, "db/"+name); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		r.requireGone(name, "forgotten")
	})
}

// What a record names as replaced: cut moves, a forget at the same time, and why.
func TestPuttingAsideWhatARecordNames(t *testing.T) {
	t.Parallel()
	const old = "d-89abcdef"
	rig := func(t *testing.T, rec dbreplica.Record) *keptRig {
		r := newKeptRig(t, true)
		saveRecord(t, r.dir, r.site, rec)
		putFile(t, copyPath(r.dir, r.site, old+"/ibdata1"), "copy 89abcdef")
		r.off = true
		r.open()
		return r
	}
	record := func(r time.Time, why dbreplica.Reason) dbreplica.Record {
		return dbreplica.Record{Folder: "db", Service: "db", State: dbreplica.Seeding, Reason: why, Old: old, OldSince: r, Since: r}
	}
	start := newFakeClock().Now()
	name := func(r *keptRig) string { return "kept-" + r.start.UTC().Format("20060102") + "-89abcdef" }
	t.Run("cut after the rename", func(t *testing.T) {
		t.Parallel()
		r := rig(t, record(start, dbreplica.ReasonInterrupted))
		if err := dbreplica.Keep(r.dir, r.site, "db", old, dbreplica.Kept{Why: dbreplica.ReasonInterrupted, Waits: true, Since: r.start}); err != nil {
			t.Fatal(err)
		}
		r.at(0)
		if rec, ok, err := dbreplica.Load(r.dir, r.site, "db"); !ok || err != nil || rec.Old != "" {
			t.Errorf("the record: %+v, %v, %v", rec, ok, err)
		}
		r.requireThere(name(r), "it was put aside already")
	})
	t.Run("forgotten meanwhile", func(t *testing.T) {
		t.Parallel()
		r := rig(t, record(start, dbreplica.ReasonInterrupted))
		r.n.kept.beforeSave = func() {
			if err := errors.Join(dbreplica.SetStarted(r.dir, r.site, "db"), dbreplica.RemoveRecord(r.dir, r.site, "db")); err != nil {
				t.Error(err)
			}
		}
		r.at(0)
		if rec, ok, err := dbreplica.Load(r.dir, r.site, "db"); ok || err != nil {
			t.Errorf("the record is back: %+v, %v", rec, err)
		}
	})
	t.Run("a started database with a replica keeps its record", func(t *testing.T) {
		t.Parallel()
		rec := record(start, dbreplica.ReasonInterrupted)
		rec.Data = "d-0123abcd"
		r := rig(t, rec)
		if err := dbreplica.SetStarted(r.dir, r.site, "db"); err != nil {
			t.Fatal(err)
		}
		r.at(0)
		if got, ok, err := dbreplica.Load(r.dir, r.site, "db"); !ok || err != nil || got.Data != rec.Data || got.Old != "" {
			t.Errorf("the record: %+v, %v, %v", got, ok, err)
		}
	})
	for why, want := range map[dbreplica.Reason]dbreplica.Reason{
		dbreplica.ReasonInterrupted:  dbreplica.ReasonInterrupted,
		dbreplica.ReasonOlderVersion: dbreplica.ReasonOlderVersion,
		dbreplica.ReasonNoCopy:       dbreplica.ReasonReplaced,
	} {
		t.Run("why: "+string(why), func(t *testing.T) {
			t.Parallel()
			r := rig(t, record(start, why))
			rep, err := Status(r.dir, containers.ComposeServices)
			if err != nil || len(rep.Copies) != 1 || rep.Copies[0].Why != want {
				t.Errorf("status lists %+v, %v", rep.Copies, err)
			}
			var b strings.Builder
			if err := printStatus(&b, rep, r.clk.Now()); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(b.String(), "deletes one now") {
				t.Errorf("status names a command that refuses:\n%s", b.String())
			}
			r.at(0)
			if k := r.note(name(r)); k.Why != want {
				t.Errorf("the note: %+v", k)
			}
		})
	}
}

// A leave that cannot reach the writer does not try once per database.
func TestLeavingAsksAnUnreachableWriterOnce(t *testing.T) {
	t.Parallel()
	r := newKeptRig(t, true)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var asked atomic.Int32
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			asked.Add(1)
			c.Close()
		}
	}()
	rewriteState(t, r.dir, func(s *State) {
		s.Nodes[slices.IndexFunc(s.Nodes, func(e NodeEntry) bool { return e.ID == s.Writer })].Address = l.Addr().String()
		s.Revision++
	})
	sites := []string{r.site, mysqlSite(t, r.dir), mysqlSite(t, r.dir)}
	for _, site := range sites {
		rec := aReplica("db", r.start)
		rec.Data = "d-89abcdef"
		saveRecord(t, r.dir, site, rec)
		putFile(t, copyPath(r.dir, site, "d-89abcdef/ibdata1"), "x")
	}
	_, err = cliRun{}.run(t, r.dir, "leave")
	if err == nil {
		t.Fatal("it left")
	}
	wantIn(t, "the refusal", err.Error(), sites...)
	if n := asked.Load(); n != 1 {
		t.Errorf("the writer was tried %d times", n)
	}
}
