//go:build ee

package repl

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/storetest"
)

// Folders a follower leaves out of a site's copy, because it holds their data
// in another way, and what it reports of the copies it made.

// appliedCall is one call of SiteApplied.
type appliedCall struct {
	site string
	SiteCopy
}

// folderRig answers ExcludeFolders and records SiteApplied.
type folderRig struct {
	mu    sync.Mutex
	out   map[string][]string
	errs  map[string]error
	calls []appliedCall
	then  func(appliedCall) // runs in the callback, outside mu
}

func newFolderRig() *folderRig {
	return &folderRig{out: map[string][]string{}, errs: map[string]error{}}
}

func (h *folderRig) exclude(site string) ([]string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.out[site]), h.errs[site]
}

func (h *folderRig) applied(site string, cp SiteCopy) {
	c := appliedCall{site: site, SiteCopy: cp}
	h.mu.Lock()
	h.calls = append(h.calls, c)
	then := h.then
	h.mu.Unlock()
	if then != nil {
		then(c)
	}
}

// set says what is left out of site from now on.
func (h *folderRig) set(site string, folders ...string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.out[site] = folders
}

// fail makes the question about site an error; nil ends that.
func (h *folderRig) fail(site string, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.errs[site] = err
}

// take returns the calls for site so far and forgets them all.
func (h *folderRig) take(site string) []appliedCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []appliedCall
	for _, c := range h.calls {
		if c.site == site {
			out = append(out, c)
		}
	}
	h.calls = nil
	return out
}

// only requires exactly one call for site since the last take.
func (h *folderRig) only(t *testing.T, site, what string, changing bool, leftOut ...string) SiteCopy {
	t.Helper()
	got := h.take(site)
	if len(got) != 1 || got[0].Changing != changing || !slices.Equal(got[0].LeftOut, leftOut) {
		t.Fatalf("%s: reported %+v, want one call with %q left out, changing %v", what, got, leftOut, changing)
	}
	return got[0].SiteCopy
}

// holds requires the report of exactly these folders.
func (c SiteCopy) holds(t *testing.T, what string, folders ...string) {
	t.Helper()
	if !slices.Equal(c.Folders, folders) {
		t.Errorf("%s: reported the folders %q, want %q", what, c.Folders, folders)
	}
}

// dbSite is the featured container site: its id, unit, and the path of its
// database folder below the data folder.
func (r *frig) dbSite() (id, unit, db string) {
	id = r.site("container").ViewID
	return id, store.SiteUnit(id), "sites/" + id + "/files/db"
}

