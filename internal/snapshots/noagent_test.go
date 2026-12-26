package snapshots

import (
	"context"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"testing"
)

// An agent that is not there is told apart from one that answers with an
// error: the first may still be starting.
func TestAnAgentThatIsNotThere(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "a.sock")
	c := NewClient(sock)
	if _, err := c.QuotaSites(context.Background()); !errors.Is(err, ErrNoAgent) {
		t.Errorf("no socket: %v", err)
	}
	if err := c.SetQuota(context.Background(), "x", 1, 1, false); !errors.Is(err, ErrNoAgent) {
		t.Errorf("no socket: %v", err)
	}
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Skipf("no unix sockets here: %v", err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { writeErr(w, 500, "no") })}
	go srv.Serve(l)
	defer srv.Close()
	if _, err := c.QuotaSites(context.Background()); err == nil || errors.Is(err, ErrNoAgent) {
		t.Errorf("an agent that answers 500: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := NewClient(sock).QuotaSites(ctx); err == nil || errors.Is(err, ErrNoAgent) {
		t.Errorf("a caller that gave up: %v", err)
	}
}
