package httpapi

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/fsx/fsxtest"
	"github.com/ittrail/sitebin.io/internal/store"
)

// Every way to delete a site says when some of it stays, and what is in the
// way, and works again once nothing is.
func TestADeleteThatLeavesSomethingSaysSo(t *testing.T) {
	asRoot := fsxtest.AsUser(t)
	const want = "This site was deleted; not everything could be removed yet: app/var. Sitebin tries again by itself."
	for name, del := range map[string]func(t *testing.T, e *env, id, edit, pw string) (done bool, said string){
		"REST": func(t *testing.T, e *env, _, edit, pw string) (bool, string) {
			w := e.call(t, "DELETE", "/api/sites/"+edit, pw, nil)
			if w.Code != 200 && w.Code != 409 {
				t.Errorf("DELETE = %d", w.Code)
			}
			return w.Code == 200, w.Body.String()
		},
		"the owner's dashboard": func(t *testing.T, e *env, id, _, _ string) (bool, string) {
			err := e.own(t).DeleteSiteIfOwner(id, "acct-1")
			if err != nil && !errors.Is(err, ext.ErrSiteRemains) {
				t.Errorf("DeleteSiteIfOwner = %v", err)
			}
			return err == nil, errText(err)
		},
		"the register": func(t *testing.T, e *env, id, _, _ string) (bool, string) {
			err := e.api.SiteService().ForceDelete(id)
			if err != nil && !errors.Is(err, ext.ErrSiteRemains) {
				t.Errorf("ForceDelete = %v", err)
			}
			return err == nil, errText(err)
		},
	} {
		t.Run(name, func(t *testing.T) {
			ext.Register(&fakeProvider{enabled: true, owner: "acct-1"})
			defer ext.Reset()
			e := newEnv(t, nil)
			c := e.createSite(t, nil, map[string]string{"index.html": "x", "app/index.js": "x"})
			site := e.siteOf(t, c.ID)
			if err := e.st.Update(site, func(m *store.Meta) error { m.OwnerAccountID = "acct-1"; return nil }); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(site.ContentDir(), "app", "var")
			t.Cleanup(func() { asRoot(func() { os.RemoveAll(dir) }) })
			asRoot(func() {
				if err := errors.Join(os.Mkdir(dir, 0o755), os.WriteFile(filepath.Join(dir, "f"), nil, 0o644)); err != nil {
					t.Error(err)
				}
			})
			edit := editIDFrom(t, c.EditURL)
			for range 2 {
				if done, said := del(t, e, c.ID, edit, c.EditPassword); done || !strings.Contains(said, want) {
					t.Fatalf("delete with something in the way: done %v, %s", done, said)
				}
			}
			asRoot(func() { os.RemoveAll(dir) })
			if done, said := del(t, e, c.ID, edit, c.EditPassword); !done {
				t.Fatalf("delete with nothing in the way: %s", said)
			}
			if _, err := e.st.ByViewID(c.ID); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("the site is still known: %v", err)
			}
		})
	}
}

// With the container runtime's help a container site goes in one step, and its
// project is stopped before.
func TestDeleteTakesBackWhatTheEngineMade(t *testing.T) {
	asRoot := fsxtest.AsUser(t)
	rt := &fakeRuntime{}
	withContainers(t, rt)
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"app/index.js": "x"})
	site := e.siteOf(t, c.ID)
	if err := e.st.Update(site, func(m *store.Meta) error {
		m.Mode, m.Container = store.ModeContainer, &store.ContainerMeta{}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(site.ContentDir(), "app", "var")
	uid := os.Geteuid()
	t.Cleanup(func() { asRoot(func() { os.RemoveAll(dir) }) })
	asRoot(func() {
		if err := errors.Join(os.Mkdir(dir, 0o755), os.Mkdir(filepath.Join(dir, "data"), 0o755)); err != nil {
			t.Error(err)
		}
	})
	rt.onReclaim = func() {
		if len(rt.stopped) != 1 {
			t.Errorf("stopped %v before the folders were asked for", rt.stopped)
		}
		asRoot(func() {
			if err := errors.Join(os.Chown(dir, uid, uid), os.Chown(filepath.Join(dir, "data"), uid, uid)); err != nil {
				t.Error(err)
			}
		})
	}
	if w := e.call(t, "DELETE", "/api/sites/"+editIDFrom(t, c.EditURL), c.EditPassword, nil); w.Code != 200 {
		t.Fatalf("DELETE = %d %s", w.Code, w.Body)
	}
	if want := c.ID + " sites/" + c.ID + "/files"; len(rt.reclaimed) != 1 || rt.reclaimed[0] != want {
		t.Errorf("asked for %q, want %q", rt.reclaimed, want)
	}
	if e.st.HasFolder(c.ID) {
		t.Error("the folder is still there")
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