// applyOnce runs the unit's pieces of work, waiting out their backoffs, until
// one apply ran: only that asks for the unit's manifest.
func (r *frig) applyOnce(unit string) {
	r.t.Helper()
	ran := r.more(of(ManifestPath, unit), 1)
	deadline := time.Now().Add(settleWait)
	for !ran() {
		if time.Now().After(deadline) {
			r.t.Fatalf("no apply of %s ran: %+v", unit, r.f.Progress())
		}
		if !r.f.attempt(context.Background(), unit) {
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// drain applies the unit until it is not pending any more.
func (r *frig) drain(unit string) {
	r.t.Helper()
	deadline := time.Now().Add(settleWait)
	for {
		if _, pending := pendingOf(r.f, unit); !pending {
			return
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("%s is still pending: %+v\nlogs:\n%s", unit, r.f.Progress(), r.flogs.String())
		}
		if !r.f.attempt(context.Background(), unit) {
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// siteWithout compares the site's folders, with the writer's folders below
// files/ left out: what is left of them here is a difference.
func (r *frig) siteWithout(id string, folders ...string) []string {
	r.t.Helper()
	take := func(dir string) storetest.Snapshot {
		return storetest.Take(r.t, filepath.Join(dir, "sites", id), storetest.Options{})
	}
	w := take(r.wdir)
	for p := range w {
		for _, name := range folders {
			if under(p, "files/"+name) {
				delete(w, p)
			}
		}
	}
	return storetest.Diff(w, take(r.fdir))
}

func (r *frig) requireSiteWithout(what, id string, folders ...string) {
	r.t.Helper()
	if d := r.siteWithout(id, folders...); len(d) > 0 {
		r.t.Fatalf("%s: the site differs from the writer's without %q:\n%s", what, folders, strings.Join(d, "\n"))
	}
}

// put writes a file of the writer's tree with no mark.
func (r *frig) put(rel string, b []byte) {
	r.t.Helper()
	mustDo(r.t, os.MkdirAll(filepath.Dir(r.wabs(rel)), 0o755))
	mustDo(r.t, os.WriteFile(r.wabs(rel), b, 0o600))
}

// touchWhileSent changes rel's time on the writer whenever a part of it goes
// out, as a file a program keeps writing does.
func (r *frig) touchWhileSent(rel string) { r.touchWhileSentThen(rel, func() {}) }

// touchWhileSentThen is touchWhileSent, and then runs then.
func (r *frig) touchWhileSentThen(rel string, then func()) {
	var n atomic.Int64
	at := time.Now()
	r.setChunk(func(_, path string, _ int64) {
		if path == rel {
			os.Chtimes(r.wabs(rel), at, at.Add(time.Duration(n.Add(1))*time.Second))
			then()
		}
	})
}

func TestExcludedFolderIsNotFetchedAndIsRemoved(t *testing.T) {
	t.Parallel()
	h := newFolderRig()
	r := newFrig(t, frigOpts{folders: h})
	r.sync()
	r.settle(r.f, "the first copy")
	id, unit, db := r.dbSite()
	if !fexists(r.fabs(db + "/ibdata1")) {
		t.Fatal("the follower has no copy of the folder to begin with")
	}
	h.take(id)

	h.set(id, "db")
	r.put(db+"/ibdata1", randBytes(5, 4<<20))
	r.put(db+"/new.log", []byte("new"))
	r.put("sites/"+id+"/files/app.js", []byte("beside it"))
	whole, deltas := r.caller.calls(FilePath), r.caller.calls(DeltaPath)
	r.f.Recheck(id)
	r.drain(unit)
	if fexists(r.fabs(db)) {
		t.Error("the stale copy of the folder is still here")
	}
	r.requireSiteWithout("after the folder was left out", id, "db")
	if w, d := r.caller.calls(FilePath)-whole, r.caller.calls(DeltaPath)-deltas; w != 1 || d != 0 {
		t.Errorf("%d whole files and %d deltas were fetched, want the one file beside the folder", w, d)
	}
	h.only(t, id, "the copy without the folder", false, "db")
	if m, ok := r.fmeta(id); !ok || m.Mode != store.ModeContainer {
		t.Error("the site's meta.json is not here")
	}
	// Nothing outside that folder was touched, in no site.
	for role, s := range r.root.Sites {
		if s.ViewID != id {
			r.requireSiteWithout(role, s.ViewID)
		}
	}
}

func TestExcludedFolderEndsCleanInAReconciliation(t *testing.T) {
	t.Parallel()
	h := newFolderRig()
	r := newFrig(t, frigOpts{folders: h})
	id, unit, db := r.dbSite()
	h.set(id, "db")
	clean := func(what string, queued int) {
		t.Helper()
		r.mustReconcile(r.f)
		if q := r.f.lastQueued(); q != queued {
			t.Fatalf("%s: the reconciliation found %d differences, want %d", what, q, queued)
		}
		if p := r.settle(r.f, what); !p.Reconciled || !p.ReconcileClean {
			t.Fatalf("%s: %+v", what, p)
		}
		r.requireSiteWithout(what, id, "db")
	}
	r.mustReconcile(r.f)
	r.settle(r.f, "the first copy")
	if r.caller.calls(of(FilePath, unit, db+"/ibdata1")) != 0 {
		t.Fatal("the first copy fetched the folder that is left out")
	}
	clean("nothing differs", 0)

	// The writer's folder may change as it likes; anything else still counts.
	r.put(db+"/ibdata1", randBytes(6, 1<<20))
	clean("the folder changed on the writer", 0)
	r.put("sites/"+id+"/files/app.js", []byte("no mark names this"))
	clean("a file beside the folder", 1)
	mustDo(t, os.MkdirAll(r.fabs(db), 0o755))
	mustDo(t, os.WriteFile(r.fabs(db+"/stale"), []byte("stale"), 0o600))
	clean("a stale copy of the folder", 1)
}

// What a reconciliation cannot find out about a site is a difference, never
// "the same".
func TestASiteThatCannotBeComparedIsQueued(t *testing.T) {
	t.Parallel()
	h := newFolderRig()
	r := newFrig(t, frigOpts{folders: h})
	id, unit, _ := r.dbSite()
	h.set(id, "db")
	r.mustReconcile(r.f)
	r.settle(r.f, "the first copy")

	queued := func(what string) {
		t.Helper()
		if _, err := r.f.startReconcile(context.Background()); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if _, ok := pendingOf(r.f, unit); !ok {
			t.Fatalf("%s: the reconciliation took the site as equal", what)
		}
		if p := r.f.Progress(); p.ReconcileClean {
			t.Fatalf("%s: %+v", what, p)
		}
	}
	h.fail(id, errors.New("test: the record cannot be read"))
	queued("what is left out is not known")
	h.fail(id, nil)
	r.drain(unit)

	r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		if req.URL.Path == ManifestPath && req.URL.Query().Get("unit") == unit {
			return synthetic(http.StatusInternalServerError, "INTERNAL"), nil
		}
		return real()
	})
	queued("the manifest cannot be had")
	r.caller.setHook(nil)
	r.drain(unit)
	r.requireSiteWithout("once both answer", id, "db")
}

func TestCatchUpWithAnExcludedFolder(t *testing.T) {
	t.Parallel()
	h := newFolderRig()
	r := newFrig(t, frigOpts{reconcile: 24 * time.Hour, folders: h})
	id, _, db := r.dbSite()
	h.set(id, "db")
	r.run(r.f)
	waitUntil(t, loadedWait, "the first reconciliation", func() bool {
		p := r.f.Progress()
		return p.Reconciled && len(p.Pending) == 0
	})
	// Neither change has a mark: the catch-up finds what counts by itself.
	r.put(db+"/ibdata1", randBytes(7, 1<<20))
	r.put("sites/"+id+"/files/app.js", []byte("the journal missed this"))
	ctx, cancel := context.WithTimeout(context.Background(), loadedWait)
	defer cancel()
	if err := r.f.CatchUp(ctx, journal.Position{Epoch: 1, Seq: r.flushHead()}); err != nil {
		t.Fatalf("CatchUp: %v", err)
	}
	r.requireSiteWithout("after the catch-up", id, "db")
}

func TestFolderComesBackWhenNoLongerExcluded(t *testing.T) {
	t.Parallel()
	h := newFolderRig()
	r := newFrig(t, frigOpts{folders: h})
	id, unit, db := r.dbSite()
	h.set(id, "db")
	r.mustReconcile(r.f)
	r.settle(r.f, "the first copy")
	if fexists(r.fabs(db)) {
		t.Fatal("the folder is here although it is left out")
	}
	h.take(id)
	h.set(id)
	r.f.Recheck(id)
	r.drain(unit)
	r.requireEqual()
	h.only(t, id, "the folder came back", false)

	// Without a Recheck (this node stopped in between) a reconciliation
	// finds it.
	mustDo(t, os.RemoveAll(r.fabs(db)))
	r.mustReconcile(r.f)
	r.settle(r.f, "the reconciliation")
	r.requireEqual()
}

func TestAnUnknownExclusionChangesNothing(t *testing.T) {
	t.Parallel()
	h := newFolderRig()
	r := newFrig(t, frigOpts{folders: h})
	r.sync()
	r.settle(r.f, "the first copy")
	id, unit, db := r.dbSite()
	h.take(id)
	r.put(db+"/ibdata1", randBytes(5, 1<<20))
	r.put("sites/"+id+"/files/app.js", []byte("beside it"))
	mustDo(t, os.Remove(r.wabs("sites/"+id+"/files/"+store.ComposeFile)))
	files := func() storetest.Snapshot {
		return storetest.Take(t, r.fabs("sites/"+id+"/files"), storetest.Options{})
	}
	before := files()
	unchanged := func(what string) {
		t.Helper()
		whole, deltas := r.caller.calls(FilePath), r.caller.calls(DeltaPath)
		r.f.Recheck(id)
		r.applyOnce(unit)
		if _, ok := pendingOf(r.f, unit); !ok {
			t.Fatalf("%s: the unit is not tried again", what)
		}
		if d := storetest.Diff(before, files()); len(d) > 0 {
			t.Fatalf("%s: files changed:\n%s", what, strings.Join(d, "\n"))
		}
		if r.caller.calls(FilePath) != whole || r.caller.calls(DeltaPath) != deltas {
			t.Errorf("%s: files were fetched", what)
		}
		if got := h.take(id); len(got) != 0 {
			t.Errorf("%s: reported %+v", what, got)
		}
		if !r.f.Serves(id) {
			t.Errorf("%s: the site is not served any more", what)
		}
	}
	h.fail(id, errors.New("test: the record cannot be read"))
	unchanged("an error")

	// The site's own state does not wait for the answer.
	_, err := r.root.Store.SetLock(r.site("container"), &store.SiteLock{At: time.Now().UTC(), By: store.LockByAdmin, Reason: "meanwhile"})
	mustDo(t, err)
	r.f.Recheck(id)
	r.applyOnce(unit)
	if m, ok := r.fmeta(id); !ok || m.Locked == nil {
		t.Error("a lock waited for the answer")
	}
	h.fail(id, nil)

	// A name that is no folder of the root is an answer nobody understands,
	// not one to skip.
	for _, name := range []string{"", ".", "..", "db/sub", "../db", `db\sub`, ".sitebin-trusted", ".hidden", store.ComposeFile, "a\x00b"} {
		h.set(id, "db", name)
		unchanged("the name " + name)
	}
	h.set(id, "db")
	r.f.Recheck(id)
	r.drain(unit)
	r.requireSiteWithout("once the answer is known", id, "db")
}

// What is left out may change while the files are on their way. Then the
// copy that was made for the old answer is thrown away.
func TestAnExclusionThatChangesDuringACopyCommitsNothing(t *testing.T) {
	t.Parallel()
	h := newFolderRig()
	r := newFrig(t, frigOpts{folders: h})
	r.sync()
	r.settle(r.f, "the first copy")
	id, unit, db := r.dbSite()
	for _, c := range []struct {
		what         string
		before, then []string
	}{
		{"the folder counts again", []string{"db"}, nil},
		{"the folder is left out now", nil, []string{"db"}},
		{"the answer is lost", []string{"db"}, []string{".."}},
	} {
		h.set(id)
		r.f.Recheck(id)
		r.drain(unit)
		if !fexists(r.fabs(db + "/ibdata1")) {
			t.Fatalf("%s: no copy of the folder to begin with", c.what)
		}
		r.put("sites/"+id+"/files/app.js", []byte(c.what))
		h.take(id)
		h.set(id, c.before...)
		var once sync.Once
		r.f.testBeforeSiteLock = func(site string) {
			if site == id {
				once.Do(func() { h.set(id, c.then...) })
			}
		}
		r.f.Recheck(id)
		r.applyOnce(unit)
		r.f.testBeforeSiteLock = nil
		if b, err := os.ReadFile(r.fabs("sites/" + id + "/files/app.js")); err == nil && string(b) == c.what {
			t.Errorf("%s: the copy was committed", c.what)
		}
		if !fexists(r.fabs(db + "/ibdata1")) {
			t.Errorf("%s: the folder was removed for an answer that no longer stood", c.what)
		}
		if got := h.take(id); len(got) != 0 {
			t.Errorf("%s: reported %+v", c.what, got)
		}
		if _, ok := pendingOf(r.f, unit); !ok {
			t.Errorf("%s: the unit is not tried again", c.what)
		}
	}
}

// Only the folder itself is left out: not one whose name begins alike, not
// one of that name further down, and not a file or link that took its place.
func TestAFolderWithASimilarNameIsCopied(t *testing.T) {
	t.Parallel()
	h := newFolderRig()
	r := newFrig(t, frigOpts{folders: h})
	id, unit, db := r.dbSite()
	files := "sites/" + id + "/files/"
	for _, rel := range []string{"db2/x", "db.old/x", "db.txt", "app/db/x", "app/files/db/x", "xdb/x"} {
		r.put(files+rel, []byte(rel))
	}
	h.set(id, "db")
	r.mustReconcile(r.f)
	r.settle(r.f, "the copy")
	if fexists(r.fabs(db)) {
		t.Error("the folder is here although it is left out")
	}
	r.requireSiteWithout("the similar names", id, "db")
	for _, rel := range []string{"db2/x", "db.old/x", "db.txt", "app/db/x", "app/files/db/x", "xdb/x"} {
		if b, err := os.ReadFile(r.fabs(files + rel)); err != nil || string(b) != rel {
			t.Errorf("%s: %q, %v", rel, b, err)
		}
	}

	mustDo(t, os.RemoveAll(r.wabs(db)))
	r.put(db, []byte("a file now"))
	r.f.Recheck(id)
	r.drain(unit)
	if b, err := os.ReadFile(r.fabs(db)); err != nil || string(b) != "a file now" {
		t.Errorf("a file in the folder's place: %q, %v", b, err)
	}
	r.mustReconcile(r.f)
	if q := r.f.lastQueued(); q != 0 {
		t.Errorf("the reconciliation found %d differences", q)
	}
}

func TestSiteAppliedSaysWhenFilesChanged(t *testing.T) {
	t.Parallel()
	h := newFolderRig()
	r := newFrig(t, frigOpts{folders: h})
	r.sync()
	r.settle(r.f, "the first copy")
	id, unit, db := r.dbSite()
	h.take(id)
	r.put(db+"/redo.log", randBytes(1, 4096))
	r.touchWhileSent(db + "/redo.log")
	r.f.Recheck(id)
	r.applyOnce(unit)
	h.only(t, id, "a file changed during the copy", true)
	r.setChunk(nil)
	r.applyOnce(unit)
	h.only(t, id, "a copy at rest", false)
	r.requireEqual()

	// A file that went on the writer in the meantime is a change too, and
	// nothing the copy lacks.
	r.put(db+"/tmp.sort", []byte("for one query"))
	var went atomic.Bool
	r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		if req.URL.Path == FilePath && req.URL.Query().Get("path") == db+"/tmp.sort" && went.CompareAndSwap(false, true) {
			os.Remove(r.wabs(db + "/tmp.sort"))
		}
		return real()
	})
	r.f.Recheck(id)
	r.applyOnce(unit)
	if !went.Load() {
		t.Fatal("the file was never asked for: nothing was tested")
	}
	h.only(t, id, "a file went during the copy", true)
	r.drain(unit)
	r.requireEqual()
}

func TestSiteAppliedWhenNothingDiffers(t *testing.T) {
	t.Parallel()
	h := newFolderRig()
	r := newFrig(t, frigOpts{folders: h})
	r.sync()
	r.settle(r.f, "the first copy")
	id, unit, _ := r.dbSite()
	h.take(id)
	for range 2 {
		r.f.Recheck(id)
		r.drain(unit)
		h.only(t, id, "the copy is complete already", false)
	}
	h.set(id, "db")
	r.f.Recheck(id)
	r.drain(unit)
	h.take(id)
	r.f.Recheck(id)
	r.drain(unit)
	h.only(t, id, "the copy without the folder is complete already", false, "db")

	plain := r.site("plain").ViewID
	h.take(plain)
	r.f.Recheck(plain)
	r.drain(store.SiteUnit(plain))
	h.only(t, plain, "a site without containers", false)
}

func TestSiteAppliedNotAfterAPartialCopy(t *testing.T) {
	t.Parallel()
	h := newFolderRig()
	r := newFrig(t, frigOpts{folders: h})
	r.sync()
	r.settle(r.f, "the first copy")
	id, unit, db := r.dbSite()

	// One of two files cannot be had: nothing is applied, nothing reported.
	h.take(id)
	r.put(db+"/a.log", []byte("a"))
	r.put(db+"/b.log", []byte("b"))
	r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		if req.URL.Path == FilePath && req.URL.Query().Get("path") == db+"/b.log" {
			return nil, errors.New("test: the connection was reset")
		}
		return real()
	})
	r.f.Recheck(id)
	r.applyOnce(unit)
	if got := h.take(id); len(got) != 0 {
		t.Fatalf("a copy that failed was reported: %+v", got)
	}
	r.caller.setHook(nil)
	r.drain(unit)
	h.only(t, id, "the copy after the failure", false)

	// A commit that fails is no copy either.
	r.put(db+"/a.log", []byte("a2"))
	listed := r.more(of(ManifestPath, unit), 1) // the files' commit, not the meta's
	r.setBetween(func(u, step string) error {
		if u == unit && listed() {
			return errors.New("test: the disk is full")
		}
		return nil
	})
	r.f.Recheck(id)
	r.applyOnce(unit)
	if got := h.take(id); len(got) != 0 {
		t.Fatalf("a commit that failed was reported: %+v", got)
	}
	r.setBetween(nil)
	r.drain(unit)
	h.take(id)

	// A served site's file that grew past the manifest is left for the next
	// round: that round did not apply all of the files.
	plain := r.site("plain").ViewID
	pu, page := store.SiteUnit(plain), "sites/"+plain+"/files/growing.txt"
	r.put(page, []byte("one"))
	var grew atomic.Bool
	r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		if req.URL.Path == FilePath && req.URL.Query().Get("path") == page && grew.CompareAndSwap(false, true) {
			os.WriteFile(r.wabs(page), []byte("one and two"), 0o600)
		}
		return real()
	})
	r.f.Recheck(plain)
	r.applyOnce(pu)
	if !grew.Load() || fexists(r.fabs(page)) {
		t.Fatal("the file was not left for the next round: nothing was tested")
	}
	if got := h.take(plain); len(got) != 0 {
		t.Fatalf("a copy without one of its files was reported: %+v", got)
	}
	r.drain(pu)
	h.only(t, plain, "the round after it", false)
	r.requireEqual()
}

