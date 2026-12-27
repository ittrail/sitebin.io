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
	return removeLabelled(ctx, c, labelManaged, node, unlabelled, selfOrDetect(self))
}

// RemoveNodeReplicas is RemoveNodeContainers for the replicas of the projects'
// databases, which the node keeps when it stops being the writer, waits for a start
// or starts as a follower. Only one that leaves its cluster has them removed. They
// are not stopped in order first: their files go too.
func RemoveNodeReplicas(ctx context.Context, dockerHost, node, self string) (int, error) {
	if node == "" {
		return 0, errors.New("containers: removing a node's replicas needs the node's id")
	}
	c, err := NewClient(dockerHost)
	if err != nil {
		return 0, err
	}
	return removeLabelled(ctx, c, labelReplica, node, false, selfOrDetect(self))
}

// removeLabelled removes the node's objects with the label from an engine. self is
// Sitebin's own container, which stays attached to the networks it served: it is
// detached first, or the Engine refuses to remove a network.
func removeLabelled(ctx context.Context, eng engine, label, node string, unlabelled bool, self string) (int, error) {
	mine := func(labels map[string]string) bool {
		n := labels[labelNode]
		return labels[label] == "true" && (n == node || unlabelled && n == "")
	}
	list, err := eng.ContainerList(ctx, label+"=true")
	if err != nil {
		return 0, fmt.Errorf("containers: list containers: %w", err)
	}
	n := 0
	var errs []error
	for _, c := range list {
		if !mine(c.Labels) {
			continue
		}
		if err := removeContainer(ctx, eng, c, func() bool { return false }); err != nil {
			errs = append(errs, fmt.Errorf("containers: remove container %s: %w", summaryName(c), err))
			continue
		}
		n++
	}
	nets, err := eng.NetworkList(ctx, label+"=true")
	if err != nil {
		return n, errors.Join(append(errs, fmt.Errorf("containers: list networks: %w", err))...)
	}
	for _, nw := range nets {
		if !mine(nw.Labels) {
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
