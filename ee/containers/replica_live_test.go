//go:build ee

// Database replicas against a real Engine and the pinned MySQL image; see
// replica_live_harness_test.go for what they need. Without CONTAINER_LIVE_TEST
// they are skipped.

package containers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/internal/ext"
)

func TestLiveReplicaSeedsAndFollows(t *testing.T) {
	l := newLive(t)
	a, b := l.nodes["a"], l.nodes["b"]
	l.write(a, "")
	l.add(lvSite, oneDatabase)
	l.table(lvSite)
	l.insert(l.db(lvSite), 1, 200)
	l.follow(b, false)
	w := l.load(l.db(lvSite), 1000) // goes on while the clone is made
	l.replicated(b, lvSite)
	acked := w.end()
	l.insert(l.db(lvSite), 201, 210)
	l.caughtUp(b, lvSite, "db")
	r := lvReplica(b, lvSite, "db")
	l.once(r, append(lvRange(1, 210), acked...))
	if _, err := os.Stat(filepath.Join(b.dir, "sites", lvSite, "files", "db")); err == nil {
		t.Error("the follower still has the database's folder among the site's files")
	}
	if out, err := dbreplica.Excluded(b.dir, lvSite); err != nil || !slices.Contains(out, "db") {
		t.Errorf("left out of the copies: %v, %v", out, err)
	}
	if n := l.eng.clones.Load(); n != 1 {
		t.Errorf("%d clones", n)
	}
}

func TestLiveSwitchoverLosesNothing(t *testing.T) {
	l, a, b := pair(t)
	all := lvRange(1, 10)
	for i, to := range []*lvNode{b, a} {
		from := 1000 * (i + 1)
		w := l.load(l.db(lvSite), from)
		l.switchover(to)
		acked := w.end()
		all = append(all, acked...)
		l.once(l.db(lvSite), all)
		other := a
		if to == a {
			other = b
		}
		l.insert(l.db(lvSite), from+900, from+905)
		all = append(all, lvRange(from+900, from+905)...)
		l.replicated(other, lvSite)
		l.caughtUp(other, lvSite, "db")
		l.once(lvReplica(other, lvSite, "db"), all)
	}
	// The first one only: each old writer goes on from what it has.
	if n := l.eng.clones.Load(); n != 1 {
		t.Errorf("%d clones", n)
	}
}

func TestLivePromotionStartsFromTheReplica(t *testing.T) {
	l, _, b := pair(t)
	w := l.load(l.db(lvSite), 1000)
	time.Sleep(5 * time.Second)
	l.promote(b, "db")
	acked := w.end()
	have := l.rows(l.db(lvSite))
	for _, n := range lvRange(1, 10) {
		if have[n] != 1 {
			t.Errorf("row %d is there %d times", n, have[n])
		}
	}
	last := 999
	for have[last+1] == 1 {
		last++
	}
	if len(have) != 10+last-999 || last > acked[len(acked)-1]+1 || last < 1000 {
		t.Errorf("not a prefix of the acknowledged rows: %d rows, up to %d, acknowledged up to %d", len(have), last, acked[len(acked)-1])
	}
	t.Logf("of %d acknowledged rows %d are there", len(acked), last-999)
	if out := l.sql(l.db(lvSite), "CHECK TABLE appdb.t"); !strings.HasSuffix(out, "OK") {
		t.Errorf("CHECK TABLE: %s", out)
	}
}

// stopped runs fn while Sitebin on the writer is ended and the database is
// stopped, as an operator does who puts a data folder in place.
func (l *lv) stopped(fn func(datadir string)) {
	l.t.Helper()
	n := l.writerNode()
	n.halt()
	if err := l.eng.ContainerStop(context.Background(), l.db(lvSite), time.Minute); err != nil {
		l.t.Fatal(err)
	}
	fn(filepath.Join(n.dir, "sites", lvSite, "files", "db"))
	if err := l.eng.ContainerStart(context.Background(), l.db(lvSite)); err != nil {
		l.t.Fatal(err)
	}
	l.write(n, "")
	l.running(lvSite, "db")
}

