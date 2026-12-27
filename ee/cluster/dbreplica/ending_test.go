//go:build ee

package dbreplica

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const day = 24 * time.Hour

// after is the moment d after keptSince.
func after(d time.Duration) time.Time { return keptSince.Add(d) }

func TestWhenAKeptCopyEnds(t *testing.T) {
	waits := func(change func(*Kept)) Kept {
		k := Kept{Waits: true, Since: keptSince}
		if change != nil {
			change(&k)
		}
		return k
	}
	for name, c := range map[string]struct {
		k             Kept
		planned, ends time.Duration
		warn          time.Duration // when the mail is due next; negative: never
	}{
		"waits":                    {waits(nil), 30 * day, 37 * day, 23 * day},
		"waits, told":              {waits(func(k *Kept) { k.Told = after(0) }), 30 * day, 37 * day, 23 * day},
		"warned in time":           {waits(func(k *Kept) { k.Warned = after(23 * day) }), 30 * day, 30 * day, -1},
		"warned a little late":     {waits(func(k *Kept) { k.Warned = after(25 * day) }), 30 * day, 32 * day, -1},
		"warned on day 33":         {waits(func(k *Kept) { k.Warned = after(33 * day) }), 30 * day, 37 * day, -1},
		"kept early, and free":     {waits(func(k *Kept) { k.Freed = after(10 * day) }), 30 * day, 37 * day, 23 * day},
		"kept past it, and free":   {waits(func(k *Kept) { k.Freed = after(60 * day) }), 67 * day, 74 * day, 60 * day},
		"free, and warned":         {waits(func(k *Kept) { k.Freed, k.Warned = after(60*day), after(60*day) }), 67 * day, 67 * day, -1},
		"replaced":                 {Kept{Since: keptSince}, 7 * day, 7 * day, -1},
		"replaced, kept, and free": {Kept{Since: keptSince, Freed: after(20 * day)}, 27 * day, 27 * day, -1},
	} {
		if got := c.k.Planned(); !got.Equal(after(c.planned)) {
			t.Errorf("%s: planned for %v, want %v", name, got, after(c.planned))
		}
		if got := c.k.Ends(); !got.Equal(after(c.ends)) {
			t.Errorf("%s: ends %v, want %v", name, got, after(c.ends))
		}
		if c.k.Over(after(c.ends-time.Second)) || !c.k.Over(after(c.ends)) || !c.k.Over(after(c.ends+1000*day)) {
			t.Errorf("%s: over does not begin %v after it began", name, c.ends)
		}
		if c.warn < 0 {
			if c.k.Warn(after(1000 * day)) {
				t.Errorf("%s: a mail is due", name)
			}
		} else if c.k.Warn(after(c.warn-time.Second)) || !c.k.Warn(after(c.warn)) {
			t.Errorf("%s: the mail is not due from %v", name, c.warn)
		}
	}
}

// Whoever finds such a copy sets its date first. Until then no moment is late
// enough.
func TestACopyWithoutADateDoesNotEnd(t *testing.T) {
	for _, k := range []Kept{{}, {Waits: true}, {Waits: true, Warned: keptSince, Freed: keptSince}} {
		if far := after(100000 * day); k.Over(far) || k.Warn(far) || !k.Planned().IsZero() || !k.Ends().IsZero() {
			t.Errorf("%+v: over %v, warn %v, planned %v, ends %v", k, k.Over(far), k.Warn(far), k.Planned(), k.Ends())
		}
	}
}

func TestWhatKeepsACopyKeepsItForAsLong(t *testing.T) {
	for _, reason := range []Reason{ReasonInUse, ReasonLocked, ReasonOnlyCopy, "of a later version"} {
		for _, waits := range []bool{true, false} {
			k := Kept{Waits: waits, Since: keptSince, Stay: reason}
			if k.Over(after(100000 * day)) {
				t.Errorf("%s, waits %v: over", reason, waits)
			}
			// Only that nobody else has it is news to the operator.
			if got, want := k.Warn(after(23*day)), waits && reason == ReasonOnlyCopy; got != want {
				t.Errorf("%s, waits %v: a mail is due %v, want %v", reason, waits, got, want)
			}
		}
	}
	only := Kept{Waits: true, Since: keptSince, Stay: ReasonOnlyCopy, Warned: after(23 * day)}
	if only.Warn(after(53*day-time.Second)) || !only.Warn(after(53*day)) {
		t.Error("the only copy is not said again after 30 days")
	}
}

