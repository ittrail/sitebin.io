//go:build ee

package cluster

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/internal/config"
	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/httpapi"
	"github.com/ittrail/sitebin.io/internal/store"
)

// composeWithTwo has a second database in the folder db2.
var composeWithTwo = composeWithDB + "  db2:\n    image: mysql-8.4\n    environment:\n      MYSQL_ROOT_PASSWORD: x\n    volumes: ['db2:/var/lib/mysql']\n"

// container121 is a project's record as Sitebin 1.2.1 writes it.
type (
	container121 struct {
		Enabled    bool                       `json:"enabled"`
		RestartSeq int                        `json:"restart_seq,omitempty"`
		Limits     map[string]json.RawMessage `json:"limits,omitempty"`

		Status      string       `json:"status,omitempty"`
		Message     string       `json:"message,omitempty"`
		AppliedHash string       `json:"applied_hash,omitempty"`
		AppliedSeq  int          `json:"applied_seq,omitempty"`
		AppliedAt   *time.Time   `json:"applied_at,omitempty"`
		RanHash     string       `json:"ran_hash,omitempty"`
		Services    []service121 `json:"services,omitempty"`
		ObservedAt  *time.Time   `json:"observed_at,omitempty"`
	}
	service121 struct {
		Name    string   `json:"name"`
		Image   string   `json:"image"`
		Egress  bool     `json:"egress,omitempty"`
		Volumes []string `json:"volumes,omitempty"`
		Ports   []int    `json:"ports,omitempty"`
		State   string   `json:"state,omitempty"`
		Host    string   `json:"host,omitempty"`
	}
)

// failed121 is what 1.2.1 makes of the record of a project that 1.2.0 ran, once
// a start fails: the time of the last start is gone.
func failed121() container121 {
	now := time.Now().UTC()
	return container121{Enabled: true, RestartSeq: 2, Status: store.ContainerError, Message: "no space left on device", AppliedSeq: 1, ObservedAt: &now}
}

