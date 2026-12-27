//go:build ee

package cluster

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

// The operator's mail. The provider's Init hands the node the host's mailer
// (SetMailer), which sends plain text with every URL defanged to the
// instance's alert recipient, on a budget of its own: one mail per key an
// hour, ten an hour in all, the rest in an hourly digest.
//
//   - The writer mails a member that is behind: its last report's lag is
//     mailBehind or more, or its reports have said for mailBehind that it
//     is not serving-current (key <node id>:behind).
//   - The writer mails a member that has not polled it for mailNoContact:
//     from its last poll, or, for one that has not polled since this
//     process started, from when it joined or this process started,
//     whichever is later; a writer that started again knows nothing of the
//     polls before (key <node id>:contact).
//   - Each follower mails its own lost contact with the writer, after
//     mailWriterContact without an answer: from its last contact, or from
//     its start when it has had none (key <node id>:writer-contact).
//   - The node that set changes aside mails each set-aside once, when it is
//     handed the mailer; MailedAt in the record says it was (key
//     <node id>:setaside:<folder>).
//   - The writer mails a switchover whose outcome is unknown, once per
//     switchover in this process (key handover:<switchover id>).
//   - The node that has a copy of a database that is out of use and waits for a
//     decision mails when it begins to wait, and seven days before it is deleted,
//     or instead of that, and every 30 days, that it stays because no node serves
//     the database (keptcopies.go). The note beside the copy says what was mailed
//     (keys <node id>:kept:<copy>:begin and :end).
//   - The writer mails a member's database replicas that are broken, without
//     a connection or behind for 10 minutes, and again when all are well; a
//     replica given up at its memory limit; and the sites it holds back for
//     10 minutes (dbmail.go).
//
// A condition is mailed once per episode: the next mail of its kind waits
// until it ended and began again. Episodes live in memory, so a node that
// starts again may mail a condition that still holds once more. Nothing is
// mailed before SetMailer, and no episode begins before it. A writer start
// that waits in its start check mails nothing: Boot has not returned, so
// the provider's Init has not handed it the mailer and its loop does not
// run; what it set aside before is mailed at the Init that follows.

const (
	// mailBehind: a member this far behind, or not serving-current this
	// long, is mailed by the writer.
	mailBehind = 5 * time.Minute
	// mailNoContact: a member that has not polled the writer this long is
	// mailed by the writer.
	mailNoContact = 5 * time.Minute
	// mailWriterContact: a follower with no answer from the writer this
	// long mails it itself.
	mailWriterContact = 5 * time.Minute
	// mailEvery is the period of the mail loop.
	mailEvery = time.Minute
	// mailTimeLayout is every time a mail names, in UTC.
	mailTimeLayout = "2006-01-02 15:04:05 UTC"
)

// mailState is a node's operator mail: the mailer (nil until SetMailer),
// when this process opened the node, the keys whose episode was mailed and
// still holds, when each member's reports began to say it is not
// serving-current, and the switchovers mailed.
type mailState struct {
	mu         sync.Mutex
	send       func(key, subject, body string) bool
	start      time.Time
	open       map[string]bool
	notCurrent map[string]time.Time
	handovers  map[string]bool
	// databases holds, per member, the replicas that are in trouble or not
	// well since they were: since when the trouble is, zero while there is none.
	databases map[string]map[string]time.Time
}

// opMail is one mail to the operator.
type opMail struct{ key, subject, body string }

// SetMailer hands the node the operator's mailer (ext.OperatorMailHost):
// fn sends one mail, or holds it for the digest, and answers whether it
// did; false when the host has no mailer or no recipient. The node then
// mails each of its own set-asides not mailed yet, and marks it mailed only
// when fn answered true. Nil mails nothing.
func (n *Node) SetMailer(fn func(key, subject, body string) bool) {
	n.mail.mu.Lock()
	n.mail.send = fn
	n.mail.mu.Unlock()
	if fn != nil {
		n.mailSetAside(fn)
	}
}

// mailLoop runs a mail round every mailEvery until ctx ends: on every
// node, whatever its role.
func (n *Node) mailLoop(ctx context.Context) {
	every := mailEvery
	if n.o.testMailEvery > 0 {
		every = n.o.testMailEvery
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			n.mailRound()
		}
	}
}

