package store

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/provenance"
)

const testSiteB = "bbbbbbbbbbbbbbbbbbbbbbbbbb"

// aTest is a valid test against the site other.
func aTest(other string) Test {
	return Test{
		ID:        "k3x9ab",
		StartedAt: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC),
		Goal:      AnalyticsGoal{Name: "Enquiry sent", Type: "event", Value: "sitebin:form"},
		Versions:  []TestVersion{{Key: "b", Site: other, Share: 50}},
	}
}

// startedTest is two sites of one owner with a test running between them.
func startedTest(t *testing.T, s *Store) (a, b *Site) {
	t.Helper()
	a, b = ownSite(t, s, "acct"), ownSite(t, s, "acct")
	if err := s.StartTest(a, b, aTest(b.ViewID), nil); err != nil {
		t.Fatal(err)
	}
	return a, b
}

// betweenTheWrites runs fn after StartTest wrote the other site and before
// it writes the site itself.
func betweenTheWrites(t *testing.T, fn func()) {
	t.Helper()
	ran := false
	onTestHint = func() { ran = true; fn() }
	t.Cleanup(func() {
		onTestHint = nil
		if !ran {
			t.Error("StartTest never came to its second write")
		}
	})
}

func TestTestFieldsRoundTrip(t *testing.T) {
	ended := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	yes := true
	want := aTest(testSiteB)
	want.EndedAt, want.Outcome, want.Ending = &ended, "a", "b" // both, to see both written
	b, err := EncodeMeta(Meta{ID: "x", Test: &want, TestOf: testSiteB, QuotaABTests: &yes})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"test": {`, `"id": "k3x9ab"`, `"started_at"`, `"ended_at"`, `"outcome": "a"`, `"ending": "b"`, `"goal": {`,
		`"versions": [`, `"key": "b"`, `"site": "` + testSiteB + `"`, `"share": 50`, `"test_of": "` + testSiteB + `"`, `"quota_ab_tests": true`} {
		if !bytes.Contains(b, []byte(key)) {
			t.Errorf("meta.json lacks %s:\n%s", key, b)
		}
	}
	m, err := DecodeMeta(b)
	if err != nil {
		t.Fatal(err)
	}
	if m.Test == nil || !reflect.DeepEqual(*m.Test, want) || m.TestOf != testSiteB || m.QuotaABTests == nil || !*m.QuotaABTests {
		t.Fatalf("got %+v, %q, %v", m.Test, m.TestOf, m.QuotaABTests)
	}
}

func TestMetaWithoutATestStaysAsItWas(t *testing.T) {
	m, err := DecodeMeta([]byte(`{"id":"x","mode":"webserver"}`))
	if err != nil {
		t.Fatal(err)
	}
	if m.Test != nil || m.TestOf != "" || m.QuotaABTests != nil {
		t.Fatalf("got %+v, %q, %v", m.Test, m.TestOf, m.QuotaABTests)
	}
	b, err := EncodeMeta(m)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"test"`, `"test_of"`, `"quota_ab_tests"`} {
		if bytes.Contains(b, []byte(key)) {
			t.Errorf("meta.json gained %s:\n%s", key, b)
		}
	}
	// A running test says nothing about an end it has not had.
	run := aTest(testSiteB)
	if b, err = EncodeMeta(Meta{Test: &run}); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte("ended_at")) || bytes.Contains(b, []byte("outcome")) || bytes.Contains(b, []byte("ending")) {
		t.Errorf("a running test names an end:\n%s", b)
	}
}

func TestTestRunningAndOther(t *testing.T) {
	var none *Test
	if none.Running() {
		t.Error("no test runs")
	}
	if v, ok := none.Other(); ok {
		t.Errorf("no test names %+v", v)
	}
	run := aTest(testSiteB)
	if !run.Running() {
		t.Error("a test without an end runs")
	}
	if v, ok := run.Other(); !ok || v.Site != testSiteB || v.Share != 50 {
		t.Errorf("Other = %+v, %v", v, ok)
	}
	run.EndedAt = &run.StartedAt
	if run.Running() {
		t.Error("an ended test does not run")
	}
	if _, ok := run.Other(); !ok {
		t.Error("an ended test still names its other version")
	}
	run.Versions = nil
	if _, ok := run.Other(); ok {
		t.Error("a test without versions has no other one")
	}
}

func TestTestValidate(t *testing.T) {
	for _, tc := range []struct {
		name string
		mod  func(x *Test)
		ok   bool
	}{
		{"valid", func(x *Test) {}, true},
		{"share 10", func(x *Test) { x.Versions[0].Share = 10 }, true},
		{"share 20", func(x *Test) { x.Versions[0].Share = 20 }, true},
		{"share 0", func(x *Test) { x.Versions[0].Share = 0 }, false},
		{"share 30", func(x *Test) { x.Versions[0].Share = 30 }, false},
		{"share 100", func(x *Test) { x.Versions[0].Share = 100 }, false},
		{"no version", func(x *Test) { x.Versions = nil }, false},
		{"two versions", func(x *Test) { x.Versions = append(x.Versions, x.Versions[0]) }, false},
		{"key a", func(x *Test) { x.Versions[0].Key = "a" }, false},
		{"key c", func(x *Test) { x.Versions[0].Key = "c" }, false},
		{"no site", func(x *Test) { x.Versions[0].Site = "" }, false},
		{"a path as the site", func(x *Test) { x.Versions[0].Site = "../../etc/passwd" }, false},
		{"id too short", func(x *Test) { x.ID = "k3x9a" }, false},
		{"id too long", func(x *Test) { x.ID = "k3x9abc" }, false},
		{"id in capitals", func(x *Test) { x.ID = "K3X9AB" }, false},
		{"id with a line end", func(x *Test) { x.ID = "k3x9ab\n" }, false},
		{"no id", func(x *Test) { x.ID = "" }, false},
		{"bad goal", func(x *Test) { x.Goal.Type = "click" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := aTest(testSiteB)
			tc.mod(&x)
			if err := x.Validate(); (err == nil) != tc.ok {
				t.Fatalf("Validate = %v, want ok %v", err, tc.ok)
			}
		})
	}
}

func TestValidTestGoal(t *testing.T) {
	for _, tc := range []struct {
		name string
		g    AnalyticsGoal
		ok   bool
	}{
		{"event without an id", AnalyticsGoal{Name: "Sent", Type: "event", Value: "sitebin:form"}, true},
		{"path of a saved goal", AnalyticsGoal{ID: "g1", Name: "Thanks", Type: "path", Value: "/thanks/*"}, true},
		{"name of 100 characters", AnalyticsGoal{Name: strings.Repeat("ü", 100), Type: "event", Value: "e"}, true},
		{"name of 101 characters", AnalyticsGoal{Name: strings.Repeat("n", 101), Type: "event", Value: "e"}, false},
		{"no name", AnalyticsGoal{Type: "event", Value: "e"}, false},
		{"id no saved goal can have", AnalyticsGoal{ID: "a b", Name: "n", Type: "event", Value: "e"}, false},
		{"path without a slash", AnalyticsGoal{Name: "n", Type: "path", Value: "thanks"}, false},
		{"event without a name", AnalyticsGoal{Name: "n", Type: "event"}, false},
		{"unknown type", AnalyticsGoal{Name: "n", Type: "click", Value: "e"}, false},
	} {
		if err := ValidTestGoal(tc.g); (err == nil) != tc.ok {
			t.Errorf("%s: ValidTestGoal = %v, want ok %v", tc.name, err, tc.ok)
		}
	}
}

func TestStartTestWritesBothSites(t *testing.T) {
	s := newTestStore(t)
	a, b := ownSite(t, s, "acct"), ownSite(t, s, "acct")
	changedB := b.Meta.UpdatedAt
	want := aTest(b.ViewID)
	if err := s.StartTest(a, b, want, nil); err != nil {
		t.Fatal(err)
	}
	got := reload(t, s, a)
	if got.Meta.Test == nil || !reflect.DeepEqual(*got.Meta.Test, want) || got.Meta.TestOf != "" {
		t.Fatalf("a has %+v, test_of %q", got.Meta.Test, got.Meta.TestOf)
	}
	if !a.Meta.Test.Running() {
		t.Error("the caller's site does not show the test")
	}
	other := reload(t, s, b)
	if other.Meta.TestOf != a.ViewID || other.Meta.Test != nil {
		t.Fatalf("b has test_of %q, test %+v", other.Meta.TestOf, other.Meta.Test)
	}
	if !other.Meta.UpdatedAt.Equal(changedB) {
		t.Error("starting a test on another site counts as a change of this one")
	}
	// What the caller does with its value afterwards is not the store's.
	want.Versions[0].Share = 10
	if a.Meta.Test.Versions[0].Share != 50 {
		t.Error("the stored test shares memory with the caller's")
	}
}

func TestStartTestBeginsRunningNow(t *testing.T) {
	s := newTestStore(t)
	a, b := ownSite(t, s, ""), ownSite(t, s, "") // without accounts nobody owns either
	x := aTest(b.ViewID)
	past := x.StartedAt
	x.StartedAt, x.EndedAt, x.Outcome = time.Time{}, &past, "b"
	before := time.Now().UTC()
	if err := s.StartTest(a, b, x, nil); err != nil {
		t.Fatal(err)
	}
	got := reload(t, s, a).Meta.Test
	if !got.Running() || got.Outcome != "" || got.StartedAt.Before(before) || got.StartedAt.After(time.Now()) {
		t.Fatalf("got %+v", got)
	}
}

func TestStartTestRefusesWhatIsNoTest(t *testing.T) {
	s := newTestStore(t)
	a, b, c := ownSite(t, s, "acct"), ownSite(t, s, "acct"), ownSite(t, s, "acct")
	bad := aTest(b.ViewID)
	bad.Versions[0].Share = 33
	for name, start := range map[string]func() error{
		"an invalid test":         func() error { return s.StartTest(a, b, bad, nil) },
		"a site against itself":   func() error { return s.StartTest(a, a, aTest(a.ViewID), nil) },
		"a test naming another b": func() error { return s.StartTest(a, b, aTest(c.ViewID), nil) },
	} {
		if err := start(); err == nil {
			t.Errorf("%s was started", name)
		}
	}
	for _, site := range []*Site{a, b, c} {
		if m := reload(t, s, site).Meta; m.Test != nil || m.TestOf != "" {
			t.Errorf("a refused start left %+v, %q", m.Test, m.TestOf)
		}
	}
}

func TestStartTestRefusesASecondRunningOne(t *testing.T) {
	s := newTestStore(t)
	a, b := startedTest(t, s)
	c, d := ownSite(t, s, "acct"), ownSite(t, s, "acct")

	// No site of a running test enters another, as either version.
	for name, start := range map[string]func() error{
		"a against a third site": func() error { return s.StartTest(a, c, aTest(c.ViewID), nil) },
		"a against b once more":  func() error { return s.StartTest(a, b, aTest(b.ViewID), nil) },
		"a third site against b": func() error { return s.StartTest(c, b, aTest(b.ViewID), nil) },
		"a third site against a": func() error { return s.StartTest(c, a, aTest(a.ViewID), nil) },
		"b against a third site": func() error { return s.StartTest(b, d, aTest(d.ViewID), nil) },
	} {
		if err := start(); !errors.Is(err, ErrTestRunning) {
			t.Errorf("%s: %v, want ErrTestRunning", name, err)
		}
	}
	if m := reload(t, s, a).Meta; !m.Test.Running() || m.TestOf != "" {
		t.Errorf("a has %+v, %q", m.Test, m.TestOf)
	}
	if m := reload(t, s, b).Meta; m.Test != nil || m.TestOf != a.ViewID {
		t.Errorf("b has %+v, %q", m.Test, m.TestOf)
	}
	for _, site := range []*Site{c, d} {
		if m := reload(t, s, site).Meta; m.Test != nil || m.TestOf != "" {
			t.Errorf("a refused start left %+v, %q", m.Test, m.TestOf)
		}
	}
}

func TestStartTestReplacesAnEndedOne(t *testing.T) {
	s := newTestStore(t)
	a, b := startedTest(t, s)
	if err := s.EndTest(a, "k3x9ab", "a", nil); err != nil {
		t.Fatal(err)
	}
	c := ownSite(t, s, "acct")
	next := aTest(c.ViewID)
	next.ID = "q7m2zd"
	if err := s.StartTest(a, c, next, nil); err != nil {
		t.Fatal(err)
	}
	got := reload(t, s, a).Meta.Test
	if !got.Running() || got.ID != "q7m2zd" || got.Outcome != "" || got.Versions[0].Site != c.ViewID {
		t.Fatalf("got %+v", got)
	}
	// The site of the ended test is free for one of its own.
	d := ownSite(t, s, "acct")
	if err := s.StartTest(b, d, aTest(d.ViewID), nil); err != nil {
		t.Fatal(err)
	}
}

func TestStartTestRefusesALockedSite(t *testing.T) {
	for _, which := range []string{"a", "b"} {
		t.Run(which, func(t *testing.T) {
			s := newTestStore(t)
			a, b := ownSite(t, s, "acct"), ownSite(t, s, "acct")
			held := map[string]*Site{"a": a, "b": b}[which]
			if _, err := s.SetLock(reload(t, s, held), &SiteLock{By: LockByAdmin}); err != nil {
				t.Fatal(err)
			}
			err := s.StartTest(a, b, aTest(b.ViewID), nil)
			if !errors.Is(err, ErrLocked) {
				t.Fatalf("got %v, want ErrLocked", err)
			}
			if got := errors.Is(err, ErrOtherSite); got != (which == "b") {
				t.Errorf("about the other site: %v (%v)", got, err)
			}
			for _, site := range []*Site{a, b} {
				if m := reload(t, s, site).Meta; m.Test != nil || m.TestOf != "" {
					t.Errorf("a refused start left %+v, %q", m.Test, m.TestOf)
				}
			}
		})
	}
}

// A deleted site some of which is still there is gone for a test, not locked:
// nobody can unlock it.
func TestStartTestRefusesADeletedSite(t *testing.T) {
	for _, which := range []string{"a", "b"} {
		t.Run(which, func(t *testing.T) {
			s := newTestStore(t)
			a, b := ownSite(t, s, "acct"), ownSite(t, s, "acct")
			notWhole(t, s, map[string]*Site{"a": a, "b": b}[which])
			err := s.StartTest(a, b, aTest(b.ViewID), nil)
			if !errors.Is(err, ErrNotFound) || errors.Is(err, ErrLocked) || errors.Is(err, ErrOtherSite) != (which == "b") {
				t.Errorf("got %v, want ErrNotFound, of the other site: %v", err, which == "b")
			}
			for _, site := range []*Site{a, b} {
				if m := reload(t, s, site).Meta; m.Test != nil || m.TestOf != "" {
					t.Errorf("a refused start left %+v, %q", m.Test, m.TestOf)
				}
			}
		})
	}
}

// A site whose delete left something is in no test any more, as if it were
// gone, and nothing of it can be copied. Its last file may take days.
func TestADeletedSiteLeavesItsTest(t *testing.T) {
	t.Run("a", func(t *testing.T) {
		s := newTestStore(t)
		a, b := startedTest(t, s)
		notWhole(t, s, reload(t, s, a))
		if m := reload(t, s, a).Meta; m.Test != nil {
			t.Errorf("the deleted site still runs %+v", m.Test)
		}
		c := ownSite(t, s, "acct")
		if err := s.StartTest(reload(t, s, b), c, aTest(c.ViewID), nil); err != nil {
			t.Errorf("the other site cannot run a test of its own: %v", err)
		}
	})
	t.Run("b", func(t *testing.T) {
		s := newTestStore(t)
		a, b := startedTest(t, s)
		notWhole(t, s, reload(t, s, b))
		if m := reload(t, s, b).Meta; m.TestOf != "" {
			t.Errorf("the deleted site is still the other version for %s", m.TestOf)
		}
		if err := s.HoldStill(b, func(Meta) error { t.Error("it is held still"); return nil }); !errors.Is(err, ErrNotFound) {
			t.Errorf("HoldStill = %v, want ErrNotFound", err)
		}
		if err := s.EndTest(reload(t, s, a), "k3x9ab", "a", nil); err != nil {
			t.Errorf("the test cannot be ended: %v", err)
		}
	})
}

func TestStartTestRefusesAnotherOwner(t *testing.T) {
	s := newTestStore(t)
	a, b := ownSite(t, s, "acct"), ownSite(t, s, "someone")
	if err := s.StartTest(a, b, aTest(b.ViewID), nil); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("two owners: %v, want ErrNotOwner", err)
	}
	// The caller was checked against the owner it loaded: both sites going to
	// one new owner meanwhile is no permission to test on them.
	c, d := ownSite(t, s, "acct"), ownSite(t, s, "acct")
	for _, site := range []*Site{c, d} {
		if _, err := s.TransferOwner(reload(t, s, site), "acct", "someone", nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.StartTest(c, d, aTest(d.ViewID), nil); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("transferred together: %v, want ErrNotOwner", err)
	}
	for _, site := range []*Site{a, b, c, d} {
		if m := reload(t, s, site).Meta; m.Test != nil || m.TestOf != "" {
			t.Errorf("a refused start left %+v, %q", m.Test, m.TestOf)
		}
	}
}

// The two sites have a lock each, so either can change between the writes:
// the second one looks at both again.
func TestStartTestLooksAgainBeforeTheSecondWrite(t *testing.T) {
	give := func(s *Store, site *Site) error {
		_, err := s.TransferOwner(site, "acct", "someone", nil, nil)
		return err
	}
	lock := func(s *Store, site *Site) error {
		_, err := s.SetLock(site, &SiteLock{By: LockByAdmin})
		return err
	}
	for _, tc := range []struct {
		name string
		do   func(s *Store, a, b *Site) error
		want error
	}{
		{"a transferred", func(s *Store, a, b *Site) error { return give(s, a) }, ErrNotOwner},
		{"b transferred", func(s *Store, a, b *Site) error { return give(s, b) }, ErrNotOwner},
		{"a locked", func(s *Store, a, b *Site) error { return lock(s, a) }, ErrLocked},
		{"b locked", func(s *Store, a, b *Site) error { return lock(s, b) }, ErrLocked},
		{"b deleted", func(s *Store, a, b *Site) error { return s.Delete(b) }, ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			a, b := ownSite(t, s, "acct"), ownSite(t, s, "acct")
			betweenTheWrites(t, func() {
				if err := tc.do(s, reload(t, s, a), reload(t, s, b)); err != nil {
					t.Error(err)
				}
			})
			err := s.StartTest(a, b, aTest(b.ViewID), nil)
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if got := errors.Is(err, ErrOtherSite); got != strings.HasPrefix(tc.name, "b ") {
				t.Errorf("about the other site: %v (%v)", got, err)
			}
			if m := reload(t, s, a).Meta; m.Test != nil {
				t.Errorf("the test was started: %+v", m.Test)
			}
		})
	}
}

