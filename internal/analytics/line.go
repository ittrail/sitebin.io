package analytics

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"time"

	"github.com/ittrail/sitebin.io/internal/ids"
)

// Line is one record, encoded on the node that saw the request: no IP, no user agent.
//
// A cluster follower answers the analytics routes itself, encodes each hit
// with the writer's salt of the day and sends only lines, so a visitor's
// address and user agent never leave the node they reached. The writer
// checks a line (CheckLine) and stores it (AddLine).
type Line struct {
	ViewID string          `json:"v"`
	Date   string          `json:"d"` // the site's local date, YYYY-MM-DD
	Record json.RawMessage `json:"r"` // one Record
}

// ErrNotCounted is Encode's answer for a hit that does not count: another
// kind, a page check that says no, an event without a valid name.
var ErrNotCounted = errors.New("analytics: the hit does not count")

// errSaltSize is Encode's answer for a salt that is not saltSize bytes: a
// short or empty one would make the visitor id an unsalted hash of the IP
// and the user agent, which can be searched back to the IP.
var errSaltSize = errors.New("analytics: the salt is not 32 bytes")

// maxLineBytes bounds the record of a line another node sent. A single
// instance's worst line (every field at its cleaner's bound, every character
// escaped) stays well below it; TestWorstHonestLineFitsTheCap pins that,
// because one refused line costs the sender its whole batch.
const maxLineBytes = 64 << 10

// variantRe is the shape of a version of a test, as a record holds it: the
// test's id and the version's key.
var variantRe = regexp.MustCompile(`^[a-z0-9]{6}:[a-z]$`)

// panicError is a panic Encode recovered. It holds the panic value only,
// never the hit: the hit holds the IP and the user agent.
type panicError struct{ v any }

func (e panicError) Error() string {
	return "analytics: encoding a hit panicked: " + fmt.Sprint(e.v)
}

// Encode is the whole way from request facts to a record line, in the order
// a single instance has always taken: the kind, the page check, the
// site's local date, then salt(date), then cleaning, the user agent, the
// location and the visitor id. The IP and the user agent are used here and
// go no further. A variant that is no version of a test is left out, and the
// hit still counts.
//
// salt is asked only once the hit counts so far, so a node fed only hits
// that do not count asks for none (and a single instance creates no salt).
// A hit that does not count is ErrNotCounted; salt's own error is returned
// unchanged (ErrNoSalt and the like), and a salt that is not 32 bytes is
// refused with an error that holds none of its bytes.
//
// The facts are the visitor's, so a panic anywhere in here (a parser, the
// caller's page check) is an error for this one hit, never the caller's
// crash.
func (r *Recorder) Encode(h Hit, salt func(date string) ([]byte, error)) (l Line, err error) {
	defer func() {
		if p := recover(); p != nil {
			l, err = Line{}, panicError{p}
		}
	}()
	if h.Kind != "p" && h.Kind != "e" {
		return Line{}, ErrNotCounted
	}
	if h.PageCheck != nil && !h.PageCheck() {
		return Line{}, ErrNotCounted
	}
	if h.Time.IsZero() {
		h.Time = r.c.Now()
	}
	date := LocalDate(h.Time, h.TZ)
	s, err := salt(date)
	if err != nil {
		return Line{}, err
	}
	if len(s) != saltSize {
		return Line{}, errSaltSize
	}
	rec := Record{
		T:  h.Time.UnixMilli(),
		K:  h.Kind,
		S:  h.Source,
		A:  h.Address,
		P:  CleanPath(h.RawPath),
		R:  CleanReferrer(h.Referrer, h.Own),
		Ti: CleanTitle(h.Title),
		Tg: CleanTag(h.Tag),
		L:  CleanLanguage(h.Language),
		Sc: CleanScreen(h.Screen),
	}
	rec.Q, rec.Ck = KeepQuery(h.RawQuery, h.ExtraQuery)
	if h.Kind == "e" {
		var ok bool
		if rec.N, rec.D, ok = CleanEvent(h.Name, h.Data); !ok {
			return Line{}, ErrNotCounted
		}
	}
	rec.B, rec.O, rec.Dv = ParseUA(h.UA, h.CHMobile, h.CHPlatform)
	if rec.Sc != "" {
		if dv := DeviceFromScreen(rec.O, rec.Sc); dv != "" {
			rec.Dv = dv
		}
	}
	rec.C, rec.Rg, rec.Ct = r.c.Geo.Lookup(h.IP)
	rec.V = VisitorID(s, h.ViewID, h.IP, h.UA)
	if variantRe.MatchString(h.Variant) {
		rec.Vr = h.Variant
	}
	b, err := encodeLine(rec)
	if err != nil {
		return Line{}, fmt.Errorf("analytics: record not encodable: %w", err)
	}
	return Line{ViewID: h.ViewID, Date: date, Record: b}, nil
}

// CheckLine reports whether a line another node sent may be stored: a view
// id of 26 base32 characters, a date YYYY-MM-DD that exists, and a record of
// at most 64 KiB that parses as one Record of kind "p" or "e", from the
// server ("srv") or the script ("js"), without a visit id (the import's),
// its variant empty or a version of a test. A field Record does not know is
// no reason to refuse it: AddLine drops it. The error names the rule and
// never quotes a string of the line; when the record does not parse, the
// wrapped encoding/json error may quote a number literal or a single
// character of it.
func CheckLine(l Line) error {
	_, err := parseLine(l)
	return err
}

