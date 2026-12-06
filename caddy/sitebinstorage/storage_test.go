package sitebinstorage

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/subtle"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/certmagic"
	"go.uber.org/zap"
)

// --- a fake backend: the storage protocol over a folder -------------------------------

// testToken is the storage token the fake backend requires.
const testToken = "tok"

// fakeBackend speaks the storage protocol at /internal/storage/ over dir, as
// the writer's certstore does (and as a follower's relay hands it on): it
// refuses a request without testToken with 403, stores and deletes in dir,
// and leases locks for the writer's 10 s, or what setLease says. notReady
// makes every answer 503 NOT_READY, as a follower's relay answers while the
// writer is unreachable; stallRefreshes makes that many refreshes hang
// until their caller gives up, renewing nothing. peer answers as the writer
// answers a follower's relay: a store of a local CA's root file
// (pki/authorities/<id>/root.crt or root.key) that dir already holds is 409
// EXISTS, and nothing is written.
type fakeBackend struct {
	t   *testing.T
	dir string
	srv *httptest.Server

	notReady       atomic.Bool
	peer           atomic.Bool
	stallRefreshes atomic.Int64
	refused        atomic.Int64 // requests without the token

	mu    sync.Mutex
	lease time.Duration
	ops   map[string]int // operation -> requests that carried the token
	names []string       // every lock name asked for
	locks map[string]fakeLease
}

type fakeLease struct {
	token string
	until time.Time
}

func newFake(t *testing.T, dir string) *fakeBackend {
	t.Helper()
	f := &fakeBackend{t: t, dir: dir, lease: 10 * time.Second, ops: map[string]int{}, locks: map[string]fakeLease{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

// setLease sets the lease of the locks granted from now on.
func (f *fakeBackend) setLease(d time.Duration) {
	f.mu.Lock()
	f.lease = d
	f.mu.Unlock()
}

// leaseTiming skips a test that holds short leases against a clock under
// -short: the image build runs the module's tests with -short, beside the
// whole build stage, and on arm64 under QEMU.
func leaseTiming(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("lease timing (leases of a few hundred ms against the clock): skipped under -short; runs in local verification")
	}
}

// url is the backend address the module is given: http://127.0.0.1:<port>.
func (f *fakeBackend) url() string { return f.srv.URL }

func (f *fakeBackend) count(op string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ops[op]
}

func (f *fakeBackend) lockNames() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.names...)
}

func fakeError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": code, "message": "fake"})
}

// fakeLockName is the writer's rule for a lock name (certstore.validName),
// restated: 1 to 255 bytes of 0x21-0x7e without "/".
func fakeLockName(name string) bool {
	if len(name) < 1 || len(name) > 255 {
		return false
	}
	for i := 0; i < len(name); i++ {
		if c := name[i]; c <= ' ' || c > '~' || c == '/' {
			return false
		}
	}
	return true
}

// caRoot is the writer's rule for a key a follower's store never replaces
// (certstore.caRoot), restated: a local CA's root, pki/authorities/<id>/
// root.crt or root.key. The intermediate is not one of them.
func caRoot(key string) bool {
	rest, ok := strings.CutPrefix(key, "pki/authorities/")
	if !ok {
		return false
	}
	id, file, ok := strings.Cut(rest, "/")
	return ok && id != "" && (file == "root.crt" || file == "root.key")
}

func (f *fakeBackend) serve(w http.ResponseWriter, r *http.Request) {
	if subtle.ConstantTimeCompare([]byte(r.Header.Get(tokenHeader)), []byte(testToken)) != 1 {
		f.refused.Add(1)
		fakeError(w, http.StatusForbidden, "FORBIDDEN")
		return
	}
	op, ok := strings.CutPrefix(r.URL.Path, "/internal/storage/")
	if !ok {
		fakeError(w, http.StatusNotFound, "NOT_FOUND")
		return
	}
	f.mu.Lock()
	f.ops[op]++
	f.mu.Unlock()
	if f.notReady.Load() {
		fakeError(w, http.StatusServiceUnavailable, "NOT_READY")
		return
	}
	q := r.URL.Query()
	want := map[string]string{"load": "GET", "stat": "GET", "store": "PUT", "delete": "POST", "lock": "POST", "refresh": "POST", "unlock": "POST"}[op]
	if want == "" || r.Method != want {
		fakeError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED")
		return
	}
	switch op {
	case "load", "stat", "store", "delete":
		key := q.Get("key")
		if !validKey(key) {
			fakeError(w, http.StatusBadRequest, "BAD_KEY")
			return
		}
		p := filepath.Join(f.dir, filepath.FromSlash(key))
		switch op {
		case "load":
			fi, err := os.Stat(p)
			if err != nil || fi.IsDir() {
				fakeError(w, http.StatusNotFound, "NOT_FOUND")
				return
			}
			b, err := os.ReadFile(p)
			if err != nil {
				fakeError(w, http.StatusInternalServerError, "INTERNAL")
				return
			}
			w.Write(b)
		case "stat":
			fi, err := os.Stat(p)
			if err != nil {
				fakeError(w, http.StatusNotFound, "NOT_FOUND")
				return
			}
			info := map[string]any{"key": key, "modified": fi.ModTime().UTC().Format(time.RFC3339Nano), "terminal": !fi.IsDir()}
			if !fi.IsDir() {
				info["size"] = fi.Size()
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(info)
		case "store":
			if _, err := os.Lstat(p); err == nil && f.peer.Load() && caRoot(key) {
				fakeError(w, http.StatusConflict, "EXISTS")
				return
			}
			b, err := io.ReadAll(r.Body)
			if err != nil {
				fakeError(w, http.StatusServiceUnavailable, "INCOMPLETE_BODY")
				return
			}
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				fakeError(w, http.StatusInternalServerError, "INTERNAL")
				return
			}
			if err := os.WriteFile(p, b, 0o600); err != nil {
				fakeError(w, http.StatusInternalServerError, "INTERNAL")
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case "delete":
			if err := os.RemoveAll(p); err != nil {
				fakeError(w, http.StatusInternalServerError, "INTERNAL")
				return
			}
			w.WriteHeader(http.StatusNoContent)
		}
	default:
		name := q.Get("name")
		f.mu.Lock()
		f.names = append(f.names, name)
		f.mu.Unlock()
		if !fakeLockName(name) {
			fakeError(w, http.StatusBadRequest, "BAD_KEY")
			return
		}
		token := q.Get("token")
		if op == "refresh" && f.stallRefreshes.Add(-1) >= 0 {
			<-r.Context().Done() // the caller gave up; nothing was renewed
			return
		}
		now := time.Now()
		f.mu.Lock()
		le, held := f.locks[name]
		live := held && now.Before(le.until)
		mine := held && token != "" && le.token == token
		switch op {
		case "lock":
			if live {
				f.mu.Unlock()
				w.Header().Set("Retry-After", "1")
				fakeError(w, http.StatusConflict, "LOCKED")
				return
			}
			b := make([]byte, 16)
			rand.Read(b)
			tok := hex.EncodeToString(b)
			f.locks[name] = fakeLease{token: tok, until: now.Add(f.lease)}
			f.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]string{"token": tok})
		case "refresh":
			if !live || !mine {
				f.mu.Unlock()
				fakeError(w, http.StatusConflict, "LOCK_LOST")
				return
			}
			f.locks[name] = fakeLease{token: le.token, until: now.Add(f.lease)}
			f.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case "unlock":
			if !mine {
				f.mu.Unlock()
				fakeError(w, http.StatusConflict, "LOCK_LOST")
				return
			}
			delete(f.locks, name)
			f.mu.Unlock()
			if !live {
				fakeError(w, http.StatusConflict, "LOCK_LOST")
				return
			}
			w.WriteHeader(http.StatusNoContent)
		}
	}
}

// --- the module under test ---------------------------------------------------------------

// moduleOpts are a test module's timings and clock; zero takes the test
// default.
type moduleOpts struct {
	token        string
	refreshEvery time.Duration
	pollEvery    time.Duration
	readThrough  time.Duration
	now          func() time.Time
}

// newModule provisions and validates a module with root and backend, and
// returns its certmagic.Storage. Tests poll every 20 ms, refresh every
// 50 ms and give a read-through 1 s, on the real clock, unless o says
// otherwise.
func newModule(t *testing.T, root, backend string, o moduleOpts) certmagic.Storage {
	t.Helper()
	if o.token == "" {
		o.token = testToken
	}
	if o.refreshEvery == 0 {
		o.refreshEvery = 50 * time.Millisecond
	}
	if o.pollEvery == 0 {
		o.pollEvery = 20 * time.Millisecond
	}
	if o.readThrough == 0 {
		o.readThrough = time.Second
	}
	s := &Storage{Root: root, Backend: backend, Token: o.token,
		refreshEvery: o.refreshEvery, pollEvery: o.pollEvery, readThroughTimeout: o.readThrough, now: o.now}
	ctx, cancel := caddy.NewContext(caddy.Context{Context: context.Background()})
	t.Cleanup(cancel)
	if err := s.Provision(ctx); err != nil {
		t.Fatalf("Provision: %v", err)
	}
	if err := s.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	cm, err := s.CertMagicStorage()
	if err != nil {
		t.Fatalf("CertMagicStorage: %v", err)
	}
	return cm
}

