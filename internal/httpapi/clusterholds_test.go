package httpapi

import (
	"net/http"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

// holdingNode is a cluster node that holds sites back from the other nodes.
type holdingNode struct {
	*fakeNode
	held  map[string]bool
	asked int
}

func (n *holdingNode) SiteHeld(viewID string) bool { n.asked++; return n.held[viewID] }

// The writer of a cluster holds a site back while its database is not complete
// in its files. As a file site it would run without that database, and the
// other nodes would drop their copy of it, which may be the only one. So it
// stays in container mode, whoever asks and however, and everything else about
// it can still be changed.
func TestAHeldSiteStaysInContainerMode(t *testing.T) {
	rt := &fakeRuntime{}
	withContainers(t, rt)
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"mode": "container"}, nil)
	edit := editIDFrom(t, c.EditURL)
	node := &holdingNode{fakeNode: newFakeNode(false, true), held: map[string]bool{c.ID: true}}
	e.api.SetCluster(node)
	mode := func() string {
		site, err := e.st.ByViewID(c.ID)
		if err != nil {
			t.Fatal(err)
		}
		return site.Meta.Mode
	}

	for _, to := range []string{"webserver", "viewer"} {
		w := e.putJSON(t, edit, c.EditPassword, map[string]any{"mode": to, "name": "Shop"})
		if w.Code != http.StatusConflict {
			t.Fatalf("to %s: %d %s", to, w.Code, w.Body)
		}
		for _, want := range []string{"database", store.ComposeFile + " is missing or broken, repair that first", "try again", "sitebin cluster status"} {
			if !strings.Contains(w.Body.String(), want) {
				t.Errorf("to %s: %s does not say %q", to, w.Body, want)
			}
		}
	}
	res := mcpCall(t, mcpClient(t, e, nil), "update_site", map[string]any{"edit_id": edit, "edit_password": c.EditPassword, "settings": map[string]any{"mode": "webserver"}})
	if !res.IsError || !strings.Contains(mcpText(res), "database") {
		t.Errorf("update_site: %v %s", res.IsError, mcpText(res))
	}
	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if mode() != store.ModeContainer || !site.Meta.Container.Enabled || site.Meta.Name != "" || len(rt.stopped) != 0 {
		t.Errorf("after the refusals: mode %s, %+v, name %q, stopped %v", mode(), site.Meta.Container, site.Meta.Name, rt.stopped)
	}

	node.asked = 0
	if w := e.putJSON(t, edit, c.EditPassword, map[string]any{"name": "Shop", "mode": "container"}); w.Code != http.StatusOK || node.asked != 0 {
		t.Errorf("another setting: %d %s, asked %d times", w.Code, w.Body, node.asked)
	}
	node.held[c.ID] = false
	if w := e.putJSON(t, edit, c.EditPassword, map[string]any{"mode": "webserver"}); w.Code != http.StatusOK || mode() != store.ModeWebserver {
		t.Errorf("once it is complete: %d %s, mode %s", w.Code, w.Body, mode())
	}
}

// A single instance holds nothing back, nor does a node that cannot say so, nor
// a build without containers whose folder has such a site.
func TestLeavingContainerModeWithoutHolds(t *testing.T) {
	for name, c := range map[string]struct {
		node    ext.ClusterNode
		runtime bool
	}{
		"a single instance":         {nil, true},
		"a node without holds":      {newFakeNode(false, true), true},
		"a build without a runtime": {nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			if c.runtime {
				withContainers(t, &fakeRuntime{})
			}
			e := newEnv(t, nil)
			created := e.createSite(t, nil, nil)
			site, err := e.st.ByViewID(created.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := e.st.Update(site, func(m *store.Meta) error {
				m.Mode, m.Container = store.ModeContainer, &store.ContainerMeta{Enabled: true}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			e.api.SetCluster(c.node)
			if w := e.putJSON(t, editIDFrom(t, created.EditURL), created.EditPassword, map[string]any{"mode": "webserver"}); w.Code != http.StatusOK {
				t.Errorf("%d %s", w.Code, w.Body)
			}
		})
	}
}
