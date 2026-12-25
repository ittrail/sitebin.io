//go:build unix

package httpapi

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/fsx/fsxtest"
	"github.com/ittrail/sitebin.io/internal/store"
)

// davSite makes a site with WebDAV on, one file in app/, and answers it with
// its folder and its WebDAV address.
func davSite(t *testing.T, e *env) (site *store.Site, dir, base, pw string) {
	t.Helper()
	c := e.createSite(t, map[string]string{"webdav": "true"}, map[string]string{"app/index.js": "ok"})
	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	return site, site.ContentDir(), "/dav/" + editIDFrom(t, c.EditURL) + "/", c.EditPassword
}

// A pipe or a socket a container left in its folder is not there for WebDAV:
// no request waits for it, and none fails because of it.
func TestWebDAVPassesPipesBy(t *testing.T) {
	e := newEnv(t, nil)
	_, dir, base, pw := davSite(t, e)
	pipe := fsxtest.Pipe(t, filepath.Join(dir, "app", "pipe"))
	fsxtest.Socket(t, filepath.Join(dir, "app", "sock"))
	if err := os.Symlink("pipe", filepath.Join(dir, "app", "link")); err != nil {
		t.Fatal(err)
	}
	pipes := []string{pipe}
	send := func(method, p, body string, header ...string) (w *httptest.ResponseRecorder) {
		t.Helper()
		fsxtest.Within(t, method+" "+p, pipes, func() {
			req := httptest.NewRequest(method, base+p, strings.NewReader(body))
			req.SetBasicAuth("sitebin", pw)
			for i := 0; i+1 < len(header); i += 2 {
				req.Header.Set(header[i], header[i+1])
			}
			w = e.public(t, req)
		})
		return w
	}

	for _, p := range []string{"app/pipe", "app/sock", "app/link"} {
		for _, method := range []string{"GET", "HEAD", "PROPFIND"} {
			if w := send(method, p, ""); w.Code != 404 {
				t.Errorf("%s %s = %d, want 404", method, p, w.Code)
			}
		}
	}
	for _, depth := range []string{"1", "infinity"} {
		w := send("PROPFIND", "app/", "", "Depth", depth)
		body := w.Body.String()
		if w.Code != 207 || !strings.Contains(body, "index.js") || strings.Contains(body, "pipe") || strings.Contains(body, "sock") {
			t.Errorf("PROPFIND, depth %s = %d %s", depth, w.Code, body)
		}
	}
	os.Remove(filepath.Join(dir, "app", "link")) // a COPY has never got past a link that leads nowhere
	if w := send("COPY", "app", "", "Destination", base+"copy"); w.Code != 201 {
		t.Errorf("COPY = %d %s", w.Code, w.Body)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "copy", "index.js")); string(b) != "ok" {
		t.Errorf("the copy holds %q, %v", b, err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "copy", "pipe")); !os.IsNotExist(err) {
		t.Errorf("the pipe was copied: %v", err)
	}
	// A write puts a file in the pipe's place.
	if w := send("PUT", "app/pipe", "text"); w.Code != 201 {
		t.Errorf("PUT = %d %s", w.Code, w.Body)
	}
	if w := send("GET", "app/pipe", ""); w.Code != 200 || w.Body.String() != "text" {
		t.Errorf("GET after the PUT = %d %q", w.Code, w.Body)
	}
	pipes = append(pipes, fsxtest.Pipe(t, filepath.Join(dir, "app", "deep", "pipe")))
	if w := send("MOVE", "app", "", "Destination", base+"moved"); w.Code != 201 {
		t.Errorf("MOVE = %d %s", w.Code, w.Body)
	}
	if w := send("DELETE", "moved", ""); w.Code != 204 {
		t.Errorf("DELETE = %d %s", w.Code, w.Body)
	}
}

