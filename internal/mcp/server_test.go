package mcp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// fakeOps records what the tool handlers asked for and returns canned answers,
// so this package's tests never touch a filesystem or an account store.
type fakeOps struct {
	auth Auth

	gotAuth   Auth
	gotRef    SiteRef
	gotCreate CreateInput
	gotFiles  []DecodedFile
	gotPath   string
	gotDomain string
	gotTarget string
	// gotRedirect is "<domain or mode>→<to> <code>" as the redirect tools passed it.
	gotRedirect string
	gotForm     FormInput
	gotAction   string
	gotCode     string
	gotKey      string
	replace     bool
	calls       []string

	err      error
	site     *SiteResult
	formsRes *FormsResult
	list     []SiteSummary
	zip      []byte
	file     File
}

func (f *fakeOps) Authenticate(*http.Request) Auth { return f.auth }

func (f *fakeOps) note(name string, a Auth, ref SiteRef) {
	f.calls = append(f.calls, name)
	f.gotAuth = a
	f.gotRef = ref
}

func (f *fakeOps) result() *SiteResult {
	if f.site != nil {
		return f.site
	}
	return &SiteResult{ID: "abc", EditID: "e1", ViewURL: "https://abc.example.com", Files: []FileInfo{}}
}

func (f *fakeOps) CreateSite(_ context.Context, a Auth, in CreateInput) (*SiteResult, error) {
	f.note("create_site", a, SiteRef{})
	f.gotCreate = in
	return f.result(), f.err
}

func (f *fakeOps) ListSites(_ context.Context, a Auth) ([]SiteSummary, error) {
	f.note("list_sites", a, SiteRef{})
	return f.list, f.err
}

func (f *fakeOps) GetSite(_ context.Context, a Auth, ref SiteRef) (*SiteResult, error) {
	f.note("get_site", a, ref)
	return f.result(), f.err
}

func (f *fakeOps) UpdateSite(_ context.Context, a Auth, ref SiteRef, s Settings) (*SiteResult, error) {
	f.note("update_site", a, ref)
	f.gotCreate.Settings = s
	return f.result(), f.err
}

func (f *fakeOps) ListFiles(_ context.Context, a Auth, ref SiteRef) ([]FileInfo, error) {
	f.note("list_files", a, ref)
	return []FileInfo{{Path: "index.html", Bytes: 11}}, f.err
}

func (f *fakeOps) ReadFile(_ context.Context, a Auth, ref SiteRef, path string) (File, error) {
	f.note("read_file", a, ref)
	f.gotPath = path
	return f.file, f.err
}

func (f *fakeOps) WriteFiles(_ context.Context, a Auth, ref SiteRef, files []DecodedFile, replace bool) (*SiteResult, error) {
	f.note("write_files", a, ref)
	f.gotFiles, f.replace = files, replace
	return f.result(), f.err
}

func (f *fakeOps) DeleteFile(_ context.Context, a Auth, ref SiteRef, path string) (*SiteResult, error) {
	f.note("delete_file", a, ref)
	f.gotPath = path
	return f.result(), f.err
}

func (f *fakeOps) DeleteSite(_ context.Context, a Auth, ref SiteRef) error {
	f.note("delete_site", a, ref)
	return f.err
}

func (f *fakeOps) AddDomain(_ context.Context, a Auth, ref SiteRef, d, target string) (*SiteResult, error) {
	f.note("add_domain", a, ref)
	f.gotDomain = d
	f.gotTarget = target
	return f.result(), f.err
}

func (f *fakeOps) SetDomainTarget(_ context.Context, a Auth, ref SiteRef, d, target string) (*SiteResult, error) {
	f.note("set_domain_target", a, ref)
	f.gotDomain = d
	f.gotTarget = target
	return f.result(), f.err
}

func (f *fakeOps) RemoveDomain(_ context.Context, a Auth, ref SiteRef, d string) (*SiteResult, error) {
	f.note("remove_domain", a, ref)
	f.gotDomain = d
	return f.result(), f.err
}

func (f *fakeOps) SetDomainRedirect(_ context.Context, a Auth, ref SiteRef, d, to string, code int) (*SiteResult, error) {
	f.note("set_domain_redirect", a, ref)
	f.gotDomain = d
	f.gotRedirect = fmt.Sprintf("%s→%s %d", d, to, code)
	return f.result(), f.err
}

