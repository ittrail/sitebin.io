//go:build ee

package licensing

import (
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestManagerOnChange(t *testing.T) {
	m := NewManager(t.TempDir(), nil, AppID, func() time.Time { return time.Unix(1700000000, 0) })
	t.Cleanup(m.Stop)
	var n atomic.Int32
	m.OnChange(func() { n.Add(1) })
	if err := m.writeCache("k"); err != nil {
		t.Fatal(err)
	}
	if got := n.Load(); got != 1 {
		t.Fatalf("writeCache fired %d times, want 1", got)
	}
	// a marker that is not there is no change
	m.clearBoundMarker()
	if got := n.Load(); got != 1 {
		t.Fatalf("clearing an absent marker fired: %d", got)
	}
	if err := m.write(boundMarkerFile, []byte("x")); err != nil {
		t.Fatal(err)
	}
	m.clearBoundMarker()
	if got := n.Load(); got != 3 {
		t.Fatalf("write + clear of the marker: %d fires, want 3 in all", got)
	}
	m.OnChange(nil)
	if err := m.writeCache("k2"); err != nil {
		t.Fatal(err)
	}
	if got := n.Load(); got != 3 {
		t.Fatalf("fired after OnChange(nil): %d", got)
	}
}

// A read-only manager (a demoted cluster writer) changes no file under
// license/: not the trial marker, the cache or the bound-elsewhere marker.
func TestManagerReadOnlyWritesNothing(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir, nil, AppID, func() time.Time { return time.Unix(1700000000, 0) })
	t.Cleanup(m.Stop)
	var n atomic.Int32
	m.OnChange(func() { n.Add(1) })
	m.SetReadOnly(true)
	if st := m.Load(""); !st.TrialEndsAt.IsZero() || st.Restricted {
		t.Fatalf("a read-only manager started a trial: ends %s, restricted %v", st.TrialEndsAt, st.Restricted)
	}
	if _, err := os.Stat(filepath.Join(dir, "license")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("license/ after a read-only Load: %v", err)
	}
	if err := m.writeCache("k"); err == nil {
		t.Fatal("a read-only manager cached a licence")
	}
	m.refreshOnce(&stubFetcher{err: ErrBoundElsewhere})
	if _, err := os.Stat(filepath.Join(dir, "license")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("license/ after a read-only refusal: %v", err)
	}

	// A marker already there is not removed either.
	m.SetReadOnly(false)
	if err := m.write(boundMarkerFile, []byte("x")); err != nil {
		t.Fatal(err)
	}
	m.SetReadOnly(true)
	m.clearBoundMarker()
	if _, err := os.Stat(filepath.Join(dir, "license", boundMarkerFile)); err != nil {
		t.Fatalf("a read-only manager removed the marker: %v", err)
	}
	if got := n.Load(); got != 1 { // the one write made while writable
		t.Fatalf("OnChange fired %d times, want 1", got)
	}
}
