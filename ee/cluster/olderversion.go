//go:build ee

package cluster

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/internal/store"
)

// Whether a node may believe its own records of database replicas.
//
// An older version of Sitebin does not know them. As a follower it copies the
// databases' files again, as the writer it runs the projects on them, and it
// leaves the records as they are. It leaves a trace, though: after every poll
// round it writes peers.json from what it knows, without Peers.Databases. So a
// start that finds the file without that field goes over all records before
// anything goes by them (dbreplica.StartOver), and this version leaves the field
// out, too, until it has. A crash in between, or a start check that writes the
// file before the role is certain, hides nothing.
//
// Every follower's start also takes the replicas out of use that a cut take-over
// left behind, or that are not there (dbreplica.Interrupted).
//
// A site the node could not go over is not known: it is not copied, not handed
// out, and nobody starts or deletes a database of it (DatabasesKnown). The node
// tries it again every heldEvery.

// replicaTrust is what this process knows of the node's own records. A start that
// opens the folder twice hands it to the second Node.
type replicaTrust struct {
	// older: an older version ran here since the records were gone over, as far as
	// the first Open could read. That is so for the sites in only; nil: for every
	// one.
	older bool
	only  []string

	mu   sync.Mutex
	done bool // settleDatabases ran
	// writer: the node is the writer, and has started as such before; epoch is the
	// one it took over with, nil when the history does not say. What they are read
	// from is gone once this start has gone through, so the first answer stays.
	writer bool
	epoch  *EpochEntry
	// whole: the node had the databases when that epoch began, or this version has
	// looked then for the ones it lacked. An older one looks for none, and may have
	// been promoted with the files of a database that were copied while it ran. A
	// restore makes this node's files the ones that count, whatever they are.
	whole bool
	// restored: this start took a backup's data folder (takeWriterRole).
	restored bool
	// all is why no site is known, and left has the sites that are not.
	all  error
	left map[string]error
	// unnoted has the sites of which it could not be noted down that their
	// databases have run here (noteRan); unlisted: nobody knows which those are.
	unnoted  map[string]error
	unlisted error
	logged   time.Time
}

// readTrust reads what the last version that ran here has left. A file that is
// not there, or cannot be read, does not say that it was this one.
func readTrust(dataDir string) *replicaTrust {
	p, err := LoadPeers(dataDir)
	return &replicaTrust{older: err != nil || !p.Databases, only: p.DatabasesLeft}
}

// covers reports whether the site's records are from before an older version ran.
func (t *replicaTrust) covers(site string) bool {
	return t.older && (t.only == nil || slices.Contains(t.only, site))
}

// field is what peers.json says: Peers.Databases and Peers.DatabasesLeft.
func (t *replicaTrust) field() (databases bool, left []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch {
	case !t.older:
		return true, nil
	case !t.done || t.all != nil || t.unlisted != nil:
		return false, t.only
	}
	left = slices.Sorted(maps.Keys(t.left))
	left = slices.AppendSeq(left, maps.Keys(t.unnoted))
	slices.Sort(left)
	return len(left) == 0, slices.Compact(left)
}

// trouble is what is left to do, nil once nothing is.
func (t *replicaTrust) trouble() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := cmp.Or(t.all, t.unlisted); err != nil {
		return err
	}
	sites := dbreplica.SiteErrors{}
	maps.Copy(sites, t.unnoted)
	maps.Copy(sites, t.left)
	if len(sites) == 0 {
		return nil
	}
	return sites
}

// DatabasesKnown reports whether this node may go by what it has of the site's
// databases: nil, or why not. After an error nothing of the site may be left out
// of a copy, handed out, started or removed; the node tries again every minute.
func (n *Node) DatabasesKnown(site string) error {
	t := n.trust
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := cmp.Or(t.all, t.left[site]); err != nil {
		return fmt.Errorf("cluster: what this node has of the site's databases is not known yet: %w", err)
	}
	return nil
}

// excludeKnown is exclude for the sites that are known, and an error for the
// others. A nil exclude leaves nothing out.
func (n *Node) excludeKnown(exclude func(site string) ([]string, error)) func(site string) ([]string, error) {
	return func(site string) ([]string, error) {
		if err := n.DatabasesKnown(site); err != nil || exclude == nil {
			return nil, err
		}
		return exclude(site)
	}
}