// The caller's own question is asked of each site whenever it is looked at,
// with the meta as it is then, and before anything else is said about the
// site: whoever lost it is not told that it is locked by now.
func TestStartTestAsksItsCallerAboutBothSites(t *testing.T) {
	refused := errors.New("no longer yours")
	for _, tc := range []struct {
		name    string
		which   string
		between bool // it is refused only once the other site has its hint
	}{
		{"the site", "a", false},
		{"the other site", "b", false},
		{"the site, between the writes", "a", true},
		{"the other site, between the writes", "b", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			a, b := ownSite(t, s, "acct"), ownSite(t, s, "acct")
			site := map[string]*Site{"a": a, "b": b}[tc.which]
			lose := func() {
				if err := s.Update(reload(t, s, site), func(m *Meta) error { m.EditPasswordHash = "changed"; return nil }); err != nil {
					t.Error(err)
				}
				if _, err := s.SetLock(reload(t, s, site), &SiteLock{By: LockByAdmin}); err != nil {
					t.Error(err)
				}
			}
			if tc.between {
				betweenTheWrites(t, lose)
			} else {
				lose()
			}
			err := s.StartTest(a, b, aTest(b.ViewID), func(viewID string, m *Meta) error {
				if m.EditPasswordHash != "changed" {
					return nil
				}
				if viewID != site.ViewID {
					t.Errorf("asked about %s with the meta of %s", viewID, site.ViewID)
				}
				return refused
			})
			if !errors.Is(err, refused) || errors.Is(err, ErrOtherSite) != (tc.which == "b") {
				t.Fatalf("got %v", err)
			}
			if m := reload(t, s, a).Meta; m.Test != nil {
				t.Errorf("the test was started: %+v", m.Test)
			}
			if got := reload(t, s, b).Meta.TestOf; got != "" && !tc.between {
				t.Errorf("a refused start left test_of %q", got)
			}
		})
	}
}