func (f *fakeOps) SetViewAddress(_ context.Context, a Auth, ref SiteRef, endpoint, mode, to string, code int) (*SiteResult, error) {
	f.note("set_view_address", a, ref)
	f.gotRedirect = fmt.Sprintf("%s→%s %d", mode, to, code)
	f.gotTarget = endpoint
	return f.result(), f.err
}

func (f *fakeOps) DownloadSite(_ context.Context, a Auth, ref SiteRef) ([]byte, error) {
	f.note("download_site", a, ref)
	return f.zip, f.err
}

func (f *fakeOps) forms() *FormsResult {
	if f.formsRes != nil {
		return f.formsRes
	}
	return &FormsResult{Enabled: true, Limit: 1, Forms: []FormResult{}}
}

func (f *fakeOps) ListForms(_ context.Context, a Auth, ref SiteRef) (*FormsResult, error) {
	f.note("list_forms", a, ref)
	return f.forms(), f.err
}

func (f *fakeOps) AddForm(_ context.Context, a Auth, ref SiteRef, in FormInput) (*FormsResult, error) {
	f.note("add_form", a, ref)
	f.gotForm = in
	return f.forms(), f.err
}

func (f *fakeOps) UpdateForm(_ context.Context, a Auth, ref SiteRef, key string, in FormInput) (*FormsResult, error) {
	f.note("update_form", a, ref)
	f.gotKey, f.gotForm = key, in
	return f.forms(), f.err
}

func (f *fakeOps) RemoveForm(_ context.Context, a Auth, ref SiteRef, key string) (*FormsResult, error) {
	f.note("remove_form", a, ref)
	f.gotKey = key
	return f.forms(), f.err
}

func (f *fakeOps) ResendFormConfirmation(_ context.Context, a Auth, ref SiteRef, key string) (*FormsResult, error) {
	f.note("resend_form_confirmation", a, ref)
	f.gotKey = key
	return f.forms(), f.err
}

func (f *fakeOps) ManageFormWebhook(_ context.Context, a Auth, ref SiteRef, key, action, code string) (*FormsResult, error) {
	f.note("manage_form_webhook", a, ref)
	f.gotKey, f.gotAction, f.gotCode = key, action, code
	return f.forms(), f.err
}

func (f *fakeOps) OpenUpload(_ context.Context, a Auth, ref SiteRef) (*UploadResult, error) {
	f.note("open_upload", a, ref)
	return &UploadResult{EditID: ref.EditID, Token: "sbu_test", UploadURL: "https://x.example/api/sites/e1/files", Examples: []string{}}, f.err
}

