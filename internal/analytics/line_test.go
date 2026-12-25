package analytics

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// A hit is encoded on the node that saw it, and only the line travels: a
// line carries neither the visitor's IP nor the user agent, only what the
// single instance stores.

// plantedSalt is what plantSalt writes.
var plantedSalt = bytes.Repeat([]byte{1}, 32)

func saltFunc(b []byte) func(string) ([]byte, error) {
	return func(string) ([]byte, error) { return b, nil }
}

// encodeOK is r.Encode with the planted salt; the hit must count.
func encodeOK(t *testing.T, r *Recorder, h Hit) Line {
	t.Helper()
	l, err := r.Encode(h, saltFunc(plantedSalt))
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	return l
}

// withField is l with one field of its record set (or removed, for nil).
func withField(t *testing.T, l Line, key string, v any) Line {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(l.Record, &m); err != nil {
		t.Fatal(err)
	}
	if v == nil {
		delete(m, key)
	} else {
		m[key] = v
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	l.Record = b
	return l
}

func TestEncodeCarriesNoIPOrUA(t *testing.T) {
	e := newRecorderEnv(t)
	r := e.recorder(100)
	const ip, ua = "203.0.113.7", "Mozilla/5.0 (X11; Linux x86_64) Firefox/140.0"
	h := pageHit()
	h.IP, h.UA = ip, ua
	salt := bytes.Repeat([]byte{7}, 32)
	var asked []string
	l, err := r.Encode(h, func(d string) ([]byte, error) {
		asked = append(asked, d)
		return salt, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if l.ViewID != testView || l.Date != "2026-11-04" || len(asked) != 1 || asked[0] != "2026-11-04" {
		t.Fatalf("line %s %s, salt asked for %v", l.ViewID, l.Date, asked)
	}
	wire, err := json.Marshal(l)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{ip, ua, "203.0.113", "Firefox/140", "x86_64"} {
		if bytes.Contains(wire, []byte(s)) {
			t.Errorf("the line carries %q: %s", s, wire)
		}
	}
	var rec Record
	if err := json.Unmarshal(l.Record, &rec); err != nil {
		t.Fatal(err)
	}
	if want := VisitorID(salt, testView, ip, ua); rec.V != want {
		t.Errorf("V = %q, want %q", rec.V, want)
	}
	if rec.B != "Firefox" || rec.O != "Linux" || rec.K != "p" || rec.S != "srv" || rec.P != "/pricing" {
		t.Errorf("record = %+v", rec)
	}
	if err := CheckLine(l); err != nil {
		t.Errorf("an encoded line fails CheckLine: %v", err)
	}
	// The salt came from the caller: the recorder's own salts are untouched.
	if fileExists(filepath.Join(e.data, "analytics", "salts")) {
		t.Error("Encode with a given salt created analytics/salts")
	}
}

// parityHits cover every field a recorded line can carry, numbers whose text
// a float64 would change, characters JSON escapes, and a site's own date.
func parityHits(t *testing.T) []Hit {
	t.Helper()
	vienna, err := time.LoadLocation("Europe/Vienna")
	if err != nil {
		t.Fatal(err)
	}
	page := pageHit()
	page.IP = "81.2.69.142"
	page.RawQuery = "utm_source=news&gclid=SECRET&ref=x"
	page.ExtraQuery = []string{"ref"}
	page.Referrer = "https://www.news.example/story?id=1"
	page.Own = []string{"shop.example"}
	page.Language = "de-AT"

	event := scriptHit()
	event.Kind, event.Name = "e", "signup <b>"
	event.IP = "81.2.69.142"
	event.UA = "Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Mobile/15E148 Safari/604.1"
	event.Title, event.Screen, event.Tag = "A"+string(rune(0x2028))+"B <x> & \"q\"", "390x844", "spring"
	event.Data = map[string]any{
		"plan":  "pro <b>",
		"big":   int64(9007199254740993),
		"price": json.Number("12.50"),
		"f":     0.1,
		"n":     float64(3),
		"ok":    true,
		"drop":  map[string]any{"x": 1},
	}

	page.Variant, event.Variant = "k3x9ab:a", "k3x9ab:b"

	late := pageHit()
	late.Time, late.TZ = time.Date(2026, 11, 4, 23, 30, 0, 0, time.UTC), vienna // 2026-11-05 in Vienna
	late.RawPath = "/late"

	return []Hit{page, event, late}
}

func TestEncodeThenAddLineEqualsAdd(t *testing.T) {
	g, err := OpenGeo("testdata/geo-test.mmdb")
	if err != nil {
		t.Fatal(err)
	}
	newRec := func(e *recorderEnv) *Recorder {
		return NewRecorder(RecorderConfig{
			DailyCap: 100, Salts: NewSalts(e.data), Geo: g, WithSite: e.withSite,
			Now: onTestDay, Log: slog.New(slog.DiscardHandler),
		})
	}
	dates := []string{"2026-11-04", "2026-11-05"}

	// The single instance: Add, with its own salts.
	single := newRecorderEnv(t)
	singleDir := single.site(t, testView)
	for _, d := range dates {
		plantSalt(t, single.data, d)
	}
	one := newRec(single)
	for _, h := range parityHits(t) {
		if !one.Add(h) {
			t.Fatal("Add refused")
		}
	}
	one.Flush()

	// The cluster: a follower encodes with the same salt, the line crosses
	// the wire as JSON, and the writer stores it.
	follower := newRecorderEnv(t)
	enc := newRec(follower)
	writer := newRecorderEnv(t)
	writerDir := writer.site(t, testView)
	w := newRec(writer)
	for _, h := range parityHits(t) {
		l := encodeOK(t, enc, h)
		wire, err := json.Marshal(l)
		if err != nil {
			t.Fatal(err)
		}
		var got Line
		if err := json.Unmarshal(wire, &got); err != nil {
			t.Fatal(err)
		}
		if err := CheckLine(got); err != nil {
			t.Fatalf("CheckLine: %v", err)
		}
		if !w.AddLine(got) {
			t.Fatal("AddLine refused")
		}
	}
	w.Flush()

	for _, d := range dates {
		want, err := os.ReadFile(DayFile(singleDir, d))
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(DayFile(writerDir, d))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s differs:\nAdd:     %s\nAddLine: %s", d, want, got)
		}
	}
	// The fixture means what it says: London, a kept query, an event's
	// numbers as they came, and every hit stored.
	if n := len(readLines(t, DayFile(singleDir, "2026-11-04"))) + len(readLines(t, DayFile(singleDir, "2026-11-05"))); n != 3 {
		t.Fatalf("the single instance stored %d lines, want 3", n)
	}
	raw, _ := os.ReadFile(DayFile(singleDir, "2026-11-04"))
	escapedLS := string([]byte{92, 'u', '2', '0', '2', '8'}) // the JSON escape of U+2028, which even an unescaped line keeps
	for _, s := range []string{`"c":"GB"`, `"ref":"x"`, `9007199254740993`, `12.50`, `pro <b>`, escapedLS, `"vr":"k3x9ab:a"`, `"vr":"k3x9ab:b"`} {
		if !bytes.Contains(raw, []byte(s)) {
			t.Errorf("the fixture's line lacks %s: %s", s, raw)
		}
	}
	// Neither the follower nor the writer made a salt of its own.
	for _, e := range []*recorderEnv{follower, writer} {
		if fileExists(filepath.Join(e.data, "analytics", "salts")) {
			t.Error("a cluster node created analytics/salts")
		}
	}
}

func TestEncodeAsksTheSaltLast(t *testing.T) {
	e := newRecorderEnv(t)
	dir := e.site(t, testView)
	r := e.recorder(100)
	asked := 0
	salt := func(string) ([]byte, error) { asked++; return plantedSalt, nil }

	missing := pageHit()
	missing.PageCheck = func() bool { return false }
	otherKind := pageHit()
	otherKind.Kind = "x"
	for _, h := range []Hit{missing, otherKind} {
		if _, err := r.Encode(h, salt); !errors.Is(err, ErrNotCounted) {
			t.Fatalf("Encode(kind %q) = %v, want ErrNotCounted", h.Kind, err)
		}
	}
	if asked != 0 {
		t.Fatalf("the salt was asked %d times for hits that do not count", asked)
	}

	// The page check runs, then the salt is asked.
	var order []string
	h := pageHit()
	h.PageCheck = func() bool { order = append(order, "page"); return true }
	if _, err := r.Encode(h, func(string) ([]byte, error) {
		order = append(order, "salt")
		return plantedSalt, nil
	}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(order, ",") != "page,salt" {
		t.Fatalf("order = %v", order)
	}

	// A single instance fed only hits that do not count creates no salt.
	r.Add(missing)
	r.Add(otherKind)
	r.Flush()
	if fileExists(filepath.Join(e.data, "analytics", "salts")) {
		t.Fatal("hits that do not count created analytics/salts")
	}
	if fileExists(DayFile(dir, "2026-11-04")) {
		t.Fatal("hits that do not count were stored")
	}
}

func TestEncodePassesTheSaltError(t *testing.T) {
	e := newRecorderEnv(t)
	r := e.recorder(100)
	_, err := r.Encode(pageHit(), func(string) ([]byte, error) { return nil, ErrNoSalt })
	if !errors.Is(err, ErrNoSalt) || errors.Is(err, ErrNotCounted) {
		t.Fatalf("err = %v, want ErrNoSalt", err)
	}
	disk := errors.New("disk on fire")
	if _, err := r.Encode(pageHit(), func(string) ([]byte, error) { return nil, disk }); err != disk {
		t.Fatalf("err = %v, want the salt's own error unchanged", err)
	}
}

// A panic in Encode (here the caller's page check) is an error, and names
// neither the IP nor the user agent.
func TestEncodeRecoversAPanic(t *testing.T) {
	e := newRecorderEnv(t)
	r := e.recorder(100)
	h := pageHit()
	h.PageCheck = func() bool { panic("page check exploded") }
	_, err := r.Encode(h, saltFunc(plantedSalt))
	if err == nil || errors.Is(err, ErrNotCounted) || !strings.Contains(err.Error(), "page check exploded") {
		t.Fatalf("err = %v", err)
	}
	if s := err.Error(); strings.Contains(s, testIP) || strings.Contains(s, "RecorderTestAgent") {
		t.Fatalf("the error names the visitor: %s", s)
	}
}

func TestCheckLine(t *testing.T) {
	e := newRecorderEnv(t)
	valid := encodeOK(t, e.recorder(100), pageHit())
	if err := CheckLine(valid); err != nil {
		t.Fatalf("a valid line: %v", err)
	}
	ev := scriptHit()
	ev.Kind, ev.Name = "e", "signup"
	if err := CheckLine(encodeOK(t, e.recorder(100), ev)); err != nil {
		t.Fatalf("a valid event line: %v", err)
	}

	view := func(id string) Line { l := valid; l.ViewID = id; return l }
	date := func(d string) Line { l := valid; l.Date = d; return l }
	record := func(raw string) Line { l := valid; l.Record = json.RawMessage(raw); return l }
	bad := map[string]Line{
		"view id upper case": view(strings.ToUpper(testView)),
		"view id short":      view(testView[:25]),
		"view id with a 1":   view("1" + testView[1:]),
		"date 2026-1-1":      date("2026-1-1"),
		"date 2026-13-01":    date("2026-13-01"),
		"date a path":        date("../../x"),
		"source um":          withField(t, valid, "s", "um"),
		"no source":          withField(t, valid, "s", nil),
		"vi set":             withField(t, valid, "vi", "abc"),
		"vr set":             withField(t, valid, "vr", "b"),
		"VI set":             withField(t, valid, "VI", "abc"),
		"kind x":             withField(t, valid, "k", "x"),
		"no kind":            withField(t, valid, "k", nil),
		"t a string":         withField(t, valid, "t", "now"),
		"not json":           record("not json"),
		"no record":          record(""),
		"null record":        record("null"),
		"an array":           record(`[{"k":"p","s":"srv"}]`),
		"two records":        record(`{"k":"p","s":"srv"} {"k":"p","s":"srv"}`),
	}
	for name, l := range bad {
		if err := CheckLine(l); err == nil {
			t.Errorf("%s: CheckLine passed it", name)
		}
	}

	// A field Record does not know is no reason to refuse the line, and is
	// never stored.
	smuggled := withField(t, withField(t, valid, "ip", "1.2.3.4"), "ua", "SmuggledAgent/1")
	if err := CheckLine(smuggled); err != nil {
		t.Fatalf("a line with unknown fields: %v", err)
	}
	dir := e.site(t, testView)
	r := e.recorder(100)
	if !r.AddLine(smuggled) {
		t.Fatal("AddLine refused")
	}
	r.Flush()
	raw, err := os.ReadFile(DayFile(dir, "2026-11-04"))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{`"ip"`, "1.2.3.4", `"ua"`, "SmuggledAgent"} {
		if bytes.Contains(raw, []byte(s)) {
			t.Fatalf("the stored line holds %s: %s", s, raw)
		}
	}
	if recs, _ := ReadDay(dir, "2026-11-04"); len(recs) != 1 || recs[0].P != "/pricing" {
		t.Fatalf("records = %+v", recs)
	}
}

// badVariants are no version of a test: none may reach a day file.
var badVariants = []string{"a", "b", "k3x9ab", "k3x9ab:", ":b", "k3x9a:b", "k3x9abc:b", "K3X9AB:b", "k3x9ab:B", "k3x9ab:1",
	"k3x9ab:bb", "k3x9ab:b\n", " k3x9ab:b", "k3x9ab:b k3x9ab:b", "203.0.113.7", "<b>", ctlChar}

func TestEncodeStoresTheVersionOfATest(t *testing.T) {
	e := newRecorderEnv(t)
	r := e.recorder(100)
	event := scriptHit()
	event.Kind, event.Name = "e", "signup"
	encoded := func(h Hit, variant string) Record {
		t.Helper()
		h.Variant = variant
		l := encodeOK(t, r, h) // whatever the variant, the hit counts
		if err := CheckLine(l); err != nil {
			t.Fatalf("variant %q: CheckLine: %v", variant, err)
		}
		if holds := bytes.Contains(l.Record, []byte(`"vr"`)); holds != (variant == "k3x9ab:a" || variant == "k3x9ab:b") {
			t.Errorf("variant %q is stored as %s", variant, l.Record)
		}
		var rec Record
		if err := json.Unmarshal(l.Record, &rec); err != nil {
			t.Fatal(err)
		}
		return rec
	}
	for _, h := range []Hit{pageHit(), scriptHit(), event} {
		plain := encoded(h, "")
		for _, v := range []string{"k3x9ab:a", "k3x9ab:b"} {
			got := encoded(h, v)
			if got.Vr != v {
				t.Errorf("%s from %s: vr = %q, want %q", h.Kind, h.Source, got.Vr, v)
			}
			if got.Vr = ""; !reflect.DeepEqual(got, plain) {
				t.Errorf("the version changed the rest of the record:\n%+v\n%+v", got, plain)
			}
		}
		for _, v := range badVariants {
			if got := encoded(h, v); !reflect.DeepEqual(got, plain) {
				t.Errorf("variant %q: record = %+v, want the one without a variant", v, got)
			}
		}
	}
}

func TestCheckLineKnowsAVersionByItsShape(t *testing.T) {
	e := newRecorderEnv(t)
	dir := e.site(t, testView)
	r := e.recorder(100)
	valid := encodeOK(t, r, pageHit())
	for _, v := range badVariants {
		if err := CheckLine(withField(t, valid, "vr", v)); err == nil {
			t.Errorf("CheckLine passed vr %q", v)
		} else if strings.Contains(err.Error(), "k3x9") {
			t.Errorf("the error quotes the line: %v", err)
		}
	}
	for _, v := range []any{1, true, []any{"k3x9ab:b"}} {
		if err := CheckLine(withField(t, valid, "vr", v)); err == nil {
			t.Errorf("CheckLine passed vr %v", v)
		}
	}
	h := pageHit()
	h.Variant = "k3x9ab:b"
	stamped := encodeOK(t, r, h)
	if err := CheckLine(stamped); err != nil {
		t.Fatalf("a line with a version: %v", err)
	}
	if !r.AddLine(stamped) {
		t.Fatal("AddLine refused")
	}
	r.Flush()
	raw, err := os.ReadFile(DayFile(dir, "2026-11-04"))
	if err != nil {
		t.Fatal(err)
	}
	if want := append(bytes.Clone(stamped.Record), '\n'); !bytes.Contains(want, []byte(`"vr":"k3x9ab:b"`)) || !bytes.Equal(raw, want) {
		t.Fatalf("stored:\n%s\nsent:\n%s", raw, want)
	}
}

func TestAddLineCapsByClass(t *testing.T) {
	e := newRecorderEnv(t)
	dir := e.site(t, testView)
	r := e.recorder(2)
	js := encodeOK(t, r, scriptHit())
	srv := encodeOK(t, r, pageHit())
	for _, l := range []Line{js, js, js, srv} {
		if !r.AddLine(l) {
			t.Fatal("AddLine refused")
		}
	}
	r.Flush()
	if n := sourceCounts(t, dir, "2026-11-04"); n["js"] != 2 || n["srv"] != 1 || len(n) != 2 {
		t.Fatalf("records = %v; want js 2, srv 1", n)
	}
	b, err := os.ReadFile(filepath.Join(dir, "analytics", "events", "2026-11-04.over"))
	if err != nil || strings.TrimSpace(string(b)) != "1" {
		t.Fatalf(".over = %q, %v; want 1", b, err)
	}
}

// A line goes the writer's whole way: the byte budget, the free-space floor,
// the site's stats lock that never creates a site, and a second check of its
// own, because the date names a file.
func TestAddLineGoesThroughTheWritersBounds(t *testing.T) {
	e := newRecorderEnv(t)
	dir := e.site(t, testView)
	l := encodeOK(t, e.recorder(100), pageHit())
	size := int64(len(l.Record)) + 1

	// The byte budget: room for two lines.
	r := e.recorderWith(1000, 2*size+1, nil, onTestDay)
	for range 3 {
		r.AddLine(l)
	}
	r.Flush()
	if n := sourceCounts(t, dir, "2026-11-04"); n["srv"] != 2 {
		t.Fatalf("under a budget of two lines: %v", n)
	}

	// Below the free-space floor nothing is written.
	floor := e.recorderWith(1000, 0, func() (uint64, error) { return 1 << 20, nil }, onTestDay)
	next := l
	next.Date = "2026-11-06"
	floor.AddLine(next)
	floor.Flush()
	if fileExists(DayFile(dir, "2026-11-06")) || fileExists(filepath.Join(dir, "analytics", "events", "2026-11-06.over")) {
		t.Fatal("a line was written below the free-space floor")
	}

	// A site that does not exist gets no folder.
	r2 := e.recorder(100)
	gone := l
	gone.ViewID = "bbbbbbbbbbbbbbbbbbbbbbbbbb"
	r2.AddLine(gone)
	// An unchecked line is checked again before its date names a file.
	escape := l
	escape.Date = "../../../escaped"
	r2.AddLine(escape)
	vi := withField(t, l, "vi", "imported")
	vi.Date = "2026-11-07"
	r2.AddLine(vi)
	r2.Flush()
	if fileExists(filepath.Join(e.sites, gone.ViewID)) {
		t.Fatal("a folder was created for an unknown site")
	}
	if fileExists(DayFile(dir, "2026-11-07")) {
		t.Fatal("a line with a visit id was stored")
	}
	var found []string
	filepath.WalkDir(e.data, func(p string, d os.DirEntry, err error) error {
		if err == nil && strings.Contains(d.Name(), "escaped") {
			found = append(found, p)
		}
		return nil
	})
	if len(found) != 0 {
		t.Fatalf("a line's date named a file: %v", found)
	}
}

// AddLine shares Add's queue: a full queue refuses it and counts the drop,
// and a running writer stores it on Flush.
func TestAddLineSharesTheQueue(t *testing.T) {
	e := newRecorderEnv(t)
	dir := e.site(t, testView)
	r := e.recorder(100000)
	l := encodeOK(t, r, pageHit())
	for range recorderBuffer {
		if !r.Add(pageHit()) {
			t.Fatal("Add refused before the queue was full")
		}
	}
	if r.AddLine(l) {
		t.Fatal("AddLine queued past a full queue")
	}
	if r.Dropped() != 1 {
		t.Fatalf("Dropped = %d, want 1", r.Dropped())
	}
	r.Flush()

	_, stop := startRun(t, r)
	defer stop()
	if !r.AddLine(l) {
		t.Fatal("AddLine refused an empty queue")
	}
	r.Flush()
	if n := len(readLines(t, DayFile(dir, "2026-11-04"))); n != recorderBuffer+1 {
		t.Fatalf("lines = %d, want %d", n, recorderBuffer+1)
	}
}

// Characters a line can carry only escaped: one byte in, six on disk.
var (
	ctlChar    = string([]byte{1})    // stored as \u0001
	invalidUTF = string([]byte{0xff}) // stored as � by a single instance
)

// textLog is a text logger into buf without the time attribute, so a test
// can say what a log line must not hold.
func textLog(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey && len(groups) == 0 {
				return slog.Attr{}
			}
			return a
		},
	}))
}

