package httpapi

import (
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/internal/store"
)

// Browser caching: the Cache-Control value authz hands Caddy.

const (
	revalidate = "public, max-age=0, must-revalidate"
	immutable  = "public, max-age=31536000, immutable"
)

func TestFingerprinted(t *testing.T) {
	for _, p := range []string{
		"/assets/index-BqCz7v8e.js",                                      // Vite
		"/static/js/main.8f9e7d6a.js",                                    // create-react-app / webpack
		"/main.3f9a1c2b4d5e6f70.js",                                      // Angular
		"/_expo/static/js/web/entry-3fa9d0c1e2b4a5f60718293a4b5c6d7e.js", // Expo
		"/assets/logo.a1b2c3d4.png",
		"/_next/static/chunks/pages/index.js", // Next keeps the whole tree content-addressed
		"/_next/static/xY3_abcDEF12/_buildManifest.js",
		"/_app/immutable/entry/start.js", // SvelteKit
		// Astro and Nuxt keep their whole build output hashed in one folder,
		// and a quarter of Vite's 8-character hashes carry no digit.
		"/_astro/index.DfSBlnLq.css",
		"/docs/_astro/hoisted.BfKdAxWq.js", // a site under a base path
		"/_nuxt/entry.CjdHkWoU.js",
		"/v/abcdefghijklmnopqrstuvwxyz/assets/index-BqCz7v8e.js",
		"/3f9a1c2b4d5e6f70a1b2.png", // webpack asset modules: [hash][ext]
	} {
		if !fingerprinted(p) {
			t.Errorf("fingerprinted(%q) = false, want true", p)
		}
	}
	for _, p := range []string{
		"/style.css", "/logo.png", "/js/app.js", "/app-settings.js",
		"/report2024.pdf", "/q3-report2024.pdf", "/photo-20240101.jpg",
		"/jquery-3.7.1.min.js", "/bootstrap.bundle.min.js", "/fonts/inter-variable.woff2",
		"/assets/index-AbCdEfGh.js", // no digit: indistinguishable from a word, so not trusted
		"/deadbeef.js",              // a bare name must be a long hash
		"/cafe2024.jpg",
		"/next/static/app.js",
	} {
		if fingerprinted(p) {
			t.Errorf("fingerprinted(%q) = true, want false — a hand-named file would be cached for a year", p)
		}
	}
}

func TestCacheControl(t *testing.T) {
	cases := []struct {
		policy, path  string
		file, private bool
		want          string
	}{
		// auto: pages revalidate, hashed bundles are immutable, the rest revalidates.
		{"", "/", false, false, revalidate},
		{"", "/index.html", true, false, revalidate},
		{"", "/about", false, false, revalidate},
		{"", "/data.json", true, false, revalidate},
		// Nuxt's builds/latest.json lives in its hashed folder and changes
		// with every build: data always revalidates, wherever it is.
		{"", "/_nuxt/builds/latest.json", true, false, revalidate},
		// electron-updater's feed is YAML, polled under one name: data too.
		{"year", "/stable/latest.yml", true, false, revalidate},
		{"week", "/stable/latest-mac.YAML", true, false, revalidate},
		{"", "/_astro/index.DfSBlnLq.css", true, false, immutable},
		{"", "/assets/index-BqCz7v8e.js", true, false, immutable},
		{"", "/style.css", true, false, revalidate},
		// a hashed name that is not a file is the SPA fallback's index.html,
		// or a 404: never a year.
		{"", "/assets/index-BqCz7v8e.js", false, false, revalidate},
		{"revalidate", "/assets/index-BqCz7v8e.js", true, false, revalidate},
		{"hour", "/style.css", true, false, "public, max-age=3600"},
		{"day", "/logo.png", true, false, "public, max-age=86400"},
		{"week", "/assets/index-BqCz7v8e.js", true, false, "public, max-age=604800"},
		{"year", "/style.css", true, false, "public, max-age=31536000"},
		{"year", "/index.html", true, false, revalidate},
		{"year", "/missing.css", false, false, revalidate},
		{"off", "/style.css", true, false, ""},
		// immutable is a rule's: a year, marked immutable — files only, and
		// never a page or data.
		{"immutable", "/stable/app.exe", true, false, immutable},
		{"immutable", "/stable/latest.yml", true, false, revalidate},
		{"immutable", "/stable/app.exe", false, false, revalidate},
		{"off", "/", false, false, ""},
		// a view password keeps shared caches out.
		{"", "/assets/index-BqCz7v8e.js", true, true, "private, max-age=31536000, immutable"},
		{"", "/", false, true, "private, max-age=0, must-revalidate"},
		{"day", "/logo.png", true, true, "private, max-age=86400"},
	}
	for _, c := range cases {
		if got := cacheControl(c.policy, c.path, c.file, c.private); got != c.want {
			t.Errorf("cacheControl(%q, %q, file=%v, private=%v) = %q, want %q", c.policy, c.path, c.file, c.private, got, c.want)
		}
	}
}

