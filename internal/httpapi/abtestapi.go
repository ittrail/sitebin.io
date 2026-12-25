package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/ittrail/sitebin.io/internal/abtest"
	"github.com/ittrail/sitebin.io/internal/analytics"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/provenance"
	"github.com/ittrail/sitebin.io/internal/store"
)

// The routes of a test: GET and POST /api/sites/{editID}/test, .../test/end
// and .../test/candidates, all on the tested site.
//
// Who may do what:
//
//   - Reading the test and ending it with the site itself: whoever manages the
//     site, as for every route of it.
//   - Starting one, and ending it with the other version: whoever manages both
//     sites (managesOther).
//   - What the other site is, its name, its edit id and its address, is told
//     to whoever manages that one as well, and to nobody else. The same holds
//     the other way round, on the other site's page. The edit password proves
//     that only in the request that carries it, so a later read without an
//     account does not name the other site.

// maxTestBody bounds the JSON body of a test's routes.
const maxTestBody = 16 << 10

// testBusyRetry is the Retry-After, in seconds, while a site is written to.
const testBusyRetry = 30

type abVersion struct {
	Key   string `json:"key"`
	Share int    `json:"share"`
	// The counts are absent when the statistics cannot be read right now.
	Visits    *int     `json:"visits,omitempty"`
	Visitors  *int     `json:"visitors,omitempty"`
	Converted *int     `json:"converted,omitempty"`
	Rate      *float64 `json:"rate,omitempty"`
	// Of version b, while the test runs: Gone when its site is deleted or has
	// another owner than the tested one, so that nothing can be copied from it;
	// ViewPassword when its visitors are asked for one.
	Gone         bool `json:"gone,omitempty"`
	ViewPassword bool `json:"view_password,omitempty"`
	*abSite
}

// abSite names a site of a test to somebody who manages it.
type abSite struct {
	Name   string `json:"name"`
	EditID string `json:"edit_id"`
	URL    string `json:"url"`
}

type abResult struct {
	Verdict string `json:"verdict"`
	// Absent when there is too little to compare: a 0 would read as "no
	// difference".
	Difference *float64 `json:"difference,omitempty"`
	Low        *float64 `json:"low,omitempty"`
	High       *float64 `json:"high,omitempty"`
}

type abChange struct {
	Key string    `json:"key"`
	At  time.Time `json:"at"`
}

type abTestState struct {
	ID          string              `json:"id"`
	State       string              `json:"state"` // running | paused | ended
	PausedBy    string              `json:"paused_by"`
	PausedText  string              `json:"paused_text,omitempty"`
	Outcome     string              `json:"outcome"`
	Ending      string              `json:"ending"` // "b": see store.Test.Ending, also for an ended test
	StartedAt   time.Time           `json:"started_at"`
	EndedAt     *time.Time          `json:"ended_at"`
	CountedFrom string              `json:"counted_from"`
	Goal        store.AnalyticsGoal `json:"goal"`
	Versions    []abVersion         `json:"versions"`
	Result      *abResult           `json:"result"` // null when the statistics cannot be read
	Changed     []abChange          `json:"changed"`
}

type abPartOf struct {
	Running bool    `json:"running"`
	Name    *string `json:"name,omitempty"`
	EditID  *string `json:"edit_id,omitempty"`
}

type abTestBody struct {
	Available  bool                  `json:"available"`
	Reason     string                `json:"reason"`
	Text       string                `json:"text,omitempty"`
	UpgradeURL string                `json:"upgrade_url"`
	Test       *abTestState          `json:"test"`
	Goals      []store.AnalyticsGoal `json:"goals"`
	PartOf     *abPartOf             `json:"part_of"`
	Warnings   []abNotice            `json:"warnings,omitzero"` // a start's, and an end's that has any
}

func (a *API) getTest(w http.ResponseWriter, r *http.Request, site *store.Site) {
	writeJSON(w, 200, a.testBody(r, site, false))
}

