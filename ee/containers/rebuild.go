//go:build ee

package containers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/dbexec"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

// A restore brings back a project's files as the backup copied them, and
// beside them the dump each of its databases wrote of itself
// (ext.DatabaseRestores). Before the project starts, every dump is loaded
// into an empty data folder by the service's own image, in a container that
// has no network, none of the project's passwords and the service's limits;
// then that folder takes the old one's place. Until it has, the old folder
// is untouched and nothing of the project runs: a write to it would be lost.
//
// A dump that cannot be loaded is given up, and the project starts on the
// copied files, as it did before there were dumps; its state says so. On a
// cluster's writer that has nothing at all of the database, it does not start
// (nothingBeside). What fails around it (Docker, the disk) is tried again.

// Bounds of a rebuild. Vars so the tests can shorten them.
var (
	importPoll = 2 * time.Second
	// importTimeout ends the loading of one dump.
	importTimeout = 2 * time.Hour
)

const (
	// A database is taken to be as large as the copied folder, or
	// importFactor times its dump when that is more. A rebuild reserves that,
	// and importSlack for an empty database and its logs.
	importFactor = 3
	importSlack  = 512 << 20
	// importReserve stays free on the data volume beside what the rebuilds
	// reserved. Once only importFloor is left, a running one is given up.
	importReserve = 2 << 30
	importFloor   = 1 << 30
	// A rebuilt database may grow to importGrowth times what is known of its
	// size, and importLogs more. It holds the rows and indexes the copied
	// folder holds, packed at least half as densely; besides them only its
	// logs and what the server sorts an index in. So only a dump that makes
	// much more of itself than the database had gets there.
	importGrowth = 3
	importLogs   = 4 << 30
	// importErrors is how many inspections in a row may fail before the
	// rebuild is broken off, to be tried again.
	importErrors = 10
	importDump   = "/sitebin/dump.sql"
)

// The importers end with these codes. Everything a server prints stays in
// the container: it can hold the customer's data.
const (
	importUnsupported = 90
	importInit        = 91
	importStart       = 92
	importLoad        = 93
	importStop        = 94
)

// mysqlImport loads the dump into an empty data folder: a new database, a
// server only this script reaches, the dump, a clean end. $@ is the
// service's command, so the server has the service's settings. The binary
// log is off meanwhile: one large transaction would fill /tmp.
const mysqlImport = `d=/sitebin/dump.sql s=/tmp/sitebin.sock
case ${1-} in mysqld) ;; -*) set -- mysqld "$@" ;; *) exit 90 ;; esac
"$@" --initialize-insecure >&2 || exit 91
"$@" --skip-networking --mysqlx=OFF --skip-log-bin --event-scheduler=OFF --max-allowed-packet=1G --innodb-flush-log-at-trx-commit=2 --socket=$s --pid-file=/tmp/sitebin.pid >&2 &
p=$!
load() { mysql --no-defaults --socket=$s --user=root --batch "$@"; }
until load -e 'SELECT 1' >/dev/null 2>&1; do kill -0 $p 2>/dev/null || exit 92; sleep 1; done
load --binary-mode --max-allowed-packet=1G --default-character-set=utf8mb4 <$d >/dev/null
rc=$?
kill $p; wait $p || exit 94
[ $rc -eq 0 ] || exit 93
sync
`

// postgresImport does the same with the image's own functions, which make
// the cluster as the image does. The dump creates the role the cluster
// already has; that one line is left out.
const postgresImport = `set -o pipefail
dump=/sitebin/dump.sql
export POSTGRES_PASSWORD=unused PGHOST=/tmp
. /usr/local/bin/docker-entrypoint.sh
set +eE
docker_setup_env
docker_create_db_directories
docker_init_database_dir >&2 || exit 91
unset PGPASSWORD
pg_setup_hba_conf "$@"
echo 'local all all trust' >/tmp/hba
pg_ctl -D "$PGDATA" -w -t 300 -o "-c listen_addresses='' -c unix_socket_directories=/tmp -c hba_file=/tmp/hba -c fsync=off" start >&2 || exit 92
export PGUSER=$POSTGRES_USER
load() { psql -X -w -q -v ON_ERROR_STOP=1 -d postgres; }
line=$(psql -X -w -At -d postgres -c "SELECT format('CREATE ROLE %I;', current_user)") || exit 92
n=$(grep -n -m1 -x -F -- "$line" $dump | cut -d: -f1)
if [ -n "$n" ]; then { head -n $((n - 1)) $dump; tail -n +$((n + 1)) $dump; } | load; else load <$dump; fi >/dev/null
rc=$?
pg_ctl -D "$PGDATA" -w -t 300 -m fast stop >&2 || exit 94
[ $rc -eq 0 ] || exit 93
sync
`

