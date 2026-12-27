//go:build ee

package containers

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/dbexec"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/store"
)

// A new writer's databases.
//
// A follower's copy of a database lies beside the site's files: in a replica of
// its own, which only its record leads to. When the node becomes the writer, the
// replica has to be the database of its site before the project starts, and a
// project whose database is not here must not start at all: MySQL makes an empty
// one, and the app would go on with that. Two rules hold it together:
//
//   - apply starts nothing of a site while there is any record of its databases
//     (mayStart). It has no exception, so it needs no care;
//   - what ends a record is the round of takeOvers alone, or an operator's
//     command: when the database is in its place, or when nothing is missing.
//
// A record that names no complete copy stays, and the site waits for a person:
// `sitebin cluster replica forget` or `use`. A project without a record starts as
// before, also on an empty folder: its owner emptied it, or it never ran.
//
// The steps of a take-over are in the order that a crash after any of them, and
// the same round again, ends as if there had been none. Until the last one the
// complete copy is at one of two places, and the record names it.

const (
	// takeOverWithin bounds one try, with the wait for what the replica received
	// (receivedWithin), and takeOverSlots is how many sites do more than wait at
	// a time.
	takeOverWithin = 75 * time.Minute
	takeOverSlots  = 8
	// placeTries is how often another name is tried for what stands in the way.
	placeTries = 5

	takingOverMessage = "the database is being taken over from its replica"
)

// The kinds of an epoch, as cluster's history has them, that matter here.
const (
	epochSwitchover = "switchover" // planned: the node had everything
	epochPromote    = "promote"
	epochRestore    = "restore"
	epochResume     = "resume" // the writer goes on as such
)

// epoch is the epoch now and how it began, 0 while that is not known.
func (m *Manager) epoch() (epoch uint64, kind string) {
	if m.cfg.Epoch == nil {
		return 0, ""
	}
	return m.cfg.Epoch()
}

// mayStart is the first thing apply asks, under the site's lock: may this
// project's databases start on what is in the site's files? If not, why is for
// the project's owner. After an error nobody knows, so it may not.
func (m *Manager) mayStart(cs ext.ContainerSite) (ok bool, why string, err error) {
	if m.cfg.Node == "" {
		return true, "", nil
	}
	id := cs.ViewID
	if known := m.cfg.Known; known != nil {
		if err := known(id); err != nil {
			return false, "", err
		}
	}
	recs := dbreplica.ListSite(m.dataDir, id)
	if recs.Err != nil {
		return false, "", recs.Err
	}
	if len(recs.Records) > 0 {
		why, err := m.heldFor(id, recs.Records)
		return false, why, err
	}
	if asked, err := dbreplica.ListUses(m.dataDir, id); err != nil {
		return false, "", err
	} else if len(asked) > 0 {
		return false, useMessage, nil
	}
	looked, _, err := dbreplica.LoadChecked(m.dataDir)
	if err != nil {
		return false, "", err
	}
	siteStarted, err := dbreplica.SiteStarted(m.dataDir, id)
	if err != nil {
		return false, "", err
	}
	if !cs.Observed.AppliedAt.IsZero() && !siteStarted {
		here, open := looked.Open[id]
		if open {
			if why, err = m.notHere(cs, here); err != nil || why != "" {
				return false, why, err
			}
		} else if why, err = m.lacks(cs, looked.Epoch); err != nil || why != "" {
			return false, why, err
		}
		if open {
			// From now on what is missing is what the owner removed.
			if err := dbreplica.SetSiteStarted(m.dataDir, id); err != nil {
				return false, "", err
			}
		}
	}
	why, err = m.releasePlaces(cs, siteStarted)
	return err == nil && why == "", why, err
}

// heldFor is why a site with records does not start.
func (m *Manager) heldFor(id string, recs []dbreplica.Record) (string, error) {
	held, err := dbreplica.Held(m.dataDir, id)
	if err != nil {
		return "", err
	}
	for _, h := range held {
		if h.Reason == dbreplica.ReasonTakingOver {
			continue
		}
		if i := slices.IndexFunc(recs, func(r dbreplica.Record) bool { return r.Folder == h.Folder }); i >= 0 {
			if placed, err := m.placed(id, recs[i]); err != nil {
				return "", err
			} else if placed {
				continue // the last step is left
			}
		}
		return heldMessage(h.Folder, h.Reason), nil
	}
	return takingOverMessage, nil
}

func heldMessage(folder string, why dbreplica.Reason) string {
	return fmt.Sprintf("the database in %s cannot start here: %s", folder, why.Text())
}