// A database's newest log grows all the time, so nearly every copy meets it
// larger than its manifest said. It is taken as it is then: without it the
// copy would never be complete.
func TestAGrowingFileOfAContainerIsCopied(t *testing.T) {
	t.Parallel()
	for name, size := range map[string]int{"whole": 4096, "delta": 2 << 20} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newFolderRig()
			r := newFrig(t, frigOpts{folders: h})
			r.sync()
			r.settle(r.f, "the first copy")
			id, unit, db := r.dbSite()
			log := db + "/binlog.000001"
			content := randBytes(3, size)
			r.put(log, content)
			r.f.Recheck(id)
			r.drain(unit)
			h.take(id)

			content = append(content, []byte("the manifest sees this")...)
			r.put(log, content)
			later := append(slices.Clone(content), []byte(", and not this")...)
			var grew atomic.Bool
			r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
				if (req.URL.Path == FilePath || req.URL.Path == DeltaPath) && grew.CompareAndSwap(false, true) {
					os.WriteFile(r.wabs(log), later, 0o600)
				}
				return real()
			})
			deltas := r.caller.calls(DeltaPath)
			r.f.Recheck(id)
			r.applyOnce(unit)
			if b, err := os.ReadFile(r.fabs(log)); err != nil || !bytes.Equal(b, later) {
				t.Fatalf("the follower's log has %d bytes (%v), the writer's %d", len(b), err, len(later))
			}
			if used := r.caller.calls(DeltaPath) > deltas; used != (name == "delta") {
				t.Fatalf("delta used: %v", used)
			}
			h.only(t, id, "the copy with the file that grew", true)
			r.drain(unit)
			r.requireEqual()
		})
	}
}