// importer is how one engine's dump is loaded.
type importer struct {
	script string
	// env are the service's variables that shape a new database. Nothing
	// else of its environment is there, above all no password: the dump
	// brings the accounts along.
	env []string
	// keep are the files a rebuilt data folder takes over: settings and
	// certificates, which no dump holds. drop must not be in it.
	keep, drop []string
}

var importers = map[dbexec.Kind]importer{
	dbexec.MySQL: {
		script: mysqlImport,
		// SET PERSIST's file, and the certificates clients may have pinned.
		keep: []string{"mysqld-auto.cnf", "*.pem"},
		// The server's UUID. Its transaction numbers start again with the
		// rebuild; under the old UUID a replica would take the new
		// transactions for ones it has. MySQL makes a new one at its start.
		drop: []string{"auto.cnf"},
	},
	dbexec.Postgres: {
		script: postgresImport,
		env:    []string{"POSTGRES_USER", "POSTGRES_USER_FILE", "POSTGRES_DB", "POSTGRES_INITDB_ARGS", "POSTGRES_HOST_AUTH_METHOD", "PGDATA"},
		// postgresql.auto.conf is what ALTER SYSTEM set.
		keep: []string{"postgresql.conf", "postgresql.auto.conf", "pg_hba.conf", "pg_ident.conf", "*.crt", "*.key", "*.pem"},
	},
}

// folder is where d keeps its data, for the swap.
func (d database) folder() ext.DatabaseFolder {
	imp := importers[d.kind]
	return ext.DatabaseFolder{
		Folder: d.vol.Folder,
		Sub:    strings.TrimPrefix(strings.TrimPrefix(d.dir, d.vol.Target), "/"),
		Keep:   imp.keep,
		Drop:   imp.drop,
	}
}

// importFailure is a dump that cannot be loaded, however often it is tried.
type importFailure string

func (e importFailure) Error() string { return string(e) }

// errUnwanted ends a rebuild whose site is gone, stopped, expired or locked.
var errUnwanted = errors.New("the project should not run any more")

func (m *Manager) restores() ext.DatabaseRestores {
	r, _ := m.sites.(ext.DatabaseRestores)
	return r
}

// waitingDumps are the dumps the site's next start has to load, and the
// notes on those that were given up and that no start has said yet.
func (m *Manager) waitingDumps(id string) (dumps, noted []ext.PendingDatabase, err error) {
	r := m.restores()
	if r == nil {
		return nil, nil, nil
	}
	list, err := r.PendingDatabases(id)
	for _, p := range list {
		if p.Note != "" {
			noted = append(noted, p)
		} else {
			dumps = append(dumps, p)
		}
	}
	return dumps, noted, err
}

// dumpsWait reports whether a dump surely waits for the site's next start. A
// folder that cannot be read says nothing about the project, which goes on as
// it is; an apply does not start one then.
func (m *Manager) dumpsWait(id string) bool {
	dumps, _, err := m.waitingDumps(id)
	if err != nil {
		m.mu.Lock()
		log := m.now().Sub(m.dumpsWarn) > time.Minute
		if log {
			m.dumpsWarn = m.now()
		}
		m.mu.Unlock()
		if log { // it can hit every project on every tick
			slog.Error("containers: read the dumps a restore brought back; projects stay as they are", "site", id, "err", err)
		}
		return false
	}
	return len(dumps) > 0
}

// notesFor are what the site's state still has to say of noted: a start after
// one was written has said it.
func notesFor(noted []ext.PendingDatabase, applied time.Time) []string {
	var out []string
	for _, p := range noted {
		if !applied.After(p.At) {
			out = append(out, p.Note)
		}
	}
	return out
}

// restoreMessage is what a site says while its databases are rebuilt.
func restoreMessage(dumps []ext.PendingDatabase) string {
	if len(dumps) == 0 {
		return ""
	}
	names := make([]string, len(dumps))
	for i, d := range dumps {
		names[i] = d.Service
	}
	return "restoring the database of " + strings.Join(names, ", ") + " from the backup; the project starts when that is done"
}

