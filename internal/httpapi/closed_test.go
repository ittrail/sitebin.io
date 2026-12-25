package httpapi

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

// closeSite is what the sweep leaves of a site whose own folder was closed
// (store.ReopenContent).
func closeSite(t *testing.T, e *env, viewID string) {
	t.Helper()
	site, err := e.st.ByViewID(viewID)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := e.st.UpdateObserved(site, func(m *store.Meta) error { m.Closed = &now; return nil }); err != nil {
		t.Fatal(err)
	}
}

// An agent that publishes hears that nobody sees the site, and what to do. A
// result for any other site carries no such field.
func TestMCPSaysThatASiteIsClosed(t *testing.T) {
	p := &fakeProvider{enabled: true, owner: "acct-1", bearer: map[string]string{"sbp_tok": "acct-1"}, owned: map[string][]string{}}
	ext.Register(p)
	defer ext.Reset()
	e := newEnv(t, nil)
	cs := mcpClient(t, e, http.Header{"Authorization": {"Bearer sbp_tok"}})
	closedID, _ := mcpCreate(t, cs, "a")
	openID, _ := mcpCreate(t, cs, "b")
	closed, _ := e.st.ByEditID(closedID)
	open, _ := e.st.ByEditID(openID)
	p.owned["acct-1"] = []string{closed.ViewID, open.ViewID}
	closeSite(t, e, closed.ViewID)

	check := func(what string, res *sdk.CallToolResult, want bool) {
		t.Helper()
		m, _ := res.StructuredContent.(map[string]any)
		if res.IsError || m == nil {
			t.Fatalf("%s: %s", what, mcpText(res))
		}
		if v, has := m["closed"]; has != want || want && v != true {
			t.Errorf("%s: closed = %v (there: %v), want it there: %v", what, v, has, want)
		}
		if slices.Contains(warningsOf(m), closedWarning) != want {
			t.Errorf("%s: warnings = %v", what, warningsOf(m))
		}
	}
	files := []any{map[string]any{"path": "new.html", "text": "new"}}
	for id, want := range map[string]bool{closedID: true, openID: false} {
		check("get_site", mcpCall(t, cs, "get_site", map[string]any{"edit_id": id}), want)
		check("write_files", mcpCall(t, cs, "write_files", map[string]any{"edit_id": id, "files": files}), want)
		check("update_site", mcpCall(t, cs, "update_site", map[string]any{"edit_id": id, "settings": map[string]any{"name": "n"}}), want)
	}
	res := mcpCall(t, cs, "list_sites", map[string]any{})
	m, _ := res.StructuredContent.(map[string]any)
	rows, _ := m["sites"].([]any)
	if len(rows) != 2 {
		t.Fatalf("list_sites: %s", mcpText(res))
	}
	for _, r := range rows {
		row := r.(map[string]any)
		if v, has := row["closed"]; has != (row["edit_id"] == closedID) || has && v != true {
			t.Errorf("list_sites row: %v", row)
		}
	}

	// A container site has no folder of its own that visitors would see.
	if err := e.st.UpdateObserved(closed, func(m *store.Meta) error { m.Mode = store.ModeContainer; return nil }); err != nil {
		t.Fatal(err)
	}
	check("get_site of a container site", mcpCall(t, cs, "get_site", map[string]any{"edit_id": closedID}), false)
}

