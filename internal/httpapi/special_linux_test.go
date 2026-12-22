package httpapi

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ittrail/sitebin.io/internal/fsx/fsxtest"
)

// A pipe swapped in between a look at a file and its open keeps neither
// authz nor the backups list waiting.
func TestSwappedPipesNeverBlockTheAPI(t *testing.T) {
	t.Run("the type of a file without an extension", func(t *testing.T) {
		e := newEnv(t, nil)
		site, dir, _, _ := davSite(t, e)
		file := filepath.Join(dir, "app", "LICENSE")
		if err := os.WriteFile(file, []byte("text"), 0o644); err != nil {
			t.Fatal(err)
		}
		pipe := fsxtest.Pipe(t, filepath.Join(dir, "app", "pipe"))
		fsxtest.Swapped(t, "typeValue", file, pipe, func() {
			f := e.api.servedFile(site, "/app/LICENSE", "")
			e.api.typeValue(site, f.rel, f.isFile)
		})
	})
	t.Run("the fingerprint of the files", func(t *testing.T) {
		e := newEnv(t, nil)
		site, dir, _, _ := davSite(t, e)
		sub := filepath.Join(dir, "app", "sub")
		if err := os.Mkdir(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		pipe := fsxtest.Pipe(t, filepath.Join(dir, "app", "zpipe"))
		fsxtest.Swapped(t, "liveFingerprint", sub, pipe, func() { liveFingerprint(site) })
	})
}
