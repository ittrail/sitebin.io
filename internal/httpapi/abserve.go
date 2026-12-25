package httpapi

import (
	"errors"
	"io/fs"
	"iter"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/internal/abtest"
	"github.com/ittrail/sitebin.io/internal/store"
)

// Serving a test (store.Meta.Test): one address, two sites. The site the
// address belongs to is version a, the other one version b. authz names the
// folder of one of them per request, after the site's own gate has admitted
// it (admit); the address stays what it is.
//
// Rules that hold everywhere here:
//
//   - The version follows from the test and the visitor's network alone
//     (abtest.Pick). Nothing a client sends chooses it, nothing is stored, and
//     every request of a visitor, a form post and the script's beacon included,
//     gets the same one on every node.
//   - Whether the test is in effect is asked anew on every request and never
//     stored. When it is not, everybody gets the site itself and no record is
//     stamped, so both versions always cover the same hours. Only the short
//     cache rule holds through a pause (testCacheControl).
//   - While version b's files replace the site's own (store.Test.Ending),
//     the site's folder holds some of each. Everybody is served version b
//     then, from its own folder, and no record is stamped. Only where b cannot
//     or must not be shown they get the site's folder, as it is.
//   - A path view (/v/<id>/) is never part of a test.

// abPause is why a running test does not serve its other version right now.
type abPause string

const (
	abPlan      abPause = "plan"      // the site's plan has no tests
	abAnalytics abPause = "analytics" // the site collects no statistics: off, or not in the plan
	abType      abPause = "type"      // one of the two is not a plain website
	abPassword  abPause = "password"  // one of the two has a view password
	abTrust     abPause = "trust"     // with accounts: one of the two is not trusted
	abMissing   abPause = "missing"   // the other site is deleted
	abOwner     abPause = "owner"     // the two have different owners, or, with accounts, none
	abLocked    abPause = "locked"    // one of the two is locked
	abClosed    abPause = "closed"    // one of the two is closed to visitors (store.Meta.Closed)
	abExpired   abPause = "expired"   // one of the two has expired
	abWarning   abPause = "warning"   // the other site's visitors see a warning first
	abStart     abPause = "start"     // the other site has no start page, or no files at all
	abUnread    abPause = "unread"    // the other site cannot be read right now
	abNode      abPause = "node"      // this cluster follower may not serve the other site
)

// abTestsPlanAllows reads the site's stamped flag for tests, as
// analyticsPlanAllows reads its own: with accounts it must be true, without
// them only an explicit false is off.
func (a *API) abTestsPlanAllows(site *store.Site) bool {
	q := site.Meta.QuotaABTests
	if a.accountsEnabled() {
		return q != nil && *q
	}
	return q == nil || *q
}

// testInEffect returns the other site of the site's running test when the
// test is in effect. Otherwise it returns nil and why the test is paused, or
// "" when the site runs none.
//
// The site's own conditions come first, so the other site is read only when
// nothing about the site itself stands against the test. What counts is this
// site's test, whether or not the other one still carries its hint
// (Meta.TestOf).
//
// While the test is ending with version b, what it needs in order to count
// pauses it no longer: nobody is counted then, and a pause would serve everybody
// the site's folder, which may hold some of each version.
func (a *API) testInEffect(site *store.Site) (b *store.Site, why abPause) {
	b, why, _ = a.testPause(site)
	return b, why
}

// testPause is testInEffect, and says whether the reason is about the other
// site rather than this one.
func (a *API) testPause(site *store.Site) (b *store.Site, why abPause, others bool) {
	m := &site.Meta
	if !m.Test.Running() {
		return nil, "", false
	}
	now := time.Now()
	for why := range a.testedObstacles(site, now) {
		if endingWithB(site) && (why == abPlan || why == abAnalytics) {
			continue
		}
		return nil, why, false
	}
	other, _ := m.Test.Other()
	if !a.followerServes(other.Site) {
		return nil, abNode, true
	}
	b, err := there(a.st.ByViewID(other.Site))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, abMissing, true
		}
		a.testUnread(site.ViewID, other.Site, err)
		return nil, abUnread, true
	}
	for why, err := range a.otherObstacles(b, m.OwnerAccountID, now) {
		if err != nil {
			a.testUnread(site.ViewID, other.Site, err)
		}
		return nil, why, true
	}
	return b, "", false
}

// there is a look at a test's other site: one that was deleted is not there,
// also while some of its files could not be removed yet (store.Meta.Deleting).
// Its lock is nobody's, and nothing of it can be shown or copied any more.
func there(site *store.Site, err error) (*store.Site, error) {
	if err == nil && site.Meta.Deleting() {
		return nil, store.ErrNotFound
	}
	return site, err
}

