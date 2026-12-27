//go:build ee

package containers

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/internal/ext"
)

// One round of a database: what is there is read, and the first thing that
// fits decides what is done about it. Two rules hold for all of it:
//
//   - What could not be read is not known. Nothing is seeded, given up or
//     removed because of it.
//   - A record is saved before anything relies on it. When it could not be,
//     the round ends there, and the next one begins by saving it again.

// replicaDB is what the manager remembers of one database. All but status is
// guarded by lock.
type replicaDB struct {
	site, folder string
	lock         siteMutex
	status       dbreplica.Status // under the manager's mu
	// stop ends the round or the seeding that holds lock; under the manager's mu.
	stop context.CancelFunc

	relay *replicaRelay
	// saved says that the record on disk was saved without an error by this
	// process. Until then a power loss may bring back the one before it.
	saved bool
	// asked is when another copy of the files was asked for that has not
	// answered yet. noted is the last report that was acted on, and empty that
	// the writer had nothing in the folder by it.
	asked time.Time
	noted uint64
	empty bool

	idleSince    time.Time // when the project was first seen not to run
	refusedSince time.Time // when the account was first seen not to sign in
	// startedForIt says that its server was started again because it refused
	// its own account, and has not let anybody in since; At is when that was
	// done last.
	startedForIt   bool
	startedForItAt time.Time
	toldAt         time.Time // when its channel was told the password again
	ranHere        bool      // its server was seen running, or started, by this process
	endSeen        time.Time // the start of the run whose end was counted last
	ends           int       // since it was up to date
	oneThread      bool      // it applies with one thread, after an error with more
	marks          []sentMark
	receiveAt      time.Time // when the thread that receives was last started after an error
	marked         time.Time // when the last mark was tried
	base           gtidSet   // the primary's changes at the last mark; nil when not known
	upToDate       time.Time // when it last had everything
	lags           bool      // it did not have everything in time, when it was last asked
	// before is what the primary had at beforeAt, when the replica did not have
	// it all: once it has, it is up to date as of then, with or without marks.
	before   gtidSet
	beforeAt time.Time
	said     map[string]time.Time // see warnCode
	// hangs says that a statement on the primary may wait there still, and
	// nothing else that could is sent until none does. So it is at first: the
	// process before this one may have left some. unsure is the mark it was, if
	// it was one, and unsureOf the changes it is for: it may be committed yet.
	// hangsHere is the same for the replica's own server.
	hangs    bool
	unsure   *sentMark
	unsureOf gtidSet

	hangsHere bool

	// What follows is about making copies (replicaseed.go) and putting them away
	// (replicakept.go).
	hold   seedHold  // why none is made for now
	of     string    // the project and the writer that hold is about
	later  int       // tries in a row that said nothing about the database
	size   uint64    // of the primary's data, when it was last asked,
	sizeAt time.Time // which was then
	left   bool      // a seeding ended and may have left something
	out    *outOfUse // what is known of the copy that the record has as Old
	keptAt time.Time // when the kept copies were last looked at
	retry  bool      // the operator wants it tried again; the site's round alone has it
	aside  *string   // the record that was set aside, or ""; nil when that is not known
}

// sentMark is a mark the replica did not have yet when it was last asked.
type sentMark struct {
	no uint64
	at time.Time
}

// siteView is a site as one round reads it.
type siteView struct {
	id     string
	cs     ext.ContainerSite
	unread bool  // the site, or what the operator set for it, could not be read
	off    bool  // no replicas here, by the operator
	offFor bool  // and that is said for this site alone
	spec   *Spec // nil when the compose file is not known
	limits *LimitBook
}

