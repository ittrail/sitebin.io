//go:build ee && unix

package cluster

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/store"
)

// Whatever an app did to its own files, the set-aside is made: closed files
// and folders are copied and stay closed, and what lies too deep is left out
// by name.
func TestSetAsideGoesPastASitesFiles(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("needs a non-root user")
	}
	for _, whole := range []bool{false, true} {
		dir, st := asideStore(t)
		s, _ := newSite(t, st, "<p>s</p>")
		other, _ := newSite(t, st, "<p>other</p>")
		files := s.FilesDir()
		write := func(rel string, size int, mode os.FileMode) {
			t.Helper()
			p := filepath.Join(files, rel)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(strings.Repeat("x", size)), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(p, mode); err != nil {
				t.Fatal(err)
			}
		}
		write("small", 5, 0)
		write("large", smallCopyMax+1, 0)
		write("closed/inner/f", 5, 0o644)
		// A path longer than the system takes, and a tree deeper than a walk
		// goes.
		r, err := os.OpenRoot(files)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		long := strings.TrimSuffix(strings.Repeat(strings.Repeat("l", 200)+"/", 25), "/")
		deep := "deep" + strings.Repeat("/d", fsx.MaxDepth+5)
		for _, d := range []string{long, deep} {
			if err := r.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := r.WriteFile(long+"/f", []byte("far"), 0o644); err != nil {
			t.Fatal(err)
		}
		closed := []string{filepath.Join(files, "closed", "inner"), filepath.Join(files, "closed")}
		for _, d := range closed {
			if err := os.Chmod(d, 0); err != nil {
				t.Fatal(err)
			}
		}
		t.Cleanup(func() {
			os.Chmod(closed[1], 0o755)
			os.Chmod(closed[0], 0o755)
		})

		now := time.Now()
		at := func(seq uint64) time.Time { return now.Add(-time.Hour + time.Duration(seq)*time.Second) }
		seq := 43
		if whole {
			seq = 50 // records are missing: the whole tree
		}
		writeSegment(t, dir, 3, uint64(seq), recs(at, seq, store.SiteUnit(s.ViewID)))
		if _, err := setAside(dir, takenFrom(4, 3, 42), "n", now, quietLogger(), nil); err != nil {
			t.Fatalf("whole %v: %v", whole, err)
		}
		sa, name := onlySetAside(t, dir)
		if len(sa.LeftOut) != 1 || !strings.Contains(sa.LeftOut[0], "/files/deep/d/") {
			t.Errorf("left out: %q", sa.LeftOut)
		}
		copied := abs(dir, DivergedDir+"/"+name+"/units/sites/"+s.ViewID+"/files")
		for p, want := range map[string]os.FileMode{
			filepath.Join(files, "small"): 0, filepath.Join(files, "large"): 0, closed[1]: os.ModeDir, filepath.Join(copied, "closed"): os.ModeDir,
		} {
			if fi, err := os.Lstat(p); err != nil || fi.Mode() != want {
				t.Errorf("%s: %v %v, want mode %v", p, fi, err, want)
			}
		}
		if b, err := os.ReadFile(filepath.Join(copied, "small")); err != nil || len(b) != 5 {
			t.Errorf("the closed file's copy: %q %v", b, err)
		}
		if _, err := os.Lstat(filepath.Join(copied, "large")); err != nil {
			t.Error(err)
		}
		cr, err := os.OpenRoot(copied)
		if err != nil {
			t.Fatal(err)
		}
		if b, err := cr.ReadFile(long + "/f"); err != nil || string(b) != "far" {
			t.Errorf("the far file's copy: %q %v", b, err)
		}
		cr.Close()
		if whole {
			sameRoot(t, dir, abs(dir, DivergedDir+"/"+name+"/units"), "sites/"+other.ViewID+"/files")
		}
		if err := pruneDiverged(dir, now.Add(divergedKeep+time.Hour), quietLogger()); err != nil {
			t.Errorf("the set-aside cannot be pruned: %v", err)
		}
		if _, err := os.Lstat(abs(dir, DivergedDir+"/"+name)); !os.IsNotExist(err) {
			t.Errorf("the set-aside is still there: %v", err)
		}
	}
}
