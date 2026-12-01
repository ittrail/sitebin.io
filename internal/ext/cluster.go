package ext

import "time"

// The cluster seams. Every one is OPTIONAL and asserted: the community build
// registers no provider, a single instance's provider started no node, and
// either way the core runs exactly as a single instance. No store type
// crosses them; units are the store's unit names ("site/<id>", "zones", ...).

// ClusterBooter is OPTIONAL on the Provider, asserted right after Boot
// returned nil. The core uses it only when Clustered is true.
type ClusterBooter interface {
	// Clustered reports whether Boot started a cluster node.
	Clustered() bool
	// Follower reports whether this process serves as a follower: the core
	// then opens the store in follower mode, before anything else.
	Follower() bool
	// UnitChanged is the writer's journal hook, set as the store's change
	// observer (store.OnUnitChanged). It must neither block nor call back
	// into the store.
	UnitChanged(unit string, fast bool)
	// Ended yields one error, then closes: the node left, was removed, or
	// its role changed. The core treats it as the end of the run.
	Ended() <-chan error
	// Drain waits up to d for the cluster listener's in-flight requests
	// after the run's context ended.
	Drain(d time.Duration)
}

// ClusterHost is OPTIONAL on Host: the store's side of replication, for the
// provider of a cluster node.
type ClusterHost interface {
	// SetFollower turns the store's follower mode on (every write refused)
	// or off.
	SetFollower(on bool)
	// ReadUnit runs fn holding the lock that guards a core unit, without
	// marking the unit changed. ok is false, and fn does not run, for a name
	// that is not a core unit.
	ReadUnit(unit string, fn func() error) (ok bool, err error)
}

// ClusterProvider is OPTIONAL on the Provider. Cluster returns a nil
// interface (never a typed nil) on a single instance.
type ClusterProvider interface {
	Cluster() ClusterNode
}

// ClusterNode is what the serving gate asks of this node.
type ClusterNode interface {
	// Follower reports whether this node serves as a follower.
	Follower() bool
	// InRotation reports whether this node may answer the public now.
	InRotation() bool
	// Serves reports whether this node may serve the site viewID from its
	// own copy: a follower answers false while the site's unit keeps
	// failing to apply, and the gate then refuses the site's every address
	// and its unlock. O(1), memory only: authz asks it on every request. The
	// core asks it of a follower only.
	Serves(viewID string) bool
}

// CLIWriteGate is OPTIONAL on the Provider. A writing CLI command asks it
// before it opens the store, and it reads the role from the cluster files
// alone: err refuses the command (on a follower), observe hears each unit
// the command changed, and finish hands them to the running writer once the
// command is done. All three are nil on a single instance.
type CLIWriteGate interface {
	CLIWrites(dataDir string) (observe func(unit string, fast bool), finish func() error, err error)
}
