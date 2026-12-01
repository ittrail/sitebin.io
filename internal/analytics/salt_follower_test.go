package analytics

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func saltPath(dir, d string) string { return filepath.Join(dir, "analytics", "salts", d) }

func plantSalt(t *testing.T, dir, d string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(saltPath(dir, d)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(saltPath(dir, d), bytes.Repeat([]byte{1}, 32), 0o600); err != nil {
		t.Fatal(err)
	}
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

func TestSaltsReadOnly(t *testing.T) {
	dir := t.TempDir()
	s := NewSalts(dir)
	s.SetReadOnly(func() bool { return true })
	if _, err := s.For("2026-11-10"); !errors.Is(err, ErrNoSalt) {
		t.Fatalf("want ErrNoSalt, got %v", err)
	}
	if fileExists(filepath.Join(dir, "analytics", "salts")) {
		t.Fatal("a read-only For created analytics/salts")
	}
	plantSalt(t, dir, "2026-11-10")
	got, err := s.For("2026-11-10")
	if err != nil || !bytes.Equal(got, bytes.Repeat([]byte{1}, 32)) {
		t.Fatalf("existing salt: %v %v", got, err)
	}
	// A bad date is still refused as before.
	if _, err := s.For("../x"); err == nil || errors.Is(err, ErrNoSalt) {
		t.Fatalf("bad date: %v", err)
	}
	for _, d := range []string{"2026-11-10", "2026-11-11", "2026-11-12", "2026-11-13"} {
		plantSalt(t, dir, d)
	}
	today := time.Date(2026, 11, 10, 8, 0, 0, 0, time.UTC)
	if err := s.Prune(today.AddDate(0, 0, 3)); err != nil { // 2026-11-13
		t.Fatal(err)
	}
	// every date before 2026-11-12 is gone, the rest stays
	if fileExists(saltPath(dir, "2026-11-10")) || fileExists(saltPath(dir, "2026-11-11")) {
		t.Fatal("expired salts survived a read-only Prune")
	}
	if !fileExists(saltPath(dir, "2026-11-12")) || !fileExists(saltPath(dir, "2026-11-13")) {
		t.Fatal("a current salt was removed")
	}
}

// Lookup only reads: a missing, short or badly named salt is not found and
// nothing is made, on a store that is NOT read-only; a 32-byte file is
// found, and so is a salt For made.
func TestSaltsLookupNeverMakes(t *testing.T) {
	dir := t.TempDir()
	s := NewSalts(dir) // writable: For would make one
	for _, d := range []string{"2026-11-10", "../x", "2026-1-1", ""} {
		if b, ok := s.Lookup(d); ok || b != nil {
			t.Errorf("Lookup(%q) = %v %v on an empty node", d, b, ok)
		}
	}
	if fileExists(filepath.Join(dir, "analytics")) {
		t.Fatal("Lookup created analytics/")
	}
	if err := os.MkdirAll(filepath.Dir(saltPath(dir, "2026-11-11")), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(saltPath(dir, "2026-11-11"), []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Lookup("2026-11-11"); ok {
		t.Error("a 5-byte salt file was found")
	}
	plantSalt(t, dir, "2026-11-10")
	if b, ok := s.Lookup("2026-11-10"); !ok || !bytes.Equal(b, bytes.Repeat([]byte{1}, 32)) {
		t.Errorf("a planted salt: %v %v", b, ok)
	}
	made, err := s.For("2026-11-12")
	if err != nil {
		t.Fatal(err)
	}
	if b, ok := s.Lookup("2026-11-12"); !ok || !bytes.Equal(b, made) {
		t.Errorf("the salt For made: %v %v", b, ok)
	}
	entries, err := os.ReadDir(filepath.Dir(saltPath(dir, "x")))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 { // the short file, the planted salt, For's
		t.Errorf("%d entries in the salts folder, want 3", len(entries))
	}
}

func TestSaltExpired(t *testing.T) {
	cases := []struct {
		date string
		now  time.Time
		want bool
	}{
		{"2026-11-10", time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC), false},
		{"2026-11-09", time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC), false},
		{"2026-11-08", time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC), true},
		{"2026-11-08", time.Date(2026, 11, 9, 23, 59, 59, 0, time.UTC), false},
		{"2026-11-09", time.Date(2026, 11, 10, 23, 59, 59, 0, time.UTC), false},
		{"2026-11-08", time.Date(2026, 11, 10, 23, 59, 59, 0, time.UTC), true},
		{"not-a-date", time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC), false},
	}
	for _, c := range cases {
		if got := SaltExpired(c.date, c.now); got != c.want {
			t.Errorf("SaltExpired(%s, %s) = %v", c.date, c.now, got)
		}
	}
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	if !SaltPathExpired(SaltsDir+"/2026-11-01", now) || SaltPathExpired(SaltsDir+"/2026-11-10", now) {
		t.Fatal("SaltPathExpired")
	}
	for _, rel := range []string{"analytics/salts", "analytics/salts/", "analytics/salts/2026-11-01/x", "analytics/salts/.tmp-1", "analytics/x/2026-11-01", "sites/2026-11-01", "analytics/salts/../salts/2026-11-01"} {
		if SaltPathExpired(rel, now) {
			t.Errorf("SaltPathExpired(%q) = true", rel)
		}
	}
	// Prune removes exactly what SaltExpired names.
	dir := t.TempDir()
	s := NewSalts(dir)
	for d := range 6 {
		plantSalt(t, dir, now.AddDate(0, 0, -d).Format("2006-01-02"))
	}
	if err := s.Prune(now); err != nil {
		t.Fatal(err)
	}
	for d := range 6 {
		date := now.AddDate(0, 0, -d).Format("2006-01-02")
		if fileExists(saltPath(dir, date)) == SaltExpired(date, now) {
			t.Errorf("%s: exists=%v expired=%v", date, fileExists(saltPath(dir, date)), SaltExpired(date, now))
		}
	}
}

