//go:build unix

package cleanup

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/fsx/fsxtest"
	"github.com/ittrail/sitebin.io/internal/store"
)

// A site that left container mode is served as files, so the sweep removes a
// pipe left in it. A container site's and a locked site's files are not the
// sweep's to change.
func TestSweepRemovesPipesOfFormerContainerSites(t *testing.T) {
	st, err := store.New(t.TempDir(), "sitebin.example", 1<<20, 100)
	if err != nil {
		t.Fatal(err)
	}
	pipeIn := func(mode string, lock *store.SiteLock) string {
		site, _, err := st.Create()
		if err != nil {
			t.Fatal(err)
		}
		if err := st.Update(site, func(m *store.Meta) error {
			m.Mode, m.Container, m.Locked = mode, &store.ContainerMeta{}, lock
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return fsxtest.Pipe(t, filepath.Join(site.FilesDir(), "app", "index.html"))
	}
	left := pipeIn(store.ModeWebserver, nil)
	running := pipeIn(store.ModeContainer, nil)
	held := pipeIn(store.ModeWebserver, &store.SiteLock{By: store.LockByAdmin, At: time.Now()})
	fsxtest.Within(t, "Sweep", []string{left, running, held}, func() {
		if _, err := Sweep(st, time.Now(), Options{}); err != nil {
			t.Error(err)
		}
	})
	if _, err := os.Lstat(left); !os.IsNotExist(err) {
		t.Errorf("the pipe is still there: %v", err)
	}
	for _, p := range []string{running, held} {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("the sweep touched a site it must leave alone: %v", err)
		}
	}
}
