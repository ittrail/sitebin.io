//go:build ee

package containers

import (
	"slices"
	"testing"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
)

// A cluster's writer keeps a site from the other nodes as long as the folder of
// its database is empty here. It finds that folder with a table of its own, so
// a database the catalogue gains without an entry there would be handed out
// empty, and deleted on the nodes that still have it.
func TestTheDatabaseFolderMatchesTheCatalogue(t *testing.T) {
	folder := func(name string, vols ...Volume) (string, bool) {
		mounts := make([]string, 0, len(vols))
		for _, v := range vols {
			mounts = append(mounts, v.String())
		}
		return dbreplica.DataFolder(name, mounts)
	}
	databases := 0
	for name, img := range catalog {
		other := Volume{Folder: "conf", Target: "/etc/somewhere", ReadOnly: true}
		paths := append([]string(nil), img.DataPaths...)
		for old := range img.OldDataPaths {
			paths = append(paths, old)
		}
		for _, target := range paths {
			databases++
			if got, ok := folder(name, other, Volume{Folder: "data", Target: target}); got != "data" || !ok {
				t.Errorf("%s with its data at %s: DataFolder = %q, %v", name, target, got, ok)
			}
		}
		if got, ok := folder(name, other); ok {
			t.Errorf("%s with settings only: DataFolder = %q", name, got)
		}
		if len(img.DataPaths) > 0 {
			continue
		}
		for _, target := range []string{"/app", "/data", "/var/lib/mysql", "/var/lib/postgresql"} {
			if got, ok := folder(name, Volume{Folder: "data", Target: target}); ok {
				t.Errorf("%s keeps no database, and DataFolder = %q for %s", name, got, target)
			}
		}
	}
	if databases == 0 {
		t.Fatal("the catalogue has no database")
	}
}

// Where meta.json has no services, a cluster's writer takes them from the
// compose file. They must be the ones the manager would record.
func TestComposeServicesAreTheRecordedOnes(t *testing.T) {
	r := newRig(t)
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	want := r.sites.get(siteA).Observed.Services
	got, err := ComposeServices([]byte(example))
	if err != nil || len(got) != len(want) {
		t.Fatalf("ComposeServices = %+v, %v; want %+v", got, err, want)
	}
	folders := 0
	for i, s := range got {
		if w := want[i]; s.Name != w.Name || s.Image != w.Image || !slices.Equal(s.Volumes, w.Volumes) {
			t.Errorf("service %+v, want %+v", s, w)
		}
		if _, ok := dbreplica.DataFolder(s.Image, s.Volumes); ok {
			folders++
		}
	}
	if folders != 1 {
		t.Errorf("%d folders of databases in the example, want 1", folders)
	}
	for _, bad := range []string{"", "services: [", "services:\n  db:\n    image: mysql:8\n"} {
		if got, err := ComposeServices([]byte(bad)); err == nil {
			t.Errorf("ComposeServices(%q) = %+v without an error", bad, got)
		}
	}
}
