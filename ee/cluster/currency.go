//go:build ee

package cluster

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/internal/store"
)

// How far behind a follower may be. Every age is by the
// follower's own clock: a record's age is the time since this node received
// it, never the writer's time stamp.
const (
	// ServingLag: a serving unit pending this long takes the node out of
	// serving-current.
	ServingLag = 5 * time.Second
	// StatsLag: statistics this far behind still allow a promotion.
	StatsLag = 5 * time.Minute
	// ContainerDataLag: a container site's files this far behind still allow
	// a promotion.
	ContainerDataLag = 15 * time.Minute
	// DefaultStaleAfter: with no answer from the writer for this long, a
	// follower leaves the rotation (Options.StaleAfter).
	DefaultStaleAfter = time.Hour
	// PromotableContact: with no answer from the writer for longer, what
	// it holds now is unknown, so a follower is not promotable. More
	// than twice the longest long poll (25 s).
	PromotableContact = 60 * time.Second
	// maxUnitsNamed bounds the units a Currency names one by one, of each kind:
	// those that keep failing, the sites not here yet, and those whose
	// container data is late. The rest are counted.
	maxUnitsNamed = 5
)

// Currency is what a node can be trusted with now.
type Currency struct {
	Role string `json:"role"`
	// ServingCurrent: it serves what the writer serves, within ServingLag.
	ServingCurrent bool `json:"serving_current"`
	// Promotable: it could become the writer without losing anything.
	Promotable bool `json:"promotable"`
	// InRotation: it should be answering visitors now.
	InRotation bool     `json:"in_rotation"`
	Reasons    []string `json:"reasons,omitempty"`
	// Head and Applied: Applied is the follower's resume point, and a
	// reconciliation may hold a pending unit at a seq past it. Currency is
	// judged on Reconciled, ReconcileClean, the contact and the pending
	// units' receipt times; the two count only when nothing is pending and
	// Applied is short of Head, which is records not received yet.
	// AppliedEpoch is the epoch of the follower's position (Applied's): with
	// it, a report names the position whole. 0 on the writer, as Head and
	// Applied are.
	Head         uint64        `json:"head"`
	Applied      uint64        `json:"applied"`
	AppliedEpoch uint64        `json:"applied_epoch"`
	Behind       int           `json:"behind"` // the pending units
	Lag          time.Duration `json:"lag"`    // the age of the oldest pending record, by receipt
	LastContact  time.Time     `json:"last_contact,omitzero"`
	// Warnings never cost anything (a missing container image).
	Warnings []string `json:"warnings,omitempty"`
	// ConfigDiffers names the configuration groups in which a follower
	// differs from its writer; never a digest.
	ConfigDiffers []string `json:"config_differs,omitempty"`

	// Databases are a follower's database replicas, the worst first, at most
	// dbreplica.MaxStatuses; DatabaseCounts counts every one by its state.
	// DatabasesUnknown: the node has not looked at them all yet.
	Databases        []dbreplica.Status      `json:"databases,omitempty"`
	DatabaseCounts   map[dbreplica.State]int `json:"database_counts,omitempty"`
	DatabasesUnknown bool                    `json:"databases_unknown,omitempty"`
	// Held are the databases for which the writer holds a site back, at most
	// maxReportedHeld. KeptCopies are the database copies out of use on the
	// node, those that wait for a decision first, at most maxReportedKept of
	// KeptCount.
	Held       []HeldSite `json:"held,omitempty"`
	KeptCopies []KeptCopy `json:"kept_copies,omitempty"`
	KeptCount  int        `json:"kept_count,omitempty"`
	// KeptUnknown: the node cannot list them all, so KeptCount may be short.
	KeptUnknown bool `json:"kept_unknown,omitempty"`
}

// clone copies c and its lists.
func (c Currency) clone() Currency {
	c.Reasons = slices.Clone(c.Reasons)
	c.Warnings = slices.Clone(c.Warnings)
	c.ConfigDiffers = slices.Clone(c.ConfigDiffers)
	c.cloneDatabases()
	return c
}

// Currency decides afresh, for the console, the CLI and this node's
// reports. Its InRotation is true exactly when /serve answers 200: a node
// whose edge does not run yet, one that was asked to stop, a writer that
// hands over and a target that drains for a switchover say they are out,
// though their gate still serves, so that a check for a node left in
// rotation never counts them.
func (n *Node) Currency() Currency {
	n.readReplicaNeed()
	c := n.decide(n.o.Now(), n.cur.Load())
	if c.InRotation && !n.servesVisitors(true) {
		c.InRotation = false
		why := switchoverOut
		switch {
		case !n.edgeReady.Load():
			why = edgeNotReady
		case n.stopping.Load():
			why = nodeStopping
		}
		if !slices.Contains(c.Reasons, why) {
			c.Reasons = append(c.Reasons, why)
		}
	}
	n.ownLists(&c)
	return c
}