// notHere is why a site does not start whose databases were not known when an
// emergency made this node the writer. here are the folders that were not empty
// then. It starts once its services name a database, and each that they name was
// here.
func (m *Manager) notHere(cs ext.ContainerSite, here []string) (why string, err error) {
	services := cs.Observed.Services
	if len(services) == 0 {
		if cs.ComposeErr != "" {
			return cs.ComposeErr, nil
		}
		spec, err := Parse(cs.Compose)
		if err != nil {
			return err.Error(), nil
		}
		services = describe(spec, nil)
	}
	folders := databaseFolders(services)
	if len(folders) == 0 {
		return "this node does not know which databases the project had, and its compose file names none", nil
	}
	for _, folder := range slices.Sorted(maps.Keys(folders)) {
		if slices.Contains(here, folder) {
			continue
		}
		if started, err := dbreplica.Started(m.dataDir, cs.ViewID, folder); err != nil {
			return "", err
		} else if !started {
			return fmt.Sprintf("the database in %s was not on this node when it became the cluster's writer", folder), nil
		}
	}
	return "", nil
}

// lacks is why a site does not start of whose databases nothing is here, though
// they have run. Only a node that an emergency made the writer can lack one that
// no record speaks of, and only while nobody has looked for them (looked is the
// epoch of the last look): then it notes that down itself, so that an operator can
// decide. Any other folder with nothing in it is as its owner left it.
func (m *Manager) lacks(cs ext.ContainerSite, looked uint64) (why string, err error) {
	epoch, kind := m.epoch()
	if epoch == 0 || epoch == looked || kind != epochPromote && kind != epochRestore {
		return "", nil
	}
	id := cs.ViewID
	folders := foldersThatRan(cs)
	for _, folder := range slices.Sorted(maps.Keys(folders)) {
		started, err := dbreplica.Started(m.dataDir, id, folder)
		if err != nil {
			return "", err
		}
		nothing, err := nothingIn(siteFiles(m.dataDir, id), folder)
		if err != nil {
			return "", err
		}
		if started || !nothing || m.dumpWaits(cs, folder) {
			continue
		}
		if err := m.noteNoCopy(id, folder, folders[folder]); err != nil {
			return "", err
		}
		slog.Warn("containers: a project does not start: this node, which an emergency made the cluster's writer, has nothing of its database; `sitebin cluster replica forget` starts it with an empty one",
			"site", id, "service", folders[folder], "folder", folder)
		why = heldMessage(folder, dbreplica.ReasonNoCopy)
	}
	return why, nil
}

// noteNoCopy records that this node has no copy of a database.
func (m *Manager) noteNoCopy(id, folder, service string) error {
	defer dbreplica.LockCopies(id)()
	if _, there, err := dbreplica.Load(m.dataDir, id, folder); there || err != nil {
		return err
	}
	_, err := dbreplica.Save(m.dataDir, id, dbreplica.Record{Folder: folder, Service: service,
		State: dbreplica.None, Reason: dbreplica.ReasonNoCopy, Since: m.now().UTC()})
	return err
}

// releasePlaces gives back the empty files in the places of a site's databases,
// so that the project can start: a take-over or a command that was cut left them,
// or its owner made them.
//
// A place that was kept when this node left the cluster it was in before
// (dbreplica.NotHereDir) is different: its database is not here, which is why
// the site does not start until an operator decides. Unless the database was
// noted as started since, or a dump of it waits.
func (m *Manager) releasePlaces(cs ext.ContainerSite, siteStarted bool) (why string, err error) {
	if cs.ComposeErr != "" {
		return "", nil
	}
	spec, err := Parse(cs.Compose)
	if err != nil {
		return "", nil // nothing starts
	}
	folders := databaseFolders(describe(spec, nil))
	for _, folder := range slices.Sorted(maps.Keys(folders)) {
		notHere, err := dbreplica.NotHere(m.dataDir, cs.ViewID, folder)
		if err != nil {
			return "", err
		}
		if m.standing(cs.ViewID, folder) != standsEmptyFile {
			continue
		}
		started, err := dbreplica.Started(m.dataDir, cs.ViewID, folder)
		if err != nil {
			return "", err
		}
		if notHere && !started && !siteStarted && !m.dumpWaits(cs, folder) {
			if err := m.noteNoCopy(cs.ViewID, folder, folders[folder]); err != nil {
				return "", err
			}
			why = heldMessage(folder, dbreplica.ReasonNoCopy)
			continue
		}
		if err := store.ReleaseVolumeAt(m.dataDir, cs.ViewID, folder); err != nil {
			return "", err
		}
		if notHere {
			if err := dbreplica.DropNotHere(m.dataDir, cs.ViewID, folder); err != nil {
				return "", err
			}
		}
	}
	return why, nil
}

// databaseFolders are the folders with a database of recorded services, each with
// the name of its service.
func databaseFolders(services []ext.ContainerService) map[string]string {
	out := map[string]string{}
	for _, s := range services {
		if folder, ok := dbreplica.DataFolder(s.Image, s.Volumes); ok && out[folder] == "" {
			out[folder] = s.Name
		}
	}
	return out
}