// mailRound mails each condition that holds now and was not mailed in its
// episode, and ends the episodes of those that no longer hold. Without a
// mailer no episode begins.
//
// A follower mails only while its state names another node the writer. One
// that its state names the writer (promoted, until its process ends and it
// starts as the writer) mails nothing: it has no writer to lose, and the
// members do not poll it yet. A writer that its state no longer names
// (demoted, until its process ends) mails nothing either.
func (n *Node) mailRound() {
	now := n.o.Now()
	st := n.cur.Load()
	n.mail.mu.Lock()
	var held []opMail
	switch {
	case st == nil:
	case n.follower && st.Writer != n.id.NodeID:
		held = n.followerMails(now, st)
	case !n.follower && st.Writer == n.id.NodeID:
		held = n.writerMails(now, st)
	}
	send := n.mail.send
	holds := make(map[string]bool, len(held))
	var out []opMail
	for _, m := range held {
		holds[m.key] = true
		if send == nil || n.mail.open[m.key] {
			continue
		}
		if n.mail.open == nil {
			n.mail.open = map[string]bool{}
		}
		n.mail.open[m.key] = true
		out = append(out, m)
	}
	for k := range n.mail.open {
		if !holds[k] {
			delete(n.mail.open, k)
		}
	}
	n.mail.mu.Unlock()
	for _, m := range out {
		send(m.key, m.subject, m.body)
	}
}

// writerMails are the writer's conditions that hold at now: the members
// behind, and those that have not polled it. Under mail.mu.
func (n *Node) writerMails(now time.Time, st *State) []opMail {
	reports := map[string]PeerStatus{}
	for _, p := range n.Reports() {
		reports[p.NodeID] = p
	}
	if n.mail.notCurrent == nil {
		n.mail.notCurrent = map[string]time.Time{}
	}
	listed := map[string]bool{}
	var out []opMail
	for _, e := range st.Nodes {
		if e.ID == n.id.NodeID {
			continue
		}
		listed[e.ID] = true
		p, heard := reports[e.ID]
		if c := p.Currency; heard && c != nil {
			if c.ServingCurrent {
				delete(n.mail.notCurrent, e.ID)
			} else if _, ok := n.mail.notCurrent[e.ID]; !ok {
				at := p.ReportedAt
				if at.IsZero() {
					at = now
				}
				n.mail.notCurrent[e.ID] = at
			}
			since, notCurrent := n.mail.notCurrent[e.ID]
			if c.Lag >= mailBehind || notCurrent && now.Sub(since) >= mailBehind {
				out = append(out, n.behindMail(e, p))
			}
		} else {
			delete(n.mail.notCurrent, e.ID)
		}
		from, polled := p.LastPolledUs, heard && !p.LastPolledUs.IsZero()
		if !polled {
			from = n.mail.start
			if e.JoinedAt.After(from) {
				from = e.JoinedAt
			}
		}
		if now.Sub(from) >= mailNoContact {
			out = append(out, n.contactMail(e, p, polled))
		}
	}
	for id := range n.mail.notCurrent {
		if !listed[id] {
			delete(n.mail.notCurrent, id)
		}
	}
	return append(out, n.databaseMails(now, st, reports)...)
}

// followerMails is a follower's condition that holds at now: no answer
// from the writer for mailWriterContact.
func (n *Node) followerMails(now time.Time, st *State) []opMail {
	c := n.decide(now, st)
	from := c.LastContact
	if from.IsZero() {
		from = n.mail.start
	}
	if now.Sub(from) < mailWriterContact {
		return nil
	}
	writer := st.Writer
	if e, ok := st.Node(st.Writer); ok {
		writer = e.Name
	}
	return []opMail{n.writerContactMail(writer, c)}
}

// behindMail is the writer's mail of member e, behind by its report p.
func (n *Node) behindMail(e NodeEntry, p PeerStatus) opMail {
	c := p.Currency
	var b strings.Builder
	fmt.Fprintf(&b, "%s is more than %s behind the writer %s, by its last report.\n\n", e.Name, mailSpan(mailBehind), n.id.Name)
	mailLine(&b, "Applied", mailPosition(c.AppliedEpoch, c.Applied))
	mailLine(&b, "Lag", shortDuration(c.Lag.Round(time.Second)))
	mailLine(&b, "Serving-current", yesNo(c.ServingCurrent))
	mailLine(&b, "In rotation", yesNo(c.InRotation))
	mailLine(&b, "Reported", mailTime(p.ReportedAt))
	if len(c.Reasons) > 0 {
		b.WriteString("Reasons:\n")
		for _, r := range c.Reasons {
			b.WriteString("  - " + r + "\n")
		}
	}
	fmt.Fprintf(&b, "\nRun sitebin cluster status on the writer %s to see every node, and look in the log of %s for what keeps it behind.\n", n.id.Name, e.Name)
	return opMail{key: e.ID + ":behind", subject: e.Name + " is more than " + mailSpan(mailBehind) + " behind the writer", body: b.String()}
}

