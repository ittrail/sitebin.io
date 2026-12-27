package snapshots

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/internal/analytics"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/store"
)

// RestoreState is where the instance restore is. It is kept on disk, so the
// instance — which the restore stops — reads it once it runs again, and so
// an agent that stopped mid-way can put things right when it starts.
type RestoreState struct {
	State    string    `json:"state"` // idle preparing extracting stopping swapping starting done failed rolled-back
	Snapshot string    `json:"snapshot,omitempty"`
	Copy     string    `json:"copy,omitempty"` // restoring a kept copy instead of a snapshot
	Started  time.Time `json:"started,omitzero"`
	Finished time.Time `json:"finished,omitzero"`
	Message  string    `json:"message,omitempty"`
	// Incoming is the tree that becomes the data directory (an extraction
	// beside it, or the kept copy), and Previous the name the data from
	// before is kept as. Both are recorded before the first rename, so an
	// interrupted swap can be undone.
	Incoming string `json:"incoming,omitempty"`
	Previous string `json:"previous,omitempty"`
	// Failed is the name a switch back keeps the restored tree as, recorded
	// before its rename: a kept copy that went there gets its own cluster
	// folder back even when the agent stopped in the middle (Recover).
	Failed string `json:"failed,omitempty"`
	// Carry is the name of this restore's carry work folder beside the data
	// directory (carryCluster), recorded as soon as the folder is made:
	// Recover settles that one only. Another restore's may hold a kept
	// copy's own cluster folder, kept there on purpose.
	Carry string `json:"carry,omitempty"`
	// IncomingOrigin is how old the incoming tree's contents are (the
	// snapshot's time, or the copy's own origin).
	IncomingOrigin time.Time `json:"incoming_origin,omitzero"`
	// LiveOrigin is how old the running data's contents are when a restore
	// put them there; zero when they are simply the instance's own.
	LiveOrigin time.Time `json:"live_origin,omitzero"`
}

func (s RestoreState) running() bool {
	switch s.State {
	case "preparing", "extracting", "stopping", "swapping", "starting":
		return true
	}
	return false
}

// diskFree is analytics.DiskFree, swappable for a test.
var diskFree = analytics.DiskFree

// restoreHeadroom is the free space a restore keeps beyond the snapshot.
const restoreHeadroom = 1 << 30

func (a *Agent) restorePath() string { return filepath.Join(a.cfg.StateDir, "restore.json") }

func (a *Agent) saveRestore() {
	os.MkdirAll(a.cfg.StateDir, 0o700)
	b, _ := json.MarshalIndent(a.restore, "", "  ")
	tmp := a.restorePath() + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		os.Rename(tmp, a.restorePath())
	}
}

func (a *Agent) restoreState() RestoreState {
	a.restoreMu.Lock()
	defer a.restoreMu.Unlock()
	return a.restore
}

// update changes the restore's state under its lock and keeps it.
func (a *Agent) update(fn func(*RestoreState)) {
	a.restoreMu.Lock()
	defer a.restoreMu.Unlock()
	fn(&a.restore)
	a.saveRestore()
}

// step moves the restore to state and keeps it.
func (a *Agent) step(state, msg string) {
	a.update(func(s *RestoreState) {
		s.State = state
		if msg != "" {
			s.Message = msg
		}
		if !s.running() {
			s.Finished = a.cfg.Now().UTC()
		}
	})
	a.cfg.Log.Info("instance restore", "state", state, "msg", msg)
}

// Copy is a kept data tree: the data before a restore, or a restored tree
// that did not come up.
type Copy struct {
	Name string    `json:"name"`
	Kind string    `json:"kind"` // before-restore, failed-restore
	At   time.Time `json:"at"`   // when it was set aside
	// Origin is how old its contents are: a copy is deleted 30 days after
	// that, not after it was set aside — a restored 29-day-old snapshot
	// kept as a copy must not live another 30 days.
	Origin time.Time `json:"origin"`
}

func (a *Agent) parent() (string, string) {
	return filepath.Dir(a.cfg.DataDir), filepath.Base(a.cfg.DataDir)
}

const stampLayout = "20060102T150405Z"

// freeName answers <base>.<kind>-<stamp> for the first second from t on that
// names nothing in dir yet: two restores within one second (a switch back
// right after a restore) must not collide on a copy's name.
func freeName(dir, base, kind string, t time.Time) string {
	for i := 0; ; i++ {
		n := base + "." + kind + "-" + t.Add(time.Duration(i)*time.Second).UTC().Format(stampLayout)
		if _, err := os.Lstat(filepath.Join(dir, n)); errors.Is(err, os.ErrNotExist) || i >= 3600 {
			return n
		}
	}
}

// ---- the copies' origins, kept beside the restore's state ----

func (a *Agent) originsPath() string { return filepath.Join(a.cfg.StateDir, "copies.json") }

func (a *Agent) origins() map[string]time.Time {
	m := map[string]time.Time{}
	if b, err := os.ReadFile(a.originsPath()); err == nil {
		json.Unmarshal(b, &m)
	}
	return m
}

// setOrigin records (or, with a zero time, forgets) a copy's origin.
func (a *Agent) setOrigin(name string, t time.Time) {
	m := a.origins()
	if t.IsZero() {
		delete(m, name)
	} else {
		m[name] = t.UTC()
	}
	os.MkdirAll(a.cfg.StateDir, 0o700)
	b, _ := json.Marshal(m)
	tmp := a.originsPath() + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		os.Rename(tmp, a.originsPath())
	}
}

