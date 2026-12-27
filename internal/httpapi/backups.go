package httpapi

import (
	"archive/tar"
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/internal/analytics"
	"github.com/ittrail/sitebin.io/internal/dbdump"
	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/provenance"
	"github.com/ittrail/sitebin.io/internal/snapshots"
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/zipstream"
)

// A site's Backups tab: the versions of its files the instance's snapshots
// hold, each downloadable as a ZIP or restorable. The snapshots are read
// through the agent on the host (SITEBIN_SNAPSHOTS_AGENT); without one,
// every route here is a 404.

// backupVersion is a version as the API answers it.
type backupVersion struct {
	Snapshot string    `json:"snapshot"`
	At       time.Time `json:"at"`
	First    time.Time `json:"first"`
	Kind     string    `json:"kind"`
	Files    int       `json:"files"`
	Bytes    int64     `json:"bytes"`
	// Current: the site's files now are these (same paths, sizes and times).
	Current bool `json:"current"`
	// Databases is what the snapshot holds of a container project's
	// databases: a dump each, or why there is none.
	Databases []snapshots.Database `json:"databases,omitempty"`
}

// diskFree answers the bytes free on a folder's volume (a test's own answer).
var diskFree = analytics.DiskFree

// dumpReserve stays free on the data volume whatever dumps a restore reads.
const dumpReserve = 2 << 30

func (a *API) backupsOff(w http.ResponseWriter) bool {
	if a.snap == nil {
		writeError(w, 404, "backups are not available on this instance")
		return true
	}
	return false
}

// ownerSince is when the site's current owner got it: Meta.OwnerSince, else
// (sites transferred before it existed) the newest transfer or adoption in
// its log. A log that cannot be read answers now — nothing is offered
// rather than something of the previous owner's.
func (a *API) ownerSince(site *store.Site) time.Time {
	if site.Meta.OwnerSince != nil {
		return *site.Meta.OwnerSince
	}
	entries, err := a.st.Provenance(site)
	if err != nil {
		a.log.Error("backups: provenance unreadable", "id", site.ViewID, "err", err)
		return time.Now()
	}
	var t time.Time
	for _, e := range entries {
		if e.Action != provenance.ActionTransfer && e.Action != provenance.ActionAdopt {
			continue
		}
		at := e.Time
		if e.Last != nil {
			at = *e.Last
		}
		if at.After(t) {
			t = at
		}
	}
	return t
}

// offered answers the versions of the site this caller may see: none from
// before its current owner got it. The time is all a list has to go by; what a
// version holds is given out only once its own settings name that owner
// (snapshotLayout).
func (a *API) offered(ctx context.Context, site *store.Site) ([]snapshots.Version, int, error) {
	vs, pending, err := a.snap.Versions(ctx, site.ViewID)
	if err != nil {
		return nil, 0, err
	}
	since := a.ownerSince(site)
	out := vs[:0]
	for _, v := range vs {
		if !v.At.Before(since) {
			out = append(out, v)
		}
	}
	return out, pending, nil
}

// offeredVersion answers the offered version whose snapshot is id.
func (a *API) offeredVersion(ctx context.Context, site *store.Site, id string) (snapshots.Version, error) {
	vs, _, err := a.offered(ctx, site)
	if err != nil {
		return snapshots.Version{}, err
	}
	for _, v := range vs {
		if v.Snapshot == id {
			return v, nil
		}
	}
	return snapshots.Version{}, snapshots.ErrNotFound
}

// liveFingerprint sums the site's files/ as the agent sums a snapshot's.
func liveFingerprint(site *store.Site) (string, error) {
	var f snapshots.Fingerprinter
	root, err := store.OpenServedRoot(site)
	if errors.Is(err, fs.ErrNotExist) {
		return f.Sum(), nil
	}
	if err != nil {
		return "", err
	}
	defer root.Close()
	err = fsx.WalkAll(root, func(p string, fi fs.FileInfo, _ func() (string, error)) error {
		if fi.Mode().IsRegular() && !snapshots.IsMarker(p) {
			f.Add(p, fi.Size(), fi.ModTime())
		}
		return nil
	}, nil)
	return f.Sum(), err
}