func TestStartTestWithADeletedOtherSite(t *testing.T) {
	s := newTestStore(t)
	a, b := ownSite(t, s, "acct"), ownSite(t, s, "acct")
	if err := s.Delete(reload(t, s, b)); err != nil {
		t.Fatal(err)
	}
	if err := s.StartTest(a, b, aTest(b.ViewID), nil); !errors.Is(err, ErrNotFound) || !errors.Is(err, ErrOtherSite) {
		t.Fatalf("got %v, want ErrNotFound about the other site", err)
	}
}

func TestStartTestOnADeletedSiteLeavesTheOtherAlone(t *testing.T) {
	s := newTestStore(t)
	a, b := ownSite(t, s, "acct"), ownSite(t, s, "acct")
	if err := s.Delete(reload(t, s, a)); err != nil {
		t.Fatal(err)
	}
	if err := s.StartTest(a, b, aTest(b.ViewID), nil); !errors.Is(err, ErrNotFound) || errors.Is(err, ErrOtherSite) {
		t.Fatalf("got %v, want ErrNotFound about the site itself", err)
	}
	if got := reload(t, s, b).Meta.TestOf; got != "" {
		t.Errorf("a refused start left test_of %q", got)
	}
}

// A start cut off between its writes leaves a hint nobody confirms.
func TestStartTestCutOffHarmsNothing(t *testing.T) {
	s := newTestStore(t)
	a, b := ownSite(t, s, "acct"), ownSite(t, s, "acct")
	betweenTheWrites(t, func() {
		if err := s.Delete(reload(t, s, a)); err != nil {
			t.Error(err)
		}
	})
	if err := s.StartTest(a, b, aTest(b.ViewID), nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v, want ErrNotFound", err)
	}
	if _, err := os.Stat(a.Dir()); !os.IsNotExist(err) {
		t.Errorf("the deleted site's folder is back: %v", err)
	}
	left := reload(t, s, b)
	if left.Meta.TestOf != a.ViewID || left.Meta.Test != nil {
		t.Fatalf("b has test_of %q, test %+v", left.Meta.TestOf, left.Meta.Test)
	}
	onTestHint = func() {} // the starts below are not cut off

	// The site is as usable as before: as the site of a test, as the other
	// version of one, and to delete.
	c := ownSite(t, s, "acct")
	if err := s.StartTest(left, c, aTest(c.ViewID), nil); err != nil {
		t.Fatalf("a test on it: %v", err)
	}
	if err := s.EndTest(left, "k3x9ab", "a", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.StartTest(c, left, aTest(left.ViewID), nil); err != nil {
		t.Fatalf("a test against it: %v", err)
	}
	if got := reload(t, s, left).Meta.TestOf; got != c.ViewID {
		t.Errorf("test_of = %q, want %q", got, c.ViewID)
	}
	if err := s.Delete(left); err != nil {
		t.Fatal(err)
	}
}

func TestStartTestDoesNotGuessAboutAnUnreadableSite(t *testing.T) {
	s := newTestStore(t)
	a, b := startedTest(t, s)
	c := ownSite(t, s, "acct")
	if err := os.WriteFile(filepath.Join(a.Dir(), "meta.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Whether b is in a's test cannot be read now, so it may be.
	if err := s.StartTest(c, b, aTest(b.ViewID), nil); err == nil {
		t.Fatal("a test was started against a site that may be in another one")
	}
	if got := reload(t, s, b).Meta.TestOf; got != a.ViewID {
		t.Errorf("test_of = %q, want %q", got, a.ViewID)
	}
}

func TestStartTestAtTheSameTimeStartsOne(t *testing.T) {
	s := newTestStore(t)
	a := ownSite(t, s, "acct")
	const n = 8
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		b := ownSite(t, s, "acct")
		mine := reload(t, s, a)
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = s.StartTest(mine, b, aTest(b.ViewID), nil)
		}()
	}
	wg.Wait()
	started := 0
	for _, err := range errs {
		switch {
		case err == nil:
			started++
		case !errors.Is(err, ErrTestRunning):
			t.Errorf("got %v, want ErrTestRunning", err)
		}
	}
	if started != 1 {
		t.Fatalf("%d tests started on one site", started)
	}
}

// forgetTests puts sites back to where no test ever ran.
func forgetTests(t *testing.T, s *Store, sites ...*Site) {
	t.Helper()
	for _, site := range sites {
		if err := s.UpdateObserved(site, func(m *Meta) error { m.Test, m.TestOf = nil, ""; return nil }); err != nil {
			t.Fatal(err)
		}
	}
}

// Of two starts at once that share a site, in whatever part it plays, one
// starts and the other is refused.
func TestStartTestsThatShareASiteStartOne(t *testing.T) {
	const rounds = 30
	type pair struct{ a, b int }
	for name, starts := range map[string][2]pair{
		"the same other version": {{0, 1}, {2, 1}},
		"a chain":                {{0, 1}, {1, 2}},
		"each against the other": {{0, 1}, {1, 0}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestStore(t)
			sites := []*Site{ownSite(t, s, "acct"), ownSite(t, s, "acct"), ownSite(t, s, "acct")}
			both, neither, noHint := 0, 0, 0
			for range rounds {
				forgetTests(t, s, sites...)
				var errs [2]error
				var wg sync.WaitGroup
				gate := make(chan struct{})
				for i, p := range starts {
					a, b := reload(t, s, sites[p.a]), reload(t, s, sites[p.b])
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-gate
						errs[i] = s.StartTest(a, b, aTest(b.ViewID), nil)
					}()
				}
				close(gate)
				wg.Wait()
				started := 0
				for i, err := range errs {
					switch {
					case err == nil:
						started++
						if reload(t, s, sites[starts[i].b]).Meta.TestOf != sites[starts[i].a].ViewID {
							noHint++
						}
					case !errors.Is(err, ErrTestRunning):
						t.Fatalf("got %v, want ErrTestRunning", err)
					}
				}
				switch started {
				case 0:
					neither++
				case 2:
					both++
				}
			}
			if len(s.testLocks) != 0 {
				t.Errorf("%d test locks are left behind", len(s.testLocks))
			}
			if both+neither+noHint != 0 {
				t.Errorf("of %d rounds: both started in %d, neither in %d; %d tests without the hint on the other site", rounds, both, neither, noHint)
			}
		})
	}
}