// Bytes in a folder nobody can read are not room for more: a PUT is refused
// with the folder's name, and removing the folder, which Sitebin owns, is the
// way out.
func TestWebDAVAndAnUnreadableFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission bits do not bind root")
	}
	e := newEnv(t, nil)
	_, dir, base, pw := davSite(t, e)
	locked := filepath.Join(dir, "app", "secret")
	if err := os.Mkdir(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "big.bin"), make([]byte, 1000), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	if w := davReq(t, e, "PUT", base+"new.txt", pw, strings.NewReader("x")); w.Code != 403 || !strings.Contains(w.Body.String(), "app/secret") {
		t.Errorf("PUT = %d %s, want a 403 that names the folder", w.Code, w.Body)
	}
	if w := davReq(t, e, "DELETE", base+"app/secret", pw, nil); w.Code != 204 {
		t.Errorf("DELETE = %d %s", w.Code, w.Body)
	}
	if w := davReq(t, e, "PUT", base+"new.txt", pw, strings.NewReader("x")); w.Code != 201 {
		t.Errorf("PUT after the folder is gone = %d %s", w.Code, w.Body)
	}
}

// A site that left container mode before pipes were removed with it may still
// hold some, and Caddy's file server would open one for whoever asks: the
// request would never end. authz answers it like a missing file.
func TestAuthzNeverSendsCaddyToAPipe(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "start", "app/index.html": "app", "app/x.css": "x"})
	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.Update(site, func(m *store.Meta) error {
		m.Container = &store.ContainerMeta{}
		m.NotFoundPage = "app/404.html"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	dir := site.ContentDir()
	pipes := []string{
		fsxtest.Pipe(t, filepath.Join(dir, "app", "pipe")),
		fsxtest.Pipe(t, filepath.Join(dir, "app", "a.html")),
		fsxtest.Pipe(t, filepath.Join(dir, "app", "deep", "index.html")),
		fsxtest.Pipe(t, filepath.Join(dir, "app", "text", "index.txt")),
		fsxtest.Pipe(t, filepath.Join(dir, "app", "404.html")),
	}
	fsxtest.Socket(t, filepath.Join(dir, "app", "sock"))
	if err := os.Symlink("pipe", filepath.Join(dir, "app", "link")); err != nil {
		t.Fatal(err)
	}
	ask := func(uri string) (w *httptest.ResponseRecorder) {
		t.Helper()
		fsxtest.Within(t, uri, pipes, func() {
			w = authzFor(t, e, c.ID+"."+e.cfg.ViewDomain, map[string]string{"X-Forwarded-Uri": uri})
		})
		return w
	}
	for _, uri := range []string{"/app/pipe", "/app/a.html", "/app/%61.html", "/app/pipe?x=1", "/app/deep/", "/app/deep", "/app/text/", "/app/sock", "/app/link", "/app/deep/index.html"} {
		if w := ask(uri); w.Code != 404 {
			t.Errorf("%s = %d, want 404", uri, w.Code)
		}
	}
	for _, uri := range []string{"/", "/app/", "/app", "/app/x.css", "/app/missing", "/app/deep/missing"} {
		w := ask(uri)
		if w.Code != 200 {
			t.Errorf("%s = %d, want 200", uri, w.Code)
		}
		if h := w.Header().Get(notFoundHeader); h != "" {
			t.Errorf("%s names the not-found page %s, which is a pipe", uri, h)
		}
	}
	// With the page a file again, it is named.
	if err := os.Remove(filepath.Join(dir, "app", "404.html")); err != nil {
		t.Fatal(err)
	}
	if h := ask("/app/missing").Header().Get(notFoundHeader); h != "/app/404.html" {
		t.Errorf("the not-found page is %q", h)
	}
}

// Nor to a link: Caddy's file server follows one wherever it leads, out of the
// site too. No path of a site that was a container site goes through one, at any
// place in it.
func TestAuthzNeverSendsCaddyThroughALink(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{
		"index.html": "start", "app/index.html": "app", "app/real/index.html": "r", "app/real/x.css": "x",
		"app/text/index.txt": "t", "app/start/a.css": "a",
	})
	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	set := func(fn func(m *store.Meta)) {
		t.Helper()
		if err := e.st.Update(site, func(m *store.Meta) error { fn(m); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	set(func(m *store.Meta) {
		m.Container = &store.ContainerMeta{}
		m.NotFoundPage = "app/404.html"
	})
	dir := site.ContentDir()
	for name, target := range map[string]string{
		"app/in":               "real/x.css",
		"app/out":              "../../meta.json",
		"app/folder":           "real",
		"app/up":               "../../../..",
		"app/404.html":         "real/index.html",
		"app/start/index.html": "../real/index.html",
		"app/nowhere":          "gone",
	} {
		if err := os.Symlink(target, filepath.Join(dir, filepath.FromSlash(name))); err != nil {
			t.Fatal(err)
		}
	}
	ask := func(uri string) *httptest.ResponseRecorder {
		return authzFor(t, e, c.ID+"."+e.cfg.ViewDomain, map[string]string{"X-Forwarded-Uri": uri})
	}
	links := []string{"/app/in", "/app/out", "/app/folder", "/app/folder/", "/app/folder/x.css", "/app/folder/missing",
		"/app/up/meta.json", "//app/./up//meta.json", "/app/up/", "/app/404.html", "/app/start/", "/app/start", "/app/nowhere", "/app/%6fut"}
	files := []string{"/", "/app/", "/app", "/app/real/x.css", "/app/real/", "/app/text/", "/app/start/a.css", "/app/real/../index.html"}
	check := func(uris []string, want int) {
		t.Helper()
		for _, uri := range uris {
			w := ask(uri)
			if w.Code != want {
				t.Errorf("%s = %d, want %d", uri, w.Code, want)
			}
			if h := w.Header().Get(notFoundHeader); h != "" {
				t.Errorf("%s names the not-found page %s, which is a link", uri, h)
			}
		}
	}
	check(links, 404)
	check(files, 200)
	check([]string{"/missing", "/app/missing/x", "/app/real/x.css/below"}, 200) // Caddy's own 404
	set(func(m *store.Meta) { m.SPAFallback = true })
	check(links, 404)
	check(append(files, "/some/route"), 200)
	start := filepath.Join(dir, "index.html")
	if err := os.Remove(start); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../meta.json", start); err != nil {
		t.Fatal(err)
	}
	check([]string{"/", "/some/route", "/index.html"}, 404)
	check([]string{"/app/real/x.css"}, 200)
}

// What authz cannot look at it does not hand on: Caddy opens a file in a folder
// it may enter but not list.
func TestAuthzDoesNotHandOnWhatItCannotLookAt(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission bits do not bind root")
	}
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"app/closed/x.css": "x", "app/x.css": "x"})
	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.Update(site, func(m *store.Meta) error { m.Container = &store.ContainerMeta{}; return nil }); err != nil {
		t.Fatal(err)
	}
	closed := filepath.Join(site.ContentDir(), "app", "closed")
	if err := os.Symlink("../../../meta.json", filepath.Join(closed, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(closed, 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(closed, 0o755) })
	for uri, want := range map[string]int{"/app/closed/link": 404, "/app/x.css": 200} {
		if w := authzFor(t, e, c.ID+"."+e.cfg.ViewDomain, map[string]string{"X-Forwarded-Uri": uri}); w.Code != want {
			t.Errorf("%s = %d, want %d", uri, w.Code, want)
		}
	}
}

