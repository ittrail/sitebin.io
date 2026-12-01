//go:build ee

package cluster

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/pki"
)

// syncBuf is a log sink safe for the server's goroutines.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func peerCode(t *testing.T, err error) *PeerError {
	t.Helper()
	var pe *PeerError
	if !errors.As(err, &pe) {
		t.Fatalf("want a *PeerError, got %v", err)
	}
	return pe
}

func TestJoinAddsFollowerWithServingOff(t *testing.T) {
	w := newWriter(t, "node-a", Options{Version: "1.0.0"})
	w.node.Handle("/cluster/v1/echo", echoHandler(nil))
	j := joinNode(t, w, "node-b", "auto", Options{Version: "1.0.1"})

	wst, err := w.node.State()
	if err != nil {
		t.Fatal(err)
	}
	e, ok := wst.Find("node-b")
	if !ok {
		t.Fatal("the writer does not list the new node")
	}
	if e.Serving || e.Version != "1.0.1" || e.Address != j.addr || e.JoinedAt.IsZero() {
		t.Fatalf("entry = %+v", e)
	}
	if e.ID != j.node.Self().NodeID {
		t.Fatal("the entry names another node id than the joiner holds")
	}
	if wst.Revision != 2 {
		t.Fatalf("revision = %d", wst.Revision)
	}
	jb, _ := os.ReadFile(filepath.Join(j.dir, filepath.FromSlash(StateFile)))
	wb, _ := os.ReadFile(filepath.Join(w.dir, filepath.FromSlash(StateFile)))
	if !bytes.Equal(jb, wb) {
		t.Fatalf("joiner state differs from the writer's:\n%s\n%s", jb, wb)
	}
	jid, err := ReadID(j.dir)
	wid, _ := ReadID(w.dir)
	if err != nil || jid != wid {
		t.Fatalf("cluster id %q, want %q (%v)", jid, wid, err)
	}
	if _, err := os.Stat(filepath.Join(j.dir, filepath.FromSlash(CAKeyFile))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the joiner holds a CA key: %v", err)
	}
	resp, err := get(t, j.node, w.node.Self().NodeID, "/cluster/v1/echo")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "node-b" {
		t.Fatalf("%d %q", resp.StatusCode, body)
	}
}

func TestJoinTokenIsSingleUse(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	tok := newToken(t, w)
	if _, err := Join(context.Background(), t.TempDir(), joinCfg(w, tok, "node-b", ""), ""); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	_, err := Join(context.Background(), dir, joinCfg(w, tok, "node-c", ""), "")
	if pe := peerCode(t, err); pe.Code != "TOKEN_INVALID" || pe.Status != 401 {
		t.Fatalf("%+v", pe)
	}
	if _, err := os.Stat(filepath.Join(dir, "cluster")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused join left a cluster folder: %v", err)
	}
}

func TestJoinSameTokenConcurrently(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	tok := newToken(t, w)
	errs := make([]error, 2)
	dirs := []string{t.TempDir(), t.TempDir()}
	var wg sync.WaitGroup
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = Join(context.Background(), dirs[i], joinCfg(w, tok, []string{"node-b", "node-c"}[i], ""), "")
		}()
	}
	wg.Wait()
	ok := 0
	for i, err := range errs {
		if err == nil {
			ok++
			continue
		}
		if pe := peerCode(t, err); pe.Code != "TOKEN_INVALID" {
			t.Fatalf("%+v", pe)
		}
		if _, err := os.Stat(filepath.Join(dirs[i], "cluster")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the loser wrote %s: %v", dirs[i], err)
		}
	}
	if ok != 1 {
		t.Fatalf("%d joins succeeded", ok)
	}
	st, _ := w.node.State()
	if len(st.Nodes) != 2 {
		t.Fatalf("%d nodes", len(st.Nodes))
	}
}