// The next test may start the moment the last one ended: ending it must not
// take the hint the new one just wrote.
func TestStartTestWhileTheLastOneEndsKeepsItsHint(t *testing.T) {
	const rounds = 200
	s := newTestStore(t)
	a, b := ownSite(t, s, "acct"), ownSite(t, s, "acct")
	first, next := aTest(b.ViewID), aTest(b.ViewID)
	next.ID = "q7m2zd"
	noHint := 0
	for range rounds {
		forgetTests(t, s, a, b)
		if err := s.StartTest(a, b, first, nil); err != nil {
			t.Fatal(err)
		}
		ending, starting := reload(t, s, a), reload(t, s, a)
		other := reload(t, s, b)
		ended := make(chan error, 1)
		go func() { ended <- s.EndTest(ending, first.ID, "a", nil) }()
		err := ErrTestRunning
		for deadline := time.Now().Add(30 * time.Second); errors.Is(err, ErrTestRunning) && time.Now().Before(deadline); {
			// The end tries for its locks now and then (lockUntil): it needs a
			// moment in which nobody holds them.
			time.Sleep(time.Microsecond)
			err = s.StartTest(starting, other, next, nil)
		}
		if err := <-ended; err != nil {
			t.Fatalf("the end: %v", err)
		}
		if err != nil {
			t.Fatalf("the next start: %v", err)
		}
		if m := reload(t, s, a).Meta; !m.Test.Running() || m.Test.ID != next.ID {
			t.Fatalf("a has %+v", m.Test)
		}
		if reload(t, s, b).Meta.TestOf != a.ViewID {
			noHint++
		}
	}
	if noHint != 0 {
		t.Errorf("%d of %d tests run without the hint on the other site", noHint, rounds)
	}
}

// stalledBody is an upload whose body stops arriving until it is released.
type stalledBody struct{ reading, release chan struct{} }

func (r stalledBody) Read([]byte) (int, error) {
	select {
	case <-r.reading:
	default:
		close(r.reading)
	}
	<-r.release
	return 0, io.EOF
}

// An upload holds its site's lock for as long as its body streams. A start
// that waits for it holds up nobody else's.
func TestStartTestWaitsOnlyForItsOwnSites(t *testing.T) {
	waitForSites(t, time.Minute)
	s := newTestStore(t)
	busyA, busyB := ownSite(t, s, "slow"), ownSite(t, s, "slow")
	body := stalledBody{make(chan struct{}), make(chan struct{})}
	uploaded, waited := make(chan error, 1), make(chan error, 1)
	upload := reload(t, s, busyB)
	go func() { uploaded <- s.SaveFile(upload, "big.bin", body) }()
	select {
	case <-body.reading:
	case err := <-uploaded:
		t.Fatalf("the upload ended before its body: %v", err)
	}
	go func() { waited <- s.StartTest(busyA, busyB, aTest(busyB.ViewID), nil) }()
	time.Sleep(50 * time.Millisecond) // it waits for the upload by now

	a, b := ownSite(t, s, "acct"), ownSite(t, s, "acct")
	done := make(chan error, 1)
	go func() {
		err := s.StartTest(a, b, aTest(b.ViewID), nil)
		if err == nil {
			err = s.EndTest(a, "k3x9ab", "a", nil)
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(10 * time.Second):
		t.Error("a test on other sites waits for this upload too")
	}
	ending := map[string]chan error{"the upload": uploaded, "the start that waited for it": waited}
	select {
	case err := <-waited:
		t.Errorf("the start on the busy site did not wait: %v", err)
		delete(ending, "the start that waited for it") // its one answer is read
	default:
	}
	close(body.release)
	for what, ch := range ending {
		select {
		case err := <-ch:
			if err != nil {
				t.Errorf("%s: %v", what, err)
			}
		case <-time.After(10 * time.Second):
			t.Errorf("%s has not ended, and nothing holds it up any more", what)
		}
	}
}

// waitForSites sets how long a start or an end waits for a busy site.
func waitForSites(t *testing.T, d time.Duration) {
	t.Helper()
	old := testLockWait
	testLockWait = d
	t.Cleanup(func() { testLockWait = old })
}

// uploading runs fn while an upload into site streams: it holds the site's
// lock for as long as its body takes to arrive.
func uploading(t *testing.T, s *Store, site *Site, fn func()) {
	t.Helper()
	body := stalledBody{make(chan struct{}), make(chan struct{})}
	uploaded, target := make(chan error, 1), reload(t, s, site)
	go func() { uploaded <- s.SaveFile(target, "big.bin", body) }()
	select {
	case <-body.reading:
	case err := <-uploaded:
		t.Fatalf("the upload ended before its body: %v", err)
	}
	fn()
	close(body.release)
	if err := <-uploaded; err != nil {
		t.Errorf("the upload: %v", err)
	}
}

// Whoever starts or ends a test while a site is being written to hears so
// after a moment, with nothing done, rather than after minutes.
func TestABusySiteIsSaidAndNothingWritten(t *testing.T) {
	waitForSites(t, 20*time.Millisecond)
	start := func(s *Store, a, b *Site) error { return s.StartTest(a, b, aTest(b.ViewID), nil) }
	end := func(s *Store, a, b *Site) error { return s.EndTest(a, "k3x9ab", "a", nil) }
	first := func(a, _ *Site) *Site { return a }
	other := func(_, b *Site) *Site { return b }
	for name, c := range map[string]struct {
		do      func(s *Store, a, b *Site) error
		busy    func(a, b *Site) *Site
		running bool
	}{
		"a start while the site is written to":       {start, first, false},
		"a start while the other site is written to": {start, other, false},
		"an end while the site is written to":        {end, first, true},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestStore(t)
			a, b := ownSite(t, s, "acct"), ownSite(t, s, "acct")
			if c.running {
				if err := start(s, a, b); err != nil {
					t.Fatal(err)
				}
			}
			uploading(t, s, c.busy(a, b), func() {
				if err := c.do(s, a, b); !errors.Is(err, ErrTestBusy) {
					t.Errorf("got %v, want ErrTestBusy", err)
				}
				if got := reload(t, s, a).Meta.Test.Running(); got != c.running {
					t.Errorf("running %v, want %v as before", got, c.running)
				}
			})
			if err := c.do(s, a, b); err != nil {
				t.Errorf("once nothing is written any more: %v", err)
			}
		})
	}
}

// The end is written on the site alone. The other one may be busy for minutes:
// its hint then stays, and is ignored like any that nobody confirms.
func TestEndTestDoesNotWaitForTheOtherSite(t *testing.T) {
	waitForSites(t, time.Minute)
	s := newTestStore(t)
	a, b := startedTest(t, s)
	c := ownSite(t, s, "acct")
	uploading(t, s, b, func() {
		began := time.Now()
		if err := s.EndTest(a, "k3x9ab", "a", nil); err != nil {
			t.Fatal(err)
		}
		if took := time.Since(began); took > 10*time.Second {
			t.Errorf("the end waited %v for the other site's upload", took)
		}
		if reload(t, s, a).Meta.Test.Running() {
			t.Error("the test still runs")
		}
		if of, err := s.RunningTestOf(b.ViewID, reload(t, s, b).Meta.TestOf); of != nil || err != nil {
			t.Errorf("the other site is still in a test: %v, %v", of, err)
		}
	})
	if err := s.StartTest(b, c, aTest(c.ViewID), nil); err != nil {
		t.Errorf("the other site cannot start a test of its own: %v", err)
	}
}

// A start or an end that waits for one on the same site gives up as well.
func TestATestWaitsBrieflyForTheLastOne(t *testing.T) {
	waitForSites(t, 20*time.Millisecond)
	s := newTestStore(t)
	a, b := startedTest(t, s)
	c, d := ownSite(t, s, "acct"), ownSite(t, s, "acct")
	for _, held := range [][2]string{{a.ViewID, d.ViewID}, {b.ViewID, d.ViewID}} {
		unlock, ok := s.lockTests(held[0], held[1], time.Time{})
		if !ok {
			t.Fatal("nobody holds these locks")
		}
		if err := s.EndTest(a, "k3x9ab", "a", nil); !errors.Is(err, ErrTestBusy) {
			t.Errorf("an end: %v, want ErrTestBusy", err)
		}
		if err := s.StartTest(c, d, aTest(d.ViewID), nil); !errors.Is(err, ErrTestBusy) {
			t.Errorf("a start: %v, want ErrTestBusy", err)
		}
		unlock()
	}
	if n := len(s.testLocks); n != 0 {
		t.Errorf("%d locks are kept, and nobody holds or waits for one", n)
	}
	if err := s.EndTest(a, "k3x9ab", "a", nil); err != nil {
		t.Error(err)
	}
	if err := s.StartTest(c, d, aTest(d.ViewID), nil); err != nil {
		t.Error(err)
	}
}

