package main

import (
	"fmt"
	"io"

	"github.com/ittrail/sitebin.io/internal/store"
)

// scanSites runs the abuse rules over sites already on disk (`sitebin scan`):
// the content that predates the scanner, or a site after a new rule. It
// reports only, writing nothing, unless lock is set; then it records the
// findings, holds exactly the sites an upload of the same content would have
// held and sets the visitors' warning where one would have — never on a
// trusted site. The CLI does not know who the operator
// is (no extension runs here); the operator's sites are on a trusted tier,
// and that exempts them.
func scanSites(st *store.Store, out io.Writer, key string, all, lock bool) error {
	var sites []*store.Site
	if all {
		var err error
		if sites, err = st.AllSites(); err != nil {
			return err
		}
	} else {
		site, err := findSite(st, key)
		if err != nil {
			return err
		}
		sites = []*store.Site{site}
	}
	if rs := st.AbuseRules(); rs != nil {
		fmt.Fprintf(out, "scanning %d site(s) with %d rules (built-in + %s if present)\n\n", len(sites), rs.Rules(), store.AbuseRulesFile)
	}
	hit, held, warned := 0, 0, 0
	for _, site := range sites {
		results, err := st.ScanSite(site)
		if err != nil {
			fmt.Fprintf(out, "%s  error: %v\n", site.ViewID, err)
			continue
		}
		if len(results) == 0 {
			continue
		}
		var ev store.ScanEvent
		if lock {
			ev, err = st.ApplyScan(site, results)
		} else {
			ev, err = st.Preview(site, results)
		}
		if err == nil && ev.Decision == "" {
			continue // only what would matter on an untrusted site
		}
		hit++
		trust := "untrusted"
		if st.Trusted(site) {
			trust = "trusted"
		}
		owner := site.Meta.OwnerAccountID
		if owner == "" {
			owner = "anonymous"
		}
		fmt.Fprintf(out, "%s  owner=%s  %s  mode=%s\n", site.ViewID, owner, trust, site.Meta.Mode)
		for _, r := range results {
			for _, h := range r.Hits {
				fmt.Fprintf(out, "    %-24s %-5s %s\n        %s\n", h.Rule, h.Severity, r.Path, h.Excerpt)
			}
		}
		if err != nil {
			fmt.Fprintf(out, "    error: %v\n", err)
			continue
		}
		verb := "would be"
		if lock {
			verb = "now"
		}
		switch {
		case ev.Held():
			held++
			fmt.Fprintf(out, "    => %s HELD (locked by the scanner)\n", verb)
		case ev.Decision == store.DecisionWarned:
			warned++
			fmt.Fprintf(out, "    => %s given the %s\n", verb, ev.Decision)
		default:
			fmt.Fprintf(out, "    => %s\n", ev.Decision)
		}
	}
	fmt.Fprintf(out, "\n%d site(s) scanned, %d with hits, ", len(sites), hit)
	if lock {
		fmt.Fprintf(out, "%d held, visitors of %d warned.\n", held, warned)
	} else {
		fmt.Fprintf(out, "%d would be held, %d would be warned about. ", held, warned)
		fmt.Fprintln(out, "Nothing was changed; run with --lock to record and hold.")
	}
	return nil
}
