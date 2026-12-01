//go:build ee

// Package featured builds a data directory in which every feature that
// writes under the data root has left something, for tests of the cluster
// layer: the unit table's census, the replication tests' "a follower equals
// its writer". It is test support, imported only by tests.
//
// Its imports follow the cluster's import graph: the stores, the unit table,
// pki and ids, never ee/cluster or ee/cluster/repl.
package featured
