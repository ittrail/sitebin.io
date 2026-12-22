package ftp

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/internal/store"
)

// An FTP command takes the deepest folder a site can have and refuses one
// deeper, a renamed folder counted with what is in it.
func TestFoldersEndAtTheSameDepthOverFTP(t *testing.T) {
	st, err := store.New(t.TempDir(), "sitebin.example", 1<<20, 100)
	if err != nil {
		t.Fatal(err)
	}
	for cmd, run := range map[string]func(q *quotaFs, dir string) error{
		"MKD":        func(q *quotaFs, dir string) error { return q.Mkdir("/"+dir, 0o755) },
		"SITE MKDIR": func(q *quotaFs, dir string) error { return q.MkdirAll("/"+dir, 0o755) },
		"STOR": func(q *quotaFs, dir string) error {
			if err := os.MkdirAll(filepath.Join(q.root, filepath.FromSlash(dir)), 0o755); err != nil {
				t.Fatal(err)
			}
			f, err := q.Create("/" + dir + "/f")
			if err != nil {
				return err
			}
			return f.Close()
		},
		"RNTO of a file": func(q *quotaFs, dir string) error {
			if err := os.MkdirAll(filepath.Join(q.root, filepath.FromSlash(dir)), 0o755); err != nil {
				t.Fatal(err)
			}
			return q.Rename("/tree/d/d/f", "/"+dir+"/f")
		},
		"RNTO of a folder": func(q *quotaFs, dir string) error {
			return q.Rename("/tree", "/"+strings.TrimSuffix(dir, "/d/d"))
		},
	} {
		t.Run(cmd, func(t *testing.T) {
			for _, depth := range []int{store.MaxFolderDepth, store.MaxFolderDepth + 1} {
				site, _, err := st.Create()
				if err != nil {
					t.Fatal(err)
				}
				if err := st.SaveFile(site, "tree/d/d/f", strings.NewReader("x")); err != nil {
					t.Fatal(err)
				}
				dir := strings.TrimSuffix(strings.Repeat("d/", depth), "/")
				if err := os.MkdirAll(filepath.Join(site.ContentDir(), filepath.FromSlash(strings.TrimSuffix(dir, "/d/d/d"))), 0o755); err != nil {
					t.Fatal(err)
				}
				if cmd == "MKD" {
					if err := os.MkdirAll(filepath.Join(site.ContentDir(), filepath.FromSlash(strings.TrimSuffix(dir, "/d"))), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				q := newQuotaFs(site.ContentDir(), 1<<20, 100)
				q.guard = storeGuard{st: st, site: site}
				err = run(q, dir)
				if ok := depth == store.MaxFolderDepth; ok && err != nil || !ok && !errors.Is(err, store.ErrTooDeep) {
					t.Errorf("%d folders deep = %v", depth, err)
				}
			}
		})
	}
}
