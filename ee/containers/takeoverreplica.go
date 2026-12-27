//go:build ee

package containers

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path"
	"slices"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/internal/ext"
)

// The steps that make a replica the database of its site:
//
//  1. Its server applies what it had received, reads which events the old writer
//     ran, forgets that writer, and is stopped (received).
//  2. Its container and network go.
//  3. Its folder and the site's change places (place).
//  4. It is noted down that the database came from a replica, for the backups, and
//     the record goes.
//
// The record names the epoch from the first of them. What has happened can be seen
// on the disk: events.sql is written once the server has nothing left to do, and
// the replica's folder is no longer beside the site when it is in its place.

const (
	// receivedWithin bounds the wait for what a replica received, while its server
	// runs. A transaction can run as long as it did on the old writer.
	receivedWithin = time.Hour
	// answersWithin is what a server has after that to say which events it has, and
	// to forget the old writer.
	answersWithin = 10 * time.Minute
	// statementWithin bounds each statement: a server may take one and never answer.
	statementWithin = 30 * time.Second
	// takeOverLook is the pause between two looks at a server that is waited for.
	takeOverLook = 5 * time.Second
	// comesUpWithin is how long a server that comes up counts as work. From then on
	// it is waited for, and holds up no other.
	comesUpWithin = time.Minute
	// serverTries is how often a server that does not come up, or ends, is started,
	// a minute apart, before its folder is taken as it is.
	serverTries = 3

	resetReplica = "STOP REPLICA; RESET REPLICA ALL"
)

// executedQuery is what a server has.
const executedQuery = "SELECT @@GLOBAL.gtid_executed"

// replica goes on with a record that names a replica as the copy to start from.
func (t *taking) replica(ctx context.Context, r dbreplica.Record) (over bool, err error) {
	m := t.m
	placed, err := m.placed(t.site, r)
	if err != nil {
		return false, err
	}
	switch at := standingAt(m.copiesDir(t.site, r.Folder), r.Data); {
	case placed:
	case at == standsUnknown || at == standsFile:
		return false, fmt.Errorf("what is at %s is no folder, or cannot be read", dbreplica.DataPath(t.site, r.Folder, r.Data))
	case at != standsFolder:
		// Also when another epoch's take-over may have placed it: what became of
		// the site's folder since then, nobody knows.
		if m.saysNew(t.site+"/"+r.Folder, "gone") {
			slog.Error("containers: a project does not start: the copy that its database is to start from is not there; `sitebin cluster status` says what can be done",
				append(t.log(), "service", r.Service, "folder", r.Folder, "copy", r.Data)...)
		}
		return false, t.empty(ctx, r.Folder)
	default:
		if r, err = t.begin(ctx, r); err != nil {
			return false, err
		}
		if err := t.received(ctx, r); err != nil {
			return false, err
		}
	}
	if err := t.empty(ctx, r.Folder); err != nil {
		return false, err
	}
	if err := t.did("containers"); err != nil {
		return false, err
	}
	if err := t.place(r); err != nil {
		return false, err
	}
	// The next backup is not to take the change for a restore. That is no reason to
	// keep a database from its site.
	if err := dbreplica.NoteFromReplica(m.dataDir, t.site, r.Folder, t.epoch); err != nil {
		slog.Error("containers: note that a database came from its replica", append(t.log(), "folder", r.Folder, "err", err)...)
	}
	if err := t.did("from-replica"); err != nil {
		return false, err
	}
	if err := t.settle(r); err != nil {
		return false, err
	}
	if err := t.end(r); err != nil {
		return false, err
	}
	slog.Info("containers: a database was taken over from its replica", append(t.log(), "service", r.Service, "folder", r.Folder, "epoch", t.epoch)...)
	return true, nil
}

