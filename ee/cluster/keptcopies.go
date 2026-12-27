//go:build ee

package cluster

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/internal/store"
)

// The end of the database copies that are out of use.
//
// Such a copy may hold what no other one has, so a person decides about it:
// `sitebin cluster replica use` or `forget`. It does not wait for ever. The
// note beside it (dbreplica.Kept) says since when it is out of use, and
// everything follows from that date: it is deleted 30 days later, and the
// operator is mailed when it begins to wait and seven days before it goes. One
// that the owner's own restore or import replaced goes after seven days, without
// a mail. No start, no role and no new version begins that again.
//
// Each node does this for the copies it has, once a minute, whatever its role.
// Three things keep a copy past its day, for as long as they last: the node is
// putting a copy of the database to use, the site is locked, or no node serves the
// database, so that the copy may be all there is of it. Afterwards it has seven
// more days, with a mail.
//
// A clock that is set ahead while the node runs ends nothing at once: every copy
// that would be near its end by it has seven days again, with a mail. A node that
// starts cannot tell this from having been off, and goes by the date.
//
// What cannot be told deletes nothing, sends nothing and changes no date: the
// round leaves the copy as it is. So does a handover, which is over soon. A site
// that was deleted takes its copies with it at once.

const (
	// keptAskEvery is how often a follower asks the writer for a database whose
	// copy is near its end.
	keptAskEvery = time.Hour
	// keptAskMax bounds one such question: the writer lists the site for it.
	keptAskMax = 30 * time.Second
	// keptWriterAway is how long a follower goes without its writer before it
	// takes it that nobody serves the database: longer than an upgrade takes.
	keptWriterAway = time.Hour
	// keptLogEvery is how often the log repeats what is wrong with a copy.
	keptLogEvery = 24 * time.Hour
	// keptClockSlack is how far the clock may run ahead of the time that passed,
	// from one round to the next, before it counts as set ahead.
	keptClockSlack = time.Hour
	// keptSayDaily is how often it says that a mail about one cannot be sent.
	keptSayDaily = 24 * time.Hour
	// keptDayLayout is a day, in UTC, as the mails and the status write it.
	keptDayLayout = "2006-01-02"
)

// keptBook is what this process remembers of the copies that are out of use.
// Everything that has to last is in their notes.
type keptBook struct {
	mu     sync.Mutex // held for a whole round
	mailed map[keptKey]keptMailed
	// wall and ran are the clock and the process's running time at the last
	// round; jumped is when the clock was last found to have been set ahead.
	wall   time.Time
	ran    time.Duration
	jumped time.Time
	served map[string]writerServes // by site; a follower's
	clocks keptClocks
	logged map[string]time.Time // when a line was last written

	// For this package's tests only: ask, when set, answers in the writer's place,
	// update in dbreplica.UpdateKept's, and running says how long the process has
	// run.
	running    func() time.Duration
	beforeSave func() // before putAside writes the record
	ask        func(ctx context.Context, site string) (keptAnswer, error)
	update     func(dataDir, site, folder, name string, change func(*dbreplica.Kept)) (dbreplica.Kept, error)
}

type keptKey struct{ site, folder, name string }

// keptMailed is what the mailer took and the copy's note does not say yet.
type keptMailed struct{ told, warned time.Time }

// keptAnswer is what the writer says of a site: that it lacks one of its
// databases, and that the site is locked.
type keptAnswer struct{ lacks, locked bool }

// writerServes is the writer's last answer about a site, and when it came.
type writerServes struct {
	at time.Time
	keptAnswer
}

// runKept runs keptRound once a minute until ctx ends. The first round waits as
// long: the host's mailer comes after Boot.
func (n *Node) runKept(ctx context.Context) {
	n.kept.mu.Lock()
	n.watchClock(n.o.Now())
	n.kept.mu.Unlock()
	t := time.NewTicker(n.heldPeriod())
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			n.keptRound(ctx)
		}
	}
}

// keptRound goes over the copies of databases that are out of use on this node:
// it mails what is due, writes down what keeps one, and deletes the ones whose
// time is over and those of deleted sites.
func (n *Node) keptRound(ctx context.Context) {
	n.kept.mu.Lock()
	defer n.kept.mu.Unlock()
	now := n.o.Now()
	n.watchClock(now)
	if !n.keptTurn() {
		return
	}
	sites, err := dbreplica.List(n.dir)
	if sites == nil && err != nil {
		n.keptTrouble(now, "", "cluster: the copies of databases that are out of use cannot be listed, and all stay", err)
		return
	}
	there := map[keptKey]bool{}
	for _, site := range slices.Sorted(maps.Keys(sites)) {
		if ctx.Err() != nil {
			return
		}
		n.keptSite(ctx, site, sites[site].Records, now, there)
	}
	maps.DeleteFunc(n.kept.mailed, func(k keptKey, _ keptMailed) bool { return !there[k] })
	maps.DeleteFunc(n.kept.served, func(site string, _ writerServes) bool { _, ok := sites[site]; return !ok })
	maps.DeleteFunc(n.kept.logged, func(_ string, at time.Time) bool { return now.Sub(at) > keptSayDaily })
	n.dropDatabaseNotes(now)
}