// The writer skips a line dated after tomorrow in UTC (no site's local date
// is ever later; a future day file would outlive retention), and logs the
// skip without the line. CheckLine still passes it: one such line never
// costs a follower its whole batch.
// So does one dated further back than a line can have waited.
func TestAddLineHoldsTheDateWindow(t *testing.T) {
	e := newRecorderEnv(t)
	dir := e.site(t, testView)
	now := time.Date(2026, 11, 4, 23, 0, 0, 0, time.UTC)
	var logs bytes.Buffer
	r := NewRecorder(RecorderConfig{
		DailyCap: 100, Salts: NewSalts(e.data), WithSite: e.withSite,
		Now: func() time.Time { return now }, Log: textLog(&logs),
	})
	l := encodeOK(t, r, pageHit())
	var rec Record
	if err := json.Unmarshal(l.Record, &rec); err != nil {
		t.Fatal(err)
	}
	stored := map[string]bool{"2020-02-29": false, "2026-10-31": false, "2026-11-01": true, "2026-11-03": true, "2026-11-04": true, "2026-11-05": true, "2026-11-06": false, "9999-12-31": false}
	for _, d := range []string{"2020-02-29", "2026-10-31", "2026-11-01", "2026-11-03", "2026-11-04", "2026-11-05", "2026-11-06", "9999-12-31"} {
		at := l
		at.Date = d
		if err := CheckLine(at); err != nil {
			t.Fatalf("CheckLine(%s): %v; the window is the writer's, never the batch's", d, err)
		}
		r.AddLine(at)
	}
	r.Flush()
	for d, want := range stored {
		if got := fileExists(DayFile(dir, d)); got != want {
			t.Errorf("%s: stored = %v, want %v", d, got, want)
		}
		if fileExists(filepath.Join(dir, "analytics", "events", d+".over")) {
			t.Errorf("%s: a skipped line was counted as over the cap", d)
		}
	}
	out := logs.String()
	if n := strings.Count(out, "dated after tomorrow"); n != 2 {
		t.Fatalf("logged %d skips, want 2: %s", n, out)
	}
	if n := strings.Count(out, "dated too long ago"); n != 2 {
		t.Fatalf("logged %d old lines, want 2: %s", n, out)
	}
	for _, s := range []string{"9999", "2026-11-06", rec.V, "/pricing", "shop.example", "news", "Chrome"} {
		if strings.Contains(out, s) {
			t.Errorf("the skip's log holds %q: %s", s, out)
		}
	}
}

