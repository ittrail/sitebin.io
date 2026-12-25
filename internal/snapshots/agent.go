package snapshots

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ittrail/sitebin.io/internal/dbdump"
	"github.com/ittrail/sitebin.io/internal/store"
)

// AgentConfig is what `sitebin agent` runs with, on the instance's host.
type AgentConfig struct {
	Source   Source
	SourceID string // "borg" or "dir", for the status
	StateDir string // the index and the instance restore's state
	DataDir  string // the host path of the instance's data directory
	// BackupNow is the command that takes a snapshot now (argv); nil when a
	// restore may not ask for one (the API then answers 501).
	BackupNow []string
	// BackupLock is the file the backup runs flock; an instance restore
	// holds it while the tree is swapped. "" for none.
	BackupLock string
	// StatusDir holds the backup runs' last-<mode>.json notes. "" for none.
	StatusDir string
	Container string // the Sitebin container
	Docker    DockerAPI
	// Extract restores a tar stream into dst: the core's restore, with the
	// owner of the data directory. The warnings are what the operator has to
	// look at although it went well.
	Extract    func(dst string, r io.Reader) (warnings []string, err error)
	Now        func() time.Time
	HealthWait time.Duration // how long a restored instance has to be healthy
	Log        *slog.Logger
	// Writer is asked before every snapshot now and instance restore, for
	// only a cluster's writer backs up and restores: an error refuses the
	// request with 409 and its text before anything runs. nil (a build
	// without the cluster's write gate) never refuses.
	Writer func() error
}

// Agent serves the instance's snapshots to the instance and restores it. It
// also has the file system keep the storage limit of a container site.
type Agent struct {
	cfg  AgentConfig
	idx  Index
	wake chan struct{}

	mu       sync.Mutex
	snaps    []Snapshot
	listedAt time.Time

	backupMu   sync.Mutex // one backup-now at a time
	lastBackup backupRun  // the last backup-now run, under backupMu
	indexMu    sync.Mutex // one indexer at a time

	restoreMu sync.Mutex
	restore   RestoreState
	restoreWG sync.WaitGroup // the running instance restore, waited for at shutdown
}

// copyKeep is how long a pre-restore copy, and a staging tree a crash left,
// is kept: the backups' own 30 days.
const copyKeep = 30 * 24 * time.Hour

// NewAgent answers an agent over cfg. It reads the last instance restore's
// state; one the agent did not live to finish is put right by Recover, which
// Run calls first.
func NewAgent(cfg AgentConfig) *Agent {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.HealthWait == 0 {
		cfg.HealthWait = 3 * time.Minute
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	a := &Agent{cfg: cfg, idx: Index{Dir: filepath.Join(cfg.StateDir, "index")}, wake: make(chan struct{}, 1)}
	a.restore = RestoreState{State: "idle"}
	if b, err := os.ReadFile(a.restorePath()); err == nil {
		json.Unmarshal(b, &a.restore)
	}
	return a
}

// Handler is the agent's API.
func (a *Agent) Handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /v1/status", a.handleStatus)
	m.HandleFunc("GET /v1/snapshots", a.handleSnapshots)
	m.HandleFunc("GET /v1/sites/{view}/versions", a.handleVersions)
	m.HandleFunc("GET /v1/snapshots/{id}/sites/{view}/meta", a.handleMeta)
	m.HandleFunc("GET /v1/snapshots/{id}/sites/{view}/files", a.handleFiles)
	m.HandleFunc("GET /v1/snapshots/{id}/sites/{view}/databases", a.handleDatabases)
	m.HandleFunc("GET /v1/quota", a.handleQuotaSites)
	m.HandleFunc("PUT /v1/quota/{view}", a.handleQuota)
	m.HandleFunc("POST /v1/backup-now", a.handleBackupNow)
	m.HandleFunc("POST /v1/instance/restore", a.handleInstanceRestore)
	m.HandleFunc("GET /v1/instance/restore", a.handleRestoreState)
	m.HandleFunc("GET /v1/instance/copies", a.handleCopies)
	m.HandleFunc("DELETE /v1/instance/copies/{name}", a.handleDeleteCopy)
	return m
}

