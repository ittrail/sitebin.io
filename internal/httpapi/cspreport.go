package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ittrail/sitebin.io/internal/store"
)

const (
	// maxReportBody caps what the endpoint will read. Reports are small; a
	// large body is either a broken client or someone using the endpoint as a
	// write amplifier.
	maxReportBody = 8 << 10
	// reportFlush is how often aggregated violations reach disk. A hostile page
	// controls how often it reports, so writes must not be per-request.
	reportFlush = time.Minute
)

// cspAggregator batches violation reports per site. What matters for spotting
// abuse is the destination — "this site tried to reach api.emailjs.com" — not
// an exact count, so reports accumulate in memory and are flushed on a timer.
type cspAggregator struct {
	mu      sync.Mutex
	pending map[string]*cspPending // by view id
	flushAt time.Time
	now     func() time.Time
}

type cspPending struct {
	site    *store.Site
	count   int
	blocked []string
	// sources are the distinct reporting networks this window, bounded: a
	// reporter with many addresses gets counted many times up to the cap and
	// then not at all, which is the failure mode that costs nothing.
	sources map[string]struct{}
}

// cspBurst is how many reports one source may send in quick succession;
// cspPerHour the sustained rate. A page reports once per blocked fetch, so a
// real visitor produces a handful — a script produces thousands.
const (
	cspBurst      = 20
	cspPerHour    = 60
	maxCSPSources = 100
)

func newCSPAggregator() *cspAggregator {
	return &cspAggregator{pending: map[string]*cspPending{}, now: time.Now}
}

// add records one report from source and returns the batches that are due to
// be written. Flushing is driven by arriving reports rather than a goroutine:
// an instance with no abuse does no work, and a burst still writes at most
// once per window.
func (c *cspAggregator) add(site *store.Site, blockedURI, source string) []*cspPending {
	c.mu.Lock()
	defer c.mu.Unlock()

	p := c.pending[site.ViewID]
	if p == nil {
		p = &cspPending{site: site, sources: map[string]struct{}{}}
		c.pending[site.ViewID] = p
	}
	p.count++
	if source != "" && len(p.sources) < maxCSPSources {
		p.sources[source] = struct{}{}
	}
	if blockedURI != "" && len(p.blocked) < store.MaxBlockedURIs {
		seen := false
		for _, u := range p.blocked {
			if u == blockedURI {
				seen = true
				break
			}
		}
		if !seen {
			p.blocked = append(p.blocked, blockedURI)
		}
	}

	now := c.now()
	if c.flushAt.IsZero() {
		c.flushAt = now.Add(reportFlush)
		return nil
	}
	if now.Before(c.flushAt) {
		return nil
	}
	due := make([]*cspPending, 0, len(c.pending))
	for _, v := range c.pending {
		due = append(due, v)
	}
	c.pending = map[string]*cspPending{}
	c.flushAt = now.Add(reportFlush)
	return due
}

// cspReport is the subset of both report shapes we care about: the
// report-uri body ({"csp-report":{...}}), which every browser still sends,
// and the Reporting API array ([{"type":"csp-violation","body":{...}}]).
type cspReport struct {
	CSPReport struct {
		BlockedURI  string `json:"blocked-uri"`
		DocumentURI string `json:"document-uri"`
	} `json:"csp-report"`
}

type reportingAPIEntry struct {
	Type string `json:"type"`
	URL  string `json:"url"`
	Body struct {
		BlockedURL  string `json:"blockedURL"`
		BlockedURI  string `json:"blocked-uri"`
		DocumentURL string `json:"documentURL"`
		DocumentURI string `json:"document-uri"`
	} `json:"body"`
}

// handleCSPReport receives violation reports. It is public and unauthenticated
// by necessity — the browser sends it, with no credentials and no way to prove
// anything — so it does the minimum: resolve the site from the Host, extract the
// blocked destination, and hand it to the aggregator.
func (a *API) handleCSPReport(w http.ResponseWriter, r *http.Request) {
	source := store.AnonymizeIP(clientIP(r))
	if !a.cspLimiter.Allow(source) {
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	// Answer before any work: a report is fire-and-forget and the browser does
	// not read the response.
	defer w.WriteHeader(http.StatusNoContent)

	host := r.Header.Get("X-Forwarded-Host")
	if host == "" {
		host = r.Host
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxReportBody))
	if err != nil {
		return
	}
	blocked, doc := reportFields(body)
	// The report reaches the host's root whatever page sent it; on a host
	// whose paths serve different sites, the reporting page's path says
	// whose it is. A forged one gains nothing: the tripwire acts only on what
	// that site's own files reference.
	reqPath := "/"
	if u, err := url.Parse(doc); err == nil && strings.EqualFold(hostWithoutPort(u.Host), hostWithoutPort(host)) {
		reqPath = requestPath(u.RequestURI())
	}
	site, _, mount, err := a.siteByRequest(host, reqPath)
	if err != nil {
		return // a report about nothing we serve
	}
	for _, p := range a.csp.add(site, blocked, source) {
		a.st.RecordCSPViolation(p.site, p.count, p.blocked, len(p.sources))
	}
	// Counted first, whatever follows: the report is evidence either way.
	// Then the tripwire: a known exfiltration destination sends the site's
	// own files to verification (abuse.go).
	a.tripwire(r, site, mount, blocked, doc)
}

// reportFields pulls the blocked destination and the reporting page out of
// either report format, returning "" for what is missing — a report that
// only tells us a violation happened is still worth counting.
func reportFields(body []byte) (blocked, doc string) {
	var single cspReport
	if json.Unmarshal(body, &single) == nil && single.CSPReport.BlockedURI != "" {
		return single.CSPReport.BlockedURI, single.CSPReport.DocumentURI
	}
	var modern []reportingAPIEntry
	if json.Unmarshal(body, &modern) == nil {
		for _, e := range modern {
			doc := e.Body.DocumentURL
			if doc == "" {
				doc = e.Body.DocumentURI
			}
			if doc == "" {
				doc = e.URL
			}
			if e.Body.BlockedURL != "" {
				return e.Body.BlockedURL, doc
			}
			if e.Body.BlockedURI != "" {
				return e.Body.BlockedURI, doc
			}
		}
	}
	return "", ""
}
