//go:build ee

package containers

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/internal/ext"
)

// replicaCopies makes a replica's data and takes it out of use. The rounds
// decide when; this decides how, and writes the record's Data, Use, Exclude,
// Mark, Seeds, Again, SeedsOf, Old and OldSince.
//
// Whoever is called has the database's lock, and w.rec is the record on disk,
// which this process has saved without an error. It changes the record with
// w.save and asks for the files with w.recheck: both refuse during a
// switchover, unless it is the switchover that calls. After an error of w.save
// it does nothing more to this database and returns; the next round saves the
// record again before anything else.
//
// The container of the data in use goes by one name, whatever data it has. So
// the old one is gone, by the Engine's word, before the record names other data.
//
// A primary whose disk is full keeps every statement that writes waiting, and
// each takes a connection from the project. So whatever goes there goes through
// w.onPrimary, and only after w.stillHangs said that none waits.
type replicaCopies interface {
	// ready reports whether seed may be called now. It is asked in each round
	// that finds a copy to be needed, and when it is too early to try again, or
	// no use, it says so in the record or gives up a replica that is in use.
	ready(ctx context.Context, w *replicaWork) bool
	// seed makes a new copy, for a database that has none or whose replica is
	// broken. It has a goroutine of its own and is the only one on the node; ctx
	// ends when nobody would keep the copy, and when a switchover begins, which
	// waits for seed to return. While it works it calls w.stillSeeding every few
	// seconds.
	seed(ctx context.Context, w *replicaWork)
	// giveUp goes one step of the way back to the files, for the reason why.
	// It is called in each round while the reason holds, and by the check of a
	// handover. The replica goes on until the record says otherwise.
	giveUp(ctx context.Context, w *replicaWork, why dbreplica.Reason)
	// leaveOut takes the files out of the copy again, for a replica that is in
	// use and in order while its files are still copied.
	leaveOut(ctx context.Context, w *replicaWork)
	// tidy puts away what the record calls out of use (Old). It is called at
	// the end of each round that saved everything, and before anything else of a
	// database that has no replica in use, but not during a switchover.
	tidy(ctx context.Context, w *replicaWork)
	// sweep removes what no record names. It is called once in each full round,
	// beside the rounds of the sites, and holds no lock: before it removes
	// anything of a database it takes the database's with m.lockDatabase, whose
	// ctx should end soon, because a seeding has it for hours. What it has of a
	// site is only for it to judge when m.cfg.Known says so. Two never run at a time,
	// and none begins during a switchover.
	sweep(ctx context.Context)
}

// copiesOf is the replicaCopies of a manager.
type copiesOf struct{ m *ReplicaManager }

const (
	// seedSuffix is behind the name of a new replica's container and network
	// while the ones of the replica in use have the name. The next round makes
	// them again under that.
	seedSuffix = "_seed"
	seedLook   = 2 * time.Second // between two looks at what a seeding waits for

	initWait  = 30 * time.Minute // for an empty database
	startWait = time.Hour        // for a new server to answer: it may have a long log to go through
	cloneWait = 24 * time.Hour
	endWait   = 10 * time.Minute // for a server that ends by itself
	markWait  = 30 * time.Minute // for the first mark, while nothing else arrives either

	// seedSpare is what has to be free besides room for the data twice.
	seedSpare = 2 << 30
	// sizeLasts is how long the size of a primary's data keeps a copy from being
	// tried that would have no room.
	sizeLasts = time.Hour

	// replicaSettled is how long a replica has to last before its loss counts for
	// nothing. A nightly import that breaks it would have it made every night.
	replicaSettled = 24 * time.Hour
	// maxSeeds is how many failures in a row give a database up.
	maxSeeds = 3
	// seedAgain is how long one that was given up waits for the next try. When the
	// clone itself was finished, the wait doubles with each, up to seedAgainMost.
	// lossAgain is the wait when it was finished replicas that were lost.
	seedAgain     = time.Hour
	seedAgainMost = 24 * time.Hour
	lossAgain     = 7 * 24 * time.Hour
)

// primaryFacts are what of a primary decides whether it can be copied here: its
// version, its tables that are not InnoDB, and how much there is.
const primaryFacts = "SELECT @@version, (SELECT COUNT(*) FROM information_schema.tables WHERE table_type='BASE TABLE' AND engine<>'InnoDB' " +
	"AND table_schema NOT IN ('mysql','sys','information_schema','performance_schema')), " +
	"(SELECT COALESCE(SUM(file_size),0) FROM information_schema.innodb_tablespaces)"

// ---- when ----

// seedHold is why no copy of a database is made for now. The record has the wait
// after a clone, and after the loss of a replica (Again); any other is forgotten
// when Sitebin is started again.
type seedHold struct {
	until time.Time
	why   dbreplica.Reason
	// final says that waiting does not help by itself, so a replica that is in use
	// and broken is given up.
	final bool
}

