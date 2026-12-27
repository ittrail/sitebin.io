//go:build ee

package containers

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
)

// The round of a database whose copy in use is a replica.

// noHistory are the writer's answers that say that the primary runs, or ran,
// without a history a replica could follow. One that is seeded already cannot
// go on after any of them, whatever the numbers of its transactions say.
var noHistory = map[dbreplica.Reason]bool{
	dbreplica.ReasonRestartNeeded:      true,
	dbreplica.ReasonSettingsRefused:    true,
	dbreplica.ReasonNotInnoDB:          true,
	dbreplica.ReasonOwnReplication:     true,
	dbreplica.ReasonWriterOff:          true,
	dbreplica.ReasonWriterTooOld:       true,
	dbreplica.ReasonNoBinaryLog:        true,
	dbreplica.ReasonSettingsOverridden: true,
	dbreplica.ReasonFilteredLog:        true,
}

// passing are the writer's answers that say nothing about the database: the
// next one may be another. Every other is a reason to have no replica.
var passing = map[dbreplica.Reason]bool{
	dbreplica.ReasonNoConnection: true,
	dbreplica.ReasonStopped:      true,
	dbreplica.ReasonEngine:       true,
	dbreplica.ReasonUnknown:      true,
}

// noLogin are the reasons that only a new start of the primary, or its owner,
// can take away.
var noLogin = map[dbreplica.Reason]bool{dbreplica.ReasonNoAccount: true, dbreplica.ReasonInitConnect: true}

// purged are MySQL's errors of a replica whose primary no longer has the log
// it needs next.
var purged = []int{1236, 13114}

// verdict is what the site, its project and the record say of a replica,
// before anybody asks a server.
type verdict struct {
	why     dbreplica.Reason // it is given up; "" when nothing speaks against it
	stopped bool             // its primary is not expected to run
	kept    bool             // it is not known enough to decide anything
	starved bool             // the kernel killed its server: it only receives
}

// judge finds the first reason that fits.
func (w *replicaWork) judge() (vd verdict, err error) {
	v := w.view
	vd.starved = w.rec.LimitMB > 0
	idle := !v.unread && wanted(v.cs) && !runs(v.cs.Observed)
	if !idle {
		w.db.idleSince = time.Time{}
	} else if w.db.idleSince.IsZero() {
		w.db.idleSince = time.Now()
	}
	switch {
	case v.off:
		vd.why = dbreplica.ReasonOff
		return vd, nil
	case v.unread:
		vd.kept = true
		return vd, nil
	case !wanted(v.cs):
		vd.why, vd.stopped = dbreplica.ReasonStopped, true
		return vd, nil
	case idle:
		vd.stopped = true
		if v.checkpoint(w.db.folder) == "" && time.Since(w.db.idleSince) >= replicaPatience {
			vd.why = dbreplica.ReasonStopped // its owner, or an error, stopped it, and no switchover
		}
		return vd, nil
	case v.spec == nil:
		vd.kept = true
		return vd, nil
	case w.sv == nil:
		vd.why = dbreplica.ReasonNoVolume
		return vd, nil
	}
	if vd.why = v.obstacle(*w.sv); vd.why != "" {
		return vd, nil
	}
	if vd.why, err = w.m.otherFileSystem(w.db.site, w.db.folder); vd.why != "" || err != nil {
		return vd, err
	}
	if vd.starved, err = w.outOfMemory(); vd.starved {
		vd.why = dbreplica.ReasonMemoryLimit
	}
	return vd, err
}

// follow is the round of a seeded replica.
func (w *replicaWork) follow(ctx context.Context) {
	vd, err := w.judge()
	if err != nil {
		if ctx.Err() == nil {
			w.warn("a database's replica stays as it is", err)
		}
		return
	}
	if vd.why != "" && !w.giveUp(ctx, vd.why) {
		return
	}
	if w.rec.State == dbreplica.Broken {
		w.mend(ctx, vd, "")
		return
	}
	w.replicate(ctx, vd)
}

// giveUp has the next step to the files done, and reports whether the replica
// is in use after it and the round may go on.
func (w *replicaWork) giveUp(ctx context.Context, why dbreplica.Reason) (goOn bool) {
	if w.m.cfg.Handover() && !w.checking {
		return true
	}
	w.m.copies.giveUp(ctx, w, why)
	if w.rec.Use != dbreplica.UseReplica {
		w.db.closeRelay()
		w.db.followNoMore()
		return false
	}
	return w.db.saved && ctx.Err() == nil
}