var processStart = time.Now()

// watchClock compares how far the clock went since the last round with how long
// the process ran meanwhile.
func (n *Node) watchClock(now time.Time) {
	running := n.kept.running
	if running == nil {
		running = func() time.Duration { return time.Since(processStart) }
	}
	ran := running()
	// Round(0) drops the reading that does not follow the clock.
	ahead := now.Round(0).Sub(n.kept.wall.Round(0)) - (ran - n.kept.ran)
	if !n.kept.wall.IsZero() && ahead > keptClockSlack {
		n.kept.jumped = now
		n.o.Logger.Error("cluster: the clock jumped ahead; a copy of a database that would end by it now has seven days, with a mail", "by", ahead.Round(time.Minute))
	}
	if now.Before(n.kept.jumped) {
		n.kept.jumped = now // it was set back
	}
	n.kept.wall, n.kept.ran = now, ran
}

// keptTurn reports whether this process decides about copies now. It does not
// while the state names it something else than what it runs as, which ends it, nor
// during a handover.
func (n *Node) keptTurn() bool {
	st := n.cur.Load()
	return st != nil && n.follower == (st.Writer != n.id.NodeID) && !n.sw.handing.Load() && !n.draining.Load()
}

// keptSite is keptRound for one site. It adds the copies there are to there.
func (n *Node) keptSite(ctx context.Context, site string, records []dbreplica.Record, now time.Time, there map[keptKey]bool) {
	n.finishRemovals(site, now)
	if n.o.ContainersOff && n.DatabasesKnown(site) == nil {
		n.putAsideReplaced(site, records, now)
	}
	copies, err := dbreplica.ListKept(n.dir, site)
	if err != nil {
		n.keptTrouble(now, site, "cluster: the copies of a site's databases that are out of use cannot all be read, and those stay", err, "site", site)
	}
	unknown, _ := dbreplica.ListUnknown(n.dir, site) // what it cannot read, ListKept says
	for _, name := range unknown {
		if n.keptLogDue(now, site+"/"+name, keptLogEvery) {
			n.o.Logger.Warn("cluster: a folder beside the copies of a database has a name Sitebin does not know, and it is not deleted", "site", site, "folder", name)
		}
	}
	for _, k := range copies {
		there[keptKey{site, k.Folder, k.Name}] = true
	}
	if len(copies) == 0 && !n.o.ContainersOff {
		return
	}
	if gone, err := n.SiteGone(site); err != nil {
		n.keptTrouble(now, site, "cluster: whether a site was deleted cannot be told, and the copies of its databases stay", err, "site", site)
		return
	} else if gone {
		n.dropCopies(site, now)
		return
	}
	if member, by := n.clockAhead(); by > 0 {
		if n.keptLogDue(now, "clock", keptSayDaily) {
			n.o.Logger.Error("cluster: this node's clock is ahead of another member's, and no copy of a database that is out of use is deleted until they agree", "member", member, "by", by.Round(time.Minute))
		}
		// Nothing was mailed meanwhile: once they agree, whoever a copy belongs
		// to is told first, as after a jump.
		n.kept.jumped = now
		return
	}
	f := n.keptFacts(site)
	for _, k := range copies {
		n.keptCopy(ctx, f, k, now)
	}
}

// keptCopy is keptRound for one copy.
func (n *Node) keptCopy(ctx context.Context, f keptFacts, k dbreplica.Kept, now time.Time) {
	stay, unknown := n.keptBy(ctx, f, k, now, false)
	if unknown != nil {
		stay = k.Stay
	}
	k, ok := n.settleKept(f, k, stay, now)
	if !ok {
		return
	}
	if unknown != nil {
		if k.Over(now) || k.Warn(now) {
			n.keptTrouble(now, k.Name, "cluster: whether a copy of a database is still needed cannot be told, and the copy stays", unknown, n.keptArgs(f, k)...)
		}
		return
	}
	if k.Over(now) {
		n.endCopy(ctx, k, f.site, now)
		return
	}
	var m opMail
	sent := keptMailed{}
	switch end := k.Warn(now); {
	case end:
		sent.warned = now
		if k.Told.IsZero() {
			sent.told = now // this mail says all that the first one would
		}
		m = n.keptMail(f, k, now)
	case k.Waits && k.Told.IsZero():
		sent.told = now
		m = n.keptMail(f, k, time.Time{})
	default:
		return
	}
	if !n.sendKept(m) {
		n.keptUnsent(f, k, now)
		return
	}
	if n.kept.mailed == nil {
		n.kept.mailed = map[keptKey]keptMailed{}
	}
	n.kept.mailed[keptKey{f.site, k.Folder, k.Name}] = sent
	n.settleKept(f, k, stay, now)
}

