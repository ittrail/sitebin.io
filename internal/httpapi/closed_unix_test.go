//go:build unix

package httpapi

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/internal/provenance"
	"github.com/ittrail/sitebin.io/internal/store"
)

// A folder an app closed is no dead end: whatever fails because of it says
// what to do, the listing marks it, and it can be deleted like a file.
func TestAClosedFolderCanBeDeleted(t *testing.T) {
	e := newEnv(t, nil)
	site, edit, pw, dir := closedSite(t, e, 0)
	for what, w := range map[string]*httptest.ResponseRecorder{
		"an upload":        e.upload(t, edit, pw, "", map[string]string{"new.txt": "x"}),
		"an atomic upload": e.upload(t, edit, pw, "?atomic=true", map[string]string{"new.txt": "x"}),
		"opening it":       e.call(t, "GET", "/api/sites/"+edit+"/dir?path=app/cache", pw, nil),
		"a download":       e.call(t, "GET", "/api/sites/"+edit+"/download", pw, nil),
		"a file in it":     e.call(t, "DELETE", "/api/sites/"+edit+"/files/app/cache/f.txt", pw, nil),
	} {
		if b := w.Body.String(); w.Code != 403 || !strings.Contains(b, "cannot be read: app/cache. ") || !strings.Contains(b, "Delete it in the file list, or replace all files.") {
			t.Errorf("%s = %d %s, want a 403 that names the folder and the way out", what, w.Code, b)
		}
	}
	w := e.call(t, "GET", "/api/sites/"+edit+"/dir?path=app", pw, nil)
	var d struct {
		Entries []struct {
			Name        string
			Dir, Closed bool
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &d); err != nil || len(d.Entries) != 2 || !d.Entries[0].Dir || !d.Entries[0].Closed || d.Entries[1].Closed {
		t.Errorf("listed %d %s, want cache marked closed", w.Code, w.Body)
	}

	del := "/api/sites/" + edit + "/files/app/cache"
	// The guards of every delete.
	if w := e.call(t, "DELETE", del, "wrong", nil); w.Code != 401 {
		t.Errorf("with a wrong password: %d %s", w.Code, w.Body)
	}
	if _, err := e.st.SetLock(site, &store.SiteLock{Reason: "evidence"}); err != nil {
		t.Fatal(err)
	}
	if w := e.call(t, "DELETE", del, pw, nil); w.Code != 403 || !strings.Contains(w.Body.String(), "locked") {
		t.Errorf("on a locked site: %d %s", w.Code, w.Body)
	}
	if fi, err := os.Lstat(dir); err != nil || fi.Mode().Perm() != 0 {
		t.Fatalf("a refused delete left %v, %v", fi, err)
	}
	if _, err := e.st.SetLock(site, nil); err != nil {
		t.Fatal(err)
	}

	if w := e.call(t, "DELETE", del, pw, nil); w.Code != 200 {
		t.Fatalf("delete = %d %s", w.Code, w.Body)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Errorf("the folder is still there: %v", err)
	}
	if got := lastEntry(t, e.trail(t, site.ViewID)); got.Action != provenance.ActionDeleteFile || got.Detail != "app/cache" {
		t.Errorf("recorded %+v", got)
	}
	if w := e.upload(t, edit, pw, "", map[string]string{"new.txt": "x"}); w.Code != 200 {
		t.Errorf("an upload afterwards = %d %s", w.Code, w.Body)
	}
	// A folder that can be opened goes file by file.
	if w := e.call(t, "DELETE", "/api/sites/"+edit+"/files/app", pw, nil); w.Code != 400 {
		t.Errorf("delete of an open folder = %d %s", w.Code, w.Body)
	}
}

// A folder nested too deep has no Delete button, so nobody is sent to one.
func TestAFolderNestedTooDeepNamesTheWaysThatWork(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	unreadable["too deep"](t, site, "app")
	edit, pw := editIDFrom(t, c.EditURL), c.EditPassword
	w := e.upload(t, edit, pw, "", map[string]string{"new.txt": "x"})
	if b := w.Body.String(); w.Code != 403 || !strings.Contains(b, "cannot be read: app/d/") || !strings.Contains(b, "Replace all files") || strings.Contains(b, "file list") {
		t.Errorf("an upload = %d %s", w.Code, b)
	}
	if w := e.call(t, "GET", "/api/sites/"+edit+"/dir", pw, nil); w.Code != 200 || strings.Contains(w.Body.String(), "closed") {
		t.Errorf("listed %d %s, want no folder marked", w.Code, w.Body)
	}
	if w := e.call(t, "DELETE", "/api/sites/"+edit+"/files/app", pw, nil); w.Code != 400 {
		t.Errorf("a delete = %d %s", w.Code, w.Body)
	}
	if w := e.upload(t, edit, pw, "?replace=true", map[string]string{"new.txt": "x"}); w.Code != 200 {
		t.Errorf("a replacement = %d %s", w.Code, w.Body)
	}
}

// Without the read permission a connection, and an upload token it opened
// (over WebDAV), can delete a closed folder it knows, and is told no name of
// one.
func TestWriteOnlyConnectionDeletesAClosedFolder(t *testing.T) {
	type answer struct {
		ok   bool
		text string
	}
	for bearerName, named := range map[string]bool{"jwt-wo": false, "jwt-rw": true} {
		for _, over := range []string{"mcp", "token"} {
			t.Run(bearerName+" "+over, func(t *testing.T) {
				e := writeOnlyEnv(t)
				site, _ := canarySite(t, e)
				unreadable["closed"](t, site, "canary-shut")
				tok := uploadTokenThrough(t, e, bearerName, site.EditID)
				cs := mcpClient(t, e, bearerHeader(bearerName))
				del := func(path string) answer {
					if over == "mcp" {
						res := mcpCall(t, cs, "delete_file", map[string]any{"edit_id": site.EditID, "path": path})
						return answer{!res.IsError, wholeAnswer(t, res)}
					}
					w := e.public(t, bearer(httptest.NewRequest("DELETE", "/dav/"+site.EditID+"/"+path, nil), tok))
					return answer{w.Code == 204, w.Body.String()}
				}
				a := del("canary-shut/f")
				if a.ok || !named && strings.Contains(a.text, "canary-shut") {
					t.Errorf("a file in it: %+v", a)
				}
				if over == "mcp" && (strings.Contains(a.text, "canary-shut") != named || !strings.Contains(a.text, msgFolderUnreadable)) {
					t.Errorf("a file in it: %+v", a)
				}
				if a = del("canary-shut"); !a.ok || !named && strings.Contains(strings.ReplaceAll(a.text, "canary-shut", ""), canary) {
					t.Errorf("the folder: %+v", a)
				}
				if _, err := os.Lstat(filepath.Join(site.ContentDir(), "canary-shut")); !os.IsNotExist(err) {
					t.Errorf("the folder is still there: %v", err)
				}
			})
		}
	}
}

// An agent is told the same, in its own words, and can do it.
func TestMCPDeletesAClosedFolder(t *testing.T) {
	e := newEnv(t, nil)
	_, edit, pw, dir := closedSite(t, e, 0)
	cs := mcpClient(t, e, nil)
	args := func(k string, v any) map[string]any {
		return map[string]any{"edit_id": edit, "edit_password": pw, k: v}
	}
	res := mcpCall(t, cs, "write_files", args("files", []any{map[string]any{"path": "a.txt", "text": "a"}}))
	if s := mcpText(res); !res.IsError || !strings.Contains(s, "app/cache") || !strings.Contains(s, "delete_file") {
		t.Errorf("write_files: %s; want the folder and the tool that deletes it", s)
	}
	if res := mcpCall(t, cs, "delete_file", args("path", "app/cache")); res.IsError {
		t.Fatalf("delete_file: %s", mcpText(res))
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Errorf("the folder is still there: %v", err)
	}
	if res := mcpCall(t, cs, "write_files", args("files", []any{map[string]any{"path": "a.txt", "text": "a"}})); res.IsError {
		t.Errorf("write_files afterwards: %s", mcpText(res))
	}
}

// The same of a test's other site: nothing of a folder nobody may read is
// taken over, and the answer sends its owner to no Delete button.
func TestATakeOverOfAClosedContentFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission bits do not bind root")
	}
	p, _ := takeOverPair(t)
	before := treeOf(t, p.a)
	if err := os.Chmod(p.b.FilesDir(), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(p.b.FilesDir(), 0o755) })
	if b, why := p.api.testInEffect(p.a); b != nil || why == "" {
		t.Error("the test goes on")
	}
	w := p.takeOver(t, withToken("sbp_owner"), nil)
	wantStatus(t, "take over", w, 409)
	if got := errorOf(t, w); !strings.Contains(got, "On the other site this folder cannot be read: /. ") || !strings.Contains(got, "the site's own folder") ||
		strings.Contains(got, "Delete it") || !strings.Contains(got, saysUnchanged) {
		t.Errorf("the answer is %s", got)
	}
	wantTree(t, "the site", treeOf(t, p.a), before)
}

