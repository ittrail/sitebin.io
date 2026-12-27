package snapshots

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// Before the trees are swapped every container goes that has one of the instance's
// folders mounted: those of its projects, and on a cluster's node those of its
// database replicas. One that cannot be removed does not keep the others.
//
// A cluster's node leaves the containers of another node on the same Engine alone.
// One from before it joined has no node's name on it, and is its own.
func TestInstanceRestoreRemovesReplicaContainers(t *testing.T) {
	var removed []string
	fail := ""
	containers := map[string]map[string]string{
		"app":           {"io.sitebin.managed": "true", "io.sitebin.node": "node1"},
		"replica":       {"io.sitebin.replica": "true", "io.sitebin.node": "node1"},
		"older":         {"io.sitebin.managed": "true"},
		"other app":     {"io.sitebin.managed": "true", "io.sitebin.node": "node2"},
		"other replica": {"io.sitebin.replica": "true", "io.sitebin.node": "node2"},
		"foreign":       {"other": "true"},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/containers/json":
			var f struct{ Label []string }
			if err := json.Unmarshal([]byte(r.URL.Query().Get("filters")), &f); err != nil || len(f.Label) != 1 || r.URL.Query().Get("all") != "1" {
				t.Errorf("the list is asked for with %s", r.URL.RawQuery) // the Engine lists what has all labels
			}
			list := []map[string]any{}
			for id, labels := range containers {
				if key, value, _ := strings.Cut(f.Label[0], "="); labels[key] == value {
					list = append(list, map[string]any{"Id": id, "Labels": labels})
				}
			}
			json.NewEncoder(w).Encode(list)
		case r.Method == "DELETE" && r.URL.Query().Get("force") == "1":
			id := strings.TrimPrefix(r.URL.Path, "/containers/")
			if id == fail {
				http.Error(w, "busy", http.StatusInternalServerError)
				return
			}
			removed = append(removed, id)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("%s %s", r.Method, r.URL)
		}
	}))
	defer srv.Close()
	d := &dockerClient{c: &http.Client{Transport: hostOf(strings.TrimPrefix(srv.URL, "http://"))}}
	for node, want := range map[string][]string{"node1": {"app", "older", "replica"}, "": {"app", "older", "other app", "other replica", "replica"}} {
		removed = nil
		if n, err := d.RemoveManaged(t.Context(), node); err != nil || n != len(want) {
			t.Errorf("node %q: %d removed, %v", node, n, err)
		}
		slices.Sort(removed)
		if !slices.Equal(removed, want) {
			t.Errorf("node %q: removed %v, want %v", node, removed, want)
		}
	}
	removed, fail = nil, "app"
	n, err := d.RemoveManaged(t.Context(), "node1")
	slices.Sort(removed)
	if err == nil || n != 2 || !slices.Equal(removed, []string{"older", "replica"}) {
		t.Errorf("one that is busy: %d removed, %v, %v", n, removed, err)
	}
}

// hostOf sends every request to one host.
type hostOf string

func (h hostOf) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.URL.Host = string(h)
	return http.DefaultTransport.RoundTrip(r)
}