// foldersThatRan are databaseFolders of what a project ran with. An older version
// may have lost that; then it is what its compose file has. That file also knows
// of a database whose folder only its environment names.
func foldersThatRan(cs ext.ContainerSite) map[string]string {
	ran := cs.Observed.Services
	out := databaseFolders(ran)
	spec, err := Parse(cs.Compose)
	if cs.ComposeErr != "" || err != nil {
		return out
	}
	for _, sv := range spec.Services {
		d, ok := databaseOf(sv)
		if !ok || out[d.vol.Folder] != "" {
			continue
		}
		if len(ran) == 0 || slices.ContainsFunc(ran, func(s ext.ContainerService) bool {
			return slices.ContainsFunc(s.Volumes, func(v string) bool { return strings.HasPrefix(v, d.vol.Folder+":") })
		}) {
			out[d.vol.Folder] = sv.Name
		}
	}
	return out
}

// dumpWaits reports whether a dump of a backup surely waits for the database in
// folder: its next start makes the database from that.
func (m *Manager) dumpWaits(cs ext.ContainerSite, folder string) bool {
	dumps, _, err := m.waitingDumps(cs.ViewID)
	if err != nil {
		return false
	}
	spec, err := Parse(cs.Compose)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(dumps, func(p ext.PendingDatabase) bool {
		return databaseFolders(describe(spec, nil))[folder] == p.Service
	})
}

// holdStart records why a project does not start, once, and that it is to be
// asked again.
func (m *Manager) holdStart(cs ext.ContainerSite, why string) {
	id, obs := cs.ViewID, cs.Observed
	m.mu.Lock()
	m.retryAt[id] = m.now().Add(retryAfter)
	m.mu.Unlock()
	if obs.Status == store.ContainerStarting && obs.Message == why && obs.AppliedHash == "" {
		return
	}
	slog.Info("containers: a project does not start yet", "site", id, "owner", cs.Owner, "reason", why)
	obs.Status, obs.Message, obs.AppliedHash = store.ContainerStarting, why, ""
	obs.Services = stateless(obs.Services, "")
	m.report(id, obs)
}

// ---- what lies where ----

// standing is what is at the place of a database in the site's files.
type standing int

const (
	standsNothing standing = iota
	standsEmptyFile
	standsFile
	standsFolder
	standsUnknown // it cannot be read, or is something else
)

func (m *Manager) standing(id, folder string) standing {
	return standingAt(siteFiles(m.dataDir, id), folder)
}

func standingAt(dir, name string) standing {
	root, err := os.OpenRoot(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return standsNothing
	} else if err != nil {
		return standsUnknown
	}
	defer root.Close()
	fi, err := root.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return standsNothing
	case err != nil:
		return standsUnknown
	case fi.IsDir():
		return standsFolder
	case fi.Mode().IsRegular() && fi.Size() == 0:
		return standsEmptyFile
	case fi.Mode().IsRegular():
		return standsFile
	}
	return standsUnknown
}

// inPlace reports whether the site's folder has the data of a MySQL server.
func (m *Manager) inPlace(id, folder string) bool {
	return m.standing(id, folder) == standsFolder && standingAt(siteFiles(m.dataDir, id), folder+"/mysql.ibd") == standsFile
}

// placed reports whether the replica of a record is in the site's files by the
// take-over that the record says has begun: it is no longer beside it, and a
// database is there. Of another epoch's take-over nobody can say what happened
// since, but for the one before a writer that went on as such, by the words that
// the folder has.
func (m *Manager) placed(id string, r dbreplica.Record) (bool, error) {
	epoch, kind := m.epoch()
	if r.Use != dbreplica.UseReplica || r.Taking == 0 {
		return false, nil
	}
	if r.Taking != epoch {
		if _, _, same, err := takenOver(m.dataDir, id, r.Folder); err != nil || !same || kind != epochResume || r.Taking+1 != epoch {
			return false, err
		}
	}
	switch standingAt(m.copiesDir(id, r.Folder), r.Data) {
	case standsNothing, standsEmptyFile:
		return m.inPlace(id, r.Folder), nil
	case standsUnknown:
		return false, fmt.Errorf("what is at %s cannot be read", dbreplica.DataPath(id, r.Folder, r.Data))
	}
	return false, nil
}

func (m *Manager) copiesDir(id, folder string) string {
	return path.Join(m.dataDir, dbreplica.Dir, id, folder)
}

// errAFile ends nothingIn's walk.
var errAFile = errors.New("a file that is not empty")

// nothingIn reports whether a folder of a site has no file that is not empty: it
// is missing, or has folders only, or is an empty file that keeps the place.
func nothingIn(files, folder string) (bool, error) {
	switch standingAt(files, folder) {
	case standsNothing, standsEmptyFile:
		return true, nil
	case standsFile:
		return false, nil
	case standsUnknown:
		return false, fmt.Errorf("the folder %s cannot be read", folder)
	}
	root, err := os.OpenRoot(files)
	if err != nil {
		return false, err
	}
	defer root.Close()
	err = fsx.Walk(root, folder, func(_ string, fi fs.FileInfo, _ func() (string, error)) error {
		if fi.Mode().IsRegular() && fi.Size() > 0 {
			return errAFile
		}
		return nil
	})
	switch {
	case errors.Is(err, errAFile):
		return false, nil
	case errors.Is(err, fs.ErrNotExist):
		return true, nil
	}
	return err == nil, err
}

