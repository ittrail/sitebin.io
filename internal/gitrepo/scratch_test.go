package gitrepo

import (
	"strings"
	"testing"
)

// Git's scratch files are told from content by their place and shape.
func TestScratch(t *testing.T) {
	for rel, want := range map[string]bool{
		"HEAD.lock":                       true,
		"packed-refs.lock":                true,
		"refs/heads/main.lock":            true,
		"objects/pack/tmp_pack_x":         true,
		"objects/pack/.tmp-1-pack-x.pack": true,
		"objects/ab/tmp_obj_x":            true,
		"objects/incoming-x":              true,
		"objects/tmp_objdir-incoming-x":   true,
		"HEAD":                            false,
		"refs/heads/tmp_fix":              false,
		"refs/heads/incoming-mail":        false,
		"objects/pack/pack-x.pack":        false,
		"objects/pack/incoming-x":         false,
		"tmp_pack_x":                      false,
		"objects":                         false,
		"gc.pid":                          false,
		"objects/info/commit-graph":       false,
	} {
		segs := strings.Split(rel, "/")
		if got := Scratch(segs, len(segs)-1); got != want {
			t.Errorf("Scratch(%s) = %v, want %v", rel, got, want)
		}
	}
}
