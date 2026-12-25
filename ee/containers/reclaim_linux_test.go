//go:build ee

package containers

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/fsx/fsxtest"
)

func TestReclaimCommand(t *testing.T) {
	asRoot := fsxtest.AsUser(t)
	dir := t.TempDir()
	me := strconv.Itoa(os.Geteuid())
	asRoot(func() {
		if err := os.MkdirAll(filepath.Join(dir, "app", "var"), 0o755); err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(func() { asRoot(func() { os.RemoveAll(dir) }) })
	var out bytes.Buffer
	asRoot(func() {
		if err := ReclaimCommand().Run(context.Background(), ext.CommandEnv{Stdout: &out}, []string{dir, me, me}); err != nil {
			t.Error(err)
		}
	})
	if err := os.RemoveAll(filepath.Join(dir, "app")); err != nil {
		t.Errorf("after %q: %v", out.String(), err)
	}
}

// What it says ends in the server's log, which names no file.
func TestReclaimCommandNamesNoFolder(t *testing.T) {
	asRoot := fsxtest.AsUser(t)
	dir := t.TempDir()
	asRoot(func() {
		if err := os.Mkdir(filepath.Join(dir, "Example case"), 0o755); err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(func() { asRoot(func() { os.RemoveAll(dir) }) })
	var out bytes.Buffer
	err := ReclaimCommand().Run(context.Background(), ext.CommandEnv{Stdout: &out}, []string{dir, "1", "1"}) // not as root
	if err == nil || !strings.Contains(err.Error(), "chown: ") || strings.Contains(err.Error()+out.String(), "Example") {
		t.Errorf("%q, %v", out.String(), err)
	}
}