// The site's own content folder is no folder to delete or to replace. An
// answer that comes to grief on it says whose it is and what becomes of it.
func TestAClosedContentFolderIsNotTheOwnersToDelete(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission bits do not bind root")
	}
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	edit, pw := editIDFrom(t, c.EditURL), c.EditPassword
	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(site.FilesDir(), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(site.FilesDir(), 0o755) })
	for what, w := range map[string]*httptest.ResponseRecorder{
		"an upload":        e.upload(t, edit, pw, "", map[string]string{"new.txt": "x"}),
		"an atomic upload": e.upload(t, edit, pw, "?atomic=true", map[string]string{"new.txt": "x"}),
		"a replace":        e.upload(t, edit, pw, "?replace=true", map[string]string{"new.txt": "x"}),
		"opening it":       e.call(t, "GET", "/api/sites/"+edit+"/dir?path=", pw, nil),
		"a download":       e.call(t, "GET", "/api/sites/"+edit+"/download", pw, nil),
		"a delete":         e.call(t, "DELETE", "/api/sites/"+edit+"/files/index.html", pw, nil),
	} {
		if b := w.Body.String(); w.Code != 403 || !strings.Contains(b, "cannot be read: /. ") || !strings.Contains(b, "the site's own folder") || strings.Contains(b, "Delete it") {
			t.Errorf("%s = %d %s", what, w.Code, b)
		}
	}
	if w := e.call(t, "DELETE", "/api/sites/"+edit, pw, nil); w.Code != 200 {
		t.Errorf("deleting the site = %d %s", w.Code, w.Body)
	}
	if _, err := os.Lstat(site.Dir()); !os.IsNotExist(err) {
		t.Errorf("the site's folder is still there: %v", err)
	}
}