// settleKept brings the note of a copy up to date, and answers what it says then:
// a date that can be true, the mails that went out, and what keeps the copy. After
// false it could not be written, and nothing may go by it.
func (n *Node) settleKept(f keptFacts, k dbreplica.Kept, stay dbreplica.Reason, now time.Time) (dbreplica.Kept, bool) {
	key := keptKey{f.site, k.Folder, k.Name}
	mailed, jumped := n.kept.mailed[key], n.kept.jumped
	reset := false
	settle := func(k *dbreplica.Kept) {
		if k.Told.IsZero() {
			k.Told = mailed.told
		}
		if !mailed.warned.IsZero() {
			k.Warned = mailed.warned
		}
		if !keptDateHolds(*k, f.meta.CreatedAt, now) {
			k.Since, k.Warned = now, time.Time{}
			reset = true
		}
		if k.Freed.After(now) {
			k.Freed = now
		}
		if k.Warned.After(now) {
			k.Warned = time.Time{}
		}
		// The end it has may be near only because the clock jumped.
		if !jumped.IsZero() && k.Freed.Before(jumped) && !jumped.Before(k.Planned().Add(-dbreplica.NoticeBefore)) {
			k.Freed, k.Warned = now, time.Time{}
		}
		if k.Stay != stay {
			if stay == "" {
				k.Freed = now
			}
			k.Stay, k.Warned = stay, time.Time{}
		}
	}
	want := k
	if settle(&want); want == k {
		return k, true
	}
	defer dbreplica.LockCopies(f.site)()
	update := n.kept.update
	if update == nil {
		update = dbreplica.UpdateKept
	}
	got, err := update(n.dir, f.site, k.Folder, k.Name, settle)
	if err != nil {
		n.keptTrouble(now, k.Name, "cluster: the note of a database copy that is out of use cannot be written, and the copy stays", err, n.keptArgs(f, k)...)
		return k, false
	}
	delete(n.kept.mailed, key)
	if reset {
		n.o.Logger.Warn("cluster: since when a copy of a database is out of use was missing or cannot be true, and counts from now", n.keptArgs(f, got)...)
	}
	return got, true
}

// keptDateHolds reports whether the copy can have gone out of use when its note
// says. The clock may have been wrong then: no copy is older than its site, or
// than the day it was named after, nor from the future.
func keptDateHolds(k dbreplica.Kept, created, now time.Time) bool {
	if k.Since.IsZero() || k.Since.After(now) {
		return false
	}
	named, _ := time.Parse("20060102", strings.Split(k.Name, "-")[1])
	for _, earliest := range []time.Time{created, named} {
		if !earliest.After(now) && k.Since.Before(earliest) {
			return false
		}
	}
	return true
}

// keptFacts is what a round knows of a site whose databases have copies that are
// out of use.
type keptFacts struct {
	site string
	meta store.Meta
	held []HeldSite // what a writer lacks of it
	err  error      // why it is not known what keeps a copy
}

func (n *Node) keptFacts(site string) keptFacts {
	f := keptFacts{site: site}
	root, err := os.OpenRoot(n.dir)
	if err != nil {
		f.err = err
		return f
	}
	defer root.Close()
	m, ok, err := siteMeta(root, site)
	if err == nil && !ok {
		err = errors.New("the site is not on this node, which has not been told that it was deleted")
	}
	f.meta = m
	if f.err = cmp.Or(err, n.DatabasesKnown(site)); f.err == nil && !n.follower {
		f.held, f.err = heldFolders(n.dir, site, n.o.ComposeServices)
	}
	return f
}

// keptBy answers what keeps the copy past its day, "" for nothing. After an error
// nobody knows. With sure, the writer is asked whatever it said before.
func (n *Node) keptBy(ctx context.Context, f keptFacts, k dbreplica.Kept, now time.Time, sure bool) (dbreplica.Reason, error) {
	if f.err != nil {
		return "", f.err
	}
	// Whoever asked for one of the folder's copies compares it with the others.
	inUse, err := dbreplica.UseAsked(n.dir, f.site, k.Folder)
	if err != nil {
		return "", err
	}
	lacks := false
	for _, h := range f.held {
		if h.Folder != "" && h.Folder != k.Folder {
			continue
		}
		switch h.Reason {
		case dbreplica.ReasonTakingOver: // a replica is to be moved into the site's files
			if n.o.ContainersOff {
				lacks = true // by nobody
			} else {
				inUse = true
			}
		default:
			lacks = true
		}
	}
	switch {
	case inUse:
		return dbreplica.ReasonInUse, nil
	case f.meta.Locked != nil:
		// For as long as the lock's own rules let the site be, which goes with
		// all of its copies then.
		return dbreplica.ReasonLocked, nil
	case n.follower && (sure || keptIsNear(k, now)):
		a, err := n.writerSays(ctx, f.site, now, sure)
		if err != nil {
			return "", err
		}
		if member, by := n.clockAhead(); by > 0 {
			return "", fmt.Errorf("this node's clock is %s ahead of %s's", by.Round(time.Minute), member)
		}
		if a.locked {
			return dbreplica.ReasonLocked, nil
		}
		lacks = a.lacks
	}
	if lacks {
		return dbreplica.ReasonOnlyCopy, nil
	}
	return "", nil
}

