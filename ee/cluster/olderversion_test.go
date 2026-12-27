//go:build ee

package cluster

import (
	"encoding/json"
	"errors"
	"go/build/constraint"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/ee/containers"
	"github.com/ittrail/sitebin.io/internal/store"
)

// The structs of 1.2.0 behind peers.json, as they are in its tag. It writes the
// file from them after each poll round, whatever was in it.
type (
	peers120 struct {
		UpdatedAt    time.Time         `json:"updated_at"`
		Self         string            `json:"self"`
		SelfCurrency *currency120      `json:"self_currency,omitempty"`
		Fingerprint  map[string]string `json:"fingerprint,omitempty"`
		ListenError  string            `json:"listen_error,omitempty"`
		Peers        []peerStatus120   `json:"peers"`

		Run      string `json:"run,omitempty"`
		Starting bool   `json:"starting,omitempty"`
	}
	peerStatus120 struct {
		NodeID       string    `json:"node_id"`
		LastReached  time.Time `json:"last_reached,omitempty"`
		LastPolledUs time.Time `json:"last_polled_us,omitempty"`
		LastError    string    `json:"last_error,omitempty"`
		LastErrorAt  time.Time `json:"last_error_at,omitempty"`
		Refused      bool      `json:"refused,omitempty"`
		Version      string    `json:"version,omitempty"`
		Epoch        uint64    `json:"epoch,omitempty"`
		Revision     uint64    `json:"revision,omitempty"`

		Currency    *currency120      `json:"currency,omitempty"`
		Fingerprint map[string]string `json:"fingerprint,omitempty"`
		Unreachable []string          `json:"unreachable,omitempty"`
		SetAside    []setAside120     `json:"set_aside,omitempty"`
		UID         *int              `json:"uid,omitempty"`
		GID         *int              `json:"gid,omitempty"`
		Ready       bool              `json:"ready,omitempty"`
		ReportedAt  time.Time         `json:"reported_at,omitzero"`
	}
	currency120 struct {
		Role           string        `json:"role"`
		ServingCurrent bool          `json:"serving_current"`
		Promotable     bool          `json:"promotable"`
		InRotation     bool          `json:"in_rotation"`
		Reasons        []string      `json:"reasons,omitempty"`
		Head           uint64        `json:"head"`
		Applied        uint64        `json:"applied"`
		AppliedEpoch   uint64        `json:"applied_epoch"`
		Behind         int           `json:"behind"`
		Lag            time.Duration `json:"lag"`
		LastContact    time.Time     `json:"last_contact,omitzero"`
		Warnings       []string      `json:"warnings,omitempty"`
		ConfigDiffers  []string      `json:"config_differs,omitempty"`
	}
	setAside120 struct {
		Dir      string    `json:"dir"`
		Epoch    uint64    `json:"epoch"`
		AfterSeq uint64    `json:"after_seq"`
		Units    int       `json:"units"`
		Why      []string  `json:"why,omitempty"`
		At       time.Time `json:"at"`
	}
)

