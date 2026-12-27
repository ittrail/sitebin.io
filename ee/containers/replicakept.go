//go:build ee

package containers

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
)

// What becomes of a copy that goes out of use. It may have transactions that no
// other copy has, so it is never simply removed: it goes when the primary has
// everything in it, and else is kept for a while beside the ones in use.

const (
	// outPatience is how long a copy that goes out of use waits for its server, or
	// for its primary, to say what it has.
	outPatience = 2 * time.Minute
	// outAfterGivingUp is how long the copy of a replica that was given up stays
	// though the primary lacks nothing of it.
	outAfterGivingUp = time.Hour
	// keptEvery is how often the kept copies are looked at, and sweepEvery what no
	// record names; after an error it is sooner.
	keptEvery  = time.Hour
	sweepEvery = time.Hour
	sweepAgain = 10 * time.Minute
	// sweepWait is how long a sweep waits for a database that something else has.
	sweepWait = 2 * time.Second
)

// outOfUse is what is known of the copy that a record has as Old.
type outOfUse struct {
	data   string
	why    dbreplica.Reason
	epoch  uint64 // the one its last check passed in, 0 when that is not known
	failed bool   // a check failed since
	gaveUp bool   // the files took its place, and not another copy

	set     gtidSet // what it has, applied or only received; nil when its server did not say so
	pending gtidSet // the changes among it that were not applied yet
	part    bool    // its server did not say what it received
	begun   time.Time

	decided bool
	goes    bool // the primary lacks nothing of it
	waits   bool // it is kept until a person decides; otherwise for a short time
	stopped bool // no container has it any more
}

// outOf is what the record of a database says of the copy in use, which is about
// to be replaced.
func outOf(r dbreplica.Record) *outOfUse {
	return &outOfUse{data: r.Data, why: dbreplica.ReasonReplaced, epoch: r.Epoch, failed: r.Failed}
}

// outFrom is what it says of one that was replaced before this process began.
func outFrom(r dbreplica.Record) *outOfUse {
	o := &outOfUse{data: r.Old, why: dbreplica.ReasonReplaced}
	if r.Use == dbreplica.UseReplica {
		return o // the check it names is of the copy that took its place
	}
	o.epoch, o.failed, o.gaveUp = r.Epoch, r.Failed, true
	if r.Reason == dbreplica.ReasonOlderVersion || r.Reason == dbreplica.ReasonInterrupted {
		o.why = r.Reason
	}
	return o
}

func (c copiesOf) tidy(ctx context.Context, w *replicaWork) {
	if w.db.left {
		if err := c.clear(ctx, w); err != nil {
			if ctx.Err() == nil {
				w.warn("what is left of a copy that was not finished cannot be removed", err)
			}
			return
		}
		w.db.left = false
	}
	r := w.rec
	if r.Seeds > 0 && r.State == dbreplica.Replicating && !r.Seeded.IsZero() && time.Since(r.Seeded) >= replicaSettled &&
		w.save(func(r *dbreplica.Record) { r.Seeds, r.Again, r.SeedsOf = 0, time.Time{}, "" }) != nil {
		return
	}
	if r.Old != "" && !c.putAway(ctx, w, false) {
		return
	}
	if time.Since(w.db.keptAt) >= keptEvery && !w.view.unread {
		c.lookAtKept(ctx, w)
	}
}

