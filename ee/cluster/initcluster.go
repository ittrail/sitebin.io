//go:build ee

package cluster

import (
	"errors"
	"os"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/pki"
	"github.com/ittrail/sitebin.io/internal/ids"
)

// ErrClusterOn: cluster.json exists already.
var ErrClusterOn = errors.New("cluster: this node is already a member of a cluster")

// InitOptions names the first node of a new cluster.
type InitOptions struct {
	Name, Address, Version string
	Now                    time.Time
}

// Init makes this instance the writer of a new cluster, epoch 1. The cluster
// id is the instance's existing one. cluster.json is written last, so a crash
// before it leaves a folder that can run Init again. The node stays serving.
func Init(dataDir string, o InitOptions) (State, error) {
	var out State
	err := withNodeLock(dataDir, func() error {
		if _, err := os.Stat(abs(dataDir, StateFile)); err == nil {
			return ErrClusterOn
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if _, err := os.Stat(abs(dataDir, LeftFile)); err == nil {
			return ErrLeft
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := ValidName(o.Name); err != nil {
			return err
		}
		if err := ValidAddress(o.Address); err != nil {
			return err
		}
		clusterID, err := LoadOrCreateID(dataDir)
		if err != nil {
			return err
		}
		ca, err := pki.NewCA(clusterID, o.Now)
		if err != nil {
			return err
		}
		key, err := pki.NewKey()
		if err != nil {
			return err
		}
		csr, err := pki.NewCSR(key)
		if err != nil {
			return err
		}
		nodeID := ids.New()
		cert, err := ca.IssueNode(csr, nodeID, o.Now)
		if err != nil {
			return err
		}
		if err := saveCA(dataDir, ca); err != nil {
			return err
		}
		if err := saveIdentity(dataDir, Identity{NodeID: nodeID, ClusterID: clusterID, Name: o.Name, Cert: cert, Key: key}); err != nil {
			return err
		}
		st := State{
			Format: StateFormat, ClusterID: clusterID, Epoch: 1, Revision: 1, Writer: nodeID,
			Nodes: []NodeEntry{{
				ID: nodeID, Name: o.Name, Address: o.Address, Serving: true,
				Fingerprint: pki.Fingerprint(cert), JoinedAt: o.Now, Version: o.Version, NewCA: true,
			}},
			UpdatedAt: o.Now,
			History:   []EpochEntry{{Epoch: 1, Writer: nodeID, Kind: KindInit, At: o.Now}},
		}
		if err := st.Validate(); err != nil {
			return err
		}
		b, err := encodeState(st)
		if err != nil {
			return err
		}
		if err := writeDurable(abs(dataDir, StateFile), b); err != nil {
			return err
		}
		out = st
		return nil
	})
	return out, err
}