// noSeed is a seeding that ended without a copy.
type noSeed struct {
	why   dbreplica.Reason
	wait  time.Duration // until the next try; 0 for a failure, which counts
	final bool          // as in seedHold
	limit int           // the kernel killed a server at this memory limit, in MB
	err   error
}

func (e *noSeed) Error() string { return e.err.Error() }
func (e *noSeed) Unwrap() error { return e.err }

// later is an end that says nothing about the database, never one that no wait
// changes, and failed one that counts.
func later(why dbreplica.Reason, wait time.Duration, err error) error {
	return &noSeed{why: why, wait: wait, err: err}
}
func never(why dbreplica.Reason, wait time.Duration, err error) error {
	return &noSeed{why: why, wait: wait, final: true, err: err}
}
func failed(why dbreplica.Reason, err error) error { return &noSeed{why: why, err: err} }

func (c copiesOf) ready(ctx context.Context, w *replicaWork) bool {
	db, used := w.db, w.rec.Use == dbreplica.UseReplica
	sum := sha256.Sum256(w.view.cs.Compose)
	if of := hex.EncodeToString(sum[:]) + " " + strconv.FormatUint(w.m.cfg.Epoch(), 10); of != db.of {
		db.hold, db.later, db.of = seedHold{}, 0, of
	}
	if r := w.rec; r.SeedsOf != db.of && (r.Seeds > 0 || !r.Again.IsZero()) &&
		w.save(func(r *dbreplica.Record) { r.Seeds, r.Again, r.SeedsOf = 0, time.Time{}, "" }) != nil {
		return false
	}
	held := db.hold
	switch r := w.rec; {
	case used && !r.Seeded.IsZero() && time.Since(r.Seeded) < replicaSettled:
		held = holdAfter(r.Seeds+1, "", lossAgain)
		if w.save(func(r *dbreplica.Record) {
			r.Seeds, r.Again, r.SeedsOf, r.Seeded = r.Seeds+1, noted(held.until), db.of, time.Time{}
		}) != nil {
			return false
		}
	case used && !r.Seeded.IsZero(): // it lasted, so what was before it counts no more
		if w.save(func(r *dbreplica.Record) {
			r.Seeds, r.Again, r.SeedsOf, r.Seeded = 0, time.Time{}, "", time.Time{}
		}) != nil {
			return false
		}
	case r.Seeds > 0 && r.Again.IsZero(): // the last clone was cut
		held = holdAfter(r.Seeds, "", seedAgain)
		if w.save(func(r *dbreplica.Record) { r.Again = noted(held.until) }) != nil {
			return false
		}
	case held.until.IsZero() && r.Again.After(time.Now().Add(lossAgain)):
		// No wait is that long: the clock was wrong when it was written.
		held = holdAfter(r.Seeds, "", lossAgain)
		held.until = time.Now().Add(lossAgain)
		if w.save(func(r *dbreplica.Record) { r.Again = noted(held.until) }) != nil {
			return false
		}
	case held.until.IsZero() && time.Now().Before(r.Again): // as before the start of this process
		held = holdAfter(r.Seeds, "", 0)
		held.until = r.Again
	}
	db.hold = held
	if o := db.out; w.rec.Old != "" && (o == nil || !o.stopped || used && !o.decided) {
		return false // one is put away at a time
	}
	if !time.Now().Before(db.hold.until) {
		// The record has room for one more, so one that waits for its hour is put
		// aside.
		return !used || w.rec.Old == "" || c.putAway(ctx, w, true)
	}
	switch why := db.hold.why; {
	case used && db.hold.final:
		w.giveUp(ctx, why)
	case used && (why == dbreplica.ReasonNoRoom || why == dbreplica.ReasonNoMemory):
		w.set(dbreplica.Broken, why) // it stays what it is
	case used:
	case db.hold.final:
		w.set(dbreplica.None, why)
	default:
		w.set(dbreplica.Seeding, why)
	}
	return false
}

// noted is a time as the record has it.
func noted(t time.Time) time.Time { return t.UTC().Truncate(time.Second) }

// holdAfter is the wait after n failures in a row.
func holdAfter(n int, why dbreplica.Reason, again time.Duration) seedHold {
	switch {
	case n >= maxSeeds:
		return seedHold{time.Now().Add(again), dbreplica.ReasonGaveUp, true}
	case n == maxSeeds-1:
		return seedHold{time.Now().Add(10 * time.Minute), why, false}
	}
	return seedHold{time.Now().Add(time.Minute), why, false}
}

