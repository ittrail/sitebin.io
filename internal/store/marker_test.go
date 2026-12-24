package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/internal/abuse"
)

// Sitebin's own markers lie at the top of the content and are empty. Only
// those are left out of a site's usage, its listing and the scan: a file of
// the same name in a folder is a file of the site like any other.
func TestOnlySitebinsOwnMarkersAreLeftOut(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	if err := s.WriteSPAMarker(site); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTrusted(site, true); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveFile(site, "index.html", strings.NewReader("12345")); err != nil {
		t.Fatal(err)
	}
	if u, err := s.SiteUsage(site); err != nil || u.Bytes() != 5 || u.Files != 1 {
		t.Fatalf("with the markers alone: %+v %v, want 5 bytes in 1 file", u, err)
	}

	want := []string{"a/" + SPAMarker, "a/b/" + TrustedMarker, "index.html"}
	for _, rel := range want[:2] {
		if err := s.SaveFile(site, rel, strings.NewReader("0123456789")); err != nil {
			t.Fatalf("%s: %v", rel, err)
		}
	}
	if u, err := s.SiteUsage(site); err != nil || u.Bytes() != 25 || u.Files != 3 {
		t.Errorf("usage = %+v %v, want 25 bytes in 3 files", u, err)
	}
	files, err := s.ListFiles(site)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range files {
		got = append(got, f.Path)
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("listed %q, want %q", got, want)
	}

	capSite(t, s, site, 30)
	if err := s.SaveFile(site, "b/"+SPAMarker, strings.NewReader("0123456789")); !errors.Is(err, ErrTooLarge) {
		t.Errorf("a file past the site's cap: %v, want ErrTooLarge", err)
	}
}

// What a container writes over a marker is not Sitebin's empty file any more.
func TestAMarkerWithContentCounts(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	if err := os.WriteFile(filepath.Join(site.ContentDir(), SPAMarker), []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	if u, err := s.SiteUsage(site); err != nil || u.Bytes() != 10 {
		t.Errorf("usage = %+v %v, want the 10 bytes", u, err)
	}
}

// A scan of the whole site reads a file in a folder whatever its name is.
func TestScanReadsAFolderFileNamedLikeAMarker(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	if err := s.SaveFile(site, "a/"+SPAMarker, strings.NewReader(kit)); err != nil {
		t.Fatal(err)
	}
	s.SetScanner(abuse.NewLoader(""))
	res, _, err := s.ScanSite(site)
	if err != nil || len(res) != 1 || res[0].Path != "a/"+SPAMarker {
		t.Errorf("ScanSite = %+v %v, want the file", res, err)
	}
}