// downBackend is a loopback address nothing listens on.
func downBackend(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	return "http://" + addr
}

func writeFile(t *testing.T, dir, key, value string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(key))
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(value), 0o600); err != nil {
		t.Fatal(err)
	}
}

// bounded runs f and fails the test when it has not returned within d.
func bounded(t *testing.T, d time.Duration, what string, f func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		return err
	case <-time.After(d):
		t.Fatalf("%s did not return within %v", what, d)
		return nil
	}
}

func testCtx(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

// --- the module and its configuration ------------------------------------------------------

func TestModuleRegistered(t *testing.T) {
	info, err := caddy.GetModule("caddy.storage.sitebin")
	if err != nil {
		t.Fatal(err)
	}
	m := info.New()
	if _, ok := m.(caddy.StorageConverter); !ok {
		t.Errorf("%T is no caddy.StorageConverter", m)
	}
	if _, ok := m.(caddyfile.Unmarshaler); !ok {
		t.Errorf("%T is no caddyfile.Unmarshaler", m)
	}
	if _, ok := m.(caddy.Provisioner); !ok {
		t.Errorf("%T is no caddy.Provisioner", m)
	}
	if _, ok := m.(caddy.Validator); !ok {
		t.Errorf("%T is no caddy.Validator", m)
	}
}

// unmarshal parses a Caddyfile global "storage" option the way Caddy's own
// adapter does: past the option's name, the module's name selects it.
func unmarshal(t *testing.T, input string) (*Storage, error) {
	t.Helper()
	d := caddyfile.NewTestDispenser(input)
	if !d.Next() || d.Val() != "storage" || !d.NextArg() || d.Val() != "sitebin" {
		t.Fatalf("not a storage sitebin option: %q", input)
	}
	unm, err := caddyfile.UnmarshalModule(d, "caddy.storage.sitebin")
	if err != nil {
		return nil, err
	}
	return unm.(*Storage), nil
}

func TestUnmarshalCaddyfile(t *testing.T) {
	s, err := unmarshal(t, "storage sitebin {\n\troot /data/caddy\n\tbackend http://127.0.0.1:9000\n\ttoken {env.SITEBIN_STORAGE_TOKEN}\n}")
	if err != nil {
		t.Fatal(err)
	}
	if s.Root != "/data/caddy" || s.Backend != "http://127.0.0.1:9000" || s.Token != "{env.SITEBIN_STORAGE_TOKEN}" {
		t.Errorf("parsed %+v", *s)
	}
	if err := s.Validate(); err != nil {
		t.Errorf("Validate: %v", err)
	}

	for _, bad := range []struct{ name, input string }{
		{"a relative root", "storage sitebin {\n\troot data/caddy\n\tbackend http://127.0.0.1:9000\n\ttoken t\n}"},
		{"a backend off loopback", "storage sitebin {\n\troot /data/caddy\n\tbackend http://10.0.0.1:9000\n\ttoken t\n}"},
		{"an unknown subdirective", "storage sitebin {\n\troot /data/caddy\n\tbackend http://127.0.0.1:9000\n\ttoken t\n\tcache on\n}"},
		{"a subdirective without its value", "storage sitebin {\n\troot\n\tbackend http://127.0.0.1:9000\n\ttoken t\n}"},
		{"a subdirective with two values", "storage sitebin {\n\troot /data/caddy /x\n\tbackend http://127.0.0.1:9000\n\ttoken t\n}"},
		{"an argument after the module name", "storage sitebin /data/caddy {\n\tbackend http://127.0.0.1:9000\n\ttoken t\n}"},
	} {
		s, err := unmarshal(t, bad.input)
		if err == nil {
			err = s.Validate()
		}
		if err == nil {
			t.Errorf("%s: accepted", bad.name)
		}
	}

	t.Run("Provision resolves the token from the environment", func(t *testing.T) {
		dir := t.TempDir()
		f := newFake(t, dir)
		t.Setenv("SITEBIN_STORAGE_TOKEN", testToken)
		s := &Storage{Root: dir, Backend: f.url(), Token: "{env.SITEBIN_STORAGE_TOKEN}"}
		ctx, cancel := caddy.NewContext(caddy.Context{Context: context.Background()})
		defer cancel()
		if err := s.Provision(ctx); err != nil {
			t.Fatal(err)
		}
		if s.Token != "{env.SITEBIN_STORAGE_TOKEN}" {
			t.Errorf("Token = %q after Provision, want the placeholder kept", s.Token)
		}
		cm, err := s.CertMagicStorage()
		if err != nil {
			t.Fatal(err)
		}
		if err := cm.Store(testCtx(t, 5*time.Second), "a/b", []byte("v")); err != nil {
			t.Errorf("Store with the resolved token: %v", err)
		}
		if f.refused.Load() != 0 || f.count("store") != 1 {
			t.Errorf("the backend refused %d, stored %d", f.refused.Load(), f.count("store"))
		}
	})
	t.Run("Provision fails without the token", func(t *testing.T) {
		t.Setenv("SITEBIN_STORAGE_TOKEN", "")
		os.Unsetenv("SITEBIN_STORAGE_TOKEN")
		for _, tok := range []string{"{env.SITEBIN_STORAGE_TOKEN}", "", "{unknown.placeholder}"} {
			s := &Storage{Root: t.TempDir(), Backend: "http://127.0.0.1:9000", Token: tok}
			ctx, cancel := caddy.NewContext(caddy.Context{Context: context.Background()})
			err := s.Provision(ctx)
			cancel()
			if err == nil {
				t.Errorf("Provision with token %q succeeded", tok)
			}
		}
	})
}

func TestValidate(t *testing.T) {
	root := t.TempDir()
	for _, c := range []struct {
		root, backend string
		ok            bool
	}{
		{root, "http://127.0.0.1:9000", true},
		{root, "http://[::1]:9000", true},
		{root, "http://127.0.0.1:41234", true},
		{"/data/caddy", "http://127.0.0.1:9000", true},
		{"", "http://127.0.0.1:9000", false},
		{"data/caddy", "http://127.0.0.1:9000", false},
		{root, "", false},
		{root, "http://10.0.0.1:9000", false},
		{root, "http://localhost:9000", false},
		{root, "http://127.0.0.2:9000", false},
		{root, "http://[::ffff:127.0.0.1]:9000", false},
		{root, "https://127.0.0.1:9000", false},
		{root, "http://127.0.0.1", false},
		{root, "http://127.0.0.1:0", false},
		{root, "http://127.0.0.1:9000/", false},
		{root, "http://127.0.0.1:9000/x", false},
		{root, "http://127.0.0.1:9000?a=b", false},
		{root, "http://127.0.0.1:9000#f", false},
		{root, "http://u:p@127.0.0.1:9000", false},
		{root, "127.0.0.1:9000", false},
	} {
		s := &Storage{Root: c.root, Backend: c.backend}
		if err := s.Validate(); (err == nil) != c.ok {
			t.Errorf("Validate(root %q, backend %q) = %v, want ok %v", c.root, c.backend, err, c.ok)
		}
	}
}

// --- reads ----------------------------------------------------------------------------------

// With the backend down, what the node holds still loads; a write and a lock
// fail, and a key the node lacks is not there.
func TestReadsAreLocal(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "certificates/local/example.test/example.test.crt", "pem")
	cm := newModule(t, root, downBackend(t), moduleOpts{})
	ctx := testCtx(t, 10*time.Second)

	b, err := cm.Load(ctx, "certificates/local/example.test/example.test.crt")
	if err != nil || string(b) != "pem" {
		t.Errorf("Load = %q, %v", b, err)
	}
	info, err := cm.Stat(ctx, "certificates/local/example.test/example.test.crt")
	if err != nil || info.Size != 3 || !info.IsTerminal || info.Key != "certificates/local/example.test/example.test.crt" {
		t.Errorf("Stat = %+v, %v", info, err)
	}
	if !cm.Exists(ctx, "certificates/local") {
		t.Error("Exists(a local folder) = false")
	}
	keys, err := cm.List(ctx, "certificates", true)
	if err != nil || strings.Join(keys, " ") != "certificates/local certificates/local/example.test certificates/local/example.test/example.test.crt" {
		t.Errorf("List = %q, %v", keys, err)
	}
	if err := cm.Store(ctx, "certificates/local/x/x.crt", []byte("x")); err == nil {
		t.Error("Store with the backend down succeeded")
	}
	if err := cm.Delete(ctx, "certificates/local/example.test/example.test.crt"); err == nil {
		t.Error("Delete with the backend down succeeded")
	}
	if _, err := os.Stat(filepath.Join(root, "certificates", "local", "example.test", "example.test.crt")); err != nil {
		t.Errorf("a failed Delete touched the local copy: %v", err)
	}
	err = bounded(t, 5*time.Second, "Lock with the backend down", func() error { return cm.Lock(ctx, "issue_cert_example.test") })
	if err == nil {
		t.Error("Lock with the backend down succeeded")
	}
	if _, err := cm.Load(ctx, "certificates/local/other.test/other.test.crt"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Load of a missing key with the backend down = %v, want fs.ErrNotExist", err)
	}
}

