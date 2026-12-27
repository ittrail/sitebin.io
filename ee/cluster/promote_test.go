//go:build ee

package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/ee/cluster/pki"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/ee/containers"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

// fixture is a cluster's folders, none of them running: the writer
// names[0] and the members names[1:], each listed with an address, serving,
// at version 1.2.3, every folder holding the writer's final state. The
// cluster id is idC, so fingerprints are made with it, as Boot makes them.
type fixture struct {
	names   []string
	dir, id map[string]string
}

func newFixture(t *testing.T, names ...string) fixture {
	t.Helper()
	f := fixture{names: names, dir: map[string]string{}, id: map[string]string{}}
	wdir := t.TempDir()
	if err := writeDurable(abs(wdir, IDFile), []byte(idC+"\n")); err != nil {
		t.Fatal(err)
	}
	st, err := Init(wdir, InitOptions{Name: names[0], Address: "127.0.0.1:7001", Version: "1.2.3", Now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	f.dir[names[0]], f.id[names[0]] = wdir, st.Writer
	w := &testNode{dir: wdir}
	for i, name := range names[1:] {
		dir, id := provision(t, w, name)
		addr := fmt.Sprintf("127.0.0.1:%d", 7002+i)
		if _, err := NewStateStore(wdir).Update(st.Writer, func(s *State) error {
			s.Nodes = append(s.Nodes, NodeEntry{ID: id.NodeID, Name: name, Address: addr, Serving: true,
				Fingerprint: pki.Fingerprint(id.Cert), JoinedAt: time.Now(), Version: "1.2.3"})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		f.dir[name], f.id[name] = dir, id.NodeID
	}
	f.share(t)
	return f
}

// share copies the writer's state to every other folder.
func (f fixture) share(t *testing.T) {
	t.Helper()
	b, err := os.ReadFile(abs(f.dir[f.names[0]], StateFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range f.names[1:] {
		if err := writeDurable(abs(f.dir[name], StateFile), b); err != nil {
			t.Fatal(err)
		}
	}
}

// edit changes the state of every folder alike.
func (f fixture) edit(t *testing.T, fn func(*State)) {
	t.Helper()
	rewriteState(t, f.dir[f.names[0]], fn)
	f.share(t)
}

func writePeers(t *testing.T, dir string, p Peers) {
	t.Helper()
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeDurable(abs(dir, PeersFile), b); err != nil {
		t.Fatal(err)
	}
}

func writeAppliedAt(t *testing.T, dir string, epoch, seq uint64) {
	t.Helper()
	if err := repl.WriteApplied(dir, journal.Position{Epoch: epoch, Seq: seq}); err != nil {
		t.Fatal(err)
	}
}

// The configuration fingerprints of the fixtures: the same everywhere, and
// one whose mail settings differ.
func fpSame() Fingerprint { return ConfigFingerprint(idC, envOf(nil), os.ReadFile) }
func fpMail() Fingerprint {
	return ConfigFingerprint(idC, envOf(map[string]string{"SITEBIN_SMTP_HOST": "mail.example"}), os.ReadFile)
}

// promotePeers is node-t's peers.json in a fixture node-w, node-t, node-f at
// now, as a running node-t writes it two minutes after node-w went silent:
// node-w reported version 1.2.3 and the same configuration; node-f is at
// 1.20.
func promotePeers(f fixture, now time.Time) Peers {
	silent := now.Add(-2 * time.Minute)
	return Peers{
		UpdatedAt: now.Add(-time.Second), Self: f.id["node-t"], Fingerprint: fpSame(),
		SelfCurrency: &Currency{Role: "follower", ServingCurrent: true, Head: 30, Applied: 30, AppliedEpoch: 1,
			LastContact: silent, Lag: 12 * time.Second},
		Peers: []PeerStatus{
			{NodeID: f.id["node-w"], LastReached: silent, LastPolledUs: silent.Add(-time.Second), Version: "1.2.3", Epoch: 1,
				LastError: "dial tcp: connection refused", LastErrorAt: now.Add(-5 * time.Second),
				Currency: &Currency{Role: "writer"}, Fingerprint: fpSame(), ReportedAt: silent},
			{NodeID: f.id["node-f"], LastReached: now.Add(-3 * time.Second), Version: "1.2.3", Epoch: 1,
				Currency: &Currency{Role: "follower", Applied: 20, AppliedEpoch: 1}, Fingerprint: fpSame(), ReportedAt: now.Add(-3 * time.Second)},
		},
	}
}

// promoteFixture is node-w, node-t and node-f with node-t's peers.json
// (promotePeers, edited by edit) and its applied position 1.30.
func promoteFixture(t *testing.T, now time.Time, edit func(*Peers)) fixture {
	t.Helper()
	f := newFixture(t, "node-w", "node-t", "node-f")
	p := promotePeers(f, now)
	if edit != nil {
		edit(&p)
	}
	writePeers(t, f.dir["node-t"], p)
	writeAppliedAt(t, f.dir["node-t"], 1, 30)
	return f
}

// cliRun is how a test runs the cluster command: the binary's version
// (1.2.3 unless set), the deps, the waits (short unless set), what stdin
// holds (in, else stdin) and where stdout goes (out, else the returned
// string).
type cliRun struct {
	version string
	deps    CommandDeps
	waits   cliWaits
	stdin   string
	in      io.Reader
	out     io.Writer
}

// shortWaits end a wait that nobody answers quickly; longWaits leave a fake
// server time.
var (
	shortWaits = cliWaits{switchMax: 600 * time.Millisecond, resumeMax: 600 * time.Millisecond, poll: 20 * time.Millisecond}
	longWaits  = cliWaits{switchMax: 30 * time.Second, resumeMax: 30 * time.Second, poll: 20 * time.Millisecond}
)

func (c cliRun) run(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	if c.version == "" {
		c.version = "1.2.3"
	}
	if c.waits == (cliWaits{}) {
		c.waits = shortWaits
	}
	var buf strings.Builder
	out := c.out
	if out == nil {
		out = &buf
	}
	in := c.in
	if in == nil {
		in = strings.NewReader(c.stdin)
	}
	err := command(c.version, c.deps, c.waits).Run(context.Background(), ext.CommandEnv{
		DataDir: dir, Getenv: func(string) string { return "" },
		Stdin: in, Stdout: out, Stderr: io.Discard,
	}, args)
	return buf.String(), err
}

// An emergency promotion while the writer still answers,
// by any of the three ways a node hears of it, is refused and names the
// planned switch; nothing is written.
func TestPromoteRefusesWhileTheWriterAnswers(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		edit func(p *Peers, at time.Time)
	}{
		{"answered a poll", func(p *Peers, at time.Time) { p.Peers[0].LastReached = at }},
		{"polled this node", func(p *Peers, at time.Time) { p.Peers[0].LastPolledUs = at }},
		{"answered the journal", func(p *Peers, at time.Time) { p.SelfCurrency.LastContact = at }},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			now := time.Now()
			f := promoteFixture(t, now, func(p *Peers) { c.edit(p, now.Add(-10*time.Second)) })
			dir := f.dir["node-t"]
			const want = "the writer node-w answered 10s ago: use sitebin cluster switch node-t on it"
			if _, err := planPromote(dir, CommandDeps{selfVersion: "1.2.3"}, now); err == nil || err.Error() != want {
				t.Fatalf("planPromote = %v, want %q", err, want)
			}
			// Exactly the contact limit is still an answer (the report as
			// fresh as that time).
			limit := now.Add(-10*time.Second + PromotableContact)
			p, err := LoadPeers(dir)
			if err != nil {
				t.Fatal(err)
			}
			p.UpdatedAt = limit
			writePeers(t, dir, p)
			if _, err := planPromote(dir, CommandDeps{selfVersion: "1.2.3"}, limit); err == nil ||
				!strings.HasPrefix(err.Error(), "the writer node-w answered 1m ago") {
				t.Fatalf("planPromote at the limit = %v", err)
			}
			before := treeSnapshot(t, dir)
			_, err = cliRun{}.run(t, dir, "promote", "--accept-loss", "--confirm", "node-w")
			if err == nil || !strings.HasPrefix(err.Error(), "the writer node-w answered 1") ||
				!strings.HasSuffix(err.Error(), "s ago: use sitebin cluster switch node-t on it") {
				t.Fatalf("promote = %v", err)
			}
			if after := treeSnapshot(t, dir); after != before {
				t.Fatalf("a refused promotion changed the folder:\nbefore:\n%s\nafter:\n%s", before, after)
			}
		})
	}
}

// Every refusal of the plan, with the CLI's, leaves the folder as it was.
// The server not running refuses: what peers.json says of the writer
// and the members may be old. A version that is none, or no release
// version, is unknown and refused with the one text.
func TestPlanPromoteRefuses(t *testing.T) {
	t.Parallel()
	const notRunning = "the sitebin server on this node is not running; start it, then promote"
	for _, c := range []struct {
		name      string
		on        string // the folder, node-t unless set
		deps      CommandDeps
		noVersion bool // no binary version: planPromote only, the CLI always has one
		edit      func(*Peers)
		state     func(*State)
		noPeers   bool
		noApplied bool
		want      string
	}{
		// Stale against the planning time (UpdatedAt is it), not the
		// clock: the fixture may take seconds under load.
		{name: "the server not running", edit: func(p *Peers) { p.UpdatedAt = p.UpdatedAt.Add(-PeersStaleAfter - time.Second) },
			want: notRunning},
		{name: "no report at all", noPeers: true, want: notRunning},
		{name: "an older version", edit: func(p *Peers) { p.Peers[0].Version = "1.2.4" },
			want: "version 1.2.3 is older than the writer's 1.2.4"},
		{name: "the binary older", deps: CommandDeps{selfVersion: "1.2.2"},
			want: "version 1.2.2 is older than the writer's 1.2.3"},
		{name: "a version unknown", deps: CommandDeps{selfVersion: "dev"},
			want: "version dev is older than the writer's 1.2.3"},
		{name: "no binary version", noVersion: true,
			want: "version unknown is older than the writer's 1.2.3"},
		{name: "the writer's version unknown", edit: func(p *Peers) { p.Peers[0].Version = "" },
			state: func(s *State) { s.Nodes[0].Version = "" },
			want:  "version 1.2.3 is older than the writer's unknown"},
		{name: "the writer's version no release", edit: func(p *Peers) { p.Peers[0].Version = "1.3.0-rc1" },
			want: "version 1.2.3 is older than the writer's 1.3.0-rc1"},
		{name: "another configuration", edit: func(p *Peers) { p.Peers[0].Fingerprint = fpMail() },
			want: "the configuration differs from the writer's: mail; make it the same on this node, then promote"},
		{name: "another configuration reported", edit: func(p *Peers) { p.SelfCurrency.ConfigDiffers = []string{"billing", "tiers"} },
			want: "the configuration differs from the writer's: billing, tiers; make it the same on this node, then promote"},
		{name: "a higher epoch reported", edit: func(p *Peers) { p.Peers[1].Epoch = 2 },
			want: "node-f reports epoch 2, higher than this node's 1: another node may be the writer already; see sitebin cluster status on node-f"},
		{name: "no applied position", noApplied: true,
			want: "this node has applied nothing from the writer (no cluster/node/applied.json): it holds no copy to promote"},
		{name: "this node the writer", on: "node-w",
			want: "this node is the writer already: there is nothing to promote"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			now := time.Now()
			f := promoteFixture(t, now, c.edit)
			if c.state != nil {
				f.edit(t, c.state)
			}
			on := c.on
			if on == "" {
				on = "node-t"
			}
			dir := f.dir[on]
			if c.noApplied {
				if err := os.Remove(abs(dir, "cluster/node/applied.json")); err != nil {
					t.Fatal(err)
				}
			}
			if c.noPeers {
				if err := os.Remove(abs(dir, PeersFile)); err != nil {
					t.Fatal(err)
				}
			}
			if c.deps.selfVersion == "" && !c.noVersion {
				c.deps.selfVersion = "1.2.3"
			}
			if _, err := planPromote(dir, c.deps, now); err == nil || err.Error() != c.want {
				t.Fatalf("planPromote = %v\nwant %q", err, c.want)
			}
			if c.noVersion {
				return
			}
			before := treeSnapshot(t, dir)
			if _, err := (cliRun{version: c.deps.selfVersion}).run(t, dir, "promote", "--accept-loss", "--confirm", "node-w"); err == nil || err.Error() != c.want {
				t.Fatalf("promote = %v\nwant %q", err, c.want)
			}
			if after := treeSnapshot(t, dir); after != before {
				t.Fatal("a refused promotion changed the folder")
			}
		})
	}
}

// A member whose report is ahead of this node is named, one behind is not;
// the deps' database sites are printed, asked of this node's folder.
func TestPromoteNamesHigherMembersAndDatabases(t *testing.T) {
	t.Parallel()
	now := time.Now()
	f := newFixture(t, "node-w", "node-t", "node-f", "node-g")
	p := promotePeers(f, now)
	p.Peers[1].Currency = &Currency{Role: "follower", Applied: 40, AppliedEpoch: 1}
	p.Peers = append(p.Peers, PeerStatus{NodeID: f.id["node-g"], LastReached: now.Add(-3 * time.Second), Epoch: 1, Version: "1.2.3",
		Currency: &Currency{Role: "follower", Applied: 20, AppliedEpoch: 1}, Fingerprint: fpSame()})
	writePeers(t, f.dir["node-t"], p)
	writeAppliedAt(t, f.dir["node-t"], 1, 30)
	var asked string
	deps := CommandDeps{selfVersion: "1.2.3", DatabaseSites: func(dataDir string) ([]string, error) {
		asked = dataDir
		return []string{"aaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbb"}, nil
	}}
	plan, err := planPromote(f.dir["node-t"], deps, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Higher) != 1 || plan.Higher[0].Name != "node-f" || plan.Higher[0].Contact.Fingerprint != nil {
		t.Fatalf("Higher = %+v, want node-f alone, without its fingerprint", plan.Higher)
	}
	if plan.Applied != (journal.Position{Epoch: 1, Seq: 30}) || plan.Writer.Name != "node-w" || plan.Lag != 12*time.Second ||
		!plan.LastContact.Equal(now.Add(-2*time.Minute)) || len(plan.Databases) != 2 || asked != f.dir["node-t"] {
		t.Fatalf("plan = %+v (asked %q)", plan, asked)
	}
	out, err := cliRun{deps: deps}.run(t, f.dir["node-t"], "promote", "--accept-loss", "--confirm", "node-x")
	if err == nil {
		t.Fatal("a wrong name promoted")
	}
	for _, want := range []string{
		"this node node-t holds the writer's changes up to 1.30.\n",
		"the writer node-w answered last at ",
		"its oldest change not applied is 12s old.\n",
		"node-f applied up to 1.40: consider promoting it instead\n",
		"these container sites start from a hot copy of their database: aaaaaaaaaaaaaaaaaaaaaaaaaa, bbbbbbbbbbbbbbbbbbbbbbbbbb; restore each from a backup if it matters\n",
		"whatever node-w wrote after 1.30 is lost here; node-w sets it aside when it comes back.\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "node-g applied") {
		t.Errorf("node-g, behind this node, is named:\n%s", out)
	}
	// A list that cannot be made is a warning, not a refusal.
	deps.DatabaseSites = func(string) ([]string, error) { return nil, errors.New("disk on fire") }
	out, _ = cliRun{deps: deps}.run(t, f.dir["node-t"], "promote", "--accept-loss", "--confirm", "node-x")
	if !strings.Contains(out, "warning: the container sites with a database cannot be listed: disk on fire; check them by hand.\n") {
		t.Errorf("no warning for the list:\n%s", out)
	}
}

// A node promoted in an emergency may lack a site, or hold an older copy of
// one. Its own report knows, and the operator hears it before the old writer's
// name is typed: the other nodes will drop what this one lacks.
func TestPromoteNamesWhatThisNodeLacks(t *testing.T) {
	t.Parallel()
	now := time.Now()
	const site = "site/aaaaaaaaaaaaaaaaaaaaaaaaaa cannot be applied: the writer is not ready to have it copied"
	const head = "this node may lack some of what node-w has, and the other nodes drop what the writer lacks:\n"
	for _, c := range []struct {
		name    string
		reasons []string
		want    string // "" for no word
	}{
		{"nothing", []string{"no contact with the writer for 2m0s; promotable cannot be known", "3 changes not applied", servingOff}, ""},
		{"a site", []string{"no contact with the writer for 2m0s; promotable cannot be known", site, "the last reconciliation is not clean"},
			head + "  " + site + "\n  the last reconciliation is not clean\n"},
		{"more units than are named", []string{site, "2 more units cannot be applied"},
			head + "  " + site + "\n  2 more units cannot be applied\n"},
		{"first copies on their way", []string{"7 changes not applied", "site/bbbbbbbbbbbbbbbbbbbbbbbbbb is not here yet", "2 more not here yet"},
			head + "  site/bbbbbbbbbbbbbbbbbbbbbbbbbb is not here yet\n  2 more not here yet\n"},
		{"started again since the writer went", []string{"not reconciled since the start", "no answer from the writer yet"},
			head + "  not reconciled since the start\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := promoteFixture(t, now, func(p *Peers) { p.SelfCurrency.Reasons = c.reasons })
			out, err := cliRun{}.run(t, f.dir["node-t"], "promote", "--accept-loss", "--confirm", "node-x")
			if err == nil {
				t.Fatal("a wrong name promoted")
			}
			if c.want == "" && strings.Contains(out, "may lack") || !strings.Contains(out, c.want) {
				t.Errorf("want %q in:\n%s", c.want, out)
			}
		})
	}
}

func TestPromoteNeedsTheOldWritersName(t *testing.T) {
	t.Parallel()
	now := time.Now()
	f := promoteFixture(t, now, nil)
	dir := f.dir["node-t"]

	if _, err := (cliRun{}).run(t, dir, "promote"); !errors.Is(err, ext.ErrUsage) || !strings.Contains(err.Error(), "--accept-loss") {
		t.Fatalf("promote without --accept-loss = %v, want a usage error naming it", err)
	}
	before := treeSnapshot(t, dir)
	for _, c := range []cliRun{{stdin: "node-x\n"}, {stdin: ""}} {
		out, err := c.run(t, dir, "promote", "--accept-loss")
		if err == nil || !strings.HasSuffix(err.Error(), " is not the writer's name (node-w): nothing changed") {
			t.Fatalf("a typed %q = %v", c.stdin, err)
		}
		if !strings.Contains(out, "typing its name confirms that node-w is down, or cut off from the distributor so that it takes no writes.\n"+
			"type the old writer's name (node-w) to promote this node: ") {
			t.Errorf("no prompt, or it does not say what the name confirms:\n%s", out)
		}
	}
	if _, err := (cliRun{}).run(t, dir, "promote", "--accept-loss", "--confirm", "node-x"); err == nil ||
		err.Error() != `"node-x" is not the writer's name (node-w): nothing changed` {
		t.Fatalf("a wrong --confirm = %v", err)
	}
	if after := treeSnapshot(t, dir); after != before {
		t.Fatal("a refused promotion changed the folder")
	}

	out, err := cliRun{}.run(t, dir, "promote", "--accept-loss", "--confirm", "node-w")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "type the old writer's name") {
		t.Errorf("--confirm still prompted:\n%s", out)
	}
	if !strings.HasSuffix(out, "this node is the writer of epoch 2; the running sitebin starts again as the writer by itself\n") {
		t.Errorf("out = %q", out)
	}
	st, err := NewStateStore(dir).Current()
	if err != nil {
		t.Fatal(err)
	}
	last := st.History[len(st.History)-1]
	if st.Epoch != 2 || st.Writer != f.id["node-t"] || last.Kind != KindPromote || last.FromEpoch != 1 || last.FromSeq != 30 {
		t.Fatalf("state epoch %d writer %s, last entry %+v", st.Epoch, st.Writer, last)
	}
	var pm promotedMarker
	if ok, err := readMarker(dir, PromotedFile, &pm); !ok || err != nil || pm.Epoch != 2 {
		t.Errorf("PromotedFile = %+v, %v, %v", pm, ok, err)
	}
	if ok, _ := fileExists(abs(dir, StartContainersFile)); !ok {
		t.Error("no StartContainersFile")
	}

	// The name typed at the prompt works the same, and so does the id.
	for _, byID := range []bool{false, true} {
		g := promoteFixture(t, now, nil)
		typed := "node-w\n"
		if byID {
			typed = g.id["node-w"] + "\r\n"
		}
		if _, err := (cliRun{stdin: typed}).run(t, g.dir["node-t"], "promote", "--accept-loss"); err != nil {
			t.Fatalf("typed %q: %v", typed, err)
		}
		if st, _ := NewStateStore(g.dir["node-t"]).Current(); st.Epoch != 2 || st.Writer != g.id["node-t"] {
			t.Fatalf("typed %q: epoch %d writer %s", typed, st.Epoch, st.Writer)
		}
	}
}

