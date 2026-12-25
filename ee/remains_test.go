//go:build ee

package ee

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

const (
	siteOne = "aaaaaaaaaaaaaaaaaaaaaaaaaa"
	siteTwo = "bbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// An erasure is not finished while a file of one of the account's sites is
// left: the order fails and the account stays until a retry finds nothing. The
// other sites go at once. A site that could not be removed is no evidence and
// does not refuse the retry as a locked one does.
func TestAnErasureIsNotDoneWhileFilesRemain(t *testing.T) {
	p, host, mux := setupStackInstance(t, testGDPRSecret)
	acc, _ := stackUser(t, p, host, "11111111-1111-4111-8111-111111111111", "subject@example.com")
	host.sites.remains = map[string]string{siteOne: "app/var"}
	order := `{"userId":"` + acc.OAuthSubject + `","email":"subject@example.com"}`
	log := captureLog(t)
	defer func() {
		if said := log.String(); !strings.Contains(said, siteOne) || strings.Contains(said, "app/var") {
			t.Errorf("the log must name the site, and nothing the subject had in it:\n%s", said)
		}
	}()
	for try := range 2 {
		w := serve(mux, stackOrder(gdprDeletePath, testGDPRSecret, time.Now(), order))
		if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), `"remainingSites":["`+siteOne+`"]`) {
			t.Fatalf("order %d with files left = %d %s, want 500 naming the site", try, w.Code, w.Body)
		}
		if _, err := p.accounts.ByID(acc.ID); err != nil {
			t.Fatalf("order %d: the account is gone while files of it remain", try)
		}
		if _, ok := host.sites.infos[siteTwo]; ok {
			t.Errorf("order %d: the other site waits for the one that could not be removed", try)
		}
	}
	if locked, caseOpen, err := p.lockHolds(acc); locked || caseOpen || err != nil {
		t.Errorf("lockHolds = %v, %v, %v; a deleted site holds no evidence", locked, caseOpen, err)
	}
	host.sites.remains = nil
	if w := serve(mux, stackOrder(gdprDeletePath, testGDPRSecret, time.Now(), order)); w.Code != 200 {
		t.Fatalf("the order with nothing in the way = %d %s", w.Code, w.Body)
	}
	if _, err := p.accounts.ByID(acc.ID); err == nil {
		t.Error("the account is still there")
	}
}

// The same for an account its owner deletes.
func TestTheLogOfAnAccountDeletionNamesNoFile(t *testing.T) {
	p, host, mux, acc, cookie := namedAccount(t)
	host.sites.site(siteC)
	linkOwned(p, acc, siteC)
	host.sites.remains = map[string]string{siteC: "app/var"}
	log := captureLog(t)
	w := postAs(mux, "/account/delete/confirm", cookie, url.Values{"csrf": {p.csrf(acc)}})
	if w.Code != http.StatusConflict {
		t.Fatalf("the deletion = %d %s", w.Code, w.Body)
	}
	if said := log.String(); !strings.Contains(said, acc.ID) || !strings.Contains(said, siteC) || strings.Contains(said, "app/var") {
		t.Errorf("logged:\n%s", said)
	}
}

// The owner reads what is left of a deleted site, on the answer to the delete
// and in the list, and can delete it again. It takes none of the plan's sites.
func TestTheDashboardOfADeleteThatLeftSomething(t *testing.T) {
	p, host, mux, acc, cookie := namedAccount(t)
	host.sites.site(siteC)
	linkOwned(p, acc, siteC)
	host.sites.remains = map[string]string{siteC: "app/var"}
	del := func() (int, string) {
		w := postAs(mux, "/account/sites/"+siteC+"/delete", cookie, url.Values{"csrf": {p.csrf(acc)}})
		return w.Code, w.Body.String()
	}
	if code, body := del(); code != http.StatusConflict || !strings.Contains(body, "app/var") {
		t.Fatalf("delete = %d %s", code, body)
	}
	body := getAs(mux, "/account", cookie).Body.String()
	for _, want := range []string{"Deleted on ", "app/var", `action="/account/sites/` + siteC + `/delete"`} {
		if !strings.Contains(body, want) {
			t.Errorf("the dashboard has no %q", want)
		}
	}
	for _, not := range []string{"Locked by the operator", "/account/sites/" + siteC + "/rotate", "kept while locked"} {
		if strings.Contains(body, not) {
			t.Errorf("the dashboard has %q", not)
		}
	}
	if n := p.occupied([]string{siteC, siteOne}); n != 1 {
		t.Errorf("occupied = %d sites, want 1", n)
	}
	host.sites.remains = nil
	if code, body := del(); code != http.StatusSeeOther {
		t.Errorf("the second delete = %d %s", code, body)
	}
}

// A plan's last site can be used again once it is deleted, also while some of
// it is left.
func TestADeletedSiteTakesNoneOfThePlansSites(t *testing.T) {
	p, host, _ := setupAdmin(t, "")
	acc, err := p.accounts.CreateLocal("owner@example.com", "$argon2$notreal", "free") // one site
	if err != nil {
		t.Fatal(err)
	}
	host.sites.site(siteC)
	linkOwned(p, acc, siteC)
	if _, err := p.grantForAccount(acc); err == nil {
		t.Fatal("a second site was granted on a plan of one")
	}
	host.sites.remains = map[string]string{siteC: "app/var"}
	host.sites.DeleteSiteIfOwner(siteC, acc.ID)
	if _, err := p.grantForAccount(acc); err != nil {
		t.Errorf("grant = %v", err)
	}
}

// The operator sees such a site in the register as what it is, and can only
// try the delete again.
func TestTheRegisterOfADeleteThatLeftSomething(t *testing.T) {
	p, host, mux := setupAdmin(t, "boss@example.com")
	cookie, accID := adminUser(t, p, mux, "boss@example.com", "admin")
	instance(t, host, accID)
	acc, _ := p.accounts.ByEmail("boss@example.com")
	host.sites.remains = map[string]string{siteC: "app/var"}
	del := func() (int, string) {
		w := postAs(mux, "/account/admin/sites/"+siteC+"/delete", cookie, url.Values{"csrf": {p.csrf(acc)}})
		return w.Code, w.Body.String()
	}
	if code, body := del(); code != http.StatusConflict || !strings.Contains(body, "app/var") {
		t.Fatalf("delete = %d %s", code, body)
	}
	body := getAs(mux, "/account/admin?filter=deleted", cookie).Body.String()
	for _, want := range []string{"DELETED", "app/var", "1 shown", "?confirm=" + siteC} {
		if !strings.Contains(body, want) {
			t.Errorf("the register has no %q", want)
		}
	}
	for _, not := range []string{"?unlock=" + siteC, "?lock=" + siteC, "?hold=" + siteC, "LOCKED", "kept until unlocked"} {
		if strings.Contains(body, not) {
			t.Errorf("the register has %q", not)
		}
	}
	if f := p.instanceStats(mustAll(t, host)); f.Locked != 0 {
		t.Errorf("%d sites count as locked", f.Locked)
	}
	host.sites.remains = nil
	if code, _ := del(); code != http.StatusSeeOther {
		t.Errorf("the second delete = %d", code)
	}
}