// connect starts the MCP handler over HTTP and returns a connected client
// session, exercising the real transport rather than calling handlers directly.
func connect(t *testing.T, ops Ops, header http.Header) *sdk.ClientSession {
	t.Helper()
	srv := httptest.NewServer(NewHandler(ops, Info{Name: "sitebin-test", Version: "test"}))
	t.Cleanup(srv.Close)

	c := sdk.NewClient(&sdk.Implementation{Name: "test-client", Version: "1"}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	cs, err := c.Connect(ctx, &sdk.StreamableClientTransport{
		Endpoint:             srv.URL,
		DisableStandaloneSSE: true, // the server is stateless: GET returns 405 by design
		HTTPClient:           &http.Client{Transport: headerTransport{header}},
	}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

type headerTransport struct{ h http.Header }

func (t headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	for k, vs := range t.h {
		for _, v := range vs {
			r.Header.Add(k, v)
		}
	}
	return http.DefaultTransport.RoundTrip(r)
}

func call(t *testing.T, cs *sdk.ClientSession, name string, args map[string]any) *sdk.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool(%s): %v", name, err)
	}
	return res
}

func resultText(res *sdk.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*sdk.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

// The catalog is the server's public contract. If a tool disappears or is
// renamed, every published connector configuration breaks, so the list is
// pinned rather than merely counted.
func TestToolCatalog(t *testing.T) {
	cs := connect(t, &fakeOps{}, nil)
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	want := map[string]bool{
		"create_site": true, "list_sites": true, "get_site": true, "update_site": true,
		"list_files": true, "read_file": true, "write_files": true, "delete_file": true,
		"delete_site": true, "add_domain": true, "remove_domain": true, "download_site": true,
		"set_domain_redirect": true, "set_view_address": true, "set_domain_target": true,
		"list_forms": true, "add_form": true, "update_form": true, "remove_form": true, "resend_form_confirmation": true,
		"manage_form_webhook": true,
		"open_upload":         true,
	}
	got := map[string]bool{}
	for _, tool := range res.Tools {
		got[tool.Name] = true
		if tool.Description == "" {
			t.Errorf("tool %q has no description; the model reads nothing else", tool.Name)
		}
		if tool.InputSchema == nil {
			t.Errorf("tool %q has no input schema", tool.Name)
		}
	}
	for name := range want {
		if !got[name] {
			t.Errorf("tool %q is missing from the catalog", name)
		}
	}
	for name := range got {
		if !want[name] {
			t.Errorf("unexpected tool %q — adding one is a contract change", name)
		}
	}
}

func TestInitializeReportsInstructions(t *testing.T) {
	cs := connect(t, &fakeOps{}, nil)
	res := cs.InitializeResult()
	if res.ServerInfo.Name != "sitebin-test" {
		t.Errorf("ServerInfo.Name = %q", res.ServerInfo.Name)
	}
	// The instructions are an agent's only briefing before its first call.
	for _, want := range []string{"edit_id", "edit_password", "account API token", "open_upload"} {
		if !strings.Contains(res.Instructions, want) {
			t.Errorf("instructions do not mention %q", want)
		}
	}
}

// Every handler closes over the Auth resolved from its own request. This is
// the property that keeps one caller's authority from reaching another's tool
// call, so it is asserted directly.
func TestHandlersReceiveTheRequestsAuth(t *testing.T) {
	ops := &fakeOps{auth: Auth{AccountID: "acct-7", AccountsEnabled: true}}
	cs := connect(t, ops, http.Header{"Authorization": {"Bearer sbp_x"}})
	call(t, cs, "get_site", map[string]any{"edit_id": "e1"})
	if ops.gotAuth.AccountID != "acct-7" || !ops.gotAuth.AccountsEnabled {
		t.Fatalf("handler saw auth %+v", ops.gotAuth)
	}
}

func TestCreateSiteDecodesFiles(t *testing.T) {
	ops := &fakeOps{}
	cs := connect(t, ops, nil)
	res := call(t, cs, "create_site", map[string]any{
		"files": []any{map[string]any{"path": "index.html", "text": "<h1>hi</h1>"}},
		"settings": map[string]any{
			"mode": "webserver",
		},
	})
	if res.IsError {
		t.Fatalf("unexpected error: %s", resultText(res))
	}
	if len(ops.gotCreate.Files) != 1 || string(ops.gotCreate.Files[0].Data) != "<h1>hi</h1>" {
		t.Fatalf("files not decoded: %+v", ops.gotCreate.Files)
	}
	if ops.gotCreate.Settings.Mode == nil || *ops.gotCreate.Settings.Mode != "webserver" {
		t.Fatalf("settings not passed: %+v", ops.gotCreate.Settings)
	}
	if !strings.Contains(resultText(res), "https://abc.example.com") {
		t.Errorf("result does not carry the view URL: %s", resultText(res))
	}
}

// A malformed file argument must be refused before Ops is called: create_site
// would otherwise have to create a site and roll it back.
func TestCreateSiteRejectsBadFilesBeforeCallingOps(t *testing.T) {
	ops := &fakeOps{}
	cs := connect(t, ops, nil)
	res := call(t, cs, "create_site", map[string]any{
		"files": []any{map[string]any{"path": "a.png", "base64": "not base64!!"}},
	})
	if !res.IsError {
		t.Fatal("expected a tool error")
	}
	if len(ops.calls) != 0 {
		t.Fatalf("Ops was called anyway: %v", ops.calls)
	}
}

// The transport's body limit must sit above the content limit, or an
// over-sized call is rejected by the framing with a bare 413 and the caller
// never sees the message telling them which protocol to use instead. The SDK
// defaults that limit BELOW our content cap, so this is a real trap and not a
// hypothetical one.
func TestOversizedCallGetsTheHelpfulError(t *testing.T) {
	ops := &fakeOps{}
	cs := connect(t, ops, nil)
	res := mcpCallRaw(t, cs, "write_files", map[string]any{
		"edit_id": "e1", "edit_password": "pw",
		"files": []any{map[string]any{
			"path": "big.txt",
			"text": strings.Repeat("x", MaxContentBytes+1),
		}},
	})
	if res == nil {
		t.Fatal("the request was rejected by the transport, not by the content check")
	}
	if !res.IsError {
		t.Fatal("expected a refusal")
	}
	if !strings.Contains(resultText(res), "open_upload") {
		t.Errorf("the caller was not told what to do instead: %s", resultText(res))
	}
	if len(ops.calls) != 0 {
		t.Errorf("Ops was reached with an over-sized call: %v", ops.calls)
	}
}

// mcpCallRaw is call() without the fatal: it returns nil when the transport
// itself refused the request, which is exactly what the test above must be
// able to tell apart from a tool-level refusal.
func mcpCallRaw(t *testing.T, cs *sdk.ClientSession, name string, args map[string]any) *sdk.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Logf("transport refused the call: %v", err)
		return nil
	}
	return res
}