// view reads the site. gone says that it is deleted.
func (m *ReplicaManager) view(id string) (v *siteView, gone bool) {
	v = &siteView{id: id, off: m.cfg.Off, limits: m.limitBook()}
	cs, err := m.sites.ContainerSite(id)
	switch {
	case errors.Is(err, ext.ErrSiteGone):
		is, err := m.cfg.SiteGone(id)
		if err == nil && is {
			return v, true
		}
		v.unread = true // not here, and nobody deleted it as far as this node knows
	case err != nil:
		v.unread = true
	case cs.Deleted:
		return v, true // the writer cannot remove all of it yet
	}
	v.cs = cs
	if off, err := dbreplica.SwitchedOff(m.cfg.DataDir, id); err != nil {
		v.unread = true
	} else {
		v.off, v.offFor = v.off || off, off
	}
	if !v.unread && cs.Container && cs.ComposeErr == "" {
		if spec, err := Parse(cs.Compose); err == nil {
			v.spec = spec
		}
	}
	return v, false
}

// service is the database service that has its data in folder, or nil.
func (v *siteView) service(folder string) *Service {
	if v.spec == nil {
		return nil
	}
	for i, sv := range v.spec.Services {
		if d, ok := databaseOf(sv); ok && d.vol.Folder == folder {
			return &v.spec.Services[i]
		}
	}
	return nil
}

// recorded are the services with this folder in the project's recorded state.
func (v *siteView) recorded(folder string) []ext.ContainerService {
	var out []ext.ContainerService
	for _, s := range v.cs.Observed.Services {
		if slices.ContainsFunc(s.Volumes, func(vol string) bool {
			name, _, _ := strings.Cut(strings.TrimPrefix(vol, "./"), ":")
			return name == folder
		}) {
			out = append(out, s)
		}
	}
	return out
}

// hasRun reports whether a service with this folder ran before. One that never
// did has no data anywhere.
func (v *siteView) hasRun(folder string) bool {
	return !v.cs.Observed.AppliedAt.IsZero() && len(v.recorded(folder)) > 0
}

// checkpoint is what the writer recorded of the database in folder when it
// stopped the project for a switchover, or "".
func (v *siteView) checkpoint(folder string) string {
	for _, s := range v.recorded(folder) {
		if f, ok := dbreplica.DataFolder(s.Image, s.Volumes); ok && f == folder && s.Checkpoint != "" {
			return s.Checkpoint
		}
	}
	return ""
}

// obstacle is why a service, as it is set up, can have no replica, or "".
func (v *siteView) obstacle(sv Service) dbreplica.Reason {
	if _, why, _ := candidateOf(v.spec, sv); why != "" {
		return why
	}
	args, _, err := serverSettings(sv)
	if err == nil {
		err = writesElsewhere(sv, args)
	}
	return obstacleIn(err)
}

func obstacleIn(err error) dbreplica.Reason {
	var no *noReplicaError
	if errors.As(err, &no) {
		return no.Reason
	}
	return ""
}

// round is one round of a site: of each database that has a record or that the
// compose file names, some at a time.
func (m *ReplicaManager) round(ctx context.Context, id string) {
	v, gone := m.view(id)
	if err := m.cfg.Known(id); err != nil {
		m.leaveAlone(v, err)
		return
	}
	if gone {
		m.removeSite(ctx, id)
		return
	}
	recs := dbreplica.ListSite(m.cfg.DataDir, id)
	folders := map[string]bool{}
	for _, r := range recs.Records {
		folders[r.Folder] = true
	}
	for _, f := range recs.Unreadable {
		folders[f] = true
	}
	known := recs.Err == nil || len(recs.Unreadable) > 0 // the site's folders could be listed
	var bare []dbreplica.Status
	if v.spec != nil {
		for _, sv := range v.spec.Services {
			d, inFolder := databaseOf(sv)
			switch {
			case d.kind == "":
			case !inFolder:
				bare = append(bare, dbreplica.Status{Site: id, Service: sv.Name, State: dbreplica.None, Reason: dbreplica.ReasonNoVolume})
			case !known:
				bare = append(bare, dbreplica.Status{Site: id, Service: sv.Name, State: dbreplica.Waiting, Reason: dbreplica.ReasonUnreadable})
			default:
				folders[d.vol.Folder] = true
			}
		}
	}
	m.setBare(id, bare)
	if !known {
		m.warn(id, "the records of a site's database replicas cannot be read", recs.Err, "site", id)
		return
	}
	m.quiet(id)
	for _, db := range m.databases(id) {
		folders[db.folder] = true
	}
	again := m.retryAsked(id)
	var wg sync.WaitGroup
	for folder := range folders {
		wg.Go(func() {
			select {
			case m.slots <- struct{}{}:
				defer func() { <-m.slots }()
			case <-ctx.Done():
				return
			}
			db, free := m.tryDatabase(id, folder)
			if !free {
				m.endSeedingWithoutUse(v, db)
				again.open.Store(true)
				return // it is seeded, or a handover asks
			}
			if again.asked {
				db.retry = true
				defer func() {
					if db.retry {
						again.open.Store(true)
					}
				}()
			}
			rctx, end := context.WithCancel(ctx)
			m.mu.Lock()
			db.stop = end
			m.mu.Unlock()
			w := &replicaWork{m: m, db: db, view: v}
			w.round(rctx)
			if w.handedOn {
				return // the seeding has it all now, w and rctx too
			}
			if !w.warned && rctx.Err() == nil {
				m.quiet(db.String())
			}
			m.release(db)
		})
	}
	wg.Wait()
	if again.asked && !again.open.Load() && ctx.Err() == nil {
		m.retried(id)
	}
}

