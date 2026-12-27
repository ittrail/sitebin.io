//go:build ee

package repl

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/internal/store"
)

// A writer that is not ready to have a site copied: it still has to move the
// site's database in, and its files lack it until then.

// unready makes the writer answer for its container site as answer does; nil
// is "ready". The site's id and unit, and its database folder.
func (r *frig) unready(answer func() (bool, error)) (id, unit, db string, set func(func() (bool, error))) {
	r.t.Helper()
	id = r.site("container").ViewID
	var fn atomic.Pointer[func() (bool, error)]
	set = func(a func() (bool, error)) {
		if a == nil {
			a = func() (bool, error) { return true, nil }
		}
		fn.Store(&a)
	}
	set(answer)
	r.w.SetSiteReady(func(site string) (bool, error) {
		if site != id {
			return true, nil
		}
		return (*fn.Load())()
	})
	return id, store.SiteUnit(id), "sites/" + id + "/files/db", set
}

func sayNo() (bool, error) { return false, nil }

func TestASiteThatIsNotReadyKeepsItsCopy(t *testing.T) {
	t.Parallel()
	for what, answer := range map[string]func() (bool, error){
		"no":       sayNo,
		"an error": func() (bool, error) { return true, errors.New("test: the record cannot be read") },
	} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			r := newFrig(t, frigOpts{})
			r.sync()
			r.settle(r.f, "the first copy")
			id, unit, db, set := r.unready(answer)
			before, err := os.ReadFile(r.fabs(db + "/ibdata1"))
			mustDo(t, err)

			// The writer has no database folder, and the rest of the site, its
			// own state and another site change.
			away := filepath.Join(r.t.TempDir(), "db")
			mustDo(t, os.Rename(r.wabs(db), away))
			app := "sites/" + id + "/files/app.js"
			mustDo(t, os.WriteFile(r.wabs(app), []byte("new"), 0o644))
			_, err = r.root.Store.SetLock(r.site("container"), &store.SiteLock{At: time.Now().UTC(), By: store.LockByAdmin, Reason: "meanwhile"})
			mustDo(t, err)
			page := "sites/" + r.site("plain").ViewID + "/files/beside.txt"
			mustDo(t, os.WriteFile(r.wabs(page), []byte("another site"), 0o644))
			r.j.Mark(unit, true)
			r.j.Mark(store.SiteUnit(r.site("plain").ViewID), true)

			asked := r.more(of(ManifestPath, unit), 2)
			r.run(r.f)
			waitUntil(t, settleWait, "the other site", func() bool { return fexists(r.fabs(page)) })
			waitUntil(t, settleWait, "the site's lock", func() bool { m, ok := r.fmeta(id); return ok && m.Locked != nil })
			waitUntil(t, settleWait, "the site asked for again", asked)
			if b, err := os.ReadFile(r.fabs(db + "/ibdata1")); err != nil || string(b) != string(before) {
				t.Fatalf("the follower's database was touched: %d bytes, %v", len(b), err)
			}
			if fexists(r.fabs(app)) {
				t.Error("a file of the site was copied")
			}
			p, ok := pendingOf(r.f, unit)
			if !ok || p.Failing != "" || !r.f.Serves(id) {
				t.Fatalf("%+v, pending %v, served %v; want it pending, and served", p, ok, r.f.Serves(id))
			}

			// It is ready once the folder is in.
			mustDo(t, os.Rename(away, r.wabs(db)))
			mustDo(t, os.WriteFile(r.wabs(db+"/moved-in"), []byte("by the writer"), 0o600))
			set(nil)
			r.j.Mark(unit, true)
			r.waitApplied("once it is ready")
		})
	}
}