func TestWriteFilesPassesReplace(t *testing.T) {
	ops := &fakeOps{}
	cs := connect(t, ops, nil)
	call(t, cs, "write_files", map[string]any{
		"edit_id":       "e1",
		"edit_password": "pw",
		"replace":       true,
		"files":         []any{map[string]any{"path": "a.txt", "text": "x"}},
	})
	if !ops.replace {
		t.Error("replace was not passed through")
	}
	if ops.gotRef.EditID != "e1" || ops.gotRef.EditPassword != "pw" {
		t.Errorf("ref = %+v", ops.gotRef)
	}
}

// Writing nothing without replace is a mistake, not an empty operation.
// Writing nothing WITH replace is how you empty a site, and must be allowed.
func TestWriteFilesEmpty(t *testing.T) {
	ops := &fakeOps{}
	cs := connect(t, ops, nil)

	res := call(t, cs, "write_files", map[string]any{"edit_id": "e1", "files": []any{}})
	if !res.IsError {
		t.Error("write_files with no files and no replace should be refused")
	}

	res = call(t, cs, "write_files", map[string]any{"edit_id": "e1", "files": []any{}, "replace": true})
	if res.IsError {
		t.Errorf("write_files with replace and no files empties the site: %s", resultText(res))
	}
}

// An Ops error reaches the agent as a tool error carrying the message verbatim
// — the message is the only thing it can act on.
func TestOpsErrorBecomesToolError(t *testing.T) {
	ops := &fakeOps{err: errors.New("sign in to create sites from the API: https://example.com/account")}
	cs := connect(t, ops, nil)
	res := call(t, cs, "create_site", map[string]any{"files": []any{}})
	if !res.IsError {
		t.Fatal("expected IsError")
	}
	if !strings.Contains(resultText(res), "https://example.com/account") {
		t.Errorf("the upgrade hint was lost: %s", resultText(res))
	}
}

func TestDeleteSiteReportsStatus(t *testing.T) {
	ops := &fakeOps{}
	cs := connect(t, ops, nil)
	res := call(t, cs, "delete_site", map[string]any{"edit_id": "e9", "edit_password": "pw"})
	if res.IsError {
		t.Fatalf("unexpected error: %s", resultText(res))
	}
	if !strings.Contains(resultText(res), "deleted") {
		t.Errorf("result = %s", resultText(res))
	}
}

func TestDownloadSiteReturnsBlobResource(t *testing.T) {
	ops := &fakeOps{zip: []byte("PK\x03\x04zip")}
	cs := connect(t, ops, nil)
	res := call(t, cs, "download_site", map[string]any{"edit_id": "e1", "edit_password": "pw"})
	if res.IsError {
		t.Fatalf("unexpected error: %s", resultText(res))
	}
	if len(res.Content) != 1 {
		t.Fatalf("content = %+v", res.Content)
	}
	er, ok := res.Content[0].(*sdk.EmbeddedResource)
	if !ok {
		t.Fatalf("content is %T, want an embedded resource", res.Content[0])
	}
	if er.Resource.MIMEType != "application/zip" || string(er.Resource.Blob) != "PK\x03\x04zip" {
		t.Errorf("resource = %+v", er.Resource)
	}
}