// A challenge token always asks the backend: the writer's copy wins over a
// node's, which replication may not have caught up with.
func TestChallengeTokensReadThrough(t *testing.T) {
	local, remote := t.TempDir(), t.TempDir()
	const k = "acme/acme-v02.api.letsencrypt.org-directory/challenge_tokens/example.test.json"
	writeFile(t, local, k, "old")
	writeFile(t, remote, k, "new")
	f := newFake(t, remote)
	cm := newModule(t, local, f.url(), moduleOpts{})
	ctx := testCtx(t, 10*time.Second)

	b, err := cm.Load(ctx, k)
	if err != nil || string(b) != "new" {
		t.Errorf("Load = %q, %v; want the backend's \"new\"", b, err)
	}
	info, err := cm.Stat(ctx, k)
	if err != nil || info.Size != 3 || !info.IsTerminal || info.Key != k || info.Modified.IsZero() {
		t.Errorf("Stat = %+v, %v", info, err)
	}
	if f.count("load") != 1 || f.count("stat") != 1 {
		t.Errorf("backend loads %d, stats %d; want 1 each", f.count("load"), f.count("stat"))
	}

	// Gone at the writer: gone, whatever the node still holds.
	os.Remove(filepath.Join(remote, filepath.FromSlash(k)))
	if _, err := cm.Load(ctx, k); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Load of a token the backend lacks = %v, want fs.ErrNotExist", err)
	}
	if cm.Exists(ctx, k) {
		t.Error("Exists of a token the backend lacks = true")
	}

	// A backend that cannot answer is an error, never "not there".
	f.notReady.Store(true)
	if _, err := cm.Load(ctx, k); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Load of a token with the backend not ready = %v, want an error that is not fs.ErrNotExist", err)
	}
	if _, err := cm.Stat(ctx, k); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Stat of a token with the backend not ready = %v", err)
	}
	down := newModule(t, local, downBackend(t), moduleOpts{})
	if _, err := down.Load(ctx, k); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Load of a token with the backend down = %v, want an error that is not fs.ErrNotExist", err)
	}
}

// A key the node does not hold yet is asked of the backend; when the backend
// cannot answer, it is not there.
func TestMissReadsThrough(t *testing.T) {
	local, remote := t.TempDir(), t.TempDir()
	const k = "certificates/acme-v02.api.letsencrypt.org-directory/example.test/example.test.crt"
	writeFile(t, remote, k, "fresh")
	f := newFake(t, remote)
	cm := newModule(t, local, f.url(), moduleOpts{})
	ctx := testCtx(t, 10*time.Second)

	b, err := cm.Load(ctx, k)
	if err != nil || string(b) != "fresh" {
		t.Errorf("Load = %q, %v", b, err)
	}
	info, err := cm.Stat(ctx, k)
	if err != nil || info.Size != 5 || !info.IsTerminal || info.Key != k {
		t.Errorf("Stat = %+v, %v", info, err)
	}
	if !cm.Exists(ctx, k) {
		t.Error("Exists = false")
	}
	info, err = cm.Stat(ctx, "certificates")
	if err != nil || info.IsTerminal {
		t.Errorf("Stat of a backend folder = %+v, %v", info, err)
	}
	if _, err := cm.Load(ctx, "certificates/none/none.crt"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Load of a key nobody has = %v, want fs.ErrNotExist", err)
	}
	if cm.Exists(ctx, "certificates/none/none.crt") {
		t.Error("Exists of a key nobody has = true")
	}
	// A list is the node's own copy only.
	if keys, err := cm.List(ctx, "certificates", true); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("List of a prefix only the backend has = %q, %v; want fs.ErrNotExist", keys, err)
	}

	f.notReady.Store(true)
	if _, err := cm.Load(ctx, k); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Load with the backend not ready = %v, want fs.ErrNotExist", err)
	}
	if _, err := cm.Stat(ctx, k); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Stat with the backend not ready = %v, want fs.ErrNotExist", err)
	}
	if cm.Exists(ctx, k) {
		t.Error("Exists with the backend not ready = true")
	}
	down := newModule(t, local, downBackend(t), moduleOpts{})
	if _, err := down.Load(ctx, k); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Load with the backend down = %v, want fs.ErrNotExist", err)
	}
}

// A key below pki/ is Caddy's local CA. A node whose copy lacks one, and
// whose read-through gets no answer (the backend times out, answers 503, or
// is down), never takes it for missing: Caddy would make a CA of its own,
// and its store could replace the cluster's. Load and Stat are errors that
// are not fs.ErrNotExist, and Exists is true. A certificate's key under the
// same conditions is still not there. An answer still counts: a CA key the
// writer lacks is not there (so a cluster makes its first CA), one only the
// writer holds is the writer's, and one the node holds is read from its copy
// without the writer.
func TestPKIReadThroughWithoutAnAnswerIsAnError(t *testing.T) {
	const (
		rootCrt = "pki/authorities/local/root.crt"
		rootKey = "pki/authorities/local/root.key"
		inter   = "pki/authorities/local/intermediate.crt"
		cert    = "certificates/local/example.test/example.test.crt"
	)
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done() // never answers; the module gives up
	}))
	t.Cleanup(hang.Close)
	notReady := newFake(t, t.TempDir())
	notReady.notReady.Store(true)

	for _, b := range []struct{ name, url string }{
		{"the backend times out", hang.URL},
		{"the backend answers 503", notReady.url()},
		{"the backend is down", downBackend(t)},
	} {
		local := t.TempDir()
		writeFile(t, local, inter, "the node's intermediate")
		cm := newModule(t, local, b.url, moduleOpts{readThrough: 200 * time.Millisecond})
		ctx := testCtx(t, 30*time.Second)
		for _, k := range []string{rootCrt, rootKey} {
			if v, err := cm.Load(ctx, k); err == nil || errors.Is(err, fs.ErrNotExist) || v != nil {
				t.Errorf("%s: Load(%s) = %q, %v; want an error that is not fs.ErrNotExist", b.name, k, v, err)
			}
			if info, err := cm.Stat(ctx, k); err == nil || errors.Is(err, fs.ErrNotExist) {
				t.Errorf("%s: Stat(%s) = %+v, %v; want an error that is not fs.ErrNotExist", b.name, k, info, err)
			}
			if !cm.Exists(ctx, k) {
				t.Errorf("%s: Exists(%s) = false; an unanswered read of the CA is not \"not there\"", b.name, k)
			}
		}
		if _, err := cm.Load(ctx, cert); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s: Load of a certificate the node lacks = %v, want fs.ErrNotExist", b.name, err)
		}
		if _, err := cm.Stat(ctx, cert); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s: Stat of a certificate the node lacks = %v, want fs.ErrNotExist", b.name, err)
		}
		if cm.Exists(ctx, cert) {
			t.Errorf("%s: Exists of a certificate the node lacks = true", b.name)
		}
		if v, err := cm.Load(ctx, inter); err != nil || string(v) != "the node's intermediate" {
			t.Errorf("%s: Load of a CA key the node holds = %q, %v; want the node's copy", b.name, v, err)
		}
	}

	// The writer answers.
	remote := t.TempDir()
	writeFile(t, remote, rootCrt, "the writer's root")
	f := newFake(t, remote)
	cm := newModule(t, t.TempDir(), f.url(), moduleOpts{})
	ctx := testCtx(t, 10*time.Second)
	if v, err := cm.Load(ctx, rootCrt); err != nil || string(v) != "the writer's root" {
		t.Errorf("Load of a CA key only the writer holds = %q, %v", v, err)
	}
	if _, err := cm.Load(ctx, rootKey); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Load of a CA key the writer lacks = %v, want fs.ErrNotExist", err)
	}
	if _, err := cm.Stat(ctx, rootKey); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Stat of a CA key the writer lacks = %v, want fs.ErrNotExist", err)
	}
	if cm.Exists(ctx, rootKey) {
		t.Error("Exists of a CA key the writer lacks = true")
	}
}

// applyDeletion is what a follower's applier does with a Caddy key's
// deletion: the file goes, and every folder it left empty goes with it, up
// to but never including root.
func applyDeletion(t *testing.T, root, key string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(key))
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	for d := filepath.Dir(p); d != root; d = filepath.Dir(d) {
		if err := os.Remove(d); err != nil {
			break // not empty
		}
	}
}