// restoreOlder leaves node b with a replica that is ahead of the database, whose
// folder was put back to what it was twenty rows earlier.
func restoreOlder(t *testing.T) (l *lv, a, b *lvNode) {
	t.Helper()
	l, a, b = pair(t)
	old := filepath.Join(a.dir, "older")
	l.stopped(func(dir string) {
		if err := lvCopyDir(dir, old); err != nil {
			t.Fatal(err)
		}
	})
	l.insert(l.db(lvSite), 11, 30)
	l.caughtUp(b, lvSite, "db")
	l.stopped(func(dir string) {
		if err := lvCopyDir(old, dir); err != nil {
			t.Fatal(err)
		}
	})
	l.until("the replica to be found diverged", lvWait, func() bool { return b.sawState("diverged") })
	l.replicated(b, lvSite)
	l.insert(l.db(lvSite), 100, 105)
	l.caughtUp(b, lvSite, "db")
	return l, a, b
}

func TestLiveRestoredDatabaseIsSeededAgain(t *testing.T) {
	l, _, b := restoreOlder(t)
	r := lvReplica(b, lvSite, "db")
	want := append(lvRange(1, 10), lvRange(100, 105)...)
	l.once(r, want)
	if have := l.rows(r); len(have) != len(want) {
		t.Errorf("the replica has rows the database has not: %v", have)
	}
	if n := l.eng.clones.Load(); n != 2 {
		t.Errorf("%d clones", n)
	}
}

// The copy that waits is put in use, and then the database it replaced, which
// never was a replica.
func TestLiveAKeptCopyIsUsedAndThenTheOneItReplaced(t *testing.T) {
	l, _, b := restoreOlder(t)
	kept := func(skip string) (name string) {
		l.until("a kept copy", lvWait, func() bool {
			all, err := dbreplica.ListKept(b.dir, lvSite)
			if err != nil {
				return false
			}
			for _, k := range all {
				if k.Name != skip {
					name = k.Name
				}
			}
			return name != ""
		})
		return name
	}
	first := kept("")
	l.promote(b, "db")
	use := func(name string, has, lacks int) {
		t.Helper()
		if err := dbreplica.AskUse(b.dir, lvSite, dbreplica.Request{Folder: "db", Copy: name, At: time.Now()}); err != nil {
			t.Fatal(err)
		}
		l.kick(lvSite)
		l.until("the copy "+name+" to be in use", lvWait, func() bool {
			out, err := l.trySQL(l.db(lvSite), fmt.Sprintf("SELECT COUNT(*) FROM appdb.t WHERE n=%d", has))
			if err != nil || out != "1" {
				return false
			}
			out, err = l.trySQL(l.db(lvSite), fmt.Sprintf("SELECT COUNT(*) FROM appdb.t WHERE n=%d", lacks))
			return err == nil && out == "0"
		})
	}
	use(first, 30, 100)
	use(kept(first), 100, 30)
}

// seededAgain has the writer's history rewritten by statement and then grown
// past what it was.
func seededAgain(t *testing.T, statement func(had uint64) string) {
	t.Helper()
	l, a, b := pair(t)
	l.insert(l.db(lvSite), 11, 30)
	l.caughtUp(b, lvSite, "db")
	set, err := l.executed(l.db(lvSite))
	if err != nil {
		t.Fatal(err)
	}
	had := set.count()
	l.sql(l.db(lvSite), statement(had))
	l.insert(l.db(lvSite), 100, 100+2*int(had))
	l.until("the replica to be found diverged", lvWait, func() bool { return b.sawState("diverged") })

	// No switchover goes to it now.
	b.mu.Lock()
	b.handover = true
	b.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	m := a.manager()
	if err := m.Suspend(ctx); err != nil {
		t.Fatal(err)
	}
	check, over := context.WithTimeout(ctx, 3*time.Second)
	defer over()
	if err := b.replicas().CheckCheckpoints(check); err == nil {
		t.Error("a switchover would go to a node whose replica is not of this database")
	} else {
		t.Log(err)
	}
	b.mu.Lock()
	b.handover = false
	b.mu.Unlock()
	m.Unsuspend()
	l.sites.update(lvSite, func(cs *ext.ContainerSite) { cs.RestartSeq++ })
	l.kick(lvSite)
	l.running(lvSite, "db")

	l.until("the database to have its replica again", lvWait, func() bool {
		r := lvRecord(b, lvSite)
		return r.State == dbreplica.Replicating && l.eng.clones.Load() == 2
	})
	l.insert(l.db(lvSite), 2000, 2005)
	l.caughtUp(b, lvSite, "db")
	l.once(lvReplica(b, lvSite, "db"), lvRange(2000, 2005))
}

