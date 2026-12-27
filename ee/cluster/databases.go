//go:build ee

package cluster

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
)

// What the state of a node's database replicas means for it: whether it is
// ready to take over, what it reports, what a promotion starts from, and the
// operator's switch for one site.

const (
	// replicaPatience: a replica that waits, or is behind, for longer keeps its
	// node from being promotable.
	replicaPatience = time.Minute
	// maxReportedHeld and maxReportedKept bound those lists in a report.
	maxReportedHeld = 20
	maxReportedKept = 20
	// keptReportEvery: listing the copies measures each one, so the report
	// does not do it at every poll.
	keptReportEvery = time.Minute

	// replicaReason begins every reason about a database replica.
	replicaReason = "database replica of "
	// replicaWayOut goes with such a reason where it refuses something.
	replicaWayOut     = "`sitebin cluster replica off <site>` goes on without a database's replica"
	databasesNotKnown = "which database replicas this node has is not known yet"
	noDatabaseCheck   = "nothing on this node can compare its database replicas with the writer's databases"

	// replicaReportMax: the replica manager reports every 30 s. A list that is
	// older says nothing of now.
	replicaReportMax = 3 * time.Minute
	// keptSizeRetry: a copy that could not be measured is tried again after this.
	keptSizeRetry = 10 * time.Minute
)

// databaseBook is what a node was told about its replicas, under report.mu.
type databaseBook struct {
	list  []dbreplica.Status // all of them, the worst first
	at    time.Time          // of the last SetDatabases; zero before the first
	check func(ctx context.Context) error
	// needed: a database here needs a replica to take over (needsReplicas), as
	// last read while there was no check or no list.
	needed bool
	// uncopied: with containers off, the sites with a database that is not
	// complete in their files (withoutFiles), as last read.
	uncopied []string
	// kept is the list of copies out of use as of keptAt, without sizes,
	// keptCount of all; keptUnknown: it could not be listed whole. A copy does
	// not change, so it is measured once.
	kept        []KeptCopy
	keptCount   int
	keptUnknown bool
	keptAt      time.Time
	sizes       map[string]keptSize
	measuring   bool
}

type keptSize struct {
	bytes int64
	err   error
	at    time.Time
}

// listed reports whether the list counts at now.
func (b *databaseBook) listed(now time.Time) bool {
	return !b.at.IsZero() && now.Sub(b.at) <= replicaReportMax
}

// SetDatabases sets how this node's database replicas are. It is every one the
// node has; until the first call the list is not known, which is not "none".
func (n *Node) SetDatabases(s []dbreplica.Status) {
	all := dbreplica.Worst(s, len(s))
	now := n.o.Now()
	n.report.mu.Lock()
	n.report.db.list, n.report.db.at = all, now
	n.report.mu.Unlock()
}

// ErrDatabasesNotReady is a check's answer while this node's start is not over:
// nobody can compare its replicas yet. The handover is refused with that alone,
// because it says nothing about any database.
var ErrDatabasesNotReady = errors.New("this node has just started and cannot compare its database replicas yet; try again in a minute")

// SetDatabaseCheck sets what a handover to this node asks after its catch-up:
// nil when every database here has what its primary had when it stopped.
func (n *Node) SetDatabaseCheck(fn func(ctx context.Context) error) {
	n.report.mu.Lock()
	n.report.db.check = fn
	n.report.mu.Unlock()
	n.readReplicaNeed()
}

// needsReplicas reports whether a database here would not start from complete
// files, or whether that cannot be told. With containers off no replica counts, and
// withoutFiles says the rest.
func (n *Node) needsReplicas() bool {
	if n.o.ContainersOff {
		return false
	}
	all, err := dbreplica.List(n.dir)
	if all == nil {
		return err != nil
	}
	for _, s := range all {
		if s.Err != nil || slices.ContainsFunc(s.Records, func(r dbreplica.Record) bool {
			return r.Use == dbreplica.UseReplica || !r.Files && r.Reason != dbreplica.ReasonEmpty
		}) {
			return true
		}
	}
	return false
}

