package cleanup

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

func TestReconcileABTestsWritesOnlyTheStamp(t *testing.T) {
	yes := true
	ext.Register(&stubProvider{ok: true, grant: ext.CreateGrant{OwnerAccountID: "acct-1", ABTests: &yes, Analytics: &yes, MaxSiteBytes: 999, MaxFiles: 77, MaxExpiryDays: 1}})
	defer ext.Reset()
	st, err := store.New(t.TempDir(), "sitebin.example", 1<<20, 100)
	if err != nil {
		t.Fatal(err)
	}
	site := gitOwnedSite(t, st)
	// "Last change" is the owner's: the first sweep after an update stamps
	// every site, and must not make them all look changed.
	if err := st.UpdateObserved(site, func(m *store.Meta) error {
		m.UpdatedAt = time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	got, err := st.ByViewID(site.ViewID)
	if err != nil {
		t.Fatal(err)
	}
	want := got.Meta
	only := func(label string, stamp *bool) {
		t.Helper()
		reconcileABTests(st, got)
		if got, err = st.ByViewID(site.ViewID); err != nil {
			t.Fatal(err)
		}
		want.QuotaABTests = stamp
		is, was := reflect.ValueOf(got.Meta), reflect.ValueOf(want)
		for i := range was.NumField() {
			if g, w := is.Field(i).Interface(), was.Field(i).Interface(); !reflect.DeepEqual(g, w) {
				t.Errorf("%s: %s is %v, want %v", label, was.Type().Field(i).Name, g, w)
			}
		}
	}
	only("the backfill", &yes)

	// a plan change is followed
	no := false
	ext.Reset()
	ext.Register(&stubProvider{ok: true, grant: ext.CreateGrant{ABTests: &no}})
	only("the downgrade", &no)
}

func TestReconcileABTestsLookupErrorChangesNothing(t *testing.T) {
	yes, no := true, false
	for name, p := range map[string]*stubProvider{
		"error":   {ok: true, err: errors.New("outage"), grant: ext.CreateGrant{ABTests: &no}},
		"unknown": {ok: false, grant: ext.CreateGrant{ABTests: &no}},
	} {
		t.Run(name, func(t *testing.T) {
			ext.Register(p)
			defer ext.Reset()
			st, _ := store.New(t.TempDir(), "sitebin.example", 1<<20, 100)
			site := gitOwnedSite(t, st)
			if err := st.SetQuotaABTests(site, &yes); err != nil {
				t.Fatal(err)
			}
			reconcileABTests(st, site)
			got, _ := st.ByViewID(site.ViewID)
			if got.Meta.QuotaABTests == nil || !*got.Meta.QuotaABTests {
				t.Fatalf("QuotaABTests = %v, want the true it had", got.Meta.QuotaABTests)
			}
			if len(p.calls) != 1 {
				t.Fatalf("the plan was asked %d times, want once", len(p.calls))
			}
		})
	}
}

func TestReconcileABTestsLeavesSitesWithoutAPlanAlone(t *testing.T) {
	yes := true
	st, _ := store.New(t.TempDir(), "sitebin.example", 1<<20, 100)

	ext.Reset() // the community build: nobody to ask
	owned := gitOwnedSite(t, st)
	reconcileABTests(st, owned)
	if got, _ := st.ByViewID(owned.ViewID); got.Meta.QuotaABTests != nil {
		t.Error("community build must not stamp tests")
	}

	p := &stubProvider{ok: true, grant: ext.CreateGrant{ABTests: &yes}}
	ext.Register(p)
	defer ext.Reset()
	anon, _, err := st.Create()
	if err != nil {
		t.Fatal(err)
	}
	reconcileABTests(st, anon)
	if got, _ := st.ByViewID(anon.ViewID); got.Meta.QuotaABTests != nil || len(p.calls) != 0 {
		t.Errorf("a site without an owner: stamp %v, %d lookups; want neither", got.Meta.QuotaABTests, len(p.calls))
	}
}

// The sweep is what turns tests on for the sites an account already has: an
// edited tier file changes no account's tier, so nothing else restamps them.
func TestSweepFollowsThePlansAnswerAboutTests(t *testing.T) {
	yes := true
	ext.Register(&stubProvider{ok: true, grant: ext.CreateGrant{ABTests: &yes}})
	defer ext.Reset()
	st, err := store.New(t.TempDir(), "sitebin.example", 1<<20, 100)
	if err != nil {
		t.Fatal(err)
	}
	site, locked := gitOwnedSite(t, st), gitOwnedSite(t, st)
	if _, err := st.SetLock(locked, &store.SiteLock{Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	if _, err := Sweep(st, time.Now(), Options{}); err != nil {
		t.Fatal(err)
	}
	got, err := st.ByViewID(site.ViewID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Meta.QuotaABTests == nil || !*got.Meta.QuotaABTests {
		t.Errorf("QuotaABTests = %v after the sweep, want true", got.Meta.QuotaABTests)
	}
	if got, _ := st.ByViewID(locked.ViewID); got.Meta.QuotaABTests != nil {
		t.Errorf("the sweep stamped a locked site: %v", *got.Meta.QuotaABTests)
	}
}

// The restamp before an expired site is deleted writes every cap: one it
// leaves out is one it resets.
func TestSweepRestampsEveryCap(t *testing.T) {
	yes, two := true, 2
	ext.Register(&stubProvider{ok: true, grant: ext.CreateGrant{OwnerAccountID: "acct-1", MaxSiteBytes: 1000, MaxFiles: 5, MaxExpiryDays: 30,
		MaxAccountBytes: 2000, MaxCustomDomain: &two, WebDAV: &yes, Git: &yes, Analytics: &yes, ABTests: &yes, MaxForms: &two}})
	defer ext.Reset()
	st, err := store.New(t.TempDir(), "sitebin.example", 1<<20, 100)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	site := expiredOwnedSite(t, st, now, "acct-1", 7, true)
	if _, err := Sweep(st, now, Options{}); err != nil {
		t.Fatal(err)
	}
	got, err := st.ByViewID(site.ViewID)
	if err != nil {
		t.Fatalf("site deleted: %v", err)
	}
	if got.Meta.QuotaFiles != 5 {
		t.Fatal("the site was not restamped; the test proves nothing")
	}
	m := reflect.ValueOf(got.Meta)
	for i := range m.NumField() {
		if name := m.Type().Field(i).Name; strings.HasPrefix(name, "Quota") && m.Field(i).IsZero() {
			t.Errorf("the restamp leaves out %s", name)
		}
	}
}
