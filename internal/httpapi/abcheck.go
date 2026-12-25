package httpapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/html"

	"github.com/ittrail/sitebin.io/internal/abtest"
	"github.com/ittrail/sitebin.io/internal/analytics"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/store"
)

// What an owner hears before a test starts: what refuses it, what could spoil
// it, and how small a difference it could show. Nothing here writes.

// abNotice is one reason or one warning: a word for programs, a sentence for
// people.
type abNotice struct {
	Code string `json:"code"`
	Text string `json:"text"`
}

// The reasons a start knows beyond those that pause a running test (abPause).
const (
	abInstance = "instance" // the server collects no statistics
	abAddress  = "address"  // nothing but a path view serves the site
	abRunning  = "running"  // the site is in a running test
	abSame     = "same"     // the two sites are one
	abGoal     = "goal"     // the goal cannot be measured
	abShare    = "share"    // version b's share is none of the offered ones

	// These come with an end. The first says that the site may lack some of
	// version b, the second that no snapshot was taken of what it was before.
	// The third refuses an end that does not say make_public (wouldPublish).
	abUnfinished = "unfinished"
	abNoSnapshot = "no_snapshot"
	abMakePublic = "make_public"
)

// obstacleTexts say what stands against a test, about the site itself and
// about the other one. They hold for a start and for a pause alike.
var obstacleTexts = map[string]struct{ site, other string }{
	string(abPlan):      {site: "This site's plan has no A/B tests."},
	abInstance:          {site: "This server collects no statistics, and a test counts with them."},
	string(abAnalytics): {site: "Statistics are off for this site, and a test counts with them. Turn them on first."},
	string(abType): {"This site is a file viewer or a container project. A test needs two plain websites.",
		"The other site is a file viewer or a container project. A test needs two plain websites."},
	string(abPassword): {"This site has a view password. Remove it to run a test.",
		"The other site has a view password. Remove it to use the site in a test."},
	string(abTrust): {"This site's plan does not let it take part in a test.",
		"The other site's plan does not let it take part in a test."},
	string(abOwner): {"This site belongs to no account. Adopt it into your account to run a test.",
		"The two sites belong to different owners. A test needs two sites of one owner."},
	string(abLocked):  {"This site is locked.", "The other site is locked."},
	string(abExpired): {"This site has expired. Give it a later expiry date first.", "The other site has expired. Give it a later expiry date first."},
	string(abClosed): {"This site is closed to visitors. Open it to them first.",
		"The other site is closed to visitors. Open it to them first."},
	string(abMissing): {other: "The other site was deleted."},
	string(abWarning): {other: "The other site's visitors see a warning page first, so it cannot be shown in a test."},
	string(abStart):   {other: "The other site has no start page. Upload an index.html to it."},
	string(abUnread):  {"This site cannot be read right now. Try again in a minute.", "The other site cannot be read right now. Try again in a minute."},
	string(abNode):    {other: "This server cannot show the other site right now."},
	abAddress:         {site: "This site has no address of its own a test could run at. Add a domain first."},
	abRunning: {"This site is in a running test already. End that one first.",
		"The other site is in a running test already. End that one first, or choose another site."},
	abSame:  {site: "Choose another site as version B: a site cannot be tested against itself."},
	abGoal:  {site: "This goal is not saved for this site any more. Choose another one."},
	abShare: {site: "Version B can get 10, 20 or 50 percent of the visitors."},
}

func obstacle(code string, other bool) abNotice {
	t := obstacleTexts[code]
	if other {
		return abNotice{code, t.other}
	}
	return abNotice{code, t.site}
}

// pauseCode is a pause's word as the answers name it. Statistics that are
// missing are the server's, the plan's or the owner's to turn on, and only
// one of them can be told to.
func (a *API) pauseCode(site *store.Site, why abPause) string {
	if why == abAnalytics {
		if reason := a.analyticsReason(site); reason != "" {
			return reason
		}
	}
	return string(why)
}