// ran120 leaves dir's peers.json as 1.2.0 does that ran there for a round.
func ran120(t *testing.T, dir string) {
	t.Helper()
	id, err := LoadIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	b, err := json.MarshalIndent(peers120{
		UpdatedAt: now, Self: id.NodeID, SelfCurrency: &currency120{Role: "follower", Applied: 7, AppliedEpoch: 1, LastContact: now},
		Fingerprint: fpSame(), Run: "abcdefghijklmnopqrstuvwx22",
		Peers: []peerStatus120{{NodeID: "bbcdefghijklmnopqrstuvwx22", LastReached: now, Version: "1.2.0", Epoch: 1, Revision: 3,
			Currency: &currency120{Role: "writer"}, SetAside: []setAside120{{Dir: "x", Units: 1, At: now}}, ReportedAt: now}},
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := writeDurable(abs(dir, PeersFile), b); err != nil {
		t.Fatal(err)
	}
}

// ranThis leaves it as this version does.
func ranThis(t *testing.T, dir string) {
	writePeers(t, dir, Peers{UpdatedAt: time.Now(), Databases: true})
}

// comesUp starts m as sitebin does and waits for its first round. After look it
// ends, and what it logged is returned.
func comesUp(t *testing.T, m member, o Options, look func(n *Node)) string {
	t.Helper()
	if o.ComposeServices == nil {
		o.ComposeServices = containers.ComposeServices
	}
	b := bootAsync(t, m, o)
	r := b.wait(t, bootMax)
	if r.n == nil || r.err != nil {
		t.Fatalf("Boot = %v, %v\nlog:\n%s", r.n, r.err, tail(b.logs.String()))
	}
	<-r.n.polled
	if look != nil {
		look(r.n)
	}
	b.cancel()
	<-r.n.Done()
	return b.logs.String()
}

// aLoneWriter is aWriter's folder, whose node has started since when booted.
func aLoneWriter(t *testing.T, kind string, booted bool) member {
	t.Helper()
	dir := aWriter(t, kind)
	if booted {
		if _, err := takeMarker(dir, PromotedFile); err != nil {
			t.Fatal(err)
		}
	}
	return member{dir: dir, addr: freeAddr(t), name: "node-a"}
}

func recordOf(t *testing.T, dir, site string) dbreplica.Record {
	t.Helper()
	r, ok, err := dbreplica.Load(dir, site, "db")
	if !ok || err != nil {
		t.Fatalf("the record: %v, %v", ok, err)
	}
	return r
}

// withOldReplica gives the site a replica from before, and files in its folder
// that are newer, unless files is "".
func withOldReplica(t *testing.T, dir, site, files string) string {
	t.Helper()
	saveRecord(t, dir, site, aReplica("db", time.Now().Add(-48*time.Hour)))
	data := filepath.Join(filepath.Dir(recordPath(dir, site, "db")), "d-0123abcd", "mysql.ibd")
	putFile(t, data, "the old replica")
	if files != "" {
		putFile(t, inSite(dir, site, "db", "mysql.ibd"), files)
	}
	return data
}

func requireText(t *testing.T, path, want string) {
	t.Helper()
	if b, err := os.ReadFile(path); string(b) != want {
		t.Errorf("%s has %q (%v), want %q", path, b, err, want)
	}
}

func applied(at time.Time) func(*store.Meta) {
	return func(m *store.Meta) { m.Container.AppliedAt = &at }
}

func TestAnOldPeersFileHasNoField(t *testing.T) {
	t.Parallel()
	m := aLoneWriter(t, KindInit, true)
	older := func(what string, want bool) {
		t.Helper()
		n, err := Open(m.dir, Config{Listen: m.addr}, Options{Logger: quietLogger()})
		if err != nil {
			t.Fatal(err)
		}
		if n.trust.older != want {
			t.Errorf("%s: an older version ran: %v", what, n.trust.older)
		}
	}
	older("no file", true)
	comesUp(t, m, Options{}, nil)
	older("this version ran", false)

	// 1.2.0 reads the file, and writes it from its own struct.
	b, err := os.ReadFile(abs(m.dir, PeersFile))
	if err != nil {
		t.Fatal(err)
	}
	var old peers120
	if err := json.Unmarshal(b, &old); err != nil || old.Self == "" {
		t.Fatalf("1.2.0 reads %+v, %v", old, err)
	}
	ran120(t, m.dir)
	if p, err := LoadPeers(m.dir); err != nil || p.Databases || p.Run == "" || len(p.Peers) != 1 {
		t.Fatalf("its file is read as %+v, %v", p, err)
	}
	older("1.2.0 ran", true)
	putFile(t, abs(m.dir, PeersFile), "{")
	older("a file that is cut", true)
	putFile(t, abs(m.dir, PeersFile), "")
	older("an empty file", true)
}

// 1.2.0 does not know the replica and copies the database's files again. They
// are the newer copy then, and the replica is not one that is kept up.
func TestAFollowerAfterAnOlderVersionTrustsNoReplica(t *testing.T) {
	t.Parallel()
	ms := clusterOf(t, "node-a", "node-b")
	m := ms[1]
	site := mysqlSite(t, m.dir)
	data := withOldReplica(t, m.dir, site, "newer")
	ran120(t, m.dir)
	logs := comesUp(t, m, Options{}, func(n *Node) {
		if err := n.DatabasesKnown(site); err != nil {
			t.Error(err)
		}
		r := recordOf(t, m.dir, site)
		if r.Use != dbreplica.UseFiles || r.Exclude || r.Files || r.State != dbreplica.Seeding || r.Reason != dbreplica.ReasonOlderVersion ||
			r.Data != "" || r.Old != "d-0123abcd" || time.Since(r.OldSince) > time.Minute {
			t.Errorf("the record is %+v", r)
		}
		if out, err := dbreplica.Excluded(m.dir, site); err != nil || len(out) != 0 {
			t.Errorf("left out of the copy: %v, %v", out, err)
		}
	})
	requireText(t, data, "the old replica")
	requireText(t, inSite(m.dir, site, "db", "mysql.ibd"), "newer")
	if !strings.Contains(logs, "level=WARN") || !strings.Contains(logs, "an older version of Sitebin ran on this node meanwhile") {
		t.Errorf("the log says nothing of it:\n%s", logs)
	}

	// What it copies from then on, it trusts at the next start.
	next := aReplica("db", time.Now())
	next.Data, next.Old, next.OldSince = "d-89abcdef", "d-0123abcd", time.Now().UTC().Add(-time.Hour)
	saveRecord(t, m.dir, site, next)
	comesUp(t, m, Options{}, nil)
	if r := recordOf(t, m.dir, site); r.Use != dbreplica.UseReplica || r.Data != "d-89abcdef" {
		t.Errorf("at the next start the new replica is %+v", r)
	}

	// Promoted before it could copy anything again, it holds the site: nobody
	// knows whether 1.2.0 had copied all, and the old replica does not start.
	withOldReplica(t, m.dir, site, "newer")
	ran120(t, m.dir)
	promoteIn(t, m, 2, journal.Position{Epoch: 1, Seq: 7}, KindPromote, true)
	comesUp(t, m, Options{}, func(n *Node) {
		if r := recordOf(t, m.dir, site); n.Follower() || r.Use != dbreplica.UseFiles || r.Files || r.State != dbreplica.Seeding || r.Old != "d-0123abcd" {
			t.Errorf("on the new writer (follower %v) the record is %+v", n.Follower(), r)
		}
		if ready, err := n.siteReady(site); ready || err != nil {
			t.Errorf("the site is ready: %v, %v", ready, err)
		}
	})
	requireText(t, data, "the old replica")
	requireText(t, inSite(m.dir, site, "db", "mysql.ibd"), "newer")
}

// 1.2.0 was the writer here and its projects have run on their files.
func TestAWriterAfterAnOlderVersionKeepsItsFiles(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{KindSwitchover, KindPromote, KindRestore} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			m := aLoneWriter(t, kind, true)
			site := mysqlSite(t, m.dir, applied(time.Now()))
			data := withOldReplica(t, m.dir, site, "what the project wrote")
			ran120(t, m.dir)
			comesUp(t, m, Options{}, func(n *Node) {
				r := recordOf(t, m.dir, site)
				if r.Use != dbreplica.UseFiles || !r.Files || r.State != dbreplica.None || r.Reason != dbreplica.ReasonOlderVersion || r.Old != "d-0123abcd" {
					t.Errorf("the record is %+v", r)
				}
				if ready, err := n.siteReady(site); !ready || err != nil {
					t.Errorf("the site is ready: %v, %v", ready, err)
				}
			})
			requireText(t, data, "the old replica")
			requireText(t, inSite(m.dir, site, "db", "mysql.ibd"), "what the project wrote")
		})
	}
}

// Its project did not run since: the files may be a copy from before, and so is
// the replica.
func TestAProjectNobodyStartedIsLeftToAPerson(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*store.Meta){
		"not since":           func(*store.Meta) {},
		"never":               func(m *store.Meta) { m.Container.AppliedAt = nil },
		"by a clock too fast": applied(time.Now().Add(time.Hour)),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := aLoneWriter(t, KindSwitchover, true)
			site := mysqlSite(t, m.dir, change)
			withOldReplica(t, m.dir, site, "whose are they?")
			ran120(t, m.dir)
			comesUp(t, m, Options{}, func(n *Node) {
				n.heldRound()
				if r := recordOf(t, m.dir, site); r.Files || r.State != dbreplica.None || r.Old != "d-0123abcd" {
					t.Errorf("the record is %+v", r)
				}
				if held := n.HeldSites(); len(held) != 1 || held[0].Site != site || held[0].Folder != "db" || held[0].Reason != dbreplica.ReasonOlderVersion || !held[0].NeedsForget {
					t.Errorf("HeldSites = %+v", held)
				}
				// The person takes the files, and the replica says why it is still there.
				if out, err := (cliRun{stdin: "yes\n"}).run(t, m.dir, "replica", "forget", site); err != nil {
					t.Fatalf("forget: %v\n%s", err, out)
				}
				if ready, err := n.siteReady(site); !ready || err != nil {
					t.Errorf("after forget the site is ready: %v, %v", ready, err)
				}
			})
			kept, err := dbreplica.ListKept(m.dir, site)
			if err != nil || len(kept) != 1 || kept[0].Data() != "d-0123abcd" || !kept[0].Waits || kept[0].Why != dbreplica.ReasonOlderVersion {
				t.Errorf("kept: %+v, %v", kept, err)
			}
		})
	}
}