func TestPathAndDomainArgumentsReachOps(t *testing.T) {
	ops := &fakeOps{file: File{Path: "index.html", Text: "hi"}}
	cs := connect(t, ops, nil)

	call(t, cs, "read_file", map[string]any{"edit_id": "e1", "edit_password": "p", "path": "assets/app.js"})
	if ops.gotPath != "assets/app.js" {
		t.Errorf("path = %q", ops.gotPath)
	}
	call(t, cs, "add_domain", map[string]any{"edit_id": "e1", "edit_password": "p", "domain": "docs.example.com"})
	if ops.gotDomain != "docs.example.com" {
		t.Errorf("domain = %q", ops.gotDomain)
	}
	call(t, cs, "set_domain_redirect", map[string]any{"edit_id": "e1", "edit_password": "p", "domain": "example.de", "to": "example.at", "code": 308})
	if ops.gotRedirect != "example.de→example.at 308" {
		t.Errorf("set_domain_redirect passed %q", ops.gotRedirect)
	}
	call(t, cs, "set_view_address", map[string]any{"edit_id": "e1", "edit_password": "p", "mode": "off"})
	if ops.gotRedirect != "off→ 0" || ops.gotTarget != "" {
		t.Errorf("set_view_address passed %q, endpoint %q", ops.gotRedirect, ops.gotTarget)
	}
	call(t, cs, "set_view_address", map[string]any{"edit_id": "e1", "edit_password": "p", "mode": "off", "endpoint": "api:8080"})
	if ops.gotTarget != "api:8080" {
		t.Errorf("set_view_address passed endpoint %q", ops.gotTarget)
	}
	call(t, cs, "add_domain", map[string]any{"edit_id": "e1", "edit_password": "p", "domain": "api.example.com", "target": "api:8080"})
	if ops.gotDomain != "api.example.com" || ops.gotTarget != "api:8080" {
		t.Errorf("add_domain passed %q → %q", ops.gotDomain, ops.gotTarget)
	}
	call(t, cs, "set_domain_target", map[string]any{"edit_id": "e1", "edit_password": "p", "domain": "api.example.com", "target": "app:3000"})
	if ops.gotDomain != "api.example.com" || ops.gotTarget != "app:3000" {
		t.Errorf("set_domain_target passed %q → %q", ops.gotDomain, ops.gotTarget)
	}
}

func TestListSitesReturnsRowsWithEditIDs(t *testing.T) {
	ops := &fakeOps{list: []SiteSummary{
		{ID: "abc", EditID: "e-abc", ViewURL: "https://abc.example.com", Origin: "mcp"},
	}}
	cs := connect(t, ops, http.Header{"Authorization": {"Bearer sbp_x"}})
	res := call(t, cs, "list_sites", map[string]any{})
	if res.IsError {
		t.Fatalf("unexpected error: %s", resultText(res))
	}
	// An agent that cannot get from "my sites" to an edit id has to ask a
	// human for a password it should never need.
	if !strings.Contains(resultText(res), "e-abc") {
		t.Errorf("listing has no edit id: %s", resultText(res))
	}
}

// ---- scopes ----

// Empty scopes mean unrestricted. That is what an account API token has always
// granted and what the community build has, so the scope check must be a pure
// addition: if this breaks, every existing caller breaks with it.
func TestNoScopesMeansUnrestricted(t *testing.T) {
	ops := &fakeOps{auth: Auth{}}
	cs := connect(t, ops, nil)
	for _, tool := range []string{"get_site", "create_site", "delete_site"} {
		res := call(t, cs, tool, map[string]any{"edit_id": "e1", "files": []any{}})
		if res.IsError && strings.Contains(resultText(res), "was not granted") {
			t.Errorf("%s refused a session with no scopes: %s", tool, resultText(res))
		}
	}
}

func TestReadScopeCannotWrite(t *testing.T) {
	ops := &fakeOps{auth: Auth{AccountID: "a1", AccountsEnabled: true, Scopes: []string{ScopeRead}}}
	cs := connect(t, ops, http.Header{"Authorization": {"Bearer x"}})

	res := call(t, cs, "get_site", map[string]any{"edit_id": "e1"})
	if res.IsError {
		t.Fatalf("read scope should allow get_site: %s", resultText(res))
	}

	res = call(t, cs, "delete_site", map[string]any{"edit_id": "e1"})
	if !res.IsError {
		t.Fatal("read scope must not allow delete_site")
	}
	// The message has to name both sides, or the agent cannot tell its user
	// which permission to approve.
	for _, want := range []string{ScopeWrite, ScopeRead} {
		if !strings.Contains(resultText(res), want) {
			t.Errorf("refusal does not mention %q: %s", want, resultText(res))
		}
	}
}

