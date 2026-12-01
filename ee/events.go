//go:build ee

package ee

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/internal/store"
)

// seenEvents is the record of webhook deliveries already applied: one empty
// file per event under <data>/billing-events, named by a hash of provider and
// event id, so the filesystem's O_EXCL is the atomic "first time?" test and
// the record survives a restart. Entries older than seenEventsTTL are pruned
// as new ones are written — a replay is only possible inside the signature
// window, so a week is generous.
type seenEvents struct {
	dir      string
	follower atomic.Bool // first() answers ErrFollower and writes nothing
	mu       sync.Mutex
	n        int

	// onChange is told "billing-events" after a write; it must neither block
	// nor take a lock.
	onChange atomic.Pointer[func(unit string, fast bool)]
}

const seenEventsTTL = 7 * 24 * time.Hour

func newSeenEvents(dataDir string) *seenEvents {
	return &seenEvents{dir: filepath.Join(dataDir, "billing-events")}
}

// newFollowerSeenEvents is the record on a cluster follower: it creates
// nothing and first() answers ErrFollower, so a webhook that reaches a
// follower is neither applied nor acknowledged (the handler answers 503 and
// the provider retries against the writer). Only the writer records events.
func newFollowerSeenEvents(dataDir string) *seenEvents {
	s := &seenEvents{dir: filepath.Join(dataDir, units.NameBillingEvents)}
	s.follower.Store(true)
	return s
}

// SetFollower turns follower mode on or off at run time (a demotion or a
// promotion).
func (s *seenEvents) SetFollower(on bool) { s.follower.Store(on) }

// OnChange sets the change observer, or none with nil.
func (s *seenEvents) OnChange(fn func(unit string, fast bool)) {
	if fn == nil {
		s.onChange.Store(nil)
		return
	}
	s.onChange.Store(&fn)
}

func (s *seenEvents) mark() {
	if p := s.onChange.Load(); p != nil {
		(*p)(units.NameBillingEvents, true)
	}
}

// first reports whether provider's event id has not been seen before, and
// records it. A record that cannot be written counts as seen-before: an
// unrecordable event applied twice is the failure mode this exists to stop.
// On a follower it is ErrFollower and nothing is recorded.
func (s *seenEvents) first(provider, id string) (bool, error) {
	if s.follower.Load() {
		return false, store.ErrFollower
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return false, nil
	}
	sum := sha256.Sum256([]byte(provider + ":" + id))
	f, err := os.OpenFile(filepath.Join(s.dir, hex.EncodeToString(sum[:])), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return false, nil // exists, or cannot be recorded
	}
	f.Close()
	s.n++
	if s.n%100 == 1 {
		s.prune()
	}
	s.mark()
	return true, nil
}

func (s *seenEvents) prune() {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-seenEventsTTL)
	for _, e := range entries {
		if info, err := e.Info(); err == nil && info.ModTime().Before(cutoff) {
			os.Remove(filepath.Join(s.dir, e.Name()))
		}
	}
}
