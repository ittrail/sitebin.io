package ftp

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/config"
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/storetest"
)

// An FTP session that goes quiet is closed: without an idle timeout every
// half-open control connection is held for ever.
func TestFTPSettingsHaveIdleTimeout(t *testing.T) {
	d := &driver{cfg: config.Config{FTPAddr: ":0", FTPPasvMin: 30000, FTPPasvMax: 30001}}
	s, err := d.GetSettings()
	if err != nil {
		t.Fatal(err)
	}
	if s.IdleTimeout <= 0 || s.ConnectionTimeout <= 0 {
		t.Errorf("IdleTimeout=%d ConnectionTimeout=%d, both must be set", s.IdleTimeout, s.ConnectionTimeout)
	}
}

// storeGuard is the HTTP API's FTP guard (httpapi.ftpGuard): each transfer
// staged through the store, each commit taking the site lock.
type storeGuard struct {
	st   *store.Store
	site *store.Site
}

func (g storeGuard) Stage(rel string, flag int, perm os.FileMode) (File, error) {
	f, err := g.st.OpenStaged(g.site, rel, flag, perm, false)
	if err != nil {
		return nil, err
	}
	return f, nil
}

func (g storeGuard) Rename(oldRel, newRel string) error {
	return g.st.RenameChecked(g.site, oldRel, newRel, false)
}

func (g storeGuard) Check() error { return g.st.CheckUnlocked(g.site) }

func (g storeGuard) Change(fn func() error) error { return g.st.ChangeContent(g.site, false, fn) }

func (g storeGuard) MakeFolder(fn func() error) error { return g.st.MakeFolder(g.site, fn) }

// marks records the units the store marks.
type marks struct {
	mu    sync.Mutex
	units []string
}

func (m *marks) observe(unit string, fast bool) {
	m.mu.Lock()
	m.units = append(m.units, unit)
	m.mu.Unlock()
}

func (m *marks) take() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	u := m.units
	m.units = nil
	return u
}

// TestFTPWriteRefusedAfterFreeze: once the store turned follower, every FTP
// command that changes the tree is refused with ErrFollower — a STOR opened
// before the freeze at its close, one after at its open, and DELE, RMD, MKD,
// SITE CHMOD, SITE CHOWN and MFMT at once — the site is unchanged, and
// nothing is marked.
func TestFTPWriteRefusedAfterFreeze(t *testing.T) {
	dir := t.TempDir()
	st, err := store.New(dir, "sitebin.example", 1<<20, 100)
	if err != nil {
		t.Fatal(err)
	}
	site, _, err := st.Create()
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"index.html": "<p>hi</p>", "dir/a.txt": "a"} {
		if err := st.SaveFile(site, name, strings.NewReader(body)); err != nil {
			t.Fatal(err)
		}
	}
	// tmp/ is the node's own; what the early transfer leaves in it would show.
	for _, d := range []string{filepath.Join(site.ContentDir(), "empty"), filepath.Join(dir, "tmp")} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	m := &marks{}
	st.OnUnitChanged(m.observe)
	q := newQuotaFs(site.ContentDir(), 1<<20, 100)
	q.guard = storeGuard{st: st, site: site}
	before := storetest.Take(t, dir, storetest.Options{})

	early, err := q.Create("/early.txt") // the transfer begins before the freeze
	if err != nil {
		t.Fatal(err)
	}
	if _, err := early.Write([]byte("sent before the switchover")); err != nil {
		t.Fatal(err)
	}
	st.SetFollower(true)
	if err := early.Close(); !errors.Is(err, store.ErrFollower) {
		t.Errorf("a STOR closed after the freeze: want ErrFollower, got %v", err)
	}
	if f, err := q.Create("/late.txt"); !errors.Is(err, store.ErrFollower) {
		if f != nil {
			f.Close()
		}
		t.Errorf("a STOR after the freeze: want ErrFollower, got %v", err)
	}
	m.take() // the early STOR's temp file: node-local, removed by its refused close
	past := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	for cmd, run := range map[string]func() error{
		"DELE":       func() error { return q.Remove("/index.html") },
		"RMD":        func() error { return q.Remove("/empty") },
		"RMD -r":     func() error { return q.RemoveAll("/dir") },
		"MKD":        func() error { return q.Mkdir("/new", 0o755) },
		"MKD -p":     func() error { return q.MkdirAll("/new2/sub", 0o755) },
		"SITE CHMOD": func() error { return q.Chmod("/index.html", 0o600) },
		"SITE CHOWN": func() error { return q.Chown("/index.html", os.Getuid(), os.Getgid()) },
		"MFMT":       func() error { return q.Chtimes("/index.html", past, past) },
	} {
		if err := run(); !errors.Is(err, store.ErrFollower) {
			t.Errorf("%s after the freeze: want ErrFollower, got %v", cmd, err)
		}
	}
	if diff := storetest.Diff(before, storetest.Take(t, dir, storetest.Options{})); len(diff) > 0 {
		t.Fatalf("FTP changed the site after the freeze:\n%s", strings.Join(diff, "\n"))
	}
	if got := m.take(); len(got) != 0 {
		t.Errorf("FTP marked %v after the freeze", got)
	}
}
