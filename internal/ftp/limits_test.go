package ftp

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/afero"

	"github.com/ittrail/sitebin.io/internal/config"
	"github.com/ittrail/sitebin.io/internal/porttest"
)

// holderAuth lets every login in: the user name is the session's holder. A
// session stands as stands says of its password.
type holderAuth struct {
	dir    string
	stands func(password string) error
}

func (a holderAuth) FTPAuth(editID, password, clientIP string) (Session, error) {
	s := Session{Dir: a.dir, MaxBytes: 1 << 20, MaxFiles: 100, Holder: editID}
	if a.stands != nil {
		s.Stands = func() error { return a.stands(password) }
	}
	return s, nil
}

// serve runs an FTP server over dir that has one passive port.
func serve(t *testing.T, dir string) string {
	return serveAuth(t, holderAuth{dir: dir}, standsEvery)
}

func serveAuth(t *testing.T, auth holderAuth, every time.Duration) string {
	t.Helper()
	pasv := porttest.Hold(t)
	_, port, _ := net.SplitHostPort(pasv.Addr())
	n, _ := strconv.Atoi(port)
	s, err := New(config.Config{FTPAddr: "127.0.0.1:0", FTPPasvMin: n, FTPPasvMax: n}, auth)
	if err != nil {
		t.Fatal(err)
	}
	s.d.sessions.every = every
	if err := s.srv.Listen(); err != nil {
		t.Fatal(err)
	}
	pasv.Release()
	done := make(chan struct{})
	go func() { s.srv.Serve(); close(done) }()
	t.Cleanup(func() { s.Stop(); <-done })
	return s.srv.Addr()
}

// ftpConn is a client's control connection.
type ftpConn struct {
	*textproto.Conn
	t *testing.T
}

func dialFTP(t *testing.T, addr string) *ftpConn {
	t.Helper()
	nc, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	nc.SetDeadline(time.Now().Add(30 * time.Second))
	c := &ftpConn{Conn: textproto.NewConn(nc), t: t}
	t.Cleanup(func() { c.Close() })
	c.answer()
	return c
}

func (c *ftpConn) answer() string {
	c.t.Helper()
	code, msg, err := c.ReadResponse(0)
	if err != nil {
		c.t.Fatal(err)
	}
	return fmt.Sprintf("%d %s", code, msg)
}

// do sends a command and answers its reply.
func (c *ftpConn) do(format string, args ...any) string {
	c.t.Helper()
	if err := c.PrintfLine(format, args...); err != nil {
		c.t.Fatal(err)
	}
	return c.answer()
}

func (c *ftpConn) login(user string) string { return c.loginWith(user, "x") }

func (c *ftpConn) loginWith(user, password string) string {
	c.t.Helper()
	c.do("USER %s", user)
	return c.do("PASS %s", password)
}

// closed reports whether the server closes the connection within a few seconds.
func (c *ftpConn) closed() bool {
	_, err := c.ReadLine()
	var timeout net.Error
	return err != nil && !(errors.As(err, &timeout) && timeout.Timeout())
}

// passive asks for a passive port, and answers its address.
func (c *ftpConn) passive() (addr, reply string) {
	c.t.Helper()
	reply = c.do("PASV")
	_, in, ok := strings.Cut(reply, "(")
	if !ok {
		return "", reply
	}
	var h1, h2, h3, h4, p1, p2 int
	if _, err := fmt.Sscanf(in, "%d,%d,%d,%d,%d,%d)", &h1, &h2, &h3, &h4, &p1, &p2); err != nil {
		c.t.Fatalf("%s: %v", reply, err)
	}
	return fmt.Sprintf("%d.%d.%d.%d:%d", h1, h2, h3, h4, p1*256+p2), reply
}

