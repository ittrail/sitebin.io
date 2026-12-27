//go:build ee && unix

package containers

import (
	"fmt"
	"os"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

// The folder is Sitebin's own, and nobody changes its owner: the servers on it
// have to run as him.
func TestTheServersRunAsTheOwnerOfTheirFolder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := making(t)
		if w.m.uid != os.Getuid() && os.Getuid() != 0 {
			t.Fatalf("the containers' user is %d, and Sitebin's %d", w.m.uid, os.Getuid())
		}
		w.m.uid, w.m.gid = os.Getuid(), os.Getgid()
		seen := 0
		w.set(func() {
			w.created = func(h *fakeHost) {
				seen++
				fi, err := os.Stat(w.path(siteA, "db", h.disk.name))
				if err != nil {
					t.Error(err)
					return
				}
				st := fi.Sys().(*syscall.Stat_t)
				if owner := fmt.Sprintf("%d:%d", st.Uid, st.Gid); owner != h.body.User || fi.Mode().Perm()&^0o750 != 0 {
					t.Errorf("%s runs as %s, and its folder is %v of %s", h.name, h.body.User, fi.Mode(), owner)
				}
			}
		})
		w.start()
		w.until("the replica", 5*time.Minute, w.inOrder)
		if seen < 2 {
			t.Errorf("%d containers", seen)
		}
	})
}
