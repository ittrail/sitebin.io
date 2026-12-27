//go:build ee

package repl

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/internal/store"
)

// Folders left out of a site's copy. A follower may hold the data of a
// site's folder in another way (a database's own replica), and then leaves
// that root folder out of the file copy: the writer's entries of it are
// dropped before the diff, so nothing of it is fetched and a copy that is
// still here goes with the plan's ordinary deletions. Everything else of the
// site, its meta.json included, is copied as ever.
//
//   - Only ExcludeFolders decides, never a name in the site, and only for a
//     site that is in container mode on the writer: any other is served from
//     its files, so it gets all of them. It is asked at the start of an apply
//     and again right before the commit, since fetching may take long: an
//     error, a name that is no root folder, or an answer that changed commits
//     nothing, and the unit is tried again.
//   - A reconciliation compares such a site with the writer's manifest
//     without the folder, and with all this node holds, so a stale copy of
//     the folder is a difference. What it cannot find out is one too.
//   - SiteApplied tells of every complete copy, also of one that found
//     nothing to do, and which folders are here with it.

// folderHooks is ExcludeFolders and SiteApplied as they stand now.
type folderHooks struct {
	exclude func(site string) ([]string, error)
	applied func(site string, c SiteCopy)
}

// SiteCopy is one complete copy of a site's files, as SiteApplied is told of
// it.
type SiteCopy struct {
	// Folders are the root folders of the site's files this copy put here,
	// or found here already, sorted: each was on the writer with at least one
	// file in it, and was not left out. One that is not named was not copied,
	// because the writer has none, has it empty or lost it during the copy,
	// or because it was left out. Whoever relies on a folder looks for it
	// here; that nothing was left out says nothing about it.
	Folders []string
	// LeftOut are the folders this copy left out, sorted.
	LeftOut []string
	// Changing says that files changed, or went, on the writer during the
	// copy: a hot copy, as every running database's is.
	Changing bool
}

// SetFolders replaces ExcludeFolders and SiteApplied, also while the
// follower runs. A nil exclude leaves nothing out, a nil applied is not
// called.
func (f *Follower) SetFolders(exclude func(site string) ([]string, error), applied func(site string, c SiteCopy)) {
	f.folders.Store(&folderHooks{exclude: exclude, applied: applied})
}

// errLeftOutMoved: what is left out of a site changed while its files were
// fetched. The next round starts from the new answer.
var errLeftOutMoved = errors.New("repl: the folders left out of the site changed during the copy")

// errWriterMoved: the copy began at one writer and ended at another, so its
// files are of no single state of the site. A container site's are not
// applied then: a database of files from both is none. Any other site's are,
// unless somebody is told of the copy (SiteApplied).
var errWriterMoved = errors.New("repl: another node became the writer during the copy")

// leftOut asks which root folders of the site's files are left out, sorted;
// mode is the site's on the writer. A name that is no such folder makes the
// whole answer an error: leaving it out of the answer would copy, or keep,
// what nobody asked for.
func (f *Follower) leftOut(id string, mode string) ([]string, error) {
	exclude := f.folders.Load().exclude
	if exclude == nil || mode != store.ModeContainer {
		return nil, nil
	}
	names, err := exclude(id)
	if err != nil {
		return nil, fmt.Errorf("repl: which folders are left out of the site is not known: %w", err)
	}
	for _, n := range names {
		if !store.ValidVolumeFolder(n) || n == store.ComposeFile {
			return nil, fmt.Errorf("repl: %q cannot be left out of a site: it is no root folder of its files", n)
		}
	}
	names = slices.Clone(names)
	slices.Sort(names)
	return slices.Compact(names), nil
}

// withoutFolders drops the root folders names of the site's files, and what
// is below them, from the writer's entries. A file or link of such a name is
// no folder, and stays.
func withoutFolders(id string, entries []store.Entry, names []string) []store.Entry {
	if len(names) == 0 {
		return entries
	}
	out := make([]store.Entry, 0, len(entries))
	for _, e := range entries {
		if !slices.ContainsFunc(names, func(n string) bool {
			base := "sites/" + id + "/files/" + n
			return under(e.Path, base) && (e.Path != base || e.Type == store.EntryDir)
		}) {
			out = append(out, e)
		}
	}
	return out
}