// certmagic deletes a site's certificate, key and metadata, then the site
// folder they emptied. A follower's Caddy sends those deletes to the writer,
// and replication applies each key's deletion to the follower's copy, whose
// applier removes the folder the deletes emptied; the issuer's folder, which
// holds another site, stays. Exists of the site folder there is false, as
// FileStorage answers on the writer's tree after the same deletes, whether
// the writer answers the read-through or not.
func TestExistsOfADeletedFolderOnAFollower(t *testing.T) {
	const issuer = "acme"
	site := certmagic.StorageKeys.CertsSitePrefix(issuer, "example.test")
	keys := []string{
		certmagic.StorageKeys.SiteCert(issuer, "example.test"),
		certmagic.StorageKeys.SitePrivateKey(issuer, "example.test"),
		certmagic.StorageKeys.SiteMeta(issuer, "example.test"),
	}
	other := certmagic.StorageKeys.SiteCert(issuer, "other.test")
	follower, writer := t.TempDir(), t.TempDir()
	for _, dir := range []string{follower, writer} {
		for _, k := range append(keys, other) {
			writeFile(t, dir, k, "pem")
		}
	}
	f := newFake(t, writer)
	cm := newModule(t, follower, f.url(), moduleOpts{})
	ctx := testCtx(t, 10*time.Second)

	for _, k := range append(keys, site) { // certmagic's order
		if err := cm.Delete(ctx, k); err != nil {
			t.Fatalf("Delete(%s): %v", k, err)
		}
	}
	for _, k := range keys { // replication: each key unit's deletion
		applyDeletion(t, follower, k)
	}
	ref := &certmagic.FileStorage{Path: writer}
	if ref.Exists(ctx, site) {
		t.Fatal("FileStorage still finds the site folder after certmagic's deletes: this test would prove nothing")
	}
	if !ref.Exists(ctx, "certificates/"+issuer) {
		t.Fatal("FileStorage lost the issuer's folder: this test would prove nothing")
	}

	if cm.Exists(ctx, site) {
		t.Errorf("Exists(%s) on the follower = true; FileStorage on the writer's tree says false", site)
	}
	if !cm.Exists(ctx, "certificates/"+issuer) {
		t.Error("Exists of the issuer's folder, which holds another site, = false on the follower")
	}
	down := newModule(t, follower, downBackend(t), moduleOpts{})
	if down.Exists(ctx, site) {
		t.Errorf("Exists(%s) on the follower with the writer down = true; FileStorage on the writer's tree says false", site)
	}
}

// --- writes and the protocol's answers ---------------------------------------------------------

// A store and a delete go to the backend and nowhere else; the node's copy
// changes only by replication.
func TestWritesGoToTheBackend(t *testing.T) {
	local, remote := t.TempDir(), t.TempDir()
	f := newFake(t, remote)
	cm := newModule(t, local, f.url(), moduleOpts{})
	ctx := testCtx(t, 10*time.Second)
	const k = "certificates/local/example.test/example.test.key"

	if err := cm.Store(ctx, k, []byte("key")); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(remote, filepath.FromSlash(k))); err != nil || string(b) != "key" {
		t.Errorf("the backend's copy = %q, %v", b, err)
	}
	if entries, _ := os.ReadDir(local); len(entries) != 0 {
		t.Errorf("a store wrote the node's copy: %v", entries)
	}
	writeFile(t, local, k, "key")
	if err := cm.Delete(ctx, k); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(remote, filepath.FromSlash(k))); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the backend still holds the key: %v", err)
	}
	if _, err := os.Stat(filepath.Join(local, filepath.FromSlash(k))); err != nil {
		t.Errorf("a delete removed the node's copy: %v", err)
	}

	// The writer's limit is the module's too: nothing over 4 MiB is sent.
	before := f.count("store")
	if err := cm.Store(ctx, "big", make([]byte, 4<<20+1)); err == nil {
		t.Error("a store over 4 MiB succeeded")
	}
	if f.count("store") != before {
		t.Error("a store over 4 MiB was sent")
	}
	if err := cm.Store(ctx, "big", make([]byte, 4<<20)); err != nil {
		t.Errorf("a store of 4 MiB: %v", err)
	}
	if b, err := cm.Load(ctx, "big"); err != nil || len(b) != 4<<20 {
		t.Errorf("a load of 4 MiB read through = %d bytes, %v", len(b), err)
	}

	// A key the protocol refuses is refused here, and never sent.
	before = f.count("store") + f.count("delete") + f.count("load")
	for _, k := range []string{"../x", "locks/x.lock", "Caddyfile", "a//b", "a b", "a/.sitebin-tmp-0123456789abcdef"} {
		if err := cm.Store(ctx, k, []byte("x")); err == nil {
			t.Errorf("Store(%q) succeeded", k)
		}
		if err := cm.Delete(ctx, k); err == nil {
			t.Errorf("Delete(%q) succeeded", k)
		}
		if _, err := cm.Load(ctx, k); err == nil || errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Load(%q) = %v, want a refusal", k, err)
		}
		if cm.Exists(ctx, k) {
			t.Errorf("Exists(%q) = true", k)
		}
	}
	if after := f.count("store") + f.count("delete") + f.count("load"); after != before {
		t.Errorf("refused keys reached the backend (%d requests)", after-before)
	}
}

// A follower's relay answers 503 NOT_READY while the writer cannot be
// reached: a store and a delete fail (certmagic retries), a lock keeps
// polling until it is granted.
func TestNotReadyAnswers(t *testing.T) {
	remote := t.TempDir()
	f := newFake(t, remote)
	cm := newModule(t, t.TempDir(), f.url(), moduleOpts{})
	ctx := testCtx(t, 10*time.Second)

	f.notReady.Store(true)
	if err := cm.Store(ctx, "a/b", []byte("v")); err == nil {
		t.Error("Store on 503 succeeded")
	}
	if err := cm.Delete(ctx, "a/b"); err == nil {
		t.Error("Delete on 503 succeeded")
	}

	got := make(chan error, 1)
	go func() { got <- cm.Lock(ctx, "issue_cert_example.test") }()
	deadline := time.Now().Add(5 * time.Second)
	for f.count("lock") < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case err := <-got:
		t.Fatalf("Lock returned on 503: %v", err)
	default:
	}
	if f.count("lock") < 3 {
		t.Fatalf("Lock asked %d times on 503, want it polling", f.count("lock"))
	}
	f.notReady.Store(false)
	select {
	case err := <-got:
		if err != nil {
			t.Fatalf("Lock once ready: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Lock did not return once the backend was ready")
	}
	if err := cm.Unlock(ctx, "issue_cert_example.test"); err != nil {
		t.Errorf("Unlock: %v", err)
	}
	if err := cm.Unlock(ctx, "issue_cert_example.test"); err == nil {
		t.Error("a second Unlock succeeded")
	}
}

// --- locks ------------------------------------------------------------------------------------

