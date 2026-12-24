package httpapi

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

// fakeProvider is a test double for the enterprise extension, exercising the
// core create-gate + route-mount seam without the ee/ build tag.
type fakeProvider struct {
	enabled   bool
	domainsOK bool
	embedOK   bool
	owner     string
	grant     ext.CreateGrant // extra caps to stamp (owner merged in)
	rejErr    error
	created   []string
	// createdErr is OnSiteCreated's answer.
	createdErr error
	quota      ext.CreateGrant
	// bearer maps a token secret to the account it belongs to, so a test can
	// present one the way a script would.
	bearer map[string]string
	// owned maps an account id to the view ids it owns, for list_sites.
	owned map[string][]string
	// scopes maps a token secret to the OAuth scopes it grants; absent means
	// an account API token, which is unrestricted.
	scopes   map[string][]string
	quotaOK  bool
	quotaErr error
	// oauth marks a token secret as an OAuth access token rather than an
	// account API token. The fake hands it out on every route, marker or not,
	// so a test proves the core refuses it outside /mcp on its own.
	oauth map[string]bool
	// ownerFromBearer makes AuthorizeCreate name the owner from the bearer the
	// way the extension's accountForAPI does — an account token anywhere, an
	// OAuth token only on a request that came through /mcp — so the core's
	// half of that rule, carrying the marker to the extension, is testable.
	ownerFromBearer bool

	// bearerCalls counts BearerCredential lookups, so a test can see a
	// credential verified once per request. The markers record whether each
	// lookup and each create came through /mcp.
	bearerCalls  atomic.Int32
	mu           sync.Mutex
	bearerSawMCP []bool
	createSawMCP []bool
}

func (f *fakeProvider) Name() string          { return "fake" }
func (f *fakeProvider) Version() string       { return "0" }
func (f *fakeProvider) Init(ext.Host) error   { return nil }
func (f *fakeProvider) AccountsEnabled() bool { return f.enabled }
func (f *fakeProvider) CustomDomainsAllowed() error {
	if f.domainsOK {
		return nil
	}
	return errors.New("custom domains are not available on this instance")
}
func (f *fakeProvider) EmbedOriginsAllowed() bool { return f.embedOK }
func (f *fakeProvider) AuthorizeCreate(r *http.Request) (ext.CreateGrant, error) {
	f.mu.Lock()
	f.createSawMCP = append(f.createSawMCP, ext.IsMCPCaller(r.Context()))
	f.mu.Unlock()
	g := f.grant
	if f.ownerFromBearer {
		g.OwnerAccountID = ""
		secret := fakeBearer(r)
		if id, ok := f.bearer[secret]; ok && (!f.oauth[secret] || ext.IsMCPCaller(r.Context())) {
			g.OwnerAccountID = id
		}
		return g, f.rejErr
	}
	if g.OwnerAccountID == "" {
		g.OwnerAccountID = f.owner
	}
	return g, f.rejErr
}

// fakeBearer extracts an Authorization: Bearer secret, or "".
func fakeBearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) < 7 || !strings.EqualFold(h[:7], "bearer ") {
		return ""
	}
	return strings.TrimSpace(h[7:])
}

func (f *fakeProvider) BearerCredential(r *http.Request) (ext.Credential, bool) {
	f.bearerCalls.Add(1)
	f.mu.Lock()
	f.bearerSawMCP = append(f.bearerSawMCP, ext.IsMCPCaller(r.Context()))
	f.mu.Unlock()
	secret := fakeBearer(r)
	if secret == "" {
		return ext.Credential{}, false
	}
	id, ok := f.bearer[secret]
	if !ok {
		return ext.Credential{}, false
	}
	// scopes lets a test present an OAuth-shaped credential; an absent entry
	// means an account API token, which carries none.
	return ext.Credential{AccountID: id, Scopes: f.scopes[secret], OAuth: f.oauth[secret]}, true
}

func (f *fakeProvider) AccountSiteIDs(accountID string) ([]string, bool) {
	if !f.enabled {
		return nil, false
	}
	ids, ok := f.owned[accountID]
	return ids, ok
}

func (f *fakeProvider) OnSiteCreated(owner, viewID string) error {
	f.created = append(f.created, owner+":"+viewID)
	return f.createdErr
}
func (f *fakeProvider) QuotaFor(string) (ext.CreateGrant, bool, error) {
	return f.quota, f.quotaOK, f.quotaErr
}
func (f *fakeProvider) PublicRoutes() map[string]http.Handler {
	return map[string]http.Handler{
		"GET /account": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(200)
			w.Write([]byte("dashboard"))
		}),
	}
}

func TestCreateGateRejects(t *testing.T) {
	e := newEnv(t, nil)
	fp := &fakeProvider{enabled: true, rejErr: &ext.CreateError{Status: 401, Msg: "sign in first"}}
	ext.Register(fp)
	defer ext.Reset()

	req := httptest.NewRequest("POST", "/api/sites", nil)
	if w := e.public(t, req); w.Code != 401 {
		t.Fatalf("gated create = %d, want 401", w.Code)
	}
}

