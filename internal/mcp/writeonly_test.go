package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// ---- what a connection without the read scope is shown ----

// filled sets every exported field below v to something recognisable: a
// field added to a result later is covered here without anybody naming it.
func filled(v reflect.Value) {
	switch v.Kind() {
	case reflect.String:
		v.SetString("canary")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int64:
		v.SetInt(4242)
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		filled(v.Elem())
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		filled(v.Index(0))
	case reflect.Struct:
		if v.Type() == reflect.TypeFor[time.Time]() {
			v.Set(reflect.ValueOf(time.Date(4242, 4, 2, 4, 2, 4, 0, time.UTC)))
			return
		}
		for i := range v.NumField() {
			filled(v.Field(i))
		}
	default:
		panic("filled: a result field of kind " + v.Kind().String())
	}
}

// writeToolArgs is one call of every write tool but create_site, whose site
// is the caller's own, and open_upload, whose result names no site.
var writeToolArgs = map[string]map[string]any{
	"update_site":              {"edit_id": "e1", "settings": map[string]any{}},
	"write_files":              {"edit_id": "e1", "files": []any{map[string]any{"path": "a.txt", "text": "a"}}},
	"delete_file":              {"edit_id": "e1", "path": "a.txt"},
	"delete_site":              {"edit_id": "e1"},
	"add_domain":               {"edit_id": "e1", "domain": "a.example.com", "target": "app:1"},
	"remove_domain":            {"edit_id": "e1", "domain": "a.example.com"},
	"set_domain_redirect":      {"edit_id": "e1", "domain": "a.example.com", "to": "b.example.com"},
	"set_domain_target":        {"edit_id": "e1", "domain": "a.example.com", "target": "app:1"},
	"set_view_address":         {"edit_id": "e1", "mode": "off", "endpoint": "app:1"},
	"add_form":                 {"edit_id": "e1", "form": map[string]any{"name": "A", "recipient": "a@example.com"}},
	"update_form":              {"edit_id": "e1", "key": "k1", "form": map[string]any{}},
	"remove_form":              {"edit_id": "e1", "key": "k1"},
	"resend_form_confirmation": {"edit_id": "e1", "key": "k1"},
	"manage_form_webhook":      {"edit_id": "e1", "key": "k1", "action": "verify", "code": "ABCD-EFGH"},
}

// canaryOps answers every call with results full of canaries, of which the
// call's own part is something else.
func canaryOps(auth Auth) *fakeOps {
	site, forms := &SiteResult{}, &FormsResult{}
	filled(reflect.ValueOf(site).Elem())
	filled(reflect.ValueOf(forms).Elem())
	// The addresses are in every result: the caller holds the edit id, and
	// needs the others to use what it did.
	site.ID, site.EditID, site.ViewURL, site.EditURL = "v1", "e1", "https://v1.example.com", "https://example.com/e/e1"
	site.EditPassword = ""
	site.Own = Own{Domain: "a.example.com", Warnings: []string{"this call's own warning"}}
	forms.Own = Own{Form: "k9", Warnings: []string{"this call's own warning"}}
	return &fakeOps{auth: auth, site: site, formsRes: forms}
}

