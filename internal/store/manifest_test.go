package store

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/fsx"
)

func openDataRoot(t *testing.T, dir string) *os.Root {
	t.Helper()
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

func unitRoots(t *testing.T, unit string) []string {
	t.Helper()
	roots, ok := CoreUnitRoots(unit)
	if !ok {
		t.Fatalf("CoreUnitRoots(%q) refused", unit)
	}
	return roots
}

func entryAt(m Manifest, p string) (Entry, bool) {
	for _, e := range m.Entries {
		if e.Path == p {
			return e, true
		}
	}
	return Entry{}, false
}

func TestWalkUnitEntries(t *testing.T) {
	s := newTestStore(t)
	site, _, err := s.Create()
	if err != nil {
		t.Fatal(err)
	}
	files := site.FilesDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(files, "a", "b"), 0o755))
	must(os.MkdirAll(filepath.Join(files, "empty"), 0o755))
	must(os.WriteFile(filepath.Join(files, "a", "b", "c.txt"), []byte("hello"), 0o644))
	must(os.WriteFile(filepath.Join(files, "a-b.txt"), []byte("x"), 0o644))
	must(os.WriteFile(filepath.Join(files, "secret.txt"), []byte("sh"), 0o600))
	mt := time.Unix(1700000000, 123456789)
	must(os.Chtimes(filepath.Join(files, "a", "b", "c.txt"), mt, mt))

	unit := SiteUnit(site.ViewID)
	m, err := WalkUnit(openDataRoot(t, s.Root()), unit, unitRoots(t, unit), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !m.Exists || m.Unit != unit {
		t.Fatalf("manifest = %+v", m)
	}
	base := "sites/" + site.ViewID
	var paths []string
	for _, e := range m.Entries {
		paths = append(paths, e.Path)
	}
	if !slices.IsSorted(paths) {
		t.Errorf("not sorted: %v", paths)
	}
	for _, want := range []string{base + "/meta.json", base + "/files", base + "/files/a", base + "/files/a/b", base + "/files/a/b/c.txt", base + "/files/a-b.txt", base + "/files/empty", base + "/files/secret.txt"} {
		if !slices.Contains(paths, want) {
			t.Errorf("missing %s in %v", want, paths)
		}
	}
	c, _ := entryAt(m, base+"/files/a/b/c.txt")
	st, err := os.Stat(filepath.Join(files, "a", "b", "c.txt"))
	must(err)
	if c.Type != EntryFile || c.Size != 5 || c.Mtime != st.ModTime().UnixNano() {
		t.Errorf("file entry = %+v, stat mtime %d", c, st.ModTime().UnixNano())
	}
	d, _ := entryAt(m, base+"/files/empty")
	if d.Type != EntryDir || d.Size != 0 || d.Mtime != 0 {
		t.Errorf("dir entry = %+v", d)
	}
	if runtime.GOOS != "windows" {
		sec, _ := entryAt(m, base+"/files/secret.txt")
		if sec.Mode != 0o600 {
			t.Errorf("mode = %o", sec.Mode)
		}
		if d.Mode != 0o755 {
			t.Errorf("dir mode = %o", d.Mode)
		}
	}
}

func TestWalkUnitSkip(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	os.MkdirAll(filepath.Join(site.FilesDir(), "keep"), 0o755)
	os.WriteFile(filepath.Join(site.FilesDir(), "keep", "x"), []byte("1"), 0o644)
	os.WriteFile(filepath.Join(site.FilesDir(), "x.sbtmp"), []byte("1"), 0o644)
	skip := func(rel string) bool { return strings.HasSuffix(rel, ".sbtmp") || strings.HasSuffix(rel, "/keep") }
	m, err := WalkUnit(openDataRoot(t, s.Root()), "u", unitRoots(t, SiteUnit(site.ViewID)), skip)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range m.Entries {
		if strings.Contains(e.Path, "sbtmp") || strings.Contains(e.Path, "keep") {
			t.Errorf("skipped path listed: %s", e.Path)
		}
	}
}