// settleWithoutCheck is for a handover to a node with containers off: nobody there
// can ask a replica, and nothing feeds one. missing are the sites with a database
// that is not complete in their files here. A replica whose files are complete
// beside it ends: the primaries are stopped, so the files are the newer copy.
//
// Of a record that cannot be read it notes that nobody asked; a take-over goes by
// that once containers are on again. list is dbreplica.List.
func (n *Node) settleWithoutCheck(list func(string) (map[string]dbreplica.SiteRecords, error)) (missing []string, err error) {
	all, err := list(n.dir)
	if all == nil {
		return nil, err
	}
	var errs []error
	for site, s := range all {
		if s.Err != nil && len(s.Unreadable) == 0 {
			errs = append(errs, fmt.Errorf("the records of %s: %w", site, s.Err))
		}
		for _, folder := range s.Unreadable {
			errs = append(errs, dbreplica.SetNote(n.dir, site, folder, dbreplica.NoteNotApplied, dbreplica.LacksUnknown))
		}
		var ended []string
		for _, r := range s.Records {
			if r.Use == dbreplica.UseReplica && r.Files {
				ended = append(ended, r.Folder)
			}
		}
		if len(ended) > 0 {
			var others []string // of which this says nothing
			for _, r := range s.Records {
				if !slices.Contains(ended, r.Folder) {
					others = append(others, r.Folder)
				}
			}
			errs = append(errs, dbreplica.NoteCopied(n.dir, site, ended, others))
			s = dbreplica.ListSite(n.dir, site)
		}
		if n.siteLacks(site, s, func(r dbreplica.Record) bool { return r.Use == dbreplica.UseReplica || lacksFiles(r) }) {
			missing = append(missing, site)
		}
	}
	slices.Sort(missing)
	return missing, errors.Join(errs...)
}

// lacksFiles reports whether r's database is not complete in the site's files,
// although the writer has it.
func lacksFiles(r dbreplica.Record) bool {
	return !r.Files && (r.Use == dbreplica.UseReplica || r.Reason != dbreplica.ReasonEmpty)
}

// siteLacks reports whether one of the site's databases does, and the site is here:
// the records of one that was deleted go a little later.
func (n *Node) siteLacks(site string, s dbreplica.SiteRecords, does func(dbreplica.Record) bool) bool {
	if !slices.ContainsFunc(s.Records, does) {
		return false
	}
	gone, err := n.noSiteFolder(site)
	return err != nil || !gone
}

// withoutFiles are the sites that settleWithoutCheck answers, as far as they can be
// told, without a change.
func (n *Node) withoutFiles() (sites []string) {
	if !n.o.ContainersOff {
		return nil
	}
	all, _ := dbreplica.List(n.dir)
	for site, s := range all {
		if n.siteLacks(site, s, lacksFiles) {
			sites = append(sites, site)
		}
	}
	slices.Sort(sites)
	return sites
}

// notCopied says why a node with containers off is no target while the databases
// of sites are not in their files here; "" when there are none.
func notCopied(sites []string) string {
	if len(sites) == 0 {
		return ""
	}
	return "containers are off on this node (SITEBIN_CONTAINERS), and its copy of the databases of these sites is not complete yet: " +
		strings.Join(named(slices.Clone(sites), ""), ", ")
}

// readReplicaNeed reads needsReplicas into memory, where the decision of every
// request finds it, while there is no check or no list to go by.
func (n *Node) readReplicaNeed() {
	if !n.follower {
		return
	}
	now := n.o.Now()
	n.report.mu.Lock()
	enough := n.report.db.check != nil && n.report.db.listed(now)
	n.report.mu.Unlock()
	if enough {
		return
	}
	needed, uncopied := n.needsReplicas(), n.withoutFiles()
	n.report.mu.Lock()
	n.report.db.needed, n.report.db.uncopied = needed, uncopied
	n.report.mu.Unlock()
}

// HandingOver reports whether a switchover to this node is under way: from the
// writer's first call until this node starts again or the handover has ended.
// It can say no in between: the writer's first call holds for 30 s, and its
// pause may take longer before the prepare follows.
func (n *Node) HandingOver() bool { return n.draining.Load() }

// databaseCheck runs the check, nil when there is none, and says what a handover
// is refused with.
func (n *Node) databaseCheck() func(ctx context.Context) error {
	n.report.mu.Lock()
	defer n.report.mu.Unlock()
	return n.report.db.check
}

// refusedByDatabases is the message of a handover that the check ended: its
// words, cut, and then the way out, which is never cut.
func (n *Node) refusedByDatabases(what string, err error) string {
	return what + ": " + cleanText(strings.ReplaceAll(err.Error(), "\n", "; ")) + "; on " + n.id.Name + ", " + replicaWayOut
}