// begin notes in which epoch the take-over is made. What one of another epoch has
// left counts for nothing: the replica may have followed a writer since.
func (t *taking) begin(ctx context.Context, r dbreplica.Record) (dbreplica.Record, error) {
	m := t.m
	if err := t.stopProject(ctx, r); err != nil {
		return r, err
	}
	if r.Taking != t.epoch {
		if r.Old != "" { // nothing may run on a folder that is moved
			if ct, _, err := t.r.containerOn(ctx, &replicaDB{site: t.site, folder: r.Folder}, r.Old); err != nil {
				return r, err
			} else if ct != nil {
				if err := t.r.removeReplica(ctx, ContainerSummary{ID: ct.id, Names: []string{"/" + ct.name}}); err != nil {
					return r, err
				}
			}
		}
		if err := dbreplica.RemoveEvents(m.dataDir, t.site, r.Folder); err != nil {
			return r, err
		}
		unlock := dbreplica.LockCopies(t.site)
		defer unlock()
		now, there, err := dbreplica.Load(m.dataDir, t.site, r.Folder)
		if err != nil {
			return r, err
		} else if !there || now.Use != r.Use || now.Data != r.Data || now.Old != r.Old {
			return r, errors.New("its record was changed meanwhile")
		}
		if err := t.keepOld(now); err != nil {
			return r, err
		}
		if now.Old != "" {
			now.Old, now.OldSince, now.Lacks = "", time.Time{}, ""
		}
		now.Taking = t.epoch
		if _, err := dbreplica.Save(m.dataDir, t.site, now); err != nil {
			return r, err
		}
		r = now
		slog.Info("containers: a database is being taken over from its replica", append(t.log(), "service", r.Service, "folder", r.Folder, "copy", r.Data, "epoch", t.epoch)...)
	}
	return r, t.did("taking")
}

// stopProject removes the containers of a project that runs, as it does when an
// operator has another copy put in the place of its database.
func (t *taking) stopProject(ctx context.Context, r dbreplica.Record) error {
	m := t.m
	list, err := m.eng.ContainerList(ctx, labelManaged+"=true", labelSite+"="+t.site)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(list, func(c ContainerSummary) bool { return c.Labels[labelSite] == t.site && m.own(c.Labels) }) {
		return nil
	}
	slog.Info("containers: a project is stopped while its database is taken over", append(t.log(), "folder", r.Folder)...)
	return m.teardown(ctx, t.site)
}

// ---- what the replica had received ----

var (
	errNotUp   = errors.New("the replica's server did not come up")
	errItEnded = errors.New("the replica's server ended")
	errGivenUp = errors.New("the replica's server runs, and has not done what was left for it in time")
)

// serverWait is what this process remembers of the wait for one replica's server,
// from one try to the next.
type serverWait struct {
	tries int           // in which it did not come up, or ended
	spent time.Duration // while it ran
	most  time.Duration // of that
	// gone: what it had not applied when its time was over was given up.
	gone bool
}

// waitFor is what is remembered of a record's server. Only the goroutine that is
// at its site changes it.
func (t *taking) waitFor(r dbreplica.Record) *serverWait {
	m, key := t.m, t.waitKey(r)
	m.mu.Lock()
	defer m.mu.Unlock()
	w := m.takes.waits[key]
	if w == nil {
		w = &serverWait{most: receivedWithin}
		m.takes.waits[key] = w
	}
	return w
}

func (t *taking) waitKey(r dbreplica.Record) string {
	return fmt.Sprintf("%s/%s/%s/%d", t.site, r.Folder, r.Data, t.epoch)
}

func (t *taking) waitIsOver(r dbreplica.Record) {
	t.m.mu.Lock()
	defer t.m.mu.Unlock()
	delete(t.m.takes.waits, t.waitKey(r))
}

// ran counts the time since last, in which the server ran, and reports whether
// there is any left. While nobody knows whether it runs, no time passes.
func (w *serverWait) ran(last *time.Time) (over bool) {
	now := time.Now()
	w.spent += now.Sub(*last)
	*last = now
	return w.spent > w.most
}

// received has the replica's server do what is left for it. What that is can be in
// its relay log alone, and is gone when the server ends. So one that runs is waited
// for, whatever it answers, until its time is over. One that does not come up, or
// ends, in serverTries does no good to anybody. Then the database is what is in its
// folder, with none of its events on.
func (t *taking) received(ctx context.Context, r dbreplica.Record) error {
	m := t.m
	there, err := t.r.containersOf(ctx, t.site, r.Folder)
	if err != nil {
		return err
	}
	if _, read, err := dbreplica.ReadEvents(m.dataDir, t.site, r.Folder); err != nil {
		return err
	} else if read && len(there) == 0 {
		return nil // an earlier try got this far
	}
	w := t.waitFor(r)
	err = t.finish(ctx, r, w)
	if err == nil {
		t.waitIsOver(r)
		return t.did("stopped")
	}
	if ctx.Err() != nil {
		return err
	}
	switch {
	case errors.Is(err, errGivenUp):
	case errors.Is(err, errNotUp), errors.Is(err, errItEnded):
		if w.tries++; w.tries < serverTries {
			return fmt.Errorf("%w (try %d of %d)", err, w.tries, serverTries)
		}
	default:
		return err
	}
	slog.Error("containers: the server of a replica that is taken over does not do what is left for it; the database starts with what is in its folder, and with its events switched off",
		append(t.log(), "service", r.Service, "folder", r.Folder, "err", err)...)
	if err := t.work(ctx); err != nil {
		return err
	}
	if err := t.mayLack(r); err != nil {
		return err
	}
	if err := t.writeEvents(r, []byte(eventsUnread)); err != nil {
		return err
	}
	t.waitIsOver(r)
	return nil
}