// putAway goes on with the copy that the record has as Old, and reports whether
// the record names none any more. With now it does not wait for an answer.
func (c copiesOf) putAway(ctx context.Context, w *replicaWork, now bool) (done bool) {
	m, db := c.m, w.db
	o := db.out
	if o == nil || o.data != w.rec.Old {
		o = outFrom(w.rec)
		db.out = o
	}
	not := func(err error) bool {
		if err != nil && ctx.Err() == nil {
			w.warn("a copy of a database that is out of use cannot be put away and stays", err)
		}
		return false
	}
	dir := path.Join(dbreplica.Dir, db.site, db.folder)
	here, err := m.folderHere(dir, o.data)
	empty := err != nil && m.isEmptyFile(path.Join(dir, o.data)) // a take-over that was cut leaves one in its place
	if err != nil && !empty {
		return not(err)
	}
	if here && !o.decided && !c.decide(ctx, w, o, now) {
		m.roundSoon(db.site)
		return false
	}
	if !o.stopped {
		if err := c.stop(ctx, w, o); err != nil {
			return not(err)
		}
	}
	forget := func() error {
		return w.save(func(r *dbreplica.Record) { r.Old, r.OldSince = "", time.Time{} })
	}
	renamed := false
	if !here && !empty {
		// It may have been renamed already, by a try that was cut before its end.
		all, err := dbreplica.ListKept(m.cfg.DataDir, db.site)
		renamed = slices.ContainsFunc(all, func(k dbreplica.Kept) bool { return k.Folder == db.folder && k.Data() == o.data })
		if err != nil && !renamed {
			return not(err)
		}
	}
	// Something else needs its place in the record: it is put aside, and may go
	// later than after its hour.
	hurry := now && o.gaveUp && time.Since(w.rec.OldSince) < outAfterGivingUp
	if here && (!o.goes || hurry) || renamed {
		k := dbreplica.Kept{Why: o.why, Waits: o.waits || !o.decided, Since: w.rec.OldSince}
		if o.set != nil && !o.part {
			k.Set = o.set.String()
		}
		unlock := dbreplica.LockCopies(db.site)
		err := dbreplica.Keep(m.cfg.DataDir, db.site, db.folder, o.data, k.Noted(time.Now()))
		unlock()
		if err != nil {
			return not(err)
		}
		slog.Info("containers: a copy of a database is kept for a while", "site", db.site, "service", w.rec.Service, "copy", o.data, "waits", k.Waits)
		db.keptAt = time.Time{} // they are looked at again
		if forget() != nil {
			return false
		}
		db.out = nil
		return true
	}
	if here && o.gaveUp && time.Since(w.rec.OldSince) < outAfterGivingUp {
		return false
	}
	// From here on no record names it: when it cannot be removed now, a sweep does.
	if forget() != nil {
		return false
	}
	db.out = nil
	if now {
		db.left = true // whoever waits does not wait for that, too
	} else if here || empty {
		if err := dbreplica.RemoveCopy(m.cfg.DataDir, db.site, db.folder, o.data); err != nil {
			not(err)
		}
	}
	return true
}

// isEmptyFile reports whether the slash path rel in the data directory is a file
// without anything in it.
func (m *ReplicaManager) isEmptyFile(rel string) bool {
	root, err := os.OpenRoot(m.cfg.DataDir)
	if err != nil {
		return false
	}
	defer root.Close()
	fi, err := root.Lstat(rel)
	return err == nil && fi.Mode().IsRegular() && fi.Size() == 0
}

// decide finds out what becomes of a copy, and reports whether that is known now.
func (c copiesOf) decide(ctx context.Context, w *replicaWork, o *outOfUse, now bool) bool {
	if o.begun.IsZero() {
		o.begun = time.Now()
	}
	lacks, asked := c.compare(ctx, w, o)
	// Data from before the transactions had numbers is in no set. So one that has
	// nothing but marks says nothing, and never will.
	mute := o.set != nil && len(o.set.changes()) == 0
	// Everything in it came from the writer there still is, whose own commits are
	// durable, or was changed there by the site's owner.
	same := o.epoch != 0 && o.epoch == c.m.cfg.Epoch()
	switch {
	case ctx.Err() != nil:
		return false
	case !now && (o.part || !asked && !mute) && time.Since(o.begun) < outPatience:
		return false
	case o.part:
		o.waits = true
	case asked && !lacks:
		o.goes = true
	case asked:
		// What it received and did not apply was in nobody's way when the primary's
		// history was changed.
		o.waits = !same || len(o.pending) > 0
	case same && !o.failed:
		o.goes = true
	default:
		o.waits = true
	}
	o.decided = true
	return true
}

