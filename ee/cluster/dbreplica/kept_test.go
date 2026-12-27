//go:build ee

package dbreplica

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

var keptSince = time.Date(2026, 3, 1, 23, 30, 0, 0, time.FixedZone("", -3600)) // the next day in UTC

// aCopy is a database copy of its own in a folder of the site.
func aCopy(t *testing.T, dir, site, folder, name string) {
	t.Helper()
	put(t, at(dir, site, folder, name, "ibdata1"), "the data of "+name)
	put(t, at(dir, site, folder, name, "app", "t.ibd"), "a table")
}

func requireCopy(t *testing.T, dir, site, folder, name, from string) {
	t.Helper()
	if b, err := os.ReadFile(at(dir, site, folder, name, "ibdata1")); err != nil || string(b) != "the data of "+from {
		t.Errorf("%s: %q, %v", name, b, err)
	}
}

func kept(t *testing.T, dir, site string) []Kept {
	t.Helper()
	list, err := ListKept(dir, site)
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func TestKeep(t *testing.T) {
	dir := newNode(t)
	if got := kept(t, dir, siteA); len(got) != 0 {
		t.Fatalf("nothing is kept yet: %+v", got)
	}
	aCopy(t, dir, siteA, "db", "d-0123abcd")
	aCopy(t, dir, siteA, "db", "d-00000001")
	aCopy(t, dir, siteA, "a", "d-0123abcd")
	k := Kept{Why: ReasonOlderVersion, Waits: true, Since: keptSince, Set: uuidA + ":1-7"}
	if err := Keep(dir, siteA, "db", "d-0123abcd", k); err != nil {
		t.Fatal(err)
	}
	if err := Keep(dir, siteA, "a", "d-0123abcd", Kept{Why: ReasonReplaced, Since: keptSince.Add(24 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	const name = "kept-20260302-0123abcd"
	requireCopy(t, dir, siteA, "db", name, "d-0123abcd")
	requireCopy(t, dir, siteA, "db", "d-00000001", "d-00000001")
	if exists(t, at(dir, siteA, "db", "d-0123abcd")) {
		t.Error("the copy is in both places")
	}
	got := kept(t, dir, siteA)
	for i := range got {
		got[i].Since = got[i].Since.UTC()
	}
	k.Folder, k.Name, k.Since = "db", name, keptSince.UTC()
	want := []Kept{{Folder: "a", Name: "kept-20260303-0123abcd", Why: ReasonReplaced, Since: keptSince.Add(24 * time.Hour).UTC()}, k}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ListKept = %+v\nwant       %+v", got, want)
	}
	if !ValidKept(name) || DataPath(siteA, "db", name) != Dir+"/"+siteA+"/db/"+name {
		t.Errorf("%s is no name of a copy", name)
	}
	if size, err := CopySize(dir, siteA, "db", name); err != nil || size != int64(len("the data of d-0123abcd")+len("a table")) {
		t.Errorf("CopySize = %d, %v", size, err)
	}
	if got := kept(t, dir, siteB); len(got) != 0 {
		t.Errorf("another site: %+v", got)
	}
}

// A copy's days count from when it went out of use. A step that is repeated,
// later and with less knowledge, does not begin them again, and does not turn a
// copy of a few days into one that waits.
func TestANoteKeepsItsNameAndItsDate(t *testing.T) {
	dir := newNode(t)
	aCopy(t, dir, siteA, "db", "d-0123abcd")
	first := Kept{Why: ReasonReplaced, Since: keptSince}
	name, err := NoteKept(dir, siteA, "db", "d-0123abcd", first)
	if err != nil || name != "kept-20260302-0123abcd" {
		t.Fatalf("NoteKept = %q, %v", name, err)
	}
	requireCopy(t, dir, siteA, "db", "d-0123abcd", "d-0123abcd")
	if got := kept(t, dir, siteA); len(got) != 0 {
		t.Errorf("the note alone is no copy: %+v", got)
	}

	later := Kept{Why: ReasonInterrupted, Waits: true, Since: keptSince.Add(100 * time.Hour), Set: uuidB + ":1"}
	if again, err := NoteKept(dir, siteA, "db", "d-0123abcd", later); err != nil || again != name {
		t.Fatalf("NoteKept again = %q, %v", again, err)
	}
	if err := Keep(dir, siteA, "db", "d-0123abcd", later); err != nil {
		t.Fatal(err)
	}
	got := kept(t, dir, siteA)
	if len(got) != 1 || got[0].Name != name || !got[0].Since.Equal(keptSince) || got[0].Waits || got[0].Set != later.Set || got[0].Why != ReasonInterrupted {
		t.Errorf("kept: %+v", got)
	}

	// What was already told stays told.
	told := Kept{Why: ReasonReplaced, Waits: true, Since: keptSince, Told: keptSince, Warned: keptSince, Stay: "locked", Freed: keptSince}
	aCopy(t, dir, siteA, "db", "d-00000001")
	put(t, at(dir, siteA, "db", "kept-20260302-00000001.json"), `{"why":"replaced","waits":true,"since":"2026-03-02T00:30:00Z","told":"2026-03-02T00:30:00Z","warned":"2026-03-02T00:30:00Z","stay":"locked","freed":"2026-03-02T00:30:00Z"}`)
	if err := Keep(dir, siteA, "db", "d-00000001", Kept{Why: ReasonReplaced, Waits: true, Since: later.Since}); err != nil {
		t.Fatal(err)
	}
	got = kept(t, dir, siteA)
	if len(got) != 2 || !got[0].Told.Equal(told.Told) || !got[0].Warned.Equal(told.Warned) || got[0].Stay != told.Stay || !got[0].Freed.Equal(told.Freed) || !got[0].Waits {
		t.Errorf("kept: %+v", got)
	}
}

// Whoever repeats the step may not be able to ask the copy's server any more.
func TestANoteKeepsWhatIsKnownOfItsCopy(t *testing.T) {
	dir := newNode(t)
	aCopy(t, dir, siteA, "db", "d-0123abcd")
	set := uuidA + ":1-7"
	if _, err := NoteKept(dir, siteA, "db", "d-0123abcd", Kept{Why: ReasonReplaced, Since: keptSince, Set: set, Lacks: "5 0"}); err != nil {
		t.Fatal(err)
	}
	if err := Keep(dir, siteA, "db", "d-0123abcd", Kept{Why: ReasonReplaced, Since: keptSince}); err != nil {
		t.Fatal(err)
	}
	if got := kept(t, dir, siteA); len(got) != 1 || got[0].Set != set || got[0].Lacks != "5 0" {
		t.Errorf("kept: %+v, want the set %s, and that it lacks 5", got, set)
	}
}

// A note that cannot be read is not a note that is not there: what it says of
// the date and of what somebody was told must not begin again.
func TestANoteThatCannotBeReadStopsTheRest(t *testing.T) {
	dir := newNode(t)
	aCopy(t, dir, siteA, "db", "d-0123abcd")
	const name = "kept-20260302-0123abcd"
	note := at(dir, siteA, "db", name+".json")
	put(t, filepath.Join(note, "in the way"), "") // a folder: it opens, and cannot be read
	k := Kept{Why: ReasonReplaced, Since: keptSince}
	if got, err := NoteKept(dir, siteA, "db", "d-0123abcd", k); err == nil {
		t.Errorf("NoteKept = %q without an error", got)
	}
	if err := Keep(dir, siteA, "db", "d-0123abcd", k); err == nil {
		t.Error("Keep went through")
	}
	requireCopy(t, dir, siteA, "db", "d-0123abcd", "d-0123abcd")

	aCopy(t, dir, siteA, "db", name)
	list, err := ListKept(dir, siteA)
	if err == nil || len(list) != 1 || list[0].Name != name || !list[0].Waits {
		t.Errorf("ListKept = %+v, %v; want the copy to wait, and an error", list, err)
	}
}

// Nobody knows what such a copy is, so it waits for a person. The caller finds
// out that nobody knows since when.
func TestAKeptCopyWithoutANoteWaits(t *testing.T) {
	dir := newNode(t)
	for name, note := range map[string]string{
		"kept-20260301-00000001": "",
		"kept-20260301-00000002": `{"why":`,
		"kept-20260301-00000003": `{"why":"replaced","since":"yesterday"}`,
	} {
		aCopy(t, dir, siteA, "db", name)
		if note != "" {
			put(t, at(dir, siteA, "db", name+".json"), note)
		}
	}
	got := kept(t, dir, siteA)
	if len(got) != 3 {
		t.Fatalf("kept: %+v", got)
	}
	for _, k := range got {
		if !k.Waits || !k.Since.IsZero() || k.Why != "" {
			t.Errorf("%s: %+v; want it to wait, with no date", k.Name, k)
		}
	}
}

// Only what Keep left is a kept copy.
func TestListKeptIgnoresForeignNames(t *testing.T) {
	dir := newNode(t)
	save(t, dir, siteA, seeded("db"))
	for _, name := range []string{"d-0123abcd", "gone-kept-20260301-00000001", "kept-1-00000001", "kept-20260301-0000000G", "kept-20260301-00000001-old", "kept"} {
		aCopy(t, dir, siteA, "db", name)
		if ValidKept(name) {
			t.Errorf("%s passes for a kept copy", name)
		}
	}
	put(t, at(dir, siteA, "db", "kept-20260301-00000001"), "a file")
	put(t, at(dir, siteA, "db", "kept-20260301-00000002.json"), `{"why":"replaced"}`)
	if got := kept(t, dir, siteA); len(got) != 0 {
		t.Errorf("kept: %+v", got)
	}
	put(t, at(dir, siteB), "no folder")
	if got, err := ListKept(dir, siteB); err == nil {
		t.Errorf("a site that cannot be listed: %+v without an error", got)
	}
}

func TestRemoveKept(t *testing.T) {
	dir := newNode(t)
	save(t, dir, siteA, seeded("db"))
	aCopy(t, dir, siteA, "db", "d-0123abcd")
	for _, data := range []string{"d-00000001", "d-00000002"} {
		aCopy(t, dir, siteA, "db", data)
		if err := Keep(dir, siteA, "db", data, Kept{Why: ReasonReplaced, Since: keptSince}); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 { // a repeat finds nothing to do
		if err := RemoveKept(dir, siteA, "db", "kept-20260302-00000001"); err != nil {
			t.Fatal(err)
		}
	}
	left, err := os.ReadDir(at(dir, siteA, "db"))
	var names []string
	for _, e := range left {
		names = append(names, e.Name())
	}
	if want := "d-0123abcd kept-20260302-00000002 kept-20260302-00000002.json state.json"; err != nil || strings.Join(names, " ") != want {
		t.Errorf("left: %q, %v; want %s", names, err, want)
	}
	for _, name := range []string{"d-0123abcd", "state.json", "", "..", "../db", "gone-kept-20260302-00000002"} {
		if err := RemoveKept(dir, siteA, "db", name); err == nil {
			t.Errorf("RemoveKept(%q) went through", name)
		}
	}
	requireCopy(t, dir, siteA, "db", "d-0123abcd", "d-0123abcd")
}

// A removal that was cut is no kept copy any more, and whoever asked for it can
// find it to finish it. A copy that is about to be kept is not one.
func TestRemovalsThatWereCut(t *testing.T) {
	dir := newNode(t)
	cut := func(want ...string) {
		t.Helper()
		var got []string
		list, err := ListCutRemovals(dir, siteA)
		for _, k := range list {
			got = append(got, k.Folder+"/"+k.Name)
		}
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("ListCutRemovals = %q, %v; want %q", got, err, want)
		}
	}
	cut()
	aCopy(t, dir, siteA, "db", "d-00000001")
	aCopy(t, dir, siteA, "db", "d-00000002")
	aCopy(t, dir, siteA, "db", "gone-kept-20260302-00000003")
	put(t, at(dir, siteA, "db", "kept-20260302-00000003.json"), "{}")
	aCopy(t, dir, siteA, "old", "gone-kept-20260302-00000004")
	put(t, at(dir, siteA, "old", "kept-20260302-00000005.json"), "{}")
	aCopy(t, dir, siteA, "old", "gone-other")
	put(t, at(dir, siteA, "old", "gone-kept-20260302-00000006"), "a file")
	k := Kept{Why: ReasonReplaced, Since: keptSince}
	if err := Keep(dir, siteA, "db", "d-00000001", k); err != nil {
		t.Fatal(err)
	}
	if _, err := NoteKept(dir, siteA, "db", "d-00000002", k); err != nil {
		t.Fatal(err)
	}
	cut("db/kept-20260302-00000003", "old/kept-20260302-00000004", "old/kept-20260302-00000005")
	for _, r := range [][2]string{{"db", "kept-20260302-00000003"}, {"old", "kept-20260302-00000004"}, {"old", "kept-20260302-00000005"}} {
		if err := RemoveKept(dir, siteA, r[0], r[1]); err != nil {
			t.Fatal(err)
		}
	}
	cut()
	if got := kept(t, dir, siteA); len(got) != 1 || got[0].Name != "kept-20260302-00000001" || got[0].Data() != "d-00000001" {
		t.Errorf("kept: %+v", got)
	}
	requireCopy(t, dir, siteA, "db", "d-00000002", "d-00000002")
}

// What is not there cannot be kept, and nothing is put over a copy.
func TestKeepRefuses(t *testing.T) {
	dir := newNode(t)
	k := Kept{Why: ReasonReplaced, Since: keptSince}
	if err := Keep(dir, siteA, "db", "d-0123abcd", k); err == nil {
		t.Error("a copy that is not there was kept")
	}
	if exists(t, at(dir, siteA)) {
		t.Error("a note was left for a copy that is not there")
	}
	aCopy(t, dir, siteA, "db", "d-0123abcd")
	aCopy(t, dir, siteA, "db", "kept-20260302-0123abcd")
	if err := Keep(dir, siteA, "db", "d-0123abcd", k); err == nil {
		t.Error("a copy took the place of another one")
	}
	requireCopy(t, dir, siteA, "db", "d-0123abcd", "d-0123abcd")
	requireCopy(t, dir, siteA, "db", "kept-20260302-0123abcd", "kept-20260302-0123abcd")
	for _, data := range []string{"", "..", "state.json", "kept-20260302-0123abcd", "d-0123ABCD"} {
		if _, err := NoteKept(dir, siteA, "db", data, k); err == nil {
			t.Errorf("NoteKept(%q) went through", data)
		}
		if err := Keep(dir, siteA, "db", data, k); err == nil {
			t.Errorf("Keep(%q) went through", data)
		}
	}
}

func TestLockCopiesIsForOneSite(t *testing.T) {
	unlock := LockCopies(siteA)
	LockCopies(siteB)()
	got := make(chan struct{})
	go func() {
		LockCopies(siteA)()
		close(got)
	}()
	select {
	case <-got:
		t.Error("two hold the copies of one site")
	case <-time.After(50 * time.Millisecond):
	}
	unlock()
	select {
	case <-got:
	case <-time.After(10 * time.Second):
		t.Error("the copies stay locked")
	}
}
