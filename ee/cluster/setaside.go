//go:build ee

package cluster

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/internal/analytics"
	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/store"
)

// A node that was the writer of an epoch the cluster did not keep holds
// what it wrote after the cut: the position another node took the epoch at.
// Before it starts as a follower, which takes the new writer's copy of
// everything, that part is copied below DivergedDir, and only
// then are the epoch's segments removed. Nothing in the live tree is
// changed here: replication does that, from the writer.

const (
	// divergedKeep is how long a set-aside is kept: the privacy policy's
	// bound on what a backup holds, 30 days (the texts say so).
	divergedKeep = 30 * 24 * time.Hour
	// pruneEvery is how often a running node prunes its set-asides.
	pruneEvery = time.Hour
	// smallCopyMax: a file of at most this size is copied, a larger one
	// hard-linked (a copy where the link is refused). A link costs no space.
	// Its content stays what was set aside because Sitebin's own writers
	// replace a file by a rename, never in place; an app could write in
	// place, which is why the node's containers are removed before anything
	// is copied (Options.BeforeSetAside). The limit: a link IS the
	// live file. It shares the live file's mode and mtime, which the
	// follower's applier changes in place where the writer's differ. And
	// should this node be the writer again, an app it runs that writes in
	// place into a live file no apply has replaced since writes into the
	// set-aside too. A small file is copied because the copy costs nothing.
	smallCopyMax = 64 << 10
	// asideFile is the record in each set-aside's folder.
	asideFile = "set-aside.json"
	// asideRecordMax bounds a record as it is read: far above what one
	// holds (a whole tree of thousands of sites is a few MiB).
	asideRecordMax = 64 << 20
	// asideTimeLayout is the time in a set-aside folder's name.
	asideTimeLayout = "20060102T150405Z"
	// inboxNoteMax bounds a change note the set-aside reads, as the drain's.
	inboxNoteMax = 1 << 20
	// metaReadMax bounds a meta.json the set-aside reads.
	metaReadMax = 16 << 20
)

// The reasons a unit is set aside, in the order SetAside.Why lists them.
const (
	whyJournal    = "journal"    // a record of the epoch after the cut names it
	whyContainers = "containers" // an enabled container site: its app writes without records
	whyInbox      = "inbox"      // a CLI change note the writer never drained names it
	whyGit        = "git"        // a repository written after the cut's record without a record (a push the freeze cut)
	whyWhole      = "whole tree" // records after the cut are missing: every unit
)

var whyOrder = []string{whyJournal, whyContainers, whyInbox, whyGit, whyWhole}

// SetAside is a set-aside's record, DivergedDir/<epoch>-<time>/set-aside.json:
// the units this node wrote as the writer of Epoch after AfterSeq that the
// cluster did not keep, copied to the folder's units/ at At by Node. Why says
// how they were found. LeftOut names, at most maxLeftOut of them, what of the
// sites' files could not be copied. MailedAt is set once the operator was told.
type SetAside struct {
	Epoch    uint64     `json:"epoch"`
	AfterSeq uint64     `json:"after_seq"`
	Units    []string   `json:"units"`
	Why      []string   `json:"why"`
	At       time.Time  `json:"at"`
	Node     string     `json:"node"`
	LeftOut  []string   `json:"left_out,omitempty"`
	MailedAt *time.Time `json:"mailed_at,omitempty"`
}

// maxLeftOut bounds SetAside.LeftOut, and maxLeftOutName each name in it.
const (
	maxLeftOut     = 50
	maxLeftOutName = 300
)

// asideName is the shape of a set-aside folder's name, <epoch>-<time>.
var asideName = regexp.MustCompile(`^[1-9][0-9]{0,19}-[0-9]{8}T[0-9]{6}Z$`)

// asideNameTime is the time in a set-aside folder's name, and whether name
// is one: <epoch>-<YYYYMMDDTHHMMSSZ>.
func asideNameTime(name string) (time.Time, bool) {
	if !asideName.MatchString(name) {
		return time.Time{}, false
	}
	e, t, _ := strings.Cut(name, "-")
	if _, err := strconv.ParseUint(e, 10, 64); err != nil {
		return time.Time{}, false
	}
	at, err := time.Parse(asideTimeLayout, t)
	return at, err == nil
}

// validAsideName reports whether name is a set-aside folder's.
func validAsideName(name string) bool {
	_, ok := asideNameTime(name)
	return ok
}

// asideWarned remembers the folders a listing or a prune said it skips,
// per data folder, so a node that lists every start and every prune says
// it once.
var (
	asideWarnedMu sync.Mutex
	asideWarned   = map[string]bool{}
)

