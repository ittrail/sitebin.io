//go:build ee

package cluster

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

// `sitebin cluster replica use <site> <copy>`: a database starts from a copy that
// is out of use, and the one it has now is kept in its place. The command writes
// down what is asked for (dbreplica.AskUse), and the running node does it, because
// only that one knows when nothing runs on either of them.

// useCopy asks for a start from one copy; folder may be "".
func useCopy(dataDir, site, folder, name string, env ext.CommandEnv, out io.Writer) error {
	if _, err := NewStateStore(dataDir).Current(); err != nil {
		return mapNoCluster(err)
	}
	w, err := CLIWrites(dataDir) // the writer only, and not during a switchover
	if err != nil {
		return err
	}
	if w.Finish == nil {
		return ErrNoCluster
	}
	done := false
	defer func() {
		if !done {
			w.Finish()
		}
	}()
	k, _, err := findCopy(dataDir, site, folder, name, false)
	if err != nil {
		return err
	}
	if k.Why == dbreplica.ReasonUnfinished {
		return fmt.Errorf("the database cannot start from %s/%s: %s", k.Folder, k.Name, k.Why.Text())
	}
	refuse := func() error {
		if err := refuseLocked(dataDir, site); err != nil {
			return err
		}
		if err := refuseWanted(dataDir, site, k.Folder); err != nil {
			return err
		}
		if err := store.CheckVolumeCopy(dataDir, site, k.Folder, dbreplica.DataPath(site, k.Folder, k.Name)); err != nil {
			return fmt.Errorf("the database cannot start from %s/%s: %w", k.Folder, k.Name, err)
		}
		return w.Check()
	}
	if err := refuse(); err != nil {
		return err
	}
	fmt.Fprintf(out, "The database %s/%s is to start from this copy:\n  %s\n", site, k.Folder, describeKept(dataDir, site, k))
	if err := describeInUse(dataDir, site, k.Folder, out); err != nil {
		return err
	}
	fmt.Fprintln(out, "The site's project stops for it. What was written since the copy went out of use is not in it.")
	if err := askYes(env.Stdin, out, "start the database from the copy"); err != nil {
		return err
	}
	if err := refuse(); err != nil {
		return err
	}
	u := dbreplica.Request{Folder: k.Folder, Copy: k.Name, At: time.Now().UTC()}
	if err := dbreplica.AskUse(dataDir, site, u); err != nil {
		return fmt.Errorf("what you asked for could not be written down: %w; run the command again", err)
	}
	done = true
	if err := w.Finish(); err != nil {
		return err
	}
	fmt.Fprintln(out, "This node does it within a minute, as long as it runs with SITEBIN_CONTAINERS on. If it cannot, `sitebin cluster status` says why.")
	return nil
}

// refuseLocked refuses for a site that is not here or is locked, or of which that
// cannot be told. There is no --force: a lock is there so that nothing changes.
func refuseLocked(dataDir, site string) error {
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return err
	}
	defer root.Close()
	switch m, ok, err := siteMeta(root, site); {
	case err != nil:
		return fmt.Errorf("whether site %s is locked cannot be told: %w", site, err)
	case !ok:
		return fmt.Errorf("this node has no site %s", site)
	case m.Locked != nil:
		return fmt.Errorf("site %s is locked, and its data may be evidence: its database is not replaced until it is unlocked", site)
	}
	return nil
}

// describeInUse says what the database has now, and what becomes of it.
func describeInUse(dataDir, site, folder string, out io.Writer) error {
	has, err := inFolder(dataDir, site, folder)
	switch {
	case err != nil:
		fmt.Fprintf(out, "What is in the site's files now cannot all be read: %s. It is kept for %s from then on.\n", oneLine(err.Error()), keptFor())
	case has.files == 0:
		fmt.Fprintln(out, "The site's files have nothing of the database now.")
	default:
		fmt.Fprintf(out, "In the site's files now, and kept for %s from then on:\n  %s: %s%s\n", keptFor(), folder, has.count(), lastWritten(has.written))
	}
	r, there, err := dbreplica.Load(dataDir, site, folder)
	if err != nil {
		return fmt.Errorf("what this node knows of the database cannot be read: %w; repair that first", err)
	}
	if there && r.Use == dbreplica.UseReplica {
		fmt.Fprintf(out, "This node's replica, which is about to be moved into the site's files, is kept for %s, too:\n  %s: %s\n", keptFor(), r.Data, copyText(dataDir, site, folder, r.Data))
	}
	return nil
}

// ---- the status ----

// DatabaseUse is a database that is to start from a copy that was out of use, or
// that could not: Failed says why.
type DatabaseUse struct {
	Site   string    `json:"site"`
	Folder string    `json:"folder"`
	Copy   string    `json:"copy"`
	At     time.Time `json:"at,omitzero"`
	Failed string    `json:"failed,omitempty"`
}

func (u DatabaseUse) line() string {
	s := fmt.Sprintf("%s: %s/%s, ", u.Site, oneLine(u.Folder), u.Copy)
	if u.Failed != "" {
		return s + "not done on " + stampOrNever(u.At) + ": " + oneLine(u.Failed)
	}
	return s + "asked for on " + stampOrNever(u.At) + ", not begun yet"
}

// DatabaseUses lists what was asked of this node: the databases that are to start
// from a copy that is out of use, and those that could not. With an error it has
// what could be read.
func (n *Node) DatabaseUses() ([]DatabaseUse, error) { return listUses(n.dir, time.Now()) }

// listUses lists them for all sites, those that could not for as long as a copy
// waits for a decision.
func listUses(dataDir string, now time.Time) (out []DatabaseUse, err error) {
	sites, err := dbreplica.List(dataDir)
	errs := []error{err}
	for site := range sites {
		asked, aerr := dbreplica.ListUses(dataDir, site)
		failed, ferr := dbreplica.ListFailedUses(dataDir, site)
		errs = append(errs, aerr, ferr)
		for _, u := range append(asked, failed...) {
			if u.Failed == "" || now.Sub(u.At) < dbreplica.KeepForDecision {
				out = append(out, DatabaseUse{Site: site, Folder: u.Folder, Copy: u.Copy, At: u.At, Failed: u.Failed})
			}
		}
	}
	slices.SortFunc(out, func(a, b DatabaseUse) int {
		return cmp.Or(cmp.Compare(a.Site, b.Site), cmp.Compare(a.Folder, b.Folder), a.At.Compare(b.At))
	})
	return out, errors.Join(errs...)
}
