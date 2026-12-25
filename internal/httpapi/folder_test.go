package httpapi

import (
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

// The folder Caddy serves is the one authz names in siteHeader, on a
// generated address as on a custom domain. These tests hold authz to the half
// the Caddyfile relies on: whoever it admits, it names a folder; whoever it
// refuses, it names none; and what a client sends changes neither.

// forgedFolder are the client's copies of the headers that name what Caddy
// serves. Caddy removes them before it asks; authz must not read them either.
// (X-Sitebin-View is the one authz reads: Caddy sets it for a path view.)
func forgedFolder(id string) map[string]string {
	return map[string]string{
		siteHeader: id, stripHeader: "/x", mountHeader: "/x", notFoundHeader: "/index.html",
		typeHeader: "text/evil", cacheHeader: "public", upstreamHeader: "evil.test:80",
		canonicalHeader: "https://evil.test/",
	}
}

func TestAuthzNamesTheFolderOfEveryAdmittedAddress(t *testing.T) {
	withContainers(t, &fakeRuntime{})
	e := newEnv(t, nil)
	pages := map[string]string{"index.html": "x"}
	other := e.createSite(t, nil, pages)
	sites := map[string]createResp{
		"a web server site":  e.createSite(t, nil, pages),
		"a single-page app":  e.createSite(t, map[string]string{"spa": "true"}, pages),
		"a File viewer site": e.createSite(t, map[string]string{"mode": "viewer"}, map[string]string{"a.pdf": "x"}),
		"an empty site":      e.createSite(t, nil, nil),
	}
	for name, c := range sites {
		site, err := e.st.ByViewID(c.ID)
		if err != nil {
			t.Fatal(err)
		}
		domain := c.ID + ".example.com"
		if err := e.st.AddDomain(site, domain); err != nil {
			t.Fatal(err)
		}
		for _, host := range []string{c.ID + "." + e.cfg.ViewDomain, domain} {
			for _, uri := range []string{"/", "/nothing", "/x/../index.html"} {
				w := openPage(t, e, host, uri, "", nil)
				if w.Code != 200 || hdr(w, siteHeader) != c.ID {
					t.Errorf("%s at %s%s: %d naming %q, want 200 naming its own folder %q", name, host, uri, w.Code, hdr(w, siteHeader), c.ID)
				}
				got := openPage(t, e, host, uri, "", forgedFolder(other.ID))
				if got.Code != w.Code || !maps.EqualFunc(got.Header(), w.Header(), equalValues) {
					t.Errorf("%s at %s%s, a client names a folder: %d %v, without it %d %v", name, host, uri, got.Code, got.Header(), w.Code, w.Header())
				}
			}
		}
	}
}

func equalValues(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestAuthzNamesNoFolderWhenItRefuses(t *testing.T) {
	e := newEnv(t, nil)
	open := e.createSite(t, nil, map[string]string{"index.html": "x"})
	past := time.Now().Add(-time.Hour)
	refused := map[string]struct {
		status int
		set    func(*store.Site) error
	}{
		"a locked site": {410, func(s *store.Site) error {
			_, err := e.st.SetLock(s, &store.SiteLock{At: time.Now(), By: store.LockByAdmin})
			return err
		}},
		"an expired site": {410, func(s *store.Site) error {
			return e.st.Update(s, func(m *store.Meta) error { m.ExpiresAt = &past; return nil })
		}},
		"a protected site": {401, func(s *store.Site) error {
			return e.st.Update(s, func(m *store.Meta) error { m.ViewPasswordProtected = true; return nil })
		}},
		"an address that is off": {404, func(s *store.Site) error {
			if err := e.st.AddDomain(s, "off.example.com"); err != nil {
				return err
			}
			return e.st.SetViewAddress(s, store.ViewOff, "", 0)
		}},
		"an address that redirects": {301, func(s *store.Site) error {
			if err := e.st.AddDomain(s, "to.example.com"); err != nil {
				return err
			}
			return e.st.SetViewAddress(s, store.ViewRedirect, "to.example.com", 301)
		}},
		"a compose file": {404, func(s *store.Site) error { return nil }},
	}
	for name, r := range refused {
		c := e.createSite(t, nil, map[string]string{"index.html": "x"})
		site, err := e.st.ByViewID(c.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.set(site); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		uri := "/"
		if name == "a compose file" {
			uri = "/" + store.ComposeFile
		}
		for _, forged := range []map[string]string{nil, forgedFolder(open.ID), forgedFolder(c.ID)} {
			w := openPage(t, e, c.ID+"."+e.cfg.ViewDomain, uri, "", forged)
			if w.Code != r.status {
				t.Errorf("%s, a client names %q: %d, want %d", name, forged[siteHeader], w.Code, r.status)
			}
			for _, h := range []string{siteHeader, stripHeader, mountHeader, notFoundHeader, upstreamHeader} {
				if v, ok := w.Header()[http.CanonicalHeaderKey(h)]; ok {
					t.Errorf("%s, a client names %q: refused, but the answer has %s %q", name, forged[siteHeader], h, v)
				}
			}
		}
	}
	w := openPage(t, e, "zzzzzzzzzzzzzzzzzzzzzzzzzz."+e.cfg.ViewDomain, "/", "", forgedFolder(open.ID))
	if w.Code != 404 || hdr(w, siteHeader) != "" {
		t.Errorf("an address of no site: %d naming %q", w.Code, hdr(w, siteHeader))
	}
}

// Every port of an app beyond its first has a generated address of its own,
// whose label is no site's id. authz names the app's folder there as well,
// and only that folder holds the trust marker that picks the security
// headers: read from the label, a trusted app's further addresses would get
// an untrusted site's.
func TestAFurtherAddressOfAnAppNamesTheAppsFolder(t *testing.T) {
	withContainers(t, &fakeRuntime{})
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"mode": "container"}, nil)
	running(t, e, c.ID, ext.ContainerService{Name: "app", Host: serviceHost(c.ID, "app"), Ports: []int{3000, 3001}})
	if err := e.api.SiteService().SyncContainerEndpoints(c.ID, []string{"app:3000", "app:3001"}); err != nil {
		t.Fatal(err)
	}
	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetTrusted(site, true); err != nil {
		t.Fatal(err)
	}
	if n := len(site.Meta.Addresses); n != 2 || site.Meta.Addresses[0].Label != c.ID || site.Meta.Addresses[1].Label == c.ID {
		t.Fatalf("addresses %+v, want the app's own and a further one", site.Meta.Addresses)
	}
	folder := func(id string) string { return filepath.Join(e.st.Root(), "sites", id, "files") }
	for _, a := range site.Meta.Addresses {
		w := openPage(t, e, a.Label+"."+e.cfg.ViewDomain, "/", "", forgedFolder(a.Label))
		want := serviceHost(c.ID, "app") + strings.TrimPrefix(a.Endpoint, "app")
		if w.Code != 200 || hdr(w, upstreamHeader) != want {
			t.Fatalf("%s: %d to %q, want %q", a.Endpoint, w.Code, hdr(w, upstreamHeader), want)
		}
		if _, err := os.Stat(filepath.Join(folder(hdr(w, siteHeader)), store.TrustedMarker)); hdr(w, siteHeader) != c.ID || err != nil {
			t.Errorf("%s: authz names the folder of %q (%v), want the trusted app's %q", a.Endpoint, hdr(w, siteHeader), err, c.ID)
		}
	}
	if _, err := os.Stat(folder(site.Meta.Addresses[1].Label)); !os.IsNotExist(err) {
		t.Errorf("the further address's label names a folder: %v", err)
	}
}