// contactMail is the writer's mail of member e, which has not polled it:
// since its last poll when polled, else since it joined or this process
// started.
func (n *Node) contactMail(e NodeEntry, p PeerStatus, polled bool) opMail {
	var b strings.Builder
	fmt.Fprintf(&b, "The writer %s has had no poll from %s for %s or more. Every member polls the writer every few seconds; one that does not is stopped, cannot reach the writer, or is refused by it.\n\n",
		n.id.Name, e.Name, mailSpan(mailNoContact))
	switch {
	case polled:
		mailLine(&b, "Last poll", mailTime(p.LastPolledUs))
	case e.JoinedAt.After(n.mail.start):
		mailLine(&b, "Last poll", "none since it joined at "+mailTime(e.JoinedAt))
	default:
		mailLine(&b, "Last poll", "none since "+n.id.Name+" started at "+mailTime(n.mail.start))
	}
	if !e.JoinedAt.IsZero() {
		mailLine(&b, "Joined", mailTime(e.JoinedAt))
	}
	fmt.Fprintf(&b, "\nCheck that sitebin runs on %s and reaches the cluster address of %s, and run sitebin cluster status on %s.\n", e.Name, n.id.Name, n.id.Name)
	return opMail{key: e.ID + ":contact", subject: e.Name + " has not polled the writer for " + mailSpan(mailNoContact), body: b.String()}
}

// writerContactMail is a follower's mail of its own lost contact with the
// writer, by its Currency c.
func (n *Node) writerContactMail(writer string, c Currency) opMail {
	self := n.id.Name
	var b strings.Builder
	fmt.Fprintf(&b, "%s has had no answer from the writer %s for %s or more.\n\n", self, writer, mailSpan(mailWriterContact))
	if c.LastContact.IsZero() {
		mailLine(&b, "Last contact", "none since "+self+" started at "+mailTime(n.mail.start))
	} else {
		mailLine(&b, "Last contact", mailTime(c.LastContact))
	}
	mailLine(&b, "Applied", mailPosition(c.AppliedEpoch, c.Applied))
	fmt.Fprintf(&b, "\nWithout contact, it leaves rotation after %s (SITEBIN_CLUSTER_STALE_AFTER).\n\n", shortDuration(n.o.StaleAfter))
	fmt.Fprintf(&b, "If %s is down only for a while, start it again: the followers catch up by themselves. "+
		"If it is gone for good, make the follower with the highest position the writer: run sitebin cluster status on each follower to see its position, "+
		"then sitebin cluster promote --accept-loss on that one. What %s wrote after that position is lost.\n", writer, writer)
	return opMail{key: n.id.NodeID + ":writer-contact", subject: self + " cannot reach the writer " + writer + " for " + mailSpan(mailWriterContact), body: b.String()}
}

// mailSetAside mails each set-aside of this node whose record says it was
// not mailed yet, and marks it mailed once send answered true. A set-aside
// of another node, and one whose record cannot be read, is left as it is.
// The listing holds asideMu, as the prune does.
func (n *Node) mailSetAside(send func(key, subject, body string) bool) {
	asideMu.Lock()
	list, names, err := listSetAside(n.dir, n.o.Logger)
	asideMu.Unlock()
	if err != nil {
		n.o.Logger.Warn("cluster: the set-asides cannot be listed, so none is mailed; the next start tries again", "error", err)
		return
	}
	for i, sa := range list {
		if sa.Node != n.id.NodeID || sa.MailedAt != nil {
			continue
		}
		name := names[i]
		if !send(n.id.NodeID+":setaside:"+name, n.id.Name+" set aside changes after it returned", n.asideMailBody(name, sa)) {
			continue
		}
		if err := markAsideMailed(n.dir, name, n.o.Now(), n.o.Logger); err != nil {
			n.o.Logger.Warn("cluster: a set-aside was mailed, but its record cannot say so; the next start mails it again",
				"folder", DivergedDir+"/"+name, "error", err)
		}
	}
}