// With the SPA fallback the file server opens the start page for every path
// that has no file, so a pipe there is one for those too.
func TestAuthzNeverSendsCaddyToAPipeThroughTheFallback(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "start", "app/x.css": "x"})
	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.Update(site, func(m *store.Meta) error {
		m.Container, m.SPAFallback = &store.ContainerMeta{}, true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	start := filepath.Join(site.ContentDir(), "index.html")
	ask := func(want map[string]int, pipes ...string) {
		t.Helper()
		for uri, code := range want {
			fsxtest.Within(t, uri, pipes, func() {
				if w := authzFor(t, e, c.ID+"."+e.cfg.ViewDomain, map[string]string{"X-Forwarded-Uri": uri}); w.Code != code {
					t.Errorf("%s = %d, want %d", uri, w.Code, code)
				}
			})
		}
	}
	ask(map[string]int{"/": 200, "/some/route": 200, "/app/x.css": 200})
	if err := os.Remove(start); err != nil {
		t.Fatal(err)
	}
	pipe := fsxtest.Pipe(t, start)
	ask(map[string]int{"/": 404, "/index.html": 404, "/some/route": 404, "/app": 404, "/app/x.css": 200}, pipe)
	if err := e.st.Update(site, func(m *store.Meta) error { m.SPAFallback = false; return nil }); err != nil {
		t.Fatal(err)
	}
	ask(map[string]int{"/": 404, "/some/route": 200}, pipe) // no fallback, so nothing is opened
}

// The runtime starts nothing of a site that is leaving container mode: the
// site no longer wants its containers before they are stopped, so that none
// can plant anything once its folders are cleared.
func TestLeavingContainerModeWantsNoContainersBeforeItStopsThem(t *testing.T) {
	rt := &fakeRuntime{}
	withContainers(t, rt)
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"mode": "container"}, nil)
	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	pipe := fsxtest.Pipe(t, filepath.Join(site.FilesDir(), "app", "index.html"))
	rt.onStop = func(id string) {
		now, err := e.st.ByViewID(id)
		if err != nil || now.Meta.Container.Enabled {
			t.Errorf("stopped while the site still wants its containers (%v)", err)
		}
		if _, err := os.Lstat(pipe); err != nil {
			t.Errorf("the folders were cleared before the containers stopped: %v", err)
		}
	}
	fsxtest.Within(t, "leaving", []string{pipe}, func() {
		if w := e.putJSON(t, editIDFrom(t, c.EditURL), c.EditPassword, map[string]any{"mode": "webserver"}); w.Code != 200 {
			t.Errorf("leave: %d %s", w.Code, w.Body)
		}
	})
	if len(rt.stopped) != 1 {
		t.Errorf("stopped %v", rt.stopped)
	}
	if _, err := os.Lstat(pipe); !os.IsNotExist(err) {
		t.Errorf("the pipe is still there: %v", err)
	}
}

