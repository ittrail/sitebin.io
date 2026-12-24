package httpapi

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/mcp"
	"github.com/ittrail/sitebin.io/internal/store"
)

// A change holds to the standing its caller has when it is written, not the
// one the gate found: see requireStanding.

const partBoundary = "sitebin-test-part"

func multipartFile(name, content string) string {
	return "--" + partBoundary + "\r\nContent-Disposition: form-data; name=\"files\"; filename=\"" + name + "\"\r\n" +
		"Content-Type: application/octet-stream\r\n\r\n" + content + "\r\n--" + partBoundary + "--\r\n"
}

func TestAChangeNeedsItsCallersStandingWhenItIsWritten(t *testing.T) {
	transfer := func(t *testing.T, e *env, viewID string) {
		if _, err := e.st.TransferOwner(e.siteOf(t, viewID), "acct-1", "acct-3", nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	endShare := func(t *testing.T, e *env, viewID string) { shareWith(t, e, viewID) }
	rotate := func(t *testing.T, e *env, viewID string) {
		if _, err := e.st.SetEditPassword(e.siteOf(t, viewID)); err != nil {
			t.Fatal(err)
		}
	}
	callers := []struct {
		name string
		as   func(pw string) knownAs
		ends func(*testing.T, *env, string)
	}{
		{"owner's token, transferred", func(string) knownAs { return byToken("sbp_owner") }, transfer},
		{"owner's session, transferred", func(string) knownAs { return bySession("owner-cookie") }, transfer},
		{"admin's token, share ended", func(string) knownAs { return byToken("sbp_admin") }, endShare},
		{"edit password, transferred", byPassword, transfer},
		{"edit password, rotated", byPassword, rotate},
	}
	requests := []struct{ name, method, path, ctype, body string }{
		{"form", "PUT", "/forms/{key}", "application/json", `{"recipient":"other@example.com"}`},
		{"settings", "PUT", "", "application/json", `{"name":"other"}`},
		{"analytics", "PUT", "/analytics", "application/json", `{"enabled":true}`},
		{"files", "POST", "/files", "multipart/form-data; boundary=" + partBoundary, multipartFile("index.html", "other")},
		{"replace", "POST", "/files?replace=true", "multipart/form-data; boundary=" + partBoundary, multipartFile("index.html", "other")},
		{"atomic", "POST", "/files?atomic=true", "multipart/form-data; boundary=" + partBoundary, multipartFile("index.html", "other")},
	}
	for _, c := range callers {
		for _, rq := range requests {
			t.Run(c.name+"/"+rq.name, func(t *testing.T) {
				e, _, _ := knownEnv(t)
				edit, pw, viewID := knownSite(t, e)
				shareWith(t, e, viewID, store.SiteAdmin{Account: "acct-2"})
				key := vouchingForm(t, e, viewID, "owner@example.com").Key

				var after store.Meta
				body := &bodyProbe{strings.NewReader(rq.body), func() {
					c.ends(t, e, viewID)
					after = e.siteOf(t, viewID).Meta
				}}
				req := httptest.NewRequest(rq.method, "/api/sites/"+edit+strings.ReplaceAll(rq.path, "{key}", key), body)
				req = c.as(pw)(req)
				req.Header.Set("Content-Type", rq.ctype)
				if w := e.public(t, req); w.Code != 403 || !strings.Contains(w.Body.String(), "no longer manage") {
					t.Errorf("answer = %d %s, want a 403 that says why", w.Code, w.Body)
				}
				if after.ID == "" {
					t.Fatal("the body was never read")
				}
				site := e.siteOf(t, viewID)
				if !reflect.DeepEqual(site.Meta, after) {
					t.Errorf("meta.json changed:\n%+v\nwant\n%+v", site.Meta, after)
				}
				if b, err := os.ReadFile(filepath.Join(site.ContentDir(), "index.html")); err != nil || string(b) != "<h1>hi</h1>" {
					t.Errorf("index.html = %q (%v), want it untouched", b, err)
				}
			})
		}
	}
}

// The gates that keep a site for longer than one request, or that are not
// HTTP handlers, bind it the same way.
func TestEveryGateBindsItsSiteToTheStanding(t *testing.T) {
	e := newEnv(t, map[string]string{"SITEBIN_FTP_ENABLED": "true"})
	c := e.createSite(t, map[string]string{"ftp": "true"}, map[string]string{"index.html": "x"})
	edit := editIDFrom(t, c.EditURL)
	sess, err := e.api.FTPAuth(edit, c.EditPassword, "1.2.3.4")
	if err != nil {
		t.Fatal(err)
	}
	viaMCP, _, err := mcpOps{e.api}.openSiteAs(mcp.Auth{ClientIP: "1.2.3.4"}, mcp.SiteRef{EditID: edit, EditPassword: c.EditPassword})
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Guard.Check(); err != nil {
		t.Fatalf("ftp before the change: %v", err)
	}
	if _, err := e.st.SetEditPassword(e.siteOf(t, c.ID)); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func() error{
		"ftp check":  sess.Guard.Check,
		"ftp rename": func() error { return sess.Guard.Rename("index.html", "a.html") },
		"ftp write": func() error {
			f, err := sess.Guard.Stage("b.html", os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
			if err != nil {
				return err
			}
			f.Write([]byte("b"))
			return f.Close()
		},
		"mcp save":   func() error { return e.st.SaveFile(viaMCP, "c.html", strings.NewReader("c")) },
		"mcp remove": func() error { return e.st.RemoveDomain(viaMCP, "example.com") },
		"mcp delete": func() error { return e.st.Delete(viaMCP) },
	} {
		if err := change(); err == nil || !strings.Contains(err.Error(), "no longer manage") {
			t.Errorf("%s after a new edit password: %v, want a refusal", name, err)
		}
	}
	// What Sitebin observed is still recorded.
	now := time.Now()
	if err := e.st.UpdateObserved(viaMCP, func(m *store.Meta) error { m.UpdatedAt = now; return nil }); err != nil {
		t.Errorf("an observation was refused: %v", err)
	}
	files, err := e.st.ListFiles(e.siteOf(t, c.ID))
	if err != nil || len(files) != 1 || files[0].Path != "index.html" {
		t.Errorf("files = %v (%v), want index.html alone", files, err)
	}
}

// WebDAV and the upload tokens bind their site too. A LOCK of a new name
// makes the file, and its body is read before the site lock is taken, so the
// standing can end between the gate and the write.
func TestWebDAVAndUploadTokensNeedTheStandingWhenTheyWrite(t *testing.T) {
	const lockBody = `<?xml version="1.0" encoding="utf-8"?><D:lockinfo xmlns:D="DAV:"><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype></D:lockinfo>`
	lock := func(edit string, body io.Reader) *http.Request {
		return httptest.NewRequest("LOCK", "/dav/"+edit+"/new.txt", body)
	}
	upload := func(edit string, body io.Reader) *http.Request {
		req := httptest.NewRequest("POST", "/api/sites/"+edit+"/files", body)
		req.Header.Set("Content-Type", "multipart/form-data; boundary="+partBoundary)
		return req
	}
	for _, tc := range []struct {
		name string
		req  func(edit string, body io.Reader) *http.Request
		body string
		tok  bool // the owner's upload token, or the edit password
	}{
		{"webdav, edit password", lock, lockBody, false},
		{"webdav, upload token", lock, lockBody, true},
		{"files, upload token", upload, multipartFile("new.txt", "new"), true},
	} {
		for _, ends := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, standing ends %v", tc.name, ends), func(t *testing.T) {
				ext.Register(&fakeProvider{enabled: true, owner: "acct-1"})
				defer ext.Reset()
				e := newEnv(t, nil)
				c := e.createSite(t, map[string]string{"webdav": "true"}, map[string]string{"index.html": "x"})
				edit := editIDFrom(t, c.EditURL)
				read := false
				req := tc.req(edit, &bodyProbe{strings.NewReader(tc.body), func() {
					read = true
					if !ends {
						return
					}
					if _, err := e.st.TransferOwner(e.siteOf(t, c.ID), "acct-1", "acct-2", nil, nil); err != nil {
						t.Error(err)
					}
				}})
				if tc.tok {
					tok, _, err := e.api.uploads.issueAs(c.ID, edit, "acct-1", roleOwner, "", false)
					if err != nil {
						t.Fatal(err)
					}
					bearer(req, tok)
				} else {
					req.SetBasicAuth("sitebin", c.EditPassword)
				}
				w := e.public(t, req)
				if !read {
					t.Fatalf("the body was never read: %d %s", w.Code, w.Body)
				}
				_, err := e.st.ReadContentFile(e.siteOf(t, c.ID), "new.txt")
				said := w.Code == 403 && strings.Contains(w.Body.String(), "no longer manage")
				if wrote := err == nil; wrote == ends || said != ends || !ends && w.Code >= 300 {
					t.Errorf("answer = %d %s, file written = %v", w.Code, w.Body, wrote)
				}
			})
		}
	}
}
