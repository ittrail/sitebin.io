//go:build ee

package cluster

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/ee/cluster/pki"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/internal/store"
)

// bootstrapRetry is how soon a follower without its bootstrap files asks the
// writer again.
const bootstrapRetry = time.Second

// prepareReplication readies this node's side of replication, between Open
// and Start, so every route is registered before the listener is bound:
//
//   - the writer opens its journal (a new boot id, units.JournalDir) and
//     registers the replication routes behind the peer gate;
//   - a follower opens its replicator, which calls the writer the state in
//     memory names, and becomes the source of the follower's progress
//     before anything can ask InRotation.
//
// Nothing runs yet: Boot starts the writer's inbox drain and the follower's
// Run once the node is started.
func (n *Node) prepareReplication() error {
	if n.prepared {
		return errors.New("cluster: replication is already prepared")
	}
	cur := n.cur.Load()
	if !n.follower {
		j, err := journal.Open(filepath.Join(n.dir, units.JournalDir), cur.Epoch, journal.Options{Now: n.o.Now, Logger: n.o.Logger})
		if err != nil {
			return err
		}
		wo := repl.WriterOptions{DataDir: n.dir, Journal: j, Now: n.o.Now, Logger: n.o.Logger}
		if n.o.tuneWriter != nil {
			n.o.tuneWriter(&wo)
		}
		w, err := repl.NewWriter(wo)
		if err != nil {
			j.Close()
			return err
		}
		// Before the first request, and whatever this node runs: what holds a
		// site back lies on its disk. So does a missing database, once it is
		// noted down, and nothing has changed the sites yet.
		if err := n.noteMissing(*cur); err != nil {
			j.Close()
			return err
		}
		w.SetSiteReady(n.siteReady)
		w.Register(n.Handle)
		n.journal, n.replWriter, n.prepared = j, w, true
		return nil
	}
	fo := repl.FollowerOptions{
		DataDir: n.dir,
		Deny:    units.NodeLocal(),
		Epoch:   func() uint64 { return n.cur.Load().Epoch },
		// A follower at exactly where a switchover epoch began goes
		// on into it without a reset; the history says where that was.
		EpochStart:    func(epoch uint64) (journal.Position, bool) { return n.cur.Load().EpochStart(epoch) },
		Caller:        writerCaller{n},
		ClusterID:     n.id.ClusterID,
		CAFingerprint: pki.Fingerprint(n.ca.Load().Cert),
		NewCA:         n.takesCA,
		// The same monotonic clock as currency's: Contact is compared with it.
		Now:           n.o.Now,
		Logger:        n.o.Logger,
		SecretChanged: n.secretChanged,
		LoadedSecret:  n.loadedSecret,
		// From the first request on. What a record says does not change with
		// SetDatabaseFolders, which sets who hears of a copy.
		ExcludeFolders: n.excludeKnown(n.excludedHere),
	}
	if n.o.tuneFollower != nil {
		n.o.tuneFollower(&fo)
	}
	f, err := repl.NewFollower(fo)
	if err != nil {
		return err
	}
	n.replica, n.progress, n.prepared = f, f.Progress, true
	return nil
}

// closeReplication closes what prepareReplication opened; Start's closer
// calls it once everything that used them has ended.
func (n *Node) closeReplication() {
	if n.journal != nil {
		if err := n.journal.Close(); err != nil {
			n.o.Logger.Error("cluster: the journal did not close cleanly", "error", err)
		}
	}
	if n.replica != nil {
		if err := n.replica.Close(); err != nil {
			n.o.Logger.Error("cluster: the replicator did not close cleanly", "error", err)
		}
	}
}

// Journal is the writer's change journal; nil on a follower.
func (n *Node) Journal() *journal.Journal { return n.journal }

// ReplWriter answers the replication routes on the writer; nil on a
// follower. ("Writer" stays free for the writer gate.)
func (n *Node) ReplWriter() *repl.Writer { return n.replWriter }

// Replica is a follower's replicator; nil on the writer.
func (n *Node) Replica() *repl.Follower { return n.replica }

// excludedHere are the folders of a site this node has as database replicas, by
// its records.
func (n *Node) excludedHere(site string) ([]string, error) { return dbreplica.Excluded(n.dir, site) }

// SetDatabaseFolders says which root folders of a site's files a follower
// leaves out of its copy, because it holds their data as a database replica
// (exclude), and who is told once all of a site's files were applied
// (applied; repl.FollowerOptions says more of both). Until it is called the
// records decide what is left out (dbreplica.Excluded), and nobody is told. It
// is called on every start of a follower, also of one that keeps no replicas,
// and then with an applied too: without one, a file that grew during the copy
// waits for the next round, and a busy database's never arrives. A site whose
// databases are not known (DatabasesKnown) is not copied either way, and exclude
// is not asked for it. Nothing on the writer.
func (n *Node) SetDatabaseFolders(exclude func(site string) ([]string, error), applied func(site string, c repl.SiteCopy)) {
	if n.replica == nil {
		return
	}
	if exclude != nil || n.trust.trouble() != nil {
		exclude = n.excludeKnown(exclude)
	}
	n.replica.SetFolders(exclude, applied)
}

