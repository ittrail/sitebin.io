//go:build ee

package containers

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
)

// errNotProven is why a check ends before its time.
var errNotProven = errors.New("not proven")

// openDatabase is a database this node cannot start yet as the writer had it.
type openDatabase struct{ site, name string }

// CheckCheckpoints returns nil once every database has a complete copy here:
// the replica has exactly what its primary had when it stopped, or the site's
// files are the copy in use and complete. It asks again until ctx ends, and
// fails before that when waiting cannot help. It is called during a switchover
// to this node, after the writer stopped its projects and everything it
// recorded was applied here.
//
// Nothing this check asked for is under way when it returns nil, and nothing of
// the kind is still to come: the switchover ends when a site is queued.
func (m *ReplicaManager) CheckCheckpoints(ctx context.Context) error {
	if err := m.endOldRounds(ctx); err != nil {
		return err
	}
	tick := time.NewTicker(checkpointEvery)
	defer tick.Stop()
	var woken time.Time
	for {
		all, err := dbreplica.List(m.cfg.DataDir)
		if err != nil {
			return m.unlisted(all, err)
		}
		open, err := m.openDatabases(ctx, all)
		if err != nil {
			return m.describeOpen(open, err)
		}
		queued := []openDatabase{}
		for site := range all {
			if m.cfg.Queued(site) {
				queued = append(queued, openDatabase{site, "files"})
			}
		}
		if len(open)+len(queued) == 0 {
			return nil
		}
		if time.Since(woken) >= replicaSoon {
			woken = time.Now()
			for _, o := range open {
				m.Kick(o.site) // its server may have to be started
			}
		}
		select {
		case <-ctx.Done():
			return m.describeOpen(append(open, queued...), ctx.Err())
		case <-tick.C:
		}
	}
}

// endOldRounds ends the rounds and seedings that began before the switchover
// did: they may still change which copy is used, and one may take as long as
// its image. Once each lock was free, all of them know of the switchover.
func (m *ReplicaManager) endOldRounds(ctx context.Context) error {
	var (
		mu   sync.Mutex
		wg   sync.WaitGroup
		open []openDatabase
	)
	for _, db := range m.databases("") {
		wg.Go(func() {
			if db, err := m.takeDatabase(ctx, db.site, db.folder); err == nil {
				db.lock.Unlock()
				return
			}
			m.mu.Lock()
			name := cmp.Or(db.status.Service, db.folder)
			m.mu.Unlock()
			mu.Lock()
			defer mu.Unlock()
			open = append(open, openDatabase{db.site, name})
		})
	}
	wg.Wait()
	if len(open) > 0 {
		return m.describeOpen(open, fmt.Errorf("still being worked on: %w", ctx.Err()))
	}
	return nil
}

// unlisted says which sites' records cannot be read. Nothing is proven then.
func (m *ReplicaManager) unlisted(all map[string]dbreplica.SiteRecords, err error) error {
	var open []openDatabase
	for site, s := range all {
		if s.Err != nil {
			open = append(open, openDatabase{site, strings.Join(s.Unreadable, "+")})
		}
	}
	if len(open) == 0 {
		return fmt.Errorf("this node's records of its database replicas cannot be read: %w", err)
	}
	return fmt.Errorf("this node cannot read its records of these databases: %s", namesOf(open))
}

// openDatabases asks all databases, some at a time. An error ends the check,
// and open is what it is about.
func (m *ReplicaManager) openDatabases(ctx context.Context, all map[string]dbreplica.SiteRecords) (open []openDatabase, err error) {
	var (
		mu    sync.Mutex
		wg    sync.WaitGroup
		lost  []openDatabase
		slots = make(chan struct{}, replicaSlots)
	)
	for site, s := range all {
		for _, rec := range s.Records {
			slots <- struct{}{}
			wg.Go(func() {
				defer func() { <-slots }()
				ok, err := m.isComplete(ctx, site, rec)
				mu.Lock()
				defer mu.Unlock()
				o := openDatabase{site, rec.Service}
				switch {
				case err != nil:
					lost = append(lost, o)
				case !ok:
					open = append(open, o)
				}
			})
		}
	}
	wg.Wait()
	if len(lost) > 0 {
		return lost, errNotProven
	}
	return open, nil
}

