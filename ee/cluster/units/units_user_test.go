//go:build ee

package units_test

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/internal/featured"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
)

// Names a user chooses that look like a writer's temp file are content: they
// classify into their unit and every one of them is in a manifest.
func TestUserChosenTempLookingNamesReplicate(t *testing.T) {
	dir := t.TempDir()
	r := featured.Build(t, dir, featured.Options{})
	root := openRoot(t, dir)
	res, err := units.Walk(root, time.Now(), quiet())
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for name := range res.Units {
		for _, e := range entriesOf(t, root, name, time.Now()) {
			listed[e.Path] = true
		}
	}
	plain, git := "sites/"+r.Sites["plain"].ViewID, "sites/"+r.Sites["git"].ViewID
	bob, err := r.Accounts.ByEmail("bob@example.test")
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{
		"domain-index/www.tmp-shop.example", "domain-index/api.tmp1.example",
		"path-index/tmp-paths.example/v.tmp-2", "path-index/tmp-paths.example/notes.tmp",
		"zones/shop.tmp-x.de.json", "zones/pending/shop.tmp-y.de~" + bob.ID + ".json",
		git + "/git/refs/heads/tmp_fix", git + "/git/refs/heads/tmp_team/feature",
		plain + "/files/foo.sbtmp", plain + "/files/notes.tmp", plain + "/files/d/x.tmp-1",
	} {
		if _, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(rel))); err != nil {
			t.Errorf("Build did not write %s: %v", rel, err)
			continue
		}
		if _, class, err := units.Of(rel, false); err != nil || class != units.InUnit {
			t.Errorf("Of(%s) = %d, %v, want InUnit", rel, class, err)
		}
		if !listed[rel] {
			t.Errorf("%s is in no manifest", rel)
		}
	}
}

// A unit that cannot be listed is Failed, not absent and not fatal.
// It needs a user that permissions bind: it runs as uid 1000 in the Linux job.
func TestWalkRecordsFailedUnit(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a non-root unix user")
	}
	dir := t.TempDir()
	r := featured.Build(t, dir, featured.Options{})
	bad := r.Sites["plain"]
	closed := filepath.Join(bad.FilesDir(), "closed")
	if err := os.Mkdir(closed, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(closed, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(closed, 0o755) })
	res, err := units.Walk(openRoot(t, dir), time.Now(), quiet())
	if err != nil {
		t.Fatalf("one unreadable folder failed the whole walk: %v", err)
	}
	want := "site/" + bad.ViewID
	if !slices.Equal(res.Failed, []string{want}) {
		t.Fatalf("Failed = %v, want [%s]", res.Failed, want)
	}
	if _, ok := res.Units[want]; ok {
		t.Error("a failed unit has a manifest")
	}
	if _, ok := res.Units["site/"+r.Sites["viewer"].ViewID]; !ok || len(res.Units) < 30 {
		t.Errorf("the other units are missing: %d", len(res.Units))
	}
}
