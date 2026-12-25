package sitebinstorage

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/caddyconfig/httpcaddyfile"
)

// The tests in this file send real requests through Caddy itself, running a
// generated Caddyfile (cluster-httponly: every kind of route, no
// certificates) in front of a stand-in backend.

// The sites the stand-in backend knows. A path view's address holds the id,
// so both have an id's shape.
const (
	trustedSite   = "aaaaaaaaaaaaaaaaaaaaaaaaaa"
	untrustedSite = "bbbbbbbbbbbbbbbbbbbbbbbbbb"
	gatedSite     = "cccccccccccccccccccccccccc"
	appSite       = "dddddddddddddddddddddddddd"
	brokenSite    = "eeeeeeeeeeeeeeeeeeeeeeeeee"
)

// edgeRun is a running Caddy with what stands behind it.
type edgeRun struct {
	public, intake string // its addresses: :80's and the cluster intake's
	log            *edgeLog

	mu    sync.Mutex
	authz http.Header // what the gate was last asked with
	back  http.Header // what the backend or an app was last asked with
}

// edgeLog holds the log of one run in memory. Caddy does not close the log
// file of a configuration it stopped, and Windows removes no open file, so a
// file would outlive the test there.
type edgeLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *edgeLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *edgeLog) Close() error { return nil }

func (l *edgeLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// edgeLogs has every run's *edgeLog by the run's folder.
var edgeLogs sync.Map

// edgeLogWriter is the log output that opens the edgeLog of its name.
type edgeLogWriter struct {
	Name string `json:"name"`
}

func init() { caddy.RegisterModule(edgeLogWriter{}) }

func (edgeLogWriter) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{ID: "caddy.logging.writers.edge_test", New: func() caddy.Module { return new(edgeLogWriter) }}
}

func (w edgeLogWriter) String() string    { return w.Name }
func (w edgeLogWriter) WriterKey() string { return "edge_test:" + w.Name }

func (w edgeLogWriter) OpenWriter() (io.WriteCloser, error) {
	l, ok := edgeLogs.Load(w.Name)
	if !ok {
		return nil, fmt.Errorf("no log named %q", w.Name)
	}
	return l.(*edgeLog), nil
}

func (e *edgeRun) seen() (authz, back http.Header) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.authz, e.back
}

// endless answers with bytes until the visitor is gone.
func endless(w http.ResponseWriter) {
	buf := make([]byte, 64<<10)
	for {
		if _, err := w.Write(buf); err != nil {
			return
		}
		w.(http.Flusher).Flush()
	}
}

// holdAddr takes a loopback address nobody listens on. Nobody else gets it
// until free, or the test's end: it is the near end of a connection of this
// test. An address that is only looked up and left free may go to another
// process at any time, such as the tests of another package.
func holdAddr(t *testing.T) (addr string, free func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}}
	c, err := d.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	free = func() {
		c.(*net.TCPConn).SetLinger(0) // a reset leaves no TIME_WAIT on the address
		c.Close()
	}
	t.Cleanup(free)
	return c.LocalAddr().String(), free
}

// silentAddr is a loopback address nobody listens on for the whole test.
func silentAddr(t *testing.T) string {
	t.Helper()
	addr, _ := holdAddr(t)
	return addr
}