func TestLiveAResetHistoryIsFound(t *testing.T) {
	seededAgain(t, func(uint64) string { return "RESET BINARY LOGS AND GTIDS" })
}

func TestLiveAPurgedSetOfADumpIsFound(t *testing.T) {
	seededAgain(t, func(had uint64) string {
		return fmt.Sprintf("RESET BINARY LOGS AND GTIDS; SET @@GLOBAL.gtid_purged='0f0f0f0f-1111-11ee-8222-333333333333:1-%d'", had)
	})
}

func TestLiveAKilledPrimaryIsANewServer(t *testing.T) {
	l, _, b := pair(t)
	before := l.sql(l.db(lvSite), "SELECT @@server_uuid")
	started := l.inspect(l.db(lvSite)).State.StartedAt
	w := l.load(l.db(lvSite), 1000)
	time.Sleep(3 * time.Second)
	l.kill(l.db(lvSite))
	acked := w.end()
	l.until("Docker to start it again", lvWait, func() bool {
		in, err := l.eng.ContainerInspect(context.Background(), l.db(lvSite))
		return err == nil && in.State.Running && !in.State.StartedAt.Equal(started)
	})
	l.running(lvSite, "db")
	if now := l.sql(l.db(lvSite), "SELECT @@server_uuid"); now == before {
		t.Errorf("the server has the UUID it had: %s", now)
	}
	l.insert(l.db(lvSite), 11, 15)
	l.caughtUp(b, lvSite, "db")
	want := append(lvRange(1, 15), acked...)
	l.once(l.db(lvSite), want)
	l.once(lvReplica(b, lvSite, "db"), want)
	if n := l.eng.clones.Load(); n != 1 {
		t.Errorf("%d clones", n)
	}
}

func TestLiveARestartedReplicaGoesOn(t *testing.T) {
	l, _, b := pair(t)
	r := lvReplica(b, lvSite, "db")
	l.post("/containers/" + r + "/restart")
	l.insert(l.db(lvSite), 11, 20)
	l.caughtUp(b, lvSite, "db")
	l.once(r, lvRange(1, 20))

	// And the primary under a stream.
	w := l.load(l.db(lvSite), 1000)
	time.Sleep(3 * time.Second)
	l.post("/containers/" + l.db(lvSite) + "/restart")
	acked := w.end()
	l.running(lvSite, "db")
	l.insert(l.db(lvSite), 21, 25)
	l.caughtUp(b, lvSite, "db")
	l.once(r, append(lvRange(1, 25), acked...))
	if n := l.eng.clones.Load(); n != 1 {
		t.Errorf("%d clones", n)
	}
}

func TestLiveARenamedServiceKeepsItsRows(t *testing.T) {
	l, _, b := pair(t)
	renamed := strings.Replace(oneDatabase, "  db:\n", "  data:\n", 1)
	l.sites.update(lvSite, func(cs *ext.ContainerSite) { cs.Compose = []byte(renamed) })
	l.kick(lvSite)
	l.running(lvSite, "data")
	l.promote(b, "data")
	l.once(containerName(lvSite, "data"), lvRange(1, 10))
}

func TestLiveAnotherProjectWithTheSameServiceName(t *testing.T) {
	l, _, b := pair(t)
	l.add(lvOther, oneDatabase) // its network sorts first
	l.table(lvOther)
	l.insert(l.db(lvOther), 500, 505)
	l.replicated(b, lvOther)
	l.insert(l.db(lvSite), 11, 15)
	l.caughtUp(b, lvSite, "db")
	l.caughtUp(b, lvOther, "db")
	for site, want := range map[string][]int{lvSite: lvRange(1, 15), lvOther: lvRange(500, 505)} {
		r := lvReplica(b, site, "db")
		l.once(r, want)
		if have := l.rows(r); len(have) != len(want) {
			t.Errorf("the replica of %s has the rows of another project: %v", site, have)
		}
	}
}

