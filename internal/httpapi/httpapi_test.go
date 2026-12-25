package httpapi

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ittrail/sitebin.io/internal/config"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

var testFS = fstest.MapFS{
	"static/index.html":         {Data: []byte("<html>landing</html>")},
	"static/edit.html":          {Data: []byte("<html>edit</html>")},
	"static/app.css":            {Data: []byte("body{}")},
	"viewer/viewer.js":          {Data: []byte("// viewer")},
	"static/favicon.svg":        {Data: []byte("<svg/>")},
	"static/embed.js":           {Data: []byte("// sitebin-drop")},
	"vendor/markdown-it.js":     {Data: []byte("// md")},
	"vendor/altcha.i18n.min.js": {Data: []byte("// altcha")},
	"static/altcha-language.js": {Data: []byte("// before\n/* altcha.i18n.min.js */\n// after\n")},
	"vendor/qrcode.min.js":      {Data: []byte(qrcodeHead + "\nvar qrcode = function(){};\n")},
}

// qrcodeHead is how web/vendor/qrcode.min.js begins.
const qrcodeHead = "//---------------------------------------------------------------------\n//\n// QR Code Generator for JavaScript"

type env struct {
	api *API
	st  *store.Store
	cfg config.Config
	// handler, when set, answers every public request, as the server's one
	// handler does. Otherwise each request gets a fresh one.
	handler http.Handler
}

func newEnv(t testing.TB, over map[string]string) *env {
	t.Helper()
	vars := map[string]string{
		"SITEBIN_BASE_DOMAIN": "sitebin.example",
		"SITEBIN_HTTP_ONLY":   "true",
		"SITEBIN_DATA_DIR":    t.TempDir(),
	}
	for k, v := range over {
		vars[k] = v
	}
	cfg, err := config.Load(func(k string) string { return vars[k] })
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.New(cfg.DataDir, cfg.BaseDomain, cfg.MaxSiteBytes, cfg.MaxFiles)
	if err != nil {
		t.Fatal(err)
	}
	// Domains attach without DNS proof in the suite; the verification tests
	// install their own verifier.
	st.SetDomainVerifier(store.TrustingVerifier{}, cfg.ViewDomain)
	api, err := New(cfg, st, []byte("0123456789abcdef0123456789abcdef"), testFS)
	if err != nil {
		t.Fatal(err)
	}
	return &env{api: api, st: st, cfg: cfg}
}

