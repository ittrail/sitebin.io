//go:build ee

package ee

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/ee/account"
	"github.com/ittrail/sitebin.io/internal/config"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/httpapi"
	"github.com/ittrail/sitebin.io/internal/mcp"
	"github.com/ittrail/sitebin.io/internal/store"
)

// The scopes an issuer put into an access token decide what a write tool
// answers: signed tokens, the shipping provider and the shipping server.
func TestAccessTokenWithoutTheReadScopeIsNotShownTheSite(t *testing.T) {
	ti := newTestIssuer(t)
	p, _ := setupMCPOAuthInstance(t, ti, nil)
	ext.Reset()
	ext.Register(p)
	defer func() { ext.Reset(); ext.Register(newProvider()) }()
	acc, err := p.accounts.CreateOAuth(account.OIDCProv, testSubject, "agent-owner@example.com", true, "")
	if err != nil {
		t.Fatal(err)
	}

	st, err := store.New(t.TempDir(), "sitebin.example", 1<<20, 100)
	if err != nil {
		t.Fatal(err)
	}
	api, err := httpapi.New(config.Config{BaseDomain: "sitebin.example", HTTPOnly: true, MCPEnabled: true, MCPOAuthIssuer: ti.URL()},
		st, []byte("0123456789abcdef0123456789abcdef"), nil)
	if err != nil {
		t.Fatal(err)
	}
	site, _, err := st.Create()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Update(site, func(m *store.Meta) error {
		m.OwnerAccountID, m.Name = acc.ID, "canary-name"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveFile(site, "canary-file.html", strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}

	call := func(scope, tool, args string) *httptest.ResponseRecorder {
		tok := ti.sign(t, func(c map[string]any) { c["scope"] = scope }, nil)
		r := httptest.NewRequest("POST", "/mcp", strings.NewReader(
			`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+tool+`","arguments":`+args+`}}`))
		r.Host = "sitebin.example"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		r.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		api.Public().ServeHTTP(w, r)
		return w
	}
	const write = `","files":[{"path":"own.html","text":"own"}]}`
	args := `{"edit_id":"` + site.EditID + write

	w := call("openid email "+mcp.ScopeWrite, "write_files", args)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "own.html") {
		t.Fatalf("write_files with the write scope alone = %d %s", w.Code, w.Body)
	}
	if strings.Contains(w.Body.String(), "canary") {
		t.Errorf("a token without the read scope was shown the site: %s", w.Body)
	}
	if w := call("openid "+mcp.ScopeWrite, "get_site", `{"edit_id":"`+site.EditID+`"}`); w.Code != http.StatusForbidden {
		t.Errorf("get_site with the write scope alone = %d %s", w.Code, w.Body)
	}
	w = call(mcp.ScopeRead+" "+mcp.ScopeWrite, "write_files", args)
	for _, want := range []string{"canary-name", "canary-file.html", "own.html"} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("with both scopes the answer lacks %s: %d %s", want, w.Code, w.Body)
		}
	}
}