// rootFolders names the root folders of the site's files that hold at least
// one file of entries, sorted.
func rootFolders(id string, entries []store.Entry) []string {
	var out []string
	for _, e := range entries {
		rel, ok := strings.CutPrefix(e.Path, "sites/"+id+"/files/")
		if name, _, below := strings.Cut(rel, "/"); ok && below && e.Type == store.EntryFile {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// sameUnit reports whether this node holds the unit name as the writer does:
// by the two digests, or, for a container site with folders left out, by the
// digest of the writer's manifest without them. A site that cannot be
// compared is never "the same": it is queued, and its apply finds out more.
// The error is ctx's.
func (f *Follower) sameUnit(ctx context.Context, name, digest string, local units.Listed) (bool, error) {
	if f.folders.Load().exclude == nil {
		return digest == local.Digest(), nil
	}
	u, err := units.Parse(name)
	if err != nil || u.Kind != units.Site {
		return digest == local.Digest(), nil
	}
	names, unknown := f.leftOut(u.Key, store.ModeContainer)
	if unknown == nil && len(names) == 0 {
		return digest == local.Digest(), nil
	}
	ma, err := f.manifest(ctx, u)
	if err == nil {
		// The answer counts for a container site only, and its mode comes with
		// the manifest.
		if kind, m := classify(ma.Site, u.Key); kind != metaKnown || m.Mode != store.ModeContainer {
			return ma.Digest() == local.Digest(), nil
		}
		err = unknown
	}
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		f.logEvery("compare:"+name, time.Hour, levelWarn, "repl: a site with folders left out cannot be compared with the writer's; it is applied again", "unit", name, "err", errText(err))
		return false, nil
	}
	ma.Entries = withoutFolders(u.Key, ma.Entries, names)
	return ma.Digest() == local.Digest(), nil
}

// siteCopy is one complete copy of a site's files.
type siteCopy struct {
	SiteCopy
	began time.Time // the follower's clock, before the manifest it was made from
}

// tellApplied calls SiteApplied for a complete copy, with what that copy left
// out: the answer may be another one by now. The caller holds no lock.
func (f *Follower) tellApplied(id string, c *siteCopy) {
	applied := f.folders.Load().applied
	if applied == nil || c == nil {
		return
	}
	f.mu.Lock()
	ss := f.siteStateLocked(id)
	ss.told = time.Now() // before the call: it may ask again (Recheck)
	ss.settle(c.began)
	f.mu.Unlock()
	applied(id, c.SiteCopy)
}

// settle ends a Recheck that waits for its pause when the copy that is about to
// be reported began after it: that report is the answer. Otherwise the site
// would be queued once more later, and a node with something queued may not
// become the writer. The caller holds the follower's mu.
func (ss *siteState) settle(began time.Time) {
	if ss.recheck != nil && began.After(ss.asked) {
		ss.recheck.Stop()
		ss.recheck = nil // also for a timer that has fired and waits for mu
	}
}

// Queued reports whether an apply of the site is to come: its unit is not
// applied yet, or a Recheck of it waits for its pause, which no Progress shows.
func (f *Follower) Queued(site string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	ss := f.sites[site]
	return f.pending[store.SiteUnit(site)] != nil || ss != nil && ss.recheck != nil
}

// Recheck queues the site's unit, as a change of the site does: once what is
// left out of it changed, or to be told again (SiteApplied) that its files
// are here. It takes the place right behind the records received, so the
// applied position does not move back; a unit that waits for a record
// already keeps that record's place. A site this node does not know is
// asked of the writer.
//
// It may be called in every report: within defaultRecheckPause after one, the
// site is queued only when that pause is over, and not at all once a copy that
// began after the call was reported. A change of the site never waits for it.
func (f *Follower) Recheck(site string) {
	u, err := units.Parse(store.SiteUnit(site))
	if err != nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.siteStateLocked(u.Key).asked = f.now()
	f.recheckLocked(u)
}

func (f *Follower) recheckLocked(u units.Unit) {
	ss := f.siteStateLocked(u.Key)
	p := f.pending[u.Name]
	if d := time.Until(ss.told.Add(f.recheckPause)); d > 0 {
		ver, runs := f.held[item{unit: u.Name}.key()]
		if p != nil && p.filesVer != p.ver && (!runs || ver != p.ver) {
			return // an apply of its files is still to come, and reports
		}
		// On a timer and not in the queue, where a unit that waits would make
		// this node late, and a switchover wait for it.
		if ss.recheck == nil {
			var t *time.Timer // set under mu, which its function takes first
			t = time.AfterFunc(d, func() {
				f.mu.Lock()
				defer f.mu.Unlock()
				if ss.recheck != t {
					return // it was settled
				}
				ss.recheck = nil
				f.recheckLocked(u)
			})
			ss.recheck = t
		}
		return
	}
	seq := f.cursor.Seq + 1
	if p != nil {
		seq = p.seq
	}
	f.enqueueLocked(u, seq, f.now())
	f.broadcastLocked()
}