// testClock is a module clock the test moves by hand.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func newTestClock() *testClock {
	return &testClock{t: time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)}
}

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// A Lock gives up once every answer for 60 s on the module's clock was 503
// (the writer unavailable), with no other answer between them: it fails, and
// frees the name in this process. A lock held elsewhere (409 LOCKED) is
// waited for however long it takes, and a LOCKED answer starts the 60 s
// again. A backend that does not answer at all fails the Lock at once.
func TestLockGivesUpAfter60sOf503(t *testing.T) {
	const (
		name = "issue_cert_example.test"
		gave = "sitebin storage: the writer was unavailable for 60s"
	)
	f := newFake(t, t.TempDir())
	f.setLease(time.Hour) // the other holder's lease outlasts the test: only the module's clock is timed
	clock := newTestClock()
	cm := newModule(t, t.TempDir(), f.url(), moduleOpts{now: clock.now})
	other := newModule(t, t.TempDir(), f.url(), moduleOpts{})
	ctx := testCtx(t, 2*time.Minute)

	// asked waits, for at most 30 s of real time, until the backend has
	// had n more lock requests from the Lock that answers on got, which must
	// not return meanwhile.
	asked := func(what string, n int, got <-chan error) {
		t.Helper()
		want := f.count("lock") + n
		deadline := time.Now().Add(30 * time.Second)
		for f.count("lock") < want {
			select {
			case err := <-got:
				t.Fatalf("%s: the Lock returned: %v", what, err)
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: the Lock asked the backend %d times, want %d", what, f.count("lock"), want)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	waiting := func(what string, got <-chan error) {
		t.Helper()
		select {
		case err := <-got:
			t.Fatalf("%s: the Lock returned: %v", what, err)
		default:
		}
	}
	gaveUp := func(what string, got <-chan error) {
		t.Helper()
		select {
		case err := <-got:
			if err == nil || err.Error() != gave {
				t.Errorf("%s: the Lock = %v, want %q", what, err, gave)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("%s: the Lock did not give up", what)
		}
	}
	lock := func() <-chan error {
		got := make(chan error, 1)
		go func() { got <- cm.Lock(ctx, name) }()
		return got
	}

	// 503 for 60 s.
	f.notReady.Store(true)
	got := lock()
	asked("503 from the start", 2, got)
	clock.add(59 * time.Second)
	asked("503 for 59 s", 2, got)
	waiting("503 for 59 s", got)
	clock.add(time.Second)
	gaveUp("503 for 60 s", got)
	f.notReady.Store(false)
	if err := bounded(t, 30*time.Second, "a Lock after giving up", func() error { return cm.Lock(ctx, name) }); err != nil {
		t.Fatalf("a Lock once the writer answers again: %v", err)
	}
	if err := cm.Unlock(ctx, name); err != nil {
		t.Fatal(err)
	}

	// 409 LOCKED for 120 s: still waiting, and granted once the holder unlocks.
	if err := other.Lock(ctx, name); err != nil {
		t.Fatal(err)
	}
	got = lock()
	asked("LOCKED from the start", 2, got)
	for range 4 {
		clock.add(30 * time.Second)
		asked("LOCKED", 2, got)
	}
	waiting("LOCKED for 120 s", got)
	if err := other.Unlock(ctx, name); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-got:
		if err != nil {
			t.Fatalf("the Lock once the other holder unlocked: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the Lock was not granted once the other holder unlocked")
	}
	if err := cm.Unlock(ctx, name); err != nil {
		t.Fatal(err)
	}

	// A LOCKED answer between 503s starts the 60 s again.
	if err := other.Lock(ctx, name); err != nil {
		t.Fatal(err)
	}
	f.notReady.Store(true)
	got = lock()
	asked("503 before LOCKED", 2, got)
	clock.add(59 * time.Second)
	asked("503 for 59 s before LOCKED", 2, got)
	f.notReady.Store(false)
	asked("LOCKED after 59 s of 503", 2, got)
	f.notReady.Store(true)
	asked("503 again", 2, got)
	clock.add(59 * time.Second)
	asked("503 again for 59 s", 2, got)
	waiting("59 s of 503 since a LOCKED (118 s since the first 503)", got)
	clock.add(time.Second)
	gaveUp("60 s of 503 since a LOCKED", got)
	f.notReady.Store(false)
	if err := other.Unlock(ctx, name); err != nil {
		t.Fatal(err)
	}

	// No answer at all: an error at once, without the clock moving.
	down := newModule(t, t.TempDir(), downBackend(t), moduleOpts{now: clock.now})
	err := bounded(t, 30*time.Second, "a Lock with the backend down", func() error { return down.Lock(ctx, name) })
	if err == nil || err.Error() == gave {
		t.Errorf("a Lock with the backend down = %v, want the transport's error", err)
	}
}

// A lock held past three leases stays held: the module refreshes it.
func TestLockRefreshes(t *testing.T) {
	leaseTiming(t)
	f := newFake(t, t.TempDir())
	f.setLease(200 * time.Millisecond)
	a := newModule(t, t.TempDir(), f.url(), moduleOpts{refreshEvery: 50 * time.Millisecond})
	b := newModule(t, t.TempDir(), f.url(), moduleOpts{})
	ctx := testCtx(t, 10*time.Second)
	const name = "issue_cert_example.test"

	if err := a.Lock(ctx, name); err != nil {
		t.Fatal(err)
	}
	// b tries for 3.5 leases and never gets it.
	short, cancel := context.WithTimeout(ctx, 700*time.Millisecond)
	defer cancel()
	if err := bounded(t, 5*time.Second, "a contended Lock", func() error { return b.Lock(short, name) }); err == nil {
		t.Fatal("a second holder got a refreshed lock")
	}
	if f.count("refresh") < 3 {
		t.Errorf("%d refreshes in 700 ms, want at least 3", f.count("refresh"))
	}
	if err := a.Unlock(ctx, name); err != nil {
		t.Errorf("Unlock after three leases: %v", err)
	}
	if err := bounded(t, 5*time.Second, "Lock after Unlock", func() error { return b.Lock(ctx, name) }); err != nil {
		t.Fatalf("Lock after Unlock: %v", err)
	}
	if err := b.Unlock(ctx, name); err != nil {
		t.Error(err)
	}
	// Refreshing ends with the unlock.
	n := f.count("refresh")
	time.Sleep(200 * time.Millisecond)
	if f.count("refresh") != n {
		t.Errorf("refreshes went on after Unlock (%d -> %d)", n, f.count("refresh"))
	}
}

// certmagic names locks after an ACME account's email or a domain: whatever
// the name, the module sends one the writer accepts, the same on every node,
// so two nodes still exclude each other.
func TestLockNamesAreSanitised(t *testing.T) {
	f := newFake(t, t.TempDir())
	a := newModule(t, t.TempDir(), f.url(), moduleOpts{})
	b := newModule(t, t.TempDir(), f.url(), moduleOpts{})
	ctx := testCtx(t, 10*time.Second)
	for _, name := range []string{
		"register_acme_account_jürgen@example.test",
		"register_acme_account_ops/team@example.test",
		"issue_cert_" + strings.Repeat("a", 289),
		"Issue_Cert_Example.Test",
		"",
		"/",
		"日本",
	} {
		if err := a.Lock(ctx, name); err != nil {
			t.Errorf("Lock(%.40q): %v", name, err)
			continue
		}
		short, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
		if err := b.Lock(short, name); err == nil {
			t.Errorf("Lock(%.40q) on a second node succeeded while the first held it", name)
			b.Unlock(ctx, name)
		}
		cancel()
		if err := a.Unlock(ctx, name); err != nil {
			t.Errorf("Unlock(%.40q): %v", name, err)
		}
	}
	for _, n := range f.lockNames() {
		if !fakeLockName(n) {
			t.Errorf("the module sent the lock name %q", n)
		}
	}
	if lockName("register_acme_account_ops@example.test") != "register_acme_account_ops@example.test" {
		t.Errorf("a plain name changed: %q", lockName("register_acme_account_ops@example.test"))
	}
	long := lockName("issue_cert_" + strings.Repeat("a", 289))
	if long != lockName("issue_cert_"+strings.Repeat("a", 289)) || !strings.HasPrefix(long, "h-") || len(long) != 66 {
		t.Errorf("a 300-byte name became %q", long)
	}
}

// Two goroutines of one process lock one name (a maintenance renewal and a
// handshake's, say). The first's lease runs out while the writer cannot be
// reached; the second still waits here for the first's Unlock before it asks
// the writer at all, and that Unlock says the lock was lost and frees nothing
// the second holds.
func TestALapsedHoldNeverFreesItsSuccessor(t *testing.T) {
	leaseTiming(t)
	f := newFake(t, t.TempDir())
	f.setLease(200 * time.Millisecond)
	s := newModule(t, t.TempDir(), f.url(), moduleOpts{})
	other := newModule(t, t.TempDir(), f.url(), moduleOpts{})
	ctx := testCtx(t, 20*time.Second)
	const name = "issue_cert_a.test"

	if err := s.Lock(ctx, name); err != nil { // the first holder
		t.Fatal(err)
	}
	f.notReady.Store(true)
	time.Sleep(400 * time.Millisecond) // its refreshes fail; its lease runs out
	f.setLease(10 * time.Second)       // the next holder's lease is long: only the lapse is timed
	asked := f.count("lock")
	second := make(chan error, 1)
	go func() { second <- s.Lock(ctx, name) }()
	f.notReady.Store(false)
	select {
	case err := <-second:
		t.Fatalf("the second Lock returned while the first still held the name here: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if n := f.count("lock") - asked; n != 0 {
		t.Errorf("the second Lock asked the writer %d times while the first held the name here", n)
	}
	if err := s.Unlock(ctx, name); !errors.Is(err, errLockLost) {
		t.Errorf("the first holder's Unlock after its lease ran out = %v, want the lock lost", err)
	}
	select {
	case err := <-second:
		if err != nil {
			t.Fatalf("the second Lock: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the second Lock did not return after the first's Unlock")
	}
	short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	if err := other.Lock(short, name); err == nil {
		t.Error("another node got the lock the second holder has")
		other.Unlock(ctx, name)
	}
	if err := s.Unlock(ctx, name); err != nil {
		t.Errorf("the second holder's Unlock: %v", err)
	}
	if err := bounded(t, 5*time.Second, "another node's Lock", func() error { return other.Lock(ctx, name) }); err != nil {
		t.Fatalf("another node's Lock after both unlocks: %v", err)
	}
	if err := other.Unlock(ctx, name); err != nil {
		t.Error(err)
	}
}

// A refresh that stalls is given up on at half the refresh interval and
// tried again a poll later, well inside the lease: one slow answer never
// loses the lock. The lease is twice the refresh
// interval, as the writer's 10 s is to the module's 5 s: the stalled
// refresh (from 500 ms) is given up on at 750 ms and tried again at about
// 770 ms, inside the 1 s lease; given up on only at 1 s, or retried a whole
// interval later, the lease would be lost.
func TestAStalledRefreshKeepsTheLease(t *testing.T) {
	leaseTiming(t)
	f := newFake(t, t.TempDir())
	f.setLease(time.Second)
	holder := newModule(t, t.TempDir(), f.url(), moduleOpts{refreshEvery: 500 * time.Millisecond, pollEvery: 20 * time.Millisecond})
	other := newModule(t, t.TempDir(), f.url(), moduleOpts{})
	ctx := testCtx(t, 10*time.Second)
	const name = "issue_cert_a.test"

	if err := holder.Lock(ctx, name); err != nil {
		t.Fatal(err)
	}
	f.stallRefreshes.Store(1)
	short, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	if err := bounded(t, 5*time.Second, "a contended Lock", func() error { return other.Lock(short, name) }); err == nil {
		t.Fatal("another node got the lock after one stalled refresh")
	}
	if f.stallRefreshes.Load() >= 0 {
		t.Fatal("no refresh stalled")
	}
	if err := holder.Unlock(ctx, name); err != nil {
		t.Errorf("Unlock after a stalled refresh = %v, want the lock still held", err)
	}
}

// --- reads under a lock ---------------------------------------------------------

// While the module holds a lock, Load, Stat and Exists ask the writer,
// whatever the node's copy holds: certmagic decides under a lock whether work
// is still needed, and the node's copy may lag the writer's. Outside a lock
// they read the node's copy, and List always does.
func TestReadsUnderALockAreFresh(t *testing.T) {
	local, remote := t.TempDir(), t.TempDir()
	const (
		k    = "certificates/ca.example/a.test/a.test.crt"
		gone = "certificates/ca.example/gone.test/gone.test.crt"
		news = "certificates/ca.example/new.test/new.test.crt"
	)
	writeFile(t, local, k, "old")
	writeFile(t, remote, k, "renewed")
	writeFile(t, local, gone, "deleted at the writer")
	writeFile(t, remote, news, "new")
	f := newFake(t, remote)
	cm := newModule(t, local, f.url(), moduleOpts{})
	ctx := testCtx(t, 10*time.Second)

	if b, err := cm.Load(ctx, k); err != nil || string(b) != "old" {
		t.Errorf("Load outside a lock = %q, %v; want the node's \"old\"", b, err)
	}
	if !cm.Exists(ctx, gone) {
		t.Error("Exists outside a lock of a key the node holds = false")
	}
	if n := f.count("load") + f.count("stat"); n != 0 {
		t.Errorf("reads outside a lock asked the backend %d times", n)
	}

	if err := cm.Lock(ctx, "storage_clean"); err != nil {
		t.Fatal(err)
	}
	if b, err := cm.Load(ctx, k); err != nil || string(b) != "renewed" {
		t.Errorf("Load under a lock = %q, %v; want the writer's \"renewed\"", b, err)
	}
	if info, err := cm.Stat(ctx, k); err != nil || info.Size != int64(len("renewed")) || !info.IsTerminal {
		t.Errorf("Stat under a lock = %+v, %v; want the writer's", info, err)
	}
	if _, err := cm.Load(ctx, gone); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Load under a lock of a key the writer deleted = %v, want fs.ErrNotExist", err)
	}
	if cm.Exists(ctx, gone) {
		t.Error("Exists under a lock of a key the writer deleted = true")
	}
	if !cm.Exists(ctx, news) {
		t.Error("Exists under a lock of a key only the writer has = false")
	}
	keys, err := cm.List(ctx, "certificates/ca.example", false)
	if err != nil || strings.Join(keys, " ") != "certificates/ca.example/a.test certificates/ca.example/gone.test" {
		t.Errorf("List under a lock = %q, %v; want the node's copy", keys, err)
	}
	if err := cm.Unlock(ctx, "storage_clean"); err != nil {
		t.Fatal(err)
	}
	if b, err := cm.Load(ctx, k); err != nil || string(b) != "old" {
		t.Errorf("Load after the Unlock = %q, %v; want the node's \"old\" again", b, err)
	}
}

// Under a lock, a read the backend cannot answer is an error: never the
// node's copy, and never "not there", which would let certmagic act on a copy
// that may be stale.
func TestReadsUnderALockFailWithoutTheBackend(t *testing.T) {
	local := t.TempDir()
	const (
		k    = "certificates/ca.example/a.test/a.test.crt"
		away = "certificates/ca.example/b.test/b.test.crt"
	)
	writeFile(t, local, k, "old")
	f := newFake(t, t.TempDir())
	cm := newModule(t, local, f.url(), moduleOpts{})
	ctx := testCtx(t, 20*time.Second)
	if err := cm.Lock(ctx, "storage_clean"); err != nil {
		t.Fatal(err)
	}
	check := func(state string) {
		t.Helper()
		if b, err := cm.Load(ctx, k); err == nil || errors.Is(err, fs.ErrNotExist) || b != nil {
			t.Errorf("%s: Load under a lock = %q, %v; want an error that is not fs.ErrNotExist", state, b, err)
		}
		if info, err := cm.Stat(ctx, k); err == nil || errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s: Stat under a lock = %+v, %v; want an error that is not fs.ErrNotExist", state, info, err)
		}
		if !cm.Exists(ctx, away) {
			t.Errorf("%s: Exists under a lock = false; an unanswered read is not \"not there\"", state)
		}
		if keys, err := cm.List(ctx, "certificates", true); err != nil || len(keys) != 3 {
			t.Errorf("%s: List under a lock = %q, %v; want the node's copy", state, keys, err)
		}
	}
	f.notReady.Store(true)
	check("the writer unreachable (503)")
	f.srv.Close()
	check("the backend down")
	cm.Unlock(ctx, "storage_clean") // fails: nothing answers
}

// pemCert is a self-signed certificate for a.test, valid from notBefore to
// notAfter, in PEM.
func pemCert(t *testing.T, notBefore, notAfter time.Time) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "a.test"},
		DNSNames:     []string{"a.test"},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// certmagic's own storage cleaner, on a node whose copy still holds a
// certificate long expired that the writer has renewed since: it lists the
// node's copy, but under its storage_clean lock it reads the writer's, so it
// deletes nothing. The same cleaner over the stale copy alone deletes it, and
// where the writer's copy has expired too, the module's cleaner deletes it at
// the writer.
func TestCleanStorageDecidesOnTheWritersCopy(t *testing.T) {
	now := time.Now()
	expired := pemCert(t, now.Add(-90*24*time.Hour), now.Add(-30*24*time.Hour))
	renewed := pemCert(t, now.Add(-time.Hour), now.Add(60*24*time.Hour))
	const base = "certificates/acme-v02.api.letsencrypt.org-directory/a.test/a.test"
	local, remote, stale := t.TempDir(), t.TempDir(), t.TempDir()
	for _, dir := range []string{local, remote, stale} {
		writeFile(t, dir, base+".key", "key")
		writeFile(t, dir, base+".json", "{}")
	}
	writeFile(t, local, base+".crt", expired)
	writeFile(t, stale, base+".crt", expired)
	writeFile(t, remote, base+".crt", renewed)
	f := newFake(t, remote)
	cm := newModule(t, local, f.url(), moduleOpts{})
	ctx := testCtx(t, 30*time.Second)
	opts := certmagic.CleanStorageOptions{Logger: zap.NewNop(), ExpiredCerts: true, ExpiredCertGracePeriod: 24 * time.Hour}

	if err := certmagic.CleanStorage(ctx, cm, opts); err != nil {
		t.Fatalf("CleanStorage: %v", err)
	}
	if n := f.count("delete"); n != 0 {
		t.Errorf("the cleaner deleted %d keys at the writer, which holds a renewed certificate", n)
	}
	for ext, want := range map[string]string{".crt": renewed, ".key": "key", ".json": "{}"} {
		if b, err := os.ReadFile(filepath.Join(remote, filepath.FromSlash(base+ext))); err != nil || string(b) != want {
			t.Errorf("the writer's %s after the clean = %.20q, %v", ext, b, err)
		}
	}

	// The control: decided on the stale copy alone, the same clean deletes.
	if err := certmagic.CleanStorage(ctx, &certmagic.FileStorage{Path: stale}, opts); err != nil {
		t.Fatalf("CleanStorage over the stale copy: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stale, filepath.FromSlash(base+".crt"))); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the control did not clean the expired certificate (%v): this test would prove nothing", err)
	}

	// Expired at the writer too: cleaned there, by the writer's copy.
	writeFile(t, remote, base+".crt", expired)
	if err := certmagic.CleanStorage(ctx, cm, opts); err != nil {
		t.Fatalf("CleanStorage of an expired certificate: %v", err)
	}
	for _, ext := range []string{".crt", ".key", ".json"} {
		if _, err := os.Stat(filepath.Join(remote, filepath.FromSlash(base+ext))); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("the writer's expired %s was not cleaned: %v", ext, err)
		}
		if _, err := os.Stat(filepath.Join(local, filepath.FromSlash(base+ext))); err != nil {
			t.Errorf("the clean touched the node's copy of %s: %v", ext, err)
		}
	}
}

// --- what a held lock makes fresh ---------------------------------------------

// The keys of the scope tests, all held in the node's copy as "local":
// certificates as certmagic's own StorageKeys builds their keys, and ACME
// accounts as certmagic v0.25.6 lays them out (acme/<issuer>/users/<email>/).
const scopeIssuer = "acme-v02.api.letsencrypt.org-directory"

var scopeKeys = map[string]string{
	"a":       certmagic.StorageKeys.SiteCert(scopeIssuer, "a.example"),
	"a-other": certmagic.StorageKeys.SitePrivateKey("ca.example-directory", "a.example"),
	"b":       certmagic.StorageKeys.SiteCert(scopeIssuer, "b.example"),
	"ab":      certmagic.StorageKeys.SiteCert(scopeIssuer, "ab.example"),
	"wild":    certmagic.StorageKeys.SiteCert(scopeIssuer, "*.example.test"),
	"in-wild": certmagic.StorageKeys.SiteCert(scopeIssuer, "a.example.test"),
	"ops":     "acme/" + scopeIssuer + "/users/ops@sitebin.example/ops.json",
	"other":   "acme/" + scopeIssuer + "/users/other@sitebin.example/other.key",
	"default": "acme/" + scopeIssuer + "/users/default/registration.json",
}

// scopeRig is a module over a node's copy holding every scopeKeys key, and
// a fake whose writer can be made unreachable.
func scopeRig(t *testing.T) (certmagic.Storage, *fakeBackend) {
	t.Helper()
	local := t.TempDir()
	for _, k := range scopeKeys {
		writeFile(t, local, k, "local")
	}
	f := newFake(t, t.TempDir())
	return newModule(t, local, f.url(), moduleOpts{}), f
}

// checkFresh reads every scopeKeys key with the writer unreachable: a key
// named in fresh must fail (it is read from the writer, and never falls back
// to the node's copy), every other key must come from the node's copy.
func checkFresh(t *testing.T, ctx context.Context, cm certmagic.Storage, what string, fresh ...string) {
	t.Helper()
	for name, k := range scopeKeys {
		b, lerr := cm.Load(ctx, k)
		_, serr := cm.Stat(ctx, k)
		if slices.Contains(fresh, name) {
			if lerr == nil || errors.Is(lerr, fs.ErrNotExist) || serr == nil || errors.Is(serr, fs.ErrNotExist) {
				t.Errorf("%s: %s is guarded, but Load = %q, %v and Stat = %v; want errors", what, name, b, lerr, serr)
			}
		} else if lerr != nil || string(b) != "local" || serr != nil {
			t.Errorf("%s: %s is not guarded, but Load = %q, %v and Stat = %v; want the node's copy", what, name, b, lerr, serr)
		}
	}
}

// A lock makes fresh only the keys it guards, computed from the name
// certmagic passed: issue_cert_<d> the site folder of Safe(d) under every
// issuer, and a registration lock, with a contact or without, every account
// folder. With the writer unreachable, those reads fail;
// every other key, a handshake's, is still read from the node's copy.
func TestFreshReadsCoverOnlyTheHeldLocksKeys(t *testing.T) {
	cm, f := scopeRig(t)
	ctx := testCtx(t, 30*time.Second)
	accounts := []string{"ops", "other", "default"}
	for _, row := range []struct {
		lock  string
		fresh []string
	}{
		{"issue_cert_a.example", []string{"a", "a-other"}},
		{"issue_cert_A.Example", []string{"a", "a-other"}},
		{"issue_cert_*.example.test", []string{"wild"}},
		{"register_acme_account_ops@sitebin.example", accounts},
		{"register_acme_account_Ops@Sitebin.Example", accounts},
		{"register_acme_account", accounts},
		{"register_acme_account_日本", accounts},
	} {
		f.notReady.Store(false)
		if err := cm.Lock(ctx, row.lock); err != nil {
			t.Fatalf("Lock(%s): %v", row.lock, err)
		}
		f.notReady.Store(true)
		checkFresh(t, ctx, cm, row.lock, row.fresh...)
		f.notReady.Store(false)
		if err := cm.Unlock(ctx, row.lock); err != nil {
			t.Errorf("Unlock(%s): %v", row.lock, err)
		}
		checkFresh(t, ctx, cm, row.lock+" released")
	}
	// The folder a lock guards is guarded itself.
	if err := cm.Lock(ctx, "issue_cert_a.example"); err != nil {
		t.Fatal(err)
	}
	f.notReady.Store(true)
	folder := certmagic.StorageKeys.CertsSitePrefix(scopeIssuer, "a.example")
	if info, err := cm.Stat(ctx, folder); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Stat of the guarded site folder = %+v, %v; want an error", info, err)
	}
	if info, err := cm.Stat(ctx, certmagic.StorageKeys.CertsSitePrefix(scopeIssuer, "b.example")); err != nil || info.IsTerminal {
		t.Errorf("Stat of another site folder = %+v, %v; want the node's", info, err)
	}
	f.notReady.Store(false)
	cm.Unlock(ctx, "issue_cert_a.example")
}

