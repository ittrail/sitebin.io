// Package sitebinstorage holds the two Caddy modules of a Sitebin cluster
// node: the listener wrapper caddy.listeners.sitebin_linger (see Linger),
// which lets the last bytes of an answer reach the client before the node
// ends, and the storage module caddy.storage.sitebin, described here:
// Caddy's certificate storage on a Sitebin cluster node. Every node's Caddy
// runs it, the writer's included,
// with the one Caddyfile every role shares:
//
//	storage sitebin {
//		root    /data/caddy
//		backend http://127.0.0.1:9000
//		token   {env.SITEBIN_STORAGE_TOKEN}
//	}
//
// It reads the node's own copy of <data>/caddy itself, and sends every
// write, delete and lock to its own node's backend: on the writer, the
// writer's certstore, which writes <data>/caddy as Caddy's file storage
// would and journals each key, so the followers' copies follow; on a
// follower, the relay that hands the request to the writer. Shared vectors
// (testdata/contract.json) hold this module, Caddy's own FileStorage and the
// writer's certstore to the same answers.
//
// # The token
//
// Every request carries the header X-Sitebin-Storage-Token with the
// storage token: 32 random bytes in hex that the Sitebin process makes for
// itself and hands to its Caddy through the environment alone. The core
// admits a request at /internal/storage/ only from a loopback peer with that
// token. Token keeps the placeholder as configured;
// Provision resolves it, and the resolved value is never logged, never in
// an error, never on disk, and never sent anywhere but the backend: Backend
// is plain HTTP to 127.0.0.1 or ::1 only, through a client without a proxy
// that follows no redirect.
//
// # The protocol, at <backend>/internal/storage/
//
//	GET  load?key=K                  200 the bytes, or 404
//	GET  stat?key=K                  200 {"key","modified","size","terminal"}, or 404
//	                                 (modified RFC 3339 with nanoseconds; a folder
//	                                 is terminal false, with no size)
//	PUT  store?key=K                 204, or 413 TOO_LARGE (a value is at most 4 MiB).
//	                                 Through a follower's relay, a local CA's root
//	                                 file the writer holds is 409 EXISTS (nothing
//	                                 written)
//	POST delete?key=K                204; a missing key is 204 too. Through a
//	                                 follower's relay, a folder is removed only
//	                                 when it is empty on the writer (else 204,
//	                                 nothing removed)
//	POST lock?name=N                 200 {"token":"..."}, or 409 LOCKED, Retry-After: 1
//	POST refresh?name=N&token=T      204, or 409 LOCK_LOST
//	POST unlock?name=N&token=T       204, or 409 LOCK_LOST
//
// A key that is not a valid Caddy key, and a lock name that is not 1 to 255
// bytes of 0x21-0x7e without "/", is 400 BAD_KEY; refusals are
// {"error":"CODE","message":"..."}. A follower's relay answers 503 NOT_READY
// while the writer cannot be reached, or its node refuses the request: the
// module only ever meets the protocol's answers.
//
// # The rules
//
//   - Load, Exists and Stat read the node's copy below Root (inside an
//     os.Root). A key the copy lacks is asked of the backend, within 2 s: a
//     certificate another node just stored need not wait for replication.
//     If the backend cannot answer, the key is not there (fs.ErrNotExist),
//     except below pki/.
//   - Below pki/ is Caddy's local CA (pki/authorities/<id>/). A read-through
//     of such a key that gets no answer is an error, never "not there"
//     (Exists says "there"): a node that took the cluster's CA for missing
//     would make one of its own, and its store could replace the cluster's.
//     So Caddy's pki app on a node whose copy lacks the CA fails until the
//     writer answers. An answer still counts: a CA the writer lacks is not
//     there, and any node may make the cluster's first. The writer refuses a
//     follower's store of a CA's root file it holds (root.crt, root.key: 409
//     EXISTS, which a store returns as an error), and its own Caddy's store
//     replaces it, as FileStorage does. A CA's intermediate is stored from
//     any node: Caddy renews it on every node, and reads the root from
//     storage again for each renewal.
//   - Fresh reads ask the backend first, whatever the node's copy holds:
//     a key with a challenge_tokens segment (the writer's copy is the only
//     current one), and a key a lock this storage holds guards,
//     because certmagic decides under a lock whether work is
//     still needed (obtain, renew, register, clean) and the node's copy may
//     lag the writer's. A fresh read the backend cannot answer is an error,
//     never "not there" and never the node's copy (Exists says "there").
//   - What a lock guards is computed from the name certmagic passed, never
//     the name sent (see "What a lock guards" below).
//   - So a handshake never waits on the writer for a key the node holds,
//     except while a cleaner, ARI or other every-key lock is held on that
//     node: a renewal that keeps failing (certmagic holds issue_cert_<d>
//     through its whole retry loop) ties only d's own keys to the writer.
//   - List lists the node's copy only, folders included, as FileStorage
//     does; names that are no key (the Caddyfile, locks/, a store's temp)
//     are left out. Under a lock, every Load of a key it guards is fresh.
//   - Store and Delete go to the backend; a failure (503 included) is an
//     error, and certmagic tries again. Nothing is written or removed on
//     the node: its copy changes only by replication.
//   - Lock first waits, here, until this process's earlier Lock of the
//     same name is unlocked: one hold per name and process,
//     so an Unlock always sends its own token. It then asks every second
//     while the lock is held elsewhere (409 LOCKED) or the writer cannot be
//     reached (503), until it is granted or its context ends. 503 answers
//     for 60 s in a row fail it ("the writer was unavailable for 60s"), and
//     certmagic tries again on its own schedule; a LOCKED answer between
//     them starts the 60 s again, so a lock held elsewhere is waited for
//     however long it is held. A backend that does not answer at all fails
//     it at once. The lease (10 s on the writer)
//     is refreshed every 5 s until Unlock, each refresh bounded at 2.5 s
//     and a failed one tried again a second later. Unlock's 409 means the
//     lock was lost, and frees nobody else's. A lock name is sent as
//     FileStorage names its lock file (certmagic.StorageKeys.Safe), or "h-"
//     and its SHA-256 in hex when that is empty or too long, the same on
//     every node (testdata/locknames.json pins the mapping).
//   - A key is checked as the writer checks it (units.ValidCaddyKey,
//     restated in validKey; testdata/keys.json holds both to it) before
//     anything is read or sent.
//
// # What a lock guards
//
// The lock names certmagic v0.25.6 and Caddy v2.11.9 take, and the keys a
// held one makes fresh, under any issuer (Safe is certmagic.StorageKeys.Safe,
// as certmagic names those folders):
//
//	issue_cert_<d>              obtain, renew        certificates/<issuer>/<Safe(d)>/
//	register_acme_account_<e>   account registration acme/<issuer>/users/ (every account)
//	register_acme_account       the same, no contact acme/<issuer>/users/ (every account)
//	storage_clean               CleanStorage         every key
//	ari_<id>                    ARI updates          every key
//	stek_check                  Caddy: STEK          every key
//	ech_rotation, ech_publish   Caddy: ECH           every key
//
// A registration lock guards every account folder, whatever its contact:
// an account with a configured key, or with no contact, is
// found by its key among all of them, and no handshake reads an account.
// Any other name, and an issue_cert_ name whose folder name would be empty,
// guards every key. Two locks held at once guard both their keys.
//
// The module imports nothing from the Sitebin module. It is built into the
// enterprise image only.
//
// Licensed under the MIT licence (LICENSE in this folder), as the Sitebin
// core.
package sitebinstorage
