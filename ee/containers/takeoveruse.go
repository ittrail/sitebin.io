//go:build ee

package containers

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"slices"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
)

// useMessage is what a project's owner reads while `sitebin cluster replica use`
// has asked for something that is not begun.
const useMessage = "the database is about to start from a copy of it that was kept"

// uses begins what `sitebin cluster replica use` asked for the site: the record of
// the database names the kept copy as what is in use, and the ordinary take-over
// does the rest. The site's folder is kept in its turn, as whatever stands in a
// replica's way.
func (t *taking) uses(ctx context.Context) error {
	asked, err := dbreplica.ListUses(t.m.dataDir, t.site)
	errs := []error{err}
	for _, u := range asked {
		if err := t.use(ctx, u); err != nil {
			errs = append(errs, fmt.Errorf("to start the database in %s from %s: %w", u.Folder, u.Copy, err))
		}
	}
	return errors.Join(errs...)
}

// use is uses for one database. What cannot be done ends, before anything is
// changed: the project runs on as it did.
//
// The record comes first, since the copy has no note any more once it has its old
// name, and what neither a note nor a record names is nobody's. After a cut the
// request is still there, and the record says how far it came.
//
// A replica that is on its way into the site's folder has first what it had
// received: it is kept, and nobody else may have that.
func (t *taking) use(ctx context.Context, u dbreplica.Request) error {
	m := t.m
	r, there, err := dbreplica.Load(m.dataDir, t.site, u.Folder)
	if err != nil {
		return err
	}
	data := dbreplica.Kept{Name: u.Copy}.Data()
	begun := func() bool { return there && r.Use == dbreplica.UseReplica && r.Data == data }
	if there && !begun() && t.unusable(u, r) == "" {
		if err := t.finishBefore(ctx, r); err != nil {
			return err
		}
	}

	defer dbreplica.LockCopies(t.site)()
	if r, there, err = dbreplica.Load(m.dataDir, t.site, u.Folder); err != nil {
		return err
	}
	service := t.service(u.Folder, r.Service)
	args := append(t.log(), "service", service, "folder", u.Folder, "copy", u.Copy)
	refuse := func(why string) error {
		slog.Warn("containers: a database does not start from the copy that `sitebin cluster replica use` named", append(args, "reason", why)...)
		u.At, u.Failed = m.now().UTC(), why
		return dbreplica.EndUse(m.dataDir, t.site, u)
	}
	if !begun() {
		if why := t.unusable(u, r); why != "" {
			return refuse(why)
		}
		now := m.now().UTC()
		next := dbreplica.Record{Folder: u.Folder, Service: service, Use: dbreplica.UseReplica, Data: data, Exclude: true,
			EventsUnknown: true, State: dbreplica.Waiting, Since: now}
		if there {
			if err := t.keepOld(r); err != nil {
				return err
			}
			if r.Use == dbreplica.UseReplica && standingAt(m.copiesDir(t.site, u.Folder), r.Data) == standsFolder {
				next.Old, next.OldSince = r.Data, now // it was about to be put into the site's files
			}
		}
		if next.Lacks, err = t.lacks(u.Folder); err != nil {
			return err
		}
		if _, err := dbreplica.Save(m.dataDir, t.site, next); err != nil {
			return err
		}
		if err := t.did("use: record"); err != nil {
			return err
		}
	}
	if standingAt(m.copiesDir(t.site, u.Folder), u.Copy) == standsFolder {
		// What was noted of the database before it is not about this one. The record
		// has that, and this copy's own note goes with its name.
		all, _ := dbreplica.ListKept(m.dataDir, t.site)
		if err := dbreplica.ClearNote(m.dataDir, t.site, u.Folder, dbreplica.NoteEventsOff); err != nil {
			return err
		}
		if i := slices.IndexFunc(all, func(k dbreplica.Kept) bool { return k.Folder == u.Folder && k.Name == u.Copy }); i >= 0 && all[i].Lacks != "" {
			err = dbreplica.SetNote(m.dataDir, t.site, u.Folder, dbreplica.NoteNotApplied, all[i].Lacks)
		} else {
			err = dbreplica.ClearNote(m.dataDir, t.site, u.Folder, dbreplica.NoteNotApplied)
		}
		if err != nil {
			return err
		}
	}
	if err := dbreplica.TakeBack(m.dataDir, t.site, u.Folder, u.Copy); errors.Is(err, fs.ErrNotExist) {
		return refuse(copyIsGone)
	} else if err != nil {
		return err
	}
	if err := t.did("use: copy"); err != nil {
		return err
	}
	// The other nodes' replicas have what came after this copy, so its history
	// begins again.
	if err := m.noteGap(t.site, candidate{Service: service, Folder: u.Folder}, ""); err != nil {
		return err
	}
	if err := dbreplica.EndUse(m.dataDir, t.site, u); err != nil {
		return err
	}
	slog.Info("containers: a database starts from a copy that was kept", append(args, "asked", u.At.Format(time.RFC3339))...)
	return t.did("use: request")
}

const copyIsGone = "the copy is not there any more"

// unusable is why a database cannot start from the copy that was asked for, ""
// when it can. r is the record of its folder, if it has one.
func (t *taking) unusable(u dbreplica.Request, r dbreplica.Record) string {
	if t.cs.Locked {
		return "the site is locked"
	}
	err := t.m.sites.CheckVolumeCopy(t.site, u.Folder, dbreplica.DataPath(t.site, u.Folder, u.Copy))
	if errors.Is(err, fs.ErrNotExist) {
		return copyIsGone
	} else if err != nil {
		return err.Error()
	}
	// A copy whose note cannot be read is one that a person knows better.
	all, _ := dbreplica.ListKept(t.m.dataDir, t.site)
	if slices.ContainsFunc(all, func(k dbreplica.Kept) bool {
		return k.Folder == u.Folder && k.Name == u.Copy && k.Why == dbreplica.ReasonUnfinished
	}) {
		return dbreplica.ReasonUnfinished.Text()
	}
	if t.service(u.Folder, r.Service) == "" {
		return "no service of the site's project has its database in this folder"
	}
	return ""
}

// finishBefore has the replica of a record that another copy takes the place of do
// what is left for it, as if it went on, and removes its containers.
func (t *taking) finishBefore(ctx context.Context, r dbreplica.Record) error {
	if err := t.keepPlaces(); err != nil {
		return err
	}
	if err := t.show(); err != nil {
		return err
	}
	if err := t.work(ctx); err != nil {
		return err
	}
	if r.Use == dbreplica.UseReplica && standingAt(t.m.copiesDir(t.site, r.Folder), r.Data) == standsFolder {
		r, err := t.begin(ctx, r)
		if err != nil {
			return err
		}
		if err := t.received(ctx, r); err != nil {
			return err
		}
	}
	return t.empty(ctx, r.Folder)
}

// service is the service with its database in the folder: by the compose file, by
// what ran last, or the one that was known; "" when nobody knows one.
func (t *taking) service(folder, known string) string {
	if sv := (&siteView{spec: t.spec}).service(folder); sv != nil {
		return sv.Name
	}
	for _, s := range t.cs.Observed.Services {
		if databaseFolder(s) == folder {
			known = cmp.Or(known, s.Name)
		}
	}
	return known
}