func TestCreateGateStampsOwner(t *testing.T) {
	e := newEnv(t, nil)
	fp := &fakeProvider{enabled: true, owner: "acct-xyz"}
	ext.Register(fp)
	defer ext.Reset()

	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if site.Meta.OwnerAccountID != "acct-xyz" {
		t.Errorf("owner = %q, want acct-xyz", site.Meta.OwnerAccountID)
	}
	if len(fp.created) != 1 || fp.created[0] != "acct-xyz:"+c.ID {
		t.Errorf("OnSiteCreated not called correctly: %v", fp.created)
	}
}

func TestCreateOpenWhenProviderDisabled(t *testing.T) {
	e := newEnv(t, nil)
	fp := &fakeProvider{enabled: false} // mode=open
	ext.Register(fp)
	defer ext.Reset()

	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	site, _ := e.st.ByViewID(c.ID)
	if site.Meta.OwnerAccountID != "" {
		t.Errorf("owner stamped despite disabled provider: %q", site.Meta.OwnerAccountID)
	}
}

func TestProviderRoutesMounted(t *testing.T) {
	e := newEnv(t, nil)
	ext.Register(&fakeProvider{enabled: true})
	defer ext.Reset()

	w := e.public(t, httptest.NewRequest("GET", "/account", nil))
	if w.Code != 200 || w.Body.String() != "dashboard" {
		t.Fatalf("dashboard route = %d %q", w.Code, w.Body)
	}
}

// bodyProbe calls onRead before the first byte of a request body is read.
type bodyProbe struct {
	io.Reader
	onRead func()
}

func (b *bodyProbe) Read(p []byte) (int, error) {
	if b.onRead != nil {
		b.onRead()
		b.onRead = nil
	}
	return b.Reader.Read(p)
}

func TestCreateJoinsTheAccountBeforeItsContentIsRead(t *testing.T) {
	e := newEnv(t, nil)
	fp := &fakeProvider{enabled: true, owner: "acct-xyz"}
	ext.Register(fp)
	defer ext.Reset()

	joined := -1
	req := httptest.NewRequest("POST", "/api/sites", &bodyProbe{strings.NewReader(`{"name":"n"}`), func() { joined = len(fp.created) }})
	req.Header.Set("Content-Type", "application/json")
	if w := e.public(t, req); w.Code != 201 {
		t.Fatalf("create = %d %s", w.Code, w.Body)
	}
	if joined != 1 || len(fp.created) != 1 {
		t.Errorf("linked %d time(s) when the body was first read and %d in all, want 1 and 1", joined, len(fp.created))
	}
}