// keptIsNear reports whether it matters to the copy by now whether the writer has
// the database.
func keptIsNear(k dbreplica.Kept, now time.Time) bool {
	from := k.Planned()
	if k.Waits {
		from = from.Add(-dbreplica.NoticeBefore)
	}
	return k.Stay == dbreplica.ReasonOnlyCopy || k.Stay == dbreplica.ReasonLocked || !now.Before(from)
}

// writerSays is what the writer says of the site to a follower: whether nobody
// serves one of its databases, as far as a follower can tell, which is so when
// the writer holds the site back or there is no writer to ask; and whether the
// site is locked, of which this node may not have heard yet.
func (n *Node) writerSays(ctx context.Context, site string, now time.Time, sure bool) (keptAnswer, error) {
	if w, ok := n.kept.served[site]; ok && !sure && !now.Before(w.at) && now.Sub(w.at) < keptAskEvery {
		return w.keptAnswer, nil
	}
	ask := n.kept.ask
	if ask == nil {
		ask = n.askWriterLacks
	}
	a, err := ask(ctx, site)
	if err != nil {
		last := n.decide(now, n.cur.Load()).LastContact
		if last.IsZero() {
			last = n.mail.start
		}
		if ctx.Err() != nil || now.Sub(last) < keptWriterAway {
			return keptAnswer{}, fmt.Errorf("the writer has not said whether it has the database: %w", err)
		}
		a = keptAnswer{lacks: true}
	}
	if n.kept.served == nil {
		n.kept.served = map[string]writerServes{}
	}
	n.kept.served[site] = writerServes{at: now, keptAnswer: a}
	return a, nil
}