// followNoMore forgets what was known of a replica that is not in use any more.
func (db *replicaDB) followNoMore() {
	db.idleSince, db.refusedSince, db.endSeen = time.Time{}, time.Time{}, time.Time{}
	db.ranHere, db.ends, db.oneThread, db.marks, db.base = false, 0, false, nil, nil
	db.upToDate, db.lags, db.before, db.unsure = time.Time{}, false, nil, nil
	db.startedForIt, db.startedForItAt, db.toldAt = false, time.Time{}, time.Time{}
}

// say sets the state of a replica that is in use, as far as the verdict leaves
// it to what its servers say.
func (w *replicaWork) say(vd verdict, state dbreplica.State, reason dbreplica.Reason) error {
	switch {
	case vd.stopped:
		state, reason = dbreplica.Waiting, dbreplica.ReasonStopped
	case vd.starved:
		state, reason = dbreplica.Waiting, dbreplica.ReasonMemoryLimit
	case state == dbreplica.Replicating:
		reason = vd.why
	}
	return w.set(state, reason)
}

// breaks ends a replica that cannot go on: it gets nothing more, and is made
// anew. answer is what the writer said about its database, if that is why.
func (w *replicaWork) breaks(ctx context.Context, vd verdict, reason, answer dbreplica.Reason) {
	if w.db.relay != nil {
		w.db.relay.Allow("")
	}
	if w.save(func(r *dbreplica.Record) {
		r.State, r.Reason = dbreplica.Broken, reason
		r.Failed = r.Failed || reason == dbreplica.ReasonDiverged
	}) == nil {
		w.mend(ctx, vd, answer)
	}
}

// mend has a broken replica made anew, or gives it up when the writer has a
// reason against another one. It stays in use until either is done.
func (w *replicaWork) mend(ctx context.Context, vd verdict, answer dbreplica.Reason) {
	if vd.why != "" || vd.stopped || vd.kept || w.m.cfg.Handover() || w.sv == nil {
		return
	}
	if answer == "" {
		answer = w.m.askWriter(ctx, w.db.site, w.sv.Name)
	}
	switch {
	case ctx.Err() != nil, passing[answer]:
	case answer != "":
		w.giveUp(ctx, answer)
	default:
		w.beginSeeding(ctx)
	}
}

// replicate looks after a replica's container and threads, and has it checked
// against its primary.
func (w *replicaWork) replicate(ctx context.Context, vd verdict) {
	db := w.db
	wait := func(reason dbreplica.Reason) {
		if ctx.Err() == nil && w.say(vd, dbreplica.Waiting, reason) == nil && time.Since(w.rec.Since) < replicaHurry {
			w.m.roundSoon(db.site)
		}
	}
	container, err := w.container(ctx, &vd)
	switch no := obstacleIn(err); {
	case err == nil:
	case ctx.Err() != nil, errors.Is(err, errUnsaved):
		return
	case errors.Is(err, errKeepsEnding):
		w.breaks(ctx, vd, dbreplica.ReasonApplierError, "")
		return
	case errors.Is(err, errNoData):
		w.breaks(ctx, vd, dbreplica.ReasonNoCopy, "")
		return
	case no != "":
		if w.giveUp(ctx, no) {
			wait(no)
		}
		return
	default:
		w.warn("the container of a database's replica cannot be looked after", err)
		wait(dbreplica.ReasonEngine)
		return
	}

	sql := replicaSQL{eng: w.m.exec, container: container, password: dbreplica.Password(w.m.secret, db.site, db.folder)}
	has, err := w.askReplica(ctx, sql)
	if err != nil {
		w.noAnswerHere(ctx, vd, container, err, wait)
		return
	}
	db.startedForIt = false
	if answer, err := w.stillHangs(ctx, sql); err != nil {
		w.noAnswer(ctx, vd, answer, wait)
		return
	} else if db.hangs {
		// It goes on by itself. To end it would end the server, and each one
		// more that waits takes a connection from the project.
		db.refusedSince = time.Time{}
		wait(dbreplica.ReasonWritesHang)
		return
	}
	epoch := w.m.cfg.Epoch() // before the question: one that changes meanwhile is not the answer's
	from, answer, err := w.askPrimary(ctx, sql)
	if err != nil {
		w.noAnswer(ctx, vd, answer, wait)
		return
	}
	db.refusedSince = time.Time{}
	switch why := compareServers(w.rec, has, from); {
	case why == dbreplica.ReasonDiverged:
		w.breaks(ctx, vd, why, "")
		return
	case why != "":
		db.relay.Allow("")
		if vd.why != "" || w.giveUp(ctx, why) {
			wait(why)
		}
		return
	}
	// The writer before this one can still send until the relay lets go of it,
	// which is below: what it sent since the replica was asked shows only in the
	// next round.
	known := strings.EqualFold(w.rec.Source, from.server)
	if w.save(func(r *dbreplica.Record) {
		r.Source, r.Log, r.EventsOff = from.server, from.log, from.eventsOff
		if known && from.set.has(has.received) {
			// Otherwise it may be about to apply what only the writer before this one
			// had. Or the primary does not show yet what it has just sent.
			r.Epoch, r.Failed = epoch, false
		}
		if r.Mark == "" {
			r.Mark = dbreplica.NewMark()
		}
	}) != nil {
		return
	}
	db.relay.Allow(from.server)
	w.threads(ctx, vd, sql, has, from, wait)
}