// siteRefusals are what about the site itself stands against starting a test
// on it, whichever the other site is.
func (a *API) siteRefusals(site *store.Site, now time.Time) []abNotice {
	out := []abNotice{}
	add := func(code string) {
		if n := obstacle(code, false); !slices.Contains(out, n) { // a plan can lack both tests and statistics
			out = append(out, n)
		}
	}
	for why := range a.testedObstacles(site, now) {
		add(a.pauseCode(site, why))
	}
	if len(a.servingURLs(site)) == 0 {
		add(abAddress)
	}
	return out
}

// otherRefusals are what about the site b stands against it being version b
// of a new test of owner's.
func (a *API) otherRefusals(b *store.Site, owner string, now time.Time) []abNotice {
	out := []abNotice{}
	for why, err := range a.otherObstacles(b, owner, now) {
		if err != nil {
			a.log.Error("test: a site's files cannot be read", "id", b.ViewID, "err", err)
		}
		out = append(out, obstacle(string(why), true))
	}
	return a.addRunning(out, b, true)
}

// addRunning adds that the site is in a running test, when it is.
func (a *API) addRunning(out []abNotice, site *store.Site, other bool) []abNotice {
	switch in, err := a.st.InRunningTest(site); {
	case err != nil:
		a.log.Error("test: cannot tell whether a site is in a running test", "id", site.ViewID, "err", err)
		return append(out, obstacle(string(abUnread), other))
	case in:
		return append(out, obstacle(abRunning, other))
	}
	return out
}

// startRefusals are everything that stands against starting a test of site
// against b with this goal (nil: one that is no longer saved) and share.
func (a *API) startRefusals(site, b *store.Site, goal *store.AnalyticsGoal, share int, now time.Time) []abNotice {
	out := a.addRunning(a.siteRefusals(site, now), site, false)
	if b.ViewID == site.ViewID {
		out = append(out, obstacle(abSame, false))
	} else {
		out = append(out, a.otherRefusals(b, site.Meta.OwnerAccountID, now)...)
	}
	if goal == nil {
		out = append(out, obstacle(abGoal, false))
	} else if err := store.ValidTestGoal(*goal); err != nil {
		out = append(out, abNotice{abGoal, "This goal cannot be measured: " + strings.TrimPrefix(err.Error(), "goal: ") + "."})
	}
	if !slices.Contains([]int{10, 20, 50}, share) {
		out = append(out, obstacle(abShare, false))
	}
	return out
}

// ---- warnings ----

// What the check reads of a site at most, however large it is. Variables for
// the tests.
var (
	checkFiles         = 200      // pages and scripts read
	checkPart    int64 = 1 << 20  // of each
	checkBytes   int64 = 32 << 20 // of all together
	checkEntries       = 20_000   // files and folders looked at
)

// How long a check may take, and how many there may be. Whoever can create two
// sites can ask for one, and it reads megabytes; so only checkSlots run at
// once on the instance, and one for an owner. One more owner waits for
// checkWait, and is then told to come back; that is longer than a check takes,
// so the first in the line gets a turn. A check that reaches checkTime says
// what it found until then, as it does at the other limits.
const checkSlots = 2

var (
	checkTime = 5 * time.Second
	checkWait = 6 * time.Second
)

// forecastTime is how long the site's statistics are read for a forecast. A
// very busy site gets none, rather than an owner who waits for a minute.
var forecastTime = 5 * time.Second

// checkRetry is the Retry-After, in seconds, when no check was free.
const checkRetry = 5

// errCheckBusy answers a start, or its check, that got no turn to read.
var errCheckBusy = errors.New("another check before a start is running")

// checkTurns lets checkSlots checks run at once, and hands the turns on in the
// order they were asked for.
type checkTurns struct {
	mu      sync.Mutex
	in      map[string]bool // the keys of who has a turn or waits for one
	running int
	waiting []chan struct{} // each closed when it is its turn
}

func newCheckTurns() *checkTurns { return &checkTurns{in: map[string]bool{}} }