func TestCleanCachePolicy(t *testing.T) {
	for in, want := range map[string]string{"": "", "auto": "", "AUTO": "", " day ": "day", "off": "off", "revalidate": "revalidate", "year": "year"} {
		got, err := store.CleanCachePolicy(in)
		if err != nil || got != want {
			t.Errorf("CleanCachePolicy(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := store.CleanCachePolicy("forever"); err == nil {
		t.Error("an unknown policy was accepted")
	}
}

// authz hands Caddy the value for a file site that passed the gate, and for
// nothing else.
func TestAuthzSendsCacheControl(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x", "assets/index-BqCz7v8e.js": "js", "style.css": "css"})
	host := c.ID + ".sitebin.example"
	get := func(uri string) string {
		w := e.internal(t, authzReq(host, uri, ""))
		if w.Code != 200 {
			t.Fatalf("authz %s: %d", uri, w.Code)
		}
		return w.Header().Get(cacheHeader)
	}
	if got := get("/assets/index-BqCz7v8e.js?v=1"); got != immutable {
		t.Errorf("hashed bundle: %q", got)
	}
	if got := get("/style.css"); got != revalidate {
		t.Errorf("hand-named file: %q", got)
	}
	if got := get("/"); got != revalidate {
		t.Errorf("page: %q", got)
	}
	if got := get("/assets/index-Zz9Yy8Xx.js"); got != revalidate {
		t.Errorf("a hashed name that does not exist: %q", got)
	}
	if got := get("/assets/%69ndex-BqCz7v8e.js"); got != immutable {
		t.Errorf("percent-encoded path: %q", got)
	}
	if got := get("/../../../../etc/passwd"); got != revalidate {
		t.Errorf("a path out of the site: %q", got)
	}

	edit := editIDFrom(t, c.EditURL)
	if w := e.public(t, jsonReq("PUT", "/api/sites/"+edit, `{"cache":"off"}`, c.EditPassword)); w.Code != 200 {
		t.Fatalf("set off: %d %s", w.Code, w.Body)
	}
	if got := get("/style.css"); got != "" {
		t.Errorf("off still sends %q", got)
	}

	// The gate page is never cached: no value on a 401.
	if w := e.public(t, jsonReq("PUT", "/api/sites/"+edit, `{"cache":"day","view_password":"sesame"}`, c.EditPassword)); w.Code != 200 {
		t.Fatalf("set day + password: %d %s", w.Code, w.Body)
	}
	w := e.internal(t, authzReq(host, "/style.css", ""))
	if w.Code != 401 || w.Header().Get(cacheHeader) != "" {
		t.Errorf("gate: %d %q", w.Code, w.Header().Get(cacheHeader))
	}

	// Path views name the same files under /v/<id>/.
	req := httptest.NewRequest("GET", "/internal/authz", nil)
	e2 := newEnv(t, map[string]string{"SITEBIN_VIEW_ACCESS": "path"})
	c2 := e2.createSite(t, nil, map[string]string{"assets/index-BqCz7v8e.js": "js"})
	req.Header.Set("X-Sitebin-View", c2.ID)
	req.Header.Set("X-Forwarded-Uri", "/v/"+c2.ID+"/assets/index-BqCz7v8e.js")
	if got := e2.internal(t, req).Header().Get(cacheHeader); got != immutable {
		t.Errorf("path view: %q", got)
	}
}

// TestCacheValueNeverBringsADeletedSiteBack: authz loaded the site, then a
// delete removed its folder before the cache check ran. Asking whether the
// path is a file must not create the folder again — a folder without
// meta.json is an orphan nothing cleans up.
func TestCacheValueNeverBringsADeletedSiteBack(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"assets/index-BqCz7v8e.js": "js"})
	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.Delete(site); err != nil {
		t.Fatal(err)
	}
	if got := e.api.cacheValue(site, "/assets/index-BqCz7v8e.js", ""); got != revalidate {
		t.Errorf("a deleted site's file: %q, want a page's value", got)
	}
	if _, err := os.Stat(site.FilesDir()); !os.IsNotExist(err) {
		t.Fatalf("the deleted site's folder is back (stat: %v)", err)
	}
}