// A follower whose files are the same as those of a writer that is not ready
// holds as little as that writer. It must not take itself for level with it.
func TestASiteThatIsNotReadyIsNeverEqual(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
	_, unit, db, set := r.unready(nil)
	mustDo(t, os.RemoveAll(r.wabs(db)))
	r.sync()
	r.settle(r.f, "the first copy")
	r.flushHead()
	r.mustReconcile(r.f)
	r.settle(r.f, "what the journal named late")

	set(sayNo)
	r.mustReconcile(r.f)
	if _, ok := pendingOf(r.f, unit); !ok {
		t.Fatal("the reconciliation took the site for equal")
	}
	r.requireEqual()
	polled := r.more(JournalPath, 1)
	r.run(r.f)
	waitUntil(t, settleWait, "the journal polled", polled)
	head := journal.Position{Epoch: 1, Seq: r.flushHead()}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var nc *NotCaughtUpError
	if err := r.f.CatchUp(ctx, head); !errors.As(err, &nc) || !strings.Contains(err.Error(), unit) {
		t.Fatalf("CatchUp: %v, want a refusal that names %s", err, unit)
	}

	set(nil)
	ctx, cancel = context.WithTimeout(context.Background(), loadedWait)
	defer cancel()
	if err := r.f.CatchUp(ctx, head); err != nil {
		t.Fatalf("CatchUp once it is ready: %v", err)
	}
	if p := r.f.Progress(); !p.ReconcileClean || len(p.Pending) != 0 {
		t.Fatalf("%+v", p)
	}
}

// One site that is not ready keeps neither the others nor the node's
// reconciliation waiting: a follower that holds the site knows its state.
func TestASiteThatIsNotReadyHoldsUpNothingElse(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	r.sync()
	r.settle(r.f, "the first copy")
	_, unit, _, _ := r.unready(sayNo)
	page := "sites/" + r.site("plain").ViewID + "/files/beside.txt"
	mustDo(t, os.WriteFile(r.wabs(page), []byte("no mark names this"), 0o644))
	gen := r.f.book().resetGen
	ready := r.w.ready.Load()
	r.switchover(2, nil)
	r.w.ready.Store(ready) // the new writer's
	r.run(r.f)
	waitUntil(t, settleWait, "the reconciliation after the change of the writer", func() bool {
		p := r.f.Progress()
		return r.f.book().resetGen > gen && p.Reconciled && !p.LastReconcile.IsZero()
	})
	if !fexists(r.fabs(page)) {
		t.Error("the other site was not copied")
	}
	p := r.f.Progress()
	if len(p.Pending) != 1 || p.Pending[0].Unit != unit || !p.Pending[0].ContainerFiles {
		t.Errorf("pending: %+v; want the files of the one site", p.Pending)
	}
}

// The writer may hold a site back for as long as an operator does nothing
// about it. A follower that does not have the site goes without it: it is
// reconciled, but not clean, and does not serve this one site.
func TestAFollowerWithoutTheSiteServesTheOthers(t *testing.T) {
	t.Parallel()
	for what, answer := range map[string]func() (bool, error){
		"no":       sayNo,
		"an error": func() (bool, error) { return true, errors.New("test: the record cannot be read") },
	} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
			id, unit, db, set := r.unready(answer)
			r.run(r.f)
			waitUntil(t, settleWait, "the first reconciliation", func() bool {
				p := r.f.Progress()
				return p.Reconciled && len(p.Pending) == 1
			})
			if p := r.f.Progress(); p.ReconcileClean || p.Pending[0].Unit != unit || fexists(r.fabs("sites/"+id)) {
				t.Fatalf("%+v; want a node that is not clean, and has nothing of the site", p)
			}
			r.requireGoesWithout(id)

			set(nil)
			r.j.Mark(unit, true)
			r.waitApplied("once it is ready")
			if !fexists(r.fabs(db)) || !r.f.Serves(id) {
				t.Fatalf("the site is not here, or not served: %+v", r.f.Progress())
			}
			r.mustReconcile(r.f)
			if p := r.settle(r.f, "the reconciliation after it"); !p.ReconcileClean || len(p.Pending) != 0 {
				t.Fatalf("%+v", p)
			}
		})
	}
}

// requireGoesWithout requires that the follower names the container site as
// one it has no copy of, serves the others only, and said so once.
func (r *frig) requireGoesWithout(id string) {
	r.t.Helper()
	unit := store.SiteUnit(id)
	p, ok := pendingOf(r.f, unit)
	if !ok || p.ContainerFiles || !strings.Contains(p.Failing, "not ready") || !strings.Contains(p.Failing, "no usable copy") {
		r.t.Fatalf("%+v, pending %v; want it to say that the site is not ready, and not here", p, ok)
	}
	if r.f.Serves(id) || !r.f.Serves(r.site("plain").ViewID) {
		r.t.Fatalf("serves the site: %v, another: %v", r.f.Serves(id), r.f.Serves(r.site("plain").ViewID))
	}
	if n := entered(r, unit); n != 1 {
		r.t.Errorf("logged at ERROR %d times:\n%s", n, r.flogs.String())
	}
}

