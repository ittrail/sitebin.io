package httpapi

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ittrail/sitebin.io/internal/config"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/forms"
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/termtext"
)

// Abuse detection, the HTTP half: the guard's decisions become lock side
// effects and operator mail, CSP reports become the tripwire, abuse reports
// become mail. The rules and the policy are internal/abuse and
// internal/store/guard.go.

// msgHeldCreate answers a creation the abuse guard held. The site exists,
// locked, as evidence; its caller gets neither its address nor its password.
const msgHeldCreate = "this upload matched the instance's abuse rules: the site was created locked and is held for review by the operator, and it is not served"

// onScan is the store's scan hook: every guard decision, with the site lock
// held. A hold ends what the site's lock ends — cached passwords, upload
// tokens, a running container — and every decision but a reviewed one or one
// about the operator's own site is mailed to the operator (aggregated,
// asynchronously).
func (a *API) onScan(ev store.ScanEvent) {
	if ev.Held() {
		if site, err := a.st.ByViewID(ev.ViewID); err == nil {
			a.lockChanged(site)
		}
	}
	if ev.Decision == store.DecisionReviewed {
		return
	}
	if !ev.Held() && a.st.OperatorOwns(ev.Owner) {
		// The operator is who the alerts go to: mailing them about their own
		// upload — the hosted instance's docs quote the very indicators the
		// rules match — is noise. The finding stays on the site's register
		// row, and the guard's decision is logged either way.
		return
	}
	al := a.scanAlert(ev)
	switch {
	case ev.Held():
		// A hold is rare (a site is held once) and is the alert the rest
		// exist for: no window or cap may delay it.
		al.priority = true
	case ev.Decision == store.DecisionUnverified:
		// Anyone can send a report naming any site; one that the site's
		// files do not bear out goes to the digest and spends no one's
		// budget, so forged reports cannot push real alerts back an hour.
		al.digestOnly = true
	case ev.Decision == store.DecisionWarned:
		// Its visitors are warned already, and most such pages are harmless:
		// for the operator to look at, not to be woken by.
		al.digestOnly = true
	}
	a.alerts.notify(al)
}

