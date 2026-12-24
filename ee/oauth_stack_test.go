//go:build ee

package ee

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ittrail/sitebin.io/ee/account"
	"github.com/ittrail/sitebin.io/internal/ext"
)

// stackSignIn is an instance that signs its people in through the stack: a
// gateway in front of the issuer, and the stack's answer about consent.
type stackSignIn struct {
	p   *provider
	mux *http.ServeMux
	iss *testIssuer
	con *consentStack
	// refuse, when set, answers a token request in the gateway's place.
	refuse atomic.Pointer[http.HandlerFunc]
	tokens atomic.Int32 // token requests the gateway got
	nonce  atomic.Value
}

func newStackSignIn(t *testing.T, throughGateway bool) *stackSignIn {
	t.Helper()
	s := &stackSignIn{iss: newTestIssuer(t), con: newConsentStack(t)}
	issue := func(w http.ResponseWriter, r *http.Request) {
		id := s.iss.sign(t, func(c map[string]any) {
			c["aud"], c["nonce"], c["typ"] = "sitebin-app", s.nonce.Load(), "ID"
		}, nil)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "token_type": "Bearer", "id_token": id})
	}
	gw := http.NewServeMux()
	srv := httptest.NewServer(gw)
	t.Cleanup(srv.Close)
	gw.HandleFunc("GET /api/v1/sitebin/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 s.iss.URL(),
			"authorization_endpoint": srv.URL + "/api/v1/sitebin/protocol/openid-connect/auth",
			"token_endpoint":         s.iss.URL() + "/token",
			"jwks_uri":               s.iss.URL() + "/jwks",
		})
	})
	gw.HandleFunc("POST /api/v1/sitebin/protocol/openid-connect/token", func(w http.ResponseWriter, r *http.Request) {
		s.tokens.Add(1)
		if h := s.refuse.Load(); h != nil {
			(*h)(w, r)
			return
		}
		if r.FormValue("client_id") != "sitebin-app" || r.FormValue("client_secret") != "s3cret+/=" || r.FormValue("grant_type") != "authorization_code" {
			t.Errorf("token request = %v", r.Form)
		}
		issue(w, r)
	})
	// The issuer hands tokens to whoever has a code: it asks nobody anything.
	issuerMux := s.iss.srv.Config.Handler
	s.iss.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			issue(w, r)
			return
		}
		issuerMux.ServeHTTP(w, r)
	})

	t.Setenv("SITEBIN_ACCOUNT_MODE", "accounts")
	t.Setenv("SITEBIN_OAUTH_OIDC_ISSUER", s.iss.URL())
	if throughGateway {
		t.Setenv("SITEBIN_OAUTH_OIDC_DISCOVERY_URL", srv.URL+"/api/v1/sitebin")
	}
	t.Setenv("SITEBIN_OAUTH_OIDC_CLIENT_ID", "sitebin-app")
	t.Setenv("SITEBIN_OAUTH_OIDC_CLIENT_SECRET", "s3cret+/=")
	t.Setenv("SITEBIN_STACK_URL", s.con.srv.URL)
	t.Setenv("SITEBIN_STACK_APP_ID", "sitebin")
	t.Setenv("SITEBIN_STACK_ADMIN_KEY", "padm_test")
	t.Setenv("SITEBIN_STACK_GDPR_SECRET", testGDPRSecret)
	s.p = newProvider()
	if err := initT(t, s.p, &fakeHost{dir: t.TempDir(), sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}); err != nil {
		t.Fatal(err)
	}
	s.mux = serveMux(s.p)
	return s
}

// signIn starts a sign-in at path and comes back with a code.
func (s *stackSignIn) signIn(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	w := serve(s.mux, httptest.NewRequest("GET", path, nil))
	to, err := url.Parse(w.Header().Get("Location"))
	if err != nil || w.Code != http.StatusSeeOther {
		t.Fatalf("start = %d %q", w.Code, w.Header().Get("Location"))
	}
	s.nonce.Store(to.Query().Get("nonce"))
	r := httptest.NewRequest("GET", "/account/auth/oidc/callback?code=c&state="+to.Query().Get("state"), nil)
	for _, c := range w.Result().Cookies() {
		r.AddCookie(c)
	}
	return serve(s.mux, r)
}

func (s *stackSignIn) signedIn(w *httptest.ResponseRecorder) bool {
	for _, c := range w.Result().Cookies() {
		if c.Name == s.p.sessions.Name() && c.Value != "" {
			return true
		}
	}
	return false
}

