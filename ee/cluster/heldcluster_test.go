//go:build ee

package cluster

import (
	"cmp"
	"context"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/containers"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/store"
)

// filesBelow maps the files below dir to their content; empty when it is
// missing.
func filesBelow(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		b, err := os.ReadFile(p)
		rel, _ := filepath.Rel(dir, p)
		out[filepath.ToSlash(rel)] = string(b)
		return err
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return out
}

// siteMetaOf is the site's meta.json on a node, as it is now.
func siteMetaOf(t *testing.T, n *testNode, site string) store.Meta {
	t.Helper()
	root, err := os.OpenRoot(n.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	m, _, err := siteMeta(root, site)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// A writer that takes its replica over passes through states in which the site's
// folder has nothing, or part of the database. Another node that asks in any of
// them keeps every file it has, and still gets the site's settings.
func TestAThirdNodeKeepsItsFilesWhileTheWriterHolds(t *testing.T) {
	t.Parallel()
	w, fs, root := bootCluster(t, 2, quietRuns)
	for _, f := range fs {
		waitSynced(t, w, f, 2*time.Minute)
	}
	c, st := root.Sites["container"], root.Store
	unit, folder := store.SiteUnit(c.ViewID), inSite(w.dir, c.ViewID, "db")
	has := filesBelow(t, inSite(fs[0].dir, c.ViewID))
	if len(has) == 0 || has["db/ibdata1"] == "" {
		t.Fatalf("the followers have %d files, and no database", len(has))
	}
	away := filepath.Join(t.TempDir(), "db")

	saveRecord(t, w.dir, c.ViewID, aReplica("db", time.Now()))
	for _, step := range []struct {
		name string
		do   func() error
	}{
		{"the folder is missing", func() error { return os.Rename(folder, away) }},
		{"the folder is reserved", func() error { return os.WriteFile(folder, nil, 0o600) }},
		{"the database is half-way", func() error {
			return cmp.Or(os.Remove(folder), os.Mkdir(folder, 0o755), os.WriteFile(filepath.Join(folder, "undo_001"), []byte("a part"), 0o600))
		}},
		{"locked meanwhile", func() error {
			_, err := st.SetLock(c, &store.SiteLock{At: time.Now().UTC(), By: store.LockByAdmin, Reason: "meanwhile"})
			return err
		}},
		{"the database is in place, and its record too", func() error {
			return os.WriteFile(filepath.Join(folder, "ibdata1"), []byte("the replica's"), 0o600)
		}},
	} {
		if err := step.do(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		// Its settings arrive with the answer that holds the files back, so once
		// they are here, the node has asked in this state.
		if err := st.Update(c, func(m *store.Meta) error { m.Name = step.name; return nil }); err != nil {
			t.Fatal(err)
		}
		for _, f := range fs {
			waitFor(t, time.Minute, f.node.Self().Name+" to have asked: "+step.name, func() bool { return siteMetaOf(t, f, c.ViewID).Name == step.name })
			if got := filesBelow(t, inSite(f.dir, c.ViewID)); !maps.Equal(got, has) {
				t.Fatalf("%s: %s lost files of the site: it has %d, and had %d", step.name, f.node.Self().Name, len(got), len(has))
			}
			if p := f.node.Replica().Progress().Pending; len(p) != 1 || p[0].Unit != unit {
				t.Errorf("%s: %s has pending %+v, want the site only", step.name, f.node.Self().Name, p)
			}
			if locked := siteMetaOf(t, f, c.ViewID).Locked != nil; locked != (siteMetaOf(t, w, c.ViewID).Locked != nil) {
				t.Errorf("%s: on %s locked = %v", step.name, f.node.Self().Name, locked)
			}
		}
	}

	w.node.heldRound() // as in every minute: it is still held back
	if err := dbreplica.RemoveRecord(w.dir, c.ViewID, "db"); err != nil {
		t.Fatal(err)
	}
	w.node.heldRound()
	for _, f := range fs {
		waitSynced(t, w, f, 2*time.Minute)
		if got := filesBelow(t, inSite(f.dir, c.ViewID, "db")); len(got) != 2 || got["ibdata1"] != "the replica's" {
			t.Errorf("once the writer has the database, %s has %d files of it", f.node.Self().Name, len(got))
		}
	}
}

// changeSite changes the site on its writer as its owner does, or the manager of
// its project, and tells the followers. It waits until each has asked.
func changeSite(t *testing.T, w *testNode, fs []*testNode, site, name string, change func(files string, m *store.Meta)) {
	t.Helper()
	s, err := w.st.ByViewID(site)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.st.Update(s, func(m *store.Meta) error {
		m.Name = name
		change(s.FilesDir(), m)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w.node.heldRound() // as in every minute
	for _, f := range fs {
		waitFor(t, time.Minute, f.node.Self().Name+" to have asked: "+name, func() bool { return siteMetaOf(t, f, site).Name == name })
	}
}

func readsCompose(r *rig) {
	for _, set := range []*func(*Options){&r.writerOpts, &r.followerOpts} {
		was := *set
		*set = func(o *Options) {
			if was != nil {
				was(o)
			}
			o.ComposeServices = containers.ComposeServices
		}
	}
}

// failedStarts are what a start that failed, and an owner who looks for the
// reason, leave of a project.
var failedStarts = []struct {
	name   string
	change func(files string, m *store.Meta)
}{
	{"a failed start", func(_ string, m *store.Meta) {
		m.Container.Status, m.Container.Message = store.ContainerError, "no space left on device"
	}},
	{"a broken compose file", func(files string, m *store.Meta) {
		os.WriteFile(filepath.Join(files, store.ComposeFile), []byte("services: ["), 0o644)
	}},
	{"no compose file", func(files string, m *store.Meta) {
		os.Remove(filepath.Join(files, store.ComposeFile))
	}},
}

// The writer lacks a site's database, and a start of its project fails. The two
// other nodes keep the database, the only complete ones there are.
func TestAFailedStartTakesNoDatabaseFromTheOthers(t *testing.T) {
	t.Parallel()
	w, fs, root := bootCluster(t, 2, quietRuns, readsCompose)
	id := root.Sites["container"].ViewID
	at := time.Now().UTC()
	changeSite(t, w, fs, id, "with its database", func(files string, m *store.Meta) {
		m.Container.AppliedAt = &at
		m.Container.Services = []store.ContainerService{{Name: "db", Image: "mysql-8.4", Volumes: []string{"db:/var/lib/mysql"}}}
		os.WriteFile(filepath.Join(files, store.ComposeFile), []byte(composeWithDB), 0o644)
	})
	for _, f := range fs {
		waitSynced(t, w, f, 2*time.Minute)
	}
	has := filesBelow(t, inSite(fs[0].dir, id, "db"))
	if len(has) == 0 {
		t.Fatal("the followers have no database")
	}
	if err := os.RemoveAll(inSite(w.dir, id, "db")); err != nil {
		t.Fatal(err)
	}
	for _, step := range failedStarts {
		changeSite(t, w, fs, id, step.name, step.change)
		for _, f := range fs {
			if got := filesBelow(t, inSite(f.dir, id, "db")); !maps.Equal(got, has) {
				t.Fatalf("%s: %s has %d files of the database, and had %d", step.name, f.node.Self().Name, len(got), len(has))
			}
		}
	}
	if _, ok, err := dbreplica.Load(w.dir, id, "db"); ok || err != nil {
		t.Errorf("a record on a node that was the writer all along: %v, %v", ok, err)
	}
	if held := w.node.HeldSites(); len(held) != 1 || held[0].Site != id || held[0].Folder != "db" || held[0].Reason != dbreplica.ReasonNoCopy {
		t.Errorf("HeldSites = %+v", held)
	}
}

// The writer that went away had already failed to start the project, so no node
// has in meta.json that there is a database. The one that is promoted lacks it.
// The third one keeps it, whatever happens to the project on the new writer,
// until a person gives it up.
func TestAPromotedNodeTakesNoDatabaseFromAThird(t *testing.T) {
	t.Parallel()
	c := bootRoles(t, 2, readsCompose)
	w, tn, f := c.node("node-w"), c.node("node-f1"), c.node("node-f2")
	id := c.root.Sites["container"].ViewID
	at := time.Now().Add(-time.Hour).UTC()
	changeSite(t, w, []*testNode{tn, f}, id, "its start failed", func(files string, m *store.Meta) {
		m.Container.AppliedAt = &at
		emptied(m)
		os.WriteFile(filepath.Join(files, store.ComposeFile), []byte(composeWithDB), 0o644)
	})
	waitSynced(t, w, tn, 2*time.Minute)
	waitSynced(t, w, f, 2*time.Minute)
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

	for _, step := range append(slices.Clone(failedStarts), []struct {
		name   string
		change func(files string, m *store.Meta)
	}{
		{"a compose file without the database", func(files string, m *store.Meta) {
			os.WriteFile(filepath.Join(files, store.ComposeFile), []byte(composeWithoutDB), 0o644)
		}},
		{"a new database", func(files string, m *store.Meta) {
			now := time.Now().UTC()
			m.Container.AppliedAt, m.Container.Status = &now, store.ContainerRunning
			m.Container.Services = []store.ContainerService{{Name: "db", Image: "mysql-8.4", Volumes: []string{"db:/var/lib/mysql"}}}
			os.MkdirAll(filepath.Join(files, "db"), 0o755)
			os.WriteFile(filepath.Join(files, "db", "ibdata1"), []byte("new and empty"), 0o600)
		}},
	}...) {
		changeSite(t, tn, []*testNode{f}, id, step.name, step.change)
		if got := filesBelow(t, inSite(f.dir, id, "db")); !maps.Equal(got, has) {
			t.Fatalf("%s: the third node has %d files of the database, and had %d", step.name, len(got), len(has))
		}
	}
	if held := tn.node.HeldSites(); len(held) != 1 || held[0].Site != id || held[0].Folder != "db" || held[0].Reason != dbreplica.ReasonNoCopy {
		t.Errorf("HeldSites = %+v", held)
	}
	if out, err := forget(t, tn.dir, "yes\n", id); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	waitFor(t, time.Minute, "the third node to have what the writer has", func() bool {
		return maps.Equal(filesBelow(t, inSite(f.dir, id, "db")), map[string]string{"ibdata1": "new and empty"})
	})
}

// The same with a compose file that is broken when the node is promoted: nobody
// knows then what the project has. Whoever repairs it, with the database or
// without, says nothing of what the third node has.
func TestARepairedComposeFileTakesNoDatabaseFromAThird(t *testing.T) {
	t.Parallel()
	c := bootRoles(t, 2, readsCompose)
	w, tn, f := c.node("node-w"), c.node("node-f1"), c.node("node-f2")
	id := c.root.Sites["container"].ViewID
	at := time.Now().Add(-time.Hour).UTC()
	changeSite(t, w, []*testNode{tn, f}, id, "its compose file is broken", func(files string, m *store.Meta) {
		m.Container.AppliedAt = &at
		emptied(m)
		os.WriteFile(filepath.Join(files, store.ComposeFile), []byte("services: ["), 0o644)
	})
	waitSynced(t, w, tn, 2*time.Minute)
	waitSynced(t, w, f, 2*time.Minute)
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
	for _, step := range []struct {
		name   string
		change func(files string, m *store.Meta)
	}{
		{"repaired without the database", func(files string, m *store.Meta) {
			os.WriteFile(filepath.Join(files, store.ComposeFile), []byte(composeWithoutDB), 0o644)
		}},
		{"repaired with it", func(files string, m *store.Meta) {
			os.WriteFile(filepath.Join(files, store.ComposeFile), []byte(composeWithDB), 0o644)
		}},
		{"with a new database", func(files string, m *store.Meta) {
			now := time.Now().UTC()
			m.Container.AppliedAt, m.Container.Status = &now, store.ContainerRunning
			m.Container.Services = []store.ContainerService{{Name: "db", Image: "mysql-8.4", Volumes: []string{"db:/var/lib/mysql"}}}
			os.MkdirAll(filepath.Join(files, "db"), 0o755)
			os.WriteFile(filepath.Join(files, "db", "ibdata1"), []byte("new and empty"), 0o600)
		}},
	} {
		changeSite(t, tn, []*testNode{f}, id, step.name, step.change)
		if got := filesBelow(t, inSite(f.dir, id, "db")); !maps.Equal(got, has) {
			t.Fatalf("%s: the third node has %d files of the database, and had %d", step.name, len(got), len(has))
		}
	}
}

// A held site keeps no node from joining, also when the writer cannot tell
// whether its database is complete.
func TestANodeThatJoinsServesEverythingButTheHeldSite(t *testing.T) {
	t.Parallel()
	w, _, root := bootCluster(t, 0, quietRuns)
	id := root.Sites["container"].ViewID
	why := store.SiteUnit(id) + " cannot be applied: "
	records := filepath.Join(w.dir, "cluster", "node", "replicas", id)
	putFile(t, records, "no folder")
	if ready, err := w.node.siteReady(id); ready || err == nil {
		t.Fatalf("the records can be listed: %v, %v", ready, err)
	}

	var r rig
	quietRuns(&r)
	dir := t.TempDir()
	spec, _ := r.spec(t, "node-f1", dir, freeAddr(t), nil)
	if _, err := Join(context.Background(), dir, joinCfg(w, newToken(t, w), "node-f1", spec.address), ""); err != nil {
		t.Fatal(err)
	}
	f := bootNodeAt(t, spec, r.followerOptions())
	st, err := store.NewFollower(dir, rigBase, 64<<20, 1000)
	if err != nil {
		t.Fatal(err)
	}
	setAPI(t, f, st, nil)
	serveOn(t, w, w, f)

	serves := func(when string) {
		t.Helper()
		waitFor(t, 2*time.Minute, "the node to name the site, "+when, func() bool {
			f.node.PollOnce(context.Background())
			return f.node.Currency().InRotation && slices.ContainsFunc(f.node.Currency().Reasons, func(r string) bool { return strings.HasPrefix(r, why) })
		})
		if code := authzStatus(f, root.Sites["spa"].ViewID+"."+rigView, "/"); code != http.StatusOK {
			t.Errorf("%s: another site = %d", when, code)
		}
		if f.node.Serves(id) {
			t.Errorf("%s: it serves the site", when)
		}
	}
	serves("while the writer cannot tell")
	if err := os.Remove(records); err != nil {
		t.Fatal(err)
	}
	saveRecord(t, w.dir, id, aReplica("db", time.Now()))
	w.node.Journal().Mark(store.SiteUnit(id), true)
	serves("while the writer takes the database over")
	w.node.heldRound()
	if err := dbreplica.RemoveRecord(w.dir, id, "db"); err != nil {
		t.Fatal(err)
	}
	w.node.heldRound()
	waitSynced(t, w, f, 2*time.Minute)
	waitFor(t, time.Minute, "the site to be served", func() bool { return f.node.Serves(id) })
}

// Holding a site back keeps its files where they are, and not a site that was
// deleted. That one leaves the other nodes, and the list, while its record
// waits for the clean-up. The dumps a node has of its databases go with it.
func TestAHeldSiteStillSaysThatItIsGone(t *testing.T) {
	t.Parallel()
	w, fs, root := bootCluster(t, 1, quietRuns)
	f := fs[0]
	waitSynced(t, w, f, 2*time.Minute)
	c := root.Sites["container"]
	saveRecord(t, w.dir, c.ViewID, aReplica("db", time.Now()))
	w.node.heldRound()
	if held := w.node.HeldSites(); len(held) != 1 || held[0].Site != c.ViewID {
		t.Fatalf("HeldSites = %+v", held)
	}
	if gone, err := f.node.SiteGone(c.ViewID); gone || err != nil {
		t.Errorf("gone %v, %v while the writer has it", gone, err)
	}
	dumps := filepath.Join(f.dir, "db-restore", c.ViewID)
	putFile(t, filepath.Join(dumps, "db.mysql.sql.unused-1767225600"), "from when this node was the writer")
	if err := root.Store.Delete(c); err != nil {
		t.Fatal(err)
	}
	waitFor(t, time.Minute, "the site to leave the follower", func() bool {
		_, err := os.Lstat(filepath.Join(f.dir, "sites", c.ViewID))
		return os.IsNotExist(err)
	})
	waitSynced(t, w, f, time.Minute)
	if _, err := os.Lstat(dumps); !os.IsNotExist(err) {
		t.Errorf("the dumps of the site's databases: %v", err)
	}
	for _, n := range []*testNode{w, f} {
		if gone, err := n.node.SiteGone(c.ViewID); !gone || err != nil {
			t.Errorf("on %s: gone %v, %v", n.node.Self().Name, gone, err)
		}
	}
	w.node.heldRound()
	if held := w.node.HeldSites(); len(held) != 0 {
		t.Errorf("HeldSites = %+v for a site that is gone", held)
	}
	if gone, err := f.node.SiteGone(ids.New()); !gone || err != nil {
		t.Errorf("a site nobody has: gone %v, %v", gone, err)
	}
}

// The command runs beside the node. The other nodes keep their copy until it
// did, and have what the writer has soon after. That the command tells the node
// is TestForgetLetsAnEmptyDatabaseStart's: a node asks again by itself, too.
func TestForgetReachesTheOtherNodes(t *testing.T) {
	t.Parallel()
	w, fs, root := bootCluster(t, 1, quietRuns)
	f := fs[0]
	waitSynced(t, w, f, 2*time.Minute)
	c := root.Sites["container"]
	if err := os.RemoveAll(inSite(w.dir, c.ViewID, "db")); err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC()
	if err := root.Store.Update(c, func(m *store.Meta) error {
		m.Name, m.Container.AppliedAt = "without its database", &at
		m.Container.Services = []store.ContainerService{{Name: "db", Image: "mysql-8.4", Volumes: []string{"db:/var/lib/mysql"}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, time.Minute, "the follower to have asked", func() bool { return siteMetaOf(t, f, c.ViewID).Name == "without its database" })
	if got := filesBelow(t, inSite(f.dir, c.ViewID, "db")); len(got) == 0 {
		t.Fatal("the follower lost its copy of the database")
	}
	if out, err := forget(t, w.dir, "yes\n", c.ViewID); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	waitFor(t, 30*time.Second, "the follower to have what the writer has", func() bool {
		return len(f.node.Replica().Progress().Pending) == 0 && len(filesBelow(t, inSite(f.dir, c.ViewID, "db"))) == 0
	})
	waitSynced(t, w, f, time.Minute)
}