// ended takes down why a seeding made no copy. Once it began to clone, that
// counts, whatever ended it, and the record has the count already.
func (c copiesOf) ended(s *seeding, err error) {
	w := s.replicaWork
	db, used := w.db, w.rec.Use == dbreplica.UseReplica
	end := &noSeed{err: err}
	errors.As(err, &end)
	w.warn("a database's replica could not be made", err)
	state := func(r *dbreplica.Record) {
		if used {
			return // the next round says what becomes of the one in use
		}
		if r.State, r.Reason = dbreplica.Seeding, db.hold.why; db.hold.final {
			r.State = dbreplica.None
		}
	}
	if end.limit > 0 || end.wait > 0 && !s.counted {
		wait := end.wait
		if db.later++; db.later > 3 {
			wait = max(wait, 10*time.Minute)
		}
		if db.hold = (seedHold{time.Now().Add(wait), end.why, end.final}); end.limit > 0 {
			defer func() { db.hold = seedHold{} }() // until the limit is raised, as the record says
		}
		w.save(func(r *dbreplica.Record) {
			if state(r); end.limit > 0 {
				r.LimitMB = end.limit
			}
			if s.counted {
				r.Again = noted(time.Now()) // the limit is all that it waits for
			}
		})
		return
	}
	db.later = 0
	n, again := w.rec.Seeds, seedAgain
	if !s.counted {
		n++
	}
	if s.cloned && n > maxSeeds {
		again = min(seedAgain<<min(n-maxSeeds, 10), seedAgainMost)
	}
	hold := holdAfter(n, end.why, again)
	if until := time.Now().Add(end.wait); until.After(hold.until) {
		hold.until = until
	}
	if end.final {
		hold.why, hold.final = end.why, true
	}
	db.hold = hold
	if n == maxSeeds {
		slog.Warn("containers: a database's replica could not be made several times; its files are copied instead, and it is tried again from time to time",
			"site", db.site, "service", w.rec.Service, "times", n)
	}
	w.save(func(r *dbreplica.Record) {
		state(r)
		r.Seeds, r.Again, r.SeedsOf = n, noted(hold.until), db.of
	})
}

// retryNote is the operator's wish to have a site's replicas tried again.
type retryNote struct {
	asked bool
	open  atomic.Bool // a database did not act on it yet
}

