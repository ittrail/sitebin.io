package store

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/ittrail/sitebin.io/internal/auth"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := New(t.TempDir(), "sitebin.example", 1<<20, 100)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// Domains attach without DNS proof here; the verification tests install
	// their own verifier.
	s.SetDomainVerifier(TrustingVerifier{}, "sitebin.example")
	return s
}

func TestCreate(t *testing.T) {
	s := newTestStore(t)
	site, pw, err := s.Create()
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if site.ViewID == "" || site.EditID == "" || pw == "" {
		t.Fatal("missing identifiers")
	}
	if site.ViewID == site.EditID {
		t.Error("view and edit ids must differ")
	}
	if site.Meta.Mode != ModeWebserver {
		t.Errorf("default mode = %q", site.Meta.Mode)
	}
	if site.Meta.EntryFile != "index.html" {
		t.Errorf("entry file = %q", site.Meta.EntryFile)
	}
	if !auth.VerifyPassword(site.Meta.EditPasswordHash, pw) {
		t.Error("edit password hash does not verify")
	}
	if site.Meta.EditPasswordHash == pw {
		t.Error("plaintext stored")
	}
	if fi, err := os.Stat(site.FilesDir()); err != nil || !fi.IsDir() {
		t.Errorf("files dir missing: %v", err)
	}
	// created_at set, custom_domains serializes as [] not null
	if site.Meta.CreatedAt.IsZero() || site.Meta.CustomDomains == nil {
		t.Error("meta defaults incomplete")
	}
}

func TestLookups(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()

	got, err := s.ByViewID(site.ViewID)
	if err != nil || got.EditID != site.EditID {
		t.Fatalf("ByViewID: %v", err)
	}
	got, err = s.ByEditID(site.EditID)
	if err != nil || got.ViewID != site.ViewID {
		t.Fatalf("ByEditID: %v", err)
	}
	if _, err := s.ByViewID("zzzzzzzzzzzzzzzzzzzzzzzzzz"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing view id: %v", err)
	}
	if _, err := s.ByEditID("../../../../etc/passwd"); !errors.Is(err, ErrNotFound) {
		t.Errorf("invalid edit id must be ErrNotFound, got %v", err)
	}
	if _, err := s.ByDomain("nope.example.org"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing domain: %v", err)
	}
}