// Encode refuses a salt that is not exactly 32 bytes: an empty or short one
// would make the visitor id an unsalted hash that can be searched back to
// the IP. The salt store a single instance uses only ever yields 32 bytes.
func TestEncodeRefusesASaltNotOf32Bytes(t *testing.T) {
	e := newRecorderEnv(t)
	r := e.recorder(100)
	for _, s := range [][]byte{nil, {}, []byte("SALTSALTSALTSALT"), bytes.Repeat([]byte("S"), 33)} {
		_, err := r.Encode(pageHit(), saltFunc(s))
		if err == nil || errors.Is(err, ErrNotCounted) {
			t.Fatalf("a %d-byte salt: err = %v", len(s), err)
		}
		if msg := err.Error(); strings.Contains(msg, "SALT") || strings.Contains(msg, "SS") {
			t.Fatalf("the error holds salt bytes: %s", msg)
		}
	}
	if _, err := r.Encode(pageHit(), saltFunc(plantedSalt)); err != nil {
		t.Fatalf("a 32-byte salt: %v", err)
	}

	// A short salt file is never handed out: a writer replaces it with 32
	// new bytes, a read-only node has no salt.
	for _, readOnly := range []bool{false, true} {
		dir := t.TempDir()
		path := saltPath(dir, "2026-11-04")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("SALTSALTSALTSALT"), 0o600); err != nil {
			t.Fatal(err)
		}
		s := NewSalts(dir)
		s.SetReadOnly(func() bool { return readOnly })
		b, err := s.For("2026-11-04")
		switch {
		case readOnly && !errors.Is(err, ErrNoSalt):
			t.Fatalf("read-only over a short salt file: %d bytes, %v", len(b), err)
		case !readOnly && (err != nil || len(b) != 32):
			t.Fatalf("over a short salt file: %d bytes, %v", len(b), err)
		}
	}
}