func TestWriteScopeCannotRead(t *testing.T) {
	ops := &fakeOps{auth: Auth{AccountID: "a1", AccountsEnabled: true, Scopes: []string{ScopeWrite}}}
	cs := connect(t, ops, http.Header{"Authorization": {"Bearer x"}})

	if res := call(t, cs, "create_site", map[string]any{"files": []any{}}); res.IsError {
		t.Fatalf("write scope should allow create_site: %s", resultText(res))
	}
	if res := call(t, cs, "list_files", map[string]any{"edit_id": "e1"}); !res.IsError {
		t.Error("write scope alone must not allow list_files")
	}
}

// A scope check that never reaches Ops is the point: a refused call must not
// touch the store.
func TestRefusedToolNeverReachesOps(t *testing.T) {
	ops := &fakeOps{auth: Auth{AccountID: "a1", AccountsEnabled: true, Scopes: []string{ScopeRead}}}
	cs := connect(t, ops, http.Header{"Authorization": {"Bearer x"}})
	call(t, cs, "write_files", map[string]any{
		"edit_id": "e1", "files": []any{map[string]any{"path": "a", "text": "x"}},
	})
	for _, c := range ops.calls {
		if c == "write_files" {
			t.Fatal("Ops was reached despite the missing scope")
		}
	}
}

// open_upload hands out a credential with write power — including WebDAV
// DELETE — so a read-only session must not be able to mint one. This is
// deliberately a separate, focused test rather than relying on
// TestEveryToolIsScoped: that test only checks that EXACTLY ONE scope
// refuses a tool, so it would keep passing even if open_upload were wired to
// ScopeRead instead of ScopeWrite — it would just count as "the read scope
// covers it" instead of catching the privilege escalation.
func TestOpenUploadNeedsWriteScope(t *testing.T) {
	ops := &fakeOps{auth: Auth{AccountID: "a1", AccountsEnabled: true, Scopes: []string{ScopeRead}}}
	cs := connect(t, ops, http.Header{"Authorization": {"Bearer x"}})
	res := call(t, cs, "open_upload", map[string]any{"edit_id": "e1"})
	if !res.IsError || !strings.Contains(resultText(res), "was not granted") {
		t.Fatalf("a read-only session opened an upload: %s", resultText(res))
	}
	for _, c := range ops.calls {
		if c == "open_upload" {
			t.Fatal("Ops was reached despite the missing scope")
		}
	}
}

