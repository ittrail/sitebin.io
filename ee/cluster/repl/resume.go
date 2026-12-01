//go:build ee

package repl

import (
	"fmt"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/internal/analytics"
	"github.com/ittrail/sitebin.io/internal/store"
)

// applierOptions are the options of every applier over a node's data
// folder: NewFollower's and ResumeStaged's, so that a plan is
// finished by the rules it was staged under. Staging is units.StagingDir,
// deny the node-local units, and no plan ever writes a salt past its life at
// now's clock.
func applierOptions(deny []string, now func() time.Time) store.ApplierOptions {
	return store.ApplierOptions{
		StagingRel: units.StagingDir,
		Deny:       deny,
		Expired:    func(rel string) bool { return analytics.SaltPathExpired(rel, now()) },
	}
}

// logResumed logs the units an applier's Resume finished.
func logResumed(log *slog.Logger, done []string) {
	if len(done) > 0 {
		log.Info("repl: finished the commits a stop interrupted", "units", done)
	}
}

// ResumeStaged finishes every plan a stopped apply left in units.StagingDir
// of dataDir, with the applier options NewFollower uses, and returns the
// units it finished (a node finishes a staged apply before it
// takes the writer role, which never runs an applier). Its clock for a
// salt's expiry is the wall clock (time.Now), where NewFollower's is
// FollowerOptions.Now: in production they are the same (the node's Now is
// time.Now unless a test injects one), so only an injected test clock
// tells them apart. A staging folder that cannot be read is an error
// and changes nothing; a plan that cannot be finished is an error and
// stays staged. Neither is ever resolved by deleting: the tree is as
// strict as each plan's step 1 left it. The applier's writes are no store
// writes: they never enter a write barrier.
func ResumeStaged(dataDir string, log *slog.Logger) ([]string, error) {
	if log == nil {
		log = slog.Default()
	}
	dir, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, err
	}
	app, err := store.OpenApplier(dir, applierOptions(units.NodeLocal(), time.Now))
	if err != nil {
		return nil, fmt.Errorf("repl: %w", err)
	}
	defer app.Close()
	done, err := app.Resume()
	logResumed(log, done)
	if err != nil {
		return done, fmt.Errorf("repl: an interrupted commit could not be finished: %w", err)
	}
	return done, nil
}
