package httpapi

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/store"
)

// capped sets the site's own caps.
func capped(t *testing.T, e *env, edit string, bytes int64, files int) *store.Site {
	t.Helper()
	site, err := e.st.ByEditID(edit)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.Update(site, func(m *store.Meta) error {
		m.QuotaBytes, m.QuotaFiles = bytes, files
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return site
}

func filesOf(t *testing.T, e *env, site *store.Site) string {
	t.Helper()
	files, err := e.st.ListFiles(site)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, f := range files {
		out = append(out, fmt.Sprintf("%s:%d", f.Path, f.Size))
	}
	return strings.Join(out, " ")
}

// gate is a body that sends its bytes once open is closed.
type gate struct {
	io.Reader
	reached sync.WaitGroup
	once    sync.Once
	open    chan struct{}
}

func (g *gate) Read(p []byte) (int, error) {
	g.once.Do(func() { g.reached.Done(); <-g.open })
	return g.Reader.Read(p)
}

// Uploads that run beside each other share what is left: a PUT that was let in
// while another way in was still writing is refused once that one is done, and
// told why.
func TestWebDAVPutCountsWhatCameMeanwhile(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"webdav": "true"}, map[string]string{"index.html": "x"})
	edit := editIDFrom(t, c.EditURL)
	site := capped(t, e, edit, 51, 3)
	put := func(name string, meanwhile func()) *httptest.ResponseRecorder {
		body := &gate{Reader: strings.NewReader(strings.Repeat("p", 40)), open: make(chan struct{})}
		body.reached.Add(1)
		done := make(chan *httptest.ResponseRecorder)
		go func() {
			req := httptest.NewRequest("PUT", "/dav/"+edit+"/"+name, body)
			req.ContentLength = 40
			req.SetBasicAuth("sitebin", c.EditPassword)
			done <- e.public(t, req)
		}()
		body.reached.Wait()
		meanwhile()
		close(body.open)
		return <-done
	}
	// The PUT holds the site lock while it streams, so what comes meanwhile is
	// a write that takes none, as a container's.
	w := put("big.txt", func() { writeInto(t, site, "c.bin", 20) })
	if w.Code != http.StatusInsufficientStorage || !strings.Contains(w.Body.String(), "site size limit") {
		t.Errorf("PUT past what is left at its end: %d %s", w.Code, w.Body)
	}
	if got := filesOf(t, e, site); got != "c.bin:20 index.html:1" {
		t.Errorf("the site holds %q", got)
	}
	capped(t, e, edit, 1000, 3)
	w = put("big.txt", func() { writeInto(t, site, "d.bin", 1) })
	if w.Code != http.StatusInsufficientStorage || !strings.Contains(w.Body.String(), "file count limit") {
		t.Errorf("PUT past the file cap at its end: %d %s", w.Code, w.Body)
	}
}

func writeInto(t *testing.T, site *store.Site, rel string, n int) {
	t.Helper()
	if err := os.WriteFile(site.ContentDir()+"/"+rel, make([]byte, n), 0o644); err != nil {
		t.Fatal(err)
	}
}

// davCopy copies from to to on the site, and answers the response.
func davCopy(t *testing.T, e *env, edit, pw, from, to string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	return davMove(t, e, "COPY", edit, pw, from, to, hdr)
}

func davMove(t *testing.T, e *env, method, edit, pw, from, to string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "/dav/"+edit+"/"+from, nil)
	req.SetBasicAuth("sitebin", pw)
	req.Header.Set("Destination", "/dav/"+edit+"/"+to)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	return e.public(t, req)
}

