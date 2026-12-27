//go:build ee

package dbreplica

import (
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"
)

// The statements of a take-over are in the init file until they are ended, and in
// no later one.
func TestEventsAreInTheInitFileUntilTheyEnd(t *testing.T) {
	dir := newNode(t)
	const sql = "ALTER DEFINER=`root`@`%` EVENT `app`.`nightly` ENABLE;\n"
	initFile := func() string {
		b, err := os.ReadFile(startedAt(dir, siteA, "db", accountName))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return string(b)
	}
	if _, there, err := ReadEvents(dir, siteA, "db"); there || err != nil {
		t.Fatalf("events that nobody wrote: %v, %v", there, err)
	}
	if err := WriteEvents(dir, siteA, "db", []byte(sql)); err != nil {
		t.Fatal(err)
	}
	if got, there, err := ReadEvents(dir, siteA, "db"); string(got) != sql || !there || err != nil {
		t.Errorf("ReadEvents = %q, %v, %v", got, there, err)
	}

	// Without an init file there is none afterwards either: the server has not
	// got the settings.
	if err := EndEvents(dir, siteA, "db", "Sb1-secret"); err != nil || initFile() != "" {
		t.Errorf("EndEvents without an init file: %v, %q", err, initFile())
	}

	for range 2 { // the second start of a project
		if err := WriteEvents(dir, siteA, "db", []byte(sql)); err != nil {
			t.Fatal(err)
		}
		if _, err := WriteAccount(dir, siteA, "db", "Sb1-secret"); err != nil || initFile() != AccountSQL("Sb1-secret")+sql {
			t.Errorf("the init file: %v, %q", err, initFile())
		}
	}
	for range 2 {
		if err := EndEvents(dir, siteA, "db", "Sb1-secret"); err != nil || initFile() != AccountSQL("Sb1-secret") {
			t.Errorf("the init file afterwards: %v, %q", err, initFile())
		}
		if _, there, err := ReadEvents(dir, siteA, "db"); there || err != nil {
			t.Errorf("events that have ended: %v, %v", there, err)
		}
	}
	if err := RemoveEvents(dir, siteA, "db"); err != nil {
		t.Errorf("none to remove: %v", err)
	}
}

func TestUnnoteKept(t *testing.T) {
	dir := newNode(t)
	name, err := NoteKept(dir, siteA, "db", "d-0123abcd", Kept{Why: ReasonReplaced, Since: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if err := UnnoteKept(dir, siteA, "db", "state"); err == nil || !strings.Contains(err.Error(), "state") {
		t.Errorf("a name that is no copy's: %v", err)
	}
	for range 2 {
		if err := UnnoteKept(dir, siteA, "db", name); err != nil {
			t.Fatal(err)
		}
	}
	if cut, err := ListCutRemovals(dir, siteA); len(cut) > 0 || err != nil {
		t.Errorf("the note is still there: %+v, %v", cut, err)
	}
}

// The mark is written into a copy that is there, and nowhere else.
func TestMarkCopy(t *testing.T) {
	dir := newNode(t)
	aCopy(t, dir, siteA, "db", "d-0123abcd")
	for _, text := range []string{"one", "two"} {
		if err := MarkCopy(dir, siteA, "db", "d-0123abcd", text); err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(at(dir, siteA, "db", "d-0123abcd", TakeOverMark)); string(b) != text || err != nil {
			t.Errorf("the mark is %q, %v", b, err)
		}
	}
	for _, name := range []string{"d-00000001", "kept-20260101-0123abcd", "../db", ""} {
		if err := MarkCopy(dir, siteA, "db", name, "one"); err == nil {
			t.Errorf("%q was marked", name)
		}
	}
	if _, err := os.Lstat(at(dir, siteA, "db", "d-00000001")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a copy that is not there was made: %v", err)
	}
}
