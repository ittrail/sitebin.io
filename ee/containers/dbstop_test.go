//go:build ee

package containers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/dbexec"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

// ---- databases with replicas ----

const (
	shopProject = `services:
  app:
    image: alpine-node-22
  db:
    image: mysql-8.4
    volumes:
      - data:/var/lib/mysql
`
	hang = "hang" // an answer that never comes
	torn = "torn" // one that is cut on the way
)

// fakeServer is a database, with the streams that the relay has from it.
type fakeServer struct {
	last     int  // the number of its last transaction
	readOnly bool // no more writes but marks
	exit     int  // how it ends
	oldWords bool // the owner has it use the words of MySQL before 8.0.26
	// others are the replicas' further sessions, by the looks until they end.
	others []int
	// marks: a replica's check writes a transaction whenever it can, that is,
	// before each answer while its connection or its session is there.
	marks          bool
	checks         bool // not refused
	refused        bool // new replication streams are
	reopened       int
	streams        []*fakeStream
	written        int // transactions between the first and the last look at the history
	historyAnswers int
}

// fakeStream is a stream to a replica, and the session at its beginning.
type fakeStream struct {
	node, session     string
	unsent, unread    int  // chunks in the server's log, and on their way
	stuck             bool // the follower reads nothing, and does nothing
	killed, end, lost bool // ended by itself, or cut before all was read
	unlogged          int  // chunks that the server never sent
}

// set is the server's history as MySQL has it, with an older server's.
func (s *fakeServer) set() string {
	return fmt.Sprintf("0%s:1-7,\n%s:1-%d", fakeUUID[1:], strings.ToUpper(fakeUUID), s.last)
}

// stopEngine is the fake Engine with these databases.
type stopEngine struct {
	*databaseEngine
	servers map[string]*fakeServer // by container name
	events  []string
	argv    [][]string
	limits  map[string]time.Duration // by statement: how long its caller waits
	// says is what a database answers instead: an error of MySQL's, hang, torn
	// or nil for its own answer. It is asked with the number of times that the
	// statement came before.
	says func(name, statement string, before int) string
	came map[string]int
	// stopErr is what the Engine says to a stop, and ends what it says of a
	// container that was stopped.
	stopErr func(name string) error
	ends    func(in *Inspect)
	onStop  func(ctx context.Context, name string)
	takes   time.Duration // each answer of a database
}

func (e *stopEngine) event(format string, a ...any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.eventLocked(format, a...)
}

func (e *stopEngine) eventLocked(format string, a ...any) {
	s := strings.ReplaceAll(fmt.Sprintf(format, a...), ownPrefix+siteA+"-", "")
	e.events = append(e.events, s)
}

func (e *stopEngine) server(name string) *fakeServer {
	if e.servers[name] == nil {
		e.servers[name] = &fakeServer{last: 41, checks: true}
	}
	return e.servers[name]
}

func (e *stopEngine) ContainerStart(ctx context.Context, id string) error {
	if err := e.databaseEngine.ContainerStart(ctx, id); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if s := e.servers[e.byID(id).name]; s != nil {
		s.readOnly, s.streams, s.others = false, nil, nil // a new server
	}
	return nil
}

func (e *stopEngine) ContainerStop(ctx context.Context, id string, grace time.Duration) error {
	e.mu.Lock()
	name := id
	if c := e.byID(id); c != nil {
		name = c.name
	}
	e.eventLocked("stop %s within %v", name, grace)
	e.mu.Unlock()
	if e.onStop != nil {
		e.onStop(ctx, name)
	}
	if e.stopErr != nil {
		if err := e.stopErr(name); err != nil {
			return err
		}
	}
	return e.databaseEngine.ContainerStop(ctx, id, grace)
}

func (e *stopEngine) ContainerInspect(ctx context.Context, id string) (Inspect, error) {
	in, err := e.databaseEngine.ContainerInspect(ctx, id)
	if err == nil && in.State.Status == "exited" {
		e.mu.Lock()
		defer e.mu.Unlock()
		in.State.ExitCode = e.server(in.Name[1:]).exit
		if e.ends != nil {
			e.ends(&in)
		}
	}
	return in, err
}

func (e *stopEngine) Exec(ctx context.Context, id string, cmd dbexec.Cmd) (int, error) {
	if len(cmd.Argv) < 3 || cmd.Argv[2] != mysqlClient {
		return e.databaseEngine.Exec(ctx, id, cmd)
	}
	if err := ctx.Err(); err != nil {
		return -1, err
	}
	lines := strings.Split(string(cmd.Stdin), "\n")
	e.mu.Lock()
	c := e.byID(id)
	if c == nil || c.state != "running" {
		e.mu.Unlock()
		return -1, dbexec.ErrNotRunning
	}
	name, statement := c.name, lines[1]
	until, _ := ctx.Deadline()
	e.limits[statement] = time.Until(until)
	e.argv = append(e.argv, cmd.Argv)
	before := e.came[name+statement]
	e.came[name+statement]++
	says := e.says
	e.mu.Unlock()
	folder := "data"
	if service := c.body.Labels[labelService]; service != "db" {
		folder = service + "-data"
	}
	if lines[0] != dbreplica.Password(testSecret, c.body.Labels[labelSite], folder) {
		return -1, errors.New("another password")
	}
	if e.takes > 0 {
		time.Sleep(e.takes)
	}
	word := ""
	if says != nil {
		word = says(name, statement, before)
	}
	if err := ctx.Err(); err != nil {
		return -1, err // nobody waits for it any more
	}
	switch {
	case word == hang:
		<-ctx.Done()
		return -1, ctx.Err()
	case word == torn:
		io.WriteString(cmd.Stdout, "7\tBinlog")
		return 0, nil
	case strings.HasPrefix(word, "ERROR "):
		io.WriteString(cmd.Stderr, word+"\n")
		return 1, nil
	}
	if word == "" {
		e.mu.Lock()
		word = e.answerLocked(name, statement, before)
		e.mu.Unlock()
	}
	io.WriteString(cmd.Stdout, word+clientDone+"\n")
	return 0, nil
}

func (e *stopEngine) answerLocked(name, statement string, before int) string {
	s := e.server(name)
	if s.marks && (s.checks || len(s.others) > 0) {
		s.last++
	}
	switch {
	case statement == readOnlySQL:
		e.eventLocked("read-only %s", name)
		s.readOnly = true
	case statement == historySQL:
		e.eventLocked("history %s", name)
		if s.historyAnswers++; s.historyAnswers > 1 {
			s.last += s.written
		}
		if s.last == 0 {
			return "\n"
		}
		return strings.ReplaceAll(s.set(), "\n", `\n`) + "\n" // as the client prints it
	case statement == sessionsSQL:
		if before == 0 {
			e.eventLocked("count %s", name)
		}
		out := ""
		for i := range s.others {
			s.others[i]--
			out += fmt.Sprintf("%d\tQuery\tstarting\n", 100+i)
		}
		s.others = slices.DeleteFunc(s.others, func(looks int) bool { return looks <= 0 })
		for _, st := range s.streams {
			switch {
			case st.killed || st.end:
			case st.unsent > 0:
				out += st.session + "\tBinlog Dump GTID\tSending binlog event to replica\n"
			default:
				out += st.session + "\tBinlog Dump GTID\tSource has sent all binlog to replica; waiting for more updates\n"
			}
		}
		if s.oldWords {
			out = strings.NewReplacer("Source", "Master", "replica", "slave").Replace(out)
		}
		return out
	case strings.HasPrefix(statement, "KILL "):
		for _, st := range s.streams {
			if "KILL "+st.session == statement {
				e.eventLocked("kill %s of %s", st.session, name)
				st.killed, st.unlogged, st.unsent = true, st.unsent, 0
			}
		}
	}
	return ""
}

