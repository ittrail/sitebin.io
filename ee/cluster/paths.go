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
	// SecretFile is the instance secret, the writer's, which a follower
	// holds as the secret unit.
	SecretFile = ".secret"
)

// The marker files of roles and operations; markers.go reads and writes
// them. Everything below cluster/node is node-local, and so are RestoredFile
// and DivergedDir (units.NodeLocal).
const (
	// PromotedFile ({"epoch":E}) says this node promoted itself to the
	// writer of epoch E: its next start skips the writer start check, and
	// only when the state's epoch is E.
	PromotedFile = "cluster/node/promoted.json"
	// StartContainersFile makes the next writer start bump restart_seq of
	// every enabled project once; it is removed only after the bump.
	StartContainersFile = "cluster/node/start-containers"
	// NewSecretFile asks the writer to start again with a new instance
	// secret (newsecret.go).
	NewSecretFile = "cluster/node/new-secret"
	// HandoverFile records a running switchover on the writer. While it
	// exists the cluster state is frozen (ErrHandover).
	HandoverFile = "cluster/node/handover.json"
	// ResumeFile is written by `sitebin cluster resume` for the running or
	// pending writer.
	ResumeFile = "cluster/node/resume"
	// PendingFile marks a writer that waits in its start check. It equals
	// store.ClusterPendingFile.
	PendingFile = "cluster/node/pending"
	// RestoredFile marks a data folder restored from a backup. It equals
	// store.ClusterRestoredFile.
	RestoredFile = "cluster/restored"
	// CLILockFile is the flock every CLI command holds shared and a
	// switchover exclusively.
	CLILockFile = "cluster/node/cli.lock"
	// SwitchRequestFile and SwitchResultFile carry a switch from the CLI to
	// the running server and its outcome back.
	SwitchRequestFile = "cluster/node/switch-request.json"
	SwitchResultFile  = "cluster/node/switch-result.json"
	// TestHoldFile names the switchover step SITEBIN_CLUSTER_TEST_HOLD
	// holds at (testing only).
	TestHoldFile = "cluster/node/test-hold"
	// DivergedDir holds the units set aside from an epoch this node wrote
	// and the cluster did not keep.
	DivergedDir = "cluster/diverged"
)

// bootstrapFiles are what a follower must hold before the core starts: the
// instance secret, the CA key (with its certificate) and the cluster id.
var bootstrapFiles = []string{SecretFile, CAKeyFile, IDFile}