// scanAlert turns a guard decision into an alert.
func (a *API) scanAlert(ev store.ScanEvent) alertEvent {
	var rules []string
	for _, f := range ev.Findings {
		if !containsStr(rules, f.Rule) {
			rules = append(rules, f.Rule)
		}
	}
	what := strings.Join(rules, ", ")
	var subject, lede string
	switch {
	case ev.Source == store.FindingCSP && ev.Decision == store.DecisionUnverified:
		subject = "CSP report, not verified: " + ev.ViewID
		lede = "A CSP report says this site tried to reach a known exfiltration destination, but none of its files reference it. Nothing was recorded on the site; a forged report looks like this."
		if ev.Unread != "" {
			lede = "A CSP report says this site tried to reach a known exfiltration destination. None of the files that could be read reference it, but the site could not be read completely. Nothing was recorded on the site; have a look at it yourself."
		}
	case ev.Source == store.FindingCSP && ev.Held():
		subject = "Site held by the CSP tripwire: " + ev.ViewID + " (" + what + ")"
		lede = "A CSP report named a known exfiltration destination, the site's own files reference it, and the site is now locked and held for review."
	case ev.Source == store.FindingCSP:
		subject = "CSP tripwire: " + ev.ViewID + " (" + what + ")"
		lede = "A CSP report named a known exfiltration destination and the site's own files reference it. The site was not locked (" + ev.Decision + ")."
	case ev.Held():
		subject = "Site held: " + ev.ViewID + " (" + what + ")"
		lede = "An upload matched a blocking abuse rule. The site was locked before the file became visible and is held for review."
	case ev.Decision == store.DecisionWarned:
		subject = "Asks for a password: " + ev.ViewID + " (" + what + ")"
		lede = "A page of an untrusted site asks for a password. Visitors now see a warning page first; the site was not locked."
	default:
		subject = "Flagged: " + ev.ViewID + " (" + what + ")"
		lede = "Content matched an abuse rule. The site was not locked (" + ev.Decision + ")."
	}
	var b strings.Builder
	b.WriteString(lede + "\n\n")
	a.siteLines(&b, ev.ViewID)
	fmt.Fprintf(&b, "Decision:  %s\n", ev.Decision)
	fmt.Fprintf(&b, "Source:    %s\n", map[string]string{store.FindingUpload: "an upload", store.FindingCSP: "a CSP report", store.FindingScan: "sitebin scan"}[ev.Source])
	if ev.Blocked != "" {
		fmt.Fprintf(&b, "Blocked:   %s\n", defang(ev.Blocked))
	}
	if ev.Unread != "" {
		fmt.Fprintf(&b, "Not read:  %q\n", defang(ev.Unread)) // quoted: an app chose the name in it
	}
	if len(ev.Findings) > 0 {
		b.WriteString("\nFindings:\n")
		for _, f := range ev.Findings {
			fmt.Fprintf(&b, "  - %s (%s) in %s\n", f.Rule, f.Severity, defang(f.Path))
			if f.Excerpt != "" {
				fmt.Fprintf(&b, "      %s\n", defang(f.Excerpt))
			}
		}
	} else if len(ev.Paths) > 0 {
		fmt.Fprintf(&b, "Files:     %s\n", defang(strings.Join(ev.Paths, ", ")))
	}
	a.registerLines(&b, ev.ViewID)
	if ev.Held() {
		b.WriteString("\nA lock keeps the site as evidence. Unlocking it (register or `sitebin unlock`) marks this content as reviewed: the same bytes are not held again.\n")
		if r := a.st.LockRetention(); r > 0 {
			fmt.Fprintf(&b, "The cleanup sweep purges it %d days after the lock unless you place an evidence hold (register, or `sitebin hold %s`) while a case is open.\n", retentionDays(r), ev.ViewID)
		}
	}
	line := fmt.Sprintf("%s  %s  %s  %s", ev.ViewID, ev.Decision, what, defang(strings.Join(ev.Paths, ",")))
	if ev.Blocked != "" {
		line += "  blocked " + defang(ev.Blocked)
	}
	if ev.Unread != "" {
		line += "  (the site could not be read completely)"
	}
	return alertEvent{key: ev.ViewID, subject: subject, body: b.String(), line: line}
}

// reportAlert turns a stored abuse report into an alert.
func (a *API) reportAlert(rep store.Report) alertEvent {
	var b strings.Builder
	via := "the API"
	if rep.Via == store.ReportViaPage {
		via = "the report page"
	}
	fmt.Fprintf(&b, "An abuse report was filed through %s.\n\n", via)
	// Everything the reporter typed is defanged: the report may name a
	// phishing URL, and an API reason is free text.
	reason, target := defang(termtext.Line(rep.Reason)), defang(termtext.Line(rep.Target))
	fmt.Fprintf(&b, "Target:    %s\n", target)
	fmt.Fprintf(&b, "Reason:    %s\n", reason)
	contact := rep.Contact
	if contact == "" {
		contact = "none given"
	}
	fmt.Fprintf(&b, "Contact:   %s\n", contact) // validated as an address: the operator's way back
	fmt.Fprintf(&b, "From:      %s\n", rep.Source)
	if strings.TrimSpace(rep.Details) != "" {
		b.WriteString("Details:\n")
		for _, l := range strings.Split(strings.ReplaceAll(rep.Details, "\r\n", "\n"), "\n") {
			fmt.Fprintf(&b, "    %s\n", defang(l))
		}
	}
	b.WriteString("\n")
	key := "report:" + strings.ToLower(rep.Target)
	subject := "Report: " + reason
	if rep.ViewID != "" {
		a.siteLines(&b, rep.ViewID)
		key = rep.ViewID
		subject += " - " + rep.ViewID
	} else {
		b.WriteString("Site:      not resolved to a site on this instance\n")
	}
	a.registerLines(&b, rep.ViewID)
	if a.registerURL() != "" {
		fmt.Fprintf(&b, "Reports:   %s/account/admin/reports\n", a.baseURL())
	}
	line := fmt.Sprintf("report  %s  %s  %s", reason, target, rep.ViewID)
	return alertEvent{key: key, subject: subject, body: b.String(), line: line}
}