// RecheckSite applies the site again on a follower, once what is left out of
// it changed. Nothing on the writer.
func (n *Node) RecheckSite(site string) {
	if n.replica != nil {
		n.replica.Recheck(site)
	}
}

// SetSiteReady replaces the answer whether a site is ready to be copied to the
// followers (repl.Writer.SetSiteReady), which prepareReplication sets to
// siteReady; nil: every site is. Nothing on a follower.
func (n *Node) SetSiteReady(ready func(site string) (bool, error)) {
	if n.replWriter != nil {
		n.replWriter.SetSiteReady(ready)
	}
}

// AttachLocks hands the writer's routes the stores' locks; until then only
// the bootstrap units are answered. Nothing on a follower.
func (n *Node) AttachLocks(l repl.Locks) {
	if n.replWriter != nil {
		n.replWriter.Attach(l)
	}
}

// holdsBootstrap reports whether every bootstrap file is here. A file that
// cannot be checked counts as missing: it is synced again.
func (n *Node) holdsBootstrap() bool {
	for _, f := range bootstrapFiles {
		if has, err := fileExists(abs(n.dir, f)); err != nil || !has {
			return false
		}
	}
	return true
}

// syncBootstrap gives a follower that lacks one of the bootstrap files all
// three units from the writer, asking every second until the files are
// here: a writer that answers one as absent is asked again. It returns the
// run's error once the node ends first (a signal, a removal).
func (n *Node) syncBootstrap() error {
	n.mu.Lock()
	ctx := n.runCtx
	n.mu.Unlock()
	if ctx == nil {
		return errors.New("cluster: the node is not started")
	}
	for !n.holdsBootstrap() {
		if err := n.replica.SyncUnits(ctx, store.UnitSecret, units.NameClusterCA, units.NameClusterID); err == nil && n.holdsBootstrap() {
			break
		}
		t := time.NewTimer(bootstrapRetry)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
	return nil
}

// errSecretChanged is why a follower ends when its replication replaced the
// instance secret.
var errSecretChanged = errors.New("the cluster's secret changed; this node ends to start again")

// secretChanged is the follower's hook for a replaced .secret. The core
// reads the secret once, when it starts after Boot, so from then on a new
// one takes effect only at a new start: the node ends (Ended), and the
// process starts again with it. During the initial sync, before the core
// read anything, a new .secret is simply the one it will read.
func (n *Node) secretChanged() {
	if !n.replStarted.Load() {
		return
	}
	n.o.Logger.Warn("cluster: the cluster's instance secret changed; this node ends to start again with it")
	n.end(errSecretChanged)
}

// loadedSecret is the instance secret this process loaded, for the secret
// check: ok is
// false before replication started (the initial sync), and when .secret
// could not be read then.
func (n *Node) loadedSecret() ([]byte, bool) {
	if !n.replStarted.Load() {
		return nil, false
	}
	s := n.secretAtStart.Load()
	if s == nil {
		return nil, false
	}
	return *s, true
}

// startReplication runs, in the background until the node ends, the
// writer's drain of the CLI's change notes or a follower's replicator.
//
// A follower first reads .secret: the secret the core loads right after
// Boot returns (loadedSecret). On a follower only the replicator writes
// .secret, and it starts after this read; should it replace the file before
// the core reads it, the copy on disk differs from this one and the node
// ends once (a restart it did not need), so a change is never missed, and
// after the restart the two agree.
func (n *Node) startReplication() {
	if n.replica != nil {
		if b, err := os.ReadFile(abs(n.dir, SecretFile)); err == nil {
			n.secretAtStart.Store(&b)
		} else {
			n.o.Logger.Warn("cluster: the instance secret cannot be read; a change of it will not end this node", "error", err)
		}
	}
	n.replStarted.Store(true)
	switch {
	case n.replWriter != nil:
		// The inbox waits while a switchover holds the writer (Writer
		// false); the switch drains it once itself.
		n.spawn(func(ctx context.Context) { n.replWriter.RunInbox(ctx, time.Second, n.Writer) })
	case n.replica != nil:
		n.spawn(func(ctx context.Context) {
			if err := n.replica.Run(ctx); err != nil {
				n.o.Logger.Error("cluster: the replicator stopped", "error", err)
			}
		})
	}
}
