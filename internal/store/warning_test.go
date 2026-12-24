package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/internal/abuse"
)

const (
	// asksPassword asks for a password and is no login page: nobody to sign in.
	asksPassword = `<h1>Members</h1><input type="password">`
	// loginOnly is a login and nothing else, with no brand and no kit in it.
	loginOnly = `<form><input type="text"><input type="password"><button>Go</button></form>`
)

func TestPasswordFieldSetsTheVisitorWarning(t *testing.T) {
	s, h := guardedStore(t)
	site, _, _ := s.Create()
	if err := s.SaveFile(site, "index.html", strings.NewReader(asksPassword)); err != nil {
		t.Fatal(err)
	}
	got := reload(t, s, site)
	if got.Meta.VisitorWarning == nil || got.Meta.Locked != nil {
		t.Fatalf("warning %v, lock %+v", got.Meta.VisitorWarning, got.Meta.Locked)
	}
	if f := got.Meta.Abuse.Findings; len(f) != 1 || f[0].Severity != string(abuse.Warn) || f[0].Rule != "password-field" {
		t.Errorf("findings %+v", f)
	}
	if d := h.decisions(); len(d) != 1 || d[0] != DecisionWarned {
		t.Errorf("decisions %v", d)
	}
}

// The warning is there before the page is, like a hold.
func TestWarnedBeforeVisible(t *testing.T) {
	s, h := guardedStore(t)
	site, _, _ := s.Create()
	h.during = func(ScanEvent) {
		if m, err := readMeta(site.Dir()); err != nil || m.VisitorWarning == nil {
			t.Errorf("no warning in meta.json while the verdict is settled: %v", err)
		}
		if exists(site, "index.html") {
			t.Error("the page is already in place")
		}
	}
	s.SaveFile(site, "index.html", strings.NewReader(asksPassword))
	if len(h.decisions()) != 1 {
		t.Fatalf("decisions %v", h.decisions())
	}
}

func TestLoginPageIsHeld(t *testing.T) {
	s, _ := guardedStore(t)
	site, _, _ := s.Create()
	if err := s.SaveFile(site, "index.html", strings.NewReader(loginOnly)); !errors.Is(err, ErrHeld) {
		t.Fatalf("SaveFile = %v, want a hold", err)
	}
	if got := reload(t, s, site); got.Meta.Locked == nil || !strings.Contains(got.Meta.Locked.Reason, "login-page") {
		t.Errorf("lock %+v", got.Meta.Locked)
	}
}

// What a page asks for is nobody's business on a site that is vouched for:
// no hold, no warning, no finding, no alert.
func TestShapeRulesLeaveExemptSitesAlone(t *testing.T) {
	for name, prep := range map[string]func(*Store, *Site){
		"trusted": func(s *Store, site *Site) { s.SetTrusted(site, true) },
		"container": func(s *Store, site *Site) {
			s.Update(site, func(m *Meta) error { m.Mode = ModeContainer; return nil })
		},
		"operator": func(s *Store, site *Site) {
			s.SetOperatorCheck(func(owner string) bool { return owner == "op" })
			s.Update(site, func(m *Meta) error { m.OwnerAccountID = "op"; return nil })
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, h := guardedStore(t)
			site, _, _ := s.Create()
			prep(s, site)
			site = reload(t, s, site)
			for _, page := range []string{asksPassword, loginOnly} {
				if err := s.SaveFile(site, "index.html", strings.NewReader(page)); err != nil {
					t.Fatal(err)
				}
			}
			got := reload(t, s, site)
			if got.Meta.Abuse != nil || got.Meta.VisitorWarning != nil || got.Meta.Locked != nil || len(h.decisions()) != 0 {
				t.Errorf("abuse %+v warning %v lock %+v decisions %v", got.Meta.Abuse, got.Meta.VisitorWarning, got.Meta.Locked, h.decisions())
			}
		})
	}
}

func TestPasswordTextInANoteIsNothing(t *testing.T) {
	s, h := guardedStore(t)
	site, _, _ := s.Create()
	if err := s.SaveFile(site, "notes.txt", strings.NewReader(asksPassword)); err != nil {
		t.Fatal(err)
	}
	if got := reload(t, s, site); got.Meta.Abuse != nil || got.Meta.VisitorWarning != nil || len(h.decisions()) != 0 {
		t.Errorf("abuse %+v decisions %v", got.Meta.Abuse, h.decisions())
	}
}

