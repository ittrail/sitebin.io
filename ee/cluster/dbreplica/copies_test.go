//go:build ee

package dbreplica

import (
	"errors"
	"io/fs"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestMakeCopy(t *testing.T) {
	dir := newNode(t)
	seen := map[string]bool{}
	for range 5 {
		data, err := MakeCopy(dir, siteA, "db")
		if err != nil || !dataRe.MatchString(data) || seen[data] {
			t.Fatalf("MakeCopy = %q, %v", data, err)
		}
		seen[data] = true
		if fi, err := os.Stat(at(dir, siteA, "db", data)); err != nil || !fi.IsDir() {
			t.Errorf("%s: %v, %v", data, fi, err)
		}
	}
	if got, err := ListCopies(dir, siteA, "db"); err != nil || len(got) != len(seen) {
		t.Errorf("ListCopies = %q, %v", got, err)
	}
	if err := os.RemoveAll(at(dir)); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dir + "/cluster"); err != nil {
		t.Fatal(err)
	}
	if data, err := MakeCopy(dir, siteA, "db"); err == nil {
		t.Errorf("a node that has left makes %s", data)
	}
}

func TestRemoveCopy(t *testing.T) {
	dir := newNode(t)
	aCopy(t, dir, siteA, "db", "d-00000001")
	aCopy(t, dir, siteA, "db", "d-00000002")
	aCopy(t, dir, siteA, "db", "d-00000003")
	aCopy(t, dir, siteA, "db", "kept-20260302-0123abcd")
	r := seeded("db")
	r.Data, r.Old = "d-00000001", "d-00000002"
	save(t, dir, siteA, r)
	for _, data := range []string{"d-00000001", "d-00000002", "kept-20260302-0123abcd", "", "..", "state.json"} {
		if err := RemoveCopy(dir, siteA, "db", data); err == nil {
			t.Errorf("%q is removed", data)
		}
	}
	requireCopy(t, dir, siteA, "db", "d-00000001", "d-00000001")
	requireCopy(t, dir, siteA, "db", "d-00000002", "d-00000002")
	requireCopy(t, dir, siteA, "db", "kept-20260302-0123abcd", "kept-20260302-0123abcd")
	for range 2 { // one that is not there is no error
		if err := RemoveCopy(dir, siteA, "db", "d-00000003"); err != nil {
			t.Error(err)
		}
	}
	if exists(t, at(dir, siteA, "db", "d-00000003")) {
		t.Error("it is still there")
	}
	put(t, at(dir, siteA, "db", "d-00000004"), "") // what a take-over that was cut left
	if err := RemoveCopy(dir, siteA, "db", "d-00000004"); err != nil || exists(t, at(dir, siteA, "db", "d-00000004")) {
		t.Errorf("a file in the place of a copy: %v", err)
	}

	// A record that cannot be read may name any of them.
	aCopy(t, dir, siteA, "db", "d-00000003")
	put(t, at(dir, siteA, "db", "state.json"), "{")
	if err := RemoveCopy(dir, siteA, "db", "d-00000003"); err == nil {
		t.Error("it is removed beside a record that cannot be read")
	}
	requireCopy(t, dir, siteA, "db", "d-00000003", "d-00000003")
}

func TestListUnnamed(t *testing.T) {
	dir := newNode(t)
	for _, name := range []string{"d-00000001", "d-00000002", "d-00000003", "kept-20260302-0123abcd"} {
		aCopy(t, dir, siteA, "db", name)
	}
	aCopy(t, dir, siteA, "other", "d-00000001") // without a record
	put(t, at(dir, siteA, "db", "d-00000004"), "")
	put(t, at(dir, siteA, "db", "d-00000005"), "somebody's")
	r := seeded("db")
	r.Data, r.Old = "d-00000001", "d-00000002"
	save(t, dir, siteA, r)
	got, err := ListUnnamed(dir, siteA)
	want := map[string][]string{"db": {"d-00000003", "d-00000004"}, "other": {"d-00000001"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("ListUnnamed = %q, %v", got, err)
	}
	put(t, at(dir, siteA, "db", "state.json"), "{")
	if got, err := ListUnnamed(dir, siteA); err == nil || len(got) != 1 || len(got["other"]) != 1 {
		t.Errorf("with a record that cannot be read: %q, %v", got, err)
	}
}

func TestARecordThatSaysNothingValidIsSetAside(t *testing.T) {
	dir := newNode(t)
	record := at(dir, siteA, "db", "state.json")
	if name, err := SetAside(dir, siteA, "db"); err == nil {
		t.Errorf("there is none, and %s is made", name)
	}
	save(t, dir, siteA, seeded("db"))
	if name, err := SetAside(dir, siteA, "db"); err == nil {
		t.Errorf("it can be read, and %s is made", name)
	}
	if got, err := ListAside(dir, siteA, "db"); err != nil || len(got) != 0 {
		t.Errorf("ListAside = %q, %v", got, err)
	}

	var names []string
	for _, text := range []string{`{"folder":"db"`, `{"folder":"db","service":"db","state":"from-a-later-version"}`} {
		put(t, record, text)
		if _, _, err := Load(dir, siteA, "db"); !errors.Is(err, ErrInvalid) {
			t.Fatalf("Load: %v", err)
		}
		var name string
		for range 2 { // after a crash it is done again
			var err error
			if name, err = SetAside(dir, siteA, "db"); err != nil {
				t.Fatal(err)
			}
		}
		if b, err := os.ReadFile(at(dir, siteA, "db", name)); err != nil || string(b) != text {
			t.Errorf("%s: %q, %v", name, b, err)
		}
		if b, err := os.ReadFile(record); err != nil || string(b) != text {
			t.Errorf("the record itself: %q, %v", b, err)
		}
		names = append(names, name)
	}
	slices.Sort(names)
	if got, err := ListAside(dir, siteA, "db"); err != nil || !slices.Equal(got, names) || names[0] == names[1] {
		t.Errorf("ListAside = %q, %v, want %q", got, err, names)
	}
	save(t, dir, siteA, filesOnly("db"))
	if s := ListSite(dir, siteA); s.Err != nil || len(s.Records) != 1 {
		t.Errorf("beside the new record: %+v", s)
	}
	if u, err := ListUnknown(dir, siteA); err != nil || len(u) != 0 {
		t.Errorf("ListUnknown = %q, %v", u, err)
	}
}

// Only what a record says makes it no record. A disk that cannot be read does not.
func TestARecordThatCannotBeReadIsNotInvalid(t *testing.T) {
	dir := newNode(t)
	if err := os.MkdirAll(at(dir, siteA, "db", "state.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Load(dir, siteA, "db"); err == nil || errors.Is(err, ErrInvalid) || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Load: %v", err)
	}
	if name, err := SetAside(dir, siteA, "db"); err == nil || errors.Is(err, ErrInvalid) {
		t.Errorf("SetAside = %q, %v", name, err)
	}
}

func TestAnUnknownOptionSaysWhatToWrite(t *testing.T) {
	if s := ReasonUnknownOption.Text(); !strings.Contains(s, "loose-") {
		t.Errorf("%q", s)
	}
}