func TestCreateEndsWhenTheSiteIsLockedMeanwhile(t *testing.T) {
	e := newEnv(t, nil)
	fp := &fakeProvider{enabled: true, owner: "acct-xyz"}
	ext.Register(fp)
	defer ext.Reset()

	var viewID string
	req := httptest.NewRequest("POST", "/api/sites", &bodyProbe{strings.NewReader(`{"name":"n"}`), func() {
		viewID = strings.TrimPrefix(fp.created[0], "acct-xyz:")
		site, err := e.st.ByViewID(viewID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.st.SetLock(site, &store.SiteLock{At: time.Now(), Reason: "account suspended", By: store.LockByAccount}); err != nil {
			t.Fatal(err)
		}
	}})
	req.Header.Set("Content-Type", "application/json")
	w := e.public(t, req)
	if w.Code != 403 || strings.Contains(w.Body.String(), "edit_password") {
		t.Fatalf("create = %d %s, want a refusal without a password", w.Code, w.Body)
	}
	if site, err := e.st.ByViewID(viewID); err != nil || site.Meta.Locked == nil {
		t.Errorf("err %v: the locked site must stay as it is", err)
	}
}

func TestCreateRefusedByTheAccountLeavesNoSite(t *testing.T) {
	e := newEnv(t, nil)
	fp := &fakeProvider{enabled: true, owner: "acct-xyz"}
	ext.Register(fp)
	defer ext.Reset()

	for _, tc := range []struct {
		err  error
		code int
	}{
		{&ext.CreateError{Status: 403, Msg: "your plan allows 1 site(s)"}, 403},
		{errors.New("disk full"), 503},
	} {
		fp.createdErr = tc.err
		if w := e.public(t, httptest.NewRequest("POST", "/api/sites", nil)); w.Code != tc.code {
			t.Errorf("%v: create = %d, want %d", tc.err, w.Code, tc.code)
		}
	}
	if sites, err := e.st.AllSites(); err != nil || len(sites) != 0 {
		t.Errorf("%d sites left (err %v), want none", len(sites), err)
	}
}

// A creation is bound to its owner until it ends: the site is in the owner's
// account before its content is read, so it can change hands meanwhile.
func TestCreateStopsWhenTheSiteChangesHandsMeanwhile(t *testing.T) {
	whole := multipartFile("index.html", "first owner")
	password := "--" + partBoundary + "\r\nContent-Disposition: form-data; name=\"view_password\"\r\n\r\nfirst-owner\r\n--" + partBoundary + "--\r\n"
	for _, tc := range []struct{ name, ctype, body string }{
		{"files", "multipart/form-data; boundary=" + partBoundary, whole},
		{"files, broken off", "multipart/form-data; boundary=" + partBoundary, whole[:len(whole)-len(partBoundary)-8]},
		{"settings in a form", "multipart/form-data; boundary=" + partBoundary, password},
		{"settings", "application/json", `{"view_password":"first-owner","mode":"viewer","spa_fallback":true}`},
		{"settings that are refused", "application/json", `{"mode":"none"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, nil)
			fp := &fakeProvider{enabled: true, owner: "acct-1"}
			ext.Register(fp)
			defer ext.Reset()

			var viewID string
			var after store.Meta
			req := httptest.NewRequest("POST", "/api/sites", &bodyProbe{strings.NewReader(tc.body), func() {
				viewID = strings.TrimPrefix(fp.created[0], "acct-1:")
				if _, err := e.st.TransferOwner(e.siteOf(t, viewID), "acct-1", "acct-3", nil, nil); err != nil {
					t.Fatal(err)
				}
				after = e.siteOf(t, viewID).Meta
			}})
			req.Header.Set("Content-Type", tc.ctype)
			w := e.public(t, req)
			if w.Code < 400 || strings.Contains(w.Body.String(), "edit_password") {
				t.Errorf("create = %d %s, want a refusal", w.Code, w.Body)
			}
			site, err := e.st.ByViewID(viewID)
			if err != nil {
				t.Fatalf("the new owner's site is gone: %v", err)
			}
			if !reflect.DeepEqual(site.Meta, after) {
				t.Errorf("meta.json changed:\n%+v\nwant\n%+v", site.Meta, after)
			}
			if files, err := e.st.ListFiles(site); err != nil || len(files) != 0 {
				t.Errorf("files = %v (%v), want none", files, err)
			}
		})
	}
}

// The plan's lifetime is on the site before its content is read: a creation
// that never finishes must not leave a site that lives forever.
func TestCreateStampsThePlansLifetimeBeforeItsContentIsRead(t *testing.T) {
	defer ext.Reset()
	for _, owner := range []string{"", "acct-1"} {
		e := newEnv(t, nil)
		ext.Reset()
		ext.Register(&fakeProvider{enabled: true, owner: owner, grant: ext.CreateGrant{MaxExpiryDays: 1}})
		var midway store.Meta
		var slow time.Duration
		create := func(body string) (int, store.Meta) {
			req := httptest.NewRequest("POST", "/api/sites", &bodyProbe{strings.NewReader(body), func() {
				sites, err := e.st.AllSites()
				if err != nil || len(sites) != 1 {
					t.Fatalf("%d sites (%v), want the one being created", len(sites), err)
				}
				midway = sites[0].Meta
				time.Sleep(slow)
			}})
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Sec-Fetch-Site", "same-origin")
			w := e.public(t, req)
			sites, err := e.st.AllSites()
			if err != nil || len(sites) != 1 {
				t.Fatalf("create = %d %s, %d sites (%v)", w.Code, w.Body, len(sites), err)
			}
			if err := e.st.Delete(sites[0]); err != nil {
				t.Fatal(err)
			}
			return w.Code, sites[0].Meta
		}

		code, m := create(`{"name":"n"}`)
		if midway.ExpiresAt == nil || !midway.ExpiryFromTier {
			t.Errorf("owner %q: expiry while the content is read = %v, want the plan's", owner, midway.ExpiresAt)
		}
		if code != 201 || m.ExpiresAt == nil || !m.ExpiryFromTier {
			t.Errorf("owner %q: create = %d, expiry %v, want the plan's", owner, code, m.ExpiresAt)
		}
		// The caller's own choice is judged as on a site without a date: any
		// date in the cap, one later than the stamp too, and "none" is the
		// plan's date.
		slow = 400 * time.Millisecond
		at := time.Now().Add(24*time.Hour + 250*time.Millisecond).UTC().Format(time.RFC3339Nano)
		if code, m = create(`{"expires_at":"` + at + `"}`); code != 201 || m.ExpiresAt == nil || m.ExpiryFromTier || m.ExpiresAt.Format(time.RFC3339Nano) != at {
			t.Errorf("owner %q: create with a date = %d, expiry %v (of the plan: %v), want %s", owner, code, m.ExpiresAt, m.ExpiryFromTier, at)
		}
		if code, m = create(`{"expires_at":null}`); code != 201 || m.ExpiresAt == nil || !m.ExpiryFromTier {
			t.Errorf("owner %q: create without an end = %d, expiry %v, want the plan's", owner, code, m.ExpiresAt)
		}
	}
}
