package fsx

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"
)

func TestWalkEntries(t *testing.T) {
	_, root := tree(t, map[string]string{"a/f": "content of a/f", "a/b/g": "g", "h": "h"})
	got := map[string]string{}
	err := WalkEntries(root, 5, func(e Entry) error {
		if e.Info.IsDir() {
			got[e.Path] = "folder"
			return nil
		}
		f, fi, err := e.Open()
		if err != nil {
			return err
		}
		defer f.Close()
		b, err := io.ReadAll(f)
		if fi.Size() != int64(len(b)) {
			t.Errorf("%s: %d bytes, its info says %d", e.Path, len(b), fi.Size())
		}
		got[e.Path] = string(b)
		return err
	}, nil)
	want := map[string]string{"a": "folder", "a/f": "content of a/f", "a/b": "folder", "a/b/g": "g", "h": "h"}
	if err != nil || fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("walked %v (%v), want %v", got, err, want)
	}
}

// The number of names a walk goes through is not up to whoever fills the tree.
func TestWalkEntriesStopsAtTooManyNames(t *testing.T) {
	_, root := tree(t, map[string]string{"a/1": "", "a/2": "", "b/1": "", "b/2": "", "c": ""})
	for max, whole := range map[int]bool{7: true, 6: false, 2: false, 0: false} {
		var walked []string
		err := WalkEntries(root, max, func(e Entry) error {
			walked = append(walked, e.Path)
			return nil
		}, func(string, error) error {
			t.Error("asked whether to go on without the rest")
			return nil
		})
		if whole && (err != nil || len(walked) != 7) || !whole && (!errors.Is(err, ErrTooMany) || len(walked) > max) {
			t.Errorf("%d names: walked %v, %v", max, slices.Sorted(slices.Values(walked)), err)
		}
	}
}