// errHangs is a replica's server in which a statement waits, as one does that
// cannot write its log.
var errHangs = errors.New("its server does not answer; the disk of this node may be full")

// askReplica asks the replica's own server what it has.
func (w *replicaWork) askReplica(ctx context.Context, sql replicaSQL) (has replicaState, err error) {
	db := w.db
	if db.hangsHere {
		qctx, cancel := context.WithTimeout(ctx, hangingWait)
		rows, err := sql.query(qctx, false, hangingQuestion)
		cancel()
		if err != nil {
			return has, err
		}
		if db.hangsHere = !noneHangs(rows); db.hangsHere {
			return has, errHangs
		}
	}
	rows, err := sql.queryNamed(ctx, replicaQuestion)
	if err == nil {
		// It has today's password, so nobody needs one from before any more.
		if err := dbreplica.DropPasswords(w.m.cfg.DataDir, db.site, db.folder); err != nil {
			w.warn("the replaced passwords of a database's replica cannot be removed", err)
		}
		return readReplicaState(rows)
	}
	if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		db.hangsHere, err = true, errHangs
	}
	return has, err
}

// noneHangs reads the answer to hangingQuestion.
func noneHangs(rows [][]string) bool {
	return len(rows) == 1 && len(rows[0]) == 1 && rows[0][0] == "0"
}

// stillHangs asks the primary whether a statement still waits there, if one
// may, and leaves the answer in db.hangs. Nothing else goes to a primary before
// it said no. With an error, answer is what is known about why.
func (w *replicaWork) stillHangs(ctx context.Context, sql replicaSQL) (answer dbreplica.Reason, err error) {
	if !w.db.hangs {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(ctx, hangingWait)
	defer cancel()
	rows, answer, err := w.onPrimary(ctx, sql, hangingQuestion)
	if err == nil {
		w.db.hangs = !noneHangs(rows)
	}
	return answer, err
}

// askPrimary asks the primary what it has. With an error, answer is what is
// known about why.
func (w *replicaWork) askPrimary(ctx context.Context, sql replicaSQL) (p primaryState, answer dbreplica.Reason, err error) {
	rows, answer, err := w.onPrimary(ctx, sql, primaryQuestion)
	if err == nil {
		p, err = readPrimaryState(rows)
		answer = dbreplica.ReasonNoConnection
	}
	return p, answer, err
}

// onPrimary runs a statement on the primary. With an error, answer is what is
// known about why, and db.hangs says whether the statement may still wait
// there.
func (w *replicaWork) onPrimary(ctx context.Context, sql replicaSQL, statement string) (rows [][]string, answer dbreplica.Reason, err error) {
	rows, err = sql.query(ctx, true, statement)
	if err == nil {
		return rows, "", nil
	}
	if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
		w.db.hangs = true // also when it was not waited for
	}
	// The way there comes first: a client whose connection was closed on it
	// knows only that, and it may call it a server without TLS.
	if reason, failed := w.db.relay.LastError(); failed {
		return nil, reason, err
	}
	var e sqlError
	if errors.As(err, &e) {
		if reason := reasonOf(clientError(e.Code)); noLogin[reason] {
			return nil, reason, err
		}
	}
	return nil, dbreplica.ReasonNoConnection, err
}

