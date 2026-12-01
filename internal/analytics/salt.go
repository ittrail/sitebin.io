package analytics

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

var saltDateRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// ErrNoSalt is For's answer on a read-only node that has no salt for the
// date: it never makes one.
var ErrNoSalt = errors.New("analytics: no salt for that date on this node")

// saltSize is the length of every salt For returns: it only ever caches,
// reads back or makes salts of exactly this many bytes.
const saltSize = 32

// SaltsDir is where the salts live, slash-separated, below the data dir.
const SaltsDir = "analytics/salts"

// PruneCheckEvery is how often RunPrune asks whether a day's prune is due.
const PruneCheckEvery = time.Minute

// SaltExpired reports whether the salt of date (YYYY-MM-DD) is past its
// life at now: date < today(UTC) - 1 day, so the date is over in every
// time zone. Prune's rule, and the one statement of it. Anything that is
// not a date is not expired.
func SaltExpired(date string, now time.Time) bool {
	if !saltDateRe.MatchString(date) {
		return false
	}
	return date < now.UTC().AddDate(0, 0, -1).Format("2006-01-02")
}

// SaltPathExpired reports whether rel (slash-separated, relative to the data
// dir) is SaltsDir/<YYYY-MM-DD> of an expired salt. Anything else, temp
// files included, is false.
func SaltPathExpired(rel string, now time.Time) bool {
	date, ok := strings.CutPrefix(rel, SaltsDir+"/")
	return ok && SaltExpired(date, now)
}

// Salts keeps the per-date random salts that visitor ids are hashed with.
// A salt is deleted once its date is over in every time zone (two days after it), so an id can no longer be tied
// to a person or to another day.
type Salts struct {
	dir   string
	mu    sync.Mutex
	cache map[string][]byte
	// readOnly, when set and true, makes For read-only (a cluster
	// follower); pruned is the UTC date PruneDue last ran on.
	readOnly func() bool
	pruned   string
	// onChange hears a new salt and a prune that removed one. It runs under
	// mu, so it must not block or call back into the Salts.
	onChange func()
}

// OnChange sets fn to be called after a salt is written and after Prune
// removed one (nil: none). Call it before the first For.
func (s *Salts) OnChange(fn func()) {
	s.mu.Lock()
	s.onChange = fn
	s.mu.Unlock()
}

// changed calls the hook; the caller holds mu.
func (s *Salts) changed() {
	if s.onChange != nil {
		s.onChange()
	}
}

// SetReadOnly makes For return an existing salt or ErrNoSalt and never a new
// one when readOnly says so. Prune still removes expired salts: that is the
// one thing a follower does itself. Call it before the first For.
func (s *Salts) SetReadOnly(readOnly func() bool) {
	s.mu.Lock()
	s.readOnly = readOnly
	s.mu.Unlock()
}

