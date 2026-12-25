//go:build ee

package cluster

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

// `sitebin cluster promote --accept-loss` makes this node the
// writer while the writer is gone: the emergency path, run on the target.
// Whatever the writer wrote after this node's applied position is lost
// here; the old writer sets it aside when it comes back. Every
// check reads this node's folder only: the state, peers.json (each member's
// last report) and applied.json, and peers.json must be fresh: only a
// running server knows whether the writer answers now. The running sitebin
// takes the new role by itself.

// PromotePlan is what an emergency promotion of this node would take over:
// the position it applied, the writer it replaces and when that last
// answered, the lag of its oldest pending change, the members that applied
// more, and the container sites whose databases start from a hot copy.
type PromotePlan struct {
	Applied     journal.Position
	Writer      NodeEntry
	LastContact time.Time
	Lag         time.Duration
	// Higher are the members whose last report (this node's peers.json)
	// has a higher applied position.
	Higher []NodeStatus
	// Databases are CommandDeps.DatabaseSites.
	Databases []string

	self NodeEntry
	// checked is the state the plan was made on, which the promotion
	// must still find (PromoteOptions.Checked).
	checked StateMark
	// configUnknown: this node does not know the writer's configuration.
	configUnknown bool
	// databasesErr is why the database sites could not be listed.
	databasesErr error
}

// readAppliedPosition reads units.AppliedFile: the position this node
// applied. ok is false when there is none; an unreadable one is an error.
func readAppliedPosition(dataDir string) (pos journal.Position, ok bool, err error) {
	b, err := readFile(abs(dataDir, units.AppliedFile))
	if errors.Is(err, fs.ErrNotExist) {
		return journal.Position{}, false, nil
	}
	if err != nil {
		return journal.Position{}, false, err
	}
	var a struct {
		Epoch uint64 `json:"epoch"`
		Seq   uint64 `json:"seq"`
	}
	if err := json.Unmarshal(b, &a); err != nil {
		return journal.Position{}, false, fmt.Errorf("cluster: %s is not valid: %w", units.AppliedFile, err)
	}
	return journal.Position{Epoch: a.Epoch, Seq: a.Seq}, true, nil
}

// posLess reports whether a comes before b.
func posLess(a, b journal.Position) bool {
	return a.Epoch < b.Epoch || a.Epoch == b.Epoch && a.Seq < b.Seq
}

