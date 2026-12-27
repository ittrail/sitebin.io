//go:build ee

package dbreplica

import (
	"cmp"
	"errors"
)

// StreamUse says what a stream to a database is for.
type StreamUse string

const (
	StreamReplication StreamUse = "replication" // the replica's own connection
	StreamChecks      StreamUse = "checks"      // Sitebin's questions, and the first copy
)

// Valid reports whether u is one of the uses there are.
func (u StreamUse) Valid() bool { return u == StreamReplication || u == StreamChecks }

// ReasonOf is the word an error on the way to a database has for a replica's
// state, or ReasonNoConnection for one without a word.
func ReasonOf(err error) Reason {
	var with interface{ Why() Reason }
	if errors.As(err, &with) {
		return cmp.Or(with.Why(), ReasonNoConnection)
	}
	return ReasonNoConnection
}