// liveOrigin is how old the running data's contents are: the time of what
// a restore put in place, else now.
func (a *Agent) liveOrigin(now time.Time) time.Time {
	if o := a.restoreState().LiveOrigin; !o.IsZero() {
		return o
	}
	return now
}

// copies lists the kept trees beside the data directory, newest first.
func (a *Agent) copies() []Copy {
	dir, base := a.parent()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	origins := a.origins()
	var out []Copy
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		for _, kind := range []string{"before-restore", "failed-restore"} {
			stamp, ok := strings.CutPrefix(e.Name(), base+"."+kind+"-")
			if !ok {
				continue
			}
			at, err := time.Parse(stampLayout, stamp)
			if err != nil {
				continue
			}
			origin := at
			if o, ok := origins[e.Name()]; ok && o.Before(at) {
				origin = o
			}
			out = append(out, Copy{Name: e.Name(), Kind: kind, At: at, Origin: origin})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
	return out
}

func (a *Agent) findCopy(name string) (Copy, bool) {
	for _, c := range a.copies() {
		if c.Name == name {
			return c, true
		}
	}
	return Copy{}, false
}

// pruneCopies removes kept trees whose contents are older than copyKeep,
// from the others the analytics salts that are past their days, which no copy
// may keep, and staging trees a crashed extraction left more than a day ago.
// Never while a restore runs.
func (a *Agent) pruneCopies() {
	if a.restoreState().running() {
		return
	}
	now := a.cfg.Now()
	dir, base := a.parent()
	for _, c := range a.copies() {
		if now.Sub(c.Origin) > copyKeep {
			if err := os.RemoveAll(filepath.Join(dir, c.Name)); err == nil {
				a.setOrigin(c.Name, time.Time{})
				a.cfg.Log.Info("instance restore: removed an expired copy", "copy", c.Name)
			}
			continue
		}
		if err := analytics.NewSalts(filepath.Join(dir, c.Name)).Prune(now); err != nil {
			a.cfg.Log.Warn("instance restore: a copy keeps analytics salts past their days", "copy", c.Name, "err", err)
		}
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		stamp, ok := strings.CutPrefix(e.Name(), base+".restore-")
		if !ok || !e.IsDir() {
			continue
		}
		if at, err := time.Parse(stampLayout, stamp); err == nil && now.Sub(at) > 24*time.Hour {
			os.RemoveAll(filepath.Join(dir, e.Name()))
		}
	}
}

func (a *Agent) handleCopies(w http.ResponseWriter, r *http.Request) {
	c := a.copies()
	if c == nil {
		c = []Copy{}
	}
	writeJSON(w, 200, c)
}

func (a *Agent) handleDeleteCopy(w http.ResponseWriter, r *http.Request) {
	c, ok := a.findCopy(r.PathValue("name"))
	if !ok {
		writeErr(w, 404, "no such copy")
		return
	}
	if a.restoreState().running() {
		writeErr(w, 409, "a restore is running")
		return
	}
	dir, _ := a.parent()
	if err := os.RemoveAll(filepath.Join(dir, c.Name)); err != nil {
		a.cfg.Log.Error("instance restore: delete copy", "copy", c.Name, "err", err)
		writeErr(w, 500, "the copy could not be deleted")
		return
	}
	a.setOrigin(c.Name, time.Time{})
	a.cfg.Log.Info("instance restore: copy deleted", "copy", c.Name)
	writeJSON(w, 200, map[string]string{"status": "deleted"})
}

func (a *Agent) handleRestoreState(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, a.restoreState())
}