// When the tree cannot be cleaned up the mode does not change, and the
// project, whose containers are gone by then, runs again: a site that stays in
// container mode is not left stopped without a word.
func TestAFailedCleanUpStartsTheContainersAgain(t *testing.T) {
	rt := &fakeRuntime{}
	withContainers(t, rt)
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"mode": "container"}, nil)
	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	deep := filepath.Join(site.FilesDir(), "app"+strings.Repeat("/d", fsx.MaxDepth+1))
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	leave := func() *httptest.ResponseRecorder {
		return e.putJSON(t, editIDFrom(t, c.EditURL), c.EditPassword, map[string]any{"mode": "webserver"})
	}
	state := func() store.Meta {
		t.Helper()
		fresh, err := e.st.ByViewID(c.ID)
		if err != nil {
			t.Fatal(err)
		}
		return fresh.Meta
	}
	before := state()
	rt.kicked = nil
	if w := leave(); w.Code != 403 {
		t.Fatalf("leave = %d %s, want a 403 that names the folder", w.Code, w.Body)
	}
	m := state()
	if m.Mode != store.ModeContainer || !m.Container.Enabled || m.Container.RestartSeq <= before.Container.RestartSeq || len(rt.kicked) != 1 {
		t.Errorf("after the failure: mode %s, %+v, kicked %v; want the project started again", m.Mode, m.Container, rt.kicked)
	}

	// A project its owner stopped stays stopped.
	if err := e.st.Update(site, func(m *store.Meta) error { m.Container.Enabled = false; return nil }); err != nil {
		t.Fatal(err)
	}
	rt.kicked = nil
	if w := leave(); w.Code != 403 {
		t.Fatalf("leave = %d %s", w.Code, w.Body)
	}
	if m := state(); m.Container.Enabled || len(rt.kicked) != 0 {
		t.Errorf("a stopped project was started: %+v, kicked %v", m.Container, rt.kicked)
	}
}

