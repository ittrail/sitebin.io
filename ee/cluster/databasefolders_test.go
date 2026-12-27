//go:build ee

package cluster

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/internal/auth"
	"github.com/ittrail/sitebin.io/internal/store"
)

// A follower's replicator runs before the replicas are looked after. What it
// leaves out of a site is in the records, from its first request on, and a site
// whose record cannot be read waits; every other one is copied. Afterwards the
// answer that is set counts, and may change.
func TestDatabaseFoldersAreLeftOut(t *testing.T) {
	t.Parallel()
	w, fs, root := bootCluster(t, 1, quietRuns)
	f := fs[0]
	waitSynced(t, w, f, 2*time.Minute)
	c, plain := root.Sites["container"], root.Sites["plain"]
	at := func(n *testNode, s *store.Site, rel string) string {
		return filepath.Join(n.dir, "sites", s.ViewID, "files", filepath.FromSlash(rel))
	}
	write := func(s *store.Site, rel, text string) {
		t.Helper()
		if err := os.WriteFile(at(w, s, rel), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		w.node.Journal().Mark(store.SiteUnit(s.ViewID), true)
	}
	has := func(s *store.Site, rel string) bool {
		_, err := os.Lstat(at(f, s, rel))
		return err == nil
	}

	// This node has a replica, and its record cannot be read.
	saveRecord(t, f.dir, c.ViewID, aReplica("db", time.Now()))
	record := recordPath(f.dir, c.ViewID, "db")
	whole, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	putFile(t, record, "{")
	write(c, "app.js", "one")
	write(plain, "beside.txt", "two")
	waitFor(t, time.Minute, "the site without a replica", func() bool { return has(plain, "beside.txt") })
	waitFor(t, time.Minute, "the site with a replica being held back", func() bool {
		return strings.Contains(f.logs.String(), "which folders are left out of the site is not known")
	})
	if has(c, "app.js") || !has(c, "db/ibdata1") {
		t.Fatal("the site's files changed before it was known what is left out")
	}
	// Then it can, and nobody has said more.
	putFile(t, record, string(whole))
	waitFor(t, 2*time.Minute, "the site without its database's folder", func() bool { return has(c, "app.js") && !has(c, "db") })
	write(c, "app.js", "three")

	calls := make(chan repl.SiteCopy, 100)
	f.node.SetDatabaseFolders(func(site string) ([]string, error) {
		if site == c.ViewID {
			return []string{"db"}, nil
		}
		return nil, nil
	}, func(site string, cp repl.SiteCopy) {
		if site == c.ViewID {
			calls <- cp
		}
	})
	reported := func(what string) {
		t.Helper()
		select {
		case got := <-calls:
			if got.Changing || !slices.Equal(got.LeftOut, []string{"db"}) || slices.Contains(got.Folders, "db") {
				t.Fatalf("%s: reported %+v", what, got)
			}
		case <-time.After(2 * time.Minute):
			t.Fatalf("%s: nothing was reported\n%s", what, tail(f.logs.String()))
		}
	}
	reported("once it is known")
	if !has(c, "app.js") || has(c, "db") {
		t.Fatal("the site was not copied without its database folder")
	}
	f.node.RecheckSite(c.ViewID)
	reported("asked again")

	// Nothing is left out any more.
	f.node.SetDatabaseFolders(nil, nil)
	f.node.RecheckSite(c.ViewID)
	waitSynced(t, w, f, 2*time.Minute)
	if !has(c, "db/ibdata1") {
		t.Fatal("the folder did not come back")
	}

	// A site the writer is not ready to hand out keeps its copy until it is.
	f.node.SetSiteReady(func(string) (bool, error) { return false, nil }) // a follower hands out nothing
	w.node.SetSiteReady(func(site string) (bool, error) {
		if site == c.ViewID {
			return true, errors.New("test: the record cannot be read")
		}
		return true, nil
	})
	if err := os.RemoveAll(at(w, c, "db")); err != nil {
		t.Fatal(err)
	}
	f.node.RecheckSite(c.ViewID)
	waitFor(t, time.Minute, "the site being held back", func() bool {
		return strings.Contains(w.logs.String(), "held back from the followers")
	})
	if !has(c, "db/ibdata1") {
		t.Fatal("the folder went although the writer is not ready")
	}
	w.node.SetSiteReady(nil)
	f.node.RecheckSite(c.ViewID)
	waitFor(t, time.Minute, "the writer's own state of the site", func() bool { return !has(c, "db") })

	// The writer copies nothing, so it leaves nothing out.
	w.node.SetDatabaseFolders(nil, nil)
	w.node.RecheckSite(c.ViewID)
}

// requireRefusedForTheSite: the writer refuses a switch to target, forced or
// not, for the reason why, names the site it holds back, and says what an
// operator can do about it that loses nothing, or what it loses.
func requireRefusedForTheSite(t *testing.T, w *testNode, target, unit, why string) {
	t.Helper()
	for _, force := range []bool{false, true} {
		_, err := w.node.switchChecks(target, SwitchOptions{Force: force})
		if err == nil {
			t.Errorf("a switch to %s (force %v) is not refused", target, force)
			continue
		}
		_, held, _ := strings.Cut(err.Error(), "; this node holds ")
		if !strings.Contains(err.Error(), target+" is not promotable: ") || !strings.Contains(err.Error(), why) || !strings.HasPrefix(held, unit+" back ") {
			t.Errorf("a switch to %s (force %v): %v; want the reason %q, and %s held back", target, force, err, why, unit)
		}
		requireTheLosingWayLast(t, held, target)
	}
}

// A node that has the site a writer holds back goes on with its copy. Once it
// is too old for a promotion, the node names it, and so does the refused
// switch, with the ways on; one that is only late, and not held back, is named
// without them.
func TestASiteThatStaysNotReadyIsNamedByANodeThatHasIt(t *testing.T) {
	t.Parallel()
	var clk offsetClock
	w, fs, root := bootCluster(t, 1, quietRuns, func(r *rig) { r.version, r.fnow = "1.2.3", clk.Now })
	f := fs[0]
	waitSynced(t, w, f, 2*time.Minute)
	serveOn(t, w, w, f)
	id := root.Sites["container"].ViewID
	unit := store.SiteUnit(id)
	w.node.SetSiteReady(func(site string) (bool, error) { return site != id, nil })
	w.node.Journal().Mark(unit, true)
	waitFor(t, time.Minute, "only the site's files to be pending", func() bool {
		p := f.node.Replica().Progress().Pending
		return len(p) == 1 && p[0].Unit == unit && p[0].ContainerFiles
	})
	clk.off.Store(int64(ContainerDataLag))
	why := "container data more than 15 minutes behind: " + unit
	waitFor(t, time.Minute, "the writer to hear of it", func() bool {
		f.node.PollOnce(context.Background())
		pollOnce(t, w.node)
		_, err := w.node.switchChecks(f.node.Self().Name, SwitchOptions{})
		return err != nil && strings.Contains(err.Error(), why)
	})
	if cur := f.node.Currency(); !cur.InRotation || cur.Promotable || !slices.Contains(cur.Reasons, why) || !f.node.Serves(id) {
		t.Errorf("the follower: %+v; want it to serve every site, and not promotable", cur)
	}
	requireRefusedForTheSite(t, w, f.node.Self().Name, unit, why)

	w.node.SetSiteReady(nil)
	if _, err := w.node.switchChecks(f.node.Self().Name, SwitchOptions{}); err == nil || !strings.Contains(err.Error(), why) || strings.Contains(err.Error(), "this node holds") {
		t.Errorf("a switch while the copy is only late: %v; want a refusal that names the site alone", err)
	}
}

// The files of a held site may be the last copy of its database, wherever they
// are. A site that leaves container mode meanwhile, and so has nothing a
// container would still need, takes it from no node, and no node serves it as
// files. That costs the follower this one site only.
func TestAHeldSiteThatLeavesContainerModeLeavesItsDatabaseAlone(t *testing.T) {
	t.Parallel()
	w, fs, root := bootCluster(t, 1, quietRuns, func(r *rig) { r.version = "1.2.3" })
	f := fs[0]
	waitSynced(t, w, f, 2*time.Minute)
	serveOn(t, w, w, f)
	c := root.Sites["container"]
	unit := store.SiteUnit(c.ViewID)
	data := func(n *testNode) string { return filepath.Join(n.dir, "sites", c.ViewID, "files", "db", "ibdata1") }
	before, err := os.ReadFile(data(f))
	if err != nil {
		t.Fatal(err)
	}
	var ready atomic.Bool
	w.node.SetSiteReady(func(site string) (bool, error) { return site != c.ViewID || ready.Load(), nil })
	away := filepath.Join(t.TempDir(), "db")
	if err := os.Rename(filepath.Dir(data(w)), away); err != nil {
		t.Fatal(err)
	}
	if err := root.Store.Update(c, func(m *store.Meta) error {
		m.Mode, m.Container.Enabled = store.ModeWebserver, false
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, time.Minute, "the follower to name the site", func() bool {
		return slices.ContainsFunc(f.node.Currency().Reasons, func(r string) bool {
			return strings.HasPrefix(r, unit+" cannot be applied: ") && strings.Contains(r, "container mode")
		})
	})
	time.Sleep(ServingLag + time.Second) // past it, a change that is not applied makes a node late
	if cur := f.node.Currency(); !cur.InRotation || cur.Promotable {
		t.Errorf("the follower: %+v; want it in rotation, and not promotable", cur)
	}
	if code := authzStatus(f, root.Sites["spa"].ViewID+"."+rigView, "/"); code != http.StatusOK {
		t.Errorf("another site = %d", code)
	}
	if b, err := os.ReadFile(data(f)); err != nil || string(b) != string(before) {
		t.Errorf("the follower's database was touched: %d bytes, %v", len(b), err)
	}
	// None of these requests counts as a view, which would change the site's
	// statistics on the writer a minute later.
	if rec := visit(t, f, "GET", viewHost(f, c.ViewID), "/db/ibdata1", "", nil); rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), string(before)) {
		t.Errorf("the follower serves the database's files: %d", rec.Code)
	}
	// The writer answers for the site. It has no page either: its files have
	// none, and nobody gets the compose file.
	for _, target := range []string{"/", "/db/ibdata1", "/" + store.ComposeFile} {
		sameAnswer(t, routeRow{name: "the held site's " + target, want: http.StatusNotFound, read: true},
			visit(t, w, "GET", viewHost(w, c.ViewID), target, "", nil), visit(t, f, "GET", viewHost(f, c.ViewID), target, "", nil))
	}

	// Once the database is in, the site is copied, and answered as on the writer.
	if err := os.Rename(away, filepath.Dir(data(w))); err != nil {
		t.Fatal(err)
	}
	ready.Store(true)
	w.node.Journal().Mark(unit, true)
	waitSynced(t, w, f, 2*time.Minute)
	waitFor(t, time.Minute, "the site to be served", func() bool { return f.node.Serves(c.ViewID) })
	for _, n := range []*testNode{w, f} {
		if rec := visit(t, n, "GET", viewHost(n, c.ViewID), "/", "", navigation); rec.Code == http.StatusServiceUnavailable {
			t.Errorf("%s does not serve the site", n.node.Self().Name)
		}
	}
}

