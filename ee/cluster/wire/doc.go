//go:build ee

// Package wire holds the cluster protocol's shared pieces: the protocol
// version and its header, and the error shape every cluster route answers
// with ({"error":"CODE","message":"..."}). Package cluster (the node, its
// peer gate and its routes) and package repl (the replication routes and
// their client) both speak it, and repl may not import cluster.
//
// It imports only the standard library.
package wire
