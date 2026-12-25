package sitebinstorage

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/caddyconfig/httpcaddyfile"
	_ "github.com/caddyserver/caddy/v2/modules/standard"
)

// goldensEnv names the folder holding the cluster goldens when the module is
// not in a checkout of the whole repository: the image's caddy-enterprise
// stage copies them there and sets it.
const goldensEnv = "SITEBIN_GOLDENS"

// goldens is where the cluster goldens are adapted from: $SITEBIN_GOLDENS
// when it is set, else the main module's caddygen testdata. It is "" only
// when neither is meant to be there: SITEBIN_GOLDENS unset and no
// internal/caddygen beside this module (the module copied alone). A golden
// missing from either folder fails the test, never skips it.
func goldens(t *testing.T) string {
	t.Helper()
	if dir := os.Getenv(goldensEnv); dir != "" {
		return dir
	}
	caddygen := filepath.Join("..", "..", "internal", "caddygen")
	if _, err := os.Stat(caddygen); errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	return filepath.Join(caddygen, "testdata")
}

// adaptedRows are the cluster goldens that carry no DNS module, so the
// standard modules adapt them, with what their rows in caddygen's
// golden_test.go set: SITEBIN_PROXY_FROM, and whether SITEBIN_HTTP3 is off;
// and how many :443 and :80 servers each must adapt to.
var adaptedRows = []struct {
	name            string
	proxyFrom       []string
	http3Off        bool
	want443, want80 int
}{
	{name: "cluster-httponly", want443: 0, want80: 1},
	{name: "cluster-tlssnippet", want443: 1, want80: 1},
	{name: "cluster-acme", want443: 1, want80: 1},
	{name: "cluster-proxyfrom-http3off", proxyFrom: []string{"10.0.0.0/8"}, http3Off: true, want443: 1, want80: 1},
}