// databaseCurrency puts the replicas into a follower's c and answers the
// reasons they give against a promotion.
func (n *Node) databaseCurrency(c *Currency, now time.Time) []string {
	n.report.mu.Lock()
	defer n.report.mu.Unlock()
	b := &n.report.db
	var reasons []string
	listed := b.listed(now)
	if b.needed {
		switch {
		case b.check == nil:
			reasons = append(reasons, noDatabaseCheck)
		case !listed:
			reasons = append(reasons, databasesNotKnown)
		}
		c.DatabasesUnknown = !listed
	}
	if why := notCopied(b.uncopied); why != "" {
		reasons = append(reasons, why)
	}
	if !listed {
		return reasons
	}
	named, more := 0, 0
	for _, s := range b.list {
		if c.DatabaseCounts == nil {
			c.DatabaseCounts = map[dbreplica.State]int{}
		}
		c.DatabaseCounts[s.State]++
		why := replicaTrouble(s, now)
		switch {
		case why == "":
		case named < maxUnitsNamed:
			named++
			reasons = append(reasons, replicaReason+s.Site+"/"+s.Service+": "+why)
		default:
			more++
		}
	}
	if more > 0 {
		reasons = append(reasons, fmt.Sprintf("and %d more database replicas", more))
	}
	var parts []string
	if i := c.DatabaseCounts[dbreplica.Seeding]; i > 0 {
		parts = append(parts, fmt.Sprintf("%d being made", i))
	}
	if i := c.DatabaseCounts[dbreplica.None]; i > 0 {
		parts = append(parts, fmt.Sprintf("%d databases without one", i))
	}
	if len(parts) > 0 {
		c.Warnings = append(c.Warnings, "database replicas: "+strings.Join(parts, ", "))
	}
	c.Databases = slices.Clone(b.list[:min(len(b.list), dbreplica.MaxStatuses)])
	return reasons
}

// replicaTrouble says why s keeps its node from being promotable, "" when it
// does not.
func replicaTrouble(s dbreplica.Status, now time.Time) string {
	text := cmp.Or(s.Reason.Text(), string(s.State))
	switch s.State {
	case dbreplica.Broken:
		return text
	case dbreplica.Waiting:
		// A project that does not run has nothing to wait for.
		// A time in the future, from a clock that was ahead, is no short wait.
		if s.Reason != dbreplica.ReasonStopped && (now.Sub(s.Since) > replicaPatience || s.Since.Sub(now) > replicaPatience) {
			if s.Reason == dbreplica.ReasonUnreadable {
				text += "; `sitebin cluster replica off " + s.Site + "` on that node takes effect with the replica manager's next round"
			}
			return text
		}
	case dbreplica.Replicating:
		if s.Behind > replicaPatience {
			return "it is more than " + shortDuration(replicaPatience) + " behind"
		}
	}
	return ""
}

// ownLists adds what a node reports of its disk and of the sites it holds back.
// It is not for the hot paths.
func (n *Node) ownLists(c *Currency) {
	held := n.HeldSites() // nothing on a follower
	held = held[:min(len(held), maxReportedHeld)]
	for i := range held {
		held[i].Error = cleanText(held[i].Error)
	}
	if len(held) > 0 {
		c.Held = held
	}

	// The disk is read without the lock, which the decision of every request
	// takes.
	now := n.o.Now()
	n.report.mu.Lock()
	b := &n.report.db
	due := b.keptAt.IsZero() || now.Sub(b.keptAt) >= keptReportEvery || now.Before(b.keptAt)
	if due {
		b.keptAt = now
	}
	n.report.mu.Unlock()
	if due {
		// With an error it has what could be read.
		all, err := keptCopies(n.dir)
		slices.SortStableFunc(all, func(x, y KeptCopy) int {
			switch {
			case x.Waits == y.Waits:
				return 0
			case x.Waits:
				return -1
			}
			return 1
		})
		n.report.mu.Lock()
		b.keptCount, b.keptUnknown, b.kept = len(all), err != nil, all[:min(len(all), maxReportedKept)]
		n.report.mu.Unlock()
	}
	n.report.mu.Lock()
	defer n.report.mu.Unlock()
	c.KeptCopies, c.KeptCount, c.KeptUnknown = slices.Clone(b.kept), b.keptCount, b.keptUnknown
	var unmeasured []KeptCopy
	for i := range c.KeptCopies {
		k := &c.KeptCopies[i]
		size, tried := b.sizes[k.key()]
		if tried && size.err == nil {
			k.Bytes = size.bytes
			continue
		}
		k.SizeUnknown = true
		if !tried || now.Sub(size.at) >= keptSizeRetry {
			unmeasured = append(unmeasured, *k)
		}
	}
	if len(unmeasured) > 0 && !b.measuring {
		b.measuring = true
		go n.measureKept(unmeasured)
	}
}