// ---- the round ----

// takeOvers makes this node's replicas the databases of their sites, and ends the
// records that hold a site back for nothing: a goroutine for each site that has
// one, whatever its project's state. Run starts it before its first full scan and
// then every minute. It does nothing while the cluster's epoch is not known.
func (m *Manager) takeOvers(ctx context.Context) {
	if m.cfg.Node == "" || m.halted() {
		return
	}
	epoch, _ := m.epoch()
	if epoch == 0 {
		return
	}
	all, err := dbreplica.List(m.dataDir)
	if err != nil {
		slog.Error("containers: list the databases that are to be taken over", "err", err)
	}
	sites := map[string]bool{}
	for site, s := range all {
		asked, err := dbreplica.ListUses(m.dataDir, site)
		if len(s.Records)+len(s.Unreadable)+len(asked) > 0 || s.Err != nil || err != nil {
			sites[site] = true
		}
	}
	// A writer has no replicas of its own: what runs is taken over, or was left.
	if list, err := m.eng.ContainerList(ctx, labelReplica+"=true"); err == nil {
		for _, c := range list {
			if m.ownReplica(c.Labels) && dbreplica.ValidSite(c.Labels[labelSite]) {
				sites[c.Labels[labelSite]] = true
			}
		}
	}
	m.markAgain(epoch, sites)
	for _, site := range slices.Sorted(maps.Keys(sites)) {
		m.mu.Lock()
		at := m.takes.at[site]
		m.takes.at[site] = true
		m.mu.Unlock()
		if at {
			continue // it is at work
		}
		go func() {
			err := m.takeOver(ctx, site)
			m.mu.Lock()
			delete(m.takes.at, site)
			m.mu.Unlock()
			if err == nil {
				m.saidOver(site)
			} else if !errors.Is(err, context.Canceled) && m.saysNew(site, err.Error()) {
				slog.Error("containers: the take-over of a site's databases does not go on; it is tried again every minute", "site", site, "err", err)
			}
		}()
	}
}

func (m *Manager) ownReplica(labels map[string]string) bool {
	return labels[labelReplica] == "true" && labels[labelNode] == m.cfg.Node
}

// saysNew reports whether line is another one than the last that was logged about
// something, which goes on until saidOver.
func (m *Manager) saysNew(about, line string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.takes.said[about] == line {
		return false
	}
	m.takes.said[about] = line
	return true
}

func (m *Manager) saidOver(about string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.takes.said, about)
}

// markAgain has the followers told, once in this process, of the sites whose
// databases were taken over in this epoch: the last process may have ended before
// it did.
func (m *Manager) markAgain(epoch uint64, waiting map[string]bool) {
	m.mu.Lock()
	done := m.takes.marked
	m.takes.marked = true
	m.mu.Unlock()
	if done || m.cfg.MarkReady == nil {
		return
	}
	from, err := dbreplica.FromReplica(m.dataDir)
	if err != nil {
		slog.Warn("containers: read which databases were taken over", "err", err)
		return
	}
	marked := map[string]bool{}
	for _, at := range slices.Sorted(maps.Keys(from)) {
		if site, _, _ := strings.Cut(at, "/"); from[at] == epoch && !waiting[site] && !marked[site] {
			marked[site] = true
			m.cfg.MarkReady(site)
		}
	}
}

// takeOverState is what this process remembers of the take-overs, under mu.
type takeOverState struct {
	slots chan struct{}
	// at are the sites that a goroutine is at. A scan passes over them, as over
	// one whose apply runs; such an apply itself is waited for.
	at     map[string]bool
	said   map[string]string
	waits  map[string]*serverWait // for the servers of replicas, by their data and the epoch
	marked bool
	// askedAt is when the server of a database was last asked something that it is
	// asked once an hour.
	askedAt map[string]time.Time
	// step is called after each step of a take-over that worked. An error of it
	// ends the try, as a crash would there. Only a test sets it.
	step func(what string) error
}

func newTakeOverState() takeOverState {
	return takeOverState{slots: make(chan struct{}, takeOverSlots), at: map[string]bool{}, said: map[string]string{}, waits: map[string]*serverWait{}, askedAt: map[string]time.Time{}}
}

// taking is one try at a site.
type taking struct {
	m     *Manager
	r     *ReplicaManager // for what it knows of a replica's containers; it does not run
	site  string
	cs    ext.ContainerSite
	spec  *Spec // nil when the compose file does not tell
	epoch uint64
	kind  string
	slot  bool
}

