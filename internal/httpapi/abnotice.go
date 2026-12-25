package httpapi

import (
	"github.com/ittrail/sitebin.io/internal/abtest"
	"github.com/ittrail/sitebin.io/internal/store"
)

// A test needs both its sites as they are, so both say that they are in one:
// in the settings document (the edit page, the API), in the warnings of the
// MCP tools, and to the extension, whose pages delete sites too.
//
// Version b says nothing about the site it is tested on. Whoever manages b
// alone would learn of a site that is none of theirs.

// abTestPart is a site's part in a running test.
type abTestPart struct {
	// Role is "a" on the site the test runs on, "b" on its other version.
	Role string `json:"role"`
	// State is "running" or "paused". Why it is paused is said by the test's
	// own route, on the site the test runs on.
	State string `json:"state"`
	// Ending is "b" while the take-over of version b's files is unfinished
	// (store.Test.Ending), in either state.
	Ending string `json:"ending,omitempty"`
}

const (
	partRunning = "running"
	partPaused  = "paused"
	partEnding  = "ending, " // of abWarnings, before the state: the take-over is unfinished
)

// testPart is the site's part in a running test, or nil. A site that runs a
// test is never another one's version at the same time.
func (a *API) testPart(site *store.Site) *abTestPart {
	if site.Meta.Test.Running() {
		return &abTestPart{Role: abtest.KeyA, State: a.testStateNow(site), Ending: site.Meta.Test.Ending}
	}
	return a.versionBPart(site)
}

// versionBPart is testPart for the other version alone.
func (a *API) versionBPart(site *store.Site) *abTestPart {
	if tested := a.testedAgainst(site); tested != nil {
		return &abTestPart{Role: abtest.KeyB, State: a.testStateNow(tested), Ending: tested.Meta.Test.Ending}
	}
	return nil
}

// testStateNow says whether the running test of the site is in effect.
func (a *API) testStateNow(site *store.Site) string {
	if _, why := a.testInEffect(site); why != "" {
		return partPaused
	}
	return partRunning
}

// testedAgainst is the site whose running test has this site as its other
// version, or nil. The hint on this site (store.Meta.TestOf) only says where
// to look: the tested site has to confirm it, and to have the same owner. A
// test of another owner's site is none of this one's business: whoever got the
// site with the hint on it learns nothing from it. A tested site that cannot be
// read confirms nothing, and is logged.
func (a *API) testedAgainst(site *store.Site) *store.Site {
	tested, err := a.st.RunningTestOf(site.ViewID, site.Meta.TestOf)
	if err != nil {
		a.testUnread(site.ViewID, site.Meta.TestOf, err)
	}
	if tested == nil || tested.Meta.OwnerAccountID != site.Meta.OwnerAccountID {
		return nil
	}
	return tested
}

// abWarnings tell an agent, by the site's role and the test's state, what a
// change to the site does to the test.
var abWarnings = map[string]map[string]string{
	abtest.KeyA: {
		partRunning: "An A/B test runs on this site: some of its visitors are shown version B, which is another site. " +
			"A change to a file that version B has too does not reach them, and it changes what the test compares.",
		partPaused: "The A/B test on this site is paused: nobody is shown version B for now. " +
			"A change here is part of what the test compares once it goes on.",
		partEnding + partRunning: "The A/B test on this site is being ended with version B, and that is not finished: version B's files may have taken the place of this site's own already, some or all of them. " +
			"Until it is, every visitor is shown version B from its own site, so a change to the files here does not reach them. " +
			"Finishing it copies version B's files again and replaces every file here.",
		partEnding + partPaused: "The A/B test on this site is being ended with version B, and that is not finished: version B's files may have taken the place of this site's own already, some or all of them. " +
			"The test is paused as well, so whoever can open this site gets the files that are on it now. " +
			"Finishing it copies version B's files again and replaces every file here, with any change made until then.",
	},
	abtest.KeyB: {
		partRunning: "This site is version B of a running A/B test: some visitors of another site are shown these files. " +
			"A change here reaches them at once, and it changes what the test compares.",
		partPaused: "This site is version B of an A/B test that is paused. " +
			"Once it goes on, some visitors of another site are shown these files.",
		partEnding + partRunning: "Another site is taking over this site's files as version B of its A/B test, and that is not finished. " +
			"Until it is, every visitor of that site is shown these files: a change here reaches them at once. " +
			"Finishing it copies the files as they are then. Without this site it cannot be finished.",
		partEnding + partPaused: "Another site is taking over this site's files as version B of its A/B test, and that is not finished. " +
			"The test is paused as well, so a change here reaches nobody there for now. " +
			"Finishing it copies the files as they are then. Without this site it cannot be finished.",
	},
}

// testWarnings is the site's part in a test as a list to append to the
// warnings of a tool result, or nil.
func (a *API) testWarnings(site *store.Site) []string {
	if part := a.testPart(site); part != nil {
		state := part.State
		if part.Ending != "" {
			state = partEnding + state
		}
		return []string{abWarnings[part.Role][state]}
	}
	return nil
}
