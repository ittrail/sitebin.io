//go:build ee

package cluster

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/store"
)

// unmount leaves the data folder dir as an unmounted disk of sites/ does: with
// an empty folder in its place. back mounts it again.
func unmount(t *testing.T, dir string) (back func()) {
	t.Helper()
	sites, away := filepath.Join(dir, "sites"), filepath.Join(dir, "sites-away")
	if err := errors.Join(os.Rename(sites, away), os.Mkdir(sites, 0o755)); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := errors.Join(os.RemoveAll(sites), os.Rename(away, sites)); err != nil {
			t.Fatal(err)
		}
	}
}

// linked gives a site its entry of the edit index, and answers the entry.
func linked(t *testing.T, dir, site string) string {
	t.Helper()
	link := filepath.Join(dir, "edit-index", ids.NewEditID())
	if err := errors.Join(os.MkdirAll(filepath.Dir(link), 0o755), os.Symlink("../sites/"+site, link)); err != nil {
		if runtime.GOOS == "windows" {
			t.Skip("no right to make a symbolic link: ", err)
		}
		t.Fatal(err)
	}
	return link
}

// What a node has of a site's databases ends with the site, and a site whose
// folder is missing was not deleted while the edit index names it: neither when
// all are missing, nor when some of the others are there again. The writer's word
// does not change that.
func TestMissingSitesKeepTheirDatabases(t *testing.T) {
	t.Parallel()
	for name, there := range map[string]func(r *keptRig){
		"an empty folder":         func(*keptRig) {},
		"no folder":               func(r *keptRig) { _ = os.Remove(filepath.Join(r.dir, "sites")) },
		"what a disk begins with": func(r *keptRig) { _ = os.Mkdir(filepath.Join(r.dir, "sites", "lost+found"), 0o700) },
		"others are there again":  func(r *keptRig) { linked(r.t, r.dir, mysqlSite(r.t, r.dir)) },
	} {
		for role, c := range map[string]struct{ follower, off bool }{
			"follower": {true, false}, "follower without containers": {true, true}, "writer": {false, false}, "writer without containers": {false, true},
		} {
			t.Run(name+", "+role, func(t *testing.T) {
				t.Parallel()
				r := newKeptRig(t, c.follower)
				r.off = c.off
				r.open()
				r.writer = func() (bool, error) { return false, errSiteUnknown }
				link := linked(t, r.dir, r.site)
				copy := r.diverged()
				saveRecord(t, r.dir, r.site, aReplica("db", r.start))
				if err := errors.Join(dbreplica.NoteNotHere(r.dir, r.site, "db"), dbreplica.SetSiteStarted(r.dir, r.site)); err != nil {
					t.Fatal(err)
				}
				has := func(when string, want bool) {
					t.Helper()
					noted, err := dbreplica.DatabaseSites(r.dir)
					_, listed := listedNotHereAll(t, r.dir)[r.site]
					if err != nil || slices.Contains(noted, r.site) != want || listed != want {
						t.Errorf("%s: noted down %v, on the list %v, %v; want %v\n%s", when, noted, listed, err, want, r.logs.String())
					}
				}
				back := unmount(t, r.dir)
				there(r)
				for _, d := range []time.Duration{0, 31 * aDay, 45 * aDay} {
					r.at(d)
					if gone, err := r.n.SiteGone(r.site); gone || err == nil {
						t.Fatalf("on day %d: gone %v, %v", d/aDay, gone, err)
					}
				}
				r.requireThere(copy, "while the sites are missing")
				if _, ok, err := dbreplica.Load(r.dir, r.site, "db"); !ok || err != nil {
					t.Errorf("the record: %v, %v", ok, err)
				}
				has("while the sites are missing", true)
				if _, err := os.Lstat(filepath.Join(r.dir, "sites")); err != nil {
					_ = os.Mkdir(filepath.Join(r.dir, "sites"), 0o755)
				}
				back()
				if gone, err := r.n.SiteGone(r.site); gone || err != nil {
					t.Errorf("with the sites back: gone %v, %v", gone, err)
				}

				// One that is really deleted takes everything along.
				linked(t, r.dir, mysqlSite(t, r.dir))
				if err := errors.Join(os.Remove(link), os.RemoveAll(filepath.Join(r.dir, "sites", r.site))); err != nil {
					t.Fatal(err)
				}
				r.at(45*aDay + time.Hour)
				r.requireGone(copy, "after its site was deleted")
				if c.follower || c.off { // elsewhere the containers' side does that
					has("after the site was deleted", false)
				}
			})
		}
	}
}

