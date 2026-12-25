//go:build ee

// Package repl is cluster replication over the cluster's peer gate: the writer's
// routes (Writer) that hand a data folder's units to its followers, the
// CLI's change notes (WriteInbox, drained by Writer.RunInbox) and the timer
// that marks running container sites.
//
// The writer's routes, all under /cluster/v1/:
//
//   - journal: the units changed after a position, as a long poll;
//   - units/digests: every unit's digest, paged, from units.Walk, with the
//     journal head the walk began at; min=E.S asks for a walk that began at
//     or past it, and a min the journal never reaches (past its head,
//     another epoch) is refused, 409 AHEAD, without a walk;
//   - units/manifest: one unit's manifest, read under the unit's lock (a
//     site's with its meta.json and trust marker, from the same hold); a
//     repository's, which has no lock, once two listings in a row agree,
//     and 503 BUSY while they don't;
//   - units/site: a site's meta.json and trust marker, under its lock;
//   - units/file and units/delta: one regular file of a unit, whole or as
//     delta ops against the follower's copy, with trailers.
//
// The rules that keep it honest:
//
//   - Never a byte outside the named unit. A path must be clean, classify
//     (units.Of) into the very unit named, and be neither node-local nor
//     temporary nor an expired salt. No link is ever followed: every parent
//     folder is opened by itself and must be a real folder, and the file a
//     regular one. Files are opened, and manifests walked (store.WalkUnit),
//     through internal/fsx: on unix by descriptor (O_NOFOLLOW, folders
//     O_DIRECTORY, everything O_NONBLOCK, entries typed by fstatat), so there
//     is no gap between a check and the open, and a FIFO a container app
//     renamed into place can never block an open, and with it a stream slot
//     or a unit's lock, for good.
//   - A site id with no folder takes no lock: it is answered as not there
//     before any store lock map is asked about it.
//   - Never "nothing changed" when that is not known. A journal that is
//     stalled or closed answers 503, never an empty 200; a writer without its
//     sites/ folder answers 500, never an empty list; a unit that cannot be
//     read is 500 for its manifest and "failed" in the digests; a
//     meta.json that cannot be read is an error, and only one that is not
//     there says "exists": false.
//   - A trailer is a proof only when the whole body went out: on any error
//     mid-stream the connection is cut, so the follower never sees a
//     trailer that looks valid.
//   - Bounded: manifest, file and delta answers share MaxStreams slots, of
//     which one peer holds at most half (at least one), and each peer has at
//     most two journal requests running; one over is 503 BUSY with
//     Retry-After: 1, refused before any body is read. A follower asks it
//     again after its Retry-After and never counts it as a failure.
//     Writes have a rolling deadline (2 min per write) and an
//     absolute one (StreamMax per answer). A unit that lists more than
//     MaxManifest cannot be listed: its walk ends there, for the digests too,
//     which keep no unit's list. Of the manifests over smallManifest one at a
//     time is answered. Routes that run long
//     lift the read deadline, and a GET that carries a body is refused, so
//     nothing is ever drained without one.
//   - The journal answer's cursor is next (the last record answered), never
//     head, which may run ahead of the records.
//   - A refusal never names the unit, the path or the query.
//
// It imports units, journal, delta, wire and the core store, never package
// cluster.
package repl
