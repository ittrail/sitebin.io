// Package cluster is cluster mode for a Sitebin Enterprise instance. It gives
// an installation its persistent cluster id (the one its licence renewal
// sends) and lets several instances know each other.
//
// What it holds:
//
//   - a private CA (package pki) on the first node, the writer, and a
//     certificate per member;
//   - cluster.json, the replicated state (members, their addresses and
//     serving switches, the writer and its epoch), plus the left marker;
//   - a mutual-TLS listener (":7443" by default) whose peer gate admits only
//     the certificates the state lists, and the open join route;
//   - one-time join tokens, the join itself, polling between members with
//     adoption of newer state, leaving and removing a node;
//   - replication (packages journal, units and repl): the followers copy the
//     writer's data folder;
//   - serving: every node answers visitors from its own copy and forwards
//     what is the writer's to it (package forward); Caddy's certificates
//     are the cluster's (package certstore);
//   - databases: a follower reaches a project's database on the writer over
//     the same listener (dbstream.go, dbdial.go);
//   - roles: a switchover hands the writer's role to another node, and
//     promotion and resume recover from a writer that is gone;
//   - the `sitebin cluster` command group and Boot, which `sitebin run` calls
//     to become a node.
//
// With no cluster.json and no SITEBIN_CLUSTER_JOIN an instance runs exactly
// as before: Boot reads and creates nothing.
//
// Real implementation is under the `ee` build tag; doc.go keeps the community
// build compiling an empty package. Licensed under ee/LICENSE.
package cluster