// settleDatabases goes over this node's records. It runs once the role is
// certain, and before anything goes by them: before a follower copies a site, and
// before a writer looks for the databases it lacks. What fails is left for
// settleAgain, and does not keep the node from starting.
//
// What it finds counts only at the end: while settleAgain runs it on a running
// node, the sites that were not known stay so.
func (n *Node) settleDatabases() {
	t := n.trust
	t.mu.Lock()
	if !t.done {
		st := *n.cur.Load()
		t.writer = !n.follower && !n.promotedJustNow(st)
		if e, ok := tookOver(st, n.id.NodeID); ok {
			t.epoch = &e
			last, looked, err := dbreplica.LoadChecked(n.dir) // noteMissing logs the error
			t.whole = e.Kind != KindPromote || err == nil && looked && last.Epoch == e.Epoch
		}
	}
	t.mu.Unlock()

	var all error
	left := map[string]error{}
	failed := func(err error) {
		var sites dbreplica.SiteErrors
		switch {
		case err == nil:
		case errors.As(err, &sites):
			maps.Copy(left, sites)
		default:
			all = err
		}
	}
	before := replicasInUse(n.dir)
	if t.older && t.only == nil {
		failed(dbreplica.StartOver(n.dir, t.writer, n.ranHere))
	} else if t.older {
		for _, site := range t.only {
			if err := dbreplica.StartOverSite(n.dir, site, t.writer, n.ranHere); err != nil {
				failed(dbreplica.SiteErrors{site: err})
			}
		}
	}
	if n.follower {
		failed(dbreplica.Interrupted(n.dir))
	}
	t.mu.Lock()
	t.done, t.all, t.left = true, all, left
	t.mu.Unlock()
	n.sayOutOfUse(before)
}

// settleSite does it for one site that was left.
func (n *Node) settleSite(site string) error {
	if n.trust.covers(site) {
		if err := dbreplica.StartOverSite(n.dir, site, n.trust.writer, n.ranHere); err != nil {
			return err
		}
	}
	if n.follower {
		return dbreplica.InterruptedSite(n.dir, site)
	}
	return nil
}

// promotedJustNow reports whether the node became the writer and has not started
// as such, so that no project ran here. When that cannot be told, it is so: the
// records are gone over as a follower's then, and no replica is taken for the
// database.
func (n *Node) promotedJustNow(st State) bool {
	var pm promotedMarker
	is, err := readMarker(n.dir, PromotedFile, &pm)
	return err != nil || is && pm.Epoch == st.Epoch
}

// ranHere reports whether what the site's files have here is its database: its
// project was started on this node since it became the writer. When nothing says
// so, it was not. It is, too, when the record says so and names no other copy: there
// is nothing to choose then.
//
// A site that runs no containers has no database, and what is in the folder is its
// content; it is static, also when the folder is gone, but not while a take-over
// has the folder's place reserved: whoever ends that gives it back. Only that this
// node lacked the database, when it had to have one, stays said: another node may
// have it yet.
func (n *Node) ranHere(site string, r dbreplica.Record) (files, static bool, err error) {
	root, err := os.OpenRoot(n.dir)
	if err != nil {
		return false, false, err
	}
	defer root.Close()
	m, ok, err := siteMeta(root, site)
	if err != nil {
		return false, false, err
	}
	if ok && m.Mode != store.ModeContainer && (r.Files || r.Use == dbreplica.UseReplica) {
		return true, r.Taking == 0, nil
	}
	only := r.Files && r.Data == "" && r.Old == ""
	return only && n.trust.whole || n.startedSince(m), false, nil
}

// startedSince reads it from the site's applied_at, which travels with the site:
// one from before the epoch is another node's, and one from the future is by a
// clock that was wrong. Beside store.RanUnknown it is no word of a start: it may
// be the time at which somebody found out that the project had run (NoteLostRuns).
func (n *Node) startedSince(m store.Meta) bool {
	e := n.trust.epoch
	if e == nil || m.Container == nil || m.Container.AppliedAt == nil || m.Container.RanHash == store.RanUnknown {
		return false
	}
	at := *m.Container.AppliedAt
	return !at.Before(e.At) && !at.After(n.o.Now())
}

// noteRan notes down which databases have run on this writer, since the older
// version that ran them did not. Otherwise a folder that its owner emptied last
// year would hold the site back from now on.
//
// It must not hide what the node lacks since an emergency made it the writer. So
// it comes after noteMissing's look, takes only what the project itself started
// here since for a word, and says nothing of a database that a record holds back,
// or of a site that still waits for the look.
func (n *Node) noteRan() {
	t := n.trust
	if !t.older || !t.writer || t.epoch == nil {
		return
	}
	unnoted := map[string]error{}
	err := func() error {
		r, err := openHolds(n.dir, n.o.ComposeServices)
		if err != nil {
			return err
		}
		defer r.close()
		sites := t.only
		if sites == nil {
			if sites, err = siteIDs(r.root); err != nil {
				return err
			}
		}
		for _, site := range sites {
			if n.DatabasesKnown(site) != nil {
				continue // once it is
			}
			if err := n.noteRanSite(r, site); err != nil {
				unnoted[site] = err
			}
		}
		return r.unread
	}()
	t.mu.Lock()
	t.unlisted, t.unnoted = err, unnoted
	t.mu.Unlock()
}