// testedObstacles are what about the site itself stands against a test on it.
// They pause a running test and refuse a new one. Each is asked only when the
// caller wants it, so the first costs no more than itself. Statistics come
// last: they are what the owner turns on right there, once nothing else is in
// the way.
//
// The site's lock, expiry and password, and that it is closed, are answered by
// its gate before any version is asked for. They are asked here too for the
// callers that never pass that gate.
func (a *API) testedObstacles(site *store.Site, now time.Time) iter.Seq[abPause] {
	return func(yield func(abPause) bool) {
		m, accounts := &site.Meta, a.accountsEnabled()
		_ = (!m.IsLocked() || yield(abLocked)) &&
			(!m.Expired(now) || yield(abExpired)) &&
			(!closedToVisitors(site) || yield(abClosed)) &&
			(a.abTestsPlanAllows(site) || yield(abPlan)) &&
			(m.Mode == store.ModeWebserver || yield(abType)) &&
			(!m.ViewPasswordProtected || yield(abPassword)) &&
			(!accounts || m.OwnerAccountID != "" || yield(abOwner)) &&
			(!accounts || a.st.Trusted(site) || yield(abTrust)) &&
			(a.analyticsInEffect(site) || yield(abAnalytics))
	}
}

// otherObstacles are what about the site b stands against it being the other
// version of a test of owner's site, as testedObstacles. The error comes with
// abUnread.
//
// A version is a site that can be shown, so b needs its start page. Without
// it its visitors would get the tested site's pages and count for a version
// they never saw. That covers a site whose files are gone, and the moment in
// which a new upload replaces them.
func (a *API) otherObstacles(b *store.Site, owner string, now time.Time) iter.Seq2[abPause, error] {
	return func(yield func(abPause, error) bool) {
		m, accounts := &b.Meta, a.accountsEnabled()
		more := (m.OwnerAccountID == owner || yield(abOwner, nil)) &&
			(!m.IsLocked() || yield(abLocked, nil)) &&
			(!m.Expired(now) || yield(abExpired, nil)) &&
			(!closedToVisitors(b) || yield(abClosed, nil)) &&
			(m.Mode == store.ModeWebserver || yield(abType, nil)) &&
			(!m.ViewPasswordProtected || yield(abPassword, nil)) &&
			// As warnsFirst: a trusted site's visitors see no warning.
			(m.VisitorWarning == nil || a.st.Trusted(b) || yield(abWarning, nil)) &&
			(!accounts || a.st.Trusted(b) || yield(abTrust, nil))
		if !more {
			return
		}
		if ok, err := hasStartPage(b); err != nil {
			yield(abUnread, err)
		} else if !ok {
			yield(abStart, nil)
		}
	}
}