func (m *ReplicaManager) retryAsked(site string) *retryNote {
	n := &retryNote{}
	asked, err := dbreplica.RetryAsked(m.cfg.DataDir, site)
	if err != nil || m.cfg.Handover() {
		return n
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !asked {
		delete(m.retries, site)
	}
	n.asked = asked && !m.retries[site]
	return n
}

// retried removes the note.
func (m *ReplicaManager) retried(site string) {
	if err := dbreplica.ClearRetry(m.cfg.DataDir, site); err != nil {
		m.warn(site, "the note to try a site's database replicas again cannot be removed", err, "site", site)
		m.mu.Lock()
		m.retries[site] = true // or there would be no wait any more
		m.mu.Unlock()
	}
}

// startAnew forgets what kept a copy from being made.
func (w *replicaWork) startAnew() error {
	err := w.save(func(r *dbreplica.Record) {
		r.Seeds, r.Again, r.SeedsOf, r.LimitMB = 0, time.Time{}, "", 0
	})
	if err == nil {
		w.db.hold, w.db.later, w.db.sizeAt, w.db.retry = seedHold{}, 0, time.Time{}, false
	}
	return err
}

// ---- making a copy ----

// seeding is the making of one copy.
type seeding struct {
	*replicaWork
	lim  ext.ContainerLimits
	data string // the new folder
	self string
	name string // of the new container and its network
	id   string
	sql  replicaSQL
	has  replicaState // what the new server had when it was last asked
	mark string
	no   uint64    // the last mark that was sent,
	sent time.Time // and when
	// silent is since when the Engine does not answer.
	silent time.Time
	from   primaryState // the primary at the last check,
	epoch  uint64       // and the epoch before it
	// counted says that the record counts this one, as it does from the moment
	// before the clone, before that there were as many as before says, and cloned
	// that the clone was finished.
	counted, cloned bool
	before          int
}

// errStop ends a seeding that nothing went wrong with: a record that could not be
// saved, or a switchover.
var errStop = errors.New("the seeding ends here")

func (c copiesOf) seed(ctx context.Context, w *replicaWork) {
	db := w.db
	db.hangsHere = false // that was another server
	s := &seeding{replicaWork: w, mark: dbreplica.NewMark()}
	err := s.run(ctx)
	if s.data != "" && w.rec.Data == s.data {
		// It is in use, also when nobody knows whether the record lasts: then both
		// copies stay until it was saved again.
		db.hold, db.later = seedHold{}, 0
		if err == nil && !w.rec.Exclude {
			c.leaveOut(ctx, w)
		}
		return
	}
	db.closeRelay()
	db.left = true
	if err == nil || ctx.Err() != nil || !db.saved || errors.Is(err, errStop) || w.m.cfg.Handover() {
		return // tidy, or the next seeding, removes what is left
	}
	if cerr := c.clear(ctx, w); cerr == nil {
		db.left = false
	} else if ctx.Err() != nil {
		return
	}
	c.ended(s, err)
}

func (s *seeding) run(ctx context.Context) error {
	m, db, used := s.m, s.db, s.rec.Use == dbreplica.UseReplica
	m.mu.Lock()
	s.self = m.self
	m.mu.Unlock()
	if s.self == "" {
		return later(dbreplica.ReasonEngine, time.Minute, errors.New("the Docker Engine did not say yet which container Sitebin runs in"))
	}
	if err := (copiesOf{m}).clear(ctx, s.replicaWork); err != nil {
		return later(dbreplica.ReasonEngine, time.Minute, fmt.Errorf("what an earlier try left: %w", err))
	}
	known := false
	if s.lim, known = s.limits(); !known {
		return later("", 10*time.Minute, errors.New("the limits of its container are not known"))
	}
	if s.save(func(r *dbreplica.Record) { r.Service = s.sv.Name }) != nil {
		return errStop
	}
	free, err := m.cfg.FreeMemory()
	if err == nil && free < uint64(s.lim.MemoryMB)<<20 {
		err = fmt.Errorf("%d MB of memory are free and it may use %d MB", free>>20, s.lim.MemoryMB)
	}
	if err != nil {
		return later(dbreplica.ReasonNoMemory, 10*time.Minute, err)
	}
	size := uint64(0)
	if time.Since(db.sizeAt) < sizeLasts {
		size = db.size
	}
	if err := s.room(size); err != nil {
		return err
	}
	if err := s.during(ctx, func(ctx context.Context) error { return m.pullImage(ctx, s.sv.Image) }); err != nil {
		return s.engineErr(ctx, err)
	}

	if s.data, err = dbreplica.MakeCopy(m.cfg.DataDir, db.site, db.folder); err != nil {
		s.data = ""
		return later("", 10*time.Minute, err)
	}
	if err := s.makeEmpty(ctx); err != nil {
		return err
	}
	if err := s.serve(ctx, used); err != nil {
		return err
	}
	if err := s.source(ctx); err != nil {
		return err
	}
	if err := s.clone(ctx); err != nil {
		return err
	}
	if err := s.join(ctx); err != nil {
		return err
	}
	return s.use(ctx, used)
}

// room requires that size bytes of data have room here twice, and a little more.
func (s *seeding) room(size uint64) error {
	need := 2*size + seedSpare
	free, err := s.m.cfg.FreeDisk()
	if err == nil && free < need && s.makeRoom(need-free) {
		free, err = s.m.cfg.FreeDisk()
	}
	if err == nil && free < need {
		err = fmt.Errorf("%d MB are free on the disk and it needs %d MB", free>>20, need>>20)
	}
	if err != nil {
		return later(dbreplica.ReasonNoRoom, 10*time.Minute, err)
	}
	return nil
}

// during runs fn and goes on saying that the database is seeded.
func (s *seeding) during(ctx context.Context, fn func(context.Context) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- fn(ctx) }()
	tick := time.NewTicker(seedLook)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			return err
		case <-tick.C:
			if s.stillSeeding() != nil {
				cancel()
				<-done
				return errStop
			}
		}
	}
}

var errTooLong = errors.New("it took too long")

// until looks again and again until look says that it is done, for limit at most.
func (s *seeding) until(ctx context.Context, limit time.Duration, look func() (done bool, err error)) error {
	for end := time.Now().Add(limit); ; {
		if s.stillSeeding() != nil {
			return errStop
		}
		if done, err := look(); done || err != nil {
			return err
		}
		if time.Now().After(end) {
			return errTooLong
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(seedLook):
		}
	}
}

// engineErr is the end of a seeding whose Engine did not do something.
func (s *seeding) engineErr(ctx context.Context, err error) error {
	var no *noReplicaError
	switch {
	case err == nil || ctx.Err() != nil || errors.Is(err, errStop):
		return err
	case errors.As(err, &no):
		return never(no.Reason, seedAgain, err)
	}
	return later(dbreplica.ReasonEngine, time.Minute, err)
}

// engine calls the Engine, which may not take for ever.
func (s *seeding) engine(ctx context.Context, fn func(context.Context) error) error {
	ectx, cancel := context.WithTimeout(ctx, replicaEngineWait)
	defer cancel()
	return s.engineErr(ctx, fn(ectx))
}

