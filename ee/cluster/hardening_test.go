//go:build ee

package cluster

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/ittrail/sitebin.io/internal/ids"
)

// trickle opens a TLS connection to addr, sends headers announcing a huge
// body, then trickles one byte every 100 ms. It reports whether the server
// closed the connection within limit.
func trickle(t *testing.T, addr, path, auth string, limit time.Duration) bool {
	t.Helper()
	c, err := tls.Dial("tcp", addr, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	hdr := "POST " + path + " HTTP/1.1\r\nHost: x\r\nContent-Length: 100000\r\nContent-Type: application/json\r\n" + auth + "\r\n"
	if _, err := c.Write([]byte(hdr)); err != nil {
		t.Fatal(err)
	}
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		io.Copy(io.Discard, bufio.NewReader(c)) // returns at EOF or reset
	}()
	stop := time.After(limit)
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-closed:
			return true
		case <-stop:
			return false
		case <-tick.C:
			c.Write([]byte("x"))
		}
	}
}

func TestTrickledBodyDoesNotHoldAnUnauthenticatedConnection(t *testing.T) {
	w := newWriter(t, "node-a", Options{ReadTimeout: 500 * time.Millisecond})
	for name, c := range map[string]struct{ path, auth string }{
		"gate 401":       {PollPath, ""},
		"join bad token": {JoinPath, "Authorization: Bearer nope\r\n"},
	} {
		t.Run(name, func(t *testing.T) {
			if !trickle(t, w.addr, c.path, c.auth, 2500*time.Millisecond) {
				t.Fatal("the server kept the connection open")
			}
		})
	}
}

func TestRefusalsAskForConnectionClose(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	for _, path := range []string{PollPath, JoinPath} {
		c, err := tls.Dial("tcp", w.addr, &tls.Config{InsecureSkipVerify: true})
		if err != nil {
			t.Fatal(err)
		}
		io.WriteString(c, "POST "+path+" HTTP/1.1\r\nHost: x\r\nContent-Length: 0\r\n\r\n")
		c.SetReadDeadline(time.Now().Add(2 * time.Second))
		b, _ := io.ReadAll(c)
		c.Close()
		if !strings.Contains(strings.ToLower(string(b)), "connection: close") {
			t.Errorf("%s: no Connection: close in\n%s", path, b)
		}
	}
}

func TestMemberStartsWithoutTokenFileOrValidName(t *testing.T) {
	dir := t.TempDir()
	addr := freeAddr(t)
	if _, err := Init(dir, InitOptions{Name: "node-a", Address: addr, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	n, err := Boot(ctx, dir, envOf(map[string]string{
		"SITEBIN_CLUSTER_LISTEN":          addr,
		"SITEBIN_CLUSTER_JOIN_TOKEN_FILE": filepath.Join(dir, "gone-token"),
		"SITEBIN_CLUSTER_NAME":            "!! Bad Name",
	}), Options{Logger: quietLogger()})
	if err != nil || n == nil {
		t.Fatalf("Boot = %v, %v", n, err)
	}
	cancel()
	<-n.Done()
}

func TestWriterRefusesAStateThatDropsIt(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, goodState())
	s := newStore(dir)
	s.self = &selfRef{id: idW, fingerprint: fpW}
	before := readBytes(t, dir)
	remote := goodState()
	remote.Epoch = 3
	remote.Writer = idF
	remote.Nodes = remote.Nodes[1:]
	adopted, removed, err := s.offer(remote, idF)
	if !errors.Is(err, ErrWriterDropped) || adopted || removed {
		t.Fatalf("adopted=%v removed=%v err=%v", adopted, removed, err)
	}
	if string(readBytes(t, dir)) != string(before) || leftMarkerExists(dir) {
		t.Fatal("the writer's state changed or a marker was written")
	}
}

func TestOfferIgnoresAStateFromAnUnlistedNode(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, goodState())
	s := newStore(dir)
	s.self = &selfRef{id: idF, fingerprint: fpF}
	before := readBytes(t, dir)
	remote := goodState()
	remote.Revision = 9
	if adopted, _, err := s.offer(remote, idX); err != nil || adopted {
		t.Fatalf("adopted=%v err=%v", adopted, err)
	}
	if string(readBytes(t, dir)) != string(before) {
		t.Fatal("state changed")
	}
}

func TestMissingIdentityWritesNoMarker(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	if err := os.Remove(abs(w.dir, NodeFile)); err != nil {
		t.Fatal(err)
	}
	w.node.removed()
	select {
	case <-w.node.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("Done never closed")
	}
	if leftMarkerExists(w.dir) {
		t.Fatal("a missing node.json wrote the left marker")
	}
}

func TestBootLeftMessageNamesTheFilesToRemove(t *testing.T) {
	dir := t.TempDir()
	b, _ := encodeLeft(LeftMarker{ClusterID: "c1", NodeID: "n1", Name: "node-x", LeftAt: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)})
	if err := writeDurable(abs(dir, LeftFile), b); err != nil {
		t.Fatal(err)
	}
	if err := writeDurable(abs(dir, "sites/x/meta.json"), []byte("{}")); err != nil {
		t.Fatal(err)
	}
	_, err := Boot(context.Background(), dir, envOf(nil), Options{})
	if !errors.Is(err, ErrLeft) || !strings.Contains(err.Error(), "cluster/left") || strings.Contains(strings.ToLower(err.Error()), "empty") {
		t.Fatalf("err = %v", err)
	}
	// With no data the follower re-joins.
	dir2 := t.TempDir()
	writeDurable(abs(dir2, LeftFile), b)
	_, err = Boot(context.Background(), dir2, envOf(nil), Options{})
	if err == nil || !strings.Contains(err.Error(), "cluster/left") || !strings.Contains(err.Error(), "re-join") {
		t.Fatalf("err = %v", err)
	}
}