// TestCacheValueAsksTheServedFolder: in viewer mode files/ holds the
// generated wrapper and the owner's files under _raw/, and the wrapper
// fetches /_raw/<name> — the path the file server sees is under files/.
func TestCacheValueAsksTheServedFolder(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"mode": "viewer"}, map[string]string{"report-BqCz7v8e.js": "js"})
	host := c.ID + ".sitebin.example"
	get := func(uri string) string {
		w := e.internal(t, authzReq(host, uri, ""))
		if w.Code != 200 {
			t.Fatalf("authz %s: %d", uri, w.Code)
		}
		return w.Header().Get(cacheHeader)
	}
	if got := get("/_raw/report-BqCz7v8e.js"); got != immutable {
		t.Errorf("a hashed file the viewer fetches: %q", got)
	}
	if got := get("/report-BqCz7v8e.js"); got != revalidate {
		t.Errorf("a name the file server does not serve: %q", got)
	}
}

func TestCacheSettingThroughTheAPI(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"cache": "week"}, map[string]string{"index.html": "x"})
	edit := editIDFrom(t, c.EditURL)
	w := e.public(t, authed(httptest.NewRequest("GET", "/api/sites/"+edit, nil), c.EditPassword))
	if !strings.Contains(w.Body.String(), `"cache":"week"`) {
		t.Errorf("multipart create did not set the policy: %s", w.Body)
	}
	if w := e.public(t, jsonReq("PUT", "/api/sites/"+edit, `{"cache":"forever"}`, c.EditPassword)); w.Code != 400 {
		t.Errorf("unknown policy: %d", w.Code)
	}
	w = e.public(t, jsonReq("PUT", "/api/sites/"+edit, `{"cache":"auto"}`, c.EditPassword))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"cache":"auto"`) {
		t.Errorf("auto: %d %s", w.Code, w.Body)
	}
	site, _ := e.st.ByViewID(c.ID)
	if site.Meta.Cache != "" {
		t.Errorf("auto must be stored as the default, got %q", site.Meta.Cache)
	}
}

// MCP sets the policy through update_site, and a result carries it only when
// it is not auto, so every other result keeps the shape clients cached.
func TestMCPCachePolicy(t *testing.T) {
	e := newEnv(t, nil)
	cs := mcpClient(t, e, nil)
	editID, pw := mcpCreate(t, cs, "hi")
	res := mcpCall(t, cs, "get_site", map[string]any{"edit_id": editID, "edit_password": pw})
	if strings.Contains(mcpText(res), `"cache"`) {
		t.Errorf("an auto site's result carries cache: %s", mcpText(res))
	}
	res = mcpCall(t, cs, "update_site", map[string]any{"edit_id": editID, "edit_password": pw, "settings": map[string]any{"cache": "year"}})
	if res.IsError || !strings.Contains(mcpText(res), `"cache":"year"`) {
		t.Errorf("update_site cache: %v %s", res.IsError, mcpText(res))
	}
	res = mcpCall(t, cs, "update_site", map[string]any{"edit_id": editID, "edit_password": pw, "settings": map[string]any{"cache": "never"}})
	if !res.IsError || !strings.Contains(mcpText(res), "auto, revalidate, hour, day, week, year or off") {
		t.Errorf("a bad policy must say which exist: %v %s", res.IsError, mcpText(res))
	}
}

// A dotfile's name is all extension (".env": base ".env", ext ".env"), so
// nothing is left to split. It used to panic authz with a slice out of range,
// and Caddy answered 502 for every existing .env, .htaccess or .DS_Store.
func TestFingerprintedDotfiles(t *testing.T) {
	for _, p := range []string{"/.env", "/_raw/.env", "/a/.htaccess", "/.DS_Store", "/.gitignore", "/.", "/"} {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("fingerprinted(%q) panicked: %v", p, r)
				}
			}()
			if fingerprinted(p) {
				t.Errorf("fingerprinted(%q) = true, want false", p)
			}
		}()
	}
}

// The compose file holds a container project's secrets and stays in the
// site's root when the site leaves Container mode: no file mode serves it —
// web server, SPA, the File viewer's /_raw/ copy — however the path is
// written, while every other file is served as before.
func TestAuthzNeverServesTheComposeFile(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{
		"index.html": "x", "data/app.db": "db",
		"sitebin-container-compose.yaml": "services:\n  app:\n    image: alpine-node-22\n    environment:\n      KEY: secret\n",
	})
	host := c.ID + ".sitebin.example"
	edit := editIDFrom(t, c.EditURL)
	code := func(uri string) int { return e.internal(t, authzReq(host, uri, "")).Code }
	check := func(mode string) {
		t.Helper()
		for _, uri := range []string{
			"/sitebin-container-compose.yaml",
			"/sitebin-container-compose.yaml?download=1",
			"/sitebin-container-compose%2Eyaml",
			"/data/../sitebin-container-compose.yaml",
			"//sitebin-container-compose.yaml",
			"/_raw/sitebin-container-compose.yaml",
		} {
			if got := code(uri); got != 404 {
				t.Errorf("%s: %s = %d, want 404", mode, uri, got)
			}
		}
		if got := code("/index.html"); got != 200 {
			t.Errorf("%s: an ordinary file = %d, want 200", mode, got)
		}
	}
	check("web server")
	if w := e.public(t, jsonReq("PUT", "/api/sites/"+edit, `{"spa_fallback":true}`, c.EditPassword)); w.Code != 200 {
		t.Fatalf("spa: %d %s", w.Code, w.Body)
	}
	check("spa")
	if w := e.public(t, jsonReq("PUT", "/api/sites/"+edit, `{"mode":"viewer"}`, c.EditPassword)); w.Code != 200 {
		t.Fatalf("viewer: %d %s", w.Code, w.Body)
	}
	if got := code("/_raw/data/app.db"); got != 200 {
		t.Errorf("viewer: another raw file = %d, want 200", got)
	}
	code = func(uri string) int { return e.internal(t, authzReq(host, uri, "")).Code }
	for _, uri := range []string{"/_raw/sitebin-container-compose.yaml", "/sitebin-container-compose.yaml"} {
		if got := code(uri); got != 404 {
			t.Errorf("viewer: %s = %d, want 404", uri, got)
		}
	}

	// A path view names the same file under /v/<id>/.
	e2 := newEnv(t, map[string]string{"SITEBIN_VIEW_ACCESS": "path"})
	c2 := e2.createSite(t, nil, map[string]string{"index.html": "x", "sitebin-container-compose.yaml": "services: {}\n"})
	view := "/v/" + c2.ID
	pathView := func(uri string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/internal/authz", nil)
		req.Header.Set("X-Sitebin-View", c2.ID)
		req.Header.Set("X-Forwarded-Uri", uri)
		return e2.internal(t, req)
	}
	checkUnder(t, "path view", view, pathView)

	// So does a custom domain with a path.
	e3 := mountEnv(t)
	e3.ownedSite(t, "u1", map[string]string{"index.html": "root"}, "client.example.org")
	e3.ownedSite(t, "u1", map[string]string{"index.html": "x", "sitebin-container-compose.yaml": "services: {}\n"}, "client.example.org/docs")
	checkUnder(t, "domain with a path", "/docs", func(uri string) *httptest.ResponseRecorder {
		return e3.internal(t, authzReq("client.example.org", uri, ""))
	})
}

// checkUnder asks for the compose file of a site under prefix in every
// spelling, and for its start page.
func checkUnder(t *testing.T, name, prefix string, ask func(uri string) *httptest.ResponseRecorder) {
	t.Helper()
	const file = "sitebin-container-compose.yaml"
	first := prefix[:2] + "%" + strconv.FormatInt(int64(prefix[2]), 16) + prefix[3:] // one letter escaped
	for _, uri := range []string{
		prefix + "/" + file,
		prefix + "//" + file,
		prefix + "/./" + file,
		prefix + "/x/../" + file,
		prefix + "/_raw/" + file,
		prefix + "/_raw//" + file,
		"/" + prefix + "/" + file,
		"/" + prefix + "//_raw/" + file,
		"/." + prefix + "/" + file,
		"/x/.." + prefix + "/" + file,
		"/%2e" + prefix + "/" + file,
		"/x/%2e%2e" + prefix + "/" + file,
		prefix + "/%2e%2e" + prefix + "/" + file,
		prefix + "%2F" + file,
		prefix + "/%2F" + file,
		first + "/" + file,
		"/" + first + "//" + file,
	} {
		if w := ask(uri); w.Code != 404 {
			t.Errorf("%s: %s = %d, want 404", name, uri, w.Code)
		}
	}
	for _, uri := range []string{prefix + "/", prefix + "/index.html", "/" + prefix + "//index.html", first + "/index.html?a=/../b"} {
		if w := ask(uri); w.Code != 200 {
			t.Errorf("%s: %s = %d, want 200", name, uri, w.Code)
		}
	}
}

// What authz decides about is what the file server serves: it strips the
// prefix from the path before that is decoded, so a path that only decodes to
// one under the prefix is another file there.
func TestPathInSite(t *testing.T) {
	for _, c := range []struct {
		uri, prefix, path string
		ok                bool
	}{
		{"/a/b", "", "/a/b", true},
		{"//a/./b/../c/", "", "/a/c/", true},
		{"/x/%2e%2e/a", "", "/a", true},
		{"/docs/", "/docs", "/", true},
		{"/docs/a/b?x=/docs/..", "/docs", "/a/b", true},
		{"//docs//a//b/", "/docs", "/a/b/", true},
		{"/docs/a%2Fb", "/docs", "/a/b", true},
		{"/docs/a%20b/%C3%BC", "/docs", "/a b/\u00fc", true},
		{"/d%6Fcs/a", "/docs", "/a", true},
		{"/x/../docs/a", "/docs", "/a", true},
		{"/x/%2e%2e/docs/a", "/docs", "/a", false},
		{"/docs/%2e%2e/docs/a", "/docs", "/a", false},
		{"/%2Fdocs/a", "/docs", "/a", false},
		{"/docs%2Fa", "/docs", "/a", true},
		{"/other", "/docs", "/other", false},
		{"no path", "/docs", "/", false},
	} {
		if p, ok := pathInSite(c.uri, c.prefix); ok != c.ok || ok && p != c.path {
			t.Errorf("pathInSite(%q, %q) = %q, %v; want %q, %v", c.uri, c.prefix, p, ok, c.path, c.ok)
		}
	}
}

func TestCacheRulesDecideForFiles(t *testing.T) {
	m := store.Meta{Cache: store.CacheRevalidate, CacheRules: []store.CacheRule{
		{Pattern: "stable/latest*", Cache: store.CacheRevalidate},
		{Pattern: "stable/*", Cache: store.CacheImmutable},
		{Pattern: "*.dmg", Cache: store.CacheDay},
		{Pattern: "nocache/*", Cache: store.CacheOff},
	}}
	file := func(p string) served { return served{path: p, rel: strings.TrimPrefix(p, "/"), isFile: true} }
	for _, c := range []struct {
		f    served
		want string
	}{
		{file("/stable/Example-App-Setup-1.0.0.exe"), immutable},
		{file("/stable/latest-mac.zip"), revalidate},
		{file("/beta/Example-App.dmg"), "public, max-age=86400"},
		{file("/nocache/a.bin"), ""},
		{file("/other.bin"), revalidate}, // no rule: the site's policy
		// A rule never makes a page or data long-lived.
		{file("/stable/latest.json"), revalidate},
		{file("/stable/SHA256SUMS"), revalidate},
		{file("/stable/index.html"), revalidate},
		{served{path: "/stable/missing.exe", rel: "stable/missing.exe"}, revalidate},
	} {
		if got := siteCacheControl(m, c.f); got != c.want {
			t.Errorf("%s: %q, want %q", c.f.path, got, c.want)
		}
	}
	// A rule matches when the site's policy is off.
	m.Cache = store.CacheOff
	if got := siteCacheControl(m, file("/stable/app.exe")); got != immutable {
		t.Errorf("site off, rule immutable: %q", got)
	}
	if got := siteCacheControl(m, file("/other.bin")); got != "" {
		t.Errorf("site off, no rule: %q", got)
	}
	// In viewer mode the files sit under _raw/; a rule names them as the
	// owner does.
	m = store.Meta{Mode: store.ModeViewer, CacheRules: []store.CacheRule{{Pattern: "stable/*.exe", Cache: store.CacheImmutable}}}
	if got := siteCacheControl(m, file("/_raw/stable/app.exe")); got != immutable {
		t.Errorf("viewer: %q", got)
	}
}

func TestCacheRulesThroughTheAPI(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x", "stable/app.exe": "MZ", "stable/latest.yml": "v: 1"})
	edit := editIDFrom(t, c.EditURL)
	w := e.public(t, jsonReq("PUT", "/api/sites/"+edit, `{"cache_rules":[{"pattern":"stable/*","cache":"immutable"}]}`, c.EditPassword))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"cache_rules":[{"pattern":"stable/*","cache":"immutable"}]`) {
		t.Fatalf("set rules: %d %s", w.Code, w.Body)
	}
	host := c.ID + ".sitebin.example"
	if got := e.internal(t, authzReq(host, "/stable/app.exe", "")).Header().Get(cacheHeader); got != immutable {
		t.Errorf("installer: %q", got)
	}
	if got := e.internal(t, authzReq(host, "/stable/latest.yml", "")).Header().Get(cacheHeader); got != revalidate {
		t.Errorf("feed: %q", got)
	}
	if w := e.public(t, jsonReq("PUT", "/api/sites/"+edit, `{"cache_rules":[{"pattern":"/abs","cache":"year"}]}`, c.EditPassword)); w.Code != 400 || !strings.Contains(w.Body.String(), "leading") {
		t.Errorf("a bad rule: %d %s", w.Code, w.Body)
	}
	if w := e.public(t, jsonReq("PUT", "/api/sites/"+edit, `{"cache_rules":[]}`, c.EditPassword)); w.Code != 200 || !strings.Contains(w.Body.String(), `"cache_rules":[]`) {
		t.Fatalf("clear rules: %d %s", w.Code, w.Body)
	}
	if got := e.internal(t, authzReq(host, "/stable/app.exe", "")).Header().Get(cacheHeader); got != revalidate {
		t.Errorf("after clearing: %q", got)
	}
}

