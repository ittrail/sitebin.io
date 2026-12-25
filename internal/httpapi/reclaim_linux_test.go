package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/fsx/fsxtest"
	"github.com/ittrail/sitebin.io/internal/store"
)

// rootsFolder makes a folder of root's with the file f in it among the site's
// files, as the Engine does, and answers what the reclaimer does with it.
func rootsFolder(t *testing.T, asRoot func(func()), site *store.Site, rel string, mode os.FileMode) (giveBack func()) {
	t.Helper()
	dir, uid := filepath.Join(site.ContentDir(), filepath.FromSlash(rel)), os.Geteuid()
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { asRoot(func() { os.RemoveAll(dir) }) })
	asRoot(func() {
		f, old := filepath.Join(dir, "f"), time.Now().Add(-time.Hour)
		if err := errors.Join(os.Mkdir(dir, mode), os.WriteFile(f, []byte("app"), 0o644), os.Chtimes(f, old, old)); err != nil {
			t.Error(err)
		}
	})
	return func() {
		asRoot(func() {
			if err := os.Chown(dir, uid, uid); err != nil {
				t.Error(err)
			}
		})
	}
}

// The reclaimer can take a minute, and nothing is locked meanwhile. So a
// take-over asks everything again before it is tried the second time, and
// answers as if the change had come before the first.
func TestATakeOverAsksAgainAfterTheReclaimer(t *testing.T) {
	asRoot := fsxtest.AsUser(t)
	protect := func(on bool) func(*store.Meta) {
		return func(m *store.Meta) { m.ViewPasswordProtected, m.ViewPasswordHash = on, "hash" }
	}
	edit := func(ofB bool, fn func(*store.Meta)) func(t *testing.T, p *abPair) {
		return func(t *testing.T, p *abPair) {
			site := p.a
			if ofB {
				site = p.b
			}
			editMeta(t, p.env, site, fn)
		}
	}
	give := func(site func(*abPair) *store.Site) func(t *testing.T, p *abPair) {
		return func(t *testing.T, p *abPair) {
			if _, err := p.st.TransferOwner(site(p), "acct-1", "acct-3", nil, nil); err != nil {
				t.Error(err)
			}
		}
	}
	lock := func(site func(*abPair) *store.Site) func(t *testing.T, p *abPair) {
		return func(t *testing.T, p *abPair) {
			if _, err := p.st.SetLock(site(p), &store.SiteLock{By: store.LockByAdmin}); err != nil {
				t.Error(err)
			}
		}
	}
	a, b := func(p *abPair) *store.Site { return p.a }, func(p *abPair) *store.Site { return p.b }
	for name, c := range map[string]struct {
		before func(t *testing.T, p *abPair)
		during func(t *testing.T, p *abPair)
		mode   os.FileMode // of the folder the reclaimer gives back; 0 is 0755
		known  bool        // the request says make_public
		code   int
		text   string // in the answer
		said   bool   // the end warns that the files are public now
	}{
		"nothing changes":                       {code: 200},
		"nothing changes, and it was closed":    {mode: 0o700, code: 200},
		"version b gets a password":             {during: edit(true, protect(true)), code: 409, text: "make_public"},
		"version b gets a password, known":      {during: edit(true, protect(true)), known: true, code: 200, said: true},
		"both have one, then the site has none": {before: func(t *testing.T, p *abPair) { edit(true, protect(true))(t, p); edit(false, protect(true))(t, p) }, during: edit(false, protect(false)), code: 409, text: "make_public"},
		"version b's password goes":             {before: edit(true, protect(true)), during: edit(true, protect(false)), known: true, code: 200},
		"version b is closed to visitors":       {during: func(t *testing.T, p *abPair) { closeSite(t, p.env, p.b.ViewID) }, code: 409, text: "closed to visitors"},
		"version b is locked":                   {during: lock(b), code: 409, text: "The other site is locked."},
		"version b changes hands":               {during: give(b), code: 409, text: "belong to different owners"},
		"version b becomes a container":         {during: edit(true, func(m *store.Meta) { m.Mode = store.ModeContainer }), code: 409, text: "container"},
		"version b is deleted": {during: func(t *testing.T, p *abPair) {
			if err := p.st.Delete(p.b); err != nil {
				t.Error(err)
			}
		}, code: 409, text: "was deleted"},
		"the site is locked":     {during: lock(a), code: 403, text: "locked"},
		"the site changes hands": {during: give(a), code: 409, text: "changed hands"},
		"the site gets a file": {during: func(t *testing.T, p *abPair) {
			saveFiles(t, p.env, p.a, map[string]string{"late.txt": "a"})
		}, code: 409, text: "would be lost"},
		// Nobody could read it before, so nothing tells what is new in it but
		// the time.
		"the site gets a file where it was closed": {mode: 0o700, during: func(t *testing.T, p *abPair) {
			saveFiles(t, p.env, p.a, map[string]string{"app/var/late.txt": "a"})
		}, code: 409, text: "would be lost"},
		"the test ends": {during: func(t *testing.T, p *abPair) {
			if err := p.st.EndTest(p.a, p.a.Meta.Test.ID, "a", nil); err != nil {
				t.Error(err)
			}
		}, code: 409},
		// Trusted, the page is let in and noted; untrusted, it would hold the site.
		"the site is not trusted any more": {before: func(t *testing.T, p *abPair) {
			saveFiles(t, p.env, p.b, map[string]string{"index.html": kitHTML})
		}, during: func(t *testing.T, p *abPair) {
			if err := p.st.SetTrusted(p.a, false); err != nil {
				t.Error(err)
			}
		}, code: 403, text: "did not pass this server's check"},
		// A plan is not asked at the end of a test, before or after.
		"the plan allows no tests any more": {during: edit(false, func(m *store.Meta) { m.QuotaABTests = new(false) }), code: 200},
	} {
		t.Run(name, func(t *testing.T) {
			p, _ := takeOverPair(t)
			editMeta(t, p.env, p.a, func(m *store.Meta) { m.Container = &store.ContainerMeta{} }) // it was one
			if c.before != nil {
				c.before(t, p)
			}
			p.reload(t)
			mode := c.mode
			if mode == 0 {
				mode = 0o755
			}
			giveBack := rootsFolder(t, asRoot, p.a, "app/var", mode)
			var tree map[string]string
			asked := 0
			p.st.SetReclaimer(func(string, string) bool {
				asked++
				giveBack()
				if c.during != nil {
					c.during(t, p)
				}
				tree = treeOf(t, p.a)
				return true
			})
			w := p.takeOver(t, withToken("sbp_owner"), map[string]any{"make_public": c.known})
			if wantStatus(t, "take over", w, c.code); asked != 1 {
				t.Fatalf("the reclaimer was asked %d times: %s", asked, w.Body)
			}
			if !strings.Contains(w.Body.String(), c.text) || strings.Contains(w.Body.String(), takenOver) {
				t.Errorf("the answer is %s, want %q in it", w.Body, c.text)
			}
			now, err := p.st.ByViewID(p.a.ViewID)
			if err != nil {
				t.Fatal(err)
			}
			if noStaging(t, p); c.code != 200 {
				wantTree(t, "the site", treeOf(t, now), tree)
				if now.Meta.Test.Outcome == "b" || now.Meta.Test.Ending != "" {
					t.Errorf("the test is %+v", now.Meta.Test)
				}
				return
			}
			if got := treeOf(t, now); !maps.Equal(uploaded(got), uploaded(treeOf(t, p.b))) {
				t.Errorf("the site has %v", got)
			}
			var got abAnswer
			if decodeInto(t, w, &got); hasCode(got.Warnings, "password") != c.said || got.Test.Outcome != "b" {
				t.Errorf("the answer is %s", w.Body)
			}
		})
	}
}