// leaveAlone has a site of which this node cannot say yet what its records are
// worth. All that its databases get is a status.
func (m *ReplicaManager) leaveAlone(v *siteView, err error) {
	names := map[string]string{} // by folder
	if v.spec != nil {
		for _, sv := range v.spec.Services {
			if d, ok := databaseOf(sv); ok {
				names[d.vol.Folder] = sv.Name
			}
		}
	}
	recs := dbreplica.ListSite(m.cfg.DataDir, v.id)
	for _, folder := range recs.Unreadable {
		names[folder] = cmp.Or(names[folder], folder)
	}
	for _, r := range recs.Records {
		names[r.Folder] = r.Service
	}
	var bare []dbreplica.Status
	for _, name := range names {
		bare = append(bare, dbreplica.Status{Site: v.id, Service: name, State: dbreplica.Waiting, Reason: dbreplica.ReasonUnreadable})
	}
	m.setBare(v.id, bare)
	if len(bare) > 0 {
		m.warn(v.id, "the database replicas of a site are left as they are for now", err, "site", v.id)
	}
}

// setBare records the databases that have a status only, with the time since
// when each is as it is.
func (m *ReplicaManager) setBare(site string, now []dbreplica.Status) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.siteLocked(site)
	for i, st := range now {
		now[i].Since = time.Now()
		for _, was := range s.bare {
			if was.Service == st.Service && was.State == st.State && was.Reason == st.Reason {
				now[i].Since = was.Since
			}
		}
	}
	s.bare = now
}

// endSeedingWithoutUse ends a seeding whose replica nobody would keep.
func (m *ReplicaManager) endSeedingWithoutUse(v *siteView, db *replicaDB) {
	sv := v.service(db.folder)
	if m.cfg.Handover() || v.off || !v.unread && !wanted(v.cs) ||
		v.spec != nil && (sv == nil || v.obstacle(*sv) != "") {
		m.endWork(db)
	}
}

// endWork ends the round or the seeding that has the database. Each step of
// either is safe to end after, as Sitebin itself may.
func (m *ReplicaManager) endWork(db *replicaDB) {
	m.mu.Lock()
	end := db.stop
	m.mu.Unlock()
	if end != nil {
		end()
	}
}

// release gives the database back at the end of a round or a seeding.
func (m *ReplicaManager) release(db *replicaDB) {
	m.mu.Lock()
	end := db.stop
	db.stop = nil
	m.mu.Unlock()
	end()
	db.lock.Unlock()
}