// noAnswerHere deals with a replica that could not be asked itself.
func (w *replicaWork) noAnswerHere(ctx context.Context, vd verdict, container string, err error, wait func(dbreplica.Reason)) {
	reason := dbreplica.ReasonNoConnection // right after its start it does not answer yet
	var e sqlError
	switch {
	case errors.Is(err, errHangs):
		w.warn("a database's replica has to wait", err)
		reason = dbreplica.ReasonEngine
	case !errors.As(err, &e):
		reason = dbreplica.ReasonEngine // the client could not be run, or not understood
	}
	if reasonOf(clientError(e.Code)) != dbreplica.ReasonNoAccount {
		wait(reason)
		return
	}

	// Its init file sets the account at each start, with the password of
	// today. The one it knows is from its last start, or somebody dropped the
	// account on the primary, whose next start does not bring it back here.
	db := w.db
	w.warn("a database's replica does not let Sitebin in and is started again", err)
	wait(dbreplica.ReasonNoAccount)
	if ctx.Err() != nil || !db.saved || time.Since(db.startedForItAt) < replicaPatience {
		return
	}
	// A start throws away what was received and not applied yet, to get it
	// again. A primary that cannot be reached may be gone for good, and nobody
	// can ask this server what it lacks.
	if why := w.m.askWriter(ctx, db.site, w.rec.Service); passing[why] && !vd.stopped {
		return
	}
	db.startedForItAt = time.Now()
	if db.startedForIt && vd.why == "" && !vd.stopped && !vd.kept && !w.m.cfg.Handover() {
		w.breaks(ctx, vd, dbreplica.ReasonNoAccount, "") // that did not help
		return
	}
	err = w.startAgain(ctx, &vd, container)
	db.startedForIt = err == nil
	if err != nil && ctx.Err() == nil {
		w.warn("the container of a database's replica cannot be started again", err)
	}
	w.m.roundSoon(db.site)
}

// startAgain ends the replica's server in order and starts it. This end is none
// that counts.
func (w *replicaWork) startAgain(ctx context.Context, vd *verdict, container string) error {
	ectx, cancel := context.WithTimeout(ctx, replicaEngineWait)
	defer cancel()
	in, err := w.m.eng.ContainerInspect(ectx, container)
	if err != nil {
		return err
	}
	// Not only with the body, which a project that stands still may not have.
	if err := w.m.writeAccount(w.db.site, w.db.folder); err != nil {
		return err
	}
	w.db.endSeen = in.State.StartedAt
	if err := w.m.eng.ContainerStop(ectx, in.ID, replicaGrace); err != nil {
		return err
	}
	_, err = w.container(ctx, vd)
	return err
}

// noAnswer deals with a primary that could not be asked.
func (w *replicaWork) noAnswer(ctx context.Context, vd verdict, answer dbreplica.Reason, wait func(dbreplica.Reason)) {
	if !noLogin[answer] {
		w.db.refusedSince = time.Time{}
	} else if w.db.refusedSince.IsZero() {
		w.db.refusedSince = time.Now()
	}
	switch {
	case ctx.Err() != nil:
	case vd.stopped, vd.kept, passing[answer]:
		wait(answer)
	case noHistory[answer]:
		w.breaks(ctx, vd, dbreplica.ReasonDiverged, answer)
	case noLogin[answer] && time.Since(w.db.refusedSince) < replicaPatience:
		wait(answer)
	case vd.why != "" || w.giveUp(ctx, answer):
		wait(answer)
	}
}