// The same for a follower that runs already: the record of a site it does
// not have, or whose state here nobody can read, does not make it late.
func TestAChangeOfASiteThatIsNotHereAndNotReady(t *testing.T) {
	t.Parallel()
	for what, lose := range map[string]func(r *frig, id string){
		"not here": func(r *frig, id string) { mustDo(r.t, os.RemoveAll(r.fabs("sites/"+id))) },
		"a state nobody can read": func(r *frig, id string) {
			mustDo(r.t, os.WriteFile(r.fabs("sites/"+id+"/meta.json"), []byte("{"), 0o644))
		},
	} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
			r.runSynced()
			id, unit, _, _ := r.unready(sayNo)
			lose(r, id)
			r.j.Mark(unit, true)
			waitUntil(t, settleWait, "the site given up for now", func() bool {
				p, ok := pendingOf(r.f, unit)
				return ok && p.Failing != ""
			})
			r.requireGoesWithout(id)
			if err := r.reconcile(r.f, time.Minute); err != nil {
				t.Fatalf("the reconciliation did not settle: %v", err)
			}
			if p := r.f.Progress(); !p.Reconciled || p.ReconcileClean {
				t.Fatalf("%+v; want a node that is reconciled, and not clean", p)
			}
			// It goes without being ready, and nothing waits for it any more.
			mustDo(t, r.root.Store.Delete(r.site("container")))
			r.waitApplied("the site that is gone")
			if !r.f.Serves(id) || fexists(r.fabs("sites/"+id)) {
				t.Fatalf("the site that is gone: %+v", r.f.Progress())
			}
		})
	}
}

// A writer that just started answers for no site yet. That is over soon, and
// says nothing of the site.
func TestAWriterWithoutItsStoresIsNoReasonToGiveUpASite(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
	r.runSynced()
	id := r.site("container").ViewID
	unit := store.SiteUnit(id)
	mustDo(t, os.RemoveAll(r.fabs("sites/"+id+"/files")))
	mustDo(t, os.Remove(r.fabs("sites/"+id+"/meta.json")))
	locks := r.w.locks.Swap(nil)
	asked := r.more(SitePath, 2)
	r.j.Mark(unit, true)
	waitUntil(t, settleWait, "the site asked for again", asked)
	if p, ok := pendingOf(r.f, unit); !ok || p.Failing != "" || !r.f.Serves(id) {
		t.Errorf("%+v, pending %v; want it pending, and not given up", p, ok)
	}
	r.w.locks.Store(locks)
	r.waitApplied("once the writer answers")
	r.requireEqual()
}

// The same when the stores are there again right after the answer: the next
// question then finds the site as it is, a file site for one. It is asked for
// again, without the word that a site keeps failing.
func TestAWriterThatJustStartedHoldsNoSiteBack(t *testing.T) {
	t.Parallel()
	for what, prepare := range map[string]func(r *frig) *store.Site{
		"never in container mode": func(r *frig) *store.Site { return r.site("plain") },
		"out of container mode long ago": func(r *frig) *store.Site {
			c := r.site("container")
			r.leaveContainerMode(c)
			r.waitApplied("the site out of container mode")
			return c
		},
		"not here": func(r *frig) *store.Site {
			s := r.site("spa")
			mustDo(r.t, os.RemoveAll(r.fabs("sites/"+s.ViewID)))
			return s
		},
	} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
			r.runSynced()
			unit := store.SiteUnit(prepare(r).ViewID)
			var started atomic.Bool
			r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
				if req.URL.Path == ManifestPath && req.URL.Query().Get("unit") == unit && started.CompareAndSwap(false, true) {
					locks := r.w.locks.Swap(nil)
					defer r.w.locks.Store(locks)
				}
				return real()
			})
			r.j.Mark(unit, true)
			waitUntil(t, settleWait, "the question to a writer without its stores", started.Load)
			r.waitApplied("once the writer answers")
			if n := entered(r, unit); n != 0 {
				t.Errorf("the site was given up, and that %d times:\n%s", n, r.flogs.String())
			}
		})
	}
}

// leaveContainerMode makes the container site a file site, as its owner does.
func (r *frig) leaveContainerMode(c *store.Site) {
	r.t.Helper()
	mustDo(r.t, r.root.Store.Update(c, func(m *store.Meta) error {
		m.Mode, m.Container.Enabled = store.ModeWebserver, false
		return nil
	}))
}

