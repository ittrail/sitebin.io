package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// Stats is a site's lightweight view counter, stored as stats.json beside
// meta.json (kept separate so page views don't churn the metadata file).
type Stats struct {
	Views    int64      `json:"views"`
	LastSeen *time.Time `json:"last_seen"`
	// CSPViolations counts every content-security-policy report the site's
	// pages have produced. CSPBlocked holds the distinct destinations they
	// tried to reach, capped at MaxBlockedURIs — for spotting abuse the
	// destination is the evidence, the count is only volume.
	CSPViolations int      `json:"csp_violations,omitempty"`
	CSPBlocked    []string `json:"csp_blocked,omitempty"`
	// CSPSources is the most distinct reporting networks seen in one
	// aggregation window. One reporter can send any number of reports; a
	// count of sources is what tells a phishing page with real visitors
	// from someone flagging a competitor from a script.
	CSPSources int `json:"csp_sources,omitempty"`
}

// MaxBlockedURIs caps the distinct blocked destinations kept per site. A
// hostile page controls both how many reports it sends and what is in them, so
// this list has to be bounded; past the cap only the counter moves.
const MaxBlockedURIs = 20

func statsPath(siteDir string) string { return filepath.Join(siteDir, "stats.json") }

// Stats returns the site's view stats (zero value if never viewed).
func (s *Store) Stats(site *Site) Stats {
	var st Stats
	if b, err := os.ReadFile(statsPath(site.dir)); err == nil {
		json.Unmarshal(b, &st)
	}
	return st
}

// RecordCSPViolation records n reports from `sources` distinct networks
// naming the given blocked destinations. Distinct destinations accumulate up
// to MaxBlockedURIs; the count always moves, so volume stays visible after
// the list is full; the source count keeps its maximum.
func (s *Store) RecordCSPViolation(site *Site, n int, blocked []string, sources int) {
	o, err := s.begin()
	if err != nil {
		return
	}
	defer o.done()
	l := o.lockStats(site.ViewID)
	l.Lock()
	defer l.Unlock()

	var st Stats
	if b, err := os.ReadFile(statsPath(site.dir)); err == nil {
		json.Unmarshal(b, &st)
	}
	st.CSPViolations += n
	if sources > st.CSPSources {
		st.CSPSources = sources
	}
	for _, u := range blocked {
		if u == "" || len(st.CSPBlocked) >= MaxBlockedURIs {
			continue
		}
		if !slices.Contains(st.CSPBlocked, u) {
			st.CSPBlocked = append(st.CSPBlocked, u)
		}
	}
	o.change(func() error { s.writeStats(site, st); return nil })
}

// writeStats persists stats atomically. Callers hold the site's stats lock.
func (s *Store) writeStats(site *Site, st Stats) {
	b, err := json.Marshal(st)
	if err != nil {
		return
	}
	tmp := statsPath(site.dir) + ".tmp"
	if os.WriteFile(tmp, b, 0o644) == nil {
		os.Rename(tmp, statsPath(site.dir))
	}
}

// RecordView increments the site's view counter and updates last_seen:
// RecordViews(site, 1).
func (s *Store) RecordView(site *Site) { s.RecordViews(site, 1) }

// RecordViews adds n views to the site's counter and updates last_seen, in
// one write of stats.json: a cluster writer stores a follower's batched
// views this way. n <= 0 writes nothing; a follower does nothing.
//
// It takes the site's stats lock, not the site lock: the site lock can be held
// for minutes by a streaming upload (a WebDAV PUT, a live SaveFile), and authz
// counts a view on every page navigation. With a lock of its own the counter
// neither makes a visitor wait for an upload nor drops the view.
func (s *Store) RecordViews(site *Site, n int) {
	if n <= 0 {
		return
	}
	o, err := s.begin()
	if err != nil {
		return
	}
	defer o.done()
	l := o.lockStats(site.ViewID)
	l.Lock()
	defer l.Unlock()

	var st Stats
	if b, err := os.ReadFile(statsPath(site.dir)); err == nil {
		json.Unmarshal(b, &st)
	}
	st.Views += int64(n)
	now := time.Now().UTC()
	st.LastSeen = &now
	o.change(func() error { s.writeStats(site, st); return nil })
}