// A private ACME CA (SITEBIN_ACME_CA, SITEBIN_ACME_CA_ROOT) reaches every
// certificate a single instance gets, by Caddy's own Caddyfile adapter: each
// automation policy, the named host's and the on-demand one, has the CA as
// its only issuer, so nothing falls back to ZeroSSL or another public CA,
// and the root becomes that issuer's trusted root. The Caddyfile is this
// module's own testdata: the module never imports the main one.
func TestAdaptedPrivateACMECA(t *testing.T) {
	const (
		wantCA   = "https://ca.example.test/acme/directory"
		wantRoot = "/etc/sitebin/acme-root.pem"
	)
	path := filepath.Join("testdata", "acme-ca.caddyfile")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	adapter := caddyfile.Adapter{ServerType: httpcaddyfile.ServerType{}}
	out, _, err := adapter.Adapt(body, map[string]any{"filename": path})
	if err != nil {
		t.Fatalf("Caddy refuses %s: %v", path, err)
	}
	if strings.Contains(strings.ToLower(string(out)), "zerossl") {
		t.Error("the adapted configuration names ZeroSSL")
	}
	var cfg struct {
		Apps struct {
			TLS struct {
				Automation struct {
					Policies []struct {
						Subjects []string          `json:"subjects"`
						OnDemand bool              `json:"on_demand"`
						Issuers  []json.RawMessage `json:"issuers"`
					} `json:"policies"`
				} `json:"automation"`
			} `json:"tls"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(out, &cfg); err != nil {
		t.Fatal(err)
	}
	named, onDemand := false, false
	for i, p := range cfg.Apps.TLS.Automation.Policies {
		named = named || slices.Contains(p.Subjects, "sitebin.example")
		onDemand = onDemand || p.OnDemand
		if len(p.Issuers) != 1 {
			t.Errorf("policy %d (%v) has %d issuers, want the private CA alone", i, p.Subjects, len(p.Issuers))
		}
		for _, raw := range p.Issuers {
			var iss struct {
				Module       string   `json:"module"`
				CA           string   `json:"ca"`
				TrustedRoots []string `json:"trusted_roots_pem_files"`
			}
			if err := json.Unmarshal(raw, &iss); err != nil {
				t.Fatal(err)
			}
			if iss.Module != "acme" || iss.CA != wantCA || !slices.Equal(iss.TrustedRoots, []string{wantRoot}) {
				t.Errorf("policy %d (%v) has the issuer %s, want acme at %s trusting %s", i, p.Subjects, raw, wantCA, wantRoot)
			}
		}
	}
	if !named || !onDemand {
		t.Errorf("no policy for the named host (%v) or none on demand (%v): %+v", named, onDemand, cfg.Apps.TLS.Automation.Policies)
	}
}

// adaptedServer is what the test reads of one server in the adapted JSON.
type adaptedServer struct {
	Listen           []string          `json:"listen"`
	ListenerWrappers []json.RawMessage `json:"listener_wrappers"`
	Routes           []json.RawMessage `json:"routes"`
	TLSPolicies      json.RawMessage   `json:"tls_connection_policies"`
	Protocols        []string          `json:"protocols"`
	AutoHTTPS        *struct {
		Disable bool     `json:"disable"`
		Skip    []string `json:"skip"`
	} `json:"automatic_https"`
}

// proxyAllow is the server's proxy_protocol wrapper's allow list, and
// whether it has one. A wrapper that trusts anything beyond its allow list
// fails the test: a deny list, or a fallback policy other than IGNORE (the
// default), which with USE would take the PROXY header of any peer.
func (s adaptedServer) proxyAllow(t *testing.T, name string) ([]string, bool) {
	t.Helper()
	var allow []string
	found := 0
	for _, raw := range s.ListenerWrappers {
		var w struct {
			Wrapper        string          `json:"wrapper"`
			Allow          []string        `json:"allow"`
			Deny           []string        `json:"deny"`
			FallbackPolicy json.RawMessage `json:"fallback_policy"`
		}
		if err := json.Unmarshal(raw, &w); err != nil {
			t.Fatal(err)
		}
		if w.Wrapper != "proxy_protocol" {
			continue
		}
		found++
		allow = w.Allow
		if len(w.Deny) > 0 {
			t.Errorf("%s: a proxy_protocol wrapper has a deny list %v", name, w.Deny)
		}
		if p := string(w.FallbackPolicy); p != "" && p != `"IGNORE"` {
			t.Errorf("%s: a proxy_protocol wrapper's fallback_policy is %s, want IGNORE (the default)", name, p)
		}
	}
	if found > 1 {
		t.Errorf("%s: %d proxy_protocol wrappers", name, found)
	}
	return allow, found > 0
}

// wrappers names the server's listener wrappers in their order.
func (s adaptedServer) wrappers(t *testing.T) []string {
	t.Helper()
	var names []string
	for _, raw := range s.ListenerWrappers {
		var w struct {
			Wrapper string `json:"wrapper"`
		}
		if err := json.Unmarshal(raw, &w); err != nil {
			t.Fatal(err)
		}
		names = append(names, w.Wrapper)
	}
	return names
}

// hosts are the host matchers of the server's routes, the site addresses'.
func (s adaptedServer) hosts(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, raw := range s.Routes {
		var r struct {
			Match []struct {
				Host []string `json:"host"`
			} `json:"match"`
		}
		if err := json.Unmarshal(raw, &r); err != nil {
			t.Fatal(err)
		}
		for _, m := range r.Match {
			out = append(out, m.Host...)
		}
	}
	return out
}

// The cluster goldens, adapted by Caddy's own Caddyfile adapter: a public
// port accepts PROXY only from SITEBIN_PROXY_FROM (none when it is unset);
// the intake listens on 127.0.0.1:8480 only, accepts PROXY only from
// 127.0.0.1/32, and is plain HTTP (no TLS policy, and every name on it
// excluded from automatic HTTPS, so Caddy neither serves TLS there nor
// redirects :80 to it); no wrapper trusts beyond its allow list; the
// storage is this module, its token still the placeholder. A public port's
// connections close through this module's wrapper, the first one.
func TestAdaptedServersTrustOnlyTheirSources(t *testing.T) {
	dir := goldens(t)
	if dir == "" {
		t.Skipf("the module was copied alone: no ../../internal/caddygen and no %s", goldensEnv)
	}
	adapter := caddyfile.Adapter{ServerType: httpcaddyfile.ServerType{}}
	for _, row := range adaptedRows {
		t.Run(row.name, func(t *testing.T) {
			path := filepath.Join(dir, row.name+".caddyfile")
			body, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("the golden: %v", err)
			}
			out, warnings, err := adapter.Adapt(body, map[string]any{"filename": path})
			if err != nil {
				t.Fatalf("Caddy refuses %s: %v", row.name, err)
			}
			for _, w := range warnings {
				t.Logf("adapter warning: %s", w)
			}
			var cfg struct {
				Storage map[string]any `json:"storage"`
				Apps    struct {
					HTTP struct {
						Servers map[string]adaptedServer `json:"servers"`
					} `json:"http"`
				} `json:"apps"`
			}
			if err := json.Unmarshal(out, &cfg); err != nil {
				t.Fatal(err)
			}

			wantStorage := map[string]any{"module": "sitebin", "root": "/data/caddy", "backend": "http://127.0.0.1:9000", "token": "{env.SITEBIN_STORAGE_TOKEN}"}
			if len(cfg.Storage) != len(wantStorage) {
				t.Errorf("storage = %v, want %v", cfg.Storage, wantStorage)
			}
			for k, v := range wantStorage {
				if cfg.Storage[k] != v {
					t.Errorf("storage %s = %v, want %v", k, cfg.Storage[k], v)
				}
			}

			intakes, on443, on80 := 0, 0, 0
			for name, srv := range cfg.Apps.HTTP.Servers {
				listen := make([]string, len(srv.Listen))
				for i, l := range srv.Listen {
					listen[i] = strings.TrimPrefix(l, "tcp/")
				}
				allow, proxied := srv.proxyAllow(t, name)
				switch {
				case slices.Contains(listen, "127.0.0.1:8480"):
					intakes++
					if !slices.Equal(listen, []string{"127.0.0.1:8480"}) {
						t.Errorf("%s: the intake listens on %v, want 127.0.0.1:8480 only", name, srv.Listen)
					}
					if !proxied || !slices.Equal(allow, []string{"127.0.0.1/32"}) {
						t.Errorf("%s: the intake accepts PROXY from %v (wrapper %v), want 127.0.0.1/32 only", name, allow, proxied)
					}
					if len(srv.TLSPolicies) > 0 && string(srv.TLSPolicies) != "null" {
						t.Errorf("%s: the intake has TLS connection policies %s", name, srv.TLSPolicies)
					}
					hosts := srv.hosts(t)
					if len(hosts) == 0 {
						t.Errorf("%s: the intake serves no named site", name)
					}
					for _, h := range hosts {
						if srv.AutoHTTPS == nil || (!srv.AutoHTTPS.Disable && !slices.Contains(srv.AutoHTTPS.Skip, h)) {
							t.Errorf("%s: %s on the intake qualifies for automatic HTTPS (a TLS intake, and a :80 redirect to it)", name, h)
						}
					}
				case slices.Equal(listen, []string{":443"}), slices.Equal(listen, []string{":80"}):
					if !slices.Equal(allow, row.proxyFrom) || proxied != (row.proxyFrom != nil) {
						t.Errorf("%s on %v accepts PROXY from %v (wrapper %v), want %v", name, listen, allow, proxied, row.proxyFrom)
					}
					if w := srv.wrappers(t); len(w) == 0 || w[0] != "sitebin_linger" || w[len(w)-1] != "tls" {
						t.Errorf("%s on %v has the listener wrappers %v, want sitebin_linger first and tls last", name, listen, w)
					}
					if listen[0] == ":80" {
						on80++
						for _, r := range srv.Routes {
							if strings.Contains(string(r), "8480") {
								t.Errorf("%s: a route on :80 names the intake port: %s", name, r)
							}
						}
					}
					if listen[0] == ":443" {
						on443++
						if row.http3Off && !slices.Equal(srv.Protocols, []string{"h1", "h2"}) {
							t.Errorf("%s: protocols %v with HTTP/3 off, want h1 h2", name, srv.Protocols)
						}
						if !row.http3Off && srv.Protocols != nil {
							t.Errorf("%s: protocols %v with HTTP/3 on, want Caddy's default", name, srv.Protocols)
						}
					}
				default:
					t.Errorf("%s listens on %v: not a port the Caddyfile means", name, srv.Listen)
				}
			}
			if intakes != 1 {
				t.Errorf("%d intake servers, want 1", intakes)
			}
			if on443 != row.want443 || on80 != row.want80 {
				t.Errorf("%d servers on :443 and %d on :80, want %d and %d", on443, on80, row.want443, row.want80)
			}
		})
	}
}