// A site that leaves container mode while it is held back stays held back: the
// writer's files still lack its database, and a follower that copied them
// would delete its own, perhaps the last one there is, or serve it as files.
// The follower keeps what it has, in container mode, and leaves the site to the
// writer; a lock still reaches it.
func TestLeavingContainerModeDoesNotEndTheHold(t *testing.T) {
	t.Parallel()
	for what, answer := range map[string]func() (bool, error){
		"no":       sayNo,
		"an error": func() (bool, error) { return true, errors.New("test: the record cannot be read") },
	} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
			r.runSynced()
			c := r.site("container")
			id, unit, db, set := r.unready(answer)
			before, err := os.ReadFile(r.fabs(db + "/ibdata1"))
			mustDo(t, err)
			away := filepath.Join(t.TempDir(), "db")
			mustDo(t, os.Rename(r.wabs(db), away))
			r.leaveContainerMode(c)
			_, err = r.root.Store.SetLock(c, &store.SiteLock{At: time.Now().UTC(), By: store.LockByAdmin, Reason: "meanwhile"})
			mustDo(t, err)
			r.flushHead()
			keeps := func(when string) {
				t.Helper()
				if b, err := os.ReadFile(r.fabs(db + "/ibdata1")); err != nil || string(b) != string(before) {
					t.Fatalf("%s: the follower's database was touched: %d bytes, %v", when, len(b), err)
				}
				if m, ok := r.fmeta(id); !ok || m.Mode != store.ModeContainer {
					t.Fatalf("%s: the follower's site is in mode %q (%v): its files would be served", when, m.Mode, ok)
				}
			}
			waitUntil(t, settleWait, "the site given up for now", func() bool {
				keeps("while it is asked for")
				p, ok := pendingOf(r.f, unit)
				return ok && strings.Contains(p.Failing, "container mode")
			})
			waitUntil(t, settleWait, "the site's lock", func() bool { m, ok := r.fmeta(id); return ok && m.Locked != nil })
			if err := r.reconcile(r.f, time.Minute); err != nil {
				t.Fatalf("the reconciliation did not settle: %v", err)
			}
			keeps("after a reconciliation")
			if p := r.f.Progress(); !p.Reconciled || p.ReconcileClean || r.f.Serves(id) || !r.f.Serves(r.site("plain").ViewID) {
				t.Fatalf("%+v, serves the site: %v; want a node that goes without this one site", p, r.f.Serves(id))
			}
			if !r.w.HeldBack(id) || r.w.HeldBack(r.site("plain").ViewID) {
				t.Error("the writer holds back another site than this one")
			}

			mustDo(t, os.Rename(away, r.wabs(db)))
			set(nil)
			r.j.Mark(unit, true)
			r.waitApplied("once it is ready")
			r.requireEqual()
			if !r.f.Serves(id) {
				t.Error("the site is not served once it is copied")
			}
		})
	}
}

// A held site that is a container site again waits for its files like any
// other: its state is here, and its app is the writer's to answer for. Nothing
// of the time in between stays, neither the reason nor that it is not served.
func TestAHeldSiteThatIsAContainerSiteAgainIsServed(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
	r.runSynced()
	c := r.site("container")
	id, unit, db, set := r.unready(sayNo)
	before, err := os.ReadFile(r.fabs(db + "/ibdata1"))
	mustDo(t, err)
	r.leaveContainerMode(c)
	waitUntil(t, settleWait, "the site given up for now", func() bool { return failingCause(r.f, unit) != "" && !r.f.Serves(id) })
	since, _ := pendingOf(r.f, unit)

	mustDo(t, r.root.Store.Update(c, func(m *store.Meta) error {
		m.Mode, m.Container.Enabled = store.ModeContainer, true
		return nil
	}))
	waits := func() bool {
		p, ok := pendingOf(r.f, unit)
		return ok && p.Failing == "" && p.ContainerFiles && r.f.Serves(id)
	}
	waitUntil(t, settleWait, "only the site's files to be pending", waits)
	asked := r.more(of(ManifestPath, unit), 2)
	waitUntil(t, settleWait, "the site asked for again", asked)
	if p, ok := pendingOf(r.f, unit); !waits() {
		t.Errorf("%+v, pending %v, served %v; want its files pending, and the site served", p, ok, r.f.Serves(id))
	} else if !p.Received.Equal(since.Received) {
		t.Errorf("its files are as old as %s now, and were as old as %s: they did not come meanwhile", p.Received, since.Received)
	}
	if b, err := os.ReadFile(r.fabs(db + "/ibdata1")); err != nil || string(b) != string(before) {
		t.Fatalf("the follower's database was touched: %d bytes, %v", len(b), err)
	}

	set(nil)
	r.j.Mark(unit, true)
	r.waitApplied("once it is ready")
	r.requireEqual()
}

