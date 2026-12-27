//go:build ee

package ee

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ittrail/sitebin.io/ee/account"
	"github.com/ittrail/sitebin.io/ee/cluster"
	"github.com/ittrail/sitebin.io/ee/containers"
)

// The operator's Cluster view in the workspace: every member as this node
// sees it, the epochs, the switchover that runs, the set-asides, and the
// writer's actions the CLI has too: a member's serving switch, a switch of
// the writer, a join token and the removal of a member. The last three want
// a sign-in confirmed lately (freshsignin.go). It exists on a
// cluster node only. On a single instance none of its routes is
// registered, and the workspace shows no Cluster view.
//
// The actions run in this process on the data folder, as the CLI's do in
// another one. Each takes the node lock (cluster/lock) for one short file
// operation, which the running node itself also only ever holds for short
// file operations, never while it waits on a request; none takes the CLI
// lock, which a switchover holds while it runs. A state change waits for
// the node's lock at most, and while a switchover's record exists the
// state refuses every change.

// clusterView is the Cluster view: the state as this node holds it, a row
// per member, the last epochs, this node's switchover and every set-aside
// it knows of. It never holds a key, a certificate or configuration
// fingerprint, a join token or the instance secret.
type clusterView struct {
	ClusterID string                 `json:"cluster_id"`
	Epoch     uint64                 `json:"epoch"`
	Self      string                 `json:"self"`
	Nodes     []clusterNodeView      `json:"nodes"`
	History   []cluster.EpochEntry   `json:"history"`
	Handover  cluster.HandoverStatus `json:"handover"`
	SetAside  []clusterSetAside      `json:"set_aside"`
	Warnings  []string               `json:"warnings"`
	// HotCopies are the database projects of the writer's container sites
	// when the current epoch began with a promotion: they started from
	// files copied while their database ran.
	HotCopies []string `json:"hot_copies,omitempty"`
	// FromReplica counts the databases that started from a replica instead.
	FromReplica int `json:"from_replica,omitempty"`
	// Held are the databases for which the writer holds a site back, Kept
	// the database copies out of use, those that wait for a decision first.
	Held []clusterHeld `json:"held,omitempty"`
	Kept []clusterKept `json:"kept,omitempty"`
}

// clusterNodeView is one member's row. This node's own row comes from its
// own decision; every other from the member's latest report to this node.
type clusterNodeView struct {
	ID             string  `json:"id"`
	Name           string  `json:"name"`
	Role           string  `json:"role"`
	Version        string  `json:"version"`
	Address        string  `json:"address"`
	Epoch          uint64  `json:"epoch"`
	Serving        bool    `json:"serving"`
	InRotation     bool    `json:"in_rotation"`
	ServingCurrent bool    `json:"serving_current"`
	Promotable     bool    `json:"promotable"`
	Behind         int     `json:"behind"`
	LagSeconds     float64 `json:"lag_seconds"`
	// LastContact is this node's last exchange with the member, either
	// way; zero on its own row.
	LastContact time.Time `json:"last_contact,omitzero"`
	// UnreachableFrom names the members that failed to reach it: this
	// node by its last poll, the others by their fresh reports.
	UnreachableFrom []string `json:"unreachable_from"`
	// ConfigDiffers names the configuration groups in which it differs
	// from the writer's, never a digest. ConfigKnown is false while that
	// is not known.
	ConfigDiffers []string `json:"config_differs"`
	ConfigKnown   bool     `json:"config_known"`
	Reasons       []string `json:"reasons"`
	Warnings      []string `json:"warnings"`
	// Replicas is "primary" on the writer's row, else what clusterReplicas
	// says, with the colour of the worst state and the entries.
	Replicas      string            `json:"replicas"`
	ReplicaState  string            `json:"replica_state"`
	Databases     []clusterDatabase `json:"databases,omitempty"`
	DatabasesMore int               `json:"databases_more,omitempty"`
}