// One refused line costs a follower its whole batch, so the cap must sit
// above anything a single instance writes. This hit is worse than any honest
// one: every field at its cleaner's bound, every character one that is
// stored escaped, and more than an 8 KiB beacon could carry.
func TestWorstHonestLineFitsTheCap(t *testing.T) {
	g, err := OpenGeo("testdata/geo-test.mmdb")
	if err != nil {
		t.Fatal(err)
	}
	e := newRecorderEnv(t)
	dir := e.site(t, testView)
	r := NewRecorder(RecorderConfig{DailyCap: 100, Salts: NewSalts(e.data), Geo: g, WithSite: e.withSite, Now: onTestDay, Log: slog.New(slog.DiscardHandler)})
	h := scriptHit()
	h.Kind, h.IP = "e", "81.2.69.142"
	h.Address = strings.Repeat("a", 253) + "/" + strings.Repeat("p", 300)
	h.RawPath = "/" + strings.Repeat(ctlChar, 400)                        // cut at 300 bytes
	h.Referrer = "https://ref.example/" + strings.Repeat(invalidUTF, 300) // cut at 200 runes
	h.Title, h.Tag, h.Name = strings.Repeat(ctlChar, 300), strings.Repeat(ctlChar, 100), strings.Repeat(ctlChar, 50)
	h.Language, h.Screen = strings.Repeat("a", 35), "99999x99999"
	h.Variant = "k3x9ab:b"
	// The five utm_* and the 20 extra names a site may keep (50 characters
	// each), every value past its 100 runes, and every click id.
	q := url.Values{}
	long := strings.Repeat(ctlChar, 150)
	for _, n := range utmNames {
		q.Set(n, long)
	}
	for i := range 20 {
		name := fmt.Sprintf("%02d", i) + strings.Repeat("q", 48)
		h.ExtraQuery = append(h.ExtraQuery, name)
		q.Set(name, long)
	}
	for _, id := range ClickIDs {
		q.Set(id, "x")
	}
	h.RawQuery = q.Encode()
	// 20 properties, keys of 50 runes and values past their 200.
	h.Data = map[string]any{}
	for i := range 20 {
		h.Data[fmt.Sprintf("%02d", i)+strings.Repeat(ctlChar, 48)] = strings.Repeat(ctlChar, 300)
	}

	l := encodeOK(t, r, h)
	if n := len(l.Record); n > 64<<10 || n < 40<<10 {
		t.Fatalf("the worst line is %d bytes; want it under the 64 KiB cap and the fixture over 40 KiB", n)
	}
	if err := CheckLine(l); err != nil {
		t.Fatalf("CheckLine refused the worst honest line: %v", err)
	}
	if !r.AddLine(l) {
		t.Fatal("AddLine refused")
	}
	r.Flush()
	if recs, _ := ReadDay(dir, "2026-11-04"); len(recs) != 1 || len(recs[0].D) != 20 || len(recs[0].Q) != 25 || recs[0].Vr != "k3x9ab:b" {
		t.Fatalf("the worst line was not stored whole: %d records", len(recs))
	}
}