// InRotation reports whether this node should answer visitors. It runs on
// every request a site serves: memory only (the state in cur and the
// follower's progress, never a file), from a decision at most decideEvery
// old.
//
// The writer of a switchover goes on answering by its own serving switch
// until it ends, also once the state it holds names the target: the decision
// would then judge it as a follower, which it never ran as, and the core would
// refuse every request before the writer gate could hold it or pass it on.
func (n *Node) InRotation() bool {
	if st := n.cur.Load(); st != nil && n.sw.handing.Load() && st.Writer != n.id.NodeID && n.handingTo(st.Writer) {
		return n.ownServing()
	}
	return n.hot().InRotation
}

// ServingCurrent reports whether this node serves what the writer serves,
// as InRotation decides it.
func (n *Node) ServingCurrent() bool { return n.hot().ServingCurrent }

// Promotable reports whether this node could become the writer, as
// InRotation decides it.
func (n *Node) Promotable() bool { return n.hot().Promotable }

// decideEvery bounds the age of the hot paths' decision. Deciding asks the
// follower's progress, which takes the follower's lock and lists every
// pending unit: thousands during a first sync.
const decideEvery = 250 * time.Millisecond

// decision is a Currency decided at a time, against a state.
type decision struct {
	c   Currency
	at  time.Time
	cur *State
}

// fresh: decided less than decideEvery ago on the clock, against the state
// cur holds now. A clock that went back makes it stale.
func (n *Node) fresh(d *decision, now time.Time) bool {
	return d.cur == n.cur.Load() && !now.Before(d.at) && now.Sub(d.at) < decideEvery
}

// hot is the decision the hot paths answer from. A stale one is decided
// afresh by one caller, and the callers that come meanwhile answer from the
// previous one. The very first is decided while every caller waits: there
// is no default answer.
func (n *Node) hot() Currency {
	now := n.o.Now()
	d := n.decided.Load()
	if d != nil && n.fresh(d, now) {
		return d.c
	}
	if d == nil {
		n.decideMu.Lock()
	} else if !n.decideMu.TryLock() {
		return d.c
	}
	defer n.decideMu.Unlock()
	if latest := n.decided.Load(); latest != d {
		return latest.c // decided while this caller waited
	}
	cur := n.cur.Load()
	c := n.decide(now, cur)
	n.decided.Store(&decision{c: c, at: now, cur: cur})
	return c
}

// A follower's reasons that say its copy may lack something the writer has
// (lackReason): a unit that keeps failing, by name with its cause, or counted;
// a site whose first copy is not in yet, by name, or counted; and a comparison
// with the writer that never ended or found more than it could settle.
const (
	cannotBeApplied   = " cannot be applied"
	notHereYet        = " not here yet"
	neverReconciled   = "not reconciled since the start"
	reconcileNotClean = "the last reconciliation is not clean"
)

// lackReason reports whether reason, from a follower's report, is one of
// those.
func lackReason(reason string) bool {
	return reason == neverReconciled || reason == reconcileNotClean || strings.HasSuffix(reason, notHereYet) ||
		strings.Contains(reason, cannotBeApplied+": ") || strings.HasSuffix(reason, " more units"+cannotBeApplied)
}

// A follower's reasons for changes it has still to apply: each count is
// of units pending, the late one serving's. They clear once the writes
// that keep making them calm down (pendingReason), as a site that is not here
// yet does.
const (
	changesNotApplied     = "changes not applied"
	changesNotAppliedLate = changesNotApplied + " for more than 5 s"
	recordsNotReceived    = "records not received yet"
)

// servingOff is the reason a node's serving switch is off, which costs its
// rotation and never its promotability. edgeNotReady, switchoverOut and
// nodeStopping are the reasons a node in rotation by its state is still out
// (Currency); a follower that stops is not promotable either.
const (
	servingOff    = "serving switch is off"
	edgeNotReady  = "its Caddy does not listen yet"
	switchoverOut = "out of rotation for a switchover"
	nodeStopping  = "it was asked to stop"
)

// pendingReason reports whether reason, from a follower's report, is one
// of changes it has still to apply.
func pendingReason(reason string) bool {
	if reason == recordsNotReceived || strings.HasSuffix(reason, notHereYet) {
		return true
	}
	count, rest, ok := strings.Cut(reason, " ")
	if !ok || count == "" || strings.Trim(count, "0123456789") != "" {
		return false
	}
	return rest == changesNotApplied || rest == changesNotAppliedLate
}

