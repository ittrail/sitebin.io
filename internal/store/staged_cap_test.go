package store

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// stage opens rel for a truncating write and writes n bytes, uncommitted.
func stage(t *testing.T, s *Store, site *Site, rel string, n int) *StagedFile {
	t.Helper()
	f, err := s.OpenStaged(site, filepath.FromSlash(rel), os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(strings.Repeat("x", n)); err != nil {
		t.Fatal(err)
	}
	return f
}

// sizes says what the site's files are, each with its size.
func sizes(t *testing.T, s *Store, site *Site) string {
	t.Helper()
	files, err := s.ListFiles(site)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, f := range files {
		out = append(out, f.Path+":"+HumanBytes(f.Size))
	}
	return strings.Join(out, " ")
}

// A staged write is held to the site's cap when it is committed, by what the
// site holds then: writes that were open together, and each fitted alone, do
// not add up past the cap.
func TestStagedCommitCountsTheSite(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	if err := s.SaveFile(site, "old.txt", strings.NewReader(strings.Repeat("o", 5))); err != nil {
		t.Fatal(err)
	}
	capSite(t, s, site, 120)
	writeRepoFile(t, site, "objects/pack/pack-1.pack", 100)

	a, b := stage(t, s, site, "a.txt", 10), stage(t, s, site, "b.txt", 10)
	if err := a.Close(); err != nil {
		t.Fatalf("the first of two open writes, which fits: %v", err)
	}
	if err := b.Close(); !errors.Is(err, ErrTooLarge) || errors.Is(err, ErrAccountFull) {
		t.Errorf("the second, which no longer does: %v, want ErrTooLarge", err)
	}
	if got := sizes(t, s, site); got != "a.txt:10 B old.txt:5 B" {
		t.Errorf("the site holds %q", got)
	}
	// What a write replaces is free again, whatever else is still open.
	c, d := stage(t, s, site, "a.txt", 12), stage(t, s, site, "old.txt", 8)
	if err := c.Close(); err != nil {
		t.Errorf("a file replaced by one that fits: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Errorf("another, up to the cap: %v", err)
	}
	if got := sizes(t, s, site); got != "a.txt:12 B old.txt:8 B" {
		t.Errorf("the site holds %q", got)
	}
	// An append counts with what the file held before.
	f, err := s.OpenStaged(site, "a.txt", os.O_WRONLY|os.O_APPEND, 0o644, false)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("x")
	if err := f.Close(); !errors.Is(err, ErrTooLarge) {
		t.Errorf("an append past the cap: %v, want ErrTooLarge", err)
	}
	if u, err := s.SiteUsage(site); err != nil || u.Bytes() != 120 || u.Files != 2 {
		t.Errorf("usage = %+v %v, want the cap's 120 bytes and nothing left over", u, err)
	}
}

func TestStagedCommitCountsTheFiles(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	if err := s.SaveFile(site, "old.txt", strings.NewReader("o")); err != nil {
		t.Fatal(err)
	}
	if err := s.Update(site, func(m *Meta) error { m.QuotaFiles = 2; return nil }); err != nil {
		t.Fatal(err)
	}
	a, b, over := stage(t, s, site, "a.txt", 1), stage(t, s, site, "b.txt", 1), stage(t, s, site, "old.txt", 2)
	if err := a.Close(); err != nil {
		t.Errorf("the last file the cap allows: %v", err)
	}
	if err := b.Close(); !errors.Is(err, ErrTooManyFiles) {
		t.Errorf("one more: %v, want ErrTooManyFiles", err)
	}
	if err := over.Close(); err != nil {
		t.Errorf("a file replaced at the cap: %v", err)
	}
	if got := sizes(t, s, site); got != "a.txt:1 B old.txt:2 B" {
		t.Errorf("the site holds %q", got)
	}
}

// The caps are the ones meta.json holds at the commit, and the account's room
// what the owner's other sites leave then.
func TestStagedCommitCountsTheAccount(t *testing.T) {
	s := newTestStore(t)
	a1 := acctSite(t, s, "acct-a", 200, 0)
	a2 := acctSite(t, s, "acct-a", 200, 100)
	f, g := stage(t, s, a1, "a.bin", 60), stage(t, s, a2, "b.bin", 60)
	if err := f.Close(); err != nil {
		t.Fatalf("within the account's room: %v", err)
	}
	if err := g.Close(); !errors.Is(err, ErrAccountFull) {
		t.Errorf("past it: %v, want ErrAccountFull", err)
	}
	if _, others := s.AccountUsage(a2); others != 60 {
		t.Errorf("the write was not noted: others %d, want 60", others)
	}
	if _, others := s.AccountUsage(a1); others != 100 {
		t.Errorf("the refused write was noted: others %d, want 100", others)
	}

	h := stage(t, s, a1, "c.bin", 10)
	stale := *a1
	if err := s.Update(&stale, func(m *Meta) error { m.QuotaBytes = 65; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); !errors.Is(err, ErrTooLarge) {
		t.Errorf("past a cap that shrank meanwhile: %v, want ErrTooLarge", err)
	}
}

// toViewer switches the site to the File viewer and moves its files, as the
// viewer does, through another handle than the test's.
func toViewer(t *testing.T, s *Store, site *Site) {
	t.Helper()
	now := reload(t, s, site)
	if err := s.Update(now, func(m *Meta) error { m.Mode = ModeViewer; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(now.ContentDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(now.FilesDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != rawDirName {
			if err := os.Rename(filepath.Join(now.FilesDir(), e.Name()), filepath.Join(now.ContentDir(), e.Name())); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// The mode says where a site's files lie. A write that began before a switch
// goes where they are when it is committed, and counts with what is there.
func TestAWriteFollowsTheMode(t *testing.T) {
	for name, write := range map[string]func(s *Store, site *Site, rel, body string) error{
		"a file": func(s *Store, site *Site, rel, body string) error {
			return s.SaveFile(site, rel, strings.NewReader(body))
		},
		"a ZIP": func(s *Store, site *Site, rel, body string) error {
			b := makeZip(t, map[string]string{rel: body}, false)
			return s.ExtractZip(site, bytes.NewReader(b), int64(len(b)))
		},
	} {
		s := newTestStore(t)
		site, _, _ := s.Create()
		if err := s.SaveFile(site, "old.txt", strings.NewReader(strings.Repeat("o", 60))); err != nil {
			t.Fatal(err)
		}
		capSite(t, s, site, 100)
		toViewer(t, s, site)
		stale := func() *Site { h := *site; return &h }
		if err := write(s, stale(), "a.txt", strings.Repeat("a", 41)); !errors.Is(err, ErrTooLarge) {
			t.Errorf("%s past what the files leave: %v, want ErrTooLarge", name, err)
		}
		if err := write(s, stale(), "a.txt", strings.Repeat("a", 40)); err != nil {
			t.Errorf("%s that fits: %v", name, err)
		}
		if err := s.RenameChecked(stale(), "a.txt", "b.txt", false); err != nil {
			t.Errorf("a rename: %v", err)
		}
		if got := sizes(t, s, reload(t, s, site)); got != "b.txt:40 B old.txt:60 B" {
			t.Errorf("%s: the site holds %q", name, got)
		}
		if err := s.DeleteFile(stale(), "b.txt"); err != nil {
			t.Errorf("a delete: %v", err)
		}
		if entries, _ := os.ReadDir(site.FilesDir()); len(entries) != 1 {
			t.Errorf("%s: files/ holds %v, want _raw alone", name, entries)
		}
	}

	s := newTestStore(t)
	site, _, _ := s.Create()
	capSite(t, s, site, 100)
	var open []*StagedFile
	for _, rel := range []string{"a.txt", "b.txt", "c.txt"} {
		open = append(open, stage(t, s, site, rel, 90))
	}
	toViewer(t, s, site)
	in := 0
	for _, f := range open {
		if err := f.Close(); err == nil {
			in++
		} else if !errors.Is(err, ErrTooLarge) {
			t.Errorf("an upload past the cap: %v, want ErrTooLarge", err)
		}
	}
	if got := sizes(t, s, reload(t, s, site)); in != 1 || got != "a.txt:90 B" {
		t.Errorf("%d uploads went in, the site holds %q", in, got)
	}
	if entries, _ := os.ReadDir(site.FilesDir()); len(entries) != 1 {
		t.Errorf("files/ holds %v, want _raw alone", entries)
	}
	assertNoTemp(t, site)
}

// An upload does not bring back the folder of a site that was deleted.
func TestAnUploadEndsWithItsSite(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	f := stage(t, s, site, "a.txt", 1)
	if err := s.Delete(reload(t, s, site)); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); !errors.Is(err, ErrNotFound) {
		t.Errorf("Close = %v, want ErrNotFound", err)
	}
	if _, err := os.Stat(site.Dir()); !os.IsNotExist(err) {
		t.Errorf("the site's folder is there again: %v", err)
	}
	assertNoTemp(t, site)
}