func TestJoinPinMismatchSendsNoToken(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	var calls atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer srv.Close()
	cfg := joinCfg(w, newToken(t, w), "node-b", "")
	cfg.Join = srv.Listener.Addr().String()
	dir := t.TempDir()
	_, err := Join(context.Background(), dir, cfg, "")
	if !errors.Is(err, ErrPinMismatch) {
		t.Fatalf("err = %v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("the server saw %d requests", calls.Load())
	}
	if _, err := os.Stat(filepath.Join(dir, "cluster")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cluster folder: %v", err)
	}
}

func TestJoinRefusesNonEmptyFolder(t *testing.T) {
	for name, path := range map[string]string{
		"sites":    "sites/x/",
		"accounts": "accounts/y/",
		"license":  "license/license.key",
		"bound":    "license/bound-elsewhere",
		"ca.key":   "cluster/ca/ca.key",
		"tokens":   "cluster/node/join-tokens.json",
	} {
		t.Run(name, func(t *testing.T) {
			w := newWriter(t, "node-a", Options{})
			tok := newToken(t, w)
			dir := t.TempDir()
			p := filepath.Join(dir, filepath.FromSlash(path))
			if strings.HasSuffix(path, "/") {
				os.MkdirAll(p, 0o755)
			} else {
				os.MkdirAll(filepath.Dir(p), 0o755)
				os.WriteFile(p, []byte("x"), 0o600)
			}
			_, err := Join(context.Background(), dir, joinCfg(w, tok, "node-b", ""), "")
			if !errors.Is(err, ErrNotEmpty) || !strings.Contains(err.Error(), strings.Split(path, "/")[0]) {
				t.Fatalf("err = %v", err)
			}
			parsed, _ := ParseToken(tok)
			if err := ConsumeToken(w.dir, parsed.Secret, time.Now()); err != nil {
				t.Fatalf("the token was spent: %v", err)
			}
			if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(StateFile))); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("cluster.json: %v", err)
			}
		})
	}
}

func TestJoinNameTakenKeepsToken(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	tok := newToken(t, w)
	_, err := Join(context.Background(), t.TempDir(), joinCfg(w, tok, "node-a", ""), "")
	pe := peerCode(t, err)
	if pe.Status != 409 || pe.Code != "NAME_TAKEN" || !strings.Contains(pe.Message, "sitebin cluster remove node-a") {
		t.Fatalf("%+v", pe)
	}
	if _, err := Join(context.Background(), t.TempDir(), joinCfg(w, tok, "node-b", ""), ""); err != nil {
		t.Fatalf("the token did not survive: %v", err)
	}
}

func TestJoinAtFollower(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	b := addMember(t, w, "node-b", "auto", Options{})
	cfg := joinCfg(w, newToken(t, w), "node-c", "")
	cfg.Join = b.addr
	_, err := Join(context.Background(), t.TempDir(), cfg, "")
	if pe := peerCode(t, err); pe.Status != 409 || pe.Code != "NOT_WRITER" {
		t.Fatalf("%+v", pe)
	}
}

func TestJoinExpiredToken(t *testing.T) {
	late := func() time.Time { return time.Now().Add(61 * time.Minute) }
	w := newWriter(t, "node-a", Options{Now: late})
	_, err := Join(context.Background(), t.TempDir(), joinCfg(w, newToken(t, w), "node-b", ""), "")
	if pe := peerCode(t, err); pe.Code != "TOKEN_INVALID" {
		t.Fatalf("%+v", pe)
	}
}

func TestJoinWithoutAddress(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	if _, err := Join(context.Background(), t.TempDir(), joinCfg(w, newToken(t, w), "node-b", ""), ""); err != nil {
		t.Fatal(err)
	}
	st, _ := w.node.State()
	e, ok := st.Find("node-b")
	if !ok || e.Address != "" {
		t.Fatalf("%+v %v", e, ok)
	}
}

func TestJoinReplacesFreshClusterID(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	dir := t.TempDir()
	own, err := LoadOrCreateID(dir)
	if err != nil {
		t.Fatal(err)
	}
	// A real first start also leaves the licence trial marker.
	if err := os.MkdirAll(filepath.Join(dir, "license"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "license", "trial-start"), []byte("2026-11-01\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Join(context.Background(), dir, joinCfg(w, newToken(t, w), "node-b", ""), ""); err != nil {
		t.Fatal(err)
	}
	got, _ := ReadID(dir)
	want, _ := ReadID(w.dir)
	if got != want || got == own {
		t.Fatalf("id %q, writer %q, own %q", got, want, own)
	}
}

func TestJoinRacesWriterUpdates(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	tok := newToken(t, w)
	start, _ := w.node.State()
	other := NewStateStore(w.dir)
	self := w.node.Self().NodeID
	var wg sync.WaitGroup
	wg.Add(1)
	// A failed join must not leave the writes running into the cleanup:
	// they would meet a folder being removed and report that instead.
	defer wg.Wait()
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			_, err := other.Update(self, func(s *State) error {
				s.Nodes[0].Serving = i%2 == 1
				return nil
			})
			if err != nil {
				t.Error(err)
				return
			}
		}
	}()
	if _, err := Join(context.Background(), t.TempDir(), joinCfg(w, tok, "node-b", ""), ""); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	st, _ := w.node.State()
	if _, ok := st.Find("node-b"); !ok {
		t.Fatal("the node is missing")
	}
	if st.Revision != start.Revision+21 {
		t.Fatalf("revision %d, want %d", st.Revision, start.Revision+21)
	}
}