// removeSite removes all this node has of the databases of a deleted site,
// also the copies that are kept for a while.
func (m *ReplicaManager) removeSite(ctx context.Context, id string) {
	if m.cfg.Handover() {
		return // it can wait, and a switchover cannot
	}
	ctx, end := context.WithCancel(ctx)
	defer end()
	ectx, cancel := context.WithTimeout(ctx, replicaEngineWait)
	defer cancel()
	dbs := m.databases(id)
	for i, db := range dbs {
		db, err := m.takeDatabase(ctx, id, db.folder)
		if err != nil {
			return
		}
		m.mu.Lock()
		db.stop = end
		m.mu.Unlock()
		defer m.release(db)
		db.closeRelay()
		dbs[i] = db
	}
	if err := m.removeContainersOf(ectx, id, ""); err != nil {
		if ctx.Err() == nil {
			m.warn(id, "the database replicas of a deleted site cannot be stopped and stay for now", err, "site", id)
		}
		return
	}
	defer dbreplica.LockCopies(id)()
	if err := dbreplica.RemoveSite(m.cfg.DataDir, id); err != nil {
		m.warn(id, "the database replicas of a deleted site cannot be removed", err, "site", id)
		return
	}
	m.quiet(id)
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.at[id]; s != nil {
		for _, db := range dbs {
			delete(s.dbs, db.folder)
		}
		s.bare, s.note = nil, nil
	}
}

// replicaWork is one database in the hands of whoever holds its lock: a round,
// a seeding, or the check of a handover.
type replicaWork struct {
	m    *ReplicaManager
	db   *replicaDB
	view *siteView
	sv   *Service // the database's service; nil when there is none, or it is not known
	// rec is the record as it is on disk.
	rec dbreplica.Record
	// checking is set by CheckCheckpoints, which alone may change what a
	// promotion starts from while a handover is under way.
	checking bool
	// handedOn says that a seeding has the lock now.
	handedOn bool
	warned   bool // something went wrong
}

// warn logs what goes wrong with the database, once until it goes well.
func (w *replicaWork) warn(msg string, err error) {
	w.warned = true
	w.m.warn(w.db.String(), msg, err, "site", w.db.site, "folder", w.db.folder)
}

// warnAgain is how often warnCode says the same.
const warnAgain = time.Hour

// warnCode logs what goes wrong every few seconds with rounds in between in
// which all is well, by MySQL's number: the same once in warnAgain.
func (w *replicaWork) warnCode(msg string, err sqlError) {
	about := fmt.Sprint(msg, err.Code)
	if at, was := w.db.said[about]; was && time.Since(at) < warnAgain {
		return
	}
	if w.db.said == nil {
		w.db.said = map[string]time.Time{}
	}
	w.db.said[about] = time.Now()
	slog.Warn("containers: "+msg, "site", w.db.site, "folder", w.db.folder, "err", err)
}

var errHandover = errors.New("a switchover to this node is under way")

// round is a round of one database. It holds the lock.
func (w *replicaWork) round(ctx context.Context) {
	w.sv = w.view.service(w.db.folder)
	switch found, err := w.load(); {
	case err != nil:
		if !w.startOver(ctx, err) {
			w.show(dbreplica.Status{State: dbreplica.Waiting, Reason: dbreplica.ReasonUnreadable})
			w.db.retry = false // there is nothing to try
			return
		}
	case !found:
		if w.sv == nil || !w.view.hasRun(w.db.folder) || w.m.cfg.Handover() {
			w.db.retry = false
			w.forget()
			return
		}
		w.rec = dbreplica.Record{Folder: w.db.folder, Service: w.sv.Name}
		w.set(dbreplica.Waiting, dbreplica.ReasonNoCopy)
	case !w.db.saved:
		if w.write(w.rec) == nil && w.rec.Exclude {
			// Now the files may go, which nobody may have asked for yet.
			if here, err := w.m.folderHere(path.Join("sites", w.db.site, "files"), w.db.folder); here && err == nil {
				w.recheck()
			}
		}
	}
	if !w.db.saved || w.takeNote() != nil || w.db.retry && w.startAnew() != nil {
		return
	}
	if w.rec.Use != dbreplica.UseReplica && w.rec.Old != "" && (w.db.out == nil || !w.db.out.stopped) && !w.m.cfg.Handover() {
		// Its container goes before anything else is done, and the record says why
		// it is out of use only until then.
		if w.m.copies.tidy(ctx, w); !w.db.saved || ctx.Err() != nil {
			return
		}
		if w.rec.Old != "" && (w.db.out == nil || !w.db.out.stopped) {
			if !w.rec.Files && w.rec.Reason != dbreplica.ReasonEmpty {
				w.recheck()
			}
			return
		}
	}
	if w.rec.Use == dbreplica.UseReplica {
		w.follow(ctx)
	} else {
		w.files(ctx)
	}
	if w.handedOn || w.rec.Folder == "" {
		return
	}
	if w.db.saved && ctx.Err() == nil && !w.m.cfg.Handover() {
		w.m.copies.tidy(ctx, w)
	}
	w.showRecord() // how far behind it is changes without the record
}

