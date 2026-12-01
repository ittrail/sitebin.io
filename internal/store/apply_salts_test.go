package store_test

// An external test: internal/analytics imports the store, so a test that
// judges salts with analytics' own rule cannot live in package store.

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/analytics"
	"github.com/ittrail/sitebin.io/internal/store"
)

func TestApplierNeverWritesExpiredSalt(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	opts := store.ApplierOptions{
		StagingRel: "cluster/node/staging",
		Deny:       []string{"cluster/node"},
		Expired:    func(rel string) bool { return analytics.SaltPathExpired(rel, now) },
	}
	a, err := store.OpenApplier(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	salt := func(days int) string { return analytics.SaltsDir + "/" + now.AddDate(0, 0, days).Format("2006-01-02") }
	abs := func(rel string) string { return filepath.Join(dir, filepath.FromSlash(rel)) }
	exists := func(rel string) bool { _, err := os.Lstat(abs(rel)); return err == nil }
	roots, _ := store.CoreUnitRoots(store.UnitSalts)
	saltsDir := store.Entry{Path: analytics.SaltsDir, Type: store.EntryDir, Mode: 0o700}
	stage := func(st *store.Staged, rel string) store.Entry {
		t.Helper()
		w, err := st.File(rel)
		if err != nil {
			t.Fatal(err)
		}
		w.Write(make([]byte, 32))
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return store.Entry{Path: rel, Type: store.EntryFile, Size: 32, Mtime: now.UnixNano(), Mode: 0o600}
	}

	// A plan from a writer whose clock is behind: today's salt and one three
	// days old, which is also still here locally.
	today, old := salt(0), salt(-3)
	if err := os.MkdirAll(abs(analytics.SaltsDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs(old), make([]byte, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := a.Stage(store.UnitSalts, roots)
	if err != nil {
		t.Fatal(err)
	}
	p := store.Plan{Unit: store.UnitSalts, Entries: []store.Entry{saltsDir, stage(st, today), stage(st, old)}}
	if err := st.Commit(p, nil); err != nil {
		t.Fatal(err)
	}
	if !exists(today) {
		t.Error("today's salt was not written")
	}
	if exists(old) {
		t.Error("the expired salt is there")
	}

	// A plan committed while yesterday's salt was still valid, crashed, and
	// resumed a day later, when it no longer is.
	yesterday := salt(-1)
	st, err = a.Stage(store.UnitSalts, roots)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(abs(today))
	if err != nil {
		t.Fatal(err)
	}
	local := store.Entry{Path: today, Type: store.EntryFile, Size: fi.Size(), Mtime: fi.ModTime().UnixNano(), Mode: uint32(fi.Mode().Perm())}
	crash := errors.New("crash")
	p = store.Plan{Unit: store.UnitSalts, Entries: []store.Entry{saltsDir, local, stage(st, yesterday)}}
	if err := st.Commit(p, func(step string) error {
		if step == "plan" {
			return crash
		}
		return nil
	}); !errors.Is(err, crash) {
		t.Fatalf("Commit = %v", err)
	}
	plans, _ := filepath.Glob(filepath.Join(dir, "cluster", "node", "staging", "*", "plan.json"))
	if len(plans) != 1 {
		t.Fatalf("plans = %v", plans)
	}
	if b, _ := os.ReadFile(plans[0]); !strings.Contains(string(b), yesterday) {
		t.Fatal("the plan does not hold yesterday's salt")
	}

	now = now.AddDate(0, 0, 1)
	units, err := a.Resume()
	if err != nil || !slices.Equal(units, []string{store.UnitSalts}) {
		t.Fatalf("Resume = %v, %v", units, err)
	}
	if exists(yesterday) {
		t.Error("Resume wrote a salt that had expired by then")
	}
	if !exists(today) {
		t.Error("Resume lost the salt that is still valid")
	}
}