// stopRig is a cluster's writer whose databases can have replicas.
type stopRig struct {
	*databaseRig
	eng        *stopEngine
	standstill time.Duration // of the relay
	limit      time.Duration // of Suspend
	reports    []ext.ContainerState
}

func newStopRig(t *testing.T) *stopRig {
	t.Helper()
	saved := lookAgain
	lookAgain = 2 * time.Millisecond
	t.Cleanup(func() { lookAgain = saved })
	r := &stopRig{databaseRig: newDatabaseRig(t), standstill: 5 * time.Second, limit: waitFor}
	r.eng = &stopEngine{databaseEngine: r.databaseRig.eng, servers: map[string]*fakeServer{},
		limits: map[string]time.Duration{}, came: map[string]int{}}
	r.m.eng = r.eng
	r.caps["acct"] = 1000
	r.m.cfg.Databases.OpenStreams = func(site, service string) {
		r.with(site, service, func(s *fakeServer) { s.checks, s.refused, s.reopened = true, false, s.reopened+1 })
	}
	r.m.cfg.Streams = DatabaseStreams{
		Close: func(site, service string, use dbreplica.StreamUse) {
			r.eng.event("close %s of %s", use, service)
			r.with(site, service, func(s *fakeServer) {
				if use == dbreplica.StreamChecks {
					s.checks = false
					return
				}
				for _, st := range s.streams {
					st.lost, st.end = st.lost || !st.end, true
				}
			})
		},
		Drain: r.drain,
		Connected: func(site, service string) (is bool) {
			r.with(site, service, func(s *fakeServer) {
				is = slices.ContainsFunc(s.streams, func(st *fakeStream) bool { return !st.end })
			})
			return is
		},
	}
	return r
}

func (r *stopRig) with(site, service string, do func(*fakeServer)) {
	r.eng.mu.Lock()
	defer r.eng.mu.Unlock()
	do(r.eng.server(containerName(site, service)))
}

// underWay is how many chunks a link takes that nobody reads.
const underWay = 8

// drain does what the relay does: a stream has ended by itself once its server
// ended it and the follower read all of it. It is cut when it stands still with
// chunks under way or after its server's end, and otherwise only with ctx.
func (r *stopRig) drain(site, service string) func(context.Context) error {
	r.eng.event("drain %s", service)
	r.with(site, service, func(s *fakeServer) { s.refused = true })
	return func(ctx context.Context) error {
		moved := map[*fakeStream]time.Time{}
		for {
			var left, cut []string
			r.with(site, service, func(s *fakeServer) {
				for _, st := range s.streams {
					if _, seen := moved[st]; !seen || st.unread == 0 && !st.killed {
						moved[st] = time.Now()
					}
					switch {
					case st.end:
					case st.killed && st.unread == 0 && !st.stuck:
						st.end = true
					case ctx.Err() != nil || time.Since(moved[st]) > r.standstill:
						st.end, st.lost = true, true
					default:
						left = append(left, st.node)
						if !st.stuck && st.unread > 0 {
							st.unread--
							moved[st] = time.Now()
						}
						if st.unsent > 0 && st.unread < underWay {
							st.unsent--
							st.unread++
							moved[st] = time.Now()
						}
					}
					if st.lost {
						cut = append(cut, st.node)
					}
				}
			})
			if len(left) == 0 {
				r.eng.event("%s ran out", service)
				if len(cut) > 0 {
					return errors.New("the stream did not run out to " + strings.Join(cut, ", "))
				}
				return nil
			}
			time.Sleep(time.Millisecond)
		}
	}
}

// shop starts a project whose database has a replica on another node.
func (r *stopRig) shop(t *testing.T, site string) *fakeServer {
	t.Helper()
	r.run(t, site, shopProject)
	r.with(site, "db", func(s *fakeServer) { s.streams = []*fakeStream{{node: "node-b", session: "7"}} })
	return r.eng.server(containerName(site, "db"))
}

// suspend is Suspend. It keeps what was recorded meanwhile of siteA.
func (r *stopRig) suspend(t *testing.T) error {
	t.Helper()
	r.eng.mu.Lock()
	r.eng.events = nil
	clear(r.eng.came)
	r.eng.mu.Unlock()
	var mu sync.Mutex
	r.sites.onSet = func(id string, st ext.ContainerState) {
		if id == siteA {
			r.eng.event("%s", st.Status)
			mu.Lock()
			defer mu.Unlock()
			r.reports = append(r.reports, st)
		}
	}
	defer func() { r.sites.onSet = nil }()
	return suspendWithin(t, r.m, r.limit)
}

// calledOff is a switchover that ends: what Suspend stopped starts again.
func (r *stopRig) calledOff(t *testing.T) {
	t.Helper()
	ids := r.m.SuspendedSites()
	r.m.Unsuspend()
	if _, err := r.sites.RestartContainerSites(ids); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		r.reconcile(t, id, true)
	}
}

// point is what the record of a site says of a service's checkpoint.
func (r *stopRig) point(t *testing.T, site, service string) string {
	t.Helper()
	for _, s := range r.sites.get(site).Observed.Services {
		if s.Name == service {
			return s.Checkpoint
		}
	}
	t.Fatalf("no %s in the record", service)
	return ""
}

func hasPoint(st ext.ContainerState) bool {
	return slices.ContainsFunc(st.Services, func(s ext.ContainerService) bool { return s.Checkpoint != "" })
}

// ---- the digest ----

func TestCheckpointIgnoresLayout(t *testing.T) {
	const a, b = "3e11fa47-71ca-11e1-9e33-c80aa9429562:1-5", "4e11fa47-71ca-11e1-9e33-c80aa9429562:1-3:7:nightly:1-2"
	want := Checkpoint(a + "," + b)
	if len(want) != 64 || want == Unproven {
		t.Errorf("a digest is %q", want)
	}
	for _, same := range []string{a + ",\n" + b, b + "," + a, strings.ToUpper(a + "," + b), " " + a + " ,\r\n\t" + b + "\n", a + "," + b + ","} {
		if Checkpoint(same) != want {
			t.Errorf("%q has another digest", same)
		}
	}
	for _, other := range []string{"", a, b, strings.Replace(a, "1-5", "1-6", 1) + "," + b, strings.Replace(a, "1-5", "1-4", 1) + "," + b} {
		if Checkpoint(other) == want {
			t.Errorf("%q has the same digest", other)
		}
	}
}