// load reads the record.
func (w *replicaWork) load() (found bool, err error) {
	rec, found, err := dbreplica.Load(w.m.cfg.DataDir, w.db.site, w.db.folder)
	if err != nil {
		w.warn("the record of a database's replica cannot be read; the database stays as it is", err)
		return false, err
	}
	if found {
		w.rec = rec
		w.showRecord()
	}
	return found, nil
}

// save changes the record. After an error the round is over for this database:
// nothing that builds on the change may be done, and no copy may be removed.
func (w *replicaWork) save(change func(*dbreplica.Record)) error {
	now := w.rec
	now.EventsOff = slices.Clone(now.EventsOff)
	change(&now)
	if w.db.upToDate.After(now.LastSeen) {
		now.LastSeen = w.db.upToDate.UTC().Truncate(time.Second)
	}
	was := w.rec
	was.LastSeen = now.LastSeen
	if w.db.saved && reflect.DeepEqual(was, now) && now.LastSeen.Sub(w.rec.LastSeen) < seenEvery {
		return nil
	}
	if !w.checking && w.m.cfg.Handover() && (now.Use != w.rec.Use || now.Exclude != w.rec.Exclude || now.Data != w.rec.Data) {
		return errHandover
	}
	if now.Use != dbreplica.UseReplica && !now.Files && now.Reason != dbreplica.ReasonEmpty {
		now.State, now.Reason = dbreplica.Waiting, dbreplica.ReasonNoCopy // whatever the replica to come does
	}
	stopped := func(r dbreplica.Record) bool { return r.Reason == dbreplica.ReasonStopped }
	if now.State != w.rec.State || stopped(now) != stopped(w.rec) || now.Since.IsZero() {
		now.Since = time.Now().UTC().Truncate(time.Second)
	}
	return w.write(now)
}

// write saves now as the record.
func (w *replicaWork) write(now dbreplica.Record) error {
	replaced, err := w.m.record(w.m.cfg.DataDir, w.db.site, now)
	w.db.saved = err == nil
	if replaced {
		if now.Exclude != w.rec.Exclude {
			w.db.asked = time.Time{} // that was for the other choice
		}
		if now.Exclude && !w.rec.Exclude {
			// Every report until now is of files that may go from here on.
			w.m.mu.Lock()
			w.db.noted = w.m.noteSeq
			w.m.mu.Unlock()
			w.db.empty = false
		}
		if now.State != w.rec.State || now.Reason != w.rec.Reason {
			slog.Info("containers: a database's replica", "site", w.db.site, "service", now.Service, "state", now.State, "reason", now.Reason)
		}
		w.rec = now
		w.showRecord()
	}
	if err != nil {
		w.warn("the record of a database's replica could not be saved; it is tried again", err)
		w.m.roundSoon(w.db.site)
	}
	return err
}

// set changes the state, and nothing else.
func (w *replicaWork) set(state dbreplica.State, reason dbreplica.Reason) error {
	return w.save(func(r *dbreplica.Record) { r.State, r.Reason = state, reason })
}