// A token minted while another is consumed by a join: neither effect is
// lost.
func TestJoinRacesCreateToken(t *testing.T) {
	for round := 0; round < 5; round++ {
		w := newWriter(t, "node-a", Options{})
		old := newToken(t, w)
		oldTok, _ := ParseToken(old)
		var fresh string
		var cerr error
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			fresh, _, cerr = CreateToken(w.dir, time.Now())
		}()
		if _, err := Join(context.Background(), t.TempDir(), joinCfg(w, old, "node-b", ""), ""); err != nil {
			t.Fatal(err)
		}
		wg.Wait()
		if cerr != nil {
			t.Fatal(cerr)
		}
		freshTok, _ := ParseToken(fresh)
		f, err := readTokens(w.dir)
		if err != nil {
			t.Fatal(err)
		}
		if f.find(freshTok.Secret, time.Now()) < 0 {
			t.Fatal("the new token was lost")
		}
		if f.find(oldTok.Secret, time.Now()) >= 0 {
			t.Fatal("the consumed token is back")
		}
	}
}

func TestJoinLogsNoToken(t *testing.T) {
	wl, jl := &syncBuf{}, &syncBuf{}
	w := newWriter(t, "node-a", Options{Logger: slog.New(slog.NewTextHandler(wl, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	tok := newToken(t, w)
	parsed, _ := ParseToken(tok)
	// A refused join, then a successful one.
	madeUp := "sbj_" + strings.TrimPrefix(parsed.CAFingerprint, "sha256:") + "_" + strings.Repeat("a", 52)
	_, madeErr := Join(context.Background(), t.TempDir(), joinCfg(w, madeUp, "node-b", ""), "")
	if madeErr == nil {
		t.Fatal("a join with a made-up secret succeeded")
	}
	if strings.Contains(madeErr.Error(), strings.Repeat("a", 52)) {
		t.Fatalf("the error carries the secret: %v", madeErr)
	}
	j := joinNode(t, w, "node-c", "auto", Options{Logger: slog.New(slog.NewTextHandler(jl, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	_ = j
	tok2 := newToken(t, w)
	parsed2, _ := ParseToken(tok2)
	// Reuse after consumption is refused as well.
	if _, err := Join(context.Background(), t.TempDir(), joinCfg(w, tok2, "node-d", ""), ""); err != nil {
		t.Fatal(err)
	}
	_, reuseErr := Join(context.Background(), t.TempDir(), joinCfg(w, tok2, "node-e", ""), "")
	if reuseErr == nil {
		t.Fatal("reuse succeeded")
	}
	for _, e := range []error{madeErr, reuseErr} {
		if strings.Contains(e.Error(), parsed2.Secret) || strings.Contains(e.Error(), tok2) {
			t.Fatalf("an error carries the token: %v", e)
		}
	}
	for _, s := range []string{wl.String(), jl.String()} {
		for _, secret := range []string{parsed.Secret, parsed2.Secret, tok, tok2, madeUp, strings.Repeat("a", 52)} {
			if strings.Contains(s, secret) {
				t.Fatalf("a log holds the token: %s", s)
			}
		}
	}
	if !strings.Contains(wl.String(), "TOKEN_INVALID") || !strings.Contains(wl.String(), "node joined") {
		t.Fatalf("writer log lacks the expected lines:\n%s", wl.String())
	}
}

// guard against the helper drifting from the CA the join pins.
func TestJoinedCertificateVerifies(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	j := joinNode(t, w, "node-b", "", Options{})
	ca, _ := LoadCA(j.dir)
	if err := pki.VerifyNode(j.node.Self().Cert, ca.Cert, time.Now()); err != nil {
		t.Fatal(err)
	}
}

// postJoin sends a hand-built join request straight to w.
func postJoin(t *testing.T, w *testNode, token string, req joinRequest) (int, string) {
	t.Helper()
	b, _ := json.Marshal(req)
	r, _ := http.NewRequest("POST", "https://"+pki.ServerName(w.node.Self().NodeID)+JoinPath, bytes.NewReader(b))
	r.Header.Set("Authorization", "Bearer "+token)
	resp, err := rawClient(w, tlsFor(t, w, nil)).Do(r)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, errCode(t, resp)
}

func csrPEM(t *testing.T, key crypto.Signer) string {
	t.Helper()
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}))
}

// A key the CA would refuse is a 400 before the token is spent.
func TestJoinRefusesOtherKeysKeepsToken(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	tok := newToken(t, w)
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p384, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	good, _ := pki.NewKey()
	for name, csr := range map[string]string{"rsa": csrPEM(t, rsaKey), "p384": csrPEM(t, p384)} {
		st, code := postJoin(t, w, tok, joinRequest{Protocol: 1, Name: "node-b", CSR: csr})
		if st != 400 || code != "BAD_REQUEST" {
			t.Fatalf("%s: %d %s", name, st, code)
		}
	}
	// A control character in the version never reaches cluster.json.
	st, code := postJoin(t, w, tok, joinRequest{Protocol: 1, Name: "node-b", Version: "1.0\n2", CSR: csrPEM(t, good)})
	if st != 400 || code != "BAD_REQUEST" {
		t.Fatalf("version: %d %s", st, code)
	}
	parsed, _ := ParseToken(tok)
	f, _ := readTokens(w.dir)
	if f.find(parsed.Secret, time.Now()) < 0 {
		t.Fatal("a refused request spent the token")
	}
}

// The realistic impostor: a foreign leaf that sends the real CA certificate.
func TestJoinPinMismatchForeignLeafWithRealCA(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	realCA, _ := LoadCA(w.dir)
	foreign, err := pki.NewCA("zzzzzzzzzzzzzzzzzzzzzzzzzz", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	key, _ := pki.NewKey()
	csr, _ := pki.NewCSR(key)
	leaf, err := foreign.IssueNode(csr, "yyyyyyyyyyyyyyyyyyyyyyyyyy", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{leaf.Raw, realCA.Cert.Raw}, PrivateKey: key}}}
	srv.StartTLS()
	defer srv.Close()
	cfg := joinCfg(w, newToken(t, w), "node-b", "")
	cfg.Join = srv.Listener.Addr().String()
	if _, err := Join(context.Background(), t.TempDir(), cfg, ""); !errors.Is(err, ErrPinMismatch) {
		t.Fatalf("err = %v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("the impostor saw %d requests", calls.Load())
	}
}

// A node that runs as another user than the writer is refused, and
// nothing is written; an unknown uid (Windows) is not compared.
func TestJoinRefusesAnotherUser(t *testing.T) {
	if os.Getuid() < 0 {
		t.Skip("this platform has no uid")
	}
	w := newWriter(t, "node-a", Options{})
	tok := newToken(t, w)
	before := mustState(t, w)
	key, _ := pki.NewKey()
	uid, gid := os.Getuid(), os.Getgid()
	otherUID, otherGID := uid+1, gid+1
	for name, req := range map[string]joinRequest{
		"another uid": {Protocol: 1, Name: "node-b", CSR: csrPEM(t, key), UID: &otherUID, GID: &gid},
		"another gid": {Protocol: 1, Name: "node-b", CSR: csrPEM(t, key), UID: &uid, GID: &otherGID},
	} {
		if st, code := postJoin(t, w, tok, req); st != 409 || code != "WRONG_USER" {
			t.Fatalf("%s: %d %s", name, st, code)
		}
	}
	if after := mustState(t, w); after.Revision != before.Revision || len(after.Nodes) != len(before.Nodes) {
		t.Fatalf("a refused join changed the state: revision %d -> %d", before.Revision, after.Revision)
	}
	parsed, _ := ParseToken(tok)
	if f, _ := readTokens(w.dir); f.find(parsed.Secret, time.Now()) < 0 {
		t.Fatal("a refused join spent the token")
	}
	// A joiner that reports no uid is not compared.
	if st, code := postJoin(t, w, tok, joinRequest{Protocol: 1, Name: "node-b", CSR: csrPEM(t, key)}); st != 200 {
		t.Fatalf("a joiner without a uid: %d %s", st, code)
	}
	// The real join reports this process's own, which the writer shares.
	if _, err := Join(context.Background(), t.TempDir(), joinCfg(w, newToken(t, w), "node-c", ""), ""); err != nil {
		t.Fatal(err)
	}
}

// While a switchover holds the writer's state, a join is
// refused before its token is spent.
func TestJoinRefusedDuringASwitchover(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	tok := newToken(t, w)
	if err := writeMarker(w.dir, HandoverFile, map[string]string{"step": "holding"}); err != nil {
		t.Fatal(err)
	}
	before := mustState(t, w)
	dir := t.TempDir()
	_, err := Join(context.Background(), dir, joinCfg(w, tok, "node-b", ""), "")
	if pe := peerCode(t, err); pe.Status != 409 || pe.Code != "SWITCHING" {
		t.Fatalf("%+v", pe)
	}
	if after := mustState(t, w); after.Revision != before.Revision {
		t.Fatalf("the frozen state moved to revision %d", after.Revision)
	}
	parsed, _ := ParseToken(tok)
	if f, _ := readTokens(w.dir); f.find(parsed.Secret, time.Now()) < 0 {
		t.Fatal("the join spent the token during a switchover")
	}
	if _, err := os.Stat(filepath.Join(dir, "cluster")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused join left a cluster folder: %v", err)
	}
	// Once it ended, the same token joins.
	if err := os.Remove(abs(w.dir, HandoverFile)); err != nil {
		t.Fatal(err)
	}
	if _, err := Join(context.Background(), dir, joinCfg(w, tok, "node-b", ""), ""); err != nil {
		t.Fatalf("the token did not survive the switchover: %v", err)
	}
}
