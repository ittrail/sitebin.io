//go:build ee

package cluster

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/caddygen"
	"github.com/ittrail/sitebin.io/internal/config"
	"github.com/ittrail/sitebin.io/internal/httpapi"
)

func envOf(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoadConfigDefaults(t *testing.T) {
	c, err := LoadConfig(envOf(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != ":7443" || c.Name != DefaultName() {
		t.Fatalf("got %+v", c)
	}
	if c.Address != "" || c.Join != "" || c.JoinToken != "" {
		t.Fatalf("the rest must be empty: %+v", c)
	}
}

func TestLoadConfigRejects(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"listen", map[string]string{"SITEBIN_CLUSTER_LISTEN": "7443"}, "SITEBIN_CLUSTER_LISTEN"},
		{"address", map[string]string{"SITEBIN_CLUSTER_ADDRESS": "host"}, "SITEBIN_CLUSTER_ADDRESS"},
		{"join", map[string]string{"SITEBIN_CLUSTER_JOIN": "x:0"}, "SITEBIN_CLUSTER_JOIN"},
		{"name", map[string]string{"SITEBIN_CLUSTER_NAME": "Node_A"}, "SITEBIN_CLUSTER_NAME"},
		{"both tokens", map[string]string{"SITEBIN_CLUSTER_JOIN_TOKEN": "sbj_x", "SITEBIN_CLUSTER_JOIN_TOKEN_FILE": "f"}, "SITEBIN_CLUSTER_JOIN_TOKEN"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadConfig(envOf(tc.env))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to name %s", err, tc.want)
			}
			if strings.Contains(err.Error(), "sbj_x") {
				t.Fatalf("error leaks the token: %v", err)
			}
		})
	}
}