// replicaServer is the server of the replica that is taken over, which answers.
type replicaServer struct {
	sql  replicaSQL
	id   string // its container's
	name string
	st   replicaState
	// since is when it last started, zero when that was only now.
	since time.Time
}

// ask is one statement, and nobody waits for its answer for good.
func (s *replicaServer) ask(ctx context.Context, statement string) ([][]string, error) {
	ctx, cancel := context.WithTimeout(ctx, statementWithin)
	defer cancel()
	return s.sql.query(ctx, false, statement)
}

// finish is one try of received.
func (t *taking) finish(ctx context.Context, r dbreplica.Record, w *serverWait) error {
	var s *replicaServer
	for again := false; ; again = true {
		var err error
		if s, err = t.server(ctx, r, w); err != nil {
			return err
		}
		err = t.drain(ctx, r, s, w)
		if err == nil {
			break
		}
		if !errors.Is(err, errItEnded) || again {
			return err
		}
		// What it had not applied is gone with its relay log. It is still asked
		// for the events, and to forget the old writer.
	}
	w.most = w.spent + answersWithin
	file, on := []byte(eventsUnread), 0
	var events []replicaEvent
	err := t.insist(ctx, r, s, w, eventsQuery, func(rows [][]string) (err error) {
		events, err = readEvents(rows)
		return err
	})
	switch {
	case err == nil:
		file, on = t.eventsFile(r, events)
	case errors.Is(err, errGivenUp):
		slog.Error("containers: which events a replica has cannot be read; they stay switched off", append(t.log(), "service", r.Service, "err", err)...)
		w.most = w.spent + answersWithin
	default:
		return fmt.Errorf("its events: %w", err)
	}
	if s.st.channel {
		if err := t.insist(ctx, r, s, w, resetReplica, nil); err != nil {
			return fmt.Errorf("it does not forget the writer before: %w", err)
		}
		if err := t.did("reset"); err != nil {
			return err
		}
	}
	// This file says that the server has nothing left to do. So it comes after the
	// reset; the events are read again without it, and still say where they are from.
	if err := t.writeEvents(r, file); err != nil {
		return err
	}
	slog.Info("containers: a replica has applied what it had received", append(t.log(), "service", r.Service, "folder", r.Folder, "events", on)...)
	if err := t.did("events"); err != nil {
		return err
	}
	return t.m.eng.ContainerStop(ctx, s.id, replicaGrace)
}

// insist asks the server until it answers and read takes that, or it ended, or its
// time is over.
func (t *taking) insist(ctx context.Context, r dbreplica.Record, s *replicaServer, w *serverWait, statement string, read func([][]string) error) error {
	for last := time.Now(); ; {
		queued := time.Now()
		if err := t.work(ctx); err != nil {
			return err
		}
		last = last.Add(time.Since(queued)) // that is not the server's time
		rows, err := s.ask(ctx, statement)
		if err == nil && read != nil {
			err = read(rows)
		}
		if err == nil {
			return nil
		}
		if err := t.lost(ctx, r, s, 0, err); err != nil {
			return err
		}
		if w.ran(&last) {
			return fmt.Errorf("%w: %w", errGivenUp, err)
		}
		t.rest()
		if err := pause(ctx, takeOverLook); err != nil {
			return err
		}
	}
}

