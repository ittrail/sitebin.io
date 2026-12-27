//go:build ee

package cluster

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

// Usage is what `sitebin cluster` prints on stderr for a wrong call.
const Usage = `usage: sitebin cluster <command>
  id                          print this installation's cluster id
  init [--name N] [--address HOST:PORT]
                              make this instance the first node and writer of a new cluster
  token                       create a join token (on the writer; valid 1 hour, once)
  join <writer HOST:PORT> [token]
                              join a cluster from an empty data folder
  status [--json]             the nodes, their roles, serving switches and last contact
  role                        print writer, follower, pending (a writer waiting at its start) or none
  serve on|off <node>         switch a node's serving (on the writer)
  switch <node> [--serve] [--force]   make <node> the writer (on the writer; --serve also switches it on)
  promote --accept-loss [--confirm <old writer>]
                                      make this node the writer while the writer is gone (on the target)
  resume [--yes]                      resume as the writer: a node that waits after a restart, or after a switchover whose outcome is unknown
  replica off <site>                  no database replicas of a site on this node; its files are copied again (on a follower)
  replica on <site>                   replicas of the site again; for one that is not off: try again now (on a follower)
  replica use <site> <copy>           start a site's database from a copy that is out of use; what it has now is kept
                                      for 30 days (on the writer)
  replica forget <site> [--force]     let a site start without its database, of which this node has no complete copy (on the writer; --force: a locked site)
  replica forget <site> <copy> [--force]
                                      delete a copy of a site's database on this node that is out of use
  remove <node>               remove a node; its certificate is refused from now on (on the writer).
                              The cluster gets a new CA key, and a new instance secret: every node
                              starts again and everybody signs in again. --keep-secret leaves the
                              instance secret as it is.
  leave [--force] [--delete-copies]
                              leave the cluster (--force: without asking the writer; --delete-copies: also when this node
                              has copies of databases that wait for a decision, or the only complete copy of one; they
                              are deleted); on a node that was removed: take away what is left of the cluster`

// CommandDeps are what the cluster commands need from the rest of the
// enterprise edition, which this package does not import. Each field is
// optional: a nil one means the command goes without what it gives.
type CommandDeps struct {
	// DatabaseSites lists the view ids of the enabled container sites in
	// the data folder dataDir whose projects run a database, reading the
	// folder only. nil: no list.
	DatabaseSites func(dataDir string) ([]string, error)
	// ComposeServices is Options.ComposeServices, which the server has: the
	// commands must see the same sites held back.
	ComposeServices ComposeServices
	// RemoveReplicas is LeaveOptions.RemoveReplicas. nil: leave leaves them.
	RemoveReplicas func(ctx context.Context, node string) error

	// selfVersion is the binary's own version, which promote checks against
	// the writer's; Command sets it.
	selfVersion string
}

// cliWaits bound the commands that wait for the running server: switch for
// its outcome, resume for the server to take it; poll is how often
// they look.
type cliWaits struct {
	switchMax, resumeMax, poll, removal time.Duration
}

// defaultWaits are the waits of the real command: a switch as long as its
// request may wait for the watcher, a resume as long as a confirm is resent
// before its outcome is unknown, a removal for the other members.
var defaultWaits = cliWaits{switchMax: requestMaxAge, resumeMax: unknownWait, poll: 200 * time.Millisecond, removal: removalWait}

// Command is the `sitebin cluster` group. version is the binary's own, reported
// to the cluster by a joining or leaving node; deps are the provider's
// helpers.
//
// Secrets: only `token` prints a token, and no command prints a key or PEM.
func Command(version string, deps CommandDeps) ext.Command {
	return command(version, deps, defaultWaits)
}

// command is Command with the waits tests shorten.
func command(version string, deps CommandDeps, waits cliWaits) ext.Command {
	if deps.selfVersion == "" {
		deps.selfVersion = version
	}
	return ext.Command{
		Usage: Usage,
		Run: func(ctx context.Context, env ext.CommandEnv, args []string) error {
			return dispatch(ctx, version, deps, waits, env, args)
		},
	}
}

func usageErr(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ext.ErrUsage, fmt.Sprintf(format, a...))
}