// testBody is the site's test as the caller may see it. proven says that this
// request has shown that the caller manages the other site.
func (a *API) testBody(r *http.Request, site *store.Site, proven bool) abTestBody {
	now := time.Now()
	out := abTestBody{Goals: []store.AnalyticsGoal{}, PartOf: a.partOf(r, site), Test: a.testState(r, site, proven, now)}
	if s := site.Meta.Analytics; s != nil && len(s.Goals) > 0 {
		out.Goals = s.Goals
	}
	if why := a.siteRefusals(site, now); len(why) > 0 {
		out.Reason, out.Text = why[0].Code, why[0].Text
	}
	out.Available = out.Reason == ""
	if out.Reason == string(abPlan) {
		out.UpgradeURL = a.apiAccountHint()
	}
	return out
}

func (a *API) testState(r *http.Request, site *store.Site, proven bool, now time.Time) *abTestState {
	test := site.Meta.Test
	if test == nil {
		return nil
	}
	other, _ := test.Other()
	from, to := a.countedRange(site, test, now)
	out := &abTestState{
		ID: test.ID, State: "running", Outcome: test.Outcome, Ending: test.Ending, StartedAt: test.StartedAt, EndedAt: test.EndedAt,
		CountedFrom: analytics.LocalDate(from, a.analyticsTZ(site)), Goal: test.Goal,
		Versions: []abVersion{{Key: abtest.KeyA, Share: 100 - other.Share}, {Key: abtest.KeyB, Share: other.Share}},
	}
	if !test.Running() {
		out.State = "ended"
	} else if _, why, others := a.testPause(site); why != "" {
		n := obstacle(a.pauseCode(site, why), others)
		out.State, out.PausedBy, out.PausedText = "paused", n.Code, n.Text
		if endingWithB(site) {
			out.PausedText += mixMeanwhile
		}
	}

	b, err := there(a.st.ByViewID(other.Site))
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			a.testUnread(site.ViewID, other.Site, err)
		}
		b = nil
	}
	if test.Running() {
		v := &out.Versions[1]
		v.Gone = errors.Is(err, store.ErrNotFound) || b != nil && b.Meta.OwnerAccountID != site.Meta.OwnerAccountID
		v.ViewPassword = b != nil && !v.Gone && b.Meta.ViewPasswordProtected
	}
	if b != nil && (proven || a.standsOn(r, b)) {
		out.Versions[1].abSite = &abSite{Name: b.Meta.Name, EditID: b.EditID, URL: a.primaryURL(b)}
	}
	out.Changed = a.changedDuring(site, b, test)

	var counts [2]versionCount
	for i := range counts {
		v := &out.Versions[i]
		if counts[i], err = a.countVersion(r.Context(), site, test, v.Key, from, to); err != nil {
			if r.Context().Err() == nil {
				a.log.Error("test: a site's statistics cannot be read", "id", site.ViewID, "err", err)
			}
			out.Versions[0] = abVersion{Key: abtest.KeyA, Share: out.Versions[0].Share}
			return out
		}
		c, rate := counts[i], counts[i].rate()
		v.Visits, v.Visitors, v.Converted, v.Rate = &c.visits, &c.visitors, &c.converted, &rate
	}
	cmp := abtest.Compare(counts[0].forCompare(), counts[1].forCompare())
	out.Result = &abResult{Verdict: cmp.Verdict}
	if cmp.Enough {
		out.Result.Difference, out.Result.Low, out.Result.High = &cmp.Diff, &cmp.Low, &cmp.High
	}
	return out
}

// partOf is the running test the site is the other version of, or nil.
func (a *API) partOf(r *http.Request, site *store.Site) *abPartOf {
	tested := a.testedAgainst(site)
	if tested == nil {
		return nil
	}
	out := &abPartOf{Running: true}
	if a.standsOn(r, tested) {
		out.Name, out.EditID = &tested.Meta.Name, &tested.EditID
	}
	return out
}

// standsOn reports whether the caller's account manages the site other, which
// is not the one the gate asked about. A plan that cannot be asked is a no.
func (a *API) standsOn(r *http.Request, other *store.Site) bool {
	st, err := a.accountStanding(other, a.actorOf(r).account)
	return err == nil && st != standNone
}