// setCur makes st the state the hot paths read, unless cur already holds a
// newer one: a refresh that read the file just before a change was stored
// must not take the change back.
//
// A follower that st names the writer for the first time learns here that
// it is (learnedWriter): a promotion, read from the file the promote
// command wrote, or the commit of a handover to it. What /serve answered
// until then is the decision the hot paths answered from last, made
// against the state before; one made against st would ask the writer's
// rules. A follower the state named the writer that stores a newer state
// naming another, before it ended (another node's promotion, a resume),
// took over no longer (lostWriter): its drain lifts unless something else
// holds it. The streams to databases that st does not let go on end, too
// (dbstream.go). It runs under the node lock when this node's own write stored
// st, so it reads no file and takes no lock of the state's.
func (n *Node) setCur(st State) {
	for {
		old := n.cur.Load()
		if old != nil && (st.Epoch < old.Epoch || st.Epoch == old.Epoch && st.Revision < old.Revision) {
			return
		}
		learns := n.follower && st.Writer == n.id.NodeID && (old == nil || old.Writer != n.id.NodeID)
		loses := n.follower && st.Writer != n.id.NodeID && old != nil && old.Writer == n.id.NodeID
		var served bool
		if learns {
			d := n.decided.Load()
			served = d != nil && n.servesVisitors(d.c.InRotation)
		}
		if n.cur.CompareAndSwap(old, &st) {
			switch {
			case learns:
				n.learnedWriter(served)
			case loses:
				n.lostWriter()
			}
			n.sweepDatabaseStreams()
			return
		}
	}
}

// refreshCur sets cur from the file. An unreadable file keeps what cur holds.
func (n *Node) refreshCur() {
	if st, err := n.store.Current(); err == nil {
		n.setCur(st)
	}
}

