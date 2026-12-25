package httpapi

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/storetest"
)

// other is the type a site of this one is switched to.
var other = map[string]string{store.ModeViewer: store.ModeWebserver, store.ModeWebserver: store.ModeViewer}

// A switch of a site's type that fails changes nothing: its files are where
// they were, and so are listed, counted and served as before.
func TestAModeSwitchThatFailsChangesNothing(t *testing.T) {
	for from, to := range other {
		t.Run(from+" to "+to, func(t *testing.T) {
			e := newEnv(t, nil)
			c := e.createSite(t, map[string]string{"mode": from, "webdav": "true"}, map[string]string{"index.html": "mine", "d/a.txt": "aaa"})
			edit := editIDFrom(t, c.EditURL)
			site, err := e.st.ByEditID(edit)
			if err != nil {
				t.Fatal(err)
			}
			// meta.json cannot be written: a folder where its temp file goes.
			broken := filepath.Join(site.Dir(), "meta.json.tmp")
			if err := os.Mkdir(broken, 0o755); err != nil {
				t.Fatal(err)
			}
			before := dataTree(t, e)
			if w := putSettings(t, e, edit, c.EditPassword, `{"mode":"`+to+`","name":"new"}`); w.Code != 500 {
				t.Fatalf("the switch: %d %s", w.Code, w.Body)
			}
			if diff := storetest.Diff(before, dataTree(t, e)); len(diff) != 0 {
				t.Errorf("it changed:\n%s", strings.Join(diff, "\n"))
			}
			if got := filesOf(t, e, site); got != "d/a.txt:3 index.html:4" {
				t.Errorf("the site holds %q", got)
			}
			if err := os.Remove(broken); err != nil {
				t.Fatal(err)
			}
			if w := putSettings(t, e, edit, c.EditPassword, `{"mode":"`+to+`"}`); w.Code != 200 {
				t.Fatalf("the next try: %d %s", w.Code, w.Body)
			}
			if site, _ = e.st.ByEditID(edit); site.Meta.Mode != to || filesOf(t, e, site) != "d/a.txt:3 index.html:4" {
				t.Errorf("a %s, it holds %q", site.Meta.Mode, filesOf(t, e, site))
			}
		})
	}
}

// dataTree is everything below the data folder. When a page was written says
// nothing: the File viewer's own is written anew whenever the files change.
func dataTree(t *testing.T, e *env) storetest.Snapshot {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(e.st.Root(), "tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	tree := storetest.Take(t, e.st.Root(), storetest.Options{})
	for p, n := range tree {
		if strings.HasSuffix(p, "index.html") {
			n.Mtime = 0
			tree[p] = n
		}
	}
	return tree
}

// Where Sitebin ended during a switch, the next start puts the files where the
// saved type says, before anybody writes to the site. No other site is touched.
func TestTheNextStartFinishesAModeSwitch(t *testing.T) {
	for from, to := range other {
		t.Run(from+" to "+to, func(t *testing.T) {
			e := newEnv(t, nil)
			own, err := e.st.ByEditID(editIDFrom(t, e.createSite(t, nil, map[string]string{"index.html": "x"}).EditURL))
			if err != nil {
				t.Fatal(err)
			}
			// A folder of that name that no switch made: a container's, say.
			if err := os.Mkdir(filepath.Join(own.ContentDir(), "_raw"), 0o755); err != nil {
				t.Fatal(err)
			}
			c := e.createSite(t, map[string]string{"mode": from, "webdav": "true"}, map[string]string{"index.html": "mine", "d/a.txt": "aaa"})
			edit := editIDFrom(t, c.EditURL)
			site, err := e.st.ByEditID(edit)
			if err != nil {
				t.Fatal(err)
			}
			before := dataTree(t, e)
			ended := make(chan struct{})
			go func() {
				defer close(ended)
				next := *site
				e.st.UpdateMoving(&next, func(m *store.Meta) error { m.Mode = to; return nil }, func(m store.Meta) error {
					next.Meta = m
					if _, err := e.api.layOut(&next); err != nil {
						t.Error(err)
					}
					runtime.Goexit() // before the settings are written
					return nil
				})
			}()
			<-ended
			if diff := storetest.Diff(before, dataTree(t, e)); len(diff) == 0 {
				t.Fatal("nothing had moved")
			}
			e.api.FinishModeSwitches()
			if diff := storetest.Diff(before, dataTree(t, e)); len(diff) != 0 {
				t.Errorf("after the next start:\n%s", strings.Join(diff, "\n"))
			}
			if w := davReq(t, e, "PUT", "/dav/"+edit+"/index.html", c.EditPassword, strings.NewReader("newer")); w.Code != 201 {
				t.Fatalf("PUT: %d %s", w.Code, w.Body)
			}
			if err := e.api.syncViewerLayout(site); err != nil {
				t.Fatal(err)
			}
			if b, _ := os.ReadFile(filepath.Join(site.ContentDir(), "index.html")); string(b) != "newer" {
				t.Errorf("the upload after it reads %q", b)
			}
		})
	}
}
