package httpapi

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/mcp"
	"github.com/ittrail/sitebin.io/internal/store"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// Both sites of a running test say so: in the settings document, in the
// warnings of the MCP tools, and to the extension's own pages.

// abNameA is the tested site's name, which version b's document must not hold
// for somebody who does not manage that site.
const abNameA = "Shop"

// runningPair is abAccounts with the test running between the two.
func runningPair(t *testing.T) (*abPair, *sharingFake) {
	t.Helper()
	p, f := abAccounts(t)
	editMeta(t, p.env, p.a, func(m *store.Meta) { m.Name = abNameA })
	wantStatus(t, "start", p.testCall(t, withToken("sbp_owner"), "POST", p.editA, "", p.startBody(nil)), 200)
	p.reload(t)
	return p, f
}

// settings is the settings document of the site edit, as its text and as the
// ab_test it holds (nil: none).
func (e *env) settings(t *testing.T, as abCaller, edit string) (body string, part any) {
	t.Helper()
	w := e.public(t, as(bodyReq("GET", "/api/sites/"+edit, nil)))
	wantStatus(t, "settings", w, 200)
	return w.Body.String(), abTestIn(t, payloadOf(t, w))
}

// abTestIn is the document's ab_test. A key without a value is a failure:
// clients that know nothing of tests see the document they always saw.
func abTestIn(t *testing.T, doc map[string]any) any {
	t.Helper()
	part, set := doc["ab_test"]
	if set && part == nil {
		t.Error("ab_test is there and empty; without a test it must be absent")
	}
	return part
}

func wantPart(t *testing.T, what string, got any, role, state string) {
	t.Helper()
	var want any
	if role != "" {
		want = map[string]any{"role": role, "state": state}
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s: ab_test = %v, want %v", what, got, want)
	}
}

func TestBothSitesOfATestSayWhichTheyAre(t *testing.T) {
	p, _ := abAccounts(t)
	owner := withToken("sbp_owner")
	both := func(what, a, b, state string) {
		t.Helper()
		_, part := p.settings(t, owner, p.editA)
		wantPart(t, what+", the site", part, a, state)
		_, part = p.settings(t, owner, p.editB)
		wantPart(t, what+", the other site", part, b, state)
	}
	both("no test", "", "", "")
	wantStatus(t, "start", p.testCall(t, owner, "POST", p.editA, "", p.startBody(nil)), 200)
	both("a running test", "a", "b", "running")

	// Every answer that carries the document says it.
	w := p.public(t, owner(bodyReq("PUT", "/api/sites/"+p.editB, map[string]any{"name": "B"})))
	wantPart(t, "a settings write", abTestIn(t, payloadOf(t, w)), "b", "running")
	w = p.public(t, owner(uploadReq(t, p.editB, "new.html", "x")))
	wantPart(t, "an upload", abTestIn(t, payloadOf(t, w)), "b", "running")

	p.reload(t)
	editMeta(t, p.env, p.a, func(m *store.Meta) { m.Analytics.Enabled = false })
	both("a test paused by the site", "a", "b", "paused")
	editMeta(t, p.env, p.a, func(m *store.Meta) { m.Analytics.Enabled = true })
	both("the pause is over", "a", "b", "running")
	removeFiles(t, p.b, "index.html")
	both("a test paused by the other site", "a", "b", "paused")

	wantStatus(t, "the end", p.testCall(t, owner, "POST", p.editA, "/end", map[string]any{"use": "a"}), 200)
	both("the test has ended", "", "", "")
}

// The hint on a site is not the test: only the tested site can confirm it, and
// only while both have one owner.
func TestOnlyTheTestedSiteMakesAnotherOneItsVersion(t *testing.T) {
	for name, set := range map[string]func(t *testing.T, p *abPair){
		"the site has another owner": func(t *testing.T, p *abPair) {
			editMeta(t, p.env, p.b, func(m *store.Meta) { m.OwnerAccountID = "acct-3" })
		},
		"the tested site has another owner": func(t *testing.T, p *abPair) {
			editMeta(t, p.env, p.a, func(m *store.Meta) { m.OwnerAccountID = "acct-3" })
		},
		"the tested site runs its test with a third one": func(t *testing.T, p *abPair) {
			editMeta(t, p.env, p.a, func(m *store.Meta) { m.Test.Versions[0].Site = strings.Repeat("a", 26) })
		},
		"the test has ended and the hint stayed": func(t *testing.T, p *abPair) {
			hint := p.b.Meta.TestOf
			if err := p.st.EndTest(p.a, p.a.Meta.Test.ID, "a", nil); err != nil {
				t.Fatal(err)
			}
			editMeta(t, p.env, p.b, func(m *store.Meta) { m.TestOf = hint })
		},
		"the tested site is deleted": func(t *testing.T, p *abPair) {
			if err := p.st.Delete(p.a); err != nil {
				t.Fatal(err)
			}
		},
		"the tested site cannot be read": func(t *testing.T, p *abPair) { breakSiteMeta(t, p.env, p.a.ViewID) },
	} {
		t.Run(name, func(t *testing.T) {
			p, _ := runningPair(t)
			if p.b.Meta.TestOf == "" {
				t.Fatal("the test left no hint on the other site")
			}
			set(t, p)
			_, part := p.settings(t, withPassword(p.pwB), p.editB)
			wantPart(t, "the other site", part, "", "")
			site, err := p.st.ByViewID(p.b.ViewID)
			if err != nil {
				t.Fatal(err)
			}
			if got := p.api.testWarnings(site); got != nil {
				t.Errorf("warnings %q", got)
			}
		})
	}
}

