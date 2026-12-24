//go:build ee

package authn

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/account"
	"github.com/ittrail/sitebin.io/ee/eeconfig"
)

// switchedIssuer is an issuer that answers 503 while down is set.
func switchedIssuer(t *testing.T) (url string, down *atomic.Bool, asked *atomic.Int32) {
	t.Helper()
	down, asked = &atomic.Bool{}, &atomic.Int32{}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		if down.Load() {
			http.Error(w, "restarting", http.StatusServiceUnavailable)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"issuer": srv.URL, "authorization_endpoint": srv.URL + "/auth",
			"token_endpoint": srv.URL + "/token", "jwks_uri": srv.URL + "/jwks",
		})
	}))
	t.Cleanup(srv.Close)
	return srv.URL, down, asked
}

// The discovery is made for everybody who signs in after it, so the request
// that starts it does not decide it: one whose client is already gone
// completes it all the same.
func TestDiscoveryOutlivesTheRequestThatStartedIt(t *testing.T) {
	url, _, _ := switchedIssuer(t)
	m := NewOIDC(eeconfig.Config{OIDC: &eeconfig.GenericOIDC{Issuer: url, ClientID: "cid"}}, "https://sitebin.example")
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := m.AuthCodeURL(gone, account.OIDCProv, "s", "n", false); err != nil {
		t.Errorf("a request whose client is gone: %v", err)
	}
	if _, err := m.AuthCodeURL(context.Background(), account.OIDCProv, "s", "n", false); err != nil {
		t.Errorf("the next visitor: %v", err)
	}
}

// A provider that was down at the first sign-in is asked again, at most once
// every discoveryRetry; once it answered, it is not asked any more.
func TestFailedDiscoveryIsTriedAgain(t *testing.T) {
	url, down, asked := switchedIssuer(t)
	down.Store(true)
	p := genericOIDC(t, eeconfig.GenericOIDC{Issuer: url, ClientID: "cid"})
	now := time.Unix(1_700_000_000, 0)
	p.now = func() time.Time { return now }
	for range 3 {
		if p.init(context.Background()) == nil {
			t.Fatal("init succeeded against an issuer that is down")
		}
	}
	if n := asked.Load(); n != 1 {
		t.Errorf("asked %d times within the pause, want 1", n)
	}
	down.Store(false)
	if p.init(context.Background()) == nil {
		t.Error("asked again before the pause was over")
	}
	now = now.Add(discoveryRetry)
	for range 3 {
		if err := p.init(context.Background()); err != nil {
			t.Fatalf("after the pause: %v", err)
		}
	}
	if n := asked.Load(); n != 2 {
		t.Errorf("asked %d times in all, want 2", n)
	}
}
