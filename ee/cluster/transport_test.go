//go:build ee

package cluster

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/pki"
	"github.com/ittrail/sitebin.io/internal/ids"
)

func echoHandler(count *atomic.Int32) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if count != nil {
			count.Add(1)
		}
		p, _ := PeerFrom(r.Context())
		io.WriteString(w, p.Name)
	})
}

func get(t *testing.T, n *Node, target string, path string) (*http.Response, error) {
	t.Helper()
	req, _ := http.NewRequest("GET", NodeURL(target, path), nil)
	return n.Client().Do(req)
}

// rawClient talks to w directly with a hand-built TLS config.
func rawClient(w *testNode, cfg *tls.Config) *http.Client {
	return &http.Client{Transport: &http.Transport{
		TLSClientConfig: cfg,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, w.addr)
		},
	}}
}

func errCode(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	var e struct{ Error string }
	json.NewDecoder(resp.Body).Decode(&e)
	return e.Error
}

func TestMemberCallsMember(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	w.node.Handle("/cluster/v1/echo", echoHandler(nil))
	b := addMember(t, w, "node-b", "auto", Options{})
	resp, err := get(t, b.node, w.node.Self().NodeID, "/cluster/v1/echo")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != "node-b" {
		t.Fatalf("%d %q", resp.StatusCode, body)
	}
	if resp.Header.Get(ProtocolHeader) != "1" {
		t.Fatalf("protocol header = %q", resp.Header.Get(ProtocolHeader))
	}
}

func TestNoCertificateIs401(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	w.node.Handle("/cluster/v1/echo", echoHandler(nil))
	c := rawClient(w, tlsFor(t, w, nil))
	resp, err := c.Get("https://x.invalid/cluster/v1/echo")
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 401 || errCode(t, resp) != "CERTIFICATE_REQUIRED" {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

func TestUnlistedCertificateIs403(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	var n atomic.Int32
	w.node.Handle("/cluster/v1/echo", echoHandler(&n))
	_, id := provision(t, w, "node-x")
	cert := id.TLSCertificate(nil)
	c := rawClient(w, tlsFor(t, w, &cert))
	resp, err := c.Get("https://x.invalid/cluster/v1/echo")
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 403 || errCode(t, resp) != "NOT_A_MEMBER" || n.Load() != 0 {
		t.Fatalf("status %d handler=%d", resp.StatusCode, n.Load())
	}
}

func TestForeignCAFailsHandshake(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	var n atomic.Int32
	w.node.Handle("/cluster/v1/echo", echoHandler(&n))
	other := newWriter(t, "node-o", Options{})
	cert := other.node.Self().TLSCertificate(nil)
	cfg := tlsFor(t, w, nil)
	// Go's client withholds a certificate the server's CA list does not name;
	// force it to send the foreign one.
	cfg.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &cert, nil }
	c := rawClient(w, cfg)
	if resp, err := c.Get("https://x.invalid/cluster/v1/echo"); err == nil {
		resp.Body.Close()
		t.Fatalf("foreign certificate got status %d", resp.StatusCode)
	}
	if n.Load() != 0 {
		t.Fatal("handler ran")
	}
}

func TestRemovalRefusesOpenConnection(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	w.node.Handle("/cluster/v1/echo", echoHandler(nil))
	b := addMember(t, w, "node-b", "auto", Options{})
	wid := w.node.Self().NodeID
	resp, err := get(t, b.node, wid, "/cluster/v1/echo")
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("first: %d", resp.StatusCode)
	}
	if _, err := w.node.store.Update(wid, func(s *State) error {
		for i, n := range s.Nodes {
			if n.Name == "node-b" {
				s.Nodes = append(s.Nodes[:i], s.Nodes[i+1:]...)
				break
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var reused bool
	req, _ := http.NewRequest("GET", NodeURL(wid, "/cluster/v1/echo"), nil)
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		GotConn: func(i httptrace.GotConnInfo) { reused = i.Reused },
	}))
	resp, err = b.node.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 403 || errCode(t, resp) != "NOT_A_MEMBER" || !reused {
		t.Fatalf("second: %d reused=%v", resp.StatusCode, reused)
	}
}

func TestClientRefusesUnlistedServer(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	wid := w.node.Self().NodeID
	b := addMember(t, w, "node-b", "auto", Options{})
	// An impostor: the same CA signs another key for w's node id.
	ca, _ := LoadCA(w.dir)
	key, _ := pki.NewKey()
	csr, _ := pki.NewCSR(key)
	cert, err := ca.IssueNode(csr, wid, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	fake := Identity{NodeID: wid, Cert: cert, Key: key}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{fake.TLSCertificate(ca.Cert)}, MinVersion: tls.VersionTLS13})
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "hi") }), ErrorLog: log.New(io.Discard, "", 0)}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	rewriteState(t, b.dir, func(s *State) {
		for i := range s.Nodes {
			if s.Nodes[i].ID == wid {
				s.Nodes[i].Address = ln.Addr().String()
			}
		}
	})
	// B's first poll left a kept-alive connection to the real w (pooled by
	// host name); the impostor must be met with a fresh handshake.
	b.node.cli.http.CloseIdleConnections()
	resp, err := get(t, b.node, wid, "/x")
	if err == nil {
		resp.Body.Close()
		t.Fatal("impostor accepted")
	}
	if !errors.Is(err, ErrNotListed) {
		t.Fatalf("err = %v", err)
	}
}