// threads starts, stops and changes the replica's threads. The check has
// passed.
func (w *replicaWork) threads(ctx context.Context, vd verdict, sql replicaSQL, has replicaState, from primaryState, wait func(dbreplica.Reason)) {
	db := w.db
	do := func(what, statement string) bool {
		_, err := sql.query(ctx, false, statement)
		if err != nil && ctx.Err() == nil {
			db.hangsHere = db.hangsHere || errors.Is(err, context.DeadlineExceeded) // it waits there still
			w.warn(what, err)
		}
		return err == nil
	}
	// mayReceive says whether a thread that receives, and ended with an error, may
	// be started again by now.
	mayReceive := func() bool {
		if has.receiving != threadStill || has.receiveErr == 0 {
			return true
		}
		w.warnCode("the receiving thread of a database's replica ended and is started again", sqlError{has.receiveErr})
		if time.Since(db.receiveAt) < receiveEvery {
			return false
		}
		db.receiveAt = time.Now()
		return true
	}
	if !has.channel {
		if !do("a database's replica cannot be told where its primary is", sourceSQL(sql.password)) {
			wait(dbreplica.ReasonNoConnection)
			return
		}
	}
	refused := has.receiving != threadRuns && reasonOf(clientError(has.receiveErr)) == dbreplica.ReasonNoAccount
	switch {
	case refused && time.Since(db.toldAt) >= replicaPatience:
		// The check signed in with today's password. The channel has the one
		// it was told, and tries it for ever.
		db.toldAt = time.Now()
		do("a database's replica cannot be told its password", passwordSQL(sql.password))
		wait(dbreplica.ReasonNoAccount)
		return
	case has.receiving == threadStill && slices.Contains(purged, has.receiveErr):
		w.breaks(ctx, vd, dbreplica.ReasonLogPurged, "")
		return
	case vd.starved:
		// The transaction that took the memory would take it again.
		if has.applying == threadRuns {
			do("the applying thread of a database's replica cannot be stopped", "STOP REPLICA SQL_THREAD")
		}
		if has.receiving == threadStill && mayReceive() {
			do("a database's replica cannot be started", "START REPLICA IO_THREAD")
		}
		wait(dbreplica.ReasonMemoryLimit)
		return
	case has.applying == threadStill && has.applyErr != 0 && db.oneThread:
		w.breaks(ctx, vd, dbreplica.ReasonApplierError, "")
		return
	case has.applying == threadStill && has.applyErr != 0:
		slog.Info("containers: a database's replica could not apply a change and tries again with one thread",
			"site", db.site, "service", w.rec.Service, "code", has.applyErr)
		db.oneThread = do("a database's replica cannot be started", restartSQL(1))
		wait(dbreplica.ReasonApplierError)
		return
	case has.receiving == threadStill || has.applying == threadStill:
		if mayReceive() {
			do("a database's replica cannot be started", startSQL(w.db.workers()))
		}
		wait(dbreplica.ReasonNoConnection)
		return
	case has.receiving == threadConnecting:
		reason, _ := db.relay.LastError()
		if refused {
			reason = dbreplica.ReasonNoAccount
		}
		wait(cmp.Or(reason, dbreplica.ReasonNoConnection))
		return
	}
	db.oneThread = db.oneThread || has.workers == 1 // from before this process

	caughtUp := w.marks(ctx, sql, has, from)
	db.lags = !caughtUp
	if db.hangs {
		wait(dbreplica.ReasonWritesHang)
		return
	}
	if w.say(vd, dbreplica.Replicating, "") != nil {
		return
	}
	if !caughtUp {
		w.m.roundSoon(db.site)
		return
	}
	db.ends = 0
	if w.m.cfg.Handover() || vd.kept {
		return
	}
	if db.oneThread && do("a database's replica cannot be started", restartSQL(replicaWorkers)) {
		db.oneThread = false
		w.m.roundSoon(db.site)
	}
	if !w.rec.Exclude && vd.why == "" && !vd.stopped {
		w.m.copies.leaveOut(ctx, w)
	}
}

// replicaWorkers is the number of threads that apply, as dbreplica.ReplicaFlags
// has it.
const replicaWorkers = 4

func (db *replicaDB) workers() int {
	if db.oneThread {
		return 1
	}
	return replicaWorkers
}

// startSQL starts both threads. The number of those that apply does not outlive
// the server's own start, so it is always set before.
func startSQL(workers int) string {
	return fmt.Sprintf("SET GLOBAL replica_parallel_workers=%d; START REPLICA", workers)
}

func restartSQL(workers int) string { return "STOP REPLICA; " + startSQL(workers) }

