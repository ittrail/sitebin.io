//go:build ee

package containers

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/dbexec"
	"github.com/ittrail/sitebin.io/internal/analytics"
	"github.com/ittrail/sitebin.io/internal/dbdump"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/store"
)

// A backup copies the files of a running database while the server writes
// them. Beside that copy it holds a dump the server made itself, one per
// database of every container project, or a marker that says why there is
// none. A dump that fails costs the backup nothing: the files are in it as
// ever.

// Why there is no dump, besides dbexec's reasons.
const (
	reasonStopped = dbdump.ReasonStopped
	// reasonOtherFolder: the server keeps its data elsewhere than its image
	// does, so a rebuilt folder would not be the one it reads.
	reasonOtherFolder = "other-folder"
	// reasonNoRoom: the disk has too little space left.
	reasonNoRoom = "no-room"
	// reasonTooSlow: the last dump was not whole after dumpTimeout.
	reasonTooSlow = "too-slow"
	// reasonNotHere: a cluster's node does not have the whole database in the
	// site's files, so neither does the backup.
	reasonNotHere = "not-here"
)

// Bounds. Vars so the tests can shorten them.
var (
	// dumpTimeout and dumpIdle end one dump, dumpRunTimeout the whole run: a
	// backup waits for it.
	dumpTimeout    = 10 * time.Minute
	dumpIdle       = time.Minute
	dumpRunTimeout = 15 * time.Minute
	// dumpRetryWithin is how quickly a failure has to come to be worth a
	// second try: a table another connection altered fails a dump at once.
	dumpRetryWithin = time.Minute
	// A dump may be dumpFactor times the size of the data folder, and
	// dumpSlack more. It is text: a database of numbers is larger in it.
	dumpFactor int64 = 4
	dumpSlack  int64 = 256 << 20
	// dumpAgain is how long a database that is too slow to dump is left out
	// of the runs that come every hour. More than a day: the nightly backup,
	// which always tries, comes first.
	dumpAgain = 25 * time.Hour
)

const (
	// dumpParallel is how many databases are dumped at once. Each uses its
	// own container's CPU; the disk is shared.
	dumpParallel = 2
	// dumpReserve stays free on the data volume whatever is dumped, and a
	// dump does not begin with less than dumpMinRoom beyond it.
	dumpReserve = 2 << 30
	dumpMinRoom = 16 << 20
)

// DumpConfig is what a dump run needs of the instance.
type DumpConfig struct {
	// DockerHost "": no project runs here, and only the databases that are not in
	// the backup are named.
	DockerHost string
	DataDir    string
	// Node is this cluster node's id, "" on a single instance: only this
	// node's containers are asked.
	Node string
	// Slow also tries the databases that were too slow to dump within the
	// last day.
	Slow bool
	// Free answers the bytes free on the data volume; nil asks the volume.
	Free func() (uint64, error)
	// Now is the time; nil asks the clock.
	Now func() time.Time
}

// DumpDatabases dumps every database of the container sites into the folder
// into, which it creates: <view id>/<dbdump.Entry.Name>. What it did goes to
// log, a line each. An error means nothing could be written there; a
// database that cannot be dumped is a marker and a line.
func DumpDatabases(ctx context.Context, cfg DumpConfig, sites []ext.ContainerSite, into string, log io.Writer) error {
	if cfg.DockerHost == "" {
		dbs := slices.DeleteFunc(databasesOf(sites, cfg.DataDir), func(d database) bool { return d.notHere == "" })
		if len(dbs) == 0 {
			return nil
		}
		if err := os.MkdirAll(into, 0o700); err != nil {
			return err
		}
		r := &dumpRunner{cfg: cfg, into: into, log: log}
		for _, d := range dbs {
			r.one(ctx, d)
		}
		return errors.Join(ctx.Err(), r.err)
	}
	c, err := NewClient(cfg.DockerHost)
	if err != nil {
		return err
	}
	return dumpAll(ctx, c, cfg, sites, into, log)
}

// dumpEngineAPI is what a dump run asks the Engine.
type dumpEngineAPI interface {
	dbexec.Engine
	ContainerList(ctx context.Context, labels ...string) ([]ContainerSummary, error)
}

// database is one database service of a project and where it keeps its data.
type database struct {
	view, service string
	kind          dbexec.Kind
	vol           Volume
	dir           string // the data directory inside the container
	size          int64  // of vol's folder
	running       bool   // the project should run
	notHere       string // why this node does not have all of it in the site's files, "" when it has
	appliedAt     time.Time
	restored      time.Time // of the restored dump no start has dealt with yet; zero for none
}