// managesOther answers as what the caller manages b, the other site of a
// test, or why they may not use it: the account the gate let in has to manage
// it too, and whoever came with the edit password has to give b's as well. An
// account does not get by with b's password. A site that does not exist (nil)
// is answered like one the caller does not manage.
func (a *API) managesOther(r *http.Request, b *store.Site, password string) (actor, error) {
	act := a.actorOf(r)
	if act.account != "" {
		if b != nil {
			st, err := a.accountStanding(b, act.account)
			if err != nil {
				return actor{}, err
			}
			if st != standNone {
				return actor{account: act.account, role: st.role()}, nil
			}
		}
		return actor{}, &apiError{403, "A test needs two sites you manage, and your account does not manage the other one."}
	}
	if b != nil && password != "" {
		switch a.verifyEdit(r, b, password) {
		case verifyOK:
			return actor{role: rolePassword}, nil
		case verifyThrottled:
			return actor{}, &apiError{429, "too many password attempts, slow down"}
		}
	}
	return actor{}, &apiError{403, "Enter the edit password of the other site as well: a test needs two sites you manage."}
}

// ---- counting ----

type versionCount struct{ visits, visitors, converted int }

func (c versionCount) rate() float64 {
	if c.visitors == 0 {
		return 0
	}
	return float64(c.converted) / float64(c.visitors)
}

func (c versionCount) forCompare() abtest.Count {
	return abtest.Count{Visitors: c.visitors, Converted: c.converted}
}

// countedRange is the time a test's results are counted over: from its start,
// or the first day the instance still keeps, to its end or now. It is empty
// (from is not before to) for a test that ended before that day.
func (a *API) countedRange(site *store.Site, test *store.Test, now time.Time) (from, to time.Time) {
	loc := a.analyticsTZ(site)
	from, to = test.StartedAt, now
	if test.EndedAt != nil {
		to = *test.EndedAt
	}
	if first, err := time.ParseInLocation(time.DateOnly, analytics.RetentionStart(now, loc, a.cfg.AnalyticsRetentionDays), loc); err == nil && from.Before(first) {
		from = first
	}
	return from, to
}

// countVersion counts the visitors of one version of the test.
func (a *API) countVersion(ctx context.Context, site *store.Site, test *store.Test, key string, from, to time.Time) (versionCount, error) {
	if !from.Before(to) {
		return versionCount{}, nil
	}
	return a.count(ctx, site, test.Goal, analytics.Query{From: from, To: to, Loc: a.analyticsTZ(site),
		Filters: []analytics.Filter{{Dim: "variant", Value: abtest.Stamp(test.ID, key)}}})
}

// count counts the visits and visitors of q, and those of the visitors who
// reached the goal, until ctx ends.
func (a *API) count(ctx context.Context, site *store.Site, goal store.AnalyticsGoal, q analytics.Query) (versionCount, error) {
	n, err := a.engine.CountGoal(ctx, site.Dir(), q, goal)
	return versionCount{n.Visits, n.Visitors, n.Converted}, err
}

// changesFiles are the changes that make a version another one than the test
// has measured so far.
var changesFiles = map[string]bool{
	provenance.ActionUpload: true, provenance.ActionReplace: true, provenance.ActionDeleteFile: true, provenance.ActionMove: true,
	provenance.ActionCopy: true, provenance.ActionMkdir: true, provenance.ActionRestore: true,
}

// changedDuring names the versions whose files changed during the test, each
// with the last time. The other site's changes are its owner's to know, so
// once it belongs to somebody else they are left out; so is a log that cannot
// be read.
func (a *API) changedDuring(site, b *store.Site, test *store.Test) []abChange {
	out := []abChange{}
	sites := []*store.Site{site}
	if b != nil && b.Meta.OwnerAccountID == site.Meta.OwnerAccountID {
		sites = append(sites, b)
	}
	for i, s := range sites {
		entries, err := a.st.Provenance(s)
		if err != nil {
			a.log.Warn("test: a site's log cannot be read", "id", s.ViewID, "err", err)
			continue
		}
		var last time.Time
		for _, e := range entries {
			if !changesFiles[e.Action] {
				continue
			}
			at := e.Latest()
			if test.EndedAt != nil && at.After(*test.EndedAt) {
				at = e.Time // several changes in one line: the first may still count
				if at.After(*test.EndedAt) {
					continue
				}
			}
			if at.After(test.StartedAt) && at.After(last) {
				last = at
			}
		}
		if !last.IsZero() {
			out = append(out, abChange{Key: []string{abtest.KeyA, abtest.KeyB}[i], At: last})
		}
	}
	return out
}