// A renewal stuck holding issue_cert_a.example (certmagic holds it through
// its whole retry loop) while the writer is down: a handshake's load of
// b.example's certificate, which the node holds, still succeeds from the
// node's copy, and only a.example's own keys depend on the writer.
func TestAStuckRenewalLeavesOtherHandshakesLocal(t *testing.T) {
	cm, f := scopeRig(t)
	ctx := testCtx(t, 30*time.Second)
	if err := cm.Lock(ctx, "issue_cert_a.example"); err != nil {
		t.Fatal(err)
	}
	f.srv.Close() // the backend is down
	if b, err := cm.Load(ctx, scopeKeys["b"]); err != nil || string(b) != "local" {
		t.Errorf("Load of b.example's certificate = %q, %v; want the node's copy", b, err)
	}
	if !cm.Exists(ctx, scopeKeys["b"]) {
		t.Error("Exists of b.example's certificate = false")
	}
	if b, err := cm.Load(ctx, scopeKeys["a"]); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Load of a.example's certificate = %q, %v; want an error, never the node's copy", b, err)
	}
	checkFresh(t, ctx, cm, "the backend down", "a", "a-other")
	cm.Unlock(ctx, "issue_cert_a.example") // fails: nothing answers
}

// A registration lock for one email guards every account folder:
// certmagic finds an account with a configured key, or with no
// contact, by its key among all of them. Another email's account is read
// from the writer, and fails with it unreachable; certificates, a
// handshake's reads, stay with the node's copy.
func TestARegistrationLockGuardsEveryAccount(t *testing.T) {
	cm, f := scopeRig(t)
	ctx := testCtx(t, 30*time.Second)
	const lock = "register_acme_account_ops@sitebin.example"
	if err := cm.Lock(ctx, lock); err != nil {
		t.Fatal(err)
	}
	f.notReady.Store(true)
	other := scopeKeys["other"] // other@sitebin.example's account folder
	if b, err := cm.Load(ctx, other); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Load of another email's account = %q, %v; want an error, never the node's copy", b, err)
	}
	if info, err := cm.Stat(ctx, "acme/"+scopeIssuer+"/users/other@sitebin.example"); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Stat of another email's account folder = %+v, %v; want an error", info, err)
	}
	checkFresh(t, ctx, cm, lock, "ops", "other", "default")
	f.notReady.Store(false)
	if err := cm.Unlock(ctx, lock); err != nil {
		t.Error(err)
	}
	checkFresh(t, ctx, cm, lock+" released")
}

