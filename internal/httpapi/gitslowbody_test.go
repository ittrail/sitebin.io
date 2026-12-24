package httpapi

import (
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/gitrepo"
	"github.com/ittrail/sitebin.io/internal/store"
)

// slowGitPost opens an RPC that announces a body and sends start of it. The
// returned connection stays open.
func slowGitPost(t *testing.T, g *gitServer, edit, pw, svc, start string) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(g.url(""), "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	fmt.Fprintf(conn, "POST /git/%s.git/%s HTTP/1.1\r\nHost: x\r\nAuthorization: Basic %s\r\nContent-Type: application/x-%s-request\r\nContent-Length: 1000\r\n\r\n%s",
		edit, svc, base64.StdEncoding.EncodeToString([]byte("drop:"+pw)), svc, start)
	return conn
}

// A request still on its way takes no git process from the others.
func TestGitRequestsOnTheirWayHoldNoSlot(t *testing.T) {
	e := newEnv(t, nil)
	r, err := gitrepo.New(gitrepo.Options{StateDir: filepath.Join(e.cfg.DataDir, "gitstate"), MaxProcesses: 1})
	if err != nil {
		t.Skipf("no git: %v", err)
	}
	e.api.git = r
	g := newGitServer(t, e)
	commands := pktLine(zeroSHA+" "+strings.Repeat("1", 40)+" refs/heads/main\x00report-status\n") + "0000PACK"
	for _, c := range []struct{ name, svc, start string }{
		{"a fetch without its body", "git-upload-pack", ""},
		{"a fetch cut short", "git-upload-pack", "00"},
		{"a push without its body", "git-receive-pack", ""},
		{"a push without its pack", "git-receive-pack", commands},
	} {
		t.Run(c.name, func(t *testing.T) {
			cl := newGitClient(t)
			slow, slowPW := gitSite(t, e, nil)
			cl.mustGit(t.TempDir(), "ls-remote", g.remote(slow, slowPW)) // creates the repository
			slowGitPost(t, g, slow, slowPW, c.svc, c.start)
			time.Sleep(200 * time.Millisecond) // it is on its way

			edit, pw := gitSite(t, e, nil)
			pushed(t, cl, cl.work(), g.remote(edit, pw), "a.txt", []byte("a"))
		})
	}
}

// A lock ends a push whose body is still on its way, and is not held up by it.
func TestGitLockStopsAPushOnItsWay(t *testing.T) {
	e := newEnv(t, nil)
	g := newGitServer(t, e)
	cl := newGitClient(t)
	edit, pw := gitSite(t, e, nil)
	cl.mustGit(t.TempDir(), "ls-remote", g.remote(edit, pw))
	conn := slowGitPost(t, g, edit, pw, "git-receive-pack", "00")
	site := siteByEdit(t, e, edit)
	for deadline := time.Now().Add(10 * time.Second); !e.st.GitWriteRunning(site); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the push did not begin")
		}
	}
	start := time.Now()
	if _, err := e.st.SetLock(site, &store.SiteLock{At: time.Now(), By: store.LockByAdmin}); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("the lock took %v", took)
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	b, _ := io.ReadAll(conn)
	if !strings.HasPrefix(string(b), fmt.Sprintf("HTTP/1.1 %d ", http.StatusConflict)) || !strings.Contains(string(b), msgGitStopped) {
		t.Errorf("the push was answered %q", b)
	}
}

// Downloads that nobody reads take part of the git processes from the others,
// never all of them.
func TestGitOneSitesRequestsLeaveSlotsToOthers(t *testing.T) {
	e := newEnv(t, nil)
	r, err := gitrepo.New(gitrepo.Options{StateDir: filepath.Join(e.cfg.DataDir, "gitstate"), MaxProcesses: 2})
	if err != nil {
		t.Skipf("no git: %v", err)
	}
	e.api.git = r
	g := newGitServer(t, e)
	cl := newGitClient(t)
	busy, busyPW := gitSite(t, e, nil)
	pushed(t, cl, cl.work(), g.remote(busy, busyPW), "big.bin", randomBytes(t, 16<<20))

	h := e.api.Public()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		req.Host = e.cfg.BaseDomain
		h.ServeHTTP(w, req)
	}))
	srv.Listener = tinyWriteBuffers{srv.Listener}
	srv.Start()
	t.Cleanup(srv.Close)
	for range 3 {
		conn, err := net.Dial("tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.SetReadBuffer(4 << 10)
		}
		fmt.Fprintf(conn, "GET /api/sites/%s/git/archive?ref=main HTTP/1.1\r\nHost: x\r\nX-Edit-Password: %s\r\n\r\n", busy, busyPW)
	}
	time.Sleep(500 * time.Millisecond) // they are being answered

	edit, pw := gitSite(t, e, nil)
	pushed(t, cl, cl.work(), g.remote(edit, pw), "a.txt", []byte("a"))
}