func TestMCPCacheRules(t *testing.T) {
	e := newEnv(t, nil)
	cs := mcpClient(t, e, nil)
	editID, pw := mcpCreate(t, cs, "hi")
	res := mcpCall(t, cs, "get_site", map[string]any{"edit_id": editID, "edit_password": pw})
	if strings.Contains(mcpText(res), `"cache_rules"`) {
		t.Errorf("a site without rules carries cache_rules: %s", mcpText(res))
	}
	res = mcpCall(t, cs, "update_site", map[string]any{"edit_id": editID, "edit_password": pw, "settings": map[string]any{
		"cache_rules": []any{map[string]any{"pattern": "stable/*.exe", "cache": "immutable"}},
	}})
	if txt := mcpText(res); res.IsError || !strings.Contains(txt, `"cache_rules":[{`) || !strings.Contains(txt, `"pattern":"stable/*.exe"`) || !strings.Contains(txt, `"cache":"immutable"`) {
		t.Errorf("update_site cache_rules: %v %s", res.IsError, mcpText(res))
	}
	res = mcpCall(t, cs, "update_site", map[string]any{"edit_id": editID, "edit_password": pw, "settings": map[string]any{
		"cache_rules": []any{map[string]any{"pattern": "*.exe", "cache": "forever"}},
	}})
	if !res.IsError || !strings.Contains(mcpText(res), "immutable") {
		t.Errorf("a bad rule must say which policies exist: %v %s", res.IsError, mcpText(res))
	}
	res = mcpCall(t, cs, "update_site", map[string]any{"edit_id": editID, "edit_password": pw, "settings": map[string]any{"cache_rules": []any{}}})
	if res.IsError || strings.Contains(mcpText(res), `"cache_rules"`) {
		t.Errorf("clearing rules: %v %s", res.IsError, mcpText(res))
	}
}