// A site has a share of the server's connections, and gives it back when they
// leave.
func TestAHolderHasSoManySessions(t *testing.T) {
	addr := serve(t, t.TempDir())
	var conns []*ftpConn
	for i := range maxSessions {
		c := dialFTP(t, addr)
		if got := c.login("site-1"); !strings.HasPrefix(got, "230") {
			t.Fatalf("login %d: %s", i+1, got)
		}
		conns = append(conns, c)
	}
	if got := dialFTP(t, addr).login("site-1"); !strings.HasPrefix(got, "530") || !strings.Contains(got, "connections") {
		t.Errorf("one more: %s", got)
	}
	if got := dialFTP(t, addr).login("site-2"); !strings.HasPrefix(got, "230") {
		t.Errorf("another site: %s", got)
	}
	// A login on a connection that has one takes its place.
	if got := conns[0].login("site-1"); !strings.HasPrefix(got, "230") {
		t.Errorf("a second login on the same connection: %s", got)
	}
	conns[1].do("QUIT")
	conns[1].Close()
	var got string
	for range 100 {
		if got = dialFTP(t, addr).login("site-1"); strings.HasPrefix(got, "230") {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Errorf("after one left: %s", got)
}

// A connection whose login would not be let in any more counts no longer, so it
// keeps nobody out who logs in with what is valid now, and it is closed, whether
// its client sends something or only keeps it open.
func TestAConnectionThatIsOverMakesRoom(t *testing.T) {
	var mu sync.Mutex
	refused := map[string]error{}
	addr := serveAuth(t, holderAuth{dir: t.TempDir(), stands: func(password string) error {
		mu.Lock()
		defer mu.Unlock()
		return refused[password]
	}}, time.Hour)
	set := func(password string, err error) {
		mu.Lock()
		defer mu.Unlock()
		refused[password] = err
	}
	fill := func(password string) (conns []*ftpConn) {
		t.Helper()
		for i := range maxSessions {
			c := dialFTP(t, addr)
			if got := c.loginWith("site-1", password); !strings.HasPrefix(got, "230") {
				t.Fatalf("login %d: %s", i+1, got)
			}
			conns = append(conns, c)
		}
		return conns
	}
	old := fill("old")
	// What cannot be told at the moment ends nothing.
	set("old", errors.New("try again"))
	if got := dialFTP(t, addr).loginWith("site-1", "new"); !strings.HasPrefix(got, "530") {
		t.Errorf("while nobody can tell whether the others are over: %s", got)
	}
	if got := old[0].do("NOOP"); !strings.HasPrefix(got, "200") {
		t.Errorf("one of them: %s", got)
	}
	set("old", Over("the password changed"))
	fill("new")
	for i, c := range old {
		if !c.closed() {
			t.Fatalf("connection %d is still open", i+1)
		}
	}
}

func TestAConnectionThatIsOverIsClosed(t *testing.T) {
	const every = 20 * time.Millisecond
	var over atomic.Bool
	addr := serveAuth(t, holderAuth{dir: t.TempDir(), stands: func(string) error {
		if over.Load() {
			return Over("the password changed")
		}
		return nil
	}}, every)
	for range 2 { // and again once there was no connection at all
		over.Store(false)
		c := dialFTP(t, addr)
		c.login("site-1")
		time.Sleep(5 * every)
		if got := c.do("NOOP"); !strings.HasPrefix(got, "200") {
			t.Fatalf("one that stands: %s", got)
		}
		over.Store(true)
		if !c.closed() {
			t.Fatal("it is still open")
		}
		time.Sleep(5 * every)
	}
}

// slowGuard's files take until they are told to finish.
type slowGuard struct {
	Guard
	dir    string
	finish chan struct{}
}

type slowFile struct {
	File
	finish chan struct{}
}

func (g slowGuard) Stage(rel string, flag int, perm os.FileMode) (File, error) {
	f, err := os.OpenFile(filepath.Join(g.dir, rel), flag, perm)
	return slowFile{f, g.finish}, err
}

func (f slowFile) Seek(off int64, whence int) (int64, error) {
	<-f.finish
	return f.File.Seek(off, whence)
}

// What a transfer still does for a client that left, such as copying the file
// that it was to go on with, counts until it is done.
func TestATransferCountsUntilItsFileIsClosed(t *testing.T) {
	finish := make(chan struct{})
	dir := t.TempDir()
	d := &driver{auth: fixedAuth{Session{Dir: dir, MaxBytes: 1 << 20, MaxFiles: 100, Holder: "site-1", Guard: slowGuard{dir: dir, finish: finish}}}}
	var wg sync.WaitGroup
	for i := range uint32(maxSessions) {
		cc := &client{id: i}
		fs, err := d.AuthUser(cc, "edit", "pw")
		if err != nil {
			t.Fatalf("login %d: %v", i+1, err)
		}
		if i == 0 { // gone before its command got that far
			d.ClientDisconnected(cc)
		}
		f, err := fs.OpenFile(fmt.Sprintf("/%d.bin", i), os.O_WRONLY|os.O_CREATE, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		wg.Go(func() {
			f.Seek(1, io.SeekStart)
			f.Close()
		})
		d.ClientDisconnected(cc)
	}
	if _, err := d.AuthUser(&client{id: 100}, "edit", "pw"); err == nil {
		t.Error("another login while the files of those who left are open")
	}
	close(finish)
	wg.Wait()
	for i := range uint32(maxSessions) {
		if _, err := d.AuthUser(&client{id: 200 + i}, "edit", "pw"); err != nil {
			t.Fatalf("login %d after they closed: %v", i+1, err)
		}
	}
}

// A passive port is a client's from its PASV to its data connection, and no
// longer: a transfer that takes its time does not keep it from the others.
func TestAPassivePortIsFreeOnceTheClientIsConnected(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	addr := serve(t, dir) // it has one passive port

	slow := dialFTP(t, addr)
	slow.login("site-1")
	at, reply := slow.passive()
	if at == "" {
		t.Fatal(reply)
	}
	up, err := net.Dial("tcp", at)
	if err != nil {
		t.Fatal(err)
	}
	defer up.Close()
	if got := slow.do("STOR slow.txt"); !strings.HasPrefix(got, "150") {
		t.Fatal(got)
	}
	if _, err := io.WriteString(up, "first "); err != nil {
		t.Fatal(err)
	}

	other := dialFTP(t, addr)
	other.login("site-2")
	at, reply = other.passive()
	if at == "" {
		t.Fatalf("while another client uploads: %s", reply)
	}
	down, err := net.Dial("tcp", at)
	if err != nil {
		t.Fatal(err)
	}
	defer down.Close()
	if got := other.do("RETR a.txt"); !strings.HasPrefix(got, "150") {
		t.Fatal(got)
	}
	if b, err := io.ReadAll(down); err != nil || string(b) != "hello" {
		t.Errorf("downloaded %q %v", b, err)
	}
	if got := other.answer(); !strings.HasPrefix(got, "226") {
		t.Error(got)
	}

	io.WriteString(up, "second")
	up.Close()
	if got := slow.answer(); !strings.HasPrefix(got, "226") {
		t.Error(got)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "slow.txt")); string(b) != "first second" {
		t.Errorf("uploaded %q", b)
	}
}

// A port nobody connects to is given back after a while.
func TestAnUnusedPassivePortIsGivenBack(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := passivePort(ln, 20*time.Millisecond)
	defer p.Close()
	accepted := make(chan error, 1)
	for range 200 {
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			accepted <- nil
			break
		}
		c.Close()
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case <-accepted:
	default:
		t.Fatal("it still listens")
	}
	if _, err := p.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Errorf("Accept = %v, want net.ErrClosed", err)
	}
}