// answersWhileTyped is the operator's typing: while it waits for the name,
// the running server's round reaches the writer (its peers.json says so),
// and then the name comes.
type answersWhileTyped struct {
	t    *testing.T
	dir  string
	done bool
}

func (a *answersWhileTyped) Read(b []byte) (int, error) {
	if a.done {
		return 0, io.EOF
	}
	a.done = true
	p, err := LoadPeers(a.dir)
	if err != nil {
		a.t.Error(err)
	}
	p.UpdatedAt, p.Peers[0].LastReached = time.Now(), time.Now()
	writePeers(a.t, a.dir, p)
	return copy(b, "node-w\n"), nil
}

// The plan is made again once the name is typed. A writer that
// answered while the prompt waited is refused as before the prompt, and
// nothing changes.
func TestPromotePlansAgainOnceTheNameIsTyped(t *testing.T) {
	t.Parallel()
	f := promoteFixture(t, time.Now(), nil)
	dir := f.dir["node-t"]
	out, err := cliRun{in: &answersWhileTyped{t: t, dir: dir}}.run(t, dir, "promote", "--accept-loss")
	if !strings.Contains(out, "type the old writer's name (node-w) to promote this node: ") {
		t.Fatalf("no prompt:\n%s", out)
	}
	if err == nil || !strings.HasPrefix(err.Error(), "the writer node-w answered ") ||
		!strings.HasSuffix(err.Error(), " ago: use sitebin cluster switch node-t on it") {
		t.Fatalf("promote = %v", err)
	}
	if st, _ := NewStateStore(dir).Current(); st.Epoch != 1 || st.Writer != f.id["node-w"] {
		t.Fatalf("epoch %d writer %s after a refused promotion", st.Epoch, st.Writer)
	}
	for _, m := range []string{PromotedFile, StartContainersFile} {
		if ok, _ := fileExists(abs(dir, m)); ok {
			t.Errorf("%s written", m)
		}
	}
}