// hasStartPage reports whether the site's folder holds the page its address
// opens on: one of the file server's index files, and index.html alone for a
// single-page app, which answers its routes with it. A folder that is gone holds
// none; anything else that cannot be read is an error.
func hasStartPage(site *store.Site) (bool, error) {
	root, err := store.OpenServedRoot(site)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer root.Close()
	names := indexNames
	if site.Meta.SPAFallback {
		names = names[:1]
	}
	for _, name := range names {
		fi, err := root.Stat(name)
		if err == nil && fi.Mode().IsRegular() {
			return true, nil
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
	}
	return false, nil
}

// testUnread logs, once a minute for each site, that the site named other,
// which the site viewID is in a test with, could not be read.
func (a *API) testUnread(viewID, other string, err error) {
	if a.testWarn.Allow(viewID) {
		a.log.Error("the other site of a running test cannot be read; the site is served without it", "id", viewID, "other", other, "err", err)
	}
}

// versionFor is the version of the site's test that the visitor of r gets:
// "a", "b", or "" for none. b is the other site while the test is in effect,
// also for a visitor who gets no version, because they opted out of the
// statistics or because the test is ending with b; it is nil when the test is
// not in effect.
//
// r is any request of the visitor that came through Caddy: authz's, a form's
// or a beacon's. The caller knows that it did not come through a path view.
func (a *API) versionFor(r *http.Request, site *store.Site) (key string, b *store.Site) {
	b, _ = a.testInEffect(site)
	if b == nil || endingWithB(site) || optedOut(r) {
		return "", b
	}
	other, _ := site.Meta.Test.Other()
	return abtest.Pick(site.Meta.Test.ID, clientNet(clientIP(r)), other.Share), b
}

// endingWithB reports whether version b's files are replacing the site's own,
// or a take-over broke off and left some of each there.
func endingWithB(site *store.Site) bool {
	return site.Meta.Test.Running() && site.Meta.Test.Ending != ""
}

// testStamp is what a statistics record of the site carries for a visitor of
// version key: "" for none.
func testStamp(site *store.Site, key string) string {
	if key == "" {
		return ""
	}
	return abtest.Stamp(site.Meta.Test.ID, key)
}

// servedVersion is the site whose folder answers a visitor of version key
// (versionFor), site's own when that is "".
//
// It is the visitor's version, except where only the other one has the file:
// an open tab, a script loaded later and a shared link keep working when the
// two sites' files differ. The visitor stays one of their version then, or
// reaching a thank-you page that only the other site has would count for the
// other version. The start page is never borrowed: it is what a visitor of a
// version has seen. A single-page app answers every other path with its own,
// so there only a path with a file extension can go to the other version.
//
// What a robot or a service reads about the address itself is always the
// site's own: a draft's robots.txt could take the site out of a search engine.
//
// While the test is ending with b, everything else is b's, for everybody: what
// is left of the site's own files belongs to neither version.
//
// rawURI and prefix are servedFile's.
func (a *API) servedVersion(site, b *store.Site, key, rawURI, prefix string) *store.Site {
	if b == nil || key == "" && !endingWithB(site) {
		return site
	}
	p := underMount(requestPath(rawURI), prefix)
	if aboutTheAddress(p) {
		return site
	}
	if endingWithB(site) {
		return b
	}
	picked, other := site, b
	if key == abtest.KeyB {
		picked, other = b, site
	}
	if p == "/" || picked.Meta.SPAFallback && path.Ext(p) == "" {
		return picked
	}
	if !answersWithFile(picked, p) && answersWithFile(other, p) {
		return other
	}
	return picked
}

// aboutTheAddress reports whether p is a file about the address rather than
// a part of the site: robots.txt, a sitemap at the root, .well-known.
func aboutTheAddress(p string) bool {
	if p == "/robots.txt" || strings.HasPrefix(p, "/.well-known/") {
		return true
	}
	sitemap, _ := path.Match("/sitemap*.xml", p)
	return sitemap
}

// answersWithFile reports whether the site's folder answers p, the decoded path
// within the site, with a file: its own, or a folder's start page. Without
// its slash a folder counts too: the file server redirects to it.
func answersWithFile(site *store.Site, p string) bool {
	root, err := store.OpenServedRoot(site)
	if err != nil {
		return false
	}
	defer root.Close()
	file, index := servedAt(root, p)
	return file || index
}

// testCacheControl is the Cache-Control value for a request within the site
// while its test is running, or "" to keep the one the served site's policy
// gives. The two versions share their addresses, so only a file whose name
// carries a hash of its content keeps its lifetime: the same name is the same
// bytes in both. Everything else is asked for again each time, whatever the
// owner's policy and rules say, and kept out of shared caches, which would
// hand one visitor's version to the next.
//
// A paused test is a running one here. An ordinary change of the other site
// can pause it for a moment, and a visitor who may keep this site's
// stylesheet for a day then would see the other site's page with it once the
// pause is over.
//
// A visitor whose network changed asks with the entity tag of the version they
// hold. The file server makes it of the file's time and size, so two files
// that agree in both keep the visitor on the copy they have. Uploads take the
// time they are written, in nanoseconds; it takes preserved timestamps (FTP)
// and an equal size for two different files to agree.
func testCacheControl(p string, isFile bool) string {
	if isFile && !documentExts[strings.ToLower(path.Ext(p))] && fingerprinted(p) {
		return ""
	}
	return "private, max-age=0, must-revalidate"
}

// canonicalHeader carries, from authz to Caddy, the address a page is a
// version of. Caddy sends it as a Link header (rel="canonical") on a 2xx, and
// strips any copy a client sent before the gate runs.
const canonicalHeader = "X-Sitebin-Canonical"

// canonicalAddress is where the page at rawURI of a site that is the other
// version of a running test really lives: the tested site's address with the
// request's path. It is "" for every other site and address. A search engine
// that finds the draft at its generated address then lists the tested page.
// The site's own domains stay what they are, real addresses.
//
// The tested site's address is its first domain that serves it. The generated
// address would compete with the owner's own domain in search results, so it is
// named only where there is none.
//
// The path is escaped and the query is left out: the value goes into the Link
// header as it is, where a bare ">" would end the address.
func (a *API) canonicalAddress(site *store.Site, addr, rawURI string) string {
	if site.Meta.TestOf == "" || site.Meta.Mode != store.ModeWebserver || !a.isViewHost(addr) {
		return ""
	}
	tested, err := a.st.RunningTestOf(site.ViewID, site.Meta.TestOf)
	if err != nil {
		a.testUnread(site.ViewID, site.Meta.TestOf, err)
		return ""
	}
	// A site that went to another owner must not have its pages credited to
	// the one it left behind.
	if tested == nil || tested.Meta.OwnerAccountID != site.Meta.OwnerAccountID || !a.followerServes(tested.ViewID) {
		return ""
	}
	u, err := url.ParseRequestURI(rawURI)
	if err != nil || !strings.HasPrefix(u.Path, "/") {
		return ""
	}
	base := a.primaryURL(tested)
	if own := tested.Meta.ServingDomains(); len(own) > 0 {
		base = a.cfg.SiteURL(own[0])
	}
	return strings.TrimSuffix(base, "/") + u.EscapedPath()
}