// marks commits a mark on the primary when something changed there since the
// last one, and reports whether the replica has everything up to the last. How
// far behind it is, is the age of the oldest mark it does not have.
func (w *replicaWork) marks(ctx context.Context, sql replicaSQL, has replicaState, from primaryState) (caughtUp bool) {
	db, now := w.db, time.Now()
	changes := from.set.changes()
	first := db.base == nil
	if first && len(db.marks) == 0 && w.rec.MarkNo > 0 && from.set.holds(w.rec.Mark, w.rec.MarkNo) {
		at := w.rec.LastSeen // it is from before this process
		if at.IsZero() {
			at = now
		}
		db.marks = []sentMark{{w.rec.MarkNo, at}}
	}
	if u := db.unsure; u != nil {
		// Nothing waits there any more, so by now it is committed or lost.
		db.unsure = nil
		if from.set.holds(w.rec.Mark, u.no) {
			db.marks, db.base, first = append(db.marks, *u), db.unsureOf, false
			if w.save(func(r *dbreplica.Record) { r.MarkNo = max(r.MarkNo, u.no) }) != nil {
				return false
			}
		}
	}
	for len(db.marks) > 0 && has.set.holds(w.rec.Mark, db.marks[0].no) {
		if db.marks[0].at.After(db.upToDate) {
			db.upToDate = db.marks[0].at
		}
		db.marks = db.marks[1:]
	}
	all := has.set.has(changes)
	if db.before != nil && has.set.has(db.before) && db.beforeAt.After(db.upToDate) {
		db.upToDate = db.beforeAt
	}
	if all {
		db.upToDate = now // it was asked before its primary, so it had all that was there
		db.before = nil
	} else if db.before == nil || has.set.has(db.before) {
		db.before, db.beforeAt = changes, now
	}
	if first {
		db.base = gtidSet{}
		if all {
			db.base = changes
		}
	}
	if !db.base.has(changes) && now.Sub(db.marked) >= markEvery && !w.m.cfg.Handover() {
		db.marked = now
		no := max(w.rec.MarkNo, has.set.highest(w.rec.Mark), from.set.highest(w.rec.Mark)) + 1
		if _, _, err := w.onPrimary(ctx, sql, dbreplica.MarkSQL(w.rec.Mark, no)); err != nil {
			if db.hangs {
				db.unsure, db.unsureOf = &sentMark{no, now}, changes
			}
			// The project may be stopping, or its server lets nobody write.
			var e sqlError
			if errors.As(err, &e) && !unreachable(reasonOf(clientError(e.Code))) {
				w.warnCode("a database takes no mark, so how far behind its replica is, is only known roughly", e)
			}
		} else {
			db.base = changes
			if len(db.marks) >= maxMarks {
				db.marks = db.marks[:maxMarks-1] // the oldest are what tells how far behind it is
			}
			db.marks = append(db.marks, sentMark{no, now})
			if w.save(func(r *dbreplica.Record) { r.MarkNo = no }) != nil {
				return false
			}
		}
	}
	// Between two marks it counts as up to date: it had the last one.
	return len(db.marks) == 0 && (all || now.Sub(db.upToDate) < 2*markEvery)
}

// ---- its container ----

var (
	// errNoData: the folder the record names is not there.
	errNoData = errors.New("the replica's data is gone")
	// errKeepsEnding: its server ended replicaEnds times.
	errKeepsEnding = errors.New("the replica's server keeps ending")
	// errUnsaved: the record could not be saved; the next round goes on.
	errUnsaved = errors.New("the record could not be saved")
)

