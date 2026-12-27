//go:build ee

package containers

import (
	"slices"
	"sort"

	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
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

// ComposeServices are the services of a compose file, with their names, images
// and volumes as a start of it records them in meta.json, for whoever must know
// them of a site that has recorded none. A file that Parse refuses is an error:
// nobody knows then what the project keeps, and a database least of all.
func ComposeServices(compose []byte) ([]store.ContainerService, error) {
	spec, err := Parse(compose)
	if err != nil {
		return nil, err
	}
	out := make([]store.ContainerService, 0, len(spec.Services))
	for _, sv := range spec.Services {
		s := store.ContainerService{Name: sv.Name, Image: sv.Image.Name}
		for _, v := range sv.Volumes {
			s.Volumes = append(s.Volumes, v.String())
		}
		out = append(out, s)
	}
	return out, nil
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
