//go:build ee

package dbreplica

import (
	"os"
	"reflect"
	"slices"
	"testing"
	"time"
)

// A copy of a site's files says of each database that came with it that it is
// complete here, and of no other one.
func TestACompleteCopyIsNoted(t *testing.T) {
	dir := newNode(t)
	filled, empty, none, left, gone, replica := filesOnly("a"), filesOnly("b"), filesOnly("c"), seeded("d"), filesOnly("e"), seeded("f")
	twice, dropped, late := seeded("h"), seeded("i"), seeded("j")
	filled.Files, filled.State, filled.Reason = false, None, ReasonOlderVersion
	empty.Files, empty.State, empty.Reason = false, None, ReasonEmpty
	none.Files = false
	left.Exclude = true
	gone.Files = false
	replica.Exclude, replica.Files, replica.State, replica.Reason = false, false, Broken, ReasonDiverged
	twice.Exclude, twice.Files, twice.Old, twice.OldSince = false, true, "d-0000000b", at0
	dropped.Exclude, late.Exclude = false, false
	save(t, dir, siteA, filled, empty, none, left, gone, replica, twice, dropped, late)
	for _, data := range []string{twice.Data, twice.Old} {
		put(t, at(dir, siteA, "h", data, "ibdata1"), data)
	}
	put(t, at(dir, siteA, "g", "state.json"), "{")
	for _, f := range []string{"a", "b", "c", "d", "f", "g", "h"} {
		put(t, at(dir, siteA, "..", "..", "..", "..", "sites", siteA, "files", f, "ibdata1"), "x")
	}
	if got, err := Uncopied(dir); err == nil || !slices.Equal(got, []string{siteA}) {
		t.Errorf("before: %v, %v, want the site, and that a record cannot be read", got, err)
	}
	if err := NoteCopied(dir, siteA, []string{"a", "b", "d", "e", "f", "g", "h"}, []string{"j"}); err == nil {
		t.Error("nothing is said of the record that cannot be read")
	}
	filled.Files, empty.Files, empty.Reason, none.Reason = true, true, "", ReasonEmpty
	// The files are newer than a replica that nobody looks after, which goes out of
	// use. So it does when its database is gone on the writer.
	for _, r := range []*Record{&replica, &twice, &dropped} {
		r.Old, r.Data, r.Use, r.Files, r.State, r.Reason = r.Data, "", UseFiles, true, None, ""
	}
	dropped.Files, dropped.Reason = false, ReasonEmpty
	for _, want := range []Record{filled, empty, none, left, gone, replica, twice, dropped, late} {
		got, ok, err := Load(dir, siteA, want.Folder)
		if want.Old != "" {
			if time.Since(got.OldSince) > time.Minute || !got.Since.Equal(got.OldSince) {
				t.Errorf("%s: out of use since %v, the record's %v", want.Folder, got.OldSince, got.Since)
			}
			want.OldSince, want.Since = got.OldSince, got.Since
		}
		if err != nil || !ok || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, %v\nwant %+v", want.Folder, got, err, want)
		}
	}
	// The record has room for one copy that is out of use: the one before is kept.
	if kept, err := ListKept(dir, siteA); err != nil || len(kept) != 1 || kept[0].Data() != "d-0000000b" || !kept[0].Waits || !kept[0].Since.Equal(at0) {
		t.Errorf("kept: %+v, %v", kept, err)
	}
	if held, err := Held(dir, siteA); err != nil || slices.ContainsFunc(held, func(h HeldFolder) bool { return h.Folder == "f" || h.Folder == "h" }) {
		t.Errorf("held back for a database that is complete in the files: %+v, %v", held, err)
	}
	if b, err := os.ReadFile(at(dir, siteA, "g", "state.json")); err != nil || string(b) != "{" {
		t.Errorf("the record that cannot be read: %q, %v", b, err)
	}

	// A site without a record gets none, and no folder.
	if err := NoteCopied(dir, siteB, []string{"db"}, nil); err != nil {
		t.Error(err)
	}
	if _, err := os.Lstat(at(dir, siteB)); !os.IsNotExist(err) {
		t.Errorf("a site without a record: %v", err)
	}
	if err := os.Remove(at(dir, siteA, "g", "state.json")); err != nil {
		t.Fatal(err)
	}
	none.Files, gone.Files, dropped.Files, late.Files = true, true, true, true
	save(t, dir, siteA, none, gone, dropped, late)
	if got, err := Uncopied(dir); err != nil || !slices.Equal(got, []string{siteA}) {
		t.Errorf("a replica is in use still: %v, %v", got, err)
	}
	if err := NoteCopied(dir, siteA, []string{"e", "j"}, nil); err != nil {
		t.Error(err)
	}
	if r, _, err := Load(dir, siteA, "j"); err != nil || r.Use != UseReplica {
		t.Errorf("a folder that is not here ended a replica: %+v, %v", r, err)
	}
	put(t, at(dir, siteA, "..", "..", "..", "..", "sites", siteA, "files", "j", "ibdata1"), "x")
	if err := NoteCopied(dir, siteA, []string{"e", "j"}, nil); err != nil {
		t.Error(err)
	}
	if got, err := Uncopied(dir); err != nil || len(got) != 0 {
		t.Errorf("after: %v, %v", got, err)
	}
}

// On a node that takes no part in replication any more, nothing of a site is left
// out of its copy: the replica stands still, and stays what a database would start
// from until its files are here.
func TestNothingIsLeftOut(t *testing.T) {
	dir := newNode(t)
	left, files := seeded("a"), filesOnly("b")
	left.Exclude = true
	save(t, dir, siteA, left, files)
	put(t, at(dir, siteB, "a", "state.json"), "{")
	if err := LeaveNothingOut(dir); err == nil {
		t.Error("nothing is said of the record that cannot be read")
	}
	left.Exclude = false
	for _, want := range []Record{left, files} {
		if got, ok, err := Load(dir, siteA, want.Folder); err != nil || !ok || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, %v\nwant %+v", want.Folder, got, err, want)
		}
	}
	if out, err := Excluded(dir, siteA); err != nil || len(out) != 0 {
		t.Errorf("left out: %v, %v", out, err)
	}
	if got, _ := Uncopied(dir); !slices.Equal(got, []string{siteA}) {
		t.Errorf("to be copied: %v", got)
	}
}