// ---- the order ----

func TestOrderlyStopOrder(t *testing.T) {
	r := newStopRig(t)
	db := r.shop(t, siteA)
	if err := r.suspend(t); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"starting",
		"stop app within 10s",
		"drain db",
		"count db",
		"read-only db",
		"close checks of db",
		"history db",
		"kill 7 of db",
		"db ran out",
		"history db",
		"stop db within 30s",
		"stopped",
	}
	if !slices.Equal(r.eng.events, want) {
		t.Errorf("the order was\n%s", strings.Join(r.eng.events, "\n"))
	}
	if got := r.point(t, siteA, "db"); got != Checkpoint(db.set()) {
		t.Errorf("checkpoint = %q", got)
	}
	if got := r.point(t, siteA, "app"); got != "" {
		t.Errorf("a service without a database has the checkpoint %q", got)
	}
	if got := r.eng.siteObjects(siteA); len(got) != 0 {
		t.Errorf("left: %v", got)
	}
	for _, argv := range r.eng.argv {
		if got := argv[5:]; !slices.Equal(got, []string{"--protocol=TCP", "--host=127.0.0.1", "--port=3306", "--ssl-mode=REQUIRED"}) {
			t.Fatalf("the client was called with %q", got)
		}
	}
}

// Every database of a project has a checkpoint of its own, and one of them that
// fails ends the switchover.
func TestTwoDatabasesOfAProject(t *testing.T) {
	for _, fails := range []bool{false, true} {
		r := newStopRig(t)
		r.run(t, siteA, shopProject+"  stock:\n    image: mysql-8.4\n    volumes:\n      - stock-data:/var/lib/mysql\n")
		for _, name := range []string{"db", "stock"} {
			r.with(siteA, name, func(s *fakeServer) { s.streams = []*fakeStream{{node: "node-b", session: "7"}} })
		}
		r.with(siteA, "stock", func(s *fakeServer) {
			if s.last = 12; fails {
				s.written = 1
			}
		})
		err := r.suspend(t)
		if fails {
			if err == nil || !strings.Contains(err.Error(), "the database stock: ") || strings.Contains(err.Error(), "the database db: ") {
				t.Errorf("Suspend = %v", err)
			}
			if slices.ContainsFunc(r.reports, hasPoint) {
				t.Errorf("reports = %+v", r.reports)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		of := func(last int) string { return Checkpoint((&fakeServer{last: last}).set()) }
		if a, b := r.point(t, siteA, "db"), r.point(t, siteA, "stock"); a != of(41) || b != of(12) {
			t.Errorf("checkpoints %q and %q", a, b)
		}
	}
}

func TestTheReadOnlyAttemptIsBoundInItsSession(t *testing.T) {
	r := newStopRig(t)
	r.shop(t, siteA)
	if err := r.suspend(t); err != nil {
		t.Fatal(err)
	}
	const want = "SET SESSION lock_wait_timeout=5; SET GLOBAL super_read_only=ON"
	limit, asked := r.eng.limits[want]
	if !asked {
		t.Fatalf("the database was asked %v", r.eng.limits)
	}
	// It waits for four locks, one after the other. Whoever goes before the
	// server gives up leaves a statement that takes effect later.
	if limit <= 20*time.Second || limit > readOnlyMax {
		t.Errorf("its caller waits %v", limit)
	}
}

// The server gives up at the last of its locks, and the operator reads why.
func TestTheReadOnlyAttemptIsWaitedFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newStopRig(t)
		r.limit = 2 * time.Minute
		r.shop(t, siteA)
		r.eng.says = func(_, statement string, _ int) string {
			if statement != readOnlySQL {
				return ""
			}
			time.Sleep(20 * time.Second)
			return "ERROR 1205 (HY000) at line 1: Lock wait timeout exceeded; try restarting transaction"
		}
		if err := r.suspend(t); err == nil || !strings.Contains(err.Error(), "a statement that still runs in it") {
			t.Errorf("Suspend = %v", err)
		}
	})
}

func TestReplicaConnectionsEndBeforeTheStop(t *testing.T) {
	r := newStopRig(t)
	db := r.shop(t, siteA)
	db.others = []int{3, 6}
	r.eng.says = func(name, statement string, _ int) string {
		r.eng.mu.Lock()
		defer r.eng.mu.Unlock()
		if statement == historySQL && len(db.others) > 0 {
			t.Error("the history was read while a replica's statement still ran")
		}
		return ""
	}
	if err := r.suspend(t); err != nil {
		t.Fatal(err)
	}
	if got := r.point(t, siteA, "db"); got != Checkpoint(db.set()) {
		t.Errorf("checkpoint = %q", got)
	}
}

// A replica's check writes a transaction, also into a server that is read-only.
func TestNoMarkAfterTheCheckpointWasRead(t *testing.T) {
	r := newStopRig(t)
	db := r.shop(t, siteA)
	db.marks, db.others = true, []int{4}
	before := db.last
	if err := r.suspend(t); err != nil {
		t.Fatal(err)
	}
	if db.last == before {
		t.Fatal("no mark was written at all")
	}
	if got := r.point(t, siteA, "db"); got != Checkpoint(db.set()) {
		t.Errorf("the checkpoint is not that of all %d transactions", db.last)
	}
}

func TestAChangedSetFailsTheStop(t *testing.T) {
	r := newStopRig(t)
	r.shop(t, siteA).written = 1
	err := r.suspend(t)
	if err == nil || !strings.Contains(err.Error(), "written to after it had become read-only") {
		t.Fatalf("Suspend = %v", err)
	}
	if slices.ContainsFunc(r.eng.events, func(e string) bool { return strings.HasPrefix(e, "stop db") }) || r.point(t, siteA, "db") != "" {
		t.Errorf("it went on: %v, checkpoint %q", r.eng.events, r.point(t, siteA, "db"))
	}
}

// ---- the streams ----

// A follower behind a slow line gets every byte, and one that is ready long
// before it waits for nobody.
func TestTheStreamsRunOutBeforeTheyClose(t *testing.T) {
	r := newStopRig(t)
	r.standstill = 2 * time.Second
	db := r.shop(t, siteA)
	db.streams = append(db.streams, &fakeStream{node: "node-c", session: "8", unsent: 60, unread: 60})
	r.eng.onStop = func(_ context.Context, name string) {
		if !strings.HasSuffix(name, "-db") {
			return
		}
		for _, st := range db.streams {
			if !st.end || st.lost || st.unread+st.unsent+st.unlogged > 0 {
				t.Errorf("the server is stopped while the stream to %s is %+v", st.node, *st)
			}
		}
	}
	if err := r.suspend(t); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(r.eng.events, "close replication of db") {
		t.Error("the replication streams were closed")
	}
	if first, last := slices.Index(r.eng.events, "kill 7 of db"), slices.Index(r.eng.events, "kill 8 of db"); first < 0 || last < first {
		t.Errorf("events = %v", r.eng.events)
	}
	if got := r.point(t, siteA, "db"); got != Checkpoint(db.set()) {
		t.Errorf("checkpoint = %q", got)
	}
}