// asideMu is held by the prune for its whole pass, and by the mail of the
// set-asides while it lists them and while it marks one mailed: a record is
// never rewritten while the prune reads it, a folder the prune removes is
// never made again by the mark, and a listing never holds a record open
// while the prune removes its folder.
var asideMu sync.Mutex

// msgAsideUnreadable is what a listing, and the mark, warn of a set-aside
// whose record cannot be read.
const msgAsideUnreadable = "a set-aside's record cannot be read; the folder is removed 30 days after the time its name gives"

func warnAsideOnce(log *slog.Logger, dataDir, name, msg string) {
	if log == nil {
		return // a quiet listing (the status) says nothing, and uses up no warning
	}
	asideWarnedMu.Lock()
	key := dataDir + "\x00" + name + "\x00" + msg
	first := !asideWarned[key]
	asideWarned[key] = true
	asideWarnedMu.Unlock()
	if first {
		log.Warn("cluster: "+msg, "folder", DivergedDir+"/"+name)
	}
}

// ListSetAside lists the set-asides below dataDir's DivergedDir, by folder
// name, with their records. A folder of another name, or one whose record
// cannot be read, is left out, with a warning once.
func ListSetAside(dataDir string) ([]SetAside, []string, error) {
	return listSetAside(dataDir, slog.Default())
}

