//go:build ee

package containers

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

// After a planned switchover the old writer's databases are complete: it
// stopped them and recorded how far each was. Each becomes this node's replica
// as it lies, so nothing is copied again.
//
// The record is saved first and the folder moved second. Cut in between, the
// record names a folder that is not there, and dbreplica.Interrupted takes it
// out of use at the next start. The other way round a database would lie in a
// folder no record names, and the clean-up would remove it.

// pingMax bounds the question whether the Engine is there: a start is not held
// up for one that is not.
const pingMax = 10 * time.Second

// keepRemoveMax bounds the removal of the containers.
const keepRemoveMax = 2 * time.Minute

var checkpointRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// keepOps are the writes of KeepDatabases, for the tests.
type keepOps struct {
	save  func(dataDir, site string, r dbreplica.Record) (bool, error)
	check func(dataDir, viewID, name, to string) error
	take  func(dataDir, viewID, name, to string) error
}

func realKeepOps() keepOps {
	return keepOps{save: dbreplica.Save, check: store.CheckTakeVolumeAt, take: store.TakeVolumeAt}
}

// KeepDatabases is for a follower's start after this node handed the writer
// over, before anything is copied and before any replica runs. It removes the
// node's containers and then moves each database with a recorded checkpoint into
// a replica of its own. What it does not move is copied as files, as before.
//
// An error says what was not moved. The sites in a dbreplica.SiteErrors within
// it have a record that may leave out a folder that is still there: nothing may
// be copied to them until dbreplica.InterruptedSite went over them.
func KeepDatabases(ctx context.Context, cfg Config, sites []ext.ContainerSite) error {
	eng, err := NewClient(cfg.DockerHost)
	if err != nil {
		return err
	}
	return keepDatabases(ctx, cfg, sites, eng, realKeepOps())
}

func keepDatabases(ctx context.Context, cfg Config, sites []ext.ContainerSite, eng engine, ops keepOps) error {
	if cfg.Node == "" || !cfg.Databases.On || len(cfg.Databases.Secret) == 0 {
		return nil
	}
	pctx, cancel := context.WithTimeout(ctx, pingMax)
	defer cancel()
	if err := eng.Ping(pctx); err != nil {
		return fmt.Errorf("containers: the Docker Engine does not answer, no database is moved: %w", err)
	}
	// A server must be gone before its folder moves.
	rctx, rcancel := context.WithTimeout(ctx, keepRemoveMax)
	defer rcancel()
	if _, err := removeLabelled(rctx, eng, labelManaged, cfg.Node, true, selfOrDetect(cfg.Self)); err != nil {
		return fmt.Errorf("containers: this node's containers are not all removed, no database is moved: %w", err)
	}
	if cfg.SetAside == nil {
		return errors.New("containers: which sites are set aside is not known, no database is moved")
	}
	aside, err := cfg.SetAside()
	if err != nil {
		return fmt.Errorf("containers: which sites are set aside is not known, no database is moved: %w", err)
	}
	// Sites a writer that an emergency made could not tell about have no record
	// that says so. The note goes with ClearStarted, which comes after this.
	checked, _, err := dbreplica.LoadChecked(cfg.DataDir)
	if err != nil {
		return fmt.Errorf("containers: which databases this node may lack is not known, no database is moved: %w", err)
	}
	held := dbreplica.SiteErrors{}
	var errs []error
	for _, cs := range sites {
		id := cs.ViewID
		// A set-aside shares the bytes of the files with them: a server on
		// those would change it.
		_, open := checked.Open[id]
		if !cs.Container || !cs.Enabled || cs.Expired || cs.ComposeErr != "" || aside[id] || open {
			continue
		}
		if cfg.Known != nil && cfg.Known(id) != nil {
			continue
		}
		if off, err := dbreplica.SwitchedOff(cfg.DataDir, id); err != nil || off {
			errs = append(errs, err)
			continue
		}
		spec, err := Parse(cs.Compose)
		if err != nil {
			continue
		}
		v := &siteView{id: id, cs: cs, spec: spec}
		for _, sv := range spec.Services {
			c, _, isDatabase := candidateOf(spec, sv)
			if !isDatabase || c.Folder == "" || v.obstacle(sv) != "" || !checkpointRe.MatchString(v.checkpoint(c.Folder)) {
				continue
			}
			if err := ctx.Err(); err != nil {
				return errors.Join(append(errs, err, heldOrNil(held))...)
			}
			hold, err := keepDatabase(cfg.DataDir, id, c.Folder, sv.Name, ops)
			if err != nil {
				err = fmt.Errorf("containers: the database in %s of site %s is not kept as a replica: %w", c.Folder, id, err)
				errs = append(errs, err)
			}
			if hold {
				held[id] = err
			}
		}
	}
	return errors.Join(append(errs, heldOrNil(held))...)
}

func heldOrNil(held dbreplica.SiteErrors) error {
	if len(held) == 0 {
		return nil
	}
	return held
}

// keepDatabase moves one database. hold says that the site's record may leave
// out a folder that is still in its files.
func keepDatabase(dataDir, site, folder, service string, ops keepOps) (hold bool, err error) {
	was, there, err := dbreplica.Load(dataDir, site, folder)
	if err != nil {
		return false, err
	}
	if was.Use != dbreplica.UseFiles || was.Data != "" || was.Old != "" || was.Taking != 0 {
		return false, nil // it names a copy, which keeps its name
	}
	// A record that does not call the files complete says that this node never
	// had the whole database, whatever checkpoint meta.json has from the writer
	// before it. A folder copied in part passes every other check.
	if there && !was.Files {
		return false, nil
	}
	var b [4]byte
	_, _ = rand.Read(b[:])
	data := "d-" + hex.EncodeToString(b[:])
	to := dbreplica.DataPath(site, folder, data)
	// The usual refusals never reach the record.
	if err := ops.check(dataDir, site, folder, to); err != nil {
		return false, err
	}
	now := time.Now().UTC()
	// Seeded and Epoch stay empty: losing this replica counts for nothing, and
	// it is never taken for surely the same as the primary.
	r := dbreplica.Record{Folder: folder, Service: service, Data: data, Use: dbreplica.UseReplica, Exclude: true,
		State: dbreplica.Waiting, Mark: dbreplica.NewMark(), Since: now, Seeds: was.Seeds, LimitMB: was.LimitMB}
	replaced, err := ops.save(dataDir, site, r)
	if err != nil && !replaced {
		return false, err // nothing changed
	}
	if err == nil {
		if err = ops.take(dataDir, site, folder, to); err == nil {
			return false, nil
		}
		// An error may come after the move. Then the record is what keeps the
		// clean-up from the folder.
		switch _, serr := os.Lstat(filepath.Join(dataDir, filepath.FromSlash(to))); {
		case serr == nil:
			return false, err
		case !errors.Is(serr, fs.ErrNotExist):
			return true, errors.Join(err, serr)
		}
	}
	// The folder is in the site's files: a record that left it out would have
	// the next copy delete it.
	back := dbreplica.Record{Folder: folder, Service: service, State: dbreplica.Seeding,
		Reason: dbreplica.ReasonInterrupted, Since: now, Seeds: was.Seeds, LimitMB: was.LimitMB}
	if _, berr := ops.save(dataDir, site, back); berr != nil {
		return true, errors.Join(err, berr)
	}
	return false, err
}
