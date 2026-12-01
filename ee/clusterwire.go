//go:build ee

package ee

import (
	"context"
	"fmt"
	"log/slog"
	"os"

	"github.com/ittrail/sitebin.io/ee/cluster"
	"github.com/ittrail/sitebin.io/internal/ext"
)

var (
	_ ext.CommandProvider = (*provider)(nil)
	_ ext.Booter          = (*provider)(nil)
)

// Command adds the `sitebin cluster` group (ext.CommandProvider).
func (p *provider) Command(name string) (ext.Command, bool) {
	if name != "cluster" {
		return ext.Command{}, false
	}
	return cluster.Command(Version), true
}

// Boot joins a cluster and opens the cluster listener before the data folder
// opens (ext.Booter). A single instance returns at once.
func (p *provider) Boot(ctx context.Context, dataDir string) error {
	node, err := cluster.Boot(ctx, dataDir, os.Getenv, cluster.Options{Version: Version})
	// The token is read; nothing else in this process needs it.
	os.Unsetenv("SITEBIN_CLUSTER_JOIN_TOKEN")
	if err != nil {
		return err
	}
	if node == nil {
		return nil
	}
	p.cluster = node
	role, err := node.Role()
	if err != nil {
		return err
	}
	if role == cluster.RoleWriter {
		return nil
	}
	st, err := node.State()
	if err != nil {
		return err
	}
	writer := st.Writer
	if e, ok := st.Node(st.Writer); ok {
		writer = e.Name
	}
	slog.Info(fmt.Sprintf("this node is a follower of cluster %s (writer %s); it keeps the cluster state current and does not start its public side", st.ClusterID, writer))
	// A follower has no public side and no internal listener, so
	// `sitebin healthcheck` fails on it.
	select {
	case <-ctx.Done():
		return nil
	case <-node.Done():
		return fmt.Errorf("this node left cluster %s", st.ClusterID)
	}
}