// asideMailBody is the mail of the set-aside name, whose record is sa.
func (n *Node) asideMailBody(name string, sa SetAside) string {
	self := n.id.Name
	var b strings.Builder
	fmt.Fprintf(&b, "%s was the writer of epoch %d, and the cluster went on without what it wrote after %s. "+
		"When it returned, it copied that part out of the way before it started as a follower; the cluster serves the writer's copy.\n\n",
		self, sa.Epoch, mailPosition(sa.Epoch, sa.AfterSeq))
	mailLine(&b, "Epoch", fmt.Sprint(sa.Epoch))
	mailLine(&b, "Cut", mailPosition(sa.Epoch, sa.AfterSeq)+" (the cluster kept what came before)")
	mailLine(&b, "Units", fmt.Sprint(len(sa.Units)))
	mailLine(&b, "Why", strings.Join(sa.Why, ", "))
	mailLine(&b, "Folder", DivergedDir+"/"+name+" in "+self+"'s data folder")
	mailLine(&b, "Set aside", mailTime(sa.At))
	if n := len(sa.LeftOut); n > 0 {
		count := fmt.Sprint(n)
		if n == maxLeftOut {
			count = "at least " + count
		}
		mailLine(&b, "Not copied", count+" entries of sites' files that cannot be read; "+asideFile+" in that folder names them")
	}
	b.WriteString("\nCompare what the folder holds with the live sites, and copy back by hand what should be kept. The folder is kept for 30 days, then deleted.\n")
	return b.String()
}

// mailUnknown mails a switchover whose outcome is unknown, once per
// switchover in this process, on the node that ran it.
func (n *Node) mailUnknown(r *switchRun) {
	n.mail.mu.Lock()
	send := n.mail.send
	if send == nil || n.mail.handovers[r.id] {
		n.mail.mu.Unlock()
		return
	}
	if n.mail.handovers == nil {
		n.mail.handovers = map[string]bool{}
	}
	n.mail.handovers[r.id] = true
	n.mail.mu.Unlock()
	self, target := n.id.Name, r.target.Name
	var b strings.Builder
	fmt.Fprintf(&b, "The switchover from %s to %s did not finish: %s did not answer whether it took over, so which node is the writer is unknown. "+
		"%s refuses writes until %s answers, or until you run sitebin cluster resume on %s once you are sure %s did not take over.\n\n",
		self, target, target, self, target, self, target)
	mailLine(&b, "Switchover", r.id)
	mailLine(&b, "Handed over at", mailPosition(r.e, r.seq))
	fmt.Fprintf(&b, "\nRun sitebin cluster status on %s and on %s to see where each stands.\n", self, target)
	send("handover:"+r.id, "a switchover to "+target+" did not finish", b.String())
}

// mailLine writes one "Label:  value" line of a mail, the values aligned.
func mailLine(b *strings.Builder, label, value string) {
	fmt.Fprintf(b, "%-17s%s\n", label+":", value)
}

// mailSpan is a threshold as the mails write it: whole hours, or whole
// minutes under an hour, in words ("5 minutes"); anything else as the
// settings write a duration ("1h30m").
func mailSpan(d time.Duration) string {
	switch {
	case d <= 0:
	case d%time.Hour == 0:
		return plural(int64(d/time.Hour), "hour")
	case d < time.Hour && d%time.Minute == 0:
		return plural(int64(d/time.Minute), "minute")
	}
	return shortDuration(d)
}

// plural is n units, in words.
func plural(n int64, unit string) string {
	if n == 1 {
		return "1 " + unit
	}
	return fmt.Sprintf("%d %ss", n, unit)
}

// mailPosition is a journal position as the mails write it, epoch.seq.
func mailPosition(epoch, seq uint64) string {
	if epoch == 0 && seq == 0 {
		return "none yet"
	}
	return fmt.Sprintf("%d.%d", epoch, seq)
}

// mailTime is t as the mails write it, in UTC.
func mailTime(t time.Time) string {
	if t.IsZero() {
		return "unknown"
	}
	return t.UTC().Format(mailTimeLayout)
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}
