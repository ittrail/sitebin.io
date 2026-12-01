package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// A name that is not valid
// UTF-8 crosses every JSON document as its exact bytes. encoding/json would
// turn each invalid byte into U+FFFD, and a follower would ask for (and
// write, and delete) another name than the writer's.

const latin1 = "caf\xe9.html" // café.html, as a legacy zip or an FTP client names it

// entryNoMethods is Entry without its JSON methods: what encoding/json made
// of an Entry before its own methods.
type entryNoMethods struct {
	Path   string    `json:"p"`
	Type   EntryType `json:"t"`
	Size   int64     `json:"s,omitempty"`
	Mtime  int64     `json:"m,omitempty"`
	Mode   uint32    `json:"o"`
	Target string    `json:"l,omitempty"`
	Site   string    `json:"i,omitempty"`
}

func TestEntryJSONLossless(t *testing.T) {
	entries := []Entry{
		{Path: "sites/x/files/" + latin1, Type: EntryFile, Size: 5, Mtime: 7, Mode: 0o644},
		{Path: "sites/x/files/l", Type: EntryLink, Mode: 0o777, Target: "../" + latin1},
		{Path: "sites/x/files/\xff\xfe/" + latin1, Type: EntryLink, Mode: 0o777, Target: "\x80"},
		{Path: "sites/x/files/ok <&> ü.html", Type: EntryFile, Size: 1, Mode: 0o600},
		{Path: "domain-index/a.example", Type: EntryIndex, Site: "aaaaaaaaaaaaaaaaaaaaaaaaaa"},
	}
	for _, e := range entries {
		b, err := json.Marshal(e)
		if err != nil {
			t.Fatalf("Marshal(%q): %v", e.Path, err)
		}
		var got Entry
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatalf("Unmarshal(%s): %v", b, err)
		}
		if got != e {
			t.Errorf("round trip of %q: %+v, want %+v (%s)", e.Path, got, e, b)
		}
		if !json.Valid(b) || bytes.ContainsRune(b, '�') {
			t.Errorf("%q encodes as %s", e.Path, b)
		}
	}
	// A valid name keeps the document it always had.
	valid := entries[3]
	var old bytes.Buffer
	enc := json.NewEncoder(&old)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(entryNoMethods(valid)); err != nil {
		t.Fatal(err)
	}
	var now bytes.Buffer
	enc = json.NewEncoder(&now)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(valid); err != nil {
		t.Fatal(err)
	}
	if now.String() != old.String() {
		t.Errorf("a valid entry's document changed:\n%s\nwant\n%s", now.String(), old.String())
	}
	// Inside a manifest, as the writer answers it.
	m := Manifest{Unit: "site/x", Exists: true, Entries: entries}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var back Manifest
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(back.Entries, m.Entries) || back.Digest() != m.Digest() {
		t.Errorf("a manifest's round trip lost bytes: %+v", back.Entries)
	}
}

func TestRawPathJSON(t *testing.T) {
	for _, s := range []string{"", "plain", "ü", latin1, "\xff", "a\x00b"} {
		b, err := json.Marshal(RawPath(s))
		if err != nil {
			t.Fatal(err)
		}
		if utf8Name := !strings.HasPrefix(string(b), "{"); utf8Name != (s != latin1 && s != "\xff") {
			t.Errorf("%q encodes as %s", s, b)
		}
		var got RawPath
		if err := json.Unmarshal(b, &got); err != nil || string(got) != s {
			t.Errorf("%q: round trip %q, %v (%s)", s, got, err, b)
		}
	}
	for _, bad := range []string{`1`, `null`, `{}`, `{"b":1}`, `{"b":"!!"}`, `{"b":"YQ==","x":1}`, `["a"]`} {
		var got RawPath
		if err := json.Unmarshal([]byte(bad), &got); err == nil {
			t.Errorf("%s decoded as %q", bad, got)
		}
	}
}

// plan.json keeps every name of the plan exactly: a commit resumed after a
// crash places and deletes the same names a whole commit does.
func TestPlanJSONLossless(t *testing.T) {
	p := Plan{
		Unit: SiteUnit(applySite), Site: applySite,
		Entries: []Entry{{Path: siteFiles + "/" + latin1, Type: EntryFile, Size: 1, Mtime: 2, Mode: 0o644}},
		Delete:  []string{siteFiles + "/ok.html", siteFiles + "/\xff", siteFiles + "/x"},
		Trust:   &Entry{Path: siteTrustRel, Type: EntryFile, Mtime: 3, Mode: 0o644},
	}
	b, err := json.Marshal(stagedPlan{Roots: []string{siteFiles}, Plan: p})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"delete":["`+siteFiles+`/ok.html",{"b":`) {
		t.Errorf("plan.json: %s", b)
	}
	var back stagedPlan
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(back.Plan.Delete, p.Delete) || !slices.Equal(back.Plan.Entries, p.Entries) || *back.Plan.Trust != *p.Trust ||
		back.Plan.Unit != p.Unit || back.Plan.Site != p.Site {
		t.Errorf("plan.json round trip: %+v, want %+v", back.Plan, p)
	}
	// A plan without deletions keeps "delete": [] as before.
	var empty map[string]any
	b, err = json.Marshal(Plan{Unit: UnitZones, Delete: []string{}})
	if err == nil {
		err = json.Unmarshal(b, &empty)
	}
	if err != nil || empty["delete"] == nil {
		t.Errorf("an empty plan: %s, %v", b, err)
	}
}

// A commit that crashed right after plan.json resumes onto the exact names.
// (Windows holds no name that is not valid UTF-8.)
func TestResumeKeepsNamesThatAreNotUTF8(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows file names are UTF-16")
	}
	f := newApplyFixture(t, applyOptions())
	f.writeMeta(testMeta(nil))
	gone := siteFiles + "/old\xff.html"
	f.write(gone, "old", applyT0, 0o644)
	unit := SiteUnit(applySite)
	st := f.stage(unit)
	e := stageFile(t, st, siteFiles+"/"+latin1, "café", applyT0.Add(time.Hour), 0o644)
	err := st.Commit(sitePlan([]Entry{dirEntry(siteFiles), e}, []string{gone}), func(step string) error {
		if step == "plan" {
			return errCrash
		}
		return nil
	})
	if !errors.Is(err, errCrash) {
		t.Fatalf("Commit = %v, want the crash", err)
	}
	if units, err := f.open(applyOptions()).Resume(); err != nil || !slices.Equal(units, []string{unit}) {
		t.Fatalf("Resume = %v, %v", units, err)
	}
	if f.read(siteFiles+"/"+latin1) != "café" || f.exists(gone) {
		names, _ := os.ReadDir(f.abs(siteFiles))
		t.Fatalf("after Resume files/ holds %v", names)
	}
}