// A COPY is held to the site's caps like an upload of what it copies, the
// repository counted. It is refused before anything changes: what is at the
// destination stays, and no part of a folder is left behind.
func TestWebDAVCopyCountsTheSite(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"webdav": "true"}, map[string]string{
		"a.txt": strings.Repeat("a", 30), "old.txt": "old", "dir/x.txt": strings.Repeat("x", 10), "dir/y.txt": strings.Repeat("y", 10),
	})
	edit := editIDFrom(t, c.EditURL)
	site := repoSite(t, e, edit, 100, 0)
	capped(t, e, edit, 100+53+25, 6)
	before := filesOf(t, e, site)
	for _, cp := range []struct {
		from, to string
		hdr      map[string]string
	}{
		{"a.txt", "b.txt", nil},
		{"a.txt", "old.txt", nil},
		{"a.txt", "b.txt", map[string]string{"Depth": "0"}},
	} {
		w := davCopy(t, e, edit, c.EditPassword, cp.from, cp.to, cp.hdr)
		if w.Code != http.StatusInsufficientStorage || !strings.Contains(w.Body.String(), "site size limit") {
			t.Errorf("COPY %s to %s: %d %s", cp.from, cp.to, w.Code, w.Body)
		}
		if got := filesOf(t, e, site); got != before {
			t.Fatalf("COPY %s to %s left %q, want %q", cp.from, cp.to, got, before)
		}
	}
	// What may not be replaced is not asked for room.
	for _, method := range []string{"COPY", "MOVE"} {
		w := davMove(t, e, method, edit, c.EditPassword, "a.txt", "old.txt", map[string]string{"Overwrite": "F"})
		if w.Code != http.StatusPreconditionFailed {
			t.Errorf("a %s onto a file that is to stay: %d %s", method, w.Code, w.Body)
		}
	}
	// 25 bytes and 2 files are left.
	if w := davCopy(t, e, edit, c.EditPassword, "dir", "dir2", nil); w.Code != 201 {
		t.Fatalf("a COPY within the caps: %d %s", w.Code, w.Body)
	}
	capped(t, e, edit, 1000, 7)
	before = filesOf(t, e, site)
	if w := davCopy(t, e, edit, c.EditPassword, "dir", "dir3", nil); w.Code != http.StatusInsufficientStorage || !strings.Contains(w.Body.String(), "file count limit") {
		t.Errorf("a COPY past the file cap: %d %s", w.Code, w.Body)
	}
	if got := filesOf(t, e, site); got != before {
		t.Errorf("it left %q, want %q", got, before)
	}
	// What the copy replaces makes room for it.
	if w := davCopy(t, e, edit, c.EditPassword, "dir", "dir2", nil); w.Code != 204 {
		t.Errorf("a COPY over a folder of the same size: %d %s", w.Code, w.Body)
	}
	// A folder alone holds nothing.
	if w := davCopy(t, e, edit, c.EditPassword, "dir", "dir4", map[string]string{"Depth": "0"}); w.Code != 201 {
		t.Errorf("a COPY of a folder without its files: %d %s", w.Code, w.Body)
	}
}

func TestWebDAVCopyCountsTheAccount(t *testing.T) {
	e := newEnv(t, nil)
	c := twoSitesOneAccount(t, e, map[string]string{"webdav": "true"}) // 49 left
	edit := editIDFrom(t, c.EditURL)
	if w := davReq(t, e, "PUT", "/dav/"+edit+"/a.txt", c.EditPassword, strings.NewReader(strings.Repeat("a", 30))); w.Code != 201 {
		t.Fatalf("PUT: %d %s", w.Code, w.Body)
	}
	if w := davCopy(t, e, edit, c.EditPassword, "a.txt", "b.txt", nil); w.Code != http.StatusInsufficientStorage || !strings.Contains(w.Body.String(), "account storage") {
		t.Errorf("COPY past the account's room: %d %s", w.Code, w.Body)
	}
}

// The site's caps hold through a switch to the File viewer and back, for every
// upload that waits meanwhile: each lands with the site's files, wherever they
// are by then, and counts with them.
func TestUploadsKeepToTheCapThroughAModeSwitch(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"webdav": "true"}, map[string]string{"index.html": "x"})
	edit := editIDFrom(t, c.EditURL)
	site := capped(t, e, edit, 1000, 100)
	upload := map[string]func(name string) int{
		"dav": func(name string) int {
			req := httptest.NewRequest("PUT", "/dav/"+edit+"/"+name, strings.NewReader(strings.Repeat("d", 900)))
			req.SetBasicAuth("sitebin", c.EditPassword)
			return e.public(t, req).Code
		},
		"api": func(name string) int {
			body, ct := multipartBody(t, nil, "files", name, strings.Repeat("a", 900))
			req := authed(httptest.NewRequest("POST", "/api/sites/"+edit+"/files", body), c.EditPassword)
			req.Header.Set("Content-Type", ct)
			return e.public(t, req).Code
		},
	}
	for round, mode := range []string{store.ModeViewer, store.ModeWebserver, store.ModeViewer} {
		// While a first PUT streams, everything else waits for the site.
		slow := &gate{Reader: strings.NewReader("slow"), open: make(chan struct{})}
		slow.reached.Add(1)
		var wg sync.WaitGroup
		wg.Go(func() {
			req := httptest.NewRequest("PUT", "/dav/"+edit+"/slow.txt", slow)
			req.ContentLength = 4
			req.SetBasicAuth("sitebin", c.EditPassword)
			if w := e.public(t, req); w.Code >= 300 {
				t.Errorf("the slow PUT: %d %s", w.Code, w.Body)
				slow.once.Do(slow.reached.Done)
			}
		})
		slow.reached.Wait()
		wg.Go(func() {
			if w := putSettings(t, e, edit, c.EditPassword, `{"mode":"`+mode+`"}`); w.Code != 200 {
				t.Errorf("to %s: %d %s", mode, w.Code, w.Body)
			}
		})
		time.Sleep(100 * time.Millisecond) // it is the first of those who wait
		for i := range 5 {
			for name, put := range upload {
				wg.Go(func() {
					if code := put(fmt.Sprintf("%s-%d-%d.txt", name, round, i)); code >= 300 && code != 507 && code != 413 {
						t.Errorf("%s: %d", name, code)
					}
				})
			}
		}
		time.Sleep(200 * time.Millisecond)
		close(slow.open)
		wg.Wait()

		now, err := e.st.ByEditID(edit)
		if err != nil {
			t.Fatal(err)
		}
		if now.Meta.Mode != mode {
			t.Fatalf("the mode is %s, want %s", now.Meta.Mode, mode)
		}
		var bytes int64
		page := filepath.Join(site.FilesDir(), "index.html") // the viewer's own
		filepath.WalkDir(site.FilesDir(), func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() && (p != page || mode != store.ModeViewer) {
				fi, _ := d.Info()
				bytes += fi.Size()
			}
			return nil
		})
		u, err := e.st.SiteUsage(now)
		if err != nil || u.Bytes() != bytes || bytes > 1000 || u.Files != 3 {
			t.Errorf("as a %s the site holds %d bytes, and counts %+v %v (%s)", mode, bytes, u, err, filesOf(t, e, now))
		}
	}
}