// terminology_use_previous is a setting that the owner can make.
func TestTheStopKnowsTheOldWordsOfASession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newStopRig(t)
		r.limit = 2 * time.Minute
		db := r.shop(t, siteA)
		db.oldWords, db.streams[0].unsent = true, 20
		if err := r.suspend(t); err != nil {
			t.Fatal(err)
		}
		if got := r.point(t, siteA, "db"); got != Checkpoint(db.set()) || db.streams[0].unlogged > 0 {
			t.Errorf("checkpoint %q, stream %+v", got, *db.streams[0])
		}
	})
}

// A session that says it sent everything may not have woken up yet for the last
// transaction. One that says so twice in a row has.
func TestASessionThatStillSendsIsNotEnded(t *testing.T) {
	r := newStopRig(t)
	r.shop(t, siteA)
	const sent, sends = "7\tBinlog Dump GTID\tSource has sent all binlog to replica; waiting for more updates\n",
		"7\tBinlog Dump GTID\tSending binlog event to replica\n"
	looks := []string{sent, sent, sent, sends, sent, sends, sent}
	last := 0
	r.eng.says = func(_, statement string, before int) string {
		switch {
		case statement == sessionsSQL && before < len(looks):
			last = before
			return looks[before]
		case strings.HasPrefix(statement, "KILL ") && last < len(looks)-1:
			t.Errorf("ended after look %d", last)
		}
		return ""
	}
	if err := r.suspend(t); err != nil {
		t.Fatal(err)
	}
}

// A busy host answers slowly. A replica that has everything says nothing
// meanwhile, and the relay must not take that for a standstill: with the relay's
// real 5 s, and three followers whose sessions have to be ended. One of them
// that does not react any more is noticed all the same, 5 s after its end.
func TestSlowAnswersAreNoStandstill(t *testing.T) {
	for _, stuck := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			looks := lookAgain
			r := newStopRig(t)
			lookAgain, r.limit = looks, 2*time.Minute
			db := r.shop(t, siteA)
			db.streams = append(db.streams, &fakeStream{node: "node-c", session: "8"}, &fakeStream{node: "node-d", session: "9", stuck: stuck})
			r.eng.takes = 2 * time.Second
			began := time.Now()
			err := r.suspend(t)
			took := time.Since(began)
			if !stuck {
				if err != nil {
					t.Fatalf("Suspend = %v, after %v", err, took)
				}
				if got := r.point(t, siteA, "db"); got != Checkpoint(db.set()) {
					t.Errorf("checkpoint = %q", got)
				}
				// Four questions, two looks, the ends side by side, the last question.
				if took > 17*time.Second {
					t.Errorf("it took %v", took)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "node-d") || strings.Contains(err.Error(), "node-b") || strings.Contains(err.Error(), "node-c") {
				t.Errorf("Suspend = %v", err)
			}
			if took > 22*time.Second {
				t.Errorf("it took %v", took)
			}
		})
	}
}

// Once the streams ran out nobody waits for an answer about them any more.
func TestTheEndOfTheStreamsIsNotHeldUp(t *testing.T) {
	r := newStopRig(t)
	db := r.shop(t, siteA)
	r.eng.says = func(_, statement string, before int) string {
		r.eng.mu.Lock()
		defer r.eng.mu.Unlock()
		if statement == sessionsSQL && db.streams[0].killed {
			return hang
		}
		return ""
	}
	began := time.Now()
	if err := r.suspend(t); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took > questionMax/2 {
		t.Errorf("it took %v", took)
	}
	if got := r.point(t, siteA, "db"); got != Checkpoint(db.set()) {
		t.Errorf("checkpoint = %q", got)
	}
}

func TestAStreamThatStandsStillFailsTheStop(t *testing.T) {
	for name, stream := range map[string]fakeStream{
		"with bytes on their way": {node: "node-c", session: "8", unread: 3, stuck: true},
		"before all was sent":     {node: "node-c", session: "8", unsent: 30, stuck: true},
		"at the server's end":     {node: "node-c", session: "8", stuck: true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newStopRig(t)
			r.standstill = 50 * time.Millisecond
			db := r.shop(t, siteA)
			db.streams = append(db.streams, &stream)
			err := r.suspend(t)
			if err == nil || !strings.Contains(err.Error(), "node-c") || strings.Contains(err.Error(), "node-b") || !strings.Contains(err.Error(), siteA) {
				t.Fatalf("Suspend = %v", err)
			}
			if st := r.sites.get(siteA).Observed; hasPoint(st) || strings.Contains(st.Message, "node-c") {
				t.Errorf("the project's record = %+v", st)
			}
		})
	}
}

// ---- no replica ----

func TestNoReplicaIsUnprovenAndNoError(t *testing.T) {
	broken := func(string, string, int) string { return "ERROR 1045 (28000): Access denied" }
	for _, c := range []struct {
		name    string
		compose string
		service string
		prepare func(r *stopRig)
	}{
		{"none is connected, and the database lets nobody in", shopProject, "db", func(r *stopRig) {
			r.eng.server(containerName(siteA, "db")).streams = nil
			r.eng.says = broken
		}},
		{"one connects and gets no log yet", shopProject, "db", func(r *stopRig) {
			r.eng.server(containerName(siteA, "db")).streams[0].killed = true
		}},
		{"no transaction at all", shopProject, "db", func(r *stopRig) { r.eng.server(containerName(siteA, "db")).last = 0 }},
		{"no relay", shopProject, "db", func(r *stopRig) { r.m.cfg.Streams = DatabaseStreams{} }},
		{"replicas are off", shopProject, "db", func(r *stopRig) { r.m.cfg.Databases.On = false }},
		{"it has its owner's command", project("    command: [\"sh\", \"-c\", \"exec mysqld\"]\n"), "db", func(r *stopRig) { r.eng.says = broken }},
		{"it is a PostgreSQL", postgresProject, "pg", func(r *stopRig) { r.eng.says = broken }},
		{"its file does not parse any more", shopProject, "db", func(r *stopRig) {
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Compose = []byte("services: 7\n") })
		}},
		{"its container is gone", shopProject, "db", func(r *stopRig) {
			r.eng.mu.Lock()
			defer r.eng.mu.Unlock()
			delete(r.eng.containers, containerName(siteA, "db"))
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newStopRig(t)
			r.run(t, siteA, c.compose)
			r.with(siteA, c.service, func(s *fakeServer) { s.streams = []*fakeStream{{node: "node-b", session: "7"}} })
			c.prepare(r)
			if err := r.suspend(t); err != nil {
				t.Fatal(err)
			}
			st := r.sites.get(siteA).Observed
			if got := r.point(t, siteA, c.service); got != Unproven || st.Status != store.ContainerStopped || st.Message != suspendMessage {
				t.Errorf("checkpoint %q in %+v", got, st)
			}
			if got := r.eng.siteObjects(siteA); len(got) != 0 {
				t.Errorf("left: %v", got)
			}
			if got := r.m.SuspendedSites(); !slices.Equal(got, []string{siteA}) {
				t.Errorf("SuspendedSites = %v", got)
			}
		})
	}
}

