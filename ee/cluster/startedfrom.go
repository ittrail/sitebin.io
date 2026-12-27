//go:build ee

package cluster

import (
	"os"
	"slices"
	"strings"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
)

// StartedFrom says of the sites with a database, after the promotion that
// began epoch, which of them started from a hot copy, and how many databases
// started from a replica instead. A site this writer holds back started
// nothing. With an error every other site counts as a hot copy.
func (n *Node) StartedFrom(epoch uint64, sites []string) (hot []string, fromReplica int, err error) {
	held := n.HeldSites()
	sites = slices.DeleteFunc(slices.Clone(sites), func(site string) bool {
		return slices.ContainsFunc(held, func(h HeldSite) bool { return h.Site == site })
	})
	taken, err := dbreplica.FromReplica(n.dir)
	if err != nil {
		return sites, 0, err
	}
	// A record still in use is a take-over that is due.
	replicas, _, err := planReplicas(n.dir, held)
	if err != nil {
		return sites, 0, err
	}
	for name, at := range taken {
		site, folder, _ := strings.Cut(name, "/")
		if at == epoch && !slices.ContainsFunc(replicas, func(r ReplicaPlan) bool { return r.Site == site && r.Folder == folder }) {
			replicas = append(replicas, ReplicaPlan{Site: site, Folder: folder})
		}
	}
	root, err := os.OpenRoot(n.dir)
	if err != nil {
		return sites, 0, err
	}
	defer root.Close()
	for _, site := range sites {
		if needsHotCopy(root, site, replicas) {
			hot = append(hot, site)
		}
	}
	return hot, len(replicas), nil
}
