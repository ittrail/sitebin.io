//go:build ee

package cluster

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/store"
)

// waits puts restored dumps of the site viewID's services below dir.
func waits(t *testing.T, dir, viewID string, services ...string) {
	t.Helper()
	files := map[string]string{"sites/" + viewID + "/meta.json": `{"mode":"container"}`}
	for _, s := range services {
		files["db-restore/"+viewID+"/"+s+".mysql.sql"] = "dump"
	}
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.RecordRestored(dir); err != nil {
		t.Fatal(err)
	}
}

func TestRestoreWarnings(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if w := RestoreWarnings(dir); len(w) != 0 {
		t.Errorf("without one: %q", w)
	}
	a := strings.Repeat("a", 26)
	waits(t, dir, a, "db", "shop")
	w := RestoreWarnings(dir)
	if len(w) != 1 || !strings.HasPrefix(w[0], "Site "+a+": ") || !strings.Contains(w[0], "databases db, shop") || !strings.Contains(w[0], "stay on this node") {
		t.Errorf("RestoreWarnings = %q", w)
	}
	// A whole instance was restored: not a screen per site.
	for i := range 30 {
		waits(t, dir, fmt.Sprintf("c%025d", i), "db")
	}
	if w := RestoreWarnings(dir); len(w) != restoresShown+1 || !strings.Contains(w[restoresShown], "11 more sites") {
		t.Errorf("%d warnings, the last is %q", len(w), w[len(w)-1])
	}
	if err := os.WriteFile(filepath.Join(dir, "sites", a, "meta.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if w := RestoreWarnings(dir); !strings.Contains(w[len(w)-1], "cannot be checked") || !strings.Contains(w[len(w)-1], a) {
		t.Errorf("of a site that cannot be read: %q", w[len(w)-1])
	}
}

// A switch is not refused for a dump that waits: an operator must be able to
// change the writer at once. It says what will be missing there.
func TestSwitchCLIWarnsOfRestoresThatWait(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "node-a", "node-b")
	dir := f.dir["node-a"]
	freshPeers(t, dir, f.id["node-a"])
	a := strings.Repeat("a", 26)
	waits(t, dir, a, "db")
	out := &syncBuf{}
	srv := fakeSwitchServer(t, dir, func(req SwitchRequest) {
		switchResult(t, dir, SwitchResult{ID: req.ID, OK: true, Step: "done", Epoch: 2, PauseMS: 5})
	})
	if _, err := (cliRun{waits: longWaits, out: out}).run(t, dir, "switch", "node-b"); err != nil {
		t.Fatalf("switch = %v\n%s", err, out.String())
	}
	if req := <-srv; req.Target != "node-b" || time.Since(req.At) > time.Hour {
		t.Errorf("the request = %+v", req)
	}
	if s := out.String(); !strings.HasPrefix(s, "warning: Site "+a+": ") || strings.Index(s, "warning:") > strings.Index(s, "asked the sitebin server") {
		t.Errorf("it printed:\n%s", s)
	}
}