// parseFlags parses args with its own FlagSet and returns the positionals. A
// flag error is a usage error.
func parseFlags(name string, args []string, define func(*flag.FlagSet)) ([]string, error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	define(fs)
	if err := fs.Parse(args); err != nil {
		return nil, usageErr("%s: %v", name, err)
	}
	return fs.Args(), nil
}

// parseFlagsAnywhere is parseFlags for a command whose flags may also come
// after its positionals (`switch t --serve`).
func parseFlagsAnywhere(name string, args []string, define func(*flag.FlagSet)) ([]string, error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	define(fs)
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, usageErr("%s: %v", name, err)
		}
		if fs.NArg() == 0 {
			return pos, nil
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

func dispatch(ctx context.Context, version string, deps CommandDeps, waits cliWaits, env ext.CommandEnv, args []string) error {
	if len(args) == 0 {
		return usageErr("no command")
	}
	getenv := env.Getenv
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	out := env.Stdout
	if out == nil {
		out = io.Discard
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "id":
		if len(rest) != 0 {
			return usageErr("id takes no arguments")
		}
		id, err := ReadID(env.DataDir)
		if errors.Is(err, os.ErrNotExist) {
			return errors.New("no cluster id yet: it is created at the instance's first start")
		}
		if err != nil {
			return err
		}
		fmt.Fprintln(out, id)
		return nil
	case "init":
		return cliInit(version, env.DataDir, getenv, out, rest)
	case "token":
		if len(rest) != 0 {
			return usageErr("token takes no arguments")
		}
		return cliToken(env.DataDir, out)
	case "join":
		return cliJoin(ctx, version, env.DataDir, getenv, out, rest)
	case "status":
		return cliStatus(env.DataDir, deps.ComposeServices, out, rest)
	case "role":
		if len(rest) != 0 {
			return usageErr("role takes no arguments")
		}
		r, err := RoleOf(env.DataDir)
		if err != nil {
			return err
		}
		fmt.Fprintln(out, r)
		return nil
	case "serve":
		return cliServe(env.DataDir, out, rest)
	case "switch":
		return cliSwitch(ctx, env.DataDir, waits, out, rest)
	case "promote":
		return cliPromote(env.DataDir, deps, env, out, rest)
	case "resume":
		return cliResume(ctx, env.DataDir, waits, env, out, rest)
	case "replica":
		return cliReplica(env.DataDir, deps.ComposeServices, env, out, rest)
	case "remove":
		keep := slices.Contains(rest, "--keep-secret")
		rest = slices.DeleteFunc(rest, func(a string) bool { return a == "--keep-secret" })
		if len(rest) != 1 || strings.HasPrefix(rest[0], "-") {
			return usageErr("remove takes one node")
		}
		gone, err := Remove(env.DataDir, rest[0])
		if err != nil {
			return mapNotWriter(env.DataDir, err)
		}
		fmt.Fprintf(out, "removed %s (%s); its certificate is refused from now on.\n", gone.Name, gone.ID)
		fmt.Fprint(out, removedKeeps(gone.Name))
		defer fmt.Fprintln(out, "Is that folder to go on alone, run `sitebin cluster leave` on that node: it takes away what is left of the cluster, its database replicas included.")
		rest := finishRemoval(ctx, env.DataDir, gone.Name, keep, waits.removal)
		if rest.Unconfirmed != "" {
			fmt.Fprintln(out, rest.Unconfirmed)
		}
		if rest.CA != "" {
			fmt.Fprintln(out, rest.CA)
		} else {
			fmt.Fprintln(out, "the cluster has a new CA key; join tokens made before this do not work any more.")
		}
		switch {
		case keep:
			fmt.Fprintln(out, "the instance secret stays as it is (--keep-secret): erase that folder.")
			return nil
		case rest.Secret != "":
			fmt.Fprintln(out, rest.Secret)
			return nil
		}
		fmt.Fprintln(out, "so this cluster gets a new instance secret: Sitebin on this node ends now and starts again with it, the other nodes follow, and everybody signs in again. Form webhooks are signed with other secrets from then on: their owners make new ones.")
		return nil
	case "leave":
		return cliLeave(ctx, version, env.DataDir, deps, out, rest)
	}
	return usageErr("unknown command %q", cmd)
}

// unreachedMembers names the other members this node has no contact with now:
// not heard from within PromotableContact, or not reached by its last poll.
// Every member needs a contact on record: one without an address is never
// polled, so nothing would tell that it is away.
func unreachedMembers(dataDir string) ([]string, error) {
	id, err := LoadIdentity(dataDir)
	if err != nil {
		return nil, err
	}
	st, err := NewStateStore(dataDir).Current()
	if err != nil {
		return nil, err
	}
	p, err := LoadPeers(dataDir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range st.Nodes {
		if e.ID == id.NodeID {
			continue
		}
		var s PeerStatus
		if i := slices.IndexFunc(p.Peers, func(s PeerStatus) bool { return s.NodeID == e.ID }); i >= 0 {
			s = p.Peers[i]
		}
		heard := s.LastReached
		if s.LastPolledUs.After(heard) {
			heard = s.LastPolledUs
		}
		if time.Since(heard) > PromotableContact || s.LastErrorAt.After(s.LastReached) {
			out = append(out, e.Name)
		}
	}
	return out, nil
}

// override answers the given variables from m and every other from getenv.
func override(getenv func(string) string, m map[string]string) func(string) string {
	return func(k string) string {
		if v, ok := m[k]; ok {
			return v
		}
		return getenv(k)
	}
}

func cliInit(version, dataDir string, getenv func(string) string, out io.Writer, args []string) error {
	var name, address string
	rest, err := parseFlags("init", args, func(fs *flag.FlagSet) {
		fs.StringVar(&name, "name", "", "")
		fs.StringVar(&address, "address", "", "")
	})
	if err != nil {
		return err
	}
	if len(rest) != 0 {
		return usageErr("init takes no arguments")
	}
	ov := map[string]string{}
	if name != "" {
		ov["SITEBIN_CLUSTER_NAME"] = name
	}
	if address != "" {
		ov["SITEBIN_CLUSTER_ADDRESS"] = address
	}
	cfg, err := LoadConfig(override(getenv, ov))
	if err != nil {
		return err
	}
	if cfg.Address == "" {
		return errors.New("no cluster address: give --address HOST:PORT or set SITEBIN_CLUSTER_ADDRESS (where the other nodes reach this one)")
	}
	st, err := Init(dataDir, InitOptions{Name: cfg.Name, Address: cfg.Address, Version: version, Now: time.Now()})
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "cluster %s is on: this node %s (%s) is its writer, epoch %d.\n", st.ClusterID, cfg.Name, st.Writer, st.Epoch)
	fmt.Fprintf(out, "Restart sitebin to open the cluster listener on %s.\n", cfg.Listen)
	return nil
}

func cliToken(dataDir string, out io.Writer) error {
	// No cluster.json: there is no cluster to join, and the node lock would
	// create cluster/ on a plain instance. Asked before it.
	if _, err := os.Stat(abs(dataDir, StateFile)); errors.Is(err, os.ErrNotExist) {
		return ErrNoCluster
	} else if err != nil {
		return err
	}
	tok, expires, err := CreateToken(dataDir, time.Now())
	if err != nil {
		return mapNoCluster(mapNotWriter(dataDir, err))
	}
	addr := "<this node's address>"
	if id, err := LoadIdentity(dataDir); err == nil {
		if st, err := NewStateStore(dataDir).Current(); err == nil {
			if e, ok := st.Node(id.NodeID); ok && e.Address != "" {
				addr = e.Address
			}
		}
	}
	fmt.Fprintf(out, "Join token (valid until %s, usable once):\n%s\n", expires.UTC().Format(time.RFC3339), tok)
	fmt.Fprintf(out, "Start the new node with an empty data folder and SITEBIN_CLUSTER_JOIN=%s SITEBIN_CLUSTER_JOIN_TOKEN=%s, or run: sitebin cluster join %s %s\n", addr, tok, addr, tok)
	return nil
}

func cliJoin(ctx context.Context, version, dataDir string, getenv func(string) string, out io.Writer, args []string) error {
	if len(args) < 1 || len(args) > 2 {
		return usageErr("join takes the writer's HOST:PORT and optionally a token")
	}
	if err := ValidAddress(args[0]); err != nil {
		return fmt.Errorf("the writer address: %w", err)
	}
	ov := map[string]string{"SITEBIN_CLUSTER_JOIN": args[0]}
	if len(args) == 2 {
		ov["SITEBIN_CLUSTER_JOIN_TOKEN"] = args[1]
		ov["SITEBIN_CLUSTER_JOIN_TOKEN_FILE"] = ""
	}
	cfg, err := LoadConfig(override(getenv, ov))
	if err != nil {
		return err
	}
	if cfg.JoinToken == "" {
		return errors.New("no join token: give it as the second argument, or set SITEBIN_CLUSTER_JOIN_TOKEN or SITEBIN_CLUSTER_JOIN_TOKEN_FILE")
	}
	st, err := Join(ctx, dataDir, cfg, version)
	if err != nil {
		return err
	}
	e, _ := st.Find(cfg.Name)
	fmt.Fprintf(out, "joined cluster %s as %s (%s); its serving switch is off.\n", st.ClusterID, cfg.Name, e.ID)
	fmt.Fprintf(out, "Start sitebin on this node. On the writer, switch it on with: sitebin cluster serve on %s\n", cfg.Name)
	return nil
}

func cliServe(dataDir string, out io.Writer, args []string) error {
	if len(args) != 2 || (args[0] != "on" && args[0] != "off") {
		return usageErr("serve takes on or off, and a node")
	}
	on := args[0] == "on"
	id, err := LoadIdentity(dataDir)
	if err != nil {
		return mapNoCluster(err)
	}
	next, target, err := SetServing(dataDir, id.NodeID, args[1], on)
	if err != nil {
		return mapNoCluster(mapNotWriter(dataDir, err))
	}
	state := "off"
	if on {
		state = "on"
	}
	fmt.Fprintf(out, "serving switch of %s is now %s.\n", target.Name, state)
	for _, e := range next.Nodes {
		if e.Serving {
			return nil
		}
	}
	fmt.Fprintln(out, "warning: no node of this cluster has its serving switch on")
	return nil
}

// SetServing switches the serving of the member nameOrID (a name or an id)
// on or off, on the node self of the folder dataDir: the state's Update,
// shared by the CLI's serve and the console. It refuses as Update does: on a
// follower (ErrNotWriter), during a switchover (ErrHandover), and for a
// member the state does not list (ErrUnknownNode). It answers the new state
// and the member as it stands in it.
func SetServing(dataDir, self, nameOrID string, on bool) (State, NodeEntry, error) {
	var target NodeEntry
	next, err := NewStateStore(dataDir).Update(self, func(s *State) error {
		e, ok := s.Find(nameOrID)
		if !ok {
			return ErrUnknownNode
		}
		for i := range s.Nodes {
			if s.Nodes[i].ID == e.ID {
				s.Nodes[i].Serving = on
				target = s.Nodes[i]
			}
		}
		return nil
	})
	if err != nil {
		return State{}, NodeEntry{}, err
	}
	return next, target, nil
}

func cliLeave(ctx context.Context, version, dataDir string, deps CommandDeps, out io.Writer, args []string) error {
	lo := LeaveOptions{RemoveReplicas: deps.RemoveReplicas}
	rest, err := parseFlags("leave", args, func(fs *flag.FlagSet) {
		fs.BoolVar(&lo.Force, "force", false, "")
		fs.BoolVar(&lo.DeleteCopies, "delete-copies", false, "")
	})
	if err != nil {
		return err
	}
	if len(rest) != 0 {
		return usageErr("leave takes no arguments")
	}
	res, err := Leave(ctx, dataDir, Options{Version: version}, lo)
	if err != nil {
		return err
	}
	if res.ReplicasLeft != nil {
		filter := "--filter label=io.sitebin.replica=true --filter label=io.sitebin.node=" + res.Node
		why := "the servers of this node's database replicas could not all be removed: " + res.ReplicasLeft.Error()
		if errors.Is(res.ReplicasLeft, ErrContainersOff) {
			why = res.ReplicasLeft.Error()
		}
		fmt.Fprintf(out, "%s\nnobody uses them any more; remove them with\n  docker rm -f $(docker ps -aq %s)\n  docker network prune -f %s\n",
			why, filter, filter)
	}
	if res.Unkept != nil {
		fmt.Fprintf(out, "warning: which databases are not in this folder could not all be told, or their places not kept, so a project may start here with an empty one: %s\n", oneLine(res.Unkept.Error()))
	}
	if res.ClusterOff {
		fmt.Fprintln(out, "cluster mode is off; this instance runs on its own again. The running node closes the cluster listener by itself.")
		if lacks := lacksDatabases(res.NotHere); lacks != "" {
			fmt.Fprintln(out, lacks)
		}
		return nil
	}
	m, err := ReadLeft(dataDir)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "this node left cluster %s. %s\n", m.ClusterID, leftAdvice(dataDir))
	return nil
}