func TestLiveUnreachableRelay(t *testing.T) {
	l, a, b := pair(t)
	proxy := l.link(a.name).proxy
	w := l.load(l.db(lvSite), 1000)
	proxy.setCut(true)
	time.Sleep(30 * time.Second)
	proxy.setCut(false)
	acked := w.end()
	l.caughtUp(b, lvSite, "db")
	l.once(lvReplica(b, lvSite, "db"), append(lvRange(1, 10), acked...))
	if n := l.eng.clones.Load(); n != 1 {
		t.Errorf("%d clones", n)
	}
}

func TestLiveAReplicaKilledForMemoryIsGivenUp(t *testing.T) {
	l, _, b := pair(t)
	r := lvReplica(b, lvSite, "db")
	given := func() bool {
		rec := lvRecord(b, lvSite)
		return rec.State == dbreplica.None && rec.Reason == dbreplica.ReasonMemoryLimit
	}
	for _, mb := range []int{360, 330, 300, 270} {
		if given() {
			break
		}
		// The replica is made anew with the limit its node reads for the service.
		b.mu.Lock()
		b.memoryMB = mb
		b.mu.Unlock()
		l.until("the replica with the lower limit", lvWait, func() bool {
			in, err := l.eng.ContainerInspect(context.Background(), r)
			return given() || err == nil && in.HostConfig.Memory == int64(mb)<<20
		})
		t.Logf("the replica's limit is %d MiB", mb)
		for i := 0; i < 3 && !given(); i++ {
			if err := l.big(l.db(lvSite), 40); err != nil {
				t.Fatal(err)
			}
			for range 40 {
				if given() {
					break
				}
				time.Sleep(500 * time.Millisecond)
			}
		}
	}
	l.until("the replica to be given up", 2*time.Minute, given)
	clones := l.eng.clones.Load()
	l.until("the files to be copied", lvWait, func() bool {
		_, err := os.Stat(filepath.Join(b.dir, "sites", lvSite, "files", "db", "auto.cnf"))
		return err == nil
	})
	time.Sleep(4 * replicaEvery)
	if rec := lvRecord(b, lvSite); !given() || l.eng.clones.Load() != clones || clones != 1 {
		t.Errorf("another replica was made: %d clones, record %+v", l.eng.clones.Load(), rec)
	}
	t.Logf("record: limit %d MB", lvRecord(b, lvSite).LimitMB)
}

const lvEvents = "SELECT EVENT_NAME, STATUS, DEFINER FROM information_schema.events WHERE EVENT_SCHEMA='appdb' ORDER BY 1"