// inspect looks at a container. ok is false while the Engine does not answer,
// which it may do for a while.
func (s *seeding) inspect(ctx context.Context, id string) (in Inspect, ok bool, err error) {
	ectx, cancel := context.WithTimeout(ctx, relayDial)
	defer cancel()
	in, err = s.m.eng.ContainerInspect(ectx, id)
	switch {
	case err == nil:
		s.silent = time.Time{}
		return in, true, nil
	case ctx.Err() != nil:
		return in, false, ctx.Err()
	case errors.Is(err, errNotFound):
		return in, false, failed("", errors.New("somebody removed its container"))
	case s.silent.IsZero():
		s.silent = time.Now()
	case time.Since(s.silent) >= replicaEngineWait:
		return in, false, later(dbreplica.ReasonEngine, time.Minute, err)
	}
	return in, false, nil
}

// end waits until a container that was started has ended.
func (s *seeding) end(ctx context.Context, id string, limit time.Duration) (in Inspect, err error) {
	err = s.until(ctx, limit, func() (bool, error) {
		var ok bool
		var err error
		in, ok, err = s.inspect(ctx, id)
		return ok && !in.State.Running && !in.State.StartedAt.IsZero(), err
	})
	return in, err
}

// unknownOption is what mysqld says of an option it does not know: of a plugin or
// a component that a new server has not loaded, and no flag has it start.
var unknownOption = regexp.MustCompile(`\bunknown (variable|option) '`)

// wentWell looks at how a server ended: nil when it was in order.
func (s *seeding) wentWell(ctx context.Context, in Inspect) error {
	if in.State.OOMKilled {
		mb := max(int(in.HostConfig.Memory>>20), 1)
		return &noSeed{why: dbreplica.ReasonMemoryLimit, wait: seedAgain, final: true, limit: mb,
			err: fmt.Errorf("the kernel ended its server at the memory limit of %d MB", mb)}
	}
	if in.State.ExitCode == 0 {
		return nil
	}
	ectx, cancel := context.WithTimeout(ctx, relayDial)
	defer cancel()
	err := fmt.Errorf("its server ended with %d", in.State.ExitCode)
	if log, lerr := s.m.eng.ContainerLogs(ectx, in.ID, 200); lerr == nil && unknownOption.MatchString(log) {
		return never(dbreplica.ReasonUnknownOption, seedAgain, err)
	}
	return failed("", err)
}

// makeEmpty has an empty database made in the new folder.
func (s *seeding) makeEmpty(ctx context.Context) error {
	m, db := s.m, s.db
	body, err := m.initBody(db.site, *s.sv, s.data, s.lim)
	if err != nil {
		return s.engineErr(ctx, err)
	}
	id := ""
	if err := s.engine(ctx, func(ctx context.Context) (err error) {
		if id, err = m.eng.ContainerCreate(ctx, replicaInitName(db.site, s.sv.Name, m.cfg.Node), body); err == nil {
			err = m.eng.ContainerStart(ctx, id)
		}
		return err
	}); err != nil {
		return err
	}
	in, err := s.end(ctx, id, initWait)
	if err == nil {
		err = s.wentWell(ctx, in)
	}
	if err != nil {
		return err
	}
	return s.engine(ctx, func(ctx context.Context) error { return m.eng.ContainerRemove(ctx, id) })
}

// serve starts the new replica's server on the empty database.
func (s *seeding) serve(ctx context.Context, used bool) error {
	m, db := s.m, s.db
	rec := s.rec
	rec.Data = s.data
	body, err := m.replicaBody(db.site, *s.sv, rec, s.lim)
	if err != nil {
		return s.engineErr(ctx, err)
	}
	if s.name = replicaName(db.site, s.sv.Name, m.cfg.Node); used {
		s.name += seedSuffix
	}
	body.HostConfig.NetworkMode = s.name
	s.sql = replicaSQL{eng: m.exec, container: s.name, password: dbreplica.Password(m.secret, db.site, db.folder)}
	if err := s.engine(ctx, func(ctx context.Context) (err error) {
		if s.id, err = m.makeReplica(ctx, db.site, db.folder, s.name, body); err == nil {
			err = s.listen(ctx, s.self, s.name)
		}
		return err
	}); err != nil {
		return err
	}
	return s.start(ctx)
}

// start starts the new server and waits until it answers.
func (s *seeding) start(ctx context.Context) error {
	if err := s.engine(ctx, func(ctx context.Context) error { return s.m.eng.ContainerStart(ctx, s.id) }); err != nil {
		return err
	}
	var last error
	err := s.until(ctx, startWait, func() (bool, error) { return s.ask(ctx, &last) })
	if errors.Is(err, errTooLong) {
		return failed("", fmt.Errorf("its server does not answer: %w", cmp.Or(last, err)))
	}
	return err
}

// ask asks the new server what it has. ok is false when it does not say so now,
// and err is for one that ended.
func (s *seeding) ask(ctx context.Context, last *error) (ok bool, err error) {
	in, ok, err := s.inspect(ctx, s.id)
	if !ok || err != nil {
		return false, err
	}
	if !in.State.Running {
		if err := s.wentWell(ctx, in); err != nil {
			return false, err
		}
		return false, failed("", errors.New("its server ended by itself"))
	}
	if s.has, *last = s.askReplica(ctx, s.sql); *last != nil {
		return false, ctx.Err()
	}
	return true, nil
}

