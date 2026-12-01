//go:build ee

package ee

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/ee/licensing"
	"github.com/ittrail/sitebin.io/internal/ext"
)

// Enterprise licensing.
//
// Three rules, none of which may be softened:
//
//   - **It never refuses to start.** No key, an expired one and a malformed one
//     are all logged and surfaced in the account UI; none of them takes the
//     instance down and none of them touches serving.
//   - **Existing sites are never touched.** No interstitial, no banner injected
//     into a served page, no expiry brought forward. The restriction is on
//     CREATING; content updates keep working, because otherwise sliding renewal
//     stops and sites quietly lapse.
//   - **Unknown is not expired.** If the state cannot be determined, nothing is
//     restricted.
//
// Enforcement lives at exactly TWO places, and they enforce different things:
//
//   - the licence STATE (expired, or no licence and the trial elapsed) in
//     licenseGate, called only from AuthorizeCreate;
//   - the licence's ENTITLEMENTS in licenseAllowsAnotherDomain, called only
//     from CustomDomainsAllowed, where a domain is added.
//
// Neither is on the serving path, and neither runs on an update to an existing
// site. Do not add a third: new enforcement goes inside one of these two.

// initLicensing resolves the licence and starts collecting renewals. It
// returns no error on purpose — there is no licence problem that is worth
// failing a start over.
func (p *provider) initLicensing() {
	roots, err := licensing.TrustedRoots()
	if err != nil {
		// A build whose baked roots do not parse trusts nothing, which is the
		// unlicensed state — not a reason to refuse to run.
		slog.Error("license: the trusted roots baked into this build are unusable; no license can be verified", "err", err)
	}
	if len(roots) == 0 {
		// An ERROR, deliberately, and every start: this is the one warning an
		// operator gets before the trial ends and creation stops, and the
		// published image once walked into exactly this state because the
		// pipeline forgot the build argument.
		slog.Error("license: this build carries no trusted license roots, so NO license can ever verify; "+
			"the instance runs the 90-day trial and then stops creating sites. "+
			"Rebuild with --build-arg LICENSE_ROOTS=<root public key> (the release pipeline takes it from the LICENSE_ROOTS repository variable)",
			"trusted_roots", 0)
	}
	p.license = licensing.NewManager(p.host.DataDir(), roots, licensing.AppID, nil)
	// A cluster writer journals the licence files from the first one Load
	// writes (the trial marker) on.
	if mark := p.markUnit(units.NameLicense); mark != nil {
		p.license.OnChange(mark)
	}
	// In a cluster only the writer of the current epoch renews, and a writer
	// handing over asks the stack nothing. A single instance has no gate.
	if p.cluster != nil {
		p.license.SetGate(p.writer)
	}
	// A cluster id file that exists but is invalid is never regenerated; the
	// licence path then runs without an id (an unbound licence still works).
	clusterID, err := cluster.LoadOrCreateID(p.host.DataDir())
	if err != nil {
		slog.Error("license: the cluster id could not be loaded; license renewals go out without an installation id, so a license bound to this installation cannot verify",
			"path", filepath.Join(p.host.DataDir(), "cluster", "id"), "err", err)
		clusterID = ""
	}
	p.license.SetClusterID(clusterID)
	// SITEBIN_LICENSE_REFRESH shortens the daily collection interval. It is for
	// testing renewal-in-place, which is otherwise a day-long experiment, and
	// for an operator who wants a renewal picked up sooner.
	if raw := strings.TrimSpace(os.Getenv("SITEBIN_LICENSE_REFRESH")); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			p.license.SetRefresh(d)
			slog.Info("license: refresh interval overridden", "every", d)
		} else {
			slog.Warn("SITEBIN_LICENSE_REFRESH is not a positive duration; using the default", "value", raw)
		}
	}

	st := p.license.Load(os.Getenv("SITEBIN_LICENSE_KEY"))
	slog.Info("enterprise license", st.LogArgs()...)
	if errors.Is(st.Err, licensing.ErrOtherCluster) {
		// It did verify; it belongs to another installation. Saying "could not
		// be verified" would send the operator after a typo that is not there.
		slog.Warn("license: the license key is bound to another installation; treating this instance as unlicensed (NOT as expired). Its holder can move it to this installation in the account portal",
			"cluster_id", clusterID, "err", st.Err)
	} else if st.Err != nil {
		slog.Warn("license: the supplied license key could not be verified; treating this instance as unlicensed (NOT as expired)", "err", st.Err)
	}

	// Collection is asynchronous and optional: it exists so a RENEWED licence
	// reaches a running container, never as a precondition for starting.
	if f := p.licenseFetcher(clusterID); f != nil {
		p.license.Start(f)
	}
}