// Only a site that is, or was, in container mode has a database to wait for,
// and a site that is gone has none.
func TestOnlyAContainerSiteCanBeNotReady(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	r.w.SetSiteReady(func(string) (bool, error) { return false, errors.New("test: nothing can be read") })
	c := r.site("container")
	mustDo(t, r.root.Store.Update(c, func(m *store.Meta) error {
		m.Mode, m.Container = store.ModeWebserver, nil
		return nil
	}))
	r.sync()
	r.settle(r.f, "no container site")
	r.flushHead()
	r.mustReconcile(r.f)
	r.settle(r.f, "what the journal named late")
	r.mustReconcile(r.f)
	if q := r.f.lastQueued(); q != 0 {
		t.Errorf("the reconciliation found %d differences", q)
	}

	mustDo(t, r.root.Store.Update(c, func(m *store.Meta) error {
		m.Mode, m.Container = store.ModeContainer, &store.ContainerMeta{Enabled: true}
		return nil
	}))
	asked := r.more(of(ManifestPath, store.SiteUnit(c.ViewID)), 1)
	r.run(r.f)
	waitUntil(t, settleWait, "the container site asked for", asked)
	mustDo(t, r.root.Store.Delete(c))
	waitUntil(t, settleWait, "the site that is gone", func() bool { return !fexists(r.fabs("sites/" + c.ViewID)) })
	r.waitApplied("the site that is gone")
}

// What the routes answer for such a site: only its manifest is refused.
func TestTheAnswersForASiteThatIsNotReady(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	id, unit, db, _ := r.unready(sayNo)
	get := func(path string, kv ...string) (int, string) {
		t.Helper()
		resp, err := http.Get(r.srv.URL + path + "?" + q(kv...).Encode())
		mustDo(t, err)
		if resp.StatusCode == http.StatusOK {
			resp.Body.Close()
			return resp.StatusCode, ""
		}
		return decodeAnswer(t, resp, nil)
	}
	if status, code := get(ManifestPath, "unit", unit); status != http.StatusServiceUnavailable || code != CodeSiteNotReady {
		t.Errorf("the manifest: %d %s", status, code)
	}
	for what, kv := range map[string][]string{
		"the statistics": {ManifestPath, "unit", store.SiteStatsUnit(id)},
		"another site":   {ManifestPath, "unit", store.SiteUnit(r.site("plain").ViewID)},
		"the state":      {SitePath, "id", id},
		"a file":         {FilePath, "unit", unit, "path", db + "/ibdata1"},
	} {
		if status, code := get(kv[0], kv[1:]...); status != http.StatusOK {
			t.Errorf("%s: %d %s", what, status, code)
		}
	}
	held := func() (sites []string) {
		t.Helper()
		resp, err := http.Get(r.srv.URL + DigestsPath)
		mustDo(t, err)
		var a DigestsAnswer
		if status, code := decodeAnswer(t, resp, &a); status != http.StatusOK || a.Next != "" || len(a.Failed) != 0 {
			t.Fatalf("the digests: %d %s, next %q, failed %q", status, code, a.Next, a.Failed)
		}
		for _, d := range a.Units {
			if d.Digest == NotReadyDigest {
				sites = append(sites, d.Unit)
			}
		}
		return sites
	}
	if got := held(); len(got) != 1 || got[0] != unit {
		t.Errorf("held back in the digests: %q, want %q", got, unit)
	}
	// A site whose state is gone is going: nothing holds that up.
	meta := r.wabs("sites/" + id + "/meta.json")
	mustDo(t, os.Remove(meta))
	if status, code := get(ManifestPath, "unit", unit); status != http.StatusOK {
		t.Errorf("the manifest of a site without its state: %d %s", status, code)
	}
	if got := held(); len(got) != 0 {
		t.Errorf("held back without a state: %q", got)
	}
	// A state nobody can read stays what it was: a failure that takes the
	// site out of service on the followers.
	mustDo(t, os.Mkdir(meta, 0o755))
	if status, code := get(ManifestPath, "unit", unit); status != http.StatusInternalServerError || code != CodeWalkFailed {
		t.Errorf("the manifest of a site whose state cannot be read: %d %s", status, code)
	}
	if got := held(); len(got) != 1 || got[0] != unit {
		t.Errorf("held back in the digests, with a state that cannot be read: %q, want %q", got, unit)
	}
}