// A record may have named a copy for months before that gets a note. Nobody was
// told of it, so it is not over at once. A copy that has its note keeps what that
// says.
func TestACopyThatGetsItsNoteLateIsNotOver(t *testing.T) {
	dir, now := newNode(t), at0
	for i, c := range []struct {
		ago   time.Duration
		waits bool
		late  bool
	}{{100 * day, true, true}, {23 * day, true, true}, {22 * day, true, false}, {0, true, false}, {100 * day, false, false}} {
		data := fmt.Sprintf("d-%08x", i)
		aCopy(t, dir, siteA, "db", data)
		k := Kept{Why: ReasonReplaced, Waits: c.waits, Since: now.Add(-c.ago)}
		for _, at := range []time.Time{now, now.Add(5 * day)} {
			if err := Keep(dir, siteA, "db", data, k.Noted(at)); err != nil {
				t.Fatal(err)
			}
		}
		list := kept(t, dir, siteA)
		got := list[slices.IndexFunc(list, func(k Kept) bool { return strings.HasSuffix(k.Name, data[1:]) })]
		if c.late {
			k.Freed = now
		}
		if !got.Since.Equal(k.Since) || !got.Freed.Equal(k.Freed) {
			t.Errorf("out of use for %v, waits %v: %+v", c.ago, c.waits, got)
		}
		if c.waits && got.Planned().Before(now.Add(NoticeBefore)) {
			t.Errorf("out of use for %v: it goes on %v", c.ago, got.Planned())
		}
	}
}

func TestUpdateKept(t *testing.T) {
	dir := newNode(t)
	const name = "kept-20260302-0123abcd"
	update := func(change func(*Kept)) (Kept, error) { return UpdateKept(dir, siteA, "db", name, change) }
	if _, err := update(func(k *Kept) { k.Told = keptSince }); err == nil {
		t.Error("a copy that is not there got a note")
	}
	if got := kept(t, dir, siteA); len(got) != 0 {
		t.Fatalf("kept: %+v", got)
	}
	aCopy(t, dir, siteA, "db", "d-0123abcd")
	if err := Keep(dir, siteA, "db", "d-0123abcd", Kept{Why: ReasonDiverged, Waits: true, Since: keptSince, Set: uuidA + ":1-7"}); err != nil {
		t.Fatal(err)
	}
	want := kept(t, dir, siteA)[0]
	want.Told = after(time.Hour)
	got, err := update(func(k *Kept) { k.Told = after(time.Hour) })
	if err != nil || !reflect.DeepEqual(asUTC(got), asUTC(want)) || !reflect.DeepEqual(asUTC(kept(t, dir, siteA)[0]), asUTC(want)) {
		t.Errorf("%+v, %v; kept %+v; want %+v", got, err, kept(t, dir, siteA), want)
	}
	// Somebody else may have written it since it was listed.
	if got, err = update(func(k *Kept) { k.Warned = after(2 * time.Hour) }); err != nil || !got.Told.Equal(after(time.Hour)) {
		t.Errorf("%+v, %v", got, err)
	}
	put(t, at(dir, siteA, "db", name+".json"), `{"why":`)
	if got, err = update(func(k *Kept) { k.Since = keptSince }); err != nil || !got.Waits || got.Why != "" || !got.Since.Equal(keptSince) {
		t.Errorf("over a note that says nothing: %+v, %v", got, err)
	}
	for _, bad := range []string{"", "d-0123abcd", "kept-20260302-0123abcd/..", "gone-" + name} {
		if _, err := UpdateKept(dir, siteA, "db", bad, func(*Kept) {}); err == nil {
			t.Errorf("%q was taken for a kept copy", bad)
		}
	}
}

// A note that cannot be read may say anything, so nothing takes its place.
func TestUpdateKeptLeavesANoteItCannotRead(t *testing.T) {
	dir := newNode(t)
	const name = "kept-20260302-0123abcd"
	aCopy(t, dir, siteA, "db", name)
	if err := os.MkdirAll(at(dir, siteA, "db", name+".json", "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	called := false
	if k, err := UpdateKept(dir, siteA, "db", name, func(*Kept) { called = true }); err == nil || called {
		t.Errorf("%+v, %v; asked for a change %v", k, err, called)
	}
	if !exists(t, at(dir, siteA, "db", name+".json", "x")) {
		t.Error("what lay in the note's place is gone")
	}
}

func asUTC(k Kept) Kept {
	for _, at := range []*time.Time{&k.Since, &k.Told, &k.Warned, &k.Freed} {
		*at = at.UTC()
	}
	return k
}

// A link in the place of a site's folders goes as a link: nothing behind it is
// touched.
func TestRemovingASiteFollowsNoLink(t *testing.T) {
	for _, at := range []string{siteA, siteA + "/db"} {
		dir := newNode(t)
		theirs := filepath.Join(dir, "sites", "other", "files")
		for _, f := range []string{"state.json", "app/state.json"} {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(theirs, f)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(theirs, f), []byte("theirs"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		link := filepath.Join(dir, filepath.FromSlash(Dir), filepath.FromSlash(at))
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		rel, err := filepath.Rel(filepath.Dir(link), theirs)
		if err == nil {
			err = os.Symlink(rel, link)
		}
		if err != nil {
			t.Skipf("no links here: %v", err)
		}
		if err := RemoveSite(dir, siteA); err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{"state.json", "app/state.json"} {
			if b, err := os.ReadFile(filepath.Join(theirs, f)); err != nil || string(b) != "theirs" {
				t.Errorf("%s: %s has %q, %v", at, f, b, err)
			}
		}
		if _, err := os.Lstat(link); !os.IsNotExist(err) {
			t.Errorf("%s: the link is there: %v", at, err)
		}
	}
}