// A restore stops the project before it replaces the files. Whoever starts it
// again while the reclaimer works gets it on the files that are there, and no
// other files under it.
func TestARestoreLeavesAProjectAloneThatWasStarted(t *testing.T) {
	asRoot := fsxtest.AsUser(t)
	for name, started := range map[string]bool{"nobody starts it": false, "somebody starts it": true} {
		for _, ran := range []bool{true, false} {
			t.Run(name+map[bool]string{true: "", false: ", and it did not run before"}[ran], func(t *testing.T) {
				rt := &fakeRuntime{}
				withContainers(t, rt)
				b := newBackupEnv(t)
				editMeta(t, b.env, b.site, func(m *store.Meta) {
					m.Mode, m.OwnerAccountID, m.Container = store.ModeContainer, "acct-1", &store.ContainerMeta{Enabled: ran, RestartSeq: 4}
				})
				writeSnapshotOf(t, b.dir, "nightly-app", tOld.Add(3*time.Hour), b.site.ViewID, snapMeta("container", "acct-1"), []snapFile{
					{path: store.ComposeFile, body: "services: {}", mtime: tOld}, {path: "data/app.db", body: "rows", mtime: tOld},
				})
				b.agent.IndexNow(context.Background())
				giveBack := rootsFolder(t, asRoot, b.site, "app/var", 0o755)
				asked := 0
				b.st.SetReclaimer(func(string, string) bool {
					asked++
					giveBack()
					if started {
						if w := b.call(t, "POST", "/api/sites/"+b.editID+"/containers/start", b.pw, nil); w.Code != 202 {
							t.Errorf("start: %d %s", w.Code, w.Body)
						}
					}
					return true
				})
				w := b.restore(t, "nightly-app")
				if asked != 1 {
					t.Fatalf("the reclaimer was asked %d times: %s", asked, w.Body)
				}
				site := b.siteOf(t, b.site.ViewID)
				_, old := os.Stat(filepath.Join(site.ContentDir(), "index.html"))
				_, restored := os.Stat(filepath.Join(site.ContentDir(), "data", "app.db"))
				if !started {
					if w.Code != 200 || old == nil || restored != nil || site.Meta.Container.Enabled != ran {
						t.Errorf("restore: %d %s, old %v, restored %v, %+v", w.Code, w.Body, old, restored, site.Meta.Container)
					}
					return
				}
				var got struct{ Error string }
				json.Unmarshal(w.Body.Bytes(), &got)
				if w.Code != 409 || got.Error != "The project was started while the restore was getting ready, so nothing was restored." {
					t.Errorf("restore: %d %s", w.Code, w.Body)
				}
				if old != nil || restored == nil || !site.Meta.Container.Enabled {
					t.Errorf("old %v, restored %v, %+v", old, restored, site.Meta.Container)
				}
			})
		}
	}
}