// runEdge runs Caddy with the golden, its ports and folders moved to where a
// test may have them, and its log at the debug level, access lines included,
// in memory. With encoder set, that encoder writes the log instead of the
// golden's.
func runEdge(t *testing.T, dir string, encoder map[string]any) *edgeRun {
	t.Helper()
	tmp := t.TempDir()
	public, freePublic := holdAddr(t)
	intake, freeIntake := holdAddr(t)
	e := &edgeRun{public: public, intake: intake, log: &edgeLog{}}
	edgeLogs.Store(tmp, e.log)
	for site, files := range map[string][]string{
		trustedSite:   {"index.html", "own.html", ".sitebin-trusted"},
		untrustedSite: {"index.html"},
		appSite:       {".sitebin-trusted"},
	} {
		folder := filepath.Join(tmp, "data", "sites", site, "files")
		if err := os.MkdirAll(folder, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if err := os.WriteFile(filepath.Join(folder, f), []byte("<h1>"+f+"</h1>"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Sitebin's not-found page as the backend answers it: caddygen's
	// TestNotFoundPageSendsEachHeaderOnce holds the Caddyfile to the
	// backend's own.
	back := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		e.back = r.Header.Clone()
		e.mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/download"):
			endless(w)
		case r.URL.Path == "/_sitebin/not-found":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Referrer-Policy", "no-referrer")
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, "Page not found")
		default:
			io.WriteString(w, "the backend")
		}
	}))
	t.Cleanup(back.Close)
	backAddr := back.Listener.Addr().String()
	broken := silentAddr(t)
	gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		e.authz = r.Header.Clone()
		e.mu.Unlock()
		id := r.Header.Get("X-Sitebin-View")
		if id == "" {
			id, _, _ = strings.Cut(r.Header.Get("X-Forwarded-Host"), ".")
			if r.Header.Get("X-Forwarded-Host") == "custom.example" {
				id = trustedSite
			}
			w.Header().Set("X-Sitebin-Site", id)
		}
		switch id {
		case gatedSite:
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Referrer-Policy", "no-referrer")
			w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, "the gate")
			return
		case appSite:
			w.Header().Set("X-Sitebin-Upstream", backAddr)
		case brokenSite:
			w.Header().Set("X-Sitebin-Upstream", broken)
		case trustedSite:
			if strings.HasPrefix(r.Header.Get("X-Forwarded-Uri"), "/own/") {
				w.Header().Set("X-Sitebin-NotFound", "/own.html")
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(gate.Close)

	t.Setenv("SITEBIN_STORAGE_TOKEN", "a-storage-token")
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "xdg"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "xdg"))
	autosave := caddy.ConfigAutosavePath
	caddy.ConfigAutosavePath = filepath.Join(tmp, "autosave.json")
	t.Cleanup(func() { caddy.ConfigAutosavePath = autosave })

	path := filepath.Join(dir, "cluster-httponly.caddyfile")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("the golden: %v", err)
	}
	out, _, err := caddyfile.Adapter{ServerType: httpcaddyfile.ServerType{}}.Adapt(body, map[string]any{"filename": path})
	if err != nil {
		t.Fatalf("Caddy refuses the golden: %v", err)
	}
	moved := strings.NewReplacer(
		`"listen":[":80"]`, `"listen":["`+e.public+`"]`,
		`"127.0.0.1:8480"`, `"`+e.intake+`"`,
		`"127.0.0.1:9000"`, `"`+gate.Listener.Addr().String()+`"`,
		`"127.0.0.1:8080"`, `"`+backAddr+`"`,
		`"/data/`, `"`+filepath.ToSlash(tmp)+`/data/`,
	).Replace(string(out))
	var cfg map[string]any
	if err := json.Unmarshal([]byte(moved), &cfg); err != nil {
		t.Fatal(err)
	}
	log := cfg["logging"].(map[string]any)["logs"].(map[string]any)["default"].(map[string]any)
	log["level"] = "DEBUG"
	log["writer"] = map[string]any{"output": "edge_test", "name": tmp}
	if encoder != nil {
		log["encoder"] = encoder
	}
	for _, s := range cfg["apps"].(map[string]any)["http"].(map[string]any)["servers"].(map[string]any) {
		s.(map[string]any)["logs"] = map[string]any{}
	}
	js, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	freePublic()
	freeIntake()
	if err := caddy.Load(js, true); err != nil {
		t.Fatalf("Caddy does not run the golden: %v", err)
	}
	t.Cleanup(func() {
		if err := caddy.Stop(); err != nil {
			t.Errorf("stopping Caddy: %v", err)
		}
	})
	return e
}