// The person reads why the site is held, and what there is to choose from: in the
// status, in the log of every hour and at the question.
func TestAPersonReadsWhatAnOlderVersionLeft(t *testing.T) {
	t.Parallel()
	m := aLoneWriter(t, KindSwitchover, true)
	site, one := mysqlSite(t, m.dir), mysqlSite(t, m.dir)
	data := withOldReplica(t, m.dir, site, "whose are they?")
	saveRecord(t, m.dir, one, dbreplica.Record{Folder: "db", Service: "db", State: dbreplica.None, Reason: dbreplica.ReasonNoCopy})
	putFile(t, inSite(m.dir, one, "db", "ibdata1"), "put back")
	files, copied := time.Date(2026, 5, 4, 3, 2, 1, 0, time.UTC), time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	for path, at := range map[string]time.Time{inSite(m.dir, site, "db", "mysql.ibd"): files, data: copied} {
		putFile(t, filepath.Join(filepath.Dir(path), "older"), "")
		if err := errors.Join(os.Chtimes(path, at, at), os.Chtimes(filepath.Join(filepath.Dir(path), "older"), t0, t0)); err != nil {
			t.Fatal(err)
		}
	}
	line := func(text, of string) string {
		for l := range strings.Lines(text) {
			if strings.Contains(l, of) {
				return l
			}
		}
		t.Errorf("nothing says %q:\n%s", of, text)
		return ""
	}
	requireAll := func(what, text string, all ...string) {
		t.Helper()
		for _, want := range all {
			if !strings.Contains(text, want) {
				t.Errorf("%s does not say %q:\n%s", what, want, text)
			}
		}
	}
	why := dbreplica.ReasonOlderVersion.Text()
	ran120(t, m.dir)
	logs := comesUp(t, m, Options{}, func(n *Node) {
		n.heldRound()
		out := statusText(t, m.dir)
		requireAll("status", line(out, "  "+site+"/db: "), why, "1 file, 15 B, last written 2026-05-04T03:02:01Z", "d-0123abcd, 15 B, last written 2026-03-01T12:00:00Z")
		requireAll("status", line(out, "more than one copy"), site+"/db", "replica forget <site>", "keeps the others")
		if l := line(out, "only you can tell whether they are the whole database"); strings.Contains(l, site) || !strings.Contains(l, one) {
			t.Errorf("status says of the one without a second copy: %s", l)
		}
		var rep struct {
			Held []struct {
				Site, Reason string
				Copies       []struct {
					Name  string
					Bytes int
				}
			}
		}
		if err := json.Unmarshal([]byte(statusText(t, m.dir, "--json")), &rep); err != nil {
			t.Fatal(err)
		}
		for _, h := range rep.Held {
			if h.Site == site && (h.Reason != "older-version" || len(h.Copies) != 1 || h.Copies[0].Name != "d-0123abcd" || h.Copies[0].Bytes != 15) {
				t.Errorf("--json says %+v", h)
			}
		}
		out, err := forget(t, m.dir, "no\n", site)
		if err == nil {
			t.Error("no is yes")
		}
		requireAll("forget", line(out, site+"/db: "), why)
		requireAll("forget", line(out, "the site's files have"), "1 file, 15 B", "last written 2026-05-04T03:02:01Z")
		requireAll("forget", line(out, "d-0123abcd"), "15 B", "last written 2026-03-01T12:00:00Z")
	})
	requireAll("the log", line(logs, "is held back from the followers"), "level=WARN")
	for l := range strings.Lines(logs) {
		if strings.Contains(l, "is held back from the followers") && strings.Contains(l, site) {
			requireAll("the log", l, why)
		}
	}
}