func TestEveryWriteToolIsCutDownWithoutTheReadScope(t *testing.T) {
	ops := canaryOps(Auth{AccountID: "a", AccountsEnabled: true, OAuth: true, Scopes: []string{ScopeWrite}})
	cs := connect(t, ops, nil)
	// The client validates what it is given against the schemas it lists, so
	// a result cut down past a required field fails here.
	if _, err := cs.ListTools(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	for name, spec := range catalog {
		if spec.scope != ScopeWrite || name == "create_site" || name == "open_upload" {
			continue
		}
		args, ok := writeToolArgs[name]
		if !ok {
			t.Errorf("write tool %q has no arguments in this test; add it", name)
			continue
		}
		res := call(t, cs, name, args)
		if res.IsError {
			t.Errorf("%s: %s", name, resultText(res))
			continue
		}
		raw, err := json.Marshal(res)
		if err != nil {
			t.Fatal(err)
		}
		got := string(raw)
		if strings.Contains(got, "canary") || strings.Contains(got, "4242") {
			t.Errorf("%s shows more than its call did: %s", name, got)
		}
		if name == "delete_site" {
			continue
		}
		var out map[string]any
		structured, _ := json.Marshal(res.StructuredContent)
		if err := json.Unmarshal(structured, &out); err != nil {
			t.Fatal(err)
		}
		for field, v := range out {
			if v == true && field != "enabled" { // enabled is the instance's
				t.Errorf("%s says %s is on", name, field)
			}
		}
		warnings, _ := out["warnings"].([]any)
		if len(warnings) != 2 || !strings.Contains(warnings[0].(string), ScopeRead) || warnings[1] != "this call's own warning" {
			t.Errorf("%s warnings = %v", name, warnings)
		}
	}
}

// Everyone else is handed exactly what the operation returned: an account API
// token and an edit password (no scopes), and a connection holding both.
func TestResultsAreWholeForWhoeverMayRead(t *testing.T) {
	for name, auth := range map[string]Auth{
		"no scopes":   {},
		"account":     {AccountID: "a", AccountsEnabled: true},
		"both scopes": {AccountID: "a", AccountsEnabled: true, OAuth: true, Scopes: []string{ScopeRead, ScopeWrite}},
	} {
		t.Run(name, func(t *testing.T) {
			ops := canaryOps(auth)
			cs := connect(t, ops, nil)
			for tool, args := range writeToolArgs {
				if tool == "delete_site" {
					continue
				}
				var want any = ops.site
				if strings.Contains(tool, "form") {
					want = ops.formsRes
				}
				w, _ := json.Marshal(want)
				res := call(t, cs, tool, args)
				var a, b map[string]any
				g, _ := json.Marshal(res.StructuredContent)
				if json.Unmarshal(w, &a) != nil || json.Unmarshal(g, &b) != nil || !reflect.DeepEqual(a, b) {
					t.Errorf("%s = %s\nwant %s", tool, g, w)
				}
				if strings.Contains(string(g), "own warning") {
					t.Errorf("%s sent the internal half of its result: %s", tool, g)
				}
			}
		})
	}
}

// create_site is whole for a writer too: the site is its own, and without the
// edit id, the address and the one-time password it would be lost to it.
func TestCreateSiteIsWholeWithoutTheReadScope(t *testing.T) {
	ops := canaryOps(Auth{AccountID: "a", AccountsEnabled: true, OAuth: true, Scopes: []string{ScopeWrite}})
	ops.site.EditPassword = "once"
	res := call(t, connect(t, ops, nil), "create_site", map[string]any{"files": []any{}})
	text := resultText(res)
	for _, want := range []string{"e1", "https://v1.example.com", "once", "canary"} {
		if !strings.Contains(text, want) {
			t.Errorf("create_site lacks %q: %s", want, text)
		}
	}
}

// What the call sent comes back as the site holds it now, setting by setting.
func TestWriterSeesTheSettingsItSent(t *testing.T) {
	ops := canaryOps(Auth{AccountID: "a", AccountsEnabled: true, OAuth: true, Scopes: []string{ScopeWrite}})
	cs := connect(t, ops, nil)
	sent := map[string]any{
		"name": "x", "tags": []any{"x"}, "mode": "viewer", "entry_file": "canary", "view_password": "x",
		"webdav_enabled": true, "ftp_enabled": true, "spa_fallback": true, "cache": "x", "cache_rules": []any{},
		"not_found_page": "x", "expires_at": "2030-01-02T03:04:05Z",
	}
	// Every setting there is, or a new one would be hidden from its sender.
	for i := range reflect.TypeFor[Settings]().NumField() {
		tag, _, _ := strings.Cut(reflect.TypeFor[Settings]().Field(i).Tag.Get("json"), ",")
		if _, ok := sent[tag]; !ok {
			t.Errorf("setting %q is not in this test; add it", tag)
		}
	}
	field := func(setting string) string {
		if setting == "view_password" { // the password itself is never shown
			return "view_password_protected"
		}
		return setting
	}
	whole := map[string]any{}
	w, _ := json.Marshal(ops.site)
	if err := json.Unmarshal(w, &whole); err != nil {
		t.Fatal(err)
	}
	for setting, v := range sent {
		res := call(t, cs, "update_site", map[string]any{"edit_id": "e1", "settings": map[string]any{setting: v}})
		if res.IsError {
			t.Errorf("%s: %s", setting, resultText(res))
			continue
		}
		got := map[string]any{}
		g, _ := json.Marshal(res.StructuredContent)
		if err := json.Unmarshal(g, &got); err != nil {
			t.Fatal(err)
		}
		for other := range sent {
			f := field(other)
			shown := got[f] != nil && got[f] != "" && got[f] != false
			if shown != (other == setting) {
				t.Errorf("after sending %s: %s = %v", setting, f, got[f])
			}
			if shown && !reflect.DeepEqual(got[f], whole[f]) {
				t.Errorf("after sending %s: %s = %v, the site has %v", setting, f, got[f], whole[f])
			}
		}
	}

	// The site opens another file than the one named: that name is not shown.
	res := call(t, cs, "update_site", map[string]any{"edit_id": "e1", "settings": map[string]any{"entry_file": "guess.pdf"}})
	if strings.Contains(resultText(res), "canary") {
		t.Errorf("a guessed entry_file showed the real one: %s", resultText(res))
	}
}

// firstForm is the only form of a call's result, as the client gets it.
func firstForm(t *testing.T, cs *sdk.ClientSession, tool string, args map[string]any) (form, result map[string]any) {
	t.Helper()
	res := call(t, cs, tool, args)
	if res.IsError {
		t.Fatalf("%s %v: %s", tool, args, resultText(res))
	}
	raw, _ := json.Marshal(res.StructuredContent)
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	forms, _ := result["forms"].([]any)
	if len(forms) != 1 {
		t.Fatalf("%s %v shows %d forms, want the one it is about: %s", tool, args, len(forms), raw)
	}
	return forms[0].(map[string]any), result
}

// shownFields is every field below v that says something, as a dotted path.
func shownFields(v map[string]any, prefix string) []string {
	var out []string
	for k, f := range v {
		switch f := f.(type) {
		case map[string]any:
			out = append(out, shownFields(f, prefix+k+".")...)
		case nil:
		default:
			if f != "" && f != false && f != float64(0) && f != "0001-01-01T00:00:00Z" {
				out = append(out, prefix+k)
			}
		}
	}
	slices.Sort(out)
	return out
}

// The same for a form: each setting shows itself and what it brought about,
// which is new HTML for the page, and for a webhook its state and the secret
// that was drawn for it.
func TestWriterSeesTheFormSettingsItSent(t *testing.T) {
	cs := connect(t, canaryOps(Auth{AccountID: "a", AccountsEnabled: true, OAuth: true, Scopes: []string{ScopeWrite}}), nil)
	shown := map[string][]string{
		"name":        {"name"},
		"recipient":   {"recipient"},
		"captcha":     {"captcha", "snippet"},
		"files":       {"files", "snippet"},
		"redirect":    {"redirect"},
		"webhook_url": {"webhook.secret", "webhook.status", "webhook.url"},
	}
	for i := range reflect.TypeFor[FormInput]().NumField() {
		tag, _, _ := strings.Cut(reflect.TypeFor[FormInput]().Field(i).Tag.Get("json"), ",")
		if _, ok := shown[tag]; !ok {
			t.Errorf("form setting %q is not in this test; add it", tag)
		}
	}
	for setting, want := range shown {
		var v any = "x"
		if setting == "captcha" || setting == "files" {
			v = true
		}
		f, _ := firstForm(t, cs, "update_form", map[string]any{"edit_id": "e1", "key": "canary", "form": map[string]any{setting: v}})
		want = append([]string{"key", "status"}, want...)
		slices.Sort(want)
		if got := shownFields(f, ""); !slices.Equal(got, want) {
			t.Errorf("after sending %s: %v, want %v", setting, got, want)
		}
	}
}

// Working with a webhook shows the state the call left it in and what the
// call made: a new secret, a test's answer. Whose address it is stays out.
func TestWriterSeesWhatItsWebhookCallDid(t *testing.T) {
	cs := connect(t, canaryOps(Auth{AccountID: "a", AccountsEnabled: true, OAuth: true, Scopes: []string{ScopeWrite}}), nil)
	for action, want := range map[string][]string{
		WebhookSendCode:  {"key", "webhook.status"},
		WebhookVerify:    {"key", "webhook.status"},
		WebhookNewSecret: {"key", "webhook.old_secret_until", "webhook.secret", "webhook.status"},
		WebhookTest:      {"key", "webhook.status"},
	} {
		f, res := firstForm(t, cs, "manage_form_webhook", map[string]any{"edit_id": "e1", "key": "canary", "action": action, "code": "ABCD-EFGH"})
		if got := shownFields(f, ""); !slices.Equal(got, want) {
			t.Errorf("%s shows %v, want %v", action, got, want)
		}
		if _, tested := res["webhook_test"]; tested != (action == WebhookTest) {
			t.Errorf("%s: webhook_test = %v", action, res["webhook_test"])
		}
	}
}

func TestRefusalIsBriefWithoutTheReadScope(t *testing.T) {
	refusal := &DetailError{Msg: "x is where canary redirects to", Brief: "x is where another address redirects to"}
	args := map[string]any{"edit_id": "e1", "domain": "x.example.com", "to": "y.example.com"}

	ops := &fakeOps{auth: Auth{OAuth: true, Scopes: []string{ScopeWrite}}, err: refusal}
	if res := call(t, connect(t, ops, nil), "set_domain_redirect", args); !res.IsError || resultText(res) != refusal.Brief {
		t.Errorf("without the read scope: %q", resultText(res))
	}
	ops.err = errors.New("wrong edit_password")
	if res := call(t, connect(t, ops, nil), "set_domain_redirect", args); !res.IsError || resultText(res) != "wrong edit_password" {
		t.Errorf("an ordinary refusal: %q", resultText(res))
	}
	ops = &fakeOps{auth: Auth{OAuth: true, Scopes: []string{ScopeRead, ScopeWrite}}, err: refusal}
	if res := call(t, connect(t, ops, nil), "set_domain_redirect", args); !res.IsError || resultText(res) != refusal.Msg {
		t.Errorf("with both scopes: %q", resultText(res))
	}
}

// A write tool whose result cannot be cut down never reaches a client.
func TestWriteToolMustSayWhatAWriterSees(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("a write tool returning a site list was registered")
		}
	}()
	s := sdk.NewServer(&sdk.Implementation{Name: "t", Version: "1"}, nil)
	addTool(s, Auth{}, &sdk.Tool{Name: "update_site"}, func(context.Context, *sdk.CallToolRequest, updateArgs) (*sdk.CallToolResult, *listResult, error) {
		return nil, &listResult{}, nil
	})
}
