//go:build ee

package dbreplica

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func startedAt(dir string, parts ...string) string {
	return filepath.Join(append([]string{dir, "cluster", "node", "databases"}, parts...)...)
}

func TestStarted(t *testing.T) {
	dir := newNode(t)
	want := func(site, folder string, want bool) {
		t.Helper()
		if got, err := Started(dir, site, folder); got != want || err != nil {
			t.Errorf("Started(%s, %q) = %v, %v; want %v", site, folder, got, err, want)
		}
	}
	want(siteA, "db", false)
	if err := ClearStarted(dir); err != nil {
		t.Fatalf("with nothing to clear: %v", err)
	}
	for range 2 {
		if err := SetStarted(dir, siteA, "db"); err != nil {
			t.Fatal(err)
		}
	}
	if err := SetStarted(dir, siteB, "db data"); err != nil {
		t.Fatal(err)
	}
	want(siteA, "db", true)
	want(siteA, "db data", false)
	want(siteB, "db data", true)

	// Events switched on by a take-over are another node's business from now on;
	// what else is kept there is not this file's.
	if err := WriteEvents(dir, siteA, "db", []byte("-- none\n")); err != nil {
		t.Fatal(err)
	}
	put(t, startedAt(dir, siteA, "db", "account.sql"), "-- none")
	put(t, startedAt(dir, "from-replica.json"), "{}")
	if err := ClearStarted(dir); err != nil {
		t.Fatal(err)
	}
	want(siteA, "db", false)
	want(siteB, "db data", false)
	if _, there, err := ReadEvents(dir, siteA, "db"); there || err != nil {
		t.Errorf("the events of a take-over are still switched on: %v", err)
	}
	if !exists(t, startedAt(dir, siteA, "db", "account.sql")) || !exists(t, startedAt(dir, "from-replica.json")) {
		t.Error("ClearStarted removed more than it should")
	}
}

// The databases of a site may not be known. Then a person vouches for all of
// them, and that is over when the node follows again, too.
func TestSiteStarted(t *testing.T) {
	dir := newNode(t)
	want := func(site string, want bool) {
		t.Helper()
		if got, err := SiteStarted(dir, site); got != want || err != nil {
			t.Errorf("SiteStarted(%s) = %v, %v; want %v", site, got, err, want)
		}
	}
	if err := SetStarted(dir, siteA, "db"); err != nil {
		t.Fatal(err)
	}
	want(siteA, false)
	if err := SetSiteStarted(dir, siteA); err != nil {
		t.Fatal(err)
	}
	want(siteA, true)
	want(siteB, false)
	if on, err := Started(dir, siteA, "other"); on || err != nil {
		t.Errorf("one of its folders: %v, %v", on, err)
	}
	if err := ClearStarted(dir); err != nil {
		t.Fatal(err)
	}
	want(siteA, false)
	if _, err := SiteStarted(dir, "../"+siteA); err == nil {
		t.Error("a bad name went through")
	}
	if err := SetSiteStarted(dir, ""); err == nil {
		t.Error("no name went through")
	}
}

// What a node noted about a database speaks of data that lay here while it was
// the writer. It says nothing about the copy it gets as a follower.
func TestAFollowersStartForgetsTheNotes(t *testing.T) {
	dir := newNode(t)
	notes := []Note{NoteNoReplica, NoteRefused, NoteWithoutSettings}
	for _, n := range notes {
		if err := SetNote(dir, siteA, "db", n, "x"); err != nil {
			t.Fatal(err)
		}
	}
	if err := ClearStarted(dir); err != nil {
		t.Fatal(err)
	}
	for _, n := range notes {
		if _, there, err := ReadNote(dir, siteA, "db", n); there || err != nil {
			t.Errorf("%s: %v, %v", n, there, err)
		}
	}
}

func TestChecked(t *testing.T) {
	dir := newNode(t)
	want := func(want Checked, wantOK bool) {
		t.Helper()
		if got, ok, err := LoadChecked(dir); err != nil || ok != wantOK || !reflect.DeepEqual(got, want) {
			t.Errorf("LoadChecked = %+v, %v, %v; want %+v, %v", got, ok, err, want, wantOK)
		}
	}
	want(Checked{}, false)
	for _, c := range []Checked{{Epoch: 3, Open: map[string][]string{siteA: {"app", "db"}, siteB: {}}}, {Epoch: 3}} {
		if err := SaveChecked(dir, c); err != nil {
			t.Fatal(err)
		}
		want(c, true)
	}
	if err := SetSiteStarted(dir, siteA); err != nil {
		t.Fatal(err)
	}
	want(Checked{Epoch: 3}, true)

	file := filepath.Join(dir, filepath.FromSlash(checkedPath))
	for _, broken := range []string{"", "{", "{}", `{"open":{"` + siteA + `":["db"]}}`, `{"epoch":3,"open":["` + siteA + `"]}`} {
		if err := os.WriteFile(file, []byte(broken), 0o600); err != nil {
			t.Fatal(err)
		}
		if c, ok, err := LoadChecked(dir); ok || err == nil {
			t.Errorf("%q: %+v, %v, %v", broken, c, ok, err)
		}
	}
	if err := ClearStarted(dir); err != nil {
		t.Fatal(err)
	}
	want(Checked{}, false)
}

// One site that cannot be read does not keep the others from being cleared,
// and is told.
func TestClearStartedGoesOnAfterAnError(t *testing.T) {
	dir := newNode(t)
	put(t, filepath.Join(startedAt(dir, siteA, "db", "started"), "in the way"), "")
	if err := SetStarted(dir, siteB, "db"); err != nil {
		t.Fatal(err)
	}
	if err := ClearStarted(dir); err == nil {
		t.Error("no error")
	}
	if on, err := Started(dir, siteB, "db"); on || err != nil {
		t.Errorf("the other site: %v, %v", on, err)
	}
}

func TestStartedOfABadNameOrAfterTheNodeLeft(t *testing.T) {
	dir := newNode(t)
	for _, n := range [][2]string{{"../" + siteA, "db"}, {"", "db"}, {siteA, "../db"}, {siteA, ".off"}, {siteA, ""}} {
		if on, err := Started(dir, n[0], n[1]); on || err == nil {
			t.Errorf("Started(%q) = %v, %v", n, on, err)
		}
		if err := SetStarted(dir, n[0], n[1]); err == nil {
			t.Errorf("SetStarted(%q) went through", n)
		}
	}
	if err := os.RemoveAll(filepath.Join(dir, "cluster", "node")); err != nil {
		t.Fatal(err)
	}
	if err := SetStarted(dir, siteA, "db"); err == nil || exists(t, filepath.Join(dir, "cluster", "node")) {
		t.Errorf("after the node left: %v", err)
	}
	if err := ClearStarted(dir); err != nil {
		t.Errorf("ClearStarted after the node left: %v", err)
	}
}
