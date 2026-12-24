package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"
	_ "time/tzdata" // LoadLocation works without system zoneinfo (Alpine, Windows)
	"unicode/utf8"

	"github.com/ittrail/sitebin.io/internal/ids"
)

// Limits on a site's analytics settings.
const (
	maxAnalyticsExclude = 50
	maxAnalyticsQuery   = 20
	maxAnalyticsFunnels = 20
	maxAnalyticsGoals   = 30
	minFunnelSteps      = 2
	maxFunnelSteps      = 8
	maxFunnelWindow     = 1440
	maxGlobLen          = 300
	maxEventName        = 50
)

// AnalyticsStep is one step of a funnel: a page path (a glob) or a named event.
type AnalyticsStep struct {
	Type  string `json:"type"` // "path" | "event"
	Value string `json:"value"`
}

// AnalyticsFunnel is an ordered series of steps a visit completes within
// WindowMinutes.
type AnalyticsFunnel struct {
	ID            string          `json:"id"`
	Name          string          `json:"name"`
	Steps         []AnalyticsStep `json:"steps"`
	WindowMinutes int             `json:"window_minutes"`
}

// AnalyticsGoal counts visits that reach a path (a glob) or fire an event.
type AnalyticsGoal struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Type  string `json:"type"` // "path" | "event"
	Value string `json:"value"`
}

// Analytics is a site's analytics settings. A site without them (nil in Meta)
// collects nothing.
//
// Two path syntaxes, not to be confused: Exclude holds globs (CompileGlob,
// "*" within one segment), while a funnel step's or a goal's path value
// matches as in Umami ("*" crosses "/"; internal/analytics matches them).
// Validate checks both with GlobOK.
type Analytics struct {
	Enabled   bool              `json:"enabled"`
	Mode      string            `json:"mode"`     // "server" | "script"; "" = server
	Timezone  string            `json:"timezone"` // "" = instance default
	Addresses []string          `json:"addresses,omitempty"`
	Exclude   []string          `json:"exclude,omitempty"`
	Query     []string          `json:"query,omitempty"`
	Funnels   []AnalyticsFunnel `json:"funnels,omitempty"`
	Goals     []AnalyticsGoal   `json:"goals,omitempty"`
}

var idRE = regexp.MustCompile(`^[a-z0-9_-]{1,40}$`)

func nameOK(n string) bool {
	c := utf8.RuneCountInString(n)
	return c >= 1 && c <= 100
}

var queryNameRE = regexp.MustCompile(`^[A-Za-z0-9_.\-\[\]]{1,50}$`)

// Validate checks the settings against siteAddresses (the site's own
// addresses) and returns the offending field with the reason, or ("", nil).
func (a Analytics) Validate(siteAddresses []string) (string, error) {
	if a.Mode != "" && a.Mode != "server" && a.Mode != "script" {
		return "mode", errors.New(`mode must be "server" or "script"`)
	}
	if a.Timezone != "" {
		if _, err := time.LoadLocation(a.Timezone); err != nil || a.Timezone == "Local" {
			return "timezone", fmt.Errorf("unknown time zone %q", a.Timezone)
		}
	}
	own := make(map[string]bool, len(siteAddresses))
	for _, s := range siteAddresses {
		own[s] = true
	}
	for _, ad := range a.Addresses {
		if !own[ad] {
			return "addresses", fmt.Errorf("%q is not an address of this site", ad)
		}
	}
	if len(a.Exclude) > maxAnalyticsExclude {
		return "exclude", fmt.Errorf("at most %d excluded paths", maxAnalyticsExclude)
	}
	for _, p := range a.Exclude {
		if !GlobOK(p) {
			return "exclude", fmt.Errorf("excluded path %q must start with / and be at most %d characters", p, maxGlobLen)
		}
	}
	if len(a.Query) > maxAnalyticsQuery {
		return "query", fmt.Errorf("at most %d query parameters", maxAnalyticsQuery)
	}
	for _, q := range a.Query {
		if !queryNameRE.MatchString(q) {
			return "query", fmt.Errorf("query parameter name %q is not allowed", q)
		}
	}
	if len(a.Funnels) > maxAnalyticsFunnels {
		return "funnels", fmt.Errorf("at most %d funnels", maxAnalyticsFunnels)
	}
	seen := map[string]bool{}
	for _, f := range a.Funnels {
		if !idRE.MatchString(f.ID) || !nameOK(f.Name) {
			return "funnels", errors.New("a funnel needs an id (a-z, 0-9, _ or -, up to 40) and a name of 1 to 100 characters")
		}
		if seen[f.ID] {
			return "funnels", fmt.Errorf("duplicate funnel id %q", f.ID)
		}
		seen[f.ID] = true
		if len(f.Steps) < minFunnelSteps || len(f.Steps) > maxFunnelSteps {
			return "funnels", fmt.Errorf("funnel %q needs %d to %d steps", f.ID, minFunnelSteps, maxFunnelSteps)
		}
		if f.WindowMinutes < 1 || f.WindowMinutes > maxFunnelWindow {
			return "funnels", fmt.Errorf("funnel %q window must be 1 to %d minutes", f.ID, maxFunnelWindow)
		}
		for _, st := range f.Steps {
			if err := analyticsTarget(st.Type, st.Value); err != nil {
				return "funnels", fmt.Errorf("funnel %q: %w", f.ID, err)
			}
		}
	}
	if len(a.Goals) > maxAnalyticsGoals {
		return "goals", fmt.Errorf("at most %d goals", maxAnalyticsGoals)
	}
	seen = map[string]bool{}
	for _, g := range a.Goals {
		if !idRE.MatchString(g.ID) || !nameOK(g.Name) {
			return "goals", errors.New("a goal needs an id (a-z, 0-9, _ or -, up to 40) and a name of 1 to 100 characters")
		}
		if seen[g.ID] {
			return "goals", fmt.Errorf("duplicate goal id %q", g.ID)
		}
		seen[g.ID] = true
		if err := analyticsTarget(g.Type, g.Value); err != nil {
			return "goals", fmt.Errorf("goal %q: %w", g.ID, err)
		}
	}
	return "", nil
}

