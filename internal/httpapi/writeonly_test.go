package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/mcp"
	"github.com/ittrail/sitebin.io/internal/store"
)

// ---- a connection granted only sitebin:sites:write ----
//
// It may change a site and may not look at it. Everything these sites hold
// that such a caller has not been told carries the word "canary", so a test
// reads a whole answer — result, text and refusal alike — for one word.

const canary = "canary"

// writeOnlyProvider knows acct-1 by a write-only, a read-only and a full
// OAuth token and by an account API token. acct-1 owns every site made here.
func writeOnlyProvider() *fakeProvider {
	return &fakeProvider{
		enabled: true, owner: "acct-1", domainsOK: true, grant: ext.CreateGrant{Trusted: true},
		bearer: map[string]string{"jwt-wo": "acct-1", "jwt-ro": "acct-1", "jwt-rw": "acct-1", "sbp_tok": "acct-1"},
		scopes: map[string][]string{
			"jwt-wo": {"openid", mcp.ScopeWrite},
			"jwt-ro": {"openid", mcp.ScopeRead},
			"jwt-rw": {"openid", mcp.ScopeRead, mcp.ScopeWrite},
		},
		oauth: map[string]bool{"jwt-wo": true, "jwt-ro": true, "jwt-rw": true},
	}
}

func writeOnlyEnv(t *testing.T) *env {
	t.Helper()
	ext.Register(writeOnlyProvider())
	t.Cleanup(ext.Reset)
	e, _ := formsEnv(t, map[string]string{
		"SITEBIN_MCP_OAUTH_ISSUER":   testIssuer,
		"SITEBIN_FORMS_MAX_PER_SITE": "10",
	})
	return e
}

const canaryRecipient = "canary-recipient@example.com"