// compare asks a copy what it has, and the primary whether it lacks any of it.
// asked is false when either did not answer.
func (c copiesOf) compare(ctx context.Context, w *replicaWork, o *outOfUse) (lacks, asked bool) {
	m, db := c.m, w.db
	c.askCopy(ctx, w, o)
	if o.set == nil {
		return false, false
	}
	if len(o.set.changes()) == 0 {
		return false, false
	}
	// The primary is asked by the client in the container of the replica that is
	// in use, or else in the copy's own.
	if w.rec.Use != dbreplica.UseReplica {
		ct, _, err := m.containerOn(ctx, db, o.data)
		if err != nil || ct == nil {
			return false, false
		}
		m.mu.Lock()
		self := m.self
		m.mu.Unlock()
		lctx, cancel := context.WithTimeout(ctx, relayDial)
		defer cancel()
		if self == "" || w.listen(lctx, self, ct.name) != nil {
			return false, false
		}
	}
	p, ok := w.askThrough(ctx)
	if !ok {
		return false, false
	}
	o.pending = o.pending.without(p.set)
	return len(o.set.changes().without(p.set)) > 0, true
}

// askThrough asks the primary through the container that Sitebin listens for.
func (w *replicaWork) askThrough(ctx context.Context) (p primaryState, ok bool) {
	db := w.db
	if db.relay == nil {
		return p, false
	}
	sql := replicaSQL{eng: w.m.exec, container: db.relay.name, password: dbreplica.Password(w.m.secret, db.site, db.folder)}
	if _, err := w.stillHangs(ctx, sql); err != nil || db.hangs {
		return p, false
	}
	p, _, err := w.askPrimary(ctx, sql)
	return p, err == nil
}

// askCopy asks the server of a copy that goes out of use what it has, as long as
// it has not said all of it. One that does not run is not started for it: with
// its start it drops what it received and did not apply.
func (c copiesOf) askCopy(ctx context.Context, w *replicaWork, o *outOfUse) {
	m, db := c.m, w.db
	if o.set != nil && !o.part {
		return
	}
	ct, in, err := m.containerOn(ctx, db, o.data)
	if err != nil || ct == nil || !in.State.Running {
		return
	}
	sql := replicaSQL{eng: m.exec, container: ct.name, password: dbreplica.Password(m.secret, db.site, db.folder)}
	ctx, cancel := context.WithTimeout(ctx, hangingWait)
	defer cancel()
	rows, err := sql.query(ctx, false, "SELECT @@GLOBAL.gtid_executed")
	if err != nil || len(rows) != 1 || len(rows[0]) != 1 {
		return
	}
	set, err := parseGTIDs(rows[0][0])
	if err != nil {
		return
	}
	var s replicaState
	if rows, err = sql.queryNamed(ctx, channelQuestion); err == nil {
		err = s.readChannel(rows)
	}
	o.set, o.part = set, err != nil
	if err == nil {
		o.pending, o.set = s.received.without(set).changes(), set.with(s.received)
	}
}

// onCopy is a container that has a copy.
type onCopy struct{ id, name string }

// containerOn is the container of a database that has the copy data, or nil.
func (m *ReplicaManager) containerOn(ctx context.Context, db *replicaDB, data string) (*onCopy, Inspect, error) {
	ctx, cancel := context.WithTimeout(ctx, relayDial)
	defer cancel()
	there, err := m.containersOf(ctx, db.site, db.folder)
	if err != nil {
		return nil, Inspect{}, err
	}
	for _, ct := range there {
		in, err := m.eng.ContainerInspect(ctx, ct.ID)
		if errors.Is(err, errNotFound) {
			continue
		} else if err != nil {
			return nil, Inspect{}, err
		}
		if dataIn(in) == data {
			return &onCopy{ct.ID, strings.TrimPrefix(in.Name, "/")}, in, nil
		}
	}
	return nil, Inspect{}, nil
}