func (d database) entry(reason string) dbdump.Entry {
	return dbdump.Entry{Service: d.service, Kind: string(d.kind), Reason: reason}
}

// databaseOf is the database sv runs, when its data is in a folder of the
// site it may write to.
func databaseOf(sv Service) (d database, ok bool) {
	img := sv.Image
	if img.Database == "" {
		return database{}, false
	}
	d = database{service: sv.Name, kind: img.Database, dir: img.DataDir}
	if img.DataPathEnv != "" {
		for _, e := range sv.Env {
			if v, found := strings.CutPrefix(e, img.DataPathEnv+"="); found && v != "" {
				d.dir = path.Clean(v)
			}
		}
	}
	for _, v := range sv.Volumes {
		if (v.Target == d.dir || strings.HasPrefix(d.dir, v.Target+"/")) && len(v.Target) > len(d.vol.Target) {
			d.vol, ok = v, !v.ReadOnly
		}
	}
	return d, ok
}

// databasesOf are the databases of the sites' projects, and those that this node
// does not have in a site's files while no service of the site names them.
func databasesOf(sites []ext.ContainerSite, dataDir string) []database {
	var out []database
	for _, cs := range sites {
		var services []Service
		if cs.Container && cs.ComposeErr == "" {
			if spec, err := Parse(cs.Compose); err == nil {
				services = spec.Services
			}
		}
		held, herr := dbreplica.Held(dataDir, cs.ViewID)
		var taken, named []string // the services' names, and the folders of their databases
		for _, sv := range services {
			taken = append(taken, sv.Name)
			if d, ok := databaseOf(sv); ok {
				d.view, d.running, d.appliedAt = cs.ViewID, wanted(cs), cs.Observed.AppliedAt
				d.restored = cs.Restoring[d.service]
				if herr != nil {
					d.notHere = "whether this node has it cannot be told: " + herr.Error()
				}
				for _, h := range held {
					if h.Folder == d.vol.Folder {
						d.notHere = whyNotHere(h.Reason)
					}
				}
				out, named = append(out, d), append(named, d.vol.Folder)
			}
		}
		for _, h := range held {
			if slices.Contains(named, h.Folder) {
				continue
			}
			if d, ok := nobodysDatabase(dataDir, cs, h, taken); ok {
				out, taken = append(out, d), append(taken, d.service)
			}
		}
	}
	return out
}

func whyNotHere(r dbreplica.Reason) string {
	if r == dbreplica.ReasonTakingOver { // or a follower's replica that goes on
		return "it is in this node's replica, and not in the site's files"
	}
	return r.Text()
}

// nobodysDatabase is the database of a folder that no service names: the project's
// file is broken, names another folder, or is gone with its container mode. It goes
// by the name of the service that had it, or of its folder when that service has
// another database now.
func nobodysDatabase(dataDir string, cs ext.ContainerSite, h dbreplica.HeldFolder, taken []string) (d database, ok bool) {
	d = database{view: cs.ViewID, kind: dbexec.MySQL, vol: Volume{Folder: h.Folder}, appliedAt: cs.Observed.AppliedAt, notHere: whyNotHere(h.Reason)}
	var names []string
	if r, there, err := dbreplica.Load(dataDir, cs.ViewID, h.Folder); there && err == nil {
		names = append(names, r.Service)
	}
	for _, s := range cs.Observed.Services {
		if folder, ok := dbreplica.DataFolder(s.Image, s.Volumes); ok && folder == h.Folder {
			names, d.kind = append(names, s.Name), catalog[s.Image].Database
		}
	}
	for _, d.service = range append(names, h.Folder, "database") {
		if _, valid := dbdump.ParseName(d.entry(reasonNotHere).Name()); valid && !slices.Contains(taken, d.service) {
			return d, true
		}
	}
	return d, false
}

