package httpapi

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/internal/store"
)

// nested is a path of n folders.
func nested(n int) string { return strings.TrimSuffix(strings.Repeat("d/", n), "/") }

// Every request that puts something into a site takes it in the deepest
// folder a site can have, and refuses it one deeper with the limit's own text.
func TestFoldersEndAtTheSameDepthOnEveryRequest(t *testing.T) {
	var e *env // each request's own
	// Each puts something into the folder dir, or makes it.
	type request func(t *testing.T, site *store.Site, base, pw, dir string) *httptest.ResponseRecorder
	mkdir := func(t *testing.T, site *store.Site, dir string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(site.ContentDir(), filepath.FromSlash(dir)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	dav := func(method, from, to string, header ...string) request {
		return func(t *testing.T, site *store.Site, base, pw, dir string) *httptest.ResponseRecorder {
			t.Helper()
			mkdir(t, site, strings.TrimSuffix(dir, "/d/d/d"))
			if method == "MOVE" && to == "/f" {
				mkdir(t, site, dir) // a MOVE makes no folders
			}
			at, body := dir+to, "x"
			if method == "LOCK" {
				body = davLockInfo
			}
			req := httptest.NewRequest(method, base+at, strings.NewReader(body))
			if from != "" {
				req = httptest.NewRequest(method, base+from, nil)
				req.Header.Set("Destination", base+strings.TrimSuffix(dir, to))
				if to == "/f" {
					req.Header.Set("Destination", base+at)
				}
			}
			for i := 0; i+1 < len(header); i += 2 {
				req.Header.Set(header[i], header[i+1])
			}
			req.SetBasicAuth("sitebin", pw)
			return e.public(t, req)
		}
	}
	post := func(query string, zipped bool) request {
		return func(t *testing.T, site *store.Site, base, pw, dir string) *httptest.ResponseRecorder {
			t.Helper()
			files, inZip := map[string]string{dir + "/f": "x"}, map[string]string(nil)
			if zipped {
				files, inZip = nil, files
			}
			body, ct := filesBody(t, nil, files, inZip)
			req := authed(httptest.NewRequest("POST", "/api/sites/"+strings.Split(base, "/")[2]+"/files?"+query, body), pw)
			req.Header.Set("Content-Type", ct)
			return e.public(t, req)
		}
	}
	for name, send := range map[string]request{
		"MKCOL": func(t *testing.T, site *store.Site, base, pw, dir string) *httptest.ResponseRecorder {
			mkdir(t, site, strings.TrimSuffix(dir, "/d"))
			return davReq(t, e, "MKCOL", base+dir, pw, nil)
		},
		"PUT":              dav("PUT", "", "/f"),
		"LOCK":             dav("LOCK", "", "/f"),
		"MOVE of a file":   dav("MOVE", "tree/d/d/f", "/f"),
		"COPY of a file":   dav("COPY", "tree/d/d/f", "/f"),
		"MOVE of a folder": dav("MOVE", "tree", "/d/d"), // counted with the two folders in it
		"COPY of a folder": dav("COPY", "tree", "/d/d"),
		"upload":           post("", false),
		"ZIP":              post("", true),
		"atomic":           post("atomic=true", false),
		"atomic ZIP":       post("atomic=true", true),
		"replace":          post("replace=true", false),
		"replace ZIP":      post("replace=true", true),
	} {
		t.Run(name, func(t *testing.T) {
			e = newEnv(t, nil)
			for _, c := range []struct {
				depth int
				ok    bool
			}{{store.MaxFolderDepth, true}, {store.MaxFolderDepth + 1, false}} {
				r := e.createSite(t, map[string]string{"webdav": "true"}, map[string]string{"tree/d/d/f": "x"})
				site, err := e.st.ByViewID(r.ID)
				if err != nil {
					t.Fatal(err)
				}
				w := send(t, site, "/dav/"+editIDFrom(t, r.EditURL)+"/", r.EditPassword, nested(c.depth))
				if c.ok && w.Code >= 300 || !c.ok && (w.Code != 400 || errorText(t, w) != store.ErrTooDeep.Error()) {
					t.Errorf("%d folders deep = %d %s", c.depth, w.Code, w.Body)
				}
				made := nested(c.depth) + "/f"
				if name == "MKCOL" {
					made = nested(c.depth)
				}
				_, err = os.Stat(filepath.Join(site.ContentDir(), filepath.FromSlash(made)))
				if (err == nil) != c.ok {
					t.Errorf("%d folders deep: it is there: %v", c.depth, err == nil)
				}
				if b, err := os.ReadFile(filepath.Join(site.ContentDir(), "tree", "d", "d", "f")); !c.ok && string(b) != "x" {
					t.Errorf("the refused request changed the site: %v", err)
				}
			}
		})
	}
}

// A refused MOVE or COPY leaves what is at its destination: nothing is
// removed for it first.
func TestARefusedMoveRemovesNothing(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"webdav": "true"}, map[string]string{"index.html": "x"})
	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	base := "/dav/" + editIDFrom(t, c.EditURL) + "/"
	deep := "a/" + nested(10)
	for _, p := range []string{deep + "/keep.txt", "b/" + nested(store.MaxFolderDepth-5) + "/f"} {
		if err := e.st.SaveFile(site, p, strings.NewReader("mine")); err != nil {
			t.Fatal(err)
		}
	}
	for _, method := range []string{"MOVE", "COPY"} {
		req := httptest.NewRequest(method, base+"b", nil)
		req.Header.Set("Destination", base+deep)
		req.Header.Set("Overwrite", "T")
		req.SetBasicAuth("sitebin", c.EditPassword)
		if w := e.public(t, req); w.Code != 400 || errorText(t, w) != store.ErrTooDeep.Error() {
			t.Errorf("%s = %d %s", method, w.Code, w.Body)
		}
		if b, err := os.ReadFile(filepath.Join(site.ContentDir(), filepath.FromSlash(deep), "keep.txt")); string(b) != "mine" {
			t.Errorf("%s removed what was there: %v", method, err)
		}
	}
	// The folder alone fits.
	req := httptest.NewRequest("COPY", base+"b", nil)
	req.Header.Set("Destination", base+"a/c")
	req.Header.Set("Depth", "0")
	req.SetBasicAuth("sitebin", c.EditPassword)
	if w := e.public(t, req); w.Code != 201 {
		t.Errorf("COPY of the folder alone = %d %s", w.Code, w.Body)
	}
}

