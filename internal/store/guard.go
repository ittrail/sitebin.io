package store

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ittrail/sitebin.io/internal/abuse"
	"github.com/ittrail/sitebin.io/internal/fsx"
)

// The abuse guard: every file a site receives is scanned for kit signatures
// before it becomes visible, and a kit on an untrusted site locks the site
// first. The rules are internal/abuse's; this file is the policy and the
// places it is applied.
//
// Every write path funnels into one of three places, and each applies the
// verdict to meta.json BEFORE the file is renamed into the content root,
// under the site lock — authz reads the lock from meta.json, so a held file
// is never served, not even between two syscalls:
//
//   - writeFileIn (SaveFile, ExtractZip: the API, MCP, upload tokens, zips),
//   - Replacement.Commit (staged replaces),
//   - StagedFile.Close and RenameChecked (WebDAV and FTP).

// LockByScanner marks a lock the abuse guard placed: an upload matched a
// blocking rule, or a CSP report proved an exfiltration attempt. Like an
// account lock it is placed only on an unlocked site and never replaces one.
const LockByScanner = "scanner"

// ErrHeld reports that a write matched a blocking abuse rule and the site is
// now locked for review. The file is kept, as evidence, in a site nobody is
// served. Surfaces answer it like any lock (403), with HeldError's message.
var ErrHeld = errors.New("the site is held for review")

// ErrFindingsChanged refuses to dismiss findings other than those shown.
var ErrFindingsChanged = errors.New("the site's findings changed since they were shown")

// HeldError is ErrHeld with the lock the guard placed.
type HeldError struct{ Lock *SiteLock }

func (e *HeldError) Error() string        { return LockedMessage(e.Lock) }
func (e *HeldError) Is(target error) bool { return target == ErrHeld }

// Where a finding came from.
const (
	FindingUpload = "upload"
	FindingCSP    = "csp"
	FindingScan   = "scan"
)

const (
	// maxFindings bounds what meta.json keeps: the newest, one per rule and
	// file. A kit is found by its first few hits; a hundred more add nothing.
	maxFindings = 20
	// maxReviewed bounds the reviewed fingerprints, oldest dropped first.
	maxReviewed = 200
)

// AbuseState is what the guard found in a site and what the operator has
// since cleared. Nil on every site that never had a hit.
type AbuseState struct {
	// Findings are the hits not yet reviewed, newest last.
	Findings []Finding `json:"findings,omitempty"`
	// Reviewed are the fingerprints of file contents the operator released
	// (by unlocking the site or dismissing its findings): the SHA-256 of a
	// content reviewed with a blocking finding, or "<sha256>:warn" and
	// "<sha256>:flag" for one reviewed only as that. The same bytes are not
	// recorded, warned about or held again at that severity or below — a kit
	// dismissed as a flag in notes.txt is still held as index.html. Any other
	// content is scanned as usual.
	Reviewed []string `json:"reviewed,omitempty"`
}