func dumpAll(ctx context.Context, eng dumpEngineAPI, cfg DumpConfig, sites []ext.ContainerSite, into string, log io.Writer) error {
	if err := os.MkdirAll(into, 0o700); err != nil {
		return err
	}
	dbs := databasesOf(sites, cfg.DataDir)
	if len(dbs) == 0 {
		return nil
	}
	if cfg.Free == nil {
		cfg.Free = func() (uint64, error) { return analytics.DiskFree(cfg.DataDir) }
	}
	for i, d := range dbs {
		dbs[i].size = folderSize(siteFiles(cfg.DataDir, d.view), d.vol.Folder)
	}
	// The small ones first: a database that uses up the run's time costs
	// the fewest others theirs.
	slices.SortStableFunc(dbs, func(a, b database) int { return cmp.Compare(a.size, b.size) })

	if cfg.Now == nil {
		cfg.Now = time.Now
	}

	r := &dumpRunner{eng: eng, cfg: cfg, into: into, log: log, ids: map[string]string{}}
	r.readSlow()
	list, err := eng.ContainerList(ctx, labelManaged+"=true")
	if err != nil {
		r.say("the Docker Engine does not list its containers: %v", err)
	}
	for _, c := range list {
		if ownObject(c.Labels, cfg.Node, true) {
			r.ids[c.Labels[labelSite]+"/"+c.Labels[labelService]] = c.ID
		}
	}
	run, cancel := context.WithTimeout(ctx, dumpRunTimeout)
	defer cancel()
	var wg sync.WaitGroup
	slots := make(chan struct{}, dumpParallel)
	for _, d := range dbs {
		slots <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-slots; wg.Done() }()
			r.one(run, d)
		}()
	}
	wg.Wait()
	r.say("%d of %d database(s) dumped", r.dumped, len(dbs))
	return errors.Join(ctx.Err(), r.err)
}

// dumpRunner is one run.
type dumpRunner struct {
	eng  dumpEngineAPI
	cfg  DumpConfig
	into string
	ids  map[string]string // "<view>/<service>" -> container id

	mu     sync.Mutex
	log    io.Writer
	dumped int
	slow   map[string]time.Time // "<view>/<service>" -> its last dump that was not whole in time
	err    error                // the first marker or folder that could not be written
}

func (r *dumpRunner) say(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	fmt.Fprintf(r.log, "databases: "+format+"\n", args...)
}

// one dumps d, or leaves the marker that says why not.
func (r *dumpRunner) one(ctx context.Context, d database) {
	dir := filepath.Join(r.into, d.view)
	// Never the folder above it: when that is gone, the dumps of this run
	// were cleared away and nobody waits for them.
	err := os.Mkdir(dir, 0o700)
	if errors.Is(err, fs.ErrExist) {
		err = nil
	}
	if err == nil {
		start := time.Now()
		n, reason, cause := r.dump(ctx, d, dir)
		if reason == "" {
			r.mu.Lock()
			r.dumped++
			r.mu.Unlock()
			r.say("%s/%s: %s in %.1f s", d.view, d.service, store.HumanBytes(n), time.Since(start).Seconds())
			r.failed(dbdump.Sync(dir))
			return
		}
		if reason == reasonNotHere {
			r.say("%s/%s: not complete in this backup: %s", d.view, d.service, d.notHere)
		} else if cause != nil {
			r.say("%s/%s: no consistent copy, its files are copied as they are: %s (%v)", d.view, d.service, reason, cause)
		} else {
			r.say("%s/%s: no consistent copy, its files are copied as they are: %s", d.view, d.service, reason)
		}
		err = errors.Join(os.WriteFile(filepath.Join(dir, d.entry(reason).Name()), nil, 0o600), dbdump.Sync(dir))
	}
	r.failed(err)
}

// failed keeps the run's first error; nil is none.
func (r *dumpRunner) failed(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err == nil {
		r.err = err
	}
}

// dump writes d's dump into dir. reason "" means it is there, whole.
func (r *dumpRunner) dump(ctx context.Context, d database, dir string) (n int64, reason string, cause error) {
	if n, waits, err := r.carry(d, dir); err != nil {
		return 0, string(dbexec.ReasonFailed), err
	} else if waits {
		return n, "", nil
	}
	if d.notHere != "" {
		return 0, reasonNotHere, nil
	}
	if !d.running {
		if !d.restored.IsZero() && !d.appliedAt.After(d.restored) {
			return 0, dbdump.ReasonRestored, nil
		}
		return 0, reasonStopped, nil
	}
	id := r.ids[d.view+"/"+d.service]
	if id == "" {
		return 0, string(dbexec.ReasonUnreachable), nil
	}
	if ctx.Err() != nil {
		return 0, string(dbexec.ReasonTimeout), nil
	}
	if at, slow := r.tooSlow(d); slow {
		return 0, reasonTooSlow, fmt.Errorf("its dump of %s was not done after %s; the next `sitebin backup` tries again, or a run after %s",
			at.UTC().Format(time.DateTime), dumpTimeout, at.Add(dumpAgain).UTC().Format(time.DateTime))
	}
	db := dbexec.DB{Engine: r.eng, Container: id, Kind: d.kind}
	at, err := dataDirectory(ctx, db)
	if err != nil {
		return 0, string(dbexec.ReasonOf(err)), err
	}
	if at != d.dir {
		return 0, reasonOtherFolder, nil
	}
	for try := 1; ; try++ {
		start := time.Now()
		n, reason, cause = r.write(ctx, db, d, dir)
		// Its own time was up, not the run's: that may have been the others'.
		if reason == string(dbexec.ReasonTimeout) && errors.Is(cause, context.DeadlineExceeded) && ctx.Err() == nil {
			r.setSlow(d, true)
			return 0, reasonTooSlow, fmt.Errorf("it is not done after %s; within a day only `sitebin backup` tries again", dumpTimeout)
		}
		if reason == "" {
			r.setSlow(d, false)
		}
		if reason != string(dbexec.ReasonFailed) || try == 2 || time.Since(start) > dumpRetryWithin || ctx.Err() != nil {
			return n, reason, cause
		}
	}
}

