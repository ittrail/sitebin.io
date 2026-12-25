package httpapi

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/internal/store"
)

// An IPv6 client is its network in every limit that counts a client: the next
// address of its /64 brings no new allowance.
func TestLimitsCountAnIPv6ClientByItsNetwork(t *testing.T) {
	over := map[string]string{"SITEBIN_RATE_CREATE_BURST": "3", "SITEBIN_RATE_AUTH_PER_5MIN": "3"}
	form := func(path string, v url.Values) *http.Request {
		req := httptest.NewRequest("POST", path, strings.NewReader(v.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return req
	}
	for _, c := range []struct {
		name string
		req  func(c madeSite, i int) *http.Request
	}{
		{"creating a site", func(madeSite, int) *http.Request {
			return httptest.NewRequest("POST", "/api/sites", strings.NewReader("{}"))
		}},
		{"the edit password", func(c madeSite, i int) *http.Request {
			return authed(httptest.NewRequest("GET", "/api/sites/"+c.edit, nil), fmt.Sprint("wrong", i))
		}},
		{"the view password", func(c madeSite, i int) *http.Request {
			return form("/_sitebin/unlock", url.Values{"site": {c.id}, "password": {fmt.Sprint("wrong", i)}})
		}},
		{"an abuse report", func(madeSite, int) *http.Request {
			return httptest.NewRequest("POST", "/api/report", strings.NewReader("{}"))
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, over)
			s := e.createSite(t, map[string]string{"view_password": "secret"}, map[string]string{"index.html": "x"})
			site := madeSite{edit: editIDFrom(t, s.EditURL), id: s.ID}
			throttled := func(i int, addr string) bool {
				req := c.req(site, i)
				req.Header.Set("X-Forwarded-For", addr)
				return e.public(t, req).Code == http.StatusTooManyRequests
			}
			i := 0
			for ; i < 20 && !throttled(i, fmt.Sprintf("2001:db8:a:b::%x", i+1)); i++ {
			}
			if i > 6 {
				t.Errorf("%d requests from one network passed", i)
			}
			if throttled(100, "2001:db8:a:c::1") {
				t.Error("another network is held back")
			}
		})
	}
}

type madeSite struct{ edit, id string }

// A gate asked with no password at all has not been tried.
func TestAnEmptyViewPasswordCostsNoAttempt(t *testing.T) {
	e := newEnv(t, map[string]string{"SITEBIN_RATE_AUTH_PER_5MIN": "3"})
	s := e.createSite(t, map[string]string{"view_password": "secret"}, map[string]string{"index.html": "x"})
	unlock := func(addr, pw string) int {
		req := httptest.NewRequest("POST", "/_sitebin/unlock", strings.NewReader(url.Values{"site": {s.ID}, "password": {pw}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("X-Forwarded-For", addr)
		return e.public(t, req).Code
	}
	for i := range 100 {
		if code := unlock(fmt.Sprintf("203.0.113.%d", i), ""); code != http.StatusUnauthorized {
			t.Fatalf("no password, request %d = %d, want 401", i, code)
		}
	}
	if code := unlock("198.51.100.1", "secret"); code != http.StatusSeeOther {
		t.Errorf("the right password = %d, want 303", code)
	}
}

func TestFormLimitsCountAnIPv6ClientByItsNetwork(t *testing.T) {
	e, _ := formsEnv(t, nil)
	site, f := activeForm(t, e, store.Form{Captcha: true})
	from := func(addr string) map[string]string { return map[string]string{"X-Forwarded-For": addr} }
	for name, try := range map[string]func(addr string) int{
		"submissions": func(addr string) int { return submit(t, e, viewHost(site), f.Key, "message=", from(addr)).Code },
		"captcha challenges": func(addr string) int {
			return get(t, e, viewHost(site), "/_sitebin/forms/"+f.Key+"/challenge", from(addr)).Code
		},
	} {
		i := 0
		for ; i < 200 && try(fmt.Sprintf("2001:db8:a:b::%x", i+1)) != 429; i++ {
		}
		if i == 200 {
			t.Errorf("%s: %d requests from one network passed", name, i)
		}
		if try("2001:db8:a:c::1") == 429 {
			t.Errorf("%s: another network is held back", name)
		}
	}
	for i := range confirmPerCallerPerDay + 1 {
		addr := fmt.Sprintf("2001:db8:a:b::%x", i+1)
		if ok := e.api.allowConfirmation(&store.Site{ViewID: fmt.Sprint("site", i)}, fmt.Sprintf("a%d@example.com", i), addr); ok != (i < confirmPerCallerPerDay) {
			t.Fatalf("confirmation mail %d of one network: allowed %v", i+1, ok)
		}
	}
}

// A client's address goes into a limit only by way of clientNet. What a key is
// made of is listed here, so that a limit that is added counts networks too.
func TestEveryLimitKeysAClientByItsNetwork(t *testing.T) {
	noAddress := []string{
		"site", "ViewID", "EditID", "id", "viewID", // the site
		"f", "Key", "key", "addr", "confirmAddrKey", // a form, a domain, a mail address
		"rep", "Target", "Source", "source", "strings", "ToLower", // a report's Source is a wider network yet (AnonymizeIP)
		"webhookHost", "u", // the host of a form's webhook
	}
	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	limits := 0
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, e.Name(), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) != 1 {
				return true
			}
			if sel, ok := call.Fun.(*ast.SelectorExpr); !ok || sel.Sel.Name != "Allow" {
				return true
			}
			limits++
			ast.Inspect(call.Args[0], func(n ast.Node) bool {
				if c, ok := n.(*ast.CallExpr); ok {
					if fn, ok := c.Fun.(*ast.Ident); ok && fn.Name == "clientNet" {
						return false
					}
				}
				if id, ok := n.(*ast.Ident); ok && !slices.Contains(noAddress, id.Name) {
					t.Errorf("%s: a limit is keyed by %s: a client's address belongs in clientNet, anything else in the list of this test", fset.Position(id.Pos()), id.Name)
				}
				return true
			})
			return true
		})
	}
	if limits < 20 {
		t.Errorf("found %d limits, there are more", limits)
	}
}