// What an app closed is still closed once its site is served as files, in
// either mode: the web server runs as the user that could read it.
func TestLeavingContainerModeOpensNothing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission bits do not bind root")
	}
	for mode, below := range map[string]string{"webserver": "", "viewer": "_raw"} {
		t.Run(mode, func(t *testing.T) {
			rt := &fakeRuntime{}
			withContainers(t, rt)
			e := newEnv(t, nil)
			c := e.createSite(t, map[string]string{"mode": "container"}, nil)
			site, err := e.st.ByViewID(c.ID)
			if err != nil {
				t.Fatal(err)
			}
			secret := filepath.Join(site.FilesDir(), "secret")
			if err := os.MkdirAll(secret, 0o755); err != nil {
				t.Fatal(err)
			}
			for _, p := range []string{filepath.Join(secret, "key.txt"), filepath.Join(site.FilesDir(), "closed.txt")} {
				if err := os.WriteFile(p, []byte("k"), 0); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Chmod(secret, 0); err != nil {
				t.Fatal(err)
			}
			after := filepath.Join(site.FilesDir(), below)
			t.Cleanup(func() { os.Chmod(secret, 0o755); os.Chmod(filepath.Join(after, "secret"), 0o755) })
			if w := e.putJSON(t, editIDFrom(t, c.EditURL), c.EditPassword, map[string]any{"mode": mode}); w.Code != 200 {
				t.Fatalf("leave: %d %s", w.Code, w.Body)
			}
			for _, name := range []string{"secret", "closed.txt"} {
				if fi, err := os.Lstat(filepath.Join(after, name)); err != nil || fi.Mode().Perm() != 0 {
					t.Errorf("%s is %v, %v now; it was closed", name, fi, err)
				}
			}
		})
	}
}

// A download or a push of a site with a folder nobody can read says so.
func TestAnUnreadableFolderIsNamed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission bits do not bind root")
	}
	e := newEnv(t, nil)
	site, dir, base, pw := davSite(t, e)
	locked := filepath.Join(dir, "app", "secret")
	if err := os.Mkdir(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	if info, ok := e.api.SiteService().Info(site.ViewID); !ok || !strings.Contains(info.Uncounted, "app/secret") {
		t.Errorf("Info says %q, want the folder's name", info.Uncounted)
	}
	edit := strings.Split(base, "/")[2]
	if w := e.call(t, "GET", "/api/sites/"+edit+"/download", pw, nil); w.Code != 403 || !strings.Contains(w.Body.String(), "app/secret") {
		t.Errorf("download = %d %s, want a 403 that names the folder", w.Code, w.Body)
	}
	if n, refusal, err := e.api.gitAllowance(site, actor{role: rolePassword}); n != 0 || refusal != msgGitUnreadable || err != nil {
		t.Errorf("gitAllowance = %d, %q, %v", n, refusal, err)
	}
	// Replacing every file is the way out: the folder goes with them.
	body, ct := filesBody(t, nil, map[string]string{"index.html": "new"}, nil)
	req := authed(httptest.NewRequest("POST", "/api/sites/"+edit+"/files?replace=true", body), pw)
	req.Header.Set("Content-Type", ct)
	if w := e.public(t, req); w.Code != 200 {
		t.Errorf("replace = %d %s", w.Code, w.Body)
	}
	if _, err := os.Lstat(locked); !os.IsNotExist(err) {
		t.Errorf("the folder survived the replace: %v", err)
	}
}

// An earlier version can be restored over a folder nobody can read, which the
// restore removes.
func TestRestoreOverAnUnreadableFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission bits do not bind root")
	}
	b := newBackupEnv(t)
	locked := filepath.Join(b.site.ContentDir(), "locked")
	if err := os.Mkdir(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	// The snapshot taken first reads as root on a host; here, as the test.
	b.during = func() { os.Chmod(locked, 0o755) }
	if w := b.restore(t, "nightly-old"); w.Code != 200 {
		t.Fatalf("restore: %d %s", w.Code, w.Body)
	}
	if got := b.siteFiles(t); got != "index.html=v1 old.txt=old" {
		t.Errorf("files after restore = %q", got)
	}
	if _, err := os.Lstat(locked); !os.IsNotExist(err) {
		t.Errorf("the folder survived the restore: %v", err)
	}
}