func TestLiveATakeOverIsCutAnywhere(t *testing.T) {
	l, a, b := pair(t)
	// A definer that does not exist, names that need quoting, and a one-time
	// event whose time passes before it is switched on again.
	l.sql(l.db(lvSite), "CREATE TABLE appdb.ev (who VARCHAR(40), at TIMESTAMP DEFAULT CURRENT_TIMESTAMP);"+
		"CREATE EVENT appdb.ticks ON SCHEDULE EVERY 1 SECOND DO INSERT INTO appdb.ev(who) VALUES('ticks');"+
		"CREATE EVENT appdb.asleep ON SCHEDULE EVERY 1 SECOND DISABLE DO INSERT INTO appdb.ev(who) VALUES('asleep');"+
		"CREATE DEFINER=`ghost`@`nowhere.example.com` EVENT appdb.orphan ON SCHEDULE EVERY 1 HOUR DO SELECT 1;"+
		"CREATE EVENT appdb.`a``b` ON SCHEDULE EVERY 1 HOUR DO SELECT 1;"+
		"CREATE EVENT appdb.`z\u00e4hler` ON SCHEDULE EVERY 1 HOUR DO SELECT 1;"+
		"CREATE EVENT appdb.once ON SCHEDULE AT CURRENT_TIMESTAMP + INTERVAL 40 SECOND ON COMPLETION PRESERVE DO SELECT 1")
	before := l.sql(l.db(lvSite), lvEvents)
	l.caughtUp(b, lvSite, "db")
	// Which events are off is what the last check of the primary said, and the
	// replica cannot tell: it shows the one made off like the others.
	l.until("a check that knows which event is off", lvWait, func() bool {
		return slices.Contains(lvRecord(b, lvSite).EventsOff, dbreplica.EventName("appdb", "asleep"))
	})
	l.die(a)
	time.Sleep(45 * time.Second)

	var mu sync.Mutex
	seen := map[string]bool{}
	cuts := make(chan string, 64)
	b.step = func(what string) error {
		mu.Lock()
		defer mu.Unlock()
		if seen[what] {
			return nil
		}
		seen[what] = true
		if what == "reset" {
			out, err := l.trySQL(lvReplica(b, lvSite, "db"), lvEvents)
			t.Logf("events after RESET REPLICA ALL: %v\n%s", err, out)
		}
		cuts <- what
		return errors.New("cut here")
	}
	l.write(b, "promote")
	deadline := time.After(2 * lvWait)
	for done := false; !done; {
		select {
		case what := <-cuts:
			t.Logf("cut after %q", what)
			l.write(b, "") // the next start of Sitebin
		case <-deadline:
			t.Fatal("the take-over did not come to its end")
		case <-time.After(time.Second):
			_, there, err := dbreplica.Load(b.dir, lvSite, "db")
			done = err == nil && !there && l.sites.get(lvSite).Observed.Status == "running"
		}
	}
	l.running(lvSite, "db")
	l.once(l.db(lvSite), lvRange(1, 10))
	after := l.sql(l.db(lvSite), lvEvents)
	t.Logf("events before:\n%s\nand after:\n%s", before, after)
	status := func(all string) map[string]string {
		out := map[string]string{}
		for line := range strings.Lines(all) {
			if f := strings.Split(strings.TrimSpace(line), "\t"); len(f) == 3 {
				out[f[0]] = f[1] + " " + f[2]
			}
		}
		return out
	}
	was, is := status(before), status(after)
	for name, st := range was {
		if name == "once" {
			continue // its time has passed; what the server made of it is logged
		}
		// What matters is whether it runs, and as whom. The server calls one that
		// was off before REPLICA_SIDE_DISABLED from then on.
		runs := func(st string) string {
			status, definer, _ := strings.Cut(st, " ")
			return fmt.Sprintf("enabled=%t definer=%s", status == "ENABLED", definer)
		}
		if is[name] == "" || runs(is[name]) != runs(st) {
			t.Errorf("event %s was %q and is %q", name, st, is[name])
		}
	}
	ticks := l.sql(l.db(lvSite), "SELECT COUNT(*) FROM appdb.ev WHERE who='ticks'")
	time.Sleep(3 * time.Second)
	if l.sql(l.db(lvSite), "SELECT COUNT(*) FROM appdb.ev WHERE who='ticks'") == ticks {
		t.Error("the event that was on does not run")
	}
	if n := l.sql(l.db(lvSite), "SELECT COUNT(*) FROM appdb.ev WHERE who='asleep'"); n != "0" {
		t.Errorf("the event that was off ran %s times", n)
	}
}

func TestLiveASwitchoverOnASlowLinkLosesNothing(t *testing.T) {
	l, a, b := pair(t)
	l.link(a.name).proxy.setRate(2 << 20)
	if err := l.big(l.db(lvSite), 20); err != nil {
		t.Fatal(err)
	}
	const sum = "SELECT COUNT(*), SUM(LENGTH(d)) FROM appdb.big"
	want := l.sql(l.db(lvSite), sum)
	l.switchover(b)
	if have := l.sql(l.db(lvSite), sum); have != want {
		t.Errorf("after the switchover %q, before it %q", have, want)
	}
	l.once(l.db(lvSite), lvRange(1, 10))
}