// measureKept measures the copies one after the other. It walks every file of
// each, so no poll waits for it.
func (n *Node) measureKept(copies []KeptCopy) {
	measure := n.o.copySize
	if measure == nil {
		measure = dbreplica.CopySize
	}
	for _, k := range copies {
		bytes, err := measure(n.dir, k.Site, k.Folder, k.Name)
		n.report.mu.Lock()
		if n.report.db.sizes == nil {
			n.report.db.sizes = map[string]keptSize{}
		}
		n.report.db.sizes[k.key()] = keptSize{bytes: bytes, err: err, at: n.o.Now()}
		n.report.mu.Unlock()
	}
	n.report.mu.Lock()
	n.report.db.measuring = false
	n.report.mu.Unlock()
}

func (c KeptCopy) key() string { return c.Site + "/" + c.Folder + "/" + c.Name }

// cloneDatabases copies what c points to of databases.
func (c *Currency) cloneDatabases() {
	c.Databases = slices.Clone(c.Databases)
	c.DatabaseCounts = maps.Clone(c.DatabaseCounts)
	c.Held = slices.Clone(c.Held)
	c.KeptCopies = slices.Clone(c.KeptCopies)
}

// checkDatabaseReport bounds and cleans what a peer reports of databases.
func checkDatabaseReport(c *Currency) {
	clean := func(r dbreplica.Reason) dbreplica.Reason { return dbreplica.Reason(cleanText(string(r))) }
	c.Databases = c.Databases[:min(len(c.Databases), dbreplica.MaxStatuses)]
	for i := range c.Databases {
		s := &c.Databases[i]
		s.Site, s.Service = cleanText(s.Site), cleanText(s.Service)
		s.State, s.Reason = dbreplica.State(cleanText(string(s.State))), clean(s.Reason)
	}
	maps.DeleteFunc(c.DatabaseCounts, func(s dbreplica.State, count int) bool {
		switch s {
		case dbreplica.Replicating, dbreplica.Waiting, dbreplica.Broken, dbreplica.Seeding, dbreplica.None:
			return count < 0
		}
		return true
	})
	c.Held = c.Held[:min(len(c.Held), maxReportedHeld)]
	for i := range c.Held {
		h := &c.Held[i]
		h.Site, h.Folder, h.Error, h.Reason = cleanText(h.Site), cleanText(h.Folder), cleanText(h.Error), clean(h.Reason)
		h.Copies = nil // a report has none
	}
	c.KeptCopies = c.KeptCopies[:min(len(c.KeptCopies), maxReportedKept)]
	for i := range c.KeptCopies {
		k := &c.KeptCopies[i]
		k.Site, k.Folder, k.Service, k.Name = cleanText(k.Site), cleanText(k.Folder), cleanText(k.Service), cleanText(k.Name)
		k.Why, k.Stays = clean(k.Why), clean(k.Stays)
	}
	c.KeptCount = max(c.KeptCount, 0)
}

// fitReport shortens the lists of a report until a peer takes it: the longest
// first, each from its end, where what matters least is. The counts stay.
func fitReport(req *PollRequest) {
	c := req.Currency
	for c != nil {
		b, err := json.Marshal(req)
		if err != nil || len(b) <= maxPollBody {
			return
		}
		size := func(v any) int { b, _ := json.Marshal(v); return len(b) }
		d, h, k := size(c.Databases), size(c.Held), size(c.KeptCopies)
		switch {
		case len(c.Databases) > 0 && d >= h && d >= k:
			c.Databases = c.Databases[:len(c.Databases)/2]
		case len(c.Held) > 0 && h >= k:
			c.Held = c.Held[:len(c.Held)/2]
		case len(c.KeptCopies) > 0:
			c.KeptCopies = c.KeptCopies[:len(c.KeptCopies)/2]
		default:
			return
		}
	}
}