func (s *stackSignIn) hasAccount(t *testing.T) bool {
	t.Helper()
	_, err := s.p.accounts.ByOAuth(account.OIDCProv, testSubject)
	if err != nil && !errors.Is(err, account.ErrNotFound) {
		t.Fatal(err)
	}
	return err == nil
}

func gatewayAnswer(status int, code, desc string) *http.HandlerFunc {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]string{"error": code, "error_description": desc})
	})
	return &h
}

func TestStackSignInRedeemsItsCodeAtTheGateway(t *testing.T) {
	s := newStackSignIn(t, true)
	if w := s.signIn(t, "/account/auth/oidc"); !s.signedIn(w) || !s.hasAccount(t) {
		t.Fatalf("sign-in = %d %s", w.Code, w.Body)
	}
	if n := s.tokens.Load(); n != 1 {
		t.Errorf("the gateway got %d token requests, want 1", n)
	}
}

// The gateway refuses the tokens of a person whose consent is outstanding.
// They go through its consent page once more, and not in a circle.
func TestStackSignInGoesBackForConsent(t *testing.T) {
	s := newStackSignIn(t, true)
	s.refuse.Store(gatewayAnswer(403, "access_denied", "consent_required"))
	w := s.signIn(t, "/account/auth/oidc")
	again := w.Header().Get("Location")
	if w.Code != http.StatusSeeOther || !strings.HasPrefix(again, "/account/auth/oidc?") || s.signedIn(w) {
		t.Fatalf("refused for consent = %d to %q", w.Code, again)
	}
	if n := s.tokens.Load(); n != 1 {
		t.Errorf("one code was sent %d times", n)
	}
	w = s.signIn(t, again)
	if w.Header().Get("Location") != "" || !strings.Contains(w.Body.String(), "accept") || s.signedIn(w) {
		t.Fatalf("refused twice = %d to %q: %s", w.Code, w.Header().Get("Location"), w.Body)
	}
	if s.hasAccount(t) {
		t.Error("an account was created without consent")
	}
	s.refuse.Store(nil)
	if w := s.signIn(t, again); !s.signedIn(w) {
		t.Errorf("sign-in after the consent = %d %s", w.Code, w.Body)
	}
}

func TestStackSignInSaysThatNobodyNewIsLetIn(t *testing.T) {
	s := newStackSignIn(t, true)
	s.refuse.Store(gatewayAnswer(403, "access_denied", "Registration is currently closed for this application"))
	w := s.signIn(t, "/account/auth/oidc")
	if w.Header().Get("Location") != "" || !strings.Contains(w.Body.String(), "closed") || s.signedIn(w) || s.hasAccount(t) {
		t.Fatalf("closed registration = %d to %q: %s", w.Code, w.Header().Get("Location"), w.Body)
	}
}

// A new account needs the stack's word that consent was given, whatever way
// the person signed in. An account that exists does not wait for the stack.
func TestANewStackAccountNeedsConsent(t *testing.T) {
	for _, through := range []bool{true, false} {
		t.Run(fmt.Sprintf("through the gateway %v", through), func(t *testing.T) {
			s := newStackSignIn(t, through)
			s.con.answer(200, outstandingBody)
			w := s.signIn(t, "/account/auth/oidc")
			again := w.Header().Get("Location")
			if !strings.HasPrefix(again, "/account/auth/oidc?") || s.signedIn(w) || s.hasAccount(t) {
				t.Fatalf("consent outstanding = %d to %q", w.Code, again)
			}
			if w := s.signIn(t, again); w.Header().Get("Location") != "" || s.signedIn(w) || s.hasAccount(t) {
				t.Fatalf("outstanding twice = %d to %q", w.Code, w.Header().Get("Location"))
			}
			s.con.answer(503, `{}`)
			if w := s.signIn(t, "/account/auth/oidc"); w.Header().Get("Location") != "" || s.signedIn(w) || s.hasAccount(t) {
				t.Fatalf("no answer = %d to %q", w.Code, w.Header().Get("Location"))
			}
			s.con.answer(200, completeBody)
			if w := s.signIn(t, "/account/auth/oidc"); !s.signedIn(w) || !s.hasAccount(t) {
				t.Fatalf("consent given = %d %s", w.Code, w.Body)
			}

			// The account exists now: a stack that is down does not keep them out.
			s.p.consent.forget(testSubject)
			s.con.answer(503, `{}`)
			if w := s.signIn(t, "/account/auth/oidc"); !s.signedIn(w) {
				t.Fatalf("an existing account, the stack down = %d %s", w.Code, w.Body)
			}
		})
	}
}