// Without somebody who waits for complete copies, a file that grew is left
// for the next round, as it always was.
func TestAGrowingFileWaitsWithoutSiteApplied(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	r.sync()
	r.settle(r.f, "the first copy")
	id, unit, db := r.dbSite()
	log := db + "/binlog.000001"
	r.put(log, []byte("one"))
	var grew atomic.Bool
	r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		if req.URL.Path == FilePath && grew.CompareAndSwap(false, true) {
			os.WriteFile(r.wabs(log), []byte("one and two"), 0o600)
		}
		return real()
	})
	r.f.Recheck(id)
	r.applyOnce(unit)
	if !grew.Load() || fexists(r.fabs(log)) {
		t.Fatal("the file that grew was not left for the next round")
	}
	r.drain(unit)
	r.requireEqual()
}

// Without a folder to leave out, a reconciliation asks the writer for nothing
// more than its digests.
func TestReconciliationAsksForNoManifestWithoutAnExclusion(t *testing.T) {
	t.Parallel()
	for name, h := range map[string]*folderRig{"nobody to ask": nil, "nothing left out": newFolderRig()} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newFrig(t, frigOpts{folders: h})
			r.sync()
			r.settle(r.f, "the first copy")
			r.flushHead()
			r.mustReconcile(r.f)
			r.settle(r.f, "what the journal named late")
			asked := r.caller.calls(ManifestPath)
			r.mustReconcile(r.f)
			if n := r.caller.calls(ManifestPath) - asked; n != 0 {
				t.Errorf("a reconciliation that found nothing asked for %d manifests", n)
			}
		})
	}
}

// A site that is gone on the writer goes here too, whoever cannot say what
// is left out of it, and nobody is told that its files are complete.
func TestAGoneSiteIsRemovedWithoutAsking(t *testing.T) {
	t.Parallel()
	h := newFolderRig()
	r := newFrig(t, frigOpts{folders: h})
	r.sync()
	r.settle(r.f, "the first copy")
	id, unit, _ := r.dbSite()
	h.take(id)
	h.fail(id, errors.New("test: the record cannot be read"))
	mustDo(t, r.root.Store.Delete(r.site("container")))
	r.f.Recheck(id)
	r.drain(unit)
	if fexists(r.fabs("sites/" + id + "/files")) {
		t.Error("the files of a site that is gone are still here")
	}
	if got := h.take(id); len(got) != 0 {
		t.Errorf("reported %+v for a site that is gone", got)
	}
}

