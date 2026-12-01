package httpapi

import (
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/ittrail/sitebin.io/internal/store"
)

// A domain-index link whose site's meta.json does not list the address (the
// middle of an attach, or a replication race) serves nothing: authz answers
// 404 and TLS is not issued for it.
func TestAuthzServesOnlyWhatMetaNames(t *testing.T) {
	e := newEnv(t, nil)
	site, _, err := e.st.Create()
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.AddDomain(site, "example.test"); err != nil {
		t.Fatal(err)
	}
	authz := func() int {
		req := httptest.NewRequest("GET", "/internal/authz", nil)
		req.Header.Set("X-Forwarded-Host", "example.test")
		req.Header.Set("X-Forwarded-Uri", "/")
		return e.internal(t, req).Code
	}
	tlsCheck := func() int {
		return e.internal(t, httptest.NewRequest("GET", "/internal/tls-check?domain=example.test", nil)).Code
	}
	if c := tlsCheck(); c != 200 {
		t.Fatalf("tls-check with link and meta = %d, want 200", c)
	}
	if c := authz(); c == 404 {
		t.Fatalf("authz with link and meta = 404")
	}

	// Drop the address from the meta; the link stays.
	if err := e.st.Update(site, func(m *store.Meta) error {
		m.CustomDomains = slices.DeleteFunc(m.CustomDomains, func(x string) bool { return x == "example.test" })
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if c := authz(); c != 404 {
		t.Fatalf("authz with a link and no meta = %d, want 404", c)
	}
	if c := tlsCheck(); c != 404 {
		t.Fatalf("tls-check with a link and no meta = %d, want 404", c)
	}
}