func listedNotHereAll(t *testing.T, dir string) map[string][]string {
	t.Helper()
	all, err := dbreplica.ListNotHere(dir)
	if err != nil {
		t.Fatal(err)
	}
	return all
}

// The look for the databases that a new writer lacks is done once. One at an
// empty folder finds none, so it is no look: the node does not start, and looks
// again with the disk back.
func TestTheLookForMissingDatabasesWaitsForTheSites(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{KindPromote, KindRestore} {
		dir := aWriter(t, kind)
		lost, open := mysqlSite(t, dir), mysqlSite(t, dir, emptied)
		linked(t, dir, lost)
		putFile(t, inSite(dir, open, store.ComposeFile), "services: [")
		back := unmount(t, dir)
		if err := starts(t, dir, true, nil); !errors.Is(err, store.ErrSitesLost) {
			t.Errorf("%s: the start without the sites: %v, want ErrSitesLost", kind, err)
		}
		if c, ok, err := dbreplica.LoadChecked(dir); ok || err != nil {
			t.Errorf("%s: it has looked: %+v, %v", kind, c, err)
		}
		back()
		if err := starts(t, dir, true, nil); err != nil {
			t.Fatal(err)
		}
		if !notedDown(t, dir, lost) {
			t.Errorf("%s: with the sites back, the missing database is not noted down", kind)
		}

		// What an earlier look left open stays so.
		back = unmount(t, dir)
		if err := starts(t, dir, true, nil); err != nil {
			t.Errorf("%s: a later start: %v", kind, err)
		}
		back()
		if c, _, err := dbreplica.LoadChecked(dir); err != nil || !maps.EqualFunc(c.Open, map[string][]string{open: {}}, slices.Equal) {
			t.Errorf("%s: open is %v, %v", kind, c.Open, err)
		}
	}
}

// A round that finds no site while they are missing does not end what is held.
func TestAHeldSiteStaysHeldWhileTheSitesAreMissing(t *testing.T) {
	t.Parallel()
	var clk offsetClock
	w := loggedWriter(t, &clk, Options{})
	site := mysqlSite(t, w.dir)
	linked(t, w.dir, site)
	saveRecord(t, w.dir, site, aReplica("db", time.Now()))
	w.node.heldRound()
	back := unmount(t, w.dir)
	w.node.heldRound()
	if held := w.node.HeldSites(); len(held) != 1 || held[0].Site != site {
		t.Errorf("HeldSites = %+v", held)
	}
	if log := w.logs.String(); strings.Contains(log, "no longer held back") || !strings.Contains(log, "the sites are missing") {
		t.Errorf("logged:\n%s", log)
	}
	if out := statusText(t, w.dir); !strings.Contains(out, "the sites are missing") {
		t.Errorf("status:\n%s", out)
	}
	back()
}

// A node that leaves lists the databases that do not stay with it, by its sites.
// Without them it cannot, and nothing is removed.
func TestALeaveWaitsForTheSites(t *testing.T) {
	t.Parallel()
	w := newWriter(t, "node-w", Options{})
	dir := joinNode(t, w, "node-b", "auto", Options{}).dir
	site := mysqlSite(t, dir)
	linked(t, dir, site)
	saveRecord(t, dir, site, aReplica("db", time.Now()))
	back := unmount(t, dir)
	if _, err := leaveBy(t, dir, nil, "--delete-copies"); !errors.Is(err, store.ErrSitesLost) {
		t.Errorf("leave = %v, want ErrSitesLost", err)
	}
	if _, ok, err := dbreplica.Load(dir, site, "db"); !ok || err != nil {
		t.Errorf("the record: %v, %v", ok, err)
	}
	back()
	if _, err := leaveBy(t, dir, nil, "--delete-copies"); err != nil {
		t.Fatal(err)
	}
	if got := listedNotHere(t, dir, site); !slices.Equal(got, []string{"db"}) {
		t.Errorf("listed: %v", got)
	}
}