func TestClientNeedsAddress(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	b := addMember(t, w, "node-b", "auto", Options{})
	c := addMember(t, w, "node-c", "", Options{})
	// b's copy of the state predates c: give b the writer's current one.
	cs, _ := c.node.State()
	rewriteState(t, b.dir, func(s *State) { *s = cs })
	resp, err := get(t, b.node, c.node.Self().NodeID, "/x")
	if err == nil {
		resp.Body.Close()
		t.Fatal("dialled a node without address")
	}
	if !errors.Is(err, ErrNoAddress) {
		t.Fatalf("err = %v", err)
	}
	resp, err = get(t, b.node, "aaaaaaaaaaaaaaaaaaaaaaaaaa", "/x")
	if err == nil {
		resp.Body.Close()
	}
	if !errors.Is(err, ErrNoAddress) {
		t.Fatalf("unknown node: %v", err)
	}
}

func TestTLS12Refused(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	_, id := provision(t, w, "node-x")
	cert := id.TLSCertificate(nil)
	cfg := tlsFor(t, w, &cert)
	cfg.MaxVersion = tls.VersionTLS12
	if resp, err := rawClient(w, cfg).Get("https://x.invalid/"); err == nil {
		resp.Body.Close()
		t.Fatal("TLS 1.2 accepted")
	}
}

func TestOpenRefusesNonMember(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	dir, _ := provision(t, w, "node-x")
	st, err := w.node.State()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := encodeState(st)
	if err := writeDurable(abs(dir, StateFile), b); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir, Config{Listen: "127.0.0.1:0"}, Options{}); !errors.Is(err, ErrNotMember) {
		t.Fatalf("err = %v", err)
	}
}

