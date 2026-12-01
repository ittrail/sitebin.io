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
// site lock and touch nothing else in the store, so FTPWrote is what marks
// site/<id> for them.
func TestFTPChangesMarkTheSite(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	edit := editIDFrom(t, c.EditURL)
	var mu sync.Mutex
	n := 0
	e.st.OnUnitChanged(func(unit string, fast bool) {
		if unit == store.SiteUnit(c.ID) {
			mu.Lock()
			n++
			mu.Unlock()
		}
	})
	for _, action := range []string{provenance.ActionDeleteFile, provenance.ActionMkdir, provenance.ActionProps} {
		mu.Lock()
		n = 0
		mu.Unlock()
		e.api.FTPWrote(edit, "198.51.100.1", action, "x")
		mu.Lock()
		got := n
		mu.Unlock()
		if got == 0 {
			t.Errorf("an FTP %s did not mark site/<id>", action)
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