// A site with one copy of its database has nothing to choose from, and one that
// runs no containers has no database: neither waits for a person. That this node
// lacked the database when an emergency made it the writer is not over by that.
func TestAnOlderVersionHoldsNoSiteBackWithoutAChoice(t *testing.T) {
	t.Parallel()
	m := aLoneWriter(t, KindSwitchover, true)
	static := func(m *store.Meta) {
		m.Mode = ""
		m.Container.Enabled, m.Container.Status, m.Container.AppliedAt, m.Container.Services = false, store.ContainerStopped, nil, nil
	}
	stopped := func(m *store.Meta) { m.Container.Enabled, m.Container.Status = false, store.ContainerStopped }
	files := dbreplica.Record{Folder: "db", Service: "db", Files: true, State: dbreplica.None, Reason: dbreplica.ReasonOff}
	lacked := dbreplica.Record{Folder: "db", Service: "db", State: dbreplica.None, Reason: dbreplica.ReasonNoCopy}
	replica := aReplica("db", time.Now().Add(-48*time.Hour))
	reserved := replica
	reserved.Taking = 2
	unused, beside := files, files
	unused.Data, unused.State, unused.Reason = "d-0123abcd", dbreplica.Seeding, ""
	beside.Old, beside.OldSince = "d-89abcdef", t0
	type want struct {
		ready bool
		old   string
	}
	sites := map[string]want{}
	names := map[string]string{}
	full := func(site string) { putFile(t, inSite(m.dir, site, "db", "mysql.ibd"), "complete") }
	empty := func(site string) {
		if err := os.MkdirAll(inSite(m.dir, site, "db"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	gone := func(string) {}
	for _, c := range []struct {
		name   string
		change func(*store.Meta)
		rec    dbreplica.Record
		folder func(site string)
		want   want
	}{
		{"static, with one copy", static, files, full, want{true, ""}},
		{"stopped, with one copy", stopped, files, full, want{true, ""}},
		{"static, with a replica from before", static, replica, full, want{true, "d-0123abcd"}},
		{"static, with a replica from before and an empty folder", static, replica, empty, want{true, "d-0123abcd"}},
		{"static, with a replica from before and no folder", static, replica, gone, want{true, "d-0123abcd"}},
		{"stopped, with a replica that was not in use", stopped, unused, full, want{false, "d-0123abcd"}},
		{"stopped, with an earlier copy beside", stopped, beside, full, want{false, "d-89abcdef"}},
		{"static, whose database was not here", static, lacked, full, want{false, ""}},
		{"static, whose database was not here, with no folder", static, lacked, gone, want{false, ""}},
		{"stopped, whose database was not here", stopped, lacked, full, want{false, ""}},
	} {
		site := mysqlSite(t, m.dir, c.change)
		c.folder(site)
		saveRecord(t, m.dir, site, c.rec)
		sites[site], names[site] = c.want, c.name
	}
	// The place that a take-over reserved is not the site's content: whoever ends
	// the hold gives it back, and the record says that there is one.
	cut := mysqlSite(t, m.dir, static)
	putFile(t, inSite(m.dir, cut, "db"), "")
	saveRecord(t, m.dir, cut, reserved)
	for range 2 { // the second is the start after a crash
		ran120(t, m.dir)
		comesUp(t, m, Options{}, func(n *Node) {
			if ready, err := n.siteReady(cut); ready || err != nil || recordOf(t, m.dir, cut).Taking != 2 {
				t.Errorf("a site with a reserved place: ready %v, %v, the record is %+v", ready, err, recordOf(t, m.dir, cut))
			}
			for site, want := range sites {
				if ready, err := n.siteReady(site); ready != want.ready || err != nil {
					t.Errorf("a site %s: ready %v, %v; want %v", names[site], ready, err, want.ready)
				}
				if r := recordOf(t, m.dir, site); r.Old != want.old || r.Files != want.ready || r.Use != dbreplica.UseFiles {
					t.Errorf("a site %s: the record is %+v", names[site], r)
				}
			}
		})
	}
}

// Which it is only when the node had the databases as it became the writer: an older
// version takes over with what it copied from a database that ran, and another node
// may have the better copy. After a restore no other node's copy counts.
func TestTheOnlyCopyCountsWhereTheNodeHadTheDatabase(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		kind  string
		epoch uint64 // in which this version looked for what the node lacks; 0: in none
		note  string // instead of that
		ready bool
	}{
		"the first writer":                     {kind: KindInit, ready: true},
		"after a switchover":                   {kind: KindSwitchover, ready: true},
		"promoted by this version":             {kind: KindPromote, epoch: 2, ready: true},
		"promoted by an older one":             {kind: KindPromote},
		"promoted by an older one, not before": {kind: KindPromote, epoch: 1},
		"nobody can tell":                      {kind: KindPromote, note: "{"},
		"restored by this version":             {kind: KindRestore, epoch: 2, ready: true},
		"restored by an older one":             {kind: KindRestore, ready: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := aLoneWriter(t, c.kind, true)
			site := mysqlSite(t, m.dir)
			putFile(t, inSite(m.dir, site, "db", "mysql.ibd"), "the only copy")
			saveRecord(t, m.dir, site, dbreplica.Record{Folder: "db", Service: "db", Files: true, State: dbreplica.None, Reason: dbreplica.ReasonOff})
			if c.epoch != 0 {
				if err := dbreplica.SaveChecked(m.dir, dbreplica.Checked{Epoch: c.epoch}); err != nil {
					t.Fatal(err)
				}
			}
			if c.note != "" {
				putFile(t, filepath.Join(m.dir, "cluster", "node", "databases", "checked.json"), c.note)
			}
			ran120(t, m.dir)
			for range 2 {
				comesUp(t, m, Options{}, func(n *Node) {
					if ready, err := n.siteReady(site); ready != c.ready || err != nil {
						t.Errorf("ready %v, %v; want %v", ready, err, c.ready)
					}
				})
			}
			requireText(t, inSite(m.dir, site, "db", "mysql.ibd"), "the only copy")
		})
	}
}

// The folder that a take-over reserved has nothing in it, so 1.2.0 ran nothing
// on it: MySQL does not start on a file.
func TestATakeOverCutByAnOlderVersionGoesOn(t *testing.T) {
	t.Parallel()
	m := aLoneWriter(t, KindSwitchover, true)
	site := mysqlSite(t, m.dir, applied(time.Now()))
	data := withOldReplica(t, m.dir, site, "")
	r := aReplica("db", time.Now().UTC().Add(-48*time.Hour))
	r.Taking = 2
	saveRecord(t, m.dir, site, r)
	putFile(t, inSite(m.dir, site, "db"), "")
	ran120(t, m.dir)
	comesUp(t, m, Options{}, func(n *Node) {
		if got := recordOf(t, m.dir, site); !reflect.DeepEqual(got, r) {
			t.Errorf("the record is %+v, want %+v", got, r)
		}
		n.heldRound()
		if held := n.HeldSites(); len(held) != 1 || held[0].Reason != dbreplica.ReasonTakingOver {
			t.Errorf("HeldSites = %+v", held)
		}
		if started, err := dbreplica.Started(m.dir, site, "db"); started || err != nil {
			t.Errorf("started: %v, %v", started, err)
		}
	})
	requireText(t, data, "the old replica")
	requireText(t, inSite(m.dir, site, "db"), "")
}

// Until every site was gone over, the file does not say that this version ran.
// The next start goes over the ones that are left, and over no other: what this
// version made since is trusted.
func TestAnOlderVersionIsNoticedAgainAfterACrash(t *testing.T) {
	t.Parallel()
	ms := clusterOf(t, "node-a", "node-b")
	m := ms[1]
	good, bad := mysqlSite(t, m.dir), mysqlSite(t, m.dir)
	for _, site := range []string{good, bad} {
		withOldReplica(t, m.dir, site, "newer")
	}
	ran120(t, m.dir)
	field := func(when string, want bool, left ...string) {
		t.Helper()
		if p, err := LoadPeers(m.dir); err != nil || p.Databases != want || !slices.Equal(p.DatabasesLeft, left) {
			t.Errorf("%s: %v, left %v, %v", when, p.Databases, p.DatabasesLeft, err)
		}
	}

	// It ends right after the start check's round, before it did anything.
	n, err := Open(m.dir, Config{Listen: m.addr}, Options{Logger: quietLogger()})
	if err != nil {
		t.Fatal(err)
	}
	if err := n.writePeers(); err != nil {
		t.Fatal(err)
	}
	field("a round before anything was done", false)

	// It does what it can.
	record := recordPath(m.dir, bad, "db")
	whole, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	putFile(t, record, "{")
	comesUp(t, m, Options{}, func(n *Node) {
		field("one site cannot be read", false, bad)
		if r := recordOf(t, m.dir, good); r.Use != dbreplica.UseFiles {
			t.Errorf("the other site has %+v", r)
		}
		if n.DatabasesKnown(good) != nil || n.DatabasesKnown(bad) == nil {
			t.Errorf("known: %v and %v", n.DatabasesKnown(good), n.DatabasesKnown(bad))
		}
	})
	next := aReplica("db", time.Now())
	next.Data = "d-89abcdef"
	saveRecord(t, m.dir, good, next)
	putFile(t, record, string(whole))
	comesUp(t, m, Options{}, nil)
	field("all is done", true)
	if r := recordOf(t, m.dir, good); r.Use != dbreplica.UseReplica || r.Data != "d-89abcdef" {
		t.Errorf("a replica of this version became %+v", r)
	}
	if r := recordOf(t, m.dir, bad); r.Use != dbreplica.UseFiles || r.Old != "d-0123abcd" {
		t.Errorf("the site that was left has %+v", r)
	}

	// An older version again: it is noticed again, whatever was left then.
	ran120(t, m.dir)
	comesUp(t, m, Options{}, nil)
	if r := recordOf(t, m.dir, good); r.Use != dbreplica.UseFiles || r.Old != "d-89abcdef" {
		t.Errorf("after the next older version the site has %+v", r)
	}
}

// A writer's start asks the others first, and writes the file with what it
// heard, before it is certain which role it has.
func TestTheStartCheckDoesNotHideAnOlderVersion(t *testing.T) {
	t.Parallel()
	setUp := func(t *testing.T) (a, b member, site string) {
		ms := clusterOf(t, "node-a", "node-b")
		site = mysqlSite(t, ms[0].dir)
		withOldReplica(t, ms[0].dir, site, "newer")
		ran120(t, ms[0].dir)
		return ms[0], ms[1], site
	}
	between := func(t *testing.T, dir string) {
		p, err := LoadPeers(dir)
		if err != nil || p.Run == "abcdefghijklmnopqrstuvwx22" || p.Databases {
			t.Errorf("after the start check peers.json is %+v, %v", p, err)
		}
	}
	t.Run("as the writer", func(t *testing.T) {
		t.Parallel()
		a, b, site := setUp(t)
		comesUp(t, b, Options{}, func(*Node) {
			asked := false
			comesUp(t, a, Options{startChecked: func() { asked = true; between(t, a.dir) }}, func(n *Node) {
				if r := recordOf(t, a.dir, site); n.Follower() || !asked || r.Use != dbreplica.UseFiles || r.State != dbreplica.None {
					t.Errorf("asked %v, follower %v, the record is %+v", asked, n.Follower(), r)
				}
			})
		})
	})
	t.Run("as a follower", func(t *testing.T) {
		t.Parallel()
		a, b, site := setUp(t)
		promoteIn(t, b, 2, journal.Position{Epoch: 1}, KindPromote, true)
		comesUp(t, b, Options{}, func(*Node) {
			comesUp(t, a, Options{BeforeSetAside: nil}, func(n *Node) {
				if r := recordOf(t, a.dir, site); !n.Follower() || r.Use != dbreplica.UseFiles || r.State != dbreplica.Seeding || r.Reason != dbreplica.ReasonOlderVersion {
					t.Errorf("follower %v, the record is %+v", n.Follower(), r)
				}
			})
		})
	})
}

// "Not known" is an answer of its own: the site is not copied, not handed out,
// and named, until the node could go over it.
func TestASiteThatIsNotKnownIsLeftAlone(t *testing.T) {
	t.Parallel()
	const cut = "{"
	t.Run("on a follower", func(t *testing.T) {
		t.Parallel()
		m := clusterOf(t, "node-a", "node-b")[1]
		site, other := mysqlSite(t, m.dir), mysqlSite(t, m.dir)
		withOldReplica(t, m.dir, site, "newer")
		record := recordPath(m.dir, site, "db")
		whole, err := os.ReadFile(record)
		if err != nil {
			t.Fatal(err)
		}
		putFile(t, record, cut)
		ran120(t, m.dir)
		comesUp(t, m, Options{}, func(n *Node) {
			asked := map[string]int{}
			exclude := n.excludeKnown(func(site string) ([]string, error) { asked[site]++; return []string{"db"}, nil })
			if out, err := exclude(site); err == nil || out != nil || asked[site] != 0 {
				t.Errorf("left out of a site nobody knows: %v, %v", out, err)
			}
			if out, err := n.excludeKnown(nil)(site); err == nil || out != nil {
				t.Errorf("without replicas: %v, %v", out, err)
			}
			if out, err := exclude(other); err != nil || len(out) != 1 {
				t.Errorf("left out of the other: %v, %v", out, err)
			}
			if _, err := n.excludeKnown(n.excludedHere)(site); err == nil || err.Error() != n.DatabasesKnown(site).Error() {
				t.Errorf("before anybody was asked: %v, want %v", err, n.DatabasesKnown(site))
			}

			// A minute later it still cannot be read, and then it can. Meanwhile the
			// other site has got a replica, which is none from before.
			saveRecord(t, m.dir, other, aReplica("db", time.Now()))
			if n.settleAgain() || n.DatabasesKnown(site) == nil {
				t.Error("known, and nobody can read it")
			}
			putFile(t, record, string(whole))
			if !n.settleAgain() || n.DatabasesKnown(site) != nil {
				t.Errorf("not known: %v", n.DatabasesKnown(site))
			}
			if r := recordOf(t, m.dir, site); r.Use != dbreplica.UseFiles || r.Old != "d-0123abcd" {
				t.Errorf("the record is %+v", r)
			}
			if r := recordOf(t, m.dir, other); r.Use != dbreplica.UseReplica {
				t.Errorf("the other site has %+v", r)
			}
			if out, err := exclude(site); err != nil || len(out) != 1 {
				t.Errorf("left out of it: %v, %v", out, err)
			}
			if err := n.writePeers(); err != nil {
				t.Fatal(err)
			}
			if p, err := LoadPeers(m.dir); err != nil || !p.Databases || p.DatabasesLeft != nil {
				t.Errorf("peers.json: %+v, %v", p, err)
			}
		})
	})
	t.Run("on the writer", func(t *testing.T) {
		t.Parallel()
		m := aLoneWriter(t, KindSwitchover, true)
		// Its files are complete by the record, so that only the older version makes
		// it one that nobody knows.
		site := mysqlSite(t, m.dir, applied(time.Now()))
		putFile(t, inSite(m.dir, site, "db", "mysql.ibd"), "x")
		saveRecord(t, m.dir, site, dbreplica.Record{Folder: "db", Service: "db", Files: true, State: dbreplica.None})
		meta := filepath.Join(m.dir, "sites", site, "meta.json")
		whole, err := os.ReadFile(meta)
		if err != nil {
			t.Fatal(err)
		}
		putFile(t, meta, cut)
		ran120(t, m.dir)
		comesUp(t, m, Options{}, func(n *Node) {
			putFile(t, meta, string(whole))
			if ready, err := n.siteReady(site); ready || err == nil {
				t.Errorf("ready: %v, %v", ready, err)
			}
			n.heldRound()
			if held := n.HeldSites(); len(held) != 1 || held[0].Site != site || held[0].Reason != dbreplica.ReasonUnreadable || held[0].Error == "" {
				t.Errorf("HeldSites = %+v", held)
			}
			head, _ := n.Journal().Head()
			if !n.settleAgain() {
				t.Errorf("not known: %v", n.DatabasesKnown(site))
			}
			n.heldRound()
			if ready, err := n.siteReady(site); !ready || err != nil || len(n.HeldSites()) != 0 {
				t.Errorf("ready: %v, %v, held %+v", ready, err, n.HeldSites())
			}
			waitFor(t, time.Minute, "the followers to be told", func() bool { now, err := n.Journal().Head(); return now != head && err == nil })
		})
	})
	t.Run("when not even the sites can be listed", func(t *testing.T) {
		t.Parallel()
		m := clusterOf(t, "node-a", "node-b")[1]
		site := mysqlSite(t, m.dir)
		replicas := abs(m.dir, dbreplica.Dir)
		putFile(t, replicas, "no folder")
		ran120(t, m.dir)
		logs := comesUp(t, m, Options{}, func(n *Node) {
			if n.DatabasesKnown(site) == nil {
				t.Error("known")
			}
			if p, err := LoadPeers(m.dir); err != nil || p.Databases || p.DatabasesLeft != nil {
				t.Errorf("peers.json: %+v, %v", p, err)
			}
			if err := os.Remove(replicas); err != nil {
				t.Fatal(err)
			}
			withOldReplica(t, m.dir, site, "newer")
			if !n.settleAgain() || n.DatabasesKnown(site) != nil {
				t.Errorf("not known: %v", n.DatabasesKnown(site))
			}
			if r := recordOf(t, m.dir, site); r.Use != dbreplica.UseFiles {
				t.Errorf("the record is %+v", r)
			}
		})
		if !strings.Contains(logs, "level=ERROR") || !strings.Contains(logs, "not known") {
			t.Errorf("the log says nothing of it:\n%s", logs)
		}
	})
}

// Nobody has to start the node again: it tries by itself, in either role.
func TestTheNodeTriesAgainByItself(t *testing.T) {
	t.Parallel()
	for name, m := range map[string]member{"a follower": clusterOf(t, "node-a", "node-b")[1], "the writer": aLoneWriter(t, KindSwitchover, true)} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			site := mysqlSite(t, m.dir, applied(time.Now()))
			withOldReplica(t, m.dir, site, "newer")
			record := recordPath(m.dir, site, "db")
			whole, err := os.ReadFile(record)
			if err != nil {
				t.Fatal(err)
			}
			putFile(t, record, "{")
			ran120(t, m.dir)
			comesUp(t, m, Options{testHeldEvery: 20 * time.Millisecond}, func(n *Node) {
				time.Sleep(100 * time.Millisecond)
				if n.DatabasesKnown(site) == nil {
					t.Error("known, and nobody can read it")
				}
				// Whole, as Save writes it: a round may read it any time.
				if err := writeDurable(record, whole); err != nil {
					t.Fatal(err)
				}
				waitFor(t, time.Minute, "the site to be known", func() bool { return n.DatabasesKnown(site) == nil })
				if r := recordOf(t, m.dir, site); r.Use != dbreplica.UseFiles || r.Files == n.Follower() || r.Old != "d-0123abcd" {
					t.Errorf("the record is %+v", r)
				}
			})
		})
	}
}