// Run indexes new snapshots, forgets gone ones and removes copies past
// their time, every minute and whenever woken, until ctx ends.
func (a *Agent) Run(ctx context.Context) {
	a.Recover(ctx)
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		a.IndexNow(ctx)
		a.pruneCopies()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-a.wake:
		}
	}
}

// IndexNow indexes every snapshot not indexed yet, newest first, and deletes
// the index of every snapshot that is gone.
func (a *Agent) IndexNow(ctx context.Context) {
	a.indexMu.Lock()
	defer a.indexMu.Unlock()
	snaps, err := a.list(ctx, true)
	if err != nil {
		a.cfg.Log.Warn("snapshots: list failed", "err", err)
		return
	}
	ids := make([]string, 0, len(snaps))
	for _, s := range snaps {
		ids = append(ids, s.ID)
	}
	a.idx.Prune(ids)
	for _, s := range snaps {
		if ctx.Err() != nil {
			return
		}
		if _, ok := a.idx.Get(s.ID); ok {
			continue
		}
		m, err := Summarize(ctx, a.cfg.Source, s.ID)
		if err != nil {
			if !errors.Is(err, ErrNotFound) {
				a.cfg.Log.Warn("snapshots: index failed", "snapshot", s.ID, "err", err)
			}
			continue
		}
		if err := a.idx.Put(s.ID, m); err != nil {
			a.cfg.Log.Warn("snapshots: index not saved", "snapshot", s.ID, "err", err)
		}
		if _, without := copies(m); len(without) > 0 {
			var names []string
			for _, d := range without[:min(len(without), maxNamed)] {
				names = append(names, d.Site+"/"+d.Service+": "+d.Reason)
			}
			a.cfg.Log.Warn("snapshots: databases without a consistent copy, only their files are in it", "snapshot", s.ID,
				"count", len(without), "databases", strings.Join(names, ", "))
		}
	}
}

// list answers the snapshots, from a cache at most 30 seconds old unless
// fresh is asked for.
func (a *Agent) list(ctx context.Context, fresh bool) ([]Snapshot, error) {
	a.mu.Lock()
	if !fresh && a.snaps != nil && a.cfg.Now().Sub(a.listedAt) < 30*time.Second {
		s := a.snaps
		a.mu.Unlock()
		return s, nil
	}
	a.mu.Unlock()
	s, err := a.cfg.Source.List(ctx)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	a.snaps, a.listedAt = s, a.cfg.Now()
	a.mu.Unlock()
	return s, nil
}

// find answers the snapshot id names, listing afresh once when the cache
// does not hold it (it may be minutes old).
func (a *Agent) find(ctx context.Context, id string) (Snapshot, error) {
	if !ValidSnapshotID(id) {
		return Snapshot{}, ErrNotFound
	}
	for _, fresh := range []bool{false, true} {
		snaps, err := a.list(ctx, fresh)
		if err != nil {
			return Snapshot{}, err
		}
		for _, s := range snaps {
			if s.ID == id {
				return s, nil
			}
		}
	}
	return Snapshot{}, ErrNotFound
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// refusedHere answers 409 with the Writer's refusal, and reports whether it
// did: on a cluster follower, a node that waits to resume as the writer, or
// during a switchover, nothing of a snapshot now or an instance restore
// runs.
func (a *Agent) refusedHere(w http.ResponseWriter, what string) bool {
	if a.cfg.Writer == nil {
		return false
	}
	err := a.cfg.Writer()
	if err == nil {
		return false
	}
	a.cfg.Log.Info("snapshots: refused by the cluster's write gate", "request", what, "err", err)
	writeErr(w, 409, err.Error())
	return true
}

func (a *Agent) failed(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrNotFound) {
		writeErr(w, 404, "not found")
		return
	}
	a.cfg.Log.Error("snapshots: request failed", "err", err)
	writeErr(w, 502, "the backups could not be read")
}