// analyticsTarget validates a step or goal: a path glob or a non-empty event name.
func analyticsTarget(typ, value string) error {
	switch typ {
	case "path":
		if !GlobOK(value) {
			return fmt.Errorf("path %q must start with / and be at most %d characters", value, maxGlobLen)
		}
	case "event":
		if value == "" || utf8.RuneCountInString(value) > maxEventName { // characters, as the recorder counts them
			return fmt.Errorf("an event name is 1 to %d characters", maxEventName)
		}
	default:
		return fmt.Errorf(`type must be "path" or "event", not %q`, typ)
	}
	return nil
}

// Glob is a compiled path glob, for callers that match many paths.
//
// It is matched in one pass over the path, keeping the set of places in the
// pattern reached so far as bits: a byte of the path costs the same few
// machine words whatever the pattern holds. The patterns are an owner's to
// choose, and they run for every page the site serves.
type Glob struct {
	literal [256]uint16 // of a byte: its row in at, 0 for one the pattern lacks
	at      []globSet   // where each byte stands in the pattern; at[0] is empty
	star    globSet     // where a "*" or "**" stands
	deep    globSet     // where a "**" stands
	end     int         // one past the pattern's last place
}

// globSet is a set of places in a pattern, one bit each.
type globSet [maxGlobLen/64 + 1]uint64

func (s *globSet) add(i int)      { s[i/64] |= 1 << (i % 64) }
func (s *globSet) has(i int) bool { return s[i/64]&(1<<(i%64)) != 0 }

// CompileGlob compiles pattern; false when it is not a usable glob. "*" is
// any text without "/", "**" any text, everything else is literal, and the
// pattern covers the whole path.
func CompileGlob(pattern string) (*Glob, bool) {
	if !GlobOK(pattern) {
		return nil, false
	}
	g := &Glob{at: make([]globSet, 1)}
	for i := 0; i < len(pattern); {
		if c := pattern[i]; c != '*' {
			if g.literal[c] == 0 {
				g.literal[c] = uint16(len(g.at))
				g.at = append(g.at, globSet{})
			}
			g.at[g.literal[c]].add(g.end)
			i++
		} else {
			// A run of stars is one: "**" if there are two together in it.
			run := i
			for i < len(pattern) && pattern[i] == '*' {
				i++
			}
			g.star.add(g.end)
			if i-run > 1 {
				g.deep.add(g.end)
			}
		}
		g.end++
	}
	return g, true
}

// Match reports whether path matches the glob in full.
func (g *Glob) Match(path string) bool {
	var on globSet // the places path has reached
	on.add(0)
	g.pass(&on)
	for i := 0; i < len(path); i++ {
		c := path[i]
		at := &g.at[g.literal[c]]
		stay := &g.star
		if c == '/' {
			stay = &g.deep
		}
		var carry, any uint64
		for w := range on {
			next := on[w] & at[w]
			kept := on[w] & stay[w]
			on[w] = next<<1 | carry | kept
			carry = next >> 63
			any |= on[w]
		}
		if any == 0 {
			return false
		}
		g.pass(&on)
	}
	return on.has(g.end)
}