// The records are gone over again while the node runs. Until that is through,
// nobody may go by them, and the next start must know that it is not.
func TestNoSiteIsKnownWhileItsRecordsAreGoneOverAgain(t *testing.T) {
	t.Parallel()
	m := aLoneWriter(t, KindSwitchover, true)
	site := mysqlSite(t, m.dir, applied(time.Now()))
	withOldReplica(t, m.dir, site, "newer")
	ran120(t, m.dir)
	replicas := filepath.Join(m.dir, "cluster", "node", "replicas")
	if err := os.Rename(replicas, replicas+".away"); err != nil {
		t.Fatal(err)
	}
	putFile(t, replicas, "no folder")

	comesUp(t, m, Options{testHeldEvery: time.Hour}, func(n *Node) {
		if n.DatabasesKnown(site) == nil {
			t.Fatal("known, and there is no list of the records")
		}
		if err := errors.Join(os.Remove(replicas), os.Rename(replicas+".away", replicas)); err != nil {
			t.Fatal(err)
		}
		release := dbreplica.LockCopies(site) // it waits for this before it reads the record
		settled := make(chan bool, 1)
		go func() { settled <- n.settleAgain() }()
		for range 100 {
			if n.DatabasesKnown(site) == nil {
				t.Error("the site is known, and its record is the one from before")
				break
			}
			if is, _ := n.trust.field(); is {
				t.Error("peers.json would say that all is done")
				break
			}
			time.Sleep(2 * time.Millisecond)
		}
		release()
		if !<-settled || n.DatabasesKnown(site) != nil {
			t.Errorf("not known: %v", n.DatabasesKnown(site))
		}
		if r := recordOf(t, m.dir, site); r.Use != dbreplica.UseFiles || !r.Files {
			t.Errorf("the record is %+v", r)
		}
	})
}