// decide applies the rules to the state st and the follower's progress at now.
func (n *Node) decide(now time.Time, st *State) Currency {
	var self NodeEntry
	if st != nil {
		self, _ = st.Node(n.id.NodeID)
	}
	warnings := n.imageWarnings()
	if st != nil && st.Writer == n.id.NodeID {
		c := Currency{Role: RoleWriter.String(), ServingCurrent: true, InRotation: self.Serving,
			Reasons: []string{"this node is the writer"}, Warnings: warnings}
		if !self.Serving {
			c.Reasons = append(c.Reasons, servingOff)
		}
		return c
	}
	var p repl.Progress
	if n.progress != nil {
		p = n.progress()
	}
	c := Currency{Role: RoleFollower.String(), Head: p.Head.Seq, Applied: p.Applied.Seq, AppliedEpoch: p.Applied.Epoch,
		Behind: len(p.Pending), LastContact: p.Contact, Warnings: warnings}
	var oldest time.Time
	for _, u := range p.Pending {
		if oldest.IsZero() || u.Received.Before(oldest) {
			oldest = u.Received
		}
	}
	if !oldest.IsZero() {
		c.Lag = max(now.Sub(oldest), 0)
	}

	// Serving-current.
	var serving []string
	if !p.Reconciled {
		serving = append(serving, neverReconciled)
	}
	if p.Contact.IsZero() {
		serving = append(serving, "no answer from the writer yet")
	}
	late := 0
	for _, u := range p.Pending {
		// A container's files are its app's data, never served from the
		// tree: its meta phase is what serving waits for. A unit that keeps
		// failing costs its site (not served here) and promotability, never
		// the rotation - except the secret, which no site stands for:
		// a node that cannot get the new one would accept view cookies the
		// writer no longer signs, so it stays late.
		lags := u.Failing == "" || u.Unit == store.UnitSecret
		if u.Serving && !u.ContainerFiles && lags && now.Sub(u.Received) >= ServingLag {
			late++
		}
	}
	if late > 0 {
		serving = append(serving, fmt.Sprintf("%d %s", late, changesNotAppliedLate))
	}
	if store.ServingFormat < p.WriterFormat {
		serving = append(serving, fmt.Sprintf("serving format %d is older than the writer's %d; update this node", store.ServingFormat, p.WriterFormat))
	}
	c.ServingCurrent = len(serving) == 0
	// The writer started again, and this node compares everything with it: it
	// holds what it served while the writer was away, and goes on serving it
	// under the same limit. The writer it hears again may not serve yet, so
	// leaving the rotation here could leave the visitors no node at all. What
	// the comparison finds is pending from then on, and late after ServingLag.
	comparing := !p.Reconciled && len(serving) == 1 && !p.KnownTo.IsZero() && now.Sub(p.KnownTo) <= n.o.StaleAfter

	// How long the writer has not answered. Contact moves only on an
	// accepted journal answer; before the first, "no answer from the
	// writer yet" already says it.
	var silent time.Duration
	if !p.Contact.IsZero() {
		silent = now.Sub(p.Contact)
	}
	noContact := "no contact with the writer for " + silent.Round(time.Second).String()

	// Promotable.
	var promote []string
	if n.stopping.Load() {
		promote = append(promote, nodeStopping)
	}
	if silent > PromotableContact {
		promote = append(promote, noContact+"; promotable cannot be known")
	}
	statsLate, other := false, 0
	var failing, missing, containerLate []string
	for _, u := range p.Pending {
		if u.Missing && u.Failing == "" {
			missing = append(missing, u.Unit+" is"+notHereYet)
		}
		switch {
		case u.Failing != "":
			failing = append(failing, u.Unit+cannotBeApplied+": "+u.Failing)
		case u.Stats:
			statsLate = statsLate || now.Sub(u.Received) >= StatsLag
		case u.ContainerFiles:
			if now.Sub(u.Received) >= ContainerDataLag {
				containerLate = append(containerLate, u.Unit)
			}
		default:
			other++
		}
	}
	if statsLate {
		promote = append(promote, "statistics more than 5 minutes behind")
	}
	if len(containerLate) > 0 {
		promote = append(promote, "container data more than 15 minutes behind: "+strings.Join(named(containerLate, ""), ", "))
	}
	if other > 0 {
		promote = append(promote, fmt.Sprintf("%d %s", other, changesNotApplied))
	}
	promote = append(promote, named(missing, notHereYet)...)
	promote = append(promote, named(failing, " units"+cannotBeApplied)...)
	// With nothing pending, a position short of the head is records this
	// node has not received yet: a further page of the journal, or a head
	// read after the records it answered.
	if len(p.Pending) == 0 && p.Applied.Seq < p.Head.Seq {
		promote = append(promote, recordsNotReceived)
	}
	// A unit either side could not read keeps it unclean.
	if !p.ReconcileClean {
		promote = append(promote, reconcileNotClean)
	}
	var writerVersion string
	if st != nil {
		if w, ok := st.Node(st.Writer); ok {
			writerVersion = w.Version
		}
	}
	switch cmp, ok := compareVersions(n.o.Version, writerVersion); {
	case !ok:
		promote = append(promote, "version unknown")
	case cmp < 0:
		promote = append(promote, fmt.Sprintf("version %s is older than the writer's %s", n.o.Version, writerVersion))
	}
	// The configuration rule: a writer that runs another configuration,
	// or one this node does not know, cannot be taken over from as it is.
	if wfp, ok := n.writerFingerprint(st); !ok {
		promote = append(promote, "the writer's configuration is not known yet")
	} else if d := n.fp.Differs(wfp); d != nil {
		c.ConfigDiffers = d
		promote = append(promote, "configuration differs from the writer's: "+strings.Join(d, ", "))
	}
	// The databases count for a promotion only, never for what visitors get.
	promote = append(promote, n.databaseCurrency(&c, now)...)
	c.Promotable = c.ServingCurrent && len(promote) == 0

	// In rotation: a follower out of contact keeps serving its copy for
	// StaleAfter, and so does one that compares with a writer that is back.
	var rotation []string
	if !self.Serving {
		rotation = append(rotation, servingOff)
	}
	if silent > n.o.StaleAfter {
		rotation = append(rotation, noContact)
	}
	c.InRotation = (c.ServingCurrent || comparing) && len(rotation) == 0

	c.Reasons = append(append(serving, promote...), rotation...)
	return c
}

// named is names in order, at most maxUnitsNamed of them, and how many more
// there are, followed by what.
func named(names []string, what string) []string {
	sort.Strings(names)
	if n := len(names) - maxUnitsNamed; n > 0 {
		names = append(names[:maxUnitsNamed], strconv.Itoa(n)+" more"+what)
	}
	return names
}

// compareVersions compares two release versions x.y.z, each with an optional
// leading v. ok is false when either is anything else ("dev", "1.2",
// "1.2.3-rc1").
func compareVersions(a, b string) (cmp int, ok bool) {
	va, ok := parseVersion(a)
	if !ok {
		return 0, false
	}
	vb, ok := parseVersion(b)
	if !ok {
		return 0, false
	}
	for i := range va {
		switch {
		case va[i] < vb[i]:
			return -1, true
		case va[i] > vb[i]:
			return 1, true
		}
	}
	return 0, true
}

func parseVersion(s string) (v [3]uint64, ok bool) {
	parts := strings.Split(strings.TrimPrefix(s, "v"), ".")
	if len(parts) != len(v) {
		return v, false
	}
	for i, p := range parts {
		if p == "" || strings.Trim(p, "0123456789") != "" {
			return v, false
		}
		n, err := strconv.ParseUint(p, 10, 64)
		if err != nil {
			return v, false
		}
		v[i] = n
	}
	return v, true
}