// brokenBody ends in the middle.
type brokenBody struct{ io.Reader }

func (b brokenBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

// A PUT whose body turns out larger than the room, or never comes to its end,
// leaves the file it was to replace as it was.
func TestWebDAVPutLeavesTheFileUnlessAllOfItArrived(t *testing.T) {
	e := newEnv(t, nil)
	c := twoSitesOneAccount(t, e, map[string]string{"webdav": "true"}) // 49 left
	edit := editIDFrom(t, c.EditURL)
	if w := davReq(t, e, "PUT", "/dav/"+edit+"/a.txt", c.EditPassword, strings.NewReader("as it was")); w.Code != 201 {
		t.Fatalf("PUT: %d %s", w.Code, w.Body)
	}
	site, err := e.st.ByEditID(edit)
	if err != nil {
		t.Fatal(err)
	}
	before := filesOf(t, e, site)
	put := func(body io.Reader) *httptest.ResponseRecorder {
		req := httptest.NewRequest("PUT", "/dav/"+edit+"/a.txt", body)
		req.ContentLength = -1
		req.SetBasicAuth("sitebin", c.EditPassword)
		return e.public(t, req)
	}
	large := func() io.Reader { return strings.NewReader(strings.Repeat("a", 500)) }
	if w := put(large()); w.Code != http.StatusInsufficientStorage || !strings.Contains(w.Body.String(), "account storage") {
		t.Errorf("past the account's room: %d %s", w.Code, w.Body)
	}
	if w := put(brokenBody{strings.NewReader("half")}); w.Code < 400 {
		t.Errorf("a body that broke off: %d %s", w.Code, w.Body)
	}
	capped(t, e, edit, 30, 100)
	if w := put(large()); w.Code != http.StatusInsufficientStorage || !strings.Contains(w.Body.String(), "site size limit") {
		t.Errorf("past the site's room: %d %s", w.Code, w.Body)
	}
	if b, _ := os.ReadFile(site.ContentDir() + "/a.txt"); string(b) != "as it was" || filesOf(t, e, site) != before {
		t.Errorf("the file is %q now, the site holds %q", b, filesOf(t, e, site))
	}
	if w := put(strings.NewReader("new")); w.Code != 201 {
		t.Errorf("one that fits: %d %s", w.Code, w.Body)
	}
}

// A LOCK of a name nobody uses yet makes an empty file. Where the site has no
// room for one it is refused, and no lock is left on the name.
func TestWebDAVLockOnAFullSite(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"webdav": "true"}, map[string]string{"index.html": strings.Repeat("x", 50)})
	edit := editIDFrom(t, c.EditURL)
	for name, limit := range map[string]struct {
		bytes int64
		files int
		why   string
	}{
		"bytes.docx": {40, 100, "site size limit"},
		"files.docx": {1000, 1, "file count limit"},
	} {
		capped(t, e, edit, limit.bytes, limit.files)
		body := `<?xml version="1.0"?><lockinfo xmlns="DAV:"><lockscope><exclusive/></lockscope><locktype><write/></locktype></lockinfo>`
		w := davReq(t, e, "LOCK", "/dav/"+edit+"/"+name, c.EditPassword, strings.NewReader(body))
		if w.Code != http.StatusInsufficientStorage || !strings.Contains(w.Body.String(), limit.why) || w.Header().Get("Lock-Token") != "" {
			t.Errorf("LOCK %s: %d %s, Lock-Token %q", name, w.Code, w.Body, w.Header().Get("Lock-Token"))
		}
		capped(t, e, edit, 1000, 100)
		if w := davReq(t, e, "PUT", "/dav/"+edit+"/"+name, c.EditPassword, strings.NewReader("x")); w.Code != 201 {
			t.Errorf("a PUT to %s once there is room: %d %s", name, w.Code, w.Body)
		}
	}
}
