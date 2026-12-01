//go:build ee

package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/ittrail/sitebin.io/internal/ext"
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
  role                        print writer, follower or none
  serve on|off <node>         switch a node's serving (on the writer)
  remove <node>               remove a node; its certificate is refused from now on (on the writer)
  leave [--force]             leave the cluster (--force: without asking the writer)`

// Command is the `sitebin cluster` group. version is the binary's own, reported
// to the cluster by a joining or leaving node.
//
// Secrets: only `token` prints a token, and no command prints a key or PEM.
func Command(version string) ext.Command {
	return ext.Command{
		Usage: Usage,
		Run: func(ctx context.Context, env ext.CommandEnv, args []string) error {
			return dispatch(ctx, version, env, args)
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

func dispatch(ctx context.Context, version string, env ext.CommandEnv, args []string) error {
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
		return cliStatus(env.DataDir, out, rest)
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
	case "remove":
		if len(rest) != 1 {
			return usageErr("remove takes one node")
		}
		gone, err := Remove(env.DataDir, rest[0])
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "removed %s (%s); its certificate is refused from now on.\n", gone.Name, gone.ID)
		return nil
	case "leave":
		return cliLeave(ctx, version, env.DataDir, out, rest)
	}
	return usageErr("unknown command %q", cmd)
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
		return mapNoCluster(err)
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
	var target NodeEntry
	next, err := NewStateStore(dataDir).Update(id.NodeID, func(s *State) error {
		e, ok := s.Find(args[1])
		if !ok {
			return ErrUnknownNode
		}
		target = e
		for i := range s.Nodes {
			if s.Nodes[i].ID == e.ID {
				s.Nodes[i].Serving = on
			}
		}
		return nil
	})
	if errors.Is(err, ErrNotWriter) {
		if st, cerr := NewStateStore(dataDir).Current(); cerr == nil {
			if w, ok := st.Node(st.Writer); ok {
				return fmt.Errorf("run this on the writer, %s", w.Name)
			}
		}
	}
	if err != nil {
		return mapNoCluster(err)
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

func cliLeave(ctx context.Context, version, dataDir string, out io.Writer, args []string) error {
	var force bool
	rest, err := parseFlags("leave", args, func(fs *flag.FlagSet) { fs.BoolVar(&force, "force", false, "") })
	if err != nil {
		return err
	}
	if len(rest) != 0 {
		return usageErr("leave takes no arguments")
	}
	clusterID := ""
	if st, err := NewStateStore(dataDir).Current(); err == nil {
		clusterID = st.ClusterID
	}
	res, err := Leave(ctx, dataDir, Options{Version: version}, LeaveOptions{Force: force})
	if err != nil {
		return err
	}
	if res.ClusterOff {
		fmt.Fprintln(out, "cluster mode is off; this instance runs on its own again. The running node closes the cluster listener by itself.")
		return nil
	}
	fmt.Fprintf(out, "this node left cluster %s. %s\n", clusterID, leftAdvice(dataDir))
	return nil
}

func cliStatus(dataDir string, out io.Writer, args []string) error {
	var asJSON bool
	rest, err := parseFlags("status", args, func(fs *flag.FlagSet) { fs.BoolVar(&asJSON, "json", false, "") })
	if err != nil {
		return err
	}
	if len(rest) != 0 {
		return usageErr("status takes no arguments")
	}
	rep, err := Status(dataDir)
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
	now := time.Now()
	selfName := ""
	for _, n := range rep.Nodes {
		if n.ID == rep.Self {
			selfName = n.Name
		}
	}
	fmt.Fprintf(out, "cluster %s  epoch %d  revision %d\n", rep.ClusterID, rep.Epoch, rep.Revision)
	fmt.Fprintf(out, "this node: %s (%s)\n\n", selfName, rep.Role)
	tw := tabwriter.NewWriter(out, 0, 8, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tROLE\tSERVING\tADDRESS\tVERSION\tCONTACT")
	for _, n := range rep.Nodes {
		contact := "this node"
		if n.ID != rep.Self {
			contact = contactText(n.Contact, now)
		}
		serving := "off"
		if n.Serving {
			serving = "on"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", n.Name, n.Role, serving, dash(n.Address), dash(n.Version), contact)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if rep.PeersUpdatedAt.IsZero() || now.Sub(rep.PeersUpdatedAt) > PeersStaleAfter {
		from := "never"
		if !rep.PeersUpdatedAt.IsZero() {
			from = rep.PeersUpdatedAt.UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(out, "\ncontact data is from %s: the sitebin server on this node is not running or not polling\n", from)
	}
	if rep.ListenError != "" {
		fmt.Fprintf(out, "\ncluster listener not open: %s\n", rep.ListenError)
	}
	return nil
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