// parseLine is CheckLine's parse, and the record it checked. Numbers stay
// the text they came as (json.Number), so the record encodes to the bytes
// the node that saw the hit wrote: an event's int64 never passes through a
// float64.
func parseLine(l Line) (Record, error) {
	if !ids.ValidID(l.ViewID) {
		return Record{}, errors.New("analytics: line: bad view id")
	}
	if !saltDateRe.MatchString(l.Date) {
		return Record{}, errors.New("analytics: line: bad date")
	}
	if _, err := time.Parse("2006-01-02", l.Date); err != nil {
		return Record{}, errors.New("analytics: line: bad date")
	}
	if len(l.Record) > maxLineBytes {
		return Record{}, errors.New("analytics: line: the record is over 64 KiB")
	}
	dec := json.NewDecoder(bytes.NewReader(l.Record))
	dec.UseNumber()
	var rec Record
	if err := dec.Decode(&rec); err != nil {
		return Record{}, fmt.Errorf("analytics: line: the record does not parse: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return Record{}, errors.New("analytics: line: more than one value")
	}
	switch {
	case rec.K != "p" && rec.K != "e":
		return Record{}, errors.New("analytics: line: kind is not p or e")
	case rec.S != "srv" && rec.S != "js":
		return Record{}, errors.New("analytics: line: source is not srv or js")
	case rec.Vi != "":
		return Record{}, errors.New("analytics: line: a visit id is the import's")
	case rec.Vr != "" && !variantRe.MatchString(rec.Vr):
		return Record{}, errors.New("analytics: line: the variant is no version of a test")
	}
	return rec, nil
}

// AddLine queues a line another node encoded, without ever blocking, on the
// queue Add uses, so Run and Flush store both alike: the line's source class
// (Record.S) takes its place under that class's daily cap and byte budget,
// the free-space floor holds, and it is written under the site's stats lock
// that never creates a site.
//
// The writer checks it again before its date names a file, and drops it
// when it fails, or when it is dated after tomorrow in UTC (no site's local
// date is ever later, and a day file from the future would outlive every
// retention) or before lineMaxAge (each date has caps and a byte budget of its
// own, so a node that could choose any would have no budget). It applies the exact cleaners again (reclean) and stores the
// record re-encoded through Record, so a field Record does not know is never
// stored. It returns false, and counts the line as dropped, when the queue
// is full.
//
// AddLine takes ownership of the line: the writer reads l.Record later, on
// its own goroutine, so the caller must not change those bytes afterwards
// (json.Unmarshal gives every RawMessage its own copy).
func (r *Recorder) AddLine(l Line) bool {
	return r.enqueue(job{line: &l})
}

// lineMaxAge is how many days back, in UTC, another node's line may be dated:
// yesterday is a site's local day still, and the rest is for lines that waited
// on a node cut off from the writer.
const lineMaxAge = 3

// takeLine is the writer's half of AddLine: the line checked again, held to
// the date window, cleaned again and re-encoded, with its batch and cap
// class. A skipped line is logged without anything it holds.
func (r *Recorder) takeLine(l Line) (batchKey, batchLine, bool) {
	rec, err := parseLine(l)
	if err != nil {
		r.c.Log.Warn("analytics: a line from another node is invalid, dropped", "err", err)
		return batchKey{}, batchLine{}, false
	}
	if l.Date > r.c.Now().UTC().AddDate(0, 0, 1).Format("2006-01-02") {
		r.c.Log.Warn("analytics: a line from another node is dated after tomorrow, dropped", "site", l.ViewID)
		return batchKey{}, batchLine{}, false
	}
	if l.Date < r.c.Now().UTC().AddDate(0, 0, -lineMaxAge).Format("2006-01-02") {
		r.c.Log.Warn("analytics: a line from another node is dated too long ago, dropped", "site", l.ViewID)
		return batchKey{}, batchLine{}, false
	}
	if !reclean(&rec) {
		r.c.Log.Warn("analytics: a line from another node is an event without a valid name, dropped", "site", l.ViewID)
		return batchKey{}, batchLine{}, false
	}
	b, err := encodeLine(rec)
	if err != nil {
		r.c.Log.Warn("analytics: a line from another node is not encodable, dropped", "site", l.ViewID, "err", err)
		return batchKey{}, batchLine{}, false
	}
	return batchKey{l.ViewID, l.Date}, batchLine{line: b, js: rec.S == "js"}, true
}

// reclean applies again, to a line another node sent, the cleaners that are
// exact and idempotent, so a peer on another build cannot store what this
// one never would: q keeps no click id (never by value), ck names only known
// click ids, an event's name and data are what CleanEvent leaves, and a page
// view carries no event fields. An honest line comes out unchanged, so its
// bytes stay the single instance's. The referrer and the path are not
// cleaned again: CleanReferrer is not idempotent (a "%3F" decoded in the
// path, a second "www."), and neither is CleanPath's byte cut once an
// invalid byte became U+FFFD on the wire; the 64 KiB line cap bounds them.
// It is false for an event whose name CleanEvent refuses.
func reclean(rec *Record) bool {
	for _, id := range ClickIDs {
		delete(rec.Q, id)
	}
	rec.Ck = slices.DeleteFunc(rec.Ck, func(n string) bool { return !slices.Contains(ClickIDs, n) })
	if rec.K != "e" {
		rec.N, rec.D = "", nil
		return true
	}
	var ok bool
	rec.N, rec.D, ok = CleanEvent(rec.N, rec.D)
	return ok
}
