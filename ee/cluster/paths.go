//go:build ee

package cluster

// The files of a cluster node, as slash paths below the data directory.
const (
	StateFile    = "cluster/cluster.json"
	CACertFile   = "cluster/ca/ca.crt"
	CAKeyFile    = "cluster/ca/ca.key"
	NodeDir      = "cluster/node"
	NodeFile     = "cluster/node/node.json"
	NodeKeyFile  = "cluster/node/node.key"
	NodeCertFile = "cluster/node/node.crt"
	TokensFile   = "cluster/node/join-tokens.json"
	PeersFile    = "cluster/node/peers.json"
	LockFile     = "cluster/lock"
	LeftFile     = "cluster/left"
)
