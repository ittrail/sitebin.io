package cleanup

import (
	"bytes"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/fsx/fsxtest"
	"github.com/ittrail/sitebin.io/internal/store"
)

func siteWithAFile(t *testing.T, st *store.Store) *store.Site {
	t.Helper()
	site, _, err := st.Create()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveFile(site, "index.html", strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
	return site
}

// logWhile is what fn logs.
func logWhile(t *testing.T, fn func()) string {
	t.Helper()
	var b bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&b, nil)))
	defer slog.SetDefault(old)
	fn()
	return b.String()
}

func filesMode(t *testing.T, site *store.Site) os.FileMode {
	t.Helper()
	fi, err := os.Stat(site.FilesDir())
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

// A site whose own folder an FTP client closed under an earlier version can be
// read and changed again after a sweep, a locked one too, and the log says
// which it was. It is not shown to anybody on that account.
func TestSweepOpensASitesOwnFolder(t *testing.T) {
	st, err := store.New(t.TempDir(), "sitebin.example", 1<<20, 100)
	if err != nil {
		t.Fatal(err)
	}
	closed, held, fine := siteWithAFile(t, st), siteWithAFile(t, st), siteWithAFile(t, st)
	if _, err := st.SetLock(held, &store.SiteLock{By: store.LockByAdmin, Reason: "evidence"}); err != nil {
		t.Fatal(err)
	}
	for _, site := range []*store.Site{closed, held} {
		if err := os.Chmod(site.FilesDir(), 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(site.FilesDir(), 0o755) })
	}
	said := logWhile(t, func() {
		if n, err := Sweep(st, time.Now(), Options{}); n != 0 || err != nil {
			t.Errorf("Sweep = %d, %v", n, err)
		}
	})
	for site, open := range map[*store.Site]bool{closed: false, held: false, fine: true} {
		if got := filesMode(t, site); got != 0o755 {
			t.Errorf("files/ is %04o", got)
		}
		if now, err := st.ByViewID(site.ViewID); err != nil || (now.Meta.Closed == nil) != open {
			t.Errorf("closed to visitors since %v, %v; want open %v", now.Meta.Closed, err, open)
		}
	}
	if !strings.Contains(said, closed.ViewID) || !strings.Contains(said, held.ViewID) || strings.Contains(said, fine.ViewID) || strings.Count(said, "visitors=closed") != 2 {
		t.Errorf("logged:\n%s", said)
	}
	if u, err := st.SiteUsage(closed); err != nil || u.Files != 1 {
		t.Errorf("SiteUsage = %+v, %v", u, err)
	}
}

// A folder that is not Sitebin's to open is named, with the site, and not in
// every sweep again; the rest of the sweep goes on.
func TestSweepNamesASitesOwnFolderItCannotOpen(t *testing.T) {
	asRoot := fsxtest.AsUser(t)
	st, err := store.New(t.TempDir(), "sitebin.example", 1<<20, 100)
	if err != nil {
		t.Fatal(err)
	}
	theirs, expired := siteWithAFile(t, st), siteWithAFile(t, st)
	past := time.Now().Add(-30 * 24 * time.Hour)
	if err := st.Update(expired, func(m *store.Meta) error { m.ExpiresAt = &past; return nil }); err != nil {
		t.Fatal(err)
	}
	uid := os.Geteuid()
	own := func(uid int, mode os.FileMode) {
		asRoot(func() {
			if err := os.Chown(theirs.FilesDir(), uid, uid); err != nil {
				t.Error(err)
			}
			if err := os.Chmod(theirs.FilesDir(), mode); err != nil {
				t.Error(err)
			}
		})
	}
	own(0, 0)
	t.Cleanup(func() { own(uid, 0o755) })
	said := logWhile(t, func() {
		if n, err := Sweep(st, time.Now(), Options{}); n != 1 || err != nil {
			t.Errorf("Sweep = %d, %v; want the expired site gone", n, err)
		}
	})
	if !strings.Contains(said, theirs.FilesDir()) || !strings.Contains(said, "level=ERROR") {
		t.Errorf("logged:\n%s", said)
	}
	if again := logWhile(t, func() { Sweep(st, time.Now(), Options{}) }); strings.Contains(again, "cannot be opened") {
		t.Errorf("said again:\n%s", again)
	}
}