// unreached is the end of a seeding whose primary could not be asked.
func (s *seeding) unreached(ctx context.Context, answer dbreplica.Reason, err error) error {
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case s.db.hangs:
		return later(dbreplica.ReasonWritesHang, 10*time.Minute, err)
	case passing[answer]:
		return later(answer, time.Minute, err)
	}
	return never(answer, 10*time.Minute, err)
}

// source looks at the primary before it is copied. Its log has another number
// than 1 after it, which a reset would begin with, and it has a transaction, or
// nothing would tell it from one that was emptied. That is a mark, which also
// says that it takes writes: the replica needs one, and a clone reads all of it.
func (s *seeding) source(ctx context.Context) error {
	if answer, err := s.stillHangs(ctx, s.sql); err != nil {
		return s.unreached(ctx, answer, err)
	} else if s.db.hangs {
		return later(dbreplica.ReasonWritesHang, 10*time.Minute, errors.New("a statement waits on the primary; its disk may be full"))
	}
	from, answer, err := s.askPrimary(ctx, s.sql)
	if err != nil {
		return s.unreached(ctx, answer, err)
	}
	rows, answer, err := s.onPrimary(ctx, s.sql, primaryFacts)
	if err != nil {
		return s.unreached(ctx, answer, err)
	}
	own, err := s.sql.query(ctx, false, "SELECT @@version")
	if err != nil {
		return failed("", err)
	}
	if len(rows) != 1 || len(rows[0]) != 3 || len(own) != 1 || len(own[0]) != 1 {
		return failed("", errPrimaryAnswer)
	}
	theirs, ok := versionOf(rows[0][0])
	ours, ok2 := versionOf(own[0][0])
	others, err := strconv.ParseUint(rows[0][1], 10, 64)
	size, err2 := strconv.ParseUint(rows[0][2], 10, 62)
	switch {
	case !ok || !ok2 || err != nil || err2 != nil:
		return failed("", errPrimaryAnswer)
	case others > 0:
		return never(dbreplica.ReasonNotInnoDB, seedAgain, fmt.Errorf("%d of its tables are not InnoDB", others))
	case slices.Compare(theirs, ours) > 0:
		return never(dbreplica.ReasonNewerVersion, seedAgain, errors.New("the primary's server is newer than this node's image"))
	}
	s.db.size, s.db.sizeAt = size, time.Now()
	if err := s.room(size); err != nil {
		return err
	}
	if from.log <= 1 {
		if _, answer, err := s.onPrimary(ctx, s.sql, "FLUSH BINARY LOGS"); err != nil {
			return s.unreached(ctx, answer, err)
		}
	}
	if err := s.sendMark(ctx); err != nil {
		return err
	}
	if from, answer, err = s.askPrimary(ctx, s.sql); err != nil {
		return s.unreached(ctx, answer, err)
	}
	if from.log <= 1 || len(from.set) == 0 {
		return failed("", errors.New("the primary's log did not go on"))
	}
	s.from = from
	return nil
}

// sendMark commits the next mark on the primary.
func (s *seeding) sendMark(ctx context.Context) error {
	s.no++
	s.sent = time.Now()
	if _, answer, err := s.onPrimary(ctx, s.sql, dbreplica.MarkSQL(s.mark, s.no)); err != nil {
		return s.unreached(ctx, answer, err)
	}
	return nil
}

var versionRe = regexp.MustCompile(`^(\d{1,4})\.(\d{1,4})\.(\d{1,4})(?:[^\d].*)?$`)

// versionOf reads what a server answers to @@version.
func versionOf(s string) ([]int, bool) {
	m := versionRe.FindStringSubmatch(s)
	if m == nil {
		return nil, false
	}
	out := make([]int, 3)
	for i := range out {
		out[i], _ = strconv.Atoi(m[i+1])
	}
	return out, true
}