// slowDumps is the file below <data>/tmp that names the databases too slow to
// dump, each with the time of its last try, for the runs to come. It may be
// lost: then each is tried once more.
const slowDumps = "slow-dumps.json"

func (r *dumpRunner) readSlow() {
	b, err := os.ReadFile(filepath.Join(r.cfg.DataDir, "tmp", slowDumps))
	if err == nil {
		err = json.Unmarshal(b, &r.slow)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		r.slow = nil
		r.say("which databases took too long before cannot be read, so each is tried: %v", err)
	}
	if r.slow == nil {
		r.slow = map[string]time.Time{}
	}
}

// tooSlow reports whether this run leaves d out, and when it was last tried.
func (r *dumpRunner) tooSlow(d database) (at time.Time, slow bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	at, slow = r.slow[d.view+"/"+d.service]
	since := r.cfg.Now().Sub(at) // below zero when the clock was set back
	return at, slow && !r.cfg.Slow && since >= 0 && since < dumpAgain
}

// setSlow notes whether d was too slow just now. At once: a run may be ended
// before its end.
func (r *dumpRunner) setSlow(d database, slow bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key, now := d.view+"/"+d.service, r.cfg.Now()
	if _, was := r.slow[key]; !was && !slow {
		return
	}
	if delete(r.slow, key); slow {
		r.slow[key] = now
	}
	// What is older says nothing any more, of a site that is gone neither.
	maps.DeleteFunc(r.slow, func(_ string, at time.Time) bool { return !now.Before(at.Add(dumpAgain)) })
	if err := writeSlow(filepath.Join(r.cfg.DataDir, "tmp"), r.slow); err != nil {
		fmt.Fprintf(r.log, "databases: which databases took too long is not noted, so each is tried again: %v\n", err)
	}
}

func writeSlow(dir string, slow map[string]time.Time) error {
	b, err := json.Marshal(slow)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, slowDumps+".*")
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err = errors.Join(err, f.Close()); err == nil {
		err = os.Rename(f.Name(), filepath.Join(dir, slowDumps))
	}
	if err != nil {
		os.Remove(f.Name())
	}
	return err
}

// carry links the dump an earlier restore brought back and no start has
// loaded yet: that is what the database holds, not its files. One the next
// start would not load either (the site's settings do not name it,
// changedSince, or it lost its end) is left out.
func (r *dumpRunner) carry(d database, dir string) (n int64, waits bool, err error) {
	pending := filepath.Join(r.cfg.DataDir, dbdump.PendingDir, d.view)
	p := filepath.Join(pending, d.entry("").Name())
	fi, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if d.restored.IsZero() || !dbdump.SameTime(fi.ModTime(), d.restored) {
		return 0, false, nil // of an earlier restore
	}
	if _, err := os.Lstat(filepath.Join(pending, d.entry("").NoteName())); err == nil {
		return 0, false, nil // it was given up
	}
	changed, err := changedSince(r.cfg.DataDir, d.view, d, d.appliedAt, fi.ModTime())
	if err != nil {
		return 0, false, err
	}
	if changed {
		r.say("%s/%s: a restored copy that waits for the project is older than the database's files and is left out", d.view, d.service)
		return 0, false, nil
	}
	if whole, err := dbexec.Complete(d.kind, p); err != nil {
		return 0, false, err
	} else if !whole {
		r.say("%s/%s: a restored copy that waits for the project is not complete and is left out", d.view, d.service)
		return 0, false, nil
	}
	return fi.Size(), true, os.Link(p, filepath.Join(dir, d.entry("").Name()))
}