func TestPruneDueOncePerDay(t *testing.T) {
	dir := t.TempDir()
	s := NewSalts(dir)
	d1 := time.Date(2026, 11, 10, 1, 0, 0, 0, time.UTC)
	if err := s.PruneDue(d1); err != nil {
		t.Fatal(err)
	}
	plantSalt(t, dir, "2026-11-01")
	if err := s.PruneDue(d1.Add(10 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if !fileExists(saltPath(dir, "2026-11-01")) {
		t.Fatal("PruneDue pruned twice on one UTC day")
	}
	if err := s.PruneDue(d1.Add(24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if fileExists(saltPath(dir, "2026-11-01")) {
		t.Fatal("the first call of the next day did not prune")
	}
}

func TestRunPruneOnReadOnlySalts(t *testing.T) {
	dir := t.TempDir()
	s := NewSalts(dir)
	s.SetReadOnly(func() bool { return true })
	var mu sync.Mutex
	clock := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	now := func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { RunPrune(ctx, s, 10*time.Millisecond, now); close(done) }()
	time.Sleep(50 * time.Millisecond) // today's pass has run; a salt planted now survives it
	plantSalt(t, dir, "2026-11-12")
	mu.Lock()
	clock = clock.AddDate(0, 0, 3) // 2026-11-13: 11-12 is not expired, 11-10 is
	clock = clock.AddDate(0, 0, 1) // 2026-11-14: 11-12 is expired
	mu.Unlock()
	deadline := time.Now().Add(time.Second)
	for fileExists(saltPath(dir, "2026-11-12")) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if fileExists(saltPath(dir, "2026-11-12")) {
		t.Fatal("RunPrune did not remove the expired salt within 1 s")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("RunPrune did not stop on cancel")
	}
}

func TestPruneDueRetriesAfterAFailure(t *testing.T) {
	dir := t.TempDir()
	s := NewSalts(dir)
	// An expired "salt" that is a non-empty folder cannot be removed.
	blocker := saltPath(dir, "2026-11-01")
	if err := os.MkdirAll(filepath.Join(blocker, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 10, 8, 0, 0, 0, time.UTC)
	if err := s.PruneDue(now); err == nil {
		t.Fatal("want the failed prune reported")
	}
	if err := os.RemoveAll(blocker); err != nil {
		t.Fatal(err)
	}
	plantSalt(t, dir, "2026-11-01")
	if err := s.PruneDue(now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if fileExists(saltPath(dir, "2026-11-01")) {
		t.Fatal("the failed day was not retried")
	}
}

func TestReadOnlyPruneLeavesTempFiles(t *testing.T) {
	old := time.Now().Add(-2 * time.Hour)
	for _, ro := range []bool{true, false} {
		dir := t.TempDir()
		s := NewSalts(dir)
		s.SetReadOnly(func() bool { return ro })
		plantSalt(t, dir, "2026-11-10")
		tmp := saltPath(dir, ".tmp-123")
		if err := os.WriteFile(tmp, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(tmp, old, old); err != nil {
			t.Fatal(err)
		}
		if err := s.Prune(time.Date(2026, 11, 10, 8, 0, 0, 0, time.UTC)); err != nil {
			t.Fatal(err)
		}
		if got := fileExists(tmp); got != ro {
			t.Fatalf("readOnly=%v: temp file exists=%v", ro, got)
		}
	}
}