// A test binds the sites of one owner. A site that went to another owner alone
// is free for a test of theirs, as either version, and the one it left behind
// can still be ended.
func TestAnotherOwnersTestBindsNobody(t *testing.T) {
	give := func(t *testing.T, s *Store, site *Site) *Site {
		t.Helper()
		got := reload(t, s, site)
		if _, err := s.TransferOwner(got, "acct", "someone", nil, nil); err != nil {
			t.Fatal(err)
		}
		return reload(t, s, site)
	}
	for name, start := range map[string]func(s *Store, site, third *Site) error{
		"as the site":       func(s *Store, site, third *Site) error { return s.StartTest(site, third, aTest(third.ViewID), nil) },
		"as the other site": func(s *Store, site, third *Site) error { return s.StartTest(third, site, aTest(site.ViewID), nil) },
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestStore(t)
			a, b := startedTest(t, s)
			third := ownSite(t, s, "someone")
			b = give(t, s, b)
			if in, err := s.InRunningTest(b); in || err != nil {
				t.Errorf("the site of the new owner is in a test: %v, %v", in, err)
			}
			if err := start(s, b, third); err != nil {
				t.Fatalf("the new owner's own test: %v", err)
			}
			if in, err := s.InRunningTest(reload(t, s, b)); !in || err != nil {
				t.Errorf("the site is in its new owner's test: %v, %v", in, err)
			}
			if !reload(t, s, a).Meta.Test.Running() {
				t.Error("the test it left was ended")
			}
			if err := s.EndTest(a, "k3x9ab", "a", nil); err != nil {
				t.Errorf("the first owner cannot end the test: %v", err)
			}
			if in, err := s.InRunningTest(reload(t, s, b)); !in || err != nil {
				t.Errorf("ending the old test took the site out of the new one: %v, %v", in, err)
			}
		})
	}
	t.Run("the site went alone", func(t *testing.T) {
		s := newTestStore(t)
		a, b := startedTest(t, s)
		third := ownSite(t, s, "acct")
		a = give(t, s, a)
		if err := s.StartTest(third, b, aTest(b.ViewID), nil); err != nil {
			t.Errorf("the site that stayed behind is still taken: %v", err)
		}
		if err := s.EndTest(a, "k3x9ab", "a", nil); err != nil {
			t.Errorf("the new owner cannot end the test: %v", err)
		}
	})
}

func TestInRunningTest(t *testing.T) {
	s := newTestStore(t)
	a, b := startedTest(t, s)
	third := ownSite(t, s, "acct")
	want := func(when string, wantA, wantB, wantThird bool) {
		t.Helper()
		for site, want := range map[*Site]bool{a: wantA, b: wantB, third: wantThird} {
			if in, err := s.InRunningTest(reload(t, s, site)); in != want || err != nil {
				t.Errorf("%s: %v, %v; want %v", when, in, err, want)
			}
		}
	}
	want("running", true, true, false)
	if err := s.EndTest(a, "k3x9ab", "a", nil); err != nil {
		t.Fatal(err)
	}
	want("ended", false, false, false)
}

// Two calls may name the same two sites in opposite order: A is tested against
// B while a test of B against A ends. Neither may hold what the other waits for.
func TestLockTestsInEitherOrderNeverBlocks(t *testing.T) {
	s := newTestStore(t)
	done := make(chan struct{}, 2)
	for _, v := range [][2]string{{"a", "b"}, {"b", "a"}} {
		go func() {
			for range 20_000 {
				unlock, _ := s.lockTests(v[0], v[1], time.Time{})
				unlock()
			}
			done <- struct{}{}
		}()
	}
	limit := time.After(10 * time.Second)
	for range 2 {
		select {
		case <-done:
		case <-limit:
			t.Fatal("two calls that name the same sites in opposite order block each other")
		}
	}
}

