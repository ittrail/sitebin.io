package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

// unfinished puts the site into the state a delete leaves when something of
// it could not be removed.
func unfinished(t *testing.T, e *env, viewID string) {
	t.Helper()
	if err := e.st.Update(e.siteOf(t, viewID), func(m *store.Meta) error {
		m.Locked = &store.SiteLock{At: m.CreatedAt, By: store.LockByDelete, Reason: "not everything could be removed yet: app/var"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// To visitors a site whose delete is not finished is deleted, not suspended.
// Its owner reads what is left, can change nothing, and can delete it again.
func TestAnUnfinishedDelete(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	edit := editIDFrom(t, c.EditURL)
	unfinished(t, e, c.ID)

	w := e.internal(t, authzReq(c.ID+".sitebin.example", "/", ""))
	if b := w.Body.String(); w.Code != 404 || !strings.Contains(b, "Site not found") || strings.Contains(b, "app/var") {
		t.Errorf("a visitor gets %d %s", w.Code, b)
	}
	if w := e.upload(t, edit, c.EditPassword, "", map[string]string{"index.html": "y"}); w.Code != 403 || !strings.Contains(w.Body.String(), "This site was deleted") {
		t.Errorf("an upload = %d %s", w.Code, w.Body)
	}
	req := httptest.NewRequest("GET", "/api/sites/"+edit, nil)
	if w := e.public(t, authed(req, c.EditPassword)); w.Code != 200 || !strings.Contains(w.Body.String(), `"deleted":true`) || !strings.Contains(w.Body.String(), "app/var") {
		t.Errorf("the edit page's data = %d %s", w.Code, w.Body)
	}
	if w := e.call(t, "DELETE", "/api/sites/"+edit, c.EditPassword, nil); w.Code != 200 {
		t.Errorf("a second delete = %d %s", w.Code, w.Body)
	}
	if _, err := e.st.ByViewID(c.ID); err == nil {
		t.Error("the site is still there")
	}
}

// A lock somebody placed still refuses the owner's delete.
func TestALockedSiteIsNotDeletedByItsOwner(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	lockSite(t, e, c.ID, "case")
	if w := e.call(t, "DELETE", "/api/sites/"+editIDFrom(t, c.EditURL), c.EditPassword, nil); w.Code != 403 || !strings.Contains(w.Body.String(), "locked by the operator") {
		t.Errorf("DELETE = %d %s", w.Code, w.Body)
	}
}

// Whatever deletes a container site stops its containers first: they would
// write on into a folder that is going away.
func TestMCPStopsTheContainersOfASiteItDeletes(t *testing.T) {
	rt := &fakeRuntime{}
	withContainers(t, rt)
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	cs, site := mcpClient(t, e, nil), e.siteOf(t, c.ID)
	if err := e.st.Update(site, func(m *store.Meta) error { m.Mode = store.ModeContainer; return nil }); err != nil {
		t.Fatal(err)
	}
	rt.onStop = func(string) {
		if _, err := e.st.ByViewID(site.ViewID); err != nil {
			t.Errorf("the site was gone when its containers were stopped: %v", err)
		}
	}
	if res := mcpCall(t, cs, "delete_site", map[string]any{"edit_id": site.EditID, "edit_password": c.EditPassword}); res.IsError {
		t.Fatalf("delete_site: %s", mcpText(res))
	}
	if !slices.Contains(rt.stopped, site.ViewID) {
		t.Error("the containers were not stopped")
	}
}

// To whoever erases an account a site is gone only when none of its files is
// on the disk, also when the store no longer knows the site.
func TestASiteIsNotGoneWhileItsFolderIsThere(t *testing.T) {
	ext.Register(&fakeProvider{enabled: true, owner: "acct-1"})
	defer ext.Reset()
	e := newEnv(t, nil)
	e.createSite(t, nil, map[string]string{"index.html": "stays"}) // with no site left, all of them would pass for missing
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	site := e.siteOf(t, c.ID)
	if err := os.Remove(filepath.Join(site.Dir(), "meta.json")); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		// Whoever restamps the account's sites keeps the marker that says
		// whose it was.
		if err := e.api.SiteService().ApplyQuota(c.ID, ext.CreateGrant{}); err != nil {
			t.Errorf("ApplyQuota = %v", err)
		}
		if err := e.own(t).DeleteSiteIfOwner(c.ID, "acct-1"); !errors.Is(err, ext.ErrSiteRemains) {
			t.Errorf("DeleteSiteIfOwner = %v, want ErrSiteRemains", err)
		}
		if err := e.api.SiteService().ForceDelete(c.ID); !errors.Is(err, ext.ErrSiteRemains) {
			t.Errorf("ForceDelete = %v, want ErrSiteRemains", err)
		}
	}
	if _, err := os.Lstat(filepath.Join(site.ContentDir(), "index.html")); err != nil {
		t.Errorf("its file is gone: %v", err)
	}
	if err := os.RemoveAll(site.Dir()); err != nil {
		t.Fatal(err)
	}
	if err := e.own(t).DeleteSiteIfOwner(c.ID, "acct-1"); !errors.Is(err, ext.ErrSiteGone) {
		t.Errorf("DeleteSiteIfOwner = %v, want ErrSiteGone", err)
	}
	if err := e.api.SiteService().ApplyQuota(c.ID, ext.CreateGrant{}); !errors.Is(err, ext.ErrSiteGone) {
		t.Errorf("ApplyQuota = %v, want ErrSiteGone", err)
	}
}

// The sweep asks for the same folders every few minutes, and the log says once
// what is in the way.
func TestWhatTheRuntimeSaysOfRootsFoldersIsLoggedOnce(t *testing.T) {
	rt := &fakeRuntime{reclaimErr: errors.New("the helper ended with 1")}
	withContainers(t, rt)
	e := newEnv(t, nil)
	logs := captureLog(e)
	for range 3 {
		for _, id := range []string{"siteone", "sitetwo"} {
			if e.api.reclaimFolders(id, "sites/"+id+"/files") {
				t.Error("done")
			}
		}
	}
	if said := logs.String(); strings.Count(said, "siteone") != 1 || strings.Count(said, "sitetwo") != 1 || !strings.Contains(said, "ended with 1") || len(rt.reclaimed) != 6 {
		t.Errorf("asked %d times, logged:\n%s", len(rt.reclaimed), said)
	}
}

// An Engine that does not answer costs one site its minute, not every site
// after it too.
func TestASilentEngineIsNotAskedForEverySite(t *testing.T) {
	rt := &fakeRuntime{reclaimErr: fmt.Errorf("create the helper: %w", context.DeadlineExceeded)}
	withContainers(t, rt)
	e := newEnv(t, nil)
	for _, id := range []string{"siteone", "sitetwo", "sitethree"} {
		if e.api.reclaimFolders(id, "sites/"+id+"/files") {
			t.Error("done")
		}
	}
	if len(rt.reclaimed) != 1 {
		t.Errorf("asked for %q, want the first alone", rt.reclaimed)
	}
	e.api.engineSilent.Store(time.Now().Add(-time.Second).UnixNano())
	rt.reclaimErr = nil
	if !e.api.reclaimFolders("siteone", "sites/siteone/files") {
		t.Error("not asked again once the pause is over")
	}
}

// A deleted site of which nobody knows any more whose it was can be finished
// by the account that names it; one that knows its owner only by that one.
func TestWhoFinishesADelete(t *testing.T) {
	ext.Register(&fakeProvider{enabled: true, owner: "acct-1"})
	defer ext.Reset()
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	unfinished(t, e, c.ID)
	if err := e.st.Update(e.siteOf(t, c.ID), func(m *store.Meta) error { m.OwnerAccountID = "acct-1"; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := e.own(t).DeleteSiteIfOwner(c.ID, "acct-2"); !errors.Is(err, ext.ErrNotOwner) {
		t.Errorf("another account = %v, want ErrNotOwner", err)
	}
	if err := e.st.Update(e.siteOf(t, c.ID), func(m *store.Meta) error { m.OwnerAccountID = ""; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := e.own(t).DeleteSiteIfOwner(c.ID, "acct-2"); err != nil {
		t.Errorf("a site without an owner = %v", err)
	}
}
