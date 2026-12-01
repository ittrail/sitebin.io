//go:build ee

package containers

import (
	"slices"
	"sort"

	"github.com/ittrail/sitebin.io/internal/ext"
)

// UsesDatabase reports whether a compose file runs a database: a service on
// a catalogue image that keeps database files (Image.DataPaths; today
// mysql-8.4 and alpine-postgres-18). A promoted node may hold those files
// as a hot copy, copied while the server ran. The answer comes from the
// catalogue, so an image added to it later is covered too. A file that does
// not parse runs nothing: false.
func UsesDatabase(compose []byte) bool {
	spec, err := Parse(compose)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(spec.Services, func(s Service) bool { return len(s.Image.DataPaths) > 0 })
}

// DatabaseSites are the view ids of the enabled container sites whose
// compose file UsesDatabase, sorted (the cluster CLI and console get it
// from the provider, since ee/cluster does not import this package).
func DatabaseSites(sites []ext.ContainerSite) []string {
	var out []string
	for _, cs := range sites {
		if cs.Container && cs.Enabled && cs.ComposeErr == "" && UsesDatabase(cs.Compose) {
			out = append(out, cs.ViewID)
		}
	}
	sort.Strings(out)
	return out
}