// A Lock still waiting for the writer guards nothing: a renewal blocked in
// Lock while the writer is unreachable leaves even its own domain's
// handshakes with the node's copy, until the lock is granted.
func TestAWaitingLockGuardsNothing(t *testing.T) {
	cm, f := scopeRig(t)
	ctx := testCtx(t, 30*time.Second)
	f.notReady.Store(true)
	waiting, cancel := context.WithCancel(ctx)
	got := make(chan error, 1)
	go func() { got <- cm.Lock(waiting, "issue_cert_a.example") }()
	deadline := time.Now().Add(5 * time.Second)
	for f.count("lock") < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if f.count("lock") < 2 {
		t.Fatal("the Lock did not poll the writer")
	}
	checkFresh(t, ctx, cm, "a Lock of issue_cert_a.example waiting")
	cancel()
	if err := <-got; err == nil {
		t.Error("a Lock whose context ended succeeded")
	}
	checkFresh(t, ctx, cm, "the waiting Lock given up")
}

// The cleaner's lock, ARI's, Caddy's own (STEK, ECH) and any name the module
// does not know guard every key: all reads are fresh while one is held, and
// fail with the writer unreachable. So does a scoped name whose folder name
// would be empty.
func TestUnscopedLocksMakeEveryReadFresh(t *testing.T) {
	cm, f := scopeRig(t)
	ctx := testCtx(t, 30*time.Second)
	all := make([]string, 0, len(scopeKeys))
	for name := range scopeKeys {
		all = append(all, name)
	}
	for _, lock := range []string{
		"storage_clean",
		"ari_aBcD.0123",
		"stek_check",
		"ech_rotation",
		"ech_publish",
		"a_lock_nobody_knows",
		"issue_cert_",
		"issue_cert_日本",
	} {
		f.notReady.Store(false)
		if err := cm.Lock(ctx, lock); err != nil {
			t.Fatalf("Lock(%s): %v", lock, err)
		}
		f.notReady.Store(true)
		checkFresh(t, ctx, cm, lock, all...)
		f.notReady.Store(false)
		if err := cm.Unlock(ctx, lock); err != nil {
			t.Errorf("Unlock(%s): %v", lock, err)
		}
	}
	checkFresh(t, ctx, cm, "all released")
}

// Two locks held at once guard both their scopes; releasing one narrows the
// fresh reads to the other's again, and releasing both leaves none.
func TestHeldScopesUnionAndNarrow(t *testing.T) {
	cm, f := scopeRig(t)
	ctx := testCtx(t, 30*time.Second)
	for _, l := range []string{"issue_cert_a.example", "issue_cert_b.example"} {
		if err := cm.Lock(ctx, l); err != nil {
			t.Fatal(err)
		}
	}
	f.notReady.Store(true)
	checkFresh(t, ctx, cm, "a and b held", "a", "a-other", "b")
	f.notReady.Store(false)
	if err := cm.Unlock(ctx, "issue_cert_a.example"); err != nil {
		t.Fatal(err)
	}
	f.notReady.Store(true)
	checkFresh(t, ctx, cm, "b held", "b")
	f.notReady.Store(false)
	if err := cm.Unlock(ctx, "issue_cert_b.example"); err != nil {
		t.Fatal(err)
	}
	f.notReady.Store(true)
	checkFresh(t, ctx, cm, "none held")
}