// showRecord makes the record the database's status.
func (w *replicaWork) showRecord() {
	st := dbreplica.Status{Service: w.rec.Service, State: w.rec.State, Reason: w.rec.Reason, Since: w.rec.Since}
	if w.rec.Use != dbreplica.UseReplica && !w.rec.Files && w.rec.Reason != dbreplica.ReasonEmpty {
		st.State, st.Reason = dbreplica.Waiting, dbreplica.ReasonNoCopy // also in a record that says otherwise
	}
	if st.Reason == dbreplica.ReasonMemoryLimit {
		st.LimitMB = w.rec.LimitMB
	}
	if w.db.aside == nil {
		if names, err := dbreplica.ListAside(w.m.cfg.DataDir, w.db.site, w.db.folder); err == nil {
			all := strings.Join(names, ", ")
			w.db.aside = &all
		}
	}
	if w.db.aside != nil {
		st.Aside = *w.db.aside
	}
	switch {
	case st.State != dbreplica.Replicating:
	case len(w.db.marks) > 0:
		st.Behind = time.Since(w.db.marks[0].at)
	case w.db.lags:
		// Marks cannot be made. After a restart its record knows when it last had
		// everything, or since when it is as it is.
		at := w.db.upToDate
		for _, or := range []time.Time{w.rec.LastSeen, w.rec.Since} {
			if at.IsZero() {
				at = or
			}
		}
		st.Behind = max(time.Since(at), 0)
	}
	w.show(st)
}

func (w *replicaWork) show(st dbreplica.Status) {
	m := w.m
	m.mu.Lock()
	defer m.mu.Unlock()
	st.Site = w.db.site
	if st.Service == "" { // its record cannot be read
		st.Service = w.db.folder
		if w.sv != nil {
			st.Service = w.sv.Name
		}
	}
	if st.Since.IsZero() {
		st.Since = time.Now()
		if was := w.db.status; was.State == st.State && was.Reason == st.Reason {
			st.Since = was.Since
		}
	}
	w.db.status = st
}

// forget drops a database that has no record any more.
func (w *replicaWork) forget() {
	w.db.closeRelay()
	w.rec = dbreplica.Record{}
	w.m.mu.Lock()
	defer w.m.mu.Unlock()
	if w.m.hasLocked(w.db) {
		delete(w.m.at[w.db.site].dbs, w.db.folder)
	}
}

// takeNote acts on the newest report of a complete copy of the site's files.
// It sets Files, and nothing else.
func (w *replicaWork) takeNote() error {
	w.m.mu.Lock()
	note := w.m.siteLocked(w.db.site).note
	w.m.mu.Unlock()
	folder := w.db.folder
	if note == nil || note.seq <= w.db.noted {
		return nil
	}
	var err error
	switch {
	case w.rec.Exclude:
		// Late, from before the files were let go.
	case slices.Contains(note.LeftOut, folder):
		w.db.asked = time.Time{} // late, from before they were wanted
	case slices.Contains(note.Folders, folder):
		here, herr := w.m.folderHere(path.Join("sites", w.db.site, "files"), folder)
		if herr != nil || !here {
			w.db.asked = time.Time{} // it went meanwhile
			break
		}
		w.db.empty = false
		err = w.save(func(r *dbreplica.Record) {
			if r.Files = true; r.Use != dbreplica.UseReplica && (r.Reason == dbreplica.ReasonEmpty || r.Reason == dbreplica.ReasonNoCopy) {
				r.State, r.Reason = dbreplica.None, ""
			}
		})
	case w.rec.Use == dbreplica.UseReplica:
		w.db.empty = true
	default:
		w.db.empty = true
		err = w.save(func(r *dbreplica.Record) { r.Files, r.State, r.Reason = false, dbreplica.None, dbreplica.ReasonEmpty })
	}
	if err == nil {
		w.db.noted = note.seq
	}
	return err
}

