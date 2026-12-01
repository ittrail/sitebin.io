package httpapi

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ittrail/sitebin.io/internal/provenance"
	"github.com/ittrail/sitebin.io/internal/store"
)

// TestFTPChangesMarkTheSite: an FTP delete, mkdir and chmod run without the
// site lock and touch nothing else in the store; ftpGuard.Change runs each
// as the store's change of the site, which marks site/<id>. FTPWrote, the
// record afterwards, no longer marks it.
func TestFTPChangesMarkTheSite(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x", "keep.txt": "y"})
	edit := editIDFrom(t, c.EditURL)
	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	n := 0
	e.st.OnUnitChanged(func(unit string, fast bool) {
		if unit == store.SiteUnit(c.ID) {
			mu.Lock()
			n++
			mu.Unlock()
		}
	})
	marks := func() int {
		mu.Lock()
		defer mu.Unlock()
		got := n
		n = 0
		return got
	}
	root := site.ContentDir()
	g := ftpGuard{st: e.st, site: site}
	for _, c := range []struct {
		action string
		fn     func() error
	}{
		{provenance.ActionDeleteFile, func() error { return os.Remove(filepath.Join(root, "index.html")) }},
		{provenance.ActionMkdir, func() error { return os.Mkdir(filepath.Join(root, "new"), 0o755) }},
		{provenance.ActionProps, func() error { return os.Chmod(filepath.Join(root, "keep.txt"), 0o600) }},
	} {
		marks()
		if err := g.Change(c.fn); err != nil {
			t.Fatalf("an FTP %s: %v", c.action, err)
		}
		if marks() == 0 {
			t.Errorf("an FTP %s did not mark site/<id>", c.action)
		}
		e.api.FTPWrote(edit, "198.51.100.1", c.action, "x")
		if got := marks(); got != 0 {
			t.Errorf("the record of an FTP %s marked site/<id> %d times", c.action, got)
		}
	}
}

// TestViewerLayoutMarks: switching a site to viewer mode moves its files
// outside the site lock, so the layout marks the site's unit itself when it
// ends. The last mark must come after the files moved.
func TestViewerLayoutMarks(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"report.pdf": "%PDF"})
	edit := editIDFrom(t, c.EditURL)
	raw := filepath.Join(e.cfg.DataDir, "sites", c.ID, "files", "_raw", "report.pdf")

	var mu sync.Mutex
	var movedAtMark []bool // for each mark of the site unit: had the layout moved yet?
	e.st.OnUnitChanged(func(unit string, fast bool) {
		if unit != store.SiteUnit(c.ID) {
			return
		}
		_, err := os.Stat(raw)
		mu.Lock()
		movedAtMark = append(movedAtMark, err == nil)
		mu.Unlock()
	})

	req := authed(httptest.NewRequest("PUT", "/api/sites/"+edit, strings.NewReader(`{"mode":"viewer","entry_file":"report.pdf"}`)), c.EditPassword)
	req.Header.Set("Content-Type", "application/json")
	if w := e.public(t, req); w.Code != 200 {
		t.Fatalf("PUT viewer: %d %s", w.Code, w.Body)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(movedAtMark) == 0 {
		t.Fatal("switching to viewer mode marked nothing")
	}
	if !movedAtMark[len(movedAtMark)-1] {
		t.Errorf("the last site mark came before the layout moved: %v", movedAtMark)
	}
}