// restoreDatabases loads every waiting dump of cs's site. notes are for the
// site's state: what runs on the copied files after all, and why. An error
// is worth another try, and nothing may start before one succeeded.
func (m *Manager) restoreDatabases(ctx context.Context, cs ext.ContainerSite, spec *Spec, limits map[string]ext.ContainerLimits, dumps []ext.PendingDatabase) (notes []string, err error) {
	if len(dumps) == 0 {
		return nil, nil
	}
	id := cs.ViewID
	var held heldBack
	if err := m.pullImages(ctx, spec); err != nil {
		return nil, err
	}
	if err := m.endContainers(ctx, id); err != nil {
		return nil, err
	}
	for _, p := range dumps {
		began := m.now()
		err := m.restoreDatabase(ctx, cs, spec, limits, p)
		var failed importFailure
		var newer overtaken
		var note string
		switch {
		case err == nil:
			slog.Info("containers: a database was rebuilt from its dump", "site", id, "service", p.Service, "kind", p.Kind,
				"bytes", p.Bytes, "took", m.now().Sub(began).Round(time.Second))
			continue
		case errors.As(err, &newer):
			note = fmt.Sprintf("the backup's consistent copy of the database of %s, restored on %s, was not used: %s. The project goes on with that database, and the copy is kept on the server for up to 30 days",
				p.Service, p.At.UTC().Format("2006-01-02 15:04 UTC"), newer)
			kept, err := m.restores().SetAsideDatabase(id, p.Service, note)
			if err != nil {
				return nil, fmt.Errorf("the database of %s is not restored yet: %w", p.Service, err)
			}
			slog.Warn("containers: the dump that a restore brought back is not loaded, the database that is there is the newer one", "site", id, "service", p.Service, "kind", p.Kind,
				"restored", p.At.UTC().Format(time.RFC3339), "reason", newer, "kept", kept)
			notes = append(notes, note)
			continue
		case errors.As(err, &failed):
			nothing, err := m.nothingBeside(cs, spec, p.Service)
			if err != nil {
				return nil, fmt.Errorf("the database of %s is not restored yet: %w", p.Service, err)
			}
			if nothing != "" {
				// The hold comes first: cut after it, the next try is here again.
				if err := m.noteNoCopy(id, nothing, p.Service); err != nil {
					return nil, fmt.Errorf("the database of %s is not restored yet: %w", p.Service, err)
				}
				kept, err := m.restores().SetAsideDatabase(id, p.Service, fmt.Sprintf("the backup's consistent copy of the database of %s was not used: %s. The server had nothing else of that database then, and keeps the copy for up to 30 days", p.Service, failed))
				if err != nil {
					return nil, fmt.Errorf("the database of %s is not restored yet: %w", p.Service, err)
				}
				slog.Error("containers: a database's dump was not loaded, and this node has nothing else of the database; the project does not start until an operator decides",
					"site", id, "service", p.Service, "folder", nothing, "kind", p.Kind, "reason", failed, "kept", kept)
				held = heldBack(heldMessage(nothing, dbreplica.ReasonNoCopy))
				continue
			}
			slog.Warn("containers: a database's dump was not loaded, the project runs on the copied files", "site", id, "service", p.Service, "kind", p.Kind, "reason", failed)
			note = fmt.Sprintf("the database of %s runs on the files the backup copied while it was running, not on its consistent copy: %s", p.Service, failed)
		default:
			return nil, fmt.Errorf("the database of %s is not restored yet: %w", p.Service, err)
		}
		if err := m.restores().GiveUpDatabase(id, p.Service, note); err != nil {
			return nil, fmt.Errorf("the database of %s is not restored yet: %w", p.Service, err)
		}
		notes = append(notes, note)
	}
	if held != "" {
		return nil, held
	}
	return notes, nil
}

// heldBack is why a project does not start for now, though nothing went wrong.
type heldBack string

func (e heldBack) Error() string { return string(e) }

// nothingBeside is the folder of a service's database when that has run and a
// cluster's writer has nothing of it, or "": another node may have it, or did. A
// single instance has no other, and a folder that is empty since the database was
// started here is as its owner left it.
func (m *Manager) nothingBeside(cs ext.ContainerSite, spec *Spec, service string) (folder string, err error) {
	if epoch, _ := m.epoch(); epoch == 0 || cs.Observed.AppliedAt.IsZero() {
		return "", nil
	}
	ran := foldersThatRan(cs)
	for f, name := range databaseFolders(describe(spec, nil)) {
		if name == service && ran[f] != "" {
			folder = f
		}
	}
	if folder == "" {
		return "", nil
	}
	if started, err := dbreplica.SiteStarted(m.dataDir, cs.ViewID); err != nil || started {
		return "", err
	}
	if started, err := dbreplica.Started(m.dataDir, cs.ViewID, folder); err != nil || started {
		return "", err
	}
	if nothing, err := nothingIn(siteFiles(m.dataDir, cs.ViewID), folder); err != nil || !nothing {
		return "", err
	}
	return folder, nil
}

