//go:build ee

// Package journal is the writer's change journal: a durable, ordered list of
// the units (see package units) the writer changed. Followers ask it "what
// changed after position P" and then fetch those units.
//
// A position is "<epoch>.<seq>". The epoch is the cluster's writer epoch; the
// seq counts records within it, from 1. Records live in segment files
// (<epoch %020d>-<first seq %020d>.jsonl, one JSON record per line) under the
// node-local units.JournalDir, and the newest ones are also kept in memory.
//
// The rules that keep it honest:
//
//   - Mark is the only call stores make, from change observers that may hold
//     locks of their own. It takes one tiny mutex that is never held across
//     I/O or any other lock, so it never blocks, whatever a flush, a reader
//     or Close is doing. Marks after Close are dropped.
//   - A record is visible (Head, After, Wait) only once it is fsynced.
//   - The journal can lose or distrust things but never says "nothing
//     changed" when it does not know: a position it cannot answer from gets
//     ErrReconcile (the follower then does a full reconcile), a torn tail or
//     a defect is never cut but skipped: the next records start in a new
//     segment past anything its bytes could hold, an unreadable segment
//     answers ErrReconcile to whoever
//     needs it, and every Open mints a new Boot id so that marks that were
//     not yet durable at a crash cost the followers one full reconcile.
//   - Nothing is ever replicated from here: the journal is node-local.
//
// It imports only internal/ids and the standard library.
package journal
