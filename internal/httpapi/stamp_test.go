package httpapi

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

func TestStampGrantMatchesCreation(t *testing.T) {
	yes := true
	g := ext.CreateGrant{OwnerAccountID: "acct-1", MaxSiteBytes: 1000, MaxFiles: 5, MaxExpiryDays: 7,
		MaxCustomDomain: intp(2), WebDAV: &yes, Git: &yes, Analytics: &yes, ABTests: &yes, MaxForms: intp(3), Trusted: true}
	e, _ := formsEnv(t, nil)
	ext.Register(&fakeProvider{enabled: true, grant: g})
	defer ext.Reset()
	_, _, viewID := newFormSite(t, e)
	created, _ := e.st.ByViewID(viewID)

	anon, _, err := e.st.Create()
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.AdoptOwner(anon, "acct-1", func(m *store.Meta, now time.Time) bool { return stampGrant(m, g, now) }); err != nil {
		t.Fatal(err)
	}
	adopted, _ := e.st.ByViewID(anon.ViewID)

	c, a := created.Meta, adopted.Meta
	if c.OwnerAccountID != a.OwnerAccountID || c.QuotaBytes != a.QuotaBytes || c.QuotaFiles != a.QuotaFiles ||
		c.QuotaExpiryDays != a.QuotaExpiryDays || *c.QuotaDomains != *a.QuotaDomains || *c.QuotaWebDAV != *a.QuotaWebDAV ||
		*c.QuotaGit != *a.QuotaGit || *c.QuotaForms != *a.QuotaForms || c.ExpiryFromTier != a.ExpiryFromTier ||
		!reflect.DeepEqual(c.QuotaAnalytics, a.QuotaAnalytics) || !reflect.DeepEqual(c.QuotaABTests, a.QuotaABTests) {
		t.Errorf("stamps differ:\ncreated %+v\nadopted %+v", c, a)
	}
	if c.ExpiresAt == nil || a.ExpiresAt == nil || a.ExpiresAt.Sub(*c.ExpiresAt).Abs() > time.Minute {
		t.Errorf("expiry differs: %v vs %v", c.ExpiresAt, a.ExpiresAt)
	}
	if e.st.Trusted(created) != e.st.Trusted(adopted) || !e.st.Trusted(adopted) {
		t.Errorf("trust differs: created %v adopted %v", e.st.Trusted(created), e.st.Trusted(adopted))
	}
}

// Every cap of a grant reaches the site, at its creation and at a restamp. A
// cap a restamp leaves out is one it resets, whatever the restamp was for.
func TestEveryCapOfAGrantReachesTheSite(t *testing.T) {
	yes := true
	g := ext.CreateGrant{OwnerAccountID: "acct-1", MaxSiteBytes: 1000, MaxFiles: 5, MaxExpiryDays: 7, MaxAccountBytes: 2000,
		MaxCustomDomain: intp(2), WebDAV: &yes, Git: &yes, Analytics: &yes, ABTests: &yes, MaxForms: intp(3), Trusted: true}

	q := reflect.ValueOf(quotaFromGrant(g))
	for i := range q.NumField() {
		if q.Field(i).IsZero() {
			t.Errorf("a restamp leaves out %s", q.Type().Field(i).Name)
		}
	}
	var meta store.Meta
	stampCaps(&meta, g)
	m := reflect.ValueOf(meta)
	for i := range m.NumField() {
		if name := m.Type().Field(i).Name; strings.HasPrefix(name, "Quota") && m.Field(i).IsZero() {
			t.Errorf("a creation leaves out %s", name)
		}
	}
}

func TestCreateStampsWhetherThePlanAllowsTests(t *testing.T) {
	for _, allowed := range []bool{true, false} {
		e, _ := formsEnv(t, nil)
		ext.Register(&fakeProvider{enabled: true, owner: "acct-1", grant: ext.CreateGrant{ABTests: &allowed}})
		_, _, viewID := newFormSite(t, e)
		ext.Reset()
		site, err := e.st.ByViewID(viewID)
		if err != nil {
			t.Fatal(err)
		}
		if got := site.Meta.QuotaABTests; got == nil || *got != allowed {
			t.Errorf("QuotaABTests = %v, want %v", got, allowed)
		}
	}
}