// clusterSetAside is one set-aside: what a member wrote as the writer of
// Epoch after AfterSeq that the cluster did not keep, kept in Dir below
// cluster/diverged on that member, and why. Why is null where the member
// did not report it, as an older release does not.
type clusterSetAside struct {
	Node     string    `json:"node"`
	Dir      string    `json:"dir"`
	Epoch    uint64    `json:"epoch"`
	AfterSeq uint64    `json:"after_seq"`
	Units    int       `json:"units"`
	Why      []string  `json:"why"`
	At       time.Time `json:"at"`
}

// clusterRoutes adds the Cluster view's actions on a cluster node.
func (p *provider) clusterRoutes(routes map[string]http.Handler) {
	if p.cluster == nil {
		return
	}
	routes["POST /account/admin/cluster/serve"] = http.HandlerFunc(p.handleAdminClusterServe)
	routes["POST /account/admin/cluster/switch"] = http.HandlerFunc(p.handleAdminClusterSwitch)
	routes["POST /account/admin/cluster/token"] = http.HandlerFunc(p.handleAdminClusterToken)
	routes["POST /account/admin/cluster/remove"] = http.HandlerFunc(p.handleAdminClusterRemove)
}

// clusterAdmin is the operator's account for a cluster route. Anyone else,
// and every request on a single instance, gets the console's 404; a POST
// without the form's token gets 403. ok false: the answer is written.
func (p *provider) clusterAdmin(w http.ResponseWriter, r *http.Request, post bool) (*account.Account, bool) {
	acc, ok := p.adminAccount(r)
	if !ok || p.cluster == nil {
		writeJSONStatus(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return nil, false
	}
	if post && !p.checkCSRF(r, acc) {
		writeJSONStatus(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
		return nil, false
	}
	return acc, true
}

func (p *provider) handleAdminCluster(w http.ResponseWriter, r *http.Request) {
	if _, ok := p.clusterAdmin(w, r, false); !ok {
		return
	}
	v, err := p.clusterView()
	if err != nil {
		slog.Error("admin cluster: the view", "err", err)
		writeJSONStatus(w, http.StatusInternalServerError, map[string]string{"error": "The cluster state cannot be read: " + err.Error()})
		return
	}
	writeJSONStatus(w, http.StatusOK, v)
}

// clusterReports are the latest reports of the state's members, by id,
// with this node's own decision as its report: the rotation rule then
// judges this node as it judges the others, on either role.
func clusterReports(n *cluster.Node, st cluster.State, self cluster.Currency) map[string]cluster.PeerStatus {
	out := map[string]cluster.PeerStatus{}
	for _, rep := range n.Reports() {
		if _, ok := st.Node(rep.NodeID); ok {
			out[rep.NodeID] = rep
		}
	}
	out[n.Self().NodeID] = cluster.PeerStatus{NodeID: n.Self().NodeID, Currency: &self}
	return out
}

// clusterRows are the members' rows of the state st, in the state's order.
func (p *provider) clusterRows(st cluster.State, self cluster.Currency, reports map[string]cluster.PeerStatus, now time.Time) []clusterNodeView {
	n := p.cluster
	me := n.Self()
	nameOf := func(id string) string {
		if e, ok := st.Node(id); ok {
			return e.Name
		}
		return id
	}
	// Who failed to reach whom: this node by its last poll, every other
	// member by a fresh report. An older report is no evidence: a member
	// that is down keeps its last view of the others.
	unreachable := map[string][]string{}
	for id, rep := range reports {
		if id == me.NodeID {
			continue
		}
		if rep.LastError != "" {
			unreachable[id] = append(unreachable[id], me.Name)
		}
		if rep.ReportedAt.IsZero() || now.Sub(rep.ReportedAt) > cluster.ReportFresh {
			continue
		}
		for _, u := range rep.Unreachable {
			if u != id {
				unreachable[u] = append(unreachable[u], nameOf(id))
			}
		}
	}
	writerFP, writerKnown := n.WriterFingerprint()
	if st.Writer == me.NodeID {
		writerFP, writerKnown = n.Fingerprint(), true
	}

	rows := make([]clusterNodeView, 0, len(st.Nodes))
	for _, e := range st.Nodes {
		v := clusterNodeView{
			ID: e.ID, Name: e.Name, Role: "follower", Version: e.Version, Address: e.Address, Serving: e.Serving,
			UnreachableFrom: []string{}, ConfigDiffers: []string{}, Reasons: []string{}, Warnings: []string{},
		}
		if e.ID == st.Writer {
			v.Role = "writer"
		}
		if u := unreachable[e.ID]; len(u) > 0 {
			slices.Sort(u)
			v.UnreachableFrom = slices.Compact(u)
		}
		var c *cluster.Currency
		var fp cluster.Fingerprint
		stale := ""
		if e.ID == me.NodeID {
			c, fp, v.Epoch = &self, n.Fingerprint(), st.Epoch
		} else if rep, ok := reports[e.ID]; ok {
			if rep.Version != "" {
				v.Version = rep.Version
			}
			v.Epoch = rep.Epoch
			v.LastContact = rep.LastReached
			if rep.LastPolledUs.After(v.LastContact) {
				v.LastContact = rep.LastPolledUs
			}
			c, fp = rep.Currency, rep.Fingerprint
			if c != nil && !rep.ReportedAt.IsZero() && now.Sub(rep.ReportedAt) > cluster.ReportFresh {
				stale = "it last reported " + now.Sub(rep.ReportedAt).Round(time.Second).String() + " ago"
			}
		}
		if c != nil {
			v.InRotation, v.ServingCurrent, v.Promotable = c.InRotation, c.ServingCurrent, c.Promotable
			v.Behind, v.LagSeconds = c.Behind, c.Lag.Seconds()
			v.Reasons = append(v.Reasons, c.Reasons...)
			v.Warnings = append(v.Warnings, c.Warnings...)
		} else {
			v.Reasons = append(v.Reasons, "it has not reported to this node yet")
		}
		if e.ID == st.Writer {
			v.Replicas, v.ReplicaState = "primary", "off"
		} else {
			v.Replicas, v.ReplicaState, v.Databases, v.DatabasesMore = clusterReplicas(c)
			if stale != "" {
				v.ReplicaState = "off"
			}
		}
		if stale != "" {
			v.Promotable = false
			v.Reasons = append(v.Reasons, stale)
		}
		switch {
		case e.ID == st.Writer:
			v.ConfigKnown = true
		case len(fp) > 0 && writerKnown && len(writerFP) > 0:
			if d := fp.Differs(writerFP); d != nil {
				v.ConfigDiffers = d
			}
			v.ConfigKnown = true
		case c != nil && c.ConfigDiffers != nil:
			v.ConfigDiffers, v.ConfigKnown = slices.Clone(c.ConfigDiffers), true
		}
		rows = append(rows, v)
	}
	return rows
}

// clusterView builds the view from the state on disk, which a change made
// here shows at once, and from what this node last heard of the others.
func (p *provider) clusterView() (clusterView, error) {
	n := p.cluster
	st, err := n.State()
	if err != nil {
		return clusterView{}, err
	}
	me := n.Self()
	now := time.Now()
	self := n.Currency()
	reports := clusterReports(n, st, self)
	v := clusterView{
		ClusterID: st.ClusterID, Epoch: st.Epoch, Self: me.NodeID,
		Nodes:    p.clusterRows(st, self, reports, now),
		History:  slices.Clone(st.History),
		Handover: n.HandoverStatus(),
		SetAside: []clusterSetAside{}, Warnings: []string{},
	}
	if v.History == nil {
		v.History = []cluster.EpochEntry{}
	}
	if cluster.NoRotationLeft(st, self, reports) {
		v.Warnings = append(v.Warnings, "No node of this cluster serves visitors now: switch a node's serving on, or wait until one is current.")
	}
	// The record of a switch this node runs is not left, even before the
	// switch's status names it.
	switch left, err := n.HandoverLeftAt(p.host.DataDir()); {
	case err != nil:
		v.Warnings = append(v.Warnings, "Whether a switchover's record is left on this node cannot be checked: "+strings.TrimPrefix(err.Error(), "cluster: "))
	case left && v.Handover.ID == "":
		v.Warnings = append(v.Warnings, "A switchover's record ("+cluster.HandoverFile+") is left on this node: the cluster state stays frozen until it is resolved. sitebin cluster status says more.")
	}

	if st.Writer == me.NodeID {
		v.Warnings = append(v.Warnings, cluster.RestoreWarnings(p.host.DataDir())...)
	}

	// This node's set-asides from its own folder, every other member's from
	// its report.
	own, dirs, err := cluster.ListSetAside(p.host.DataDir())
	if err != nil {
		v.Warnings = append(v.Warnings, "This node's set-asides cannot be listed: "+err.Error())
	}
	for i, sa := range own {
		why := slices.Clone(sa.Why)
		if why == nil {
			why = []string{}
		}
		v.SetAside = append(v.SetAside, clusterSetAside{Node: me.Name, Dir: dirs[i], Epoch: sa.Epoch, AfterSeq: sa.AfterSeq, Units: len(sa.Units), Why: why, At: sa.At})
	}
	for id, rep := range reports {
		if id == me.NodeID {
			continue
		}
		e, _ := st.Node(id)
		for _, s := range rep.SetAside {
			v.SetAside = append(v.SetAside, clusterSetAside{Node: e.Name, Dir: s.Dir, Epoch: s.Epoch, AfterSeq: s.AfterSeq, Units: s.Units, Why: slices.Clone(s.Why), At: s.At})
		}
	}
	sort.SliceStable(v.SetAside, func(i, j int) bool {
		a, b := v.SetAside[i], v.SetAside[j]
		if a.Node != b.Node {
			return a.Node < b.Node
		}
		return a.At.Before(b.At)
	})

	names := make([]string, len(st.Nodes))
	currencies := make([]*cluster.Currency, len(st.Nodes))
	for i, e := range st.Nodes {
		names[i], currencies[i] = e.Name, reports[e.ID].Currency
	}
	held, kept, warnings := clusterDatabaseLists(names, currencies)
	v.Held, v.Kept = held, kept
	v.Warnings = append(v.Warnings, warnings...)
	uses, err := n.DatabaseUses()
	if err != nil {
		v.Warnings = append(v.Warnings, "Which databases of this node were to start from a kept copy cannot all be told. sitebin cluster status on this node says why.")
	}
	for _, u := range uses {
		if u.Failed != "" { // the reason may name a path
			v.Warnings = append(v.Warnings, fmt.Sprintf("The database %s/%s was to start from its copy %s, and could not. sitebin cluster status on this node says why.", u.Site, u.Folder, u.Copy))
		}
	}

	if clusterEpochKind(st, st.Epoch) == cluster.KindPromote {
		sites, err := p.host.Sites().ContainerSites()
		if err != nil {
			v.Warnings = append(v.Warnings, "The container sites cannot be listed to find those that started from a hot copy of their database: "+err.Error())
		} else {
			v.HotCopies = containers.DatabaseSites(sites)
			// Only the writer knows what it started from.
			if st.Writer == me.NodeID {
				v.HotCopies, v.FromReplica, err = n.StartedFrom(st.Epoch, v.HotCopies)
				if err != nil {
					v.Warnings = append(v.Warnings, "Which databases started from a replica cannot be told, so every one is listed as a hot copy: "+err.Error())
				}
			}
		}
	}
	return v, nil
}

// clusterEpochKind is the kind of the history's entry for epoch, or "".
func clusterEpochKind(st cluster.State, epoch uint64) string {
	for _, e := range st.History {
		if e.Epoch == epoch {
			return e.Kind
		}
	}
	return ""
}

// clusterSentence is a reason from the cluster package as the console
// says it: without the package's prefix, starting with a capital unless it
// starts with a member's name, and ending with a full stop.
func clusterSentence(st cluster.State, s string) string {
	s = strings.TrimSpace(strings.TrimPrefix(s, "cluster: "))
	if s == "" {
		return s
	}
	named := false
	for _, e := range st.Nodes {
		if rest, ok := strings.CutPrefix(s, e.Name); ok && (rest == "" || rest[0] == ' ' || rest[0] == '\'') {
			named = true
			break
		}
	}
	if !named {
		r, size := utf8.DecodeRuneInString(s)
		s = string(unicode.ToUpper(r)) + s[size:]
	}
	if !strings.HasSuffix(s, ".") && !strings.HasSuffix(s, "?") && !strings.HasSuffix(s, "!") {
		s += "."
	}
	return s
}

// clusterRefusal answers a refusal of the cluster package.
func clusterRefusal(w http.ResponseWriter, st cluster.State, err error) {
	switch {
	case errors.Is(err, cluster.ErrHandover):
		writeJSONStatus(w, http.StatusConflict, map[string]string{"error": clusterSentence(st, cluster.ErrHandover.Error())})
	case errors.Is(err, cluster.ErrNotWriter):
		msg := "Only the writer changes the cluster: open its console."
		if wr, ok := st.Node(st.Writer); ok {
			msg = "Only the writer, " + wr.Name + ", changes the cluster: open its console."
		}
		writeJSONStatus(w, http.StatusConflict, map[string]string{"error": msg})
	case errors.Is(err, cluster.ErrUnknownNode):
		writeJSONStatus(w, http.StatusNotFound, map[string]string{"error": "No member of this cluster has that name."})
	default:
		slog.Error("admin cluster: a change failed", "err", err)
		writeJSONStatus(w, http.StatusInternalServerError, map[string]string{"error": "The cluster state could not be changed: " + strings.TrimPrefix(err.Error(), "cluster: ")})
	}
}

// clusterMember reads the state and finds the member the form names. ok
// false: the answer is written.
func (p *provider) clusterMember(w http.ResponseWriter, r *http.Request) (cluster.State, cluster.NodeEntry, bool) {
	st, err := p.cluster.State()
	if err != nil {
		writeJSONStatus(w, http.StatusInternalServerError, map[string]string{"error": "The cluster state cannot be read: " + err.Error()})
		return st, cluster.NodeEntry{}, false
	}
	name := strings.TrimSpace(r.PostFormValue("node"))
	t, ok := st.Find(name)
	if name == "" || !ok {
		writeJSONStatus(w, http.StatusNotFound, map[string]string{"error": fmt.Sprintf("No member of this cluster is named %q.", name)})
		return st, cluster.NodeEntry{}, false
	}
	return st, t, true
}

// clusterNotWriter answers 409 on a node that is not the writer: every
// change is the writer's.
func (p *provider) clusterNotWriter(w http.ResponseWriter, st cluster.State) bool {
	if st.Writer == p.cluster.Self().NodeID {
		return false
	}
	clusterRefusal(w, st, cluster.ErrNotWriter)
	return true
}

// clusterFrozen answers 409 while a switchover's record is on this node,
// and 500 when that cannot be checked: the state would refuse the change.
func (p *provider) clusterFrozen(w http.ResponseWriter, st cluster.State) bool {
	rec, err := cluster.HandoverRecorded(p.host.DataDir())
	switch {
	case err != nil:
		clusterRefusal(w, st, err)
	case rec:
		clusterRefusal(w, st, cluster.ErrHandover)
	default:
		return false
	}
	return true
}

// noRotationWithout reports whether no member outside leaving would serve
// visitors, by the latest reports.
func (p *provider) noRotationWithout(st cluster.State, leaving ...string) bool {
	self := p.cluster.Currency()
	return cluster.NoRotationLeft(st, self, clusterReports(p.cluster, st, self), leaving...)
}

// warnForce answers 409 with a warning the operator may override: the
// console shows it and sends force=1.
func warnForce(w http.ResponseWriter, msg string) {
	writeJSONStatus(w, http.StatusConflict, map[string]any{"error": msg, "force": true})
}

// handleAdminClusterServe switches a member's serving: node, on=1 or on=0.
// Switching off the last member in rotation needs force=1: with no node
// serving, this console cannot be reached either.
func (p *provider) handleAdminClusterServe(w http.ResponseWriter, r *http.Request) {
	acc, ok := p.clusterAdmin(w, r, true)
	if !ok {
		return
	}
	on := r.PostFormValue("on")
	if on != "1" && on != "0" {
		writeJSONStatus(w, http.StatusBadRequest, map[string]string{"error": "Switch serving on (on=1) or off (on=0)."})
		return
	}
	st, t, ok := p.clusterMember(w, r)
	if !ok || p.clusterNotWriter(w, st) || p.clusterFrozen(w, st) {
		return
	}
	if on == "0" && t.Serving && r.PostFormValue("force") != "1" && p.noRotationWithout(st, t.ID) {
		warnForce(w, "With "+t.Name+" switched off, no node of this cluster serves visitors, and this console cannot be reached either. "+
			"To switch it on again, run sitebin cluster serve on "+t.Name+" on the writer.")
		return
	}
	_, got, err := cluster.SetServing(p.host.DataDir(), p.cluster.Self().NodeID, t.ID, on == "1")
	if err != nil {
		clusterRefusal(w, st, err)
		return
	}
	slog.Warn("operator switched a cluster member's serving", "admin", acc.ID, "node", got.Name, "serving", got.Serving)
	writeJSONStatus(w, http.StatusOK, map[string]any{"ok": true, "node": got.Name, "serving": got.Serving})
}

// handleAdminClusterSwitch starts a switch of the writer to a member: node,
// serve=1 to put it in rotation too, force=1 past the warning that no node
// would serve while both restart. It answers 202 with the switch's id once
// the switch's checks passed; the view then follows it. The switch's own
// checks decide: only the one refusal that force overrides offers it.
func (p *provider) handleAdminClusterSwitch(w http.ResponseWriter, r *http.Request) {
	acc, ok := p.clusterAdmin(w, r, true)
	if !ok {
		return
	}
	if !p.requireFresh(w, r, acc) {
		return
	}
	n := p.cluster
	st, err := n.State()
	if err != nil {
		writeJSONStatus(w, http.StatusInternalServerError, map[string]string{"error": "The cluster state cannot be read: " + err.Error()})
		return
	}
	name := strings.TrimSpace(r.PostFormValue("node"))
	id, err := n.StartSwitch(name, cluster.SwitchOptions{Serve: r.PostFormValue("serve") == "1", Force: r.PostFormValue("force") == "1"})
	switch {
	case errors.Is(err, cluster.ErrSwitchNeedsForce):
		target := name
		if t, ok := st.Find(name); ok {
			target = t.Name
		}
		warnForce(w, "While "+n.Self().Name+" and "+target+" restart, no other node serves visitors.")
		return
	case errors.Is(err, cluster.ErrSwitchRefused):
		reason := strings.TrimPrefix(strings.TrimPrefix(err.Error(), cluster.ErrSwitchRefused.Error()), ": ")
		writeJSONStatus(w, http.StatusConflict, map[string]string{"error": clusterSentence(st, reason)})
		return
	case err != nil:
		slog.Error("admin cluster: a switch could not start", "err", err)
		writeJSONStatus(w, http.StatusInternalServerError, map[string]string{"error": "The switch could not start: " + err.Error()})
		return
	}
	slog.Warn("operator started a switch of the cluster's writer", "admin", acc.ID, "target", name, "switch", id)
	writeJSONStatus(w, http.StatusAccepted, map[string]any{"ok": true, "id": id})
}

// handleAdminClusterToken creates a join token on the writer. It is in this
// answer only, with the two settings that start a node with it.
func (p *provider) handleAdminClusterToken(w http.ResponseWriter, r *http.Request) {
	acc, ok := p.clusterAdmin(w, r, true)
	if !ok {
		return
	}
	if !p.requireFresh(w, r, acc) {
		return
	}
	st, err := p.cluster.State()
	if err != nil {
		writeJSONStatus(w, http.StatusInternalServerError, map[string]string{"error": "The cluster state cannot be read: " + err.Error()})
		return
	}
	tok, expires, err := cluster.CreateToken(p.host.DataDir(), time.Now())
	if err != nil {
		clusterRefusal(w, st, err)
		return
	}
	addr := "<this node's cluster address>"
	if e, ok := st.Node(p.cluster.Self().NodeID); ok && e.Address != "" {
		addr = e.Address
	}
	slog.Warn("operator created a cluster join token", "admin", acc.ID, "expires", expires)
	writeJSONStatus(w, http.StatusOK, map[string]any{
		"ok": true, "token": tok, "expires": expires,
		"join": "SITEBIN_CLUSTER_JOIN=" + addr + "\nSITEBIN_CLUSTER_JOIN_TOKEN=" + tok,
	})
}

// handleAdminClusterRemove takes a member out of the cluster: node, and
// confirm=<its name>. The writer is never removed. Removing the last
// member in rotation needs force=1: with no node serving, this console
// cannot be reached either.
func (p *provider) handleAdminClusterRemove(w http.ResponseWriter, r *http.Request) {
	acc, ok := p.clusterAdmin(w, r, true)
	if !ok {
		return
	}
	if !p.requireFresh(w, r, acc) {
		return
	}
	st, t, ok := p.clusterMember(w, r)
	if !ok || p.clusterNotWriter(w, st) {
		return
	}
	if strings.TrimSpace(r.PostFormValue("confirm")) != t.Name {
		writeJSONStatus(w, http.StatusBadRequest, map[string]string{"error": "Type the node's name, " + t.Name + ", to confirm."})
		return
	}
	if t.ID == st.Writer {
		writeJSONStatus(w, http.StatusConflict, map[string]string{"error": t.Name + " is the writer and cannot be removed; switch the writer to another node first."})
		return
	}
	if p.clusterFrozen(w, st) {
		return
	}
	if t.Serving && r.PostFormValue("force") != "1" && p.noRotationWithout(st, t.ID) {
		writer := p.cluster.Self().Name
		if wr, ok := st.Node(st.Writer); ok {
			writer = wr.Name
		}
		warnForce(w, "With "+t.Name+" removed, no node of this cluster serves visitors, and this console cannot be reached either. "+
			"To serve visitors again, run sitebin cluster serve on "+writer+" on the writer.")
		return
	}
	gone, err := cluster.Remove(p.host.DataDir(), t.ID)
	if err != nil {
		clusterRefusal(w, st, err)
		return
	}
	slog.Warn("operator removed a cluster member", "admin", acc.ID, "node", gone.Name, "id", gone.ID)
	ans := map[string]any{"ok": true, "removed": gone.Name}
	// Also when the browser is closed meanwhile.
	if rest := cluster.FinishRemoval(context.WithoutCancel(r.Context()), p.host.DataDir(), gone.Name, false).Text(); rest != "" {
		slog.Warn("the removal of a cluster member is not complete: " + rest)
		ans["left_open"] = rest
	}
	writeJSONStatus(w, http.StatusOK, ans)
}