func (a *Agent) handleInstanceRestore(w http.ResponseWriter, r *http.Request) {
	if a.refusedHere(w, "instance restore") {
		return
	}
	var body struct {
		Snapshot string `json:"snapshot"`
		Copy     string `json:"copy"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil || (body.Snapshot == "") == (body.Copy == "") {
		writeErr(w, 400, `body must be {"snapshot": "<id>"} or {"copy": "<name>"}`)
		return
	}
	var src Snapshot
	var cp Copy
	if body.Snapshot != "" {
		s, err := a.find(r.Context(), body.Snapshot)
		if err != nil {
			a.failed(w, err)
			return
		}
		src = s
	} else {
		c, ok := a.findCopy(body.Copy)
		if !ok {
			writeErr(w, 404, "no such copy")
			return
		}
		cp = c
	}
	a.restoreMu.Lock()
	if a.restore.running() {
		a.restoreMu.Unlock()
		writeErr(w, 409, "a restore is already running")
		return
	}
	live := a.restore.LiveOrigin
	a.restore = RestoreState{State: "preparing", Snapshot: src.ID, Copy: cp.Name, Started: a.cfg.Now().UTC(), LiveOrigin: live}
	a.saveRestore()
	st := a.restore
	a.restoreWG.Add(1)
	a.restoreMu.Unlock()
	go func() {
		defer a.restoreWG.Done()
		a.runRestore(context.Background(), src, cp)
	}()
	writeJSON(w, 202, st)
}

// WaitRestore waits up to max for a running instance restore: the agent
// must not stop half-way through a swap (systemd's TimeoutStopSec allows it).
func (a *Agent) WaitRestore(max time.Duration) {
	done := make(chan struct{})
	go func() { a.restoreWG.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(max):
		a.cfg.Log.Error("instance restore: still running at shutdown; the next start puts it right")
	}
}

// nodeOf is the id of the cluster node whose data directory tree is, "" for a
// single instance's.
func nodeOf(tree string) (string, error) {
	b, err := os.ReadFile(filepath.Join(tree, filepath.FromSlash(store.ClusterNodeFile)))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	var id struct {
		NodeID string `json:"node_id"`
	}
	if err == nil {
		err = json.Unmarshal(b, &id)
	}
	if err == nil && id.NodeID == "" {
		err = errors.New("it names no node")
	}
	if err != nil {
		return "", fmt.Errorf("which cluster node this is cannot be told: %s: %w", store.ClusterNodeFile, err)
	}
	return id.NodeID, nil
}

// removeManaged removes every site container of the node whose data was in tree
// before the restore, trying a few times: a survivor would keep its mounts into
// the tree being swapped out. Another node may run on the same Engine.
func (a *Agent) removeManaged(ctx context.Context, tree string) error {
	node, err := nodeOf(tree)
	if err != nil {
		return err
	}
	for i := 0; i < 3; i++ {
		if _, err = a.cfg.Docker.RemoveManaged(ctx, node); err == nil {
			return nil
		}
		time.Sleep(time.Duration(i+1) * 500 * time.Millisecond)
	}
	return err
}

// runRestore restores the instance to snapshot src, or to the kept copy cp:
// the new tree is made beside the data directory, the instance is stopped
// with every container of its sites, a cluster member's own cluster folder
// is carried into the new tree (carryCluster), the two trees swap names, and
// the instance starts again — switching back when it does not become
// healthy.
func (a *Agent) runRestore(ctx context.Context, src Snapshot, cp Copy) {
	dir, base := a.parent()
	now := a.cfg.Now()
	// What carrying this node's cluster folder over writes (carryCluster):
	// it needs room beside the data like the snapshot does.
	carry, err := carrySize(a.cfg.DataDir)
	if err != nil {
		a.step("failed", "The node's cluster folder could not be read: "+err.Error()+". Nothing was changed.")
		return
	}
	var incoming string   // the tree that becomes the data directory
	var warnings []string // of its extraction
	origin := src.At
	if cp.Name != "" {
		incoming = filepath.Join(dir, cp.Name)
		origin = cp.Origin
		if carry > 0 {
			if free, err := diskFree(dir); err == nil && free < uint64(carry)+restoreHeadroom {
				a.step("failed", fmt.Sprintf("Not enough space: carrying this node's cluster folder over needs about %d MB, %d MB are free. Nothing was changed.", (carry+restoreHeadroom)>>20, free>>20))
				return
			}
		}
	} else {
		// The whole snapshot's size — Git repositories, accounts and
		// analytics too, not only the sites' files the index sums.
		// A file can be a hole for the most part, and its size anything.
		add := func(a, b int64) int64 { return min(a, math.MaxInt64-restoreHeadroom-carry-b) + b }
		var size int64
		sites := map[string]int64{}
		if err := a.cfg.Source.Walk(ctx, src.ID, "", func(it Item) error {
			if it.Regular {
				size = add(size, it.Size)
				if p := strings.SplitN(it.Path, "/", 3); len(p) == 3 && p[0] == "sites" {
					sites[p[1]] = add(sites[p[1]], it.Size)
				}
			}
			return nil
		}); err != nil {
			a.step("failed", "The snapshot could not be read: "+err.Error()+". Nothing was changed.")
			return
		}
		if free, err := diskFree(dir); err == nil && free < uint64(size+carry)+restoreHeadroom {
			what := "the snapshot needs"
			if carry > 0 {
				what = "the snapshot and this node's cluster folder need"
			}
			largest := ""
			for s, n := range sites {
				if largest == "" || n > sites[largest] || n == sites[largest] && s < largest {
					largest = s
				}
			}
			if largest != "" {
				largest = fmt.Sprintf(" Its largest site is sites/%.100s with %d MB.", largest, sites[largest]>>20)
			}
			a.step("failed", fmt.Sprintf("Not enough space: %s about %d MB, %d MB are free. Nothing was changed.%s", what, (size+carry+restoreHeadroom)>>20, free>>20, largest))
			return
		}
		incoming = filepath.Join(dir, freeName(dir, base, "restore", now))
		a.update(func(s *RestoreState) { s.Incoming = filepath.Base(incoming) })
		a.step("extracting", "")
		if warnings, err = a.extract(ctx, src.ID, incoming); err != nil {
			os.RemoveAll(incoming)
			a.cfg.Log.Error("instance restore: extract", "err", err)
			a.step("failed", "The snapshot could not be read: "+err.Error()+". Nothing was changed.")
			return
		}
	}
	// a staging tree is ours to remove on a way out; a kept copy is not
	dropIncoming := func() {
		if cp.Name == "" {
			os.RemoveAll(incoming)
		}
	}
	unlock, err := lockFile(a.cfg.BackupLock, 30*time.Minute)
	if err != nil {
		dropIncoming()
		a.step("failed", "A backup run held its lock for too long: "+err.Error()+". Nothing was changed.")
		return
	}
	defer unlock()

	a.step("stopping", "")
	if err := a.cfg.Docker.Stop(ctx, a.cfg.Container); err != nil {
		dropIncoming()
		a.cfg.Docker.Start(ctx, a.cfg.Container)
		a.step("failed", "The instance could not be stopped: "+err.Error()+". Nothing was changed.")
		return
	}
	if err := a.removeManaged(ctx, a.cfg.DataDir); err != nil {
		dropIncoming()
		a.cfg.Docker.Start(ctx, a.cfg.Container)
		a.step("failed", "The site containers could not be removed ("+err.Error()+"), so the data was not swapped. Nothing was changed; the instance runs again.")
		return
	}
	// A cluster member keeps its own cluster folder, copied only now that
	// nothing changes it any more; a node that is no member takes only the
	// incoming tree's cluster/id.
	c, err := carryCluster(a.cfg.DataDir, incoming, func(work string) {
		a.update(func(s *RestoreState) { s.Carry = filepath.Base(work) })
	})
	if err != nil {
		dropIncoming()
		a.cfg.Docker.Start(ctx, a.cfg.Container)
		a.step("failed", "The node's cluster folder could not be carried over: "+err.Error()+". Nothing was changed; the instance runs again.")
		return
	}
	// settle ends the carry on every way out but success: a kept copy gets
	// its own cluster folder back wherever it is now (tree; "" when it
	// stays the data), and an extracted tree's goes or stays with it.
	settle := func(tree string) string {
		if cp.Name == "" || tree == "" {
			c.done()
			return ""
		}
		if err := c.undo(tree); err != nil {
			a.cfg.Log.Error("instance restore: the copy's own cluster folder could not be put back", "err", err)
			return " The copy's own cluster folder could not be put back: " + err.Error() + "."
		}
		return ""
	}

	previous := freeName(dir, base, "before-restore", now)
	prevOrigin := a.liveOrigin(now)
	a.update(func(s *RestoreState) {
		s.Incoming, s.Previous, s.IncomingOrigin = filepath.Base(incoming), previous, origin
	})
	a.step("swapping", "")
	if err := os.Rename(a.cfg.DataDir, filepath.Join(dir, previous)); err != nil {
		note := settle(incoming)
		dropIncoming()
		a.cfg.Docker.Start(ctx, a.cfg.Container)
		a.update(func(s *RestoreState) { s.Previous = "" })
		a.step("failed", "The data directory could not be moved aside: "+err.Error()+". The instance runs on its data as before."+note)
		return
	}
	a.setOrigin(previous, prevOrigin)
	if err := os.Rename(incoming, a.cfg.DataDir); err != nil {
		os.Rename(filepath.Join(dir, previous), a.cfg.DataDir)
		a.setOrigin(previous, time.Time{})
		note := settle(incoming)
		dropIncoming()
		a.cfg.Docker.Start(ctx, a.cfg.Container)
		a.update(func(s *RestoreState) { s.Previous = "" })
		a.step("failed", "The restored tree could not be put in place: "+err.Error()+". The instance runs on its data as before."+note)
		return
	}
	if cp.Name != "" {
		a.setOrigin(cp.Name, time.Time{}) // it is the data now, no longer a copy
	}

	a.step("starting", "")
	if err := a.startHealthy(ctx); err == nil {
		what := "the snapshot of " + src.At.UTC().Format("2 Jan 2006, 15:04 UTC")
		if cp.Name != "" {
			what = "the copy " + cp.Name
		}
		c.done()
		a.update(func(s *RestoreState) { s.LiveOrigin = origin })
		a.step("done", "The instance runs on "+what+". The data from before is kept as "+previous+" for 30 days."+shown(warnings))
		return
	} else {
		a.cfg.Log.Error("instance restore: not healthy, switching back", "err", err)
		a.rollBack(ctx, err.Error(), settle)
	}
}

// rollBack puts the data from before back after the restored tree did not
// come up, keeping the restored tree as a failed copy; settle ends the
// restore's carry with that copy (runRestore).
func (a *Agent) rollBack(ctx context.Context, why string, settle func(tree string) string) {
	dir, base := a.parent()
	st := a.restoreState()
	a.cfg.Docker.Stop(ctx, a.cfg.Container)
	note := ""
	if err := a.removeManaged(ctx, filepath.Join(dir, st.Previous)); err != nil {
		note = " Some site containers could not be removed (" + err.Error() + "); restart their projects."
	}
	failed := freeName(dir, base, "failed-restore", a.cfg.Now())
	a.update(func(s *RestoreState) { s.Failed = failed })
	if err := os.Rename(a.cfg.DataDir, filepath.Join(dir, failed)); err == nil {
		a.setOrigin(failed, st.IncomingOrigin)
		note = settle(filepath.Join(dir, failed)) + note
	} else {
		note = settle("") + note
	}
	if err := os.Rename(filepath.Join(dir, st.Previous), a.cfg.DataDir); err != nil {
		a.step("failed", "The restored instance did not become healthy ("+why+"), and switching back failed: "+err.Error()+". The previous data is "+st.Previous+"."+note)
		return
	}
	a.setOrigin(st.Previous, time.Time{})
	a.update(func(s *RestoreState) { s.Previous = "" })
	if err := a.startHealthy(ctx); err != nil {
		a.step("failed", "The restored instance did not become healthy, and after switching back the instance does not either: "+err.Error()+"."+note)
		return
	}
	a.step("rolled-back", "The restored instance did not become healthy ("+why+"), so the previous data is back in place. The restored tree is kept as "+failed+" for 30 days."+note)
}

// Recover puts right an instance restore the agent did not live to finish
// (a restart, a crash): the data the instance needs is put back in place if
// a swap was cut in half, and the instance is started whatever the state.
// Run calls it first.
func (a *Agent) Recover(ctx context.Context) {
	st := a.restoreState()
	if !st.running() {
		return
	}
	dir, _ := a.parent()
	exists := func(name string) bool {
		if name == "" {
			return false
		}
		_, err := os.Lstat(filepath.Join(dir, name))
		return err == nil
	}
	_, dataErr := os.Lstat(a.cfg.DataDir)
	data := dataErr == nil
	msg := ""
	// copyAt is where the kept copy this restore was for is now, when the
	// restore does not stand: it gets its own cluster folder back from a
	// carry's work folder (settleCarries).
	copyAt := ""
	if st.Copy != "" {
		copyAt = filepath.Join(dir, st.Copy)
	}
	switch {
	case !data && exists(st.Previous):
		// cut between the two renames: the data from before goes back
		if err := os.Rename(filepath.Join(dir, st.Previous), a.cfg.DataDir); err != nil {
			msg = "The agent stopped while swapping, and the data could not be put back: " + err.Error() + ". The data from before is " + st.Previous + "."
			break
		}
		a.setOrigin(st.Previous, time.Time{})
		msg = "The agent stopped while swapping the data. The data from before is back in place; nothing was restored."
	case st.State == "swapping" && data && exists(st.Previous):
		// both renames done, never started: the data from before goes back
		a.cfg.Docker.Stop(ctx, a.cfg.Container)
		a.removeManaged(ctx, filepath.Join(dir, st.Previous))
		failed := freeName(dir, filepath.Base(a.cfg.DataDir), "failed-restore", a.cfg.Now())
		if err := os.Rename(a.cfg.DataDir, filepath.Join(dir, failed)); err == nil {
			a.setOrigin(failed, st.IncomingOrigin)
			if copyAt != "" {
				copyAt = filepath.Join(dir, failed)
			}
		} else {
			copyAt = "" // the copy is still the data
		}
		if err := os.Rename(filepath.Join(dir, st.Previous), a.cfg.DataDir); err != nil {
			msg = "The agent stopped after swapping, and the data from before could not be put back: " + err.Error() + ". It is " + st.Previous + "."
			break
		}
		a.setOrigin(st.Previous, time.Time{})
		msg = "The agent stopped after swapping the data, before the instance started. The data from before is back in place; the restored tree is kept as " + failed + "."
	case st.State == "starting":
		// in place and being started: it stays, and starts
		copyAt = ""
		a.update(func(s *RestoreState) { s.LiveOrigin = s.IncomingOrigin })
		msg = "The agent stopped while the restored instance was starting. It runs on the restored data; the data from before is kept as " + st.Previous + "."
	default:
		// before any swap: a staging tree goes, nothing else changed
		if strings.Contains(st.Incoming, ".restore-") && exists(st.Incoming) {
			os.RemoveAll(filepath.Join(dir, st.Incoming))
		}
		msg = "The agent stopped during this restore, before anything was swapped. Nothing was changed."
	}
	if st.Copy != "" && exists(st.Failed) {
		// a switch back had moved the copy aside when the agent stopped
		copyAt = filepath.Join(dir, st.Failed)
	}
	msg += a.settleCarries(st.Carry, copyAt)
	if err := a.cfg.Docker.Start(ctx, a.cfg.Container); err != nil {
		msg += " The instance could not be started: " + err.Error() + "."
	}
	a.step("failed", msg)
}

// settleCarries settles the carry work folder own (RestoreState.Carry) of a
// restore the agent did not live to finish: it holds copies of the node's
// keys, and for a kept copy the copy's own cluster folder. That copy, at
// copyAt (where it is now; "" when the restore stands or was of a
// snapshot), first gets its own cluster folder back; then the folder goes.
// One that cannot give it back stays.
//
// Every other carry work folder beside the data directory belongs to
// another restore, or to this one when an older state did not name it
// (own ""). One that holds a kept copy's own cluster folder (carryReplaced)
// was kept on purpose, and its restore named it to the operator: it is
// never moved or removed, only named in one WARN line. One without it holds
// nothing but copies of the live keys and goes.
//
// The answer is a sentence for the restore's message naming what stays.
func (a *Agent) settleCarries(own, copyAt string) string {
	dir, base := a.parent()
	ents, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	if copyAt != "" {
		if ok, err := present(copyAt); err != nil || !ok {
			copyAt = "" // nothing to put back into
		}
	}
	note := ""
	var kept, keptNames []string
	for _, e := range ents {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), carryWorkPrefix(base)) {
			continue
		}
		work := filepath.Join(dir, e.Name())
		if own == "" || e.Name() != own {
			if holds, err := present(filepath.Join(work, carryReplaced)); err != nil || holds {
				kept, keptNames = append(kept, work), append(keptNames, e.Name())
				continue
			}
			os.RemoveAll(work)
			continue
		}
		if copyAt != "" {
			if err := undoCarry(work, copyAt); err != nil {
				a.cfg.Log.Error("instance restore: a kept copy's own cluster folder could not be put back", "copy", copyAt, "err", err)
				note += " The copy's own cluster folder could not be put back (" + err.Error() + "); it is kept in " + e.Name() + "."
				continue
			}
		}
		os.RemoveAll(work)
	}
	if len(kept) > 0 {
		why := "another restore kept them, each holding a kept copy's own cluster folder"
		if own == "" {
			why = "the restore's state names no carry folder, and each holds a kept copy's own cluster folder"
		}
		a.cfg.Log.Warn("instance restore: carry work folders left in place", "why", why, "folders", strings.Join(kept, ", "))
		note += " Left in place, as each holds a kept copy's own cluster folder: " + strings.Join(keptNames, ", ") + "."
	}
	return note
}

// carryWorkPrefix starts the name of a carry's work folder beside the data
// directory <base>: never a kept copy's name (copies), and how Recover finds
// one an agent did not live to settle.
func carryWorkPrefix(base string) string { return base + ".cluster-carry-" }

// A carry's work folder holds, by these names: the cluster folder it puts in
// place (store.ClusterDir, until it is placed), the marker that it is
// complete and about to be placed (carryPlacing), and the incoming tree's
// own cluster/ once that is moved aside (carryReplaced).
const (
	carryPlacing  = "placing"
	carryReplaced = "replaced"
)

// carried is what carryCluster put in place. Its work folder keeps the
// incoming tree's own cluster/ until the restore stands, so that a kept copy
// the restore does not keep gets it back: the copy is not the restore's to
// change. A zero carried put nothing in place.
type carried struct{ work string }

// done drops the work folder, with what it kept: the restore stands, or the
// incoming tree goes whole.
func (c carried) done() {
	if c.work != "" {
		os.RemoveAll(c.work)
	}
}

// undo puts the incoming tree's own cluster/ back into tree, where that
// tree is now, and drops the work folder. On an error the work folder
// stays, and the error names it.
func (c carried) undo(tree string) error {
	if c.work == "" {
		return nil
	}
	if err := undoCarry(c.work, tree); err != nil {
		return fmt.Errorf("%w; the tree's own cluster folder is kept in %s", err, c.work)
	}
	os.RemoveAll(c.work)
	return nil
}

// undoCarry puts back what the carry in the work folder work changed in
// tree, from what the work folder holds, so that it can be run again after
// a crash at any point: a carried folder in place goes back into the work
// folder, then the tree's own cluster/ out of it.
func undoCarry(work, tree string) error {
	target := filepath.Join(tree, store.ClusterDir)
	staged := filepath.Join(work, store.ClusterDir)
	placing, err := present(filepath.Join(work, carryPlacing))
	if err != nil {
		return err
	}
	unplaced, err := present(staged)
	if err != nil {
		return err
	}
	if placing && !unplaced {
		if err := os.Rename(target, staged); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	aside := filepath.Join(work, carryReplaced)
	if own, err := present(aside); err != nil {
		return err
	} else if own {
		return os.Rename(aside, target)
	}
	return nil
}

// present reports whether p exists; an error but "it does not" is returned.
func present(p string) (bool, error) {
	_, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// carryCluster keeps a node's cluster folder through an instance restore,
// and answers what it put in place.
//
// When the live data directory is a member's (it holds
// store.ClusterStateFile), the incoming tree's cluster/ — whatever the
// snapshot or the kept copy holds there — gives way to a copy of the live
// one: the id, the state, the keys, the peers, the inbox and the
// set-asides, without node/journal and node/staging, which record writes
// the restored data does not hold. cluster/restored is written into it, so
// the node's next start as the writer begins a new epoch. When it is not, an
// incoming cluster/ that holds more than cluster/id gives way to one with
// only that id: a copy kept from before the node left its cluster must not
// bring that membership back (an archive's extraction already leaves it
// out). Beside the id goes the list of the databases that did not stay in this
// folder when it left (store.ClusterNotHereDir), the live one's entries and the
// incoming ones: without it a project would start on an empty database. An entry
// too many does no harm, as it ends once its database is there. An incoming tree
// with nothing more, and no live list, is left exactly as it is. On a
// node that is no member, the incoming tree's cluster/id becomes the
// installation's id, so a tree whose cluster/ is no folder, or whose
// cluster/id is no regular file (a link, a folder), is refused with nothing
// changed (checkIncomingCluster): taken, its next start would mint a new id
// and orphan the licence bound to the old one.
//
// It runs once the instance is stopped and its containers are gone: until
// then the state, the join tokens and the peers keep changing. The new
// folder is made beside the incoming tree and put in place by renames, the
// incoming tree's own kept aside (carried), so a failure leaves the
// incoming tree as it was, and the live one is only ever read. record, when
// set, is told the work folder as soon as it is made, before anything is
// moved (RestoreState.Carry).
func carryCluster(live, incoming string, record func(work string)) (carried, error) {
	member, err := present(filepath.Join(live, filepath.FromSlash(store.ClusterStateFile)))
	if err != nil {
		return carried{}, err
	}
	var list []string
	if !member {
		if err := checkIncomingCluster(incoming); err != nil {
			return carried{}, err
		}
		for _, tree := range []string{live, incoming} {
			entries, err := notHere(tree)
			if err != nil {
				return carried{}, fmt.Errorf("the list of the databases that are not in this folder cannot be read: %w", err)
			}
			list = append(list, entries...)
		}
		if more, err := holdsMoreThanTheID(incoming); err != nil || !more && len(list) == 0 {
			return carried{}, err
		}
	}
	work, err := os.MkdirTemp(filepath.Dir(incoming), carryWorkPrefix(filepath.Base(live)))
	if err != nil {
		return carried{}, err
	}
	if record != nil {
		record(work)
	}
	c := carried{work: work}
	placed := false
	defer func() {
		if !placed {
			c.done()
		}
	}()
	staged := filepath.Join(work, store.ClusterDir)
	if member {
		if err := copyClusterFolder(filepath.Join(live, store.ClusterDir), staged); err != nil {
			return carried{}, err
		}
		folder, err := os.Lstat(staged)
		if err != nil {
			return carried{}, err
		}
		if err := store.WriteClusterRestored(work, time.Now()); err != nil {
			return carried{}, err
		}
		if err := keepOwner(filepath.Join(work, filepath.FromSlash(store.ClusterRestoredFile)), folder); err != nil {
			return carried{}, err
		}
		// the marker moved the folder's time; it gets the live one's again
		if err := keepAttributes(staged, folder); err != nil {
			return carried{}, err
		}
	} else if err := idAndList(live, incoming, staged, list); err != nil {
		return carried{}, err
	}
	if err := os.WriteFile(filepath.Join(work, carryPlacing), nil, 0o600); err != nil {
		return carried{}, err
	}

	target := filepath.Join(incoming, store.ClusterDir)
	if err := os.Rename(target, filepath.Join(work, carryReplaced)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return carried{}, err
	}
	if err := os.Rename(staged, target); err != nil {
		if uerr := undoCarry(work, incoming); uerr != nil {
			placed = true // keep the work folder: it holds the tree's own folder
			return carried{}, fmt.Errorf("%w; the incoming tree's own cluster folder could not be put back, it is %s", err, filepath.Join(work, carryReplaced))
		}
		return carried{}, err
	}
	placed = true
	return c, nil
}

// checkIncomingCluster refuses an incoming tree whose cluster/ is there but
// no folder, or whose cluster/id is there but no regular file: on a node
// that is no member that id is the installation's, and nothing is ever
// followed to find it. A tree without either is fine.
func checkIncomingCluster(tree string) error {
	folder := filepath.Join(tree, store.ClusterDir)
	fi, err := os.Lstat(folder)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("the incoming tree's %s is not a folder", store.ClusterDir)
	}
	fi, err = os.Lstat(filepath.Join(folder, path.Base(store.ClusterIDFile)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("the incoming tree's %s is not a file", store.ClusterIDFile)
	}
	return nil
}

// holdsMoreThanTheID reports whether tree's cluster/ holds anything but
// cluster/id.
func holdsMoreThanTheID(tree string) (bool, error) {
	ents, err := os.ReadDir(filepath.Join(tree, store.ClusterDir))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, e := range ents {
		if e.Name() != path.Base(store.ClusterIDFile) {
			return true, nil
		}
	}
	return false, nil
}

// notHere are the entries, <view id>/<folder>, of a tree's list of databases
// that are not in it (store.ClusterNotHereDir). What is no entry is passed over,
// and no link is followed. A list that cannot be read is an error.
func notHere(tree string) ([]string, error) {
	dir := filepath.Join(tree, filepath.FromSlash(store.ClusterNotHereDir))
	sites, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if fi, lerr := os.Lstat(dir); err == nil && lerr == nil && !fi.IsDir() {
		err = fmt.Errorf("%s is not a folder", dir)
	} else if err == nil {
		err = lerr
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, s := range sites {
		if !s.IsDir() || !ids.ValidID(s.Name()) {
			continue
		}
		entries, err := os.ReadDir(filepath.Join(dir, s.Name()))
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if !e.Type().IsRegular() || !store.ValidVolumeFolder(e.Name()) {
				continue
			}
			fi, err := e.Info()
			if err != nil {
				return nil, err
			}
			if fi.Size() == 0 {
				out = append(out, s.Name()+"/"+e.Name())
			}
		}
	}
	return out, nil
}

// idAndList makes dst a cluster folder like incoming's (mode, time, owner), or
// like live's when there is none, that holds only incoming's cluster/id, if it
// has one, and list as store.ClusterNotHereDir. An incoming cluster/ that is no
// folder, or whose id is no regular file, is an error (checkIncomingCluster):
// the id is never dropped and nothing is followed.
func idAndList(live, incoming, dst string, list []string) error {
	if err := checkIncomingCluster(incoming); err != nil {
		return err
	}
	src := filepath.Join(incoming, store.ClusterDir)
	folder, err := os.Lstat(src)
	if errors.Is(err, fs.ErrNotExist) {
		folder, err = os.Lstat(filepath.Join(live, store.ClusterDir))
	}
	if err != nil {
		return err
	}
	if err := os.Mkdir(dst, 0o700); err != nil {
		return err
	}
	id := path.Base(store.ClusterIDFile)
	if fi, err := os.Lstat(filepath.Join(src, id)); err == nil {
		if err := copyFileLike(filepath.Join(src, id), filepath.Join(dst, id), fi); err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, entry := range list {
		if err := addNotHere(dst, entry, folder); err != nil {
			return err
		}
	}
	return keepAttributes(dst, folder)
}

// addNotHere adds one entry to the list in the cluster folder dst, with the
// owner that folder describes.
func addNotHere(dst, entry string, folder fs.FileInfo) error {
	top := filepath.Join(dst, path.Base(store.ClusterNotHereDir))
	file := filepath.Join(top, filepath.FromSlash(entry))
	for _, dir := range []string{top, filepath.Dir(file)} {
		if err := os.Mkdir(dir, 0o700); errors.Is(err, fs.ErrExist) {
			continue
		} else if err != nil {
			return err
		}
		if err := keepOwner(dir, folder); err != nil {
			return err
		}
	}
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		return err
	}
	return keepOwner(file, folder)
}

// walkCarried calls fn for every entry of the cluster folder src that a
// carry copies, src itself first: all of it but the node's journal and
// staging area. Nothing is followed: a link is reported as a link.
func walkCarried(src string, fn func(p, rel string, fi fs.FileInfo) error) error {
	left := map[string]bool{}
	for _, d := range []string{store.ClusterJournalDir, store.ClusterStagingDir} {
		left[strings.TrimPrefix(d, store.ClusterDir+"/")] = true
	}
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		if left[filepath.ToSlash(rel)] {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if rel == "." && !fi.IsDir() {
			return fmt.Errorf("%s is not a folder", store.ClusterDir)
		}
		return fn(p, rel, fi)
	})
}

// carrySize is how many bytes a carry of the live data directory's cluster
// folder writes: its regular files but the journal and staging area, a
// hard-linked group once where the carry keeps it one (fileID). 0 when live
// is no member.
func carrySize(live string) (int64, error) {
	member, err := present(filepath.Join(live, filepath.FromSlash(store.ClusterStateFile)))
	if err != nil || !member {
		return 0, err
	}
	var n int64
	seen := map[[2]uint64]bool{}
	err = walkCarried(filepath.Join(live, store.ClusterDir), func(_, _ string, fi fs.FileInfo) error {
		if !fi.Mode().IsRegular() {
			return nil
		}
		if id, shared := fileID(fi); shared {
			if seen[id] {
				return nil
			}
			seen[id] = true
		}
		n += fi.Size()
		return nil
	})
	return n, err
}

// copyClusterFolder copies the cluster folder src to dst, which must not
// exist yet, without the node's journal and staging area (walkCarried).
// What a set-aside keeps below cluster/diverged/ comes through as it
// is:
//   - a link is made again as a link with the same target, never followed
//     (a container site's node_modules/.bin holds them), and gets the
//     source's owner;
//   - the names of a hard-linked file stay one file in the copy (the
//     set-aside keeps large files so), made by a hard link within the copy,
//     never to the live file; where a hard link cannot be made, the name
//     gets a copy of its own;
//   - folders and regular files keep their mode, modification time and
//     owner, every file synced; the folders' attributes are set last, the
//     deepest first, as every write into a folder moves its time.
//
// Anything else is an error, never skipped in silence: a node's identity is
// not copied in part.
func copyClusterFolder(src, dst string) error {
	type folder struct {
		path string
		fi   fs.FileInfo
	}
	var folders []folder
	firsts := map[[2]uint64]string{} // a hard-linked group's first copy
	err := walkCarried(src, func(p, rel string, fi fs.FileInfo) error {
		out := filepath.Join(dst, rel)
		switch {
		case fi.IsDir():
			if err := os.Mkdir(out, 0o700); err != nil {
				return err
			}
			folders = append(folders, folder{out, fi})
			return nil
		case fi.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			if err := os.Symlink(target, out); err != nil {
				return err
			}
			return keepOwner(out, fi)
		case fi.Mode().IsRegular():
			id, shared := fileID(fi)
			if first, ok := firsts[id]; shared && ok {
				if err := os.Link(first, out); err == nil {
					return nil
				}
			}
			if err := copyFileLike(p, out, fi); err != nil {
				return err
			}
			if _, ok := firsts[id]; shared && !ok {
				firsts[id] = out
			}
			return nil
		}
		return fmt.Errorf("%s/%s is not a file, folder or link", store.ClusterDir, filepath.ToSlash(rel))
	})
	if err != nil {
		return err
	}
	for i := len(folders) - 1; i >= 0; i-- {
		if err := keepAttributes(folders[i].path, folders[i].fi); err != nil {
			return err
		}
	}
	return nil
}

// copyFileLike copies the regular file src, which fi describes, to the new
// file dst, synced, with fi's mode, owner and modification time.
func copyFileLike(src, dst string, fi fs.FileInfo) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return keepAttributes(dst, fi)
}

// keepAttributes gives p the owner, the mode and the modification time fi
// describes; the owner first, as a change of owner may clear mode bits.
func keepAttributes(p string, fi fs.FileInfo) error {
	if err := keepOwner(p, fi); err != nil {
		return err
	}
	if err := os.Chmod(p, fi.Mode().Perm()); err != nil {
		return err
	}
	return os.Chtimes(p, fi.ModTime(), fi.ModTime())
}

// shown is an extraction's warnings as the end of the restore's result. The
// agent's log has them all.
func shown(warnings []string) (s string) {
	const most = 5
	for i, w := range warnings {
		if i == most {
			return s + fmt.Sprintf(" %d more are in the agent's log.", len(warnings)-most)
		}
		s += " " + w
	}
	return s
}

// extract writes snapshot id's whole tree into dst.
func (a *Agent) extract(ctx context.Context, id, dst string) (warnings []string, err error) {
	pr, pw := io.Pipe()
	errc := make(chan error, 1)
	go func() {
		err := a.cfg.Source.Tar(ctx, id, nil, pw)
		pw.CloseWithError(err)
		errc <- err
	}()
	warnings, exErr := a.cfg.Extract(dst, pr)
	if exErr == nil {
		// A tar reader stops at the end-of-archive marker; Borg's export-tar
		// (Python's tarfile) pads the stream after it to a full record. The
		// rest is read and dropped, or the writer fails on a closed pipe and
		// a complete extraction would be reported as a broken one.
		io.Copy(io.Discard, pr)
	}
	pr.CloseWithError(errors.New("extraction ended"))
	tarErr := <-errc
	if exErr != nil {
		return nil, exErr // the cause; the tar side then only saw the pipe close
	}
	return warnings, tarErr
}

// startHealthy starts the instance and waits for Docker to call it healthy.
func (a *Agent) startHealthy(ctx context.Context) error {
	if err := a.cfg.Docker.Start(ctx, a.cfg.Container); err != nil {
		return err
	}
	deadline := a.cfg.Now().Add(a.cfg.HealthWait)
	poll := min(3*time.Second, a.cfg.HealthWait/10+time.Millisecond)
	last := ""
	for {
		h, err := a.cfg.Docker.Health(ctx, a.cfg.Container)
		if err == nil {
			last = h
			if h == "healthy" || h == "running" {
				return nil
			}
		}
		if !a.cfg.Now().Before(deadline) {
			if last == "" {
				last = "no answer"
			}
			return fmt.Errorf("health %q after %s", last, a.cfg.HealthWait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}