// What nobody follows stops as it always did: at once, whatever the Engine says
// of its containers. Of a database with a replica the Engine has to tell.
func TestTheEngineIsAskedOnlyAboutADatabaseWithAReplica(t *testing.T) {
	for _, connected := range []bool{false, true} {
		r := newStopRig(t)
		db := r.shop(t, siteA)
		if !connected {
			db.streams = nil
		}
		r.databaseRig.eng.inspectErr = errors.New("no answer from the Engine")
		err := r.suspend(t)
		if connected {
			if err == nil || !strings.Contains(err.Error(), "no answer from the Engine") {
				t.Errorf("Suspend = %v", err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if got := r.point(t, siteA, "db"); got != Unproven {
			t.Errorf("checkpoint = %q", got)
		}
		if !slices.Equal(r.eng.events, []string{"stopped"}) {
			t.Errorf("events = %v", r.eng.events)
		}
		if got := r.eng.siteObjects(siteA); len(got) != 0 {
			t.Errorf("left: %v", got)
		}
	}
}

// ---- failures ----

func TestARunningStatementEndsTheSwitchover(t *testing.T) {
	r := newStopRig(t)
	r.shop(t, siteA)
	r.shop(t, siteB)
	r.eng.says = func(name, statement string, _ int) string {
		if strings.Contains(name, siteA) && statement == readOnlySQL {
			for range 1000 { // B is under way and ends cleanly
				if r.sites.get(siteB).Observed.Status == store.ContainerStopped {
					break
				}
				time.Sleep(time.Millisecond)
			}
			return "ERROR 1205 (HY000) at line 1: Lock wait timeout exceeded; try restarting transaction"
		}
		return ""
	}
	err := r.suspend(t)
	if err == nil || !strings.Contains(err.Error(), siteA) || strings.Contains(err.Error(), siteB) ||
		!strings.Contains(err.Error(), "the database db: a statement that still runs in it") || !strings.Contains(err.Error(), "replica off "+siteA) {
		t.Fatalf("Suspend = %v", err)
	}
	if got := r.point(t, siteB, "db"); got == "" || got == Unproven {
		t.Errorf("the other project's checkpoint = %q", got)
	}
	if got := r.m.SuspendedSites(); !slices.Equal(got, []string{siteA, siteB}) {
		t.Errorf("SuspendedSites = %v", got)
	}
}

func TestCheckpointIsRecordedOnlyAfterACleanStop(t *testing.T) {
	for name, prepare := range map[string]func(r *stopRig, db *fakeServer){
		"":                                 func(*stopRig, *fakeServer) {},
		"did not end well (exit code 137)": func(_ *stopRig, db *fakeServer) { db.exit = 137 },
		"did not end well (exit code 1)":   func(_ *stopRig, db *fakeServer) { db.exit = 1 },
		"runs again": func(r *stopRig, _ *fakeServer) {
			r.eng.ends = func(in *Inspect) { in.State.Running = true }
		},
		"started again": func(r *stopRig, _ *fakeServer) {
			r.eng.ends = func(in *Inspect) { in.State.StartedAt = in.State.StartedAt.Add(time.Second) }
		},
		"did not stop: no answer": func(r *stopRig, _ *fakeServer) {
			r.eng.stopErr = func(name string) error {
				if strings.HasSuffix(name, "-db") {
					return errors.New("no answer")
				}
				return nil
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newStopRig(t)
			prepare(r, r.shop(t, siteA))
			err := r.suspend(t)
			if name == "" {
				if err != nil || !slices.ContainsFunc(r.reports, hasPoint) {
					t.Errorf("Suspend = %v, reports %+v", err, r.reports)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("Suspend = %v", err)
			}
			if slices.ContainsFunc(r.reports, hasPoint) {
				t.Errorf("a checkpoint was recorded: %+v", r.reports)
			}
		})
	}
}

// A host with much to do loses an answer now and then. Each question that only
// looks is put again.
func TestALookThatFailsOnceIsRepeated(t *testing.T) {
	for _, c := range []struct {
		name, statement string
		before          int
	}{
		{"the count", sessionsSQL, 0},
		{"what the replicas still ask", sessionsSQL, 1},
		{"the first look at the streams", sessionsSQL, 2},
		{"the second look at the streams", sessionsSQL, 3},
		{"the history", historySQL, 0},
		{"the history afterwards", historySQL, 1},
	} {
		for _, word := range []string{"ERROR 2013 (HY000): Lost connection to MySQL server during query", torn} {
			t.Run(c.name+" "+word[:4], func(t *testing.T) {
				r := newStopRig(t)
				db := r.shop(t, siteA)
				lost := 0
				r.eng.says = func(_, statement string, before int) string {
					if statement == c.statement && before == c.before {
						lost++
						return word
					}
					return ""
				}
				if err := r.suspend(t); err != nil {
					t.Fatal(err)
				}
				if got := r.point(t, siteA, "db"); got != Checkpoint(db.set()) || lost != 1 {
					t.Errorf("checkpoint %q, %d answers were lost", got, lost)
				}
			})
		}
	}
}

// Whatever fails, and wherever: the project runs again afterwards, with a new
// server that takes writes and that its replicas reach.
func TestAFailedStopRestartsTheProject(t *testing.T) {
	const denied = "ERROR 1045 (28000): Access denied"
	at := func(statement string, before int, word string) func(*stopRig, *fakeServer) {
		return func(r *stopRig, _ *fakeServer) {
			r.eng.says = func(_, s string, came int) string {
				if strings.HasPrefix(s, statement) && came >= before {
					return word
				}
				return ""
			}
		}
	}
	for _, c := range []struct {
		name    string
		prepare func(r *stopRig, db *fakeServer)
		want    string
	}{
		{"the count", at(sessionsSQL, 0, denied), "nobody knows how far its replicas are"},
		{"a count that is cut", at(sessionsSQL, 0, torn), "nobody knows how far its replicas are"},
		{"a count that is none", at(sessionsSQL, 0, "many\n"), "nobody knows how far its replicas are"},
		{"the read-only state", at(readOnlySQL, 0, "ERROR 1227 (42000): Access denied"), "did not become read-only: MySQL error 1227"},
		{"what the replicas still ask", at(sessionsSQL, 1, denied), "nobody knows what its replicas still ask"},
		{"the history", at(historySQL, 0, denied), "its history cannot be read"},
		{"a history of two rows", at(historySQL, 0, "a\nb\n"), "its history cannot be read"},
		{"the look at the streams", at(sessionsSQL, 2, denied), "nobody knows how far they are"},
		{"the end of a session", func(r *stopRig, db *fakeServer) {
			at("KILL ", 0, "ERROR 1095 (HY000): You are not owner of thread 7")(r, db)
		}, "did not get everything: the stream did not run out to node-b"},
		{"the history afterwards", at(historySQL, 1, denied), "its history cannot be read"},
		{"a history that changed", func(_ *stopRig, db *fakeServer) { db.written = 1 }, "written to after"},
		{"the stop", func(r *stopRig, _ *fakeServer) {
			r.eng.stopErr = func(name string) error { return errors.New("no answer from the Engine") }
		}, "no answer from the Engine"},
		{"the end", func(_ *stopRig, db *fakeServer) { db.exit = 137 }, "exit code 137"},
		{"the removal", func(r *stopRig, _ *fakeServer) {
			r.eng.mu.Lock()
			defer r.eng.mu.Unlock()
			r.eng.removeErr[containerName(siteA, "db")] = errors.New("device or resource busy")
		}, "device or resource busy"},
	} {
		run := func(t *testing.T) {
			r := newStopRig(t)
			r.limit = 2 * time.Minute
			db := r.shop(t, siteA)
			c.prepare(r, db)
			old := r.eng.containerIDs()
			r.with(siteA, "db", func(s *fakeServer) { s.reopened = 0 })
			err := r.suspend(t)
			if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), siteA) {
				t.Fatalf("Suspend = %v", err)
			}
			if st := r.sites.get(siteA).Observed; hasPoint(st) || st.Status == store.ContainerStopped || strings.Contains(st.Message, "node-b") {
				t.Errorf("the record = %+v", st)
			}
			if got := r.m.SuspendedSites(); !slices.Equal(got, []string{siteA}) {
				t.Fatalf("SuspendedSites = %v", got)
			}
			if c.name != "the removal" && db.reopened == 0 {
				t.Error("the replicas are still refused")
			}

			r.eng.says, r.eng.stopErr = nil, nil
			r.eng.mu.Lock()
			clear(r.eng.removeErr)
			r.eng.mu.Unlock()
			r.calledOff(t)
			if st := r.sites.get(siteA).Observed; st.Status != store.ContainerRunning || st.Message != "" || hasPoint(st) {
				t.Errorf("afterwards = %+v", st)
			}
			for name, id := range r.eng.containerIDs() {
				if old[name] == id {
					t.Errorf("%s is still the old container", name)
				}
			}
			if db.readOnly || db.refused || !db.checks {
				t.Errorf("the database afterwards: %+v", db)
			}
		}
		t.Run(c.name, func(t *testing.T) { synctest.Test(t, run) }) // some wait for their bound
	}
}

// A follower goes by the record: without the checkpoint it would give up a good
// replica and copy the files. So a stop that could not be recorded is none.
func TestAStopThatCannotBeRecordedIsNotDone(t *testing.T) {
	full := func(r *stopRig, err error) {
		r.sites.mu.Lock()
		defer r.sites.mu.Unlock()
		r.sites.setErr = err
	}
	for _, c := range []struct {
		name    string
		prepare func(r *stopRig, db *fakeServer)
		stops   bool // the database was stopped
		fails   bool
	}{
		{"once the database stopped", func(r *stopRig, _ *fakeServer) {
			r.eng.onStop = func(_ context.Context, name string) {
				if strings.HasSuffix(name, "-db") {
					full(r, errors.New("no space left on device"))
				}
			}
		}, true, true},
		{"from the start", func(r *stopRig, _ *fakeServer) { full(r, errors.New("no space left on device")) }, false, true},
		{"without a replica", func(r *stopRig, db *fakeServer) {
			db.streams = nil
			full(r, errors.New("no space left on device"))
		}, false, true},
		{"with the replicas off", func(r *stopRig, _ *fakeServer) {
			r.m.cfg.Databases.On = false
			full(r, errors.New("no space left on device"))
		}, false, false},
		{"the site is gone", func(r *stopRig, _ *fakeServer) { full(r, ext.ErrSiteGone) }, true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newStopRig(t)
			c.prepare(r, r.shop(t, siteA))
			err := r.suspend(t)
			if got := slices.Contains(r.eng.events, "stop db within 30s"); got != c.stops {
				t.Errorf("the database was stopped: %v; events %v", got, r.eng.events)
			}
			if got := r.m.SuspendedSites(); !slices.Equal(got, []string{siteA}) {
				t.Errorf("SuspendedSites = %v", got)
			}
			if !c.fails {
				if err != nil {
					t.Errorf("Suspend = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), siteA) || !strings.Contains(err.Error(), "its state could not be recorded: no space left on device") {
				t.Fatalf("Suspend = %v", err)
			}
			full(r, nil)
			r.calledOff(t)
			if st := r.sites.get(siteA).Observed; st.Status != store.ContainerRunning || hasPoint(st) {
				t.Errorf("afterwards = %+v", st)
			}
		})
	}
}

// A process that ends in the middle of a stop leaves a project that runs in
// part, perhaps with a read-only database. The next one starts it anew.
func TestAStopThatWasCutOffStartsTheProjectAgain(t *testing.T) {
	r := newStopRig(t)
	db := r.shop(t, siteA)
	var left ext.ContainerState
	r.eng.onStop = func(_ context.Context, name string) {
		if strings.HasSuffix(name, "-app") {
			left = r.sites.get(siteA).Observed
		}
	}
	if err := r.suspend(t); err != nil {
		t.Fatal(err)
	}
	if left.Status != store.ContainerStarting || left.Message != suspendMessage || hasPoint(left) {
		t.Errorf("the record when the first container stops = %+v", left)
	}
	r.m.Unsuspend()
	db.readOnly = true
	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Observed = left })
	r.reconcile(t, siteA, false)
	if st := r.sites.get(siteA).Observed; st.Status != store.ContainerRunning || db.readOnly {
		t.Errorf("the next process left %+v, read-only %v", st, db.readOnly)
	}
}

// ---- what is recorded ----

func TestStoppedIsReportedWithTheCheckpoint(t *testing.T) {
	r := newStopRig(t)
	db := r.shop(t, siteA)
	before := r.sites.get(siteA).Observed
	if err := r.suspend(t); err != nil {
		t.Fatal(err)
	}
	stopped := 0
	for _, st := range r.reports {
		if st.Status != store.ContainerStopped {
			continue
		}
		stopped++
		i := slices.IndexFunc(st.Services, func(s ext.ContainerService) bool { return s.Name == "db" })
		if st.Services[i].Checkpoint != Checkpoint(db.set()) || st.Message != suspendMessage {
			t.Errorf("reported: %+v", st)
		}
		if st.AppliedHash != before.AppliedHash || st.AppliedSeq != before.AppliedSeq || !st.AppliedAt.Equal(before.AppliedAt) || st.RanHash != before.RanHash {
			t.Errorf("what was applied changed: %+v, was %+v", st, before)
		}
	}
	if stopped != 1 {
		t.Errorf("reported stopped %d times: %+v", stopped, r.reports)
	}
}

func TestARunningProjectHasNoCheckpoint(t *testing.T) {
	r := newStopRig(t)
	r.shop(t, siteA)
	if err := r.suspend(t); err != nil {
		t.Fatal(err)
	}
	if r.point(t, siteA, "db") == "" {
		t.Fatal("no checkpoint")
	}
	r.sites.onSet = func(_ string, st ext.ContainerState) {
		if hasPoint(st) {
			t.Errorf("%s has a checkpoint: %+v", st.Status, st)
		}
	}
	r.calledOff(t)
	r.m.fullScan(context.Background())
	if st := r.sites.get(siteA).Observed; st.Status != store.ContainerRunning || hasPoint(st) {
		t.Errorf("the record = %+v", st)
	}
}

func TestAProjectItsOwnerStoppedHasNoCheckpoint(t *testing.T) {
	// Before the switchover: it has none, and gets none.
	r := newStopRig(t)
	r.shop(t, siteA)
	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Enabled = false })
	if err := r.m.Stop(siteA); err != nil {
		t.Fatal(err)
	}
	if err := r.suspend(t); err != nil {
		t.Fatal(err)
	}
	if st := r.sites.get(siteA).Observed; st.Status != store.ContainerStopped || hasPoint(st) || len(r.reports) != 0 {
		t.Errorf("the record = %+v, reports %+v", st, r.reports)
	}
	// Afterwards: it loses the one it has.
	for name, stop := range map[string]func(r *stopRig) error{
		"by its owner": func(r *stopRig) error { return r.m.Stop(siteA) },
		"by the next look": func(r *stopRig) error {
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Enabled = false })
			r.reconcile(t, siteA, true)
			return nil
		},
		"for its plan": func(r *stopRig) error {
			r.m.holdOff(context.Background(), r.sites.get(siteA), "over the plan")
			return nil
		},
		"by a start that fails": func(r *stopRig) error {
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Compose, cs.RestartSeq = []byte("services: 7\n"), cs.RestartSeq+1 })
			r.reconcile(t, siteA, true)
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newStopRig(t)
			r.shop(t, siteA)
			if err := r.suspend(t); err != nil {
				t.Fatal(err)
			}
			if r.point(t, siteA, "db") == "" {
				t.Fatal("no checkpoint")
			}
			r.m.Unsuspend()
			if err := stop(r); err != nil {
				t.Fatal(err)
			}
			if st := r.sites.get(siteA).Observed; hasPoint(st) {
				t.Errorf("the record = %+v", st)
			}
		})
	}
}