func siteFiles(dataDir, view string) string { return filepath.Join(dataDir, "sites", view, "files") }

// changedSince reports whether a dump of d that a restore handed over at at
// is no longer what d's files stand for: the project started since (a Sitebin
// that knows no dumps starts it on its files), or a file of the database was
// written since. A folder that cannot be looked through counts as changed:
// nobody can say that the two belong together. The project may be writing in it.
//
// A folder that a take-over has put there since, and that no project ran on, is no
// change: its replica is older than the restore.
func changedSince(dataDir, view string, d database, applied, at time.Time) (bool, error) {
	if applied.After(at) {
		return true, nil
	}
	if _, _, same, err := takenOver(dataDir, view, d.folder().Folder); err != nil || same {
		return false, err
	}
	root, err := os.OpenRoot(siteFiles(dataDir, view))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer root.Close()
	f := d.folder()
	newer := errors.New("a file is newer")
	err = fsx.Walk(root, path.Join(f.Folder, f.Sub), func(_ string, fi fs.FileInfo, _ func() (string, error)) error {
		if fi.Mode().IsRegular() && fi.ModTime().After(at) {
			return newer
		}
		return nil
	})
	switch {
	case errors.Is(err, fsx.ErrAbsent):
		return false, nil
	case errors.Is(err, newer), errors.Is(err, fs.ErrPermission), errors.Is(err, fsx.ErrNotDir), errors.Is(err, fsx.ErrTooDeep):
		return true, nil
	}
	return false, err
}

// write is one try: into a file of another name, which only a whole dump
// loses.
func (r *dumpRunner) write(ctx context.Context, db dbexec.DB, d database, dir string) (int64, string, error) {
	room, err := r.room()
	if err != nil {
		return 0, reasonNoRoom, err
	}
	if room < dumpMinRoom {
		return 0, reasonNoRoom, nil
	}
	most := min(room, d.size*dumpFactor+dumpSlack)
	p := filepath.Join(dir, d.entry("").Name())
	f, err := os.OpenFile(p+".partial", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, string(dbexec.ReasonFailed), err
	}
	n, err := db.Dump(ctx, f, dbexec.Options{Timeout: dumpTimeout, Idle: dumpIdle, MaxBytes: most})
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	// It has its name only once it is on the disk: whatever takes the disk as
	// it is must not find a name without the bytes.
	if err == nil {
		err = dbdump.Sync(p + ".partial")
	}
	if err == nil {
		err = os.Rename(p+".partial", p)
	}
	if err != nil {
		os.Remove(p + ".partial")
		reason := string(dbexec.ReasonOf(err))
		if reason == string(dbexec.ReasonTooLarge) && most == room {
			reason = reasonNoRoom
		}
		return 0, reason, err
	}
	return n, "", nil
}

// room is what one dump may take of the disk: its share of what is free
// beyond the reserve.
func (r *dumpRunner) room() (int64, error) {
	free, err := r.cfg.Free()
	if err != nil {
		return 0, err
	}
	return (int64(min(free, math.MaxInt64)) - dumpReserve) / dumpParallel, nil
}

// dataDirectory asks the server where it keeps its data. The answer is only
// ever compared.
func dataDirectory(ctx context.Context, db dbexec.DB) (string, error) {
	q := "SELECT @@datadir;"
	if db.Kind == dbexec.Postgres {
		q = "SHOW data_directory;"
	}
	rows, err := db.Query(ctx, q, dbexec.Options{})
	if err != nil {
		return "", err
	}
	if len(rows) != 2 || len(rows[1]) != 1 {
		return "", &dbexec.Error{Reason: dbexec.ReasonIncomplete, Exit: 0}
	}
	return path.Clean(rows[1][0]), nil
}

// folderSize is what the regular files of the folder name in a site's
// files/ hold. A folder that cannot be read counts for nothing.
func folderSize(files, name string) int64 {
	root, err := os.OpenRoot(files)
	if err != nil {
		return 0
	}
	defer root.Close()
	var n int64
	fsx.Walk(root, name, func(_ string, fi fs.FileInfo, _ func() (string, error)) error {
		switch {
		case fi.IsDir() && fi.Mode().Perm()&0o500 != 0o500:
			return fs.SkipDir
		case fi.Mode().IsRegular():
			n += fi.Size()
		}
		return nil
	})
	return n
}
