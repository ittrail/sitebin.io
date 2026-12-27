//go:build ee

package cluster

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/internal/store"
)

// oldWriter leaves on m that it wrote epoch 1 and that the cluster went on
// with the entries, the last writer being w.
func oldWriter(t *testing.T, m, w member, entries ...EpochEntry) {
	t.Helper()
	writeSegment(t, m.dir, 1, 1, nil)
	rewriteState(t, m.dir, func(s *State) {
		for i := range entries {
			entries[i].Writer = w.id.NodeID
		}
		s.Epoch, s.Writer, s.Revision = entries[len(entries)-1].Epoch, w.id.NodeID, s.Revision+1
		s.History = append(s.History, entries...)
	})
}

func TestAfterHandoverRunsBeforeReplication(t *testing.T) {
	t.Parallel()
	ms := clusterOf(t, "node-w", "node-f")
	oldWriter(t, ms[1], ms[0], EpochEntry{Epoch: 2, Kind: KindSwitchover, FromEpoch: 1})
	const site, folder = "aaaaaaaaaaaaaaaaaaaaaaaaaa", "db"
	if err := dbreplica.SetStarted(ms[1].dir, site, folder); err != nil {
		t.Fatal(err)
	}
	calls := 0
	f := bootNode(t, ms[1].dir, ms[1].addr, Options{AfterHandover: func(_ context.Context, known func(string) error) error {
		calls++
		// What it noted as the writer says which databases to leave alone.
		if is, err := dbreplica.Started(ms[1].dir, site, folder); err != nil || !is {
			t.Errorf("what this node noted is gone already: %v %v", is, err)
		}
		if err := known(site); err != nil {
			t.Error(err)
		}
		return nil
	}})
	if !f.node.Follower() || calls != 1 {
		t.Fatalf("follower %v, %d call(s)", f.node.Follower(), calls)
	}
	if is, err := dbreplica.Started(ms[1].dir, site, folder); err != nil || is {
		t.Errorf("what this node started is not forgotten: %v %v", is, err)
	}
}

// A site whose record could not be put back is not copied here.
func TestASiteThatAfterHandoverHoldsIsNotKnown(t *testing.T) {
	t.Parallel()
	ms := clusterOf(t, "node-w", "node-f")
	oldWriter(t, ms[1], ms[0], EpochEntry{Epoch: 2, Kind: KindSwitchover, FromEpoch: 1})
	const held, other = "aaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbb"
	f := bootNode(t, ms[1].dir, ms[1].addr, Options{AfterHandover: func(context.Context, func(string) error) error {
		return errors.Join(errors.New("one that holds nothing"), dbreplica.SiteErrors{held: errors.New("the record is not saved")})
	}})
	if f.node.DatabasesKnown(held) == nil {
		t.Error("the held site is known")
	}
	if err := f.node.DatabasesKnown(other); err != nil {
		t.Error(err)
	}
}

func TestKeepDatabasesNotAfterAPromotion(t *testing.T) {
	t.Parallel()
	for name, entries := range map[string][]EpochEntry{
		"promoted":                           {{Epoch: 2, Kind: KindPromote, FromEpoch: 1}},
		"restored":                           {{Epoch: 2, Kind: KindRestore}},
		"promoted after the switchover":      {{Epoch: 2, Kind: KindSwitchover, FromEpoch: 1}, {Epoch: 3, Kind: KindPromote, FromEpoch: 2}},
		"a switchover of a later epoch":      {{Epoch: 2, Kind: KindPromote, FromEpoch: 1}, {Epoch: 3, Kind: KindSwitchover, FromEpoch: 2}},
		"an epoch written that is not below": {{Epoch: 2, Kind: KindSwitchover, FromEpoch: 1}},
		"the history does not say it":        {{Epoch: 3, Kind: KindSwitchover, FromEpoch: 2}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ms := clusterOf(t, "node-w", "node-f")
			oldWriter(t, ms[1], ms[0], entries...)
			if name == "an epoch written that is not below" {
				writeSegment(t, ms[1].dir, 2, 1, nil)
			}
			f := bootNode(t, ms[1].dir, ms[1].addr, Options{AfterHandover: func(context.Context, func(string) error) error {
				t.Error("AfterHandover ran")
				return nil
			}})
			if !f.node.Follower() {
				t.Fatal("not a follower")
			}
		})
	}
}

func TestSetAsideSites(t *testing.T) {
	dir := t.TempDir()
	const a, b = "aaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbb"
	if got, err := SetAsideSites(dir); err != nil || len(got) != 0 {
		t.Fatalf("with none: %v %v", got, err)
	}
	const name = "1-20261225T000000Z"
	if err := os.MkdirAll(abs(dir, DivergedDir+"/"+name), 0o700); err != nil {
		t.Fatal(err)
	}
	put := func(s string) {
		t.Helper()
		if err := os.WriteFile(abs(dir, DivergedDir+"/"+name+"/set-aside.json"), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	put(`{"epoch":1,"units":["` + store.SiteUnit(a) + `","` + store.SiteStatsUnit(b) + `"],"node":"n"}`)
	if got, err := SetAsideSites(dir); err != nil || !got[a] || got[b] {
		t.Fatalf("%v %v", got, err)
	}
	put("{")
	if _, err := SetAsideSites(dir); err == nil {
		t.Error("a set-aside that cannot be read is not said")
	}
}

// That a database did not start with the settings is taken back by hand, on the
// follower and on the writer, whose database it was.
func TestReplicaOnTakesTheRefusalBack(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "node-w", "node-t")
	for _, name := range []string{"node-t", "node-w"} {
		dir := f.dir[name]
		site := mysqlSite(t, dir)
		if name == "node-w" {
			if _, err := replicaSwitch(t, dir, "on", site); err == nil {
				t.Error("the writer keeps no replicas, and there is nothing to take back")
			}
		}
		if err := dbreplica.SetNote(dir, site, "db", dbreplica.NoteRefused, "x"); err != nil {
			t.Fatal(err)
		}
		out, err := replicaSwitch(t, dir, "on", site)
		if err != nil || !strings.Contains(out, "next start") {
			t.Errorf("%s: %v: %s", name, err, out)
		}
		if _, there, err := dbreplica.ReadNote(dir, site, "db", dbreplica.NoteRefused); err != nil || there {
			t.Errorf("%s: the note is there %v, %v", name, there, err)
		}
	}
}