// agentFailed answers an error of the agent.
func (a *API) agentFailed(w http.ResponseWriter, site *store.Site, err error) {
	if errors.Is(err, snapshots.ErrNotFound) {
		writeError(w, 404, "no such version of this site")
		return
	}
	if errors.Is(err, errOtherOwner) {
		writeError(w, 404, "This version is of a time when the site had another owner, so its files are not available.")
		return
	}
	a.log.Error("backups: agent", "id", site.ViewID, "err", err)
	writeError(w, 502, "the backups cannot be read right now; try again in a minute")
}

func (a *API) listBackups(w http.ResponseWriter, r *http.Request, site *store.Site) {
	if a.backupsOff(w) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	vs, pending, err := a.offered(ctx, site)
	if err != nil {
		a.agentFailed(w, site, err)
		return
	}
	cur, err := liveFingerprint(site)
	if err != nil {
		a.log.Warn("backups: fingerprint", "id", site.ViewID, "err", err)
	}
	out := make([]backupVersion, 0, len(vs))
	for _, v := range vs {
		out = append(out, backupVersion{Snapshot: v.Snapshot, At: v.At, First: v.First, Kind: v.Kind,
			Files: v.Files, Bytes: v.Bytes, Current: cur != "" && v.Fingerprint == cur, Databases: v.Databases})
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, map[string]any{"available": true, "versions": out, "pending": pending})
}

// errOtherOwner says that a snapshot is of a time when the site was not its
// current owner's.
var errOtherOwner = errors.New("the snapshot is of another owner's time")