// planPromote checks whether this node may promote itself at now and says
// what it would take over. Every refusal is an error:
//   - this node is the writer;
//   - peers.json is older than PeersStaleAfter: the server is not running,
//     and what the file says of the writer and the members may be old (a
//     follower starts without its writer, so this is always reachable);
//   - the writer was in contact within PromotableContact (it answered a
//     poll, polled this node, or answered its journal): a planned switch is
//     what it is for;
//   - a member reports a higher epoch: another node may be the writer;
//   - this node's version is older than the writer's last known, or either
//     is unknown (none, or no release version x.y.z);
//   - this node's configuration differs from the writer's last known;
//   - there is no applied position;
//   - the sites are missing from this node's copy (store.CheckSites): it
//     would not start as the writer.
//
// This node's version is the binary's (CommandDeps.selfVersion, set by
// Command); none is unknown.
func planPromote(dataDir string, deps CommandDeps, now time.Time) (PromotePlan, error) {
	if _, err := os.Stat(abs(dataDir, LeftFile)); err == nil {
		return PromotePlan{}, ErrLeft
	} else if !errors.Is(err, fs.ErrNotExist) {
		return PromotePlan{}, err
	}
	id, err := LoadIdentity(dataDir)
	if err != nil {
		return PromotePlan{}, mapNoCluster(err)
	}
	st, err := NewStateStore(dataDir).Current()
	if err != nil {
		return PromotePlan{}, mapNoCluster(err)
	}
	self, ok := st.Node(id.NodeID)
	if !ok {
		return PromotePlan{}, ErrNotMember
	}
	if st.Writer == id.NodeID {
		return PromotePlan{}, errors.New("this node is the writer already: there is nothing to promote")
	}
	w, ok := st.Node(st.Writer)
	if !ok {
		return PromotePlan{}, fmt.Errorf("the state names the writer %s, which it does not list", st.Writer)
	}
	peers, err := LoadPeers(dataDir)
	if err != nil {
		return PromotePlan{}, fmt.Errorf("%s cannot be read: %w", PeersFile, err)
	}
	if peers.UpdatedAt.IsZero() || now.Sub(peers.UpdatedAt) > PeersStaleAfter {
		return PromotePlan{}, errors.New("the sitebin server on this node is not running; start it, then promote")
	}
	plan := PromotePlan{Writer: w, self: self, checked: st.Mark(), Databases: []string{}}
	byID := map[string]PeerStatus{}
	for _, p := range peers.Peers {
		byID[p.NodeID] = p
	}
	wp := byID[st.Writer]

	// The writer's last contact, by any of the three ways.
	for _, t := range []time.Time{wp.LastReached, wp.LastPolledUs} {
		if t.After(plan.LastContact) {
			plan.LastContact = t
		}
	}
	if sc := peers.SelfCurrency; sc != nil {
		if sc.LastContact.After(plan.LastContact) {
			plan.LastContact = sc.LastContact
		}
		plan.Lag = sc.Lag
	}
	if !plan.LastContact.IsZero() {
		if d := now.Sub(plan.LastContact); d <= PromotableContact {
			return PromotePlan{}, fmt.Errorf("the writer %s answered %s ago: use sitebin cluster switch %s on it",
				w.Name, shortDuration(max(d, 0).Round(time.Second)), self.Name)
		}
	}

	for _, e := range st.Nodes {
		if p, ok := byID[e.ID]; ok && e.ID != id.NodeID && p.Epoch > st.Epoch {
			return PromotePlan{}, fmt.Errorf("%s reports epoch %d, higher than this node's %d: another node may be the writer already; see sitebin cluster status on %s",
				e.Name, p.Epoch, st.Epoch, e.Name)
		}
	}

	writerVersion := wp.Version
	if writerVersion == "" {
		writerVersion = w.Version
	}
	if cmp, ok := compareVersions(deps.selfVersion, writerVersion); !ok || cmp < 0 {
		return PromotePlan{}, fmt.Errorf("version %s is older than the writer's %s", orUnknown(deps.selfVersion), orUnknown(writerVersion))
	}

	// The configuration rule, on the groups only.
	var differs []string
	if sc := peers.SelfCurrency; sc != nil && len(sc.ConfigDiffers) > 0 {
		differs = sc.ConfigDiffers
	} else if len(peers.Fingerprint) > 0 && len(wp.Fingerprint) > 0 {
		differs = peers.Fingerprint.Differs(wp.Fingerprint)
	} else {
		plan.configUnknown = true
	}
	if len(differs) > 0 {
		return PromotePlan{}, fmt.Errorf("the configuration differs from the writer's: %s; make it the same on this node, then promote", strings.Join(differs, ", "))
	}

	applied, ok, err := readAppliedPosition(dataDir)
	if err != nil {
		return PromotePlan{}, err
	}
	if !ok {
		return PromotePlan{}, fmt.Errorf("this node has applied nothing from the writer (no %s): it holds no copy to promote", units.AppliedFile)
	}
	plan.Applied = applied
	if err := store.CheckSites(dataDir); err != nil {
		return PromotePlan{}, fmt.Errorf("this node holds no copy to promote: %w", err)
	}

	for _, e := range st.Nodes {
		if e.ID == id.NodeID || e.ID == st.Writer {
			continue
		}
		p, ok := byID[e.ID]
		if !ok || p.Currency == nil || p.Currency.Role != RoleFollower.String() {
			continue
		}
		if posLess(applied, journal.Position{Epoch: p.Currency.AppliedEpoch, Seq: p.Currency.Applied}) {
			p.Fingerprint = nil // never shown
			plan.Higher = append(plan.Higher, NodeStatus{NodeEntry: e, Role: "follower", Contact: p})
		}
	}

	if deps.DatabaseSites != nil {
		dbs, err := deps.DatabaseSites(dataDir)
		if err != nil {
			plan.databasesErr = err
		} else if dbs != nil {
			plan.Databases = dbs
		}
	}
	return plan, nil
}

