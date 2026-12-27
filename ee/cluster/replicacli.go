//go:build ee

package cluster

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/internal/store"
)

// What the commands say and do about database replicas: what a promotion starts
// from, the operator's switch for one site, and the status.

// ---- promote ----

// ReplicaPlan is a database that a promotion of this node starts from its
// replica.
type ReplicaPlan struct {
	Site, Folder, Service string
	State                 dbreplica.State
	Reason                dbreplica.Reason
	// Since is since when it is in that state; CompleteUntil is when it last
	// had everything its primary had, zero when the record says none.
	Since, CompleteUntil time.Time
}

// bad says that the replica may hold less, or something else, than the
// database had.
func (r ReplicaPlan) bad() bool {
	return r.State == dbreplica.Broken || r.Reason == dbreplica.ReasonDiverged
}

// planReplicas lists the databases that start from a replica, without those in
// notStarting, and the sites of which a record cannot be read. An error means
// that the records could not be listed at all.
func planReplicas(dataDir string, notStarting []HeldSite) (plan []ReplicaPlan, unknown []string, err error) {
	all, err := dbreplica.List(dataDir)
	if all == nil {
		return nil, nil, err
	}
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return nil, nil, err
	}
	defer root.Close()
	for _, site := range slices.Sorted(maps.Keys(all)) {
		if all[site].Err != nil {
			unknown = append(unknown, site)
		}
		// A site that was deleted, or left container mode, starts nothing. One
		// that cannot be read stays in.
		m, there, err := siteMeta(root, site)
		if err == nil && (!there || m.Mode != store.ModeContainer || m.Container == nil) {
			continue
		}
		for _, r := range all[site].Records {
			name := HeldSite{Site: site, Folder: r.Folder}.name()
			if r.Use != dbreplica.UseReplica || slices.ContainsFunc(notStarting, func(h HeldSite) bool { return h.name() == name }) {
				continue
			}
			plan = append(plan, ReplicaPlan{Site: site, Folder: r.Folder, Service: r.Service, State: r.State,
				Reason: r.Reason, Since: r.Since, CompleteUntil: r.LastSeen})
		}
	}
	return plan, unknown, nil
}

// needsHotCopy reports whether a site with a database has one that starts from
// its files: one in a folder that no replica covers. What cannot be told counts
// as one.
func needsHotCopy(root *os.Root, site string, replicas []ReplicaPlan) bool {
	covered := func(folder string) bool {
		return slices.ContainsFunc(replicas, func(r ReplicaPlan) bool { return r.Site == site && r.Folder == folder })
	}
	m, ok, err := siteMeta(root, site)
	if !ok || err != nil || m.Container == nil {
		return true
	}
	databases := 0
	for _, s := range m.Container.Services {
		folder, inFolder := dbreplica.DataFolder(s.Image, s.Volumes)
		switch {
		case inFolder && !covered(folder):
			return true
		case inFolder, s.Image == "mysql-8.4": // without a folder there is no copy to start from
			databases++
		case strings.Contains(s.Image, "postgres"): // its PGDATA may name any folder
			return true
		}
	}
	return databases == 0
}

// printReplicas says which databases start from a replica, and which of those
// replicas are not to be trusted.
func printReplicas(out io.Writer, plan PromotePlan) {
	var good, bad []string
	for _, r := range plan.Replicas {
		name := r.Site + "/" + r.Folder
		switch {
		case r.bad():
			bad = append(bad, fmt.Sprintf("%s (%s, since %s)", name, oneLine(cmp.Or(r.Reason.Text(), string(r.State))), stampOrNever(r.Since)))
		case r.CompleteUntil.IsZero():
			good = append(good, name+" (complete until: no time known)")
		default:
			good = append(good, fmt.Sprintf("%s (complete until %s)", name, stampOrNever(r.CompleteUntil)))
		}
	}
	if len(good) > 0 {
		fmt.Fprintf(out, "these databases start from this node's replica: %s\n", strings.Join(good, ", "))
	}
	if len(bad) > 0 {
		fmt.Fprintf(out, "these databases start from a replica that is broken or has diverged, so they may lack changes (after a restore of the site, it holds the state from before the restore): %s\n",
			strings.Join(bad, ", "))
	}
	if plan.replicasErr != nil {
		fmt.Fprintf(out, "warning: which database replicas this node has is unknown: %s; check them by hand.\n", oneLine(plan.replicasErr.Error()))
	}
	if len(plan.Unknown) > 0 {
		fmt.Fprintf(out, "warning: what this node has of the databases of these sites is unknown, because a record cannot be read: %s\n",
			strings.Join(plan.Unknown, ", "))
	}
}

