package store

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// A cluster writer stores a follower's batched views in one write: the
// counter moves by n, last_seen is set, and the stats lock is taken once.
func TestRecordViews(t *testing.T) {
	s, r := observed(t)
	site, _, err := s.Create()
	if err != nil {
		t.Fatal(err)
	}
	r.take()
	s.RecordViews(site, 3)
	if st := s.Stats(site); st.Views != 3 || st.LastSeen == nil {
		t.Fatalf("after RecordViews(3): views = %d, last_seen = %v", st.Views, st.LastSeen)
	}
	r.mu.Lock()
	writes := len(r.marks)
	r.mu.Unlock()
	if writes != 1 {
		t.Fatalf("RecordViews(3) took the stats lock %d times, want once", writes)
	}
	sameSet(t, "RecordViews", r.take(), want(SiteStatsUnit(site.ViewID)+"!slow"))

	// Nothing to add writes nothing.
	s.RecordViews(site, 0)
	s.RecordViews(site, -2)
	if st := s.Stats(site); st.Views != 3 {
		t.Fatalf("after RecordViews(0) and (-2): views = %d, want 3", st.Views)
	}
	sameSet(t, "RecordViews(0)", r.take(), nil)

	// RecordView is RecordViews(site, 1).
	s.RecordView(site)
	if st := s.Stats(site); st.Views != 4 {
		t.Fatalf("after RecordView: views = %d, want 4", st.Views)
	}

	// A follower does nothing.
	root, _, follower, fsite := followerFixture(t)
	follower.RecordViews(fsite, 3)
	if _, err := os.Stat(filepath.Join(root, "sites", fsite.ViewID, "stats.json")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("RecordViews on a follower wrote stats.json: %v", err)
	}
}

// A page load counts a view while a long upload holds the site lock: the
// counter has its own lock, so it neither waits for the upload nor drops the
// view.
func TestRecordViewDoesNotWaitForTheSiteLock(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	l := s.lockSiteQuiet(site.ViewID)
	l.Lock()
	done := make(chan struct{})
	go func() {
		s.RecordView(site)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		l.Unlock()
		<-done
		t.Fatal("RecordView waited for the site lock")
	}
	l.Unlock()
	if st := s.Stats(site); st.Views != 1 || st.LastSeen == nil {
		t.Errorf("a view during a held site lock: views = %d, last_seen = %v", st.Views, st.LastSeen)
	}
}

// Views that arrive together are all counted: none is dropped because another
// holds the counter at that moment.
func TestRecordViewCountsConcurrentViews(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	const n = 40
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.RecordView(site)
		}()
	}
	wg.Wait()
	if v := s.Stats(site).Views; v != n {
		t.Errorf("views = %d, want %d", v, n)
	}
}