// clone copies the primary. The statement ends with an error when it is done,
// because the server then ends itself and nothing here starts it again but
// Sitebin. So what the server has afterwards is what says that it got
// everything.
func (s *seeding) clone(ctx context.Context) error {
	const done = 3707
	if len(s.has.set) != 0 || s.has.channel {
		return failed("", errors.New("the new server is not empty"))
	}
	// It counts from here on, so that one that ends with Sitebin counts, too.
	if s.before = s.rec.Seeds; s.save(func(r *dbreplica.Record) {
		r.Seeds, r.Again, r.SeedsOf = s.before+1, time.Time{}, s.db.of
	}) != nil {
		return errStop
	}
	s.counted = true
	err := s.during(ctx, func(ctx context.Context) error {
		cctx, cancel := context.WithTimeout(ctx, cloneWait)
		defer cancel()
		_, err := s.sql.query(cctx, false, cloneSQL(s.sql.password))
		return err
	})
	var e sqlError
	if ctx.Err() != nil || errors.Is(err, errStop) {
		return cmp.Or(ctx.Err(), err)
	}
	if !errors.As(err, &e) || e.Code != done {
		why := dbreplica.ReasonCloneRefused
		if reason, cut := s.db.relay.LastError(); cut {
			why = reason
		}
		// The kernel may have ended the server, and the client with it.
		if in, end := s.end(ctx, s.id, 5*seedLook); end == nil {
			if end := s.wentWell(ctx, in); end != nil {
				return end
			}
		} else if !errors.Is(end, errTooLong) {
			return end
		}
		return failed(why, fmt.Errorf("the primary was not copied: %w", cmp.Or(err, errors.New("the server did not end"))))
	}
	in, err := s.end(ctx, s.id, endWait)
	if errors.Is(err, errTooLong) {
		return failed("", fmt.Errorf("its server does not end after the copy: %w", err))
	}
	if err == nil {
		err = s.wentWell(ctx, in)
	}
	if err == nil {
		err = s.start(ctx)
	}
	if err == nil && !s.has.set.has(s.from.set) {
		err = failed(dbreplica.ReasonCloneRefused, errors.New("the copy lacks something that the primary had before it was made"))
	}
	s.cloned = err == nil
	return err
}

// join checks the copy against the primary, has it follow, and waits for the
// first mark that comes this way.
func (s *seeding) join(ctx context.Context) error {
	before := dbreplica.Record{Source: s.from.server, Log: s.from.log}
	s.epoch = s.m.cfg.Epoch() // before the question, as in a round
	from, answer, err := s.askPrimary(ctx, s.sql)
	if err != nil {
		return s.unreached(ctx, answer, err)
	}
	s.from = from
	switch why := compareServers(before, s.has, from); {
	case why == dbreplica.ReasonFilteredLog:
		return never(why, seedAgain, errors.New("the new server leaves something out"))
	case why != "":
		return failed(why, errors.New("the copy has something that the primary has not"))
	case s.has.channel:
		return failed("", errors.New("the copy follows a server already"))
	}
	s.db.relay.Allow(from.server)
	for _, statement := range []string{sourceSQL(s.sql.password), startSQL(replicaWorkers)} {
		if _, err := s.sql.query(ctx, false, statement); err != nil {
			return failed("", err)
		}
	}
	if err := s.sendMark(ctx); err != nil {
		return err
	}
	var last error
	for moved, had := time.Now(), ""; ; {
		err := s.until(ctx, markWait, func() (bool, error) {
			if ok, err := s.ask(ctx, &last); !ok || err != nil {
				return false, err
			}
			switch {
			case s.has.set.holds(s.mark, s.no):
				return true, nil
			case s.has.receiving == threadStill:
				return false, failed("", fmt.Errorf("it receives nothing: %w", sqlError{s.has.receiveErr}))
			case s.has.applying == threadStill:
				return false, failed(dbreplica.ReasonApplierError, fmt.Errorf("it applies nothing: %w", sqlError{s.has.applyErr}))
			case s.has.executed != had:
				moved, had = time.Now(), s.has.executed
			}
			return false, nil
		})
		if !errors.Is(err, errTooLong) {
			return err
		}
		if time.Since(moved) >= markWait {
			reason, _ := s.db.relay.LastError()
			return failed(reason, fmt.Errorf("the first change did not arrive: %w", cmp.Or(last, err)))
		}
	}
}

// use has the record name the new copy. Until then nothing else has changed.
func (s *seeding) use(ctx context.Context, used bool) error {
	c := copiesOf{s.m}
	var out *outOfUse
	if used {
		// Both containers of a database that is in order go by one name, so the
		// one of the copy before is gone first.
		out = outOf(s.rec)
		c.askCopy(ctx, s.replicaWork, out)
		var last error
		if err := s.until(ctx, endWait, func() (bool, error) {
			ectx, cancel := context.WithTimeout(ctx, replicaEngineWait)
			defer cancel()
			last = c.stop(ectx, s.replicaWork, out)
			return last == nil, nil
		}); err != nil {
			if errors.Is(err, errTooLong) {
				err = later(dbreplica.ReasonEngine, time.Minute, last)
			}
			return err
		}
	}
	now := time.Now().UTC().Truncate(time.Second)
	err := s.save(func(r *dbreplica.Record) {
		if used {
			r.Old, r.OldSince = r.Data, now
		}
		r.Data, r.Use, r.Files, r.Mark, r.MarkNo = s.data, dbreplica.UseReplica, false, s.mark, s.no
		r.State, r.Reason, r.LimitMB, r.Taking = dbreplica.Replicating, "", 0, 0
		r.Source, r.Epoch, r.Log, r.EventsOff, r.Failed = s.from.server, s.epoch, s.from.log, s.from.eventsOff, false
		r.Seeded, r.LastSeen = now, noted(s.sent)
		if r.Seeds, r.Again = s.before, (time.Time{}); s.before == 0 {
			r.SeedsOf = ""
		}
	})
	if used && s.rec.Data == s.data {
		s.db.out = out
	}
	if err != nil {
		return errStop
	}
	slog.Info("containers: a database has a replica", "site", s.db.site, "service", s.rec.Service, "copy", s.data)
	return nil
}