// What the server keeps of transactions it received and did not apply. It
// measures; it asserts only that the replica ends with everything.
func TestLiveWhatStaysOfReceivedTransactions(t *testing.T) {
	l, a, b := pair(t)
	r := lvReplica(b, lvSite, "db")
	look := func(when string) {
		out, err := l.trySQL(r, "SHOW REPLICA STATUS\\G")
		var keep []string
		for line := range strings.Lines(out) {
			s := strings.TrimSpace(line)
			for _, p := range []string{"Retrieved_Gtid_Set", "Executed_Gtid_Set", "Replica_IO_Running", "Replica_SQL_Running:", "Last_IO_Errno", "Last_SQL_Errno"} {
				if strings.HasPrefix(s, p) {
					keep = append(keep, s)
				}
			}
		}
		t.Logf("%s: %v %s", when, err, strings.Join(keep, "; "))
	}
	answers := func() bool { _, err := l.trySQL(r, "SELECT 1"); return err == nil }
	look("in order")
	l.sql(r, "STOP REPLICA SQL_THREAD")
	l.insert(l.db(lvSite), 11, 30)
	time.Sleep(time.Second)
	look("with a backlog")
	l.post("/containers/" + r + "/restart")
	l.until("the replica's server", lvWait, answers)
	look("with a backlog, after a restart of the server")
	l.caughtUp(b, lvSite, "db")

	proxy := l.link(a.name).proxy
	proxy.setRate(1 << 20)
	if err := l.big(l.db(lvSite), 20); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Second)
	look("with a transaction half way")
	began := time.Now()
	l.sql(r, "STOP REPLICA IO_THREAD")
	t.Logf("STOP REPLICA IO_THREAD during a long transaction took %v", time.Since(began).Round(time.Millisecond))
	look("with a transaction that came in part")
	l.post("/containers/" + r + "/restart")
	l.until("the replica's server", lvWait, answers)
	look("with a transaction that came in part, after a restart")
	proxy.setRate(0)
	l.caughtUp(b, lvSite, "db")
	look("at the end")
}

func TestLiveAThirdNodeFollowsTheNewWriter(t *testing.T) {
	l, _, b := pair(t)
	c := l.nodes["c"]
	l.follow(c, false)
	l.replicated(c, lvSite)
	l.caughtUp(c, lvSite, "db")
	l.promote(b, "db")
	l.until("the site to be marked as ready", lvWait, func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return slices.Contains(b.ready, lvSite)
	})
	l.insert(l.db(lvSite), 11, 20)
	l.replicated(c, lvSite)
	l.caughtUp(c, lvSite, "db")
	l.once(lvReplica(c, lvSite, "db"), lvRange(1, 20))
	t.Logf("%d clones in all", l.eng.clones.Load())
}

func TestLiveTurningReplicasOffGivesTheFilesBack(t *testing.T) {
	l, _, b := pair(t)
	l.follow(b, true)
	l.until("the replica to be given up", lvWait, func() bool {
		out, err := dbreplica.Excluded(b.dir, lvSite)
		if err != nil || len(out) != 0 {
			return false
		}
		_, err = os.Stat(filepath.Join(b.dir, "sites", lvSite, "files", "db", "auto.cnf"))
		if err != nil {
			return false
		}
		list, err := l.eng.ContainerList(context.Background(), labelReplica+"=true")
		return err == nil && len(list) == 0
	})
	if n := l.eng.clones.Load(); n != 1 {
		t.Errorf("%d clones", n)
	}
}

// A database that has a source configured, and starts without the settings: what
// the server does of itself is logged, and the rows stay.
func TestLiveAConfiguredSourceWithoutTheSettings(t *testing.T) {
	l, _, b := pair(t)
	l.promote(b, "db")
	l.sql(l.db(lvSite), "CHANGE REPLICATION SOURCE TO SOURCE_HOST='source.example.test', SOURCE_USER='nobody', SOURCE_PASSWORD='x'")
	b.noFlags = true
	l.write(b, "")
	l.restart(lvSite, "db")
	time.Sleep(5 * time.Second)
	out := l.sql(l.db(lvSite), "SHOW REPLICA STATUS\\G")
	for line := range strings.Lines(out) {
		if strings.Contains(line, "_Running") || strings.Contains(line, "Errno") {
			t.Log(strings.TrimSpace(line))
		}
	}
	l.once(l.db(lvSite), lvRange(1, 10))
}