// snapshotLayout reads the site's meta.json in the snapshot: the folder of
// files/ its content was in, and whether it ran in Container mode. A snapshot
// whose settings name another owner than the site has now, or the same one
// before the site went away and came back, is errOtherOwner: when it was made
// does not say whose it is, once the instance was restored to an earlier day,
// or when the site changed hands while the backup ran.
func (a *API) snapshotLayout(ctx context.Context, site *store.Site, id string) (root string, container bool, err error) {
	b, err := a.snap.Meta(ctx, id, site.ViewID)
	if err != nil {
		return "", false, err
	}
	var m struct {
		Mode  string     `json:"mode"`
		Owner string     `json:"owner_account_id"`
		Since *time.Time `json:"owner_since"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return "", false, fmt.Errorf("the snapshot's meta.json: %w", err)
	}
	if m.Owner != site.Meta.OwnerAccountID || !sameInstant(m.Since, site.Meta.OwnerSince) {
		return "", false, errOtherOwner
	}
	root = "sites/" + site.ViewID + "/files/"
	if m.Mode == store.ModeViewer {
		root += "_raw/"
	}
	return root, m.Mode == store.ModeContainer, nil
}

// eachFile calls fn for every regular file of the version's tar under root,
// with its path relative to root — Sitebin's own markers left out (a site
// keeps its own, as on every replace). A stream cut short is an error.
func eachFile(tr *tar.Reader, root string, fn func(rel string, h *tar.Header, r io.Reader) error) error {
	return eachEntry(tr, root, func(rel string, h *tar.Header, r io.Reader) error {
		if h.Typeflag != tar.TypeReg {
			return nil
		}
		return fn(rel, h, r)
	})
}

// eachEntry is eachFile for every kind of entry: files, folders and links.
func eachEntry(tr *tar.Reader, root string, fn func(rel string, h *tar.Header, r io.Reader) error) error {
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("the snapshot's files: %w", err)
		}
		name := strings.TrimPrefix(path.Clean("/" + strings.TrimPrefix(h.Name, "./"))[1:], "/")
		rel, ok := strings.CutPrefix(name, root)
		if !ok || rel == "" || snapshots.IsMarker(rel) {
			continue
		}
		if err := fn(rel, h, tr); err != nil {
			return err
		}
	}
}

func (a *API) downloadBackup(w http.ResponseWriter, r *http.Request, site *store.Site) {
	if a.backupsOff(w) {
		return
	}
	ctx := r.Context()
	id := r.PathValue("snapshot")
	if _, err := a.offeredVersion(ctx, site, id); err != nil {
		a.agentFailed(w, site, err)
		return
	}
	if !a.backupDownloads.Allow(site.ViewID) {
		writeError(w, 429, "Too many downloads of this site's backups in a short time. Try again in a few minutes.")
		return
	}
	root, _, err := a.snapshotLayout(ctx, site, id)
	if err != nil {
		a.agentFailed(w, site, err)
		return
	}
	body, err := a.snap.Files(ctx, id, site.ViewID)
	if err != nil {
		a.agentFailed(w, site, err)
		return
	}
	defer body.Close()
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+site.ViewID+"-"+id+`.zip"`)
	w.Header().Set("Cache-Control", "no-store")
	zw := zipstream.NewWriter(w)
	err = eachFile(tar.NewReader(body), root, func(rel string, h *tar.Header, rd io.Reader) error {
		f, err := zw.CreateHeader(&zip.FileHeader{Name: rel, Method: zipstream.Method(rel), Modified: h.ModTime})
		if err != nil {
			return err
		}
		_, err = io.Copy(f, rd)
		return err
	})
	if err == nil {
		err = zw.Close()
	}
	if err != nil {
		// The ZIP has begun; cut short, it is unreadable, not wrong.
		a.log.Error("backups: download", "id", site.ViewID, "snapshot", id, "err", err)
		panic(http.ErrAbortHandler)
	}
}

// stageDumps reads the version's database dumps from its snapshot into rep,
// and answers the services they are of. Of a database the version has only the
// files of, the project's next start says so.
func (a *API) stageDumps(ctx context.Context, rep *store.Replacement, site *store.Site, v snapshots.Version) ([]string, error) {
	want := map[string]bool{}
	var need int64
	for _, d := range v.Databases {
		if d.Reason == "" {
			want[dbdump.Entry{Service: d.Service, Kind: d.Kind}.Name()] = true
			need += d.Bytes
			continue
		}
		e := dbdump.Entry{Service: d.Service, Kind: d.Kind, Reason: d.Reason}
		if note := e.Note(); note != "" {
			if err := rep.SaveNote(e, note); err != nil {
				return nil, err
			}
		}
	}
	if len(want) == 0 {
		return nil, nil
	}
	if free, err := diskFree(a.st.Root()); err == nil && free < uint64(need)+dumpReserve {
		return nil, &apiError{503, "The server has too little free disk space for this version's database, so nothing was restored."}
	}
	body, err := a.snap.Databases(ctx, v.Snapshot, site.ViewID)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	var got []string
	err = eachFile(tar.NewReader(body), dbdump.Dir+"/"+site.ViewID+"/", func(rel string, h *tar.Header, rd io.Reader) error {
		if !want[rel] {
			return nil
		}
		delete(want, rel)
		d, _ := dbdump.ParseName(rel)
		got = append(got, d.Service)
		return rep.SaveDump(rel, rd)
	})
	if err == nil && len(want) > 0 {
		err = errors.New("the snapshot lacks a dump its index names")
	}
	return got, err
}

// restoreBackup replaces the site's files with a version's, through the
// staged replace every upload uses. The work runs on a context the client
// leaving does not end: a container project must be running again after it.
func (a *API) restoreBackup(w http.ResponseWriter, r *http.Request, site *store.Site) {
	if a.backupsOff(w) {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 45*time.Minute)
	defer cancel()
	id := r.PathValue("snapshot")
	v, err := a.offeredVersion(ctx, site, id)
	if err != nil {
		a.agentFailed(w, site, err)
		return
	}
	root, snapContainer, err := a.snapshotLayout(ctx, site, id)
	if err != nil {
		a.agentFailed(w, site, err)
		return
	}
	if isContainer := site.Meta.Mode == store.ModeContainer; snapContainer != isContainer {
		if snapContainer {
			writeError(w, 409, "This version is of the site in Container mode: its folders hold the app's data. Switch the site to Container mode first, then restore it.")
		} else {
			writeError(w, 409, "This version is of the site before it ran in Container mode. Switch the site to Static first, then restore it.")
		}
		return
	}
	// Each restore takes a snapshot of the whole instance first.
	if !a.backupRestores.Allow(site.ViewID) {
		writeError(w, 429, "Too many restores of this site in a short time. Try again in a few minutes.")
		return
	}
	// The one-replace claim first: a site busy with an upload gets its 409
	// before a snapshot is taken for nothing.
	rep, err := a.st.BeginReplace(site)
	if err != nil {
		respondErr(w, err)
		return
	}
	defer rep.Abort()
	// Every restore can be undone: the files it replaces become a snapshot
	// first. No snapshot, no restore.
	taken, err := a.snap.BackupNow(ctx)
	if err != nil {
		a.log.Error("backups: snapshot before restore", "id", site.ViewID, "err", err)
		writeError(w, 503, "A snapshot of the current files could not be taken first, so nothing was restored. Try again in a few minutes.")
		return
	}
	// The snapshot can take minutes: what was decided above is checked
	// again now, before the container stops, and under the site lock at the
	// commit (Guard).
	still := a.restoreStillFits(site.Meta, a.actorOf(r), snapContainer)
	fresh, err := a.st.ByViewID(site.ViewID)
	if err != nil {
		respondErr(w, err)
		return
	}
	if err := still(fresh.Meta); err != nil {
		respondErr(w, err)
		return
	}
	site = fresh
	rep.Guard(still)
	body, err := a.snap.Files(ctx, id, site.ViewID)
	if err != nil {
		a.agentFailed(w, site, err)
		return
	}
	times := map[string]time.Time{}
	// A container site keeps what its app installed — executables, links
	// inside its tree (node_modules/.bin), empty folders — or its project
	// may not start again. Every other site gets plain files, as an upload.
	keepAll := site.Meta.Mode == store.ModeContainer
	err = eachEntry(tar.NewReader(body), root, func(rel string, h *tar.Header, rd io.Reader) error {
		switch h.Typeflag {
		case tar.TypeReg:
			if err := rep.SaveFile(rel, rd); err != nil {
				return err
			}
			times[rel] = h.ModTime
			if keepAll && h.Mode&0o111 != 0 {
				return rep.SetMode(rel, fs.FileMode(h.Mode))
			}
		case tar.TypeSymlink:
			if !keepAll {
				return nil
			}
			if err := rep.Symlink(rel, h.Linkname); errors.Is(err, store.ErrBadPath) && !errors.Is(err, store.ErrTooDeep) {
				a.log.Warn("backups: restore skipped a link that cannot be there", "id", site.ViewID, "path", rel)
			} else if err != nil {
				return err
			}
		case tar.TypeDir:
			if keepAll {
				return rep.Mkdir(rel)
			}
		}
		return nil
	})
	body.Close()
	if err != nil {
		a.log.Error("backups: restore stream", "id", site.ViewID, "snapshot", id, "err", err)
		if errors.Is(err, store.ErrTooLarge) || errors.Is(err, store.ErrTooManyFiles) || errors.Is(err, store.ErrBadPath) {
			respondErr(w, err)
			return
		}
		writeError(w, 502, "The version could not be read completely, so nothing was restored.")
		return
	}

	// Its databases' dumps, which the project's next start loads: a version
	// that has one is not restored without it.
	var dumped []string
	if keepAll {
		dumped, err = a.stageDumps(ctx, rep, site, v)
		var refused *apiError
		if errors.As(err, &refused) {
			respondErr(w, err)
			return
		}
		if err != nil {
			a.log.Error("backups: restore the databases' dumps", "id", site.ViewID, "snapshot", id, "err", err)
			writeError(w, 502, "The version's database could not be read completely, so nothing was restored.")
			return
		}
	}

	// A container project stops only now, right before its files change,
	// and runs again afterwards whatever happens.
	if fresh, err := a.st.ByViewID(site.ViewID); err != nil {
		respondErr(w, err)
		return
	} else if err := still(fresh.Meta); err != nil {
		respondErr(w, err)
		return
	} else {
		site = fresh
	}
	if site.Meta.Mode == store.ModeContainer {
		if rt, ok := containerRuntime(); ok {
			was := site.Meta.Container != nil && site.Meta.Container.Enabled
			if err := a.st.Update(site, func(m *store.Meta) error {
				if m.Container != nil {
					m.Container.Enabled = false
				}
				return nil
			}); err != nil {
				respondErr(w, err)
				return
			}
			if was {
				defer a.startAfterRestore(site, rt.Kick)
			}
			if err := rt.Stop(site.ViewID); err != nil {
				respondErr(w, a.notStopped(site, err, "The project could not be stopped, so nothing was restored."))
				return
			}
			// Nothing keeps anybody from starting it again before the commit,
			// which can take a minute (store.SetReclaimer): a project gets no
			// other files while it runs.
			rep.Guard(func(m store.Meta) error {
				if err := still(m); err != nil {
					return err
				}
				if m.Container != nil && m.Container.Enabled {
					return &apiError{409, "The project was started while the restore was getting ready, so nothing was restored."}
				}
				return nil
			})
			if err := a.st.Update(site, forgetHistories); err != nil {
				respondErr(w, err)
				return
			}
		}
	}
	if err := rep.Commit(); err != nil {
		noteOf(r).held = errors.Is(err, store.ErrHeld)
		respondErr(w, err)
		return
	}
	a.keepTimes(site, times)
	if err := a.syncViewerLayout(site); err != nil {
		respondErr(w, err)
		return
	}
	note := noteOf(r)
	note.files = len(times)
	note.detail = v.Kind + " snapshot of " + v.At.UTC().Format("2006-01-02 15:04 UTC")
	a.log.Info("site restored", "id", site.ViewID, "snapshot", id, "files", len(times), "before", taken.ID)
	resp := a.payloadFor(r, site)
	restored := map[string]any{"snapshot": id, "at": v.At, "files": len(times), "before": taken.ID}
	if len(dumped) > 0 {
		restored["databases"] = dumped
	}
	resp["restored"] = restored
	writeJSON(w, 200, resp)
}

// restoreStillFits answers the check a restore makes again after its
// snapshot and under the site lock at the commit: the site's type still
// matches the version's, it has not changed hands, and the caller still
// manages it (standingHolds's rules, on the meta.json given).
func (a *API) restoreStillFits(was store.Meta, act actor, snapContainer bool) func(store.Meta) error {
	return func(m store.Meta) error {
		if (m.Mode == store.ModeContainer) != snapContainer {
			return &apiError{409, "The site's type changed while the restore was getting ready, so nothing was restored."}
		}
		sameOwner, holds := standingNow(was, m, act)
		if !sameOwner {
			return &apiError{409, "The site changed hands while the restore was getting ready, so nothing was restored."}
		}
		if !holds {
			return &apiError{409, "You no longer manage this site, so nothing was restored."}
		}
		return nil
	}
}

// standingNow compares was, the site's meta as the gate saw it, with m, read
// again under the site lock: whether it still has the same owner, and whether
// act, whom the gate let in, still manages it.
func standingNow(was, m store.Meta, act actor) (sameOwner, holds bool) {
	sameOwner = m.OwnerAccountID == was.OwnerAccountID && sameInstant(m.OwnerSince, was.OwnerSince)
	return sameOwner, standingHolds(act, was, m)
}

func sameInstant(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

// forgetHistories takes the word of each of a project's databases that its
// history has no gap: a restore puts other data in its place.
func forgetHistories(m *store.Meta) error {
	if m.Container != nil {
		for i := range m.Container.Services {
			m.Container.Services[i].Unbroken = false
		}
	}
	return nil
}

// startAfterRestore runs a container project again, as Start does — unless
// its plan no longer allows containers, which leaves it stopped.
func (a *API) startAfterRestore(site *store.Site, kick func(string)) {
	if err := containerModeAllowed(site); err != nil {
		a.log.Warn("backups: project stays stopped after restore", "id", site.ViewID, "err", err)
		return
	}
	err := a.st.Update(site, func(m *store.Meta) error {
		if m.Container == nil {
			m.Container = &store.ContainerMeta{}
		}
		m.Container.Enabled = true
		m.Container.RestartSeq++
		m.Container.Status = store.ContainerStarting
		m.Container.Message = ""
		return nil
	})
	if err != nil {
		a.log.Error("backups: start after restore", "id", site.ViewID, "err", err)
		return
	}
	kick(site.ViewID)
}

// keepTimes gives the restored files their times from the snapshot, so the
// version restored is the current one again. Best effort: a time that cannot
// be set only costs the "current" mark. The times are the store's change of
// the site (ChangeContent), which a cluster follower refuses.
func (a *API) keepTimes(site *store.Site, times map[string]time.Time) {
	a.st.ChangeContent(site, false, func() error {
		root, err := a.st.OpenContentRoot(site)
		if err != nil {
			return err
		}
		defer root.Close()
		for rel, t := range times {
			root.Chtimes(rel, t, t)
		}
		return nil
	})
}
