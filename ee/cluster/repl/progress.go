//go:build ee

package repl

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"syscall"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
)

// PendingUnit is a unit this node heard changed and has not applied yet.
type PendingUnit struct {
	Unit           string
	Seq            uint64
	Received       time.Time // the follower's clock
	Serving        bool
	Stats          bool // a site/<id>/stats unit
	ContainerFiles bool // a container site whose meta phase is done and whose files are not
	// Failing is why the unit keeps failing for a cause retrying cannot fix
	// ("" when it does not): it costs promotability, not the serving lag
	// (the secret excepted, m3), and a site's own unit makes this node leave
	// the site's visitors to the writer.
	Failing string
	// Missing: a site the writer named and this node has no usable copy of, as
	// its last tighten saw it: its first copy still runs, or has failed so far.
	Missing bool
}

// Progress is where a follower stands. Every time in it is the follower's
// own clock: currency is judged on receipt, never on the writer's clock.
type Progress struct {
	Contact       time.Time // the last journal answer
	Head, Applied journal.Position
	WriterBoot    string
	WriterFormat  int
	// Reconciled: a full reconciliation finished since the start, the last
	// 410 and the last boot change.
	Reconciled bool
	// KnownTo is set while Reconciled is false only because the writer
	// started again in the same epoch: the last answer up to which this copy
	// was known to be the writer's. What it holds is what it held while the
	// writer was away. Zero before the first reconciliation of this process,
	// when this node fell out of a running writer's journal, and once another
	// epoch is known, whose writer may have another history.
	KnownTo        time.Time
	LastReconcile  time.Time
	ReconcileClean bool // the last reconciliation left nothing to apply
	Pending        []PendingUnit
}

// pend is one pending unit. ver moves with every record (and every queueing
// by a reconciliation), so an apply knows whether what it applied is still
// the newest thing heard of the unit.
type pend struct {
	u        units.Unit
	seq      uint64
	received time.Time // the oldest record not covered by a finished apply
	ver      uint64
	// A site unit: tighten is a due tighten (the fast lane hands the unit to
	// the Site lane once it ran); metaVer and filesVer are the versions at
	// which a container site's meta phase was exact and its files phase
	// clean (0: not).
	tighten  bool
	metaVer  uint64
	filesVer uint64
	// doneVer is the highest version a clean apply started at: everything
	// heard of the unit up to it is applied, whatever came since.
	doneVer uint64
	// nextRecv is the receipt time of the first record that came while an
	// apply ran: what stays pending if that apply finishes.
	nextRecv  time.Time
	failures  int
	notBefore time.Time // monotonic retry time
	timer     *time.Timer
	// busySince is when the writer began answering the unit's fast work
	// BUSY without a break; zero when it does not.
	busySince time.Time
	// tightenFailSince is when the unit's tightens began failing for a
	// transient cause without a break (tightenFailedLocked); zero when they
	// do not.
	tightenFailSince time.Time
	// failing is the cause the unit keeps failing for, retrying cannot fix
	// it; "" when it does not (failingLocked).
	failing string
	missing bool // PendingUnit.Missing
}

// containerFiles: only a container site's files are left.
func (p *pend) containerFiles() bool { return p.metaVer != 0 && p.metaVer == p.ver }

// Resets is how often the follower took a writer's head as its new start
// (a 410, a boot or epoch change, its own start) since it was made. It
// reads memory only.
func (f *Follower) Resets() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.resetGen
}

// Progress reports where the follower stands. It reads memory only.
func (f *Follower) Progress() Progress {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := Progress{
		Contact: f.contact, Head: f.head, Applied: f.appliedLocked(),
		WriterBoot: f.writerBoot, WriterFormat: f.writerFormat,
		Reconciled: f.reconciled, LastReconcile: f.lastReconcile, ReconcileClean: f.reconcileClean,
	}
	if !f.reconciled {
		p.KnownTo = f.knownTo
	}
	for name, e := range f.pending {
		p.Pending = append(p.Pending, PendingUnit{
			Unit: name, Seq: e.seq, Received: e.received,
			Serving: e.u.Serving(), Stats: e.u.Kind == units.SiteStats, ContainerFiles: e.containerFiles(),
			Failing: e.failing, Missing: e.missing,
		})
	}
	sort.Slice(p.Pending, func(a, b int) bool { return p.Pending[a].Unit < p.Pending[b].Unit })
	return p
}