// The projects of a writer have run all along, but nobody noted it down. A
// folder that its owner emptied last year holds nothing back.
func TestAWriterUpgradedInPlaceHoldsNothing(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{KindInit, KindSwitchover, KindPromote} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			m := aLoneWriter(t, kind, true)
			when := func(m *store.Meta) {
				if kind == KindPromote { // it has started all of them since
					applied(time.Now())(m)
				}
			}
			emptiedLongAgo, never := mysqlSite(t, m.dir, when), mysqlSite(t, m.dir, func(m *store.Meta) { m.Container.AppliedAt = nil })
			byCompose := mysqlSite(t, m.dir, when, emptied)
			putFile(t, inSite(m.dir, byCompose, store.ComposeFile), composeWithDB)
			unknown := mysqlSite(t, m.dir, when, emptied)
			ran120(t, m.dir)
			comesUp(t, m, Options{}, func(n *Node) {
				n.heldRound()
				if held := n.HeldSites(); len(held) != 0 {
					t.Errorf("held: %+v", held)
				}
				for site, want := range map[string]bool{emptiedLongAgo: true, byCompose: true, never: false} {
					if started, err := dbreplica.Started(m.dir, site, "db"); started != want || err != nil {
						t.Errorf("started: %v, %v; want %v", started, err, want)
					}
				}
				if started, err := dbreplica.SiteStarted(m.dir, unknown); started || err != nil {
					t.Errorf("a site nobody knows is started: %v, %v", started, err)
				}
			})
			// Later it is a matter of what happened here.
			later := mysqlSite(t, m.dir, when)
			comesUp(t, m, Options{}, func(n *Node) {
				if ready, err := n.siteReady(emptiedLongAgo); !ready || err != nil {
					t.Errorf("at the next start: ready %v, %v", ready, err)
				}
				if ready, err := n.siteReady(later); ready || err != nil {
					t.Errorf("a database that is missing at the next start: ready %v, %v", ready, err)
				}
			})
		})
	}
}