// Key names the findings as they are now: rule, severity, file and bytes of
// each. "" is none. A dismissal carries the key of what the operator was shown.
func (a *AbuseState) Key() string {
	if a == nil || len(a.Findings) == 0 {
		return ""
	}
	h := sha256.New()
	for _, f := range a.Findings {
		fmt.Fprintf(h, "%q %q %q %q\n", f.Rule, f.Severity, f.Path, f.SHA256)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Finding is one rule that matched one file.
type Finding struct {
	Rule     string    `json:"rule"`
	Severity string    `json:"severity"`
	Path     string    `json:"path"`
	Excerpt  string    `json:"excerpt,omitempty"`
	SHA256   string    `json:"sha256"`
	Source   string    `json:"source"`
	At       time.Time `json:"at"`
}

// Decisions, as logged and reported to the hook.
const (
	DecisionHeld       = "held"
	DecisionWarned     = "warning page"
	DecisionFlagged    = "flagged"
	DecisionTrusted    = "exempt: trusted"
	DecisionContainer  = "exempt: container"
	DecisionOperator   = "exempt: operator"
	DecisionLocked     = "already locked"
	DecisionReviewed   = "reviewed"
	DecisionUnverified = "unverified"
	DecisionRefused    = "refused" // logged only: nothing of the site changed
)

// ScanEvent is one decision of the guard, handed to the scan hook (alerts)
// after it has been recorded.
type ScanEvent struct {
	ViewID string
	Owner  string
	// Source is FindingUpload, FindingCSP or FindingScan.
	Source string
	// Paths are the files the decision is about.
	Paths []string
	// Blocked is the URL a CSP report named (FindingCSP only).
	Blocked string
	// Findings are what was recorded; empty for a reviewed or unverified
	// event.
	Findings []Finding
	Decision string
	// Lock is the lock on the site after the decision, if any.
	Lock *SiteLock
	// Unread says that not all of the site's files could be read for this
	// decision, and why: the text of an ErrUnreadable. Empty when all were.
	Unread string
}

// Held reports whether this decision locked the site.
func (e ScanEvent) Held() bool { return e.Decision == DecisionHeld }

// SetScanner replaces the rule source; New starts with the rules file in the
// data directory. Nil switches scanning off (tests only).
func (s *Store) SetScanner(l *abuse.Loader) { s.scanner = l }

// SetScanHook installs the function every guard decision is reported to. It
// is called with the site lock held, so it must not take that lock again —
// it should record, log and hand anything slow (a mail) to a goroutine.
func (s *Store) SetScanHook(fn func(ScanEvent)) { s.scanHook = fn }

// AbuseRules is the rule set in force now (nil with scanning off). The CSP
// tripwire asks it which destinations to watch.
func (s *Store) AbuseRules() *abuse.RuleSet { return s.rules() }

func (s *Store) rules() *abuse.RuleSet {
	if s.scanner == nil {
		return nil
	}
	return s.scanner.Rules()
}

// newScan starts a scan of one file, or returns nil when there is nothing to
// scan it for.
func (s *Store) newScan(rel string) *abuse.Scan {
	rs := s.rules()
	if rs == nil {
		return nil
	}
	return rs.NewScan(rel)
}

func (s *Store) emit(ev ScanEvent) {
	if ev.Decision == "" || s.scanHook == nil {
		return
	}
	s.scanHook(ev)
}

// judge decides what scan results mean for a site and records it in meta,
// which the caller read under the site lock and writes back when changed is
// true. blocked is the CSP report's URL for a tripwire check, "" otherwise.
//
// The policy: a file whose fingerprint was reviewed is ignored; every other
// hit is recorded as a finding (a block hit outside an active file as a
// flag, a warn hit there not at all); the site is held — locked By scanner —
// when a block finding exists and the site is lockable: unlocked, untrusted,
// not a container site, not the operator's; and a warn finding on such a
// site sets the warning its visitors see first (Meta.VisitorWarning). A hit
// of a rule for untrusted sites only is dropped on every other site.
//
// asServed judges a container site as the file site it is about to become
// (leaving container mode), without the container exemption.
func (s *Store) judge(site *Site, meta *Meta, results []abuse.Result, source, blocked string, asServed bool) (ev ScanEvent, changed bool) {
	ev = ScanEvent{ViewID: site.ViewID, Owner: meta.OwnerAccountID, Source: source, Blocked: blocked}
	now := time.Now().UTC()
	// Asked at most once, and only when a hit needs the answer: the question
	// about the operator leaves the store.
	exempt := sync.OnceValue(func() string { return s.exemption(site, meta, asServed) })
	var found []Finding
	reviewed := 0
	for _, r := range results {
		r.Hits = slices.DeleteFunc(slices.Clone(r.Hits), func(h abuse.Hit) bool {
			return h.Severity == abuse.Warn && !r.Active || h.UntrustedOnly && exempt() != ""
		})
		if len(r.Hits) == 0 {
			continue
		}
		ev.Paths = append(ev.Paths, r.Path)
		if reviewedContent(meta, r) {
			reviewed++
			continue
		}
		for _, h := range r.Hits {
			sev := h.Severity
			if sev == abuse.Block && !r.Active {
				sev = abuse.Flag
			}
			ex := h.Excerpt
			if blocked != "" {
				ex = abuse.Clean(blocked)
			}
			found = append(found, Finding{Rule: h.Rule, Severity: string(sev), Path: r.Path, Excerpt: ex, SHA256: r.SHA256, Source: source, At: now})
		}
	}
	if len(ev.Paths) == 0 {
		return ScanEvent{}, false
	}
	if len(found) == 0 {
		ev.Decision = DecisionReviewed
		ev.Lock = meta.Locked
		return ev, false
	}
	ev.Findings = found
	firstOf := func(sev abuse.Severity) *Finding {
		if i := slices.IndexFunc(found, func(f Finding) bool { return f.Severity == string(sev) }); i >= 0 {
			return &found[i]
		}
		return nil
	}
	first, warn := firstOf(abuse.Block), firstOf(abuse.Warn)
	if warn != nil && exempt() == "" {
		meta.VisitorWarning = &now
	}
	switch {
	case first == nil && warn != nil:
		if ev.Decision = exempt(); ev.Decision == "" {
			ev.Decision = DecisionWarned
		}
	case first == nil:
		ev.Decision = DecisionFlagged
	case meta.Locked != nil:
		ev.Decision = DecisionLocked
	default:
		if ev.Decision = exempt(); ev.Decision == "" {
			ev.Decision = DecisionHeld
			reason := "held for review: " + first.Rule + " in " + first.Path
			if blocked != "" {
				reason = "held for review: a CSP report blocked " + abuse.Clean(blocked) + " (" + first.Rule + ")"
			}
			meta.Locked = &SiteLock{At: now, By: LockByScanner, Reason: CleanLockReason(reason)}
		}
	}
	if meta.Abuse == nil {
		meta.Abuse = &AbuseState{}
	}
	meta.Abuse.Findings = mergeFindings(meta.Abuse.Findings, found)
	ev.Lock = meta.Locked
	return ev, true
}

// exemption says why an unlocked site with a blocking finding is not held —
// a trusted tier, a container site (unless asServed), the operator's — or ""
// when it is held. The operator is asked last: it is the one question that
// leaves the store.
func (s *Store) exemption(site *Site, meta *Meta, asServed bool) string {
	switch {
	case s.Trusted(site):
		return DecisionTrusted
	case meta.Mode == ModeContainer && !asServed:
		return DecisionContainer
	case meta.OwnerAccountID != "" && s.isOperator != nil && s.isOperator(meta.OwnerAccountID):
		return DecisionOperator
	}
	return ""
}

// reviewedContent reports whether the operator has already released this
// content at the severity it now has.
func reviewedContent(meta *Meta, r abuse.Result) bool {
	sev := abuse.Flag
	switch {
	case r.Blocks():
		sev = abuse.Block
	case r.Warns():
		sev = abuse.Warn
	}
	return reviewedAs(meta, r.SHA256, sev)
}

// reviewKeys are what a fingerprint reviewed at a severity, or above it, is
// stored as: the bare hash for a blocking finding, which covers everything.
var reviewKeys = map[abuse.Severity][]string{
	abuse.Block: {""},
	abuse.Warn:  {":warn", ""},
	abuse.Flag:  {":flag", ":warn", ""},
}

func reviewedAs(meta *Meta, sha string, sev abuse.Severity) bool {
	if meta.Abuse == nil || sha == "" {
		return false
	}
	return slices.ContainsFunc(reviewKeys[sev], func(suffix string) bool { return slices.Contains(meta.Abuse.Reviewed, sha+suffix) })
}

func (s *Store) logDecision(ev ScanEvent) {
	var rules []string
	for _, f := range ev.Findings {
		if !slices.Contains(rules, f.Rule) {
			rules = append(rules, f.Rule)
		}
	}
	slog.Info("abuse guard", "site", ev.ViewID, "owner", ev.Owner, "source", ev.Source,
		"paths", strings.Join(ev.Paths, ","), "rules", strings.Join(rules, ","),
		"blocked", ev.Blocked, "decision", ev.Decision, "unread", ev.Unread)
}

// mergeFindings adds found to have, one finding per rule and file (the newer
// wins), keeping the newest maxFindings.
func mergeFindings(have, found []Finding) []Finding {
	out := make([]Finding, 0, len(have)+len(found))
	for _, h := range have {
		if !slices.ContainsFunc(found, func(f Finding) bool { return f.Rule == h.Rule && f.Path == h.Path }) {
			out = append(out, h)
		}
	}
	out = append(out, found...)
	if len(out) > maxFindings {
		out = out[len(out)-maxFindings:]
	}
	return out
}

// reviewMeta moves every finding's fingerprint into the reviewed set, clears
// the findings and lifts the visitors' warning: the operator has looked, and
// these bytes are fine.
func reviewMeta(m *Meta) bool {
	warned := m.VisitorWarning != nil
	m.VisitorWarning = nil
	if m.Abuse == nil || len(m.Abuse.Findings) == 0 {
		return warned
	}
	for _, sev := range []abuse.Severity{abuse.Block, abuse.Warn, abuse.Flag} {
		for _, f := range m.Abuse.Findings {
			if f.Severity == string(sev) && f.SHA256 != "" && !reviewedAs(m, f.SHA256, sev) {
				m.Abuse.Reviewed = append(m.Abuse.Reviewed, f.SHA256+reviewKeys[sev][0])
			}
		}
	}
	if len(m.Abuse.Reviewed) > maxReviewed {
		m.Abuse.Reviewed = m.Abuse.Reviewed[len(m.Abuse.Reviewed)-maxReviewed:]
	}
	m.Abuse.Findings = nil
	return true
}

// ClearFindings is the operator dismissing a site's findings without
// unlocking it: their fingerprints become reviewed. shown is the Key of the
// findings the operator looked at: content that came after it was never
// reviewed, so with other findings nothing changes (ErrFindingsChanged). It
// reports whether there was anything to clear.
func (s *Store) ClearFindings(site *Site, shown string) (cleared bool, err error) {
	err = s.Update(site, func(m *Meta) error {
		if m.Abuse.Key() != shown {
			return ErrFindingsChanged
		}
		cleared = reviewMeta(m)
		return nil
	})
	return cleared, err
}

// settleLocked applies the verdict on results to the site's meta.json, as a
// change of o. The caller holds the site lock. It returns the event (for
// emit) and, when the site was held by this verdict, a *HeldError.
func (s *Store) settleLocked(o *op, site *Site, results []abuse.Result, source, blocked string, asServed bool) (ScanEvent, error) {
	meta, err := readMeta(site.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return ScanEvent{}, ErrNotFound
		}
		return ScanEvent{}, err
	}
	ev, changed := s.judge(site, &meta, results, source, blocked, asServed)
	if ev.Decision != "" {
		s.logDecision(ev)
	}
	if changed {
		meta.UpdatedAt = time.Now().UTC()
		if err := o.change(func() error { return writeMeta(site.dir, meta) }); err != nil {
			return ScanEvent{}, err
		}
		site.Meta = meta
	}
	if ev.Held() {
		// The hold is a lock: a push writing into the repository is
		// cancelled and waited for, like for any lock (gitwrite.go). A push
		// never takes the site lock, which the caller holds.
		s.stopGitWrite(site.ViewID)
		return ev, &HeldError{Lock: meta.Locked}
	}
	return ev, nil
}

// wouldHold answers ErrWouldHold when the verdict on results is a hold, and
// logs it. It changes nothing. The caller holds the site lock.
func (s *Store) wouldHold(site *Site, results []abuse.Result) error {
	ev, err := s.Preview(site, results)
	if err != nil || !ev.Held() {
		return err
	}
	ev.Source, ev.Decision = FindingUpload, DecisionRefused
	s.logDecision(ev)
	return ErrWouldHold
}

// liveGuard settles each file of a live write as it completes, before it
// is renamed into place. The caller holds the site lock; each file's verdict
// and rename are one change of the write's op.
type liveGuard struct {
	o    *op
	s    *Store
	site *Site
}

func (g liveGuard) scan(rel string) *abuse.Scan { return g.s.newScan(rel) }

func (g liveGuard) settle(res abuse.Result) error {
	if len(res.Hits) == 0 {
		return nil
	}
	ev, err := g.s.settleLocked(g.o, g.site, []abuse.Result{res}, FindingUpload, "", false)
	g.s.emit(ev)
	return err
}

func (g liveGuard) commit(fn func() error) error { return g.o.change(fn) }

func (g liveGuard) cut() error { return g.o.cutAtFreeze() }

// ---- scanning what is already on disk: the tripwire and the CLI ----

const (
	// A tripwire check reads at most this much of one site. It runs on an
	// unauthenticated report, so its cost is bounded whatever the site holds.
	exfilMaxFiles = 5000
	exfilMaxBytes = 64 << 20
)

// Unread is what a scan of a site could not read: how many folders and files,
// and the first of them by name (cut, see cutPath).
type Unread struct {
	Count int
	First []string
}

func (u *Unread) add(rel string) {
	if u.Count++; len(u.First) < 10 {
		u.First = append(u.First, cutPath(rel))
	}
}

// scanContent scans the site's content files with rs, up to the given
// bounds (0 = none), and returns the results that have hits, and what it
// could not read on the way.
func (s *Store) scanContent(site *Site, rs *abuse.RuleSet, maxFiles int, maxBytes int64) (out []abuse.Result, unread Unread, err error) {
	err = s.walkContent(site, rs, maxFiles, maxBytes, func(r abuse.Result) bool {
		out = append(out, r)
		return true
	}, unread.add)
	if errors.Is(err, ErrUnreadable) {
		err = nil
	}
	return out, unread, err
}

// walkContent is scanContent handing each result with hits to found, which
// ends the walk by returning false. It reads through the content root, like
// every other file surface.
//
// A folder it cannot go through, because it is closed or too deep, and a file
// that may not be read never hide the rest of the site: each is handed to
// unread, unless that is nil, and passed by. The walk then ends with
// ErrUnreadable, which names the first, so nobody takes it for the whole
// site. What found was given holds all the same.
func (s *Store) walkContent(site *Site, rs *abuse.RuleSet, maxFiles int, maxBytes int64, found func(abuse.Result) bool, unread func(rel string)) error {
	root, err := s.openContent(site)
	if err != nil {
		if OwnFolder(err) && unread != nil {
			unread(".") // all of it
		}
		return err
	}
	defer root.Close()
	files := 0
	var total int64
	var first error
	pass := func(rel string) {
		if first == nil {
			first = unreadable(rel)
		}
		if unread != nil {
			unread(rel)
		}
	}
	errStop := errors.New("stop")
	err = fsx.WalkAll(root, func(rel string, fi fs.FileInfo, _ func() (string, error)) error {
		if !fi.Mode().IsRegular() || isMarker(rel) {
			return nil
		}
		if maxFiles > 0 && files >= maxFiles || maxBytes > 0 && total >= maxBytes {
			return errStop
		}
		sc := rs.NewScan(rel)
		if sc == nil {
			return nil
		}
		f, fi, err := fsx.OpenRegular(root, rel)
		if err != nil {
			if errors.Is(err, fs.ErrPermission) {
				pass(rel)
			}
			return nil // else vanished or swapped since the walk saw it
		}
		defer f.Close()
		// The budget counts every byte read, hashing included: a file that
		// would overrun it is not read at all.
		if maxBytes > 0 && total+fi.Size() > maxBytes {
			return nil
		}
		files++
		n, _ := feed(sc, f)
		total += n
		if r := sc.Result(); len(r.Hits) > 0 && !found(r) {
			return errStop
		}
		return nil
	}, func(p string, err error) error {
		if err = walkedPast(p, err); errors.Is(err, ErrUnreadable) {
			pass(p)
			return nil
		}
		return err
	})
	if err == nil || errors.Is(err, errStop) {
		err = first
	}
	return err
}

// scanAll is ScanSite for a site that containers wrote: it also reads what
// they closed, which somebody could open later over FTP without another scan.
// What it opens has its permissions back when it returns.
//
// That changes the site for a moment, so it is a change of o, and a freeze
// waits for it. Only what is closed is read in it.
func (s *Store) scanAll(o *op, site *Site) ([]abuse.Result, error) {
	rs := s.rules()
	if rs == nil {
		return nil, nil
	}
	var out []abuse.Result
	closed := map[string]bool{}
	found := func(r abuse.Result) bool { out = append(out, r); return true }
	err := s.walkContent(site, rs, 0, 0, found, func(rel string) { closed[rel] = true })
	if err != nil && !errors.Is(err, ErrUnreadable) || len(closed) == 0 {
		return out, err
	}
	// A folder too deep is among them, and ends the second walk.
	// isClosed: the file or a folder it is in.
	isClosed := func(rel string) bool {
		for ; rel != "."; rel = path.Dir(rel) {
			if closed[rel] {
				return true
			}
		}
		return false
	}
	root, err := s.openContent(site)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	err = o.change(func() error {
		defer o.mark(SiteUnit(site.ViewID), true)
		return fsx.WalkUnlocked(root, true, func(rel string, fi fs.FileInfo, _ func() (string, error)) error {
			if !fi.Mode().IsRegular() || !isClosed(rel) {
				return nil
			}
			sc := rs.NewScan(rel)
			if sc == nil {
				return nil
			}
			f, _, err := fsx.OpenRegular(root, rel)
			if err != nil {
				return nil // vanished, or not Sitebin's to open
			}
			defer f.Close()
			feed(sc, f)
			if r := sc.Result(); len(r.Hits) > 0 {
				found(r)
			}
			return nil
		}, walkedPast)
	})
	return out, err
}

// feed copies r into sc.
func feed(sc *abuse.Scan, r io.Reader) (int64, error) { return io.Copy(sc, r) }

// CheckExfil is the tripwire's verification. A CSP report named destination
// d as blocked on this site; reports are unauthenticated, so the site is
// only acted on when its own files reference the destination. Those files
// become findings (source csp) and, when d's action is lock and the site is
// lockable, the site is held. With no referencing file the event is
// DecisionUnverified and nothing is recorded. A folder that cannot be read
// changes neither, but the event says that there was one (Unread).
func (s *Store) CheckExfil(site *Site, d abuse.Destination, blocked string) (ScanEvent, error) {
	o, err := s.begin()
	if err != nil {
		return ScanEvent{}, err
	}
	defer o.done()
	results, unread, err := s.scanContent(site, abuse.DestinationRules(d), exfilMaxFiles, exfilMaxBytes)
	if err != nil {
		return ScanEvent{}, err
	}
	var why string
	if unread.Count > 0 {
		why = unreadable(unread.First[0]).Error()
	}
	l := o.lockSite(site.ViewID)
	l.Lock()
	defer l.Unlock()
	if len(results) == 0 {
		meta, err := readMeta(site.dir)
		if err != nil {
			return ScanEvent{}, err
		}
		ev := ScanEvent{ViewID: site.ViewID, Owner: meta.OwnerAccountID, Source: FindingCSP, Blocked: blocked,
			Decision: DecisionUnverified, Lock: meta.Locked, Unread: why}
		s.logDecision(ev)
		s.emit(ev)
		return ev, nil
	}
	ev, err := s.settleLocked(&o, site, results, FindingCSP, blocked, false)
	if err != nil && !errors.Is(err, ErrHeld) {
		return ScanEvent{}, err
	}
	ev.Unread = why
	s.emit(ev)
	return ev, nil
}

// ScanSite scans every file of the site with the current rules and returns
// the results that have hits, and what it could not read. It writes nothing.
func (s *Store) ScanSite(site *Site) (results []abuse.Result, unread Unread, err error) {
	rs := s.rules()
	if rs == nil {
		return nil, unread, nil
	}
	return s.scanContent(site, rs, 0, 0)
}

// Preview is what ApplyScan would decide for results, without writing,
// logging or alerting anything.
func (s *Store) Preview(site *Site, results []abuse.Result) (ScanEvent, error) {
	meta, err := readMeta(site.dir)
	if err != nil {
		return ScanEvent{}, err
	}
	ev, _ := s.judge(site, &meta, results, FindingScan, "", false)
	return ev, nil
}

// ApplyScan records results from ScanSite the way an upload would have:
// findings, and a hold where the policy says so.
func (s *Store) ApplyScan(site *Site, results []abuse.Result) (ScanEvent, error) {
	return s.applyScan(site, results, false)
}

func (s *Store) applyScan(site *Site, results []abuse.Result, asServed bool) (ScanEvent, error) {
	o, err := s.begin()
	if err != nil {
		return ScanEvent{}, err
	}
	defer o.done()
	l := o.lockSite(site.ViewID)
	l.Lock()
	defer l.Unlock()
	ev, err := s.settleLocked(&o, site, results, FindingScan, "", asServed)
	if err != nil && !errors.Is(err, ErrHeld) {
		return ScanEvent{}, err
	}
	s.emit(ev)
	return ev, nil
}

// ScanBeforeServing scans a container site that is about to leave container
// mode: its tree holds what the containers wrote, which no upload scan ever
// saw, and from the mode switch on it is served as files. The verdict is
// the upload guard's, without the container exemption. What the containers
// closed is read as well (scanAll). It returns a *HeldError when the site is
// now held; the caller must not switch the mode then (the site is locked
// either way).
func (s *Store) ScanBeforeServing(site *Site) error {
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	results, err := s.scanAll(&o, site)
	if err != nil || len(results) == 0 {
		return err
	}
	ev, err := s.applyScan(site, results, true)
	if err != nil {
		return err
	}
	if ev.Held() {
		return &HeldError{Lock: ev.Lock}
	}
	return nil
}

// RecheckWarning lifts the visitors' warning of a site that no longer holds
// what it was set for — the page was deleted or replaced, by whatever way —
// and reports whether it did. The cleanup sweep asks for every warned site,
// so no write path has to. It reads up to the first file that still warns.
// With none in what it can read, and something it cannot, the warning stays
// and the answer is ErrUnreadable: the page may be in there.
func (s *Store) RecheckWarning(site *Site) (lifted bool, err error) {
	o, err := s.begin()
	if err != nil {
		return false, err
	}
	defer o.done()
	l := o.lockSite(site.ViewID)
	l.Lock()
	defer l.Unlock()
	meta, err := readMeta(site.dir)
	if err != nil || meta.VisitorWarning == nil || meta.Locked != nil {
		return false, err
	}
	if rs := s.rules(); rs != nil {
		still := false
		err := s.walkContent(site, rs, 0, 0, func(r abuse.Result) bool {
			still = r.Warns() && !reviewedContent(&meta, r)
			return !still
		}, nil)
		if still {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	meta.VisitorWarning = nil
	if meta.Abuse != nil {
		meta.Abuse.Findings = slices.DeleteFunc(meta.Abuse.Findings, func(f Finding) bool { return f.Severity == string(abuse.Warn) })
	}
	if err := o.change(func() error { return writeMeta(site.dir, meta) }); err != nil {
		return false, err
	}
	site.Meta = meta
	return true, nil
}

// CheckUnlocked answers ErrLocked for a site whose meta.json carries a lock
// (ErrNotFound for one that is gone): the check a file surface makes before
// a change it does not route through the store — a WebDAV or FTP delete or
// mkdir — so a session that began before the lock cannot touch the evidence.
// It also asks what the handle requires (Site.Require), so a session that
// began before the site changed hands cannot either.
func (s *Store) CheckUnlocked(site *Site) error {
	_, err := unlockedMeta(site)
	return err
}

// unlockedMeta is CheckUnlocked with the settings it read.
func unlockedMeta(site *Site) (Meta, error) {
	meta, err := readMeta(site.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return Meta{}, ErrNotFound
		}
		return Meta{}, err
	}
	if meta.Locked != nil {
		return Meta{}, ErrLocked
	}
	return meta, site.allows(meta)
}
