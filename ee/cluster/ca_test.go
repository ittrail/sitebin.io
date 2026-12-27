//go:build ee

package cluster

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/pki"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/internal/store"
)

func caOf(t *testing.T, dir string) *pki.CA {
	t.Helper()
	ca, err := LoadCA(dir)
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

// relisten binds the address of a node that stopped.
func relisten(t *testing.T, addr string) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

func sameCA(a, b *pki.CA) bool { return pki.Fingerprint(a.Cert) == pki.Fingerprint(b.Cert) }

// clusterWithout is a writer and the member node-b, after the command removed a third.
func clusterWithout(t *testing.T) (w, b *testNode, old *pki.CA, out string) {
	t.Helper()
	w = newWriter(t, "node-w", Options{})
	b = joinNode(t, w, "node-b", "auto", Options{PollEvery: time.Hour})
	listMember(t, w, "node-x", "")
	syncStates(t, w, b)
	old = caOf(t, w.dir)
	w.node.spawn(w.node.watchRemovals)
	return w, b, old, mustCLI(t, w.dir, nil, "remove", "node-x")
}

// reach is what from gets when it calls to.
func reach(t *testing.T, from, to *testNode) error {
	t.Helper()
	from.node.cli.CloseIdleConnections()
	resp, err := get(t, from.node, to.node.Self().NodeID, "/cluster/v1/echo")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New(resp.Status)
	}
	return nil
}

// A removal ends with a new CA key. The members go on as before, also one that
// starts again, and a node that joins from then on works with all of them.
func TestRemovalReplacesTheCA(t *testing.T) {
	t.Parallel()
	w, b, old, out := clusterWithout(t)
	fresh := caOf(t, w.dir)
	if sameCA(old, fresh) || old.Key.Equal(fresh.Key) {
		t.Fatalf("the CA is the one the removed node knew; remove: %q", out)
	}
	if !strings.Contains(out, "has a new CA key") {
		t.Errorf("remove does not say so: %q", out)
	}
	c := joinNode(t, w, "node-c", "auto", Options{PollEvery: time.Hour})
	syncStates(t, w, b)
	b.stop()
	b = startNode(t, b.dir, relisten(t, b.addr), Options{PollEvery: time.Hour})
	nodes := []*testNode{w, b, c}
	for _, n := range nodes {
		n.node.Handle("/cluster/v1/echo", echoHandler(nil))
	}
	for _, from := range nodes {
		for _, to := range nodes {
			if from != to {
				if err := reach(t, from, to); err != nil {
					t.Errorf("%s calls %s: %v", from.node.Self().Name, to.node.Self().Name, err)
				}
			}
		}
	}
}

// Whatever the old key signs after the removal is refused: a certificate for a
// member's id, and a server that a joining node takes for the writer.
func TestTheOldCAKeyIsWorthNothing(t *testing.T) {
	t.Parallel()
	w := newWriter(t, "node-w", Options{})
	before := newToken(t, w)
	b := joinNode(t, w, "node-b", "auto", Options{PollEvery: time.Hour})
	listMember(t, w, "node-x", "")
	syncStates(t, w, b)
	old := caOf(t, w.dir)
	w.node.spawn(w.node.watchRemovals)
	mustCLI(t, w.dir, nil, "remove", "node-x")

	key, _ := pki.NewKey()
	csr, _ := pki.NewCSR(key)
	forged, err := old.IssueNode(csr, b.node.Self().NodeID, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	fake := Identity{NodeID: b.node.Self().NodeID, Cert: forged, Key: key}.TLSCertificate(old.Cert)
	for _, n := range []*testNode{w, b} {
		cfg := &tls.Config{InsecureSkipVerify: true, ServerName: pki.ServerName(n.node.Self().NodeID),
			GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &fake, nil }}
		resp, err := rawClient(n, cfg).Get("https://x.invalid" + PollPath)
		if err != nil {
			continue // refused at the handshake
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden || n == w {
			t.Errorf("%s answers a certificate of the old CA with %s", n.node.Self().Name, resp.Status)
		}
	}

	// The token from before, as it is and with the new CA's fingerprint.
	tok, _ := ParseToken(before)
	tok.CAFingerprint = pki.Fingerprint(caOf(t, w.dir).Cert)
	if _, err := Join(context.Background(), t.TempDir(), joinCfg(w, before, "node-y", ""), ""); !errors.Is(err, ErrPinMismatch) {
		t.Errorf("a token from before the removal: %v", err)
	}
	var pe *PeerError
	if _, err := Join(context.Background(), t.TempDir(), joinCfg(w, FormatToken(tok), "node-y", ""), ""); !errors.As(err, &pe) || pe.Code != "TOKEN_INVALID" {
		t.Errorf("its secret with the new CA: %v", err)
	}
	// A new token does not go to a server the old CA vouches for.
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{fake}})
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("the token was sent") })}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	cfg := joinCfg(w, newToken(t, w), "node-y", "")
	cfg.Join = ln.Addr().String()
	if _, err := Join(context.Background(), t.TempDir(), cfg, ""); !errors.Is(err, ErrPinMismatch) {
		t.Errorf("a server of the old CA: %v", err)
	}
}