// ---- which copy is used ----

func (c copiesOf) leaveOut(_ context.Context, w *replicaWork) {
	// Not in one write: one that is lost would leave a record that calls files
	// complete which may be gone by then.
	if w.rec.Files && w.save(func(r *dbreplica.Record) { r.Files = false }) != nil {
		return
	}
	if w.save(func(r *dbreplica.Record) { r.Exclude = true }) == nil {
		w.recheck()
	}
}

func (c copiesOf) giveUp(ctx context.Context, w *replicaWork, why dbreplica.Reason) {
	switch {
	case w.rec.Exclude:
		if w.save(func(r *dbreplica.Record) { r.Exclude = false }) == nil {
			w.recheck()
		}
		return
	case !w.rec.Files && !w.db.empty:
		w.recheck()
		return
	case w.rec.Old != "" && !c.putAway(ctx, w, true):
		return // the next write would forget it
	}
	if w.db.empty && !w.rec.Files {
		why = dbreplica.ReasonEmpty
	}
	out := outOf(w.rec)
	out.gaveUp = true
	if w.checking {
		c.askCopy(ctx, w, out)
	}
	err := w.save(func(r *dbreplica.Record) {
		r.Old, r.OldSince = r.Data, time.Now().UTC().Truncate(time.Second)
		r.Use, r.Data = dbreplica.UseFiles, ""
		r.State, r.Reason = dbreplica.None, why
	})
	if w.rec.Use != dbreplica.UseReplica {
		w.db.out = out
	}
	if err == nil && w.checking {
		// Nothing is put away during a switchover, but its server has no use.
		ectx, cancel := context.WithTimeout(ctx, relayDial)
		defer cancel()
		if err := c.stop(ectx, w, out); err != nil {
			w.warn("the container of a database's former replica cannot be stopped", err)
		}
	}
}

// ---- what is left over ----

// clear removes what the record does not name of a database: containers, networks
// and folders that a seeding left.
func (c copiesOf) clear(ctx context.Context, w *replicaWork) error {
	m, db := c.m, w.db
	ctx, cancel := context.WithTimeout(ctx, replicaEngineWait)
	defer cancel()
	there, err := m.containersOf(ctx, db.site, db.folder)
	if err != nil {
		return err
	}
	kept := map[string]bool{}
	for _, ct := range there {
		in, err := m.eng.ContainerInspect(ctx, ct.ID)
		if errors.Is(err, errNotFound) {
			continue
		} else if err != nil {
			return err
		}
		if data := dataIn(in); data != "" && (data == w.rec.Data || data == w.rec.Old) {
			for _, n := range ct.Names {
				kept[strings.TrimPrefix(n, "/")] = true
			}
			continue
		}
		if err := m.removeReplica(ctx, ct); err != nil {
			return err
		}
	}
	nets, err := m.eng.NetworkList(ctx, labelReplica+"=true", labelSite+"="+db.site)
	if err != nil {
		return err
	}
	for _, n := range nets {
		if m.ours(n.Labels, db.site, db.folder) && !kept[n.Name] {
			if err := m.removeReplicaNetwork(ctx, n.Name); err != nil {
				return err
			}
		}
	}
	unnamed, err := dbreplica.ListUnnamed(m.cfg.DataDir, db.site)
	if err != nil && len(unnamed[db.folder]) == 0 {
		return nil // of another database, whose round says so
	}
	for _, data := range unnamed[db.folder] {
		if !db.saved || ctx.Err() != nil {
			return cmp.Or(ctx.Err(), errUnsaved)
		}
		if err := dbreplica.RemoveCopy(m.cfg.DataDir, db.site, db.folder, data); err != nil {
			return err
		}
	}
	return nil
}

var copyFolderRe = regexp.MustCompile(`^d-[0-9a-f]{8}$`)

// dataIn is the copy that a replica's container has its data in, or "".
func dataIn(in Inspect) string {
	for _, mt := range in.HostConfig.Mounts {
		at := mt.Source
		if mt.VolumeOptions != nil {
			at = mt.VolumeOptions.Subpath
		}
		if data := path.Base(at); !mt.ReadOnly && copyFolderRe.MatchString(data) {
			return data // everything else that it mounts is read-only
		}
	}
	return ""
}
