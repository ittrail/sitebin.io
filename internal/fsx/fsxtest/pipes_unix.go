//go:build unix

package fsxtest

import (
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// limit is how long Within waits: far longer than any of these calls takes,
// also on a busy machine.
const limit = 5 * time.Second

// Pipe makes a named pipe at p, with the folders on the way, and answers p.
func Pipe(t testing.TB, p string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(p, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// Socket makes a socket at p. It changes into its folder for that: the path
// of a socket is short.
func Socket(t *testing.T, p string) {
	t.Helper()
	t.Chdir(filepath.Dir(p))
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Base(p), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	l.SetUnlinkOnClose(false)
	l.Close()
}

// Within runs fn and fails the test when it takes longer than a few seconds.
// Then it lets the opens stuck on pipes go, so that the test can end.
func Within(t testing.TB, what string, pipes []string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
		return
	case <-time.After(limit):
	}
	t.Errorf("%s: still blocked after %v", what, limit)
	for range 50 {
		for _, p := range pipes {
			unblock(p)
		}
		select {
		case <-done:
			return
		case <-time.After(20 * time.Millisecond):
		}
	}
	t.Fatalf("%s: cannot be freed", what)
}

// unblock opens the pipe at p for reading and writing, which never blocks and
// lets every open of it that waits go on.
func unblock(p string) {
	if fi, err := os.Lstat(p); err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
		return
	}
	if fd, err := syscall.Open(p, syscall.O_RDWR|syscall.O_NONBLOCK, 0); err == nil {
		time.Sleep(20 * time.Millisecond)
		syscall.Close(fd)
	}
}
