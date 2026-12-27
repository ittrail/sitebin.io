//go:build ee

package cluster

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
)

// The writer's mails about databases. What a member reports is another
// node's word: a mail names at most mailDatabases of it, only names that
// look like names, and only the texts this version has for a reason.

const (
	// mailDatabaseAfter: a replica in trouble, or a site held back, this
	// long is mailed.
	mailDatabaseAfter = 10 * time.Minute
	mailDatabases     = 10
)

// databaseMails are the conditions about databases that hold at now. Under
// mail.mu. A member without a fresh report that says how its replicas are
// decides nothing: its episodes stay as they are.
func (n *Node) databaseMails(now time.Time, st *State, reports map[string]PeerStatus) []opMail {
	if n.mail.databases == nil {
		n.mail.databases = map[string]map[string]time.Time{}
	}
	var out []opMail
	// keep holds the episode of a mail that was sent; its body is not sent again.
	keep := func(key string) {
		if n.mail.open[key] {
			out = append(out, opMail{key: key})
		}
	}
	listed := map[string]bool{}
	for _, e := range st.Nodes {
		if e.ID == n.id.NodeID {
			continue
		}
		listed[e.ID] = true
		key, memory := e.ID+":databases", e.ID+":memory:"
		p, heard := reports[e.ID]
		c := p.Currency
		if !heard || c == nil || c.DatabasesUnknown || now.Sub(p.ReportedAt) > ReportFresh {
			keep(key)
			for k := range n.mail.open {
				if strings.HasPrefix(k, memory) {
					keep(k)
				}
			}
			continue
		}
		before := n.mail.databases[e.ID]
		after := map[string]time.Time{}
		var trouble []string
		due := false
		given := map[string][]dbreplica.Status{}
		for _, s := range c.Databases {
			if s.Reason == dbreplica.ReasonMemoryLimit {
				given[mailName(s.Site)] = append(given[mailName(s.Site)], s)
				continue
			}
			name := mailName(s.Site) + "/" + mailName(s.Service)
			since, was := before[name]
			why := mailTrouble(s)
			switch {
			case why != "":
				if since.IsZero() {
					since = now
				}
				after[name] = since
				trouble = append(trouble, name+": "+why)
				due = due || now.Sub(since) >= mailDatabaseAfter
			case was && s.Reason != dbreplica.ReasonStopped && (s.State == dbreplica.Seeding || s.State == dbreplica.Waiting):
				after[name] = time.Time{} // not well yet
			}
		}
		n.mail.databases[e.ID] = after
		switch {
		case len(trouble) > 0 && (due || n.mail.open[key]):
			out = append(out, databasesMail(key, e.Name, n.id.Name, trouble))
		case len(after) > 0:
			keep(key)
		case n.mail.open[key] && len(c.Databases) > 0:
			// An empty list ends the episode without a word: a database that
			// is gone, or an older node, is not one that is well.
			out = append(out, opMail{key: key + "-well", subject: "the database replicas on " + e.Name + " are well again",
				body: fmt.Sprintf("The database replicas on %s are well again.\n", e.Name)})
		}
		for _, site := range slices.Sorted(maps.Keys(given)) {
			out = append(out, memoryMail(memory+site, e.Name, site, given[site]))
		}
	}
	for id := range n.mail.databases {
		if !listed[id] {
			delete(n.mail.databases, id)
		}
	}
	return append(out, n.heldMail(now)...)
}

// mailTrouble says why s is mailed about, "" when it is not.
func mailTrouble(s dbreplica.Status) string {
	switch {
	case s.State == dbreplica.Broken || s.Reason == dbreplica.ReasonNoConnection:
		return mailReason(s.Reason)
	case s.State == dbreplica.Replicating && s.Behind > replicaPatience:
		return "it is more than " + mailSpan(replicaPatience) + " behind"
	}
	return ""
}