func TestWalkNeverFollowsLinks(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	outside := filepath.Dir(s.Root())
	if err := os.Symlink(outside, filepath.Join(site.FilesDir(), "out")); err != nil {
		t.Skip("no symlinks here:", err)
	}
	m, err := WalkUnit(openDataRoot(t, s.Root()), "u", unitRoots(t, SiteUnit(site.ViewID)), nil)
	if err != nil {
		t.Fatal(err)
	}
	p := "sites/" + site.ViewID + "/files/out"
	e, ok := entryAt(m, p)
	if !ok || e.Type != EntryLink || e.Target != outside {
		t.Fatalf("entry = %+v ok=%v", e, ok)
	}
	for _, e := range m.Entries {
		if strings.HasPrefix(e.Path, p+"/") {
			t.Errorf("walked into the link: %s", e.Path)
		}
	}
}

func TestWalkLinkAsRootAndParent(t *testing.T) {
	s := newTestStore(t)
	a, _, _ := s.Create()
	b, _, _ := s.Create()
	os.RemoveAll(a.FilesDir())
	if err := os.Symlink(b.FilesDir(), a.FilesDir()); err != nil {
		t.Skip("no symlinks here:", err)
	}
	os.WriteFile(filepath.Join(b.FilesDir(), "other.txt"), []byte("1"), 0o644)
	m, err := WalkUnit(openDataRoot(t, s.Root()), "u", []string{"sites/" + a.ViewID + "/files"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Entries) != 1 || m.Entries[0].Type != EntryLink {
		t.Fatalf("a linked root: entries = %+v", m.Entries)
	}
	// A linked parent of a root is an error, not a listing of what it names.
	c, _, _ := s.Create()
	os.RemoveAll(c.Dir())
	if err := os.Symlink(b.Dir(), c.Dir()); err != nil {
		t.Skip("no symlinks here:", err)
	}
	if _, err := WalkUnit(openDataRoot(t, s.Root()), "u", []string{"sites/" + c.ViewID + "/files"}, nil); err == nil {
		t.Error("a root below a linked parent was walked")
	}
}

func TestIndexLinksBecomeSiteEntries(t *testing.T) {
	s := newTestStore(t)
	site, _, err := s.Create()
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"edit-index/" + site.EditID, "path-index/host.example/a+b"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(s.Root(), filepath.FromSlash(rel))), 0o755); err != nil {
			t.Fatal(err)
		}
		if !linkExists(filepath.Join(s.Root(), filepath.FromSlash(rel))) { // Create already linked the edit id
			if err := opLink(s, rel, site.ViewID); err != nil {
				t.Fatalf("link %s: %v", rel, err)
			}
		}
		m, err := WalkUnit(openDataRoot(t, s.Root()), IndexUnit(rel), unitRoots(t, IndexUnit(rel)), nil)
		if err != nil {
			t.Fatal(err)
		}
		if !m.Exists || len(m.Entries) != 1 {
			t.Fatalf("%s: %+v", rel, m)
		}
		e := m.Entries[0]
		if e.Path != rel || e.Type != EntryIndex || e.Site != site.ViewID || e.Target != "" {
			t.Errorf("%s: entry = %+v", rel, e)
		}
	}
}