func TestUnreadableStateRefuses(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	w.node.Handle("/cluster/v1/echo", echoHandler(nil))
	b := addMember(t, w, "node-b", "auto", Options{})
	if err := os.WriteFile(abs(w.dir, StateFile), []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	resp, err := get(t, b.node, w.node.Self().NodeID, "/cluster/v1/echo")
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 503 || errCode(t, resp) != "STATE_UNAVAILABLE" {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

func TestDecodePeerError(t *testing.T) {
	rec := &http.Response{StatusCode: 403, Body: io.NopCloser(strings.NewReader(`{"error":"NOT_A_MEMBER","message":"no"}`))}
	var pe *PeerError
	if err := decodePeerError(rec); !errors.As(err, &pe) || pe.Status != 403 || pe.Code != "NOT_A_MEMBER" || pe.Error() != "NOT_A_MEMBER: no" {
		t.Fatalf("err = %v", err)
	}
	rec = &http.Response{StatusCode: 502, Body: io.NopCloser(strings.NewReader(`<html>`))}
	if err := decodePeerError(rec); !errors.As(err, &pe) || pe.Status != 502 || pe.Code == "" {
		t.Fatalf("non-json: %v", err)
	}
}

func TestRoleString(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	b := addMember(t, w, "node-b", "auto", Options{})
	if r, err := w.node.Role(); err != nil || r != RoleWriter || r.String() != "writer" {
		t.Fatalf("%v %v", r, err)
	}
	if r, err := b.node.Role(); err != nil || r != RoleFollower || r.String() != "follower" {
		t.Fatalf("%v %v", r, err)
	}
}

func TestStartRetriesBusyPort(t *testing.T) {
	dir := t.TempDir()
	addr := freeAddr(t) // nobody else gets it once the blocker is gone
	blocker, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Init(dir, InitOptions{Name: "node-w", Address: addr, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	n, err := Open(dir, Config{Listen: addr, Address: addr}, Options{PollEvery: 50 * time.Millisecond, Logger: quietLogger()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	start := time.Now()
	n.Start(ctx)
	// The node's loops write into dir until they end, so the temp dir's
	// removal waits for them.
	t.Cleanup(func() { cancel(); <-n.Done() })
	if time.Since(start) > time.Second {
		t.Fatal("Start blocked")
	}
	time.Sleep(120 * time.Millisecond)
	blocker.Close()
	deadline := time.Now().Add(time.Second)
	for {
		c, err := tls.DialWithDialer(&net.Dialer{Timeout: 100 * time.Millisecond}, "tcp", addr, &tls.Config{InsecureSkipVerify: true})
		if err == nil {
			c.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("never listened: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestGateRefusesListedFingerprintUnderOtherID(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	var n atomic.Int32
	w.node.Handle("/cluster/v1/echo", echoHandler(&n))
	b := addMember(t, w, "node-b", "auto", Options{})
	rewriteState(t, w.dir, func(s *State) {
		for i := range s.Nodes {
			if s.Nodes[i].Name == "node-b" {
				s.Nodes[i].ID = ids.New() // same fingerprint, another valid id
			}
		}
	})
	resp, err := get(t, b.node, w.node.Self().NodeID, "/cluster/v1/echo")
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 403 || errCode(t, resp) != "NOT_A_MEMBER" || n.Load() != 0 {
		t.Fatalf("status %d handler=%d", resp.StatusCode, n.Load())
	}
}

func TestClientSpeaksOnlyHTTPS(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer srv.Close()
	w := newWriter(t, "node-w", Options{})
	b := addMember(t, w, "node-b", "auto", Options{})
	req, _ := http.NewRequest("GET", srv.URL+"/x", nil)
	if resp, err := b.node.Client().Do(req); err == nil {
		resp.Body.Close()
		t.Fatal("plain http accepted")
	}
	if hits.Load() != 0 {
		t.Fatal("the plain server was dialled")
	}
}

func TestClientDoesNotFollowRedirects(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	var hits atomic.Int32
	c := addMember(t, w, "node-c", "auto", Options{})
	c.node.Handle("/cluster/v1/echo", echoHandler(&hits))
	b := addMember(t, w, "node-b", "auto", Options{})
	cst, _ := c.node.State()
	rewriteState(t, b.dir, func(s *State) { *s = cst })
	target := NodeURL(c.node.Self().NodeID, "/cluster/v1/echo")
	w.node.Handle("/cluster/v1/redir", http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		http.Redirect(rw, r, target, http.StatusFound)
	}))
	resp, err := get(t, b.node, w.node.Self().NodeID, "/cluster/v1/redir")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound || hits.Load() != 0 {
		t.Fatalf("status %d, redirect target hit %d times", resp.StatusCode, hits.Load())
	}
}