func TestLoadConfigTokenFile(t *testing.T) {
	f := filepath.Join(t.TempDir(), "tok")
	if err := os.WriteFile(f, []byte("sbj_x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadConfig(envOf(map[string]string{"SITEBIN_CLUSTER_JOIN_TOKEN_FILE": f}))
	if err != nil {
		t.Fatal(err)
	}
	if c.JoinToken != "sbj_x" {
		t.Fatalf("token = %q", c.JoinToken)
	}
}

func TestLoadConfigValid(t *testing.T) {
	c, err := LoadConfig(envOf(map[string]string{
		"SITEBIN_CLUSTER_LISTEN": "127.0.0.1:9000", "SITEBIN_CLUSTER_ADDRESS": "127.0.0.1:9000",
		"SITEBIN_CLUSTER_NAME": "node-a", "SITEBIN_CLUSTER_JOIN": "127.0.0.1:7443",
	}))
	if err != nil || c.Name != "node-a" || c.Join != "127.0.0.1:7443" {
		t.Fatalf("%+v %v", c, err)
	}
}

// The health listener and the staleness limit are read the same way by a
// joining node and by a member: a member reads them on every start. The
// limit is from 1 min to 24 h (MinStaleAfter, MaxStaleAfter; 90 s is above
// the minimum), and the health listener takes no port another
// listener of the node takes.
func TestLoadConfigHealthAndStale(t *testing.T) {
	loaders := map[string]func(func(string) string) (Config, error){
		"LoadConfig": LoadConfig, "LoadMemberConfig": LoadMemberConfig,
	}
	for name, load := range loaders {
		t.Run(name, func(t *testing.T) {
			c, err := load(envOf(nil))
			if err != nil {
				t.Fatal(err)
			}
			if c.HealthListen != "" || c.StaleAfter != 0 {
				t.Errorf("unset: health %q stale %v, want off and 0", c.HealthListen, c.StaleAfter)
			}
			for _, ok := range []struct {
				env    map[string]string
				health string
				stale  time.Duration
			}{
				{map[string]string{"SITEBIN_CLUSTER_HEALTH_LISTEN": ":7444"}, ":7444", 0},
				{map[string]string{"SITEBIN_CLUSTER_HEALTH_LISTEN": " 127.0.0.1:7444 "}, "127.0.0.1:7444", 0},
				// The default cluster port is free once the cluster listens elsewhere.
				{map[string]string{"SITEBIN_CLUSTER_LISTEN": "127.0.0.1:9100", "SITEBIN_CLUSTER_HEALTH_LISTEN": ":7443"}, ":7443", 0},
				{map[string]string{"SITEBIN_CLUSTER_STALE_AFTER": "2m"}, "", 2 * time.Minute},
				{map[string]string{"SITEBIN_CLUSTER_STALE_AFTER": "1m"}, "", MinStaleAfter},
				{map[string]string{"SITEBIN_CLUSTER_STALE_AFTER": "90s"}, "", 90 * time.Second},
				{map[string]string{"SITEBIN_CLUSTER_STALE_AFTER": "3h"}, "", 3 * time.Hour},
				{map[string]string{"SITEBIN_CLUSTER_STALE_AFTER": "24h"}, "", MaxStaleAfter},
				{map[string]string{"SITEBIN_CLUSTER_STALE_AFTER": "1440m"}, "", MaxStaleAfter},
			} {
				c, err := load(envOf(ok.env))
				if err != nil || c.HealthListen != ok.health || c.StaleAfter != ok.stale {
					t.Errorf("%v: health %q stale %v err %v, want %q %v", ok.env, c.HealthListen, c.StaleAfter, err, ok.health, ok.stale)
				}
			}
			const health, stale = "SITEBIN_CLUSTER_HEALTH_LISTEN", "SITEBIN_CLUSTER_STALE_AFTER"
			for _, bad := range []struct {
				env  map[string]string
				name string // the variable the error names
				says string // and what else it must say ("" nothing)
			}{
				{map[string]string{health: "7444"}, health, ""},
				{map[string]string{health: ":0"}, health, ""},
				{map[string]string{health: "127.0.0.1:70000"}, health, ""},
				// The node's own ports: the cluster listener's, by default and
				// as configured, then the fixed ones.
				{map[string]string{health: ":7443"}, health, "port 7443"},
				{map[string]string{"SITEBIN_CLUSTER_LISTEN": "127.0.0.1:9100", health: "0.0.0.0:9100"}, health, "port 9100"},
				{map[string]string{health: ":80"}, health, "port 80 "},
				{map[string]string{health: "0.0.0.0:443"}, health, "port 443"},
				{map[string]string{health: ":8080"}, health, "port 8080"},
				{map[string]string{health: "127.0.0.1:8081"}, health, "port 8081"},
				{map[string]string{health: ":9000"}, health, "port 9000"},
				{map[string]string{health: ":8480"}, health, "port 8480"},
				{map[string]string{stale: "59s"}, stale, "1m"},
				{map[string]string{stale: "30s"}, stale, "1m"},
				{map[string]string{stale: "-2m"}, stale, "1m"},
				{map[string]string{stale: "0"}, stale, "1m"},
				{map[string]string{stale: "24h0m1s"}, stale, "24h"},
				{map[string]string{stale: "25h"}, stale, "24h"},
				{map[string]string{stale: "720h"}, stale, "24h"},
				{map[string]string{stale: "x"}, stale, ""},
				{map[string]string{stale: "120"}, stale, ""},
			} {
				_, err := load(envOf(bad.env))
				if err == nil || !strings.Contains(err.Error(), bad.name) || !strings.Contains(err.Error(), bad.says) {
					t.Errorf("%v: err = %v, want an error naming %s and saying %q", bad.env, err, bad.name, bad.says)
				}
			}
		})
	}
}

// Database replicas are on unless a node turns them off, and a value that is
// neither ends the start with the variable's name.
func TestAWrongSettingRefusesTheStart(t *testing.T) {
	const name = "SITEBIN_CLUSTER_DATABASE_REPLICAS"
	for kind, load := range map[string]func(func(string) string) (Config, error){
		"a node that joins": LoadConfig, "a member": LoadMemberConfig,
	} {
		for v, off := range map[string]bool{"": false, "on": false, " On ": false, "off": true, "OFF": true} {
			if c, err := load(envOf(map[string]string{name: v})); err != nil || c.ReplicasOff != off {
				t.Errorf("%s with %q: off %v, err %v, want off %v", kind, v, c.ReplicasOff, err, off)
			}
		}
		for _, v := range []string{"0", "1", "false", "true", "no", "of", "on,off"} {
			if _, err := load(envOf(map[string]string{name: v})); err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("%s with %q: err = %v, want one that names %s", kind, v, err, name)
			}
		}
	}

	dir := t.TempDir()
	addr := freeAddr(t)
	if _, err := Init(dir, InitOptions{Name: "node-a", Address: addr, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	n, err := Boot(t.Context(), dir, envOf(map[string]string{"SITEBIN_CLUSTER_LISTEN": addr, name: "disabled"}), Options{Logger: quietLogger()})
	if n != nil || err == nil || !strings.Contains(err.Error(), name) {
		t.Fatalf("Boot = %v, %v, want it refused, with the variable's name", n, err)
	}
}

// The ports the health listener may not take are the ones the node's other
// listeners do take.
func TestOwnPortsAreTheListeners(t *testing.T) {
	cfg, err := config.Load(envOf(map[string]string{"SITEBIN_BASE_DOMAIN": "sitebin.example", "SITEBIN_HTTP_ONLY": "true"}))
	if err != nil {
		t.Fatal(err)
	}
	own := ownPorts()
	for what, addr := range map[string]string{
		"the public backend (SITEBIN_PUBLIC_ADDR's default)":      cfg.PublicAddr,
		"the internal listener (SITEBIN_INTERNAL_ADDR's default)": cfg.InternalAddr,
		"the forward listener (httpapi.ForwardBackend)":           httpapi.ForwardBackend,
		"the intake (caddygen.IntakePort)":                        ":" + caddygen.IntakePort,
		"Caddy's HTTP":                                            ":80",
		"Caddy's HTTPS":                                           ":443",
	} {
		if _, ok := own[listenPort(addr)]; !ok {
			t.Errorf("%s is %s, a port ownPorts does not list", what, addr)
		}
	}
	if len(own) != 6 {
		t.Errorf("ownPorts lists %d ports, want the 6 above: %v", len(own), own)
	}
}

func TestValidNameTable(t *testing.T) {
	cases := map[string]bool{
		"a": true, "node-1": true, "-a": false, "a-": false, "Node": false,
		strings.Repeat("a", 63): true, strings.Repeat("a", 64): false, "": false,
	}
	for s, ok := range cases {
		if (ValidName(s) == nil) != ok {
			t.Errorf("ValidName(%q) ok = %v, want %v", s, !ok, ok)
		}
	}
	if err := ValidName(DefaultName()); err != nil {
		t.Fatalf("DefaultName %q: %v", DefaultName(), err)
	}
}
