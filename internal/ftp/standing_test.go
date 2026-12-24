package ftp

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"

	ftpserver "github.com/fclairamb/ftpserverlib"
	"github.com/spf13/afero"

	"github.com/ittrail/sitebin.io/internal/config"
)

// client is a connection, as far as the driver looks at one.
type client struct {
	ftpserver.ClientContext
	id uint32
}

func (c *client) ID() uint32           { return c.id }
func (c *client) RemoteAddr() net.Addr { return nil }
func (c *client) Close() error         { return nil }

// fixedAuth lets every login in, with one session.
type fixedAuth struct{ sess Session }

func (a fixedAuth) FTPAuth(editID, password, clientIP string) (Session, error) { return a.sess, nil }

// Every command of a session asks first whether the session still stands. Once
// it does not, none reads, lists or changes anything.
func TestEveryCommandAsksWhetherTheSessionStands(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	over := errors.New("this session is over")
	var stands error
	d := &driver{cfg: config.Config{}, auth: fixedAuth{Session{Dir: dir, MaxBytes: 1000, MaxFiles: 100, Stands: func() error { return stands }}}}
	fs, err := d.AuthUser(&client{id: 1}, "edit", "pw")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	closing := func(f afero.File, err error) error {
		if err == nil {
			f.Close()
		}
		return err
	}
	calls := map[string]func() error{
		"Create":    func() error { return closing(fs.Create("/new.txt")) },
		"Mkdir":     func() error { return fs.Mkdir("/d", 0o755) },
		"MkdirAll":  func() error { return fs.MkdirAll("/e/f", 0o755) },
		"Open":      func() error { return closing(fs.Open("/")) },
		"OpenFile":  func() error { return closing(fs.OpenFile("/a.txt", os.O_RDONLY, 0)) },
		"Stat":      func() error { _, err := fs.Stat("/a.txt"); return err },
		"Chmod":     func() error { return fs.Chmod("/a.txt", 0o600) },
		"Chown":     func() error { return fs.Chown("/a.txt", os.Getuid(), os.Getgid()) },
		"Chtimes":   func() error { return fs.Chtimes("/a.txt", now, now) },
		"Rename":    func() error { return fs.Rename("/a.txt", "/b.txt") },
		"Remove":    func() error { return fs.Remove("/b.txt") },
		"RemoveAll": func() error { return fs.RemoveAll("/e") },
	}
	typ := reflect.TypeFor[afero.Fs]()
	order := []string{"Create", "Mkdir", "MkdirAll", "Open", "OpenFile", "Stat", "Chmod", "Chown", "Chtimes", "Rename", "Remove", "RemoveAll"}
	if len(order) != typ.NumMethod()-1 { // and Name
		t.Fatalf("afero.Fs has %d methods, this test calls %d of them", typ.NumMethod(), len(order))
	}
	stands = over
	for _, name := range order {
		if err := calls[name](); !errors.Is(err, over) {
			t.Errorf("%s of a session that is over: %v", name, err)
		}
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("the folder holds %v", entries)
	}
	stands = nil
	for _, name := range order {
		if err := calls[name](); err != nil && !(name == "Chown" && runtime.GOOS == "windows") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