// So the next writer needs no copy of its files. It is started again when the
// writer stays, like any project that was stopped, and loses its checkpoint.
func TestAProjectInErrorGetsACheckpointForItsRunningDatabase(t *testing.T) {
	const why = "could not start: no answer"
	for _, c := range []struct {
		name    string
		prepare func(r *stopRig, db *fakeServer)
		point   bool
		err     string
	}{
		{"its database runs", func(*stopRig, *fakeServer) {}, true, ""},
		{"its database does not run", func(r *stopRig, _ *fakeServer) { r.eng.setState(containerName(siteA, "db"), "exited") }, false, ""},
		{"no replica is connected", func(_ *stopRig, db *fakeServer) { db.streams = nil }, false, ""},
		{"the stop fails", func(_ *stopRig, db *fakeServer) { db.written = 1 }, false, "written to after"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newStopRig(t)
			db := r.shop(t, siteA)
			r.sites.update(siteA, func(cs *ext.ContainerSite) {
				cs.Observed.Status, cs.Observed.Message = store.ContainerError, why
			})
			c.prepare(r, db)
			if err := r.suspend(t); (err == nil) != (c.err == "") || err != nil && !strings.Contains(err.Error(), c.err) {
				t.Fatalf("Suspend = %v", err)
			}
			st, want := r.sites.get(siteA).Observed, ""
			if c.point {
				want = Checkpoint(db.set())
			}
			if got := r.point(t, siteA, "db"); got != want || st.Status != store.ContainerError || st.Message != why {
				t.Errorf("checkpoint %q in %+v", got, st)
			}
			if got := len(r.m.SuspendedSites()) == 1; got != (c.point || c.err != "") {
				t.Errorf("it is started again: %v", got)
			}
			if c.err != "" {
				return
			}
			if got := r.eng.siteObjects(siteA); len(got) != 0 {
				t.Errorf("left: %v", got)
			}
			r.calledOff(t)
			if st := r.sites.get(siteA).Observed; hasPoint(st) {
				t.Errorf("afterwards: %+v", st)
			}
		})
	}
}

