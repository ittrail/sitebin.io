package supervisor

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeCaddyOut names the file a fake caddy writes its environment to: when
// it is set, this test binary is that fake, started by StartCaddy as
// "caddy run --config … --adapter caddyfile".
const fakeCaddyOut = "SITEBIN_TEST_FAKE_CADDY_OUT"

func TestMain(m *testing.M) {
	if out := os.Getenv(fakeCaddyOut); out != "" {
		if err := os.WriteFile(out, []byte(strings.Join(os.Environ(), "\n")), 0o600); err != nil {
			os.Exit(3)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// No extra environment leaves Caddy's as it always was: nil, which exec
// reads as this process's. An extra entry comes after this process's.
func TestChildEnv(t *testing.T) {
	if env := childEnv(nil); env != nil {
		t.Errorf("childEnv(nil) = %d entries, want nil", len(env))
	}
	if env := childEnv([]string{}); env != nil {
		t.Errorf("childEnv([]) = %d entries, want nil", len(env))
	}
	t.Setenv("SITEBIN_TEST_PARENT", "p")
	got := childEnv([]string{"SITEBIN_STORAGE_TOKEN=tok"})
	want := append(os.Environ(), "SITEBIN_STORAGE_TOKEN=tok")
	if !slices.Equal(got, want) {
		t.Errorf("childEnv(one) = %q, want os.Environ() and it", got)
	}
}

// installFakeCaddy puts a copy of this test binary on PATH as caddy and
// returns where it will write the environment it starts with.
func installFakeCaddy(t *testing.T) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	name := "caddy"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	src, err := os.Open(self)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := os.OpenFile(filepath.Join(bin, name), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		dst.Close()
		t.Fatal(err)
	}
	if err := dst.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	out := filepath.Join(t.TempDir(), "env")
	t.Setenv(fakeCaddyOut, out)
	return out
}

// startedEnv starts the fake caddy with extra and returns the environment
// it saw.
func startedEnv(t *testing.T, out string, extra ...string) []string {
	t.Helper()
	os.Remove(out)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, err := StartCaddy(ctx, filepath.Join(t.TempDir(), "Caddyfile"), extra...)
	if err != nil {
		t.Fatalf("StartCaddy: %v", err)
	}
	select {
	case err := <-c.Done():
		if err != nil {
			t.Fatalf("the fake caddy exited: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the fake caddy did not exit")
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("the fake caddy wrote no environment: %v", err)
	}
	return strings.Split(string(b), "\n")
}

// lookup is the value of name in env, the last entry winning as in exec.
func lookup(env []string, name string) (string, bool) {
	val, found := "", false
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok && (k == name || (runtime.GOOS == "windows" && strings.EqualFold(k, name))) {
			val, found = v, true
		}
	}
	return val, found
}

// Caddy starts with this process's environment, plus the extra entries
// StartCaddy is given, which win over an entry of the same name. Without
// any, it inherits exactly as before.
func TestStartCaddyEnvironment(t *testing.T) {
	out := installFakeCaddy(t)
	t.Setenv("SITEBIN_TEST_PARENT", "p")

	env := startedEnv(t, out)
	if v, ok := lookup(env, "SITEBIN_TEST_PARENT"); v != "p" || !ok {
		t.Errorf("without extra environment Caddy did not inherit this process's (%q, %v)", v, ok)
	}
	if _, ok := lookup(env, "SITEBIN_STORAGE_TOKEN"); ok {
		t.Error("without extra environment Caddy got a storage token")
	}

	env = startedEnv(t, out, "SITEBIN_STORAGE_TOKEN=tok")
	if v, _ := lookup(env, "SITEBIN_STORAGE_TOKEN"); v != "tok" {
		t.Errorf("SITEBIN_STORAGE_TOKEN = %q, want the extra entry's", v)
	}
	if v, _ := lookup(env, "SITEBIN_TEST_PARENT"); v != "p" {
		t.Errorf("with extra environment Caddy lost this process's (%q)", v)
	}

	t.Setenv("SITEBIN_STORAGE_TOKEN", "operator's")
	env = startedEnv(t, out, "SITEBIN_STORAGE_TOKEN=tok")
	if v, _ := lookup(env, "SITEBIN_STORAGE_TOKEN"); v != "tok" {
		t.Errorf("SITEBIN_STORAGE_TOKEN = %q, want the extra entry over this process's", v)
	}
}

// A Caddy that cannot start says so without its environment: the storage
// token never reaches the error serve() logs.
func TestStartCaddyFailureHoldsNoEnv(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // no caddy anywhere
	const token = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	c, err := StartCaddy(context.Background(), filepath.Join(t.TempDir(), "Caddyfile"), "SITEBIN_STORAGE_TOKEN="+token)
	if err == nil {
		<-c.Done()
		t.Fatal("StartCaddy started a caddy that is not there")
	}
	if strings.Contains(err.Error(), token) || strings.Contains(err.Error(), "SITEBIN_STORAGE_TOKEN") {
		t.Errorf("the start error carries the environment: %v", err)
	}
}