func (a *Agent) handleStatus(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{"source": a.cfg.SourceID, "backup_now": len(a.cfg.BackupNow) > 0}
	if snaps, err := a.list(r.Context(), false); err == nil {
		indexed := 0
		for _, s := range snaps {
			if _, ok := a.idx.Get(s.ID); ok {
				indexed++
			}
		}
		out["snapshots"], out["indexed"] = len(snaps), indexed
		if len(snaps) > 0 {
			out["newest"], out["oldest"] = snaps[0].At, snaps[len(snaps)-1].At
		}
	} else {
		out["error"] = "the backups could not be listed"
	}
	if a.cfg.StatusDir != "" {
		runs := map[string]json.RawMessage{}
		for _, mode := range []string{"hourly", "nightly", "prune", "check", "check-data"} {
			if b, err := os.ReadFile(filepath.Join(a.cfg.StatusDir, "last-"+mode+".json")); err == nil && json.Valid(b) {
				runs[mode] = b
			}
		}
		out["runs"] = runs
	}
	// What the last `sitebin backup` says of itself: a run counts as done
	// that holds a site without its repository.
	if m, ok, err := store.ReadBackupMark(a.cfg.DataDir); err == nil && ok {
		out["last_backup"] = m
	}
	out["restore"] = a.restoreState()
	writeJSON(w, 200, out)
}

// snapshotRow is a snapshot as the operator's list shows it.
type snapshotRow struct {
	Snapshot
	Indexed bool  `json:"indexed"`
	Sites   int   `json:"sites"`
	Bytes   int64 `json:"bytes"`
	// Dumped are the databases the snapshot holds a dump of, FilesOnly those
	// it holds as files copied while they ran.
	Dumped    int `json:"databases_dumped"`
	FilesOnly int `json:"databases_files_only"`
	// WithoutCopy says which the latter are, and why: the first maxNamed.
	WithoutCopy []databaseRow `json:"databases_without_copy,omitempty"`
}

// databaseRow is a database a snapshot holds no consistent copy of.
type databaseRow struct {
	Site    string `json:"site"`
	Service string `json:"service"`
	Kind    string `json:"kind"`
	Reason  string `json:"reason"`
}

// maxNamed is how many databases a list or a log line names.
const maxNamed = 20

// copies counts the databases of a snapshot's sites: those it holds a dump
// of, and those it holds as files copied while they ran, by site and service.
func copies(sites map[string]SiteSummary) (dumped int, without []databaseRow) {
	for view, s := range sites {
		for _, d := range s.Databases {
			switch d.Reason {
			case "":
				dumped++
			case dbdump.ReasonStopped:
			default:
				without = append(without, databaseRow{view, d.Service, d.Kind, d.Reason})
			}
		}
	}
	slices.SortFunc(without, func(a, b databaseRow) int {
		return cmp.Or(strings.Compare(a.Site, b.Site), strings.Compare(a.Service, b.Service))
	})
	return dumped, without
}

func (a *Agent) handleSnapshots(w http.ResponseWriter, r *http.Request) {
	snaps, err := a.list(r.Context(), r.URL.Query().Get("fresh") == "1")
	if err != nil {
		a.failed(w, err)
		return
	}
	rows := make([]snapshotRow, 0, len(snaps))
	for _, s := range snaps {
		row := snapshotRow{Snapshot: s}
		if m, ok := a.idx.Get(s.ID); ok {
			row.Indexed, row.Sites = true, len(m)
			for _, x := range m {
				row.Bytes += x.Bytes
			}
			row.Dumped, row.WithoutCopy = copies(m)
			row.FilesOnly = len(row.WithoutCopy)
			row.WithoutCopy = row.WithoutCopy[:min(row.FilesOnly, maxNamed)]
		}
		rows = append(rows, row)
	}
	writeJSON(w, 200, rows)
}

func (a *Agent) handleVersions(w http.ResponseWriter, r *http.Request) {
	view := r.PathValue("view")
	if !ValidViewID(view) {
		writeErr(w, 400, "not a site id")
		return
	}
	snaps, err := a.list(r.Context(), false)
	if err != nil {
		a.failed(w, err)
		return
	}
	pending := 0
	for _, s := range snaps {
		if _, ok := a.idx.Get(s.ID); !ok {
			pending++
		}
	}
	vs := Versions(snaps, a.idx.Get, view)
	if vs == nil {
		vs = []Version{}
	}
	writeJSON(w, 200, map[string]any{"versions": vs, "pending": pending})
}

// siteRequest answers the snapshot and site a per-site route names.
func (a *Agent) siteRequest(w http.ResponseWriter, r *http.Request) (Snapshot, string, bool) {
	view := r.PathValue("view")
	if !ValidViewID(view) {
		writeErr(w, 400, "not a site id")
		return Snapshot{}, "", false
	}
	s, err := a.find(r.Context(), r.PathValue("id"))
	if err != nil {
		a.failed(w, err)
		return Snapshot{}, "", false
	}
	return s, view, true
}

