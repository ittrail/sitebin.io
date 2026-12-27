//go:build ee && unix

package dbreplica

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// cutSyncsAfter makes every sync after the first n fail with err, until
// restore.
func cutSyncsAfter(n int, err error) (restore func()) {
	real, done := fsync, 0
	fsync = func(f *os.File) error {
		if done++; done > n {
			return err
		}
		return real(f)
	}
	return func() { fsync = real }
}

// A link out of the data folder leads to no copy and to no note.
func TestKeptCopiesFollowNoLinkOut(t *testing.T) {
	outside, dir := newNode(t), newNode(t)
	const name = "kept-20260302-0123abcd"
	aCopy(t, outside, siteA, "db", "d-0123abcd")
	aCopy(t, outside, siteA, "db", name)
	if err := SetStarted(outside, siteA, "db"); err != nil {
		t.Fatal(err)
	}
	for link, to := range map[string]string{at(dir): at(outside), startedAt(dir): startedAt(outside)} {
		if err := os.Symlink(to, link); err != nil {
			t.Fatal(err)
		}
	}
	k := Kept{Why: ReasonReplaced, Since: keptSince}
	if held, err := Held(dir, siteA); err == nil {
		t.Errorf("Held = %v", held)
	}
	if list, err := ListKept(dir, siteA); err == nil || len(list) != 0 {
		t.Errorf("ListKept = %v, %v", list, err)
	}
	if err := Keep(dir, siteA, "db", "d-0123abcd", k); err == nil {
		t.Error("Keep followed the link")
	}
	if err := RemoveKept(dir, siteA, "db", name); err == nil {
		t.Error("RemoveKept followed the link")
	}
	if on, err := Started(dir, siteA, "db"); on || err == nil {
		t.Errorf("Started = %v, %v", on, err)
	}
	if err := SetStarted(dir, siteB, "db"); err == nil {
		t.Error("SetStarted followed the link")
	}
	if err := ClearStarted(dir); err == nil {
		t.Error("ClearStarted followed the link")
	}
	requireCopy(t, outside, siteA, "db", "d-0123abcd", "d-0123abcd")
	requireCopy(t, outside, siteA, "db", name, name)
	if on, err := Started(outside, siteA, "db"); !on || err != nil {
		t.Errorf("outside: %v, %v", on, err)
	}
}

// What cannot be read is not written over either, though that would work.
func TestANoteThatLeadsNowhereStays(t *testing.T) {
	dir := newNode(t)
	aCopy(t, dir, siteA, "db", "d-0123abcd")
	note := at(dir, siteA, "db", "kept-20260302-0123abcd.json")
	if err := os.Symlink("nowhere", note); err != nil {
		t.Fatal(err)
	}
	if name, err := NoteKept(dir, siteA, "db", "d-0123abcd", Kept{Why: ReasonReplaced, Since: keptSince}); err == nil {
		t.Errorf("NoteKept = %q without an error", name)
	}
	if to, err := os.Readlink(note); to != "nowhere" || err != nil {
		t.Errorf("the note was replaced: %q, %v", to, err)
	}
}

// Whatever step a crash or a full disk cuts, the copy is there under one of
// its two names, a kept one has its note, and the next try finishes with the
// first date.
func TestKeepingACopyIsCutSafely(t *testing.T) {
	cut := errors.New("test: the disk is gone")
	for step := 0; ; step++ {
		dir := newNode(t)
		aCopy(t, dir, siteA, "db", "d-0123abcd")
		restore := cutSyncsAfter(step, cut)
		err := Keep(dir, siteA, "db", "d-0123abcd", Kept{Why: ReasonInterrupted, Waits: true, Since: keptSince})
		restore()
		if err == nil {
			if step < 3 {
				t.Fatalf("only %d steps are synced", step)
			}
			break
		}
		if !errors.Is(err, cut) {
			t.Fatalf("cut at %d: %v", step, err)
		}
		list := kept(t, dir, siteA)
		switch at := exists(t, at(dir, siteA, "db", "d-0123abcd")); {
		case at && len(list) == 0:
			requireCopy(t, dir, siteA, "db", "d-0123abcd", "d-0123abcd")
		case !at && len(list) == 1 && list[0].Since.Equal(keptSince) && list[0].Why == ReasonInterrupted:
			requireCopy(t, dir, siteA, "db", list[0].Name, "d-0123abcd")
		default:
			t.Fatalf("cut at %d: the copy under its old name %v, kept %+v", step, at, list)
		}
		if err := Keep(dir, siteA, "db", "d-0123abcd", Kept{Why: ReasonInterrupted, Waits: true, Since: keptSince.Add(48 * time.Hour)}); err != nil {
			t.Fatalf("again after a cut at %d: %v", step, err)
		}
		if list = kept(t, dir, siteA); len(list) != 1 || !list[0].Waits || !list[0].Since.Equal(keptSince) && !list[0].Since.Equal(keptSince.Add(48*time.Hour)) {
			t.Fatalf("again after a cut at %d: %+v", step, list)
		}
		requireCopy(t, dir, siteA, "db", list[0].Name, "d-0123abcd")
		if tmp, _ := filepath.Glob(at(dir, siteA, "db", "*.tmp-*")); len(tmp) != 0 {
			t.Errorf("again after a cut at %d: %q are left", step, tmp)
		}
	}
}

// Whatever step is cut, a copy that is being removed is either whole, with its
// note, or no kept copy any more.
func TestRemovingACopyIsCutSafely(t *testing.T) {
	cut := errors.New("test: the disk is gone")
	const name = "kept-20260302-0123abcd"
	for step := 0; ; step++ {
		dir := newNode(t)
		aCopy(t, dir, siteA, "db", "d-0123abcd")
		if err := Keep(dir, siteA, "db", "d-0123abcd", Kept{Why: ReasonReplaced, Since: keptSince}); err != nil {
			t.Fatal(err)
		}
		restore := cutSyncsAfter(step, cut)
		err := RemoveKept(dir, siteA, "db", name)
		restore()
		if err == nil {
			if step < 2 {
				t.Fatalf("only %d steps are synced", step)
			}
			return
		}
		for _, k := range kept(t, dir, siteA) {
			if k.Since.IsZero() {
				t.Errorf("cut at %d: %+v has lost its note", step, k)
			}
			requireCopy(t, dir, siteA, "db", k.Name, "d-0123abcd")
		}
		if err := RemoveKept(dir, siteA, "db", name); err != nil {
			t.Fatalf("again after a cut at %d: %v", step, err)
		}
		if left, err := os.ReadDir(at(dir, siteA, "db")); err != nil || len(left) != 0 {
			t.Errorf("again after a cut at %d: %v are left, %v", step, left, err)
		}
	}
}