// mailReason is a reason as a mail says it. A word this version does not
// know is another node's text, and stays out.
func mailReason(r dbreplica.Reason) string {
	if !r.Known() {
		return "a reason this version does not know"
	}
	if a := r.Advice(); a != "" {
		return r.Text() + ". " + a
	}
	return r.Text()
}

// mailName is a site, service or folder as a mail names it, "?" for one that
// does not look like a name.
func mailName(s string) string {
	odd := func(c rune) bool {
		return (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && !strings.ContainsRune("._-/", c)
	}
	if s == "" || len(s) > 64 || strings.IndexFunc(s, odd) >= 0 {
		return "?"
	}
	return s
}

// mailList writes at most mailDatabases lines, and how many more there are.
func mailList(b *strings.Builder, lines []string) {
	for _, l := range lines[:min(len(lines), mailDatabases)] {
		b.WriteString("  - " + l + "\n")
	}
	if more := len(lines) - mailDatabases; more > 0 {
		fmt.Fprintf(b, "  and %d more\n", more)
	}
}

func databasesMail(key, node, writer string, trouble []string) opMail {
	var b strings.Builder
	fmt.Fprintf(&b, "Database replicas on %s are broken, have no connection or are behind, for %s or more:\n\n", node, mailSpan(mailDatabaseAfter))
	mailList(&b, trouble)
	fmt.Fprintf(&b, "\nRun sitebin cluster status on %s, and look in the log of %s. To go on without a site's replica, run sitebin cluster replica off <site> on %s.\n", writer, node, node)
	return opMail{key: key, subject: "database replicas on " + node + " are not well", body: b.String()}
}

func memoryMail(key, node, site string, dbs []dbreplica.Status) opMail {
	var b strings.Builder
	fmt.Fprintf(&b, "%s gave up a database replica: the kernel ended its server at the memory limit.\n\n", node)
	var lines []string
	for _, s := range dbs {
		limit := "a limit that was not reported"
		if s.LimitMB > 0 {
			limit = fmt.Sprintf("a limit of %d MB", s.LimitMB)
		}
		lines = append(lines, site+"/"+mailName(s.Service)+": "+limit)
	}
	mailList(&b, lines)
	fmt.Fprintf(&b, "\n%s copies the files instead. A higher memory limit for the service makes a new replica; Sitebin never raises one by itself.\n", node)
	return opMail{key: key, subject: "a database replica of " + site + " on " + node + " was given up at its memory limit", body: b.String()}
}

// heldMail is the writer's mail of the sites it holds back, once one has been
// held for mailDatabaseAfter, by the time its record names.
func (n *Node) heldMail(now time.Time) []opMail {
	key := n.id.NodeID + ":held"
	var lines []string
	due := false
	for _, h := range n.HeldSites() {
		lines = append(lines, mailName(h.name())+": "+heldWhy(h))
		due = due || !h.Since.IsZero() && now.Sub(h.Since) >= mailDatabaseAfter
	}
	if len(lines) == 0 || !due && !n.mail.open[key] {
		return nil
	}
	self := n.id.Name
	var b strings.Builder
	fmt.Fprintf(&b, "The writer %s holds sites back from the other nodes, because it does not know their databases to be complete in its files. "+
		"A planned switchover waits, and the other nodes have no copy of what is written now.\n\n", self)
	mailList(&b, lines)
	fmt.Fprintf(&b, "\nRun sitebin cluster status on %s: it says what ends each. On %s:\n"+
		"  sitebin cluster replica forget <site>        lets a site start with what is there\n"+
		"  sitebin cluster replica use <site> <copy>    takes a kept copy as the database\n"+
		"Where containers are off, switching SITEBIN_CONTAINERS on lets the node move its replica into the site's files.\n", self, self)
	return []opMail{{key: key, subject: self + " holds sites back from the other nodes", body: b.String()}}
}

// heldWhy is HeldSite.why in the words a mail may use.
func heldWhy(h HeldSite) string {
	if h.missed {
		return h.why()
	}
	return mailReason(h.Reason)
}
