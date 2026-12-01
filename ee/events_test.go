//go:build ee

package ee

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/billing"
	"github.com/ittrail/sitebin.io/internal/store"
)

type fakeReceiver struct{}

func (fakeReceiver) WebhookPath() string     { return "fake" }
func (fakeReceiver) SignatureHeader() string { return "X-Sig" }
func (fakeReceiver) VerifyWebhook(string, []byte, time.Time) (billing.Update, error) {
	return billing.Update{Provider: "fake", EventID: "evt_9"}, nil
}

// A webhook that reaches a follower must not be acknowledged: 200 would make
// the provider stop retrying and the event would be lost.
func TestWebhookOnAFollowerAnswers503(t *testing.T) {
	dir := t.TempDir()
	p := &provider{events: newFollowerSeenEvents(dir)}
	rec := httptest.NewRecorder()
	p.webhookHandler(fakeReceiver{}).ServeHTTP(rec, httptest.NewRequest("POST", "/w", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	if es, _ := os.ReadDir(dir); len(es) != 0 {
		t.Fatalf("a follower wrote %d entries", len(es))
	}
}

func TestSetFollowerOnSeenEvents(t *testing.T) {
	s := newSeenEvents(t.TempDir())
	s.SetFollower(true)
	if _, err := s.first("stripe", "e"); !errors.Is(err, store.ErrFollower) {
		t.Fatalf("after SetFollower(true): %v", err)
	}
	s.SetFollower(false)
	if f, err := s.first("stripe", "e"); !f || err != nil {
		t.Fatalf("after SetFollower(false): %v %v", f, err)
	}
}

func TestFollowerSeenEvents(t *testing.T) {
	dir := t.TempDir()
	s := newFollowerSeenEvents(dir)
	var n int
	s.OnChange(func(string, bool) { n++ })
	for i := 0; i < 2; i++ {
		first, err := s.first("stripe", "evt_1")
		if first || !errors.Is(err, store.ErrFollower) {
			t.Fatalf("a follower's first = %v, %v; want false, ErrFollower", first, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "billing-events")); !os.IsNotExist(err) {
		t.Fatalf("billing-events/ exists on a follower: %v", err)
	}
	if es, _ := os.ReadDir(dir); len(es) != 0 || n != 0 {
		t.Fatalf("follower wrote %d entries, marked %d", len(es), n)
	}
}

func TestSeenEventsNamesItsChange(t *testing.T) {
	s := newSeenEvents(t.TempDir())
	var units []string
	s.OnChange(func(u string, _ bool) { units = append(units, u) })
	if f, err := s.first("stripe", "evt_1"); !f || err != nil {
		t.Fatal("not first")
	}
	if f, err := s.first("stripe", "evt_1"); f || err != nil {
		t.Fatal("seen twice")
	}
	if len(units) != 1 || units[0] != "billing-events" {
		t.Fatalf("marks = %v, want one billing-events", units)
	}
}