// container sees to it that the replica's container is there as it should be
// today, that Sitebin listens for it, and that it runs. It answers its name.
//
// Only one server may ever run on a data folder. So another container of this
// database is gone, by the Engine's word, before one is made.
func (w *replicaWork) container(ctx context.Context, vd *verdict) (name string, err error) {
	m, db := w.m, w.db
	long := ctx // for the pull
	ctx, cancel := context.WithTimeout(ctx, replicaEngineWait)
	defer cancel()
	m.mu.Lock()
	self := m.self
	m.mu.Unlock()
	if self == "" {
		return "", errors.New("the Docker Engine did not say yet which container Sitebin runs in")
	}
	if here, err := m.folderHere(path.Join(dbreplica.Dir, db.site, db.folder), w.rec.Data); err != nil {
		return "", err
	} else if !here {
		return "", errNoData
	}
	// Without a primary a new container's threads could not be started. So
	// while the project does not run what is there goes on, as it does when it
	// is not known what it should be.
	calm := vd.stopped || m.cfg.Handover()
	var body *CreateBody
	if lim, known := w.limits(); known && !vd.kept && (!calm || w.rec.Service == w.sv.Name && w.view.obstacle(*w.sv) == "") {
		if w.rec.Service != w.sv.Name && w.save(func(r *dbreplica.Record) { r.Service = w.sv.Name }) != nil {
			return "", errUnsaved
		}
		b, err := m.replicaBody(db.site, *w.sv, w.rec, lim)
		if err != nil {
			return "", err
		}
		body = &b
	}
	name = replicaName(db.site, w.rec.Service, m.cfg.Node)
	there, err := m.containersOf(ctx, db.site, db.folder)
	if err != nil {
		return "", err
	}
	id := ""
	for _, c := range there {
		if slices.Contains(c.Names, "/"+name) && (calm || body == nil || c.Labels[labelReplicaConfig] == body.Labels[labelReplicaConfig]) {
			id = c.ID
		}
	}
	if id == "" && body == nil {
		return "", errors.New("the replica's container is gone, and what it was made from is not known")
	}
	if body != nil && (id == "" || !calm) {
		if id == "" {
			if err := m.pullImage(long, w.sv.Image); err != nil {
				return "", err // while the old one goes on
			}
		}
		for _, c := range there {
			if c.ID == id {
				continue
			}
			db.closeRelay()
			if err := m.removeReplica(ctx, c); err != nil {
				return "", err
			}
		}
		if id == "" {
			if id, err = m.makeReplica(ctx, db.site, db.folder, name, *body); err != nil {
				return "", err
			}
		}
	}
	in, err := m.eng.ContainerInspect(ctx, id)
	if err != nil {
		return "", err
	}
	if !in.State.Running {
		if err := w.ended(in, vd); err != nil {
			return "", err
		}
	}
	if err := w.listen(ctx, self, name); err != nil {
		return "", err
	}
	if !in.State.Running {
		if err := m.eng.ContainerStart(ctx, id); err != nil {
			return "", err
		}
	}
	db.ranHere = true
	return name, nil
}

// ended counts the end of a replica's server, once for each run, before it is
// started again. One that the kernel killed at its memory limit is recorded
// first: after a start the Engine does not know it any more.
func (w *replicaWork) ended(in Inspect, vd *verdict) error {
	db := w.db
	if in.State.StartedAt.IsZero() || in.State.StartedAt.Equal(db.endSeen) {
		return nil // it never ran, or its next start failed
	}
	if in.State.OOMKilled {
		if w.save(func(r *dbreplica.Record) {
			r.LimitMB = max(int(in.HostConfig.Memory>>20), 1)
			if r.State != dbreplica.Broken && !vd.stopped {
				r.State, r.Reason = dbreplica.Waiting, dbreplica.ReasonMemoryLimit
			}
		}) != nil {
			return errUnsaved
		}
		vd.starved = true
	} else if db.ranHere {
		// One that ended while no Sitebin looked may have stopped with its host.
		if db.ends++; db.ends >= replicaEnds {
			db.ends = 0
			db.endSeen = in.State.StartedAt
			return errKeepsEnding
		}
	}
	db.endSeen = in.State.StartedAt
	return nil
}

// listen has Sitebin on the replica's network and its relay on the address
// Sitebin has there.
func (w *replicaWork) listen(ctx context.Context, self, name string) error {
	m, db := w.m, w.db
	at, err := m.attached(ctx, self, name)
	if err != nil {
		return err
	}
	if at.IPAddress == "" || !slices.Contains(at.Aliases, relayHost) {
		if err := m.eng.NetworkConnectAs(ctx, name, self, relayHost); err != nil {
			return err
		}
		if at, err = m.attached(ctx, self, name); err != nil {
			return err
		}
	}
	if at.IPAddress == "" {
		return errors.New("Sitebin has no address in the replica's network")
	}
	if r := db.relay; r != nil && r.name == name && r.ip == at.IPAddress && r.service == w.rec.Service {
		return nil
	}
	db.closeRelay()
	rctx, stop := context.WithCancel(m.life)
	r, err := m.listen(rctx, at.IPAddress, m.replicaAddress(name), m.relayTo(db.site, w.rec.Service))
	if err != nil {
		stop()
		return err
	}
	db.relay = &replicaRelay{relay: r, name: name, service: w.rec.Service, ip: at.IPAddress, stop: stop}
	return nil
}

func (m *ReplicaManager) attached(ctx context.Context, self, network string) (Endpoint, error) {
	in, err := m.eng.ContainerInspect(ctx, self)
	if err != nil {
		return Endpoint{}, err
	}
	return in.NetworkSettings.Networks[network], nil
}

