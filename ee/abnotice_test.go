//go:build ee

package ee

import (
	"encoding/json"
	"html"
	"io/fs"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/provenance"
	"github.com/ittrail/sitebin.io/web"
)

const (
	versionBText   = "This site is version B of a running test. Visitors will see version A only."
	unfinishedText = "Another site is taking over this site's files as version B of its test, and that is not finished. Without this site it cannot be finished, and that site may be left with a mix of both versions' files."
)

// Deleting version b of a running test ends what a part of another site's
// visitors see, so the account's pages ask once more. Any other site is
// deleted as before.
func TestDeletingVersionBAsksOnceMore(t *testing.T) {
	p, host, mux, acc, cookie := namedAccount(t)
	const plain = "bbcdefghijklmnopqrstuvwxyz"
	add := func(id string, versionB bool) {
		t.Helper()
		if err := linkOwned(p, acc, id); err != nil {
			t.Fatal(err)
		}
		host.sites.infos[id] = ext.SiteInfo{ViewID: id, Name: `Shop <b>`, Mode: "webserver", TestVersionB: versionB, Owner: acc.ID}
	}
	add(ownedSite, true)
	add(plain, false)
	del := func(id string) string { return "/account/sites/" + id + "/delete" }
	csrf := func(more ...string) url.Values {
		v := url.Values{"csrf": {p.csrf(acc)}}
		for _, k := range more {
			v.Set(k, "1")
		}
		return v
	}
	deleted := func(what string, want ...string) {
		t.Helper()
		if strings.Join(host.sites.deleted, " ") != strings.Join(want, " ") {
			t.Fatalf("%s: deleted %v, want %v", what, host.sites.deleted, want)
		}
	}

	// The classic page has no script: the question is a page of its own.
	w := postAs(mux, del(ownedSite), cookie, csrf())
	body := w.Body.String()
	if w.Code != 200 || !strings.Contains(body, versionBText) || !strings.Contains(body, `name="confirm"`) || !strings.Contains(body, `action="`+del(ownedSite)+`"`) {
		t.Errorf("the question = %d %s", w.Code, body)
	}
	if strings.Contains(body, "Shop <b>") || !strings.Contains(body, "Shop &lt;b&gt;") {
		t.Error("the site's name is not on the page as text")
	}
	deleted("asked in the classic pages")

	// The workspace asks for JSON and puts the question itself.
	w = postJSONMode(t, mux, del(ownedSite), csrf(), cookie)
	var a struct {
		OK      bool   `json:"ok"`
		Error   string `json:"error"`
		Confirm bool   `json:"confirm"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &a); err != nil || w.Code != http.StatusConflict || a.OK || !a.Confirm || a.Error != versionBText {
		t.Errorf("the question as JSON = %d %s", w.Code, w.Body)
	}
	deleted("asked in the workspace")

	// Confirming needs the same rights as the first step.
	if w := postAs(mux, del(ownedSite), cookie, url.Values{"confirm": {"1"}}); w.Code != http.StatusForbidden {
		t.Errorf("confirmed without the CSRF token = %d, want 403", w.Code)
	}
	deleted("confirmed without the CSRF token")

	if w := postAs(mux, del(plain), cookie, csrf()); w.Code != http.StatusSeeOther {
		t.Errorf("another site = %d, want 303", w.Code)
	}
	deleted("another site", plain)
	if w := postJSONMode(t, mux, del(ownedSite), csrf("confirm"), cookie); w.Code != 200 {
		t.Errorf("confirmed = %d %s", w.Code, w.Body)
	}
	deleted("confirmed", plain, ownedSite)

	// While another site's take-over is unfinished more is at stake, also when
	// the test is paused.
	if err := linkOwned(p, acc, ownedSite); err != nil {
		t.Fatal(err)
	}
	for _, running := range []bool{true, false} {
		host.sites.infos[ownedSite] = ext.SiteInfo{ViewID: ownedSite, Mode: "webserver", TestVersionB: running, TestTakenOver: true, Owner: acc.ID}
		if body := postAs(mux, del(ownedSite), cookie, csrf()).Body.String(); !strings.Contains(html.UnescapeString(body), unfinishedText) || strings.Contains(body, versionBText) {
			t.Errorf("an unfinished take-over, running %v: %s", running, body)
		}
		deleted("asked about the take-over", plain, ownedSite)
	}
}

// The operator's register deletes sites too, in both interfaces. Its question
// says what comes of the test.
func TestTheRegisterSaysThatASiteIsVersionB(t *testing.T) {
	p, host, mux := setupAdmin(t, "boss@example.com")
	cookie, accID := adminUser(t, p, mux, "boss@example.com", "admin")
	instance(t, host, accID)
	const versionB, plain = "aaaaaaaaaaaaaaaaaaaaaaaaaa", "cccccccccccccccccccccccccc"
	info := host.sites.infos[versionB]
	info.TestVersionB = true
	host.sites.infos[versionB] = info

	for id, want := range map[string]bool{versionB: true, plain: false} {
		body := getAs(mux, "/account/admin?confirm="+id, cookie).Body.String()
		if !strings.Contains(body, "Yes, delete "+id) || strings.Contains(body, versionBText) != want {
			t.Errorf("the question about %s says so: %v, want %v", id, !want, want)
		}
	}
	if strings.Contains(getAs(mux, "/account/admin", cookie).Body.String(), versionBText) {
		t.Error("the list itself says it")
	}
	const needed = "cccccccccccccccccccccccccc"
	info = host.sites.infos[needed]
	info.TestTakenOver = true
	host.sites.infos[needed] = info
	if body := html.UnescapeString(getAs(mux, "/account/admin?confirm="+needed, cookie).Body.String()); !strings.Contains(body, unfinishedText) {
		t.Error("the question does not say that a take-over needs the site")
	}
	var reg struct {
		Rows []struct{ ViewID, DeleteNote string }
	}
	if err := json.Unmarshal(getAs(mux, "/account/api/admin/register", cookie).Body.Bytes(), &reg); err != nil || len(reg.Rows) != 4 {
		t.Fatalf("the register is %+v, %v", reg, err)
	}
	for _, r := range reg.Rows {
		if want := map[string]string{versionB: versionBText, needed: unfinishedText}[r.ViewID]; r.DeleteNote != want {
			t.Errorf("%s: the note is %q, want %q", r.ViewID, r.DeleteNote, want)
		}
	}
	js, err := fs.ReadFile(uiFS, "ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(js), "r.DeleteNote") {
		t.Error("the workspace's register does not show the note")
	}
}

// The site's own page asks the same question before it deletes, in both
// interfaces; its script holds the text itself.
func TestTheSitePageAsksTheSameQuestion(t *testing.T) {
	js, err := fs.ReadFile(web.Assets, "static/edit.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{versionBText, unfinishedText} {
		if !strings.Contains(string(js), `"`+text+`"`) {
			t.Errorf("edit.js does not ask as the account's pages do: %q", text)
		}
	}
}

// The activity makes a sentence of what the log says. It knows every way a
// take-over is recorded, or it would say the opposite of what happened.
func TestTheActivityKnowsHowATakeOverIsRecorded(t *testing.T) {
	js, err := fs.ReadFile(uiFS, "ui/site.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, detail := range []string{provenance.DetailEndedAsItIs, provenance.DetailVersionB, provenance.DetailVersionBPart} {
		if !strings.Contains(string(js), `"`+detail+`"`) {
			t.Errorf("site.js does not know the detail %q", detail)
		}
	}
}