// PruneDue runs Prune once per UTC day, the first time it is called on that
// day: the recorder's cadence, shared with a follower.
func (s *Salts) PruneDue(now time.Time) error {
	day := now.UTC().Format("2006-01-02")
	s.mu.Lock()
	if s.pruned == day {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()
	if err := s.Prune(now); err != nil {
		return err // the day stays due: the next call retries
	}
	s.mu.Lock()
	s.pruned = day
	s.mu.Unlock()
	return nil
}

// RunPrune calls s.PruneDue every `every` (PruneCheckEvery) until ctx ends,
// and once at the start.
func RunPrune(ctx context.Context, s *Salts, every time.Duration, now func() time.Time) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		if err := s.PruneDue(now()); err != nil {
			slog.Warn("analytics: pruning salts", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// NewSalts keeps salts under <dataDir>/analytics/salts.
func NewSalts(dataDir string) *Salts {
	return &Salts{
		dir:   filepath.Join(dataDir, filepath.FromSlash(SaltsDir)),
		cache: map[string][]byte{},
	}
}

// For returns the salt of a date (YYYY-MM-DD), creating 32 random bytes on
// first use (read-only: ErrNoSalt when there is none). It is safe for concurrent use.
func (s *Salts) For(date string) ([]byte, error) {
	if !saltDateRe.MatchString(date) {
		return nil, fmt.Errorf("analytics: bad salt date %q", date)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if b, ok := s.cache[date]; ok {
		return b, nil
	}
	path := filepath.Join(s.dir, date)
	if b, err := os.ReadFile(path); err == nil && len(b) == saltSize {
		s.cache[date] = b
		return b, nil
	}
	if s.readOnly != nil && s.readOnly() {
		return nil, ErrNoSalt
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, err
	}
	b := make([]byte, saltSize)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	// Temp file + rename, so no reader ever sees a half-written salt.
	tmp, err := os.CreateTemp(s.dir, ".tmp-")
	if err != nil {
		return nil, err
	}
	_, werr := tmp.Write(b)
	cerr := tmp.Close()
	if err := errors.Join(werr, cerr, os.Chmod(tmp.Name(), 0o600)); err != nil {
		os.Remove(tmp.Name())
		return nil, err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		os.Remove(tmp.Name())
		// Another process may have won the race where rename onto an
		// existing file fails: use its salt.
		if existing, rerr := os.ReadFile(path); rerr == nil && len(existing) == saltSize {
			s.cache[date] = existing
			return existing, nil
		}
		return nil, err
	}
	s.cache[date] = b
	s.changed()
	return b, nil
}

// Lookup returns the salt of a date (YYYY-MM-DD) when this node has one,
// cached or as a 32-byte file, and never makes one, whatever SetReadOnly
// says: a cluster follower's hits queue reads a replicated salt with it,
// and must never hash with a salt of its own. It is safe for concurrent
// use.
func (s *Salts) Lookup(date string) ([]byte, bool) {
	if !saltDateRe.MatchString(date) {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if b, ok := s.cache[date]; ok {
		return b, true
	}
	b, err := os.ReadFile(filepath.Join(s.dir, date))
	if err != nil || len(b) != saltSize {
		return nil, false
	}
	s.cache[date] = b
	return b, true
}

// Prune deletes the salts of every date D once today(UTC) >= D+2, i.e. dates
// before today minus one day (D is then over in every time zone), drops them
// from the cache, and removes temp files a crashed write left behind once
// they are over an hour old (not on a read-only node).
func (s *Salts) Prune(today time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for d := range s.cache {
		if SaltExpired(d, today) {
			delete(s.cache, d)
		}
	}
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	removed := false
	defer func() {
		if removed {
			s.changed()
		}
	}()
	for _, e := range entries {
		n := e.Name()
		if strings.HasPrefix(n, ".tmp-") {
			if s.readOnly != nil && s.readOnly() {
				continue // a read-only node writes no temp files; one here is replicated
			}
			// A write that crashed between CreateTemp and Rename; the age
			// keeps an in-flight write safe.
			if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > time.Hour {
				if err := os.Remove(filepath.Join(s.dir, n)); err != nil && !errors.Is(err, os.ErrNotExist) {
					errs = append(errs, err)
				}
			}
			continue
		}
		if !SaltExpired(n, today) {
			continue
		}
		if err := os.Remove(filepath.Join(s.dir, n)); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		} else if err == nil {
			removed = true
		}
	}
	return errors.Join(errs...)
}

// VisitorID is the first 16 hex characters of
// sha256(salt || 0 || viewID || 0 || ip || 0 || ua).
func VisitorID(salt []byte, viewID, ip, ua string) string {
	h := sha256.New()
	h.Write(salt)
	h.Write([]byte{0})
	h.Write([]byte(viewID))
	h.Write([]byte{0})
	h.Write([]byte(ip))
	h.Write([]byte{0})
	h.Write([]byte(ua))
	return hex.EncodeToString(h.Sum(nil))[:16]
}
