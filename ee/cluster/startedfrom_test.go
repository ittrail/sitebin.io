//go:build ee

package cluster

import (
	"slices"
	"testing"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
)

// A database that started from a replica is no hot copy: one the take-over
// noted in this epoch, and one whose take-over is still due.
func TestStartedFromLeavesOutTheReplicas(t *testing.T) {
	clk := newFakeClock()
	w := openWriter(t, "node-w", Options{Now: clk.Now})
	taken, due, hot, earlier := mysqlSite(t, w.dir), mysqlSite(t, w.dir), mysqlSite(t, w.dir), mysqlSite(t, w.dir)
	if err := dbreplica.NoteFromReplica(w.dir, taken, "db", 2); err != nil {
		t.Fatal(err)
	}
	if err := dbreplica.NoteFromReplica(w.dir, earlier, "db", 1); err != nil {
		t.Fatal(err)
	}
	saveRecord(t, w.dir, due, aReplica("db", clk.Now()))
	sites := []string{taken, due, hot, earlier}
	got, n, err := w.node.StartedFrom(2, sites)
	want := []string{hot, earlier}
	slices.Sort(want)
	slices.Sort(got)
	if err != nil || n != 2 || !slices.Equal(got, want) {
		t.Errorf("hot %q, %d from a replica, %v; want %q and 2", got, n, err, want)
	}
}