// Locks taken and released by many goroutines at once, beside reads of
// their keys and of a key no lock guards (run with -race): a holder always
// reads the writer's copy of its own key, and the unguarded key is always
// the node's.
func TestScopesUnderConcurrentLocks(t *testing.T) {
	local, remote := t.TempDir(), t.TempDir()
	for _, d := range []string{"a.example", "b.example", "ab.example"} {
		writeFile(t, local, certmagic.StorageKeys.SiteCert(scopeIssuer, d), "local")
		writeFile(t, remote, certmagic.StorageKeys.SiteCert(scopeIssuer, d), "writer")
	}
	f := newFake(t, remote)
	cm := newModule(t, local, f.url(), moduleOpts{})
	ctx := testCtx(t, 60*time.Second)
	var wg sync.WaitGroup
	stop := make(chan struct{})
	errs := make(chan error, 256) // more than every goroutine can send
	for _, d := range []string{"a.example", "b.example"} {
		for range 3 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 10 {
					if err := cm.Lock(ctx, "issue_cert_"+d); err != nil {
						errs <- err
						return
					}
					if b, err := cm.Load(ctx, certmagic.StorageKeys.SiteCert(scopeIssuer, d)); err != nil || string(b) != "writer" {
						errs <- fmt.Errorf("a holder of %s read %q, %v; want the writer's copy", d, b, err)
					}
					if err := cm.Unlock(ctx, "issue_cert_"+d); err != nil {
						errs <- err
					}
				}
			}()
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if b, err := cm.Load(ctx, certmagic.StorageKeys.SiteCert(scopeIssuer, "ab.example")); err != nil || string(b) != "local" {
				errs <- fmt.Errorf("the unguarded ab.example read %q, %v; want the node's copy", b, err)
				return
			}
		}
	}()
	wg.Wait()
	close(stop)
	<-done
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// --- the token -----------------------------------------------------------------------------------

// Every request carries the storage token; a module with the wrong one is
// refused, and its errors never carry a token.
func TestEveryRequestCarriesTheToken(t *testing.T) {
	local, remote := t.TempDir(), t.TempDir()
	writeFile(t, remote, "certificates/i/remote.test/remote.test.crt", "r")
	writeFile(t, remote, "acme/x/challenge_tokens/t.json", "c")
	f := newFake(t, remote)
	cm := newModule(t, local, f.url(), moduleOpts{refreshEvery: 30 * time.Millisecond})
	ctx := testCtx(t, 10*time.Second)

	if err := cm.Store(ctx, "certificates/i/a.test/a.test.crt", []byte("a")); err != nil {
		t.Errorf("Store: %v", err)
	}
	if b, err := cm.Load(ctx, "certificates/i/remote.test/remote.test.crt"); err != nil || string(b) != "r" {
		t.Errorf("Load (read-through) = %q, %v", b, err)
	}
	if b, err := cm.Load(ctx, "acme/x/challenge_tokens/t.json"); err != nil || string(b) != "c" {
		t.Errorf("Load (challenge token) = %q, %v", b, err)
	}
	if _, err := cm.Stat(ctx, "certificates/i/remote.test/remote.test.crt"); err != nil {
		t.Errorf("Stat (read-through): %v", err)
	}
	if !cm.Exists(ctx, "certificates/i/remote.test") {
		t.Error("Exists (read-through) = false")
	}
	if err := cm.Delete(ctx, "certificates/i/a.test"); err != nil {
		t.Errorf("Delete: %v", err)
	}
	if err := cm.Lock(ctx, "issue_cert_a.test"); err != nil {
		t.Fatalf("Lock: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for f.count("refresh") == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if err := cm.Unlock(ctx, "issue_cert_a.test"); err != nil {
		t.Errorf("Unlock: %v", err)
	}
	if n := f.refused.Load(); n != 0 {
		t.Errorf("the backend refused %d requests", n)
	}
	for _, op := range []string{"load", "stat", "store", "delete", "lock", "refresh", "unlock"} {
		if f.count(op) == 0 {
			t.Errorf("no %s request reached the backend", op)
		}
	}

	const secret = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	wrong := newModule(t, local, f.url(), moduleOpts{token: secret})
	var errs []error
	errs = append(errs, wrong.Store(ctx, "a/b", []byte("v")), wrong.Delete(ctx, "a/b"))
	_, err := wrong.Load(ctx, "acme/x/challenge_tokens/t.json")
	errs = append(errs, err)
	errs = append(errs, bounded(t, 5*time.Second, "Lock with the wrong token", func() error { return wrong.Lock(ctx, "n") }))
	if f.refused.Load() != 4 {
		t.Errorf("the backend refused %d requests with the wrong token, want 4", f.refused.Load())
	}
	for i, err := range errs {
		if err == nil {
			t.Errorf("request %d with the wrong token succeeded", i)
			continue
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("an error carries the token: %v", err)
		}
	}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		if s := fmt.Sprintf(verb, wrong); strings.Contains(s, secret) {
			t.Errorf("%s of the storage carries the token: %s", verb, s)
		}
	}
}

// --- key rules (the writer's units.ValidCaddyKey) --------------------------------------------------

func TestChallengeKeys(t *testing.T) {
	for k, want := range map[string]bool{
		"acme/ca/challenge_tokens/example.test.json": true,
		"challenge_tokens/x":                         true,
		"a/challenge_tokens":                         true,
		"acme/ca/challenge_tokensx/example.test":     false,
		"acme/ca/my_challenge_tokens/example.test":   false,
		"certificates/ca/example.test/x.crt":         false,
	} {
		if got := isChallenge(k); got != want {
			t.Errorf("isChallenge(%q) = %v", k, got)
		}
	}
}

// A list names keys only: the node's Caddyfile, Caddy's file locks and a
// store's temp on the writer's own copy are left out, as are their trees.
func TestListLeavesOutWhatIsNoKey(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "Caddyfile", "{}")
	writeFile(t, root, "locks/issue_cert_a.test.lock", "{}")
	writeFile(t, root, "certificates/i/a.test/a.test.crt", "c")
	writeFile(t, root, "certificates/i/a.test/.sitebin-tmp-0123456789abcdef", "partial")
	writeFile(t, root, "certificates/i/a.test/a.test.crt.sitebin-tmp-0123456789abcdef", "a key")
	cm := newModule(t, root, downBackend(t), moduleOpts{})
	ctx := testCtx(t, 10*time.Second)

	keys, err := cm.List(ctx, "", true)
	want := "certificates certificates/i certificates/i/a.test certificates/i/a.test/a.test.crt certificates/i/a.test/a.test.crt.sitebin-tmp-0123456789abcdef"
	if err != nil || strings.Join(keys, " ") != want {
		t.Errorf("List(\"\", true) = %q, %v\nwant %s", keys, err, want)
	}
	keys, err = cm.List(ctx, "", false)
	if err != nil || strings.Join(keys, " ") != "certificates" {
		t.Errorf("List(\"\", false) = %q, %v", keys, err)
	}
	keys, err = cm.List(ctx, "certificates/i/a.test", false)
	if err != nil || strings.Join(keys, " ") != "certificates/i/a.test/a.test.crt certificates/i/a.test/a.test.crt.sitebin-tmp-0123456789abcdef" {
		t.Errorf("List(a folder holding a temp) = %q, %v", keys, err)
	}
	for _, p := range []string{"locks", "Caddyfile"} {
		if _, err := cm.List(ctx, p, true); err == nil {
			t.Errorf("List(%q) succeeded", p)
		}
	}
	// A list honours its context, as FileStorage's does.
	done, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := cm.List(done, "certificates", true); !errors.Is(err, context.Canceled) {
		t.Errorf("List with an ended context = %v", err)
	}
}

// The local reads stay inside root: a key never names a path outside it,
// and a link inside root that points outside is never followed out of it
// (os.Root).
func TestLocalReadsStayInsideRoot(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "caddy")
	os.MkdirAll(root, 0o700)
	writeFile(t, parent, "secret", "s")
	writeFile(t, parent, "outdir/secret.crt", "s")
	cm := newModule(t, root, downBackend(t), moduleOpts{})
	ctx := testCtx(t, 10*time.Second)
	for _, k := range []string{"../secret", "a/../../secret"} {
		if b, err := cm.Load(ctx, k); err == nil || bytes.Equal(b, []byte("s")) {
			t.Errorf("Load(%q) = %q, %v", k, b, err)
		}
		if _, err := cm.List(ctx, k, true); err == nil {
			t.Errorf("List(%q) succeeded", k)
		}
	}

	t.Run("a link inside root to a file or a folder outside", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlinks: Windows dev hosts skip the link case")
		}
		os.MkdirAll(filepath.Join(root, "certificates"), 0o700)
		if err := os.Symlink(filepath.Join(parent, "secret"), filepath.Join(root, "certificates", "out.crt")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(parent, "outdir"), filepath.Join(root, "outdir")); err != nil {
			t.Fatal(err)
		}
		for _, k := range []string{"certificates/out.crt", "outdir/secret.crt"} {
			if b, err := cm.Load(ctx, k); err == nil || bytes.Equal(b, []byte("s")) {
				t.Errorf("Load(%q) through a link out of root = %q, %v", k, b, err)
			}
			if info, err := cm.Stat(ctx, k); err == nil {
				t.Errorf("Stat(%q) through a link out of root = %+v", k, info)
			}
		}
		if keys, err := cm.List(ctx, "outdir", true); err == nil {
			t.Errorf("List through a link out of root = %q", keys)
		}
	})
}
