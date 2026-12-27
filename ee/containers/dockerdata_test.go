//go:build ee

package containers

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

const (
	aboveApp = "services:\n  app:\n    image: alpine-node-22\n    volumes: ['app:/usr/src/app']\n"
	above    = aboveApp + "  db:\n    image: mysql-8.4\n    volumes: ['db:/var/lib']\n"
	mended   = aboveApp + "  db:\n    image: mysql-8.4\n    volumes: ['db-data:/var/lib/mysql']\n"
	dataVol  = "volume-of-docker"
)

// above has siteA run as an earlier version left it: its database's folder is
// mounted above the data path, where Docker made a volume.
func (r *rig) above(t *testing.T) map[string]string {
	t.Helper()
	r.running(t, map[string]string{siteA: mended})
	r.sites.update(siteA, func(cs *ext.ContainerSite) {
		cs.Compose = []byte(above)
		cs.Observed.AppliedHash, cs.Observed.RanHash = composeHash(*cs), fileHash(*cs)
	})
	r.eng.mu.Lock()
	c := r.eng.containers[containerName(siteA, "db")]
	c.body.HostConfig.Mounts[0].Target = "/var/lib"
	c.own = map[string]string{"/var/lib/mysql": dataVol}
	r.eng.volumes = map[string]bool{dataVol: true}
	r.eng.mu.Unlock()
	return r.ids(siteA)
}

// press is what the core records for the owner's Restart.
func press(cs *ext.ContainerSite) {
	cs.Enabled = true
	cs.RestartSeq++
	cs.Observed.Status, cs.Observed.Message = store.ContainerStarting, ""
}

// A database whose data is in no folder of the site, only in a volume of
// Docker's, runs on: an update does not create it again, a Restart, a Stop and
// a file that is refused do not end it, and its owner is told how to go on.
func TestADatabaseWithItsDataOnlyInDockerRunsOn(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	ids := r.above(t)
	runsOn := func(when string) {
		t.Helper()
		st := r.sites.get(siteA)
		if !same(ids, r.ids(siteA)) || len(r.eng.stops) != 0 || !r.eng.volumes[dataVol] {
			t.Fatalf("%s: its containers were touched: %v, stops %v", when, r.ids(siteA), r.eng.stops)
		}
		if st.Observed.Status != store.ContainerRunning || len(st.Observed.Services) != 2 || !strings.Contains(st.Observed.Message, "Export") {
			t.Fatalf("%s: %+v", when, st.Observed)
		}
	}
	r.m.fullScan(ctx)
	r.reconcile(t, siteA, false)
	runsOn("after the update")
	if msg := r.sites.get(siteA).Observed.Message; !strings.Contains(msg, "new, empty folder") || !strings.Contains(msg, "/var/lib/mysql") {
		t.Errorf("message = %q", msg)
	}

	r.sites.update(siteA, press)
	r.reconcile(t, siteA, true)
	runsOn("after a Restart")
	r.m.fullScan(ctx)
	r.reconcile(t, siteA, false)
	runsOn("later")

	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Enabled = false }) // as the core does first
	var refused *ext.StopRefused
	if err := r.m.Stop(siteA); !errors.As(err, &refused) || !strings.Contains(refused.Error(), "Export") {
		t.Fatalf("Stop: %v", err)
	}
	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Enabled = true })
	runsOn("after a Stop")

	for name, file := range map[string]string{
		"not a compose file":      "services: [",
		"another folder above it": strings.ReplaceAll(above, "db:/var/lib", "other:/var"),
	} {
		r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Compose = []byte(file) })
		r.reconcile(t, siteA, false)
		runsOn(name)
	}
	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.ComposeErr = "the file is a folder" })
	r.reconcile(t, siteA, false)
	runsOn("no file")
}