// take waits for a turn until ctx ends; leave gives it back. Whoever shares a
// key with somebody who has a turn or waits for one gets none, at once: a
// second place in the line would be taken from somebody else.
func (c *checkTurns) take(ctx context.Context, keys ...string) (leave func(), ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if slices.ContainsFunc(keys, func(k string) bool { return c.in[k] }) {
		return nil, false
	}
	for _, k := range keys {
		c.in[k] = true
	}
	leave = func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.forget(keys)
		if len(c.waiting) == 0 {
			c.running--
			return
		}
		close(c.waiting[0]) // it takes over the turn
		c.waiting = c.waiting[1:]
	}
	if c.running < checkSlots {
		c.running++
		return leave, true
	}
	turn := make(chan struct{})
	c.waiting = append(c.waiting, turn)
	c.mu.Unlock()
	select {
	case <-turn:
	case <-ctx.Done():
	}
	c.mu.Lock()
	if i := slices.Index(c.waiting, turn); i >= 0 { // still waiting
		c.waiting = slices.Delete(c.waiting, i, i+1)
		c.forget(keys)
		return nil, false
	}
	return leave, true
}

func (c *checkTurns) forget(keys []string) {
	for _, k := range keys {
		delete(c.in, k)
	}
}

// checkKeys is who a check of the site counts for: its owner, whoever asks,
// or the network of the client when nobody owns it; and the site itself.
func checkKeys(r *http.Request, site *store.Site) []string {
	who := "account " + site.Meta.OwnerAccountID
	if site.Meta.OwnerAccountID == "" {
		who = "client " + clientNet(clientIP(r))
	}
	return []string{who, "site " + site.ViewID}
}

// readBeforeStart reads what the two sites' files and the site's statistics
// say about a test that may start: the warnings, and the forecast when it is
// asked for. It is errCheckBusy when there was no turn to read, or nobody
// waits for the answer any more; then nothing may start.
func (a *API) readBeforeStart(r *http.Request, site, b *store.Site, goal store.AnalyticsGoal, share int, now time.Time, forecast bool) ([]abNotice, *abForecast, error) {
	warnings, err := a.warningsInTurn(r, site, b, goal)
	var f *abForecast
	if err == nil && forecast { // the turn is somebody else's by now
		f = a.startForecast(r.Context(), site, goal, share, now)
	}
	if r.Context().Err() != nil {
		err = errCheckBusy
	}
	if err != nil {
		return nil, nil, err
	}
	return warnings, f, nil
}

// warningsInTurn is startWarnings once there is a turn for it, and within its
// time.
func (a *API) warningsInTurn(r *http.Request, site, b *store.Site, goal store.AnalyticsGoal) ([]abNotice, error) {
	waiting, stop := context.WithTimeout(r.Context(), checkWait)
	defer stop()
	leave, ok := a.checks.take(waiting, checkKeys(r, site)...)
	if !ok {
		return nil, errCheckBusy
	}
	defer leave()
	reading, stop := context.WithTimeout(r.Context(), checkTime)
	defer stop()
	return a.startWarnings(r.WithContext(reading), site, b, goal), nil
}

// siteFacts is what the pages and scripts of a site say, as far as they were
// read. What is found is there; what is not may still be.
type siteFacts struct {
	start  []byte   // the start page
	form   string   // the first file with a form whose key was not known
	worker string   // the first file that registers a service worker
	names  []string // every file, as a path in the site
	whole  bool     // names are all there are
}

var (
	formAddress    = regexp.MustCompile(`/_sitebin/forms/([a-z2-7]+)`)
	registerWorker = regexp.MustCompile(`serviceWorker\s*\??\.\s*register\b`)
)