func TestReviewLiftsTheWarning(t *testing.T) {
	s, _ := guardedStore(t)
	site, _, _ := s.Create()
	s.SaveFile(site, "index.html", strings.NewReader(asksPassword))
	if cleared, err := s.ClearFindings(site, shown(t, s, site)); err != nil || !cleared {
		t.Fatal(cleared, err)
	}
	if got := reload(t, s, site); got.Meta.VisitorWarning != nil {
		t.Fatal("the warning outlived the review")
	}
	s.SaveFile(site, "copy.html", strings.NewReader(asksPassword))
	if got := reload(t, s, site); got.Meta.VisitorWarning != nil {
		t.Error("the reviewed bytes are warned about again")
	}
	s.SaveFile(site, "index.html", strings.NewReader(asksPassword+" "))
	if got := reload(t, s, site); got.Meta.VisitorWarning == nil {
		t.Error("other bytes must warn again")
	}
}

func TestUnlockLiftsTheWarning(t *testing.T) {
	s, _ := guardedStore(t)
	site, _, _ := s.Create()
	s.SaveFile(site, "index.html", strings.NewReader(loginOnly))
	if _, err := s.SetLock(site, nil); err != nil {
		t.Fatal(err)
	}
	if got := reload(t, s, site); got.Meta.Locked != nil || got.Meta.VisitorWarning != nil {
		t.Errorf("lock %+v warning %v", got.Meta.Locked, got.Meta.VisitorWarning)
	}
}

// Dismissing a page as a flag says nothing about a warning.
func TestReviewedFlagStillWarns(t *testing.T) {
	s, _ := guardedStore(t)
	site, _, _ := s.Create()
	page := asksPassword + `<a href="upi://pay?pa=shop@okaxis">UPI</a>`
	s.SaveFile(site, "notes.txt", strings.NewReader(page))
	if cleared, _ := s.ClearFindings(site, shown(t, s, site)); !cleared {
		t.Fatal("the note was not flagged")
	}
	s.SaveFile(site, "index.html", strings.NewReader(page))
	if got := reload(t, s, site); got.Meta.VisitorWarning == nil {
		t.Error("no warning")
	}
}

// Findings are bounded and the oldest go first; the warning is not one.
func TestWarningSurvivesAFloodOfFlags(t *testing.T) {
	s, _ := guardedStore(t)
	site, _, _ := s.Create()
	s.SaveFile(site, "index.html", strings.NewReader(asksPassword))
	for i := range maxFindings + 1 {
		s.SaveFile(site, fmt.Sprintf("%d.html", i), strings.NewReader(`<a href="upi://pay?pa=x">x</a>`))
	}
	if got := reload(t, s, site); got.Meta.VisitorWarning == nil {
		t.Error("flags pushed the warning out")
	}
}

func TestRecheckWarning(t *testing.T) {
	s, _ := guardedStore(t)
	site, _, _ := s.Create()
	s.SaveFile(site, "a.html", strings.NewReader(`<a href="upi://pay?pa=x">x</a>`))
	s.SaveFile(site, "login.html", strings.NewReader(asksPassword))
	if lifted, err := s.RecheckWarning(site); err != nil || lifted {
		t.Fatal("lifted while the page still asks for a password", err)
	}
	if err := os.Remove(filepath.Join(site.ContentDir(), "login.html")); err != nil {
		t.Fatal(err)
	}
	if lifted, err := s.RecheckWarning(site); err != nil || !lifted {
		t.Fatal(lifted, err)
	}
	got := reload(t, s, site)
	if got.Meta.VisitorWarning != nil {
		t.Error("still warned")
	}
	if f := got.Meta.Abuse.Findings; len(f) != 1 || f[0].Rule != "upi-deeplink" {
		t.Errorf("the warning's findings go, the others stay: %+v", f)
	}
	if lifted, _ := s.RecheckWarning(site); lifted {
		t.Error("nothing left to lift")
	}
}