func (n *Node) noteRanSite(r *holdReader, site string) error {
	if _, open := r.open[site]; open || r.unread != nil {
		return nil
	}
	m, _, err := siteMeta(r.root, site)
	if err != nil || m.Mode != store.ModeContainer || m.Container == nil || m.Container.AppliedAt == nil {
		return err
	}
	if kind := n.trust.epoch.Kind; (kind == KindPromote || kind == KindRestore) && !n.startedSince(m) {
		return nil
	}
	services := m.Container.Services
	if len(services) == 0 {
		if services, _, err = composeServices(r.root, site, r.read); err != nil {
			return err
		}
	}
	return n.markStarted(site, services)
}

// markStarted notes that the databases of these services were started here, but
// for the ones of which a record says that they are not complete, and the ones
// that did not stay in the folder when it left a cluster (dbreplica.NotHereDir).
func (n *Node) markStarted(site string, services []store.ContainerService) error {
	held, err := dbreplica.Held(n.dir, site)
	if err != nil {
		return err
	}
	for _, s := range services {
		folder, ok := dbreplica.DataFolder(s.Image, s.Volumes)
		if !ok || slices.ContainsFunc(held, func(h dbreplica.HeldFolder) bool { return h.Folder == folder }) {
			continue
		}
		if not, err := dbreplica.NotHere(n.dir, site, folder); err != nil {
			return err
		} else if not {
			continue
		}
		if err := dbreplica.SetStarted(n.dir, site, folder); err != nil {
			return err
		}
	}
	return nil
}

// settleAgain tries what is left, and reports whether nothing is any more.
func (n *Node) settleAgain() bool {
	t := n.trust
	if t.trouble() == nil {
		return true
	}
	t.mu.Lock()
	all, left := t.all, slices.Sorted(maps.Keys(t.left))
	t.mu.Unlock()
	if all != nil {
		n.settleDatabases()
	} else {
		before := replicasInUse(n.dir)
		for _, site := range left {
			err := n.settleSite(site)
			t.mu.Lock()
			if delete(t.left, site); err != nil {
				t.left[site] = err
			}
			t.mu.Unlock()
		}
		n.sayOutOfUse(before)
	}
	n.noteRan()
	return n.settled()
}

// settled reports whether nothing is left, and says so in the log when something
// is, now and then.
func (n *Node) settled() bool {
	err, now := n.trust.trouble(), n.o.Now()
	if err == nil {
		return true
	}
	t := n.trust
	t.mu.Lock()
	due := t.logged.IsZero() || now.Sub(t.logged) >= heldLogEvery
	if due {
		t.logged = now
	}
	t.mu.Unlock()
	if due {
		n.o.Logger.Error("cluster: what this node has of some databases is not known; until it is, their sites are neither copied here nor handed out, and this node tries again every minute", "error", err)
	}
	return false
}

// runSettle tries a follower's rest again until nothing is left. On the writer
// runHeld does it, which marks the sites that are ready then.
func (n *Node) runSettle(ctx context.Context) {
	t := time.NewTicker(n.heldPeriod())
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if n.settleAgain() {
				return
			}
		}
	}
}

// unsettled are the sites that are not known, for the list of the ones a writer
// holds back.
func (n *Node) unsettled() []HeldSite {
	t := n.trust
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []HeldSite
	for _, site := range slices.Sorted(maps.Keys(t.left)) {
		out = append(out, HeldSite{Site: site, Reason: dbreplica.ReasonUnreadable, Error: oneLine(t.left[site].Error())})
	}
	return out
}

// replicasInUse names the replicas that the records say are in use, for the log
// only.
func replicasInUse(dataDir string) map[string]string {
	out := map[string]string{}
	all, _ := dbreplica.List(dataDir)
	for site, s := range all {
		for _, r := range s.Records {
			if r.Use == dbreplica.UseReplica {
				out[site+"/"+r.Folder] = r.Data
			}
		}
	}
	return out
}

// sayOutOfUse logs which of the replicas that were in use before are not now.
func (n *Node) sayOutOfUse(before map[string]string) {
	if len(before) == 0 {
		return
	}
	all, _ := dbreplica.List(n.dir)
	gone := map[dbreplica.Reason][]string{}
	for site, s := range all {
		for _, r := range s.Records {
			if name := site + "/" + r.Folder; before[name] != "" && r.Use != dbreplica.UseReplica {
				gone[r.Reason] = append(gone[r.Reason], name)
			}
		}
	}
	for _, why := range slices.Sorted(maps.Keys(gone)) {
		slices.Sort(gone[why])
		n.o.Logger.Warn("cluster: "+why.Text()+": this node does not use the replicas it had of these databases any more; it keeps what is there of them",
			"databases", strings.Join(gone[why], ", "))
	}
}
