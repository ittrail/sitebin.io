package httpapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/storetest"
)

// unitMarks records the units a store marks.
type unitMarks struct {
	mu    sync.Mutex
	units []string
}

func (m *unitMarks) observe(unit string, fast bool) {
	m.mu.Lock()
	m.units = append(m.units, unit)
	m.mu.Unlock()
}

func (m *unitMarks) take() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	u := m.units
	m.units = nil
	return u
}

// davFreezeSite is a store with an observer and a site holding a file, a
// folder with a file and an empty folder.
func davFreezeSite(t *testing.T) (*store.Store, *store.Site, *unitMarks) {
	t.Helper()
	st, err := store.New(t.TempDir(), "sitebin.example", 1<<20, 100)
	if err != nil {
		t.Fatal(err)
	}
	site, _, err := st.Create()
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"index.html": "<p>hi</p>", "dir/a.txt": "a"} {
		if err := st.SaveFile(site, name, strings.NewReader(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(site.ContentDir(), "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	m := &unitMarks{}
	st.OnUnitChanged(m.observe)
	return st, site, m
}

// freezeHooks sets SetFollower's hooks for one test: a drain that gives up
// at once, and a channel closed as the freeze begins.
func freezeHooks(t *testing.T) (freezing <-chan struct{}) {
	t.Helper()
	ch := make(chan struct{})
	var once sync.Once
	restore := store.UseFollowerHooksForTesting(store.FollowerHooks{
		DrainMax: 20 * time.Millisecond,
		OnFreeze: func() { once.Do(func() { close(ch) }) },
	})
	t.Cleanup(restore)
	return ch
}

func waitDAV[T any](t *testing.T, what string, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(20 * time.Second):
		t.Fatalf("%s: not within 20 s", what)
		var zero T
		return zero
	}
}

// TestWebDAVFolderChangesAreCutByTheFreeze: MKCOL's folder and DELETE's
// removal (siteFS.Mkdir, siteFS.RemoveAll) run as changes of the store's
// write barrier, inside the WebDAV request's site lock. One made while the
// request still holds the lock as the freeze begins — the drain gave up on
// it — is marked before SetFollower(true) returns; one tried once the freeze
// began, or after it, is refused with the tree unchanged and nothing marked.
func TestWebDAVFolderChangesAreCutByTheFreeze(t *testing.T) {
	ctx := context.Background()

	t.Run("made before and held past the drain", func(t *testing.T) {
		st, site, m := davFreezeSite(t)
		freezing := freezeHooks(t)
		fsys := newSiteFS(st, site, true)
		frozen := make(chan []string, 1)
		err := st.WithLock(site.ViewID, func() error {
			if err := fsys.Mkdir(ctx, "/made", 0o755); err != nil {
				return err
			}
			if err := fsys.RemoveAll(ctx, "/dir"); err != nil {
				return err
			}
			go func() {
				st.SetFollower(true)
				frozen <- m.take()
			}()
			waitDAV(t, "the freeze", freezing) // the drain gave up on this request
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		got := waitDAV(t, "SetFollower", frozen)
		if !slices.Contains(got, store.SiteUnit(site.ViewID)) {
			t.Errorf("when SetFollower returned, MKCOL and DELETE were not marked: marks %v", got)
		}
		if late := m.take(); len(late) != 0 {
			t.Errorf("marked after SetFollower returned: %v", late)
		}
	})

	t.Run("tried as the freeze runs", func(t *testing.T) {
		st, site, m := davFreezeSite(t)
		freezing := freezeHooks(t)
		fsys := newSiteFS(st, site, true)
		before := storetest.Take(t, st.Root(), storetest.Options{})
		frozen := make(chan struct{})
		err := st.WithLock(site.ViewID, func() error {
			go func() {
				st.SetFollower(true)
				close(frozen)
			}()
			waitDAV(t, "the freeze", freezing)
			if err := fsys.Mkdir(ctx, "/late", 0o755); !errors.Is(err, store.ErrFollower) {
				t.Errorf("MKCOL as the freeze runs: want ErrFollower, got %v", err)
			}
			if err := fsys.RemoveAll(ctx, "/dir"); !errors.Is(err, store.ErrFollower) {
				t.Errorf("DELETE as the freeze runs: want ErrFollower, got %v", err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		waitDAV(t, "SetFollower", frozen)
		if diff := storetest.Diff(before, storetest.Take(t, st.Root(), storetest.Options{})); len(diff) > 0 {
			t.Errorf("WebDAV changed the site as the freeze ran:\n%s", strings.Join(diff, "\n"))
		}
		if got := m.take(); len(got) != 0 {
			t.Errorf("marked %v", got)
		}
	})

	t.Run("after the freeze", func(t *testing.T) {
		st, site, m := davFreezeSite(t)
		before := storetest.Take(t, st.Root(), storetest.Options{})
		st.SetFollower(true)
		for _, held := range []bool{true, false} {
			fsys := newSiteFS(st, site, held)
			if err := fsys.Mkdir(ctx, "/late", 0o755); !errors.Is(err, store.ErrFollower) {
				t.Errorf("MKCOL after the freeze (lock held %v): want ErrFollower, got %v", held, err)
			}
			for _, name := range []string{"/index.html", "/dir", "/empty"} {
				if err := fsys.RemoveAll(ctx, name); !errors.Is(err, store.ErrFollower) {
					t.Errorf("DELETE %s after the freeze (lock held %v): want ErrFollower, got %v", name, held, err)
				}
			}
		}
		if diff := storetest.Diff(before, storetest.Take(t, st.Root(), storetest.Options{})); len(diff) > 0 {
			t.Errorf("WebDAV changed the site after the freeze:\n%s", strings.Join(diff, "\n"))
		}
		if got := m.take(); len(got) != 0 {
			t.Errorf("marked %v after the freeze", got)
		}
	})
}

// parkedDAVRequests counts the WebDAV requests waiting for a site lock in
// Store.WithLock: begun as writes of the store, not yet holding the lock.
func parkedDAVRequests() int {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	parked := 0
	for _, g := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(g, "httpapi.(*API).webdav(") && strings.Contains(g, "store.(*Store).WithLock(") && strings.Contains(g, "SemacquireMutex") {
			parked++
		}
	}
	return parked
}

// waitParked waits until a WebDAV request waits for the site lock the
// caller holds.
func waitParked(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for parkedDAVRequests() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the WebDAV request did not reach the site lock within 20 s")
		}
		time.Sleep(time.Millisecond)
	}
}

// wantUnavailable checks that w is the cluster gate's unavailable answer.
func wantUnavailable(t *testing.T, what string, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "30" || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("%s = %d Retry-After %q Cache-Control %q, want the gate's 503:\n%s", what, w.Code, w.Header().Get("Retry-After"), w.Header().Get("Cache-Control"), w.Body)
	}
}

// TestWebDAVRequestTheSwitchoverCutAnswers503: a mutating WebDAV request
// that began before the switchover and waited for the site lock past the
// drain, so that the write barrier refused its change (a folder, a delete,
// a staged file's open, a rename), answers what the gate answers -- 503,
// Retry-After 30, no-store -- never the DAV library's 405, 404 or 403, and
// changes nothing. Not cut, the same request answers as it always did.
func TestWebDAVRequestTheSwitchoverCutAnswers503(t *testing.T) {
	cases := []struct {
		method, path, dest, body string
		ok                       int
	}{
		{method: "MKCOL", path: "/made", ok: 201},
		{method: "DELETE", path: "/dir", ok: 204},
		{method: "PUT", path: "/new.txt", body: "new", ok: 201},
		{method: "MOVE", path: "/index.html", dest: "/moved.html", ok: 201},
	}
	for _, c := range cases {
		for _, cut := range []bool{false, true} {
			name := c.method + " not cut"
			if cut {
				name = c.method + " cut"
			}
			t.Run(name, func(t *testing.T) {
				e := newEnv(t, nil)
				s := e.createSite(t, map[string]string{"webdav": "true"}, map[string]string{"index.html": "x", "dir/a.txt": "a"})
				edit := editIDFrom(t, s.EditURL)
				t.Cleanup(store.UseFollowerHooksForTesting(store.FollowerHooks{DrainMax: 20 * time.Millisecond}))
				before := storetest.Take(t, e.st.Root(), storetest.Options{})
				trailBefore := len(e.trail(t, s.ID))

				answered := make(chan *httptest.ResponseRecorder, 1)
				err := e.st.WithLock(s.ID, func() error {
					go func() {
						var body io.Reader
						if c.body != "" {
							body = strings.NewReader(c.body)
						}
						req := httptest.NewRequest(c.method, "/dav/"+edit+c.path, body)
						req.SetBasicAuth("u", s.EditPassword)
						if c.dest != "" {
							req.Header.Set("Destination", "http://sitebin.example/dav/"+edit+c.dest)
						}
						answered <- e.public(t, req)
					}()
					waitParked(t)
					if cut {
						// The drain gives up on the request waiting here; the
						// freeze then completes, since nothing has changed.
						returned := make(chan struct{})
						go func() {
							e.st.SetFollower(true)
							close(returned)
						}()
						waitDAV(t, "SetFollower", returned)
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				w := waitDAV(t, "the answer", answered)
				if !cut {
					if w.Code != c.ok || w.Header().Get("Retry-After") != "" {
						t.Errorf("%s = %d Retry-After %q, want %d as before:\n%s", c.method, w.Code, w.Header().Get("Retry-After"), c.ok, w.Body)
					}
					return
				}
				wantUnavailable(t, c.method+" cut by the switchover", w)
				if diff := storetest.Diff(before, storetest.Take(t, e.st.Root(), storetest.Options{})); len(diff) != 0 {
					t.Errorf("the cut %s changed the tree:\n%s", c.method, strings.Join(diff, "\n"))
				}
				if n := len(e.trail(t, s.ID)); n != trailBefore {
					t.Errorf("provenance grew from %d to %d", trailBefore, n)
				}
			})
		}
	}
}

// TestWebDAVNewFoldersAreMarkedOrNeverMade: the folders a PUT into a new
// folder makes (siteFS.parentFolders) are a change of their own, made
// outside the request's site lock. Made before the switchover, they are
// marked at once, and SetFollower(true) does not wait for the body still
// streaming: it returns once the shortened drain gave up on the request.
// The file is then refused with the gate's 503. Tried once the barrier is
// closing, no folder is made at all.
func TestWebDAVNewFoldersAreMarkedOrNeverMade(t *testing.T) {
	t.Run("made before the switchover", func(t *testing.T) {
		e := newEnv(t, nil)
		s := e.createSite(t, map[string]string{"webdav": "true"}, map[string]string{"index.html": "x"})
		edit := editIDFrom(t, s.EditURL)
		site, err := e.st.ByViewID(s.ID)
		if err != nil {
			t.Fatal(err)
		}
		m := &unitMarks{}
		e.st.OnUnitChanged(m.observe)
		const drain = 300 * time.Millisecond
		t.Cleanup(store.UseFollowerHooksForTesting(store.FollowerHooks{DrainMax: drain}))

		pr, pw := io.Pipe()
		defer pw.Close()
		answered := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			req := httptest.NewRequest("PUT", "/dav/"+edit+"/new/deeper/page.html", pr)
			req.SetBasicAuth("u", s.EditPassword)
			answered <- e.public(t, req)
		}()
		// Once the handler read the first bytes, its folders are made and
		// its body streams, inside its site lock.
		wrote := make(chan error, 1)
		go func() {
			_, err := pw.Write([]byte("<p>"))
			wrote <- err
		}()
		select {
		case err := <-wrote:
			if err != nil {
				t.Fatal(err)
			}
		case w := <-answered:
			t.Fatalf("the PUT answered %d before it streamed:\n%s", w.Code, w.Body)
		case <-time.After(20 * time.Second):
			t.Fatal("the PUT did not stream within 20 s")
		}
		if fi, err := os.Stat(filepath.Join(site.ContentDir(), "new", "deeper")); err != nil || !fi.IsDir() {
			t.Fatalf("the PUT streams, but its folder is not there: %v", err)
		}

		start := time.Now()
		returned := make(chan time.Duration, 1)
		go func() {
			e.st.SetFollower(true)
			returned <- time.Since(start)
		}()
		var took time.Duration
		select {
		case took = <-returned:
		case <-time.After(10 * time.Second):
			pw.Close()
			waitDAV(t, "SetFollower once the stream ended", returned)
			t.Fatal("SetFollower(true) waited for the PUT's stream: the new folders pinned the freeze")
		}
		marks := m.take()
		if took < drain {
			t.Errorf("SetFollower returned after %v, before the drain's %v: the PUT was not in flight", took, drain)
		}
		if !slices.Contains(marks, store.SiteUnit(s.ID)) {
			t.Errorf("when SetFollower returned, the new folders were not marked: marks %v", marks)
		}

		pw.Close()
		wantUnavailable(t, "the PUT whose stream outlived the freeze", waitDAV(t, "the PUT's answer", answered))
		if _, err := os.Stat(filepath.Join(site.ContentDir(), "new", "deeper", "page.html")); !os.IsNotExist(err) {
			t.Errorf("the refused file is there: %v", err)
		}
		if late := m.take(); len(late) != 0 {
			t.Errorf("marked after SetFollower returned: %v", late)
		}
	})

	t.Run("tried as the barrier closes", func(t *testing.T) {
		e := newEnv(t, nil)
		s := e.createSite(t, map[string]string{"webdav": "true"}, map[string]string{"index.html": "x"})
		edit := editIDFrom(t, s.EditURL)
		site, err := e.st.ByViewID(s.ID)
		if err != nil {
			t.Fatal(err)
		}
		drained := make(chan struct{})
		t.Cleanup(store.UseFollowerHooksForTesting(store.FollowerHooks{
			DrainMax: 10 * time.Second, // the drain ends when the PUT does
			OnDrain:  func() { close(drained) },
		}))

		answered := make(chan *httptest.ResponseRecorder, 1)
		returned := make(chan struct{})
		err = e.st.WithLock(s.ID, func() error {
			go func() {
				req := httptest.NewRequest("PUT", "/dav/"+edit+"/fresh/page.html", strings.NewReader("<p>"))
				req.SetBasicAuth("u", s.EditPassword)
				answered <- e.public(t, req)
			}()
			waitParked(t)
			go func() {
				e.st.SetFollower(true)
				close(returned)
			}()
			waitDAV(t, "the drain", drained)
			return nil // the PUT takes the site lock with the barrier closing
		})
		if err != nil {
			t.Fatal(err)
		}
		wantUnavailable(t, "the PUT into a new folder as the barrier closes", waitDAV(t, "the PUT's answer", answered))
		waitDAV(t, "SetFollower", returned)
		if _, err := os.Stat(filepath.Join(site.ContentDir(), "fresh")); !os.IsNotExist(err) {
			t.Errorf("the refused PUT made its folder: %v", err)
		}
	})
}