// Docker looks the folders of a container site up again whenever it restarts a
// container by itself, and follows a link it finds there. So none of the ways
// into a site's files leaves a link at their top, whatever links the app made
// below. A new way in gets a line here.
//
// Not listed, because they write no file of a site: a Git push, which stays in
// the repository, and a change of owner, which is in meta.json.
func TestNoWayInLeavesALinkAtTheTop(t *testing.T) {
	const top = "app/up/" // up leads to the top of the site's files
	type way struct {
		name string
		do   func(t *testing.T, b *backupEnv) *httptest.ResponseRecorder
		code int
	}
	send := func(b *backupEnv, method, path, contentType string, body io.Reader) *httptest.ResponseRecorder {
		req := authed(httptest.NewRequest(method, path, body), b.pw)
		req.Header.Set("Content-Type", contentType)
		return b.public(t, req)
	}
	upload := func(query string, files, zipped map[string]string) func(*testing.T, *backupEnv) *httptest.ResponseRecorder {
		return func(t *testing.T, b *backupEnv) *httptest.ResponseRecorder {
			body, ct := filesBody(t, nil, files, zipped)
			return send(b, "POST", "/api/sites/"+b.editID+"/files"+query, ct, body)
		}
	}
	dav := func(method, path, to, body string) func(*testing.T, *backupEnv) *httptest.ResponseRecorder {
		return func(t *testing.T, b *backupEnv) *httptest.ResponseRecorder {
			base := "/dav/" + b.editID + "/"
			req := httptest.NewRequest(method, base+path, strings.NewReader(body))
			req.SetBasicAuth("sitebin", b.pw)
			if to != "" {
				req.Header.Set("Destination", base+to)
				req.Header.Set("Overwrite", "T") // without it, whatever is there stays (412)
			}
			return b.public(t, req)
		}
	}
	ftp := func(from, to string) func(*testing.T, *backupEnv) *httptest.ResponseRecorder {
		return func(t *testing.T, b *backupEnv) *httptest.ResponseRecorder {
			w := httptest.NewRecorder()
			if err := (ftpGuard{st: b.st, site: b.site}).Rename(from, to); err != nil {
				w.Code = 550
			}
			return w
		}
	}
	mode := func(modes ...string) func(*testing.T, *backupEnv) *httptest.ResponseRecorder {
		return func(t *testing.T, b *backupEnv) (w *httptest.ResponseRecorder) {
			for _, m := range modes {
				w = b.putJSON(t, b.editID, b.pw, map[string]any{"mode": m})
			}
			return w
		}
	}
	file := map[string]string{top + "data": "x"}
	for _, c := range []way{
		{"upload", upload("", file, nil), 200},
		{"ZIP upload", upload("", nil, file), 200},
		{"replace upload", upload("?replace=true", file, nil), 200},
		{"replace upload of a ZIP", upload("?replace=true", nil, file), 200},
		{"atomic upload", upload("?atomic=true", file, nil), 200},
		{"atomic upload of a ZIP", upload("?atomic=true", nil, file), 200},
		{"WebDAV PUT", dav("PUT", top+"data", "", "x"), 201},
		{"WebDAV MKCOL", dav("MKCOL", top+"data", "", ""), 201},
		{"WebDAV COPY of a link", dav("COPY", "app/link", "data", ""), 201},
		{"WebDAV COPY of a link to a folder", dav("COPY", "app/current", "data", ""), 201},
		{"WebDAV MOVE of a file", dav("MOVE", "app/index.js", "data", ""), 201},
		{"WebDAV MOVE of a folder", dav("MOVE", "app/sub", "data", ""), 201},
		{"WebDAV MOVE of a link", dav("MOVE", "app/link", "data", ""), 400},
		{"WebDAV MOVE of a link to a folder", dav("MOVE", "app/current", "data", ""), 400},
		{"WebDAV MOVE of a link over a folder", dav("MOVE", "app/current", "full", ""), 400},
		{"WebDAV MOVE of a link by way of a link", dav("MOVE", "app/link", top+"data", ""), 400},
		{"FTP rename of a link", ftp("app/link", "data"), 550},
		{"FTP rename of a link by way of a link", ftp("app/link", top+"data"), 550},
		{"site restore", func(t *testing.T, b *backupEnv) *httptest.ResponseRecorder {
			writeSnapshotOf(t, b.dir, "nightly-app", tOld.Add(3*time.Hour), b.site.ViewID, snapMeta("container", "acct-1"), []snapFile{
				{path: "app/index.js", body: "ok", mtime: tOld}, {path: "app/up", link: "..", mtime: tOld},
				{path: "app/link", link: "index.js", mtime: tOld}, {path: "data", link: "app", mtime: tOld},
				{path: top + "more", link: "../app", mtime: tOld},
			})
			b.agent.IndexNow(context.Background())
			return b.restore(t, "nightly-app")
		}, 200},
		{"leaving container mode", mode("webserver"), 200},
		{"leaving for the File viewer and back", mode("viewer", "container"), 200},
	} {
		t.Run(c.name, func(t *testing.T) {
			withContainers(t, &fakeRuntime{})
			b := newBackupEnv(t)
			if err := b.st.Update(b.site, func(m *store.Meta) error {
				m.Mode, m.OwnerAccountID, m.WebDAVEnabled = store.ModeContainer, "acct-1", true
				m.Container = &store.ContainerMeta{Enabled: true}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			dir := b.site.FilesDir()
			for _, rel := range []string{"app/index.js", "app/sub/a.txt", "full/b.txt"} {
				if err := b.st.SaveFile(b.site, rel, strings.NewReader("ok")); err != nil {
					t.Fatal(err)
				}
			}
			for name, target := range map[string]string{"up": "..", "link": "index.js", "current": "sub"} {
				if err := os.Symlink(target, filepath.Join(dir, "app", name)); err != nil {
					t.Fatal(err)
				}
			}
			if w := c.do(t, b); w.Code != c.code {
				t.Errorf("answered %d %s, want %d", w.Code, w.Body, c.code)
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				if e.Type()&os.ModeSymlink != 0 {
					t.Errorf("%s is a link", e.Name())
				}
			}
			if c.code == 400 {
				for _, rel := range []string{"app/link", "app/current", "full/b.txt"} {
					if _, err := os.Lstat(filepath.Join(dir, rel)); err != nil {
						t.Errorf("after the refusal: %v", err)
					}
				}
			}
		})
	}
}

// A link that is at the top all the same is not mounted, and the operator reads
// of it: the runtime's question for a folder takes every one out of the way.
func TestALinkAtTheTopIsSetAsideBeforeAMount(t *testing.T) {
	e := newEnv(t, nil)
	var logged bytes.Buffer
	e.api.log = slog.New(slog.NewTextHandler(&logged, nil))
	c := e.createSite(t, nil, map[string]string{"app/index.js": "ok"})
	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"data", "other"} {
		if err := os.Symlink("../../..", filepath.Join(site.FilesDir(), name)); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		rel, err := e.api.SiteService().PrepareVolume(c.ID, "data")
		if err != nil || rel != "sites/"+c.ID+"/files/data" {
			t.Fatalf("PrepareVolume = %q, %v", rel, err)
		}
	}
	if fi, err := os.Lstat(filepath.Join(site.FilesDir(), "data")); err != nil || !fi.IsDir() {
		t.Errorf("data is %v, %v", fi, err)
	}
	if _, err := os.Lstat(filepath.Join(site.FilesDir(), "other")); !os.IsNotExist(err) {
		t.Errorf("the other link is still there: %v", err)
	}
	// Nor is one taken for the volume a folder is made in.
	if err := os.Symlink("app", filepath.Join(site.FilesDir(), "volume")); err != nil {
		t.Fatal(err)
	}
	if err := e.api.SiteService().PrepareMountPoint(c.ID, "volume", "in"); !os.IsNotExist(err) {
		t.Errorf("PrepareMountPoint through a link = %v", err)
	}
	if _, err := os.Lstat(filepath.Join(site.FilesDir(), "app", "in")); !os.IsNotExist(err) {
		t.Errorf("app/in: %v", err)
	}
	if err := os.Symlink("../../..", filepath.Join(site.FilesDir(), "late")); err != nil {
		t.Fatal(err)
	}
	for _, want := range []int{1, 0} {
		if n, err := e.api.SiteService().SetAsideLinks(c.ID); n != want || err != nil {
			t.Errorf("SetAsideLinks = %d, %v; want %d", n, err, want)
		}
	}
	log := logged.String()
	if n := strings.Count(log, "set aside"); n != 4 || !strings.Contains(log, "level=WARN") || !strings.Contains(log, c.ID) || !strings.Contains(log, "target=../../..") {
		t.Errorf("logged %d lines:\n%s", n, log)
	}
}