// stop removes every container that has a copy which goes out of use. Without an
// error none is left. A database without a replica in use has no other one.
func (c copiesOf) stop(ctx context.Context, w *replicaWork, o *outOfUse) error {
	m, db := c.m, w.db
	ctx, cancel := context.WithTimeout(ctx, replicaEngineWait)
	defer cancel()
	if w.rec.Use != dbreplica.UseReplica {
		db.closeRelay()
		if err := m.removeContainersOf(ctx, db.site, db.folder); err != nil {
			return err
		}
		o.stopped = true
		return nil
	}
	there, err := m.containersOf(ctx, db.site, db.folder)
	if err != nil {
		return err
	}
	for _, ct := range there {
		in, err := m.eng.ContainerInspect(ctx, ct.ID)
		if errors.Is(err, errNotFound) {
			continue
		} else if err != nil {
			return err
		}
		if dataIn(in) == o.data {
			if db.relay != nil && slices.Contains(ct.Names, "/"+db.relay.name) {
				db.closeRelay()
			}
			if err := m.removeReplica(ctx, ct); err != nil {
				return err
			}
		}
	}
	o.stopped = true
	return nil
}

// ---- the kept ones ----

// lookAtKept compares the kept copies of a database that wait with its primary
// again: one that has nothing of its own any more waits no longer. Of those that
// are kept for a short time it leaves the newest. The rest of their ending is
// not decided here.
func (c copiesOf) lookAtKept(ctx context.Context, w *replicaWork) {
	m, db := c.m, w.db
	all, err := dbreplica.ListKept(m.cfg.DataDir, db.site)
	if err != nil {
		w.warn("the kept copies of a site's databases cannot be read", err)
	}
	all = slices.DeleteFunc(all, func(k dbreplica.Kept) bool { return k.Folder != db.folder })
	open := slices.ContainsFunc(all, func(k dbreplica.Kept) bool { return k.Waits && k.Set != "" })
	if open {
		if w.rec.Use != dbreplica.UseReplica || w.rec.State != dbreplica.Replicating {
			return // there is nobody to ask through
		}
		p, ok := w.askThrough(ctx)
		if !ok {
			return
		}
		for i, k := range all {
			set, err := parseGTIDs(k.Set)
			if !k.Waits || k.Set == "" || err != nil || len(set.changes()) == 0 || len(set.changes().without(p.set)) > 0 {
				continue
			}
			unlock := dbreplica.LockCopies(db.site)
			now, err := dbreplica.UpdateKept(m.cfg.DataDir, db.site, db.folder, k.Name, func(k *dbreplica.Kept) { k.Waits = false })
			unlock()
			if err != nil {
				w.warn("the note of a kept copy cannot be changed", err)
				continue
			}
			slog.Info("containers: a kept copy of a database has nothing of its own any more", "site", db.site, "service", w.rec.Service, "copy", k.Name)
			all[i] = now
		}
	}
	db.keptAt = time.Now()
	if w.view.cs.Locked {
		return
	}
	for _, k := range shortKept(all)[min(1, len(shortKept(all))):] {
		if err := c.removeKept(w, k); err != nil {
			w.warn("a kept copy of a database that a newer one replaced cannot be removed", err)
		}
	}
}

// shortKept are the copies that are kept for a short time and that nothing holds,
// the newest first.
func shortKept(all []dbreplica.Kept) []dbreplica.Kept {
	out := slices.DeleteFunc(slices.Clone(all), func(k dbreplica.Kept) bool { return k.Waits || k.Stay != "" || k.Since.IsZero() })
	slices.SortStableFunc(out, func(a, b dbreplica.Kept) int { return b.Since.Compare(a.Since) })
	return out
}

func (c copiesOf) removeKept(w *replicaWork, k dbreplica.Kept) error {
	defer dbreplica.LockCopies(w.db.site)()
	return dbreplica.RemoveKept(c.m.cfg.DataDir, w.db.site, w.db.folder, k.Name)
}