// The same over MCP, for both ways to write and for a new site.
func TestFoldersEndAtTheSameDepthOverMCP(t *testing.T) {
	e := writeOnlyEnv(t)
	cs := mcpClient(t, e, bearerHeader("jwt-rw"))
	for name, call := range map[string]func(file map[string]any) (string, map[string]any){
		"write_files": func(file map[string]any) (string, map[string]any) {
			return "write_files", map[string]any{"files": []any{file}}
		},
		"write_files, replace": func(file map[string]any) (string, map[string]any) {
			return "write_files", map[string]any{"files": []any{file}, "replace": true}
		},
		"create_site": func(file map[string]any) (string, map[string]any) {
			return "create_site", map[string]any{"files": []any{file}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			for _, depth := range []int{store.MaxFolderDepth, store.MaxFolderDepth + 1} {
				tool, args := call(map[string]any{"path": nested(depth) + "/f.txt", "text": "x"})
				if tool != "create_site" {
					args["edit_id"] = e.ownedSite(t, "acct-1", map[string]string{"index.html": "x"}).EditID
				}
				res := mcpCall(t, cs, tool, args)
				if ok := depth == store.MaxFolderDepth; res.IsError == ok || !ok && mcpText(res) != store.ErrTooDeep.Error() {
					t.Errorf("%d folders deep: error=%v %.300s", depth, res.IsError, mcpText(res))
				}
			}
		})
	}
}

// And for an earlier version that is restored: it comes back whole or the
// site stays as it is.
func TestFoldersEndAtTheSameDepthInARestore(t *testing.T) {
	for id, c := range map[string]struct {
		mode string
		file snapFile
		ok   bool
	}{
		"nightly-a": {store.ModeWebserver, snapFile{path: nested(store.MaxFolderDepth) + "/f", body: "x", mtime: tOld}, true},
		"nightly-b": {store.ModeWebserver, snapFile{path: nested(store.MaxFolderDepth+1) + "/f", body: "x", mtime: tOld}, false},
		// a container site gets its folders and links back too
		"nightly-c": {store.ModeContainer, snapFile{path: nested(store.MaxFolderDepth), dir: true, mtime: tOld}, true},
		"nightly-d": {store.ModeContainer, snapFile{path: nested(store.MaxFolderDepth + 1), dir: true, mtime: tOld}, false},
		"nightly-e": {store.ModeContainer, snapFile{path: nested(store.MaxFolderDepth+1) + "/l", link: "d", mtime: tOld}, false},
	} {
		t.Run(id, func(t *testing.T) {
			b := newBackupEnv(t)
			if err := b.st.Update(b.site, func(m *store.Meta) error { m.Mode = c.mode; return nil }); err != nil {
				t.Fatal(err)
			}
			if err := b.st.SaveFile(b.site, "index.html", strings.NewReader("mine")); err != nil {
				t.Fatal(err)
			}
			writeSnapshot(t, b.dir, id, tOld, b.site.ViewID, c.mode, []snapFile{c.file, {path: "index.html", body: "old " + id, mtime: tOld}})
			b.agent.IndexNow(t.Context())
			w := b.restore(t, id)
			if c.ok && w.Code != 200 || !c.ok && (w.Code != 400 || errorText(t, w) != store.ErrTooDeep.Error()) {
				t.Errorf("restore = %d %s", w.Code, w.Body)
			}
			want := "old " + id
			if !c.ok {
				want = "mine"
			}
			if got, err := os.ReadFile(filepath.Join(b.site.ContentDir(), "index.html")); string(got) != want {
				t.Errorf("index.html is %q, %v; want %q", got, err, want)
			}
		})
	}
}