func (a *Agent) handleMeta(w http.ResponseWriter, r *http.Request) {
	s, view, ok := a.siteRequest(w, r)
	if !ok {
		return
	}
	b, err := a.cfg.Source.ReadFile(r.Context(), s.ID, "sites/"+view+"/meta.json", 4<<20)
	if err != nil {
		a.failed(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(b)
}

func (a *Agent) handleFiles(w http.ResponseWriter, r *http.Request) {
	s, view, ok := a.siteRequest(w, r)
	if !ok {
		return
	}
	a.sendTar(w, r, s, view, "sites/"+view+"/files")
}

// handleDatabases answers a tar of the dumps the snapshot holds of the
// site's databases, 404 when it holds none.
func (a *Agent) handleDatabases(w http.ResponseWriter, r *http.Request) {
	s, view, ok := a.siteRequest(w, r)
	if !ok {
		return
	}
	// The index knows, without a walk of the archive.
	if m, _ := a.idx.Get(s.ID); !Dumps(m[view].Databases) {
		a.failed(w, ErrNotFound)
		return
	}
	a.sendTar(w, r, s, view, dbdump.Dir+"/"+view)
}

// sendTar answers a tar of path in the snapshot.
func (a *Agent) sendTar(w http.ResponseWriter, r *http.Request, s Snapshot, view, path string) {
	cw := &countWriter{w: w}
	if err := a.cfg.Source.Tar(r.Context(), s.ID, []string{path}, cw); err != nil {
		if cw.n == 0 {
			a.failed(w, err)
			return
		}
		// Once the stream has begun a failure can only cut it short; the
		// caller reads a truncated tar as the error it is.
		a.cfg.Log.Error("snapshots: tar failed", "snapshot", s.ID, "site", view, "err", err)
		panic(http.ErrAbortHandler)
	}
}

// backupRun is a finished backup-now run.
type backupRun struct {
	started time.Time
	snap    Snapshot
	ok      bool
}

// countWriter sets the tar response's headers on its first write and counts.
type countWriter struct {
	w http.ResponseWriter
	n int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	if c.n == 0 && len(p) > 0 {
		c.w.Header().Set("Content-Type", "application/x-tar")
		c.w.Header().Set("Cache-Control", "no-store")
	}
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

func (a *Agent) handleBackupNow(w http.ResponseWriter, r *http.Request) {
	if a.refusedHere(w, "backup-now") {
		return
	}
	if len(a.cfg.BackupNow) == 0 {
		writeErr(w, 501, "this agent takes no snapshot on request")
		return
	}
	asked := time.Now()
	a.backupMu.Lock()
	defer a.backupMu.Unlock()
	// Requests that waited behind a run share the next one: a snapshot
	// begun after they asked is theirs too, without a run each.
	if lb := a.lastBackup; lb.ok && !lb.started.Before(asked) {
		writeJSON(w, 200, lb.snap)
		return
	}
	started := time.Now()
	// The run must end even when the instance gives up waiting.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, a.cfg.BackupNow[0], a.cfg.BackupNow[1:]...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		tail := strings.TrimSpace(string(out))
		if len(tail) > 400 {
			tail = tail[len(tail)-400:]
		}
		a.cfg.Log.Error("snapshots: backup now failed", "err", err, "output", tail)
		writeErr(w, 502, "the snapshot could not be taken")
		return
	}
	snaps, err := a.list(ctx, true)
	if err != nil || len(snaps) == 0 {
		writeErr(w, 502, "the snapshot was taken but cannot be listed")
		return
	}
	// Only a snapshot this run made is an undo for the restore that asked:
	// an older one would not hold the files it replaces.
	newest := snaps[0]
	if newest.At.Before(started.Add(-2 * time.Second)) {
		writeErr(w, 502, "the backup command made no new snapshot")
		return
	}
	a.lastBackup = backupRun{started: started, snap: newest, ok: true}
	if m, err := Summarize(ctx, a.cfg.Source, newest.ID); err == nil {
		a.idx.Put(newest.ID, m)
	}
	select {
	case a.wake <- struct{}{}:
	default:
	}
	writeJSON(w, 200, newest)
}