// The hint on the other site counts only while the site it names runs a test
// against it: every reader of a hint asks RunningTestOf.
func TestRunningTestOf(t *testing.T) {
	s := newTestStore(t)
	a, b := startedTest(t, s)
	third := ownSite(t, s, "acct")
	named := func(viewID, of string) string {
		t.Helper()
		site, err := s.RunningTestOf(viewID, of)
		if err != nil {
			t.Fatal(err)
		}
		if site == nil {
			return ""
		}
		return site.ViewID
	}
	if got := named(b.ViewID, b.Meta.TestOf); got != a.ViewID {
		t.Errorf("the other version of a running test names %q, want %q", got, a.ViewID)
	}
	for what, of := range map[string]string{"no hint": "", "a site without a test": third.ViewID, "a site that is gone": testSiteB} {
		if got := named(b.ViewID, of); got != "" {
			t.Errorf("%s names %q", what, got)
		}
	}
	if got := named(third.ViewID, a.ViewID); got != "" {
		t.Errorf("a site that %s runs no test against is named as its version", got)
	}
	if err := s.EndTest(a, "k3x9ab", "a", nil); err != nil {
		t.Fatal(err)
	}
	if got := named(b.ViewID, a.ViewID); got != "" {
		t.Error("an ended test still names its site")
	}
	if err := os.WriteFile(filepath.Join(a.dir, "meta.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if site, err := s.RunningTestOf(b.ViewID, a.ViewID); err == nil {
		t.Errorf("a site that cannot be read is an answer: %v", site)
	}
}

func TestEndTestKeepsTheTestAndFreesTheOtherSite(t *testing.T) {
	s := newTestStore(t)
	a, b := startedTest(t, s)
	changedB := reload(t, s, b).Meta.UpdatedAt
	before := time.Now().UTC()
	if err := s.EndTest(a, "k3x9ab", "a", nil); err != nil {
		t.Fatal(err)
	}
	got := reload(t, s, a).Meta.Test
	if got.Running() || got.Outcome != "a" || got.EndedAt.Before(before) || got.EndedAt.After(time.Now()) {
		t.Fatalf("got %+v", got)
	}
	want := aTest(b.ViewID)
	want.EndedAt, want.Outcome = got.EndedAt, "a"
	if !reflect.DeepEqual(*got, want) {
		t.Errorf("ending changed the test: %+v, want %+v", *got, want)
	}
	other := reload(t, s, b)
	if other.Meta.TestOf != "" {
		t.Errorf("b still has test_of %q", other.Meta.TestOf)
	}
	if !other.Meta.UpdatedAt.Equal(changedB) {
		t.Error("ending a test on another site counts as a change of this one")
	}
	// It ended once: a second call finds no running test.
	ended := *got.EndedAt
	if err := s.EndTest(a, "k3x9ab", "b", nil); !errors.Is(err, ErrTestChanged) {
		t.Fatalf("second end: %v, want ErrTestChanged", err)
	}
	if got := reload(t, s, a).Meta.Test; got.Outcome != "a" || !got.EndedAt.Equal(ended) {
		t.Errorf("the second end changed %+v", got)
	}
}

func TestEndTestIsAboutTheTestTheCallerSaw(t *testing.T) {
	s := newTestStore(t)
	plain := ownSite(t, s, "acct")
	if err := s.EndTest(plain, "k3x9ab", "a", nil); !errors.Is(err, ErrTestChanged) {
		t.Errorf("no test: %v, want ErrTestChanged", err)
	}
	a, _ := startedTest(t, s)
	if err := s.EndTest(a, "q7m2zd", "a", nil); !errors.Is(err, ErrTestChanged) {
		t.Errorf("another test: %v, want ErrTestChanged", err)
	}
	for _, outcome := range []string{"", "c", "B"} {
		if err := s.EndTest(a, "k3x9ab", outcome, nil); err == nil {
			t.Errorf("outcome %q was taken", outcome)
		}
	}
	if !reload(t, s, a).Meta.Test.Running() {
		t.Error("a refused end ended the test")
	}
}

func TestEndTestRunsExtraInTheSameWrite(t *testing.T) {
	s := newTestStore(t)
	a, b := startedTest(t, s)

	// Refused by extra: nothing is written, on either site.
	no := errors.New("no")
	err := s.EndTest(a, "k3x9ab", "b", func(m *Meta) error { m.NotFoundPage = "/lost.html"; return no })
	if !errors.Is(err, no) {
		t.Fatalf("got %v, want extra's error", err)
	}
	if m := reload(t, s, a).Meta; !m.Test.Running() || m.NotFoundPage != "" {
		t.Fatalf("a refused end wrote %+v, %q", m.Test, m.NotFoundPage)
	}
	if got := reload(t, s, b).Meta.TestOf; got != a.ViewID {
		t.Fatalf("a refused end cleared test_of: %q", got)
	}

	// It is not asked about a test that is not the caller's.
	if err := s.EndTest(a, "q7m2zd", "b", func(*Meta) error { t.Error("extra ran"); return nil }); !errors.Is(err, ErrTestChanged) {
		t.Fatalf("got %v, want ErrTestChanged", err)
	}

	writes := 0
	s.OnUnitChanged(func(unit string, _ bool) {
		if strings.Contains(unit, a.ViewID) {
			writes++
		}
	})
	err = s.EndTest(a, "k3x9ab", "b", func(m *Meta) error {
		if m.OwnerAccountID != "acct" || !m.Test.Running() {
			t.Errorf("extra sees %q, %+v", m.OwnerAccountID, m.Test)
		}
		m.NotFoundPage, m.SPAFallback = "/lost.html", true
		m.Test = nil // whatever extra does, the end is EndTest's
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if m := reload(t, s, a).Meta; m.Test == nil || m.Test.Running() || m.Test.Outcome != "b" || m.NotFoundPage != "/lost.html" || !m.SPAFallback {
		t.Fatalf("got %+v, %q, %v", m.Test, m.NotFoundPage, m.SPAFallback)
	}
	if writes != 1 {
		t.Errorf("%d writes of the site, want 1", writes)
	}
}

// firstSwap is a replacement of a's one file old.txt with new.txt, nextSwap one
// of whatever a holds.
func firstSwap(t *testing.T, s *Store, a *Site) *Replacement {
	t.Helper()
	if err := s.SaveFile(a, "old.txt", strings.NewReader("a")); err != nil {
		t.Fatal(err)
	}
	return nextSwap(t, s, a)
}

func nextSwap(t *testing.T, s *Store, a *Site) *Replacement {
	t.Helper()
	r, err := s.BeginReplace(a)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Abort)
	if err := r.SaveFile("new.txt", strings.NewReader("b")); err != nil {
		t.Fatal(err)
	}
	return r
}

// The files and the end are one step: whoever ends the test, writes to the
// site or turns the instance into a follower meanwhile comes after both.
func TestCommitEndingTestIsOneStep(t *testing.T) {
	for name, meanwhile := range map[string]func(s *Store, a *Site) error{
		"the test is ended": func(s *Store, a *Site) error {
			if err := s.EndTest(a, "k3x9ab", "a", nil); !errors.Is(err, ErrTestChanged) {
				return errors.Join(errors.New("want ErrTestChanged"), err)
			}
			return nil
		},
		"a file is saved": func(s *Store, a *Site) error { return s.SaveFile(a, "late.txt", strings.NewReader("a")) },
		"the instance becomes a follower": func(s *Store, _ *Site) error {
			s.SetFollower(true)
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestStore(t)
			a, b := startedTest(t, s)
			r, late, done := firstSwap(t, s, a), reload(t, s, a), make(chan error, 1)
			err := r.CommitEndingTest("k3x9ab", func(m *Meta) error {
				if got := fileNames(t, s, a); got != "new.txt" {
					t.Errorf("before the end the files are %s", got)
				}
				go func() { done <- meanwhile(s, late) }()
				select {
				case err := <-done:
					done <- err
					t.Error("it came in between")
				case <-time.After(100 * time.Millisecond):
				}
				m.NotFoundPage, m.SPAFallback, m.Test = "/lost.html", true, nil // the end is not extra's
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := waitFor(t, "what came meanwhile", done); err != nil {
				t.Error(err)
			}
			if !r.Cleared() || !r.Placed() {
				t.Errorf("cleared %v, placed %v", r.Cleared(), r.Placed())
			}
			m := reload(t, s, a).Meta
			if m.Test == nil || m.Test.Running() || m.Test.Outcome != "b" || m.NotFoundPage != "/lost.html" || !m.SPAFallback {
				t.Errorf("got %+v, %q, %v", m.Test, m.NotFoundPage, m.SPAFallback)
			}
			if _, err := os.Stat(filepath.Join(a.FilesDir(), SPAMarker)); err != nil {
				t.Errorf("the marker: %v", err)
			}
			if name == "the instance becomes a follower" {
				return // which leaves the other site's hint to its writer
			}
			if got := reload(t, s, b).Meta.TestOf; got != "" {
				t.Errorf("the other site's hint stays: %q", got)
			}
		})
	}
}

// What was refused before the files went in left both as they were, and what
// failed after it is finished by the same replacement again.
func TestCommitEndingTestSaysHowFarItCame(t *testing.T) {
	no := errors.New("no")
	refuse := func(*Meta) error { return no }
	for name, c := range map[string]struct {
		id     string
		extra  func(*Meta) error
		before func(t *testing.T, r *Replacement, a *Site)
		during func(t *testing.T, s *Store, a *Site, fn func())
		want   error
		files  string
	}{
		"another test runs": {id: "q7m2zd", want: ErrTestChanged},
		"the guard refuses": {before: func(_ *testing.T, r *Replacement, _ *Site) { r.Guard(func(Meta) error { return no }) }, want: no},
		"the site is locked": {before: func(t *testing.T, r *Replacement, a *Site) {
			if _, err := r.s.SetLock(a, &SiteLock{By: LockByAdmin}); err != nil {
				t.Fatal(err)
			}
		}, want: ErrLocked},
		"the site is written to": {during: uploading, want: ErrTestBusy},
		"extra refuses":          {extra: refuse, want: no, files: "new.txt"},
	} {
		t.Run(name, func(t *testing.T) {
			waitForSites(t, 20*time.Millisecond)
			s := newTestStore(t)
			a, b := startedTest(t, s)
			r, id := firstSwap(t, s, a), "k3x9ab"
			if c.id != "" {
				id = c.id
			}
			if c.before != nil {
				c.before(t, r, reload(t, s, a))
			}
			during := c.during
			if during == nil {
				during = func(_ *testing.T, _ *Store, _ *Site, fn func()) { fn() }
			}
			during(t, s, a, func() {
				if err := r.CommitEndingTest(id, c.extra); !errors.Is(err, c.want) {
					t.Errorf("got %v, want %v", err, c.want)
				}
			})
			in := c.files != ""
			if r.Cleared() != in || r.Placed() != in {
				t.Errorf("cleared %v, placed %v, want %v", r.Cleared(), r.Placed(), in)
			}
			if got := fileNames(t, s, a); in && got != c.files || !in && !strings.Contains(got, "old.txt") {
				t.Errorf("the files are %s", got)
			}
			if m := reload(t, s, a).Meta; !m.Test.Running() || reload(t, s, b).Meta.TestOf != a.ViewID {
				t.Errorf("the test is %+v, the hint %q", m.Test, reload(t, s, b).Meta.TestOf)
			}
			if dirs := stagingDirs(t, s, a); len(dirs) != 0 {
				t.Errorf("staging is left: %v", dirs)
			}
			if name == "the site is locked" {
				return
			}
			if err := nextSwap(t, s, a).CommitEndingTest("k3x9ab", nil); err != nil {
				t.Fatalf("the next one: %v", err)
			}
			if got := fileNames(t, s, a); got != "new.txt" || reload(t, s, a).Meta.Test.Outcome != "b" {
				t.Errorf("after the next one the files are %s", got)
			}
		})
	}
}

// While HoldStill runs, nobody writes to the site, and it does not begin
// while somebody does. A transfer that is still arriving hinders nobody.
func TestHoldStill(t *testing.T) {
	waitForSites(t, 20*time.Millisecond)
	s := newTestStore(t)
	site := ownSite(t, s, "acct")
	uploading(t, s, site, func() {
		if err := s.HoldStill(site, func(Meta) error { t.Error("it ran during an upload"); return nil }); !errors.Is(err, ErrTestBusy) {
			t.Errorf("got %v, want ErrTestBusy", err)
		}
	})
	f, err := s.OpenStaged(site, "film.mp4", os.O_CREATE|os.O_WRONLY, 0o644, false)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	if err := s.Update(reload(t, s, site), func(m *Meta) error { m.NotFoundPage = "/lost.html"; return nil }); err != nil {
		t.Fatal(err)
	}
	saved, no := make(chan error, 1), errors.New("no")
	err = s.HoldStill(site, func(m Meta) error {
		if m.NotFoundPage != "/lost.html" {
			t.Errorf("it gets an old meta: %q", m.NotFoundPage)
		}
		go func() { saved <- s.SaveFile(reload(t, s, site), "late.txt", strings.NewReader("a")) }()
		select {
		case <-saved:
			t.Error("a file was saved meanwhile")
		case <-time.After(100 * time.Millisecond):
		}
		return no
	})
	if !errors.Is(err, no) {
		t.Errorf("got %v, want fn's error", err)
	}
	if err := waitFor(t, "the file", saved); err != nil {
		t.Error(err)
	}
	if err := s.Delete(reload(t, s, site)); err != nil {
		t.Fatal(err)
	}
	if err := s.HoldStill(site, func(Meta) error { t.Error("it ran on a deleted site"); return nil }); !errors.Is(err, ErrNotFound) {
		t.Errorf("got %v, want ErrNotFound", err)
	}
}

func TestEndTestLeavesAnotherSitesHint(t *testing.T) {
	setTestOf := func(t *testing.T, s *Store, b *Site, of string) {
		t.Helper()
		if err := s.UpdateObserved(b, func(m *Meta) error { m.TestOf = of; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("it names another site", func(t *testing.T) {
		s := newTestStore(t)
		a, b := startedTest(t, s)
		setTestOf(t, s, b, testSiteB)
		if err := s.EndTest(a, "k3x9ab", "a", nil); err != nil {
			t.Fatal(err)
		}
		if got := reload(t, s, b).Meta.TestOf; got != testSiteB {
			t.Errorf("test_of = %q, want the other site's", got)
		}
	})
	t.Run("the site is locked", func(t *testing.T) {
		s := newTestStore(t)
		a, b := startedTest(t, s)
		if _, err := s.SetLock(b, &SiteLock{By: LockByAdmin}); err != nil {
			t.Fatal(err)
		}
		if err := s.EndTest(a, "k3x9ab", "a", nil); err != nil {
			t.Fatal(err)
		}
		if got := reload(t, s, b).Meta.TestOf; got != a.ViewID {
			t.Errorf("ending a test changed a locked site: test_of = %q", got)
		}
	})
	t.Run("the site is gone", func(t *testing.T) {
		s := newTestStore(t)
		a, b := startedTest(t, s)
		if err := s.Delete(b); err != nil {
			t.Fatal(err)
		}
		if err := s.EndTest(a, "k3x9ab", "a", nil); err != nil {
			t.Fatal(err)
		}
		if reload(t, s, a).Meta.Test.Running() {
			t.Error("the test still runs")
		}
	})
	t.Run("the site cannot be read", func(t *testing.T) {
		s := newTestStore(t)
		a, b := startedTest(t, s)
		if err := os.WriteFile(filepath.Join(b.Dir(), "meta.json"), []byte("{"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := s.EndTest(a, "k3x9ab", "a", nil); err != nil {
			t.Fatal(err)
		}
		if reload(t, s, a).Meta.Test.Running() {
			t.Error("the test still runs")
		}
	})
}

func TestQuotaABTestsStamp(t *testing.T) {
	s := newTestStore(t)
	site := ownSite(t, s, "acct")
	yes, no := true, false
	is := func(label string, want *bool) {
		t.Helper()
		if got := reload(t, s, site).Meta.QuotaABTests; !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: got %v, want %v", label, got, want)
		}
	}
	is("a new site", nil)
	if err := s.SetQuotaABTests(site, &yes); err != nil {
		t.Fatal(err)
	}
	is("set", &yes)
	if err := s.ApplyQuota(site, Quota{ABTests: &no}, 0); err != nil {
		t.Fatal(err)
	}
	is("restamped", &no)
	if err := s.ApplyQuota(site, Quota{ABTests: &yes}, 0); err != nil {
		t.Fatal(err)
	}
	is("restamped again", &yes)
	if err := s.SetQuotaABTests(site, nil); err != nil {
		t.Fatal(err)
	}
	is("cleared", nil)
}

// The first sweep after an update stamps every site an account has. That is no
// change of the site: its caps, its sliding expiry, its "last change" and its
// log, all of which its owner sees, stay as they were.
func TestSetQuotaABTestsChangesNothingAnOwnerSees(t *testing.T) {
	s := newTestStore(t)
	site := ownSite(t, s, "acct")
	yes, no := true, false
	if err := s.ApplyQuota(site, Quota{Bytes: 5, ExpiryDays: 7, Analytics: &yes}, DowngradeGrace); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordProvenance(site, provenance.Entry{Action: provenance.ActionCreate}); err != nil {
		t.Fatal(err)
	}
	// A renewal would move this date: it is closer than the plan's seven days.
	soon, changed := time.Now().Add(48*time.Hour).UTC(), time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	if err := s.UpdateObserved(site, func(m *Meta) error { m.ExpiresAt, m.UpdatedAt = &soon, changed; return nil }); err != nil {
		t.Fatal(err)
	}
	want := reload(t, s, site).Meta
	if !want.UpdatedAt.Equal(changed) || !want.ExpiryFromTier {
		t.Fatalf("the site is not set up: changed %v, expiry from the plan %v", want.UpdatedAt, want.ExpiryFromTier)
	}
	log, err := s.Provenance(site)
	if err != nil || len(log) != 1 {
		t.Fatalf("log = %v, %v; want one entry", log, err)
	}
	for _, v := range []*bool{&yes, &no, nil} {
		if err := s.SetQuotaABTests(site, v); err != nil {
			t.Fatal(err)
		}
		want.QuotaABTests = v
		got, was := reflect.ValueOf(reload(t, s, site).Meta), reflect.ValueOf(want)
		for i := range was.NumField() {
			if g, w := got.Field(i).Interface(), was.Field(i).Interface(); !reflect.DeepEqual(g, w) {
				t.Errorf("the stamp changed %s: got %v, want %v", was.Type().Field(i).Name, g, w)
			}
		}
		if got, err := s.Provenance(site); err != nil || !reflect.DeepEqual(got, log) {
			t.Errorf("the stamp is in the site's log: %v, %v", got, err)
		}
	}
}

// ending is what the site's test on the disk says about an end under way.
func ending(t *testing.T, s *Store, a *Site) string {
	t.Helper()
	m := reload(t, s, a).Meta
	if m.Test == nil {
		t.Fatal("the site has no test")
	}
	return m.Test.Ending
}

// atRename runs do before the replacement's rename number n: the first moves
// the staged files into the site's folder, the ones after it each put an entry
// in place. An error from do is the rename's.
func atRename(t *testing.T, n int, do func() error) {
	t.Helper()
	calls := 0
	commitRename = func(from, to string) error {
		if calls++; calls == n {
			if err := do(); err != nil {
				return err
			}
		}
		return os.Rename(from, to)
	}
	t.Cleanup(func() { commitRename = os.Rename })
}

// halfTakenOver is a site whose files began to be replaced by its test's other
// version, and that got none of them.
func halfTakenOver(t *testing.T, s *Store) *Site {
	t.Helper()
	a, _ := startedTest(t, s)
	r, no := firstSwap(t, s, a), errors.New("no")
	atRename(t, 2, func() error { return no })
	if err := r.CommitEndingTest("k3x9ab", nil); !errors.Is(err, no) {
		t.Fatalf("got %v", err)
	}
	commitRename = os.Rename
	return a
}

// From the first old file that goes until the test has ended, the site itself
// says that version b takes its files over: whoever asks after a crash knows it.
func TestATestSaysThatItIsEndingWithTheOtherVersion(t *testing.T) {
	s := newTestStore(t)
	a, _ := startedTest(t, s)
	r := firstSwap(t, s, a)
	calls := 0
	commitRename = func(from, to string) error {
		calls++
		if got, want := ending(t, s, a), []string{"", "b"}[calls-1]; got != want { // moved into the site's folder, put in place
			t.Errorf("before rename %d, with the files %q, the test is ending with %q, want %q", calls, fileNames(t, s, a), got, want)
		}
		return os.Rename(from, to)
	}
	t.Cleanup(func() { commitRename = os.Rename })
	if err := r.CommitEndingTest("k3x9ab", func(m *Meta) error {
		if m.Test.Ending != "b" {
			t.Errorf("at the end the test is ending with %q", m.Test.Ending)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if m := reload(t, s, a).Meta; m.Test.Outcome != "b" || m.Test.Ending != "" {
		t.Errorf("the ended test is %+v", m.Test)
	}
}

// Once the staged files have left their folder there is nothing to try a
// replacement again with. So whatever fails then is said as it is, although the
// reclaimer would help: a second try could only say that the files are gone.
func TestAReplacementIsTriedAgainOnlyFromItsStart(t *testing.T) {
	refused := fmt.Errorf("%w: app", ErrReadOnly)
	for name, commit := range map[string]func(r *Replacement) error{
		"a replacement": (*Replacement).Commit,
		"a take-over":   func(r *Replacement) error { return r.CommitEndingTest("k3x9ab", nil) },
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestStore(t)
			a, _ := startedTest(t, s)
			if err := s.Update(a, func(m *Meta) error { m.Container = &ContainerMeta{}; return nil }); err != nil {
				t.Fatal(err)
			}
			s.SetReclaimer(func(string, string) bool { return true })
			r, renames := firstSwap(t, s, a), 0
			commitRename = func(from, to string) error {
				if renames++; renames > 1 {
					return refused
				}
				return os.Rename(from, to)
			}
			t.Cleanup(func() { commitRename = os.Rename })
			if err := commit(r); !errors.Is(err, refused) {
				t.Errorf("got %v, want %v", err, refused)
			}
			if renames != 2 || !r.Cleared() || r.Placed() {
				t.Errorf("%d renames, cleared %v, placed %v; want 2, true, false", renames, r.Cleared(), r.Placed())
			}
		})
	}
}

// Nothing of the intent is left when no old file went.
func TestATakeOverThatChangedNothingLeavesNoIntent(t *testing.T) {
	no := errors.New("no")
	for name, arm := range map[string]func(t *testing.T, r *Replacement, a *Site){
		"the staged files cannot be moved": func(t *testing.T, _ *Replacement, _ *Site) {
			atRename(t, 1, func() error { return no })
		},
		"the intent cannot be written": func(t *testing.T, _ *Replacement, a *Site) {
			blocked := metaPath(a.dir) + ".tmp"
			atRename(t, 1, func() error { return os.Mkdir(blocked, 0o755) })
			t.Cleanup(func() { os.Remove(blocked) })
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestStore(t)
			a, _ := startedTest(t, s)
			r := firstSwap(t, s, a)
			arm(t, r, a)
			if err := r.CommitEndingTest("k3x9ab", nil); err == nil {
				t.Fatal("it went through")
			}
			if r.Cleared() || fileNames(t, s, a) != "old.txt" || len(stagingDirs(t, s, a)) != 0 {
				t.Errorf("cleared %v, files %s, staging %v", r.Cleared(), fileNames(t, s, a), stagingDirs(t, s, a))
			}
			if got := ending(t, s, a); got != "" {
				t.Errorf("the test is ending with %q", got)
			}
		})
	}
}

// While version b's files replace the site's, nobody hears that version a was
// kept. The test ends with version b, or goes on once the site has other files
// as a whole.
func TestATestThatIsEndingEndsOnlyWithTheOtherVersion(t *testing.T) {
	replace := func(t *testing.T, s *Store, a *Site) { // an upload with "replace", a restore
		if err := nextSwap(t, s, a).Commit(); err != nil {
			t.Fatal(err)
		}
	}
	for name, c := range map[string]struct {
		do    func(t *testing.T, s *Store, a *Site)
		stays bool
	}{
		"nothing": {func(*testing.T, *Store, *Site) {}, true},
		"a file": {func(t *testing.T, s *Store, a *Site) {
			if err := s.SaveFile(a, "one.txt", strings.NewReader("a")); err != nil {
				t.Fatal(err)
			}
		}, true},
		"an atomic upload": {func(t *testing.T, s *Store, a *Site) {
			r, err := s.BeginMerge(a)
			if err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(r.SaveFile("one.txt", strings.NewReader("a")), r.Commit()); err != nil {
				t.Fatal(err)
			}
		}, true},
		"a replacement that breaks off": {func(t *testing.T, s *Store, a *Site) {
			r := nextSwap(t, s, a)
			atRename(t, 2, func() error { return errors.New("no") })
			if err := r.Commit(); err == nil {
				t.Fatal("it went through")
			}
			commitRename = os.Rename
		}, true},
		"a replacement": {replace, false},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestStore(t)
			a := halfTakenOver(t, s)
			if got := ending(t, s, a); got != "b" {
				t.Fatalf("after a take-over that broke off the test is ending with %q", got)
			}
			c.do(t, s, a)
			before := reload(t, s, a).Meta
			err := s.EndTest(a, "k3x9ab", "a", nil)
			if !c.stays {
				if before.Test.Ending != "" || !before.Test.Running() || err != nil {
					t.Errorf("the test was %+v; ending it with version a: %v", before.Test, err)
				}
				return
			}
			if after := reload(t, s, a).Meta; !errors.Is(err, ErrTestEnding) || !reflect.DeepEqual(after, before) || after.Test.Ending != "b" {
				t.Errorf("got %v, the test is %+v", err, after.Test)
			}
			// Ended with what is there: the test says so for good, also when
			// the site gets other files later.
			if err := s.EndTest(a, "k3x9ab", "b", nil); err != nil {
				t.Fatal(err)
			}
			for _, when := range []string{"at the end", "after a replacement"} {
				if m := reload(t, s, a).Meta; m.Test.Running() || m.Test.Outcome != "b" || m.Test.Ending != "b" {
					t.Errorf("%s the test is %+v", when, m.Test)
				}
				replace(t, s, a)
			}
		})
	}
}

// A site can change its type while a test runs on it, also while it is ending. A
// restore gives a container project files of its own like any other site, and
// brings a database along: the intent goes and the dump waits, each whatever
// becomes of the other.
func TestARestoredProjectIsNotTakenOver(t *testing.T) {
	const name = "db.mysql.sql"
	for what, c := range map[string]struct {
		arm    func(t *testing.T, s *Store, a *Site) error
		ending string
		waits  bool
	}{
		"both go through": {nil, "", true},
		"the dump cannot be handed over": {func(t *testing.T, s *Store, _ *Site) error {
			return blockDumps(s)
		}, "", false},
		"the intent cannot be removed": {func(t *testing.T, _ *Store, a *Site) error {
			blocked := metaPath(a.dir) + ".tmp"
			t.Cleanup(func() { os.Remove(blocked) })
			return os.Mkdir(blocked, 0o755)
		}, "b", true},
	} {
		t.Run(what, func(t *testing.T) {
			s := newTestStore(t)
			a := halfTakenOver(t, s)
			if err := s.Update(a, func(m *Meta) error { m.Mode = ModeContainer; return nil }); err != nil {
				t.Fatal(err)
			}
			r := nextSwap(t, s, a)
			if err := r.SaveDump(name, strings.NewReader("the dump")); err != nil {
				t.Fatal(err)
			}
			if c.arm != nil {
				atRename(t, 2, func() error { return c.arm(t, s, a) })
			}
			if err := r.Commit(); (err != nil) != (c.arm != nil) {
				t.Errorf("the replacement: %v", err)
			}
			if got := ending(t, s, a); got != c.ending {
				t.Errorf("the test is ending with %q, want %q", got, c.ending)
			}
			b, _ := os.ReadFile(filepath.Join(s.root, "db-restore", a.ViewID, name))
			if waits := string(b) == "the dump"; waits != c.waits {
				t.Errorf("a dump waits: %v, want %v", waits, c.waits)
			}
			// Without its dump the database keeps its name, so that the
			// project's next start says what it runs on.
			if names, err := restoringOf(a.dir); err != nil || len(names) != 1 {
				t.Errorf("the settings name %v, %v; want the one database", names, err)
			}
		})
	}
}

// blockDumps puts a file where the folder of the waiting dumps is.
func blockDumps(s *Store) error {
	dir := filepath.Join(s.root, "db-restore")
	return errors.Join(os.RemoveAll(dir), os.WriteFile(dir, nil, 0o600))
}

// A replacement that fails once its files are in place has changed the site: the
// account is charged with the new files, and the site lives on as after any
// other upload.
func TestAReplacementThatFailsAfterItsFilesCounts(t *testing.T) {
	s := newTestStore(t)
	a, other := ownSite(t, s, "acct"), ownSite(t, s, "acct")
	soon := time.Now().Add(time.Hour).UTC()
	if err := s.Update(a, func(m *Meta) error {
		m.QuotaExpiryDays, m.ExpiresAt, m.ExpiryFromTier = 7, &soon, true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Update(other, func(m *Meta) error { m.QuotaAccountBytes = 1 << 40; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveFile(a, "old.txt", strings.NewReader(strings.Repeat("a", 1000))); err != nil {
		t.Fatal(err)
	}
	if err := s.Update(a, func(m *Meta) error { m.ExpiresAt = &soon; return nil }); err != nil {
		t.Fatal(err)
	}
	r := nextSwap(t, s, a) // one byte
	if err := r.SaveDump("db.mysql.sql", strings.NewReader("the dump")); err != nil {
		t.Fatal(err)
	}
	atRename(t, 2, func() error { return blockDumps(s) })
	if err := r.Commit(); err == nil {
		t.Fatal("the dump was handed over")
	}
	if got := fileNames(t, s, a); got != "new.txt" {
		t.Fatalf("the files are %s", got)
	}
	if _, held := s.AccountUsage(other); held != 1 {
		t.Errorf("the account is charged with %d bytes for the site, want 1", held)
	}
	if m := reload(t, s, a).Meta; m.ExpiresAt == nil || time.Until(*m.ExpiresAt) < 6*24*time.Hour {
		t.Errorf("the site expires at %v", m.ExpiresAt)
	}
}

// A site that ran a container project before can still have a dump waiting, and
// a database's folder set aside. When version b takes its files over, both go
// with the files they are of: no project starts on them later.
func TestATakeOverLeavesNoDatabaseBehind(t *testing.T) {
	s := newTestStore(t)
	a, _ := startedTest(t, s)
	pending, aside := filepath.Join(s.root, "db-restore", a.ViewID), filepath.Join(a.dir, DatabaseSwapPrefix+"db")
	put(t, pending, map[string]string{"db.mysql.sql": "the dump"})
	put(t, aside, map[string]string{"target": "files/data\n", "old/ibdata1": "rows"})
	if err := s.Update(a, func(m *Meta) error {
		m.Container = &ContainerMeta{Restoring: map[string]time.Time{"db": time.Now().UTC()}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := firstSwap(t, s, a).CommitEndingTest("k3x9ab", nil); err != nil {
		t.Fatal(err)
	}
	if m := reload(t, s, a).Meta; len(m.Container.Restoring) != 0 || m.Test.Running() || m.Test.Outcome != "b" || m.Test.Ending != "" {
		t.Errorf("the settings name the databases %v, and the test is %+v", m.Container.Restoring, m.Test)
	}
	for _, p := range []string{pending, aside} {
		if _, err := os.Lstat(p); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s is still there: %v", filepath.Base(p), err)
		}
	}
}

// A new test is not one that is ending, whatever its caller says.
func TestStartTestStartsNoEnd(t *testing.T) {
	s := newTestStore(t)
	a, b := ownSite(t, s, "acct"), ownSite(t, s, "acct")
	test := aTest(b.ViewID)
	test.Ending = "b"
	if err := s.StartTest(a, b, test, nil); err != nil {
		t.Fatal(err)
	}
	if got := ending(t, s, a); got != "" {
		t.Errorf("a new test is ending with %q", got)
	}
}