func TestCleanRelPath(t *testing.T) {
	ok := map[string]string{
		"a.txt":        "a.txt",
		"dir/a.txt":    "dir/a.txt",
		"./a.txt":      "a.txt",
		"a/./b":        "a/b",
		"a/../b.txt":   "b.txt",
		"deep/x/y/z":   "deep/x/y/z",
		"_rawish/file": "_rawish/file",
	}
	for in, want := range ok {
		got, err := CleanRelPath(in)
		if err != nil || got != want {
			t.Errorf("CleanRelPath(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	bad := []string{
		"", ".", "..", "../x", "a/../../x", "/abs", "//x",
		`C:\x`, `a\b`, "_raw/x", "_RAW/x", "_sitebin/x", "_sitebin",
		"meta.json", "META.JSON", "a\x00b", "a\nb",
		strings.Repeat("x", 300),
	}
	for _, in := range bad {
		if got, err := CleanRelPath(in); err == nil {
			t.Errorf("CleanRelPath(%q) = %q; want error", in, got)
		}
	}
	// nested reserved names are fine (only top level is reserved)
	if _, err := CleanRelPath("docs/meta.json"); err != nil {
		t.Errorf("nested meta.json should be allowed: %v", err)
	}
}

func TestSaveListDelete(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()

	if err := s.SaveFile(site, "index.html", strings.NewReader("<h1>hi</h1>")); err != nil {
		t.Fatalf("SaveFile: %v", err)
	}
	if err := s.SaveFile(site, "css/style.css", strings.NewReader("body{}")); err != nil {
		t.Fatalf("SaveFile nested: %v", err)
	}
	files, err := s.ListFiles(site)
	if err != nil || len(files) != 2 {
		t.Fatalf("ListFiles = %v, %v", files, err)
	}
	if files[0].Path != "css/style.css" && files[1].Path != "css/style.css" {
		t.Errorf("nested path missing: %+v", files)
	}
	// overwrite shrinks, doesn't double-count
	if err := s.SaveFile(site, "index.html", strings.NewReader("x")); err != nil {
		t.Fatalf("overwrite: %v", err)
	}
	b, _ := os.ReadFile(filepath.Join(site.FilesDir(), "index.html"))
	if string(b) != "x" {
		t.Errorf("overwrite content = %q", b)
	}
	if err := s.DeleteFile(site, "css/style.css"); err != nil {
		t.Fatalf("DeleteFile: %v", err)
	}
	if _, err := os.Stat(filepath.Join(site.FilesDir(), "css")); !os.IsNotExist(err) {
		t.Error("empty parent dir not pruned")
	}
	if err := s.DeleteFile(site, "../meta.json"); err == nil {
		t.Error("traversal delete allowed")
	}
}

func TestLimits(t *testing.T) {
	s, err := New(t.TempDir(), "sitebin.example", 100, 2)
	if err != nil {
		t.Fatal(err)
	}
	site, _, _ := s.Create()
	if err := s.SaveFile(site, "a", strings.NewReader(strings.Repeat("x", 60))); err != nil {
		t.Fatalf("first: %v", err)
	}
	if err := s.SaveFile(site, "b", strings.NewReader(strings.Repeat("x", 60))); !errors.Is(err, ErrTooLarge) {
		t.Errorf("byte cap: %v", err)
	}
	if err := s.SaveFile(site, "b", strings.NewReader("ok")); err != nil {
		t.Fatalf("second small: %v", err)
	}
	if err := s.SaveFile(site, "c", strings.NewReader("x")); !errors.Is(err, ErrTooManyFiles) {
		t.Errorf("file cap: %v", err)
	}
}

func makeZip(t *testing.T, entries map[string]string, withSymlink bool) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for name, content := range entries {
		f, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if withSymlink {
		h := &zip.FileHeader{Name: "evil-link"}
		h.SetMode(os.ModeSymlink | 0o777)
		f, err := w.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte("/etc/passwd")); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestExtractZip(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	data := makeZip(t, map[string]string{
		"index.html":     "<html></html>",
		"assets/app.js":  "console.log(1)",
		"assets/app.css": "body{}",
	}, false)
	if err := s.ExtractZip(site, bytes.NewReader(data), int64(len(data))); err != nil {
		t.Fatalf("ExtractZip: %v", err)
	}
	files, _ := s.ListFiles(site)
	if len(files) != 3 {
		t.Fatalf("extracted %d files: %+v", len(files), files)
	}
	b, _ := os.ReadFile(filepath.Join(site.FilesDir(), "assets", "app.js"))
	if string(b) != "console.log(1)" {
		t.Errorf("content = %q", b)
	}
}

func TestExtractZipRejectsSymlink(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	data := makeZip(t, map[string]string{"ok.txt": "fine"}, true)
	if err := s.ExtractZip(site, bytes.NewReader(data), int64(len(data))); err == nil {
		t.Fatal("zip with symlink entry accepted")
	}
}

func TestExtractZipTraversal(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	data := makeZip(t, map[string]string{"../escape.txt": "boom"}, false)
	if err := s.ExtractZip(site, bytes.NewReader(data), int64(len(data))); err == nil {
		t.Fatal("zip traversal accepted")
	}
	if _, err := os.Stat(filepath.Join(site.Dir(), "escape.txt")); !os.IsNotExist(err) {
		t.Fatal("file escaped files/ root")
	}
}

func TestPerSiteQuotaOverridesGlobal(t *testing.T) {
	// Global caps are generous; the per-site stamped quota is stricter.
	s, _ := New(t.TempDir(), "sitebin.example", 1<<20, 1000)
	site, _, _ := s.Create()
	if err := s.Update(site, func(m *Meta) error {
		m.QuotaBytes = 50
		m.QuotaFiles = 2
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := s.EffMaxBytes(site); got != 50 {
		t.Errorf("EffMaxBytes = %d, want 50", got)
	}
	if err := s.SaveFile(site, "a", strings.NewReader(strings.Repeat("x", 60))); !errors.Is(err, ErrTooLarge) {
		t.Errorf("per-site byte cap: %v", err)
	}
	if err := s.SaveFile(site, "a", strings.NewReader("ok")); err != nil {
		t.Fatalf("within cap: %v", err)
	}
	if err := s.SaveFile(site, "b", strings.NewReader("ok")); err != nil {
		t.Fatalf("second file: %v", err)
	}
	if err := s.SaveFile(site, "c", strings.NewReader("x")); !errors.Is(err, ErrTooManyFiles) {
		t.Errorf("per-site file cap: %v", err)
	}
}

func TestPerSiteDomainCap(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	zero := 0
	if err := s.Update(site, func(m *Meta) error { m.QuotaDomains = &zero; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := s.AddDomain(site, "nope.example.org"); !errors.Is(err, ErrTooManyDomain) {
		t.Errorf("zero-domain tier should reject: %v", err)
	}
	one := 1
	if err := s.Update(site, func(m *Meta) error { m.QuotaDomains = &one; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := s.AddDomain(site, "ok.example.org"); err != nil {
		t.Fatalf("first domain within cap: %v", err)
	}
	if err := s.AddDomain(site, "two.example.org"); !errors.Is(err, ErrTooManyDomain) {
		t.Errorf("second domain over cap: %v", err)
	}
}

func TestExtractZipBudget(t *testing.T) {
	s, _ := New(t.TempDir(), "sitebin.example", 50, 100)
	site, _, _ := s.Create()
	data := makeZip(t, map[string]string{"big.txt": strings.Repeat("A", 500)}, false)
	if err := s.ExtractZip(site, bytes.NewReader(data), int64(len(data))); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("zip bomb not stopped: %v", err)
	}
}

func TestDomains(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()

	if err := s.AddDomain(site, "Client.Example.ORG"); err != nil {
		t.Fatalf("AddDomain: %v", err)
	}
	if got := site.Meta.CustomDomains; len(got) != 1 || got[0] != "client.example.org" {
		t.Errorf("domains = %v", got)
	}
	if got, err := s.ByDomain("client.example.org"); err != nil || got.ViewID != site.ViewID {
		t.Fatalf("ByDomain: %v", err)
	}
	for _, bad := range []string{
		"", "no-dot", "-bad.example.org", "bad-.example.org", "ex ample.org",
		"sitebin.example", "sub.sitebin.example", "a..b.org", "x.y!z.org",
		strings.Repeat("a", 64) + ".org",
	} {
		if err := s.AddDomain(site, bad); err == nil {
			t.Errorf("AddDomain(%q) accepted", bad)
		}
	}
	other, _, _ := s.Create()
	if err := s.AddDomain(other, "client.example.org"); !errors.Is(err, ErrDomainTaken) {
		t.Errorf("duplicate domain: %v", err)
	}
	// per-site domain cap
	capSite, _, _ := s.Create()
	for i := 0; i < maxDomainsPerSite; i++ {
		if err := s.AddDomain(capSite, fmt.Sprintf("cap%d.example.net", i)); err != nil {
			t.Fatalf("AddDomain %d: %v", i, err)
		}
	}
	if err := s.AddDomain(capSite, "one-too-many.example.net"); !errors.Is(err, ErrTooManyDomain) {
		t.Errorf("domain cap not enforced: %v", err)
	}

	if err := s.RemoveDomain(site, "client.example.org"); err != nil {
		t.Fatalf("RemoveDomain: %v", err)
	}
	if _, err := s.ByDomain("client.example.org"); !errors.Is(err, ErrNotFound) {
		t.Errorf("domain still resolves after removal: %v", err)
	}
	if len(site.Meta.CustomDomains) != 0 {
		t.Errorf("meta still lists domain: %v", site.Meta.CustomDomains)
	}
}

func TestDeleteSite(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	if err := s.AddDomain(site, "gone.example.org"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(site); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := os.Stat(site.Dir()); !os.IsNotExist(err) {
		t.Error("site dir survives delete")
	}
	if _, err := s.ByEditID(site.EditID); !errors.Is(err, ErrNotFound) {
		t.Errorf("edit index survives delete: %v", err)
	}
	if _, err := s.ByDomain("gone.example.org"); !errors.Is(err, ErrNotFound) {
		t.Errorf("domain index survives delete: %v", err)
	}
}

func TestContentDirFollowsMode(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	if site.ContentDir() != site.FilesDir() {
		t.Error("webserver mode should serve files/ directly")
	}
	if err := s.Update(site, func(m *Meta) error { m.Mode = ModeViewer; return nil }); err != nil {
		t.Fatal(err)
	}
	if site.ContentDir() != filepath.Join(site.FilesDir(), "_raw") {
		t.Error("viewer mode content dir should be files/_raw")
	}
}

func TestUpdateConcurrent(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	// Each writer works on its own handle, as HTTP handlers would, and every
	// handle is loaded before the first write: all of them hold the same stale
	// meta, so only Update's re-read under the site lock keeps one write from
	// undoing another.
	//
	// The lookups run before the writers on purpose. A lookup reads meta.json
	// without the site lock, and on Windows a read that overlaps a rename onto
	// that file fails one of the two: the rename with "access denied", the
	// read with a sharing violation. Update returns that error, and the
	// domain count comes up short by exactly the calls that failed. Linux
	// renames atomically. That is the file system, not the lock this test is
	// about.
	const writers = 50
	handles := make([]*Site, writers)
	for i := range handles {
		h, err := s.ByViewID(site.ViewID)
		if err != nil {
			t.Fatalf("lookup: %v", err)
		}
		handles[i] = h
	}
	var wg sync.WaitGroup
	for i, h := range handles {
		wg.Add(1)
		go func(n int, h *Site) {
			defer wg.Done()
			err := s.Update(h, func(m *Meta) error {
				m.CustomDomains = append(m.CustomDomains, fmt.Sprintf("d%d.example.org", n))
				return nil
			})
			if err != nil {
				t.Errorf("update: %v", err)
			}
		}(i, h)
	}
	wg.Wait()
	got, _ := s.ByViewID(site.ViewID)
	if len(got.Meta.CustomDomains) != writers {
		t.Errorf("lost updates: %d/%d domains", len(got.Meta.CustomDomains), writers)
	}
	if got.Meta.UpdatedAt.Before(got.Meta.CreatedAt) {
		t.Error("updated_at not bumped")
	}
}

// A zip is bounded up front and accounted with a running counter, not a
// full walk of the site per entry. Before this a 1 MB archive of 5,000
// entries decompressing to 100 MB each meant 500 GB of zeros through the
// budget check and 5,000 directory walks, all inside the site lock.
func TestExtractZipRefusesMoreEntriesThanTheFileCap(t *testing.T) {
	s, _ := New(t.TempDir(), "sitebin.example", 1<<20, 3)
	s.SetDomainVerifier(TrustingVerifier{}, "sitebin.example")
	site, _, _ := s.Create()
	entries := map[string]string{}
	for i := 0; i < 4; i++ {
		entries[fmt.Sprintf("f%d.txt", i)] = "x"
	}
	data := makeZip(t, entries, false)
	if err := s.ExtractZip(site, bytes.NewReader(data), int64(len(data))); !errors.Is(err, ErrTooManyFiles) {
		t.Fatalf("four entries against a cap of three = %v, want ErrTooManyFiles", err)
	}
	files, _ := s.ListFiles(site)
	if len(files) != 0 {
		t.Errorf("entries were written before the refusal: %v", files)
	}
}

func TestExtractZipRefusesDuplicateEntries(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for i := 0; i < 2; i++ {
		f, _ := w.Create("same.txt")
		f.Write([]byte("x"))
	}
	w.Close()
	if err := s.ExtractZip(site, bytes.NewReader(buf.Bytes()), int64(buf.Len())); !errors.Is(err, ErrBadPath) {
		t.Fatalf("duplicate entry names = %v, want ErrBadPath", err)
	}
}

// The byte budget is enforced ACROSS entries: many small-looking entries that
// together exceed the cap are stopped, and by the counter, not by re-walking.
func TestExtractZipBudgetAcrossEntries(t *testing.T) {
	s, _ := New(t.TempDir(), "sitebin.example", 1000, 100)
	s.SetDomainVerifier(TrustingVerifier{}, "sitebin.example")
	site, _, _ := s.Create()
	entries := map[string]string{}
	for i := 0; i < 5; i++ {
		entries[fmt.Sprintf("part%d.bin", i)] = strings.Repeat("A", 300) // 1500 total > 1000
	}
	data := makeZip(t, entries, false)
	if err := s.ExtractZip(site, bytes.NewReader(data), int64(len(data))); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("1500 bytes across entries against a 1000-byte cap = %v, want ErrTooLarge", err)
	}
}

// The marker of a single-page app is gone when RemoveSPAMarker says so, and a
// file of the site's own named like the viewer's folder hinders nothing.
func TestRemoveSPAMarkerSaysWhatItCannotRemove(t *testing.T) {
	s := newTestStore(t)
	site, _, err := s.Create()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(site.FilesDir(), rawDirName), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveSPAMarker(site); err != nil {
		t.Errorf("without a marker: %v", err)
	}
	if err := s.WriteSPAMarker(site); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(site.FilesDir(), SPAMarker)
	if err := s.RemoveSPAMarker(site); err != nil {
		t.Error(err)
	}
	if _, err := os.Lstat(marker); !os.IsNotExist(err) {
		t.Errorf("the marker is still there: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(marker, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveSPAMarker(site); err == nil {
		t.Error("a marker that stays was reported removed")
	}
}

// A file on its way into a site is named by its own path, from its first byte
// until it is whole, and only for its site. A replacement is none.
func TestArrivingNamesTheFileOnItsWay(t *testing.T) {
	s := newTestStore(t)
	site, _, err := s.Create()
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := s.Create()
	if err != nil {
		t.Fatal(err)
	}
	rep, err := s.BeginReplace(site)
	if err != nil {
		t.Fatal(err)
	}
	defer rep.Abort()
	want := func(when, rel string) {
		t.Helper()
		if got, ok := s.Arriving(site.ViewID); got != rel || ok != (rel != "") {
			t.Errorf("%s: Arriving = %q %v, want %q", when, got, ok, rel)
		}
	}
	if err := s.SaveFile(site, "docs/index.html", strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
	want("before", "")
	f, err := s.OpenStaged(site, "docs/film.mp4", os.O_CREATE|os.O_WRONLY, 0o644, false)
	if err != nil {
		t.Fatal(err)
	}
	want("open", "docs/film.mp4")
	if rel, ok := s.Arriving(other.ViewID); ok {
		t.Errorf("another site's file %q", rel)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	want("closed", "")
}

// folderZip is an archive that lists n folders.
func folderZip(t *testing.T, n int, comment string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for i := range n {
		if _, err := w.CreateHeader(&zip.FileHeader{Name: strconv.Itoa(i) + "/", Comment: comment}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// Every entry of an archive's directory costs memory, a folder's like a
// file's: the directory is bounded while it is read.
func TestExtractZipBoundsTheDirectory(t *testing.T) {
	s, _ := New(t.TempDir(), "sitebin.example", 1<<30, 10)
	site, _, _ := s.Create()
	for _, c := range []struct {
		folders int
		ok      bool
	}{{1000, true}, {1020, true}, {1021, false}, {70_000, false}} {
		data := folderZip(t, c.folders, "")
		err := s.ExtractZip(site, bytes.NewReader(data), int64(len(data)))
		if c.ok && err != nil || !c.ok && !errors.Is(err, ErrTooManyFiles) {
			t.Errorf("%d folders against a cap of 10 files = %v", c.folders, err)
		}
	}
	// Without a file cap the bound is fixed, and long comments count too.
	if _, err := zipEntries(bytes.NewReader(nil), 0, math.MaxInt); err == nil {
		t.Error("an empty archive was read")
	}
	data := folderZip(t, 1100, strings.Repeat("c", 65_000))
	if _, err := zipEntries(bytes.NewReader(data), int64(len(data)), math.MaxInt); !errors.Is(err, ErrTooManyFiles) {
		t.Errorf("a directory of 70 MB = %v", err)
	}
}

// What the directory's reader counts does not depend on where the reads fall.
func TestDirReaderCountsAcrossReads(t *testing.T) {
	data := folderZip(t, 50, "")
	for _, step := range []int{1, 2, 3, 4, 5, 7, 46, 47, 4096} {
		d := &dirReader{r: bytes.NewReader(data), limit: 1000}
		for off := 0; off < len(data); off += step {
			if _, err := d.ReadAt(make([]byte, step), int64(off)); err != nil && err != io.EOF {
				t.Fatal(err)
			}
		}
		if d.entries != 50 {
			t.Errorf("read %d bytes at a time: %d entries, want 50", step, d.entries)
		}
	}
}