// A site the writer named and this node does not have is told apart from any
// other change on its way, from the moment the node hears of it until its copy
// is in: while the copy runs, while the writer does not answer, and while it
// is busy with the site. Nothing else is, nor is a site that is gone again.
func TestASiteOnItsFirstWayHereIsMissing(t *testing.T) {
	t.Parallel()
	missing := func(r *frig, unit string) func() bool {
		return func() bool { p, ok := pendingOf(r.f, unit); return ok && p.Missing }
	}
	t.Run("as a tighten sees it", func(t *testing.T) {
		t.Parallel()
		r := newFrig(t, frigOpts{})
		s := r.site("spa")
		u, err := units.Parse(store.SiteUnit(s.ViewID))
		mustDo(t, err)
		if out := r.f.tightenPhase(context.Background(), u); out.err != nil || !out.looked || !out.missing {
			t.Errorf("a site the writer has, and this node does not: %+v", out)
		}
		mustDo(t, r.root.Store.Delete(s))
		if out := r.f.tightenPhase(context.Background(), u); out.err != nil || !out.looked || out.missing {
			t.Errorf("a site neither has: %+v", out)
		}
	})
	t.Run("while its copy runs", func(t *testing.T) {
		t.Parallel()
		r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
		r.runSynced()
		s, plain := r.site("spa"), r.site("plain")
		mustDo(t, os.RemoveAll(r.fabs("sites/"+s.ViewID)))
		for i, want := range []bool{true, false} { // and its next change, once it is here
			var asked sync.Map
			letGo := make(chan struct{})
			r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
				if unit := req.URL.Query().Get("unit"); unit == store.SiteUnit(s.ViewID) || unit == store.SiteUnit(plain.ViewID) {
					asked.Store(unit, true)
					<-letGo
				}
				return real()
			})
			for _, site := range []*store.Site{s, plain} {
				unit := store.SiteUnit(site.ViewID)
				r.j.Mark(unit, true)
				waitUntil(t, settleWait, "the copy of "+unit, func() bool { _, ok := asked.Load(unit); return ok })
			}
			if !missing(r, store.SiteUnit(s.ViewID))() == want || missing(r, store.SiteUnit(plain.ViewID))() || !r.f.Serves(s.ViewID) {
				t.Errorf("change %d: %+v; want the site missing: %v, the other not, and none given up", i+1, r.f.Progress().Pending, want)
			}
			close(letGo)
			r.waitApplied("both")
		}
	})
	for what, answer := range map[string]func(req *http.Request) (*http.Response, error){
		"while the writer does not answer": func(*http.Request) (*http.Response, error) { return nil, errors.New("test: the connection broke") },
		"while the writer is busy with it": func(*http.Request) (*http.Response, error) {
			return synthetic(http.StatusServiceUnavailable, CodeBusy), nil
		},
	} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			r := newFrig(t, frigOpts{reconcile: 24 * time.Hour})
			r.runSynced()
			s := r.site("spa")
			unit := store.SiteUnit(s.ViewID)
			mustDo(t, os.RemoveAll(r.fabs("sites/"+s.ViewID)))
			r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
				if req.URL.Path == SitePath && req.URL.Query().Get("id") == s.ViewID {
					return answer(req)
				}
				return real()
			})
			r.j.Mark(unit, true)
			waitUntil(t, settleWait, "the site that is not here", missing(r, unit))
			// It is deleted before a copy came.
			mustDo(t, r.root.Store.Delete(s))
			r.caller.setHook(nil)
			r.waitApplied("the site that is gone")
			if _, ok := pendingOf(r.f, unit); ok || fexists(r.fabs("sites/"+s.ViewID)) {
				t.Errorf("the site that is gone: %+v", r.f.Progress().Pending)
			}
		})
	}
}
