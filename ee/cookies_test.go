//go:build ee

package ee

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/ext"
)

// tlsHost is a host whose instance is reached over TLS.
type tlsHost struct{ *fakeHost }

func (tlsHost) HTTPOnly() bool { return false }

// The account pages' own cookies can be set by this host alone, and one under
// their bare name counts for nothing.
func TestAccountCookiesBelongToThisHost(t *testing.T) {
	t.Setenv("SITEBIN_ACCOUNT_MODE", "accounts")
	t.Setenv("SITEBIN_OAUTH_GOOGLE_CLIENT_ID", "gid")
	t.Setenv("SITEBIN_OAUTH_GOOGLE_CLIENT_SECRET", "gsecret")
	p := newProvider()
	if err := initT(t, p, tlsHost{&fakeHost{dir: t.TempDir(), sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}}); err != nil {
		t.Fatal(err)
	}
	mux := serveMux(p)

	set := map[string]string{
		"/account/auth/google":            oauthCookie,
		"/account/adopt?site=example.com": returnCookie,
	}
	for path, name := range set {
		w := serve(mux, httptest.NewRequest("GET", path, nil))
		c := cookieNamed(w, "__Host-"+name)
		if c == nil {
			t.Errorf("%s set %v, want __Host-%s", path, w.Result().Cookies(), name)
			continue
		}
		if c.Path != "/" || c.Domain != "" || !c.Secure || !c.HttpOnly {
			t.Errorf("%s: %+v does not meet the prefix's terms", path, c)
		}
	}

	state := p.oauthSigner().Sign("google|state1|nonce1", time.Now(), time.Minute)
	callback := func(name string) string {
		r := httptest.NewRequest("GET", "/account/auth/google/callback?state=state1&error=stop", nil)
		r.AddCookie(&http.Cookie{Name: name, Value: state})
		return serve(mux, r).Body.String()
	}
	if body := callback(oauthCookie); !strings.Contains(body, "session expired") {
		t.Errorf("a state under the bare name was read: %s", body)
	}
	if body := callback("__Host-" + oauthCookie); !strings.Contains(body, "reported an error") {
		t.Errorf("the instance's own state was refused: %s", body)
	}
}