// What version b says about the test never names the tested site.
func TestVersionBNeverNamesTheTestedSite(t *testing.T) {
	p, _ := runningPair(t)
	if err := p.st.AddDomain(p.a, "shop.example.com"); err != nil {
		t.Fatal(err)
	}
	shareWith(t, p.env, p.b.ViewID, store.SiteAdmin{Account: "acct-2"})
	names := []string{abNameA + `"`, p.editA, p.a.ViewID, "shop.example.com", p.a.Meta.Test.ID}
	for what, as := range map[string]abCaller{
		"the owner":                   withToken("sbp_owner"),
		"an admin of version b alone": withToken("sbp_admin"),
		"its edit password":           withPassword(p.pwB),
	} {
		body, part := p.settings(t, as, p.editB)
		wantPart(t, what, part, "b", "running")
		for _, s := range names {
			if strings.Contains(body, s) {
				t.Errorf("%s is told %q", what, s)
			}
		}
	}
	res := mcpCall(t, mcpClient(t, p.env, bearerHeader("sbp_admin")), "get_site", map[string]any{"edit_id": p.editB})
	for _, s := range names {
		if strings.Contains(mcpText(res), s) {
			t.Errorf("an agent of that admin is told %q", s)
		}
	}
}

// toolWarnings are the warnings of a site-shaped tool result.
func toolWarnings(t *testing.T, res *sdk.CallToolResult) []string {
	t.Helper()
	if res.IsError {
		t.Fatalf("refused: %s", mcpText(res))
	}
	m, _ := res.StructuredContent.(map[string]any)
	list, _ := m["warnings"].([]any)
	out := []string{}
	for _, w := range list {
		out = append(out, w.(string))
	}
	return out
}

// siteTools are the tools the notice is promised for, each with a call that
// changes nothing about the test.
func siteTools(edit string) map[string]map[string]any {
	return map[string]map[string]any{
		"get_site":    {"edit_id": edit},
		"write_files": {"edit_id": edit, "files": []any{map[string]any{"path": "extra.html", "text": "x"}}},
		"update_site": {"edit_id": edit, "settings": map[string]any{"name": "Renamed"}},
		"delete_file": {"edit_id": edit, "path": "logo.png"},
	}
}

func TestAnAgentIsToldOfARunningTest(t *testing.T) {
	for _, state := range []string{"none", "running", "paused"} {
		t.Run(state, func(t *testing.T) {
			p, _ := abAccounts(t)
			if state != "none" {
				wantStatus(t, "start", p.testCall(t, withToken("sbp_owner"), "POST", p.editA, "", p.startBody(nil)), 200)
				p.reload(t)
			}
			if state == "paused" {
				editMeta(t, p.env, p.a, func(m *store.Meta) { m.Analytics.Enabled = false })
			}
			want := map[string][]string{p.editA: {}, p.editB: {}}
			if state != "none" {
				want[p.editA] = []string{abWarnings["a"][state]}
				want[p.editB] = []string{abWarnings["b"][state]}
			}
			cs := mcpClient(t, p.env, bearerHeader("sbp_owner"))
			for edit, warnings := range want {
				for tool, args := range siteTools(edit) {
					if got := toolWarnings(t, mcpCall(t, cs, tool, args)); !slices.Equal(got, warnings) {
						t.Errorf("%s: warnings %q, want %q", tool, got, warnings)
					}
				}
			}
		})
	}
	for role, states := range abWarnings {
		for state, text := range states {
			if text == "" || strings.Contains(text, "\n") {
				t.Errorf("the warning for %s, %s is %q", role, state, text)
			}
		}
	}
	if len(abWarnings) != 2 || len(abWarnings["a"]) != 4 || len(abWarnings["b"]) != 4 {
		t.Errorf("warnings for %v", abWarnings)
	}
}