func TestCommunitySitesCarryNoStampForTests(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if site.Meta.QuotaABTests != nil {
		t.Errorf("QuotaABTests = %v without a provider, want none", *site.Meta.QuotaABTests)
	}
}

// A restamp carries the plan's answer about tests along with the other caps,
// and mixes it up with none of them.
func TestARestampCarriesWhetherThePlanAllowsTests(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	yes, no := true, false
	restamp := func(g ext.CreateGrant) store.Meta {
		t.Helper()
		if err := e.api.SiteService().ApplyQuota(c.ID, g); err != nil {
			t.Fatal(err)
		}
		site, err := e.st.ByViewID(c.ID)
		if err != nil {
			t.Fatal(err)
		}
		return site.Meta
	}
	m := restamp(ext.CreateGrant{ABTests: &yes})
	if m.QuotaABTests == nil || !*m.QuotaABTests || m.QuotaAnalytics != nil || m.QuotaGit != nil {
		t.Fatalf("tests %v, analytics %v, git %v; want only tests", m.QuotaABTests, m.QuotaAnalytics, m.QuotaGit)
	}
	if m = restamp(ext.CreateGrant{ABTests: &yes, MaxFiles: 9}); m.QuotaFiles != 9 || m.QuotaABTests == nil || !*m.QuotaABTests {
		t.Errorf("after another cap changed: files %d, tests %v", m.QuotaFiles, m.QuotaABTests)
	}
	if m = restamp(ext.CreateGrant{ABTests: &no}); m.QuotaABTests == nil || *m.QuotaABTests {
		t.Errorf("after a downgrade: tests %v, want false", m.QuotaABTests)
	}
}

func TestStampGrantExpiry(t *testing.T) {
	now := time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	at := func(d time.Duration) *time.Time { x := now.Add(d); return &x }
	g := ext.CreateGrant{MaxExpiryDays: 7}

	// No date: the tier's.
	m := store.Meta{}
	stampGrant(&m, g, now)
	if m.ExpiresAt == nil || !m.ExpiresAt.Equal(*at(7 * day)) || !m.ExpiryFromTier {
		t.Errorf("none -> %v %v", m.ExpiresAt, m.ExpiryFromTier)
	}
	// A tier date follows the new cap, even outward.
	m = store.Meta{ExpiresAt: at(2 * day), ExpiryFromTier: true}
	stampGrant(&m, g, now)
	if !m.ExpiresAt.Equal(*at(7 * day)) || !m.ExpiryFromTier {
		t.Errorf("tier date -> %v", m.ExpiresAt)
	}
	// An owner date inside the cap survives untouched.
	m = store.Meta{ExpiresAt: at(2 * day)}
	stampGrant(&m, g, now)
	if !m.ExpiresAt.Equal(*at(2 * day)) || m.ExpiryFromTier {
		t.Errorf("owner date inside -> %v %v", m.ExpiresAt, m.ExpiryFromTier)
	}
	// An owner date past the cap is clamped, not relabelled.
	m = store.Meta{ExpiresAt: at(30 * day)}
	stampGrant(&m, g, now)
	if !m.ExpiresAt.Equal(*at(7 * day)) || m.ExpiryFromTier {
		t.Errorf("owner date past -> %v %v", m.ExpiresAt, m.ExpiryFromTier)
	}
	// No cap: a tier date goes, an owner date stays.
	m = store.Meta{ExpiresAt: at(2 * day), ExpiryFromTier: true}
	stampGrant(&m, ext.CreateGrant{}, now)
	if m.ExpiresAt != nil || m.ExpiryFromTier {
		t.Errorf("uncapped tier date -> %v", m.ExpiresAt)
	}
	m = store.Meta{ExpiresAt: at(90 * day)}
	stampGrant(&m, ext.CreateGrant{}, now)
	if !m.ExpiresAt.Equal(*at(90 * day)) {
		t.Errorf("uncapped owner date -> %v", m.ExpiresAt)
	}
}
