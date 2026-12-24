package httpapi

import (
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"math"
	"mime/multipart"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/ittrail/sitebin.io/internal/store"
)

func zipWith(t *testing.T, name, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	f, err := w.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	io.WriteString(f, content)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// partBody is a multipart body of one part named field, content and then
// whatever rest brings, never closed.
func partBody(field, filename string, content []byte, rest io.Reader) (body io.Reader, ctype string) {
	var head bytes.Buffer
	mw := multipart.NewWriter(&head)
	w, _ := mw.CreateFormFile(field, filename)
	w.Write(content)
	return io.MultiReader(&head, rest), mw.FormDataContentType()
}

func answerWithin(t *testing.T, d time.Duration, what string, fn func() *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	t.Helper()
	ch := make(chan *httptest.ResponseRecorder, 1)
	go func() { ch <- fn() }()
	select {
	case w := <-ch:
		return w
	case <-time.After(d):
		t.Fatalf("%s: no answer within %v", what, d)
		return nil
	}
}

// tempFiles are the bodies on their way in.
func tempFiles(t *testing.T, e *env) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(e.cfg.DataDir, "tmp", "receive-*"))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// Archives that arrive slowly, however many, keep nobody from publishing one.
func TestSlowArchivesDoNotHoldUpOthers(t *testing.T) {
	e := newEnv(t, nil)
	slow := e.createSite(t, nil, map[string]string{"index.html": "x"})
	pr, pw := io.Pipe()
	ended := make(chan int, 6)
	for range cap(ended) {
		body, ctype := partBody("zip", "a.zip", []byte("PK"), pr)
		req := authed(httptest.NewRequest("POST", "/api/sites/"+editIDFrom(t, slow.EditURL)+"/files", body), slow.EditPassword)
		req.Header.Set("Content-Type", ctype)
		go func() { ended <- e.public(t, req).Code }()
	}
	time.Sleep(200 * time.Millisecond) // they are on their way

	other := e.createSite(t, nil, map[string]string{"index.html": "x"})
	w := answerWithin(t, 20*time.Second, "another site's archive", func() *httptest.ResponseRecorder {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		f, _ := mw.CreateFormFile("zip", "site.zip")
		f.Write(zipWith(t, "page.html", "<p>hi"))
		mw.Close()
		req := authed(httptest.NewRequest("POST", "/api/sites/"+editIDFrom(t, other.EditURL)+"/files", &buf), other.EditPassword)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		return e.public(t, req)
	})
	if w.Code != 200 {
		t.Errorf("another site's archive = %d %s", w.Code, w.Body)
	}
	pw.CloseWithError(io.ErrUnexpectedEOF)
	for range cap(ended) {
		if code := <-ended; code != 400 {
			t.Errorf("an archive cut off = %d, want 400", code)
		}
	}
}

func TestReceive(t *testing.T) {
	e := newEnv(t, map[string]string{"SITEBIN_MAX_SITE_BYTES": "1048576"})
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	site := siteByEdit(t, e, editIDFrom(t, c.EditURL))
	big := strings.Repeat("0123456789abcdef", 40<<10) // 640 KB

	for _, body := range []string{"", "small", big[:receiveInMemory], big[:receiveInMemory+1], big} {
		in, err := e.api.receive(site, iotest.OneByteReader(strings.NewReader(body)), math.MaxInt64)
		if err != nil {
			t.Fatalf("%d bytes: %v", len(body), err)
		}
		if n := len(e.api.receipts.bytes); (n == 1) != (len(body) > receiveInMemory) {
			t.Errorf("%d bytes: %d sites receive into a file", len(body), n)
		}
		got, err := io.ReadAll(in)
		if err != nil || string(got) != body || in.size != int64(len(body)) {
			t.Errorf("%d bytes: read %d, size %d, %v", len(body), len(got), in.size, err)
		}
		in.Close()
		in.Close()
	}

	refused := func(what string, r io.Reader, limit int64, want error) {
		t.Helper()
		in, err := e.api.receive(site, r, limit)
		if !errors.Is(err, want) {
			t.Errorf("%s = %v, want %v", what, err, want)
		}
		if in != nil {
			in.Close()
		}
	}
	refused("a small body over the limit", strings.NewReader("123456"), 5, store.ErrTooLarge)
	refused("a large body over the limit", strings.NewReader(big), int64(len(big))-1, store.ErrTooLarge)
	refused("a body cut off", io.MultiReader(strings.NewReader(big), iotest.ErrReader(io.ErrUnexpectedEOF)), math.MaxInt64, io.ErrUnexpectedEOF)
	e.api.diskFree = func() (uint64, error) { return receiveMinFree - 1, nil }
	refused("a large body on a full volume", strings.NewReader(big), math.MaxInt64, errDiskLow)
	if in, err := e.api.receive(site, strings.NewReader("small"), 100); err != nil {
		t.Errorf("a small body on a full volume: %v", err)
	} else {
		in.Close()
	}
	e.api.diskFree = func() (uint64, error) { return 0, errors.ErrUnsupported }

	// One site's bodies together: twice its cap, and the room of a form.
	var held []*received
	for range 64 {
		in, err := e.api.receive(site, strings.NewReader(big), math.MaxInt64)
		if err != nil {
			if !errors.Is(err, errReceiveBusy) {
				t.Fatal(err)
			}
			break
		}
		held = append(held, in)
	}
	if n, most := int64(len(held)*len(big)), int64(2<<20+uploadFormRoom); n > most || n < most-int64(len(big)) {
		t.Errorf("one site received %d bytes at once, want about %d", n, most)
	}
	for _, in := range held {
		in.Close()
	}
	if left := tempFiles(t, e); len(left) != 0 || len(e.api.receipts.bytes) != 0 {
		t.Errorf("left behind: %v, %v", left, e.api.receipts.bytes)
	}
	if _, err := os.Stat(filepath.Join(site.ContentDir(), "index.html")); err != nil {
		t.Error(err)
	}
}