func TestCheckLineCapsTheRecordAt64KiB(t *testing.T) {
	e := newRecorderEnv(t)
	valid := encodeOK(t, e.recorder(100), pageHit())
	n := 64<<10 - len(withField(t, valid, "ti", "x").Record) + 1
	at := withField(t, valid, "ti", strings.Repeat("x", n))
	if len(at.Record) != 64<<10 {
		t.Fatalf("fixture: %d bytes", len(at.Record))
	}
	if err := CheckLine(at); err != nil {
		t.Fatalf("a record of exactly 64 KiB: %v", err)
	}
	if err := CheckLine(withField(t, valid, "ti", strings.Repeat("x", n+1))); err == nil {
		t.Fatal("a record one byte over 64 KiB passed")
	}
}

// The writer applies the exact cleaners again, so a peer on another build
// cannot store a click id's value, an unknown click-id name, event data
// CleanEvent would drop, or event fields on a page view.
func TestAddLineCleansAPeersFieldsAgain(t *testing.T) {
	e := newRecorderEnv(t)
	dir := e.site(t, testView)
	r := e.recorder(100)

	page := encodeOK(t, r, pageHit())
	page = withField(t, page, "q", map[string]any{"utm_source": "news", "gclid": "SECRETCLICK", "fbclid": "SECRETFB"})
	page = withField(t, page, "ck", []any{"gclid", "evilclid", "GCLID"})
	page = withField(t, page, "n", "SECRETNAME")
	page = withField(t, page, "d", map[string]any{"plan": "SECRETDATA"})

	ev := scriptHit()
	ev.Kind, ev.Name, ev.Data = "e", "signup", map[string]any{"plan": "pro"}
	event := withField(t, encodeOK(t, r, ev), "d", map[string]any{
		"plan": "pro", "nested": map[string]any{"x": "SECRETNESTED"}, "list": []any{"SECRETLIST"}, "nothing": nil,
	})
	noName := withField(t, event, "n", "")
	longName := withField(t, event, "n", strings.Repeat("N", 51))

	for _, l := range []Line{page, event, noName, longName} {
		if err := CheckLine(l); err != nil {
			t.Fatalf("CheckLine: %v", err)
		}
		r.AddLine(l)
	}
	r.Flush()
	raw, err := os.ReadFile(DayFile(dir, "2026-11-04"))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"SECRET", "evilclid", "GCLID", `"nothing"`, "NNNN"} {
		if bytes.Contains(raw, []byte(s)) {
			t.Errorf("the day file holds %s: %s", s, raw)
		}
	}
	recs, err := ReadDay(dir, "2026-11-04")
	if err != nil || len(recs) != 2 {
		t.Fatalf("records = %d, %v; want the page view and the named event", len(recs), err)
	}
	p, ee := recs[0], recs[1]
	if !reflect.DeepEqual(p.Q, map[string]string{"utm_source": "news"}) || !reflect.DeepEqual(p.Ck, []string{"gclid"}) || p.N != "" || p.D != nil {
		t.Errorf("page view = %+v", p)
	}
	if ee.N != "signup" || !reflect.DeepEqual(ee.D, map[string]any{"plan": "pro"}) {
		t.Errorf("event = %+v", ee)
	}
}

