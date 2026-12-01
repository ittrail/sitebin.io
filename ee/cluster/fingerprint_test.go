//go:build ee

package cluster

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/ids"
)

// testFingerprint is the configuration fingerprint the test helpers give
// every node they open without Boot: one environment for all of them, so
// they agree, as a cluster's nodes do.
var testFingerprint = sync.OnceValue(func() Fingerprint {
	return ConfigFingerprint("aaaaaaaaaaaaaaaaaaaaaaaaaa", envOf(nil), os.ReadFile)
})

// notReadYet are the table's names no code reads yet. Each later task that
// reads one removes it here (the test fails until it does):
//   - SITEBIN_ACME_CA and SITEBIN_ACME_CA_ROOT: a private ACME CA.
var notReadYet = []string{"SITEBIN_ACME_CA", "SITEBIN_ACME_CA_ROOT"}

// Every literal SITEBIN_* name the code reads is classified, as
// writer-relevant with its group or as node-local, never both, and the table
// lists names, never patterns. The other way round, every name in the table
// is one the code reads, but notReadYet's. The table's own file is not
// scanned: it would find every name it lists.
func TestEveryVariableIsClassified(t *testing.T) {
	root := filepath.Join("..", "..")
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("the repository root is not two levels up: %v", err)
	}
	quoted := regexp.MustCompile(`"(SITEBIN_[A-Z0-9_]+)"`)
	found := map[string]string{} // name -> a file that reads it
	for _, top := range []string{"internal", "ee", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") ||
				strings.HasSuffix(filepath.ToSlash(path), "ee/cluster/fingerprint.go") {
				return nil
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for _, m := range quoted.FindAllSubmatch(b, -1) {
				found[string(m[1])] = filepath.ToSlash(path)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(found) < 100 {
		t.Fatalf("the scan found only %d names", len(found))
	}
	literal := regexp.MustCompile(`^SITEBIN_[A-Z0-9]+(_[A-Z0-9]+)*$`)
	local := map[string]bool{}
	for _, name := range nodeLocalVars {
		if !literal.MatchString(name) {
			t.Errorf("node-local entry %q is not a literal name", name)
		}
		if local[name] {
			t.Errorf("node-local entry %q is listed twice", name)
		}
		local[name] = true
	}
	for name, group := range writerVars {
		if !literal.MatchString(name) {
			t.Errorf("writer entry %q is not a literal name", name)
		}
		if local[name] {
			t.Errorf("%s is both writer-relevant and node-local", name)
		}
		if !slices.Contains(fingerprintGroups, group) {
			t.Errorf("%s names the unknown group %q", name, group)
		}
		if base, ok := strings.CutSuffix(name, "_FILE"); ok {
			if g, ok := writerVars[base]; ok && g != group {
				t.Errorf("%s is in group %q, its %s in %q: one entry is one group", name, group, base, g)
			}
		}
	}
	for name := range contentVars {
		if _, ok := writerVars[name]; !ok {
			t.Errorf("content variable %s is not writer-relevant", name)
		}
	}
	var unclassified []string
	for name, file := range found {
		if _, ok := writerVars[name]; !ok && !local[name] {
			unclassified = append(unclassified, name+" ("+file+")")
		}
	}
	sort.Strings(unclassified)
	if len(unclassified) > 0 {
		t.Errorf("unclassified SITEBIN_* names; add each to writerVars with its group, or to nodeLocalVars:\n  %s",
			strings.Join(unclassified, "\n  "))
	}
	if !local["SITEBIN_STORAGE_TOKEN"] {
		t.Error("SITEBIN_STORAGE_TOKEN is not node-local")
	}
	var stale, readNow []string
	for _, name := range append(slices.Collect(maps.Keys(writerVars)), nodeLocalVars...) {
		_, read := found[name]
		switch {
		case slices.Contains(notReadYet, name) && read:
			readNow = append(readNow, name)
		case !slices.Contains(notReadYet, name) && !read:
			stale = append(stale, name)
		}
	}
	for _, name := range notReadYet {
		if _, ok := writerVars[name]; !ok && !local[name] {
			t.Errorf("notReadYet names %s, which the table does not list", name)
		}
	}
	sort.Strings(stale)
	sort.Strings(readNow)
	if len(stale) > 0 {
		t.Errorf("table entries no code reads; remove them, or list them in notReadYet with the task that reads them:\n  %s",
			strings.Join(stale, "\n  "))
	}
	if len(readNow) > 0 {
		t.Errorf("the code reads these now; remove them from notReadYet:\n  %s", strings.Join(readNow, "\n  "))
	}
}

func checkShape(t *testing.T, f Fingerprint) {
	t.Helper()
	if len(f) != len(fingerprintGroups) {
		t.Fatalf("%d groups, want %d: %v", len(f), len(fingerprintGroups), f)
	}
	hex32 := regexp.MustCompile(`^[0-9a-f]{32}$`)
	for _, g := range fingerprintGroups {
		if !hex32.MatchString(f[g]) {
			t.Fatalf("group %s is %q", g, f[g])
		}
	}
}

func TestFingerprintEqualForEqualConfig(t *testing.T) {
	cid := ids.New()
	tiers := `{"tiers":[{"id":"free","quota_bytes":1000}]}`
	file := filepath.Join(t.TempDir(), "tiers.json")
	if err := os.WriteFile(file, []byte(tiers), 0o600); err != nil {
		t.Fatal(err)
	}
	inline := ConfigFingerprint(cid, envOf(map[string]string{
		"SITEBIN_TIERS": tiers, "SITEBIN_SMTP_HOST": "smtp.example.test",
		"SITEBIN_DATA_DIR": "/data", "SITEBIN_CLUSTER_NAME": "node-a",
	}), os.ReadFile)
	fromFile := ConfigFingerprint(cid, envOf(map[string]string{
		"SITEBIN_TIERS_FILE": file, "SITEBIN_SMTP_HOST": "smtp.example.test",
		"SITEBIN_DATA_DIR": "/srv/other", "SITEBIN_CLUSTER_NAME": "node-b",
	}), os.ReadFile)
	checkShape(t, inline)
	checkShape(t, fromFile)
	if d := inline.Differs(fromFile); d != nil {
		t.Fatalf("equal configurations differ in %v", d)
	}
	if d := inline.Differs(maps.Clone(inline)); d != nil {
		t.Fatalf("a fingerprint differs from itself in %v", d)
	}
}

func TestFingerprintDiffersByGroup(t *testing.T) {
	cid := ids.New()
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cert, sameCert, otherCert := write("cert.pem", "certificate one"), write("copy.pem", "certificate one"), write("other.pem", "certificate two")
	base := map[string]string{
		"SITEBIN_SMTP_HOST": "smtp.example.test", "SITEBIN_SMTP_PASS": "first password",
		"SITEBIN_BASE_DOMAIN": "sitebin.example", "SITEBIN_FTP_TLS_CERT": cert,
		"SITEBIN_CLUSTER_NAME": "node-a",
	}
	for _, r := range []struct {
		name string
		over map[string]string
		want []string
	}{
		{"another SMTP password", map[string]string{"SITEBIN_SMTP_PASS": "second password"}, []string{"mail"}},
		{"a node-local name", map[string]string{"SITEBIN_CLUSTER_NAME": "node-b", "SITEBIN_PUBLIC_ADDR": ":8443"}, nil},
		{"the storage token", map[string]string{"SITEBIN_STORAGE_TOKEN": "a token of this node"}, nil},
		{"an OIDC issuer", map[string]string{"SITEBIN_OAUTH_OIDC_ISSUER": "https://auth.example.test"}, []string{"accounts"}},
		{"inline tiers", map[string]string{"SITEBIN_TIERS": `{"tiers":[]}`}, []string{"tiers"}},
		{"a billing key", map[string]string{"SITEBIN_STRIPE_SECRET_KEY": "sk_test_value"}, []string{"billing"}},
		{"the stack admin key", map[string]string{"SITEBIN_STACK_ADMIN_KEY": "admin key value"}, []string{"stack"}},
		{"a DNS token", map[string]string{"SITEBIN_DNS_TOKEN": "dns token value"}, []string{"tls"}},
		{"a container limit", map[string]string{"SITEBIN_CONTAINER_MEMORY_MB": "1024"}, []string{"containers"}},
		{"the base domain", map[string]string{"SITEBIN_BASE_DOMAIN": "other.example"}, []string{"instance"}},
		{"two groups", map[string]string{"SITEBIN_SMTP_PASS": "second password", "SITEBIN_TIERS": `{}`}, []string{"mail", "tiers"}},
		// The content counts, never the path.
		{"the certificate at another path", map[string]string{"SITEBIN_FTP_TLS_CERT": sameCert}, nil},
		{"another certificate", map[string]string{"SITEBIN_FTP_TLS_CERT": otherCert}, []string{"tls"}},
		{"an unreadable certificate", map[string]string{"SITEBIN_FTP_TLS_CERT": filepath.Join(dir, "missing.pem")}, []string{"tls"}},
	} {
		t.Run(r.name, func(t *testing.T) {
			env := maps.Clone(base)
			maps.Copy(env, r.over)
			a := ConfigFingerprint(cid, envOf(base), os.ReadFile)
			b := ConfigFingerprint(cid, envOf(env), os.ReadFile)
			if got := a.Differs(b); !slices.Equal(got, r.want) {
				t.Fatalf("Differs = %v, want %v", got, r.want)
			}
			if got := b.Differs(a); !slices.Equal(got, r.want) {
				t.Fatalf("the other way round: %v, want %v", got, r.want)
			}
		})
	}
	// Two unreadable files are alike: neither shows a content.
	a := ConfigFingerprint(cid, envOf(map[string]string{"SITEBIN_FTP_TLS_CERT": filepath.Join(dir, "gone-a")}), os.ReadFile)
	b := ConfigFingerprint(cid, envOf(map[string]string{"SITEBIN_FTP_TLS_CERT": filepath.Join(dir, "gone-b")}), os.ReadFile)
	if d := a.Differs(b); d != nil {
		t.Fatalf("two unreadable files differ in %v", d)
	}
	// A group on one side only (another release's groups) differs.
	short := maps.Clone(a)
	delete(short, "mail")
	if got := a.Differs(short); !slices.Equal(got, []string{"mail"}) {
		t.Fatalf("a group missing on one side: %v", got)
	}
	if got := short.Differs(a); !slices.Equal(got, []string{"mail"}) {
		t.Fatalf("a group missing on the other side: %v", got)
	}
}

// The fingerprint is the only thing that leaves the node, and it holds
// no value, and no hex of one, of any variable.
func TestFingerprintNeverHoldsAValue(t *testing.T) {
	dir := t.TempDir()
	env := map[string]string{}
	var secrets []string
	random := func() string {
		b := make([]byte, 12)
		rand.Read(b)
		return "v" + hex.EncodeToString(b)
	}
	for name := range writerVars {
		v := random()
		secrets = append(secrets, v)
		if countsContent(name) {
			// The variable names a file, and the file holds the value.
			p := filepath.Join(dir, strings.ToLower(name))
			if err := os.WriteFile(p, []byte(v), 0o600); err != nil {
				t.Fatal(err)
			}
			env[name] = p
			continue
		}
		env[name] = v
	}
	for _, name := range nodeLocalVars {
		v := random()
		env[name] = v
		secrets = append(secrets, v)
	}
	f := ConfigFingerprint(ids.New(), envOf(env), os.ReadFile)
	checkShape(t, f)
	b, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	out := string(b)
	for _, s := range secrets {
		sum := sha256.Sum256([]byte(s))
		for _, form := range []string{s, hex.EncodeToString([]byte(s)), hex.EncodeToString(sum[:]), hex.EncodeToString(sum[:16])} {
			if strings.Contains(out, form) {
				t.Fatalf("the fingerprint holds %q: %s", form, out)
			}
		}
	}
}

func TestFingerprintKeyedByCluster(t *testing.T) {
	env := envOf(map[string]string{"SITEBIN_SMTP_PASS": "a password", "SITEBIN_TIERS": `{"tiers":[]}`})
	a := ConfigFingerprint(ids.New(), env, os.ReadFile)
	b := ConfigFingerprint(ids.New(), env, os.ReadFile)
	if got := a.Differs(b); !slices.Equal(got, slices.Sorted(slices.Values(fingerprintGroups))) {
		t.Fatalf("under two cluster ids, Differs = %v; want every group", got)
	}
}

// Boot computes the fingerprint before the provider's Init unsets
// SITEBIN_STACK_ADMIN_KEY, so the key still counts afterwards.
func TestFingerprintComputedAtBoot(t *testing.T) {
	dir := t.TempDir()
	addr := freeAddr(t)
	if _, err := Init(dir, InitOptions{Name: "node-a", Address: addr, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	env := map[string]string{"SITEBIN_CLUSTER_LISTEN": addr, "SITEBIN_STACK_URL": "https://stack.example.test",
		"SITEBIN_STACK_ADMIN_KEY": "the admin key"}
	getenv := func(k string) string { mu.Lock(); defer mu.Unlock(); return env[k] }
	withKey := maps.Clone(env)
	ctx, cancel := context.WithCancel(context.Background())
	n, err := Boot(ctx, dir, getenv, Options{Logger: quietLogger()})
	if err != nil || n == nil {
		cancel()
		t.Fatalf("Boot = %v, %v", n, err)
	}
	t.Cleanup(func() { cancel(); <-n.Done() })
	mu.Lock()
	delete(env, "SITEBIN_STACK_ADMIN_KEY") // as the provider's Init does
	mu.Unlock()
	cid := n.Self().ClusterID
	want := ConfigFingerprint(cid, envOf(withKey), os.ReadFile)
	without := ConfigFingerprint(cid, getenv, os.ReadFile)
	got := n.Fingerprint()
	if got["stack"] != want["stack"] || got["stack"] == without["stack"] {
		t.Fatalf("stack group %q; computed with the key %q, without %q", got["stack"], want["stack"], without["stack"])
	}
	if d := got.Differs(want); d != nil {
		t.Fatalf("Boot's fingerprint differs from its environment's in %v", d)
	}
}