// ask sends one GET over a connection of its own. The caller closes the
// answer's body.
func (e *edgeRun) ask(t *testing.T, addr, host, target string, h map[string]string) *http.Response {
	t.Helper()
	r, err := http.NewRequest(http.MethodGet, "http://"+addr+target, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Host = host
	for k, v := range h {
		r.Header.Set(k, v)
	}
	tr := &http.Transport{DisableKeepAlives: true, DisableCompression: true}
	t.Cleanup(tr.CloseIdleConnections)
	c := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := c.Do(r)
	if err != nil {
		t.Fatalf("GET %s on %s: %v", target, host, err)
	}
	return res
}

// logLines waits until the log has a line holding each of want, and returns
// the whole log.
func (e *edgeRun) logLines(t *testing.T, want ...string) string {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		text := e.log.String()
		missing := ""
		for _, w := range want {
			if !strings.Contains(text, w) {
				missing = w
			}
		}
		if missing == "" {
			return text
		}
		if time.Now().After(deadline) {
			t.Fatalf("no line with %q in Caddy's log:\n%s", missing, text)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A visitor gives up on an answer, and an app does not answer at all: Caddy
// writes a line with the request for each. Neither holds a secret, not even
// with the debug and the access lines on. The same requests with an encoder
// that filters nothing show what Caddy itself writes, so the lines are there
// to be found.
func TestRealRequestsLeaveNoSecretInTheLog(t *testing.T) {
	dir := goldens(t)
	if dir == "" {
		t.Skip("no goldens beside this module")
	}
	run := func(t *testing.T, encoder map[string]any) string {
		e := runEdge(t, dir, encoder)
		sent := map[string]string{}
		for k, v := range secretHeaders {
			sent[k] = v
		}
		for _, addr := range []string{e.public, e.intake} {
			for _, r := range []struct{ host, target string }{
				{"sitebin.example", "/api/sites/an-edit-id/download?ticket=" + secret},
				{appSite + ".sitebin.example", "/an-app/download?key=" + secret},
			} {
				res := e.ask(t, addr, r.host, r.target, sent)
				if _, err := io.ReadFull(res.Body, make([]byte, 1<<10)); err != nil {
					t.Fatalf("%s: %v", r.target, err)
				}
				res.Body.Close()
			}
		}
		res := e.ask(t, e.public, brokenSite+".sitebin.example", "/a-dead-app?key="+secret, sent)
		res.Body.Close()
		if res.StatusCode != http.StatusBadGateway {
			t.Errorf("an app that does not answer = %d, want 502", res.StatusCode)
		}
		var text string
		for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			text = e.logLines(t, `"msg":"aborting with incomplete response"`, "/a-dead-app", `"logger":"http.log.access`, `"msg":"upstream roundtrip"`)
			if strings.Count(text, `"msg":"aborting with incomplete response"`) == 4 || time.Now().After(deadline) {
				return text
			}
		}
	}

	t.Run("the generated log", func(t *testing.T) {
		text := run(t, nil)
		if n := strings.Count(text, `"msg":"aborting with incomplete response"`); n != 4 {
			t.Errorf("%d aborted answers logged, want 4", n)
		}
		for _, l := range strings.Split(text, "\n") {
			if strings.Contains(l, secret) {
				t.Errorf("a secret in Caddy's log: %s", l)
			}
		}
		for _, want := range []string{`"uri":"/api/sites/an-edit-id/download?REDACTED"`, `"uri":"/an-app/download?REDACTED"`, `"host":"sitebin.example"`, `"method":"GET"`} {
			if !strings.Contains(text, want) {
				t.Errorf("the log lost %s", want)
			}
		}
	})
	t.Run("Caddy's own", func(t *testing.T) {
		for _, l := range strings.Split(run(t, map[string]any{"format": "json"}), "\n") {
			if strings.Contains(l, `"msg":"aborting with incomplete response"`) &&
				(!strings.Contains(l, `"X-Edit-Password":["`+secret) || !strings.Contains(l, `"level":"warn"`)) {
				t.Errorf("Caddy no longer warns with the edit password; is the filter still needed? %s", l)
			}
		}
	})
}

// Every page through Caddy carries each header once, Sitebin's not-found page
// with the page's own Referrer-Policy whatever the site's.
func TestRealAnswersCarryEachHeaderOnce(t *testing.T) {
	dir := goldens(t)
	if dir == "" {
		t.Skip("no goldens beside this module")
	}
	e := runEdge(t, dir, nil)
	const base = "sitebin.example"
	for _, r := range []struct {
		name, host, target string
		want               int
		referrer, body     string
	}{
		{"a trusted site's page", trustedSite + "." + base, "/", 200, "strict-origin-when-cross-origin", "index.html"},
		{"an untrusted site's page", untrustedSite + "." + base, "/", 200, "no-referrer", "index.html"},
		{"a custom domain's page", "custom.example", "/", 200, "strict-origin-when-cross-origin", "index.html"},
		{"a path view's page", base, "/v/" + trustedSite + "/", 200, "strict-origin-when-cross-origin", "index.html"},
		{"Sitebin's not-found page on a trusted site", trustedSite + "." + base, "/missing", 404, "no-referrer", "Page not found"},
		{"Sitebin's not-found page on an untrusted site", untrustedSite + "." + base, "/missing", 404, "no-referrer", "Page not found"},
		{"Sitebin's not-found page on a custom domain", "custom.example", "/missing", 404, "no-referrer", "Page not found"},
		{"Sitebin's not-found page on a path view", base, "/v/" + trustedSite + "/missing", 404, "no-referrer", "Page not found"},
		{"a site's own not-found page", trustedSite + "." + base, "/own/missing", 404, "strict-origin-when-cross-origin", "own.html"},
		{"the password gate", gatedSite + "." + base, "/", 401, "no-referrer", "the gate"},
		{"the password gate of a path view", base, "/v/" + gatedSite + "/", 401, "no-referrer", "the gate"},
		{"an app that does not answer", brokenSite + "." + base, "/", 502, "no-referrer", ""},
	} {
		for _, addr := range []string{e.public, e.intake} {
			res := e.ask(t, addr, r.host, r.target, nil)
			body, err := io.ReadAll(res.Body)
			res.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			if res.StatusCode != r.want || !strings.Contains(string(body), r.body) {
				t.Errorf("%s = %d %q, want %d with %q", r.name, res.StatusCode, body, r.want, r.body)
			}
			for k, v := range res.Header {
				if len(v) != 1 {
					t.Errorf("%s carries %s %d times: %q", r.name, k, len(v), v)
				}
			}
			if got := res.Header.Get("Referrer-Policy"); got != r.referrer {
				t.Errorf("%s: Referrer-Policy %q, want %q", r.name, got, r.referrer)
			}
			if got := res.Header.Get("X-Content-Type-Options"); got != "nosniff" {
				t.Errorf("%s: X-Content-Type-Options %q", r.name, got)
			}
			if res.Header.Get("Content-Security-Policy") == "" {
				t.Errorf("%s lost its Content-Security-Policy", r.name)
			}
		}
	}
}

// A visitor's copies of the headers only the gate may set reach neither the
// gate nor the backend nor an app, on any route.
func TestRealRequestsLoseTheGatesHeaders(t *testing.T) {
	dir := goldens(t)
	if dir == "" {
		t.Skip("no goldens beside this module")
	}
	golden, err := os.ReadFile(filepath.Join(dir, "cluster-httponly.caddyfile"))
	if err != nil {
		t.Fatal(err)
	}
	forged := map[string]string{}
	for _, m := range regexp.MustCompile(`request_header -(X-\S+)`).FindAllStringSubmatch(string(golden), -1) {
		forged[m[1]] = "forged"
	}
	if len(forged) < 9 {
		t.Fatalf("the golden removes %d headers, want 9 at least", len(forged))
	}
	e := runEdge(t, dir, nil)
	const base = "sitebin.example"
	for _, r := range []struct{ name, host, target string }{
		{"the base domain", base, "/"},
		{"a path view", base, "/v/" + trustedSite + "/"},
		{"a path view's missing file", base, "/v/" + trustedSite + "/missing"},
		{"a site", trustedSite + "." + base, "/"},
		{"a site's own Sitebin route", trustedSite + "." + base, "/_sitebin/embed.js"},
		{"a custom domain", "custom.example", "/"},
		{"a custom domain's own Sitebin route", "custom.example", "/_sitebin/embed.js"},
		{"an app", appSite + "." + base, "/"},
	} {
		for _, addr := range []string{e.public, e.intake} {
			e.mu.Lock()
			e.authz, e.back = nil, nil
			e.mu.Unlock()
			e.ask(t, addr, r.host, r.target, forged).Body.Close()
			authz, back := e.seen()
			if authz == nil && back == nil {
				t.Errorf("%s reached neither the gate nor the backend", r.name)
			}
			for at, h := range map[string]http.Header{"gate": authz, "backend": back} {
				for k, v := range h {
					if strings.Contains(fmt.Sprint(v), "forged") {
						t.Errorf("%s: the %s got the visitor's %s", r.name, at, k)
					}
				}
			}
		}
	}
}