// What a node lacks because an emergency made it the writer is not hidden by
// that: neither before its look, nor when only an older version looked away.
func TestWhatAnEmergencyLeftBehindIsNotCalledStarted(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		kind          string
		booted, since bool // it has started as the writer, and the project ran since
		looks         bool
	}{
		"promoted just now":                           {KindPromote, false, false, true},
		"restored just now":                           {KindRestore, false, false, true},
		"promoted while 1.2.0 ran, stopped":           {KindPromote, true, false, false},
		"restored while 1.2.0 ran, which never looks": {KindRestore, true, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := aLoneWriter(t, c.kind, c.booted)
			site := mysqlSite(t, m.dir, func(m *store.Meta) {
				if c.since {
					applied(time.Now())(m)
				}
			})
			ran120(t, m.dir)
			comesUp(t, m, Options{}, func(n *Node) {
				if started, err := dbreplica.Started(m.dir, site, "db"); started || err != nil {
					t.Errorf("started: %v, %v", started, err)
				}
				if ready, err := n.siteReady(site); ready || err != nil {
					t.Errorf("ready: %v, %v", ready, err)
				}
				if notedDown(t, m.dir, site) != c.looks {
					t.Errorf("noted down: %v, want %v", !c.looks, c.looks)
				}
			})
		})
	}
}

// Such a site waits for a look at what it had then. That its project ran since is
// no answer.
func TestASiteThatWaitsForALookIsNotCalledStarted(t *testing.T) {
	t.Parallel()
	m := aLoneWriter(t, KindPromote, false)
	site := mysqlSite(t, m.dir, emptied)
	ranThis(t, m.dir)
	comesUp(t, m, Options{}, nil)
	if c, _, err := dbreplica.LoadChecked(m.dir); err != nil || !maps.EqualFunc(c.Open, map[string][]string{site: {}}, slices.Equal) {
		t.Fatalf("the look left %+v, %v", c, err)
	}
	putFile(t, inSite(m.dir, site, store.ComposeFile), composeWithDB)
	putFile(t, inSite(m.dir, site, "db", "mysql.ibd"), "new")
	rewriteSite(t, m.dir, site, applied(time.Now()))
	// The next look knows the database, and cannot note down that it is held.
	putFile(t, filepath.Dir(recordPath(m.dir, site, "db")), "no folder")
	ran120(t, m.dir)
	comesUp(t, m, Options{}, func(n *Node) {
		if started, err := dbreplica.Started(m.dir, site, "db"); started || err != nil {
			t.Errorf("started: %v, %v", started, err)
		}
		if ready, err := n.siteReady(site); ready || err != nil {
			t.Errorf("ready: %v, %v", ready, err)
		}
	})
}

// A marker of the promotion that cannot be read is no word of a writer that has
// started: the replica is out of use, instead of taken over.
func TestABrokenPromotionMarkerTrustsNoReplica(t *testing.T) {
	t.Parallel()
	m := aLoneWriter(t, KindPromote, false)
	site := mysqlSite(t, m.dir)
	withOldReplica(t, m.dir, site, "")
	putFile(t, abs(m.dir, PromotedFile), "{")
	ran120(t, m.dir)
	comesUp(t, m, Options{}, func(n *Node) {
		if r := recordOf(t, m.dir, site); r.Use != dbreplica.UseFiles || r.Files || r.Old != "d-0123abcd" {
			t.Errorf("the record is %+v", r)
		}
	})
}

// What cannot be noted down is tried again, and until then the next start knows
// that it is left. It keeps no site back.
func TestThatADatabaseRanIsNotedDownLater(t *testing.T) {
	t.Parallel()
	m := aLoneWriter(t, KindInit, true)
	site, other := mysqlSite(t, m.dir), mysqlSite(t, m.dir)
	inTheWay := filepath.Join(m.dir, "cluster", "node", "databases", site)
	putFile(t, inTheWay, "no folder")
	ran120(t, m.dir)
	comesUp(t, m, Options{}, func(n *Node) {
		if p, err := LoadPeers(m.dir); err != nil || p.Databases || !slices.Equal(p.DatabasesLeft, []string{site}) {
			t.Errorf("peers.json: %v, left %v, %v", p.Databases, p.DatabasesLeft, err)
		}
		if err := n.DatabasesKnown(site); err != nil {
			t.Error(err)
		}
		if err := os.Remove(inTheWay); err != nil {
			t.Fatal(err)
		}
		if !n.settleAgain() {
			t.Error("something is left")
		}
		for _, site := range []string{site, other} {
			if started, err := dbreplica.Started(m.dir, site, "db"); !started || err != nil {
				t.Errorf("started: %v, %v", started, err)
			}
		}
	})
}