// orUnknown is v, or "unknown" for none.
func orUnknown(v string) string {
	if v == "" {
		return "unknown"
	}
	return oneLine(v)
}

// cliPromote is `sitebin cluster promote --accept-loss [--confirm <old
// writer>]`. The plan is made again once the name is typed: the prompt may
// wait for any time, and the writer may have answered meanwhile.
func cliPromote(dataDir string, deps CommandDeps, env ext.CommandEnv, out io.Writer, args []string) error {
	var accept bool
	var confirm string
	rest, err := parseFlags("promote", args, func(fs *flag.FlagSet) {
		fs.BoolVar(&accept, "accept-loss", false, "")
		fs.StringVar(&confirm, "confirm", "", "")
	})
	if err != nil {
		return err
	}
	if len(rest) != 0 {
		return usageErr("promote takes no arguments")
	}
	if !accept {
		return usageErr("promote needs --accept-loss: what the writer wrote after this node's last applied position is lost here")
	}
	plan, err := planPromote(dataDir, deps, time.Now())
	if err != nil {
		return err
	}
	w := plan.Writer.Name
	fmt.Fprintf(out, "this node %s holds the writer's changes up to %s.\n", plan.self.Name, plan.Applied)
	if plan.LastContact.IsZero() {
		fmt.Fprintf(out, "the writer %s has not answered this node since its start.\n", w)
	} else {
		fmt.Fprintf(out, "the writer %s answered last at %s, %s ago.\n", w, plan.LastContact.UTC().Format(time.RFC3339),
			shortDuration(time.Since(plan.LastContact).Round(time.Second)))
	}
	if plan.Lag > 0 {
		fmt.Fprintf(out, "its oldest change not applied is %s old.\n", shortDuration(plan.Lag.Round(time.Second)))
	} else {
		fmt.Fprintln(out, "it has no change pending.")
	}
	if plan.configUnknown {
		fmt.Fprintf(out, "warning: this node does not know %s's configuration; compare the SITEBIN_* settings by hand.\n", w)
	}
	for _, h := range plan.Higher {
		c := h.Contact.Currency
		fmt.Fprintf(out, "%s applied up to %s: consider promoting it instead\n", h.Name, journal.Position{Epoch: c.AppliedEpoch, Seq: c.Applied})
	}
	if plan.databasesErr != nil {
		fmt.Fprintf(out, "warning: the container sites with a database cannot be listed: %s; check them by hand.\n", oneLine(plan.databasesErr.Error()))
	} else if len(plan.Databases) > 0 {
		fmt.Fprintf(out, "these container sites start from a hot copy of their database: %s; restore each from a backup if it matters\n",
			strings.Join(plan.Databases, ", "))
	}
	fmt.Fprintf(out, "whatever %s wrote after %s is lost here; %s sets it aside when it comes back.\n", w, plan.Applied, w)
	if confirm == "" {
		fmt.Fprintf(out, "typing its name confirms that %s is down, or cut off from the distributor so that it takes no writes.\n", w)
		fmt.Fprintf(out, "type the old writer's name (%s) to promote this node: ", w)
		confirm = readLine(env.Stdin)
	}
	if confirm = strings.TrimSpace(confirm); confirm != w && confirm != plan.Writer.ID {
		return fmt.Errorf("%q is not the writer's name (%s): nothing changed", oneLine(confirm), w)
	}
	again, err := planPromote(dataDir, deps, time.Now())
	if err != nil {
		return err
	}
	if again.Writer.ID != plan.Writer.ID {
		return fmt.Errorf("the state names another writer now, %s: nothing changed; run sitebin cluster status", again.Writer.Name)
	}
	st, err := NewStateStore(dataDir).Promote(again.self.ID, PromoteOptions{From: again.Applied, Kind: KindPromote, Checked: again.checked})
	if errors.Is(err, ErrStateMoved) {
		return errors.New("the cluster state changed while the promotion was checked: nothing changed; run sitebin cluster status, then promote again")
	}
	if err != nil {
		return mapNoCluster(err)
	}
	fmt.Fprintf(out, "this node is the writer of epoch %d; the running sitebin starts again as the writer by itself\n", st.Epoch)
	return nil
}