// SiteApplied may use the follower, and is told what that copy left out,
// whatever the answer has become since.
func TestSiteAppliedHoldsNoLock(t *testing.T) {
	t.Parallel()
	h := newFolderRig()
	r := newFrig(t, frigOpts{folders: h})
	r.sync()
	r.settle(r.f, "the first copy")
	id, unit, db := r.dbSite()
	h.take(id)
	h.set(id, "db")
	// The commit runs: the last question is behind it.
	r.setBetween(func(u, step string) error {
		if u == unit && !fexists(r.fabs(db)) {
			h.set(id)
		}
		return nil
	})
	var once sync.Once
	var free atomic.Bool
	h.then = func(c appliedCall) {
		once.Do(func() {
			r.f.Progress()
			if ss := r.f.siteState(id); ss.mu.TryLock() {
				ss.mu.Unlock()
				free.Store(true)
			}
			r.f.Recheck(id)
		})
	}
	r.f.Recheck(id)
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.f.attempt(context.Background(), unit) // the tighten and the meta
		r.f.attempt(context.Background(), unit) // the files
	}()
	select {
	case <-done:
	case <-time.After(settleWait):
		t.Fatal("the callback waits for a lock the apply holds")
	}
	if !free.Load() {
		t.Error("the callback ran under the site's mutex")
	}
	h.only(t, id, "the copy without the folder", false, "db")
	if out, _ := h.exclude(id); len(out) != 0 {
		t.Fatal("the answer did not change during the commit: nothing was tested")
	}
	if _, ok := pendingOf(r.f, unit); !ok {
		t.Fatal("the callback's Recheck is lost")
	}
	r.setBetween(nil)
	h.mu.Lock()
	h.then = nil
	h.mu.Unlock()
	r.drain(unit)
	h.only(t, id, "the folder is back", false)
	r.requireEqual()
}

// Recheck never moves the applied position back, and leaves the record a
// unit waits for where it is.
func TestRecheckKeepsThePosition(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	id, unit, _ := r.dbSite()
	queued := func() uint64 {
		t.Helper()
		p, ok := pendingOf(r.f, unit)
		if !ok {
			t.Fatal("the site is not queued")
		}
		return p.Seq
	}
	// Before the first record.
	r.f.Recheck(id)
	if queued() == 0 {
		t.Error("queued at 0: the node reports that it applied nothing at all")
	}
	r.flushHead()
	r.mustReconcile(r.f)
	at := r.settle(r.f, "the first copy").Applied
	r.requireEqual()
	if at.Seq == 0 {
		t.Fatal("no position to keep")
	}
	r.f.Recheck(id)
	queued()
	if got := r.f.Progress().Applied; got != at {
		t.Errorf("a recheck moved the applied position from %v to %v", at, got)
	}
	r.drain(unit)

	// A record waits already: it stays unapplied.
	r.j.Mark(unit, true)
	seq := r.flushHead()
	u, err := units.Parse(unit)
	mustDo(t, err)
	r.f.mu.Lock()
	r.f.cursor.Seq = seq + 10 // ten records of other units came after it
	r.f.enqueueLocked(u, seq, r.f.now())
	r.f.mu.Unlock()
	r.f.Recheck(id)
	if got := queued(); got != seq {
		t.Errorf("the unit's record moved from %d to %d", seq, got)
	}
	if got := r.f.Progress().Applied.Seq; got != seq-1 {
		t.Errorf("applied %d, want %d: the record is not applied", got, seq-1)
	}
	r.f.Recheck("not a site")
	r.f.Recheck("")
	if n := len(r.f.Progress().Pending); n != 1 {
		t.Errorf("%d units pending, want 1", n)
	}
}

// The report names the folders that are here now, so that nobody takes "the
// copy is complete" for "the database is here": the writer may have none.
func TestSiteAppliedNamesTheFoldersThatAreHere(t *testing.T) {
	t.Parallel()
	h := newFolderRig()
	r := newFrig(t, frigOpts{folders: h})
	r.sync()
	r.settle(r.f, "the first copy")
	id, unit, db := r.dbSite()
	round := func(what string, changing bool, leftOut ...string) SiteCopy {
		t.Helper()
		h.take(id)
		r.f.Recheck(id)
		r.applyOnce(unit)
		c := h.only(t, id, what, changing, leftOut...)
		r.drain(unit)
		h.take(id)
		return c
	}
	round("nothing differs", false).holds(t, "nothing differs", "db")

	r.put("sites/"+id+"/files/a/deep/x", []byte("x"))
	r.put("sites/"+id+"/files/zz/x", []byte("x"))
	r.put("sites/"+id+"/files/beside.txt", []byte("in no folder"))
	round("more folders", false).holds(t, "more folders", "a", "db", "zz")
	h.set(id, "db")
	round("one is left out", false, "db").holds(t, "one is left out", "a", "zz")
	h.set(id)
	round("it is back", false).holds(t, "it is back", "a", "db", "zz")

	// The writer has no such folder: the copy is complete, and it is not here.
	mustDo(t, os.RemoveAll(r.wabs(db)))
	round("the writer has none", false).holds(t, "the writer has none", "a", "zz")
	if fexists(r.fabs(db)) {
		t.Fatal("the folder is still here: nothing was tested")
	}
	h.set(id, "db")
	round("left out, and the writer has none", false, "db").holds(t, "left out, and the writer has none", "a", "zz")
	h.set(id)
	round("counted again, and the writer has none", false).holds(t, "counted again, and the writer has none", "a", "zz")
	mustDo(t, os.MkdirAll(r.wabs(db+"/mysql"), 0o755))
	round("the writer's is empty", false).holds(t, "the writer's is empty", "a", "zz")

	// It went while the copy was made.
	r.put(db+"/ibdata1", []byte("for a moment"))
	r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		if req.URL.Path == FilePath {
			os.RemoveAll(r.wabs(db))
		}
		return real()
	})
	round("it went during the copy", true).holds(t, "it went during the copy", "a", "zz")
	r.caller.setHook(nil)
	r.requireEqual()
}

// A copy that began at one writer and ended at the next is no copy of either.
func TestACopyAcrossAChangeOfTheWriterIsNotReported(t *testing.T) {
	t.Parallel()
	h := newFolderRig()
	r := newFrig(t, frigOpts{folders: h})
	r.sync()
	r.settle(r.f, "the first copy")
	id, _, db := r.dbSite()
	plain := r.site("plain").ViewID
	for _, c := range []struct {
		what, id, put string
		folders       []string
	}{
		{"files differ", id, db + "/new.log", []string{"db"}},
		{"nothing differs", id, "", []string{"db"}},
		{"a site without a database", plain, "sites/" + plain + "/files/new/page.html", []string{"a", "d", "new", "stable"}},
	} {
		if c.put != "" {
			r.put(c.put, []byte("new"))
		}
		unit := store.SiteUnit(c.id)
		h.take(c.id)
		r.applyAcross(c.id)
		if got := h.take(c.id); len(got) != 0 {
			t.Errorf("%s: reported %+v", c.what, got)
		}
		if _, ok := pendingOf(r.f, unit); !ok {
			t.Errorf("%s: the unit is not applied again, so nobody ever hears of the copy", c.what)
		}
		r.drain(unit)
		h.only(t, c.id, c.what+": the round after it", false).holds(t, c.what, c.folders...)
	}
	r.requireEqual()
}