// ---- starting and ending ----

// startTest starts a test of the site against another one, or with "check"
// answers what a start would say and writes nothing. A start that is refused
// answers 409 with every reason; a warning never refuses one.
func (a *API) startTest(w http.ResponseWriter, r *http.Request, site *store.Site) {
	var in struct {
		Site     string              `json:"site"`
		Password string              `json:"password"`
		Goal     store.AnalyticsGoal `json:"goal"`
		Share    *int                `json:"share"` // nil: half
		Check    bool                `json:"check"`
	}
	if !strictBody(w, r, "a test's settings are", maxTestBody, &in) {
		return
	}
	noteOf(r).skip = in.Check
	b, err := there(a.st.ByEditID(in.Site))
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		respondErr(w, err)
		return
	}
	if err != nil {
		b = nil
	}
	onOther, err := a.managesOther(r, b, in.Password)
	if err != nil {
		respondErr(w, err)
		return
	}
	share := 50
	if in.Share != nil {
		share = *in.Share
	}
	now, goal := time.Now(), goalToMeasure(site, in.Goal)
	refusals, warnings, forecast := a.startRefusals(site, b, goal, share, now), []abNotice{}, (*abForecast)(nil)
	if len(refusals) == 0 {
		if warnings, forecast, err = a.readBeforeStart(r, site, b, *goal, share, now, in.Check); err != nil {
			testError(w, err)
			return
		}
	}
	if in.Check {
		out := struct {
			OK       bool        `json:"ok"`
			Refusals []abNotice  `json:"refusals"`
			Warnings []abNotice  `json:"warnings"`
			Forecast *abForecast `json:"forecast"`
		}{len(refusals) == 0, refusals, warnings, forecast}
		writeJSON(w, 200, out)
		return
	}
	if len(refusals) > 0 {
		refuseTest(w, refusals)
		return
	}
	noteOf(r).detail = strconv.Itoa(share) + " % for version B, goal " + goal.Name
	if err := a.st.StartTest(site, b, store.Test{ID: abtest.NewID(), Goal: *goal,
		Versions: []store.TestVersion{{Key: abtest.KeyB, Site: b.ViewID, Share: share}}},
		stillStarts(site, a.actorOf(r), b, onOther)); err != nil {
		testError(w, err)
		return
	}
	a.answerTest(w, r, site, true, warnings)
}

// refuseTest answers a start or an end with everything that stands against it.
func refuseTest(w http.ResponseWriter, refusals []abNotice) {
	writeJSON(w, 409, map[string]any{"error": refusals[0].Text, "refusals": refusals})
}

// stillStarts is the check a start makes of each of the two sites under its
// lock: that the caller, act on the site and onOther on b, still manages it.
// The request's body and the check of the files take time, the body as much of
// it as the caller likes. That the owners are the same StartTest asks itself.
func stillStarts(site *store.Site, act actor, b *store.Site, onOther actor) func(string, *store.Meta) error {
	was, wasOther, other := site.Meta, b.Meta, b.ViewID
	return func(viewID string, m *store.Meta) error {
		before, who, which := was, act, "this site"
		if viewID == other {
			before, who, which = wasOther, onOther, "the other site"
		}
		if _, holds := standingNow(before, *m, who); !holds {
			return &apiError{409, "You no longer manage " + which + ", so no test was started."}
		}
		return nil
	}
}

// goalToMeasure is the goal the site has saved under g's id, nil when it has
// none, or g as it is when it names no id.
func goalToMeasure(site *store.Site, g store.AnalyticsGoal) *store.AnalyticsGoal {
	if g.ID == "" {
		return &g
	}
	if s := site.Meta.Analytics; s != nil {
		for _, saved := range s.Goals {
			if saved.ID == g.ID {
				return &saved
			}
		}
	}
	return nil
}

// answerTest answers the test after a change of it, proven as in testBody.
func (a *API) answerTest(w http.ResponseWriter, r *http.Request, site *store.Site, proven bool, warnings []abNotice) {
	fresh, err := a.st.ByViewID(site.ViewID)
	if err != nil {
		respondErr(w, err)
		return
	}
	out := a.testBody(r, fresh, proven)
	out.Warnings = warnings
	writeJSON(w, 200, out)
}