// A node that knows neither its own fingerprint nor the writer's
// (no report of them, no groups from the replication) promotes with a
// warning: after a restart with the writer gone, the writer's fingerprint
// is never known again, and a refusal would block every promotion.
func TestPromoteWarnsOfAnUnknownConfiguration(t *testing.T) {
	t.Parallel()
	for name, edit := range map[string]func(*Peers){
		"neither known":        func(p *Peers) { p.Fingerprint, p.Peers[0].Fingerprint = nil, nil },
		"the writer's unknown": func(p *Peers) { p.Peers[0].Fingerprint = nil },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := promoteFixture(t, time.Now(), edit)
			out, err := cliRun{}.run(t, f.dir["node-t"], "promote", "--accept-loss", "--confirm", "node-w")
			if err != nil {
				t.Fatalf("promote = %v\n%s", err, out)
			}
			if !strings.Contains(out, "warning: this node does not know node-w's configuration; compare the SITEBIN_* settings by hand.\n") {
				t.Errorf("no warning:\n%s", out)
			}
			if st, _ := NewStateStore(f.dir["node-t"]).Current(); st.Epoch != 2 || st.Writer != f.id["node-t"] {
				t.Fatalf("epoch %d writer %s", st.Epoch, st.Writer)
			}
		})
	}
	// Both known and the same: no warning.
	f := promoteFixture(t, time.Now(), nil)
	out, err := cliRun{}.run(t, f.dir["node-t"], "promote", "--accept-loss", "--confirm", "node-w")
	if err != nil || strings.Contains(out, "does not know") {
		t.Fatalf("promote = %v\n%s", err, out)
	}
}

