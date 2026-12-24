package store

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Settings that say where a site's files lie are written with the files moved,
// or neither is: whichever of the two fails, the files go back, before anybody
// else gets the site.
func TestUpdateMovingIsAllOrNothing(t *testing.T) {
	broken := errors.New("broken")
	for name, c := range map[string]struct {
		unwritable bool
		fails      map[string]bool // move to this mode
		want       string
		mode       string
		note       bool
	}{
		"both go well":                   {want: "viewer", mode: "viewer"},
		"the settings cannot be written": {unwritable: true, want: "viewer webserver", mode: "webserver"},
		"the files cannot be moved":      {fails: map[string]bool{"viewer": true}, want: "viewer webserver", mode: "webserver"},
		"nor moved back":                 {fails: map[string]bool{"viewer": true, "webserver": true}, want: "viewer webserver", mode: "webserver", note: true},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestStore(t)
			site, _, _ := s.Create()
			if c.unwritable { // a folder where its temp file goes
				if err := os.Mkdir(metaPath(site.dir)+".tmp", 0o755); err != nil {
					t.Fatal(err)
				}
			}
			var moves []string
			err := s.UpdateMoving(site, func(m *Meta) error { m.Mode = ModeViewer; return nil }, func(m Meta) error {
				if l := s.lockSiteQuiet(site.ViewID); l.TryLock() {
					l.Unlock()
					t.Errorf("the site is free while its files move to %s", m.Mode)
				}
				if len(notes(t, s)) != 1 {
					t.Errorf("notes while the files move to %s: %v", m.Mode, notes(t, s))
				}
				moves = append(moves, m.Mode)
				if c.fails[m.Mode] {
					return broken
				}
				return nil
			})
			if ok := !c.unwritable && c.fails == nil; ok != (err == nil) || c.fails != nil && !errors.Is(err, broken) {
				t.Errorf("UpdateMoving = %v", err)
			}
			if got := strings.Join(moves, " "); got != c.want {
				t.Errorf("the files moved to %q, want %q", got, c.want)
			}
			if got := reload(t, s, site).Meta.Mode; got != c.mode || site.Meta.Mode != c.mode {
				t.Errorf("the mode is %s, and %s in memory, want %s", got, site.Meta.Mode, c.mode)
			}
			if got := len(notes(t, s)) == 1; got != c.note {
				t.Errorf("notes afterwards: %v", notes(t, s))
			}
		})
	}
}

func notes(t *testing.T, s *Store) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(s.tmpDir(), movePrefix+"*"))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// A process that ends while files move leaves word of it. The next one settles
// each such site once, and tries again what it could not.
func TestFinishMovesSettlesWhatWasCutOff(t *testing.T) {
	s := newTestStore(t)
	quiet, _, _ := s.Create()
	cut, _, _ := s.Create()
	gone, _, _ := s.Create()
	for _, site := range []*Site{cut, gone} {
		ended := make(chan struct{})
		go func() { // as if the process ended
			defer close(ended)
			s.UpdateMoving(site, func(m *Meta) error { return nil }, func(Meta) error { runtime.Goexit(); return nil })
		}()
		<-ended
	}
	if err := s.UpdateMoving(quiet, func(m *Meta) error { return nil }, func(Meta) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(gone); err != nil {
		t.Fatal(err)
	}
	for i, answer := range []error{errors.New("broken"), nil, nil} {
		var settled []string
		err := s.FinishMoves(func(site *Site) error { settled = append(settled, site.ViewID); return answer })
		if !errors.Is(err, answer) {
			t.Errorf("start %d: %v, want %v", i+1, err, answer)
		}
		if want := i < 2; want != (len(settled) == 1 && settled[0] == cut.ViewID) || !want && len(settled) != 0 {
			t.Errorf("start %d settled %v, want %s: %v", i+1, settled, cut.ViewID, want)
		}
	}
	if got := notes(t, s); len(got) != 0 {
		t.Errorf("left: %v", got)
	}
}
