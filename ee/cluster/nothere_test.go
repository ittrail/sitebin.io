//go:build ee

package cluster

import (
	"os"
	"slices"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/internal/store"
)

func listedNotHere(t *testing.T, dir, site string) []string {
	t.Helper()
	all, err := dbreplica.ListNotHere(dir)
	if err != nil {
		t.Fatal(err)
	}
	return all[site]
}

func emptyFile(path string) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.Mode().IsRegular() && fi.Size() == 0
}

// A node that leaves lists what did not stay, and only that.
func TestALeaveListsTheDatabasesThatDidNotStay(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	dir := joinNode(t, w, "node-b", "auto", Options{}).dir
	left, cut := mysqlSite(t, dir), mysqlSite(t, dir)
	saveRecord(t, dir, left, aReplica("db", time.Now()))
	saveRecord(t, dir, cut, aReplica("db", time.Now()))
	putFile(t, inSite(dir, cut, "db", "ibdata1"), "a part")
	if _, err := leaveBy(t, dir, nil, "--delete-copies"); err != nil {
		t.Fatal(err)
	}
	if got := listedNotHere(t, dir, left); !slices.Equal(got, []string{"db"}) {
		t.Errorf("listed: %v", got)
	}
	if got := listedNotHere(t, dir, cut); len(got) != 0 {
		t.Errorf("listed with files in the folder: %v", got)
	}
}

// A leave that was cut after the list was written, with the records gone and a
// place not kept, keeps it when it is run again.
func TestALeaveThatIsRepeatedKeepsThePlacesOfTheList(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	dir := joinNode(t, w, "node-b", "auto", Options{}).dir
	site := mysqlSite(t, dir)
	if err := dbreplica.NoteNotHere(dir, site, "db"); err != nil {
		t.Fatal(err)
	}
	b, err := encodeLeft(LeftMarker{NodeID: "aaaaaaaaaaaaaaaaaaaaaaaaaa", LeftAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if err := writeDurable(abs(dir, LeftFile), b); err != nil {
		t.Fatal(err)
	}
	out, err := leaveBy(t, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	wantIn(t, "leave", out, site+"/db")
	if !emptyFile(inSite(dir, site, "db")) || !slices.Equal(listedNotHere(t, dir, site), []string{"db"}) {
		t.Error("the place is not kept, or no longer listed")
	}
}

// Nothing goes while the list cannot be written.
func TestALeaveThatCannotListRemovesNothing(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	dir := joinNode(t, w, "node-b", "auto", Options{}).dir
	site := mysqlSite(t, dir)
	saveRecord(t, dir, site, aReplica("db", time.Now()))
	putFile(t, abs(dir, dbreplica.NotHereDir), "x")
	if _, err := leaveBy(t, dir, nil, "--delete-copies"); err == nil {
		t.Fatal("it left")
	}
	if _, held, err := dbreplica.Load(dir, site, "db"); !held || err != nil {
		t.Errorf("the record: %v, %v", held, err)
	}
}

// What a folder lacked when it left one cluster does not count in the next one,
// whose writer sends it the files.
func TestJoiningEndsTheList(t *testing.T) {
	w := newWriter(t, "node-w", Options{})
	dir := t.TempDir()
	site := "aaaaaaaaaaaaaaaaaaaaaaaaaa"
	if err := dbreplica.NoteNotHere(dir, site, "db"); err != nil {
		t.Fatal(err)
	}
	if _, err := Join(t.Context(), dir, joinCfg(w, newToken(t, w), "node-b", freeAddr(t)), ""); err != nil {
		t.Fatal(err)
	}
	if got := listedNotHere(t, dir, site); len(got) != 0 {
		t.Errorf("still listed: %v", got)
	}
}

// The entries end with `replica forget`, with a place that is no empty file any
// more, and with their site.
func TestAnEntryOfTheListEnds(t *testing.T) {
	dir := t.TempDir()
	site := mysqlSite(t, dir)
	note := func() {
		t.Helper()
		if err := dbreplica.NoteNotHere(dir, site, "db"); err != nil {
			t.Fatal(err)
		}
	}
	gone := func(by string) {
		t.Helper()
		if got := listedNotHere(t, dir, site); len(got) != 0 {
			t.Errorf("after %s it is still listed: %v", by, got)
		}
	}
	note()
	if _, err := store.ReserveVolumeAt(dir, site, "db"); err != nil {
		t.Fatal(err)
	}
	if not, err := dbreplica.NotHere(dir, site, "db"); !not || err != nil {
		t.Fatalf("with its empty file: %v, %v", not, err)
	}
	if err := os.MkdirAll(dir+"/cluster/node", 0o700); err != nil {
		t.Fatal(err)
	}
	for _, step := range forgetSteps(dir, HeldSite{Site: site, Folder: "db"}, time.Now()) {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	gone("forget")
	note()
	putFile(t, inSite(dir, site, "db", "ibdata1"), "restored")
	if not, err := dbreplica.NotHere(dir, site, "db"); not || err != nil {
		t.Errorf("with a folder in its place: %v, %v", not, err)
	}
	gone("a restore")
	note()
	back := unmount(t, dir)
	if not, err := dbreplica.NotHere(dir, site, "db"); !not || err == nil || len(listedNotHere(t, dir, site)) != 1 {
		t.Errorf("without its site: %v, %v", not, err)
	}
	back()
	if err := dbreplica.RemoveDatabases(dir, site); err != nil {
		t.Fatal(err)
	}
	gone("the site")
}
