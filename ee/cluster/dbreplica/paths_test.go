//go:build ee

package dbreplica

import (
	"path"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/store"
)

// The package imports nothing of Sitebin's, so it states the two name rules
// again. They must say what the core says.
func TestNameRulesFollowTheCore(t *testing.T) {
	for _, name := range []string{
		"db", "off", "Data", "my data", "d", "..a", "a..", "-x", "~", "日本", "a:b", "ab:c", "_raw", "_RAW", "_sitebin", "meta.json",
		"META.json", "meta.jsonx", "", ".", "..", ".off", ".sitebin-x", "a/b", "/a", "a/", `a\b`, "a\x00", "a\n", "a\x7f",
		"a\u0080", strings.Repeat("a", 255), strings.Repeat("a", 256), strings.Repeat("ä", 127), strings.Repeat("ä", 128), " ",
	} {
		if got, want := ValidFolder(name), store.ValidVolumeFolder(name); got != want {
			t.Errorf("ValidFolder(%q) = %v, the store says %v", name, got, want)
		}
	}
	// No compose file can name this one (YAML is UTF-8), and JSON could not keep it.
	if ValidFolder("d\xffb") {
		t.Error("a name that is not UTF-8 passed")
	}
	for _, id := range []string{ids.NewViewID(), siteA, siteB, "", siteA[1:], siteA + "a", siteA + "\n", siteA[:25] + "1", siteA[:25] + "A", "../" + siteA[3:]} {
		if got, want := ValidSite(id), ids.ValidID(id); got != want {
			t.Errorf("ValidSite(%q) = %v, the core says %v", id, got, want)
		}
	}
}

func TestValidService(t *testing.T) {
	for name, want := range map[string]bool{
		"db": true, "d": true, "my-db2": true, "a" + strings.Repeat("b", 31): true,
		"": false, "Db": false, "2db": false, "-db": false, "my_db": false, "my.db": false, "../db": false, "db\n": false,
		"a" + strings.Repeat("b", 32): false,
	} {
		if got := ValidService(name); got != want {
			t.Errorf("ValidService(%q) = %v", name, got)
		}
	}
}

func TestDataPath(t *testing.T) {
	for want, got := range map[string]string{
		"cluster/node/replicas/" + siteA + "/db/d-0123abcd":                  DataPath(siteA, "db", "d-0123abcd"),
		"cluster/node/replicas/" + siteA + "/my data/kept-20260301-0123abcd": DataPath(siteA, "my data", "kept-20260301-0123abcd"),
		"cluster/node/replicas/" + siteA + "/db/kept-20260301T010203Z-01ab":  DataPath(siteA, "db", "kept-20260301T010203Z-01ab"),
	} {
		if got != want {
			t.Errorf("DataPath = %q, want %q", got, want)
		}
	}
	// Whoever uses the answer all the same must never meet another folder.
	for _, p := range [][3]string{
		{"", "db", "d-0123abcd"}, {"..", "db", "d-0123abcd"}, {siteA, "", "d-0123abcd"}, {siteA, "..", "d-0123abcd"},
		{siteA, "a/b", "d-0123abcd"}, {siteA, "db", ""}, {siteA, "db", "."}, {siteA, "db", ".."}, {siteA, "db", "../db2"},
		{siteA, "db", "state.json"}, {siteA, "db", "/etc"}, {siteA, "db", "d-0123abcd\n"},
	} {
		got := DataPath(p[0], p[1], p[2])
		rest, below := strings.CutPrefix(got, Dir+"/")
		if !below || path.Clean(got) != got || !strings.HasPrefix(rest, ".") {
			t.Errorf("DataPath(%q) = %q, which could be somebody's", p, got)
		}
	}
}