// isComplete reports whether a database could start here from the copy its
// record names. An error means that waiting cannot make it so.
func (m *ReplicaManager) isComplete(ctx context.Context, site string, rec dbreplica.Record) (bool, error) {
	if m.cfg.Known(site) != nil {
		return false, nil
	}
	if rec.Use != dbreplica.UseReplica && (rec.Files || rec.Reason == dbreplica.ReasonEmpty) {
		return true, nil // whatever else is wrong with the site
	}
	v, gone := m.view(site)
	switch {
	case gone:
		return true, nil
	case v.unread:
		return false, nil
	}
	recorded := v.checkpoint(rec.Folder)
	switch {
	case rec.Use != dbreplica.UseReplica, recorded == "":
		// Without a checkpoint the project did not run when the switchover
		// began, and its replica may lack what came right before it stopped.
		// Its files are at rest, so a copy of them ends.
		return m.useFiles(ctx, v, rec.Folder), nil
	case recorded == Unproven && rec.Exclude:
		return false, errNotProven
	case recorded != Unproven:
		// Equal numbers prove nothing for one that is broken: they may have been
		// given twice. Nor for one that leaves changes out: it counts them.
		if rec.State != dbreplica.Broken {
			sql := replicaSQL{eng: m.exec, container: replicaName(site, rec.Service, m.cfg.Node), password: dbreplica.Password(m.secret, site, rec.Folder)}
			qctx, cancel := context.WithTimeout(ctx, replicaSoon)
			rows, err := sql.queryNamed(qctx, replicaQuestion)
			cancel()
			if err == nil {
				has, err := readReplicaState(rows)
				if err == nil && !has.filtered && Checkpoint(has.executed) == recorded {
					return true, nil
				}
			}
		}
		if rec.Exclude {
			if rec.State == dbreplica.Broken || rec.LimitMB > 0 {
				return false, errNotProven // it gets or applies nothing more, and none is made now
			}
			return false, nil
		}
	}
	// It is on its way back to the files, which are at rest.
	return m.useFiles(ctx, v, rec.Folder), nil
}

// useFiles goes on with giving a replica up, and reports whether the site's
// files are the copy in use and complete.
func (m *ReplicaManager) useFiles(ctx context.Context, v *siteView, folder string) bool {
	db, err := m.takeDatabase(ctx, v.id, folder)
	if err != nil {
		return false
	}
	defer db.lock.Unlock()
	w := &replicaWork{m: m, db: db, view: v, sv: v.service(folder), checking: true}
	if found, err := w.load(); err != nil || !found {
		return false
	}
	if !db.saved && w.write(w.rec) != nil || w.takeNote() != nil {
		return false
	}
	if w.rec.Use == dbreplica.UseReplica {
		w.giveUp(ctx, dbreplica.ReasonStopped)
	} else if !w.rec.Files && w.rec.Reason != dbreplica.ReasonEmpty {
		w.recheck()
	}
	return db.saved && w.rec.Use != dbreplica.UseReplica && (w.rec.Files || w.rec.Reason == dbreplica.ReasonEmpty)
}

func (m *ReplicaManager) describeOpen(open []openDatabase, err error) error {
	for _, o := range open {
		// Nothing is changed for such a site, also not by the operator's switch.
		if why := m.cfg.Known(o.site); why != nil {
			return fmt.Errorf("this node cannot say yet what it has of %s: %w (%w)", namesOf([]openDatabase{o}), why, err)
		}
	}
	return fmt.Errorf("this node does not have everything that was in %s; `sitebin cluster replica off <site>` on this node has it copy a site's database files instead: %w",
		namesOf(open), err)
}

// maxOpenNames is how many databases a message names.
const maxOpenNames = 10

func namesOf(open []openDatabase) string {
	names := make([]string, len(open))
	for i, o := range open {
		names[i] = o.site + "/" + o.name
	}
	slices.Sort(names)
	names = slices.Compact(names)
	if n := len(names); n > maxOpenNames {
		return strings.Join(names[:maxOpenNames], ", ") + fmt.Sprintf(" and %d more", n-maxOpenNames)
	}
	return strings.Join(names, ", ")
}