// readFacts reads the site's folder: the start page first, then pages and
// scripts in the order of their names, until ctx ends. It opens regular files
// only and follows no link. known says which form keys need no mention; nil
// asks for none.
func readFacts(ctx context.Context, site *store.Site, known func(key string) bool) (siteFacts, error) {
	f := siteFacts{whole: true}
	root, err := store.OpenServedRoot(site)
	if err != nil {
		return f, err
	}
	defer root.Close()
	files, left := 0, checkBytes
	read := func(name string) []byte {
		if files == checkFiles || left <= 0 {
			return nil
		}
		files++
		file, _, err := fsx.OpenRegular(root, name)
		if err != nil {
			return nil
		}
		defer file.Close()
		b, _ := io.ReadAll(io.LimitReader(file, min(checkPart, left)))
		left -= int64(len(b))
		for rest := b; known != nil && f.form == ""; {
			m := formAddress.FindSubmatchIndex(rest)
			if m == nil {
				break
			}
			if key := rest[m[2]:m[3]]; len(key) == store.FormKeyLen && !known(string(key)) {
				f.form = name
			}
			rest = rest[m[1]:]
		}
		if f.worker == "" && registerWorker.Match(b) {
			f.worker = name
		}
		return b
	}
	startPage := indexNames[0]
	if fi, err := root.Lstat(startPage); err == nil && fi.Mode().IsRegular() {
		f.start = read(startPage)
	}
	entries, enough := 0, errors.New("enough read")
	err = store.WalkFiles(root, func(name string, fi fs.FileInfo, _ func() (string, error)) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if entries++; entries > checkEntries {
			f.whole = false
			return enough
		}
		if !fi.Mode().IsRegular() {
			return nil
		}
		f.names = append(f.names, name)
		switch strings.ToLower(path.Ext(name)) {
		case ".html", ".htm", ".xhtml", ".js", ".mjs":
			if name != startPage {
				read(name)
			}
		}
		return nil
	}, func(string) { f.whole = false })
	if err == enough {
		err = nil
	}
	return f, err
}

// startPageFacts is what a start page tells browsers and search engines.
type startPageFacts struct {
	script    bool   // it loads the statistics script
	noindex   bool   // it asks not to be listed
	canonical string // the address it names as its own
}

// readStartPage reads the markup as a browser does: comments and the text of
// scripts say nothing.
func readStartPage(b []byte) (f startPageFacts) {
	z := html.NewTokenizer(bytes.NewReader(b))
	for {
		switch z.Next() {
		case html.ErrorToken:
			return f
		case html.StartTagToken, html.SelfClosingTagToken:
		default:
			continue
		}
		tag, more := z.TagName()
		name, attrs := string(tag), map[string]string{}
		for more {
			var k, v []byte
			k, v, more = z.TagAttr()
			if _, twice := attrs[string(k)]; !twice {
				attrs[string(k)] = string(v)
			}
		}
		switch name {
		case "script":
			src, _, _ := strings.Cut(attrs["src"], "?")
			f.script = f.script || strings.HasSuffix(src, "/_sitebin/analytics.js")
		case "meta":
			if who := strings.ToLower(strings.TrimSpace(attrs["name"])); who == "robots" || who == "googlebot" {
				for _, word := range strings.FieldsFunc(strings.ToLower(attrs["content"]), func(r rune) bool { return r == ',' || r == ' ' }) {
					f.noindex = f.noindex || word == "noindex" || word == "none"
				}
			}
		case "link":
			if f.canonical == "" && slices.Contains(strings.Fields(strings.ToLower(attrs["rel"])), "canonical") {
				f.canonical = strings.TrimSpace(attrs["href"])
			}
		}
	}
}