// The writer loses the disk of its sites while it runs, and once more before a
// start, which it refuses. The other node keeps the sites, the records and the
// copies of their databases, and goes on once the disk is back.
func TestAFollowerKeepsEverythingWhileTheWritersSitesAreMissing(t *testing.T) {
	t.Parallel()
	var rg rig
	quietRuns(&rg)
	w, fs, root := bootCluster(t, 1, quietRuns)
	f := fs[0]
	waitSynced(t, w, f, 2*time.Minute)
	c := root.Sites["container"]
	saveRecord(t, f.dir, c.ViewID, dbreplica.Record{Folder: "db", Service: "db", Files: true, State: dbreplica.None, Reason: dbreplica.ReasonNotInnoDB})
	putFile(t, copyPath(f.dir, c.ViewID, "d-89abcdef/ibdata1"), "what nobody else has")
	if err := dbreplica.Keep(f.dir, c.ViewID, "db", "d-89abcdef", dbreplica.Kept{Why: dbreplica.ReasonDiverged, Waits: true, Since: time.Now()}); err != nil {
		t.Fatal(err)
	}
	all := func() map[string]string {
		out := map[string]string{}
		for _, d := range []string{"sites", "edit-index", dbreplica.Dir} {
			for p, text := range filesBelow(t, abs(f.dir, d)) {
				if !strings.HasSuffix(p, ".json") || d == "sites" {
					out[d+": "+p] = text
				}
			}
		}
		return out
	}
	before := all()
	if len(before) < 5 {
		t.Fatalf("the follower has only %v", slices.Sorted(maps.Keys(before)))
	}
	keeps := func(when string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		if err := f.node.Replica().ReconcileNow(ctx); err == nil {
			t.Errorf("%s: the follower has reconciled", when)
		}
		f.node.keptRound(t.Context())
		if gone, err := f.node.SiteGone(c.ViewID); gone || err != nil {
			t.Errorf("%s: gone %v, %v", when, gone, err)
		}
		if now := all(); !maps.Equal(now, before) {
			t.Fatalf("%s: the follower had %d files and has %d\n%s", when, len(before), len(now), tail(f.logs.String()))
		}
		if _, ok, err := dbreplica.Load(f.dir, c.ViewID, "db"); !ok || err != nil {
			t.Errorf("%s: the record: %v, %v", when, ok, err)
		}
	}

	back := unmount(t, w.dir)
	keeps("while the writer runs")
	// The follower has lost its own, the index too, and asks the writer. That one
	// does not know, and says so.
	fback := unmount(t, f.dir)
	index, away := abs(f.dir, "edit-index"), abs(f.dir, "edit-index-away")
	if err := os.Rename(index, away); err != nil {
		t.Fatal(err)
	}
	if gone, err := f.node.SiteGone(c.ViewID); gone || !errors.Is(err, errNoSites) {
		t.Errorf("both have lost them: gone %v, %v", gone, err)
	}
	f.node.keptRound(t.Context())
	if err := errors.Join(os.RemoveAll(index), os.Rename(away, index)); err != nil {
		t.Fatal(err)
	}
	fback()
	keeps("after that")

	w.stop()
	ctx, cancel := context.WithCancel(t.Context())
	if n, err := bootIn(ctx, cancel, bootSpec{dir: w.dir, listen: w.addr, address: w.addr, health: freeAddr(t), logs: &syncBuf{}}, rg.writerOptions(), nil); err == nil {
		n.stop()
		t.Fatal("the writer started without its sites")
	} else if !strings.Contains(err.Error(), store.ErrSitesLost.Error()) {
		t.Fatalf("the start: %v", err)
	}
	keeps("while the writer does not start")

	back()
	w2 := bootNode(t, w.dir, w.addr, rg.writerOptions())
	rewire(w2, root)
	waitSynced(t, w2, f, 2*time.Minute)
	if err := root.Store.Delete(root.Sites["plain"]); err != nil {
		t.Fatal(err)
	}
	waitFor(t, time.Minute, "a site that is deleted now to leave the follower", func() bool {
		_, err := os.Lstat(filepath.Join(f.dir, "sites", root.Sites["plain"].ViewID))
		return os.IsNotExist(err)
	})
	waitSynced(t, w2, f, time.Minute)
	if gone, err := f.node.SiteGone(root.Sites["plain"].ViewID); !gone || err != nil {
		t.Errorf("a deleted site: gone %v, %v", gone, err)
	}
	if kept, err := dbreplica.ListKept(f.dir, c.ViewID); err != nil || len(kept) != 1 {
		t.Errorf("the copies: %+v, %v", kept, err)
	}
}
