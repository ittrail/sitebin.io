//go:build ee

package dbreplica

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestAccountFileIsReadOnlyAndPrivate(t *testing.T) {
	dir := newNode(t)
	pw := Password([]byte("a secret"), siteA, "db")
	for range 2 { // at every start, over the one from before
		rel, err := WriteAccount(dir, siteA, "db", pw)
		if err != nil {
			t.Fatal(err)
		}
		if rel != "cluster/node/databases/"+siteA+"/db" {
			t.Fatalf("folder = %q", rel)
		}
	}
	p := startedAt(dir, siteA, "db", "account.sql")
	if got := read(t, p); got != AccountSQL(pw) {
		t.Errorf("the file = %q", got)
	}
	if runtime.GOOS != "windows" {
		for name, want := range map[string]os.FileMode{p: 0o400, filepath.Dir(p): 0o700 | os.ModeDir} {
			if fi, err := os.Stat(name); err != nil || fi.Mode() != want {
				t.Errorf("%s: %v, %v; want %v", name, fi.Mode(), err, want)
			}
		}
	}
	if left, err := os.ReadDir(filepath.Dir(p)); err != nil || len(left) != 1 {
		t.Errorf("beside the file: %v, %v", left, err)
	}
}

func TestTheInitFileTakesTheEventsFile(t *testing.T) {
	dir := newNode(t)
	put(t, startedAt(dir, siteA, "db", "events.sql"), "ALTER EVENT a ENABLE;")
	if _, err := WriteAccount(dir, siteA, "db", "pw"); err != nil {
		t.Fatal(err)
	}
	p := startedAt(dir, siteA, "db", "account.sql")
	// The account comes first: the server skips what follows a statement that fails.
	if got, want := read(t, p), AccountSQL("pw")+"ALTER EVENT a ENABLE;"; got != want {
		t.Errorf("with events: %q, want %q", got, want)
	}
	if err := os.Remove(startedAt(dir, siteA, "db", "events.sql")); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteAccount(dir, siteA, "db", "pw"); err != nil {
		t.Fatal(err)
	}
	if got := read(t, p); strings.Contains(got, "EVENT a") {
		t.Errorf("without events: %q", got)
	}
	// Events that cannot be read would stay off without a word.
	if err := os.MkdirAll(startedAt(dir, siteA, "db", "events.sql", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteAccount(dir, siteA, "db", "pw"); err == nil {
		t.Error("events that cannot be read are no error")
	}
}

func TestDatabaseNotes(t *testing.T) {
	dir := newNode(t)
	want := func(folder string, n Note, text string, there bool) {
		t.Helper()
		if got, ok, err := ReadNote(dir, siteA, folder, n); got != text || ok != there || err != nil {
			t.Errorf("%s of %s = %q, %v, %v; want %q, %v", n, folder, got, ok, err, text, there)
		}
	}
	want("db", NoteNoReplica, "", false)
	if err := ClearNote(dir, siteA, "db", NoteNoReplica); err != nil {
		t.Errorf("one that is not there: %v", err)
	}
	for _, text := range []string{"own-replication", "not-innodb"} {
		if err := SetNote(dir, siteA, "db", NoteNoReplica, text); err != nil {
			t.Fatal(err)
		}
	}
	if err := SetNote(dir, siteA, "db", NoteWithoutSettings, ""); err != nil {
		t.Fatal(err)
	}
	want("db", NoteNoReplica, "not-innodb", true)
	want("db", NoteWithoutSettings, "", true)
	want("db", NoteRefused, "", false)
	want("other", NoteNoReplica, "", false)
	if err := ClearNote(dir, siteA, "db", NoteNoReplica); err != nil {
		t.Fatal(err)
	}
	want("db", NoteNoReplica, "", false)
	want("db", NoteWithoutSettings, "", true)
	if err := SetNote(dir, siteA, "../db", NoteNoReplica, "x"); err == nil {
		t.Error("a bad folder went through")
	}
}

func TestRemoveAccount(t *testing.T) {
	dir := newNode(t)
	if _, err := WriteAccount(dir, siteA, "db", "pw"); err != nil {
		t.Fatal(err)
	}
	put(t, startedAt(dir, siteA, "db", "events.sql"), "-- none")
	for range 2 {
		if err := RemoveAccount(dir, siteA, "db"); err != nil {
			t.Fatal(err)
		}
	}
	if exists(t, startedAt(dir, siteA, "db", "account.sql")) || !exists(t, startedAt(dir, siteA, "db", "events.sql")) {
		t.Error("the account's file is still there, or more than that is gone")
	}
	if err := RemoveAccount(dir, siteA, "../db"); err == nil {
		t.Error("a bad folder went through")
	}
}

func TestForgetRefusals(t *testing.T) {
	dir := newNode(t)
	for _, folder := range []string{"db", "db data"} {
		for _, n := range []Note{NoteRefused, NoteWithoutSettings} {
			if err := errors.Join(SetNote(dir, siteA, folder, n, "x"), SetNote(dir, siteB, folder, n, "x")); err != nil {
				t.Fatal(err)
			}
		}
	}
	for range 2 {
		if err := ForgetRefusals(dir, siteA); err != nil {
			t.Fatal(err)
		}
	}
	for _, folder := range []string{"db", "db data"} {
		for n, want := range map[string][2]bool{siteA: {false, true}, siteB: {true, true}} {
			_, refused, err := ReadNote(dir, n, folder, NoteRefused)
			_, without, err2 := ReadNote(dir, n, folder, NoteWithoutSettings)
			if refused != want[0] || without != want[1] || err != nil || err2 != nil {
				t.Errorf("%s/%s: refused %v, without the settings %v, %v, %v", n, folder, refused, without, err, err2)
			}
		}
	}
	if err := ForgetRefusals(dir, "../"+siteA); err == nil {
		t.Error("a bad site went through")
	}
}

func TestDatabaseSites(t *testing.T) {
	dir := newNode(t)
	if got, err := DatabaseSites(dir); len(got) != 0 || err != nil {
		t.Errorf("before there is any: %q, %v", got, err)
	}
	if err := errors.Join(SetStarted(dir, siteB, "db"), SetStarted(dir, siteA, "db"), SetStarted(dir, siteA, "other")); err != nil {
		t.Fatal(err)
	}
	put(t, startedAt(dir, "from-replica.json"), "{}")
	put(t, startedAt(dir, "no site", "db", "started"), "")
	if got, err := DatabaseSites(dir); !slices.Equal(got, []string{siteA, siteB}) || err != nil {
		t.Errorf("%q, %v", got, err)
	}
}

func TestRemoveDatabases(t *testing.T) {
	dir := newNode(t)
	for _, site := range []string{siteA, siteB} {
		if _, err := WriteAccount(dir, site, "db", "pw"); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := RemoveDatabases(dir, siteA); err != nil {
			t.Fatal(err)
		}
	}
	if exists(t, startedAt(dir, siteA)) || !exists(t, startedAt(dir, siteB, "db", "account.sql")) {
		t.Error("not the site's folder, or more than that, is gone")
	}
	for _, bad := range []string{"", "..", "../" + siteB} {
		if err := RemoveDatabases(dir, bad); err == nil {
			t.Errorf("%q went through", bad)
		}
	}
}

// After the node left its cluster nothing may be made there again.
func TestNothingOfADatabaseIsWrittenAfterTheNodeLeft(t *testing.T) {
	dir := t.TempDir()
	if _, err := WriteAccount(dir, siteA, "db", "pw"); err == nil {
		t.Error("the account's file was written")
	}
	if err := SetNote(dir, siteA, "db", NoteRefused, "x"); err == nil {
		t.Error("a note was written")
	}
	if err := RemoveDatabases(dir, siteA); err != nil {
		t.Errorf("nothing to remove: %v", err)
	}
}

func TestLacksText(t *testing.T) {
	for note, want := range map[string]string{
		"":              "",
		"nonsense":      "",
		LacksNothing:    "",
		LacksUnknown:    "may lack the last changes of the node it ran on before",
		"1 0":           "lacks the last transaction of the node it ran on before",
		"5 0":           "lacks the last 5 transactions of the node it ran on before",
		"5 512":         "lacks the last 5 transactions of the node it ran on before: its server reached its memory limit of 512 MB",
		"5 0\nanything": "lacks the last 5 transactions of the node it ran on before",
	} {
		if got := LacksText(note); got != want {
			t.Errorf("%q: %q, want %q", note, got, want)
		}
	}
}