func (e *env) public(t *testing.T, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	if req.Host == "" || req.Host == "example.com" {
		req.Host = "sitebin.example"
	}
	h := e.handler
	if h == nil {
		h = e.api.Public()
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func (e *env) internal(t *testing.T, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	e.api.Internal().ServeHTTP(w, req)
	return w
}

type createResp struct {
	ID              string   `json:"id"`
	ViewURL         string   `json:"view_url"`
	EditURL         string   `json:"edit_url"`
	EditPassword    string   `json:"edit_password"`
	Mode            string   `json:"mode"`
	WebDAVURL       string   `json:"webdav_url"`
	FTPURL          string   `json:"ftp_url"`
	Domains         []string `json:"custom_domains"`
	ExpiryCapDays   int      `json:"expiry_cap_days"`
	ExpiryRenews    bool     `json:"expiry_renews"`
	AccountsEnabled bool     `json:"accounts_enabled"`
	WebDAVAvailable bool     `json:"webdav_available"`
	FTPAvailable    bool     `json:"ftp_available"`
	Owned           bool     `json:"owned"`
}

// createSite posts a multipart create request with the given files.
func (e *env) createSite(t *testing.T, fields map[string]string, files map[string]string) createResp {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		mw.WriteField(k, v)
	}
	for name, content := range files {
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="files"; filename="%s"`, name))
		p, _ := mw.CreatePart(h)
		p.Write([]byte(content))
	}
	mw.Close()
	req := httptest.NewRequest("POST", "/api/sites", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	w := e.public(t, req)
	if w.Code != 201 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	var out createResp
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("create response: %v", err)
	}
	return out
}

func editIDFrom(t *testing.T, editURL string) string {
	t.Helper()
	i := strings.LastIndex(editURL, "/e/")
	if i < 0 {
		t.Fatalf("bad edit url %q", editURL)
	}
	return editURL[i+3:]
}

func authed(req *http.Request, pw string) *http.Request {
	req.Header.Set("X-Edit-Password", pw)
	return req
}

func TestCreateSite(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "<h1>hello</h1>"})
	if c.EditPassword == "" || len(c.EditPassword) != 22 {
		t.Errorf("edit password %q", c.EditPassword)
	}
	if !strings.HasPrefix(c.ViewURL, "http://") || !strings.Contains(c.ViewURL, ".sitebin.example") {
		t.Errorf("view url %q", c.ViewURL)
	}
	if !strings.Contains(c.EditURL, "sitebin.example/e/") {
		t.Errorf("edit url %q", c.EditURL)
	}
	if c.Mode != "webserver" {
		t.Errorf("mode %q", c.Mode)
	}
	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatalf("site not stored: %v", err)
	}
	files, _ := e.st.ListFiles(site)
	if len(files) != 1 || files[0].Path != "index.html" {
		t.Errorf("files = %+v", files)
	}
}

func TestCreateSiteViewerModeAndSettings(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{
		"mode":          "viewer",
		"view_password": "sesame",
		"webdav":        "true",
		"expires_at":    time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339),
	}, map[string]string{"doc.md": "# doc"})
	if c.Mode != "viewer" {
		t.Errorf("mode = %q", c.Mode)
	}
	if c.WebDAVURL == "" {
		t.Error("webdav url missing")
	}
	site, _ := e.st.ByViewID(c.ID)
	if !site.Meta.ViewPasswordProtected || site.Meta.ViewPasswordHash == "" {
		t.Error("view password not set")
	}
	if !site.Meta.WebDAVEnabled {
		t.Error("webdav not enabled")
	}
	if site.Meta.ExpiresAt == nil {
		t.Error("expiry not set")
	}
	if site.Meta.EntryFile != "doc.md" {
		t.Errorf("entry = %q", site.Meta.EntryFile)
	}
}

func TestCreateRateLimit(t *testing.T) {
	e := newEnv(t, map[string]string{"SITEBIN_RATE_CREATE_PER_HOUR": "30", "SITEBIN_RATE_CREATE_BURST": "3"})
	for i := 0; i < 3; i++ {
		req := httptest.NewRequest("POST", "/api/sites", nil)
		if w := e.public(t, req); w.Code != 201 {
			t.Fatalf("create %d: %d", i, w.Code)
		}
	}
	req := httptest.NewRequest("POST", "/api/sites", nil)
	if w := e.public(t, req); w.Code != 429 {
		t.Fatalf("expected 429, got %d", w.Code)
	}
}

func TestReadOnlyBlocksCreate(t *testing.T) {
	e := newEnv(t, map[string]string{"SITEBIN_READONLY": "true"})
	req := httptest.NewRequest("POST", "/api/sites", nil)
	if w := e.public(t, req); w.Code != 503 {
		t.Fatalf("expected 503, got %d", w.Code)
	}
}

func TestGetSiteAuth(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"a.txt": "x"})
	edit := editIDFrom(t, c.EditURL)

	// no password
	w := e.public(t, httptest.NewRequest("GET", "/api/sites/"+edit, nil))
	if w.Code != 401 {
		t.Fatalf("no pw: %d", w.Code)
	}
	// wrong password
	w = e.public(t, authed(httptest.NewRequest("GET", "/api/sites/"+edit, nil), "wrong"))
	if w.Code != 401 {
		t.Fatalf("wrong pw: %d", w.Code)
	}
	// right password
	w = e.public(t, authed(httptest.NewRequest("GET", "/api/sites/"+edit, nil), c.EditPassword))
	if w.Code != 200 {
		t.Fatalf("right pw: %d %s", w.Code, w.Body)
	}
	body := w.Body.String()
	if strings.Contains(body, "hash") || strings.Contains(body, "$argon2id$") {
		t.Errorf("response leaks hash: %s", body)
	}
	var got struct {
		Files []store.FileInfo `json:"files"`
		Usage struct {
			MaxBytes int64 `json:"max_bytes"`
		} `json:"usage"`
	}
	json.Unmarshal(w.Body.Bytes(), &got)
	if len(got.Files) != 1 || got.Usage.MaxBytes == 0 {
		t.Errorf("payload incomplete: %s", body)
	}
	// unknown edit id
	w = e.public(t, authed(httptest.NewRequest("GET", "/api/sites/aaaaaaaaaaaaaaaaaaaaaaaaaa", nil), "x"))
	if w.Code != 404 {
		t.Fatalf("unknown id: %d", w.Code)
	}
}

func TestEditPasswordRateLimit(t *testing.T) {
	e := newEnv(t, map[string]string{"SITEBIN_RATE_AUTH_PER_5MIN": "3"})
	c := e.createSite(t, nil, nil)
	edit := editIDFrom(t, c.EditURL)
	last := 0
	for i := 0; i < 5; i++ {
		w := e.public(t, authed(httptest.NewRequest("GET", "/api/sites/"+edit, nil), "wrong"))
		last = w.Code
	}
	if last != 429 {
		t.Fatalf("expected 429 after repeated failures, got %d", last)
	}
}

func TestUpdateSettings(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"report.pdf": "%PDF", "readme.md": "# r"})
	edit := editIDFrom(t, c.EditURL)

	put := func(body string) *httptest.ResponseRecorder {
		req := authed(httptest.NewRequest("PUT", "/api/sites/"+edit, strings.NewReader(body)), c.EditPassword)
		req.Header.Set("Content-Type", "application/json")
		return e.public(t, req)
	}

	// switch to viewer
	if w := put(`{"mode":"viewer","entry_file":"report.pdf"}`); w.Code != 200 {
		t.Fatalf("PUT viewer: %d %s", w.Code, w.Body)
	}
	site, _ := e.st.ByViewID(c.ID)
	if site.Meta.Mode != "viewer" {
		t.Error("mode not persisted")
	}
	if b, err := os.ReadFile(site.FilesDir() + "/index.html"); err != nil || !strings.Contains(string(b), "report.pdf") {
		t.Errorf("wrapper not generated: %v", err)
	}

	// enable view password + webdav + expiry
	exp := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
	if w := put(`{"view_password":"sesame","webdav_enabled":true,"expires_at":"` + exp + `"}`); w.Code != 200 {
		t.Fatalf("PUT settings: %d %s", w.Code, w.Body)
	}
	site, _ = e.st.ByViewID(c.ID)
	if !site.Meta.ViewPasswordProtected || site.Meta.ViewPasswordHash == "" || !site.Meta.WebDAVEnabled || site.Meta.ExpiresAt == nil {
		t.Errorf("settings not applied: %+v", site.Meta)
	}

	// clear password + expiry
	if w := put(`{"view_password":"","expires_at":null}`); w.Code != 200 {
		t.Fatalf("PUT clear: %d %s", w.Code, w.Body)
	}
	site, _ = e.st.ByViewID(c.ID)
	if site.Meta.ViewPasswordProtected || site.Meta.ViewPasswordHash != "" {
		t.Error("view password not cleared")
	}
	// note: expires_at:null currently means "clear" — verified via API response
	if site.Meta.ExpiresAt != nil {
		t.Error("expiry not cleared")
	}

	// back to webserver: original tree restored
	if w := put(`{"mode":"webserver"}`); w.Code != 200 {
		t.Fatalf("PUT webserver: %d %s", w.Code, w.Body)
	}
	site, _ = e.st.ByViewID(c.ID)
	files, _ := e.st.ListFiles(site)
	if len(files) != 2 {
		t.Errorf("restored files = %+v", files)
	}

	// invalid mode
	if w := put(`{"mode":"php"}`); w.Code != 400 {
		t.Fatalf("bad mode: %d", w.Code)
	}
}

func TestExpiryCap(t *testing.T) {
	e := newEnv(t, map[string]string{"SITEBIN_MAX_EXPIRY_DAYS": "7"})
	far := time.Now().Add(30 * 24 * time.Hour).UTC().Format(time.RFC3339)
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	mw.WriteField("expires_at", far)
	mw.Close()
	req := httptest.NewRequest("POST", "/api/sites", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	w := e.public(t, req)
	if w.Code != 400 {
		t.Fatalf("expected 400 for expiry beyond cap, got %d %s", w.Code, w.Body)
	}
}

func TestUploadAndDeleteFiles(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "v1"})
	edit := editIDFrom(t, c.EditURL)

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", `form-data; name="files"; filename="assets/deep/app.js"`)
	p, _ := mw.CreatePart(h)
	p.Write([]byte("js"))
	mw.Close()
	req := authed(httptest.NewRequest("POST", "/api/sites/"+edit+"/files", &buf), c.EditPassword)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if w := e.public(t, req); w.Code != 200 {
		t.Fatalf("upload: %d %s", w.Code, w.Body)
	}
	site, _ := e.st.ByViewID(c.ID)
	files, _ := e.st.ListFiles(site)
	if len(files) != 2 {
		t.Fatalf("files = %+v", files)
	}

	// traversal rejected
	var buf2 bytes.Buffer
	mw2 := multipart.NewWriter(&buf2)
	h2 := textproto.MIMEHeader{}
	h2.Set("Content-Disposition", `form-data; name="files"; filename="../../evil.txt"`)
	p2, _ := mw2.CreatePart(h2)
	p2.Write([]byte("x"))
	mw2.Close()
	req = authed(httptest.NewRequest("POST", "/api/sites/"+edit+"/files", &buf2), c.EditPassword)
	req.Header.Set("Content-Type", mw2.FormDataContentType())
	if w := e.public(t, req); w.Code != 400 {
		t.Fatalf("traversal upload: %d", w.Code)
	}

	// delete nested file
	req = authed(httptest.NewRequest("DELETE", "/api/sites/"+edit+"/files/assets/deep/app.js", nil), c.EditPassword)
	if w := e.public(t, req); w.Code != 200 {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	files, _ = e.st.ListFiles(site)
	if len(files) != 1 {
		t.Errorf("after delete: %+v", files)
	}
}

func TestCustomDomainsGatedInCommunity(t *testing.T) {
	e := newEnv(t, nil) // no provider registered = community
	c := e.createSite(t, nil, nil)
	edit := editIDFrom(t, c.EditURL)
	req := authed(httptest.NewRequest("POST", "/api/sites/"+edit+"/domains", strings.NewReader(`{"domain":"client.example.org"}`)), c.EditPassword)
	req.Header.Set("Content-Type", "application/json")
	if w := e.public(t, req); w.Code != 403 {
		t.Fatalf("custom domains should be gated in community: %d", w.Code)
	}
}

func TestReplaceAllUpload(t *testing.T) {
	// deploy's update mode uses POST /files?replace=true: old files are wiped
	// and only the new upload remains.
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "v1", "css/old.css": "x"})
	edit := editIDFrom(t, c.EditURL)

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", `form-data; name="files"; filename="index.html"`)
	p, _ := mw.CreatePart(h)
	p.Write([]byte("v2"))
	mw.Close()
	req := authed(httptest.NewRequest("POST", "/api/sites/"+edit+"/files?replace=true", &buf), c.EditPassword)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if w := e.public(t, req); w.Code != 200 {
		t.Fatalf("replace upload: %d %s", w.Code, w.Body)
	}
	site, _ := e.st.ByViewID(c.ID)
	files, _ := e.st.ListFiles(site)
	if len(files) != 1 || files[0].Path != "index.html" {
		t.Errorf("after replace: %+v (old files should be gone)", files)
	}
}

func TestDomains(t *testing.T) {
	ext.Register(&fakeProvider{domainsOK: true}) // enterprise: custom domains on
	defer ext.Reset()
	e := newEnv(t, nil)
	c := e.createSite(t, nil, nil)
	edit := editIDFrom(t, c.EditURL)

	req := authed(httptest.NewRequest("POST", "/api/sites/"+edit+"/domains", strings.NewReader(`{"domain":"Client.Example.org"}`)), c.EditPassword)
	req.Header.Set("Content-Type", "application/json")
	w := e.public(t, req)
	if w.Code != 200 {
		t.Fatalf("add domain: %d %s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), "client.example.org") {
		t.Errorf("normalized domain missing: %s", w.Body)
	}

	// tls-check now approves it
	iw := e.internal(t, httptest.NewRequest("GET", "/internal/tls-check?domain=client.example.org", nil))
	if iw.Code != 200 {
		t.Fatalf("tls-check yes: %d", iw.Code)
	}
	iw = e.internal(t, httptest.NewRequest("GET", "/internal/tls-check?domain=other.example.org", nil))
	if iw.Code != 404 {
		t.Fatalf("tls-check no: %d", iw.Code)
	}
	// Nothing here gets a certificate, so each question is one more order.
	e.st.SetZoneNamesPerHour(2)
	for i, want := range []int{200, 200, 429} {
		if iw := e.internal(t, httptest.NewRequest("GET", "/internal/tls-check?domain=client.example.org", nil)); iw.Code != want {
			t.Errorf("tls-check, order %d of 2 allowed: %d, want %d", i+1, iw.Code, want)
		}
	}

	// reserved base domain refused
	req = authed(httptest.NewRequest("POST", "/api/sites/"+edit+"/domains", strings.NewReader(`{"domain":"x.sitebin.example"}`)), c.EditPassword)
	req.Header.Set("Content-Type", "application/json")
	if w := e.public(t, req); w.Code != 400 {
		t.Fatalf("reserved domain: %d", w.Code)
	}

	// remove
	req = authed(httptest.NewRequest("DELETE", "/api/sites/"+edit+"/domains/client.example.org", nil), c.EditPassword)
	if w := e.public(t, req); w.Code != 200 {
		t.Fatalf("remove domain: %d %s", w.Code, w.Body)
	}
	iw = e.internal(t, httptest.NewRequest("GET", "/internal/tls-check?domain=client.example.org", nil))
	if iw.Code != 404 {
		t.Fatalf("tls-check after removal: %d", iw.Code)
	}
}

func TestDeleteSite(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	edit := editIDFrom(t, c.EditURL)
	req := authed(httptest.NewRequest("DELETE", "/api/sites/"+edit, nil), c.EditPassword)
	if w := e.public(t, req); w.Code != 200 {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	if _, err := e.st.ByViewID(c.ID); err == nil {
		t.Error("site still exists")
	}
}

// ---- authz / gate ----

func authzReq(host, uri, cookie string) *http.Request {
	req := httptest.NewRequest("GET", "/internal/authz", nil)
	req.Header.Set("X-Forwarded-Host", host)
	req.Header.Set("X-Forwarded-Uri", uri)
	req.Header.Set("X-Forwarded-Method", "GET")
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	return req
}

func TestAuthzOpenSite(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	if w := e.internal(t, authzReq(c.ID+".sitebin.example", "/", "")); w.Code != 200 {
		t.Fatalf("open site: %d", w.Code)
	}
	// unknown host
	if w := e.internal(t, authzReq("nosuch.sitebin.example", "/", "")); w.Code != 404 {
		t.Fatalf("unknown: %d", w.Code)
	}
	// host with port is fine
	if w := e.internal(t, authzReq(c.ID+".sitebin.example:8085", "/", "")); w.Code != 200 {
		t.Fatalf("with port: %d", w.Code)
	}
}

func TestAuthzPasswordFlow(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"view_password": "sesame"}, map[string]string{"index.html": "secret"})
	host := c.ID + ".sitebin.example"

	w := e.internal(t, authzReq(host, "/page?x=1", ""))
	if w.Code != 401 {
		t.Fatalf("gate: %d", w.Code)
	}
	body := w.Body.String()
	if !strings.Contains(body, "/_sitebin/unlock") || !strings.Contains(body, "password") {
		t.Errorf("gate page incomplete: %s", body)
	}

	// wrong password at unlock
	form := strings.NewReader("password=nope&redirect=%2Fpage%3Fx%3D1")
	req := httptest.NewRequest("POST", "/_sitebin/unlock", form)
	req.Host = host
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	uw := e.public(t, req)
	if uw.Code != 401 {
		t.Fatalf("unlock wrong pw: %d", uw.Code)
	}

	// correct password
	form = strings.NewReader("password=sesame&redirect=%2Fpage%3Fx%3D1")
	req = httptest.NewRequest("POST", "/_sitebin/unlock", form)
	req.Host = host
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	uw = e.public(t, req)
	if uw.Code != 303 {
		t.Fatalf("unlock: %d %s", uw.Code, uw.Body)
	}
	if loc := uw.Header().Get("Location"); loc != "/page?x=1" {
		t.Errorf("redirect = %q", loc)
	}
	cookie := uw.Header().Get("Set-Cookie")
	if !strings.Contains(cookie, "sitebin_v=") || !strings.Contains(cookie, "HttpOnly") {
		t.Fatalf("cookie = %q", cookie)
	}

	// cookie passes the gate
	if w := e.internal(t, authzReq(host, "/", strings.Split(cookie, ";")[0])); w.Code != 200 {
		t.Fatalf("with cookie: %d", w.Code)
	}

	// cookie stops working after password change (cache-bust via hash binding)
	edit := editIDFrom(t, c.EditURL)
	preq := authed(httptest.NewRequest("PUT", "/api/sites/"+edit, strings.NewReader(`{"view_password":"newpass"}`)), c.EditPassword)
	preq.Header.Set("Content-Type", "application/json")
	if w := e.public(t, preq); w.Code != 200 {
		t.Fatalf("PUT: %d", w.Code)
	}
	if w := e.internal(t, authzReq(host, "/", strings.Split(cookie, ";")[0])); w.Code != 401 {
		t.Fatalf("stale cookie still valid: %d", w.Code)
	}

	// open redirect prevented
	form = strings.NewReader("password=newpass&redirect=https%3A%2F%2Fevil.example")
	req = httptest.NewRequest("POST", "/_sitebin/unlock", form)
	req.Host = host
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	uw = e.public(t, req)
	if loc := uw.Header().Get("Location"); loc != "/" {
		t.Errorf("open redirect: %q", loc)
	}
}

func TestAuthzUsesForwardedHostNotRequestHost(t *testing.T) {
	// authz must resolve the site from X-Forwarded-Host (which Caddy pins to
	// the real request host), independent of the connection's own Host header.
	e := newEnv(t, nil)
	prot := e.createSite(t, map[string]string{"view_password": "sesame"}, map[string]string{"index.html": "secret"})
	open := e.createSite(t, nil, map[string]string{"index.html": "public"})

	// A request whose X-Forwarded-Host is the protected site must gate (401),
	// even if the raw Host header names the open site.
	req := authzReq(prot.ID+".sitebin.example", "/", "")
	req.Host = open.ID + ".sitebin.example"
	if w := e.internal(t, req); w.Code != 401 {
		t.Fatalf("protected site via forwarded host should gate: %d", w.Code)
	}
	// And the open site resolved via forwarded host serves.
	req = authzReq(open.ID+".sitebin.example", "/", "")
	if w := e.internal(t, req); w.Code != 200 {
		t.Fatalf("open site via forwarded host: %d", w.Code)
	}
}

func TestAuthzExpired(t *testing.T) {
	e := newEnv(t, nil)
	past := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	c := e.createSite(t, map[string]string{"expires_at": past}, map[string]string{"index.html": "x"})
	w := e.internal(t, authzReq(c.ID+".sitebin.example", "/", ""))
	if w.Code != 410 {
		t.Fatalf("expired: %d", w.Code)
	}
}

func TestAuthzCustomDomain(t *testing.T) {
	ext.Register(&fakeProvider{domainsOK: true})
	defer ext.Reset()
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	edit := editIDFrom(t, c.EditURL)
	req := authed(httptest.NewRequest("POST", "/api/sites/"+edit+"/domains", strings.NewReader(`{"domain":"client.example.org"}`)), c.EditPassword)
	req.Header.Set("Content-Type", "application/json")
	if w := e.public(t, req); w.Code != 200 {
		t.Fatalf("add domain: %d", w.Code)
	}
	if w := e.internal(t, authzReq("client.example.org", "/", "")); w.Code != 200 {
		t.Fatalf("custom domain authz: %d", w.Code)
	}
}

func TestAuthzPathMode(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})

	req := httptest.NewRequest("GET", "/internal/authz", nil)
	req.Header.Set("X-Sitebin-View", c.ID)
	req.Header.Set("X-Forwarded-Uri", "/v/"+c.ID+"/")
	if w := e.internal(t, req); w.Code != 200 {
		t.Fatalf("path authz open site: %d", w.Code)
	}
	// unknown id → 404
	req = httptest.NewRequest("GET", "/internal/authz", nil)
	req.Header.Set("X-Sitebin-View", "aaaaaaaaaaaaaaaaaaaaaaaaaa")
	if w := e.internal(t, req); w.Code != 404 {
		t.Fatalf("path authz unknown: %d", w.Code)
	}
}

func TestPathModeGateAndUnlock(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"view_password": "sesame"}, map[string]string{"index.html": "secret"})

	// gate via path mode
	req := httptest.NewRequest("GET", "/internal/authz", nil)
	req.Header.Set("X-Sitebin-View", c.ID)
	req.Header.Set("X-Forwarded-Uri", "/v/"+c.ID+"/page")
	w := e.internal(t, req)
	if w.Code != 401 {
		t.Fatalf("path gate: %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), `name="site" value="`+c.ID+`"`) {
		t.Errorf("gate form missing site field:\n%s", w.Body)
	}

	// unlock carrying the site id
	form := "password=sesame&redirect=%2Fv%2F" + c.ID + "%2Fpage&site=" + c.ID
	ureq := httptest.NewRequest("POST", "/_sitebin/unlock", strings.NewReader(form))
	ureq.Host = "sitebin.example"
	ureq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	uw := e.public(t, ureq)
	if uw.Code != 303 {
		t.Fatalf("unlock: %d %s", uw.Code, uw.Body)
	}
	if loc := uw.Header().Get("Location"); loc != "/v/"+c.ID+"/page" {
		t.Errorf("redirect = %q", loc)
	}
	cookie := uw.Header().Get("Set-Cookie")
	if !strings.Contains(cookie, "Path=/v/"+c.ID+"/") {
		t.Fatalf("cookie not path-scoped: %q", cookie)
	}

	// cookie passes the path-mode gate
	creq := httptest.NewRequest("GET", "/internal/authz", nil)
	creq.Header.Set("X-Sitebin-View", c.ID)
	creq.Header.Set("X-Forwarded-Uri", "/v/"+c.ID+"/page")
	creq.Header.Set("Cookie", strings.Split(cookie, ";")[0])
	if w := e.internal(t, creq); w.Code != 200 {
		t.Fatalf("cookie path authz: %d", w.Code)
	}
}

func TestReadFileContent(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"js/app.js": "console.log(42)"})
	edit := editIDFrom(t, c.EditURL)

	w := e.public(t, authed(httptest.NewRequest("GET", "/api/sites/"+edit+"/content/js/app.js", nil), c.EditPassword))
	if w.Code != 200 || w.Body.String() != "console.log(42)" {
		t.Fatalf("read file = %d %q", w.Code, w.Body)
	}
	// missing file → 404
	if w := e.public(t, authed(httptest.NewRequest("GET", "/api/sites/"+edit+"/content/nope.txt", nil), c.EditPassword)); w.Code != 404 {
		t.Errorf("missing file: %d", w.Code)
	}
	// traversal rejected
	if w := e.public(t, authed(httptest.NewRequest("GET", "/api/sites/"+edit+"/content/../meta.json", nil), c.EditPassword)); w.Code == 200 {
		t.Errorf("traversal read allowed: %d", w.Code)
	}
	// auth required
	if w := e.public(t, httptest.NewRequest("GET", "/api/sites/"+edit+"/content/js/app.js", nil)); w.Code != 401 {
		t.Errorf("no auth: %d", w.Code)
	}
}

func TestDownloadZip(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "<h1>hi</h1>", "css/x.css": "body{}"})
	edit := editIDFrom(t, c.EditURL)

	w := e.public(t, authed(httptest.NewRequest("GET", "/api/sites/"+edit+"/download", nil), c.EditPassword))
	if w.Code != 200 {
		t.Fatalf("download: %d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/zip" {
		t.Errorf("content-type = %q", ct)
	}
	zr, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil {
		t.Fatalf("zip parse: %v", err)
	}
	names := map[string]bool{}
	for _, f := range zr.File {
		names[f.Name] = true
	}
	if !names["index.html"] || !names["css/x.css"] {
		t.Errorf("zip missing files: %v", names)
	}
	// requires auth
	if w := e.public(t, httptest.NewRequest("GET", "/api/sites/"+edit+"/download", nil)); w.Code != 401 {
		t.Errorf("download without auth: %d", w.Code)
	}
}

func TestFTPAuth(t *testing.T) {
	e := newEnv(t, map[string]string{"SITEBIN_FTP_ENABLED": "true"})
	c := e.createSite(t, map[string]string{"ftp": "true"}, map[string]string{"index.html": "x"})
	edit := editIDFrom(t, c.EditURL)

	sess, err := e.api.FTPAuth(edit, c.EditPassword, "1.2.3.4")
	dir, maxBytes := sess.Dir, sess.MaxBytes
	if err != nil {
		t.Fatalf("FTPAuth: %v", err)
	}
	if dir == "" || maxBytes == 0 {
		t.Errorf("dir=%q maxBytes=%d", dir, maxBytes)
	}
	// wrong password
	if _, err := e.api.FTPAuth(edit, "wrong", "1.2.3.4"); err == nil {
		t.Error("wrong password accepted")
	}
	// unknown site
	if _, err := e.api.FTPAuth("aaaaaaaaaaaaaaaaaaaaaaaaaa", c.EditPassword, "1.2.3.4"); err == nil {
		t.Error("unknown site accepted")
	}
}

func TestFTPAuthDisabledPerSite(t *testing.T) {
	e := newEnv(t, map[string]string{"SITEBIN_FTP_ENABLED": "true"})
	c := e.createSite(t, nil, nil) // ftp not enabled on the site
	edit := editIDFrom(t, c.EditURL)
	if _, err := e.api.FTPAuth(edit, c.EditPassword, "1.2.3.4"); err == nil {
		t.Error("ftp should be off for this site")
	}
}

func TestFTPAuthGloballyDisabled(t *testing.T) {
	e := newEnv(t, nil) // SITEBIN_FTP_ENABLED unset = off
	c := e.createSite(t, map[string]string{"ftp": "true"}, nil)
	edit := editIDFrom(t, c.EditURL)
	site, _ := e.st.ByViewID(c.ID)
	if site.Meta.FTPEnabled {
		t.Error("per-site ftp should not enable when global ftp is off")
	}
	if _, err := e.api.FTPAuth(edit, c.EditPassword, "1.2.3.4"); err == nil {
		t.Error("ftp should be globally disabled")
	}
}

func TestFTPAuthRefusesAnonymousSiteWhenAccountsEnabled(t *testing.T) {
	// FTP authenticates with the edit password directly, bypassing the JSON
	// API entirely. ee/eeconfig.Tier has no FTP field at all, so nothing else
	// stops an anonymous drop from toggling ftp_enabled on its own edit page
	// and then being driven by an FTP client unless FTPAuth enforces the
	// "no account, no API" rule itself.
	ext.Register(&fakeProvider{enabled: true})
	defer ext.Reset()
	e := newEnv(t, map[string]string{"SITEBIN_FTP_ENABLED": "true"})
	c := e.createSite(t, map[string]string{"ftp": "true"}, map[string]string{"index.html": "x"})
	edit := editIDFrom(t, c.EditURL)

	if _, err := e.api.FTPAuth(edit, c.EditPassword, "1.2.3.4"); err == nil {
		t.Error("anonymous site should have no FTP access when accounts are enabled")
	}
}

func TestFTPAuthAllowsOwnedSiteWhenAccountsEnabled(t *testing.T) {
	ext.Register(&fakeProvider{enabled: true, owner: "acct-1"})
	defer ext.Reset()
	e := newEnv(t, map[string]string{"SITEBIN_FTP_ENABLED": "true"})
	c := e.createSite(t, map[string]string{"ftp": "true"}, map[string]string{"index.html": "x"})
	edit := editIDFrom(t, c.EditURL)

	if _, err := e.api.FTPAuth(edit, c.EditPassword, "1.2.3.4"); err != nil {
		t.Errorf("owned site should have FTP access: %v", err)
	}
}

func TestFTPAuthCommunityBuildStaysOpen(t *testing.T) {
	e := newEnv(t, map[string]string{"SITEBIN_FTP_ENABLED": "true"}) // no provider registered
	c := e.createSite(t, map[string]string{"ftp": "true"}, map[string]string{"index.html": "x"})
	edit := editIDFrom(t, c.EditURL)

	if _, err := e.api.FTPAuth(edit, c.EditPassword, "1.2.3.4"); err != nil {
		t.Errorf("community build should have FTP access: %v", err)
	}
}

func TestAbuseReport(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})

	req := httptest.NewRequest("POST", "/api/report",
		strings.NewReader(`{"target":"`+c.ViewURL+`","reason":"phishing","details":"looks fake"}`))
	req.Header.Set("Content-Type", "application/json")
	if w := e.public(t, req); w.Code != 202 {
		t.Fatalf("report: %d %s", w.Code, w.Body)
	}
	reports, err := e.st.ListReports()
	if err != nil || len(reports) != 1 {
		t.Fatalf("reports = %v, %v", reports, err)
	}
	if reports[0].Reason != "phishing" || reports[0].ViewID != c.ID {
		t.Errorf("report resolved wrong: %+v", reports[0])
	}
	// reason required
	req = httptest.NewRequest("POST", "/api/report", strings.NewReader(`{"target":"x"}`))
	req.Header.Set("Content-Type", "application/json")
	if w := e.public(t, req); w.Code != 400 {
		t.Errorf("missing reason: %d", w.Code)
	}
}

func TestViewCounter(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})

	page := func() *http.Request {
		r := authzReq(c.ID+".sitebin.example", "/", "")
		r.Header.Set("Accept", "text/html")
		return r
	}
	for i := 0; i < 3; i++ {
		if w := e.internal(t, page()); w.Code != 200 {
			t.Fatalf("authz %d: %d", i, w.Code)
		}
	}
	// an asset fetch (no text/html Accept) must NOT be counted
	if w := e.internal(t, authzReq(c.ID+".sitebin.example", "/app.js", "")); w.Code != 200 {
		t.Fatal("asset authz")
	}

	site, _ := e.st.ByViewID(c.ID)
	st := e.st.Stats(site)
	if st.Views != 3 {
		t.Errorf("views = %d, want 3", st.Views)
	}
	if st.LastSeen == nil {
		t.Error("last_seen not set")
	}

	// payload surfaces the count
	edit := editIDFrom(t, c.EditURL)
	w := e.public(t, authed(httptest.NewRequest("GET", "/api/sites/"+edit, nil), c.EditPassword))
	if !strings.Contains(w.Body.String(), `"views":3`) {
		t.Errorf("payload missing views: %s", w.Body)
	}
}

func TestViewCounterDisabled(t *testing.T) {
	e := newEnv(t, map[string]string{"SITEBIN_TRACK_VIEWS": "false"})
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	r := authzReq(c.ID+".sitebin.example", "/", "")
	r.Header.Set("Accept", "text/html")
	e.internal(t, r)
	site, _ := e.st.ByViewID(c.ID)
	if e.st.Stats(site).Views != 0 {
		t.Error("views counted while tracking disabled")
	}
}

func TestHealth(t *testing.T) {
	e := newEnv(t, nil)
	w := e.internal(t, httptest.NewRequest("GET", "/internal/health", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "ok") {
		t.Fatalf("health: %d %s", w.Code, w.Body)
	}
}

// ---- WebDAV ----

func davReq(t *testing.T, e *env, method, path, pw string, body io.Reader) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, body)
	req.SetBasicAuth("sitebin", pw)
	return e.public(t, req)
}

func TestWebDAV(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"webdav": "true"}, map[string]string{"index.html": "x"})
	edit := editIDFrom(t, c.EditURL)
	base := "/dav/" + edit + "/"

	// PROPFIND listing
	req := httptest.NewRequest("PROPFIND", base, nil)
	req.SetBasicAuth("u", c.EditPassword)
	req.Header.Set("Depth", "1")
	w := e.public(t, req)
	if w.Code != 207 {
		t.Fatalf("PROPFIND: %d %s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), "index.html") {
		t.Errorf("listing misses file: %s", w.Body)
	}

	// PUT new file
	if w := davReq(t, e, "PUT", base+"new.txt", c.EditPassword, strings.NewReader("dav!")); w.Code != 201 {
		t.Fatalf("PUT: %d %s", w.Code, w.Body)
	}
	// GET it back
	w = davReq(t, e, "GET", base+"new.txt", c.EditPassword, nil)
	if w.Code != 200 || w.Body.String() != "dav!" {
		t.Fatalf("GET: %d %q", w.Code, w.Body)
	}
	// DELETE
	if w := davReq(t, e, "DELETE", base+"new.txt", c.EditPassword, nil); w.Code != 204 {
		t.Fatalf("DELETE: %d", w.Code)
	}

	// wrong password
	if w := davReq(t, e, "GET", base+"index.html", "wrong", nil); w.Code != 401 {
		t.Fatalf("wrong pw: %d", w.Code)
	}
	// no auth at all → challenge
	req = httptest.NewRequest("PROPFIND", base, nil)
	w = e.public(t, req)
	if w.Code != 401 || !strings.Contains(w.Header().Get("WWW-Authenticate"), "Basic") {
		t.Fatalf("challenge: %d %q", w.Code, w.Header().Get("WWW-Authenticate"))
	}

	// traversal via DAV path: ServeMux cleans dot segments (redirect), and
	// CleanRelPath rejects anything that slips through — never a 2xx write
	if w := davReq(t, e, "PUT", base+"../evil.txt", c.EditPassword, strings.NewReader("x")); w.Code < 300 {
		t.Fatalf("dav traversal: %d", w.Code)
	}
}

func TestWebDAVDestinationGuard(t *testing.T) {
	e := newEnv(t, nil)
	a := e.createSite(t, map[string]string{"webdav": "true"}, map[string]string{"index.html": "a"})
	b := e.createSite(t, map[string]string{"webdav": "true"}, map[string]string{"index.html": "b"})
	aEdit, bEdit := editIDFrom(t, a.EditURL), editIDFrom(t, b.EditURL)

	// MOVE with a Destination pointing at another site must be refused.
	req := httptest.NewRequest("MOVE", "/dav/"+aEdit+"/index.html", nil)
	req.SetBasicAuth("u", a.EditPassword)
	req.Header.Set("Destination", "http://sitebin.example/dav/"+bEdit+"/stolen.html")
	if w := e.public(t, req); w.Code != 400 {
		t.Fatalf("cross-site MOVE should be 400, got %d", w.Code)
	}
	// MOVE with a traversal Destination must be refused.
	req = httptest.NewRequest("MOVE", "/dav/"+aEdit+"/index.html", nil)
	req.SetBasicAuth("u", a.EditPassword)
	req.Header.Set("Destination", "http://sitebin.example/dav/"+aEdit+"/../../../escape.html")
	if w := e.public(t, req); w.Code != 400 {
		t.Fatalf("traversal MOVE should be 400, got %d", w.Code)
	}
}

func TestWebDAVDisabled(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, nil) // webdav off (default)
	edit := editIDFrom(t, c.EditURL)
	if w := davReq(t, e, "PROPFIND", "/dav/"+edit+"/", c.EditPassword, nil); w.Code != 404 {
		t.Fatalf("disabled per-site: %d", w.Code)
	}
}

func TestWebDAVGloballyDisabled(t *testing.T) {
	e := newEnv(t, map[string]string{"SITEBIN_WEBDAV_ENABLED": "false"})
	c := e.createSite(t, map[string]string{"webdav": "true"}, nil)
	edit := editIDFrom(t, c.EditURL)
	site, _ := e.st.ByViewID(c.ID)
	if site.Meta.WebDAVEnabled {
		t.Error("per-site webdav enabled despite global off")
	}
	if w := davReq(t, e, "PROPFIND", "/dav/"+edit+"/", c.EditPassword, nil); w.Code != 404 {
		t.Fatalf("globally disabled: %d", w.Code)
	}
}

func TestWebDAVWriteRenewsExpiry(t *testing.T) {
	ext.Register(&fakeProvider{enabled: true, owner: "acct-1", grant: ext.CreateGrant{MaxExpiryDays: 7}})
	defer ext.Reset()
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"webdav": "true"}, map[string]string{"index.html": "x"})
	edit := editIDFrom(t, c.EditURL)

	// wind the expiry back so a renewal is visible
	site, _ := e.st.ByViewID(c.ID)
	soon := time.Now().Add(2 * time.Hour).UTC()
	if err := e.st.Update(site, func(m *store.Meta) error { m.ExpiresAt = &soon; return nil }); err != nil {
		t.Fatal(err)
	}

	if w := davReq(t, e, "PUT", "/dav/"+edit+"/new.html", c.EditPassword, strings.NewReader("hi")); w.Code != 201 {
		t.Fatalf("PUT: %d %s", w.Code, w.Body)
	}

	got, _ := e.st.ByViewID(c.ID)
	want := time.Now().Add(7 * 24 * time.Hour)
	if got.Meta.ExpiresAt == nil {
		t.Fatal("expiry cleared")
	}
	if d := got.Meta.ExpiresAt.Sub(want); d > time.Minute || d < -time.Minute {
		t.Fatalf("expiry = %v, want ~%v", got.Meta.ExpiresAt, want)
	}
}

func TestWebDAVUsesPerSiteTierByteQuota(t *testing.T) {
	// A tight per-site tier cap must be enforced even though it is far below
	// the instance-wide global (WebDAV previously checked only the global).
	ext.Register(&fakeProvider{enabled: true, owner: "acct-1", grant: ext.CreateGrant{MaxSiteBytes: 20}})
	defer ext.Reset()
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"webdav": "true"}, map[string]string{"index.html": "x"})
	edit := editIDFrom(t, c.EditURL)
	base := "/dav/" + edit + "/"

	if w := davReq(t, e, "PUT", base+"big.txt", c.EditPassword, strings.NewReader(strings.Repeat("a", 30))); w.Code != http.StatusInsufficientStorage {
		t.Fatalf("PUT over tier byte quota: %d %s", w.Code, w.Body)
	}
}

func TestWebDAVUsesPerSiteTierFileQuota(t *testing.T) {
	ext.Register(&fakeProvider{enabled: true, owner: "acct-1", grant: ext.CreateGrant{MaxFiles: 1}})
	defer ext.Reset()
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"webdav": "true"}, map[string]string{"index.html": "x"}) // already at the 1-file cap
	edit := editIDFrom(t, c.EditURL)
	base := "/dav/" + edit + "/"

	if w := davReq(t, e, "PUT", base+"second.txt", c.EditPassword, strings.NewReader("x")); w.Code != http.StatusInsufficientStorage {
		t.Fatalf("PUT over tier file quota: %d %s", w.Code, w.Body)
	}
}

func TestWebDAVRefusesAnonymousSiteWhenAccountsEnabled(t *testing.T) {
	// WebDAV authenticates with the edit password through its own path, so it
	// must enforce the same "no account, no API" rule the JSON API does —
	// otherwise it's a back door around the gate.
	ext.Register(&fakeProvider{enabled: true})
	defer ext.Reset()
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"webdav": "true"}, map[string]string{"index.html": "x"})
	edit := editIDFrom(t, c.EditURL)

	if w := davReq(t, e, "GET", "/dav/"+edit+"/index.html", c.EditPassword, nil); w.Code != 403 {
		t.Fatalf("anonymous site over webdav: %d %s", w.Code, w.Body)
	}
}

func TestWebDAVAllowsOwnedSiteWhenAccountsEnabled(t *testing.T) {
	ext.Register(&fakeProvider{enabled: true, owner: "acct-1"})
	defer ext.Reset()
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"webdav": "true"}, map[string]string{"index.html": "x"})
	edit := editIDFrom(t, c.EditURL)

	if w := davReq(t, e, "GET", "/dav/"+edit+"/index.html", c.EditPassword, nil); w.Code != 200 {
		t.Fatalf("owned site over webdav: %d %s", w.Code, w.Body)
	}
}

func TestWebDAVCommunityBuildStaysOpen(t *testing.T) {
	e := newEnv(t, nil) // no provider registered
	c := e.createSite(t, map[string]string{"webdav": "true"}, map[string]string{"index.html": "x"})
	edit := editIDFrom(t, c.EditURL)

	if w := davReq(t, e, "GET", "/dav/"+edit+"/index.html", c.EditPassword, nil); w.Code != 200 {
		t.Fatalf("community build over webdav: %d %s", w.Code, w.Body)
	}
}

// ---- pages & assets ----

func TestPages(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, nil)
	edit := editIDFrom(t, c.EditURL)

	w := e.public(t, httptest.NewRequest("GET", "/", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "landing") {
		t.Fatalf("landing: %d", w.Code)
	}
	if csp := w.Header().Get("Content-Security-Policy"); csp == "" {
		t.Error("missing CSP on landing")
	}
	w = e.public(t, httptest.NewRequest("GET", "/e/"+edit, nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "edit") {
		t.Fatalf("edit page: %d", w.Code)
	}
	w = e.public(t, httptest.NewRequest("GET", "/e/aaaaaaaaaaaaaaaaaaaaaaaaaa", nil))
	if w.Code != 404 {
		t.Fatalf("edit page unknown id: %d", w.Code)
	}
	w = e.public(t, httptest.NewRequest("GET", "/_sitebin/assets/static/app.css", nil))
	if w.Code != 200 {
		t.Fatalf("assets: %d", w.Code)
	}
	w = e.public(t, httptest.NewRequest("GET", "/_sitebin/assets/../../go.mod", nil))
	if w.Code == 200 {
		t.Fatalf("asset traversal: %d", w.Code)
	}
}

func TestEmbedScriptRoute(t *testing.T) {
	e := newEnv(t, nil)
	rr := e.public(t, httptest.NewRequest("GET", "/_sitebin/embed.js", nil))
	if rr.Code != 200 {
		t.Fatalf("status = %d", rr.Code)
	}
	if got := rr.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("ACAO = %q, want *", got)
	}
	if ct := rr.Header().Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Fatalf("content-type = %q", ct)
	}
}

// The embed loads the QR library from the directory it was loaded from, so
// the library sits beside /_sitebin/embed.js, public like it.
func TestQRScriptRoute(t *testing.T) {
	e := newEnv(t, nil)
	rr := e.public(t, httptest.NewRequest("GET", "/_sitebin/qrcode.min.js", nil))
	if rr.Code != 200 {
		t.Fatalf("status = %d", rr.Code)
	}
	if got := rr.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("ACAO = %q, want *", got)
	}
	if ct := rr.Header().Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Fatalf("content-type = %q", ct)
	}
	if got := rr.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("nosniff = %q", got)
	}
	if !strings.HasPrefix(rr.Body.String(), qrcodeHead) {
		t.Fatalf("body = %.80q, want the vendored QR library", rr.Body.String())
	}
}

// corsCreate posts a minimal create request with an Origin header and
// returns the recorder (no status assertion — CORS headers matter here).
func (e *env) corsCreate(t *testing.T, origin string) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", `form-data; name="files"; filename="index.html"`)
	p, _ := mw.CreatePart(h)
	p.Write([]byte("<html>hi</html>"))
	mw.Close()
	req := httptest.NewRequest("POST", "/api/sites", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	return e.public(t, req)
}

func TestCreateCORS(t *testing.T) {
	cases := []struct {
		name     string
		provider bool // register an embed-capable fake provider
		origins  string
		origin   string
		wantACAO string
	}{
		{"community ignores allowlist", false, "https://sitebin.io", "https://sitebin.io", ""},
		{"ee allowed origin", true, "https://sitebin.io", "https://sitebin.io", "https://sitebin.io"},
		{"ee allowed origin case-insensitive", true, "https://sitebin.io", "https://Sitebin.IO", "https://Sitebin.IO"},
		{"ee wildcard", true, "*", "https://anything.example", "https://anything.example"},
		{"ee disallowed origin", true, "https://sitebin.io", "https://evil.example", ""},
		{"no origin header", true, "*", "", ""},
		{"ee no allowlist", true, "", "https://sitebin.io", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.provider {
				ext.Register(&fakeProvider{embedOK: true})
				defer ext.Reset()
			}
			over := map[string]string{}
			if c.origins != "" {
				over["SITEBIN_EMBED_ORIGINS"] = c.origins
			}
			e := newEnv(t, over)
			rr := e.corsCreate(t, c.origin)
			if rr.Code != 201 {
				t.Fatalf("create: %d %s", rr.Code, rr.Body)
			}
			if got := rr.Header().Get("Access-Control-Allow-Origin"); got != c.wantACAO {
				t.Fatalf("ACAO = %q, want %q", got, c.wantACAO)
			}
			if c.wantACAO != "" && !strings.Contains(rr.Header().Get("Vary"), "Origin") {
				t.Fatalf("Vary = %q, want to contain Origin", rr.Header().Get("Vary"))
			}
		})
	}
}

func TestCreatePreflight(t *testing.T) {
	// EE + allowed origin → 204 with methods.
	ext.Register(&fakeProvider{embedOK: true})
	e := newEnv(t, map[string]string{"SITEBIN_EMBED_ORIGINS": "https://sitebin.io"})
	req := httptest.NewRequest("OPTIONS", "/api/sites", nil)
	req.Header.Set("Origin", "https://sitebin.io")
	rr := e.public(t, req)
	if rr.Code != 204 {
		t.Fatalf("preflight status = %d", rr.Code)
	}
	if m := rr.Header().Get("Access-Control-Allow-Methods"); !strings.Contains(m, "POST") {
		t.Fatalf("allow-methods = %q", m)
	}
	ext.Reset()

	// Community → gate closed.
	e2 := newEnv(t, map[string]string{"SITEBIN_EMBED_ORIGINS": "https://sitebin.io"})
	req2 := httptest.NewRequest("OPTIONS", "/api/sites", nil)
	req2.Header.Set("Origin", "https://sitebin.io")
	rr2 := e2.public(t, req2)
	if rr2.Code == 204 {
		t.Fatalf("community preflight should not succeed, got %d", rr2.Code)
	}
	if got := rr2.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("community ACAO = %q, want empty", got)
	}
}

func TestExpiryCapDefaultsExpiry(t *testing.T) {
	// A tier with max_expiry_days must not just cap chosen expiry — sites
	// created without an explicit expiry default to the cap (the hosted
	// "Drop" tier's 7-day lifetime).
	ext.Register(&fakeProvider{enabled: true, grant: ext.CreateGrant{MaxExpiryDays: 7}})
	defer ext.Reset()
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if site.Meta.ExpiresAt == nil {
		t.Fatal("capped-tier site should get a default expiry")
	}
	want := time.Now().Add(7 * 24 * time.Hour)
	if d := site.Meta.ExpiresAt.Sub(want); d > time.Minute || d < -time.Minute {
		t.Fatalf("default expiry = %v, want ~%v", site.Meta.ExpiresAt, want)
	}
}

func TestExpiryCapKeepsExplicitExpiry(t *testing.T) {
	ext.Register(&fakeProvider{enabled: true, grant: ext.CreateGrant{MaxExpiryDays: 7}})
	defer ext.Reset()
	e := newEnv(t, nil)
	exp := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
	c := e.createSite(t, map[string]string{"expires_at": exp}, map[string]string{"index.html": "x"})
	site, _ := e.st.ByViewID(c.ID)
	if site.Meta.ExpiresAt == nil || site.Meta.ExpiresAt.Sub(time.Now()) > 25*time.Hour {
		t.Fatalf("explicit expiry should win, got %v", site.Meta.ExpiresAt)
	}
}

func TestCappedExpiryCannotBeCleared(t *testing.T) {
	ext.Register(&fakeProvider{enabled: true, grant: ext.CreateGrant{MaxExpiryDays: 1}})
	defer ext.Reset()
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	edit := editIDFrom(t, c.EditURL)

	req := authed(httptest.NewRequest("PUT", "/api/sites/"+edit, strings.NewReader(`{"expires_at":null}`)), c.EditPassword)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if w := e.public(t, req); w.Code != 400 {
		t.Fatalf("clearing a capped expiry should be 400, got %d %s", w.Code, w.Body)
	}
	site, _ := e.st.ByViewID(c.ID)
	if site.Meta.ExpiresAt == nil {
		t.Fatal("expiry was cleared anyway")
	}
}

func TestCreateResponseFieldsOwnedCappedSite(t *testing.T) {
	// expiry_cap_days, expiry_renews and accounts_enabled drive every piece of
	// user-facing lifetime copy (claim ticket + edit page); pin them directly
	// on the create response instead of only verifying by hand.
	ext.Register(&fakeProvider{enabled: true, owner: "acct-1", grant: ext.CreateGrant{MaxExpiryDays: 7}})
	defer ext.Reset()
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})

	if c.ExpiryCapDays != 7 {
		t.Errorf("expiry_cap_days = %d, want 7", c.ExpiryCapDays)
	}
	if !c.ExpiryRenews {
		t.Error("expiry_renews = false, want true for an owned capped site")
	}
	if !c.AccountsEnabled {
		t.Error("accounts_enabled = false, want true")
	}
}

func TestCreateResponseFieldsAnonymousSite(t *testing.T) {
	ext.Register(&fakeProvider{enabled: true, grant: ext.CreateGrant{MaxExpiryDays: 1}})
	defer ext.Reset()
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})

	if c.ExpiryCapDays != 1 {
		t.Errorf("expiry_cap_days = %d, want 1", c.ExpiryCapDays)
	}
	if c.ExpiryRenews {
		t.Error("expiry_renews = true, want false for an anonymous site (it never renews)")
	}
	if !c.AccountsEnabled {
		t.Error("accounts_enabled = false, want true")
	}
}

func TestPayloadHidesWebDAVAndFTPForGatedAnonymousSite(t *testing.T) {
	// The edit page must not keep offering a WebDAV/FTP toggle and mount URL
	// that the protocol handlers themselves now refuse with 403 (see
	// gatedAnonymous in apigate.go). Enable both instance-wide and toggle
	// both on for the site so the only thing suppressing them is the gate.
	ext.Register(&fakeProvider{enabled: true})
	defer ext.Reset()
	e := newEnv(t, map[string]string{"SITEBIN_FTP_ENABLED": "true"})
	c := e.createSite(t, map[string]string{"webdav": "true", "ftp": "true"}, map[string]string{"index.html": "x"})

	if c.WebDAVAvailable {
		t.Error("webdav_available = true, want false for a gated anonymous site")
	}
	if c.FTPAvailable {
		t.Error("ftp_available = true, want false for a gated anonymous site")
	}
	if c.WebDAVURL != "" {
		t.Errorf("webdav_url = %q, want empty for a gated anonymous site", c.WebDAVURL)
	}
	if c.FTPURL != "" {
		t.Errorf("ftp_url = %q, want empty for a gated anonymous site", c.FTPURL)
	}
}

func TestPayloadShowsWebDAVAndFTPForOwnedSite(t *testing.T) {
	ext.Register(&fakeProvider{enabled: true, owner: "acct-1"})
	defer ext.Reset()
	e := newEnv(t, map[string]string{"SITEBIN_FTP_ENABLED": "true"})
	c := e.createSite(t, map[string]string{"webdav": "true", "ftp": "true"}, map[string]string{"index.html": "x"})

	if !c.WebDAVAvailable {
		t.Error("webdav_available = false, want true for an owned site")
	}
	if !c.FTPAvailable {
		t.Error("ftp_available = false, want true for an owned site")
	}
	if c.WebDAVURL == "" {
		t.Error("webdav_url missing for an owned site with webdav enabled")
	}
	if c.FTPURL == "" {
		t.Error("ftp_url missing for an owned site with ftp enabled")
	}
}

func TestPayloadShowsWebDAVAndFTPOnCommunityBuild(t *testing.T) {
	e := newEnv(t, map[string]string{"SITEBIN_FTP_ENABLED": "true"}) // no provider registered
	c := e.createSite(t, map[string]string{"webdav": "true", "ftp": "true"}, map[string]string{"index.html": "x"})

	if !c.WebDAVAvailable {
		t.Error("webdav_available = false, want true on the community build")
	}
	if !c.FTPAvailable {
		t.Error("ftp_available = false, want true on the community build")
	}
}

func TestAnonymousCappedExpiryCannotBeExtended(t *testing.T) {
	// A capped anonymous site must not be able to renew itself by repeatedly
	// pushing a new expiry that stays within the cap: that would turn a fixed
	// 24h drop into a permanently-alive site (one PUT per day).
	ext.Register(&fakeProvider{enabled: true, grant: ext.CreateGrant{MaxExpiryDays: 1}})
	defer ext.Reset()
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	edit := editIDFrom(t, c.EditURL)

	// wind the stored expiry back, as if most of the 24h window had elapsed
	site, _ := e.st.ByViewID(c.ID)
	soon := time.Now().Add(1 * time.Hour).UTC()
	if err := e.st.Update(site, func(m *store.Meta) error { m.ExpiresAt = &soon; return nil }); err != nil {
		t.Fatal(err)
	}

	// still inside the 1-day cap, but later than the current expiry
	extend := time.Now().Add(23 * time.Hour).UTC().Format(time.RFC3339)
	req := authed(httptest.NewRequest("PUT", "/api/sites/"+edit, strings.NewReader(`{"expires_at":"`+extend+`"}`)), c.EditPassword)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if w := e.public(t, req); w.Code != 400 {
		t.Fatalf("extending an anonymous capped expiry should be 400, got %d %s", w.Code, w.Body)
	}
	got, _ := e.st.ByViewID(c.ID)
	if got.Meta.ExpiresAt == nil || !got.Meta.ExpiresAt.Equal(soon) {
		t.Fatalf("expiry changed anyway: %v, want %v", got.Meta.ExpiresAt, soon)
	}
}

func TestAnonymousCappedExpiryCanBeShortened(t *testing.T) {
	ext.Register(&fakeProvider{enabled: true, grant: ext.CreateGrant{MaxExpiryDays: 1}})
	defer ext.Reset()
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	edit := editIDFrom(t, c.EditURL)

	shorten := time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)
	req := authed(httptest.NewRequest("PUT", "/api/sites/"+edit, strings.NewReader(`{"expires_at":"`+shorten+`"}`)), c.EditPassword)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if w := e.public(t, req); w.Code != 200 {
		t.Fatalf("shortening an anonymous capped expiry should be allowed, got %d %s", w.Code, w.Body)
	}
	got, _ := e.st.ByViewID(c.ID)
	want, _ := time.Parse(time.RFC3339, shorten)
	if got.Meta.ExpiresAt == nil || !got.Meta.ExpiresAt.Equal(want) {
		t.Fatalf("expiry not shortened: %v, want %v", got.Meta.ExpiresAt, want)
	}
}

func TestCommunityBuildExpiryCanBeExtended(t *testing.T) {
	// Regression: the anonymous-capped extend-guard must be gated on a
	// registered provider reporting AccountsEnabled(), exactly like
	// gatedAnonymous gates WebDAV/FTP. Without that gate, a community build
	// with SITEBIN_MAX_EXPIRY_DAYS set would misfire — OwnerAccountID is
	// empty on every site there (it's only ever stamped inside createSite's
	// `if gated` branch) — and freeze a site's expiry permanently on an
	// instance that has no concept of "sign in" at all.
	e := newEnv(t, map[string]string{"SITEBIN_MAX_EXPIRY_DAYS": "30"})
	c := e.createSite(t, nil, map[string]string{"index.html": "x"}) // no explicit expiry: stays nil, no per-site quota stamped
	edit := editIDFrom(t, c.EditURL)

	first := time.Now().Add(20 * 24 * time.Hour).UTC().Format(time.RFC3339)
	req := authed(httptest.NewRequest("PUT", "/api/sites/"+edit, strings.NewReader(`{"expires_at":"`+first+`"}`)), c.EditPassword)
	req.Header.Set("Content-Type", "application/json")
	if w := e.public(t, req); w.Code != 200 {
		t.Fatalf("first PUT: %d %s", w.Code, w.Body)
	}

	// "a week later": push the date further out, still inside the 30-day
	// instance-global cap. Must succeed on a community build.
	later := time.Now().Add(27 * 24 * time.Hour).UTC().Format(time.RFC3339)
	req = authed(httptest.NewRequest("PUT", "/api/sites/"+edit, strings.NewReader(`{"expires_at":"`+later+`"}`)), c.EditPassword)
	req.Header.Set("Content-Type", "application/json")
	if w := e.public(t, req); w.Code != 200 {
		t.Fatalf("moving expiry later on a community build should succeed, got %d %s", w.Code, w.Body)
	}
	site, _ := e.st.ByViewID(c.ID)
	want, _ := time.Parse(time.RFC3339, later)
	if site.Meta.ExpiresAt == nil || !site.Meta.ExpiresAt.Equal(want) {
		t.Fatalf("expiry not moved: %v, want %v", site.Meta.ExpiresAt, want)
	}
}

func TestUncappedExpiryCanBeCleared(t *testing.T) {
	e := newEnv(t, nil) // no provider: no cap stamped, no instance global
	c := e.createSite(t, map[string]string{"expires_at": time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339)}, map[string]string{"index.html": "x"})
	edit := editIDFrom(t, c.EditURL)

	req := authed(httptest.NewRequest("PUT", "/api/sites/"+edit, strings.NewReader(`{"expires_at":null}`)), c.EditPassword)
	req.Header.Set("Content-Type", "application/json")
	if w := e.public(t, req); w.Code != 200 {
		t.Fatalf("PUT: %d %s", w.Code, w.Body)
	}
	site, _ := e.st.ByViewID(c.ID)
	if site.Meta.ExpiresAt != nil {
		t.Fatalf("expiry not cleared: %v", site.Meta.ExpiresAt)
	}
}

func TestJsonCreationWithNullExpiryAppliesToCappedSites(t *testing.T) {
	// Regression test: JSON creation with explicit expires_at:null should not
	// be blocked by the tier cap. The null is a no-op; the default-lifetime
	// block immediately below applySettings stamps the cap.
	ext.Register(&fakeProvider{enabled: true, grant: ext.CreateGrant{MaxExpiryDays: 1}})
	defer ext.Reset()
	e := newEnv(t, nil)

	req := httptest.NewRequest("POST", "/api/sites", strings.NewReader(`{"expires_at":null}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	w := e.public(t, req)
	if w.Code != 201 {
		t.Fatalf("JSON create with expires_at:null should succeed for capped site: got %d %s", w.Code, w.Body)
	}

	var payload map[string]any
	if err := json.NewDecoder(w.Body).Decode(&payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	expiresAt := payload["expires_at"]
	if expiresAt == nil {
		t.Fatal("capped site created with null expiry should get the default lifetime")
	}
	// expires_at is serialized as an RFC3339 string in the JSON response
	expiresAtStr, ok := expiresAt.(string)
	if !ok {
		t.Fatalf("expires_at should be a string, got %T", expiresAt)
	}
	parsedTime, err := time.Parse(time.RFC3339, expiresAtStr)
	if err != nil {
		t.Fatalf("parse expires_at: %v", err)
	}
	want := time.Now().Add(24 * time.Hour)
	if d := parsedTime.Sub(want); d > time.Minute || d < -time.Minute {
		t.Fatalf("expiry = %v, want ~%v", parsedTime, want)
	}
}

func TestCreationStampMarksExpiryAsTierImposed(t *testing.T) {
	ext.Register(&fakeProvider{enabled: true, owner: "acct-1", grant: ext.CreateGrant{MaxExpiryDays: 7}})
	defer ext.Reset()
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})

	site, _ := e.st.ByViewID(c.ID)
	if site.Meta.ExpiresAt == nil {
		t.Fatal("no expiry stamped")
	}
	if !site.Meta.ExpiryFromTier {
		t.Fatal("the tier's default lifetime should be marked as tier-imposed")
	}
}

func TestExplicitExpiryIsNotTierImposed(t *testing.T) {
	ext.Register(&fakeProvider{enabled: true, owner: "acct-1", grant: ext.CreateGrant{MaxExpiryDays: 7}})
	defer ext.Reset()
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	edit := editIDFrom(t, c.EditURL)

	when := time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339)
	req := authed(httptest.NewRequest("PUT", "/api/sites/"+edit, strings.NewReader(`{"expires_at":"`+when+`"}`)), c.EditPassword)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if w := e.public(t, req); w.Code != 200 {
		t.Fatalf("PUT: %d %s", w.Code, w.Body)
	}
	site, _ := e.st.ByViewID(c.ID)
	if site.Meta.ExpiryFromTier {
		t.Fatal("a caller-chosen expiry must not be marked as tier-imposed")
	}

	// The site no longer renews, and the edit page's lifetime copy is driven
	// entirely by this flag — it has to say so.
	get := authed(httptest.NewRequest("GET", "/api/sites/"+edit, nil), c.EditPassword)
	w := e.public(t, get)
	if w.Code != 200 {
		t.Fatalf("GET: %d %s", w.Code, w.Body)
	}
	var payload struct {
		ExpiryRenews bool `json:"expiry_renews"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.ExpiryRenews {
		t.Error("expiry_renews = true after the owner chose a date, but uploads no longer move it")
	}
}

// TestSiteServiceApplyQuotaMapsTheGrant covers the join nothing else does. The
// ee tests assert on the grant handed to a fake SiteService; the store tests
// call store.ApplyQuota with a hand-built store.Quota. quotaFromGrant sits
// between them, on the shipping path, exercised by neither — so writing
// ExpiryDays: g.MaxFiles there would leave the whole suite green while every
// downgrade stamped a garbage lifetime. Each cap here is a distinct value, so
// no crossed field can pass.
func TestSiteServiceApplyQuotaMapsTheGrant(t *testing.T) {
	e := newEnv(t, nil) // community build: the new site has no caps and no expiry
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})

	domains := 3
	webdav := true
	err := e.api.SiteService().ApplyQuota(c.ID, ext.CreateGrant{
		OwnerAccountID:  "acct-1",
		MaxSiteBytes:    1 << 30,
		MaxFiles:        4242,
		MaxExpiryDays:   7,
		MaxCustomDomain: &domains,
		WebDAV:          &webdav,
	})
	if err != nil {
		t.Fatalf("ApplyQuota: %v", err)
	}

	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if site.Meta.QuotaBytes != 1<<30 || site.Meta.QuotaFiles != 4242 || site.Meta.QuotaExpiryDays != 7 {
		t.Errorf("caps mismatched: bytes=%d files=%d expiry_days=%d", site.Meta.QuotaBytes, site.Meta.QuotaFiles, site.Meta.QuotaExpiryDays)
	}
	if site.Meta.QuotaDomains == nil || *site.Meta.QuotaDomains != 3 {
		t.Errorf("QuotaDomains = %v, want 3", site.Meta.QuotaDomains)
	}
	if site.Meta.QuotaWebDAV == nil || !*site.Meta.QuotaWebDAV {
		t.Errorf("QuotaWebDAV = %v, want true", site.Meta.QuotaWebDAV)
	}
	// The site had no expiry, so this is a downgrade: it gets the 30-day grace,
	// NOT the tier's own 7-day cap.
	if site.Meta.ExpiresAt == nil {
		t.Fatal("downgrade did not stamp the grace expiry")
	}
	want := time.Now().Add(store.DowngradeGrace)
	if d := site.Meta.ExpiresAt.Sub(want); d > time.Minute || d < -time.Minute {
		t.Errorf("expiry = %v, want ~%v (the 30-day downgrade grace)", site.Meta.ExpiresAt, want)
	}
	if !site.Meta.ExpiryFromTier {
		t.Error("the grace expiry must be marked as tier-imposed, or a later upgrade will never lift it")
	}
	// and the dashboard can read that deadline back out of the same seam
	info, ok := e.api.SiteService().Info(c.ID)
	if !ok {
		t.Fatal("Info: site not found")
	}
	if info.ExpiresAt == nil || !info.ExpiresAt.Equal(*site.Meta.ExpiresAt) {
		t.Errorf("SiteInfo.ExpiresAt = %v, want %v — the dashboard cannot show a date it is not given", info.ExpiresAt, site.Meta.ExpiresAt)
	}
}

// TestSiteServiceApplyQuotaReportsAVanishedSite pins the answer this seam owes a
// caller holding a stale reference. The extension keeps its own ownership
// markers and nothing tells it when a site is deleted from the edit page or
// removed by the cleanup sweep, so restamping an id that no longer exists is
// routine, not exceptional. It has to arrive as ext.ErrSiteGone ("your
// reference is stale, drop it"): as an ordinary error it blocks the owning
// account's entire tier sync forever, and as the store's own ErrNotFound it
// drags a core error type across a seam whose whole point is that it does not.
func TestSiteServiceApplyQuotaReportsAVanishedSite(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.Delete(site); err != nil { // deleted anywhere but the dashboard
		t.Fatal(err)
	}

	err = e.api.SiteService().ApplyQuota(c.ID, ext.CreateGrant{OwnerAccountID: "acct-1", MaxExpiryDays: 7})
	if !errors.Is(err, ext.ErrSiteGone) {
		t.Fatalf("ApplyQuota for a deleted site = %v, want an error wrapping ext.ErrSiteGone", err)
	}
	if errors.Is(err, store.ErrNotFound) {
		t.Error("store.ErrNotFound leaked across the ext seam")
	}
	if !strings.Contains(err.Error(), c.ID) {
		t.Errorf("error does not name the site: %v", err)
	}
}

// TestSiteServiceAllEnumeratesTheInstance covers the admin console's only view
// of the instance. Info() answers about one site the caller already names; All
// is the only way anything on the far side of the seam learns a site exists at
// all, so an owner it drops or an anonymous site it skips is invisible to the
// operator rather than merely wrong.
func TestSiteServiceAllEnumeratesTheInstance(t *testing.T) {
	e := newEnv(t, nil)
	a := e.createSite(t, nil, map[string]string{"index.html": "x"})
	b := e.createSite(t, nil, map[string]string{"index.html": "y", "b.txt": "zz"})

	// give one of them an owner, the way AuthorizeCreate's grant would
	site, err := e.st.ByViewID(b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.Update(site, func(m *store.Meta) error {
		m.OwnerAccountID = "acct-7"
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	all, err := e.api.SiteService().All()
	if err != nil {
		t.Fatalf("All: %v", err)
	}
	byID := map[string]ext.SiteInfo{}
	for _, s := range all {
		byID[s.ViewID] = s
	}
	if len(byID) != 2 {
		t.Fatalf("All returned %d sites, want 2: %v", len(byID), all)
	}
	if got := byID[a.ID].Owner; got != "" {
		t.Errorf("anonymous site reported Owner %q, want empty", got)
	}
	if got := byID[b.ID].Owner; got != "acct-7" {
		t.Errorf("owned site reported Owner %q, want acct-7", got)
	}
	if byID[b.ID].Files != 2 {
		t.Errorf("Files = %d, want 2 — the console reports usage per site", byID[b.ID].Files)
	}
	if byID[b.ID].Entries < 2 {
		t.Errorf("Entries = %d, want the 2 files at least", byID[b.ID].Entries)
	}
	if byID[a.ID].ViewURL == "" {
		t.Error("ViewURL empty: the console links a site by it")
	}
}

// TestSiteServiceSetExpiry covers the admin console's write path. The
// ExpiryFromTier assertion is the one that matters: leaving the flag set would
// let the next sliding renewal move a date an operator deliberately chose.
func TestSiteServiceSetExpiry(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})

	// start from a tier-imposed expiry, as a capped tier would stamp
	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(48 * time.Hour)
	if err := e.st.Update(site, func(m *store.Meta) error {
		m.ExpiresAt = &old
		m.ExpiryFromTier = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	want := time.Now().Add(30 * 24 * time.Hour).Truncate(time.Second)
	if err := e.api.SiteService().SetExpiry(c.ID, &want); err != nil {
		t.Fatalf("SetExpiry: %v", err)
	}
	site, _ = e.st.ByViewID(c.ID)
	if site.Meta.ExpiresAt == nil || !site.Meta.ExpiresAt.Equal(want) {
		t.Fatalf("ExpiresAt = %v, want %v", site.Meta.ExpiresAt, want)
	}
	if site.Meta.ExpiryFromTier {
		t.Error("an operator's date must not stay marked tier-imposed, or renewal will overwrite it")
	}

	if err := e.api.SiteService().SetExpiry(c.ID, nil); err != nil {
		t.Fatalf("SetExpiry(nil): %v", err)
	}
	site, _ = e.st.ByViewID(c.ID)
	if site.Meta.ExpiresAt != nil {
		t.Errorf("ExpiresAt = %v, want cleared", site.Meta.ExpiresAt)
	}
}

func TestSiteServiceSetExpiryReportsAGoneSite(t *testing.T) {
	e := newEnv(t, nil)
	err := e.api.SiteService().SetExpiry("abcdefghijklmnopqrstuvwxyz", nil)
	if !errors.Is(err, ext.ErrSiteGone) {
		t.Fatalf("SetExpiry on a missing site = %v, want ErrSiteGone", err)
	}
}

// TestCommunityBuildSitesAreTrusted is the community-edition guard. No provider
// is registered there, so no grant exists; if the core defaulted to "untrusted"
// every self-hosted site would silently gain a CSP it never asked for.
func TestCommunityBuildSitesAreTrusted(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !e.st.Trusted(site) {
		t.Fatal("a community-build site must carry the trust marker, or the open-source edition hardens itself")
	}
}

// The marker is an internal file, not the user's. It must not appear in
// listings, ZIP downloads, or the file manager.
func TestTrustMarkerIsNotAUserFile(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	site, _ := e.st.ByViewID(c.ID)
	files, err := e.st.ListFiles(site)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.Contains(f.Path, store.TrustedMarker) {
			t.Fatalf("the trust marker leaked into ListFiles: %v", files)
		}
	}
}

func TestApplyQuotaFlipsTrustBothWays(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	site, _ := e.st.ByViewID(c.ID)

	if err := e.api.SiteService().ApplyQuota(c.ID, ext.CreateGrant{OwnerAccountID: "a", Trusted: false}); err != nil {
		t.Fatal(err)
	}
	if e.st.Trusted(site) {
		t.Error("a restamp onto an untrusted tier must remove the marker")
	}
	if err := e.api.SiteService().ApplyQuota(c.ID, ext.CreateGrant{OwnerAccountID: "a", Trusted: true}); err != nil {
		t.Fatal(err)
	}
	if !e.st.Trusted(site) {
		t.Error("a restamp onto a trusted tier must write the marker")
	}
}

// TestCSPReportRecordsTheDestination covers the abuse signal. The count is
// volume; the destination is the evidence.
func TestCSPReportRecordsTheDestination(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	site, _ := e.st.ByViewID(c.ID)

	body := `{"csp-report":{"blocked-uri":"https://api.emailjs.com/api/v1.0/email/send"}}`
	req := httptest.NewRequest("POST", "/_sitebin/csp-report", strings.NewReader(body))
	req.Host = c.ID + ".sitebin.example"
	if w := e.public(t, req); w.Code != http.StatusNoContent {
		t.Fatalf("report = %d, want 204", w.Code)
	}
	// The aggregator batches; force the pending batch out.
	e.api.csp.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	req2 := httptest.NewRequest("POST", "/_sitebin/csp-report", strings.NewReader(body))
	req2.Host = c.ID + ".sitebin.example"
	e.public(t, req2)

	st := e.st.Stats(site)
	if st.CSPViolations == 0 {
		t.Fatal("no violation recorded")
	}
	if len(st.CSPBlocked) == 0 || !strings.Contains(st.CSPBlocked[0], "emailjs.com") {
		t.Fatalf("blocked destination not recorded: %+v", st.CSPBlocked)
	}
}

func TestCSPReportIgnoresAnUnknownHost(t *testing.T) {
	e := newEnv(t, nil)
	req := httptest.NewRequest("POST", "/_sitebin/csp-report", strings.NewReader(`{"csp-report":{"blocked-uri":"https://evil"}}`))
	req.Host = "nosuchsite.sitebin.example"
	if w := e.public(t, req); w.Code != http.StatusNoContent {
		t.Fatalf("report for an unknown host = %d, want a quiet 204", w.Code)
	}
}

// The aggregator must bound what a hostile page can make it hold.
func TestCSPAggregatorCapsDistinctDestinations(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	site, _ := e.st.ByViewID(c.ID)

	agg := newCSPAggregator()
	for i := 0; i < store.MaxBlockedURIs*3; i++ {
		agg.add(site, fmt.Sprintf("https://evil-%d.example", i), "")
	}
	agg.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	due := agg.add(site, "https://one-more.example", "")
	if len(due) != 1 {
		t.Fatalf("expected one due batch, got %d", len(due))
	}
	if len(due[0].blocked) > store.MaxBlockedURIs {
		t.Errorf("kept %d distinct destinations, cap is %d", len(due[0].blocked), store.MaxBlockedURIs)
	}
	if due[0].count <= store.MaxBlockedURIs {
		t.Errorf("count = %d; volume must keep rising after the list is full", due[0].count)
	}
}

// A replace upload must not strip Sitebin's own markers. sitebin.io deploys
// itself with replace=true on every push; losing the trust marker there would
// harden the site — and break its own cross-origin embed — until the next sweep.
func TestReplaceUploadKeepsTheTrustMarker(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "one"})
	site, _ := e.st.ByViewID(c.ID)
	if !e.st.Trusted(site) {
		t.Fatal("precondition: community site should start trusted")
	}
	edit := editIDFrom(t, c.EditURL)
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", `form-data; name="files"; filename="index.html"`)
	part, _ := mw.CreatePart(h)
	part.Write([]byte("two"))
	mw.Close()
	req := authed(httptest.NewRequest("POST", "/api/sites/"+edit+"/files?replace=true", &buf), c.EditPassword)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if w := e.public(t, req); w.Code != 200 {
		t.Fatalf("replace upload: %d %s", w.Code, w.Body)
	}
	if !e.st.Trusted(site) {
		t.Fatal("a replace upload stripped the trust marker")
	}
}

const davLockInfo = `<?xml version="1.0" encoding="utf-8"?><D:lockinfo xmlns:D="DAV:"><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype><D:owner>e2e</D:owner></D:lockinfo>`

// Every WebDAV method that can name a path goes through one filesystem, and
// that filesystem applies the store's path rules. LOCK is the method that
// slipped: x/net/webdav creates a missing lock target with O_CREATE, and LOCK
// was not in the handler's list of methods to validate, so one request could
// write /.sitebin-trusted into the content root and switch the anti-phishing
// headers off for the site.
func TestWebDAVReservedNamesRefusedOnEveryMethod(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"webdav": "true"}, map[string]string{"index.html": "x"})
	edit := editIDFrom(t, c.EditURL)
	base := "/dav/" + edit + "/"
	site, _ := e.st.ByViewID(c.ID)
	// The community build marks every site trusted at creation; this test is
	// about whether DAV can put the marker there, so start without it.
	if err := e.st.SetTrusted(site, false); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		method, path string
		body         string
		dest         string
	}{
		{"LOCK", ".sitebin-trusted", davLockInfo, ""},
		{"LOCK", ".sitebin-spa", davLockInfo, ""},
		{"LOCK", "meta.json", davLockInfo, ""},
		{"LOCK", "_sitebin/x.html", davLockInfo, ""},
		{"PUT", ".sitebin-trusted", "x", ""},
		{"MKCOL", ".sitebin-dir", "", ""},
		{"MKCOL", "_raw", "", ""},
		{"COPY", "index.html", "", "http://sitebin.example" + base + ".sitebin-trusted"},
		{"MOVE", "index.html", "", "http://sitebin.example" + base + ".sitebin-trusted"},
	} {
		req := httptest.NewRequest(tc.method, base+tc.path, strings.NewReader(tc.body))
		req.SetBasicAuth("u", c.EditPassword)
		if tc.dest != "" {
			req.Header.Set("Destination", tc.dest)
		}
		w := e.public(t, req)
		if w.Code < 300 {
			t.Errorf("%s %s = %d, want a refusal", tc.method, tc.path, w.Code)
		}
		if _, err := os.Lstat(site.ContentDir() + "/" + strings.TrimSuffix(tc.path, "/x.html")); err == nil && tc.method != "COPY" && tc.method != "MOVE" {
			t.Errorf("%s %s created the path", tc.method, tc.path)
		}
	}
	if e.st.Trusted(site) {
		t.Fatal("the trust marker exists after the reserved-name requests")
	}
	if _, err := os.Lstat(site.ContentDir() + "/index.html"); err != nil {
		t.Fatal("MOVE to a reserved name took the source with it")
	}
	// The same LOCK on an ordinary missing path still works: clients lock
	// before they PUT a new file, and refusing that breaks every desktop
	// WebDAV client.
	req := httptest.NewRequest("LOCK", base+"new.txt", strings.NewReader(davLockInfo))
	req.SetBasicAuth("u", c.EditPassword)
	if w := e.public(t, req); w.Code != 201 && w.Code != 200 {
		t.Fatalf("LOCK on an ordinary new path = %d %s", w.Code, w.Body)
	}
}

// LOCK creates the target, so it is bound by the file-count cap like PUT is.
func TestWebDAVLockRespectsFileCountCap(t *testing.T) {
	e := newEnv(t, map[string]string{"SITEBIN_MAX_FILES": "1"})
	c := e.createSite(t, map[string]string{"webdav": "true"}, map[string]string{"index.html": "x"})
	edit := editIDFrom(t, c.EditURL)
	req := httptest.NewRequest("LOCK", "/dav/"+edit+"/second.txt", strings.NewReader(davLockInfo))
	req.SetBasicAuth("u", c.EditPassword)
	if w := e.public(t, req); w.Code < 300 {
		t.Fatalf("LOCK created a file past the cap: %d", w.Code)
	}
	site, _ := e.st.ByViewID(c.ID)
	if _, err := os.Lstat(site.ContentDir() + "/second.txt"); err == nil {
		t.Fatal("file created past the cap")
	}
}

// ---- custom-domain verification over the API ----

// apiVerifier is a DomainVerifier the test flips per domain.
type apiVerifier struct{ ok map[string]bool }

func (v *apiVerifier) Verify(_ context.Context, domain, _, _ string) (bool, error) {
	return v.ok[domain], nil
}

func TestAddDomainPendingUntilDNSProvesControl(t *testing.T) {
	ext.Register(&fakeProvider{domainsOK: true})
	defer ext.Reset()
	e := newEnv(t, nil)
	v := &apiVerifier{ok: map[string]bool{}}
	e.st.SetDomainVerifier(v, e.cfg.ViewDomain)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	edit := editIDFrom(t, c.EditURL)

	add := func() *httptest.ResponseRecorder {
		req := authed(httptest.NewRequest("POST", "/api/sites/"+edit+"/domains", strings.NewReader(`{"domain":"docs.customer.example"}`)), c.EditPassword)
		req.Header.Set("Content-Type", "application/json")
		return e.public(t, req)
	}
	w := add()
	if w.Code != 202 {
		t.Fatalf("add without proof = %d %s, want 202", w.Code, w.Body)
	}
	var out struct {
		CustomDomains  []string `json:"custom_domains"`
		PendingDomains []struct {
			Domain      string `json:"domain"`
			TXTName     string `json:"txt_name"`
			TXTValue    string `json:"txt_value"`
			CNAMETarget string `json:"cname_target"`
		} `json:"pending_domains"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.CustomDomains) != 0 {
		t.Errorf("attached without proof: %v", out.CustomDomains)
	}
	if len(out.PendingDomains) != 1 {
		t.Fatalf("pending_domains = %+v", out.PendingDomains)
	}
	p := out.PendingDomains[0]
	if p.Domain != "docs.customer.example" || p.TXTName != "_sitebin-challenge.docs.customer.example" ||
		!strings.HasPrefix(p.TXTValue, "sitebin-verify=") || p.CNAMETarget != c.ID+".sitebin.example" {
		t.Errorf("record instructions = %+v", p)
	}
	// Not indexed: no certificate, no serving.
	if iw := e.internal(t, httptest.NewRequest("GET", "/internal/tls-check?domain=docs.customer.example", nil)); iw.Code != 404 {
		t.Errorf("tls-check for a pending domain = %d, want 404", iw.Code)
	}
	if aw := e.internal(t, authzReq("docs.customer.example", "/", "")); aw.Code != 404 {
		t.Errorf("authz for a pending domain = %d, want 404", aw.Code)
	}
	// The record appears; asking again attaches it.
	v.ok["docs.customer.example"] = true
	if w := add(); w.Code != 200 {
		t.Fatalf("add with proof = %d %s", w.Code, w.Body)
	}
	if iw := e.internal(t, httptest.NewRequest("GET", "/internal/tls-check?domain=docs.customer.example", nil)); iw.Code != 200 {
		t.Errorf("tls-check after verification = %d", iw.Code)
	}
	// GET shows no pending domain any more.
	gw := e.public(t, authed(httptest.NewRequest("GET", "/api/sites/"+edit, nil), c.EditPassword))
	if strings.Contains(gw.Body.String(), `"pending_domains":[{`) {
		t.Errorf("a verified domain is still listed as pending: %s", gw.Body)
	}
}