// A member of an earlier version checks who issued the others' certificates, so the
// CA stays while there is one, and the command names it. Once it is updated, the
// writer replaces the CA by itself.
func TestTheCAWaitsForAnEarlierVersion(t *testing.T) {
	t.Parallel()
	w := newWriter(t, "node-w", Options{})
	listMember(t, w, "node-x", "")
	_, id := listMember(t, w, "node-b", "")
	setNewCA := func(on bool) {
		if err := w.node.recordReported(id.NodeID, "", "", on); err != nil {
			t.Fatal(err)
		}
	}
	setNewCA(false)
	old := caOf(t, w.dir)
	if _, err := Remove(w.dir, "node-x"); err != nil {
		t.Fatal(err)
	}
	if err := w.node.renewCA(); err == nil || !strings.Contains(err.Error(), "earlier version of Sitebin") || !strings.Contains(err.Error(), "node-b") {
		t.Errorf("renewCA = %v", err)
	}
	if text := awaitNewCA(context.Background(), w.dir, "node-x", time.Minute); !strings.Contains(text, "NOT replaced") || !strings.Contains(text, "node-b") {
		t.Errorf("the command says %q", text)
	}
	if !sameCA(old, caOf(t, w.dir)) {
		t.Fatal("the CA was replaced under a member that refuses another")
	}
	setNewCA(true)
	if err := w.node.renewCA(); err != nil {
		t.Fatal(err)
	}
	if sameCA(old, caOf(t, w.dir)) {
		t.Error("the CA was not replaced once every member goes on with it")
	}
}

// A node of an earlier version cannot join once the CA was replaced. It is told what
// to do, and its token stays good.
func TestAnEarlierVersionCannotJoinAfterwards(t *testing.T) {
	t.Parallel()
	w, _, _, _ := clusterWithout(t)
	token := newToken(t, w)
	key, _ := pki.NewKey()
	csr, _ := pki.NewCSR(key)
	body, _ := json.Marshal(map[string]any{"protocol": Protocol, "name": "node-old", "version": "1.2.0",
		"csr": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csr}))})
	req, _ := http.NewRequest(http.MethodPost, "https://x.invalid"+JoinPath, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := rawClient(w, &tls.Config{InsecureSkipVerify: true}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(b), "VERSION_TOO_OLD") || !strings.Contains(string(b), "install the version") {
		t.Errorf("%d %s", resp.StatusCode, b)
	}
	if _, err := Join(context.Background(), t.TempDir(), joinCfg(w, token, "node-old", ""), ""); err != nil {
		t.Errorf("the token is spent: %v", err)
	}
}