// overtaken is a dump whose database moved on without it, and how that shows. It
// may hold what that database has lost, so it is kept.
type overtaken string

func (e overtaken) Error() string { return string(e) }

const (
	ranSince     overtaken = "the project has already run on the database that is there"
	changedAfter overtaken = "the database's files changed after they were restored" // changedSince
)

func (m *Manager) restoreDatabase(ctx context.Context, cs ext.ContainerSite, spec *Spec, limits map[string]ext.ContainerLimits, p ext.PendingDatabase) error {
	id := cs.ViewID
	if cs.Observed.AppliedAt.After(p.At) {
		return ranSince
	}
	i := slices.IndexFunc(spec.Services, func(s Service) bool { return s.Name == p.Service })
	if i < 0 {
		return importFailure("the compose file has no service of that name")
	}
	d, ok := databaseOf(spec.Services[i])
	if !ok || string(d.kind) != p.Kind {
		return importFailure("the compose file runs no such database with its data in a folder")
	}
	// Before anything is built or moved: the server would load what there is
	// of it and call that a success.
	if whole, err := dbexec.Complete(d.kind, filepath.Join(m.dataDir, filepath.FromSlash(p.Path))); err != nil {
		return err
	} else if !whole {
		return importFailure("the copy in the backup is not complete")
	}
	sites, folder, files := m.restores(), d.folder(), siteFiles(m.dataDir, id)
	size := max(p.Bytes*importFactor, m.sizeOf(files, path.Join(folder.Folder, folder.Sub)))
	release, err := m.reserveRoom(size)
	if err != nil {
		return err
	}
	defer release()

	rel, err := sites.NewDatabaseFolder(id, p.Service, folder)
	if err != nil {
		return folderError(err)
	}
	fits := func() error {
		changed, err := changedSince(m.dataDir, id, d, cs.Observed.AppliedAt, p.At)
		if err == nil && changed {
			err = changedAfter
		}
		return err
	}
	if err := fits(); err != nil {
		return err
	}
	m.mu.Lock()
	mount := m.mount
	m.mu.Unlock()
	body, err := m.importBody(ctx, id, spec.Services[i], d, mount, limits[p.Service], rel, p.Path)
	if err != nil {
		return err
	}
	if m.confined(cs) {
		// What it writes moves in among the project's files.
		if err := confine(&body); err != nil {
			return err
		}
	}
	most := size*importGrowth + importLogs
	watch := func() error {
		if free, err := m.dataFree(); err == nil && free < importFloor {
			return importFailure("the server ran out of disk space while it was loaded")
		}
		if m.sizeOf(filepath.Join(m.dataDir, filepath.FromSlash(path.Dir(rel))), path.Base(rel)) > most {
			return importFailure("it grew far beyond the size of the copied files while it was loaded")
		}
		return nil
	}
	if err := m.runImport(ctx, id, containerName(id, p.Service)+"-restore", body, watch); err != nil {
		return err
	}
	// An hour may have passed, and the site's files are its owner's.
	if err := fits(); err != nil {
		return err
	}
	return folderError(sites.SwapDatabaseFolder(id, p.Service, folder))
}

// folderError makes a data folder that is none (a link the project left
// there) final: trying again changes nothing about it, and the project would
// never start.
func folderError(err error) error {
	if errors.Is(err, store.ErrBadPath) {
		return importFailure("its data folder is not an ordinary folder")
	}
	return err
}

// reserveRoom sets aside the disk space a database of about that size may
// need; release gives it back. Too little space on the disk is final, too
// little beside the rebuilds that run now is not.
func (m *Manager) reserveRoom(size int64) (release func(), err error) {
	need := uint64(max(size, 0)) + importSlack
	free, ferr := m.dataFree()
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case ferr != nil:
		// Unknown: the disk itself will say.
	case free < need+importReserve:
		return nil, importFailure("there is too little disk space to load it")
	case free < need+m.importing+importReserve:
		return nil, errors.New("other databases are being restored, and the disk has no room for one more")
	}
	m.importing += need
	return func() {
		m.mu.Lock()
		m.importing -= need
		m.mu.Unlock()
	}, nil
}

