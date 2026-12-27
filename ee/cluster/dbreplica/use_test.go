//go:build ee

package dbreplica

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAskingForAKeptCopy(t *testing.T) {
	t.Parallel()
	dir := newNode(t)
	at := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	u := Request{Folder: "db", Copy: "kept-20261130-0000000a", At: at}
	if asked, err := ListUses(dir, siteA); err != nil || len(asked) != 0 {
		t.Fatalf("before: %v, %v", asked, err)
	}
	if err := AskUse(dir, siteA, Request{Folder: "db", Copy: "d-0000000a"}); err == nil {
		t.Error("asked for a copy that is not kept")
	}
	if err := AskUse(dir, siteA, u); err != nil {
		t.Fatal(err)
	}
	if asked, err := ListUses(dir, siteA); err != nil || len(asked) != 1 || asked[0] != u {
		t.Fatalf("asked: %v, %v", asked, err)
	}
	if there, err := UseAsked(dir, siteA, "db"); !there || err != nil {
		t.Errorf("asked: %v, %v", there, err)
	}
	if there, err := UseAsked(dir, siteA, "other"); there || err != nil {
		t.Errorf("another folder: %v, %v", there, err)
	}

	u.Failed = "the copy is gone"
	for range 2 { // the same call finishes one that was cut
		if err := EndUse(dir, siteA, u); err != nil {
			t.Fatal(err)
		}
	}
	if asked, err := ListUses(dir, siteA); err != nil || len(asked) != 0 {
		t.Errorf("after the end: %v, %v", asked, err)
	}
	if failed, err := ListFailedUses(dir, siteA); err != nil || len(failed) != 1 || failed[0] != u {
		t.Errorf("failed: %v, %v", failed, err)
	}

	// Asking again takes the word for the last one away.
	u.Failed = ""
	if err := AskUse(dir, siteA, u); err != nil {
		t.Fatal(err)
	}
	if failed, err := ListFailedUses(dir, siteA); err != nil || len(failed) != 0 {
		t.Errorf("asked again: %v, %v", failed, err)
	}

	// Whoever is a follower now does not come back to it one day as the writer.
	if err := ClearStarted(dir); err != nil {
		t.Fatal(err)
	}
	if asked, err := ListUses(dir, siteA); err != nil || len(asked) != 0 {
		t.Errorf("on a follower: %v, %v", asked, err)
	}
	if failed, err := ListFailedUses(dir, siteA); err != nil || len(failed) != 1 || failed[0].Failed == "" {
		t.Errorf("on a follower: failed %v, %v", failed, err)
	}

	// What cannot be read is there, and is named.
	if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(Dir), siteA, "db", useName), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if asked, err := ListUses(dir, siteA); err == nil || len(asked) != 0 {
		t.Errorf("unreadable: %v, %v", asked, err)
	}
	if there, err := UseAsked(dir, siteA, "db"); !there || err != nil {
		t.Errorf("unreadable: %v, %v", there, err)
	}
	// A follower starts all the same, also with a record that cannot be read.
	if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(Dir), siteA, "db", recordName), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ClearStarted(dir); err != nil {
		t.Error(err)
	}
	if there, err := UseAsked(dir, siteA, "db"); there || err != nil {
		t.Errorf("unreadable, on a follower: %v, %v", there, err)
	}
}

func TestTakeBack(t *testing.T) {
	t.Parallel()
	dir := newNode(t)
	folder := filepath.Join(dir, filepath.FromSlash(Dir), siteA, "db")
	name := "kept-20261130-0000000a"
	if err := TakeBack(dir, siteA, "db", name); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("no copy: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(folder, "d-0000000a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Keep(dir, siteA, "db", "d-0000000a", Kept{Why: ReasonReplaced, Waits: true, Since: time.Date(2026, 11, 30, 1, 0, 0, 0, time.UTC)}); err != nil {
		t.Fatal(err)
	}
	note, err := os.ReadFile(filepath.Join(folder, name+noteSuffix))
	if err != nil {
		t.Fatal(err)
	}
	for _, when := range []string{"at once", "after a cut that left the note", "once more"} {
		if err := TakeBack(dir, siteA, "db", name); err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		entries, err := os.ReadDir(folder)
		if err != nil || len(entries) != 1 || entries[0].Name() != "d-0000000a" {
			t.Errorf("%s: %v, %v", when, entries, err)
		}
		if when == "at once" {
			if err := os.WriteFile(filepath.Join(folder, name+noteSuffix), note, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Two copies are never made one.
	if err := os.Mkdir(filepath.Join(folder, name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := TakeBack(dir, siteA, "db", name); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("both are there: %v", err)
	}
}