// A site that left container mode long ago is a file site like any other, and
// whole on every node. When the writer cannot say whether it may be copied, its
// visitors notice nothing: a follower leaves them to the writer, whose answer
// is never older than this node's copy, and never looser. Only without the
// writer they are told to come back.
func TestASiteThatLeftContainerModeStaysInService(t *testing.T) {
	t.Parallel()
	w, fs, root := bootCluster(t, 1, quietRuns, func(r *rig) { r.version = "1.2.3" })
	f, st, c := fs[0], root.Store, root.Sites["container"]
	unit := store.SiteUnit(c.ViewID)
	page := func(text string) {
		t.Helper()
		if err := st.SaveFile(c, "index.html", strings.NewReader("<!doctype html><title>"+text+"</title>")); err != nil {
			t.Fatal(err)
		}
	}
	change := func(fn func(m *store.Meta)) {
		t.Helper()
		if err := st.Update(c, func(m *store.Meta) error { fn(m); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	page("the first page")
	change(func(m *store.Meta) { m.Mode, m.Container.Enabled = store.ModeWebserver, false })
	if err := st.AddDomain(c, "left.example"); err != nil {
		t.Fatal(err)
	}
	waitSynced(t, w, f, 2*time.Minute)
	serveOn(t, w, w, f)
	hosts := []string{viewHost(w, c.ViewID), "left.example"}
	// look compares what both nodes answer, and says how often the writer did
	// it for the follower. It counts no view: that changes the site's statistics
	// on the writer a minute later.
	look := func(when string, want int, text string) (forwarded int64) {
		t.Helper()
		served := w.intake.served.Load()
		for _, host := range hosts {
			fr := visit(t, f, "GET", host, "/", "", nil)
			sameAnswer(t, routeRow{name: when + ": " + host, want: want, read: true}, visit(t, w, "GET", host, "/", "", nil), fr)
			if !strings.Contains(fr.Body.String(), text) {
				t.Errorf("%s: %s does not show %q: %.300s", when, host, text, fr.Body)
			}
		}
		return w.intake.served.Load() - served
	}
	if n := look("in order", http.StatusOK, "the first page"); n != 0 {
		t.Errorf("the writer answered %d times for a site that is in order here", n)
	}

	var unknown atomic.Bool
	w.node.SetSiteReady(func(site string) (bool, error) {
		if site == c.ViewID && unknown.Load() {
			return false, errors.New("test: the record cannot be read")
		}
		return true, nil
	})
	unknown.Store(true)
	if err := f.node.Replica().ReconcileNow(context.Background()); err != nil {
		t.Fatalf("the reconciliation did not settle: %v", err)
	}
	look("just held back", http.StatusOK, "the first page")
	time.Sleep(ServingLag + time.Second) // past it, a change that is not applied makes a node late
	cur := f.node.Currency()
	if !cur.InRotation || cur.Promotable || !slices.ContainsFunc(cur.Reasons, func(r string) bool { return strings.HasPrefix(r, unit+" cannot be applied: ") }) {
		t.Errorf("the follower: %+v; want it in rotation, not promotable, and the site named", cur)
	}
	if n := look("held back", http.StatusOK, "the first page"); n != int64(len(hosts)) {
		t.Errorf("the writer answered %d of %d requests", n, len(hosts))
	}

	// What changes on the writer counts at once.
	page("the second page")
	look("a new page", http.StatusOK, "the second page")
	if _, err := st.SetLock(c, &store.SiteLock{At: time.Now().UTC(), By: store.LockByAdmin, Reason: "meanwhile"}); err != nil {
		t.Fatal(err)
	}
	look("locked", http.StatusGone, "")
	if _, err := st.SetLock(c, nil); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour)
	change(func(m *store.Meta) { m.ExpiresAt = &past })
	look("expired", http.StatusGone, "")
	change(func(m *store.Meta) {
		m.ExpiresAt = nil
		m.ViewPasswordProtected, m.ViewPasswordHash = true, auth.HashPassword("sesame")
	})
	look("behind a password", http.StatusUnauthorized, "")
	form := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
	if rec := visit(t, f, "POST", hosts[0], "/_sitebin/unlock", "password=wrong&redirect=%2F", form); rec.Code != http.StatusUnauthorized || len(rec.Result().Cookies()) != 0 {
		t.Errorf("a wrong password through the follower = %d, cookies %q", rec.Code, cookieNames(rec))
	}
	rec := visit(t, f, "POST", hosts[0], "/_sitebin/unlock", "password=sesame&redirect=%2F", form)
	if cookies := rec.Result().Cookies(); rec.Code != http.StatusSeeOther || len(cookies) != 1 {
		t.Errorf("the password through the follower = %d, cookies %q", rec.Code, cookieNames(rec))
	} else if rec := visit(t, f, "GET", hosts[0], "/", "", map[string]string{"Cookie": cookies[0].Name + "=" + cookies[0].Value}); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "the second page") {
		t.Errorf("with the password's cookie = %d: %.300s", rec.Code, rec.Body)
	}
	change(func(m *store.Meta) { m.ViewPasswordProtected, m.ViewPasswordHash = false, "" })

	e := w.intake.e.Swap(nil)
	for _, host := range hosts {
		rec := visit(t, f, "GET", host, "/", "", nil)
		isGate503(t, host+" without the writer", rec.Code, rec.Header())
	}
	w.intake.e.Store(e)

	// Once the answer is there, the copy is made up for, and served here again.
	unknown.Store(false)
	w.node.Journal().Mark(unit, true)
	waitSynced(t, w, f, 2*time.Minute)
	waitFor(t, time.Minute, "the site to be served here", func() bool { return f.node.Serves(c.ViewID) })
	if n := look("in order again", http.StatusOK, "the second page"); n != 0 {
		t.Errorf("the writer answered %d times for a site that is in order here again", n)
	}
}

// A site the writer is not ready to hand out costs a node that does not have
// it this one site: a running follower and one that joins now serve the
// others, status names the site and why, and neither becomes the writer.
func TestASiteThatIsNotReadyCostsOnlyTheSite(t *testing.T) {
	t.Parallel()
	tune := func(r *rig) {
		quietRuns(r)
		r.version = "1.2.3"
	}
	w, fs, root := bootCluster(t, 1, tune)
	f := fs[0]
	waitSynced(t, w, f, 2*time.Minute)
	serveOn(t, w, w, f)

	// The running follower does not have the site: it was behind when this
	// writer took over.
	id := root.Sites["container"].ViewID
	unit := store.SiteUnit(id)
	var ready atomic.Bool
	w.node.SetSiteReady(func(site string) (bool, error) { return site != id || ready.Load(), nil })
	if err := os.RemoveAll(filepath.Join(f.dir, "sites", id)); err != nil {
		t.Fatal(err)
	}
	w.node.Journal().Mark(unit, true)

	dir, addr := t.TempDir(), freeAddr(t)
	var r rig
	tune(&r)
	spec, _ := r.spec(t, "node-f2", dir, addr, nil)
	if _, err := Join(context.Background(), dir, joinCfg(w, newToken(t, w), "node-f2", spec.address), ""); err != nil {
		t.Fatal(err)
	}
	joined := bootNodeAt(t, spec, r.followerOptions())
	st, err := store.NewFollower(dir, rigBase, 64<<20, 1000)
	if err != nil {
		t.Fatal(err)
	}
	setAPI(t, joined, st, nil)
	serveOn(t, w, joined)

	why := unit + " cannot be applied: "
	for what, n := range map[string]*testNode{"running": f, "joined": joined} {
		var cur Currency
		waitFor(t, 2*time.Minute, "the "+what+" node to name the site", func() bool {
			n.node.PollOnce(context.Background())
			cur = n.node.Currency()
			return slices.ContainsFunc(cur.Reasons, func(r string) bool { return strings.HasPrefix(r, why) }) && len(n.node.Replica().Progress().Pending) == 1
		})
		time.Sleep(ServingLag + time.Second) // past it, a change that is not applied makes a node late
		if cur = n.node.Currency(); !cur.ServingCurrent || !cur.InRotation || cur.Promotable {
			t.Errorf("the %s node: %+v; want it in rotation, and not promotable", what, cur)
		}
		if code := authzStatus(n, root.Sites["spa"].ViewID+"."+rigView, "/"); code != http.StatusOK {
			t.Errorf("another site on the %s node = %d", what, code)
		}
		if n.node.Serves(id) {
			t.Errorf("the %s node serves the site", what)
		}
		name := n.node.Self().Name
		var out strings.Builder
		waitFor(t, time.Minute, "status to name the site", func() bool {
			pollOnce(t, w.node)
			out.Reset()
			if err := cliStatus(w.dir, nil, &out, nil); err != nil {
				t.Fatal(err)
			}
			_, reasons, _ := strings.Cut(out.String(), name+" is not promotable:\n")
			reasons, _, _ = strings.Cut(reasons, "\n\n")
			return strings.Contains(reasons, why) && strings.Contains(reasons, "not ready")
		})
		requireRefusedForTheSite(t, w, name, unit, why)
	}

	ready.Store(true)
	w.node.Journal().Mark(unit, true)
	for _, n := range []*testNode{f, joined} {
		if err := n.node.Replica().ReconcileNow(context.Background()); err != nil {
			t.Fatal(err)
		}
		waitSynced(t, w, n, 2*time.Minute)
		waitFor(t, time.Minute, n.node.Self().Name+" promotable", func() bool {
			n.node.PollOnce(context.Background())
			return n.node.Serves(id) && n.node.Currency().Promotable
		})
	}
}