// askWriterLacks asks the writer for the site's file list, as the replicator does.
// It hands that out only while it lacks none of the site's databases, with the
// site's meta.json, which says whether the site is locked.
func (n *Node) askWriterLacks(ctx context.Context, site string) (keptAnswer, error) {
	var none keptAnswer
	ctx, cancel := context.WithTimeout(ctx, keptAskMax)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, repl.ManifestPath+"?"+url.Values{"unit": {store.SiteUnit(site)}}.Encode(), nil)
	if err != nil {
		return none, err
	}
	resp, err := writerCaller{n}.DoWriter(req)
	if err != nil {
		return none, err
	}
	if st := n.cur.Load(); st != nil {
		n.noteClockDate(st.Writer, resp.Header.Get("Date"))
	}
	if resp.StatusCode == http.StatusOK {
		defer resp.Body.Close()
		var a struct {
			Site repl.SiteAnswer `json:"site"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, repl.MaxManifest)).Decode(&a); err != nil {
			return none, err
		}
		return keptSiteSays(a.Site)
	}
	err = decodePeerError(resp)
	var pe *PeerError
	if errors.As(err, &pe) && pe.Status == http.StatusServiceUnavailable && pe.Code == repl.CodeSiteNotReady {
		return keptAnswer{lacks: true}, nil
	}
	return none, err
}

var errSiteUnknown = errors.New("the writer does not know the site")

// keptSiteSays is what the writer's answer about a site that it has says: whether
// it is locked. After an error that cannot be told.
func keptSiteSays(site repl.SiteAnswer) (keptAnswer, error) {
	if !site.Exists {
		return keptAnswer{}, errSiteUnknown
	}
	m, err := store.DecodeMeta(site.Meta)
	if err != nil {
		return keptAnswer{}, fmt.Errorf("whether the site is locked cannot be read from the writer's answer: %w", err)
	}
	return keptAnswer{locked: m.Locked != nil}, nil
}

// ---- the other members' clocks ----

// keptClocks is how far this node's clock was ahead of each member's, by the
// Date of its last answer. It has its own lock: the polls must not wait for a
// round.
type keptClocks struct {
	mu    sync.Mutex
	ahead map[string]time.Duration // by node id
}

func (n *Node) noteClockDate(member, date string) {
	if at, err := http.ParseTime(date); err == nil {
		n.noteClock(member, n.o.Now().Sub(at))
	}
}

func (n *Node) noteClock(member string, ahead time.Duration) {
	c := &n.kept.clocks
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ahead == nil {
		c.ahead = map[string]time.Duration{}
	}
	c.ahead[member] = ahead
}

func (n *Node) clocksKnown() int {
	c := &n.kept.clocks
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.ahead)
}

// clockAhead answers a member whose clock this node's is far ahead of, and by
// how much; zero when there is none. A node that was off for long and one whose
// clock is wrong look the same to itself, and not to the others.
func (n *Node) clockAhead() (member string, by time.Duration) {
	st := n.cur.Load()
	if st == nil {
		return "", 0
	}
	c := &n.kept.clocks
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, e := range st.Nodes {
		if a := c.ahead[e.ID]; e.ID != n.id.NodeID && a > keptClockSlack && a > by {
			member, by = e.Name, a
		}
	}
	return member, by
}

// putAsideReplaced makes kept copies of what the site's records only name as
// replaced. That is safe where no container can hold it.
func (n *Node) putAsideReplaced(site string, records []dbreplica.Record, now time.Time) {
	for _, r := range records {
		if r.Old == "" {
			continue
		}
		if err := n.putAside(site, r.Folder, now); err != nil {
			n.keptTrouble(now, site+"/"+r.Folder, "cluster: a copy of a database that was replaced cannot be put out of use, and stays", err, "site", site, "folder", r.Folder)
		}
	}
}

func (n *Node) putAside(site, folder string, now time.Time) error {
	defer dbreplica.LockCopies(site)()
	r, ok, err := dbreplica.Load(n.dir, site, folder)
	if err != nil || !ok || r.Old == "" {
		return err
	}
	there, err := replacedIsThere(n.dir, site, r)
	if err != nil {
		return err
	}
	// One that is not there was put aside by a try that was cut, or is gone:
	// either way the record names it no more.
	if there {
		k := dbreplica.Kept{Why: whyReplaced(r), Waits: true, Since: r.OldSince}
		if k.Since.IsZero() {
			k.Since = now
		}
		if err := dbreplica.Keep(n.dir, site, folder, r.Old, k.Noted(now)); err != nil {
			return err
		}
	}
	r.Old, r.OldSince = "", time.Time{}
	if n.kept.beforeSave != nil {
		n.kept.beforeSave()
	}
	if _, err := dbreplica.Save(n.dir, site, r); err != nil {
		return err
	}
	// `sitebin cluster replica forget` runs in a process of its own. It notes
	// that the database may start, keeps every copy and removes the record: what
	// was just written would bring that back. One that names data which is still
	// there stays all the same.
	if started, err := startedHere(n.dir, site, folder); err != nil || !started {
		return err
	}
	if r.Data != "" {
		copies, err := dbreplica.ListCopies(n.dir, site, folder)
		if err != nil || slices.Contains(copies, r.Data) {
			return err
		}
	}
	return dbreplica.RemoveRecord(n.dir, site, folder)
}

// whyReplaced is why the data that a record names as replaced went out of use.
func whyReplaced(r dbreplica.Record) dbreplica.Reason {
	if r.Reason == dbreplica.ReasonOlderVersion || r.Reason == dbreplica.ReasonInterrupted {
		return r.Reason
	}
	return dbreplica.ReasonReplaced
}

// replacedIsThere reports whether the data the record names as replaced lies
// beside it, under that name still.
func replacedIsThere(dataDir, site string, r dbreplica.Record) (bool, error) {
	copies, err := dbreplica.ListCopies(dataDir, site, r.Folder)
	return err == nil && slices.Contains(copies, r.Old), err
}

// finishRemovals does the rest of the removals that were cut.
func (n *Node) finishRemovals(site string, now time.Time) {
	defer dbreplica.LockCopies(site)()
	cut, err := dbreplica.ListCutRemovals(n.dir, site)
	for _, k := range cut {
		err = cmp.Or(err, dbreplica.RemoveKept(n.dir, site, k.Folder, k.Name))
	}
	if err != nil {
		n.keptTrouble(now, site, "cluster: what is left of a database copy that is deleted cannot be removed", err, "site", site)
	}
}

// dropCopies removes the copies of a deleted site, whatever their notes say. With
// containers on, the rest of what the node has of its databases goes with the
// containers that run on it.
func (n *Node) dropCopies(site string, now time.Time) {
	defer dbreplica.LockCopies(site)()
	copies, err := dbreplica.ListKept(n.dir, site)
	f := keptFacts{site: site}
	for _, k := range copies {
		if rerr := dbreplica.RemoveKept(n.dir, site, k.Folder, k.Name); rerr != nil {
			err = cmp.Or(rerr, err)
			continue
		}
		n.o.Logger.Info("cluster: a copy of a database is deleted, because its site is", n.keptArgs(f, k)...)
	}
	if n.o.ContainersOff {
		err = cmp.Or(err, dbreplica.RemoveSite(n.dir, site))
	}
	if err != nil {
		n.keptTrouble(now, site, "cluster: the copies of a deleted site's databases cannot be removed", err, "site", site)
	}
}

// dropDatabaseNotes removes what the node noted down about the databases of
// deleted sites. A writer that runs containers does that itself.
func (n *Node) dropDatabaseNotes(now time.Time) {
	if !n.follower && !n.o.ContainersOff {
		return
	}
	sites, err := dbreplica.DatabaseSites(n.dir)
	listed, lerr := dbreplica.ListNotHere(n.dir)
	err = cmp.Or(err, lerr)
	for _, site := range slices.Compact(slices.Sorted(slices.Values(append(sites, slices.Collect(maps.Keys(listed))...)))) {
		if gone, gerr := n.SiteGone(site); gerr != nil || !gone {
			err = cmp.Or(err, gerr)
			continue
		}
		err = cmp.Or(err, dbreplica.RemoveDatabases(n.dir, site))
	}
	if err != nil {
		n.keptTrouble(now, "", "cluster: what was noted down about the databases of deleted sites cannot be removed", err)
	}
}

// endCopy deletes a copy whose time is over, if it still is when everything is
// asked again and nobody else moves copies of the site.
func (n *Node) endCopy(ctx context.Context, k dbreplica.Kept, site string, now time.Time) {
	// The writer is asked, and the copy is measured, while nobody waits for the
	// site's copies. What is known here is read after that.
	bytes := n.keptBytes(site, k)
	if _, err := n.keptBy(ctx, n.keptFacts(site), k, now, true); err != nil {
		n.keptTrouble(now, k.Name, "cluster: whether a copy of a database is still needed cannot be told, and the copy stays", err, "site", site, "copy", k.Folder+"/"+k.Name)
		return
	}
	unlock := sync.OnceFunc(dbreplica.LockCopies(site))
	defer unlock()
	copies, _ := dbreplica.ListKept(n.dir, site)
	i := slices.IndexFunc(copies, func(o dbreplica.Kept) bool { return o.Folder == k.Folder && o.Name == k.Name })
	if i < 0 || !copies[i].Over(now) {
		return
	}
	k = copies[i]
	f := n.keptFacts(site)
	args := append(n.keptArgs(f, k), "bytes", bytes)
	stay, err := n.keptBy(ctx, f, k, now, false) // the writer's answer is a moment old
	if err != nil {
		n.keptTrouble(now, k.Name, "cluster: whether a copy of a database is still needed cannot be told, and the copy stays", err, args...)
		return
	}
	if stay != "" || !n.keptTurn() || ctx.Err() != nil {
		return // the next round writes it down
	}
	err = dbreplica.SetGone(n.dir, site, k.Folder, k.Name)
	unlock() // it is no copy any more, and removing it may take long
	if err == nil {
		err = dbreplica.RemoveKept(n.dir, site, k.Folder, k.Name)
	}
	if err != nil {
		n.keptTrouble(now, k.Name, "cluster: a copy of a database whose time is over cannot be removed", err, args...)
		return
	}
	n.o.Logger.Info("cluster: a copy of a database that was out of use is deleted, because its time is over", args...)
}

// keptArgs is what a line of the log says of a copy.
func (n *Node) keptArgs(f keptFacts, k dbreplica.Kept) []any {
	args := []any{"site", f.site, "node", n.id.Name, "service", cmp.Or(databaseService(n.dir, f.site, k.Folder, f.meta), "unknown"),
		"copy", k.Folder + "/" + k.Name, "why", keptWhy(k.Why), "out_of_use_since", mailTime(k.Since)}
	if k.Waits {
		args = append(args, "told", mailTime(k.Told), "warned", mailTime(k.Warned))
	}
	return args
}

// keptTrouble logs what is wrong with subject, once per keptLogEvery.
func (n *Node) keptTrouble(now time.Time, subject, msg string, err error, args ...any) {
	if n.keptLogDue(now, subject+" "+msg, keptLogEvery) {
		n.o.Logger.Error(msg, append(args, "error", err)...)
	}
}

func (n *Node) keptLogDue(now time.Time, line string, every time.Duration) bool {
	if last, ok := n.kept.logged[line]; ok && !now.Before(last) && now.Sub(last) < every {
		return false
	}
	if n.kept.logged == nil {
		n.kept.logged = map[string]time.Time{}
	}
	n.kept.logged[line] = now
	return true
}

func (n *Node) keptBytes(site string, k dbreplica.Kept) int64 {
	size, _ := dbreplica.CopySize(n.dir, site, k.Folder, k.Name)
	return size
}

// ---- the mails ----

func (n *Node) sendKept(m opMail) bool {
	n.mail.mu.Lock()
	send := n.mail.send
	n.mail.mu.Unlock()
	return send != nil && send(m.key, m.subject, m.body)
}

// keptUnsent says once a day that a mail about the copy could not be sent.
func (n *Node) keptUnsent(f keptFacts, k dbreplica.Kept, now time.Time) {
	args := n.keptArgs(f, k)
	switch {
	case !k.Warn(now):
		if n.keptLogDue(now, k.Name+" told", keptSayDaily) {
			n.o.Logger.Warn("cluster: a copy of a database waits for a decision, and the operator could not be told by mail", append(args, "deleted_on", mailTime(k.Planned()))...)
		}
	case !n.keptLogDue(now, k.Name+" warned", keptSayDaily):
	case k.Stay != "":
		n.o.Logger.Error("cluster: a copy of a database stays, because no node serves the database, and the mail that says so cannot be sent", args...)
	default:
		n.o.Logger.Error("cluster: a copy of a database is about to be deleted, and the mail that says so cannot be sent; the copy is deleted all the same", append(args, "deleted_on", mailTime(k.Ends()))...)
	}
}

// keptMail is the mail about a copy that waits for a decision: that it does or,
// with now, that it is about to be deleted, or is not because no node serves its
// database. The subject says it all, since a digest shows nothing else.
func (n *Node) keptMail(f keptFacts, k dbreplica.Kept, now time.Time) opMail {
	self, site := n.id.Name, f.site
	ends, key, stays := k.Planned(), ":begin", false
	if !now.IsZero() {
		key = ":end"
		if stays = k.Stay != ""; !stays {
			k.Warned = now
			ends = k.Ends()
		}
	}
	day := ends.UTC().Format(keptDayLayout)
	m := opMail{key: n.id.NodeID + ":kept:" + k.Name + key}
	var b strings.Builder
	switch {
	case now.IsZero():
		m.subject = fmt.Sprintf("%s keeps a copy of a database of site %s until %s", self, site, day)
		fmt.Fprintf(&b, "%s has a copy of a database that is out of use. It is deleted on %s, unless you decide about it before.", self, day)
		if k.Stay != "" {
			fmt.Fprintf(&b, " It stays for now: %s.", k.Stay.Text())
		}
	case stays:
		m.subject = fmt.Sprintf("%s does not delete a copy of a database of site %s on %s", self, site, day)
		fmt.Fprintf(&b, "%s has a copy of a database that is out of use. It is not deleted on %s, because no node serves this database. "+
			"It stays until you decide or the database runs again.", self, day)
	default:
		m.subject = fmt.Sprintf("%s deletes a copy of a database of site %s on %s", self, site, day)
		fmt.Fprintf(&b, "%s has a copy of a database that is out of use. It is deleted on %s, unless you decide about it before.", self, day)
	}
	if k.Why == dbreplica.ReasonDiverged {
		b.WriteString(" The database in use does not have all of its changes.\n\n")
	} else {
		b.WriteString(" Nobody could compare it with the database in use, so it may hold changes that one does not have.\n\n")
	}
	mailLine(&b, "Site", site)
	mailLine(&b, "Node", self)
	mailLine(&b, "Service", cmp.Or(databaseService(n.dir, site, k.Folder, f.meta), "unknown"))
	mailLine(&b, "Copy", k.Folder+"/"+k.Name)
	mailLine(&b, "Size", copySize(n.dir, site, k.Folder, k.Name))
	mailLine(&b, "Why it is kept", keptWhy(k.Why))
	mailLine(&b, "Out of use since", mailTime(k.Since))
	if !stays {
		mailLine(&b, "Deleted on", mailTime(ends))
	}
	if n.follower {
		fmt.Fprintf(&b, "\nTo start the database from this copy, first make %s the writer. Run on the writer:\n  sitebin cluster switch %s\n"+
			"That does not move the day. Then run on %s:\n", self, self, self)
	} else {
		fmt.Fprintf(&b, "\nTo start the database from this copy, run on %s:\n", self)
	}
	fmt.Fprintf(&b, "  sitebin cluster replica use %s %s\n", site, k.Name)
	fmt.Fprintf(&b, "\nTo delete the copy now, run on %s:\n  sitebin cluster replica forget %s %s\n", self, site, k.Name)
	m.body = b.String()
	return m
}

func keptWhy(why dbreplica.Reason) string { return cmp.Or(why.Text(), "nobody knows why it was kept") }

// databaseService is the service that has its database in the folder, by the
// node's record or by what the site says ran last; "" when neither knows.
func databaseService(dataDir, site, folder string, m store.Meta) string {
	if r, ok, err := dbreplica.Load(dataDir, site, folder); ok && err == nil && r.Service != "" {
		return r.Service
	}
	if m.Container != nil {
		for _, s := range m.Container.Services {
			if d, ok := dbreplica.DataFolder(s.Image, s.Volumes); ok && d == folder {
				return s.Name
			}
		}
	}
	return ""
}

// ---- the status ----

// KeptCopy is a copy of a database on this node that is out of use, as `sitebin
// cluster status` shows it.
type KeptCopy struct {
	Site    string `json:"site"`
	Folder  string `json:"folder"`
	Service string `json:"service,omitempty"`
	Name    string `json:"name"`
	Bytes   int64  `json:"bytes"`
	// SizeUnknown: a report's copy that has not been measured yet.
	SizeUnknown bool             `json:"size_unknown,omitempty"`
	Why         dbreplica.Reason `json:"why,omitempty"`
	Since       time.Time        `json:"since,omitzero"`
	// Waits: it waits for a decision. DeletedOn is the day it goes, zero while
	// nobody knows since when it is out of use. WaitsUntil is how long it stays past
	// that for a mail that has not gone out. Stays is what keeps it.
	Waits      bool             `json:"waits,omitempty"`
	DeletedOn  time.Time        `json:"deleted_on,omitzero"`
	WaitsUntil time.Time        `json:"waits_until,omitzero"`
	Stays      dbreplica.Reason `json:"stays,omitempty"`
	// RecordOnly: only the database's record names it as replaced. Whether it is kept
	// is not decided yet, or it goes soon, and it has no day.
	RecordOnly bool `json:"record_only,omitempty"`
}

// listUnknownCopies lists what lies beside the copies under a name that no copy
// has, as "<site>: <folder>/<name>".
func listUnknownCopies(dataDir string) ([]string, error) {
	sites, err := dbreplica.List(dataDir)
	if sites == nil {
		return nil, err
	}
	var errs []error
	var out []string
	for _, site := range slices.Sorted(maps.Keys(sites)) {
		unknown, err := dbreplica.ListUnknown(dataDir, site)
		errs = append(errs, err)
		for _, name := range unknown {
			out = append(out, site+": "+oneLine(name))
		}
	}
	return out, errors.Join(errs...)
}

// listKeptCopies lists the copies of databases below dataDir that are out of use,
// from the disk only. With an error it has what could be read.
func listKeptCopies(dataDir string) ([]KeptCopy, error) {
	out, err := keptCopies(dataDir)
	errs := []error{err}
	for i := range out {
		c := &out[i]
		c.Bytes, err = dbreplica.CopySize(dataDir, c.Site, c.Folder, c.Name)
		errs = append(errs, err)
	}
	return out, errors.Join(errs...)
}

// keptCopies is listKeptCopies without the sizes, which take a walk through
// every file.
func keptCopies(dataDir string) ([]KeptCopy, error) {
	sites, err := dbreplica.List(dataDir)
	if sites == nil {
		return nil, err
	}
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var errs []error
	var out []KeptCopy
	for _, site := range slices.Sorted(maps.Keys(sites)) {
		copies, err := dbreplica.ListKept(dataDir, site)
		errs = append(errs, err)
		m, _, _ := siteMeta(root, site)
		for _, r := range sites[site].Records {
			if r.Old == "" {
				continue
			}
			there, err := replacedIsThere(dataDir, site, r)
			errs = append(errs, err)
			if !there {
				continue
			}
			out = append(out, KeptCopy{Site: site, Folder: r.Folder, Service: r.Service, Name: r.Old,
				Why: whyReplaced(r), Since: r.OldSince, Waits: true, RecordOnly: true})
		}
		for _, k := range copies {
			c := keptCopyOf(site, k)
			c.Service = databaseService(dataDir, site, k.Folder, m)
			out = append(out, c)
		}
	}
	return out, errors.Join(errs...)
}

// keptCopyOf is what the note k says of a copy of the site, without its service
// and its size.
func keptCopyOf(site string, k dbreplica.Kept) KeptCopy {
	c := KeptCopy{Site: site, Folder: k.Folder, Name: k.Name, Why: k.Why, Since: k.Since, Waits: k.Waits, DeletedOn: k.Planned(), Stays: k.Stay}
	if k.Waits && k.Warned.IsZero() {
		c.WaitsUntil = k.Ends()
	} else {
		c.DeletedOn = k.Ends()
	}
	return c
}

// line is the copy in one line.
func (c KeptCopy) line(now time.Time) string {
	size := store.HumanBytes(c.Bytes)
	if c.SizeUnknown {
		size = "size not known yet"
	}
	return fmt.Sprintf("%s: %s/%s, service %s, %s, %s: %s", c.Site, oneLine(c.Folder), c.Name, oneLine(cmp.Or(c.Service, "unknown")),
		size, oneLine(keptWhy(c.Why)), c.fate(now))
}

// fate says on which day the copy is deleted, or what keeps it.
func (c KeptCopy) fate(now time.Time) string {
	on := func(t time.Time) string { return t.UTC().Format(keptDayLayout) }
	switch {
	case c.RecordOnly:
		return "its node still finds out whether the writer's database has everything in it: then it goes after an hour, else it is kept"
	case c.DeletedOn.IsZero():
		return "stays: nobody knows since when it is out of use"
	case c.Stays != "":
		return "stays: " + oneLine(c.Stays.Text())
	case now.Before(c.DeletedOn):
		return "is deleted on " + on(c.DeletedOn)
	case now.Before(c.WaitsUntil):
		return "was to be deleted on " + on(c.DeletedOn) + ", waits for its mail until " + on(c.WaitsUntil)
	}
	last := c.DeletedOn
	if !c.WaitsUntil.IsZero() {
		last = c.WaitsUntil
	}
	return "was to be deleted on " + on(last) + "; the log of this node says why it is still there"
}