// importBody is the container that loads the dump at path dump into the
// empty folder at rel (both below the data directory): the service's own,
// without its data, its network, its passwords, and any right to write into
// the site's other folders.
func (m *Manager) importBody(ctx context.Context, id string, sv Service, d database, mount dataMount, lim ext.ContainerLimits, rel, dump string) (CreateBody, error) {
	imp := importers[d.kind]
	b, err := m.createBody(ctx, id, sv, mount, lim, "none")
	if err != nil {
		return CreateBody{}, err
	}
	inData := func(p string) bool { return p == d.dir || strings.HasPrefix(p, d.dir+"/") }
	b.HostConfig.Mounts = slices.DeleteFunc(b.HostConfig.Mounts, func(mt Mount) bool {
		return mt.Target == d.vol.Target || inData(mt.Target)
	})
	for i := range b.HostConfig.Mounts {
		b.HostConfig.Mounts[i].ReadOnly = true
	}
	for _, p := range sv.Image.DataPaths {
		covered := slices.ContainsFunc(b.HostConfig.Mounts, func(mt Mount) bool {
			return mt.Target == p || strings.HasPrefix(p, mt.Target+"/")
		})
		if !covered && !inData(p) {
			b.HostConfig.Tmpfs[p] = sv.Image.DataTmpfs
		}
	}
	for p := range b.HostConfig.Tmpfs {
		if inData(p) {
			delete(b.HostConfig.Tmpfs, p)
		}
	}
	b.HostConfig.Mounts = append(b.HostConfig.Mounts, mount.mountFor(rel, d.dir, false), mount.mountFor(dump, importDump, true))
	b.HostConfig.RestartPolicy = RestartPolicy{Name: "no"}
	b.HostConfig.LogConfig = LogConfig{Type: "none"}
	b.NetworkingConfig = nil
	delete(b.Labels, labelService) // it is none of the project's services
	b.WorkingDir = "/tmp"
	b.Entrypoint = []string{"bash", "-c", imp.script, "bash"}
	b.Env = slices.DeleteFunc(b.Env, func(e string) bool {
		k, _, _ := strings.Cut(e, "=")
		_, ours := sv.Image.Env[k]
		return !ours && !slices.Contains(imp.env, k)
	})
	return b, nil
}

// runImport runs the container to its end and removes it. A server that
// refuses the dump, or takes too long, is an importFailure. An error of watch,
// which is asked while it runs, ends it.
func (m *Manager) runImport(ctx context.Context, id, name string, body CreateBody, watch func() error) (err error) {
	ictx, cancel := context.WithTimeout(ctx, importTimeout)
	defer cancel()
	cid, err := m.eng.ContainerCreate(ictx, name, body)
	if err != nil {
		return err
	}
	defer func() {
		// Before the folder is anyone else's. A cancelled apply tears the
		// site down itself.
		if rerr := m.eng.ContainerRemove(ctx, cid); rerr != nil {
			err = rerr
		}
	}()
	if err := m.eng.ContainerStart(ictx, cid); err != nil {
		return err
	}
	t := time.NewTicker(importPoll)
	defer t.Stop()
	for errs := 0; ; {
		in, err := m.eng.ContainerInspect(ictx, cid)
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case ictx.Err() != nil:
			return importFailure(fmt.Sprintf("loading it took longer than %s", importTimeout))
		case errors.Is(err, errNotFound):
			return err
		case err != nil:
			if errs++; errs >= importErrors {
				return err
			}
		case in.State.Status == "exited" || in.State.Status == "dead":
			return importEnd(in.State)
		default:
			errs = 0
			if err := watch(); err != nil {
				return err
			}
		}
		if cs, err := m.sites.ContainerSite(id); errors.Is(err, ext.ErrSiteGone) || err == nil && !wanted(cs) {
			return errUnwanted
		}
		select {
		case <-ictx.Done():
		case <-t.C:
		}
	}
}

// importEnd is what an importer's end means.
func importEnd(st ContainerState) error {
	switch {
	case st.OOMKilled:
		return importFailure("the service's memory limit is too small to load it")
	case st.Status == "exited" && st.ExitCode == 0:
		return nil
	case st.Status == "exited" && st.ExitCode > 128:
		// Ended by a signal: the host or the Engine shuts down.
		return fmt.Errorf("loading it was interrupted (exit code %d)", st.ExitCode)
	}
	switch st.ExitCode {
	case importUnsupported:
		return importFailure("the service's command does not start the database server directly")
	case importInit:
		return importFailure("no new database could be made with the service's settings")
	case importStart:
		return importFailure("a new database did not start with the service's settings")
	case importLoad:
		return importFailure("the database server refused it")
	case importStop:
		return importFailure("the new database did not end cleanly")
	}
	return importFailure(fmt.Sprintf("loading it failed (exit code %d)", st.ExitCode))
}