// appliedLocked is one below the lowest pending seq, never past the cursor
// (the last record received): every record up to it is applied.
func (f *Follower) appliedLocked() journal.Position {
	seq := f.cursor.Seq
	for _, p := range f.pending {
		if p.seq == 0 {
			seq = 0
			break
		}
		if p.seq-1 < seq {
			seq = p.seq - 1
		}
	}
	return journal.Position{Epoch: f.cursor.Epoch, Seq: seq}
}

// appliedState is units.AppliedFile: the applied position, the writer boot
// it belongs to, and whether a full reconciliation is still owed (a 410, a
// boot or an epoch change whose reconciliation has not finished).
type appliedState struct {
	Epoch        uint64 `json:"epoch"`
	Seq          uint64 `json:"seq"`
	Boot         string `json:"boot"`
	ReconcileDue bool   `json:"reconcile_due,omitempty"`
}

func readApplied(dataDir string) (appliedState, bool) {
	b, err := os.ReadFile(filepath.Join(dataDir, filepath.FromSlash(units.AppliedFile)))
	if err != nil {
		return appliedState{}, false
	}
	var s appliedState
	if json.Unmarshal(b, &s) != nil {
		return appliedState{}, false
	}
	return s, true
}

// WriteApplied records in units.AppliedFile of dataDir that the folder holds
// every record up to p, with no writer boot and nothing owed: what a writer
// that handed over at p writes before it starts again as a follower, so
// that its follower continues into the new writer's epoch instead
// of resetting. Durable, 0600, like the follower's own writes; call it only
// while no follower runs on dataDir.
func WriteApplied(dataDir string, p journal.Position) error {
	return writeApplied(dataDir, appliedState{Epoch: p.Epoch, Seq: p.Seq})
}

// writeApplied writes units.AppliedFile durably: a temp file in its folder
// (0700), fsynced, 0600, renamed into place, the folder fsynced.
func writeApplied(dataDir string, s appliedState) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	path := filepath.Join(dataDir, filepath.FromSlash(units.AppliedFile))
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			os.Remove(tmp.Name())
		}
	}()
	_, err = tmp.Write(b)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return err
	}
	if err := renameRetry(tmp.Name(), path); err != nil {
		return err
	}
	ok = true
	return syncDir(dir)
}

// renameRetry renames tmp over dst. On Windows a rename onto a file another
// handle has open fails for as long as that handle lives (a reader of the
// position), so it is retried for up to a second there.
func renameRetry(tmp, dst string) error {
	deadline := time.Now().Add(time.Second)
	for wait := time.Millisecond; ; wait = min(2*wait, 50*time.Millisecond) {
		err := os.Rename(tmp, dst)
		if err == nil || runtime.GOOS != "windows" || !transientWindows(err) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(wait)
	}
}

// transientWindows: ERROR_ACCESS_DENIED (5) or ERROR_SHARING_VIOLATION (32).
func transientWindows(err error) bool {
	return errors.Is(err, syscall.Errno(5)) || errors.Is(err, syscall.Errno(32))
}

// stateLocked is what units.AppliedFile should hold now.
func (f *Follower) stateLocked() appliedState {
	a := f.appliedLocked()
	return appliedState{Epoch: a.Epoch, Seq: a.Seq, Boot: f.boot, ReconcileDue: f.dueStored}
}

// persist writes the applied position when it changed. Writes are
// serialised; a failure is logged and tried again at the next call.
func (f *Follower) persist() {
	f.persistMu.Lock()
	defer f.persistMu.Unlock()
	f.mu.Lock()
	s := f.stateLocked()
	f.mu.Unlock()
	if f.persistedOK && s == f.persisted {
		return
	}
	if err := writeApplied(f.dir, s); err != nil {
		f.logEvery("persist", time.Minute, levelWarn, "repl: the applied position cannot be written; trying again", "err", err)
		return
	}
	f.persisted, f.persistedOK = s, true
}