// server brings the replica's server up, in the container it has or in a new one,
// and waits until it answers.
func (t *taking) server(ctx context.Context, r dbreplica.Record, w *serverWait) (*replicaServer, error) {
	eng, db := t.m.eng, &replicaDB{site: t.site, folder: r.Folder}
	list, err := t.r.containersOf(ctx, t.site, r.Folder)
	if err != nil {
		return nil, err
	}
	ct, in, err := t.r.containerOn(ctx, db, r.Data)
	if err != nil {
		return nil, err
	}
	for _, c := range list { // one on another copy, or that made one
		if ct == nil || c.ID != ct.id {
			if err := t.r.removeReplica(ctx, c); err != nil {
				return nil, err
			}
		}
	}
	if ct == nil {
		name, img, body, err := t.body(r)
		if err != nil {
			return nil, err
		}
		if err := t.r.pullImage(ctx, img); err != nil {
			// The project does not start without it either, so this is waited for.
			return nil, fmt.Errorf("the image %s: %v", img.Display, err)
		}
		id, err := t.r.makeReplica(ctx, t.site, r.Folder, name, body)
		if err != nil {
			return nil, t.notUp(ctx, r, err)
		}
		ct = &onCopy{id, name}
	}
	if !in.State.Running {
		if err := eng.ContainerStart(ctx, ct.id); err != nil {
			return nil, t.notUp(ctx, r, err)
		}
	}
	passwords := []string{dbreplica.Password(t.r.secret, t.site, r.Folder)}
	earlier, err := dbreplica.EarlierPasswords(t.m.dataDir, t.site, r.Folder, passwords[0])
	if err != nil {
		slog.Warn("containers: which password a replica's server has from before cannot all be read", append(t.log(), "folder", r.Folder, "err", err)...)
	}
	passwords = append(passwords, earlier...)
	s := &replicaServer{id: ct.id, name: ct.name, sql: replicaSQL{eng: t.r.exec, container: ct.name, password: passwords[0]}}
	if in.State.Running {
		s.since = in.State.StartedAt
	}
	tried := 0
	for begun, last := time.Now(), time.Now(); ; {
		if err = s.look(ctx); err == nil {
			if s.sql.password != passwords[0] {
				slog.Info("containers: the server of a replica still has the password of the instance's secret before", append(t.log(), "folder", r.Folder)...)
			}
			return s, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if refusesPassword(err) {
			// It has the password of its last start, and that may have been before
			// the instance got its secret of today.
			tried++
			if s.sql.password = passwords[tried%len(passwords)]; tried%len(passwords) != 0 {
				continue
			}
		}
		if in, ierr := eng.ContainerInspect(ctx, ct.id); errors.Is(ierr, errNotFound) || ierr == nil && !in.State.Running {
			return nil, fmt.Errorf("%w: its container ended with %d", errNotUp, in.State.ExitCode)
		} else if ierr != nil {
			return nil, ierr
		}
		if w.ran(&last) {
			return nil, fmt.Errorf("%w: %w", errGivenUp, err)
		}
		if time.Since(begun) > comesUpWithin {
			t.rest()
		}
		if err := pause(ctx, time.Second); err != nil {
			return nil, err
		}
	}
}

// refusesPassword reports whether the server let nobody in with this password.
func refusesPassword(err error) bool {
	var e sqlError
	return errors.As(err, &e) && e.Code == 1045
}

// notUp is what an error of the Engine means that kept a container from being
// made or started: that the server did not come up, when the Engine answers
// everything else. Of what only the Engine is to blame for, it returns the error.
func (t *taking) notUp(ctx context.Context, r dbreplica.Record, cause error) error {
	var refused *engineError
	if !errors.As(cause, &refused) {
		return cause
	}
	if _, err := t.r.containersOf(ctx, t.site, r.Folder); err != nil {
		return err
	}
	return fmt.Errorf("%w: %w", errNotUp, cause)
}

func (s *replicaServer) look(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, statementWithin)
	defer cancel()
	rows, err := s.sql.queryNamed(ctx, replicaQuestion)
	if err != nil {
		return err
	}
	st, err := readReplicaState(rows)
	if err == nil {
		s.st = st
	}
	return err
}