// startWarnings are what could spoil a test that may start. They say what was
// found; a site nothing was found in can still have it.
func (a *API) startWarnings(r *http.Request, site, b *store.Site, goal store.AnalyticsGoal) []abNotice {
	out := []abNotice{}
	add := func(code, format string, args ...any) {
		out = append(out, abNotice{code, fmt.Sprintf(format, args...)})
	}
	keys := map[string]bool{}
	for _, form := range site.Meta.Forms {
		keys[form.Key] = true
	}
	// The other site first: more depends on it, should the time not be enough.
	theirs := a.factsOf(r.Context(), b, func(key string) bool { return keys[key] })
	own := a.factsOf(r.Context(), site, nil)

	if goal.Type == "path" && !b.Meta.SPAFallback {
		at := mounts(site)
		if !hasGoalPage(r.Context(), at, b, theirs, goal.Value) {
			if site.Meta.SPAFallback || hasGoalPage(r.Context(), at, site, own, goal.Value) {
				add("goal_page_missing", "The other site has no page %s. Its visitors get this site's page there, and still count for version B.", goal.Value)
			} else {
				add("goal_page_missing", "Neither of the two sites has a page %s, and only a page that exists is counted. Check the path of the goal.", goal.Value)
			}
		}
	}
	if theirs.form != "" {
		add("form_key", "A form in the other site's %s posts to an address this site does not have, so its messages would not arrive during the test. Use one of this site's forms there.", theirs.form)
	}
	start := readStartPage(theirs.start)
	if s := site.Meta.Analytics; s != nil && s.Mode == "script" && !start.script {
		add("script_missing", "This site counts its visitors with a script, and the other site's start page does not load it. Version B's visitors would not be counted.")
	}
	if start.noindex {
		add("noindex", "The other site's start page asks search engines not to list it (noindex). During the test they can meet it at this site's address.")
	}
	if a.leadsElsewhere(site, start.canonical) {
		add("canonical", "The other site's start page names %s as its address (canonical). During the test search engines can meet it at this site's address.", start.canonical)
	}
	var workers []string
	if own.worker != "" {
		workers = append(workers, "this site's "+own.worker)
	}
	if theirs.worker != "" {
		workers = append(workers, "the other site's "+theirs.worker)
	}
	if len(workers) > 0 {
		add("service_worker", "A service worker is registered in %s. It can show returning visitors stored pages of the version they are not in.", strings.Join(workers, " and in "))
	}
	if long := longestKept(site.Meta); long != "" {
		add("cache", "This site's settings let browsers keep files %s. Visitors who were here before can see old files together with version B until then.", long)
	}
	if domains := b.Meta.ServingDomains(); len(domains) > 0 {
		add("own_domain", "The other site keeps answering at %s. Visitors who come there are not part of the test.", strings.Join(domains, ", "))
	}
	if who := a.othersWhoChange(r, b); who != "" {
		add("shared", "%s can change the other site, and with it what version B's visitors see at this site's address.", who)
	}
	return out
}

func (a *API) factsOf(ctx context.Context, site *store.Site, known func(key string) bool) siteFacts {
	f, err := readFacts(ctx, site, known)
	if err != nil {
		f.whole = false
		if !errors.Is(err, context.Canceled) {
			a.log.Warn("test: a site's files could not all be checked before a start", "id", site.ViewID, "err", err)
		}
	}
	return f
}

// mounts are the paths the site's addresses are attached at, each once; ""
// is the root.
func mounts(site *store.Site) []string {
	out := []string{""}
	for _, addr := range site.Meta.CustomDomains {
		if i := strings.IndexByte(addr, '/'); i > 0 && !slices.Contains(out, addr[i:]) {
			out = append(out, addr[i:])
		}
	}
	return out
}

// hasGoalPage reports whether one of the site's files answers a path the goal
// counts, or whether that cannot be told, because it has more files than were
// looked at or ctx has ended. A goal's path is the one in the visitor's
// address bar, so it carries the path the tested site is attached at.
func hasGoalPage(ctx context.Context, mounts []string, site *store.Site, facts siteFacts, value string) bool {
	if !strings.Contains(value, "*") {
		return slices.ContainsFunc(mounts, func(mount string) bool {
			under := underMount(value, mount)
			return strings.HasPrefix(value, mount) && strings.HasPrefix(under, "/") && answersWithFile(site, under)
		})
	}
	matches := analytics.PathMatcher(value)
	for _, name := range facts.names {
		if ctx.Err() != nil {
			return true
		}
		paths := []string{"/" + name}
		if dir, file := path.Split("/" + name); slices.Contains(indexNames, file) {
			paths = append(paths, dir, strings.TrimSuffix(dir, "/"))
		}
		for _, mount := range mounts {
			for _, p := range paths {
				if matches(mount + p) {
					return true
				}
			}
		}
	}
	return !facts.whole
}

// leadsElsewhere reports whether a page's canonical address is on none of the
// site's own.
func (a *API) leadsElsewhere(site *store.Site, canonical string) bool {
	u, err := url.Parse(canonical)
	if err != nil || u.Host == "" {
		return false
	}
	at := strings.ToLower(u.Hostname()) + strings.TrimSuffix(u.Path, "/") + "/"
	return !slices.ContainsFunc(a.siteAddresses(site), func(addr string) bool {
		return strings.HasPrefix(at, strings.ToLower(addr)+"/")
	})
}

