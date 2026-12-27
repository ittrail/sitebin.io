//go:build ee

package dbreplica

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"sync"
)

// fromReplicaPath notes which databases this node took over from its replica,
// and in which epoch. The record of a replica goes with the take-over, so
// only this says afterwards that the database did not start from a hot copy.
const fromReplicaPath = DatabasesDir + "/from-replica.json"

var fromReplicaMu sync.Mutex

// NoteFromReplica notes that the database in this folder was taken over from
// the replica in epoch.
func NoteFromReplica(dataDir, site, folder string, epoch uint64) error {
	fromReplicaMu.Lock()
	defer fromReplicaMu.Unlock()
	all, err := FromReplica(dataDir)
	if err != nil {
		return err
	}
	all[site+"/"+folder] = epoch
	b, err := json.Marshal(all)
	if err != nil {
		return err
	}
	root, err := open(dataDir, site, folder)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.MkdirAll(DatabasesDir, 0o700); err != nil {
		return err
	}
	_, err = writeDurable(root, fromReplicaPath, b)
	return err
}

// FromReplica is what NoteFromReplica noted, by "<site>/<folder>".
func FromReplica(dataDir string) (map[string]uint64, error) {
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	all := map[string]uint64{}
	b, err := root.ReadFile(fromReplicaPath)
	if errors.Is(err, fs.ErrNotExist) {
		return all, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &all); err != nil {
		return nil, err
	}
	if all == nil {
		all = map[string]uint64{}
	}
	return all, nil
}