func pause(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// body is a container for the replica's server: as the project's service says it,
// or a plain one when the project has none for this folder any more, or one that
// rules out a replica now. The data is the same either way.
func (t *taking) body(r dbreplica.Record) (name string, img Image, body CreateBody, err error) {
	lim := func(service string) ext.ContainerLimits { return t.m.limits.For(t.cs.Limits, service) }
	if sv := (&siteView{spec: t.spec}).service(r.Folder); sv != nil {
		if body, err = t.r.replicaBody(t.site, *sv, r, lim(sv.Name)); err == nil {
			return replicaName(t.site, sv.Name, t.m.cfg.Node), sv.Image, body, nil
		}
	}
	img, _ = Lookup("mysql-8.4")
	for _, s := range t.cs.Observed.Services {
		if ran, ok := Lookup(s.Image); ok && databaseFolder(s) == r.Folder {
			img = ran
		}
	}
	plain := Service{Name: r.Service, Image: img, Volumes: []Volume{{Folder: r.Folder, Target: img.DataDir}}}
	body, err = t.r.replicaBody(t.site, plain, r, lim(plain.Name))
	return replicaName(t.site, plain.Name, t.m.cfg.Node), img, body, err
}

// drain waits until the replica has applied everything it had received. An error
// is that the server ended, or that the try is over; what it did not apply is noted
// before it answers, for the operator and the site's owner. The database has
// everything else, so nothing of that keeps the project from starting.
//
// A server that is given up is ended, and answers errItEnded like one that did.
func (t *taking) drain(ctx context.Context, r dbreplica.Record, s *replicaServer, w *serverWait) error {
	if !s.st.channel || w.gone {
		return nil // an earlier try got past the reset, or gave up
	}
	t.rest() // whoever waits holds up no other
	// This comes before the first statement: a server that ends at it, and a crash,
	// lose what is left, and nobody can count it any more.
	left, said := s.st.left(), time.Time{}
	if left > 0 {
		if err := t.notApplied(r, left, 0); err != nil {
			return err
		}
	} else if len(s.st.received) == 0 {
		// A server that was started again does not know what it had received. One that
		// had everything after its start has received nothing since.
		if s.since.IsZero() || !r.LastSeen.After(s.since) {
			if err := t.mayLack(r); err != nil {
				return err
			}
		}
	} else if err := t.lacksNothing(r); err != nil {
		return err
	}
	// ended is that nothing comes from the old writer any more, single that it goes
	// on with one transaction at a time, and one that it does.
	ended, single, one := false, r.Reason == dbreplica.ReasonMemoryLimit, false
	for last := time.Now(); ; {
		var err error
		if !ended {
			_, err = s.ask(ctx, "STOP REPLICA IO_THREAD")
			ended = err == nil
		}
		if err == nil && single && !one {
			// Several transactions at a time need more than the server may have, or
			// are in each other's way.
			_, err = s.ask(ctx, oneAtATime)
			one = err == nil
		}
		if lerr := s.look(ctx); lerr == nil {
			left = s.st.left()
		} else {
			err = cmp.Or(err, lerr)
		}
		if err != nil {
			if err := t.lost(ctx, r, s, left, err); err != nil {
				return err
			}
		}
		over := w.ran(&last)
		stopped := err == nil && s.st.applying == threadStill
		switch {
		case err == nil && left == 0:
			if len(s.st.received) > 0 {
				if err := t.lacksNothing(r); err != nil {
					return err
				}
			}
			return cmp.Or(t.work(ctx), t.did("received"))
		case over:
			slog.Error("containers: a replica has not applied what it had received within an hour; the rest is given up", append(t.log(), "service", r.Service, "transactions", left, "err", err)...)
			w.most, w.gone = w.spent+answersWithin, true
			if err := cmp.Or(t.givenUp(r, left), t.work(ctx)); err != nil {
				return err
			}
			// It is in the middle of one. Only its end ends that for sure.
			if err := t.m.eng.ContainerStop(ctx, s.id, replicaGrace); err != nil {
				return err
			}
			return errItEnded
		case stopped && s.st.applyErr != 0 && one:
			slog.Error("containers: a replica cannot apply what it had received; the rest is given up", append(t.log(), "service", r.Service, "transactions", left, "mysql_error", s.st.applyErr)...)
			return cmp.Or(t.givenUp(r, left), t.work(ctx))
		case stopped && s.st.applyErr != 0:
			single = true
			slog.Warn("containers: a replica stopped at an error while it applied what it had received; it goes on with one transaction at a time", append(t.log(), "service", r.Service, "mysql_error", s.st.applyErr)...)
			continue
		case stopped:
			_, _ = s.ask(ctx, "START REPLICA SQL_THREAD") // the next look says what came of it
		}
		if left > 0 && time.Since(said) >= time.Minute {
			said = time.Now()
			if err := t.notApplied(r, left, 0); err != nil {
				return err
			}
			slog.Info(fmt.Sprintf("containers: a database is not started before its replica has applied what it had received; `docker stop %s` gives the rest up", s.name),
				append(t.log(), "service", r.Service, "transactions", left, "given_up_in", (w.most-w.spent).Round(time.Minute))...)
		}
		if err := pause(ctx, takeOverLook); err != nil {
			return err
		}
	}
}

// oneAtATime has a replica go on with one thread that applies.
const oneAtATime = "STOP REPLICA SQL_THREAD; SET GLOBAL replica_parallel_workers=1; START REPLICA SQL_THREAD"

// left is how many transactions a replica has received and not applied.
func (s replicaState) left() uint64 { return s.received.without(s.set).count() }

// lost is what a failed question to the server means: nil when it still runs and
// may answer the next one, errItEnded when it does not.
func (t *taking) lost(ctx context.Context, r dbreplica.Record, s *replicaServer, left uint64, cause error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	in, err := t.m.eng.ContainerInspect(ctx, s.id)
	switch {
	case errors.Is(err, errNotFound), err == nil && !in.State.Running:
	case err != nil:
		return err
	default:
		return nil
	}
	limit := 0
	if in.State.OOMKilled {
		limit = max(int(in.HostConfig.Memory>>20), 1)
	}
	slog.Error("containers: the server of a replica ended before it had done what was left for it",
		append(t.log(), "service", r.Service, "transactions_lost", left, "memory_limit_mb", limit, "exit", in.State.ExitCode, "err", cause)...)
	if left > 0 {
		if err := t.notApplied(r, left, limit); err != nil {
			return err
		}
	}
	return cmp.Or(t.work(ctx), errItEnded)
}

// notApplied notes how many transactions of the old writer a database does not
// have, and the memory limit that its server ended at, or 0.
func (t *taking) notApplied(r dbreplica.Record, left uint64, limitMB int) error {
	return dbreplica.SetNote(t.m.dataDir, t.site, r.Folder, dbreplica.NoteNotApplied, fmt.Sprintf("%d %d", left, limitMB))
}

// lacksNothing notes that the server has applied all it had received. An empty list
// of that says less.
func (t *taking) lacksNothing(r dbreplica.Record) error {
	return dbreplica.SetNote(t.m.dataDir, t.site, r.Folder, dbreplica.NoteNotApplied, dbreplica.LacksNothing)
}

// givenUp is notApplied for what is given up, also when nobody could count it.
func (t *taking) givenUp(r dbreplica.Record, left uint64) error {
	if left == 0 {
		return t.mayLack(r)
	}
	return t.notApplied(r, left, 0)
}

// mayLack notes that a database may lack changes which nobody can count. What was
// noted before says more.
func (t *taking) mayLack(r dbreplica.Record) error {
	if t.hadEverything(r) {
		return nil
	}
	if _, there, err := dbreplica.ReadNote(t.m.dataDir, t.site, r.Folder, dbreplica.NoteNotApplied); there || err != nil {
		return err
	}
	return dbreplica.SetNote(t.m.dataDir, t.site, r.Folder, dbreplica.NoteNotApplied, dbreplica.LacksUnknown)
}

// hadEverything reports whether there is nothing that a replica could lack: a planned
// switch goes ahead only once CheckCheckpoints said here that each replica has what
// its primary had when it stopped, and a node on which nobody could ask that notes so
// (NoteNotApplied) before it agrees. Of a copy that a person chose, it says nothing.
func (t *taking) hadEverything(r dbreplica.Record) bool {
	return t.kind == epochSwitchover && !r.EventsUnknown
}

// lacks is what a kept copy says of a database that the note on what it lacks is
// about, "" for nothing.
func (t *taking) lacks(folder string) (string, error) {
	note, _, err := dbreplica.ReadNote(t.m.dataDir, t.site, folder, dbreplica.NoteNotApplied)
	if note == dbreplica.LacksNothing {
		note = ""
	}
	return note, err
}

// settle takes the note away of a database that lacks nothing. It is there until
// the take-over is over: the server does not know any more what it had received
// once it was started again.
func (t *taking) settle(r dbreplica.Record) error {
	note, _, err := dbreplica.ReadNote(t.m.dataDir, t.site, r.Folder, dbreplica.NoteNotApplied)
	if err != nil || note != dbreplica.LacksNothing {
		return err
	}
	return dbreplica.ClearNote(t.m.dataDir, t.site, r.Folder, dbreplica.NoteNotApplied)
}

// missingChanges is what the project's owner is to know of databases that a
// take-over has not brought here whole. said ends that, once a state says it.
func (m *Manager) missingChanges(id string, spec *Spec) (texts []string, said func()) {
	var folders []string
	if m.cfg.Node != "" {
		for _, s := range describe(spec, nil) {
			folder := databaseFolder(s)
			if folder == "" || slices.Contains(folders, folder) {
				continue
			}
			note, _, err := dbreplica.ReadNote(m.dataDir, id, folder, dbreplica.NoteNotApplied)
			if err == nil && note != "" {
				if _, there, same, terr := takenOver(m.dataDir, id, folder); terr != nil {
					err = terr
				} else if there && !same { // a restore put another one there, or the mark is gone
					slog.Warn("containers: another database is in the place of one that was taken over, or its mark is gone; what is said about that one's last changes ends", "site", id, "service", s.Name, "it", dbreplica.LacksText(note))
					note, err = "", dbreplica.ClearNote(m.dataDir, id, folder, dbreplica.NoteNotApplied)
				}
			}
			if err != nil {
				slog.Error("containers: read what a database lacks", "site", id, "folder", folder, "err", err)
			} else if text := dbreplica.LacksText(note); text != "" {
				texts, folders = append(texts, fmt.Sprintf("the database %s %s", s.Name, text)), append(folders, folder)
			}
		}
	}
	return texts, func() {
		for _, folder := range folders {
			if err := dbreplica.ClearNote(m.dataDir, id, folder, dbreplica.NoteNotApplied); err != nil {
				slog.Warn("containers: the note on what a database lacks stays", "site", id, "folder", folder, "err", err)
			}
		}
	}
}

// ---- its place ----

// place puts the replica's folder in the place of the site's, or finishes that,
// and keeps the one that stood there: for a short time when it was one that the
// files' replication wrote, else until somebody has decided about it.
func (t *taking) place(r dbreplica.Record) error {
	m, id := t.m, t.site
	defer dbreplica.LockCopies(id)()
	if !t.cs.Container {
		return errors.New("the site runs no containers")
	}
	k := dbreplica.Kept{Why: dbreplica.ReasonReplaced, Since: m.now().UTC(), Lacks: r.Lacks}
	if r.Exclude {
		k.Why, k.Waits = dbreplica.ReasonInTheWay, true
	}
	from := dbreplica.DataPath(id, r.Folder, r.Data)
	dir := m.copiesDir(id, r.Folder)
	for try := 1; ; try++ {
		var b [4]byte
		_, _ = rand.Read(b[:])
		noted := standingAt(dir, r.Data) == standsFolder && m.standing(id, r.Folder) == standsFolder
		name := "kept-" + k.Since.Format("20060102") + "-" + hex.EncodeToString(b[:])
		if noted {
			// The note comes first: a copy that nothing speaks of would be deleted.
			var err error
			if name, err = dbreplica.NoteKept(m.dataDir, id, r.Folder, "d-"+hex.EncodeToString(b[:]), k.Noted(k.Since)); err != nil {
				return err
			}
			if err := t.did("noted"); err != nil {
				return err
			}
		}
		err := m.sites.ReplaceVolume(id, r.Folder, from, dbreplica.DataPath(id, r.Folder, name))
		if errors.Is(err, fs.ErrNotExist) {
			err = nil // it is in place, and that is on the disk now
		}
		switch kept := standingAt(dir, name); {
		case kept == standsFolder && noted:
			slog.Info("containers: the folder that a replica takes the place of is kept for a while", append(t.log(), "folder", r.Folder, "copy", name, "waits", k.Waits)...)
		case noted:
			if uerr := dbreplica.UnnoteKept(m.dataDir, id, r.Folder, name); uerr != nil {
				slog.Warn("containers: remove the note of a copy that there is not", append(t.log(), "copy", name, "err", uerr)...)
			}
		case kept == standsFile:
			slog.Warn("containers: a file was in the place of a database's folder; it was moved away", append(t.log(), "folder", r.Folder, "file", path.Join(dbreplica.Dir, id, r.Folder, name))...)
		}
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrExist) || try >= placeTries {
			return err
		}
	}
	if !m.inPlace(id, r.Folder) {
		return errors.New("its folder is not in the site's files after the change")
	}
	return t.did("placed")
}