// Three nodes. The second takes a replica over, dies in one of the steps, and
// comes back when the third is the writer.
func TestATakeOverCutByAnotherPromotionStartsOver(t *testing.T) {
	t.Parallel()
	const keptName = "kept-20260302-89abcdef"
	for _, step := range []struct {
		name    string
		cut     func(t *testing.T, data, folder string)
		inFiles string // what the site's folder still has
	}{
		{"it is noted down", func(t *testing.T, data, folder string) {
			putFile(t, filepath.Join(data, "mysql.ibd"), "the replica")
			putFile(t, filepath.Join(folder, "mysql.ibd"), "from before")
		}, "from before"},
		{"the folder is reserved", func(t *testing.T, data, folder string) {
			putFile(t, filepath.Join(data, "mysql.ibd"), "the replica")
			putFile(t, folder, "")
		}, ""},
		{"what was in the folder is kept", func(t *testing.T, data, folder string) {
			putFile(t, filepath.Join(data, "mysql.ibd"), "the replica")
			putFile(t, filepath.Join(filepath.Dir(data), keptName, "mysql.ibd"), "from before")
			putFile(t, folder, "")
		}, ""},
		{"the replica is in the folder", func(t *testing.T, data, folder string) {
			putFile(t, data, "")
			putFile(t, filepath.Join(filepath.Dir(data), keptName, "mysql.ibd"), "from before")
			putFile(t, filepath.Join(folder, "mysql.ibd"), "the replica")
		}, ""},
		{"only the record is left", func(t *testing.T, data, folder string) {
			putFile(t, filepath.Join(folder, "mysql.ibd"), "the replica")
		}, ""},
	} {
		t.Run(step.name, func(t *testing.T) {
			t.Parallel()
			ms := clusterOf(t, "node-a", "node-b", "node-c")
			n, third := ms[1], ms[2]
			ranThis(t, n.dir)
			site := mysqlSite(t, n.dir)
			promoteIn(t, n, 2, journal.Position{Epoch: 1, Seq: 5}, KindPromote, true)
			comesUp(t, n, Options{}, nil) // the writer of its epoch, whose journal it writes

			r := aReplica("db", time.Now().Add(-time.Hour))
			r.Taking = 2
			if _, err := dbreplica.Save(n.dir, site, r); err != nil {
				t.Fatal(err)
			}
			beside := filepath.Dir(recordPath(n.dir, site, "db"))
			data, folder := filepath.Join(beside, "d-0123abcd"), inSite(n.dir, site, "db")
			step.cut(t, data, folder)
			kept := filesBelow(t, filepath.Join(beside, keptName))

			copyFile(t, n.dir, third.dir, StateFile)
			promoteIn(t, third, 3, journal.Position{Epoch: 2, Seq: 1}, KindPromote, true)
			comesUp(t, third, Options{}, func(*Node) {
				comesUp(t, n, Options{}, func(node *Node) {
					if !node.Follower() {
						t.Fatal("it is no follower")
					}
					got := recordOf(t, n.dir, site)
					if got.Use != dbreplica.UseFiles || got.Exclude || got.Files || got.State != dbreplica.Seeding || got.Reason != dbreplica.ReasonInterrupted ||
						got.Data != "" || got.Taking != 0 || got.Old != "d-0123abcd" {
						t.Errorf("the record is %+v", got)
					}
					if out, err := dbreplica.Excluded(n.dir, site); err != nil || len(out) != 0 {
						t.Errorf("left out of the copy: %v, %v", out, err)
					}
				})
			})
			requireText(t, filepath.Join(data, "mysql.ibd"), "the replica")
			if step.inFiles != "" {
				requireText(t, filepath.Join(folder, "mysql.ibd"), step.inFiles)
			} else if left := filesBelow(t, folder); left["mysql.ibd"] != "" {
				t.Errorf("the site's folder has %v", left)
			}
			if after := filesBelow(t, filepath.Join(beside, keptName)); !maps.Equal(after, kept) {
				t.Errorf("the kept copy was %v and is %v", kept, after)
			}
		})
	}
}

// Without an older version, too, no follower goes by a replica that is not there.
func TestEveryStartOfAFollowerLooksForItsReplicas(t *testing.T) {
	t.Parallel()
	m := clusterOf(t, "node-a", "node-b")[1]
	there, gone := mysqlSite(t, m.dir), mysqlSite(t, m.dir)
	withOldReplica(t, m.dir, there, "")
	if _, err := dbreplica.Save(m.dir, gone, aReplica("db", time.Now())); err != nil {
		t.Fatal(err)
	}
	ranThis(t, m.dir)
	comesUp(t, m, Options{}, func(n *Node) {
		if r := recordOf(t, m.dir, there); r.Use != dbreplica.UseReplica {
			t.Errorf("the one that is there has %+v", r)
		}
		if r := recordOf(t, m.dir, gone); r.Use != dbreplica.UseFiles || r.Old != "" || r.State != dbreplica.Seeding || r.Reason != dbreplica.ReasonInterrupted {
			t.Errorf("the one that is not has %+v", r)
		}
	})
}

// Without databases, a cluster notices nothing of all this.
func TestAClusterWithoutDatabasesIsAsBefore(t *testing.T) {
	t.Parallel()
	ms := clusterOf(t, "node-a", "node-b")
	for _, m := range ms {
		site := mysqlSite(t, m.dir, func(m *store.Meta) { m.Container.Services = m.Container.Services[:1] })
		putFile(t, inSite(m.dir, site, "db", "mysql.ibd"), "no database's")
		ran120(t, m.dir)
	}
	requireSame := func(m member, logs string) {
		t.Helper()
		for _, dir := range []string{dbreplica.Dir, dbreplica.DatabasesDir} {
			if _, err := os.Lstat(abs(m.dir, dir)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s: %s: %v", m.name, dir, err)
			}
		}
		for l := range strings.Lines(logs) {
			if strings.Contains(l, "older version") || strings.Contains(l, "replica") || strings.Contains(l, "database") {
				t.Errorf("%s logs %s", m.name, l)
			}
		}
		if p, err := LoadPeers(m.dir); err != nil || !p.Databases || p.DatabasesLeft != nil {
			t.Errorf("%s: peers.json is %+v, %v", m.name, p, err)
		}
	}
	var logs string
	follower := comesUp(t, ms[1], Options{}, func(*Node) { logs = comesUp(t, ms[0], Options{}, nil) })
	requireSame(ms[0], logs)
	requireSame(ms[1], follower)
}

// Without a cluster nothing is read and nothing is written, whatever lies there.
func TestASingleInstanceIsAsBefore(t *testing.T) {
	t.Parallel()
	dir := preClusterFolder(t)
	site := mysqlSite(t, dir)
	withOldReplica(t, dir, site, "the database")
	putFile(t, abs(dir, PeersFile), "{}")
	before := treeSnapshot(t, dir)
	if n, err := Boot(t.Context(), dir, envOf(nil), Options{Logger: quietLogger()}); n != nil || err != nil {
		t.Fatalf("Boot = %v, %v", n, err)
	}
	if after := treeSnapshot(t, dir); after != before {
		t.Errorf("the folder was:\n%s\nand is:\n%s", before, after)
	}
}

// The community build has nothing of a cluster: every file with more than the
// package's comment is left out without the tag.
func TestTheCommunityBuildHasNoCluster(t *testing.T) {
	t.Parallel()
	files := 0
	err := filepath.WalkDir(".", func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(path) != ".go" {
			return err
		}
		files++
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for line := range strings.Lines(string(b)) {
			if constraint.IsGoBuild(line) {
				x, err := constraint.Parse(strings.TrimSpace(line))
				if err == nil && x.Eval(func(tag string) bool { return tag != "ee" }) {
					err = errors.New("its constraint holds without the tag ee")
				}
				if err != nil {
					t.Errorf("%s: %v", path, err)
				}
				return nil
			}
			if strings.HasPrefix(line, "package ") {
				break
			}
		}
		if _, code, _ := strings.Cut(string(b), "\npackage "); strings.Count(strings.TrimSpace(code), "\n") > 0 {
			t.Errorf("%s has no build constraint", path)
		}
		return nil
	})
	if err != nil || files < 50 {
		t.Fatalf("%d files, %v", files, err)
	}
}