// applyAcross applies the site once, with the epoch of the next writer from
// the moment its files are fetched.
func (r *frig) applyAcross(id string) {
	r.t.Helper()
	var once sync.Once
	r.f.testBeforeSiteLock = func(site string) {
		if site == id {
			once.Do(func() { r.fEpoch.Store(2) })
		}
	}
	r.f.Recheck(id)
	r.applyOnce(store.SiteUnit(id))
	r.f.testBeforeSiteLock = nil
	r.fEpoch.Store(1)
}

// Nor is it applied, whether or not anybody is told of the copies: the files
// of a database from two writers are no database. Any other site goes in as
// it came, and the reconciliation after the change finds what is left.
func TestACopyAcrossAChangeOfTheWriterIsNotApplied(t *testing.T) {
	t.Parallel()
	r := newFrig(t, frigOpts{})
	r.sync()
	r.settle(r.f, "the first copy")
	id, unit, db := r.dbSite()
	plain := r.site("plain").ViewID
	page := "sites/" + plain + "/files/beside.txt"
	before := storetest.Take(t, r.fabs(db), storetest.Options{})
	r.put(db+"/ibdata1", []byte("the old writer's"))
	r.put(db+"/new.log", []byte("the old writer's"))
	r.applyAcross(id)
	if d := storetest.Diff(before, storetest.Take(t, r.fabs(db), storetest.Options{})); len(d) > 0 {
		t.Errorf("files of a copy from two writers were applied:\n%s", strings.Join(d, "\n"))
	}
	if p, ok := pendingOf(r.f, unit); !ok || p.Failing != "" {
		t.Errorf("%+v, pending %v; want it applied again", p, ok)
	}
	r.drain(unit)

	r.put(page, []byte("a page"))
	r.applyAcross(plain)
	if !fexists(r.fabs(page)) {
		t.Error("a site without a database waited")
	}
	r.drain(store.SiteUnit(plain))
	r.requireEqual()
}

// Only a container site has a database to leave out. One that left container
// mode is served from its files, so it gets all of them, whatever is said of
// it or cannot be said.
func TestOnlyAContainerSiteHasFoldersLeftOut(t *testing.T) {
	t.Parallel()
	h := newFolderRig()
	r := newFrig(t, frigOpts{folders: h})
	plain := r.site("plain").ViewID
	r.put("sites/"+plain+"/files/db/page.html", []byte("a page"))
	id, unit, db := r.dbSite()
	h.set(plain, "db")
	h.set(id, "db")
	r.mustReconcile(r.f)
	r.settle(r.f, "the first copy")
	if c := h.only(t, plain, "a site that is no container site", false); !slices.Contains(c.Folders, "db") {
		t.Errorf("a site that is no container site: reported the folders %q", c.Folders)
	}
	r.requireSiteWithout("a site that is no container site", plain)
	if fexists(r.fabs(db)) {
		t.Fatal("the container site's folder is here although it is left out")
	}

	mustDo(t, r.root.Store.Update(r.site("container"), func(m *store.Meta) error {
		m.Mode, m.Container = store.ModeWebserver, nil
		return nil
	}))
	r.mustReconcile(r.f)
	r.drain(unit)
	r.requireEqual()
	clean := func(what string) {
		t.Helper()
		r.flushHead()
		r.mustReconcile(r.f)
		r.settle(r.f, what)
		r.mustReconcile(r.f)
		if q := r.f.lastQueued(); q != 0 {
			t.Errorf("%s: the reconciliation found %d differences", what, q)
		}
	}
	clean("the site left container mode")
	mustDo(t, os.RemoveAll(r.fabs(db)))
	r.mustReconcile(r.f)
	if q := r.f.lastQueued(); q != 1 {
		t.Errorf("a folder that is missing here is no difference: %d found", q)
	}
	r.settle(r.f, "the folder is back")

	h.fail(id, errors.New("test: the record cannot be read"))
	h.fail(plain, errors.New("test: the record cannot be read"))
	r.put("sites/"+plain+"/files/index.html", []byte("a new page"))
	r.f.Recheck(plain)
	r.drain(store.SiteUnit(plain))
	clean("the answer cannot be had")
	r.requireEqual()
}

// A site that is gone in one of the two reads only is no complete copy, and
// is applied again.
func TestASiteThatIsGoneForAMomentIsNotReported(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		what string
		gone func(req *http.Request, resp *http.Response) *http.Response
	}{
		{"in the manifest", func(req *http.Request, resp *http.Response) *http.Response {
			if req.URL.Path != ManifestPath {
				return nil
			}
			return rewriteJSON(resp, func(a *ManifestAnswer) { a.Entries, a.Site = nil, &SiteAnswer{} })
		}},
		{"right before the commit", func(req *http.Request, resp *http.Response) *http.Response {
			if req.URL.Path != SitePath {
				return nil
			}
			return rewriteJSON(resp, func(a *SiteAnswer) { *a = SiteAnswer{} })
		}},
	} {
		t.Run(c.what, func(t *testing.T) {
			t.Parallel()
			h := newFolderRig()
			r := newFrig(t, frigOpts{folders: h})
			r.sync()
			r.settle(r.f, "the first copy")
			site := r.site("plain")
			id, unit := site.ViewID, store.SiteUnit(site.ViewID)
			h.take(id)
			var listed atomic.Bool // the tighten before it reads the site too
			var gone atomic.Int64
			r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
				resp, err := real()
				qv := req.URL.Query()
				if err != nil || qv.Get("unit") != unit && qv.Get("id") != id {
					return resp, err
				}
				if req.URL.Path == ManifestPath {
					listed.Store(true)
				}
				if listed.Load() {
					if a := c.gone(req, resp); a != nil {
						gone.Add(1)
						return a, nil
					}
				}
				return resp, nil
			})
			r.f.Recheck(id)
			r.applyOnce(unit)
			if gone.Load() != 1 {
				t.Fatalf("the site was gone in %d reads, want one", gone.Load())
			}
			if got := h.take(id); len(got) != 0 {
				t.Errorf("reported %+v", got)
			}
			if _, ok := pendingOf(r.f, unit); !ok {
				t.Error("the site is not applied again")
			}
			r.caller.setHook(nil)
			r.drain(unit)
			h.only(t, id, "the site is there", false)
			r.requireEqual()
		})
	}
}