// takeOver goes over the records of one site, as an apply does: under the site's
// lock, and Stop and Suspend end it. After an error, or when it is ended, the next
// one goes on from the disk.
func (m *Manager) takeOver(ctx context.Context, site string) error {
	epoch, kind := m.epoch()
	if epoch == 0 {
		return nil
	}
	l := m.siteLock(site)
	if err := l.lockCtx(ctx); err != nil {
		return err
	}
	defer l.Unlock()
	ctx, done, ok := m.beginApply(ctx, site, takeOverWithin)
	if !ok {
		return nil
	}
	defer done()
	t := &taking{m: m, r: m.replicaTools(), site: site, epoch: epoch, kind: kind}
	defer t.rest()

	cs, err := m.sites.ContainerSite(site)
	if errors.Is(err, ext.ErrSiteGone) || err == nil && cs.Deleted {
		return t.gone(ctx)
	}
	if err != nil {
		return err
	}
	if known := m.cfg.Known; known != nil {
		if err := known(site); err != nil {
			return err
		}
	}
	t.cs = cs
	if cs.ComposeErr == "" {
		t.spec, _ = Parse(cs.Compose)
	}
	// Before anything else, and without a place in the queue: from then on no
	// version of Sitebin makes an empty database there. What was asked for comes
	// first, because it makes a record.
	asked := t.uses(ctx)
	if err := t.keepPlaces(); err != nil {
		return errors.Join(asked, err)
	}
	if err := errors.Join(asked, t.show()); err != nil {
		return err
	}
	if err := t.work(ctx); err != nil {
		return err
	}
	// A copy that was asked for may be larger than the limit the project ran with.
	m.setQuota(ctx, site, false)

	recs := dbreplica.ListSite(m.dataDir, site)
	errs := []error{recs.Err}
	ended := 0
	for _, r := range recs.Records {
		over, err := t.one(ctx, r)
		if err != nil {
			errs = append(errs, fmt.Errorf("the database in %s: %w", r.Folder, err))
		}
		if over {
			ended++
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	err = errors.Join(errs...)
	if err == nil {
		// Of those with a record that stays none runs either: nobody asks it.
		err = t.removeContainers(ctx, func(string) bool { return true })
	}
	if ended > 0 && ended == len(recs.Records) && recs.Err == nil && m.cfg.MarkReady != nil {
		m.cfg.MarkReady(site)
	}
	// Whatever came of it: the scan passed over the site meanwhile, and its owner
	// is to read why it does not start.
	m.Kick(site)
	return err
}

// show reports of a project that ran, on the node before or on this one, that it
// waits. Without it the first scan that finds it with no containers would start
// it a minute after the last step.
func (t *taking) show() error {
	if !t.cs.Container || !t.cs.Enabled || t.cs.Expired || t.cs.Locked || t.cs.Observed.Status != store.ContainerRunning {
		return nil
	}
	ok, why, err := t.m.mayStart(t.cs)
	if err == nil && !ok {
		t.m.holdStart(t.cs, why)
	}
	return err
}

// replicaTools are the functions of a ReplicaManager that say what a replica's
// container is, and make and remove one.
func (m *Manager) replicaTools() *ReplicaManager {
	r := &ReplicaManager{cfg: ReplicaConfig{Config: m.cfg}, eng: m.eng, sites: m.sites, uid: m.uid, gid: m.gid,
		secret: m.cfg.Databases.Secret, said: map[string]string{}}
	r.cfg.DataDir = m.dataDir
	r.exec, _ = m.eng.(dbexec.Engine)
	m.mu.Lock()
	defer m.mu.Unlock()
	r.self, r.mount = m.self, m.mount
	return r
}

// work waits for one of the places of those that do more than wait, and rest
// gives it back.
func (t *taking) work(ctx context.Context) error {
	if t.slot {
		return nil
	}
	select {
	case t.m.takes.slots <- struct{}{}:
		t.slot = true
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (t *taking) rest() {
	if t.slot {
		<-t.m.takes.slots
		t.slot = false
	}
}

// did is called after each step that worked.
func (t *taking) did(what string) error {
	if t.m.takes.step != nil {
		return t.m.takes.step(what)
	}
	return nil
}

func (t *taking) log() []any { return []any{"site", t.site} }

// reserve keeps the place of every database that is held in the site's files, but
// not in those of a deleted site.
func (t *taking) reserve() error {
	if t.cs.Deleted {
		return nil
	}
	held, err := dbreplica.Held(t.m.dataDir, t.site)
	if err != nil {
		return err
	}
	for _, h := range held {
		if t.cs.Container {
			err = t.m.sites.ReserveVolume(t.site, h.Folder)
		} else {
			err = store.ReleaseVolumeAt(t.m.dataDir, t.site, h.Folder)
		}
		if err != nil && !errors.Is(err, ext.ErrNotContainerSite) {
			return fmt.Errorf("the place of the database in %s: %w", h.Folder, err)
		}
	}
	return nil
}

func (t *taking) keepPlaces() error {
	if err := t.reserve(); err != nil {
		return err
	}
	return t.did("reserved")
}

// reservePlaces is reserve for every site with a record, for as long as nothing
// else can be done without the Engine. ok is false while this node is not known to
// be the writer.
func (m *Manager) reservePlaces() (ok bool) {
	if epoch, _ := m.epoch(); m.cfg.Node == "" || epoch == 0 || m.halted() {
		return false
	}
	all, err := dbreplica.List(m.dataDir)
	errs := []error{err}
	for _, site := range slices.Sorted(maps.Keys(all)) {
		if known := m.cfg.Known; len(all[site].Records) == 0 || known != nil && known(site) != nil {
			continue // the take-over says so
		}
		if l := m.siteLock(site); l.tryLock() {
			cs, err := m.sites.ContainerSite(site)
			if err == nil {
				err = (&taking{m: m, site: site, cs: cs}).reserve()
			}
			l.Unlock()
			if err != nil && !errors.Is(err, ext.ErrSiteGone) {
				errs = append(errs, fmt.Errorf("site %s: %w", site, err))
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		slog.Error("containers: keep the places of the databases that are to be taken over", "err", err)
		return false
	}
	return true
}

// gone ends what this node has of the databases of a site that was deleted: first
// what runs on them. It stays while the site's files are there, or cannot be looked
// for, or are missing without a deletion (store.CheckDeleted).
func (t *taking) gone(ctx context.Context) error {
	sites := path.Join(t.m.dataDir, "sites")
	if standingAt(sites, t.site) == standsNothing {
		if err := store.CheckDeleted(t.m.dataDir, t.site); err != nil {
			return err
		}
	}
	if err := t.work(ctx); err != nil {
		return err
	}
	if err := t.removeContainers(ctx, func(string) bool { return true }); err != nil {
		return err
	}
	if _, err := os.ReadDir(sites); err != nil {
		return err
	}
	if standingAt(sites, t.site) != standsNothing {
		return nil
	}
	defer dbreplica.LockCopies(t.site)()
	if err := dbreplica.RemoveSite(t.m.dataDir, t.site); err != nil {
		return err
	}
	slog.Info("containers: the replicas of a deleted site's databases are deleted", t.log()...)
	return nil
}

// removeContainers removes the replicas' containers of the site's folders that
// are picked.
func (t *taking) removeContainers(ctx context.Context, pick func(folder string) bool) error {
	list, err := t.m.eng.ContainerList(ctx, labelReplica+"=true", labelSite+"="+t.site)
	if err != nil {
		return err
	}
	folders := map[string]bool{}
	for _, c := range list {
		if t.m.ownReplica(c.Labels) && c.Labels[labelSite] == t.site && pick(c.Labels[labelFolder]) {
			folders[c.Labels[labelFolder]] = true
		}
	}
	var errs []error
	for _, folder := range slices.Sorted(maps.Keys(folders)) {
		errs = append(errs, t.empty(ctx, folder))
	}
	return errors.Join(errs...)
}

// empty removes the containers of a database's replica. A network that stays is
// only logged: nothing runs on it.
func (t *taking) empty(ctx context.Context, folder string) error {
	err := t.r.removeContainersOf(ctx, t.site, folder)
	left, lerr := t.r.containersOf(ctx, t.site, folder)
	switch {
	case lerr != nil:
		return errors.Join(err, lerr)
	case len(left) > 0:
		return errors.Join(err, fmt.Errorf("the replica's container %s is still there", left[0].ID))
	case err != nil:
		slog.Warn("containers: the network of a replica that was taken over is left", append(t.log(), "folder", folder, "err", err)...)
	}
	return nil
}

// one goes on with one record, and reports whether that is gone.
func (t *taking) one(ctx context.Context, r dbreplica.Record) (over bool, err error) {
	switch {
	case !t.cs.Container:
		return t.static(ctx, r)
	case r.Use == dbreplica.UseReplica:
		return t.replica(ctx, r)
	}
	return t.files(ctx, r)
}

// files goes on with a database that the site's files are the copy of. The record
// goes when the database is there, or when it is as its owner left it.
func (t *taking) files(ctx context.Context, r dbreplica.Record) (over bool, err error) {
	m := t.m
	nothing, err := nothingIn(siteFiles(m.dataDir, t.site), r.Folder)
	if err != nil {
		return false, err
	}
	started, err := dbreplica.Started(m.dataDir, t.site, r.Folder)
	if err != nil {
		return false, err
	}
	switch {
	case started:
		// `sitebin cluster replica forget` was cut before its last step.
	case m.dumpWaits(t.cs, r.Folder):
		// A backup was put back here since: the project's next start makes the
		// database from its dump.
	case r.Files && (!nothing || t.neverRan(r)):
	case r.Reason == dbreplica.ReasonEmpty && t.kind == epochSwitchover:
		// The writer before had an empty folder, and this node had everything of
		// it. The note is for a project that nobody starts: without it the folder
		// would look like a database that is missing here.
		if err := dbreplica.SetStarted(m.dataDir, t.site, r.Folder); err != nil {
			return false, err
		}
	default:
		return false, t.hold(ctx, r, nothing)
	}
	if err := t.empty(ctx, r.Folder); err != nil {
		return false, err
	}
	return true, t.end(r)
}

// neverRan reports whether the site's record knows of no database that ran in the
// folder, and this node of no copy of one.
func (t *taking) neverRan(r dbreplica.Record) bool {
	obs := t.cs.Observed
	return r.Old == "" && (obs.AppliedAt.IsZero() || foldersThatRan(t.cs)[r.Folder] == "" && len(obs.Services) > 0)
}

// hold keeps a site whose database is not complete here. A record that calls the
// files complete is put right: that is not so when there are none.
func (t *taking) hold(ctx context.Context, r dbreplica.Record, nothing bool) error {
	if err := t.empty(ctx, r.Folder); err != nil {
		return err
	}
	defer dbreplica.LockCopies(t.site)()
	now, there, err := dbreplica.Load(t.m.dataDir, t.site, r.Folder)
	if err != nil || !there || now.Use != r.Use {
		return err // a command was faster
	}
	if err := t.keepOld(now); err != nil {
		return err
	}
	was := now
	now.Old, now.OldSince = "", time.Time{}
	if now.Files {
		now.Files, now.State, now.Since = false, dbreplica.None, t.m.now().UTC()
	}
	if now.Old != was.Old || now.Files != was.Files {
		if _, err := dbreplica.Save(t.m.dataDir, t.site, now); err != nil {
			return err
		}
	}
	if t.m.saysNew(t.site+"/"+r.Folder, "held") {
		slog.Warn("containers: a project does not start: this node has no complete copy of its database; `sitebin cluster status` says what can be done",
			append(t.log(), "service", r.Service, "folder", r.Folder, "reason", now.Reason, "empty", nothing)...)
	}
	return nil
}

// end removes a record that nothing has to wait for any more. What else this node
// has of the database is kept for a while.
func (t *taking) end(r dbreplica.Record) error {
	defer dbreplica.LockCopies(t.site)()
	if err := t.keepOthers(r); err != nil {
		return err
	}
	if err := dbreplica.RemoveRecord(t.m.dataDir, t.site, r.Folder); err != nil {
		return err
	}
	t.m.saidOver(t.site + "/" + r.Folder)
	return t.did("record")
}

// static goes on with a record of a site that runs no containers: what is in the
// folder is the site's content, and a copy of a database is no one's.
func (t *taking) static(ctx context.Context, r dbreplica.Record) (over bool, err error) {
	if err := t.empty(ctx, r.Folder); err != nil {
		return false, err
	}
	placed, err := t.m.placed(t.site, r)
	if err != nil {
		return false, err
	}
	switch {
	case placed:
		// Its owner changed the site while the last step was left.
	case r.Use == dbreplica.UseReplica && standingAt(t.m.copiesDir(t.site, r.Folder), r.Data) == standsFolder:
	case r.Files && r.Use == dbreplica.UseFiles && r.Old == "":
	case r.Files && r.Use == dbreplica.UseFiles:
		// The site is free, but once it runs containers again only this record
		// knows that it had a database. So it stays as long as the copy does.
		unlock := dbreplica.LockCopies(t.site)
		err := t.keepOld(r)
		unlock()
		if err != nil {
			return false, err
		}
		if there, err := t.hasCopy(r.Folder, r.Old); there || err != nil {
			return false, err
		}
	default:
		return false, nil // another node may have it
	}
	return true, t.end(r)
}

// ---- the copies beside it ----

// hasCopy reports whether the copy data is there, in use or kept.
func (t *taking) hasCopy(folder, data string) (bool, error) {
	if standingAt(t.m.copiesDir(t.site, folder), data) == standsFolder {
		return true, nil
	}
	all, err := dbreplica.ListKept(t.m.dataDir, t.site)
	if slices.ContainsFunc(all, func(k dbreplica.Kept) bool { return k.Folder == folder && k.Data() == data }) {
		return true, nil
	}
	return false, err
}

// keepOld makes a kept copy of the one that the record names as replaced. The
// caller holds LockCopies.
func (t *taking) keepOld(r dbreplica.Record) error {
	if r.Old == "" || standingAt(t.m.copiesDir(t.site, r.Folder), r.Old) != standsFolder {
		return nil // kept already, or gone
	}
	why := dbreplica.ReasonReplaced
	if r.Reason == dbreplica.ReasonOlderVersion || r.Reason == dbreplica.ReasonInterrupted {
		why = r.Reason
	}
	return t.keep(r, r.Old, dbreplica.Kept{Why: why, Waits: true, Since: r.OldSince, Lacks: r.Lacks})
}

// keepOthers makes kept copies of all that lies beside a record which is about to
// go. One that no record ever named was not finished, as far as anybody knows, and
// has only a short time. The caller holds LockCopies.
func (t *taking) keepOthers(r dbreplica.Record) error {
	if err := t.keepOld(r); err != nil {
		return err
	}
	copies, err := dbreplica.ListCopies(t.m.dataDir, t.site, r.Folder)
	if err != nil {
		return err
	}
	for _, data := range copies {
		k := dbreplica.Kept{Why: dbreplica.ReasonUnfinished}
		if data == r.Data { // a record names one only once it is whole
			k = dbreplica.Kept{Why: dbreplica.ReasonReplaced, Waits: true}
		}
		if data == r.Data && !t.cs.Container {
			// Nobody waits for what it had received.
			k.Why = dbreplica.ReasonNoContainerSite
			if k.Lacks, err = t.lacks(r.Folder); err != nil {
				return err
			} else if _, done, err := dbreplica.ReadEvents(t.m.dataDir, t.site, r.Folder); err != nil {
				return err
			} else if k.Lacks == "" && r.Use == dbreplica.UseReplica && !done && !t.hadEverything(r) {
				k.Lacks = dbreplica.LacksUnknown
			}
		}
		if standingAt(t.m.copiesDir(t.site, r.Folder), data+"/mysql.ibd") != standsFile {
			slog.Info("containers: a copy of a database that was never finished is kept for a short time", append(t.log(), "folder", r.Folder, "copy", data)...)
		}
		if err := t.keep(r, data, k); err != nil {
			return err
		}
		if k.Why == dbreplica.ReasonNoContainerSite { // the note is not for a database that the site may have one day
			if err := dbreplica.ClearNote(t.m.dataDir, t.site, r.Folder, dbreplica.NoteNotApplied); err != nil {
				return err
			}
		}
	}
	return nil
}

func (t *taking) keep(r dbreplica.Record, data string, k dbreplica.Kept) error {
	now := t.m.now().UTC()
	if k.Since.IsZero() {
		k.Since = now
	}
	if err := dbreplica.Keep(t.m.dataDir, t.site, r.Folder, data, k.Noted(now)); err != nil {
		return err
	}
	slog.Info("containers: a copy of a database is kept for a while", append(t.log(), "service", r.Service, "copy", data, "waits", k.Waits, "reason", k.Why)...)
	return nil
}

// keptAgain is how often a running database is compared with the copies of it that
// wait for a person.
const keptAgain = time.Hour

// compareKept looks whether a running database has all that a kept copy of it has.
// Then nobody has to decide about that copy any more, and it stays only for the
// short time. Copies of which no list was made, which is every one that no server
// was asked about, go on waiting.
func (m *Manager) compareKept(ctx context.Context, cs ext.ContainerSite, c candidate) {
	id, about := cs.ViewID, "kept copies of "+cs.ViewID+"/"+c.Folder
	m.mu.Lock()
	soon := m.now().Sub(m.takes.askedAt[about]) < keptAgain
	m.mu.Unlock()
	if soon {
		return
	}
	failed := func(err error) {
		if m.saysNew(about, err.Error()) {
			slog.Error("containers: compare a database with the copies of it that are kept", "site", id, "service", c.Service, "err", err)
		}
	}
	all, err := dbreplica.ListKept(m.dataDir, id)
	if err != nil {
		failed(err) // those that could be read are compared
	}
	waiting := slices.DeleteFunc(all, func(k dbreplica.Kept) bool { return k.Folder != c.Folder || !k.Waits || k.Set == "" })
	if len(waiting) > 0 {
		in, found, err := m.databaseContainer(ctx, id, c.Service)
		if err != nil || !found || !in.State.Running {
			return
		}
		rows, err := m.ask(ctx, in.ID, id, c, executedQuery)
		if err != nil {
			return // it is still starting, or has no account: the next look asks again
		}
		if len(rows) != 1 || len(rows[0]) != 1 {
			failed(errNoAnswer)
			return
		}
		has, err := parseGTIDs(clientEscapes.Replace(rows[0][0]))
		if err != nil {
			failed(errNoAnswer)
			return
		}
		for _, k := range waiting {
			set, err := parseGTIDs(k.Set)
			if err != nil || len(set.changes()) == 0 || !has.has(set.changes()) {
				continue
			}
			unlock := dbreplica.LockCopies(id)
			now, err := dbreplica.UpdateKept(m.dataDir, id, k.Folder, k.Name, func(k *dbreplica.Kept) { k.Waits = false })
			unlock()
			if err != nil {
				failed(err)
				continue
			}
			slog.Info("containers: the running database has everything that a kept copy of it has, and that is deleted soon", "site", id, "service", c.Service, "copy", k.Name, "ends", now.Ends())
		}
	}
	if err == nil {
		m.saidOver(about)
	}
	m.mu.Lock()
	m.takes.askedAt[about] = m.now()
	m.mu.Unlock()
}