// listSetAside is ListSetAside, warning through log; a nil log warns
// nobody.
func listSetAside(dataDir string, log *slog.Logger) ([]SetAside, []string, error) {
	ents, err := os.ReadDir(abs(dataDir, DivergedDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var list []SetAside
	var names []string
	for _, e := range ents {
		name := e.Name()
		if !e.IsDir() || !validAsideName(name) {
			warnAsideOnce(log, dataDir, name, "a folder below "+DivergedDir+" is no set-aside's; it is left as it is")
			continue
		}
		sa, err := readAside(dataDir, name)
		if err != nil {
			warnAsideOnce(log, dataDir, name, msgAsideUnreadable)
			continue
		}
		list = append(list, sa)
		names = append(names, name)
	}
	return list, names, nil
}

func readAside(dataDir, name string) (SetAside, error) {
	b, err := readBounded(abs(dataDir, DivergedDir+"/"+name+"/"+asideFile), asideRecordMax+1)
	if err != nil {
		return SetAside{}, err
	}
	if len(b) > asideRecordMax {
		return SetAside{}, fmt.Errorf("the record is larger than %d bytes", asideRecordMax)
	}
	var sa SetAside
	if err := json.Unmarshal(b, &sa); err != nil {
		return SetAside{}, err
	}
	return sa, nil
}

// asideSummaries are the summaries a node reports of list (named names).
func asideSummaries(list []SetAside, names []string) []SetAsideSummary {
	out := make([]SetAsideSummary, 0, len(list))
	for i, sa := range list {
		out = append(out, SetAsideSummary{Dir: names[i], Epoch: sa.Epoch, AfterSeq: sa.AfterSeq, Units: len(sa.Units),
			Why: slices.Clone(sa.Why), At: sa.At})
	}
	return out
}

// pruneDiverged removes the set-asides older than divergedKeep at now, and the
// analytics salts of those it keeps, which an earlier release copied. The age
// is by the At of the folder's record, and where that cannot be read or is
// zero (a set-aside a crash cut before its record) by the time in the folder's
// name. A folder whose name is no set-aside's is never removed, with a
// warning once. It goes on past a folder that cannot be removed, and
// answers the first error. It holds asideMu: a record the mark rewrites is
// read whole, before the rewrite or after it.
func pruneDiverged(dataDir string, now time.Time, log *slog.Logger) error {
	asideMu.Lock()
	defer asideMu.Unlock()
	ents, err := os.ReadDir(abs(dataDir, DivergedDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var first error
	removed := false
	for _, e := range ents {
		name := e.Name()
		at, ok := asideNameTime(name)
		if !e.IsDir() || !ok {
			warnAsideOnce(log, dataDir, name, "a folder below "+DivergedDir+" is no set-aside's; it is left as it is")
			continue
		}
		if sa, err := readAside(dataDir, name); err == nil && !sa.At.IsZero() {
			at = sa.At
		}
		if now.Sub(at) <= divergedKeep {
			salts := abs(dataDir, DivergedDir+"/"+name+"/units/"+analytics.SaltsDir)
			if err := os.RemoveAll(salts); err != nil && first == nil {
				first = err
			}
			continue
		}
		if err := removeAside(abs(dataDir, DivergedDir+"/"+name)); err != nil {
			if first == nil {
				first = err
			}
			continue
		}
		removed = true
	}
	if removed {
		if err := syncDir(abs(dataDir, DivergedDir)); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// removeAside removes a set-aside's folder. A copied folder keeps its mode,
// which may not let its entries go: every folder is made the owner's to
// write first. Links are removed, never followed.
func removeAside(dir string) error {
	r, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	_ = fsx.Walk(r, "units", func(p string, fi fs.FileInfo, _ func() (string, error)) error {
		if fi.IsDir() && fi.Mode().Perm()&0o700 != 0o700 {
			r.Chmod(p, fi.Mode().Perm()|0o700)
		}
		return nil
	})
	r.Close()
	return os.RemoveAll(dir)
}

// linkFile hard-links old to new below r; a test replaces it to refuse.
var linkFile = func(r *os.Root, old, new string) error { return r.Link(old, new) }

// asideUnits collects the units to set aside, each with its reasons.
type asideUnits map[string][]string

func (a asideUnits) add(unit, why string) {
	if !slices.Contains(a[unit], why) {
		a[unit] = append(a[unit], why)
	}
}

// names are the units, sorted; why the reasons any of them has, in
// whyOrder.
func (a asideUnits) names() (names, why []string) {
	seen := map[string]bool{}
	for u, ws := range a {
		names = append(names, u)
		for _, w := range ws {
			seen[w] = true
		}
	}
	slices.Sort(names)
	for _, w := range whyOrder {
		if seen[w] {
			why = append(why, w)
		}
	}
	return names, why
}

// asidePlan is what setAside does with one epoch.
type asidePlan struct {
	epoch, cut uint64
	set        asideUnits
	whole      bool
	notes      []string // the inbox notes to remove after it (the newest epoch's)
	// recorded names the folder of a record this node already wrote for the
	// epoch: a start cut between that record and the segments' removal.
	recorded string
}

// copies reports whether the plan copies anything.
func (p asidePlan) copies() bool { return p.recorded == "" && (len(p.set) > 0 || p.whole) }

// setAside sets aside, for every epoch below st's whose segments this
// node's journal holds, what this node wrote in it after the cut,
// and then removes those segments. Once for the start, with the newest of
// those epochs, it also sets aside every enabled container site (unless a
// switchover ended that epoch), every unit an undrained CLI note names (and
// removes the notes) and every repository written after the cut's record
// without a record. Without such an epoch it does nothing: a node that
// never was a writer neither drains an inbox nor runs apps, and what it
// holds is kept as it is.
//
// The whole tree is set aside where records after the cut cannot be
// trusted to be all there: they are no longer retained, their seqs leave a
// gap, a segment that is not the last was torn after the cut (a record
// after it is lost), or a record or note names nothing this release knows.
//
// Every epoch is planned first, and before anything is copied or removed
// before (when not nil) runs, once and only when something is to be
// copied: its error stops it with nothing copied and nothing removed. An
// epoch this node already holds a record of (an earlier start was cut
// between the record and the removal) only loses its segments, and the
// newest one its notes, which that set-aside covered. An epoch none of
// whose units is to be set aside only loses its segments (and notes).
// Otherwise the units are copied below DivergedDir/<e>-<time>/units/, then
// the record is written and every folder synced, and only then are the
// notes and the segments removed. Any error stops it with nothing removed
// that was not set aside: a partial folder is removed, the segments and
// notes stay, and the next start tries again. What an app or an FTP client did
// to a site's own files is no such error (asideCopy.content). Missing sites are
// one (store.CheckSites): what was written to them would be taken for deleted.
func setAside(dataDir string, st State, nodeID string, now time.Time, log *slog.Logger, before func() error) ([]SetAsideSummary, error) {
	if log == nil {
		log = slog.Default()
	}
	jdir := abs(dataDir, units.JournalDir)
	epochs, err := journal.Epochs(jdir)
	if err != nil {
		return nil, fmt.Errorf("the journal cannot be listed: %w", err)
	}
	var older []uint64
	for _, e := range epochs {
		if e < st.Epoch {
			older = append(older, e)
		}
	}
	if len(older) == 0 {
		return nil, nil
	}
	if err := store.CheckSites(dataDir); err != nil {
		return nil, err
	}
	r, err := os.OpenRoot(dataDir)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	recorded, err := recordedEpochs(dataDir, nodeID, log)
	if err != nil {
		return nil, err
	}
	plans := make([]asidePlan, 0, len(older))
	for i, e := range older {
		p, err := planAside(r, dataDir, jdir, st, e, i == len(older)-1, recorded[e], now, log)
		if err != nil {
			return nil, err
		}
		plans = append(plans, p)
	}
	if before != nil && slices.ContainsFunc(plans, asidePlan.copies) {
		if err := before(); err != nil {
			return nil, fmt.Errorf("this node's containers could not be removed before its data is set aside: %w", err)
		}
	}
	var out []SetAsideSummary
	for _, p := range plans {
		e := p.epoch
		var said func() // the set-aside's line, once its segments are gone
		if p.copies() {
			names, why := p.set.names()
			if p.whole {
				why = []string{whyWhole}
			}
			name := strconv.FormatUint(e, 10) + "-" + now.UTC().Format(asideTimeLayout)
			sa := SetAside{Epoch: e, AfterSeq: p.cut, Units: names, Why: why, At: now, Node: nodeID}
			if names == nil {
				sa.Units = []string{}
			}
			if err := writeAside(r, dataDir, name, sa, log); err != nil {
				return out, err
			}
			said = func() {
				log.Warn(fmt.Sprintf("cluster: set aside %d unit(s) this node wrote as the writer of epoch %d after %d.%d: %s",
					len(names), e, e, p.cut, abs(dataDir, DivergedDir+"/"+name)), "why", strings.Join(why, ", "))
			}
			out = append(out, SetAsideSummary{Dir: name, Epoch: e, AfterSeq: p.cut, Units: len(names), Why: slices.Clone(why), At: now})
		}
		if err := removeNotes(dataDir, p.notes); err != nil {
			return out, err
		}
		if err := journal.RemoveEpoch(jdir, e); err != nil {
			return out, fmt.Errorf("the journal of epoch %d cannot be removed: %w", e, err)
		}
		if said != nil {
			said()
		}
		if p.recorded != "" {
			log.Info(fmt.Sprintf("cluster: epoch %d was set aside before, in %s; its segments are removed", e, abs(dataDir, DivergedDir+"/"+p.recorded)))
		}
	}
	return out, nil
}

// SetAsideSites are the sites whose files a set-aside of this node holds: it
// shares their bytes with them. An error means that this cannot be told.
func SetAsideSites(dataDir string) (map[string]bool, error) {
	ents, err := os.ReadDir(abs(dataDir, DivergedDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cluster: the set-asides cannot be listed: %w", err)
	}
	sites := map[string]bool{}
	for _, e := range ents {
		if !e.IsDir() || !validAsideName(e.Name()) {
			continue
		}
		sa, err := readAside(dataDir, e.Name())
		if err != nil {
			return nil, fmt.Errorf("cluster: the set-aside %s cannot be read: %w", e.Name(), err)
		}
		for _, unit := range sa.Units {
			// Only a site's own unit has its files.
			if id, ok := strings.CutPrefix(unit, "site/"); ok && !strings.Contains(id, "/") {
				sites[id] = true
			}
		}
	}
	return sites, nil
}

// recordedEpochs are the epochs this node already set aside, with their
// folders: a record it can read names the epoch and this node.
func recordedEpochs(dataDir, nodeID string, log *slog.Logger) (map[uint64]string, error) {
	list, names, err := listSetAside(dataDir, log)
	if err != nil {
		return nil, fmt.Errorf("the set-asides cannot be listed: %w", err)
	}
	out := map[uint64]string{}
	for i, sa := range list {
		if sa.Node == nodeID {
			out[sa.Epoch] = names[i]
		}
	}
	return out, nil
}

// planAside plans epoch e's set-aside (setAside); newest says it is the
// newest epoch below st's, which also takes the notes, the container sites
// (unless a switchover ended e) and the repositories; recorded is the
// folder of a record this node holds for e already, if any. It reads and
// copies nothing.
func planAside(r *os.Root, dataDir, jdir string, st State, e uint64, newest bool, recorded string, now time.Time, log *slog.Logger) (asidePlan, error) {
	p := asidePlan{epoch: e, set: asideUnits{}, recorded: recorded}
	p.cut, _ = st.TakenAt(e)
	if recorded != "" {
		if newest {
			ns, _, _, err := readInboxNotes(dataDir)
			if err != nil {
				return p, err
			}
			p.notes = ns
		}
		return p, nil
	}
	cut := p.cut
	recs, torn, err := journal.ReadEpoch(jdir, e)
	if err != nil {
		return p, fmt.Errorf("the journal of epoch %d cannot be read: %w", e, err)
	}
	var refMs int64 // the time of the newest record at or before the cut
	haveRef := false
	for i, rec := range recs {
		if i > 0 && rec.Seq != recs[i-1].Seq+1 && rec.Seq-1 > cut {
			p.whole = true // a gap after the cut: the records missing named units nobody can tell
		}
		if rec.Seq <= cut {
			refMs, haveRef = rec.Time, true
			continue
		}
		if _, err := units.Parse(rec.Unit); err != nil {
			p.whole = true // a record this release cannot place: everything
			continue
		}
		p.set.add(rec.Unit, whyJournal)
	}
	// Records after the cut that are no longer retained named units nobody
	// can tell.
	if cut > 0 && (len(recs) == 0 || recs[0].Seq > cut+1) || cut == 0 && len(recs) > 0 && recs[0].Seq > 1 {
		p.whole = true
	}
	// A segment torn after the cut lost the record after it.
	if slices.ContainsFunc(torn, func(last uint64) bool { return last >= cut }) {
		p.whole = true
	}
	if newest {
		ns, named, unknown, err := readInboxNotes(dataDir)
		if err != nil {
			return p, err
		}
		p.notes = ns
		p.whole = p.whole || unknown
		for _, u := range named {
			p.set.add(u, whyInbox)
		}
		// A switchover paused every project before the freeze, and the new
		// writer caught up on the whole tree from digests walked after it,
		// the projects' data folders included: the container sites hold
		// nothing it lacks. Any other end may have left the new writer a
		// copy taken while an app still wrote into its folders.
		if !st.endedInSwitchover(e) {
			apps, err := enabledContainerSites(r)
			if err != nil {
				return p, err
			}
			for _, id := range apps {
				p.set.add(store.SiteUnit(id), whyContainers)
			}
		}
		if cut > 0 && haveRef {
			repos, err := reposWrittenAfter(r, refMs)
			if err != nil {
				return p, err
			}
			for _, id := range repos {
				p.set.add(store.SiteGitUnit(id), whyGit)
			}
		}
	}
	if p.whole {
		res, err := units.Walk(r, now, log)
		if err != nil {
			return p, fmt.Errorf("the data folder cannot be listed: %w", err)
		}
		p.set = asideUnits{}
		var failed []string
		for _, name := range res.Failed {
			// A site's files may be why; its copy goes past them, and still
			// fails for anything else.
			if u, err := units.Parse(name); err != nil || u.Kind != units.Site {
				failed = append(failed, name)
			}
			p.set.add(name, whyWhole)
		}
		if len(failed) > 0 {
			return p, fmt.Errorf("the units %s cannot be listed", strings.Join(failed, ", "))
		}
		for name := range res.Units {
			p.set.add(name, whyWhole)
		}
	}
	// Never the analytics salts: one must be gone two days after its date, and
	// a set-aside is kept longer. Nothing of a site is lost without them.
	delete(p.set, store.UnitSalts)
	return p, nil
}

// writeAside copies sa.Units below DivergedDir/name/units/, writes sa as
// its record and syncs every folder. On an error the partial folder is
// removed: it holds copies and links only, never the data itself.
func writeAside(r *os.Root, dataDir, name string, sa SetAside, log *slog.Logger) (err error) {
	if err := r.MkdirAll(DivergedDir, 0o700); err != nil {
		return err
	}
	rel := DivergedDir + "/" + name
	if err := r.Mkdir(rel, 0o700); err != nil {
		return err // one of the same name (the same epoch in the same second) is never written over
	}
	defer func() {
		if err != nil {
			if rerr := removeAside(abs(dataDir, rel)); rerr != nil {
				log.Warn("cluster: a set-aside that failed could not be removed", "folder", rel, "error", rerr)
			}
		}
	}()
	c := &asideCopy{r: r, dataDir: dataDir, dst: rel + "/units", log: log}
	if err := r.Mkdir(c.dst, 0o700); err != nil {
		return err
	}
	for _, u := range sa.Units {
		if err := c.unit(u); err != nil {
			return fmt.Errorf("%s cannot be copied: %w", u, err)
		}
	}
	if err := c.finish(); err != nil {
		return err
	}
	sa.LeftOut = c.leftOut
	if err := putAsideRecord(dataDir, rel, sa); err != nil {
		return err
	}
	for _, d := range []string{rel, DivergedDir, "cluster"} {
		if err := syncDir(abs(dataDir, d)); err != nil {
			return err
		}
	}
	return nil
}

// putAsideRecord writes sa as the record of the set-aside folder rel:
// compact, since a whole tree's record lists every unit, into a temporary
// file that is synced and renamed over the record, so a write that fails
// keeps the record that was there.
func putAsideRecord(dataDir, rel string, sa SetAside) error {
	b, err := json.Marshal(sa)
	if err != nil {
		return err
	}
	return writeDurable(abs(dataDir, rel+"/"+asideFile), append(b, '\n'))
}

// markAsideMailed sets MailedAt to at in the record of the set-aside name,
// read again under asideMu: a set-aside the prune removed meanwhile, or
// one already marked, is left as it is, and one whose record cannot be read
// is neither marked nor rewritten (a warning once, as a listing gives).
func markAsideMailed(dataDir, name string, at time.Time, log *slog.Logger) error {
	asideMu.Lock()
	defer asideMu.Unlock()
	sa, err := readAside(dataDir, name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		warnAsideOnce(log, dataDir, name, msgAsideUnreadable)
		return nil
	case sa.MailedAt != nil:
		return nil
	}
	at = at.UTC()
	sa.MailedAt = &at
	return putAsideRecord(dataDir, DivergedDir+"/"+name, sa)
}

// asideCopy copies units below dst, a slash path below the data folder r.
type asideCopy struct {
	r       *os.Root
	dataDir string
	dst     string
	log     *slog.Logger
	// dirs are the folders copied, in the order made: their modes and
	// times are set once everything below them is in place.
	dirs   []copiedDir
	warned bool
	// done are the folders whose whole tree is copied and synced.
	done    map[string]bool
	leftOut []string // SetAside.LeftOut
}

type copiedDir struct {
	rel   string
	mode  fs.FileMode
	mtime time.Time
}

// unit copies the roots of the unit name: only its own paths, never one
// of another unit below a root, a writer's temporary file or a node-local
// path.
func (c *asideCopy) unit(name string) error {
	u, err := units.Parse(name)
	if err != nil {
		return err
	}
	for _, root := range u.Roots() {
		copyRoot := c.root
		if u.Kind == units.Site && path.Base(root) == "files" {
			copyRoot = c.content
		}
		if err := copyRoot(name, root); err != nil {
			return err
		}
	}
	return nil
}

func (c *asideCopy) root(unit, root string) error {
	err := fsx.Walk(c.r, root, c.entry(unit, root))
	if errors.Is(err, fsx.ErrAbsent) {
		return nil // the unit is gone: its name in the record says so
	}
	return err
}

// content copies root, a site's files. An app and an FTP client write there as
// Sitebin's own user and may close, nest and swap what they like, which must
// not keep this node from starting: what is closed is opened for the copy, and
// what cannot be read all the same is left out, by name. Everything else is an
// error, as for any unit.
func (c *asideCopy) content(unit, root string) error {
	site := path.Dir(root)
	switch fi, err := c.r.Lstat(site); {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case !fi.IsDir():
		return &fs.PathError{Op: "set aside", Path: site, Err: fsx.ErrNotDir}
	}
	sr, err := c.r.OpenRoot(site)
	if err != nil {
		return err
	}
	defer sr.Close()
	from, room, entry := len(c.dirs), fsx.NewBudget(asideContentMax), c.entry(unit, root)
	top := path.Base(root)
	err = fsx.WalkUnlocked(sr, true, func(p string, fi fs.FileInfo, readlink func() (string, error)) error {
		skip := error(nil)
		if fi.IsDir() {
			skip = fs.SkipDir
		}
		if p != top && !strings.HasPrefix(p, top+"/") {
			return skip // not of this root
		}
		p = site + "/" + p
		if err := room.Take(len(p) + fsx.EntryCost); err != nil {
			c.leaveOut(unit, p, err)
			return errAsideFull
		}
		err := entry(p, fi, readlink)
		var se *sourceError
		if errors.As(err, &se) && unreadable(se.err) {
			c.leaveOut(unit, p, se.err)
			return skip
		}
		return err
	}, func(p string, err error) error {
		if p == "." || !unreadable(err) {
			return err
		}
		c.leaveOut(unit, site+"/"+p, err)
		return nil
	})
	if err != nil && err != errAsideFull {
		return err
	}
	dirs := c.dirs[from:]
	c.dirs = c.dirs[:from]
	if len(dirs) == 0 {
		return nil
	}
	if c.done == nil {
		c.done = map[string]bool{}
	}
	c.done[dirs[0].rel] = true
	return c.finishDirs(dirs)
}

// asideContentMax bounds what the copy of one site's files keeps in memory, as
// a manifest is bounded.
const asideContentMax = store.MaxManifest

// errAsideFull ends the copy of a site's files at asideContentMax.
var errAsideFull = errors.New("cluster: a site's files are too many to set aside")

// sourceError is an error of the live entry, not of its copy.
type sourceError struct{ err error }

func (e *sourceError) Error() string { return e.err.Error() }
func (e *sourceError) Unwrap() error { return e.err }

// unreadable reports whether err says that an entry cannot be read as it is
// now, rather than that reading failed.
func unreadable(err error) bool {
	return errors.Is(err, fs.ErrPermission) || errors.Is(err, fsx.ErrNotRegular) ||
		errors.Is(err, fsx.ErrNotDir) || errors.Is(err, fsx.ErrTooDeep)
}

// leaveOut notes that p, and everything in it, is not copied.
func (c *asideCopy) leaveOut(unit, p string, err error) {
	if len(c.leftOut) >= maxLeftOut {
		return
	}
	name := p
	if len(name) > maxLeftOutName {
		name = strings.ToValidUTF8(name[:maxLeftOutName], "") + "..."
	}
	c.leftOut = append(c.leftOut, name)
	c.log.Warn("cluster: a part of a site's files cannot be read and is not set aside", "unit", unit, "path", name, "why", causeOf(err))
}

// causeOf is err without the path it names.
func causeOf(err error) string {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		err = pe.Err
	}
	return err.Error()
}

// entry copies one entry of root, a root of unit.
func (c *asideCopy) entry(unit, root string) fsx.WalkFunc {
	first := true
	return func(p string, fi fs.FileInfo, readlink func() (string, error)) error {
		if first {
			first = false
			if err := c.r.MkdirAll(path.Dir(c.dst+"/"+p), 0o700); err != nil {
				return err
			}
		}
		if p != root {
			u, class, err := units.Of(p, fi.IsDir())
			if err == nil && (class == units.InUnit && u.Name != unit || class == units.Temp || class == units.NodeLocalClass) {
				if fi.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
		}
		dst := c.dst + "/" + p
		mode := fi.Mode()
		switch {
		case mode&(fs.ModeSymlink|fs.ModeIrregular) != 0:
			target, err := readlink()
			if errors.Is(err, fs.ErrNotExist) {
				return nil // gone meanwhile
			}
			if err != nil {
				if mode&fs.ModeSymlink == 0 {
					c.skipped(p)
					return nil // an irregular entry that is no link
				}
				return &sourceError{err}
			}
			return makeLinkAt(c.r, c.dataDir, p, target, dst)
		case mode.IsDir():
			// It may be there: made on the way to a nested unit's root.
			if err := c.r.Mkdir(dst, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
				return err
			}
			c.dirs = append(c.dirs, copiedDir{rel: dst, mode: mode.Perm(), mtime: fi.ModTime()})
			return nil
		case mode.IsRegular():
			return c.file(p, dst, fi)
		default:
			c.skipped(p) // a FIFO, a socket, a device: nothing to keep
			return nil
		}
	}
}

func (c *asideCopy) skipped(p string) {
	if !c.warned {
		c.warned = true
		c.log.Warn("cluster: an entry that is no file, folder or link is not set aside", "path", p)
	}
}

// file copies a small file, meta.json, stats.json and the trust marker,
// and hard-links a larger one (a copy where the link is refused).
func (c *asideCopy) file(p, dst string, fi fs.FileInfo) error {
	switch base := path.Base(p); {
	case fi.Size() <= smallCopyMax, base == "meta.json", base == "stats.json", base == store.TrustedMarker:
	default:
		if err := linkFile(c.r, p, dst); err == nil {
			// Or it would count in the storage limit of the site's files, too, once
			// they have another one in its place. A project's start has the limit
			// count all that is there then.
			if err := fsx.Out(c.r, dst); err != nil {
				c.log.Warn("cluster: a file that was set aside still counts in its site's limit", "path", dst, "err", err)
			}
			return nil
		}
	}
	src, sfi, err := fsx.OpenRegular(c.r, p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // gone meanwhile
	}
	if err != nil {
		return &sourceError{err}
	}
	defer src.Close()
	out, err := c.r.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, src)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := c.r.Chmod(dst, sfi.Mode().Perm()); err != nil {
		return err
	}
	return c.r.Chtimes(dst, sfi.ModTime(), sfi.ModTime())
}

// finish gives every copied folder its mode and time, the deepest first,
// and syncs each, so that the copy is durable before anything is removed.
func (c *asideCopy) finish() error {
	if err := c.finishDirs(c.dirs); err != nil {
		return err
	}
	// The folders made on the way (units/sites/<id>, ...).
	copied := make(map[string]bool, len(c.dirs))
	for _, d := range c.dirs {
		copied[d.rel] = true
	}
	return fsx.Walk(c.r, c.dst, func(p string, fi fs.FileInfo, _ func() (string, error)) error {
		switch {
		case !fi.IsDir():
			return nil
		case copied[p], c.done[p]:
			return fs.SkipDir // synced above, and so is everything below it
		}
		return syncDir(abs(c.dataDir, p))
	})
}

// finishDirs is finish for dirs. A folder is opened through the data folder's
// root: its path may be longer than the system takes in one piece.
func (c *asideCopy) finishDirs(dirs []copiedDir) error {
	for i := len(dirs) - 1; i >= 0; i-- {
		d := dirs[i]
		if err := syncOpened(c.r.Open(d.rel)); err != nil {
			return err
		}
		// The times first: a folder closed to its owner may be out of reach.
		if err := c.r.Chtimes(d.rel, d.mtime, d.mtime); err != nil {
			return err
		}
		if err := c.r.Chmod(d.rel, d.mode); err != nil {
			return err
		}
	}
	return nil
}

// readBounded reads at most max bytes of the file at p.
func readBounded(p string, max int64) ([]byte, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, max))
}

// readInboxNotes reads the CLI's undrained change notes: their file names,
// the units they name, and whether one cannot be placed (it does not parse,
// is too large, or names something that is no unit). A note that cannot be
// read is an error.
func readInboxNotes(dataDir string) (notes, named []string, unknown bool, err error) {
	dir := abs(dataDir, units.InboxDir)
	ents, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, false, nil
	}
	if err != nil {
		return nil, nil, false, fmt.Errorf("the inbox cannot be listed: %w", err)
	}
	for _, e := range ents {
		name := e.Name()
		if !e.Type().IsRegular() || !strings.HasSuffix(name, ".json") {
			continue
		}
		b, err := readBounded(dir+string(os.PathSeparator)+name, inboxNoteMax+1)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, nil, false, fmt.Errorf("the inbox note %s cannot be read: %w", name, err)
		}
		notes = append(notes, name)
		var in struct {
			Units []struct {
				Unit string `json:"u"`
			} `json:"units"`
		}
		if len(b) > inboxNoteMax || json.Unmarshal(b, &in) != nil {
			unknown = true
			continue
		}
		for _, u := range in.Units {
			if _, err := units.Parse(u.Unit); err != nil {
				unknown = true
				continue
			}
			named = append(named, u.Unit)
		}
	}
	return notes, named, unknown, nil
}

// removeNotes removes the inbox notes named (set aside, or naming
// nothing), then syncs the folder.
func removeNotes(dataDir string, notes []string) error {
	if len(notes) == 0 {
		return nil
	}
	dir := abs(dataDir, units.InboxDir)
	for _, n := range notes {
		if err := os.Remove(dir + string(os.PathSeparator) + n); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("the inbox note %s cannot be removed: %w", n, err)
		}
	}
	return syncDir(dir)
}

// siteIDs lists the view ids below sites/.
func siteIDs(r *os.Root) ([]string, error) {
	ents, err := fs.ReadDir(r.FS(), "sites")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("the sites cannot be listed: %w", err)
	}
	var out []string
	for _, e := range ents {
		if e.IsDir() && ids.ValidID(e.Name()) {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

// enabledContainerSites lists the container sites this node's copy has
// enabled. A meta.json that does not parse counts as one: what it is
// cannot be told, and a copy too many costs nothing. One that cannot be
// read is an error.
func enabledContainerSites(r *os.Root) ([]string, error) {
	sites, err := siteIDs(r)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, id := range sites {
		f, _, err := fsx.OpenRegular(r, "sites/"+id+"/meta.json")
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fsx.ErrNotRegular) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("the meta.json of site %s cannot be read: %w", id, err)
		}
		b, err := io.ReadAll(io.LimitReader(f, metaReadMax))
		f.Close()
		if err != nil {
			return nil, fmt.Errorf("the meta.json of site %s cannot be read: %w", id, err)
		}
		var m store.Meta
		if json.Unmarshal(b, &m) != nil || m.Mode == store.ModeContainer && m.Container != nil && m.Container.Enabled {
			out = append(out, id)
		}
	}
	return out, nil
}

// errFound ends a walk that found what it looked for.
var errFound = errors.New("found")

// reposWrittenAfter lists the sites whose repository holds an entry (a
// file or folder, never a temporary one) changed after refMs, unix ms: a
// push the freeze cut wrote it without a record (its mark comes after the
// journal stopped taking marks). A folder's time moves with every entry
// made or removed in it, so a push that only left temporary files, or
// removed a ref, counts too. A repository that cannot be walked is an
// error.
func reposWrittenAfter(r *os.Root, refMs int64) ([]string, error) {
	sites, err := siteIDs(r)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, id := range sites {
		err := fsx.Walk(r, "sites/"+id+"/git", func(p string, fi fs.FileInfo, _ func() (string, error)) error {
			if units.IsTemp(p) {
				if fi.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if fi.ModTime().UnixMilli() > refMs {
				return errFound
			}
			return nil
		})
		switch {
		case errors.Is(err, errFound):
			out = append(out, id)
		case err != nil && !errors.Is(err, fsx.ErrAbsent):
			return nil, fmt.Errorf("the repository of site %s cannot be read: %w", id, err)
		}
	}
	return out, nil
}
