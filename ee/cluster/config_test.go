//go:build ee

package cluster

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