// passAuth lets every login in, and ends its session when the password changes.
type passAuth struct {
	Session
	password *atomic.Int32
}

func (a passAuth) FTPAuth(string, string, string) (Session, error) {
	s, was := a.Session, a.password.Load()
	s.Stands = func() error {
		if a.password.Load() != was {
			return Over("the password changed")
		}
		return nil
	}
	return s, nil
}

// It counts just as much when the session is over, however often that happens:
// there is never more of it at a time than a site may have connections.
func TestATransferCountsWhenItsSessionIsOver(t *testing.T) {
	finish := make(chan struct{})
	dir := t.TempDir()
	var password atomic.Int32
	d := &driver{auth: passAuth{Session{Dir: dir, MaxBytes: 1 << 20, MaxFiles: 100, Holder: "site-1", Guard: slowGuard{dir: dir, finish: finish}}, &password}}
	var wg sync.WaitGroup
	id := uint32(0)
	login := func() (afero.Fs, error) {
		id++
		return d.AuthUser(&client{id: id}, "edit", "pw")
	}
	for i := range maxSessions {
		fs, err := login()
		if err != nil {
			t.Fatalf("login %d: %v", i+1, err)
		}
		if i == 0 {
			continue // it writes nothing
		}
		f, err := fs.OpenFile(fmt.Sprintf("/%d.bin", i), os.O_WRONLY|os.O_CREATE, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		wg.Go(func() {
			f.Seek(1, io.SeekStart)
			f.Close()
		})
	}
	for range 3 {
		password.Add(1)
		if _, err := login(); err != nil {
			t.Errorf("in the place of the one that wrote nothing: %v", err)
		}
		if _, err := login(); err == nil {
			t.Error("another login while the files of those that are over are open")
		}
	}
	close(finish)
	wg.Wait()
	password.Add(1)
	for i := range maxSessions {
		if _, err := login(); err != nil {
			t.Fatalf("login %d after they closed: %v", i+1, err)
		}
	}
}
