package httpapi

import (
	"net/http"
	"slices"
	"testing"

	"github.com/ittrail/sitebin.io/internal/ext"
)

// Who asks for an address decides what it may lean on: the owner's attaches
// through another site of the account on the host; an admin's, or one asked
// for with the edit password, waits for a record of its own.
func TestAddDomainLeansOnTheAccountForTheOwnerOnly(t *testing.T) {
	e := newEnv(t, nil)
	f := registerSharing(t, ext.CreateGrant{Trusted: true})
	v := &apiVerifier{ok: map[string]bool{"shop.example": true}}
	e.st.SetDomainVerifier(v, e.cfg.ViewDomain)
	if err := e.st.AddDomain(siteByEdit(t, e, ownedSite(t, e)), "shop.example"); err != nil {
		t.Fatal(err)
	}
	v.ok = nil // from here on no address has a record of its own
	edit, pw, viewID := sharedSite(t, e, f)

	attached := func(addr string) bool {
		site, err := e.st.ByViewID(viewID)
		if err != nil {
			t.Fatal(err)
		}
		return slices.Contains(site.Meta.CustomDomains, addr)
	}
	add := func(addr string) *http.Request {
		return bodyReq("POST", "/api/sites/"+edit+"/domains", map[string]string{"domain": addr})
	}
	for _, c := range []struct {
		who, addr string
		req       *http.Request
		code      int
	}{
		{"the edit password", "shop.example/password", authed(add("shop.example/password"), pw), 202},
		{"an admin", "shop.example/admin", bearer(add("shop.example/admin"), "sbp_admin"), 202},
		{"the owner's token", "shop.example/owner", bearer(add("shop.example/owner"), "sbp_owner"), 200},
		{"the owner's session", "shop.example/session", editPage(add("shop.example/session"), "owner-cookie", ""), 200},
		{"the owner, for what an admin asked for", "shop.example/admin", bearer(add("shop.example/admin"), "sbp_owner"), 200},
	} {
		w := e.public(t, c.req)
		if w.Code != c.code {
			t.Errorf("%s: %d %s, want %d", c.who, w.Code, w.Body, c.code)
		}
		if got := attached(c.addr); got != (c.code == 200) {
			t.Errorf("%s: %s attached = %v", c.who, c.addr, got)
		}
	}

	for _, c := range []struct {
		token, addr string
		want        bool
	}{{"sbp_admin", "shop.example/mcp-admin", false}, {"sbp_owner", "shop.example/mcp-owner", true}} {
		cs := mcpClient(t, e, http.Header{"Authorization": {"Bearer " + c.token}})
		if res := mcpCall(t, cs, "add_domain", map[string]any{"edit_id": edit, "domain": c.addr}); res.IsError {
			t.Errorf("MCP with %s: %s", c.token, mcpText(res))
		}
		if got := attached(c.addr); got != c.want {
			t.Errorf("MCP with %s: attached = %v, want %v", c.token, got, c.want)
		}
	}
}