// makeRoom removes what is kept of the database for a short time when that frees
// at least need bytes, and reports whether it did. A copy that waits for a
// decision never makes room.
func (w *replicaWork) makeRoom(need uint64) bool {
	m, db := w.m, w.db
	if w.view.unread || w.view.cs.Locked {
		return false
	}
	all, _ := dbreplica.ListKept(m.cfg.DataDir, db.site) // what cannot be read waits
	short := shortKept(slices.DeleteFunc(all, func(k dbreplica.Kept) bool { return k.Folder != db.folder }))
	sum := uint64(0)
	for _, k := range short {
		size, err := dbreplica.CopySize(m.cfg.DataDir, db.site, db.folder, k.Name)
		if err != nil {
			return false
		}
		sum += uint64(size)
	}
	if len(short) == 0 || sum < need {
		return false
	}
	for _, k := range short {
		if err := (copiesOf{m}).removeKept(w, k); err != nil {
			w.warn("a kept copy of a database cannot be removed to make room for a new one", err)
			return false
		}
		slog.Info("containers: a kept copy of a database made room for a new one", "site", db.site, "service", w.rec.Service, "copy", k.Name)
	}
	return true
}

// ---- a record that says nothing ----

// startOver has a database copied as files again whose record cannot be read
// because of what it says, when the operator switched the site's replicas off. It
// reports whether there is a record now.
//
// Nobody knows which of the copies was in use, so all of them wait for a
// decision. Each step can be cut: until the last one the old record is there, and
// with the switch the next round begins again.
func (w *replicaWork) startOver(ctx context.Context, why error) bool {
	m, db, v := w.m, w.db, w.view
	if !errors.Is(why, dbreplica.ErrInvalid) || !v.offFor || m.cfg.Handover() {
		return false
	}
	not := func(err error) bool {
		if ctx.Err() == nil {
			w.warn("a database whose record says nothing cannot be given back to its files yet", err)
		}
		return false
	}
	ectx, cancel := context.WithTimeout(ctx, replicaEngineWait)
	defer cancel()
	there, err := m.containersOf(ectx, db.site, db.folder)
	if err != nil {
		return not(err)
	}
	c := copiesOf{m}
	service := ""
	copies, err := dbreplica.ListCopies(m.cfg.DataDir, db.site, db.folder)
	if err != nil {
		return not(err)
	}
	sets := map[string]string{}
	for _, data := range copies {
		o := &outOfUse{data: data}
		if c.askCopy(ctx, w, o); o.set != nil && !o.part {
			sets[data] = o.set.String()
		}
	}
	for _, ct := range there {
		if s := ct.Labels[labelService]; dbreplica.ValidService(s) {
			service = s
		}
	}
	if w.sv != nil {
		service = w.sv.Name
	}
	db.closeRelay()
	ectx, cancel = context.WithTimeout(ctx, replicaEngineWait)
	defer cancel()
	if err := m.removeContainersOf(ectx, db.site, db.folder); err != nil {
		return not(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	for _, data := range copies {
		unlock := dbreplica.LockCopies(db.site)
		err := dbreplica.Keep(m.cfg.DataDir, db.site, db.folder, data,
			dbreplica.Kept{Why: dbreplica.ReasonRecordSetAside, Waits: true, Since: now, Set: sets[data]})
		unlock()
		if err != nil {
			return not(err)
		}
	}
	name, err := dbreplica.SetAside(m.cfg.DataDir, db.site, db.folder)
	if err != nil {
		return not(err)
	}
	db.aside = nil
	slog.Warn("containers: the record of a database's replica could not be read; it was set aside, and the site's files are copied again",
		"site", db.site, "folder", db.folder, "record", path.Join(dbreplica.Dir, db.site, db.folder, name), "copies kept", len(copies))
	// Whether the files are complete is not known either: the copy that is asked
	// for next says so.
	w.rec = dbreplica.Record{Folder: db.folder}
	return w.save(func(r *dbreplica.Record) {
		r.Service, r.State, r.Reason = cmp.Or(service, serviceNamed(db.folder)), dbreplica.Waiting, dbreplica.ReasonNoCopy
	}) == nil
}

// serviceNamed is the name of a service that nobody knows any more: its folder's,
// where that can be one.
func serviceNamed(folder string) string {
	if dbreplica.ValidService(folder) {
		return folder
	}
	return "database"
}

// ---- what no record names ----

func (c copiesOf) sweep(ctx context.Context) {
	m := c.m
	if time.Now().Before(m.sweepAt) {
		return
	}
	m.sweepAt = time.Now().Add(sweepAgain)
	all, err := dbreplica.List(m.cfg.DataDir) // a site's own error is its own
	if all == nil {
		if err != nil {
			m.warn("sweep", "what is left of database replicas cannot be looked for", err)
		}
		return
	}
	ectx, cancel := context.WithTimeout(ctx, relayDial)
	defer cancel()
	there, cerr := m.eng.ContainerList(ectx, labelReplica+"=true")
	nets, nerr := m.eng.NetworkList(ectx, labelReplica+"=true")
	if err := errors.Join(cerr, nerr); err != nil {
		m.warn("sweep", "what is left of database replicas cannot be looked for", err)
		return
	}
	type key struct{ site, folder string }
	found := map[key]bool{}
	var labels []map[string]string
	for _, ct := range there {
		labels = append(labels, ct.Labels)
	}
	for _, n := range nets {
		labels = append(labels, n.Labels)
	}
	for _, l := range labels {
		if k := (key{l[labelSite], l[labelFolder]}); m.ours(l, k.site, k.folder) && dbreplica.ValidSite(k.site) && dbreplica.ValidFolder(k.folder) {
			found[k] = true
		}
	}
	whole := true
	for site, s := range all {
		if s.Err != nil {
			whole = false
			continue
		}
		unnamed, err := dbreplica.ListUnnamed(m.cfg.DataDir, site)
		if err != nil {
			whole = false
			continue
		}
		for folder := range unnamed {
			found[key{site, folder}] = true
		}
	}
	for k := range found {
		if s, ok := all[k.site]; ok && s.Err != nil {
			continue
		}
		if ctx.Err() != nil || m.cfg.Handover() {
			return
		}
		if err := c.sweepOne(ctx, k.site, k.folder); err != nil {
			whole = false
			if !errors.Is(err, errBusy) && ctx.Err() == nil {
				m.warn("sweep "+k.site+"/"+k.folder, "what is left of a database's replica cannot be removed", err, "site", k.site, "folder", k.folder)
			}
		}
	}
	if whole {
		m.quiet("sweep")
		m.sweepAt = time.Now().Add(sweepEvery)
	}
}

// errBusy is a database that something else has: a seeding, as a rule.
var errBusy = errors.New("something else has the database")

// sweepOne removes what its record does not name of one database.
func (c copiesOf) sweepOne(ctx context.Context, site, folder string) error {
	m := c.m
	if m.cfg.Known(site) != nil {
		return errBusy
	}
	lctx, cancel := context.WithTimeout(ctx, sweepWait)
	defer cancel()
	db, err := m.lockDatabase(lctx, site, folder)
	if err != nil {
		return errBusy
	}
	ctx, end := context.WithCancel(ctx)
	m.mu.Lock()
	db.stop = end
	m.mu.Unlock()
	defer m.release(db)
	w := &replicaWork{m: m, db: db, view: &siteView{id: site}}
	rec, there, err := dbreplica.Load(m.cfg.DataDir, site, folder)
	if err != nil {
		return err
	}
	// After a restart nobody knows whether the last change of the record lasts. One
	// that a power loss undoes may name what would be removed here.
	if w.rec = rec; there {
		if replaced, err := m.record(m.cfg.DataDir, site, rec); err != nil {
			db.saved = db.saved && !replaced
			return err
		}
	} else if err := dbreplica.RemoveRecord(m.cfg.DataDir, site, folder); err != nil {
		return err
	}
	// Only for what follows: the database's round has to do what it does with a
	// record that lasts at last.
	was := db.saved
	defer func() { db.saved = db.saved && was }()
	db.saved = true
	if m.cfg.Handover() {
		return errBusy
	}
	if !there {
		db.closeRelay()
	}
	return c.clear(ctx, w)
}