// licenseStatus is the licence state right now, or the unknown state when
// licensing has not been wired (a hand-built provider in a test). Unknown
// restricts nothing.
func (p *provider) licenseStatus() licensing.Status {
	if p.license == nil {
		return licensing.Status{State: licensing.StateUnknown}
	}
	return p.license.Status()
}

// licenseGate is the ONE place the licence is enforced. It refuses the
// creation of a new site or a new anonymous drop when the licence is expired,
// or when there is none and the trial has elapsed. It never refuses on an
// unknown state, and it is never consulted by anything but AuthorizeCreate.
func (p *provider) licenseGate() error {
	st := p.licenseStatus()
	if !st.Restricted {
		return nil
	}
	msg := "this Sitebin Enterprise instance cannot create new sites: its license has expired. Existing sites keep serving and can still be updated."
	if st.State == licensing.StateNone {
		msg = "this Sitebin Enterprise instance cannot create new sites: its 90-day trial has ended and no license key is installed. Existing sites keep serving and can still be updated."
	}
	return &ext.CreateError{Status: 402, Msg: msg}
}

// licenseAllowsAnotherDomain reports whether the instance may serve one more
// custom domain under its licence's entitlement.
//
// The entitlement is an INSTANCE-WIDE ceiling, not a per-site allowance: the
// website sells licence tiers that scale by custom-domain cap, and the customer
// self-hosts, so without this a Team licence holder edits one number in their
// own tiers.json and has Platform. The tier's per-site cap still applies on top
// — the licence can only ever reduce what the tier already permits.
//
// Two things it deliberately does not do:
//
//   - It never removes or breaks a domain already configured. It is consulted
//     when a domain is ADDED and nowhere else, so a licence that shrinks leaves
//     what is there serving and refuses only the next one.
//   - It never restricts on an unknown answer. No entitlement, no licence, or an
//     instance whose domains cannot be counted all mean "allowed".
func (p *provider) licenseAllowsAnotherDomain() error {
	st := p.licenseStatus()
	if st.Entitlements.MaxCustomDomains <= 0 {
		return nil // unlimited, which is also what "no licence" means
	}
	n, err := p.customDomainCount()
	if err != nil {
		// Counting failed: unknown, so nothing is refused. Enumerating sites is
		// how this is answered and one unreadable meta.json must not cost a
		// customer their domain.
		slog.Warn("license: could not count the instance's custom domains; allowing the domain", "err", err)
		return nil
	}
	if n < st.Entitlements.MaxCustomDomains {
		return nil
	}
	slog.Warn("license: refusing a custom domain; the license entitles this instance to fewer",
		"configured", n, "max_custom_domains", st.Entitlements.MaxCustomDomains)
	// The reason reaches the customer, because being told this is an
	// enterprise feature when you have paid for it is worse than a refusal.
	return fmt.Errorf("this instance's license covers %d custom domains and %d are configured; remove one or upgrade the license",
		st.Entitlements.MaxCustomDomains, n)
}

// customDomainCount totals the custom domains attached across the whole
// instance, anonymous sites included. It reads the domain index — one
// directory listing — rather than enumerating sites, because it runs on
// every domain add and a customer adding domains in a loop must not be able
// to make the instance walk every site's files each time.
func (p *provider) customDomainCount() (int, error) {
	if p.host == nil {
		return 0, fmt.Errorf("no host")
	}
	return p.host.Sites().CustomDomainCount()
}

// ---- collecting the licence from the stack ----