// Invalid UTF-8 becomes U+FFFD on both paths, and both read back as the
// same record. The writer stores the 3 bytes of U+FFFD it decoded. A single
// instance stores the same since Go 1.27 (encoding/json on v2), the 6-byte
// escape \ufffd before; either way the writer's line is never the longer one.
func TestInvalidUTF8ReadsBackTheSame(t *testing.T) {
	hits := func() []Hit {
		page := pageHit()
		page.RawPath = "/a" + invalidUTF + "b"
		page.Referrer = "https://ref.example/x" + invalidUTF
		ev := scriptHit()
		ev.Kind, ev.Name, ev.Title = "e", "sign"+invalidUTF, "t"+invalidUTF
		ev.Data = map[string]any{"k" + invalidUTF: "v" + invalidUTF}
		return []Hit{page, ev}
	}
	single := newRecorderEnv(t)
	singleDir := single.site(t, testView)
	plantSalt(t, single.data, "2026-11-04")
	one := single.recorder(100)
	for _, h := range hits() {
		one.Add(h)
	}
	one.Flush()

	enc := newRecorderEnv(t).recorder(100)
	writer := newRecorderEnv(t)
	writerDir := writer.site(t, testView)
	w := writer.recorder(100)
	for _, h := range hits() {
		wire, err := json.Marshal(encodeOK(t, enc, h))
		if err != nil {
			t.Fatal(err)
		}
		var l Line
		if err := json.Unmarshal(wire, &l); err != nil {
			t.Fatal(err)
		}
		w.AddLine(l)
	}
	w.Flush()

	want, err1 := ReadDay(singleDir, "2026-11-04")
	got, err2 := ReadDay(writerDir, "2026-11-04")
	if err1 != nil || err2 != nil || len(want) != 2 || !reflect.DeepEqual(got, want) {
		t.Fatalf("records differ (%v, %v):\nAdd:     %+v\nAddLine: %+v", err1, err2, want, got)
	}
	if want[0].P != "/a�b" || want[1].N != "sign�" {
		t.Fatalf("the fixture's invalid byte did not become U+FFFD: %q %q", want[0].P, want[1].N)
	}
	a, _ := os.ReadFile(DayFile(singleDir, "2026-11-04"))
	b, _ := os.ReadFile(DayFile(writerDir, "2026-11-04"))
	escaped := []byte{92, 'u', 'f', 'f', 'f', 'd'}
	if bytes.Contains(b, escaped) || !bytes.Contains(b, []byte("�")) || len(b) > len(a) {
		t.Fatalf("the writer's line is not the 3-byte U+FFFD, or is longer:\nAdd:     %s\nAddLine: %s", a, b)
	}
	if !bytes.Contains(a, escaped) && !bytes.Contains(a, []byte("�")) {
		t.Fatalf("the single instance's line holds no U+FFFD:\nAdd: %s", a)
	}
}