// The documented way out of replication for one project, on a data folder that
// is there.
func TestLiveAWrapperCommandOptsOut(t *testing.T) {
	l, _, b := pair(t)
	const command = `    command: sh -c "exec mysqld --performance-schema=OFF --innodb-buffer-pool-size=128M --secure-file-priv=NULL"` + "\n"
	compose := strings.Replace(oneDatabase, "image: mysql-8.4\n", "image: mysql-8.4\n"+command, 1)
	l.sites.update(lvSite, func(cs *ext.ContainerSite) { cs.Compose = []byte(compose) })
	l.kick(lvSite)
	l.until("the project to run the command", lvWait, func() bool {
		in, err := l.eng.ContainerInspect(context.Background(), l.db(lvSite))
		return err == nil && in.State.Running && len(in.Config.Cmd) > 0 && slices.Contains(in.Config.Cmd, "sh")
	})
	l.running(lvSite, "db")
	if hasSettings(l.inspect(l.db(lvSite))) {
		t.Error("it has the settings for a replica")
	}
	l.once(l.db(lvSite), lvRange(1, 10))
	if on := l.sql(l.db(lvSite), "SELECT @@gtid_mode"); on != "OFF" {
		t.Errorf("gtid_mode is %s", on)
	}
	l.until("the follower to say why there is no replica", lvWait, func() bool { return b.sawState("none wrapper") })
}

// look starts a server on the folder rel of node b's data folder, as the
// documentation does by hand with docker run.
func (l *lv) look(b *lvNode, rel string, args ...string) string {
	l.t.Helper()
	ctx := context.Background()
	self := l.inspect(selfOrDetect(""))
	volume := ""
	for _, m := range self.Mounts {
		if m.Destination == b.dir {
			volume = m.Name
		}
	}
	fi, err := os.Stat(filepath.Join(b.dir, rel))
	if err != nil || volume == "" {
		l.t.Fatalf("the copy: %v, volume %q", err, volume)
	}
	const name = "sblive-look"
	id, err := l.eng.ContainerCreate(ctx, name, CreateBody{
		Image:  "mysql:8.4.11",
		User:   lvOwner(fi),
		Cmd:    append([]string{"mysqld", "--skip-replica-start"}, args...),
		Labels: map[string]string{labelManaged: "true", labelNode: lvIDs[b.name]},
		HostConfig: HostConfig{NetworkMode: "none", Tmpfs: map[string]string{"/var/run/mysqld": "mode=1777"},
			Mounts: []Mount{{Type: "volume", Source: volume, Target: "/var/lib/mysql", VolumeOptions: &VolumeOptions{NoCopy: true, Subpath: rel}}}},
	})
	if err == nil {
		err = l.eng.ContainerStart(ctx, id)
	}
	if err != nil {
		l.t.Fatal(err)
	}
	l.until("the server on the copy", 2*time.Minute, func() bool { _, err := l.trySQL(name, "SELECT 1"); return err == nil })
	return name
}

func TestLiveACopyIsReadOnAFollower(t *testing.T) {
	l, _, b := pair(t)
	l.sql(l.db(lvSite), "CREATE TABLE appdb.ev (at TIMESTAMP DEFAULT CURRENT_TIMESTAMP);"+
		"CREATE EVENT appdb.ticks ON SCHEDULE EVERY 1 SECOND DO INSERT INTO appdb.ev VALUES()")
	l.caughtUp(b, lvSite, "db")
	rec := lvRecord(b, lvSite)
	b.halt()
	if err := l.eng.ContainerStop(context.Background(), lvReplica(b, lvSite, "db"), time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := lvCopyDir(filepath.Join(b.dir, filepath.FromSlash(dbreplica.DataPath(lvSite, "db", rec.Data))), filepath.Join(b.dir, "look")); err != nil {
		t.Fatal(err)
	}
	name := l.look(b, "look", "--event-scheduler=OFF")
	l.once(name, lvRange(1, 10))
	if err := l.eng.ContainerRemove(context.Background(), name); err != nil {
		t.Fatal(err)
	}

	// The same folder as a take-over leaves it with its events off.
	name = l.look(b, "look")
	l.sql(name, "STOP REPLICA; RESET REPLICA ALL; SET GLOBAL super_read_only=OFF, GLOBAL read_only=OFF")
	t.Logf("left off:\n%s", l.sql(name, lvEvents))
	l.sql(name, "ALTER EVENT appdb.ticks ENABLE")
	now := l.sql(name, lvEvents)
	n := l.sql(name, "SELECT COUNT(*) FROM appdb.ev")
	time.Sleep(3 * time.Second)
	if !strings.Contains(now, "ENABLED") || l.sql(name, "SELECT COUNT(*) FROM appdb.ev") == n {
		t.Errorf("the event does not run: %s", now)
	}
}