func cliStatus(dataDir string, read ComposeServices, out io.Writer, args []string) error {
	var asJSON bool
	rest, err := parseFlags("status", args, func(fs *flag.FlagSet) { fs.BoolVar(&asJSON, "json", false, "") })
	if err != nil {
		return err
	}
	if len(rest) != 0 {
		return usageErr("status takes no arguments")
	}
	rep, err := Status(dataDir, read)
	if err != nil {
		return mapNoCluster(err)
	}
	if asJSON {
		b, err := json.MarshalIndent(rep, "", "  ")
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "%s\n", b)
		return nil
	}
	return printStatus(out, rep, time.Now())
}

// printStatus writes rep as the status table at now: a row per member, the
// reasons of every node that is not promotable, the switchover, the wait
// and the set-asides. Text a peer reported goes through oneLine.
func printStatus(out io.Writer, rep StatusReport, now time.Time) error {
	names := map[string]string{}
	for _, n := range rep.Nodes {
		names[n.ID] = n.Name
	}
	nameOf := func(id string) string {
		if n, ok := names[id]; ok {
			return n
		}
		return id
	}
	role := rep.Role
	if rep.Pending {
		role = "pending"
	}
	fmt.Fprintf(out, "cluster %s  epoch %d  revision %d\n", rep.ClusterID, rep.Epoch, rep.Revision)
	fmt.Fprintf(out, "this node: %s (%s)\n\n", nameOf(rep.Self), role)
	// currency is what a node last said of itself: this node's last round,
	// or a member's last report.
	currency := func(n NodeStatus) *Currency {
		if n.ID == rep.Self {
			return rep.SelfCurrency
		}
		return n.Contact.Currency
	}
	tw := tabwriter.NewWriter(out, 0, 8, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tROLE\tEPOCH\tSERVING\tROTATION\tBEHIND\tPROMOTABLE\tCONFIG\tVERSION\tCONTACT")
	for _, n := range rep.Nodes {
		role, epoch, contact, version := n.Role, "-", "this node", n.Version
		if n.ID == rep.Self {
			epoch = strconv.FormatUint(rep.Epoch, 10)
			if rep.Pending {
				role = "pending"
			}
		} else {
			if n.Contact.Epoch > 0 {
				epoch = strconv.FormatUint(n.Contact.Epoch, 10)
			}
			if n.Contact.Version != "" {
				version = n.Contact.Version
			}
			contact = contactText(n.Contact, now)
		}
		serving := "off"
		if n.Serving {
			serving = "on"
		}
		rotation, behind, promotable := "-", "-", "-"
		if c := currency(n); c != nil {
			rotation = "out"
			if c.InRotation {
				rotation = "in"
			}
			if c.Role != RoleWriter.String() {
				behind = strconv.Itoa(c.Behind)
				if c.Lag > 0 {
					behind += " (" + shortDuration(c.Lag.Round(time.Second)) + ")"
				}
				promotable = "no"
				if c.Promotable {
					promotable = "yes"
				}
			}
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", n.Name, role, epoch, serving, rotation, behind, promotable,
			configText(n), dash(oneLine(version)), contact)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	for _, n := range rep.Nodes {
		c := currency(n)
		if c == nil || c.Role == RoleWriter.String() || c.Promotable {
			continue
		}
		fmt.Fprintf(out, "\n%s is not promotable:\n", n.Name)
		for _, r := range c.Reasons {
			fmt.Fprintf(out, "  %s\n", oneLine(r))
		}
		if slices.ContainsFunc(c.Reasons, func(r string) bool { return strings.HasPrefix(r, replicaReason) }) {
			fmt.Fprintf(out, "  (on %s, %s)\n", n.Name, replicaWayOut)
		}
	}
	// Warnings cost nothing (a node is promotable with them), and --json and
	// the console show them too.
	warned := false
	for _, n := range rep.Nodes {
		c := currency(n)
		if c == nil {
			continue
		}
		for _, w := range c.Warnings {
			if !warned {
				fmt.Fprint(out, "\nwarnings:\n")
				warned = true
			}
			fmt.Fprintf(out, "  %s: %s\n", n.Name, oneLine(w))
		}
	}
	printDatabases(out, rep, currency)
	if h := rep.Handover; h != nil {
		if h.ID == "" {
			fmt.Fprintf(out, "\n%s\n", oneLine(h.Message))
		} else {
			fmt.Fprintf(out, "\nswitchover to %s, started %s: step %s at %d.%d\n", nameOf(h.Target), stampOrNever(h.Started), h.Step, h.Epoch, h.Seq)
			if h.Message != "" {
				fmt.Fprintf(out, "  %s\n", oneLine(h.Message))
			}
		}
	}
	if rep.Pending {
		fmt.Fprintf(out, "\npending since %s: this node waits to resume as the writer; run sitebin cluster resume once you are sure no other node was promoted\n",
			stampOrNever(rep.PendingSince))
	}
	type aside struct {
		node string
		s    SetAsideSummary
	}
	var asides []aside
	for _, s := range rep.SetAside {
		asides = append(asides, aside{nameOf(rep.Self), s})
	}
	for _, n := range rep.Nodes {
		if n.ID != rep.Self {
			for _, s := range n.Contact.SetAside {
				asides = append(asides, aside{n.Name, s})
			}
		}
	}
	if len(asides) > 0 {
		fmt.Fprintf(out, "\nset aside (kept %d days):\n", int(divergedKeep/(24*time.Hour)))
		for _, a := range asides {
			fmt.Fprintf(out, "  %s: %s/%s: epoch %d after %d, %d units, %s\n", a.node, DivergedDir, oneLine(a.s.Dir),
				a.s.Epoch, a.s.AfterSeq, a.s.Units, stampOrNever(a.s.At))
		}
	}
	if len(rep.Held) > 0 {
		fmt.Fprint(out, "\nheld back from the other nodes, because the database is not known to be complete in the site's files here:\n")
		for _, h := range rep.Held {
			fmt.Fprintf(out, "  %s: %s", oneLine(h.name()), oneLine(h.why()))
			if h.Error != "" {
				fmt.Fprintf(out, ": %s", oneLine(h.Error))
			}
			if !h.Since.IsZero() {
				fmt.Fprintf(out, " (since %s)", stampOrNever(h.Since))
			}
			if h.Files > 0 {
				fmt.Fprintf(out, "; the folder has %s%s", content{files: h.Files, bytes: h.Bytes}.count(), lastWritten(h.Written))
			}
			for _, c := range h.Copies {
				fmt.Fprintf(out, "; beside it lies %s, %s%s", oneLine(c.Name), store.HumanBytes(c.Bytes), lastWritten(c.Written))
			}
			fmt.Fprintln(out)
		}
		sayWaysOut(out, rep.Held)
	}
	if rep.HeldError != "" {
		fmt.Fprintf(out, "\nwhich sites are held back from the other nodes cannot be told: %s\n", oneLine(rep.HeldError))
	}
	if len(rep.Copies) > 0 {
		fmt.Fprint(out, "\ncopies of databases that are out of use:\n")
		for _, c := range rep.Copies {
			fmt.Fprintf(out, "  %s\n", c.line(now))
		}
		// It takes kept copies only.
		if slices.ContainsFunc(rep.Copies, func(c KeptCopy) bool { return !c.RecordOnly }) {
			if rep.Role == "writer" {
				fmt.Fprintln(out, "sitebin cluster replica use <site> <copy> starts the database from one")
			}
			fmt.Fprintln(out, "sitebin cluster replica forget <site> <copy> deletes one now")
		}
	}
	if len(rep.Uses) > 0 {
		fmt.Fprint(out, "\ndatabases that were to start from a copy that is out of use:\n")
		for _, u := range rep.Uses {
			fmt.Fprintf(out, "  %s\n", u.line())
		}
	}
	if rep.UsesError != "" {
		fmt.Fprintf(out, "\nwhich databases are to start from a copy that is out of use cannot all be told: %s\n", oneLine(rep.UsesError))
	}
	for _, name := range rep.UnknownCopies {
		fmt.Fprintf(out, "\n%s: Sitebin does not know this name, and does not delete it\n", name)
	}
	if rep.CopiesError != "" {
		fmt.Fprintf(out, "\nwhich copies of databases are out of use cannot all be told: %s\n", oneLine(rep.CopiesError))
	}
	if rep.PeersUpdatedAt.IsZero() || now.Sub(rep.PeersUpdatedAt) > PeersStaleAfter {
		fmt.Fprintf(out, "\ncontact data is from %s: the sitebin server on this node is not running or not polling\n", stampOrNever(rep.PeersUpdatedAt))
	}
	if rep.ListenError != "" {
		fmt.Fprintf(out, "\ncluster listener not open: %s\n", rep.ListenError)
	}
	return nil
}

// configText is the CONFIG column: same, the groups in which the node
// differs from the writer, or unknown.
func configText(n NodeStatus) string {
	switch {
	case n.Role == "writer" || n.ConfigKnown && len(n.ConfigDiffers) == 0:
		return "same"
	case !n.ConfigKnown:
		return "unknown"
	}
	return strings.Join(n.ConfigDiffers, ",")
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// contactText says in words how this node last heard from a peer.
func contactText(p PeerStatus, now time.Time) string {
	secs := func(t time.Time) int {
		d := int(now.Sub(t).Seconds())
		if d < 0 {
			d = 0
		}
		return d
	}
	if p.Refused {
		return "refuses us (not a member)"
	}
	latest := p.LastReached
	if p.LastPolledUs.After(latest) {
		latest = p.LastPolledUs
	}
	if p.LastError != "" && p.LastErrorAt.After(latest) {
		return fmt.Sprintf("unreachable since %s: %s", p.LastErrorAt.UTC().Format(time.RFC3339), oneLine(p.LastError))
	}
	switch {
	case latest.IsZero():
		return "no contact yet"
	case p.LastReached.Equal(latest):
		return fmt.Sprintf("reached %ds ago", secs(latest))
	default:
		return fmt.Sprintf("polls us, last %ds ago", secs(latest))
	}
}

// sayWaysOut says what ends each hold, the way that can lose a database last.
func sayWaysOut(out io.Writer, held []HeldSite) {
	var broken []string // forget refuses these sites
	for _, h := range held {
		if h.Folder == "" && h.Reason == dbreplica.ReasonUnreadable {
			broken = append(broken, h.Site)
		}
	}
	say := func(format string, is func(HeldSite) bool) {
		var names []string
		for _, h := range held {
			if is(h) && !slices.Contains(names, h.name()) {
				names = append(names, h.name())
			}
		}
		if len(names) > 0 {
			fmt.Fprintf(out, "- "+format+"\n", strings.Join(names, ", "))
		}
	}
	noCopy := func(h HeldSite) bool { return h.noCopy() && !slices.Contains(broken, h.Site) }
	const forget = "`sitebin cluster replica forget <site>` on this node lets "

	fmt.Fprintln(out, "a site is handed out when nothing of it is left in this list. What takes it off:")
	say("repair on this node first what cannot be read of %s.", func(h HeldSite) bool { return h.Folder == "" && h.Reason == dbreplica.ReasonUnreadable })
	say("moved into the site's files by itself: %s.", func(h HeldSite) bool { return h.Reason == dbreplica.ReasonTakingOver })
	say("with SITEBIN_CONTAINERS on, this node moves its complete replica into the site's files by itself: %s. Or "+forget+"the site start with what the folder has, and keeps the replica as a copy.",
		func(h HeldSite) bool {
			return h.Reason == dbreplica.ReasonContainersOff && !slices.Contains(broken, h.Site)
		})
	say("without containers: %s. With SITEBIN_CONTAINERS on, this node takes such a site off by itself. "+forget+"it go out at once. Either way it keeps the replica as a copy.",
		func(h HeldSite) bool { return h.Reason == dbreplica.ReasonNoContainerSite })
	say("taken off as soon as its folder has a file, whole or not: %s. So to put it back, copy all of it to another folder on the same disk, remove the empty one and then rename the copy, or stop Sitebin on this node meanwhile.",
		func(h HeldSite) bool { return noCopy(h) && !h.NeedsForget })
	say("repair its "+store.ComposeFile+" so that it names every database of the site: %s. It is then taken off if they were here when this node became the writer. If the file is right as it is and the site has no database, "+forget+"it start.",
		func(h HeldSite) bool { return h.Reason == dbreplica.ReasonUnknown })
	say("not taken off by itself, also not once its files are put back by hand: %s. After putting them back, run `sitebin cluster replica forget <site>` on this node.",
		func(h HeldSite) bool { return noCopy(h) && h.NeedsForget && h.Files == 0 })
	say("the folder of %s has files, and only you can tell whether they are the whole database. If they are, "+forget+"the site start from them.",
		func(h HeldSite) bool { return noCopy(h) && h.NeedsForget && h.Files > 0 && len(h.Copies) == 0 })
	say("this node has more than one copy of %s, and only you can tell which one counts: the one in the site's folder, or what lies beside it, in "+dbreplica.Dir+"/<site>/<folder>. "+
		forget+"the site start from the one in its folder, and keeps the others. `sitebin cluster replica use <site> <copy>` starts it from one whose name begins with kept-.",
		func(h HeldSite) bool { return noCopy(h) && h.NeedsForget && h.Files > 0 && len(h.Copies) > 0 })
	say("if no node has it any more, "+forget+"a site (%s) start without it.",
		func(h HeldSite) bool { return noCopy(h) && h.Files == 0 })
}

// oneLine keeps a peer-reported message from breaking the table.
// Non-printable characters (ESC, bidi controls) are dropped: peer- and
// TLS-supplied text must never put terminal escapes on the operator's console.
func oneLine(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		if !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, s)
	return strings.Join(strings.Fields(s), " ")
}

// mapNoCluster turns "there is no cluster.json" into ErrNoCluster for the
// operator.
func mapNoCluster(err error) error {
	if errors.Is(err, ErrNotMember) {
		return ErrNoCluster
	}
	return err
}

// notOnWriter is the refusal of a command meant for the writer, run on
// another node: it names the writer, and is ErrNotWriter for errors.Is.
type notOnWriter struct{ writer string }

func (e notOnWriter) Error() string { return "run this on the writer, " + e.writer }
func (e notOnWriter) Unwrap() error { return ErrNotWriter }

// onWriter is the refusal of a command meant for the writer, run on another
// node of st: "run this on the writer, <name>", or ErrNotWriter itself when
// st does not list its writer (a valid state always does).
func onWriter(st State) error {
	if w, ok := st.Node(st.Writer); ok {
		return notOnWriter{w.Name}
	}
	return ErrNotWriter
}

// mapNotWriter turns ErrNotWriter from a change of the state into onWriter's
// refusal, from the node's current state. Any other error, and ErrNotWriter
// when the state cannot be read, is answered as it is.
func mapNotWriter(dataDir string, err error) error {
	if !errors.Is(err, ErrNotWriter) {
		return err
	}
	st, cerr := NewStateStore(dataDir).Current()
	if cerr != nil {
		return err
	}
	return onWriter(st)
}

// readLine reads one line from r; "" for none.
func readLine(r io.Reader) string {
	if r == nil {
		return ""
	}
	s, _ := bufio.NewReader(r).ReadString('\n')
	return strings.TrimRight(s, "\r\n")
}

// stampOrNever writes t as RFC 3339, or "never".
func stampOrNever(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	return t.UTC().Format(time.RFC3339)
}

// peersFresh reports whether peers.json was written within PeersStaleAfter
// of now: the server on the node runs and polls.
func peersFresh(dataDir string, now time.Time) (bool, error) {
	p, err := LoadPeers(dataDir)
	if err != nil {
		return false, err
	}
	return !p.UpdatedAt.IsZero() && now.Sub(p.UpdatedAt) <= PeersStaleAfter, nil
}
