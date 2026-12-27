package store

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// The cluster files the core reads, as slash paths below the data directory.
// The cluster package (ee) writes them under the same names; a test there
// holds the two lists equal.
const (
	// ClusterDir holds every cluster file. Below it only ClusterIDFile is
	// the installation's data; the rest is the node's own.
	ClusterDir = "cluster"
	// ClusterStateFile is the cluster's state.
	ClusterStateFile = "cluster/cluster.json"
	// ClusterIDFile is the installation's cluster id, which a licence binds
	// to.
	ClusterIDFile = "cluster/id"
	// ClusterNodeFile is a cluster node's identity: it is there on a node alone.
	ClusterNodeFile = "cluster/node/node.json"
	// ClusterNotHereDir lists the databases that did not stay in this folder when
	// its node left a cluster: an empty file <view id>/<folder> for each. Without
	// its entry such a database counts as one that was never there.
	ClusterNotHereDir = "cluster/not-here"
	// ClusterRestoredFile marks a data folder restored from a backup.
	ClusterRestoredFile = "cluster/restored"
	// ClusterPendingFile marks a writer that waits in its start check.
	ClusterPendingFile = "cluster/node/pending"
	// ClusterJournalDir and ClusterStagingDir are the node's replication
	// journal and its staged applies. A restore removes both: they record
	// writes the restored data does not hold.
	ClusterJournalDir = "cluster/node/journal"
	ClusterStagingDir = "cluster/node/staging"
	// ClusterReplicasDir holds the node's copies of container sites'
	// databases, <view id>/<folder>/<copy>.
	ClusterReplicasDir = "cluster/node/replicas"
	// ClusterCLILockFile is the lock every writing CLI command holds shared
	// and a switchover exclusively.
	ClusterCLILockFile = "cluster/node/cli.lock"
)

// WriteClusterRestored marks the data folder dataDir restored from a backup
// at now (ClusterRestoredFile): the time in RFC 3339, UTC, readable by its
// owner only. The marker is written in place, never beside it: a temp name
// below cluster/ would be a path the cluster's replication knows no rule
// for. A marker from an earlier restore is written over, never removed
// first, so that a crash in between cannot lose the news that the folder
// was restored. Only an entry that is no regular file (a link) is removed
// first: nothing is written through one.
func WriteClusterRestored(dataDir string, now time.Time) error {
	p := filepath.Join(dataDir, filepath.FromSlash(ClusterRestoredFile))
	if fi, err := os.Lstat(p); err == nil && !fi.Mode().IsRegular() {
		if err := os.Remove(p); err != nil {
			return err
		}
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	err = f.Chmod(0o600) // an earlier marker's mode, whatever it was
	if err == nil {
		_, err = f.WriteString(now.UTC().Format(time.RFC3339) + "\n")
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