// Whoever asks again in every report gets one copy after each pause, not one
// after the other. A change of the site never waits for that, and a copy that
// is only asked for again makes the node neither late nor busy meanwhile.
func TestARecheckInEveryReportIsBounded(t *testing.T) {
	t.Parallel()
	h := newFolderRig()
	r := newFrig(t, frigOpts{folders: h, recheckPause: time.Hour})
	r.sync()
	r.settle(r.f, "the first copy")
	id, unit, db := r.dbSite()
	h.then = func(c appliedCall) {
		if c.site == id {
			r.f.Recheck(id)
		}
	}
	h.take(id)
	pause := func(d time.Duration) {
		ss := r.f.siteState(id)
		r.f.mu.Lock()
		defer r.f.mu.Unlock()
		r.f.recheckPause = d
		if ss.recheck != nil { // it waits for the pause before
			ss.recheck.Stop()
			ss.recheck = nil
		}
	}
	// The next copy waits before its commit once hold is set.
	var hold atomic.Bool
	held, goOn := make(chan struct{}), make(chan struct{})
	r.f.testBeforeSiteLock = func(site string) {
		if site == id && hold.CompareAndSwap(true, false) {
			held <- struct{}{}
			<-goOn
		}
	}
	pause(0)
	r.f.Recheck(id)
	pause(time.Hour)
	r.run(r.f)
	reports := func() int {
		h.mu.Lock()
		defer h.mu.Unlock()
		n := 0
		for _, c := range h.calls {
			if c.site == id {
				n++
			}
		}
		return n
	}
	waitUntil(t, settleWait, "the first report", func() bool { return reports() == 1 })
	r.f.Recheck(id) // from elsewhere, in the pause
	time.Sleep(3 * time.Second)
	if n := reports(); n != 1 {
		t.Fatalf("%d copies in a pause of an hour", n)
	}
	if p := r.f.Progress(); len(p.Pending) != 0 {
		t.Fatalf("the recheck that waits counts as a change not applied: %+v", p.Pending)
	}
	ctx, cancel := context.WithTimeout(context.Background(), settleWait)
	defer cancel()
	if err := r.f.CatchUp(ctx, journal.Position{Epoch: 1, Seq: r.flushHead()}); err != nil {
		t.Fatalf("CatchUp: %v", err)
	}
	// A record of the site is applied at once.
	h.take(id)
	r.put("sites/"+id+"/files/app.js", []byte("a change"))
	r.j.Mark(unit, true)
	waitUntil(t, settleWait, "the change in the pause", func() bool { return fexists(r.fabs("sites/" + id + "/files/app.js")) })
	waitUntil(t, settleWait, "its report", func() bool { return reports() == 1 })

	// And so is one that came while a copy was made, whose report asks again.
	hold.Store(true)
	r.put("sites/"+id+"/files/app.js", []byte("another change"))
	r.j.Mark(unit, true)
	select {
	case <-held:
	case <-time.After(settleWait):
		t.Fatal("the change was not copied")
	}
	r.put(db+"/late.log", []byte("late"))
	r.j.Mark(unit, true)
	head := r.flushHead()
	received := waitBool(settleWait, func() bool { return r.f.book().cursor.Seq >= head })
	goOn <- struct{}{}
	if !received {
		t.Fatal("the record of the late change was not received")
	}
	waitUntil(t, settleWait, "the change during the copy", func() bool { return fexists(r.fabs(db + "/late.log")) })

	// A short pause: at most one copy each.
	const short = 300 * time.Millisecond
	pause(short)
	h.take(id)
	start := time.Now()
	r.j.Mark(unit, true)
	waitUntil(t, settleWait, "copy after copy", func() bool { return reports() >= 4 })
	if n, most := reports(), int(time.Since(start)/short)+2; n > most {
		t.Errorf("%d copies in %v, want at most %d", n, time.Since(start), most)
	}
}

// The pause is there without anybody setting it, and a recheck in it is kept
// until an apply reports again: one that is still to come, or one of its own.
func TestRecheckWaitsByDefault(t *testing.T) {
	t.Parallel()
	h := newFolderRig()
	r := newFrig(t, frigOpts{folders: h, recheckPause: -1})
	r.sync()
	r.settle(r.f, "the first copy")
	id, unit, db := r.dbSite()
	if p := r.f.recheckPause; p < time.Second || p > time.Minute {
		t.Fatalf("a pause of %v", p)
	}
	// recheck asks for a copy the time ago after the last report, and says
	// how it is kept: as a pending unit, on a timer.
	recheck := func(ago time.Duration, prepare func(p *pend)) (pending, timer bool) {
		t.Helper()
		ss := r.f.siteState(id)
		r.f.mu.Lock()
		ss.told = time.Now().Add(-ago)
		if ss.recheck != nil {
			ss.recheck.Stop()
			ss.recheck = nil
		}
		if p := r.f.pending[unit]; prepare != nil {
			prepare(p)
		}
		r.f.mu.Unlock()
		r.f.Recheck(id)
		r.f.mu.Lock()
		defer r.f.mu.Unlock()
		return r.f.pending[unit] != nil, ss.recheck != nil
	}
	if pending, timer := recheck(0, nil); pending || !timer {
		t.Fatalf("right after a report: pending %v, on a timer %v", pending, timer)
	}
	if pending, timer := recheck(time.Hour, nil); !pending || timer {
		t.Fatalf("long after a report: pending %v, on a timer %v", pending, timer)
	}
	r.drain(unit)

	// A hot copy is tried again after a second. That one reports, so nothing
	// else is needed, and the recheck does not hurry it either.
	r.put(db+"/redo.log", randBytes(1, 4096))
	r.touchWhileSent(db + "/redo.log")
	recheck(time.Hour, nil)
	r.applyOnce(unit)
	var due time.Time
	if pending, timer := recheck(0, func(p *pend) { due = p.notBefore }); !pending || timer {
		t.Fatalf("while a retry waits: pending %v, on a timer %v", pending, timer)
	}
	r.f.mu.Lock()
	if at := r.f.pending[unit].notBefore; due.IsZero() || !at.Equal(due) {
		t.Errorf("the retry was moved from %v to %v", due, at)
	}
	r.f.mu.Unlock()
	// One whose files are done waits for the site's state only: no copy of it
	// is to come.
	if pending, timer := recheck(0, func(p *pend) { p.filesVer = p.ver }); !pending || !timer {
		t.Fatalf("while only the state is late: pending %v, on a timer %v", pending, timer)
	}
}