// licenseFetcher builds the stack collector, or nil when this instance has no
// stack to ask. SITEBIN_LICENSE_URL overrides the derived URL.
//
// The endpoint is POST <paygate>/api/v1/licenses/renew and it takes NO API
// key: the licence authenticates itself. That is the whole point — a customer
// running Sitebin Enterprise on their own hardware is not a registered app on
// our stack. They have no app id and no API key, and they must never be given
// the stack's admin key, which acts on every app there is. What they do have
// is the signed licence we issued them, which the stack can verify because it
// signed it.
//
// The first licence therefore never comes from here; it arrives by email. This
// path is for renewals, so that a customer whose subscription renewed is not
// locked out because nobody read the mail.
func (p *provider) licenseFetcher(clusterID string) licensing.Fetcher {
	if url := strings.TrimSpace(os.Getenv("SITEBIN_LICENSE_URL")); url != "" {
		return &stackLicenseFetcher{url: url, clusterID: clusterID}
	}
	if p.cfg.PayGate != nil {
		return &stackLicenseFetcher{
			url:       strings.TrimRight(p.cfg.PayGate.URL, "/") + "/api/v1/licenses/renew",
			clusterID: clusterID,
		}
	}
	return nil
}

type stackLicenseFetcher struct {
	url string
	// clusterID names this installation on the renewal; empty is omitted.
	clusterID string
	// client is nil in production (http.DefaultClient); tests inject one.
	client *http.Client
}

func (f *stackLicenseFetcher) Fetch(ctx context.Context, current string) (string, bool, error) {
	current = strings.TrimSpace(current)
	if current == "" {
		// Nothing to prove who we are with. Not an error: an instance that has
		// never been licensed simply has no renewal to collect.
		return "", false, nil
	}
	reqBody := map[string]string{"license": current}
	if f.clusterID != "" {
		reqBody["cluster_id"] = f.clusterID
	}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return "", false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.url, bytes.NewReader(body))
	if err != nil {
		return "", false, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	c := f.client
	if c == nil {
		c = http.DefaultClient
	}
	res, err := c.Do(req)
	if err != nil {
		return "", false, err
	}
	defer res.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(res.Body, 1<<16))
	switch {
	case res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusNoContent:
		// The stack has no licence for this instance. That is an answer, not a
		// failure — and it is emphatically not "expired".
		return "", false, nil
	case res.StatusCode == http.StatusConflict:
		var refusal struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(respBody, &refusal) == nil && refusal.Error == "LICENSE_BOUND" {
			return "", false, licensing.ErrBoundElsewhere
		}
		return "", false, fmt.Errorf("license endpoint returned %d: %s", res.StatusCode, strings.TrimSpace(string(respBody)))
	case res.StatusCode < 200 || res.StatusCode >= 300:
		return "", false, fmt.Errorf("license endpoint returned %d: %s", res.StatusCode, strings.TrimSpace(string(respBody)))
	}
	// The stack answers { "data": { "license": ... } }; the bare shape is
	// accepted too so a simpler issuer needs no envelope. Reading only the
	// top level meant every renewal parsed as "no licence" and was dropped in
	// silence -- the one outcome this whole path exists to prevent.
	type licenseBody struct {
		License string `json:"license"`
		Key     string `json:"key"`
	}
	var payload struct {
		licenseBody
		Data licenseBody `json:"data"`
	}
	if err := json.Unmarshal(respBody, &payload); err != nil {
		return "", false, fmt.Errorf("license endpoint returned unparseable JSON: %w", err)
	}
	key := payload.License
	if key == "" {
		key = payload.Key
	}
	if key == "" {
		key = payload.Data.License
	}
	if key == "" {
		key = payload.Data.Key
	}
	if strings.TrimSpace(key) == "" {
		// A 200 that carries no licence is a shape we do not understand, not
		// an answer. Saying so is what turns a silent no-op into a bug report.
		slog.Warn("license: the stack answered the renewal with no license key; keeping the current one",
			"url", f.url, "body", truncate(string(respBody), 300))
		return "", false, nil
	}
	return key, true, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// licenseNotice is the account-UI banner. It is empty for every state before
// expires_at, and it is rendered ONLY in the account dashboard — never into a
// served site, which is forbidden outright.
type licenseNotice struct {
	Text string
	// Severity picks the styling: "warn" while in grace, "err" once creation
	// is actually restricted.
	Severity string
}

func (p *provider) licenseNotice() *licenseNotice {
	st := p.licenseStatus()
	text := st.Notice()
	if text == "" {
		return nil
	}
	sev := "warn"
	if st.Restricted {
		sev = "err"
	}
	return &licenseNotice{Text: text, Severity: sev}
}