// endTest ends the site's running test: with the site itself ("a"), or with
// the other version, whose files then replace the site's ("b").
func (a *API) endTest(w http.ResponseWriter, r *http.Request, site *store.Site) {
	var in struct {
		Use      string `json:"use"`
		Password string `json:"password"`
		// MakePublic says that whoever ends the test with version b knows that
		// its files lose their view password (wouldPublish).
		MakePublic bool `json:"make_public"`
	}
	if !strictBody(w, r, "the end of a test is", maxTestBody, &in) {
		return
	}
	if in.Use != abtest.KeyA && in.Use != abtest.KeyB {
		writeJSON(w, 422, map[string]string{"error": `use is the version to keep, "a" or "b"`, "field": "use"})
		return
	}
	if !site.Meta.Test.Running() {
		testError(w, store.ErrTestChanged)
		return
	}
	test := *site.Meta.Test
	noteOf(r).detail = in.Use
	var warnings []abNotice
	var err error
	if in.Use == abtest.KeyA {
		err = a.st.EndTest(site, test.ID, abtest.KeyA, a.stillEnds(site.Meta, a.actorOf(r)))
	} else {
		warnings, err = a.endWithOther(r.Context(), r, site, test, in.Password, in.MakePublic)
	}
	if err != nil {
		testError(w, err)
		return
	}
	a.answerTest(w, r, site, false, warnings)
}

func (a *API) endWithOther(ctx context.Context, r *http.Request, site *store.Site, test store.Test, password string, makePublic bool) ([]abNotice, error) {
	other, _ := test.Other()
	b, err := there(a.st.ByViewID(other.Site))
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	if err != nil {
		b = nil
	}
	if test.Ending != "" {
		if lost, err := a.otherIsLost(r, site, b); err != nil {
			return nil, err
		} else if lost {
			return a.endAsItIs(r, site, test)
		}
	}
	if b == nil {
		return nil, &apiError{409, "The other site was deleted, so its files cannot replace this site's. End the test with version A."}
	}
	onOther, err := a.managesOther(r, b, password)
	if err != nil {
		return nil, err
	}
	return a.takeOverVersion(ctx, r, site, b, onOther, test, makePublic)
}

// otherIsLost reports whether nothing more can come from the other site of a
// test: b is deleted (nil), belongs to another owner than the site, or is not
// managed by the caller's account any more. Without an account the caller has
// b's password or has not, and is asked for it (managesOther).
func (a *API) otherIsLost(r *http.Request, site, b *store.Site) (bool, error) {
	if b == nil || b.Meta.OwnerAccountID != site.Meta.OwnerAccountID {
		return true, nil
	}
	account := a.actorOf(r).account
	if account == "" {
		return false, nil
	}
	st, err := a.accountStanding(b, account)
	return err == nil && st == standNone, err
}

