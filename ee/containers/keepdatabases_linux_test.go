//go:build ee && linux

package containers

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/internal/fsx/fsxtest"
)

// A database folder that Sitebin may not move stays where it is, and its files
// are copied again.
func TestAFolderOfAnotherUserIsNotKept(t *testing.T) {
	held := func(err error) bool {
		var sites dbreplica.SiteErrors
		return errors.As(err, &sites) && sites[siteA] != nil
	}
	after := func(b *wayBack, fn func()) {
		save := b.ops.save
		b.ops.save = func(dir, site string, r dbreplica.Record) (bool, error) {
			replaced, err := save(dir, site, r)
			if r.Exclude {
				fn()
			}
			return replaced, err
		}
	}
	b := newWayBack(t, newWorld(t), siteA)
	if os.Geteuid() == 0 {
		// Everything is made: now it is nobody's, whom the test goes on as.
		must(t, filepath.WalkDir(filepath.Dir(b.dir), func(p string, _ fs.DirEntry, err error) error {
			return errors.Join(err, os.Lchown(p, 65534, 65534))
		}))
	}
	asRoot := fsxtest.AsUser(t)
	at := filepath.Join(b.dir, b.files(siteA))
	t.Cleanup(func() { asRoot(func() { os.RemoveAll(b.dir) }) })
	after(b, func() {
		asRoot(func() {
			must(t, errors.Join(os.Lchown(filepath.Join(at, movedFile), 0, 0), os.Lchown(at, 0, 0), os.Chmod(at, 0o755)))
		})
	})
	if err := b.keep(); !errors.Is(err, os.ErrPermission) || held(err) {
		t.Fatalf("error %v", err)
	}
	if !b.untouched(siteA) {
		t.Fatalf("the record is %+v", b.rec())
	}
}