// Whatever ends the writer on the way, the next look goes on: the state names the CA,
// and a CA is one write.
func TestReplacingTheCASurvivesACrash(t *testing.T) {
	t.Parallel()
	w := newWriter(t, "node-w", Options{})
	listMember(t, w, "node-x", "")
	old := caOf(t, w.dir)
	if _, err := Remove(w.dir, "node-x"); err != nil {
		t.Fatal(err)
	}
	crt, err := os.ReadFile(abs(w.dir, CACertFile))
	if err != nil {
		t.Fatal(err)
	}
	restart := func() {
		t.Helper()
		w.stop()
		w = startNode(t, w.dir, relisten(t, w.addr), Options{})
	}
	restart() // after the removal
	if err := w.node.renewCA(); err != nil {
		t.Fatal(err)
	}
	fresh := caOf(t, w.dir)
	if sameCA(old, fresh) {
		t.Fatal("the CA was not replaced after a restart")
	}
	// After ca.key, before ca.crt.
	if err := writeDurable(abs(w.dir, CACertFile), crt); err != nil {
		t.Fatal(err)
	}
	restart()
	if got := caOf(t, w.dir); !sameCA(got, fresh) {
		t.Fatal("the pair in ca.key does not count")
	}
	if err := w.node.renewCA(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(abs(w.dir, CACertFile)); !bytes.Equal(b, pki.EncodeCert(fresh.Cert)) {
		t.Error("ca.crt is still the old one")
	}
	if !sameCA(caOf(t, w.dir), fresh) {
		t.Error("the CA was replaced twice")
	}
}

// A follower that ends after the new ca.crt and before the new ca.key starts again. Its
// ca.key is an earlier version's, which does not hold the certificate.
func TestAFollowerThatStoppedBetweenTheTwoFilesOfANewCAStarts(t *testing.T) {
	t.Parallel()
	w := newWriter(t, "node-w", Options{})
	dir, id := listMember(t, w, "node-f", "")
	old := caOf(t, w.dir)
	oldKey, err := pki.EncodeKey(old.Key)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeDurable(abs(dir, CAKeyFile), oldKey); err != nil {
		t.Fatal(err)
	}
	fresh, err := pki.NewCA(id.ClusterID, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	key, err := pki.EncodeKey(fresh.Key)
	if err != nil {
		t.Fatal(err)
	}
	crt := pki.EncodeCert(fresh.Cert)
	u, err := units.Parse(units.NameClusterCA)
	if err != nil {
		t.Fatal(err)
	}
	app, err := store.OpenApplier(dir, store.ApplierOptions{StagingRel: units.StagingDir, Deny: units.NodeLocal()})
	if err != nil {
		t.Fatal(err)
	}
	st, err := app.Stage(u.Name, u.Roots())
	if err != nil {
		t.Fatal(err)
	}
	p := store.Plan{Unit: u.Name}
	for path, b := range map[string][]byte{CACertFile: crt, CAKeyFile: append(key, crt...)} {
		f, err := st.File(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(b); err != nil {
			t.Fatal(err)
		}
		f.Close()
		p.Entries = append(p.Entries, store.Entry{Path: path, Type: store.EntryFile, Size: int64(len(b)), Mode: 0o600})
	}
	if err := st.Commit(p, func(string) error { return errors.New("killed") }); err == nil {
		t.Fatal("the commit was not cut")
	}
	app.Close()
	if err := writeDurable(abs(dir, CACertFile), crt); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadCA(dir); !errors.Is(err, errCAPair) {
		t.Fatalf("LoadCA = %v; the test does not cut where it says", err)
	}
	n, err := openMember(dir, Config{Name: "node-f"}, Options{Logger: quietLogger()}, quietLogger())
	if err != nil {
		t.Fatalf("the node does not start: %v", err)
	}
	if ca := n.ca.Load(); ca.Key == nil || !sameCA(ca.CA, fresh) {
		t.Error("the node does not have the new CA")
	}
}

// A follower takes another CA only when its state says that the cluster replaces it,
// only one of this cluster, and none a removed node knew.
func TestTakesCA(t *testing.T) {
	t.Parallel()
	w := newWriter(t, "node-w", Options{})
	cid := w.node.Self().ClusterID
	newCA := func(cluster string) *pki.CA {
		ca, err := pki.NewCA(cluster, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return ca
	}
	next, foreign, old := newCA(cid), newCA("zzzzzzzzzzzzzzzzzzzzzzzzzz"), caOf(t, w.dir)
	if w.node.takesCA(next.Cert) {
		t.Error("another CA is taken although no node was removed")
	}
	listMember(t, w, "node-x", "")
	if _, err := Remove(w.dir, "node-x"); err != nil {
		t.Fatal(err)
	}
	pollOnce(t, w.node)
	if !w.node.takesCA(next.Cert) {
		t.Error("the new CA is refused")
	}
	if w.node.takesCA(foreign.Cert) || w.node.takesCA(old.Cert) {
		t.Error("another cluster's CA, or the one the removed node knew, is taken")
	}
}

// A member that takes over before the writer replaced the CA has the list of removed
// nodes from it, and replaces the CA itself. The old writer then takes that one.
func TestAWriterThatTakesOverReplacesTheCA(t *testing.T) {
	t.Parallel()
	w := newWriter(t, "node-w", Options{})
	b := joinNode(t, w, "node-b", "auto", Options{PollEvery: time.Hour})
	listMember(t, w, "node-x", "")
	old := caOf(t, w.dir)
	copyFile(t, w.dir, b.dir, CAKeyFile) // as its first sync does
	if _, err := Remove(w.dir, "node-x"); err != nil {
		t.Fatal(err)
	}
	pollOnce(t, b.node)
	w.stop()
	if _, err := b.node.store.Promote(b.node.Self().NodeID, PromoteOptions{Kind: KindPromote, Checked: mustState(t, b).Mark()}); err != nil {
		t.Fatal(err)
	}
	b.stop()
	b = startNode(t, b.dir, relisten(t, b.addr), Options{PollEvery: time.Hour})
	if err := b.node.renewCA(); err != nil {
		t.Fatal(err)
	}
	fresh := caOf(t, b.dir)
	if sameCA(old, fresh) {
		t.Fatal("the new writer keeps the CA the removed node knew")
	}
	w = startNode(t, w.dir, relisten(t, w.addr), Options{PollEvery: time.Hour})
	if st := mustState(t, w); st.Writer != b.node.Self().NodeID {
		t.Fatalf("the old writer does not follow: %+v", st)
	}
	if !w.node.takesCA(fresh.Cert) {
		t.Error("the old writer refuses the new CA")
	}
	if err := w.node.renewCA(); err != nil || !sameCA(old, caOf(t, w.dir)) {
		t.Errorf("a follower replaced the CA itself: %v", err)
	}
}

// An earlier version stores the list of removed nodes without the CA they knew. Once
// it is updated, the node takes that from the writer's list, and so the new CA.
func TestAnUpdatedNodeTakesTheNewCA(t *testing.T) {
	t.Parallel()
	w := newWriter(t, "node-w", Options{PollEvery: time.Hour})
	f := joinNode(t, w, "node-f", "auto", Options{PollEvery: time.Hour})
	listMember(t, w, "node-x", "")
	if _, err := Remove(w.dir, "node-x"); err != nil {
		t.Fatal(err)
	}
	pollOnce(t, f.node)
	// As the earlier version leaves the file: the same list without the CA.
	st := mustState(t, f)
	if len(st.Removed) != 1 || st.Removed[0].CA == "" {
		t.Fatalf("the list of removed nodes: %+v", st.Removed)
	}
	st.Removed = slices.Clone(st.Removed)
	st.Removed[0].CA = ""
	b, err := encodeState(st)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeDurable(abs(f.dir, StateFile), b); err != nil {
		t.Fatal(err)
	}
	if err := w.node.renewCA(); err != nil {
		t.Fatal(err)
	}
	if _, err := w.node.store.Update(w.node.Self().NodeID, func(s *State) error { s.Nodes[0].Version = "9.9.9"; return nil }); err != nil {
		t.Fatal(err)
	}
	pollOnce(t, f.node)
	if !f.node.takesCA(caOf(t, w.dir).Cert) {
		t.Errorf("the node refuses the new CA; its list of removed nodes: %+v", mustState(t, f).Removed)
	}
}
