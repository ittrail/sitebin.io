//go:build ee

package ee

import (
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster"
	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
)

func TestClusterViewReplicas(t *testing.T) {
	st := func(site string, state dbreplica.State, reason dbreplica.Reason) dbreplica.Status {
		return dbreplica.Status{Site: site, Service: "db", State: state, Reason: reason}
	}
	c := &cluster.Currency{
		DatabaseCounts: map[dbreplica.State]int{dbreplica.Replicating: 3, dbreplica.Broken: 1},
		Databases: []dbreplica.Status{st("aaaa", dbreplica.Broken, dbreplica.ReasonDiverged), st("bbbb", dbreplica.Replicating, ""),
			st("cccc", dbreplica.None, dbreplica.ReasonPostgres), st("dddd", dbreplica.None, dbreplica.ReasonOff)},
	}
	label, class, list, more := clusterReplicas(c)
	if label != "3 of 4" || class != "bad" || more != 0 || len(list) != 4 {
		t.Fatalf("%q %q %d %+v", label, class, more, list)
	}
	for i, want := range []string{"broken: " + dbreplica.ReasonDiverged.Text(), "replicating", "no replica (PostgreSQL)",
		"no replica (the operator turned it off), copied as files"} {
		if list[i].Text != want {
			t.Errorf("entry %d: %q, want %q", i, list[i].Text, want)
		}
	}
	aside := st("aaaa", dbreplica.Replicating, "")
	aside.Aside = "state.json.unreadable-0123abcd"
	if got := replicaText(aside); got != "replicating; a record of it could not be read and was set aside: "+aside.Aside {
		t.Errorf("a record set aside: %q", got)
	}
	behind := st("aaaa", dbreplica.Replicating, "")
	behind.Behind = 2 * time.Minute
	label, class, list, more = clusterReplicas(&cluster.Currency{
		DatabaseCounts: map[dbreplica.State]int{dbreplica.Replicating: 150}, Databases: []dbreplica.Status{behind}})
	if label != "150 of 150" || class != "warn" || more != 149 || list[0].Text != "replicating, 2m behind" {
		t.Errorf("%q %q %d %+v", label, class, more, list)
	}
}

func TestClusterViewWithAnOlderNode(t *testing.T) {
	for _, tc := range []struct {
		c    *cluster.Currency
		want string
	}{{nil, "—"}, {&cluster.Currency{}, "—"}, {&cluster.Currency{DatabasesUnknown: true}, "not known yet"}} {
		if label, class, list, more := clusterReplicas(tc.c); label != tc.want || class != "off" || len(list) != 0 || more != 0 {
			t.Errorf("%+v: %q %q %v %d", tc.c, label, class, list, more)
		}
	}
}

func TestClusterViewNamesHeldSitesAndKeptCopies(t *testing.T) {
	day := time.Date(2026, 12, 20, 23, 0, 0, 0, time.UTC)
	names := []string{"node-a", "node-b"}
	cur := []*cluster.Currency{
		{Held: []cluster.HeldSite{{Site: "aaaa", Folder: "db", Reason: dbreplica.ReasonNoCopy, Since: day, Error: "open /secret"}},
			KeptCount: 1, KeptCopies: []cluster.KeptCopy{{Site: "bbbb", Folder: "db", Name: "kept-1", Bytes: 2048, Since: day, Why: dbreplica.ReasonReplaced}}},
		{KeptCount: 30, KeptUnknown: true, KeptCopies: []cluster.KeptCopy{{Site: "cccc", Folder: "db", Name: "kept-2", SizeUnknown: true, Since: day,
			Why: dbreplica.ReasonDiverged, Waits: true}}},
	}
	held, kept, warnings := clusterDatabaseLists(names, cur)
	if len(held) != 1 || held[0].Node != "node-a" || held[0].Text != dbreplica.ReasonNoCopy.Text() {
		t.Errorf("held %+v", held)
	}
	if len(kept) != 2 || kept[0].Site != "cccc" || !kept[0].Waits || kept[0].Size != "size not known yet" || kept[1].Day != "2026-12-20" || kept[1].Size != "2.0 KB" {
		t.Errorf("kept %+v", kept)
	}
	all := strings.Join(warnings, "\n")
	if !strings.Contains(all, "node-b cannot list all its database copies") || !strings.Contains(all, "29 more database copies on node-b") {
		t.Errorf("warnings %q", warnings)
	}
}

func TestClusterPageShowsTheDatabases(t *testing.T) {
	app, err := fs.ReadFile(uiFS, "ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"c.held", "c.kept", "c.from_replica", "n.databases", "n.replica_state"} {
		if !strings.Contains(string(app), want) {
			t.Errorf("app.js lacks %s", want)
		}
	}
}

func TestTheEditPageSaysTheDatabaseNotes(t *testing.T) {
	js, err := os.ReadFile("../web/static/edit.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, word := range []string{"persisted-settings", "own-replication", "not-innodb", "no-account", "init-connect", "events-off"} {
		if !strings.Contains(string(js), `"`+word+`":`) {
			t.Errorf("edit.js has no text for %s", word)
		}
	}
}
