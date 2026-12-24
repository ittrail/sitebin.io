//go:build ee

package containers

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// RemoveNodeContainers removes, from the Docker Engine at dockerHost, the
// containers and networks the cluster node `node` created, and with
// unlabelled also those no node labelled (a writer's from before it joined
// a cluster). It is how a node makes sure none of its projects still runs
// once it must not run them: a demotion, a former writer's start as a
// follower and a pending writer. Another
// node's objects, and anything that is not Sitebin's, are never touched.
//
// self is Sitebin's own container as configured (SITEBIN_CONTAINERS_SELF,
// Config.Self), "" to detect it as the manager does: it is detached from
// each network first, or the Engine refuses to remove the network.
//
// n is the number of containers removed. An error says what could not be
// listed or removed: a listing that fails removes nothing it has not
// identified, and a removal that fails leaves that object.
func RemoveNodeContainers(ctx context.Context, dockerHost, node string, unlabelled bool, self string) (int, error) {
	if node == "" {
		return 0, errors.New("containers: removing a node's containers needs the node's id")
	}
	c, err := NewClient(dockerHost)
	if err != nil {
		return 0, err
	}
	return removeNode(ctx, c, node, unlabelled, selfOrDetect(self))
}

// removeNode is RemoveNodeContainers on an engine. self is Sitebin's own
// container, which stays attached to the project networks it served: it is
// detached first, or the Engine refuses to remove a network.
func removeNode(ctx context.Context, eng engine, node string, unlabelled bool, self string) (int, error) {
	list, err := eng.ContainerList(ctx, labelManaged+"=true")
	if err != nil {
		return 0, fmt.Errorf("containers: list containers: %w", err)
	}
	n := 0
	var errs []error
	for _, c := range list {
		if !ownObject(c.Labels, node, unlabelled) {
			continue
		}
		if err := removeContainer(ctx, eng, c, func() bool { return false }); err != nil {
			errs = append(errs, fmt.Errorf("containers: remove container %s: %w", summaryName(c), err))
			continue
		}
		n++
	}
	nets, err := eng.NetworkList(ctx, labelManaged+"=true")
	if err != nil {
		return n, errors.Join(append(errs, fmt.Errorf("containers: list networks: %w", err))...)
	}
	for _, nw := range nets {
		if !ownObject(nw.Labels, node, unlabelled) {
			continue
		}
		if self != "" {
			if err := eng.NetworkDisconnect(ctx, nw.Name, self); err != nil {
				errs = append(errs, fmt.Errorf("containers: detach Sitebin from network %s: %w", nw.Name, err))
				continue
			}
		}
		if err := eng.NetworkRemove(ctx, nw.Name); err != nil {
			errs = append(errs, fmt.Errorf("containers: remove network %s: %w", nw.Name, err))
		}
	}
	return n, errors.Join(errs...)
}

// summaryName is a listed container's name, or its id.
func summaryName(c ContainerSummary) string {
	if len(c.Names) > 0 {
		return strings.TrimPrefix(c.Names[0], "/")
	}
	return c.ID
}