// reportsRefusedAlert tells the operator that reports are not being taken: a
// site may be reported right now and not show up in the register.
func (a *API) reportsRefusedAlert(rep store.Report) alertEvent {
	what := "reports naming no site on this instance"
	if rep.ViewID != "" {
		what = "reports about sites on this instance"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Abuse reports are being refused: the hourly limit for %s is reached.\n\n", what)
	b.WriteString("Somebody may be filing them to keep others from reporting a site.\nThis is sent at most once an hour.\n\n")
	fmt.Fprintf(&b, "The first one refused names: %s\nFrom:                        %s\n", defang(rep.Target), rep.Source)
	if a.registerURL() != "" {
		fmt.Fprintf(&b, "Reports:   %s/account/admin/reports\n", a.baseURL())
	}
	return alertEvent{key: "reports-refused", subject: "Reports are being refused", body: b.String(),
		line: "reports are being refused  " + what, priority: true}
}

// siteLines writes what an operator needs to know about a site to act on
// an alert: its address, owner and lock.
func (a *API) siteLines(b *strings.Builder, viewID string) {
	site, err := a.st.ByViewID(viewID)
	if err != nil {
		fmt.Fprintf(b, "Site:      %s (no longer exists)\n", viewID)
		return
	}
	fmt.Fprintf(b, "Site:      %s\n", viewID)
	fmt.Fprintf(b, "Address:   %s\n", defang(a.cfg.ViewURL(viewID)))
	if len(site.Meta.CustomDomains) > 0 {
		fmt.Fprintf(b, "Domains:   %s\n", defang(strings.Join(site.Meta.CustomDomains, ", ")))
	}
	a.testLines(b, site)
	fmt.Fprintf(b, "Owner:     %s\n", a.ownerLabel(site.Meta.OwnerAccountID))
	trust := "untrusted tier"
	if a.st.Trusted(site) {
		trust = "trusted tier"
	}
	fmt.Fprintf(b, "Tier:      %s, created %s\n", trust, site.Meta.CreatedAt.UTC().Format("2006-01-02 15:04 UTC"))
	if l := site.Meta.Locked; l != nil {
		fmt.Fprintf(b, "State:     LOCKED by %s since %s", l.By, l.At.UTC().Format("2006-01-02 15:04 UTC"))
		if l.Reason != "" {
			fmt.Fprintf(b, " — %s", defang(l.Reason))
		}
		b.WriteString("\n")
		if l.Hold != nil {
			fmt.Fprintf(b, "Retention: evidence hold (case open) since %s\n", l.Hold.At.UTC().Format("2006-01-02"))
		} else if at, ok := a.st.LockPurgeAt(l); ok {
			fmt.Fprintf(b, "Retention: purged after %s unless an evidence hold is placed\n", at.UTC().Format("2006-01-02 15:04 UTC"))
		}
	} else {
		b.WriteString("State:     served (not locked)\n")
	}
}

// testLines names the other site of a test the site is in, and where the two
// are visible. They share the tested site's addresses, and which of them a
// visitor sees there depends on the visitor, so whoever judges one has to look
// at both.
//
// A running test comes first: that is where the site shows now. The site's own
// last test stays named after its end while there is none, because what was
// reported may have been the other version.
func (a *API) testLines(b *strings.Builder, site *store.Site) {
	const at, testEnding = "2006-01-02 15:04 UTC", ", ending with version B"
	own, ok := site.Meta.Test.Other()
	running := site.Meta.Test.Running()
	if ok && running {
		state, otherwise, who := "", "", "some visitors get"
		if endingWithB(site) {
			state, who = testEnding, "everybody gets"
		}
		if _, why := a.testInEffect(site); why != "" {
			state, otherwise = state+", paused now ("+string(why)+")", "otherwise "
		}
		fmt.Fprintf(b, "Test:      version A of a test running since %s%s; %s%s version B, %s (%s)\n",
			site.Meta.Test.StartedAt.UTC().Format(at), state, otherwise, who, own.Site, defang(a.otherVersionURLs(own.Site)))
	}
	tested, err := a.st.RunningTestOf(site.ViewID, site.Meta.TestOf)
	switch {
	case err != nil:
		fmt.Fprintf(b, "Test:      may be version B of a test on version A, %s, which cannot be read right now\n", site.Meta.TestOf)
	case tested != nil:
		state, who, when := "", "some", ""
		if endingWithB(tested) {
			state, who = testEnding, "all"
		}
		if _, why := a.testInEffect(tested); why != "" {
			state, when = state+", paused now ("+string(why)+")", ", once the test is no longer paused"
		}
		fmt.Fprintf(b, "Test:      version B of a test running since %s on version A, %s%s\n",
			tested.Meta.Test.StartedAt.UTC().Format(at), tested.ViewID, state)
		if urls := a.servingURLs(tested); len(urls) > 0 {
			fmt.Fprintf(b, "Seen at:   %s (by %s of the visitors%s)\n", defang(strings.Join(urls, ", ")), who, when)
		}
	case ok && !running:
		fmt.Fprintf(b, "Test:      version A of a test that ended %s; some visitors got version B, %s (%s)\n",
			site.Meta.Test.EndedAt.UTC().Format(at), own.Site, defang(a.otherVersionURLs(own.Site)))
	}
}

// servingURLs are the addresses that serve the site itself rather than
// redirect: its generated address and its domains. A path view is left out: it
// is never part of a test.
func (a *API) servingURLs(site *store.Site) []string {
	var urls []string
	if a.cfg.SubdomainViews() && site.Meta.ViewRule().Mode == store.ViewServe {
		urls = append(urls, a.cfg.ViewURL(site.ViewID))
	}
	for _, d := range site.Meta.ServingDomains() {
		urls = append(urls, a.cfg.SiteURL(d))
	}
	return urls
}

// otherVersionURLs are the addresses of the other version viewID in one line,
// its generated one when the site cannot be read or serves nowhere else.
func (a *API) otherVersionURLs(viewID string) string {
	if site, err := a.st.ByViewID(viewID); err == nil {
		if urls := a.servingURLs(site); len(urls) > 0 {
			return strings.Join(urls, ", ")
		}
	}
	return a.cfg.ViewURL(viewID)
}

// onLockPurged is the store's purge hook: the cleanup sweep deleted a
// locked site whose lock outlived the retention. The operator hears of it
// as one line in the digest — a routine event must never spend the hourly
// budget real alerts need.
func (a *API) onLockPurged(p store.LockPurge) {
	a.alerts.notify(a.purgeAlert(p))
}

// purgeAlert turns a retention purge into a digest line.
func (a *API) purgeAlert(p store.LockPurge) alertEvent {
	days := retentionDays(p.Retention)
	owner := a.ownerLabel(p.Owner)
	line := fmt.Sprintf("%s  purged  locked %s by %s, %d-day retention  owner %s",
		p.ViewID, p.Lock.At.UTC().Format("2006-01-02"), p.Lock.By, days, owner)
	if len(p.Domains) > 0 {
		line += "  domains " + defang(strings.Join(p.Domains, ","))
	}
	if p.Lock.Reason != "" {
		line += "  (" + defang(p.Lock.Reason) + ")"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "The cleanup sweep purged a locked site whose lock was older than the %d-day lock retention and carried no evidence hold: its files, metadata and provenance are gone.\n\n", days)
	fmt.Fprintf(&b, "Site:      %s\n", p.ViewID)
	fmt.Fprintf(&b, "Owner:     %s\n", owner)
	fmt.Fprintf(&b, "Locked:    %s by %s\n", p.Lock.At.UTC().Format("2006-01-02 15:04 UTC"), p.Lock.By)
	return alertEvent{
		key:        p.ViewID,
		subject:    "Purged past the lock retention: " + p.ViewID,
		body:       b.String(),
		line:       line,
		digestOnly: true,
	}
}

// retentionDays is a retention in whole days, as the operator configured it.
func retentionDays(r time.Duration) int { return int(r / (24 * time.Hour)) }

// ownerLabel names an account for the operator: its email where the
// extension can say, its id always.
func (a *API) ownerLabel(id string) string {
	if id == "" {
		return "anonymous"
	}
	if p, ok := ext.Get(); ok {
		if dir, ok := p.(ext.AccountDirectory); ok {
			if email, ok := dir.AccountEmail(id); ok && email != "" {
				return email + " (" + id + ")"
			}
		}
	}
	return id
}

// registerURL is the admin console's address, where there is one: an
// extension with accounts.
func (a *API) registerURL() string {
	if p, ok := ext.Get(); ok && p.AccountsEnabled() {
		return a.baseURL() + "/account/admin"
	}
	return ""
}

func (a *API) registerLines(b *strings.Builder, viewID string) {
	reg := a.registerURL()
	if reg == "" {
		if viewID != "" {
			fmt.Fprintf(b, "\nLock it:   sitebin lock %s <reason>\n", viewID)
		}
		return
	}
	if viewID != "" {
		fmt.Fprintf(b, "\nRegister:  %s?q=%s\n", reg, url.QueryEscape(viewID))
	}
}

// defangRe finds the dots of anything shaped like a host name.
var defangRe = regexp.MustCompile(`([a-zA-Z0-9-])\.([a-zA-Z0-9-])`)

// urlRe finds a URL: a scheme, "://" and what follows up to a space.
var urlRe = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s<>"]*`)

// defangURLs defangs every URL in s and leaves the rest as it is: a
// position (3.120) or a version (1.2.3) keeps its dots.
func defangURLs(s string) string { return urlRe.ReplaceAllStringFunc(s, defang) }

// defang makes URLs and host names in untrusted text unclickable
// (hxxps://api[.]telegram[.]org/…), so an alert that quotes a phishing kit
// does not itself read as phishing to a mail filter.
func defang(s string) string {
	s = strings.NewReplacer("https://", "hxxps://", "http://", "hxxp://", "HTTPS://", "hxxps://", "HTTP://", "hxxp://").Replace(s)
	// twice: "a.b.c" overlaps, and one pass leaves every other dot
	s = defangRe.ReplaceAllString(s, "$1[.]$2")
	return defangRe.ReplaceAllString(s, "$1[.]$2")
}

func containsStr(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// ---- the alerter: aggregation and delivery ----

const (
	// alertPerKey is how long a site (or a report target) waits after one
	// immediate mail before the next one; everything in between goes into
	// the digest.
	alertPerKey = time.Hour
	// alertBurst is how many immediate mails go out per hour in all. A flood
	// across many sites becomes one digest, not a mail bomb.
	alertBurst = 10
	// digestDelay is how long after its first event a digest is sent.
	digestDelay    = time.Hour
	digestMaxLines = 200
	maxQueued      = 1000
	alertTimeout   = 30 * time.Second
)

// alertKind is what an alerter mails about: the prefix of its subjects, the
// name its log lines give an alert, and the head of its digest, given the
// events and the keys the digest holds.
type alertKind struct {
	prefix     string
	name       string
	digestHead func(events, keys int) string
}

// abuseKind is the abuse alerts': guard decisions, reports and retention
// purges.
var abuseKind = alertKind{
	prefix: "[sitebin abuse] ",
	name:   "abuse alert",
	digestHead: func(events, keys int) string {
		return fmt.Sprintf("%d abuse event(s) on %d site(s) or target(s): routine ones (retention purges, unverified CSP reports, sites whose visitors are warned) and those held back from immediate mail (one mail per site per hour, %d per hour in all).\n\n", events, keys, alertBurst)
	},
}

// clusterKind is the cluster's (MailOperator): a node behind or out of
// contact, changes set aside, a switchover that did not finish.
var clusterKind = alertKind{
	prefix: "[sitebin cluster] ",
	name:   "cluster alert",
	digestHead: func(events, keys int) string {
		return fmt.Sprintf("%d cluster event(s) on %d node(s) or switchover(s), held back from immediate mail (one mail per node and kind per hour, %d per hour in all).\n\n", events, keys, alertBurst)
	},
}

// alertEvent is one thing the operator is told.
type alertEvent struct {
	// key aggregates: a site's view id, or "report:<target>"; for the
	// cluster, a node's id and the kind, or a switchover's.
	key     string
	subject string // without the alerter's prefix
	body    string
	// line is the event in one line, for the digest.
	line string
	// priority is mailed at once, outside the per-key window and the hourly
	// cap, and spends neither: a hold. digestOnly never is: an event anyone
	// can cause for free.
	priority, digestOnly bool
}

// alerter mails the operator: at most one mail per key per hour and
// alertBurst in all, the rest in an hourly digest. Nothing runs while
// nothing happens: the digest is a timer armed by the first event it holds.
// Each kind has an alerter of its own, so neither uses up the other's hour.
type alerter struct {
	alertKind
	send  forms.Sender // nil: alerts are logged, not mailed
	from  string
	to    []string
	log   *slog.Logger
	now   func() time.Time
	after func(time.Duration, func()) // time.AfterFunc, swappable in tests

	mu      sync.Mutex
	last    map[string]time.Time
	sent    []time.Time
	queue   []alertEvent
	dropped int
	armed   bool
	wg      sync.WaitGroup
}

func newAlerter(cfg config.Config, send forms.Sender, log *slog.Logger, kind alertKind) *alerter {
	al := &alerter{
		alertKind: kind,
		send:      send, to: cfg.AbuseAlertsTo, log: log, now: time.Now,
		after: func(d time.Duration, f func()) { time.AfterFunc(d, f) },
		last:  map[string]time.Time{},
	}
	if cfg.FormsSMTP != nil {
		al.from = cfg.FormsSMTP.From
	} else {
		al.send = nil
	}
	return al
}

// mails reports whether this alerter mails at all: it has a mailer and a
// recipient.
func (al *alerter) mails() bool { return al.send != nil && len(al.to) > 0 }

// notify mails ev now, or holds it for the digest. It answers whether the
// mail went out or waits in the digest: false without a mailer or a
// recipient, and for an event the full digest drops.
func (al *alerter) notify(ev alertEvent) bool {
	al.mu.Lock()
	defer al.mu.Unlock()
	now := al.now()
	for k, t := range al.last {
		if now.Sub(t) >= alertPerKey {
			delete(al.last, k)
		}
	}
	keep := al.sent[:0]
	for _, t := range al.sent {
		if now.Sub(t) < time.Hour {
			keep = append(keep, t)
		}
	}
	al.sent = keep
	al.log.Info(al.name, "subject", ev.subject)
	if ev.priority {
		return al.deliver(ev.subject, ev.body)
	}
	if _, recent := al.last[ev.key]; recent || len(al.sent) >= alertBurst || ev.digestOnly {
		queued := len(al.queue) < maxQueued
		if queued {
			al.queue = append(al.queue, ev)
		} else {
			al.dropped++
		}
		if !al.armed {
			al.armed = true
			al.after(digestDelay, al.flush)
		}
		return queued && al.mails()
	}
	al.last[ev.key] = now
	al.sent = append(al.sent, now)
	return al.deliver(ev.subject, ev.body)
}

// flush sends the digest of everything held back.
func (al *alerter) flush() {
	al.mu.Lock()
	q, dropped := al.queue, al.dropped
	al.queue, al.dropped, al.armed = nil, 0, false
	al.mu.Unlock()
	if len(q) == 0 {
		return
	}
	total := len(q) + dropped
	keys := map[string]bool{}
	for _, e := range q {
		keys[e.key] = true
	}
	var b strings.Builder
	b.WriteString(al.digestHead(total, len(keys)))
	lines := make([]string, 0, len(q))
	for _, e := range q {
		lines = append(lines, e.line)
	}
	sort.Strings(lines)
	for i, l := range lines {
		if i == digestMaxLines {
			fmt.Fprintf(&b, "… and %d more\n", len(lines)-digestMaxLines)
			break
		}
		b.WriteString("  " + l + "\n")
	}
	if dropped > 0 {
		fmt.Fprintf(&b, "\n%d more event(s) arrived after the digest was full and are only in the log.\n", dropped)
	}
	al.deliver(fmt.Sprintf("Digest: %d event(s)", total), b.String())
}

// deliver sends one mail to every recipient, in the background. It answers
// false, and sends nothing, without a mailer or a recipient.
func (al *alerter) deliver(subject, body string) bool {
	subject = al.prefix + subject
	if !al.mails() {
		al.log.Warn(al.name+" not mailed: set SITEBIN_ABUSE_ALERTS_TO and the SITEBIN_FORMS_SMTP_* mailer", "subject", subject)
		return false
	}
	at := al.now()
	al.wg.Add(1)
	go func() {
		defer al.wg.Done()
		for _, to := range al.to {
			m, err := forms.BuildNotice(forms.Notice{From: al.from, To: to, Subject: subject, Text: body, At: at})
			if err == nil {
				ctx, cancel := context.WithTimeout(context.Background(), alertTimeout)
				err = al.send.Send(ctx, m)
				cancel()
			}
			if err != nil {
				al.log.Error(al.name+": send failed", "to", to, "subject", subject, "err", err)
			}
		}
	}()
	return true
}

// ---- the CSP tripwire ----

const (
	// A site is verified at most tripPerHour times an hour, whatever the
	// destinations its reports name, and at most tripSlots verifications run
	// at once: a report is unauthenticated, and each verification reads the
	// site's files (within store's own byte budget).
	tripPerHour = 6
	tripBurst   = 2
	tripSlots   = 2
)

// tripwire acts on one CSP report: a blocked URL naming a known exfiltration
// destination sends the site's own files to verification (store.CheckExfil),
// which holds the site only when they reference it. doc is the report's
// document URL; when there is one it must be a page of this same site.
//
// site and mount are those of the address the report came from. While the
// site runs a test, the files verified, and the site held, are those of the
// version that answered this reporter.
func (a *API) tripwire(r *http.Request, site *store.Site, mount, blocked, doc string) {
	if blocked == "" {
		return
	}
	rs := a.st.AbuseRules()
	if rs == nil {
		return
	}
	d, ok := rs.Destination(blocked)
	if !ok {
		return
	}
	if doc != "" {
		if s := a.siteByURL(doc); s == nil || s.ViewID != site.ViewID {
			a.log.Info("csp tripwire: report's document is not this site's; ignored", "site", site.ViewID, "destination", d.ID)
			return
		}
	}
	if version, b := a.versionFor(r, site); b != nil {
		page := "/"
		if u, err := url.Parse(doc); err == nil {
			page = u.RequestURI()
		}
		site = a.servedVersion(site, b, version, page, mount)
	}
	if !a.tripLimiter.Allow(site.ViewID) {
		return
	}
	select {
	case a.tripSlots <- struct{}{}:
		defer func() { <-a.tripSlots }()
	default:
		a.log.Warn("csp tripwire: busy, report not verified", "site", site.ViewID, "destination", d.ID)
		return
	}
	if _, err := a.st.CheckExfil(site, d, blocked); err != nil {
		a.log.Error("csp tripwire: verification failed", "site", site.ViewID, "destination", d.ID, "err", err)
	}
}

// siteByURL resolves a page URL — subdomain view, custom domain, or /v/<id>/
// path view on the main domain — to its site, or nil.
func (a *API) siteByURL(raw string) *store.Site {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return nil
	}
	if strings.EqualFold(hostWithoutPort(u.Host), a.cfg.BaseDomain) {
		if rest, ok := strings.CutPrefix(u.Path, "/v/"); ok {
			id, _, _ := strings.Cut(rest, "/")
			if site, err := a.st.ByViewID(strings.ToLower(id)); err == nil {
				return site
			}
		}
		return nil
	}
	if site, _, _, err := a.siteByRequest(u.Host, requestPath(u.RequestURI())); err == nil {
		return site
	}
	return nil
}