// pass adds the place after every star reached: a star may stand for nothing.
func (g *Glob) pass(on *globSet) {
	var carry uint64
	for w := range on {
		s := on[w] & g.star[w]
		on[w] |= s<<1 | carry
		carry = s >> 63
	}
}

// GlobOK reports whether pattern is a usable path glob: it starts with "/"
// and is at most 300 bytes. "*" stands for characters within one path
// segment, "**" for anything.
func GlobOK(pattern string) bool {
	return pattern != "" && pattern[0] == '/' && len(pattern) <= maxGlobLen
}

// GlobMatch reports whether path matches pattern in full. An invalid pattern
// matches nothing.
func GlobMatch(pattern, path string) bool {
	g, ok := CompileGlob(pattern)
	return ok && g.Match(path)
}

// analyticsZones caches loaded time zones by name. The names are a site's
// setting or the instance's, both validated as IANA names on the way in; a
// name that does not load is not cached.
var analyticsZones sync.Map // name → *time.Location

// AnalyticsZone is the zone the site's analytics days are counted in: its
// own setting, else defaultName (the instance's, SITEBIN_ANALYTICS_TIMEZONE).
// A name that does not load is UTC, and so is "Local": never the server's own
// zone. Collection, the API and the sweep's retention all ask this, so they
// agree on what a date is.
func (m Meta) AnalyticsZone(defaultName string) *time.Location {
	name := defaultName
	if a := m.Analytics; a != nil && a.Timezone != "" {
		name = a.Timezone
	}
	if loc, ok := analyticsZones.Load(name); ok {
		return loc.(*time.Location)
	}
	loc, err := time.LoadLocation(name)
	if err != nil || name == "Local" {
		return time.UTC
	}
	analyticsZones.Store(name, loc)
	return loc
}

// SetAnalytics replaces the site's analytics settings; nil clears them.
func (s *Store) SetAnalytics(site *Site, a *Analytics) error {
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	return s.Update(site, func(m *Meta) error {
		if a == nil {
			m.Analytics = nil
		} else {
			c := *a
			m.Analytics = &c
		}
		return nil
	})
}

// SetQuotaAnalytics writes the site's analytics stamp and nothing else, like
// SetQuotaGit.
func (s *Store) SetQuotaAnalytics(site *Site, v *bool) error {
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	return s.Update(site, func(m *Meta) error {
		if v == nil {
			m.QuotaAnalytics = nil
		} else {
			b := *v
			m.QuotaAnalytics = &b
		}
		return nil
	})
}

// "Missing" means meta.json is absent: a half-deleted folder counts as missing.
// WithStatsLock runs fn holding the site's stats lock, with the site folder
// as argument. A missing folder returns (false, nil) without calling fn, so a
// writer racing a delete cannot recreate the folder (Delete takes the site
// lock, then this one).
func (s *Store) WithStatsLock(viewID string, fn func(siteDir string) error) (bool, error) {
	o, err := s.begin()
	if err != nil {
		return false, err
	}
	defer o.done()
	if !ids.ValidID(viewID) {
		return false, nil
	}
	l := o.lockStats(viewID)
	l.Lock()
	defer l.Unlock()
	dir := filepath.Join(s.sitesDir(), viewID)
	if _, err := os.Stat(metaPath(dir)); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return true, o.change(func() error { return fn(dir) })
}

// WithStatsLockIfChanged is WithStatsLock whose release marks site/<id>/stats
// only when fn reports it changed something, or fails (which may have): for a
// sweep that visits every site every round and mostly changes nothing, where
// a mark would make every follower fetch the unit for nothing.
func (s *Store) WithStatsLockIfChanged(viewID string, fn func(siteDir string) (changed bool, err error)) (bool, error) {
	o, err := s.begin()
	if err != nil {
		return false, err
	}
	defer o.done()
	if !ids.ValidID(viewID) {
		return false, nil
	}
	found, err := func() (bool, error) {
		// Its release marks only after a change: fn reported one, or failed.
		l := o.lockStatsIfChanged(viewID)
		l.Lock()
		defer l.Unlock()
		dir := filepath.Join(s.sitesDir(), viewID)
		if _, err := os.Stat(metaPath(dir)); err != nil {
			if os.IsNotExist(err) {
				return false, nil
			}
			return false, err
		}
		return true, o.changeIf(func() (bool, error) { return fn(dir) })
	}()
	return found, err
}