// A database that writes all the time changes a file during every copy. What
// its site reports then is the age of the newest complete copy, not of the
// first record.
func TestABusyDatabaseReportsTheAgeOfItsLastCopy(t *testing.T) {
	t.Parallel()
	clk := &tickClock{t: time.Now()}
	r := newFrig(t, frigOpts{fNow: clk.Now}) // nothing is left out, and nobody is told
	r.sync()
	r.settle(r.f, "the first copy")
	id, unit, db := r.dbSite()
	r.put(db+"/redo.log", randBytes(1, 4096))
	r.touchWhileSent(db + "/redo.log")
	start := clk.Now()
	r.f.Recheck(id)
	for i := 1; i <= 3; i++ {
		began := start.Add(time.Duration(i) * 20 * time.Minute)
		clk.Set(began)
		r.touchWhileSentThen(db+"/redo.log", func() { clk.Set(began.Add(10 * time.Minute)) }) // the copy takes long
		r.applyOnce(unit)
		p, ok := pendingOf(r.f, unit)
		if !ok || !p.ContainerFiles {
			t.Fatalf("copy %d: %+v, pending %v; want the container's files pending", i, p, ok)
		}
		if p.Received.Before(began) || p.Received.After(began.Add(time.Minute)) {
			t.Fatalf("copy %d began at %v, the site reports %v", i, began, p.Received)
		}
	}
	// A copy that fails is none: the age goes on from the last one.
	last, _ := pendingOf(r.f, unit)
	r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		if req.URL.Path == FilePath {
			return nil, errors.New("test: the connection was reset")
		}
		return real()
	})
	clk.Set(start.Add(5 * time.Hour))
	r.applyOnce(unit)
	if p, _ := pendingOf(r.f, unit); !p.Received.Equal(last.Received) {
		t.Errorf("a copy that failed moved the time from %v to %v", last.Received, p.Received)
	}
	r.caller.setHook(nil)
	r.setChunk(nil)
	r.drain(unit)
	r.requireEqual()
}

// While the site's own state is not applied exactly, a copy of its files says
// nothing about a lock or a password that is still missing here.
func TestAHotCopyNeverHidesAStateThatIsLate(t *testing.T) {
	t.Parallel()
	clk := &tickClock{t: time.Now()}
	r := newFrig(t, frigOpts{fNow: clk.Now})
	r.sync()
	r.settle(r.f, "the first copy")
	id, unit, db := r.dbSite()
	r.put(db+"/redo.log", randBytes(1, 4096))
	r.touchWhileSent(db + "/redo.log")
	// No two reads of the site's state are the same: it changes all the time.
	var n atomic.Int64
	r.caller.setHook(func(req *http.Request, real func() (*http.Response, error)) (*http.Response, error) {
		resp, err := real()
		if err != nil || req.URL.Path != SitePath || req.URL.Query().Get("id") != id {
			return resp, err
		}
		return rewriteJSON(resp, func(a *SiteAnswer) { a.Mtime += n.Add(1) }), nil
	})
	start := clk.Now()
	r.f.Recheck(id)
	first, _ := pendingOf(r.f, unit)
	clk.Set(start.Add(20 * time.Minute))
	fetched := r.more(of(FilePath, unit, db+"/redo.log"), 1)
	r.applyOnce(unit)
	if !fetched() || !fexists(r.fabs(db+"/redo.log")) {
		t.Fatal("no copy was made: nothing was tested")
	}
	p, ok := pendingOf(r.f, unit)
	if !ok || p.ContainerFiles {
		t.Fatalf("%+v, pending %v; want the site's state pending", p, ok)
	}
	if !p.Received.Equal(first.Received) {
		t.Errorf("the copy moved the time from %v to %v", first.Received, p.Received)
	}
}

// Nothing may be queued once a switchover has looked at what is pending. So a
// recheck that waits for its pause ends with the report of any copy that began
// after it, since that is the answer, and with no other.
func TestACopyThatBeganAfterARecheckSettlesIt(t *testing.T) {
	t.Parallel()
	h := newFolderRig()
	r := newFrig(t, frigOpts{folders: h, recheckPause: time.Hour})
	r.sync()
	r.settle(r.f, "the first copy")
	id, unit, _ := r.dbSite()
	u, err := units.Parse(unit)
	if err != nil {
		t.Fatal(err)
	}
	ss := r.f.siteState(id)
	waits := func() bool {
		r.f.mu.Lock()
		defer r.f.mu.Unlock()
		return ss.recheck != nil
	}
	// copy makes one copy of the site, which is reported, as a change does.
	copy := func(what string) {
		t.Helper()
		time.Sleep(20 * time.Millisecond) // more than a clock's step
		r.f.mu.Lock()
		timer := ss.recheck
		ss.recheck, r.f.recheckPause = nil, 0
		r.f.recheckLocked(u)
		ss.recheck, r.f.recheckPause = timer, time.Hour
		r.f.mu.Unlock()
		h.take(id)
		r.applyOnce(unit)
		h.only(t, id, what, false)
	}
	copy("the copy before")
	if r.f.Queued(id) {
		t.Fatal("something is queued to begin with")
	}

	r.f.Recheck(id)
	if !waits() || !r.f.Queued(id) {
		t.Fatalf("a recheck in the pause: on a timer %v, still to come %v", waits(), r.f.Queued(id))
	}
	if p := r.f.Progress(); len(p.Pending) != 0 {
		t.Fatalf("it counts as a change not applied: %+v", p.Pending)
	}
	copy("a copy after the recheck")
	if waits() || r.f.Queued(id) {
		t.Error("a copy that began after the recheck did not settle it")
	}

	// This copy asked what to leave out before the recheck: it doesn't know why.
	r.f.testBeforeSiteLock = func(site string) {
		if site == id {
			r.f.Recheck(id)
		}
	}
	copy("a copy with a recheck in the middle")
	r.f.testBeforeSiteLock = nil
	if !waits() || !r.f.Queued(id) {
		t.Error("a copy that began before the recheck settled it")
	}

	// What the callback asks for is another recheck.
	h.then = func(c appliedCall) {
		if c.site == id {
			r.f.Recheck(id)
		}
	}
	copy("a copy whose report asks again")
	if !waits() {
		t.Error("what the callback asked for is lost")
	}
	if r.f.Queued("not a site") {
		t.Error("a name that is no site's is queued")
	}
}

// A timer that has fired already still waits for the lock: what it asks for is
// settled, too, and a recheck that came after it is not its own.
func TestASettledRecheckThatHasFiredDoesNothing(t *testing.T) {
	t.Parallel()
	h := newFolderRig()
	r := newFrig(t, frigOpts{folders: h, recheckPause: 30 * time.Millisecond})
	r.sync()
	r.settle(r.f, "the first copy")
	id, unit, _ := r.dbSite()
	u, err := units.Parse(unit)
	if err != nil {
		t.Fatal(err)
	}
	ss := r.f.siteState(id)
	r.f.mu.Lock()
	ss.told = time.Now()
	ss.asked = r.f.now()
	r.f.recheckLocked(u)
	if ss.recheck == nil {
		t.Fatal("no timer")
	}
	time.Sleep(200 * time.Millisecond) // it fires
	ss.settle(r.f.now().Add(time.Hour))
	r.f.recheckPause = time.Hour
	ss.told = time.Now()
	r.f.recheckLocked(u) // a later one, whose pause is long
	later := ss.recheck
	r.f.mu.Unlock()
	time.Sleep(200 * time.Millisecond)
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	if r.f.pending[unit] != nil {
		t.Error("the recheck that was settled queued the site")
	}
	if later == nil || ss.recheck != later {
		t.Error("the later one is gone")
	}
}
