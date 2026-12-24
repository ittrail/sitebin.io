//go:build ee

package ee

import (
	"errors"
	"net/http"
	"sync"
	"testing"

	"github.com/ittrail/sitebin.io/ee/account"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

// A new site joins its account before its content is read: see OnSiteCreated.

func wantRefused(t *testing.T, err error, status int) {
	t.Helper()
	var ce *ext.CreateError
	if !errors.As(err, &ce) || ce.Status != status {
		t.Fatalf("got %v, want a %d refusal", err, status)
	}
}

func TestSuspensionLocksASiteStillReceivingItsFiles(t *testing.T) {
	p, st := setupRealSites(t, "")
	acc, err := p.accounts.CreateOAuth(account.OIDCProv, suspendSubject, "subject@example.com", true, "pro")
	if err != nil {
		t.Fatal(err)
	}
	site := paidSite(t, st, acc.ID)
	if err := p.OnSiteCreated(acc.ID, site.ViewID); err != nil {
		t.Fatal(err)
	}
	p.suspend(discardResponse{}, acc, "phishing")
	fresh, err := st.ByViewID(site.ViewID)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.Meta.Locked == nil || fresh.Meta.Locked.By != ext.LockByAccount {
		t.Fatalf("lock = %+v, want the account's", fresh.Meta.Locked)
	}
}

func TestSuspensionFindsASiteWithoutAMarker(t *testing.T) {
	p, st := setupRealSites(t, "")
	acc, err := p.accounts.CreateOAuth(account.OIDCProv, suspendSubject, "subject@example.com", true, "pro")
	if err != nil {
		t.Fatal(err)
	}
	site := paidSite(t, st, acc.ID) // no marker
	p.suspend(discardResponse{}, acc, "")
	if fresh, err := st.ByViewID(site.ViewID); err != nil || fresh.Meta.Locked == nil {
		t.Fatalf("err %v: the site without a marker is not locked", err)
	}
}

func TestASuspendedAccountTakesNoNewSite(t *testing.T) {
	p, st := setupRealSites(t, "")
	acc, err := p.accounts.CreateOAuth(account.OIDCProv, suspendSubject, "subject@example.com", true, "pro")
	if err != nil {
		t.Fatal(err)
	}
	p.suspend(discardResponse{}, acc, "")
	site := paidSite(t, st, acc.ID)
	wantRefused(t, p.OnSiteCreated(acc.ID, site.ViewID), http.StatusForbidden)
	if ids, _ := p.accounts.ListSiteIDs(acc); len(ids) != 0 {
		t.Errorf("markers = %v, want none", ids)
	}
	// A site that joined by adoption or takeover is locked instead.
	p.lockIfSuspended(acc.ID, site.ViewID)
	if fresh, err := st.ByViewID(site.ViewID); err != nil || fresh.Meta.Locked == nil || fresh.Meta.Locked.By != ext.LockByAccount {
		t.Errorf("err %v: a site that joined a suspended account is not locked", err)
	}
}

func TestCreationsAtOnceKeepThePlansSiteCap(t *testing.T) {
	p, st := setupRealSites(t, "")
	acc, err := p.local.Signup("cap@example.com", "password123", "free") // max_sites 1
	if err != nil {
		t.Fatal(err)
	}
	const n = 6
	var sites []*store.Site
	for range n {
		if _, err := p.grantForAccount(acc); err != nil {
			t.Fatal(err)
		}
		sites = append(sites, paidSite(t, st, acc.ID))
	}
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i, s := range sites {
		wg.Go(func() { errs[i] = p.OnSiteCreated(acc.ID, s.ViewID) })
	}
	wg.Wait()
	taken := 0
	for _, err := range errs {
		if err == nil {
			taken++
			continue
		}
		wantRefused(t, err, http.StatusForbidden)
	}
	if taken != 1 {
		t.Errorf("%d sites joined, the plan holds 1", taken)
	}
}

func TestASiteThatIsGoneTakesNoSlot(t *testing.T) {
	p, st := setupRealSites(t, "")
	acc, err := p.local.Signup("gone@example.com", "password123", "free")
	if err != nil {
		t.Fatal(err)
	}
	site := paidSite(t, st, acc.ID)
	if err := p.OnSiteCreated(acc.ID, site.ViewID); err != nil {
		t.Fatal(err)
	}
	if _, err := p.grantForAccount(acc); err == nil {
		t.Fatal("a second site was granted on a plan of one")
	}
	if err := st.Delete(site); err != nil {
		t.Fatal(err)
	}
	if _, err := p.grantForAccount(acc); err != nil {
		t.Fatalf("after the site was deleted: %v", err)
	}
}

type discardResponse struct{}

func (discardResponse) Header() http.Header         { return http.Header{} }
func (discardResponse) Write(b []byte) (int, error) { return len(b), nil }
func (discardResponse) WriteHeader(int)             {}
