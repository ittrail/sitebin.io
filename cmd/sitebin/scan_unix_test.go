//go:build unix

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/store"
)

// A folder nobody can read does not end the scan, or hide the rest of the
// site: it is named, and the last lines say that the scan is not complete.
func TestCLIScanGoesOnPastAClosedFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission bits do not bind root")
	}
	st := cliStore(t)
	kit, _, clean := sitesFromBefore(t, st)
	closed := func(name, dir string) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.Mkdir(p, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(p, 0o755) })
	}
	closed("aaa", kit.ContentDir())
	closed("a\x1b[2Jb", clean.ContentDir()) // a name that would clear the screen
	for i := range 12 {
		closed("c"+strconv.Itoa(10+i), clean.ContentDir())
	}
	var out bytes.Buffer
	if err := scanSites(st, &out, "", true, false); err != nil {
		t.Fatal(err)
	}
	o := out.String()
	for _, want := range []string{
		kit.ViewID, "not scanned, it cannot be read: aaa\n", "would be HELD", "1 would be held",
		clean.ViewID, `not scanned, it cannot be read: "a\x1b[2Jb"`, "c18\n", "and 3 more",
		"3 site(s) scanned",
		"2 site(s) were scanned only in part: 14 folders or files cannot be read (named above).",
	} {
		if !strings.Contains(o, want) {
			t.Errorf("the report lacks %q:\n%s", want, o)
		}
	}
	if strings.Contains(o, "\x1b") || strings.Contains(o, "c19") {
		t.Errorf("the report:\n%q", o)
	}

	// The whole site is held all the same.
	out.Reset()
	if err := scanSites(st, &out, kit.EditID, false, true); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.ByViewID(kit.ViewID); got.Meta.Locked == nil || !strings.Contains(out.String(), "1 site(s) were scanned only in part: 1 folders or files") {
		t.Errorf("after --lock: %+v\n%s", got.Meta.Locked, out.String())
	}
}

// The same for a folder nested too deep, with nothing found beside it.
func TestCLIScanGoesOnPastAFolderTooDeep(t *testing.T) {
	st := cliStore(t)
	kit, _, clean := sitesFromBefore(t, st)
	for _, s := range []*store.Site{kit, clean} {
		if err := os.MkdirAll(filepath.Join(s.ContentDir(), "aaa"+strings.Repeat("/d", fsx.MaxDepth+1)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	if err := scanSites(st, &out, "", true, false); err != nil {
		t.Fatal(err)
	}
	o := out.String()
	for _, want := range []string{
		"would be HELD", "1 would be held", clean.ViewID, "not scanned, it cannot be read: aaa/d/", "3 site(s) scanned",
		"2 site(s) were scanned only in part: 2 folders or files cannot be read (named above).",
	} {
		if !strings.Contains(o, want) {
			t.Errorf("the report lacks %q:\n%s", want, o)
		}
	}
	for _, l := range strings.Split(o, "\n") {
		if len(l) > 300 {
			t.Errorf("a line of %d characters", len(l))
		}
	}
}
