//go:build ee

package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/certstore"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/internal/storetest"
)

// Caddy's storage on cluster nodes: the writer
// stores, deletes and locks on its own caddy/ and journals each key; a
// follower relays its Caddy's requests to the writer.

// storageTokenHeader is the core's (httpapi.storageTokenHeader): the header
// the module sends the token in.
const storageTokenHeader = "X-Sitebin-Storage-Token"

// storageAt asks n's internal handler, as its own Caddy does: from loopback,
// with the API's storage token.
func storageAt(t *testing.T, n *testNode, method, op string, q url.Values, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, certstore.LocalPrefix+"/"+op+"?"+q.Encode(), bytes.NewReader(body))
	req.RemoteAddr = "127.0.0.1:40000"
	req.Header.Set(storageTokenHeader, n.api.StorageToken())
	rec := httptest.NewRecorder()
	n.internal.ServeHTTP(rec, req)
	return rec
}

// peerStorage asks the node `to` names for a storage operation on its
// cluster route, over from's mutual-TLS client.
func peerStorage(t *testing.T, from *Node, to, op string, q url.Values) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", NodeURL(to, certstore.ClusterPrefix+"/"+op+"?"+q.Encode()), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := from.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func lockToken(t *testing.T, what string, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var v struct {
		Token string `json:"token"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &v) != nil || v.Token == "" {
		t.Fatalf("%s = %d %s", what, rec.Code, rec.Body)
	}
	return v.Token
}

// A follower's Caddy stores through its own node: the key lands on the
// writer, which journals it, and comes back to the follower by replication,
// mtime included; a lock taken through the follower holds on the writer; a
// prefix deleted through the follower goes on both, which end tree-equal.
// The follower's cluster route refuses (409 NOT_WRITER); the writer's
// answers a member.
func TestRelayOnFollower(t *testing.T) {
	t.Parallel()
	w, followers, _ := bootCluster(t, 1)
	f := followers[0]
	waitSynced(t, w, f, 2*time.Minute)

	const k = "certificates/local/relay.test/relay.test.crt"
	if rec := storageAt(t, f, "PUT", "store", url.Values{"key": {k}}, []byte("relayed pem")); rec.Code != http.StatusNoContent {
		t.Fatalf("store through the follower = %d %s", rec.Code, rec.Body)
	}
	wp := filepath.Join(w.dir, "caddy", filepath.FromSlash(k))
	if b, err := os.ReadFile(wp); err != nil || string(b) != "relayed pem" {
		t.Fatalf("the writer's caddy/ holds %q, %v", b, err)
	}
	waitApplied(t, w, f)
	if d := replDiff(t, w.dir, f.dir); len(d) > 0 {
		t.Fatalf("after the store, the follower differs from the writer:\n%s", strings.Join(d, "\n"))
	}
	wi, _ := os.Stat(wp)
	fi, err := os.Stat(filepath.Join(f.dir, "caddy", filepath.FromSlash(k)))
	if err != nil || !fi.ModTime().Equal(wi.ModTime()) {
		t.Errorf("the follower's copy: %v, mtime %v, the writer's %v", err, fi, wi.ModTime())
	}
	// A read through the follower's handler (the module's read-through) is
	// the writer's answer.
	if rec := storageAt(t, f, "GET", "load", url.Values{"key": {k}}, nil); rec.Code != 200 || rec.Body.String() != "relayed pem" {
		t.Errorf("load through the follower = %d %q", rec.Code, rec.Body)
	}

	// A store through the writer's own handler replicates as well.
	const k2 = "certificates/local/relay.test/relay.test.key"
	if rec := storageAt(t, w, "PUT", "store", url.Values{"key": {k2}}, []byte("own key")); rec.Code != http.StatusNoContent {
		t.Fatalf("store on the writer = %d %s", rec.Code, rec.Body)
	}
	waitApplied(t, w, f)
	if b, err := os.ReadFile(filepath.Join(f.dir, "caddy", filepath.FromSlash(k2))); err != nil || string(b) != "own key" {
		t.Errorf("the follower's copy of the writer's own store: %q, %v", b, err)
	}

	// A lock taken through the follower is the writer's.
	const name = "issue_cert_relay.test"
	tok := lockToken(t, "lock through the follower", storageAt(t, f, "POST", "lock", url.Values{"name": {name}}, nil))
	if rec := storageAt(t, w, "POST", "lock", url.Values{"name": {name}}, nil); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "LOCKED") {
		t.Errorf("the writer's own lock while the follower holds it = %d %s", rec.Code, rec.Body)
	}
	if rec := storageAt(t, f, "POST", "unlock", url.Values{"name": {name}, "token": {tok}}, nil); rec.Code != http.StatusNoContent {
		t.Errorf("unlock through the follower = %d %s", rec.Code, rec.Body)
	}
	lockToken(t, "the writer's lock after the unlock", storageAt(t, w, "POST", "lock", url.Values{"name": {name}}, nil))

	// A prefix deleted through the follower: a folder that is not empty on
	// the writer is kept; certmagic's order, each file and
	// then the folders it emptied, removes it. After the sync the two are
	// tree-equal (the follower removes the folders the deletion emptied).
	if rec := storageAt(t, f, "POST", "delete", url.Values{"key": {"certificates/local"}}, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("delete through the follower = %d %s", rec.Code, rec.Body)
	}
	if _, err := os.Stat(filepath.Join(w.dir, "caddy", filepath.FromSlash(k))); err != nil {
		t.Errorf("a follower's delete of a non-empty folder removed the writer's key: %v", err)
	}
	for _, key := range []string{k, k2, "certificates/local/relay.test", "certificates/local"} {
		if rec := storageAt(t, f, "POST", "delete", url.Values{"key": {key}}, nil); rec.Code != http.StatusNoContent {
			t.Fatalf("delete %s through the follower = %d %s", key, rec.Code, rec.Body)
		}
	}
	if _, err := os.Lstat(filepath.Join(w.dir, "caddy", "certificates", "local")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the writer still holds the deleted prefix: %v", err)
	}
	waitApplied(t, w, f)
	if d := replDiff(t, w.dir, f.dir); len(d) > 0 {
		t.Fatalf("after the prefix delete, the follower differs from the writer:\n%s", strings.Join(d, "\n"))
	}
	if _, err := os.Lstat(filepath.Join(f.dir, "caddy", "certificates", "local")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the follower still holds the deleted prefix: %v", err)
	}

	// The cluster routes: a follower's refuses, the writer's answers.
	if code, body := peerStorage(t, w.node, f.node.Self().NodeID, "stat", url.Values{"key": {"last_clean.json"}}); code != http.StatusConflict || !strings.Contains(body, "NOT_WRITER") {
		t.Errorf("a follower's cluster storage route = %d %s", code, body)
	}
	if code, body := peerStorage(t, f.node, w.node.Self().NodeID, "stat", url.Values{"key": {"last_clean.json"}}); code != http.StatusOK || !strings.Contains(body, `"terminal":true`) {
		t.Errorf("the writer's cluster storage route = %d %s", code, body)
	}
}

// Only the writer of the moment stores: once the state in memory names
// another node, the writer's own handler and its cluster route answer 409
// NOT_WRITER and write nothing. The storage folder is units' caddy/.
func TestStorageOnlyOnTheWriterOfTheMoment(t *testing.T) {
	t.Parallel()
	w := newWriter(t, "node-w", Options{PollEvery: time.Hour})
	f := addMember(t, w, "node-f", "auto", Options{PollEvery: time.Hour})
	if got := caddyStorageDir + "/k"; got != units.CaddyName("k") {
		t.Fatalf("caddyStorageDir is not units' caddy/: %q", got)
	}
	h := w.node.StorageHandler()
	call := func(op string, q url.Values, body []byte) *httptest.ResponseRecorder {
		method := map[string]string{"store": "PUT", "lock": "POST"}[op]
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, certstore.LocalPrefix+"/"+op+"?"+q.Encode(), bytes.NewReader(body)))
		return rec
	}
	if rec := call("store", url.Values{"key": {"a.crt"}}, []byte("a")); rec.Code != http.StatusNoContent {
		t.Fatalf("the writer's store = %d %s", rec.Code, rec.Body)
	}
	if code, _ := peerStorage(t, f.node, w.node.Self().NodeID, "stat", url.Values{"key": {"a.crt"}}); code != http.StatusOK {
		t.Fatalf("the writer's cluster route = %d", code)
	}

	nameWriter(t, w.node, f.node.Self().NodeID)
	before := storetest.Take(t, filepath.Join(w.dir, "caddy"), storetest.Options{})
	for _, c := range []struct {
		op string
		q  url.Values
	}{{"store", url.Values{"key": {"b.crt"}}}, {"lock", url.Values{"name": {"n"}}}} {
		if rec := call(c.op, c.q, []byte("b")); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "NOT_WRITER") {
			t.Errorf("%s on a writer the state no longer names = %d %s", c.op, rec.Code, rec.Body)
		}
	}
	if code, body := peerStorage(t, f.node, w.node.Self().NodeID, "stat", url.Values{"key": {"a.crt"}}); code != http.StatusConflict || !strings.Contains(body, "NOT_WRITER") {
		t.Errorf("its cluster route = %d %s", code, body)
	}
	// Past the request's check, the Writer's own fence asks again under its
	// lock: a store that got by the check is refused too.
	rec := httptest.NewRecorder()
	w.node.certs.Handler(certstore.LocalPrefix).ServeHTTP(rec, httptest.NewRequest("PUT", certstore.LocalPrefix+"/store?key=c.crt", strings.NewReader("c")))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "NOT_WRITER") {
		t.Errorf("the Writer itself on a writer the state no longer names = %d %s", rec.Code, rec.Body)
	}
	if d := storetest.Diff(before, storetest.Take(t, filepath.Join(w.dir, "caddy"), storetest.Options{})); len(d) > 0 {
		t.Errorf("the refused requests wrote:\n%s", strings.Join(d, "\n"))
	}
}

// StorageHandler resolves the node's side per request:
// one taken before prepareServing answers 503 NOT_READY until serving is
// prepared and works from then on, on the writer and on a follower; one
// taken after works at once.
func TestStorageHandlerBeforeServing(t *testing.T) {
	t.Parallel()
	w := newWriter(t, "node-w", Options{PollEvery: time.Hour})
	store := func(h http.Handler, key string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("PUT", certstore.LocalPrefix+"/store?key="+key, strings.NewReader(key)))
		return rec
	}
	open := func(dir string) *Node {
		t.Helper()
		ln := listenLoopback(t)
		addr := ln.Addr().String()
		ln.Close()
		n, err := Open(dir, Config{Listen: addr}, Options{Logger: quietLogger(), PollEvery: time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(n.closeReplication)
		return n
	}
	prepare := func(n *Node) {
		t.Helper()
		if err := n.prepareReplication(); err != nil {
			t.Fatal(err)
		}
		if err := n.prepareServing(); err != nil {
			t.Fatal(err)
		}
	}

	// A second writer's folder (its own one-node cluster), and a follower
	// of w, neither prepared yet.
	wdir := t.TempDir()
	if _, err := Init(wdir, InitOptions{Name: "node-x", Address: "127.0.0.1:1", Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	writeSecret(t, wdir)
	fdir, _ := listMember(t, w, "node-f", "")
	for _, c := range []struct {
		name, dir, holder string // holder: the folder the stored key lands in
	}{{"a writer", wdir, wdir}, {"a follower", fdir, w.dir}} {
		n := open(c.dir)
		early := n.StorageHandler()
		if rec := store(early, "early.crt"); rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "NOT_READY") {
			t.Errorf("%s before prepareServing = %d %s, want 503 NOT_READY", c.name, rec.Code, rec.Body)
		}
		prepare(n)
		for _, h := range []struct {
			when string
			h    http.Handler
			key  string
		}{{"taken before", early, c.name[2:] + "-early.crt"}, {"taken after", n.StorageHandler(), c.name[2:] + "-late.crt"}} {
			if rec := store(h.h, h.key); rec.Code != http.StatusNoContent {
				t.Errorf("%s, handler %s prepareServing = %d %s", c.name, h.when, rec.Code, rec.Body)
				continue
			}
			if b, err := os.ReadFile(filepath.Join(c.holder, "caddy", h.key)); err != nil || string(b) != h.key {
				t.Errorf("%s, handler %s: the key's file = %q, %v", c.name, h.when, b, err)
			}
		}
	}
}

// With the writer stopped, a follower's store is 503 and nothing is written
// on the follower; it answers within the dial, never hanging on the writer.
func TestRelayWriterDown(t *testing.T) {
	t.Parallel()
	w := newWriter(t, "node-w", Options{})
	f := addMember(t, w, "node-f", "auto", Options{})
	h := f.node.StorageHandler()
	call := func(method, op string, q url.Values, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, certstore.LocalPrefix+"/"+op+"?"+q.Encode(), bytes.NewReader(body))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	// The control: with the writer up, the store lands there.
	if rec := call("PUT", "store", url.Values{"key": {"up.crt"}}, []byte("up")); rec.Code != http.StatusNoContent {
		t.Fatalf("store with the writer up = %d %s", rec.Code, rec.Body)
	}
	if b, err := os.ReadFile(filepath.Join(w.dir, "caddy", "up.crt")); err != nil || string(b) != "up" {
		t.Fatalf("the writer holds %q, %v", b, err)
	}

	w.stop()
	before := storetest.Take(t, f.dir, storetest.Options{Skip: func(rel string, _ bool) bool { return strings.HasPrefix(rel, "cluster/") }})
	start := time.Now()
	for _, c := range []struct {
		method, op string
		q          url.Values
		body       []byte
	}{
		{"PUT", "store", url.Values{"key": {"down.crt"}}, []byte("down")},
		{"POST", "delete", url.Values{"key": {"up.crt"}}, nil},
		{"POST", "lock", url.Values{"name": {"n"}}, nil},
		{"GET", "load", url.Values{"key": {"up.crt"}}, nil},
	} {
		rec := call(c.method, c.op, c.q, c.body)
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "NOT_READY") {
			t.Errorf("%s with the writer down = %d %s, want 503 NOT_READY", c.op, rec.Code, rec.Body)
		}
	}
	if d := time.Since(start); d > 20*time.Second {
		t.Errorf("the relay took %s to give up on a stopped writer", d)
	}
	after := storetest.Take(t, f.dir, storetest.Options{Skip: func(rel string, _ bool) bool { return strings.HasPrefix(rel, "cluster/") }})
	if d := storetest.Diff(before, after); len(d) > 0 {
		t.Errorf("the follower wrote locally:\n%s", strings.Join(d, "\n"))
	}
	if _, err := os.Lstat(filepath.Join(f.dir, "caddy", "down.crt")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the follower holds the key it failed to store: %v", err)
	}
}

// A follower whose local copy of a site folder is empty
// (its unit keeps failing, or it is caught between the folder and the
// rename) while the writer holds the certificate, key and meta there.
// certmagic's cleaner lists the folder from the local copy, finds nothing
// and deletes the folder: through the follower's StorageHandler that
// removes nothing on the writer. Deleting the files one by one and then the
// folder, certmagic's own order, still works.
func TestFollowerCleanerKeepsTheWritersFiles(t *testing.T) {
	t.Parallel()
	w := newWriter(t, "node-w", Options{PollEvery: time.Hour})
	f := addMember(t, w, "node-f", "auto", Options{PollEvery: time.Hour})
	call := func(n *testNode, method, op, key string, body []byte) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		n.node.StorageHandler().ServeHTTP(rec, httptest.NewRequest(method, certstore.LocalPrefix+"/"+op+"?"+url.Values{"key": {key}}.Encode(), bytes.NewReader(body)))
		return rec
	}
	const site = "certificates/acme-v02.api.letsencrypt.org-directory/site.test"
	files := []string{site + "/site.test.crt", site + "/site.test.key", site + "/site.test.json"}
	for _, k := range files {
		if rec := call(w, "PUT", "store", k, []byte(k)); rec.Code != http.StatusNoContent {
			t.Fatalf("the writer's store of %s = %d %s", k, rec.Code, rec.Body)
		}
	}
	// The follower's copy: the site folder, empty.
	if err := os.MkdirAll(filepath.Join(f.dir, "caddy", filepath.FromSlash(site)), 0o700); err != nil {
		t.Fatal(err)
	}
	wcaddy := filepath.Join(w.dir, "caddy")
	before := storetest.Take(t, wcaddy, storetest.Options{})

	// The cleaner: an empty local listing, then Delete(the folder).
	if ents, err := os.ReadDir(filepath.Join(f.dir, "caddy", filepath.FromSlash(site))); err != nil || len(ents) != 0 {
		t.Fatalf("the follower's copy of the site folder: %v, %v", ents, err)
	}
	for _, k := range []string{site, path.Dir(site), "certificates"} {
		if rec := call(f, "POST", "delete", k, nil); rec.Code != http.StatusNoContent {
			t.Errorf("the follower's delete of %s = %d %s, want 204", k, rec.Code, rec.Body)
		}
	}
	if d := storetest.Diff(before, storetest.Take(t, wcaddy, storetest.Options{})); len(d) > 0 {
		t.Fatalf("a follower's folder delete removed the writer's files:\n%s", strings.Join(d, "\n"))
	}

	// certmagic's own order: each file, then the folder they emptied.
	for _, k := range files {
		if rec := call(f, "POST", "delete", k, nil); rec.Code != http.StatusNoContent {
			t.Errorf("the follower's delete of %s = %d %s", k, rec.Code, rec.Body)
		}
	}
	if rec := call(f, "POST", "delete", site, nil); rec.Code != http.StatusNoContent {
		t.Errorf("the follower's delete of the emptied folder = %d %s", rec.Code, rec.Body)
	}
	if _, err := os.Lstat(filepath.Join(wcaddy, filepath.FromSlash(site))); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the emptied site folder is still on the writer: %v", err)
	}
	// The writer's own Caddy still removes a whole tree.
	if rec := call(w, "PUT", "store", "ocsp/x/staple", []byte("s")); rec.Code != http.StatusNoContent {
		t.Fatalf("store = %d", rec.Code)
	}
	if rec := call(w, "POST", "delete", "ocsp", nil); rec.Code != http.StatusNoContent {
		t.Errorf("the writer's own delete of a tree = %d %s", rec.Code, rec.Body)
	}
	if _, err := os.Lstat(filepath.Join(wcaddy, "ocsp")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the writer's own tree delete left ocsp/: %v", err)
	}
}