func TestIndexLinkToJunkIsLeftOut(t *testing.T) {
	s := newTestStore(t)
	os.MkdirAll(filepath.Join(s.Root(), "edit-index"), 0o755)
	if err := os.Symlink("../sites/NOT-AN-ID", filepath.Join(s.Root(), "edit-index", "x")); err != nil {
		t.Skip("no symlinks here:", err)
	}
	m, err := WalkUnit(openDataRoot(t, s.Root()), "u", []string{"edit-index/x"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !m.Exists || len(m.Entries) != 0 {
		t.Errorf("manifest = %+v", m)
	}
}

func TestDigest(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	os.WriteFile(filepath.Join(site.FilesDir(), "f"), []byte("x"), 0o644)
	walk := func() Manifest {
		t.Helper()
		m, err := WalkUnit(openDataRoot(t, s.Root()), "u", []string{"sites/" + site.ViewID + "/files"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	m := walk()
	d0 := m.Digest()
	if !strings.HasPrefix(d0, "sha256:") || len(d0) != len("sha256:")+64 {
		t.Fatalf("digest = %q", d0)
	}
	if walk().Digest() != d0 {
		t.Error("equal trees, different digests")
	}
	m2 := Manifest{Unit: "other", Exists: true, Entries: slices.Clone(m.Entries)}
	if m2.Digest() != d0 {
		t.Error("the digest depends on the unit name")
	}
	m2.Entries[len(m2.Entries)-1].Mtime++
	if m2.Digest() == d0 {
		t.Error("a file's mtime +1ns left the digest unchanged")
	}
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(site.FilesDir(), future, future); err != nil {
		t.Fatal(err)
	}
	if walk().Digest() != d0 {
		t.Error("a directory's mtime changed the digest")
	}
	x := Manifest{Exists: true, Entries: []Entry{{Path: "a", Type: EntryFile, Size: 1, Mtime: 23}}}
	y := Manifest{Exists: true, Entries: []Entry{{Path: "a", Type: EntryFile, Size: 12, Mtime: 3}}}
	if x.Digest() == y.Digest() {
		t.Error("shifted fields collide")
	}
	if (Manifest{Exists: true}).Digest() == "" {
		t.Error("an existing empty unit needs a digest")
	}
	m3, err := WalkUnit(openDataRoot(t, s.Root()), "zones", []string{"zones"}, nil)
	if err != nil || m3.Exists || m3.Digest() != "" || len(m3.Entries) != 0 {
		t.Errorf("missing unit: %+v %v", m3, err)
	}
}

func TestWalkFailsOnUnreadable(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs unix and a non-root user")
	}
	s := newTestStore(t)
	site, _, _ := s.Create()
	bad := filepath.Join(site.FilesDir(), "locked")
	os.Mkdir(bad, 0o755)
	os.WriteFile(filepath.Join(bad, "f"), []byte("1"), 0o644)
	os.Chmod(bad, 0)
	t.Cleanup(func() { os.Chmod(bad, 0o755) })
	if _, err := WalkUnit(openDataRoot(t, s.Root()), "u", unitRoots(t, SiteUnit(site.ViewID)), nil); err == nil {
		t.Error("an unreadable directory gave a shorter manifest")
	}
}

func TestCoreUnitRoots(t *testing.T) {
	site, _, _ := newTestStore(t).Create()
	v := site.ViewID
	cases := []struct {
		unit  string
		roots []string
	}{
		{"site/" + v, []string{"sites/" + v + "/meta.json", "sites/" + v + "/files"}},
		{"site/" + v + "/stats", []string{"sites/" + v + "/stats.json", "sites/" + v + "/provenance.jsonl", "sites/" + v + "/analytics"}},
		{"site/" + v + "/git", []string{"sites/" + v + "/git"}},
		{"index/edit-index/" + v, []string{"edit-index/" + v}},
		{"index/domain-index/example.org", []string{"domain-index/example.org"}},
		{"index/address-index/lbl", []string{"address-index/lbl"}},
		{"index/path-index/example.org/a+b", []string{"path-index/example.org/a+b"}},
		{"zones", []string{"zones"}},
		{"reports", []string{"reports"}},
		{"salts", []string{"analytics/salts"}},
		{"secret", []string{".secret"}},
		{"abuse-rules", []string{"abuse-rules.json"}},
		{"backup-mark", []string{"backup-last.json"}},
	}
	for _, c := range cases {
		got, ok := CoreUnitRoots(c.unit)
		if !ok || !slices.Equal(got, c.roots) {
			t.Errorf("%s: %v %v, want %v", c.unit, got, ok, c.roots)
		}
	}
	for _, bad := range []string{"site/../x", "site/ABC", "site/" + v + "/other", "site/" + v + "/", "index/edit-index/a/b", "index/path-index/a/b/c",
		"index/zones/x", "index/edit-index", "index/edit-index/..", "index/edit-index/.", "index/path-index/a/..", `index/edit-index/a\b`, "index//edit-index/a",
		"nope", "", "zones/", "account/x", "cluster/id"} {
		if r, ok := CoreUnitRoots(bad); ok {
			t.Errorf("%q accepted: %v", bad, r)
		}
	}
}

func TestIsIndexPath(t *testing.T) {
	for rel, want := range map[string]bool{
		"edit-index/a": true, "domain-index/a": true, "path-index/a/b": true, "address-index/a": true,
		"edit-index": false, "sites/x": false, "xedit-index/a": false, "": false,
	} {
		if IsIndexPath(rel) != want {
			t.Errorf("IsIndexPath(%q) = %v", rel, !want)
		}
	}
}

func TestReadUnitHoldsTheSiteLock(t *testing.T) {
	s, rec := observed(t)
	site, _, _ := s.Create()
	rec.take()

	inside := make(chan struct{})
	release := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ok, err := s.ReadUnit(SiteUnit(site.ViewID), func() error {
			close(inside)
			<-release
			return nil
		})
		if !ok || err != nil {
			t.Errorf("ReadUnit = %v, %v", ok, err)
		}
	}()
	<-inside
	done := make(chan error, 1)
	go func() { done <- s.SaveFile(site, "x.txt", strings.NewReader("1")) }()
	select {
	case <-done:
		t.Fatal("SaveFile returned while the unit was being read")
	case <-time.After(200 * time.Millisecond):
	}
	if got := rec.take(); len(got) != 0 {
		t.Errorf("the observer heard %v while the read held the lock", got)
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SaveFile never returned")
	}
	wg.Wait()
}

func TestReadUnitHearsNothingAndRefusesNonCore(t *testing.T) {
	s, rec := observed(t)
	site, _, _ := s.Create()
	rec.take()
	units := []string{SiteUnit(site.ViewID), SiteStatsUnit(site.ViewID), SiteGitUnit(site.ViewID), UnitZones, UnitReports, UnitSalts,
		UnitSecret, UnitAbuseRules, UnitBackupMark, IndexUnit("edit-index/" + site.EditID)}
	for _, u := range units {
		ran := false
		ok, err := s.ReadUnit(u, func() error { ran = true; return nil })
		if !ok || err != nil || !ran {
			t.Errorf("%s: ok=%v err=%v ran=%v", u, ok, err, ran)
		}
	}
	if got := rec.take(); len(got) != 0 {
		t.Errorf("the observer heard %v", got)
	}
	ran := false
	ok, err := s.ReadUnit("account/x", func() error { ran = true; return nil })
	if ok || err != nil || ran {
		t.Errorf("non-core unit: ok=%v err=%v ran=%v", ok, err, ran)
	}
	want := errors.New("boom")
	if ok, err := s.ReadUnit(UnitZones, func() error { return want }); !ok || err != want {
		t.Errorf("fn's error: %v %v", ok, err)
	}
}

// What a unit lists is held in memory whole, so it has a bound: paths and the
// targets of links count, and a folder of many names is not read to its end.
func TestWalkUnitIsBounded(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	deep := filepath.Join(site.FilesDir(), strings.Repeat("d", 100), strings.Repeat("e", 100))
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range 40 {
		if err := os.WriteFile(filepath.Join(deep, strconv.Itoa(i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	root, unit := openDataRoot(t, s.Root()), SiteUnit(site.ViewID)
	m, err := WalkUnitWithin(root, unit, unitRoots(t, unit), nil, 40*(200+fsx.EntryCost)+4000)
	if err != nil || len(m.Entries) < 43 {
		t.Fatalf("a unit within its bound: %d entries, %v", len(m.Entries), err)
	}
	if m, err := WalkUnitWithin(root, unit, unitRoots(t, unit), nil, 40*200); !errors.Is(err, fsx.ErrTooLarge) || len(m.Entries) != 0 {
		t.Fatalf("a unit past its bound: %d entries, %v", len(m.Entries), err)
	}
	if runtime.GOOS == "windows" {
		return
	}
	os.RemoveAll(filepath.Join(site.FilesDir(), strings.Repeat("d", 100)))
	if err := os.Symlink(strings.Repeat("t", 3000), filepath.Join(site.FilesDir(), "link")); err != nil {
		t.Fatal(err)
	}
	if _, err := WalkUnitWithin(root, unit, unitRoots(t, unit), nil, 2500); !errors.Is(err, fsx.ErrTooLarge) {
		t.Fatalf("a link's target does not count: %v", err)
	}
}