// The commands and the start say the same: what 1.2.0 may have overtaken does not
// start by itself.
func TestPromoteAfterAnOlderVersion(t *testing.T) {
	t.Parallel()
	for name, databases := range map[string]bool{"not gone over yet": false, "gone over": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := promoteFixture(t, time.Now(), func(p *Peers) { p.Databases = databases })
			dir := f.dir["node-t"]
			replica, copied, missing := mysqlSite(t, dir), mysqlSite(t, dir), mysqlSite(t, dir)
			static := mysqlSite(t, dir, func(m *store.Meta) { m.Mode = store.ModeViewer })
			withOldReplica(t, dir, replica, "newer")
			withOldReplica(t, dir, static, "of a site that has nothing to start now")
			putFile(t, inSite(dir, copied, "db", "mysql.ibd"), "x")
			before := treeSnapshot(t, dir)
			deps := CommandDeps{ComposeServices: containers.ComposeServices, DatabaseSites: func(string) ([]string, error) {
				return []string{replica, copied, missing}, nil
			}}
			out, err := cliRun{deps: deps}.run(t, dir, "promote", "--accept-loss", "--confirm", "nobody")
			if err == nil {
				t.Fatalf("promoted for nobody:\n%s", out)
			}
			if !strings.Contains(out, "these databases do not start here") {
				t.Fatalf("promote = %v, and says:\n%s", err, out)
			}
			if after := treeSnapshot(t, dir); after != before {
				t.Errorf("a refused promotion changed the folder")
			}
			line := func(begins string) string {
				for l := range strings.Lines(out) {
					if strings.HasPrefix(l, begins) {
						return l
					}
				}
				return ""
			}
			not, hot := line("these databases do not start here"), line("these container sites start from a hot copy")
			for site, starts := range map[string]bool{copied: true, missing: false} {
				if strings.Contains(not, site+"/db") == starts || strings.Contains(hot, site) != starts {
					t.Errorf("starts = %v, but promote says:\n%s%s", starts, not, hot)
				}
			}
			// A replica that counts is no hot copy.
			from := line("these databases start from this node's replica")
			if strings.Contains(not, replica+"/db") == databases || strings.Contains(from, replica+"/db") != databases || strings.Contains(hot, replica) {
				t.Errorf("the replica counts = %v, but promote says:\n%s%s%s", databases, not, from, hot)
			}
			if databases && strings.Contains(not+hot, static) {
				t.Errorf("promote says of a site without containers:\n%s%s", not, hot)
			}
		})
	}
}

// A follower whose copy lost its sites is no copy to promote.
func TestPromoteRefusesACopyWithoutItsSites(t *testing.T) {
	t.Parallel()
	now := time.Now()
	f := promoteFixture(t, now, nil)
	dir := f.dir["node-t"]
	back := loseSites(t, dir)
	before := treeSnapshot(t, dir)
	if _, err := (cliRun{}).run(t, dir, "promote", "--accept-loss", "--confirm", "node-w"); !errors.Is(err, store.ErrSitesLost) {
		t.Fatalf("promote = %v, want ErrSitesLost", err)
	}
	if after := treeSnapshot(t, dir); after != before {
		t.Error("a refused promotion changed the folder")
	}
	back()
	if _, err := planPromote(dir, CommandDeps{selfVersion: "1.2.3"}, now); err != nil {
		t.Errorf("with the sites back: planPromote = %v", err)
	}
}
