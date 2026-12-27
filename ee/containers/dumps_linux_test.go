//go:build ee && linux

package containers

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ittrail/sitebin.io/ee/dbexec"
)

// A project writes its data folder while a backup looks at it. A named pipe it
// puts where a folder was must not hold the backup up.
func TestAWalkOverADataFolderNeverWaits(t *testing.T) {
	dir := t.TempDir()
	files := siteFiles(dir, siteA)
	sub, pipe := filepath.Join(files, "data", "sub"), filepath.Join(dir, "pipe")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			default:
				unix.Renameat2(unix.AT_FDCWD, sub, unix.AT_FDCWD, pipe, unix.RENAME_EXCHANGE)
			}
		}
	}()
	defer func() { close(stop); <-stopped }()
	d := database{kind: dbexec.MySQL, dir: "/var/lib/mysql", vol: Volume{Folder: "data", Target: "/var/lib/mysql"}}
	for name, walk := range map[string]func(){
		"the size":    func() { folderSize(files, "data") },
		"the changes": func() { changedSince(dir, siteA, d, time.Time{}, time.Now().Add(time.Hour)) },
	} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			for end := time.Now().Add(time.Second); time.Now().Before(end); {
				walk()
			}
		}()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Fatalf("looking for %s waits for a pipe", name)
		}
	}
}
