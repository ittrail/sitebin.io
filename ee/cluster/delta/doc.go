//go:build ee

// Package delta is rsync-style block deltas for large replicated files.
//
// A follower that holds an older copy of a file signs it (Sign: a rolling
// weak sum and the first 16 bytes of the SHA-256 per block). The writer
// streams its current file through Diff against that signature and answers
// with ops: copy a block the follower already has, or send literal bytes.
// The follower rebuilds the file with Patch from its old copy and the ops.
//
// The rules that keep it honest:
//
//   - The sums are the integrity proof. The applier checks only a staged
//     file's size, so Diff returns the SHA-256 of the source as it read it
//     and Patch the SHA-256 of what it wrote; the caller compares them
//     before it stages anything. The ops stream has no end marker, so a
//     stream cut exactly between two ops is not an error here: the sum
//     comparison is what catches it.
//   - Signature and ops are peer data. Every length is checked against a
//     bound before anything is allocated or read for it (block size,
//     MaxBlocks, MaxLiteral, copy index against the basis), arithmetic is
//     done in 64 bits on values already bounded, and anything malformed is
//     ErrCorrupt, never a panic.
//   - The ops are not bounded in what they write: a few bytes of copy ops
//     can name a block many times. The caller bounds the writer it hands
//     to Patch by the size the manifest promised.
//   - Patch derives the block size from the basis (BlockSize(basisSize)),
//     so the signature must have been made with that same block size.
//
// It imports only the standard library.
package delta