// longestKept says for how long the site's own settings let a browser keep a
// page or a file without asking, "" when that is an hour at most.
func longestKept(m store.Meta) string {
	policies := []string{m.CachePolicy()}
	for _, rule := range m.CacheRules {
		policies = append(policies, rule.Cache)
	}
	for _, long := range []struct{ text, policy string }{
		{"for a year", store.CacheYear},
		{"for a year", store.CacheImmutable},
		{"for a week", store.CacheWeek},
		{"for a day", store.CacheDay},
		{"for as long as they choose", store.CacheOff},
	} {
		if slices.Contains(policies, long.policy) {
			return long.text
		}
	}
	return ""
}

// othersWhoChange names who else than the caller manages b, as the start of a
// sentence: its admins, by their address to the owner alone. "" for nobody.
func (a *API) othersWhoChange(r *http.Request, b *store.Site) string {
	act := a.actorOf(r)
	p, _ := ext.Get()
	dir, _ := p.(ext.AccountDirectory)
	n, names, plans := 0, []string{}, planCache{}
	for _, admin := range b.Meta.Admins {
		if admin.Account == act.account {
			continue
		}
		if st, err := a.standingWith(b, admin.Account, plans); st == standNone && err == nil {
			continue
		}
		n++
		if act.role == roleOwner && dir != nil {
			if email, ok := dir.AccountEmail(admin.Account); ok && email != "" {
				names = append(names, email)
			}
		}
	}
	switch {
	case n == 0:
		return ""
	case len(names) < n:
		return "Other people"
	case n == 1:
		return names[0]
	}
	return strings.Join(names[:n-1], ", ") + " and " + names[n-1]
}

// ---- the forecast ----

const (
	forecastBack    = 28 // days looked back
	forecastMinDays = 7
	forecastWeeks   = 8
)

// abForecast is what the site's last weeks promise a test.
type abForecast struct {
	VisitorsPerDay float64 `json:"visitors_per_day"`
	Rate           float64 `json:"rate"` // of them, who reach the goal
	Weeks          int     `json:"weeks"`
	// Detectable is the rate version B needs to be shown better within Weeks,
	// in four of five tests. It is null when so few visitors come that no
	// difference would show.
	Detectable *float64 `json:"detectable"`
}

// startForecast looks at the site's last 28 whole days. It is nil when they
// hold less than a week of statistics, or nobody, or when they cannot be read
// within forecastTime. It stops reading when ctx ends.
func (a *API) startForecast(ctx context.Context, site *store.Site, goal store.AnalyticsGoal, share int, now time.Time) *abForecast {
	loc := a.analyticsTZ(site)
	day := func(back int) time.Time {
		l := now.In(loc)
		return time.Date(l.Year(), l.Month(), l.Day()-back, 0, 0, 0, 0, loc)
	}
	_, first, err := analytics.Storage(site.Dir())
	days := forecastBack
	for days > 0 && (first == "" || day(days).Format(time.DateOnly) < first) {
		days--
	}
	if err == nil && days < forecastMinDays {
		return nil
	}
	var c versionCount
	if err == nil {
		reading, stop := context.WithTimeout(ctx, forecastTime)
		defer stop()
		c, err = a.count(reading, site, goal, analytics.Query{From: day(days), To: day(0), Loc: loc})
	}
	switch {
	case ctx.Err() != nil:
		return nil
	case errors.Is(err, context.DeadlineExceeded):
		a.log.Warn("test: no forecast, the site's statistics take too long to read", "id", site.ViewID, "days", days)
		return nil
	case err != nil:
		a.log.Error("test: a site's statistics cannot be read for a forecast", "id", site.ViewID, "err", err)
		return nil
	}
	if c.visitors == 0 {
		return nil
	}
	f := &abForecast{VisitorsPerDay: float64(c.visitors) / float64(days), Rate: c.rate(), Weeks: forecastWeeks}
	all := int(math.Round(f.VisitorsPerDay * 7 * forecastWeeks))
	nB := all * share / 100
	if min(nB, all-nB) >= abtest.MinVisitors {
		if rate, ok := abtest.Detectable(f.Rate, all-nB, nB); ok {
			f.Detectable = &rate
		}
	}
	return f
}