// stillSeeding is for a seeding, to be called every few seconds: it has the
// lock, so nobody else can act on a report that comes meanwhile, and a node
// whose files are complete must not say for hours that it has no copy.
func (w *replicaWork) stillSeeding() error {
	if err := w.takeNote(); err != nil || w.rec.Use == dbreplica.UseReplica {
		return err // a broken replica stays broken until the new one is there
	}
	return w.set(dbreplica.Seeding, "")
}

// recheck asks for another copy of the site's files, whose report says whether
// they are here, unless one that was asked for since the record's last choice
// is still to come. It may be called in each round. A switchover ends when
// anything is queued, so none is asked for while one is under way.
func (w *replicaWork) recheck() {
	if w.m.cfg.Handover() && !w.checking || !w.db.asked.IsZero() && time.Since(w.db.asked) < askAgain {
		return
	}
	w.db.asked = time.Now()
	w.m.cfg.Recheck(w.db.site)
}

// limits are what the database's container may use, and whether they are known.
func (w *replicaWork) limits() (ext.ContainerLimits, bool) {
	if w.sv == nil {
		return ext.ContainerLimits{}, false
	}
	return w.view.limits.For(w.view.cs.Limits, w.sv.Name), w.view.limits.Known()
}

// outOfMemory reports whether the kernel ended the replica's server at a
// memory limit that has not been raised since. The first round that knows of a
// higher one forgets it.
func (w *replicaWork) outOfMemory() (is bool, err error) {
	if w.rec.LimitMB == 0 {
		return false, nil
	}
	if lim, known := w.limits(); !known || lim.MemoryMB <= w.rec.LimitMB {
		return true, nil
	}
	return false, w.save(func(r *dbreplica.Record) { r.LimitMB = 0 })
}

// files is the round of a database whose copy in use is the site's files.
func (w *replicaWork) files(ctx context.Context) {
	v := w.view
	if !w.rec.Files && w.rec.Reason != dbreplica.ReasonEmpty {
		w.recheck()
	}
	none := func(why dbreplica.Reason) { w.set(dbreplica.None, why) }
	empty := !w.rec.Files && w.rec.Reason == dbreplica.ReasonEmpty
	switch {
	case v.off:
		// Switching them on again begins anew.
		w.db.hold, w.db.later = seedHold{}, 0
		w.save(func(r *dbreplica.Record) {
			r.LimitMB, r.Seeds, r.Again, r.SeedsOf = 0, 0, time.Time{}, ""
			if !empty {
				r.State, r.Reason = dbreplica.None, dbreplica.ReasonOff
			}
		})
		return
	case v.unread, w.m.cfg.Handover():
		return
	case w.sv == nil && (!v.cs.Container || v.spec != nil):
		w.removeRecord()
		return
	case empty:
		return // the next copy that has something in the folder says so
	case w.sv == nil: // the compose file cannot be read
		if !wanted(v.cs) || !runs(v.cs.Observed) {
			none(dbreplica.ReasonStopped)
		}
		return
	}
	if w.rec.Service != w.sv.Name && w.save(func(r *dbreplica.Record) { r.Service = w.sv.Name }) != nil {
		return
	}
	if why := v.obstacle(*w.sv); why != "" {
		none(why)
		return
	}
	if !wanted(v.cs) || !runs(v.cs.Observed) {
		none(dbreplica.ReasonStopped)
		return
	}
	if why, err := w.m.otherFileSystem(w.db.site, w.db.folder); why != "" || err != nil {
		if err == nil {
			none(why)
		}
		return
	}
	if out, err := w.outOfMemory(); out || err != nil {
		if out {
			none(dbreplica.ReasonMemoryLimit)
		}
		return
	}
	if why := w.m.askWriter(ctx, w.db.site, w.sv.Name); why != "" {
		if ctx.Err() == nil {
			none(why)
		}
		return
	}
	w.beginSeeding(ctx)
}