func TestInputIsNotEchoedInErrors(t *testing.T) {
	const secret = "sbj_SECRET-TOKEN"
	if err := ValidName(secret); err == nil || strings.Contains(err.Error(), secret) {
		t.Errorf("ValidName: %v", err)
	}
	if err := validListen(secret); err == nil || strings.Contains(err.Error(), secret) {
		t.Errorf("validListen: %v", err)
	}
	if err := validListen(secret + ":99999"); err == nil || strings.Contains(err.Error(), secret) {
		t.Errorf("validListen port: %v", err)
	}
}

// What a peer says when it refuses reaches the operator's terminal through
// the switch and through leave and join: as text only.
func TestRefusalsCarryNoTerminalEscapes(t *testing.T) {
	bad := "no\x1b[2J\x1b]0;x\x07\r\n\u202eok " + strings.Repeat("ü", 4000)
	body, err := json.Marshal(map[string]string{"error": "MOVED\x1b[1A", "message": bad})
	if err != nil {
		t.Fatal(err)
	}
	rep := refusalReply(http.StatusConflict, body)
	perr := decodePeerError(&http.Response{StatusCode: http.StatusConflict, Body: io.NopCloser(bytes.NewReader(body))})
	for _, s := range []string{rep.code + ": " + rep.msg, perr.Error()} {
		if strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsPrint(r) }) || len(s) > 3000 || !strings.HasPrefix(s, "MOVED?[1A: no?[2J") {
			t.Errorf("a refusal reads %q", s)
		}
	}
	dir := t.TempDir()
	req := SwitchRequest{ID: ids.New(), At: time.Now()}
	if err := writeMarker(dir, SwitchResultFile, SwitchResult{ID: req.ID, Step: swAborted.String(), Message: bad}); err != nil {
		t.Fatal(err)
	}
	err = waitSwitch(context.Background(), dir, cliWaits{switchMax: time.Minute}, io.Discard, req, "node-b")
	if err == nil || strings.ContainsFunc(err.Error(), func(r rune) bool { return !unicode.IsPrint(r) }) {
		t.Errorf("the switch ends with %q", err)
	}
}

func TestOneLineStripsTerminalEscapes(t *testing.T) {
	got := oneLine("bad \x1b[31mred\x1b[0m\ttext‮ \x07\n!")
	if strings.ContainsAny(got, "\x1b\x07‮\n\t") {
		t.Fatalf("oneLine = %q", got)
	}
}

func TestListenLoopRetriesAfterServeFails(t *testing.T) {
	w := newWriter(t, "node-a", Options{PollEvery: 50 * time.Millisecond})
	n := w.node
	// Serve fails at once on a closed listener while the context is alive.
	ln1 := listenLoopback(t)
	ln1.Close()
	ln2 := listenLoopback(t)
	defer ln2.Close()
	binds := make(chan struct{}, 4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	done := make(chan struct{})
	go func() {
		defer close(done)
		n.listenLoop(ctx, func() (net.Listener, error) {
			calls++
			binds <- struct{}{}
			if calls == 1 {
				return ln1, nil
			}
			return ln2, nil
		})
	}()
	<-binds
	select {
	case <-binds:
	case <-time.After(3 * time.Second):
		t.Fatal("the listener was not bound again")
	}
	cancel()
	<-done
}

func TestJoinTokenIsForgottenAfterJoin(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	dir := t.TempDir()
	addr := freeAddr(t)
	ctx, cancel := context.WithCancel(context.Background())
	n, err := Boot(ctx, dir, envOf(map[string]string{
		"SITEBIN_CLUSTER_JOIN": w.addr, "SITEBIN_CLUSTER_JOIN_TOKEN": newToken(t, w),
		"SITEBIN_CLUSTER_NAME": "node-b", "SITEBIN_CLUSTER_LISTEN": addr,
	}), Options{Logger: quietLogger()})
	if err != nil || n == nil {
		t.Fatalf("Boot = %v, %v", n, err)
	}
	defer func() { cancel(); <-n.Done() }()
	if n.cfg.JoinToken != "" {
		t.Fatal("the node keeps the join token")
	}
}

// preClusterFolder is the data folder of a single instance that has run
// before cluster mode existed: an id, a site, the secret and the trial start.
func preClusterFolder(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for p, c := range map[string]string{
		IDFile:                 idC + "\n",
		"sites/x/meta.json":    `{"id":"x"}`,
		".secret":              "s3cret",
		"license/trial-start":  "2026-10-01T00:00:00Z",
		"sites/x/files/a.html": "<p>hi</p>",
	} {
		full := abs(dir, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(c), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// treeSnapshot lists every entry of dir with the SHA-256 of its content, so
// two snapshots are equal only when the trees are byte-identical.
func treeSnapshot(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if d.IsDir() {
			b.WriteString("d " + filepath.ToSlash(rel) + "\n")
			return nil
		}
		c, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		fmt.Fprintf(&b, "f %s %x\n", filepath.ToSlash(rel), sha256.Sum256(c))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}