// Visitors get nothing of a site that is closed, on no address and for no
// path, and no view is counted. Its owner reads and changes it as any other,
// and opens it with one setting.
func TestAClosedSiteIsShownToNobody(t *testing.T) {
	ext.Register(&fakeProvider{domainsOK: true})
	defer ext.Reset()
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "mine", "a.txt": "a"})
	edit := editIDFrom(t, c.EditURL)
	decode := func(w *httptest.ResponseRecorder) map[string]any {
		p := map[string]any{}
		decodeInto(t, w, &p)
		return p
	}
	put := func(body string) *httptest.ResponseRecorder {
		return e.public(t, authed(httptest.NewRequest("PUT", "/api/sites/"+edit, strings.NewReader(body)), c.EditPassword))
	}
	if w := e.public(t, authed(httptest.NewRequest("POST", "/api/sites/"+edit+"/domains", strings.NewReader(`{"domain":"www.example.org"}`)), c.EditPassword)); w.Code != 200 {
		t.Fatalf("add domain: %d %s", w.Code, w.Body)
	}
	closeSite(t, e, c.ID)
	visit := func(host, uri string) *httptest.ResponseRecorder {
		return openPage(t, e, host, uri, "", map[string]string{"Accept": "text/html"})
	}

	pathReq := httptest.NewRequest("GET", "/internal/authz", nil)
	pathReq.Header.Set("X-Sitebin-View", c.ID)
	pathReq.Header.Set("Accept", "text/html")
	for what, w := range map[string]*httptest.ResponseRecorder{
		"the start page":  visit(c.ID+".sitebin.example", "/"),
		"a file":          visit(c.ID+".sitebin.example", "/a.txt"),
		"a custom domain": visit("www.example.org", "/"),
		"the path view":   e.internal(t, pathReq),
	} {
		if w.Code != 403 || !strings.Contains(w.Body.String(), msgClosedTitle) {
			t.Errorf("%s: %d %s", what, w.Code, w.Body)
		}
	}
	site, _ := e.st.ByViewID(c.ID)
	if n := e.st.Stats(site).Views; n != 0 {
		t.Errorf("%d views counted", n)
	}

	w := e.public(t, authed(httptest.NewRequest("GET", "/api/sites/"+edit, nil), c.EditPassword))
	if p := decode(w); w.Code != 200 || p["closed"] != true {
		t.Errorf("the owner reads %d, closed = %v", w.Code, p["closed"])
	}
	if w := put(`{"closed":true}`); w.Code != 400 {
		t.Errorf("closed: true = %d %s", w.Code, w.Body)
	}
	if w := put(`{"name":"other"}`); w.Code != 200 || decode(w)["closed"] != true {
		t.Errorf("another setting opened the site: %d %s", w.Code, w.Body)
	}
	if w := put(`{"closed":false}`); w.Code != 200 || decode(w)["closed"] != false {
		t.Errorf("opening it: %d %s", w.Code, w.Body)
	}
	if w := visit(c.ID+".sitebin.example", "/"); w.Code != 200 {
		t.Errorf("opened, but visitors get %d", w.Code)
	}
	if n := e.st.Stats(site).Views; n != 1 {
		t.Errorf("%d views counted of the open site, want 1", n)
	}
}

// A container site shows what its app answers, whatever becomes of its files:
// the folder never decided that. A lock comes before the closing.
func TestClosedAndTheOtherReasons(t *testing.T) {
	withContainers(t, &fakeRuntime{})
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"mode": "container"}, nil)
	running(t, e, c.ID, ext.ContainerService{Name: "app", Host: serviceHost(c.ID, "app"), Ports: []int{3000}})
	if err := e.api.SiteService().SyncContainerEndpoints(c.ID, []string{"app:3000"}); err != nil {
		t.Fatal(err)
	}
	closeSite(t, e, c.ID)
	if w := authzFor(t, e, c.ID+"."+e.cfg.ViewDomain, nil); w.Code != 200 || w.Header().Get(upstreamHeader) == "" {
		t.Errorf("a container site: %d %q", w.Code, w.Header().Get(upstreamHeader))
	}
	w := e.public(t, authed(httptest.NewRequest("GET", "/api/sites/"+editIDFrom(t, c.EditURL), nil), c.EditPassword))
	p := map[string]any{}
	if decodeInto(t, w, &p); p["closed"] != false {
		t.Errorf("its owner reads closed = %v", p["closed"])
	}
	f := e.createSite(t, nil, map[string]string{"index.html": "x"})
	closeSite(t, e, f.ID)
	lockSite(t, e, f.ID, "")
	assertSuspended(t, "a locked site", e.internal(t, authzReq(f.ID+".sitebin.example", "/", "")))
}
