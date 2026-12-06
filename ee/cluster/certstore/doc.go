// Package certstore is Caddy's storage on a cluster node: every node's Caddy
// runs the sitebin storage module,
// which reads <data>/caddy itself and sends every write, delete and lock to
// its own node's backend at LocalPrefix, with the storage token only that
// process's Caddy holds (the core's storageGate checks
// it before this package sees a request).
//
// The Writer is the writer's half. It stores, deletes and locks on
// <data>/caddy exactly as Caddy's own file storage would (shared vectors in
// caddy/sitebinstorage/testdata/contract.json hold both to the same
// answers), and journals the unit of every key it changed
// (units.CaddyName, fast lane), so the followers' copies follow. It answers
// the same protocol at LocalPrefix, for the writer's own Caddy, and at
// ClusterPrefix, for the followers' relays, behind the peer gate.
//
// The Relay is a follower's half: it hands each request at LocalPrefix to
// the writer's ClusterPrefix as it came, and the writer's answer back. A
// writer that does not answer, and a refusal of its node that is not the
// protocol's (the peer gate's 401 or 403, a 409 other than LOCKED,
// LOCK_LOST or EXISTS), is 503 NOT_READY: the module only meets the
// protocol's answers. Its failures are logged by class and count, at most
// once a minute. Nothing is ever written on the follower, whose copy
// changes only by replication.
//
// The protocol, the same under both prefixes:
//
//	GET  load?key=K                  200 the bytes, or 404
//	GET  stat?key=K                  200 {"key","modified","size","terminal"}, or 404
//	                                 (modified RFC 3339 with nanoseconds; a folder
//	                                 is terminal false, with no size)
//	PUT  store?key=K                 204, or 413 TOO_LARGE (a value is at most 4 MiB);
//	                                 under ClusterPrefix, 409 EXISTS for a local CA's
//	                                 root file the writer holds
//	POST delete?key=K                204; a missing key is 204 too
//	POST lock?name=N                 200 {"token":"..."}, or 409 LOCKED, Retry-After: 1
//	POST refresh?name=N&token=T      204, or 409 LOCK_LOST
//	POST unlock?name=N&token=T       204, or 409 LOCK_LOST
//
// Folders are no units: a delete marks only the files it removed. Under
// ClusterPrefix (a follower's delete) a folder goes only when it is empty on
// the writer; one that holds anything is 204 and nothing is removed.
// Under LocalPrefix a folder goes with its whole tree, as
// os.RemoveAll.
//
// A key that is not units.ValidCaddyKey, and a lock name that is not 1 to
// 255 bytes of 0x21-0x7e without "/", is 400 BAD_KEY. Every other refusal
// is in the cluster's wire error shape too: 404 NOT_FOUND (no such key, or
// no such operation), 405 METHOD_NOT_ALLOWED, 409 NOT_WRITER (the Writer's
// Fence: this node is no longer the writer; nothing was written), 409
// EXISTS (a follower's store of a local CA's root file the writer holds;
// nothing was written), 500 INTERNAL (the disk failed; nothing was deleted on
// account of it), 503 INCOMPLETE_BODY (the value did not arrive whole).
//
// The Writer's rules:
//
//   - Every path is opened through an os.Root of <data>/caddy, and every
//     folder on the way to a key is checked to be a real folder, never a
//     link: nothing outside is ever touched, and nothing is read or written
//     through a link.
//   - Stores and deletes run one at a time, and each asks the Fence again
//     once it holds that turn: a node that is no longer the writer of the
//     moment writes, removes and marks nothing (409 NOT_WRITER).
//   - A store writes a fixed-length temp sibling, <key's folder>/
//     units.CaddyTempPrefix + 16 hex, fsyncs it, renames it
//     onto the key, fsyncs the folder, then marks the key. Folders it makes
//     are 0700, files 0600, as Caddy's file storage makes them.
//   - A delete removes the key's whole tree, as os.RemoveAll does: files and
//     folders bottom-up, a link as a link (never its target), and the folder
//     a deletion emptied above the key stays. It marks the unit of each
//     regular file it removed, never a folder's (a folder is no unit).
//   - A follower's view of a folder is a stale copy, so it never removes the
//     writer's files. A delete that comes over the cluster
//     link (ClusterPrefix) of a key that is a real folder here removes it
//     only when the folder holds nothing at all, a key's temp file counting as
//     something; otherwise it answers 204 and removes nothing. A file goes
//     as from either prefix. Emptiness is decided under the same turn as
//     every store and delete, never through a link. certmagic deletes each
//     file and then the folder it emptied, so its flows work through a
//     follower; its cleaner, on a follower whose copy of a site folder is
//     still empty, can no longer remove the writer's certificate. The kept
//     deletes are logged at Info by count, at most once a minute.
//   - A store over the cluster link never replaces the root of the
//     cluster's local CA (Caddy's pki app, pki/authorities/<id>/root.crt and
//     root.key): such a store of a key that holds anything here (a file, a
//     folder, a link) is 409 EXISTS, and nothing is written, made or marked.
//     A delete over the cluster link still removes a root file, as any file;
//     Caddy never deletes one. A follower whose copy lacks the CA, or lags
//     it, would otherwise replace the root every node's internal
//     certificates chain to. The first store of a missing root file goes
//     through, so a cluster can make its first CA from any node. It is
//     decided in the same turn as the write, so of two followers storing one
//     missing root file the second is refused. The writer's own Caddy
//     (LocalPrefix) keeps FileStorage's parity, and replaces it.
//   - A CA's intermediate (intermediate.crt and intermediate.key) is stored
//     like any other key, from any node. Caddy renews it on every node, and
//     a node whose renewal is refused keeps signing with its old one until
//     that expires. Caddy reads the root from storage again for every
//     renewal, so a renewed intermediate chains to the stored root, whatever
//     root the node holds in memory. One case is left: when the writer and
//     a follower make the cluster's first CA at the same moment, the
//     writer's own store replaces the root the follower stored first, and
//     the intermediate the follower made from its own root can stay in
//     storage until the next renewal. A node that loads the CA meanwhile
//     holds an intermediate that does not chain to the stored root.
//   - Locks are an in-memory lease table: a lease runs LockLease from its
//     grant or last refresh, and an expired lease is free. A token is 16
//     random bytes in hex. A writer that restarts frees every lock; Caddy
//     checks storage again once it holds one.
//   - Logs and answers never carry a key, a name, a token or a value: a disk
//     error is logged by its operation and cause alone.
//
// It imports units, wire and the standard library, never package cluster or
// repl.
//
// Real implementation is under the `ee` build tag; doc.go keeps the community
// build compiling an empty package. Licensed under ee/LICENSE.
package certstore
