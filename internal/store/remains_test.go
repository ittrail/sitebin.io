package store

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// duringRemoval calls fn before each thing a delete removes from a site's
// folder, with its path.
func duringRemoval(t *testing.T, fn func(path string)) {
	t.Helper()
	removing = fn
	t.Cleanup(func() { removing = nil })
}

// captureLog is what the test logs from here on.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var b bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&b, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &b
}

// A delete that is cut off at any point leaves a site the store knows, which
// is deleted: it is marked before its first file goes, and meta.json goes
// last.
func TestADeleteMarksTheSiteBeforeItsFilesGo(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	write(t, site, "index.html", "x")
	if err := s.AddDomain(site, "www.example.com"); err != nil {
		t.Fatal(err)
	}
	var gone []string
	duringRemoval(t, func(p string) {
		gone = append(gone, filepath.Base(p))
		got, err := s.ByViewID(site.ViewID)
		if err != nil || !got.Meta.Deleting() || !got.Meta.IsLocked() || got.Meta.Held() {
			t.Errorf("before %s goes the site is %+v, %v", p, got, err)
		}
		if _, err := s.ByDomain("www.example.com"); !errors.Is(err, ErrNotFound) {
			t.Errorf("before %s goes the domain still leads to the site: %v", p, err)
		}
	})
	if err := s.Delete(site); err != nil {
		t.Fatal(err)
	}
	if strings.Join(gone, " ") != "files" {
		t.Errorf("removed %v beside meta.json, want files alone", gone)
	}
	if _, err := s.ByViewID(site.ViewID); !errors.Is(err, ErrNotFound) {
		t.Errorf("the site is still known: %v", err)
	}
	if _, err := os.Lstat(site.Dir()); !os.IsNotExist(err) {
		t.Errorf("the folder is still there: %v", err)
	}
}

// notWhole deletes the site while something new comes into its folder, so the
// store still knows it, as deleted.
func notWhole(t *testing.T, s *Store, site *Site) {
	t.Helper()
	removing = func(string) {
		if err := os.WriteFile(filepath.Join(site.Dir(), "late"), nil, 0o644); err != nil {
			t.Error(err)
		}
	}
	err := s.Delete(site)
	removing = nil
	if !errors.Is(err, ErrRemains) {
		t.Fatalf("Delete = %v, want ErrRemains", err)
	}
	if got, err := s.ByViewID(site.ViewID); err != nil || !got.Meta.Deleting() {
		t.Fatalf("the site is %+v, %v", got, err)
	}
}

// The settings of a site whose files cannot all be removed can stay on the disk
// for long, and go into every backup. So they say only what ends the delete,
// from before the first file goes: whose the site was, how it is found, and
// that it had containers. Add a new setting to the list only if it is that.
func TestADeletedSiteForgetsItsSettings(t *testing.T) {
	needed := []string{"ID", "EditID", "EditPasswordHash", "Mode", "OwnerAccountID", "Container", "Locked", "CreatedAt", "UpdatedAt"}
	s := newTestStore(t)
	site, _, _ := s.Create()
	m := Meta{}
	setNonZero(reflect.ValueOf(&m).Elem())
	m.ID, m.EditID, m.Mode, m.Locked = site.ViewID, site.EditID, ModeContainer, nil
	if err := writeMeta(site.dir, m); err != nil {
		t.Fatal(err)
	}
	look := func(when string) {
		got, err := readMeta(site.dir)
		if err != nil || !got.Deleting() {
			t.Errorf("%s the site is %+v, %v", when, got, err)
			return
		}
		v := reflect.ValueOf(got)
		for i := range v.NumField() {
			f, name := v.Field(i), v.Type().Field(i).Name
			empty := f.IsZero() || (f.Kind() == reflect.Slice || f.Kind() == reflect.Map) && f.Len() == 0
			if known := slices.Contains(needed, name); empty == known {
				t.Errorf("%s Meta.%s is %v", when, name, f)
			}
		}
		if got.ID != m.ID || got.EditID != m.EditID || got.EditPasswordHash != m.EditPasswordHash || got.Mode != m.Mode ||
			got.OwnerAccountID != m.OwnerAccountID || !got.CreatedAt.Equal(m.CreatedAt) {
			t.Errorf("%s the site is %+v", when, got)
		}
		if !reflect.DeepEqual(got.Container, &ContainerMeta{}) {
			t.Errorf("%s its project is %+v", when, got.Container)
		}
	}
	duringRemoval(t, func(string) {
		look("before its files go")
		if err := os.WriteFile(filepath.Join(site.Dir(), "late"), nil, 0o644); err != nil {
			t.Error(err)
		}
	})
	if err := s.Delete(site); !errors.Is(err, ErrRemains) {
		t.Fatalf("Delete = %v, want ErrRemains", err)
	}
	look("with something left")
}

// What comes into the folder while it is removed does not end as a folder
// nobody knows either.
func TestADeleteWithSomethingWrittenMeanwhile(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	duringRemoval(t, func(string) {
		if err := os.WriteFile(filepath.Join(site.Dir(), "late"), nil, 0o644); err != nil {
			t.Error(err)
		}
	})
	if err := s.Delete(site); !errors.Is(err, ErrRemains) || strings.Contains(err.Error(), "yet:") {
		t.Fatalf("Delete = %v, want ErrRemains without a folder's name", err)
	}
	if got, err := s.ByViewID(site.ViewID); err != nil || !got.Meta.Deleting() {
		t.Fatalf("the site is %+v, %v", got, err)
	}
	removing = nil
	if err := s.Delete(site); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(site.Dir()); !os.IsNotExist(err) {
		t.Errorf("the folder is still there: %v", err)
	}
}