// write121 puts the record into a site's meta.json.
func write121(t *testing.T, dir, site string, c container121) {
	t.Helper()
	path := filepath.Join(dir, "sites", site, "meta.json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	m["container"] = c
	if b, err = json.Marshal(m); err != nil {
		t.Fatal(err)
	}
	putFile(t, path, string(b))
}

// recordsOf is the core's side of a data folder.
func recordsOf(t *testing.T, dir string) ContainerRecords {
	t.Helper()
	st, err := store.New(dir, "sitebin.example", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	api, err := httpapi.New(config.Config{BaseDomain: "sitebin.example", HTTPOnly: true}, st, []byte("0123456789abcdef0123456789abcdef"), nil)
	if err != nil {
		t.Fatal(err)
	}
	return api.SiteService()
}

func containerOf(t *testing.T, dir, site string) store.ContainerMeta {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	m, ok, err := siteMeta(root, site)
	if !ok || err != nil || m.Container == nil {
		t.Fatalf("the site: %v, %v, %+v", ok, err, m.Container)
	}
	return *m.Container
}

// aLostRun is a site of which 1.2.1 left no word that its project ran.
func aLostRun(t *testing.T, dir, compose string) string {
	t.Helper()
	site := mysqlSite(t, dir)
	write121(t, dir, site, failed121())
	putFile(t, inSite(dir, site, store.ComposeFile), compose)
	return site
}

// Only a node that has the database can still tell that a project ran, and only
// before another one, which lacks it, becomes the writer.
func TestAProjectWhoseRunWasForgottenCountsAsOneThatRan(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{KindInit, KindSwitchover, KindResume} {
		m := aLoneWriter(t, kind, true)
		site := aLostRun(t, m.dir, composeWithDB)
		putFile(t, inSite(m.dir, site, "db", "ibdata1"), "the database")
		began := time.Now()
		logs := comesUp(t, m, Options{}, func(n *Node) {
			n.NoteLostRuns(recordsOf(t, m.dir))
			c := containerOf(t, m.dir, site)
			if c.AppliedAt == nil || c.AppliedAt.Before(began) || c.AppliedAt.After(time.Now()) || c.RanHash != store.RanUnknown {
				t.Errorf("%s: last started at %v, with %q", kind, c.AppliedAt, c.RanHash)
			}
			if want := failed121(); !c.Enabled || c.RestartSeq != want.RestartSeq || c.Status != want.Status || c.Message != want.Message || c.AppliedSeq != want.AppliedSeq || c.AppliedHash != "" {
				t.Errorf("%s: the rest is %+v", kind, c)
			}
			if ready, err := n.siteReady(site); !ready || err != nil {
				t.Errorf("%s: ready %v, %v, with its database", kind, ready, err)
			}
		})
		if !strings.Contains(logs, site) {
			t.Errorf("%s: the log does not name the site:\n%s", kind, tail(logs))
		}
		if c := containerOf(t, m.dir, site); c.AppliedAt != nil {
			first := *c.AppliedAt
			comesUp(t, m, Options{}, func(n *Node) { n.NoteLostRuns(recordsOf(t, m.dir)) })
			if again := containerOf(t, m.dir, site).AppliedAt; again == nil || !again.Equal(first) {
				t.Errorf("%s: the next start wrote %v over %v", kind, again, first)
			}
		}
	}
}

func TestNoOtherProjectCountsAsOneThatRan(t *testing.T) {
	t.Parallel()
	m := aLoneWriter(t, KindSwitchover, true)
	ran := time.Now().Add(-time.Hour).UTC()
	sites := map[string]string{}
	add := func(what, compose string, change func(site string)) {
		site := aLostRun(t, m.dir, compose)
		if change != nil {
			change(site)
		}
		sites[what] = site
	}
	data := func(site string) { putFile(t, inSite(m.dir, site, "db", "ibdata1"), "the database") }
	record := func(change func(c *container121)) func(site string) {
		return func(site string) {
			data(site)
			c := failed121()
			change(&c)
			write121(t, m.dir, site, c)
		}
	}
	add("without a folder", composeWithDB, nil)
	add("with a folder that has empty files only", composeWithDB, func(site string) { putFile(t, inSite(m.dir, site, "db", "sub", "x"), "") })
	add("with a reserved folder", composeWithDB, func(site string) { putFile(t, inSite(m.dir, site, "db"), "") })
	add("with a file in the folder's place", composeWithDB, func(site string) { putFile(t, inSite(m.dir, site, "db"), "no folder") })
	add("with files of its app only", composeWithDB, func(site string) { putFile(t, inSite(m.dir, site, "app", "index.js"), "x") })
	add("without a database in its compose file", composeWithoutDB, data)
	add("without a compose file, whose folders are no database", composeWithDB, func(site string) {
		os.Remove(inSite(m.dir, site, store.ComposeFile))
		putFile(t, inSite(m.dir, site, "db", "dump.sql"), "x")
		putFile(t, inSite(m.dir, site, "db", "x", "ibdata1"), "no server puts it there")
		putFile(t, inSite(m.dir, site, "ibdata1"), "no folder")
		putFile(t, inSite(m.dir, site, "pg", "PG_VERSION"), "")
	})
	add("with a broken compose file", "services: [", func(site string) { putFile(t, inSite(m.dir, site, "db", "x.txt"), "x") })
	add("with a broken compose file and no folder", "services: [", func(site string) { putFile(t, inSite(m.dir, site, "app", "x"), "") })
	add("with a database that cannot be looked through", composeWithDB, func(site string) {
		if err := os.MkdirAll(inSite(m.dir, site, "db", strings.Repeat("d/", fsx.MaxDepth+3)), 0o755); err != nil {
			t.Fatal(err)
		}
	})
	add("that says when it ran", composeWithDB, record(func(c *container121) { c.AppliedAt = &ran }))
	add("that says with what it ran", composeWithDB, record(func(c *container121) { c.RanHash = "0123456789abcdef" }))
	add("that is no container site any more", composeWithDB, func(site string) {
		data(site)
		rewriteSite(t, m.dir, site, func(m *store.Meta) { m.Mode = "" })
	})
	add("that was deleted, and has files left", composeWithDB, func(site string) {
		data(site)
		rewriteSite(t, m.dir, site, func(m *store.Meta) {
			m.Container, m.Locked = &store.ContainerMeta{}, &store.SiteLock{At: ran, By: store.LockByDelete}
		})
	})
	text := func(site string) string {
		b, err := os.ReadFile(filepath.Join(m.dir, "sites", site, "meta.json"))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	before := map[string]string{}
	for what, site := range sites {
		before[what] = text(site)
	}
	logs := comesUp(t, m, Options{}, func(n *Node) { n.NoteLostRuns(recordsOf(t, m.dir)) })
	// Of two of them nobody can tell, and one line says so.
	var untold string
	for l := range strings.Lines(logs) {
		if strings.Contains(l, "level=WARN") && strings.Contains(l, "ever ran") {
			untold += l
		}
	}
	if strings.Count(untold, "\n") != 1 {
		t.Errorf("the log says of the ones that cannot be told:\n%s", untold)
	}
	for what, site := range sites {
		if now := text(site); now != before[what] {
			t.Errorf("a site %s was\n%s\nand is\n%s", what, before[what], now)
		}
		if want := what == "with a broken compose file" || strings.HasPrefix(what, "without a compose file,"); strings.Contains(untold, site) != want {
			t.Errorf("a site %s is named as one that cannot be told: %v, want %v", what, !want, want)
		}
	}

	// What could not be read is asked again at the next start.
	site := sites["with a broken compose file"]
	putFile(t, inSite(m.dir, site, store.ComposeFile), composeWithDB)
	data(site)
	comesUp(t, m, Options{}, func(n *Node) { n.NoteLostRuns(recordsOf(t, m.dir)) })
	if c := containerOf(t, m.dir, site); c.AppliedAt == nil || c.RanHash != store.RanUnknown {
		t.Errorf("once its compose file is whole again: %+v", c)
	}
}

// At the start after an emergency the files are what a follower had just then, or
// what a backup brought. From the next start on they are what the projects of this
// writer have run on, as on any other one. A follower has no word in it at all.
func TestAWriterThatHasJustTakenOverSaysOfNoProjectThatItRan(t *testing.T) {
	t.Parallel()
	ms := clusterOf(t, "node-a", "node-b")
	restored := aLoneWriter(t, KindInit, true)
	putFile(t, abs(restored.dir, RestoredFile), "")
	for what, m := range map[string]member{"promoted": aLoneWriter(t, KindPromote, false), "restored": restored, "a follower": ms[1]} {
		site := aLostRun(t, m.dir, composeWithDB)
		putFile(t, inSite(m.dir, site, "db", "ibdata1"), "the database")
		comesUp(t, m, Options{}, func(n *Node) { n.NoteLostRuns(recordsOf(t, m.dir)) })
		if c := containerOf(t, m.dir, site); c.AppliedAt != nil || c.RanHash != "" {
			t.Errorf("%s: %+v", what, c)
		}
		comesUp(t, m, Options{}, func(n *Node) { n.NoteLostRuns(recordsOf(t, m.dir)) })
		if c := containerOf(t, m.dir, site); (c.AppliedAt != nil) != (what != "a follower") {
			t.Errorf("%s, at the next start: %+v", what, c)
		}
	}
}

// Without a compose file that says it, a database is known by what its server
// writes first, wherever the project mounted the folder.
func TestAForgottenRunIsFoundByTheFilesOfItsDatabase(t *testing.T) {
	t.Parallel()
	m := aLoneWriter(t, KindSwitchover, true)
	for file, compose := range map[string]string{
		"db/ibdata1":              "services: [",
		"db/mysql.ibd":            "",
		"var/mysql/ibdata1":       "services: [",
		"pg/PG_VERSION":           "",
		"pg/data/PG_VERSION":      "services: [",
		"pg/18/docker/PG_VERSION": "",
	} {
		site := aLostRun(t, m.dir, compose)
		if compose == "" {
			os.Remove(inSite(m.dir, site, store.ComposeFile))
		}
		putFile(t, inSite(m.dir, site, "app", "index.js"), "x")
		putFile(t, inSite(m.dir, site, filepath.FromSlash(file)), "the database")
		logs := comesUp(t, m, Options{}, func(n *Node) {
			n.NoteLostRuns(recordsOf(t, m.dir))
			if c := containerOf(t, m.dir, site); c.AppliedAt == nil || c.RanHash != store.RanUnknown {
				t.Errorf("%s: %+v", file, c)
			}
			if ready, err := n.siteReady(site); !ready || err != nil {
				t.Errorf("%s: ready %v, %v", file, ready, err)
			}
			// Whoever repairs the file later is not held back by a database that
			// never ran.
			putFile(t, inSite(m.dir, site, store.ComposeFile), composeWithTwo)
			if ready, err := n.siteReady(site); !ready || err != nil {
				t.Errorf("%s, with its compose file repaired: ready %v, %v", file, ready, err)
			}
		})
		if strings.Contains(logs, "ever ran") {
			t.Errorf("%s: the log says that it cannot be told:\n%s", file, tail(logs))
		}
	}
}

// Somebody added a second database that never came up. That the project turns out
// to have run holds nothing back that was handed out before, on a node that had
// everything when it became the writer. On one that an emergency made the writer,
// the second one may be missing here only.
func TestAForgottenRunHoldsNoSiteBackThatWasReady(t *testing.T) {
	t.Parallel()
	for kind, want := range map[string]bool{KindInit: true, KindSwitchover: true, KindPromote: false, KindRestore: false} {
		m := aLoneWriter(t, kind, true)
		site := aLostRun(t, m.dir, composeWithTwo)
		putFile(t, inSite(m.dir, site, "db", "ibdata1"), "the database")
		comesUp(t, m, Options{}, func(n *Node) {
			if ready, err := n.siteReady(site); !ready || err != nil {
				t.Errorf("%s, before: ready %v, %v", kind, ready, err)
			}
			n.NoteLostRuns(recordsOf(t, m.dir))
			if c := containerOf(t, m.dir, site); c.AppliedAt == nil {
				t.Errorf("%s: %+v", kind, c)
			}
			if ready, err := n.siteReady(site); ready != want || err != nil {
				t.Errorf("%s: ready %v, %v; want %v", kind, ready, err, want)
			}
			// That is said of these two, and not of one that comes later.
			if all, err := dbreplica.SiteStarted(m.dir, site); all || err != nil {
				t.Errorf("%s: every database counts as started: %v, %v", kind, all, err)
			}
		})
	}
}

// What a record says is missing stays missing.
func TestAForgottenRunEndsNoHold(t *testing.T) {
	t.Parallel()
	m := aLoneWriter(t, KindSwitchover, true)
	ranThis(t, m.dir)
	site := aLostRun(t, m.dir, composeWithTwo)
	putFile(t, inSite(m.dir, site, "db", "ibdata1"), "the database")
	saveRecord(t, m.dir, site, dbreplica.Record{Folder: "db2", Service: "db2", State: dbreplica.None, Reason: dbreplica.ReasonNoCopy})
	comesUp(t, m, Options{}, func(n *Node) {
		n.NoteLostRuns(recordsOf(t, m.dir))
		if started, err := dbreplica.Started(m.dir, site, "db2"); started || err != nil {
			t.Errorf("started: %v, %v", started, err)
		}
		if ready, err := n.siteReady(site); ready || err != nil {
			t.Errorf("ready %v, %v", ready, err)
		}
	})
}

// That a project ran some time is no word of a start on this node. A person
// decides between the two copies, also when a start is cut and does all again.
func TestAForgottenRunIsNoStartOnThisNode(t *testing.T) {
	t.Parallel()
	m := aLoneWriter(t, KindSwitchover, true)
	site := aLostRun(t, m.dir, composeWithDB)
	withOldReplica(t, m.dir, site, "newer, or older")
	for _, start := range []string{"the first start", "the next one"} {
		ran120(t, m.dir)
		comesUp(t, m, Options{}, func(n *Node) {
			n.NoteLostRuns(recordsOf(t, m.dir))
			if c := containerOf(t, m.dir, site); c.AppliedAt == nil {
				t.Errorf("%s: %+v", start, c)
			}
			if r := recordOf(t, m.dir, site); r.Use != dbreplica.UseFiles || r.Files || r.State != dbreplica.None || r.Old != "d-0123abcd" {
				t.Errorf("%s: the record is %+v", start, r)
			}
			if ready, err := n.siteReady(site); ready || err != nil {
				t.Errorf("%s: ready %v, %v", start, ready, err)
			}
		})
	}
}

// The same on a writer that an emergency made so some time ago. Its projects have
// run there since, and 1.2.1 lost the word of one of them.
func TestAWriterPromotedLongAgoTakesNoDatabaseFromAThird(t *testing.T) {
	t.Parallel()
	c := bootRoles(t, 3, readsCompose)
	id := c.root.Sites["container"].ViewID
	c.stop(t, "node-w")
	c.promote(t, "node-f1")
	c.settle(t, time.Minute, func() string {
		return c.settled("node-f1", c.epoch+1, "node-f1", "node-f2", "node-f3")
	})
	w, tn, f := c.node("node-f1"), c.node("node-f2"), c.node("node-f3")
	changeSite(t, w, []*testNode{tn, f}, id, "forgotten", func(files string, m *store.Meta) {
		now := time.Now().UTC()
		m.Container = &store.ContainerMeta{Enabled: true, Status: store.ContainerError, Message: "no space left on device", ObservedAt: &now}
		os.WriteFile(filepath.Join(files, store.ComposeFile), []byte(composeWithDB), 0o644)
	})
	c.restart(t, "node-f1") // which is the update
	c.settle(t, time.Minute, func() string {
		return c.settled("node-f1", c.epoch+1, "node-f1", "node-f2", "node-f3")
	})
	w, tn, f = c.node("node-f1"), c.node("node-f2"), c.node("node-f3")
	w.node.NoteLostRuns(w.api.SiteService())
	for _, n := range []*testNode{tn, f} {
		waitSynced(t, w, n, 2*time.Minute)
	}
	has := filesBelow(t, inSite(f.dir, id, "db"))
	if len(has) == 0 {
		t.Fatal("the third node has no database")
	}
	c.stop(t, "node-f1")
	if err := os.RemoveAll(inSite(tn.dir, id, "db")); err != nil {
		t.Fatal(err)
	}
	c.promote(t, "node-f2")
	c.settle(t, time.Minute, func() string { return c.settled("node-f2", c.epoch+2, "node-f2", "node-f3") })
	tn, f = c.node("node-f2"), c.node("node-f3")
	changeSite(t, tn, []*testNode{f}, id, "another failed start", func(string, *store.Meta) {})
	if got := filesBelow(t, inSite(f.dir, id, "db")); !maps.Equal(got, has) {
		t.Fatalf("the third node has %d files of the database, and had %d", len(got), len(has))
	}
	if held := tn.node.HeldSites(); len(held) != 1 || held[0].Site != id || held[0].Folder != "db" || held[0].Reason != dbreplica.ReasonNoCopy {
		t.Errorf("HeldSites = %+v", held)
	}
}

// The writer goes away, and the node that takes over lacks the database. The
// third one has the only copy.
func TestAForgottenRunTakesNoDatabaseFromAThird(t *testing.T) {
	t.Parallel()
	c := bootRoles(t, 2, readsCompose)
	w, tn, f := c.node("node-w"), c.node("node-f1"), c.node("node-f2")
	id := c.root.Sites["container"].ViewID
	changeSite(t, w, []*testNode{tn, f}, id, "forgotten", func(files string, m *store.Meta) {
		now := time.Now().UTC()
		m.Container = &store.ContainerMeta{Enabled: true, Status: store.ContainerError, Message: "no space left on device", ObservedAt: &now}
		os.WriteFile(filepath.Join(files, store.ComposeFile), []byte(composeWithDB), 0o644)
	})
	w.node.NoteLostRuns(w.api.SiteService()) // as at its next start
	for _, n := range []*testNode{tn, f} {
		waitSynced(t, w, n, 2*time.Minute)
	}
	has := filesBelow(t, inSite(f.dir, id, "db"))
	if len(has) == 0 {
		t.Fatal("the third node has no database")
	}
	c.stop(t, "node-w")
	if err := os.RemoveAll(inSite(tn.dir, id, "db")); err != nil {
		t.Fatal(err)
	}
	c.promote(t, "node-f1")
	c.settle(t, time.Minute, func() string { return c.settled("node-f1", c.epoch+1, "node-f1", "node-f2") })
	tn, f = c.node("node-f1"), c.node("node-f2")
	changeSite(t, tn, []*testNode{f}, id, "another failed start", func(string, *store.Meta) {})
	if got := filesBelow(t, inSite(f.dir, id, "db")); !maps.Equal(got, has) {
		t.Fatalf("the third node has %d files of the database, and had %d", len(got), len(has))
	}
	if held := tn.node.HeldSites(); len(held) != 1 || held[0].Site != id || held[0].Folder != "db" || held[0].Reason != dbreplica.ReasonNoCopy {
		t.Errorf("HeldSites = %+v", held)
	}
}