// canarySite is a file site of acct-1 with something to hide in every field
// a result can carry. It returns the site and the key of its form.
func canarySite(t *testing.T, e *env) (*store.Site, string) {
	t.Helper()
	site := e.ownedSite(t, "acct-1", map[string]string{
		"index.html":       "<a href='/canary-link.html'>x</a>",
		"canary-file.html": "<p>canary content</p>",
		store.ComposeFile:  "services: {app: {environment: {DB_PASSWORD: canary-secret}}}",
	}, "canary-main.example.com", "canary-www.example.com")
	if err := e.st.SetTrusted(site, true); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetDomainRedirect(site, "canary-www.example.com", "canary-main.example.com", 302); err != nil {
		t.Fatal(err)
	}
	exp := time.Date(2031, 5, 6, 7, 8, 9, 0, time.UTC)
	if err := e.st.Update(site, func(m *store.Meta) error {
		m.Name = "canary name"
		m.Tags = []string{"canary-tag"}
		m.CacheRules = []store.CacheRule{{Pattern: "canary-rule/*", Cache: "year"}}
		m.NotFoundPage = "canary-404.html"
		m.ViewPasswordProtected, m.ViewPasswordHash = true, "x"
		m.SPAFallback, m.WebDAVEnabled = true, true
		m.ExpiresAt = &exp
		m.DomainClaims = append(m.DomainClaims, store.DomainClaim{Domain: "canary-pending.example.com", Token: "canarytoken", RequestedAt: time.Now()})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f, err := e.st.AddForm(site, store.Form{Name: "canary form", Recipient: canaryRecipient, Captcha: true, Files: true, Redirect: "/canary-thanks.html"}, 10)
	if err != nil {
		t.Fatal(err)
	}
	return site, f.Key
}

// wholeAnswer is everything a tool call hands its client.
func wholeAnswer(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// writeCall is one call of a write tool on a site known by its edit id.
type writeCall struct {
	tool string
	args map[string]any
}

// writeToolCalls calls every write tool on one site, in an order in which all
// of them succeed; key names one of its forms. create_site is not among them:
// a new site is the caller's own from end to end.
func writeToolCalls(key string) []writeCall {
	return []writeCall{
		{"update_site", map[string]any{"settings": map[string]any{}}},
		{"update_site", map[string]any{"settings": map[string]any{"cache": "day"}}},
		{"write_files", map[string]any{"files": []any{map[string]any{"path": "own.html", "text": "own"}}}},
		{"add_domain", map[string]any{"domain": "own.example.com/docs"}},
		{"set_domain_redirect", map[string]any{"domain": "own.example.com", "to": "own.example.com/docs"}},
		{"set_domain_target", map[string]any{"domain": "own.example.com", "target": "app:3000"}},
		{"set_view_address", map[string]any{"mode": "off"}},
		{"remove_domain", map[string]any{"domain": "own.example.com"}},
		{"add_form", map[string]any{"form": map[string]any{"name": "Own", "recipient": "own@example.com"}}},
		{"update_form", map[string]any{"key": key, "form": map[string]any{"name": "Own"}}},
		{"resend_form_confirmation", map[string]any{"key": key}},
		{"remove_form", map[string]any{"key": key}},
		{"open_upload", map[string]any{}},
		{"delete_file", map[string]any{"path": "index.html"}},
		{"delete_file", map[string]any{"path": "own.html"}},
		{"delete_file", map[string]any{"path": store.ComposeFile}},
		// The File viewer opens a site's only file when the one named is not
		// there: a guess must not be answered with its name.
		{"update_site", map[string]any{"settings": map[string]any{"mode": "viewer", "entry_file": "no-such-file.pdf"}}},
		{"delete_site", map[string]any{}},
	}
}

// needEveryWriteTool fails for a write tool that calls leaves out.
func needEveryWriteTool(t *testing.T, tools []*sdk.Tool, calls []writeCall) {
	t.Helper()
	covered := map[string]bool{"create_site": true}
	for _, c := range calls {
		covered[c.tool] = true
	}
	for _, tool := range tools {
		if scope, _ := mcp.ToolScope(tool.Name); scope == mcp.ScopeWrite && !covered[tool.Name] {
			t.Errorf("write tool %q is not covered by this test", tool.Name)
		}
	}
}

// Every write tool, called by a connection that may not read, on a site it
// knows only by its edit id: the answer names nothing the site already held.
func TestWriteOnlyConnectionLearnsNothingFromAWriteTool(t *testing.T) {
	e := writeOnlyEnv(t)
	site, key := canarySite(t, e)
	if err := e.st.AddDomain(site, "own.example.com"); err != nil {
		t.Fatal(err)
	}
	calls := writeToolCalls(key)

	cs := mcpClient(t, e, bearerHeader("jwt-wo"))
	// Listing the tools first makes the client validate every result against
	// the output schema it just cached.
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	needEveryWriteTool(t, tools.Tools, calls)
	for _, c := range calls {
		c.args["edit_id"] = site.EditID
		res := mcpCall(t, cs, c.tool, c.args)
		if got := wholeAnswer(t, res); strings.Contains(got, canary) {
			t.Errorf("%s %v told a write-only connection about the site:\n%s", c.tool, c.args, got)
		}
		if res.IsError && c.tool != "set_domain_target" { // not a container site
			t.Errorf("%s: %s", c.tool, mcpText(res))
		}
	}
}

// The other direction: a connection granted only the read scope changes
// nothing, opens no upload, and reads no other account's site.
func TestReadOnlyConnectionChangesNothingAndStaysOnItsSites(t *testing.T) {
	e := writeOnlyEnv(t)
	site, key := canarySite(t, e)
	foreign := e.ownedSite(t, "acct-2", map[string]string{"canary-foreign.html": "canary"})
	fp, _ := ext.Get()
	fp.(*fakeProvider).owned = map[string][]string{"acct-1": {site.ViewID}}

	state := func() string {
		t.Helper()
		got, err := e.st.ByViewID(site.ViewID)
		if err != nil {
			t.Fatal(err)
		}
		files, err := e.st.ListFiles(got)
		if err != nil {
			t.Fatal(err)
		}
		all, err := e.st.AllSites()
		if err != nil {
			t.Fatal(err)
		}
		return wholeAnswer(t, []any{got.Meta, files, len(all), len(e.api.uploads.m)})
	}
	before := state()

	args := map[string]map[string]any{
		"create_site":              {"files": []any{map[string]any{"path": "index.html", "text": "x"}}},
		"list_sites":               {},
		"get_site":                 {},
		"list_files":               {},
		"read_file":                {"path": "canary-file.html"},
		"download_site":            {},
		"list_forms":               {},
		"update_site":              {"settings": map[string]any{"name": "taken over", "view_password": ""}},
		"write_files":              {"files": []any{map[string]any{"path": "index.html", "text": "x"}}},
		"delete_file":              {"path": "index.html"},
		"delete_site":              {},
		"add_domain":               {"domain": "own.example.com"},
		"remove_domain":            {"domain": "canary-main.example.com"},
		"set_domain_redirect":      {"domain": "canary-www.example.com", "to": ""},
		"set_domain_target":        {"domain": "canary-main.example.com", "target": "app:3000"},
		"set_view_address":         {"mode": "off"},
		"open_upload":              {},
		"add_form":                 {"form": map[string]any{"name": "A", "recipient": "a@example.com"}},
		"update_form":              {"key": key, "form": map[string]any{"name": "B"}},
		"remove_form":              {"key": key},
		"resend_form_confirmation": {"key": key},
	}
	cs := mcpClient(t, e, bearerHeader("jwt-ro"))
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		a, ok := args[tool.Name]
		if !ok {
			t.Errorf("tool %q has no arguments in this test; add it", tool.Name)
			continue
		}
		perSite := tool.Name != "create_site" && tool.Name != "list_sites"
		if perSite {
			a["edit_id"] = site.EditID
		}
		if scope, _ := mcp.ToolScope(tool.Name); scope == mcp.ScopeWrite {
			if w := mcpRaw(t, e, toolCall(t, tool.Name, a), bearerHeader("jwt-ro")); w.Code != 403 {
				t.Errorf("%s with the read scope alone = %d, want 403 (%s)", tool.Name, w.Code, w.Body)
			}
			continue
		}
		if res := mcpCall(t, cs, tool.Name, a); res.IsError {
			t.Errorf("%s on its own site: %s", tool.Name, mcpText(res))
		} else if !perSite && strings.Contains(wholeAnswer(t, res), foreign.EditID) {
			t.Errorf("%s names another account's site: %s", tool.Name, mcpText(res))
		}
		if perSite {
			a["edit_id"] = foreign.EditID
			if res := mcpCall(t, cs, tool.Name, a); !res.IsError || strings.Contains(wholeAnswer(t, res), canary) {
				t.Errorf("%s on another account's site: %s", tool.Name, mcpText(res))
			}
		}
	}
	if after := state(); after != before {
		t.Errorf("a read-only connection changed something:\n%s\nbefore:\n%s", after, before)
	}
}

// An upload opened without the read scope suggests the same commands on every
// site: a container site never gets the one that would clear its volumes, and
// leaving it out there alone would say what the site is.
func TestWriteOnlyUploadExamplesDoNotNameTheMode(t *testing.T) {
	e := writeOnlyEnv(t)
	site, _ := canarySite(t, e)
	examples := func() string {
		res := mcpCall(t, mcpClient(t, e, bearerHeader("jwt-wo")), "open_upload", map[string]any{"edit_id": site.EditID})
		var up mcp.UploadResult
		if err := json.Unmarshal([]byte(wholeAnswer(t, res.StructuredContent)), &up); err != nil || len(up.Examples) == 0 {
			t.Fatalf("open_upload: %v %s", err, mcpText(res))
		}
		return strings.ReplaceAll(strings.Join(up.Examples, "\n"), up.Token, "TOKEN")
	}
	files := examples()
	if err := e.st.Update(site, func(m *store.Meta) error { m.Mode = store.ModeContainer; return nil }); err != nil {
		t.Fatal(err)
	}
	if app := examples(); app != files || strings.Contains(app, "replace=true") {
		t.Errorf("on a file site:\n%s\non a container site:\n%s", files, app)
	}
}

// A refusal is an answer too: the ones that name another domain or the app's
// ports must not.
func TestWriteOnlyConnectionLearnsNothingFromARefusal(t *testing.T) {
	ext.Register(containerProvider{fakeProvider: writeOnlyProvider(), rt: &fakeRuntime{}})
	t.Cleanup(ext.Reset)
	e := newEnv(t, oauthEnv())
	files := e.ownedSite(t, "acct-1", map[string]string{"index.html": "x"},
		"own.example.com", "own-target.example.com", "canary-main.example.com", "canary-www.example.com")
	for from, to := range map[string]string{"own.example.com": "canary-main.example.com", "canary-www.example.com": "own-target.example.com"} {
		if err := e.st.SetDomainRedirect(files, from, to, 0); err != nil {
			t.Fatal(err)
		}
	}
	app := e.ownedSite(t, "acct-1", nil, "own-app.example.com")
	if err := e.st.Update(app, func(m *store.Meta) error {
		m.Mode = store.ModeContainer
		m.Addresses = []store.Address{{Endpoint: "canaryapp:3000", Label: m.ID}, {Endpoint: "canaryapi:8080", Label: m.ID + "-api"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		name, tool string
		site       *store.Site
		args       map[string]any
	}{
		{"a target that redirects itself", "set_view_address", files, map[string]any{"mode": "redirect", "to": "own.example.com"}},
		{"a domain another one redirects to", "set_domain_redirect", files, map[string]any{"domain": "own-target.example.com", "to": "canary-main.example.com"}},
		{"a port the app does not have", "set_domain_target", app, map[string]any{"domain": "own-app.example.com", "target": "guess:1"}},
		{"a new domain for a port the app does not have", "add_domain", app, map[string]any{"domain": "own-two.example.com", "target": "guess:1"}},
		{"the address of a port the app does not have", "set_view_address", app, map[string]any{"mode": "off", "endpoint": "guess:1"}},
		{"its own address off with no domain serving", "set_view_address", app, map[string]any{"mode": "off"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.args["edit_id"] = c.site.EditID
			res := mcpCall(t, mcpClient(t, e, bearerHeader("jwt-wo")), c.tool, c.args)
			if !res.IsError {
				t.Fatalf("not refused: %s", mcpText(res))
			}
			got := mcpText(res)
			if c.args["to"] == "canary-main.example.com" {
				got = strings.ReplaceAll(got, "canary-main.example.com", "") // named by the caller
			}
			if strings.Contains(got, canary) || got == "" {
				t.Errorf("the refusal names the site's own things: %s", got)
			}
			// A connection that may read is told, as ever.
			full := mcpText(mcpCall(t, mcpClient(t, e, bearerHeader("jwt-rw")), c.tool, c.args))
			if !strings.Contains(full, canary) {
				t.Errorf("with both scopes the refusal lost its detail: %s", full)
			}
		})
	}
}

// uploadTokenThrough opens an upload token over MCP with the given bearer.
func uploadTokenThrough(t *testing.T, e *env, bearer, edit string) string {
	t.Helper()
	res := mcpCall(t, mcpClient(t, e, bearerHeader(bearer)), "open_upload", map[string]any{"edit_id": edit})
	if res.IsError {
		t.Fatalf("open_upload with %s: %s", bearer, mcpText(res))
	}
	tok, _ := res.StructuredContent.(map[string]any)["token"].(string)
	return tok
}

// The upload token a write-only connection opens writes, and reads nothing:
// neither the site's files and folders over WebDAV, nor by moving what is
// never served to where it is, nor through the upload's own answer.
func TestWriteOnlyUploadTokenCannotRead(t *testing.T) {
	e := writeOnlyEnv(t)
	site, _ := canarySite(t, e)
	tok := uploadTokenThrough(t, e, "jwt-wo", site.EditID)
	dav := "/dav/" + site.EditID + "/"

	for _, c := range []struct{ method, path, dest string }{
		{"GET", "canary-file.html", ""},
		{"HEAD", "canary-file.html", ""},
		{"POST", "canary-file.html", ""}, // the DAV library answers it like a GET
		{"GET", store.ComposeFile, ""},
		{"PROPFIND", "", ""},
		{"PROPFIND", "canary-file.html", ""},
		{"PROPPATCH", "canary-file.html", ""},
		{"OPTIONS", "canary-file.html", ""}, // its Allow header says whether the file exists
		{"LOCK", "canary-file.html", ""},
		{"COPY", store.ComposeFile, "own.txt"},
		{"MOVE", store.ComposeFile, "own.txt"},
	} {
		req := bearer(httptest.NewRequest(c.method, dav+c.path, nil), tok)
		if c.dest != "" {
			req.Header.Set("Destination", dav+c.dest)
		}
		w := e.public(t, req)
		if w.Code != 403 {
			t.Errorf("%s %s = %d, want 403 (%s)", c.method, c.path, w.Code, w.Body)
		}
		if strings.Contains(w.Body.String(), canary) || w.Header().Get("ETag") != "" || w.Header().Get("Allow") != "" {
			t.Errorf("%s %s answered with something of the site: %v %s", c.method, c.path, w.Header(), w.Body)
		}
	}
	if b, err := e.st.ReadContentFile(site, store.ComposeFile); err != nil || !strings.Contains(string(b), canary) {
		t.Errorf("the compose file was moved: %q %v", b, err)
	}
	if _, err := e.st.ReadContentFile(site, "own.txt"); err == nil {
		t.Error("the compose file was copied to a served name")
	}

	// What an upload needs still works.
	for _, c := range []struct {
		method, path, body string
		code               int
	}{
		{"MKCOL", "own", "", 201},
		{"PUT", "own/a.txt", "a", 201},
		{"PUT", "own/a.txt", "b", 201},
		{"DELETE", "own/a.txt", "", 204},
	} {
		w := e.public(t, bearer(httptest.NewRequest(c.method, dav+c.path, strings.NewReader(c.body)), tok))
		if w.Code != c.code {
			t.Errorf("%s %s = %d, want %d (%s)", c.method, c.path, w.Code, c.code, w.Body)
		}
	}
	for _, query := range []string{"", "?atomic=true", "?replace=true"} {
		req := uploadReq(t, site.EditID, "own.txt", "own")
		req.URL.RawQuery = strings.TrimPrefix(query, "?")
		w := e.public(t, bearer(req, tok))
		if w.Code != 200 {
			t.Fatalf("upload%s: %d %s", query, w.Code, w.Body)
		}
		if strings.Contains(w.Body.String(), canary) {
			t.Errorf("upload%s answered with the site: %s", query, w.Body)
		}
		var got map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got["view_url"] != e.cfg.ViewURL(site.ViewID) || got["uploaded"] != float64(1) {
			t.Errorf("upload%s = %v", query, got)
		}
		if b, err := e.st.ReadContentFile(site, "own.txt"); err != nil || string(b) != "own" {
			t.Errorf("upload%s: own.txt = %q %v", query, b, err)
		}
	}
}

// A token opened by a credential that may read keeps doing everything it did:
// both OAuth scopes, an account API token, the edit password.
func TestOtherUploadTokensStillRead(t *testing.T) {
	e := writeOnlyEnv(t)
	for name, open := range map[string]func(t *testing.T, site *store.Site) string{
		"both scopes":   func(t *testing.T, s *store.Site) string { return uploadTokenThrough(t, e, "jwt-rw", s.EditID) },
		"account token": func(t *testing.T, s *store.Site) string { return uploadTokenThrough(t, e, "sbp_tok", s.EditID) },
		"edit password": func(t *testing.T, s *store.Site) string { return e.uploadToken(t, s.ViewID) },
	} {
		t.Run(name, func(t *testing.T) {
			site, _ := canarySite(t, e)
			defer e.st.Delete(site)
			tok, dav := open(t, site), "/dav/"+site.EditID+"/"
			if w := e.public(t, bearer(httptest.NewRequest("GET", dav+"canary-file.html", nil), tok)); w.Code != 200 {
				t.Errorf("GET = %d %s", w.Code, w.Body)
			}
			if w := e.public(t, bearer(httptest.NewRequest("PROPFIND", dav, nil), tok)); w.Code != 207 || !strings.Contains(w.Body.String(), "canary-file.html") {
				t.Errorf("PROPFIND = %d %s", w.Code, w.Body)
			}
			req := bearer(httptest.NewRequest("COPY", dav+"canary-file.html", nil), tok)
			req.Header.Set("Destination", dav+"copy.html")
			if w := e.public(t, req); w.Code != 201 {
				t.Errorf("COPY = %d %s", w.Code, w.Body)
			}
			if w := e.public(t, bearer(uploadReq(t, site.EditID, "u.txt", "u"), tok)); w.Code != 200 || !strings.Contains(w.Body.String(), "canary name") {
				t.Errorf("upload = %d %s", w.Code, w.Body)
			}
		})
	}
}

// What a write-only connection does get: the outcome of its own call and what
// it sent, in the shape every client knows, with a note that says the rest was
// left out rather than empty.
func TestWriteOnlyConnectionSeesItsOwnOutcome(t *testing.T) {
	e := writeOnlyEnv(t)
	cs := mcpClient(t, e, bearerHeader("jwt-wo"))
	if _, err := cs.ListTools(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	call := func(t *testing.T, tool string, args map[string]any) mcp.SiteResult {
		t.Helper()
		res := mcpCall(t, cs, tool, args)
		if res.IsError {
			t.Fatalf("%s: %s", tool, mcpText(res))
		}
		var out mcp.SiteResult
		if err := json.Unmarshal([]byte(wholeAnswer(t, res.StructuredContent)), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	// A new site is the caller's own from end to end, password included.
	own := call(t, "create_site", map[string]any{
		"files":    []any{map[string]any{"path": "index.html", "text": "own"}},
		"settings": map[string]any{"name": "Mine"},
	})
	if own.EditID == "" || own.ViewURL == "" || own.EditPassword == "" || own.Name != "Mine" || len(own.Files) != 1 || own.Mode != store.ModeWebserver {
		t.Errorf("create_site = %+v", own)
	}

	site, key := canarySite(t, e)
	id := site.EditID
	noted := func(t *testing.T, r mcp.SiteResult) {
		t.Helper()
		if len(r.Warnings) == 0 || !strings.Contains(r.Warnings[0], mcp.ScopeRead) {
			t.Errorf("no note that the rest was left out: %v", r.Warnings)
		}
		if r.EditID != id || r.ViewURL != e.cfg.ViewURL(site.ViewID) {
			t.Errorf("addresses = %q %q", r.EditID, r.ViewURL)
		}
	}

	r := call(t, "update_site", map[string]any{"edit_id": id, "settings": map[string]any{"name": " New name ", "tags": []any{"b", "a"}, "spa_fallback": false}})
	noted(t, r)
	if r.Name != "New name" || strings.Join(r.Tags, ",") != "a,b" || r.Mode != "" || r.ViewProtected || r.ExpiresAt != nil {
		t.Errorf("update_site = %+v", r)
	}

	r = call(t, "write_files", map[string]any{"edit_id": id, "files": []any{
		map[string]any{"path": "./own/a.txt", "text": "abc"}, map[string]any{"path": "own/b.txt", "text": "de"}}})
	noted(t, r)
	if len(r.Files) != 2 || r.Files[0].Path != "own/a.txt" || r.FileCount != 2 || r.Bytes != 5 {
		t.Errorf("write_files = %+v", r)
	}

	r = call(t, "add_domain", map[string]any{"edit_id": id, "domain": "Own.Example.com"})
	noted(t, r)
	if strings.Join(r.CustomDomains, ",") != "own.example.com" || len(r.PendingDomains) != 0 {
		t.Errorf("add_domain = %+v", r)
	}
	r = call(t, "set_domain_redirect", map[string]any{"edit_id": id, "domain": "own.example.com", "to": "canary-main.example.com", "code": 307})
	noted(t, r)
	if len(r.DomainRedirects) != 1 || r.DomainRedirects[0] != (mcp.DomainRedirect{Domain: "own.example.com", To: "canary-main.example.com", Code: 307}) {
		t.Errorf("set_domain_redirect = %+v", r)
	}

	forms := func(t *testing.T, tool string, args map[string]any) mcp.FormsResult {
		t.Helper()
		res := mcpCall(t, cs, tool, args)
		if res.IsError {
			t.Fatalf("%s: %s", tool, mcpText(res))
		}
		var out mcp.FormsResult
		if err := json.Unmarshal([]byte(wholeAnswer(t, res.StructuredContent)), &out); err != nil {
			t.Fatal(err)
		}
		if len(out.Warnings) == 0 || !strings.Contains(out.Warnings[0], mcp.ScopeRead) {
			t.Errorf("%s: no note that the rest was left out: %v", tool, out.Warnings)
		}
		return out
	}
	f := forms(t, "add_form", map[string]any{"edit_id": id, "form": map[string]any{"name": "Own", "recipient": "own@example.com", "captcha": true}})
	if len(f.Forms) != 1 || f.Forms[0].Recipient != "own@example.com" || f.Forms[0].Status != "pending" || f.Forms[0].Key == "" ||
		!strings.Contains(f.Forms[0].Snippet, f.Forms[0].Key) {
		t.Errorf("add_form = %+v", f)
	}
	f = forms(t, "update_form", map[string]any{"edit_id": id, "key": key, "form": map[string]any{"name": "Renamed"}})
	if len(f.Forms) != 1 || f.Forms[0].Key != key || f.Forms[0].Name != "Renamed" || f.Forms[0].Status != "pending" || f.Forms[0].Recipient != "" {
		t.Errorf("update_form = %+v", f)
	}
	if f = forms(t, "remove_form", map[string]any{"edit_id": id, "key": key}); len(f.Forms) != 0 {
		t.Errorf("remove_form = %+v", f)
	}
}

// A pending domain is only useful with the record that proves it, and a
// domain that could not be claimed is the call's own outcome.
func TestWriteOnlyAddDomainNamesTheRecordToCreate(t *testing.T) {
	e := writeOnlyEnv(t)
	site, _ := canarySite(t, e)
	e.st.SetDomainVerifier(&apiVerifier{}, e.cfg.ViewDomain)
	res := mcpCall(t, mcpClient(t, e, bearerHeader("jwt-wo")), "add_domain", map[string]any{"edit_id": site.EditID, "domain": "own.example.com"})
	if res.IsError {
		t.Fatal(mcpText(res))
	}
	var r mcp.SiteResult
	if err := json.Unmarshal([]byte(wholeAnswer(t, res.StructuredContent)), &r); err != nil {
		t.Fatal(err)
	}
	if len(r.PendingDomains) != 1 || r.PendingDomains[0].Domain != "own.example.com" || r.PendingDomains[0].TXTValue == "" {
		t.Errorf("pending_domains = %+v", r.PendingDomains)
	}
	if !strings.Contains(strings.Join(r.Warnings, "\n"), "own.example.com is not verified yet") {
		t.Errorf("warnings = %v", r.Warnings)
	}
	if got := wholeAnswer(t, res); strings.Contains(got, canary) {
		t.Errorf("add_domain told about the site: %s", got)
	}
}

// The normal connections are untouched: both scopes, an account API token and
// the edit password read the whole site in every write tool's result.
func TestConnectionsThatMayReadKeepTheWholeResult(t *testing.T) {
	e := writeOnlyEnv(t)
	for name, h := range map[string]http.Header{"both scopes": bearerHeader("jwt-rw"), "account token": bearerHeader("sbp_tok")} {
		t.Run(name, func(t *testing.T) {
			site, key := canarySite(t, e)
			defer e.st.Delete(site)
			cs := mcpClient(t, e, h)
			res := mcpCall(t, cs, "update_site", map[string]any{"edit_id": site.EditID, "settings": map[string]any{}})
			var r mcp.SiteResult
			if err := json.Unmarshal([]byte(wholeAnswer(t, res.StructuredContent)), &r); err != nil || res.IsError {
				t.Fatalf("update_site: %v %s", err, mcpText(res))
			}
			if r.Name != "canary name" || len(r.Tags) != 1 || len(r.Files) != 3 || len(r.CustomDomains) != 2 || len(r.PendingDomains) != 1 ||
				len(r.DomainRedirects) != 1 || len(r.CacheRules) != 1 || r.ExpiresAt == nil || !r.ViewProtected || len(r.Warnings) != 0 {
				t.Errorf("update_site = %+v", r)
			}
			res = mcpCall(t, cs, "update_form", map[string]any{"edit_id": site.EditID, "key": key, "form": map[string]any{}})
			var f mcp.FormsResult
			if err := json.Unmarshal([]byte(wholeAnswer(t, res.StructuredContent)), &f); err != nil || res.IsError {
				t.Fatalf("update_form: %v %s", err, mcpText(res))
			}
			if len(f.Forms) != 1 || f.Forms[0].Recipient != canaryRecipient || f.Limit != 10 || f.Used != 1 || len(f.Warnings) != 0 {
				t.Errorf("update_form = %+v", f)
			}
		})
	}
}

// ---- the reason of a lock ----
//
// The abuse guard's reason names the file it matched, so to a caller that may
// not read the site a lock is only a lock.

const (
	lockedBriefly = "This site is locked by the operator"
	canaryReason  = "held for review: telegram-bot-api in canary-dir/secret-login.html"
	lockedInFull  = lockedBriefly + ": " + canaryReason
)

// lockWithCanary locks site from outside the server, as the CLI does: what
// the server holds in memory (upload tokens) is not told.
func lockWithCanary(t *testing.T, e *env, site *store.Site) {
	t.Helper()
	if _, err := e.st.SetLock(site, &store.SiteLock{At: time.Now(), By: store.LockByScanner, Reason: canaryReason}); err != nil {
		t.Fatal(err)
	}
}

// Once a site's confirmation mails of the day are spent, a connection that
// may not read gets the same refusal for the address a form already has as
// for any other, and naming it costs the same before. Others keep their free
// update.
func TestWriteOnlyConnectionCannotTestAFormsRecipient(t *testing.T) {
	e := writeOnlyEnv(t)
	update := func(t *testing.T, bearer string, site *store.Site, key, to string) *sdk.CallToolResult {
		t.Helper()
		return mcpCall(t, mcpClient(t, e, bearerHeader(bearer)), "update_form",
			map[string]any{"edit_id": site.EditID, "key": key, "form": map[string]any{"recipient": to}})
	}
	site, key := canarySite(t, e)
	spent := 0
	for e.api.forms.confirmSite.Allow(site.ViewID) {
		spent++
	}
	for _, to := range []string{canaryRecipient, "guess@example.com"} {
		if res := update(t, "jwt-wo", site, key, to); !res.IsError || mcpText(res) != errConfirmThrottled.Error() {
			t.Errorf("%s with the mails spent: error=%v %s, want the refusal", to, res.IsError, mcpText(res))
		}
	}
	for _, bearer := range []string{"jwt-rw", "sbp_tok"} {
		if res := update(t, bearer, site, key, canaryRecipient); res.IsError {
			t.Errorf("%s keeps the address: %s", bearer, mcpText(res))
		}
	}

	// With mails left it spends one, and changes nothing.
	if err := e.st.Delete(site); err != nil {
		t.Fatal(err)
	}
	site, key = canarySite(t, e)
	if res := update(t, "jwt-wo", site, key, canaryRecipient); res.IsError {
		t.Fatal(mcpText(res))
	}
	left := 0
	for e.api.forms.confirmSite.Allow(site.ViewID) {
		left++
	}
	if left != spent-1 {
		t.Errorf("%d of %d mails are left, want one less", left, spent)
	}
	got, err := e.st.ByViewID(site.ViewID)
	if err != nil {
		t.Fatal(err)
	}
	if f, _, _ := store.FindForm(got.Meta, key); !reflect.DeepEqual(f, site.Meta.Forms[0]) {
		t.Errorf("the form is %+v, it was %+v", f, site.Meta.Forms[0])
	}
}

// errorText is the message of a JSON refusal.
func errorText(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var got struct{ Error string }
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("%d %s: %v", w.Code, w.Body, err)
	}
	return got.Error
}

func TestWriteOnlyConnectionIsNotToldWhyASiteIsLocked(t *testing.T) {
	e := writeOnlyEnv(t)
	site, key := canarySite(t, e)
	if err := e.st.AddDomain(site, "own.example.com"); err != nil {
		t.Fatal(err)
	}
	lockWithCanary(t, e, site)
	calls := writeToolCalls(key)
	tools, err := mcpClient(t, e, bearerHeader("jwt-wo")).ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	needEveryWriteTool(t, tools.Tools, calls)
	for bearer, want := range map[string]string{"jwt-wo": lockedBriefly, "jwt-rw": lockedInFull, "sbp_tok": lockedInFull} {
		cs := mcpClient(t, e, bearerHeader(bearer))
		for _, c := range calls {
			c.args["edit_id"] = site.EditID
			res := mcpCall(t, cs, c.tool, c.args)
			if got := mcpText(res); !res.IsError || got != want {
				t.Errorf("%s with %s on a locked site: error=%v %q, want %q", c.tool, bearer, res.IsError, got, want)
			}
			if bearer == "jwt-wo" && strings.Contains(wholeAnswer(t, res), canary) {
				t.Errorf("%s told a write-only connection about the site: %s", c.tool, wholeAnswer(t, res))
			}
		}
	}
}

// Leaving container mode scans what the containers wrote, files the caller
// never sent: the hold must not name them to a caller that may not read.
func TestWriteOnlyConnectionIsNotToldWhatAnAppWrote(t *testing.T) {
	for bearer, want := range map[string]string{"jwt-wo": lockedBriefly, "jwt-rw": "data/canary-inbox/login.html", "sbp_tok": "data/canary-inbox/login.html"} {
		t.Run(bearer, func(t *testing.T) {
			ext.Register(containerProvider{fakeProvider: writeOnlyProvider(), rt: &fakeRuntime{}})
			t.Cleanup(ext.Reset)
			e := newEnv(t, oauthEnv())
			app := e.ownedSite(t, "acct-1", nil)
			if err := e.st.Update(app, func(m *store.Meta) error {
				m.Mode, m.Container = store.ModeContainer, &store.ContainerMeta{Enabled: true}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := e.st.SaveFile(app, "data/canary-inbox/login.html", strings.NewReader(kitHTML)); err != nil {
				t.Fatal(err)
			}
			res := mcpCall(t, mcpClient(t, e, bearerHeader(bearer)), "update_site",
				map[string]any{"edit_id": app.EditID, "settings": map[string]any{"mode": "webserver"}})
			if got, err := e.st.ByViewID(app.ViewID); err != nil || got.Meta.Locked == nil {
				t.Fatalf("the site was not held: %v %s", err, mcpText(res))
			}
			got := mcpText(res)
			if !res.IsError || !strings.Contains(got, want) || (bearer == "jwt-wo" && got != want) {
				t.Errorf("error=%v %q, want %q", res.IsError, got, want)
			}
		})
	}
}

// uploadSurfaces are the requests an upload token may make, on both of its
// surfaces: WebDAV and the files POST. name is the file they concern.
func uploadSurfaces(t *testing.T, edit, name, body string) map[string]*http.Request {
	t.Helper()
	out := map[string]*http.Request{"PUT": httptest.NewRequest("PUT", "/dav/"+edit+"/"+name, strings.NewReader(body))}
	for _, query := range []string{"", "atomic=true", "replace=true"} {
		req := uploadReq(t, edit, name, body)
		req.URL.RawQuery = query
		out["POST "+query] = req
	}
	return out
}

// A lock another process placed (the CLI) leaves the server's upload tokens
// alive: the next request of one meets the lock.
func TestWriteOnlyUploadTokenIsNotToldWhyASiteIsLocked(t *testing.T) {
	e := writeOnlyEnv(t)
	for name, c := range map[string]struct {
		open func(t *testing.T, s *store.Site) string
		want string
	}{
		"write only":    {func(t *testing.T, s *store.Site) string { return uploadTokenThrough(t, e, "jwt-wo", s.EditID) }, lockedBriefly},
		"both scopes":   {func(t *testing.T, s *store.Site) string { return uploadTokenThrough(t, e, "jwt-rw", s.EditID) }, lockedInFull},
		"account token": {func(t *testing.T, s *store.Site) string { return uploadTokenThrough(t, e, "sbp_tok", s.EditID) }, lockedInFull},
		"edit password": {func(t *testing.T, s *store.Site) string { return e.uploadToken(t, s.ViewID) }, lockedInFull},
	} {
		t.Run(name, func(t *testing.T) {
			site := e.ownedSite(t, "acct-1", map[string]string{"index.html": "x"})
			tok := c.open(t, site)
			lockWithCanary(t, e, site)
			reqs := uploadSurfaces(t, site.EditID, "own.txt", "own")
			reqs["MKCOL"] = httptest.NewRequest("MKCOL", "/dav/"+site.EditID+"/own", nil)
			reqs["DELETE"] = httptest.NewRequest("DELETE", "/dav/"+site.EditID+"/index.html", nil)
			for what, req := range reqs {
				if w := e.public(t, bearer(req, tok)); w.Code != 403 || errorText(t, w) != c.want {
					t.Errorf("%s = %d %s, want 403 %q", what, w.Code, w.Body, c.want)
				}
			}
		})
	}
}

// A write that is itself what the guard holds the site for: the same rule,
// whichever way the bytes came.
func TestWriteOnlyCallerIsNotToldTheReasonOfAHoldItsWritePlaced(t *testing.T) {
	const name = "canary-login.html"
	untrusted := func(t *testing.T) *env {
		fp := writeOnlyProvider()
		fp.grant.Trusted = false
		ext.Register(fp)
		t.Cleanup(ext.Reset)
		return newEnv(t, oauthEnv())
	}
	check := func(t *testing.T, e *env, site *store.Site, bearer, got string) {
		t.Helper()
		if s, err := e.st.ByViewID(site.ViewID); err != nil || s.Meta.Locked == nil {
			t.Fatalf("the site was not held: %v (answer %q)", err, got)
		}
		if bearer == "jwt-wo" && got != lockedBriefly {
			t.Errorf("answer = %q, want %q", got, lockedBriefly)
		}
		if bearer != "jwt-wo" && (!strings.HasPrefix(got, lockedBriefly+": held for review") || !strings.Contains(got, name)) {
			t.Errorf("answer = %q, want the reason", got)
		}
	}
	for _, b := range []string{"jwt-wo", "jwt-rw", "sbp_tok"} {
		for _, what := range []string{"PUT", "POST ", "POST atomic=true", "POST replace=true"} {
			t.Run(b+" "+what, func(t *testing.T) {
				e := untrusted(t)
				site := e.ownedSite(t, "acct-1", map[string]string{"index.html": "x"})
				tok := uploadTokenThrough(t, e, b, site.EditID)
				w := e.public(t, bearer(uploadSurfaces(t, site.EditID, name, kitHTML)[what], tok))
				if w.Code != 403 {
					t.Fatalf("%d %s, want 403", w.Code, w.Body)
				}
				check(t, e, site, b, errorText(t, w))
			})
		}
		for _, replace := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s write_files replace=%v", b, replace), func(t *testing.T) {
				e := untrusted(t)
				site := e.ownedSite(t, "acct-1", map[string]string{"index.html": "x"})
				res := mcpCall(t, mcpClient(t, e, bearerHeader(b)), "write_files", map[string]any{"edit_id": site.EditID, "replace": replace,
					"files": []any{map[string]any{"path": name, "text": kitHTML}}})
				if !res.IsError {
					t.Fatalf("not refused: %s", mcpText(res))
				}
				check(t, e, site, b, mcpText(res))
			})
		}
	}
}