// A site whose meta.json cannot be written, as on a full disk, is deleted all
// the same.
func TestADeleteThatCannotMarkTheSite(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	if err := os.MkdirAll(filepath.Join(site.Dir(), "meta.json.tmp", "in"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(site); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(site.Dir()); !os.IsNotExist(err) {
		t.Errorf("the folder is still there: %v", err)
	}
}

// A site whose delete could write nothing keeps its domains in meta.json. By
// the time of the next delete one of them may be another site's.
func TestADeleteTakesNoAddressOfAnotherSite(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	other, _, _ := s.Create()
	domains := []string{"www.example.com", "www.example.com/app"}
	for _, d := range domains {
		if err := s.AddDomain(site, d); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range domains {
		if err := os.Remove(s.addrLink(d)); err != nil {
			t.Fatal(err)
		}
		if err := s.AddDomain(other, d); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Delete(site); err != nil {
		t.Fatal(err)
	}
	for _, d := range domains {
		if got, err := s.ByDomain(d); err != nil || got.ViewID != other.ViewID {
			t.Errorf("%s = %v, want the site that has it now", d, err)
		}
	}
}

// A delete that stopped right after the mark, which names no address any
// more, frees them with the next try.
func TestADeleteFindsTheLinksItLeft(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	other, _, _ := s.Create()
	for _, d := range []string{"www.example.com", "www.example.com/app"} {
		if err := s.AddDomain(site, d); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.AddDomain(other, "www.example.org"); err != nil {
		t.Fatal(err)
	}
	if err := s.Update(site, func(m *Meta) error { markDeleted(m, reasonRemoving); return nil }); err != nil {
		t.Fatal(err)
	}
	// Something is in the way of the next try too.
	duringRemoval(t, func(string) {
		if err := os.WriteFile(filepath.Join(site.Dir(), "late"), nil, 0o644); err != nil {
			t.Error(err)
		}
	})
	if err := s.Delete(site); !errors.Is(err, ErrRemains) {
		t.Fatalf("Delete = %v", err)
	}
	for _, d := range []string{"www.example.com", "www.example.com/app"} {
		if err := s.AddDomain(other, d); err != nil {
			t.Errorf("%s is not free: %v", d, err)
		}
	}
	if got, err := s.ByDomain("www.example.org"); err != nil || got.ViewID != other.ViewID {
		t.Errorf("the other site's domain: %v", err)
	}
	if _, err := s.ByEditID(site.EditID); err != nil {
		t.Errorf("its owner cannot look it up: %v", err)
	}
}

// A site is never a leftover, whatever its meta.json holds, and neither is
// what is no folder of a site.
func TestASiteIsNoLeftover(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	damaged, _, _ := s.Create()
	if err := os.WriteFile(filepath.Join(damaged.Dir(), "meta.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(filepath.Dir(site.Dir()), "lost+found"), 0o755); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(72 * time.Hour)
	if found, err := s.Leftovers(later); err != nil || len(found) != 0 {
		t.Errorf("Leftovers = %+v, %v", found, err)
	}
	for _, id := range []string{site.ViewID, damaged.ViewID, "lost+found", "..", ""} {
		if err := s.ClearLeftover(id, later, true); err != nil {
			t.Errorf("ClearLeftover(%q) = %v", id, err)
		}
	}
	for _, d := range []string{site.Dir(), damaged.Dir(), filepath.Join(filepath.Dir(site.Dir()), "lost+found")} {
		if _, err := os.Lstat(d); err != nil {
			t.Errorf("%s is gone", d)
		}
	}
}

// An empty folder that an edit link still leads to has nothing to lose. Another
// site stays: without one the link would say that the sites are lost.
func TestAnEmptyFolderGoesWithTheLinkToIt(t *testing.T) {
	s := newTestStore(t)
	s.Create()
	site, _, _ := s.Create()
	if err := errors.Join(os.RemoveAll(site.FilesDir()), os.Remove(filepath.Join(site.Dir(), "meta.json"))); err != nil {
		t.Fatal(err)
	}
	if found, err := s.Leftovers(time.Now()); err != nil || len(found) != 1 || found[0].Sure || !found[0].Fresh {
		t.Errorf("Leftovers = %+v, %v; it may be a site that is just being made", found, err)
	}
	later := time.Now().Add(72 * time.Hour)
	if found, err := s.Leftovers(later); err != nil || len(found) != 1 || !found[0].Sure {
		t.Fatalf("Leftovers = %+v, %v", found, err)
	}
	if err := s.ClearLeftover(site.ViewID, later, false); err != nil {
		t.Fatal(err)
	}
	if n, err := s.PruneDanglingLinks(); err != nil || n != 1 || s.HasFolder(site.ViewID) {
		t.Errorf("PruneDanglingLinks = %d, %v; folder there: %v", n, err, s.HasFolder(site.ViewID))
	}
}

// A folder of a site with nothing in it but folders goes, once it is old: the
// server stopped between the two when it made or deleted the site.
func TestAnEmptyLeftoverGoes(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	if err := errors.Join(os.Remove(filepath.Join(site.Dir(), "meta.json")), os.Remove(filepath.Join(s.editIndexDir(), site.EditID))); err != nil {
		t.Fatal(err)
	}
	if found, err := s.Leftovers(time.Now()); err != nil || len(found) != 1 || found[0].Sure {
		t.Errorf("Leftovers = %+v, %v; it may be a site that is just being made", found, err)
	}
	later := time.Now().Add(72 * time.Hour)
	if found, err := s.Leftovers(later); err != nil || len(found) != 1 || !found[0].Sure {
		t.Errorf("Leftovers = %+v, %v", found, err)
	}
	if err := s.ClearLeftover(site.ViewID, later, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(site.Dir()); !os.IsNotExist(err) {
		t.Errorf("the folder is still there: %v", err)
	}
}
