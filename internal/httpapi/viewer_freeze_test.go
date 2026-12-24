package httpapi

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/storetest"
)

// TestViewerLayoutIsCutByTheFreeze: the viewer layout's move (the wrapper
// written, the files moved into or out of _raw) runs as the store's change
// of the site, together with the mode that asks for it. Before the freeze it
// marks the site; after SetFollower(true) it is refused with ErrFollower, the
// tree unchanged and nothing marked.
func TestViewerLayoutIsCutByTheFreeze(t *testing.T) {
	for _, c := range []struct{ from, to string }{
		{"viewer", store.ModeWebserver}, // viewer.Remove
		{"webserver", store.ModeViewer}, // viewer.Apply
	} {
		t.Run(c.from+" to "+c.to, func(t *testing.T) {
			e := newEnv(t, nil)
			fields := map[string]string{}
			if c.from == "viewer" {
				fields["mode"] = "viewer"
			}
			files := map[string]string{"doc.txt": "a document"}
			open := e.createSite(t, fields, files)
			frozen := e.createSite(t, fields, files)
			m := &unitMarks{}
			e.st.OnUnitChanged(m.observe)

			layout := func(id string) error {
				site, err := e.st.ByViewID(id)
				if err != nil {
					t.Fatal(err)
				}
				if err := e.api.writeSettings(site, updateSet{Mode: &c.to}, nil, nil); err != nil {
					return err
				}
				if _, err := os.Stat(filepath.Join(site.ContentDir(), "doc.txt")); err != nil {
					t.Errorf("the file did not move with the mode: %v", err)
				}
				return nil
			}
			if err := layout(open.ID); err != nil {
				t.Fatal(err)
			}
			if got := m.take(); !slices.Contains(got, store.SiteUnit(open.ID)) {
				t.Errorf("the layout's move was not marked: marks %v", got)
			}

			e.st.SetFollower(true)
			m.take()
			before := storetest.Take(t, e.st.Root(), storetest.Options{})
			if err := layout(frozen.ID); !errors.Is(err, store.ErrFollower) {
				t.Errorf("the layout after the freeze: want ErrFollower, got %v", err)
			}
			site, err := e.st.ByViewID(frozen.ID)
			if err != nil {
				t.Fatal(err)
			}
			site.Meta.Mode = c.to
			if _, err := e.api.layOut(site); !errors.Is(err, store.ErrFollower) {
				t.Errorf("the files alone: want ErrFollower, got %v", err)
			}
			if diff := storetest.Diff(before, storetest.Take(t, e.st.Root(), storetest.Options{})); len(diff) > 0 {
				t.Errorf("the layout changed the site after the freeze:\n%s", strings.Join(diff, "\n"))
			}
			if got := m.take(); len(got) != 0 {
				t.Errorf("marked %v after the freeze", got)
			}
		})
	}
}