// ---- the operator's switch ----

// switchReplicas is `sitebin cluster replica off|on <site>`. It writes only on
// this node and looks at nothing of the site, so it works whatever is wrong
// with the site, and during a switchover.
func switchReplicas(dataDir, site string, on bool, out io.Writer) error {
	if _, err := os.Stat(abs(dataDir, LeftFile)); err == nil {
		return ErrLeft
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	st, err := NewStateStore(dataDir).Current()
	if err != nil {
		return mapNoCluster(err)
	}
	id, err := LoadIdentity(dataDir)
	if err != nil {
		return mapNoCluster(err)
	}
	if st.Writer == id.NodeID {
		// A refusal is noted where the database ran, which is here.
		if on && hasRefusal(dataDir, site) {
			if err := dbreplica.ForgetRefusals(dataDir, site); err != nil {
				return err
			}
			fmt.Fprintf(out, "the databases of site %s that did not start with the replication settings get them again with the project's next start. This node is the writer and keeps no replicas.\n", site)
			return nil
		}
		return errors.New("this node is the writer and keeps no replicas: run this on the follower whose replicas it is about")
	}
	// A typo would switch nothing and say that it did.
	_, serr := os.Lstat(abs(dataDir, "sites/"+site))
	_, rerr := os.Lstat(abs(dataDir, dbreplica.Dir+"/"+site))
	if errors.Is(serr, fs.ErrNotExist) && errors.Is(rerr, fs.ErrNotExist) {
		return fmt.Errorf("this node has no site %s", site)
	}
	if !on {
		if err := cmp.Or(dbreplica.ClearRetry(dataDir, site), dbreplica.SetSwitchedOff(dataDir, site, true)); err != nil {
			return err
		}
		fmt.Fprintf(out, "the database replicas of site %s are off on this node: the running sitebin gives them up and copies the files again. No kept copy is removed. `sitebin cluster replica on %s` switches them on again.\n", site, site)
		return nil
	}
	refused := hasRefusal(dataDir, site)
	if err := dbreplica.ForgetRefusals(dataDir, site); err != nil {
		return err
	}
	// The note first: a round in between finds the site still off.
	if err := dbreplica.SetRetry(dataDir, site); err != nil {
		return err
	}
	if err := dbreplica.SetSwitchedOff(dataDir, site, false); err != nil {
		return err
	}
	fmt.Fprintf(out, "the database replicas of site %s are on: the running sitebin tries them again now, without a new copy where it has one.\n", site)
	if refused {
		fmt.Fprintf(out, "a database that did not start with the replication settings gets them again with the project's next start.\n")
	}
	return nil
}

// hasRefusal reports whether a database of the site is noted as one that did
// not start with the settings.
func hasRefusal(dataDir, site string) bool {
	folders, _ := os.ReadDir(abs(dataDir, dbreplica.DatabasesDir+"/"+site))
	return slices.ContainsFunc(folders, func(f fs.DirEntry) bool {
		_, there, err := dbreplica.ReadNote(dataDir, site, f.Name(), dbreplica.NoteRefused)
		return err == nil && there
	})
}

// ---- status ----

// maxWaitingNamed is how many copies that take room a line names.
const maxWaitingNamed = 5

// waitingCopies says what the copies of a node take that wait for a decision, ""
// when none does: they stay until somebody lets them go.
func waitingCopies(copies []KeptCopy) string {
	var names []string
	var bytes int64
	for _, c := range copies {
		if c.Waits && !c.RecordOnly {
			names = append(names, oneLine(c.Site)+" "+oneLine(c.Name))
			bytes += c.Bytes
		}
	}
	n := len(names)
	if n == 0 {
		return ""
	}
	if n > maxWaitingNamed {
		names = append(names[:maxWaitingNamed], fmt.Sprintf("and %d more", n-maxWaitingNamed))
	}
	what := fmt.Sprintf("%d copies that are out of use wait for a decision and take ", n)
	if n == 1 {
		what = "1 copy that is out of use waits for a decision and takes "
	}
	return what + store.HumanBytes(bytes) + " there: " + strings.Join(names, ", ")
}

// printDatabases writes a line for each node that reports something of
// databases, and what this node cannot tell of its own.
func printDatabases(out io.Writer, rep StatusReport, currency func(NodeStatus) *Currency) {
	var lines []string
	for _, n := range rep.Nodes {
		c := currency(n)
		if c == nil {
			continue
		}
		var parts, detail []string
		var counts []string
		for _, s := range []dbreplica.State{dbreplica.Broken, dbreplica.Waiting, dbreplica.Seeding, dbreplica.None, dbreplica.Replicating} {
			if i := c.DatabaseCounts[s]; i > 0 {
				counts = append(counts, fmt.Sprintf("%d %s", i, s))
			}
		}
		if len(counts) > 0 {
			parts = append(parts, strings.Join(counts, ", "))
		}
		if c.DatabasesUnknown {
			parts = append(parts, "not known yet")
		}
		// This node's own held sites and copies are listed in full below.
		if n.ID != rep.Self {
			if c.KeptCount > 0 {
				parts = append(parts, fmt.Sprintf("%d copies out of use", c.KeptCount))
			}
			for _, h := range c.Held {
				detail = append(detail, "held back: "+oneLine(h.name())+": "+oneLine(h.Reason.Text()))
			}
			if len(c.Held) > 0 {
				parts = append(parts, fmt.Sprintf("%d databases held back", len(c.Held)))
			}
		}
		noRoom := false
		for _, s := range c.Databases {
			line := oneLine(s.Site) + "/" + oneLine(s.Service) + ": " + oneLine(string(s.State))
			if s.State != dbreplica.Replicating {
				line += ", " + oneLine(s.Reason.Text())
			}
			if s.Aside != "" {
				line += "; a record of it could not be read and was set aside: " + oneLine(s.Aside)
			}
			if s.State != dbreplica.Replicating || s.Aside != "" {
				detail = append(detail, line)
			}
			noRoom = noRoom || s.Reason == dbreplica.ReasonNoRoom
		}
		if noRoom {
			copies := c.KeptCopies
			if n.ID == rep.Self {
				copies = rep.Copies
			}
			if w := waitingCopies(copies); w != "" {
				detail = append(detail, w)
			}
		}
		if c.KeptUnknown && n.ID != rep.Self {
			parts = append(parts, "its copies cannot all be listed")
		}
		if len(parts) == 0 && len(detail) == 0 {
			continue
		}
		lines = append(lines, strings.TrimRight("  "+n.Name+": "+strings.Join(parts, "; "), " "))
		for _, d := range detail {
			lines = append(lines, "    "+d)
		}
	}
	if len(lines) > 0 {
		fmt.Fprintf(out, "\ndatabase replicas:\n%s\n", strings.Join(lines, "\n"))
	}
	if rep.ReplicasError != "" {
		fmt.Fprintf(out, "\nwhich database replicas this node has is unknown: %s\n", oneLine(rep.ReplicasError))
	}
	if len(rep.UnknownReplicas) > 0 {
		fmt.Fprintf(out, "\nwhat this node has of the databases of these sites is unknown, because a record cannot be read: %s\n",
			strings.Join(rep.UnknownReplicas, ", "))
	}
}