// A hit dropped for a reason other than "does not count" is logged with the
// site and the error, never the visitor's IP, user agent or any value of the
// hit.
func TestRecordLogsADroppedHitWithoutTheVisitor(t *testing.T) {
	e := newRecorderEnv(t)
	dir := e.site(t, testView)
	salts := NewSalts(e.data)
	salts.SetReadOnly(func() bool { return true }) // every salt is ErrNoSalt
	var logs bytes.Buffer
	r := NewRecorder(RecorderConfig{DailyCap: 100, Salts: salts, WithSite: e.withSite, Log: textLog(&logs)})
	h := pageHit()
	h.Referrer, h.Title, h.Language = "https://ref.example/SECRETREF", "SECRETTITLE", "de-AT"
	r.Add(h)
	r.Flush()
	out := logs.String()
	if !strings.Contains(out, "hit dropped") || !strings.Contains(out, testView) || !strings.Contains(out, ErrNoSalt.Error()) {
		t.Fatalf("log = %s", out)
	}
	for _, s := range []string{testIP, "203.0.113", "RecorderTestAgent", "Mozilla", "/pricing", "utm_source", "news", "SECRET", "shop.example", "de-AT"} {
		if strings.Contains(out, s) {
			t.Errorf("the log holds %q: %s", s, out)
		}
	}
	if fileExists(DayFile(dir, "2026-11-04")) {
		t.Fatal("a hit without a salt was stored")
	}
}