// explainingVerifier never proves anything and says what it found.
type explainingVerifier struct{ found string }

func (v explainingVerifier) Verify(context.Context, string, string, string) (bool, error) {
	return false, nil
}

func (v explainingVerifier) Explain(context.Context, string, string, string) (bool, string, error) {
	return false, v.found, nil
}

// "Check now" answers with what the check found, not a bare "pending", and
// is rate-limited per claim so it cannot be used to hammer somebody's
// nameservers; another claim has its own budget.
func TestCheckNowSaysWhatItFoundAndIsRateLimited(t *testing.T) {
	ext.Register(&fakeProvider{domainsOK: true})
	defer ext.Reset()
	e := newEnv(t, nil)
	found := "no TXT record at _sitebin-challenge.docs.customer.example (answered by ns1.kunde-dns.test)"
	e.st.SetDomainVerifier(explainingVerifier{found}, e.cfg.ViewDomain)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	edit := editIDFrom(t, c.EditURL)
	post := func(d string) *httptest.ResponseRecorder {
		req := authed(httptest.NewRequest("POST", "/api/sites/"+edit+"/domains", strings.NewReader(`{"domain":"`+d+`"}`)), c.EditPassword)
		req.Header.Set("Content-Type", "application/json")
		return e.public(t, req)
	}

	w := post("docs.customer.example")
	if w.Code != 202 {
		t.Fatalf("add = %d %s", w.Code, w.Body)
	}
	var out struct {
		RecheckMinutes int `json:"domain_recheck_minutes"`
		PendingDomains []struct {
			Domain      string `json:"domain"`
			CheckedAt   string `json:"checked_at"`
			CheckResult string `json:"check_result"`
		} `json:"pending_domains"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.PendingDomains) != 1 || out.PendingDomains[0].CheckResult != found || out.PendingDomains[0].CheckedAt == "" {
		t.Errorf("pending_domains = %+v, want the check's finding and time", out.PendingDomains)
	}
	if out.RecheckMinutes != int(e.cfg.CleanupInterval.Minutes()) || out.RecheckMinutes == 0 {
		t.Errorf("domain_recheck_minutes = %d, want the sweep interval", out.RecheckMinutes)
	}

	for i := 0; i < 2; i++ {
		if w := post("docs.customer.example"); w.Code != 202 {
			t.Fatalf("check now #%d = %d %s", i+2, w.Code, w.Body)
		}
	}
	w = post("docs.customer.example")
	if w.Code != 429 || !strings.Contains(w.Body.String(), "minute") {
		t.Errorf("a fourth check within the minute = %d %s, want 429 saying when to try", w.Code, w.Body)
	}
	if w := post("other.customer.example"); w.Code != 202 {
		t.Errorf("another claim on the same site = %d %s, want its own budget", w.Code, w.Body)
	}
}

// ---- abuse reports: what is kept, for how long, and how many ----

// A report keeps only a truncated source address (/24, /48) and the
// cleanup sweep purges reports after 14 days: the reporter's IP is personal
// data, and the privacy page promises a fortnight.
func TestAbuseReportKeepsOnlyATruncatedSource(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	req := httptest.NewRequest("POST", "/api/report", strings.NewReader(`{"target":"`+c.ViewURL+`","reason":"spam"}`))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "203.0.113.77:4242"
	if w := e.public(t, req); w.Code != 202 {
		t.Fatalf("report: %d %s", w.Code, w.Body)
	}
	reports, _ := e.st.ListReports()
	if len(reports) != 1 {
		t.Fatalf("reports = %d", len(reports))
	}
	if reports[0].Source != "203.0.113.0/24" {
		t.Errorf("source = %q, want the /24, never the address", reports[0].Source)
	}
	raw, _ := os.ReadFile(e.reportFile(t))
	if strings.Contains(string(raw), "203.0.113.77") {
		t.Errorf("the full address is on disk: %s", raw)
	}
}

func (e *env) reportFile(t *testing.T) string {
	t.Helper()
	entries, err := os.ReadDir(e.cfg.DataDir + "/reports")
	if err != nil || len(entries) == 0 {
		t.Fatal("no report file")
	}
	return e.cfg.DataDir + "/reports/" + entries[0].Name()
}

// The same source reporting the same target twice in a day is one report.
func TestAbuseReportDeduplicatesPerSourceAndTarget(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	for i := 0; i < 3; i++ {
		req := httptest.NewRequest("POST", "/api/report", strings.NewReader(`{"target":"`+c.ViewURL+`","reason":"spam again"}`))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "203.0.113.5:1"
		if w := e.public(t, req); w.Code != 202 {
			t.Fatalf("report %d: %d", i, w.Code)
		}
	}
	if reports, _ := e.st.ListReports(); len(reports) != 1 {
		t.Fatalf("three identical reports were kept as %d", len(reports))
	}
}

// Beyond the global cap the oldest reports are evicted, so a distributed
// sender cannot fill the data volume one file at a time.
func TestAbuseReportsAreCapped(t *testing.T) {
	e := newEnv(t, nil)
	prev := store.MaxReports
	store.MaxReports = 200
	t.Cleanup(func() { store.MaxReports = prev })
	base := time.Now().Add(-time.Hour)
	for i := 0; i < store.MaxReports+5; i++ {
		e.st.AddReport(store.Report{Target: fmt.Sprintf("t%d", i), Reason: "x", Time: base.Add(time.Duration(i) * time.Second)})
	}
	reports, _ := e.st.ListReports()
	// eviction runs in 1% batches once the cap is reached
	if len(reports) > store.MaxReports || len(reports) < store.MaxReports-store.MaxReports/100-1 {
		t.Fatalf("reports = %d, want at most the cap %d and not far below it", len(reports), store.MaxReports)
	}
	if reports[len(reports)-1].Target == "t0" {
		t.Error("the oldest report survived the eviction")
	}
}

func TestSweepPurgesOldReports(t *testing.T) {
	e := newEnv(t, nil)
	e.st.AddReport(store.Report{Target: "old", Reason: "x", Time: time.Now().Add(-15 * 24 * time.Hour)})
	e.st.AddReport(store.Report{Target: "new", Reason: "x", Time: time.Now()})
	n, err := e.st.PurgeReports(time.Now().Add(-store.ReportRetention))
	if err != nil || n != 1 {
		t.Fatalf("PurgeReports = %d, %v", n, err)
	}
	reports, _ := e.st.ListReports()
	if len(reports) != 1 || reports[0].Target != "new" {
		t.Errorf("reports after purge = %+v", reports)
	}
}

// One source cannot flood the CSP endpoint, and the count of distinct
// sources is what tells a real phishing page from one reporter's script.
func TestCSPReportCountsDistinctSourcesAndLimitsEach(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	site, _ := e.st.ByViewID(c.ID)
	body := `{"csp-report":{"blocked-uri":"https://evil.example/collect"}}`
	send := func(ip string) int {
		req := httptest.NewRequest("POST", "/_sitebin/csp-report", strings.NewReader(body))
		req.Host = c.ID + ".sitebin.example"
		req.RemoteAddr = ip + ":1"
		return e.public(t, req).Code
	}
	// three distinct networks: sources are counted per /24, not per address
	for i := 0; i < 3; i++ {
		send("198.51.10" + string(rune('0'+i)) + ".7")
	}
	limited := false
	for i := 0; i < cspBurst+5; i++ {
		if send("203.0.113.9") == http.StatusTooManyRequests {
			limited = true
			break
		}
	}
	if !limited {
		t.Error("one source was never throttled")
	}
	e.api.csp.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	send("198.51.110.9")
	st := e.st.Stats(site)
	if st.CSPSources < 3 {
		t.Errorf("distinct sources = %d, want at least 3", st.CSPSources)
	}
}

// A second push to a site while one runs is a conflict, like a second
// replace, on every route that reaches the store's git write registry.
func TestStoreErrorGitBusyIsConflict(t *testing.T) {
	w := httptest.NewRecorder()
	storeError(w, fmt.Errorf("delete repository: %w", store.ErrGitBusy))
	if w.Code != 409 || !strings.Contains(w.Body.String(), store.ErrGitBusy.Error()) {
		t.Fatalf("ErrGitBusy = %d %s, want 409 with the reason", w.Code, w.Body.String())
	}
}
