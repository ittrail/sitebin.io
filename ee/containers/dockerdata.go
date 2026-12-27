//go:build ee

package containers

import (
	"context"
	"errors"
	"log/slog"
	"path"
	"slices"
	"strings"

	"github.com/ittrail/sitebin.io/internal/ext"
)

// An earlier version ran a database with a folder mounted above its data path
// (Spec.checkDataPaths). Docker made a volume at the path itself, so the data
// is in no folder of the site, and it goes with the container. Such a project
// runs on until its owner has saved the data: it is not created again, and
// neither a Restart, nor a Stop, nor a file that is refused ends it. Where it
// has to end, Docker's volume stays, and the log names it for the operator.

// saveFirst tells the owner of such a project how to go on.
const saveFirst = "This project runs on as it is, because the data of its database is in no folder of the site and would be lost with the container. " +
	"Export the data first, from your app or through the operator of this instance; then change the file, and import the data again"

// deepest is the one of the mount points at that the path p is in, or "".
func deepest(p string, at []string) string {
	found := ""
	for _, a := range at {
		if (p == a || strings.HasPrefix(p, a+"/")) && len(a) > len(found) {
			found = a
		}
	}
	return found
}

// dataDir is where the image writes its data in a container with the
// environment env, or "" for an image that keeps none.
func (i Image) dataDir(env []string) string {
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, i.DataPathEnv+"="); ok && i.DataPathEnv != "" && v != "" {
			return path.Clean(v)
		}
	}
	return i.DataDir
}

// imageOf is the catalogue's image that a container was created from, by its
// reference: also one of an earlier release of Sitebin.
func imageOf(ref string) (Image, bool) {
	for _, i := range catalog {
		if strings.HasPrefix(ref, i.Repo+"@") {
			return i, true
		}
	}
	return Image{}, false
}

// dockersData is the volume Docker made that a container keeps its data in, or
// "". A volume nobody asked for is one of an image's data path. It is empty
// when the data is elsewhere (dataDir).
func dockersData(in Inspect) string {
	img, _ := imageOf(in.Config.Image)
	var at []string
	for _, mt := range in.Mounts {
		at = append(at, mt.Destination)
	}
	for _, mt := range in.Mounts {
		asked := slices.ContainsFunc(in.HostConfig.Mounts, func(h Mount) bool { return h.Target == mt.Destination })
		if mt.Type != "volume" || asked {
			continue
		}
		if dir := img.dataDir(in.Config.Env); dir == "" || deepest(dir, at) == mt.Destination {
			return mt.Name
		}
	}
	return ""
}

// alive reports whether a container runs, or Docker is starting it again.
func alive(c ContainerSummary) bool { return c.State == "running" || c.State == "restarting" }

// dataOnlyInDocker reports whether a running container of the project keeps its
// data in a volume Docker made. Only one of an earlier version can: createBody
// leaves no data path to Docker.
func (m *Manager) dataOnlyInDocker(ctx context.Context, id string) (bool, error) {
	list, err := m.siteContainers(ctx, id)
	if err != nil {
		return false, err
	}
	for _, c := range list {
		if c.Labels[labelVolumes] != "" || !alive(c) {
			continue
		}
		in, err := m.eng.ContainerInspect(ctx, c.ID)
		if errors.Is(err, errNotFound) {
			continue
		}
		if err != nil {
			return false, err
		}
		if v := dockersData(in); v != "" {
			slog.Warn("containers: a database has its data only in a volume of Docker's; export it before the project's file is changed", "site", id, "service", c.Labels[labelService], "container", summaryName(c), "volume", v)
			return true, nil
		}
	}
	return false, nil
}

// removeContainer removes one of Sitebin's containers. A volume Docker made
// goes with it, unless the data of a database is in it, or that cannot be told.
// siteGone reports that the site was deleted, and its data with it.
func removeContainer(ctx context.Context, eng engine, c ContainerSummary, siteGone func() bool) error {
	if c.Labels[labelVolumes] != "" {
		return eng.ContainerRemove(ctx, c.ID)
	}
	in, err := eng.ContainerInspect(ctx, c.ID)
	v := dockersData(in)
	if err == nil && v == "" || errors.Is(err, errNotFound) || siteGone() {
		return eng.ContainerRemove(ctx, c.ID)
	}
	if err := eng.ContainerRemoveKeepingVolumes(ctx, c.ID); err != nil {
		return err
	}
	slog.Warn("containers: a removed container's volume was kept, for the data of its database; remove it once nobody needs it", "site", c.Labels[labelSite], "service", c.Labels[labelService], "volume", v, "err", err)
	return nil
}

// siteDeleted reports whether the site was deleted. One that cannot be read may
// still be there.
func (m *Manager) siteDeleted(id string) bool {
	_, err := m.sites.ContainerSite(id)
	return errors.Is(err, ext.ErrSiteGone)
}