// ours reports whether an object is of this node's replicas of the site, and
// of one database with a folder.
func (m *ReplicaManager) ours(labels map[string]string, site, folder string) bool {
	return labels[labelReplica] == "true" && labels[labelNode] == m.cfg.Node && labels[labelSite] == site &&
		(folder == "" || labels[labelFolder] == folder)
}

// containersOf are this node's containers of the site's replicas, or of one
// database's with a folder: also the one that makes an empty data folder.
func (m *ReplicaManager) containersOf(ctx context.Context, site, folder string) ([]ContainerSummary, error) {
	all, err := m.eng.ContainerList(ctx, labelReplica+"=true", labelSite+"="+site)
	return slices.DeleteFunc(all, func(c ContainerSummary) bool { return !m.ours(c.Labels, site, folder) }), err
}

// removeContainersOf removes the containers and the networks of the site's
// replicas, or of one database's with a folder. Without an error none is left.
func (m *ReplicaManager) removeContainersOf(ctx context.Context, site, folder string) error {
	cs, err := m.containersOf(ctx, site, folder)
	if err != nil {
		return err
	}
	var errs []error
	for _, c := range cs {
		errs = append(errs, m.removeReplica(ctx, c))
	}
	nets, err := m.eng.NetworkList(ctx, labelReplica+"=true", labelSite+"="+site)
	errs = append(errs, err)
	for _, n := range nets {
		if m.ours(n.Labels, site, folder) {
			errs = append(errs, m.removeReplicaNetwork(ctx, n.Name))
		}
	}
	return errors.Join(errs...)
}

// removeReplica stops a replica's container in order and removes it and its
// network. Without an error the container is gone.
func (m *ReplicaManager) removeReplica(ctx context.Context, c ContainerSummary) error {
	if err := m.eng.ContainerStop(ctx, c.ID, replicaGrace); err != nil {
		return err
	}
	if err := m.eng.ContainerRemove(ctx, c.ID); err != nil {
		return err
	}
	for _, n := range c.Names {
		if n = strings.TrimPrefix(n, "/"); strings.HasPrefix(n, ownPrefix) {
			nets, err := m.eng.NetworkList(ctx, labelReplica+"=true")
			if err != nil {
				return err
			}
			if slices.ContainsFunc(nets, func(s NetworkSummary) bool { return s.Name == n && s.Labels[labelNode] == m.cfg.Node }) {
				if err := m.removeReplicaNetwork(ctx, n); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (m *ReplicaManager) removeReplicaNetwork(ctx context.Context, name string) error {
	m.mu.Lock()
	self := m.self
	m.mu.Unlock()
	if self != "" {
		if err := m.eng.NetworkDisconnect(ctx, name, self); err != nil {
			return err
		}
	}
	return m.eng.NetworkRemove(ctx, name)
}

// makeReplica creates a replica's container and its network, both called name,
// and does not start it.
func (m *ReplicaManager) makeReplica(ctx context.Context, site, folder, name string, body CreateBody) (id string, err error) {
	nets, err := m.eng.NetworkList(ctx, labelReplica+"=true", labelSite+"="+site)
	if err != nil {
		return "", err
	}
	if !slices.ContainsFunc(nets, func(n NetworkSummary) bool { return n.Name == name && m.ours(n.Labels, site, folder) }) {
		// The Engine lets two networks have one name.
		if there, err := m.eng.NetworkExists(ctx, name); err != nil || there {
			return "", cmp.Or(err, fmt.Errorf("the network %s is not this node's", name))
		}
		labels := map[string]string{labelReplica: "true", labelNode: m.cfg.Node, labelSite: site,
			labelService: body.Labels[labelService], labelFolder: folder}
		if err := m.eng.NetworkCreate(ctx, name, true, labels, nil); err != nil {
			return "", err
		}
	}
	return m.eng.ContainerCreate(ctx, name, body)
}

func (m *ReplicaManager) pullImage(ctx context.Context, img Image) error {
	ctx, cancel := context.WithTimeout(ctx, replicaPullWait)
	defer cancel()
	ok, err := m.eng.ImageExists(ctx, img.Ref())
	if err != nil || ok {
		return err
	}
	slog.Info("containers: pulling for a database's replica", "image", img.Display)
	return m.eng.Pull(ctx, img.Repo, img.Digest)
}