// A take-over that broke off concerns both sites: the one is in halves, the other
// one is all it can be finished from. Both say so, and neither names the other.
// Every visitor gets version B until then, from its own site, unless the test is
// paused: then the one site shows what is on it, and a change to the other one
// reaches nobody there.
func TestBothSitesSayThatATakeOverIsUnfinished(t *testing.T) {
	const all = "every visitor"
	for _, state := range []string{"running", "paused"} {
		t.Run(state, func(t *testing.T) {
			p, _ := takeOverPair(t)
			owner := withToken("sbp_owner")
			leaveUnfinished(t, p, owner, nil)
			if state == "paused" {
				editMeta(t, p.env, p.b, func(m *store.Meta) { m.ViewPasswordProtected, m.ViewPasswordHash = true, "hash" })
			}
			cs := mcpClient(t, p.env, bearerHeader("sbp_owner"))
			for role, edit := range map[string]string{"a": p.editA, "b": p.editB} {
				_, part := p.settings(t, owner, edit)
				if want := map[string]any{"role": role, "state": state, "ending": "b"}; !reflect.DeepEqual(part, want) {
					t.Errorf("ab_test = %v, want %v", part, want)
				}
				got := toolWarnings(t, mcpCall(t, cs, "get_site", map[string]any{"edit_id": edit}))
				if want := []string{abWarnings[role]["ending, "+state]}; !slices.Equal(got, want) || want[0] == "" {
					t.Errorf("%s: warnings %q, want %q", role, got, want)
				}
				if text := strings.Join(got, " "); strings.Contains(text, all) != (state == "running") || strings.Contains(text, "some visitors") {
					t.Errorf("%s: an agent is told %q", role, text)
				}
			}
			for _, site := range []*store.Site{p.a, p.b} {
				info, ok := siteService{a: p.api}.Info(site.ViewID)
				if b := site == p.b; !ok || info.TestTakenOver != b || info.TestVersionB != (b && state == "running") {
					t.Errorf("the extension hears %+v", info)
				}
			}
			p.reload(t)
			wantStatus(t, "finishing it", p.takeOver(t, owner, map[string]any{"make_public": true}), 200)
			for _, edit := range []string{p.editA, p.editB} {
				_, part := p.settings(t, owner, edit)
				wantPart(t, "finished", part, "", "")
			}
		})
	}
}

// The notice stands beside the other warnings, not instead of them.
func TestTheNoticeKeepsTheOtherWarnings(t *testing.T) {
	p, _ := runningPair(t)
	cs := mcpClient(t, p.env, bearerHeader("sbp_owner"))
	got := toolWarnings(t, mcpCall(t, cs, "delete_file", map[string]any{"edit_id": p.editB, "path": "index.html"}))
	if want := []string{startPageWarning, abWarnings["b"]["paused"]}; !slices.Equal(got, want) {
		t.Errorf("warnings %q, want %q", got, want)
	}
}

// A connection that may not read sites is not told by a warning what it may
// not ask for: that a site is in a test is read from the site.
func TestAConnectionThatMayNotReadIsToldOfNoTest(t *testing.T) {
	p, f := runningPair(t)
	f.oauth, f.scopes = map[string]bool{}, map[string][]string{}
	for tok, scopes := range map[string][]string{
		"jwt-write": {mcp.ScopeWrite},
		"jwt-none":  {"unknown"},
		"jwt-both":  {mcp.ScopeRead, mcp.ScopeWrite},
	} {
		f.bearer[tok], f.scopes[tok], f.oauth[tok] = "acct-1", scopes, true
	}
	for tok, told := range map[string]bool{"jwt-write": false, "jwt-both": true} {
		cs := mcpClient(t, p.env, bearerHeader(tok))
		for _, site := range []*store.Site{p.a, p.b} {
			saveFiles(t, p.env, site, map[string]string{"logo.png": "x"}) // for delete_file
		}
		for edit, role := range map[string]string{p.editA: "a", p.editB: "b"} {
			for tool, args := range siteTools(edit) {
				if tool == "get_site" && !told {
					continue // refused as a whole
				}
				res := mcpCall(t, cs, tool, args)
				if got := slices.Contains(toolWarnings(t, res), abWarnings[role]["running"]); got != told {
					t.Errorf("%s, %s on version %s: told %v, want %v", tok, tool, role, got, told)
				}
				if !told && (strings.Contains(mcpText(res), "test") || strings.Contains(mcpText(res), "version B")) {
					t.Errorf("%s, %s on version %s: %s", tok, tool, role, mcpText(res))
				}
			}
		}
	}
	site, err := p.st.ByViewID(p.b.ViewID)
	if err != nil {
		t.Fatal(err)
	}
	auth := mcp.Auth{AccountID: "acct-1", OAuth: true, Scopes: f.scopes["jwt-none"]}
	if got := (mcpOps{a: p.api}).siteResult(site, auth, standOwner).Warnings; got != nil {
		t.Errorf("without any scope: warnings %q", got)
	}
}

// The extension's pages delete sites too, and ask once more for version b.
func TestTheExtensionKnowsVersionBOfARunningTest(t *testing.T) {
	p, _ := runningPair(t)
	infoOf := func(s *store.Site) ext.SiteInfo {
		t.Helper()
		info, ok := siteService{a: p.api}.Info(s.ViewID)
		if !ok {
			t.Fatal("no such site")
		}
		return info
	}
	if infoOf(p.a).TestVersionB {
		t.Error("the tested site itself is not the other version")
	}
	if !infoOf(p.b).TestVersionB {
		t.Error("version b of a running test is not named as such")
	}
	editMeta(t, p.env, p.a, func(m *store.Meta) { m.Analytics.Enabled = false })
	if infoOf(p.b).TestVersionB {
		t.Error("the test is paused: nobody sees version b through it")
	}
}