// Every tool must be covered by exactly one of the two scopes. A tool added
// without a scope would be callable by any token, which is the failure this
// pins down.
func TestEveryToolIsScoped(t *testing.T) {
	readOps := &fakeOps{auth: Auth{AccountID: "a", AccountsEnabled: true, Scopes: []string{ScopeRead}}}
	writeOps := &fakeOps{auth: Auth{AccountID: "a", AccountsEnabled: true, Scopes: []string{ScopeWrite}}}
	readCS := connect(t, readOps, http.Header{"Authorization": {"Bearer x"}})
	writeCS := connect(t, writeOps, http.Header{"Authorization": {"Bearer x"}})

	tools, err := readCS.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Arguments have to match each tool's schema: an unknown property is
	// rejected by validation before the scope check ever runs, which would make
	// this test pass for the wrong reason.
	argsFor := map[string]map[string]any{
		"create_site":              {"files": []any{}},
		"list_sites":               {},
		"get_site":                 {"edit_id": "e1"},
		"update_site":              {"edit_id": "e1", "settings": map[string]any{}},
		"list_files":               {"edit_id": "e1"},
		"read_file":                {"edit_id": "e1", "path": "p"},
		"write_files":              {"edit_id": "e1", "files": []any{}, "replace": true},
		"delete_file":              {"edit_id": "e1", "path": "p"},
		"delete_site":              {"edit_id": "e1"},
		"add_domain":               {"edit_id": "e1", "domain": "d.example.com"},
		"remove_domain":            {"edit_id": "e1", "domain": "d.example.com"},
		"set_domain_redirect":      {"edit_id": "e1", "domain": "d.example.com", "to": "e.example.com"},
		"set_view_address":         {"edit_id": "e1", "mode": "off"},
		"set_domain_target":        {"edit_id": "e1", "domain": "d.example.com", "target": "app:3000"},
		"download_site":            {"edit_id": "e1"},
		"list_forms":               {"edit_id": "e1"},
		"add_form":                 {"edit_id": "e1", "form": map[string]any{"name": "A", "recipient": "a@example.com"}},
		"update_form":              {"edit_id": "e1", "key": "k1", "form": map[string]any{}},
		"remove_form":              {"edit_id": "e1", "key": "k1"},
		"resend_form_confirmation": {"edit_id": "e1", "key": "k1"},
		"manage_form_webhook":      {"edit_id": "e1", "key": "k1", "action": "test"},
		"open_upload":              {"edit_id": "e1"},
	}
	for _, tool := range tools.Tools {
		args, ok := argsFor[tool.Name]
		if !ok {
			t.Errorf("tool %q has no arguments in this test; add it", tool.Name)
			continue
		}
		r := call(t, readCS, tool.Name, args)
		w := call(t, writeCS, tool.Name, args)
		refusedByRead := r.IsError && strings.Contains(resultText(r), "was not granted")
		refusedByWrite := w.IsError && strings.Contains(resultText(w), "was not granted")
		if refusedByRead == refusedByWrite {
			t.Errorf("tool %q is not covered by exactly one scope (read refused=%v, write refused=%v)",
				tool.Name, refusedByRead, refusedByWrite)
		}
	}
}

func TestFormToolsPassTheirArguments(t *testing.T) {
	ops := &fakeOps{}
	cs := connect(t, ops, nil)
	res := call(t, cs, "add_form", map[string]any{"edit_id": "e1", "edit_password": "pw",
		"form": map[string]any{"name": "Contact", "recipient": "a@example.com", "captcha": true}})
	if res.IsError || ops.gotRef.EditID != "e1" || ops.gotForm.Name == nil || *ops.gotForm.Name != "Contact" ||
		ops.gotForm.Captcha == nil || !*ops.gotForm.Captcha || ops.gotForm.Files != nil {
		t.Fatalf("add_form passed %+v (%s)", ops.gotForm, resultText(res))
	}
	call(t, cs, "update_form", map[string]any{"edit_id": "e1", "key": "k9", "form": map[string]any{"recipient": "b@example.com"}})
	if ops.gotKey != "k9" || ops.gotForm.Recipient == nil || *ops.gotForm.Recipient != "b@example.com" || ops.gotForm.Name != nil {
		t.Fatalf("update_form passed key %q form %+v", ops.gotKey, ops.gotForm)
	}
	call(t, cs, "update_form", map[string]any{"edit_id": "e1", "key": "k9", "form": map[string]any{"webhook_url": ""}})
	if ops.gotForm.WebhookURL == nil || *ops.gotForm.WebhookURL != "" || ops.gotForm.Name != nil {
		t.Fatalf("update_form lost the empty webhook_url that removes it: %+v", ops.gotForm)
	}
	call(t, cs, "manage_form_webhook", map[string]any{"edit_id": "e1", "key": "k9", "action": "verify", "code": "ABCD-EFGH"})
	if ops.gotKey != "k9" || ops.gotAction != WebhookVerify || ops.gotCode != "ABCD-EFGH" {
		t.Fatalf("manage_form_webhook passed key %q action %q code %q", ops.gotKey, ops.gotAction, ops.gotCode)
	}
}

func TestOpenUploadReachesOps(t *testing.T) {
	ops := &fakeOps{}
	cs := connect(t, ops, nil)
	res := call(t, cs, "open_upload", map[string]any{"edit_id": "e1", "edit_password": "pw"})
	if res.IsError {
		t.Fatalf("open_upload: %s", resultText(res))
	}
	if ops.gotRef.EditID != "e1" || ops.gotRef.EditPassword != "pw" {
		t.Errorf("ref = %+v", ops.gotRef)
	}
	if !strings.Contains(resultText(res), "sbu_test") {
		t.Errorf("result does not carry the token: %s", resultText(res))
	}
}