// removeRecord removes the record of a folder that is no database's any more:
// the files are the site's like any others. It stays while it says that
// something is missing here, or that a copy is still to be put away.
func (w *replicaWork) removeRecord() {
	if !w.rec.Files && w.rec.Reason != dbreplica.ReasonEmpty || w.rec.Old != "" {
		return
	}
	if err := dbreplica.RemoveRecord(w.m.cfg.DataDir, w.db.site, w.db.folder); err != nil {
		w.warn("the record of a folder that is no database's any more cannot be removed", err)
		return
	}
	w.forget()
}

// otherFileSystem says whether the replicas' data is on another file system
// than the site's files. A promotion renames it into place.
func (m *ReplicaManager) otherFileSystem(site, folder string) (dbreplica.Reason, error) {
	root, err := os.OpenRoot(m.cfg.DataDir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	files := path.Join("sites", site, "files")
	from := path.Join(files, folder)
	if _, err := root.Lstat(from); errors.Is(err, fs.ErrNotExist) {
		from = files
	}
	if err := root.Mkdir(dbreplica.Dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", err
	}
	if err := m.rename(root, from, path.Join(dbreplica.Dir, site)); errors.Is(err, syscall.EXDEV) {
		return dbreplica.ReasonOtherFileSystem, nil
	}
	return "", nil // whoever moves something meets every other error again
}

// askWriter asks the writer for a way to the database, and answers why there
// is none, or "".
func (m *ReplicaManager) askWriter(ctx context.Context, site, service string) dbreplica.Reason {
	ctx, cancel := context.WithTimeout(ctx, relayDial)
	defer cancel()
	c, _, err := m.cfg.Dial(ctx, site, service, dbreplica.StreamChecks)
	if err != nil {
		return dbreplica.ReasonOf(err)
	}
	c.Close()
	return ""
}

// beginSeeding hands the database, lock and all, to a seeding, unless another
// one runs on this node.
func (w *replicaWork) beginSeeding(ctx context.Context) {
	m, db := w.m, w.db
	if m.cfg.Handover() || !m.copies.ready(ctx, w) {
		return
	}
	select {
	case m.seeding <- struct{}{}:
	default:
		if w.rec.Use != dbreplica.UseReplica {
			w.set(dbreplica.Seeding, "") // its turn comes
		}
		return
	}
	w.handedOn = m.spawn(func() {
		before := w.rec
		m.copies.seed(ctx, w) // the round's, which goes on until release
		if w.rec.Data != before.Data {
			db.followNoMore() // what was known is of the one before
		}
		changed := !reflect.DeepEqual(before, w.rec)
		<-m.seeding
		m.release(db)
		if changed {
			m.Kick(db.site)
		}
	})
	if !w.handedOn {
		<-m.seeding
	}
}

// relayTo makes the way of one replica to its primary. A round follows at once
// when the replica's own connection begins, which may be to another server
// than before, and when it ends: its container may have.
func (m *ReplicaManager) relayTo(site, service string) func(context.Context, dbreplica.StreamUse) (net.Conn, string, error) {
	return func(ctx context.Context, use dbreplica.StreamUse) (net.Conn, string, error) {
		c, server, err := m.cfg.Dial(ctx, site, service, use)
		if err != nil || use != dbreplica.StreamReplication {
			return c, server, err
		}
		m.Kick(site)
		return &endingConn{Conn: c, end: sync.OnceFunc(func() { m.Kick(site) })}, server, nil
	}
}

// endingConn calls end when it is closed.
type endingConn struct {
	net.Conn
	end func()
}

func (c *endingConn) CloseWrite() error { return closeWrite(c.Conn) }

func (c *endingConn) Close() error {
	defer c.end()
	return c.Conn.Close()
}

// replicaRelay is the relay of one database, and what it was made for.
type replicaRelay struct {
	*relay
	name, service, ip string
	stop              context.CancelFunc
}

func (db *replicaDB) closeRelay() {
	if db.relay != nil {
		db.relay.stop()
		db.relay.wait()
		db.relay = nil
	}
}

func (db *replicaDB) String() string { return fmt.Sprintf("%s/%s", db.site, db.folder) }