// A body on its way in, by whatever route, keeps nothing waiting that needs
// the site: above all its lock by the operator.
func TestABodyOnItsWayDoesNotHoldTheSite(t *testing.T) {
	part, partType := partBody("files", "new.html", []byte("<p>"), strings.NewReader(""))
	head, _ := io.ReadAll(part)
	for _, c := range []struct {
		name, method, path, ctype, start string
	}{
		{"a multipart file", "POST", "/api/sites/%s/files", partType, string(head)},
		{"a WebDAV file", "PUT", "/dav/%s/new/page.html", "text/html", "<p>"},
		{"WebDAV properties", "PROPPATCH", "/dav/%s/index.html", "application/xml", `<?xml version="1.0"?>`},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, nil)
			s := e.createSite(t, map[string]string{"webdav": "true"}, map[string]string{"index.html": "x"})
			edit := editIDFrom(t, s.EditURL)
			site := siteByEdit(t, e, edit)

			pr, pw := io.Pipe()
			req := httptest.NewRequest(c.method, strings.Replace(c.path, "%s", edit, 1), pr)
			req.Header.Set("Content-Type", c.ctype)
			authed(req, s.EditPassword)
			req.SetBasicAuth("u", s.EditPassword)
			answered := make(chan *httptest.ResponseRecorder, 1)
			go func() { answered <- e.public(t, req) }()
			// Read this far, the handler is past the body's first part.
			for _, chunk := range []string{c.start, strings.Repeat(" ", 16<<10), strings.Repeat(" ", 16<<10)} {
				if _, err := io.WriteString(pw, chunk); err != nil {
					t.Fatal(err)
				}
			}

			locked := make(chan error, 1)
			go func() {
				_, err := e.st.SetLock(site, &store.SiteLock{Reason: "phishing", At: time.Now()})
				locked <- err
			}()
			select {
			case err := <-locked:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Error("the site's lock waited for the body")
			}
			pw.CloseWithError(io.ErrUnexpectedEOF)
			w := <-answered
			if w.Code < 400 {
				t.Errorf("a body cut off = %d %s", w.Code, w.Body)
			}
			if _, err := os.Stat(filepath.Join(site.ContentDir(), "new")); err == nil {
				t.Error("a body cut off made its folder")
			}
		})
	}
}

// A file cut off on its way leaves the one it was to replace.
func TestAWebDAVFileCutOffChangesNothing(t *testing.T) {
	e := newEnv(t, nil)
	s := e.createSite(t, map[string]string{"webdav": "true"}, map[string]string{"index.html": "whole"})
	edit := editIDFrom(t, s.EditURL)
	req := httptest.NewRequest("PUT", "/dav/"+edit+"/index.html", io.MultiReader(strings.NewReader("ha"), iotest.ErrReader(io.ErrUnexpectedEOF)))
	req.SetBasicAuth("u", s.EditPassword)
	if w := e.public(t, req); w.Code != 400 {
		t.Errorf("a PUT cut off = %d %s, want 400", w.Code, w.Body)
	}
	b, err := os.ReadFile(filepath.Join(siteByEdit(t, e, edit).ContentDir(), "index.html"))
	if err != nil || string(b) != "whole" {
		t.Errorf("index.html = %q, %v", b, err)
	}
}
