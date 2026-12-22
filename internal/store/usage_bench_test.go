package store

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// BenchmarkUsage counts a site the size of a project with its dependencies
// installed: 40,000 files in 4,000 folders, up to six levels deep.
func BenchmarkUsage(b *testing.B) {
	s, err := New(b.TempDir(), "sitebin.example", 1<<40, 1<<30)
	if err != nil {
		b.Fatal(err)
	}
	site, _, err := s.Create()
	if err != nil {
		b.Fatal(err)
	}
	for p := range 200 {
		for d := range 20 {
			dir := filepath.Join(site.FilesDir(), "app", "node_modules", fmt.Sprintf("pkg-%03d", p), "lib", fmt.Sprintf("part-%02d", d))
			if err := os.MkdirAll(dir, 0o755); err != nil {
				b.Fatal(err)
			}
			for f := range 10 {
				if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("file-%d.js", f)), []byte("x"), 0o644); err != nil {
					b.Fatal(err)
				}
			}
		}
	}
	b.ResetTimer()
	for range b.N {
		if _, n, err := s.Usage(site); n != 40000 || err != nil {
			b.Fatal(n, err)
		}
	}
}
