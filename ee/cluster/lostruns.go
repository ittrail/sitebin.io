//go:build ee

package cluster

import (
	"errors"
	"io/fs"
	"os"
	"strings"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

// ContainerRecords is what NoteLostRuns needs of ext.SiteService.
type ContainerRecords interface {
	ContainerSite(viewID string) (ext.ContainerSite, error)
	SetContainerState(viewID string, st ext.ContainerState) error
}

// NoteLostRuns gives the projects back that they ran, whose record has lost it.
//
// Sitebin 1.2.1 clears a project's applied_at when a start fails on a record that
// 1.2.0 wrote. The site then reads as one whose project never ran, so that a new
// writer without its database would hand it out, and the other nodes would delete
// theirs. Only a writer that has the database can still tell, and only before
// that emergency: a site with a database of which something is here counts as one
// that ran. Nobody knows with which file (store.RanUnknown), nor when. The time is
// this start's, by which a dump that waits from a backup is the older one: the
// database that is here stays.
//
// The start with which a node takes over in an emergency, or takes a backup, says
// nothing: it has what a follower had just then, or what the backup brought. From
// the next one on, its projects have run on what is here. What cannot be read
// changes nothing, and the next start asks again.
//
// It runs once, on the writer's start, before anything runs the projects: a start
// that fails writes the record it has read before.
func (n *Node) NoteLostRuns(sites ContainerRecords) {
	if !n.trust.writer || n.trust.restored {
		return
	}
	log := n.o.Logger
	root, err := os.OpenRoot(n.dir)
	if err != nil {
		log.Error("cluster: whether an older version lost that a project ran cannot be told; the next start asks again", "error", err)
		return
	}
	defer root.Close()
	all, err := siteIDs(root)
	if err != nil {
		log.Error("cluster: whether an older version lost that a project ran cannot be told; the next start asks again", "error", err)
		return
	}
	var noted, untold []string
	for _, site := range all {
		r, err := lostRunOf(root, site, n.o.ComposeServices)
		ran := false
		if r.ran {
			err = n.markLostRun(site, r.services)
			var nerr error
			ran, nerr = n.noteLostRun(sites, site)
			err = errors.Join(err, nerr)
		}
		if err != nil {
			log.Error("cluster: whether an older version lost that this site's project ran cannot be told, or not be noted down; the next start asks again", "site", site, "error", err)
		}
		if ran {
			noted = append(noted, site)
		}
		if r.untold && err == nil {
			untold = append(untold, site)
		}
	}
	if len(noted) > 0 {
		log.Info("cluster: the record of these projects did not say any more that they ran, but their databases are here; it says so again", "sites", strings.Join(noted, ", "))
	}
	if len(untold) > 0 {
		log.Warn("cluster: whether the projects of these sites ever ran cannot be told: their records do not say it, "+store.ComposeFile+" cannot be read, and none of their folders looks like a database. "+
			"Should one of them have a database, a node that becomes the writer without it would not hold the site back. Repair "+store.ComposeFile+"; the next start asks again", "sites", strings.Join(untold, ", "))
	}
}

// lostRun is what the files say of a project whose record says nothing.
type lostRun struct {
	ran      bool                     // a database of it is here
	services []store.ContainerService // when its compose file tells them
	untold   bool                     // neither that file nor its folders tell
}

func lostRunOf(root *os.Root, site string, read ComposeServices) (lostRun, error) {
	m, _, err := siteMeta(root, site)
	if err != nil || m.Mode != store.ModeContainer || m.Deleting() || m.Container != nil && (m.Container.AppliedAt != nil || m.Container.RanHash != "") {
		return lostRun{}, err
	}
	services, unknown, err := composeServices(root, site, read)
	if err != nil {
		return lostRun{}, err
	}
	if unknown != nil {
		// A start that failed because of the file is an ordinary one.
		ran, others, err := databaseByFiles(root, site)
		return lostRun{ran: ran, untold: !ran && others}, err
	}
	var errs []error
	for _, s := range services {
		folder, ok := dbreplica.DataFolder(s.Image, s.Volumes)
		if !ok {
			continue
		}
		fi, err := root.Lstat("sites/" + site + "/files/" + folder)
		if errors.Is(err, os.ErrNotExist) || err == nil && !fi.IsDir() {
			continue
		}
		if err == nil {
			var nothing bool
			if nothing, _, err = nothingIn(root, site, folder); err == nil && !nothing {
				return lostRun{ran: true, services: services}, nil
			}
		}
		errs = append(errs, err)
	}
	return lostRun{}, errors.Join(errs...)
}

// databaseByFiles reports whether one of the root folders of a site's files has
// what a database server puts there, and whether others have something else.
func databaseByFiles(root *os.Root, site string) (is, others bool, err error) {
	files := "sites/" + site + "/files"
	entries, err := fs.ReadDir(root.FS(), files)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, false, err
	}
	var errs []error
	for _, e := range entries {
		if !e.IsDir() || !dbreplica.ValidFolder(e.Name()) {
			continue
		}
		is, err := dbreplica.HasDatabase(root, files+"/"+e.Name())
		if is {
			return true, false, nil
		}
		nothing := true
		if err == nil {
			nothing, _, err = nothingIn(root, site, e.Name())
		}
		errs, others = append(errs, err), others || !nothing
	}
	return false, others, errors.Join(errs...)
}

// markLostRun notes the databases of such a project as started here, as noteRan
// does for one whose record still says that it ran: otherwise a second one that
// never came up would hold the site back from now on. On a node that an emergency
// once made the writer that one may be missing here only, and it does.
func (n *Node) markLostRun(site string, services []store.ContainerService) error {
	if e := n.trust.epoch; e == nil || e.Kind == KindPromote || e.Kind == KindRestore {
		return nil
	}
	if services == nil {
		return dbreplica.SetSiteStarted(n.dir, site)
	}
	return n.markStarted(site, services)
}

// noteLostRun writes it down, unless the record says it meanwhile.
func (n *Node) noteLostRun(sites ContainerRecords, site string) (bool, error) {
	cs, err := sites.ContainerSite(site)
	if errors.Is(err, ext.ErrSiteGone) {
		return false, nil
	}
	st := cs.Observed
	if err != nil || !cs.Container || !st.AppliedAt.IsZero() || st.RanHash != "" {
		return false, err
	}
	st.AppliedAt, st.RanHash = n.o.Now().UTC(), store.RanUnknown
	if err = sites.SetContainerState(site, st); errors.Is(err, ext.ErrSiteGone) {
		return false, nil
	}
	return err == nil, err
}