// ---- time ----

func manySites(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = strings.Repeat(string(rune('a'+i)), 26)
	}
	return out
}

// Projects whose databases have replicas mostly wait, so more of them stop at
// a time than of the others, and never more than suspendDatabases.
func TestSuspendStopsTwelveProjectsWithADatabaseAtOnce(t *testing.T) {
	r := newStopRig(t)
	ids := manySites(20)
	for _, id := range ids {
		r.shop(t, id)
	}
	var (
		mu         sync.Mutex
		once       sync.Once
		here, peak int
		twelve     = make(chan struct{})
	)
	r.eng.onStop = func(_ context.Context, name string) {
		if !strings.HasSuffix(name, "-db") {
			return
		}
		mu.Lock()
		here++
		peak = max(peak, here)
		if here == 12 {
			once.Do(func() { close(twelve) })
		}
		mu.Unlock()
		select {
		case <-twelve:
			time.Sleep(50 * time.Millisecond) // for a thirteenth, were there one
		case <-time.After(waitFor / 2):
			t.Error("twelve did not come")
			once.Do(func() { close(twelve) })
		}
		mu.Lock()
		here--
		mu.Unlock()
	}
	if err := r.suspend(t); err != nil {
		t.Fatal(err)
	}
	if peak != 12 {
		t.Errorf("%d projects were stopped at once", peak)
	}
	for _, id := range ids {
		if got := r.point(t, id, "db"); got == "" || got == Unproven {
			t.Errorf("%s: checkpoint %q", id, got)
		}
	}
}

