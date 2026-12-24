package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/internal/ext"
)

// countingVerifier proves nothing and counts what it is asked.
type countingVerifier struct {
	asked int
	ctx   context.Context
}

func (c *countingVerifier) Verify(ctx context.Context, _, _, _ string) (bool, error) {
	c.asked++
	c.ctx = ctx
	return false, nil
}

type createAnswer struct {
	EditURL  string   `json:"edit_url"`
	Domains  []string `json:"custom_domains"`
	Warnings []string `json:"warnings"`
}

func createWith(t *testing.T, e *env, body any) (createAnswer, *httptest.ResponseRecorder) {
	t.Helper()
	req := bodyReq("POST", "/api/sites", body)
	req.Header.Set("Authorization", "Bearer sbp_owner")
	w := e.public(t, req)
	var c createAnswer
	if w.Code == 201 {
		if err := json.Unmarshal(w.Body.Bytes(), &c); err != nil {
			t.Fatal(err)
		}
	}
	return c, w
}

// Settings are kilobytes; the room an upload gets is for files.
func TestCreateReadsBoundedSettings(t *testing.T) {
	e := newEnv(t, nil)
	big := `{"custom_domains":["` + strings.Repeat("a", 2<<20) + `"]}`
	req := httptest.NewRequest("POST", "/api/sites", strings.NewReader(big))
	req.Header.Set("Content-Type", "application/json")
	if w := e.public(t, req); w.Code != 413 {
		t.Errorf("2 MiB of settings = %d %.200s, want 413", w.Code, w.Body)
	}

	form := func(n, size int) *http.Request {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		for i := range n {
			mw.WriteField(fmt.Sprintf("f%d", i), strings.Repeat("a", size))
		}
		mw.Close()
		req := httptest.NewRequest("POST", "/api/sites", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		return req
	}
	for _, c := range []struct{ n, size, want int }{
		{20, 100, 201}, {maxFormFields, 1, 201}, {maxFormFields + 1, 1, 400}, {40, 60 << 10, 400},
	} {
		if w := e.public(t, form(c.n, c.size)); w.Code != c.want {
			t.Errorf("%d fields of %d bytes = %d %.200s, want %d", c.n, c.size, w.Code, w.Body, c.want)
		}
	}
}

// One creation asks DNS once per address, for a bounded number of them, and
// only as long as the client waits; the answer stays small.
func TestCreateChecksEachDomainOnce(t *testing.T) {
	e := newEnv(t, nil)
	many := 1000
	ext.Register(&fakeProvider{enabled: true, domainsOK: true, owner: "acct-1",
		bearer: map[string]string{"sbp_owner": "acct-1"}, grant: ext.CreateGrant{MaxCustomDomain: &many}})
	t.Cleanup(ext.Reset)
	v := &countingVerifier{}
	e.st.SetDomainVerifier(v, e.cfg.ViewDomain)

	same := make([]string, 300)
	for i := range same {
		same[i] = []string{"shop.example", "SHOP.example", " shop.example."}[i%3]
	}
	c, w := createWith(t, e, map[string]any{"custom_domains": same})
	if w.Code != 201 {
		t.Fatalf("create = %d %s", w.Code, w.Body)
	}
	if v.asked != 1 || len(c.Warnings) > 2 {
		t.Errorf("one address 300 times: %d lookups, %d warnings", v.asked, len(c.Warnings))
	}

	v.asked = 0
	lots := make([]string, 300)
	for i := range lots {
		lots[i] = fmt.Sprintf("n%d.example", i)
	}
	c, w = createWith(t, e, map[string]any{"custom_domains": lots})
	if w.Code != 201 {
		t.Fatalf("create = %d %s", w.Code, w.Body)
	}
	if v.asked != maxCreateDomains || len(c.Warnings) > maxCreateDomains+2 {
		t.Errorf("300 addresses: %d lookups, %d warnings, want %d lookups", v.asked, len(c.Warnings), maxCreateDomains)
	}
	if !strings.Contains(strings.Join(c.Warnings, "\n"), "at most 50") {
		t.Errorf("no word about what was left out: %q", c.Warnings[len(c.Warnings)-1])
	}

	ctx, cancel := context.WithCancel(context.Background())
	req := bodyReq("POST", "/api/sites", map[string]any{"custom_domains": []string{"late.example"}})
	req.Header.Set("Authorization", "Bearer sbp_owner")
	e.public(t, req.WithContext(ctx))
	cancel()
	if v.ctx == nil || v.ctx.Err() == nil {
		t.Error("the lookup does not end with the request")
	}
}

// Where custom domains are not available a creation gets none either, and
// says so once.
func TestCreateAsksWhetherDomainsAreAllowed(t *testing.T) {
	e := newEnv(t, nil)
	v := &countingVerifier{}
	e.st.SetDomainVerifier(v, e.cfg.ViewDomain)
	for name, p := range map[string]*fakeProvider{
		"no extension": nil,
		"not allowed":  {enabled: true, owner: "acct-1", bearer: map[string]string{"sbp_owner": "acct-1"}},
	} {
		if p != nil {
			ext.Register(p)
			t.Cleanup(ext.Reset)
		}
		c, w := createWith(t, e, map[string]any{"custom_domains": []string{"a.example", "b.example"}})
		if w.Code != 201 || len(c.Domains) != 0 || v.asked != 0 {
			t.Errorf("%s: %d, domains %v, %d lookups", name, w.Code, c.Domains, v.asked)
		}
		n := 0
		for _, s := range c.Warnings {
			if strings.Contains(s, "domain") {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%s: warnings %q", name, c.Warnings)
		}
		ext.Reset()
	}
}