// Whatever does end such a project leaves Docker's volume where it is, for the
// operator. Only with the site itself it goes.
func TestDockersVolumeWithTheDataOutlivesTheContainer(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		end  func(r *rig)
		runs int // containers afterwards
		gone bool
	}{
		"a mended file": {func(r *rig) {
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Compose = []byte(mended) })
			r.reconcile(t, siteA, false)
		}, 2, false},
		"a link among its folders": {func(r *rig) {
			r.sites.links = map[string]int{siteA: 1}
			r.m.fullScan(ctx)
			r.reconcile(t, siteA, false)
		}, 0, false},
		"the plan": {func(r *rig) {
			r.caps["acct"] = 0
			r.m.enforcePlans(ctx)
		}, 0, false},
		"the operator's lock": {func(r *rig) {
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Locked = true })
			if err := r.m.Stop(siteA); err != nil {
				t.Error(err)
			}
		}, 0, false},
		"another writer": {func(r *rig) {
			if err := r.m.Suspend(ctx); err != nil {
				t.Error(err)
			}
		}, 0, false},
		"a node that must not run it": {func(r *rig) {
			if _, err := removeLabelled(ctx, r.eng, labelManaged, "n1", true, r.m.self); err != nil {
				t.Error(err)
			}
		}, 0, false},
		"an inspection that fails": {func(r *rig) {
			r.eng.inspectErr = errors.New("down")
			r.caps["acct"] = 0
			r.m.enforcePlans(ctx)
		}, 0, false},
		"the site's end": {func(r *rig) {
			r.sites.remove(siteA)
			r.m.fullScan(ctx)
		}, 0, true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			before := r.above(t)
			c.end(r)
			after := r.ids(siteA)
			if len(after) != c.runs || c.runs > 0 && after["db"] == before["db"] {
				t.Errorf("containers before %v, after %v", before, after)
			}
			if r.eng.volumes[dataVol] == c.gone {
				t.Errorf("the volume is there: %v", !c.gone)
			}
		})
	}
}

// What Docker's volume holds is asked of the container: with a data path of
// its own in a folder of the site, the volume is an empty one.
func TestWhereAContainerKeepsItsData(t *testing.T) {
	type mnt struct{ kind, name, at string }
	folder := func(at string) mnt { return mnt{"bind", "", at} }
	mysql, _ := Lookup("mysql-8.4")
	postgres, _ := Lookup("alpine-postgres-18")
	const image = "PGDATA=/var/lib/postgresql/18/docker"
	for name, c := range map[string]struct {
		ref, env string
		mounts   []mnt
		want     string
	}{
		"mysql, its own folder":       {mysql.Ref(), "", []mnt{folder("/var/lib/mysql")}, ""},
		"mysql, a folder above":       {mysql.Ref(), "", []mnt{folder("/var/lib"), {"volume", "v", "/var/lib/mysql"}}, "v"},
		"an earlier release of it":    {mysql.Repo + "@sha256:0", "", []mnt{folder("/var/lib"), {"volume", "v", "/var/lib/mysql"}}, "v"},
		"no longer in the list":       {"mariadb@sha256:0", "", []mnt{{"volume", "v", "/var/lib/mysql"}}, "v"},
		"postgres, a folder above":    {postgres.Ref(), image, []mnt{folder("/var/lib"), {"volume", "v", "/var/lib/postgresql"}}, "v"},
		"postgres, its own path":      {postgres.Ref(), "PGDATA=/var/lib/pg", []mnt{folder("/var/lib"), {"volume", "v", "/var/lib/postgresql"}}, ""},
		"postgres, a path in it":      {postgres.Ref(), "PGDATA=/var/lib/postgresql/x", []mnt{folder("/var/lib"), {"volume", "v", "/var/lib/postgresql"}}, "v"},
		"postgres, a folder inside":   {postgres.Ref(), image, []mnt{folder("/var/lib"), {"volume", "v", "/var/lib/postgresql"}, folder("/var/lib/postgresql/18")}, ""},
		"the site's data in a volume": {mysql.Ref(), "", []mnt{{"volume", "sitebin", "/var/lib/mysql"}}, ""},
	} {
		var in Inspect
		in.Config.Image, in.Config.Env = c.ref, []string{"PATH=/bin", c.env}
		for _, m := range c.mounts {
			in.Mounts = append(in.Mounts, struct {
				Type        string `json:"Type"`
				Name        string `json:"Name"`
				Source      string `json:"Source"`
				Destination string `json:"Destination"`
			}{m.kind, m.name, "", m.at})
			if m.name != "v" {
				in.HostConfig.Mounts = append(in.HostConfig.Mounts, Mount{Type: m.kind, Source: m.name, Target: m.at})
			}
		}
		slices.Reverse(in.Mounts)
		if got := dockersData(in); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}