// endAsItIs ends a test whose take-over broke off (store.Test.Ending) and
// cannot be finished: with version B, and with the files that are on the site.
// The answer says that some may be missing.
func (a *API) endAsItIs(r *http.Request, site *store.Site, test store.Test) ([]abNotice, error) {
	still := a.stillEnds(site.Meta, a.actorOf(r))
	if err := a.st.EndTest(site, test.ID, abtest.KeyB, func(m *store.Meta) error {
		if err := still(m); err != nil {
			return err
		}
		if m.Test.Ending == "" {
			return &apiError{409, "This site has got files of its own again just now, so the test was not ended. Look at it, then end the test."}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	noteOf(r).detail = provenance.DetailEndedAsItIs
	text := "Version B's site is gone or no longer yours, so nothing more could be copied from it. The test ended with the files that are on this site now. " +
		"Look at the site: version B's files may be missing, some or all of them, and the settings for a single-page app, the not-found page and caching are still this site's own."
	if a.snap != nil {
		text += " Earlier versions of this site are in the Backups tab."
	}
	return []abNotice{{abUnfinished, text}}, nil
}

// stillEnds is the check an end makes under the site lock: the operator has
// not locked the site since the gate let the caller in, it has the same
// owner, and the caller still manages it.
func (a *API) stillEnds(was store.Meta, act actor) func(*store.Meta) error {
	return func(m *store.Meta) error {
		if m.IsLocked() {
			return store.ErrLocked
		}
		if sameOwner, holds := standingNow(was, *m, act); !sameOwner || !holds {
			return &apiError{409, "You no longer manage this site, so its test was not ended."}
		}
		return nil
	}
}

// testError answers a start or an end that was refused. What a start is
// refused for on the other site reads as it does before a start: the answer to
// a request about this site must not sound as if this one were locked or gone.
func testError(w http.ResponseWriter, err error) {
	var later *tryLater
	var public *wouldPublish
	switch other := errors.Is(err, store.ErrOtherSite); {
	case errors.As(err, &public):
		refuseTest(w, []abNotice{{abMakePublic, public.text}})
	case errors.As(err, &later):
		w.Header().Set("Retry-After", strconv.Itoa(testBusyRetry))
		writeError(w, 409, later.text)
	case other && errors.Is(err, store.ErrLocked):
		refuseTest(w, []abNotice{obstacle(string(abLocked), true)})
	case other && errors.Is(err, store.ErrNotFound):
		refuseTest(w, []abNotice{obstacle(string(abMissing), true)})
	case errors.Is(err, errCheckBusy):
		w.Header().Set("Retry-After", strconv.Itoa(checkRetry))
		writeError(w, 409, "Another check before a test is still running. Nothing was started. Try again in a moment.")
	case errors.Is(err, store.ErrTestBusy):
		w.Header().Set("Retry-After", strconv.Itoa(testBusyRetry))
		writeError(w, 409, "One of the two sites is being changed right now, for example by an upload. Nothing was started or ended. Try again in a moment.")
	case errors.Is(err, store.ErrTestChanged):
		writeError(w, 409, "This site has no running test. It may have been ended just now.")
	case errors.Is(err, store.ErrTestEnding):
		writeError(w, 409, "This test is ending with version B already, so version A cannot be kept any more: version B's files may have taken the place of this site's own, some or all of them. "+
			"End the test with version B to finish, or"+replaceAll+" first.")
	case errors.Is(err, store.ErrTestRunning):
		writeError(w, 409, "One of the two sites has just been put in another test. Nothing was started.")
	case errors.Is(err, store.ErrNotOwner):
		writeError(w, 409, "One of the two sites has just changed hands. Nothing was started.")
	default:
		respondErr(w, err)
	}
}

// ---- candidates ----

type abCandidate struct {
	EditID string `json:"edit_id"`
	Name   string `json:"name"`
	URL    string `json:"url"`
	OK     bool   `json:"ok"`
	Reason string `json:"reason"`
	Text   string `json:"text,omitempty"`
}

// testCandidates lists the sites the caller's account could test the site
// against: those it manages that belong to the site's owner. One that cannot
// take part right now is listed with the first reason. Without an account
// there is no such list, and the other site is named by its edit id.
func (a *API) testCandidates(w http.ResponseWriter, r *http.Request, site *store.Site) {
	out := []abCandidate{}
	account, now := a.actorOf(r).account, time.Now()
	var ids []string
	if p, ok := ext.Get(); ok && account != "" {
		if ids, ok = p.AccountSiteIDs(account); !ok {
			writeError(w, 503, "Your sites cannot be listed right now. Try again in a minute.")
			return
		}
		if sa, ok := sharingProvider(); ok {
			ids = append(ids[:len(ids):len(ids)], sa.SharedSiteIDs(account)...)
		}
	}
	seen, plans := map[string]bool{site.ViewID: true}, planCache{}
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		b, err := there(a.st.ByViewID(id))
		if err != nil || b.Meta.OwnerAccountID != site.Meta.OwnerAccountID {
			continue // a stale row of the account's list, or a site no test could take
		}
		if st, _ := a.standingWith(b, account, plans); st == standNone {
			continue
		}
		c := abCandidate{EditID: b.EditID, Name: b.Meta.Name, URL: a.primaryURL(b), OK: true}
		if why := a.otherRefusals(b, site.Meta.OwnerAccountID, now); len(why) > 0 {
			c.OK, c.Reason, c.Text = false, why[0].Code, why[0].Text
		}
		out = append(out, c)
	}
	writeJSON(w, 200, map[string]any{"sites": out})
}