// Once a project failed, the switchover is off. Those under way end cleanly, and
// all others run on as if nothing had been.
func TestNoFurtherProjectStopsAfterAFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newStopRig(t)
		ids := manySites(20)
		for _, id := range ids {
			r.shop(t, id)
		}
		before := r.eng.containerIDs()
		var bad string
		r.eng.says = func(name, statement string, _ int) string {
			if statement != readOnlySQL {
				return ""
			}
			r.eng.mu.Lock()
			first := bad == ""
			if first {
				bad = name
			}
			r.eng.mu.Unlock()
			time.Sleep(time.Second) // until twelve are under way
			if first {
				return "ERROR 1205 (HY000) at line 1: Lock wait timeout exceeded; try restarting transaction"
			}
			time.Sleep(time.Second)
			return ""
		}
		err := r.suspend(t)
		if err == nil || !strings.HasPrefix(err.Error(), "1 project(s) could not be stopped") || !strings.Contains(err.Error(), "8 were left alone after that, the others were stopped: ") {
			t.Fatalf("Suspend = %v", err)
		}
		again := r.m.SuspendedSites()
		if len(again) != 12 {
			t.Errorf("%d projects are started again", len(again))
		}
		now := r.eng.containerIDs()
		for _, id := range ids {
			st, db := r.sites.get(id).Observed, containerName(id, "db")
			switch {
			case db == bad:
				if hasPoint(st) || !strings.Contains(err.Error(), id) {
					t.Errorf("%s failed: %+v", id, st)
				}
			case slices.Contains(again, id):
				if p := r.point(t, id, "db"); st.Status != store.ContainerStopped || p == "" || p == Unproven {
					t.Errorf("%s was under way: %+v", id, st)
				}
			case st.Status != store.ContainerRunning || st.Message != "" || now[db] == "" || now[db] != before[db] || r.eng.server(db).refused:
				t.Errorf("%s was left alone: %+v", id, st)
			}
		}
	})
}

// A project whose start was cancelled does not run, also when it was left alone
// after that. The next look at it starts it.
func TestACancelledStartIsMadeUpFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newClusterRig(t, "node-a", nil)
		r.eng.mu.Lock()
		r.eng.pullHook = func(ctx context.Context, _ string) error {
			<-ctx.Done()
			return ctx.Err()
		}
		r.eng.removeHook = func(context.Context, string) error {
			time.Sleep(time.Second)
			return errors.New("device or resource busy")
		}
		r.eng.mu.Unlock()
		r.caps["acct"] = 1000
		ids := manySites(6)
		for _, id := range ids {
			r.sites.add(id, "acct", "services:\n  web:\n    image: alpine-dotnet-10\n")
			go r.m.reconcileID(context.Background(), id, true)
		}
		synctest.Wait()
		for _, id := range ids {
			r.eng.put("sb-"+id+"-old", objLabels(id, "old", "node-a"), "running")
		}
		err := suspendWithin(t, r.m, waitFor)
		if err == nil || !strings.Contains(err.Error(), "2 were left alone") {
			t.Fatalf("Suspend = %v", err)
		}
		again := r.m.SuspendedSites()
		if len(again) != 4 {
			t.Errorf("SuspendedSites = %v", again)
		}
		r.eng.mu.Lock()
		r.eng.pullHook, r.eng.removeHook = nil, nil
		r.eng.mu.Unlock()
		r.m.Unsuspend()
		if _, err := r.sites.RestartContainerSites(again); err != nil {
			t.Fatal(err)
		}
		for _, id := range ids {
			r.m.reconcileID(context.Background(), id, false)
			if st := r.sites.get(id).Observed; st.Status != store.ContainerRunning {
				t.Errorf("%s afterwards: %+v", id, st)
			}
		}
	})
}

// Whatever takes too long, in each of the steps: Suspend is back when its time
// is over, names every project it did not get stopped, and has those started
// again that it stopped in part. One whose turn did not come runs on as it was.
func TestSuspendStaysWithinItsDeadline(t *testing.T) {
	slow := func(statement string, before int) func(*stopRig, string) {
		return func(r *stopRig, _ string) {
			r.eng.says = func(_, s string, came int) string {
				if strings.HasPrefix(s, statement) && came >= before {
					return hang
				}
				return ""
			}
		}
	}
	stops := func(service string) func(*stopRig, string) {
		return func(r *stopRig, _ string) {
			r.eng.onStop = func(ctx context.Context, name string) {
				if strings.HasSuffix(name, service) {
					<-ctx.Done()
				}
			}
		}
	}
	for name, prepare := range map[string]func(r *stopRig, site string){
		"the app":            stops("-app"),
		"the count":          slow(sessionsSQL, 0),
		"the read-only wait": slow(readOnlySQL, 0),
		"a session that stays": func(r *stopRig, site string) {
			r.with(site, "db", func(s *fakeServer) { s.others = []int{1 << 30} })
		},
		"the history": slow(historySQL, 0),
		"a stream": func(r *stopRig, site string) {
			r.with(site, "db", func(s *fakeServer) { s.streams[0].stuck, s.streams[0].unsent = true, 1 })
		},
		"the look at the streams": slow(sessionsSQL, 2),
		"the server":              stops("-db"),
	} {
		t.Run(name, func(t *testing.T) {
			r := newStopRig(t)
			ids := manySites(20)
			before := map[string]string{}
			for _, id := range ids {
				r.shop(t, id)
				prepare(r, id)
				before[id] = r.sites.get(id).Observed.Status
			}
			err := suspendWithin(t, r.m, 500*time.Millisecond)
			if err == nil {
				t.Fatal("no error")
			}
			again := r.m.SuspendedSites()
			if len(again) != 12 || !strings.Contains(err.Error(), "8 were left alone") {
				t.Errorf("%d projects are started again after %v", len(again), err)
			}
			for _, id := range ids {
				reached := slices.Contains(again, id)
				if strings.Contains(err.Error(), id) != reached {
					t.Errorf("%s is named: %v, but was reached: %v", id, !reached, reached)
				}
				st := r.sites.get(id).Observed
				if hasPoint(st) || st.Status == store.ContainerStopped {
					t.Errorf("%s: %+v", id, st)
				}
				if !reached && (st.Status != store.ContainerRunning || st.Message != "") {
					t.Errorf("%s was not reached and is %+v", id, st)
				}
				for what, l := range map[string]siteMutex{"site": r.m.siteLock(id), "database": r.m.watched(id, "db").lock} {
					select {
					case l <- struct{}{}:
						<-l
					default:
						t.Errorf("the %s's lock of %s is still held", what, id)
					}
				}
			}
		})
	}
}

// ---- the password ----

func TestAStopKeepsThePasswordToItself(t *testing.T) {
	var logs bytes.Buffer
	saved := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(saved)
	r := newStopRig(t)
	r.shop(t, siteA)
	password := dbreplica.Password(testSecret, siteA, "data")
	r.eng.says = func(_, statement string, _ int) string {
		if statement == readOnlySQL {
			return "ERROR 1064 (42000): near '" + password + "'"
		}
		return ""
	}
	err := r.suspend(t)
	if err == nil {
		t.Fatal("no error")
	}
	for what, text := range map[string]string{"error": err.Error(), "log": logs.String(), "record": fmt.Sprint(r.reports), "command": fmt.Sprint(r.eng.argv)} {
		if strings.Contains(text, password) {
			t.Errorf("the password is in the %s", what)
		}
	}
}
